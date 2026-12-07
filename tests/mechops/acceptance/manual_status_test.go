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

	// ③ the snapshot itself still records "no successful sample yet": the zero
	// observed_at is the marker the offline criterion reads.
	if cur := h.statusOf(id); !cur.ObservedAt.IsZero() {
		t.Fatalf("status snapshot observed_at = %v, want the zero time", cur.ObservedAt)
	}
}

// TestNeverCollectedResourceStillReachesOffline is the consequence half.
//
// The offline criterion needs a reference time ("nothing has been seen since
// X"). For an asset that never produced a successful sample the only reference
// is the first failure of the episode — a brand-new asset (no snapshot at all)
// already works that way, because persistState seeds observed_at with the
// failure instant. A manual status change used to leave a zero observed_at
// behind, which made the "was it ever seen" test permanently false: the asset
// could only ever reach degraded, never offline.
//
// The path exercised is the one from the report: create (never collected) →
// mark maintenance → release → repeated collection failures → offline.
//
// Time is compressed through config (offline timeout 1s, 2 consecutive
// failures) instead of patching observed_at, because patching that field is
// exactly what the defect poisons — the test would repair what it is meant to
// catch.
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
	if err := worker.ApplyFailure(ctx, id, "sample_timeout"); err != nil {
		t.Fatalf("apply failure #1: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := worker.ApplyFailure(ctx, id, "sample_timeout"); err != nil {
		t.Fatalf("apply failure #2: %v", err)
	}

	cur := h.statusOf(id)
	if cur.ConsecutiveFailures < 2 {
		t.Fatalf("consecutive_failures = %d, want >= 2", cur.ConsecutiveFailures)
	}
	if cur.Status != mechops.StatusOffline {
		t.Fatalf("status = %q (reason %q, observed_at %v), want offline: a never-collected asset must be able to cross the offline criterion",
			cur.Status, cur.ReasonCode, cur.ObservedAt)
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
