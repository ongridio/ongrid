package mechops

import (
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

// Resource is one managed asset. resource_code is the business unique key;
// resource_type joins the catalog table; site_code / section_code / dom are
// denormalised from the site row so metric labels and domain filters never
// need a join (HLD 5.1.3).
type Resource struct {
	ID              uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ResourceCode    string                `gorm:"column:resource_code;size:128;not null;uniqueIndex:uk_res_code,priority:1" json:"resource_code"`
	Name            string                `gorm:"column:name;size:255;not null;index:idx_res_name" json:"name"`
	ResourceType    string                `gorm:"column:resource_type;size:64;not null;index:idx_res_type_status,priority:1;index:idx_res_subtype,priority:1" json:"resource_type"`
	Subtype         string                `gorm:"column:subtype;size:64;not null;default:'';index:idx_res_subtype,priority:2" json:"subtype"`
	SiteID          uint64                `gorm:"column:site_id;not null;index:idx_res_site" json:"site_id"`
	SiteCode        string                `gorm:"column:site_code;size:64;not null" json:"site_code"`
	SectionCode     string                `gorm:"column:section_code;size:64;not null;index:idx_res_section,priority:1;index:idx_res_stake,priority:1" json:"section_code"`
	Dom             string                `gorm:"column:dom;size:64;not null;index:idx_res_dom" json:"dom"`
	EdgeID          *uint64               `gorm:"column:edge_id;index:idx_res_edge" json:"edge_id,omitempty"`
	DeviceID        *uint64               `gorm:"column:device_id;index:idx_res_device" json:"device_id,omitempty"`
	NodeID          *uint64               `gorm:"column:node_id;index:idx_res_node" json:"node_id,omitempty"`
	CollectTargetID *uint64               `gorm:"column:collect_target_id" json:"collect_target_id,omitempty"`
	Status          string                `gorm:"column:status;size:16;not null;default:unknown;index:idx_res_type_status,priority:2;index:idx_res_status_seen,priority:1;index:idx_res_subtype,priority:3;index:idx_res_section,priority:2" json:"status"`
	Reachability    string                `gorm:"column:reachability;size:16;not null;default:unknown" json:"reachability"`
	Health          string                `gorm:"column:health;size:16;not null;default:unknown" json:"health"`
	Availability    string                `gorm:"column:availability;size:16;not null;default:unknown" json:"availability"`
	LastSeenAt      *time.Time            `gorm:"column:last_seen_at;index:idx_res_status_seen,priority:2" json:"last_seen_at,omitempty"`
	IP              string                `gorm:"column:ip;size:64;not null;default:''" json:"ip"`
	Port            *int                  `gorm:"column:port" json:"port,omitempty"`
	Protocol        string                `gorm:"column:protocol;size:32;not null;default:''" json:"protocol"`
	CredentialRef   string                `gorm:"column:credential_ref;size:128;not null;default:''" json:"credential_ref"`
	Vendor          string                `gorm:"column:vendor;size:64;not null;default:''" json:"vendor"`
	Model           string                `gorm:"column:model;size:64;not null;default:''" json:"model"`
	SerialNo        string                `gorm:"column:serial_no;size:128;not null;default:''" json:"serial_no"`
	InstallDate     *time.Time            `gorm:"column:install_date;type:date" json:"install_date,omitempty"`
	WarrantyUntil   *time.Time            `gorm:"column:warranty_until;type:date" json:"warranty_until,omitempty"`
	OwnerTeam       string                `gorm:"column:owner_team;size:64;not null;default:''" json:"owner_team"`
	MaintenanceVendor string              `gorm:"column:maintenance_vendor;size:128;not null;default:''" json:"maintenance_vendor"`
	StakeNumber     string                `gorm:"column:stake_number;size:32;not null;default:'';index:idx_res_stake,priority:2" json:"stake_number"`
	LabelsJSON      string                `gorm:"column:labels_json;type:text;not null" json:"labels_json"`
	PropsJSON       string                `gorm:"column:props_json;type:text;not null" json:"props_json"`
	Enabled         bool                  `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt       time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt       time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt       *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker    soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_res_code,priority:2" json:"-"`
}

func (Resource) TableName() string { return "mechops_resources" }
