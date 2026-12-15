// Package mechops holds persistence entities and closed enumerations for the
// highway mechanical/electrical operations domain (模块代号 mechops).
//
// The package is deliberately free of business logic: only table shapes,
// enum constants and the IsValidXxx/NormalizeXxx helpers that the biz layer
// reuses. See deliverables/架构设计文档-高速公路机电运维统一监控.md 5.1.
package mechops

import "strings"

// ---------------------------------------------------------------------------
// 六态状态机（HLD 7.1）
// ---------------------------------------------------------------------------

const (
	StatusOnline      = "online"
	StatusDegraded    = "degraded"
	StatusOffline     = "offline"
	StatusUnknown     = "unknown"
	StatusMaintenance = "maintenance"
	StatusRetired     = "retired"
)

// allStatuses is the closed 6-state set. Order matters only for display.
var allStatuses = []string{
	StatusOnline, StatusDegraded, StatusOffline,
	StatusUnknown, StatusMaintenance, StatusRetired,
}

// AllStatuses returns a copy of the closed 6-state set.
func AllStatuses() []string {
	out := make([]string, len(allStatuses))
	copy(out, allStatuses)
	return out
}

// IsValidStatus reports whether s is one of the 6 states.
func IsValidStatus(s string) bool {
	for _, v := range allStatuses {
		if s == v {
			return true
		}
	}
	return false
}

// NormalizeStatus lowercases and trims s; unknown values collapse to unknown.
func NormalizeStatus(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if IsValidStatus(s) {
		return s
	}
	return StatusUnknown
}

// IsTerminalStatus reports whether the state stops participating in alerting
// and availability statistics.
func IsTerminalStatus(s string) bool { return s == StatusRetired }

// ---------------------------------------------------------------------------
// 三个正交维度
// ---------------------------------------------------------------------------

const (
	ReachabilityReachable   = "reachable"
	ReachabilityUnreachable = "unreachable"
	ReachabilityUnknown     = "unknown"
)

const (
	HealthHealthy   = "healthy"
	HealthDegraded  = "degraded"
	HealthUnhealthy = "unhealthy"
	HealthUnknown   = "unknown"
)

const (
	AvailabilityAvailable   = "available"
	AvailabilityPartial     = "partial"
	AvailabilityUnavailable = "unavailable"
	AvailabilityUnknown     = "unknown"
)

func IsValidReachability(v string) bool {
	switch v {
	case ReachabilityReachable, ReachabilityUnreachable, ReachabilityUnknown:
		return true
	}
	return false
}

func IsValidHealth(v string) bool {
	switch v {
	case HealthHealthy, HealthDegraded, HealthUnhealthy, HealthUnknown:
		return true
	}
	return false
}

func IsValidAvailability(v string) bool {
	switch v {
	case AvailabilityAvailable, AvailabilityPartial, AvailabilityUnavailable, AvailabilityUnknown:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// 资源类型分类 / 点位类型 / 状态来源
// ---------------------------------------------------------------------------

const (
	CategoryITInfra     = "it_infra"
	CategoryFieldDevice = "field_device"
	CategoryFacility    = "facility"
)

const (
	SiteTypeSection          = "section"
	SiteTypeManagementOffice = "management_office"
	SiteTypeTollStation      = "toll_station"
	SiteTypeTunnel           = "tunnel"
	SiteTypeMachineRoom      = "machine_room"
	SiteTypeStake            = "stake"
	SiteTypeLane             = "lane"
	SiteTypeCabinet          = "cabinet"
)

func IsValidSiteType(v string) bool {
	switch v {
	case SiteTypeSection, SiteTypeManagementOffice, SiteTypeTollStation,
		SiteTypeTunnel, SiteTypeMachineRoom, SiteTypeStake, SiteTypeLane, SiteTypeCabinet:
		return true
	}
	return false
}

const (
	SourceEdgeSample = "edge_sample"
	SourceSNMP       = "snmp"
	SourceHTTPProbe  = "http_probe"
	SourceManual     = "manual"
	SourceDerived    = "derived"
)

func IsValidStatusSource(v string) bool {
	switch v {
	case SourceEdgeSample, SourceSNMP, SourceHTTPProbe, SourceManual, SourceDerived:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// 8 种基准协议（v0.4 冻结枚举，与 SRS FR-203 / HLD 4.3 一致）
// ---------------------------------------------------------------------------

const (
	ProtocolSNMP             = "snmp"
	ProtocolICMP             = "icmp"
	ProtocolHTTPProbe        = "http_probe"
	ProtocolONVIF            = "onvif"
	ProtocolGB28181          = "gb28181"
	ProtocolModbusTCP        = "modbus_tcp"
	ProtocolSerialDryContact = "serial_drycontact"
	ProtocolAgentProm        = "agent_prom"
)

var allProtocols = []string{
	ProtocolSNMP, ProtocolICMP, ProtocolHTTPProbe, ProtocolONVIF,
	ProtocolGB28181, ProtocolModbusTCP, ProtocolSerialDryContact, ProtocolAgentProm,
}

// AllProtocols returns a copy of the closed 8-protocol set.
func AllProtocols() []string {
	out := make([]string, len(allProtocols))
	copy(out, allProtocols)
	return out
}

// IsValidProtocol reports whether p belongs to the 8-protocol closed set.
func IsValidProtocol(p string) bool {
	for _, v := range allProtocols {
		if p == v {
			return true
		}
	}
	return false
}

// allowedProtocolsByType is the single source of truth for
// "which benchmark protocol may a **built-in** resource type bind" (SRS 3.10.1
// / S-16).
//
// The 13 entries are the PRD 3.1 built-in resource types. The last four
// (lane_device / gantry_device / power_device / service_area_device) are the
// S0 additions: a highway's 车道/门架/供配电/服务区 equipment is not a tunnel
// device, and lumping them under tunnel_device made both the type catalog and
// the FA templates wrong.
//
// ⚠️ 这张表只约束**内置 13 类**。表外的名字是运营自建的类型（FR-101
// `POST /resource-types`），它们不再被这张表拦住 —— 理由见 ProtocolAllowed。
var allowedProtocolsByType = map[string][]string{
	"server":              {ProtocolAgentProm, ProtocolICMP, ProtocolSNMP},
	"database":            {ProtocolAgentProm, ProtocolICMP},
	"middleware":          {ProtocolHTTPProbe, ProtocolAgentProm, ProtocolICMP},
	"business_app":        {ProtocolHTTPProbe, ProtocolAgentProm},
	"camera":              {ProtocolONVIF, ProtocolGB28181, ProtocolICMP},
	"vms":                 {ProtocolModbusTCP, ProtocolICMP},
	"tunnel_device":       {ProtocolModbusTCP, ProtocolSerialDryContact, ProtocolSNMP},
	"network_device":      {ProtocolSNMP, ProtocolICMP},
	"datacenter_env":      {ProtocolModbusTCP, ProtocolSNMP, ProtocolSerialDryContact},
	"lane_device":         {ProtocolModbusTCP, ProtocolSNMP, ProtocolICMP},
	"gantry_device":       {ProtocolSNMP, ProtocolHTTPProbe, ProtocolICMP},
	"power_device":        {ProtocolModbusTCP, ProtocolSNMP, ProtocolSerialDryContact},
	"service_area_device": {ProtocolSNMP, ProtocolHTTPProbe, ProtocolICMP},
}

// AllowedProtocols returns the protocols a resource type may bind.
//
// 内置 13 类：返回该类的白名单（拷贝）。
// 自定义类型（表外）：返回**全部 8 个基准协议** —— 见 ProtocolAllowed 的说明。
func AllowedProtocols(resourceType string) []string {
	src, ok := allowedProtocolsByType[resourceType]
	if !ok {
		// 自定义类型不限制协议（D-04）。返回 8 协议全集而不是 nil：调用方
		// （校验、UI 下拉、契约表单）拿 nil 会当成"这个类型什么都不支持"。
		return AllProtocols()
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

// ProtocolAllowed reports whether resourceType may bind protocol.
//
// 内置 13 类按 allowedProtocolsByType 严格判定（一个不多、一个不少）。
//
// **自定义（非内置）类型不限制协议**，只要 protocol 落在 8 个基准协议的闭集里。
// 这是 D-04 的修复：原来 `allowedProtocolsByType[未知类型]` 返回 nil →
// ProtocolAllowed 恒 false，于是"新建类型 + 契约"这条 FR-101 验收链路断在
// 第一步（`POST /data-contracts` 400 `protocol "snmp" is not allowed for type
// "acc_a_type_01"`），FR-906「新增设备类型零代码」也随之不成立。
//
// 为什么对自定义类型放开而不是给类型表加 allowed_protocols_json 列：
//   - 新增类型的人**不可能**在没有任何默认值的情况下填对一张白名单 —— 白名单
//     的默认值本来就得是"全集"，落一列只是把同一个默认值搬进 schema（还要动
//     一张表 + 种子迁移 + 校验）。
//   - 白名单的收益是"防止把 server 配成 modbus"这类**内置类型**的错配（它们的
//     协议集是行业常识，代码里写死是对的）。自定义类型的语义只有定义它的人
//     知道，代码没有资格替他决定 —— 那是零代码新增类型的对立面。
//
// 代价（如实记）：一个拼错的内置类型名（`camra`）会被当成自定义类型而放行任何
// 协议。这一层由 `POST /resource-types` 的类型名唯一键与 `GET /resource-types`
// 的清单兜住（建资源时类型必须已存在，见 resource_uc.go 的类型存在性校验），
// 所以脏名字进不到这里来。
func ProtocolAllowed(resourceType, protocol string) bool {
	src, ok := allowedProtocolsByType[resourceType]
	if !ok {
		// 自定义类型：8 协议闭集内的都允许（闭集本身仍是硬约束 —— 一个从
		// 未定义过的协议串不能因为"类型是自定义的"就混进来）。
		return IsValidProtocol(protocol)
	}
	for _, p := range src {
		if p == protocol {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 四级告警与工单状态机
// ---------------------------------------------------------------------------

const (
	LevelP1 = "P1"
	LevelP2 = "P2"
	LevelP3 = "P3"
	LevelP4 = "P4"
)

var allLevels = []string{LevelP1, LevelP2, LevelP3, LevelP4}

// AllLevelCodes returns P1..P4.
func AllLevelCodes() []string {
	out := make([]string, len(allLevels))
	copy(out, allLevels)
	return out
}

// IsValidLevelCode reports whether c is P1..P4.
func IsValidLevelCode(c string) bool {
	for _, v := range allLevels {
		if c == v {
			return true
		}
	}
	return false
}

// SeverityForLevel maps the 4-level ops priority onto the existing 3-level
// AlertSeverity enum (C-02: the enum itself never changes).
func SeverityForLevel(level string) string {
	switch level {
	case LevelP1, LevelP2:
		return "critical"
	case LevelP3:
		return "warning"
	default:
		return "info"
	}
}

// LevelForSeverity is the reverse mapping used when seeding from a mirror rule.
func LevelForSeverity(sev string) string {
	switch sev {
	case "critical":
		return LevelP2
	case "warning":
		return LevelP3
	default:
		return LevelP4
	}
}

// PriorityForLevel returns the sort priority written into labels.mechops_priority.
func PriorityForLevel(level string) int {
	switch level {
	case LevelP1:
		return 1
	case LevelP2:
		return 2
	case LevelP3:
		return 3
	default:
		return 4
	}
}

// 工单状态机（HLD 7.4，唯一口径）。reopened 是事件类型，不是状态。
const (
	OrderPending    = "pending"
	OrderAssigned   = "assigned"
	OrderProcessing = "processing"
	OrderResolved   = "resolved"
	OrderClosed     = "closed"
	OrderCancelled  = "cancelled"
	OrderEscalated  = "escalated"
)

var allOrderStatuses = []string{
	OrderPending, OrderAssigned, OrderProcessing,
	OrderResolved, OrderClosed, OrderCancelled, OrderEscalated,
}

// AllOrderStatuses returns the closed work-order state set.
func AllOrderStatuses() []string {
	out := make([]string, len(allOrderStatuses))
	copy(out, allOrderStatuses)
	return out
}

// IsValidOrderStatus reports whether s is a work-order state.
func IsValidOrderStatus(s string) bool {
	for _, v := range allOrderStatuses {
		if s == v {
			return true
		}
	}
	return false
}

// 工单事件类型（与 HLD 7.4 一致，共 11 项）。
const (
	WOEventCreated      = "created"
	WOEventAssigned     = "assigned"
	WOEventAcknowledged = "acknowledged"
	WOEventEscalated    = "escalated"
	WOEventNote         = "note"
	// WOEventAction 是 FR-404 二期（处置动作）遗留的事件类型，**只读兼容**。
	//
	// PRD-001 §2.3.2 删掉了它唯一的产出点（`POST /orders/{id}/actions` /
	// `RunOrderAction`），但 `mechops_work_order_events` 是 append-only 事实日志：
	// 历史行 `event_type='action'` 必须仍然被判为合法（`IsValidWOEventType` 的
	// 那一支保留），否则读路径与校验会把它当脏数据。
	WOEventAction    = "action"
	WOEventResolved  = "resolved"
	WOEventClosed    = "closed"
	WOEventReopened  = "reopened"
	WOEventCancelled = "cancelled"
	// WOEventPartIssued 是第 11 类工单事件（T-55）：一次备件领用出库。
	//
	// 它不是状态流转，from_status == to_status（沿用 note / action 的形状），
	// 事实全在 payload_json：{spare_part_id, qty, location_id}。挂在工单上而不是
	// 新开一张"领用流水表"，是因为领用必须关联工单（T-37 验收原文），
	// 而 mechops_work_order_events 已经是 append-only 的事实日志。
	WOEventPartIssued = "part_issued"
)

// IsValidWOEventType reports whether t is one of the 11 work-order events.
func IsValidWOEventType(t string) bool {
	switch t {
	case WOEventCreated, WOEventAssigned, WOEventAcknowledged, WOEventEscalated,
		WOEventNote, WOEventAction, WOEventResolved, WOEventClosed,
		WOEventReopened, WOEventCancelled, WOEventPartIssued:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// 视图模板作用域与工单事件来源
// ---------------------------------------------------------------------------

const (
	ViewScopeScreen       = "screen"
	ViewScopeOverview     = "overview"
	ViewScopeResourceType = "resource_type"
	ViewScopeDetail       = "detail"
	ViewScopeDiagnosis    = "diagnosis"
)

// IsValidViewScope reports whether s is a supported view scope.
func IsValidViewScope(s string) bool {
	switch s {
	case ViewScopeScreen, ViewScopeOverview, ViewScopeResourceType, ViewScopeDetail, ViewScopeDiagnosis:
		return true
	}
	return false
}

const (
	EventSourceUI    = "ui"
	EventSourceAPI   = "api"
	EventSourceSkill = "skill"
	// EventSourceSystem 是"没有人在场"的写入方（T-30）：超时自动升级。
	//
	// 为什么必须是一个新取值而不是复用 api：升级事件要在详情页/审计里能被一眼
	// 认出"这不是谁按的按钮"。配套约定：这类事件的 actor_id 为 NULL（不是 0，
	// 0 不是合法用户 id），actor_name 写 "system"。
	EventSourceSystem = "system"
)
