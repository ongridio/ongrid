package mechops

// ---------------------------------------------------------------------------
// T-30 端到端验收（FR-406）
//
// 三个断言组，对应验收原文的三句话：
//
//	① 「单均成本可复算」→ 把 settings 端口换成**永远返回 error** 的实现，
//	   GET 详情的派生金额一个分都不变，且 settings 的调用计数是 0。
//	② 「费率变更不追溯」→ 改费率之后老单的成本不变、新单按新费率。
//	③ 「SLA 由级别派生」→ 四条建单路径的表驱动：告警单与症状单拿到时限快照，
//	   现场报修与台账整改单如实留 NULL（来源不可考）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// brokenSettings 是"settings 彻底拿不到"的端口：既查不了也不能伪装成未配置。
type brokenSettings struct{ calls int }

func (b *brokenSettings) Get(_ context.Context, _, _ string) (string, bool, error) {
	b.calls++
	return "", false, errors.New("settings store unavailable")
}

// TestCostRecomputableWithoutSettings 是"可复算"的可执行证明。
//
// 定义写死在这里：**复算 = 只读工单行上的列（含两列费率快照），用
// `(minutes×rate+30)/60` 与 `minutes×rate` 重算，逐分相同；过程中不读
// system_settings、不读任何其他表。**
func TestCostRecomputableWithoutSettings(t *testing.T) {
	orders := newFakeOrderRepo()
	broken := &brokenSettings{}
	svc := New(Options{Orders: orders, Settings: broken})

	start := time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)
	resolved := start.Add(2 * time.Hour)
	o := alertOrder(1, mechops.LevelP1)
	o.Status = mechops.OrderResolved
	o.FaultStartedAt = &start
	o.ResolvedAt = &resolved
	o.LaborMinutes = i32(90)
	o.LaborRateCent = i64(12000)
	o.PartsCostCent = i64(5000)
	o.ContractorCostCent = i64(0)
	o.DowntimeMinutes = i32(120)
	o.DowntimeLossRateCent = i64(500)
	orders.orders[o.ID] = o

	detail, err := svc.GetOrder(context.Background(), superScope(), o.ID)
	if err != nil {
		t.Fatalf("GetOrder with a broken settings port: %v", err)
	}
	if broken.calls != 0 {
		t.Fatalf("settings was read %d times; 可复算 = 一次都不读", broken.calls)
	}

	// 手算（与 §3.2 的公式逐字相同，不用任何库函数）。
	wantLabor := (90*12000 + 30) / 60 // 18000
	wantDowntime := 120 * 500         // 60000
	wantKnown := int64(wantLabor + 5000 + 0 + wantDowntime)

	c := detail.Cost
	if c == nil {
		t.Fatal("detail.Cost is nil")
	}
	if c.LaborCostCent == nil || *c.LaborCostCent != int64(wantLabor) {
		t.Fatalf("labor = %v, want %d", c.LaborCostCent, wantLabor)
	}
	if c.DowntimeLossCent == nil || *c.DowntimeLossCent != int64(wantDowntime) {
		t.Fatalf("downtime = %v, want %d", c.DowntimeLossCent, wantDowntime)
	}
	if c.CostKnownCent != wantKnown {
		t.Fatalf("known = %d, want %d", c.CostKnownCent, wantKnown)
	}
	if !c.CostComplete || c.CostTotalCent == nil || *c.CostTotalCent != wantKnown {
		t.Fatalf("total = %v (complete %v), want %d", c.CostTotalCent, c.CostComplete, wantKnown)
	}
	// 两列费率快照原样带出：读者能自己复核，而不必相信后端。
	if c.LaborRateCent == nil || *c.LaborRateCent != 12000 {
		t.Fatalf("labor_rate_cent = %v, want 12000", c.LaborRateCent)
	}
	if c.DowntimeLossRateCent == nil || *c.DowntimeLossRateCent != 500 {
		t.Fatalf("downtime_loss_rate_cent = %v, want 500", c.DowntimeLossRateCent)
	}
}

// TestCostFrozenAfterRateChange 是 ① 的另一半：改费率**只影响新单**。
func TestCostFrozenAfterRateChange(t *testing.T) {
	svc, orders, settings, _ := newCostService(t)
	settings.setCostRates(12000, 500)

	first := alertOrder(1, mechops.LevelP1)
	first.DowntimeMinutes = i32(60)
	// 备件/外委显式 0：**"确实没花这个钱"**，所以这张单是可算完的
	// （四列全已知）。留 NULL 会让 cost_total_cent 为 null —— 那是正确的行为，
	// 但这条用例要断言的是"总成本冻结"，需要它是可算的。
	first.PartsCostCent = i64(0)
	first.ContractorCostCent = i64(0)
	orders.orders[first.ID] = first
	if _, err := svc.UpdateOrderCost(context.Background(), superScope(), first.ID,
		CostPatch{LaborMinutes: i32(60)}); err != nil {
		t.Fatalf("patch first: %v", err)
	}
	before, err := svc.GetOrder(context.Background(), superScope(), first.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	frozen := *before.Cost.CostTotalCent

	// 运维把人工费率从 120 元/时 改到 200 元/时。
	settings.setCostRates(20000, 500)

	after, err := svc.GetOrder(context.Background(), superScope(), first.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if after.Cost.CostTotalCent == nil || *after.Cost.CostTotalCent != frozen {
		t.Fatalf("老单成本从 %d 变成了 %v：快照没生效", frozen, after.Cost.CostTotalCent)
	}
	if after.Cost.LaborRateCent == nil || *after.Cost.LaborRateCent != 12000 {
		t.Fatalf("老单的 labor_rate_cent = %v，应当是冻结的 12000", after.Cost.LaborRateCent)
	}

	// 新单按新费率。
	second := alertOrder(2, mechops.LevelP1)
	second.DowntimeMinutes = i32(60)
	second.PartsCostCent = i64(0)
	second.ContractorCostCent = i64(0)
	orders.orders[second.ID] = second
	if _, err := svc.UpdateOrderCost(context.Background(), superScope(), second.ID,
		CostPatch{LaborMinutes: i32(60)}); err != nil {
		t.Fatalf("patch second: %v", err)
	}
	fresh, err := svc.GetOrder(context.Background(), superScope(), second.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if fresh.Cost.LaborRateCent == nil || *fresh.Cost.LaborRateCent != 20000 {
		t.Fatalf("新单的 labor_rate_cent = %v，应当是 20000", fresh.Cost.LaborRateCent)
	}
	if *fresh.Cost.LaborCostCent != 20000 {
		t.Fatalf("新单人工成本 = %d，应当是 20000（60 分钟 × 200 元/时）", *fresh.Cost.LaborCostCent)
	}
}

// TestSLADerivationAcrossCreatePaths 是"四条建单路径同一个函数"的表驱动验证。
//
// 四条路径都调 `stampSLAOnCreate`，但两条有来源键（告警 / 症状）于是拿到快照，
// 两条没有（现场报修 / 台账整改）于是如实留 NULL。**四条都要被断言**：只测
// 有快照的两条，就无法证明"没有快照的那两条不是因为代码漏了调用"。
func TestSLADerivationAcrossCreatePaths(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)

	t.Run("alert", func(t *testing.T) {
		h := newDedupeHarness(t)
		h.svc.dep.Types = &fakeTypeRepo{levels: slaTestLevels()}
		inc := h.incident(9101, 12, "unreachable", "dom-a")
		inc.FirstFiredAt = start
		o, err := h.svc.CreateOrder(ctx, superScope(), &mechops.WorkOrder{
			IncidentID: &inc.ID, Title: "K12 照明失联", LevelCode: mechops.LevelP2,
		}, DedupeBypass{})
		if err != nil {
			t.Fatalf("CreateOrder: %v", err)
		}
		assertSLAStamped(t, o, start, 30)
	})

	t.Run("symptom", func(t *testing.T) {
		src := sampleSymptom(0)
		src.LevelCode = mechops.LevelP2
		h := newSymptomHarness(t, src)
		h.svc.dep.Types = &fakeTypeRepo{levels: slaTestLevels()}
		o, err := h.svc.CreateOrderFromSymptom(ctx, superScope(), src.ID, SymptomOrderInput{})
		if err != nil {
			t.Fatalf("CreateOrderFromSymptom: %v", err)
		}
		assertSLAStamped(t, o, src.FirstFiredAt, 30)
	})

	t.Run("field_report", func(t *testing.T) {
		svc, _, _, cam := fieldReportFixture(t)
		svc.dep.Types = &fakeTypeRepo{levels: slaTestLevels()}
		out, err := svc.ReportFaultFromField(ctx, fieldScope(fieldUserID), FieldReportInput{
			ResourceCode: cam.ResourceCode,
			FaultType:    "camera",
			Description:  "画面全黑",
		})
		if err != nil {
			t.Fatalf("ReportFaultFromField: %v", err)
		}
		assertSLAUnknown(t, out.Order, SLAUnknownSourceMissing)
	})

	t.Run("ledger_check", func(t *testing.T) {
		orders := newFakeOrderRepo()
		resources := newFakeResourceRepo()
		svc := New(Options{Orders: orders, Resources: resources})
		svc.dep.Types = &fakeTypeRepo{levels: slaTestLevels()}
		res := resources.add(&mechops.Resource{
			ResourceCode: "CAM-K13", Name: "K13 摄像机", ResourceType: "camera",
			SectionCode: "SEC-1", SiteCode: "SITE-1", Dom: "dom-a",
		}, "")
		o, err := svc.createRemediationOrder(ctx, superScope(),
			&mechops.LedgerCheck{ID: 1, CheckCode: "LC-2026-12"},
			&mechops.LedgerCheckItem{ID: 2, ErrorType: "position"}, res, "")
		if err != nil {
			t.Fatalf("createRemediationOrder: %v", err)
		}
		assertSLAUnknown(t, o, SLAUnknownSourceMissing)
	})
}

// assertSLAStamped 断言"时限与到期时刻都冻结了，且起点可就地反推"。
func assertSLAStamped(t *testing.T, o *mechops.WorkOrder, start time.Time, wantMinutes int) {
	t.Helper()
	if o.SLAMinutes == nil || *o.SLAMinutes != wantMinutes {
		t.Fatalf("sla_minutes = %v, want %d", o.SLAMinutes, wantMinutes)
	}
	if o.SLADueAt == nil {
		t.Fatal("sla_due_at is nil")
	}
	back := o.SLADueAt.Add(-time.Duration(*o.SLAMinutes) * time.Minute)
	if !back.Equal(start) {
		t.Fatalf("sla_due_at - sla_minutes = %v, want the fault start %v", back, start)
	}
}

// assertSLAUnknown 断言"没有可靠起点 → 不留快照 → 读侧如实报 unknown"。
func assertSLAUnknown(t *testing.T, o *mechops.WorkOrder, wantReason string) {
	t.Helper()
	if o == nil {
		t.Fatal("order is nil")
	}
	if o.SLAMinutes != nil || o.SLADueAt != nil {
		t.Fatalf("sla snapshots = %v / %v, want both nil", o.SLAMinutes, o.SLADueAt)
	}
	if v := DeriveOrderSLA(o, time.Now()); v.State != SLAStateUnknown || v.UnknownReason != wantReason {
		t.Fatalf("sla = %+v, want unknown/%s", v, wantReason)
	}
}
