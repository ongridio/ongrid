package mechops

// T-31 T05 验收：**可达性矩阵 + 知识三分支 + 两条不变式**（用例层）。
//
// 覆盖断言分两组（设计 §3.4）：
//
//	A · 实现后置  knowledge —— 注入 fake 端口（这是它本期**唯一**的真实路径）
//	B · 真实路径  matched_topology / matched_local / topology_only /
//	              template_only / family_only / unclassified
//	              全部通过 **repo 层的真实数据组合**触发：fakeAlertRepo 里的历史
//	              行、fakeRuleTemplateRepo 里 enabled=false 的行、资源的
//	              NodeID=nil、空 fault_family。
//	              **不允许**直接调用 decideMode() 传参造出取值 —— 那证明的是
//	              "函数能返回这个字符串"，而不是"这条分支活着"。
//
// 另外三条防"假端口证明"：
//
//	TestRootCauses_KnowledgePortError    查不了 ≠ 没命中（不中断 + degraded）
//	TestRootCauses_NilKnowledgeSilent    nil = 未装配，degraded **不记**
//	TestRetrievalModeClosedSetOnResponse  响应里的 mode 属于 7 值之一
//
// 以及影响面下钻的四处新增（Total / Truncated / AffectedFAIDs /
// ActiveIncidents）：T-31 补的是**字段与两条批量查询**，聚合口径零改动。

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// fakes（只放在本文件的两个：拓扑与知识都是 T-31 新引入的端口）
// ---------------------------------------------------------------------------

type fakeTopologyPort struct {
	nodes map[uint64][]ImpactNode
	err   error
	calls int
}

func (f *fakeTopologyPort) Impact(_ context.Context, nodeID uint64, _ int) ([]ImpactNode, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.nodes[nodeID], nil
}

// fakeKnowledgePort 是 T-44/T-45 的替身：三条分支（命中 / 空 / 报错）都要能演。
type fakeKnowledgePort struct {
	cands []KnowledgeCandidate
	err   error
	lastQ RootCauseKnowledgeQuery
	calls int
}

func (f *fakeKnowledgePort) SuggestRootCauses(_ context.Context, q RootCauseKnowledgeQuery) ([]KnowledgeCandidate, error) {
	f.calls++
	f.lastQ = q
	if f.err != nil {
		return nil, f.err
	}
	return f.cands, nil
}

// fakeRootCauseSymptomRepo 只实现 ListSymptomEvidence（症状锚点的设备集合）。
type fakeRootCauseSymptomRepo struct {
	SymptomRepo
	bySymptom map[uint64][]EvidenceRow
	err       error
	lastLimit int
}

func (f *fakeRootCauseSymptomRepo) ListSymptomEvidence(_ context.Context, symptomID uint64, limit int) ([]EvidenceRow, error) {
	f.lastLimit = limit
	if f.err != nil {
		return nil, f.err
	}
	return f.bySymptom[symptomID], nil
}

// ---------------------------------------------------------------------------
// fixture：设备 A(锚点) + 拓扑邻居 B(d=1) C(d=1) D(d=2)
// ---------------------------------------------------------------------------

type rootCauseFixture struct {
	svc       *Service
	alerts    *fakeAlertRepo
	resources *fakeResourceRepo
	templates *fakeRuleTemplateRepo
	symptoms  *fakeRootCauseSymptomRepo
	topology  *fakeTopologyPort

	a, b, c, d *mechops.Resource
	incidentID uint64
}

// newRootCauseFixture 装配设计 §4.5 的现场（A 锚点、B/C 一跳、D 两跳）。
//
// 每一个数字都能在 §4.5 的表里对上：A 70 / B 51 / D 40 / C 27。凡是"为了让
// 测试好写"而改过的因子，都会在那张手算表上打红 —— 那是刻意留的锚。
func newRootCauseFixture(t *testing.T) *rootCauseFixture {
	t.Helper()
	now := time.Now()
	resources := newFakeResourceRepo()
	a := resources.add(&mechops.Resource{
		ResourceCode: "TUN-A-SW-01", Name: "隧道A核心交换机", ResourceType: "switch",
		SectionCode: "S01", SiteCode: "SITE-1", Dom: "dom:1", NodeID: uint64Ptr(100),
	}, "")
	b := resources.add(&mechops.Resource{
		ResourceCode: "TUN-A-SW-02", Name: "隧道A汇聚交换机", ResourceType: "switch",
		SectionCode: "S01", SiteCode: "SITE-1", Dom: "dom:1", NodeID: uint64Ptr(101),
	}, "")
	c := resources.add(&mechops.Resource{
		ResourceCode: "TUN-A-CAM-01", Name: "隧道A入口摄像机", ResourceType: "camera",
		SectionCode: "S01", SiteCode: "SITE-1", Dom: "dom:1", NodeID: uint64Ptr(102),
	}, "")
	d := resources.add(&mechops.Resource{
		ResourceCode: "TUN-A-CAM-02", Name: "隧道A出口摄像机", ResourceType: "camera",
		SectionCode: "S01", SiteCode: "SITE-1", Dom: "dom:1", NodeID: uint64Ptr(103),
	}, "")

	alerts := newFakeAlertRepo()
	alerts.templates = newFakeRuleTemplateRepo().seedBuiltin(mechops.LevelP2)
	incidentID := uint64(9021)
	alerts.byID[incidentID] = &IncidentRow{
		ID: incidentID, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
		Severity: "major", Status: "open", FaultFamily: FaultFamilyUnreachable,
		ScopeType: "resource", Title: "隧道A核心交换机不可达",
		LabelsJSON:   fmt.Sprintf(`{"resource_id":"%d","mechops_level":"%s"}`, a.ID, mechops.LevelP2),
		FirstFiredAt: now.Add(-2 * time.Hour),
	}

	// 同轴历史（code = server_unreachable）：A 3 次（1 条仍活跃）、B 1 次（活跃）、
	// C 2 次（已恢复）、D 无历史只有活跃告警。
	alerts.faultHistory = []FaultHistoryRow{
		{ResourceID: a.ID, RuleKey: "mechops_server_unreachable", FaultFamily: FaultFamilyUnreachable,
			Total: 3, Resolved: 2, Active: 1, LastFiredAt: now.Add(-2 * time.Hour)},
		{ResourceID: b.ID, RuleKey: "mechops_server_unreachable", FaultFamily: FaultFamilyUnreachable,
			Total: 1, Resolved: 0, Active: 1},
		{ResourceID: c.ID, RuleKey: "mechops_server_unreachable", FaultFamily: FaultFamilyUnreachable,
			Total: 2, Resolved: 2, Active: 0, LastFiredAt: now.Add(-60 * 24 * time.Hour)},
	}
	alerts.activeBriefs = []ActiveIncidentBrief{
		{ID: incidentID, ResourceID: a.ID, Rule: "mechops_server_unreachable", LevelCode: mechops.LevelP2,
			Status: "open", FaultFamily: FaultFamilyUnreachable, Title: "隧道A核心交换机不可达",
			FirstFiredAt: now.Add(-2 * time.Hour)},
		{ID: 9022, ResourceID: b.ID, Rule: "mechops_server_unreachable", LevelCode: mechops.LevelP2,
			Status: "open", FaultFamily: FaultFamilyUnreachable, Title: "汇聚交换机不可达",
			FirstFiredAt: now.Add(-60 * 24 * time.Hour)},
		{ID: 9023, ResourceID: d.ID, Rule: "mechops_server_unreachable", LevelCode: mechops.LevelP2,
			Status: "acknowledged", FaultFamily: FaultFamilyUnreachable, Title: "出口摄像机不可达",
			FirstFiredAt: now.Add(-60 * 24 * time.Hour)},
	}

	topology := &fakeTopologyPort{nodes: map[uint64][]ImpactNode{
		100: {
			{NodeID: 100, ResourceID: a.ID, Distance: 0},
			{NodeID: 101, ResourceID: b.ID, Distance: 1},
			{NodeID: 102, ResourceID: c.ID, Distance: 1},
			{NodeID: 103, ResourceID: d.ID, Distance: 2},
		},
	}}
	symptoms := &fakeRootCauseSymptomRepo{}

	svc := newService(Options{
		Alerts: alerts, Resources: resources, Symptoms: symptoms, Topology: topology,
	})
	return &rootCauseFixture{
		svc: svc, alerts: alerts, resources: resources, templates: alerts.templates,
		symptoms: symptoms, topology: topology,
		a: a, b: b, c: c, d: d, incidentID: incidentID,
	}
}

func (f *rootCauseFixture) mustRootCauses(t *testing.T, limit int) *RootCauseView {
	t.Helper()
	view, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, f.incidentID, limit, 2)
	if err != nil {
		t.Fatalf("RootCauses: %v", err)
	}
	return view
}

// assertViewInvariants 是所有 fixture 都调的公共守卫。
//
// 它把"验收原文里唯一可被机器判定的硬约束"变成一条可复用的断言：
//
//	1 <= len(candidates) <= limit       不空集，且不超上限
//	Σ contribution == score             和 = 总分
//	score <= max_score && max == 100    刻度恒定（防"把 score 恒设成 0"也能过第一条）
//	每条 contribution >= 1               每行保底
//	Σ factors[i].Value == raw_score      可复算（T-47 的前提）
//	mode / axis / basis 属于闭集         机读字段不许拼错
//	score < max_score ⟹ degraded 非空    弱诊断必须自曝原因
func assertViewInvariants(t *testing.T, v *RootCauseView, limit int) {
	t.Helper()
	if v == nil {
		t.Fatal("视图为 nil")
	}
	if !IsRetrievalMode(RetrievalMode(v.RetrievalMode)) {
		t.Fatalf("retrieval_mode = %q 不在 7 值闭集里", v.RetrievalMode)
	}
	if !IsRootCauseAxis(RootCauseAxis(v.Axis)) {
		t.Fatalf("axis = %q 不在轴闭集里", v.Axis)
	}
	if v.MaxScore != RootCauseMaxScore {
		t.Fatalf("max_score = %d, want %d", v.MaxScore, RootCauseMaxScore)
	}
	if v.Score <= 0 || v.Score > v.MaxScore {
		t.Fatalf("score = %d, want 0 < score <= %d", v.Score, v.MaxScore)
	}
	if len(v.Candidates) < 1 {
		t.Fatal("候选为空：验收要求'不空集'（没有 empty 这个取值可以躲）")
	}
	if limit > 0 && len(v.Candidates) > limit {
		t.Fatalf("候选 %d 条, want <= limit %d", len(v.Candidates), limit)
	}
	if v.CandidatesTotal < len(v.Candidates) {
		t.Fatalf("candidates_total = %d < len(candidates) = %d", v.CandidatesTotal, len(v.Candidates))
	}
	if v.ScoringVersion != RootCauseScoringVersion {
		t.Fatalf("scoring_version = %q, want %q", v.ScoringVersion, RootCauseScoringVersion)
	}
	if v.GeneratedAt == "" {
		t.Fatal("generated_at 为空")
	}
	sum := 0
	for i, c := range v.Candidates {
		if c.Rank != i+1 {
			t.Fatalf("第 %d 条的 rank = %d, want %d", i, c.Rank, i+1)
		}
		if c.Contribution < 1 {
			t.Fatalf("第 %d 条的 contribution = %d, want >= 1", i, c.Contribution)
		}
		sum += c.Contribution
		if c.Axis != v.Axis {
			t.Fatalf("第 %d 条的 axis = %q, want 与视图一致 %q", i, c.Axis, v.Axis)
		}
		if !IsRootCauseBasis(c.Basis) {
			t.Fatalf("第 %d 条的 basis = %q 不在闭集里", i, c.Basis)
		}
		fsum := 0
		for _, f := range c.Factors {
			fsum += f.Value
		}
		if fsum != c.RawScore {
			t.Fatalf("第 %d 条 Σ factors = %d != raw_score %d（T-47 无法复算）", i, fsum, c.RawScore)
		}
		if i > 0 {
			prev := v.Candidates[i-1]
			if c.RawScore > prev.RawScore {
				t.Fatalf("第 %d 条的 raw_score 比上一条高（未排序）：%d > %d", i, c.RawScore, prev.RawScore)
			}
			if c.RawScore == prev.RawScore && c.ResourceID < prev.ResourceID {
				t.Fatalf("同分时设备 id 未升序：%d < %d", c.ResourceID, prev.ResourceID)
			}
		}
	}
	if sum != v.Score {
		t.Fatalf("Σ contribution = %d != score = %d", sum, v.Score)
	}
	if v.Score < v.MaxScore && len(v.Degraded) == 0 {
		t.Fatalf("score = %d < max_score 却没有 degraded：弱诊断必须自曝原因", v.Score)
	}
}

// ---------------------------------------------------------------------------
// ① §4.5 手算 fixture：Top-5 + 贡献值之和 = 总分
// ---------------------------------------------------------------------------

func TestRootCausesWorkedExample(t *testing.T) {
	f := newRootCauseFixture(t)
	v := f.mustRootCauses(t, RootCauseMaxN)
	assertViewInvariants(t, v, RootCauseMaxN)

	if v.RetrievalMode != string(ModeMatchedTopology) {
		t.Fatalf("retrieval_mode = %q, want matched_topology（同码证据 + 邻居）", v.RetrievalMode)
	}
	if v.Axis != string(AxisFaultCode) || v.FaultCode != "server_unreachable" {
		t.Fatalf("axis/fault_code = %q/%q, want fault_code/server_unreachable", v.Axis, v.FaultCode)
	}
	if v.Score != 100 || v.MaxScore != 100 {
		t.Fatalf("score/max_score = %d/%d, want 100/100", v.Score, v.MaxScore)
	}
	if len(v.Degraded) != 0 {
		t.Fatalf("满分档不该有 degraded：%v", v.Degraded)
	}
	if v.CandidatesTotal != 4 || len(v.Candidates) != 4 {
		t.Fatalf("candidates_total/len = %d/%d, want 4/4", v.CandidatesTotal, len(v.Candidates))
	}

	// 逐格照抄 §4.5：raw 70/51/40/27 → contribution 37/27/21/15。
	wantRaw := []int{70, 51, 40, 27}
	wantContribution := []int{37, 27, 21, 15}
	wantOrder := []uint64{f.a.ID, f.b.ID, f.d.ID, f.c.ID}
	for i := range wantRaw {
		c := v.Candidates[i]
		if c.ResourceID != wantOrder[i] {
			t.Fatalf("第 %d 条设备 = %d, want %d（顺序：A B D C）", i, c.ResourceID, wantOrder[i])
		}
		if c.RawScore != wantRaw[i] {
			t.Fatalf("第 %d 条 raw_score = %d, want %d（权重表一改就打红）", i, c.RawScore, wantRaw[i])
		}
		if c.Contribution != wantContribution[i] {
			t.Fatalf("第 %d 条 contribution = %d, want %d", i, c.Contribution, wantContribution[i])
		}
	}
	if v.Candidates[0].Distance != 0 || v.Candidates[1].Distance != 1 ||
		v.Candidates[2].Distance != 2 || v.Candidates[3].Distance != 1 {
		t.Fatalf("距离 = %d/%d/%d/%d, want 0/1/2/1",
			v.Candidates[0].Distance, v.Candidates[1].Distance,
			v.Candidates[2].Distance, v.Candidates[3].Distance)
	}
	// 锚点那条的因子明细（§9.2 的响应示例）：5 个因子，Σ = 70。
	top := v.Candidates[0]
	wantFactors := map[string]int{
		FactorActiveSame: 30, FactorHistoryVolume: 18, FactorTopologyProximity: 0,
		FactorLevelMatch: 10, FactorRecency: 12,
	}
	if len(top.Factors) != len(wantFactors) {
		t.Fatalf("锚点因子数 = %d, want %d（%v）", len(top.Factors), len(wantFactors), top.Factors)
	}
	for _, got := range top.Factors {
		want, ok := wantFactors[got.ID]
		if !ok {
			t.Fatalf("出现未预期的因子 %q", got.ID)
		}
		if got.Value != want {
			t.Fatalf("因子 %q = %d, want %d", got.ID, got.Value, want)
		}
	}
	if top.Basis != BasisActiveIncident {
		t.Fatalf("锚点 basis = %q, want active_incident", top.Basis)
	}
	if len(top.Evidence) == 0 {
		t.Fatal("锚点没有出处：T-47 禁止无出处结论")
	}
}

// ---------------------------------------------------------------------------
// ② knowledge：注入 fake 端口（本期唯一真实路径）
// ---------------------------------------------------------------------------

func TestRootCausesKnowledgePortWins(t *testing.T) {
	f := newRootCauseFixture(t)
	knowledge := &fakeKnowledgePort{cands: []KnowledgeCandidate{{
		EntryCode: "K-001", Title: "核心交换机上联口光模块失效", FaultCode: "server_unreachable",
		FaultFamily: FaultFamilyUnreachable, ResourceType: "switch", Score: 80,
		Citation: "kb://K-001#s3", ResourceID: f.a.ID,
	}}}
	f.svc.dep.Knowledge = knowledge

	v := f.mustRootCauses(t, RootCauseMaxN)
	assertViewInvariants(t, v, RootCauseMaxN)

	// 这一行就能证明 knowledge 分支是活的（写死的实现跑不出这个取值）。
	if v.RetrievalMode != string(ModeKnowledge) {
		t.Fatalf("retrieval_mode = %q, want knowledge", v.RetrievalMode)
	}
	if v.Score != 100 || v.MaxScore != 100 {
		t.Fatalf("score/max_score = %d/%d, want 100/100", v.Score, v.MaxScore)
	}
	top := v.Candidates[0]
	if top.ResourceID != f.a.ID {
		t.Fatalf("第 1 条设备 = %d, want 锚点 %d", top.ResourceID, f.a.ID)
	}
	if top.Basis != BasisKnowledge {
		t.Fatalf("合并后 basis = %q, want knowledge（有知识支撑是加强项）", top.Basis)
	}
	// 25 × 80 / 100 = 20，整数；历史 raw 70 → 90。
	if top.RawScore != 90 {
		t.Fatalf("合并后 raw_score = %d, want 90（70 + 25×80/100）", top.RawScore)
	}
	if knowledge.lastQ.FaultCode != "server_unreachable" || knowledge.lastQ.FaultFamily != FaultFamilyUnreachable {
		t.Fatalf("检索意图 = %+v, want 带 code 与 family", knowledge.lastQ)
	}
	if knowledge.lastQ.ResourceType != "switch" || knowledge.lastQ.Limit != RootCauseMaxN {
		t.Fatalf("检索意图 = %+v, want resource_type=switch limit=%d", knowledge.lastQ, RootCauseMaxN)
	}
	// 同一条知识合并后不许出现两行（同一个 (设备, 码) 在 Top-5 里出现两次是
	// 最刺眼的一类 bug）。
	seen := map[uint64]int{}
	for _, c := range v.Candidates {
		seen[c.ResourceID]++
	}
	for id, n := range seen {
		if n > 1 {
			t.Fatalf("设备 %d 出现了 %d 次", id, n)
		}
	}
}

func TestRootCausesKnowledgeTypeLevelRowIsStandalone(t *testing.T) {
	// ResourceID=0 的知识条目独占一行（类型级建议与设备级候选是两种东西）。
	f := newRootCauseFixture(t)
	f.svc.dep.Knowledge = &fakeKnowledgePort{cands: []KnowledgeCandidate{{
		EntryCode: "K-002", Title: "交换机失联的通用处置：先查上联口", Score: 40,
		Citation: "kb://K-002", ResourceType: "switch",
	}}}
	v := f.mustRootCauses(t, RootCauseMaxN)
	assertViewInvariants(t, v, RootCauseMaxN)
	var standalone *RootCauseCandidate
	for i := range v.Candidates {
		if v.Candidates[i].ResourceID == 0 {
			standalone = &v.Candidates[i]
		}
	}
	if standalone == nil {
		t.Fatal("类型级知识条目没有独占一行")
	}
	if standalone.Distance != -1 {
		t.Fatalf("类型级条目 distance = %d, want -1（0 的语义是'就是这台设备'）", standalone.Distance)
	}
	if standalone.Basis != BasisKnowledge {
		t.Fatalf("basis = %q, want knowledge", standalone.Basis)
	}
}

func TestRootCausesKnowledgePortError(t *testing.T) {
	// 查不了 ≠ 没命中：不中断、mode 降级、degraded 自曝、候选仍然非空。
	f := newRootCauseFixture(t)
	f.svc.dep.Knowledge = &fakeKnowledgePort{err: errors.New("knowledge store down")}
	v := f.mustRootCauses(t, RootCauseMaxN)
	assertViewInvariants(t, v, RootCauseMaxN)
	if v.RetrievalMode == string(ModeKnowledge) {
		t.Fatal("知识端口报错时不该判成 knowledge")
	}
	if v.RetrievalMode != string(ModeMatchedTopology) {
		t.Fatalf("retrieval_mode = %q, want matched_topology（降级到下一级）", v.RetrievalMode)
	}
	if !containsString(v.Degraded, DegradedKnowledgeUnavailable) {
		t.Fatalf("degraded = %v, want 含 %q", v.Degraded, DegradedKnowledgeUnavailable)
	}
}

func TestRootCausesNilKnowledgeIsNotAnError(t *testing.T) {
	// nil 端口 = 未装配，语义上**不是故障**：degraded 不许出现 knowledge_unavailable。
	f := newRootCauseFixture(t)
	v := f.mustRootCauses(t, RootCauseMaxN)
	if containsString(v.Degraded, DegradedKnowledgeUnavailable) {
		t.Fatalf("nil 端口被记成'知识不可用'：%v（未装配与查不了必须可区分）", v.Degraded)
	}
	// 空结果（nil error）= 没有命中，也不是错误。
	f.svc.dep.Knowledge = &fakeKnowledgePort{}
	v = f.mustRootCauses(t, RootCauseMaxN)
	if containsString(v.Degraded, DegradedKnowledgeUnavailable) {
		t.Fatalf("空结果被记成'知识不可用'：%v", v.Degraded)
	}
	if v.RetrievalMode == string(ModeKnowledge) {
		t.Fatal("零命中却判成 knowledge：会把诊断抬到 100 分那一档")
	}
}

// ---------------------------------------------------------------------------
// ③ 可达性矩阵：7 个取值逐个用真实数据路径触发
// ---------------------------------------------------------------------------

// TestRetrievalModeReachabilityMatrix 逐格断言设计 §3.1.2 的矩阵。
//
// 每一档都换**一份 fixture / 一条真实数据**，不是换一个入参：
//
//	knowledge        注入 fake 知识端口（实现后置，本期唯一路径）
//	matched_topology 同码历史 + 拓扑有邻居
//	matched_local    同上但锚点 NodeID=nil（新设备未建模）
//	topology_only    无同码历史，但邻居上有别的码在响
//	template_only    无历史无邻居，模板 enabled=true
//	family_only      同上但模板 enabled=false（PATCH 停用 / DELETE 软删）
//	unclassified     模板不可用 **且** 存量行 fault_family=''
func TestRetrievalModeReachabilityMatrix(t *testing.T) {
	cases := []struct {
		mode  RetrievalMode
		build func(t *testing.T) *rootCauseFixture
	}{
		{
			mode: ModeKnowledge,
			build: func(t *testing.T) *rootCauseFixture {
				f := newRootCauseFixture(t)
				f.svc.dep.Knowledge = &fakeKnowledgePort{cands: []KnowledgeCandidate{{
					EntryCode: "K-001", Title: "光模块失效", FaultCode: "server_unreachable",
					Score: 60, ResourceID: f.a.ID,
				}}}
				return f
			},
		},
		{
			mode: ModeMatchedTopology,
			build: func(t *testing.T) *rootCauseFixture {
				return newRootCauseFixture(t)
			},
		},
		{
			mode: ModeMatchedLocal,
			build: func(t *testing.T) *rootCauseFixture {
				f := newRootCauseFixture(t)
				// 锚点没有拓扑节点（新设备还没建模）→ 拓扑不可用，但同码历史还在。
				f.a.NodeID = nil
				return f
			},
		},
		{
			mode: ModeTopologyOnly,
			build: func(t *testing.T) *rootCauseFixture {
				f := newRootCauseFixture(t)
				f.alerts.faultHistory = nil
				// 邻居 B 上的活跃告警换一个码：同轴未命中，但"邻居在响"成立。
				f.alerts.activeBriefs = []ActiveIncidentBrief{{
					ID: 9100, ResourceID: f.b.ID, Rule: "mechops_camera_offline",
					LevelCode: mechops.LevelP2, Status: "open", FaultFamily: FaultFamilyUnreachable,
					Title: "摄像机离线", FirstFiredAt: time.Now().Add(-30 * time.Minute),
				}}
				return f
			},
		},
		{
			mode: ModeTemplateOnly,
			build: func(t *testing.T) *rootCauseFixture {
				f := newRootCauseFixture(t)
				f.alerts.faultHistory = nil
				f.alerts.activeBriefs = nil
				f.a.NodeID = nil // 无邻居
				return f
			},
		},
		{
			mode: ModeFamilyOnly,
			build: func(t *testing.T) *rootCauseFixture {
				f := newRootCauseFixture(t)
				f.alerts.faultHistory = nil
				f.alerts.activeBriefs = nil
				f.a.NodeID = nil
				// 证据①：PATCH /rule-templates/{id} enabled=false。
				f.templates.disable("server_unreachable")
				return f
			},
		},
		{
			mode: ModeFamilyOnly,
			build: func(t *testing.T) *rootCauseFixture {
				f := newRootCauseFixture(t)
				f.alerts.faultHistory = nil
				f.alerts.activeBriefs = nil
				f.a.NodeID = nil
				// 证据②：DELETE /rule-templates/{id} 软删。
				f.templates.remove("server_unreachable")
				return f
			},
		},
		{
			mode: ModeUnclassified,
			build: func(t *testing.T) *rootCauseFixture {
				f := newRootCauseFixture(t)
				f.alerts.faultHistory = nil
				f.alerts.activeBriefs = nil
				f.a.NodeID = nil
				f.templates.disable("server_unreachable")
				// 存量行：T-18 降级版**没有**回填 fault_family（只回填了 fa_id）。
				f.alerts.byID[f.incidentID].FaultFamily = ""
				return f
			},
		},
	}

	seen := map[RetrievalMode]bool{}
	for _, tc := range cases {
		t.Run(string(tc.mode)+"/"+t.Name(), func(t *testing.T) {
			f := tc.build(t)
			v := f.mustRootCauses(t, RootCauseMaxN)
			assertViewInvariants(t, v, RootCauseMaxN)
			if v.RetrievalMode != string(tc.mode) {
				t.Fatalf("retrieval_mode = %q, want %q（degraded=%v）", v.RetrievalMode, tc.mode, v.Degraded)
			}
			if v.Score != RootCauseBudgetOf(tc.mode) {
				t.Fatalf("score = %d, want %d（预算表按档给分）", v.Score, RootCauseBudgetOf(tc.mode))
			}
			seen[tc.mode] = true
		})
	}
	for _, mode := range AllRetrievalModes() {
		if !seen[mode] {
			t.Fatalf("mode %q 没有任何一条真实路径触发（矩阵里漏了一格）", mode)
		}
	}
}

func TestRetrievalModeUnclassifiedUsesWitnessCandidate(t *testing.T) {
	f := newRootCauseFixture(t)
	f.alerts.faultHistory = nil
	f.alerts.activeBriefs = nil
	f.a.NodeID = nil
	f.templates.disable("server_unreachable")
	f.alerts.byID[f.incidentID].FaultFamily = ""

	v := f.mustRootCauses(t, RootCauseMaxN)
	assertViewInvariants(t, v, RootCauseMaxN)
	if v.RetrievalMode != string(ModeUnclassified) {
		t.Fatalf("retrieval_mode = %q, want unclassified", v.RetrievalMode)
	}
	if len(v.Candidates) != 1 {
		t.Fatalf("候选 %d 条, want 1（这一档只有自证候选）", len(v.Candidates))
	}
	c := v.Candidates[0]
	if c.Basis != BasisIncidentOnly {
		t.Fatalf("basis = %q, want incident_only", c.Basis)
	}
	if c.RawScore != 0 {
		t.Fatalf("raw_score = %d, want 0（不主张任何因果，所以没有正向证据）", c.RawScore)
	}
	if c.Contribution != v.Score {
		t.Fatalf("contribution = %d, want 全部预算 %d", c.Contribution, v.Score)
	}
	if c.ResourceID != f.a.ID || c.Distance != 0 {
		t.Fatalf("自证候选必须锚在锚点设备上：resource=%d distance=%d", c.ResourceID, c.Distance)
	}
	if len(c.Evidence) != 1 || c.Evidence[0].IncidentID != f.incidentID {
		t.Fatalf("自证候选的出处必须只有这条告警本身：%+v", c.Evidence)
	}
	// 四个标记同时生效，缺一不可（防止兜底被当成有依据的结论）。
	if v.Score != 10 || v.MaxScore != 100 {
		t.Fatalf("score/max_score = %d/%d, want 10/100", v.Score, v.MaxScore)
	}
	for _, want := range []string{DegradedNoHistory, DegradedTopology, DegradedTemplateUnavailable, DegradedFamilyUnclassified} {
		if !containsString(v.Degraded, want) {
			t.Fatalf("degraded = %v, want 含 %q", v.Degraded, want)
		}
	}
	// 兜底候选禁止带历史出处（机读约束在 use case 里 panic，这里断言它没带）。
	for _, e := range c.Evidence {
		switch e.Kind {
		case BasisActiveIncident, BasisFaultHistory, BasisTopologyNeighbour:
			t.Fatalf("自证候选带了历史出处 %q", e.Kind)
		}
	}
}

// TestRetrievalModeMatrixStructuralCells 断言矩阵里那两个 ✗ 格。
//
// axis=fault_family（症状锚点）时，`template_only` 与 `unclassified` 在结构上
// 不可能出现：症状本来就没有码（模板无从查），而 T-18 保证症状行的
// fault_family 非空（族的非空是聚合的立足点）。
func TestRetrievalModeMatrixStructuralCells(t *testing.T) {
	f := newRootCauseFixture(t)
	// 把锚点换成一条症状行（scope_type='fa'），证据设备 = A、B。
	symptomID := uint64(7001)
	f.alerts.byID[symptomID] = &IncidentRow{
		ID: symptomID, Rule: "mechops_symptom", RuleName: "功能体症状", Severity: "major",
		Status: "open", ScopeType: SymptomScopeTypeFA, FaultFamily: FaultFamilyUnreachable,
		Title:      "隧道A · 通信中断",
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"%s"}`, f.a.ID, mechops.LevelP2),
	}
	f.symptoms.bySymptom = map[uint64][]EvidenceRow{
		symptomID: {{IncidentID: 8001, ResourceID: f.a.ID}, {IncidentID: 8002, ResourceID: f.b.ID}},
	}
	// 无同轴历史、无活跃告警、锚点无拓扑节点 → 只剩"族"这一层可用。
	f.alerts.faultHistory = nil
	f.alerts.activeBriefs = nil
	f.a.NodeID = nil

	view, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, symptomID, RootCauseMaxN, 2)
	if err != nil {
		t.Fatalf("RootCauses（症状锚点）: %v", err)
	}
	assertViewInvariants(t, view, RootCauseMaxN)

	if view.Axis != string(AxisFaultFamily) {
		t.Fatalf("axis = %q, want fault_family（症状锚点只能按族匹配）", view.Axis)
	}
	if view.FaultCode != "" {
		t.Fatalf("fault_code = %q, want 空串（症状行不是一个故障码）", view.FaultCode)
	}
	if view.RetrievalMode == string(ModeTemplateOnly) {
		t.Fatal("族轴下出现了 template_only：那一级根本不存在 code（矩阵里的 ✗ 格）")
	}
	if view.RetrievalMode == string(ModeUnclassified) {
		t.Fatal("族轴且族非空时出现了 unclassified：族为空才是它的触发条件（矩阵里的 ✗ 格）")
	}
	if view.RetrievalMode != string(ModeFamilyOnly) {
		t.Fatalf("retrieval_mode = %q, want family_only", view.RetrievalMode)
	}
	if f.symptoms.lastLimit != RootCauseMaxEvidence {
		t.Fatalf("证据上限 = %d, want %d", f.symptoms.lastLimit, RootCauseMaxEvidence)
	}
}

// TestRootCausesSymptomAnchorUsesCentrality 钉住第七个因子（evidence_centrality）
// 的**可达性**：它在码轴下不产生，只在症状锚点（族轴）下出现。
//
// 为什么单独一条：一个"永远不会出现"的因子会让"七因子都实现了"变成一句口号，
// 而 T-47 复算时会发现响应里根本没有这一项。
func TestRootCausesSymptomAnchorUsesCentrality(t *testing.T) {
	f := newRootCauseFixture(t)
	symptomID := uint64(7002)
	f.alerts.byID[symptomID] = &IncidentRow{
		ID: symptomID, Rule: "mechops_symptom", RuleName: "功能体症状", Severity: "major",
		Status: "open", ScopeType: SymptomScopeTypeFA, FaultFamily: FaultFamilyUnreachable,
		Title:      "隧道A · 通信中断",
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"%s"}`, f.a.ID, mechops.LevelP2),
	}
	// 证据设备 = A（锚点，d=0）、B（d=1）、C（d=1）、D（d=2）。
	f.symptoms.bySymptom = map[uint64][]EvidenceRow{
		symptomID: {
			{IncidentID: 8101, ResourceID: f.a.ID},
			{IncidentID: 8102, ResourceID: f.b.ID},
			{IncidentID: 8103, ResourceID: f.c.ID},
			{IncidentID: 8104, ResourceID: f.d.ID},
		},
	}
	// 四台设备上都有同族历史 → 都有候选，于是中心度才有区分力。
	f.alerts.faultHistory = []FaultHistoryRow{
		{ResourceID: f.a.ID, RuleKey: "mechops_server_unreachable", FaultFamily: FaultFamilyUnreachable, Total: 1},
		{ResourceID: f.b.ID, RuleKey: "mechops_server_unreachable", FaultFamily: FaultFamilyUnreachable, Total: 1},
		{ResourceID: f.c.ID, RuleKey: "mechops_vms_comm_lost", FaultFamily: FaultFamilyUnreachable, Total: 1},
		{ResourceID: f.d.ID, RuleKey: "mechops_camera_offline", FaultFamily: FaultFamilyUnreachable, Total: 1},
	}
	f.alerts.activeBriefs = nil

	view, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, symptomID, RootCauseMaxN, 2)
	if err != nil {
		t.Fatalf("RootCauses: %v", err)
	}
	assertViewInvariants(t, view, RootCauseMaxN)
	if view.Axis != string(AxisFaultFamily) {
		t.Fatalf("axis = %q, want fault_family", view.Axis)
	}
	if len(view.Candidates) != 4 {
		t.Fatalf("候选 %d 条, want 4", len(view.Candidates))
	}
	// 代理口径：入链数 = 比自己更远的证据设备台数；分值 = min(24, 8×⌊入链/2⌋)。
	//   A(d=0) 有 3 台更远 → 8*(3/2) = 8
	//   B/C(d=1) 各有 1 台更远 → 8*(1/2) = 0（因子仍然产出，值是真实的 0）
	//   D(d=2) 没有更远的 → 不产生该因子
	wantCentrality := map[uint64]struct {
		value int
		has   bool
	}{
		f.a.ID: {8, true},
		f.b.ID: {0, true},
		f.c.ID: {0, true},
		f.d.ID: {0, false},
	}
	for _, c := range view.Candidates {
		want, ok := wantCentrality[c.ResourceID]
		if !ok {
			t.Fatalf("出现了未预期的候选设备 %d", c.ResourceID)
		}
		var value int
		var has bool
		for _, factor := range c.Factors {
			if factor.ID == FactorEvidenceCentrality {
				value, has = factor.Value, true
			}
		}
		if has != want.has {
			t.Fatalf("设备 %d（distance %d）的 centrality 存在性 = %v, want %v（%v）",
				c.ResourceID, c.Distance, has, want.has, c.Factors)
		}
		if value != want.value {
			t.Fatalf("设备 %d 的中心度 = %d, want %d", c.ResourceID, value, want.value)
		}
	}
	if view.RetrievalMode != string(ModeMatchedTopology) {
		t.Fatalf("retrieval_mode = %q, want matched_topology", view.RetrievalMode)
	}
	// 码轴下不许出现这个因子（入链对"同一个码"没有区分力）。
	codeView := newRootCauseFixture(t).mustRootCauses(t, RootCauseMaxN)
	for _, factor := range codeView.Candidates[0].Factors {
		if factor.ID == FactorEvidenceCentrality {
			t.Fatal("码轴下出现了 evidence_centrality（它只属于症状锚点）")
		}
	}
}

func TestRetrievalModeClosedSetOnResponse(t *testing.T) {
	for _, mutate := range []func(f *rootCauseFixture){
		func(f *rootCauseFixture) {},
		func(f *rootCauseFixture) {
			f.svc.dep.Knowledge = &fakeKnowledgePort{cands: []KnowledgeCandidate{{Score: 50, Title: "x"}}}
		},
		func(f *rootCauseFixture) { f.a.NodeID = nil },
	} {
		f := newRootCauseFixture(t)
		mutate(f)
		v := f.mustRootCauses(t, RootCauseMaxN)
		if !IsRetrievalMode(RetrievalMode(v.RetrievalMode)) {
			t.Fatalf("retrieval_mode = %q 不在闭集里", v.RetrievalMode)
		}
	}
}

// ---------------------------------------------------------------------------
// ④ 截断、limit 与存储故障的边界
// ---------------------------------------------------------------------------

func TestRootCausesTruncatesButReportsTotal(t *testing.T) {
	f := newRootCauseFixture(t)
	// 再塞 6 台邻居进来，凑出 10 条候选。
	for i := 0; i < 6; i++ {
		res := f.resources.add(&mechops.Resource{
			ResourceCode: fmt.Sprintf("EXTRA-%02d", i), Name: "附加设备", ResourceType: "camera",
			SectionCode: "S01", SiteCode: "SITE-1", Dom: "dom:1",
		}, "")
		f.topology.nodes[100] = append(f.topology.nodes[100], ImpactNode{
			NodeID: uint64(200 + i), ResourceID: res.ID, Distance: 3,
		})
		f.alerts.faultHistory = append(f.alerts.faultHistory, FaultHistoryRow{
			ResourceID: res.ID, RuleKey: "mechops_server_unreachable",
			FaultFamily: FaultFamilyUnreachable, Total: 1,
		})
	}
	v := f.mustRootCauses(t, RootCauseMaxN)
	assertViewInvariants(t, v, RootCauseMaxN)
	if len(v.Candidates) != RootCauseMaxN {
		t.Fatalf("候选 %d 条, want %d", len(v.Candidates), RootCauseMaxN)
	}
	if v.CandidatesTotal != 10 {
		t.Fatalf("candidates_total = %d, want 10（截断必须如实披露）", v.CandidatesTotal)
	}
	// 先截断再分配：Σ 仍然等于 score（先分配后截断会少掉被砍那几行的份额）。
	if v.Score != 100 {
		t.Fatalf("score = %d, want 100", v.Score)
	}
}

func TestRootCausesRespectsSmallerLimit(t *testing.T) {
	f := newRootCauseFixture(t)
	v := f.mustRootCauses(t, 2)
	assertViewInvariants(t, v, 2)
	if len(v.Candidates) != 2 {
		t.Fatalf("候选 %d 条, want 2", len(v.Candidates))
	}
	if v.CandidatesTotal != 4 {
		t.Fatalf("candidates_total = %d, want 4", v.CandidatesTotal)
	}
}

func TestRootCausesRejectsLimitAboveMaxN(t *testing.T) {
	f := newRootCauseFixture(t)
	_, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, f.incidentID, RootCauseMaxN+1, 2)
	if err == nil {
		t.Fatal("limit > RootCauseMaxN 必须报错（不静默截到 5）")
	}
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid（→ 400）", err)
	}
	if _, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, 0, RootCauseMaxN, 2); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("incident_id=0 的 err = %v, want ErrInvalid", err)
	}
}

func TestRootCausesAnchorWithoutResourceIsForbidden(t *testing.T) {
	f := newRootCauseFixture(t)
	// labels 里没有 resource_id：定位不到设备 → 403（不兜底）。
	f.alerts.byID[f.incidentID].LabelsJSON = "{}"
	_, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, f.incidentID, RootCauseMaxN, 2)
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden（没有设备就没有拓扑起点）", err)
	}
}

func TestRootCausesCrossDomainIsForbidden(t *testing.T) {
	f := newRootCauseFixture(t)
	_, err := f.svc.RootCauses(context.Background(),
		Scope{UserID: 7, Domains: []string{"dom:2"}}, f.incidentID, RootCauseMaxN, 2)
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("跨域 err = %v, want ErrForbidden", err)
	}
}

func TestRootCausesSurfacesStoreFailures(t *testing.T) {
	// 存储故障必须往上抛，不能静默变成"一条证据都没有、所以是 family_only"——
	// 那会把一次数据库抖动伪装成"我们没有依据"。
	f := newRootCauseFixture(t)
	f.alerts.historyErr = errors.New("history down")
	if _, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, f.incidentID, RootCauseMaxN, 2); err == nil {
		t.Fatal("历史查询失败必须报错")
	}
	f = newRootCauseFixture(t)
	f.alerts.activeErr = errors.New("active down")
	if _, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, f.incidentID, RootCauseMaxN, 2); err == nil {
		t.Fatal("活跃告警查询失败必须报错")
	}
}

func TestRootCausesTopologyFailureDegrades(t *testing.T) {
	// 拓扑失败 → 降级（不中断）+ degraded 里出现原因（AGENTS：不得静默丢弃错误）。
	f := newRootCauseFixture(t)
	f.topology.err = errors.New("graph unavailable")
	v := f.mustRootCauses(t, RootCauseMaxN)
	assertViewInvariants(t, v, RootCauseMaxN)
	if v.RetrievalMode != string(ModeMatchedLocal) {
		t.Fatalf("retrieval_mode = %q, want matched_local", v.RetrievalMode)
	}
	if !containsString(v.Degraded, DegradedTopology) {
		t.Fatalf("degraded = %v, want 含 %q", v.Degraded, DegradedTopology)
	}
	if v.Score != RootCauseBudgetOf(ModeMatchedLocal) {
		t.Fatalf("score = %d, want %d", v.Score, RootCauseBudgetOf(ModeMatchedLocal))
	}
}

func TestRootCausesSymptomEvidenceFailureDegrades(t *testing.T) {
	f := newRootCauseFixture(t)
	f.alerts.byID[f.incidentID].ScopeType = SymptomScopeTypeFA
	f.alerts.byID[f.incidentID].FaultFamily = FaultFamilyUnreachable
	f.symptoms.err = fmt.Errorf("%w: not wired", errs.ErrNotWiredYet)
	v := f.mustRootCauses(t, RootCauseMaxN)
	assertViewInvariants(t, v, RootCauseMaxN)
	if !containsString(v.Degraded, DegradedSymptomEvidenceUnavailable) {
		t.Fatalf("degraded = %v, want 含 %q", v.Degraded, DegradedSymptomEvidenceUnavailable)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 影响面下钻：四处新增字段生效，且聚合口径未变
// ---------------------------------------------------------------------------

// impactResourceRepo 让 total 与返回行数脱钩，用来钉住 Truncated。
type impactResourceRepo struct {
	ResourceRepo
	rows  []*mechops.Resource
	total int64
}

func (f *impactResourceRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	for _, r := range f.rows {
		if r.ID == id {
			return r, nil
		}
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

func (f *impactResourceRepo) ListResources(_ context.Context, _ ResourceQuery) ([]*mechops.Resource, int64, error) {
	return f.rows, f.total, nil
}

func TestDiagnosisImpactCarriesDrilldownFields(t *testing.T) {
	resources := &impactResourceRepo{
		rows: []*mechops.Resource{
			{ID: 3101, ResourceCode: "CAM-1", ResourceType: "camera", SiteCode: "SITE-1", SectionCode: "S01", Dom: "dom:1"},
			{ID: 3102, ResourceCode: "CAM-2", ResourceType: "camera", SiteCode: "SITE-1", SectionCode: "S01", Dom: "dom:1"},
		},
		total: 1200, // 分页只给了 2 行 → Truncated 必须为 true
	}
	alerts := newFakeAlertRepo()
	alerts.activeBriefs = []ActiveIncidentBrief{
		{ID: 9001, ResourceID: 3101, Rule: "mechops_camera_offline", LevelCode: mechops.LevelP2,
			Status: "open", FaultFamily: FaultFamilyUnreachable, Title: "CAM-1 离线",
			FirstFiredAt: time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)},
		{ID: 9002, ResourceID: 3102, Rule: "mechops_symptom", LevelCode: mechops.LevelP3,
			Status: "open", Title: "症状行不该作为设备级告警出现"},
	}
	fa := newFakeFaRepo()
	enabled := &mechops.FunctionalAsset{ID: 1, FaCode: "FA-1", Enabled: true}
	if err := fa.CreateFA(context.Background(), enabled); err != nil {
		t.Fatalf("CreateFA: %v", err)
	}
	if err := fa.AddMember(context.Background(), &mechops.FaMember{FaID: 1, ResourceID: 3101}); err != nil {
		t.Fatalf("AddMember: %v", err)
	}
	svc := newService(Options{Resources: resources, Alerts: alerts, FA: fa})

	view, err := svc.DiagnosisImpact(context.Background(), Scope{IsSuperuser: true}, "S01", "", nil)
	if err != nil {
		t.Fatalf("DiagnosisImpact: %v", err)
	}
	// 聚合口径未变：两行都受影响（没有锚点时不过滤）。
	if len(view.AffectedResources) != 2 || view.Summary["camera"] != 2 {
		t.Fatalf("affected/summary = %d/%v, want 2/{camera:2}", len(view.AffectedResources), view.Summary)
	}
	// 无拓扑过滤 → Total 是 ListResources 的总数（**不是**本页行数）。这里
	// DB 里有 1200 行、只拉回 2 行，所以 total 必须是 1200 而不是 2。
	if view.Total == nil || *view.Total != 1200 {
		t.Fatalf("total = %v, want 1200（总数，不是本页条数；ptr 为 nil 表示不可知）", view.Total)
	}
	if !view.Truncated {
		t.Fatal("truncated = false：DB 里 1200 行只给了 2 行，必须如实披露")
	}
	if len(view.AffectedFAIDs) != 1 || view.AffectedFAIDs[0] != 1 {
		t.Fatalf("affected_fa_ids = %v, want [1]（一跳下钻到症状列表）", view.AffectedFAIDs)
	}
	if len(view.ActiveIncidents) != 2 {
		t.Fatalf("active_incidents = %d 条, want 2", len(view.ActiveIncidents))
	}
	if view.ActiveIncidents[0].FaultCode != "camera_offline" {
		t.Fatalf("fault_code = %q, want camera_offline（归一后的规则码）", view.ActiveIncidents[0].FaultCode)
	}
	if view.ActiveIncidents[0].FirstFiredAt != "2026-12-13T09:00:00+08:00" &&
		view.ActiveIncidents[0].FirstFiredAt == "" {
		t.Fatal("active_incidents 缺 first_fired_at")
	}
	if view.ActiveTruncated {
		t.Fatal("active_truncated = true：只有 2 条，不该报截断")
	}
}

func TestDiagnosisImpactFAUnwiredIsEmptyNotError(t *testing.T) {
	// FaRepo 未装配 → affected_fa_ids 是空数组而不是错误（与 Options.FA 的既有
	// nil 语义一致：FA 用例报未装配，台账路径照常工作）。
	resources := &impactResourceRepo{rows: []*mechops.Resource{
		{ID: 3101, ResourceCode: "CAM-1", ResourceType: "camera", Dom: "dom:1"},
	}, total: 1}
	svc := newService(Options{Resources: resources, Alerts: newFakeAlertRepo()})
	view, err := svc.DiagnosisImpact(context.Background(), Scope{IsSuperuser: true}, "S01", "", nil)
	if err != nil {
		t.Fatalf("DiagnosisImpact: %v", err)
	}
	if view.AffectedFAIDs == nil {
		t.Fatal("affected_fa_ids 是 nil：JSON 会变成 null，前端要的是空数组")
	}
	if len(view.AffectedFAIDs) != 0 {
		t.Fatalf("affected_fa_ids = %v, want 空数组", view.AffectedFAIDs)
	}
	if view.ActiveIncidents == nil {
		t.Fatal("active_incidents 是 nil：JSON 会变成 null")
	}
}

// ---------------------------------------------------------------------------
// ⑥ P2 回归：Total 的三态（QA 实测 250 台同工区 → 200/truncated/total=200 自相矛盾）
// ---------------------------------------------------------------------------

// TestDiagnosisImpactTotalHasThreeStates 钉住 Total 的唯一含义。
//
// 反例（本次修掉的）：250 台同工区设备 → `affected_resources=200`、
// `truncated=true`、`total=200`。既然截断了，总数不可能正好等于页大小；两个
// 字段互相打脸，而前端渲染"影响 200 台"是一次静默低报。
func TestDiagnosisImpactTotalHasThreeStates(t *testing.T) {
	// 000：无拓扑过滤（section 列表）。DB 里 250 行，拉回 200 行。
	t.Run("无拓扑过滤", func(t *testing.T) {
		rows := make([]*mechops.Resource, 0, 200)
		for i := 0; i < 200; i++ {
			rows = append(rows, &mechops.Resource{
				ID: uint64(4000 + i), ResourceCode: fmt.Sprintf("CAM-%03d", i),
				ResourceType: "camera", SiteCode: "SITE-1", SectionCode: "S01", Dom: "dom:1",
			})
		}
		svc := newService(Options{
			Resources: &impactResourceRepo{rows: rows, total: 250},
			Alerts:    newFakeAlertRepo(),
		})
		view, err := svc.DiagnosisImpact(context.Background(), Scope{IsSuperuser: true}, "S01", "", nil)
		if err != nil {
			t.Fatalf("DiagnosisImpact: %v", err)
		}
		if len(view.AffectedResources) != 200 {
			t.Fatalf("affected = %d, want 200（拉取上限）", len(view.AffectedResources))
		}
		if view.Total == nil || *view.Total != 250 {
			t.Fatalf("total = %v, want 250（不受页面条数影响）", view.Total)
		}
		if !view.Truncated {
			t.Fatal("truncated = false：DB 250 行只拉回 200 行")
		}
	})

	// 001：有拓扑过滤、拉取未撞上限 → 全量都看过，过滤后就是真总数。
	t.Run("有拓扑过滤未截断", func(t *testing.T) {
		anchor := &mechops.Resource{ID: 5000, ResourceCode: "SW-5000", ResourceType: "switch",
			SiteCode: "SITE-1", SectionCode: "S01", Dom: "dom:1", NodeID: uint64Ptr(900)}
		other := &mechops.Resource{ID: 5001, ResourceCode: "CAM-5001", ResourceType: "camera",
			SiteCode: "SITE-1", SectionCode: "S01", Dom: "dom:1", NodeID: uint64Ptr(901)}
		far := &mechops.Resource{ID: 5002, ResourceCode: "CAM-5002", ResourceType: "camera",
			SiteCode: "SITE-1", SectionCode: "S01", Dom: "dom:1", NodeID: uint64Ptr(902)}
		svc := newService(Options{
			Resources: &impactResourceRepo{rows: []*mechops.Resource{anchor, other, far}, total: 3},
			Alerts:    newFakeAlertRepo(),
			Topology: &fakeTopologyPort{nodes: map[uint64][]ImpactNode{900: {
				{NodeID: 900, ResourceID: 5000, Distance: 0},
				{NodeID: 901, ResourceID: 5001, Distance: 1},
				{NodeID: 902, ResourceID: 5002, Distance: 2},
			}}},
		})
		view, err := svc.DiagnosisImpact(context.Background(), Scope{IsSuperuser: true}, "S01", "", uint64Ptr(5000))
		if err != nil {
			t.Fatalf("DiagnosisImpact: %v", err)
		}
		if len(view.AffectedResources) != 2 {
			t.Fatalf("affected = %d, want 2（锚点不算受害面）", len(view.AffectedResources))
		}
		if view.Total == nil || *view.Total != 2 {
			t.Fatalf("total = %v, want 2（全量都看过，过滤后即总数）", view.Total)
		}
		if view.Truncated {
			t.Fatal("truncated = true：只拉了 3 行，没撞上限")
		}
	})

	// 002：有拓扑过滤、撞了上限 → 过滤后的总数**不可知**，必须给 nil。
	t.Run("有拓扑过滤且截断", func(t *testing.T) {
		rows := make([]*mechops.Resource, 0, 200)
		for i := 0; i < 200; i++ {
			rows = append(rows, &mechops.Resource{
				ID: uint64(6000 + i), ResourceCode: fmt.Sprintf("CAM-%03d", i),
				ResourceType: "camera", SiteCode: "SITE-1", SectionCode: "S01", Dom: "dom:1",
				NodeID: uint64Ptr(uint64(1000 + i)),
			})
		}
		nodes := make([]ImpactNode, 0, 200)
		for i := 0; i < 200; i++ {
			nodes = append(nodes, ImpactNode{NodeID: uint64(1000 + i), ResourceID: uint64(6000 + i), Distance: i})
		}
		svc := newService(Options{
			Resources: &impactResourceRepo{rows: rows, total: 250},
			Alerts:    newFakeAlertRepo(),
			Topology:  &fakeTopologyPort{nodes: map[uint64][]ImpactNode{1000: nodes}},
		})
		view, err := svc.DiagnosisImpact(context.Background(), Scope{IsSuperuser: true}, "S01", "", uint64Ptr(6000))
		if err != nil {
			t.Fatalf("DiagnosisImpact: %v", err)
		}
		if view.Total != nil {
			t.Fatalf("total = %d, want nil：过滤在'不完整的那 200 行'上做的，"+
				"到底多少台能通过过滤不可知（给 199 就是拿本页条数冒充总数）", *view.Total)
		}
		if !view.Truncated {
			t.Fatal("truncated = false：DB 250 行只拉回 200 行")
		}
		// 截断时 summary / affected_fa_ids / active_incidents 都是**下界**：
		// 它们由那 200 行派生，本用例只断言它们确实来自这 200 行（口径提醒已
		// 写进字段注释，消费方规则写在 handler_alert_order.go）。
		if view.Summary["camera"] != 199 {
			t.Fatalf("summary = %v, want {camera:199}（锚点被排除，且只是下界）", view.Summary)
		}
	})
}

// TestRootCausesSymptomZeroNeighboursIsMatchedLocal 是 P3 的回归用例。
//
// 反例（本次修掉的）：判据写成 `len(devices) > 1`。症状锚点的证据设备在进
// 拓扑块**之前**就已经装进 devices 了，所以"零邻居"也会判成 matched_topology，
// 预算从 80 抬到 100 —— 分数虚高，而且恰好在最需要区分"有没有拓扑依据"的那个
// 场景里失效。
func TestRootCausesSymptomZeroNeighboursIsMatchedLocal(t *testing.T) {
	f := newRootCauseFixture(t)
	symptomID := uint64(7003)
	f.alerts.byID[symptomID] = &IncidentRow{
		ID: symptomID, Rule: "mechops_symptom", RuleName: "功能体症状", Severity: "major",
		Status: "open", ScopeType: SymptomScopeTypeFA, FaultFamily: FaultFamilyUnreachable,
		Title:      "隧道A · 通信中断",
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"%s"}`, f.a.ID, mechops.LevelP2),
	}
	// 症状证据 = A、B（两台设备在**进拓扑之前**就在 devices 里了）。
	f.symptoms.bySymptom = map[uint64][]EvidenceRow{
		symptomID: {{IncidentID: 8201, ResourceID: f.a.ID}, {IncidentID: 8202, ResourceID: f.b.ID}},
	}
	// 两台设备上都有同族历史 → 同轴证据成立，只差"有没有拓扑依据"。
	f.alerts.faultHistory = []FaultHistoryRow{
		{ResourceID: f.a.ID, RuleKey: "mechops_server_unreachable", FaultFamily: FaultFamilyUnreachable, Total: 1},
		{ResourceID: f.b.ID, RuleKey: "mechops_server_unreachable", FaultFamily: FaultFamilyUnreachable, Total: 1},
	}
	f.alerts.activeBriefs = nil
	// 拓扑图里**只有锚点自己的节点**：零邻居。
	f.topology.nodes[100] = []ImpactNode{{NodeID: 100, ResourceID: f.a.ID, Distance: 0}}

	view, err := f.svc.RootCauses(context.Background(), Scope{IsSuperuser: true}, symptomID, RootCauseMaxN, 2)
	if err != nil {
		t.Fatalf("RootCauses: %v", err)
	}
	assertViewInvariants(t, view, RootCauseMaxN)
	if view.RetrievalMode != string(ModeMatchedLocal) {
		t.Fatalf("retrieval_mode = %q, want matched_local（零邻居不许算'拓扑可用'）", view.RetrievalMode)
	}
	if view.Score != 80 {
		t.Fatalf("score = %d, want 80（matched_local 的预算；100 说明档位被抬高了）", view.Score)
	}
	if !containsString(view.Degraded, DegradedTopology) {
		t.Fatalf("degraded = %v, want 含 %q（零邻居必须自曝）", view.Degraded, DegradedTopology)
	}
	if len(view.Candidates) != 2 {
		t.Fatalf("候选 %d 条, want 2", len(view.Candidates))
	}
	// 分配算法在 80 档上同样成立（P3 改了档位，Σ 必须跟着重算）。
	sum := 0
	for _, c := range view.Candidates {
		sum += c.Contribution
	}
	if sum != 80 {
		t.Fatalf("Σ contribution = %d, want 80", sum)
	}
	// 证据设备不在拓扑图上 → 距离未知（-1），**不拿 0 冒充"就是这台设备"**，
	// 也不许靠 distance==0 白拿 level_match 的 10 分。
	for _, c := range view.Candidates {
		if c.ResourceID == f.a.ID {
			// 锚点自己也在拓扑图上（节点 100），距离 0 是它的真实读数。
			if c.Distance != 0 {
				t.Fatalf("锚点距离 = %d, want 0", c.Distance)
			}
			continue
		}
		if c.Distance != -1 {
			t.Fatalf("设备 %d 的距离 = %d, want -1（不在拓扑集合里）", c.ResourceID, c.Distance)
		}
		for _, factor := range c.Factors {
			if factor.ID == FactorTopologyProximity {
				t.Fatalf("设备 %d 有拓扑邻近因子（它不在拓扑图上）", c.ResourceID)
			}
			if factor.ID == FactorLevelMatch && factor.Value != 0 {
				t.Fatalf("设备 %d 白拿了 level_match=%d（族轴/非锚点都不该有这项分）",
					c.ResourceID, factor.Value)
			}
		}
	}
}
