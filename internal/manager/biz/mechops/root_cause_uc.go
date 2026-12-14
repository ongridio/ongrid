package mechops

// T-31 根因候选 Top-5：**用例**（GET /diagnosis/root-causes）。
//
// 端点形态：新端点，与 /diagnosis/investigation/{id} **并列而不是嵌套**。
//   - investigation 是"这次调查看到了什么"（AI 报告快照，可缓存）；
//   - root-causes 是"现在最可能的原因及权重"（每请求重算：实时活跃告警 +
//     拓扑邻居 + 历史回望）。
// 生命周期、成本、契约三者都不同，合并会让告警详情抽屉那条高频路径背上图遍历，
// 也会让 T-47 的金标集分不清"哪句是 AI 说的、哪行是我们算的"。
//
// 执行顺序是**正确性**，不是排版（设计 §五）：
//
//	锚点解析 → 轴分叉 → 拓扑扩展 → 同轴历史 → 活跃告警 → 知识（可选）
//	→ 构建候选 → 排序 → **截断** → 定级 → 兜底候选 → 预算 → 分配 → 断言
//
// 两个容易写反的地方：
//  1. 截断在分配**之前**。先分配后截断会让被砍掉那几行的份额凭空消失，
//     Σ contribution < score，而 score 是预算表给的固定值。
//  2. 定级在分配**之前**，且 `unclassified` 的候选是在定级**之后**生成的 ——
//     它是唯一一条"前六级全空、由定级动作本身造出来"的候选。所以
//     `len(candidates) >= 1` 的断言必须落在定级之后。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// rootCauseDevice 是参与候选生成的设备。
//
// Res 延迟解析：拓扑节点必须先解析（映射不到资源的节点不算候选来源），而证据
// 设备只在真的产出候选时才解析 —— 一条症状可能有 50 台证据设备，绝大多数不会
// 出现在 Top-5 里。
type rootCauseDevice struct {
	ID       uint64
	Distance int
	Res      *mechops.Resource
	resolved bool
}

// RootCauses 返回一条告警的根因候选 Top-N。
//
// 权限与定位口径与 Investigation 完全一致（alertWithDomain：域校验失败 → 403，
// 锚点设备定位不到 → 403）。**锚点定位不到不兜底**：没有设备就没有拓扑起点，
// 也没有"设备上的历史"，自证候选连 resource_code 都写不出来。这与"不空集"不
// 矛盾 —— 验收约束的是"无知识命中"，不是"无锚点"。
func (s *Service) RootCauses(ctx context.Context, sc Scope, incidentID uint64, limit, depth int) (*RootCauseView, error) {
	if incidentID == 0 {
		return nil, invalid("incident_id is required")
	}
	if limit <= 0 {
		limit = RootCauseMaxN
	}
	if limit > RootCauseMaxN {
		// >5 直接 400，**不静默截到 5**：验收写的是"Top-5"，把上限做成可配置
		// 会让"Top-5 命中率 ≥80%"这条 T-47 验收失去基准。
		return nil, invalid("limit must be between 1 and %d", RootCauseMaxN)
	}

	inc, err := s.alertWithDomain(ctx, sc, incidentID)
	if err != nil {
		return nil, err
	}
	anchorID := incidentResourceID(inc)
	if anchorID == 0 {
		// alertWithDomain 已经拦过这一条；重复一次是为了让本函数的读者看到
		// "锚点是必需前提"，而不是靠远端函数的副作用。
		return nil, fmtForbidden()
	}
	anchor, err := s.dep.Resources.GetResource(ctx, anchorID)
	if err != nil {
		return nil, err
	}

	if depth < RootCauseMinDepth || depth > RootCauseMaxDepth || depth > s.cfg.ImpactMaxDepth {
		depth = s.cfg.ImpactMaxDepth
		if depth > RootCauseMaxDepth {
			depth = RootCauseMaxDepth
		}
	}

	now := time.Now()
	degraded := make([]string, 0, 6)
	axis := AxisFaultCode
	code, codeOK := FaultCodeOfRule(inc.Rule)
	family := inc.FaultFamily
	devices := map[uint64]*rootCauseDevice{anchor.ID: {ID: anchor.ID, Distance: 0, Res: anchor, resolved: true}}

	// ---- 症状锚点：轴退到族，设备集合 = 证据设备 ∪ 拓扑扩展 ----
	if inc.ScopeType == SymptomScopeTypeFA {
		axis = AxisFaultFamily
		code, codeOK = "", false
		rows, err := s.symptomEvidenceDevices(ctx, incidentID)
		switch {
		case err != nil:
			s.log.Warn("mechops: symptom evidence unavailable for root causes", "incident", incidentID, "err", err)
			degraded = append(degraded, DegradedSymptomEvidenceUnavailable)
		default:
			if len(rows) >= RootCauseMaxEvidence {
				degraded = append(degraded, DegradedEvidenceCapped)
			}
			for _, row := range rows {
				if row.ResourceID == 0 {
					continue
				}
				if _, ok := devices[row.ResourceID]; ok {
					continue
				}
				// Distance = -1（未知）：证据设备还没进拓扑图，它的跳数**不知道**。
				// 写成 0 会让它与锚点同分（proximity 0）且白拿 level_match 的 10 分
				// —— 0 的语义是"就是这台设备"，那是一个很强的结论。
				devices[row.ResourceID] = &rootCauseDevice{ID: row.ResourceID, Distance: -1}
			}
		}
	}

	// ---- 拓扑扩展：节点 → 资源。映射不到资源的节点不参与（没有台账就没有
	// 名字，也没有"这台设备的历史"可言）----
	//
	// topologyUsable 的判据是**拓扑新增的邻居数 > 0**，不是 `len(devices) > 1`。
	// 后者在症状锚点下是错的：症状的证据设备在进拓扑块**之前**就已经装进
	// devices 了，于是"零邻居"也会被判成"拓扑可用"，预算从 80 抬到 100 ——
	// 分数虚高，而且恰好在最需要区分"有没有拓扑依据"的那个场景里失效。
	topologyUsable := false
	if s.dep.Topology == nil || anchor.NodeID == nil {
		degraded = append(degraded, DegradedTopology)
	} else {
		nodes, err := s.dep.Topology.Impact(ctx, *anchor.NodeID, depth)
		if err != nil {
			// 不中断：与 DiagnosisTopology / DiagnosisImpact 同一条降级立场
			// （res.NodeID == nil 时它们是降级而不是报错），但**不静默**。
			s.log.Warn("mechops: root cause topology walk failed", "incident", incidentID, "err", err)
			degraded = append(degraded, DegradedTopology)
		} else {
			neighbours := 0
			for _, n := range nodes {
				if n.ResourceID == 0 {
					continue
				}
				dev, ok := devices[n.ResourceID]
				if ok {
					// 已在集合里（锚点自己 / 症状的证据设备）：只把距离修正成
					// 图上的真值。证据设备的初始距离是 -1（未知），所以这里用
					// `Distance < 0` 而不是 `== 0` —— 0 是锚点的专有语义。
					if dev.ID != anchor.ID && (dev.Distance < 0 || n.Distance < dev.Distance) {
						dev.Distance = n.Distance
					}
					if dev.ID != anchor.ID {
						neighbours++
					}
					continue
				}
				dev = &rootCauseDevice{ID: n.ResourceID, Distance: n.Distance}
				if s.rootCauseResource(ctx, dev) == nil {
					// 节点映射不到台账资源：不算邻居（它既没有名字也没有历史）。
					continue
				}
				devices[n.ResourceID] = dev
				neighbours++
			}
			topologyUsable = neighbours > 0
			if !topologyUsable {
				// 邻居一个都没映射出来 = 拓扑"不可用"，与 nil 端口同一条降级。
				degraded = append(degraded, DegradedTopology)
			}
		}
	}

	// ---- 设备集合上限（depth 过大时不让半个路段进来）----
	deviceIDs := s.rootCauseDeviceIDs(&devices, &degraded)

	// ---- 同轴证据的两条读路径 ----
	domains, _ := domFilter(sc)
	var (
		history []FaultHistoryRow
		briefs  []ActiveIncidentBrief
	)
	if axisKeyKnown(axis, codeOK, family) {
		query := FaultHistoryQuery{ResourceIDs: deviceIDs, Domains: domains, Window: RootCauseHistoryWindow}
		if axis == AxisFaultCode {
			query.RuleKey = RuleKeyOfFaultCode(code)
		} else {
			query.FaultFamily = family
		}
		history, err = s.dep.Alerts.FaultHistoryByResources(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("mechops: fault history: %w", err)
		}
		// 同一批设备、同一份谓词的第二问："现在响的是哪几条"。它同时服务本用例的
		// active_same 因子与 ImpactView.ActiveIncidents（见 ports.go 的说明）。
		briefs, err = s.dep.Alerts.ActiveIncidentsByResources(ctx, deviceIDs, domains, RootCauseActiveIncidentLimit)
		if err != nil {
			return nil, fmt.Errorf("mechops: active incidents: %w", err)
		}
	}

	histByDevice := make(map[uint64]*FaultHistoryRow, len(history))
	for i := range history {
		row := history[i]
		histByDevice[row.ResourceID] = &row
	}
	sameAxisActive := make(map[uint64][]ActiveIncidentBrief, len(briefs))
	anyActive := make(map[uint64][]ActiveIncidentBrief, len(briefs))
	for _, b := range briefs {
		anyActive[b.ResourceID] = append(anyActive[b.ResourceID], b)
		if briefMatchesAxis(b, axis, code, family) {
			sameAxisActive[b.ResourceID] = append(sameAxisActive[b.ResourceID], b)
		}
	}

	// ---- 模板可用性（template_only / family_only 的唯一分叉）----
	tpl, err := s.rootCauseTemplate(ctx, axis, code, codeOK)
	if err != nil {
		return nil, err
	}
	levelMatch := tpl != nil && tpl.LevelCode == currentLevel(inc)

	// 症状锚点的中心度：见 evidenceCentralityByDevice 的说明。码轴不算（那条
	// 轴上"根因"是同一个码，入链没有区分力）。
	inLinks := map[uint64]int{}
	if axis == AxisFaultFamily {
		inLinks = evidenceCentralityByDevice(deviceIDs, devices)
	}

	// ---- 候选：先同轴证据，再（仅当同轴未命中时）拓扑邻近 ----
	candidates := make([]*RootCauseCandidate, 0, len(deviceIDs))
	sameAxisEvidence := false
	for _, id := range deviceIDs {
		h := histByDevice[id]
		acts := sameAxisActive[id]
		if (h == nil || h.Total == 0) && len(acts) == 0 {
			continue
		}
		dev := devices[id]
		res := s.rootCauseResource(ctx, dev)
		if res == nil {
			// 有证据但台账解析不到这台设备：不出候选（写不出名字的"根因"没有
			// 排障价值），也不计入同轴命中 —— 否则会出现"有命中、零候选"。
			continue
		}
		sameAxisEvidence = true
		candidates = append(candidates, deviceCandidate(res, dev.Distance, axis, code, family, levelMatch, inLinks[id], h, acts, now))
	}
	neighboursActive := false
	if !sameAxisEvidence {
		for _, id := range deviceIDs {
			acts := anyActive[id]
			if len(acts) == 0 {
				continue
			}
			dev := devices[id]
			res := s.rootCauseResource(ctx, dev)
			if res == nil {
				continue
			}
			neighboursActive = true
			candidates = append(candidates, neighbourCandidate(res, dev.Distance, axis, acts, now))
		}
	}

	// ---- 知识（可选端口；本期恒 nil）----
	knowledgeHits := 0
	if s.dep.Knowledge != nil {
		got, kerr := s.dep.Knowledge.SuggestRootCauses(ctx, RootCauseKnowledgeQuery{
			IncidentID:   incidentID,
			FaultCode:    code,
			FaultFamily:  family,
			ResourceType: anchor.ResourceType,
			Keyword:      inc.Title,
			Limit:        RootCauseMaxN,
		})
		switch {
		case kerr != nil:
			// 查不了 ≠ 没命中：降级到下一级，并**在 degraded 里自曝**。
			s.log.Warn("mechops: root cause knowledge unavailable", "incident", incidentID, "err", kerr)
			degraded = append(degraded, DegradedKnowledgeUnavailable)
		default:
			candidates, knowledgeHits = mergeKnowledge(candidates, got, axis, now)
		}
	}

	// ---- 排序 → 截断（先截断再分配）----
	candidatesTotal := len(candidates)
	sortRootCauseCandidates(candidates)
	candidates = truncateRootCauseCandidates(candidates, limit)

	// T-47（§3.5-② 的第 3 条）：**截断之后**按榜单重算知识命中数再定级。
	//
	// 为什么必须改（这是一个**可达缺陷**，不是记性问题）：mergeKnowledge 返回的
	// 是截断**前**的命中数。一条 Score=1 的知识候选 → raw = 25*1/100 = 0 → 排在
	// 最后 → **被 Top-5 截掉**，但 mode 已经是 knowledge。结果是"声称有知识依据，
	// 却没有任何一行带知识出处"—— 这正是「不生成无出处结论」的反面。
	//
	// ⚠️ **变的是什么、不变的是什么**（改之前先读，别把它当成"降档"）：
	//
	//	变   retrieval_mode 不再是 knowledge（降级到下一档）＋ 榜上确实没有
	//	     knowledge 出处的候选
	//	不变 **score 不变（仍然是 100）** —— rootCauseBudget 里 knowledge 与
	//	     matched_topology **同为 100**，所以这一改没有动分数
	//
	// 为什么两档预算相同：它们同属「有证据上榜」这一档，区别在**证据来源**
	// （知识条目 vs 同轴历史 + 拓扑），不在证据的价值。分级的意义是让
	// retrieval_mode / degraded 说得准（"这批候选是按什么找出来的"），而不是
	// 让分数随口径抖动 —— 分数随口径抖动会让 Top-5 的金标集没法按
	// scoring_version 分批。**改预算表 = 动 T-31 已冻结的验收刻度**，不在本期。
	knowledgeHits = countBasis(candidates, BasisKnowledge)

	// ---- 定级（七级阶梯，命中即止）----
	mode := decideMode(rootCauseFlags{
		knowledgeHits:    knowledgeHits,
		sameAxisEvidence: sameAxisEvidence,
		topologyUsable:   topologyUsable,
		neighboursActive: neighboursActive,
		templateUsable:   tpl != nil,
		familyKnown:      family != "",
	})

	// ---- 兜底候选（定级**之后**生成；只有这一处能让候选从 0 变 1）----
	if len(candidates) == 0 {
		c := fallbackCandidateFor(mode, anchor, axis, code, tpl, family, inc.Rule, incidentID, levelMatch, inc.FirstFiredAt)
		if c == nil {
			// 候选为空只可能出现在兜底三档（前四档都以"有证据"为前提）。
			return nil, fmt.Errorf("mechops: root cause tier %s produced no candidate (invariant violated)", mode)
		}
		candidates = append(candidates, c)
		candidatesTotal = len(candidates)
	}

	// ---- 预算 → 分配 → 两条不变式 ----
	budget := RootCauseBudgetOf(mode)
	if budget <= 0 {
		return nil, fmt.Errorf("mechops: root cause tier %s has no budget (invariant violated)", mode)
	}
	raws := make([]int, len(candidates))
	for i, c := range candidates {
		raws[i] = c.RawScore
	}
	contributions := allocateContributions(raws, budget)
	sum := 0
	for i := range candidates {
		candidates[i].Rank = i + 1
		candidates[i].Contribution = contributions[i]
		if candidates[i].Evidence == nil {
			candidates[i].Evidence = []CandidateEvidence{}
		}
		if candidates[i].Factors == nil {
			candidates[i].Factors = []CandidateFactor{}
		}
		sum += candidates[i].Contribution
	}
	if sum != budget {
		return nil, fmt.Errorf("mechops: root cause contributions sum %d != score %d (invariant violated)", sum, budget)
	}
	// 兜底候选禁止带历史出处（设计 §6.2 的机读约束）。
	assertNoHistoryEvidence(candidates)
	// T-47：「不生成无出处结论」—— 每条候选至少一条出处（与上面那条断言并列，
	// 同一个文件，理由见 assertEveryCandidateHasEvidence 的注释）。
	assertEveryCandidateHasEvidence(candidates)

	if !sameAxisEvidence {
		degraded = append(degraded, DegradedNoHistory)
	}
	degraded = append(degraded, modeDegradations(mode)...)

	out := &RootCauseView{
		IncidentID:       incidentID,
		AnchorResourceID: anchor.ID,
		Axis:             string(axis),
		FaultCode:        code,
		FaultFamily:      family,
		RetrievalMode:    string(mode),
		Score:            budget,
		MaxScore:         RootCauseMaxScore,
		CandidatesTotal:  candidatesTotal,
		ScoringVersion:   RootCauseScoringVersion,
		GeneratedAt:      formatSymptomTime(now),
		Degraded:         normalizeDegraded(degraded),
		Candidates:       make([]RootCauseCandidate, 0, len(candidates)),
	}
	for _, c := range candidates {
		out.Candidates = append(out.Candidates, *c)
	}
	return out, nil
}

// symptomEvidenceDevices 读症状的证据设备（上限 RootCauseMaxEvidence）。
//
// 端口未装配时报错而不是返回空：调用方据 err 记 degraded —— "读不到证据"与
// "证据为空"是两件事，前者会让轴退化成一个设备，而没有任何提示。
func (s *Service) symptomEvidenceDevices(ctx context.Context, symptomID uint64) ([]EvidenceRow, error) {
	if s.dep.Symptoms == nil {
		return nil, fmt.Errorf("%w: mechops.symptom_not_wired", errs.ErrNotWiredYet)
	}
	return s.dep.Symptoms.ListSymptomEvidence(ctx, symptomID, RootCauseMaxEvidence)
}

// rootCauseResource 延迟解析并缓存设备台账行（解析失败也缓存，避免对同一台
// 设备重复打库）。
func (s *Service) rootCauseResource(ctx context.Context, dev *rootCauseDevice) *mechops.Resource {
	if dev == nil {
		return nil
	}
	if dev.resolved {
		return dev.Res
	}
	dev.resolved = true
	res, err := s.dep.Resources.GetResource(ctx, dev.ID)
	if err != nil {
		s.log.Warn("mechops: root cause device lookup failed", "resource", dev.ID, "err", err)
		return nil
	}
	dev.Res = res
	return res
}

// rootCauseDeviceIDs 把设备集合摊平成**升序** id 切片，并在超过上限时按
// (distance, id) 截断。
//
// 升序而不是 map 遍历顺序：IN 列表的顺序会影响某些执行计划的稳定性，而
// 排障要的是"两次请求同一个结果"。截断必须留下锚点（distance 0 排最前）。
func (s *Service) rootCauseDeviceIDs(devices *map[uint64]*rootCauseDevice, degraded *[]string) []uint64 {
	all := make([]*rootCauseDevice, 0, len(*devices))
	for _, dev := range *devices {
		all = append(all, dev)
	}
	if len(all) > RootCauseMaxDevices {
		sortRootCauseDevices(all)
		*degraded = append(*degraded, DegradedDevicesCapped)
		keep := make(map[uint64]*rootCauseDevice, RootCauseMaxDevices)
		for _, dev := range all[:RootCauseMaxDevices] {
			keep[dev.ID] = dev
		}
		*devices = keep
		all = all[:RootCauseMaxDevices]
	}
	out := make([]uint64, 0, len(all))
	for _, dev := range all {
		out = append(out, dev.ID)
	}
	sortUint64s(out)
	return out
}

// axisKeyKnown 判断这次查询有没有可用的轴键。
//
// 两个都为空时（码解析失败 + 存量行族为空）**不能**去查：没有谓词的
// FaultHistoryByResources 会把设备集合上**所有规则**的告警都数进"同轴历史"，
// 于是 unclassified 的诊断会被一堆无关告警抬成 matched_*，而它本来应该是
// 最诚实的那一档。
func axisKeyKnown(axis RootCauseAxis, codeOK bool, family string) bool {
	switch axis {
	case AxisFaultCode:
		return codeOK
	case AxisFaultFamily:
		return family != ""
	default:
		return false
	}
}

// briefMatchesAxis 判断一条活跃告警是否与本次锚点同轴。
func briefMatchesAxis(b ActiveIncidentBrief, axis RootCauseAxis, code, family string) bool {
	switch axis {
	case AxisFaultCode:
		c, ok := FaultCodeOfRule(b.Rule)
		return ok && c == code
	case AxisFaultFamily:
		return briefFaultFamily(b) == family && family != ""
	default:
		return false
	}
}

// briefFaultFamily 取一条告警的族：列优先，列空时**才**用模板映射兜底。
//
// 兜底是必要的：T-18 之前写入的存量行 fault_family 是空串，而它们的 rule 一定
// 能映射到族。不兜底会让"家族轴"在存量数据上永远匹配不到任何东西。
func briefFaultFamily(b ActiveIncidentBrief) string {
	if b.FaultFamily != "" {
		return b.FaultFamily
	}
	if code, ok := FaultCodeOfRule(b.Rule); ok {
		return FaultFamilyOfTemplate(code)
	}
	return ""
}

// rootCauseTemplate 解析可用模板；不可用（停用 / 软删 / 无码）返回 (nil, nil)。
//
// `errs.ErrNotFound` 是**预期**结果（T-19 治理会持续下线噪声规则），不是错误；
// 其它错误是存储故障，必须往上抛 —— 把它当成"模板不可用"会让一次数据库抖动
// 变成一批 family_only 诊断，而那正好是最容易被误读成"我们没有依据"的一档。
func (s *Service) rootCauseTemplate(ctx context.Context, axis RootCauseAxis, code string, codeOK bool) (*mechops.RuleTemplate, error) {
	if axis != AxisFaultCode || !codeOK || s.dep.Alerts == nil {
		return nil, nil
	}
	tpl, err := s.templateByRuleKey(ctx, RuleKeyOfFaultCode(code))
	switch {
	case err == nil:
		return tpl, nil
	case errors.Is(err, errs.ErrNotFound):
		return nil, nil
	default:
		return nil, fmt.Errorf("mechops: rule template %s: %w", code, err)
	}
}

// deviceCandidate 把"一台设备上的同轴证据"变成一条候选。
//
// active_same 取"历史里的活跃数"与"当前活跃列表非空"的**或**：两条路径的口径
// 略有差别（前者按 first_fired_at 切 90 天窗口，后者是当前库里的 open/ack/
// silenced 集合）。恰好在窗口下界之前触发、但至今仍 open 的告警只会被后者看到，
// 用与不用差 30 分 —— 而"它现在还在响"本来就是这个因子的定义。
func deviceCandidate(res *mechops.Resource, distance int, axis RootCauseAxis, code, family string, levelMatch bool, inLinks int, h *FaultHistoryRow, acts []ActiveIncidentBrief, now time.Time) *RootCauseCandidate {
	total, activeN := 0, 0
	last := time.Time{}
	if h != nil {
		total, activeN, last = h.Total, h.Active, h.LastFiredAt
	}
	activeSame := activeN > 0 || len(acts) > 0
	if last.IsZero() && len(acts) > 0 {
		last = acts[0].FirstFiredAt
	}
	metrics := candidateMetrics{
		ActiveSame:   activeSame,
		HistoryTotal: total,
		Distance:     distance,
		// level_match **只给锚点**（distance 0）：模板的 level_code 是"这条告警
		// 的级别"与"模板期望的级别"是否一致，而只有锚点这条告警的级别是我们
		// 手上的事实。邻居的级别不在本次 incident 上，拿它充数会把"级别一致"
		// 变成一条对所有人成立的空话（设计 §4.5 的 B/D/C 三行也确实没有这项分）。
		LevelMatch:  levelMatch && distance == 0,
		InLinks:     inLinks,
		LastFiredAt: last,
		Now:         now,
	}

	basis := BasisFaultHistory
	if activeSame {
		basis = BasisActiveIncident
	}
	c := &RootCauseCandidate{
		ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceName: res.Name,
		ResourceType: res.ResourceType, Distance: distance, Axis: string(axis),
		Title: deviceCandidateTitle(res, axis, family, total, activeN),
		Basis: basis,
	}
	if axis == AxisFaultCode {
		c.FaultCode = code
	}
	c.FaultFamily = family
	c.Factors = rootCauseFactors(metrics)
	for i := 0; i < len(acts) && i < 2; i++ {
		c.Evidence = appendEvidence(c.Evidence, CandidateEvidence{
			Kind: BasisActiveIncident, IncidentID: acts[i].ID, ResourceID: res.ID,
			Ref: acts[i].Rule, OccurredAt: formatSymptomTime(acts[i].FirstFiredAt),
		})
	}
	if total > 0 {
		ref := family
		if h != nil && h.RuleKey != "" {
			ref = h.RuleKey
		}
		c.Evidence = appendEvidence(c.Evidence, CandidateEvidence{
			Kind: BasisFaultHistory, ResourceID: res.ID, Ref: ref, Count: total,
			OccurredAt: formatSymptomTime(last),
		})
	}
	c.RawScore = rootCauseRawScore(c.Factors)
	return c
}

// evidenceCentralityByDevice 算症状锚点的"入链数"代理。
//
// 设计 §4.2 的原话是"证据集合里**指向本设备**的入链数"，规则是
// min(24, 8 × ⌊入链数/2⌋)。真正按边求入度需要为**每台证据设备**各跑一次图遍历
// （n 次 BFS，n 可达 50），而它的实际作用只是同族候选之间的**次要区分项**
// （主项是 active / history / proximity）。所以这里用一次锚点走图得到的距离表
// 做一个确定性代理：
//
//	入链数(d) = 距离锚点比 d **更远**的证据设备台数
//
// 直觉：挂在它下游的设备越多，它越可能是这一段的原因（因果方向上游 → 下游）。
// 代理是**单调**的（越靠近锚点入链越多），与 §4.2 的意图同向，且与 n 无关。
// 这是本实现的已知偏差，写在报告里；T-47 若要做严格的边级入度，替换本函数即可
// （算法与契约都不用动）。
func evidenceCentralityByDevice(deviceIDs []uint64, devices map[uint64]*rootCauseDevice) map[uint64]int {
	out := make(map[uint64]int, len(deviceIDs))
	for _, id := range deviceIDs {
		dev, ok := devices[id]
		if !ok || dev.Distance < 0 {
			// 距离未知 = 不在拓扑集合里，入链无从谈起（不拿 -1 去比较，否则
			// 它会"比所有设备都远"从而一个更远的都数不到，或反过来数错）。
			continue
		}
		farther := 0
		for _, other := range deviceIDs {
			if other == id {
				continue
			}
			otherDev, ok := devices[other]
			if !ok || otherDev.Distance < 0 {
				continue
			}
			if otherDev.Distance > dev.Distance {
				farther++
			}
		}
		if farther > 0 {
			out[id] = farther
		}
	}
	return out
}

// neighbourCandidate 是 `topology_only` 那一档的一行：设备上有活跃告警（不同码）。
//
// 它**不主张同码因果**：因子只有拓扑邻近与时效，basis 明确写
// topology_neighbour，标题里也写清楚"与本次不同码"。
func neighbourCandidate(res *mechops.Resource, distance int, axis RootCauseAxis, acts []ActiveIncidentBrief, now time.Time) *RootCauseCandidate {
	last := acts[0].FirstFiredAt
	briefCode := ""
	if code, ok := FaultCodeOfRule(acts[0].Rule); ok {
		briefCode = code
	}
	c := &RootCauseCandidate{
		ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceName: res.Name,
		ResourceType: res.ResourceType, Distance: distance, Axis: string(axis),
		FaultCode:   briefCode,
		FaultFamily: briefFaultFamily(acts[0]),
		Title: fmt.Sprintf("%s 上有活跃告警 %s（与本次不同码，仅按拓扑邻近推测）",
			orDefault(res.ResourceCode, uitoa(res.ID)), acts[0].Rule),
		Basis: BasisTopologyNeighbour,
	}
	c.Factors = rootCauseFactors(candidateMetrics{Distance: distance, LastFiredAt: last, Now: now})
	for i := 0; i < len(acts) && i < RootCauseEvidencePerCandidate; i++ {
		c.Evidence = appendEvidence(c.Evidence, CandidateEvidence{
			Kind: BasisTopologyNeighbour, IncidentID: acts[i].ID, ResourceID: res.ID,
			Ref: acts[i].Rule, OccurredAt: formatSymptomTime(acts[i].FirstFiredAt),
		})
	}
	c.RawScore = rootCauseRawScore(c.Factors)
	return c
}

// deviceCandidateTitle 是给人看的一行字。
//
// 刻意不写"原因是 X"：本接口只产出**根因推测**（AGENTS「明确区分代码发现、
// 根因推测与现场证据」），标题陈述的是证据而不是结论。
func deviceCandidateTitle(res *mechops.Resource, axis RootCauseAxis, family string, total, activeN int) string {
	name := orDefault(res.ResourceCode, uitoa(res.ID))
	if axis == AxisFaultFamily {
		return fmt.Sprintf("%s 的 %s 类故障（历史 %d 次，当前未恢复 %d 条）", name, orDefault(family, "未归类"), total, activeN)
	}
	return fmt.Sprintf("%s 的同码故障（历史 %d 次，当前未恢复 %d 条）", name, total, activeN)
}

// sortRootCauseDevices 按 (distance 升序, id 升序) 排设备 —— 截断时先丢最远的。
//
// 距离未知（-1，症状的证据设备还没进拓扑图）按"最远"处理：它没有拓扑依据，
// 不该因为 -1 比 0 小就排在锚点前面。截断必须**先保住锚点**（distance 0）。
func sortRootCauseDevices(list []*rootCauseDevice) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0; j-- {
			a, b := list[j-1], list[j]
			ad, bd := sortableDistance(a), sortableDistance(b)
			if ad < bd || (ad == bd && a.ID <= b.ID) {
				break
			}
			list[j-1], list[j] = list[j], list[j-1]
		}
	}
}

// sortableDistance 把"未知"折成一个大数（排序用，不改原值）。
func sortableDistance(dev *rootCauseDevice) int {
	if dev.Distance < 0 {
		return RootCauseMaxDevices
	}
	return dev.Distance
}

// sortUint64s 是插入排序（n <= 60，且要的是稳定可预测，不引第三个 import）。
func sortUint64s(list []uint64) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j] < list[j-1]; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}
