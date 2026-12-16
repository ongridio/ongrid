package store

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// Ledger quality sampling (FR-107)
// ---------------------------------------------------------------------------

// SamplingCandidates reads the eligible asset set for one sampling round.
//
// Eligible = not soft-deleted, not retired (a decommissioned device is no
// longer "on the ledger" and must not drag the accuracy number around), and
// inside the caller's domains. The projection carries only the stratum keys:
// a quarterly round scans every asset in the deployment (95k rows at target
// scale), so dragging props_json / labels_json along would make it a
// multi-second query for data nobody reads.
func (r *Repo) SamplingCandidates(ctx context.Context, domains []string) ([]biz.SamplingCandidate, error) {
	db := r.ctx(ctx).Table("mechops_resources").
		Select("id AS resource_id, resource_code, resource_type, section_code, site_code, dom").
		Where("delete_marker = 0").
		Where("lifecycle_state <> ?", mechops.LifecycleRetired)
	if len(domains) > 0 {
		db = db.Where("dom IN ?", domains)
	}
	var out []biz.SamplingCandidate
	if err := db.Order("id asc").Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// CreateCheck inserts the check and its items in one transaction: a check
// without items would be a sampling round that sampled nothing, and the
// accuracy of an empty denominator is meaningless.
func (r *Repo) CreateCheck(ctx context.Context, c *mechops.LedgerCheck, items []*mechops.LedgerCheckItem) error {
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(c).Error; err != nil {
			return err
		}
		if len(items) == 0 {
			return nil
		}
		for _, it := range items {
			it.CheckID = c.ID
		}
		return tx.Create(&items).Error
	})
}

func (r *Repo) GetCheck(ctx context.Context, id uint64) (*mechops.LedgerCheck, error) {
	var out mechops.LedgerCheck
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "ledger check")
	}
	return &out, nil
}

func (r *Repo) GetCheckByCode(ctx context.Context, code string) (*mechops.LedgerCheck, error) {
	var out mechops.LedgerCheck
	if err := r.ctx(ctx).Where("check_code = ? AND delete_marker = 0", code).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "ledger check "+code)
	}
	return &out, nil
}

// ListChecks returns the check page. Domain filtering is applied through the
// items' resources: a check that sampled only foreign assets is invisible,
// which is the fail-closed direction for a cross-section operator.
func (r *Repo) ListChecks(ctx context.Context, p biz.Page, period, state string, domains []string) ([]*mechops.LedgerCheck, int64, error) {
	db := r.ctx(ctx).Model(&mechops.LedgerCheck{}).Where("delete_marker = 0")
	if period != "" {
		db = db.Where("period = ?", period)
	}
	if state != "" {
		db = db.Where("state = ?", state)
	}
	if len(domains) > 0 {
		db = db.Where("id IN (?)", r.ctx(ctx).Table("mechops_ledger_check_items li").
			Select("li.check_id").
			Joins("JOIN mechops_resources res ON res.id = li.resource_id AND res.delete_marker = 0").
			Where("li.delete_marker = 0 AND res.dom IN ?", domains))
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.LedgerCheck
	if err := db.Order("created_at desc").Order("id desc").
		Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (r *Repo) ListItems(ctx context.Context, checkID uint64) ([]*mechops.LedgerCheckItem, error) {
	var out []*mechops.LedgerCheckItem
	if err := r.ctx(ctx).Where("check_id = ? AND delete_marker = 0", checkID).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Repo) GetItem(ctx context.Context, checkID, itemID uint64) (*mechops.LedgerCheckItem, error) {
	var out mechops.LedgerCheckItem
	if err := r.ctx(ctx).
		Where("id = ? AND check_id = ? AND delete_marker = 0", itemID, checkID).
		First(&out).Error; err != nil {
		return nil, notFoundOr(err, "ledger check item")
	}
	return &out, nil
}

// UpdateItem writes only the judgement columns. The sampled resource identity
// (check_id / resource_id / stratum) is immutable: changing it after the fact
// would let an operator re-roll a bad sample.
// UpdateItem writes one judged row, but only while its check is still a draft.
//
// 「提交后不可改」（FR-107）原来只由 biz 层守（SubmitLedgerCheck 之后
// UpdateLedgerItem 会判 state != draft → 409）。store 是任何调用方都能到达的
// 最后一层：脚本、将来的批量导入、并发请求都绕得开 biz，而一旦写入落库，
// 已提交单据的准确率就与明细不一致了。
//
// 谓词写进同一条 UPDATE，不做"先查 state 再写"：查完到写之间另一条连接可能
// 刚把单子提交（TOCTOU），而单条 UPDATE 的谓词在数据库里是原子的。
func (r *Repo) UpdateItem(ctx context.Context, item *mechops.LedgerCheckItem) error {
	res := r.ctx(ctx).Model(&mechops.LedgerCheckItem{}).
		Where("id = ? AND check_id = ? AND delete_marker = 0", item.ID, item.CheckID).
		Where("check_id IN (SELECT id FROM mechops_ledger_checks WHERE state = ? AND delete_marker = 0)",
			mechops.LedgerCheckDraft).
		Select("result", "error_type", "note", "order_id", "updated_at").
		Updates(item)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		// 0 行有两种原因，必须分开：明细不存在（404）与所属单据已提交（409）。
		// 这个判别只在失败路径上多一次读，不影响正常写入，也不构成 TOCTOU ——
		// 写已经带着谓词执行完了。
		var exists int64
		if err := r.ctx(ctx).Model(&mechops.LedgerCheckItem{}).
			Where("id = ? AND check_id = ? AND delete_marker = 0", item.ID, item.CheckID).
			Count(&exists).Error; err != nil {
			return err
		}
		if exists > 0 {
			return fmt.Errorf("%w: ledger check item %d belongs to a submitted check",
				errs.ErrConflict, item.ID)
		}
		return notFoundOr(gorm.ErrRecordNotFound, "ledger check item")
	}
	return nil
}

// SubmitCheck locks one check. The state='draft' predicate is what makes
// "提交后不可改" hold under concurrency: the second submit affects 0 rows and
// the use case turns that into a 409 instead of overwriting the accuracy.
func (r *Repo) SubmitCheck(ctx context.Context, c *mechops.LedgerCheck) error {
	updates := map[string]any{
		"state":    mechops.LedgerCheckSubmitted,
		"accuracy": c.Accuracy,
	}
	// submitted_at is NOT NULL by intent: a submitted row always carries the
	// instant it was locked. Dereference explicitly — a *time.Time in the map
	// would be written as-is by some drivers.
	if c.SubmittedAt != nil {
		updates["submitted_at"] = *c.SubmittedAt
		updates["updated_at"] = *c.SubmittedAt
	}
	res := r.ctx(ctx).Model(&mechops.LedgerCheck{}).
		Where("id = ? AND delete_marker = 0 AND state = ?", c.ID, mechops.LedgerCheckDraft).
		Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: ledger check %d is already submitted", errs.ErrConflict, c.ID)
	}
	return nil
}

// CountItemsByResult returns result → count. Pending is included in the map so
// the caller can report "N 未判定" without a second query; the accuracy
// denominator simply ignores it.
func (r *Repo) CountItemsByResult(ctx context.Context, checkID uint64) (map[string]int64, error) {
	var rows []struct {
		Result string
		N      int64
	}
	if err := r.ctx(ctx).Model(&mechops.LedgerCheckItem{}).
		Select("result, COUNT(*) AS n").
		Where("check_id = ? AND delete_marker = 0", checkID).
		Group("result").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, row := range rows {
		out[row.Result] = row.N
	}
	return out, nil
}

// CountItemsByResultFor 是 CountItemsByResult 的批量形态（r44 / P1-05 / A10）。
//
// 抽检列表一次要 20 张单的判定率：逐条 COUNT 是 20 次往返，这条是一次。
// 写法与 CountItemsByResult 同源（同表、同列、同 delete_marker 谓词），差别只有
// `check_id IN ?` 与 `GROUP BY check_id, result` 两处。
//
// 返回的 map 里**缺 key = 这张单一条明细都没有**（不是"有 0 条"）：调用方据此
// 得到 total=0、judged_rate=0，与逐条路径的结论逐字节相同（测试钉住了这一点）。
func (r *Repo) CountItemsByResultFor(ctx context.Context, checkIDs []uint64) (map[uint64]map[string]int64, error) {
	out := make(map[uint64]map[string]int64, len(checkIDs))
	if len(checkIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		CheckID uint64 `gorm:"column:check_id"`
		Result  string `gorm:"column:result"`
		N       int64  `gorm:"column:n"`
	}
	if err := r.ctx(ctx).Model(&mechops.LedgerCheckItem{}).
		Select("check_id, result, COUNT(*) AS n").
		Where("check_id IN ? AND delete_marker = 0", checkIDs).
		Group("check_id, result").Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if out[row.CheckID] == nil {
			out[row.CheckID] = map[string]int64{}
		}
		out[row.CheckID][row.Result] = row.N
	}
	return out, nil
}

// CountItemsInDomains answers "how many of this check's rows belong to a
// resource inside these domains" in one query. The use case needs it to refuse
// a cross-section read without loading 300 rows one by one.
func (r *Repo) CountItemsInDomains(ctx context.Context, checkID uint64, domains []string) (int64, error) {
	db := r.ctx(ctx).Table("mechops_ledger_check_items li").
		Joins("JOIN mechops_resources res ON res.id = li.resource_id AND res.delete_marker = 0").
		Where("li.check_id = ? AND li.delete_marker = 0", checkID)
	if len(domains) > 0 {
		db = db.Where("res.dom IN ?", domains)
	}
	var n int64
	err := db.Count(&n).Error
	return n, err
}

// DeleteCheck soft-deletes one draft check and its items in one transaction.
// Submitted checks are never deleted here — the caller checks state first and
// the WHERE clause refuses a submitted row as a second line of defence.
func (r *Repo) DeleteCheck(ctx context.Context, id uint64) error {
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Where("id = ? AND delete_marker = 0 AND state = ?", id, mechops.LedgerCheckDraft).
			Delete(&mechops.LedgerCheck{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: ledger check %d is not a draft", errs.ErrConflict, id)
		}
		return tx.Where("check_id = ? AND delete_marker = 0", id).Delete(&mechops.LedgerCheckItem{}).Error
	})
}

// compile-time proof the ledger consumer interface is implemented here.
var _ biz.LedgerRepo = (*Repo)(nil)
