package mechops

import (
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// StateInput is one evaluation step of the unified state machine (HLD 7.1).
type StateInput struct {
	// Prev is the current snapshot, nil for a brand-new resource.
	Prev *mechops.StatusCurrent
	// Now is the evaluation instant.
	Now time.Time
	// Sample is true when a collection sample arrived successfully.
	Sample bool
	// Health / Availability come from the sample (already normalised).
	Health       string
	Availability string
	// Reason is the machine code recorded on transition.
	Reason string
	// Source records the judging channel (edge_sample / snmp / manual ...).
	Source string
	// InGap freezes the state to unknown and stops counting failures.
	InGap bool
	// DegradedFailures / OfflineTimeout / Debounce come from Service.Config().
	DegradedFailures    int
	OfflineTimeout      time.Duration
	Debounce            time.Duration
	MaintenanceOverride bool
	Retired             bool
	// NoSuccessfulSample marks a snapshot whose ObservedAt is NOT a last-success
	// sample time: a manual status change on a never-collected asset writes
	// observed_at=now while resources.last_seen_at stays NULL (D-01). Failure
	// evaluation then anchors the offline window on Prev.CreatedAt and leaves
	// res.LastSeenAt nil (so last_seen_at stays NULL and the offline criterion
	// still reaches offline).
	NoSuccessfulSample bool
}

// StateResult is the computed next snapshot fields.
type StateResult struct {
	Status       string
	Reachability string
	Health       string
	Availability string
	ReasonCode   string
	Failures     int
	LastSeenAt   *time.Time
	// ObservedAt, when non-nil, overrides the snapshot's observed_at. The
	// state machine leaves it nil (persistState then falls back to
	// LastSeenAt / the previous snapshot / now). The FR-205 event channel sets
	// it because an online event carries its own event time and that time must
	// reach observed_at even when there is no previous snapshot to inherit.
	ObservedAt *time.Time
	// EventSource marks a transition that came from the event-priority channel
	// (FR-205). It is mirrored into mechops_status_history.sample_json so an
	// audit reader can tell an event-driven flip from a sample-driven one
	// without a schema change. Empty for every sample/failure path.
	EventSource string
	Changed     bool
	PrevStatus  string
}

// EvaluateState applies the single offline criterion — consecutive failures
// ≥ N AND time since last success ≥ offline timeout — and the "debounce only
// constrains the return to online" rule (S-7). It is a pure function: the
// caller persists the result.
func EvaluateState(in StateInput) StateResult {
	prevStatus := mechops.StatusUnknown
	var failures int
	var lastSeen *time.Time
	if in.Prev != nil {
		prevStatus = in.Prev.Status
		failures = in.Prev.ConsecutiveFailures
	}

	res := StateResult{PrevStatus: prevStatus, LastSeenAt: lastSeen}

	// Terminal states win over everything.
	if in.Retired {
		res.Status = mechops.StatusRetired
		res.Reachability = mechops.ReachabilityUnknown
		res.Health = mechops.HealthUnknown
		res.Availability = mechops.AvailabilityUnknown
		res.ReasonCode = "retired"
		res.Changed = prevStatus != mechops.StatusRetired
		return res
	}
	// Maintenance window suppresses alerting but keeps collecting.
	if in.MaintenanceOverride || prevStatus == mechops.StatusMaintenance {
		res.Status = mechops.StatusMaintenance
		res.Reachability = mechops.ReachabilityUnknown
		res.Health = mechops.HealthUnknown
		res.Availability = mechops.AvailabilityUnknown
		res.ReasonCode = "maintenance"
		res.Changed = prevStatus != mechops.StatusMaintenance
		return res
	}
	// Gap window: freeze as unknown, do not accumulate failures (3.10.3 note).
	if in.InGap {
		res.Status = mechops.StatusUnknown
		res.Reachability = mechops.ReachabilityUnknown
		res.Health = mechops.HealthUnknown
		res.Availability = mechops.AvailabilityUnknown
		res.ReasonCode = "gap"
		res.Failures = failures
		res.Changed = prevStatus != mechops.StatusUnknown
		return res
	}

	if in.Sample {
		now := in.Now
		res.LastSeenAt = &now
		res.Failures = 0
		res.Reachability = mechops.ReachabilityReachable
		res.Health = orDefault(in.Health, mechops.HealthHealthy)
		res.Availability = orDefault(in.Availability, mechops.AvailabilityAvailable)
		res.ReasonCode = orDefault(in.Reason, "sample_ok")

		healthy := res.Health == mechops.HealthHealthy && res.Availability == mechops.AvailabilityAvailable
		if !healthy {
			res.Status = mechops.StatusDegraded
			res.ReasonCode = "health_degraded"
			if res.Health == mechops.HealthUnknown && res.Availability == mechops.AvailabilityUnknown {
				res.Status = mechops.StatusOnline
				res.ReasonCode = "sample_ok_no_health"
			}
		} else {
			res.Status = mechops.StatusOnline
		}
		// Debounce constrains ONLY the "return to online" edge.
		if res.Status == mechops.StatusOnline && in.Prev != nil && prevStatus != mechops.StatusOnline {
			since := in.Prev.LastChangeAt
			if !since.IsZero() && in.Now.Sub(since) < in.Debounce {
				res.Status = mechops.StatusDegraded
				res.ReasonCode = "debounce_wait"
			}
		}
		res.Changed = res.Status != prevStatus
		return res
	}

	// Failure path.
	failures++
	res.Failures = failures
	res.Reachability = mechops.ReachabilityUnreachable
	res.Health = mechops.HealthUnhealthy
	res.Availability = mechops.AvailabilityUnavailable
	res.ReasonCode = orDefault(in.Reason, "collect_failed")

	// offlineRef is what the offline window is measured from: the last successful
	// sample when there is one, otherwise the snapshot's CreatedAt.
	//
	// The fallback exists because an asset that has never been collected (a manual
	// status change on a fresh asset creates exactly that snapshot) has no
	// ObservedAt, and `lastSuccess.IsZero()` would then hold forever, leaving the
	// asset stuck at degraded.
	//
	// It must be an anchor that does NOT advance while the asset keeps failing.
	// LastChangeAt does advance - persistState rewrites it on every transition, so
	// the offline transition itself moved the reference to "now" and the next round
	// flipped back to degraded, then crossed again: a self-driven
	// offline->degraded->offline loop, one round per offline timeout, which also
	// pollutes availability (it counts history transitions). CreatedAt is written
	// once on insert and no update path touches it (store.UpsertCurrent's column
	// list has no created_at), so the window only ever grows.
	//
	// The fallback deliberately does NOT feed res.LastSeenAt: observed_at and
	// resources.last_seen_at mean "last successful sample" and must stay empty for
	// an asset that never produced one.
	var offlineRef time.Time
	if in.Prev != nil {
		// ObservedAt on the snapshot is the last successful sample time, so a
		// failure keeps it untouched (it drives the offline criterion).
		lastSuccess := in.Prev.ObservedAt
		offlineRef = lastSuccess
		if in.NoSuccessfulSample || lastSuccess.IsZero() {
			offlineRef = in.Prev.CreatedAt
		} else {
			ls := lastSuccess
			res.LastSeenAt = &ls
		}
	}
	if failures >= in.DegradedFailures && !offlineRef.IsZero() && in.Now.Sub(offlineRef) >= in.OfflineTimeout {
		res.Status = mechops.StatusOffline
		res.ReasonCode = "offline_timeout"
	} else {
		res.Status = mechops.StatusDegraded
	}
	res.Changed = res.Status != prevStatus
	return res
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// AvailabilityRate converts a status sample set into a window rate, excluding
// maintenance / unknown / retired from the denominator (Q-4).
func AvailabilityRate(online, degraded, offline int) float64 {
	denom := online + degraded + offline
	if denom == 0 {
		return 0
	}
	return float64(online+degraded) / float64(denom) * 100
}
