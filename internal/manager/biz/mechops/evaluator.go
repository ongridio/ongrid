package mechops

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// evaluatorBatchSize caps one UPSERT transaction (HLD 5.1.10.2).
const evaluatorBatchSize = 500

// EvaluatorStats is the observable snapshot of one evaluation round.
type EvaluatorStats struct {
	LastRunAt       time.Time `json:"last_run_at"`
	Rules           int       `json:"rules"`
	Hits            int       `json:"hits"`
	Created         int       `json:"created"`
	Resolved        int       `json:"resolved"`
	StormSuppressed int       `json:"storm_suppressed"`
	Errors          int       `json:"errors"`
}

// evaluatorState is process-local. The single-instance advisory lock (S-8)
// makes it authoritative: no second manager evaluates the same rules.
type evaluatorState struct {
	lastFired map[string]map[string]struct{} // rule_key -> dedupe_key set
	stormSeen map[string]time.Time           // dedupe_key -> window start
	// stormAdmitted / stormWindowStart implement the S-5 quota as a WINDOW
	// budget: at most StormMaxPerWindow NEW incidents per StormWindowSeconds,
	// no matter how many evaluator ticks fall inside the window (#51). Resetting
	// per tick would admit 50 per tick instead of 50 per minute.
	stormAdmitted    int
	stormWindowStart time.Time
	stats            EvaluatorStats
}

func newEvaluatorState() *evaluatorState {
	return &evaluatorState{
		lastFired: map[string]map[string]struct{}{},
		stormSeen: map[string]time.Time{},
	}
}

// RunEvaluatorLoop drives the evaluation ticker.
func (s *Service) RunEvaluatorLoop(ctx context.Context) error {
	if s.dep.Metrics == nil {
		s.log.Warn("mechops evaluator disabled: no metric port wired")
		return nil
	}
	s.seedEvaluatorState(ctx)
	ticker := time.NewTicker(time.Duration(s.cfg.RuleEvalSeconds) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.EvaluateOnce(ctx); err != nil {
				s.log.Warn("mechops evaluator round failed", "err", err)
			}
		}
	}
}

// seedEvaluatorState bootstraps lastFired from the active incident set so a
// restart does not re-fire already-open alerts.
func (s *Service) seedEvaluatorState(ctx context.Context) {
	rows, err := s.dep.Alerts.ActiveIncidentsByPrefix(ctx)
	if err != nil {
		s.log.Warn("mechops: evaluator seed failed", "err", err)
		return
	}
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	for _, r := range rows {
		if s.eval.lastFired[r.Rule] == nil {
			s.eval.lastFired[r.Rule] = map[string]struct{}{}
		}
		s.eval.lastFired[r.Rule][r.DedupeKey] = struct{}{}
	}
	s.log.Info("mechops: evaluator seeded", "active_incidents", len(rows))
}

// EvaluatorStats returns the last round's counters.
func (s *Service) EvaluatorStats() EvaluatorStats {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	return s.eval.stats
}

// hit is one rule hit for one resource.
type hit struct {
	ruleKey    string
	ruleName   string
	resourceID uint64
	up         IncidentUpsert
}

// EvaluateOnce runs one deterministic evaluation round.
func (s *Service) EvaluateOnce(ctx context.Context) error {
	start := time.Now()
	templates, err := s.dep.Alerts.EnabledRuleTemplates(ctx)
	if err != nil {
		return err
	}
	stats := EvaluatorStats{LastRunAt: start, Rules: len(templates)}
	failedRules := map[string]struct{}{}
	hitsByRule := map[string][]hit{}
	for i := range templates {
		tpl := templates[i]
		compiled, cerr := Compile(*tpl)
		if cerr != nil {
			stats.Errors++
			IncRuleEvalError(tpl.TemplateCode)
			s.log.Warn("mechops: bad rule template skipped", "template", tpl.TemplateCode, "err", cerr)
			continue
		}
		series, qerr := s.dep.Metrics.Query(ctx, compiled.Expr)
		if qerr != nil {
			// A failed query must skip recovery for this rule (invariant #18).
			stats.Errors++
			IncRuleEvalError(compiled.RuleKey)
			failedRules[compiled.RuleKey] = struct{}{}
			continue
		}
		for _, ser := range series {
			rid := parseUint(ser.Labels["resource_id"])
			if rid == 0 {
				stats.Errors++
				IncRuleEvalError(compiled.RuleKey)
				continue
			}
			stats.Hits++
			hitsByRule[compiled.RuleKey] = append(hitsByRule[compiled.RuleKey], hit{
				ruleKey: compiled.RuleKey, ruleName: compiled.Name, resourceID: rid,
				up: IncidentUpsert{
					DedupeKey:   DedupeKey(compiled.RuleKey, rid),
					RuleKey:     compiled.RuleKey,
					RuleName:    compiled.Name,
					Severity:    compiled.Severity,
					LevelCode:   tpl.LevelCode,
					ResourceID:  rid,
					Title:       compiled.Name,
					Summary:     ruleSummary(compiled),
					LabelsJSON:  hitLabels(rid, tpl.LevelCode),
					Annotations: compiled.AnnotationsJSON,
					RunbookURL:  compiled.RunbookURL,
					FiredAt:     start,
				},
			})
		}
	}

	// Deterministic storm shaping: sort by dedupe_key, allow at most
	// StormMaxPerWindow NEW incidents, count each suppressed key once per
	// window (S-5 / invariant #19).
	flat := make([]hit, 0)
	for _, list := range hitsByRule {
		flat = append(flat, list...)
	}
	sort.Slice(flat, func(i, j int) bool { return flat[i].up.DedupeKey < flat[j].up.DedupeKey })

	s.evalMu.Lock()
	windowStart := start.Add(-time.Duration(s.cfg.StormWindowSeconds) * time.Second)
	if s.eval.stormWindowStart.IsZero() || s.eval.stormWindowStart.Before(windowStart) {
		// Window rolled over (or first tick): the budget is replenished once.
		s.eval.stormWindowStart = start
		s.eval.stormAdmitted = 0
	}
	quota := s.cfg.StormMaxPerWindow - s.eval.stormAdmitted
	batch := make([]*IncidentUpsert, 0, len(flat))
	for i := range flat {
		h := &flat[i]
		_, known := s.eval.lastFired[h.ruleKey][h.up.DedupeKey]
		if known {
			batch = append(batch, &h.up)
			continue
		}
		if quota <= 0 {
			if seen, ok := s.eval.stormSeen[h.up.DedupeKey]; !ok || seen.Before(windowStart) {
				s.eval.stormSeen[h.up.DedupeKey] = start
				stats.StormSuppressed++
				IncStormSuppressed(h.ruleKey)
			}
			continue
		}
		quota--
		s.eval.stormAdmitted++
		batch = append(batch, &h.up)
	}
	s.evalMu.Unlock()

	silences := s.ActiveSilences(ctx)
	writes, err := s.writeIncidents(ctx, batch)
	if err != nil {
		return err
	}
	seen := map[string]map[string]struct{}{}
	for _, w := range writes {
		rid := incidentResourceID(w.Row)
		if seen[w.Row.Rule] == nil {
			seen[w.Row.Rule] = map[string]struct{}{}
		}
		seen[w.Row.Rule][w.Row.DedupeKey] = struct{}{}
		switch {
		case w.Created:
			stats.Created++
			s.appendSystemEvent(ctx, w.Row, "firing")
		case w.Reopened:
			s.appendSystemEvent(ctx, w.Row, "reopened")
		}
		// D-3: a created / reopened incident is the normal notify trigger.
		// The third clause keeps the debounce path alive: a rule with
		// debounce_seconds > 0 creates the incident on tick N and must still
		// send its single notification on the first tick at or after
		// first_fired_at + debounce — by then w.Created is false. An already
		// notified incident is filtered out inside shouldNotify.
		notifyPending := w.Created || w.Reopened || w.Row.LastNotifiedAt == nil
		if notifyPending && s.shouldNotify(ctx, w.Row) && !silenceHit(silences, w.Row.Rule, rid) {
			s.notifyIncident(ctx, w.Row, rid)
		}
	}

	resolved, rerr := s.resolveMissing(ctx, seen, failedRules)
	if rerr != nil {
		return rerr
	}
	stats.Resolved = resolved

	s.evalMu.Lock()
	s.eval.lastFired = seen
	// Drop storm bookkeeping that rolled out of the window.
	for k, v := range s.eval.stormSeen {
		if v.Before(windowStart) {
			delete(s.eval.stormSeen, k)
		}
	}
	s.eval.stats = stats
	s.evalMu.Unlock()
	return nil
}

func (s *Service) writeIncidents(ctx context.Context, batch []*IncidentUpsert) ([]*IncidentWrite, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	var out []*IncidentWrite
	for start := 0; start < len(batch); start += evaluatorBatchSize {
		end := start + evaluatorBatchSize
		if end > len(batch) {
			end = len(batch)
		}
		writes, err := s.dep.Alerts.UpsertIncidents(ctx, batch[start:end])
		if err != nil {
			return out, err
		}
		out = append(out, writes...)
	}
	return out, nil
}

// resolveMissing batch-resolves incidents whose dedupe_key disappeared from
// this round. Rules that failed to query are excluded entirely.
func (s *Service) resolveMissing(ctx context.Context, seen map[string]map[string]struct{}, failedRules map[string]struct{}) (int, error) {
	s.evalMu.Lock()
	prev := s.eval.lastFired
	s.evalMu.Unlock()
	now := time.Now()
	resolved := 0
	for ruleKey, fired := range prev {
		if _, failed := failedRules[ruleKey]; failed {
			continue
		}
		for dk := range fired {
			if _, ok := seen[ruleKey][dk]; ok {
				continue
			}
			row, err := s.dep.Alerts.ResolveByDedupeKey(ctx, dk, now)
			if err != nil {
				return resolved, err
			}
			if row != nil {
				s.appendSystemEvent(ctx, row, "resolved")
				resolved++
			}
		}
	}
	return resolved, nil
}

// silenceHit reports whether any active silence covers this rule+resource.
func silenceHit(silences []*SilenceRow, ruleKey string, resourceID uint64) bool {
	for _, sl := range silences {
		if SilenceMatches(sl, ruleKey, resourceID) {
			return true
		}
	}
	return false
}

func (s *Service) appendSystemEvent(ctx context.Context, row *IncidentRow, eventType string) {
	_ = s.dep.Alerts.AppendEvent(ctx, &AlertEventRow{
		IncidentID: row.ID, EventType: eventType, StatusAfter: row.Status,
		Severity: row.Severity, Title: row.Title, ActorType: "system",
		Reason: eventType, Message: row.Summary, OccurredAt: time.Now(),
	})
}

// shouldNotify applies the debounce rule (D-3): exactly one notification once
// now - first_fired_at >= debounce_seconds, for firing and reopened alike.
//
// The last_notified_at guard is what makes it "first notification only": the
// evaluator re-evaluates every tick while a condition keeps holding, and
// without the guard each tick produced another page. last_notified_at is
// stamped by notifyIncident after a successful, non-inhibited send.
func (s *Service) shouldNotify(ctx context.Context, row *IncidentRow) bool {
	if row == nil || row.Status != "open" {
		return false
	}
	if row.LastNotifiedAt != nil {
		return false
	}
	debounce := s.debounceFor(ctx, row)
	if debounce <= 0 {
		return true
	}
	return time.Since(row.FirstFiredAt) >= time.Duration(debounce)*time.Second
}

func (s *Service) debounceFor(ctx context.Context, row *IncidentRow) int {
	tpl, err := s.templateByRuleKey(ctx, row.Rule)
	if err != nil {
		return 0
	}
	return tpl.DebounceSeconds
}

func (s *Service) notifyIncident(ctx context.Context, row *IncidentRow, resourceID uint64) {
	if s.dep.Notify == nil {
		return
	}
	var res *mechops.Resource
	if resourceID != 0 {
		res, _ = s.dep.Resources.GetResource(ctx, resourceID)
	}
	name := row.Title
	if res != nil {
		name = res.Name
	}
	result, err := s.dep.Notify.Notify(ctx, NotifyRequest{
		IncidentID: row.ID, RuleKey: row.Rule, RuleName: row.RuleName,
		Severity: row.Severity, LevelCode: currentLevel(row), ResourceID: resourceID,
		ResourceName: name, Summary: row.Summary, Body: row.Summary,
		Labels: map[string]string{"rule": row.Rule, "resource_id": uitoa(resourceID)},
	})
	if err != nil {
		s.log.Warn("mechops: notify failed", "incident", row.ID, "err", err)
		return
	}
	if result.Inhibited {
		_ = s.dep.Alerts.AppendEvent(ctx, &AlertEventRow{
			IncidentID: row.ID, EventType: "inhibited", StatusAfter: row.Status,
			Severity: row.Severity, Title: row.Title, ActorType: "system",
			Reason: result.InhibitReason, OccurredAt: time.Now(),
		})
		return
	}
	now := time.Now()
	_ = s.dep.Alerts.UpdateIncidentState(ctx, row.ID, IncidentStatePatch{LastNotified: &now})
}

// DedupeKey is the single incident identity of this domain (S-2): the
// business resource_id only — device_id / ongrid_source / __name__ never
// participate, so an edge swap cannot fork the incident.
func DedupeKey(ruleKey string, resourceID uint64) string {
	return "mechops:" + ruleKey + ":" + uitoa(resourceID)
}

func ruleSummary(c mechops.CompiledRule) string {
	expr := c.Expr
	if len(expr) > 160 {
		expr = expr[:160] + "…"
	}
	return c.Name + " | " + expr
}

func hitLabels(resourceID uint64, level string) string {
	return marshalJSON(map[string]string{
		"resource_id":      uitoa(resourceID),
		"mechops_priority": level,
		"mechops_level":    level,
	})
}

func parseUint(s string) uint64 {
	if s == "" {
		return 0
	}
	var v uint64
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		v = v*10 + uint64(r-'0')
	}
	return v
}

func (s *Service) templateByRuleKey(ctx context.Context, ruleKey string) (*mechops.RuleTemplate, error) {
	if !strings.HasPrefix(ruleKey, "mechops_") {
		return nil, notFound("not a mechops rule")
	}
	code := strings.TrimPrefix(ruleKey, "mechops_")
	templates, err := s.dep.Alerts.EnabledRuleTemplates(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range templates {
		if t.TemplateCode == code {
			return t, nil
		}
	}
	return nil, notFound("rule template " + code)
}

// LabelsFromJSON decodes an incident labels_json blob.
func LabelsFromJSON(raw string) map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}
