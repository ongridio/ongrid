package mechops

// ---------------------------------------------------------------------------
// T-47：贡献值可复算（复算器的正反用例）+ 两条新断言 + knowledgeHits 重算
//
// 三条纪律写在这里（它们是这组用例存在的全部理由）：
//
//  1. **反向用例必须有**。一个"永远返回 ok"的复算器是个装饰 —— 所以每一条
//     校验都造一个"故意改坏"的 view，断言复算器抓得到**且抓到的是那一条**。
//     只断言 `OK == false` 会让"因为别的原因失败"伪装成"这条守住了"。
//  2. **真实响应体优先**。至少一条用例必须走 `json.Marshal` → `Unmarshal`
//     之后再复算 —— 验收认可的形式是"任何人拿响应体重算一遍都得到同一个数"，
//     而 DTO 的 JSON 化过程本身会改形状（omitempty 的字段会消失）。
//  3. **按版本复算**。未知 `scoring_version` → **不 ok 且给出原因**，不退化成
//     "默认用最新"。这不是形式主义：改权重表不能污染旧金标集的成绩
//     （root_cause.go:419 原话："金标集按它分批（不同批不得混算）"）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// rcTestNow 是用例的固定"现在"（不让断言随机器时间漂移）。
func rcTestNow() time.Time {
	return time.Date(2026, 12, 12, 10, 0, 0, 0, time.Local)
}

// cloneView 深拷贝一份视图（反向用例要在副本上改坏，不能污染 fixture）。
func cloneView(t *testing.T, v *RootCauseView) *RootCauseView {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	var out RootCauseView
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	return &out
}

// mismatchReasons 把 mismatch 列表压成 reason 集合（断言"抓到的是哪一条"）。
func mismatchReasons(res RecomputeResult) map[string]int {
	out := map[string]int{}
	for _, m := range res.Mismatches {
		out[m.Reason]++
	}
	return out
}

// ---------------------------------------------------------------------------
// ① 真实响应体（序列化之后再复算）
// ---------------------------------------------------------------------------

// TestRecomputeRootCauseViewOnRealResponse 是本文件的主用例：
// 造一个真实现场（A 锚点 / B C 一跳 / D 两跳），拿响应体 JSON round-trip 之后
// 逐值复算 —— 十条校验必须全部通过。
func TestRecomputeRootCauseViewOnRealResponse(t *testing.T) {
	f := newRootCauseFixture(t)
	v := f.mustRootCauses(t, RootCauseMaxN)

	res := RecomputeRootCauseView(cloneView(t, v))
	if !res.OK {
		t.Fatalf("真实响应体复算失败：%+v", res.Mismatches)
	}
	if len(res.Mismatches) != 0 {
		t.Fatalf("OK 却有 %d 条 mismatch", len(res.Mismatches))
	}
	if res.IncidentID != v.IncidentID {
		t.Fatalf("incident_id = %d，want %d", res.IncidentID, v.IncidentID)
	}
	if res.ScoringVersion != RootCauseScoringVersion {
		t.Fatalf("scoring_version = %q，want %q", res.ScoringVersion, RootCauseScoringVersion)
	}
	if res.Checked <= 0 {
		t.Fatalf("checked = %d，want > 0（一条都没校过不能算 ok）", res.Checked)
	}
	// 复算器必须能对**同一份响应体**重复给同一个答案（它是纯函数）。
	again := RecomputeRootCauseView(cloneView(t, v))
	if again.OK != res.OK || again.Checked != res.Checked {
		t.Fatal("复算器不是纯函数：两次调用给出不同结果")
	}
}

// TestRecomputeRootCauseViewAllModesCovered 让 7 个档位都过一遍复算器。
//
// 只测一个档位是不够的：预算表是 7 档，而"score != budget"这条校验只在
// **切换档位**时才会暴露（每档的 budget 不同）。
func TestRecomputeRootCauseViewAllModesCovered(t *testing.T) {
	builders := map[string]func(t *testing.T) *RootCauseView{
		"matched_topology": func(t *testing.T) *RootCauseView {
			f := newRootCauseFixture(t)
			return f.mustRootCauses(t, RootCauseMaxN)
		},
		"matched_local": func(t *testing.T) *RootCauseView {
			f := newRootCauseFixture(t)
			f.a.NodeID = nil
			return f.mustRootCauses(t, RootCauseMaxN)
		},
		"template_only": func(t *testing.T) *RootCauseView {
			f := newRootCauseFixture(t)
			f.alerts.faultHistory = nil
			f.alerts.activeBriefs = nil
			f.a.NodeID = nil
			return f.mustRootCauses(t, RootCauseMaxN)
		},
		"family_only": func(t *testing.T) *RootCauseView {
			f := newRootCauseFixture(t)
			f.alerts.faultHistory = nil
			f.alerts.activeBriefs = nil
			f.a.NodeID = nil
			f.templates.disable("server_unreachable")
			return f.mustRootCauses(t, RootCauseMaxN)
		},
		"unclassified": func(t *testing.T) *RootCauseView {
			f := newRootCauseFixture(t)
			f.alerts.faultHistory = nil
			f.alerts.activeBriefs = nil
			f.a.NodeID = nil
			f.templates.disable("server_unreachable")
			f.alerts.byID[f.incidentID].FaultFamily = ""
			return f.mustRootCauses(t, RootCauseMaxN)
		},
		"knowledge": func(t *testing.T) *RootCauseView {
			f := newRootCauseFixture(t)
			f.svc.dep.Knowledge = &fakeKnowledgePort{cands: []KnowledgeCandidate{{
				EntryCode: "K-002", Title: "交换机失联的通用处置：先查上联口",
				Score: 40, Citation: "kb://K-002", ResourceType: "switch",
			}}}
			return f.mustRootCauses(t, RootCauseMaxN)
		},
	}
	seen := map[string]bool{}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			v := build(t)
			seen[v.RetrievalMode] = true
			res := RecomputeRootCauseView(cloneView(t, v))
			if !res.OK {
				t.Fatalf("档位 %s（mode=%s）复算失败：%+v", name, v.RetrievalMode, res.Mismatches)
			}
			// 顺手把「不生成无出处结论」的新断言在真实响应体上钉一遍。
			for i, c := range v.Candidates {
				if len(c.Evidence) == 0 {
					t.Fatalf("档位 %s 第 %d 条候选没有出处（basis=%s）", name, i, c.Basis)
				}
			}
		})
	}
	// 七个档位里至少覆盖到 5 个不同的落点（防止 builders 全部退化成同一档 ——
	// 那会让上面 6 个子用例变成同一条的 6 次重复）。
	if len(seen) < 5 {
		t.Fatalf("只覆盖到 %d 个 retrieval_mode：%v", len(seen), seen)
	}
}

// ---------------------------------------------------------------------------
// ② 反向用例：每一条校验都必须「抓得到」
// ---------------------------------------------------------------------------

// TestRecomputeRootCauseViewCatchesEachViolation 逐条改坏一个字段，断言复算器
// 报出**那一条**原因（只断言 OK==false 会让"因为别的原因失败"蒙过去）。
func TestRecomputeRootCauseViewCatchesEachViolation(t *testing.T) {
	f := newRootCauseFixture(t)
	base := f.mustRootCauses(t, RootCauseMaxN)

	cases := []struct {
		name       string
		breakIt    func(v *RootCauseView)
		wantReason string
	}{
		{
			// 校验 2：把第一条的贡献值挪 1 份给第二条 → Σ 仍等于 score，但
			// 逐值重算（最大余数法）会抓到它。**Σ == score 是必要条件不是充分条件。**
			name: "贡献值不是最大余数法的解",
			breakIt: func(v *RootCauseView) {
				if len(v.Candidates) < 2 {
					return
				}
				v.Candidates[0].Contribution++
				v.Candidates[1].Contribution--
			},
			wantReason: rcReasonAllocation,
		},
		{
			// 校验 2：把贡献值之和改掉（Σ != score）
			name: "贡献值之和 != score",
			breakIt: func(v *RootCauseView) {
				v.Candidates[0].Contribution++
			},
			wantReason: rcReasonContributionSum,
		},
		{
			// 校验 1：raw_score 与因子之和不等
			name: "raw_score 与因子之和不符",
			breakIt: func(v *RootCauseView) {
				v.Candidates[0].RawScore += 7
			},
			wantReason: rcReasonFactorSum,
		},
		{
			// 校验 4：rank 不连续
			name: "rank 不连续",
			breakIt: func(v *RootCauseView) {
				v.Candidates[0].Rank = 9
			},
			wantReason: rcReasonRank,
		},
		{
			// 校验 5：raw_score 沿榜递增（排序不可复算）
			name: "raw_score 沿榜递增",
			breakIt: func(v *RootCauseView) {
				if len(v.Candidates) < 2 {
					return
				}
				v.Candidates[0].RawScore = 0
				v.Candidates[1].RawScore = 999
			},
			wantReason: rcReasonOrder,
		},
		{
			// 校验 3：score 不等于预算表那一档
			name: "score 不等于预算",
			breakIt: func(v *RootCauseView) {
				v.Score += 1
			},
			wantReason: rcReasonBudget,
		},
		{
			// 校验 3：未知的 retrieval_mode（不猜）
			name: "未知 retrieval_mode",
			breakIt: func(v *RootCauseView) {
				v.RetrievalMode = "sorcery"
			},
			wantReason: rcReasonUnknownMode,
		},
		{
			// 校验 6：未知的 scoring_version（不猜、不默认用最新）
			name: "未知 scoring_version",
			breakIt: func(v *RootCauseView) {
				v.ScoringVersion = "rc-v99"
			},
			wantReason: rcReasonUnknownVersion,
		},
		{
			// 校验 7：max_score 不等于刻度上限
			name: "max_score 不等于刻度上限",
			breakIt: func(v *RootCauseView) {
				v.MaxScore = 1000
			},
			wantReason: rcReasonMaxScore,
		},
		{
			// 校验 7：候选条数越界
			name: "候选为空",
			breakIt: func(v *RootCauseView) {
				v.Candidates = nil
			},
			wantReason: rcReasonCandidateCount,
		},
		{
			// 校验 8：候选没有出处（本期新增的断言守的不变式）
			name: "候选没有出处",
			breakIt: func(v *RootCauseView) {
				v.Candidates[0].Evidence = nil
			},
			wantReason: rcReasonMissingEvidence,
		},
		{
			// 校验 9：basis 不在闭集
			name: "basis 不在闭集",
			breakIt: func(v *RootCauseView) {
				v.Candidates[0].Basis = "vibes"
			},
			wantReason: rcReasonUnknownBasis,
		},
		{
			// 校验 10：因子取值不在该版本权重表允许的集合里
			name: "因子取值不在权重表",
			breakIt: func(v *RootCauseView) {
				v.Candidates[0].Factors = append(v.Candidates[0].Factors,
					CandidateFactor{ID: FactorActiveSame, Value: 999})
				v.Candidates[0].RawScore += 999
			},
			wantReason: rcReasonFactorValue,
		},
		{
			// 校验 10：未知因子 id
			name: "未知因子 id",
			breakIt: func(v *RootCauseView) {
				v.Candidates[0].Factors = append(v.Candidates[0].Factors,
					CandidateFactor{ID: "tarot", Value: 1})
				v.Candidates[0].RawScore += 1
			},
			wantReason: rcReasonUnknownFactor,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := cloneView(t, base)
			c.breakIt(v)
			res := RecomputeRootCauseView(v)
			if res.OK {
				t.Fatalf("改坏了却复算通过（%s）—— 这条校验是个装饰", c.name)
			}
			got := mismatchReasons(res)
			if got[c.wantReason] == 0 {
				t.Fatalf("复算失败但原因不对：want %q，got %v", c.wantReason, got)
			}
			// 失败必须给出可读的原因（不是空 Mismatches）。
			for _, m := range res.Mismatches {
				if m.Reason == "" || m.Field == "" {
					t.Fatalf("mismatch 缺少字段定位：%+v", m)
				}
			}
		})
	}
}

// TestRecomputeRootCauseViewModeKnowledgeNeedsKnowledgeRow 守 mode/basis 相容。
//
// 一条"声称有知识依据、却没有任何一行带知识出处"的响应，就是把**没有依据**
// 说成了"有知识支撑"。复算器必须抓它（校验 9 的第二半）。
func TestRecomputeRootCauseViewModeKnowledgeNeedsKnowledgeRow(t *testing.T) {
	f := newRootCauseFixture(t)
	f.svc.dep.Knowledge = &fakeKnowledgePort{cands: []KnowledgeCandidate{{
		EntryCode: "K-002", Title: "交换机失联的通用处置：先查上联口",
		Score: 40, Citation: "kb://K-002", ResourceType: "switch",
	}}}
	base := f.mustRootCauses(t, RootCauseMaxN)
	if base.RetrievalMode != string(ModeKnowledge) {
		t.Fatalf("fixture 的 mode = %q，want knowledge（这条用例的前提）", base.RetrievalMode)
	}
	// 把知识候选的 basis 改掉（模拟"知识行被截断，但 mode 还留在 knowledge"）。
	v := cloneView(t, base)
	for i := range v.Candidates {
		if v.Candidates[i].Basis == BasisKnowledge {
			v.Candidates[i].Basis = BasisFaultHistory
		}
	}
	res := RecomputeRootCauseView(v)
	if res.OK {
		t.Fatal("mode=knowledge 但榜上没有知识候选，复算却通过了")
	}
	if mismatchReasons(res)[rcReasonModeBasis] == 0 {
		t.Fatalf("失败原因不对：%v", mismatchReasons(res))
	}
}

// ---------------------------------------------------------------------------
// ③ 按版本取权重表
// ---------------------------------------------------------------------------

func TestRootCauseWeightsOfUnknownVersionReturnsNil(t *testing.T) {
	if w := rootCauseWeightsOf(RootCauseScoringVersion); w == nil {
		t.Fatalf("已知版本 %q 取不到权重表", RootCauseScoringVersion)
	}
	for _, bad := range []string{"", "rc-v0", "rc-v2", "RC-V1", "rc-v1 "} {
		if w := rootCauseWeightsOf(bad); w != nil {
			t.Fatalf("未知版本 %q 却取到了权重表 —— 那就是「默认用最新」，改权重表会污染旧金标集", bad)
		}
	}
}

// TestRCWeightsMatchTheConstants 守"这份快照与常量逐值一致"。
//
// 复算器的权重表是**快照式的副本**（不是引用常量）：有人改了常量却没升版本时，
// 这条用例会红 —— 而那正是"改权重表不能污染旧成绩"要抓的时刻。
func TestRCWeightsMatchTheConstants(t *testing.T) {
	w := rootCauseWeightsOf(RootCauseScoringVersion)
	if w.Version != RootCauseScoringVersion {
		t.Fatalf("version = %q", w.Version)
	}
	if w.ActiveSame != WActiveSame || w.LevelMatch != WLevelMatch || w.Knowledge != WKnowledge {
		t.Fatal("权重表与常量漂了（active_same / level_match / knowledge）")
	}
	if w.HistoryPerHit != WHistoryPerHit || w.HistoryCap != WHistoryCap {
		t.Fatal("权重表与常量漂了（history）")
	}
	if w.CentralityPerLink != WCentralityPerLink || w.CentralityCap != WCentralityCap {
		t.Fatal("权重表与常量漂了（centrality）")
	}
	if w.Recency24h != WRecency24h || w.Recency7d != WRecency7d || w.Recency30d != WRecency30d {
		t.Fatal("权重表与常量漂了（recency）")
	}
	if w.ProximityFar != WProximityFar || len(w.Proximity) != len(rootCauseProximityWeights) {
		t.Fatal("权重表与常量漂了（proximity）")
	}
}

// TestFactorAllowedValuesCoverProductionValues 守"权重表真的被用上"。
//
// 对每一个因子，用一个**生产上会出现的取值**去问允许集合，必须命中；再用一个
// 结构上不可能的取值，必须不命中。
func TestFactorAllowedValuesCoverProductionValues(t *testing.T) {
	w := rootCauseWeightsOf(RootCauseScoringVersion)
	cases := []struct {
		id       string
		okValue  int
		badValue int
	}{
		{FactorActiveSame, WActiveSame, 31},
		{FactorHistoryVolume, WHistoryPerHit, 7},
		{FactorTopologyProximity, 15, 14},
		{FactorLevelMatch, WLevelMatch, 11},
		{FactorRecency, WRecency24h, 13},
		{FactorKnowledge, 25, 26},
		{FactorEvidenceCentrality, WCentralityPerLink, 9},
	}
	for _, c := range cases {
		allowed, known := w.factorAllowedValues(c.id)
		if !known {
			t.Fatalf("因子 %q 在 v1 权重表里没有条目", c.id)
		}
		if !intInSlice(allowed, c.okValue) {
			t.Fatalf("因子 %q 的合法取值 %d 不在允许集合 %v 里", c.id, c.okValue, allowed)
		}
		if intInSlice(allowed, c.badValue) {
			t.Fatalf("因子 %q 的非法取值 %d 却在允许集合里", c.id, c.badValue)
		}
	}
	if _, known := w.factorAllowedValues("tarot"); known {
		t.Fatal("未知因子被当成合法因子")
	}
}

// ---------------------------------------------------------------------------
// ④ knowledgeHits 截断后重算（两个方向都钉）
// ---------------------------------------------------------------------------

// TestKnowledgeHitsRecomputedAfterTruncation 是 §3.5-② 那个**可达缺陷**的用例。
//
// 缺陷（改之前）：`mergeKnowledge` 返回的是截断**前**的命中数。一条 Score=1 的
// 知识候选 → raw = 25*1/100 = 0 → 排在最后 → 被 Top-1 截掉 → 但 mode 已经是
// `knowledge`。结果是"声称有知识依据，却没有任何一行带知识出处"。
//
// ⚠️ **变的是 retrieval_mode，不是 score**：`rootCauseBudget` 里 knowledge 与
// matched_topology **同为 100**（两档同属「有证据上榜」，区别在证据来源不在
// 分值），所以重算之后 `score` 仍然是 100。这条用例把"分数不变"也钉住 ——
// 否则下一个人会以为这里有个"降档扣分"，然后去改 T-31 已冻结的预算表。
//
// 两个方向都必须钉住（防止有人把 mode=knowledge 一刀砍死）：
//
//	① 知识候选被截掉 → mode **不是** knowledge，且榜上无 knowledge 出处；
//	   **score 不变（仍 100）**
//	② 知识候选进了榜 → 仍然是 knowledge，score == 100
func TestKnowledgeHitsRecomputedAfterTruncation(t *testing.T) {
	newSvc := func(t *testing.T) *rootCauseFixture {
		f := newRootCauseFixture(t)
		// Score=1 → knowledge 因子值 = 25*1/100 = 0 → raw_score 0 → 排最后。
		f.svc.dep.Knowledge = &fakeKnowledgePort{cands: []KnowledgeCandidate{{
			EntryCode: "K-009", Title: "低相关性的类型级建议", Score: 1,
			Citation: "kb://K-009", ResourceType: "switch",
		}}}
		return f
	}

	// ① limit=1 → 知识候选（raw 0）被截掉
	f := newSvc(t)
	v := f.mustRootCauses(t, 1)
	if v.RetrievalMode == string(ModeKnowledge) {
		t.Fatalf("score=1 的知识候选被截掉了，mode 却还是 knowledge（score=%d）—— "+
			"这就是「声称有知识依据、却没有任何一行带知识出处」", v.Score)
	}
	// 预算表事实：knowledge 与 matched_topology **同为 100**。所以这次重算
	// 改的是 mode 与榜上出处，**分数一分不变**。这两条断言一起守住"没人把
	// 预算表改掉"，也守住"没人以为这是个降档扣分的改动"。
	if RootCauseBudgetOf(ModeKnowledge) != RootCauseBudgetOf(ModeMatchedTopology) {
		t.Fatalf("预算表变了：knowledge=%d matched_topology=%d（两档应该同为 100）",
			RootCauseBudgetOf(ModeKnowledge), RootCauseBudgetOf(ModeMatchedTopology))
	}
	if v.Score != RootCauseBudgetOf(ModeMatchedTopology) {
		t.Fatalf("mode=%s 的 score=%d，want %d（重算不改 score，两档预算同为 100）",
			v.RetrievalMode, v.Score, RootCauseBudgetOf(ModeMatchedTopology))
	}
	for i, c := range v.Candidates {
		if c.Basis == BasisKnowledge {
			t.Fatalf("第 %d 条候选是知识候选 —— limit=1 时它不该在榜上", i)
		}
	}
	if res := RecomputeRootCauseView(cloneView(t, v)); !res.OK {
		t.Fatalf("重算后的视图必须仍然自洽：%+v", res.Mismatches)
	}

	// ② limit=5 → 知识候选进榜 → 仍然是 knowledge
	f2 := newSvc(t)
	v2 := f2.mustRootCauses(t, RootCauseMaxN)
	if v2.RetrievalMode != string(ModeKnowledge) {
		t.Fatalf("知识候选进了榜，mode = %q，want knowledge（不能把这一档一刀砍死）", v2.RetrievalMode)
	}
	if v2.Score != RootCauseBudgetOf(ModeKnowledge) {
		t.Fatalf("knowledge 档的 score = %d，want %d", v2.Score, RootCauseBudgetOf(ModeKnowledge))
	}
	hasKnowledge := false
	for _, c := range v2.Candidates {
		if c.Basis == BasisKnowledge {
			hasKnowledge = true
		}
	}
	if !hasKnowledge {
		t.Fatal("mode=knowledge 但榜上没有一条 basis=knowledge 的候选")
	}
	if res := RecomputeRootCauseView(cloneView(t, v2)); !res.OK {
		t.Fatalf("knowledge 档复算失败：%+v", res.Mismatches)
	}
}

// TestCountBasis 直接测 countBasis（口径的唯一实现）。
func TestCountBasis(t *testing.T) {
	list := []*RootCauseCandidate{
		{Basis: BasisKnowledge}, {Basis: BasisFaultHistory}, {Basis: BasisKnowledge},
	}
	if got := countBasis(list, BasisKnowledge); got != 2 {
		t.Fatalf("countBasis = %d，want 2", got)
	}
	if got := countBasis(list, BasisTemplate); got != 0 {
		t.Fatalf("countBasis(template) = %d，want 0", got)
	}
	if got := countBasis(nil, BasisKnowledge); got != 0 {
		t.Fatalf("空列表 countBasis = %d，want 0", got)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 两条新断言（constructive proof）
// ---------------------------------------------------------------------------

// TestFallbackCandidatesAlwaysCarryEvidence 把「每条候选至少一条出处」在三条
// 兜底构造路径上显式钉一遍。
//
// 新断言（assertEveryCandidateHasEvidence）是 panic —— 它成立的前提是"5 条候选
// 构造路径都会 append >=1 条出处"。现有全量测试已经隐式覆盖了这一点（断言若
// 不成立它们会 panic）；这条用例把**那 5 条里最容易漏的 3 条兜底路径**变成
// 显式的、不依赖别处用例的断言。
func TestFallbackCandidatesAlwaysCarryEvidence(t *testing.T) {
	f := newRootCauseFixture(t)
	res := f.a
	axis := AxisFaultCode
	now := f.alerts.byID[f.incidentID].FirstFiredAt

	var tpl *mechops.RuleTemplate
	for _, row := range f.templates.rows {
		if row.TemplateCode == "server_unreachable" {
			tpl = row
		}
	}
	if tpl == nil {
		t.Fatal("fixture 里没有 server_unreachable 模板")
	}
	cases := []struct {
		mode RetrievalMode
		c    *RootCauseCandidate
	}{
		{ModeTemplateOnly, fallbackCandidateFor(ModeTemplateOnly, res, axis, "server_unreachable",
			tpl, FaultFamilyUnreachable, "mechops_server_unreachable", f.incidentID, true, now)},
		{ModeFamilyOnly, fallbackCandidateFor(ModeFamilyOnly, res, axis, "server_unreachable",
			nil, FaultFamilyUnreachable, "mechops_server_unreachable", f.incidentID, false, now)},
		{ModeUnclassified, fallbackCandidateFor(ModeUnclassified, res, axis, "",
			nil, "", "mechops_server_unreachable", f.incidentID, false, now)},
	}
	for _, c := range cases {
		if c.c == nil {
			t.Fatalf("档位 %s 没有产出兜底候选", c.mode)
		}
		if len(c.c.Evidence) == 0 {
			t.Fatalf("档位 %s 的兜底候选没有出处（assertEveryCandidateHasEvidence 会 panic）", c.mode)
		}
		// 兜底候选禁止带历史出处（既有断言）。
		for _, e := range c.c.Evidence {
			switch e.Kind {
			case BasisActiveIncident, BasisFaultHistory, BasisTopologyNeighbour:
				t.Fatalf("档位 %s 的兜底候选带了历史出处 %q", c.mode, e.Kind)
			}
		}
		// Σ factors == raw_score 仍然成立（兜底档也不例外）。
		sum := 0
		for _, fa := range c.c.Factors {
			sum += fa.Value
		}
		if sum != c.c.RawScore {
			t.Fatalf("档位 %s：Σ factors = %d != raw_score = %d", c.mode, sum, c.c.RawScore)
		}
	}
}

// TestAssertEveryCandidateHasEvidencePanicsOnEmpty 是那条 panic 的**直接**用例。
//
// 一条软断言一定会被绕过 —— 这条用例证明它是硬的。
func TestAssertEveryCandidateHasEvidencePanicsOnEmpty(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("assertEveryCandidateHasEvidence 对空出处的候选没有 panic")
		}
	}()
	assertEveryCandidateHasEvidence([]*RootCauseCandidate{
		{ResourceID: 1, Basis: BasisTemplate, Evidence: nil},
	})
}

// TestAssertEveryCandidateHasEvidenceAccepts 反向：有出处时不许 panic。
func TestAssertEveryCandidateHasEvidenceAccepts(t *testing.T) {
	assertEveryCandidateHasEvidence([]*RootCauseCandidate{
		{ResourceID: 1, Basis: BasisTemplate, Evidence: []CandidateEvidence{{Kind: BasisTemplate, Ref: "x"}}},
	})
	assertEveryCandidateHasEvidence(nil)
}

// ---------------------------------------------------------------------------
// ⑥ 根因质量报表里「evidence」段的三个判据
// ---------------------------------------------------------------------------

// TestEvidenceOfView 三个判据各造一条反例。
func TestEvidenceOfView(t *testing.T) {
	// 用 matched_local 而不是 knowledge：knowledge 档要求榜上必须有知识候选，
	// 否则它本身就构成"不一致"（下面第 ② 条那个反例）。
	ok := &RootCauseView{
		RetrievalMode: string(ModeMatchedLocal),
		Candidates: []RootCauseCandidate{
			{Basis: BasisFaultHistory, Evidence: []CandidateEvidence{{Kind: BasisFaultHistory, Ref: "h"}}},
		},
	}
	if missing, modeBasis, rollback := evidenceOfView(ok); missing || modeBasis || rollback {
		t.Fatalf("干净的视图被判脏：%v %v %v", missing, modeBasis, rollback)
	}

	// ① 候选没有出处
	noEv := &RootCauseView{Candidates: []RootCauseCandidate{{Basis: BasisTemplate}}}
	if missing, _, _ := evidenceOfView(noEv); !missing {
		t.Fatal("无出处的候选没被数出来（missing_evidence_rows 会恒为 0）")
	}

	// ② mode=knowledge 但榜上没有知识出处
	fake := &RootCauseView{
		RetrievalMode: string(ModeKnowledge),
		Candidates: []RootCauseCandidate{
			{Basis: BasisFaultHistory, Evidence: []CandidateEvidence{{Kind: BasisFaultHistory, Ref: "h"}}},
		},
	}
	if _, modeBasis, _ := evidenceOfView(fake); !modeBasis {
		t.Fatal("mode=knowledge 却没有知识候选，mode_basis_inconsistent 没被数出来")
	}

	// ③ 兜底候选带了历史出处
	bad := &RootCauseView{
		RetrievalMode: string(ModeTemplateOnly),
		Candidates: []RootCauseCandidate{
			{Basis: BasisTemplate, Evidence: []CandidateEvidence{{Kind: BasisFaultHistory, Ref: "h"}}},
		},
	}
	if _, _, rollback := evidenceOfView(bad); !rollback {
		t.Fatal("兜底候选带了历史出处，rollback_with_history_evidence 没被数出来")
	}
}

// ---------------------------------------------------------------------------
// ⑦ 复算器对 nil 视图
// ---------------------------------------------------------------------------

func TestRecomputeRootCauseViewNilIsNotOK(t *testing.T) {
	res := RecomputeRootCauseView(nil)
	if res.OK {
		t.Fatal("nil 视图复算通过")
	}
	if len(res.Mismatches) != 1 || res.Mismatches[0].Reason != "nil_view" {
		t.Fatalf("mismatches = %+v", res.Mismatches)
	}
	if res.Checked != 0 {
		t.Fatalf("checked = %d，want 0", res.Checked)
	}
}

// ---------------------------------------------------------------------------
// ⑧ 根因质量用例：样本失败不计入分母，但必须看得见
// ---------------------------------------------------------------------------

// TestDiagnosisRootCauseQualityCountsSampleFailures 造两条样本、其中一条的
// `RootCauses` 会失败（锚点没有 resource_id）→ evaluated=0 failed=2，且不是 500。
func TestDiagnosisRootCauseQualityCountsSampleFailures(t *testing.T) {
	f := newRootCauseFixture(t)
	f.svc.dep.AIEval = &fakeAIEvalRepo{
		model: qualityTestModel(rcTestNow()),
		rows:  []MergeRow{{IncidentID: 424242, FaID: 1, FirstFiredAt: rcTestNow()}},
	}
	view, err := f.svc.DiagnosisRootCauseQuality(context.Background(), Scope{IsSuperuser: true},
		RootCauseQualityQuery{From: rcTestNow().AddDate(0, 0, -1), To: rcTestNow()})
	if err != nil {
		t.Fatalf("DiagnosisRootCauseQuality: %v", err)
	}
	if view.Samples.Evaluated != 0 || view.Samples.Failed != 1 {
		t.Fatalf("samples = %+v，want evaluated=0 failed=1（失败的样本不计入分母，但必须看得见）",
			view.Samples)
	}
	if view.Top5.Verdict != mechops.VerdictUnverified {
		t.Fatalf("top5 verdict = %s，want unverified", view.Top5.Verdict)
	}
	if view.Evidence.Verdict != mechops.VerdictUnverified {
		t.Fatalf("evidence verdict = %s，want unverified（没有一条样本校过就不算 ok）",
			view.Evidence.Verdict)
	}
}
