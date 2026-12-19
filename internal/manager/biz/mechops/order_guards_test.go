package mechops

// ---------------------------------------------------------------------------
// T-29 T02 验收：24h 判重矩阵 + 关单门禁的顺序 + force 的边界
//
// 五组断言，逐条对应设计 §3.2 / §3.4 / §6.2：
//
//	A. orderOccupiesDedupeSlot 的 7 状态 × 时间矩阵（**口径隔离在这一个函数里**，
//	   将来改口径只动它 + LiveSince 谓词）；
//	B. checkOrderDedupe 走完整用例：命中 / 不命中 / 建议单 / NULL fa / 空族；
//	C. force 必须带 ≥4 字理由（没有理由 → 400），带理由 → 放行且**留下
//	   duplicate_of**（半年后要靠它回答"为什么同一故障有两张单"）；
//	D. 关单门禁的**顺序**：缺处置措施时不报标注；两道都补齐就放行（P1 未复盘
//	   不再拦，PRD-001 FR-405 把复盘改成了「关闭后 24h 内」）；
//	E. force **不放宽**关单门禁：带 force 建的单，没有标注照样 409。
//
// 为什么这些用例要写在一起：它们共享同一条不变量 —— "谁占位、谁放行"。
// 分开写会让"改成创建后 24h 窗"这种口径变更漏掉一半的断言。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// dedupeHarness 是判重 / 门禁用例的最小装配：真实 Service + 四个 fake 仓储。
type dedupeHarness struct {
	svc       *Service
	orders    *fakeOrderRepo
	labels    *fakeLabelRepo
	alerts    *fakeAlertRepo
	resources *fakeResourceRepo
	nextID    uint64
}

func newDedupeHarness(t *testing.T) *dedupeHarness {
	t.Helper()
	labels := newLabelsForTests()
	alerts := newFakeAlertRepo()
	resources := newFakeResourceRepo()
	orders := newFakeOrderRepo()
	svc := New(Options{Labels: labels, Alerts: alerts, Resources: resources, Orders: orders})
	return &dedupeHarness{
		svc: svc, orders: orders, labels: labels, alerts: alerts, resources: resources, nextID: 500,
	}
}

// incident 建一条带判重键的告警（同一 dom 的设备）。
func (h *dedupeHarness) incident(id, faID uint64, family, dom string) *IncidentRow {
	res := h.resources.add(&mechops.Resource{
		ResourceCode: fmt.Sprintf("CAM-%d", id), Name: "camera",
		ResourceType: "camera", SiteID: 1, SectionCode: "SEC-1", Dom: dom,
	}, "")
	row := h.alerts.add(id, res.ID)
	row.FaID = uint64Ptr(faID)
	row.FaultFamily = family
	row.Title = "隧道 K12 照明回路失联"
	return row
}

// order 往仓储里放一张既有单（绕开 CreateOrder，ID / 时间可控）。
func (h *dedupeHarness) order(status string, faID uint64, family string, closedAt *time.Time) *mechops.WorkOrder {
	h.nextID++
	o := &mechops.WorkOrder{
		ID: h.nextID, OrderNo: fmt.Sprintf("MO-%d", h.nextID), Title: "既有单",
		PrimaryResourceID: 1, ResourceIDsJSON: "[1]", Status: status,
		LevelCode: mechops.LevelP3, FaID: uint64Ptr(faID), FaultFamily: family,
		ClosedAt: closedAt, Dom: "dom-a", SectionCode: "SEC-1", ReviewJSON: "{}",
	}
	h.orders.orders[o.ID] = o
	return o
}

// ---------------------------------------------------------------------------
// A. 占位状态矩阵
// ---------------------------------------------------------------------------

func TestOrderOccupiesDedupeSlotMatrix(t *testing.T) {
	now := time.Now()
	longAgo := now.Add(-30 * 24 * time.Hour)
	freshClose := now.Add(-1 * time.Hour)
	staleClose := now.Add(-25 * time.Hour)

	cases := []struct {
		name    string
		status  string
		created time.Time
		closed  *time.Time
		want    bool
		why     string
	}{
		// OPEN 永占位：不看时间。开了三天还没关的单若失去占位资格，同一故障
		// 就会有两张在途单 —— MTTR 双计、备件重复领用。
		{"pending", mechops.OrderPending, longAgo, nil, true, "有人已经开单了，只是还没人接"},
		{"assigned", mechops.OrderAssigned, longAgo, nil, true, "已派工，重复建单会让派工与绩效对不上"},
		{"processing", mechops.OrderProcessing, longAgo, nil, true, "正在干"},
		{"escalated", mechops.OrderEscalated, longAgo, nil, true, "升级中更需要让人看到既有单"},
		{"resolved", mechops.OrderResolved, longAgo, nil, true, "已修待关时同故障再报 = 修复无效信号"},
		// closed（已闭环）永不占位：PRD FR-401「24 小时内未闭环 → 409」；
		// 闭环即让位，返修/复发可以重新建单（2026-12-16 S-01 修正）。
		{"closed fresh", mechops.OrderClosed, longAgo, &freshClose, false, "已闭环即让位：返修/复发可重新建单"},
		{"closed stale", mechops.OrderClosed, longAgo, &staleClose, false, "闭环即让位（无冷却期）"},
		{"closed without time", mechops.OrderClosed, longAgo, nil, false, "缺 closed_at 的 closed 行同样不占位"},
		// cancelled 永不占位。
		{"cancelled", mechops.OrderCancelled, longAgo, nil, false, "取消的常见原因就是误报本身"},
		{"unknown status", "weird", longAgo, nil, false, "未知状态不占位（状态集合新增时默认放行而不是永拦）"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := &mechops.WorkOrder{Status: tc.status, CreatedAt: tc.created, ClosedAt: tc.closed}
			if got := orderOccupiesDedupeSlot(o, now); got != tc.want {
				t.Fatalf("orderOccupiesDedupeSlot(%s) = %v, want %v（%s）", tc.status, got, tc.want, tc.why)
			}
		})
	}
	if orderOccupiesDedupeSlot(nil, now) {
		t.Fatal("nil 工单不该占位")
	}
}

// ---------------------------------------------------------------------------
// B. 判重用例
// ---------------------------------------------------------------------------

func TestCheckOrderDedupeHitsOnlyLiveSameKey(t *testing.T) {
	cases := []struct {
		name     string
		status   string
		closedAt *time.Time
		props    string
		wantHit  bool
		why      string
	}{
		{"processing", mechops.OrderProcessing, nil, "{}", true, "在途单占位"},
		{"closed within cooldown", mechops.OrderClosed, timePtr(time.Now().Add(-time.Hour)), "{}", false, "已闭环即让位（PRD：未闭环才 409）"},
		{"closed beyond cooldown", mechops.OrderClosed, timePtr(time.Now().Add(-25 * time.Hour)), "{}", false, "已闭环即让位"},
		{"cancelled", mechops.OrderCancelled, nil, "{}", false, "作废单不拦真单"},
		{"suggestion order", mechops.OrderPending, nil, `{"source":"system_suggestion"}`, false, "建议单不占判重位"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDedupeHarness(t)
			inc := h.incident(9001, 12, "unreachable", "dom-a")
			h.order(tc.status, 12, "unreachable", tc.closedAt)
			// props 要写进既有单（上一次 order() 建的那张）。
			for _, o := range h.orders.orders {
				o.PropsJSON = tc.props
			}

			// 用一个**不会**命中判重的方式走到 checkOrderDedupe：直接调它。
			hit, err := h.svc.checkOrderDedupe(context.Background(), superScope(), 12, "unreachable", DedupeBypass{})
			if tc.wantHit {
				if err == nil {
					t.Fatalf("应当命中判重（%s），却放行了", tc.why)
				}
				if !errors.Is(err, ErrOrderDuplicate) {
					t.Fatalf("err = %v, want ErrOrderDuplicate", err)
				}
				if !errors.Is(err, errs.ErrConflict) {
					t.Fatalf("err = %v，必须同时 wrap errs.ErrConflict（否则忘记 mapError 时变 500）", err)
				}
				if hit != nil {
					t.Fatal("被拦时不该同时返回既有单（调用方会以为 force 成功了）")
				}
				var conflictErr *OrderConflictError
				if !errors.As(err, &conflictErr) {
					t.Fatalf("err = %T，want *OrderConflictError（409 的 details 靠它）", err)
				}
				if conflictErr.Existing == nil || conflictErr.RelatedCount != 1 {
					t.Fatalf("details = %+v, want 一张既有单 + related_count=1", conflictErr.ErrorDetail())
				}
				return
			}
			if err != nil {
				t.Fatalf("不该命中（%s），却报了 %v", tc.why, err)
			}
			if hit != nil {
				t.Fatalf("不该命中却返回了既有单 %d", hit.ID)
			}
			_ = inc
		})
	}
}

// 判重键不完整 → **不参与判重**（不按 primary_resource_id 兜底）。
func TestCheckOrderDedupeSkipsIncompleteKey(t *testing.T) {
	h := newDedupeHarness(t)
	h.incident(9001, 12, "unreachable", "dom-a")
	// 一张在途单，同 FA 同族。
	h.order(mechops.OrderProcessing, 12, "unreachable", nil)

	// ① NULL fa（现场报修 / 台账整改形状）
	if _, err := h.svc.checkOrderDedupe(context.Background(), superScope(), 0, "unreachable", DedupeBypass{}); err != nil {
		t.Fatalf("fa_id 为 0 时不该判重（没有立足点）：%v", err)
	}
	// ② 空族（"我们不知道它是什么"时判"同族重复"是虚构）
	if _, err := h.svc.checkOrderDedupe(context.Background(), superScope(), 12, "", DedupeBypass{}); err != nil {
		t.Fatalf("fault_family 为空串时不该判重：%v", err)
	}
	// ③ 同 FA 不同族 → 不是同一故障
	if _, err := h.svc.checkOrderDedupe(context.Background(), superScope(), 12, "overheat", DedupeBypass{}); err != nil {
		t.Fatalf("不同故障族不该判重（同一台设备的两个不同故障）：%v", err)
	}
}

// 多对一时返回**最新的一张**（id DESC），related_count 是命中总数。
func TestCheckOrderDedupeReturnsNewest(t *testing.T) {
	h := newDedupeHarness(t)
	first := h.order(mechops.OrderProcessing, 12, "unreachable", nil)
	second := h.order(mechops.OrderEscalated, 12, "unreachable", nil)

	_, err := h.svc.checkOrderDedupe(context.Background(), superScope(), 12, "unreachable", DedupeBypass{})
	var conflictErr *OrderConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("err = %v, want *OrderConflictError", err)
	}
	if conflictErr.Existing.ID != second.ID {
		t.Fatalf("existing = %d, want %d（取 id DESC 最新一张 = 当前该跟进的那张）",
			conflictErr.Existing.ID, second.ID)
	}
	if conflictErr.RelatedCount != 2 {
		t.Fatalf("related_count = %d, want 2（命中总数，不只是返回的那一张）", conflictErr.RelatedCount)
	}
	if first.ID == second.ID {
		t.Fatal("fixture 坏了：两张单 id 相同")
	}
}

// ---------------------------------------------------------------------------
// C. force 的边界
// ---------------------------------------------------------------------------

func TestDedupeForceRequiresReason(t *testing.T) {
	h := newDedupeHarness(t)
	h.order(mechops.OrderProcessing, 12, "unreachable", nil)

	for _, reason := range []string{"", "  ", "换", "换班 "} {
		// "换班 " 去掉空白后是 2 个字符 → 仍不足 4
		_, err := h.svc.checkOrderDedupe(context.Background(), superScope(), 12, "unreachable",
			DedupeBypass{Force: true, Reason: reason})
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("reason=%q: err = %v, want ErrInvalid（force 必须留痕：这是审计问题）", reason, err)
		}
	}
	// 即使**没有命中**也要校验：用户按了绕过键，半年后要能看到他按过。
	if _, err := h.svc.checkOrderDedupe(context.Background(), superScope(), 99, "unreachable",
		DedupeBypass{Force: true, Reason: ""}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("未命中时也必须校验理由，err = %v", err)
	}
}

func TestDedupeForceBypassesAndReportsDuplicateOf(t *testing.T) {
	h := newDedupeHarness(t)
	existing := h.order(mechops.OrderProcessing, 12, "unreachable", nil)

	hit, err := h.svc.checkOrderDedupe(context.Background(), superScope(), 12, "unreachable",
		DedupeBypass{Force: true, Reason: "换班交接，两个班组各留一张单"})
	if err != nil {
		t.Fatalf("带理由的 force 必须放行：%v", err)
	}
	if hit == nil || hit.ID != existing.ID {
		t.Fatalf("force 命中时必须回传既有单（事件 payload 要记 duplicate_of），got %+v", hit)
	}
}

// ---------------------------------------------------------------------------
// D. 关单门禁的顺序
// ---------------------------------------------------------------------------

// gateOrder 造一张 resolved 的单（可选 incident / level / resolution / review）。
func (h *dedupeHarness) gateOrder(id uint64, incidentID *uint64, level, resolution, review string) *mechops.WorkOrder {
	o := &mechops.WorkOrder{
		ID: id, OrderNo: fmt.Sprintf("MO-G-%d", id), IncidentID: incidentID,
		Status: mechops.OrderResolved, LevelCode: level, Dom: "dom-a",
		Resolution: resolution, ReviewJSON: review, Title: "门禁用例",
	}
	h.orders.orders[id] = o
	return o
}

func TestCloseGateOrderIsResolutionThenLabel(t *testing.T) {
	h := newDedupeHarness(t)
	inc := h.incident(9001, 12, "unreachable", "dom-a")
	ctx := context.Background()

	// ① 两样都缺（P1，且复盘也缺）→ 只报处置措施，但 blockers 给全集。
	h.gateOrder(1, &inc.ID, mechops.LevelP1, "", "{}")
	err := h.svc.checkCloseGates(ctx, h.orders.orders[1])
	if !errors.Is(err, ErrResolutionRequired) {
		t.Fatalf("err = %v, want ErrResolutionRequired（零依赖的那条先报）", err)
	}
	if errors.Is(err, ErrLabelRequired) {
		t.Fatal("缺处置措施时不该先报标注：先报零依赖的那条，装配缺陷才不会伪装成「你没写处置措施」")
	}
	var gateErr *CloseGateError
	if !errors.As(err, &gateErr) {
		t.Fatalf("err = %T, want *CloseGateError", err)
	}
	want := []string{CloseBlockerResolution, CloseBlockerLabel}
	if len(gateErr.Blockers) != len(want) {
		t.Fatalf("blockers = %v, want %v（一次给全集，用户不必来回两趟）", gateErr.Blockers, want)
	}
	for i := range want {
		if gateErr.Blockers[i] != want[i] {
			t.Fatalf("blockers = %v, want %v", gateErr.Blockers, want)
		}
	}

	// ② 补上处置措施 → 报标注（T-21 的码不变）。
	h.orders.orders[1].Resolution = "已更换电源模块"
	err = h.svc.checkCloseGates(ctx, h.orders.orders[1])
	if !errors.Is(err, ErrLabelRequired) {
		t.Fatalf("err = %v, want ErrLabelRequired", err)
	}
	if errors.As(err, &gateErr); gateErr.Primary != CloseBlockerLabel {
		t.Fatalf("primary = %q, want %q", gateErr.Primary, CloseBlockerLabel)
	}
	if len(gateErr.Blockers) != 1 {
		t.Fatalf("blockers = %v, want 只有 [%s]（复盘不是关单前置）", gateErr.Blockers, CloseBlockerLabel)
	}

	// ③ 补上标注 → **放行**：P1 没复盘也必须能关单。
	//    说明书 FR-405 是「关闭后 24 小时内复盘」，复盘是关单后的欠账；
	//    留一道 review_missing 会把「关闭后 24h 内」变成「关闭前必须先做」。
	if _, err := h.svc.PutAlertLabel(ctx, superScope(), inc.ID, validAnswer()); err != nil {
		t.Fatalf("PutAlertLabel: %v", err)
	}
	if err := h.svc.checkCloseGates(ctx, h.orders.orders[1]); err != nil {
		t.Fatalf("P1 未复盘却被拦下：%v（FR-405：复盘在关单之后，24h 内）", err)
	}

	// ④ 复盘填了同样放行（复盘的写入不再影响关单结论）。
	h.orders.orders[1].ReviewJSON = `{"root_cause_class":"power"}`
	if err := h.svc.checkCloseGates(ctx, h.orders.orders[1]); err != nil {
		t.Fatalf("两样都满足却仍被拦：%v", err)
	}

	// ⑤ P3 走同一条路径：标注 + 处置措施齐了就放行。
	h.gateOrder(2, &inc.ID, mechops.LevelP3, "已复位", "{}")
	if err := h.svc.checkCloseGates(ctx, h.orders.orders[2]); err != nil {
		t.Fatalf("P3 的关单门禁只有两道：%v", err)
	}
}

// 只有空白字符的处置措施等于没填（R-7：门禁只校 TrimSpace，不做文本质量判断）。
func TestCloseGateTreatsBlankResolutionAsMissing(t *testing.T) {
	h := newDedupeHarness(t)
	inc := h.incident(9002, 13, "unreachable", "dom-a")
	h.gateOrder(3, &inc.ID, mechops.LevelP3, "   \n\t ", "{}")
	err := h.svc.checkCloseGates(context.Background(), h.orders.orders[3])
	if !errors.Is(err, ErrResolutionRequired) {
		t.Fatalf("err = %v, want ErrResolutionRequired（全空白 = 未填）", err)
	}
}

// ---------------------------------------------------------------------------
// E. force 只放宽判重：关单门禁一概不放宽
// ---------------------------------------------------------------------------

func TestForceDoesNotRelaxCloseGates(t *testing.T) {
	h := newDedupeHarness(t)
	ctx := context.Background()
	inc := h.incident(9003, 12, "unreachable", "dom-a")
	// 既有在途单：让"不带 force 的建单"必然 409。
	h.order(mechops.OrderProcessing, 12, "unreachable", nil)

	bypass := DedupeBypass{Force: true, Reason: "换班交接，两个班组各留一张单"}
	created, err := h.svc.CreateOrder(ctx, superScope(), &mechops.WorkOrder{
		IncidentID: &inc.ID, Title: "第二张单", LevelCode: mechops.LevelP2,
	}, bypass)
	if err != nil {
		t.Fatalf("带理由的 force 必须能建单：%v", err)
	}
	if created.FaID == nil || *created.FaID != 12 || created.FaultFamily != "unreachable" {
		t.Fatalf("判重键没从 incident 继承：fa=%v family=%q", created.FaID, created.FaultFamily)
	}

	// 推进到 resolved，然后**不带标注**关单：force 帮不上忙。
	created.Status = mechops.OrderResolved
	if _, err := h.svc.TransitionOrder(ctx, superScope(), created.ID, mechops.OrderClosed, "关单"); !errors.Is(err, ErrResolutionRequired) {
		t.Fatalf("err = %v, want ErrResolutionRequired（force 不放宽处置措施）", err)
	}
	created.Resolution = "已更换电源模块"
	if _, err := h.svc.TransitionOrder(ctx, superScope(), created.ID, mechops.OrderClosed, "关单"); !errors.Is(err, ErrLabelRequired) {
		t.Fatalf("err = %v, want ErrLabelRequired（force 不放宽关单三问）", err)
	}
}

// 告警建单的故障起点 = incident.first_fired_at，并在 props 标出来源。
// 手工单（现场报修 / 台账整改）不写这个键 —— 见 order_guards.go 的取值块。
func TestCreateOrderInheritsIncidentFaultStart(t *testing.T) {
	h := newDedupeHarness(t)
	inc := h.incident(9010, 12, "unreachable", "dom-a")
	startedAt := time.Date(2026, 12, 12, 6, 30, 0, 0, time.UTC)
	inc.FirstFiredAt = startedAt

	order, err := h.svc.CreateOrder(context.Background(), superScope(), &mechops.WorkOrder{
		IncidentID: &inc.ID, LevelCode: mechops.LevelP3,
	}, DedupeBypass{})
	if err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	if order.FaultStartedAt == nil || !order.FaultStartedAt.Equal(startedAt) {
		t.Fatalf("fault_started_at = %v, want %v（告警单的故障起点 = 告警首次触发时刻；"+
			"留空会让告警单的 downtime_minutes 永远是 null）", order.FaultStartedAt, startedAt)
	}
	props := map[string]any{}
	if err := json.Unmarshal([]byte(order.PropsJSON), &props); err != nil {
		t.Fatalf("props_json: %v", err)
	}
	if props["source"] != OrderSourceAlert {
		t.Fatalf("props.source = %v, want %q", props["source"], OrderSourceAlert)
	}
	if props["fault_started_source"] != FaultStartedSourceIncident {
		t.Fatalf("props.fault_started_source = %v, want %q",
			props["fault_started_source"], FaultStartedSourceIncident)
	}
	// 存量单与手工单**没有这个键** = 没有故障起点：不写 "unknown" 这种取值。
	if _, exists := props["fault_started_at"]; exists {
		t.Fatalf("props 里不该再放一份 fault_started_at（列里已有）：%v", props)
	}

	// 调用方显式给了故障起点时尊重调用方（不覆盖），**且不写来源键**：
	// 那个值的来源不可考（现场口述 / 上级工单 / 外部系统），标成 "incident"
	// 会让 T-30 的 SLA 归因归错源。"有键 = 来源可考，无键 = 来源不可考"。
	explicit := time.Date(2026, 12, 12, 7, 0, 0, 0, time.UTC)
	h2 := newDedupeHarness(t)
	inc2 := h2.incident(9011, 13, "overheat", "dom-a")
	inc2.FirstFiredAt = startedAt
	second, err := h2.svc.CreateOrder(context.Background(), superScope(), &mechops.WorkOrder{
		IncidentID: &inc2.ID, LevelCode: mechops.LevelP3, FaultStartedAt: &explicit,
	}, DedupeBypass{})
	if err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	if second.FaultStartedAt == nil || !second.FaultStartedAt.Equal(explicit) {
		t.Fatalf("fault_started_at = %v, want %v（调用方显式值优先）", second.FaultStartedAt, explicit)
	}
	explicitProps := map[string]any{}
	if err := json.Unmarshal([]byte(second.PropsJSON), &explicitProps); err != nil {
		t.Fatalf("props_json: %v", err)
	}
	if _, exists := explicitProps["fault_started_source"]; exists {
		t.Fatalf("显式传 fault_started_at 时不该写来源键（值不是从 incident 来的）：%v", explicitProps)
	}
	// 但 props.source 与故障起点无关，显式路径照写 —— 两件事不要一起删。
	if explicitProps["source"] != OrderSourceAlert {
		t.Fatalf("props.source = %v, want %q（来源与故障起点是两个维度）",
			explicitProps["source"], OrderSourceAlert)
	}
}

// CreateOrder 在命中判重时返回 409 形状的错误（并且不写库）。
func TestCreateOrderRejectsDuplicateByDefault(t *testing.T) {
	h := newDedupeHarness(t)
	inc := h.incident(9004, 12, "unreachable", "dom-a")
	existing := h.order(mechops.OrderProcessing, 12, "unreachable", nil)
	before := len(h.orders.orders)

	_, err := h.svc.CreateOrder(context.Background(), superScope(), &mechops.WorkOrder{
		IncidentID: &inc.ID, Title: "重复单",
	}, DedupeBypass{})
	if !errors.Is(err, ErrOrderDuplicate) {
		t.Fatalf("err = %v, want ErrOrderDuplicate", err)
	}
	if len(h.orders.orders) != before {
		t.Fatal("被拦下的建单不该写库")
	}
	var conflictErr *OrderConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("err = %T, want *OrderConflictError", err)
	}
	if conflictErr.Existing.ID != existing.ID {
		t.Fatalf("existing = %d, want %d", conflictErr.Existing.ID, existing.ID)
	}
	// 409 的 details 必须能给出既有单的关键字段（前端要展示"已有单 #345 正在处理"）。
	detail, ok := conflictErr.ErrorDetail().(OrderConflictDetail)
	if !ok {
		t.Fatalf("ErrorDetail() = %T, want OrderConflictDetail", conflictErr.ErrorDetail())
	}
	if detail.ExistingOrder.Status != mechops.OrderProcessing || !detail.AcceptForce {
		t.Fatalf("details = %+v, want status + accept_force", detail)
	}
}
