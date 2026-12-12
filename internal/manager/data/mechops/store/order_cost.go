package store

// ---------------------------------------------------------------------------
// T-30 四列成本与 SLA 派生 —— 存储层
//
// 这个文件只有三件事，每一件都对应一条"必须在 SQL 里做"的理由：
//
//  1. UpdateOrderCost：三列成本输入 + 两列费率快照（write-once，COALESCE 落库）
//     + 一条留痕事件，**同一个事务**。
//  2. ListOrdersForSLAScan：超时扫描（三道闸），走 idx_order_sla。
//  3. CostSummary：单均成本的聚合。乘法与整数除法在 SQL 里做，乘的是**行上的
//     快照费率** —— 这是"成本不能塞 props_json"的第一条理由（JSON 里的值进
//     不了 SUM）。
//
// 三条口径与 biz/mechops/order_cost.go 逐字对应，改一处必须同时改另一处：
//   - 人工成本 = (labor_minutes * labor_rate_cent + 30) / 60（四舍五入到分）
//   - 停机损失 = downtime_minutes * downtime_loss_rate_cent
//   - 缺任何一列 → 该列按 0 参与"已知之和"，但**不进** cost_complete 的分子
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// orderSLAScanLimit 是单批升级的上限（按 sla_due_at 升序取最老的先处理）。
	//
	// 200 不是性能数字，是"一拍之内做完"的约束：升级要写工单行 + 事件，
	// 一个积压几千张单的部署第一拍不该把数据库按住。剩下的下一拍继续（每拍
	// 60s，200 张/拍 = 每小时 12000 张），积压一定会被吃干净。
	orderSLAScanLimit = 200
)

// UpdateOrderCost 写一次成本补录。
//
// 三个成本列取 `w` 里的指针值（nil = 本次不动），两列费率快照用
// `COALESCE(col, ?)` 落库：**只在行上为 NULL 时写入**。
//
// 为什么不能"先读出来判断再写"：两条并发的成本补录都会读到 NULL，都会写，
// 后写的那条就是实际生效的 —— 快照本来是"第一个写入者定下的口径"，先读再写
// 会让它变成"最后一个写入者定下的口径"。COALESCE 把这件事交给数据库的原子
// 更新，没有窗口。
func (r *Repo) UpdateOrderCost(ctx context.Context, w biz.OrderCostWrite, ev *mechops.WorkOrderEvent) error {
	if w.OrderID == 0 {
		return fmt.Errorf("%w: order id is required", errs.ErrInvalid)
	}
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		sets := make(map[string]any, 5)
		if w.LaborMinutes != nil {
			sets["labor_minutes"] = *w.LaborMinutes
		}
		if w.PartsCostCent != nil {
			sets["parts_cost_cent"] = *w.PartsCostCent
		}
		if w.ContractorCostCent != nil {
			sets["contractor_cost_cent"] = *w.ContractorCostCent
		}
		if w.LaborRateCent != nil {
			sets["labor_rate_cent"] = gorm.Expr("COALESCE(labor_rate_cent, ?)", *w.LaborRateCent)
		}
		if w.DowntimeLossRateCent != nil {
			sets["downtime_loss_rate_cent"] = gorm.Expr("COALESCE(downtime_loss_rate_cent, ?)", *w.DowntimeLossRateCent)
		}
		if len(sets) == 0 {
			return fmt.Errorf("%w: no cost column to update", errs.ErrInvalid)
		}
		// 不用 RowsAffected 判 not-found：MySQL 的默认语义是"只报真正改变的行"，
		// 写入与现值相同的成本会得到 0，那不是"单不存在"。存在性由调用方在
		// 用例层已经读过一次保证。
		if err := tx.Model(&mechops.WorkOrder{}).
			Where("id = ? AND delete_marker = 0", w.OrderID).
			Updates(sets).Error; err != nil {
			return err
		}
		if ev == nil {
			return nil
		}
		ev.OrderID = w.OrderID
		ev.CreatedAt = time.Now()
		return tx.Create(ev).Error
	})
}

// ListOrdersForSLAScan 取"已承诺时限、未升级、仍在途、确已超时"的工单。
//
// 三道闸（顺序即索引友好顺序）：
//
//	① sla_escalated_at IS NULL                  幂等主闸（走 idx_order_sla 首列）
//	② status IN (pending, assigned, processing)  仍在途
//	③ sla_due_at IS NOT NULL AND sla_due_at < now 确已超时
//
// ②③ 顺序不能反：`sla_due_at < now` 是范围谓词，放在等值/IN 之后才能让优化器
// 用上 idx_order_sla 的第二列。
//
// 状态集合从 biz 取（`OrderSLAInFlightStatuses`）而不是在这里再写一份字符串
// 数组：Go 侧升级前还要用同一份集合做二次判定，两处不一致会出现"扫出来了但
// 升级时被判成不在途"，表现是"升级数一直是 0"且没有任何报错。
func (r *Repo) ListOrdersForSLAScan(ctx context.Context, now time.Time, limit int) ([]*biz.SLAHistoryRow, error) {
	if limit <= 0 {
		limit = orderSLAScanLimit
	}
	statuses := biz.OrderSLAInFlightStatuses()
	rows := make([]*biz.SLAHistoryRow, 0, limit)
	if err := r.ctx(ctx).
		Table((mechops.WorkOrder{}).TableName()).
		Select("id, level_code, status, sla_minutes, sla_due_at").
		Where("delete_marker = 0").
		Where("sla_escalated_at IS NULL").
		Where("status IN ?", statuses).
		Where("sla_due_at IS NOT NULL AND sla_due_at < ?", now).
		Order("sla_due_at asc").
		Order("id asc").
		Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// 成本聚合的 SQL 片段。
//
// 全部写成常量并在这里拼装，而不是散落在模板字符串里：这些表达式必须与
// biz/mechops/order_cost.go 的纯函数**逐字对应**，放在一起才能一眼对照。
// `NULL = 不知道` 的口径在这里体现为 `COALESCE(col, 0)`：缺席的列按 0 参与
// "已知之和"，但仍然不满足 cost_complete。
const (
	sqlPartsCent      = "COALESCE(parts_cost_cent, 0)"
	sqlContractorCent = "COALESCE(contractor_cost_cent, 0)"
	sqlDowntimeCent   = "CASE WHEN downtime_minutes IS NULL OR downtime_loss_rate_cent IS NULL THEN 0 " +
		"ELSE downtime_minutes * downtime_loss_rate_cent END"
	// sqlCostComplete 是"四列全已知"。它**不是**"amount != 0"：0 是合法的
	// （"这次确实没花外委的钱"），NULL 才是"还不知道"。
	sqlCostComplete = "(labor_minutes IS NOT NULL AND labor_rate_cent IS NOT NULL " +
		"AND parts_cost_cent IS NOT NULL AND contractor_cost_cent IS NOT NULL " +
		"AND downtime_minutes IS NOT NULL AND downtime_loss_rate_cent IS NOT NULL)"
	// sqlRateMissing 数"有输入但没有费率快照"的单。这批单的成本算不出来，
	// 报表必须把它们单独披露，否则 avg 的可信度无从判断。
	sqlRateMissing = "((labor_minutes IS NOT NULL AND labor_rate_cent IS NULL) " +
		"OR (downtime_minutes IS NOT NULL AND downtime_loss_rate_cent IS NULL))"
)

// intDiv60 渲染"除以 60 并向下取整"的整数表达式。
//
// 为什么要按方言分支：SQLite 的 `/` 对两个整数是**截断除法**，MySQL 的 `/`
// 是**精确除法**（返回 DECIMAL）。同一条 `(a*b+30)/60` 在 SQLite 上给整数、
// 在 MySQL 上给小数，SUM 之后再去掉小数就会与"逐单四舍五入再求和"差几分钱。
// 差别很小，但它是"报表与详情页对不上"这类最难查的问题的来源。
//
// 不用 `CAST(... AS DECIMAL)`（设计 R-7 明令避免）；MySQL 用整数除法运算符
// `DIV`，SQLite 用 CAST 到 INTEGER，两边都不会引入浮点。
func (r *Repo) intDiv60(numerator string) string {
	if r.db.Dialector.Name() == "mysql" {
		return "CAST((" + numerator + ") DIV 60 AS SIGNED)"
	}
	return "CAST((" + numerator + ") / 60 AS INTEGER)"
}

// CostSummary 按 level_code 分组返回窗口内的聚合原料。
//
// 窗口切在 `closed_at` 上（半开 [From, To)），`cancelled` 永不进任何分母：
// 取消的含义是"这件事不做了"，它的停机分钟与成本都是伪数据。
//
// 返回"可加的原料"而不是平均值，理由见 ports.go 的 CostSummaryAggRow：
// 平均值必须等所有分组合并完才能算，而合并是精确的整数加法。
func (r *Repo) CostSummary(ctx context.Context, q biz.CostSummaryQuery) ([]biz.CostSummaryAggRow, error) {
	laborExpr := r.intDiv60("labor_minutes * labor_rate_cent + 30")
	sumExpr := "(" + laborExpr + " + " + sqlPartsCent + " + " + sqlContractorCent + " + " + sqlDowntimeCent + ")"

	sql := "SELECT COALESCE(level_code, '') AS level_code, " +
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
		"FROM " + (mechops.WorkOrder{}).TableName() + " " +
		"WHERE delete_marker = 0 AND status <> 'cancelled' " +
		"AND closed_at IS NOT NULL AND closed_at >= ? AND closed_at < ?"

	args := []any{q.From, q.To}
	if len(q.Domains) > 0 {
		// Domains 为空**不等于**"不限"：fail-closed 由 biz 层用 domFilter 给出
		// `[""]` 表达（与 NoiseRows / ScanShadow 同口径）。
		sql += " AND dom IN ?"
		args = append(args, q.Domains)
	}
	sql += " GROUP BY level_code ORDER BY level_code"

	rows := make([]biz.CostSummaryAggRow, 0, 4)
	if err := r.ctx(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
