package acceptance

import (
	"net/http"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// FR-802 — 路网态势 schematic (HLD 6.1 H 组 / Q-14 降级态)
// ---------------------------------------------------------------------------

// screenTopologyPayload is the subset of GET /views/screen this test pins.
// It is decoded into a local struct on purpose: the contract under test is the
// wire shape, not the Go service type.
type screenTopologyPayload struct {
	Topology []struct {
		SiteID      uint64 `json:"site_id"`
		SiteCode    string `json:"site_code"`
		SiteType    string `json:"site_type"`
		SectionCode string `json:"section_code"`
		RouteSeq    *int   `json:"route_seq"`
		Status      string `json:"status"`
		Total       int    `json:"total"`
		Online      int    `json:"online"`
		Degraded    int    `json:"degraded"`
		Offline     int    `json:"offline"`
		Unknown     int    `json:"unknown"`
		Maintenance int    `json:"maintenance"`
	} `json:"topology"`
	TopologyTotal int                `json:"topology_total"`
	KPI           map[string]float64 `json:"kpi"`
	Degraded      bool               `json:"degraded"`
}

// TestFR802_ScreenTopologyFollowsRouteSeq is FR-802 / Q-14.
//
// The 降级态 schematic must be a route line, not a resource-type histogram:
//   - every node is a site that carries resources, in the caller's domain;
//   - the order is route_seq (nulls last), so flipping two route_seq values
//     flips the two nodes — the ordering cannot be an accident of id or
//     sort_order;
//   - each node reports its own status buckets and a collapsed status word.
func TestFR802_ScreenTopologyFollowsRouteSeq(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	// The two sites of dom A that matter here: the 收费站 the fixture fills
	// with resources, and the 桩号 this test adds.
	station, okStation := h.DS.SiteByCode(fixtures.DomainA.StationSiteCode)
	if !okStation {
		t.Fatal("fixture 收费站 site missing")
	}

	// The fixture puts every resource of dom A on the 收费站 site, so the test
	// adds a 桩号 site and moves one resource onto it. That gives the schematic
	// two nodes whose order is decided by route_seq alone.
	stake := &mechops.Site{
		SiteCode: "STAKE-G3-K10", NameZh: "K10 桩号", SiteType: "stake",
		SectionCode: fixtures.SectionA, Dom: fixtures.DomA,
		PropsJSON: "{}", Enabled: true, SortOrder: 90,
	}
	if err := h.DB.Create(stake).Error; err != nil {
		t.Fatalf("create stake site: %v", err)
	}
	moved := h.DS.ResourcesIn(fixtures.DomA)[0]
	if err := h.DB.Model(&mechops.Resource{}).Where("id = ?", moved.ID).
		Updates(map[string]any{"site_id": stake.ID, "site_code": stake.SiteCode}).Error; err != nil {
		t.Fatalf("move resource %d onto the stake site: %v", moved.ID, err)
	}

	// The 收费站 sits at route_seq 10, the 桩号 node at 20: the station must
	// come first even though its id is larger and its sort_order is higher.
	setRouteSeq(t, h, station.ID, 10)
	setRouteSeq(t, h, stake.ID, 20)

	first := h.getScreenTopology(t)
	if len(first.Topology) < 2 {
		t.Fatalf("topology nodes = %d, want ≥2 (one per site carrying resources)", len(first.Topology))
	}
	if first.Topology[0].SiteCode != station.SiteCode {
		t.Fatalf("first node = %s, want %s (route_seq 10 must lead route_seq 20)",
			first.Topology[0].SiteCode, station.SiteCode)
	}
	if first.Topology[1].SiteCode != stake.SiteCode {
		t.Fatalf("second node = %s, want %s", first.Topology[1].SiteCode, stake.SiteCode)
	}
	if first.TopologyTotal < len(first.Topology) {
		t.Fatalf("topology_total = %d, want ≥ nodes (%d)", first.TopologyTotal, len(first.Topology))
	}

	// Flip the two route_seq values: the order must follow.
	setRouteSeq(t, h, station.ID, 30)
	setRouteSeq(t, h, stake.ID, 5)
	second := h.getScreenTopology(t)
	if second.Topology[0].SiteCode != stake.SiteCode {
		t.Fatalf("after flipping route_seq the first node = %s, want %s",
			second.Topology[0].SiteCode, stake.SiteCode)
	}

	// Bucket integrity: the node's counters sum to its total, and the
	// collapsed status is one of the six state-machine values.
	for _, node := range second.Topology {
		sum := node.Online + node.Degraded + node.Offline + node.Unknown + node.Maintenance
		if sum != node.Total {
			t.Fatalf("node %s buckets sum to %d, want total %d", node.SiteCode, sum, node.Total)
		}
		switch node.Status {
		case mechops.StatusOnline, mechops.StatusDegraded, mechops.StatusOffline,
			mechops.StatusUnknown, mechops.StatusMaintenance:
		default:
			t.Fatalf("node %s has status %q outside the six-state machine", node.SiteCode, node.Status)
		}
	}
}

// TestFR802_ScreenTopologyIsDomainScoped proves the schematic obeys FR-703:
// a section-A operator must never see a section-B site, even though the
// topology query is the only one that reads mechops_sites directly.
func TestFR802_ScreenTopologyIsDomainScoped(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	mine := h.getScreenTopology(t)
	if len(mine.Topology) == 0 {
		t.Fatal("section-A caller sees an empty topology")
	}
	for _, node := range mine.Topology {
		if node.SectionCode != fixtures.SectionA {
			t.Fatalf("node %s belongs to section %s, want %s (cross-domain leak)",
				node.SiteCode, node.SectionCode, fixtures.SectionA)
		}
	}

	other := h.do(http.MethodGet, "/v1/mechops/views/screen", nil, sectionB)
	if other.Status != http.StatusOK {
		t.Fatalf("section B status = %d (body %.200s)", other.Status, other.Body)
	}
	var payload screenTopologyPayload
	other.JSON(t, &payload)
	for _, node := range payload.Topology {
		if node.SectionCode != fixtures.SectionB {
			t.Fatalf("section-B caller saw node %s of section %s", node.SiteCode, node.SectionCode)
		}
	}
}

// getScreenTopology requests the screen as the section-A operator.
func (h *harness) getScreenTopology(t *testing.T) screenTopologyPayload {
	t.Helper()
	got := h.do(http.MethodGet, "/v1/mechops/views/screen", nil, sectionA)
	if got.Status != http.StatusOK {
		t.Fatalf("views/screen status = %d (body %.300s)", got.Status, got.Body)
	}
	var payload screenTopologyPayload
	got.JSON(t, &payload)
	return payload
}

// setRouteSeq writes one site's route_seq (the ledger exposes it through
// PATCH /sites, but the fixture ids are not part of the request path here).
func setRouteSeq(t *testing.T, h *harness, siteID uint64, seq int) {
	t.Helper()
	if err := h.DB.Model(&mechops.Site{}).Where("id = ?", siteID).
		Update("route_seq", seq).Error; err != nil {
		t.Fatalf("set route_seq of site %d: %v", siteID, err)
	}
}
