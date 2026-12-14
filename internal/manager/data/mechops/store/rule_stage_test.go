package store

// ---------------------------------------------------------------------------
// T-19 的存储侧验收：三列窄读写 + 老表升级 + 端到端推进。
//
// 这三条护的是同一件事：**生命周期不能被"保存规则"这条路径顺手改掉**。
// 一旦 UpdateRuleTemplate 把三列写回去，规则编辑器每保存一次阈值就把 active
// 的规则打回 candidate，运营会看到"改个参数就要重走两周影子期"。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedRuleTemplate inserts one rule template row with the minimal required fields.
func seedRuleTemplate(t *testing.T, repo *Repo, code string) *mechops.RuleTemplate {
	t.Helper()
	row := &mechops.RuleTemplate{
		TemplateCode: code, NameZh: code, ResourceType: "camera", LevelCode: "P2",
		ExprTemplate: "up == 0", ConditionJSON: "{}", MappedSeverity: "warning",
		NotifyChannelIDsJSON: "[]", AnnotationsJSON: "{}", DefaultActionsJSON: "[]",
		Enabled: true,
	}
	if err := repo.CreateRuleTemplate(context.Background(), row); err != nil {
		t.Fatalf("seed rule template %s: %v", code, err)
	}
	return row
}

// fakeFPPort 是误报率端口的测试替身（T-21 还没做）。
type fakeFPPort struct {
	rate    float64
	hasData bool
}

func (f fakeFPPort) FalsePositiveRate(context.Context, string) (float64, bool, error) {
	return f.rate, f.hasData, nil
}

// 验收 1：无记录的规则返回 candidate，不报错。
func TestGetRuleStageDefaultsToCandidate(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	st, err := repo.GetRuleStage(ctx, "R-NOT-THERE")
	if err != nil {
		t.Fatalf("不存在的规则返回错误：%v（want candidate, 不报错）", err)
	}
	if st.Stage != biz.StageCandidate {
		t.Fatalf("stage = %q, want candidate", st.Stage)
	}
	if !st.EnteredAt.IsZero() {
		t.Fatalf("EnteredAt = %v, want 零值（从未进入过任何阶段）", st.EnteredAt)
	}

	// 存在但三列都是默认值：同样是 candidate + 零值时间。
	seedRuleTemplate(t, repo, "R-FRESH")
	st, err = repo.GetRuleStage(ctx, "R-FRESH")
	if err != nil {
		t.Fatalf("get fresh: %v", err)
	}
	if st.Stage != biz.StageCandidate || !st.EnteredAt.IsZero() {
		t.Fatalf("新规则 = %s / %v, want candidate / 零值", st.Stage, st.EnteredAt)
	}
}

// 验收 2：SetRuleStage 只改三列 —— 改完逐字段断言其它列没变。
func TestSetRuleStageOnlyTouchesThreeColumns(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	seed := seedRuleTemplate(t, repo, "R-STAGE-1")
	before, err := repo.GetRuleTemplate(ctx, seed.ID)
	if err != nil {
		t.Fatalf("get before: %v", err)
	}

	entered := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if err := repo.SetRuleStage(ctx, &biz.RuleStageState{
		RuleKey: "R-STAGE-1", Stage: biz.StageShadow, EnteredAt: entered, Reason: biz.StageReasonManualPromotion,
	}); err != nil {
		t.Fatalf("set stage: %v", err)
	}

	after, err := repo.GetRuleTemplate(ctx, seed.ID)
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if after.LifecycleStage != biz.StageShadow {
		t.Fatalf("lifecycle_stage = %q, want shadow", after.LifecycleStage)
	}
	if after.StageEnteredAt == nil || !after.StageEnteredAt.Equal(entered) {
		t.Fatalf("stage_entered_at = %v, want %v", after.StageEnteredAt, entered)
	}
	if after.StageReason != biz.StageReasonManualPromotion {
		t.Fatalf("stage_reason = %q, want %q", after.StageReason, biz.StageReasonManualPromotion)
	}
	// 其它列一个都不许动。
	if after.NameZh != before.NameZh || after.ExprTemplate != before.ExprTemplate ||
		after.LevelCode != before.LevelCode || after.MappedSeverity != before.MappedSeverity ||
		after.Enabled != before.Enabled || after.Version != before.Version ||
		after.AnnotationsJSON != before.AnnotationsJSON {
		t.Fatalf("SetRuleStage 动了别的列：before=%+v after=%+v", before, after)
	}
}

// 验收 3：规则编辑器保存（UpdateRuleTemplate）之后三列不变。
//
// 这是 annotations_json 那个坑的同款：UpdateRuleTemplate 的 Select 列表一旦
// 把三列带进来，改一次阈值就把 active 打回 candidate。
func TestUpdateRuleTemplateKeepsLifecycleStage(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	seed := seedRuleTemplate(t, repo, "R-EDIT-1")

	entered := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	if err := repo.SetRuleStage(ctx, &biz.RuleStageState{
		RuleKey: "R-EDIT-1", Stage: biz.StageActive, EnteredAt: entered, Reason: biz.StageReasonCanaryComplete,
	}); err != nil {
		t.Fatalf("set stage: %v", err)
	}

	// 编辑器保存：改阈值 + 把三列在内存里改成 candidate（模拟一个"顺手补全"
	// 的调用方 —— 白名单必须让它无效）。
	loaded, err := repo.GetRuleTemplate(ctx, seed.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	loaded.ExprTemplate = "up == 1"
	loaded.LifecycleStage = biz.StageCandidate
	loaded.StageEnteredAt = nil
	loaded.StageReason = ""
	if err := repo.UpdateRuleTemplate(ctx, loaded); err != nil {
		t.Fatalf("update rule template: %v", err)
	}

	after, err := repo.GetRuleTemplate(ctx, seed.ID)
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if after.ExprTemplate != "up == 1" {
		t.Fatalf("阈值没改成功：%q", after.ExprTemplate)
	}
	if after.LifecycleStage != biz.StageActive {
		t.Fatalf("保存规则后 lifecycle_stage = %q, want active（生命周期不归编辑器管）", after.LifecycleStage)
	}
	if after.StageEnteredAt == nil || !after.StageEnteredAt.Equal(entered) {
		t.Fatalf("保存规则后 stage_entered_at 变成 %v, want %v", after.StageEnteredAt, entered)
	}
	if after.StageReason != biz.StageReasonCanaryComplete {
		t.Fatalf("保存规则后 stage_reason = %q, want %q", after.StageReason, biz.StageReasonCanaryComplete)
	}
}

// 验收 5：端到端 —— shadow 满 14 天 + 误报率 10% → 读库确认落到 canary。
func TestEvaluateRuleStageAdvancesToCanaryInDatabase(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	seedRuleTemplate(t, repo, "R-E2E")

	entered := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	if err := repo.SetRuleStage(ctx, &biz.RuleStageState{
		RuleKey: "R-E2E", Stage: biz.StageShadow, EnteredAt: entered, Reason: biz.StageReasonManualPromotion,
	}); err != nil {
		t.Fatalf("seed shadow: %v", err)
	}

	svc := biz.New(biz.Options{
		RuleStages:    repo,
		FalsePositive: fakeFPPort{rate: 0.10, hasData: true},
	})
	now := entered.Add(15 * 24 * time.Hour) // 满 14 天
	out, err := svc.EvaluateRuleStage(ctx, "R-E2E", now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if out.From != biz.StageShadow || out.To != biz.StageCanary {
		t.Fatalf("transition = %s→%s, want shadow→canary", out.From, out.To)
	}

	// 读库确认（不是只看返回值）。
	stored, err := repo.GetRuleStage(ctx, "R-E2E")
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if stored.Stage != biz.StageCanary {
		t.Fatalf("落库 stage = %q, want canary", stored.Stage)
	}
	if !stored.EnteredAt.Equal(now) {
		t.Fatalf("落库 entered_at = %v, want %v（进入新阶段要刷新，canary 的 4 周从它算起）",
			stored.EnteredAt, now)
	}
	if stored.Reason != biz.StageReasonShadowComplete {
		t.Fatalf("落库 reason = %q, want %q", stored.Reason, biz.StageReasonShadowComplete)
	}
}

// TestSetRuleStageClearsValuesOnDemand 钉住"用 map 而不是 struct"的理由：
// 清空 stage_reason、把 stage_entered_at 写回零值，都是合法操作。struct 形式
// 会跳过零值字段 → 静默保留上一次的原因，而运营看到的是"已经清空了"。
func TestSetRuleStageClearsValuesOnDemand(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	seed := seedRuleTemplate(t, repo, "R-CLEAR")

	entered := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if err := repo.SetRuleStage(ctx, &biz.RuleStageState{
		RuleKey: "R-CLEAR", Stage: biz.StageShadow, EnteredAt: entered, Reason: biz.StageReasonManualPromotion,
	}); err != nil {
		t.Fatalf("set: %v", err)
	}

	// 再写一次：阶段回到 candidate、原因清空、进入时刻置零。
	if err := repo.SetRuleStage(ctx, &biz.RuleStageState{
		RuleKey: "R-CLEAR", Stage: biz.StageCandidate,
	}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	row, err := repo.GetRuleTemplate(ctx, seed.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.LifecycleStage != biz.StageCandidate {
		t.Fatalf("stage = %q, want candidate", row.LifecycleStage)
	}
	if row.StageReason != "" {
		t.Fatalf("stage_reason = %q, want 空串（零值必须真的写进去）", row.StageReason)
	}
	if row.StageEnteredAt != nil && !row.StageEnteredAt.IsZero() {
		t.Fatalf("stage_entered_at = %v, want 零值", row.StageEnteredAt)
	}
}
