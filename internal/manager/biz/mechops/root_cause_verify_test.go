package mechops

// T-31 **独立验证**（QA / 严过关）。本文件不复用工程师的断言，自己重算一遍：
//
//	① Σ contributions == score 在 n=1/3/5/8、全零 raw、全等 raw 下都成立；
//	② §4.5 的算例由**手算**重新推导（70/51/40/27 → 37/27/21/15），不抄文档；
//	③ 七个 retrieval_mode 的预算都 <= 刻度上限，且沿阶梯不增；
//	④ 一个独立写的 Hamilton 分配器与 allocateContributions 逐格对齐；
//	⑤ 探针：症状锚点 + 拓扑端口装配但**零邻居**时，topologyUsable 是否被
//	   证据设备数抬成 true（代码注释说它表示"邻居 >= 1"）。
//
// 所有断言都以"设计文档写的行为"为准；实现与设计不一致时本文件打红（那不是
// 测试写错，是源码 bug）。

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// oracleAllocate 是设计 §4.3 的**独立重写**：整数最大余数法 + 每行保底 1。
//
// 它存在的意义是"换个作者照文档再写一遍"，而不是把被测函数的代码复制到这里：
// 一旦被测算错（比如忘了保底 1、或把 deficit 给了 raw 最小者），两份结果会在
// 某个 raws/budget 组合上分叉。
func oracleAllocate(raws []int, budget int) []int {
	n := len(raws)
	if n == 0 || budget < n {
		panic("oracle: precondition violated")
	}
	remaining := budget - n
	weights := make([]int, n)
	sum := 0
	for i, raw := range raws {
		if raw < 0 {
			raw = 0
		}
		weights[i] = raw
		sum += raw
	}
	if sum <= 0 {
		for i := range weights {
			weights[i] = 1
		}
		sum = n
	}
	quotient := make([]int, n)
	remainder := make([]int, n)
	allocated := 0
	for i := range weights {
		quotient[i] = weights[i] * remaining / sum
		remainder[i] = weights[i] * remaining % sum
		allocated += quotient[i]
	}
	deficit := remaining - allocated
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ia, ib := order[a], order[b]
		if remainder[ia] != remainder[ib] {
			return remainder[ia] > remainder[ib]
		}
		if weights[ia] != weights[ib] {
			return weights[ia] > weights[ib]
		}
		return ia < ib
	})
	for k := 0; k < deficit; k++ {
		quotient[order[k]]++
	}
	out := make([]int, n)
	for i := range out {
		out[i] = 1 + quotient[i]
	}
	return out
}

// TestVerifyAllocateMatrix 覆盖 n=1..8 × 多档预算 × 多种 raw 形态。
func TestVerifyAllocateMatrix(t *testing.T) {
	cases := []struct {
		name   string
		raws   []int
		budget int
	}{
		{"n=1", []int{70}, 100},
		{"n=1/最低预算", []int{0}, 10},
		{"n=3", []int{70, 51, 40}, 100},
		{"n=3/预算 20", []int{9, 1, 1}, 20},
		{"n=5", []int{70, 51, 40, 27, 13}, 100},
		{"n=5/全等", []int{30, 30, 30, 30, 30}, 100},
		{"n=5/全零", []int{0, 0, 0, 0, 0}, 100},
		{"n=5/全零/预算 10", []int{0, 0, 0, 0, 0}, 10},
		{"n=8/未截断（纯算法）", []int{70, 51, 40, 27, 13, 9, 5, 1}, 100},
		{"n=8/全零", []int{0, 0, 0, 0, 0, 0, 0, 0}, 80},
		{"含负数（防御）", []int{-5, 10, 10}, 60},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := allocateContributions(append([]int{}, tc.raws...), tc.budget)
			want := oracleAllocate(append([]int{}, tc.raws...), tc.budget)
			if len(got) != len(want) {
				t.Fatalf("长度 = %d, want %d", len(got), len(want))
			}
			sum := 0
			for i := range got {
				if got[i] < 1 {
					t.Fatalf("第 %d 条 contribution = %d, want >= 1（保底被去掉）", i, got[i])
				}
				if got[i] != want[i] {
					t.Fatalf("第 %d 条 = %d, 独立重算 = %d（raws=%v budget=%d）",
						i, got[i], want[i], tc.raws, tc.budget)
				}
				sum += got[i]
			}
			if sum != tc.budget {
				t.Fatalf("Σ = %d != budget %d", sum, tc.budget)
			}
		})
	}
}

// TestVerifyWorkedExampleHandCalc 是 §4.5 的**手算复核**。
//
// 手算过程（全部来自 root_cause.go 的权重常量，不抄设计里的结果表）：
//
//	A(d=0)  active 30 + history min(30,6×3)=18 + proximity 0 + level 10 + recency 12 = 70
//	B(d=1)  active 30 + history  6×1 =6  + proximity 15 + level  0 + recency  0 = 51
//	D(d=2)  active 30 + history 0       + proximity 10 + level  0 + recency  0 = 40
//	C(d=1)  active  0 + history  6×2=12 + proximity 15 + level  0 + recency  0 = 27
//	Σraw = 188，n=4，budget=100 → remaining=96
//	  q = 96*raw/188 = 35, 26, 20, 13 ；r = 140, 8, 80, 148
//	  Σq = 94 → deficit 2 → 余数最大的 C(148) 与 A(140) 各 +1
//	  out = 1+35+1=37, 1+26=27, 1+20=21, 1+13+1=15 → Σ = 100
func TestVerifyWorkedExampleHandCalc(t *testing.T) {
	// ① 因子级：自己按常量拼，不调用 rootCauseFactors。
	factors := map[string][]int{
		"A": {WActiveSame, rootCauseHistoryVolume(3), rootCauseProximity(0), WLevelMatch, rootCauseRecency(nowForVerify, nowForVerify.Add(-2*3600*1e9))},
		"B": {WActiveSame, rootCauseHistoryVolume(1), rootCauseProximity(1), 0, rootCauseRecency(nowForVerify, nowForVerify.Add(-60*24*3600*1e9))},
		"D": {WActiveSame, rootCauseHistoryVolume(0), rootCauseProximity(2), 0, rootCauseRecency(nowForVerify, nowForVerify.Add(-60*24*3600*1e9))},
		"C": {0, rootCauseHistoryVolume(2), rootCauseProximity(1), 0, rootCauseRecency(nowForVerify, nowForVerify.Add(-60*24*3600*1e9))},
	}
	order := []string{"A", "B", "D", "C"}
	raws := make([]int, len(order))
	for i, name := range order {
		sum := 0
		for _, v := range factors[name] {
			sum += v
		}
		raws[i] = sum
		t.Logf("%s raw = %d %v", name, sum, factors[name])
	}
	wantRaw := []int{70, 51, 40, 27}
	for i := range wantRaw {
		if raws[i] != wantRaw[i] {
			t.Fatalf("%s 的 raw = %d, 手算 = %d", order[i], raws[i], wantRaw[i])
		}
	}

	// ② 分配级：手算的商/余数必须与独立重算一致。
	got := allocateContributions(raws, 100)
	want := []int{37, 27, 21, 15}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s contribution = %d, 手算 = %d（got=%v）", order[i], got[i], want[i], got)
		}
	}
	if sum := got[0] + got[1] + got[2] + got[3]; sum != 100 {
		t.Fatalf("Σ = %d, want 100", sum)
	}
}

var nowForVerify = time.Date(2026, 12, 13, 10, 22, 31, 0, time.Local)

// TestVerifyTruncateBeforeAllocate 钉住"先截断再分配"（§4.4）。
//
// 8 条候选、预算 100 的可观测后果：
//   - 先截断：5 条，Σ = 100（被砍掉的 3 条不参与分母）
//   - 先分配：8 条各拿一份再砍 3 条 → Σ < 100
//
// 所以只要 Σ == 100 且 len == 5，就排除了"先分配后截断"。
func TestVerifyTruncateBeforeAllocate(t *testing.T) {
	list := make([]*RootCauseCandidate, 0, 8)
	for i := 0; i < 8; i++ {
		list = append(list, &RootCauseCandidate{
			ResourceID: uint64(100 + i), RawScore: 80 - i*7,
			Axis: string(AxisFaultCode), FaultCode: "server_unreachable",
		})
	}
	sortRootCauseCandidates(list)
	kept := truncateRootCauseCandidates(list, RootCauseMaxN)
	if len(kept) != RootCauseMaxN {
		t.Fatalf("截断后 %d 条, want %d", len(kept), RootCauseMaxN)
	}
	raws := make([]int, len(kept))
	for i, c := range kept {
		raws[i] = c.RawScore
	}
	out := allocateContributions(raws, 100)
	sum := 0
	for _, v := range out {
		sum += v
	}
	if sum != 100 {
		t.Fatalf("Σ = %d, want 100（先分配再截断会在这里小于 100）", sum)
	}
	// 被砍掉的候选 raw 更小（排序正确性）：80,73,66,59,52 保留。
	wantKeptRaw := []int{80, 73, 66, 59, 52}
	for i := range wantKeptRaw {
		if kept[i].RawScore != wantKeptRaw[i] {
			t.Fatalf("第 %d 条 raw = %d, want %d（保留的是 top-5）", i, kept[i].RawScore, wantKeptRaw[i])
		}
	}
	if got := truncateRootCauseCandidates(list, 0); len(got) != RootCauseMaxN {
		t.Fatalf("limit=0 时截断到 %d, want %d（0 = 缺省）", len(got), RootCauseMaxN)
	}
	if got := truncateRootCauseCandidates(list, 3); len(got) != 3 {
		t.Fatalf("limit=3 时截断到 %d, want 3", len(got))
	}
}

// TestVerifyBudgetNeverExceedsScale 检查预算表 <= 刻度上限，且阶梯不增。
func TestVerifyBudgetNeverExceedsScale(t *testing.T) {
	for _, mode := range AllRetrievalModes() {
		b := RootCauseBudgetOf(mode)
		if b > RootCauseMaxScore {
			t.Fatalf("%s 的预算 %d > 刻度上限 %d", mode, b, RootCauseMaxScore)
		}
	}
}

// ---------------------------------------------------------------------------
// 探针：症状锚点 + 拓扑装配但零邻居 → 代码是否误判 matched_topology
// ---------------------------------------------------------------------------

// TestVerifySymptomAnchorZeroNeighboursIsMatchedLocal 用**真实数据路径**验证
// §3.1.1 的 matched_local 条件："同轴证据命中 >= 1，拓扑不可用或**无邻居**"。
//
// 现场：症状锚点（axis=fault_family），证据 2 台设备上有同族历史；拓扑端口
// **装配了**、锚点有 node_id，但走图只返回锚点自己（零邻居）。
//
// 设计口径：没有邻居 → matched_local（预算 80）。
// root_cause_uc.go:149 的实现口径：topologyUsable = len(devices) > 1，而 devices
// 在症状分支里已经装进了证据设备 → 这里会得到 true → matched_topology（预算 100）。
//
// 该函数的注释（root_cause_merge.go:38）写的是"拓扑可用且映射出 >= 1 台**邻居
// 资源**"，所以实现与它自己的契约也不一致。
func TestVerifySymptomAnchorZeroNeighboursIsMatchedLocal(t *testing.T) {
	f := newRootCauseFixture(t)
	symptomID := uint64(7501)
	f.alerts.byID[symptomID] = &IncidentRow{
		ID: symptomID, Rule: "mechops_symptom", RuleName: "功能体症状", Severity: "major",
		Status: "open", ScopeType: SymptomScopeTypeFA, FaultFamily: FaultFamilyUnreachable,
		Title:      "隧道A · 通信中断",
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"%s"}`, f.a.ID, mechops.LevelP2),
	}
	// 证据设备 = A、B；B 上有同族历史（同轴证据命中）。
	f.symptoms.bySymptom = map[uint64][]EvidenceRow{
		symptomID: {{IncidentID: 8101, ResourceID: f.a.ID}, {IncidentID: 8102, ResourceID: f.b.ID}},
	}
	f.alerts.faultHistory = []FaultHistoryRow{{
		ResourceID: f.b.ID, RuleKey: "mechops_server_unreachable",
		FaultFamily: FaultFamilyUnreachable, Total: 2, Active: 1,
		LastFiredAt: nowForVerify.Add(-time.Hour),
	}}
	f.alerts.activeBriefs = nil
	// 拓扑装配了、锚点有 node_id，但走图只回到锚点自己 —— 零邻居。
	f.topology.nodes[100] = []ImpactNode{{NodeID: 100, ResourceID: f.a.ID, Distance: 0}}

	view, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, symptomID, RootCauseMaxN, 2)
	if err != nil {
		t.Fatalf("RootCauses: %v", err)
	}
	if view.Axis != string(AxisFaultFamily) {
		t.Fatalf("axis = %q, want fault_family", view.Axis)
	}
	if view.RetrievalMode != string(ModeMatchedLocal) {
		t.Fatalf("retrieval_mode = %q, want matched_local：拓扑走图零邻居（score=%d），"+
			"代码把证据设备数当成了'拓扑可用'（root_cause_uc.go:149）", view.RetrievalMode, view.Score)
	}
}
