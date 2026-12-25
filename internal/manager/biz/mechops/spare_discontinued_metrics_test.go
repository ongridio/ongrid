package mechops

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

type fakeSpareDiscontinuedSource struct {
	series []SpareDiscontinuedSeries
	err    error
	calls  int
}

func (f *fakeSpareDiscontinuedSource) SpareDiscontinuedSeries(_ context.Context) ([]SpareDiscontinuedSeries, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.series, nil
}

func gatherMetricFamily(t *testing.T, reg *prometheus.Registry, name string) *dto.MetricFamily {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() == name {
			return fam
		}
	}
	return nil
}

func TestSpareDiscontinuedCollectorEmitsLabelsAndValue(t *testing.T) {
	src := &fakeSpareDiscontinuedSource{series: []SpareDiscontinuedSeries{{
		ResourceID:   101,
		ResourceType: "camera",
		SiteCode:     "SITE-01",
		SectionCode:  "SEC-01",
		PartID:       7,
		PartCode:     "SP-0007",
	}}}
	reg := prometheus.NewRegistry()
	RegisterSpareDiscontinuedCollector(reg, src, testLogger())

	fam := gatherMetricFamily(t, reg, spareDiscontinuedMetricName)
	if fam == nil {
		t.Fatalf("metric family %q not exposed", spareDiscontinuedMetricName)
	}
	if got := fam.GetHelp(); got != spareDiscontinuedMetricHelp {
		t.Fatalf("help = %q, want %q", got, spareDiscontinuedMetricHelp)
	}
	if len(fam.GetMetric()) != 1 {
		t.Fatalf("metrics = %d, want 1", len(fam.GetMetric()))
	}
	m := fam.GetMetric()[0]
	if m.GetGauge().GetValue() != 1 {
		t.Fatalf("value = %v, want 1", m.GetGauge().GetValue())
	}
	labels := map[string]string{}
	for _, lp := range m.GetLabel() {
		labels[lp.GetName()] = lp.GetValue()
	}
	want := map[string]string{
		"resource_id":   "101",
		"resource_type": "camera",
		"site_code":     "SITE-01",
		"section_code":  "SEC-01",
		"part_id":       "7",
		"part_code":     "SP-0007",
		"part_status":   "discontinued",
	}
	for k, v := range want {
		if labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, labels[k], v)
		}
	}
	if len(labels) != len(want) {
		t.Errorf("labels = %v, want exactly %d labels", labels, len(want))
	}
}

func TestSpareDiscontinuedCollectorSourceErrorEmitsNothing(t *testing.T) {
	src := &fakeSpareDiscontinuedSource{err: errors.New("db down")}
	reg := prometheus.NewRegistry()
	RegisterSpareDiscontinuedCollector(reg, src, testLogger())

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() == spareDiscontinuedMetricName {
			t.Fatalf("error source must emit no series, got %d", len(fam.GetMetric()))
		}
	}
	if src.calls != 1 {
		t.Fatalf("source calls = %d, want 1", src.calls)
	}
}

func TestSpareDiscontinuedCollectorRepeatedRegistrationDoesNotPanic(t *testing.T) {
	src := &fakeSpareDiscontinuedSource{series: []SpareDiscontinuedSeries{{
		ResourceID: 1, ResourceType: "camera", PartID: 2, PartCode: "SP-2",
	}}}
	reg := prometheus.NewRegistry()
	RegisterSpareDiscontinuedCollector(reg, src, testLogger())
	// 第二次注册同一 registry：不 panic，也不该把同名同标签再注册一遍。
	RegisterSpareDiscontinuedCollector(reg, src, testLogger())

	fam := gatherMetricFamily(t, reg, spareDiscontinuedMetricName)
	if fam == nil || len(fam.GetMetric()) != 1 {
		t.Fatalf("family after repeated registration = %+v, want 1 series", fam)
	}
}

func TestSpareDiscontinuedCollectorNilSafe(t *testing.T) {
	// nil registry / nil source / nil logger 都不应 panic。
	RegisterSpareDiscontinuedCollector(nil, &fakeSpareDiscontinuedSource{}, nil)
	reg := prometheus.NewRegistry()
	RegisterSpareDiscontinuedCollector(reg, nil, nil)
	RegisterSpareDiscontinuedCollector(reg, &fakeSpareDiscontinuedSource{}, nil)

	fam := gatherMetricFamily(t, reg, spareDiscontinuedMetricName)
	if fam != nil && len(fam.GetMetric()) != 0 {
		t.Fatalf("empty source emitted %d series", len(fam.GetMetric()))
	}
}

func TestSpareDiscontinuedCollectorTruncatesAtLimit(t *testing.T) {
	series := make([]SpareDiscontinuedSeries, 0, spareDiscontinuedMaxSeries+3)
	for i := 1; i <= spareDiscontinuedMaxSeries+3; i++ {
		series = append(series, SpareDiscontinuedSeries{
			ResourceID: uint64(i), ResourceType: "camera", PartID: 9, PartCode: "SP-9",
		})
	}
	reg := prometheus.NewRegistry()
	RegisterSpareDiscontinuedCollector(reg, &fakeSpareDiscontinuedSource{series: series}, testLogger())

	fam := gatherMetricFamily(t, reg, spareDiscontinuedMetricName)
	if fam == nil {
		t.Fatal("metric family missing")
	}
	if got := len(fam.GetMetric()); got != spareDiscontinuedMaxSeries {
		t.Fatalf("series = %d, want truncated to %d", got, spareDiscontinuedMaxSeries)
	}
}
