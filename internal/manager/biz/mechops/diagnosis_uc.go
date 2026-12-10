package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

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
type ImpactView struct {
	AffectedResources []*mechops.Resource `json:"affected_resources"`
	AffectedSites     []string            `json:"affected_sites"`
	Summary           map[string]int      `json:"summary"`
}

// DiagnosisImpact aggregates the impact surface by section / stake, starting
// from one resource or one section.
func (s *Service) DiagnosisImpact(ctx context.Context, sc Scope, sectionCode, stakeNumber string, resourceID *uint64) (*ImpactView, error) {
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
	rows, _, err := s.dep.Resources.ListResources(ctx, q)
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
	return out, nil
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
// is unavailable the three keys are still returned (empty) with status=failed.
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
	// them (no report and no timeline → failed).
	if len(out.CodeFindings) == 0 && out.RootCauseHypothesis == "" && len(out.FieldEvidence) == 0 && out.Status == "ok" {
		out.Status = "failed"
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
