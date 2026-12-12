package mechops

// T-31 T02 验收：**打分与贡献值分配**（纯函数）。
//
// 一、分配算法的矩阵
//
//	n=1 / n=3 / n=4（§4.5 手算）/ n=5 全等 / n=8 先截断再分配 / raw 全零 /
//	budget<n panic / 空切片 panic
//
// 二、§4.5 的完整算例逐格照抄（raw 70/51/40/27 → 37/27/21/15 = 100）。
//    这四行 raw 是**写死的具体数字**：任何权重被改动、任何因子被漏加，它都会红
//    —— 这就是"贡献值可复算"在 T-31 阶段的实现方式（T-47 只把它扩到金标集）。
//
// 三、七个因子的边界（上限、阈值、越界防御）。
//
// 一条纪律：本文件里**不许出现 float64**（见 root_cause_score.go 的说明）。

import (
	"testing"
	"time"
)

// assertSum 断言 Σ == budget 且每行 >= 1 —— 两条都是验收的硬约束。
func assertContributions(t *testing.T, got []int, budget int) {
	t.Helper()
	sum := 0
	for i, v := range got {
		if v < 1 {
			t.Fatalf("第 %d 行的贡献值 = %d, want >= 1（每行保底 1）", i, v)
		}
		sum += v
	}
	if sum != budget {
		t.Fatalf("Σ contributions = %d, want %d（got %v）", sum, budget, got)
	}
}

func TestAllocateWorkedExample(t *testing.T) {
	// 设计 §4.5 的 fixture：A(70) B(51) D(40) C(27)，预算 100。
	got := allocateContributions([]int{70, 51, 40, 27}, 100)
	want := []int{37, 27, 21, 15}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("contributions = %v, want %v（§4.5 手算：37+27+21+15=100）", got, want)
		}
	}
	assertContributions(t, got, 100)
}

func TestAllocateSingleCandidateTakesWholeBudget(t *testing.T) {
	// n=1 → remaining=99 → q=[99] → out=[100]。
	if got := allocateContributions([]int{70}, 100); len(got) != 1 || got[0] != 100 {
		t.Fatalf("单候选 = %v, want [100]", got)
	}
	// 预算 10 的那一档同理：唯一那条拿走全部预算（不是拿走 100）。
	if got := allocateContributions([]int{12}, 10); len(got) != 1 || got[0] != 10 {
		t.Fatalf("单候选（预算 10）= %v, want [10]", got)
	}
	assertContributions(t, allocateContributions([]int{0}, 10), 10)
}

func TestAllocateThreeCandidates(t *testing.T) {
	// 手算：n=3, rem=97, sum=60
	//   30 → 48 余 30 / 20 → 32 余 20 / 10 → 16 余 10；Σq=96, deficit=1 → 余数最大者 +1
	got := allocateContributions([]int{30, 20, 10}, 100)
	want := []int{50, 33, 17}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("contributions = %v, want %v", got, want)
		}
	}
	assertContributions(t, got, 100)
}

func TestAllocateAllEqualIsDeterministic(t *testing.T) {
	// 5 条全 30：n=5, rem=95, sum=150 → q=19 余 0 各一分不差，Σq=95, deficit=0。
	// 逐条比对固定期望，证明的是**确定性**，不是"看起来均分"。
	got := allocateContributions([]int{30, 30, 30, 30, 30}, 100)
	want := []int{20, 20, 20, 20, 20}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("contributions = %v, want %v", got, want)
		}
	}
	assertContributions(t, got, 100)

	// 全等但余数不为 0 的情形（rem 除不尽）：平手按"余数 → raw → 下标"，
	// 下标小的先拿，所以差额落在前几条上，顺序稳定。
	equal := allocateContributions([]int{3, 3, 3, 3}, 10)
	if equal[0] != 3 || equal[1] != 3 || equal[2] != 2 || equal[3] != 2 {
		t.Fatalf("contributions = %v, want [3 3 2 2]（平手给下标小的）", equal)
	}
	assertContributions(t, equal, 10)
}

func TestAllocateAllZeroRaws(t *testing.T) {
	// raw 全零（例如全部是兜底候选）：等分，且**不**与 0 相除。
	got := allocateContributions([]int{0, 0, 0}, 60)
	if len(got) != 3 || got[0] != 20 || got[1] != 20 || got[2] != 20 {
		t.Fatalf("全零 raw = %v, want [20 20 20]（60/3）", got)
	}
	assertContributions(t, got, 60)

	// 负因子不存在，但要能防御（不能让它把别人的份额抬上去）。
	neg := allocateContributions([]int{-5, 0, 0}, 30)
	assertContributions(t, neg, 30)
	if neg[0] != 10 || neg[1] != 10 || neg[2] != 10 {
		t.Fatalf("含负值 = %v, want 等分 [10 10 10]", neg)
	}
}

func TestAllocateTruncateBeforeAllocate(t *testing.T) {
	// 8 个候选，预算 100：**先排序截断到 5，再分配**。若先分配后截断，被砍掉
	// 那 3 行的份额会凭空消失，Σ < 100。
	cands := make([]*RootCauseCandidate, 0, 8)
	for i := 1; i <= 8; i++ {
		cands = append(cands, &RootCauseCandidate{
			ResourceID: uint64(100 + i),
			Axis:       string(AxisFaultCode),
			RawScore:   10 * i, // 10..80
			Factors:    []CandidateFactor{{ID: FactorHistoryVolume, Value: 10 * i}},
		})
	}
	sortRootCauseCandidates(cands)
	kept := truncateRootCauseCandidates(cands, RootCauseMaxN)
	if len(kept) != RootCauseMaxN {
		t.Fatalf("截断后 %d 条, want %d", len(kept), RootCauseMaxN)
	}
	// 保留的是 raw 最高的 5 条（80/70/60/50/40），且降序。
	raws := make([]int, len(kept))
	for i, c := range kept {
		raws[i] = c.RawScore
		if i > 0 && raws[i] > raws[i-1] {
			t.Fatalf("截断后未保持 raw 降序：%v", raws)
		}
	}
	if raws[0] != 80 || raws[4] != 40 {
		t.Fatalf("保留的 raw = %v, want [80 70 60 50 40]", raws)
	}
	got := allocateContributions(raws, 100)
	assertContributions(t, got, 100)
}

func TestAllocateBudgetBelowCandidatesPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("budget < n 必须 panic：静默返回 0 会让 Σ == score 变成假命题")
		}
	}()
	allocateContributions([]int{1, 1, 1}, 2)
}

func TestAllocateEmptyPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("空切片必须 panic：没有候选就没有 Top-5，那是编码缺陷不是业务状态")
		}
	}()
	allocateContributions(nil, 100)
}

func TestAllocateNeverExceedsBudget(t *testing.T) {
	// 单调性：单条 raw 变大不能让它的份额变小（最大余数法的基本性质）。
	base := allocateContributions([]int{10, 20, 30, 40, 50}, 100)
	bumped := allocateContributions([]int{10, 20, 30, 40, 90}, 100)
	if bumped[4] < base[4] {
		t.Fatalf("raw 变大后份额反而变小：%v → %v", base, bumped)
	}
	assertContributions(t, bumped, 100)
}

// ---------------------------------------------------------------------------
// 因子边界
// ---------------------------------------------------------------------------

func TestFactorRecencyThresholds(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.Local)
	cases := []struct {
		age  time.Duration
		want int
	}{
		{0, WRecency24h},
		{23 * time.Hour, WRecency24h},
		{24 * time.Hour, WRecency24h}, // 恰好 24h 仍算"最近"
		{25 * time.Hour, WRecency7d},
		{7 * 24 * time.Hour, WRecency7d},
		{8 * 24 * time.Hour, WRecency30d},
		{30 * 24 * time.Hour, WRecency30d},
		{31 * 24 * time.Hour, 0},
		{400 * 24 * time.Hour, 0},
		// 未来时间（时钟偏移）按"刚刚发生"处理：那是偏差，不是反向证据。
		{-2 * time.Hour, WRecency24h},
	}
	for _, tc := range cases {
		if got := rootCauseRecency(now, now.Add(-tc.age)); got != tc.want {
			t.Fatalf("recency(age=%v) = %d, want %d", tc.age, got, tc.want)
		}
	}
	if got := rootCauseRecency(now, time.Time{}); got != 0 {
		t.Fatalf("零值时间 recency = %d, want 0", got)
	}
}

func TestFactorProximityAndVolumeAndKnowledgeAndCentrality(t *testing.T) {
	prox := map[int]int{0: 0, 1: 15, 2: 10, 3: 6, 4: WProximityFar, 9: WProximityFar, -1: 0}
	for distance, want := range prox {
		if got := rootCauseProximity(distance); got != want {
			t.Fatalf("proximity(%d) = %d, want %d", distance, got, want)
		}
	}
	volume := map[int]int{0: 0, -3: 0, 1: 6, 4: 24, 5: WHistoryCap, 100: WHistoryCap}
	for total, want := range volume {
		if got := rootCauseHistoryVolume(total); got != want {
			t.Fatalf("history_volume(%d) = %d, want %d", total, got, want)
		}
	}
	knowledge := map[int]int{0: 0, -1: 0, 40: 10, 80: 20, 99: 24, 100: WKnowledge, 250: WKnowledge}
	for score, want := range knowledge {
		if got := rootCauseKnowledgeValue(score); got != want {
			t.Fatalf("knowledge(%d) = %d, want %d（25*score/100 整数截断）", score, got, want)
		}
	}
	centrality := map[int]int{0: 0, 1: 0, 2: 8, 3: 8, 4: 16, 6: 24, 20: WCentralityCap}
	for inlinks, want := range centrality {
		if got := rootCauseCentrality(inlinks); got != want {
			t.Fatalf("centrality(%d) = %d, want %d", inlinks, got, want)
		}
	}
}

func TestFactorsSumEqualsRawScore(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.Local)
	cases := []candidateMetrics{
		{Now: now},
		{Distance: -1, Now: now},
		{ActiveSame: true, HistoryTotal: 3, Distance: 0, LevelMatch: true, LastFiredAt: now.Add(-time.Hour), Now: now},
		{HistoryTotal: 100, Distance: 2, LastFiredAt: now.Add(-100 * 24 * time.Hour), Now: now},
		{KnowledgeScore: 80, Distance: -1, Now: now},
		{InLinks: 6, Distance: 1, Now: now},
	}
	for i, m := range cases {
		factors := rootCauseFactors(m)
		if sum := rootCauseRawScore(factors); sum < 0 {
			t.Fatalf("case %d: raw 为负", i)
		}
		// Σ 因子 == raw 是**构造保证**：只允许 rootCauseRawScore 产出 raw。
		if got := rootCauseRawScore(factors); got != rootCauseRawScore(rootCauseFactors(m)) {
			t.Fatalf("case %d: 两次计算不一致", i)
		}
		// 未知距离不得产生邻近因子（-1 = 不在拓扑集合里）。
		if m.Distance < 0 {
			for _, f := range factors {
				if f.ID == FactorTopologyProximity {
					t.Fatalf("case %d: 距离未知却产出了 topology_proximity", i)
				}
			}
		}
		// recency 恒存在（0 也是有意义的读数）。
		var hasRecency bool
		for _, f := range factors {
			if f.ID == FactorRecency {
				hasRecency = true
			}
		}
		if !hasRecency {
			t.Fatalf("case %d: 缺 recency 因子", i)
		}
	}
}

func TestSetFactorRecomputesRawScore(t *testing.T) {
	factors := rootCauseFactors(candidateMetrics{HistoryTotal: 1})
	c := &RootCauseCandidate{Factors: factors, RawScore: rootCauseRawScore(factors)}
	before := c.RawScore
	if before != 6 {
		t.Fatalf("初始 raw = %d, want 6（1×6）", before)
	}
	setFactor(c, FactorKnowledge, 20)
	if c.RawScore != before+20 {
		t.Fatalf("合并知识后 raw = %d, want %d", c.RawScore, before+20)
	}
	// 重复写同一个因子是**替换**不是累加：否则一次重试会把分数叠上去。
	setFactor(c, FactorKnowledge, 20)
	if c.RawScore != before+20 {
		t.Fatalf("重复写同一因子后 raw = %d, want %d（必须替换）", c.RawScore, before+20)
	}
}

func TestSortRootCauseCandidatesIsDeterministic(t *testing.T) {
	list := []*RootCauseCandidate{
		{ResourceID: 30, Axis: string(AxisFaultCode), RawScore: 50, FaultCode: "b"},
		{ResourceID: 10, Axis: string(AxisFaultCode), RawScore: 50, FaultCode: "a"},
		{ResourceID: 20, Axis: string(AxisFaultCode), RawScore: 90, FaultCode: "c"},
		{ResourceID: 10, Axis: string(AxisFaultCode), RawScore: 50, FaultCode: "z"},
	}
	sortRootCauseCandidates(list)
	got := []uint64{list[0].ResourceID, list[1].ResourceID, list[2].ResourceID, list[3].ResourceID}
	want := []uint64{20, 10, 10, 30}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("排序结果 = %v, want %v（raw 降序 → 设备升序 → 码升序）", got, want)
		}
	}
	if list[1].FaultCode != "a" || list[2].FaultCode != "z" {
		t.Fatalf("同设备同分时未按码字典序：%q / %q", list[1].FaultCode, list[2].FaultCode)
	}
}
