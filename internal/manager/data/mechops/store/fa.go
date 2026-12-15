package store

import (
	"context"
	"strings"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// Functional assets (FR-104)
// ---------------------------------------------------------------------------

func (r *Repo) CreateFA(ctx context.Context, fa *mechops.FunctionalAsset) error {
	return r.ctx(ctx).Create(fa).Error
}

// UpdateFA writes the operator-editable shape of a functional asset.
// state / computed_at / state_reason belong to the status pipeline (T-12/T-13)
// and are written by it, not by a PATCH — updating them from the modeling form
// would let the UI assert "normal" for a broken service.
//
// `collect_tier_override` 曾漏在这张白名单外（QA 验收缺陷）：PATCH /fa/{id} 带着
// 它进来，biz 侧已经合法归一（NormalizeCollectTier）并写进 cur，GORM 的
// Select(白名单) 却把这一列静默丢掉 → 接口 200、库里没变，而"三档遥测的人工
// 覆盖"（FR-102 / T-15）因此完全不可用，只能改库。逐字段核对见
// internal/manager/biz/mechops/fa_uc.go 的 UpdateFA（那里是 PATCH 的全部可改
// 列）：fa_type / template_code / fa_level / pattern / parent_fa_id / site_id(+code
// /section/dom) / criticality_weight / redundancy_mode / min_required /
// state_mode_override / collect_tier_override —— 现在 12 个全在名单里。
// confirmed_at 不在 biz 的 PATCH 字段里，但 ConfirmFA 走的是同一个方法，必须留。
// enabled 也留：它是 load-modify-write（biz 先读出整行再回写），写回的是原值；
// 真正"不可 PATCH"由 biz 决定（PATCH 结构体里没有这个字段的写入路径）。
func (r *Repo) UpdateFA(ctx context.Context, fa *mechops.FunctionalAsset) error {
	res := r.ctx(ctx).Model(&mechops.FunctionalAsset{}).
		Where("id = ? AND delete_marker = 0", fa.ID).
		Select("fa_type", "template_code", "fa_level", "pattern", "parent_fa_id",
			"site_id", "site_code", "section_code", "dom", "criticality_weight",
			"redundancy_mode", "min_required", "state_mode_override",
			"collect_tier_override", "confirmed_at",
			"enabled", "updated_at").
		Updates(fa)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "functional asset")
	}
	return nil
}

// ApplyFAStateTransition 原子地写"实体当前状态"与"一行流水"（T-13）。
//
// 为什么不用 UpdateFA：那条路径的列白名单刻意不含 state / state_reason /
// computed_at —— PATCH 建模表单不能写状态，否则 UI 能把一条坏掉的服务写成
// normal（这是对的，不要为了省事放宽它）。
//
// 为什么两件事必须同事务：流水是"变更历史"，实体是"当前状态"，两者描述同一件
// 事。分开写一旦第二步失败，就会出现"流水说变了、实体没变"，而抖动抑制的
// pending 已经推进，下一拍不会重试 → 这条功能体的状态永远补不回来（隧道由子
// FA 组成，子件恒 unknown → 父恒 down）。
func (r *Repo) ApplyFAStateTransition(ctx context.Context, faID uint64, t biz.FAStateTransition) error {
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&mechops.FunctionalAsset{}).
			Where("id = ? AND delete_marker = 0", faID).
			Updates(map[string]any{
				"state":        t.State,
				"state_reason": t.StateReason,
				"computed_at":  t.ComputedAt,
				"updated_at":   t.ComputedAt,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return notFoundOr(gorm.ErrRecordNotFound, "functional asset")
		}
		if t.History != nil {
			if err := tx.Create(t.History).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteFA soft-deletes the FA and every member row it owns. Members are
// children of the FA: leaving them behind would make CountMembers of a
// resurrected fa_code wrong and leak rows nothing can reach.
func (r *Repo) DeleteFA(ctx context.Context, id uint64) error {
	if err := r.ctx(ctx).Where("fa_id = ?", id).Delete(&mechops.FaMember{}).Error; err != nil {
		return err
	}
	res := r.ctx(ctx).Where("id = ?", id).Delete(&mechops.FunctionalAsset{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "functional asset")
	}
	return nil
}

func (r *Repo) GetFA(ctx context.Context, id uint64) (*mechops.FunctionalAsset, error) {
	var out mechops.FunctionalAsset
	err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "functional asset")
	}
	return &out, nil
}

func (r *Repo) GetFAByCode(ctx context.Context, code string) (*mechops.FunctionalAsset, error) {
	var out mechops.FunctionalAsset
	err := r.ctx(ctx).Where("fa_code = ? AND delete_marker = 0", code).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "functional asset "+code)
	}
	return &out, nil
}

// faQueryFilter applies the whitelisted FaQuery filters shared by ListFAs and
// CountFAStates so the KPI count and the list can never drift apart.
func (r *Repo) faQueryFilter(ctx context.Context, q biz.FaQuery) *gorm.DB {
	db := r.ctx(ctx).Model(&mechops.FunctionalAsset{}).Where("delete_marker = 0")
	if len(q.Domains) > 0 {
		db = db.Where("dom IN ?", q.Domains)
	}
	if len(q.SiteIDs) > 0 {
		db = db.Where("site_id IN ?", q.SiteIDs)
	}
	if q.SiteCode != "" {
		db = db.Where("site_code = ?", q.SiteCode)
	}
	if q.SectionCode != "" {
		db = db.Where("section_code = ?", q.SectionCode)
	}
	if q.FaType != "" {
		db = db.Where("fa_type = ?", q.FaType)
	}
	if q.Pattern != "" {
		db = db.Where("pattern = ?", q.Pattern)
	}
	if q.State != "" {
		db = db.Where("state = ?", q.State)
	}
	if q.Level > 0 {
		db = db.Where("fa_level = ?", q.Level)
	}
	if q.ParentFaID != nil {
		db = db.Where("parent_fa_id = ?", *q.ParentFaID)
	}
	if q.Enabled != nil {
		db = db.Where("enabled = ?", *q.Enabled)
	}
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		like := "%" + kw + "%"
		db = db.Where("fa_code LIKE ? OR fa_type LIKE ? OR template_code LIKE ?", like, like, like)
	}
	return db
}

func (r *Repo) ListFAs(ctx context.Context, q biz.FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	db := r.faQueryFilter(ctx, q)
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.FunctionalAsset
	if err := db.Order("fa_level asc").Order("fa_code asc").
		Limit(q.PageSize).Offset(q.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// CountFAStates returns state → count for the FAs matching q (D-10).
func (r *Repo) CountFAStates(ctx context.Context, q biz.FaQuery) (map[string]int64, error) {
	var rows []struct {
		State string `gorm:"column:state"`
		N     int64  `gorm:"column:n"`
	}
	err := r.faQueryFilter(ctx, q).
		Select("COALESCE(state, '') AS state, COUNT(*) AS n").
		Group("COALESCE(state, '')").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, row := range rows {
		out[row.State] = row.N
	}
	return out, nil
}

func (r *Repo) CountChildFAs(ctx context.Context, id uint64) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.FunctionalAsset{}).
		Where("parent_fa_id = ? AND delete_marker = 0", id).Count(&n).Error
	return n, err
}

// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

func (r *Repo) AddMember(ctx context.Context, m *mechops.FaMember) error {
	return r.ctx(ctx).Create(m).Error
}

func (r *Repo) GetMember(ctx context.Context, faID, resourceID uint64) (*mechops.FaMember, error) {
	var out mechops.FaMember
	err := r.ctx(ctx).Where("fa_id = ? AND resource_id = ? AND delete_marker = 0", faID, resourceID).
		First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "functional asset member")
	}
	return &out, nil
}

func (r *Repo) DeleteMember(ctx context.Context, faID, resourceID uint64) error {
	res := r.ctx(ctx).Where("fa_id = ? AND resource_id = ?", faID, resourceID).Delete(&mechops.FaMember{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "functional asset member")
	}
	return nil
}

func (r *Repo) ListMembers(ctx context.Context, faID uint64) ([]*mechops.FaMember, error) {
	var out []*mechops.FaMember
	if err := r.ctx(ctx).Where("fa_id = ? AND delete_marker = 0", faID).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ListMembersByFAIDs is the batch form (T-22). One IN query instead of N+1.
func (r *Repo) ListMembersByFAIDs(ctx context.Context, faIDs []uint64) ([]*mechops.FaMember, error) {
	if len(faIDs) == 0 {
		return nil, nil
	}
	var out []*mechops.FaMember
	if err := r.ctx(ctx).Where("fa_id IN ? AND delete_marker = 0", faIDs).
		Order("fa_id asc, id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Repo) CountMembers(ctx context.Context, faID uint64) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.FaMember{}).
		Where("fa_id = ? AND delete_marker = 0", faID).Count(&n).Error
	return n, err
}

func (r *Repo) FAsOfResource(ctx context.Context, resourceID uint64) ([]uint64, error) {
	var ids []uint64
	if err := r.ctx(ctx).Model(&mechops.FaMember{}).
		Where("resource_id = ? AND delete_marker = 0", resourceID).
		Pluck("fa_id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// faAttributionChunk bounds one `resource_id IN (...)` bind list. 500 keeps the
// statement well under both drivers' variable caps (SQLite 32766, MySQL 65535)
// and matches evaluatorBatchSize, so one evaluator batch can never be split
// into a pathological number of round trips.
const faAttributionChunk = 500

// FaIDsOfResources 批量反查「资源 → 归属功能体」（T-18 写入侧回填）。
//
// 口径（三条都必须与 symptom.go 的 ScanShadow 兜底派生表逐字一致，改一处
// 必须改另一处，否则"写侧回填数"和"报表归因数"会对不上）：
//
//	JOIN mechops_functional_assets f ON f.id = m.fa_id AND f.delete_marker = 0 AND f.enabled = 1
//	WHERE m.delete_marker = 0                      -- 成员被软删 = 不再属于该 FA
//	MIN(m.fa_id) GROUP BY m.resource_id            -- 多归属取 id 最小者
//
// 为什么要 MIN(fa_id)：uk_fa_member 只约束"同一 FA 内不重复"，同一个资源**可以**
// 出现在多个 FA 里（一台 UPS 同时是"3 号车道"和"收费站供电"的成员，这是真实
// 建模）。取 id 最小的活跃 FA 是确定性的（与插入顺序、成员数、查询计划都无关），
// 也是可解释的（最早建模的那个归属）。被放弃的归属不是丢失：报表按
// (fa_id, fault_family) 分组时这条告警只进一个组 —— 多归属不能让一条告警进两个
// 组，否则收敛比的分母会重复计数。
//
// 缺 key = 该资源不属于任何活跃 FA（调用方据此写 NULL，不许猜）。
//
// ⚠️ 未来若引入缓存，触发条件是以下任一（写进代码而不是口头约定）：
//  1. 单拍 distinct resource > 2000；或
//  2. EvaluateOnce 单轮 p95 > 500ms 且火焰图指向这里；或
//  3. mechops_fa_members 行数 > 5 万（此时先加复合索引再谈缓存）。
//
// 三者都不满足时不要加：8640 次/天的索引 range scan 不值得一套跨 store/biz
// 两层的失效机制，而 fa_id 是"写一次就固化在告警行上"的值，缓存陈旧要改数据。
func (r *Repo) FaIDsOfResources(ctx context.Context, resourceIDs []uint64) (map[uint64]uint64, error) {
	out := make(map[uint64]uint64, len(resourceIDs))
	if len(resourceIDs) == 0 {
		return out, nil
	}
	type attributionRow struct {
		ResourceID uint64 `gorm:"column:resource_id"`
		FaID       uint64 `gorm:"column:fa_id"`
	}
	for start := 0; start < len(resourceIDs); start += faAttributionChunk {
		end := start + faAttributionChunk
		if end > len(resourceIDs) {
			end = len(resourceIDs)
		}
		var rows []attributionRow
		// 只有 JOIN / IN / GROUP BY / MIN：没有日期函数，没有 JSON 函数，
		// 两个方言通用。
		if err := r.ctx(ctx).Table("mechops_fa_members m").
			Select("m.resource_id AS resource_id, MIN(m.fa_id) AS fa_id").
			Joins("JOIN mechops_functional_assets f ON f.id = m.fa_id AND f.delete_marker = 0 AND f.enabled = 1").
			Where("m.delete_marker = 0 AND m.resource_id IN ?", resourceIDs[start:end]).
			Group("m.resource_id").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.ResourceID] = row.FaID
		}
	}
	return out, nil
}
