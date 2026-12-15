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

// ---------------------------------------------------------------------------
// PRD-001 §2.6.1–2.6.2：数据可信度与影响分钟（纯函数表驱动）
//
// 三条口径（唯一公式，前端/报表/导出三处同源）：
//
//	可信度     = (normal+degraded+down) ÷ (normal+degraded+down+unknown) × 100
//	影响分钟   = (应知秒 − 可用秒) ÷ 60
//	maintenance **分子分母都不进**（"检修不背锅"，与 SA 同一条边界）
//
// 这些用例只有一个目的：把公式钉在"能被 Excel 复算"的形态上。所以每个算例都
// 把中间量（known / shouldKnow / avail）写在注释里，断言与手算逐个对。
// ---------------------------------------------------------------------------

func TestComputeDataTrustTable(t *testing.T) {
	h := 3600.0
	cases := []struct {
		name       string
		sec        FAStateSeconds
		wantNil    bool
		wantTrust  float64
		wantKnown  float64
		wantShould float64
	}{
		{
			// 全 normal：已知 = 应知 ⇒ 100%。
			name:       "all_normal_is_100",
			sec:        FAStateSeconds{mechops.FaStateNormal: 10 * h},
			wantTrust:  100,
			wantKnown:  10 * h,
			wantShould: 10 * h,
		},
		{
			// 含 unknown：known=8h、shouldKnow=10h ⇒ 80%。**unknown 只进分母**。
			name:       "unknown_only_enters_denominator",
			sec:        FAStateSeconds{mechops.FaStateNormal: 8 * h, mechops.FaStateUnknown: 2 * h},
			wantTrust:  80,
			wantKnown:  8 * h,
			wantShould: 10 * h,
		},
		{
			// 三态混算：known = 1+2+3 = 6h；shouldKnow = 6h + unknown 4h = 10h ⇒ 60%。
			name: "three_known_states_plus_unknown",
			sec: FAStateSeconds{
				mechops.FaStateNormal: 1 * h, mechops.FaStateDegraded: 2 * h,
				mechops.FaStateDown: 3 * h, mechops.FaStateUnknown: 4 * h,
			},
			wantTrust:  60,
			wantKnown:  6 * h,
			wantShould: 10 * h,
		},
		{
			// 全 maintenance：分子分母都不进 ⇒ **null**（不是 0%）——
			// "没有可算的时间"与"可信度 0%"是两件事。
			name:       "all_maintenance_is_null",
			sec:        FAStateSeconds{mechops.FaStateMaintenance: 24 * h},
			wantNil:    true,
			wantKnown:  0,
			wantShould: 0,
		},
		{
			// maintenance 与 known 混合：maintenance 被整段剔除，不影响比例。
			// known=3h、shouldKnow=3h+1h(unknown)=4h ⇒ 75%（12h 检修不进任何一边）。
			name: "maintenance_is_excluded_from_both_sides",
			sec: FAStateSeconds{
				mechops.FaStateNormal: 3 * h, mechops.FaStateUnknown: 1 * h,
				mechops.FaStateMaintenance: 12 * h,
			},
			wantTrust:  75,
			wantKnown:  3 * h,
			wantShould: 4 * h,
		},
		{
			// 全 unknown：known=0 ⇒ 0%（不是 null —— 分母不为 0）。
			name:       "all_unknown_is_zero_not_null",
			sec:        FAStateSeconds{mechops.FaStateUnknown: 5 * h},
			wantTrust:  0,
			wantKnown:  0,
			wantShould: 5 * h,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			trust, known, should := ComputeDataTrust(c.sec)
			if c.wantNil {
				if trust != nil {
					t.Fatalf("trust = %v, want nil", *trust)
				}
			} else if trust == nil {
				t.Fatalf("trust = nil, want %v", c.wantTrust)
			} else if *trust != c.wantTrust {
				t.Fatalf("trust = %v, want %v", *trust, c.wantTrust)
			}
			if known != c.wantKnown {
				t.Fatalf("known = %v, want %v", known, c.wantKnown)
			}
			if should != c.wantShould {
				t.Fatalf("shouldKnow = %v, want %v", should, c.wantShould)
			}
		})
	}
}

func TestComputeImpactMinutesTable(t *testing.T) {
	// 用"分钟"做单位更直观：以秒给，除以 60 正好是分钟。
	m := 60.0
	cases := []struct {
		name            string
		sec             FAStateSeconds
		wantImpact      float64
		wantDownMin     float64
		wantDegradedMin float64
	}{
		{
			name:        "all_normal_has_no_impact",
			sec:         FAStateSeconds{mechops.FaStateNormal: 600 * m},
			wantImpact:  0,
			wantDownMin: 0,
		},
		{
			// down 60 分钟 ⇒ 影响 60 分钟、down_minutes 60。
			name:        "down_counts_one_for_one",
			sec:         FAStateSeconds{mechops.FaStateNormal: 9 * 60 * m, mechops.FaStateDown: 60 * m},
			wantImpact:  60,
			wantDownMin: 60,
		},
		{
			// degraded 100 分钟 ⇒ 影响 = 100×0.5 = 50 分钟；degraded_minutes 仍是 100（不加权）。
			name:            "degraded_counts_half",
			sec:             FAStateSeconds{mechops.FaStateDegraded: 100 * m},
			wantImpact:      50,
			wantDegradedMin: 100,
		},
		{
			// unknown 100 分钟 ⇒ 影响 = 100 分钟（缺数据按不可用计，FR-105 边界第 1 条）。
			name:       "unknown_counts_as_unavailable",
			sec:        FAStateSeconds{mechops.FaStateUnknown: 100 * m},
			wantImpact: 100,
		},
		{
			// maintenance 不进任何一边：整窗检修 ⇒ 影响 0（不是"全年不可用"）。
			name:       "maintenance_has_no_impact",
			sec:        FAStateSeconds{mechops.FaStateMaintenance: 500 * m},
			wantImpact: 0,
		},
		{
			// 月度算例（与 TestComputeFAAvailability_MonthlyWorkedExample 同一份数据，
			// 720h 里 72h degraded + 6h down）：
			//   影响 = 6h×60 + 72h×30 = 360 + 2160 = 2520 分钟
			//   复算：SA = 1 − 2520/(720×60) = 1 − 0.05833 = 94.1666… → 94.17 ✓
			name: "monthly_worked_example_is_recomputable",
			sec: FAStateSeconds{
				mechops.FaStateNormal: 642 * 60 * m, mechops.FaStateDegraded: 72 * 60 * m,
				mechops.FaStateDown: 6 * 60 * m,
			},
			wantImpact:      2520,
			wantDownMin:     360,
			wantDegradedMin: 4320,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			impact, down, degraded := ComputeImpactMinutes(c.sec)
			if roundSa(impact) != c.wantImpact {
				t.Fatalf("impact = %v, want %v", roundSa(impact), c.wantImpact)
			}
			if roundSa(down) != c.wantDownMin {
				t.Fatalf("down_minutes = %v, want %v", roundSa(down), c.wantDownMin)
			}
			if roundSa(degraded) != c.wantDegradedMin {
				t.Fatalf("degraded_minutes = %v, want %v", roundSa(degraded), c.wantDegradedMin)
			}
		})
	}
}

// TestImpactAndAvailabilityAreMutuallyRecomputable 是 FR-105「月度 SA 手工复算
// 误差 ≤0.1pp」在代码里的形态：由 impact_minutes 反推 SA 必须与
// availability_pct 相等（误差 ≤0.01pp）。
//
// 这条比"两个数各算一遍"强：它把"impact 与 SA 用的是同一张系数表"变成可执行
// 断言。有人给 degraded 换一个系数（比如 0.4）而忘了另一处，这里立刻红。
func TestImpactAndAvailabilityAreMutuallyRecomputable(t *testing.T) {
	history := []*mechops.FaStateHistory{
		row("", mechops.FaStateNormal, atHour(0)),
		row(mechops.FaStateNormal, mechops.FaStateUnknown, atHour(24)),
		row(mechops.FaStateUnknown, mechops.FaStateDegraded, atHour(48)),
		row(mechops.FaStateDegraded, mechops.FaStateDown, atHour(60)),
		row(mechops.FaStateDown, mechops.FaStateNormal, atHour(66)),
	}
	got := ComputeFAAvailability(testFA(), history, atHour(0), atHour(720))
	if got.AvailabilityPct == nil || got.DataTrustPct == nil {
		t.Fatalf("availability/trust 不应为 nil：%+v", got)
	}
	// SA = 1 − impact / (应知分钟)。
	shouldMinutes := got.ShouldKnowSeconds / 60
	if shouldMinutes <= 0 {
		t.Fatalf("should_know_seconds = %v, want > 0", got.ShouldKnowSeconds)
	}
	recomputed := roundSa((1 - got.ImpactMinutes/shouldMinutes) * 100)
	if diff := recomputed - *got.AvailabilityPct; diff > 0.01 || diff < -0.01 {
		t.Fatalf("由 impact_minutes 反推的 SA = %v，与 availability_pct %v 差 %v（必须 ≤0.01）",
			recomputed, *got.AvailabilityPct, diff)
	}
	// 可信度必须是"已知 ÷ 应知"：这个算例里 known = 24+6+642 = 672h、应知 = 720h。
	wantTrust := roundSa((24.0 + 60 - 48 + 6 + (720 - 66)) / 720 * 100)
	if *got.DataTrustPct != wantTrust {
		t.Fatalf("data_trust_pct = %v, want %v（= (24+12+642)/720）", *got.DataTrustPct, wantTrust)
	}
	// 既有字段一个不改：counted = 720h、available = normal 1 + degraded 0.5。
	if got.CountedSec != 720*3600 {
		t.Fatalf("counted_seconds = %v, want %v（未知只进分母，不能把分母改小）", got.CountedSec, 720.0*3600)
	}
	if got.ShouldKnowSeconds != got.CountedSec {
		t.Fatalf("should_know_seconds %v 必须恒等于 counted_seconds %v（同一个分母的两个名字）",
			got.ShouldKnowSeconds, got.CountedSec)
	}
}

// TestAllMaintenanceHasNullTrust：整窗检修 ⇒ 两个百分数都是 nil，而
// impact/down/degraded 全 0（不是"检修算不可用"）。
func TestAllMaintenanceHasNullTrust(t *testing.T) {
	got := ComputeFAAvailability(testFA(), []*mechops.FaStateHistory{
		row("", mechops.FaStateMaintenance, atHour(0)),
	}, atHour(0), atHour(24))
	if got.AvailabilityPct != nil || got.DataTrustPct != nil {
		t.Fatalf("整窗检修应为 nil/nil：availability=%v trust=%v",
			got.AvailabilityPct, got.DataTrustPct)
	}
	if got.ImpactMinutes != 0 || got.DownMinutes != 0 || got.DegradedMinutes != 0 {
		t.Fatalf("检修不该产生影响分钟：%+v", got)
	}
	if got.ShouldKnowSeconds != 0 {
		t.Fatalf("should_know_seconds = %v, want 0", got.ShouldKnowSeconds)
	}
}
