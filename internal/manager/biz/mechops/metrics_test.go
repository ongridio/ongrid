package mechops

import (
	"io"
	"log/slog"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// TestRegisterMetricsIsIdempotent pins the boot-order contract: registering
// twice on the same registry must reuse the live collectors instead of
// panicking on duplicate registration.
func TestRegisterMetricsIsIdempotent(t *testing.T) {
	reg := prometheus.NewRegistry()
	RegisterMetrics(reg, testLogger())
	first := MechopsStormSuppressedTotal
	if first == nil {
		t.Fatal("storm counter not registered")
	}
	RegisterMetrics(reg, testLogger())
	if MechopsStormSuppressedTotal != first {
		t.Fatal("second RegisterMetrics replaced the live collector")
	}
}

// TestMetricHelpersCountByRule checks the two #62 counters are observable and
// label-bounded by rule_key.
func TestMetricHelpersCountByRule(t *testing.T) {
	reg := prometheus.NewRegistry()
	RegisterMetrics(reg, testLogger())

	IncStormSuppressed("mechops_server_unreachable")
	IncStormSuppressed("mechops_server_unreachable")
	IncStormSuppressed("mechops_camera_offline")
	IncRuleEvalError("mechops_database_down")

	if got := testutil.ToFloat64(MechopsStormSuppressedTotal.WithLabelValues("mechops_server_unreachable")); got != 2 {
		t.Fatalf("storm counter for server_unreachable = %v, want 2", got)
	}
	if got := testutil.ToFloat64(MechopsStormSuppressedTotal.WithLabelValues("mechops_camera_offline")); got != 1 {
		t.Fatalf("storm counter for camera_offline = %v, want 1", got)
	}
	if got := testutil.ToFloat64(MechopsRuleEvalErrorsTotal.WithLabelValues("mechops_database_down")); got != 1 {
		t.Fatalf("eval error counter = %v, want 1", got)
	}

	// The metric families must exist under the agreed names.
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	names := map[string]bool{}
	for _, f := range families {
		names[f.GetName()] = true
	}
	for _, want := range []string{"mechops_storm_suppressed_total", "mechops_rule_eval_errors_total"} {
		if !names[want] {
			t.Fatalf("metric %q not exposed (got %v)", want, names)
		}
	}
}

// TestNilMetricHelpersAreNoOps keeps the pre-boot path safe: helpers must not
// panic when the registry was never wired (unit tests, lightweight processes).
func TestNilMetricHelpersAreNoOps(t *testing.T) {
	savedStorm, savedErr := MechopsStormSuppressedTotal, MechopsRuleEvalErrorsTotal
	MechopsStormSuppressedTotal, MechopsRuleEvalErrorsTotal = nil, nil
	defer func() {
		MechopsStormSuppressedTotal, MechopsRuleEvalErrorsTotal = savedStorm, savedErr
	}()

	IncStormSuppressed("mechops_x")
	IncRuleEvalError("mechops_x")
}
