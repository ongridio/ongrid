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
