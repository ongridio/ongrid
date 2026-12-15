package mechops

import (
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func baseInput(prev *mechops.StatusCurrent) StateInput {
	return StateInput{
		Prev: prev, Now: time.Now(), Sample: true,
		Health: mechops.HealthHealthy, Availability: mechops.AvailabilityAvailable,
		DegradedFailures: 3, OfflineTimeout: 180 * time.Second, Debounce: 60 * time.Second,
	}
}

func TestEvaluateStateSuccessGoesOnline(t *testing.T) {
	res := EvaluateState(baseInput(nil))
	if res.Status != mechops.StatusOnline {
		t.Fatalf("status = %q, want online", res.Status)
	}
	if res.Failures != 0 || res.LastSeenAt == nil {
		t.Fatalf("failures/lastSeen not updated: %+v", res)
	}
}

func TestOfflineRequiresBothFailuresAndTimeout(t *testing.T) {
	now := time.Now()
	// 3 failures but the last success was 10s ago → still degraded.
	prev := &mechops.StatusCurrent{
		Status: mechops.StatusDegraded, ConsecutiveFailures: 2,
		ObservedAt: now.Add(-10 * time.Second),
	}
	in := baseInput(prev)
	in.Sample = false
	res := EvaluateState(in)
	if res.Status != mechops.StatusDegraded {
		t.Fatalf("status = %q, want degraded (timeout not reached)", res.Status)
	}

	// Same failures, last success 200s ago → offline.
	prev.ObservedAt = now.Add(-200 * time.Second)
	in = baseInput(prev)
	in.Sample = false
	res = EvaluateState(in)
	if res.Status != mechops.StatusOffline {
		t.Fatalf("status = %q, want offline", res.Status)
	}
}

// TestOfflineAnchorIsObservedAtWhenPresent pins the "unchanged for everybody
// else" half of the anchor rule: as soon as the snapshot has a successful sample
// time, the offline window is measured from it and neither CreatedAt nor
// LastChangeAt can move the answer.
func TestOfflineAnchorIsObservedAtWhenPresent(t *testing.T) {
	now := time.Now()

	// Long past CreatedAt, recent success: still inside the window → degraded.
	prev := &mechops.StatusCurrent{
		Status: mechops.StatusDegraded, ConsecutiveFailures: 2,
		ObservedAt:   now.Add(-100 * time.Second),
		CreatedAt:    now.Add(-5000 * time.Second),
		LastChangeAt: now.Add(-5000 * time.Second),
	}
	in := baseInput(prev)
	in.Sample = false
	if res := EvaluateState(in); res.Status != mechops.StatusDegraded {
		t.Fatalf("status = %q, want degraded: a 100s-old success is inside the 180s window "+
			"even though the snapshot is years old", res.Status)
	}

	// Fresh CreatedAt, old success: outside the window → offline.
	prev.CreatedAt = now.Add(-1 * time.Second)
	prev.LastChangeAt = now.Add(-1 * time.Second)
	prev.ObservedAt = now.Add(-200 * time.Second)
	in = baseInput(prev)
	in.Sample = false
	if res := EvaluateState(in); res.Status != mechops.StatusOffline {
		t.Fatalf("status = %q, want offline: ObservedAt must win over a fresh CreatedAt", res.Status)
	}
}

// TestOfflineAnchorWithoutSampleIsImmutable is the never-collected case: with no
// ObservedAt the anchor is CreatedAt, and it must not move while the asset keeps
// failing - otherwise the offline transition itself rewinds the window and the
// state oscillates offline → degraded → offline.
func TestOfflineAnchorWithoutSampleIsImmutable(t *testing.T) {
	now := time.Now()
	prev := &mechops.StatusCurrent{
		Status: mechops.StatusOffline, ConsecutiveFailures: 4,
		CreatedAt:    now.Add(-300 * time.Second),
		LastChangeAt: now.Add(-1 * time.Second), // just transitioned: must be ignored
	}
	for round := 1; round <= 8; round++ {
		in := baseInput(prev)
		in.Sample = false
		in.Now = now.Add(time.Duration(round) * time.Second)
		res := EvaluateState(in)
		if res.Status != mechops.StatusOffline {
			t.Fatalf("round %d: status = %q, want offline (anchor must not advance)", round, res.Status)
		}
		if res.Changed {
			t.Fatalf("round %d: reported a transition back to %q", round, res.Status)
		}
		// The next round starts from what this one produced. CreatedAt is
		// deliberately left alone: that is the whole point of the anchor.
		prev.Status = res.Status
		prev.ConsecutiveFailures = res.Failures
		prev.LastChangeAt = in.Now
	}
}

func TestDebounceOnlyConstrainsReturnToOnline(t *testing.T) {
	now := time.Now()
	prev := &mechops.StatusCurrent{
		Status: mechops.StatusDegraded, ConsecutiveFailures: 0,
		ObservedAt: now.Add(-5 * time.Second), LastChangeAt: now.Add(-5 * time.Second),
	}
	// A good sample inside the debounce window must NOT flip straight to online.
	res := EvaluateState(baseInput(prev))
	if res.Status != mechops.StatusDegraded {
		t.Fatalf("status = %q, want degraded inside debounce window", res.Status)
	}
	if res.ReasonCode != "debounce_wait" {
		t.Fatalf("reason = %q, want debounce_wait", res.ReasonCode)
	}

	// Past the window it flips.
	prev.LastChangeAt = now.Add(-120 * time.Second)
	res = EvaluateState(baseInput(prev))
	if res.Status != mechops.StatusOnline {
		t.Fatalf("status = %q, want online after debounce", res.Status)
	}
}

func TestOnlineToDegradedIsImmediate(t *testing.T) {
	prev := &mechops.StatusCurrent{
		Status: mechops.StatusOnline, ObservedAt: time.Now().Add(-5 * time.Second),
		LastChangeAt: time.Now().Add(-5 * time.Second),
	}
	in := baseInput(prev)
	in.Health = mechops.HealthDegraded
	res := EvaluateState(in)
	if res.Status != mechops.StatusDegraded {
		t.Fatalf("status = %q, want degraded immediately (no debounce on the way down)", res.Status)
	}
}

func TestGapWindowFreezesState(t *testing.T) {
	prev := &mechops.StatusCurrent{Status: mechops.StatusOnline, ConsecutiveFailures: 0, ObservedAt: time.Now()}
	in := baseInput(prev)
	in.Sample = false
	in.InGap = true
	res := EvaluateState(in)
	if res.Status != mechops.StatusUnknown {
		t.Fatalf("status = %q, want unknown while in a gap window", res.Status)
	}
	if res.Failures != 0 {
		t.Fatalf("failures = %d, want 0 (gap must not accumulate failures)", res.Failures)
	}
}

func TestMaintenanceAndRetiredWinOverEverything(t *testing.T) {
	prev := &mechops.StatusCurrent{Status: mechops.StatusOnline}
	in := baseInput(prev)
	in.MaintenanceOverride = true
	if got := EvaluateState(in); got.Status != mechops.StatusMaintenance {
		t.Fatalf("maintenance status = %q", got.Status)
	}

	in = baseInput(prev)
	in.Retired = true
	if got := EvaluateState(in); got.Status != mechops.StatusRetired {
		t.Fatalf("retired status = %q", got.Status)
	}
}

func TestAvailabilityRateExcludesUnknownFromDenominator(t *testing.T) {
	if got := AvailabilityRate(9, 1, 0); got != 100 {
		t.Fatalf("rate = %v, want 100 (online+degraded are up)", got)
	}
	if got := AvailabilityRate(0, 0, 0); got != 0 {
		t.Fatalf("rate = %v, want 0 for an empty denominator", got)
	}
	if got := AvailabilityRate(1, 0, 3); got != 25 {
		t.Fatalf("rate = %v, want 25", got)
	}
}

// TestNoSuccessfulSampleUsesCreatedAtAnchor: a manual confirmation on a
// never-collected asset writes observed_at=now while resources.last_seen_at
// stays NULL (D-01). That observed_at must not be treated as a successful
// sample: the offline window anchors on CreatedAt and LastSeenAt stays nil.
func TestNoSuccessfulSampleUsesCreatedAtAnchor(t *testing.T) {
	now := time.Now()
	prev := &mechops.StatusCurrent{
		Status: mechops.StatusDegraded, ConsecutiveFailures: 0,
		ObservedAt: now.Add(-10 * time.Second), // manual confirmation, not a sample
		CreatedAt:  now.Add(-2 * time.Minute),
	}
	in := baseInput(prev)
	in.Sample = false
	in.DegradedFailures = 1
	in.OfflineTimeout = time.Minute
	in.NoSuccessfulSample = true
	res := EvaluateState(in)
	if res.Status != mechops.StatusOffline {
		t.Fatalf("status = %q, want offline (CreatedAt anchor already past the window)", res.Status)
	}
	if res.LastSeenAt != nil {
		t.Fatalf("LastSeenAt = %v, want nil for a never-collected asset", *res.LastSeenAt)
	}

	// Same snapshot without the flag: observed_at IS a real sample -> window not crossed yet.
	in2 := in
	in2.NoSuccessfulSample = false
	res2 := EvaluateState(in2)
	if res2.Status != mechops.StatusDegraded {
		t.Fatalf("without NoSuccessfulSample status = %q, want degraded", res2.Status)
	}
	if res2.LastSeenAt == nil {
		t.Fatal("without NoSuccessfulSample LastSeenAt should be the observed_at")
	}
}
