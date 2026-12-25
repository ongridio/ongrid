package store

// ---------------------------------------------------------------------------
// T-30 独立验证（QA）：四列成本与 SLA 派生的**存储层**可证伪断言
//
// 与工程师的 order_cost_test.go 分工不同：那边用包内共享库（testDB），本文件
// **每个用例一个隔离库**（newIsolatedDB），因此可以放心用 `-count=5` 压，也
// 不会与其他用例互相污染。
//
// 本文件只钉"必须由真 SQL 才能证明"的四件事：
//
//	① 分母：NULL 与 0 在 SUM/COUNT 里真的可区分；cancelled 永不进分母
//	② 状态流转**不得**覆盖成本列（raw SQL 逐列比对，绕开任何结构体投影）
//	③ 超时扫描的三道闸（含"已升级过"与"已取消"）
//	④ 费率快照 write-once（COALESCE 只在 NULL 时落库）
//
// ② 是变异敏感点：把 4 个成本列塞进 UpdateOrder 的 Select 白名单，本文件的
// TestVerifyUpdateOrderDoesNotClobberCost 必须变红。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// vfyPtr 是取值指针的通用辅助（本文件用泛型，避免与包内既有的 intPtr /
// int64Ptr 撞名）。
func vfyPtr[T any](v T) *T { return &v }

// vfyRepo 给一个用例一个**私有**库 + 真实 Repo。
func vfyRepo(t *testing.T) (*Repo, *gorm.DB) {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return New(db), db
}

// vfyNewOrder 造一张"列全非空"的工单，避免 not-null 列在 SQLite 严格模式下
// 变成隐式默认值干扰断言。
func vfyNewOrder(no string) *mechops.WorkOrder {
	return &mechops.WorkOrder{
		OrderNo:           no,
		Title:             no,
		LevelCode:         mechops.LevelP3,
		Status:            mechops.OrderPending,
		Dom:               "dom-a",
		SectionCode:       "SEC-1",
		ResourceIDsJSON:   "[]",
		ImpactScopeJSON:   "{}",
		AttachmentsJSON:   "{}",
		PropsJSON:         "{}",
		ReviewJSON:        "{}",
		PrimaryResourceID: 1,
	}
}

// vfyCreate 走真实 CreateOrder 落库（连同 created 事件）。
func vfyCreate(t *testing.T, r *Repo, o *mechops.WorkOrder) *mechops.WorkOrder {
	t.Helper()
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventCreated, ToStatus: o.Status,
		Source: mechops.EventSourceAPI, PayloadJSON: "{}",
	}
	if err := r.CreateOrder(context.Background(), o, ev); err != nil {
		t.Fatalf("CreateOrder %s: %v", o.OrderNo, err)
	}
	return o
}

// vfyRawCost 直接读列，绕开 GORM 的结构体映射（断言的必须是库里的字节）。
type vfyRawCost struct {
	LaborMinutes         *int   `gorm:"column:labor_minutes"`
	LaborRateCent        *int64 `gorm:"column:labor_rate_cent"`
	PartsCostCent        *int64 `gorm:"column:parts_cost_cent"`
	ContractorCostCent   *int64 `gorm:"column:contractor_cost_cent"`
	DowntimeMinutes      *int   `gorm:"column:downtime_minutes"`
	DowntimeLossRateCent *int64 `gorm:"column:downtime_loss_rate_cent"`
	Status               string `gorm:"column:status"`
}

func vfyReadCost(t *testing.T, db *gorm.DB, id uint64) vfyRawCost {
	t.Helper()
	var row vfyRawCost
	if err := db.Raw(`SELECT labor_minutes, labor_rate_cent, parts_cost_cent,
		contractor_cost_cent, downtime_minutes, downtime_loss_rate_cent, status
		FROM mechops_work_orders WHERE id = ?`, id).Scan(&row).Error; err != nil {
		t.Fatalf("raw select cost of order %d: %v", id, err)
	}
	return row
}

// ---------------------------------------------------------------------------
// ① 分母：NULL 与 0 可区分，cancelled 永不进分母
// ---------------------------------------------------------------------------

// TestVerifyCostSummaryNullVsZeroDenominators 是"未填成本不进主口径分母"的
// 金额级证明。三张 closed 单 + 一张 cancelled 单，数字刻意选成能把两种实现
// 区分开：
//
//	A 四列全填      → total 96000（可算完）
//	B labor_minutes=0（确实没花人工）→ total 0（可算完）
//	C 成本列全 NULL → 不可算完（待补录）
//	D cancelled，四列全填 total 500000 → 永不进任何分母
//
//	正确实现：avg = 96000/2 = 48000，lower = 96000/3 = 32000
//	把 C 当 0 计入主口径 → avg = 96000/3 = 32000（与下界重合，信息全丢）
//	把 D 计入下界分母 → lower = 96000/4 = 24000
//
// 三组数字互不相同，所以任何一个实现偏差都会红。
func TestVerifyCostSummaryNullVsZeroDenominators(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, _ := vfyRepo(t)
	closedAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)

	full := func(o *mechops.WorkOrder) *mechops.WorkOrder {
		o.Status = mechops.OrderClosed
		o.ClosedAt = &closedAt
		o.LaborMinutes = vfyPtr(90)
		o.LaborRateCent = vfyPtr(int64(12000)) // (90*12000+30)/60 = 18000
		o.PartsCostCent = vfyPtr(int64(15000))
		o.ContractorCostCent = vfyPtr(int64(3000))
		o.DowntimeMinutes = vfyPtr(120)
		o.DowntimeLossRateCent = vfyPtr(int64(500)) // 120*500 = 60000
		return o
	}

	// A：四列全填 → 18000 + 15000 + 3000 + 60000 = 96000
	vfyCreate(t, r, full(vfyNewOrder("MO-VFY-A")))

	// B：确实为零（0 是合法值，参与平均时贡献 0 是**正确**的）
	b := vfyNewOrder("MO-VFY-B")
	b.Status = mechops.OrderClosed
	b.ClosedAt = &closedAt
	b.LaborMinutes = vfyPtr(0)
	b.LaborRateCent = vfyPtr(int64(12000))
	b.PartsCostCent = vfyPtr(int64(0))
	b.ContractorCostCent = vfyPtr(int64(0))
	b.DowntimeMinutes = vfyPtr(0)
	b.DowntimeLossRateCent = vfyPtr(int64(500))
	vfyCreate(t, r, b)

	// C：全 NULL（待补录）—— 不进主口径分母
	c := vfyNewOrder("MO-VFY-C")
	c.Status = mechops.OrderClosed
	c.ClosedAt = &closedAt
	vfyCreate(t, r, c)

	// D：cancelled 且成本填满、金额极大 —— 一旦进分母就会把数拉歪
	d := full(vfyNewOrder("MO-VFY-D"))
	d.Status = mechops.OrderCancelled
	d.LaborMinutes = vfyPtr(3000)
	d.DowntimeMinutes = vfyPtr(3000)
	d.PartsCostCent = vfyPtr(int64(400000))
	vfyCreate(t, r, d)

	// --- 存储层聚合原料 ---
	aggs, err := r.CostSummary(ctx, biz.CostSummaryQuery{
		From: closedAt.AddDate(0, 0, -1), To: closedAt.AddDate(0, 0, 1),
	})
	if err != nil {
		t.Fatalf("CostSummary: %v", err)
	}
	if len(aggs) != 1 {
		t.Fatalf("agg rows = %d, want 1（三张 P3 closed 单分组为一行）", len(aggs))
	}
	got := aggs[0]
	if got.OrdersTotal != 3 {
		t.Fatalf("orders_total = %d, want 3（cancelled 不算总数）", got.OrdersTotal)
	}
	if got.OrdersClosed != 3 {
		t.Fatalf("orders_closed = %d, want 3", got.OrdersClosed)
	}
	if got.OrdersCostComplete != 2 {
		t.Fatalf("orders_cost_complete = %d, want 2（C 不能算可算完）", got.OrdersCostComplete)
	}
	if got.OrdersCostPending != 1 {
		t.Fatalf("orders_cost_pending = %d, want 1", got.OrdersCostPending)
	}
	if got.SumCompleteCent != 96000 {
		t.Fatalf("sum_complete_cent = %d, want 96000", got.SumCompleteCent)
	}
	if got.SumKnownCent != 96000 {
		t.Fatalf("sum_known_cent = %d, want 96000（未知按 0，但只影响下界分子）", got.SumKnownCent)
	}
	if got.LaborCent != 18000 || got.PartsCent != 15000 ||
		got.ContractorCent != 3000 || got.DowntimeCent != 60000 {
		t.Fatalf("分项之和 = %d/%d/%d/%d, want 18000/15000/3000/60000",
			got.LaborCent, got.PartsCent, got.ContractorCent, got.DowntimeCent)
	}

	// --- biz 层两个平均值 ---
	svc := biz.New(biz.Options{Orders: r})
	sum, err := svc.CostSummary(ctx, biz.Scope{IsSuperuser: true}, biz.CostSummaryInput{
		From: vfyPtr(closedAt.AddDate(0, 0, -1)), To: vfyPtr(closedAt.AddDate(0, 0, 1)),
	})
	if err != nil {
		t.Fatalf("biz CostSummary: %v", err)
	}
	if sum.Overall.AvgCostCent == nil || *sum.Overall.AvgCostCent != 48000 {
		t.Fatalf("avg_cost_cent = %v, want 48000（96000/2；若把 C 当 0 计入会得到 32000）",
			sum.Overall.AvgCostCent)
	}
	if sum.Overall.AvgCostLowerBoundCent == nil || *sum.Overall.AvgCostLowerBoundCent != 32000 {
		t.Fatalf("avg_cost_lower_bound_cent = %v, want 32000（96000/3；若 cancelled 进分母会得到 24000）",
			sum.Overall.AvgCostLowerBoundCent)
	}
	if sum.Overall.OrdersCostPending != 1 {
		t.Fatalf("overall orders_cost_pending = %d, want 1", sum.Overall.OrdersCostPending)
	}
}

// ---------------------------------------------------------------------------
// ② 状态流转不得覆盖成本列（变形 (a) 的判据）
// ---------------------------------------------------------------------------

// TestVerifyUpdateOrderDoesNotClobberCost 走的是"并发写入被内存旧值覆盖"那条
// 经典路径：先读一个 status=pending 的快照（此时成本列还是 NULL），再通过
// UpdateOrderCost 写入成本，最后用**那份旧快照**走一次状态流转。
//
// 如果成本列进了 UpdateOrder 的 Select 白名单，`Updates(o)` 会把内存里的 nil
// 写回库里 → 成本被静默抹掉，且没有任何报错。
func TestVerifyUpdateOrderDoesNotClobberCost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, db := vfyRepo(t)

	o := vfyCreate(t, r, vfyNewOrder("MO-VFY-CLOBBER"))

	// ① 先把"没有成本"的整行读进内存（这就是会被并发覆盖的旧值）
	stale, err := r.GetOrder(ctx, o.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if stale.LaborMinutes != nil || stale.PartsCostCent != nil {
		t.Fatal("前置条件不成立：新单的成本列应当全为 NULL")
	}

	// ② 真实 store 写入四列成本 + 两列快照
	w := biz.OrderCostWrite{
		OrderID:              o.ID,
		LaborMinutes:         vfyPtr(45),
		PartsCostCent:        vfyPtr(int64(7777)),
		ContractorCostCent:   vfyPtr(int64(8888)),
		LaborRateCent:        vfyPtr(int64(12000)),
		DowntimeLossRateCent: vfyPtr(int64(321)),
	}
	if err := r.UpdateOrderCost(ctx, w, &mechops.WorkOrderEvent{
		EventType: mechops.WOEventNote, Source: mechops.EventSourceAPI, PayloadJSON: "{}",
	}); err != nil {
		t.Fatalf("UpdateOrderCost: %v", err)
	}
	before := vfyReadCost(t, db, o.ID)
	if before.LaborMinutes == nil || *before.LaborMinutes != 45 ||
		before.PartsCostCent == nil || *before.PartsCostCent != 7777 ||
		before.ContractorCostCent == nil || *before.ContractorCostCent != 8888 ||
		before.LaborRateCent == nil || *before.LaborRateCent != 12000 ||
		before.DowntimeLossRateCent == nil || *before.DowntimeLossRateCent != 321 {
		t.Fatalf("写入后的成本列不对：%+v", before)
	}

	// ③ 用旧快照走一次状态流转（pending → processing）
	stale.Status = mechops.OrderProcessing
	stale.DowntimeMinutes = vfyPtr(30) // 流转确实会写这列，用来证明 UpdateOrder 生效了
	if err := r.UpdateOrder(ctx, stale, &mechops.WorkOrderEvent{
		EventType: mechops.WOEventAcknowledged, FromStatus: mechops.OrderPending,
		ToStatus: mechops.OrderProcessing, Source: mechops.EventSourceAPI, PayloadJSON: "{}",
	}); err != nil {
		t.Fatalf("UpdateOrder: %v", err)
	}

	after := vfyReadCost(t, db, o.ID)
	if after.Status != mechops.OrderProcessing {
		t.Fatalf("status = %q, want processing（流转没生效，用例前提不成立）", after.Status)
	}
	if after.DowntimeMinutes == nil || *after.DowntimeMinutes != 30 {
		t.Fatalf("downtime_minutes = %v, want 30（流转该写的列没写）", after.DowntimeMinutes)
	}
	// 逐列比对：这里每一行都是"被内存旧值抹掉"的独立报警
	if after.LaborMinutes == nil || *after.LaborMinutes != 45 {
		t.Fatalf("状态流转抹掉了 labor_minutes（%v）：成本列不该在 UpdateOrder 的 Select 里",
			after.LaborMinutes)
	}
	if after.LaborRateCent == nil || *after.LaborRateCent != 12000 {
		t.Fatalf("状态流转抹掉了 labor_rate_cent（%v）", after.LaborRateCent)
	}
	if after.PartsCostCent == nil || *after.PartsCostCent != 7777 {
		t.Fatalf("状态流转抹掉了 parts_cost_cent（%v）", after.PartsCostCent)
	}
	if after.ContractorCostCent == nil || *after.ContractorCostCent != 8888 {
		t.Fatalf("状态流转抹掉了 contractor_cost_cent（%v）", after.ContractorCostCent)
	}
	if after.DowntimeLossRateCent == nil || *after.DowntimeLossRateCent != 321 {
		t.Fatalf("状态流转抹掉了 downtime_loss_rate_cent（%v）", after.DowntimeLossRateCent)
	}
}

// ---------------------------------------------------------------------------
// ③ 超时扫描的三道闸
// ---------------------------------------------------------------------------

// TestVerifySLAScanThreeGates 用真 SQL 逐闸验证：
//
//	① sla_escalated_at IS NULL  → 已升级过的单不再被扫出（"推回 processing 后
//	   仍超时"的二次升级只能靠这一条挡住）
//	② status IN (pending, assigned, processing) → resolved / closed / cancelled 不扫
//	③ sla_due_at IS NOT NULL AND < now → 未超时、无 SLA 的单不扫
func TestVerifySLAScanThreeGates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, _ := vfyRepo(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local)
	overdue := now.Add(-2 * time.Hour)
	future := now.Add(2 * time.Hour)
	escalatedAt := now.Add(-time.Hour)

	mk := func(no, status string, due *time.Time, esc *time.Time) *mechops.WorkOrder {
		o := vfyNewOrder(no)
		o.Status = status
		o.SLAMinutes = vfyPtr(30)
		o.SLADueAt = due
		o.SLAEscalatedAt = esc
		return vfyCreate(t, r, o)
	}

	want := map[uint64]bool{}
	want[mk("MO-VFY-S1", mechops.OrderPending, &overdue, nil).ID] = true
	want[mk("MO-VFY-S2", mechops.OrderProcessing, &overdue, nil).ID] = true

	// 闸①：已升级过 —— 即使仍在途、仍超时，也不得再被扫出
	mk("MO-VFY-S3", mechops.OrderProcessing, &overdue, &escalatedAt)
	// 闸②：终态/已处置完
	mk("MO-VFY-S4", mechops.OrderResolved, &overdue, nil)
	mk("MO-VFY-S5", mechops.OrderClosed, &overdue, nil)
	mk("MO-VFY-S6", mechops.OrderCancelled, &overdue, nil)
	// 闸③：未超时 / 无 SLA
	mk("MO-VFY-S7", mechops.OrderPending, &future, nil)
	mk("MO-VFY-S8", mechops.OrderPending, nil, nil)

	rows, err := r.ListOrdersForSLAScan(ctx, now, 200)
	if err != nil {
		t.Fatalf("ListOrdersForSLAScan: %v", err)
	}
	if len(rows) != len(want) {
		t.Fatalf("扫出 %d 张，want %d：%v", len(rows), len(want), rows)
	}
	for _, row := range rows {
		if !want[row.ID] {
			t.Fatalf("扫出了不该升级的单 id=%d status=%s due=%v escalated=%v",
				row.ID, row.Status, row.SLADueAt, row.Status)
		}
	}
}

// ---------------------------------------------------------------------------
// ④ 费率快照 write-once
// ---------------------------------------------------------------------------

// TestVerifyRateSnapshotWriteOnce 验证 COALESCE 落库：第二次补录带一个**不同**
// 的费率，行上的快照一个字节都不能变；同时成本输入本身仍然可改（否则"补录"
// 这件事就不成立了）。
func TestVerifyRateSnapshotWriteOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, db := vfyRepo(t)
	o := vfyCreate(t, r, vfyNewOrder("MO-VFY-FREEZE"))

	write := func(labor *int, rate int64, downtimeRate int64) {
		t.Helper()
		w := biz.OrderCostWrite{
			OrderID:              o.ID,
			LaborMinutes:         labor,
			LaborRateCent:        vfyPtr(rate),
			DowntimeLossRateCent: vfyPtr(downtimeRate),
		}
		if err := r.UpdateOrderCost(ctx, w, &mechops.WorkOrderEvent{
			EventType: mechops.WOEventNote, Source: mechops.EventSourceAPI, PayloadJSON: "{}",
		}); err != nil {
			t.Fatalf("UpdateOrderCost: %v", err)
		}
	}

	write(vfyPtr(60), 12000, 500)
	first := vfyReadCost(t, db, o.ID)

	// 运维把费率从 120 元/时 改成 200 元/时，然后再补录一次工时
	write(vfyPtr(90), 20000, 900)
	second := vfyReadCost(t, db, o.ID)

	if second.LaborRateCent == nil || *second.LaborRateCent != *first.LaborRateCent {
		t.Fatalf("labor_rate_cent 被第二次写入改成了 %v（首次 %v）：快照必须 write-once",
			second.LaborRateCent, first.LaborRateCent)
	}
	if second.DowntimeLossRateCent == nil || *second.DowntimeLossRateCent != *first.DowntimeLossRateCent {
		t.Fatalf("downtime_loss_rate_cent 被改成了 %v（首次 %v）",
			second.DowntimeLossRateCent, first.DowntimeLossRateCent)
	}
	// 输入列必须变了：否则这条用例在证明"什么都没写"，而不是"只冻结了快照"
	if second.LaborMinutes == nil || *second.LaborMinutes != 90 {
		t.Fatalf("labor_minutes = %v, want 90（成本输入应当可改）", second.LaborMinutes)
	}
}
