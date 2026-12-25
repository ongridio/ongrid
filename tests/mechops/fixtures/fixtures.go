package fixtures

import (
	"fmt"
	"math/rand"
	"strconv"
	"time"

	devicemodel "github.com/ongridio/ongrid/internal/manager/model/device"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// Options are the parameterisation knobs required by SRS 8.3
// (`--devices` / `--targets` / `--incidents` / `--rows`) plus the two
// identities the Edge-side assertions need (#37 unregistered edge, #53 换机).
//
// Device counts are split per domain instead of one total: assertions
// #33/#34/#35/#55 need an exact A/B composition ("A 段 5 台 / 2 条, B 段
// 3 台 / 1 条"), and a single total would force every test to re-derive the
// split. Use WithDevices for the single-knob form.
type Options struct {
	DevicesA int
	DevicesB int

	// Targets is the collect-target count bound to one edge. SRS caps it at
	// 250 per edge (FR-203 / assertion #50).
	Targets int

	IncidentsA int
	IncidentsB int

	// Rows is the ledger (台账) / CSV row count (FR-104 import & export).
	Rows int

	// EdgeID / DeviceID identify the reporting edge. DeviceID is what #53
	// switches to simulate "the same resource reported by another edge".
	EdgeID   uint64
	DeviceID uint64

	// RetryMax is written into every collect profile. #50 requires 0 so the
	// 250-camera cadence assertion is not distorted by retries.
	RetryMax int
	// IntervalSeconds is the collect interval written into profiles. #48a
	// drives the timer at 15s in CI.
	IntervalSeconds int
	// TimeoutMS is the per-round timeout; the fake devices answer in 20ms.
	TimeoutMS int

	// Now is the reference clock for every generated timestamp; zero means
	// time.Now(). Tests that need stable arithmetic set it explicitly.
	Now time.Time
	// Seed drives the (reproducible) jitter of statuses and ids.
	Seed int64

	// TypePlan overrides the resource type of the i-th generated resource
	// (cycled when shorter than the device count). Empty keeps the natural
	// round-robin over ResourceTypeNames, which covers all 9 types.
	//
	// It exists because SRS 8.1 #4 pins the fixture constant
	// FX_COUNT_RESOURCE[subtype=switch] = 3, which the round-robin cannot
	// produce (it yields one resource per type).
	TypePlan []string

	// DomAStationSiteCode / DomASectionSiteCode rename the dom A site rows so
	// an assertion can pin a fixture site code (#5 uses "S2").
	DomAStationSiteCode string
	DomASectionSiteCode string

	// Candidates seeds that many network_discovery_candidates rows for the
	// "发现候选 → 提升为资源" flow (FR-104 / #7).
	Candidates int

	// StatusPlan pins the status of the i-th generated resource (cycled when
	// shorter than the device count). Empty keeps the built-in statusCycle.
	// #16 needs an exact 6-status composition, so the plan is explicit rather
	// than derived from a cycle.
	StatusPlan []string

	// IncidentPlan replaces the generated incident set with an explicit one.
	// #58 needs a known composition (P1×2/P2×2/P3×2, A×4/B×2, open×4/ack×2,
	// three days of firing times), so the plan is scripted instead of cycled.
	IncidentPlan []IncidentSpec
}

// DefaultOptions returns a 9-device dataset: it is the smallest population
// that covers all 9 resource types, and its incident split (2 A / 1 B)
// already satisfies #33 ("B 域存在 1 条 open incident").
func DefaultOptions() Options {
	return Options{
		DevicesA:        6,
		DevicesB:        3,
		Targets:         4,
		IncidentsA:      2,
		IncidentsB:      1,
		Rows:            20,
		EdgeID:          1,
		DeviceID:        4101,
		RetryMax:        0,
		IntervalSeconds: 15,
		TimeoutMS:       3000,
		Seed:            20261205,
	}
}

// SectionABOptions returns the exact composition used by the single-section
// assertions #33 / #34 / #35 / #55: A 段 5 台资源 / 2 条 incident,
// B 段 3 台资源 / 1 条 incident.
func SectionABOptions() Options {
	o := DefaultOptions()
	o.DevicesA = 5
	o.DevicesB = 3
	o.IncidentsA = 2
	o.IncidentsB = 1
	return o
}

// WithDevices applies the single SRS `--devices N` knob, splitting 5:3.
func (o Options) WithDevices(n int) Options {
	if n < 0 {
		n = 0
	}
	o.DevicesA = (n*5 + 7) / 8
	o.DevicesB = n - o.DevicesA
	return o
}

// ResourceCRUDOptions pins the SRS 8.1 #4 fixture constants in one place:
// FX_COUNT_RESOURCE[all] = 10 resources in dom A, of which exactly 3 are
// network_device / subtype "switch". The test asserts against the named
// constants below, so a fixture change cannot silently move the expectation.
func ResourceCRUDOptions() Options {
	o := DefaultOptions()
	o.DevicesA = 10
	o.DevicesB = 0
	o.TypePlan = []string{
		"network_device", "network_device", "network_device",
		"server", "database", "middleware", "business_app", "camera", "vms", "tunnel_device",
	}
	o.Candidates = 1
	return o
}

// SiteTreeOptions pins SRS 8.1 #5: the dom A section site carries the fixture
// code "S2" and its subtree holds four resources (all on its toll-station
// child), so the subtree count and the sum over children both equal
// FX_SITE_RESOURCE_COUNT["S2"] = 4.
func SiteTreeOptions() Options {
	o := DefaultOptions()
	o.DevicesA = 4
	o.DevicesB = 0
	o.DomASectionSiteCode = "S2"
	o.TypePlan = []string{"camera", "server", "database", "middleware"}
	return o
}

// AvailabilityOptions pins SRS 8.1 #16: ten resources in dom A carrying the six
// states with an evenly divisible composition, so the availability rate is
// exact (no floating-point tolerance needed):
//
//	online 2 + degraded 1 + offline 1 → 3/4 = 75.00%
//	maintenance 2 + unknown 2 + retired 2 → excluded from the denominator
func AvailabilityOptions() Options {
	o := DefaultOptions()
	o.DevicesA = 10
	o.DevicesB = 0
	o.IncidentsA = 0
	o.IncidentsB = 0
	o.TypePlan = []string{"server"}
	o.StatusPlan = []string{
		"online", "online", "degraded", "offline",
		"maintenance", "maintenance", "unknown", "unknown", "retired", "retired",
	}
	return o
}

// IncidentSpec is one scripted incident (see Options.IncidentPlan).
type IncidentSpec struct {
	// Dom is fixtures.DomA / DomB.
	Dom string
	// ResourceType selects the resource the incident is keyed on.
	ResourceType string
	LevelCode    string
	// Status is the incident status ("open" / "acknowledged" / ...).
	Status string
	// FiredAgo is how long before Options.Now the incident first fired.
	FiredAgo time.Duration
	RuleKey  string
}

// ServerStatusOptions pins SRS 8.1 #56: three servers in the same section with
// one degraded / one online / one offline, so the three-condition filter
// (resource_type=server & status=degraded & section_code=G3) has exactly 1 hit.
func ServerStatusOptions() Options {
	o := DefaultOptions()
	o.DevicesA = 3
	o.DevicesB = 0
	o.IncidentsA = 0
	o.IncidentsB = 0
	o.TypePlan = []string{"server"}
	o.StatusPlan = []string{"degraded", "online", "offline"}
	return o
}

// FilterOptions pins SRS 8.1 #58's incident composition:
//
//	P1×2 / P2×2 / P3×2 ; A 段×4 / B 段×2 ; open×4 / acknowledged×2
//	firing times spread over three days (70h / 68h / 60h / 40h / 20h / 10h ago)
//
// Resources: A → server, database, camera, vms ; B → server, network_device.
func FilterOptions() Options {
	o := DefaultOptions()
	o.DevicesA = 4
	o.DevicesB = 2
	o.IncidentsA = 0
	o.IncidentsB = 0
	o.TypePlan = []string{"server", "database", "camera", "vms", "server", "network_device"}
	o.StatusPlan = []string{"online", "online", "online", "online", "online", "online"}
	o.IncidentPlan = []IncidentSpec{
		{Dom: DomA, ResourceType: "server", LevelCode: "P1", Status: "open", FiredAgo: 70 * time.Hour, RuleKey: "mechops_fx_a_server"},
		{Dom: DomA, ResourceType: "database", LevelCode: "P1", Status: "acknowledged", FiredAgo: 60 * time.Hour, RuleKey: "mechops_fx_a_db"},
		{Dom: DomA, ResourceType: "camera", LevelCode: "P2", Status: "open", FiredAgo: 68 * time.Hour, RuleKey: "mechops_fx_a_cam"},
		{Dom: DomA, ResourceType: "vms", LevelCode: "P2", Status: "open", FiredAgo: 20 * time.Hour, RuleKey: "mechops_fx_a_vms"},
		{Dom: DomB, ResourceType: "server", LevelCode: "P3", Status: "open", FiredAgo: 40 * time.Hour, RuleKey: "mechops_fx_b_server"},
		{Dom: DomB, ResourceType: "network_device", LevelCode: "P3", Status: "acknowledged", FiredAgo: 10 * time.Hour, RuleKey: "mechops_fx_b_net"},
	}
	return o
}

// FX_COUNT_RESOURCE is the fixture constant set referenced by SRS 8.1 #4.
var FX_COUNT_RESOURCE = map[string]int{
	"all":            10,
	"subtype=switch": 3,
}

// FX_SITE_RESOURCE_COUNT is the fixture constant referenced by SRS 8.1 #5.
var FX_SITE_RESOURCE_COUNT = map[string]int{
	"S2": 4,
}

// Devices is the total device count.
func (o Options) Devices() int { return o.DevicesA + o.DevicesB }

// Incidents is the total incident count.
func (o Options) Incidents() int { return o.IncidentsA + o.IncidentsB }

func (o Options) withDefaults() Options {
	def := DefaultOptions()
	if o.DevicesA == 0 && o.DevicesB == 0 {
		o.DevicesA, o.DevicesB = def.DevicesA, def.DevicesB
	}
	if o.Targets <= 0 {
		o.Targets = def.Targets
	}
	if o.IncidentsA == 0 && o.IncidentsB == 0 {
		o.IncidentsA, o.IncidentsB = def.IncidentsA, def.IncidentsB
	}
	if o.Rows <= 0 {
		o.Rows = def.Rows
	}
	if o.EdgeID == 0 {
		o.EdgeID = def.EdgeID
	}
	if o.DeviceID == 0 {
		o.DeviceID = def.DeviceID
	}
	if o.IntervalSeconds <= 0 {
		o.IntervalSeconds = def.IntervalSeconds
	}
	if o.TimeoutMS <= 0 {
		o.TimeoutMS = def.TimeoutMS
	}
	if o.Seed == 0 {
		o.Seed = def.Seed
	}
	if o.Now.IsZero() {
		o.Now = time.Now().UTC().Truncate(time.Second)
	}
	return o
}

// Incident is one fixture alert plus the domain mapping that #33 / #53 / #55
// assert against.
type Incident struct {
	ID          uint64
	DedupeKey   string
	RuleKey     string
	RuleName    string
	LevelCode   string
	Severity    string
	Dom         string
	SectionCode string
	SiteCode    string
	Resource    *mechops.Resource
	Status      string
	EventCount  int
	FiredAt     time.Time
}

// PrimaryResourceID is the resource id the incident is dedupe-keyed on.
func (i *Incident) PrimaryResourceID() uint64 {
	if i.Resource == nil {
		return 0
	}
	return i.Resource.ID
}

// Dataset is a fully materialised fixture set. Every field is constructed by
// Generate from the literal tables in this package, so it can be used as the
// source of expected values as well as the source of the rows written to the
// database.
type Dataset struct {
	Options  Options
	Domains  []Domain
	EdgeID   uint64
	DeviceID uint64

	ResourceTypes   []*mechops.ResourceType
	AlertLevels     []Level
	Sites           []*mechops.Site
	Resources       []*mechops.Resource
	CollectProfiles []*mechops.CollectProfile
	CollectTargets  []*mechops.CollectTarget

	StatusCurrent []*mechops.StatusCurrent
	StatusHistory []*mechops.StatusHistory
	StatusSummary []*mechops.StatusSummary

	Incidents       []*Incident
	WorkOrders      []*mechops.WorkOrder
	WorkOrderEvents []*mechops.WorkOrderEvent

	// Candidates are the network discovery rows seeded for the promote flow
	// (FR-104 / #7). They live in the device domain's table, not in mechops_*.
	Candidates []*devicemodel.NetworkDiscoveryCandidate

	// DomAStationID / DomASectionID are the ids of the dom A site tree, so an
	// import/create payload can bind a site without re-querying the DB.
	DomAStationID uint64
	DomASectionID uint64

	// LedgerHeader / LedgerRows are the 13-column 台账 rows of FR-104,
	// matching the fixed /resources/export column list (HLD 11.5).
	LedgerHeader []string
	LedgerRows   [][]string
	// ImportRows are valid POST /resources/import payload rows.
	ImportRows []*mechops.Resource
}

// LedgerHeaderColumns is the frozen 13-column export list (HLD 11.5).
var LedgerHeaderColumns = []string{
	"resource_code", "name", "resource_type", "subtype", "status", "site_code",
	"section_code", "dom", "ip", "vendor", "model", "serial_no", "created_at",
}

// statusCycle gives a deterministic status mix without any randomness: it
// keeps a majority online so availability ratios stay readable.
var statusCycle = []string{"online", "online", "degraded", "offline", "online", "unknown"}

// Generate materialises a Dataset from Options. It performs no I/O.
func Generate(opts Options) *Dataset {
	o := opts.withDefaults()
	d := &Dataset{
		Options:      o,
		Domains:      Domains(),
		EdgeID:       o.EdgeID,
		DeviceID:     o.DeviceID,
		AlertLevels:  append([]Level(nil), Levels...),
		LedgerHeader: append([]string(nil), LedgerHeaderColumns...),
	}

	for _, name := range ResourceTypeNames {
		d.ResourceTypes = append(d.ResourceTypes, &mechops.ResourceType{
			Name:           name,
			DisplayNameZh:  name,
			DisplayNameEn:  name,
			Category:       categoryOf(name),
			IconKey:        name,
			StatusSource:   "edge_sample",
			SpecSchemaJSON: `{"type":"object","properties":{}}`,
			SubtypeDefsJSON: func() string {
				b := "["
				for i, s := range SubtypesByType[name] {
					if i > 0 {
						b += ","
					}
					b += `"` + s + `"`
				}
				return b + "]"
			}(),
			Builtin: true,
			Enabled: true,
		})
	}

	d.buildSites()
	d.buildResources()
	d.buildCollect()
	d.buildStatus()
	d.buildIncidents()
	d.buildWorkOrders()
	d.buildLedger()
	d.buildCandidates()
	return d
}

func categoryOf(resourceType string) string {
	switch resourceType {
	case "server", "database", "middleware", "business_app", "network_device":
		return "it_infra"
	case "camera", "vms", "tunnel_device":
		return "field_device"
	default:
		return "facility"
	}
}

func (d *Dataset) buildSites() {
	var id uint64
	for _, dom := range d.Domains {
		stationCode := dom.StationSiteCode
		if dom.Dom == DomA && d.Options.DomAStationSiteCode != "" {
			stationCode = d.Options.DomAStationSiteCode
		}
		sectionCode := dom.SectionSiteCode
		if dom.Dom == DomA && d.Options.DomASectionSiteCode != "" {
			sectionCode = d.Options.DomASectionSiteCode
		}
		id++
		sectionID := id
		d.Sites = append(d.Sites, &mechops.Site{
			ID: sectionID, SiteCode: sectionCode, NameZh: dom.NameZh,
			SiteType: "section", SectionCode: dom.SectionCode, Dom: dom.Dom,
			PropsJSON: "{}", Enabled: true, SortOrder: 10,
		})
		id++
		d.Sites = append(d.Sites, &mechops.Site{
			ID: id, SiteCode: stationCode, NameZh: dom.NameZh + " 收费站",
			SiteType: "toll_station", ParentID: &sectionID,
			SectionCode: dom.SectionCode, Dom: dom.Dom,
			PropsJSON: "{}", Enabled: true, SortOrder: 20,
		})
		if dom.Dom == DomA {
			d.DomAStationID = id
			d.DomASectionID = sectionID
		}
	}
}

func (d *Dataset) buildResources() {
	rng := rand.New(rand.NewSource(d.Options.Seed))
	stationOf := map[string]*mechops.Site{}
	for _, s := range d.Sites {
		if s.SiteType == "toll_station" {
			stationOf[s.Dom] = s
		}
	}

	var id uint64
	idx := 0
	for _, dom := range d.Domains {
		count := d.Options.DevicesA
		if dom.Dom == DomB {
			count = d.Options.DevicesB
		}
		station := stationOf[dom.Dom]
		if station == nil {
			continue
		}
		for i := 0; i < count; i++ {
			resourceType := ResourceTypeNames[idx%len(ResourceTypeNames)]
			if len(d.Options.TypePlan) > 0 {
				resourceType = d.Options.TypePlan[idx%len(d.Options.TypePlan)]
			}
			id++
			status := statusCycle[idx%len(statusCycle)]
			if len(d.Options.StatusPlan) > 0 {
				status = d.Options.StatusPlan[idx%len(d.Options.StatusPlan)]
			}
			subtype := SubtypeOf(resourceType, idx/len(ResourceTypeNames))
			protocol := ProtocolByType[resourceType]
			port := 161
			if protocol == "http_probe" || protocol == "onvif" {
				port = 80
			}
			lastSeen := d.Options.Now.Add(-time.Duration(rng.Intn(30)) * time.Second)
			edgeID := d.Options.EdgeID
			d.Resources = append(d.Resources, &mechops.Resource{
				ID:           id,
				ResourceCode: fmt.Sprintf("RES-%s-%04d", dom.SectionCode, i+1),
				Name:         fmt.Sprintf("%s %s %02d", dom.SectionCode, resourceType, i+1),
				ResourceType: resourceType,
				Subtype:      subtype,
				SiteID:       station.ID,
				SiteCode:     station.SiteCode,
				SectionCode:  dom.SectionCode,
				Dom:          dom.Dom,
				EdgeID:       &edgeID,
				Status:       status,
				Reachability: reachabilityOf(status),
				Health:       healthOf(status),
				Availability: availabilityOf(status),
				LastSeenAt:   &lastSeen,
				IP:           fmt.Sprintf("%s.%d.%d", dom.NetPrefix, idx/200+1, idx%200+10),
				Port:         &port,
				Protocol:     protocol,
				Vendor:       "fixture-vendor",
				Model:        "fx-1000",
				SerialNo:     fmt.Sprintf("SN-%s-%04d", dom.SectionCode, i+1),
				StakeNumber:  fmt.Sprintf("K%d+%03d", 10+idx, idx*25%1000),
				LabelsJSON:   `{"fixture":"mechops"}`,
				PropsJSON:    "{}",
				Enabled:      true,
				CreatedAt:    d.Options.Now.Add(-30 * 24 * time.Hour),
				UpdatedAt:    d.Options.Now,
			})
			idx++
		}
	}
}

func reachabilityOf(status string) string {
	switch status {
	case "online", "degraded", "maintenance":
		return "reachable"
	case "offline":
		return "unreachable"
	default:
		return "unknown"
	}
}

func healthOf(status string) string {
	switch status {
	case "online":
		return "healthy"
	case "degraded":
		return "degraded"
	case "offline":
		return "unhealthy"
	default:
		return "unknown"
	}
}

func availabilityOf(status string) string {
	switch status {
	case "online":
		return "available"
	case "degraded":
		return "partial"
	case "offline":
		return "unavailable"
	default:
		return "unknown"
	}
}

func (d *Dataset) buildCollect() {
	byType := map[string]*mechops.CollectProfile{}
	// Migrate(seed=true) already owns ids 1..9 of mechops_collect_profiles, so
	// fixture profiles start at 1000: deterministic ids without colliding with
	// the production catalog.
	const profileIDBase uint64 = 1000
	var profileID uint64
	for _, r := range d.Resources {
		if _, ok := byType[r.ResourceType]; ok {
			continue
		}
		profileID++
		p := &mechops.CollectProfile{
			ID:              profileIDBase + profileID,
			ProfileCode:     "fx-" + r.ResourceType,
			Name:            r.ResourceType + " fixture profile",
			ResourceType:    r.ResourceType,
			AdapterKey:      r.Protocol,
			Protocol:        r.Protocol,
			IntervalSeconds: d.Options.IntervalSeconds,
			TimeoutMS:       d.Options.TimeoutMS,
			RetryMax:        d.Options.RetryMax,
			SpecJSON:        `{"fixture":true}`,
			Version:         1,
			Enabled:         true,
		}
		byType[r.ResourceType] = p
		d.CollectProfiles = append(d.CollectProfiles, p)
	}

	// one target per (profile, resource) pair: uk_target(profile_id,
	// resource_id, edge_id, delete_marker) forbids a second binding.
	bound := map[string]bool{}
	for i := 0; i < d.Options.Targets && len(d.Resources) > 0; i++ {
		r := d.Resources[i%len(d.Resources)]
		profile := byType[r.ResourceType]
		resourceID := r.ID
		pairKey := strconv.FormatUint(profile.ID, 10) + ":" + strconv.FormatUint(resourceID, 10)
		if bound[pairKey] {
			continue
		}
		bound[pairKey] = true
		d.CollectTargets = append(d.CollectTargets, &mechops.CollectTarget{
			ID:               uint64(i + 1),
			ProfileID:        profile.ID,
			ResourceID:       &resourceID,
			EdgeID:           d.EdgeID,
			TargetKey:        fmt.Sprintf("edge%d-%s-%04d", d.EdgeID, r.ResourceType, i+1),
			Endpoint:         endpointOf(r),
			SpecOverrideJSON: "{}",
			Enabled:          true,
			State:            "running",
			Generation:       int64(i + 1),
		})
	}
}

// endpointOf builds the address the fake device adapter answers on.
func endpointOf(r *mechops.Resource) string {
	port := 161
	if r.Port != nil {
		port = *r.Port
	}
	switch r.Protocol {
	case "http_probe", "onvif":
		return fmt.Sprintf("http://%s:%d/", r.IP, port)
	default:
		return fmt.Sprintf("%s:%d", r.IP, port)
	}
}

// EndpointOf is the exported form used by adapter tests.
func EndpointOf(r *mechops.Resource) string { return endpointOf(r) }

func (d *Dataset) buildStatus() {
	type sumKey struct {
		section, resourceType, subtype, status string
	}
	sums := map[sumKey]int{}
	for i, r := range d.Resources {
		observedAt := d.Options.Now.Add(-time.Duration(i+1) * time.Second)
		d.StatusCurrent = append(d.StatusCurrent, &mechops.StatusCurrent{
			ID:                  uint64(i + 1),
			ResourceID:          r.ID,
			Status:              r.Status,
			Reachability:        r.Reachability,
			Health:              r.Health,
			Availability:        r.Availability,
			AvailabilityRate:    availabilityRateOf(r.Status),
			ReasonCode:          reasonOf(r.Status),
			Source:              "edge_sample",
			ObservedAt:          observedAt,
			LastChangeAt:        observedAt.Add(-time.Hour),
			ConsecutiveFailures: failuresOf(r.Status),
		})
		d.StatusHistory = append(d.StatusHistory, &mechops.StatusHistory{
			ID:           uint64(i + 1),
			ResourceID:   r.ID,
			FromStatus:   "",
			ToStatus:     r.Status,
			Reachability: r.Reachability,
			Health:       r.Health,
			Availability: r.Availability,
			ReasonCode:   reasonOf(r.Status),
			Source:       "edge_sample",
			SampleJSON:   `{"fixture":true}`,
			ObservedAt:   observedAt,
		})
		k := sumKey{r.SectionCode, r.ResourceType, r.Subtype, r.Status}
		sums[k]++
	}
	var id uint64
	for k, count := range sums {
		id++
		d.StatusSummary = append(d.StatusSummary, &mechops.StatusSummary{
			ID:            id,
			SectionCode:   k.section,
			ResourceType:  k.resourceType,
			Subtype:       k.subtype,
			Status:        k.status,
			ResourceCount: count,
			ComputedAt:    d.Options.Now,
		})
	}
}

func availabilityRateOf(status string) float64 {
	switch status {
	case "online":
		return 100
	case "degraded":
		return 90
	case "offline":
		return 0
	default:
		return 0
	}
}

func reasonOf(status string) string {
	switch status {
	case "online":
		return "sample_ok"
	case "degraded":
		return "probe_degraded"
	case "offline":
		return "probe_timeout"
	default:
		return "no_sample"
	}
}

func failuresOf(status string) int {
	if status == "offline" {
		return 3
	}
	return 0
}

func (d *Dataset) buildIncidents() {
	if len(d.Options.IncidentPlan) > 0 {
		d.buildIncidentsFromPlan()
		return
	}
	ruleKeys := []string{"mechops_cam_offline", "mechops_plc_no_report", "mechops_disk_pressure"}
	var incidentID uint64
	for _, dom := range d.Domains {
		count := d.Options.IncidentsA
		if dom.Dom == DomB {
			count = d.Options.IncidentsB
		}
		pool := d.ResourcesIn(dom.Dom)
		for i := 0; i < count && len(pool) > 0; i++ {
			r := pool[i%len(pool)]
			ruleKey := ruleKeys[i%len(ruleKeys)]
			level := Levels[i%len(Levels)]
			incidentID++
			d.Incidents = append(d.Incidents, &Incident{
				ID:          incidentID,
				DedupeKey:   fmt.Sprintf("mechops:%s:%d", ruleKey, r.ID),
				RuleKey:     ruleKey,
				RuleName:    ruleKey + " fixture",
				LevelCode:   level.Code,
				Severity:    level.MappedSeverity,
				Dom:         dom.Dom,
				SectionCode: dom.SectionCode,
				SiteCode:    r.SiteCode,
				Resource:    r,
				Status:      "open",
				EventCount:  1,
				FiredAt:     d.Options.Now.Add(-time.Duration(30+i*10) * time.Minute),
			})
		}
	}
}

// buildWorkOrders creates exactly one order per domain (the first incident of
// that domain), so the cross-domain assertions #31 / #36 / #55 always have an
// order on each side regardless of the incident split.
// buildIncidentsFromPlan materialises Options.IncidentPlan. Each spec is bound
// to the first still-unused resource of its (dom, type) pair, so an assertion
// can name the incident by resource.
func (d *Dataset) buildIncidentsFromPlan() {
	used := map[uint64]bool{}
	var incidentID uint64
	for i, spec := range d.Options.IncidentPlan {
		var target *mechops.Resource
		for _, r := range d.ResourcesIn(spec.Dom) {
			if r.ResourceType != spec.ResourceType || used[r.ID] {
				continue
			}
			target = r
			break
		}
		if target == nil {
			continue
		}
		used[target.ID] = true
		incidentID++
		dom, _ := DomainOf(spec.Dom)
		ruleKey := spec.RuleKey
		if ruleKey == "" {
			ruleKey = "mechops_fx_rule_" + strconv.Itoa(i+1)
		}
		status := spec.Status
		if status == "" {
			status = "open"
		}
		level := spec.LevelCode
		if level == "" {
			level = "P3"
		}
		d.Incidents = append(d.Incidents, &Incident{
			ID:          incidentID,
			DedupeKey:   "mechops:" + ruleKey + ":" + strconv.FormatUint(target.ID, 10),
			RuleKey:     ruleKey,
			RuleName:    ruleKey + " fixture",
			LevelCode:   level,
			Severity:    SeverityOf(level),
			Dom:         spec.Dom,
			SectionCode: dom.SectionCode,
			SiteCode:    target.SiteCode,
			Resource:    target,
			Status:      status,
			EventCount:  1,
			FiredAt:     d.Options.Now.Add(-spec.FiredAgo),
		})
	}
}

func (d *Dataset) buildWorkOrders() {
	var id uint64
	for _, dom := range d.Domains {
		pool := d.IncidentsIn(dom.Dom)
		if len(pool) == 0 {
			continue
		}
		inc := pool[0]
		id++
		status := "pending"
		if dom.Dom == DomB {
			status = "processing"
		}
		d.WorkOrders = append(d.WorkOrders, &mechops.WorkOrder{
			ID:                id,
			OrderNo:           fmt.Sprintf("WO-%s-%04d", inc.SectionCode, id),
			Title:             inc.RuleName,
			PrimaryResourceID: inc.PrimaryResourceID(),
			ResourceIDsJSON:   fmt.Sprintf("[%d]", inc.PrimaryResourceID()),
			IncidentID:        &inc.ID,
			LevelCode:         inc.LevelCode,
			Status:            status,
			SectionCode:       inc.SectionCode,
			SiteCode:          inc.SiteCode,
			Dom:               inc.Dom,
			ImpactScopeJSON:   "{}",
			AttachmentsJSON:   "[]",
			PropsJSON:         "{}",
			ReviewJSON:        "{}",
		})
		orderID := id
		d.WorkOrderEvents = append(d.WorkOrderEvents, &mechops.WorkOrderEvent{
			ID:          id,
			OrderID:     orderID,
			EventType:   "created",
			FromStatus:  "",
			ToStatus:    "pending",
			ActorName:   "fixture",
			Source:      "api",
			PayloadJSON: "{}",
		})
	}
}

func (d *Dataset) buildLedger() {
	for i := 0; i < d.Options.Rows; i++ {
		var r *mechops.Resource
		if len(d.Resources) > 0 {
			r = d.Resources[i%len(d.Resources)]
		}
		row := make([]string, 0, len(LedgerHeaderColumns))
		if r == nil {
			row = append(row, fmt.Sprintf("LEDGER-%04d", i+1), "", "", "", "", "", "", "", "", "", "", "", d.Options.Now.Format(time.RFC3339))
		} else {
			row = append(row,
				fmt.Sprintf("%s-L%03d", r.ResourceCode, i+1), r.Name, r.ResourceType, r.Subtype, r.Status,
				r.SiteCode, r.SectionCode, r.Dom, r.IP, r.Vendor, r.Model, r.SerialNo,
				d.Options.Now.Format(time.RFC3339),
			)
		}
		d.LedgerRows = append(d.LedgerRows, row)

		// Import rows are always `camera`: its seeded spec schema declares no
		// required property, so a minimal payload is valid and the #6 counts
		// only move when a row is deliberately broken by the test.
		d.ImportRows = append(d.ImportRows, &mechops.Resource{
			ResourceCode: fmt.Sprintf("IMP-%s-%04d", SectionA, i+1),
			Name:         fmt.Sprintf("imported %02d", i+1),
			ResourceType: "camera",
			Subtype:      "bullet",
			SiteID:       d.DomAStationID,
			SiteCode:     domainAStationCode(d.Options),
			SectionCode:  SectionA,
			Dom:          DomA,
			LabelsJSON:   "{}",
			PropsJSON:    "{}",
			Enabled:      true,
		})
	}
}

// ImportRowsN builds n valid import rows bound to the dom A toll station.
// Codes are unique per index, so a test can inject duplicates by hand.
func (d *Dataset) ImportRowsN(n int) []*mechops.Resource {
	out := make([]*mechops.Resource, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, &mechops.Resource{
			ResourceCode: fmt.Sprintf("IMP-%s-%05d", SectionA, i+1),
			Name:         fmt.Sprintf("imported %05d", i+1),
			ResourceType: "camera",
			Subtype:      "bullet",
			SiteID:       d.DomAStationID,
			LabelsJSON:   "{}",
			PropsJSON:    "{}",
			Enabled:      true,
		})
	}
	return out
}

// domainAStationCode is the dom A toll-station site code of this dataset.
func domainAStationCode(o Options) string {
	if o.DomAStationSiteCode != "" {
		return o.DomAStationSiteCode
	}
	return DomainA.StationSiteCode
}

// buildCandidates seeds the discovery rows used by the promote flow (#7).
func (d *Dataset) buildCandidates() {
	for i := 0; i < d.Options.Candidates; i++ {
		id := uint64(i + 1)
		d.Candidates = append(d.Candidates, &devicemodel.NetworkDiscoveryCandidate{
			ID:             id,
			ObserverEdgeID: d.EdgeID,
			ObservationKey: fmt.Sprintf("fx-obs-%04d", i+1),
			IPAddress:      fmt.Sprintf("10.20.9.%d", i+10),
			MAC:            fmt.Sprintf("02:00:00:00:%02x:%02x", i, i+1),
			Source:         "arp",
			Status:         "candidate",
			Confidence:     80,
			FirstSeenAt:    d.Options.Now.Add(-2 * time.Hour),
			LastSeenAt:     d.Options.Now.Add(-time.Minute),
		})
	}
}

// ---------------------------------------------------------------------------
// expectation helpers — the only sanctioned source of expected values
// ---------------------------------------------------------------------------

// ResourcesIn returns the resources of one dom, in creation order.
func (d *Dataset) ResourcesIn(dom string) []*mechops.Resource {
	out := make([]*mechops.Resource, 0, len(d.Resources))
	for _, r := range d.Resources {
		if r.Dom == dom {
			out = append(out, r)
		}
	}
	return out
}

// ResourceIDs returns the ids of one dom's resources.
func (d *Dataset) ResourceIDs(dom string) []uint64 {
	rows := d.ResourcesIn(dom)
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// ResourceIDsInSection returns the ids of one section's resources.
func (d *Dataset) ResourceIDsInSection(sectionCode string) []uint64 {
	var out []uint64
	for _, r := range d.Resources {
		if r.SectionCode == sectionCode {
			out = append(out, r.ID)
		}
	}
	return out
}

// IncidentsIn returns the incidents projected onto one dom.
func (d *Dataset) IncidentsIn(dom string) []*Incident {
	var out []*Incident
	for _, i := range d.Incidents {
		if i.Dom == dom {
			out = append(out, i)
		}
	}
	return out
}

// OpenIncidentDedupeKeys returns the dedupe_keys of one dom's open incidents.
func (d *Dataset) OpenIncidentDedupeKeys(dom string) []string {
	var out []string
	for _, i := range d.IncidentsIn(dom) {
		if i.Status == "open" {
			out = append(out, i.DedupeKey)
		}
	}
	return out
}

// StatusCounts returns the per-status resource counts of one dom, derived from
// the generated resources (not from mechops_status_summary).
func (d *Dataset) StatusCounts(dom string) map[string]int {
	out := map[string]int{}
	for _, r := range d.ResourcesIn(dom) {
		out[r.Status]++
	}
	return out
}

// TypeCoverage returns the distinct resource types present in the dataset.
func (d *Dataset) TypeCoverage() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range d.Resources {
		if !seen[r.ResourceType] {
			seen[r.ResourceType] = true
			out = append(out, r.ResourceType)
		}
	}
	return out
}

// ResourceByCode looks one resource up by its business key.
func (d *Dataset) ResourceByCode(code string) (*mechops.Resource, bool) {
	for _, r := range d.Resources {
		if r.ResourceCode == code {
			return r, true
		}
	}
	return nil, false
}

// TargetsOfEdge counts the collect targets bound to one edge.
func (d *Dataset) TargetsOfEdge(edgeID uint64) int {
	n := 0
	for _, t := range d.CollectTargets {
		if t.EdgeID == edgeID {
			n++
		}
	}
	return n
}

// ResourceCount returns the total generated resource count (the #4 fixture
// constant FX_COUNT_RESOURCE[all] is asserted against this).
func (d *Dataset) ResourceCount() int { return len(d.Resources) }

// CountBySubtype returns how many generated resources carry one subtype.
func (d *Dataset) CountBySubtype(subtype string) int {
	n := 0
	for _, r := range d.Resources {
		if r.Subtype == subtype {
			n++
		}
	}
	return n
}

// CountByType returns how many generated resources carry one type.
func (d *Dataset) CountByType(resourceType string) int {
	n := 0
	for _, r := range d.Resources {
		if r.ResourceType == resourceType {
			n++
		}
	}
	return n
}

// CountOnSite returns how many resources are bound to one site id; the site
// tree count of #5 must equal it plus the counts of its children.
func (d *Dataset) CountOnSite(siteID uint64) int {
	n := 0
	for _, r := range d.Resources {
		if r.SiteID == siteID {
			n++
		}
	}
	return n
}

// SiteByCode looks one site up by its business key.
func (d *Dataset) SiteByCode(code string) (*mechops.Site, bool) {
	for _, s := range d.Sites {
		if s.SiteCode == code {
			return s, true
		}
	}
	return nil, false
}

// WorkOrderIn returns the seeded order of one dom.
func (d *Dataset) WorkOrderIn(dom string) (*mechops.WorkOrder, bool) {
	for _, o := range d.WorkOrders {
		if o.Dom == dom {
			return o, true
		}
	}
	return nil, false
}

// IncidentByKey returns the seeded incident with one dedupe_key.
func (d *Dataset) IncidentByKey(dedupeKey string) (*Incident, bool) {
	for _, i := range d.Incidents {
		if i.DedupeKey == dedupeKey {
			return i, true
		}
	}
	return nil, false
}
