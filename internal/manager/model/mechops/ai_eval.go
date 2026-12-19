package mechops

// ---------------------------------------------------------------------------
// T-46 / T-47 诊断线（AI 线）——第 40、41 张表 + 五个闭集 + 参数 JSON 编解码
//
// 这个文件里**只有**常量、实体与纯函数：没有 IO、没有 SQL、没有派生比率。
// 判定（verdict 三态）在 biz/mechops/ai_eval_uc.go，因为那里才有"算不出时
// 该怎么说话"的上下文，而 model 只负责"数据长什么样"。
//
// 五条口径写在这里，改之前先读：
//
//  1. **两张表都没有 delete_marker**。`mechops_anomaly_models` 的终态是
//     `retired`（不是删除），`mechops_anomaly_results` 是 append-only（端口
//     只有 Insert/Get/List，没有 Update、没有 Delete）。项目铁律「唯一索引
//     收尾 delete_marker」的例外就是"没有删除动作的表"（同
//     mechops_performance_snapshots / mechops_report_runs）。
//  2. **`stage` 闭集与 T-19 的规则生命周期同值**（governance_uc.go 的
//     StageShadow 等）。model 不能 import biz，所以字符串在这里重声明一份，
//     biz 侧有一条用例断言两边逐值相等 —— 两边漂了会在测试里红，而不是在
//     报表里出现一个没人认识的阶段名。
//  3. **`score` 是可空整数千分比（bp）**。`NULL` = 不可计算（分母为 0 /
//     没有金标集 / 标注不足）。**绝不用 0 表达"算不出"** —— 0 会被读成
//     "压缩比 0%，归并没用"。
//  4. **`verdict` 只有三个值**，且 `verdict == unverified ⟺ score == NULL` 是
//     biz 侧 buildResult 的 panic 守卫（不是这里的约定）。
//  5. **`params_json` 变了就 `model_version + 1`**：旧结果按版本分批不混算
//     （同 root_cause.go 的 scoring_version 口径）。`params_hash` 是
//     params_json 的 sha256 前 16 字节（hex 32 字符）——"指标可复现"要能证明
//     两次用的是同一份参数。
// ---------------------------------------------------------------------------

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 一、模型编码与 kind / stage 闭集
// ---------------------------------------------------------------------------

const (
	// AnomalyModelCodeMerge 是 T-46 告警归并影子模型的 model_code。
	AnomalyModelCodeMerge = "merge.fa_time_text.v1"
	// AnomalyModelCodeRootCauseQuality 是 T-47 根因质量模型的 model_code。
	AnomalyModelCodeRootCauseQuality = "rootcause.quality.v1"
)

// kind 闭集（2 值）。任务分解 §4.4 把两条 AI 线分成这两类。
const (
	// AnomalyKindMerge 告警归并（FR-603）。
	AnomalyKindMerge = "merge"
	// AnomalyKindRootCause 根因排序与贡献值（FR-604）。
	AnomalyKindRootCause = "rootcause"
)

// allAnomalyKinds 是 kind 闭集，顺序即报表里的固定顺序。
var allAnomalyKinds = []string{AnomalyKindMerge, AnomalyKindRootCause}

// AllAnomalyKinds 返回 kind 闭集副本（调用方 append 不会改到这里）。
func AllAnomalyKinds() []string {
	out := make([]string, len(allAnomalyKinds))
	copy(out, allAnomalyKinds)
	return out
}

// IsAnomalyKind 报告 v 是否属于 kind 闭集。
func IsAnomalyKind(v string) bool {
	for _, k := range allAnomalyKinds {
		if k == v {
			return true
		}
	}
	return false
}

// stage 闭集。**与 biz/mechops/governance_uc.go 的 Stage* 逐值相同** —— 同一个
// 仓库里不能有两套"影子/灰度/全量"的字符串，否则报表与权限页会各说一套。
//
// 本期 `stage` **只会是 shadow**：`ensureAnomalyModels` 只种 shadow，且本期
// 零写端点（转正与回滚留给 T-48）。
const (
	// AnomalyStageCandidate 候选（T-19 的 StageCandidate 同值）。
	AnomalyStageCandidate = "candidate"
	// AnomalyStageShadow 影子运行（T-19 的 StageShadow 同值）。
	AnomalyStageShadow = "shadow"
	// AnomalyStageCanary 灰度（T-19 的 StageCanary 同值）。
	AnomalyStageCanary = "canary"
	// AnomalyStageActive 全量（T-19 的 StageActive 同值）。
	AnomalyStageActive = "active"
	// AnomalyStageRetired 已退场（T-19 的 StageRetired 同值）。**终态**。
	AnomalyStageRetired = "retired"
)

// allAnomalyStages 是 stage 闭集（顺序 = T-19 的状态机顺序）。
var allAnomalyStages = []string{
	AnomalyStageCandidate, AnomalyStageShadow, AnomalyStageCanary,
	AnomalyStageActive, AnomalyStageRetired,
}

// AllAnomalyStages 返回 stage 闭集副本。
func AllAnomalyStages() []string {
	out := make([]string, len(allAnomalyStages))
	copy(out, allAnomalyStages)
	return out
}

// IsAnomalyStage 报告 v 是否属于 stage 闭集。
func IsAnomalyStage(v string) bool {
	for _, s := range allAnomalyStages {
		if s == v {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 二、subject_type 闭集（4 值）
// ---------------------------------------------------------------------------

const (
	// AnomalySubjectMergeDay 归并日汇总（T-46 唯一写入的 subject_type）。
	AnomalySubjectMergeDay = "merge_day"
	// AnomalySubjectRootCauseQualityDay 根因质量日汇总（T-47 唯一写入的）。
	AnomalySubjectRootCauseQualityDay = "rootcause_quality_day"
	// AnomalySubjectEval 金标集跑批（**T-48 的种子资产**；本期没有任何写入路径）。
	//
	// 求解器护栏：T-46/T-47 的代码**只能写两个 *_day**。往 eval 写行的路径
	// 本期不存在 —— 这不是纪律，是"没有那个函数"。
	AnomalySubjectEval = "eval"
	// AnomalySubjectEvalCase 单条证据卡（**T-48**）。
	AnomalySubjectEvalCase = "eval_case"
)

// allAnomalySubjectTypes 是 subject_type 闭集，顺序即展示顺序。
var allAnomalySubjectTypes = []string{
	AnomalySubjectMergeDay, AnomalySubjectRootCauseQualityDay,
	AnomalySubjectEval, AnomalySubjectEvalCase,
}

// AllAnomalySubjectTypes 返回 subject_type 闭集副本。
func AllAnomalySubjectTypes() []string {
	out := make([]string, len(allAnomalySubjectTypes))
	copy(out, allAnomalySubjectTypes)
	return out
}

// IsAnomalySubjectType 报告 v 是否属于 subject_type 闭集。
func IsAnomalySubjectType(v string) bool {
	for _, s := range allAnomalySubjectTypes {
		if s == v {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 三、verdict 三态闭集与 verdict_reason 闭集
// ---------------------------------------------------------------------------

const (
	// VerdictPass 达标（**必须有 score**，且 score >= target）。
	VerdictPass = "pass"
	// VerdictFail 不达标（**必须有 score**，且 score < target）。
	VerdictFail = "fail"
	// VerdictUnverified 未验证（**score 必须为 NULL**）。
	//
	// 它不是"失败"，也不是"通过"：它是"这个指标现在证明不了"。产品设计 §7.2 与
	// 任务分解 R-09 都授权了这个写法（"未达 200 条按「未验证」交付，不伪造通过"）。
	VerdictUnverified = "unverified"
)

// allVerdicts 是 verdict 三态闭集。
var allVerdicts = []string{VerdictPass, VerdictFail, VerdictUnverified}

// AllVerdicts 返回 verdict 闭集副本。
func AllVerdicts() []string {
	out := make([]string, len(allVerdicts))
	copy(out, allVerdicts)
	return out
}

// IsVerdict 报告 v 是否属于 verdict 闭集。
func IsVerdict(v string) bool {
	for _, x := range allVerdicts {
		if x == v {
			return true
		}
	}
	return false
}

// verdict_reason 闭集（8 值）。名字一旦进响应体就是契约（T-48 的闸门按它判）。
const (
	// VerdictReasonOK 达标且算得出。
	VerdictReasonOK = "ok"
	// VerdictReasonMetricBelowTarget 算得出但不达标。
	VerdictReasonMetricBelowTarget = "metric_below_target"
	// VerdictReasonNoSamples 分母为 0（窗口内没有样本）。
	VerdictReasonNoSamples = "no_samples"
	// VerdictReasonTruncatedWindow 单次扫描被硬上限截断 → 比率只是下界，
	// **不能用下界判达标**（同 T-18 的截断立场：不静默）。
	VerdictReasonTruncatedWindow = "truncated_window"
	// VerdictReasonInsufficientLabels 标注不足 200 条（误合并）。
	VerdictReasonInsufficientLabels = "insufficient_labels"
	// VerdictReasonNoGoldenSet 没有金标集（Top-5）。
	VerdictReasonNoGoldenSet = "no_golden_set"
	// VerdictReasonGoldenSetTooSmall 金标集存在但不足 min_golden_cases。
	VerdictReasonGoldenSetTooSmall = "golden_set_too_small"
	// VerdictReasonUnknownMetric (kind, subject_type) 没有定义口径。
	VerdictReasonUnknownMetric = "unknown_metric"
)

// allVerdictReasons 是 verdict_reason 闭集。
var allVerdictReasons = []string{
	VerdictReasonOK, VerdictReasonMetricBelowTarget, VerdictReasonNoSamples,
	VerdictReasonTruncatedWindow, VerdictReasonInsufficientLabels,
	VerdictReasonNoGoldenSet, VerdictReasonGoldenSetTooSmall,
	VerdictReasonUnknownMetric,
}

// AllVerdictReasons 返回 verdict_reason 闭集副本。
func AllVerdictReasons() []string {
	out := make([]string, len(allVerdictReasons))
	copy(out, allVerdictReasons)
	return out
}

// IsVerdictReason 报告 v 是否属于 verdict_reason 闭集。
func IsVerdictReason(v string) bool {
	for _, r := range allVerdictReasons {
		if r == v {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 四、参数（params_json）与它们的哈希
// ---------------------------------------------------------------------------

// 参数默认值。**它们进 params_json（数据），不是代码里的隐式常量** —— 两周
// 影子期就是用来定这些数的，改它们 = model_version + 1。
const (
	// DefaultMergeWindowSeconds 归并的翻滚窗宽度（10 分钟，与 SymptomWindowSeconds
	// 同值 —— 两个时间口径若不同，同一份数据会跑出两个桶）。
	DefaultMergeWindowSeconds = 600
	// DefaultMergeMinSimBP 簇内成员与代表的词面相似度下限（600‰ = 0.60）。
	DefaultMergeMinSimBP = 600
	// DefaultMergeMaxClusterCodes 簇内允许的不同 fault_code 上限。
	//
	// 2 而不是无限：一次归并最多把两种故障当成一件事，第三种自成簇 —— 这是
	// 防"用误合并换压缩比"的第三道。
	DefaultMergeMaxClusterCodes = 2
	// DefaultQualityTargetTop5BP Top-5 命中率的达标线（800‰ = 80%）。
	DefaultQualityTargetTop5BP = 800
	// DefaultQualitySamplesPerRun 每拍重算几条告警的根因（单次上限）。
	DefaultQualitySamplesPerRun = 50
	// DefaultQualityMinGoldenCases 金标集的最小可用规模（200 条，PRD 原文）。
	DefaultQualityMinGoldenCases = 200
)

// MergeParams 是归并模型 params_json 的形状（T-46）。
//
// 字段顺序即 JSON 键顺序（struct 序列化是确定性的）—— params_hash 的可复现
// **依赖**于这一点，所以不要改成 map。
type MergeParams struct {
	// WindowSeconds 翻滚窗宽度（秒）。必须等于 SymptomWindowSeconds：
	// 分桶委托 SymptomBucket，两者不一致会让桶宽与参数说两套。
	WindowSeconds int `json:"window_seconds"`
	// MinSimBP 词面相似度下限（整数千分比）。
	MinSimBP int `json:"min_sim_bp"`
	// MaxClusterCodes 簇内不同 fault_code 上限。
	MaxClusterCodes int `json:"max_cluster_codes"`
}

// Normalize 补齐缺省值并夹住非法取值。
//
// 为什么"缺省即默认"而不是报错：params_json 是运维/算法两周后要调的数据，
// 一个手改漏了键的行不该让整条影子链停摆 —— 但**非法值也不会被当成 0**：
// min_sim_bp=0 会让"任何两条都能并"变成合法配置，那是最坏的方向。
func (p MergeParams) Normalize() MergeParams {
	if p.WindowSeconds <= 0 {
		p.WindowSeconds = DefaultMergeWindowSeconds
	}
	if p.MinSimBP <= 0 || p.MinSimBP > 1000 {
		p.MinSimBP = DefaultMergeMinSimBP
	}
	if p.MaxClusterCodes <= 0 {
		p.MaxClusterCodes = DefaultMergeMaxClusterCodes
	}
	return p
}

// MarshalJSON 让零值也能序列化出缺省值（写种子时用到）。
func (p MergeParams) MarshalJSON() ([]byte, error) {
	type plain MergeParams
	return json.Marshal(plain(p.Normalize()))
}

// JSON 是 params_json 的规范文本（缺省补齐后）。
func (p MergeParams) JSON() string {
	b, err := json.Marshal(p.Normalize())
	if err != nil {
		return "{}"
	}
	return string(b)
}

// Hash 是 params_json 的 sha256 前 16 字节（hex，32 字符）。
//
// "指标可复现"要能证明两次用的是同一份参数：params_json 本身可读，但把它的
// 摘要摆进 payload，任何人拿 payload 里的 params 重算一遍就能确认是同一份。
func (p MergeParams) Hash() string { return hashParams(p.Normalize()) }

// ParseMergeParams 从 params_json 解出参数；坏 JSON / 缺键一律走缺省（同 Normalize）。
func ParseMergeParams(raw string) MergeParams {
	var p MergeParams
	if s := strings.TrimSpace(raw); s != "" {
		_ = json.Unmarshal([]byte(s), &p)
	}
	return p.Normalize()
}

// QualityParams 是根因质量模型 params_json 的形状（T-47）。
type QualityParams struct {
	// TargetTop5BP Top-5 命中率达标线（整数千分比）。
	TargetTop5BP int `json:"target_top5_bp"`
	// SamplesPerRun 每拍重算根因的告警条数上限（单拍成本闸）。
	SamplesPerRun int `json:"samples_per_run"`
	// MinGoldenCases 金标集最小可用规模。
	MinGoldenCases int `json:"min_golden_cases"`
}

// Normalize 补齐缺省值（同 MergeParams.Normalize 的理由）。
func (p QualityParams) Normalize() QualityParams {
	if p.TargetTop5BP <= 0 || p.TargetTop5BP > 1000 {
		p.TargetTop5BP = DefaultQualityTargetTop5BP
	}
	if p.SamplesPerRun <= 0 {
		p.SamplesPerRun = DefaultQualitySamplesPerRun
	}
	if p.SamplesPerRun > 500 {
		// 单拍上限硬闸：每条告警要跑一次拓扑 BFS + 两次告警查询，500 条已经是
		// 分钟级。把它做参数是为了让"要不要多算几条"可以两周后调，而不是让
		// 一次 GET 把 DB 拖死。
		p.SamplesPerRun = 500
	}
	if p.MinGoldenCases <= 0 {
		p.MinGoldenCases = DefaultQualityMinGoldenCases
	}
	return p
}

// MarshalJSON 让零值也能序列化出缺省值。
func (p QualityParams) MarshalJSON() ([]byte, error) {
	type plain QualityParams
	return json.Marshal(plain(p.Normalize()))
}

// JSON 是 params_json 的规范文本。
func (p QualityParams) JSON() string {
	b, err := json.Marshal(p.Normalize())
	if err != nil {
		return "{}"
	}
	return string(b)
}

// Hash 是 params_json 的 sha256 前 16 字节（hex，32 字符）。
func (p QualityParams) Hash() string { return hashParams(p.Normalize()) }

// ParseQualityParams 从 params_json 解出参数（坏 JSON 走缺省）。
func ParseQualityParams(raw string) QualityParams {
	var p QualityParams
	if s := strings.TrimSpace(raw); s != "" {
		_ = json.Unmarshal([]byte(s), &p)
	}
	return p.Normalize()
}

// hashParams 求一个参数结构的规范 JSON 的 sha256 前 16 字节。
//
// 取前 16 字节（32 hex）而不是全长 64：它是给人贴在 payload 里做"同一份参数"
// 的肉眼比对用的，32 字符已经远超碰撞需要，而 64 字符在报表里要折行。
func hashParams(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// ---------------------------------------------------------------------------
// 五、表 40：mechops_anomaly_models（模型注册表）
// ---------------------------------------------------------------------------

// AnomalyModel 一行 = 一个算法模型的注册信息（参数、版本、阶段）。
//
// 三条结构性决定：
//
//  1. **`stage_entered_at` 是"影子 2 周"的唯一计时起点**，所以"重部署会不会
//     把两周清零"是一个真问题。答案是不会：`ensureAnomalyModels` 只在行不存在
//     时写它，行已存在则**不动**（同 BackfillReviewDueAt 的幂等口径）。
//  2. **`enabled=false` 只让 worker 不跑，报表照出**（历史结果还在，不假装
//     没发生）。它是运维侧的止损旋钮（回滚配方：一条 UPDATE，下一拍生效）。
//  3. **没有 delete_marker**：模型的终态是 `retired`，不是删除。
type AnomalyModel struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`

	// ModelCode 是**唯一键**（`uk_anomaly_model`）。
	ModelCode string `gorm:"column:model_code;size:64;not null;uniqueIndex:uk_anomaly_model" json:"model_code"`
	// Kind 是 kind 闭集之一。
	Kind string `gorm:"column:kind;size:16;not null" json:"kind"`
	// Stage 是 stage 闭集之一（本期恒 shadow）。
	Stage string `gorm:"column:stage;size:16;not null;default:'shadow'" json:"stage"`
	// StageEnteredAt 是进入当前阶段的时刻（"影子 2 周"从这里算）。
	StageEnteredAt time.Time `gorm:"column:stage_entered_at;not null" json:"stage_entered_at"`
	// ModelVersion 参数版本号：params_json 一变就 +1，旧结果按版本分批不混算。
	ModelVersion int `gorm:"column:model_version;not null;default:1" json:"model_version"`
	// ParamsJSON 是参数（归并 / 质量两种形状，由 kind 决定）。
	ParamsJSON string `gorm:"column:params_json;type:text;not null" json:"params_json"`
	// ParamsHash 是 ParamsJSON 的 sha256 前 16 字节（hex 32 字符）。
	ParamsHash string `gorm:"column:params_hash;size:64;not null;default:''" json:"params_hash"`
	// Enabled=false → worker 不跑；报表照出。
	Enabled bool `gorm:"column:enabled;not null;default:true" json:"enabled"`

	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

// TableName pins the physical name (a rename would make AutoMigrate create a
// second table and orphan the first).
func (AnomalyModel) TableName() string { return "mechops_anomaly_models" }

// MergeParams 解出归并参数（kind != merge 时也照解，只是没人用）。
func (m AnomalyModel) MergeParams() MergeParams { return ParseMergeParams(m.ParamsJSON) }

// QualityParams 解出质量参数。
func (m AnomalyModel) QualityParams() QualityParams { return ParseQualityParams(m.ParamsJSON) }

// InShadow 报告该模型当前是否在影子期（本期恒真）。
func (m AnomalyModel) InShadow() bool { return m.Stage == AnomalyStageShadow }

// ---------------------------------------------------------------------------
// 六、表 41：mechops_anomaly_results（结果，append-only）
// ---------------------------------------------------------------------------

// AnomalyResult 一行 = 一个模型 × 一个 subject × 一次计算的结论。
//
// 三条结构性性质（端口只有 Insert/Get/List，没有 Update、没有 Delete）：
//
//  1. **一个 subject 只会有一行，且不可改**（`uk_anomaly_result`） →
//     "指标可复现"意味着"重算必须给出同一个数"，而不是"我改一下让它达标"；
//  2. 重跑（迁移、重启、补算）不会产生第二行，也不会把旧数字覆盖成新数字
//     （写入是 ON CONFLICT DO NOTHING）；
//  3. 若重算得到的 payload 与已落库的那行不同，那是**算法不确定性**的 bug
//     （不是"数据更新了"）—— 报表的 `replay.mismatch` 抓它。
type AnomalyResult struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	// ModelID 指向 mechops_anomaly_models.id。**不建外键**（项目惯例：全库无 FK）。
	ModelID uint64 `gorm:"column:model_id;not null;uniqueIndex:uk_anomaly_result,priority:1" json:"model_id"`
	// ModelVersion 是**故意冗余**的列：结果行不看当前模型版本就能回答"这行是
	// 哪个版本算的"（查询谓词落列，同 knowledge_entries.fault_family 的理由）。
	ModelVersion int `gorm:"column:model_version;not null" json:"model_version"`
	// SubjectType 是 subject_type 闭集之一。
	SubjectType string `gorm:"column:subject_type;size:24;not null;uniqueIndex:uk_anomaly_result,priority:2" json:"subject_type"`
	// SubjectID：`*_day` 是日窗口起点的 unix 秒；eval 是跑批 id；eval_case 是序号。
	SubjectID uint64 `gorm:"column:subject_id;not null;uniqueIndex:uk_anomaly_result,priority:3" json:"subject_id"`
	// Score 是**主指标的整数千分比（bp，0..1000）**，NULL = 不可计算。
	//
	// 口径由 (kind, subject_type) 唯一决定（biz 的 AnomalyScoreOf 是唯一出处）。
	// 它的可空性不是可选项：0 与 NULL 必须可分（"压缩比 0%"与"算不出"）。
	Score *int `gorm:"column:score" json:"score"`
	// Verdict 是 verdict 三态闭集之一。
	Verdict string `gorm:"column:verdict;size:16;not null;default:'unverified'" json:"verdict"`
	// VerdictReason 是 verdict_reason 闭集之一。
	VerdictReason string `gorm:"column:verdict_reason;size:64;not null;default:'no_samples'" json:"verdict_reason"`
	// PayloadJSON 是**可复算的计数集**（簇明细、证据计数都放这里）。
	PayloadJSON string `gorm:"column:payload_json;type:text;not null" json:"payload_json"`
	// RanAt 是计算时刻（**唯一允许 time.Now() 落到的地方**）。
	RanAt time.Time `gorm:"column:ran_at;not null" json:"ran_at"`

	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
}

// TableName pins the physical name.
func (AnomalyResult) TableName() string { return "mechops_anomaly_results" }

// ---------------------------------------------------------------------------
// 七、日窗口与 subject_id 的换算（**唯一一处定义**）
// ---------------------------------------------------------------------------

// SubjectIDOfDay 把日窗口起点换成 subject_id（unix 秒）。
//
// 为什么用"日窗口起点的 unix 秒"而不是 `2026-12-11` 这种字符串键：subject_id
// 是 uint64，能与 `eval` 的跑批 id / `eval_case` 的序号共用一个列而不需要
// 第二列；而字符串日键在跨时区时会变成两个键（本地与 UTC 各一份）。
//
// 负时间戳（1970 之前）返回 0 —— 0 在本表里不是合法 subject_id（自增主键从 1
// 开始，日窗口起点也不可能是 1970-01-01T00:00:00Z 的整秒...除非是 UTC 那一天，
// 所以真正的守卫是调用方只传"本地自然日 00:00"）。
func SubjectIDOfDay(dayStart time.Time) uint64 {
	if dayStart.IsZero() {
		return 0
	}
	sec := dayStart.Unix()
	if sec <= 0 {
		return 0
	}
	return uint64(sec)
}

// DayStartOfSubject 是 SubjectIDOfDay 的逆（按 loc 打标签）。
//
// subject_id == 0 → 零值（调用方据此判"没有数据"，不要当 1970 年）。
func DayStartOfSubject(subjectID uint64, loc *time.Location) time.Time {
	if subjectID == 0 {
		return time.Time{}
	}
	if loc == nil {
		loc = time.Local
	}
	return time.Unix(int64(subjectID), 0).In(loc)
}
