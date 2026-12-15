// Package store is the persistence layer for HLD-010 audit_logs.
// Inserts are append-only; the only mutation is the retention sweep.
package store

import (
	"context"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/dbx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	model "github.com/ongridio/ongrid/internal/manager/model/audit"
)

// Repo wraps *gorm.DB with the audit_logs operations the biz layer
// consumes. Kept thin — audit log doesn't have business rules, just
// "write a row" + "list with filters" + "delete old".
type Repo struct {
	db *gorm.DB
}

// New builds a Repo. db must not be nil.
func New(db *gorm.DB) *Repo {
	return &Repo{db: db}
}

// Insert persists one log row and links it into the tamper-evident hash chain
// (PRD FR-903). The head row is locked (SELECT ... FOR UPDATE) inside the same
// transaction so concurrent writers from multiple instances append in a single
// serial order; the row's PrevHash/Hash are then written with the row id bound
// in. OccurredAt + CreatedAt are stamped by the caller (biz.Usecase) and GORM
// autoCreate respectively. Failure must not propagate to business code — the
// caller wraps with a warn-log (see biz.Usecase.Emit) to honour HLD-010's
// "audit write failure must never block the request".
func (r *Repo) Insert(ctx context.Context, log *model.Log) error {
	return dbx.WithContext(ctx, r.db).Transaction(func(tx *gorm.DB) error {
		if err := ensureChainReady(tx); err != nil {
			return err
		}
		var head model.ChainHead
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", 1).First(&head).Error; err != nil {
			return err
		}
		log.PrevHash = head.Hash
		log.Hash = ""
		if err := tx.Create(log).Error; err != nil {
			return err
		}
		// 关键：哈希必须基于**数据库实际落盘的列值**计算，而不是内存里的 Go 值。
		// MySQL 的 datetime(3) 会对纳秒级时间做毫秒舍入（Go 侧截断 vs DB 舍入可能差
		// 1ms），字符集/列宽也可能规范化；用内存值算出的 hash 会在校验时与读回的行
		// 不一致（r36 在 47 上实测 1717 行因此误报）。同一事务内重读该行再计算即可
		// 消除所有“写入规范化”差异，且不削弱防篡改能力（之后任何 UPDATE 仍会破坏 hash）。
		var stored model.Log
		if err := tx.Where("id = ?", log.ID).First(&stored).Error; err != nil {
			return err
		}
		stored.PrevHash = head.Hash
		stored.Hash = ComputeChainHash(&stored)
		if err := tx.Model(&model.Log{}).Where("id = ?", stored.ID).
			UpdateColumns(map[string]any{"prev_hash": stored.PrevHash, "hash": stored.Hash}).Error; err != nil {
			return err
		}
		log.Hash = stored.Hash
		return tx.Model(&model.ChainHead{}).Where("id = ?", 1).
			Updates(map[string]any{"last_id": stored.ID, "hash": stored.Hash}).Error
	})
}

// ListFilters captures all the GET /v1/admin/audit-logs querystring
// knobs in one struct so the http layer doesn't have to wire 7 args.
// Zero values mean "no filter on this column".
type ListFilters = model.ListFilters

// List returns matching rows newest-first plus the total count for the
// same filters (excluding limit/offset) so the UI can render
// "showing N of total".
func (r *Repo) List(ctx context.Context, f ListFilters) ([]model.Log, int64, error) {
	q := dbx.WithContext(ctx, r.db).Model(&model.Log{})
	if f.UserEmail != "" {
		q = q.Where("user_email = ?", f.UserEmail)
	}
	if f.Action != "" {
		q = q.Where("action = ?", f.Action)
	}
	if f.ResourceType != "" {
		q = q.Where("resource_type = ?", f.ResourceType)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	// T-51 §4.4：两个新列各一个筛选（只增参数；零值 = 不过滤，于是既有调用方
	// 的行集合与改动前逐字节相同）。
	if f.Center != "" {
		q = q.Where("center = ?", f.Center)
	}
	if f.DenyCode != "" {
		q = q.Where("deny_code = ?", f.DenyCode)
	}
	if !f.From.IsZero() {
		q = q.Where("occurred_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		q = q.Where("occurred_at <= ?", f.To)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	var rows []model.Log
	if err := q.Order("occurred_at DESC, id DESC").
		Limit(limit).Offset(offset).
		Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// DeleteOlderThan implements the retention sweep. Returns the number of
// rows removed. Called from the daily retention goroutine in biz layer.
//
// 哈希链要求删除的必须是一个**前缀**：这里取 occurred_at < cutoff 的最大 id
// 作为边界，删除 id <= 边界 的所有行，并把边界行的 hash 记到链头
// （pruned_last_id / pruned_hash）作为新链起点，保证保留清理后 VerifyChain
// 仍能通过且能发现前缀缺失。
func (r *Repo) DeleteOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	var deleted int64
	err := dbx.WithContext(ctx, r.db).Transaction(func(tx *gorm.DB) error {
		if err := ensureChainReady(tx); err != nil {
			return err
		}
		var maxID uint64
		if err := tx.Model(&model.Log{}).Where("occurred_at < ?", cutoff).
			Select("COALESCE(MAX(id), 0)").Scan(&maxID).Error; err != nil {
			return err
		}
		if maxID == 0 {
			return nil
		}
		var head model.ChainHead
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", 1).First(&head).Error; err != nil {
			return err
		}
		if maxID <= head.PrunedLastID {
			return nil
		}
		var edge model.Log
		if err := tx.Where("id = ?", maxID).First(&edge).Error; err != nil {
			return err
		}
		res := tx.Where("id <= ?", maxID).Delete(&model.Log{})
		if res.Error != nil {
			return res.Error
		}
		deleted = res.RowsAffected
		return tx.Model(&model.ChainHead{}).Where("id = ?", 1).
			Updates(map[string]any{"pruned_last_id": maxID, "pruned_hash": edge.Hash}).Error
	})
	return deleted, err
}
