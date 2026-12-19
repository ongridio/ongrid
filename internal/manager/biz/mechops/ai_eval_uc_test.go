package mechops

// ---------------------------------------------------------------------------
// T-46 / T-47 纯函数白盒（归并算法 + 四指标 + 三态 verdict + 金标集度量）
//
// 这一层**不连库**：测的是"算得对不对"，而"存得对不对"在
// store/ai_eval_verify_test.go。两条线索交替，理由见那两处的文件头。
//
// 关键反向用例（不是"顺手加的"）：
//
//	① A≈B、B≈C 但 A≉C 的三条 → **必须是 2 个簇**（不是 1 个）
//	   —— 这条断言就是"不许用误合并换压缩比"的守卫（代表法 vs 单链接）
//	② 时间跨桶 → 不合并（压缩比作弊的第一号入口）
//	③ 簇内第三个 fault_code → 自成簇（防误合并的第三道）
//	④ 没有金标集时**任何路径**都出不了 pass
//	⑤ 故意改坏 contribution / raw_score / rank / mode → 复算器必须抓得到
//	   （在 root_cause_recompute_test.go）
// ---------------------------------------------------------------------------

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 测试替身
// ---------------------------------------------------------------------------

// fakeAIEvalRepo 是 AIEvalRepo 的内存替身。
//
// 嵌入接口 + 只实现用得到的方法（同 symptom_uc_test.go 的做法）：新增的端口
// 方法会让用例在**调到时**panic，而不是在心里默默返回零值。
type fakeAIEvalRepo struct {
	AIEvalRepo
	model        *mechops.AnomalyModel
	models       []mechops.AnomalyModel
	modelErr     error
	rows         []MergeRow
	total        int64
	scanErr      error
	lastScanQ    MergeScanQuery
	scanCalls    int
	span         AnomalyDaySpan
	spanErr      error
	lastSpanArgs struct {
		modelID     uint64
		subjectType string
	}
	evalCases int
	casesErr  error
	results   []mechops.AnomalyResult
	resultsE  error
	stored    *mechops.AnomalyResult
	inserted  []mechops.AnomalyResult
	insertErr error
	lastListQ AnomalyResultQuery
}

func (f *fakeAIEvalRepo) GetAnomalyModel(_ context.Context, code string) (*mechops.AnomalyModel, error) {
	if f.modelErr != nil {
		return nil, f.modelErr
	}
	if f.model != nil && f.model.ModelCode == code {
		return f.model, nil
	}
	for i := range f.models {
		if f.models[i].ModelCode == code {
			return &f.models[i], nil
		}
	}
	return nil, nil
}

func (f *fakeAIEvalRepo) ListAnomalyModels(_ context.Context, _ string) ([]mechops.AnomalyModel, error) {
	return f.models, nil
}

func (f *fakeAIEvalRepo) InsertAnomalyResults(_ context.Context, rows []mechops.AnomalyResult) (int, error) {
	if f.insertErr != nil {
		return 0, f.insertErr
	}
	f.inserted = append(f.inserted, rows...)
	return len(rows), nil
}

func (f *fakeAIEvalRepo) GetAnomalyResult(_ context.Context, _ uint64, _ string, _ uint64) (*mechops.AnomalyResult, error) {
	return f.stored, nil
}

func (f *fakeAIEvalRepo) ListAnomalyResults(_ context.Context, q AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
	f.lastListQ = q
	if f.resultsE != nil {
		return nil, 0, f.resultsE
	}
	return f.results, int64(len(f.results)), nil
}

func (f *fakeAIEvalRepo) ScanMergeInput(_ context.Context, q MergeScanQuery) ([]MergeRow, int64, error) {
	f.scanCalls++
	f.lastScanQ = q
	if f.scanErr != nil {
		return nil, 0, f.scanErr
	}
	total := f.total
	if total == 0 {
		total = int64(len(f.rows))
	}
	return f.rows, total, nil
}

func (f *fakeAIEvalRepo) CountAnomalyResultDays(_ context.Context, modelID uint64, subjectType string, _, _ time.Time) (AnomalyDaySpan, error) {
	f.lastSpanArgs.modelID = modelID
	f.lastSpanArgs.subjectType = subjectType
	if f.spanErr != nil {
		return AnomalyDaySpan{}, f.spanErr
	}
	return f.span, nil
}

func (f *fakeAIEvalRepo) CountEvalCases(_ context.Context, _ string) (int, error) {
	if f.casesErr != nil {
		return 0, f.casesErr
	}
	return f.evalCases, nil
}

// mergeTestModel 造一个"影子期刚开始"的合并模型。
func mergeTestModel(now time.Time) *mechops.AnomalyModel {
	params := mechops.MergeParams{
		WindowSeconds:   mechops.DefaultMergeWindowSeconds,
		MinSimBP:        mechops.DefaultMergeMinSimBP,
		MaxClusterCodes: mechops.DefaultMergeMaxClusterCodes,
	}
	return &mechops.AnomalyModel{
		ID: 1, ModelCode: mechops.AnomalyModelCodeMerge, Kind: mechops.AnomalyKindMerge,
		Stage: mechops.AnomalyStageShadow, StageEnteredAt: now,
		ModelVersion: 1, ParamsJSON: params.JSON(), ParamsHash: params.Hash(), Enabled: true,
	}
}

func qualityTestModel(now time.Time) *mechops.AnomalyModel {
	params := mechops.QualityParams{
		TargetTop5BP:   mechops.DefaultQualityTargetTop5BP,
		SamplesPerRun:  mechops.DefaultQualitySamplesPerRun,
		MinGoldenCases: mechops.DefaultQualityMinGoldenCases,
	}
	return &mechops.AnomalyModel{
		ID: 2, ModelCode: mechops.AnomalyModelCodeRootCauseQuality, Kind: mechops.AnomalyKindRootCause,
		Stage: mechops.AnomalyStageShadow, StageEnteredAt: now,
		ModelVersion: 1, ParamsJSON: params.JSON(), ParamsHash: params.Hash(), Enabled: true,
	}
}

// mergeRow 造一条归并输入行。
func mergeRow(id, faID uint64, code, title, level string, at time.Time) MergeRow {
	return MergeRow{
		IncidentID: id, FaID: faID, FaCode: "FA-" + uitoa(faID),
		RuleKey: RuleKeyOfFaultCode(code), FaultFamily: FaultFamilyUnreachable,
		Title: title, LevelCode: level, FirstFiredAt: at,
	}
}

var mergeBase = time.Unix(1765500000/600*600, 0).In(time.Local)

// ---------------------------------------------------------------------------
// 零、闭集与 T-19 的一致性
// ---------------------------------------------------------------------------

// TestAnomalyStageMatchesT19 守"同一个仓库里不能有两套影子阶段名"。
//
// model 包不能 import biz（循环），所以 stage 字符串在 model/mechops/ai_eval.go
// 里重声明了一份。两边漂了的后果不是报错，而是报表里出现一个没人认识的阶段名。
func TestAnomalyStageMatchesT19(t *testing.T) {
	pairs := [][2]string{
		{mechops.AnomalyStageCandidate, StageCandidate},
		{mechops.AnomalyStageShadow, StageShadow},
		{mechops.AnomalyStageCanary, StageCanary},
		{mechops.AnomalyStageActive, StageActive},
		{mechops.AnomalyStageRetired, StageRetired},
	}
	for _, p := range pairs {
		if p[0] != p[1] {
			t.Fatalf("stage 字符串漂了：model=%q biz=%q", p[0], p[1])
		}
	}
	// 闭集必须逐值相等（数量与内容）。
	if len(mechops.AllAnomalyStages()) != 5 {
		t.Fatalf("stage 闭集 = %v，want 5 个值", mechops.AllAnomalyStages())
	}
	for _, v := range mechops.AllVerdicts() {
		if !mechops.IsVerdict(v) {
			t.Fatalf("IsVerdict(%q) = false", v)
		}
	}
	if len(mechops.AllVerdicts()) != 3 {
		t.Fatalf("verdict 闭集 = %v，want 3 个值", mechops.AllVerdicts())
	}
	// 共享知识第 5 条：分桶只有 SymptomBucket 一处。
	if SymptomWindowSeconds != mechops.DefaultMergeWindowSeconds {
		t.Fatalf("SymptomWindowSeconds=%d != DefaultMergeWindowSeconds=%d："+
			"两个时间口径若不同，同一份数据会跑出两个桶",
			SymptomWindowSeconds, mechops.DefaultMergeWindowSeconds)
	}
}

// ---------------------------------------------------------------------------
// 一、词面相似度（rune 2-gram Jaccard，整数千分比）
// ---------------------------------------------------------------------------

func TestMergeSimilarityBPBounds(t *testing.T) {
	if got := mergeSimilarityBP("核心交换机失联", "核心交换机失联"); got != 1000 {
		t.Fatalf("同一串 = %d，want 1000", got)
	}
	if got := mergeSimilarityBP("核心交换机失联", "摄像机离线"); got != 0 {
		t.Fatalf("完全不重合 = %d，want 0", got)
	}
	// 手算：两串各 6 个 2-gram，交集 4，并集 8 → 4000/8 = 500。
	a, b := "核心交换机失联", "核心交换机离线"
	if got := mergeSimilarityBP(a, b); got != 500 {
		t.Fatalf("手算值 = %d，want 500（拒绝把口径改成别的相似度）", got)
	}
	// 长度 < 2 的标题 → 0（不给"太短所以相同"开后门）。
	if got := mergeSimilarityBP("A", "A"); got != 0 {
		t.Fatalf("单字标题 = %d，want 0（单字不携带可区分信息，不许无条件合并）", got)
	}
	// 对称 + 确定性：同一对标题永远同一个数（可复算的前提）。
	if mergeSimilarityBP(a, b) != mergeSimilarityBP(b, a) {
		t.Fatal("相似度不对称")
	}
	for i := 0; i < 3; i++ {
		if mergeSimilarityBP(a, b) != 500 {
			t.Fatal("同一对标题两次算出不同的数")
		}
	}
}

// ---------------------------------------------------------------------------
// 二、代表法（**不链式吞并**）—— 本期最关键的反向用例
// ---------------------------------------------------------------------------

// TestClusterMergesRepresentativeMethodBreaksChains 是"不许用误合并换压缩比"
// 的守卫。
//
// 三条标题（2-gram 集合）：
//
//	A = abcdefghij          → 9 个 gram
//	B = abcdefghijklmno     → 14 个 gram   sim(A,B) = 9/14 = 642‰  ≥ 600 → 并入 A 的簇
//	C = efghijklmnopq       → 12 个 gram   sim(B,C) = 10/16 = 625‰ ≥ 600
//	                                        sim(A,C) = 5/16 = 312‰  < 600 → 不并入
//
// 单链接（union-find）会把 B 当成桥 → A、B、C 三条成 **1 个簇**（"把几乎所有
// 告警并成一条"正是这条路）。代表法只要求"成员与**代表**相似"，链被结构性
// 切断 → **2 个簇**。
func TestClusterMergesRepresentativeMethodBreaksChains(t *testing.T) {
	// 先钉住三个相似度，避免以后有人改算法时这条用例静默变成别的形状。
	if got := mergeSimilarityBP("abcdefghij", "abcdefghijklmno"); got != 642 {
		t.Fatalf("sim(A,B) = %d，want 642", got)
	}
	if got := mergeSimilarityBP("abcdefghijklmno", "efghijklmnopq"); got != 625 {
		t.Fatalf("sim(B,C) = %d，want 625", got)
	}
	if got := mergeSimilarityBP("abcdefghij", "efghijklmnopq"); got != 312 {
		t.Fatalf("sim(A,C) = %d，want 312", got)
	}

	rows := []MergeRow{
		mergeRow(1, 7, "server_unreachable", "abcdefghij", "P2", mergeBase),
		mergeRow(2, 7, "server_unreachable", "abcdefghijklmno", "P2", mergeBase.Add(time.Second)),
		mergeRow(3, 7, "server_unreachable", "efghijklmnopq", "P2", mergeBase.Add(2*time.Second)),
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 2 {
		t.Fatalf("簇数 = %d，want 2（单链接会给出 1 —— 那正是「用误合并换压缩比」的路）",
			len(out.Clusters))
	}
	if len(out.Clusters[0].MemberIDs) != 2 || len(out.Clusters[1].MemberIDs) != 1 {
		t.Fatalf("簇大小 = (%d, %d)，want (2, 1)",
			len(out.Clusters[0].MemberIDs), len(out.Clusters[1].MemberIDs))
	}
}

// ---------------------------------------------------------------------------
// 三、两个硬闸：FA 与时间
// ---------------------------------------------------------------------------

func TestClusterMergesHardGates(t *testing.T) {
	title := "核心交换机失联"

	// ① 同 FA 同桶同标题 → 1 个簇
	same := []MergeRow{
		mergeRow(1, 7, "server_unreachable", title, "P2", mergeBase),
		mergeRow(2, 7, "server_unreachable", title, "P2", mergeBase.Add(30*time.Second)),
	}
	if out := clusterMerges(same, mechops.MergeParams{}, nil); len(out.Clusters) != 1 {
		t.Fatalf("同 FA 同桶 = %d 个簇，want 1", len(out.Clusters))
	}

	// ② 跨 FA → 不合并
	crossFa := []MergeRow{
		mergeRow(1, 7, "server_unreachable", title, "P2", mergeBase),
		mergeRow(2, 8, "server_unreachable", title, "P2", mergeBase),
	}
	out := clusterMerges(crossFa, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 2 {
		t.Fatalf("跨 FA = %d 个簇，want 2（跨功能体合并等于把两件不相关的事说成一件事）", len(out.Clusters))
	}

	// ③ 跨 10 分钟桶 → 不合并（**压缩比作弊的第一号入口**）
	crossBucket := []MergeRow{
		mergeRow(1, 7, "server_unreachable", title, "P2", mergeBase),
		mergeRow(2, 7, "server_unreachable", title, "P2", mergeBase.Add(SymptomWindowSeconds*time.Second+time.Second)),
	}
	if out := clusterMerges(crossBucket, mechops.MergeParams{}, nil); len(out.Clusters) != 2 {
		t.Fatalf("跨桶 = %d 个簇，want 2（跨窗合并能把 3 天的持续故障并成一条）", len(out.Clusters))
	}

	// ④ fa_id == 0 → 不成簇、计入 fa_unassigned、不进 fa_scoped 分母
	unassigned := []MergeRow{
		mergeRow(1, 0, "server_unreachable", title, "P2", mergeBase),
		mergeRow(2, 0, "server_unreachable", title, "P2", mergeBase),
		mergeRow(3, 7, "server_unreachable", title, "P2", mergeBase),
	}
	out = clusterMerges(unassigned, mechops.MergeParams{}, nil)
	if out.FaUnassigned != 2 || out.FaAttributed != 1 {
		t.Fatalf("fa_unassigned=%d fa_attributed=%d，want 2/1", out.FaUnassigned, out.FaAttributed)
	}
	if len(out.Clusters) != 1 {
		t.Fatalf("簇数 = %d，want 1（没有归属的行逐条不成簇）", len(out.Clusters))
	}
	if out.Incidents != 3 {
		t.Fatalf("incidents = %d，want 3（全部行都算 incidents）", out.Incidents)
	}
}

// ---------------------------------------------------------------------------
// 四、簇内不同 fault_code 上限 2
// ---------------------------------------------------------------------------

func TestClusterMergesCodeCap(t *testing.T) {
	title := "核心交换机失联"
	rows := []MergeRow{
		mergeRow(1, 7, "server_unreachable", title, "P2", mergeBase),
		mergeRow(2, 7, "camera_offline", title, "P2", mergeBase),
		// 第三种码：前两个码已经把上限占满 → 自成新簇
		mergeRow(3, 7, "vms_comm_lost", title, "P2", mergeBase),
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 2 {
		t.Fatalf("簇数 = %d，want 2（第三种码必须自成簇）", len(out.Clusters))
	}
	for _, c := range out.Clusters {
		if len(c.Codes) > mechops.DefaultMergeMaxClusterCodes {
			t.Fatalf("簇内码数 = %d，超过上限 %d", len(c.Codes), mechops.DefaultMergeMaxClusterCodes)
		}
	}
	// 两条码的簇应当跨码；跨码簇/对数必须被算出来（无监督代理量）。
	if out.Clusters[0].Codes[0] == out.Clusters[0].Codes[len(out.Clusters[0].Codes)-1] {
		t.Fatal("跨码簇没有真的跨码")
	}
}

// ---------------------------------------------------------------------------
// 五、P1 必是代表 + 分区断言
// ---------------------------------------------------------------------------

func TestClusterMergesP1IsAlwaysRepresentative(t *testing.T) {
	title := "核心交换机失联"
	// P1 行的时间**更晚**、id **更大**：若排序只按时间，代表会是 P2 那条。
	rows := []MergeRow{
		mergeRow(1, 7, "server_unreachable", title, "P2", mergeBase),
		mergeRow(2, 7, "server_unreachable", title, "P2", mergeBase.Add(30*time.Second)),
		mergeRow(3, 7, "server_unreachable", title, "P1", mergeBase.Add(60*time.Second)),
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 1 {
		t.Fatalf("簇数 = %d，want 1", len(out.Clusters))
	}
	c := out.Clusters[0]
	if !c.HasP1 {
		t.Fatal("簇 has_p1 = false（簇里有 P1 成员）")
	}
	if c.RepresentativeID != 3 {
		t.Fatalf("代表 = %d，want 3（P1 优先）—— P1 被非 P1 的告警代表就是漏报", c.RepresentativeID)
	}
	if c.RepLevel != mechops.LevelP1 {
		t.Fatalf("代表级别 = %q，want P1", c.RepLevel)
	}
	if c.LevelMax != mechops.LevelP1 {
		t.Fatalf("level_max = %q，want P1（级别只升不降）", c.LevelMax)
	}
	if out.P1Hidden != 0 {
		t.Fatalf("p1_hidden = %d，want 0", out.P1Hidden)
	}
	if out.IncidentsP1 != 1 || out.ClustersP1 != 1 {
		t.Fatalf("p1 计数 = (%d, %d)，want (1, 1)", out.IncidentsP1, out.ClustersP1)
	}
}

// TestClusterMergesPartitionHolds 守"合并不产生无声删除"。
//
// 丢行是提高压缩比最省事的办法（把 1000 行里的 500 行"归并"掉）。分区断言
// 在 clusterMerges 末尾 panic，这条用例断言的是它的**结果**：Σ 簇大小 ==
// 参与聚类的行数。
func TestClusterMergesPartitionHolds(t *testing.T) {
	rows := []MergeRow{
		mergeRow(1, 7, "server_unreachable", "核心交换机失联", "P2", mergeBase),
		mergeRow(2, 7, "server_unreachable", "核心交换机失联", "P2", mergeBase.Add(time.Second)),
		mergeRow(3, 0, "server_unreachable", "核心交换机失联", "P2", mergeBase),
		mergeRow(4, 9, "camera_offline", "摄像机离线", "P3", mergeBase),
		mergeRow(5, 9, "camera_offline", "摄像机离线", "P3", mergeBase.Add(time.Second)),
		mergeRow(6, 9, "camera_offline", "摄像机离线", "P3", mergeBase.Add(20*time.Minute)),
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	total := 0
	for _, c := range out.Clusters {
		total += len(c.MemberIDs)
	}
	if total != out.FaAttributed {
		t.Fatalf("Σ 簇大小 = %d != fa_attributed = %d", total, out.FaAttributed)
	}
	if out.Incidents != len(rows) {
		t.Fatalf("incidents = %d，want %d", out.Incidents, len(rows))
	}
	if out.FaUnassigned != 1 {
		t.Fatalf("fa_unassigned = %d，want 1", out.FaUnassigned)
	}
	// 每一条 incident 必须恰好出现在一个簇里（不能重复计）。
	seen := map[uint64]int{}
	for _, c := range out.Clusters {
		for _, id := range c.MemberIDs {
			seen[id]++
		}
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("incident %d 出现在 %d 个簇里", id, n)
		}
	}
}

// TestClusterMergesDeterministic 守"同一批数据两次算出同一份 payload"。
//
// 输入切片**顺序打乱**之后，簇的构成、代表、序号都必须一致 —— 否则 replay
// hash 会随机不相等，而"指标可复现"就成了一句空话。
func TestClusterMergesDeterministic(t *testing.T) {
	build := func(reverse bool) clusterOutcome {
		rows := []MergeRow{
			mergeRow(1, 7, "server_unreachable", "核心交换机失联", "P2", mergeBase),
			mergeRow(2, 7, "server_unreachable", "核心交换机失联", "P2", mergeBase.Add(time.Second)),
			mergeRow(3, 9, "camera_offline", "摄像机离线", "P3", mergeBase),
			mergeRow(4, 9, "camera_offline", "摄像机离线", "P1", mergeBase.Add(2*time.Second)),
		}
		if reverse {
			for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
				rows[i], rows[j] = rows[j], rows[i]
			}
		}
		return clusterMerges(rows, mechops.MergeParams{}, nil)
	}
	a, b := build(false), build(true)
	if len(a.Clusters) != len(b.Clusters) {
		t.Fatalf("簇数不稳定：%d vs %d", len(a.Clusters), len(b.Clusters))
	}
	for i := range a.Clusters {
		if a.Clusters[i].RepresentativeID != b.Clusters[i].RepresentativeID {
			t.Fatalf("簇 %d 的代表不稳定：%d vs %d",
				i, a.Clusters[i].RepresentativeID, b.Clusters[i].RepresentativeID)
		}
		if a.Clusters[i].FaID != b.Clusters[i].FaID || !a.Clusters[i].Bucket.Equal(b.Clusters[i].Bucket) {
			t.Fatalf("簇 %d 的基桶键不稳定", i)
		}
	}
}

// ---------------------------------------------------------------------------
// 六、误合并（同簇内 is_true 冲突率）
// ---------------------------------------------------------------------------

func TestEvaluateMisMergeConflictAndUnknown(t *testing.T) {
	rows := []MergeRow{
		mergeRow(1, 7, "server_unreachable", "核心交换机失联", "P2", mergeBase),
		mergeRow(2, 7, "server_unreachable", "核心交换机失联", "P2", mergeBase.Add(time.Second)),
		mergeRow(3, 9, "camera_offline", "摄像机离线", "P3", mergeBase),
		mergeRow(4, 9, "camera_offline", "摄像机离线", "P3", mergeBase.Add(time.Second)),
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 2 {
		t.Fatalf("簇数 = %d，want 2", len(out.Clusters))
	}

	// ① 簇 1 内 true/false 冲突 → 冲突簇 +1；簇 2 全是 unknown → 不进任何一边。
	labels := []LabelExportRow{
		{IncidentID: 1, IsTrue: "true"},
		{IncidentID: 2, IsTrue: "false"},
		{IncidentID: 3, IsTrue: "unknown"},
		{IncidentID: 4, IsTrue: "unknown"},
	}
	got := evaluateMisMerge(out, labels, true)
	if got.LabeledIncidents != 2 {
		t.Fatalf("labeled_incidents = %d，want 2（unknown 既不进分子也不进分母）", got.LabeledIncidents)
	}
	if got.LabeledClusters != 1 {
		t.Fatalf("labeled_clusters = %d，want 1（只有 ≥2 条已标注成员的簇才进分母）", got.LabeledClusters)
	}
	if got.Conflicting != 1 {
		t.Fatalf("conflicting = %d，want 1", got.Conflicting)
	}
	// 门槛未达（2 < 200）→ 必须是 unverified / insufficient_labels，score 为 NULL。
	if got.Verdict != mechops.VerdictUnverified || got.VerdictReason != mechops.VerdictReasonInsufficientLabels {
		t.Fatalf("verdict = (%s, %s)，want (unverified, insufficient_labels)", got.Verdict, got.VerdictReason)
	}
	if got.RatioBP != nil {
		t.Fatalf("未达门槛却给出了 ratio_bp = %d（必须是 NULL）", *got.RatioBP)
	}

	// ② labelsWired=false → 同样 unverified / insufficient_labels（**不是 501**）。
	if v := evaluateMisMerge(out, nil, false); v.Verdict != mechops.VerdictUnverified ||
		v.VerdictReason != mechops.VerdictReasonInsufficientLabels {
		t.Fatalf("未装配标注端口 → (%s, %s)", v.Verdict, v.VerdictReason)
	}

	// ③ 无监督代理量：两条码的簇算 1 个跨码簇、1 对跨码成员对。
	if got.CrossCodeClusters != 0 || got.CrossCodePairs != 0 {
		t.Fatalf("这两簇各只有一个码，跨码量应为 0，得到 (%d, %d)",
			got.CrossCodeClusters, got.CrossCodePairs)
	}
}

// TestEvaluateMisMergeThresholdAt200 钉住 200 条门槛的两个方向。
//
//	200 条且零冲突 → pass（ratio_bp 0 <= 50）
//	199 条         → unverified / insufficient_labels
func TestEvaluateMisMergeThresholdAt200(t *testing.T) {
	// 造 N 个"2 成员且都已标注"的簇：N 个簇 = 2N 条已标注 incident。
	build := func(clusters int) (clusterOutcome, []LabelExportRow) {
		out := clusterOutcome{}
		labels := make([]LabelExportRow, 0, clusters*2)
		for i := 0; i < clusters; i++ {
			base := uint64(i*2 + 1)
			out.Clusters = append(out.Clusters, mergeCluster{
				RepresentativeID: base,
				MemberIDs:        []uint64{base, base + 1},
				Codes:            []string{"server_unreachable"},
			})
			// 两条都标 true（同真，不冲突）
			labels = append(labels,
				LabelExportRow{IncidentID: base, IsTrue: "true"},
				LabelExportRow{IncidentID: base + 1, IsTrue: "true"})
		}
		return out, labels
	}

	out100, labels100 := build(100) // 200 条已标注
	got := evaluateMisMerge(out100, labels100, true)
	if got.LabeledIncidents != 200 {
		t.Fatalf("labeled_incidents = %d，want 200", got.LabeledIncidents)
	}
	if got.Verdict != mechops.VerdictPass {
		t.Fatalf("verdict = (%s, %s)，want pass（200 条、零冲突）", got.Verdict, got.VerdictReason)
	}
	if got.RatioBP == nil || *got.RatioBP != 0 {
		t.Fatalf("ratio_bp = %v，want 0", got.RatioBP)
	}
	if got.TargetBP != aiEvalMisMergeTargetBP || got.MinLabels != aiEvalMinLabels {
		t.Fatalf("target/min = (%d, %d)，want (%d, %d)",
			got.TargetBP, got.MinLabels, aiEvalMisMergeTargetBP, aiEvalMinLabels)
	}

	// 199 条（100 个簇里的最后两条只标了一条 → 199 条已标注，且那个簇仍是
	// "≥2 条已标注"吗？不是 —— 所以分母也变。这里直接构造 199 条：99 个双标注
	// 簇 + 1 个单标注 incident 落在第 100 个簇里）
	out199, labels199 := build(100)
	labels199 = labels199[:len(labels199)-1]
	labels199 = append(labels199, LabelExportRow{IncidentID: 200, IsTrue: "unknown"})
	got199 := evaluateMisMerge(out199, labels199, true)
	if got199.LabeledIncidents != 199 {
		t.Fatalf("labeled_incidents = %d，want 199", got199.LabeledIncidents)
	}
	if got199.Verdict != mechops.VerdictUnverified ||
		got199.VerdictReason != mechops.VerdictReasonInsufficientLabels {
		t.Fatalf("199 条 → (%s, %s)，want (unverified, insufficient_labels)",
			got199.Verdict, got199.VerdictReason)
	}
	if got199.RatioBP != nil {
		t.Fatal("199 条却给出了 ratio_bp")
	}
}

// TestEvaluateMisMergeTruncatedIsUnverified 守"下界不能判达标"。
//
// 截断会让"已标注成员少的簇"被漏掉 → 冲突簇数被低估 → 误合并看起来**更好**。
// 那是最危险的方向，所以一条 truncated 的窗口只能是 unverified。
func TestEvaluateMisMergeTruncatedIsUnverified(t *testing.T) {
	out := clusterOutcome{Truncated: true}
	labels := make([]LabelExportRow, 0, 200)
	for i := 1; i <= 200; i++ {
		out.Clusters = append(out.Clusters, mergeCluster{
			RepresentativeID: uint64(i), MemberIDs: []uint64{uint64(i), uint64(i + 1000)},
		})
		labels = append(labels,
			LabelExportRow{IncidentID: uint64(i), IsTrue: "true"},
			LabelExportRow{IncidentID: uint64(i + 1000), IsTrue: "true"})
	}
	got := evaluateMisMerge(out, labels, true)
	if got.Verdict != mechops.VerdictUnverified || got.VerdictReason != mechops.VerdictReasonTruncatedWindow {
		t.Fatalf("truncated → (%s, %s)，want (unverified, truncated_window)", got.Verdict, got.VerdictReason)
	}
	if got.RatioBP != nil {
		t.Fatal("truncated 却给出了 ratio_bp")
	}
}

// ---------------------------------------------------------------------------
// 七、影子 2 周（复用 T-19 的挂钟口径）
// ---------------------------------------------------------------------------

func TestMergeStageVerdictBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.Local)

	// ① 刚好满 14 天 + 有数据 → ready
	v := mergeStageVerdict(StageShadow, now.Add(-ShadowMinDuration), 1, now)
	if v.Reason != mergeStageReasonReady {
		t.Fatalf("满 14 天 + 有数据 → reason=%q，want %q", v.Reason, mergeStageReasonReady)
	}
	if v.Next != "" {
		t.Fatalf("Next = %q，want 空（**本期不做转正**，转正留给 T-48）", v.Next)
	}

	// ② 差 1 秒 → 拦住，并说清还差几天
	v = mergeStageVerdict(StageShadow, now.Add(-ShadowMinDuration+time.Second), 5, now)
	if v.Reason != StageReasonWaitShadow {
		t.Fatalf("差 1 秒 → reason=%q，want %q", v.Reason, StageReasonWaitShadow)
	}
	if !strings.Contains(v.Detail, "1 more day") {
		t.Fatalf("detail = %q，want 含 \"1 more day\"", v.Detail)
	}

	// ③ 14 天已满但一块数据都没有 → **同样拦住**（「两周没告警」不是证明）
	v = mergeStageVerdict(StageShadow, now.Add(-ShadowMinDuration-time.Hour), 0, now)
	if v.Reason != mechops.VerdictReasonNoSamples {
		t.Fatalf("无数据 → reason=%q，want %q", v.Reason, mechops.VerdictReasonNoSamples)
	}

	// ④ retired 是终态
	if v := mergeStageVerdict(StageRetired, now, 10, now); v.Reason != StageReasonTerminal {
		t.Fatalf("retired → reason=%q，want %q", v.Reason, StageReasonTerminal)
	}
	// ⑤ 常量由 ShadowMinDuration 推出（不另写一个 14）
	if aiEvalShadowMinDays != 14 {
		t.Fatalf("aiEvalShadowMinDays = %d，want 14", aiEvalShadowMinDays)
	}
}

// ---------------------------------------------------------------------------
// 八、AnomalyScoreOf：口径的唯一出处
// ---------------------------------------------------------------------------

// TestAnomalyScoreOfCoversClosedSetProduct 覆盖 kind 闭集 × subject_type 闭集的
// **全部合法组合**：每一个要么有明确口径，要么是 unknown（不许"用默认值兜底"）。
func TestAnomalyScoreOfCoversClosedSetProduct(t *testing.T) {
	want := map[string]struct {
		metric string
		target int
	}{
		mechops.AnomalyKindMerge + "|" + mechops.AnomalySubjectMergeDay:                {AnomalyMetricCompression, 500},
		mechops.AnomalyKindMerge + "|" + mechops.AnomalySubjectEval:                    {AnomalyMetricCompression, 500},
		mechops.AnomalyKindRootCause + "|" + mechops.AnomalySubjectRootCauseQualityDay: {AnomalyMetricTop5, 800},
		mechops.AnomalyKindRootCause + "|" + mechops.AnomalySubjectEval:                {AnomalyMetricTop5, 800},
		mechops.AnomalyKindRootCause + "|" + mechops.AnomalySubjectEvalCase:            {AnomalyMetricTop5, 800},
	}
	for _, kind := range mechops.AllAnomalyKinds() {
		for _, subject := range mechops.AllAnomalySubjectTypes() {
			metric, target := AnomalyScoreOf(kind, subject)
			key := kind + "|" + subject
			if w, ok := want[key]; ok {
				if metric != w.metric || target != w.target {
					t.Errorf("(%s,%s) = (%q, %d)，want (%q, %d)", kind, subject, metric, target, w.metric, w.target)
				}
				continue
			}
			// 未登记的组合必须是 unknown（**不是**"用 kind 的默认口径"）：
			// (merge, rootcause_quality_day) 是串线的产物，按 kind 算会让一条
			// 错标的行看起来有口径。
			if metric != "" || target != 0 {
				t.Errorf("(%s,%s) 未登记却给出了 (%q, %d)（必须 unknown_metric）", kind, subject, metric, target)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 九、buildResult 的三态断言（`score == nil ⟺ unverified`）
// ---------------------------------------------------------------------------

func TestBuildResultVerdictTriState(t *testing.T) {
	now := time.Date(2026, 12, 12, 1, 0, 0, 0, time.Local)
	base := anomalyResultInput{
		ModelID: 1, ModelVersion: 1,
		Kind: mechops.AnomalyKindMerge, SubjectType: mechops.AnomalySubjectMergeDay,
		SubjectID: 12345, RanAt: now, Payload: map[string]int{"incidents": 6},
	}

	cases := []struct {
		name       string
		mutate     func(*anomalyResultInput)
		wantVerdct string
		wantReason string
		wantScore  *int
	}{
		{"算得出且达标", func(in *anomalyResultInput) { in.Num, in.Den = 500, 1000 },
			mechops.VerdictPass, mechops.VerdictReasonOK, intPtr(500)},
		{"算得出但不达标", func(in *anomalyResultInput) { in.Num, in.Den = 499, 1000 },
			mechops.VerdictFail, mechops.VerdictReasonMetricBelowTarget, intPtr(499)},
		{"分母为 0", func(in *anomalyResultInput) { in.Num, in.Den = 0, 0 },
			mechops.VerdictUnverified, mechops.VerdictReasonNoSamples, nil},
		{"窗口截断", func(in *anomalyResultInput) { in.Num, in.Den, in.Truncated = 900, 1000, true },
			mechops.VerdictUnverified, mechops.VerdictReasonTruncatedWindow, nil},
		{"标注不足", func(in *anomalyResultInput) {
			in.Num, in.Den = 0, 10
			in.Blocked = mechops.VerdictReasonInsufficientLabels
		}, mechops.VerdictUnverified, mechops.VerdictReasonInsufficientLabels, nil},
		{"未知口径", func(in *anomalyResultInput) {
			in.Kind, in.SubjectType = mechops.AnomalyKindMerge, mechops.AnomalySubjectRootCauseQualityDay
			in.Num, in.Den = 900, 1000
		}, mechops.VerdictUnverified, mechops.VerdictReasonUnknownMetric, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base
			c.mutate(&in)
			res := buildResult(in)
			if res.Verdict != c.wantVerdct || res.VerdictReason != c.wantReason {
				t.Fatalf("verdict = (%s, %s)，want (%s, %s)",
					res.Verdict, res.VerdictReason, c.wantVerdct, c.wantReason)
			}
			// 硬断言：`score == nil ⟺ verdict == unverified`
			if (res.Score == nil) != (res.Verdict == mechops.VerdictUnverified) {
				t.Fatalf("score==nil 与 unverified 不等价：score=%v verdict=%s", res.Score, res.Verdict)
			}
			if c.wantScore == nil {
				if res.Score != nil {
					t.Fatalf("score = %d，want nil", *res.Score)
				}
			} else if res.Score == nil || *res.Score != *c.wantScore {
				t.Fatalf("score = %v，want %d", res.Score, *c.wantScore)
			}
			if !mechops.IsVerdict(res.Verdict) || !mechops.IsVerdictReason(res.VerdictReason) {
				t.Fatalf("出了闭集：(%s, %s)", res.Verdict, res.VerdictReason)
			}
			if res.PayloadJSON == "" {
				t.Fatal("payload_json 为空")
			}
		})
	}
}

// TestBuildResultNeverPassesWithoutGoldenSet 守"没有金标集就出不了 pass"。
//
// 这是本期的核心承诺：`pass` 的出现条件在代码里是**构造期断言**，不是"我们
// 记得不写"。把 blocked 设成 no_golden_set 之后，即使 num/den 看起来是 100%，
// 也只能是 unverified。
func TestBuildResultNeverPassesWithoutGoldenSet(t *testing.T) {
	for _, blocked := range []string{
		mechops.VerdictReasonNoGoldenSet,
		mechops.VerdictReasonGoldenSetTooSmall,
		mechops.VerdictReasonInsufficientLabels,
	} {
		res := buildResult(anomalyResultInput{
			ModelID: 2, ModelVersion: 1,
			Kind: mechops.AnomalyKindRootCause, SubjectType: mechops.AnomalySubjectRootCauseQualityDay,
			SubjectID: 999, Num: 100, Den: 100, Blocked: blocked,
			Payload: map[string]int{"hits": 100}, RanAt: time.Now(),
		})
		if res.Verdict == mechops.VerdictPass {
			t.Fatalf("blocked=%s 却给出了 pass（100/100 也不行）", blocked)
		}
		if res.Score != nil {
			t.Fatalf("blocked=%s 却给出了 score=%d", blocked, *res.Score)
		}
	}
}

// ---------------------------------------------------------------------------
// 十、金标集与 Top-5（T47-2）
// ---------------------------------------------------------------------------

// rcView 造一条"榜上有 N 条候选"的根因视图（只填 Top-5 度量要读的字段）。
func rcView(incidentID uint64, resourceIDs ...uint64) *RootCauseView {
	v := &RootCauseView{IncidentID: incidentID, ScoringVersion: RootCauseScoringVersion}
	for i, id := range resourceIDs {
		v.Candidates = append(v.Candidates, RootCauseCandidate{Rank: i + 1, ResourceID: id})
	}
	return v
}

// evalResultRow 造一行 subject_type='eval' 的结果（payload 是一条金标案例）。
func evalResultRow(payload string) mechops.AnomalyResult {
	return mechops.AnomalyResult{
		ModelID: 2, ModelVersion: 1,
		SubjectType: mechops.AnomalySubjectEval, SubjectID: 1,
		PayloadJSON: payload, RanAt: time.Now(),
	}
}

// TestGoldenCasesOfTopic 金标集解析：坏 JSON / 缺键的行被跳过（不猜）。
func TestGoldenCasesOf(t *testing.T) {
	rows := []mechops.AnomalyResult{
		evalResultRow(`{"case_id":1,"incident_id":101,"resource_id":9001,"scoring_version":"rc-v1"}`),
		evalResultRow(`{}`),
		evalResultRow(`not json`),
		evalResultRow(`{"case_id":2,"incident_id":0,"resource_id":9002}`),
		evalResultRow(`{"case_id":3,"incident_id":102,"resource_id":9003,"scoring_version":"rc-v1"}`),
	}
	got := goldenCasesOf(rows)
	if len(got) != 2 {
		t.Fatalf("解析出 %d 条案例，want 2（坏 JSON 与缺键的必须跳过，不能当成命中）", len(got))
	}
	if got[0].IncidentID != 101 || got[1].ResourceID != 9003 {
		t.Fatalf("解析结果不对：%+v", got)
	}
}

// TestEvaluateTop5CountsOnlyMatchingVersionAndSamples 覆盖「三个夹具 eval 行驱动
// 测量分支」：命中 2/3 → 666‰ → 低于 800 → fail。
func TestEvaluateTop5CountsOnlyMatchingVersionAndSamples(t *testing.T) {
	cases := []evalCase{
		{CaseID: 1, IncidentID: 101, ResourceID: 9001, ScoringVersion: "rc-v1"},
		{CaseID: 2, IncidentID: 102, ResourceID: 9002, ScoringVersion: "rc-v1"},
		{CaseID: 3, IncidentID: 103, ResourceID: 9003, ScoringVersion: "rc-v1"},
		// 版本不匹配：不进分母（"不同批不得混算"）
		{CaseID: 4, IncidentID: 104, ResourceID: 9004, ScoringVersion: "rc-v2"},
	}
	views := []*RootCauseView{
		rcView(101, 9001, 1, 2), // 命中（第 1 位）
		rcView(102, 3, 4, 9002), // 命中（第 3 位 —— Top-5 里就算命中）
		rcView(103, 5, 6, 7),    // 未命中
		// incident 104 没有样本（这一拍没扫到它）→ 不进分母
	}
	got := evaluateTop5(cases, views, "rc-v1", mechops.DefaultQualityTargetTop5BP, "")
	if got.Cases != 3 {
		t.Fatalf("cases = %d，want 3（v2 的与没样本的都不进分母）", got.Cases)
	}
	if got.Hits != 2 {
		t.Fatalf("hits = %d，want 2", got.Hits)
	}
	if got.HitRateBP == nil || *got.HitRateBP != 666 {
		t.Fatalf("hit_rate_bp = %d，want 666（2/3 的整数千分比：整数除法不四舍五入）", *got.HitRateBP)
	}
	if got.Verdict != mechops.VerdictFail || got.VerdictReason != mechops.VerdictReasonMetricBelowTarget {
		t.Fatalf("verdict = (%s, %s)，want (fail, metric_below_target)", got.Verdict, got.VerdictReason)
	}
}

// TestEvaluateTop5NoGoldenSetNeverPasses 三条"算不出"的口径。
func TestEvaluateTop5NoGoldenSetNeverPasses(t *testing.T) {
	views := []*RootCauseView{rcView(101, 9001)}

	// ① 没有金标集
	got := evaluateTop5(nil, views, RootCauseScoringVersion, 800, mechops.VerdictReasonNoGoldenSet)
	if got.Verdict != mechops.VerdictUnverified || got.VerdictReason != mechops.VerdictReasonNoGoldenSet {
		t.Fatalf("无金标集 → (%s, %s)", got.Verdict, got.VerdictReason)
	}
	if got.HitRateBP != nil {
		t.Fatal("无金标集却给出了 hit_rate_bp")
	}

	// ② 金标集太小
	got = evaluateTop5(nil, views, RootCauseScoringVersion, 800, mechops.VerdictReasonGoldenSetTooSmall)
	if got.VerdictReason != mechops.VerdictReasonGoldenSetTooSmall {
		t.Fatalf("金标集太小 → %q", got.VerdictReason)
	}

	// ③ 有金标集但一条都对不上样本 → 分母 0 → no_samples（**不是 0%**）
	got = evaluateTop5(
		[]evalCase{{IncidentID: 999, ResourceID: 9001, ScoringVersion: RootCauseScoringVersion}},
		views, RootCauseScoringVersion, 800, "")
	if got.Cases != 0 {
		t.Fatalf("cases = %d，want 0", got.Cases)
	}
	if got.Verdict != mechops.VerdictUnverified || got.VerdictReason != mechops.VerdictReasonNoSamples {
		t.Fatalf("分母 0 → (%s, %s)，want (unverified, no_samples)", got.Verdict, got.VerdictReason)
	}
	if got.HitRateBP != nil {
		t.Fatal("分母 0 却给出了 hit_rate_bp（0‰ 会被读成「算法全错」）")
	}
}

// ---------------------------------------------------------------------------
// 十一、replay hash
// ---------------------------------------------------------------------------

func TestReplayHashIgnoresWindowAndRanAt(t *testing.T) {
	a := `{"window":{"from":"2026-12-11T00:00:00+08:00","to":"2026-12-12T00:00:00+08:00"},` +
		`"counts":{"incidents":6,"clusters":3},"ran_at":"2026-12-12T01:00:00+08:00"}`
	b := `{"window":{"from":"2026-12-11T00:00:00+08:00","to":"2026-12-12T00:00:00+08:00"},` +
		`"counts":{"incidents":6,"clusters":3},"ran_at":"2026-12-13T09:30:00+08:00"}`
	if replayHash(a) != replayHash(b) {
		t.Fatal("ran_at 参与了 hash（重算必然不等 → 假红）")
	}
	c := `{"window":{"from":"2026-12-10T00:00:00+08:00","to":"2026-12-11T00:00:00+08:00"},` +
		`"counts":{"incidents":6,"clusters":3}}`
	if replayHash(a) != replayHash(c) {
		t.Fatal("window 参与了 hash（同一天的两个窗口写法本该等价）")
	}
	d := `{"counts":{"incidents":6,"clusters":4}}`
	if replayHash(a) == replayHash(d) {
		t.Fatal("计数不同却得到同一个 hash（那这个 hash 什么都没守）")
	}
	// 键顺序不影响（encoding/json 对 map 排序输出）。
	e := `{"counts":{"clusters":3,"incidents":6},"window":{"to":"x","from":"y"}}`
	if replayHash(a) != replayHash(e) {
		t.Fatal("hash 依赖键顺序（map 遍历会让它随机变化）")
	}
	if replayHash("") != "" || replayHash("not json") != "" {
		t.Fatal("坏输入必须返回空串而不是某个「看起来合法」的 hash")
	}
}

// ---------------------------------------------------------------------------
// 十二、两条报表在空库上的诚实读数
// ---------------------------------------------------------------------------

// TestMergeShadowReportOnEmptyTable 空库：200 报表 + unverified/no_samples。
func TestMergeShadowReportOnEmptyTable(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	repo := &fakeAIEvalRepo{model: mergeTestModel(now)}
	svc := New(Options{AIEval: repo})

	report, err := svc.MergeShadowReport(context.Background(), Scope{IsSuperuser: true},
		MergeShadowQuery{From: now.Add(-24 * time.Hour), To: now})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	if report.Counts.Incidents != 0 || report.Counts.Clusters != 0 {
		t.Fatalf("空窗口 counts = %+v", report.Counts)
	}
	if report.Compression.Verdict != mechops.VerdictUnverified ||
		report.Compression.VerdictReason != mechops.VerdictReasonNoSamples {
		t.Fatalf("空窗口 compression = (%s, %s)，want (unverified, no_samples)",
			report.Compression.Verdict, report.Compression.VerdictReason)
	}
	if report.Compression.FaScopedBP != nil || report.Compression.OverallBP != nil {
		t.Fatalf("空窗口给出了 bp：%v / %v（必须是 null 而不是 0）",
			report.Compression.FaScopedBP, report.Compression.OverallBP)
	}
	if report.MisMerge.Verdict != mechops.VerdictUnverified {
		t.Fatalf("未装配标注端口时 mis_merge 必须是 unverified，得到 %s", report.MisMerge.Verdict)
	}
	// 影子期刚开始 → 不能转正，且必须说清原因。
	if report.Shadow.ReadyToUnwind {
		t.Fatal("刚刚开始的影子窗口却 ready_to_unwind = true")
	}
	if report.Shadow.Reason != StageReasonWaitShadow {
		t.Fatalf("shadow.reason = %q，want %q", report.Shadow.Reason, StageReasonWaitShadow)
	}
	if report.Shadow.ShadowMinDays != 14 {
		t.Fatalf("shadow_min_days = %d，want 14", report.Shadow.ShadowMinDays)
	}
	// 两个口径必须同时存在（结构上不允许只看压缩比）。
	if report.MisMerge.TargetBP != aiEvalMisMergeTargetBP ||
		report.Compression.TargetBP != aiEvalCompressionTargetBP {
		t.Fatalf("target 段缺失：compression=%d mis_merge=%d",
			report.Compression.TargetBP, report.MisMerge.TargetBP)
	}
	// 没有症状端口 → comparison 的正式口径是 null（不是 0）。
	if report.Comparison.SymptomFormalRatioBP != nil {
		t.Fatal("没有症状端口却给出了 symptom_formal_ratio_bp")
	}
	if report.Comparison.Note == "" {
		t.Fatal("comparison.note 为空（两个口径不可相加的说明必须在数据旁边）")
	}
	if report.Params.ParamsHash != repo.model.ParamsHash {
		t.Fatalf("params_hash = %q，want %q", report.Params.ParamsHash, repo.model.ParamsHash)
	}
	if report.Replay.Hash == "" {
		t.Fatal("replay.hash 为空（可复现的机读化没有输出）")
	}
}

// TestMergeShadowReportCompressionAndP1 有数据时的压缩比 / P1 / 簇明细。
func TestMergeShadowReportCompressionAndP1(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	title := "核心交换机失联"
	repo := &fakeAIEvalRepo{
		model: mergeTestModel(now),
		rows: []MergeRow{
			// 3 条同 FA 同标题 → 1 个簇（压缩掉 2 条）
			mergeRow(1, 7, "server_unreachable", title, "P1", mergeBase),
			mergeRow(2, 7, "server_unreachable", title, "P1", mergeBase.Add(time.Second)),
			mergeRow(3, 7, "server_unreachable", title, "P2", mergeBase.Add(2*time.Second)),
			// 1 条无归属 → 不成簇、不进 fa_scoped 分母
			mergeRow(4, 0, "camera_offline", "摄像机离线", "P3", mergeBase),
		},
	}
	svc := New(Options{AIEval: repo})
	report, err := svc.MergeShadowReport(context.Background(), Scope{IsSuperuser: true},
		MergeShadowQuery{From: now.Add(-24 * time.Hour), To: now})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	if report.Counts.Incidents != 4 || report.Counts.FaAttributed != 3 || report.Counts.Clusters != 1 {
		t.Fatalf("counts = %+v，want incidents=4 fa_attributed=3 clusters=1", report.Counts)
	}
	// fa_scoped_bp = (3-1)*1000/3 = 666 ≥ 500 → pass
	if report.Compression.FaScopedBP == nil || *report.Compression.FaScopedBP != 666 {
		t.Fatalf("fa_scoped_bp = %v，want 666", report.Compression.FaScopedBP)
	}
	// overall_bp = (4-1)*1000/4 = 750（**另一个口径**，同时披露）
	if report.Compression.OverallBP == nil || *report.Compression.OverallBP != 750 {
		t.Fatalf("overall_bp = %v，want 750", report.Compression.OverallBP)
	}
	if report.Compression.Verdict != mechops.VerdictPass || !report.Compression.MeetsTarget {
		t.Fatalf("compression = (%s, meets=%v)，want (pass, true)",
			report.Compression.Verdict, report.Compression.MeetsTarget)
	}
	// P1：3 条 P1，簇带 P1；漏报必须是 0。
	if report.P1.IncidentsWithP1 != 2 || report.P1.P1Hidden != 0 ||
		report.P1.Verdict != mechops.VerdictPass {
		t.Fatalf("p1 = %+v", report.P1)
	}
	// 簇明细：代表是 P1（id 1，时间最早）
	if len(report.Clusters) != 1 || report.Clusters[0].Rep != 1 || !report.Clusters[0].HasP1 {
		t.Fatalf("clusters = %+v", report.Clusters)
	}
	if len(report.Clusters[0].Members) != 3 {
		t.Fatalf("簇成员 = %v，want 3 个", report.Clusters[0].Members)
	}
	// 截断为 false 时不该有那条 note；无归属必须被如实披露。
	found := false
	for _, n := range report.Notes {
		if strings.Contains(n, "没有功能体归属") {
			found = true
		}
	}
	if !found {
		t.Fatalf("无归属告警没有被披露：notes = %v", report.Notes)
	}
}

// TestMergeShadowReportTruncatedIsUnverified 截断 → 主指标 unverified。
func TestMergeShadowReportTruncatedIsUnverified(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	repo := &fakeAIEvalRepo{
		model: mergeTestModel(now),
		rows: []MergeRow{
			mergeRow(1, 7, "server_unreachable", "核心交换机失联", "P2", mergeBase),
		},
		total: 50001,
	}
	svc := New(Options{AIEval: repo})
	report, err := svc.MergeShadowReport(context.Background(), Scope{IsSuperuser: true},
		MergeShadowQuery{From: now.Add(-24 * time.Hour), To: now})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	if !report.Truncated {
		t.Fatal("total(50001) > len(rows) 却没被识别为截断")
	}
	if report.Compression.Verdict != mechops.VerdictUnverified ||
		report.Compression.VerdictReason != mechops.VerdictReasonTruncatedWindow {
		t.Fatalf("截断后 compression = (%s, %s)",
			report.Compression.Verdict, report.Compression.VerdictReason)
	}
	if report.Compression.FaScopedBP != nil {
		t.Fatal("截断后仍给出了 bp（下界不能用来判达标）")
	}
	if report.P1.Verdict != mechops.VerdictUnverified {
		t.Fatalf("截断后 P1 verdict = %s，want unverified", report.P1.Verdict)
	}
}

// TestMergeShadowOnceSkipsEmptyWindow 守"空的日窗口不写行"。
//
// 一行 incidents=0 会让"没跑"与"跑了但没告警"不可分 —— 而那正是 T-19
// 「没有数据也拦住」要防的东西。
func TestMergeShadowOnceSkipsEmptyWindow(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	repo := &fakeAIEvalRepo{model: mergeTestModel(now)}
	svc := New(Options{AIEval: repo})

	w, err := svc.MergeShadowOnce(context.Background(), now)
	if err != nil {
		t.Fatalf("MergeShadowOnce: %v", err)
	}
	if w.Written != 0 || len(repo.inserted) != 0 {
		t.Fatalf("空窗口写了 %d 行（written=%d）", len(repo.inserted), w.Written)
	}
	if w.Skipped != "empty_window" {
		t.Fatalf("skipped = %q，want empty_window", w.Skipped)
	}
	// 被写的窗口必须是**昨日闭合窗口**（不是当日）。
	if repo.scanCalls != 1 {
		t.Fatalf("ScanMergeInput 调了 %d 次，want 1", repo.scanCalls)
	}
	q := repo.lastScanQ
	if !q.From.Equal(time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local)) ||
		!q.To.Equal(time.Date(2026, 12, 12, 0, 0, 0, 0, time.Local)) {
		t.Fatalf("窗口 = [%v, %v)，want 昨日闭合窗口", q.From, q.To)
	}
}

// TestMergeShadowOnceWritesOneRow 有数据时写一行，且 verdict / payload 成对。
func TestMergeShadowOnceWritesOneRow(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	repo := &fakeAIEvalRepo{
		model: mergeTestModel(now),
		rows: []MergeRow{
			mergeRow(1, 7, "server_unreachable", "核心交换机失联", "P1", mergeBase),
			mergeRow(2, 7, "server_unreachable", "核心交换机失联", "P1", mergeBase.Add(time.Second)),
		},
	}
	svc := New(Options{AIEval: repo})
	w, err := svc.MergeShadowOnce(context.Background(), now)
	if err != nil {
		t.Fatalf("MergeShadowOnce: %v", err)
	}
	if w.Written != 1 || len(repo.inserted) != 1 {
		t.Fatalf("written = %d，inserted = %d，want 1/1", w.Written, len(repo.inserted))
	}
	row := repo.inserted[0]
	if row.SubjectType != mechops.AnomalySubjectMergeDay {
		t.Fatalf("subject_type = %q，want merge_day（**只写两个 *_day**，绝不写 eval）", row.SubjectType)
	}
	if row.SubjectID != mechops.SubjectIDOfDay(time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local)) {
		t.Fatalf("subject_id = %d，want 昨日 00:00 的 unix 秒", row.SubjectID)
	}
	// (2-1)*1000/2 = 500 → pass（刚好达标）
	if row.Score == nil || *row.Score != 500 {
		t.Fatalf("score = %v，want 500", row.Score)
	}
	if row.Verdict != mechops.VerdictPass {
		t.Fatalf("verdict = (%s, %s)，want pass", row.Verdict, row.VerdictReason)
	}
	if row.PayloadJSON == "" || !strings.Contains(row.PayloadJSON, `"counts"`) {
		t.Fatalf("payload 不含 counts：%q", row.PayloadJSON)
	}
}

// TestMergeShadowOnceSkipsDisabledModel 运维关掉模型 → 不写、不报错、不写 0 行。
func TestMergeShadowOnceSkipsDisabledModel(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	m := mergeTestModel(now)
	m.Enabled = false
	repo := &fakeAIEvalRepo{model: m, rows: []MergeRow{
		mergeRow(1, 7, "server_unreachable", "核心交换机失联", "P1", mergeBase),
	}}
	svc := New(Options{AIEval: repo})
	w, err := svc.MergeShadowOnce(context.Background(), now)
	if err != nil {
		t.Fatalf("MergeShadowOnce: %v", err)
	}
	if w.Written != 0 || w.Skipped != "model_disabled" {
		t.Fatalf("disabled 模型 = (%d, %q)，want (0, model_disabled)", w.Written, w.Skipped)
	}
	if repo.scanCalls != 0 {
		t.Fatalf("disabled 模型还去扫了 %d 次库", repo.scanCalls)
	}
}

// TestAIEvalLoopsReturnNotWired 端口未装配 → not-wired（**不空转**）。
func TestAIEvalLoopsReturnNotWired(t *testing.T) {
	svc := New(Options{})
	if err := svc.RunMergeShadowLoop(context.Background()); err == nil {
		t.Fatal("RunMergeShadowLoop 在端口未装配时返回 nil（会空转）")
	}
	if err := svc.RunRootCauseQualityLoop(context.Background()); err == nil {
		t.Fatal("RunRootCauseQualityLoop 在端口未装配时返回 nil（会空转）")
	}
	if _, err := svc.MergeShadowReport(context.Background(), Scope{IsSuperuser: true}, MergeShadowQuery{}); err == nil {
		t.Fatal("端口未装配时 MergeShadowReport 返回 nil（空报表长得像「一切安静」）")
	}
	if _, err := svc.DiagnosisRootCauseQuality(context.Background(), Scope{IsSuperuser: true}, RootCauseQualityQuery{}); err == nil {
		t.Fatal("端口未装配时 DiagnosisRootCauseQuality 返回 nil")
	}
}

// TestRootCauseQualityOnEmptyTable 空库：top5 = unverified / no_golden_set。
func TestRootCauseQualityOnEmptyTable(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	repo := &fakeAIEvalRepo{model: qualityTestModel(now), evalCases: 0}
	svc := New(Options{AIEval: repo})
	view, err := svc.DiagnosisRootCauseQuality(context.Background(), Scope{IsSuperuser: true},
		RootCauseQualityQuery{From: now.Add(-24 * time.Hour), To: now})
	if err != nil {
		t.Fatalf("DiagnosisRootCauseQuality: %v", err)
	}
	if view.Top5.Verdict != mechops.VerdictUnverified ||
		view.Top5.VerdictReason != mechops.VerdictReasonNoGoldenSet {
		t.Fatalf("top5 = (%s, %s)，want (unverified, no_golden_set)",
			view.Top5.Verdict, view.Top5.VerdictReason)
	}
	if view.Top5.HitRateBP != nil {
		t.Fatalf("没有金标集却给出了 hit_rate_bp = %d", *view.Top5.HitRateBP)
	}
	if view.GoldenSet.Cases != 0 || view.GoldenSet.Present {
		t.Fatalf("golden_set = %+v，want 0 / false", view.GoldenSet)
	}
	if view.GoldenSet.MinCases != mechops.DefaultQualityMinGoldenCases {
		t.Fatalf("min_cases = %d，want %d", view.GoldenSet.MinCases, mechops.DefaultQualityMinGoldenCases)
	}
	// 7 值直方图**全出现**（含计数 0 的行）。
	if len(view.ByRetrievalMode) != len(AllRetrievalModes()) {
		t.Fatalf("retrieval_mode 直方图 %d 行，want %d", len(view.ByRetrievalMode), len(AllRetrievalModes()))
	}
	// 没有样本 → 复算与证据两段都是 unverified / no_samples（0 项通过不算 ok）。
	if view.Recompute.Verdict != mechops.VerdictUnverified ||
		view.Recompute.VerdictReason != mechops.VerdictReasonNoSamples {
		t.Fatalf("recompute = (%s, %s)", view.Recompute.Verdict, view.Recompute.VerdictReason)
	}
	if view.Evidence.Verdict != mechops.VerdictUnverified {
		t.Fatalf("evidence verdict = %s，want unverified", view.Evidence.Verdict)
	}
	// 样本上限来自 params（不是查询参数）。
	if view.Samples.Requested != mechops.DefaultQualitySamplesPerRun {
		t.Fatalf("requested = %d，want %d", view.Samples.Requested, mechops.DefaultQualitySamplesPerRun)
	}
	if !repo.lastScanQ.NewestFirst {
		t.Fatal("samples 取数必须是 first_fired_at DESC（最近 N 条）")
	}
}

// TestRootCauseQualityClampsSamples 查询参数不能把成本放大（上界是 params）。
func TestRootCauseQualityClampsSamples(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
	repo := &fakeAIEvalRepo{model: qualityTestModel(now)}
	svc := New(Options{AIEval: repo})
	view, err := svc.DiagnosisRootCauseQuality(context.Background(), Scope{IsSuperuser: true},
		RootCauseQualityQuery{From: now.Add(-24 * time.Hour), To: now, Samples: 100000})
	if err != nil {
		t.Fatalf("DiagnosisRootCauseQuality: %v", err)
	}
	if view.Samples.Requested != mechops.DefaultQualitySamplesPerRun {
		t.Fatalf("requested = %d，want 夹到 %d", view.Samples.Requested, mechops.DefaultQualitySamplesPerRun)
	}
}

// TestGoldenBlockedReason 三态：0 / <200 / ok。
func TestGoldenBlockedReason(t *testing.T) {
	if got := goldenBlockedReason(GoldenSet{Cases: 0, MinCases: 200}); got != mechops.VerdictReasonNoGoldenSet {
		t.Fatalf("0 条 → %q", got)
	}
	if got := goldenBlockedReason(GoldenSet{Cases: 199, MinCases: 200}); got != mechops.VerdictReasonGoldenSetTooSmall {
		t.Fatalf("199 条 → %q", got)
	}
	if got := goldenBlockedReason(GoldenSet{Cases: 200, MinCases: 200}); got != "" {
		t.Fatalf("200 条 → %q，want 空（可以算）", got)
	}
}

// TestCountAssertionVerdict 计数断言的三态。
func TestCountAssertionVerdict(t *testing.T) {
	if v, r := countAssertionVerdict(0, 0, false); v != mechops.VerdictUnverified || r != mechops.VerdictReasonNoSamples {
		t.Fatalf("没有样本 → (%s, %s)", v, r)
	}
	if v, r := countAssertionVerdict(10, 0, true); v != mechops.VerdictPass || r != mechops.VerdictReasonOK {
		t.Fatalf("0 违反 → (%s, %s)", v, r)
	}
	if v, r := countAssertionVerdict(10, 2, true); v != mechops.VerdictFail || r != mechops.VerdictReasonMetricBelowTarget {
		t.Fatalf("有违反 → (%s, %s)", v, r)
	}
	// checked==0 时即便 hasViews=true 也必须是 unverified（"零项通过"不算 ok）。
	if v, _ := countAssertionVerdict(0, 0, true); v != mechops.VerdictUnverified {
		t.Fatalf("零项通过 → %s，want unverified", v)
	}
}

// TestVerdictAtLeastAtMostUnit 两个判定器的边界（整数除法，零 float）。
func TestVerdictAtLeastAtMostUnit(t *testing.T) {
	// 恰好 500 且 target 500 → pass（"49.999% 落哪一边"不能是浮点问题）
	if s, v, _ := verdictAtLeast(500, 1000, 500, "", false); v != mechops.VerdictPass || *s != 500 {
		t.Fatalf("恰好达标 → (%v, %s)", s, v)
	}
	// 499/1000 = 499 → fail
	if s, v, _ := verdictAtLeast(499, 1000, 500, "", false); v != mechops.VerdictFail || *s != 499 {
		t.Fatalf("差 1‰ → (%v, %s)", s, v)
	}
	// 1/3 = 333（整数除法，不四舍五入）
	if s, _, _ := verdictAtLeast(1, 3, 500, "", false); *s != 333 {
		t.Fatalf("1/3 = %d，want 333", *s)
	}
	// 越小越好：50/1000=50 ≤ 50 → pass；51 → fail
	if _, v, _ := verdictAtMost(50, 1000, 50, "", false); v != mechops.VerdictPass {
		t.Fatalf("恰好达标（≤）→ %s", v)
	}
	if _, v, _ := verdictAtMost(51, 1000, 50, "", false); v != mechops.VerdictFail {
		t.Fatalf("超 1‰ → %s", v)
	}
	// blocked 优先于"分母为 0"（报更具体的那一个）
	if s, _, r := verdictAtLeast(0, 0, 500, mechops.VerdictReasonInsufficientLabels, false); s != nil ||
		r != mechops.VerdictReasonInsufficientLabels {
		t.Fatalf("blocked 优先于 no_samples：%v / %s", s, r)
	}
}
