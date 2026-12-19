package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// ResourceType is one row of the resource-type catalog (EP-1 carrier).
// `name` is the business primary key: server / database / middleware /
// business_app / camera / vms / tunnel_device / network_device /
// datacenter_env.
type ResourceType struct {
	ID             uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Name           string                `gorm:"column:name;size:64;not null;uniqueIndex:uk_rt_name,priority:1" json:"name"`
	DisplayNameZh  string                `gorm:"column:display_name_zh;size:128;not null" json:"display_name_zh"`
	DisplayNameEn  string                `gorm:"column:display_name_en;size:128;not null" json:"display_name_en"`
	Category       string                `gorm:"column:category;size:32;not null;index:idx_rt_category,priority:1" json:"category"`
	IconKey        string                `gorm:"column:icon_key;size:64;not null" json:"icon_key"`
	StatusSource   string                `gorm:"column:status_source;size:32;not null" json:"status_source"`
	DefaultProfile *uint64               `gorm:"column:default_collect_profile_id" json:"default_collect_profile_id,omitempty"`
	DefaultView    *uint64               `gorm:"column:default_view_template_id" json:"default_view_template_id,omitempty"`
	SpecSchemaJSON string                `gorm:"column:spec_schema_json;type:text;not null" json:"spec_schema_json"`
	SubtypeDefsJSON string               `gorm:"column:subtype_defs_json;type:text;not null" json:"subtype_defs_json"`
	Builtin        bool                  `gorm:"column:builtin;not null;default:false;index:idx_rt_builtin" json:"builtin"`
	Enabled        bool                  `gorm:"column:enabled;not null;default:true;index:idx_rt_category,priority:2" json:"enabled"`
	SortOrder      int                   `gorm:"column:sort_order;not null;default:0" json:"sort_order"`
	CreatedAt      time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt      time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt      *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker   soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_rt_name,priority:2" json:"-"`
}

func (ResourceType) TableName() string { return "mechops_resource_types" }

// MetricDef is the per-type metric dictionary. metric_name is always the
// full name mechops_<type>_<metric>; source_field is the short name emitted
// by the Edge adapter (HLD 5.1.4).
type MetricDef struct {
	ID             uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ResourceType   string                `gorm:"column:resource_type;size:64;not null;uniqueIndex:uk_metric,priority:1;index:idx_metric_type,priority:1" json:"resource_type"`
	MetricName     string                `gorm:"column:metric_name;size:128;not null;uniqueIndex:uk_metric,priority:2" json:"metric_name"`
	SourceField    string                `gorm:"column:source_field;size:64;not null" json:"source_field"`
	ValueType      string                `gorm:"column:value_type;size:16;not null" json:"value_type"`
	Unit           string                `gorm:"column:unit;size:32;not null;default:''" json:"unit"`
	Direction      string                `gorm:"column:direction;size:16;not null;default:higher_better" json:"direction"`
	ThresholdsJSON string                `gorm:"column:thresholds_json;type:text;not null" json:"thresholds_json"`
	Aggregation    string                `gorm:"column:aggregation;size:32;not null;default:''" json:"aggregation"`
	PromSelector   string                `gorm:"column:prom_selector;size:255;not null;default:''" json:"prom_selector"`
	Enabled        bool                  `gorm:"column:enabled;not null;default:true;index:idx_metric_type,priority:2" json:"enabled"`
	SortOrder      int                   `gorm:"column:sort_order;not null;default:0" json:"sort_order"`
	PropsJSON      string                `gorm:"column:props_json;type:text;not null" json:"props_json"`
	CreatedAt      time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt      time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt      *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker   soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_metric,priority:3" json:"-"`
}

func (MetricDef) TableName() string { return "mechops_metric_defs" }

// AlertLevel is the four-level ops priority catalog. Seeded at startup and
// read-only at runtime (FR-401, v0.9).
type AlertLevel struct {
	ID                  uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	LevelCode           string                `gorm:"column:level_code;size:8;not null;uniqueIndex:uk_level_code,priority:1" json:"level_code"`
	NameZh              string                `gorm:"column:name_zh;size:64;not null" json:"name_zh"`
	NameEn              string                `gorm:"column:name_en;size:64;not null" json:"name_en"`
	MappedSeverity      string                `gorm:"column:mapped_severity;size:16;not null;index:idx_level_severity" json:"mapped_severity"`
	Priority            int                   `gorm:"column:priority;not null;default:0" json:"priority"`
	ColorToken          string                `gorm:"column:color_token;size:32;not null" json:"color_token"`
	DefaultSLAMinutes   int                   `gorm:"column:default_sla_minutes;not null;default:60" json:"default_sla_minutes"`
	NotifyChannelsJSON  string                `gorm:"column:notify_channels_json;type:text;not null" json:"notify_channels_json"`
	EscalationPolicyJSON string               `gorm:"column:escalation_policy_json;type:text;not null" json:"escalation_policy_json"`
	Enabled             bool                  `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt           time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt           time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt           *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker        soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_level_code,priority:2" json:"-"`
}

func (AlertLevel) TableName() string { return "mechops_alert_levels" }

// ViewTemplate drives the big screen / overview / detail layouts (EP-4).
type ViewTemplate struct {
	ID                     uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TemplateCode           string                `gorm:"column:template_code;size:64;not null;uniqueIndex:uk_view_code,priority:1" json:"template_code"`
	NameZh                 string                `gorm:"column:name_zh;size:128;not null" json:"name_zh"`
	NameEn                 string                `gorm:"column:name_en;size:128;not null" json:"name_en"`
	Scope                  string                `gorm:"column:scope;size:32;not null;index:idx_view_scope,priority:1" json:"scope"`
	ResourceType           string                `gorm:"column:resource_type;size:64;not null;default:'';index:idx_view_scope,priority:2" json:"resource_type"`
	LayoutJSON             string                `gorm:"column:layout_json;type:text;not null" json:"layout_json"`
	PanelDefsJSON          string                `gorm:"column:panel_defs_json;type:text;not null" json:"panel_defs_json"`
	FilterSchemaJSON       string                `gorm:"column:filter_schema_json;type:text;not null" json:"filter_schema_json"`
	RefreshIntervalSeconds int                   `gorm:"column:refresh_interval_seconds;not null;default:15" json:"refresh_interval_seconds"`
	IconKey                string                `gorm:"column:icon_key;size:64;not null;default:layout-dashboard" json:"icon_key"`
	Enabled                bool                  `gorm:"column:enabled;not null;default:true;index:idx_view_scope,priority:3" json:"enabled"`
	Version                int                   `gorm:"column:version;not null;default:1" json:"version"`
	CreatedAt              time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt              time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt              *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker           soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_view_code,priority:2" json:"-"`
}

func (ViewTemplate) TableName() string { return "mechops_view_templates" }
