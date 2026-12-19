package acceptance

import (
	"context"
	"net/http"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// createNeverCollectedResource POSTs one asset through the API and returns its
// id after checking that it really has no collection history: no status
// snapshot and a NULL last_seen_at. Both properties matter for the two tests
// below, so the precondition is asserted instead of assumed.
func createNeverCollectedResource(t *testing.T, h *harness, code string) uint64 {
	t.Helper()
	created := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
		"resource_code": code, "name": "从未采集过的资产",
		"resource_type": "camera", "subtype": "bullet",
		"site_id": h.DS.DomAStationID, "labels_json": "{}", "props_json": "{}",
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create resource status = %d (body %.300s)", created.Status, created.Body)
	}
	var res struct {
		ID uint64 `json:"id"`
	}
	created.JSON(t, &res)
	if res.ID == 0 {
		t.Fatalf("created resource has no id: %.300s", created.Body)
	}

	if seen := lastSeenAt(t, h, res.ID); seen != nil {
		t.Fatalf("precondition: new resource %d already has last_seen_at=%v", res.ID, *seen)
	}
	return res.ID
}

// lastSeenAt reads resources.last_seen_at for one asset; nil means NULL, i.e.
// "never successfully sampled".
func lastSeenAt(t *testing.T, h *harness, id uint64) *time.Time {
	t.Helper()
	var row mechops.Resource
	if err := h.DB.Select("id", "last_seen_at").Where("id = ?", id).First(&row).Error; err != nil {
		t.Fatalf("read last_seen_at: %v", err)
	}
	return row.LastSeenAt
}

// TestManualStatusDoesNotStampZeroTime is the display half of the defect: a
// manual status change on an asset that has never been collected copied the
// snapshot's zero-time observed_at into resources.last_seen_at, and the ledger
// rendered "1/1/0001" for it.
//
// ManualStatus seeds its "previous" snapshot as an empty struct when the asset
// has no snapshot yet, so prev.ObservedAt is the zero time. That value means
// "never successfully sampled" and must stay NULL in the asset row.
func TestManualStatusDoesNotStampZeroTime(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	id := createNeverCollectedResource(t, h, "FX-ZT-0001")

	got := h.do(http.MethodPatch, "/v1/mechops/status/manual", map[string]any{
		"resource_id": id, "status": mechops.StatusMaintenance, "reason": "更换电源模块",
	}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("manual status = %d (body %.300s)", got.Status, got.Body)
	}

	// ① the asset row keeps NULL last_seen_at (authoritative check).
	if seen := lastSeenAt(t, h, id); seen != nil {
		t.Fatalf("last_seen_at = %v, want NULL: a never-collected asset has no last successful sample", *seen)
	}

	// ② and that is what the API hands the SPA (it was "0001-01-01T00:00:00Z").
	detail := h.do(http.MethodGet, "/v1/mechops/resources/"+uitoa(id), nil, super)
	if detail.Status != http.StatusOK {
		t.Fatalf("get resource status = %d (body %.300s)", detail.Status, detail.Body)
	}
	var body struct {
		LastSeenAt *time.Time `json:"last_seen_at"`
	}
	detail.JSON(t, &body)
	if body.LastSeenAt != nil {
		t.Fatalf("GET /resources/%d last_seen_at = %v, want null", id, *body.LastSeenAt)
	}

	// ③ the snapshot's observed_at is now the manual confirmation time (D-01):
	// MySQL NO_ZERO_DATE refuses a zero datetime on the NOT NULL observed_at
	// column, and a manual status change is an explicit confirmation that the
	// state is known at this moment. The never-collected offline anchor is
	// covered separately by TestNeverCollectedResourceStillReachesOffline.
	if cur := h.statusOf(id); cur.ObservedAt.IsZero() {
		t.Fatalf("status snapshot observed_at is zero, want the manual confirmation time")
	} else if d := time.Since(cur.ObservedAt); d < 0 || d > time.Minute {
		t.Fatalf("status snapshot observed_at = %v, want ~now", cur.ObservedAt)
	}
}

// TestNeverCollectedResourceStillReachesOffline is the consequence half.
//
// The offline criterion needs a reference time ("nothing has been seen since
// X"). For an asset that never produced a successful sample the only reference
// is an anchor that does not move while the asset keeps failing — the snapshot's
// CreatedAt. Two earlier shapes are wrong and this test discriminates all three:
//
//   - no anchor at all (the pre-fix behaviour): !IsZero() stays false forever, the
//     asset stops at degraded and never reaches offline;
//   - LastChangeAt as anchor: persistState rewrites it on every transition, so the
//     offline transition itself rewinds the window and the next round flips back
//     to degraded — an offline→degraded→offline loop that also pollutes
//     availability, which counts history transitions.
//
// The path exercised is the one from the report: create (never collected) → mark
// maintenance → release → eight failed collection rounds.
//
// Time is compressed through config (offline timeout 1s, 2 consecutive failures)
// instead of patching observed_at, because patching that field is exactly what
// the defect poisons — the test would repair what it is meant to catch.
func TestNeverCollectedResourceStillReachesOffline(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	id := createNeverCollectedResource(t, h, "FX-ZT-0002")

	manual := func(status, reason string) {
		t.Helper()
		got := h.do(http.MethodPatch, "/v1/mechops/status/manual", map[string]any{
			"resource_id": id, "status": status, "reason": reason,
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("manual status %s = %d (body %.300s)", status, got.Status, got.Body)
		}
	}
	manual(mechops.StatusMaintenance, "进入维护窗口")
	manual(mechops.StatusUnknown, "维护结束，交还采集判定")

	// The collector worker's own entry point, on a service whose thresholds are
	// compressed (the same "restart the Manager, keep the DB" seam the state
	// machine tests use).
	worker := h.newDomainOnSameDB(bizmechops.Config{
		Enabled: true, OfflineTimeoutSeconds: 1, DegradedFailures: 2,
	})
	ctx := context.Background()

	// Eight rounds. Round 1 lands inside the window (degraded); from round 2 on
	// the window is crossed and the state must stay offline, not oscillate. Sleeps
	// are tiny after the first one because the oscillation reproduces on the very
	// next round, not on a long interval.
	const rounds = 8
	sequence := make([]string, 0, rounds)
	for round := 1; round <= rounds; round++ {
		if err := worker.ApplyFailure(ctx, id, "sample_timeout"); err != nil {
			t.Fatalf("apply failure #%d: %v", round, err)
		}
		cur := h.statusOf(id)
		sequence = append(sequence, cur.Status)
		if round == 1 {
			time.Sleep(1100 * time.Millisecond) // cross the 1s window once
		} else if round < rounds {
			time.Sleep(30 * time.Millisecond)
		}
	}
	t.Logf("status sequence over %d failure rounds: %v", rounds, sequence)

	if sequence[0] != mechops.StatusDegraded {
		t.Fatalf("round 1 status = %q, want degraded (window not crossed yet)", sequence[0])
	}
	for i, status := range sequence[1:] {
		if status != mechops.StatusOffline {
			t.Fatalf("round %d status = %q, want offline and stable; full sequence: %v",
				i+2, status, sequence)
		}
	}

	// The ledger must not contain the oscillation either: once offline, a failed
	// round changes nothing, so no offline→degraded row may exist.
	backToDegraded := 0
	for _, row := range h.historyOf(id) {
		if row.FromStatus == mechops.StatusOffline && row.ToStatus == mechops.StatusDegraded {
			backToDegraded++
		}
	}
	if backToDegraded != 0 {
		t.Fatalf("status history contains %d offline→degraded transitions: %v", backToDegraded, sequence)
	}

	cur := h.statusOf(id)
	if cur.ConsecutiveFailures < rounds {
		t.Fatalf("consecutive_failures = %d, want >= %d", cur.ConsecutiveFailures, rounds)
	}

	// The asset row must still not claim a last successful sample.
	if seen := lastSeenAt(t, h, id); seen != nil {
		t.Fatalf("last_seen_at = %v after failed rounds, want NULL (nothing was ever collected)", *seen)
	}
}

// TestManualStatusRejectsBlankReason pins the trim: a reason of spaces used to
// satisfy `reason == ""` and reached the history row as a blank justification.
func TestManualStatusRejectsBlankReason(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	res := h.DS.ResourcesIn(fixtures.DomA)[0]

	got := h.do(http.MethodPatch, "/v1/mechops/status/manual", map[string]any{
		"resource_id": res.ID, "status": mechops.StatusMaintenance, "reason": "   ",
	}, super)
	if got.Status != http.StatusBadRequest {
		t.Fatalf("blank reason status = %d (body %.300s), want 400", got.Status, got.Body)
	}
	if h.statusOf(res.ID).Status == mechops.StatusMaintenance {
		t.Fatalf("a refused manual write still changed the status")
	}
}
