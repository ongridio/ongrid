package mechops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// T-19 的七条验收：纯状态机 + 用例层（fake 仓储与 fake 端口）
// ---------------------------------------------------------------------------

// fakeStageRepo 是 RuleStageRepo 的内存实现。
//
// ⚠️ **这只是测试替身**：mechops_rule_templates 没有 stage 列，annotations_json
// 又会被规则编辑覆盖，所以 T-19 只做到"纯状态机 + 端口"，落库需要两列（见交付
// 说明）。用 fake 是为了让判定逻辑现在就能被钉死。
type fakeStageRepo struct {
	states map[string]*RuleStageState
	writes int
}

func newFakeStageRepo() *fakeStageRepo {
	return &fakeStageRepo{states: map[string]*RuleStageState{}}
}

func (f *fakeStageRepo) GetRuleStage(_ context.Context, ruleKey string) (*RuleStageState, error) {
	if st, ok := f.states[ruleKey]; ok {
		cp := *st
		return &cp, nil
	}
	return &RuleStageState{RuleKey: ruleKey, Stage: StageCandidate}, nil
}

func (f *fakeStageRepo) SetRuleStage(_ context.Context, st *RuleStageState) error {
	f.writes++
	cp := *st
	f.states[st.RuleKey] = &cp
	return nil
}

type fakeFPPort struct {
	rate    float64
	hasData bool
	err     error
}

func (f *fakeFPPort) FalsePositiveRate(context.Context, string) (float64, bool, error) {
	return f.rate, f.hasData, f.err
}

type fakeBudgetPort struct{ days int }

func (f *fakeBudgetPort) BudgetExceededDays(context.Context, string) (int, error) {
	return f.days, nil
}

func stageAt(stage string, enteredAt time.Time) RuleStageState {
	return RuleStageState{RuleKey: "R-1", Stage: stage, EnteredAt: enteredAt}
}

var stageNow = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// 验收 1：shadow 满 14 天 → 可进 canary（误报率过关时）。
func TestNextStageShadowToCanaryAfterTwoWeeks(t *testing.T) {
	stats := StageStats{FalsePositiveRate: 0.10, FalsePositiveHasData: true, CanarySites: CanaryMinSites}

	early := NextStage(stageAt(StageShadow, stageNow.Add(-13*24*time.Hour)), stageNow, stats)
	if early.Next != "" || early.Reason != StageReasonWaitShadow {
		t.Fatalf("13 天 = next %q reason %q, want 留在 shadow", early.Next, early.Reason)
	}

	ready := NextStage(stageAt(StageShadow, stageNow.Add(-14*24*time.Hour)), stageNow, stats)
	if ready.Next != StageCanary || ready.Reason != StageReasonShadowComplete {
		t.Fatalf("满 14 天 = next %q reason %q, want canary/%s", ready.Next, ready.Reason, StageReasonShadowComplete)
	}
}

// 验收 2：误报率 21% → 拒绝进 canary，文案说明原因。
func TestNextStageBlocksCanaryOnHighFalsePositive(t *testing.T) {
	v := NextStage(stageAt(StageShadow, stageNow.Add(-20*24*time.Hour)), stageNow,
		StageStats{FalsePositiveRate: 0.21, FalsePositiveHasData: true, CanarySites: CanaryMinSites})
	if v.Next != "" || v.Reason != StageReasonTooManyFalse {
		t.Fatalf("21%% = next %q reason %q, want 拒绝（%s）", v.Next, v.Reason, StageReasonTooManyFalse)
	}
	if !strings.Contains(v.Detail, "20%") || !strings.Contains(v.Detail, "21.0%") {
		t.Fatalf("detail = %q, want 同时说清门槛与实测值", v.Detail)
	}
	// 边界：正好 20% 可以进（"> 20%" 才是超标）。
	edge := NextStage(stageAt(StageShadow, stageNow.Add(-20*24*time.Hour)), stageNow,
		StageStats{FalsePositiveRate: 0.20, FalsePositiveHasData: true, CanarySites: CanaryMinSites})
	if edge.Next != StageCanary {
		t.Fatalf("20%% = next %q, want canary（门槛是 >20%%）", edge.Next)
	}
}

// 验收 3：没有标注数据 → 也拒绝，文案说明"尚无标注数据"。
func TestNextStageBlocksCanaryWithoutAnnotationData(t *testing.T) {
	v := NextStage(stageAt(StageShadow, stageNow.Add(-30*24*time.Hour)), stageNow,
		StageStats{FalsePositiveRate: 0, FalsePositiveHasData: false, CanarySites: CanaryMinSites})
	if v.Next != "" || v.Reason != StageReasonNoFalsePositive {
		t.Fatalf("无数据 = next %q reason %q, want 拒绝（%s）", v.Next, v.Reason, StageReasonNoFalsePositive)
	}
	if !strings.Contains(v.Detail, "no annotation data") {
		t.Fatalf("detail = %q, want 明说没有标注数据", v.Detail)
	}
}

// 验收 1b：进 canary 前要求 ≥2 个中心覆盖（PRD §5.2「canary 在 2 个中心启用」）。
//
// 正反例都钉住：1 个中心 → 拦住并给出 needs_two_centers；2 个中心 → 放行。
func TestNextStageBlocksCanaryWithoutTwoCentres(t *testing.T) {
	entered := stageAt(StageShadow, stageNow.Add(-20*24*time.Hour))
	clean := StageStats{FalsePositiveRate: 0.05, FalsePositiveHasData: true}

	one := NextStage(entered, stageNow, StageStats{
		FalsePositiveRate: clean.FalsePositiveRate, FalsePositiveHasData: true, CanarySites: 1})
	if one.Next != "" || one.Reason != StageReasonNeedsTwoCentres {
		t.Fatalf("只有 1 个中心覆盖 = next %q reason %q, want 拦住（%s）",
			one.Next, one.Reason, StageReasonNeedsTwoCentres)
	}
	if !strings.Contains(one.Detail, "2") {
		t.Fatalf("detail = %q, want 说清门槛是 2 个中心", one.Detail)
	}
	// 一个中心都没有（比如站点台账里只有一个中心）同样拦住。
	zero := NextStage(entered, stageNow, StageStats{
		FalsePositiveRate: clean.FalsePositiveRate, FalsePositiveHasData: true})
	if zero.Next != "" || zero.Reason != StageReasonNeedsTwoCentres {
		t.Fatalf("0 个中心覆盖 = next %q reason %q, want 拦住（%s）",
			zero.Next, zero.Reason, StageReasonNeedsTwoCentres)
	}
	// 正中门槛：2 个中心 → 放行。
	two := NextStage(entered, stageNow, StageStats{
		FalsePositiveRate: clean.FalsePositiveRate, FalsePositiveHasData: true, CanarySites: CanaryMinSites})
	if two.Next != StageCanary || two.Reason != StageReasonShadowComplete {
		t.Fatalf("2 个中心覆盖 = next %q reason %q, want canary/%s",
			two.Next, two.Reason, StageReasonShadowComplete)
	}
}

// 中心门槛排在误报率之前：两个条件都不满足时，先回答"能不能在 2 个中心跑"
// 这个结构性问题（否则值班会去标注，标完还是被拦）。
func TestTwoCentresGateRunsBeforeFalsePositiveGate(t *testing.T) {
	v := NextStage(stageAt(StageShadow, stageNow.Add(-20*24*time.Hour)), stageNow,
		StageStats{FalsePositiveRate: 0.9, FalsePositiveHasData: false, CanarySites: 1})
	if v.Reason != StageReasonNeedsTwoCentres {
		t.Fatalf("reason = %q, want %q（中心门槛先于误报率/标注数据）", v.Reason, StageReasonNeedsTwoCentres)
	}
}

// canary 满 4 周 → active。
func TestNextStageCanaryToActiveAfterFourWeeks(t *testing.T) {
	stats := StageStats{FalsePositiveRate: 0.05, FalsePositiveHasData: true}
	early := NextStage(stageAt(StageCanary, stageNow.Add(-27*24*time.Hour)), stageNow, stats)
	if early.Next != "" || early.Reason != StageReasonWaitCanary {
		t.Fatalf("27 天 = next %q reason %q, want 留在 canary", early.Next, early.Reason)
	}
	ready := NextStage(stageAt(StageCanary, stageNow.Add(-28*24*time.Hour)), stageNow, stats)
	if ready.Next != StageActive || ready.Reason != StageReasonCanaryComplete {
		t.Fatalf("满 28 天 = next %q reason %q, want active", ready.Next, ready.Reason)
	}
}

// canary 期间误报超标 → 退回 shadow（允许的回退之一）。
func TestNextStageCanaryDemotesOnFalsePositive(t *testing.T) {
	v := NextStage(stageAt(StageCanary, stageNow.Add(-10*24*time.Hour)), stageNow,
		StageStats{FalsePositiveRate: 0.25, FalsePositiveHasData: true})
	if v.Next != StageShadow || v.Reason != StageReasonFalseWhileCanary {
		t.Fatalf("canary 误报 25%% = next %q reason %q, want shadow/%s", v.Next, v.Reason, StageReasonFalseWhileCanary)
	}
}

// active 连续 7 天超预算 → 退回 shadow。
func TestNextStageActiveDemotesOnNoiseBudget(t *testing.T) {
	six := NextStage(stageAt(StageActive, stageNow.Add(-100*24*time.Hour)), stageNow,
		StageStats{BudgetExceededDays: 6})
	if six.Next != "" {
		t.Fatalf("6 天超预算 = next %q, want 不动", six.Next)
	}
	seven := NextStage(stageAt(StageActive, stageNow.Add(-100*24*time.Hour)), stageNow,
		StageStats{BudgetExceededDays: 7})
	if seven.Next != StageShadow || seven.Reason != StageReasonNoiseBudget {
		t.Fatalf("7 天超预算 = next %q reason %q, want shadow/%s", seven.Next, seven.Reason, StageReasonNoiseBudget)
	}
}

// retired 是终态：任何统计量都挪不动它。
func TestNextStageRetiredIsTerminal(t *testing.T) {
	v := NextStage(stageAt(StageRetired, stageNow.Add(-999*24*time.Hour)), stageNow,
		StageStats{FalsePositiveRate: 0.9, FalsePositiveHasData: true, BudgetExceededDays: 99})
	if v.Next != "" || v.Reason != StageReasonTerminal {
		t.Fatalf("retired = next %q reason %q, want 永不动（%s）", v.Next, v.Reason, StageReasonTerminal)
	}
}

// candidate 不会因为时间自己前进（要人工确认）。
func TestNextStageCandidateWaitsForManualConfirmation(t *testing.T) {
	v := NextStage(stageAt(StageCandidate, stageNow.Add(-999*24*time.Hour)), stageNow,
		StageStats{FalsePositiveRate: 0, FalsePositiveHasData: true})
	if v.Next != "" || v.Reason != StageReasonManualPromotion {
		t.Fatalf("candidate = next %q reason %q, want 等人工（%s）", v.Next, v.Reason, StageReasonManualPromotion)
	}
}

// ---------------------------------------------------------------------------
// 用例层：跳级、终态、降级、落库
// ---------------------------------------------------------------------------

func newGovernanceService(repo *fakeStageRepo) *Service {
	return New(Options{
		RuleStages:    repo,
		FalsePositive: &fakeFPPort{rate: 0.10, hasData: true},
		NoiseBudget:   &fakeBudgetPort{},
	})
}

// 验收 5：跳级被拒（candidate → active 没有入口；candidate → shadow 之外
// 的每种人工动作都要被拒）。
func TestManualMovesRejectStageJumps(t *testing.T) {
	ctx := context.Background()
	repo := newFakeStageRepo()
	svc := newGovernanceService(repo)

	// candidate 不能直接降级/退场之外的"向上跳"：DemoteToShadow 只接受 active/canary。
	if _, err := svc.DemoteToShadow(ctx, "R-1", "test", stageNow); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("candidate 直接 demote 返回 %v, want conflict", err)
	}
	// shadow 不能再次 promote（已经在影子里了）。
	repo.states["R-2"] = &RuleStageState{RuleKey: "R-2", Stage: StageShadow, EnteredAt: stageNow}
	if _, err := svc.PromoteToShadow(ctx, "R-2", "", stageNow); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("shadow 再 promote 返回 %v, want conflict", err)
	}
	// 也没有任何"直接到 active"的入口 —— 只能由 EvaluateRuleStage 在 canary 满 4 周后给出。
	if got := NextStage(stageAt(StageShadow, stageNow.Add(-365*24*time.Hour)), stageNow,
		StageStats{FalsePositiveRate: 0, FalsePositiveHasData: true, CanarySites: CanaryMinSites}); got.Next != StageCanary {
		t.Fatalf("shadow 期满直接跳到 %q，want 只能到 canary", got.Next)
	}
}

// 验收 6 + 4：retired 终态不能被任何人工动作挪动；DemoteToShadow 把 active 降回 shadow。
func TestRetiredRejectsEveryMoveAndDemoteWorks(t *testing.T) {
	ctx := context.Background()
	repo := newFakeStageRepo()
	svc := newGovernanceService(repo)
	repo.states["R-3"] = &RuleStageState{RuleKey: "R-3", Stage: StageRetired, EnteredAt: stageNow}

	for name, call := range map[string]func() (*RuleStageTransition, error){
		"promote": func() (*RuleStageTransition, error) { return svc.PromoteToShadow(ctx, "R-3", "", stageNow) },
		"demote":  func() (*RuleStageTransition, error) { return svc.DemoteToShadow(ctx, "R-3", "x", stageNow) },
		"retire":  func() (*RuleStageTransition, error) { return svc.RetireRule(ctx, "R-3", "x", stageNow) },
	} {
		if _, err := call(); !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("retired 上执行 %s 返回 %v, want conflict", name, err)
		}
	}

	// 正常降级：active → shadow，并记原因。
	repo.states["R-4"] = &RuleStageState{RuleKey: "R-4", Stage: StageActive, EnteredAt: stageNow.Add(-30 * 24 * time.Hour)}
	out, err := svc.DemoteToShadow(ctx, "R-4", "noise budget exceeded for 7 days", stageNow)
	if err != nil {
		t.Fatalf("demote: %v", err)
	}
	if out.From != StageActive || out.To != StageShadow || !out.Manual {
		t.Fatalf("transition = %+v, want active→shadow 且 manual", out)
	}
	if repo.states["R-4"].Reason != "noise budget exceeded for 7 days" {
		t.Fatalf("落库原因 = %q, want 原样保留", repo.states["R-4"].Reason)
	}
	// 降级必须带原因：没有原因的操作事后无法复盘。
	if _, err := svc.DemoteToShadow(ctx, "R-4", "", stageNow); err == nil {
		t.Fatal("无原因的降级被接受了")
	}
}

// 验收 1~3 的用例层闭环：EvaluateRuleStage 读端口 → 判定 → 落库。
func TestEvaluateRuleStagePersistsTransition(t *testing.T) {
	ctx := context.Background()

	t.Run("blocked_without_annotation_data", func(t *testing.T) {
		repo := newFakeStageRepo()
		// 中心覆盖取 2（门槛值）：这条用例要验的是"没有标注数据 → 拦住"，
		// 而不是 2 中心门槛（后者由 TestNextStageBlocksCanaryWithoutTwoCentres 覆盖）。
		alerts := newFakeGovernanceAlerts()
		// 影子行按平台侧编译键（"mechops_" + template_code）落库，与 rule_compile.go 一致。
		alerts.rowsByDom["dom:1"] = []NoiseRow{{RuleKey: "mechops_R-5", Incidents: 1}}
		alerts.rowsByDom["dom:2"] = []NoiseRow{{RuleKey: "mechops_R-5", Incidents: 1}}
		svc := New(Options{
			RuleStages: repo, FalsePositive: &fakeFPPort{hasData: false},
			Alerts: alerts, Sites: &fakeGovernanceSites{doms: []string{"dom:1", "dom:2"}},
			NoiseBudget: &fakeBudgetPort{},
		})
		repo.states["R-5"] = &RuleStageState{RuleKey: "R-5", Stage: StageShadow, EnteredAt: stageNow.Add(-30 * 24 * time.Hour)}

		out, err := svc.EvaluateRuleStage(ctx, "R-5", stageNow)
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if out.From != StageShadow || out.To != StageShadow {
			t.Fatalf("transition = %s→%s, want shadow→shadow（被拦住）", out.From, out.To)
		}
		if out.Reason != StageReasonNoFalsePositive {
			t.Fatalf("reason = %q, want %s", out.Reason, StageReasonNoFalsePositive)
		}
		if repo.writes != 0 {
			t.Fatalf("被拦住却写了 %d 次库", repo.writes)
		}
	})

	t.Run("advances_to_canary_when_clean", func(t *testing.T) {
		repo := newFakeStageRepo()
		alerts := newFakeGovernanceAlerts()
		alerts.rowsByDom["dom:1"] = []NoiseRow{{RuleKey: "mechops_R-6", Incidents: 1}}
		alerts.rowsByDom["dom:2"] = []NoiseRow{{RuleKey: "mechops_R-6", Incidents: 1}}
		svc := New(Options{
			RuleStages: repo, FalsePositive: &fakeFPPort{rate: 0.05, hasData: true},
			Alerts: alerts, Sites: &fakeGovernanceSites{doms: []string{"dom:1", "dom:2"}},
			NoiseBudget: &fakeBudgetPort{},
		})
		repo.states["R-6"] = &RuleStageState{RuleKey: "R-6", Stage: StageShadow, EnteredAt: stageNow.Add(-15 * 24 * time.Hour)}

		out, err := svc.EvaluateRuleStage(ctx, "R-6", stageNow)
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		if out.From != StageShadow || out.To != StageCanary {
			t.Fatalf("transition = %s→%s, want shadow→canary", out.From, out.To)
		}
		if repo.writes != 1 {
			t.Fatalf("落库次数 = %d, want 1", repo.writes)
		}
		if repo.states["R-6"].Stage != StageCanary {
			t.Fatalf("落库阶段 = %s, want canary", repo.states["R-6"].Stage)
		}
		// 进入时刻必须刷新为"现在"，否则 canary 的 4 周会从 shadow 的入口时间起算。
		if !repo.states["R-6"].EnteredAt.Equal(stageNow) {
			t.Fatalf("EnteredAt = %v, want %v", repo.states["R-6"].EnteredAt, stageNow)
		}
	})
}

func TestEvaluateRuleStageNotWired(t *testing.T) {
	svc := New(Options{})
	if _, err := svc.EvaluateRuleStage(context.Background(), "R-1", stageNow); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("未装配返回 %v, want errs.ErrNotWiredYet", err)
	}
}

// recordingFPPort / recordingBudgetPort 记录 stageStats 实际传入的规则键。
//
// 47 r21 复验的 N1：stageStats 把模板的 template_code 原样传给统计端口，而
// 平台侧告警/标注/噪声行都按编译键 "mechops_" + template_code 落库，于是中心
// 覆盖永远数出 0（canary 恒被 needs_two_centers 拦住）、误报率永远无数据、
// 噪声预算永远 0 天。这两条用例把"传出去的键必须是编译键"钉死。
type recordingFPPort struct {
	key     string
	rate    float64
	hasData bool
}

func (f *recordingFPPort) FalsePositiveRate(_ context.Context, ruleKey string) (float64, bool, error) {
	f.key = ruleKey
	return f.rate, f.hasData, nil
}

type recordingBudgetPort struct {
	key  string
	days int
}

func (f *recordingBudgetPort) BudgetExceededDays(_ context.Context, ruleKey string) (int, error) {
	f.key = ruleKey
	return f.days, nil
}

func TestAlertRuleKeyForTemplate(t *testing.T) {
	cases := []struct{ in, want string }{
		{"camera_offline", "mechops_camera_offline"},
		{"mechops_camera_offline", "mechops_camera_offline"},
		{"", ""},
	}
	for _, c := range cases {
		if got := AlertRuleKeyForTemplate(c.in); got != c.want {
			t.Fatalf("AlertRuleKeyForTemplate(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestStageStatsQueriesCompiledAlertRuleKey 是 N1 的回归用例：
// 模板键 camera_offline 必须翻译成 mechops_camera_offline 再查误报率、噪声预算
// 与中心覆盖（NoiseRows 里的 RuleKey 也是编译键）。
func TestStageStatsQueriesCompiledAlertRuleKey(t *testing.T) {
	ctx := context.Background()
	alerts := newFakeGovernanceAlerts()
	alerts.rowsByDom["dom:1"] = []NoiseRow{{RuleKey: "mechops_camera_offline", Incidents: 2}}
	alerts.rowsByDom["dom:2"] = []NoiseRow{{RuleKey: "mechops_camera_offline", Incidents: 1}}
	fp := &recordingFPPort{rate: 0.05, hasData: true}
	budget := &recordingBudgetPort{days: 3}
	svc := New(Options{
		RuleStages: newFakeStageRepo(), FalsePositive: fp, NoiseBudget: budget,
		Alerts: alerts, Sites: &fakeGovernanceSites{doms: []string{"dom:1", "dom:2"}},
	})

	stats, err := svc.stageStats(ctx, "camera_offline", stageNow)
	if err != nil {
		t.Fatalf("stageStats: %v", err)
	}
	if fp.key != "mechops_camera_offline" {
		t.Fatalf("误报率端口收到键 %q, want mechops_camera_offline", fp.key)
	}
	if budget.key != "mechops_camera_offline" {
		t.Fatalf("噪声预算端口收到键 %q, want mechops_camera_offline", budget.key)
	}
	if !stats.FalsePositiveHasData || stats.FalsePositiveRate != 0.05 {
		t.Fatalf("stats 误报率 = (%v, hasData=%v), want (0.05, true)", stats.FalsePositiveRate, stats.FalsePositiveHasData)
	}
	if stats.BudgetExceededDays != 3 {
		t.Fatalf("BudgetExceededDays = %d, want 3", stats.BudgetExceededDays)
	}
	if stats.CanarySites != 2 || stats.CentresUnknown {
		t.Fatalf("CanarySites = %d (unknown=%v), want 2 (known)", stats.CanarySites, stats.CentresUnknown)
	}
}
