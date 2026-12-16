package mechops

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ListOrders returns the work-order page.
//
// T-29 起多收三个过滤键（fa_id / fault_family / incident_id）：
//   - `fa_id` + `fault_family` 是判重键的读面（"这张 FA 的同族单有哪些"）；
//   - `incident_id` 是症状转单的反查面（`GET /orders?incident_id=<symptomID>`，
//     走 idx_order_incident）—— 症状单的 incident_id **就是症状行 id**。
func (s *Service) ListOrders(ctx context.Context, sc Scope, p Page, f OrderListFilter) ([]*mechops.WorkOrder, int64, error) {
	p.Normalize()
	if f.Status != "" && !mechops.IsValidOrderStatus(f.Status) {
		return nil, 0, invalid("invalid status")
	}
	if f.LevelCode != "" && !mechops.IsValidLevelCode(f.LevelCode) {
		return nil, 0, invalid("invalid level_code")
	}
	// T-33：review_state 是四值闭集。非法值 **400**，不静默当"不过滤" ——
	// 静默会让一个拼错的参数变成"给你看全部单"，而调用方以为在看逾期单。
	if f.ReviewState != "" && !IsReviewState(f.ReviewState) {
		return nil, 0, invalid("invalid review_state (want one of %v)", AllReviewStates())
	}
	// F 只看到自己的单：谓词在这里生成（AssigneeID），下推到 SQL（field_scope.go）。
	return s.dep.Orders.ListOrders(ctx, OrderListQuery(sc, p, f))
}

// OrderReviewRateView is the GET /orders/review-rate payload (P2-7 / FR-405).
//
// ReviewRate is the fraction of orders in the caller's domain (matching the
// same optional filters as GET /orders) that have been reviewed — 0..1, null
// when there are no orders. OverdueUnreviewed is the count of closed orders
// whose 24h review window elapsed without a review.
type OrderReviewRateView struct {
	AsOf                  time.Time `json:"as_of"`
	TotalOrders           int       `json:"total_orders"`
	ReviewedOrders        int       `json:"reviewed_orders"`
	OverdueUnreviewed     int       `json:"overdue_unreviewed_orders"`
	PendingReview         int       `json:"pending_review_orders"`
	NotClosed             int       `json:"not_closed_orders"`
	ReviewRate            *float64  `json:"review_rate"`
	ReviewRatePct         *float64  `json:"review_rate_pct"`
	OverdueUnreviewedRate *float64  `json:"overdue_unreviewed_rate"`
}

// OrderReviewRate returns review coverage for the caller's domain (P2-7).
// It reuses OrderListQuery so the domain pushdown and F's assignee restriction
// are exactly those of GET /orders, and validates the filter set the same way.
func (s *Service) OrderReviewRate(ctx context.Context, sc Scope, f OrderListFilter) (*OrderReviewRateView, error) {
	if f.Status != "" && !mechops.IsValidOrderStatus(f.Status) {
		return nil, invalid("invalid status")
	}
	if f.LevelCode != "" && !mechops.IsValidLevelCode(f.LevelCode) {
		return nil, invalid("invalid level_code")
	}
	if f.ReviewState != "" && !IsReviewState(f.ReviewState) {
		return nil, invalid("invalid review_state (want one of %v)", AllReviewStates())
	}
	now := time.Now()
	q := OrderListQuery(sc, Page{Page: 1, PageSize: 1}, f)
	counts, err := s.dep.Orders.OrderReviewRate(ctx, q, now)
	if err != nil {
		return nil, err
	}
	out := &OrderReviewRateView{
		AsOf:        now.UTC(),
		TotalOrders: counts.Total, ReviewedOrders: counts.Reviewed,
		OverdueUnreviewed: counts.OverdueUnreviewed, PendingReview: counts.PendingReview,
		NotClosed: counts.NotClosed,
	}
	if counts.Total > 0 {
		rate := float64(counts.Reviewed) / float64(counts.Total)
		pct := round2(rate * 100)
		overdueRate := float64(counts.OverdueUnreviewed) / float64(counts.Total)
		out.ReviewRate = &rate
		out.ReviewRatePct = &pct
		out.OverdueUnreviewedRate = &overdueRate
	}
	return out, nil
}

// OrderDetail bundles the order with its event chain plus the two derived
// views of T-30 (cost / SLA).
//
// `Cost` 与 `SLA` **永远是派生值**，不是列：它们由工单行上的输入与快照算出来。
// 指针 + omitempty 只是为了让"端口没装配的测试替身"也能构造出一个合法的
// OrderDetail；生产路径上 GetOrder 一定填满两者（缺它们等于详情页少半个屏幕）。
type OrderDetail struct {
	Order  *mechops.WorkOrder        `json:"order"`
	Events []*mechops.WorkOrderEvent `json:"events"`
	// Cost 是四列成本的派生视图（T-30）。总成本不落库，所以它与分项不可能
	// 对不上；`cost_known_cent` 与 `cost_total_cent` 给出的是两个不同的信息。
	Cost *CostView `json:"cost,omitempty"`
	// SLA 是按级别派生的达成状态（T-30）。`sla_due_at` 与派生状态都来自行上
	// 的快照，所以工单关闭后它不再变化。
	SLA *SLAView `json:"sla,omitempty"`
	// Review 是复盘段（T-33）。与 Cost / SLA 同形：指针 + omitempty 只为让
	// 端口没装配的测试替身也能构造合法 OrderDetail；生产路径上一定填满。
	Review *ReviewView `json:"review,omitempty"`
}

// GetOrder loads one order with a domain check and — for F — a row-level check.
//
// T51-09：两道守卫的顺序即语义。中心级先判（跨中心是 403 out_of_center），
// 行级再判（同中心但不是我的单是 403 out_of_assignee）。反过来的话，跨中心的
// 单会先被判成 out_of_assignee，审计里就数不出"跨中心派单"这一类缺陷。
//
// 事件流（`Events`）搭这一条返回：工单详情与事件流是同一个响应、同一份授权，
// 分两条路径判会让"能看单不能看事件"变成一种没人能解释的状态。
func (s *Service) GetOrder(ctx context.Context, sc Scope, id uint64) (*OrderDetail, error) {
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, withTarget(err, TargetWorkOrder, uitoa(o.ID))
	}
	if err := requireOrderAccess(sc, o, ActionOrderDetailRead); err != nil {
		return nil, err
	}
	events, err := s.dep.Orders.ListOrderEvents(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.buildOrderDetail(o, events), nil
}

// buildOrderDetail 是 OrderDetail 的唯一构造点。
//
// 派生两段视图**不需要任何额外 IO**：成本来自行上的列与事件链里有没有
// `part_issued`，SLA 来自行上的快照。这一点是刻意的 —— 它就是"可复算"的
// 定义（不读 system_settings、不读其它表），把 settings 端口换成永远返回
// error 的实现，这里的输出一个字节都不变。
func (s *Service) buildOrderDetail(o *mechops.WorkOrder, events []*mechops.WorkOrderEvent) *OrderDetail {
	d := &OrderDetail{Order: o, Events: events}
	if o == nil {
		return d
	}
	// **一个 now**：cost / sla / review 三段必须在同一时刻上求值，否则同一份
	// 响应里会出现两个基准时刻（T-31 的"同一份响应只有一个 now"是同一纪律）。
	// 代价是 0：三次纯函数调用。
	now := time.Now()
	cost := decorateCost(o, events)
	sla := decorateSLA(o, now)
	review := BuildReviewView(o, now)
	d.Cost = &cost
	d.SLA = &sla
	d.Review = &review
	return d
}

// touchOnDuty 刷新技术员画像的 on_duty_updated_at（T-32 接活自愈）。
//
// **故意吞掉所有错误**：这是派单画像对一个已有主流程的加法，而主流程（工单流转）
// 不能因为画像缺失/故障而失败。吞错误在这里是设计，不是疏忽 —— 所以留 log.Debug
// 而不是无声 return（真出问题时能查到，但不会淹日志）。
func (s *Service) touchOnDuty(ctx context.Context, userID uint64, at time.Time) {
	if s.dep.Technicians == nil || userID == 0 {
		return
	}
	if err := s.dep.Technicians.TouchOnDuty(ctx, userID, at); err != nil {
		s.log.Debug("mechops: on_duty touch failed (ignored)", "user_id", userID, "err", err)
	}
}

// GetOrderCost 是 GET /orders/{id}/cost 的用例。
//
// **它就是 GET /orders/{id} 响应里 `cost` 段的那一个对象**，逐字段相等：这里
// 直接复用 GetOrder 的派生结果，没有第二套计算。给"只看成本"的调用方一个薄入口，
// 而不是让他们为了一个派生值去拉整条事件链。
func (s *Service) GetOrderCost(ctx context.Context, sc Scope, id uint64) (*CostView, error) {
	detail, err := s.GetOrder(ctx, sc, id)
	if err != nil {
		// T51-09：成本读与详情读共用一条行级判据，但审计里的业务动作要分开 ——
		// 否则"谁在翻别人的成本"与"谁在翻别人的单"在 payload.action 上是同一件事，
		// 而成本是钱，这两件事的处置完全不同。
		return nil, withBusiness(err, ActionOrderCostRead)
	}
	return detail.Cost, nil
}

// CreateOrder creates a work order by hand. It MUST reference an incident
// (S-13: 本期不自动建单，也不允许无告警的孤儿工单), and the incident's
// resource supplies the domain / section / impact scope.
//
// T-29 在同一个入口上加了四件事，都写在这里而不是新开一个
// `CreateOrderWithOptions`（全仓只有一个调用方，多一个同名变体只会让下一个人
// 纠结用哪个）：
//
//  1. **判重键从 incident 继承**（`fa_id` / `fault_family`），**不反查
//     `FaIDsOfResources`**：T-18 的 evaluator 每拍已经把归属写死在告警行上，
//     工单侧再算一次就是第二个真相源 —— 设备在"告警发生"与"建单"之间被移出 FA
//     时，告警行有值而工单拿到 NULL，判重会静默失效。
//  2. **24h 判重**（同 FA 同族已有在途单 → 409 `mechops.order_duplicate`），
//     出口是 `bypass.Force` + ≥4 字理由（留痕进创建事件 payload）。
//  3. **单号用 NewOrderNo()**：`MO+秒级时间戳` 在同一秒两次建单时必撞
//     `uk_order_no` → 500。
//  4. **props.source 补成 alert**（来源闭集，见 order_guards.go）。
//  5. **故障起点 = `incident.first_fired_at`**：这是"这次故障从什么时候开始"的
//     唯一事实。**截至 T-29**，本仓唯一的告警建单入口是
//     `web/src/pages/mechops/Orders.tsx` 的手工表单（手填 incident_id），
//     "建单时刻 − 告警首发"是人工响应时延（P3 可能以小时计）；取建单时刻会
//     低估 MTTR。此前告警单的 `fault_started_at` 一直是 NULL，`downtime_minutes`
//     （TransitionOrder 在 resolved 边上算）也就永远算不出来。
//     调用方显式传 `fault_started_at` 时以调用方为准，且**不写**
//     `props.fault_started_source`（来源不可考，见下段与 order_guards.go）。
//
// ⚠️ **手工单不动**，且两条路径写法不同：现场报修（report_uc）写
// `time.Now().UTC()`，台账整改（ledger_uc）根本不写 `fault_started_at`。
// 两者都**不写** `props.fault_started_source`；这个键缺失 = 没有可靠的故障
// 起点，**T-30 不得据此计算 SLA**（详见 order_guards.go 的取值块）。
func (s *Service) CreateOrder(ctx context.Context, sc Scope, in *mechops.WorkOrder, bypass DedupeBypass) (*mechops.WorkOrder, error) {
	if in.IncidentID == nil || *in.IncidentID == 0 {
		return nil, invalid("incident_id is required: work orders are always created from an alert")
	}
	inc, err := s.alertWithDomain(ctx, sc, *in.IncidentID)
	if err != nil {
		return nil, err
	}
	// 继承判重键（值拷贝，不与 alert 行共用指针）。
	in.FaID = cloneUint64(inc.FaID)
	in.FaultFamily = strings.TrimSpace(inc.FaultFamily)
	resourceID := incidentResourceID(inc)
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if in.PrimaryResourceID == 0 {
		in.PrimaryResourceID = res.ID
	}
	if in.Title == "" {
		in.Title = inc.Title
	}
	if in.LevelCode == "" {
		in.LevelCode = currentLevel(inc)
	}
	if !mechops.IsValidLevelCode(in.LevelCode) {
		return nil, invalid("invalid level_code")
	}
	in.Dom = res.Dom
	in.SectionCode = res.SectionCode
	in.SiteCode = res.SiteCode
	// 判重放在域校验之后：跨域的单不应该因为"命中判重"而暴露既有单的信息。
	faID := derefUint64(in.FaID)
	duplicateOf, err := s.checkOrderDedupe(ctx, sc, faID, in.FaultFamily, bypass)
	if err != nil {
		return nil, err
	}
	// r44 / P2-11（D-r44-1）：既有的 `(fa_id, fault_family)` 门禁**判不了**的
	// 空间才落到设备级门禁 —— `fa_id == 0`（设备不在任何功能体里）或
	// `fault_family == ""`（告警行上没有故障族）。
	//
	// 判据用"输入能不能判"而不是"checkOrderDedupe 有没有返回错误"：后者把
	// "判过、没命中"和"没判"混成同一个 nil，用它来分岔会让
	// `fa_id != 0 && family != ""` 的老路径也跑一遍新门禁 —— 那就是**改变**
	// FR-401 的原文口径（老语义必须一字不变）。
	if faID == 0 || strings.TrimSpace(in.FaultFamily) == "" {
		deviceDuplicate, derr := s.checkResourceOrderDedupe(ctx, in.PrimaryResourceID,
			OrderKind{Source: OrderSourceAlert, Type: in.FaultFamily}, bypass)
		if derr != nil {
			return nil, derr
		}
		if duplicateOf == nil {
			duplicateOf = deviceDuplicate
		}
	}
	if in.ResourceIDsJSON == "" || in.ResourceIDsJSON == "[]" {
		in.ResourceIDsJSON = marshalJSON([]uint64{in.PrimaryResourceID})
	}
	in.Status = mechops.OrderPending
	in.OrderNo = NewOrderNo()
	in.ImpactScopeJSON = jsonOrEmpty(in.ImpactScopeJSON)
	in.AttachmentsJSON = jsonOrEmptyArray(in.AttachmentsJSON)
	// 故障起点：调用方没给时才从告警继承。
	//
	// `fault_started_source` **只在实际继承了 incident 的 first_fired_at 时写**。
	// 调用方显式给了 fault_started_at 时那个值的来源不可考（可能来自现场口述、
	// 上级工单、外部系统），标成 "incident" 会让 T-30 的 SLA 归因归错源。
	// 语义已经闭合：**有键 = 来源可考（incident / symptom），无键 = 来源不可考**
	// （手工单与显式传值同属后者）。
	props := map[string]any{"source": OrderSourceAlert}
	if in.FaultStartedAt == nil {
		if started := timePtrNonZero(inc.FirstFiredAt); started != nil {
			in.FaultStartedAt = started
			props["fault_started_source"] = FaultStartedSourceIncident
		}
	}
	// `props.source` 与故障起点无关（"这张单从哪来"），显式路径照写。
	in.PropsJSON = withPropsDefaults(in.PropsJSON, props)
	in.ReviewJSON = "{}"
	in.ID = 0
	// SLA 时限与到期时刻在**建单时冻结**（T-30）。四条建单路径都调同一个函数，
	// 哪怕其中三条的 props 里没有 fault_started_source 于是必然是 no-op：
	// 只有一条答案能回答"这张单为什么没有 sla_minutes"（见 order_sla_uc.go）。
	s.stampSLAOnCreate(ctx, in)
	payload := map[string]any{"incident_id": *in.IncidentID}
	if in.FaID != nil {
		payload["fa_id"] = *in.FaID
	}
	if in.FaultFamily != "" {
		payload["fault_family"] = in.FaultFamily
	}
	duplicateID := uint64(0)
	if duplicateOf != nil {
		duplicateID = duplicateOf.ID
	}
	for k, v := range orderBypassPayload(bypass, duplicateID) {
		payload[k] = v
	}
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventCreated, ToStatus: mechops.OrderPending,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(payload),
		Note:        "工作单创建",
	}
	if err := s.dep.Orders.CreateOrder(ctx, in, ev); err != nil {
		// 并发兜底（T-27 的列与唯一索引）：带 client_op_id 的重复提交命中
		// uk_order_client_op 时按"重放"返回既有单，而不是把约束错误抛给调用方。
		if in.ClientOpID != nil && *in.ClientOpID != "" {
			if existing, gerr := s.dep.Orders.GetOrderByClientOpID(ctx, *in.ClientOpID); gerr == nil && existing != nil {
				return nil, &OrderConflictError{
					Key:          OrderDedupeKey{FaID: derefUint64(existing.FaID), FaultFamily: existing.FaultFamily},
					Existing:     existing,
					RelatedCount: 1,
				}
			}
		}
		return nil, err
	}
	return in, nil
}

// orderTransitions 原为 closed edge set of HLD 7.4；T-30 增补两条边
// （pending→escalated、assigned→escalated），理由见交付文档
// deliverables/T-30-增量设计-v1.0.md §7.1。
//
// 为什么必须补：`escalated` 的唯一入边原本只有 `processing→escalated`，而
// `processing` 意味着"有人接了并且正在干"。超时最该报警的恰恰是**没人接单**
// —— P1 告警 22:00 建单、无人接、次日 06:00 仍 pending，SLA 早就 breach，
// 却永远不会升级：验收字面通过，语义完全落空。
//
// 代价（必须一起量出来）：手工 `POST /orders/{id}/events` 的合法边集合也变宽
// 了，调度可以把一张 pending 单直接升级。这是**想要的**语义（与自动升级一致）。
// 事件类型沿用 `WOEventEscalated`，所以"人升的"与"系统升的"靠 source
// （api / system）区分，不靠事件类型。
//
// ⚠️ 不要顺手改别的边：这张表是 HLD 7.4 的冻结规格，每加一条都要单独登记。
var orderTransitions = map[string]map[string]string{
	mechops.OrderPending:    {mechops.OrderAssigned: mechops.WOEventAssigned, mechops.OrderCancelled: mechops.WOEventCancelled, mechops.OrderEscalated: mechops.WOEventEscalated},
	mechops.OrderAssigned:   {mechops.OrderProcessing: mechops.WOEventAcknowledged, mechops.OrderCancelled: mechops.WOEventCancelled, mechops.OrderEscalated: mechops.WOEventEscalated},
	mechops.OrderProcessing: {mechops.OrderResolved: mechops.WOEventResolved, mechops.OrderEscalated: mechops.WOEventEscalated},
	mechops.OrderEscalated:  {mechops.OrderProcessing: mechops.WOEventAcknowledged, mechops.OrderResolved: mechops.WOEventResolved},
	mechops.OrderResolved:   {mechops.OrderClosed: mechops.WOEventClosed, mechops.OrderProcessing: mechops.WOEventReopened},
}

// TransitionOrder applies one state edge and appends its event atomically.
//
// `resolution` 是**唯一可选入参**（T-29）：非空时写进本次流转的同一个
// UpdateOrder（`resolution` 列本来就在它的 Select 白名单里），用于满足关单
// 第一道门禁"处置措施未填"。
//
// 为什么用变参而不是加一个 `TransitionOrderWithResolution` 变体、或把它塞进
// 一个新的入参结构体：
//   - 变体名 = 下一个人纠结用哪个（T-29 设计对 CreateOrder 已明确拒绝这种形状）；
//   - 入参结构体要改 20+ 处调用点（含 4 个测试替身的用例），改动面远大于收益。
//
// 与门禁的顺序：**先写进内存、再过门禁**，所以"同一次请求里填了处置措施并能
// 关单"是允许的；而门禁拒绝时整条 UPDATE 都不会发生（处置措施也不落库）——
// 客户端重试时把表单里的值再发一次即可。**故意不做"先单独存一次"**：那会多出
// 一条 note 事件，把 SRS 8.1 #25 断言的事件链（created→assigned→acknowledged
// →resolved→closed）打成 6 条。
func (s *Service) TransitionOrder(ctx context.Context, sc Scope, id uint64, toStatus, note string, resolution ...string) (*OrderDetail, error) {
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, err
	}
	if len(resolution) > 0 {
		if text := strings.TrimSpace(resolution[0]); text != "" {
			if n := utf8.RuneCountInString(text); n > OrderResolutionMaxRunes {
				return nil, invalid("resolution must be at most %d characters (got %d)",
					OrderResolutionMaxRunes, n)
			}
			o.Resolution = text
		}
	}
	if !mechops.IsValidOrderStatus(toStatus) {
		return nil, invalid("invalid to_status")
	}
	edges, ok := orderTransitions[o.Status]
	if !ok {
		return nil, conflict("order %s is terminal", o.Status)
	}
	eventType, ok := edges[toStatus]
	if !ok {
		return nil, conflict("illegal transition %s -> %s", o.Status, toStatus)
	}
	// 关单**两道门禁**（收在 checkCloseGates，顺序与理由见 order_guards.go）：
	//
	//	1. 处置措施（全量，零依赖）—— T-29 新增
	//	2. 三问标注（全量，需读 mechops_alert_labels）—— T-21
	//
	// 复盘（P1/P2）**不再是关单前置**：说明书把它写在 FR-405「关闭后 24 小时内
	// 复盘」，而 SubmitReview 早就对 closed 放开 —— 所以门禁是唯一的阻塞点，
	// 已按 PRD-001 §2.1（裁决①）摘除。第四道门禁 emergency_unreplaced 仍单独判
	// （见下面的 checkEmergencyReplaceBack）。
	//
	// 只在 resolved→closed 这条边上（toStatus == closed 时，edges 已保证 from
	// 状态是 resolved）：工单关闭是全仓唯一一条关单路径，也是 PRD 5.4
	// 「工单关闭时强制回答三问」的字面落点。
	//
	// **不加在 incident 侧**：evaluator.go 与 sample_uc.go 都会调
	// ResolveByDedupeKey 做系统自动恢复，没有用户在场也没有 UI 可以填三问，
	// 加在那里会让"采集恢复后告警永远关不掉"。
	//
	// cancelled 不设门禁：取消的常见原因就是误报本身（告警是假的、单子作废），
	// 而取消是先于排查的动作 —— 此时逼出来的只会是 unknown。
	//
	// **force 不在这里**：force 只放宽建单判重，关单门禁一律不放宽（半年后
	// 有人问"为什么这张单没写处置措施就关了"，不能有一个"他按了强制"的答案）。
	if toStatus == mechops.OrderClosed {
		// T-37 的第四道门禁（R-36-4「仅应急」替代件未换回不允许关单）排在
		// 前面：它要人去现场换件，而另外两道填几行字就过了 —— 先报耗时最长
		// 的那一条，用户可以在安排换件的同时把表单填掉（见 order_guards.go
		// checkEmergencyReplaceBack 的说明）。
		//
		// ⚠️ 这一处**触碰了 order_guards.go / order_uc.go**（T-21/T-33 的地盘），
		// 属设计 §9 R-2 的预授权改动，改动量约 20 行、不改 CloseGateError 结构。
		if err := s.checkEmergencyReplaceBack(ctx, o); err != nil {
			return nil, err
		}
		if err := s.checkCloseGates(ctx, o); err != nil {
			return nil, err
		}
	}
	from := o.Status
	now := time.Now()
	o.Status = toStatus
	switch toStatus {
	case mechops.OrderAssigned:
		o.AssigneeID = &sc.UserID
	case mechops.OrderProcessing:
		if o.AcknowledgedAt == nil {
			o.AcknowledgedAt = &now
		}
		// T-32「接活自愈」：`assigned→processing` = 人在干活 = 铁证，顺手刷新
		// 技术员画像的 on_duty_updated_at，把 `stale` 的出现概率降下来。
		//
		// 三条纪律（这是唯一在既有热路径上的侵入，必须写清楚）：
		//   ① **只在这一条边**，不是每次状态流转 —— 关单、取消不代表"我在班上"；
		//   ② **失败不影响主流程**：找不到技术员行（未登记）、DB 错、端口没装配
		//      → log.Debug 后继续。派单画像不该阻断工单流转；
		//   ③ 只写时间戳，**不写 on_duty=true**：排班是人的主观声明，系统不该
		//      替他上班（否则"下班没关"这个真实故障就永远看不见了）。
		if from == mechops.OrderAssigned && o.AssigneeID != nil {
			s.touchOnDuty(ctx, *o.AssigneeID, now)
		}
	case mechops.OrderResolved:
		o.ResolvedAt = &now
		if o.FaultStartedAt != nil {
			mins := int(now.Sub(*o.FaultStartedAt).Minutes())
			o.DowntimeMinutes = &mins
		}
	case mechops.OrderClosed:
		o.ClosedAt = &now
		// T-33：关单时**冻结**复盘截止时刻，与 closed_at 用同一个 now。
		//
		// 这是全仓**唯一**写 review_due_at 的地方（存量行由 store 的
		// BackfillReviewDueAt 补齐）。冻结而不是读时算的理由见列注释：
		// 政策改了不追溯 + 要能索引。
		//
		// ⚠️ 这里**不动** ReviewedAt：关单不等于复盘过。已经写过的（关单前
		// 边干边写的那一版）保持不变 —— 那正是 review_timing=before_close 的由来。
		due := now.Add(ReviewWindow)
		o.ReviewDueAt = &due
	}
	payload := map[string]string{"note": note}
	if strings.TrimSpace(o.Resolution) != "" {
		// 只记"本次是否写入了处置措施"，不复制正文：正文在 resolution 列，
		// 事件 payload 复制一遍会让同一句话有两个可能不一致的副本。
		payload["resolution_set"] = "true"
	}
	ev := &mechops.WorkOrderEvent{
		EventType: eventType, FromStatus: from, ToStatus: toStatus,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(payload), Note: note,
	}
	if err := s.dep.Orders.UpdateOrder(ctx, o, ev); err != nil {
		return nil, err
	}
	return s.GetOrder(ctx, sc, id)
}

// ---------------------------------------------------------------------------
// H5 填处置结果（PRD-001 §2.4.3，FR-804 的服务端落点）
// ---------------------------------------------------------------------------

// SubmitOrderResultInput 是 `POST /h5/orders/{id}/result` 的请求体。
type SubmitOrderResultInput struct {
	// ToStatus 只许 processing | resolved（缺省 resolved）。
	ToStatus string `json:"to_status"`
	// Resolution 在 resolved 时必填（trim 后非空）。
	Resolution string `json:"resolution"`
	Note       string `json:"note"`
	// ClientOpID 是幂等键（可选）。命中同一张单最近事件里的同名键时返回
	// replayed=true 且不再流转。
	ClientOpID string `json:"client_op_id"`
}

// SubmitOrderResult 是 H5 的"填处置结果"薄用例。
//
// 为什么它是一个**新用例**而不是直接调 TransitionOrder：`TransitionOrder` 只判
// requireDomain（中心级），**没有** requireOrderAccess（行级）。PC 侧靠
// `orders:write` + 前端不可见兜底，而 H5 是"按工号拿到的 cookie"，必须显式补
// 那一道 —— 否则现场 F 能用猜到的 id 改掉同中心别人的单（P0-4.1 的同类）。
// 放在薄用例里而不是改进 TransitionOrder：那样会改变 PC 侧的行为（S/D/A 在
// 同一中心改任何单都不该受限，而 F 本来就只该改自己的）。
//
// 状态机不新造：`to_status` 只放 `processing` / `resolved`，合法边由
// `orderTransitions` 给（`assigned → resolved` 无此边 → 409 mechops.conflict，
// 前端据此先发一次 processing）。**关单与取消不给 H5**：关单门禁（处置措施 /
// 三问 / 应急件）是 PC 的责任面，放开会绕过它。
func (s *Service) SubmitOrderResult(ctx context.Context, sc Scope, id uint64, in SubmitOrderResultInput) (*OrderDetail, bool, error) {
	toStatus := strings.TrimSpace(in.ToStatus)
	if toStatus == "" {
		toStatus = mechops.OrderResolved
	}
	switch toStatus {
	case mechops.OrderProcessing, mechops.OrderResolved:
	default:
		return nil, false, invalid("to_status must be one of processing|resolved")
	}
	resolution := strings.TrimSpace(in.Resolution)
	if toStatus == mechops.OrderResolved && resolution == "" {
		// 它同时是关单门禁第一道（处置措施）的输入：现场这一步填了，PC 关单才
		// 不会撞 resolution_missing。所以这里必填而不是"可选"。
		return nil, false, invalid("resolution is required when completing")
	}

	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, false, err
	}
	// 顺序即语义：中心级（跨中心 403 out_of_center）先判，行级（同中心但不是我的
	// 单 403 out_of_assignee）后判 —— 与 GetOrder / TransitionOrder 同一个顺序。
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, false, withTarget(err, TargetWorkOrder, uitoa(o.ID))
	}
	if err := requireOrderAccess(sc, o, ActionOrderDetailRead); err != nil {
		return nil, false, err
	}

	// 幂等：不新增表/列，只**读**最近事件看这个 client_op_id 有没有写过。
	// 命中即返回当前详情 + replayed=true（"这张单已经填过了，别再来一次"）。
	// 冲突语义留给状态机：同一张单被两个人同时填，后到者的状态已不是
	// processing/escalated → 409（这就是 FR-804 的"已被他人更新"在服务端的落点）。
	opID := strings.TrimSpace(in.ClientOpID)
	if opID != "" {
		if events, eerr := s.dep.Orders.ListOrderEvents(ctx, id); eerr == nil {
			for i := len(events) - 1; i >= 0; i-- {
				if eventHasClientOpID(events[i], opID) {
					detail, derr := s.GetOrder(ctx, sc, id)
					if derr != nil {
						return nil, false, derr
					}
					return detail, true, nil
				}
			}
		}
		// 读事件失败不阻断写：幂等是"锦上添花"，真实流转才是这条请求的目的。
	}

	detail, err := s.TransitionOrder(ctx, sc, id, toStatus, strings.TrimSpace(in.Note), resolution)
	if err != nil {
		return nil, false, err
	}
	if opID != "" {
		// 幂等锚写进本次流转事件（TransitionOrder 已经写过事件，这里补一条
		// note 事件）：改 TransitionOrder 的签名会动 20+ 调用点，而"多一条 note
		// 事件"与"改 20 处调用点"相比，前者是可接受的最小侵入。
		//
		// 只写 client_op_id，不复制业务正文：正文在 resolution 列与流转事件里。
		ev := &mechops.WorkOrderEvent{
			OrderID:     id,
			EventType:   mechops.WOEventNote,
			FromStatus:  toStatus,
			ToStatus:    toStatus,
			ActorID:     &sc.UserID,
			ActorName:   sc.UserName,
			Source:      mechops.EventSourceAPI,
			PayloadJSON: marshalJSON(map[string]any{"client_op_id": opID, "channel": "h5"}),
			Note:        "h5: client_op_id 幂等锚",
		}
		if aerr := s.dep.Orders.AppendOrderEvent(ctx, ev); aerr != nil {
			// 幂等锚写失败不该把一次成功的流转打成失败（现场会以为没提交上，
			// 然后重试 → 状态机会返回 409，反而更糟）。只记日志。
			s.log.Warn("mechops: h5 client_op_id anchor not persisted", "order", id, "err", aerr)
		}
	}
	return detail, false, nil
}

// eventHasClientOpID 判断一条工单事件的 payload 里是否带同一个 client_op_id。
//
// 解析失败一律当"没有"（不是错误）：这条判据只用于幂等重放，把一条读不懂的
// 历史 payload 当成错误会让"填结果"整条路 500。
func eventHasClientOpID(ev *mechops.WorkOrderEvent, opID string) bool {
	if ev == nil || strings.TrimSpace(ev.PayloadJSON) == "" {
		return false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		return false
	}
	got, ok := payload["client_op_id"].(string)
	return ok && strings.TrimSpace(got) == opID
}

// ReviewInput is the POST /orders/{id}/review payload (FR-504).
//
// T-33 加了两个字段（`parts_used` / `knowledge_candidates`）。**handler 只做
// 解码、原样透传**，闭集与上限校验都在 biz —— 与 status / level_code 的分层
// 一致（非法值要给 `mechops.invalid_argument`，那是 biz 的语义）。
type ReviewInput struct {
	RootCauseClass string   `json:"root_cause_class"`
	Timeline       []string `json:"timeline"`
	Improvements   []string `json:"improvements"`
	SLAMet         bool     `json:"sla_met"`
	// Rework answers "是否返修" (yes|no) — mandatory per PRD FR-405 (P2-6).
	// Stored in review_json.rework; independent of alert_labels.rework (which
	// only exists for alert-sourced orders).
	Rework string `json:"rework"`
	// PartsUsed 备件使用情况。**缺省（nil）不报错**，由 SubmitReview 补
	// `unknown` 并让 review_incomplete 为 true —— 前端还没这个字段，硬校验
	// 等于把现有复盘入口打成 400（设计 §4.4）。
	PartsUsed *PartsUsed `json:"parts_used,omitempty"`
	// KnowledgeCandidates 本单投稿的知识候选（≤5 条，title 必填）。
	KnowledgeCandidates []ReviewKnowledgeCandidate `json:"knowledge_candidates,omitempty"`
}

// SubmitReview stores the post-incident review.
//
// T-33 的三处改动（每一条都对应一个"否则验收不可实现"）：
//
//  1. **状态放开到 `closed`**。逾期定义就是"关单后 24h"，不放开则关单那一刻
//     复盘通道就关了 —— 整条验收在代码上不可实现。保留 `processing`（边修边
//     写）与 `resolved`（修完等关单）。`cancelled` **不放开**："这件事不做了"，
//     没有复盘对象，也不进绩效分母；`pending`/`assigned` 不放开（还没干活，
//     写出来的复盘只能是编的）；`escalated` 不放开（先回 `processing`，
//     不新增状态机边）。
//  2. **`reviewed_at` 列 write-once**：只有第一次提交时写。`review_json` 里的
//     `reviewed_at` 继续保持"最后一次修订"（既有语义不动），两者不互相同步
//     —— 用 JSON 里那个判逾期会把"按时补了又改一版"判成逾期。
//  3. **备件只记录不拒绝**：缺键补 `unknown`（review_incomplete 会变 true），
//     `used` 却说不出换了什么 → 400。
//
// `mttr` 的算法**一行没改**：关单后 `resolved_at` 必然非空，所以它自动用真实
// 恢复时刻，不会把"拖了一周才复盘"算进 MTTR（这正是放开 closed 不需要连带改
// 算法的原因）。
//
// Closing still requires a separate transition so the guard is exercised on the
// resolved→closed edge.
func (s *Service) SubmitReview(ctx context.Context, sc Scope, id uint64, in ReviewInput) (*mechops.WorkOrder, error) {
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, withTarget(err, TargetWorkOrder, uitoa(o.ID))
	}
	// T51-09：复盘是**读整张单之后才能写**的一步，所以它和详情同一条行级判据
	// （同一个 requireOrderAccess，不同的业务动作）。少了它，F 能给别人的单
	// 写复盘意见 —— 而复盘直接进 MTTR / 根因统计。
	if err := requireOrderAccess(sc, o, ActionOrderReviewWrite); err != nil {
		return nil, err
	}
	switch o.Status {
	case mechops.OrderProcessing, mechops.OrderResolved, mechops.OrderClosed:
		// 允许。
	case mechops.OrderCancelled:
		return nil, conflict("review cannot be submitted on a cancelled order: nothing was handled to review (the false-positive signal is carried by the alert label, not the work order)")
	default:
		// pending / assigned：还没人接单，没有可复盘的过程。
		// escalated：升级中，先回 processing（既有边）。
		return nil, conflict("review can only be submitted on processing, resolved or closed orders (got %s)", o.Status)
	}
	// P2-6 / FR-405: 复盘必填「根因、是否返修、是否需备件」。The write entry
	// rejects a missing root_cause_class / rework / parts answer with 400.
	if err := ValidateReviewRequired(in.RootCauseClass, in.Rework, in.PartsUsed); err != nil {
		return nil, err
	}
	if err := ValidatePartsUsed(in.PartsUsed); err != nil {
		return nil, err
	}
	if err := ValidateReviewKnowledgeCandidates(in.KnowledgeCandidates); err != nil {
		return nil, err
	}

	now := time.Now()
	rootCauseClass := strings.TrimSpace(in.RootCauseClass)
	rework, _ := NormalizeReviewRework(in.Rework)
	parts := *in.PartsUsed
	// 知识候选：status / submitted_by / submitted_at 由**服务端**写死。
	// 忽略请求里的值有两个理由：①`pending_review` 是本期唯一值，让客户端
	// 传等于开一个"传 published 就绕过审核"的口子；②投稿人必须是当前调用者，
	// 否则可以冒名投稿。
	candidates := make([]ReviewKnowledgeCandidate, 0, len(in.KnowledgeCandidates))
	for _, c := range in.KnowledgeCandidates {
		candidates = append(candidates, ReviewKnowledgeCandidate{
			Title: c.Title, Body: c.Body, Tags: c.Tags,
			Status: KnowledgeStatusPendingReview,
			// 投稿人 = 调用者（不接受客户端指定）。
			SubmittedBy: sc.UserID,
			SubmittedAt: now.Format(time.RFC3339),
		})
	}

	mttr := 0.0
	if o.FaultStartedAt != nil {
		end := now
		if o.ResolvedAt != nil {
			end = *o.ResolvedAt
		}
		mttr = end.Sub(*o.FaultStartedAt).Minutes()
	}
	// write-once：进来时是 nil 才写。这是逾期判定的**唯一**依据，也是
	// "补了复盘就自动撤销逾期"的全部实现（没有标记要清）。
	firstReview := o.ReviewedAt == nil
	if firstReview {
		o.ReviewedAt = &now
	}
	o.ReviewJSON = marshalJSON(map[string]any{
		"root_cause_class": rootCauseClass,
		"rework":           rework,
		"timeline":         in.Timeline,
		"improvements":     in.Improvements,
		"sla_met":          in.SLAMet,
		"mttr_minutes":     mttr,
		"reviewed_by":      sc.UserID,
		// 这个键是**最后一次修订**的时刻（每次覆写）。要与列
		// mechops_work_orders.reviewed_at（第一次）区分开 —— 见函数头第 2 条。
		"reviewed_at":          now.Format(time.RFC3339),
		"parts_used":           parts,
		"knowledge_candidates": candidates,
	})
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventNote, FromStatus: o.Status, ToStatus: o.Status,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: o.ReviewJSON, Note: reviewEventNote(firstReview),
	}
	if err := s.dep.Orders.UpdateOrder(ctx, o, ev); err != nil {
		return nil, err
	}
	return o, nil
}

// PRD-001 §2.3.2（裁决③）：`ListSkills` 与 `RunOrderAction` 已删除。
//
// 它们唯一的路由是 `GET /extension-points/skills` 与 `POST /orders/{id}/actions`，
// 两者都属 FR-404（标 P2/二期），PRD 的阅读指引写明"凡二期能力不得计入一期验收"。
//
// **保留不动**（历史兼容，不许再产生新行）：
//   - 审计常量 `auditmodel.ActionMechopsOrderAction`（历史 audit_logs 行有
//     `mechops_order_action` 这个 action 字符串）；
//   - 工单事件类型 `mechops.WOEventAction` 与 `IsValidWOEventType` 里那一支
//     （`mechops_work_order_events` 是 append-only 事实日志，历史行的
//     `event_type='action'` 必须仍被判为合法，否则读路径会把它当脏数据）。
