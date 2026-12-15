package store

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

type seedType struct {
	name, zh, en, category, icon, statusSource string
	sort                                       int
	subtypes                                   string
	schema                                     string
}

var seedTypes = []seedType{
	{"server", "服务器", "Server", mechops.CategoryITInfra, "server", mechops.SourceEdgeSample, 10,
		`["physical","virtual","industrial_pc"]`,
		`{"type":"object","properties":{"asset_no":{"type":"string"},"os":{"type":"string"},"roles":{"type":"string"},"edge_id":{"type":"integer"}}}`},
	{"database", "数据库", "Database", mechops.CategoryITInfra, "database", mechops.SourceEdgeSample, 20,
		`["mysql","postgresql","redis","mongodb","domestic"]`,
		`{"type":"object","properties":{"db_type":{"type":"string"},"version":{"type":"string"},"port":{"type":"integer"},"instance_name":{"type":"string"},"cluster_ref":{"type":"string"}}}`},
	{"middleware", "中间件", "Middleware", mechops.CategoryITInfra, "layers", mechops.SourceHTTPProbe, 30,
		`["message_queue","web_server","cache","api_gateway"]`,
		`{"type":"object","properties":{"mw_type":{"type":"string"},"version":{"type":"string"},"port":{"type":"integer"},"upstream_ref":{"type":"string"}}}`},
	{"business_app", "业务系统", "Business App", mechops.CategoryITInfra, "app-window", mechops.SourceHTTPProbe, 40,
		`["wmbrain","wmhuhang","smart_tunnel","wmrescue","wmejia","toll_system"]`,
		`{"type":"object","required":["system_code"],"properties":{"system_code":{"type":"string"},"owner_dept":{"type":"string"},"sla_tier":{"type":"string"},"health_url":{"type":"string"},"version":{"type":"string"}}}`},
	{"camera", "摄像机", "Camera", mechops.CategoryFieldDevice, "video", mechops.SourceEdgeSample, 50,
		`["bullet","dome","anpr","event_detect"]`,
		`{"type":"object","properties":{"channel_no":{"type":"integer"},"resolution":{"type":"string"},"codec":{"type":"string"},"stream_url":{"type":"string"},"onvif_capable":{"type":"boolean"},"gb28181_id":{"type":"string"}}}`},
	{"vms", "情报板", "Variable Message Sign", mechops.CategoryFieldDevice, "signpost", mechops.SourceEdgeSample, 60,
		`["gantry_vms","lane_indicator","speed_limit","toll_display"]`,
		`{"type":"object","properties":{"board_type":{"type":"string"},"size":{"type":"string"},"protocol_vendor":{"type":"string"},"controller_addr":{"type":"string"}}}`},
	{"tunnel_device", "隧道机电", "Tunnel Device", mechops.CategoryFieldDevice, "tunnel", mechops.SourceEdgeSample, 70,
		`["ventilation","lighting","fire","plc","co_vi","lane_indicator","emergency_phone"]`,
		`{"type":"object","properties":{"tunnel_code":{"type":"string"},"device_group":{"type":"string"},"plc_addr":{"type":"string"},"loop_no":{"type":"integer"},"threshold_set":{"type":"string"}}}`},
	{"network_device", "网络设备", "Network Device", mechops.CategoryITInfra, "network", mechops.SourceSNMP, 80,
		`["switch","router","optical_transceiver","firewall","industrial_ring"]`,
		`{"type":"object","properties":{"device_kind":{"type":"string"},"vendor":{"type":"string"},"model":{"type":"string"},"serial_no":{"type":"string"},"snmp_version":{"type":"string"},"if_count":{"type":"integer"}}}`},
	{"datacenter_env", "机房动环", "Data Center Environment", mechops.CategoryFacility, "thermometer", mechops.SourceEdgeSample, 90,
		`["temperature_humidity","ups","precision_ac","access_control","water_leak","smoke","power_distribution"]`,
		`{"type":"object","properties":{"sensor_type":{"type":"string"},"measure_point":{"type":"string"},"unit":{"type":"string"},"range_min":{"type":"number"},"range_max":{"type":"number"},"cabinet_no":{"type":"string"}}}`},
	// --- S0 / FR-101 additions: the 4 highway-specific types the PRD 3.1 list
	// carries on top of the original 9. They exist because a 车道/门架/供配电/
	// 服务区 device has neither the protocol set nor the props schema of a
	// tunnel_device; folding them into tunnel_device also made the FA templates
	// (39 类, FR-104) impossible to express.
	{"lane_device", "车道设备", "Lane Device", mechops.CategoryFieldDevice, "road", mechops.SourceEdgeSample, 100,
		`["etc_antenna","lane_camera","loop_detector","lane_controller","barrier_gate","weigh_in_motion"]`,
		`{"type":"object","properties":{"lane_no":{"type":"integer"},"toll_station_code":{"type":"string"},"antenna_id":{"type":"string"},"direction":{"type":"string"},"controller_addr":{"type":"string"}}}`},
	{"gantry_device", "门架设备", "Gantry Device", mechops.CategoryFieldDevice, "archway", mechops.SourceEdgeSample, 110,
		`["rsu","gantry_camera","gantry_controller","weight_sensor","toll_antenna"]`,
		`{"type":"object","properties":{"gantry_code":{"type":"string"},"stake_number":{"type":"string"},"rsu_count":{"type":"integer"},"direction":{"type":"string"},"controller_addr":{"type":"string"}}}`},
	{"power_device", "供配电设备", "Power Device", mechops.CategoryFacility, "zap", mechops.SourceEdgeSample, 120,
		`["ups","transformer","distribution_panel","generator","eps","lightning_protection"]`,
		`{"type":"object","properties":{"supply_type":{"type":"string"},"rated_power_kva":{"type":"number"},"phase_count":{"type":"integer"},"battery_group_ref":{"type":"string"},"modbus_addr":{"type":"string"}}}`},
	{"service_area_device", "服务区设备", "Service Area Device", mechops.CategoryFacility, "building", mechops.SourceEdgeSample, 130,
		`["charging_pile","info_kiosk","parking_guidance","sewage_treatment","area_lighting"]`,
		`{"type":"object","properties":{"service_area_code":{"type":"string"},"device_group":{"type":"string"},"capacity":{"type":"number"},"protocol_vendor":{"type":"string"}}}`},
}

func seedResourceTypes(db *gorm.DB) error {
	rows := make([]mechops.ResourceType, 0, len(seedTypes))
	for _, s := range seedTypes {
		rows = append(rows, mechops.ResourceType{
			Name: s.name, DisplayNameZh: s.zh, DisplayNameEn: s.en,
			Category: s.category, IconKey: s.icon, StatusSource: s.statusSource,
			SpecSchemaJSON: s.schema, SubtypeDefsJSON: s.subtypes,
			Builtin: true, Enabled: true, SortOrder: s.sort,
		})
	}
	return upsertCatalog(db, &rows, []clause.Column{{Name: "name"}})
}

type seedMetric struct {
	resourceType, short, unit, valueType, direction string
	thresholds                                      string
	sort                                            int
}

var seedMetrics = []seedMetric{
	{"server", "cpu_usage_pct", "%", "gauge", "lower_better", `{"warn":85,"crit":95,"window":"5m"}`, 10},
	{"server", "mem_usage_pct", "%", "gauge", "lower_better", `{"warn":85,"crit":95}`, 20},
	{"server", "disk_used_pct", "%", "gauge", "lower_better", `{"warn":90,"crit":95}`, 30},
	{"server", "load1", "", "gauge", "lower_better", `{"warn":8,"crit":16}`, 40},
	{"server", "uptime_seconds", "s", "counter", "higher_better", `{}`, 50},
	// S-17: reachability probe for servers (ICMP/TCP adapter emits
	// mechops_<type>_reachable), so the generic unreachable rule has a
	// catalog-declared metric like every other resource type.
	{"server", "reachable", "", "boolean", "higher_better", `{"crit":0}`, 60},
	{"database", "up", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"database", "connections_used", "", "gauge", "lower_better", `{"warn_pct":80}`, 20},
	{"database", "slow_query_count", "", "counter", "lower_better", `{"warn":10}`, 30},
	{"database", "replication_lag_seconds", "s", "gauge", "lower_better", `{"warn":30}`, 40},
	{"middleware", "up", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"middleware", "queue_depth", "", "gauge", "lower_better", `{"warn":1000}`, 20},
	{"middleware", "error_rate", "%", "gauge", "lower_better", `{"warn":5}`, 30},
	{"business_app", "health_status", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"business_app", "http_error_rate", "%", "gauge", "lower_better", `{"warn":5}`, 20},
	{"business_app", "p95_latency_ms", "ms", "gauge", "lower_better", `{"warn":800}`, 30},
	{"camera", "online", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"camera", "stream_success_rate", "%", "gauge", "higher_better", `{"warn":90}`, 20},
	{"camera", "frame_rate", "fps", "gauge", "higher_better", `{"warn":15}`, 30},
	{"vms", "comm_status", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"vms", "publish_success_rate", "%", "gauge", "higher_better", `{"warn":95}`, 20},
	{"vms", "brightness_pct", "%", "gauge", "higher_better", `{"warn":30}`, 30},
	{"tunnel_device", "plc_online", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"tunnel_device", "co_ppm", "ppm", "gauge", "lower_better", `{"crit":150}`, 20},
	{"tunnel_device", "vi_value", "1/m", "gauge", "higher_better", `{"warn":35}`, 30},
	{"tunnel_device", "fire_alarm", "", "boolean", "lower_better", `{"crit":1}`, 40},
	{"network_device", "reachable", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"network_device", "if_oper_status", "", "enum", "higher_better", `{}`, 20},
	{"network_device", "in_errors", "", "counter", "lower_better", `{"warn":100}`, 30},
	// D-1 collection health flag, emitted once per round by the Edge plugin.
	{"server", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"database", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"middleware", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"business_app", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"camera", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"vms", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"tunnel_device", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"network_device", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"datacenter_env", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"datacenter_env", "temperature_c", "℃", "gauge", "lower_better", `{"warn":30}`, 10},
	{"datacenter_env", "water_leak", "", "boolean", "lower_better", `{"crit":1}`, 20},
	{"datacenter_env", "smoke", "", "boolean", "lower_better", `{"crit":1}`, 30},
	{"datacenter_env", "ups_battery_pct", "%", "gauge", "higher_better", `{"warn":30}`, 40},
	// --- the 4 S0 types. SRS 3.10.2 requires at least 3 catalog metrics per
	// type: without them the alert rule templates of the new types would have
	// no metric_name to bind to, and the collection gate would have nothing to
	// verify against.
	{"lane_device", "online", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"lane_device", "antenna_read_rate", "%", "gauge", "higher_better", `{"warn":95}`, 20},
	{"lane_device", "loop_occupancy", "%", "gauge", "lower_better", `{"warn":90}`, 30},
	{"lane_device", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"gantry_device", "online", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"gantry_device", "rsu_online_count", "", "gauge", "higher_better", `{"warn":1}`, 20},
	{"gantry_device", "transaction_success_rate", "%", "gauge", "higher_better", `{"warn":98}`, 30},
	{"gantry_device", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"power_device", "online", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"power_device", "output_voltage", "V", "gauge", "higher_better", `{"warn":198}`, 20},
	{"power_device", "battery_pct", "%", "gauge", "higher_better", `{"warn":30}`, 30},
	{"power_device", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 70},
	{"service_area_device", "online", "", "boolean", "higher_better", `{"crit":0}`, 10},
	{"service_area_device", "usage_rate", "%", "gauge", "lower_better", `{"warn":85}`, 20},
	{"service_area_device", "collect_overdue", "", "boolean", "lower_better", `{"crit":1}`, 30},
}

func seedMetricDefs(db *gorm.DB) error {
	rows := make([]mechops.MetricDef, 0, len(seedMetrics))
	for _, m := range seedMetrics {
		rows = append(rows, mechops.MetricDef{
			ResourceType:   m.resourceType,
			MetricName:     "mechops_" + m.resourceType + "_" + m.short,
			SourceField:    m.short,
			ValueType:      m.valueType,
			Unit:           m.unit,
			Direction:      m.direction,
			ThresholdsJSON: m.thresholds,
			PromSelector:   "mechops_" + m.resourceType + "_" + m.short + `{resource_type="` + m.resourceType + `"}`,
			Enabled:        true,
			SortOrder:      m.sort,
			PropsJSON:      "{}",
		})
	}
	return upsertCatalog(db, &rows, []clause.Column{{Name: "resource_type"}, {Name: "metric_name"}})
}

// NotifyChannelsAll is the symbolic channel selector seeded into every level:
// "*" means "every enabled platform notification channel, resolved at runtime".
// We deliberately do NOT seed concrete channel IDs (they differ per deployment
// and would point at rows that do not exist on a fresh install). The runtime
// resolves "*" (and also an empty array) against the enabled
// notification_channels rows; see biz/mechops/alert_uc.go ResolveLevelNotifyChannels.
const NotifyChannelsAll = `["*"]`

func seedAlertLevels(db *gorm.DB) error {
	levels := []mechops.AlertLevel{
		{LevelCode: "P1", NameZh: "致命", NameEn: "Critical", MappedSeverity: "critical", Priority: 1, ColorToken: "red", DefaultSLAMinutes: 15,
			NotifyChannelsJSON: NotifyChannelsAll, EscalationPolicyJSON: `{"after_minutes":15,"to_level":"P1"}`, Enabled: true},
		{LevelCode: "P2", NameZh: "严重", NameEn: "Major", MappedSeverity: "critical", Priority: 2, ColorToken: "amber", DefaultSLAMinutes: 30,
			NotifyChannelsJSON: NotifyChannelsAll, EscalationPolicyJSON: `{"after_minutes":30,"to_level":"P1"}`, Enabled: true},
		{LevelCode: "P3", NameZh: "一般", NameEn: "Minor", MappedSeverity: "warning", Priority: 3, ColorToken: "sky", DefaultSLAMinutes: 120,
			NotifyChannelsJSON: NotifyChannelsAll, EscalationPolicyJSON: `{"after_minutes":120,"to_level":"P2"}`, Enabled: true},
		{LevelCode: "P4", NameZh: "提示", NameEn: "Info", MappedSeverity: "info", Priority: 4, ColorToken: "emerald", DefaultSLAMinutes: 480,
			NotifyChannelsJSON: NotifyChannelsAll, EscalationPolicyJSON: `{}`, Enabled: true},
	}
	if err := upsertCatalog(db, &levels, []clause.Column{{Name: "level_code"}}); err != nil {
		return err
	}
	// Existing deployments kept [] from the old seed (upsertCatalog is
	// DoNothing). Backfill the wildcard selector for those empty rows only —
	// an operator-customized list (if ever written) is left untouched.
	return db.Model(&mechops.AlertLevel{}).
		Where("notify_channels_json = ? OR notify_channels_json = ?", "[]", "").
		Update("notify_channels_json", NotifyChannelsAll).Error
}
