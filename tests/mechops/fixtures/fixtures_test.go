package fixtures

import (
	"context"
	"testing"
	"time"

	edgeplugin "github.com/ongridio/ongrid/internal/edgeagent/plugins/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// The tests in this file verify the fixture library itself (counts, dom
// mapping, fake devices). They are NOT SRS 8.1 assertions — those live in
// tests/mechops/acceptance.

func TestCatalogMatchesFrozenContract(t *testing.T) {
	if len(ResourceTypeNames) != 13 {
		t.Fatalf("resource types = %d, want 13 (PRD 3.1)", len(ResourceTypeNames))
	}
	// T-51: 44 keys (28 HLD + 4 S0 + 2 S1 + 2 T-34/T-36 + 8 T-51).
	if len(ObjActs) != 44 {
		t.Fatalf("obj:act = %d, want 44 (T-51 的 44 键闭集)", len(ObjActs))
	}
	if len(Levels) != 4 {
		t.Fatalf("levels = %d, want 4", len(Levels))
	}
	seen := map[string]bool{}
	for _, a := range ObjActs {
		if seen[a] {
			t.Fatalf("duplicate obj:act %q", a)
		}
		seen[a] = true
	}
	if !seen["mechops:status:export"] {
		t.Fatal("mechops:status:export missing (v0.9 D-4 added it)")
	}
	// Every resource type must have a subtype list, a protocol and a primary
	// metric, otherwise a generated collect target would be malformed.
	for _, name := range ResourceTypeNames {
		if len(SubtypesByType[name]) == 0 {
			t.Errorf("%s has no subtypes", name)
		}
		if ProtocolByType[name] == "" {
			t.Errorf("%s has no protocol", name)
		}
		if PrimaryMetricByType[name] == "" {
			t.Errorf("%s has no primary metric", name)
		}
	}
}

func TestGenerateCoversNineTypesAndBothDomains(t *testing.T) {
	ds := Generate(DefaultOptions())

	if got := ds.TypeCoverage(); len(got) != 9 {
		t.Fatalf("type coverage = %v (%d), want all 9", got, len(got))
	}
	if len(ds.ResourcesIn(DomA)) != 6 || len(ds.ResourcesIn(DomB)) != 3 {
		t.Fatalf("dom split = %d/%d, want 6/3",
			len(ds.ResourcesIn(DomA)), len(ds.ResourcesIn(DomB)))
	}
	if len(ds.IncidentsIn(DomA)) != 2 || len(ds.IncidentsIn(DomB)) != 1 {
		t.Fatalf("incident split = %d/%d, want 2/1",
			len(ds.IncidentsIn(DomA)), len(ds.IncidentsIn(DomB)))
	}
	// The dom of every incident must agree with the dom of its resource: that
	// is the mapping #33/#55 assert against.
	for _, inc := range ds.Incidents {
		if inc.Dom != inc.Resource.Dom {
			t.Fatalf("incident %s dom %s != resource dom %s", inc.DedupeKey, inc.Dom, inc.Resource.Dom)
		}
		if inc.DedupeKey == "" {
			t.Fatal("incident without dedupe key")
		}
	}
}

func TestSectionABPresetMatchesSRS55(t *testing.T) {
	ds := Generate(SectionABOptions())
	if len(ds.ResourcesIn(DomA)) != 5 || len(ds.ResourcesIn(DomB)) != 3 {
		t.Fatalf("#55 resources = %d/%d, want 5/3",
			len(ds.ResourcesIn(DomA)), len(ds.ResourcesIn(DomB)))
	}
	if len(ds.IncidentsIn(DomA)) != 2 || len(ds.IncidentsIn(DomB)) != 1 {
		t.Fatalf("#55 incidents = %d/%d, want 2/1",
			len(ds.IncidentsIn(DomA)), len(ds.IncidentsIn(DomB)))
	}
	if got := ds.ResourcesIn(DomA)[0].SectionCode; got != SectionA {
		t.Fatalf("section A = %q, want %q", got, SectionA)
	}
	if got := ds.ResourcesIn(DomB)[0].SectionCode; got != SectionB {
		t.Fatalf("section B = %q, want %q", got, SectionB)
	}
}

func TestWithDevicesSplitsFiveToThree(t *testing.T) {
	o := Options{}.WithDevices(8)
	if o.DevicesA != 5 || o.DevicesB != 3 {
		t.Fatalf("8 devices → %d/%d, want 5/3", o.DevicesA, o.DevicesB)
	}
	o = Options{}.WithDevices(73000)
	if o.Devices() != 73000 {
		t.Fatalf("73000 devices → %d", o.Devices())
	}
}

func TestStatusSummaryMatchesGeneratedStatuses(t *testing.T) {
	ds := Generate(DefaultOptions())
	sums := map[string]int{}
	for _, s := range ds.StatusSummary {
		sums[s.SectionCode] += s.ResourceCount
	}
	for _, dom := range ds.Domains {
		want := len(ds.ResourcesIn(dom.Dom))
		if sums[dom.SectionCode] != want {
			t.Fatalf("summary total for %s = %d, want %d", dom.SectionCode, sums[dom.SectionCode], want)
		}
	}
	if len(ds.StatusCurrent) != len(ds.Resources) {
		t.Fatalf("status current rows = %d, want %d", len(ds.StatusCurrent), len(ds.Resources))
	}
	if len(ds.StatusHistory) != len(ds.Resources) {
		t.Fatalf("status history rows = %d, want %d", len(ds.StatusHistory), len(ds.Resources))
	}
}

func TestLedgerAndTargetsAreParameterised(t *testing.T) {
	// A collect target is one (profile, resource, edge) pair — uk_target forbids
	// a second binding — so the requested count is capped by the resource
	// population. 14 devices leaves room for 12 distinct targets.
	o := DefaultOptions().WithDevices(14)
	o.Rows = 37
	o.Targets = 12
	ds := Generate(o)
	if len(ds.LedgerRows) != 37 {
		t.Fatalf("ledger rows = %d, want 37", len(ds.LedgerRows))
	}
	for _, row := range ds.LedgerRows {
		if len(row) != len(LedgerHeaderColumns) {
			t.Fatalf("ledger row has %d columns, want %d", len(row), len(LedgerHeaderColumns))
		}
	}
	if len(ds.Resources) < 12 {
		t.Fatalf("devices = %d, want >= 12 resources", len(ds.Resources))
	}
	if len(ds.CollectTargets) != 12 {
		t.Fatalf("targets = %d, want 12", len(ds.CollectTargets))
	}
	if ds.TargetsOfEdge(o.EdgeID) != 12 {
		t.Fatalf("targets on edge %d = %d, want 12", o.EdgeID, ds.TargetsOfEdge(o.EdgeID))
	}
	for _, tc := range ds.CollectTargets {
		if tc.State == "" || tc.TargetKey == "" || tc.Endpoint == "" {
			t.Fatalf("incomplete target %+v", tc)
		}
	}

	// Over-requesting must not fabricate targets: the count saturates at the
	// number of distinct (profile, resource) pairs.
	over := DefaultOptions() // 9 devices
	over.Targets = 40
	overDS := Generate(over)
	if len(overDS.CollectTargets) > len(overDS.Resources) {
		t.Fatalf("over-requested targets = %d, want <= %d (one binding per resource)",
			len(overDS.CollectTargets), len(overDS.Resources))
	}
}

func TestFakeDeviceRegistryServesFourProtocolsAt20ms(t *testing.T) {
	reg := FakeDeviceRegistry()
	for _, p := range []string{
		edgeplugin.ProtocolONVIF, edgeplugin.ProtocolModbusTCP,
		edgeplugin.ProtocolSNMP, edgeplugin.ProtocolSerialDryContact,
	} {
		if _, ok := reg.Lookup("", p); !ok {
			t.Fatalf("no fake adapter for protocol %q", p)
		}
	}

	adapter, _ := reg.Lookup("", edgeplugin.ProtocolONVIF)
	target := edgeplugin.Target{
		ID: "t-1", ResourceType: "camera", Protocol: edgeplugin.ProtocolONVIF,
		TimeoutMS: 3000,
	}
	start := time.Now()
	samples, err := adapter.Collect(context.Background(), target)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if elapsed < FakeLatency {
		t.Fatalf("latency = %v, want >= %v (#50 固定 20ms)", elapsed, FakeLatency)
	}
	if len(samples) == 0 {
		t.Fatal("no samples returned")
	}
	if got := samples[0].Metric; got != "mechops_camera_online" {
		t.Fatalf("metric = %q, want mechops_camera_online", got)
	}
}

func TestFakeDeviceFailureModes(t *testing.T) {
	dev := NewFakeSNMP()
	ctx := context.Background()
	target := edgeplugin.Target{ID: "t-1", ResourceType: "network_device", TimeoutMS: 3000}

	dev.SetMode(target.ID, DeviceAuthFail)
	if _, err := dev.Collect(ctx, target); err == nil {
		t.Fatal("auth_fail mode must return an error")
	}
	if dev.LastError(target.ID) != "auth_failed" {
		t.Fatalf("last error = %q", dev.LastError(target.ID))
	}

	dev.SetMode(target.ID, DeviceTimeout)
	shortCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := dev.Collect(shortCtx, target); err == nil {
		t.Fatal("timeout mode must return an error")
	}
	if dev.Calls(target.ID) != 2 {
		t.Fatalf("calls = %d, want 2", dev.Calls(target.ID))
	}

	dev.SetMode(target.ID, DeviceJitter)
	values := map[float64]bool{}
	for i := 0; i < 4; i++ {
		samples, err := dev.Collect(ctx, target)
		if err != nil {
			t.Fatalf("jitter Collect: %v", err)
		}
		values[samples[0].Value] = true
	}
	if len(values) < 2 {
		t.Fatalf("jitter produced a constant value set %v", values)
	}
}

// TestLoadWritesCrossDomainProjection proves the fixture actually persists the
// incident→dom and resource→dom mapping the cross-domain assertions rely on.
// It reads mechops_alert_scope directly: #33 requires the expected set to be
// fixture-构造的, so the fixture must be able to state it independently.
func TestLoadWritesCrossDomainProjection(t *testing.T) {
	db, ds := SeededDBWith(t, SectionABOptions())

	var scopes []*mechops.AlertScope
	if err := db.Where("dom = ?", DomA).Order("incident_id asc").Find(&scopes).Error; err != nil {
		t.Fatalf("load scopes: %v", err)
	}
	wantA := ds.IncidentsIn(DomA)
	if len(scopes) != len(wantA) {
		t.Fatalf("dom A scopes = %d, want %d", len(scopes), len(wantA))
	}
	for i, sc := range scopes {
		if sc.IncidentID != wantA[i].ID {
			t.Fatalf("scope[%d] incident = %d, want %d", i, sc.IncidentID, wantA[i].ID)
		}
		if sc.PrimaryResourceID != wantA[i].PrimaryResourceID() {
			t.Fatalf("scope[%d] resource = %d, want %d", i, sc.PrimaryResourceID, wantA[i].PrimaryResourceID())
		}
	}

	var leaked int64
	if err := db.Model(&mechops.Resource{}).Where("resource_code LIKE ?", "%"+SectionB+"%").Count(&leaked).Error; err != nil {
		t.Fatalf("count B resources: %v", err)
	}
	if leaked != int64(len(ds.ResourcesIn(DomB))) {
		t.Fatalf("B resources = %d, want %d", leaked, len(ds.ResourcesIn(DomB)))
	}

	// The unprojected side must be empty: no incident of dom B may leak into
	// dom A's projection.
	var domACount int64
	db.Model(&mechops.AlertScope{}).Where("dom = ?", DomA).Count(&domACount)
	if domACount != 2 {
		t.Fatalf("dom A scope rows = %d, want 2 (#55)", domACount)
	}

	var orders int64
	db.Model(&mechops.WorkOrder{}).Count(&orders)
	if orders != int64(len(ds.WorkOrders)) {
		t.Fatalf("work orders = %d, want %d", orders, len(ds.WorkOrders))
	}
}
