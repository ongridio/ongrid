package mechops

// T-31 根因候选 Top-5（FR-402）：**契约地基**。
//
// 本文件只放"口径"——闭集常量、预算表、权重表、DTO 与归一函数。算法在
// root_cause_score.go（纯算术）、判定在 root_cause_merge.go（纯函数）、编排在
// root_cause_uc.go（用例）。这样 T-47 调权重只需要改本文件的常量块，不必读算法。
//
// 三条刻度纪律（设计 §4.0，本轮裁定 Q-3）：
//
//	视图级   score / max_score   "这条诊断的证据量值多少分"（max_score 恒 100）
//	候选级   raw_score           该候选的原始因子分（可 > 100，只用于排序与分比例）
//	候选级   contribution        该候选在 score 里占的份数（Σ == score）
//
// 三者**不可互除、不可混用**。任何百分比展示必须是 `score / max_score`，且代码
// 里必须读字段而不是写死 100 —— 写死会在将来把刻度调成 1000 时静默错 10 倍。
//
// T-47 的"Top-5 ≥80%"是**命中率**（金标集里标准答案落在 Top-5 的条数 / 总数），
// 不是分数阈值，与本文件的 score 无关。
//
// 两处命名刻意区分（QA 反复问过）：
//
//	ImpactView.Total  是**数量**（受影响资源台数）
//	RootCauseView.Score 是**分值**（诊断证据量）
//
// 字段名不撞、注释互相点名，别把 total 当分值用。

import (
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 一、fault_code 的定义与归一（设计 §二，裁定 Q-1）
// ---------------------------------------------------------------------------

// RootCauseRulePrefix 是 mechops 规则在 alert_incidents.rule 上的前缀。
//
// 与 evaluator 的 DedupeKey 构造（`"mechops:" + ruleKey`）、store 的
// ActiveIncidentsByPrefix（`rule LIKE 'mechops!_%'`）同源。
const RootCauseRulePrefix = "mechops_"

// FaultCodeOfRule 把 alert_incidents.rule 归一成 fault_code（= 规则模板 code）。
//
// `fault_code` **就是** `RuleTemplate.TemplateCode`（裁定 Q-1）：本仓没有
// fault_code 列，也不需要新增 —— 13 条内置模板已经是闭集，而族
// （fault_family）是**聚合键**，拿它当候选键会让 Top-5 的 5 行退化成同一族里
// 5 台设备的"分身排队"。
//
// ok=false 的三种情形，全部**不猜**：
//
//	① rule 为空（存量行 / 非 mechops 规则混入）；
//	② 没有 mechops_ 前缀（本域不该出现，出现即数据异常）；
//	③ 前缀后面是 symptom（症状行 rule='mechops_symptom'，它不是一个故障码，
//	   而是一个**聚合体**的自我描述）。
//
// 情形 ③ 是最容易踩的坑：症状行的 rule 天然以 mechops_ 开头，若只做
// TrimPrefix，fault_code 会变成 "symptom"，然后"同码历史"会去数所有症状行
// 自己 —— Top-5 会全是"功能体症状"这一行。
func FaultCodeOfRule(rule string) (code string, ok bool) {
	r := strings.TrimSpace(rule)
	if !strings.HasPrefix(r, RootCauseRulePrefix) {
		return "", false
	}
	code = strings.TrimPrefix(r, RootCauseRulePrefix)
	if code == "" || code == "symptom" {
		return "", false
	}
	return code, true
}

// RuleKeyOfFaultCode 是 FaultCodeOfRule 的逆：code → alert_incidents.rule。
//
// 只为"同码历史"查询构造谓词用（`rule = ?`），**不要**用它做任何身份判定：
// 身份判定一律走 FaultCodeOfRule，一个方向一个函数，避免两处各自拼前缀。
func RuleKeyOfFaultCode(code string) string { return RootCauseRulePrefix + code }

// ---------------------------------------------------------------------------
// 二、匹配轴（设计 §2.3，裁定 Q-2）
// ---------------------------------------------------------------------------

// RootCauseAxis 是候选的匹配轴（闭集）。它回答"这一行是按什么找出来的"。
//
// **axis 必须进响应体**：它是 T-47 判断"这批历史候选是按什么找出来的"的唯一
// 依据。没有它，两种口径的数据混在一起后无法区分，金标集会被污染。
type RootCauseAxis string

const (
	// AxisFaultCode 设备告警锚点：按规则码匹配（细粒度，默认）。
	AxisFaultCode RootCauseAxis = "fault_code"

	// AxisFaultFamily 症状锚点：证据设备之间只能按族匹配（症状自身不带码）。
	//
	// 为什么必须退到族：一条症状是 (fa_id, fault_family) 的聚合，它的证据行
	// 分属不同规则码（6 条设备告警可能来自 5 个模板）。若强行为症状锚点挑一个
	// 码，就得"选一个代表证据的码"，那是在候选层面重新做一次聚合 —— 与 T-18
	// 的聚合口径打架，且选谁都能被质疑。退到族是诚实的降级：轴变粗，但**每条
	// 候选仍然带具体设备**（"哪台设备是根因"才是现场的问题）。
	AxisFaultFamily RootCauseAxis = "fault_family"
)

// allRootCauseAxes 是闭集，顺序即文档与报表的固定顺序（切片而不是 map 遍历，
// 否则顺序会随进程重启变化，同 allFaultFamilies 的做法）。
var allRootCauseAxes = []RootCauseAxis{AxisFaultCode, AxisFaultFamily}

// AllRootCauseAxes 返回轴闭集的副本。
func AllRootCauseAxes() []RootCauseAxis {
	out := make([]RootCauseAxis, len(allRootCauseAxes))
	copy(out, allRootCauseAxes)
	return out
}

// IsRootCauseAxis 判断 v 是否属于轴闭集。
func IsRootCauseAxis(v RootCauseAxis) bool {
	for _, a := range allRootCauseAxes {
		if a == v {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 三、retrieval_mode 闭集（设计 §3.1，7 值，**没有 empty**）
// ---------------------------------------------------------------------------

type RetrievalMode string

const (
	// ModeKnowledge 至少一条候选来自知识库（T-44/T-45 之后可达）。
	ModeKnowledge RetrievalMode = "knowledge"

	// ModeMatchedTopology 同轴证据（同码 / 同族）命中 ≥1，且拓扑可用（有邻居）。
	// **验收原文"回退 fault_code + 拓扑"就是这一级**（axis=fault_code 时）。
	ModeMatchedTopology RetrievalMode = "matched_topology"

	// ModeMatchedLocal 同轴证据命中，但拓扑不可用 / 锚点无 node_id / 邻居为空。
	ModeMatchedLocal RetrievalMode = "matched_local"

	// ModeTopologyOnly 同轴证据未命中，但设备集合上有活跃告警（任意码）。
	ModeTopologyOnly RetrievalMode = "topology_only"

	// ModeTemplateOnly 无证据、无邻居，但 fault_code 能解析到**可用**的模板。
	ModeTemplateOnly RetrievalMode = "template_only"

	// ModeFamilyOnly 模板不可用（停用 / 软删）但故障族非空 → 族级通用处置。
	ModeFamilyOnly RetrievalMode = "family_only"

	// ModeUnclassified 连族都没有（存量行 fault_family=''）→ **自证候选**。
	// 它是整条链的底线，且是唯一一个由重言式保证不可失败的取值。
	ModeUnclassified RetrievalMode = "unclassified"
)

// allRetrievalModes 是 7 值闭集，顺序即 §3.1.1 的判定顺序（命中即止）。
//
// **没有 empty**：验收原文是"不空集"，给 `empty` 留一个取值等于给"返回空列表"
// 开一个合法出口，测试就再也守不住那条约束。真返回空只有一种可能 —— 编码
// 缺陷，用 `len(candidates) >= 1` 的断言打红，而不是用状态码粉饰。
var allRetrievalModes = []RetrievalMode{
	ModeKnowledge,
	ModeMatchedTopology,
	ModeMatchedLocal,
	ModeTopologyOnly,
	ModeTemplateOnly,
	ModeFamilyOnly,
	ModeUnclassified,
}

// AllRetrievalModes 返回闭集副本（顺序 = 判定顺序）。
func AllRetrievalModes() []RetrievalMode {
	out := make([]RetrievalMode, len(allRetrievalModes))
	copy(out, allRetrievalModes)
	return out
}

// IsRetrievalMode 判断 v 是否属于 7 值闭集（防止笔误写出新字符串）。
func IsRetrievalMode(v RetrievalMode) bool {
	for _, m := range allRetrievalModes {
		if m == v {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 四、候选出处（basis）：行级"这一条凭什么进榜"
// ---------------------------------------------------------------------------

const (
	// BasisKnowledge 出处是知识条目（T-44 之后）。合并时优先级最高。
	BasisKnowledge = "knowledge"
	// BasisActiveIncident 出处是该设备上**当前仍活跃**的同轴告警。
	BasisActiveIncident = "active_incident"
	// BasisFaultHistory 出处是该设备上的同轴历史（回望 90 天）。
	BasisFaultHistory = "fault_history"
	// BasisTopologyNeighbour 出处是拓扑邻接设备上的活跃告警（任意码）。
	BasisTopologyNeighbour = "topology_neighbour"
	// BasisTemplate 出处是规则模板本身（首次出现、无历史、无邻居）。
	BasisTemplate = "template"
	// BasisFamily 出处是 6 值故障族的定义（模板停用 / 软删时）。
	BasisFamily = "family"
	// BasisIncidentOnly 出处**只有这条告警自身** —— 自证候选，不主张因果。
	BasisIncidentOnly = "incident_only"
)

// allRootCauseBases 是 basis 闭集。顺序 = 强 → 弱，合并时取更强者。
var allRootCauseBases = []string{
	BasisKnowledge,
	BasisActiveIncident,
	BasisFaultHistory,
	BasisTopologyNeighbour,
	BasisTemplate,
	BasisFamily,
	BasisIncidentOnly,
}

// AllRootCauseBases 返回 basis 闭集副本。
func AllRootCauseBases() []string {
	out := make([]string, len(allRootCauseBases))
	copy(out, allRootCauseBases)
	return out
}

// IsRootCauseBasis 判断 v 是否属于 basis 闭集。
func IsRootCauseBasis(v string) bool {
	for _, b := range allRootCauseBases {
		if b == v {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 五、因子 id 与权重表 v1（T-47 只改这张表，不改算法）
// ---------------------------------------------------------------------------

const (
	// FactorActiveSame 该设备上同轴**当前仍活跃**（status <> resolved）。
	FactorActiveSame = "active_same"
	// FactorHistoryVolume 同轴历史每命中一次累加，有上限。
	FactorHistoryVolume = "history_volume"
	// FactorTopologyProximity 候选设备到锚点的跳数衰减。
	FactorTopologyProximity = "topology_proximity"
	// FactorLevelMatch 模板 level_code == 本次 incident 的 level_code。
	FactorLevelMatch = "level_match"
	// FactorRecency 最近一次同轴故障距今多久（**时长算术**，与时区无关）。
	FactorRecency = "recency"
	// FactorKnowledge 知识命中（score=100 时拿满）。
	FactorKnowledge = "knowledge"
	// FactorEvidenceCentrality 症状锚点：证据集合里"指向本设备"的入链数。
	FactorEvidenceCentrality = "evidence_centrality"
)

const (
	// WActiveSame 同轴活跃告警的满分（有就满分，不按条数累加：第二条同码活跃
	// 告警说明的是"还在响"，不是"更可能是根因"）。
	WActiveSame = 30
	// WHistoryPerHit 同轴历史每命中一次的分。
	WHistoryPerHit = 6
	// WHistoryCap 历史量因子的上限（否则老设备永远排第一）。
	WHistoryCap = 30
	// WLevelMatch 级别匹配分。
	WLevelMatch = 10
	// WKnowledge 知识命中的满分。
	WKnowledge = 25
	// WCentralityPerLink 每两跳入链的分。
	WCentralityPerLink = 8
	// WCentralityCap 中心度上限。
	WCentralityCap = 24
)

// rootCauseProximityWeights 是拓扑邻近衰减：距离越近越可能是根因
// （因果方向通常 上游 → 下游）。
//
// 距离 0（锚点自己）刻意**不吃**邻近分：它靠 active / history 拿分，否则锚点
// 永远第一，而"上游交换机才是原因、锚点只是受害者"这种最常见的现场结论就永远
// 排不出来。
var rootCauseProximityWeights = map[int]int{
	0: 0,
	1: 15,
	2: 10,
	3: 6,
}

// WProximityFar 是距离 >= 4 的邻近分。
const WProximityFar = 2

const (
	// WRecency24h 最近一次同轴故障在 24h 内。
	WRecency24h = 12
	// WRecency7d 最近一次在 7 天内。
	WRecency7d = 8
	// WRecency30d 最近一次在 30 天内。
	WRecency30d = 4
)

// ---------------------------------------------------------------------------
// 六、预算表（设计 §4.6）：兜底候选不该看起来像结论
// ---------------------------------------------------------------------------

// RootCauseMaxScore 是刻度的**上限**，恒 100。响应里必须与 score 同时出现。
//
// 消费方硬规则：百分比 = score / max_score。**代码里读字段，不要写死 100。**
const RootCauseMaxScore = 100

// rootCauseBudget 是每个证据等级的"这一档证据值多少分"。
//
// 它解决了一个用"占比"表达不了的问题：若 score 恒为 100，`family_only` 只有
// 1 条候选 → 它的贡献值是 100 → 前端画出来就是"100% 确定，原因是这个族"。这是
// **把未知伪装成确定**。有了预算，同一条兜底候选的贡献值是 20，`unclassified`
// 是 10，消费方算出的百分比一眼就是"这条诊断只值 20 分的证据量"。
//
// 预算同时给了 T-47 一个**可调单点**：调强弱只改这张表，
// `Σ contribution == score` 的不变式不受影响（allocateContributions 把预算当
// 参数，与 n 无关）。
var rootCauseBudget = map[RetrievalMode]int{
	ModeKnowledge:       100,
	ModeMatchedTopology: 100,
	ModeMatchedLocal:    80,
	ModeTopologyOnly:    60,
	ModeTemplateOnly:    40,
	ModeFamilyOnly:      20,
	ModeUnclassified:    10,
}

// RootCauseBudgetOf 返回某个证据等级的预算；未知取值返回 0（调用方据
// IsRetrievalMode 先拒，0 会让 allocateContributions panic，不会静默出错）。
func RootCauseBudgetOf(mode RetrievalMode) int {
	if v, ok := rootCauseBudget[mode]; ok {
		return v
	}
	return 0
}

// ---------------------------------------------------------------------------
// 七、容量上限与常量（没有任何一个 "5" 落在 SQL 或 struct tag 里）
// ---------------------------------------------------------------------------

const (
	// RootCauseMaxN 是 Top-5 的那个 5。算法与 n 无关，T-47 要全量排名改这里。
	RootCauseMaxN = 5
	// RootCauseMaxEvidence 是一条症状最多取多少条证据设备。
	RootCauseMaxEvidence = 50
	// RootCauseMaxDevices 是参与同码历史查询的设备集合上限（防 depth 过大把
	// 半个路段拉进来）。超出时按 distance 升序截断并记 degraded。
	RootCauseMaxDevices = 60
	// RootCauseActiveIncidentLimit 是"这些设备上现在响的是哪几条"的上限。
	RootCauseActiveIncidentLimit = 50
	// RootCauseScoringVersion 是权重表版本，进响应体（T-47 按版本分批统计）。
	RootCauseScoringVersion = "rc-v1"
	// RootCauseMinDepth / RootCauseMaxDepth 是 depth 参数的合法窗口。
	RootCauseMinDepth = 1
	RootCauseMaxDepth = 5
	// RootCauseEvidencePerCandidate 是一条候选最多挂多少条出处。
	RootCauseEvidencePerCandidate = 3
)

// RootCauseHistoryWindow 是同轴历史回望窗口（**时长**，不做日切：日切会让同一份
// 数据在跨零点时算出不同的次数）。
const RootCauseHistoryWindow = 90 * 24 * time.Hour

// ---------------------------------------------------------------------------
// 八、degraded 原因闭集（人读：这条诊断为什么弱）
// ---------------------------------------------------------------------------

// 名字一旦进响应体就是契约（T-47 按它分组统计"为什么弱"），所以集中定义。
const (
	// DegradedNoHistory 没有找到任何同轴历史。
	DegradedNoHistory = "no_history"
	// DegradedTopology 拓扑不可用（端口未装配 / 锚点无 node_id / 走图失败 /
	// 邻居映射不出资源）。设计 §2.5 与 §五 流程图里的那个名字就是它 ——
	// §9.2 的示例 JSON 写作 "no_topology"，同一件事只保留一个取值。
	DegradedTopology = "topology_unavailable"
	// DegradedTemplateUnavailable 模板停用 / 软删 / 码解析不出。
	DegradedTemplateUnavailable = "template_unavailable"
	// DegradedFamilyUnclassified 连故障族都没有（存量行 fault_family=''）。
	DegradedFamilyUnclassified = "family_unclassified"
	// DegradedKnowledgeUnavailable 知识端口返回了错误（**查不了 ≠ 没命中**）。
	DegradedKnowledgeUnavailable = "knowledge_unavailable"
	// DegradedDevicesCapped 设备集合被 RootCauseMaxDevices 截断。
	DegradedDevicesCapped = "devices_capped"
	// DegradedEvidenceCapped 症状证据设备被 RootCauseMaxEvidence 截断。
	DegradedEvidenceCapped = "evidence_capped"
	// DegradedSymptomEvidenceUnavailable 症状证据读不出来（端口未装配 / 查询失败），
	// 只能退回锚点设备一条 —— 轴仍然是族，但设备集合不完整。
	DegradedSymptomEvidenceUnavailable = "symptom_evidence_unavailable"
)

// ---------------------------------------------------------------------------
// 九、DTO（响应形状，设计 §9.1/§9.2）
// ---------------------------------------------------------------------------

// RootCauseView 是 GET /diagnosis/root-causes 的响应体。
//
// 七段结构：候选 / 因子 / 出处 / score / max_score / mode / degraded。**只增字段**
// 是后续演进的红线（T-47 会往里加评测用的键，不得改既有键的语义）。
type RootCauseView struct {
	IncidentID uint64 `json:"incident_id"`
	// AnchorResourceID 是锚点设备（告警的 labels.resource_id）。定位不到 → 403，
	// 不兜底（没有设备就没有拓扑起点，自证候选也失去唯一的事实锚点）。
	AnchorResourceID uint64 `json:"anchor_resource_id"`
	// Axis 是匹配轴：`fault_code`（设备告警锚点）/ `fault_family`（症状锚点）。
	// **它必须在响应体里** —— T-47 判断历史数据口径的唯一依据。
	Axis string `json:"axis"`
	// FaultCode 是规则模板 code；症状锚点 / 码解析失败时为空串。
	FaultCode string `json:"fault_code"`
	// FaultFamily 是 6 值闭集之一；存量行为空串（= 未归类）。
	FaultFamily string `json:"fault_family"`
	// RetrievalMode 是 7 值闭集之一（见 ModeXxx）。
	RetrievalMode string `json:"retrieval_mode"`
	// Score 是本次诊断的**总分**（= 预算表给的那一档），与 MaxScore 一起才完整。
	Score int `json:"score"`
	// MaxScore 是刻度上限（恒 RootCauseMaxScore）。**不许写死 100**。
	MaxScore int `json:"max_score"`
	// CandidatesTotal 是截断**前**的候选总数（诚实披露"还有几条没进来"）。
	CandidatesTotal int `json:"candidates_total"`
	// ScoringVersion 是权重表版本，金标集按它分批（不同批不得混算）。
	ScoringVersion string `json:"scoring_version"`
	// GeneratedAt 是生成时刻（RFC3339 带本地偏移）。T-47 记录**生成时**的
	// retrieval_mode / axis，而不是事后重算 —— 模板一经停用，同一条历史告警
	// 的证据等级就会漂移（设计 R-7）。
	GeneratedAt string `json:"generated_at"`
	// Degraded 是"这条诊断为什么弱"。score < max_score 时**必非空**；
	// 反之非空不一定说明分低（knowledge_unavailable 是旁路失败，不影响等级）。
	Degraded []string `json:"degraded"`
	// Candidates 是 Top-N（1..RootCauseMaxN），**永不空集**。
	Candidates []RootCauseCandidate `json:"candidates"`
}

// RootCauseCandidate 是榜上的一行。
//
// 两套刻度在这里汇合：`RawScore`（原始因子分，可 > 100）与 `Contribution`
// （在 score 里占的份数，Σ == score）。**两者不可相除、不可混用**。
type RootCauseCandidate struct {
	Rank         int    `json:"rank"`
	ResourceID   uint64 `json:"resource_id"`
	ResourceCode string `json:"resource_code"`
	ResourceName string `json:"resource_name"`
	ResourceType string `json:"resource_type"`
	// Distance 是到锚点的跳数：0 = 锚点自己，>0 = 拓扑邻居，
	// **-1 = 该设备不在本次拓扑集合里**（知识候选指向的域外设备）。
	// 用 -1 而不是 0：0 的语义是"就是它"，那是一个很强的结论。
	Distance int `json:"distance"`
	// Axis 与视图同值（候选级也带，方便按行判断口径，不必回看外层）。
	Axis string `json:"axis"`
	// FaultCode 只在 axis=fault_code 时有值；族轴的候选为空串（轴已说明原因）。
	FaultCode   string `json:"fault_code"`
	FaultFamily string `json:"fault_family"`
	Title       string `json:"title"`
	// Basis 是这一条的出处等级（BasisXxx 闭集）。
	Basis string `json:"basis"`
	// Factors 是**可复算**的前提：T-47 拿它重算 RawScore 并比对。
	// Σ Factors[i].Value == RawScore 是构造保证，不是巧合。
	Factors []CandidateFactor `json:"factors"`
	// Evidence 是出处。basis ∈ {template, family, incident_only} 时**禁止**出现
	// 历史类型的出处（它没有历史），见 root_cause_merge.go 的断言。
	Evidence []CandidateEvidence `json:"evidence"`
	// RawScore 是原始因子分（排序与分比例用）。
	RawScore int `json:"raw_score"`
	// Contribution 是份数，Σ Contribution == Score（分配函数内部断言）。
	Contribution int `json:"contribution"`
}

// CandidateFactor 是一个因子及其取值（整数，全程无浮点）。
type CandidateFactor struct {
	ID    string `json:"id"`
	Value int    `json:"value"`
}

// CandidateEvidence 是一条出处。四种 kind：
//
//	active_incident   IncidentID 非 0，OccurredAt = 首次触发时间
//	fault_history     Count = 窗口内次数，OccurredAt = 最近一次
//	topology_neighbour Ref = 邻居上的 rule 原文
//	knowledge         Ref = 知识条目的可点击引用（T-45 的 entry_code + 段落锚）
type CandidateEvidence struct {
	Kind       string `json:"kind"`
	IncidentID uint64 `json:"incident_id,omitempty"`
	ResourceID uint64 `json:"resource_id,omitempty"`
	Ref        string `json:"ref"`
	Count      int    `json:"count,omitempty"`
	OccurredAt string `json:"occurred_at,omitempty"`
}
