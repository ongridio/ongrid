package acceptance

// FR-204 (degraded ⇒ P3 alert) and D-1 (collection overrun counter) tests.
//
// Both paths are domain-side: the alert is raised where the transition is
// known (the rule evaluator only sees Prom series), and the overrun counter is
// computed from the target rows the manager already stores — the tunnel
// carries samples, not counters.

import (
	"context"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// TestDegradedRaisesP3AlertOnceAndResolves covers FR-204 end to end on the
// state machine: crossing the consecutive-failure threshold raises exactly one
// P3 mechops incident (no duplicates while it stays degraded), and returning to
// online resolves it.
func TestDegradedRaisesP3AlertOnceAndResolves(t *testing.T) {
	h := newHarnessWithConfig(t, fixtures.SectionABOptions(), bizmechops.Config{
		Enabled: true, SeedCatalogs: true,
		OfflineTimeoutSeconds: 180, DegradedFailures: 3, StateDebounceSeconds: 0,
	})
	ctx := context.Background()
	res := h.DS.ResourcesIn(fixtures.DomA)[0]
	h.resetStatus(res.ID)

	// Two failures: below the threshold, nothing raised yet.
	for i := 0; i < 2; i++ {
		if err := h.Domain.ApplyFailure(ctx, res.ID, "probe_timeout"); err != nil {
			t.Fatalf("failure %d: %v", i+1, err)
		}
	}
	if got := h.countP3Incidents(); got != 0 {
		t.Fatalf("P3 incidents below threshold = %d, want 0", got)
	}

	// Third failure crosses the threshold → exactly one P3 incident.
	if err := h.Domain.ApplyFailure(ctx, res.ID, "probe_timeout"); err != nil {
		t.Fatalf("threshold failure: %v", err)
	}
	if got := h.countP3Incidents(); got != 1 {
		t.Fatalf("P3 incidents after threshold = %d, want 1", got)
	}
	dedupe := "mechops:mechops_collect_degraded:" + uitoa(res.ID)
	var inc mechopsIncidentRow
	if err := h.DB.Raw(`SELECT id, rule, status, dedupe_key, labels_json FROM alert_incidents WHERE dedupe_key = ?`, dedupe).
		Scan(&inc).Error; err != nil {
		t.Fatalf("load degraded incident: %v", err)
	}
	if inc.ID == 0 {
		t.Fatalf("no incident with dedupe key %s", dedupe)
	}
	if inc.Status != "open" {
		t.Fatalf("degraded incident status = %q, want open", inc.Status)
	}

	// Further failures while already degraded must not fork a second incident.
	for i := 0; i < 3; i++ {
		if err := h.Domain.ApplyFailure(ctx, res.ID, "probe_timeout"); err != nil {
			t.Fatalf("extra failure %d: %v", i+1, err)
		}
	}
	if got := h.countP3Incidents(); got != 1 {
		t.Fatalf("P3 incidents after repeated failures = %d, want 1 (dedupe)", got)
	}

	// Recovery resolves it.
	if err := h.Domain.ApplySample(ctx, res.ID, mechops.HealthHealthy, mechops.AvailabilityAvailable, "sample_ok"); err != nil {
		t.Fatalf("recovery sample: %v", err)
	}
	var status string
	if err := h.DB.Raw(`SELECT status FROM alert_incidents WHERE dedupe_key = ?`, dedupe).Scan(&status).Error; err != nil {
		t.Fatalf("reload incident: %v", err)
	}
	if status != "resolved" {
		t.Fatalf("degraded incident status after recovery = %q, want resolved", status)
	}
}

// TestScanCollectOverrunsCountsByProtocol covers D-1's fleet-level counter.
func TestScanCollectOverrunsCountsByProtocol(t *testing.T) {
	h := newHarness(t)
	writer := &recordingMetricWriter{}
	h.Domain.SetMetricWriter(writer)

	// One target whose last accepted round is 3 intervals old, one that is
	// current: only the first must count.
	targets := h.DS.CollectTargets
	if len(targets) == 0 {
		t.Fatalf("夹具前置不满足：mechops_collect_targets 期望 ≥1 行，实际 0 行" +
			"（采集超期计数需要至少一条 target 才有观测面）")
	}
	var profileID uint64
	if err := h.DB.Raw(`SELECT profile_id FROM mechops_collect_targets ORDER BY id ASC LIMIT 1`).Scan(&profileID).Error; err != nil {
		t.Fatalf("read profile id: %v", err)
	}
	var interval int
	var protocol string
	if err := h.DB.Raw(`SELECT interval_seconds, protocol FROM mechops_collect_profiles WHERE id = ?`, profileID).
		Row().Scan(&interval, &protocol); err != nil {
		t.Fatalf("read profile: %v", err)
	}
	if interval <= 0 {
		interval = 60
	}
	stale := time.Now().Add(-time.Duration(3*interval) * time.Second)
	if err := h.DB.Exec(`UPDATE mechops_collect_targets SET last_collect_at = ?`, stale).Error; err != nil {
		t.Fatalf("age target: %v", err)
	}

	if err := h.Domain.ScanCollectOverruns(context.Background()); err != nil {
		t.Fatalf("ScanCollectOverruns: %v", err)
	}
	if writer.count == 0 {
		t.Fatalf("overrun counter not incremented (protocol %q)", protocol)
	}
	if writer.protocols[0] != protocol {
		t.Fatalf("overrun labelled %q, want %q", writer.protocols[0], protocol)
	}

	// A fresh round clears the overrun: no further increments.
	if err := h.DB.Exec(`UPDATE mechops_collect_targets SET last_collect_at = ?`, time.Now()).Error; err != nil {
		t.Fatalf("refresh target: %v", err)
	}
	before := writer.count
	if err := h.Domain.ScanCollectOverruns(context.Background()); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if writer.count != before {
		t.Fatalf("overrun counted for a current target (%d → %d)", before, writer.count)
	}
}

// recordingMetricWriter is the injectable MetricWriterPort.
type recordingMetricWriter struct {
	count         int
	protocols     []string
	historyPruned int64
}

func (w *recordingMetricWriter) IncCollectRoundOverrun(protocol string) {
	w.count++
	w.protocols = append(w.protocols, protocol)
}

// D-4 credential counters — unused by the overrun assertions.
func (w *recordingMetricWriter) IncCredentialWriteCall(string) {}
func (w *recordingMetricWriter) IncCredentialTargets(int)      {}
func (w *recordingMetricWriter) IncCredentialApplied(int)      {}
func (w *recordingMetricWriter) IncCredentialFailed()          {}
func (w *recordingMetricWriter) IncHistoryPruned(n int64)      { w.historyPruned += n }

// mechopsIncidentRow is the projection the FR-204 assertions read.
type mechopsIncidentRow struct {
	ID         uint64 `gorm:"column:id"`
	Rule       string `gorm:"column:rule"`
	Status     string `gorm:"column:status"`
	DedupeKey  string `gorm:"column:dedupe_key"`
	LabelsJSON string `gorm:"column:labels_json"`
}

// countP3Incidents counts mechops P3 incidents across the fixture DB.
func (h *harness) countP3Incidents() int64 {
	h.TB.Helper()
	var n int64
	if err := h.DB.Raw(`SELECT COUNT(*) FROM alert_incidents
		WHERE scope = 'mechops' AND rule LIKE 'mechops\_%' ESCAPE '\'
		  AND json_extract(labels_json,'$.mechops_level') = 'P3'`).Scan(&n).Error; err != nil {
		h.TB.Fatalf("count P3 incidents: %v", err)
	}
	return n
}
