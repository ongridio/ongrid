package mechops

// ---------------------------------------------------------------------------
// PRD-001 §2.6.3：`/views/screen`（与 `/status/overview` 同一个 Overview 聚合）
// 的两个新 KPI 键：`unknown` 与 `data_trust_pct`。
//
// 为什么这两个键要单独钉：
//
//  1. 大屏的四个 KPI 里"数据可信度"是 §3.10 P1 的一条，而 KPI 是
//     `map[string]float64` —— 键名写错（`trust_pct` vs `data_trust_pct`）在 Go
//     侧完全不报错，前端只是**永远读到一个 undefined**；
//  2. `availability_pct` 的口径**本轮明确不改**（§2.6.4 的裁决：它不含 unknown）。
//     要锁住"改了 data_trust_pct 就把 availability_pct 一起改"这个错误方向，
//     必须把两个值放在同一条断言里；
//  3. `data_trust_pct` 与设备层的 AvailabilityPoint.DataTrustPct 必须是**同一个
//     公式**（known/(known+unknown)），否则大屏 KPI 与 /availability 曲线会给出
//     两个可信度 —— 这正是 dataTrustKPI 的注释里写的那条纪律。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// statusSummaryFake 只实现 Overview 用到的两个读法（聚合与计算时刻）。
type statusSummaryFake struct {
	StatusRepo
	rows []*mechops.StatusSummary
}

func (f *statusSummaryFake) ListSummary(_ context.Context, _ []string, _ string) ([]*mechops.StatusSummary, error) {
	return f.rows, nil
}

func (f *statusSummaryFake) SummaryComputedAt(_ context.Context) (time.Time, error) {
	return time.Time{}, nil
}

func summaryRow(resourceType, status string, n int) *mechops.StatusSummary {
	return &mechops.StatusSummary{ResourceType: resourceType, Status: status, ResourceCount: n}
}

// TestScreenKPICarriesDataTrustAndUnknown：同一份聚合里加两个键，既有键一个不改。
func TestScreenKPICarriesDataTrustAndUnknown(t *testing.T) {
	// 10 台：6 online / 2 degraded / 1 offline / 1 unknown。
	//
	//	available（旧口径，AvailabilityRate：unknown **不进**分母）
	//	    = (6 + 2*? ) ...
	//	按 AvailabilityRate 的定义（state.go:177）它不是加权平均，这里只要求
	//	"改动前后一致" —— 所以下面用**同一实现**算期望值，而不是手抄一个数字。
	svc := New(Options{Status: &statusSummaryFake{rows: []*mechops.StatusSummary{
		summaryRow("rsu", mechops.StatusOnline, 6),
		summaryRow("rsu", mechops.StatusDegraded, 2),
		summaryRow("rsu", mechops.StatusOffline, 1),
		summaryRow("rsu", mechops.StatusUnknown, 1),
	}}})
	out, err := svc.Overview(context.Background(), Scope{IsSuperuser: true}, "")
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	// 既有键全部仍在（只加不改）。
	for _, key := range []string{"total", "online", "degraded", "offline", "availability_pct"} {
		if _, ok := out.KPI[key]; !ok {
			t.Fatalf("既有 KPI 键 %q 丢了（本轮只加不改）", key)
		}
	}
	if out.KPI["unknown"] != 1 {
		t.Fatalf("kpi.unknown = %v, want 1", out.KPI["unknown"])
	}
	// known = 6+2+1 = 9，denom = 10 ⇒ 90%。
	if got := out.KPI["data_trust_pct"]; got != 90 {
		t.Fatalf("kpi.data_trust_pct = %v, want 90", got)
	}
	// **availability_pct 的口径不变**（§2.6.4 的裁决）：它仍由 AvailabilityRate
	// 算，unknown 不进分母 —— 所以它与 data_trust_pct 不相等是**预期**的。
	if got, want := out.KPI["availability_pct"], AvailabilityRate(6, 2, 1); got != want {
		t.Fatalf("kpi.availability_pct = %v, want %v（既有口径不变）", got, want)
	}
	if out.KPI["availability_pct"] == out.KPI["data_trust_pct"] {
		t.Fatal("两个 KPI 相等：unknown 没进 data_trust_pct 的分母（或 availability_pct 被改了）")
	}
}

// TestDataTrustKPIMatchesDeviceLayerFormula：大屏 KPI 与设备层
// AvailabilityPoint.DataTrustPct 必须逐字同源 —— 否则同一屏上两个"数据可信度"
// 会给出不同的数。
//
// 设备层的算法在 data/mechops/store/status.go（up+down)/(up+down+unknown)，
// 这里的表驱动直接把同一组计数喂给 dataTrustKPI 并对上那个式子。
func TestDataTrustKPIMatchesDeviceLayerFormula(t *testing.T) {
	cases := []struct {
		name                               string
		online, degraded, offline, unknown int
		want                               float64
	}{
		{"无 unknown ⇒ 100", 8, 1, 1, 0, 100},
		{"无 unknown 时的可用率也一致", 3, 0, 1, 0, 100},
		{"含 1 台 unknown", 6, 2, 1, 1, 90},
		{"一半 unknown", 2, 1, 1, 4, 50},
		{"全 unknown ⇒ 0", 0, 0, 0, 5, 0},
		{"没有设备 ⇒ 0（与 availability_pct 同约定）", 0, 0, 0, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := dataTrustKPI(c.online, c.degraded, c.offline, c.unknown)
			if got != c.want {
				t.Fatalf("dataTrustKPI = %v, want %v", got, c.want)
			}
			// 与设备层同一个式子：known/(known+unknown)，known = online+degraded+offline。
			known := c.online + c.degraded + c.offline
			denom := known + c.unknown
			want := 0.0
			if denom > 0 {
				want = roundSa(float64(known) / float64(denom) * 100)
			}
			if got != want {
				t.Fatalf("dataTrustKPI = %v，与设备层公式 %v 不一致", got, want)
			}
		})
	}
}
