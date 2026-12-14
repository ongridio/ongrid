package store

// T-34 / FR-501 巡检的读写侧（mechops_inspection_plans / mechops_inspection_runs，
// 第 29、30 张表；T-32 之后全库共 30 张）。
//
// 一个文件一个关注点：本文件只做"计划与执行事实的存取"，判定与派生全在
// biz/mechops/inspection*.go。三条口径写死在这里：
//
//  1. **`last_scheduled_at` 只增不减**（AdvancePlanSchedule 的 WHERE 里带
//     `last_scheduled_at < ?`）。它是"最多补一次"的唯一依据：能往后改一次就等于
//     能静默跳过一整个周期，能往前改一次就等于能立刻造一次重复补跑。
//  2. **`CreateScheduledRun` 是一个事务**。建 run 与推进基线必须同生共死：分开
//     写时"建了 run 没推进"会让下一拍再建一条（同一时间点补 N 次），而"推进了
//     没建 run"会让这个周期永远没有报告。
//  3. **`ReapStaleRunningRuns` 返回受影响行数**。只返回 error 的话"扫到了但一行
//     都没动"与"根本没扫到"无法区分。
//
// UpdatePlan 的白名单**不含 last_scheduled_at**：人工不可改（PATCH 也不接受它）。

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证 *Repo 实现新端口（bootstrap 把同一个 *Repo 交给所有消费方，
// 少一个方法只会在打二进制时才暴露 —— 而 manager 二进制在没装 cgo 的机器上
// 根本打不出来）。
var _ biz.InspectionRepo = (*Repo)(nil)

// ---------------------------------------------------------------------------
// 计划
// ---------------------------------------------------------------------------

// forceDefaultBool 补写"零值但列有数据库默认值"的布尔列。
//
// ⚠️ 这是本仓最容易踩的一处 GORM 行为：`default:true` 的布尔列在 Create 时，
// **零值（false）会被从 INSERT 里省略**，于是数据库的 `DEFAULT true` 生效 ——
// 一份刚建好的 `enabled:false` 计划立刻变成启用状态，而且没有任何报错；一条
// `dry_run:false` 的 run 会变成演练记录。
//
// 为什么不用 Select 强制列名：GORM 的 `ConvertToCreateValues` 对有默认值的字段
// 直接跳过，selectColumns 也救不了（实测）。所以插完补一条 UPDATE：只有真的
// 需要写 false 时才多一次语句，正常路径（true）零开销。
func (r *Repo) forceDefaultBool(ctx context.Context, table string, id uint64, columns []string) error {
	if id == 0 || len(columns) == 0 {
		return nil
	}
	patch := make(map[string]any, len(columns)+1)
	for _, c := range columns {
		patch[c] = false
	}
	patch["updated_at"] = time.Now()
	return r.ctx(ctx).Table(table).Where("id = ?", id).Updates(patch).Error
}

// CreatePlan 插入一份计划；plan_code 撞 uk_insp_plan_code 时返回 errs.ErrConflict。
//
// **绝不 upsert**：upsert 会换掉别人的 cron 与 scope，而"计划被静默改掉"这件事
// 在巡检域里非常危险（该看的设备突然不看了，报表上只表现为"报告变少了"）。
func (r *Repo) CreatePlan(ctx context.Context, p *mechops.InspectionPlan) error {
	if p == nil {
		return fmt.Errorf("%w: nil inspection plan", errs.ErrInvalid)
	}
	// ⚠️ 必须在 Create **之前**取值：GORM 在 SQLite 上用 RETURNING 回读带默认值
	// 的列，Create 之后 p.Enabled 已经被改写成 true 了（这正是这个坑的第二层）。
	enabled, id := p.Enabled, uint64(0)
	if err := r.ctx(ctx).Create(p).Error; err != nil {
		return uniqueViolation(err)
	}
	id = p.ID
	// `enabled` 的 DDL 默认值是 true（设计 §9.1）。要建一份"建好先别跑"的计划
	// 就必须补这一条，否则它会被静默写成启用。
	var off []string
	if !enabled {
		off = append(off, "enabled")
	}
	if err := r.forceDefaultBool(ctx, mechops.InspectionPlan{}.TableName(), id, off); err != nil {
		return err
	}
	// 第三层：RETURNING 已经把结构体字段改写成 true，而**调用方会拿这个结构体
	// 去渲染响应、去写审计**。不写回的话，库里是 0、API 和审计里是 true ——
	// 前端因此显示"已启用、下次 09:00 跑"，而实际上它永不触发。
	p.Enabled = enabled
	return nil
}

// UpdatePlan 整行改写白名单列。
//
// 白名单里**没有 last_scheduled_at**，也没有 plan_code：
//   - last_scheduled_at 是调度器自己的状态（同 T-30 的"派生值不落库"反向纪律：
//     它是**决策依据**，所以落库，但只能由调度器写）；
//   - plan_code 是业务键，改了等于换了一个计划（历史 run 的 plan_id 还指过来，
//     但"上一版计划长什么样"再也对不上）。
func (r *Repo) UpdatePlan(ctx context.Context, p *mechops.InspectionPlan) error {
	if p == nil || p.ID == 0 {
		return fmt.Errorf("%w: inspection plan id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.InspectionPlan{}).
		Where("id = ? AND delete_marker = 0", p.ID).
		Updates(map[string]any{
			"name":                 p.Name,
			"cron_spec":            p.CronSpec,
			"scope_json":           p.ScopeJSON,
			// T-51 P1-3：dom 也在白名单里 —— 中心可以被搬迁（biz 已把"新中心
			// 必须在授权范围内 + 既有 scope 必须落在新中心内"重判过一次）。
			// 漏写这一列的症状是"改了 dom 但 PATCH 200 后还是原来的中心"。
			"dom":                  p.Dom,
			"check_items_json":     p.CheckItemsJSON,
			"enabled":              p.Enabled,
			"write_verify_enabled": p.WriteVerifyEnabled,
			"updated_at":           time.Now(),
		})
	if res.Error != nil {
		return uniqueViolation(res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: inspection plan", errs.ErrNotFound)
	}
	return nil
}

// GetPlan 按主键点查；不存在返回 errs.ErrNotFound。
func (r *Repo) GetPlan(ctx context.Context, id uint64) (*mechops.InspectionPlan, error) {
	var out mechops.InspectionPlan
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "inspection plan")
	}
	return &out, nil
}

// ListPlans 是计划列表（只按 enabled 过滤；section_code 在 biz 里过滤）。
//
// **不分页**：计划是十级（设计 §9.2）。按 id 升序让"同一次列表的两次读"顺序
// 一致（前端按这个顺序渲染，不排序就地比较会闪）。
func (r *Repo) ListPlans(ctx context.Context, q biz.InspectionPlanQuery) ([]*mechops.InspectionPlan, error) {
	db := r.ctx(ctx).Model(&mechops.InspectionPlan{}).Where("delete_marker = 0")
	if q.Enabled != nil {
		db = db.Where("enabled = ?", *q.Enabled)
	}
	// T-51 P1-3：中心维度直接落在计划自己的 dom 列上。`dom=''` 的未归属计划
	// 对**任何人**不可见（含超管，D-6）—— 见 dom_scope.go 的 applyDomColumn。
	db = applyDomColumn(db, "dom", q.Doms)
	var out []*mechops.InspectionPlan
	if err := db.Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// MaxPlanUpdatedAt 是**全部计划**（含停用、含软删）的 max(updated_at)。
//
// `Unscoped()` 是关键：GORM 的软删作用域会加 `delete_marker = 0`，而 H5 的版本
// 信号必须把"被停用/被软删的计划"也算进去，否则"把最新的那份停用"不会改变信号，
// 现场会继续按它执行到本地 TTL 到期（T-39 P2-1）。
//
// 为什么是 `ORDER BY updated_at DESC LIMIT 1` 而不是 `MAX(updated_at)`：
// `MAX()` 聚合后的列在 SQLite 上丢了声明类型，扫进 `time.Time` 要依赖驱动把它
// 当文本解析；取一行的做法两个方言都是原生 datetime 列，不需要任何类型假设。
// 计划是十级，多读一行的代价可以忽略。
func (r *Repo) MaxPlanUpdatedAt(ctx context.Context) (time.Time, error) {
	var rows []time.Time
	if err := r.ctx(ctx).Model(&mechops.InspectionPlan{}).Unscoped().
		Order("updated_at desc").Limit(1).
		Pluck("updated_at", &rows).Error; err != nil {
		return time.Time{}, err
	}
	if len(rows) == 0 {
		return time.Time{}, nil
	}
	return rows[0], nil
}

// ListEnabledPlans 是调度 pass 的入口（enabled=1 且未软删），走 idx_insp_plan_enabled。
func (r *Repo) ListEnabledPlans(ctx context.Context) ([]*mechops.InspectionPlan, error) {
	var out []*mechops.InspectionPlan
	if err := r.ctx(ctx).Model(&mechops.InspectionPlan{}).
		Where("enabled = ? AND delete_marker = 0", true).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// AdvancePlanSchedule 把 last_scheduled_at 推到 at（**只增不减**）。
//
// WHERE 里的 `(last_scheduled_at IS NULL OR last_scheduled_at < ?)` 不是优化，
// 是正确性：允许回退会让"最多补一次"变成"每次 tick 都补一次"（把基线改回过去
// 就等于重新打开那段窗口）。
func (r *Repo) AdvancePlanSchedule(ctx context.Context, planID uint64, at time.Time) error {
	if planID == 0 {
		return fmt.Errorf("%w: inspection plan id is required", errs.ErrInvalid)
	}
	return r.ctx(ctx).Model(&mechops.InspectionPlan{}).
		Where("id = ? AND delete_marker = 0", planID).
		Where("last_scheduled_at IS NULL OR last_scheduled_at < ?", at).
		Updates(map[string]any{"last_scheduled_at": at, "updated_at": time.Now()}).Error
}

// ---------------------------------------------------------------------------
// 执行事实
// ---------------------------------------------------------------------------

// CreateRun 插入一条 run。撞 uk_insp_run_code / uk_insp_run_client_op 时返回
// errs.ErrConflict —— 调用方据此区分"并发补传"（回既有 run）与真失败。
func (r *Repo) CreateRun(ctx context.Context, run *mechops.InspectionRun) error {
	if run == nil {
		return fmt.Errorf("%w: nil inspection run", errs.ErrInvalid)
	}
	// 同 CreatePlan：值必须在 Create 之前取（GORM 会回读默认值覆盖结构体）。
	dryRun := run.DryRun
	if err := r.ctx(ctx).Create(run).Error; err != nil {
		return uniqueViolation(err)
	}
	// `dry_run` 的 DDL 默认值是 true（设计 §9.1）。本期只能为 true，但测试要
	// 构造 dry_run=false 的 fixture，而 GORM 会把 false 省略掉（见 forceDefaultBool）。
	var off []string
	if !dryRun {
		off = append(off, "dry_run")
	}
	if err := r.forceDefaultBool(ctx, mechops.InspectionRun{}.TableName(), run.ID, off); err != nil {
		return err
	}
	// 同 CreatePlan 的第三层：调用方拿这个结构体去渲染响应与写审计，不回写就会
	// 出现"库里 dry_run=0、API 说 true" —— 将来去掉 400 那道锁之后，一条**真下发**
	// 的记录会在 API 与审计里显示成演练。
	run.DryRun = dryRun
	return nil
}

// CreateScheduledRun 在一个事务里建 run 并推进 last_scheduled_at。
//
// 顺序是"先建 run、再推进基线"：反过来的话，推进成功而建 run 失败会让这个周期
// **永远没有报告**（窗口已经关上了），而现在的顺序最坏是"建了 run 但基线没动"
// —— 那只会让下一拍再试一次，然后撞 uk_insp_run_code 被挡住（幂等）。
func (r *Repo) CreateScheduledRun(ctx context.Context, run *mechops.InspectionRun, at time.Time) error {
	if run == nil || run.PlanID == 0 {
		return fmt.Errorf("%w: inspection run needs a plan", errs.ErrInvalid)
	}
	dryRun := run.DryRun // Create 之后会被默认值回读覆盖（见 CreatePlan）
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(run).Error; err != nil {
			return uniqueViolation(err)
		}
		if !dryRun {
			// 同 CreateRun：`dry_run` 有 default:true，false 会被省略。
			if err := tx.Table(mechops.InspectionRun{}.TableName()).Where("id = ?", run.ID).
				Update("dry_run", false).Error; err != nil {
				return err
			}
		}
		return tx.Model(&mechops.InspectionPlan{}).
			Where("id = ? AND delete_marker = 0", run.PlanID).
			Where("last_scheduled_at IS NULL OR last_scheduled_at < ?", at).
			Updates(map[string]any{"last_scheduled_at": at, "updated_at": time.Now()}).Error
	})
	if err != nil {
		return err
	}
	// 事务外回写：调用方（loop 的日志、测试的断言）看到的值必须与库里一致。
	run.DryRun = dryRun
	return nil
}

// GetRun 按主键点查；不存在返回 errs.ErrNotFound。
func (r *Repo) GetRun(ctx context.Context, id uint64) (*mechops.InspectionRun, error) {
	var out mechops.InspectionRun
	if err := r.ctx(ctx).Where("id = ?", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "inspection run")
	}
	return &out, nil
}

// GetRunByClientOpID 解析现场端的幂等键（T-27 同款，走 uk_insp_run_client_op）。
func (r *Repo) GetRunByClientOpID(ctx context.Context, opID string) (*mechops.InspectionRun, error) {
	var out mechops.InspectionRun
	if err := r.ctx(ctx).Where("client_op_id = ?", opID).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "inspection run")
	}
	return &out, nil
}

// ListRuns 是执行历史（调用方负责把 report_md 从响应里去掉）。
//
// 三条过滤全部下推到 SQL（状态/TEXT 列的过滤一旦挪到 Go，分页数就对不上：
// 页大小按 SQL 行数算，丢掉的行会让"第 2 页"看起来空着）。
func (r *Repo) ListRuns(ctx context.Context, q biz.InspectionRunQuery) ([]*mechops.InspectionRun, int64, error) {
	db := r.ctx(ctx).Model(&mechops.InspectionRun{})
	if q.PlanID > 0 {
		db = db.Where("plan_id = ?", q.PlanID)
	}
	if q.State != "" {
		db = db.Where("state = ?", q.State)
	}
	if q.From != nil {
		db = db.Where("started_at >= ?", *q.From)
	}
	if q.To != nil {
		db = db.Where("started_at < ?", *q.To)
	}
	// T-51 P1-3：run 没有 dom 列，中心从计划继承（plan_id → 计划.dom）。
	//
	// 用**子查询**而不是 JOIN：计划被软删时它的 run 仍然是既已发生的事实，
	// 子查询不带 delete_marker 就没有"计划删了、历史跟着消失"这回事（既有
	// 语义）。三态与派生一侧一致（超管不加谓词）。
	db = applyPlanDomSubquery(db, q.Doms)
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.InspectionRun
	if err := db.Order("started_at desc, id desc").
		Limit(q.PageSize).Offset(q.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// MergeRunResults 把合并后的结果条件写回 run（T-39 的 CAS）。
//
// 一条语句就是全部的并发保证：
//
//	UPDATE mechops_inspection_runs
//	SET results_json=?, state=?, report_md=?, finished_at=?, updated_at=?
//	WHERE id=? AND results_json=?
//
// `AND results_json = ?` 里是调用方**读到的那一版原文**。两个人同时合并时，
// 第二个人的 WHERE 匹配不到（第一人已经把原文换掉了）→ RowsAffected=0 →
// 上层重读-重合并-重写一次。这就是"合并不丢别人的结论"的全部机制。
//
// 为什么不用事务包住"读-改-写"：读了再写仍然存在窗口，要关掉窗口只能靠条件写
// （CAS）或行锁；而 SQLite 没有 `SELECT ... FOR UPDATE`，行锁在 MySQL 上也只有
// 在事务里才成立 —— 两边写法会分叉。CAS 是唯一在两方言上同形的方案。
//
// ⚠️ `RowsAffected==0` 的**双重含义**在这里被有意收窄：本轮上游只在"确实要改
// results_json"时才会调用（全部 code 都被人做过时 biz 直接返回、不写库），
// 所以 0 只能是"条件不成立"，不会是"值没变"（MySQL 不开 CLIENT_FOUND_ROWS 时
// 改同值也返回 0）。这条前提写在这里，因为它是这个判断成立的全部依据。
func (r *Repo) MergeRunResults(ctx context.Context, w biz.MergeRunResultsWrite) (int64, error) {
	if w.RunID == 0 {
		return 0, fmt.Errorf("%w: inspection run id is required", errs.ErrInvalid)
	}
	now := time.Now()
	res := r.ctx(ctx).Model(&mechops.InspectionRun{}).
		Where("id = ? AND results_json = ?", w.RunID, w.ExpectResultsJSON).
		Updates(map[string]any{
			"results_json": w.ResultsJSON,
			"state":        w.State,
			"report_md":    w.ReportMd,
			"finished_at":  w.FinishedAt,
			"updated_at":   now,
		})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// ReapStaleRunningRuns 把 `started_at < cutoff AND state='running'` 的 run 推到
// aborted(timeout_reaped)，并盖上 finished_at。
//
// 一条 UPDATE 而不是"查出来逐条改"：回收是一个"越早做完越好"的安全性动作，
// 逐条写会让卡住的 run 在回收期间继续被别的读路径当成"在跑"。
func (r *Repo) ReapStaleRunningRuns(ctx context.Context, cutoff time.Time, reason string) (int64, error) {
	now := time.Now()
	res := r.ctx(ctx).Model(&mechops.InspectionRun{}).
		Where("state = ? AND started_at < ?", mechops.InspectionRunning, cutoff).
		Updates(map[string]any{
			"state":        mechops.InspectionAborted,
			"abort_reason": reason,
			"finished_at":  now,
			"updated_at":   now,
		})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// applyPlanDomSubquery 是"runs 经 plan_id 继承中心"的谓词（T-51 P1-3）。
//
//	dom == nil        → plan_id IN (SELECT id FROM ... WHERE dom <> '')（超管：不限中心，未归属仍不可见）
//	dom 非 nil 且为空 → 1 = 0
//	dom 非 nil 有元素 → plan_id IN (SELECT id FROM mechops_inspection_plans
//	                              WHERE dom <> '' AND dom IN (?))
//
// 子查询里**不带 delete_marker**：计划被软删不影响它的 run —— run 是既已发生
// 的事实（与"计划删了、历史跟着消失"相比，这是既有语义）。
func applyPlanDomSubquery(db *gorm.DB, doms []string) *gorm.DB {
	if doms == nil {
		// 超管：不限中心，但未归属计划（dom='')的 run 仍然匹配不到（D-6）。
		return db.Where("plan_id IN (SELECT id FROM mechops_inspection_plans WHERE dom <> '')")
	}
	if len(doms) == 0 {
		return db.Where("1 = 0")
	}
	return db.Where("plan_id IN (SELECT id FROM mechops_inspection_plans "+
		"WHERE dom <> '' AND dom IN ?)", doms)
}
