package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// FR-905 归档可查（mechops_archive_rows，第 43 张表）
//
// 写侧：Prune* 在同一事务里先归档再删除（见 fa_state.go / alert_label.go /
// status.go）。读侧：本文件的 ListArchiveRows / CountArchiveRows。
//
// 约定：
//   - 归档插入失败 → 事务回滚、原行不删、错误上抛（绝不静默丢数据）；
//   - source_table 白名单闭集（三张被清理表），非法值返回 errs.ErrInvalid；
//   - 时间范围按 archived_at（含边界），分页默认 1/20、上限 100；
//   - 排序固定 archived_at desc, id desc（最新归档的在最前）。
// ---------------------------------------------------------------------------

// archiveInsertBatchSize 控制一次 INSERT 的行数：limit 最大 5000，单条多值
// INSERT 5000 行会撞 SQLite/MySQL 的绑定变量上限（每行 5 列 → 2.5 万个变量）。
// 200 行一批（1000 个变量）在两种方言上都安全，且事务内批量明显快于逐行。
const archiveInsertBatchSize = 200

// marshalArchivePayload 把原行业务列序列化为 JSON 文本。
func marshalArchivePayload(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// insertArchiveRows 在给定事务句柄里批量写入归档行。
func insertArchiveRows(tx *gorm.DB, rows []*mechops.ArchiveRow) error {
	if len(rows) == 0 {
		return nil
	}
	return tx.CreateInBatches(rows, archiveInsertBatchSize).Error
}

// newArchiveRow 构造一行归档记录。
func newArchiveRow(sourceTable string, sourceID uint64, payload string, at time.Time) *mechops.ArchiveRow {
	return &mechops.ArchiveRow{
		SourceTable: sourceTable,
		SourceID:    sourceID,
		Payload:     payload,
		ArchivedAt:  at,
	}
}

// normalizeArchivePage clamps the archive page window: default 1/20, max 100.
func normalizeArchivePage(p biz.Page) biz.Page {
	if p.Page <= 0 {
		p.Page = 1
	}
	if p.PageSize <= 0 {
		p.PageSize = 20
	}
	if p.PageSize > 100 {
		p.PageSize = 100
	}
	return p
}

// archiveFilter builds the shared WHERE clause for ListArchiveRows /
// CountArchiveRows. Invalid source_table is rejected instead of silently
// matching nothing.
func (r *Repo) archiveFilter(ctx context.Context, q biz.ArchiveQuery) (*gorm.DB, error) {
	db := r.ctx(ctx).Model(&mechops.ArchiveRow{})
	if q.SourceTable != "" {
		if !mechops.IsArchiveSourceTable(q.SourceTable) {
			return nil, fmt.Errorf("%w: invalid archive source_table %q", errs.ErrInvalid, q.SourceTable)
		}
		db = db.Where("source_table = ?", q.SourceTable)
	}
	if q.From != nil && !q.From.IsZero() {
		db = db.Where("archived_at >= ?", *q.From)
	}
	if q.To != nil && !q.To.IsZero() {
		db = db.Where("archived_at <= ?", *q.To)
	}
	return db, nil
}

// ListArchiveRows 分页查询归档行（按 archived_at desc, id desc）。
//
// 返回 (rows, total, err)；total 是过滤后的总行数（分页器用），空结果返回
// 空切片而不是 nil（JSON 里必须是 []）。q.Page 在这里也会再钳一次（biz 已钳）：
// store 是端口的最后一道守卫，别的调用方（测试/脚本）不该能绕过上限 100。
func (r *Repo) ListArchiveRows(ctx context.Context, q biz.ArchiveQuery) ([]*mechops.ArchiveRow, int64, error) {
	q.Page = normalizeArchivePage(q.Page)
	countDB, err := r.archiveFilter(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	var total int64
	if err := countDB.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	listDB, err := r.archiveFilter(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	var rows []*mechops.ArchiveRow
	if err := listDB.Order("archived_at desc, id desc").
		Limit(q.Page.PageSize).Offset(q.Page.Offset()).
		Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	if rows == nil {
		rows = []*mechops.ArchiveRow{}
	}
	return rows, total, nil
}

// CountArchiveRows 返回与 ListArchiveRows 同过滤条件的总行数。
func (r *Repo) CountArchiveRows(ctx context.Context, q biz.ArchiveQuery) (int64, error) {
	db, err := r.archiveFilter(ctx, q)
	if err != nil {
		return 0, err
	}
	var n int64
	if err := db.Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}
