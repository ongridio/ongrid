package store

// ---------------------------------------------------------------------------
// T-50 周期报表的存储侧（FR-705）
//
// 本文件是 biz/mechops.ReportRunRepo 的唯一 GORM 实现，外加一条**成本分组**
// 查询（单均成本按 FA / 中心 / 供应商）。四条纪律：
//
//  1. **唯一冲突一律走 uniqueViolation**（→ errs.ErrConflict）。`uk_mrrun_period`
//     是「同周期不产生第二行」的幂等锚点：调用方靠"插入失败再回读"判定幂等，
//     不是"先查后写"。
//  2. **这条表有 UPDATE 路径**（与快照表相反）：跑批是一次**过程**，状态会前进
//     （pending → ready / failed）。快照是结论，所以它没有 UPDATE。
//  3. **只写可变列**（Select 白名单）。`report_type` / `period_key` / `scope_key`
//     是唯一键，改它等于换一条跑批 —— 不提供。
//  4. **跨方言三禁**照旧（不解析 JSON、不用方言日期函数、不用 CAST）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证 *Repo 实现 T-50 的跑批端口。
var _ biz.ReportRunRepo = (*Repo)(nil)

// InsertRun 插入一条跑批行。
//
// 撞 `uk_mrrun_period(report_type, period_key, scope_key)` → errs.ErrConflict。
// 这条冲突**不是错误**，是幂等分支的入口：调用方回读既有行，决定"这是我
// 自己那一行（采纳）"还是"同周期已经有别人跑过了（不产生第二行）"。
func (r *Repo) InsertReportRun(ctx context.Context, run *mechops.ReportRun) error {
	if run == nil {
		return errors.New("mechops store: nil report run")
	}
	if run.ReportType == "" || run.PeriodKey == "" || run.ScopeKey == "" {
		return fmt.Errorf("%w: report_type / period_key / scope_key are required", errs.ErrInvalid)
	}
	if run.Status == "" {
		run.Status = mechops.ReportRunPending
	}
	if err := r.ctx(ctx).Create(run).Error; err != nil {
		return uniqueViolation(err)
	}
	return nil
}

// runMutableColumns 是 UpdateRun 的列白名单。
//
// 三个唯一键列（report_type / period_key / scope_key）与 created_by / created_at
// **不在里面**：改它们等于换一条跑批（"谁在什么时候为哪个周期跑的"这个事实
// 不能被改写）。`avail_clipped` 与 `perf_locked` 也不可变 —— 它们是"生成那一刻
// 的口径"，读时重算会让一份三个月前的报表今天开始显示"当时分母不全"。
var runMutableColumns = []string{
	"schedule_id", "report_id", "status", "error_msg",
	"delivery_state", "delivery_json", "redeliver_count",
	"generated_at", "updated_at",
}

// UpdateRun 回填状态 / 产物 id / 投递结果。
//
// 用 `Select(白名单).Updates(struct)` 而不是 `Updates(struct)`：后者在 GORM 里
// **跳过零值**，于是"把 error_msg 清空"与"把 redeliver_count 归零"永远写不进去，
// 而那两个动作恰恰是重发与重试会做的。
func (r *Repo) UpdateReportRun(ctx context.Context, run *mechops.ReportRun) error {
	if run == nil || run.ID == 0 {
		return fmt.Errorf("%w: report run id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.ReportRun{}).
		Where("id = ?", run.ID).
		Select(runMutableColumns).
		Updates(run)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		// 0 行 = 这条跑批不存在（本表没有软删，所以不存在"被删掉了"的情形）。
		return fmt.Errorf("%w: report run %d", errs.ErrNotFound, run.ID)
	}
	return nil
}

// GetRun 点查。
func (r *Repo) GetReportRun(ctx context.Context, id uint64) (*mechops.ReportRun, error) {
	var row mechops.ReportRun
	if err := r.ctx(ctx).Where("id = ?", id).Take(&row).Error; err != nil {
		return nil, notFoundOr(err, fmt.Sprintf("report run %d", id))
	}
	return &row, nil
}

// LatestRun 按唯一键点查；**没找到返回 (nil, nil)**。
//
// 为什么不是 not-found 错误：这个方法只被"插入撞唯一之后回读"调用，而
// not-found 在那种上下文里意味着"刚刚冲突的那一行不见了" —— 把它当业务错误
// 会把幂等分支变成 500。
func (r *Repo) LatestReportRun(ctx context.Context, reportType, periodKey, scopeKey string) (*mechops.ReportRun, error) {
	var row mechops.ReportRun
	err := r.ctx(ctx).
		Where("report_type = ? AND period_key = ? AND scope_key = ?", reportType, periodKey, scopeKey).
		Take(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// ListRuns 分页列表。过滤项零值 = 不过滤；ScopeKeys **非 nil** 时按范围过滤
// （空切片 = 什么都看不见，fail-closed）。
func (r *Repo) ListReportRuns(ctx context.Context, q biz.ReportRunQuery) ([]*mechops.ReportRun, int64, error) {
	q.Page.Normalize()
	base := r.ctx(ctx).Model(&mechops.ReportRun{})
	if q.ReportType != "" {
		base = base.Where("report_type = ?", q.ReportType)
	}
	if q.PeriodKey != "" {
		base = base.Where("period_key = ?", q.PeriodKey)
	}
	if q.Status != "" {
		base = base.Where("status = ?", q.Status)
	}
	if q.ScopeKeys != nil {
		if len(q.ScopeKeys) == 0 {
			return nil, 0, nil
		}
		base = base.Where("scope_key IN ?", q.ScopeKeys)
	}
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return nil, 0, nil
	}
	rows := make([]*mechops.ReportRun, 0, q.Page.PageSize)
	if err := base.Order("id DESC").Limit(q.Page.PageSize).Offset(q.Page.Offset()).
		Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// GroupClosedOrderCosts 按一个口径分组返回窗口内的成本聚合原料。
//
// 口径（fa / dom / vendor）与 `CostSummary` **共用同一组 SQL 表达式常量**
// （sqlCostComplete / sqlPartsCent / sqlContractorCent / sqlDowntimeCent /
// sqlRateMissing 与 intDiv60）与同一段 WHERE —— 这不是省事，是那条验收的要求：
// 「同一窗口下 `/reports/cost-analysis` 的 overall 与 `/orders/cost-summary` 的
// overall **逐字段相等**」。两份表达式一漂，这两个数就会差几分钱，而几分钱在
// 成本报表上正是最容易被质疑、最难解释的一类差异。
//
// 分组键别名成 `level_code`：这样可以直接扫进 `CostSummaryAggRow` 而不必复制
// 一份字段完全相同的结构体（17 个字段 × 2 份，第二份迟早与第一份不同步）。
// `LevelCode` 在这里承载的是**分组键**（`fa:12` / `dom:G3` / 供应商名），
// 不是告警级别 —— 名字是历史，值由调用方按 group_by 解释。
func (r *Repo) GroupClosedOrderCosts(ctx context.Context, q biz.PerfCostQuery) ([]biz.CostSummaryAggRow, error) {
	groupExpr, ok := costGroupExpr(q.GroupBy)
	if !ok {
		return nil, fmt.Errorf("%w: group_by must be fa / dom / vendor", errs.ErrInvalid)
	}
	laborExpr := r.intDiv60("labor_minutes * labor_rate_cent + 30")
	sumExpr := "(" + laborExpr + " + " + sqlPartsCent + " + " + sqlContractorCent + " + " + sqlDowntimeCent + ")"

	// 分组键**先算在派生表里再 GROUP BY 列名**（D-02 / FR-705）。
	//
	// 为什么不能把分组表达式直接写进 GROUP BY（原来的形状）：vendor 口径的
	// 分组表达式是一个带外层列引用的标量子查询
	// （`WHERE r.id = mechops_work_orders.primary_resource_id`）。MySQL 8 在
	// sql_mode=only_full_group_by 下报 1055 —— "SELECT list 里的 nonaggregated
	// column primary_resource_id 不在 GROUP BY 里"。它给不出这条函数依赖：
	// 子查询里的外层列不算"聚合外的裸列"，而 MySQL 不接受把整个标量子查询当
	// 分组键。47 上 cost-analysis?group_by=vendor 因此 500，BuildPeriodReport
	// 循环 fa/dom/vendor 三口径一遍，vendor 一红**整份报表 failed**（四类报表
	// 100% 生成不出来）。
	//
	// 改法：内层把分组键（外加它要用到的所有列）先投影成列 `cost_group_key`，
	// 外层只按这一列分组。两个方言都合法：
	//   * MySQL：内层 select list 里有子查询 ⇒ 派生表不会被 merge 进外层
	//     （derived_merge 的排除条件之一就是 select list 含子查询），于是 1055
	//     的判定对象变成"派生表的列"，不再有非聚合列的问题；
	//   * SQLite：派生表本来就没有这个限制。
	// 三口径走同一段 SQL，聚合表达式（sqlCostComplete / sqlPartsCent / …）逐字
	// 未动 —— 那是"分组表加起来 = overall"的前提。
	//
	// 别名用 cost_group_key 而不是 level_code：mechops_work_orders 自己就有一列
	// level_code（P1..P4），内层 `SELECT *, … AS level_code` 会让派生表出现两个
	// 同名列，MySQL 直接报 Duplicate column name。
	inner := "SELECT *, " + groupExpr + " AS cost_group_key FROM " + (mechops.WorkOrder{}).TableName() + " " +
		"WHERE delete_marker = 0 AND status <> 'cancelled' " +
		"AND closed_at IS NOT NULL AND closed_at >= ? AND closed_at < ?"
	args := []any{q.From, q.To}
	if len(q.Domains) > 0 {
		inner += " AND dom IN ?"
		args = append(args, q.Domains)
	}

	sql := "SELECT cost_group_key AS level_code, " +
		"COUNT(*) AS orders_total, " +
		"COALESCE(SUM(CASE WHEN status = 'closed' THEN 1 ELSE 0 END), 0) AS orders_closed, " +
		"COALESCE(SUM(CASE WHEN " + sqlCostComplete + " THEN 1 ELSE 0 END), 0) AS orders_cost_complete, " +
		"COALESCE(SUM(CASE WHEN " + sqlCostComplete + " THEN 0 ELSE 1 END), 0) AS orders_cost_pending, " +
		"COALESCE(SUM(CASE WHEN " + sqlRateMissing + " THEN 1 ELSE 0 END), 0) AS orders_rate_missing, " +
		"COALESCE(SUM(CASE WHEN " + sqlCostComplete + " THEN " + sumExpr + " ELSE 0 END), 0) AS sum_complete_cent, " +
		"COALESCE(SUM(" + sumExpr + "), 0) AS sum_known_cent, " +
		"COALESCE(SUM(" + laborExpr + "), 0) AS labor_cent, " +
		"COALESCE(SUM(" + sqlPartsCent + "), 0) AS parts_cent, " +
		"COALESCE(SUM(" + sqlContractorCent + "), 0) AS contractor_cent, " +
		"COALESCE(SUM(" + sqlDowntimeCent + "), 0) AS downtime_cent " +
		"FROM (" + inner + ") AS cost_group " +
		// 排序在 SQL 里做（按成本合计降序）：Top N 要在 Go 侧切，但顺序必须由
		// 数据库给定 —— 用 map 遍历序去切 Top N 会得到随机的"前 10 名"。
		"GROUP BY cost_group_key ORDER BY sum_complete_cent DESC, cost_group_key ASC"

	rows := make([]biz.CostSummaryAggRow, 0, 8)
	if err := r.ctx(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// costGroupExpr 是三个口径的分组表达式（**三个都有兜底桶**）。
//
// 兜底桶的存在是「Σ 分组 = overall」的前提：`fa_id` 为 NULL 的单（现场报修 /
// 台账整改）若不落进一个可见的桶，它们的成本就会从分组表里消失，而 overall 里
// 有 —— 于是"三张表加起来不等于 overall"。
//
// `fa:<id>` 这种带前缀的键而不是裸 id：三个口径的行会并排出现在同一份 Markdown
// 里，`12` 与 `G3` 混在一个词表里读不出含义。**前缀与哨兵串在 biz 侧加**：
// SQL 里拼字符串要 `||`（SQLite）或 `CONCAT()`（MySQL），而这里是两种方言两种
// 写法 —— 跨方言铁律下，字符串归一属于 biz 的纯函数。
func costGroupExpr(groupBy string) (string, bool) {
	switch groupBy {
	case biz.CostGroupByFA:
		// fa_id 是 bigint；NULL → 0（0 不可能是真实 id，自增主键从 1 开始）。
		return "COALESCE(fa_id, 0)", true
	case biz.CostGroupByDom:
		return "COALESCE(dom, '')", true
	case biz.CostGroupByVendor:
		// 供应商在 mechops_resources，只能在 work_orders 上开一个**标量子查询**
		// 取（不是一个 JOIN）：共享的那组表达式常量用的是不带表别名的列名
		// （status / dom / delete_marker 在两张表上都有），一旦 JOIN 进来就会
		// 变成"ambiguous column name"。标量子查询与 LEFT JOIN 语义等价
		// （查不到 → NULL → COALESCE 成空串 → 未登记供应商桶），且不动列名。
		return "COALESCE((SELECT r.vendor FROM mechops_resources r " +
			"WHERE r.id = mechops_work_orders.primary_resource_id AND r.delete_marker = 0), '')", true
	}
	return "", false
}
