package mechops

import (
	"encoding/json"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// baseTemplate is the canonical "camera offline P2 (300s)" example of HLD
// 5.1.10.1.
func baseTemplate() mechops.RuleTemplate {
	return mechops.RuleTemplate{
		TemplateCode:         "cam_stream_fail",
		NameZh:               "摄像机离线 P2",
		ResourceType:         "camera",
		LevelCode:            "P2",
		ExprTemplate:         `min_over_time((mechops_camera_online{resource_type="camera"} == 0)[5m:]) == 1`,
		EvalWindowSeconds:    300,
		ForDurationSeconds:   300,
		DebounceSeconds:      0,
		MappedSeverity:       "critical",
		NotifyChannelIDsJSON: "[3,7]",
		AnnotationsJSON:      `{"summary":"取流失败"}`,
		RunbookRef:           "docs/install/mechops-runbook.md#camera",
		ScopeType:            "global",
		Enabled:              true,
	}
}

func TestCompileProducesSingleDeterministicRule(t *testing.T) {
	tpl := baseTemplate()
	got, err := Compile(tpl)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if got.RuleKey != "mechops_cam_stream_fail" {
		t.Fatalf("rule_key = %q", got.RuleKey)
	}
	if got.Kind != "metric_raw" {
		t.Fatalf("kind = %q, want metric_raw", got.Kind)
	}
	if got.JoinMode != "all" || got.SourceType != "custom" || got.ScopeType != "global" {
		t.Fatalf("unexpected fixed fields: %+v", got)
	}
	if got.Enabled {
		t.Fatal("mirror rule must be disabled so the legacy ticker never evaluates it")
	}
	// preview ≡ instantiate: compiling twice must be byte-identical.
	again, err := Compile(tpl)
	if err != nil {
		t.Fatalf("Compile twice: %v", err)
	}
	if got != again {
		t.Fatalf("Compile is not deterministic:\n%+v\n%+v", got, again)
	}
	// labels carry exactly the three frozen keys.
	var labels map[string]string
	if err := json.Unmarshal([]byte(got.LabelsJSON), &labels); err != nil {
		t.Fatalf("labels_json: %v", err)
	}
	if len(labels) != 3 {
		t.Fatalf("labels_json keys = %v, want exactly 3", labels)
	}
	if labels["mechops_priority"] != "P2" || labels["mechops_level"] != "P2" || labels["mechops_template"] != "cam_stream_fail" {
		t.Fatalf("unexpected labels: %v", labels)
	}
	// The expr is passed through untouched (no window wrapping).
	if got.Expr != tpl.ExprTemplate {
		t.Fatalf("expr mutated:\n got %s\nwant %s", got.Expr, tpl.ExprTemplate)
	}
}

func TestCompileNormalizesPlaceholders(t *testing.T) {
	tpl := baseTemplate()
	tpl.TemplateCode = "plc_no_report"
	tpl.ResourceType = "tunnel_device"
	tpl.LevelCode = "P2"
	tpl.DebounceSeconds = 60
	tpl.ExprTemplate = `absent(mechops_tunnel_device_plc_online{resource_type="tunnel_device",section_code=~"{{section_code}}"})`

	got, err := Compile(tpl)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	want := `absent(mechops_tunnel_device_plc_online{resource_type="tunnel_device",section_code=~".*"})`
	if got.Expr != want {
		t.Fatalf("expr = %s\nwant %s", got.Expr, want)
	}
	if got.NotifyWindowSeconds != 60 || got.NotifyMinFires != 1 {
		t.Fatalf("debounce split = (%d,%d), want (60,1)", got.NotifyWindowSeconds, got.NotifyMinFires)
	}
	if got.RuleKey != "mechops_plc_no_report" {
		t.Fatalf("rule_key = %q", got.RuleKey)
	}
}

func TestCompileRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*mechops.RuleTemplate)
	}{
		{"uppercase code", func(t *mechops.RuleTemplate) { t.TemplateCode = "Cam_Stream" }},
		{"empty expr", func(t *mechops.RuleTemplate) { t.ExprTemplate = "" }},
		{"bad level", func(t *mechops.RuleTemplate) { t.LevelCode = "P9" }},
		{"debounce below floor", func(t *mechops.RuleTemplate) { t.DebounceSeconds = 30 }},
		{"placeholder in metric name", func(t *mechops.RuleTemplate) {
			t.ExprTemplate = `mechops_{{site_code}}_online == 0`
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tpl := baseTemplate()
			tc.mod(&tpl)
			if _, err := Compile(tpl); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

// TestCompileIgnoresMetadataWindows pins the split that fixed the preview /
// instantiate deadlock.
//
// eval_window_seconds and for_duration_seconds are metadata that never reach the
// compiled rule — the output is byte-identical to a clean template (this is the
// property QA verified with DeepEqual). So Compile must tolerate a legacy
// out-of-range value for them instead of 400-ing preview/instantiate on a
// read-only column. The write path (validateTemplateWindows) still refuses them,
// so a NEW illegal value can never be stored. debounce_seconds is the one window
// Compile still validates, because it becomes notify_window_seconds.
func TestCompileIgnoresMetadataWindows(t *testing.T) {
	clean, err := Compile(baseTemplate())
	if err != nil {
		t.Fatalf("Compile clean: %v", err)
	}

	dirty := baseTemplate()
	dirty.EvalWindowSeconds = 30
	dirty.ForDurationSeconds = 45
	got, err := Compile(dirty)
	if err != nil {
		t.Fatalf("Compile with dirty eval/for windows: %v (metadata windows must not be validated)", err)
	}
	if got != clean {
		t.Fatalf("dirty eval/for changed the compiled rule:\n dirty %+v\n clean %+v", got, clean)
	}

	if err := validateTemplateWindows(dirty); err == nil {
		t.Fatal("validateTemplateWindows must still reject an out-of-range eval/for window (write path)")
	}

	dirtyDebounce := baseTemplate()
	dirtyDebounce.DebounceSeconds = 30
	if _, err := Compile(dirtyDebounce); err == nil {
		t.Fatal("Compile must reject an out-of-range debounce_seconds (it becomes notify_window_seconds)")
	}
}

func TestDedupeKeyUsesResourceIDOnly(t *testing.T) {
	got := DedupeKey("mechops_cam_stream_fail", 4242)
	if want := "mechops:mechops_cam_stream_fail:4242"; got != want {
		t.Fatalf("dedupe_key = %q, want %q", got, want)
	}
}

func TestSilenceMatchesResourceOnly(t *testing.T) {
	sil := &SilenceRow{
		Rule:         "mechops_cam_stream_fail",
		MatchersJSON: `[{"field":"resource_id","operator":"=","value":"42"}]`,
	}
	if !SilenceMatches(sil, "mechops_cam_stream_fail", 42) {
		t.Fatal("matching resource must be silenced")
	}
	if SilenceMatches(sil, "mechops_cam_stream_fail", 43) {
		t.Fatal("another resource of the same rule must not be silenced")
	}
	if SilenceMatches(sil, "mechops_other", 42) {
		t.Fatal("a different rule must not be silenced")
	}
	if SilenceMatches(&SilenceRow{Rule: "x", MatchersJSON: "[]"}, "x", 42) {
		t.Fatal("an empty matcher must not silence everything")
	}
}
