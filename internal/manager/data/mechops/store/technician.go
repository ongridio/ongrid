package store

// T-32 / FR-403 技术人员画像的读写侧（mechops_technicians，第 28 张表）。
//
// 一个文件一个关注点：technician.go 是"谁可以被派单 + 他现在忙不忙"，与工单
// （order.go）、症状（symptom*.go）互不相关。塞进同一个文件会让任一处改动都要
// 重新读另外两处。
//
// 三条口径写死在这里，改之前先看 biz/mechops/dispatch.go 与设计 §2.4：
//
//  1. **没有 load_score 列，也不许加**。负荷是"此刻在途单数"，实时 COUNT
//     （InFlightCounts）。派生值落库必然过期，而且过期了看不出来。
//  2. **候选查询在 SQL 里硬过滤 `on_duty`**（验收原文）。把它挪到 biz 的
//     循环里会让"下班的人"照样被取回来，然后某一次重构忘掉那个 if，
//     就会把单派给已经下班的人 —— 而这种回归在测试里看不出来（列表还是对的）。
//  3. **花名册用 LEFT JOIN，候选用 INNER JOIN**。两者的差别是刻意的：
//     - 花名册要能看见"驻地站点已不存在"的坏档案（否则管理员永远修不了它）；
//     - 候选不能收一个"不知道属于哪个路段"的人（跨中心校验无从判定）。

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证 *Repo 实现新端口（bootstrap 把同一个 *Repo 交给所有消费方，
// 少一个方法只会在打二进制时才暴露 —— 而 manager 二进制在没装 cgo 的机器上
// 根本打不出来）。
var _ biz.TechnicianRepo = (*Repo)(nil)

// technicianColumns 是行投影的列清单（一次定义，两处查询共用）。
//
// 用 COALESCE 而不是裸列：LEFT JOIN 下站点行不存在时 `s.site_code` 是 NULL，
// 直接 Scan 进 string 在 SQLite 上会报 "converting NULL to string is unsupported"。
const technicianColumns = `t.id, t.user_id, t.name, t.team_code, t.home_site_id,
	t.wecom_user_id,
	t.skills_json, t.on_duty, t.on_duty_updated_at, t.created_at, t.updated_at,
	COALESCE(s.site_code, '') AS home_site_code,
	COALESCE(s.section_code, '') AS section_code,
	COALESCE(s.dom, '') AS dom`

// CreateTechnician 插入一行；撞 uk_tech_user 时返回 errs.ErrConflict。
//
// **用 ON CONFLICT DO NOTHING + 检查影响行数，绝不 upsert**：
// upsert 会用新人的技能覆盖老人的，而技能是手工录的、没有历史版本，不可撤销。
// 检查影响行数而不是"先查后插"：先查后插在并发下会撞唯一键（两个请求都查到
// "不存在"），而让数据库判定"谁是第一个"是唯一挡得住的写法。
func (r *Repo) CreateTechnician(ctx context.Context, t *mechops.Technician) error {
	if t == nil {
		return fmt.Errorf("%w: nil technician", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Clauses(clause.OnConflict{
		// delete_marker 必须进冲突目标：uk_tech_user 是 (user_id, delete_marker)
		// 两列（离职返聘是真实场景，软删过的行不该拦住重新登记）。
		Columns:   []clause.Column{{Name: "user_id"}, {Name: "delete_marker"}},
		DoNothing: true,
	}).Create(t)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: technician user_id %d already exists", errs.ErrConflict, t.UserID)
	}
	return nil
}

// UpdateTechnician 改写白名单列。
//
// ⚠️ `on_duty` 与 `on_duty_updated_at` **在同一条语句里**（都在这份 Select 里）：
// 只改布尔不写时间戳，`stale` 判定会读到一个几周前的时间 → 刚点的"上班"立刻被
// 标成 stale，三态设计整个失效。用 Select + struct 而不是 map：零值（false / nil）
// 会被写出，这正是"关掉 on_duty"与"清空技能"需要的语义。
func (r *Repo) UpdateTechnician(ctx context.Context, t *mechops.Technician) error {
	return r.ctx(ctx).Model(&mechops.Technician{}).
		Where("id = ? AND delete_marker = 0", t.ID).
		Select("name", "team_code", "home_site_id", "wecom_user_id", "skills_json",
			"on_duty", "on_duty_updated_at", "updated_at").
		Updates(t).Error
}

// GetTechnician 按主键点查。
func (r *Repo) GetTechnician(ctx context.Context, id uint64) (*mechops.Technician, error) {
	var out mechops.Technician
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "technician")
	}
	return &out, nil
}

// GetTechnicianByUser 按平台用户 ID 点查（走 uk_tech_user）。
func (r *Repo) GetTechnicianByUser(ctx context.Context, userID uint64) (*mechops.Technician, error) {
	var out mechops.Technician
	if err := r.ctx(ctx).Where("user_id = ? AND delete_marker = 0", userID).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "technician")
	}
	return &out, nil
}

// ListTechnicians 是花名册（JOIN 站点取 section / dom / site_code）。
func (r *Repo) ListTechnicians(ctx context.Context, q biz.TechnicianQuery) ([]biz.TechnicianRow, int64, error) {
	// LEFT JOIN：驻地站点被软删 / 录错时，这条档案仍要出现在花名册里（带空
	// section），否则管理员永远看不见它，也就永远修不了它。
	base := r.ctx(ctx).Table("mechops_technicians AS t").
		Joins("LEFT JOIN mechops_sites AS s ON s.id = t.home_site_id AND s.delete_marker = 0").
		Where("t.delete_marker = 0")
	if len(q.Domains) > 0 {
		base = base.Where("s.dom IN ?", q.Domains)
	}
	if q.SectionCode != "" {
		base = base.Where("s.section_code = ?", q.SectionCode)
	}
	if q.TeamCode != "" {
		base = base.Where("t.team_code = ?", q.TeamCode)
	}
	if q.OnDuty != nil {
		base = base.Where("t.on_duty = ?", *q.OnDuty)
	}
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []biz.TechnicianRow
	if err := base.Select(technicianColumns).
		Order("t.id asc").Limit(q.Page.PageSize).Offset(q.Page.Offset()).
		Scan(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ListDispatchCandidates 返回一个中心内**当班**的技术员，外加该中心的在册人数。
//
// 第二个返回值只用于区分 `no_technicians` 与 `no_on_duty` 两种空态：它们的下一步
// 动作完全不同（去登记人员 vs 去点上班按钮）。
func (r *Repo) ListDispatchCandidates(ctx context.Context, q biz.DispatchCandidateQuery) ([]biz.TechnicianRow, int64, error) {
	// INNER JOIN + section 谓词：跨中心的人**根本不出现**（候选列表是"可选项"，
	// 把不可选的东西列出来只是噪声）。
	base := r.ctx(ctx).Table("mechops_technicians AS t").
		Joins("JOIN mechops_sites AS s ON s.id = t.home_site_id AND s.delete_marker = 0").
		Where("t.delete_marker = 0").
		Where("s.section_code = ?", q.SectionCode)
	if q.Dom != "" {
		base = base.Where("s.dom = ?", q.Dom)
	} else if len(q.Domains) > 0 {
		base = base.Where("s.dom IN ?", q.Domains)
	}

	// 在册人数（不看待班状态）：先算，因为它决定空态的文案。
	var sectionTotal int64
	if err := base.Count(&sectionTotal).Error; err != nil {
		return nil, 0, err
	}

	var out []biz.TechnicianRow
	// 硬过滤 on_duty（验收原文）。注意这里**不**判 on_duty_updated_at：
	// 过期的 on_duty 属于 `stale`，要保留在候选里（降权 + 标记），不是丢掉。
	if err := base.Select(technicianColumns).
		Where("t.on_duty = ?", true).
		Order("t.id asc").
		Scan(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, sectionTotal, nil
}

// InFlightCounts 返回 user_id → 在途单数。
//
// 在途的集合写死在 biz（dispatchInFlightStatuses），**不含 resolved**：resolved 是
// "活干完了、等关单"，把它算进负荷会让关单慢的人永远排最后。走 idx_order_assignee
// （assignee_id 上已有索引），一次 GROUP BY，候选集是一个路段的人（个位数到几十）。
func (r *Repo) InFlightCounts(ctx context.Context, userIDs []uint64) (map[uint64]int, error) {
	out := make(map[uint64]int, len(userIDs))
	if len(userIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		AssigneeID uint64 `gorm:"column:assignee_id"`
		N          int    `gorm:"column:n"`
	}
	if err := r.ctx(ctx).Model(&mechops.WorkOrder{}).
		Select("assignee_id, COUNT(*) AS n").
		Where("delete_marker = 0 AND assignee_id IN ? AND status IN ?",
			userIDs, biz.DispatchInFlightStatuses()).
		Group("assignee_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.AssigneeID] = row.N
	}
	return out, nil
}

// TouchOnDuty 只刷新 on_duty_updated_at（接活自愈，设计 §4.4）。
//
// 用 UpdateColumn 而不是 Update/Updates：它跳过 autoUpdateTime 与钩子，只发
// `SET on_duty_updated_at = ?`。这条语句跑在**派单 + 开工**的热路径上，且它的
// 唯一目的是"证明此刻有人在干活"，顺手改 updated_at 会让档案的修改时间变成
// 噪声（审计看不出是谁改了档案）。
//
// 找不到行（技术员未登记）不是错误：RowsAffected == 0 时静默返回，调用方本来就
// 只记 log.Debug。
func (r *Repo) TouchOnDuty(ctx context.Context, userID uint64, at time.Time) error {
	if userID == 0 {
		return nil
	}
	return r.ctx(ctx).Model(&mechops.Technician{}).
		Where("user_id = ? AND delete_marker = 0", userID).
		UpdateColumn("on_duty_updated_at", at).Error
}
