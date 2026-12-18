package mechops

import (
	"strings"
	"time"

	"gorm.io/plugin/soft_delete"
)

// Site is one node of the site tree: 集团 → 路段 → 管理处 → 收费站/隧道/机房 →
// 桩号/车道/机柜. dom carries the casbin data-level authorization domain
// (C-04: no tenant_id column is introduced).
type Site struct {
	ID           uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	SiteCode     string                `gorm:"column:site_code;size:64;not null;uniqueIndex:uk_sites_code,priority:1" json:"site_code"`
	NameZh       string                `gorm:"column:name_zh;size:128;not null" json:"name_zh"`
	NameEn       string                `gorm:"column:name_en;size:128;not null;default:''" json:"name_en"`
	SiteType     string                `gorm:"column:site_type;size:32;not null;index:idx_sites_type,priority:1" json:"site_type"`
	ParentID     *uint64               `gorm:"column:parent_id;index:idx_sites_parent" json:"parent_id,omitempty"`
	SectionCode  string                `gorm:"column:section_code;size:64;not null;index:idx_sites_section;index:idx_sites_stake,priority:1;index:idx_sites_route,priority:1" json:"section_code"`
	StakeNumber  string                `gorm:"column:stake_number;size:32;not null;default:'';index:idx_sites_stake,priority:2" json:"stake_number"`
	RouteSeq     *int                  `gorm:"column:route_seq;index:idx_sites_route,priority:2" json:"route_seq,omitempty"`
	Dom          string                `gorm:"column:dom;size:64;not null;index:idx_sites_dom" json:"dom"`
	LayoutX      *float64              `gorm:"column:layout_x;type:decimal(6,4)" json:"layout_x,omitempty"`
	LayoutY      *float64              `gorm:"column:layout_y;type:decimal(6,4)" json:"layout_y,omitempty"`
	GeoJSON      string                `gorm:"column:geo_json;type:text" json:"geo_json,omitempty"`
	PropsJSON    string                `gorm:"column:props_json;type:text;not null" json:"props_json"`
	Enabled      bool                  `gorm:"column:enabled;not null;default:true;index:idx_sites_type,priority:2" json:"enabled"`
	SortOrder    int                   `gorm:"column:sort_order;not null;default:0" json:"sort_order"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_sites_code,priority:2" json:"-"`
}

func (Site) TableName() string { return "mechops_sites" }

// ---------------------------------------------------------------------------
// 资源生命周期（FR-102，六态，与功能体状态分开）
//
// 生命周期回答「这台设备处在采购到退役的哪一步」，与 status（在线/离线）和
// 功能体 state 都是不同的维度：一台 retired 设备可以仍然 online（还没拆），
// 一台 planning 设备根本不会有状态快照。只有 retired 影响统计口径 —— 它不进
// 功能体可用率分母（PRD 3.1「retired 设备不参与功能体可用率」）。
// ---------------------------------------------------------------------------

const (
	// LifecyclePlanning 规划中：已立项未采购。
	LifecyclePlanning = "planning"
	// LifecyclePurchased 已采购：到货未安装。
	LifecyclePurchased = "purchased"
	// LifecycleInstalled 已安装：上架未投运。
	LifecycleInstalled = "installed"
	// LifecycleInService 在役（默认）。
	LifecycleInService = "in_service"
	// LifecycleMaintenance 检修：计划检修窗口内。
	LifecycleMaintenance = "maintenance"
	// LifecycleRetired 退役：终态，不进可用率分母。
	LifecycleRetired = "retired"
)

// allLifecycleStates is the closed 6-state lifecycle set.
var allLifecycleStates = []string{
	LifecyclePlanning, LifecyclePurchased, LifecycleInstalled,
	LifecycleInService, LifecycleMaintenance, LifecycleRetired,
}

// AllLifecycleStates returns a copy of the 6-state lifecycle set.
func AllLifecycleStates() []string {
	out := make([]string, len(allLifecycleStates))
	copy(out, allLifecycleStates)
	return out
}

// IsValidLifecycleState reports whether s is one of the 6 lifecycle states.
func IsValidLifecycleState(s string) bool {
	for _, v := range allLifecycleStates {
		if s == v {
			return true
		}
	}
	return false
}

// NormalizeLifecycleState lowercases and trims s; empty collapses to
// in_service (the migration default, so an old row behaves exactly as before
// this column existed), unknown values are returned unchanged for the caller
// to reject.
func NormalizeLifecycleState(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return LifecycleInService
	}
	return s
}

// LifecycleTransitionAllowed reports whether old → next is a legal lifecycle
// move. Forward-only progress (planning → purchased → installed → in_service),
// in_service ↔ maintenance, and any non-retired state → retired; retired is
// terminal. Anything else is a 409 at the use-case layer.
//
// The table is data, not code: adding a state means adding a row here.
var lifecycleTransitions = map[string][]string{
	LifecyclePlanning:    {LifecyclePurchased, LifecycleRetired},
	LifecyclePurchased:   {LifecycleInstalled, LifecycleRetired},
	LifecycleInstalled:   {LifecycleInService, LifecycleRetired},
	LifecycleInService:   {LifecycleMaintenance, LifecycleRetired},
	LifecycleMaintenance: {LifecycleInService, LifecycleRetired},
	LifecycleRetired:     {},
}

// LifecycleTransitionAllowed reports whether old → next is legal. A no-op move
// (old == next) is legal so a re-submitted form is idempotent.
func LifecycleTransitionAllowed(old, next string) bool {
	if old == "" {
		old = LifecycleInService
	}
	if old == next {
		return true
	}
	for _, v := range lifecycleTransitions[old] {
		if v == next {
			return true
		}
	}
	return false
}

// Resource is one managed asset. resource_code is the business unique key;
// resource_type joins the catalog table; site_code / section_code / dom are
// denormalised from the site row so metric labels and domain filters never
// need a join (HLD 5.1.3).
type Resource struct {
	ID                uint64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ResourceCode      string     `gorm:"column:resource_code;size:128;not null;uniqueIndex:uk_res_code,priority:1" json:"resource_code"`
	Name              string     `gorm:"column:name;size:255;not null;index:idx_res_name" json:"name"`
	ResourceType      string     `gorm:"column:resource_type;size:64;not null;index:idx_res_type_status,priority:1;index:idx_res_subtype,priority:1" json:"resource_type"`
	Subtype           string     `gorm:"column:subtype;size:64;not null;default:'';index:idx_res_subtype,priority:2" json:"subtype"`
	SiteID            uint64     `gorm:"column:site_id;not null;index:idx_res_site" json:"site_id"`
	SiteCode          string     `gorm:"column:site_code;size:64;not null" json:"site_code"`
	SectionCode       string     `gorm:"column:section_code;size:64;not null;index:idx_res_section,priority:1;index:idx_res_stake,priority:1" json:"section_code"`
	Dom               string     `gorm:"column:dom;size:64;not null;index:idx_res_dom" json:"dom"`
	EdgeID            *uint64    `gorm:"column:edge_id;index:idx_res_edge" json:"edge_id,omitempty"`
	DeviceID          *uint64    `gorm:"column:device_id;index:idx_res_device" json:"device_id,omitempty"`
	NodeID            *uint64    `gorm:"column:node_id;index:idx_res_node" json:"node_id,omitempty"`
	CollectTargetID   *uint64    `gorm:"column:collect_target_id" json:"collect_target_id,omitempty"`
	Status            string     `gorm:"column:status;size:16;not null;default:unknown;index:idx_res_type_status,priority:2;index:idx_res_status_seen,priority:1;index:idx_res_subtype,priority:3;index:idx_res_section,priority:2" json:"status"`
	Reachability      string     `gorm:"column:reachability;size:16;not null;default:unknown" json:"reachability"`
	Health            string     `gorm:"column:health;size:16;not null;default:unknown" json:"health"`
	Availability      string     `gorm:"column:availability;size:16;not null;default:unknown" json:"availability"`
	LastSeenAt        *time.Time `gorm:"column:last_seen_at;index:idx_res_status_seen,priority:2" json:"last_seen_at,omitempty"`
	IP                string     `gorm:"column:ip;size:64;not null;default:''" json:"ip"`
	Port              *int       `gorm:"column:port" json:"port,omitempty"`
	Protocol          string     `gorm:"column:protocol;size:32;not null;default:''" json:"protocol"`
	CredentialRef     string     `gorm:"column:credential_ref;size:128;not null;default:''" json:"credential_ref"`
	Vendor            string     `gorm:"column:vendor;size:64;not null;default:''" json:"vendor"`
	Model             string     `gorm:"column:model;size:64;not null;default:''" json:"model"`
	SerialNo          string     `gorm:"column:serial_no;size:128;not null;default:''" json:"serial_no"`
	InstallDate       *time.Time `gorm:"column:install_date;type:date" json:"install_date,omitempty"`
	WarrantyUntil     *time.Time `gorm:"column:warranty_until;type:date" json:"warranty_until,omitempty"`
	OwnerTeam         string     `gorm:"column:owner_team;size:64;not null;default:''" json:"owner_team"`
	MaintenanceVendor string     `gorm:"column:maintenance_vendor;size:128;not null;default:''" json:"maintenance_vendor"`
	// 现场扫码痕迹（FR-106 / T-56）。
	//
	// LastScannedBy 存的是**平台用户的十进制字符串**（biz.FieldUserID(sc)），
	// 不是企微 userid：架构师点名的坑是同一条记录两种写法 —— 写侧存 "zhangsan"、
	// 读侧比对 strconv.FormatUint(Scope.UserID) 会永远不相等且不报错，现场端
	// 会"看不到自己刚扫过的设备"，还查不出原因。写侧（T-25）也必须用同一个函数。
	LastScannedBy string     `gorm:"column:last_scanned_by;size:64;not null;default:'';index:idx_res_scanned" json:"last_scanned_by"`
	LastScannedAt *time.Time `gorm:"column:last_scanned_at" json:"last_scanned_at,omitempty"`
	// DataContractID binds the asset to the data contract it was commissioned
	// with (FR-101). Nil = "no contract bound"; the collection gate then falls
	// back to (resource_type, vendor, model) lookup.
	DataContractID *uint64 `gorm:"column:data_contract_id;index:idx_res_contract" json:"data_contract_id,omitempty"`
	// LifecycleState is the FR-102 six-state ledger lifecycle. The default is
	// deliberately in_service so every pre-existing row keeps its old meaning
	// (an asset that was in the ledger was, by definition, in service).
	LifecycleState string `gorm:"column:lifecycle_state;size:16;not null;default:in_service;index:idx_res_lifecycle" json:"lifecycle_state"`
	// Manufacturer is the FR-704 five-dimension supplier key. vendor is the
	// commercial supplier, manufacturer is who built the device; they differ
	// often enough (OEM vs integrator) to keep both.
	Manufacturer string `gorm:"column:manufacturer;size:64;not null;default:''" json:"manufacturer"`
	StakeNumber  string `gorm:"column:stake_number;size:32;not null;default:'';index:idx_res_stake,priority:2" json:"stake_number"`
	LabelsJSON   string `gorm:"column:labels_json;type:text;not null" json:"labels_json"`
	PropsJSON    string `gorm:"column:props_json;type:text;not null" json:"props_json"`
	// -----------------------------------------------------------------------
	// FR-108 省标元数据（PD-02：resource_code 是省标拼接主码
	// `{system}-{equ_code}-{equ_position_code}-{seq4}`，原平台编码保留为
	// legacy_code）。
	//
	// 四列都带 NOT NULL DEFAULT ''：滚动发布安全 —— 旧进程不读它们，新进程跑
	// 旧库时 AutoMigrate 直接补列且存量行读出来是空串而不是 NULL。
	//
	// 三处**映射而不是新列**（避免同一件事两个真相源）：
	//
	//	serial_number（PRD 名称）→ 复用上面的 serial_no
	//	stake（PRD 名称）        → 复用上面的 stake_number
	//	props_json               → 已存在，只增扩展项协议
	//
	// std_status（1 正常 / 2 故障 / 3 报废）**不落库**：它由 lifecycle_state +
	// status 派生（biz.DeriveStdStatus），落库就等于维护第二个状态源 —— 那张
	// 派生表一定会和事实表漂开，而 AGENTS.md 明确禁止第二状态源。
	// -----------------------------------------------------------------------
	LegacyCode        string   `gorm:"column:legacy_code;size:128;not null;default:'';index:idx_res_legacy_code" json:"legacy_code"`
	EquipNameCode     string   `gorm:"column:equip_name_code;size:16;not null;default:'';index:idx_res_equip" json:"equip_name_code"`
	EquipPositionCode string   `gorm:"column:equip_position_code;size:16;not null;default:''" json:"equip_position_code"`
	EquipPosition     string   `gorm:"column:equip_position;size:128;not null;default:''" json:"equip_position"`
	Longitude         *float64 `gorm:"column:longitude;type:decimal(11,8)" json:"longitude,omitempty"`
	Latitude          *float64 `gorm:"column:latitude;type:decimal(11,8)" json:"latitude,omitempty"`
	// CodeState 是 FR-109 R-109-4 的"未审批赋码草稿"开关，缺省 approved：
	// 存量行与新普通新增都视为已批准，因此这条守卫对既有流程零行为变化。
	// 只有编码申请提交时建出的占位草稿（resource_code=PENDING-…）写 pending。
	CodeState string `gorm:"column:code_state;size:16;not null;default:approved;index:idx_res_code_state" json:"code_state"`
	// CodeRequestID 指向产生这条草稿的申请单（mechops_code_requests.id）。
	// 可空：非草稿资源没有申请单。
	CodeRequestID *uint64 `gorm:"column:code_request_id;index:idx_res_code_request" json:"code_request_id,omitempty"`
	// Read-model fields populated by ledger list/detail enrichment; never
	// persisted (gorm:"-"). Empty CollectState means "no live collect target".
	CollectState         string     `gorm:"-" json:"collect_state,omitempty"`
	CollectFailureReason string     `gorm:"-" json:"collect_failure_reason,omitempty"`
	CollectLastAt        *time.Time `gorm:"-" json:"collect_last_at,omitempty"`
	// StdStatus 是省标状态（FR-108 R-108-7：1 正常 / 2 故障 / 3 报废），**派生
	// 只读、不落库**（gorm:"-"，没有这一列）。由 biz.DeriveStdStatus 从
	// lifecycle_state + status 算出，在 list / 详情 / 扫码 / 导出响应里返回。
	// 声明在这里而不是另建 DTO：这些端点直接序列化 Resource 本体，而派生字段
	// 一旦不进这个结构，就必然有人另写一个 Map 版本（两份口径）。
	StdStatus    string                `gorm:"-" json:"std_status,omitempty"`
	Enabled      bool                  `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_res_code,priority:2" json:"-"`
}

func (Resource) TableName() string { return "mechops_resources" }
