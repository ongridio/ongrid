package mechops

// ---------------------------------------------------------------------------
// T-30 工单四列成本与 SLA 派生（FR-406）——纯函数与闭集
//
// 这个文件里**只有**纯函数、闭集与常量：没有任何 IO，也不 import 存储端口。
// 目的是让"成本怎么算""SLA 怎么判"这两件事可以逐分、逐条断言，而不是埋在
// 一个需要数据库才能跑的用例里。
//
// 五条口径写在这里，改之前先读：
//
//  1. **金额一律整数分**（*_cent int64），全链路不出现 float / decimal。
//  2. **工时一律整数分钟**（*_minutes int），与 downtime_minutes 同单位。
//     T-40 的界面按小时显示，×60 的换算只发生在 handler 一处。
//  3. **NULL = 还不知道，0 = 确实为零**。任何"未填当 0"的写法都是 bug：
//     它会让单均成本系统性偏低，而且不报错（R-1）。
//  4. **派生值不落库**（四个金额、总成本、sla_state）。能落库的只有"输入"
//     （labor_minutes / parts_cost_cent / contractor_cost_cent）与"快照"
//     （两列费率、sla_minutes / sla_due_at / sla_escalated_at）。
//     总成本不存列，所以"四列之和与总成本对不上"这种 bug 在结构上不存在。
//  5. **可复算 = 只读工单行上的列重算**，不读 system_settings、不读任何其它
//     表。这正是"存快照而非存金额"的用途，也是最容易被误读成"能再算一次"的
//     那一条。
// ---------------------------------------------------------------------------

import (
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 上限与窗口常量
// ---------------------------------------------------------------------------

const (
	// OrderLaborMinutesMax 是一张工单允许记录的工时上限（分钟）= 14 天。
	//
	// 它挡的不是"恶意"，是"单位填错"：把 8 小时填成 8 分钟没事，把 480 写成
	// 480 小时（= 28800 分钟）会让单均成本凭空多出 20 倍，而报表上只是一个
	// 数字大了一点。14 天足够覆盖任何真实的一次抢修（含跨班次）。
	OrderLaborMinutesMax = 20160

	// OrderCostMaxCent 是三条金额输入（备件 / 外委）与两列费率的单值上限：
	// 1_000_000_000 分 = 1000 万元。
	//
	// 上限存在的理由与工时相同：一个多了两个零的输入会静默污染整月报表。
	// 1000 万元对单张工单是"不可能但也不至于误伤"的量级（一次重大事故的
	// 外委抢修可以到十万级）。
	OrderCostMaxCent int64 = 1_000_000_000

	// CostSummaryDefaultWindowDays 是 GET /orders/cost-summary 的默认窗口
	// （近 30 天，按 closed_at）。可传参覆盖（Q-4）。
	CostSummaryDefaultWindowDays = 30

	// CostSummaryMaxWindowDays 是窗口上限（一年）。
	//
	// 存在的理由不是性能，是**误读**：一年以上的"单均成本"把价格口径变迁、
	// 费率调整、组织变动揉成一个数，它没有解释力。
	CostSummaryMaxWindowDays = 366
)

// ---------------------------------------------------------------------------
// blocker 闭集（对外契约，不要改名）
// ---------------------------------------------------------------------------

const (
	// CostBlockerLaborMinutes：有人填了工时之外的东西，但工时还是 NULL。
	CostBlockerLaborMinutes = "labor_minutes_missing"
	// CostBlockerLaborRate：有工时但没有费率快照 → 人工成本算不出来。
	//
	// 这一条最容易漏：NULL 费率乘任何工时都"等于 0"，若把它当 0 算出一个人工
	// 成本，报表看起来完全正常。所以必须显式变成 blocker。
	CostBlockerLaborRate = "labor_rate_missing"
	// CostBlockerPartsCost：没有备件金额，且这张单**没有**领用事件。
	CostBlockerPartsCost = "parts_cost_missing"
	// CostBlockerPartsCostPending：没有备件金额，但**有**领用事件。
	//
	// 本期 mechops_spare_parts 没有单价列、part_issued 事件只带 qty，所以
	// "领了件却没记钱"必然发生。这条 blocker 把"安静的 0"变成"响的缺口"，
	// 是 R-1 的第 2 道机制。
	CostBlockerPartsCostPending = "parts_cost_pending"
	// CostBlockerContractorCost：外委金额未填。
	CostBlockerContractorCost = "contractor_cost_missing"
	// CostBlockerDowntimeMinutes：停机分钟数还没算出来（单未恢复）。
	CostBlockerDowntimeMinutes = "downtime_minutes_missing"
	// CostBlockerDowntimeRate：有停机分钟数但没有损失费率快照。
	CostBlockerDowntimeRate = "downtime_rate_missing"
)

// ---------------------------------------------------------------------------
// SLA 闭集
// ---------------------------------------------------------------------------

const (
	// SLAStateMet：在承诺时限内处置完（resolved_at <= sla_due_at）。
	SLAStateMet = "met"
	// SLAStateBreached：超时。**包括"还没恢复但已经超时"**（在途的违规）。
	SLAStateBreached = "breached"
	// SLAStateRunning：在途且还没超时。
	SLAStateRunning = "running"
	// SLAStateUnknown：算不出来。**不允许静默**，必须带 unknown_reason。
	SLAStateUnknown = "unknown"
)

const (
	// SLAUnknownSourceMissing：故障起点来源不可考（props.fault_started_source
	// 缺失或不是 symptom / incident）。手工单、台账整改单、以及"调用方显式
	// 传 fault_started_at"的告警单都属于这一类（T-29 的裁定）。
	SLAUnknownSourceMissing = "source_missing"
	// SLAUnknownLevelUnknown：来源可考，但查不到该级别的时限
	// （mechops_alert_levels 里没有这一级，或 default_sla_minutes <= 0）。
	SLAUnknownLevelUnknown = "level_unknown"
)

// orderSLAInFlightStatuses 是"还在途、可以被超时升级"的状态闭集。
//
// 为什么恰好这三个：`resolved` 已经处置完（超时该记 breached，不该升级）、
// `closed` / `cancelled` 是终态、`escalated` 已经升过级。
//
// 这个集合在 SQL（store.ListOrdersForSLAScan）与 Go（escalateOverdueOrder 的
// 二次判定）**两处都要用到**，且必须逐字一致：只改一处会出现"扫出来了但升级
// 时被判成不在途"，表现是"升级数一直是 0"，没有任何报错。
var orderSLAInFlightStatuses = []string{
	mechops.OrderPending,
	mechops.OrderAssigned,
	mechops.OrderProcessing,
}

// OrderSLAInFlightStatuses 返回在途状态闭集的副本（给 store 拼 SQL 谓词用）。
//
// 返回副本而不是直接暴露切片：调用方 append 一次就会改掉这里，而这份清单是
// "谁可以被自动升级"的唯一答案。
func OrderSLAInFlightStatuses() []string {
	out := make([]string, len(orderSLAInFlightStatuses))
	copy(out, orderSLAInFlightStatuses)
	return out
}

// ---------------------------------------------------------------------------
// 输入 / 派生视图（对外 JSON 契约）
// ---------------------------------------------------------------------------

// CostPatch 是 PATCH /v1/mechops/orders/{id}/cost 的请求体。
//
// 三个字段都是指针，于是"缺键"与"显式 0"可区分：
//
//	缺键（nil）  → 不动这一列（保持原值）
//	显式 0       → 写入"确实没花这个钱"，它参与平均时贡献 0 是**正确**的
//	显式 null    → **不支持**（解码后仍是 nil，按"缺键"处理）
//
// 第三个取值是刻意不支持的：清空成本没有业务场景，而"误发一个 null 把所有
// 成本抹掉"是真实风险。要清空只能填 0，而 0 在报表里与 NULL 是两回事。
type CostPatch struct {
	LaborMinutes       *int   `json:"labor_minutes"`
	PartsCostCent      *int64 `json:"parts_cost_cent"`
	ContractorCostCent *int64 `json:"contractor_cost_cent"`
}

// Empty 报告这次 PATCH 是否一个成本列都没带。
func (p CostPatch) Empty() bool {
	return p.LaborMinutes == nil && p.PartsCostCent == nil && p.ContractorCostCent == nil
}

// ChangedColumns 返回本次真正带了的列名（写进事件 payload 的 cost_patch）。
//
// 留痕只记列名不记值：值在工单行上，事件里复制一份会让"同一句话有两个可能
// 不一致的副本"（与 T-29 的 resolution_set 同一个理由）。
func (p CostPatch) ChangedColumns() []string {
	out := make([]string, 0, 3)
	if p.LaborMinutes != nil {
		out = append(out, "labor_minutes")
	}
	if p.PartsCostCent != nil {
		out = append(out, "parts_cost_cent")
	}
	if p.ContractorCostCent != nil {
		out = append(out, "contractor_cost_cent")
	}
	return out
}

// CostView 是 GET /orders/{id} 的 `cost` 段。
//
// 四个金额里 `labor_cost_cent` / `downtime_loss_cent` 是派生的（乘快照费率），
// `parts_cost_cent` / `contractor_cost_cent` 是输入原值。**总成本不落库**，
// 所以它每次都由这四列算出来，结构上不可能与分项对不上。
//
// `cost_known_cent` 与 `cost_total_cent` 的区别是这份响应最关键的一处：
// 前者是"已经知道的那些钱之和"（永远可算，可能为 0），后者是"四列全已知
// 时的总成本"（缺一列就是 nil）。给一个 0 或给一个已知和都会丢信息。
type CostView struct {
	LaborMinutes         *int   `json:"labor_minutes"`
	LaborRateCent        *int64 `json:"labor_rate_cent"`
	LaborCostCent        *int64 `json:"labor_cost_cent"`
	PartsCostCent        *int64 `json:"parts_cost_cent"`
	ContractorCostCent   *int64 `json:"contractor_cost_cent"`
	DowntimeMinutes      *int   `json:"downtime_minutes"`
	DowntimeLossRateCent *int64 `json:"downtime_loss_rate_cent"`
	DowntimeLossCent     *int64 `json:"downtime_loss_cent"`
	CostKnownCent        int64  `json:"cost_known_cent"`
	CostTotalCent        *int64 `json:"cost_total_cent"`
	CostComplete         bool   `json:"cost_complete"`
	// RateMissing 是"这张单缺费率快照"的快捷谓词（= blockers 里含任一条
	// rate_missing）。客户端据此显示"未配置费率"而不是"成本为 0"。
	RateMissing bool `json:"rate_missing"`
	// Blockers **不带 omitempty**：空数组要序列化成 `[]` 而不是缺键。
	// 前端判据是"长度是否为 0"，缺键会被读成"这个版本没有该字段"。
	Blockers []string `json:"blockers"`
}

// SLAView 是 GET /orders/{id} 的 `sla` 段。
//
// 全部值都是派生的（`sla_minutes` / `sla_due_at` 是行上的快照），所以工单关闭
// 之后它们不再变化：输入 sla_due_at / resolved_at 全冻结。
//
// 与 `review_json.sla_met`（人工勾选）并存，**不覆盖人工值**：两者不一致时
// 只置 `disagreement=true`。这个标记是"人工判断与系统口径打架"的唯一可发现
// 信号，本期不惩罚人、只记录分歧。
type SLAView struct {
	State            string     `json:"state"`
	UnknownReason    string     `json:"unknown_reason,omitempty"`
	SLAMinutes       *int       `json:"sla_minutes"`
	SLADueAt         *time.Time `json:"sla_due_at"`
	ElapsedMinutes   *int       `json:"elapsed_minutes"`
	RemainingMinutes *int       `json:"remaining_minutes"`
	Escalated        bool       `json:"escalated"`
	SLAEscalatedAt   *time.Time `json:"sla_escalated_at"`
	Disagreement     bool       `json:"disagreement"`
}

// CostSummaryRow 是单均成本报表的一行（`overall` 或某个 `level_code`）。
//
// 两个平均值**各有名字**，缺一不可：
//
//	avg_cost_cent             分母 = cost_complete 的单（主口径，可信）
//	avg_cost_lower_bound_cent 分母 = 窗口内全部 closed 单（未知按 0，下界）
//
// 只给主口径 → 新部署时样本可能只有 3 张，一个数字容易被当成"全部"；
// 只给下界 → 系统性偏低。`lower_bound` 这个名字就是给读者的提示。
//
// `cancelled` 永不进分母：取消的含义是"这件事不做了"，它的 downtime 与成本
// 都是伪数据。
type CostSummaryRow struct {
	Scope                 string `json:"scope"`
	OrdersTotal           int    `json:"orders_total"`
	OrdersClosed          int    `json:"orders_closed"`
	OrdersCostComplete    int    `json:"orders_cost_complete"`
	OrdersCostPending     int    `json:"orders_cost_pending"`
	AvgCostCent           *int64 `json:"avg_cost_cent"`
	AvgCostLowerBoundCent *int64 `json:"avg_cost_lower_bound_cent"`
	LaborCent             int64  `json:"labor_cost_cent"`
	PartsCent             int64  `json:"parts_cost_cent"`
	ContractorCent        int64  `json:"contractor_cost_cent"`
	DowntimeCent          int64  `json:"downtime_loss_cent"`
}

// CostSummary 是 GET /v1/mechops/orders/cost-summary 的响应体。
//
// `OrdersRateMissing` 是"有输入但没有费率快照"的单数 —— 这一批单的成本
// 算不出来，读者据此判断 `avg_cost_cent` 的可信度。
type CostSummary struct {
	From              time.Time        `json:"from"`
	To                time.Time        `json:"to"`
	RateConfigured    bool             `json:"rate_configured"`
	OrdersRateMissing int              `json:"orders_rate_missing"`
	Overall           CostSummaryRow   `json:"overall"`
	ByLevel           []CostSummaryRow `json:"by_level"`
}

// ---------------------------------------------------------------------------
// 派生公式（纯函数）
// ---------------------------------------------------------------------------

// laborCostCent 把"分钟 × 分/小时"换算成分，四舍五入到分。
//
// 为什么是 `(x*rate + 30) / 60` 而不是 math.Round：后者走 float64，而本域
// 的纪律是"任何人都能用手算出同一个数"（T-31 的 root_cause_score.go 已立下
// 同一条：禁 float）。全整数链路的另一个好处是 SQL 侧可以直接写同一个表达式。
//
// 参数都是非负整数：调用方已校验过范围（0..OrderLaborMinutesMax、
// 0..OrderCostMaxCent），乘积上限 20160×1e9 ≈ 2e13，int64 远未溢出。
func laborCostCent(minutes int, rateCentPerHour int64) int64 {
	return (int64(minutes)*rateCentPerHour + 30) / 60
}

// downtimeLossCent 是"停机分钟数 × 分/分钟"。不需要四舍五入：两个整数相乘。
func downtimeLossCent(minutes int, rateCentPerMinute int64) int64 {
	return int64(minutes) * rateCentPerMinute
}

// DeriveOrderCost 是"四列成本 → 派生视图"的唯一实现。
//
// `partIssued` 表示这张单是否存在 part_issued 事件（调用方从已读到的事件链
// 判断，不额外查库）。它只影响 blocker 的**说法**，不影响金额：
//
//	有领用事件 + 金额 NULL → parts_cost_pending（"领了件没记钱"）
//	无领用事件 + 金额 NULL → parts_cost_missing（"还没人填"）
//
// 反向情形（填了金额但没有领用事件）**不告警**：外购件直接换、库存外调都很
// 常见，硬告警会变成噪声。
func DeriveOrderCost(o *mechops.WorkOrder, partIssued bool) CostView {
	v := CostView{Blockers: []string{}}
	if o == nil {
		v.Blockers = []string{CostBlockerLaborMinutes, CostBlockerPartsCost,
			CostBlockerContractorCost, CostBlockerDowntimeMinutes}
		return v
	}
	v.LaborMinutes = o.LaborMinutes
	v.LaborRateCent = o.LaborRateCent
	v.PartsCostCent = o.PartsCostCent
	v.ContractorCostCent = o.ContractorCostCent
	v.DowntimeMinutes = o.DowntimeMinutes
	v.DowntimeLossRateCent = o.DowntimeLossRateCent

	blockers := make([]string, 0, 7)
	known := int64(0)
	complete := true

	// 人工：先要有工时，再要有费率快照。两步缺一步都算不出来。
	switch {
	case o.LaborMinutes == nil:
		blockers = append(blockers, CostBlockerLaborMinutes)
		complete = false
	case o.LaborRateCent == nil:
		blockers = append(blockers, CostBlockerLaborRate)
		complete = false
	default:
		cent := laborCostCent(*o.LaborMinutes, *o.LaborRateCent)
		v.LaborCostCent = &cent
		known += cent
	}

	// 备件：金额是输入，本期没有自动来源（无单价列）。
	if o.PartsCostCent == nil {
		if partIssued {
			blockers = append(blockers, CostBlockerPartsCostPending)
		} else {
			blockers = append(blockers, CostBlockerPartsCost)
		}
		complete = false
	} else {
		known += *o.PartsCostCent
	}

	// 外委：金额是输入。
	if o.ContractorCostCent == nil {
		blockers = append(blockers, CostBlockerContractorCost)
		complete = false
	} else {
		known += *o.ContractorCostCent
	}

	// 停机：分钟数由 TransitionOrder 在 resolved 边上算，损失费率是快照。
	switch {
	case o.DowntimeMinutes == nil:
		blockers = append(blockers, CostBlockerDowntimeMinutes)
		complete = false
	case o.DowntimeLossRateCent == nil:
		blockers = append(blockers, CostBlockerDowntimeRate)
		complete = false
	default:
		cent := downtimeLossCent(*o.DowntimeMinutes, *o.DowntimeLossRateCent)
		v.DowntimeLossCent = &cent
		known += cent
	}

	v.CostKnownCent = known
	v.CostComplete = complete
	if complete {
		total := known
		v.CostTotalCent = &total
	}
	v.Blockers = blockers
	v.RateMissing = containsString(blockers, CostBlockerLaborRate) ||
		containsString(blockers, CostBlockerDowntimeRate)
	return v
}

// OrderSLASourceKnown 报告这张单的故障起点来源是否**可考**。
//
// 判据只有两个取值（T-29 的裁定，见 order_guards.go 的取值块）：
//
//	symptom   症状转单 → symptom.first_fired_at
//	incident  告警建单 → incident.first_fired_at
//
// 缺键 = 来源不可考（手工单 / 台账整改单 / 调用方显式传 fault_started_at 的
// 告警单），**不得据此计算 SLA**。这里刻意不加第三个取值 "caller"：多一个取值
// 就是多一条分支，而它不携带任何信息。
func OrderSLASourceKnown(o *mechops.WorkOrder) bool {
	if o == nil {
		return false
	}
	src, _ := parseJSONObject(o.PropsJSON)["fault_started_source"].(string)
	return src == FaultStartedSourceSymptom || src == FaultStartedSourceIncident
}

// OrderSLAStart 返回 SLA 的起点。
//
// 起点**必须**与 downtime_minutes 同源（都是 fault_started_at），否则同一张
// 单上两个数字会互相矛盾，而差的正好是人工响应时延 —— 用 created_at 会低估
// MTTR，也就是"以为恢复得比实际快"，这是最不该错的方向。
func OrderSLAStart(o *mechops.WorkOrder) (time.Time, bool) {
	if o == nil || o.FaultStartedAt == nil || !OrderSLASourceKnown(o) {
		return time.Time{}, false
	}
	return *o.FaultStartedAt, true
}

// DeriveOrderSLA 是"SLA 快照 → 派生状态"的唯一实现。
//
// 规则（工单关闭后不再变，因为输入全冻结）：
//
//	if 起点不可考          → unknown / source_missing
//	else if sla_due_at nil → unknown / level_unknown
//	else if resolved_at nil→ now > due ? breached : running
//	else                   → resolved_at > due ? breached : met
//
// `unknown` 一定要带原因：一个只说 unknown 的字段读不出"该去配级别"还是
// "该去补来源"。
func DeriveOrderSLA(o *mechops.WorkOrder, now time.Time) SLAView {
	v := SLAView{State: SLAStateUnknown}
	if o == nil {
		v.UnknownReason = SLAUnknownSourceMissing
		return v
	}
	v.SLAMinutes = o.SLAMinutes
	v.SLADueAt = o.SLADueAt
	v.Escalated = o.SLAEscalatedAt != nil
	v.SLAEscalatedAt = o.SLAEscalatedAt

	start, ok := OrderSLAStart(o)
	if !ok {
		v.UnknownReason = SLAUnknownSourceMissing
		return v
	}
	if o.SLADueAt == nil {
		// 来源可考但时限没取到：级别在 mechops_alert_levels 里查不到，或
		// 建单时目录读取失败。两种都是"数据缺口"，读侧说法一致。
		v.UnknownReason = SLAUnknownLevelUnknown
		return v
	}

	end := now
	if o.ResolvedAt != nil {
		end = *o.ResolvedAt
	}
	elapsed := int(end.Sub(start) / time.Minute)
	v.ElapsedMinutes = &elapsed

	if o.ResolvedAt != nil {
		if o.ResolvedAt.After(*o.SLADueAt) {
			v.State = SLAStateBreached
		} else {
			v.State = SLAStateMet
		}
	} else {
		if now.After(*o.SLADueAt) {
			v.State = SLAStateBreached
		} else {
			v.State = SLAStateRunning
		}
		// 在途时给剩余（**可为负**：已经超时多少分钟）。已结束就为空 ——
		// 一张 3 天前关掉的单"剩余 -4300 分钟"没有意义，`elapsed` 才是它
		// 该看的数。
		remaining := int(o.SLADueAt.Sub(now) / time.Minute)
		v.RemainingMinutes = &remaining
	}
	v.Disagreement = slaDisagreement(o, v.State)
	return v
}

// slaDisagreement 比较人工勾选的 review_json.sla_met 与派生状态。
//
// 只有派生状态是 met / breached 时才比较：unknown / running 的派生值不是
// "对结果的判断"，拿它去和人工结论对照只会造出假分歧。
//
// 缺键 / 类型不对一律**不算分歧**：缺键的语义是"还没复盘"，不是"人工说没达成"。
func slaDisagreement(o *mechops.WorkOrder, state string) bool {
	if o == nil || (state != SLAStateMet && state != SLAStateBreached) {
		return false
	}
	raw, ok := parseJSONObject(o.ReviewJSON)["sla_met"]
	if !ok {
		return false
	}
	met, ok := raw.(bool)
	if !ok {
		return false
	}
	return met != (state == SLAStateMet)
}

// ---------------------------------------------------------------------------
// 单均成本的合并与平均
// ---------------------------------------------------------------------------

// mergeCostSummaryRows 把 src 累加进 dst。
//
// 为什么可以在 Go 侧合并：成本报表要的每一个原料（计数与四列分项之和）都是
// **可加**的，所以"各级别行 → overall 行"是精确求和，不需要第二次 SQL，
// 也不会出现"两个查询给出两个互相矛盾的快照"。平均值**不能**这样合并，因此
// 它只在最后一步由 `costAverage` 从合并后的计数与分子算一次。
func mergeCostSummaryRows(dst *CostSummaryRow, src CostSummaryRow) {
	dst.OrdersTotal += src.OrdersTotal
	dst.OrdersClosed += src.OrdersClosed
	dst.OrdersCostComplete += src.OrdersCostComplete
	dst.OrdersCostPending += src.OrdersCostPending
	dst.LaborCent += src.LaborCent
	dst.PartsCent += src.PartsCent
	dst.ContractorCent += src.ContractorCent
	dst.DowntimeCent += src.DowntimeCent
}

// costAverage 是"分母为 0 → nil，否则整数除法"的唯一实现。
//
// 返回 nil 而不是 0：0 会被读成"每单不花钱"，而真相是"没有样本"（与 T-18
// 对 fa_scoped_ratio、T-21 对标注率的处理一致）。向下取整而不是四舍五入：
// 平均成本的用途是给量级，且整数除法在 Go / SQL 两侧行为一致。
func costAverage(numerator int64, denominator int) *int64 {
	if denominator <= 0 {
		return nil
	}
	v := numerator / int64(denominator)
	return &v
}

// withAverages 由计数与分子填好两个平均值（不做任何 IO）。
//
// `sumCompleteCent` 是 cost_complete 单的成本之和；`sumKnownCent` 是全部单
// 的已知成本之和（未知按 0）。下界的分子就是后者，下界的名字里带 lower_bound
// 是为了让读者一眼看出"真实值一定 ≥ 它"。
func withAverages(row CostSummaryRow, sumCompleteCent, sumKnownCent int64) CostSummaryRow {
	row.AvgCostCent = costAverage(sumCompleteCent, row.OrdersCostComplete)
	row.AvgCostLowerBoundCent = costAverage(sumKnownCent, row.OrdersClosed)
	return row
}
