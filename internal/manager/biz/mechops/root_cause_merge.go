package mechops

// T-31 根因候选：**合并、定级与兜底**（纯函数，零 IO）。
//
// 这里回答两个问题：
//
//	① 这一批证据属于哪一档（`decideMode`，7 级阶梯，命中即止）
//	② 候选怎么合并（知识候选按 (设备, 码) 并进既有行，不并的各自独立）
//
// 以及三级兜底候选（template / family / incident_only）的生成 —— 它们**不依赖
// 任何查询**，只依赖"这个 incident 对象在我们手上"。这是"不空集"能写成
// 重言式的原因（见 identityCandidate）。

import (
	"fmt"
	"sort"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// rootCauseFlags 是七级阶梯的**判据集合**。
//
// 五个布尔/计数各自对应一次真实查询的结果，没有一个是"传参造出来"的：
//
//	sameAxisEvidence  ← FaultHistoryByResources / ActiveIncidentsByResources
//	topologyUsable    ← TopologyPort.Impact 映射出的邻居数
//	neighboursActive  ← ActiveIncidentsByResources（任意码）
//	templateUsable    ← EnabledRuleTemplates + FaultCodeOfRule
//	familyKnown       ← alert_incidents.fault_family 非空
type rootCauseFlags struct {
	// knowledgeHits 是知识侧返回的**有效**候选条数（Score > 0）。
	knowledgeHits int
	// sameAxisEvidence 是同轴（同码 / 同族）证据命中 ≥ 1。
	sameAxisEvidence bool
	// topologyUsable 是拓扑可用且映射出 ≥ 1 台邻居资源。
	topologyUsable bool
	// neighboursActive 是设备集合上存在活跃告警（任意码）。
	neighboursActive bool
	// templateUsable 是 fault_code 能解析到**可用**模板（enabled=true、未软删）。
	// 族轴下它恒为 false（症状本来就没有码）—— 这是可达性矩阵的两个 ✗ 格之一。
	templateUsable bool
	// familyKnown 是 fault_family 非空（存量行是空串）。
	familyKnown bool
}

// decideMode 是 7 级阶梯（设计 §3.1.1）：互斥且穷尽，按序判定，命中即止。
//
// **没有 default 分支的兜底空档**：最后一个 case 是 `ModeUnclassified`，它的
// 候选由定级动作本身生成，所以这条链**不可能**返回空列表。任何"返回空"都只能
// 是编码缺陷，用 `len(candidates) >= 1` 的断言打红，而不是给 `empty` 一个合法
// 取值（那等于给"返回空列表"开一个合法出口）。
func decideMode(f rootCauseFlags) RetrievalMode {
	switch {
	case f.knowledgeHits > 0:
		return ModeKnowledge
	case f.sameAxisEvidence && f.topologyUsable:
		return ModeMatchedTopology
	case f.sameAxisEvidence:
		return ModeMatchedLocal
	case f.neighboursActive:
		return ModeTopologyOnly
	case f.templateUsable:
		return ModeTemplateOnly
	case f.familyKnown:
		return ModeFamilyOnly
	default:
		return ModeUnclassified
	}
}

// modeDegradations 返回某一档证据等级**必然**要自曝的原因（除用例已经记录
// 的那些事实性原因之外）。
//
// 为什么要按等级补而不是"哪一步失败就记一次"：`template_only` 与 `family_only`
// 的区别**就是**模板能不能用，而"能用"不进 degraded、[不能用]必须进 —— 否则
// 消费方看不出 40 分和 20 分的差别来自哪里。
func modeDegradations(mode RetrievalMode) []string {
	switch mode {
	case ModeTemplateOnly:
		return []string{DegradedNoHistory}
	case ModeFamilyOnly:
		return []string{DegradedNoHistory, DegradedTemplateUnavailable}
	case ModeUnclassified:
		return []string{DegradedNoHistory, DegradedTemplateUnavailable, DegradedFamilyUnclassified}
	case ModeTopologyOnly:
		return []string{DegradedNoHistory}
	default:
		return nil
	}
}

// normalizeDegraded 去重并排序。
//
// 排序是为了**确定性**：同一份数据两次请求必须字节相同（前端会拿它做缓存键，
// T-47 会拿它分组统计"为什么弱"）。去重是因为同一条原因可能被两处记录
// （用例发现拓扑不可用、定级发现这一档本来就弱）。
func normalizeDegraded(reasons []string) []string {
	if len(reasons) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(reasons))
	out := make([]string, 0, len(reasons))
	for _, r := range reasons {
		if r == "" {
			continue
		}
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// rootCauseCandidateKey 是"同一行"的键：(设备, 码)。
//
// 同一个 (设备, 码) 在 Top-5 里出现两次是最刺眼的一类 bug —— 那不是两个假设，
// 那是同一条证据的两份副本，还会把 score 分掉一半。
func rootCauseCandidateKey(resourceID uint64, code string) string {
	return uitoa(resourceID) + "|" + code
}

// knowledgeEvidence 把一条知识候选转成出处（basis=knowledge 的"可点开核查"）。
func knowledgeEvidence(k KnowledgeCandidate) CandidateEvidence {
	return CandidateEvidence{Kind: BasisKnowledge, ResourceID: k.ResourceID,
		Ref: orDefault(k.Citation, k.EntryCode)}
}

// knowledgeOnlyFactors 是"只有知识支撑"那一行的因子。
//
// 不补齐 active_same / history_volume 等零因子：它**没有**那些证据，把 0 摆出来
// 会让"这一行为什么是 25 分"看起来像"别处扣了分"。Σ Factors == RawScore 仍然
// 成立（只有一项）。
func knowledgeOnlyFactors(score int) []CandidateFactor {
	if v := rootCauseKnowledgeValue(score); v > 0 {
		return []CandidateFactor{{ID: FactorKnowledge, Value: v}}
	}
	return []CandidateFactor{}
}

// mergeKnowledge 把知识候选并进既有候选列表，返回 (候选, 有效命中数)。
//
// 合并规则（设计 §3.3，T-44 落地时不能重新设计）：
//
//	ResourceID == 0        → 独占一行（类型级建议与设备级候选是两种东西）
//	与既有候选同键          → 合并成一行：raw_score 累加 knowledge 因子、
//	                         evidence 追加 citation、basis 取 knowledge
//	不同键                 → 各自独立参与排序（知识可以指出历史里没发生过的新原因）
//	端口对同一键返回多条    → 取 Score 最高一条，其余记入该行的 evidence
func mergeKnowledge(cands []*RootCauseCandidate, knowledge []KnowledgeCandidate, axis RootCauseAxis, now time.Time) ([]*RootCauseCandidate, int) {
	if len(knowledge) == 0 {
		return cands, 0
	}
	best := make(map[string]KnowledgeCandidate, len(knowledge))
	extras := make(map[string][]CandidateEvidence, len(knowledge))
	order := make([]string, 0, len(knowledge))
	for _, k := range knowledge {
		if k.Score <= 0 {
			// 相关性为 0 的条目不是"有效候选"：它会把 mode 判成 knowledge
			// 却给不出任何依据，等于用一行噪声把诊断抬到 100 分那一档。
			continue
		}
		key := rootCauseCandidateKey(k.ResourceID, k.FaultCode)
		cur, seen := best[key]
		if !seen {
			best[key] = k
			order = append(order, key)
			continue
		}
		if k.Score > cur.Score {
			extras[key] = append(extras[key], knowledgeEvidence(cur))
			best[key] = k
			continue
		}
		extras[key] = append(extras[key], knowledgeEvidence(k))
	}
	for _, key := range order {
		k := best[key]
		merged := false
		for _, c := range cands {
			if c.ResourceID == 0 || c.ResourceID != k.ResourceID {
				continue
			}
			if c.FaultCode != k.FaultCode {
				// 码不同 = 不同假设，不合并（族轴下 c.FaultCode 为空，
				// 此时只有 k.FaultCode 也为空才合并）。
				continue
			}
			setFactor(c, FactorKnowledge, rootCauseKnowledgeValue(k.Score))
			c.Basis = BasisKnowledge
			c.Evidence = appendEvidence(c.Evidence, knowledgeEvidence(k))
			for _, e := range extras[key] {
				c.Evidence = appendEvidence(c.Evidence, e)
			}
			merged = true
			break
		}
		if merged {
			continue
		}
		c := &RootCauseCandidate{
			ResourceID:   k.ResourceID,
			ResourceType: k.ResourceType,
			Distance:     -1, // 不在本次拓扑集合里（或类型级条目）
			Axis:         string(axis),
			FaultCode:    k.FaultCode,
			FaultFamily:  k.FaultFamily,
			Title:        k.Title,
			Basis:        BasisKnowledge,
			Factors:      knowledgeOnlyFactors(k.Score),
			Evidence:     append([]CandidateEvidence{}, knowledgeEvidence(k)),
		}
		for _, e := range extras[key] {
			c.Evidence = appendEvidence(c.Evidence, e)
		}
		if c.Title == "" {
			c.Title = "知识库建议"
		}
		c.RawScore = rootCauseRawScore(c.Factors)
		cands = append(cands, c)
	}
	return cands, len(order)
}

// appendEvidence 追加一条出处，并守住两条上界：
//
//	① 每条候选最多 RootCauseEvidencePerCandidate 条（响应体不是日志）
//	② 同一 (kind, id, ref) 不重复 —— 合并知识时同一条 citation 可能来自两条
//	   条目，重复的出处会让"3 条支撑"变成同一份材料的三个副本
func appendEvidence(list []CandidateEvidence, e CandidateEvidence) []CandidateEvidence {
	for _, cur := range list {
		if cur.Kind == e.Kind && cur.IncidentID == e.IncidentID && cur.Ref == e.Ref {
			return list
		}
	}
	if len(list) >= RootCauseEvidencePerCandidate {
		return list
	}
	return append(list, e)
}

// rollbackFactors 是兜底候选（template / family / incident_only）的因子表。
//
// 三条纪律：
//
//	① 只有 recency，且**恒为 0** —— 兜底档意味着"没有任何同轴历史"，那条告警
//	   自己的 first_fired_at 不是历史依据，拿它换 12 分等于把"刚发生"说成
//	   "反复发生"；
//	② template 档额外带 level_match（模板的 level_code 与本次一致 → 10 分）：
//	   这是三档里唯一有第二份真实依据的一档，所以 40 分 > 20 分 > 10 分；
//	③ Σ Factors == RawScore 仍然成立（raw_score 由 rootCauseRawScore 算）。
func rollbackFactors(levelMatch bool) []CandidateFactor {
	return []CandidateFactor{
		{ID: FactorLevelMatch, Value: boolScore(levelMatch, WLevelMatch)},
		{ID: FactorRecency, Value: 0},
	}
}

// templateFallbackCandidate 是 `template_only` 那一档的唯一候选（basis=template）。
//
// 它主张的是**模板本身**：这类故障的判据（expr_template）、级别、适用资源类型。
// 出处是 RuleTemplate（可点开模板详情），**不是**"历史上发生过"—— 它没有历史。
func templateFallbackCandidate(res *mechops.Resource, axis RootCauseAxis, code string, tpl *mechops.RuleTemplate, levelMatch bool) *RootCauseCandidate {
	c := &RootCauseCandidate{
		ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceName: res.Name,
		ResourceType: res.ResourceType, Distance: 0, Axis: string(axis),
		FaultCode: code,
		FaultFamily: func() string {
			if tpl != nil {
				return FaultFamilyOfTemplate(tpl.TemplateCode)
			}
			return ""
		}(),
		Title:   fmt.Sprintf("%s 首次出现该故障（无历史、无邻居），按模板给出的判据", orDefault(res.ResourceCode, uitoa(res.ID))),
		Basis:   BasisTemplate,
		Factors: rollbackFactors(levelMatch),
	}
	ref := RuleKeyOfFaultCode(code)
	if tpl != nil {
		// R-8 的缓解：ref 里带上模板 id，排障时能看出历史告警解析到的**是
		// 哪一行**模板（`uk_rule_code` 允许"删掉再用同 code 重建"，同名不同义）。
		ref = fmt.Sprintf("%s · template_id:%d", ref, tpl.ID)
	}
	c.Evidence = appendEvidence(c.Evidence, CandidateEvidence{Kind: BasisTemplate, Ref: ref})
	c.RawScore = rootCauseRawScore(c.Factors)
	return c
}

// familyFallbackCandidate 是 `family_only` 那一档的唯一候选（basis=family）。
//
// 模板停用 / 软删之后，昨天之前产生的同码告警立刻走这一档 —— 它不是边角，
// 是 T-19 上线一个季度后的**常态**。出处是 6 值族的定义（fault_family.go）。
func familyFallbackCandidate(res *mechops.Resource, axis RootCauseAxis, family string) *RootCauseCandidate {
	c := &RootCauseCandidate{
		ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceName: res.Name,
		ResourceType: res.ResourceType, Distance: 0, Axis: string(axis),
		FaultFamily: family,
		Title: fmt.Sprintf("%s 的 %s 类故障（规则模板已停用或已删除，只能按族给出通用处置）",
			orDefault(res.ResourceCode, uitoa(res.ID)), family),
		Basis:   BasisFamily,
		Factors: rollbackFactors(false),
	}
	c.Evidence = appendEvidence(c.Evidence, CandidateEvidence{Kind: BasisFamily, Ref: family})
	c.RawScore = rootCauseRawScore(c.Factors)
	return c
}

// identityCandidate 是 `unclassified` 那一档的**自证候选** —— 整条链的底线。
//
// 它凭什么不是编造结论：一条候选的"主张"决定了它是不是编造。这条候选只主张两句
// **可核查的事实**：
//
//	① "这条告警存在"      —— 出处是 incident_id，可点开，rule 原文都在；
//	② "我们没有别的依据"  —— 那是 degraded 数组的内容，是**自曝**，不是推断。
//
// 它**不主张任何因果关系**：标题里没有"原因是 X"，出处里没有 fault_history /
// topology_neighbour。所以它不是"编造的根因"，而是"证据不足的显式声明"——
// 正是验收"不空集"要求的那一行。
//
// 它为什么永远可达：`unclassified` 的触发条件是"模板不可用 **且** 族为空"，
// 两者之一为真时候选由**定级动作本身**生成，不依赖任何查询、不依赖数据库里
// **任何一列**的值 —— 它依赖的是"这个 incident 对象在我们手上"。这是重言式，
// 比 `NOT NULL DEFAULT ”` 强。
func identityCandidate(res *mechops.Resource, axis RootCauseAxis, ruleKey string, incidentID uint64, firstFiredAt time.Time) *RootCauseCandidate {
	c := &RootCauseCandidate{
		ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceName: res.Name,
		ResourceType: res.ResourceType, Distance: 0, Axis: string(axis),
		Title: fmt.Sprintf("%s 的告警（未归类：规则 %s）",
			orDefault(res.ResourceCode, uitoa(res.ID)), orDefault(ruleKey, "未知")),
		Basis:   BasisIncidentOnly,
		Factors: rollbackFactors(false), // recency 恒 0：没有 LastFiredAt 之外的依据
	}
	c.Evidence = appendEvidence(c.Evidence, CandidateEvidence{
		Kind: "incident", IncidentID: incidentID, ResourceID: res.ID,
		Ref: ruleKey, OccurredAt: formatSymptomTime(firstFiredAt),
	})
	c.RawScore = rootCauseRawScore(c.Factors)
	return c
}

// fallbackCandidateFor 按档位生成唯一的那条兜底候选。
//
// 只有这三档会走到这里：它们**没有任何同轴证据**（否则前面几级已经命中）。
// 返回 nil 的唯一可能是"档位不在兜底三档里"，调用方据此打 panic —— 那种情况
// 说明定级与候选构建对不上，是编码缺陷。
func fallbackCandidateFor(mode RetrievalMode, res *mechops.Resource, axis RootCauseAxis, code string, tpl *mechops.RuleTemplate, family, ruleKey string, incidentID uint64, levelMatch bool, firstFiredAt time.Time) *RootCauseCandidate {
	switch mode {
	case ModeTemplateOnly:
		return templateFallbackCandidate(res, axis, code, tpl, levelMatch)
	case ModeFamilyOnly:
		return familyFallbackCandidate(res, axis, family)
	case ModeUnclassified:
		return identityCandidate(res, axis, ruleKey, incidentID, firstFiredAt)
	default:
		return nil
	}
}

// assertNoHistoryEvidence 直译设计 §6.2 的硬规则：
// `basis ∈ {template, family, incident_only}` 的候选，evidence 里**禁止**出现
// 历史类型的出处（因为它没有历史）。
//
// T-47 的"不生成无出处结论"由此落成机读约束：兜底候选的出处必须可点开核查，
// 但"出处"不是"发生过"。违反即 panic —— 这条断言若是软的，它一定会被绕过。
func assertNoHistoryEvidence(list []*RootCauseCandidate) {
	for _, c := range list {
		switch c.Basis {
		case BasisTemplate, BasisFamily, BasisIncidentOnly:
		default:
			continue
		}
		for _, e := range c.Evidence {
			switch e.Kind {
			case BasisActiveIncident, BasisFaultHistory, BasisTopologyNeighbour:
				panic(fmt.Sprintf("mechops: rollback candidate (basis=%s) carries a history evidence (kind=%s)", c.Basis, e.Kind))
			}
		}
	}
}
