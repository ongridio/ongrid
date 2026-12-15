package store

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

type seedRule struct {
	code, zh, en, rt, level, metric, expr string
	debounce                              int
	annotations                           string
}

// Built-in rule templates. Every expr is a complete, legal PromQL boolean
// predicate (no implicit window wrapping — HLD 5.1.10.1). None of them use
// subqueries: large-cardinality types rely on the state machine instead (F-07).
var seedRules = []seedRule{
	{"server_cpu_high", "服务器 CPU 持续偏高", "Server CPU high", "server", "P3",
		"mechops_server_cpu_usage_pct", `mechops_server_cpu_usage_pct{resource_type="server"} > 85`, 0,
		`{"summary":"CPU 使用率超过 85%","runbook_ref":"docs/install/mechops-runbook.md#cpu"}`},
	// S-17 通用「资源不可达」: probe failure alerts immediately, before the
	// status machine promotes the resource to offline (first failed round is
	// only degraded, so the ordering is inherent). server had no reachability
	// rule at all — the two probes below cover the ICMP/TCP adapter
	// (mechops_server_reachable) and a Prometheus-scraped exporter
	// (mechops_server_up). `or` keeps it tolerant of either metric being
	// absent: a rule whose series never appears simply never fires.
	{"server_unreachable", "服务器不可达", "Server unreachable", "server", "P2",
		"mechops_server_reachable", `(mechops_server_reachable{resource_type="server"} == 0) or (mechops_server_up{resource_type="server"} == 0)`, 0,
		`{"summary":"ICMP/TCP 探测或 exporter 抓取失败，服务器不可达","runbook_ref":"docs/install/mechops-runbook.md#unreachable"}`},
	{"database_down", "数据库不可用", "Database down", "database", "P1",
		"mechops_database_up", `mechops_database_up{resource_type="database"} == 0`, 0,
		`{"summary":"数据库实例探活失败","runbook_ref":"docs/install/mechops-runbook.md#db"}`},
	{"middleware_down", "中间件不可用", "Middleware down", "middleware", "P2",
		"mechops_middleware_up", `mechops_middleware_up{resource_type="middleware"} == 0`, 0,
		`{"summary":"中间件健康检查失败"}`},
	{"business_app_down", "业务系统不可用", "Business app down", "business_app", "P1",
		"mechops_business_app_health_status", `mechops_business_app_health_status{resource_type="business_app",section_code=~"{{section_code}}"} == 0`, 0,
		`{"summary":"业务系统健康检查连续失败"}`},
	// camera / vms keep their own probe metrics (online / comm_status) but the
	// 60s debounce contradicted S-17: an unreachable camera delayed its single
	// notification by a full minute for no operational reason. debounce=0.
	{"camera_offline", "摄像机离线", "Camera offline", "camera", "P2",
		"mechops_camera_online", `mechops_camera_online{resource_type="camera"} == 0`, 0,
		`{"summary":"摄像机取流探测失败"}`},
	{"vms_comm_lost", "情报板通信中断", "VMS communication lost", "vms", "P2",
		"mechops_vms_comm_status", `mechops_vms_comm_status{resource_type="vms"} == 0`, 0,
		`{"summary":"情报板通信中断"}`},
	{"tunnel_fire_alarm", "隧道消防报警", "Tunnel fire alarm", "tunnel_device", "P1",
		"mechops_tunnel_device_fire_alarm", `mechops_tunnel_device_fire_alarm{resource_type="tunnel_device"} == 1`, 0,
		`{"summary":"消防报警信号触发，需立即处置"}`},
	{"tunnel_plc_offline", "隧道 PLC 离线", "Tunnel PLC offline", "tunnel_device", "P1",
		"mechops_tunnel_device_plc_online", `mechops_tunnel_device_plc_online{resource_type="tunnel_device"} == 0`, 0,
		`{"summary":"PLC 通信中断，该回路测点不可信"}`},
	{"network_unreachable", "网络设备不可达", "Network device unreachable", "network_device", "P2",
		"mechops_network_device_reachable", `mechops_network_device_reachable{resource_type="network_device"} == 0`, 0,
		`{"summary":"SNMP/ICMP 探测失败"}`},
	{"datacenter_water_leak", "机房水浸", "Data center water leak", "datacenter_env", "P1",
		"mechops_datacenter_env_water_leak", `mechops_datacenter_env_water_leak{resource_type="datacenter_env"} == 1`, 0,
		`{"summary":"水浸传感器触发"}`},
	// D-1 采集健康：Edge 每轮上报 collect_overdue（0/1，见
	// edgeagent/plugins/mechops）。这里用 __name__ 正则覆盖全部 9 类 —— 每类都有
	// 独立的 mechops_<type>_collect_overdue 序列，一条模板比 9 条同义模板更好维护，
	// 也不会因新增类型而漏配。
	{"collect_health", "采集延迟超限", "Collection round overdue", "server", "P3",
		"mechops_collect_overdue", `{__name__=~"mechops_.+_collect_overdue"} == 1`, 0,
		`{"summary":"连续 2 个采集周期未拿到有效样本（采集轮次超时/顺延）","runbook_ref":"docs/install/mechops-runbook.md#collect"}`},
	{"datacenter_temp_high", "机房温度超限", "Data center temperature high", "datacenter_env", "P3",
		"mechops_datacenter_env_temperature_c", `mechops_datacenter_env_temperature_c{resource_type="datacenter_env"} > 30`, 0,
		`{"summary":"机房温度超过 30℃"}`},
	// FR-204 / P2-1：采集池饱和 → P3。Edge mechops 插件在信号量被占满时上报
	// mechops_collect_pool_saturated=1（不把设备标成 failed，因此不会产生设备
	// 离线样本）。这条模板把它映射成 P3 告警，与 collect_health 同一治理线。
	{"collect_pool_saturated", "采集池饱和", "Collection pool saturated", "server", "P3",
		"mechops_collect_pool_saturated", `mechops_collect_pool_saturated >= 1`, 0,
		`{"summary":"采集线程池全部占用，本轮采集顺延（设备未离线）","runbook_ref":"docs/install/mechops-runbook.md#collect"}`},
	// FR-506「停产预警走规则模板」（验收缺陷 DT-C-06）。
	//
	// 这条模板存在的理由**不是**"再多一条告警"，而是把一个动作从临时接口搬
	// 回规则体系：此前"停产"只有 `POST /spare-parts/{id}/discontinue` 的即时
	// 影响面预览（bindings / open_orders）+ 列表红标 —— 那是一次性的问答，
	// 不是可持续的预警。进了模板之后，"在役设备绑定的备件停产了"这条判断
	// 有了级别、有了影子期、有了噪声预算与红黑榜，和其余 13 条同一条治理线。
	//
	// 三条口径，写在这里免得半年后被当成 bug：
	//
	//   - `resource_type = spare_part`：备件不是 13 类台账资源之一，但规则模板的
	//     resource_type 是**告警面的分类**（用于列表筛选与 suppress_key），
	//     不是外键。写 spare_part 比塞进某个设备类型更诚实 —— 这条告警的对象
	//     是"某个件"，不是"某台设备"。
	//   - 指标 `mechops_spare_part_discontinued`（1 = 停产且在役）**没有**进
	//     `seed_catalog.go` 的 metric_defs：口径来自 T-36 的 mechops_spare_parts
	//     （discontinued 列）与 bindings，生产它的采集器属 FR-606 二期；本期先把
	//     规则模板就位（与 server_unreachable 引用 mechops_server_up 但字典里
	//     没有该 metric 的先例相同 —— 没有序列的规则只是永不触发，不会误报）。
	//   - 级别 P3：设备此刻仍在正常工作，这是"将来修不了"的供应链风险，不是
	//     正在发生的故障 —— P1/P2 会让它抢在真实告警前面。
	{"spare_discontinued", "备件停产预警", "Spare part discontinued", "spare_part", "P3",
		"mechops_spare_part_discontinued", `mechops_spare_part_discontinued{part_status="discontinued"} == 1`, 0,
		`{"summary":"在役设备绑定的备件已停产，需提前备货或切换替代件","runbook_ref":"docs/install/mechops-runbook.md#spare"}`},
}

func seedRuleTemplates(db *gorm.DB) error {
	rows := make([]mechops.RuleTemplate, 0, len(seedRules))
	for _, r := range seedRules {
		rows = append(rows, mechops.RuleTemplate{
			TemplateCode:         r.code,
			NameZh:               r.zh,
			NameEn:               r.en,
			ResourceType:         r.rt,
			LevelCode:            r.level,
			MetricName:           r.metric,
			ExprTemplate:         r.expr,
			ConditionJSON:        `{}`,
			DebounceSeconds:      r.debounce,
			JoinMode:             "all",
			SuppressKey:          r.rt + ":" + r.code,
			MappedSeverity:       mechops.SeverityForLevel(r.level),
			NotifyChannelIDsJSON: "[]",
			AnnotationsJSON:      r.annotations,
			DefaultActionsJSON:   "[]",
			ScopeType:            "global",
			Enabled:              true,
			Version:              1,
		})
	}
	return upsertCatalog(db, &rows, []clause.Column{{Name: "template_code"}})
}

func seedViewTemplates(db *gorm.DB) error {
	rows := []mechops.ViewTemplate{
		{
			TemplateCode: "screen_default", NameZh: "默认大屏", NameEn: "Default Screen",
			Scope: mechops.ViewScopeScreen, ResourceType: "",
			LayoutJSON:             `{"sections":["map","health","alerts","top_sections","kpi","orders"]}`,
			PanelDefsJSON:          `[{"key":"kpi","type":"stat","title":"可用率"},{"key":"health","type":"stat","title":"九类资源健康"},{"key":"alerts","type":"timeseries","title":"实时告警"},{"key":"orders","type":"stat","title":"处置进度"}]`,
			FilterSchemaJSON:       `{"section_code":{"type":"string"},"resource_type":{"type":"string"}}`,
			RefreshIntervalSeconds: 15, IconKey: "monitor", Enabled: true, Version: 1,
		},
		{
			TemplateCode: "overview_default", NameZh: "默认总览", NameEn: "Default Overview",
			Scope: mechops.ViewScopeOverview, ResourceType: "",
			LayoutJSON:             `{"sections":["kpi","trends","by_type"]}`,
			PanelDefsJSON:          `[{"key":"kpi","type":"stat"},{"key":"trends","type":"timeseries"}]`,
			FilterSchemaJSON:       `{"section_code":{"type":"string"}}`,
			RefreshIntervalSeconds: 30, IconKey: "layout-dashboard", Enabled: true, Version: 1,
		},
	}
	return upsertCatalog(db, &rows, []clause.Column{{Name: "template_code"}})
}

func seedCollectProfiles(db *gorm.DB) error {
	type prof struct {
		code, name, rt, adapter, protocol string
		interval                          int
		spec                              string
	}
	profiles := []prof{
		{"server_agent_30s", "服务器 Agent 采集 30s", "server", "agent_prom", mechops.ProtocolAgentProm, 30, `{"targets":[]}`},
		{"database_agent_30s", "数据库 exporter 采集 30s", "database", "agent_prom", mechops.ProtocolAgentProm, 30, `{"targets":[]}`},
		{"middleware_http_30s", "中间件 HTTP 探测 30s", "middleware", "http_probe", mechops.ProtocolHTTPProbe, 30, `{"path":"/health"}`},
		{"business_app_http_30s", "业务系统健康检查 30s", "business_app", "http_probe", mechops.ProtocolHTTPProbe, 30, `{"path":"/healthz"}`},
		{"camera_onvif_60s", "摄像机 ONVIF 探测 60s", "camera", "onvif", mechops.ProtocolONVIF, 60, `{"probe":"GetSystemDateAndTime"}`},
		{"vms_modbus_60s", "情报板 Modbus 轮询 60s", "vms", "modbus_tcp", mechops.ProtocolModbusTCP, 60, `{"unit_id":1}`},
		{"tunnel_modbus_30s", "隧道安全类 Modbus 采集 30s", "tunnel_device", "modbus_tcp", mechops.ProtocolModbusTCP, 30, `{"unit_id":1}`},
		{"network_snmp_30s", "网络设备 SNMP 采集 30s", "network_device", "snmp", mechops.ProtocolSNMP, 30, `{"version":"2c"}`},
		{"datacenter_modbus_30s", "机房动环 Modbus 采集 30s", "datacenter_env", "modbus_tcp", mechops.ProtocolModbusTCP, 30, `{"unit_id":1}`},
	}
	rows := make([]mechops.CollectProfile, 0, len(profiles))
	for _, p := range profiles {
		rows = append(rows, mechops.CollectProfile{
			ProfileCode: p.code, Name: p.name, ResourceType: p.rt,
			AdapterKey: p.adapter, Protocol: p.protocol,
			IntervalSeconds: p.interval, TimeoutMS: 3000, RetryMax: 1,
			SpecJSON: p.spec, Version: 1, Enabled: true,
		})
	}
	return upsertCatalog(db, &rows, []clause.Column{{Name: "profile_code"}})
}
