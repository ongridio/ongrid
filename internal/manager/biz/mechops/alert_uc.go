package mechops

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ListAlertLevels returns the four-level catalog (read-only at runtime).
func (s *Service) ListAlertLevels(ctx context.Context) ([]*mechops.AlertLevel, int64, error) {
	levels, err := s.dep.Types.ListAlertLevels(ctx)
	if err != nil {
		return nil, 0, err
	}
	return levels, int64(len(levels)), nil
}

// RuleTemplate loads one template by id.
func (s *Service) RuleTemplate(ctx context.Context, id uint64) (*mechops.RuleTemplate, error) {
	return s.dep.Alerts.GetRuleTemplate(ctx, id)
}

// ListRuleTemplates returns the template page.
func (s *Service) ListRuleTemplates(ctx context.Context, p Page, resourceType, levelCode string) ([]*mechops.RuleTemplate, int64, error) {
	p.Normalize()
	if levelCode != "" && !mechops.IsValidLevelCode(levelCode) {
		return nil, 0, invalid("invalid level_code")
	}
	return s.dep.Alerts.ListRuleTemplates(ctx, p, resourceType, levelCode)
}

// SaveRuleTemplate validates and stores a template. It does not instantiate.
func (s *Service) SaveRuleTemplate(ctx context.Context, actorID uint64, in *mechops.RuleTemplate) (*mechops.RuleTemplate, error) {
	if !mechops.IsValidLevelCode(in.LevelCode) {
		return nil, invalid("level_code must be P1..P4")
	}
	if in.MappedSeverity == "" {
		in.MappedSeverity = mechops.SeverityForLevel(in.LevelCode)
	}
	if in.ScopeType == "" {
		in.ScopeType = "global"
	}
	if in.JoinMode == "" {
		in.JoinMode = "all"
	}
	if in.SuppressKey == "" {
		in.SuppressKey = in.ResourceType + ":" + in.TemplateCode
	}
	in.NotifyChannelIDsJSON = jsonOrEmptyArray(in.NotifyChannelIDsJSON)
	in.AnnotationsJSON = jsonOrEmpty(in.AnnotationsJSON)
	in.DefaultActionsJSON = jsonOrEmptyArray(in.DefaultActionsJSON)
	in.ConditionJSON = jsonOrEmpty(in.ConditionJSON)
	if _, err := Compile(*in); err != nil {
		return nil, err
	}
	in.ID = 0
	in.CreatedBy = actorID
	in.Version = 1
	in.Enabled = true // D-8: bool zero value == "omitted"; create enables.
	if err := s.dep.Alerts.CreateRuleTemplate(ctx, in); err != nil {
		return nil, err
	}
	return in, nil
}

// GetRuleTemplate returns one rule template (D-24 before-state read).
func (s *Service) GetRuleTemplate(ctx context.Context, id uint64) (*mechops.RuleTemplate, error) {
	return s.dep.Alerts.GetRuleTemplate(ctx, id)
}

// UpdateRuleTemplate patches a template; enabling triggers an automatic
// re-instantiation when mechops.alert.auto_instantiate is on (default true).
func (s *Service) UpdateRuleTemplate(ctx context.Context, id uint64, patch *mechops.RuleTemplate) (*mechops.RuleTemplate, error) {
	cur, err := s.dep.Alerts.GetRuleTemplate(ctx, id)
	if err != nil {
		return nil, err
	}
	if patch.NameZh != "" {
		cur.NameZh = patch.NameZh
	}
	if patch.NameEn != "" {
		cur.NameEn = patch.NameEn
	}
	if patch.LevelCode != "" {
		if !mechops.IsValidLevelCode(patch.LevelCode) {
			return nil, invalid("invalid level_code")
		}
		cur.LevelCode = patch.LevelCode
		cur.MappedSeverity = mechops.SeverityForLevel(patch.LevelCode)
	}
	if patch.ExprTemplate != "" {
		cur.ExprTemplate = patch.ExprTemplate
	}
	if patch.MetricName != "" {
		cur.MetricName = patch.MetricName
	}
	if patch.DebounceSeconds != 0 {
		cur.DebounceSeconds = patch.DebounceSeconds
	}
	if patch.NotifyChannelIDsJSON != "" {
		cur.NotifyChannelIDsJSON = patch.NotifyChannelIDsJSON
	}
	if patch.AnnotationsJSON != "" {
		cur.AnnotationsJSON = patch.AnnotationsJSON
	}
	if patch.RunbookRef != "" {
		cur.RunbookRef = patch.RunbookRef
	}
	if patch.Enabled != cur.Enabled {
		cur.Enabled = patch.Enabled
	}
	cur.Version++
	if _, err := Compile(*cur); err != nil {
		return nil, err
	}
	if err := s.dep.Alerts.UpdateRuleTemplate(ctx, cur); err != nil {
		return nil, err
	}
	if cur.Enabled && cur.GeneratedRuleID == nil {
		if _, err := s.InstantiateRuleTemplate(ctx, cur.ID); err != nil {
			s.log.Warn("mechops: auto instantiate failed", "template", cur.TemplateCode, "err", err)
		}
	}
	return cur, nil
}

// InstantiateResult returns the mirror rule id plus the compiled field set.
type InstantiateResult struct {
	RuleID   uint64 `json:"rule_id"`
	RuleKey  string `json:"rule_key"`
	Created  bool   `json:"created"`
	Compiled any    `json:"compiled"`
}

// InstantiateRuleTemplate compiles one template into its single alert_rules
// mirror row (enabled=false) and back-fills generated_rule_id.
func (s *Service) InstantiateRuleTemplate(ctx context.Context, id uint64) (*InstantiateResult, error) {
	tpl, err := s.dep.Alerts.GetRuleTemplate(ctx, id)
	if err != nil {
		return nil, err
	}
	compiled, err := Compile(*tpl)
	if err != nil {
		return nil, err
	}
	created := tpl.GeneratedRuleID == nil
	ruleID, err := s.dep.Alerts.UpsertMirrorRule(ctx, compiled.RuleKey, &compiled)
	if err != nil {
		return nil, err
	}
	tpl.GeneratedRuleID = &ruleID
	if err := s.dep.Alerts.UpdateRuleTemplate(ctx, tpl); err != nil {
		return nil, err
	}
	return &InstantiateResult{RuleID: ruleID, RuleKey: compiled.RuleKey, Created: created, Compiled: CompiledRuleJSON(compiled)}, nil
}

// DeleteRuleTemplate disables the mirror rule first, then soft-deletes the
// template (FR-402: never leave an orphan rule row enabled).
func (s *Service) DeleteRuleTemplate(ctx context.Context, id uint64) error {
	tpl, err := s.dep.Alerts.GetRuleTemplate(ctx, id)
	if err != nil {
		return err
	}
	if tpl.GeneratedRuleID != nil {
		if err := s.dep.Alerts.DisableMirrorRule(ctx, *tpl.GeneratedRuleID); err != nil {
			return err
		}
	}
	return s.dep.Alerts.DeleteRuleTemplate(ctx, id)
}

// ListAlerts returns the incident page with fail-closed domain filtering.
func (s *Service) ListAlerts(ctx context.Context, sc Scope, q IncidentQuery) ([]*IncidentRow, int64, error) {
	q.Page.Normalize()
	q.Domains, _ = domFilter(sc)
	if q.LevelCode != "" && !mechops.IsValidLevelCode(q.LevelCode) {
		return nil, 0, invalid("invalid level_code")
	}
	switch q.Status {
	case "", "open", "acknowledged", "silenced", "resolved":
	default:
		return nil, 0, invalid("invalid status")
	}
	return s.dep.Alerts.ListIncidents(ctx, q)
}

// AlertDetail bundles the incident with its resource and work orders.
type AlertDetail struct {
	Incident *IncidentRow            `json:"incident"`
	Resource *mechops.Resource       `json:"resource,omitempty"`
	Scope    *mechops.AlertScope     `json:"scope,omitempty"`
	Orders   []*mechops.WorkOrder    `json:"orders"`
	Events   []*AlertEventRow        `json:"events"`
}

// GetAlert loads one incident after a domain re-check on the linked resource.
func (s *Service) GetAlert(ctx context.Context, sc Scope, id uint64) (*AlertDetail, error) {
	inc, err := s.dep.Alerts.GetIncident(ctx, id)
	if err != nil {
		return nil, err
	}
	resourceID := incidentResourceID(inc)
	if resourceID == 0 {
		return nil, notFound("incident has no resource_id label")
	}
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	detail := &AlertDetail{Incident: inc, Resource: res, Orders: []*mechops.WorkOrder{}}
	events, _, err := s.dep.Alerts.ListEvents(ctx, Page{Page: 1, PageSize: 50}, id)
	if err == nil {
		detail.Events = events
	}
	return detail, nil
}

// AckAlert acknowledges one incident and writes an acknowledged event.
func (s *Service) AckAlert(ctx context.Context, sc Scope, id uint64, note string) (*IncidentRow, error) {
	inc, err := s.alertWithDomain(ctx, sc, id)
	if err != nil {
		return nil, err
	}
	if inc.Status == "resolved" {
		return nil, conflict("incident already resolved")
	}
	now := time.Now()
	status := "acknowledged"
	patch := IncidentStatePatch{Status: &status, AckAt: &now, AckBy: &sc.UserID}
	if err := s.dep.Alerts.UpdateIncidentState(ctx, id, patch); err != nil {
		return nil, err
	}
	if err := s.dep.Alerts.AppendEvent(ctx, &AlertEventRow{
		IncidentID: id, EventType: alertmodel.EventTypeAcknowledged, StatusAfter: status,
		Severity: inc.Severity, Title: inc.Title, ActorType: "user",
		ActorID: &sc.UserID, Reason: note, Message: note, OccurredAt: now,
	}); err != nil {
		return nil, err
	}
	return s.dep.Alerts.GetIncident(ctx, id)
}

// SilenceAlert silences one resource for one rule. A row lands in the
// existing alert_silences table with device_id NULL and a resource_id
// matcher (S-6) — the evaluator matches on rule + matcher, never on device.
func (s *Service) SilenceAlert(ctx context.Context, sc Scope, id uint64, until time.Time, reason string) (*SilenceRow, error) {
	inc, err := s.alertWithDomain(ctx, sc, id)
	if err != nil {
		return nil, err
	}
	if reason == "" {
		return nil, invalid("reason is required")
	}
	if until.IsZero() || until.Before(time.Now()) {
		return nil, invalid("until must be in the future")
	}
	resourceID := incidentResourceID(inc)
	matchers, _ := json.Marshal([]map[string]string{{
		"field": "resource_id", "operator": "=", "value": uitoa(resourceID),
	}})
	row := &SilenceRow{
		Name: inc.Title, Rule: inc.Rule, Status: "active",
		MatchersJSON: string(matchers), Reason: reason,
		CreatedBy: &sc.UserID, StartsAt: time.Now(), EndsAt: until,
	}
	if err := s.dep.Alerts.CreateSilence(ctx, row); err != nil {
		return nil, err
	}
	status := "silenced"
	if err := s.dep.Alerts.UpdateIncidentState(ctx, id, IncidentStatePatch{Status: &status, SilencedUntil: &until}); err != nil {
		return nil, err
	}
	_ = s.dep.Alerts.AppendEvent(ctx, &AlertEventRow{
		IncidentID: id, EventType: alertmodel.EventTypeSilenced, StatusAfter: status, Severity: inc.Severity,
		Title: inc.Title, ActorType: "user", ActorID: &sc.UserID,
		Reason: reason, Message: reason, OccurredAt: time.Now(),
	})
	return row, nil
}

// EscalateAlert raises the level of one incident and writes an escalated
// event (FR-405 / D-2).
func (s *Service) EscalateAlert(ctx context.Context, sc Scope, id uint64, levelCode, reason string) (*IncidentRow, error) {
	inc, err := s.alertWithDomain(ctx, sc, id)
	if err != nil {
		return nil, err
	}
	if !mechops.IsValidLevelCode(levelCode) {
		return nil, invalid("level_code must be P1..P4")
	}
	if mechops.PriorityForLevel(levelCode) > mechops.PriorityForLevel(currentLevel(inc)) {
		return nil, invalid("escalation must not lower the level")
	}
	sev := mechops.SeverityForLevel(levelCode)
	labels := map[string]string{
		"resource_id":      uitoa(incidentResourceID(inc)),
		"mechops_priority": levelCode,
		"mechops_level":    levelCode,
	}
	if err := s.dep.Alerts.UpdateIncidentLevel(ctx, id, levelCode, sev, marshalJSON(labels)); err != nil {
		return nil, err
	}
	if err := s.dep.Alerts.AppendEvent(ctx, &AlertEventRow{
		IncidentID: id, EventType: alertmodel.EventTypeEscalated, StatusAfter: inc.Status, Severity: sev,
		Title: inc.Title, ActorType: "user", ActorID: &sc.UserID,
		Reason: reason, Message: reason, OccurredAt: time.Now(),
	}); err != nil {
		return nil, err
	}
	return s.dep.Alerts.GetIncident(ctx, id)
}

// ResolveAlert closes one incident manually. reason is mandatory (D-6).
func (s *Service) ResolveAlert(ctx context.Context, sc Scope, id uint64, reason string) (*IncidentRow, error) {
	inc, err := s.alertWithDomain(ctx, sc, id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(reason) == "" {
		return nil, invalid("reason is required")
	}
	now := time.Now()
	status := "resolved"
	if err := s.dep.Alerts.UpdateIncidentState(ctx, id, IncidentStatePatch{Status: &status, ResolvedAt: &now, ResolvedBy: &sc.UserID}); err != nil {
		return nil, err
	}
	for _, ev := range []*AlertEventRow{
		{IncidentID: id, EventType: alertmodel.EventTypeResolved, StatusAfter: status, Severity: inc.Severity, Title: inc.Title, ActorType: "user", ActorID: &sc.UserID, Reason: reason, Message: reason, OccurredAt: now},
		{IncidentID: id, EventType: alertmodel.EventTypeNote, StatusAfter: status, Severity: inc.Severity, Title: inc.Title, ActorType: "user", ActorID: &sc.UserID, Reason: reason, Message: reason, OccurredAt: now},
	} {
		if err := s.dep.Alerts.AppendEvent(ctx, ev); err != nil {
			return nil, err
		}
	}
	return s.dep.Alerts.GetIncident(ctx, id)
}

// ListAlertEvents returns one incident's event chain.
func (s *Service) ListAlertEvents(ctx context.Context, p Page, incidentID uint64) ([]*AlertEventRow, int64, error) {
	p.Normalize()
	if incidentID == 0 {
		return nil, 0, invalid("incident_id is required")
	}
	return s.dep.Alerts.ListEvents(ctx, p, incidentID)
}

// ListDeliveries returns the notification delivery rows of one incident.
func (s *Service) ListDeliveries(ctx context.Context, p Page, incidentID uint64) ([]*DeliveryRow, int64, error) {
	p.Normalize()
	return s.dep.Alerts.ListDeliveries(ctx, p, incidentID)
}

func (s *Service) alertWithDomain(ctx context.Context, sc Scope, id uint64) (*IncidentRow, error) {
	inc, err := s.dep.Alerts.GetIncident(ctx, id)
	if err != nil {
		return nil, err
	}
	resourceID := incidentResourceID(inc)
	if resourceID == 0 {
		return nil, fmtForbidden()
	}
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	return inc, nil
}

// incidentResourceID extracts labels_json.resource_id without trusting any
// other label (dedupe identity is resource_id only, S-2).
func incidentResourceID(inc *IncidentRow) uint64 {
	if inc == nil || inc.LabelsJSON == "" {
		return 0
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(inc.LabelsJSON), &labels); err != nil {
		return 0
	}
	v := labels["resource_id"]
	if v == "" {
		return 0
	}
	var id uint64
	for _, r := range v {
		if r < '0' || r > '9' {
			return 0
		}
		id = id*10 + uint64(r-'0')
	}
	return id
}

func currentLevel(inc *IncidentRow) string {
	if inc == nil {
		return mechops.LevelP3
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(inc.LabelsJSON), &labels); err == nil {
		if lv := labels["mechops_level"]; mechops.IsValidLevelCode(lv) {
			return lv
		}
	}
	return mechops.LevelForSeverity(inc.Severity)
}

func jsonOrEmptyArray(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "[]"
	}
	return raw
}

// SilenceMatches reports whether one active silence covers (rule, resource).
// mechops silences always carry device_id = NULL, so matching is strictly by
// rule + matchers_json.resource_id (S-6, invariant #21). The existing
// silenceMatches helper cannot be reused: it only compares scope_type /
// device_id / rule and treats empty fields as wildcards.
func SilenceMatches(s *SilenceRow, ruleKey string, resourceID uint64) bool {
	if s == nil || s.Rule != ruleKey {
		return false
	}
	var matchers []struct {
		Field    string `json:"field"`
		Operator string `json:"operator"`
		Value    string `json:"value"`
	}
	if err := json.Unmarshal([]byte(s.MatchersJSON), &matchers); err != nil {
		return false
	}
	target := uitoa(resourceID)
	for _, m := range matchers {
		if m.Field != "resource_id" {
			continue
		}
		switch m.Operator {
		case "=", "==":
			if m.Value == target {
				return true
			}
		case "=~":
			if m.Value == ".*" || m.Value == target {
				return true
			}
		}
	}
	return false
}

// ActiveSilences returns the currently effective silences (cached per round
// by the evaluator).
func (s *Service) ActiveSilences(ctx context.Context) []*SilenceRow {
	rows, err := s.dep.Alerts.ListActiveSilences(ctx)
	if err != nil {
		s.log.Warn("mechops: list silences failed", "err", err)
		return nil
	}
	return rows
}
