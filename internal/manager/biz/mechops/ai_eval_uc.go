package mechops

// ---------------------------------------------------------------------------
// T-46 / T-47 诊断线（AI 线）—— 归并影子（FR-603）与根因质量（FR-604）
//
// ## 本文件的分区（**唯一的载体**，改之前先读这一段）
//
//	§0 共享基底    AnomalyScoreOf / buildResult 的 verdict 三态断言 /
//	               subject_id 与日窗口 / replayHash / goldenCasesOf / 窗口与
//	               not-wired 的统一入口。**签名冻结**（T46-1 定，T47-x 只调用）。
//	§1 归并影子    clusterMerges / mergeSimilarityBP / evaluateMisMerge /
//	               mergeStageVerdict / MergeShadowReport / MergeShadowOnce /
//	               RunMergeShadowLoop。**只有 T46-2 / T46-3 写这一节**。
//	§2 质量与复算  RecomputeRootCauseView / rootCauseWeightsOf / evaluateTop5 /
//	               RootCauseQualityOnce / RunRootCauseQualityLoop。
//	               **只有 T47-1 / T47-2 / T47-3 写这一节**。
//
// 两条腿（归并 / 质量）的**写集不相交**：§0 由 T46-1 一次写全并冻结签名，
// 之后归并腿只碰 §1、质量腿只碰 §2。这就是"两条线都改同一个文件"却不会撞车
// 的全部机制（设计 §3.6-①）—— 它不是"我们小心一点"。
//
// ## 三条纪律（写进文件头，因为违反它们的后果都不报错）
//
//  1. **比率一律整数千分比（bp）**，`bp == num*1000/den`（整数除法，逐值可
//     验）。**float64 不参与任何判定** —— 这条抄自 root_cause_score.go:5 的
//     纪律："验收的硬约束是可加性，浮点累加不可能保证严格相等"。展示层要小数
//     时由消费方自己除。
//     ⚠️ 与 T-18 的 `ShadowReport`（float64）**故意不同**：T-18 的比率是给人看
//     的读数；本期的比率**要被机器判定是否达标**（`>= 500`），"49.999% 落在
//     哪一边"不能是浮点问题。这是显式偏差，不是笔误。
//  2. **无数据 ≠ 0**：`score` 是 `*int`，NULL = 不可计算。与 verdict 绑定：
//     `score == nil ⟺ verdict == "unverified"`（buildResult 里是 panic，不是约定）。
//     反例警示：把"算不出"写成 0，读的人会说"压缩比 0%，归并没用"。
//  3. **绝不用自造样本宣称达标**：产品库里 `subject_type='eval'` 的行只能由 T-48
//     的种子资产产生；本文件**没有任何路径**能往 eval 写行（写入只发生在
//     MergeShadowOnce / RootCauseQualityOnce，写的是两个 `*_day`）。而且 verdict
//     **只由产品库的数据决定** —— 报表不打"环境/测试"这类开关参数（有开关就有
//     "我打开一下看看是不是 pass"）。
//
// ## 与 T-18 症状聚合的边界（最容易做成两套并行聚类的地方）
//
//	T-18 是**事实**：真的建症状行、写 parent_id、收敛状态；身份键
//	        (fa_id, fault_family) **不含时间桶**。
//	T-46 是**度量**：只算不写，只落 mechops_anomaly_results；键是
//	        (fa_id, 10 分钟桶) + 相似度阈值。
//
// 两条链唯一的共享是 `SymptomBucket`（同一个函数 —— 两个时间口径若不同，同一份
// 数据会跑出两个桶）与 `applyDeviceIncidentScope`（同一个谓词 —— 不同源会让
// 压缩比与收敛比不可比）。数字必须同框（`comparison` 段）且**互不为输入**，
// 不得相加或相互替代。
// ---------------------------------------------------------------------------

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// §0 共享基底（T46-1 冻结签名）
// ---------------------------------------------------------------------------

const (
	// aiEvalDefaultWindow 是两条报表的默认窗口（最近 24h）。
	//
	// 与 `/symptoms/shadow` 共用 ShadowDefaultWindow / ShadowMaxWindow 两个常量
	// 而不是新造一套：同一个域里两套"报表窗口上限"会让"为什么这个端点接受
	// 8 天、那个 400"变成一个没人能回答的问题。
	aiEvalDefaultWindowHint = ShadowDefaultWindow
	// aiEvalScanLimit 是单次扫描的行数上限（与 T-18 同一个 5 万行硬闸）。
	aiEvalScanLimit = ShadowScanLimit
	// aiEvalMinLabels 是"误合并"能被证明的下限：窗口内 ≥200 条非 unknown 标注。
	//
	// 来源是任务分解 R-09 的原话："先攒 500 条标注再谈指标；**未达 200 条按
	// 「未验证」交付**，不伪造通过"。这不是我们拍的数。
	aiEvalMinLabels = 200
	// aiEvalMisMergeTargetBP 是误合并率上限（5% = 50‰）。
	aiEvalMisMergeTargetBP = 50
	// aiEvalCompressionTargetBP 是压缩比达标线（≥50% = 500‰）。
	aiEvalCompressionTargetBP = 500
	// aiEvalPreviewClusters 是报表里簇明细的默认条数上限。
	aiEvalPreviewClusters = 20
	// aiEvalShadowMinDays 是"影子 2 周"的天数（由 ShadowMinDuration 推出，
	// 不另写一个 14 —— 两个 14 会漂）。
	aiEvalShadowMinDays = int(ShadowMinDuration / (24 * time.Hour))
)

// 指标标识闭集（`AnomalyScoreOf` 的返回值）。
//
// 它是 `(kind, subject_type)` → "这个 subject 的主指标是什么"的唯一答案。
// 有它，`score` 列才有口径：`score` 是**主指标的 bp**，而不是"某个数"。
const (
	// AnomalyMetricCompression 压缩比（归并的主指标，越大越好）。
	AnomalyMetricCompression = "compression_fa_scoped_bp"
	// AnomalyMetricTop5 Top-5 命中率（根因质量的主指标，越大越好）。
	AnomalyMetricTop5 = "top5_hit_rate_bp"
)

// anomalyMetricSpec 是一个 `(kind, subject_type)` 的口径定义。
type anomalyMetricSpec struct {
	Kind        string
	SubjectType string
	Metric      string
	TargetBP    int
}

// anomalyMetricTable 是 `(kind, subject_type)` → 口径的**唯一**映射表。
//
// 缺失的组合不是"用默认值"：它是 `unknown_metric`（verdict=unverified、score=NULL）。
// 一张"填不满就猜一个"的表会让"这个 subject 到底在量什么"失去答案。
//
// ⚠️ `(merge, rootcause_quality_day)` 与 `(rootcause, merge_day)` 刻意不登记
// —— 它们是**串线的产物**（kind 与 subject_type 不匹配），必须被判成
// unknown_metric 而不是悄悄按 kind 算。
var anomalyMetricTable = []anomalyMetricSpec{
	{Kind: mechops.AnomalyKindMerge, SubjectType: mechops.AnomalySubjectMergeDay,
		Metric: AnomalyMetricCompression, TargetBP: aiEvalCompressionTargetBP},
	// 金标集跑批（T-48）走同一个口径：对金标集跑归并，量的还是压缩比。
	{Kind: mechops.AnomalyKindMerge, SubjectType: mechops.AnomalySubjectEval,
		Metric: AnomalyMetricCompression, TargetBP: aiEvalCompressionTargetBP},
	{Kind: mechops.AnomalyKindRootCause, SubjectType: mechops.AnomalySubjectRootCauseQualityDay,
		Metric: AnomalyMetricTop5, TargetBP: mechops.DefaultQualityTargetTop5BP},
	{Kind: mechops.AnomalyKindRootCause, SubjectType: mechops.AnomalySubjectEval,
		Metric: AnomalyMetricTop5, TargetBP: mechops.DefaultQualityTargetTop5BP},
	{Kind: mechops.AnomalyKindRootCause, SubjectType: mechops.AnomalySubjectEvalCase,
		Metric: AnomalyMetricTop5, TargetBP: mechops.DefaultQualityTargetTop5BP},
}

// AnomalyScoreOf 返回 `(kind, subject_type)` 的主指标与达标线。
//
// `metric == ""` 表示这个组合没有定义口径（→ `verdict_reason=unknown_metric`）。
// **口径只有这一处定义**：`score` 列的含义由此唯一决定，别在别处再写一张表。
func AnomalyScoreOf(kind, subjectType string) (metric string, targetBP int) {
	for _, s := range anomalyMetricTable {
		if s.Kind == kind && s.SubjectType == subjectType {
			return s.Metric, s.TargetBP
		}
	}
	return "", 0
}

// verdictAtLeast 是"越大越好"指标的三态判定（压缩比 / Top-5 命中率）。
//
// 返回 (score, verdict, reason)：`score == nil ⟺ verdict == unverified`。
//
// blocked 是"算得出但不该算"的原因（标注不足 / 无金标集 / 金标集太小 / 未知
// 口径）—— 它优先于"分母为 0"：两者同时成立时报更具体的那个。
//
// **truncated 一律 unverified**：截断后的比率只是**下界**，用下界判"达标"会
// 把"其实达标"判成 fail、把"其实不达标"判成 pass —— 两个方向都错，而它自己
// 看不出来（同 T-18 的截断立场：不静默）。
func verdictAtLeast(num, den, targetBP int, blocked string, truncated bool) (*int, string, string) {
	if blocked != "" {
		return nil, mechops.VerdictUnverified, blocked
	}
	if targetBP <= 0 {
		return nil, mechops.VerdictUnverified, mechops.VerdictReasonUnknownMetric
	}
	if truncated {
		return nil, mechops.VerdictUnverified, mechops.VerdictReasonTruncatedWindow
	}
	if den <= 0 {
		return nil, mechops.VerdictUnverified, mechops.VerdictReasonNoSamples
	}
	bp := num * 1000 / den
	if bp >= targetBP {
		return &bp, mechops.VerdictPass, mechops.VerdictReasonOK
	}
	return &bp, mechops.VerdictFail, mechops.VerdictReasonMetricBelowTarget
}

// verdictAtMost 是"越小越好"指标的三态判定（误合并率）。
//
// 与 verdictAtLeast 同一组不变量，只是比较方向相反。截断同样 unverified：
// 截断会让**已标注成员少的簇**被漏掉，冲突簇数被低估 —— 那会让误合并看起来
// 更好，是最危险的方向。
func verdictAtMost(num, den, limitBP int, blocked string, truncated bool) (*int, string, string) {
	if blocked != "" {
		return nil, mechops.VerdictUnverified, blocked
	}
	if limitBP <= 0 {
		return nil, mechops.VerdictUnverified, mechops.VerdictReasonUnknownMetric
	}
	if truncated {
		return nil, mechops.VerdictUnverified, mechops.VerdictReasonTruncatedWindow
	}
	if den <= 0 {
		return nil, mechops.VerdictUnverified, mechops.VerdictReasonNoSamples
	}
	bp := num * 1000 / den
	if bp <= limitBP {
		return &bp, mechops.VerdictPass, mechops.VerdictReasonOK
	}
	return &bp, mechops.VerdictFail, mechops.VerdictReasonMetricBelowTarget
}

// anomalyResultInput 是 buildResult 的入参（一次计算的**事实**，不含判定）。
type anomalyResultInput struct {
	ModelID      uint64
	ModelVersion int
	// Kind / SubjectType 决定主指标口径（AnomalyScoreOf）。
	Kind        string
	SubjectType string
	SubjectID   uint64
	// Num / Den 是主指标的原始计数（bp = Num*1000/Den）。
	Num int
	Den int
	// Blocked 是"算不出"的显式原因（空 = 没有阻塞）。
	Blocked string
	// Truncated=true → 比率只是下界 → unverified。
	Truncated bool
	// Payload 是**可复算的计数集**（落 payload_json）。
	Payload any
	// RanAt 是计算时刻（**唯一允许 time.Now() 落到的地方**）。
	RanAt time.Time
}

// buildResult 构造一行结果，并把 verdict 三态的三条不变量变成 **panic**。
//
// 三条（设计 §3.3-①）：
//
//	score == nil  ⟺  verdict == "unverified"
//	verdict == "pass"  ⟹  score != nil && *score >= target
//	verdict == "fail"  ⟹  score != nil && *score <  target
//
// 第二条是"**不能说达标**"的机读化：只要有金标集缺席、样本不足、窗口截断、
// 参数不认识中的任何一条，就走不到 pass。第三条防止"把不达标写成达标"。
//
// 为什么 panic 而不是返回 error：这三条是**程序不变式**（构造时就该成立），
// 不是用户输入能触发的东西。静默返回一行 unverified 会让"指标突然全都证明
// 不了"看起来像数据问题，而它是编码缺陷。
func buildResult(in anomalyResultInput) mechops.AnomalyResult {
	metric, target := AnomalyScoreOf(in.Kind, in.SubjectType)
	blocked := in.Blocked
	if metric == "" {
		blocked = mechops.VerdictReasonUnknownMetric
	}
	score, verdict, reason := verdictAtLeast(in.Num, in.Den, target, blocked, in.Truncated)
	res := mechops.AnomalyResult{
		ModelID:       in.ModelID,
		ModelVersion:  in.ModelVersion,
		SubjectType:   in.SubjectType,
		SubjectID:     in.SubjectID,
		Score:         score,
		Verdict:       verdict,
		VerdictReason: reason,
		PayloadJSON:   marshalJSON(in.Payload),
		RanAt:         in.RanAt,
	}
	assertResultVerdict(res, target)
	return res
}

// assertResultVerdict 是 verdict 三态的三条硬断言。
//
// 单独抽出来是为了让"报表里手工拼出来的段"也能走同一组断言（`MergeShadowReport`
// 的 compression / mis_merge / p1 段不是 buildResult 造的），否则不变量只在
// 落库那一侧成立，而验收读的是报表那一侧。
func assertResultVerdict(res mechops.AnomalyResult, targetBP int) {
	switch res.Verdict {
	case mechops.VerdictPass:
		if res.Score == nil {
			panic(fmt.Sprintf("mechops: anomaly verdict=pass with nil score (subject=%s/%d)",
				res.SubjectType, res.SubjectID))
		}
		if targetBP > 0 && *res.Score < targetBP {
			panic(fmt.Sprintf("mechops: anomaly verdict=pass but score %d < target %d", *res.Score, targetBP))
		}
	case mechops.VerdictFail:
		if res.Score == nil {
			panic(fmt.Sprintf("mechops: anomaly verdict=fail with nil score (subject=%s/%d)",
				res.SubjectType, res.SubjectID))
		}
		if targetBP > 0 && *res.Score >= targetBP {
			panic(fmt.Sprintf("mechops: anomaly verdict=fail but score %d >= target %d", *res.Score, targetBP))
		}
	case mechops.VerdictUnverified:
		if res.Score != nil {
			panic(fmt.Sprintf("mechops: anomaly verdict=unverified with score %d (must be NULL)", *res.Score))
		}
	default:
		panic("mechops: anomaly verdict out of closed set: " + res.Verdict)
	}
	if !mechops.IsVerdictReason(res.VerdictReason) {
		panic("mechops: anomaly verdict_reason out of closed set: " + res.VerdictReason)
	}
}

// replayHash 是 payload_json 的 sha256（去掉 window 与 ran_at），hex 32 字符。
//
// 用途是"指标可复现"的机读化：重算同一个日窗口，两个 hash 必须相等。它抓的
// 是**算法不确定性**（map 遍历顺序进了结果、time.Now() 进了除 ran_at 之外的
// 地方、并发写序），而不是"有人改了数字" —— 表是 append-only，改不了。
//
// 为什么去掉 window：报表窗口是**请求参数**（同一天的数据按 24h 窗与按 7d 窗
// 算出的 payload 本来就该是两份），而落库那行的 payload 里的 window 是"那个
// 日窗口"。比 hash 要回答的问题是"同一份输入、同一份参数、同一段窗口，算两
// 次结果一样吗"，所以 window 与 ran_at（时间戳）必须被排除。
//
// 实现上走 JSON round-trip + UseNumber：不重新解释数字（int64 转 float64 会
// 丢精度），而 encoding/json 对 map 的键**排序**输出，所以结果是确定性的。
func replayHash(payloadJSON string) string {
	raw := strings.TrimSpace(payloadJSON)
	if raw == "" {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return ""
	}
	delete(m, "window")
	delete(m, "ran_at")
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// evalCase 是金标集的一条（T-48 的种子资产跑出来的行，本期只读）。
type evalCase struct {
	CaseID         uint64 `json:"case_id"`
	IncidentID     uint64 `json:"incident_id"`
	ResourceID     uint64 `json:"resource_id"`
	FaultCode      string `json:"fault_code"`
	ScoringVersion string `json:"scoring_version"`
}

// goldenCasesOf 从 `subject_type='eval'` 的结果行里解析出案例。
//
// 解析失败的行**跳过**（不猜、也不当成命中）：金标集是评测的 ground truth，
// 一条读不出来的案例只能让它不计入分母 —— 把它当"未命中"会凭空压低命中率，
// 把它当"命中"就是作弊。
func goldenCasesOf(results []mechops.AnomalyResult) []evalCase {
	out := make([]evalCase, 0, len(results))
	for _, r := range results {
		raw := strings.TrimSpace(r.PayloadJSON)
		if raw == "" {
			continue
		}
		var c evalCase
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			continue
		}
		if c.IncidentID == 0 || c.ResourceID == 0 {
			continue
		}
		out = append(out, c)
	}
	return out
}

// ---------------------------------------------------------------------------
// §1 归并影子（FR-603）—— T46-2 / T46-3
// ---------------------------------------------------------------------------

// mergeCluster 是一个簇（度量产物，**不是实体** —— 它不落 alert_incidents，
// 不进 parent_id，两周影子里它只出现在 payload）。
type mergeCluster struct {
	// RepresentativeID 是代表行（构造保证：P1 优先 → first_fired_at 升序 →
	// incident_id 升序的第一条）。
	RepresentativeID uint64
	MemberIDs        []uint64
	// Codes 是簇内**去重后**的 fault_code（按首次出现顺序）。
	Codes []string
	// LevelMax 是簇内最高级别（级别只升不降，与 T-18 的 SymptomStrongerLevel 同口径）。
	LevelMax string
	// HasP1 是"簇内有 P1"。
	HasP1 bool
	// MinPairSimBP 是成员与代表的最小相似度（单成员簇记 1000 = 与自身全同）。
	MinPairSimBP int
	// Bucket 是桶起点（`(fa_id, bucket)` 是基桶键的两个硬闸之一）。
	Bucket time.Time
	// FaID / FaCode 是簇的归属（硬闸之一：不跨 FA 合并）。
	FaID   uint64
	FaCode string
	// RepTitle 是代表行的标题（相似度比较的另一端）。
	RepTitle string
	// RepLevel 是代表行的级别 —— **代表断言**用它：has_p1 的簇，代表必须是 P1。
	// 少了这一列，p1_hidden==0 会退化成恒等式（HasP1 本来就是成员算出来的），
	// 而"P1 被一条非 P1 的告警代表了"才是真正的漏报形状。
	RepLevel string
}

// clusterOutcome 是一次纯函数聚类的全部输出（报表由它派生）。
type clusterOutcome struct {
	Clusters      []mergeCluster
	Incidents     int
	FaAttributed  int
	FaUnassigned  int
	LevelUnknown  int
	IncidentsP1   int
	ClustersP1    int
	P1Hidden      int
	Truncated     bool
	SimilaritySum int
}

// clusterKey 是基桶键：**两个硬闸都在这**（不跨 FA、不跨 10 分钟翻滚窗）。
type clusterKey struct {
	faID   uint64
	bucket int64
}

// clusterKeyOf 返回一行的基桶键。
//
// `loc` 为 nil 时用**行自己的时区**（与 T-18 正式版的
// `SymptomBucket(g.earliest, g.earliest.Location())` 逐字同构）：first_fired_at
// 是进程本地时区写入的，分桶必须与写入同基准 —— 否则同一批数据在 UTC 与本地下
// 会落进不同的桶，而"压缩比昨天 542‰ 今天 480‰"没有任何解释。
func clusterKeyOf(row MergeRow, loc *time.Location) clusterKey {
	if loc == nil {
		loc = row.FirstFiredAt.Location()
	}
	return clusterKey{
		faID:   row.FaID,
		bucket: SymptomBucket(row.FirstFiredAt, loc).Unix(),
	}
}

// titleGrams 是标题的 rune 2-gram 集合。
//
// 为什么是 2-gram 而不是分词：中文标题没有空格，引词典 = 引入一个**会变**的
// 依赖（词典改了数字就变，而"指标可复现"要求同一对标题永远得同一个数）。
// 2-gram 是确定性、无依赖、可解释的。
//
// 用 `map[[2]rune]struct{}` 而不是 map[string]：不产生任何长度/编码歧义，
// 且比较是整数数组比较（比字符串比较快一个量级）。
func titleGrams(s string) map[[2]rune]struct{} {
	runes := []rune(s)
	out := make(map[[2]rune]struct{}, len(runes))
	for i := 0; i+1 < len(runes); i++ {
		out[[2]rune{runes[i], runes[i+1]}] = struct{}{}
	}
	return out
}

// mergeSimilarityBP 是两个标题的词面相似度（rune 2-gram Jaccard 的千分比）。
//
//	bp = |A∩B| * 1000 / |A∪B|      整数除法，全程无 float
//
// 空集（长度 <2 的标题）→ 0：**不给"太短所以相同"开后门** —— 那条规则会让
// "P1" 与 "P1" 无条件合并，而"1 个字的标题"恰恰是最不该被归并的那类（它不
// 携带可区分信息）。
//
// 同一对标题**永远**得同一个数（集合运算与顺序无关），这就是"可复算"的前提。
func mergeSimilarityBP(a, b string) int {
	ga, gb := titleGrams(a), titleGrams(b)
	if len(ga) == 0 || len(gb) == 0 {
		return 0
	}
	// 小集合遍历、大集合查表：|A∩B| 与遍历方向无关。
	small, large := ga, gb
	if len(small) > len(large) {
		small, large = large, small
	}
	inter := 0
	for g := range small {
		if _, ok := large[g]; ok {
			inter++
		}
	}
	union := len(ga) + len(gb) - inter
	if union <= 0 {
		return 0
	}
	return inter * 1000 / union
}

// mergeRowLevel 是一条归并输入行的级别（口径见 rowLevelOf，与 T-18 共用）。
func mergeRowLevel(row MergeRow) (string, bool) {
	return rowLevelOf(row.LevelCode, row.LabelsJSON)
}

// mergeCodeOf 是一条归并输入行的 fault_code。
//
// 解析失败（非 mechops_ 前缀 / 空 / rule=symptom）时退回**原始 rule 串**而不是
// 空串：簇内"不同 fault_code 数"的上限是防误合并的第三道，把两个不同的坏 rule
// 都算成同一个 ""（等于允许它们合并）会把那道闸门悄悄打开。退回原值只会让
// 计数更保守。
func mergeCodeOf(row MergeRow) string {
	if code, ok := FaultCodeOfRule(row.RuleKey); ok {
		return code
	}
	return strings.TrimSpace(row.RuleKey)
}

// isP1Level 判断级别字符串是否 P1。
func isP1Level(level string) bool { return level == mechops.LevelP1 }

// clusterMerges 是归并的核心：**纯函数、零 IO、零 float64**。
//
// 两个硬闸 + 一个软闸：
//
//	FA      硬闸：fa_id != 0，不跨 FA 合并；fa_id == 0 的行**不成簇**（逐条自成
//	              一簇、计入 fa_unassigned、**不进 fa_scoped 分母**）。把"我们
//	              不知道"当成"它们一样"，就是虚构收敛比（同 T-18 的立场）。
//	时间    硬闸：同一个 10 分钟对齐翻滚窗（`SymptomBucket`，**同一个函数**）。
//	              跨窗合并会让"一条持续 3 天的告警"把 3 天的行并成一条 → 压缩比
//	              可以随便刷到 99%。**这是压缩比作弊的第一号入口。**
//	相似度  软闸：簇内成员必须与**代表行**相似度 >= min_sim_bp。
//
// **为什么是代表法而不是单链接（union-find）**：单链接会**链式吞并** ——
// A≈B、B≈C 但 A≉C，最后三条成一个簇，"把几乎所有告警并成一条"正是这条路。
// 代表法只要求"成员与代表相似"，链被结构性地切断。这是防误合并换压缩比的
// 第一道。
//
// 三处 panic（都是程序不变式，不是用户输入）：
//
//	① Σ 簇大小 == 参与聚类的行数     ← 合并不产生"无声删除"
//	② 每个 P1 行所在簇 has_p1 == true ← P1 不漏报
//	③ has_p1 的簇，代表必须是 P1      ← 上面 ② 的**非平凡**形式（见 RepLevel）
func clusterMerges(rows []MergeRow, params mechops.MergeParams, loc *time.Location) clusterOutcome {
	p := params.Normalize()
	out := clusterOutcome{Incidents: len(rows), Clusters: []mergeCluster{}}

	// ---- ① 分区：fa_id == 0 的行不成簇（也不进 fa_scoped 分母）----
	groups := make(map[clusterKey][]MergeRow, len(rows))
	order := make([]clusterKey, 0, len(rows))
	levels := make(map[uint64]string, len(rows))
	for _, row := range rows {
		lvl, known := mergeRowLevel(row)
		levels[row.IncidentID] = lvl
		if !known {
			out.LevelUnknown++
		}
		if isP1Level(lvl) {
			out.IncidentsP1++
		}
		if row.FaID == 0 {
			out.FaUnassigned++
			continue
		}
		out.FaAttributed++
		k := clusterKeyOf(row, loc)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], row)
	}

	// 基桶按 (fa_id, bucket) 升序处理：簇的序号（报表里的 id）因此与输入切片的
	// 行序无关 —— 同一批数据的两次计算给出同一份 payload（可复算的另一半）。
	sort.Slice(order, func(i, j int) bool {
		if order[i].faID != order[j].faID {
			return order[i].faID < order[j].faID
		}
		return order[i].bucket < order[j].bucket
	})

	for _, k := range order {
		group := groups[k]
		// ---- ② 桶内排序：**确定性三重键**（P1 优先 → first_fired_at 升序 →
		// incident_id 升序）。P1 在最前 ⇒ 代表必是 P1 ⇒ p1_hidden 是构造保证。
		sort.SliceStable(group, func(i, j int) bool {
			li, lj := levels[group[i].IncidentID], levels[group[j].IncidentID]
			if pi, pj := isP1Level(li), isP1Level(lj); pi != pj {
				return pi
			}
			if !group[i].FirstFiredAt.Equal(group[j].FirstFiredAt) {
				return group[i].FirstFiredAt.Before(group[j].FirstFiredAt)
			}
			return group[i].IncidentID < group[j].IncidentID
		})

		// ---- ③ 贪心（**代表法**）----
		bucket := DayStartOfUnix(k.bucket, row0Location(group))
		clusters := make([]mergeCluster, 0, len(group))
		for _, row := range group {
			code := mergeCodeOf(row)
			title := row.Title
			lvl := levels[row.IncidentID]
			placed := false
			for ci := range clusters {
				c := &clusters[ci]
				// 簇内不同 fault_code 数上限：新码会顶破上限就跳过这个簇。
				if !containsString(c.Codes, code) && len(c.Codes) >= p.MaxClusterCodes {
					continue
				}
				sim := mergeSimilarityBP(row.Title, c.RepTitle)
				if sim < p.MinSimBP {
					continue
				}
				// 并入（相似度是对**代表**算的，不是对上一条 —— 这就是代表法）。
				c.MemberIDs = append(c.MemberIDs, row.IncidentID)
				if !containsString(c.Codes, code) {
					c.Codes = append(c.Codes, code)
				}
				c.LevelMax = SymptomStrongerLevel(c.LevelMax, lvl)
				if isP1Level(lvl) {
					c.HasP1 = true
				}
				if sim < c.MinPairSimBP {
					c.MinPairSimBP = sim
				}
				out.SimilaritySum += sim
				placed = true
				break
			}
			if placed {
				continue
			}
			// 自成新簇，row 是代表。
			clusters = append(clusters, mergeCluster{
				RepresentativeID: row.IncidentID,
				MemberIDs:        []uint64{row.IncidentID},
				Codes:            []string{code},
				LevelMax:         lvl,
				HasP1:            isP1Level(lvl),
				// 单成员簇没有"对"可言，记 1000（与自身全同）—— 记 0 会让
				// min_pair_sim_bp 的分布被单成员簇污染成 0。
				MinPairSimBP: 1000,
				Bucket:       bucket,
				FaID:         row.FaID,
				FaCode:       row.FaCode,
				RepTitle:     title,
				RepLevel:     lvl,
			})
		}
		out.Clusters = append(out.Clusters, clusters...)
	}

	// ---- ④ 契约断言（构造期）----
	partition := 0
	for i := range out.Clusters {
		c := &out.Clusters[i]
		partition += len(c.MemberIDs)
		if c.HasP1 {
			out.ClustersP1++
			// ② 的**非平凡**形式：has_p1 的簇，代表必须是 P1。
			// 违反它说明桶内排序没有把 P1 放最前 —— 那是"P1 被一条非 P1 的
			// 告警代表了"的形状，也就是真正的漏报。
			if !isP1Level(c.RepLevel) {
				panic(fmt.Sprintf("mechops: merge cluster %d has_p1 but representative %d is %q (not P1)",
					c.RepresentativeID, c.RepresentativeID, c.RepLevel))
			}
		}
		// ② 的直接形式：簇内有 P1 但 has_p1 == false 的 P1 成员数（构造保证为 0）。
		if !c.HasP1 {
			for _, id := range c.MemberIDs {
				if isP1Level(levels[id]) {
					out.P1Hidden++
				}
			}
		}
	}
	if partition != out.FaAttributed {
		// 合并不产生"无声删除"：丢行是提高压缩比最省事的办法，所以它必须是
		// panic 而不是"反正没人发现"。
		panic(fmt.Sprintf("mechops: merge partition mismatch: %d members in clusters != %d attributed rows",
			partition, out.FaAttributed))
	}
	return out
}

// row0Location 取一组行里第一行的时区（空组回退到进程本地时区）。
func row0Location(group []MergeRow) *time.Location {
	if len(group) == 0 {
		return time.Local
	}
	if loc := group[0].FirstFiredAt.Location(); loc != nil {
		return loc
	}
	return time.Local
}

// DayStartOfUnix 把 unix 秒换成带 loc 标签的时刻（桶起点落回 payload 用）。
func DayStartOfUnix(sec int64, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.Local
	}
	return time.Unix(sec, 0).In(loc)
}

// MisMergeStat 是「误合并」一段的读数与三态判定。
type MisMergeStat struct {
	// LabeledIncidents 是窗口内**已标注且非 unknown** 的告警条数（证明门槛的分母
	// 用的就是它：未达 200 条 → unverified）。
	LabeledIncidents int `json:"labeled_incidents"`
	// LabeledClusters 是"有 ≥2 条已标注成员"的簇数（冲突率的分母）。
	LabeledClusters int `json:"labeled_clusters"`
	// Conflicting 是**冲突簇**：同簇内既有 is_true=true 又有 is_true=false
	// （一条真故障与一条误报被并成一件事）。
	Conflicting int `json:"conflicting"`
	// CrossCodeClusters / CrossCodePairs 是**无监督代理量**（不是判据，只给分布
	// 看）：跨码合并是误合并的主要来源。
	CrossCodeClusters int `json:"cross_code_clusters"`
	CrossCodePairs    int `json:"cross_code_pairs"`
	// RatioBP 是冲突簇率（千分比）；nil = 不可计算。
	RatioBP *int `json:"ratio_bp"`
	// TargetBP 是上限（50‰ = 5%）。
	TargetBP int `json:"target_bp"`
	// MinLabels 是证明门槛（200）。
	MinLabels int `json:"min_labels"`
	// Verdict / VerdictReason 是三态。
	Verdict       string `json:"verdict"`
	VerdictReason string `json:"verdict_reason"`
}

// evaluateMisMerge 算「误合并」（**纯函数**）。
//
// 判据（唯一一处定义，D-2 的裁决）：
//
//	对每个簇，看它的**已标注**成员（mechops_alert_labels.is_true）：
//	  既有 true 又有 false → 该簇是「冲突簇」
//	  is_true='unknown' 的行**既不进分子也不进分母**（"无法判断"不是"假"）
//	ratio_bp = conflicting_clusters * 1000 / labeled_clusters
//
// ground truth 是 **T-21 的 mechops_alert_labels**（已有表、已有接口），不是
// T-48 的金标集 —— 产品设计 §9 的"500 条标注"指的就是标注闭环的产出，而标注
// 闭环已经交付。这条判据不需要等 T-48。
//
// 三条"算不出"必须说清楚（不许伪造通过）：
//
//	labelsWired=false             → insufficient_labels（端口未装配 ≠ 0 条标注）
//	labeledIncidents < 200        → insufficient_labels
//	labeledClusters == 0          → no_samples
//
// 与设计文档的签名差异：**去掉 params**。误合并的判据（同簇内 is_true 冲突率）
// 与归并阈值无关，留一个用不上的参数会让人以为"调 min_sim_bp 会改误合并率"
// —— 它不会（阈值改的是簇的**构成**，不是判据）。
func evaluateMisMerge(outcome clusterOutcome, labels []LabelExportRow, labelsWired bool) MisMergeStat {
	out := MisMergeStat{
		TargetBP:      aiEvalMisMergeTargetBP,
		MinLabels:     aiEvalMinLabels,
		Verdict:       mechops.VerdictUnverified,
		VerdictReason: mechops.VerdictReasonInsufficientLabels,
	}
	// 无监督代理量（与标注是否齐全无关，永远算得出）。
	for _, c := range outcome.Clusters {
		if len(c.Codes) > 1 {
			out.CrossCodeClusters++
			// 跨码对数 = 簇内不同码的成员两两配对数。
			for i := 0; i < len(c.MemberIDs); i++ {
				for j := i + 1; j < len(c.MemberIDs); j++ {
					out.CrossCodePairs++
				}
			}
		}
	}
	if !labelsWired {
		return out
	}

	// incident → is_true（unknown 不进任何一边）。
	isTrue := make(map[uint64]string, len(labels))
	for _, l := range labels {
		if l.IsTrue != "unknown" && l.IsTrue != "" {
			isTrue[l.IncidentID] = l.IsTrue
		}
	}
	// labeled_incidents 只数**被归到簇里**的已标注行：窗口外（或已不在输入集
	// 里、或未归属功能体而成不了簇）的标注不能让门槛看起来达到了。
	for _, c := range outcome.Clusters {
		for _, id := range c.MemberIDs {
			if _, ok := isTrue[id]; ok {
				out.LabeledIncidents++
			}
		}
	}
	for _, c := range outcome.Clusters {
		seenTrue, seenFalse, labeledInCluster := false, false, 0
		for _, id := range c.MemberIDs {
			v, ok := isTrue[id]
			if !ok {
				continue
			}
			labeledInCluster++
			if v == "false" {
				seenFalse = true
			} else {
				seenTrue = true
			}
		}
		if labeledInCluster < 2 {
			continue
		}
		out.LabeledClusters++
		if seenTrue && seenFalse {
			out.Conflicting++
		}
	}
	blocked := ""
	if out.LabeledIncidents < aiEvalMinLabels {
		blocked = mechops.VerdictReasonInsufficientLabels
	}
	score, verdict, reason := verdictAtMost(out.Conflicting, out.LabeledClusters,
		aiEvalMisMergeTargetBP, blocked, outcome.Truncated)
	out.RatioBP = score
	out.Verdict = verdict
	out.VerdictReason = reason
	return out
}

// clusterContains 报告某条 incident 是否被归进了某个簇。
//
// 保留给调用方做"未归属行不进门槛分母"的显式判断用（未归属行 fa_id==0，
// 结构上进不了任何簇）。
func clusterContains(clusters []mergeCluster, incidentID uint64) bool {
	for _, c := range clusters {
		for _, id := range c.MemberIDs {
			if id == incidentID {
				return true
			}
		}
	}
	return false
}

// mergeStageReasonReady 是"影子窗口已满且有数据"的原因 token（设计 §3.1-②）。
const mergeStageReasonReady = "ready"

// mergeStageVerdict 算"影子 2 周"的状态（**纯函数**，复用 T-19 的形状）。
//
// 裁决（D-3）：**沿用 T-19 的挂钟口径**（governance_uc.go）——
//
//	ready_to_unwind = (now - stage_entered_at >= ShadowMinDuration) && (days_with_data >= 1)
//
// **为什么不是"数据窗口（回放 14 天历史）"**：回放能证明"算法在 14 天数据上不
// 炸"，**证明不了"这 14 天里没有遇到没见过的形态"** —— 而后者才是影子的全部
// 意义。回放还能一天完成，于是"影子 2 周"会变成一句可被绕过的话。本仓已经在
// T-19 上做过一次同样的裁决，这里跟着走。
//
// `days_with_data >= 1` 是数据闸（T-19 的 FalsePositiveHasData 的同构物）：
// **周内没有数据 → 拦住，不放行**。但**不要求**"14 个自然日都有数据" ——
// 做成硬闸等于"一个确实安静的现场永远不能转正"，那是把数据稀疏当成产品缺陷。
// 差距由报表的 days_with_data 如实披露。
//
// 本期**不做转正**：Next 恒为空（"留在当前阶段"）。转正与回滚留给 T-48 ——
// 它的验收原文里"回退"这个词只有在能前进的前提下才成立。
func mergeStageVerdict(stage string, stageEnteredAt time.Time, daysWithData int, now time.Time) StageVerdict {
	if stage == StageRetired {
		return StageVerdict{Next: "", Reason: StageReasonTerminal, Detail: "model retired"}
	}
	elapsed := now.Sub(stageEnteredAt)
	if elapsed < ShadowMinDuration {
		remaining := ShadowMinDuration - elapsed
		days := int((remaining + 24*time.Hour - 1) / (24 * time.Hour))
		return StageVerdict{
			Next:   "",
			Reason: StageReasonWaitShadow,
			Detail: fmt.Sprintf("shadow for %d more day(s)", days),
		}
	}
	if daysWithData < 1 {
		return StageVerdict{
			Next:   "",
			Reason: mechops.VerdictReasonNoSamples,
			Detail: "no attributed day rows yet; a quiet window is not proof",
		}
	}
	return StageVerdict{Next: "", Reason: mergeStageReasonReady,
		Detail: fmt.Sprintf("shadow window elapsed with %d day(s) of data", daysWithData)}
}

// MergeWindow 回显窗口（三个键，与 payload 的 window 逐字段相同）。
//
// 为什么不复用 T-18 的 `ShadowWindow`：它带 scanned_incidents / scanned_groups /
// limit 三个**语义不同**的字段，而 payload 的 window 只有三个键 —— 两个形状
// 不一致会让 replay hash 无法对齐（hash 是在 payload 上算的）。
type MergeWindow struct {
	From          time.Time `json:"from"`
	To            time.Time `json:"to"`
	BucketSeconds int       `json:"bucket_seconds"`
}

// MergeParamsFact 是 params 段落（含 params_hash —— "同一份参数"的机读凭证）。
type MergeParamsFact struct {
	WindowSeconds   int    `json:"window_seconds"`
	MinSimBP        int    `json:"min_sim_bp"`
	MaxClusterCodes int    `json:"max_cluster_codes"`
	ParamsHash      string `json:"params_hash"`
}

// MergeCounts 是计数集（**必须先于比率落进 payload**：ratio 是导出的，不是
// 独立写死的。复算时先重算 ratio 再比对 → 自相矛盾的行会被抓出来）。
type MergeCounts struct {
	Incidents    int `json:"incidents"`
	FaAttributed int `json:"fa_attributed"`
	FaUnassigned int `json:"fa_unassigned"`
	Clusters     int `json:"clusters"`
}

// MergeCompression 是压缩比的两个口径（**两个都出**，照抄 T-18 的裁决：
// "只报一个必然被误读，所以两个都出"）。
//
//	fa_scoped_bp = 验收口径（(fa_attributed - clusters) * 1000 / fa_attributed）
//	overall_bp   = 对外诚实披露（(incidents - clusters) * 1000 / incidents）
//
// 只报 overall 会让"归因率 20% 时看起来刚好达标"；只报 fa_scoped 会把 100 条
// 无归属告警藏起来。
//
// **两个都是 *int**：没有样本时是 null 而不是 0 —— 0 会被读成"一条都没并"。
// （设计文档的示例 JSON 写的是 588/542，那两个数是"有样本"的情形，不冲突。）
type MergeCompression struct {
	OverallBP     *int   `json:"overall_bp"`
	FaScopedBP    *int   `json:"fa_scoped_bp"`
	TargetBP      int    `json:"target_bp"`
	MeetsTarget   bool   `json:"meets_target"`
	Verdict       string `json:"verdict"`
	VerdictReason string `json:"verdict_reason"`
}

// MergeP1 是 P1 一段。
//
// `p1_hidden == 0` 是**计数断言**（不是比率），所以这一段没有 bp 字段 ——
// 也就没有"0 与 NULL"的歧义：它的 verdict 只有 pass / fail / unverified。
// unverified 只在窗口被截断时出现（截断的扫描看不到全部 P1，不能声称不漏报）。
type MergeP1 struct {
	IncidentsWithP1 int    `json:"incidents_with_p1"`
	ClustersWithP1  int    `json:"clusters_with_p1"`
	P1Hidden        int    `json:"p1_hidden"`
	LevelUnknown    int    `json:"level_unknown"`
	Verdict         string `json:"verdict"`
	VerdictReason   string `json:"verdict_reason"`
}

// MergeClusterPreview 是一个簇的预览（明细，不是实体）。
type MergeClusterPreview struct {
	ID           int      `json:"id"`
	Rep          uint64   `json:"rep"`
	Members      []uint64 `json:"members"`
	Codes        []string `json:"codes"`
	LevelMax     string   `json:"level_max"`
	HasP1        bool     `json:"has_p1"`
	MinPairSimBP int      `json:"min_pair_sim_bp"`
}

// MergeShadowStage 是"影子 2 周"一段（**人能一眼读懂的验收字段**，同 T-18 的
// GoLiveReadiness{Ready, Reason}：读的人不需要自己比对数字）。
type MergeShadowStage struct {
	Stage          string    `json:"stage"`
	StageEnteredAt time.Time `json:"stage_entered_at"`
	ElapsedDays    int       `json:"elapsed_days"`
	ShadowMinDays  int       `json:"shadow_min_days"`
	DaysWithData   int       `json:"days_with_data"`
	FirstDay       string    `json:"first_day"`
	LastDay        string    `json:"last_day"`
	ReadyToUnwind  bool      `json:"ready_to_unwind"`
	Reason         string    `json:"reason"`
	Detail         string    `json:"detail"`
}

// MergeComparison 把归并的两个数**摆在同一段里**（T-18 的收敛比与 T-46 的
// 压缩比键不同、互不为输入，不得相加或相互替代）。
//
// `symptom_formal_ratio_bp` 是**同一个刻度**（压缩比 bp = (evidence-symptoms)
// *1000/evidence），所以两个数可以直接并排看；nil = 窗口内还没有症状行
// （沿用 T-18 的 `*float64` null 口径："0 会被读成一条都没并"）。
//
// 换算对照（写在这里，省得读的人自己推）：T-18 的验收口径是收敛比 ≥5:1，等价
// 于压缩比 800‰。**5:1 与 ≥50% 不是同一件事** —— T-46 的门槛比 T-18 松，因为
// 它的键更粗（跨码）但输入更保守（必须 FA 有归属）。这两个数字**不能互相替代**，
// 也不能互相印证。
type MergeComparison struct {
	SymptomFormalRatioBP *int   `json:"symptom_formal_ratio_bp"`
	MergeShadowRatioBP   *int   `json:"merge_shadow_ratio_bp"`
	Note                 string `json:"note"`
}

// mergeComparisonNote 是写在数据旁边的口径说明（不是写在文档里）。
const mergeComparisonNote = "两个口径的键不同（族 vs 桶+相似度），互不为输入，不得相加或相互替代"

// ReplayStat 是"指标可复现"的机读化。
//
// `hash` 是本次重算的 payload 摘要；`previous_hash` 是**已落库那一行**的摘要
// （只有请求窗口恰好是一个本地自然日、且那一行已存在时才有值）；`mismatch`
// 只在两个都有值且不相等时为 true —— 那说明**算法不确定**（是 bug，不是
// "数据更新了"：表是 append-only，改不了）。
type ReplayStat struct {
	Hash         string `json:"hash"`
	PreviousHash string `json:"previous_hash"`
	Mismatch     bool   `json:"mismatch"`
}

// MergeModelView 是模型注册信息的一段（报表要能回答"这些数是哪个模型、哪个
// 版本、哪份参数、什么阶段算的"）。
type MergeModelView struct {
	ModelCode    string `json:"model_code"`
	Kind         string `json:"kind"`
	Stage        string `json:"stage"`
	ModelVersion int    `json:"model_version"`
	Enabled      bool   `json:"enabled"`
	// Degraded 是产品设计 §7.2 要求的「degraded=true 显式标注」：今天的 AI 结论
	// 一条都没有生效（stage 恒 shadow）⇒ 恒为 true。判据只有一处
	// （mechops.DegradedOf，经 modelDegraded / modelDegradeReason 调用），
	// 三条路径（两条既有报表 + 评测台的闸门）用的是同一个函数。
	Degraded bool `json:"degraded"`
	// DegradeReason 是降级原因的稳定 token（stage_not_active / model_disabled）。
	DegradeReason string `json:"degrade_reason"`
}

// MergeShadowReport 是 GET /v1/mechops/ai-eval/merge/shadow 的响应体。
//
// **是报表结构，不是 {items,total}**（同 /symptoms/shadow 的理由：套信封会让
// 客户端把 compression / mis_merge 整段漏掉，而这两段正是这个端点的全部意义）。
//
// 空窗口**不返回 404**：200 + 完整报表 + verdict=unverified/no_samples —— "没有
// 告警"是正常状态，404 会把"还没有数据"逼成"加载失败"。
type MergeShadowReport struct {
	Window      MergeWindow           `json:"window"`
	Model       MergeModelView        `json:"model"`
	Params      MergeParamsFact       `json:"params"`
	Counts      MergeCounts           `json:"counts"`
	Compression MergeCompression      `json:"compression"`
	P1          MergeP1               `json:"p1"`
	MisMerge    MisMergeStat          `json:"mis_merge"`
	Clusters    []MergeClusterPreview `json:"clusters"`
	Shadow      MergeShadowStage      `json:"shadow"`
	Comparison  MergeComparison       `json:"comparison"`
	Replay      ReplayStat            `json:"replay"`
	Truncated   bool                  `json:"truncated"`
	Notes       []string              `json:"notes"`
}

// mergeDayPayload 是落进 `payload_json` 的形状（也是 replay hash 的输入）。
//
// 它是报表里"属于这次计算"的五段（+window/params/truncated）：**不含** model /
// shadow / comparison / replay / notes —— 那五项是"关于这次计算"的说明，不是
// 结果本身。把它们算进 hash 会让"两次重算的 hash 不等"因为阶段名或耗时变化
// 而红，那不是算法不确定性。
type mergeDayPayload struct {
	Window      MergeWindow           `json:"window"`
	Params      MergeParamsFact       `json:"params"`
	Counts      MergeCounts           `json:"counts"`
	Compression MergeCompression      `json:"compression"`
	P1          MergeP1               `json:"p1"`
	MisMerge    MisMergeStat          `json:"mis_merge"`
	Clusters    []MergeClusterPreview `json:"clusters"`
	Truncated   bool                  `json:"truncated"`
}

// payloadOf 摘出"属于这次计算"的那几段。
func (r *MergeShadowReport) payloadOf() mergeDayPayload {
	return mergeDayPayload{
		Window: r.Window, Params: r.Params, Counts: r.Counts,
		Compression: r.Compression, P1: r.P1, MisMerge: r.MisMerge,
		Clusters: r.Clusters, Truncated: r.Truncated,
	}
}

// MergeShadowQuery 是归并影子报表的入参。
type MergeShadowQuery struct {
	From time.Time
	To   time.Time
	// PreviewLimit 是簇明细条数上限；0 → aiEvalPreviewClusters。
	PreviewLimit int
	// FaID / SectionCode / Domains 是可选过滤（0/""/nil = 不限）。
	FaID        uint64
	SectionCode string
	Domains     []string
}

// requireAIEval 是两条 AI 端点的装配断言。
//
// 端口 nil → not-wired（501），**不返回空报表**：空报表长得像"一切安静"，
// 会让两周影子的结论变成"没有收敛问题"。
func (s *Service) requireAIEval() error {
	if s.dep.AIEval == nil {
		return fmt.Errorf("%w: mechops.ai_eval_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// requireAnomalyModel 读模型行；缺失同样报 not-wired（**不是 500**）。
//
// 模型行由 `Migrate` 无条件种下（ensureAnomalyModels）。缺它说明"库还没迁"，
// 与"端口没接"是同一类装配缺陷 —— 501 让运维照着迁移就行，而 500 会让人去
// 查代码。
func (s *Service) requireAnomalyModel(ctx context.Context, code string) (*mechops.AnomalyModel, error) {
	model, err := s.dep.AIEval.GetAnomalyModel(ctx, code)
	if err != nil {
		return nil, err
	}
	if model == nil {
		return nil, fmt.Errorf("%w: mechops.ai_eval_model_not_seeded (%s)", errs.ErrNotWiredYet, code)
	}
	return model, nil
}

// MergeShadowReport 是 GET /ai-eval/merge/shadow 的编排入口。
//
// 一次扫描 + 一次标注读 + 纯函数。**没有任何写操作**（类型层：AIEvalRepo 的
// 方法集里没有 incident 写方法；本函数也只调 Get / Scan / Count）。
func (s *Service) MergeShadowReport(ctx context.Context, sc Scope, q MergeShadowQuery) (*MergeShadowReport, error) {
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	// 域过滤（fail-closed）：非超管且 dom 集合为空时用 [""] 表达"什么都看不见"
	// （与 ScanShadow / NoiseRows 同口径）。过滤发生在取数**之前** —— 放进内存
	// 过滤等于让越界的行先被读出来再丢掉，而漏写那一行就是静默越权。
	if domains, filtered := domFilter(sc); filtered {
		q.Domains = domains
	}
	return s.mergeShadow(ctx, q, time.Now())
}

// mergeShadow 是报表的实现（worker 也复用它）。
func (s *Service) mergeShadow(ctx context.Context, q MergeShadowQuery, now time.Time) (*MergeShadowReport, error) {
	// ---- 窗口：默认最近 24h，上限 7 天（handler 也校验一次，这里是第二道 ——
	// biz 是唯一能被程序直接调用的入口）----
	to := q.To
	if to.IsZero() {
		to = now
	}
	from := q.From
	if from.IsZero() {
		from = to.Add(-aiEvalDefaultWindowHint)
	}
	if !to.After(from) {
		return nil, invalid("to must be after from")
	}
	if to.Sub(from) > ShadowMaxWindow {
		return nil, invalid("window must not exceed %s", ShadowMaxWindow)
	}
	limit := q.PreviewLimit
	if limit <= 0 {
		limit = aiEvalPreviewClusters
	}
	if limit > 50 {
		limit = 50
	}

	model, err := s.requireAnomalyModel(ctx, mechops.AnomalyModelCodeMerge)
	if err != nil {
		return nil, err
	}
	params := model.MergeParams()

	rows, total, err := s.dep.AIEval.ScanMergeInput(ctx, MergeScanQuery{
		From: from, To: to, Limit: aiEvalScanLimit,
		FaID: q.FaID, SectionCode: q.SectionCode, Domains: q.Domains,
	})
	if err != nil {
		return nil, err
	}
	truncated := total > int64(len(rows))

	outcome := clusterMerges(rows, params, nil)
	outcome.Truncated = truncated

	// ---- 标注（误合并的 ground truth）----
	labelsWired := s.dep.Labels != nil
	labels := []LabelExportRow{}
	if labelsWired {
		got, _, lerr := s.dep.Labels.ListLabelsForExport(ctx, LabelExportQuery{
			From: from, To: to, Domains: q.Domains,
			SectionCode: q.SectionCode, FaID: q.FaID,
		})
		if lerr != nil {
			// 读标注失败**不是** 500：其他指标仍然有效，误合并一段落在
			// unverified（insufficient_labels —— "标注查不到"与"标注不够"在
			// 报表上是同一句话："这条现在证明不了"）。
			s.log.Warn("mechops: ai merge shadow label read failed", "err", lerr)
			labelsWired = false
		} else {
			labels = got
		}
	}

	// ---- 压缩比（两个口径都出；验收口径 = fa_scoped）----
	clusters := len(outcome.Clusters)
	faDen := outcome.FaAttributed
	overallDen := outcome.Incidents
	faNum := faDen - clusters
	if faNum < 0 {
		faNum = 0
	}
	overallNum := overallDen - clusters
	if overallNum < 0 {
		overallNum = 0
	}
	score, verdict, reason := verdictAtLeast(faNum, faDen, aiEvalCompressionTargetBP, "", truncated)
	compression := MergeCompression{
		FaScopedBP:    score,
		TargetBP:      aiEvalCompressionTargetBP,
		MeetsTarget:   verdict == mechops.VerdictPass,
		Verdict:       verdict,
		VerdictReason: reason,
	}
	if overallDen > 0 {
		bp := overallNum * 1000 / overallDen
		compression.OverallBP = &bp
	}

	// ---- P1（计数断言）----
	p1Verdict, p1Reason := mechops.VerdictPass, mechops.VerdictReasonOK
	if truncated {
		p1Verdict, p1Reason = mechops.VerdictUnverified, mechops.VerdictReasonTruncatedWindow
	} else if outcome.P1Hidden > 0 {
		p1Verdict, p1Reason = mechops.VerdictFail, mechops.VerdictReasonMetricBelowTarget
	}

	// ---- 影子 2 周 ----
	span, err := s.dep.AIEval.CountAnomalyResultDays(ctx, model.ID, mechops.AnomalySubjectMergeDay, time.Time{}, time.Time{})
	if err != nil {
		return nil, err
	}
	stage := mergeStageVerdict(model.Stage, model.StageEnteredAt, span.Days, now)

	report := &MergeShadowReport{
		Window: MergeWindow{From: from, To: to, BucketSeconds: params.WindowSeconds},
		Model: MergeModelView{
			ModelCode: model.ModelCode, Kind: model.Kind, Stage: model.Stage,
			ModelVersion: model.ModelVersion, Enabled: model.Enabled,
			Degraded: modelDegraded(model), DegradeReason: modelDegradeReason(model),
		},
		Params: MergeParamsFact{
			WindowSeconds: params.WindowSeconds, MinSimBP: params.MinSimBP,
			MaxClusterCodes: params.MaxClusterCodes, ParamsHash: params.Hash(),
		},
		Counts: MergeCounts{
			Incidents: outcome.Incidents, FaAttributed: outcome.FaAttributed,
			FaUnassigned: outcome.FaUnassigned, Clusters: clusters,
		},
		Compression: compression,
		P1: MergeP1{
			IncidentsWithP1: outcome.IncidentsP1, ClustersWithP1: outcome.ClustersP1,
			P1Hidden: outcome.P1Hidden, LevelUnknown: outcome.LevelUnknown,
			Verdict: p1Verdict, VerdictReason: p1Reason,
		},
		MisMerge: evaluateMisMerge(outcome, labels, labelsWired),
		Clusters: previewClusters(outcome.Clusters, limit),
		Shadow: MergeShadowStage{
			Stage: model.Stage, StageEnteredAt: model.StageEnteredAt,
			ElapsedDays:   int(now.Sub(model.StageEnteredAt) / (24 * time.Hour)),
			ShadowMinDays: aiEvalShadowMinDays,
			DaysWithData:  span.Days,
			FirstDay:      dayLabel(span.FirstDay),
			LastDay:       dayLabel(span.LastDay),
			ReadyToUnwind: stage.Reason == mergeStageReasonReady,
			Reason:        stage.Reason,
			Detail:        stage.Detail,
		},
		Comparison: MergeComparison{
			MergeShadowRatioBP: score,
			Note:               mergeComparisonNote,
		},
		Truncated: truncated,
		Notes:     []string{},
	}
	report.Comparison.SymptomFormalRatioBP = s.symptomFormalRatioBP(ctx, from, to)

	// ---- replay：算 hash，并与已落库那一行比对（只有"请求窗口 = 一个本地
	// 自然日"时才有可比对象 —— 否则 payload 的 window 段本来就不同）----
	payload := report.payloadOf()
	hash := replayHash(marshalJSON(payload))
	report.Replay = ReplayStat{Hash: hash}
	if dayStart, ok := localDayStart(from, to); ok {
		stored, gerr := s.dep.AIEval.GetAnomalyResult(ctx, model.ID,
			mechops.AnomalySubjectMergeDay, mechops.SubjectIDOfDay(dayStart))
		if gerr == nil && stored != nil {
			report.Replay.PreviousHash = replayHash(stored.PayloadJSON)
			report.Replay.Mismatch = report.Replay.PreviousHash != "" &&
				hash != "" && report.Replay.PreviousHash != hash
		}
	}

	// ---- notes：把"读者必须知道但字段放不下"的两件事说清楚 ----
	if truncated {
		report.Notes = append(report.Notes,
			"扫描被 5 万行硬上限截断：比率只是下界，已按 unverified 判定（截断的比率不可用于达标判定）")
	}
	if !labelsWired {
		report.Notes = append(report.Notes,
			"标注端口未装配或读取失败：误合并一段只能是 unverified，其余指标仍然有效")
	}
	if outcome.FaUnassigned > 0 {
		report.Notes = append(report.Notes,
			fmt.Sprintf("%d 条告警没有功能体归属，逐条不成簇且不计入 fa_scoped 分母（不许把「不知道」当成「它们一样」）",
				outcome.FaUnassigned))
	}
	if report.Comparison.SymptomFormalRatioBP == nil {
		report.Notes = append(report.Notes,
			"窗口内还没有症状行：comparison.symptom_formal_ratio_bp 为 null（不是 0）")
	}
	return report, nil
}

// symptomFormalRatioBP 是 T-18 正式口径（事实）的压缩比，用于 comparison 段。
//
// 用**同一个刻度**（压缩比 bp）而不是 T-18 的 5:1 收敛比：两个数并排看才有
// 意义，而 5:1 与 542‰ 放在一起会被读成"一个说达标一个说不达标"。
// 换算：5:1 ⇔ (6-1)/6 = 833‰ 量级（T-18 的 5:1 是 evidence/symptoms 的比值，
// 它的"压缩掉"比例是 1-1/5=80%=800‰）。
//
// 端口未装配 / 读取失败 → nil（不是 0）：0 会被读成"一条都没并"。
func (s *Service) symptomFormalRatioBP(ctx context.Context, from, to time.Time) *int {
	if s.dep.Symptoms == nil {
		return nil
	}
	rows, err := s.dep.Symptoms.ScanSymptomConvergence(ctx, ConvergenceQuery{
		From: from, To: to, GroupBy: "family", Limit: ShadowScanLimit,
	})
	if err != nil {
		s.log.Warn("mechops: ai merge shadow formal convergence read failed", "err", err)
		return nil
	}
	symptoms, evidence := 0, 0
	for _, r := range rows {
		symptoms += r.Symptoms
		evidence += r.Evidence
	}
	if evidence <= 0 {
		return nil
	}
	removed := evidence - symptoms
	if removed < 0 {
		removed = 0
	}
	bp := removed * 1000 / evidence
	return &bp
}

// localDayStart 判断 [from, to) 是否恰好是一个**本地自然日**，是则返回那天的
// 00:00（本地时区）。
//
// 只有这种窗口才与 `subject_id = SubjectIDOfDay(dayStart)` 的落库行对得上 ——
// 任意 24h 滑动窗口的 payload 与日汇总行本来就不是同一份东西，拿它们比 hash
// 会造出假红。
func localDayStart(from, to time.Time) (time.Time, bool) {
	loc := from.Location()
	if loc == nil {
		loc = time.Local
	}
	start := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc)
	if !from.Equal(start) {
		return time.Time{}, false
	}
	if !to.Equal(start.AddDate(0, 0, 1)) {
		return time.Time{}, false
	}
	return start, true
}

// dayLabel 把 subject_id 换成 `2006-01-02`（0 → ""）。
func dayLabel(subjectID uint64) string {
	if subjectID == 0 {
		return ""
	}
	return mechops.DayStartOfSubject(subjectID, time.Local).Format("2006-01-02")
}

// previewClusters 把簇转成预览行（按 fa_id / bucket / 代表 id 排好的确定性顺序）。
//
// 截断到 limit 条**只影响明细**：counts / compression 用的是全部簇 —— 截断
// 明细会让压缩比跟着变，那是把"报表页大小"做成了"指标"。
func previewClusters(clusters []mergeCluster, limit int) []MergeClusterPreview {
	out := make([]MergeClusterPreview, 0, len(clusters))
	for i, c := range clusters {
		if i >= limit {
			break
		}
		ids := make([]uint64, len(c.MemberIDs))
		copy(ids, c.MemberIDs)
		sort.Slice(ids, func(a, b int) bool { return ids[a] < ids[b] })
		codes := make([]string, len(c.Codes))
		copy(codes, c.Codes)
		out = append(out, MergeClusterPreview{
			ID: i + 1, Rep: c.RepresentativeID, Members: ids, Codes: codes,
			LevelMax: c.LevelMax, HasP1: c.HasP1, MinPairSimBP: c.MinPairSimBP,
		})
	}
	return out
}

// MergeWrite 是 worker 一拍的产物（日志与指标用它）。
type MergeWrite struct {
	// SubjectID 是写到哪一天（0 = 没写）。
	SubjectID uint64
	// Written 是**实际写入的行数**（0 或 1 —— ON CONFLICT DO NOTHING 会忽略重算）。
	Written int
	// Skipped 非空说明这一拍为什么没写（model_disabled / empty_window）。
	Skipped string
	// Report 是本次算出的报表（没写也给出，日志与指标要用）。
	Report *MergeShadowReport
}

// MergeShadowOnce 写**昨日闭合窗口**的那一行。
//
// `to` 是"现在"，被写的窗口是 `[昨日 00:00, 今日 00:00)`（本地时区）——
// 闭合窗口才写：当日窗口还没走完，落库会让"同一天重算给出同一个数"这条
// 不变量在当天内不成立（而且还撞不上 ON CONFLICT，于是每天两行）。
//
// 三条"不写"的情形，各有各的理由：
//
//	model 不存在 / !enabled → 不写、不报错（运维关掉了它）；**不写 0 行**
//	incidents == 0         → **空窗口不写行**。一行 incidents=0 会让"没跑"与
//	                         "跑了但没告警"不可分 —— 而那正是 T-19「没有数据
//	                         也拦住」要防的东西。
//	已写过                → ON CONFLICT DO NOTHING（Written=0，幂等）
func (s *Service) MergeShadowOnce(ctx context.Context, to time.Time) (MergeWrite, error) {
	var out MergeWrite
	if err := s.requireAIEval(); err != nil {
		return out, err
	}
	model, err := s.requireAnomalyModel(ctx, mechops.AnomalyModelCodeMerge)
	if err != nil {
		return out, err
	}
	if !model.Enabled {
		out.Skipped = "model_disabled"
		return out, nil
	}
	loc := time.Local
	yesterday := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -1)
	dayEnd := yesterday.AddDate(0, 0, 1)

	// 域过滤不适用：这是系统自己的观测读数（Scope{IsSuperuser:true} 的等价物），
	// 落库行是全域的。
	report, err := s.mergeShadow(ctx, MergeShadowQuery{From: yesterday, To: dayEnd}, to)
	if err != nil {
		return out, err
	}
	out.Report = report
	out.SubjectID = mechops.SubjectIDOfDay(yesterday)
	if report.Counts.Incidents == 0 {
		out.Skipped = "empty_window"
		return out, nil
	}

	payload := report.payloadOf()
	row := buildResult(anomalyResultInput{
		ModelID: model.ID, ModelVersion: model.ModelVersion,
		Kind: mechops.AnomalyKindMerge, SubjectType: mechops.AnomalySubjectMergeDay,
		SubjectID: out.SubjectID,
		Num:       maxInt(report.Counts.FaAttributed-report.Counts.Clusters, 0),
		Den:       report.Counts.FaAttributed,
		Truncated: report.Truncated,
		Payload:   payload,
		RanAt:     to,
	})
	n, err := s.dep.AIEval.InsertAnomalyResults(ctx, []mechops.AnomalyResult{row})
	if err != nil {
		return out, err
	}
	out.Written = n
	if bp := report.Compression.FaScopedBP; bp != nil {
		SetMergeShadowCompressionBP(*bp)
	}
	IncMergeShadowVerdict(row.Verdict)
	s.log.Info("mechops: ai merge shadow",
		"day", yesterday.Format("2006-01-02"),
		"incidents", report.Counts.Incidents,
		"fa_attributed", report.Counts.FaAttributed,
		"clusters", report.Counts.Clusters,
		"fa_scoped_bp", intOrNegOne(report.Compression.FaScopedBP),
		"verdict", row.Verdict, "verdict_reason", row.VerdictReason,
		"written", n, "truncated", report.Truncated)
	return out, nil
}

// maxInt 是 a<b → b 的防御性取大（压缩比的分子不该为负，但 Cluster 数理论上
// 可以因为"0 条 fa 归属却有簇"这种数据异常大于分子 —— 取 0 而不是发负比率）。
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// intOrNegOne 把可空 bp 打成日志用的数（-1 表示 NULL，同 T-18 的
// `fa_scoped_ratio=-1` 口径：日志里没有 null）。
func intOrNegOne(v *int) int {
	if v == nil {
		return -1
	}
	return *v
}

// RunMergeShadowLoop 是归并影子的 worker（1 小时一拍）。
//
// 端口未装配 → 返回 not-wired（**不空转**）：空转会让"影子报表一直是空的"
// 看起来像"没有收敛问题"。
//
// ⚠️ 必须与 RunStatusLoop / RunSymptomShadowLoop 一起挂在 cmd/ongrid 的
// advisory-lock 组里：它写 anomaly_results，多实例并发会产生无谓的写冲突与
// **互相矛盾的"本轮写入 N 行"日志**（ON CONFLICT 保证结果仍正确，但日志会
// 变成 N 份各不相同的计数）。
func (s *Service) RunMergeShadowLoop(ctx context.Context) error {
	if err := s.requireAIEval(); err != nil {
		return err
	}
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if _, err := s.MergeShadowOnce(ctx, time.Now()); err != nil {
			s.log.Warn("mechops: ai merge shadow tick failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// ---------------------------------------------------------------------------
// §2 质量与复算（FR-604）—— T47-1 / T47-2 / T47-3
// ---------------------------------------------------------------------------

// RecomputeMismatch 是一条校验失败的记录。
//
// `Want` / `Got` 是两个整数（`Value` 一类的非整数量不参与 —— 复算器的每一条
// 校验都是可加的整数关系，这正是"贡献值之和 = 总分"能被机器判定的原因）。
type RecomputeMismatch struct {
	Field  string `json:"field"`
	Want   int    `json:"want"`
	Got    int    `json:"got"`
	Reason string `json:"reason"`
}

// RecomputeResult 是一次复算的结果。
//
// `OK == true` 的定义（写死）：第 1..10 条校验全部通过。**这就是验收认可的
// 形式** —— 不是"我们觉得对"，而是"任何人拿响应体重算一遍都得到同一个数"。
type RecomputeResult struct {
	IncidentID     uint64              `json:"incident_id"`
	OK             bool                `json:"ok"`
	Mismatches     []RecomputeMismatch `json:"mismatches"`
	ScoringVersion string              `json:"scoring_version"`
	Checked        int                 `json:"checked"`
}

// 复算的 mismatch 原因 token。
const (
	// rcReasonFactorSum 因子之和 != raw_score。
	rcReasonFactorSum = "factor_sum_mismatch"
	// rcReasonRawScore 缓存的 raw_score 与重算值不等（同上，但字段定位不同）。
	rcReasonRawScore = "raw_score_mismatch"
	// rcReasonContributionSum 贡献值之和 != score。
	rcReasonContributionSum = "contribution_sum_mismatch"
	// rcReasonAllocation 逐值重算的分配结果与响应体不等。
	rcReasonAllocation = "allocation_mismatch"
	// rcReasonBudget score != 预算表的那一档。
	rcReasonBudget = "budget_mismatch"
	// rcReasonUnknownMode 未知的 retrieval_mode（不猜）。
	rcReasonUnknownMode = "unknown_retrieval_mode"
	// rcReasonRank rank 不连续（rank != i+1）。
	rcReasonRank = "rank_not_contiguous"
	// rcReasonOrder raw_score 沿榜不是非递增（排序不可复算）。
	rcReasonOrder = "raw_score_not_descending"
	// rcReasonUnknownVersion 未知的 scoring_version（不猜、不默认用最新）。
	rcReasonUnknownVersion = "unknown_scoring_version"
	// rcReasonCandidateCount 候选条数越界（1..RootCauseMaxN）。
	rcReasonCandidateCount = "candidate_count_out_of_range"
	// rcReasonMaxScore max_score 不等于刻度上限。
	rcReasonMaxScore = "max_score_mismatch"
	// rcReasonMissingEvidence 某候选一条出处都没有。
	rcReasonMissingEvidence = "missing_evidence"
	// rcReasonUnknownBasis basis 不在闭集里。
	rcReasonUnknownBasis = "unknown_basis"
	// rcReasonModeBasis 声称 knowledge 但榜上没有任何 knowledge 出处的候选。
	rcReasonModeBasis = "mode_basis_inconsistent"
	// rcReasonUnknownFactor 未知的因子 id（权重表里没有它）。
	rcReasonUnknownFactor = "unknown_factor"
	// rcReasonFactorValue 因子取值不在该版本权重表允许的集合里。
	rcReasonFactorValue = "factor_value_not_in_weight_table"
)

// rcWeights 是一个 `scoring_version` 的权重表。
//
// **为什么它必须存在**：设计 §3.4-② 的第 6 条是本期最关键的一条设计纪律 ——
// 复算必须"按版本"。如果只有一张权重表，"按版本复算"是句空话；引入
// `scoring_version` 的意义就是"改权重表不能污染旧金标集的成绩"
// （root_cause.go:419 原话："金标集按它分批（不同批不得混算）"）。
//
// 所以 `rootCauseWeightsOf(version)` 对未知版本返回 nil → 复算失败并说明原因，
// **不退化成"默认用最新"**。
type rcWeights struct {
	Version           string
	ActiveSame        int
	HistoryPerHit     int
	HistoryCap        int
	LevelMatch        int
	Knowledge         int
	CentralityPerLink int
	CentralityCap     int
	Proximity         map[int]int
	ProximityFar      int
	Recency24h        int
	Recency7d         int
	Recency30d        int
}

// rcWeightsV1 是 `rc-v1` 的权重表（**逐值抄自 root_cause.go 的常量，零改动**）。
//
// 它是一份**快照式的副本**，不是"引用常量"：引用会让"有人改了常量而没升版本"
// 这件事在编译期看不出来 —— 而复算器的全部价值就是能在那一刻报红。
var rcWeightsV1 = rcWeights{
	Version:           RootCauseScoringVersion,
	ActiveSame:        WActiveSame,
	HistoryPerHit:     WHistoryPerHit,
	HistoryCap:        WHistoryCap,
	LevelMatch:        WLevelMatch,
	Knowledge:         WKnowledge,
	CentralityPerLink: WCentralityPerLink,
	CentralityCap:     WCentralityCap,
	Proximity:         rootCauseProximityWeights,
	ProximityFar:      WProximityFar,
	Recency24h:        WRecency24h,
	Recency7d:         WRecency7d,
	Recency30d:        WRecency30d,
}

// rootCauseWeightsOf 按版本取权重表；**未知版本 → nil**。
//
// 一张"只有 v1 就都返回 v1"的实现在今天看不出问题，而在权重表改版的当天会
// 静默地把 v2 的结果按 v1 的权重"复算通过" —— 那正好是这条复算要防的事。
func rootCauseWeightsOf(version string) *rcWeights {
	if version == RootCauseScoringVersion {
		return &rcWeightsV1
	}
	return nil
}

// factorAllowedValues 返回某因子在该版本权重表下**允许的取值集合**。
//
// 这是权重表被"真的用上"的地方：仅把版本号比一下就返回 ok 的复算器，改权重表
// 也照样绿 —— 那不是复算，那是装饰。
//
// ok=false 表示权重表里没有这个因子（→ unknown_factor）。
func (w *rcWeights) factorAllowedValues(id string) ([]int, bool) {
	switch id {
	case FactorActiveSame:
		return []int{0, w.ActiveSame}, true
	case FactorHistoryVolume:
		// min(cap, total*perHit)：0 与每个不超过上限的倍数。
		out := []int{0}
		for v := w.HistoryPerHit; v > 0 && v <= w.HistoryCap; v += w.HistoryPerHit {
			out = append(out, v)
		}
		if w.HistoryCap%w.HistoryPerHit != 0 && w.HistoryCap > 0 {
			out = append(out, w.HistoryCap)
		}
		return out, true
	case FactorTopologyProximity:
		out := []int{0, w.ProximityFar}
		for _, v := range w.Proximity {
			out = append(out, v)
		}
		return out, true
	case FactorLevelMatch:
		return []int{0, w.LevelMatch}, true
	case FactorRecency:
		return []int{0, w.Recency24h, w.Recency7d, w.Recency30d}, true
	case FactorKnowledge:
		// 25*score/100：score 1..100 给出 0..25 的任意整数（截断），所以允许
		// 整个区间 —— 逐值列举会让"知识相关性 37"这种合法值被判成错误。
		out := make([]int, 0, w.Knowledge+1)
		for v := 0; v <= w.Knowledge; v++ {
			out = append(out, v)
		}
		return out, true
	case FactorEvidenceCentrality:
		out := []int{0}
		for v := w.CentralityPerLink; v > 0 && v <= w.CentralityCap; v += w.CentralityPerLink {
			out = append(out, v)
		}
		if w.CentralityCap%w.CentralityPerLink != 0 && w.CentralityCap > 0 {
			out = append(out, w.CentralityCap)
		}
		return out, true
	default:
		return nil, false
	}
}

// RecomputeRootCauseView 是**独立的复算器**（纯函数，零 IO）。
//
// 入参是 `*RootCauseView` —— **序列化后的 DTO**，不是内部状态。这意味着：
//   - 可以拿一份从生产抓下来的 JSON 直接复算（T-48 的"指标可复现"要的正是
//     这个能力）；
//   - 可以在测试里造一个"故意算错 contribution"的 view → 断言复算器**抓得到**
//     （反向用例必须有，否则复算器只是个永远返回 ok 的装饰）。
//
// 十条校验（1..9 是设计 §3.4-② 的那九条，第 10 条是把权重表真正用上的那条）：
//
//	1  Σ Factors[i].Value == RawScore（每候选）
//	2  Σ Contribution == Score；且逐值 == allocateContributions(raws, budget)
//	3  Score == RootCauseBudgetOf(RetrievalMode)；未知 mode → unknown_retrieval_mode
//	4  Rank 连续（Rank == i+1）
//	5  RawScore 沿榜非递增（排序可复算）
//	6  ScoringVersion 认得（**不猜、不默认用最新**）
//	7  1 <= len(Candidates) <= RootCauseMaxN 且 MaxScore == RootCauseMaxScore
//	8  每候选 Evidence 非空
//	9  Basis ∈ 闭集；Basis == knowledge ⇒ 有 kind=knowledge 且 Ref != ""
//	10 每个因子取值落在该版本权重表允许的集合里（**权重表被用到的地方**）
//
// **零新刻度、零新版本、零改权重表**：T-47 的增量就是这一个函数 + 一份把复算
// 结果变成指标的报告 + 两条新断言。T-31 已经把可复算的**前提**做完了。
func RecomputeRootCauseView(view *RootCauseView) RecomputeResult {
	out := RecomputeResult{
		OK:         true,
		Mismatches: []RecomputeMismatch{},
	}
	if view == nil {
		out.OK = false
		out.Mismatches = append(out.Mismatches, RecomputeMismatch{
			Field: "view", Reason: "nil_view",
		})
		return out
	}
	out.IncidentID = view.IncidentID
	out.ScoringVersion = view.ScoringVersion
	add := func(field string, want, got int, reason string) {
		out.OK = false
		out.Mismatches = append(out.Mismatches, RecomputeMismatch{
			Field: field, Want: want, Got: got, Reason: reason,
		})
	}

	// ---- 6 版本先判：不认识的版本后面全部没法算（不猜、不默认用最新）----
	out.Checked++
	weights := rootCauseWeightsOf(view.ScoringVersion)
	if weights == nil {
		add("scoring_version", 0, 0, rcReasonUnknownVersion)
		// 仍然继续跑"与版本无关"的那几条（候选数 / rank / 出处），让一次调用
		// 把问题说全，而不是让人改一处跑一次。
	}

	// ---- 3 预算 ----
	out.Checked++
	mode := RetrievalMode(view.RetrievalMode)
	budget := 0
	if IsRetrievalMode(mode) {
		budget = RootCauseBudgetOf(mode)
	}
	if budget <= 0 {
		add("retrieval_mode", 0, 0, rcReasonUnknownMode)
	} else {
		out.Checked++
		if view.Score != budget {
			add("score", budget, view.Score, rcReasonBudget)
		}
	}

	// ---- 7 容量与刻度上限 ----
	out.Checked++
	if len(view.Candidates) < 1 || len(view.Candidates) > RootCauseMaxN {
		add("candidates", RootCauseMaxN, len(view.Candidates), rcReasonCandidateCount)
	}
	out.Checked++
	if view.MaxScore != RootCauseMaxScore {
		add("max_score", RootCauseMaxScore, view.MaxScore, rcReasonMaxScore)
	}

	// ---- 逐候选：1 / 4 / 5 / 8 / 9 / 10 ----
	raws := make([]int, len(view.Candidates))
	sumContrib := 0
	knowledgeRows := 0
	for i := range view.Candidates {
		c := &view.Candidates[i]
		raws[i] = c.RawScore
		sumContrib += c.Contribution

		out.Checked++
		sumFactors := 0
		for _, f := range c.Factors {
			sumFactors += f.Value
			if weights != nil {
				allowed, known := weights.factorAllowedValues(f.ID)
				out.Checked++
				if !known {
					add(fmt.Sprintf("candidates[%d].factors[%s]", i, f.ID), 0, f.Value, rcReasonUnknownFactor)
					continue
				}
				if !intInSlice(allowed, f.Value) {
					add(fmt.Sprintf("candidates[%d].factors[%s]", i, f.ID), 0, f.Value, rcReasonFactorValue)
				}
			}
		}
		if sumFactors != c.RawScore {
			add(fmt.Sprintf("candidates[%d].raw_score", i), sumFactors, c.RawScore, rcReasonFactorSum)
		}

		out.Checked++
		if c.Rank != i+1 {
			add(fmt.Sprintf("candidates[%d].rank", i), i+1, c.Rank, rcReasonRank)
		}

		if i > 0 && view.Candidates[i-1].RawScore < c.RawScore {
			add(fmt.Sprintf("candidates[%d].raw_score", i), view.Candidates[i-1].RawScore, c.RawScore, rcReasonOrder)
		}

		out.Checked++
		if len(c.Evidence) == 0 {
			add(fmt.Sprintf("candidates[%d].evidence", i), 1, 0, rcReasonMissingEvidence)
		}

		out.Checked++
		if !IsRootCauseBasis(c.Basis) {
			add(fmt.Sprintf("candidates[%d].basis", i), 0, 0, rcReasonUnknownBasis)
		}
		if c.Basis == BasisKnowledge {
			ok := false
			for _, e := range c.Evidence {
				if e.Kind == BasisKnowledge && strings.TrimSpace(e.Ref) != "" {
					ok = true
					break
				}
			}
			if !ok {
				add(fmt.Sprintf("candidates[%d].basis", i), 1, 0, rcReasonModeBasis)
			} else {
				knowledgeRows++
			}
		}
	}

	// ---- 2 贡献值之和 + 逐值重算 ----
	if budget > 0 {
		out.Checked++
		if sumContrib != view.Score {
			add("contribution_sum", view.Score, sumContrib, rcReasonContributionSum)
		}
		if len(raws) > 0 && budget >= len(raws) {
			// allocateContributions 的前置是 budget >= n（否则它 panic）。
			// 不满足时 check 3 / check 7 已经报过了，不必在这里再炸一次。
			out.Checked++
			want := allocateContributions(raws, budget)
			for i := range want {
				if i < len(view.Candidates) && view.Candidates[i].Contribution != want[i] {
					add(fmt.Sprintf("candidates[%d].contribution", i),
						want[i], view.Candidates[i].Contribution, rcReasonAllocation)
				}
			}
		}
	}

	// ---- 9 的第二半：mode=knowledge ⇒ 榜上必须有 knowledge 出处的候选 ----
	if mode == ModeKnowledge && len(view.Candidates) > 0 && knowledgeRows == 0 {
		add("retrieval_mode", 1, 0, rcReasonModeBasis)
	}

	return out
}

// intInSlice 报告 v 是否在 list 里。
func intInSlice(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// top5Stat 是「Top-5 命中率」一段。
type top5Stat struct {
	// Cases 是金标集里**可评**的案例数（scoring_version 匹配且有对应样本）。
	Cases int `json:"cases"`
	// Hits 是标准答案落在 Top-5 里的条数。
	Hits int `json:"hits"`
	// HitRateBP 是命中率（千分比）；nil = 不可计算。
	HitRateBP *int `json:"hit_rate_bp"`
	// TargetBP 是达标线（800‰）。
	TargetBP int `json:"target_bp"`
	// Verdict / VerdictReason 是三态。
	Verdict       string `json:"verdict"`
	VerdictReason string `json:"verdict_reason"`
}

// evaluateTop5 算 Top-5 命中率（**纯函数**）。
//
// 三条口径：
//
//  1. **按 `scoring_version` 分批**（"不同批不得混算"）。版本不匹配的案例不进
//     分母 —— 拿 v2 的答案去评 v1 的榜是错的，而它不会报错。
//  2. **只评"有样本"的案例**：本期的样本是窗口内最近 50 条告警的实时根因，
//     金标集里的其他 incident 没有榜可比。`Cases == 0` 说明"这批样本里没有
//     金标案例" → no_samples（不是 0% —— 0% 会被读成"算法全错"）。
//  3. **截断 / 无金标集由调用方通过 blocked 传进来**：本函数只管算。
//
// 本期**没有金标集**（`CountEvalCases == 0`），所以这条路径在产品上永远走不到
// `pass` —— 那不是"我们记得不写"，是 `verdictAtLeast` 的 blocked 分支。
func evaluateTop5(cases []evalCase, views []*RootCauseView, version string, targetBP int, blocked string) top5Stat {
	out := top5Stat{
		TargetBP:      targetBP,
		Verdict:       mechops.VerdictUnverified,
		VerdictReason: blocked,
	}
	if out.VerdictReason == "" {
		out.VerdictReason = mechops.VerdictReasonNoGoldenSet
	}
	if version == "" {
		return out
	}
	// incident → 榜上资源 id 集合
	hits := make(map[uint64][]uint64, len(views))
	for _, v := range views {
		if v == nil {
			continue
		}
		ids := make([]uint64, 0, len(v.Candidates))
		for _, c := range v.Candidates {
			ids = append(ids, c.ResourceID)
		}
		hits[v.IncidentID] = ids
	}
	for _, c := range cases {
		if c.ScoringVersion != version {
			continue
		}
		ranked, ok := hits[c.IncidentID]
		if !ok {
			continue
		}
		out.Cases++
		for _, id := range ranked {
			if id == c.ResourceID {
				out.Hits++
				break
			}
		}
	}
	score, verdict, reason := verdictAtLeast(out.Hits, out.Cases, targetBP, blocked, false)
	out.HitRateBP = score
	out.Verdict = verdict
	out.VerdictReason = reason
	return out
}

// QualityWrite 是质量 worker 一拍的产物。
type QualityWrite struct {
	SubjectID uint64
	Written   int
	Skipped   string
	View      *RootCauseQualityView
}

// RootCauseQualityOnce 写昨日闭合窗口的 `rootcause_quality_day` 一行。
//
// 与 MergeShadowOnce 同一组"不写"的规则（model 关掉 / 空窗口 / 已写过）。
// 空窗口的判据是**样本数为 0**（窗口内没有设备级告警）。
func (s *Service) RootCauseQualityOnce(ctx context.Context, to time.Time) (QualityWrite, error) {
	var out QualityWrite
	if err := s.requireAIEval(); err != nil {
		return out, err
	}
	model, err := s.requireAnomalyModel(ctx, mechops.AnomalyModelCodeRootCauseQuality)
	if err != nil {
		return out, err
	}
	if !model.Enabled {
		out.Skipped = "model_disabled"
		return out, nil
	}
	loc := time.Local
	yesterday := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -1)
	dayEnd := yesterday.AddDate(0, 0, 1)

	view, err := s.rootCauseQuality(ctx, Scope{IsSuperuser: true}, RootCauseQualityQuery{
		From: yesterday, To: dayEnd,
	}, to)
	if err != nil {
		return out, err
	}
	out.View = view
	out.SubjectID = mechops.SubjectIDOfDay(yesterday)
	if view.Samples.Evaluated == 0 {
		out.Skipped = "empty_window"
		return out, nil
	}

	row := buildResult(anomalyResultInput{
		ModelID: model.ID, ModelVersion: model.ModelVersion,
		Kind: mechops.AnomalyKindRootCause, SubjectType: mechops.AnomalySubjectRootCauseQualityDay,
		SubjectID: out.SubjectID,
		Num:       view.Top5.Hits,
		Den:       view.Top5.Cases,
		Blocked:   goldenBlockedReason(view.GoldenSet),
		Truncated: view.Truncated,
		Payload:   view.payloadOf(),
		RanAt:     to,
	})
	n, err := s.dep.AIEval.InsertAnomalyResults(ctx, []mechops.AnomalyResult{row})
	if err != nil {
		return out, err
	}
	out.Written = n
	SetRootCauseRecomputeMismatch(view.Recompute.Mismatched)
	IncRootCauseQualityVerdict(row.Verdict)
	s.log.Info("mechops: ai root cause quality",
		"day", yesterday.Format("2006-01-02"),
		"samples", view.Samples.Evaluated,
		"recompute_checked", view.Recompute.Checked,
		"recompute_mismatched", view.Recompute.Mismatched,
		"missing_evidence_rows", view.Evidence.MissingEvidenceRows,
		"top5_verdict", row.Verdict, "top5_reason", row.VerdictReason,
		"golden_cases", view.GoldenSet.Cases,
		"written", n, "truncated", view.Truncated)
	return out, nil
}

// goldenBlockedReason 把金标集的状态翻成 verdict 的"算不出"原因。
//
// 三态：
//
//	0 条            → no_golden_set      （本期产品库的常态）
//	< min_golden    → golden_set_too_small
//	>= min_golden   → ""（可以算）
func goldenBlockedReason(g GoldenSet) string {
	if g.Cases == 0 {
		return mechops.VerdictReasonNoGoldenSet
	}
	if g.Cases < g.MinCases {
		return mechops.VerdictReasonGoldenSetTooSmall
	}
	return ""
}

// RunRootCauseQualityLoop 是质量 worker（1 小时一拍）。
//
// 与 RunMergeShadowLoop 同一组约束：端口未装配 → not-wired（不空转）；
// **必须进 advisory-lock 组**（它写 anomaly_results，两个实例会打两份互相矛盾的
// 日志）。两个 loop 不合成一个：合成之后 workers.go 的那一行会被两条腿同时改
// （一个 commit 撞两次）—— 两个 loop 各一行，diff 互不相交。
func (s *Service) RunRootCauseQualityLoop(ctx context.Context) error {
	if err := s.requireAIEval(); err != nil {
		return err
	}
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if _, err := s.RootCauseQualityOnce(ctx, time.Now()); err != nil {
			s.log.Warn("mechops: ai root cause quality tick failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
