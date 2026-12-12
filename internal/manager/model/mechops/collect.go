package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// CollectProfile is a reusable collection template bound to a resource type.
type CollectProfile struct {
	ID              uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ProfileCode     string                `gorm:"column:profile_code;size:64;not null;uniqueIndex:uk_profile_code,priority:1" json:"profile_code"`
	Name            string                `gorm:"column:name;size:128;not null" json:"name"`
	ResourceType    string                `gorm:"column:resource_type;size:64;not null;index:idx_profile_type,priority:1" json:"resource_type"`
	AdapterKey      string                `gorm:"column:adapter_key;size:64;not null;index:idx_profile_adapter" json:"adapter_key"`
	Protocol        string                `gorm:"column:protocol;size:32;not null" json:"protocol"`
	IntervalSeconds int                   `gorm:"column:interval_seconds;not null;default:60" json:"interval_seconds"`
	TimeoutMS       int                   `gorm:"column:timeout_ms;not null;default:3000" json:"timeout_ms"`
	RetryMax        int                   `gorm:"column:retry_max;not null;default:1" json:"retry_max"`
	SpecJSON        string                `gorm:"column:spec_json;type:text;not null" json:"spec_json"`
	CredentialRef   string                `gorm:"column:credential_ref;size:128;not null;default:''" json:"credential_ref"`
	Version         int                   `gorm:"column:version;not null;default:1" json:"version"`
	Enabled         bool                  `gorm:"column:enabled;not null;default:true;index:idx_profile_type,priority:2" json:"enabled"`
	CreatedAt       time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt       time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt       *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker    soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_profile_code,priority:2" json:"-"`
}

func (CollectProfile) TableName() string { return "mechops_collect_profiles" }

// CollectTarget binds one resource to one profile on one edge.
//
// idx_target_edge is (edge_id, enabled) — NOT (edge_id, state) as the field
// table of HLD 5.1.6 suggests. The index serves the dispatch hot path
// documented in HLD 5.4 (`WHERE edge_id=? AND enabled=1 AND generation>?`),
// and idx_target_gen(edge_id, generation) covers the incremental pull; `state`
// is only ever read through the fetched rows, so it gets no index of its own.
// HLD 5.1.6 was corrected to (edge_id, enabled) in v0.10, so the field table
// and the query pattern now agree.
type CollectTarget struct {
	ID               uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ProfileID        uint64                `gorm:"column:profile_id;not null;uniqueIndex:uk_target,priority:1" json:"profile_id"`
	ResourceID       *uint64               `gorm:"column:resource_id;uniqueIndex:uk_target,priority:2" json:"resource_id,omitempty"`
	EdgeID           uint64                `gorm:"column:edge_id;not null;uniqueIndex:uk_target,priority:3;index:idx_target_edge,priority:1;index:idx_target_gen,priority:1" json:"edge_id"`
	TargetKey        string                `gorm:"column:target_key;size:128;not null;index:idx_target_key" json:"target_key"`
	Endpoint         string                `gorm:"column:endpoint;size:255;not null;default:''" json:"endpoint"`
	SpecOverrideJSON string                `gorm:"column:spec_override_json;type:text;not null" json:"spec_override_json"`
	Enabled          bool                  `gorm:"column:enabled;not null;default:true;index:idx_target_edge,priority:2" json:"enabled"`
	State            string                `gorm:"column:state;size:16;not null;default:stopped" json:"state"`
	Generation       int64                 `gorm:"column:generation;not null;default:0;index:idx_target_gen,priority:2" json:"generation"`
	LastCollectAt    *time.Time            `gorm:"column:last_collect_at;index:idx_target_last" json:"last_collect_at,omitempty"`
	AppliedAt        *time.Time            `gorm:"column:applied_at" json:"applied_at,omitempty"`
	LastError        string                `gorm:"column:last_error;size:512;not null;default:''" json:"last_error"`
	// LastFailureReason is the normalized four-value code of LastError (T-17):
	// offline / collect_failed / timeout / auth_failed. Empty = last round did
	// not fail. Stored next to the raw string on purpose — the raw text is what
	// an engineer reads, the code is what the quality report counts, and
	// re-classifying history at read time would make the counts drift whenever
	// the classifier changes.
	LastFailureReason string                `gorm:"column:last_failure_reason;size:32;not null;default:''" json:"last_failure_reason"`
	CreatedAt        time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt        time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt        *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker     soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_target,priority:4" json:"-"`
}

func (CollectTarget) TableName() string { return "mechops_collect_targets" }

// CollectAdapterInfo is the read model returned by GET /collect/adapters.
// It is not persisted.
type CollectAdapterInfo struct {
	Key       string   `json:"key"`
	Protocols []string `json:"protocols"`
}
