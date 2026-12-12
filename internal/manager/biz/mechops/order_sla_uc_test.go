package mechops

// ---------------------------------------------------------------------------
// T-30 SLA 派生与超时升级的矩阵验证（FR-406）
//
// 三组断言：
//
//	① 建单冻结：时限读 mechops_alert_levels.default_sla_minutes（不是常量），
//	   且可断言的等式 `sla_due_at - sla_minutes == fault_started_at` 成立。
//	② unknown 的两种原因：source_missing / level_unknown，都不许静默。
//	③ 幂等 6 条矩阵，重点是第 3 条 —— **被人从 escalated 推回 processing 之后
//	   仍然超时，不能二次升级**（只靠状态判断的实现在这一条上必挂）。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// slaTestLevels 是级别目录替身。**数值不重要**：断言的是"读的是这一列"，
// 不是"P1 等于 15"。真值由 store 的种子与 DBA 维护，代码里不写常量。
func slaTestLevels() []*mechops.AlertLevel {
	return []*mechops.AlertLevel{
		{LevelCode: mechops.LevelP1, DefaultSLAMinutes: 15},
		{LevelCode: mechops.LevelP2, DefaultSLAMinutes: 30},
		{LevelCode: mechops.LevelP3, DefaultSLAMinutes: 120},
		{LevelCode: mechops.LevelP4, DefaultSLAMinutes: 480},
	}
}

// ---------------------------------------------------------------------------
// ① 建单冻结
// ---------------------------------------------------------------------------

func TestStampSLAOnCreateUsesCatalogRow(t *testing.T) {
	svc, orders, _, types := newCostService(t)
	types.levels = slaTestLevels()

	start := time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)
	o := alertOrder(1, mechops.LevelP2)
	o.FaultStartedAt = &start
	orders.orders[o.ID] = o

	svc.stampSLAOnCreate(context.Background(), o)

	if o.SLAMinutes == nil || *o.SLAMinutes != 30 {
		t.Fatalf("sla_minutes = %v, want 30 (P2's catalog value)", o.SLAMinutes)
	}
	if o.SLADueAt == nil {
		t.Fatal("sla_due_at is nil")
	}
	// **可断言的等式**：起点 == 到期 - 时限。这条等式同时证明了
	// "SLA 起点与 downtime_minutes 同源"（都是 fault_started_at）。
	back := o.SLADueAt.Add(-time.Duration(*o.SLAMinutes) * time.Minute)
	if !back.Equal(start) {
		t.Fatalf("sla_due_at - sla_minutes = %v, want fault_started_at %v", back, start)
	}
	if got := o.SLADueAt.Sub(start); got != 30*time.Minute {
		t.Fatalf("sla_due_at - fault_started_at = %v, want 30m", got)
	}
}

func TestStampSLAOnCreateFollowsCatalogChange(t *testing.T) {
	// 运维把 P2 从 30 改到 45：**代码不用改、不用发版**，下一张单就是 45。
	svc, _, _, types := newCostService(t)
	types.levels = []*mechops.AlertLevel{{LevelCode: mechops.LevelP2, DefaultSLAMinutes: 45}}
	start := time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)
	o := alertOrder(1, mechops.LevelP2)
	o.FaultStartedAt = &start

	svc.stampSLAOnCreate(context.Background(), o)

	if o.SLAMinutes == nil || *o.SLAMinutes != 45 {
		t.Fatalf("sla_minutes = %v, want 45 (the catalog row, not a constant)", o.SLAMinutes)
	}
}

func TestStampSLAOnCreateUnknownReasons(t *testing.T) {
	svc, _, _, types := newCostService(t)
	types.levels = slaTestLevels()
	start := time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)

	// ① 来源不可考：手工单（props 里没有 fault_started_source）→ 不写。
	manual := &mechops.WorkOrder{
		ID: 1, LevelCode: mechops.LevelP1, FaultStartedAt: &start,
		PropsJSON: `{"source":"field_report"}`, ReviewJSON: "{}",
	}
	svc.stampSLAOnCreate(context.Background(), manual)
	if manual.SLAMinutes != nil || manual.SLADueAt != nil {
		t.Fatalf("manual order got sla snapshots (%v / %v), want both nil", manual.SLAMinutes, manual.SLADueAt)
	}
	if v := DeriveOrderSLA(manual, start); v.State != SLAStateUnknown || v.UnknownReason != SLAUnknownSourceMissing {
		t.Fatalf("manual order sla = %+v, want unknown/source_missing", v)
	}

	// ② 来源可考但目录里没有这一级 → 不写，且原因是 level_unknown（不是
	//    source_missing）—— 两种缺口要能被区分，否则现场不知道该补哪一头。
	orphan := alertOrder(2, mechops.LevelP4)
	orphan.FaultStartedAt = &start
	types.levels = nil
	svc.stampSLAOnCreate(context.Background(), orphan)
	if orphan.SLAMinutes != nil || orphan.SLADueAt != nil {
		t.Fatalf("orphan level got sla snapshots (%v / %v), want both nil", orphan.SLAMinutes, orphan.SLADueAt)
	}
	if v := DeriveOrderSLA(orphan, start); v.State != SLAStateUnknown || v.UnknownReason != SLAUnknownLevelUnknown {
		t.Fatalf("orphan level sla = %+v, want unknown/level_unknown", v)
	}
}

// ---------------------------------------------------------------------------
// ② 派生状态矩阵
// ---------------------------------------------------------------------------

func TestDeriveOrderSLAStates(t *testing.T) {
	start := time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)
	due := start.Add(15 * time.Minute)
	now := start.Add(time.Hour)
	before := start.Add(10 * time.Minute)
	after := start.Add(20 * time.Minute)
	withSLA := func() *mechops.WorkOrder {
		o := alertOrder(1, mechops.LevelP1)
		o.FaultStartedAt = &start
		o.SLAMinutes = i32(15)
		o.SLADueAt = &due
		return o
	}

	cases := []struct {
		name       string
		now        time.Time
		mutate     func(*mechops.WorkOrder)
		wantState  string
		wantRemain bool
	}{
		{"在途未超时 → running", start.Add(10 * time.Minute), func(o *mechops.WorkOrder) {}, SLAStateRunning, true},
		{"在途已超时 → breached", now, func(o *mechops.WorkOrder) {}, SLAStateBreached, true},
		{"已恢复且在时限内 → met", now, func(o *mechops.WorkOrder) { o.ResolvedAt = &before }, SLAStateMet, false},
		{"已恢复但超时 → breached", now, func(o *mechops.WorkOrder) { o.ResolvedAt = &after }, SLAStateBreached, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := withSLA()
			tc.mutate(o)
			got := DeriveOrderSLA(o, tc.now)
			if got.State != tc.wantState {
				t.Fatalf("state = %q, want %q (view %+v)", got.State, tc.wantState, got)
			}
			if (got.RemainingMinutes != nil) != tc.wantRemain {
				t.Fatalf("remaining = %v, want present=%v", got.RemainingMinutes, tc.wantRemain)
			}
			if got.SLAMinutes == nil || *got.SLAMinutes != 15 {
				t.Fatalf("sla_minutes = %v, want the frozen 15", got.SLAMinutes)
			}
		})
	}

	// 在途且已超时时 remaining 是**负数**：把"超了多少"直接写在同一个字段上，
	// 前端不需要再减一次。
	o := withSLA()
	o.SLADueAt = &before
	if v := DeriveOrderSLA(o, now); v.RemainingMinutes == nil || *v.RemainingMinutes != -50 {
		t.Fatalf("remaining = %v, want -50 (now - due)", v.RemainingMinutes)
	}
}

// TestSLADisagreementFlag 钉住"人工勾选与系统口径打架"的唯一信号。
func TestSLADisagreementFlag(t *testing.T) {
	start := time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)
	due := start.Add(15 * time.Minute)
	now := start.Add(time.Hour)
	o := alertOrder(1, mechops.LevelP1)
	o.FaultStartedAt = &start
	o.SLAMinutes = i32(15)
	o.SLADueAt = &due

	// 系统说超时了，人勾了"达成" → 分歧。
	o.ReviewJSON = `{"sla_met":true}`
	if v := DeriveOrderSLA(o, now); !v.Disagreement {
		t.Fatal("breached + human says met must flag disagreement")
	}
	o.ReviewJSON = `{"sla_met":false}`
	if v := DeriveOrderSLA(o, now); v.Disagreement {
		t.Fatal("breached + human says not met must NOT flag disagreement")
	}
	// 还没复盘（缺键）不是分歧。
	o.ReviewJSON = "{}"
	if v := DeriveOrderSLA(o, now); v.Disagreement {
		t.Fatal("no review must NOT flag disagreement")
	}
}

// ---------------------------------------------------------------------------
// ③ 幂等 6 条矩阵
// ---------------------------------------------------------------------------

// TestScanOrderSLAIdempotencyMatrix 是设计 §7.3 的六条断言。
func TestScanOrderSLAIdempotencyMatrix(t *testing.T) {
	ctx := context.Background()
	svc, orders, settings, types := newCostService(t)
	settings.setCostRates(12000, 500)
	types.levels = slaTestLevels()

	overdue := time.Now().Add(-2 * time.Hour)
	due := overdue
	startAt := due.Add(-15 * time.Minute)
	newOrder := func(id uint64, status string) *mechops.WorkOrder {
		o := alertOrder(id, mechops.LevelP1)
		o.Status = status
		o.FaultStartedAt = &startAt
		o.SLAMinutes = i32(15)
		o.SLADueAt = &due
		orders.orders[id] = o
		return o
	}

	// 1. pending + 超时 + 未升级 → 升级一次。
	pending := newOrder(1, mechops.OrderPending)
	res, err := svc.ScanOrderSLA(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Escalated != 1 || res.Scanned != 1 {
		t.Fatalf("first scan = %+v, want 1 scanned / 1 escalated", res)
	}
	if pending.Status != mechops.OrderEscalated {
		t.Fatalf("status = %q, want escalated", pending.Status)
	}
	if pending.SLAEscalatedAt == nil {
		t.Fatal("sla_escalated_at is nil after escalation")
	}
	if len(orders.events) != 1 {
		t.Fatalf("events = %d, want 1", len(orders.events))
	}
	ev := orders.events[0]
	if ev.EventType != mechops.WOEventEscalated {
		t.Fatalf("event type = %q, want escalated", ev.EventType)
	}
	if ev.Source != mechops.EventSourceSystem {
		t.Fatalf("event source = %q, want system", ev.Source)
	}
	if ev.ActorID != nil {
		t.Fatalf("actor_id = %v, want nil (nobody pressed a button)", ev.ActorID)
	}
	if ev.FromStatus != mechops.OrderPending || ev.ToStatus != mechops.OrderEscalated {
		t.Fatalf("event edge = %s→%s, want pending→escalated", ev.FromStatus, ev.ToStatus)
	}

	// 2. 再跑一轮 → 零变化（幂等主断言）。
	res, err = svc.ScanOrderSLA(ctx)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if res.Scanned != 0 || res.Escalated != 0 {
		t.Fatalf("second scan = %+v, want zero work", res)
	}
	if len(orders.events) != 1 {
		t.Fatalf("events = %d after second scan, want 1", len(orders.events))
	}

	// 3. **被人从 escalated 推回 processing 后仍超时 → 不二次升级。**
	//    这是整张表里唯一"不写这条测试就一定会踩"的坑：escalated→processing
	//    是合法边，如果幂等只靠状态判断，这张单会被升级第二次。
	pending.Status = mechops.OrderProcessing
	again, err := svc.escalateOverdueOrder(ctx, pending.ID, time.Now())
	if err != nil {
		t.Fatalf("escalate after rollback: %v", err)
	}
	if again {
		t.Fatal("order escalated a SECOND time after being pushed back to processing")
	}
	if pending.Status != mechops.OrderProcessing {
		t.Fatalf("status = %q, want it left untouched", pending.Status)
	}
	if len(orders.events) != 1 {
		t.Fatalf("events = %d, want 1 (no duplicate escalation)", len(orders.events))
	}

	// 4. resolved 但曾超时 → 不升级（扫描谓词里没有 resolved），而派生状态
	//    仍然是 breached：违规要记，升级不必。
	resolved := newOrder(2, mechops.OrderResolved)
	at := overdue.Add(time.Hour)
	resolved.ResolvedAt = &at
	if res, err := svc.ScanOrderSLA(ctx); err != nil {
		t.Fatalf("scan: %v", err)
	} else if res.Escalated != 0 {
		t.Fatalf("resolved order was escalated: %+v", res)
	}
	if v := DeriveOrderSLA(resolved, time.Now()); v.State != SLAStateBreached {
		t.Fatalf("resolved overdue order sla = %q, want breached", v.State)
	}
	if resolved.SLAEscalatedAt != nil {
		t.Fatal("resolved order must not carry an escalation stamp")
	}

	// 5. 手工单（sla_due_at 为 NULL）→ 永不升级。
	manual := alertOrder(3, mechops.LevelP1)
	manual.PropsJSON = `{"source":"field_report"}`
	orders.orders[manual.ID] = manual
	// 6. 已取消 → 永不升级（哪怕它同时超时）。
	cancelled := newOrder(4, mechops.OrderCancelled)
	cancelled.SLADueAt = &due

	res, err = svc.ScanOrderSLA(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	// **Scanned 必须是 0**：手工单、已取消、已恢复的单一条都不该被扫出来。
	// 只断言 Escalated 会放过"扫出来一大堆然后在内存里全部跳过"的回归
	// （SQL 谓词少一条时就是这样：结果看着对，代价与事件量都不对）。
	if res.Scanned != 0 || res.Escalated != 0 {
		t.Fatalf("manual/cancelled/resolved orders were scanned: %+v", res)
	}
	if manual.Status != mechops.OrderPending || cancelled.Status != mechops.OrderCancelled {
		t.Fatalf("manual=%q cancelled=%q, want both untouched", manual.Status, cancelled.Status)
	}
}

// TestOrderTransitionsCarryEscalationEdges 钉住 T-30 对 HLD 7.4 的两条增补。
//
// 只断言"多了哪两条"与"原来的边一条没少"：这张表是冻结规格，多做一次全量快照
// 比对能在有人顺手改别的边时立刻红。
func TestOrderTransitionsCarryEscalationEdges(t *testing.T) {
	for _, from := range []string{mechops.OrderPending, mechops.OrderAssigned} {
		edges, ok := orderTransitions[from]
		if !ok {
			t.Fatalf("%s has no outgoing edges", from)
		}
		if got := edges[mechops.OrderEscalated]; got != mechops.WOEventEscalated {
			t.Fatalf("%s→escalated event = %q, want %q (T-30 增补)", from, got, mechops.WOEventEscalated)
		}
	}
	// 原有边一条不少（HLD 7.4）。
	want := map[string]map[string]string{
		mechops.OrderPending:    {mechops.OrderAssigned: mechops.WOEventAssigned, mechops.OrderCancelled: mechops.WOEventCancelled},
		mechops.OrderAssigned:   {mechops.OrderProcessing: mechops.WOEventAcknowledged, mechops.OrderCancelled: mechops.WOEventCancelled},
		mechops.OrderProcessing: {mechops.OrderResolved: mechops.WOEventResolved, mechops.OrderEscalated: mechops.WOEventEscalated},
		mechops.OrderEscalated:  {mechops.OrderProcessing: mechops.WOEventAcknowledged, mechops.OrderResolved: mechops.WOEventResolved},
		mechops.OrderResolved:   {mechops.OrderClosed: mechops.WOEventClosed, mechops.OrderProcessing: mechops.WOEventReopened},
	}
	for from, edges := range want {
		for to, ev := range edges {
			if got := orderTransitions[from][to]; got != ev {
				t.Fatalf("%s→%s event = %q, want %q", from, to, got, ev)
			}
		}
	}
	// 没有"降级"边：自动降级会擦掉"曾经超时"这个事实（它要进 T-49 绩效）。
	if _, ok := orderTransitions[mechops.OrderEscalated][mechops.OrderPending]; ok {
		t.Fatal("escalated→pending must not exist (no automatic downgrade)")
	}
}
