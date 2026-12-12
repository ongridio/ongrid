package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// WorkOrder carries the dispatch → accept → handle → verify → close loop.
// One order may cover many resources: primary_resource_id is the resource the
// alert pointed at, resource_ids_json is the impact set.
type WorkOrder struct {
	ID      uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	OrderNo string `gorm:"column:order_no;size:64;not null;uniqueIndex:uk_order_no,priority:1" json:"order_no"`
	// ClientOpID 是现场端提交时生成的幂等键（T-27）。用指针 + 唯一索引：
	// 管理端建的工单没有这个值（NULL），而 MySQL/SQLite 的唯一索引都允许多个
	// NULL；若用空串，全库只能有一张"没有幂等键"的工单。
	//
	// 为什么放在工单而不是在 H5 端点做内存去重：补传可能在断网几小时后、
	// 甚至换一台手机后重放，进程内去重挡不住。唯一索引是唯一挡得住的一层。
	ClientOpID        *string `gorm:"column:client_op_id;size:64;uniqueIndex:uk_order_client_op" json:"client_op_id,omitempty"`
	Title             string  `gorm:"column:title;size:255;not null" json:"title"`
	PrimaryResourceID uint64  `gorm:"column:primary_resource_id;not null;index:idx_order_res" json:"primary_resource_id"`
	ResourceIDsJSON   string  `gorm:"column:resource_ids_json;type:text;not null" json:"resource_ids_json"`
	IncidentID        *uint64 `gorm:"column:incident_id;index:idx_order_incident" json:"incident_id,omitempty"`
	// FaID 是这张单服务的功能体（mechops_functional_assets.id，T-29）。
	//
	// **建单时从 incident / 症状继承，之后不可改**：它是 24h 判重键的一半，
	// 改它等于改写"这张单曾经在给谁干活"。而 UpdateOrder 的 Select 白名单
	// （store/order.go）里没有它 —— 所以"不可改"不是约定，是当前实现的既成
	// 事实（也保证旧二进制回滚后不会清空它）。
	//
	// NULL 是**一个真实状态**，不是缺省：现场报修（report_uc.go）、台账整改
	// （ledger_uc.go）与"设备不属于任何活跃 FA"的告警单都是 NULL，它们
	// **不参与 24h 判重**。用 0 当哨兵在这里会与自增 id 无法区分（同
	// alert_incidents.fa_id 的裁定，T-18 §2.1）。
	FaID *uint64 `gorm:"column:fa_id;index:idx_order_fa,priority:1" json:"fa_id,omitempty"`
	// FaultFamily 是故障族（why it broke），取值集合见 biz/mechops/fault_family.go。
	//
	// **空串 = 未归类**（只可能来自存量行 / 回滚期间的旧二进制），新代码永不写
	// 空串；空串**不参与判重**（对一个"我们不知道它是什么"的单判"同族重复"
	// 是虚构）。
	//
	// size:64 与 alert_incidents.fault_family **逐字一致**
	// （model/alert/model.go:249）。按 32 建列后 MySQL 严格模式会在 INSERT 时
	// 报 1406（Data too long），SQLite 则静默截断 —— 两种方言两种表现，是最难
	// 查的一类不一致。T-29 设计 §2.3① 已登记这条更正。
	FaultFamily     string                `gorm:"column:fault_family;size:64;not null;default:'';index:idx_order_fa,priority:2" json:"fault_family"`
	LevelCode       string                `gorm:"column:level_code;size:8;not null;default:P3;index:idx_order_status,priority:2" json:"level_code"`
	Status          string                `gorm:"column:status;size:24;not null;default:pending;index:idx_order_status,priority:1;index:idx_order_assignee,priority:2" json:"status"`
	AssigneeID      *uint64               `gorm:"column:assignee_id;index:idx_order_assignee,priority:1" json:"assignee_id,omitempty"`
	AssigneeTeam    string                `gorm:"column:assignee_team;size:64;not null;default:''" json:"assignee_team"`
	SectionCode     string                `gorm:"column:section_code;size:64;not null;default:'';index:idx_order_dom,priority:2" json:"section_code"`
	SiteCode        string                `gorm:"column:site_code;size:64;not null;default:''" json:"site_code"`
	Dom             string                `gorm:"column:dom;size:64;not null;default:'';index:idx_order_dom,priority:1" json:"dom"`
	FaultStartedAt  *time.Time            `gorm:"column:fault_started_at;index:idx_order_fault" json:"fault_started_at,omitempty"`
	AcknowledgedAt  *time.Time            `gorm:"column:acknowledged_at" json:"acknowledged_at,omitempty"`
	ResolvedAt      *time.Time            `gorm:"column:resolved_at" json:"resolved_at,omitempty"`
	ClosedAt        *time.Time            `gorm:"column:closed_at" json:"closed_at,omitempty"`
	DowntimeMinutes *int                  `gorm:"column:downtime_minutes" json:"downtime_minutes,omitempty"`
	RootCause       string                `gorm:"column:root_cause;size:512;not null;default:''" json:"root_cause"`
	Resolution      string                `gorm:"column:resolution;size:1024;not null;default:''" json:"resolution"`
	ImpactScopeJSON string                `gorm:"column:impact_scope_json;type:text;not null" json:"impact_scope_json"`
	AttachmentsJSON string                `gorm:"column:attachments_json;type:text;not null" json:"attachments_json"`
	PropsJSON       string                `gorm:"column:props_json;type:text;not null" json:"props_json"`
	ReviewJSON      string                `gorm:"column:review_json;type:text;not null" json:"review_json"`
	CreatedAt       time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt       time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt       *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker    soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_order_no,priority:2" json:"-"`
}

func (WorkOrder) TableName() string { return "mechops_work_orders" }

// WorkOrderEvent is the append-only state-transition log of one order.
type WorkOrderEvent struct {
	ID          uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	OrderID     uint64    `gorm:"column:order_id;not null;index:idx_woe_order,priority:1" json:"order_id"`
	EventType   string    `gorm:"column:event_type;size:32;not null;index:idx_woe_type" json:"event_type"`
	FromStatus  string    `gorm:"column:from_status;size:24;not null;default:''" json:"from_status"`
	ToStatus    string    `gorm:"column:to_status;size:24;not null;default:''" json:"to_status"`
	ActorID     *uint64   `gorm:"column:actor_id;index:idx_woe_actor" json:"actor_id,omitempty"`
	ActorName   string    `gorm:"column:actor_name;size:128;not null;default:''" json:"actor_name"`
	Source      string    `gorm:"column:source;size:32;not null;default:ui" json:"source"`
	PayloadJSON string    `gorm:"column:payload_json;type:text;not null" json:"payload_json"`
	Note        string    `gorm:"column:note;size:1024;not null;default:''" json:"note"`
	CreatedAt   time.Time `gorm:"column:created_at;autoCreateTime;index:idx_woe_order,priority:2" json:"created_at"`
}

func (WorkOrderEvent) TableName() string { return "mechops_work_order_events" }
