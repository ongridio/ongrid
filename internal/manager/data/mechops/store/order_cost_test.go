package store

// ---------------------------------------------------------------------------
// T-30 存储层验证（FR-406）
//
// biz 层测的是"公式与门禁"，这一层测的是**只有 SQL 能做到的那部分**：
//
//	① 快照 write-once：第二次补录不改 labor_rate_cent（COALESCE 落库）
//	② `IS NULL` 与 `= 0` 在库里真的可区分（"待补录"能被数出来）
//	③ 超时扫描的三道闸（含 "已升级过" 与 "已取消"）
//	④ 单均成本的聚合：cancelled 不进分母、整数除法逐分正确
//
// 为什么这些必须在 store 层跑：`COALESCE`、`IS NULL`、整数除法与 GROUP BY 的
// 方言行为无法用内存替身证明 —— 替身只会证明"替身自己是这么写的"。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// intPtr / int64Ptr 是本文件的取值辅助（store 包内没有共用的同名函数）。
func intPtr(v int) *int { return &v }

func int64Ptr(v int64) *int64 { return &v }

func newCostRepo(t *testing.T) *Repo {
	t.Helper()
	db := testDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return New(db)
}

// seedOrder 插入一张工单（order_no 唯一，其余列取零值即可）。
func seedOrder(t *testing.T, r *Repo, o *mechops.WorkOrder) *mechops.WorkOrder {
	t.Helper()
	if o.OrderNo == "" {
		o.OrderNo = fmt.Sprintf("MO-%d", o.ID)
	}
	if o.LevelCode == "" {
		o.LevelCode = mechops.LevelP3
	}
	if o.Status == "" {
		o.Status = mechops.OrderPending
	}
	o.ReviewJSON = "{}"
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventCreated, ToStatus: o.Status,
		Source: mechops.EventSourceAPI, PayloadJSON: "{}",
	}
	if err := r.CreateOrder(context.Background(), o, ev); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	return o
}

// ---------------------------------------------------------------------------
// ① 快照 write-once
// ---------------------------------------------------------------------------

func TestUpdateOrderCostSnapshotIsWriteOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCostRepo(t)
	o := seedOrder(t, r, &mechops.WorkOrder{Title: "K12 照明失联", Dom: "dom-a", SectionCode: "SEC-1"})

	// 第一次补录：两列快照落库。
	if err := r.UpdateOrderCost(ctx, biz.OrderCostWrite{
		OrderID:              o.ID,
		LaborMinutes:         intPtr(90),
		LaborRateCent:        int64Ptr(12000),
		DowntimeLossRateCent: int64Ptr(500),
	}, &mechops.WorkOrderEvent{
		EventType: mechops.WOEventNote, Source: mechops.EventSourceAPI,
		PayloadJSON: `{"cost_patch":["labor_minutes"]}`, Note: "成本补录",
	}); err != nil {
		t.Fatalf("first UpdateOrderCost: %v", err)
	}

	// 第二次补录：带着**不同的**费率快照来，落库值必须还是第一次那个。
	if err := r.UpdateOrderCost(ctx, biz.OrderCostWrite{
		OrderID:              o.ID,
		PartsCostCent:        int64Ptr(7000),
		LaborRateCent:        int64Ptr(24000),
		DowntimeLossRateCent: int64Ptr(999),
	}, &mechops.WorkOrderEvent{
		EventType: mechops.WOEventNote, Source: mechops.EventSourceAPI,
		PayloadJSON: `{"cost_patch":["parts_cost_cent"]}`, Note: "成本补录",
	}); err != nil {
		t.Fatalf("second UpdateOrderCost: %v", err)
	}

	got, err := r.GetOrder(ctx, o.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if got.LaborRateCent == nil || *got.LaborRateCent != 12000 {
		t.Fatalf("labor_rate_cent = %v, want 12000 (write-once)", got.LaborRateCent)
	}
	if got.DowntimeLossRateCent == nil || *got.DowntimeLossRateCent != 500 {
		t.Fatalf("downtime_loss_rate_cent = %v, want 500 (write-once)", got.DowntimeLossRateCent)
	}
	// 成本列本身是**可累进**的（备件可以多次领用），不是 write-once。
	if got.PartsCostCent == nil || *got.PartsCostCent != 7000 {
		t.Fatalf("parts_cost_cent = %v, want 7000", got.PartsCostCent)
	}
	if got.LaborMinutes == nil || *got.LaborMinutes != 90 {
		t.Fatalf("labor_minutes = %v, want 90 (第一次的值不该被第二次抹掉)", got.LaborMinutes)
	}
	// 留痕：两次补录 = 两条 note 事件（一条 created + 两条 note）。
	events, err := r.ListOrderEvents(ctx, o.ID)
	if err != nil {
		t.Fatalf("ListOrderEvents: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("events = %d, want 3 (created + 2 cost notes)", len(events))
	}
}

// ---------------------------------------------------------------------------
// ② NULL 与 0 在库里可区分
// ---------------------------------------------------------------------------

func TestCostColumnsDistinguishNullFromZero(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCostRepo(t)
	// A：明确"没花备件的钱"。B：还没人填。
	a := seedOrder(t, r, &mechops.WorkOrder{OrderNo: "MO-A", Title: "A", Dom: "dom-a"})
	seedOrder(t, r, &mechops.WorkOrder{OrderNo: "MO-B", Title: "B", Dom: "dom-a"})

	if err := r.UpdateOrderCost(ctx, biz.OrderCostWrite{
		OrderID: a.ID, PartsCostCent: int64Ptr(0), ContractorCostCent: int64Ptr(0),
	}, nil); err != nil {
		t.Fatalf("UpdateOrderCost: %v", err)
	}

	var nullCount, zeroCount int64
	if err := r.db.Table((mechops.WorkOrder{}).TableName()).
		Where("parts_cost_cent IS NULL").Count(&nullCount).Error; err != nil {
		t.Fatalf("count null: %v", err)
	}
	if err := r.db.Table((mechops.WorkOrder{}).TableName()).
		Where("parts_cost_cent = 0").Count(&zeroCount).Error; err != nil {
		t.Fatalf("count zero: %v", err)
	}
	if nullCount != 1 || zeroCount != 1 {
		t.Fatalf("IS NULL = %d, = 0 = %d; want exactly 1 of each（NULL 与 0 必须可分）",
			nullCount, zeroCount)
	}
	// 关单门禁的那道题必须在 SQL 层可数：待补录 = IS NULL，不是 = 0。
	if zeroCount == 0 {
		t.Fatal("an explicit 0 was stored as NULL")
	}
}

// ---------------------------------------------------------------------------
// ③ 超时扫描的三道闸
// ---------------------------------------------------------------------------

func TestListOrdersForSLAScanGates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCostRepo(t)
	now := time.Now()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	mk := func(no, status string, due *time.Time, escalated *time.Time) *mechops.WorkOrder {
		o := seedOrder(t, r, &mechops.WorkOrder{OrderNo: no, Title: no, Dom: "dom-a", Status: status})
		o.SLAMinutes = intPtr(15)
		o.SLADueAt = due
		o.SLAEscalatedAt = escalated
		if err := r.db.Model(&mechops.WorkOrder{}).Where("id = ?", o.ID).
			Updates(map[string]any{
				"sla_minutes": 15, "sla_due_at": due, "sla_escalated_at": escalated,
			}).Error; err != nil {
			t.Fatalf("seed sla columns: %v", err)
		}
		return o
	}

	want := mk("MO-PENDING", mechops.OrderPending, &past, nil)
	mk("MO-ASSIGNED", mechops.OrderAssigned, &past, nil)
	mk("MO-PROCESSING", mechops.OrderProcessing, &past, nil)
	mk("MO-ESCALATED-STATE", mechops.OrderEscalated, &past, nil) // 已在 escalated 状态
	mk("MO-ALREADY", mechops.OrderProcessing, &past, &past)      // 已经升级过一次
	mk("MO-CANCELLED", mechops.OrderCancelled, &past, nil)
	mk("MO-RESOLVED", mechops.OrderResolved, &past, nil)
	mk("MO-CLOSED", mechops.OrderClosed, &past, nil)
	mk("MO-NOT-DUE", mechops.OrderPending, &future, nil)
	mk("MO-NO-SLA", mechops.OrderPending, nil, nil) // 手工单：sla_due_at 为 NULL

	rows, err := r.ListOrdersForSLAScan(ctx, now, 50)
	if err != nil {
		t.Fatalf("ListOrdersForSLAScan: %v", err)
	}
	got := make(map[uint64]bool, len(rows))
	for _, row := range rows {
		got[row.ID] = true
	}
	if len(rows) != 3 {
		t.Fatalf("scan returned %d rows, want 3 (pending/assigned/processing 各一条): %+v", len(rows), rows)
	}
	if !got[want.ID] {
		t.Fatal("the overdue pending order is missing from the scan")
	}
	// 顺序：最老的先处理（这里 due 相同，按 id 升序兜底稳定）。
	for i := 1; i < len(rows); i++ {
		if rows[i-1].SLADueAt.After(*rows[i].SLADueAt) {
			t.Fatalf("rows are not ordered by sla_due_at asc: %+v", rows)
		}
	}
}

// TestUpdateOrderEscalationStampIsWriteOnce 钉住 UpdateOrder 里那条
// `WHERE sla_escalated_at IS NULL` 的语句。
func TestUpdateOrderEscalationStampIsWriteOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCostRepo(t)
	o := seedOrder(t, r, &mechops.WorkOrder{Title: "P1 挂夜", Dom: "dom-a"})

	first := time.Now().Add(-time.Hour)
	loaded, err := r.GetOrder(ctx, o.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	loaded.Status = mechops.OrderEscalated
	loaded.SLAEscalatedAt = &first
	if err := r.UpdateOrder(ctx, loaded, &mechops.WorkOrderEvent{
		EventType: mechops.WOEventEscalated, FromStatus: mechops.OrderPending,
		ToStatus: mechops.OrderEscalated, Source: mechops.EventSourceSystem, PayloadJSON: "{}",
	}); err != nil {
		t.Fatalf("first UpdateOrder: %v", err)
	}

	// 第二个写入者（例如一个"升级前读出来的旧快照"）试图再写一次。
	again := *loaded
	second := time.Now()
	again.SLAEscalatedAt = &second
	again.Status = mechops.OrderProcessing
	if err := r.UpdateOrder(ctx, &again, &mechops.WorkOrderEvent{
		EventType: mechops.WOEventAcknowledged, FromStatus: mechops.OrderEscalated,
		ToStatus: mechops.OrderProcessing, Source: mechops.EventSourceAPI, PayloadJSON: "{}",
	}); err != nil {
		t.Fatalf("second UpdateOrder: %v", err)
	}

	got, err := r.GetOrder(ctx, o.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if got.Status != mechops.OrderProcessing {
		t.Fatalf("status = %q, want processing", got.Status)
	}
	if got.SLAEscalatedAt == nil || !got.SLAEscalatedAt.Equal(first) {
		t.Fatalf("sla_escalated_at = %v, want the first stamp %v（write-once）", got.SLAEscalatedAt, first)
	}
}

// ---------------------------------------------------------------------------
// ④ 单均成本的聚合
// ---------------------------------------------------------------------------

func TestCostSummaryAggregatesInSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCostRepo(t)
	closedAt := time.Now().Add(-24 * time.Hour)

	// 两张可算的 closed 单（各 6000 人工 + 分钟数×100），一张待补录，一张取消。
	ins := func(no, level, status string, minutes int, parts *int64, downtime int) {
		o := seedOrder(t, r, &mechops.WorkOrder{OrderNo: no, Title: no, LevelCode: level, Status: status, Dom: "dom-a"})
		closed := closedAt
		if status != mechops.OrderClosed {
			closed = time.Time{}
		}
		if err := r.db.Model(&mechops.WorkOrder{}).Where("id = ?", o.ID).Updates(map[string]any{
			"labor_minutes": minutes, "labor_rate_cent": 6000,
			"parts_cost_cent": parts, "contractor_cost_cent": int64(0),
			"downtime_minutes": downtime, "downtime_loss_rate_cent": 100,
			"closed_at": closed,
		}).Error; err != nil {
			t.Fatalf("seed cost columns: %v", err)
		}
	}
	zero := int64(0)
	ins("MO-1", mechops.LevelP1, mechops.OrderClosed, 60, &zero, 60)  // 6000 + 6000 = 12000
	ins("MO-2", mechops.LevelP1, mechops.OrderClosed, 60, &zero, 120) // 6000 + 12000 = 18000
	ins("MO-3", mechops.LevelP2, mechops.OrderClosed, 60, nil, 60)    // 已知 12000，但不完整
	ins("MO-4", mechops.LevelP3, mechops.OrderCancelled, 60, &zero, 999)

	rows, err := r.CostSummary(ctx, biz.CostSummaryQuery{
		From: closedAt.Add(-time.Hour), To: closedAt.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CostSummary: %v", err)
	}
	var total biz.CostSummaryAggRow
	for _, row := range rows {
		total.OrdersTotal += row.OrdersTotal
		total.OrdersClosed += row.OrdersClosed
		total.OrdersCostComplete += row.OrdersCostComplete
		total.OrdersCostPending += row.OrdersCostPending
		total.SumCompleteCent += row.SumCompleteCent
		total.SumKnownCent += row.SumKnownCent
		total.LaborCent += row.LaborCent
		total.PartsCent += row.PartsCent
		total.ContractorCent += row.ContractorCent
		total.DowntimeCent += row.DowntimeCent
	}

	if total.OrdersTotal != 3 || total.OrdersClosed != 3 {
		t.Fatalf("total/closed = %d/%d, want 3/3（cancelled 不进分母）: %+v", total.OrdersTotal, total.OrdersClosed, rows)
	}
	if total.OrdersCostComplete != 2 || total.OrdersCostPending != 1 {
		t.Fatalf("complete/pending = %d/%d, want 2/1", total.OrdersCostComplete, total.OrdersCostPending)
	}
	// 人工：(60*6000+30)/60 = 6000 每单 → 三单 18000。
	if total.LaborCent != 18000 {
		t.Fatalf("labor_cent = %d, want 18000（整数除法逐单四舍五入）", total.LaborCent)
	}
	// 停机：60+120+60 分钟 × 100 = 24000（取消那单的 999 分钟不算）。
	if total.DowntimeCent != 24000 {
		t.Fatalf("downtime_cent = %d, want 24000", total.DowntimeCent)
	}
	// 分子：只数可算完的两张 12000+18000。
	if total.SumCompleteCent != 30000 {
		t.Fatalf("sum_complete_cent = %d, want 30000", total.SumCompleteCent)
	}
	// 下界分子：三张的已知之和 12000+18000+12000 = 42000。
	if total.SumKnownCent != 42000 {
		t.Fatalf("sum_known_cent = %d, want 42000", total.SumKnownCent)
	}
	// 分组：P1 两单、P2 一单（P3 那单取消了，整组消失）。
	levels := make(map[string]int, len(rows))
	for _, row := range rows {
		levels[row.LevelCode] = row.OrdersTotal
	}
	if levels[mechops.LevelP1] != 2 || levels[mechops.LevelP2] != 1 {
		t.Fatalf("by level = %v, want P1:2 P2:1", levels)
	}
	if _, ok := levels[mechops.LevelP3]; ok {
		t.Fatalf("cancelled-only level must not appear: %v", levels)
	}
}

// TestUpdateOrderDoesNotClobberCost 钉住"成本列不在 UpdateOrder 的 Select 白名单里"。
//
// 这条断言的作用是**给未来的人一个红灯**：把 labor_minutes / parts_cost_cent /
// contractor_cost_cent 里的任何一列加进 UpdateOrder 的白名单，就会在"状态流转"
// 这条路径上用内存里的旧值覆盖刚补录的成本（T-18 §2.3 同一类坑）。
//
// 场景复刻：写入成本之后，用一个"成本列为空"的旧快照走一次 UpdateOrder
// （并发的状态流转就是这样拿到旧值的），成本必须还在。
func TestUpdateOrderDoesNotClobberCost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCostRepo(t)
	o := seedOrder(t, r, &mechops.WorkOrder{Title: "并发流转 vs 成本补录", Dom: "dom-a"})

	// ① 补录成本。
	if err := r.UpdateOrderCost(ctx, biz.OrderCostWrite{
		OrderID:      o.ID,
		LaborMinutes: intPtr(90), LaborRateCent: int64Ptr(12000),
		PartsCostCent: int64Ptr(7000), ContractorCostCent: int64Ptr(0),
	}, nil); err != nil {
		t.Fatalf("UpdateOrderCost: %v", err)
	}

	// ② 一个"成本列全为空"的旧快照（就像在补录之前读出来的那一份）。
	stale, err := r.GetOrder(ctx, o.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	stale.LaborMinutes = nil
	stale.LaborRateCent = nil
	stale.PartsCostCent = nil
	stale.ContractorCostCent = nil
	stale.Status = mechops.OrderProcessing

	// ③ 走状态流转（这是最容易被塞进成本列的路径）。
	if err := r.UpdateOrder(ctx, stale, &mechops.WorkOrderEvent{
		EventType: mechops.WOEventAcknowledged, FromStatus: mechops.OrderPending,
		ToStatus: mechops.OrderProcessing, Source: mechops.EventSourceAPI, PayloadJSON: "{}",
	}); err != nil {
		t.Fatalf("UpdateOrder: %v", err)
	}

	got, err := r.GetOrder(ctx, o.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if got.Status != mechops.OrderProcessing {
		t.Fatalf("status = %q, want processing", got.Status)
	}
	if got.LaborMinutes == nil || *got.LaborMinutes != 90 {
		t.Fatalf("labor_minutes = %v：状态流转把成本覆盖掉了（成本列混进了 UpdateOrder 的 Select）", got.LaborMinutes)
	}
	if got.PartsCostCent == nil || *got.PartsCostCent != 7000 {
		t.Fatalf("parts_cost_cent = %v：状态流转把成本覆盖掉了", got.PartsCostCent)
	}
	if got.LaborRateCent == nil || *got.LaborRateCent != 12000 {
		t.Fatalf("labor_rate_cent = %v：状态流转把费率快照覆盖掉了", got.LaborRateCent)
	}
}
