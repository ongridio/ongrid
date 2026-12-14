package store

import (
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestSeededTypesAreThePrdThirteen is FR-101's "13 类内置类型" acceptance:
// every one of them must be creatable and must be able to bind at least one
// benchmark protocol, otherwise an asset of that type could never be collected.
func TestSeededTypesAreThePrdThirteen(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var rows []*mechops.ResourceType
	if err := db.Where("delete_marker = 0").Find(&rows).Error; err != nil {
		t.Fatalf("load types: %v", err)
	}
	want := []string{
		"server", "database", "middleware", "business_app", "camera", "vms",
		"tunnel_device", "network_device", "datacenter_env",
		"lane_device", "gantry_device", "power_device", "service_area_device",
	}
	got := map[string]*mechops.ResourceType{}
	for _, r := range rows {
		got[r.Name] = r
	}
	for _, name := range want {
		r, ok := got[name]
		if !ok {
			t.Errorf("built-in type %q is missing", name)
			continue
		}
		if !r.Builtin || !r.Enabled {
			t.Errorf("type %q: builtin=%v enabled=%v, want both true", name, r.Builtin, r.Enabled)
		}
		if len(mechops.AllowedProtocols(name)) == 0 {
			t.Errorf("type %q binds no protocol; ProtocolAllowed would reject every collection profile", name)
		}
		if r.SpecSchemaJSON == "" || r.SpecSchemaJSON == "{}" {
			t.Errorf("type %q has no props schema", name)
		}
		if r.SubtypeDefsJSON == "" || r.SubtypeDefsJSON == "[]" {
			t.Errorf("type %q declares no subtype", name)
		}
	}
	if len(rows) != len(want) {
		t.Errorf("seeded types = %d, want %d", len(rows), len(want))
	}
}

// TestNewTypesAcceptTheirProtocols pins the S0 protocol map: the 4 highway
// types must accept the protocol their adapters speak, and must reject one they
// cannot.
func TestNewTypesAcceptTheirProtocols(t *testing.T) {
	t.Parallel()
	cases := []struct {
		resourceType string
		allowed      string
		rejected     string
	}{
		{"lane_device", mechops.ProtocolModbusTCP, mechops.ProtocolONVIF},
		{"gantry_device", mechops.ProtocolSNMP, mechops.ProtocolONVIF},
		{"power_device", mechops.ProtocolModbusTCP, mechops.ProtocolONVIF},
		{"service_area_device", mechops.ProtocolHTTPProbe, mechops.ProtocolONVIF},
	}
	for _, c := range cases {
		if !mechops.ProtocolAllowed(c.resourceType, c.allowed) {
			t.Errorf("%s should accept %s", c.resourceType, c.allowed)
		}
		if mechops.ProtocolAllowed(c.resourceType, c.rejected) {
			t.Errorf("%s should not accept %s", c.resourceType, c.rejected)
		}
	}
}
