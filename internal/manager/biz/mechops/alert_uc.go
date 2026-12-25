package mechops

import (
	"context"
	"encoding/json"
	"strconv"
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
	// P2-3: never present an unconfigured level as an empty channel array —
	// empty means "all enabled platform channels" at runtime, so the catalog
	// read model reports that policy explicitly (copy on write; never mutates
	// the repo's rows).
	out := make([]*mechops.AlertLevel, 0, len(levels))
	for _, l := range levels {
		if l == nil {
			continue
		}
		cp := *l
		if raw := strings.TrimSpace(cp.NotifyChannelsJSON); raw == "" || raw == "[]" {
			cp.NotifyChannelsJSON = `["` + NotifyChannelsAllSelector + `"]`
		}
		out = append(out, &cp)
	}
	return out, int64(len(out)), nil
}

// NotifyChannelsAllSelector is the symbolic selector in
// mechops_alert_levels.notify_channels_json meaning "all enabled platform
// notification channels, resolved at runtime" (P2-3 / FR-301).
const NotifyChannelsAllSelector = "*"

// ParseLevelNotifyChannels parses a level's notify_channels_json.
//
// It returns all=true when the level selects every enabled platform channel —
// which is also the fallback for an empty array, malformed JSON, or an array
// with no usable IDs. This is deliberate (P2-3): an unconfigured level must
// never silently drop notifications. Concrete IDs are returned as ids when at
// least one valid ID is present and no "*" selector is given.
func ParseLevelNotifyChannels(raw string) (all bool, ids []uint64) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true, nil
	}
	var elems []any
	if err := json.Unmarshal([]byte(raw), &elems); err != nil {
		return true, nil
	}
	for _, e := range elems {
		switch v := e.(type) {
		case string:
			s := strings.TrimSpace(v)
			if s == NotifyChannelsAllSelector || strings.EqualFold(s, "all") || strings.EqualFold(s, "enabled") {
				return true, nil
			}
			if id, err := strconv.ParseUint(s, 10, 64); err == nil && id > 0 {
				ids = append(ids, id)
			}
		case float64:
			if v > 0 {
				ids = append(ids, uint64(v))
			}
		}
	}
	if len(ids) == 0 {
		return true, nil
	}
	return false, ids
}

// resolveLevelNotifyChannelIDs resolves the runtime channel pin for one level.
//
// Explicit IDs on the level are intersected with the enabled platform channels
// (a pinned but disabled/deleted channel must not mute the alert: when nothing
// survives, we fall back to all enabled channels). A level configured with
// ["*"] or [] resolves to every enabled platform channel. It returns nil when
// no channel can be resolved here, leaving the caller's existing resolver
// (DBChannelResolver severity/scope/rule pinning) to decide — never an empty
// pin that would drop the notification.
func (s *Service) resolveLevelNotifyChannelIDs(ctx context.Context, levelCode string) []uint64 {
	explicitIDs := []uint64(nil)
	if s.dep.Types != nil && levelCode != "" {
		levels, err := s.dep.Types.ListAlertLevels(ctx)
		if err == nil {
			for _, l := range levels {
				if l != nil && l.LevelCode == levelCode {
					all, ids := ParseLevelNotifyChannels(l.NotifyChannelsJSON)
					if !all && len(ids) > 0 {
						explicitIDs = ids
					}
					break
				}
			}
		}
	}
	enabled := []uint64(nil)
	if s.dep.NotifyProbe != nil {
		if chans, err := s.dep.NotifyProbe.ListEnabledNotifyChannels(ctx); err == nil {
			for _, ch := range chans {
				if ch.Enabled && ch.ID > 0 {
					enabled = append(enabled, ch.ID)
				}
			}
		}
	}
	if explicitIDs != nil {
		if len(enabled) == 0 {
			// No channel inventory available to intersect with: keep the
			// explicit pin and let the resolver handle it.
			return explicitIDs
		}
		enabledSet := make(map[uint64]struct{}, len(enabled))
		for _, id := range enabled {
			enabledSet[id] = struct{}{}
		}
		matched := make([]uint64, 0, len(explicitIDs))
		for _, id := range explicitIDs {
			if _, ok := enabledSet[id]; ok {
				matched = append(matched, id)
			}
		}
		if len(matched) > 0 {
			return matched
		}
		// Every pinned channel is disabled/deleted: fall back to all enabled.
	}
	if len(enabled) > 0 {
		return enabled
	}
	return nil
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
	// CREATE validates all three windows here. Compile no longer does (it only
	// guards the debounce it emits), so this is what stops a brand-new template
	// from storing an out-of-range eval/for window. The PATCH path validates
	// only the windows a patch actually writes.
	if err := validateTemplateWindows(*in); err != nil {
		return nil, err
	}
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

// RuleTemplatePatch is the PATCH /rule-templates/{id} body.
//
// Every field is a POINTER on purpose. The template windows and the JSON
// columns all accept a legal zero value, so "absent" and "explicitly set to
// zero" have to be distinguishable:
//
//   - eval_window_seconds / for_duration_seconds / debounce_seconds accept 0,
//     meaning "this window is off" (validateTemplateWindows: 0 or 60..86400).
//     With a value-typed field the old code read a 0 as "not supplied" and the
//     operator could never turn a window back off.
//   - the JSON columns accept "" as "clear this column" (normalised to {} / []
//     below), and name_zh / name_en / runbook_ref accept "" as a real clear.
//   - enabled is a bool, so a value-typed field could not express "leave it
//     alone" either; the old code compared it against the stored value and a
//     PATCH that simply omitted the key silently disabled a running template.
//
// Deliberately absent: template_code and resource_type (see UpdateRuleTemplate),
// plus the server-owned columns — id, mapped_severity, generated_rule_id,
// version, created_by, timestamps — which the handler must never be able to
// set from a request body.
type RuleTemplatePatch struct {
	NameZh               *string `json:"name_zh"`
	NameEn               *string `json:"name_en"`
	LevelCode            *string `json:"level_code"`
	MetricName           *string `json:"metric_name"`
	ExprTemplate         *string `json:"expr_template"`
	ConditionJSON        *string `json:"condition_json"`
	EvalWindowSeconds    *int    `json:"eval_window_seconds"`
	ForDurationSeconds   *int    `json:"for_duration_seconds"`
	DebounceSeconds      *int    `json:"debounce_seconds"`
	JoinMode             *string `json:"join_mode"`
	SuppressKey          *string `json:"suppress_key"`
	ScopeType            *string `json:"scope_type"`
	NotifyChannelIDsJSON *string `json:"notify_channel_ids_json"`
	AnnotationsJSON      *string `json:"annotations_json"`
	RunbookRef           *string `json:"runbook_ref"`
	DefaultActionsJSON   *string `json:"default_actions_json"`
	Enabled              *bool   `json:"enabled"`
}

// UpdateRuleTemplate patches a template; enabling triggers an automatic
// re-instantiation when mechops.alert.auto_instantiate is on (default true).
//
// Every column an operator can see in the editor is writable here. The two
// exceptions are immutable by design and are ignored even when the body carries
// them:
//
//   - template_code: Compile builds RuleKey as "mechops_"+template_code, and
//     that key is what alert_rules rows and fired incidents are identified by.
//     Renaming the code would orphan every already-dispatched rule and every
//     incident that references the old key.
//   - resource_type: decides which metrics are queried and which scope/profile
//     the rule belongs to, and it seeds the default suppress_key. Moving it is
//     semantically "a different rule", so it has to be a new template.
//
// Everything else — including condition_json, the eval/for windows, join_mode,
// suppress_key, scope_type and default_actions_json — is applied. Those six
// plus the debounce window were previously read out of the body and thrown
// away, so a 200 response could leave the row untouched.
//
// Window validation is scoped to the windows THIS patch writes. The eval / for
// windows are read-only in the editor, so a legacy stored value (e.g.
// eval_window_seconds=30 from before the field was frozen) can never be resent
// by the client; validating the merged row against it would 400 an update that
// only touched name_zh, blaming a column the operator did not change. So the
// eval / for windows are checked here only when the patch carries them
// (`!= nil`). The debounce window is different — it is editable AND reaches the
// compiled rule (notify_window_seconds), so Compile (called below on the merged
// row) still gates it; a legacy illegal debounce therefore still blocks, which
// is correct because it would otherwise emit notify_window_seconds:30.
//
// CREATE still validates all three windows (SaveRuleTemplate →
// validateTemplateWindows). The expression placeholder rules and the level-code
// check still gate the write via Compile.
func (s *Service) UpdateRuleTemplate(ctx context.Context, id uint64, patch *RuleTemplatePatch) (*mechops.RuleTemplate, error) {
	cur, err := s.dep.Alerts.GetRuleTemplate(ctx, id)
	if err != nil {
		return nil, err
	}
	if patch == nil {
		patch = &RuleTemplatePatch{}
	}

	if patch.NameZh != nil {
		cur.NameZh = *patch.NameZh
	}
	if patch.NameEn != nil {
		cur.NameEn = *patch.NameEn
	}
	if patch.LevelCode != nil {
		if !mechops.IsValidLevelCode(*patch.LevelCode) {
			return nil, invalid("invalid level_code")
		}
		cur.LevelCode = *patch.LevelCode
		// mapped_severity is derived, never taken from the body.
		cur.MappedSeverity = mechops.SeverityForLevel(*patch.LevelCode)
	}
	if patch.ExprTemplate != nil {
		cur.ExprTemplate = *patch.ExprTemplate
	}
	if patch.MetricName != nil {
		cur.MetricName = *patch.MetricName
	}
	if patch.ConditionJSON != nil {
		cur.ConditionJSON = jsonOrEmpty(*patch.ConditionJSON)
	}
	if patch.EvalWindowSeconds != nil {
		cur.EvalWindowSeconds = *patch.EvalWindowSeconds
	}
	if patch.ForDurationSeconds != nil {
		cur.ForDurationSeconds = *patch.ForDurationSeconds
	}
	if patch.DebounceSeconds != nil {
		cur.DebounceSeconds = *patch.DebounceSeconds
	}
	if patch.JoinMode != nil {
		// An explicit empty value means "back to the create-time default"
		// rather than "store an empty string", matching SaveRuleTemplate.
		if *patch.JoinMode == "" {
			cur.JoinMode = "all"
		} else {
			cur.JoinMode = *patch.JoinMode
		}
	}
	if patch.SuppressKey != nil {
		if *patch.SuppressKey == "" {
			cur.SuppressKey = cur.ResourceType + ":" + cur.TemplateCode
		} else {
			cur.SuppressKey = *patch.SuppressKey
		}
	}
	if patch.ScopeType != nil {
		if *patch.ScopeType == "" {
			cur.ScopeType = "global"
		} else {
			cur.ScopeType = *patch.ScopeType
		}
	}
	if patch.NotifyChannelIDsJSON != nil {
		cur.NotifyChannelIDsJSON = jsonOrEmptyArray(*patch.NotifyChannelIDsJSON)
	}
	if patch.AnnotationsJSON != nil {
		cur.AnnotationsJSON = jsonOrEmpty(*patch.AnnotationsJSON)
	}
	if patch.RunbookRef != nil {
		cur.RunbookRef = *patch.RunbookRef
	}
	if patch.DefaultActionsJSON != nil {
		cur.DefaultActionsJSON = jsonOrEmptyArray(*patch.DefaultActionsJSON)
	}
	if patch.Enabled != nil && *patch.Enabled != cur.Enabled {
		cur.Enabled = *patch.Enabled
	}
	// Validate the metadata windows only when this patch writes them. A value
	// the patch leaves absent keeps whatever the row already holds (including a
	// legacy illegal eval/for value the operator cannot edit) and must not block
	// the write. debounce_seconds is handled by Compile below, because it is
	// editable and actually reaches the compiled rule.
	if patch.EvalWindowSeconds != nil {
		if err := validateWindow("eval_window_seconds", *patch.EvalWindowSeconds); err != nil {
			return nil, err
		}
	}
	if patch.ForDurationSeconds != nil {
		if err := validateWindow("for_duration_seconds", *patch.ForDurationSeconds); err != nil {
			return nil, err
		}
	}
	cur.Version++
	// Compile re-checks the level code, the placeholders and the debounce window
	// (the only window it emits), so a rejected patch returns 400 before anything
	// is written. It does NOT check eval/for on the merged row — those were
	// validated above when supplied and are otherwise carried unchanged.
	if _, err := Compile(*cur); err != nil {
		return nil, err
	}
	if err := s.dep.Alerts.UpdateRuleTemplate(ctx, cur); err != nil {
		return nil, err
	}
	if cur.Enabled && cur.GeneratedRuleID == nil {
		// KNOWN DEBT (silent failure): auto-instantiate runs after the row is
		// already written, so the PATCH has returned 200 by the time this can
		// fail for any reason other than the (now lenient) windows — e.g. an
		// illegal expression. The error is only logged; the HTTP response stays
		// 200 and generated_rule_id stays nil, leaving the operator on a
		// template the UI calls "saved" but that never got a mirror rule. This
		// is intentionally NOT surfaced as a 4xx here: failing a field edit
		// because the compiled rule is unrelated to that edit would be the
		// wrong direction. Fixing it properly needs a non-fatal field in the
		// PATCH response (currently the response body IS the RuleTemplate, so
		// that is a contract change) — tracked as follow-up, not done here.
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

// IncidentLevelCode derives the P1..P4 ops level of an incident (P2-9 /
// FR-301). The canonical source is labels_json.mechops_level (written by the
// evaluator, escalation and symptom aggregation); when absent it is mapped from
// the stored severity via LevelForSeverity. Never returns an empty string for a
// valid mechops incident: an unknown/blank severity maps to P4 (info), matching
// LevelForSeverity.
func IncidentLevelCode(labelsJSON, severity string) string {
	if strings.TrimSpace(labelsJSON) != "" {
		var labels map[string]string
		if err := json.Unmarshal([]byte(labelsJSON), &labels); err == nil {
			for _, key := range []string{"mechops_level", "mechops_priority"} {
				if lv := labels[key]; mechops.IsValidLevelCode(lv) {
					return lv
				}
			}
		}
	}
	return mechops.LevelForSeverity(severity)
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
	// ParentID 原样透传（>0 才加谓词，0 = 不过滤）。校验只有一条：它是
	// alert_incidents 的 id，0 不是合法 id，所以 0 等价于"不过滤"。
	// 负值不可能出现（uint64），非法字符串在 handler 层就 400 了。
	// T-51 F 读面行级隔离：F 拿到 alerts:list 之后列表必须与设备同一可见集。
	// fieldUserIDForRows 对非 F 恒返回 ""，所以那一路的 SQL 一个字都不变。
	q.FieldUserID = fieldUserIDForRows(sc)
	return s.dep.Alerts.ListIncidents(ctx, q)
}

// AlertDetail bundles the incident with its resource and work orders.
type AlertDetail struct {
	Incident *IncidentRow         `json:"incident"`
	Resource *mechops.Resource    `json:"resource,omitempty"`
	Scope    *mechops.AlertScope  `json:"scope,omitempty"`
	Orders   []*mechops.WorkOrder `json:"orders"`
	Events   []*AlertEventRow     `json:"events"`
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
	// T-51 F 读面行级隔离（PRD-001 §2.2.5）：列表被收窄到"我的设备"，详情也必须
	// 是同一个集合 —— 否则"列表看不到、详情能打开"就是一条越权（拿 id 即可）。
	if err := s.requireResourceVisible(ctx, sc, res, ActionAlertRead); err != nil {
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
// event (FR-405 / D-2). The level bump, event, scope refresh and follow-up
// notification all live in escalateIncident so the automatic timeout scan
// (ScanEscalations) cannot drift from this endpoint.
func (s *Service) EscalateAlert(ctx context.Context, sc Scope, id uint64, levelCode, reason string) (*IncidentRow, error) {
	inc, err := s.alertWithDomain(ctx, sc, id)
	if err != nil {
		return nil, err
	}
	actor := sc.UserID
	return s.escalateIncident(ctx, inc, levelCode, reason, "user", &actor)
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
//
// T-51：加了 sc 形参。事件链挂 `alerts:list`（F 在 T-51 拿到该键），所以它必须
// 过与 `GET /alerts/{id}` 完全相同的行级守卫 —— 否则"详情 403、事件链 200"等于
// 把同一条告警的标题与时间线从侧门放出去。
func (s *Service) ListAlertEvents(ctx context.Context, sc Scope, p Page, incidentID uint64) ([]*AlertEventRow, int64, error) {
	p.Normalize()
	if incidentID == 0 {
		return nil, 0, invalid("incident_id is required")
	}
	if err := s.guardIncidentRead(ctx, sc, incidentID); err != nil {
		return nil, 0, err
	}
	return s.dep.Alerts.ListEvents(ctx, p, incidentID)
}

// ListDeliveries returns the notification delivery rows of one incident.
//
// T-51：同 ListAlertEvents 的守卫。`incident_id == 0`（全量投递）在库里是
// "不加谓词"的查询，它给不出可判定的单条对象 —— 对 F 一律拒（fail-closed），
// 非 F 的行为一个字不变（那是既有的中心级读面）。
func (s *Service) ListDeliveries(ctx context.Context, sc Scope, p Page, incidentID uint64) ([]*DeliveryRow, int64, error) {
	p.Normalize()
	if incidentID == 0 {
		if fieldUserIDForRows(sc) != "" {
			return nil, 0, fmtForbidden()
		}
		return s.dep.Alerts.ListDeliveries(ctx, p, incidentID)
	}
	if err := s.guardIncidentRead(ctx, sc, incidentID); err != nil {
		return nil, 0, err
	}
	return s.dep.Alerts.ListDeliveries(ctx, p, incidentID)
}

// guardIncidentRead 是「告警的附属读面」的行级守卫（事件链 / 投递记录）：
// 与 GetAlert 同一条判据，顺序也相同（先中心级、再行级）。
func (s *Service) guardIncidentRead(ctx context.Context, sc Scope, incidentID uint64) error {
	inc, err := s.dep.Alerts.GetIncident(ctx, incidentID)
	if err != nil {
		return err
	}
	resourceID := incidentResourceID(inc)
	if resourceID == 0 {
		return notFound("incident has no resource_id label")
	}
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return err
	}
	return s.requireResourceVisible(ctx, sc, res, ActionAlertRead)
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
	return IncidentLevelCode(inc.LabelsJSON, inc.Severity)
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
