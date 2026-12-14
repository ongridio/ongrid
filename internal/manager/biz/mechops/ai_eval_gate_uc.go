package mechops

// ---------------------------------------------------------------------------
// T-48 AI 评测台、金标集与证据卡（用例层）
//
// 本文件是 T-48 的**全部新逻辑**：金标集资产（§1）、跑批与证据卡（§2）、
// 阶段闸门与一键回退（§3）。
//
// ## 为什么 T-48 不在 ai_eval_uc.go 里写（这不是风格问题）
//
// T-46/T-47 的 QA 有两条**源码字符串断言**读 `ai_eval_uc.go` 与
// `handler_ai_eval.go` 的原文：
//
//	qa_s3d_diag_independent_test.go  TestQAS3DShadowStageIsTheOnlyStage
//	    —— 禁 "UpdateAnomalyModel" / "RetireModel" / "PromoteModel" /
//	       "UpdateColumn" / ".Update(" / ".Delete(" / ".Save(" 与
//	       "AnomalyStageCanary" / "AnomalyStageActive" / "StageCanary" /
//	       "StageActive"；且每一处 `Stage:` 赋值必须含 `model.Stage`
//	qa_s3d_ai_eval_routes_test.go    TestQAS3DHandlerHasNoWriteOrAuditAction
//	    —— 禁 "audit" / "Audit" / "http.MethodPost" / "Upsert" / "Insert"
//
// 所以 T-48 的代码**全部新文件**（本文件 + handler_ai_eval_gate.go），
// `ai_eval_uc.go` 只加两个响应字段（Degraded / DegradeReason），
// `handler_ai_eval.go` 一字不动。往 ai_eval_uc.go 里写一个 `StageCanary` 就会
// 打红那条断言 —— 而那条断言守的是"影子期只能交付影子通道"。
//
// ## 判定的三条纪律
//
//  1. **门禁是硬门禁，不是提示**：不满足就 409 `mechops.evidence_card_required`
//     （**不是 403** —— A 有权限，是状态不满足），且 `stage` 一个字都不改。
//  2. **回退不需要许可**：rollback / demote 不查证据卡（"出了事怎么退"不能
//     卡在证据上），`retired` 是终态（409，且**不计入**回退成功率的分母）。
//  3. **判定的读数一律整数 bp**，`float64` 不参与任何判定（ai_eval_uc.go 的
//     第 1 条纪律）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 二、错误类型（biz 层硬门禁的载体）
// ---------------------------------------------------------------------------

// 四个哨兵。它们**都**同时命中一个 409 / 400 的通用哨兵（errors.Is），所以
// 没有任何调用方会因为只判 errs.ErrConflict 而漏掉分支。
var (
	// ErrEvidenceCardRequired 没有可用的证据卡 / 卡不匹配 / 卡过期 / 金标不全。
	ErrEvidenceCardRequired = errors.New("mechops.evidence_card_required")
	// ErrModelStageTerminal 起点是 retired（终态，任何量都挪不动）。
	ErrModelStageTerminal = errors.New("mechops.stage_terminal")
	// ErrModelStageTransition 非法迁移（跳级、终点不对、动作与阶段不匹配）。
	ErrModelStageTransition = errors.New("mechops.stage_transition_invalid")
	// ErrCanarySitesTooMany 灰度中心数超过 CanaryMaxSites。
	ErrCanarySitesTooMany = errors.New("mechops.canary_sites_too_many")
)

// EvidenceCardDetail 是 409 响应的 details 段。
//
// 必须回答"发生了什么 + 下一步能做什么"（R-C-3 的既有裁定：只报错不给下一步
// 不算通过）。`block_reason` 是稳定 token（可枚举、可按它做脚本），`next_step`
// 是一句人话。
type EvidenceCardDetail struct {
	BlockReason string `json:"block_reason"`
	NextStep    string `json:"next_step"`
	Detail      string `json:"detail"`
	ModelCode   string `json:"model_code"`
}

// EvidenceCardRequiredError 是"证据卡不满足 → 不让上线"的 409。
//
// **不是 403**：调用方明明持 `mechops:governance:write`（A），403 会让他去
// 求权限、找管理员，而真正的问题是**状态不满足**（同 dispatch 的跨中心 409、
// governance_uc.go:392 的 conflict("rule is at X and cannot move to Y")）。
type EvidenceCardRequiredError struct {
	ModelCode   string
	BlockReason string
	Detail      string
	NextStep    string
}

// Error 的文案是契约：说清"卡在哪"与"接着做什么"。
func (e *EvidenceCardRequiredError) Error() string {
	return fmt.Sprintf("%s: 模型 %s 不能上线（block_reason=%s）：%s。下一步：%s",
		ErrEvidenceCardRequired.Error(), e.ModelCode, e.BlockReason, e.Detail, e.NextStep)
}

// Is 同时命中专属哨兵与 errs.ErrConflict（409 兜底）。
func (e *EvidenceCardRequiredError) Is(target error) bool {
	return target == ErrEvidenceCardRequired || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 details 段。
func (e *EvidenceCardRequiredError) ErrorDetail() any {
	return EvidenceCardDetail{
		BlockReason: e.BlockReason, NextStep: e.NextStep,
		Detail: e.Detail, ModelCode: e.ModelCode,
	}
}

// StageTerminalDetail 是 retired 终态 409 的 details。
type StageTerminalDetail struct {
	ModelCode string `json:"model_code"`
	Stage     string `json:"stage"`
	NextStep  string `json:"next_step"`
}

// StageTerminalError 是"起点是 retired"的 409。
type StageTerminalError struct {
	ModelCode string
	Stage     string
}

func (e *StageTerminalError) Error() string {
	return fmt.Sprintf("%s: 模型 %s 已退场（retired 是终态），任何迁移都不成立。"+
		"若要让这个算法重新上线，请新建一条模型行并重新攒影子", ErrModelStageTerminal.Error(), e.ModelCode)
}

func (e *StageTerminalError) Is(target error) bool {
	return target == ErrModelStageTerminal || target == errs.ErrConflict
}

func (e *StageTerminalError) ErrorDetail() any {
	return StageTerminalDetail{
		ModelCode: e.ModelCode, Stage: e.Stage,
		NextStep: "retired 是终态：不要再对它发 stage 迁移",
	}
}

// StageTransitionDetail 是非法迁移 409 的 details。
type StageTransitionDetail struct {
	ModelCode string   `json:"model_code"`
	Action    string   `json:"action"`
	From      string   `json:"from"`
	To        string   `json:"to"`
	Allowed   []string `json:"allowed_from"`
	Reason    string   `json:"reason"`
	Detail    string   `json:"detail"`
}

// StageTransitionError 是"这一步走不通"的 409。
type StageTransitionError struct {
	ModelCode string
	Action    string
	From      string
	To        string
	Allowed   []string
	Reason    string
	Detail    string
}

func (e *StageTransitionError) Error() string {
	return fmt.Sprintf("%s: 模型 %s 在 %s 阶段不能执行 %s（目标 %s）：%s",
		ErrModelStageTransition.Error(), e.ModelCode, e.From, e.Action, e.To, e.Detail)
}

func (e *StageTransitionError) Is(target error) bool {
	return target == ErrModelStageTransition || target == errs.ErrConflict
}

func (e *StageTransitionError) ErrorDetail() any {
	return StageTransitionDetail{
		ModelCode: e.ModelCode, Action: e.Action, From: e.From, To: e.To,
		Allowed: e.Allowed, Reason: e.Reason, Detail: e.Detail,
	}
}

// CanarySitesDetail 是 400 的 details（带 field，前端据此指到那个输入框）。
type CanarySitesDetail struct {
	Field       string   `json:"field"`
	CanarySites []string `json:"canary_sites"`
	Max         int      `json:"max"`
	Detail      string   `json:"detail"`
}

// CanarySitesError 是"灰度中心太多"的 400。
//
// 400 而不是 409：请求内容错了（能改的是**请求**：砍到 ≤ CanaryMaxSites）。
type CanarySitesError struct {
	CanarySites []string
	Max         int
}

func (e *CanarySitesError) Error() string {
	return fmt.Sprintf("%s: canary_sites 有 %d 个中心，上限 %d（≤2 个中心是灰度的定义）",
		ErrCanarySitesTooMany.Error(), len(e.CanarySites), e.Max)
}

func (e *CanarySitesError) Is(target error) bool {
	return target == ErrCanarySitesTooMany || target == errs.ErrInvalid
}

func (e *CanarySitesError) ErrorDetail() any {
	return CanarySitesDetail{
		Field: "canary_sites", CanarySites: e.CanarySites, Max: e.Max,
		Detail: "灰度最多两个中心；要全量请走 promote（先过证据卡门禁）",
	}
}

// ---------------------------------------------------------------------------
// 三、降级（degraded）—— 三条路径共用一个判据
// ---------------------------------------------------------------------------

// modelDegraded 是 `degraded` 的判定（唯一出处：mechops.DegradedOf）。
//
// `degraded = !(stage == "active" && enabled)`。今天两条模型的 stage 都是
// shadow ⇒ 恒为 true。**这是事实，不是 bug** —— 今天的 AI 结论一条都没有生效，
// 报表必须显式说出来（产品设计 §7.2 的「degraded=true 显式标注」）。
func modelDegraded(model *mechops.AnomalyModel) bool {
	if model == nil {
		return true
	}
	deg, _ := mechops.DegradedOf(model.Stage, model.Enabled)
	return deg
}

// modelDegradeReason 是降级原因的稳定 token（与 modelDegraded 同一处判据）。
func modelDegradeReason(model *mechops.AnomalyModel) string {
	if model == nil {
		return mechops.DegradeReasonModelMissing
	}
	_, reason := mechops.DegradedOf(model.Stage, model.Enabled)
	return reason
}

// ---------------------------------------------------------------------------
// 四、闸门判定（纯函数，与 governance_uc.go 的 NextStage 同形不同源）
// ---------------------------------------------------------------------------

// aiModelStageVerdict 是"这条 AI 模型能不能往前走"的**唯一**判定。
//
// 与 NextStage 同形（先看终态 → 再看当前阶段 → 按"时间闸 → 数据闸 → 质量闸"
// 的顺序裁决 → 返回 StageVerdict），**两处不同**（都是本线的事实）：
//
//  1. 质量闸是**证据卡**，不是 float64 误报率。本线所有读数都是整数 bp
//     （ai_eval_uc.go:24「float64 不参与任何判定」），把"有没有卡"伪装成一个
//     误报率会让门槛既能被"0%"骗过、又不查卡。
//  2. "没有数据"的形态是 `EvidenceCardPresent=false` 而不是
//     `FalsePositiveHasData=false`。语义相同：**宁可卡住，也不放没验证过的
//     东西出去**。
//
// 判定顺序写死（防止"先判质量再判时间"这种会漏掉等待原因的排法）：
//
//	retired                        → terminal_state（终态）
//	shadow   : 时间闸 → 数据闸 → 证据卡四闸 → ready_to_canary / Next=canary
//	canary   : 时间闸(28d) → 中心数闸 → 证据卡四闸 → ready_to_active / Next=active
//	active   : stay
//	candidate: manual_promotion_required（时间不会替人做决定）
//
// 纯函数：不调 time.Now()、不查库。`now` 由调用方给（两次判定用同一个时刻，
// 否则"时间闸"在两次调用之间会漂）。
func aiModelStageVerdict(stage string, enteredAt time.Time, stats mechops.StageGateStats, now time.Time) StageVerdict {
	if stage == StageRetired {
		return StageVerdict{Reason: StageReasonTerminal, Detail: "retired 是终态，任何量都挪不动它"}
	}
	if enteredAt.IsZero() {
		// 没有进入时刻 → 不推进：宁可等一次人工确认，也不要凭空值算出"已满两周"。
		return StageVerdict{
			Reason: StageReasonWaitShadow,
			Detail: "stage_entered_at 缺失：无法证明影子窗口已满，按未满处理",
		}
	}
	elapsed := now.Sub(enteredAt)

	switch stage {
	case StageCandidate:
		return StageVerdict{
			Reason: StageReasonManualPromotion,
			Detail: "candidate 进影子只能人工确认（时间不会替人做决定）",
		}

	case StageShadow:
		if elapsed < ShadowMinDuration {
			return StageVerdict{
				Reason: StageReasonWaitShadow,
				Detail: fmt.Sprintf("影子还要跑 %d 天（满 %d 天才能看证据）",
					int((ShadowMinDuration-elapsed).Hours()/24)+1, aiEvalShadowMinDays),
			}
		}
		if stats.DaysWithData < 1 {
			// 安静不是证明：一条观测行都没有 = 这段影子什么都没证明。
			return StageVerdict{
				Reason: mechops.GateReasonNoSamples,
				Detail: "影子窗口内没有任何观测行：没有数据不等于零问题",
			}
		}
		if reason, detail, ok := evidenceGate(stats); !ok {
			return StageVerdict{Reason: reason, Detail: detail}
		}
		return StageVerdict{
			Next: StageCanary, Reason: mechops.GateReasonReadyToCanary,
			Detail: "影子窗口满 + 证据卡四闸全过 ⇒ 可以进灰度（≤2 个中心）",
		}

	case StageCanary:
		if elapsed < CanaryMinDuration {
			return StageVerdict{
				Reason: StageReasonWaitCanary,
				Detail: fmt.Sprintf("灰度还要跑 %d 天（满 %d 天才能全量）",
					int((CanaryMinDuration-elapsed).Hours()/24)+1, int(CanaryMinDuration.Hours()/24)),
			}
		}
		if stats.CanarySites > CanaryMaxSites {
			return StageVerdict{
				Reason: mechops.GateReasonCanarySitesExceeded,
				Detail: fmt.Sprintf("灰度中心 %d 个 > 上限 %d", stats.CanarySites, CanaryMaxSites),
			}
		}
		if reason, detail, ok := evidenceGate(stats); !ok {
			return StageVerdict{Reason: reason, Detail: detail}
		}
		return StageVerdict{
			Next: StageActive, Reason: mechops.GateReasonReadyToActive,
			Detail: "灰度窗口满 + 证据卡四闸全过 ⇒ 可以全量",
		}

	case StageActive:
		return StageVerdict{Reason: StageReasonStay, Detail: "已全量：AI 结论生效中"}
	}

	// 闭集外的阶段（库里被手改成了一个没人认得的值）：留在原地，绝不放行。
	return StageVerdict{Reason: StageReasonStay, Detail: "未知阶段 " + stage + "：不推进"}
}

// evidenceGate 是**证据卡四闸**的唯一判据（三处调用同一个实现）。
//
//	Present   存在至少一张 eval_case 行（本模型）
//	Fresh     model_version + params_hash 与当前匹配（改参数 = 作废旧卡）
//	Unexpired now < review_due_at（严格小于：到期日当天 00:00 之后即过期）
//	Golden    golden[] 全 pass 且三份 facet 都在（缺一份 = 不通过）
//	AllPass   card_verdict == pass（**读 payload，不读结果表那一列**）
//
// 顺序不能换：先报"没有卡"，再报"卡过期了"，最后才报"卡里数不够" —— 这是
// 从最粗到最细的诊断顺序，反过来会让人先去翻一张根本不存在的卡。
func evidenceGate(stats mechops.StageGateStats) (reason, detail string, ok bool) {
	switch {
	case !stats.EvidenceCardPresent:
		return mechops.GateReasonNoEvidenceCard,
			"还没有证据卡：POST /ai-eval/models/{code}/evidence-cards 出一张（要先录金标集）", false
	case !stats.EvidenceCardFresh:
		return mechops.GateReasonCardStale,
			"证据卡与当前 model_version / params_hash 不匹配（改参数 = 作废旧卡）", false
	case !stats.EvidenceCardUnexpired:
		return mechops.GateReasonCardExpired,
			"证据卡已过 review_due_at：重新出一张卡（附新的到期复核日）", false
	case !stats.GoldenComplete:
		return mechops.GateReasonGoldenIncomplete,
			"卡上的三份金标集没有全 pass（500 告警 / 200 根因 / 300 知识问答）", false
	case !stats.EvidenceCardAllPass:
		return mechops.GateReasonCardUnverified,
			"这张卡自己的判定不是 pass（见 payload.card_verdict）", false
	}
	return "", "", true
}

// isEvidenceGateReason 报告一个 reason 是不是"证据卡/F 金标"这一族。
//
// 用途：promote 被拦时，这一族走 409 `mechops.evidence_card_required`
// （details 带 block_reason）；其他原因（影子窗口未满 / 已全量 / 候选需人工）
// 走 409 `mechops.stage_transition_invalid`。两族不混：把"时间没到"报成
// "没有证据卡"会让人去补一张卡，而补了也没用。
func isEvidenceGateReason(reason string) bool {
	switch reason {
	case mechops.GateReasonNoEvidenceCard, mechops.GateReasonCardStale,
		mechops.GateReasonCardExpired, mechops.GateReasonGoldenIncomplete,
		mechops.GateReasonCardUnverified:
		return true
	}
	return false
}

// evidenceGateNextStep 把 block_reason 翻成一句可执行的话。
func evidenceGateNextStep(reason string) string {
	switch reason {
	case mechops.GateReasonNoEvidenceCard:
		return "先录金标集（POST /ai-eval/golden-cases），再出证据卡（POST /ai-eval/models/{code}/evidence-cards），然后重新 promote"
	case mechops.GateReasonCardStale:
		return "参数或版本变了：用当前 model_version / params_hash 重新出一张证据卡"
	case mechops.GateReasonCardExpired:
		return "重新出一张证据卡并填新的 review_due_at"
	case mechops.GateReasonGoldenIncomplete:
		return "把三份金标集补到 500（告警）/ 200（根因）/ 300（知识问答）后重新出卡"
	case mechops.GateReasonCardUnverified:
		return "卡的判定不是 pass：看 card_verdict_reason，改参数或补数据后重新出卡"
	}
	return "看 block_reason"
}

// ---------------------------------------------------------------------------
// 五、金标集资产（§1）
// ---------------------------------------------------------------------------

// GoldenCasesQuery 是 GET /ai-eval/golden-cases 的入参。
type GoldenCasesQuery struct {
	// Facet 空 = 三份都出。
	Facet string
}

// GoldenCases 读三份金标集的**实测规模**。
//
// "实测"三个字是重点：三个数分别来自 `CountAlertLabels` /
// `CountEvalCases('rootcause')` / `CountUnattributedEvalCases('eval')` —— 不是
// 入参回显、不是常量。空库必须给 unverified/no_golden_set（**一个 pass 都不许
// 有**）：只有"够"和"不够"两种状态的东西，"还没有"不能被读成"通过"。
func (s *Service) GoldenCases(ctx context.Context, sc Scope, q GoldenCasesQuery) (*mechops.GoldenScaleView, error) {
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	if q.Facet != "" && !mechops.IsGoldenFacet(q.Facet) {
		return nil, invalid("facet %q 不在闭集里（%s）",
			q.Facet, strings.Join(mechops.GoldenFacetNames(), " / "))
	}
	facets, err := s.goldenScales(ctx)
	if err != nil {
		return nil, err
	}
	out := &mechops.GoldenScaleView{Facets: make([]mechops.GoldenScale, 0, len(facets))}
	for _, f := range facets {
		if q.Facet != "" && f.Facet != q.Facet {
			continue
		}
		out.Facets = append(out.Facets, f)
		out.Total += f.Actual
	}
	return out, nil
}

// goldenScales 数三份金标集（顺序固定 = facet 闭集的顺序）。
func (s *Service) goldenScales(ctx context.Context) ([]mechops.GoldenScale, error) {
	specs := mechops.GoldenFacetSpecs()
	out := make([]mechops.GoldenScale, 0, len(specs))
	for _, spec := range specs {
		actual, err := s.goldenActual(ctx, spec)
		if err != nil {
			return nil, err
		}
		scale := mechops.GoldenScaleOf(spec, actual)
		if spec.Facet == mechops.GoldenFacetAlertLabels && s.dep.Labels == nil {
			// 标注端口没装配：读数按 0（不是按 pass 交付）。
			scale.Note += "；标注端口未装配，本读数按 0 计（绝不按 pass 交付）"
		}
		out = append(out, scale)
	}
	return out, nil
}

// goldenActual 数一份金标集的实测条数。
func (s *Service) goldenActual(ctx context.Context, spec mechops.GoldenFacetSpec) (int, error) {
	switch spec.Facet {
	case mechops.GoldenFacetAlertLabels:
		if s.dep.Labels == nil {
			return 0, nil
		}
		// 全量（零值窗口）：评测台要的是"攒到今天一共多少条"。
		return s.dep.Labels.CountAlertLabels(ctx, time.Time{}, time.Time{})
	case mechops.GoldenFacetRootCauseCases:
		return s.dep.AIEval.CountEvalCases(ctx, mechops.AnomalyKindRootCause)
	case mechops.GoldenFacetKnowledgeQA:
		return s.dep.AIEval.CountUnattributedEvalCases(ctx, mechops.AnomalySubjectEval)
	}
	return 0, invalid("facet %q 不在闭集里", spec.Facet)
}

// GoldenImportInput 是 POST /ai-eval/golden-cases 的请求体。
type GoldenImportInput struct {
	Facet string                     `json:"facet"`
	Items []mechops.GoldenImportItem `json:"items"`
}

// goldenCasePayload 是 `subject_type='eval'` 那一行的 payload_json 形状。
//
// 前五个键是 T-47 的 `goldenCasesOf` 要读的（它 unmarshal 成
// evalCase{case_id, incident_id, resource_id, fault_code, scoring_version}），
// 多出来的键**会被忽略** ⇒ 加字段不会破 T-47 的解析（这是"只加不改"的具体形态）。
type goldenCasePayload struct {
	CaseID         uint64 `json:"case_id"`
	IncidentID     uint64 `json:"incident_id"`
	ResourceID     uint64 `json:"resource_id"`
	FaultCode      string `json:"fault_code"`
	ScoringVersion string `json:"scoring_version"`
	// 以下为 T-48 追加（T-47 不会读它们）。
	Facet         string    `json:"facet"`
	EntryCode     string    `json:"entry_code"`
	Question      string    `json:"question"`
	ExpectRefusal bool      `json:"expect_refusal"`
	ImportedAt    time.Time `json:"imported_at"`
	ImportedBy    string    `json:"imported_by"`
}

// ImportGoldenCases 批量录入 200 条根因案例（幂等）。
//
// 幂等的形状：**同 `case_id` 重复 → `skipped`，不报错**。撞键走
// `ON CONFLICT DO NOTHING`（InsertAnomalyResults）而不是 409 —— 重放一批金标
// 是运维的日常动作，把它变成错误会让人不敢重跑。
//
// `alert_labels` 面**不接受录入**：那 500 条的产出方式是值班员关单时答三问
// （T-21 已交付的闭环）。给它开一个"直接灌 500 条"的入口等于让门槛可以被凑数。
func (s *Service) ImportGoldenCases(ctx context.Context, sc Scope, in GoldenImportInput) (*mechops.GoldenImportResult, error) {
	now := time.Now()
	out := &mechops.GoldenImportResult{}
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	spec, ok := mechops.GoldenFacetSpecOf(strings.TrimSpace(in.Facet))
	if !ok {
		return nil, invalid("facet %q 不在闭集里（%s）",
			in.Facet, strings.Join(mechops.GoldenFacetNames(), " / "))
	}
	if !spec.Importable {
		return nil, invalid("facet %q 不接受录入：%s", spec.Facet, spec.Note)
	}
	out.Facet = spec.Facet
	if len(in.Items) == 0 {
		return nil, invalid("items 不能为空")
	}
	if len(in.Items) > mechops.GoldenImportMaxBatch {
		return nil, invalid("items 最多 %d 条/次（本次 %d 条）：分批推",
			mechops.GoldenImportMaxBatch, len(in.Items))
	}

	// 落点：根因案例挂在 rootcause 模型上；知识问答挂在 model_id=0（无模型归属）。
	var (
		modelID      uint64
		modelVersion int
		kind         = mechops.AnomalyKindRootCause
	)
	if spec.Facet == mechops.GoldenFacetRootCauseCases {
		model, merr := s.gateModel(ctx, mechops.AnomalyModelCodeRootCauseQuality)
		if merr != nil {
			return nil, merr
		}
		modelID, modelVersion = model.ID, model.ModelVersion
	}

	existingRows, err := s.dep.AIEval.ListAnomalyResultsByModel(
		ctx, modelID, mechops.AnomalySubjectEval, AnomalyResultListLimit)
	if err != nil {
		return nil, err
	}
	existingByCase := map[uint64]bool{}
	existingBySeq := map[uint64]bool{}
	var maxSeq uint64
	for _, row := range existingRows {
		if row.SubjectID > maxSeq {
			maxSeq = row.SubjectID
		}
		existingBySeq[row.SubjectID] = true
		if p, ok := parseGoldenCasePayload(row.PayloadJSON); ok {
			existingByCase[p.CaseID] = true
		}
	}
	nextSeq := maxSeq + 1
	importedBy := strings.TrimSpace(sc.UserName)

	rows := make([]mechops.AnomalyResult, 0, len(in.Items))
	for i, item := range in.Items {
		if f := strings.TrimSpace(item.Facet); f != "" && f != spec.Facet {
			return nil, invalid("items[%d].facet = %q 与顶层 facet %q 不一致", i, f, spec.Facet)
		}
		payload, perr := validateGoldenItem(spec.Facet, item, i)
		if perr != nil {
			return nil, perr
		}
		// 幂等：同 case_id 已在库里 → skipped（不写第二行、不报错）。
		if item.CaseID != 0 && existingByCase[item.CaseID] {
			out.Duplicates++
			out.Skipped++
			continue
		}
		seq := item.CaseID
		if seq == 0 {
			for existingBySeq[nextSeq] || existingByCase[nextSeq] {
				nextSeq++
			}
			seq = nextSeq
			nextSeq++
		} else if existingBySeq[seq] {
			// 业务号与既有行的序号撞了：那说明这批金标已经录过（或序号被别人占了）。
			out.Duplicates++
			out.Skipped++
			continue
		}
		payload.CaseID = seq
		payload.Facet = spec.Facet
		payload.ImportedAt = now.UTC()
		payload.ImportedBy = importedBy
		rows = append(rows, s.goldenRow(modelID, modelVersion, kind, seq, payload, now))
		existingByCase[payload.CaseID] = true
		existingBySeq[seq] = true
		if seq+1 > nextSeq {
			nextSeq = seq + 1
		}
	}

	written, err := s.dep.AIEval.InsertAnomalyResults(ctx, rows)
	if err != nil {
		return nil, err
	}
	out.Written = written
	out.NextSeq = nextSeq
	return out, nil
}

// goldenRow 把一条金标折成 `subject_type='eval'` 的结果行。
//
// `verdict = unverified` + `verdict_reason = no_samples` + `score = NULL` 是
// **如实**的三态：金标条目不是一次计算的结论，它没有可评样本。8 个 reason
// token 里 `no_samples` 是唯一如实的那个 —— 读的人**不该**把它读成"评测不达标"：
// 评测结论在卡的 `payload.card_verdict` 里，不在这一行。
func (s *Service) goldenRow(modelID uint64, modelVersion int, kind string, seq uint64, payload goldenCasePayload, now time.Time) mechops.AnomalyResult {
	return buildResult(anomalyResultInput{
		ModelID:      modelID,
		ModelVersion: modelVersion,
		Kind:         kind,
		SubjectType:  mechops.AnomalySubjectEval,
		SubjectID:    seq,
		Num:          0,
		Den:          0,
		Blocked:      mechops.VerdictReasonNoSamples,
		Payload:      payload,
		RanAt:        now.UTC(),
	})
}

// validateGoldenItem 校验一条金标项的必填项与版本。
//
// `scoring_version` 不认识就 400（**不猜、不默认用最新**）：金标集按版本分批，
// 混算出来的命中率不是任何一批的成绩。
func validateGoldenItem(facet string, item mechops.GoldenImportItem, idx int) (goldenCasePayload, error) {
	var p goldenCasePayload
	if item.IncidentID == 0 {
		return p, invalid("items[%d].incident_id 必填（金标必须锚在一条发生过的告警上）", idx)
	}
	if item.ResourceID == 0 {
		return p, invalid("items[%d].resource_id 必填（标准答案是根因所在资源）", idx)
	}
	p.IncidentID = item.IncidentID
	p.ResourceID = item.ResourceID
	p.FaultCode = strings.TrimSpace(item.FaultCode)
	p.EntryCode = strings.TrimSpace(item.EntryCode)
	p.Question = strings.TrimSpace(item.Question)
	p.ExpectRefusal = item.ExpectRefusal
	version := strings.TrimSpace(item.ScoringVersion)
	switch facet {
	case mechops.GoldenFacetRootCauseCases:
		if version != RootCauseScoringVersion {
			return p, invalid("items[%d].scoring_version = %q，只认 %q（不同批不得混算）",
				idx, item.ScoringVersion, RootCauseScoringVersion)
		}
		p.ScoringVersion = version
	case mechops.GoldenFacetKnowledgeQA:
		if version != "" && version != mechops.KnowledgeQAScoringVersion {
			return p, invalid("items[%d].scoring_version = %q，只认 %q",
				idx, item.ScoringVersion, mechops.KnowledgeQAScoringVersion)
		}
		if p.EntryCode == "" && !p.ExpectRefusal {
			return p, invalid("items[%d].entry_code 必填（知识问答金标要指向一个期望被引用的条目；"+
				"expect_refusal=true 的拒答样本可以不填）", idx)
		}
		if p.Question == "" {
			return p, invalid("items[%d].question 必填（没有问题的问答金标无法复算）", idx)
		}
		p.ScoringVersion = mechops.KnowledgeQAScoringVersion
	default:
		return p, invalid("facet %q 不接受录入", facet)
	}
	return p, nil
}

// parseGoldenCasePayload 解一条 eval 行的 payload；坏 JSON 返回 ok=false（不猜）。
func parseGoldenCasePayload(raw string) (goldenCasePayload, bool) {
	var p goldenCasePayload
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return p, false
	}
	if err := json.Unmarshal([]byte(trimmed), &p); err != nil {
		return p, false
	}
	return p, true
}

// ImportKnowledgeEvalCase 从一条知识条目跳评测，录一条问答金标（单条）。
//
// 挂在知识条目上的理由：问答金标天然带 `entry_code`（"这条应该被引用的知识"），
// 校验条目存在且 `status=published` 是**它自己的形状**给出来的约束 —— 指向一条
// 草稿或已归档条目的问答金标，是一个永远不会被检索到的期望。
//
// 幂等：同一条目 + 同一个问题重复录 → 返回既有那条（`idempotent=true`），
// **不写第二行**。
func (s *Service) ImportKnowledgeEvalCase(ctx context.Context, sc Scope, entryCode, question string, expectRefusal bool) (*mechops.KnowledgeEvalCaseResult, error) {
	now := time.Now()
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	if err := s.requireKnowledge(); err != nil {
		return nil, err
	}
	code := strings.TrimSpace(entryCode)
	entry, err := s.dep.KnowledgeRepo.GetEntryByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, notFound("knowledge entry " + code)
	}
	if entry.Status != mechops.KnowledgeStatusPublished {
		// 复用既有 409（details 带 status）：同一件事——"这个状态不能做这个动作"。
		return nil, &NotPublishedError{EntryCode: code, Status: entry.Status}
	}
	q := strings.TrimSpace(question)
	if q == "" {
		return nil, invalid("question 必填")
	}

	// model_id = 0：300 条知识问答是**无模型归属的金标资产**（见 model 文件头第 3 条）。
	const modelID uint64 = 0
	existingRows, lerr := s.dep.AIEval.ListAnomalyResultsByModel(
		ctx, modelID, mechops.AnomalySubjectEval, AnomalyResultListLimit)
	if lerr != nil {
		return nil, lerr
	}
	var maxSeq uint64
	for _, row := range existingRows {
		if row.SubjectID > maxSeq {
			maxSeq = row.SubjectID
		}
		if p, ok := parseGoldenCasePayload(row.PayloadJSON); ok {
			if p.EntryCode == code && p.Question == q && p.Facet == mechops.GoldenFacetKnowledgeQA {
				return &mechops.KnowledgeEvalCaseResult{
					CaseID: p.CaseID, EntryCode: code, Seq: row.SubjectID,
					Facet: mechops.GoldenFacetKnowledgeQA, Written: 0, Idempotent: true,
				}, nil
			}
		}
	}
	seq := maxSeq + 1
	payload := goldenCasePayload{
		CaseID: seq, IncidentID: 0, ResourceID: 0,
		FaultCode: strings.TrimSpace(entry.FaultCode), EntryCode: code,
		ScoringVersion: mechops.KnowledgeQAScoringVersion,
		Facet:          mechops.GoldenFacetKnowledgeQA,
		Question:       q, ExpectRefusal: expectRefusal,
		ImportedAt: now.UTC(), ImportedBy: strings.TrimSpace(sc.UserName),
	}
	written, ierr := s.dep.AIEval.InsertAnomalyResults(ctx, []mechops.AnomalyResult{
		s.goldenRow(modelID, 0, mechops.AnomalyKindRootCause, seq, payload, now),
	})
	if ierr != nil {
		return nil, ierr
	}
	return &mechops.KnowledgeEvalCaseResult{
		CaseID: seq, EntryCode: code, Seq: seq,
		Facet: mechops.GoldenFacetKnowledgeQA, Written: written, Idempotent: false,
	}, nil
}

// ---------------------------------------------------------------------------
// 六、跑批与证据卡（§2）
// ---------------------------------------------------------------------------

// EvidenceCardInput 是 POST evidence-cards 的请求体。
type EvidenceCardInput struct {
	Owner          string    `json:"owner"`
	ReviewDueAt    time.Time `json:"review_due_at"`
	CanarySites    []string  `json:"canary_sites"`
	RollbackRecipe string    `json:"rollback_recipe"`
	BaselineNote   string    `json:"baseline_note"`
	Note           string    `json:"note"`
}

// EvidenceCardQuery 是 GET evidence-cards 的入参。
type EvidenceCardQuery struct {
	Limit       int
	CurrentOnly bool
}

// IssueEvidenceCard 跑一批金标 + 出（或复用）一张证据卡。
//
// 六步（顺序即正确性）：
//
//	① 校验卡面（owner / review_due_at / canary_sites / rollback_recipe 四道）
//	② 数三份金标集的实测规模（golden[]）
//	③ 读本模型的金标案例 → golden_digest（"同一份金标"的机读凭证）
//	④ 跑批（≤ EvidenceCardMaxSamples 条）→ case_readings + 主指标
//	⑤ 指纹 = sha256(model_code|version|params_hash|golden_digest|readings|card_face)
//	⑥ 撞指纹 ⇒ **不写第二行** ⇒ 返回同一张卡（idempotent:true）
//
// 第 ⑥ 步是"指标可复现"的机读化：同一份金标 + 同一份参数 + 同一份卡面重跑，
// 撞唯一键 ⇒ 没有第二张卡。算法不确定会表现成"多出一张卡"，而那是可见的。
func (s *Service) IssueEvidenceCard(ctx context.Context, sc Scope, code string, in EvidenceCardInput) (*mechops.EvidenceCardIssueResult, error) {
	now := time.Now()
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	model, err := s.gateModel(ctx, code)
	if err != nil {
		return nil, err
	}

	// ---- ① 卡面四道 ----
	owner := strings.TrimSpace(in.Owner)
	if owner == "" {
		owner = strings.TrimSpace(sc.UserName)
	}
	if owner == "" {
		return nil, invalidField("owner", "owner 必填：一张卡必须能回答「谁对这次上线负责」")
	}
	due := in.ReviewDueAt
	if due.IsZero() {
		return nil, invalidField("review_due_at",
			fmt.Sprintf("review_due_at 必填（RFC3339，且必须在未来）。建议填 %s",
				now.Add(mechops.EvidenceCardDefaultDue).UTC().Format(time.RFC3339)))
	}
	due = due.UTC()
	if !due.After(now) {
		return nil, invalidField("review_due_at",
			fmt.Sprintf("review_due_at 必须晚于当前时刻（现在是 %s）", now.UTC().Format(time.RFC3339)))
	}
	sites := normalizeSites(in.CanarySites)
	if len(sites) > CanaryMaxSites {
		return nil, &CanarySitesError{CanarySites: sites, Max: CanaryMaxSites}
	}
	recipe := strings.TrimSpace(in.RollbackRecipe)
	if recipe == "" {
		// 空配方 = 一张"出了事不知道怎么退"的卡。拒收。
		return nil, invalidField("rollback_recipe",
			"rollback_recipe 必填：一张写不出怎么退的卡不能作为上线的依据")
	}

	// ---- ② 金标规模 ----
	golden, err := s.goldenScales(ctx)
	if err != nil {
		return nil, err
	}

	// ---- ③ 金标案例与摘要 ----
	evalRows, err := s.dep.AIEval.ListAnomalyResultsByModel(
		ctx, model.ID, mechops.AnomalySubjectEval, AnomalyResultListLimit)
	if err != nil {
		return nil, err
	}
	cases := goldenCasesOf(evalRows)
	digest := goldenDigestOfCases(cases)

	// ---- ④ 跑批 ----
	var (
		readings  []mechops.CaseReading
		hits      int
		evaluated int
		truncated bool
		scoreBP   *int
		cardRes   cardJudge
		baseline  mechops.CardBaseline
	)
	switch model.Kind {
	case mechops.AnomalyKindMerge:
		batch, jerr := s.mergeCardReadings(ctx, now)
		if jerr != nil {
			return nil, jerr
		}
		hits, evaluated, truncated = batch.hits, batch.cases, batch.truncated
		scoreBP, cardRes = batch.scoreBP, batch.judge
		baseline = batch.baseline
	case mechops.AnomalyKindRootCause:
		batch := s.rootCauseCardReadings(ctx, cases)
		readings, hits, evaluated, truncated = batch.readings, batch.hits, batch.cases, batch.truncated
		scoreBP, cardRes = batch.scoreBP, batch.judge
		baseline = mechops.CardBaseline{
			Note: "上线前基线：规则/关键词检索（T-47 的 golden_set 口径）。" +
				"基线只披露、不参与判定——用它判「现在够不够好」会把标准交给历史",
		}
	default:
		return nil, invalid("模型 %s 的 kind %q 不认识，无法出卡", model.ModelCode, model.Kind)
	}
	mechops.SortCaseReadings(readings)

	signedBy := strings.TrimSpace(sc.UserName)
	if signedBy == "" {
		signedBy = owner
	}
	face := mechops.CardFace{
		Baseline: baseline,
		EvalResult: mechops.CardEvalResult{
			Top5HitRateBP: scoreBP,
			Cases:         evaluated,
			Hits:          hits,
			Verdict:       cardRes.verdict,
			Note:          cardRes.note,
		},
		RollbackRecipe: recipe,
		Owner:          owner,
		ReviewDueAt:    due,
		Note:           strings.TrimSpace(in.Note),
	}

	// ---- ⑤ 指纹 ----
	probe := &mechops.EvidenceCardPayload{
		Card: face, ModelCode: model.ModelCode, ModelVersion: model.ModelVersion,
		ParamsHash: model.ParamsHash, GoldenDigest: digest,
		CaseReadings: readings, Golden: golden, CanarySites: sites,
		Truncated: truncated, RanAt: now.UTC(),
		CardVerdict: cardRes.verdict, CardVerdictReason: cardRes.reason,
		SignedBy: signedBy, SelfSigned: signedBy == owner,
	}
	fingerprint := evalCardFingerprint(probe)

	// ---- ⑥ 幂等槽位：同指纹的既有卡 ----
	existing, lerr := s.dep.AIEval.ListAnomalyResultsByModel(
		ctx, model.ID, mechops.AnomalySubjectEvalCase, AnomalyResultListLimit)
	if lerr != nil {
		return nil, lerr
	}
	var maxRun uint64
	for _, row := range existing {
		if row.SubjectID > maxRun {
			maxRun = row.SubjectID
		}
		prev, ok := parseEvidenceCardPayload(row.PayloadJSON)
		if !ok || prev.Fingerprint != fingerprint {
			continue
		}
		return cardResult(prev, row.SubjectID, row.Score, 0, true), nil
	}

	runNo := maxRun + 1
	probe.RunNo = runNo
	probe.Fingerprint = fingerprint
	row := buildResult(anomalyResultInput{
		ModelID: model.ID, ModelVersion: model.ModelVersion, Kind: model.Kind,
		SubjectType: mechops.AnomalySubjectEvalCase, SubjectID: runNo,
		// 主指标：rootcause 是 Top-5 命中率（bp）；merge 在口径表里**刻意未登记**
		// ⇒ buildResult 给出 unverified/unknown_metric（卡的判定不读这一列）。
		Num: hits, Den: evaluated, Truncated: truncated,
		Payload: probe, RanAt: now.UTC(),
	})
	written, ierr := s.dep.AIEval.InsertAnomalyResults(ctx, []mechops.AnomalyResult{row})
	if ierr != nil {
		return nil, ierr
	}
	if written == 0 {
		// 并发撞号（另一个请求刚写下同一个 runNo）：回读那一行，按幂等返回。
		stored, gerr := s.dep.AIEval.GetAnomalyResult(ctx, model.ID, mechops.AnomalySubjectEvalCase, runNo)
		if gerr == nil && stored != nil {
			if prev, ok := parseEvidenceCardPayload(stored.PayloadJSON); ok {
				return cardResult(prev, runNo, stored.Score, 0, true), nil
			}
		}
		// 回读不到（正常不该发生）：按已算出的结果返回，但 written=0 如实说。
		return cardResult(probe, runNo, row.Score, 0, false), nil
	}
	return cardResult(probe, runNo, row.Score, written, false), nil
}

// cardJudge 是"这张卡自己的判定"（读它，不读结果表那一列）。
type cardJudge struct {
	verdict string
	reason  string
	note    string
}

// cardResult 把一张卡折成响应体。
func cardResult(p *mechops.EvidenceCardPayload, runNo uint64, scoreBP *int, written int, idempotent bool) *mechops.EvidenceCardIssueResult {
	return &mechops.EvidenceCardIssueResult{
		CardID: runNo, RunNo: runNo,
		Fingerprint: p.Fingerprint, GoldenDigest: p.GoldenDigest,
		Written: written, Idempotent: idempotent,
		Golden: p.Golden,
		Readings: mechops.CardReadings{
			Cases: p.Card.EvalResult.Cases, Hits: p.Card.EvalResult.Hits,
			HitRateBP: scoreBP, Truncated: p.Truncated,
		},
		Verdict: p.CardVerdict, VerdictReason: p.CardVerdictReason,
		SelfSigned: p.SelfSigned,
	}
}

// rootCauseBatch 是一次根因跑批的结果。
type rootCauseBatch struct {
	readings  []mechops.CaseReading
	hits      int
	cases     int
	truncated bool
	scoreBP   *int
	judge     cardJudge
}

// rootCauseCardReadings 对金标案例跑 Top-5（成本闸 ≤ EvidenceCardMaxSamples 条）。
//
// 三条规则与 T-47 的 evaluateTop5 **逐字同源**（不同源会让卡上的数字与报表上的
// 数字各说一套）：
//
//	· 只算当前 scoring_version 的案例（不同批不得混算）；
//	· 算不出来的案例**不计入分母、也不当成命中**（同 diagnosis_uc 的 failed 口径）；
//	· 截断 ⇒ 主指标强制 unverified（下界不能判达标）。
func (s *Service) rootCauseCardReadings(ctx context.Context, cases []evalCase) rootCauseBatch {
	var out rootCauseBatch
	current := make([]evalCase, 0, len(cases))
	for _, c := range cases {
		if c.ScoringVersion != RootCauseScoringVersion {
			continue
		}
		current = append(current, c)
	}
	sort.SliceStable(current, func(i, j int) bool { return current[i].CaseID < current[j].CaseID })
	if len(current) > mechops.EvidenceCardMaxSamples {
		current = current[:mechops.EvidenceCardMaxSamples]
		out.truncated = true
	}
	sys := Scope{IsSuperuser: true}
	// 告警端口没装配（只装配了评测台）时，RootCauses 会碰到 nil 端口。那不是一个
	// 可用的读数，但也**不该**让一次出卡变成一次 panic：按"算不出来"处理（明细
	// 留痕、不进分母、也不当成命中），卡照出，主指标自然是 unverified。
	alertsWired := s.dep.Alerts != nil
	out.readings = make([]mechops.CaseReading, 0, len(current))
	for _, c := range current {
		reading := mechops.CaseReading{
			CaseID: c.CaseID, IncidentID: c.IncidentID, ExpectResourceID: c.ResourceID,
		}
		if !alertsWired {
			reading.Note = "root_cause_unavailable"
			out.readings = append(out.readings, reading)
			continue
		}
		view, err := s.RootCauses(ctx, sys, c.IncidentID, RootCauseMaxN, 0)
		if err != nil {
			// 单条算不出来：明细留痕（可见），不进分母。
			reading.Note = "root_cause_unavailable"
			out.readings = append(out.readings, reading)
			s.log.Warn("mechops: evidence card golden case failed",
				"case", c.CaseID, "incident", c.IncidentID, "err", err)
			continue
		}
		reading.RetrievalMode = view.RetrievalMode
		out.cases++
		for i, cand := range view.Candidates {
			if cand.ResourceID == c.ResourceID {
				reading.Hit = true
				reading.HitRank = i + 1
				out.hits++
				break
			}
		}
		out.readings = append(out.readings, reading)
	}

	blocked := ""
	if len(current) == 0 {
		blocked = mechops.VerdictReasonNoGoldenSet
	}
	score, verdict, reason := verdictAtLeast(out.hits, out.cases, mechops.DefaultQualityTargetTop5BP, blocked, out.truncated)
	out.scoreBP = score
	out.judge = cardJudge{
		verdict: verdict, reason: reason,
		note: fmt.Sprintf("Top-5 命中率口径（target=%d‰）：%d/%d 命中",
			mechops.DefaultQualityTargetTop5BP, out.hits, out.cases),
	}
	return out
}

// mergeBatch 是一次归并卡跑批的结果。
type mergeBatch struct {
	cases     int
	hits      int
	truncated bool
	scoreBP   *int
	judge     cardJudge
	baseline  mechops.CardBaseline
}

// mergeCardReadings 用归并报表（最近 24h）的三段读数做卡。
//
// 为什么不是"对金标集跑归并"：`eval` 行是**根因案例与知识问答**（500 条告警面
// 来自 T-21 的标注闭环，不是 eval 行）。归并的评测面就是它自己的报表通路
// （compression / p1 / mis_merge 三段），所以卡读数取它 —— 与 `GET
// /ai-eval/merge/shadow` 是同一个数字（两处若不同源，卡上的数与人对不上）。
//
// 主指标在**结果表那一列**仍然是 unverified/unknown_metric（`(merge, eval_case)`
// 在 T-46 的口径表里刻意未登记）—— 卡的判定在 `payload.card_verdict`。
func (s *Service) mergeCardReadings(ctx context.Context, now time.Time) (mergeBatch, error) {
	var out mergeBatch
	report, err := s.mergeShadow(ctx, MergeShadowQuery{
		From: now.Add(-aiEvalDefaultWindowHint), To: now,
	}, now)
	if err != nil {
		return out, err
	}
	out.cases = report.Counts.Incidents
	out.hits = report.Counts.Incidents - report.Counts.Clusters
	if out.hits < 0 {
		out.hits = 0
	}
	out.truncated = report.Truncated
	out.scoreBP = report.Compression.FaScopedBP
	out.baseline = mechops.CardBaseline{
		CompressionBP: report.Comparison.SymptomFormalRatioBP,
		Note:          "上线前基线 = T-18 的症状收敛比（同一批告警，不同口径的键）；两数互不为输入，不得相加或相互替代",
	}
	// 三段全 pass 才算 pass：任何一段 fail 就是 fail（不挑最好看的那段）。
	failed := report.Compression.Verdict == mechops.VerdictFail ||
		report.P1.Verdict == mechops.VerdictFail ||
		report.MisMerge.Verdict == mechops.VerdictFail
	unverifiedReason := ""
	for _, seg := range []struct {
		verdict, reason string
	}{
		{report.Compression.Verdict, report.Compression.VerdictReason},
		{report.P1.Verdict, report.P1.VerdictReason},
		{report.MisMerge.Verdict, report.MisMerge.VerdictReason},
	} {
		if seg.verdict != mechops.VerdictPass && unverifiedReason == "" {
			unverifiedReason = seg.reason
		}
	}
	switch {
	case out.truncated:
		out.judge = cardJudge{verdict: mechops.VerdictUnverified, reason: mechops.VerdictReasonTruncatedWindow,
			note: "窗口被截断：压缩比只是下界，不能判达标"}
	case failed:
		out.judge = cardJudge{verdict: mechops.VerdictFail, reason: mechops.VerdictReasonMetricBelowTarget,
			note: "compression / p1 / mis_merge 三段里有不达标的一段"}
	case unverifiedReason != "":
		out.judge = cardJudge{verdict: mechops.VerdictUnverified, reason: unverifiedReason,
			note: "三段里有证明不了的一段（" + unverifiedReason + "）"}
	default:
		out.judge = cardJudge{verdict: mechops.VerdictPass, reason: mechops.VerdictReasonOK,
			note: "compression / p1 / mis_merge 三段全 pass"}
	}
	return out, nil
}

// EvidenceCards 读一个模型的证据卡列表。
//
// `current` = 与当前 `model_version + params_hash` 匹配的**最新**一张（"这张卡现在
// 还作数吗"的唯一答案）。`?current_only=true` 时只返回 current（0 或 1 条）。
func (s *Service) EvidenceCards(ctx context.Context, sc Scope, code string, q EvidenceCardQuery) (*mechops.EvidenceCardListView, error) {
	now := time.Now()
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	model, err := s.gateModel(ctx, code)
	if err != nil {
		return nil, err
	}
	scan, err := s.scanCards(ctx, model, now)
	if err != nil {
		return nil, err
	}
	out := &mechops.EvidenceCardListView{Items: []mechops.EvidenceCardView{}, Current: scan.current}
	items := scan.views
	limit := q.Limit
	if limit <= 0 || limit > AnomalyResultListLimit {
		limit = AnomalyResultListLimit
	}
	if q.CurrentOnly {
		items = nil
		if scan.current != nil {
			items = []mechops.EvidenceCardView{*scan.current}
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}
	out.Items = append(out.Items, items...)
	out.Total = len(scan.views)
	return out, nil
}

// cardScan 是一次卡扫描的结果（视图 + 两个指针 + 当前金标摘要）。
type cardScan struct {
	views   []mechops.EvidenceCardView
	latest  *mechops.EvidenceCardView
	current *mechops.EvidenceCardView
	// currentDigest 是**现在**的金标集摘要（用来报 R-8 的警告：金标在出卡之后变过）。
	currentDigest string
}

// scanCards 读一个模型的全部证据卡并标好 current / expired。
//
// `latest`（最新一张）与 `current`（与当前版本匹配的最新一张）是**两个不同的
// 东西**：改了参数之后，latest 变成了 stale（门禁要据此报 evidence_card_stale），
// 而 current 可能为空（还没有匹配新参数的卡）。混成一个会让"改参数"这件事在
// 门禁上消失。
func (s *Service) scanCards(ctx context.Context, model *mechops.AnomalyModel, now time.Time) (cardScan, error) {
	var out cardScan
	rows, err := s.dep.AIEval.ListAnomalyResultsByModel(
		ctx, model.ID, mechops.AnomalySubjectEvalCase, AnomalyResultListLimit)
	if err != nil {
		return out, err
	}
	views := make([]mechops.EvidenceCardView, 0, len(rows))
	for _, row := range rows {
		payload, ok := parseEvidenceCardPayload(row.PayloadJSON)
		if !ok {
			// 解不出来的卡不进列表：它不是一张可读的卡（也不该被当成"有一张卡"）。
			continue
		}
		view := evidenceCardView(payload, row, now)
		views = append(views, view)
	}
	// 按跑批号升序（列表顺序 = 出卡顺序，人读的时候不会乱）。
	sort.SliceStable(views, func(i, j int) bool { return views[i].SubjectID < views[j].SubjectID })
	out.views = views
	for i := range out.views {
		if out.views[i].ModelVersion == model.ModelVersion && out.views[i].ParamsHash == model.ParamsHash {
			v := out.views[i]
			out.current = &v
			out.views[i].Current = true
		}
	}
	if len(out.views) > 0 {
		v := out.views[len(out.views)-1]
		out.latest = &v
	}
	return out, nil
}

// evidenceCardView 把一行 eval_case 折成读法。
func evidenceCardView(p *mechops.EvidenceCardPayload, row mechops.AnomalyResult, now time.Time) mechops.EvidenceCardView {
	return mechops.EvidenceCardView{
		SubjectID: row.SubjectID, ModelCode: p.ModelCode,
		ModelVersion: p.ModelVersion, ParamsHash: p.ParamsHash,
		Fingerprint: p.Fingerprint, GoldenDigest: p.GoldenDigest,
		Verdict: p.CardVerdict, VerdictReason: p.CardVerdictReason,
		ScoreBP: row.Score, ResultVerdict: row.Verdict,
		Face: p.Card, Golden: p.Golden,
		Cases: p.Card.EvalResult.Cases, Hits: p.Card.EvalResult.Hits,
		Truncated: p.Truncated, SelfSigned: p.SelfSigned, SignedBy: p.SignedBy,
		CanarySites: p.CanarySites,
		Expired:     !now.Before(p.Card.ReviewDueAt),
		RanAt:       p.RanAt,
	}
}

// parseEvidenceCardPayload 解一条 eval_case 行的 payload；坏 JSON 返回 ok=false。
func parseEvidenceCardPayload(raw string) (*mechops.EvidenceCardPayload, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}
	var p mechops.EvidenceCardPayload
	if err := json.Unmarshal([]byte(trimmed), &p); err != nil {
		return nil, false
	}
	return &p, true
}

// ---------------------------------------------------------------------------
// 七、阶段闸门与一键回退（§3）
// ---------------------------------------------------------------------------

// 阶段迁移的动作闭集。
const (
	// ModelStageActionPromote 往前进一格（shadow→canary→active），**过门禁**。
	ModelStageActionPromote = "promote"
	// ModelStageActionRollback 一键回退到影子（enabled=false），**不查证据卡**。
	ModelStageActionRollback = "rollback"
	// ModelStageActionDemote 运维侧的降级（与 rollback 同落地：回影子 + 关掉）。
	ModelStageActionDemote = "demote"
	// ModelStageActionRetire 退场（终态）。
	ModelStageActionRetire = "retire"
	// ModelStageActionEvaluate 只判不写（"现在能不能上"的读法）。
	ModelStageActionEvaluate = "evaluate"
)

// ModelStageInput 是 POST stage 的请求体。
type ModelStageInput struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// AnomalyModels 列出两条 AI 模型及其闸门读法。
func (s *Service) AnomalyModels(ctx context.Context, sc Scope) (*mechops.AnomalyModelListView, error) {
	now := time.Now()
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	models, err := s.dep.AIEval.ListAnomalyModels(ctx, "")
	if err != nil {
		return nil, err
	}
	out := &mechops.AnomalyModelListView{Items: make([]mechops.AnomalyModelView, 0, len(models))}
	for i := range models {
		m := models[i]
		stats, scan, serr := s.gateStats(ctx, &m, now)
		if serr != nil {
			return nil, serr
		}
		verdict := aiModelStageVerdict(m.Stage, m.StageEnteredAt, stats, now)
		degraded, degradeReason := mechops.DegradedOf(m.Stage, m.Enabled)
		item := mechops.AnomalyModelView{
			ModelCode: m.ModelCode, Kind: m.Kind, Stage: m.Stage,
			StageEnteredAt: m.StageEnteredAt, ModelVersion: m.ModelVersion,
			ParamsHash: m.ParamsHash, Enabled: m.Enabled,
			Degraded: degraded, DegradeReason: degradeReason,
			Gate: mechops.ModelGate{
				ModelCode: m.ModelCode, Stage: m.Stage, Enabled: m.Enabled,
				Degraded: degraded, DegradeReason: degradeReason,
				CanPromote:  verdict.Next != "",
				CanRollback: canRollbackFrom(m.Stage),
				NextStage:   verdict.Next,
				Detail:      verdict.Detail,
			},
		}
		if verdict.Next == "" {
			item.Gate.BlockReason = verdict.Reason
		}
		if scan.latest != nil {
			item.Gate.EvidenceCardID = scan.latest.SubjectID
			item.Gate.CardReviewDueAt = scan.latest.Face.ReviewDueAt
			// R-8：金标在出卡之后变过 → 警告（**不拦**）。拦会让"录一条新金标"
			// 变成"把已上线的模型打回未验证"。
			item.Gate.CardGoldenStale = scan.currentDigest != "" &&
				scan.latest.GoldenDigest != scan.currentDigest
		}
		out.Items = append(out.Items, item)
	}
	out.Total = len(out.Items)
	return out, nil
}

// canRollbackFrom 报告一个起点能不能回退（分母的口径：canary / active / shadow）。
func canRollbackFrom(stage string) bool {
	return stage == StageCanary || stage == StageActive || stage == StageShadow
}

// gateStats 算一次闸门需要的全部统计量（AnomalyModels 与 promote 共用）。
func (s *Service) gateStats(ctx context.Context, model *mechops.AnomalyModel, now time.Time) (mechops.StageGateStats, cardScan, error) {
	var stats mechops.StageGateStats
	scan, err := s.scanCards(ctx, model, now)
	if err != nil {
		return stats, scan, err
	}
	scan.currentDigest = s.currentGoldenDigest(ctx, model)

	span, err := s.dep.AIEval.CountAnomalyResultDays(ctx, model.ID, daySubjectTypeOf(model.Kind), time.Time{}, time.Time{})
	if err != nil {
		return stats, scan, err
	}
	stats.DaysWithData = span.Days

	if scan.latest != nil {
		last := scan.latest
		stats.EvidenceCardPresent = true
		stats.EvidenceCardFresh = last.ModelVersion == model.ModelVersion && last.ParamsHash == model.ParamsHash
		stats.EvidenceCardUnexpired = !last.Expired
		stats.EvidenceCardAllPass = last.Verdict == mechops.VerdictPass
		stats.GoldenComplete = mechops.AllGoldenPass(last.Golden)
		stats.CanarySites = len(last.CanarySites)
	}
	return stats, scan, nil
}

// daySubjectTypeOf 是 kind → 观测行的 subject_type（"影子 2 周"的 days_with_data）。
func daySubjectTypeOf(kind string) string {
	switch kind {
	case mechops.AnomalyKindMerge:
		return mechops.AnomalySubjectMergeDay
	case mechops.AnomalyKindRootCause:
		return mechops.AnomalySubjectRootCauseQualityDay
	}
	return ""
}

// currentGoldenDigest 是**现在**的金标集摘要（与出卡时那一次用同一个算法）。
//
// 读不到（库报错）返回空串 —— 空串的含义是"不知道"，**不是**"变了"：把"读不到"
// 当成"金标变了"会让一次数据库抖动在闸门上看起来像"金标被改过"。
func (s *Service) currentGoldenDigest(ctx context.Context, model *mechops.AnomalyModel) string {
	if model == nil {
		return ""
	}
	rows, err := s.dep.AIEval.ListAnomalyResultsByModel(
		ctx, model.ID, mechops.AnomalySubjectEval, AnomalyResultListLimit)
	if err != nil {
		s.log.Warn("mechops: evidence card golden digest read failed", "model", model.ModelCode, "err", err)
		return ""
	}
	return goldenDigestOfCases(goldenCasesOf(rows))
}

// MoveModelStage 是上线 / 回退 / 退场 / 评估的唯一入口。
//
// 五个动作的判据都写在这里（handler 一个业务判断都没有）：
//
//	promote   过 aiModelStageVerdict；Next 为空 ⇒ 409（证据卡族 → evidence_card_required，
//	          其余 → stage_transition_invalid），且 **stage 一个字都不改**
//	rollback  起点 ∈ {canary, active, shadow}；retired → 409 stage_terminal；
//	          **不查证据卡**（回退不需要许可）；落地是 stage=shadow + enabled=false
//	demote    与 rollback 同落地（"运维侧的降级"与"一键回退"在数据上是同一件事）
//	retire    任何非 retired → retired + enabled=false
//	evaluate  只判不写（返回 block_reason / detail）
//
// 每次写之后**回读**一次（read-after-write）：响应里的 `readback` 是从库里读回来
// 的值，不是内存里的变量 —— 这是"回退 ≤30s 生效"能被证明的前提（没有缓存、
// 没有 TTL：`GetAnomalyModel` 每请求直读 DB）。
func (s *Service) MoveModelStage(ctx context.Context, sc Scope, code string, in ModelStageInput) (*mechops.ModelStageTransition, error) {
	start := time.Now()
	now := start
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	model, err := s.gateModel(ctx, code)
	if err != nil {
		return nil, err
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return nil, invalidField("reason", "reason 必填：一次阶段迁移必须能回答「为什么」")
	}

	switch action {
	case ModelStageActionEvaluate:
		stats, _, serr := s.gateStats(ctx, model, now)
		if serr != nil {
			return nil, serr
		}
		verdict := aiModelStageVerdict(model.Stage, model.StageEnteredAt, stats, now)
		return &mechops.ModelStageTransition{
			ModelCode: model.ModelCode, Action: action,
			From: model.Stage, To: model.Stage, Enabled: model.Enabled,
			Degraded: modelDegraded(model), DegradeReason: modelDegradeReason(model),
			TookMS: now.Sub(start).Milliseconds(), EffectiveAt: now.UTC(),
			Readback:    mechops.StageReadback{Stage: model.Stage, Enabled: model.Enabled},
			Reason:      verdict.Reason,
			BlockReason: verdict.Reason, Detail: verdict.Detail,
		}, nil

	case ModelStageActionPromote:
		if model.Stage == StageRetired {
			return nil, &StageTerminalError{ModelCode: model.ModelCode, Stage: model.Stage}
		}
		stats, _, serr := s.gateStats(ctx, model, now)
		if serr != nil {
			return nil, serr
		}
		verdict := aiModelStageVerdict(model.Stage, model.StageEnteredAt, stats, now)
		if verdict.Next == "" {
			if isEvidenceGateReason(verdict.Reason) {
				return nil, &EvidenceCardRequiredError{
					ModelCode: model.ModelCode, BlockReason: verdict.Reason,
					Detail: verdict.Detail, NextStep: evidenceGateNextStep(verdict.Reason),
				}
			}
			return nil, &StageTransitionError{
				ModelCode: model.ModelCode, Action: action,
				From: model.Stage, To: nextStageHint(model.Stage),
				Allowed: allowedPromoteFrom(model.Stage),
				Reason:  verdict.Reason, Detail: verdict.Detail,
			}
		}
		return s.applyStage(ctx, model, action, verdict.Next, true, reason, start, now)

	case ModelStageActionRollback, ModelStageActionDemote:
		switch {
		case model.Stage == StageRetired:
			// retired 是终态：409，且**不计入**回退成功率的分母（它本来就不在"已上线"集合里）。
			return nil, &StageTerminalError{ModelCode: model.ModelCode, Stage: model.Stage}
		case !canRollbackFrom(model.Stage):
			return nil, &StageTransitionError{
				ModelCode: model.ModelCode, Action: action,
				From: model.Stage, To: StageShadow,
				Allowed: []string{StageCanary, StageActive, StageShadow},
				Reason:  mechops.GateReasonRolledBack,
				Detail:  "只有 canary / active / shadow 能回退到影子；当前阶段不在这个集合里",
			}
		}
		return s.applyStage(ctx, model, action, StageShadow, false, reason, start, now)

	case ModelStageActionRetire:
		if model.Stage == StageRetired {
			return nil, &StageTerminalError{ModelCode: model.ModelCode, Stage: model.Stage}
		}
		return s.applyStage(ctx, model, action, StageRetired, false, reason, start, now)
	}

	return nil, invalidField("action", fmt.Sprintf(
		"action %q 不在闭集里（%s / %s / %s / %s / %s）", in.Action,
		ModelStageActionPromote, ModelStageActionRollback, ModelStageActionDemote,
		ModelStageActionRetire, ModelStageActionEvaluate))
}

// applyStage 执行一次写入 + **read-after-write 回读**。
//
// 回读失败（库读不回来）绝不静默：那是"写成功了但读不到"的装配问题，返回错误
// 比返回一个"看起来成功"的响应安全 —— 回退这件事，报告成功但实际没退是灾难。
//
// ⚠️ 404 的判据是**回读为 nil**，不是 `RowsAffected == 0`：MySQL 默认返回"实际
// 改动的行数"，把 shadow + disabled 再写一遍的幂等回退在 MySQL 上是 0 行改动 ——
// 用它判 404 会把一次成功的幂等回退报成"模型不存在"。read-after-write 一次就
// 同时回答了"写成功了吗"与"现在是什么值"。
func (s *Service) applyStage(ctx context.Context, model *mechops.AnomalyModel, action, target string, enabled bool, reason string, start, now time.Time) (*mechops.ModelStageTransition, error) {
	already := model.Stage == target
	if _, err := s.dep.AIEval.SetAnomalyModelStage(ctx, model.ModelCode, target, enabled, reason, now); err != nil {
		return nil, err
	}
	readback, err := s.dep.AIEval.GetAnomalyModel(ctx, model.ModelCode)
	if err != nil {
		return nil, err
	}
	if readback == nil {
		return nil, notFound("ai model " + model.ModelCode)
	}
	degraded, degradeReason := mechops.DegradedOf(readback.Stage, readback.Enabled)
	effective := readback.StageEnteredAt
	if effective.IsZero() {
		effective = now.UTC()
	}
	return &mechops.ModelStageTransition{
		ModelCode: model.ModelCode, Action: action,
		From: model.Stage, To: readback.Stage,
		Enabled: readback.Enabled, Degraded: degraded, DegradeReason: degradeReason,
		TookMS: time.Since(start).Milliseconds(), EffectiveAt: effective.UTC(),
		Readback:        mechops.StageReadback{Stage: readback.Stage, Enabled: readback.Enabled},
		AlreadyInTarget: already, Reason: reason,
	}, nil
}

// nextStageHint 是"promote 的目标应该是哪一格"（只用于错误文案）。
func nextStageHint(from string) string {
	switch from {
	case StageShadow:
		return StageCanary
	case StageCanary:
		return StageActive
	}
	return StageActive
}

// allowedPromoteFrom 是"从哪些阶段能 promote"（只用于错误文案）。
func allowedPromoteFrom(from string) []string {
	switch from {
	case StageShadow:
		return []string{StageShadow}
	case StageCanary:
		return []string{StageCanary}
	case StageActive:
		return []string{StageActive}
	case StageCandidate:
		return []string{StageCandidate}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 八、内部助手
// ---------------------------------------------------------------------------

// gateModel 读模型行（**不存在 → 404**）。
//
// 与 ai_eval_uc.go 的 `requireAnomalyModel` 的差别只有一处：它把"没种上"报成
// 501（报表的装配缺陷），而评测台的写端点面对的是**用户传来的 model_code** ——
// 拼错一个字符就应该是 404，不是"服务没装配"。两个语义都对，但不能混用。
func (s *Service) gateModel(ctx context.Context, code string) (*mechops.AnomalyModel, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, invalidField("model_code", "model_code 必填")
	}
	model, err := s.dep.AIEval.GetAnomalyModel(ctx, code)
	if err != nil {
		return nil, err
	}
	if model == nil {
		return nil, notFound("ai model " + code)
	}
	return model, nil
}

// invalidField 是"带字段名的 400"。
//
// details 里给 `{field, detail}`：不知道是哪个字段错了，前端只能把整张表单标红
// （同 T-37 ruleError 的用法）。
func invalidField(field, detail string) error {
	return &fieldError{Field: field, Detail: detail}
}

// fieldError 是带 details.field 的 400。
type fieldError struct {
	Field  string
	Detail string
}

func (e *fieldError) Error() string {
	return fmt.Sprintf("%s: %s（字段 %s）", errs.ErrInvalid.Error(), e.Detail, e.Field)
}

func (e *fieldError) Is(target error) bool { return target == errs.ErrInvalid }

func (e *fieldError) ErrorDetail() any {
	return map[string]any{"field": e.Field, "detail": e.Detail}
}

// normalizeSites 去空去重（顺序保持）：一次灰度里的中心列表是集合语义。
func normalizeSites(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		v := strings.TrimSpace(s)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// goldenDigestOfCases 求金标案例集的摘要（按 case_id 升序，五个字段全进）。
func goldenDigestOfCases(cases []evalCase) string {
	sorted := make([]evalCase, len(cases))
	copy(sorted, cases)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].CaseID < sorted[j].CaseID })
	rows := make([][5]string, 0, len(sorted))
	for _, c := range sorted {
		rows = append(rows, [5]string{
			strconv.FormatUint(c.CaseID, 10),
			strconv.FormatUint(c.IncidentID, 10),
			strconv.FormatUint(c.ResourceID, 10),
			c.FaultCode,
			c.ScoringVersion,
		})
	}
	return mechops.GoldenDigestOf(rows)
}

// evalCardFingerprint 是卡指纹的计算（六段输入全部来自这张卡自己）。
//
// `readings` 取 case_readings + truncated，`card_face` 取卡面（含 eval_result 的
// 三段读数与 card_verdict 的来源）。**不含 run_no / ran_at / signed_by**：
// 那三个是"哪一次"的身份，不是"同一份输入"的身份 —— 把它们算进指纹会让每一次
// 出卡都变成新卡，"可复现"就永远为假。
func evalCardFingerprint(p *mechops.EvidenceCardPayload) string {
	readings := mechops.CanonicalJSON(struct {
		CaseReadings []mechops.CaseReading `json:"case_readings"`
		Truncated    bool                  `json:"truncated"`
	}{CaseReadings: p.CaseReadings, Truncated: p.Truncated})
	face := mechops.CanonicalJSON(p.Card)
	return mechops.FingerprintOf(p.ModelCode, p.ModelVersion, p.ParamsHash,
		p.GoldenDigest, readings, face)
}
