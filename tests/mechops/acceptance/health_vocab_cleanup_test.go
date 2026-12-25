package acceptance

// Health-vocabulary guard (D-15 follow-up) and retention batch policy (#67).

import (
	"context"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// closedZeroMeansUnhealthy / closedNonZeroMeansAlarm mirror SRS 3.10.2. They are
// spelled out here on purpose: this test is the guard that the *seeded metric
// dictionary* and the domain's canonical matcher agree, so the expected values
// must come from the spec, not from the implementation.
var (
	closedZeroMeansUnhealthy = map[string]bool{
		"online": true, "up": true, "reachable": true,
		"comm_status": true, "plc_online": true, "health_status": true,
	}
	closedNonZeroMeansAlarm = map[string]bool{
		"fire_alarm": true, "water_leak": true, "smoke": true, "ups_bypass": true,
	}
)

// TestSeededMetricShortNamesResolveToCanonical drives every metric row the
// catalog seeds through IngestSamples and asserts the domain recognises it.
//
// D-15 regression: `metricShortName` used to cut at the first underscore, so
// business_app / tunnel_device / network_device / datacenter_env metrics never
// matched. Reading the rows from mechops_metric_defs (instead of a hand-written
// list) means a future metric addition is covered automatically.
func TestSeededMetricShortNamesResolveToCanonical(t *testing.T) {
	h := newHarness(t)
	res := h.DS.ResourcesIn(fixtures.DomA)[0]

	type metricRow struct {
		ResourceType string
		MetricName   string
		SourceField  string
	}
	var rows []metricRow
	if err := h.DB.Raw(`SELECT resource_type, metric_name, source_field
		FROM mechops_metric_defs WHERE delete_marker = 0`).Scan(&rows).Error; err != nil {
		t.Fatalf("read metric defs: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("no seeded metric defs (migrate did not seed the catalog)")
	}

	var healthChecked, otherChecked int
	for _, row := range rows {
		switch {
		case closedZeroMeansUnhealthy[row.SourceField]:
			healthChecked++
		case closedNonZeroMeansAlarm[row.SourceField]:
			healthChecked++
		default:
			otherChecked++
			continue
		}
		// Fresh baseline for each sample: an "unhealthy" from a previous row
		// would mask a miss.
		h.resetStatus(res.ID)
		if err := h.Domain.ApplySample(context.Background(), res.ID,
			mechops.HealthHealthy, mechops.AvailabilityAvailable, "baseline"); err != nil {
			t.Fatalf("baseline sample: %v", err)
		}
		trigger := 0.0
		if closedNonZeroMeansAlarm[row.SourceField] {
			trigger = 1
		}
		h.Domain.IngestSamples(context.Background(), []bizmechops.SampleEvent{{
			Name: row.MetricName,
			Labels: map[string]string{
				"resource_id": uitoa(res.ID), "resource_type": row.ResourceType,
				"site_code": res.SiteCode, "section_code": res.SectionCode,
			},
			Value: trigger, Ts: time.Now(),
		}})
		if got := h.statusOf(res.ID).Health; got != mechops.HealthUnhealthy {
			t.Errorf("%s (%s: %s=%v) → health %q, want unhealthy — 短名未命中规范名",
				row.MetricName, row.ResourceType, row.SourceField, trigger, got)
		}
	}
	if healthChecked < 6 {
		t.Fatalf("only %d closed-vocabulary metrics exercised, want >= 6", healthChecked)
	}
	t.Logf("closed-vocabulary metrics checked: %d (non-health metrics skipped: %d)", healthChecked, otherChecked)

	// A vendor-prefixed metric must resolve to its canonical tail (the #60 shape).
	h.resetStatus(res.ID)
	if err := h.Domain.ApplySample(context.Background(), res.ID,
		mechops.HealthHealthy, mechops.AvailabilityAvailable, "baseline"); err != nil {
		t.Fatalf("baseline sample: %v", err)
	}
	h.Domain.IngestSamples(context.Background(), []bizmechops.SampleEvent{{
		Name: "mechops_business_app_kiosk_health_status",
		Labels: map[string]string{
			"resource_id": uitoa(res.ID), "resource_type": "business_app",
			"site_code": res.SiteCode, "section_code": res.SectionCode,
		},
		Value: 0, Ts: time.Now(),
	}})
	if got := h.statusOf(res.ID).Health; got != mechops.HealthUnhealthy {
		t.Fatalf("vendor-prefixed health metric → health %q, want unhealthy", got)
	}
}

// TestCleanupOnceReportsBatchPolicy covers #67: the exported one-shot pass
// reports per-batch sizes, never exceeds the 5000-row contract, and prunes only
// rows outside the retention window.
func TestCleanupOnceReportsBatchPolicy(t *testing.T) {
	// Retention must be short enough to have "outside the window" rows: the
	// default config is 90 days, and New() clamps 0 → 90.
	h := newHarnessWithConfig(t, fixtures.SectionABOptions(), bizmechops.Config{
		Enabled: true, SeedCatalogs: true, HistoryRetentionDays: 1,
	})
	ctx := context.Background()
	res := h.DS.ResourcesIn(fixtures.DomA)[0]

	// 120 rows inside the 1-day window, 60 rows outside it.
	now := time.Now()
	mk := func(observed time.Time) *mechops.StatusHistory {
		return &mechops.StatusHistory{
			ResourceID: res.ID, FromStatus: "unknown", ToStatus: "online",
			Reachability: "reachable", Health: "healthy", Availability: "available",
			ReasonCode: "fx", Source: "edge_sample", SampleJSON: "{}", ObservedAt: observed,
		}
	}
	keep := make([]*mechops.StatusHistory, 0, 120)
	drop := make([]*mechops.StatusHistory, 0, 60)
	for i := 0; i < 120; i++ {
		keep = append(keep, mk(now.Add(-time.Duration(i)*time.Minute)))
	}
	for i := 0; i < 60; i++ {
		drop = append(drop, mk(now.AddDate(0, 0, -3)))
	}
	if err := h.DB.Create(keep).Error; err != nil {
		t.Fatalf("seed keep rows: %v", err)
	}
	if err := h.DB.Create(drop).Error; err != nil {
		t.Fatalf("seed drop rows: %v", err)
	}

	var before int64
	if err := h.DB.Model(&mechops.StatusHistory{}).Count(&before).Error; err != nil {
		t.Fatalf("count before: %v", err)
	}

	writer := &recordingMetricWriter{}
	h.Domain.SetMetricWriter(writer)
	res1, err := h.Domain.CleanupOnce(ctx)
	if err != nil {
		t.Fatalf("CleanupOnce: %v", err)
	}
	if res1.PrunedHistory < 60 {
		t.Fatalf("pruned history = %d, want >= 60 (rows outside retention)", res1.PrunedHistory)
	}
	if len(res1.PerBatch) == 0 {
		t.Fatal("PerBatch is empty — batch sizes are not observable")
	}
	for i, n := range res1.PerBatch {
		if n > 5000 {
			t.Fatalf("batch %d pruned %d rows, want <= 5000 (SRS 8.1 #67)", i, n)
		}
	}
	if res1.Batches != len(res1.PerBatch) {
		t.Fatalf("Batches = %d, want len(PerBatch) = %d", res1.Batches, len(res1.PerBatch))
	}
	var after int64
	if err := h.DB.Model(&mechops.StatusHistory{}).Count(&after).Error; err != nil {
		t.Fatalf("count after: %v", err)
	}
	if after < 120 {
		t.Fatalf("rows after cleanup = %d, want >= 120 (inside the retention window must survive)", after)
	}
	if writer.historyPruned != res1.PrunedHistory {
		t.Fatalf("metric total = %d, want %d (one cleanup metric must track the pruned rows)",
			writer.historyPruned, res1.PrunedHistory)
	}
}
