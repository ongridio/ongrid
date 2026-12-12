package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// RuleTemplate is the config-driven alert rule blueprint. One template always
// compiles to exactly one alert_rules row (enabled=false mirror); evaluation
// is performed by the mechops evaluator (HLD 5.1.10.1/5.1.10.2).
type RuleTemplate struct {
	ID                   uint64  `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TemplateCode         string  `gorm:"column:template_code;size:64;not null;uniqueIndex:uk_rule_code,priority:1" json:"template_code"`
	NameZh               string  `gorm:"column:name_zh;size:128;not null" json:"name_zh"`
	NameEn               string  `gorm:"column:name_en;size:128;not null;default:''" json:"name_en"`
	ResourceType         string  `gorm:"column:resource_type;size:64;not null;index:idx_rule_type,priority:1" json:"resource_type"`
	LevelCode            string  `gorm:"column:level_code;size:8;not null;index:idx_rule_level" json:"level_code"`
	MetricName           string  `gorm:"column:metric_name;size:128;not null;default:''" json:"metric_name"`
	ExprTemplate         string  `gorm:"column:expr_template;type:text;not null" json:"expr_template"`
	ConditionJSON        string  `gorm:"column:condition_json;type:text;not null" json:"condition_json"`
	EvalWindowSeconds    int     `gorm:"column:eval_window_seconds;not null;default:0" json:"eval_window_seconds"`
	ForDurationSeconds   int     `gorm:"column:for_duration_seconds;not null;default:0" json:"for_duration_seconds"`
	DebounceSeconds      int     `gorm:"column:debounce_seconds;not null;default:0" json:"debounce_seconds"`
	JoinMode             string  `gorm:"column:join_mode;size:8;not null;default:all" json:"join_mode"`
	SuppressKey          string  `gorm:"column:suppress_key;size:128;not null;default:'';index:idx_rule_suppress" json:"suppress_key"`
	MappedSeverity       string  `gorm:"column:mapped_severity;size:16;not null;default:warning" json:"mapped_severity"`
	NotifyChannelIDsJSON string  `gorm:"column:notify_channel_ids_json;type:text;not null" json:"notify_channel_ids_json"`
	AnnotationsJSON      string  `gorm:"column:annotations_json;type:text;not null" json:"annotations_json"`
	RunbookRef           string  `gorm:"column:runbook_ref;size:255;not null;default:''" json:"runbook_ref"`
	DefaultActionsJSON   string  `gorm:"column:default_actions_json;type:text;not null" json:"default_actions_json"`
	GeneratedRuleID      *uint64 `gorm:"column:generated_rule_id;uniqueIndex:uk_rule_generated" json:"generated_rule_id,omitempty"`
	ScopeType            string  `gorm:"column:scope_type;size:16;not null;default:global" json:"scope_type"`
	// 生命周期三列（FR-403 / T-19）。
	//
	// ⚠️ 这三列**只能**由 store.SetRuleStage 写（一条只带这三列的窄 UPDATE）。
	// store.UpdateRuleTemplate 的 Select 列表里刻意没有它们：那条路径是"规则编辑器
	// 保存"，如果把生命周期列也写回去，改一次阈值就会把 active 的规则打回 candidate，
	// 等于每次调参都要重新走 2 周影子期。
	//
	// StageEnteredAt 为 NULL 表示"从未进入过任何阶段"：NextStage 对零值时间不推进
	// （宁可等一次人工确认，也不要凭空值算出"已经满两周"）。
	LifecycleStage string                `gorm:"column:lifecycle_stage;size:16;not null;default:candidate" json:"lifecycle_stage"`
	StageEnteredAt *time.Time            `gorm:"column:stage_entered_at" json:"stage_entered_at,omitempty"`
	StageReason    string                `gorm:"column:stage_reason;size:128;not null;default:''" json:"stage_reason"`
	Enabled        bool                  `gorm:"column:enabled;not null;default:true;index:idx_rule_type,priority:2" json:"enabled"`
	Version        int                   `gorm:"column:version;not null;default:1" json:"version"`
	CreatedBy      uint64                `gorm:"column:created_by;not null;default:0" json:"created_by"`
	CreatedAt      time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt      time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt      *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker   soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_rule_code,priority:2" json:"-"`
}

func (RuleTemplate) TableName() string { return "mechops_rule_templates" }

// AlertScope is the incident domain projection shadow table. alert_incidents
// has no dom column, so /alerts and diagnose queries INNER JOIN this table
// (fail-closed: unprojected ⇒ invisible).
type AlertScope struct {
	ID                uint64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	IncidentID        uint64     `gorm:"column:incident_id;not null;uniqueIndex:uk_scope_incident" json:"incident_id"`
	Dom               string     `gorm:"column:dom;size:64;not null;index:idx_scope_dom,priority:1" json:"dom"`
	SectionCode       string     `gorm:"column:section_code;size:64;not null;default:'';index:idx_scope_section,priority:1" json:"section_code"`
	SiteCode          string     `gorm:"column:site_code;size:64;not null;default:''" json:"site_code"`
	PrimaryResourceID uint64     `gorm:"column:primary_resource_id;not null;index:idx_scope_res" json:"primary_resource_id"`
	ResourceType      string     `gorm:"column:resource_type;size:64;not null;default:'';index:idx_scope_type,priority:1" json:"resource_type"`
	Subtype           string     `gorm:"column:subtype;size:64;not null;default:''" json:"subtype"`
	LevelCode         string     `gorm:"column:level_code;size:8;not null;default:P3" json:"level_code"`
	Priority          int        `gorm:"column:priority;not null;default:3;index:idx_scope_dom,priority:3" json:"priority"`
	Status            string     `gorm:"column:status;size:16;not null;default:open;index:idx_scope_dom,priority:2;index:idx_scope_section,priority:2;index:idx_scope_type,priority:2" json:"status"`
	FirstFiredAt      *time.Time `gorm:"column:first_fired_at;index:idx_scope_time" json:"first_fired_at,omitempty"`
	ResolvedAt        *time.Time `gorm:"column:resolved_at" json:"resolved_at,omitempty"`
	CreatedAt         time.Time  `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt         time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

func (AlertScope) TableName() string { return "mechops_alert_scope" }

// CompiledRule is the deterministic output of rule_compile.Compile. Every
// field maps 1:1 onto an alert_rules column (HLD 5.1.10.1) and is compared
// byte-for-byte by the preview ≡ instantiate assertion.
type CompiledRule struct {
	RuleKey              string `json:"rule_key"`
	Kind                 string `json:"kind"`
	Name                 string `json:"name"`
	SourceType           string `json:"source_type"`
	JoinMode             string `json:"join_mode"`
	Expr                 string `json:"expr"`
	ConditionsJSON       string `json:"conditions_json"`
	Severity             string `json:"severity"`
	LabelsJSON           string `json:"labels_json"`
	AnnotationsJSON      string `json:"annotations_json"`
	NotifyChannelIDsJSON string `json:"notify_channel_ids_json"`
	NotifyWindowSeconds  int    `json:"notify_window_seconds"`
	NotifyMinFires       int    `json:"notify_min_fires"`
	ScopeType            string `json:"scope_type"`
	Enabled              bool   `json:"enabled"`
	RunbookURL           string `json:"runbook_url"`
}
