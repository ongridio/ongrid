package acceptance

// D-14 (investigation three keys from the AI report) and D-4 (credential chain)
// acceptance tests.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/secretbox"
)

// stubInvestigator is the injectable InvestigatorPort.
type stubInvestigator struct {
	report *bizmechops.InvestigationReport
	err    error
}

func (s *stubInvestigator) Report(context.Context, uint64) (*bizmechops.InvestigationReport, error) {
	return s.report, s.err
}

// TestInvestigationThreeKeysFromReport covers D-14: the three keys are filled
// from the AI report (evidence tool calls → code_findings, root_cause →
// root_cause_hypothesis) while the timeline messages stay as field_evidence.
func TestInvestigationThreeKeysFromReport(t *testing.T) {
	h := newHarness(t)
	inc := h.DS.Incidents[0]

	// Timeline evidence (also proves field_evidence is preserved alongside the
	// report-derived keys).
	msg := `{"summary":"链路中断","root_cause":"stub","confidence":0.5}`
	if err := h.DB.Create(&alertmodel.Event{
		IncidentID: inc.ID, EventType: alertmodel.EventTypeNote,
		StatusAfter: "open", Severity: inc.Severity, Title: inc.RuleName,
		Message: &msg, ActorType: "user", SnapshotJSON: "{}", Reason: "note",
		OccurredAt: time.Now(),
	}).Error; err != nil {
		t.Fatalf("seed note event: %v", err)
	}

	h.Domain.SetInvestigatorPort(&stubInvestigator{report: &bizmechops.InvestigationReport{
		Status:    "ready",
		RootCause: "光模块告警导致链路中断",
		EvidenceJSON: `[{"tool":"query_prometheus","summary":"光模块 rx_power 掉到 -20dBm"},` +
			`{"tool":"query_logs","summary":"Eth1/1 down"}]`,
		FindingsMD: "## 结论\n光模块故障",
		Confidence: 0.82,
	}})

	got := h.do(http.MethodGet, "/v1/mechops/diagnosis/investigation/"+uitoa(inc.ID), nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
	}
	var body struct {
		CodeFindings        []map[string]any `json:"code_findings"`
		RootCauseHypothesis string           `json:"root_cause_hypothesis"`
		FieldEvidence       []string         `json:"field_evidence"`
		Status              string           `json:"status"`
	}
	got.JSON(t, &body)
	if len(body.CodeFindings) != 2 {
		t.Fatalf("code_findings = %d, want 2 (evidence tool calls)", len(body.CodeFindings))
	}
	if body.CodeFindings[0]["tool"] != "query_prometheus" {
		t.Fatalf("code_findings[0] = %v, want the prometheus tool entry", body.CodeFindings[0])
	}
	if body.RootCauseHypothesis != "光模块告警导致链路中断" {
		t.Fatalf("root_cause_hypothesis = %q", body.RootCauseHypothesis)
	}
	if body.Status != "ready" {
		t.Fatalf("status = %q, want ready", body.Status)
	}
	if len(body.FieldEvidence) == 0 {
		t.Fatal("field_evidence is empty (timeline messages must be preserved)")
	}
}

// TestInvestigationWithoutReportKeepsThreeKeys pins the "always three keys"
// contract when no report exists yet.
func TestInvestigationWithoutReportKeepsThreeKeys(t *testing.T) {
	h := newHarness(t)
	inc := h.DS.Incidents[0]
	h.Domain.SetInvestigatorPort(&stubInvestigator{err: errs.ErrNotFound})

	got := h.do(http.MethodGet, "/v1/mechops/diagnosis/investigation/"+uitoa(inc.ID), nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
	}
	var body map[string]any
	got.JSON(t, &body)
	for _, key := range []string{"code_findings", "root_cause_hypothesis", "field_evidence", "status"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("payload missing key %q: %v", key, body)
		}
	}
	if findings, ok := body["code_findings"].([]any); !ok || len(findings) != 0 {
		t.Fatalf("code_findings = %v, want []", body["code_findings"])
	}
	if body["root_cause_hypothesis"] != "" {
		t.Fatalf("root_cause_hypothesis = %v, want empty", body["root_cause_hypothesis"])
	}
}

// partialCredential seals every ref except one.
type partialCredential struct{ failRef string }

func (p *partialCredential) Seal(_ context.Context, ref string) (string, error) {
	if ref == p.failRef {
		return "", errors.New("vault entry missing")
	}
	return "v1:sealed-" + ref, nil
}

// TestDispatchStagesCredentialsAndReportsCounts covers D-4: dispatch resolves
// each target's credential_ref, seals it, and reports applied /
// failed_targets.
func TestDispatchStagesCredentialsAndReportsCounts(t *testing.T) {
	h := newHarness(t)
	targets := h.DS.CollectTargets
	if len(targets) == 0 {
		t.Fatalf("夹具前置不满足：mechops_collect_targets 期望 ≥1 行，实际 0 行" +
			"（凭据分级下发需要至少一条绑定了资源的 target）")
	}
	edgeID := targets[0].EdgeID
	var resourceIDs []uint64
	for _, ct := range targets {
		if ct.EdgeID == edgeID && ct.ResourceID != nil {
			resourceIDs = append(resourceIDs, *ct.ResourceID)
		}
	}
	if len(resourceIDs) < 2 {
		t.Fatalf("夹具前置不满足：edge %d 上绑定资源的 target 期望 ≥2 个，实际 %d 个"+
			"（负例需要一个成功 + 一个失败的凭据引用）", edgeID, len(resourceIDs))
	}
	if err := h.DB.Model(&mechops.Resource{}).Where("id IN ?", resourceIDs[:2]).
		Updates(map[string]any{"credential_ref": "fx-cred-ok"}).Error; err != nil {
		t.Fatalf("set credential_ref: %v", err)
	}
	if err := h.DB.Model(&mechops.Resource{}).Where("id = ?", resourceIDs[1]).
		Update("credential_ref", "fx-cred-bad").Error; err != nil {
		t.Fatalf("set failing credential_ref: %v", err)
	}
	h.Domain.SetCredentialPort(&partialCredential{failRef: "fx-cred-bad"})
	h.Domain.SetEdgeDevicePort(stubEdgeBinding{bound: true})

	got := h.do(http.MethodPost, "/v1/mechops/collect/dispatch", map[string]any{"edge_id": edgeID}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
	}
	var body struct {
		Dispatched    int      `json:"dispatched"`
		Applied       int      `json:"applied"`
		FailedTargets []string `json:"failed_targets"`
	}
	got.JSON(t, &body)
	if body.Dispatched == 0 {
		t.Fatal("dispatched = 0")
	}
	if body.Applied < 1 {
		t.Fatalf("applied = %d, want >= 1 (the resolvable credential)", body.Applied)
	}
	if len(body.FailedTargets) != 1 {
		t.Fatalf("failed_targets = %v, want exactly the one unresolvable resource", body.FailedTargets)
	}
	// The response must never echo the sealed payload back to the caller.
	if strings.Contains(string(got.Body), "v1:sealed") {
		t.Fatalf("response leaked the sealed credential: %.300s", got.Body)
	}
}

// TestCredentialSealingIsNotPlaintext pins the primitive the production
// adapter uses: the payload that crosses the tunnel is AES-GCM sealed and
// carries none of the vault field values in clear.
func TestCredentialSealingIsNotPlaintext(t *testing.T) {
	plain := `{"community":"public-snmp","account":"onvif-admin"}`
	sealed, err := secretbox.Encrypt(plain)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if sealed == plain || strings.Contains(sealed, "public-snmp") || strings.Contains(sealed, "onvif-admin") {
		t.Fatalf("sealed payload leaks plaintext: %q", sealed)
	}
	back, err := secretbox.Decrypt(sealed)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if back != plain {
		t.Fatalf("round trip mismatch: %q", back)
	}
}
