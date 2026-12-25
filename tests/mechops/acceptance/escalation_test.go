package acceptance

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// FR-405 — 超时未确认自动升级（HLD 5.1.10.2 「升级」行）
// ---------------------------------------------------------------------------

// TestFR405_TimeoutEscalation pins the automatic escalation ladder:
//
//  1. an open, never-acknowledged P3 incident older than the P3 policy
//     (after_minutes=120) is promoted to P2 on the next scan, with exactly one
//     `escalated` event written by actor_type=system and one follow-up
//     notification;
//  2. the same incident is promoted again on the following scan because it is
//     still older than the P2 policy — the ladder catches up instead of
//     stalling on the first hop;
//  3. P1 is terminal: the seeded P1 policy targets P1 itself, so a third scan
//     must promote nothing;
//  4. an acknowledged incident is never promoted, no matter how old it is.
func TestFR405_TimeoutEscalation(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	ctx := context.Background()

	incidents := h.DS.IncidentsIn(fixtures.DomA)
	if len(incidents) < 2 {
		t.Fatalf("fixture incidents in dom A = %d, want ≥2", len(incidents))
	}
	target := incidents[0]
	acknowledged := incidents[1]
	ackLevel := incidentLevelOf(t, h, acknowledged.ID)

	// Every other incident is acknowledged or retired out of the scan, so the
	// promotion count measures the ladder and nothing else.
	for _, in := range append(h.DS.IncidentsIn(fixtures.DomA), h.DS.IncidentsIn(fixtures.DomB)...) {
		if in.ID == target.ID {
			continue
		}
		ackIncident(t, h, in.ID, in.Resource.ID)
	}

	// The target starts as a P3 that has been open for 121 minutes.
	backdateIncident(t, h, target.ID, target.Resource.ID, mechops.LevelP3, 121*time.Minute)

	beforeNotify := h.Notify.Count()
	promoted, err := h.Domain.ScanEscalations(ctx)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if promoted != 1 {
		t.Fatalf("first scan promoted %d incidents, want 1", promoted)
	}
	assertIncidentLevel(t, h, target.ID, mechops.LevelP2)
	assertEscalatedEvents(t, h, target.ID, 1, "system")
	assertScopeLevel(t, h, target.ID, mechops.LevelP2)
	if got := h.Notify.Count() - beforeNotify; got != 1 {
		t.Fatalf("notifications after first scan = +%d, want +1 (HLD 5.1.10.2 升级后补一条通知)", got)
	}

	// Still 122 minutes old and now P2 → the P2 policy (30 min) is overdue too.
	promoted, err = h.Domain.ScanEscalations(ctx)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if promoted != 1 {
		t.Fatalf("second scan promoted %d incidents, want 1 (P2 → P1 catch-up)", promoted)
	}
	assertIncidentLevel(t, h, target.ID, mechops.LevelP1)
	assertEscalatedEvents(t, h, target.ID, 2, "system")
	assertScopeLevel(t, h, target.ID, mechops.LevelP1)

	// P1 is terminal: its policy points at P1 itself.
	promoted, err = h.Domain.ScanEscalations(ctx)
	if err != nil {
		t.Fatalf("third scan: %v", err)
	}
	if promoted != 0 {
		t.Fatalf("third scan promoted %d incidents, want 0 (P1 is terminal)", promoted)
	}
	assertIncidentLevel(t, h, target.ID, mechops.LevelP1)

	// The acknowledged incident kept its level despite being just as old.
	assertIncidentLevel(t, h, acknowledged.ID, ackLevel)
	assertEscalatedEvents(t, h, acknowledged.ID, 0, "")
}

// TestFR405_NoPolicyNoEscalation proves the scan is driven by the catalog, not
// by a hardcoded ladder: P4 is seeded with `{}` and must never be promoted.
func TestFR405_NoPolicyNoEscalation(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	ctx := context.Background()

	incidents := h.DS.IncidentsIn(fixtures.DomA)
	target := incidents[0]
	for _, in := range append(h.DS.IncidentsIn(fixtures.DomA), h.DS.IncidentsIn(fixtures.DomB)...) {
		if in.ID != target.ID {
			ackIncident(t, h, in.ID, in.Resource.ID)
		}
	}
	backdateIncident(t, h, target.ID, target.Resource.ID, mechops.LevelP4, 30*24*time.Hour)

	promoted, err := h.Domain.ScanEscalations(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if promoted != 0 {
		t.Fatalf("promoted %d incidents, want 0: P4 policy is {}", promoted)
	}
	assertIncidentLevel(t, h, target.ID, mechops.LevelP4)
}

// ackIncident marks one incident acknowledged so the escalation query skips it.
func ackIncident(t *testing.T, h *harness, incidentID, resourceID uint64) {
	t.Helper()
	now := time.Now()
	if err := h.DB.Model(&alertmodel.Incident{}).Where("id = ?", incidentID).
		Updates(map[string]any{"acknowledged_at": now, "status": "acknowledged"}).Error; err != nil {
		t.Fatalf("ack incident %d: %v", incidentID, err)
	}
	if resourceID != 0 {
		if err := h.DB.Model(&mechops.AlertScope{}).Where("incident_id = ?", incidentID).
			Update("status", "acknowledged").Error; err != nil {
			t.Fatalf("ack scope %d: %v", incidentID, err)
		}
	}
}

// backdateIncident rewrites the stored level and firing time of one incident,
// which is the only way to make a 120-minute policy expire inside a unit test.
func backdateIncident(t *testing.T, h *harness, incidentID, resourceID uint64, level string, age time.Duration) {
	t.Helper()
	labels, err := json.Marshal(map[string]string{
		"resource_id":      uitoa(resourceID),
		"mechops_level":    level,
		"mechops_priority": level,
	})
	if err != nil {
		t.Fatalf("marshal labels: %v", err)
	}
	fired := time.Now().Add(-age)
	if err := h.DB.Model(&alertmodel.Incident{}).Where("id = ?", incidentID).
		Updates(map[string]any{
			"labels_json":     string(labels),
			"severity":        mechops.SeverityForLevel(level),
			"status":          "open",
			"acknowledged_at": nil,
			"acknowledged_by": nil,
			"first_fired_at":  fired,
			"last_fired_at":   fired,
		}).Error; err != nil {
		t.Fatalf("backdate incident %d: %v", incidentID, err)
	}
	if err := h.DB.Model(&mechops.AlertScope{}).Where("incident_id = ?", incidentID).
		Updates(map[string]any{
			"level_code": level,
			"priority":   mechops.PriorityForLevel(level),
			"status":     "open",
		}).Error; err != nil {
		t.Fatalf("backdate scope %d: %v", incidentID, err)
	}
}

// assertIncidentLevel reads the level back from labels_json.mechops_level —
// the same key currentLevel() uses, so the assertion cannot pass on a column
// the service never reads.
func assertIncidentLevel(t *testing.T, h *harness, incidentID uint64, want string) {
	t.Helper()
	if got := incidentLevelOf(t, h, incidentID); got != want {
		t.Fatalf("incident %d level = %q, want %q", incidentID, got, want)
	}
	wantSev := mechops.SeverityForLevel(want)
	var row alertmodel.Incident
	if err := h.DB.Select("severity").Where("id = ?", incidentID).First(&row).Error; err != nil {
		t.Fatalf("load incident %d: %v", incidentID, err)
	}
	if row.Severity != wantSev {
		t.Fatalf("incident %d severity = %q, want %q (mapped from %s)", incidentID, row.Severity, wantSev, want)
	}
}

// incidentLevelOf decodes labels_json.mechops_level of one incident.
func incidentLevelOf(t *testing.T, h *harness, incidentID uint64) string {
	t.Helper()
	var row alertmodel.Incident
	if err := h.DB.Where("id = ?", incidentID).First(&row).Error; err != nil {
		t.Fatalf("load incident %d: %v", incidentID, err)
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(row.LabelsJSON), &labels); err != nil {
		t.Fatalf("decode labels of %d: %v", incidentID, err)
	}
	if labels["mechops_level"] == "" {
		t.Fatalf("incident %d has no mechops_level label", incidentID)
	}
	return labels["mechops_level"]
}

// assertEscalatedEvents counts escalated events and checks the actor type.
func assertEscalatedEvents(t *testing.T, h *harness, incidentID uint64, want int64, actor string) {
	t.Helper()
	var rows []alertmodel.Event
	if err := h.DB.Where("incident_id = ? AND event_type = ?", incidentID, alertmodel.EventTypeEscalated).
		Find(&rows).Error; err != nil {
		t.Fatalf("load events of %d: %v", incidentID, err)
	}
	if int64(len(rows)) != want {
		t.Fatalf("escalated events of %d = %d, want %d", incidentID, len(rows), want)
	}
	if want == 0 {
		return
	}
	for _, ev := range rows {
		if ev.ActorType != actor {
			t.Fatalf("escalated event %d actor_type = %q, want %q", ev.ID, ev.ActorType, actor)
		}
		if ev.Reason == "" {
			t.Fatalf("escalated event %d has no reason", ev.ID)
		}
	}
}

// assertScopeLevel proves the shadow row was refreshed in the same pass, so
// the level filter and the big screen see the promoted level immediately.
func assertScopeLevel(t *testing.T, h *harness, incidentID uint64, want string) {
	t.Helper()
	var scope mechops.AlertScope
	if err := h.DB.Where("incident_id = ?", incidentID).First(&scope).Error; err != nil {
		t.Fatalf("load scope %d: %v", incidentID, err)
	}
	if scope.LevelCode != want {
		t.Fatalf("scope %d level_code = %q, want %q", incidentID, scope.LevelCode, want)
	}
	if scope.Priority != mechops.PriorityForLevel(want) {
		t.Fatalf("scope %d priority = %d, want %d", incidentID, scope.Priority, mechops.PriorityForLevel(want))
	}
}
