package acceptance

import (
	"net/http"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// PATCH /v1/mechops/rule-templates/{id} used to answer 200 while dropping seven
// columns on the floor: UpdateRuleTemplate only copied the name / level /
// metric / expression / debounce / notify / annotations / runbook / enabled
// fields off the patch and then wrote the row back. The operator saw a success
// response and the database never changed — the worst failure shape there is,
// because it looks like it worked.
//
// These tests are deliberately DB-level: the HTTP status was always 200, so an
// assertion on the response would have passed on the broken code. Only reading
// the row back proves the value landed.

// ruleTemplatePatchPath is the update endpoint for one template.
func ruleTemplatePatchPath(id uint64) string {
	return "/v1/mechops/rule-templates/" + uitoa(id)
}

// loadTemplate re-reads one template straight from the database.
func (h *harness) loadTemplate(t *testing.T, id uint64) mechops.RuleTemplate {
	t.Helper()
	var out mechops.RuleTemplate
	if err := h.DB.Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		t.Fatalf("reload template %d: %v", id, err)
	}
	return out
}

// patchTemplate sends one PATCH and requires 200.
func (h *harness) patchTemplate(t *testing.T, id uint64, body map[string]any) {
	t.Helper()
	got := h.do(http.MethodPatch, ruleTemplatePatchPath(id), body, super)
	if got.Status != http.StatusOK {
		t.Fatalf("PATCH template: status = %d (body %s)", got.Status, got.Body)
	}
}

// baseTemplate is one fully-populated template used by every case below.
func baseTemplate() map[string]any {
	return map[string]any{
		"template_code":           "fx_patch_all",
		"name_zh":                 "夹具补丁",
		"name_en":                 "Fixture patch",
		"resource_type":           "camera",
		"level_code":              "P3",
		"metric_name":             "cam_stream_up",
		"expr_template":           `cam_stream_up{site_code=~"{{site_code}}"} == 0`,
		"condition_json":          `{}`,
		"eval_window_seconds":     300,
		"for_duration_seconds":    180,
		"debounce_seconds":        60,
		"join_mode":               "all",
		"suppress_key":            "camera:fx_patch_all",
		"notify_channel_ids_json": `[]`,
		"annotations_json":        `{}`,
		"runbook_ref":             "docs/runbook/cam.md",
		"default_actions_json":    `[]`,
		"scope_type":              "global",
		"enabled":                 true,
	}
}

// TestRuleTemplatePatchPersistsEveryEditableColumn is the core regression: each
// of the seven previously-dropped columns must survive a PATCH.
func TestRuleTemplatePatchPersistsEveryEditableColumn(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())

	h.patchTemplate(t, tpl.ID, map[string]any{
		"condition_json":       `{"for":"5m"}`,
		"eval_window_seconds":  600,
		"for_duration_seconds": 240,
		"join_mode":            "any",
		"suppress_key":         "camera:patched",
		"scope_type":           "section",
		"default_actions_json": `[{"skill_key":"restart_stream"}]`,
	})

	got := h.loadTemplate(t, tpl.ID)
	if want := `{"for":"5m"}`; got.ConditionJSON != want {
		t.Errorf("condition_json = %q, want %q", got.ConditionJSON, want)
	}
	if want := 600; got.EvalWindowSeconds != want {
		t.Errorf("eval_window_seconds = %d, want %d", got.EvalWindowSeconds, want)
	}
	if want := 240; got.ForDurationSeconds != want {
		t.Errorf("for_duration_seconds = %d, want %d", got.ForDurationSeconds, want)
	}
	if want := "any"; got.JoinMode != want {
		t.Errorf("join_mode = %q, want %q", got.JoinMode, want)
	}
	if want := "camera:patched"; got.SuppressKey != want {
		t.Errorf("suppress_key = %q, want %q", got.SuppressKey, want)
	}
	if want := "section"; got.ScopeType != want {
		t.Errorf("scope_type = %q, want %q", got.ScopeType, want)
	}
	if want := `[{"skill_key":"restart_stream"}]`; got.DefaultActionsJSON != want {
		t.Errorf("default_actions_json = %q, want %q", got.DefaultActionsJSON, want)
	}

	// The columns that already worked must still work — the fix must not
	// regress the fields that were fine.
	h.patchTemplate(t, tpl.ID, map[string]any{
		"name_zh":                 "夹具补丁 v2",
		"name_en":                 "Fixture patch v2",
		"level_code":              "P1",
		"metric_name":             "cam_stream_up_v2",
		"expr_template":           `cam_stream_up{section_code=~"{{section_code}}"} == 0`,
		"debounce_seconds":        120,
		"notify_channel_ids_json": `[7]`,
		"annotations_json":        `{"summary":"x"}`,
		"runbook_ref":             "docs/runbook/cam-v2.md",
	})
	got = h.loadTemplate(t, tpl.ID)
	if got.NameZh != "夹具补丁 v2" || got.NameEn != "Fixture patch v2" {
		t.Errorf("names = %q / %q, want 夹具补丁 v2 / Fixture patch v2", got.NameZh, got.NameEn)
	}
	if got.LevelCode != "P1" {
		t.Errorf("level_code = %q, want P1", got.LevelCode)
	}
	// mapped_severity is derived, never taken from the client.
	if want := mechops.SeverityForLevel("P1"); got.MappedSeverity != want {
		t.Errorf("mapped_severity = %q, want %q (derived from level_code)", got.MappedSeverity, want)
	}
	if got.MetricName != "cam_stream_up_v2" {
		t.Errorf("metric_name = %q, want cam_stream_up_v2", got.MetricName)
	}
	// The stored column keeps the template form; only the compiled rule is
	// normalised. Assert the raw value so a future "normalise on save" change
	// cannot silently destroy the placeholder.
	const wantExpr = `cam_stream_up{section_code=~"{{section_code}}"} == 0`
	if got.ExprTemplate != wantExpr {
		t.Errorf("expr_template = %q, want %q", got.ExprTemplate, wantExpr)
	}
	if got.DebounceSeconds != 120 {
		t.Errorf("debounce_seconds = %d, want 120", got.DebounceSeconds)
	}
	if got.NotifyChannelIDsJSON != "[7]" {
		t.Errorf("notify_channel_ids_json = %q, want [7]", got.NotifyChannelIDsJSON)
	}
	if got.AnnotationsJSON != `{"summary":"x"}` {
		t.Errorf("annotations_json = %q, want {\"summary\":\"x\"}", got.AnnotationsJSON)
	}
	if got.RunbookRef != "docs/runbook/cam-v2.md" {
		t.Errorf("runbook_ref = %q, want docs/runbook/cam-v2.md", got.RunbookRef)
	}
	if got.Version < 2 {
		t.Errorf("version = %d, want >= 2 after two patches", got.Version)
	}
}

// TestRuleTemplatePatchCanResetWindowToZero is the "empty value" trap.
//
// validateTemplateWindows accepts 0 as a legal setting ("this window is off"),
// so 0 must be distinguishable from "field absent". With the old `!= 0` guard a
// zero was read as "leave it alone" and the operator could never turn a window
// back off. A pointer in the patch body is what makes this expressible.
func TestRuleTemplatePatchCanResetWindowToZero(t *testing.T) {
	h := newHarness(t)
	body := baseTemplate()
	body["eval_window_seconds"] = 300
	body["for_duration_seconds"] = 180
	tpl := h.createTemplate(t, body)
	if got := h.loadTemplate(t, tpl.ID); got.EvalWindowSeconds != 300 {
		t.Fatalf("precondition: eval_window_seconds = %d, want 300", got.EvalWindowSeconds)
	}

	h.patchTemplate(t, tpl.ID, map[string]any{
		"eval_window_seconds":  0,
		"for_duration_seconds": 0,
	})

	got := h.loadTemplate(t, tpl.ID)
	if got.EvalWindowSeconds != 0 {
		t.Errorf("eval_window_seconds = %d, want 0 (explicit zero must clear the window)", got.EvalWindowSeconds)
	}
	if got.ForDurationSeconds != 0 {
		t.Errorf("for_duration_seconds = %d, want 0 (explicit zero must clear the window)", got.ForDurationSeconds)
	}
}

// TestRuleTemplatePatchLeavesAbsentColumnsAlone guards the other half of the
// pointer contract: a field the caller did not send is not a request to clear
// it.
func TestRuleTemplatePatchLeavesAbsentColumnsAlone(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())

	h.patchTemplate(t, tpl.ID, map[string]any{"name_zh": "只改名"})

	got := h.loadTemplate(t, tpl.ID)
	if got.NameZh != "只改名" {
		t.Fatalf("name_zh = %q, want 只改名", got.NameZh)
	}
	if got.EvalWindowSeconds != 300 || got.ForDurationSeconds != 180 {
		t.Errorf("windows = %d/%d, want 300/180 untouched",
			got.EvalWindowSeconds, got.ForDurationSeconds)
	}
	if got.ConditionJSON != "{}" || got.JoinMode != "all" || got.ScopeType != "global" {
		t.Errorf("untouched columns changed: condition=%q join=%q scope=%q",
			got.ConditionJSON, got.JoinMode, got.ScopeType)
	}
	if got.SuppressKey != "camera:fx_patch_all" {
		t.Errorf("suppress_key = %q, want the create-time default", got.SuppressKey)
	}
	// enabled is the same trap in bool form: the old code compared the incoming
	// (zero) value against the stored one, so ANY patch that omitted the key
	// disabled a running template.
	if !got.Enabled {
		t.Error("enabled = false, want true (a patch without the key must not disable the template)")
	}
}

// TestRuleTemplatePatchIgnoresIdentityColumns pins the two deliberately
// immutable columns: template_code becomes alert_rules.rule_key, and
// resource_type decides which metrics and scope the rule belongs to. Letting
// either move would silently orphan the dispatched rule.
func TestRuleTemplatePatchIgnoresIdentityColumns(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())

	got := h.do(http.MethodPatch, ruleTemplatePatchPath(tpl.ID), map[string]any{
		"template_code": "fx_renamed",
		"resource_type": "router",
		"name_zh":       "身份列不可改",
	}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", got.Status, got.Body)
	}

	row := h.loadTemplate(t, tpl.ID)
	if row.TemplateCode != "fx_patch_all" {
		t.Errorf("template_code = %q, want fx_patch_all (immutable)", row.TemplateCode)
	}
	if row.ResourceType != "camera" {
		t.Errorf("resource_type = %q, want camera (immutable)", row.ResourceType)
	}
	if row.NameZh != "身份列不可改" {
		t.Errorf("name_zh = %q, want 身份列不可改 (an editable column in the same body must still apply)", row.NameZh)
	}
}

// TestRuleTemplatePatchStillValidatesWindows makes sure persisting the windows
// did not open a hole: Compile (which runs validateTemplateWindows) is still on
// the path, so 30 seconds is refused and nothing is written.
func TestRuleTemplatePatchStillValidatesWindows(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())

	got := h.do(http.MethodPatch, ruleTemplatePatchPath(tpl.ID), map[string]any{
		"eval_window_seconds": 30,
	}, super)
	if got.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a 30s window (body %s)", got.Status, got.Body)
	}

	row := h.loadTemplate(t, tpl.ID)
	if row.EvalWindowSeconds != 300 {
		t.Errorf("eval_window_seconds = %d, want the stored 300 (a rejected patch must not write)", row.EvalWindowSeconds)
	}
}

// TestRuleTemplatePatchValidatesExpression covers the other Compile guard: an
// illegal placeholder is still a 400 and still leaves the row untouched.
func TestRuleTemplatePatchValidatesExpression(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())

	got := h.do(http.MethodPatch, ruleTemplatePatchPath(tpl.ID), map[string]any{
		"expr_template": `cam_stream_up{site_code="{{site_code}}"} == 0`,
	}, super)
	if got.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a placeholder outside a matcher (body %s)", got.Status, got.Body)
	}

	row := h.loadTemplate(t, tpl.ID)
	if row.ExprTemplate != `cam_stream_up{site_code=~"{{site_code}}"} == 0` {
		t.Errorf("expr_template = %q, want the original", row.ExprTemplate)
	}
}

// TestRuleTemplatePatchCannotClearRequiredColumns documents what an explicit
// empty string means for the columns that have no default. Empty is a request
// to clear, so the compiler's own validators decide: an empty expression and an
// unknown level are 400, while an empty name is legal (Compile falls back to
// the template code).
func TestRuleTemplatePatchCannotClearRequiredColumns(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"expr_template", map[string]any{"expr_template": ""}},
		{"level_code", map[string]any{"level_code": ""}},
		{"level_code out of range", map[string]any{"level_code": "P5"}},
	} {
		got := h.do(http.MethodPatch, ruleTemplatePatchPath(tpl.ID), tc.body, super)
		if got.Status != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body %s)", tc.name, got.Status, got.Body)
		}
	}
	row := h.loadTemplate(t, tpl.ID)
	if row.ExprTemplate != `cam_stream_up{site_code=~"{{site_code}}"} == 0` || row.LevelCode != "P3" {
		t.Errorf("rejected patches changed the row: expr=%q level=%q", row.ExprTemplate, row.LevelCode)
	}

	// An explicit empty name is a legal clear; Compile falls back to the code.
	h.patchTemplate(t, tpl.ID, map[string]any{"name_zh": ""})
	if row = h.loadTemplate(t, tpl.ID); row.NameZh != "" {
		t.Errorf("name_zh = %q, want cleared by an explicit empty string", row.NameZh)
	}
}

// seedLegacyEvalWindow writes an out-of-range eval_window_seconds straight into
// the row, bypassing the API. Create would 400 on it, so this is the only way to
// simulate a value stored before the window semantics tightened — exactly the
// legacy data that must not block an unrelated update.
func (h *harness) seedLegacyEvalWindow(t *testing.T, id uint64, value int) {
	t.Helper()
	if err := h.DB.Model(&mechops.RuleTemplate{}).Where("id = ?", id).
		Update("eval_window_seconds", value).Error; err != nil {
		t.Fatalf("seed legacy eval_window_seconds=%d: %v", value, err)
	}
	if got := h.loadTemplate(t, id).EvalWindowSeconds; got != value {
		t.Fatalf("precondition: eval_window_seconds = %d, want %d", got, value)
	}
}

// TestRuleTemplatePatchAllowsUpdateOnLegacyInvalidWindow is the regression this
// change exists for.
//
// The eval / for windows are read-only in the editor now, so a legacy illegal
// value (eval_window_seconds=30) can never be sent by the browser. Validating
// the whole merged row would 400 an update that only touched name_zh, blaming a
// column the operator did not change — "save looks possible, actually fails",
// which is worse than the original "save is disabled". Update must succeed and
// leave the legacy value exactly as it was.
func TestRuleTemplatePatchAllowsUpdateOnLegacyInvalidWindow(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())
	h.seedLegacyEvalWindow(t, tpl.ID, 30)

	got := h.do(http.MethodPatch, ruleTemplatePatchPath(tpl.ID), map[string]any{
		"name_zh": "改名不碰窗口",
	}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (an unrelated update must not be blocked by a legacy window; body %s)", got.Status, got.Body)
	}

	row := h.loadTemplate(t, tpl.ID)
	if row.NameZh != "改名不碰窗口" {
		t.Errorf("name_zh = %q, want 改名不碰窗口", row.NameZh)
	}
	if row.EvalWindowSeconds != 30 {
		t.Errorf("eval_window_seconds = %d, want the untouched legacy 30 (must not be corrected or cleared)", row.EvalWindowSeconds)
	}
}

// TestRuleTemplatePatchStillRejectsNewIllegalWindow is the other half: skipping
// validation for UNTOUCHED windows must not open a hole for a value the patch
// actually writes. A newly supplied 45s window is still a 400 and writes nothing.
func TestRuleTemplatePatchStillRejectsNewIllegalWindow(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())
	h.seedLegacyEvalWindow(t, tpl.ID, 30)

	got := h.do(http.MethodPatch, ruleTemplatePatchPath(tpl.ID), map[string]any{
		"eval_window_seconds": 45,
	}, super)
	if got.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a newly supplied 45s window (body %s)", got.Status, got.Body)
	}
	if row := h.loadTemplate(t, tpl.ID); row.EvalWindowSeconds != 30 {
		t.Errorf("eval_window_seconds = %d, want the legacy 30 (a rejected patch must not write)", row.EvalWindowSeconds)
	}
}

// TestRuleTemplatePatchCanRepairLegacyInvalidWindow: a legal value supplied by
// the patch is written, so the operator can fix the legacy row once (e.g. from a
// future editor or API client). 100 is inside 60..86400.
func TestRuleTemplatePatchCanRepairLegacyInvalidWindow(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())
	h.seedLegacyEvalWindow(t, tpl.ID, 30)

	h.patchTemplate(t, tpl.ID, map[string]any{"eval_window_seconds": 100})

	if row := h.loadTemplate(t, tpl.ID); row.EvalWindowSeconds != 100 {
		t.Errorf("eval_window_seconds = %d, want 100 (a legal patch repairs the legacy value)", row.EvalWindowSeconds)
	}
}

// TestRuleTemplateCreateStillValidatesWindows pins CREATE: the preview/compile
// leniency and the per-field PATCH leniency are scoped to their paths. A
// brand-new template may not be created with ANY out-of-range window — the
// write path (SaveRuleTemplate) validates all three.
func TestRuleTemplateCreateStillValidatesWindows(t *testing.T) {
	for _, col := range []string{"eval_window_seconds", "for_duration_seconds", "debounce_seconds"} {
		t.Run(col, func(t *testing.T) {
			h := newHarness(t)
			body := baseTemplate()
			body[col] = 30

			got := h.do(http.MethodPost, "/v1/mechops/rule-templates", body, super)
			if got.Status != http.StatusBadRequest {
				t.Fatalf("create with %s=30: status = %d, want 400 (body %s)", col, got.Status, got.Body)
			}
		})
	}
}

// TestRuleTemplatePatchClearsJSONColumnsWithEmptyString checks the normalisation
// path: an empty JSON column would otherwise be written verbatim and blow up
// the first consumer that calls json.Unmarshal on it.
func TestRuleTemplatePatchClearsJSONColumnsWithEmptyString(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())
	h.patchTemplate(t, tpl.ID, map[string]any{
		"annotations_json":        `{"summary":"x"}`,
		"notify_channel_ids_json": `[7]`,
		"default_actions_json":    `[{"skill_key":"restart_stream"}]`,
	})

	h.patchTemplate(t, tpl.ID, map[string]any{
		"annotations_json":        "",
		"notify_channel_ids_json": "",
		"default_actions_json":    "",
		"condition_json":          "",
	})

	row := h.loadTemplate(t, tpl.ID)
	if row.AnnotationsJSON != "{}" {
		t.Errorf("annotations_json = %q, want {} after clearing", row.AnnotationsJSON)
	}
	if row.NotifyChannelIDsJSON != "[]" {
		t.Errorf("notify_channel_ids_json = %q, want [] after clearing", row.NotifyChannelIDsJSON)
	}
	if row.DefaultActionsJSON != "[]" {
		t.Errorf("default_actions_json = %q, want [] after clearing", row.DefaultActionsJSON)
	}
	if row.ConditionJSON != "{}" {
		t.Errorf("condition_json = %q, want {} after clearing", row.ConditionJSON)
	}
}

// seedLegacyWindow writes an out-of-range value for one window column straight
// into the row, bypassing the API (create would 400 on it). It simulates data
// stored before the window semantics tightened.
func (h *harness) seedLegacyWindow(t *testing.T, id uint64, column string, value int) {
	t.Helper()
	if err := h.DB.Model(&mechops.RuleTemplate{}).Where("id = ?", id).
		Update(column, value).Error; err != nil {
		t.Fatalf("seed legacy %s=%d: %v", column, value, err)
	}
}

// compileExprFor reads back the expr a preview produces for one stored template.
func (h *harness) previewExpr(t *testing.T, id uint64, body map[string]any) (int, string) {
	t.Helper()
	got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(id)+"/preview", body, super)
	if got.Status != http.StatusOK {
		return got.Status, ""
	}
	var compiled map[string]any
	got.JSON(t, &compiled)
	expr, _ := compiled["expr"].(string)
	return got.Status, expr
}

// TestRuleTemplatePreviewAllowsLegacyInvalidEvalWindow is the preview half of
// the deadlock fix. eval_window_seconds never reaches the compiled rule (QA: the
// compile output is identical with eval=30), and it is read-only in the editor,
// so a legacy 30 must not turn Preview into a 400 on a column the operator
// cannot edit. Preview succeeds and produces the normal, normalised expr.
func TestRuleTemplatePreviewAllowsLegacyInvalidEvalWindow(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())
	h.seedLegacyWindow(t, tpl.ID, "eval_window_seconds", 30)

	got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/preview", map[string]any{}, super)
	t.Logf("dirty stored eval=30, body {} -> %d %s", got.Status, got.Body)
	if got.Status != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (eval=30 is metadata, not compiled)", got.Status)
	}
	var compiled map[string]any
	got.JSON(t, &compiled)
	const wantExpr = `cam_stream_up{site_code=~".*"} == 0`
	if expr, _ := compiled["expr"].(string); expr != wantExpr {
		t.Errorf("expr = %q, want %q", expr, wantExpr)
	}
}

// TestRuleTemplateInstantiateAllowsLegacyInvalidEvalWindow is the instantiate
// half: a legacy illegal eval must not stop the row from being dispatched, and
// generated_rule_id must be back-filled.
func TestRuleTemplateInstantiateAllowsLegacyInvalidEvalWindow(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())
	h.seedLegacyWindow(t, tpl.ID, "eval_window_seconds", 30)
	if row := h.loadTemplate(t, tpl.ID); row.GeneratedRuleID != nil {
		t.Fatalf("precondition: generated_rule_id = %v, want nil before instantiate", *row.GeneratedRuleID)
	}

	got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/instantiate", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("instantiate status = %d, want 200 (eval=30 is metadata; body %s)", got.Status, got.Body)
	}
	if row := h.loadTemplate(t, tpl.ID); row.GeneratedRuleID == nil {
		t.Error("generated_rule_id = nil, want it back-filled after instantiate")
	}
}

// TestRuleTemplatePreviewRejectsExplicitIllegalEvalWindow is the other side of
// the line: eval_window_seconds never reaches the compiled rule, but when the
// preview BODY explicitly sets an illegal 30 the operator is actively submitting
// bad input — that must be a 400. Contrast with
// TestRuleTemplatePreviewAllowsLegacyInvalidEvalWindow, where the dirty 30 is
// only in the stored row and the body does not touch it.
func TestRuleTemplatePreviewRejectsExplicitIllegalEvalWindow(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate()) // stored eval = 300 (clean)

	got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/preview",
		map[string]any{"eval_window_seconds": 30}, super)
	t.Logf("explicit eval=30 in body -> %d %s", got.Status, got.Body)
	if got.Status != http.StatusBadRequest {
		t.Fatalf("preview with explicit eval_window_seconds=30: status = %d, want 400 (body %s)", got.Status, got.Body)
	}
}

// TestRuleTemplatePreviewAllowsLegacyInvalidForDuration: for_duration is metadata
// too, so a legacy 45 must not block preview either.
func TestRuleTemplatePreviewAllowsLegacyInvalidForDuration(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())
	h.seedLegacyWindow(t, tpl.ID, "for_duration_seconds", 45)

	if status, _ := h.previewExpr(t, tpl.ID, map[string]any{}); status != http.StatusOK {
		t.Fatalf("preview status = %d, want 200 (for_duration=45 is metadata, not compiled)", status)
	}
}

// TestRuleTemplatePreviewRejectsLegacyInvalidDebounce is the guard the other
// direction: debounce_seconds DOES reach the compiled rule (notify_window_seconds),
// so an out-of-range 30 must still be refused on preview.
func TestRuleTemplatePreviewRejectsLegacyInvalidDebounce(t *testing.T) {
	h := newHarness(t)
	tpl := h.createTemplate(t, baseTemplate())
	h.seedLegacyWindow(t, tpl.ID, "debounce_seconds", 30)

	status, _ := h.previewExpr(t, tpl.ID, map[string]any{})
	if status != http.StatusBadRequest {
		t.Fatalf("preview status = %d, want 400 (debounce=30 would emit notify_window_seconds=30)", status)
	}
}
