package mechops

import (
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// T-14 / FR-105 —— 加权可用率的口径测试
//
// 这些用例只钉 ComputeFAAvailability（纯函数）与系数表。它们要能在"没有库、
// 没有时钟"的情况下回答一个问题：给定一条状态时间轴，SA 是多少。
// 数据库重放（ListFAStateHistoryWindow 的"带窗口前一条"）在 store 包的
// 集成用例里覆盖，两边合起来才等于"报表上的那个数"。
// ---------------------------------------------------------------------------

var saBase = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func atHour(n float64) time.Time {
	return saBase.Add(time.Duration(n * float64(time.Hour)))
}

// row builds one state transition (from→to at t).
func row(from, to string, t time.Time) *mechops.FaStateHistory {
	return &mechops.FaStateHistory{FromState: from, ToState: to, OccurredAt: t}
}

func testFA() *mechops.FunctionalAsset {
	return &mechops.FunctionalAsset{ID: 7, FaCode: "FA-TUNNEL-01", FaType: "tunnel", SiteCode: "HF-K12", SectionCode: "G3"}
}

func TestFaStateAvailabilityFactor(t *testing.T) {
	cases := []struct {
		state   string
		factor  float64
		counted bool
	}{
		{mechops.FaStateNormal, 1, true},
		{mechops.FaStateDegraded, 0.5, true},
		{mechops.FaStateDown, 0, true},
		// unknown 计 0 但**进分母** —— 缺数据不是没坏。
		{mechops.FaStateUnknown, 0, true},
		{mechops.FaStateMaintenance, 0, false},
		{"", 0, true},
		// 拼错的状态不许变成"正常"。
		{"nomral", 0, true},
	}
	for _, c := range cases {
		factor, counted := FaStateAvailabilityFactor(c.state)
		if factor != c.factor || counted != c.counted {
			t.Fatalf("FaStateAvailabilityFactor(%q) = (%v,%v), want (%v,%v)", c.state, factor, counted, c.factor, c.counted)
		}
	}
}

func TestComputeFAAvailability_AllNormal(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
	}, atHour(0), atHour(24))

	if got.AvailabilityPct == nil || *got.AvailabilityPct != 100 {
		t.Fatalf("availability = %v, want 100", got.AvailabilityPct)
	}
	if got.CountedSec != 24*3600 {
		t.Fatalf("counted seconds = %v, want 86400", got.CountedSec)
	}
	if got.FaCode != "FA-TUNNEL-01" {
		t.Fatalf("fa_code = %q", got.FaCode)
	}
}

func TestComputeFAAvailability_HalfDown(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
		row(mechops.FaStateNormal, mechops.FaStateDown, atHour(12)),
	}, atHour(0), atHour(24))

	if got.AvailabilityPct == nil || *got.AvailabilityPct != 50 {
		t.Fatalf("availability = %v, want 50", got.AvailabilityPct)
	}
}

// degraded 算"可用但受损"：12h 正常 + 12h 降级 = (12 + 6)/24 = 75%。
func TestComputeFAAvailability_DegradedCountsHalf(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
		row(mechops.FaStateNormal, mechops.FaStateDegraded, atHour(12)),
	}, atHour(0), atHour(24))

	if got.AvailabilityPct == nil || *got.AvailabilityPct != 75 {
		t.Fatalf("availability = %v, want 75", got.AvailabilityPct)
	}
}

// unknown 进分母：12h 正常 + 12h 未知 = 50%。若把 unknown 剔出分母会得到 100%，
// 那正是 ISSUE-04 修掉的那个错。
func TestComputeFAAvailability_UnknownEntersDenominator(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
		row(mechops.FaStateNormal, mechops.FaStateUnknown, atHour(12)),
	}, atHour(0), atHour(24))

	if got.CountedSec != 24*3600 {
		t.Fatalf("counted seconds = %v, want 86400 (unknown must stay in the denominator)", got.CountedSec)
	}
	if got.AvailabilityPct == nil || *got.AvailabilityPct != 50 {
		t.Fatalf("availability = %v, want 50", got.AvailabilityPct)
	}
}

// maintenance 整体剔出分母：12h 正常 + 12h 检修 = 100%（不是 50%）。
func TestComputeFAAvailability_MaintenanceLeavesDenominator(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
		row(mechops.FaStateNormal, mechops.FaStateMaintenance, atHour(12)),
	}, atHour(0), atHour(24))

	if got.CountedSec != 12*3600 {
		t.Fatalf("counted seconds = %v, want 43200 (maintenance must leave the denominator)", got.CountedSec)
	}
	if got.AvailabilityPct == nil || *got.AvailabilityPct != 100 {
		t.Fatalf("availability = %v, want 100", got.AvailabilityPct)
	}
}

// 整窗检修：没有可算的时间。返回 nil 而不是 0 —— "没有可算的时间"和"可用率 0"
// 是两件事，页面要能分别显示。
func TestComputeFAAvailability_AllMaintenanceHasNoPercentage(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateMaintenance, atHour(0)),
	}, atHour(0), atHour(24))

	if got.CountedSec != 0 {
		t.Fatalf("counted seconds = %v, want 0", got.CountedSec)
	}
	if got.AvailabilityPct != nil {
		t.Fatalf("availability = %v, want nil", *got.AvailabilityPct)
	}
}

// 窗口起点之前的那条迁移必须参与：否则窗口开头会被当成 unknown，SA 偏低。
func TestComputeFAAvailability_UsesTransitionBeforeWindow(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateDown, atHour(0)), // 窗口之前
		row(mechops.FaStateDown, mechops.FaStateNormal, atHour(15)),
	}, atHour(10), atHour(20))

	// [10,15) down 5h + [15,20) normal 5h = 50%
	if got.AvailabilityPct == nil || *got.AvailabilityPct != 50 {
		t.Fatalf("availability = %v, want 50", got.AvailabilityPct)
	}
	if got.StateSeconds[mechops.FaStateUnknown] != 0 {
		t.Fatalf("unknown seconds = %v, want 0", got.StateSeconds[mechops.FaStateUnknown])
	}
}

// 没有任何流水（刚建的功能体）：整窗按 unknown 算，得 0%，并且**分母不空**。
func TestComputeFAAvailability_NoHistoryIsZeroNotNil(t *testing.T) {
	got := ComputeFAAvailability(testFA(), nil, atHour(0), atHour(24))

	if got.CountedSec != 24*3600 {
		t.Fatalf("counted seconds = %v, want 86400", got.CountedSec)
	}
	if got.AvailabilityPct == nil || *got.AvailabilityPct != 0 {
		t.Fatalf("availability = %v, want 0", got.AvailabilityPct)
	}
}

// 乱序输入与正序输入必须得到同一个数（store 的两次查询拼起来不保证顺序）。
func TestComputeFAAvailability_OrderInsensitive(t *testing.T) {
	forward := []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
		row(mechops.FaStateNormal, mechops.FaStateDegraded, atHour(6)),
		row(mechops.FaStateDegraded, mechops.FaStateDown, atHour(18)),
	}
	backward := []*mechops.FaStateHistory{forward[2], forward[0], forward[1]}

	a := ComputeFAAvailability(testFA(), forward, atHour(0), atHour(24))
	b := ComputeFAAvailability(testFA(), backward, atHour(0), atHour(24))

	if a.AvailabilityPct == nil || b.AvailabilityPct == nil || *a.AvailabilityPct != *b.AvailabilityPct {
		t.Fatalf("forward = %v, backward = %v, want equal", a.AvailabilityPct, b.AvailabilityPct)
	}
	// (6*1 + 12*0.5 + 6*0)/24 = 50%
	if *a.AvailabilityPct != 50 {
		t.Fatalf("availability = %v, want 50", *a.AvailabilityPct)
	}
}

// 窗口为空或反向：不算，且不 panic。
func TestComputeFAAvailability_EmptyWindow(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
	}, atHour(10), atHour(10))
	if got.AvailabilityPct != nil {
		t.Fatalf("availability = %v, want nil for an empty window", *got.AvailabilityPct)
	}
}

// 一个可复算的"月度 SA"算例：30 天（720h），其中 3 天 degraded、6 小时 down，其余正常。
//
//	normal     = 720 - 72 - 6 = 642h
//	degraded   = 72h
//	down       = 6h
//	SA = (642*1 + 72*0.5 + 6*0) / 720 = 678/720 = 94.1666… → 94.17
//
// 这个数要对得上 Excel 手工复算（验收要求差 ≤0.1pp）。
func TestComputeFAAvailability_MonthlyWorkedExample(t *testing.T) {
	const day = 24.0
	history := []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
		row(mechops.FaStateNormal, mechops.FaStateDegraded, atHour(100)),  // 第 4 天 4:00
		row(mechops.FaStateDegraded, mechops.FaStateDown, atHour(100+72)), // 3 天降级后
		row(mechops.FaStateDown, mechops.FaStateNormal, atHour(100+72+6)), // 6 小时故障后恢复
	}
	got := ComputeFAAvailability(testFA(), history, atHour(0), atHour(30*day))

	if got.AvailabilityPct == nil {
		t.Fatalf("availability = nil, want 94.17")
	}
	if *got.AvailabilityPct != 94.17 {
		t.Fatalf("availability = %v, want 94.17", *got.AvailabilityPct)
	}
	wantCounted := 30 * day * 3600
	if got.CountedSec != wantCounted {
		t.Fatalf("counted seconds = %v, want %v", got.CountedSec, wantCounted)
	}
}
