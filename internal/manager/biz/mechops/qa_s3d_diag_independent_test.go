package mechops

// ---------------------------------------------------------------------------
// QA 独立验证：S3 诊断线（T-46 归并影子 / T-47 根因质量与复算）
//
// 本文件与 ai_eval_uc_test.go / root_cause_recompute_test.go **不共享替身**：
// 那两个文件是工程师自证的，这里的替身与断言是 QA 按验收原文重建的一份。
// 判别式必须由独立观察者重新构建一次 —— 「工程师报 IS_PASS: YES」不是证据。
//
// 只复用**本期之前就有**的夹具（newRootCauseFixture / newService），因为它们是
// 本仓 T-31 就已经存在的共享基础设施，不是本次交付物的自证。
//
// 覆盖（对应派工单的六个验证重点）：
//
//	① 归并算法：代表法（不是单链接）/ 时间硬闸 / 分区不漏行 / P1 不漏报
//	② 压缩比两个口径（fa_scoped 验收 + overall 诚实披露）
//	③ 误合并判据 = 同簇 is_true 冲突率，双向（≥200 判得出来 / <200 未验证）
//	④ verdict 三态硬断言（score==nil ⟺ unverified，四条 panic 路）
//	⑤ 无金标集时**只能** unverified（任何路径都出不了 pass）
//	⑥ 复算器：真实响应 ok / 改一个数不 ok 且指得出哪条 / 未知版本不 ok
//	⑦ 无证据候选 panic / 三条兜底仍在且都带出处
//	⑧ 知识命中截断后重算的两个方向
//	⑨ 产品路径写不出 subject_type='eval' 的行（源码级 + 行为级）
//	⑩ 报表没有任何"环境/测试"开关（结构层：Query 字段 + 源码零 os.Getenv）
//	⑪ 质量报表在无金标集产品数据上的三态（用例级，不只纯函数）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// QA 自己的替身
// ---------------------------------------------------------------------------

// qaS3DEvalRepo 是 AIEvalRepo 的内存替身。
//
// 嵌入接口 + 只实现用得到的方法：新增端口方法会在**被调到时** panic，而不是
// 默默返回零值（与 qa_t44_t45_independent_test.go 同一手法）。
//
// 它还故意把每次写入的 subject_type 记下来 —— ⑨「不许往 eval 写行」要靠它。
type qaS3DEvalRepo struct {
	AIEvalRepo
	models     []mechops.AnomalyModel
	rows       []MergeRow
	total      int64
	span       AnomalyDaySpan
	evalCases  int
	lists      []mechops.AnomalyResult
	inserted   []mechops.AnomalyResult
	lastScanQ  MergeScanQuery
	scanCalls  int
	lastListQ  AnomalyResultQuery
	insertCall int
}

func (f *qaS3DEvalRepo) GetAnomalyModel(_ context.Context, code string) (*mechops.AnomalyModel, error) {
	for i := range f.models {
		if f.models[i].ModelCode == code {
			return &f.models[i], nil
		}
	}
	return nil, nil
}

func (f *qaS3DEvalRepo) ListAnomalyModels(_ context.Context, _ string) ([]mechops.AnomalyModel, error) {
	return f.models, nil
}

func (f *qaS3DEvalRepo) InsertAnomalyResults(_ context.Context, rows []mechops.AnomalyResult) (int, error) {
	f.insertCall++
	f.inserted = append(f.inserted, rows...)
	return len(rows), nil
}

func (f *qaS3DEvalRepo) GetAnomalyResult(_ context.Context, _ uint64, _ string, _ uint64) (*mechops.AnomalyResult, error) {
	return nil, nil
}

func (f *qaS3DEvalRepo) ListAnomalyResults(_ context.Context, q AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
	f.lastListQ = q
	return f.lists, int64(len(f.lists)), nil
}

func (f *qaS3DEvalRepo) ScanMergeInput(_ context.Context, q MergeScanQuery) ([]MergeRow, int64, error) {
	f.scanCalls++
	f.lastScanQ = q
	total := f.total
	if total == 0 {
		total = int64(len(f.rows))
	}
	return f.rows, total, nil
}

func (f *qaS3DEvalRepo) CountAnomalyResultDays(_ context.Context, _ uint64, _ string, _, _ time.Time) (AnomalyDaySpan, error) {
	return f.span, nil
}

func (f *qaS3DEvalRepo) CountEvalCases(_ context.Context, _ string) (int, error) {
	return f.evalCases, nil
}

// qaS3DLabelsRepo 只实现 ListLabelsForExport 的标注替身。
type qaS3DLabelsRepo struct {
	LabelRepo
	rows  []LabelExportRow
	total int64
}

func (f *qaS3DLabelsRepo) ListLabelsForExport(_ context.Context, _ LabelExportQuery) ([]LabelExportRow, int64, error) {
	total := f.total
	if total == 0 {
		total = int64(len(f.rows))
	}
	return f.rows, total, nil
}

// qaS3DMergeModel / qaS3DQualityModel 造两条影子期的模型行。
func qaS3DMergeModel(now time.Time) mechops.AnomalyModel {
	p := mechops.MergeParams{}
	return mechops.AnomalyModel{
		ID: 1, ModelCode: mechops.AnomalyModelCodeMerge, Kind: mechops.AnomalyKindMerge,
		Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
		ParamsJSON: p.JSON(), ParamsHash: p.Hash(), Enabled: true,
	}
}

func qaS3DQualityModel(now time.Time) mechops.AnomalyModel {
	p := mechops.QualityParams{}
	return mechops.AnomalyModel{
		ID: 2, ModelCode: mechops.AnomalyModelCodeRootCauseQuality, Kind: mechops.AnomalyKindRootCause,
		Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
		ParamsJSON: p.JSON(), ParamsHash: p.Hash(), Enabled: true,
	}
}

// qaS3DRow 造一条归并输入行（同 FA、指定标题与时刻）。
func qaS3DRow(id, faID uint64, title, level string, at time.Time) MergeRow {
	return MergeRow{
		IncidentID: id, FaID: faID, FaCode: fmt.Sprintf("FA-%d", faID),
		RuleKey: "mechops_server_unreachable", FaultFamily: FaultFamilyUnreachable,
		Title: title, LevelCode: level, FirstFiredAt: at,
	}
}

// qaS3DBucket 造一个落在 10 分钟桶**起点**的本地时刻。
func qaS3DBucket(sec int64) time.Time {
	return SymptomBucket(time.Unix(sec, 0), time.Local)
}

// qaS3DExpectPanic 断言 fn 会 panic（且把 panic 值交回给断言用）。
func qaS3DExpectPanic(t *testing.T, name string, fn func()) (val string) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("%s 没有 panic —— 这条断言是程序不变式，静默放过等于不设防", name)
		}
		val = trimQA(r)
	}()
	fn()
	return ""
}

func trimQA(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// ① 归并算法：代表法（不是单链接）
// ---------------------------------------------------------------------------

// TestQAS3DChainIsNotSingleLinked 是本文件最重要的一条反作弊用例。
//
// 三标题按 rune 2-gram 手工算好：
//
//	A="Xab"   grams = {(X,a),(a,b)}                   |A|=2
//	B="Xabc"  grams = {(X,a),(a,b),(b,c)}             |B|=3
//	C="Xabcd" grams = {(X,a),(a,b),(b,c),(c,d)}       |C|=4
//
//	sim(A,B) = 2/3 = 666‰  ≥ 600  → 合
//	sim(B,C) = 3/4 = 750‰  ≥ 600  → 合（单链接会因此把 C 也吞进 A 的簇）
//	sim(A,C) = 2/4 = 500‰  < 600  → **不合**（代表法的结构后果）
//
// 单链接（union-find）会把 A、B、C 并成 1 簇（压缩比 667‰）；代表法必须给出
// 2 簇（压缩比 333‰）。**这条断言就是「不许用误合并换压缩比」的守卫。**
func TestQAS3DChainIsNotSingleLinked(t *testing.T) {
	base := qaS3DBucket(1765500000)
	rows := []MergeRow{
		qaS3DRow(1, 7, "Xab", mechops.LevelP3, base),
		qaS3DRow(2, 7, "Xabc", mechops.LevelP3, base.Add(1*time.Second)),
		qaS3DRow(3, 7, "Xabcd", mechops.LevelP3, base.Add(2*time.Second)),
	}
	// 先把三个相似度自己算一遍（如果实现改了相似度定义，这条会先红）。
	if got := mergeSimilarityBP("Xab", "Xabc"); got != 666 {
		t.Fatalf("sim(A,B) = %d，want 666", got)
	}
	if got := mergeSimilarityBP("Xabc", "Xabcd"); got != 750 {
		t.Fatalf("sim(B,C) = %d，want 750", got)
	}
	if got := mergeSimilarityBP("Xab", "Xabcd"); got != 500 {
		t.Fatalf("sim(A,C) = %d，want 500（必须 < 600，否则这条用例失去判别力）", got)
	}

	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 2 {
		t.Fatalf("簇数 = %d，want 2（代表法：A≈B、B≈C 但 A≉C 不能并成一簇）", len(out.Clusters))
	}
	// 成员集合必须是 {1,2} 与 {3}。
	got := map[uint64]uint64{}
	for _, c := range out.Clusters {
		for _, id := range c.MemberIDs {
			got[id] = c.RepresentativeID
		}
	}
	if len(got) != 3 {
		t.Fatalf("成员覆盖 = %d 条，want 3（分区不能丢行）", len(got))
	}
	if got[1] != 1 || got[2] != 1 {
		t.Fatalf("1/2 应在同一簇且代表为 1，实际代表 = %d/%d", got[1], got[2])
	}
	if got[3] != 3 {
		t.Fatalf("3 必须自成簇（代表 3），实际代表 = %d", got[3])
	}
	// 这条用例的"压缩比上界"含义：3 条只能压成 2 条 = 333‰ < 500‰。
	if bp := (3 - len(out.Clusters)) * 1000 / 3; bp >= aiEvalCompressionTargetBP {
		t.Fatalf("链式样本的压缩比 = %d‰，不该达到达标线（说明并得比代表法更狠）", bp)
	}
}

// TestQAS3DPartitionKeepsEveryRow 守「合并不产生无声删除」+ 未归属行的口径。
func TestQAS3DPartitionKeepsEveryRow(t *testing.T) {
	base := qaS3DBucket(1765500600)
	rows := []MergeRow{
		qaS3DRow(1, 7, "核心交换机失联", mechops.LevelP2, base),
		qaS3DRow(2, 7, "核心交换机失联", mechops.LevelP2, base.Add(time.Second)),
		qaS3DRow(3, 8, "核心交换机失联", mechops.LevelP2, base),
		// 未归属功能体（fa_id == 0）→ 不成簇、不进 fa_scoped 分母。
		{IncidentID: 4, FaID: 0, RuleKey: "mechops_server_unreachable", Title: "核心交换机失联",
			LevelCode: mechops.LevelP2, FirstFiredAt: base},
		{IncidentID: 5, FaID: 0, RuleKey: "mechops_server_unreachable", Title: "核心交换机失联",
			LevelCode: mechops.LevelP2, FirstFiredAt: base.Add(time.Second)},
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if out.Incidents != 5 {
		t.Fatalf("incidents = %d，want 5", out.Incidents)
	}
	if out.FaUnassigned != 2 || out.FaAttributed != 3 {
		t.Fatalf("attributed/unassigned = %d/%d，want 3/2", out.FaAttributed, out.FaUnassigned)
	}
	members := 0
	for _, c := range out.Clusters {
		if c.FaID == 0 {
			t.Fatalf("出现了 fa_id=0 的簇（未归属行不得成簇）")
		}
		members += len(c.MemberIDs)
	}
	if members != out.FaAttributed {
		t.Fatalf("Σ簇大小 = %d != fa_attributed = %d（丢行了）", members, out.FaAttributed)
	}
	if out.Clusters[0].FaID != 7 || out.Clusters[1].FaID != 8 {
		t.Fatalf("簇应按 fa_id 升序：%d, %d", out.Clusters[0].FaID, out.Clusters[1].FaID)
	}
}

// TestQAS3DCrossWindowNeverMerged 守时间硬闸（压缩比作弊的第一号入口）。
//
// 同 FA、同标题、同级别，只有时刻落在相邻两个 10 分钟桶里：必须 2 簇。
func TestQAS3DCrossWindowNeverMerged(t *testing.T) {
	b1 := qaS3DBucket(1765500000)
	b2 := b1.Add(SymptomWindowSeconds * time.Second)
	rows := []MergeRow{
		qaS3DRow(1, 7, "核心交换机失联", mechops.LevelP1, b1),
		qaS3DRow(2, 7, "核心交换机失联", mechops.LevelP1, b1.Add(9*time.Minute)),
		qaS3DRow(3, 7, "核心交换机失联", mechops.LevelP1, b2),
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 2 {
		t.Fatalf("簇数 = %d，want 2（跨 10 分钟桶绝不合并）", len(out.Clusters))
	}
	// 反过来：同一桶内的相同标题必须合（否则"不合并"可能只是因为恒不合）。
	same := clusterMerges(rows[:2], mechops.MergeParams{}, nil)
	if len(same.Clusters) != 1 || len(same.Clusters[0].MemberIDs) != 2 {
		t.Fatalf("同桶同标题 2 条应合为 1 簇，实际 %d 簇", len(same.Clusters))
	}
}

// TestQAS3DP1IsNeverHiddenAndIsRepresentative 守「P1 漏报 = 0」。
//
// 构造：非 P1 的告警**先发生**（会被时间键排到前面），P1 的告警晚到。
// 排序键是 P1 优先 → first_fired_at → id，所以代表必须是 P1；p1_hidden 必须是 0。
func TestQAS3DP1IsNeverHiddenAndIsRepresentative(t *testing.T) {
	base := qaS3DBucket(1765501200)
	rows := []MergeRow{
		qaS3DRow(10, 7, "核心交换机失联", mechops.LevelP3, base),
		qaS3DRow(11, 7, "核心交换机失联", mechops.LevelP2, base.Add(time.Second)),
		qaS3DRow(12, 7, "核心交换机失联", mechops.LevelP1, base.Add(2*time.Second)),
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 1 {
		t.Fatalf("簇数 = %d，want 1", len(out.Clusters))
	}
	c := out.Clusters[0]
	if c.RepresentativeID != 12 {
		t.Fatalf("代表 = %d，want 12（P1 必须是代表）", c.RepresentativeID)
	}
	if !c.HasP1 || c.RepLevel != mechops.LevelP1 {
		t.Fatalf("has_p1=%v rep_level=%q，want true/P1", c.HasP1, c.RepLevel)
	}
	if out.P1Hidden != 0 || out.IncidentsP1 != 1 || out.ClustersP1 != 1 {
		t.Fatalf("p1_hidden=%d incidents_with_p1=%d clusters_with_p1=%d，want 0/1/1",
			out.P1Hidden, out.IncidentsP1, out.ClustersP1)
	}
	if c.LevelMax != mechops.LevelP1 {
		t.Fatalf("level_max = %q，want P1（级别只升不降）", c.LevelMax)
	}
	// P1 必须在某个簇里（不漏 → 不是"被丢掉"而是"被代表"）。
	if !clusterContains(out.Clusters, 12) {
		t.Fatal("P1 告警 12 不在任何簇里 —— 这就是漏报")
	}
}

// TestQAS3DP1WithDifferentTitleStillClusteredOrStandalone —— 相似度不过时不并簇，
// 但 P1 仍然自成簇且不被隐藏（反向确认"漏报"不是靠"总要能并"成立）。
func TestQAS3DP1WithDifferentTitleStillClusteredOrStandalone(t *testing.T) {
	base := qaS3DBucket(1765501800)
	rows := []MergeRow{
		qaS3DRow(20, 7, "核心交换机失联", mechops.LevelP3, base),
		qaS3DRow(21, 7, "ZZZZZZZZZZ", mechops.LevelP1, base.Add(time.Second)),
	}
	out := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(out.Clusters) != 2 {
		t.Fatalf("簇数 = %d，want 2（相似度 0 不并簇）", len(out.Clusters))
	}
	if out.P1Hidden != 0 {
		t.Fatalf("p1_hidden = %d，want 0", out.P1Hidden)
	}
	if !clusterContains(out.Clusters, 21) {
		t.Fatal("P1 告警 21 不在任何簇里（漏报）")
	}
}

// ---------------------------------------------------------------------------
// ② 压缩比的两个口径
// ---------------------------------------------------------------------------

// TestQAS3DTwoCompressionDefinitions 守「两个口径都出，验收口径是 fa_scoped」。
//
// 6 条有归属（合成 1 簇）+ 4 条无归属：
//
//	fa_scoped = (6-1)*1000/6 = 833‰   ← 验收口径（分母只算有归属的）
//	overall   = (10-1)*1000/10 = 900‰ ← 诚实披露（4 条没归属的没被并）
//
// 两个数**不相等**正是这条用例的判别力：只报一个的实现只会有一个数字。
func TestQAS3DTwoCompressionDefinitions(t *testing.T) {
	base := qaS3DBucket(1765502400)
	rows := []MergeRow{}
	for i := 0; i < 6; i++ {
		rows = append(rows, qaS3DRow(uint64(100+i), 7, "核心交换机失联", mechops.LevelP2,
			base.Add(time.Duration(i)*time.Second)))
	}
	for i := 0; i < 4; i++ {
		rows = append(rows, MergeRow{
			IncidentID: uint64(200 + i), FaID: 0, RuleKey: "mechops_server_unreachable",
			Title: "核心交换机失联", LevelCode: mechops.LevelP2,
			FirstFiredAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	repo := &qaS3DEvalRepo{
		models: []mechops.AnomalyModel{qaS3DMergeModel(time.Now())},
		rows:   rows,
	}
	svc := newService(Options{AIEval: repo})
	report, err := svc.MergeShadowReport(context.Background(), Scope{IsSuperuser: true},
		MergeShadowQuery{From: base.Add(-time.Hour), To: base.Add(time.Hour)})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	if report.Counts.Incidents != 10 || report.Counts.FaAttributed != 6 ||
		report.Counts.FaUnassigned != 4 || report.Counts.Clusters != 1 {
		t.Fatalf("counts = %+v，want 10/6/4/1", report.Counts)
	}
	if report.Compression.FaScopedBP == nil || *report.Compression.FaScopedBP != 833 {
		t.Fatalf("fa_scoped_bp = %v，want 833", report.Compression.FaScopedBP)
	}
	if report.Compression.OverallBP == nil || *report.Compression.OverallBP != 900 {
		t.Fatalf("overall_bp = %v，want 900", report.Compression.OverallBP)
	}
	// verdict 必须由验收口径（fa_scoped）判：833 ≥ 500 → pass。
	if report.Compression.Verdict != mechops.VerdictPass || !report.Compression.MeetsTarget {
		t.Fatalf("compression verdict = (%s, %s) meets=%v，want pass",
			report.Compression.Verdict, report.Compression.VerdictReason, report.Compression.MeetsTarget)
	}
	if report.P1.Verdict != mechops.VerdictPass || report.P1.P1Hidden != 0 {
		t.Fatalf("p1 = %+v，want pass/hidden=0", report.P1)
	}
	// 「两个口径必须同现」—— compression 与 mis_merge 的结构性同现。
	assertQAS3DReportCarriesBoth(t)
}

// assertQAS3DReportCarriesBoth 用反射断言两个段在结构上同现（都不能 omitempty）。
func assertQAS3DReportCarriesBoth(t *testing.T) {
	t.Helper()
	rt := reflect.TypeOf(MergeShadowReport{})
	for _, want := range []string{"compression", "mis_merge"} {
		field, ok := rt.FieldByNameFunc(func(n string) bool {
			f, _ := rt.FieldByName(n)
			return strings.Split(f.Tag.Get("json"), ",")[0] == want
		})
		if !ok {
			t.Fatalf("MergeShadowReport 里没有 json=%q 的字段", want)
		}
		if strings.Contains(field.Tag.Get("json"), "omitempty") {
			t.Fatalf("%s 带 omitempty —— 那会让「只有一个数」的响应变成合法形状", want)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ 误合并：判据与证明门槛（双向）
// ---------------------------------------------------------------------------

// TestQAS3DMisMergeConflictRateEitherWay 是「误合并 ≤5%」的双向用例。
//
// 210 条同 FA 同窗同标题 → 1 个簇（210 个成员）。
//
//	① 210 条标注里 105 true / 105 false → 冲突簇 1/1 = 1000‰ > 50‰ → fail
//	② 190 条标注（< 200 门槛）→ **unverified / insufficient_labels**，ratio 为 null
//
// ② 是「不能伪造通过」的核心：门槛不足时绝不能给出 0%（"没发现问题"）。
func TestQAS3DMisMergeConflictRateEitherWay(t *testing.T) {
	base := qaS3DBucket(1765503000)
	const n = 210
	rows := make([]MergeRow, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, qaS3DRow(uint64(1000+i), 7, "核心交换机失联", mechops.LevelP2,
			base.Add(time.Duration(i)*time.Second)))
	}
	outcome := clusterMerges(rows, mechops.MergeParams{}, nil)
	if len(outcome.Clusters) != 1 || len(outcome.Clusters[0].MemberIDs) != n {
		t.Fatalf("夹具应合成 1 簇 %d 条，实际 %d 簇", n, len(outcome.Clusters))
	}

	// ---- ① 210 条标注，簇内 true/false 冲突 ----
	labels := make([]LabelExportRow, 0, n)
	for i := 0; i < n; i++ {
		isTrue := "true"
		if i%2 == 1 {
			isTrue = "false"
		}
		labels = append(labels, LabelExportRow{IncidentID: uint64(1000 + i), IsTrue: isTrue})
	}
	stat := evaluateMisMerge(outcome, labels, true)
	if stat.LabeledIncidents != n {
		t.Fatalf("labeled_incidents = %d，want %d", stat.LabeledIncidents, n)
	}
	if stat.LabeledClusters != 1 || stat.Conflicting != 1 {
		t.Fatalf("labeled_clusters=%d conflicting=%d，want 1/1", stat.LabeledClusters, stat.Conflicting)
	}
	if stat.RatioBP == nil || *stat.RatioBP != 1000 {
		t.Fatalf("ratio_bp = %v，want 1000", stat.RatioBP)
	}
	if stat.Verdict != mechops.VerdictFail || stat.VerdictReason != mechops.VerdictReasonMetricBelowTarget {
		t.Fatalf("verdict = (%s, %s)，want fail/metric_below_target",
			stat.Verdict, stat.VerdictReason)
	}

	// ---- ①' 全 true → 无冲突簇 → 0‰ → pass（反向：不能恒 fail）----
	clean := make([]LabelExportRow, 0, n)
	for i := 0; i < n; i++ {
		clean = append(clean, LabelExportRow{IncidentID: uint64(1000 + i), IsTrue: "true"})
	}
	cleanStat := evaluateMisMerge(outcome, clean, true)
	if cleanStat.Conflicting != 0 {
		t.Fatalf("全 true 时 conflicting = %d，want 0", cleanStat.Conflicting)
	}
	if cleanStat.RatioBP == nil || *cleanStat.RatioBP != 0 {
		t.Fatalf("ratio_bp = %v，want 0", cleanStat.RatioBP)
	}
	if cleanStat.Verdict != mechops.VerdictPass {
		t.Fatalf("全 true 的 verdict = %s，want pass（0‰ ≤ 50‰）", cleanStat.Verdict)
	}

	// ---- ①'' unknown 不进分子也不进分母 ----
	withUnknown := make([]LabelExportRow, 0, len(labels)+30)
	withUnknown = append(withUnknown, labels[:n-1]...)
	withUnknown = append(withUnknown, LabelExportRow{IncidentID: 1000 + n - 1, IsTrue: "true"})
	for i := 0; i < 30; i++ {
		withUnknown = append(withUnknown, LabelExportRow{IncidentID: uint64(9000 + i), IsTrue: "unknown"})
	}
	unk := evaluateMisMerge(outcome, withUnknown, true)
	if unk.LabeledIncidents != n {
		t.Fatalf("unknown 进了分母：labeled_incidents = %d，want %d", unk.LabeledIncidents, n)
	}

	// ---- ② 190 条标注（< 200 门槛）→ unverified，ratio 必须为 null ----
	short := labels[:190]
	shortStat := evaluateMisMerge(outcome, short, true)
	if shortStat.LabeledIncidents != 190 {
		t.Fatalf("labeled_incidents = %d，want 190", shortStat.LabeledIncidents)
	}
	if shortStat.Verdict != mechops.VerdictUnverified {
		t.Fatalf("190 条标注的 verdict = %s，want unverified（不许伪造通过）", shortStat.Verdict)
	}
	if shortStat.VerdictReason != mechops.VerdictReasonInsufficientLabels {
		t.Fatalf("verdict_reason = %s，want insufficient_labels", shortStat.VerdictReason)
	}
	if shortStat.RatioBP != nil {
		t.Fatalf("门槛不足时 ratio_bp = %d，want null（0 会被读成「没有误合并」）", *shortStat.RatioBP)
	}

	// ---- ③ 端口未装配 ≠ 0 条标注 ----
	if s := evaluateMisMerge(outcome, nil, false); s.Verdict != mechops.VerdictUnverified ||
		s.VerdictReason != mechops.VerdictReasonInsufficientLabels || s.RatioBP != nil {
		t.Fatalf("标注端口未装配：(%s, %s, %v)，want unverified/insufficient_labels/nil",
			s.Verdict, s.VerdictReason, s.RatioBP)
	}

	// ---- ④ 截断时同样 unverified（下界不能判达标）----
	trunc := outcome
	trunc.Truncated = true
	if s := evaluateMisMerge(trunc, labels, true); s.Verdict != mechops.VerdictUnverified ||
		s.VerdictReason != mechops.VerdictReasonTruncatedWindow || s.RatioBP != nil {
		t.Fatalf("截断时：(%s, %s, %v)，want unverified/truncated_window/nil",
			s.Verdict, s.VerdictReason, s.RatioBP)
	}
}

// ---------------------------------------------------------------------------
// ④ verdict 三态的四条 panic 路
// ---------------------------------------------------------------------------

// TestQAS3DVerdictTriStateIsPanic 把「score==nil ⟺ unverified」变成四条 panic 路。
//
//	pass + score=nil            → panic
//	fail + score=nil            → panic
//	unverified + score!=nil     → panic
//	pass + score < target       → panic（"不能说达标"的机读化）
//	fail + score >= target      → panic（防"把不达标写成达标"）
//	闭集外的 verdict            → panic
func TestQAS3DVerdictTriStateIsPanic(t *testing.T) {
	bp := func(v int) *int { return &v }

	cases := []struct {
		name   string
		res    mechops.AnomalyResult
		target int
	}{
		{"pass/score=nil", mechops.AnomalyResult{
			Verdict: mechops.VerdictPass, VerdictReason: mechops.VerdictReasonOK, Score: nil}, 500},
		{"fail/score=nil", mechops.AnomalyResult{
			Verdict: mechops.VerdictFail, VerdictReason: mechops.VerdictReasonMetricBelowTarget, Score: nil}, 500},
		{"unverified/score=42", mechops.AnomalyResult{
			Verdict: mechops.VerdictUnverified, VerdictReason: mechops.VerdictReasonNoSamples, Score: bp(42)}, 500},
		{"pass/score<target", mechops.AnomalyResult{
			Verdict: mechops.VerdictPass, VerdictReason: mechops.VerdictReasonOK, Score: bp(499)}, 500},
		{"fail/score>=target", mechops.AnomalyResult{
			Verdict: mechops.VerdictFail, VerdictReason: mechops.VerdictReasonMetricBelowTarget, Score: bp(500)}, 500},
		{"verdict 不在闭集", mechops.AnomalyResult{
			Verdict: "mostly_pass", VerdictReason: mechops.VerdictReasonOK, Score: bp(900)}, 500},
		{"verdict_reason 不在闭集", mechops.AnomalyResult{
			Verdict: mechops.VerdictUnverified, VerdictReason: "waiting for data", Score: nil}, 500},
	}
	for _, c := range cases {
		got := qaS3DExpectPanic(t, c.name, func() {
			assertResultVerdict(c.res, c.target)
		})
		if got == "" {
			t.Errorf("%s：panic 消息为空（断言必须说得出违反了哪条）", c.name)
		}
		// **必须是那句显式断言**（"mechops: anomaly verdict..."），不是顺手
		// 撞上的 nil 解引用：把 panic 删掉之后 `*res.Score` 会自己崩，那是一次
		// 运行期崩溃而不是不变式断言 —— 只判"有没有 panic"会把那种崩当成绿。
		if !strings.HasPrefix(got, "mechops:") {
			t.Errorf("%s：panic 值不是那条显式断言（got=%q）—— 可能是 nil 解引用"+
				"而不是断言触发，说明不变式检查已经不在了", c.name, got)
		}
	}

	// 三条合法形状**不许** panic（反向确认上面不是"一律 panic"）。
	okCases := []mechops.AnomalyResult{
		{Verdict: mechops.VerdictPass, VerdictReason: mechops.VerdictReasonOK, Score: bp(500)},
		{Verdict: mechops.VerdictFail, VerdictReason: mechops.VerdictReasonMetricBelowTarget, Score: bp(499)},
		{Verdict: mechops.VerdictUnverified, VerdictReason: mechops.VerdictReasonNoSamples, Score: nil},
	}
	for i, res := range okCases {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("合法形状 #%d 被 panic 了：%v", i, r)
				}
			}()
			assertResultVerdict(res, 500)
		}()
	}
}

// TestQAS3DBuildResultNeverPanicsOnDegradedInputs 是 buildResult 那一侧的等价物：
// 算不出的四种原因都必须是 unverified + score nil（不是 0）。
func TestQAS3DBuildResultNeverPanicsOnDegradedInputs(t *testing.T) {
	base := anomalyResultInput{
		ModelID: 1, ModelVersion: 1,
		Kind: mechops.AnomalyKindMerge, SubjectType: mechops.AnomalySubjectMergeDay,
		SubjectID: 1765500000, Num: 9, Den: 10,
		RanAt: time.Now(),
	}
	cases := []struct {
		name    string
		mutate  func(*anomalyResultInput)
		reason  string
		verdict string
	}{
		{"blocked（标注不足）", func(in *anomalyResultInput) {
			in.Kind, in.SubjectType = mechops.AnomalyKindRootCause, mechops.AnomalySubjectRootCauseQualityDay
			in.Blocked = mechops.VerdictReasonNoGoldenSet
		}, mechops.VerdictReasonNoGoldenSet, mechops.VerdictUnverified},
		{"truncated", func(in *anomalyResultInput) { in.Truncated = true },
			mechops.VerdictReasonTruncatedWindow, mechops.VerdictUnverified},
		{"无样本（den=0）", func(in *anomalyResultInput) { in.Den = 0 },
			mechops.VerdictReasonNoSamples, mechops.VerdictUnverified},
		{"口径未知（kind/subject 串线）", func(in *anomalyResultInput) {
			in.Kind, in.SubjectType = mechops.AnomalyKindMerge, mechops.AnomalySubjectRootCauseQualityDay
		}, mechops.VerdictReasonUnknownMetric, mechops.VerdictUnverified},
	}
	for _, c := range cases {
		in := base
		c.mutate(&in)
		res := buildResult(in)
		if res.Verdict != c.verdict || res.VerdictReason != c.reason {
			t.Errorf("%s：(%s, %s)，want (%s, %s)", c.name, res.Verdict, res.VerdictReason, c.verdict, c.reason)
		}
		if res.Score != nil {
			t.Errorf("%s：score = %d，want null", c.name, *res.Score)
		}
		// score 为 nil 在 JSON 里必须是字面 null（不是 0、不是省略）。
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("%s: marshal: %v", c.name, err)
		}
		if !strings.Contains(string(b), `"score":null`) {
			t.Errorf("%s：JSON 里 score 不是 null：%s", c.name, string(b))
		}
	}
}

// ---------------------------------------------------------------------------
// ⑤ 无金标集 → 只能 unverified（产品路径上出不了 pass）
// ---------------------------------------------------------------------------

// TestQAS3DNoGoldenSetCanNeverPass 把「Top-5 ≥80%（金标集，否则记未验证）」钉死。
func TestQAS3DNoGoldenSetCanNeverPass(t *testing.T) {
	// ① 挡住原因的三态。
	if got := goldenBlockedReason(GoldenSet{Cases: 0, MinCases: 200}); got != mechops.VerdictReasonNoGoldenSet {
		t.Fatalf("0 条金标 → %q，want no_golden_set", got)
	}
	if got := goldenBlockedReason(GoldenSet{Cases: 199, MinCases: 200}); got != mechops.VerdictReasonGoldenSetTooSmall {
		t.Fatalf("199 条金标 → %q，want golden_set_too_small", got)
	}
	if got := goldenBlockedReason(GoldenSet{Cases: 200, MinCases: 200}); got != "" {
		t.Fatalf("200 条金标 → %q，want 可算（空串）", got)
	}

	// ② 即便样本全是命中（1000‰），只要没有金标集，verdict 必须是 unverified。
	views := []*RootCauseView{
		{IncidentID: 1, Candidates: []RootCauseCandidate{{ResourceID: 55}}},
	}
	cases := []evalCase{{CaseID: 1, IncidentID: 1, ResourceID: 55, ScoringVersion: RootCauseScoringVersion}}
	for _, blocked := range []string{
		mechops.VerdictReasonNoGoldenSet, mechops.VerdictReasonGoldenSetTooSmall,
	} {
		stat := evaluateTop5(cases, views, RootCauseScoringVersion, 800, blocked)
		if stat.Verdict != mechops.VerdictUnverified {
			t.Fatalf("blocked=%s：verdict = %s，want unverified", blocked, stat.Verdict)
		}
		if stat.HitRateBP != nil {
			t.Fatalf("blocked=%s：hit_rate_bp = %d，want null", blocked, *stat.HitRateBP)
		}
		if stat.VerdictReason != blocked {
			t.Fatalf("blocked=%s：verdict_reason = %s，want %s", blocked, stat.VerdictReason, blocked)
		}
	}
	// ②' 空版本号（不知道按哪批算）→ 同样 unverified。
	plain := evaluateTop5(cases, views, "", 800, "")
	if plain.Verdict != mechops.VerdictUnverified || plain.HitRateBP != nil {
		t.Fatalf("空 scoring_version：(%s, %v)，want unverified/null", plain.Verdict, plain.HitRateBP)
	}
	// ③ 落库侧：同样的 blocked 走 buildResult → unverified + score null。
	row := buildResult(anomalyResultInput{
		ModelID: 2, ModelVersion: 1,
		Kind: mechops.AnomalyKindRootCause, SubjectType: mechops.AnomalySubjectRootCauseQualityDay,
		SubjectID: 1765500000,
		Num:       1, Den: 1,
		Blocked: goldenBlockedReason(GoldenSet{Cases: 0, MinCases: 200}),
		RanAt:   time.Now(),
	})
	if row.Verdict != mechops.VerdictUnverified || row.VerdictReason != mechops.VerdictReasonNoGoldenSet {
		t.Fatalf("落库行 = (%s, %s)，want unverified/no_golden_set", row.Verdict, row.VerdictReason)
	}
	if row.Score != nil {
		t.Fatalf("落库行 score = %d，want null", *row.Score)
	}
	// ④ 7 个档位的 (kind, subject) 组合全扫一遍：没有金标集能算出 pass。
	for _, kind := range mechops.AllAnomalyKinds() {
		for _, st := range mechops.AllAnomalySubjectTypes() {
			metric, _ := AnomalyScoreOf(kind, st)
			if metric == "" {
				continue
			}
			res := buildResult(anomalyResultInput{
				Kind: kind, SubjectType: st, SubjectID: 1,
				Num: 1000, Den: 1000, Blocked: mechops.VerdictReasonNoGoldenSet,
				RanAt: time.Now(),
			})
			if res.Verdict == mechops.VerdictPass {
				t.Fatalf("(%s, %s) 在 no_golden_set 下判成了 pass", kind, st)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// ⑥ 复算器：真实响应 ok / 改一个数不 ok / 未知版本不 ok
// ---------------------------------------------------------------------------

func qaS3DCloneView(t *testing.T, v *RootCauseView) *RootCauseView {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	out := &RootCauseView{}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	return out
}

// TestQAS3DRecomputeRealResponseThenTamper 是「贡献值可复算」的两半。
//
//	① 真实响应（JSON round-trip 之后）→ ok，checked > 0
//	② 逐项改坏 → 不 ok，且 mismatch 指得出哪条校验
func TestQAS3DRecomputeRealResponseThenTamper(t *testing.T) {
	f := newRootCauseFixture(t)
	view := f.mustRootCauses(t, RootCauseMaxN)

	res := RecomputeRootCauseView(qaS3DCloneView(t, view))
	if !res.OK || len(res.Mismatches) != 0 {
		t.Fatalf("真实响应复算失败：ok=%v mismatches=%+v", res.OK, res.Mismatches)
	}
	if res.Checked <= 0 {
		t.Fatalf("checked = %d，want > 0（一条都没校不算 ok）", res.Checked)
	}
	if res.ScoringVersion != RootCauseScoringVersion {
		t.Fatalf("scoring_version = %q，want %q", res.ScoringVersion, RootCauseScoringVersion)
	}
	if len(view.Candidates) < 2 {
		t.Fatalf("夹具只有 %d 条候选，逐值重算用例失去判别力", len(view.Candidates))
	}

	// ---- ②-a 改一条 contribution（±1）→ 必须抓到，且报的是 contribution 类 ----
	tampered := qaS3DCloneView(t, view)
	tampered.Candidates[0].Contribution++
	got := RecomputeRootCauseView(tampered)
	if got.OK {
		t.Fatal("改大 contribution 后复算仍 OK —— 复算器是装饰")
	}
	if !qaS3DHasReason(got, rcReasonContributionSum) {
		t.Errorf("没有报 contribution_sum_mismatch：%+v", got.Mismatches)
	}
	if !qaS3DHasReason(got, rcReasonAllocation) {
		t.Errorf("没有报 allocation_mismatch（逐值重算那一条）：%+v", got.Mismatches)
	}
	// 同时改另一条 -1，让 Σ 仍然等于 score → 只有逐值重算能抓到。
	swapped := qaS3DCloneView(t, view)
	swapped.Candidates[0].Contribution++
	swapped.Candidates[1].Contribution--
	swappedRes := RecomputeRootCauseView(swapped)
	if swappedRes.OK {
		t.Fatal("交换两条候选的贡献值（Σ 不变）后复算仍 OK —— 逐值重算那一条没生效")
	}
	if !qaS3DHasReason(swappedRes, rcReasonAllocation) {
		t.Errorf("Σ 不变时没报 allocation_mismatch：%+v", swappedRes.Mismatches)
	}
	if qaS3DHasReason(swappedRes, rcReasonContributionSum) {
		t.Errorf("Σ 没变却报了 contribution_sum_mismatch：%+v", swappedRes.Mismatches)
	}

	// ---- ②-b 改 raw_score → 报 factor_sum ----
	raw := qaS3DCloneView(t, view)
	raw.Candidates[0].RawScore += 3
	if r := RecomputeRootCauseView(raw); r.OK || !qaS3DHasReason(r, rcReasonFactorSum) {
		t.Errorf("改 raw_score 后：ok=%v mismatches=%+v，want factor_sum_mismatch", r.OK, r.Mismatches)
	}

	// ---- ②-c 改 rank → 报 rank_not_contiguous ----
	rank := qaS3DCloneView(t, view)
	rank.Candidates[1].Rank = 9
	if r := RecomputeRootCauseView(rank); r.OK || !qaS3DHasReason(r, rcReasonRank) {
		t.Errorf("改 rank 后：ok=%v mismatches=%+v，want rank_not_contiguous", r.OK, r.Mismatches)
	}

	// ---- ②-d 改 score（不等于该 mode 的预算）→ 报 budget_mismatch ----
	sc := qaS3DCloneView(t, view)
	sc.Score++
	if r := RecomputeRootCauseView(sc); r.OK || !qaS3DHasReason(r, rcReasonBudget) {
		t.Errorf("改 score 后：ok=%v mismatches=%+v，want budget_mismatch", r.OK, r.Mismatches)
	}

	// ---- ②-e 清掉一条候选的证据 → 报 missing_evidence ----
	ev := qaS3DCloneView(t, view)
	ev.Candidates[0].Evidence = nil
	if r := RecomputeRootCauseView(ev); r.OK || !qaS3DHasReason(r, rcReasonMissingEvidence) {
		t.Errorf("清掉证据后：ok=%v mismatches=%+v，want missing_evidence", r.OK, r.Mismatches)
	}

	// ---- ②-f mode 改成 knowledge 但榜上没有知识出处 → 报 mode_basis_inconsistent ----
	mode := qaS3DCloneView(t, view)
	mode.RetrievalMode = string(ModeKnowledge)
	r := RecomputeRootCauseView(mode)
	if r.OK {
		t.Fatal("mode 改成 knowledge（榜上没有知识候选）后复算仍 OK")
	}
	if !qaS3DHasReason(r, rcReasonModeBasis) {
		t.Errorf("want mode_basis_inconsistent：%+v", r.Mismatches)
	}
}

// TestQAS3DUnknownScoringVersionNeverOK 守「按版本取权重表，未知版本 → 不 ok」。
//
// 四个变体都必须是 unknown_scoring_version：`rc-v2` / 空串 / `rc-v1 `（尾空格）/
// `RC-V1`（大小写）。**不猜、不默认用最新**。
func TestQAS3DUnknownScoringVersionNeverOK(t *testing.T) {
	f := newRootCauseFixture(t)
	view := f.mustRootCauses(t, RootCauseMaxN)

	for _, version := range []string{"rc-v2", "", "rc-v1 ", "RC-V1", "rc_v1", "v1"} {
		if w := rootCauseWeightsOf(version); w != nil {
			t.Fatalf("rootCauseWeightsOf(%q) 不是 nil —— 未知版本不该有默认权重表", version)
		}
		v := qaS3DCloneView(t, view)
		v.ScoringVersion = version
		res := RecomputeRootCauseView(v)
		if res.OK {
			t.Fatalf("scoring_version = %q 时复算仍 OK（不能默认用最新权重表）", version)
		}
		if version == "" {
			// 空版本还应当连"候选数/rank/出处"都继续报，让一次调用说全。
			if len(res.Mismatches) < 1 {
				t.Fatalf("空版本没有 mismatch")
			}
		}
		found := false
		for _, m := range res.Mismatches {
			if m.Reason == rcReasonUnknownVersion {
				found = true
			}
		}
		if !found {
			t.Errorf("scoring_version = %q 没有报 unknown_scoring_version：%+v", version, res.Mismatches)
		}
	}
	// 已知版本必须取到权重表，且它是 v1 的快照。
	w := rootCauseWeightsOf(RootCauseScoringVersion)
	if w == nil || w.Version != RootCauseScoringVersion {
		t.Fatalf("rootCauseWeightsOf(v1) = %+v，want 非 nil 且 Version=v1", w)
	}
	// 权重表与刻度常量一致（快照不漂）—— 抽查 4 个最容易被改的。
	if w.ActiveSame != WActiveSame || w.HistoryPerHit != WHistoryPerHit ||
		w.LevelMatch != WLevelMatch || w.Knowledge != WKnowledge {
		t.Fatalf("权重表快照与常量不一致：%+v", w)
	}
	// 因子取值不在权重表里 → 报因子类 mismatch（权重表真的被用到）。
	bad := qaS3DCloneView(t, view)
	bad.Candidates[0].Factors = append([]CandidateFactor{}, bad.Candidates[0].Factors...)
	bad.Candidates[0].Factors = append(bad.Candidates[0].Factors,
		CandidateFactor{ID: "made_up_factor", Value: 7})
	bad.Candidates[0].RawScore += 7
	if r := RecomputeRootCauseView(bad); r.OK || !qaS3DHasReason(r, rcReasonUnknownFactor) {
		t.Errorf("未知因子：ok=%v，mismatches=%+v，want unknown_factor", r.OK, r.Mismatches)
	}
}

func qaS3DHasReason(res RecomputeResult, reason string) bool {
	for _, m := range res.Mismatches {
		if m.Reason == reason {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ⑦ 无证据候选 panic / 三条兜底仍在
// ---------------------------------------------------------------------------

// TestQAS3DNoEvidenceCandidatePanics 守「不生成无出处结论」是 panic 而不是软断言。
func TestQAS3DNoEvidenceCandidatePanics(t *testing.T) {
	got := qaS3DExpectPanic(t, "无证据候选", func() {
		assertEveryCandidateHasEvidence([]*RootCauseCandidate{
			{ResourceID: 55, Basis: BasisTemplate, Evidence: []CandidateEvidence{
				{Kind: BasisTemplate, Ref: "tpl:1"},
			}},
			{ResourceID: 56, Basis: BasisFaultHistory, Evidence: nil},
		})
	})
	if !strings.Contains(got, "56") {
		t.Errorf("panic 消息没指出是哪条候选：%q", got)
	}
	// 反向：都有证据 → 不 panic。
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("每条候选都有证据时被 panic：%v", r)
			}
		}()
		assertEveryCandidateHasEvidence([]*RootCauseCandidate{
			{ResourceID: 1, Basis: BasisTemplate, Evidence: []CandidateEvidence{{Kind: BasisTemplate, Ref: "t"}}},
			{ResourceID: 2, Basis: BasisKnowledge, Evidence: []CandidateEvidence{{Kind: BasisKnowledge, Ref: "kb://K-1"}}},
		})
	}()
	// 空列表不 panic（"没有结论"不需要出处）。
	assertEveryCandidateHasEvidence(nil)
}

// TestQAS3DFallbackLadderStillStands 守「无命中回退 fault_code」的三级兜底仍在。
//
//	template_only = 40 / family_only = 20 / unclassified = 10
//
// 并且三条兜底路径**每条候选都带出处**（新断言的成立前提）。
func TestQAS3DFallbackLadderStillStands(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(*rootCauseFixture)
		mode   RetrievalMode
		budget int
	}{
		{"template_only", func(f *rootCauseFixture) {
			f.alerts.faultHistory = nil
			f.alerts.activeBriefs = nil
			f.a.NodeID = nil
		}, ModeTemplateOnly, 40},
		{"family_only", func(f *rootCauseFixture) {
			f.alerts.faultHistory = nil
			f.alerts.activeBriefs = nil
			f.a.NodeID = nil
			f.templates.disable("server_unreachable")
		}, ModeFamilyOnly, 20},
		{"unclassified", func(f *rootCauseFixture) {
			f.alerts.faultHistory = nil
			f.alerts.activeBriefs = nil
			f.a.NodeID = nil
			f.templates.disable("server_unreachable")
			f.alerts.byID[f.incidentID].FaultFamily = ""
		}, ModeUnclassified, 10},
	}
	for _, c := range cases {
		f := newRootCauseFixture(t)
		c.setup(f)
		view := f.mustRootCauses(t, RootCauseMaxN)
		if view.RetrievalMode != string(c.mode) {
			t.Errorf("%s：retrieval_mode = %q，want %q", c.name, view.RetrievalMode, c.mode)
			continue
		}
		if view.Score != c.budget {
			t.Errorf("%s：score = %d，want 预算 %d", c.name, view.Score, c.budget)
		}
		if view.Score != RootCauseBudgetOf(c.mode) {
			t.Errorf("%s：score 与预算表不一致", c.name)
		}
		// 每条候选至少一条出处 + 复算仍然自洽。
		for i, cand := range view.Candidates {
			if len(cand.Evidence) == 0 {
				t.Errorf("%s：第 %d 条候选没有出处", c.name, i)
			}
		}
		if res := RecomputeRootCauseView(qaS3DCloneView(t, view)); !res.OK {
			t.Errorf("%s：复算失败 %+v", c.name, res.Mismatches)
		}
		// 三条证据判据（质量报表里 evidence 段的三列）在兜底视图上必须是干净的：
		// missing / mode_basis_inconsistent / rollback_with_history_evidence 全 false。
		if miss, modeBasis, rollback := evidenceOfView(view); miss || modeBasis || rollback {
			t.Errorf("%s：evidence 判据不干净 missing=%v modeBasis=%v rollbackHistory=%v",
				c.name, miss, modeBasis, rollback)
		}
		// 兜底候选不得带历史出处（与 assertNoHistoryEvidence 同一口径）。
		for i, cand := range view.Candidates {
			switch cand.Basis {
			case BasisTemplate, BasisFamily, BasisIncidentOnly:
				for _, e := range cand.Evidence {
					if e.Kind == BasisFaultHistory || e.Kind == BasisActiveIncident ||
						e.Kind == BasisTopologyNeighbour {
						t.Errorf("%s：兜底候选 #%d 带了历史出处 kind=%s", c.name, i, e.Kind)
					}
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// ⑧ 知识命中截断后重算（两个方向）
// ---------------------------------------------------------------------------

// TestQAS3DKnowledgeHitsRecomputedTwoDirections 守「截断后按榜单重算」在两个方向
// 都成立（不能一刀把 knowledge 档砍死，也不能保留"假 knowledge"）。
func TestQAS3DKnowledgeHitsRecomputedTwoDirections(t *testing.T) {
	newF := func(t *testing.T) *rootCauseFixture {
		f := newRootCauseFixture(t)
		f.svc.dep.Knowledge = &fakeKnowledgePort{cands: []KnowledgeCandidate{{
			EntryCode: "QA-K-1", Title: "低相关性的类型级建议", Score: 1,
			Citation: "kb://QA-K-1", ResourceType: "switch",
		}}}
		return f
	}

	// ① limit=1 → 知识候选（raw 0）被截掉 → mode 不能是 knowledge。
	//
	// ⚠️ 观察记录（不是缺陷）：重算生效后 mode 从 knowledge 落回 matched_topology，
	// 但**预算表里这两档同为 100**，所以 score 数字不变（100）。可观测的差别是
	// `retrieval_mode` 与「榜上有没有一行带知识出处」，而不是分数。
	f := newF(t)
	cut := f.mustRootCauses(t, 1)
	if cut.RetrievalMode == string(ModeKnowledge) {
		t.Fatalf("知识候选被截掉了，mode 仍是 knowledge（score=%d）—— "+
			"这就是「声称有知识依据、却没有任何一行带知识出处」", cut.Score)
	}
	if cut.Score != RootCauseBudgetOf(RetrievalMode(cut.RetrievalMode)) {
		t.Fatalf("score = %d 与 mode=%q 的预算 %d 不一致",
			cut.Score, cut.RetrievalMode, RootCauseBudgetOf(RetrievalMode(cut.RetrievalMode)))
	}
	for i, c := range cut.Candidates {
		if c.Basis == BasisKnowledge {
			t.Fatalf("limit=1 时第 %d 条却是知识候选", i)
		}
	}
	// 榜上确实没有知识出处，且复算自洽（mode 与 basis 相容）。
	if res := RecomputeRootCauseView(qaS3DCloneView(t, cut)); !res.OK {
		t.Fatalf("截断后的视图复算失败：%+v", res.Mismatches)
	}

	// ② limit=5 → 知识候选进榜 → 仍然是 knowledge，score = 100，且榜上有出处。
	f2 := newF(t)
	full := f2.mustRootCauses(t, RootCauseMaxN)
	if full.RetrievalMode != string(ModeKnowledge) {
		t.Fatalf("知识候选进榜后 mode = %q，want knowledge（不能把这一档砍死）", full.RetrievalMode)
	}
	if full.Score != RootCauseBudgetOf(ModeKnowledge) {
		t.Fatalf("knowledge 档 score = %d，want %d", full.Score, RootCauseBudgetOf(ModeKnowledge))
	}
	hasK := false
	for _, c := range full.Candidates {
		if c.Basis == BasisKnowledge {
			hasK = true
			if len(c.Evidence) == 0 {
				t.Fatal("知识候选没有出处")
			}
		}
	}
	if !hasK {
		t.Fatal("mode=knowledge 但榜上没有 basis=knowledge 候选")
	}
	if res := RecomputeRootCauseView(qaS3DCloneView(t, full)); !res.OK {
		t.Fatalf("knowledge 档复算失败：%+v", res.Mismatches)
	}
}

// ---------------------------------------------------------------------------
// ⑨ 产品路径写不出 subject_type='eval' 的行
// ---------------------------------------------------------------------------

// TestQAS3DNoPathWritesEvalSubject 是三条护栏的第一条。
//
//	源码级：biz 层写行的调用点恰好 2 处（都在 ai_eval_uc.go），且写的 subject_type
//	        是两个 *_day 之一 —— 找不到任何往 eval 写的路径。
//	行为级：跑完两个 worker，写下的行里没有一行 subject_type='eval'。
//
// ⚠️ T-48 之后这条断言的**措辞**已变窄（由 QA 在本文件原样保留、另立新版）：
// 评测台（ai_eval_gate_uc.go）现在**必须**写 eval / eval_case 行。本用例守的
// 仍是"产品路径（ai_eval_uc.go / diagnosis_uc.go）写不出 eval 行"，而"只有
// 评测台能写 eval"这条新不变量由 qa_s3d_t48_gate_test.go 的
// TestQAT48OnlyTheEvalBenchWritesEvalRows 守（源码级）+ 工程师 store 侧的
// TestT48OnlyTheGateEndpointsCanWriteEval（行为级）。两条合起来才等于原来的
// 那句话，单独看任何一条都不行。
func TestQAS3DNoPathWritesEvalSubject(t *testing.T) {
	src, err := os.ReadFile("ai_eval_uc.go")
	if err != nil {
		t.Fatalf("读 ai_eval_uc.go: %v", err)
	}
	text := string(src)
	if n := strings.Count(text, ".InsertAnomalyResults("); n != 2 {
		t.Fatalf("ai_eval_uc.go 里有 %d 处 InsertAnomalyResults 调用，want 2"+
			"（新增写行路径必须过 QA：每一条都要能证明写的是 *_day）", n)
	}
	// 两处写入的 subject_type 字面量必须是 merge_day / rootcause_quality_day。
	for _, want := range []string{
		"SubjectType: mechops.AnomalySubjectMergeDay",
		"SubjectType: mechops.AnomalySubjectRootCauseQualityDay",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("没找到写入 %q 的行", want)
		}
	}
	if strings.Contains(text, "SubjectType: mechops.AnomalySubjectEval") {
		// 口径表（anomalyMetricTable）里出现 eval 是**只读口径**，不是写入。
		// 所以这里只认"写在 buildResult 的入参块里"的 eval —— 那才是写入。
		for _, block := range qaS3DBuildResultBlocks(t, text) {
			if strings.Contains(block, "AnomalySubjectEval") {
				t.Fatalf("buildResult 的入参里出现了 eval 作为 subject_type：\n%s", block)
			}
		}
	}
	// diagnosis_uc.go 也不得写行（它只读 eval 行算命中率）。
	dg, err := os.ReadFile("diagnosis_uc.go")
	if err != nil {
		t.Fatalf("读 diagnosis_uc.go: %v", err)
	}
	if strings.Contains(string(dg), "InsertAnomalyResults(") {
		t.Fatal("diagnosis_uc.go 里出现了写行调用 —— 研判用例不该写结果表")
	}

	// ---- 行为级：两个 worker 各跑一次，写下的行只有 *_day ----
	now := time.Now()
	base := qaS3DBucket(1765503600)
	repo := &qaS3DEvalRepo{
		models: []mechops.AnomalyModel{qaS3DMergeModel(now), qaS3DQualityModel(now)},
		rows: []MergeRow{
			qaS3DRow(1, 7, "核心交换机失联", mechops.LevelP1, base),
			qaS3DRow(2, 7, "核心交换机失联", mechops.LevelP1, base.Add(time.Second)),
		},
		evalCases: 0,
	}
	svc := newService(Options{AIEval: repo})
	// MergeShadowOnce 写昨日闭合窗口；用 fake 的 rows 让窗口内有数据。
	if _, err := svc.MergeShadowOnce(context.Background(), now); err != nil {
		t.Fatalf("MergeShadowOnce: %v", err)
	}
	if repo.insertCall == 0 {
		t.Fatal("MergeShadowOnce 一行都没写（那 ⑨ 的行为级断言就是空测试）")
	}
	for _, r := range repo.inserted {
		if r.SubjectType == mechops.AnomalySubjectEval || r.SubjectType == mechops.AnomalySubjectEvalCase {
			t.Fatalf("写下了 subject_type=%q 的行", r.SubjectType)
		}
		if r.SubjectType != mechops.AnomalySubjectMergeDay {
			t.Fatalf("MergeShadowOnce 写下的 subject_type = %q，want merge_day", r.SubjectType)
		}
	}
}

// qaS3DBuildResultBlocks 把源码里每个 `buildResult(anomalyResultInput{` 之后的
// 12 行切成一块（写入路径的全部形状都在那一块里）。
func qaS3DBuildResultBlocks(t *testing.T, src string) []string {
	t.Helper()
	lines := strings.Split(src, "\n")
	out := []string{}
	for i, ln := range lines {
		if !strings.Contains(ln, "buildResult(anomalyResultInput{") {
			continue
		}
		end := i + 12
		if end > len(lines) {
			end = len(lines)
		}
		out = append(out, strings.Join(lines[i:end], "\n"))
	}
	if len(out) == 0 {
		t.Fatal("源码里找不到 buildResult(anomalyResultInput{ —— 这条守卫失去判别对象")
	}
	return out
}

// TestQAS3DEvalCasesAreOnlyReadNotFabricated 守第二条护栏：产品库无金标集时
// 质量报表读出来就是 0 条，且报表里 top5 只能是 unverified。
//
// 这一条同时是 ⑪（用例级三态）：不只用纯函数，而是走 DiagnosisRootCauseQuality
// 完整路径 + 真实 RootCauses 夹具。
func TestQAS3DQualityReportWithoutGoldenSet(t *testing.T) {
	f := newRootCauseFixture(t)
	repo := &qaS3DEvalRepo{
		models: []mechops.AnomalyModel{qaS3DQualityModel(time.Now())},
		// 一条样本 = 夹具里那条真实告警（RootCauses 能算出来）。
		rows: []MergeRow{{IncidentID: f.incidentID, FaID: 1, FirstFiredAt: time.Now()}},
		// 产品库没有 eval 行。
		evalCases: 0,
	}
	f.svc.dep.AIEval = repo

	view, err := f.svc.DiagnosisRootCauseQuality(context.Background(), Scope{IsSuperuser: true},
		RootCauseQualityQuery{From: time.Now().Add(-24 * time.Hour), To: time.Now()})
	if err != nil {
		t.Fatalf("DiagnosisRootCauseQuality: %v", err)
	}
	if view.Samples.Evaluated != 1 {
		t.Fatalf("samples.evaluated = %d，want 1（夹具那条告警应当算得出根因）", view.Samples.Evaluated)
	}
	// ① 无金标集 → unverified / no_golden_set / hit_rate_bp=null，**绝不能是 pass**。
	if view.Top5.Verdict != mechops.VerdictUnverified {
		t.Fatalf("top5.verdict = %s，want unverified", view.Top5.Verdict)
	}
	if view.Top5.VerdictReason != mechops.VerdictReasonNoGoldenSet {
		t.Fatalf("top5.verdict_reason = %s，want no_golden_set", view.Top5.VerdictReason)
	}
	if view.Top5.HitRateBP != nil {
		t.Fatalf("top5.hit_rate_bp = %d，want null", *view.Top5.HitRateBP)
	}
	if view.GoldenSet.Cases != 0 || view.GoldenSet.Present {
		t.Fatalf("golden_set = %+v，want 0 条 / present=false", view.GoldenSet)
	}
	// 没有金标集时不该去查 eval 行（分母为空就没有可比对象）。
	if repo.lastListQ.SubjectType == mechops.AnomalySubjectEval {
		t.Fatal("没有金标集却发起了 eval 行的列表查询")
	}
	// ② 另外两段是计数断言：这一条真实样本应当 pass（0 失配 / 0 无出处）。
	if view.Recompute.Verdict != mechops.VerdictPass || view.Recompute.Mismatched != 0 {
		t.Fatalf("recompute = %+v，want pass/0", view.Recompute)
	}
	if view.Evidence.Verdict != mechops.VerdictPass || view.Evidence.MissingEvidenceRows != 0 {
		t.Fatalf("evidence = %+v，want pass/0", view.Evidence)
	}
	if view.Evidence.Candidates <= 0 {
		t.Fatalf("evidence.candidates = %d，want > 0", view.Evidence.Candidates)
	}
	// ③ 7 值闭集直方图 7 行全出现（0 计数的也要在）。
	if len(view.ByRetrievalMode) < len(allRetrievalModes) {
		t.Fatalf("by_retrieval_mode 只有 %d 行，want >= %d 行（闭集 7 行全出现）",
			len(view.ByRetrievalMode), len(allRetrievalModes))
	}
	seen := map[string]bool{}
	for _, row := range view.ByRetrievalMode {
		seen[row.Mode] = true
	}
	for _, m := range allRetrievalModes {
		if !seen[string(m)] {
			t.Errorf("by_retrieval_mode 缺 %q 这一行", m)
		}
	}
	// ④ 落库那一侧：同样的 blocked 走 buildResult，score 必须是 null。
	row := buildResult(anomalyResultInput{
		ModelID: 2, ModelVersion: 1,
		Kind: mechops.AnomalyKindRootCause, SubjectType: mechops.AnomalySubjectRootCauseQualityDay,
		SubjectID: uint64(1765500000), Num: view.Top5.Hits, Den: view.Top5.Cases,
		Blocked: goldenBlockedReason(view.GoldenSet), RanAt: time.Now(),
	})
	if row.Verdict != mechops.VerdictUnverified || row.Score != nil {
		t.Fatalf("落库行 = (%s, score=%v)，want unverified/null", row.Verdict, row.Score)
	}
	if (row.Score == nil) != (row.Verdict == mechops.VerdictUnverified) {
		t.Fatal("score==nil 与 unverified 不等价")
	}
}

// ---------------------------------------------------------------------------
// ⑩ 报表没有任何"环境/测试"开关
// ---------------------------------------------------------------------------

// TestQAS3DNoEnvironmentSwitch 守第三条护栏：verdict 只由产品库的数据决定。
//
// 两条：
//
//	结构层：Query 结构体的字段名里不许出现 Test/Env/Mock/Force/Dry/Assume/Pass
//	源码层：三条新文件里零 os.Getenv / flag.Lookup（没有"打开某个开关看是不是 pass"）
func TestQAS3DNoEnvironmentSwitch(t *testing.T) {
	forbidden := []string{"Test", "Env", "Mock", "Force", "Dry", "Assume", "Pretend", "Pass", "Seeded"}
	for _, typ := range []any{MergeShadowQuery{}, RootCauseQualityQuery{}, MergeScanQuery{}} {
		rt := reflect.TypeOf(typ)
		for i := 0; i < rt.NumField(); i++ {
			name := rt.Field(i).Name
			for _, bad := range forbidden {
				if strings.Contains(name, bad) {
					t.Errorf("%s.%s 命中了禁词 %q —— 报表不得有「环境/测试」开关",
						rt.Name(), name, bad)
				}
			}
		}
	}
	for _, file := range []string{"ai_eval_uc.go", "diagnosis_uc.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("读 %s: %v", file, err)
		}
		text := string(src)
		for _, bad := range []string{"os.Getenv", "flag.Lookup", "os.LookupEnv", "runtime.GOFLAGS"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s 里出现了 %q —— verdict 只由产品库的数据决定", file, bad)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// ⑪ 影子只写 shadow（本期无 canary/active 路径）
// ---------------------------------------------------------------------------

// TestQAS3DShadowStageIsTheOnlyStage 守「本期只交付影子通道」（D-4）。
//
// 三条：
//
//	① 模型行 stage 恒 shadow（seed 出的模型就是 shadow，报表里的 model.stage 也是）
//	② biz 层没有任何 stage 写路径（源码里不出现 "stage =" / "Stage =" 的 UPDATE）
//	③ 报表的 shadow.next 恒空（本期不做转正，转正留 T-48）
func TestQAS3DShadowStageIsTheOnlyStage(t *testing.T) {
	now := time.Now()
	m := qaS3DMergeModel(now)
	if m.Stage != mechops.AnomalyStageShadow || !m.InShadow() {
		t.Fatalf("seed 阶段的模型 stage = %q，want shadow", m.Stage)
	}
	base := qaS3DBucket(1765504200)
	repo := &qaS3DEvalRepo{
		models: []mechops.AnomalyModel{m, qaS3DQualityModel(now)},
		rows: []MergeRow{
			qaS3DRow(1, 7, "核心交换机失联", mechops.LevelP1, base),
			qaS3DRow(2, 7, "核心交换机失联", mechops.LevelP1, base.Add(time.Second)),
		},
	}
	svc := newService(Options{AIEval: repo})
	report, err := svc.MergeShadowReport(context.Background(), Scope{IsSuperuser: true},
		MergeShadowQuery{From: base.Add(-time.Hour), To: base.Add(time.Hour)})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	if report.Model.Stage != mechops.AnomalyStageShadow || report.Shadow.Stage != mechops.AnomalyStageShadow {
		t.Fatalf("报表里的 stage = %q / %q，want shadow", report.Model.Stage, report.Shadow.Stage)
	}
	// 影子期刚起步 → 不能 ready_to_unwind，且 reason 必须说得出为什么。
	if report.Shadow.ReadyToUnwind {
		t.Fatal("影子期第一天就 ready_to_unwind = true")
	}
	if report.Shadow.Reason == "" || report.Shadow.Detail == "" {
		t.Fatalf("shadow.reason/detail 为空：%+v", report.Shadow)
	}
	if report.Shadow.ShadowMinDays != aiEvalShadowMinDays || aiEvalShadowMinDays != 14 {
		t.Fatalf("shadow_min_days = %d（常量 = %d），want 14", report.Shadow.ShadowMinDays, aiEvalShadowMinDays)
	}
	// 转正的形状：mergeStageVerdict 在所有分支下 Next 恒空（本期不做转正）。
	verdicts := []StageVerdict{
		mergeStageVerdict(mechops.AnomalyStageShadow, now, 3, now),
		mergeStageVerdict(mechops.AnomalyStageShadow, now.Add(-30*24*time.Hour), 0, now),
		mergeStageVerdict(mechops.AnomalyStageShadow, now.Add(-30*24*time.Hour), 5, now),
		mergeStageVerdict(mechops.AnomalyStageRetired, now.Add(-30*24*time.Hour), 5, now),
	}
	for i, v := range verdicts {
		if v.Next != "" {
			t.Errorf("第 %d 个分支给出了 next = %q —— 本期不做转正", i, v.Next)
		}
		if v.Reason == "" {
			t.Errorf("第 %d 个分支的 reason 为空", i)
		}
	}
	// 「影子满 14 天 + 有数据」= ready（但不是"已转正"）：reason=ready，仍不是 canary。
	ready := mergeStageVerdict(mechops.AnomalyStageShadow, now.Add(-15*24*time.Hour), 3, now)
	if ready.Reason != mergeStageReasonReady {
		t.Fatalf("影子满 15 天 + 有数据 → reason = %q，want %q", ready.Reason, mergeStageReasonReady)
	}
	if ready.Next != "" {
		t.Fatalf("ready 之后 next = %q，want 空", ready.Next)
	}
	// 「满 14 天但没数据」必须拦住（安静不等于证明）。
	quiet := mergeStageVerdict(mechops.AnomalyStageShadow, now.Add(-15*24*time.Hour), 0, now)
	if quiet.Reason == mergeStageReasonReady {
		t.Fatal("14 天窗口内没有数据却 ready —— 安静不是证明")
	}

	// ② 源码层：biz 层没有任何 stage 写路径（只读 model.Stage）。
	//
	// 三条：
	//   a) 没有任何 Update/Delete/Save 落到结果/模型表（append-only 的用例侧证明）；
	//   b) 每一处 `Stage:` 赋值都必须来自 `model.Stage`（不许硬编码 canary/active）；
	//   c) 新文件里一次都不出现 canary/active 阶段常量。
	src, err := os.ReadFile("ai_eval_uc.go")
	if err != nil {
		t.Fatalf("读 ai_eval_uc.go: %v", err)
	}
	text := string(src)
	for _, bad := range []string{
		"UpdateAnomalyModel", "RetireModel", "PromoteModel",
		"UpdateColumn", ".Update(", ".Delete(", ".Save(",
	} {
		if strings.Contains(text, bad) {
			t.Errorf("ai_eval_uc.go 里出现了 %q —— 本期不该有任何模型/结果写库路径", bad)
		}
	}
	for _, bad := range []string{"AnomalyStageCanary", "AnomalyStageActive", "StageCanary", "StageActive"} {
		if strings.Contains(text, bad) {
			t.Errorf("ai_eval_uc.go 里出现了 %q —— 本期只交付影子通道（D-4）", bad)
		}
	}
	stageAssigns := 0
	for _, ln := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "//") || !strings.Contains(trimmed, "Stage:") {
			continue
		}
		stageAssigns++
		if !strings.Contains(trimmed, "model.Stage") {
			t.Errorf("Stage 赋值不是来自 model.Stage：%s", trimmed)
		}
	}
	if stageAssigns == 0 {
		t.Error("没有找到任何 Stage 赋值 —— 报表的 stage 必须来自模型行")
	}
}

// TestQAS3DPayloadShapeAlignsWithReplayHash 守 D-5 偏差 #1 的理由：
// `MergeWindow` 不复用 `ShadowWindow`（后者带 scanned_incidents / scanned_groups
// / limit 三个语义不同的字段），因为 **replay hash 是在 payload 上算的** ——
// payload 的 window 段必须恰好是那三个键，否则两次重算的 hash 永远对不齐。
func TestQAS3DPayloadShapeAlignsWithReplayHash(t *testing.T) {
	base := qaS3DBucket(1765506000)
	repo := &qaS3DEvalRepo{
		models: []mechops.AnomalyModel{qaS3DMergeModel(time.Now())},
		rows: []MergeRow{
			qaS3DRow(1, 7, "核心交换机失联", mechops.LevelP1, base),
			qaS3DRow(2, 7, "核心交换机失联", mechops.LevelP1, base.Add(time.Second)),
		},
	}
	svc := newService(Options{AIEval: repo})
	report, err := svc.MergeShadowReport(context.Background(), Scope{IsSuperuser: true},
		MergeShadowQuery{From: base.Add(-time.Hour), To: base.Add(time.Hour)})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	payloadJSON := marshalJSON(report.payloadOf())
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payloadJSON), &raw); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	// payload = "属于这次计算" 的 8 段；model / shadow / comparison / replay / notes
	// 是"关于这次计算"的说明，**不进 hash**（阶段名或耗时变化会让 hash 假红）。
	want := []string{"window", "params", "counts", "compression", "p1", "mis_merge",
		"clusters", "truncated"}
	if len(raw) != len(want) {
		t.Fatalf("payload 键数 = %d，want %d（键：%v）", len(raw), len(want), qaS3DKeys(raw))
	}
	for _, k := range want {
		if _, ok := raw[k]; !ok {
			t.Fatalf("payload 缺 %q", k)
		}
	}
	for _, k := range []string{"model", "shadow", "comparison", "replay", "notes"} {
		if _, ok := raw[k]; ok {
			t.Fatalf("payload 里出现了 %q —— 说明段不进 hash", k)
		}
	}
	// window 段必须恰好是那三个键（这就是 MergeWindow 形状存在的理由）。
	var win map[string]json.RawMessage
	if err := json.Unmarshal(raw["window"], &win); err != nil {
		t.Fatalf("unmarshal window: %v", err)
	}
	for _, k := range []string{"from", "to", "bucket_seconds"} {
		if _, ok := win[k]; !ok {
			t.Errorf("window 缺 %q", k)
		}
	}
	if len(win) != 3 {
		t.Errorf("window 键数 = %d，want 3（%v）—— 多出来的语义字段会让 hash 对不齐",
			len(win), qaS3DKeys(win))
	}
	// replay hash 两次算必须相等，且与 window/ran_at 无关。
	h1 := replayHash(payloadJSON)
	h2 := replayHash(payloadJSON)
	if h1 == "" || h1 != h2 {
		t.Fatalf("replay hash 不稳定：%q vs %q", h1, h2)
	}
	if report.Replay.Hash != h1 {
		t.Fatalf("报表里的 hash %q != payload 重算 %q", report.Replay.Hash, h1)
	}
	// bucket_seconds 必须等于归并的翻滚窗（WindowSeconds）—— 两个时间口径不能各说一套。
	if report.Window.BucketSeconds != mechops.DefaultMergeWindowSeconds {
		t.Fatalf("bucket_seconds = %d，want %d（= DefaultMergeWindowSeconds）",
			report.Window.BucketSeconds, mechops.DefaultMergeWindowSeconds)
	}
	if mechops.DefaultMergeWindowSeconds != SymptomWindowSeconds {
		t.Fatalf("DefaultMergeWindowSeconds(%d) != SymptomWindowSeconds(%d) —— 两个时间口径漂了",
			mechops.DefaultMergeWindowSeconds, SymptomWindowSeconds)
	}
}

func qaS3DKeys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestQAS3DRowLevelOfIsShared 守 D-5 偏差 #3：级别口径抽成 rowLevelOf 后，
// 两条腿（T-18 的影子行 / T-46 的归并行）必须逐字同口径。
func TestQAS3DRowLevelOfIsShared(t *testing.T) {
	// 投影列有值 → 用它。
	if lvl, ok := rowLevelOf(mechops.LevelP1, `{"mechops_level":"P3"}`); !ok || lvl != mechops.LevelP1 {
		t.Fatalf("投影列优先：got (%q, %v)", lvl, ok)
	}
	// 投影列为空（存量行）→ 从 labels_json 兜底。
	if lvl, ok := rowLevelOf("", `{"mechops_level":"P2"}`); !ok || lvl != mechops.LevelP2 {
		t.Fatalf("labels_json 兜底：got (%q, %v)", lvl, ok)
	}
	// 两边都没有 / 都不是合法级别 → 未知（不猜）。
	for _, c := range []struct{ code, labels string }{
		{"", ""}, {"", `{"mechops_level":"P9"}`}, {"P9", ""}, {"", `{}`}, {"", `not json`},
	} {
		if lvl, ok := rowLevelOf(c.code, c.labels); ok {
			t.Fatalf("非法级别被当成了 %q（code=%q labels=%q）", lvl, c.code, c.labels)
		}
	}
	// T-46 的归并行走同一个函数（MergeRow.LevelCode + LabelsJSON 两列都要被用上）。
	merge := MergeRow{IncidentID: 1, LevelCode: "", LabelsJSON: `{"mechops_level":"P1"}`}
	if lvl, ok := mergeRowLevel(merge); !ok || lvl != mechops.LevelP1 {
		t.Fatalf("mergeRowLevel 没走 labels_json 兜底：got (%q, %v)", lvl, ok)
	}
	merge2 := MergeRow{IncidentID: 2, LevelCode: mechops.LevelP1, LabelsJSON: `{"mechops_level":"P3"}`}
	if lvl, ok := mergeRowLevel(merge2); !ok || lvl != mechops.LevelP1 {
		t.Fatalf("mergeRowLevel 没有让投影列优先：got (%q, %v)", lvl, ok)
	}
}

// TestQAS3DMenuUnchangedAndNoNewEntries 守「AI 评测不进菜单」。
//
// 两条新端点是**报表**（不是页面入口）：它们进菜单会让侧栏多出两个没人设计的
// 入口，也会让 menuCanRead 的 fail-open 缝隙变宽。
//
// T-54 加过两条菜单（绩效评价 + 周期报表），2026 按 PRD-001 附录 C 对齐后
// 菜单收敛为 **15** 条（附录 C 的 14 个页面 + 不在 PC 侧栏里的 h5）。删掉的是
// 附录 C 之外的 7 个模块（类型与指标 / 数据契约 / 告警规则 / 故障定位 / 台账
// 抽检 / 日志留痕 / 视图模板）—— 它们的页面与入口一起删，REST 端点仍在。
// 本条断言真正守的东西没变：**不许出现 AI 评测 / 异常检测入口** —— 所以下面的
// ai:eval / ai-eval / anomaly 逐条检查原样保留。
func TestQAS3DMenuUnchangedAndNoNewEntries(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.Menu) != 15 {
		t.Fatalf("菜单条数 = %d，want 15（PRD-001 附录 C 的 14 个页面 + 不在侧栏的 h5）", len(view.Menu))
	}
	for _, item := range view.Menu {
		if strings.Contains(item.Path, "ai-eval") {
			t.Errorf("菜单里出现了 AI 评测入口：%q —— 本期只交付报表端点，不改菜单", item.Path)
		}
		for _, bad := range []string{"ai:eval", "ai-eval", "anomaly"} {
			if strings.Contains(item.Key, bad) {
				t.Errorf("菜单项的权限键命中了 %q：%+v", bad, item)
			}
		}
	}
	// 两个新端点用到的键必须都还在用（复用而非新建）——键面在 server 侧核。
	// 这里只查菜单项的键集合不含 AI 相关键（上面已断言）。
}

// TestQAS3DTruncatedNeverClaimsPass 守「截断后的比率不能判达标」（两个指标都查）。
func TestQAS3DTruncatedNeverClaimsPass(t *testing.T) {
	base := qaS3DBucket(1765504800)
	rows := []MergeRow{
		qaS3DRow(1, 7, "核心交换机失联", mechops.LevelP1, base),
		qaS3DRow(2, 7, "核心交换机失联", mechops.LevelP1, base.Add(time.Second)),
	}
	repo := &qaS3DEvalRepo{
		models: []mechops.AnomalyModel{qaS3DMergeModel(time.Now())},
		rows:   rows,
		total:  99999, // > len(rows) → truncated
	}
	svc := newService(Options{AIEval: repo})
	report, err := svc.MergeShadowReport(context.Background(), Scope{IsSuperuser: true},
		MergeShadowQuery{From: base.Add(-time.Hour), To: base.Add(time.Hour)})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	if !report.Truncated {
		t.Fatal("truncated = false（total=99999 > len(rows) 必须判成截断）")
	}
	if report.Compression.Verdict != mechops.VerdictUnverified ||
		report.Compression.VerdictReason != mechops.VerdictReasonTruncatedWindow {
		t.Fatalf("compression = (%s, %s)，want unverified/truncated_window",
			report.Compression.Verdict, report.Compression.VerdictReason)
	}
	if report.Compression.FaScopedBP != nil {
		t.Fatalf("截断时 fa_scoped_bp = %d，want null", *report.Compression.FaScopedBP)
	}
	if report.Compression.MeetsTarget {
		t.Fatal("截断时 meets_target = true")
	}
	if report.P1.Verdict != mechops.VerdictUnverified {
		t.Fatalf("P1 verdict = %s，want unverified（截断看不到全部 P1，不能声称不漏报）",
			report.P1.Verdict)
	}
	if len(report.Notes) == 0 {
		t.Fatal("截断了却没有 notes（不静默）")
	}
}
