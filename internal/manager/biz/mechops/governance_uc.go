package mechops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 告警规则生命周期（FR-403 治理 / T-19）
//
//	candidate → shadow(2 周) → canary(4 周, ≤2 个中心) → active → retired
//
// 这套状态机回答的是"一条规则凭什么能全量"：新规则先在影子里跑（照常评估、
// 不出告警，只记「出的话会怎样」），攒够两周且误报率过关才允许在 2 个中心
// 灰度，灰度满四周才全量；全量之后如果连续 7 天超出噪声预算，退回影子。
//
// 三条设计线：
//
//  1. **判定是纯函数**（NextStage）：输入当前阶段、进入时刻、统计量、当前时间，
//     输出下一步；不在里面调 time.Now()，也不查库。
//  2. **数据来源是接口**：误报率来自 T-21 的标注闭环、预算来自 T-20，这两个
//     都还没做，所以这里只声明端口（FalsePositiveRatePort / NoiseBudgetPort），
//     由调用方注入。**没有数据时的裁决：不允许进 canary** —— 宁可卡住，也不放
//     一条没验证过的规则出去。
//  3. **只能前进或按规则回退**：没有跳级（candidate 不会直接 active），
//     retired 是终态。
// ---------------------------------------------------------------------------

// 五个阶段。
const (
	StageCandidate = "candidate"
	StageShadow    = "shadow"
	StageCanary    = "canary"
	StageActive    = "active"
	StageRetired   = "retired"
)

// 时间与门槛（PRD FR-403 原文）。
const (
	// ShadowMinDuration 是影子运行的最短时长：2 周。
	ShadowMinDuration = 14 * 24 * time.Hour
	// CanaryMinDuration 是灰度到全量的最短时长：4 周。
	CanaryMinDuration = 28 * 24 * time.Hour
	// MaxFalsePositiveRate 是进入 canary 的误报率上限：20%。
	MaxFalsePositiveRate = 0.20
	// CanaryMaxSites 是灰度阶段允许出真实告警的中心数上限。
	CanaryMaxSites = 2
	// CanaryMinSites 是**进入**灰度前必须在影子期覆盖到的中心数下限。
	//
	// PRD §5.2 的 canary 定义是「在 2 个中心启用，其余中心仍影子」—— 灰度阶段
	// 真实的告警面就是这 2 个中心。要把它跑起来，这条规则在这 2 个中心上必须
	// 先有影子数据（否则"在 2 个中心灰度"等于"在 2 个从没跑过的地方放真实
	// 告警"）。上限与下限同值不是巧合：灰度就是 2 个中心，所以进了灰度就必须
	// 有 2 个中心可用。
	CanaryMinSites = 2
	// OverBudgetDemoteDays 是"连续超噪声预算多少天回到影子"。
	OverBudgetDemoteDays = 7
)

// 判定原因（稳定 token，写进审计与接口返回）。
const (
	StageReasonTerminal         = "terminal_state"
	StageReasonWaitShadow       = "shadow_window_not_elapsed"
	StageReasonManualPromotion  = "manual_promotion_required"
	StageReasonNoFalsePositive  = "no_false_positive_data"
	StageReasonTooManyFalse     = "false_positive_rate_too_high"
	StageReasonShadowComplete   = "shadow_window_elapsed"
	StageReasonWaitCanary       = "canary_window_not_elapsed"
	StageReasonCanaryComplete   = "canary_window_elapsed"
	StageReasonFalseWhileCanary = "false_positive_rate_too_high_in_canary"
	StageReasonNoiseBudget      = "noise_budget_exceeded"
	StageReasonStay             = "stay"
	// StageReasonNeedsTwoCentres 是"进 canary 前要求 ≥2 个中心覆盖"这道门槛的
	// 拒绝原因（PRD §5.2「canary 在 2 个中心启用」）。
	//
	// 为什么单独一个原因码而不是复用 no_false_positive_data：两者要改的动作
	// 完全不同 —— 前者是"把规则铺到第二个中心并在影子里跑一遍"，后者是
	// "去标注"。合成一个码，值班只知道"被拦住了"，不知道该做什么。
	StageReasonNeedsTwoCentres = "needs_two_centers"
)

// RuleStageState is the persisted position of one rule in the lifecycle.
type RuleStageState struct {
	// RuleKey 是规则模板的 template_code（唯一键）。
	RuleKey string
	Stage   string
	// EnteredAt 是进入当前阶段的时刻；计量"2 周/4 周"都从它算起。
	EnteredAt time.Time
	// UpdatedAt 只用于审计回溯。
	UpdatedAt time.Time
	// Reason 是最近一次进入本阶段的原因 token。
	Reason string
}

// StageStats 是判定需要的统计量。
//
// FalsePositiveHasData=false 表示"还没有标注数据"（T-21 未完成）。它与
// "误报率 0%"是两件事：前者必须拦住，后者可以放行。
type StageStats struct {
	FalsePositiveRate    float64
	FalsePositiveHasData bool
	// BudgetExceededDays 是连续超出噪声预算的天数（T-20 提供）。
	BudgetExceededDays int
	// CanarySites 是**这条规则在影子窗口内覆盖到的中心数**（去重 dom）。
	//
	// 它同时承担两个问题：进 canary 前够不够 2 个（CanaryMinSites，PRD §5.2
	// 「canary 在 2 个中心启用」），以及灰度面有没有超过上限（CanaryMaxSites）。
	// 数据源见 ruleCentreCoverage：mechops_sites 的中心清单 × 该规则在每个中心
	// 的 incident 投影（mechops_alert_scope.dom）。
	CanarySites int
	// CentresUnknown 为真表示"数不出中心覆盖"（Sites 或 Alerts 端口未装配）。
	//
	// 此时**不施加** 2 中心门槛：端口没接是装配事实，不是"这个部署只有一个
	// 中心"。生产上两个端口都装配（bootstrap_mechops.go），所以真部署里这道
	// 门槛总是生效的；只有单测/裁剪部署会走到跳过分支。
	//
	// 为什么用"零值 = 已知"的反向命名而不是 CentresKnown：默认必须是**严格**
	// 的那一侧 —— 一个新调用方忘了填这个字段时，应该得到"门槛生效"（可能拦住
	// 一条规则），而不是"门槛消失"（把没验证过的规则放进 2 个中心出真告警）。
	CentresUnknown bool
}

// StageVerdict is the result of one pure evaluation.
type StageVerdict struct {
	// Next 为空表示"留在当前阶段"。
	Next   string
	Reason string
	Detail string
}

// StageStateName returns the Chinese/English label pair of a stage.
func StageLabel(stage string) [2]string {
	switch stage {
	case StageCandidate:
		return [2]string{"候选", "Candidate"}
	case StageShadow:
		return [2]string{"影子运行", "Shadow"}
	case StageCanary:
		return [2]string{"灰度", "Canary"}
	case StageActive:
		return [2]string{"全量", "Active"}
	case StageRetired:
		return [2]string{"已退场", "Retired"}
	default:
		return [2]string{stage, stage}
	}
}

// NormalizeStage maps unknown input to candidate (a rule with no recorded stage
// is a brand-new rule) and trims case.
func NormalizeStage(raw string) string {
	switch s := lowerTrim(raw); s {
	case StageShadow, StageCanary, StageActive, StageRetired:
		return s
	default:
		// 空串/未知 → candidate。新建规则就是候选，这是最保守的解读。
		return StageCandidate
	}
}

func lowerTrim(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			r = r + ('a' - 'A')
		}
		if r == ' ' || r == '\t' || r == '\n' {
			continue
		}
		out = append(out, r)
	}
	return string(out)
}

// NextStage is the pure transition function.
//
// 判定顺序刻意写成"先看终态 → 再看当前阶段"：
//   - retired 是终态，任何统计量都不能把它挪走；
//   - candidate 只能人工确认（"人工确认候选"），时间到了也不会自己动；
//   - shadow 满 2 周才看误报率，且**没有数据也拦住**；
//   - canary 满 4 周全量，但误报超标要立即退回影子；
//   - active 连续 7 天超预算退回影子。
func NextStage(cur RuleStageState, now time.Time, stats StageStats) StageVerdict {
	stage := NormalizeStage(cur.Stage)

	if stage == StageRetired {
		return StageVerdict{Reason: StageReasonTerminal, Detail: "retired is a terminal state"}
	}

	elapsed := now.Sub(cur.EnteredAt)
	if cur.EnteredAt.IsZero() {
		// 没有进入时刻（数据缺失）→ 不推进：宁可等一次人工确认，也不要凭
		// 空值算出"已经满两周"。
		return StageVerdict{Reason: StageReasonWaitShadow, Detail: "stage entry time is missing"}
	}

	switch stage {
	case StageCandidate:
		// 人工确认才进影子：时间不会替人做这个决定。
		return StageVerdict{Reason: StageReasonManualPromotion, Detail: "a candidate enters shadow only after manual confirmation"}

	case StageShadow:
		if elapsed < ShadowMinDuration {
			return StageVerdict{
				Reason: StageReasonWaitShadow,
				Detail: fmt.Sprintf("shadow for %d more day(s)", int((ShadowMinDuration-elapsed).Hours()/24)+1),
			}
		}
		// 2 个中心门槛（PRD §5.2）。排在时间之后、误报率之前：它回答的是
		// "这条规则能不能在 2 个中心跑"这个**结构性**前提，而误报率/标注数据
		// 是"跑得准不准" —— 连地方都不够，谈准确率没有意义。
		//
		// CentresUnknown（端口未装配）时跳过：见 StageStats.CentresUnknown。
		if !stats.CentresUnknown && stats.CanarySites < CanaryMinSites {
			return StageVerdict{
				Reason: StageReasonNeedsTwoCentres,
				Detail: fmt.Sprintf("canary runs in %d centre(s) but this rule only has shadow data in %d; needs at least %d",
					CanaryMaxSites, stats.CanarySites, CanaryMinSites),
			}
		}
		if !stats.FalsePositiveHasData {
			// 裁决：没有标注数据就不放行。宁可卡住也不放没验证的规则出去。
			return StageVerdict{
				Reason: StageReasonNoFalsePositive,
				Detail: "no annotation data yet, so the false-positive rate cannot be computed; canary is blocked until T-21 lands",
			}
		}
		if stats.FalsePositiveRate > MaxFalsePositiveRate {
			return StageVerdict{
				Reason: StageReasonTooManyFalse,
				Detail: fmt.Sprintf("false-positive rate %.1f%% exceeds the %.0f%% ceiling",
					stats.FalsePositiveRate*100, MaxFalsePositiveRate*100),
			}
		}
		return StageVerdict{
			Next: StageCanary, Reason: StageReasonShadowComplete,
			Detail: fmt.Sprintf("shadow window elapsed with a %.1f%% false-positive rate", stats.FalsePositiveRate*100),
		}

	case StageCanary:
		// 灰度期间误报超标：立即退回影子（团队裁决允许的回退之一）。
		if stats.FalsePositiveHasData && stats.FalsePositiveRate > MaxFalsePositiveRate {
			return StageVerdict{
				Next: StageShadow, Reason: StageReasonFalseWhileCanary,
				Detail: fmt.Sprintf("false-positive rate %.1f%% in canary exceeds the %.0f%% ceiling; back to shadow",
					stats.FalsePositiveRate*100, MaxFalsePositiveRate*100),
			}
		}
		if elapsed < CanaryMinDuration {
			return StageVerdict{
				Reason: StageReasonWaitCanary,
				Detail: fmt.Sprintf("canary for %d more day(s)", int((CanaryMinDuration-elapsed).Hours()/24)+1),
			}
		}
		return StageVerdict{
			Next: StageActive, Reason: StageReasonCanaryComplete,
			Detail: "canary window elapsed",
		}

	case StageActive:
		if stats.BudgetExceededDays >= OverBudgetDemoteDays {
			return StageVerdict{
				Next: StageShadow, Reason: StageReasonNoiseBudget,
				Detail: fmt.Sprintf("over the noise budget for %d consecutive day(s); back to shadow",
					stats.BudgetExceededDays),
			}
		}
		return StageVerdict{Reason: StageReasonStay, Detail: "active and within budget"}
	}

	return StageVerdict{Reason: StageReasonStay}
}

// ---------------------------------------------------------------------------
// 端口：误报率、噪声预算、阶段存储
// ---------------------------------------------------------------------------

// FalsePositiveRatePort 提供规则的误报率。
//
// T-21 已完成：真数据由 label_uc.go 的 falsePositiveAdapter 提供
// （service.go 的 newService 在 dep.Labels 已装配时自愈接上，零 bootstrap
// 改动）。分母 = is_true 里 true + false 的标注数，**unknown 不进分母**；
// 样本少于 MinFPRSample 时 hasData 仍为 false —— 缺数据和零误报是两件事。
type FalsePositiveRatePort interface {
	// FalsePositiveRate returns (rate, hasData). hasData=false 表示"还没有标注
	// 数据"，与"误报率 0"必须区分：前者要拦住，后者可以放行。
	FalsePositiveRate(ctx context.Context, ruleKey string) (float64, bool, error)
}

// NoiseBudgetPort 提供"连续超预算天数"（T-20 的噪声预算）。
type NoiseBudgetPort interface {
	BudgetExceededDays(ctx context.Context, ruleKey string) (int, error)
}

// RuleStageRepo 持久化阶段。
//
// ⚠️ 存储缺口：mechops_rule_templates **没有** stage / stage_entered_at 列，
// 而 UpdateRuleTemplate 会写 annotations_json（编辑器一保存就会覆盖），所以
// 塞进注解里也不安全。T-19 只做到"纯状态机 + 端口"，落库需要两列（见交付说明
// 里的 DDL 建议），**没有擅自加列**。
type RuleStageRepo interface {
	// GetRuleStage 对没有记录的规则返回 candidate（零值 EnteredAt）。
	GetRuleStage(ctx context.Context, ruleKey string) (*RuleStageState, error)
	SetRuleStage(ctx context.Context, st *RuleStageState) error
}

// ---------------------------------------------------------------------------
// 用例层
// ---------------------------------------------------------------------------

// requireGovernance fails fast when the collaborators are not wired.
func (s *Service) requireGovernance() error {
	if s.dep.RuleStages == nil {
		return fmt.Errorf("%w: rule stage storage is not wired", errs.ErrNotWiredYet)
	}
	return nil
}

// RuleStageTransition is the outcome of an evaluate/manual move (the handler
// turns it into one audit row).
type RuleStageTransition struct {
	RuleKey string    `json:"rule_key"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Reason  string    `json:"reason"`
	Detail  string    `json:"detail"`
	At      time.Time `json:"at"`
	Manual  bool      `json:"manual"`
}

// EvaluateRuleStage applies NextStage and persists the move when there is one.
func (s *Service) EvaluateRuleStage(ctx context.Context, ruleKey string, now time.Time) (*RuleStageTransition, error) {
	if err := s.requireGovernance(); err != nil {
		return nil, err
	}
	cur, err := s.dep.RuleStages.GetRuleStage(ctx, ruleKey)
	if err != nil {
		return nil, err
	}
	stats, err := s.stageStats(ctx, ruleKey, now)
	if err != nil {
		return nil, err
	}
	verdict := NextStage(*cur, now, stats)
	out := &RuleStageTransition{
		RuleKey: ruleKey, From: NormalizeStage(cur.Stage), To: NormalizeStage(cur.Stage),
		Reason: verdict.Reason, Detail: verdict.Detail, At: now.UTC(),
	}
	if verdict.Next == "" {
		return out, nil
	}
	if err := s.dep.RuleStages.SetRuleStage(ctx, &RuleStageState{
		RuleKey: ruleKey, Stage: verdict.Next, EnteredAt: now.UTC(),
		UpdatedAt: now.UTC(), Reason: verdict.Reason,
	}); err != nil {
		return nil, err
	}
	out.To = verdict.Next
	return out, nil
}

// stageStats fills the statistics from the injected ports.
//
// 端口没接（T-20/T-21 未完成）时按"没有数据"处理，而不是按 0：缺数据和
// 零误报是两件事，前者必须拦住。
//
// 中心覆盖（CanarySites）同样按"数出来的"填：数不出 2 个中心就不许进 canary
// —— 与"没有标注数据就不许进 canary"同一条 fail-closed 原则。
func (s *Service) stageStats(ctx context.Context, ruleKey string, now time.Time) (StageStats, error) {
	var stats StageStats
	// ruleKey 是模板的 template_code（RuleStages 的存取键），而统计端口查的是
	// 平台侧告警与标注的规则键 —— 编译产物是 "mechops_" + template_code
	// （rule_compile.go）：alert_incidents.rule / alert_rules.rule_key 都是这个
	// 前缀形态。不翻译直接传 template_code，统计端口按一个永不存在的键去查：
	// 中心覆盖永远数出 0（canary 被 needs_two_centers 误拦），误报率永远"无数据"
	// （过了中心门槛也永远进不了 canary）—— 47 r21 复验的 N1。
	alertKey := AlertRuleKeyForTemplate(ruleKey)
	if s.dep.FalsePositive != nil {
		rate, has, err := s.dep.FalsePositive.FalsePositiveRate(ctx, alertKey)
		if err != nil {
			return stats, err
		}
		stats.FalsePositiveRate, stats.FalsePositiveHasData = rate, has
	}
	if s.dep.NoiseBudget != nil {
		days, err := s.dep.NoiseBudget.BudgetExceededDays(ctx, alertKey)
		if err != nil {
			return stats, err
		}
		stats.BudgetExceededDays = days
	}
	centres, known, err := s.ruleCentreCoverage(ctx, alertKey, now.Add(-ShadowMinDuration), now)
	if err != nil {
		return stats, err
	}
	stats.CanarySites = centres
	stats.CentresUnknown = !known
	return stats, nil
}

// AlertRuleKeyForTemplate maps a rule template code onto the platform alert rule
// key carried by alert_incidents.rule and alert_rules.rule_key:
// "mechops_" + template_code (see rule_compile.go). Already-prefixed input is
// returned unchanged so callers may pass either spelling.
func AlertRuleKeyForTemplate(code string) string {
	if code == "" || strings.HasPrefix(code, "mechops_") {
		return code
	}
	return "mechops_" + code
}

// ruleCentreCoverage 数这条规则在多少个中心（dom）有影子数据。
//
// 数据源的两段（不新增表/端口方法，两句都用既有端口）：
//
//	① 中心清单  mechops_sites 的去重 dom（SiteRepo.AllSites）。不猜中心 ——
//	           "有几个中心"是台账事实，不是配置项。
//	② 有没有数据 该规则在每个中心的 incident 投影（AlertRepo.NoiseRows 带
//	           dom 过滤）。只用行数是否存在，不看条数：影子期"跑过"就算覆盖，
//	           条数是噪声治理的口径，不是覆盖的口径。
//
// 为什么按中心逐个查而不是一次查全部：NoiseRows 的返回结构里没有 dom 字段
// （NoiseRow 是 (rule, resource_type, section) 桶），要一次拿到"哪些中心有
// 数据"就得改端口结构体 —— 那是跨切片的契约变更，而中心的量级是个位数
// （一段高速 1~3 个中心），逐个查只是几次索引扫描。
//
// 端口未装配（Sites 或 Alerts 为 nil）时返回 known=false：**数不出来**与
// "数是 0" 是两件事（同"没有标注数据"与"误报率 0%"的区别），由调用方决定怎么
// 用 —— 见 StageStats.CentresUnknown：数不出来时这道门槛被跳过，而不是把每条
// 规则永久锁在 shadow 里。
func (s *Service) ruleCentreCoverage(ctx context.Context, ruleKey string, from, to time.Time) (int, bool, error) {
	if s.dep.Alerts == nil || s.dep.Sites == nil || ruleKey == "" {
		return 0, false, nil
	}
	sites, err := s.dep.Sites.AllSites(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	centres := make([]string, 0, len(sites))
	seen := map[string]bool{}
	for _, st := range sites {
		if st == nil || st.Dom == "" || seen[st.Dom] {
			continue
		}
		seen[st.Dom] = true
		centres = append(centres, st.Dom)
	}
	covered := 0
	for _, dom := range centres {
		rows, err := s.dep.Alerts.NoiseRows(ctx, from, to, []string{dom})
		if err != nil {
			return 0, false, err
		}
		for _, r := range rows {
			if r.RuleKey == ruleKey {
				covered++
				break
			}
		}
	}
	return covered, true, nil
}

// PromoteToShadow is the manual "confirm the candidate" step.
func (s *Service) PromoteToShadow(ctx context.Context, ruleKey, reason string, now time.Time) (*RuleStageTransition, error) {
	return s.manualMove(ctx, ruleKey, []string{StageCandidate}, StageShadow, reason, now)
}

// DemoteToShadow is the entry point T-20 calls when a rule blows the noise
// budget (and the same move T-19 uses for a canary that misreports too much).
func (s *Service) DemoteToShadow(ctx context.Context, ruleKey, reason string, now time.Time) (*RuleStageTransition, error) {
	if reason == "" {
		return nil, invalid("a demotion must carry a reason")
	}
	return s.manualMove(ctx, ruleKey, []string{StageActive, StageCanary}, StageShadow, reason, now)
}

// RetireRule moves one rule to the terminal state.
func (s *Service) RetireRule(ctx context.Context, ruleKey, reason string, now time.Time) (*RuleStageTransition, error) {
	if reason == "" {
		return nil, invalid("a retirement must carry a reason")
	}
	return s.manualMove(ctx, ruleKey, []string{StageCandidate, StageShadow, StageCanary, StageActive}, StageRetired, reason, now)
}

// manualMove applies one explicit transition after checking the source stage.
//
// 跳级与终态就是在这里被挡住的：每一步都声明"允许从哪些阶段来"，不在列表里
// 的一律拒绝（包括从 retired 出发的任何一次）。
func (s *Service) manualMove(ctx context.Context, ruleKey string, from []string, to, reason string, now time.Time) (*RuleStageTransition, error) {
	if err := s.requireGovernance(); err != nil {
		return nil, err
	}
	cur, err := s.dep.RuleStages.GetRuleStage(ctx, ruleKey)
	if err != nil {
		return nil, err
	}
	stage := NormalizeStage(cur.Stage)
	if stage == StageRetired {
		return nil, conflict("rule %s is retired; retired is a terminal state", ruleKey)
	}
	allowed := false
	for _, f := range from {
		if f == stage {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, conflict("rule %s is at %s and cannot move to %s", ruleKey, stage, to)
	}
	if err := s.dep.RuleStages.SetRuleStage(ctx, &RuleStageState{
		RuleKey: ruleKey, Stage: to, EnteredAt: now.UTC(), UpdatedAt: now.UTC(), Reason: reason,
	}); err != nil {
		return nil, err
	}
	return &RuleStageTransition{
		RuleKey: ruleKey, From: stage, To: to, Reason: reason,
		Detail: reason, At: now.UTC(), Manual: true,
	}, nil
}
