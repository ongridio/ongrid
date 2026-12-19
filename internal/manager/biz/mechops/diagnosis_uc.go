package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TopologyView is the GET /diagnosis/topology payload.
type TopologyView struct {
	Nodes []ImpactNode `json:"nodes"`
	Edges []TopoEdge   `json:"edges"`
}

// TopoEdge is one rendered relation (the underlying graph may contain more).
type TopoEdge struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
}

// DiagnosisTopology walks the topology graph around one resource. The entry
// point is always primary_resource_id so the domain check happens before any
// node expansion (HLD 11.2).
func (s *Service) DiagnosisTopology(ctx context.Context, sc Scope, resourceID uint64, depth int) (*TopologyView, error) {
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	if depth <= 0 || depth > s.cfg.ImpactMaxDepth {
		depth = s.cfg.ImpactMaxDepth
	}
	out := &TopologyView{Nodes: []ImpactNode{}, Edges: []TopoEdge{}}
	if res.NodeID == nil || s.dep.Topology == nil {
		out.Nodes = append(out.Nodes, ImpactNode{
			NodeID: 0, NodeType: res.ResourceType, Name: res.Name,
			ResourceID: res.ID, SectionCode: res.SectionCode, StakeNumber: res.StakeNumber,
		})
		return out, nil
	}
	nodes, err := s.dep.Topology.Impact(ctx, *res.NodeID, depth)
	if err != nil {
		return nil, err
	}
	out.Nodes = nodes
	for i := 1; i < len(nodes); i++ {
		out.Edges = append(out.Edges, TopoEdge{
			Source: uitoa(nodes[0].NodeID), Target: uitoa(nodes[i].NodeID), Kind: "propagates",
		})
	}
	return out, nil
}

// ImpactView is the GET /diagnosis/impact payload.
//
// 既有四个字段的语义与顺序**不变**（T-31 只增字段）。新增五处全部是"下钻一跳"
// 需要的东西，聚合口径（拓扑 BFS、域过滤、按 section/stake 收敛）零改动。
type ImpactView struct {
	AffectedResources []*mechops.Resource `json:"affected_resources"`
	AffectedSites     []string            `json:"affected_sites"`
	Summary           map[string]int      `json:"summary"`

	// ---- T-31 追加（只增字段，既有调用方行为不变）----

	// Total 是受影响资源的**总数**（去重后）。**不可知时为 null**。
	//
	// 为什么是可空而不是 int：这个字段曾经写成 `Total = len(AffectedResources)`，
	// 于是"250 台同工区设备"会回 `affected_resources=200 / truncated=true /
	// total=200` —— **既然截断了，总数不可能正好等于页大小**，两个字段互相打脸，
	// 而前端渲染"影响 200 台"就是一次静默低报。一个字段有两个含义时，读的人分
	// 不出来；所以它只有"数"和"不知道"两态，绝不拿"本页条数"冒充总数。
	//
	// 三种情况（判据在 enrichImpact，别在别处另算一遍）：
	//
	//	无拓扑过滤              = ListResources 的 total（含锚点，见下）
	//	有拓扑过滤、未撞上限    = len(AffectedResources)（全量都看过，过滤后即总数）
	//	有拓扑过滤、撞了上限    = **nil**（到底多少台能通过过滤，不可知）
	//
	// ⚠️ 无拓扑过滤时这个数**包含被排除的锚点**（锚点是原因，不是受害面）：它是
	// "该 section 上被扫到的资源台数"，不是"受影响台数"。两者相差 1 台，且
	// 这一点由 Truncated 的判据（`total > len(rows)`）保证不会被误读成截断。
	//
	// ⚠️ 与根因视图的 `score` 是两回事 —— **Total 是数量，score 是诊断证据量**，
	// 字段名不撞、语义无关，不要互相换算。
	Total *int `json:"total"`
	// Truncated 为 true 表示本次只扫到 PageSize（200）行，**真实集合可能更大**。
	//
	// 消费方硬规则：为 true 时 `summary` / `affected_fa_ids` / `active_incidents`
	// **全部是下界**（它们都由那 200 行派生），不得当成精确值展示或参与统计。
	Truncated bool `json:"truncated"`
	// AffectedFAIDs 是受影响资源涉及的活跃功能体（升序去重）。
	//
	// 它让"影响面 → 症状列表"成为一跳：`GET /symptoms?fa_id=<其一>`。
	// 来源是 FaIDsOfResources **一次批量**查询（不是 N 次）。缺失 key = 该设备
	// 不在任何活跃功能体里 —— **不猜**。FaRepo 未装配时给空数组、不报错。
	AffectedFAIDs []uint64 `json:"affected_fa_ids"`
	// ActiveIncidents 是受影响资源上**当前未恢复**的告警简报（上限 50）。
	//
	// 为什么必须有：影响面回答"坏了多大一片"，但排障的下一句一定是"现在还在响
	// 的是哪几条"。没有它，前端只能拿 `/alerts?resource_type=` 去猜，而那个键是
	// 按类型过滤的，会把整个路段同类型设备全捞回来。
	ActiveIncidents []ImpactIncidentBrief `json:"active_incidents"`
	// ActiveTruncated 独立于 Truncated：200 台设备上可能有 500 条活跃告警。
	ActiveTruncated bool `json:"active_truncated"`
}

// ImpactIncidentBrief 是影响面里的一条活跃告警简报。
//
// 刻意不复用 biz.IncidentRow：那一份有 20+ 列（labels / annotations / runbook /
// 各类时间戳），而这里要的是"一眼看清现在还在响什么"。FaultCode 是归一后的
// 规则码（FaultCodeOfRule），解析不出就是空串 —— **不猜**。
type ImpactIncidentBrief struct {
	ID          uint64 `json:"id"`
	ResourceID  uint64 `json:"resource_id"`
	LevelCode   string `json:"level_code"`
	Status      string `json:"status"`
	FaultCode   string `json:"fault_code"`
	FaultFamily string `json:"fault_family"`
	Title       string `json:"title"`
	// FirstFiredAt 是 RFC3339 带本地偏移（与 formatSymptomTime 同款）。
	FirstFiredAt string `json:"first_fired_at"`
}

// ImpactActiveIncidentLimit 是影响面里活跃告警简报的条数上限。
//
// 与根因视图的 RootCauseActiveIncidentLimit 同值但**不同用途**：这里限的是
// 响应体大小（R-5：200 资源 + 50 告警 ≈ 100KB 量级），那里限的是出处条数。
const ImpactActiveIncidentLimit = 50

// DiagnosisImpact aggregates the impact surface by section / stake, starting
// from one resource, one functional asset, or one section.
//
// P2-10 / FR-402: at least one anchor (resource_id / fa_id / section_code /
// stake_number) is required; a bare call must not return the whole ledger.
// faID is optional/variadic so existing callers keep compiling.
func (s *Service) DiagnosisImpact(ctx context.Context, sc Scope, sectionCode, stakeNumber string, resourceID *uint64, faID ...uint64) (*ImpactView, error) {
	var wantFA uint64
	if len(faID) > 0 {
		wantFA = faID[0]
	}
	if resourceID == nil && wantFA == 0 && strings.TrimSpace(sectionCode) == "" && strings.TrimSpace(stakeNumber) == "" {
		return nil, invalid("one of resource_id, fa_id, section_code or stake_number is required")
	}
	if wantFA > 0 {
		return s.diagnosisImpactByFA(ctx, sc, sectionCode, stakeNumber, wantFA)
	}
	q := ResourceQuery{Page: Page{Page: 1, PageSize: 200}, SectionCode: sectionCode}
	q.Domains, _ = domFilter(sc)
	anchorNodeID := uint64(0)
	if resourceID != nil {
		res, err := s.dep.Resources.GetResource(ctx, *resourceID)
		if err != nil {
			return nil, err
		}
		if err := requireDomain(sc, res.Dom); err != nil {
			return nil, err
		}
		q.SectionCode = res.SectionCode
		if res.NodeID != nil {
			anchorNodeID = *res.NodeID
		}
		if stakeNumber == "" {
			stakeNumber = res.StakeNumber
		}
	}
	rows, total, err := s.dep.Resources.ListResources(ctx, q)
	if err != nil {
		return nil, err
	}
	out := &ImpactView{AffectedResources: []*mechops.Resource{}, AffectedSites: []string{}, Summary: map[string]int{}}
	seenSite := map[string]struct{}{}
	appendResource := func(r *mechops.Resource) {
		if r == nil {
			return
		}
		out.AffectedResources = append(out.AffectedResources, r)
		seenSite[r.SiteCode] = struct{}{}
		out.Summary[r.ResourceType]++
	}
	// 分页被截断 = 这次只扫到 200 行，真实受影响集合可能更大。这个事实必须
	// 透出（Truncated），不能静默 —— 否则"12 台"与"1200 台里的 12 台"长得一样。
	//
	// 判据用 `sourceTotal > len(rows)`（**拉取**被截断），不是
	// `sourceTotal > len(affected)`：后者会把"锚点被排除"也算成截断（有锚点时
	// affected 恒比 sourceTotal 少一台），于是每次带锚点的查询都会误报 truncated。
	sourceTotal := total
	capped := sourceTotal > int64(len(rows))

	// #57: when the anchor resource is mapped onto a topology node and the
	// Topology port is wired, the impact set is the *downstream* set of that
	// node — walked by WalkImpact (depth-bounded, cycle-safe) inside the
	// adapter. Candidates stay section/dom scoped: cross-section impact would
	// leak outside the caller's authorization domain (#55).
	if resourceID != nil && anchorNodeID != 0 && s.dep.Topology != nil {
		nodes, err := s.dep.Topology.Impact(ctx, anchorNodeID, s.cfg.ImpactMaxDepth)
		if err != nil {
			return nil, err
		}
		if len(nodes) > 0 {
			wanted := make(map[uint64]struct{}, len(nodes))
			for _, n := range nodes {
				if n.NodeID != 0 {
					wanted[n.NodeID] = struct{}{}
				}
			}
			for _, r := range rows {
				if r.NodeID == nil {
					continue
				}
				if _, ok := wanted[*r.NodeID]; !ok {
					continue
				}
				if r.ID == *resourceID {
					continue // the anchor is the cause, not the blast radius
				}
				appendResource(r)
			}
			for site := range seenSite {
				out.AffectedSites = append(out.AffectedSites, site)
			}
			s.enrichImpact(ctx, sc, out, impactTotals{sourceTotal: sourceTotal, fetched: len(rows), topologyFiltered: true, capped: capped})
			return out, nil
		}
	}

	// Degraded path (topology unwired or the resource has no node): same
	// section, minus the anchor. The stake filter only applies to a pure
	// section listing — with an anchor it would collapse the set to the anchor
	// itself (fixtures use distinct stakes per resource).
	for _, r := range rows {
		if resourceID != nil {
			if r.ID == *resourceID {
				continue
			}
		} else if stakeNumber != "" && r.StakeNumber != "" && r.StakeNumber != stakeNumber {
			continue
		}
		appendResource(r)
	}
	// ⚠️ 降级路径**刻意不 flush** seenSite：既有行为就是"只有走拓扑过滤时才回填
	// affected_sites"。T-31 只加字段，不顺手改既有语义（改了就不是"聚合口径零
	// 改动"，而是把它混进一次没人审过的行为变更里）。
	s.enrichImpact(ctx, sc, out, impactTotals{sourceTotal: sourceTotal, fetched: len(rows), capped: capped})
	return out, nil
}

// diagnosisImpactByFA resolves a functional asset into its member resources
// (P2-10): an fa_id anchor expands to every member device inside the caller's
// domain. The FA itself must be visible (requireDomain on its dom).
func (s *Service) diagnosisImpactByFA(ctx context.Context, sc Scope, sectionCode, stakeNumber string, faID uint64) (*ImpactView, error) {
	if s.dep.FA == nil || s.dep.Resources == nil {
		return nil, fmt.Errorf("%w: functional assets or resources are not wired", errs.ErrNotWiredYet)
	}
	fa, err := s.dep.FA.GetFA(ctx, faID)
	if err != nil {
		return nil, err
	}
	if fa == nil {
		return nil, notFound("functional asset")
	}
	if err := requireDomain(sc, fa.Dom); err != nil {
		return nil, err
	}
	members, err := s.dep.FA.ListMembers(ctx, faID)
	if err != nil {
		return nil, err
	}
	memberIDs := make(map[uint64]struct{}, len(members))
	ids := make([]uint64, 0, len(members))
	for _, m := range members {
		if m == nil || m.ResourceID == 0 {
			continue
		}
		if _, dup := memberIDs[m.ResourceID]; dup {
			continue
		}
		memberIDs[m.ResourceID] = struct{}{}
		ids = append(ids, m.ResourceID)
	}
	out := &ImpactView{AffectedResources: []*mechops.Resource{}, AffectedSites: []string{}, Summary: map[string]int{}}
	seenSite := map[string]struct{}{}
	var total int64
	truncated := false
	if len(ids) > 0 {
		q := ResourceQuery{Page: Page{Page: 1, PageSize: 200}, IDs: ids}
		if sectionCode != "" {
			q.SectionCode = sectionCode
		}
		q.Domains, _ = domFilter(sc)
		rows, srcTotal, lerr := s.dep.Resources.ListResources(ctx, q)
		if lerr != nil {
			return nil, lerr
		}
		total = srcTotal
		if total > int64(len(ids)) {
			// The member id list is the authoritative universe for this branch.
			total = int64(len(ids))
		}
		added := 0
		for _, r := range rows {
			if r == nil {
				continue
			}
			if _, ok := memberIDs[r.ID]; !ok {
				continue
			}
			if sectionCode != "" && r.SectionCode != sectionCode {
				continue
			}
			if stakeNumber != "" && r.StakeNumber != "" && r.StakeNumber != stakeNumber {
				continue
			}
			if !domAllowed(sc, r.Dom) {
				continue
			}
			out.AffectedResources = append(out.AffectedResources, r)
			seenSite[r.SiteCode] = struct{}{}
			out.Summary[r.ResourceType]++
			added++
			if added >= 200 {
				truncated = true
				break
			}
		}
		if int64(added) < total {
			truncated = true
		}
		for site := range seenSite {
			out.AffectedSites = append(out.AffectedSites, site)
		}
	}
	// With the fa_id anchor the returned set is already scoped to the FA, so
	// the post-filter total is known unless truncated.
	if truncated {
		out.Total = nil
		out.Truncated = true
	} else {
		totalInt := len(out.AffectedResources)
		out.Total = &totalInt
		out.Truncated = false
	}
	out.AffectedFAIDs = []uint64{faID}
	out.ActiveIncidents = []ImpactIncidentBrief{}
	s.enrichImpact(ctx, sc, out, impactTotals{
		sourceTotal: int64(len(out.AffectedResources)), fetched: len(out.AffectedResources),
		topologyFiltered: true, capped: truncated,
	})
	if !containsUint64(out.AffectedFAIDs, faID) {
		out.AffectedFAIDs = append(out.AffectedFAIDs, faID)
		sortUint64s(out.AffectedFAIDs)
	}
	return out, nil
}

func containsUint64(list []uint64, v uint64) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// impactTotals 是 enrichImpact 判断"总数可不可知"的输入。
//
// 单独一个结构体而不是多传几个参数：这三件事必须一起看（只看 len(affected)
// 就会得到"截断时总数等于页大小"那个自相矛盾的结果）。
type impactTotals struct {
	// sourceTotal 是 ListResources 返回的总行数（**过滤前**，含锚点）。
	sourceTotal int64
	// fetched 是本次真正拉回来的行数（上限 = 查询的 PageSize）。
	fetched int
	// topologyFiltered 表示这一页是"按拓扑过滤过"的集合。过滤是**在拉回来的
	// 200 行上做的**，所以过滤后的总数只有在"没被截断"时才可信。
	topologyFiltered bool
	// capped 表示拉取撞了 PageSize 上限（sourceTotal > fetched）。
	capped bool
}

// enrichImpact 填 T-31 新增的那几处（数量 / 截断 / fa_id / 活跃告警）。
//
// 放在聚合之后一次算完，而不是散在两个分支里：聚合口径（拓扑 BFS、域过滤、
// 按 section 收敛）一行都没动，新增字段只在"结果已经确定"之后补 —— 这样
// #55/#57 的既有行为不可能被这次改动影响。
func (s *Service) enrichImpact(ctx context.Context, sc Scope, out *ImpactView, t impactTotals) {
	switch {
	case t.topologyFiltered && t.capped:
		// 过滤在"不完整的 200 行"上做的 → 过滤后的总数不可知。**给 nil，不给
		// len(affected)**：那个数恰好等于页大小，看起来像一个精确的总数。
		out.Total = nil
		out.Truncated = true
	case t.topologyFiltered:
		// 拉取未撞上限 = 该 section 的全部行都看过了，过滤后就是真总数。
		total := len(out.AffectedResources)
		out.Total = &total
		out.Truncated = false
	default:
		total := int(t.sourceTotal)
		out.Total = &total
		out.Truncated = t.capped
	}
	out.AffectedFAIDs = []uint64{}
	out.ActiveIncidents = []ImpactIncidentBrief{}

	resourceIDs := make([]uint64, 0, len(out.AffectedResources))
	for _, r := range out.AffectedResources {
		if r != nil {
			resourceIDs = append(resourceIDs, r.ID)
		}
	}
	if len(resourceIDs) == 0 {
		return
	}

	// 影响面 → 症状列表的一跳：一次批量反查，不是 N 次。
	if s.dep.FA != nil {
		byResource, err := s.dep.FA.FaIDsOfResources(ctx, resourceIDs)
		if err != nil {
			// 不中断：fa_id 是"多一条下钻路径"，缺它不影响影响面本身。
			// 但要留痕（不得静默丢弃错误）。
			s.log.Warn("mechops: impact fa lookup failed", "resources", len(resourceIDs), "err", err)
		} else {
			seen := make(map[uint64]struct{}, len(byResource))
			for _, faID := range byResource {
				if _, ok := seen[faID]; ok {
					continue
				}
				seen[faID] = struct{}{}
				out.AffectedFAIDs = append(out.AffectedFAIDs, faID)
			}
			sortUint64s(out.AffectedFAIDs)
		}
	}

	if s.dep.Alerts == nil {
		return
	}
	domains, _ := domFilter(sc)
	// 多取一条用来判断"是否被截断"（ActiveTruncated 必须是真截断，不能靠
	// len == limit 猜 —— 恰好 50 条时那个推断会误报）。
	briefs, err := s.dep.Alerts.ActiveIncidentsByResources(ctx, resourceIDs, domains, ImpactActiveIncidentLimit+1)
	if err != nil {
		s.log.Warn("mechops: impact active incidents failed", "resources", len(resourceIDs), "err", err)
		return
	}
	if len(briefs) > ImpactActiveIncidentLimit {
		briefs = briefs[:ImpactActiveIncidentLimit]
		out.ActiveTruncated = true
	}
	for _, b := range briefs {
		code, _ := FaultCodeOfRule(b.Rule)
		out.ActiveIncidents = append(out.ActiveIncidents, ImpactIncidentBrief{
			ID: b.ID, ResourceID: b.ResourceID, LevelCode: b.LevelCode, Status: b.Status,
			FaultCode: code, FaultFamily: b.FaultFamily, Title: b.Title,
			FirstFiredAt: formatSymptomTime(b.FirstFiredAt),
		})
	}
}

// InvestigationView is the three-key payload of
// GET /diagnosis/investigation/{incidentId}. All three keys always exist.
type InvestigationView struct {
	CodeFindings        []map[string]any `json:"code_findings"`
	RootCauseHypothesis string           `json:"root_cause_hypothesis"`
	FieldEvidence       []string         `json:"field_evidence"`
	Status              string           `json:"status"`
}

// Investigation merges the alert investigator output. When the investigator
// is unavailable the three keys are still returned (empty) with status=no_report
// (P2-11: "no AI report exists" must not be confused with a system failure —
// a real store error still reports status=failed).
func (s *Service) Investigation(ctx context.Context, sc Scope, incidentID uint64) (*InvestigationView, error) {
	if _, err := s.alertWithDomain(ctx, sc, incidentID); err != nil {
		return nil, err
	}
	events, _, err := s.dep.Alerts.ListEvents(ctx, Page{Page: 1, PageSize: 50}, incidentID)
	if err != nil {
		return nil, err
	}
	out := &InvestigationView{CodeFindings: []map[string]any{}, RootCauseHypothesis: "", FieldEvidence: []string{}, Status: "ok"}

	// D-14: the AI investigation report is the primary source for the three
	// keys. code_findings ← tool-call entries of evidence_json,
	// root_cause_hypothesis ← root_cause; the timeline messages stay in
	// field_evidence as the human/AI supplement.
	if s.dep.Investigator != nil {
		report, err := s.dep.Investigator.Report(ctx, incidentID)
		switch {
		case err == nil && report != nil:
			out.Status = orDefault(report.Status, "ok")
			out.RootCauseHypothesis = strings.TrimSpace(report.RootCause)
			out.CodeFindings = evidenceFindings(report.EvidenceJSON)
		case err != nil && !errors.Is(err, errs.ErrNotFound):
			// A store failure must not masquerade as "no investigation".
			out.Status = "failed"
			s.log.Warn("mechops: investigation report read failed", "incident", incidentID, "err", err)
		}
	}

	for _, ev := range events {
		if ev.EventType != "ai_initial_diagnosis" && ev.EventType != "note" {
			continue
		}
		if ev.Message == "" {
			continue
		}
		out.FieldEvidence = append(out.FieldEvidence, ev.Message)
		if ev.EventType != "ai_initial_diagnosis" {
			continue
		}
		// The initial-diagnosis event carries a structured summary
		// ({summary, root_cause, confidence}); project it so the three keys are
		// populated even before (or without) a persisted report row.
		var diagnosis struct {
			Summary    string   `json:"summary"`
			RootCause  string   `json:"root_cause"`
			Confidence *float64 `json:"confidence"`
		}
		if err := json.Unmarshal([]byte(ev.Message), &diagnosis); err != nil {
			continue
		}
		if out.RootCauseHypothesis == "" && diagnosis.RootCause != "" {
			out.RootCauseHypothesis = diagnosis.RootCause
			out.Status = "ok"
		}
		finding := map[string]any{"source": "ai_initial_diagnosis", "summary": diagnosis.Summary}
		if diagnosis.RootCause != "" {
			finding["root_cause"] = diagnosis.RootCause
		}
		if diagnosis.Confidence != nil {
			finding["confidence"] = *diagnosis.Confidence
		}
		out.CodeFindings = append(out.CodeFindings, finding)
	}
	// Three keys always exist; status carries the reason when nothing filled
	// them. No report and no timeline is "no AI investigation yet" (no_report),
	// not a system failure; Status=failed is reserved for a real read error.
	if len(out.CodeFindings) == 0 && out.RootCauseHypothesis == "" && len(out.FieldEvidence) == 0 && out.Status == "ok" {
		out.Status = "no_report"
	}
	return out, nil
}

// evidenceFindings projects evidence_json (an array of tool-call summaries)
// onto code_findings. Malformed JSON degrades to an empty list — a broken
// report must not fail the whole diagnosis endpoint.
func evidenceFindings(evidenceJSON string) []map[string]any {
	out := []map[string]any{}
	raw := strings.TrimSpace(evidenceJSON)
	if raw == "" {
		return out
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return out
	}
	for _, item := range items {
		if item == nil {
			continue
		}
		out = append(out, item)
	}
	return out
}

// ---------------------------------------------------------------------------
// T-47 根因质量报表（FR-604）：GET /v1/mechops/ai-eval/root-cause/quality
//
// 放在 diagnosis_uc.go 而不是 ai_eval_uc.go 的唯一理由：**它质询的是
// /diagnosis/root-causes 的输出**（那条用例在 root_cause_uc.go）。实体与用例
// 挨着"被质询的那一侧"，读的人不必在两万行之外去找 payload 的来源。
// 复算器（纯函数）仍在 ai_eval_uc.go §2 —— 那里没有 IO，可以被单测直接调。
//
// ## 这张报表回答三个问题（painted 在字段上，不写在文档里）
//
//  1. **贡献值可复算吗**（`recompute`）：拿每条样本的 RootCauseView 过一遍
//     独立的复算器（10 条校验）。
//  2. **有没有无出处的结论**（`evidence`）：missing_evidence_rows 必须是 0，
//     mode/basis 必须相容（mode=knowledge ⇒ 榜上有 knowledge 出处）。
//  3. **Top-5 命中率是多少**（`top5`）：**本期证明不了** —— 没有金标集
//     （T-48 的种子资产）。所以它是 unverified / no_golden_set，而不是"0%"。
//
// ## 一段话给业务
//
// 「压缩比 / P1 漏报 / 贡献值可复算 / 无出处结论 这四个现在能证明；Top-5 要等
// T-48 的金标集、误合并要等标注攒到 200 条。**没有一个是"我先用自造样本跑一下
// 然后说达标"**。」verdict 只由产品库的数据决定，报表没有任何"环境/测试"开关
// —— 有开关就有"我打开一下看看是不是 pass"。
// ---------------------------------------------------------------------------

// RootCauseQualityQuery 是质量报表的入参。
type RootCauseQualityQuery struct {
	From time.Time
	To   time.Time
	// Samples 是重算样本条数；0 → model 的 params.samples_per_run。
	// **上界是 params.samples_per_run**（不信任查询参数把成本放大）。
	Samples int
	// Domains 由用例层按调用方 scope 填（fail-closed）。
	Domains []string
}

// QualityWindow 回显窗口。
type QualityWindow struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// QualitySamples 是样本一段：取了几条、成功几条、失败几条。
//
// `Failed` 不是错误：`RootCauses` 对单条告警可能 403/未找到（告警已删、锚点
// 资源缺失）。**失败不计入分母**，但必须看得见 —— 静默跳过会让"50 条里 30 条
// 算不出来"看起来像"这 20 条全对"。
type QualitySamples struct {
	Requested int  `json:"requested"`
	Evaluated int  `json:"evaluated"`
	Failed    int  `json:"failed"`
	Truncated bool `json:"truncated"`
}

// RecomputeStat 是「贡献值可复算」一段。
//
// `ByField` 按字段名数失配 —— 它不是展示细节，而是"哪一类不变式被破了"的
// 机读信号（contribution 破了说明分配逻辑变了，rank 破了说明排序不稳定）。
type RecomputeStat struct {
	Checked       int            `json:"checked"`
	OK            int            `json:"ok"`
	Mismatched    int            `json:"mismatched"`
	ByField       map[string]int `json:"by_field"`
	Verdict       string         `json:"verdict"`
	VerdictReason string         `json:"verdict_reason"`
}

// EvidenceStat 是「无出处结论 = 0」一段。
//
// `MissingEvidenceRows` 是**行级**计数（一条样本里只要有候选缺出处就 +1）——
// 验收原文写的就是"无出处结论 = 0"，而"结论"是一行诊断不是一个候选。
type EvidenceStat struct {
	Candidates                  int    `json:"candidates"`
	MissingEvidenceRows         int    `json:"missing_evidence_rows"`
	ModeBasisInconsistent       int    `json:"mode_basis_inconsistent"`
	RollbackWithHistoryEvidence int    `json:"rollback_with_history_evidence"`
	Verdict                     string `json:"verdict"`
	VerdictReason               string `json:"verdict_reason"`
}

// GoldenSet 是金标集一段（T-48 的种子资产；本期恒为"没有"）。
type GoldenSet struct {
	Cases          int    `json:"cases"`
	MinCases       int    `json:"min_cases"`
	Present        bool   `json:"present"`
	ScoringVersion string `json:"scoring_version"`
}

// RetrievalModeRow 是 7 值闭集直方图的一行。
//
// 7 行**全部出现**（包括计数为 0 的）—— 只回实际出现的取值会让"knowledge 一条
// 都没有"与"knowledge 这一档不存在"变成同一个读数，而预算表恰好有 7 档。
type RetrievalModeRow struct {
	Mode    string `json:"mode"`
	Samples int    `json:"samples"`
}

// RootCauseQualityView 是 GET /v1/mechops/ai-eval/root-cause/quality 的响应体。
//
// **是报表结构，不是 {items,total}**（同 /symptoms/shadow 的理由）。
//
// 四个 verdict 段（top5 / recompute / evidence + 行级 verdict）：`top5` 是主
// 指标（带 `hit_rate_bp` —— 它是**可空 bp**：nil ⟺ unverified），其余三段是
// 计数断言（没有 bp 字段，因此不存在 0 与 NULL 的歧义）。
type RootCauseQualityView struct {
	Window          QualityWindow      `json:"window"`
	Model           MergeModelView     `json:"model"`
	Params          QualityParamsFact  `json:"params"`
	Samples         QualitySamples     `json:"samples"`
	Top5            top5Stat           `json:"top5"`
	Recompute       RecomputeStat      `json:"recompute"`
	Evidence        EvidenceStat       `json:"evidence"`
	GoldenSet       GoldenSet          `json:"golden_set"`
	ByRetrievalMode []RetrievalModeRow `json:"by_retrieval_mode"`
	Truncated       bool               `json:"truncated"`
	Notes           []string           `json:"notes"`
}

// QualityParamsFact 是质量模型的参数段落。
type QualityParamsFact struct {
	TargetTop5BP   int    `json:"target_top5_bp"`
	SamplesPerRun  int    `json:"samples_per_run"`
	MinGoldenCases int    `json:"min_golden_cases"`
	ParamsHash     string `json:"params_hash"`
}

// qualityDayPayload 是落 payload_json 的形状（"属于这次计算"的五段）。
type qualityDayPayload struct {
	Window          QualityWindow      `json:"window"`
	Params          QualityParamsFact  `json:"params"`
	Samples         QualitySamples     `json:"samples"`
	Top5            top5Stat           `json:"top5"`
	Recompute       RecomputeStat      `json:"recompute"`
	Evidence        EvidenceStat       `json:"evidence"`
	GoldenSet       GoldenSet          `json:"golden_set"`
	ByRetrievalMode []RetrievalModeRow `json:"by_retrieval_mode"`
	Truncated       bool               `json:"truncated"`
}

// payloadOf 摘出"属于这次计算"的那几段（去掉 model / notes）。
func (v *RootCauseQualityView) payloadOf() qualityDayPayload {
	return qualityDayPayload{
		Window: v.Window, Params: v.Params, Samples: v.Samples, Top5: v.Top5,
		Recompute: v.Recompute, Evidence: v.Evidence, GoldenSet: v.GoldenSet,
		ByRetrievalMode: v.ByRetrievalMode, Truncated: v.Truncated,
	}
}

// DiagnosisRootCauseQuality 是端点的编排入口（实体在 diagnosis_uc.go，理由见
// 本节开头的注释）。
func (s *Service) DiagnosisRootCauseQuality(ctx context.Context, sc Scope, q RootCauseQualityQuery) (*RootCauseQualityView, error) {
	if err := s.requireAIEval(); err != nil {
		return nil, err
	}
	// 域过滤（fail-closed）：与 /symptoms/shadow 同一口径。
	if domains, filtered := domFilter(sc); filtered {
		q.Domains = domains
	}
	return s.rootCauseQuality(ctx, sc, q, time.Now())
}

// rootCauseQuality 是质量报表的实现（worker 复用）。
//
// 成本闸：每条告警要走一次拓扑 BFS + 两次告警查询，所以单拍上限
// `params.samples_per_run`（默认 50，实测秒级）。被截断时命中率是**下界**，
// 报表如实透出 truncated 并把主指标判成 unverified（下界不能用来判达标）。
func (s *Service) rootCauseQuality(ctx context.Context, _ Scope, q RootCauseQualityQuery, now time.Time) (*RootCauseQualityView, error) {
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

	model, err := s.requireAnomalyModel(ctx, mechops.AnomalyModelCodeRootCauseQuality)
	if err != nil {
		return nil, err
	}
	params := model.QualityParams()
	samples := q.Samples
	if samples <= 0 || samples > params.SamplesPerRun {
		samples = params.SamplesPerRun
	}

	rows, total, err := s.dep.AIEval.ScanMergeInput(ctx, MergeScanQuery{
		From: from, To: to, Limit: samples, NewestFirst: true, Domains: q.Domains,
	})
	if err != nil {
		return nil, err
	}
	truncated := total > int64(len(rows))
	if len(rows) > samples {
		rows = rows[:samples]
	}

	views := make([]*RootCauseView, 0, len(rows))
	recompute := RecomputeStat{ByField: map[string]int{}}
	evidence := EvidenceStat{}
	failed := 0
	// 用 Scope{IsSuperuser: true}：这是系统自己的观测读数，不是某个用户的视图
	// （样本的域过滤已经在上面的 ScanMergeInput 里按调用方 scope 做过了）。
	sys := Scope{IsSuperuser: true}
	for _, row := range rows {
		view, rerr := s.RootCauses(ctx, sys, row.IncidentID, RootCauseMaxN, 0)
		if rerr != nil {
			// 单条算不出来不是整份报表失败：失败数必须看得见（见 QualitySamples）。
			failed++
			s.log.Warn("mechops: root cause quality sample failed",
				"incident", row.IncidentID, "err", rerr)
			continue
		}
		views = append(views, view)
		recompute.Checked += len(view.Candidates)
		rc := RecomputeRootCauseView(view)
		if rc.OK {
			recompute.OK += len(view.Candidates)
		} else {
			for _, m := range rc.Mismatches {
				recompute.Mismatched++
				recompute.ByField[m.Reason]++
			}
		}
		rowMissing, rowModeBasis, rowRollbackHistory := evidenceOfView(view)
		evidence.Candidates += len(view.Candidates)
		if rowMissing {
			evidence.MissingEvidenceRows++
		}
		if rowModeBasis {
			evidence.ModeBasisInconsistent++
		}
		if rowRollbackHistory {
			evidence.RollbackWithHistoryEvidence++
		}
	}

	recompute.Verdict, recompute.VerdictReason = countAssertionVerdict(
		recompute.Checked, recompute.Mismatched, len(views) > 0)
	evidence.Verdict, evidence.VerdictReason = countAssertionVerdict(
		evidence.Candidates, evidence.MissingEvidenceRows+evidence.ModeBasisInconsistent, len(views) > 0)

	// ---- 金标集（本期恒 0 条：T-48 的种子资产还没落地）----
	// `ListAnomalyResults` 里的 eval 行是 T-48 写进去的；本期产品库里是空表，
	// 结果必然是 no_golden_set。测量分支（有金标集）在测试夹具里被覆盖，**但
	// 产品路径上没有任何"造一份金标集"的代码**。
	cases, cerr := s.dep.AIEval.CountEvalCases(ctx, mechops.AnomalyKindRootCause)
	if cerr != nil {
		return nil, cerr
	}
	golden := GoldenSet{
		Cases: cases, MinCases: params.MinGoldenCases,
		Present:        cases > 0,
		ScoringVersion: RootCauseScoringVersion,
	}
	blocked := goldenBlockedReason(golden)
	goldenCases := []evalCase{}
	if blocked == "" {
		results, _, lerr := s.dep.AIEval.ListAnomalyResults(ctx, AnomalyResultQuery{
			Kind: mechops.AnomalyKindRootCause, SubjectType: mechops.AnomalySubjectEval,
			Limit: AnomalyResultListLimit,
		})
		if lerr != nil {
			return nil, lerr
		}
		goldenCases = goldenCasesOf(results)
	}
	top5 := evaluateTop5(goldenCases, views, RootCauseScoringVersion, params.TargetTop5BP, blocked)
	if truncated {
		// 截断时命中率只是下界 —— 下界不能判达标（同 compression 的立场）。
		top5.HitRateBP = nil
		top5.Verdict = mechops.VerdictUnverified
		top5.VerdictReason = mechops.VerdictReasonTruncatedWindow
	}

	view := &RootCauseQualityView{
		Window: QualityWindow{From: from, To: to},
		Model: MergeModelView{
			ModelCode: model.ModelCode, Kind: model.Kind, Stage: model.Stage,
			ModelVersion: model.ModelVersion, Enabled: model.Enabled,
			Degraded: modelDegraded(model), DegradeReason: modelDegradeReason(model),
		},
		Params: QualityParamsFact{
			TargetTop5BP: params.TargetTop5BP, SamplesPerRun: params.SamplesPerRun,
			MinGoldenCases: params.MinGoldenCases, ParamsHash: params.Hash(),
		},
		Samples: QualitySamples{
			Requested: samples, Evaluated: len(views), Failed: failed, Truncated: truncated,
		},
		Top5:            top5,
		Recompute:       recompute,
		Evidence:        evidence,
		GoldenSet:       golden,
		ByRetrievalMode: retrievalModeHistogram(views),
		Truncated:       truncated,
		Notes:           []string{},
	}
	if truncated {
		view.Notes = append(view.Notes, "样本被 samples_per_run 上限截断：Top-5 命中率只是下界，已按 unverified 判定")
	}
	if failed > 0 {
		view.Notes = append(view.Notes, fmt.Sprintf("%d 条样本的根因算不出来（不计入分母，也不当成命中）", failed))
	}
	if blocked != "" {
		view.Notes = append(view.Notes, "没有可用的金标集（T-48 的种子资产）：Top-5 命中率只能是 unverified，不是 0%")
	}
	return view, nil
}

// evidenceOfView 返回一条样本的三个证据判据（有/无出处、mode/basis 相容、
// 兜底候选带历史出处）。
func evidenceOfView(view *RootCauseView) (missing, modeBasisInconsistent, rollbackHistory bool) {
	knowledgeRows := 0
	for _, c := range view.Candidates {
		if len(c.Evidence) == 0 {
			missing = true
		}
		if c.Basis == BasisKnowledge {
			for _, e := range c.Evidence {
				if e.Kind == BasisKnowledge && strings.TrimSpace(e.Ref) != "" {
					knowledgeRows++
					break
				}
			}
		}
		switch c.Basis {
		case BasisTemplate, BasisFamily, BasisIncidentOnly:
			for _, e := range c.Evidence {
				switch e.Kind {
				case BasisActiveIncident, BasisFaultHistory, BasisTopologyNeighbour:
					rollbackHistory = true
				}
			}
		}
	}
	if view.RetrievalMode == string(ModeKnowledge) && knowledgeRows == 0 {
		modeBasisInconsistent = true
	}
	return missing, modeBasisInconsistent, rollbackHistory
}

// retrievalModeHistogram 出 7 值闭集的直方图（**7 行全出现**）。
func retrievalModeHistogram(views []*RootCauseView) []RetrievalModeRow {
	counts := make(map[string]int, len(allRetrievalModes))
	for _, v := range views {
		if v == nil {
			continue
		}
		counts[v.RetrievalMode]++
	}
	out := make([]RetrievalModeRow, 0, len(allRetrievalModes))
	for _, m := range allRetrievalModes {
		out = append(out, RetrievalModeRow{Mode: string(m), Samples: counts[string(m)]})
	}
	// 闭集外的取值（编码缺陷 / 老版本数据）也要出现，否则"有个 mode 我们不认识"
	// 会被 7 行的表藏起来。
	extra := make([]string, 0, len(counts))
	for k := range counts {
		if !IsRetrievalMode(RetrievalMode(k)) {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		out = append(out, RetrievalModeRow{Mode: k, Samples: counts[k]})
	}
	return out
}

// countAssertionVerdict 是"计数断言"型指标的三态判定（无出处结论 / 可复算）。
//
// 它们不是比率，所以没有 bp 字段 —— 也就不存在"0 与 NULL"的歧义：
//
//	没有样本（checked == 0）→ unverified / no_samples
//	违反数 == 0            → pass / ok
//	违反数 > 0             → fail / metric_below_target
//
// 第二条的"0 违反"只有在**真的校过东西**时才有意义 —— 所以 checked==0 必须先判。
func countAssertionVerdict(checked, violated int, hasViews bool) (string, string) {
	if !hasViews || checked == 0 {
		return mechops.VerdictUnverified, mechops.VerdictReasonNoSamples
	}
	if violated == 0 {
		return mechops.VerdictPass, mechops.VerdictReasonOK
	}
	return mechops.VerdictFail, mechops.VerdictReasonMetricBelowTarget
}
