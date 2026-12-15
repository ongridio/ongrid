package mechops

// ---------------------------------------------------------------------------
// QA（严过关）独立复核：FR-105 / FR-703 的数据可信度与影响分钟
//
// 全部是**手算算例**：期望值写在注释里（不是从实现里读回来的），断言只比较
// "手算结果 vs 被测函数"。这样"实现改了公式"与"期望值抄了实现"不会同时发生。
//
// 手算依据（设计 §2.6.1）：
//
//	系数：normal 1.0 / degraded 0.5 / down 0 / unknown 0（计入分母）
//	      maintenance 分子分母都不进
//	SA        = Σ(时长×系数) / Σ(计入分母的时长)
//	可信度    = known / (known + unknown)，known = normal + degraded + down
//	影响分钟  = (应知秒 − 可用秒) / 60   ←→  down×1.0 + degraded×0.5 + unknown×1.0
//	可复算性  = SA == 1 − 影响分钟/(应知秒/60)
// ---------------------------------------------------------------------------

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func qaApprox(t *testing.T, got, want float64, tol float64, what string) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %.4f，want %.4f（容差 %.4f）", what, got, want, tol)
	}
}

// TestQAPRD001DataTrustHandComputed 是三个手算算例。
func TestQAPRD001DataTrustHandComputed(t *testing.T) {
	t.Run("normal3600+unknown900", func(t *testing.T) {
		// 应知 4500，已知 3600 → 可信度 80.00；可用 3600/4500 → SA 80.00；
		// 影响 = (4500-3600)/60 = 15.0 分钟；SA 复算 = 1 - 15/75 = 0.80。
		st := FAStateSeconds{"normal": 3600, "unknown": 900}
		trust, known, should := ComputeDataTrust(st)
		if trust == nil {
			t.Fatal("trust 为 nil，want 80.00")
		}
		qaApprox(t, *trust, 80.0, 1e-9, "trust")
		qaApprox(t, known, 3600, 1e-9, "known")
		qaApprox(t, should, 4500, 1e-9, "shouldKnow")

		impact, downMin, degMin := ComputeImpactMinutes(st)
		qaApprox(t, impact, 15.0, 1e-9, "impact")
		qaApprox(t, downMin, 0, 1e-9, "downMin")
		qaApprox(t, degMin, 0, 1e-9, "degMin")
		// 复算：SA == 1 − impact/(应知分钟)
		sa := 1 - impact/(should/60)
		qaApprox(t, sa, 0.80, 1e-9, "复算 SA")
	})

	t.Run("mixed", func(t *testing.T) {
		// normal 3600 + degraded 1200 + down 600 + unknown 600（另加 maintenance 7200）
		// 应知 = 6000；known = 5400 → 可信度 90.00
		// 可用 = 3600*1 + 1200*0.5 + 600*0 + 600*0 = 4200 → SA 70.00
		// 影响 = (6000-4200)/60 = 30.0 分钟 = down 10 + degraded 0.5*20 + unknown 10 ✓
		st := FAStateSeconds{
			"normal": 3600, "degraded": 1200, "down": 600, "unknown": 600,
			"maintenance": 7200,
		}
		trust, _, should := ComputeDataTrust(st)
		if trust == nil {
			t.Fatal("trust 为 nil")
		}
		qaApprox(t, *trust, 90.0, 1e-9, "trust")
		qaApprox(t, should, 6000, 1e-9, "shouldKnow（maintenance 必须不进）")

		impact, downMin, degMin := ComputeImpactMinutes(st)
		qaApprox(t, impact, 30.0, 1e-9, "impact")
		qaApprox(t, downMin, 10.0, 1e-9, "downMin")
		qaApprox(t, degMin, 20.0, 1e-9, "degMin")
		// 与 SA 的一致性（FR-105 的"手工复算误差 ≤0.1pp"）
		saPct := (3600*1 + 1200*0.5) / should * 100
		recomputed := (1 - impact/(should/60)) * 100
		qaApprox(t, recomputed, saPct, 0.01, "复算 SA 与 SA 的差")
	})

	t.Run("all-maintenance", func(t *testing.T) {
		// 整窗检修：应知 0 → 可信度必须是 **null**（不是 0），影响分钟 0。
		st := FAStateSeconds{"maintenance": 86400}
		trust, _, should := ComputeDataTrust(st)
		if trust != nil {
			t.Fatalf("整数检修窗口的 trust = %v，want nil（\"没有可算的时间\"不等于\"可信度 0%%\"）", *trust)
		}
		if should != 0 {
			t.Fatalf("shouldKnow = %v，want 0", should)
		}
		impact, _, _ := ComputeImpactMinutes(st)
		qaApprox(t, impact, 0, 1e-9, "impact")
	})

	t.Run("unknown-only", func(t *testing.T) {
		// 全是 unknown：可信度 0（有分母、分子为 0），影响分钟 = 应知全部。
		st := FAStateSeconds{"unknown": 600}
		trust, known, should := ComputeDataTrust(st)
		if trust == nil {
			t.Fatal("trust = nil，want 0.00（有分母时必须是数，不是 null）")
		}
		qaApprox(t, *trust, 0, 1e-9, "trust")
		qaApprox(t, known, 0, 1e-9, "known")
		qaApprox(t, should, 600, 1e-9, "shouldKnow")
		impact, _, _ := ComputeImpactMinutes(st)
		qaApprox(t, impact, 10.0, 1e-9, "impact（600s / 60）")
	})
}

// TestQAPRD001AvailabilityPctFormulaUnchanged：`availability_pct` 的口径**没有**
// 被可信度的引入改掉 —— 它仍然把 unknown 计进分母、把 maintenance 剔除。
//
// 手算：normal 1800 + unknown 1800 → 1800/3600 = 50.00%（若把 unknown 踢出
// 分母会变成 100.00%，那是"缺数据当正常"，正是 FR-105 禁止的）。
func TestQAPRD001AvailabilityPctFormulaUnchanged(t *testing.T) {
	fa := &mechops.FunctionalAsset{ID: 1, FaCode: "QA-FA", FaType: "tunnel", State: "normal"}
	to := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	from := to.Add(-time.Hour)
	hist := []*mechops.FaStateHistory{
		{FunctionalAssetID: 1, FromState: "", ToState: "normal", OccurredAt: from},
		{FunctionalAssetID: 1, FromState: "normal", ToState: "unknown", OccurredAt: from.Add(30 * time.Minute)},
	}
	out := ComputeFAAvailability(fa, hist, from, to)
	if out.AvailabilityPct == nil {
		t.Fatal("availability_pct 为 nil")
	}
	qaApprox(t, *out.AvailabilityPct, 50.0, 0.01, "availability_pct")
	if out.DataTrustPct == nil {
		t.Fatal("data_trust_pct 为 nil")
	}
	// known = normal 1800，应知 = 3600 → 50.00（与 SA 同值但含义不同）
	qaApprox(t, *out.DataTrustPct, 50.0, 0.01, "data_trust_pct")
	// 两个新字段都是"只加不改"：CountedSec / AvailSec 仍是旧口径。
	qaApprox(t, out.CountedSec, 3600, 0.01, "counted_seconds")
	qaApprox(t, out.AvailSec, 1800, 0.01, "available_seconds")
	// 新增字段：影响分钟 = (3600-1800)/60 = 30
	qaApprox(t, out.ImpactMinutes, 30.0, 0.01, "impact_minutes")
	qaApprox(t, out.ShouldKnowSeconds, 3600, 0.01, "should_know_seconds")
	qaApprox(t, out.DownMinutes, 0, 0.01, "down_minutes")
	qaApprox(t, out.DegradedMinutes, 0, 0.01, "degraded_minutes")
}

// qaSummaryRepo 只实现 Overview 需要的两个方法。
type qaSummaryRepo struct {
	StatusRepo
	rows []*mechops.StatusSummary
}

func (f *qaSummaryRepo) ListSummary(context.Context, []string, string) ([]*mechops.StatusSummary, error) {
	return f.rows, nil
}

func (f *qaSummaryRepo) SummaryComputedAt(context.Context) (time.Time, error) {
	return time.Now().UTC(), nil
}

// TestQAPRD001OverviewKPIHasUnknownAndTrust：/views/screen 与 /status/overview 的
// KPI 新增 `unknown` 与 `data_trust_pct`，且 availability_pct 的口径不变。
//
// 手算：online 6 / degraded 2 / offline 1 / unknown 1（共 10 台）
//
//	availability_pct = (6 + 2) / (6+2+1) = 8/9 = 88.89%（unknown 不进这个分母 —— 旧口径）
//	data_trust_pct   = 9 / 10 = 90.00%
//	unknown          = 1
func TestQAPRD001OverviewKPIHasUnknownAndTrust(t *testing.T) {
	repo := &qaSummaryRepo{rows: []*mechops.StatusSummary{
		{ResourceType: "camera", Status: mechops.StatusOnline, ResourceCount: 6},
		{ResourceType: "camera", Status: mechops.StatusDegraded, ResourceCount: 2},
		{ResourceType: "camera", Status: mechops.StatusOffline, ResourceCount: 1},
		{ResourceType: "camera", Status: mechops.StatusUnknown, ResourceCount: 1},
	}}
	s := newService(Options{Status: repo})
	out, err := s.Overview(context.Background(), Scope{Role: RoleAdmin, Domains: []string{"dom:1"}}, "")
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	// 既有键一个都不能少（"未改名未删"）
	for _, k := range []string{"total", "online", "degraded", "offline", "availability_pct"} {
		if _, ok := out.KPI[k]; !ok {
			t.Errorf("KPI 丢了既有键 %q", k)
		}
	}
	if out.KPI["total"] != 10 {
		t.Errorf("total = %v，want 10", out.KPI["total"])
	}
	if out.KPI["unknown"] != 1 {
		t.Errorf("unknown = %v，want 1（新键）", out.KPI["unknown"])
	}
	qaApprox(t, out.KPI["availability_pct"], 88.89, 0.01, "availability_pct（旧口径：unknown 不进分母）")
	qaApprox(t, out.KPI["data_trust_pct"], 90.0, 0.01, "data_trust_pct（新键：unknown 进分母）")
}

// TestQAPRD001FAAvailabilityReportAggregatesByTime：汇总字段按时长加权，
// 且整窗检修的 FA 分子分母都不进。
//
// 三台 FA（窗口 3600s）：
//
//	A: normal 3600s                 → known 3600 / should 3600 → 100.00
//	B: maintenance 3600s            → should 0（整窗检修，trust 为 nil）
//	C: normal 1800s + unknown 1800s → known 1800 / should 3600 →  50.00
//
// 手算：加权 = (3600+1800)/(3600+0+3600) = 5400/7200 = 75.00%
//       （若写成"各 item 的 pct 算术平均"会得到 (100+0+50)/3 = 50.00% —— 两者不同，
//         所以这条用例能分辨"加权"与"平均"两种写法）
//       影响分钟 = 0 + 0 + 1800/60 = 30.0
func TestQAPRD001FAAvailabilityReportAggregatesByTime(t *testing.T) {
	to := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	from := to.Add(-time.Hour)

	repo := &qaFAHistRepo{byFA: map[uint64][]*mechops.FaStateHistory{
		1: {{FunctionalAssetID: 1, ToState: "normal", OccurredAt: from}},
		2: {{FunctionalAssetID: 2, ToState: "maintenance", OccurredAt: from}},
		3: {
			{FunctionalAssetID: 3, ToState: "normal", OccurredAt: from},
			{FunctionalAssetID: 3, FromState: "normal", ToState: "unknown", OccurredAt: from.Add(30 * time.Minute)},
		},
	}}
	s := newService(Options{FAStateHistory: repo, FA: &qaFARepo{rows: []*mechops.FunctionalAsset{
		{ID: 1, FaCode: "QA-FA-1", FaType: "tunnel", Dom: "dom:1", State: "normal"},
		{ID: 2, FaCode: "QA-FA-2", FaType: "tunnel", Dom: "dom:1", State: "maintenance"},
		{ID: 3, FaCode: "QA-FA-3", FaType: "tunnel", Dom: "dom:1", State: "normal"},
	}}})
	rep, err := s.FAAvailability(context.Background(),
		Scope{Role: RoleAdmin, Domains: []string{"dom:1"}},
		FaSaQuery{From: from, To: to, Limit: 10})
	if err != nil {
		t.Fatalf("FAAvailability: %v", err)
	}
	if rep.Total != 3 {
		t.Fatalf("Total = %d，want 3", rep.Total)
	}
	// 逐条先自证 fixture 与手算一致（否则汇总的断言不知道该怪谁）。
	byID := map[uint64]*FAAvailability{}
	for i := range rep.Items {
		byID[rep.Items[i].FAID] = &rep.Items[i]
	}
	if byID[1].DataTrustPct == nil || byID[3].DataTrustPct == nil {
		t.Fatal("单条 data_trust_pct 为 nil")
	}
	qaApprox(t, *byID[1].DataTrustPct, 100.0, 0.01, "FA-1 trust")
	qaApprox(t, *byID[3].DataTrustPct, 50.0, 0.01, "FA-3 trust")
	if byID[2].DataTrustPct != nil {
		t.Fatalf("整窗检修的 FA-2 trust = %v，want nil", *byID[2].DataTrustPct)
	}

	if rep.DataTrustPct == nil {
		t.Fatal("汇总 data_trust_pct 为 nil")
	}
	qaApprox(t, *rep.DataTrustPct, 75.0, 0.01, "汇总 data_trust_pct（按时长加权，不是 pct 平均）")
	qaApprox(t, rep.ShouldKnowSeconds, 7200, 0.01, "汇总 should_know_seconds（检修的 3600 不进）")
	qaApprox(t, rep.ImpactMinutes, 30.0, 0.05, "汇总 impact_minutes")
}

// qaFARepo 只实现 ListFAs（汇总模式取功能体列表）。
type qaFARepo struct {
	FaRepo
	rows []*mechops.FunctionalAsset
}

func (f *qaFARepo) ListFAs(context.Context, FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	return f.rows, int64(len(f.rows)), nil
}

// qaFAHistRepo 只实现 FAStateHistory 的窗口查询。
type qaFAHistRepo struct {
	FAStateHistoryRepo
	byFA map[uint64][]*mechops.FaStateHistory
}

func (f *qaFAHistRepo) ListFAStateHistoryWindow(_ context.Context, faID uint64, from, to time.Time) ([]*mechops.FaStateHistory, error) {
	out := make([]*mechops.FaStateHistory, 0)
	for _, h := range f.byFA[faID] {
		if h.OccurredAt.Before(from) || h.OccurredAt.After(to) {
			continue
		}
		out = append(out, h)
	}
	return out, nil
}

// TestQAPRD001ServiceFallbackThresholds：biz 层的兜底默认值也是 120/1。
//
// Options.Config 全零（老调用方 / 单测）时 newService 必须落到与 config.go 一致
// 的三个数 —— 两处不一致的后果是"进程里两套阈值"，而状态机的判据只读 biz 这一份。
func TestQAPRD001ServiceFallbackThresholds(t *testing.T) {
	s := newService(Options{})
	cfg := s.Config()
	if cfg.OfflineTimeoutSeconds != 120 {
		t.Errorf("兜底 OfflineTimeoutSeconds = %d，want 120", cfg.OfflineTimeoutSeconds)
	}
	if cfg.DegradedFailures != 1 {
		t.Errorf("兜底 DegradedFailures = %d，want 1", cfg.DegradedFailures)
	}
	// 显式给值时必须被尊重（兜底只填空，不覆盖）。
	s2 := newService(Options{Config: Config{OfflineTimeoutSeconds: 300, DegradedFailures: 5, RuleEvalSeconds: 20}})
	if got := s2.Config().OfflineTimeoutSeconds; got != 300 {
		t.Errorf("显式 OfflineTimeoutSeconds 被改写为 %d，want 300", got)
	}
	if got := s2.Config().DegradedFailures; got != 5 {
		t.Errorf("显式 DegradedFailures 被改写为 %d，want 5", got)
	}
}
