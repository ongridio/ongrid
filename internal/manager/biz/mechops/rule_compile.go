package mechops

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// templateCodePattern is the validRuleKey alphabet (usecase.go:1286): because
// template_code becomes part of alert_rules.rule_key it must match [a-z0-9_]+.
var templateCodePattern = regexp.MustCompile(`^[a-z0-9_]+$`)

// placeholderPattern matches the ONLY two legal placeholder forms:
// site_code=~"{{site_code}}" / section_code=~"{{section_code}}".
var placeholderPattern = regexp.MustCompile(`(site_code|section_code)=~"\{\{(site_code|section_code)\}\}"`)

// placeholderAnywhere detects stray placeholders that must be rejected.
var placeholderAnywhere = regexp.MustCompile(`\{\{[a-zA-Z0-9_]+\}\}`)

// Compile turns one rule template into exactly one alert_rules row. It is a
// deterministic pure function — no DB, no clock, no user context — so
// POST /rule-templates/{id}/preview and /instantiate produce byte-identical
// output (HLD 5.1.10.1).
//
// The only transformation applied to ExprTemplate is the restricted
// placeholder normalisation ({{site_code}} / {{section_code}} -> .*). No
// window wrapping, no aggregation injection, no AST rewriting.
//
// Window validation here is scoped to the ONE window that actually reaches the
// compiled rule: debounce_seconds becomes notify_window_seconds (and its
// min-fires), so an out-of-range debounce is refused. eval_window_seconds and
// for_duration_seconds are metadata that never enter the output, so Compile
// does NOT validate them — a legacy out-of-range value (e.g. eval=30 written
// before those fields were frozen) must not turn preview/instantiate into a 400
// on a column the operator cannot edit. Their range check lives on the write
// path instead (SaveRuleTemplate / UpdateRuleTemplate), so a NEW illegal value
// can never be stored.
func Compile(t mechops.RuleTemplate) (mechops.CompiledRule, error) {
	code := strings.TrimSpace(t.TemplateCode)
	if code == "" {
		return mechops.CompiledRule{}, invalid("template_code is required")
	}
	if !templateCodePattern.MatchString(code) {
		return mechops.CompiledRule{}, invalid("template_code must match [a-z0-9_]+")
	}
	if !mechops.IsValidLevelCode(t.LevelCode) {
		return mechops.CompiledRule{}, invalid("level_code must be P1..P4")
	}
	expr, err := NormalizeExpr(t.ExprTemplate)
	if err != nil {
		return mechops.CompiledRule{}, err
	}
	// Only the debounce window reaches the output (notify_window_seconds), so it
	// is the only window Compile validates.
	if err := validateWindow("debounce_seconds", t.DebounceSeconds); err != nil {
		return mechops.CompiledRule{}, err
	}

	level := t.LevelCode
	severity := t.MappedSeverity
	if severity == "" {
		severity = mechops.SeverityForLevel(level)
	}

	// labels_json carries exactly three keys, always (v0.4 unified).
	labels := map[string]string{
		"mechops_priority": level,
		"mechops_template": code,
		"mechops_level":    level,
	}

	notify := strings.TrimSpace(t.NotifyChannelIDsJSON)
	if notify == "" {
		notify = "[]"
	}
	annotations := strings.TrimSpace(t.AnnotationsJSON)
	if annotations == "" {
		annotations = "{}"
	}
	window, minFires := 0, 0
	if t.DebounceSeconds > 0 {
		window, minFires = t.DebounceSeconds, 1
	}
	name := t.NameZh
	if name == "" {
		name = code
	}
	if len([]rune(name)) > 128 {
		name = string([]rune(name)[:128])
	}

	return mechops.CompiledRule{
		RuleKey:              "mechops_" + code,
		Kind:                 "metric_raw",
		Name:                 name,
		SourceType:           "custom",
		JoinMode:             "all",
		Expr:                 expr,
		ConditionsJSON:       marshalJSON(map[string]string{"expr": expr}),
		Severity:             severity,
		LabelsJSON:           marshalJSON(labels),
		AnnotationsJSON:      annotations,
		NotifyChannelIDsJSON: notify,
		NotifyWindowSeconds:  window,
		NotifyMinFires:       minFires,
		ScopeType:            "global",
		// Shadow rule: the existing ticker must never evaluate it (F-01).
		Enabled:    false,
		RunbookURL: t.RunbookRef,
	}, nil
}

// NormalizeExpr validates the expression and replaces the two legal
// placeholders with the regex match-all. Anything else containing a
// placeholder is rejected with 400 mechops.invalid_argument.
func NormalizeExpr(raw string) (string, error) {
	expr := strings.TrimSpace(raw)
	if expr == "" {
		return "", invalid("expr_template is required")
	}
	// Reject placeholders outside the label-matcher position first.
	stripped := placeholderPattern.ReplaceAllString(expr, "")
	if placeholderAnywhere.MatchString(stripped) {
		return "", invalid(`placeholders are only allowed as site_code=~"{{site_code}}" or section_code=~"{{section_code}}"`)
	}
	out := placeholderPattern.ReplaceAllStringFunc(expr, func(m string) string {
		sub := placeholderPattern.FindStringSubmatch(m)
		return sub[1] + `=~".*"`
	})
	return out, nil
}

// validateWindow enforces "0 or 60..86400" for one window column. 0 is a legal
// "this window is off"; anything else must sit in the closed 60..86400 range.
func validateWindow(name string, v int) error {
	if v == 0 {
		return nil
	}
	if v < 60 || v > 86400 {
		return invalid("%s must be 0 or within 60..86400", name)
	}
	return nil
}

// validateTemplateWindows enforces "0 or 60..86400" for all three windows. It
// is the whole-row gate used on CREATE (SaveRuleTemplate) so a brand-new
// template can never store an out-of-range value. Compile no longer calls it —
// Compile only guards the debounce window it actually emits — and the PATCH
// path validates only the windows it writes (see UpdateRuleTemplate). The two
// read-only metadata windows (eval/for) are therefore admitted when they are
// only being carried, not written.
func validateTemplateWindows(t mechops.RuleTemplate) error {
	for name, v := range map[string]int{
		"eval_window_seconds":  t.EvalWindowSeconds,
		"for_duration_seconds": t.ForDurationSeconds,
		"debounce_seconds":     t.DebounceSeconds,
	} {
		if err := validateWindow(name, v); err != nil {
			return err
		}
	}
	return nil
}

// Preview returns the compiled rule for an unsaved template edit. It reuses
// Compile so preview ≡ instantiate by construction.
func (s *Service) PreviewRuleTemplate(t mechops.RuleTemplate) (mechops.CompiledRule, error) {
	return Compile(t)
}

// CompiledRuleJSON is the JSON shape returned by preview / instantiate.
func CompiledRuleJSON(c mechops.CompiledRule) map[string]any {
	var cond, labels, annotations any
	_ = json.Unmarshal([]byte(c.ConditionsJSON), &cond)
	_ = json.Unmarshal([]byte(c.LabelsJSON), &labels)
	_ = json.Unmarshal([]byte(c.AnnotationsJSON), &annotations)
	return map[string]any{
		"rule_key":                c.RuleKey,
		"kind":                    c.Kind,
		"name":                    c.Name,
		"source_type":             c.SourceType,
		"join_mode":               c.JoinMode,
		"expr":                    c.Expr,
		"conditions_json":         cond,
		"severity":                c.Severity,
		"labels_json":             labels,
		"annotations_json":        annotations,
		"notify_channel_ids_json": c.NotifyChannelIDsJSON,
		"notify_window_seconds":   c.NotifyWindowSeconds,
		"notify_min_fires":        c.NotifyMinFires,
		"scope_type":              c.ScopeType,
		"enabled":                 c.Enabled,
		"runbook_url":             c.RunbookURL,
	}
}
