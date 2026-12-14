package mechops

// ---------------------------------------------------------------------------
// T-48 AI 评测台、金标集与证据卡（FR-603 / FR-604 的验收面）
//
// 这个文件里**只有**常量、实体与纯函数：没有 IO、没有 SQL、没有派生比率
// （与 ai_eval.go 的分工逐字相同）。
//
// 五条口径写在这里，改之前先读：
//
//  1. **三份金标集的规模逐字来自产品设计 §7.2**：500 条告警（真/假）、200 条
//     根因案例、300 条知识问答。`GoldenTarget*` 是目标，`GoldenMin*` 是"未达
//     门槛按未验证交付"的门槛 —— 两个数分开，是因为"还差 300 条"与"现在够不够
//     拿来下结论"是两个问题。
//  2. **金标集是资产、证据卡是快照**，落在同一张 `mechops_anomaly_results` 的
//     两个 subject_type 上（`eval` / `eval_case`）。这不是审美：唯一键
//     `uk_anomaly_result(model_id, subject_type, subject_id)` 是"一个 slot 一行"
//     的铁约束 —— 资产写一次、卡可以多张，它们**必须**是两个 subject_type。
//  3. **`model_id = 0` 是"无模型归属的金标资产"**（300 条知识问答）。`kind` 闭集
//     只有 merge / rootcause 两个值，给问答编一个 kind 会污染根因的 200 条门槛。
//     `CountEvalCases` 的 INNER JOIN 天然看不见 model_id=0 —— 这正是我们要的。
//  4. **卡的判定在 `payload.card_verdict`，不在结果表那一列**：`(merge, eval_case)`
//     在 T-46 的口径表里刻意未登记（→ 列上恒 `unverified/unknown_metric`），
//     门禁读 payload，不读列。
//  5. **指纹只看"同一份输入"**：`fingerprint = sha256(model_code|model_version|
//     params_hash|golden_digest|readings|card_face)`。挂上唯一索引之后，"重跑
//     得到同一组数"从文档约定变成了一条约束 —— 算法不确定会表现成"多出一张卡"。
// ---------------------------------------------------------------------------

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 一、三份金标集的闭集与规模（**唯一一处定义**）
// ---------------------------------------------------------------------------

const (
	// GoldenFacetAlertLabels 500 条告警（真/假）—— 落点在 T-21 的
	// mechops_alert_labels 表（**只读**，产出方式是值班员关单时答三问）。
	GoldenFacetAlertLabels = "alert_labels"
	// GoldenFacetRootCauseCases 200 条根因案例 —— 落点 subject_type='eval'，
	// model_id = rootcause 模型，subject_id = 案例序号。
	GoldenFacetRootCauseCases = "rootcause_cases"
	// GoldenFacetKnowledgeQA 300 条知识问答 —— 落点 subject_type='eval'，
	// **model_id = 0**（无模型归属的金标资产，见文件头第 3 条）。
	GoldenFacetKnowledgeQA = "knowledge_qa"

	// 目标规模（产品设计 §7.2 原文）。
	GoldenTargetAlertLabels    = 500
	GoldenTargetRootCauseCases = 200
	GoldenTargetKnowledgeQA    = 300

	// 证明门槛（"未达门槛按未验证交付"）。
	//
	// 告警面沿用 T-46 的 aiEvalMinLabels=200（同一条 R-09 原文）；根因面沿用
	// DefaultQualityMinGoldenCases=200；问答面**就是 300** —— §7.2 只给了这一个
	// 数，替它编一个更低的门槛等于偷偷把验收标准调松（改这个常量会被下面的
	// 测试读注释时看见）。
	GoldenMinAlertLabels    = 200
	GoldenMinRootCauseCases = 200
	GoldenMinKnowledgeQA    = 300
)

// GoldenImportMaxBatch 是单次批量录入上限（200 条/次 = 一次推完 200 条根因案例）。
const GoldenImportMaxBatch = 200

// EvidenceCardMaxSamples 是单张卡最多重算几条金标案例（成本闸）。
//
// 每条要跑一次拓扑 BFS + 两次告警查询。超限 ⇒ truncated=true ⇒ 主指标**强制**
// unverified（T-46 的立场：截断后的比率只是下界，下界不能判达标）。
const EvidenceCardMaxSamples = 200

// EvidenceCardDefaultDue 是到期复核日的**建议值**（出卡 + 90 天）。
//
// ⚠️ 它是建议，**不是缺省值**：`review_due_at` 缺失时出卡端点返回 400，并把
// `now + EvidenceCardDefaultDue` 这个 RFC3339 算给调用方（details/message 里），
// **不会**静默套用它。（常量名里的 Default 是历史命名，行为以本注释为准。）
//
// 为什么不静默默认：到期日是「谁在什么时候把这张卡重看一遍」的**责任落点**。
// 给它一个默认值等于没人认领 —— 卡会在半年后悄悄过期，而没有任何人做过
// "我确认过它"这个动作。产品设计 §4.2 写的"缺省 = 出卡 + 90 天"在 §3 的错误表
// 里被"review_due_at 缺失 → 400"覆盖，两处冲突时取 API 契约。
const EvidenceCardDefaultDue = 90 * 24 * time.Hour

// EvidenceCardMaxSamplesInPayload 是卡里 `case_readings[]` 的条数上限（与
// EvidenceCardMaxSamples 同值：明细是快照，不是明细表）。
const EvidenceCardMaxSamplesInPayload = EvidenceCardMaxSamples

// KnowledgeQAScoringVersion 是知识问答金标的分批版本。
//
// 与 RootCauseScoringVersion（biz 的 "rc-v1"）**不是同一个版本号**：问答与
// 根因的口径不同批，混算会让"这批问答的命中率"变成一个没人认得的数。biz 不能
// 在 model 里写根因的版本，所以 rootcause 面的校验在 biz（对 RootCauseScoringVersion）。
const KnowledgeQAScoringVersion = "qa-v1"

// GoldenFacetSpec 是一份金标集的口径定义。
type GoldenFacetSpec struct {
	// Facet 是 facet 闭集之一。
	Facet string
	// Min 是证明门槛；Target 是 §7.2 的目标规模。
	Min    int
	Target int
	// SubjectType 是该 facet 在 mechops_anomaly_results 里的落点（alert_labels
	// 落在 T-21 的标注表，所以这里是空串）。
	SubjectType string
	// Importable 报告这个 facet 能不能由评测台的录入端点写入。
	Importable bool
	// Note 是该 facet 的口径说明（原样进响应，读的人不该猜）。
	Note string
}

// goldenFacetSpecs 是 facet 闭集，顺序即响应里的固定顺序。
var goldenFacetSpecs = []GoldenFacetSpec{
	{
		Facet: GoldenFacetAlertLabels, Min: GoldenMinAlertLabels, Target: GoldenTargetAlertLabels,
		SubjectType: "", Importable: false,
		Note: "落在 T-21 的 mechops_alert_labels（只读）：产出方式是值班员关单时答三问；只数 is_true ∈ {true,false} 的行",
	},
	{
		Facet: GoldenFacetRootCauseCases, Min: GoldenMinRootCauseCases, Target: GoldenTargetRootCauseCases,
		SubjectType: AnomalySubjectEval, Importable: true,
		Note: "落在 mechops_anomaly_results 的 subject_type='eval'，model_id = rootcause 模型；POST /ai-eval/golden-cases 录入",
	},
	{
		Facet: GoldenFacetKnowledgeQA, Min: GoldenMinKnowledgeQA, Target: GoldenTargetKnowledgeQA,
		SubjectType: AnomalySubjectEval, Importable: true,
		Note: "落在 subject_type='eval' 且 model_id=0（无模型归属的金标资产）；不进任何 kind 的分母",
	},
}

// GoldenFacetSpecs 返回 facet 闭集副本（调用方 append 不会改到这里）。
func GoldenFacetSpecs() []GoldenFacetSpec {
	out := make([]GoldenFacetSpec, len(goldenFacetSpecs))
	copy(out, goldenFacetSpecs)
	return out
}

// GoldenFacetSpecOf 按 facet 取值；ok=false 表示不在闭集里。
func GoldenFacetSpecOf(facet string) (GoldenFacetSpec, bool) {
	for _, s := range goldenFacetSpecs {
		if s.Facet == facet {
			return s, true
		}
	}
	return GoldenFacetSpec{}, false
}

// IsGoldenFacet 报告 v 是否属于 facet 闭集。
func IsGoldenFacet(v string) bool {
	_, ok := GoldenFacetSpecOf(v)
	return ok
}

// GoldenFacetNames 是 facet 闭集的键名（顺序固定），用于错误文案。
func GoldenFacetNames() []string {
	out := make([]string, 0, len(goldenFacetSpecs))
	for _, s := range goldenFacetSpecs {
		out = append(out, s.Facet)
	}
	return out
}

// ---------------------------------------------------------------------------
// 二、闸门 reason 闭集
// ---------------------------------------------------------------------------

// 闸门 reason 稳定 token。前 5 个是 T-48 新增；`stay` / `manual_promotion_required`
// / `terminal_state` / `shadow_window_not_elapsed` / `canary_window_not_elapsed`
// 沿用 governance_uc.go 的既有 token（同一个仓库里不能有两套"为什么卡住"的说法）。
const (
	// GateReasonNoEvidenceCard 一条 eval_case 行都没有。
	GateReasonNoEvidenceCard = "no_evidence_card"
	// GateReasonCardStale 卡在，但 model_version / params_hash 与当前不匹配
	// （改参数就等于作废旧卡）。
	GateReasonCardStale = "evidence_card_stale"
	// GateReasonCardExpired 卡在，但已过 review_due_at。
	GateReasonCardExpired = "evidence_card_expired"
	// GateReasonCardUnverified 卡在，但卡的判定不是 pass。
	GateReasonCardUnverified = "evidence_card_unverified"
	// GateReasonGoldenIncomplete 卡在，但三份金标没有全 pass（或卡里缺 facet）。
	GateReasonGoldenIncomplete = "golden_set_incomplete"
	// GateReasonCanarySitesExceeded 灰度中心数超过 CanaryMaxSites。
	GateReasonCanarySitesExceeded = "canary_sites_exceeded"
	// GateReasonReadyToCanary 影子四闸全过，可以进灰度。
	GateReasonReadyToCanary = "ready_to_canary"
	// GateReasonReadyToActive 灰度全过，可以全量。
	GateReasonReadyToActive = "ready_to_active"
	// GateReasonRolledBack 已经退到影子（回退的 reason token，进响应与审计）。
	GateReasonRolledBack = "rolled_back"
	// GateReasonNoSamples 影子期一条观测行都没有（安静不是证明）。
	GateReasonNoSamples = "no_samples"
	// GateReasonAlreadyActive 已经是全量，promote 无事可做。
	GateReasonAlreadyActive = "already_active"
)

// ---------------------------------------------------------------------------
// 三、降级（`degraded`）的唯一判据
// ---------------------------------------------------------------------------

// 降级原因的稳定 token。
//
// `degraded` 只有一个定义：`degraded = !(stage == "active" && enabled)`。今天
// 两条模型的 stage 都是 shadow ⇒ 恒为 true。**这是事实，不是 bug**：今天的 AI
// 结论一条都没有生效 —— 报表必须显式说出来（产品设计 §7.2 的「degraded=true
// 显式标注」）。
const (
	// DegradeReasonStageNotActive 还没到 active（影子 / 灰度 / 候选）。
	DegradeReasonStageNotActive = "stage_not_active"
	// DegradeReasonModelDisabled 运维把 enabled 关了（止损旋钮）。
	DegradeReasonModelDisabled = "model_disabled"
	// DegradeReasonModelMissing 模型行读不到（装配缺陷，按降级交付）。
	DegradeReasonModelMissing = "model_missing"
)

// DegradedOf 是 `degraded` 的**唯一**判据（三处调用同一个函数，不许各写一遍）。
func DegradedOf(stage string, enabled bool) (degraded bool, reason string) {
	if stage == AnomalyStageActive && enabled {
		return false, ""
	}
	if !enabled {
		return true, DegradeReasonModelDisabled
	}
	return true, DegradeReasonStageNotActive
}

// ---------------------------------------------------------------------------
// 四、金标集 / 证据卡的实体与视图
// ---------------------------------------------------------------------------

// GoldenScale 是一份金标集在某一刻的**实测规模**（不是入参回显）。
//
// 三态与 `verdict_reason` 的闭集沿用 ai_eval.go 的那一套：
//
//	actual == 0        → unverified / no_golden_set（空库：一个 pass 都不许有）
//	0 < actual < Min   → fail / metric_below_target（199 条是 fail，不是 pass）
//	actual >= Min      → pass / ok
type GoldenScale struct {
	Facet         string `json:"facet"`
	Actual        int    `json:"actual"`
	Min           int    `json:"min"`
	Target        int    `json:"target"`
	Present       bool   `json:"present"`
	Verdict       string `json:"verdict"`
	VerdictReason string `json:"verdict_reason"`
	Note          string `json:"note"`
}

// GoldenScaleView 是 GET /ai-eval/golden-cases 的响应体。
type GoldenScaleView struct {
	Facets []GoldenScale `json:"facets"`
	Total  int           `json:"total"`
}

// GoldenImportItem 是批量录入里的一条。
type GoldenImportItem struct {
	// CaseID 是案例业务号（= subject_id，人看的那一版）。0 = 由评测台顺排。
	CaseID uint64 `json:"case_id"`
	// IncidentID 锚在一条发生过的告警上（T-31 的裁定：没有告警就没有金标）。
	IncidentID uint64 `json:"incident_id"`
	// ResourceID 是标准答案：根因所在资源。
	ResourceID uint64 `json:"resource_id"`
	// FaultCode 是规则模板 code（故障码）。
	FaultCode string `json:"fault_code"`
	// ScoringVersion 是分批版本：不同批不得混算。
	ScoringVersion string `json:"scoring_version"`
	// Facet 是 facet 闭集之一（knowledge_qa 才有 EntryCode / ExpectRefusal）。
	Facet string `json:"facet"`
	// EntryCode 是 knowledge_qa 的期望被引用条目。
	EntryCode string `json:"entry_code"`
	// Question 是 knowledge_qa 的问题原文（没有问题的问答金标无法复算）。
	Question string `json:"question"`
	// ExpectRefusal 是 knowledge_qa 的"这条应当被拒答"。
	ExpectRefusal bool `json:"expect_refusal"`
}

// GoldenImportResult 是一次批量录入的结果。
type GoldenImportResult struct {
	Facet      string `json:"facet"`
	Written    int    `json:"written"`
	Skipped    int    `json:"skipped"`
	Duplicates int    `json:"duplicates"`
	NextSeq    uint64 `json:"next_seq"`
}

// CardBaseline 是卡面上的"上线前是多少"。
//
// **不参与判定**：基线是历史，用它判"现在够不够好"等于把标准交给过去。披露用。
type CardBaseline struct {
	Top5HitRateBP *int   `json:"top5_hit_rate_bp"`
	CompressionBP *int   `json:"compression_bp"`
	Note          string `json:"note"`
}

// CardEvalResult 是卡面上的"这次评测得到什么"（门禁看它 + 结果列）。
type CardEvalResult struct {
	Top5HitRateBP *int   `json:"top5_hit_rate_bp"`
	CompressionBP *int   `json:"compression_bp"`
	Cases         int    `json:"cases"`
	Hits          int    `json:"hits"`
	Verdict       string `json:"verdict"`
	Note          string `json:"note"`
}

// CardFace 是证据卡的**卡面**（产品设计 §7.2 的五字段：基线 / 评测结果 /
// 回退方式 / owner / 到期复核日）。
type CardFace struct {
	Baseline       CardBaseline   `json:"baseline"`
	EvalResult     CardEvalResult `json:"eval_result"`
	RollbackRecipe string         `json:"rollback_recipe"`
	Owner          string         `json:"owner"`
	ReviewDueAt    time.Time      `json:"review_due_at"`
	Note           string         `json:"note,omitempty"`
}

// CaseReading 是一条金标案例在本次跑批里的逐案例明细。
type CaseReading struct {
	CaseID           uint64 `json:"case_id"`
	IncidentID       uint64 `json:"incident_id"`
	ExpectResourceID uint64 `json:"expect_resource_id"`
	Hit              bool   `json:"hit"`
	HitRank          int    `json:"hit_rank"`
	RetrievalMode    string `json:"retrieval_mode"`
	Note             string `json:"note,omitempty"`
}

// EvidenceCardPayload 是 `subject_type='eval_case'` 那一行的 payload_json 形状。
//
// 判定的字段是 `card_verdict` / `card_verdict_reason` / `golden[]` —— **不是**
// 结果表的 verdict 列（`(merge, eval_case)` 在口径表里刻意未登记）。
type EvidenceCardPayload struct {
	// Card 是卡面（§2.2 的 `payload.card`）。
	Card         CardFace `json:"card"`
	ModelCode    string   `json:"model_code"`
	ModelVersion int      `json:"model_version"`
	ParamsHash   string   `json:"params_hash"`
	GoldenDigest string   `json:"golden_digest"`
	Fingerprint  string   `json:"fingerprint"`
	RunNo        uint64   `json:"run_no"`
	// CaseReadings 是逐案例明细（≤ EvidenceCardMaxSamplesInPayload 条）。
	CaseReadings []CaseReading `json:"case_readings"`
	// Golden 是出卡那一刻三份金标集的实测规模。
	Golden []GoldenScale `json:"golden"`
	// CanarySites 是灰度中心（≤ CanaryMaxSites）。**空语义**：两条 AI 线只算
	// 度量、不生效，没有按中心的行为差异（R-2 已登记，不假装）。
	CanarySites []string  `json:"canary_sites"`
	SignedBy    string    `json:"signed_by"`
	SelfSigned  bool      `json:"self_signed"`
	Truncated   bool      `json:"truncated"`
	RanAt       time.Time `json:"ran_at"`
	// CardVerdict / CardVerdictReason 是这张卡自己的判定（门禁读它）。
	CardVerdict       string `json:"card_verdict"`
	CardVerdictReason string `json:"card_verdict_reason"`
}

// ModelGate 是一条 AI 模型的闸门读法（GET /ai-eval/models 的 gate 段）。
type ModelGate struct {
	ModelCode       string    `json:"model_code"`
	Stage           string    `json:"stage"`
	Enabled         bool      `json:"enabled"`
	Degraded        bool      `json:"degraded"`
	DegradeReason   string    `json:"degrade_reason"`
	CanPromote      bool      `json:"can_promote"`
	CanRollback     bool      `json:"can_rollback"`
	NextStage       string    `json:"next_stage"`
	BlockReason     string    `json:"block_reason"`
	Detail          string    `json:"detail"`
	EvidenceCardID  uint64    `json:"evidence_card_id"`
	CardReviewDueAt time.Time `json:"card_review_due_at"`
	// CardGoldenStale 是**警告**（不拦）：金标集在出卡之后变过（新录 / 改答案），
	// 旧卡的 golden_digest 与当前的不同。拦会让"录一条新金标"变成"把已上线的
	// 模型打回未验证"，代价过大（R-8 显式设计）。
	CardGoldenStale bool `json:"card_golden_stale"`
}

// AnomalyModelView 是 GET /ai-eval/models 的一项。
type AnomalyModelView struct {
	ModelCode      string    `json:"model_code"`
	Kind           string    `json:"kind"`
	Stage          string    `json:"stage"`
	StageEnteredAt time.Time `json:"stage_entered_at"`
	ModelVersion   int       `json:"model_version"`
	ParamsHash     string    `json:"params_hash"`
	Enabled        bool      `json:"enabled"`
	Degraded       bool      `json:"degraded"`
	DegradeReason  string    `json:"degrade_reason"`
	Gate           ModelGate `json:"gate"`
}

// AnomalyModelListView 是 GET /ai-eval/models 的响应体。
type AnomalyModelListView struct {
	Items []AnomalyModelView `json:"items"`
	Total int                `json:"total"`
}

// EvidenceCardView 是卡的读法（列表 / current）。
type EvidenceCardView struct {
	SubjectID     uint64 `json:"card_id"`
	ModelCode     string `json:"model_code"`
	ModelVersion  int    `json:"model_version"`
	ParamsHash    string `json:"params_hash"`
	Fingerprint   string `json:"fingerprint"`
	GoldenDigest  string `json:"golden_digest"`
	Verdict       string `json:"card_verdict"`
	VerdictReason string `json:"card_verdict_reason"`
	// ScoreBP / ResultVerdict 是**结果表那一列**的值（可读，但不作为判定）。
	ScoreBP       *int          `json:"score_bp"`
	ResultVerdict string        `json:"result_verdict"`
	Face          CardFace      `json:"face"`
	Golden        []GoldenScale `json:"golden"`
	CanarySites   []string      `json:"canary_sites"`
	Cases         int           `json:"cases"`
	Hits          int           `json:"hits"`
	Truncated     bool          `json:"truncated"`
	SelfSigned    bool          `json:"self_signed"`
	SignedBy      string        `json:"signed_by"`
	Current       bool          `json:"current"`
	Expired       bool          `json:"expired"`
	RanAt         time.Time     `json:"ran_at"`
}

// EvidenceCardListView 是 GET /ai-eval/models/{code}/evidence-cards 的响应体。
type EvidenceCardListView struct {
	Items   []EvidenceCardView `json:"items"`
	Current *EvidenceCardView  `json:"current"`
	Total   int                `json:"total"`
}

// CardReadings 是出卡响应里的读数摘要（`readings:{...}`）。
type CardReadings struct {
	Cases     int  `json:"cases"`
	Hits      int  `json:"hits"`
	HitRateBP *int `json:"hit_rate_bp"`
	Truncated bool `json:"truncated"`
}

// EvidenceCardIssueResult 是 POST evidence-cards 的响应体。
type EvidenceCardIssueResult struct {
	CardID        uint64        `json:"card_id"`
	RunNo         uint64        `json:"run_no"`
	Fingerprint   string        `json:"fingerprint"`
	GoldenDigest  string        `json:"golden_digest"`
	Written       int           `json:"written"`
	Idempotent    bool          `json:"idempotent"`
	Golden        []GoldenScale `json:"golden"`
	Readings      CardReadings  `json:"readings"`
	Verdict       string        `json:"verdict"`
	VerdictReason string        `json:"verdict_reason"`
	// SelfSigned 是「出卡人 == 卡面 owner」的留痕（T-44 R-2 的先例）：单管理员
	// 部署里这件事必然发生，所以要**留痕**而不是拦。
	SelfSigned bool `json:"self_signed"`
}

// StageGateStats 是闸门判定需要的统计量（与 StageStats 同形不同源，见
// ai_eval_gate_uc.go 的 aiModelStageVerdict）。
type StageGateStats struct {
	// 证据卡四闸。
	EvidenceCardPresent   bool
	EvidenceCardFresh     bool
	EvidenceCardUnexpired bool
	EvidenceCardAllPass   bool
	GoldenComplete        bool
	// DaysWithData 是窗口内该模型的观测行天数（安静不是证明）。
	DaysWithData int
	// CanarySites 是灰度中心数。
	CanarySites int
}

// StageReadback 是 read-after-write 回读到的模型位置。
type StageReadback struct {
	Stage   string `json:"stage"`
	Enabled bool   `json:"enabled"`
}

// ModelStageTransition 是 POST /ai-eval/models/{code}/stage 的响应体。
type ModelStageTransition struct {
	ModelCode       string        `json:"model_code"`
	Action          string        `json:"action"`
	From            string        `json:"from"`
	To              string        `json:"to"`
	Enabled         bool          `json:"enabled"`
	Degraded        bool          `json:"degraded"`
	DegradeReason   string        `json:"degrade_reason"`
	TookMS          int64         `json:"took_ms"`
	EffectiveAt     time.Time     `json:"effective_at"`
	Readback        StageReadback `json:"readback"`
	AlreadyInTarget bool          `json:"already_in_target"`
	Reason          string        `json:"reason"`
	// BlockReason / Detail 只在 evaluate 动作上有值（判定读法，不写库）。
	BlockReason string `json:"block_reason,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

// KnowledgeEvalCaseResult 是 POST /knowledge/entries/{code}/eval-cases 的响应。
type KnowledgeEvalCaseResult struct {
	CaseID     uint64 `json:"case_id"`
	EntryCode  string `json:"entry_code"`
	Seq        uint64 `json:"seq"`
	Facet      string `json:"facet"`
	Written    int    `json:"written"`
	Idempotent bool   `json:"idempotent"`
}

// ---------------------------------------------------------------------------
// 五、指纹与金标摘要（纯函数）
// ---------------------------------------------------------------------------

// FingerprintOf 计算证据卡的指纹。
//
// 输入是**同一份输入**的六段：模型身份（code + version + params_hash）、金标
// 身份（golden_digest）、读数（readings）与卡面（card_face）。任何一段变了就是
// 另一张卡 —— 这是"指标可复现"能被机器检查的形式。
//
// 取 sha256 前 16 字节（hex 32 字符），与 params_hash 的形状逐字相同（不引入新
// 算法、不引入新长度）。
func FingerprintOf(modelCode string, modelVersion int, paramsHash, goldenDigest, readings, cardFace string) string {
	parts := []string{
		modelCode,
		strconv.Itoa(modelVersion),
		paramsHash,
		goldenDigest,
		readings,
		cardFace,
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:16])
}

// DigestOfLines 求一组规范行（已排序）的摘要。
//
// **调用方负责排序**：摘要的确定性来自"顺序固定"，而不是"碰巧一样"。金标集的
// 摘要按 case_id 升序排列后逐行序列化 —— 同一个集合的两次读数必须逐字符相等。
func DigestOfLines(lines []string) string {
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:16])
}

// GoldenVerdict 把"实测规模"翻译成三态（口径唯一，见 GoldenScale 的注释）。
func GoldenVerdict(actual, min int) (verdict, reason string) {
	switch {
	case actual <= 0:
		return VerdictUnverified, VerdictReasonNoGoldenSet
	case actual < min:
		return VerdictFail, VerdictReasonMetricBelowTarget
	default:
		return VerdictPass, VerdictReasonOK
	}
}

// GoldenScaleOf 造一条 measured 读数。
func GoldenScaleOf(spec GoldenFacetSpec, actual int) GoldenScale {
	verdict, reason := GoldenVerdict(actual, spec.Min)
	return GoldenScale{
		Facet: spec.Facet, Actual: actual, Min: spec.Min, Target: spec.Target,
		Present: actual > 0, Verdict: verdict, VerdictReason: reason, Note: spec.Note,
	}
}

// AllGoldenPass 报告卡里的三份金标是不是都在且全 pass。
//
// **缺 facet 一律不通过（fail-closed）**：`len(golden) < 3` 说明这张卡是在只有
// 两份读数的时候出的，它不能证明第三份 —— 宁可不放行。
func AllGoldenPass(golden []GoldenScale) bool {
	if len(golden) != len(goldenFacetSpecs) {
		return false
	}
	seen := make(map[string]bool, len(golden))
	for _, g := range golden {
		if g.Verdict != VerdictPass {
			return false
		}
		seen[g.Facet] = true
	}
	for _, s := range goldenFacetSpecs {
		if !seen[s.Facet] {
			return false
		}
	}
	return true
}

// SortCaseReadings 按 case_id 升序排明细（指纹的输入必须是确定性的）。
func SortCaseReadings(readings []CaseReading) {
	sort.SliceStable(readings, func(i, j int) bool {
		return readings[i].CaseID < readings[j].CaseID
	})
}

// CanonicalJSON 是"确定性 JSON"（结构体字段顺序固定、无 map 的 key 乱序风险）。
//
// 指纹与摘要都要求两次序列化逐字节相同。它只序列化本文件里的结构体（没有
// map 字段），所以 encoding/json 的输出本身就是确定的。失败返回空串 —— 空串
// 会让指纹变但不会 panic（"算不出指纹"不该炸掉一次出卡）。
func CanonicalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// GoldenDigestOf 求一组金标案例（已按 case_id 排序）的摘要。
//
// 每行是 `case_id|incident_id|resource_id|fault_code|scoring_version` —— 五个
// 字段全是"标准答案"的一部分：改任一个字段都是改了答案，摘要必须变。
func GoldenDigestOf(rows [][5]string) string {
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, strings.Join(r[:], "|"))
	}
	return DigestOfLines(lines)
}
