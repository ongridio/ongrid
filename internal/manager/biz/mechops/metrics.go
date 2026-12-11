package mechops

import (
	"errors"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
)

// Mechops evaluator self-observability (#62). Label cardinality is bounded by
// the rule-template set (mechops_rule_templates rows, O(10)), never by
// resource / incident — AGENTS.md high-cardinality red line.
//
// The vectors are package-globals so the hot path (EvaluateOnce, every
// RuleEvalSeconds) does not have to thread a handle through the service
// constructor; RegisterMetrics must be called once at boot
// (cmd/ongrid/bootstrap_mechops.go) with the manager's shared registry.
// Until then the increment helpers are no-ops.
var (
	// MechopsStormSuppressedTotal counts dedupe keys the storm-shaper held
	// back in a window (S-5 / invariant #19). Each key counts at most once
	// per window — the counter therefore measures suppressed *incidents*,
	// not suppressed ticks.
	MechopsStormSuppressedTotal *prometheus.CounterVec

	// MechopsRuleEvalErrorsTotal counts evaluation rounds that failed for one
	// rule (bad template, Prom query error, unparsable resource_id). A rule
	// that keeps incrementing here is also excluded from recovery
	// (invariant #18), so a non-zero rate means "this rule's alerts are
	// frozen, not recovered".
	MechopsRuleEvalErrorsTotal *prometheus.CounterVec

	// MechopsCollectRoundOverrunTotal counts collection rounds that overran
	// their interval (D-1). Label: protocol (8-value closed set) — bounded and
	// free, because the round scan must load the profile anyway to learn the
	// interval. edge_id would be unbounded (fleet size); resource_type would
	// need a second lookup per target.
	MechopsCollectRoundOverrunTotal *prometheus.CounterVec

	// D-4 credential chain. All four are label-light: phase is a closed 2-value
	// set, the rest are label-free, so a 250-target dispatch adds no cardinality.
	MechopsCredentialWriteCallsTotal *prometheus.CounterVec // {phase}
	MechopsCredentialTargetsTotal    prometheus.Counter
	MechopsCredentialApplyTotal      prometheus.Counter
	MechopsCredentialFailedTotal     prometheus.Counter
	// MechopsStatusHistoryPrunedTotal is the #67 retention counter.
	MechopsStatusHistoryPrunedTotal prometheus.Counter
)

// PromMetricWriter is the production MetricWriterPort: it forwards to the
// package counters registered by RegisterMetrics. Kept in the domain (not in
// cmd) so a binary that forgets to wire an adapter still has *some* writer.
type PromMetricWriter struct{}

// IncCollectRoundOverrun increments the overrun counter.
func (PromMetricWriter) IncCollectRoundOverrun(protocol string) { IncCollectRoundOverrun(protocol) }

// RegisterMetrics wires the mechops evaluator metrics into reg. It is
// idempotent: an already-registered collector (second call, test harness
// reusing a registry) is reused instead of panicking.
func RegisterMetrics(reg *prometheus.Registry, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	var registerer prometheus.Registerer = reg
	if registerer == nil {
		log.Warn("mechops: nil prometheus registry; falling back to the default registerer")
		registerer = prometheus.DefaultRegisterer
	}
	MechopsStormSuppressedTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_storm_suppressed_total",
			Help: "Dedupe keys the mechops storm shaper suppressed, labelled by rule_key (each key counted once per window).",
		},
		[]string{"rule_key"},
	), log)
	MechopsRuleEvalErrorsTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_rule_eval_errors_total",
			Help: "Mechops rule evaluation failures, labelled by rule_key. A non-zero rate means the rule's alerts are frozen (invariant #18 excludes it from recovery).",
		},
		[]string{"rule_key"},
	), log)
	MechopsCollectRoundOverrunTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_collect_round_overrun_total",
			Help: "Collection rounds that overran their configured interval, labelled by protocol (bounded 8-value set).",
		},
		[]string{"protocol"},
	), log)
	MechopsCredentialWriteCallsTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_credential_write_calls_total",
			Help: "Credential tunnel calls to the Edge, labelled by phase (configure|apply).",
		},
		[]string{"phase"},
	), log)
	MechopsCredentialTargetsTotal = registerCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_credential_targets_total",
		Help: "Collection targets that carry a credential slot in a dispatch.",
	}), log)
	MechopsCredentialApplyTotal = registerCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_credential_apply_total",
		Help: "Credential slots the Edge accepted (write_mechops_secrets applied).",
	}), log)
	MechopsCredentialFailedTotal = registerCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_credential_failed_total",
		Help: "Credential slots that failed to resolve or stage.",
	}), log)
	MechopsStatusHistoryPrunedTotal = registerCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_status_history_pruned_total",
		Help: "mechops_status_history rows removed by the retention cleanup.",
	}), log)
}

// registerCounter registers a scalar counter, reusing a live collector of the
// same name (boot-order safety, same rule as registerCounterVec).
func registerCounter(registerer prometheus.Registerer, counter prometheus.Counter, log *slog.Logger) prometheus.Counter {
	if err := registerer.Register(counter); err != nil {
		var already prometheus.AlreadyRegisteredError
		if errors.As(err, &already) {
			if existing, ok := already.ExistingCollector.(prometheus.Counter); ok {
				return existing
			}
		}
		log.Warn("mechops: register metric failed", slog.Any("err", err))
	}
	return counter
}

// registerCounterVec registers vec, reusing the live collector when this
// registry already carries one with the same name (double registration is a
// boot-order accident, not a fatal condition).
func registerCounterVec(registerer prometheus.Registerer, vec *prometheus.CounterVec, log *slog.Logger) *prometheus.CounterVec {
	if err := registerer.Register(vec); err != nil {
		var already prometheus.AlreadyRegisteredError
		if errors.As(err, &already) {
			if existing, ok := already.ExistingCollector.(*prometheus.CounterVec); ok {
				return existing
			}
		}
		log.Warn("mechops: register metric failed", slog.Any("err", err))
	}
	return vec
}

// IncStormSuppressed records one storm-suppressed dedupe key.
func IncStormSuppressed(ruleKey string) {
	if MechopsStormSuppressedTotal == nil {
		return
	}
	MechopsStormSuppressedTotal.WithLabelValues(ruleKey).Inc()
}

// IncCredentialWriteCall records one credential tunnel call.
func (w PromMetricWriter) IncCredentialWriteCall(phase string) { IncCredentialWriteCall(phase) }

// IncCredentialTargets records targets carrying a credential slot.
func (w PromMetricWriter) IncCredentialTargets(n int) { IncCredentialTargets(n) }

// IncCredentialApplied records slots the Edge accepted.
func (w PromMetricWriter) IncCredentialApplied(n int) { IncCredentialApplied(n) }

// IncCredentialFailed records one credential failure.
func (w PromMetricWriter) IncCredentialFailed() { IncCredentialFailed() }

// IncHistoryPruned records n pruned status-history rows.
func (w PromMetricWriter) IncHistoryPruned(n int64) { IncHistoryPruned(n) }

// IncHistoryPruned records n pruned status-history rows (#67).
func IncHistoryPruned(n int64) {
	if MechopsStatusHistoryPrunedTotal == nil || n <= 0 {
		return
	}
	MechopsStatusHistoryPrunedTotal.Add(float64(n))
}

// IncCredentialWriteCall records one credential tunnel call by phase.
func IncCredentialWriteCall(phase string) {
	if MechopsCredentialWriteCallsTotal == nil {
		return
	}
	MechopsCredentialWriteCallsTotal.WithLabelValues(phase).Inc()
}

// IncCredentialTargets records n targets carrying a credential slot.
func IncCredentialTargets(n int) {
	if MechopsCredentialTargetsTotal == nil || n <= 0 {
		return
	}
	MechopsCredentialTargetsTotal.Add(float64(n))
}

// IncCredentialApplied records n credentials accepted by the Edge.
func IncCredentialApplied(n int) {
	if MechopsCredentialApplyTotal == nil || n <= 0 {
		return
	}
	MechopsCredentialApplyTotal.Add(float64(n))
}

// IncCredentialFailed records one credential failure.
func IncCredentialFailed() {
	if MechopsCredentialFailedTotal == nil {
		return
	}
	MechopsCredentialFailedTotal.Inc()
}

// IncCollectRoundOverrun records one overrun collection round for a protocol.
func IncCollectRoundOverrun(protocol string) {
	if MechopsCollectRoundOverrunTotal == nil {
		return
	}
	MechopsCollectRoundOverrunTotal.WithLabelValues(protocol).Inc()
}

// IncRuleEvalError records one failed rule evaluation round.
func IncRuleEvalError(ruleKey string) {
	if MechopsRuleEvalErrorsTotal == nil {
		return
	}
	MechopsRuleEvalErrorsTotal.WithLabelValues(ruleKey).Inc()
}
