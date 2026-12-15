package mechops

import "time"

// StatusCurrent is the 1:1 snapshot per resource (no soft delete — see HLD
// 5.0 exception clause). Writes must CAS on generation.
type StatusCurrent struct {
	ID                  uint64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ResourceID          uint64     `gorm:"column:resource_id;not null;uniqueIndex:uk_status_res" json:"resource_id"`
	Status              string     `gorm:"column:status;size:16;not null;index:idx_sc_status,priority:1" json:"status"`
	Reachability        string     `gorm:"column:reachability;size:16;not null;default:unknown" json:"reachability"`
	Health              string     `gorm:"column:health;size:16;not null;default:unknown" json:"health"`
	Availability        string     `gorm:"column:availability;size:16;not null;default:unknown" json:"availability"`
	AvailabilityRate    float64    `gorm:"column:availability_rate;type:decimal(5,2);not null;default:0" json:"availability_rate"`
	ReasonCode          string     `gorm:"column:reason_code;size:64;not null;default:'';index:idx_sc_reason" json:"reason_code"`
	ReasonDetail        string     `gorm:"column:reason_detail;size:512;not null;default:''" json:"reason_detail"`
	Source              string     `gorm:"column:source;size:32;not null;default:edge_sample" json:"source"`
	ObservedAt          time.Time  `gorm:"column:observed_at;not null;index:idx_sc_observed" json:"observed_at"`
	LastChangeAt        time.Time  `gorm:"column:last_change_at;not null;index:idx_sc_status,priority:2" json:"last_change_at"`
	DegradedSince       *time.Time `gorm:"column:degraded_since" json:"degraded_since,omitempty"`
	ConsecutiveFailures int        `gorm:"column:consecutive_failures;not null;default:0" json:"consecutive_failures"`
	Generation          int64      `gorm:"column:generation;not null;default:0" json:"generation"`
	PendingIncidentID   *uint64    `gorm:"column:pending_incident_id;index:idx_sc_incident" json:"pending_incident_id,omitempty"`
	CreatedAt           time.Time  `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt           time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

func (StatusCurrent) TableName() string { return "mechops_status_current" }

// StatusHistory is append-only: no UpdatedAt, no soft delete, cleaned by
// observed_at (不变量 #2).
type StatusHistory struct {
	ID           uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ResourceID   uint64    `gorm:"column:resource_id;not null;index:idx_sh_res_time,priority:1" json:"resource_id"`
	FromStatus   string    `gorm:"column:from_status;size:16;not null;default:''" json:"from_status"`
	ToStatus     string    `gorm:"column:to_status;size:16;not null" json:"to_status"`
	Reachability string    `gorm:"column:reachability;size:16;not null;default:unknown" json:"reachability"`
	Health       string    `gorm:"column:health;size:16;not null;default:unknown" json:"health"`
	Availability string    `gorm:"column:availability;size:16;not null;default:unknown" json:"availability"`
	ReasonCode   string    `gorm:"column:reason_code;size:64;not null;default:''" json:"reason_code"`
	Source       string    `gorm:"column:source;size:32;not null;default:edge_sample" json:"source"`
	SampleJSON   string    `gorm:"column:sample_json;type:text;not null" json:"sample_json"`
	ObservedAt   time.Time `gorm:"column:observed_at;not null;index:idx_sh_observed;index:idx_sh_res_time,priority:2" json:"observed_at"`
	CreatedAt    time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
}

func (StatusHistory) TableName() string { return "mechops_status_history" }

// StatusSummary is the derived rollup read by the big screen. Recalculated
// asynchronously every summary_refresh_seconds, never on the ≤5s hot path.
type StatusSummary struct {
	ID            uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	SectionCode   string    `gorm:"column:section_code;size:64;not null;default:'';uniqueIndex:uk_summary,priority:1" json:"section_code"`
	ResourceType  string    `gorm:"column:resource_type;size:64;not null;default:'';uniqueIndex:uk_summary,priority:2" json:"resource_type"`
	Subtype       string    `gorm:"column:subtype;size:64;not null;default:'';uniqueIndex:uk_summary,priority:3" json:"subtype"`
	Status        string    `gorm:"column:status;size:16;not null;default:unknown;uniqueIndex:uk_summary,priority:4" json:"status"`
	ResourceCount int       `gorm:"column:resource_count;not null;default:0" json:"resource_count"`
	ComputedAt    time.Time `gorm:"column:computed_at;not null;index:idx_summary_computed" json:"computed_at"`
	CreatedAt     time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt     time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

func (StatusSummary) TableName() string { return "mechops_status_summary" }

// AvailabilityPoint is the read model of GET /availability (not persisted).
type AvailabilityPoint struct {
	// Bucket is the time bucket this row belongs to: `YYYY-MM-DD` for
	// granularity=day/week (week is identified by its Monday) and `YYYY-MM` for
	// month. Empty string = the caller asked for no bucketing, i.e. one row per
	// key covering the whole window (the pre-ISSUE-03 behaviour).
	//
	// 用字符串而不是 time.Time：桶是"日历格子"不是时刻，序列化成时间戳会让
	// 前端多一次时区换算，而 UTC+8 的客户端把 `2026-12-01T00:00:00Z` 显示成
	// 12-01 08:00 之后，日曲线的第一个点就落到了第二天。
	Bucket          string  `json:"bucket,omitempty"`
	Key             string  `json:"key"`
	AvailabilityPct float64 `json:"availability_pct"`
	MTBFHours       float64 `json:"mtbf_hours"`
	MTTRMinutes     float64 `json:"mttr_minutes"`
	AckP95Seconds   float64 `json:"ack_p95_seconds"`
	// DataTrustPct 是设备层的「数据可信度」= (up+down) / (up+down+unknown) × 100
	// （PRD-001 §2.6.3 / FR-105），0~100 保留两位。
	//
	// **同一份计数的第二个人格，零新增查询**：本响应里 availability_pct 的分母是
	// up+down+unknown（unknown 已进分母），所以这里只要把 unknown 那半边单独算出来
	// 就能回答"这个数有多可信"。denom == 0 → 0，与同响应的 availability_pct 同一个
	// 缺值约定（**0 而不是 null**：这一层一直用 0，不在一个响应里出现两种写法）。
	//
	// ⚠️ 与 FA 层（/fa/availability）的 data_trust_pct 的缺值约定**不同**（那边是
	// null），因为两层的 availability_pct 本来就不一样（FA 层 null、设备层 0）。
	// 这不是不一致，是"每一层与它自己的 availability_pct 保持一致"。
	DataTrustPct float64 `json:"data_trust_pct"`
}
