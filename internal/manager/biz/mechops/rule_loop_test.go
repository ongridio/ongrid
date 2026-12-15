package mechops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 规则治理自动化（FR-302 / FR-304，验收缺陷 P1-4 / P1-5）
//
// 两条验收：
//
//	① 启用且还没有影子规则的模板 → 自动补一条（幂等，重复跑不多建）
//	② 连续 7 天超预算 → 自动回 shadow（不需要人去点 action=evaluate）
// ---------------------------------------------------------------------------

// fakeGovernanceSites 是 SiteRepo 的最小实现：只回答"这个部署有哪些中心"。
type fakeGovernanceSites struct {
	SiteRepo
	doms []string
}

func (f *fakeGovernanceSites) AllSites(_ context.Context, _ []string) ([]*mechops.Site, error) {
	out := make([]*mechops.Site, 0, len(f.doms))
	for _, d := range f.doms {
		out = append(out, &mechops.Site{Dom: d})
	}
	return out, nil
}

// fakeGovernanceAlerts 是治理路径读到的 AlertRepo 子集。
//
// 只实现被真正调到的方法：Embedded AlertRepo 为 nil，所以漏实现一个方法会
// **panic**（而不是悄悄返回零值）—— 这是故意的，它能让"治理循环又多读了一
// 个端口"立刻红。
type fakeGovernanceAlerts struct {
	AlertRepo
	templates  []*mechops.RuleTemplate
	rowsByDom  map[string][]NoiseRow
	upserted   map[string]uint64
	upsertCall int
	updates    int
	nextRuleID uint64
}

func newFakeGovernanceAlerts(templates ...*mechops.RuleTemplate) *fakeGovernanceAlerts {
	return &fakeGovernanceAlerts{
		templates:  templates,
		rowsByDom:  map[string][]NoiseRow{},
		upserted:   map[string]uint64{},
		nextRuleID: 100,
	}
}

func (f *fakeGovernanceAlerts) EnabledRuleTemplates(context.Context) ([]*mechops.RuleTemplate, error) {
	out := make([]*mechops.RuleTemplate, 0, len(f.templates))
	for _, tpl := range f.templates {
		if tpl != nil && tpl.Enabled {
			out = append(out, tpl)
		}
	}
	return out, nil
}

func (f *fakeGovernanceAlerts) GetRuleTemplate(_ context.Context, id uint64) (*mechops.RuleTemplate, error) {
	for _, tpl := range f.templates {
		if tpl != nil && tpl.ID == id {
			cp := *tpl
			return &cp, nil
		}
	}
	return nil, notFound("rule template")
}

func (f *fakeGovernanceAlerts) CreateRuleTemplate(_ context.Context, t *mechops.RuleTemplate) error {
	if t.ID == 0 {
		t.ID = uint64(len(f.templates) + 1)
	}
	cp := *t
	f.templates = append(f.templates, &cp)
	return nil
}

func (f *fakeGovernanceAlerts) UpdateRuleTemplate(_ context.Context, t *mechops.RuleTemplate) error {
	f.updates++
	for i, tpl := range f.templates {
		if tpl != nil && tpl.ID == t.ID {
			cp := *t
			f.templates[i] = &cp
			return nil
		}
	}
	return notFound("rule template")
}

func (f *fakeGovernanceAlerts) UpsertMirrorRule(_ context.Context, ruleKey string, _ *mechops.CompiledRule) (uint64, error) {
	f.upsertCall++
	if id, ok := f.upserted[ruleKey]; ok {
		return id, nil
	}
	f.nextRuleID++
	f.upserted[ruleKey] = f.nextRuleID
	return f.nextRuleID, nil
}

func (f *fakeGovernanceAlerts) NoiseRows(_ context.Context, _, _ time.Time, domains []string) ([]NoiseRow, error) {
	out := make([]NoiseRow, 0)
	if len(domains) == 0 {
		for _, rows := range f.rowsByDom {
			out = append(out, rows...)
		}
		return out, nil
	}
	for _, dom := range domains {
		out = append(out, f.rowsByDom[dom]...)
	}
	return out, nil
}

func (f *fakeGovernanceAlerts) NoiseRowsByRule(_ context.Context, ruleKey string, _, _ time.Time) ([]NoiseRow, error) {
	out := make([]NoiseRow, 0)
	for _, rows := range f.rowsByDom {
		for _, r := range rows {
			if r.RuleKey == ruleKey {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

func (f *fakeGovernanceAlerts) DailyRuleHits(context.Context, string, time.Time, time.Time) (map[string]int, error) {
	return map[string]int{}, nil
}

// governanceTestTemplate 造一条模板（默认启用、还没有影子规则）。
func governanceTestTemplate(id uint64, code string, ruleID *uint64) *mechops.RuleTemplate {
	return &mechops.RuleTemplate{
		ID: id, TemplateCode: code, NameZh: code, ResourceType: "camera",
		LevelCode: "P2", MetricName: "mechops_camera_online",
		ExprTemplate:  `mechops_camera_online{resource_type="camera"} == 0`,
		ConditionJSON: "{}", JoinMode: "all", SuppressKey: "camera:" + code,
		MappedSeverity: "critical", NotifyChannelIDsJSON: "[]",
		AnnotationsJSON: "{}", DefaultActionsJSON: "[]", ScopeType: "global",
		GeneratedRuleID: ruleID, LifecycleStage: StageCandidate, Enabled: true, Version: 1,
	}
}

func newGovernanceLoopService(alerts *fakeGovernanceAlerts, repo *fakeStageRepo, doms ...string) *Service {
	return New(Options{
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Alerts:        alerts,
		Sites:         &fakeGovernanceSites{doms: doms},
		RuleStages:    repo,
		FalsePositive: &fakeFPPort{rate: 0.05, hasData: true},
		NoiseBudget:   &fakeBudgetPort{},
	})
}

// TestInstantiateMissingRuleTemplatesCreatesOnceAndIsIdempotent 是 ①。
//
// 老库升级后的第一次启动必须把"启用却没有影子规则"的模板补齐；再跑一次不能
// 多建一条（影子规则是一对一的，多出来的规则会各算各的噪声预算）。
func TestInstantiateMissingRuleTemplatesCreatesOnceAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	// 三条：一条已有影子规则（不该动）、一条启用但没有（该补）、一条未启用（不该补）。
	existing := uint64(25)
	alerts := newFakeGovernanceAlerts(
		governanceTestTemplate(1, "camera_offline", &existing),
		governanceTestTemplate(2, "camera_tamper", nil),
	)
	disabled := governanceTestTemplate(3, "camera_blur", nil)
	disabled.Enabled = false
	alerts.templates = append(alerts.templates, disabled)
	svc := newGovernanceLoopService(alerts, newFakeStageRepo(), "dom:1", "dom:2")

	created, err := svc.InstantiateMissingRuleTemplates(ctx)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	if created != 1 {
		t.Fatalf("created = %d，want 1（只有 camera_tamper 缺影子规则）", created)
	}
	if _, ok := alerts.upserted["mechops_camera_tamper"]; !ok {
		t.Fatalf("没有给 camera_tamper 建影子规则：upserted=%v", alerts.upserted)
	}
	if _, ok := alerts.upserted["mechops_camera_offline"]; ok {
		t.Fatal("已经有影子规则的模板被重新实例化了（一对一会被打断）")
	}
	if _, ok := alerts.upserted["mechops_camera_blur"]; ok {
		t.Fatal("停用的模板不该有影子规则")
	}
	// generated_rule_id 必须回填，否则下一拍会重复建。
	if alerts.templates[1].GeneratedRuleID == nil {
		t.Fatal("generated_rule_id 没有回填：下一拍会重复实例化")
	}

	// 第二拍：什么都不该发生。
	created, err = svc.InstantiateMissingRuleTemplates(ctx)
	if err != nil {
		t.Fatalf("second instantiate: %v", err)
	}
	if created != 0 {
		t.Fatalf("第二拍 created = %d，want 0（幂等）", created)
	}
}

// TestInstantiateMissingRuleTemplatesContinuesAfterOneBadTemplate：
// 一条模板的表达式坏了，不该让其余模板的影子规则都补不上。
func TestInstantiateMissingRuleTemplatesContinuesAfterOneBadTemplate(t *testing.T) {
	ctx := context.Background()
	alerts := newFakeGovernanceAlerts(
		governanceTestTemplate(1, "broken", nil),
		governanceTestTemplate(2, "camera_offline", nil),
	)
	// 非法占位符 → Compile 报错（其余模板必须照常补）。
	alerts.templates[0].ExprTemplate = "mechops_x_a{a=~\"{{evil}}\"} == 1"
	svc := newGovernanceLoopService(alerts, newFakeStageRepo(), "dom:1")

	created, err := svc.InstantiateMissingRuleTemplates(ctx)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	if created != 1 {
		t.Fatalf("created = %d，want 1（坏模板被跳过，好模板照补）", created)
	}
	if _, ok := alerts.upserted["mechops_camera_offline"]; !ok {
		t.Fatal("坏模板把整轮实例化打断了")
	}
}

// TestRunRuleGovernanceTickDemotesOverBudgetRule 是 ②：7 天超预算自动回 shadow。
//
// 这条用例守的是"worker 真的会调 EvaluateRuleStage"：改之前它只被 HTTP
// handler 调，没人点 action=evaluate 就永远不评估。
func TestRunRuleGovernanceTickDemotesOverBudgetRule(t *testing.T) {
	ctx := context.Background()
	alerts := newFakeGovernanceAlerts(governanceTestTemplate(1, "camera_offline", nil))
	repo := newFakeStageRepo()
	repo.states["camera_offline"] = &RuleStageState{
		RuleKey: "camera_offline", Stage: StageActive, EnteredAt: stageNow.Add(-100 * 24 * time.Hour),
	}
	svc := New(Options{
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Alerts:        alerts,
		Sites:         &fakeGovernanceSites{doms: []string{"dom:1", "dom:2"}},
		RuleStages:    repo,
		FalsePositive: &fakeFPPort{rate: 0.02, hasData: true},
		NoiseBudget:   &fakeBudgetPort{days: OverBudgetDemoteDays},
	})

	moved, err := svc.RunRuleGovernanceTick(ctx, stageNow)
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(moved) != 1 {
		t.Fatalf("moved = %d，want 1（active 超预算 7 天 → shadow）", len(moved))
	}
	if moved[0].From != StageActive || moved[0].To != StageShadow {
		t.Fatalf("迁移 = %s→%s，want active→shadow", moved[0].From, moved[0].To)
	}
	if moved[0].Reason != StageReasonNoiseBudget {
		t.Fatalf("reason = %q，want %q", moved[0].Reason, StageReasonNoiseBudget)
	}
	if repo.states["camera_offline"].Stage != StageShadow {
		t.Fatalf("落库阶段 = %q，want shadow", repo.states["camera_offline"].Stage)
	}
}

// TestRunRuleGovernanceTickKeepsWithinBudgetRule：6 天超预算不降级（门槛是 7）。
func TestRunRuleGovernanceTickKeepsWithinBudgetRule(t *testing.T) {
	ctx := context.Background()
	alerts := newFakeGovernanceAlerts(governanceTestTemplate(1, "camera_offline", nil))
	repo := newFakeStageRepo()
	repo.states["camera_offline"] = &RuleStageState{
		RuleKey: "camera_offline", Stage: StageActive, EnteredAt: stageNow.Add(-100 * 24 * time.Hour),
	}
	svc := New(Options{
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Alerts:        alerts,
		Sites:         &fakeGovernanceSites{},
		RuleStages:    repo,
		FalsePositive: &fakeFPPort{rate: 0.02, hasData: true},
		NoiseBudget:   &fakeBudgetPort{days: OverBudgetDemoteDays - 1},
	})

	moved, err := svc.RunRuleGovernanceTick(ctx, stageNow)
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(moved) != 0 {
		t.Fatalf("moved = %d，want 0（6 天不该降级）", len(moved))
	}
	if repo.states["camera_offline"].Stage != StageActive {
		t.Fatalf("阶段 = %q，want active", repo.states["camera_offline"].Stage)
	}
}

// TestRuleCentreCoverageCountsDomsWithShadowData 钉住中心覆盖的取数口径：
// 只数"这条规则在该中心真的有 incident"的那些中心。
func TestRuleCentreCoverageCountsDomsWithShadowData(t *testing.T) {
	ctx := context.Background()
	alerts := newFakeGovernanceAlerts()
	alerts.rowsByDom["dom:1"] = []NoiseRow{{RuleKey: "mechops_camera_offline", Incidents: 4}}
	alerts.rowsByDom["dom:2"] = []NoiseRow{{RuleKey: "mechops_other_rule", Incidents: 9}}
	alerts.rowsByDom["dom:3"] = []NoiseRow{{RuleKey: "mechops_camera_offline", Incidents: 1}}
	svc := newGovernanceLoopService(alerts, newFakeStageRepo(), "dom:1", "dom:2", "dom:3", "dom:4")

	got, known, err := svc.ruleCentreCoverage(ctx, "mechops_camera_offline", stageNow.Add(-14*24*time.Hour), stageNow)
	if err != nil {
		t.Fatalf("coverage: %v", err)
	}
	if !known {
		t.Fatal("两个端口都装配了，known 必须是 true")
	}
	if got != 2 {
		t.Fatalf("覆盖中心数 = %d，want 2（dom:1 与 dom:3；dom:2 只有别的规则、dom:4 没有数据）", got)
	}
}

// TestRuleCentreCoverageIsUnknownWithoutPorts：端口没装配时"数不出来"，
// 而不是"数出 0 个中心" —— 前者不施加门槛，后者会。
func TestRuleCentreCoverageIsUnknownWithoutPorts(t *testing.T) {
	svc := New(Options{}) // 既没有 Sites 也没有 Alerts
	got, known, err := svc.ruleCentreCoverage(context.Background(), "mechops_camera_offline", stageNow, stageNow)
	if err != nil {
		t.Fatalf("coverage: %v", err)
	}
	if known || got != 0 {
		t.Fatalf("coverage = (%d, known=%v)，want (0, false)", got, known)
	}
}

// TestEvaluateRuleStageCanaryBlockedWithoutTwoCentres 是用例层的正反例：
// 端口接好、影子期已满、误报率干净，但只有 1 个中心 → 仍然拦住，且不写库。
func TestEvaluateRuleStageCanaryBlockedWithoutTwoCentres(t *testing.T) {
	ctx := context.Background()
	alerts := newFakeGovernanceAlerts()
	alerts.rowsByDom["dom:1"] = []NoiseRow{{RuleKey: "mechops_camera_offline", Incidents: 3}}
	repo := newFakeStageRepo()
	repo.states["camera_offline"] = &RuleStageState{
		RuleKey: "camera_offline", Stage: StageShadow, EnteredAt: stageNow.Add(-20 * 24 * time.Hour),
	}
	svc := newGovernanceLoopService(alerts, repo, "dom:1")

	out, err := svc.EvaluateRuleStage(ctx, "camera_offline", stageNow)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if out.From != StageShadow || out.To != StageShadow {
		t.Fatalf("transition = %s→%s，want 留在 shadow", out.From, out.To)
	}
	if out.Reason != StageReasonNeedsTwoCentres {
		t.Fatalf("reason = %q，want %q", out.Reason, StageReasonNeedsTwoCentres)
	}
	if repo.writes != 0 {
		t.Fatalf("被 2 中心门槛拦住却写了 %d 次库", repo.writes)
	}

	// 同一个规则铺到第二个中心之后放行。
	alerts.rowsByDom["dom:2"] = []NoiseRow{{RuleKey: "mechops_camera_offline", Incidents: 2}}
	svc2 := newGovernanceLoopService(alerts, repo, "dom:1", "dom:2")
	out, err = svc2.EvaluateRuleStage(ctx, "camera_offline", stageNow)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if out.To != StageCanary {
		t.Fatalf("2 个中心覆盖后 transition = %s→%s，want →canary", out.From, out.To)
	}
}

// TestRunRuleGovernanceLoopRefusesToSpinWhenNotWired：
// 端口没装配时要有明确错误，不能挂一个空转的循环（同其余 loop 的既有约定）。
func TestRunRuleGovernanceLoopRefusesToSpinWhenNotWired(t *testing.T) {
	svc := New(Options{})
	if err := svc.RunRuleGovernanceLoop(context.Background()); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("未装配返回 %v，want errs.ErrNotWiredYet", err)
	}
}
