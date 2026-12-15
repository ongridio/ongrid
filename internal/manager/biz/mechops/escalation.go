package mechops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// EscalationPolicy is the parsed mechops_alert_levels.escalation_policy_json
// payload (HLD 5.1.9). The two keys are the whole contract:
//
//	{"after_minutes":15,"to_level":"P1"}
//
// An empty object, a missing key, a non-positive after_minutes or an unknown
// to_level all mean "this level never escalates" — the seeded P4 row is `{}`
// on purpose.
type EscalationPolicy struct {
	AfterMinutes int    `json:"after_minutes"`
	ToLevel      string `json:"to_level"`
}

// ParseEscalationPolicy decodes one catalog row's policy. ok is false when the
// row cannot escalate, so callers never have to re-check the invariants.
func ParseEscalationPolicy(raw string) (EscalationPolicy, bool) {
	var p EscalationPolicy
	if strings.TrimSpace(raw) == "" {
		return p, false
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return p, false
	}
	if p.AfterMinutes <= 0 || !mechops.IsValidLevelCode(p.ToLevel) {
		return p, false
	}
	return p, true
}

// escalationScanLimit bounds one escalation pass. The single-instance worker
// (S-8) runs every EscalationTick, so a backlog drains over successive ticks
// instead of holding a long transaction.
const escalationScanLimit = 200

// escalationPolicies collapses the four catalog rows into the levels that can
// actually escalate, plus the smallest after_minutes so one query covers them
// all. A policy that would lower the level (P2 → P3) is dropped: FR-405 only
// escalates, and silently de-escalating an incident through a background scan
// would mask it.
func escalationPolicies(levels []*mechops.AlertLevel) (map[string]EscalationPolicy, int) {
	out := map[string]EscalationPolicy{}
	minAfter := 0
	for _, l := range levels {
		if l == nil || !l.Enabled || !mechops.IsValidLevelCode(l.LevelCode) {
			continue
		}
		p, ok := ParseEscalationPolicy(l.EscalationPolicyJSON)
		if !ok {
			continue
		}
		if mechops.PriorityForLevel(p.ToLevel) >= mechops.PriorityForLevel(l.LevelCode) {
			// Equal priority: the policy asks for the level it already is
			// (the seeded P1 row), so there is nothing to promote to.
			// Lower priority: refused, see the doc comment above.
			continue
		}
		out[l.LevelCode] = p
		if minAfter == 0 || p.AfterMinutes < minAfter {
			minAfter = p.AfterMinutes
		}
	}
	return out, minAfter
}

// ScanEscalations promotes every open, never-acknowledged incident whose level
// policy has expired (FR-405 / HLD 5.1.10.2 「升级」行).
//
// One pass returns how many incidents were promoted. Individual failures are
// logged and skipped: a single unreadable incident must not stop the ladder
// for the rest of the fleet.
func (s *Service) ScanEscalations(ctx context.Context) (int, error) {
	levels, _, err := s.ListAlertLevels(ctx)
	if err != nil {
		return 0, err
	}
	policies, minAfter := escalationPolicies(levels)
	if len(policies) == 0 {
		return 0, nil
	}
	now := time.Now()
	cutoff := now.Add(-time.Duration(minAfter) * time.Minute)
	rows, err := s.dep.Alerts.ListUnackedIncidents(ctx, cutoff, escalationScanLimit)
	if err != nil {
		return 0, err
	}
	promoted := 0
	for _, inc := range rows {
		from := currentLevel(inc)
		policy, ok := policies[from]
		if !ok {
			continue
		}
		waited := now.Sub(inc.FirstFiredAt)
		if waited < time.Duration(policy.AfterMinutes)*time.Minute {
			continue
		}
		reason := fmt.Sprintf("auto escalation: %s unacknowledged for %s (policy after_minutes=%d)",
			from, waited.Truncate(time.Minute), policy.AfterMinutes)
		if _, err := s.escalateIncident(ctx, inc, policy.ToLevel, reason, "system", nil); err != nil {
			s.log.Warn("mechops: auto escalation failed",
				"incident", inc.ID, "from", from, "to", policy.ToLevel, "err", err)
			continue
		}
		promoted++
		s.log.Info("mechops: incident escalated",
			"incident", inc.ID, "from", from, "to", policy.ToLevel, "waited", waited.Truncate(time.Minute))
	}
	return promoted, nil
}

// escalateIncident is the single escalation path: the manual
// POST /alerts/{id}/escalate handler and the timeout scan both land here, so
// the level bump, the `escalated` event, the scope refresh and the follow-up
// notification can never drift apart (HLD 5.1.10.2).
//
// actorType is "user" for the operator action and "system" for the scan;
// actorID is nil for the scan.
func (s *Service) escalateIncident(ctx context.Context, inc *IncidentRow, levelCode, reason, actorType string, actorID *uint64) (*IncidentRow, error) {
	if !mechops.IsValidLevelCode(levelCode) {
		return nil, invalid("level_code must be P1..P4")
	}
	current := currentLevel(inc)
	curPriority := mechops.PriorityForLevel(current)
	nextPriority := mechops.PriorityForLevel(levelCode)
	if nextPriority > curPriority {
		// "escalation must not lower the level" stays the operator-facing
		// wording; the scan filters these out before calling in.
		return nil, invalid("escalation must not lower the level")
	}
	if nextPriority == curPriority {
		// Re-escalating to the level the incident already holds would only
		// append a duplicate event and page the same people again.
		return nil, invalid("incident %d is already at level %s", inc.ID, current)
	}
	sev := mechops.SeverityForLevel(levelCode)
	// P2-13: merge into the existing labels instead of overwriting the column.
	// The old code rebuilt a 3-key map and dropped mechops_template (and any
	// future label), breaking downstream consumers that read the template key.
	labels := LabelsFromJSON(inc.LabelsJSON)
	if strings.TrimSpace(labels["resource_id"]) == "" {
		labels["resource_id"] = uitoa(incidentResourceID(inc))
	}
	labels["mechops_priority"] = levelCode
	labels["mechops_level"] = levelCode
	if err := s.dep.Alerts.UpdateIncidentLevel(ctx, inc.ID, levelCode, sev, marshalJSON(labels)); err != nil {
		return nil, err
	}
	if err := s.dep.Alerts.AppendEvent(ctx, &AlertEventRow{
		IncidentID: inc.ID, EventType: alertmodel.EventTypeEscalated, StatusAfter: inc.Status, Severity: sev,
		Title: inc.Title, ActorType: actorType, ActorID: actorID,
		Reason: reason, Message: reason, OccurredAt: time.Now(),
	}); err != nil {
		return nil, err
	}
	updated, err := s.dep.Alerts.GetIncident(ctx, inc.ID)
	if err != nil {
		return nil, err
	}
	s.refreshScope(ctx, updated)
	// HLD 5.1.10.2: after the bump the incident goes through the normal notify
	// composition once more, so the new level reaches the pinned channels.
	if resourceID := incidentResourceID(updated); resourceID != 0 {
		s.notifyIncident(ctx, updated, resourceID)
	}
	return updated, nil
}

// refreshScope rewrites the incident's shadow row so level filters and the
// big screen see the promoted level immediately instead of waiting for the
// next projection reconcile pass.
func (s *Service) refreshScope(ctx context.Context, inc *IncidentRow) {
	if inc == nil {
		return
	}
	rid := incidentResourceID(inc)
	if rid == 0 {
		return
	}
	res, err := s.dep.Resources.GetResource(ctx, rid)
	if err != nil {
		return
	}
	if err := s.dep.Alerts.UpsertScope(ctx, []*mechops.AlertScope{buildScope(inc, res, nil, 0)}); err != nil {
		s.log.Debug("mechops: scope refresh after escalation failed", "incident", inc.ID, "err", err)
	}
}
