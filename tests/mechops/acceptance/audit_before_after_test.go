package acceptance

// D-24 / FR-602 — configuration-change audit must carry a before/after summary.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// TestConfigChangeAuditCarriesBeforeAfter asserts the shape QA's #29 will
// check: payload = {"before": {...}, "after": {...}} with the CHANGED fields
// only, and the before value must really be the pre-update value.
func TestConfigChangeAuditCarriesBeforeAfter(t *testing.T) {
	h := newHarness(t)

	// ---- collection profile: flip enabled + change interval ----
	created := h.do(http.MethodPost, "/v1/mechops/collect/profiles", map[string]any{
		"profile_code": "d24-probe", "name": "D24 模板",
		"resource_type": "business_app", "protocol": "http_probe",
		"interval_seconds": 60, "timeout_ms": 3000, "retry_max": 0,
		"spec_json": `{"path":"/healthz"}`,
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create profile: %d (%.300s)", created.Status, created.Body)
	}
	profile := decodeAs[mechops.CollectProfile](t, created)

	patch := h.do(http.MethodPatch, "/v1/mechops/collect/profiles/"+uitoa(profile.ID), map[string]any{
		"name": "D24 模板", "resource_type": "business_app", "protocol": "http_probe",
		"interval_seconds": 120, "timeout_ms": 3000, "retry_max": 0,
		"spec_json": `{"path":"/healthz"}`, "enabled": false,
	}, super)
	if patch.Status != http.StatusOK {
		t.Fatalf("patch profile: %d (%.300s)", patch.Status, patch.Body)
	}

	row := latestAudit(t, h, auditmodel.ActionMechopsProfileUpdate)
	payload := decodePayload(t, row)

	before, ok := payload["before"].(map[string]any)
	if !ok || len(before) == 0 {
		t.Fatalf("payload.before missing or empty: %v", payload)
	}
	after, ok := payload["after"].(map[string]any)
	if !ok || len(after) == 0 {
		t.Fatalf("payload.after missing or empty: %v", payload)
	}
	// The before value must be the OLD one (guards against copying after→before).
	if got, want := intOf(before["interval_seconds"]), 60; got != want {
		t.Fatalf("before.interval_seconds = %d, want %d", got, want)
	}
	if got, want := intOf(after["interval_seconds"]), 120; got != want {
		t.Fatalf("after.interval_seconds = %d, want %d", got, want)
	}
	// The version bump is a real mutation and must show up as a diff.
	if got, want := intOf(before["version"]), 1; got != want {
		t.Fatalf("before.version = %d, want 1", got)
	}
	if got, want := intOf(after["version"]), 2; got != want {
		t.Fatalf("after.version = %d, want 2", got)
	}
	// Diff, not the whole row: unchanged fields must not be copied over.
	if _, present := after["timeout_ms"]; present {
		t.Errorf("payload contains unchanged field timeout_ms (audit payload must be a diff)")
	}
	if _, present := payload["credential_ref"]; present {
		t.Error("payload carries credential_ref (FR-602 forbids recording secret material)")
	}
}

// TestResourceUpdateAuditOmitsCredentialRef pins the FR-602 rule on the one
// handler whose row actually owns a credential reference.
func TestResourceUpdateAuditOmitsCredentialRef(t *testing.T) {
	h := newHarness(t)
	res := h.DS.ResourcesIn(fixtures.DomA)[0]
	if err := h.DB.Model(&mechops.Resource{}).Where("id = ?", res.ID).
		Update("credential_ref", "vault/snmp-community").Error; err != nil {
		t.Fatalf("seed credential_ref: %v", err)
	}

	patch := h.do(http.MethodPatch, "/v1/mechops/resources/"+uitoa(res.ID), map[string]any{
		"name": res.Name + "（改）", "enabled": true,
	}, super)
	if patch.Status != http.StatusOK {
		t.Fatalf("patch resource: %d (%.300s)", patch.Status, patch.Body)
	}
	row := latestAudit(t, h, auditmodel.ActionMechopsResourceUpdate)
	payload := decodePayload(t, row)
	raw, _ := json.Marshal(payload)
	if strings.Contains(string(raw), "vault/snmp-community") || strings.Contains(string(raw), "credential_ref") {
		t.Fatalf("resource audit payload leaks credential material: %s", raw)
	}
	after, _ := payload["after"].(map[string]any)
	if after["name"] != res.Name+"（改）" {
		t.Fatalf("after.name = %v, want the new name", after["name"])
	}
}

// latestAudit returns the newest audit row for one action.
func latestAudit(t *testing.T, h *harness, action string) auditmodel.Log {
	t.Helper()
	var row auditmodel.Log
	if err := h.DB.Where("action = ?", action).Order("id desc").First(&row).Error; err != nil {
		t.Fatalf("load audit row %s: %v", action, err)
	}
	return row
}

// decodePayload parses the audit row payload.
func decodePayload(t *testing.T, row auditmodel.Log) map[string]any {
	t.Helper()
	out := map[string]any{}
	if strings.TrimSpace(row.PayloadJSON) == "" {
		t.Fatalf("audit row %d has empty payload", row.ID)
	}
	if err := json.Unmarshal([]byte(row.PayloadJSON), &out); err != nil {
		t.Fatalf("decode payload %q: %v", row.PayloadJSON, err)
	}
	return out
}

func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return -1
	}
}
