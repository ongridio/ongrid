// Package fixtures generates deterministic, parameterised fixtures for the
// highway mechanical/electrical operations domain (模块代号 mechops).
//
// Design rule (SRS 8.3): every expectation used by the #1~#70 acceptance
// assertions is constructed from the literal tables in this package, never by
// calling the interface under test and never by re-reading the production
// catalogs through biz/store. That is why the 13 resource types, the 32
// obj:act keys, the 4 alert levels and the dom layout below are hard-coded
// copies of the frozen contract rather than references to
// biz/mechops.AllObjActs() or the seeded catalog rows.
//
// The package is a normal library (no build tags) so unit, integration and
// e2e tests can share one fixture definition.
package fixtures

// ResourceTypeNames is the frozen 13-type catalog of PRD 3.1 / FR-101.
// The last four are the S0 additions: a highway's 车道 / 门架 / 供配电 / 服务区
// equipment is not a tunnel_device, and folding them in made the 39 FA
// templates of FR-104 impossible to express.
var ResourceTypeNames = []string{
	"server",
	"database",
	"middleware",
	"business_app",
	"camera",
	"vms",
	"tunnel_device",
	"network_device",
	"datacenter_env",
	"lane_device",
	"gantry_device",
	"power_device",
	"service_area_device",
}

// ObjActs is the frozen permission surface: the original 28 entries of
// HLD 11.2.1, the 4 the S0 slice introduces (FR-101 contracts:write,
// FR-104 fa:list / fa:write, FR-107 ledger:write), and the 2 that T-56/T-24
// add for the field app (h5:use for the H5 session, inspection:write for the
// field inspection path). Assertion #64 still expects 78 casbin policy rows
// because the casbin seed matrix (internal/iam/biz/authz) is deliberately NOT
// extended in this slice: the new keys resolve through the role bridge, and
// T-51 rewrites both matrices to the full surface in one go. This list must
// NOT be sourced from the code under test.
var ObjActs = []string{
	"mechops:types:list", "mechops:types:write",
	"mechops:sites:list", "mechops:sites:write",
	"mechops:resources:list", "mechops:resources:write", "mechops:resources:export",
	"mechops:collect:list", "mechops:collect:write", "mechops:collect:dispatch", "mechops:collect:test",
	"mechops:status:list", "mechops:status:export", "mechops:status:manual",
	"mechops:alerts:list", "mechops:alerts:write", "mechops:alerts:ack", "mechops:alerts:escalate",
	"mechops:diagnosis:list",
	"mechops:orders:list", "mechops:orders:write", "mechops:orders:action",
	"mechops:audit:list", "mechops:audit:export",
	"mechops:iam:list",
	"mechops:views:list", "mechops:views:write", "mechops:screen:view",
	// S0 additions.
	"mechops:contracts:write", "mechops:fa:list", "mechops:fa:write", "mechops:ledger:write",
	// S1 additions (T-56 F 角色 / T-24 H5 会话).
	"mechops:h5:use", "mechops:inspection:write",
}

// Level is one row of the 4-level priority catalog (FR-401 / assertion #18).
type Level struct {
	Code           string
	MappedSeverity string
	Priority       int
	SLAMinutes     int
}

// Levels is the P1~P4 catalog with the severity mapping frozen by SRS 4.x:
// P1/P2 → critical, P3 → warning, P4 → info.
var Levels = []Level{
	{Code: "P1", MappedSeverity: "critical", Priority: 1, SLAMinutes: 15},
	{Code: "P2", MappedSeverity: "critical", Priority: 2, SLAMinutes: 60},
	{Code: "P3", MappedSeverity: "warning", Priority: 3, SLAMinutes: 240},
	{Code: "P4", MappedSeverity: "info", Priority: 4, SLAMinutes: 1440},
}

// SeverityOf maps a level code onto the 3-value legacy AlertSeverity enum.
func SeverityOf(levelCode string) string {
	for _, l := range Levels {
		if l.Code == levelCode {
			return l.MappedSeverity
		}
	}
	return "info"
}

// SubtypesByType mirrors the seeded subtype definition lists
// (store/seed_catalog.go). Used so generated resources carry a realistic
// subtype instead of an empty string.
var SubtypesByType = map[string][]string{
	"server":              {"physical", "virtual", "industrial_pc"},
	"database":            {"mysql", "postgresql", "redis", "mongodb", "domestic"},
	"middleware":          {"message_queue", "web_server", "cache", "api_gateway"},
	"business_app":        {"wmbrain", "wmhuhang", "smart_tunnel", "wmrescue", "wmejia", "toll_system"},
	"camera":              {"bullet", "dome", "anpr", "event_detect"},
	"vms":                 {"gantry_vms", "lane_indicator", "speed_limit", "toll_display"},
	"tunnel_device":       {"ventilation", "lighting", "fire", "plc", "co_vi", "emergency_phone"},
	"network_device":      {"switch", "router", "optical_transceiver", "firewall", "industrial_ring"},
	"datacenter_env":      {"temperature_humidity", "ups", "precision_ac", "access_control", "water_leak"},
	"lane_device":         {"etc_antenna", "lane_camera", "loop_detector", "lane_controller"},
	"gantry_device":       {"rsu", "gantry_camera", "gantry_controller"},
	"power_device":        {"ups", "transformer", "distribution_panel"},
	"service_area_device": {"charging_pile", "info_kiosk", "parking_guidance"},
}

// ProtocolByType is the default collection protocol per resource type, taken
// from the SRS 3.10.1 allow-list (the fake adapters serve all four protocols
// used here: onvif / modbus_tcp / snmp / serial_drycontact).
var ProtocolByType = map[string]string{
	"server":         "agent_prom",
	"database":       "agent_prom",
	"middleware":     "http_probe",
	"business_app":   "http_probe",
	"camera":         "onvif",
	"vms":            "modbus_tcp",
	"tunnel_device":  "serial_drycontact",
	"network_device": "snmp",
	"datacenter_env": "modbus_tcp",
	// Must stay inside allowedProtocolsByType (model/enums.go).
	"lane_device":         "modbus_tcp",
	"gantry_device":       "snmp",
	"power_device":        "modbus_tcp",
	"service_area_device": "http_probe",
}

// PrimaryMetricByType is the metric an operator watches first for each type;
// used to build the status snapshot reason codes and the fake-device samples.
var PrimaryMetricByType = map[string]string{
	"server":              "cpu_usage_pct",
	"database":            "up",
	"middleware":          "up",
	"business_app":        "health_status",
	"camera":              "online",
	"vms":                 "comm_status",
	"tunnel_device":       "plc_online",
	"network_device":      "if_oper_up",
	"datacenter_env":      "temperature_c",
	"lane_device":         "online",
	"gantry_device":       "online",
	"power_device":        "online",
	"service_area_device": "online",
}

// SubtypeOf returns the subtype for the index-th resource of a type, cycling
// through the list so a fixture set spans several subtypes.
func SubtypeOf(resourceType string, idx int) string {
	list := SubtypesByType[resourceType]
	if len(list) == 0 {
		return ""
	}
	if idx < 0 {
		idx = 0
	}
	return list[idx%len(list)]
}
