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
	// InspectionRunID 是这张单由哪一次巡检发现的（mechops_inspection_runs.id，
	// T-35）。与 IncidentID 并列：告警单从 incident 来，巡检单从 run 来，两者
	// 都可能为空（手工单、现场报修、台账整改）。
	//
	// 为什么落一列而不是写进事件 note：转单要能**反向查**（"这次巡检开了几张
	// 单、后来处置了多久"），note 是 TEXT，既进不了索引也拼不出 JOIN。写进
	// props_json 同样不行（T-30 拒绝把成本塞 JSON 的理由相同）。
	//
	// 唯一索引是**幂等键**：一次巡检最多转出一张单。连点两次"一键转单"或
	// 断网重试都只会成功一次 —— 靠唯一约束而不是"先查再建"（后者有并发窗口，
	// 与 client_op_id 同一套三层做法：先查、建单、冲突再查）。MySQL 与 SQLite
	// 的唯一索引都允许多个 NULL，所以手工单不受影响。
	//
	// **不进 UpdateOrder 的 Select 白名单**（store/order.go）：它是 write-once，
	// 改它等于改写"这张单当初是被谁发现的"。回滚到旧二进制也不会清空它。
	InspectionRunID *uint64 `gorm:"column:inspection_run_id;uniqueIndex:uk_order_inspection_run" json:"inspection_run_id,omitempty"`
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
	FaultFamily    string     `gorm:"column:fault_family;size:64;not null;default:'';index:idx_order_fa,priority:2" json:"fault_family"`
	LevelCode      string     `gorm:"column:level_code;size:8;not null;default:P3;index:idx_order_status,priority:2" json:"level_code"`
	Status         string     `gorm:"column:status;size:24;not null;default:pending;index:idx_order_status,priority:1;index:idx_order_assignee,priority:2" json:"status"`
	AssigneeID     *uint64    `gorm:"column:assignee_id;index:idx_order_assignee,priority:1" json:"assignee_id,omitempty"`
	AssigneeTeam   string     `gorm:"column:assignee_team;size:64;not null;default:''" json:"assignee_team"`
	SectionCode    string     `gorm:"column:section_code;size:64;not null;default:'';index:idx_order_dom,priority:2" json:"section_code"`
	SiteCode       string     `gorm:"column:site_code;size:64;not null;default:''" json:"site_code"`
	Dom            string     `gorm:"column:dom;size:64;not null;default:'';index:idx_order_dom,priority:1" json:"dom"`
	FaultStartedAt *time.Time `gorm:"column:fault_started_at;index:idx_order_fault" json:"fault_started_at,omitempty"`
	AcknowledgedAt *time.Time `gorm:"column:acknowledged_at" json:"acknowledged_at,omitempty"`
	ResolvedAt     *time.Time `gorm:"column:resolved_at" json:"resolved_at,omitempty"`
	ClosedAt       *time.Time `gorm:"column:closed_at" json:"closed_at,omitempty"`
	// ---- 复盘（T-33 / FR-405）----
	//
	// 两列 + 两个**派生**（review_state / review_timing 都不落库）。加列的
	// 决定性理由不是"要索引"，而是：`review_json.reviewed_at` **每次提交都被
	// 覆写**、代表"最后一次修订"，用它判逾期会把"按时补了又改一版"和"逾期
	// 一周才补"混成同一件事 —— 而前者是好的、后者要进 T-49 的考核。
	//
	// ReviewDueAt 是这张单的复盘截止时刻 = closed_at + 24h，**关单时冻结一次**。
	//
	// 为什么落库而不是读时用 closed_at + 24h 现算：
	//  1. **政策要能改而不追溯**。若 24h 改成 48h，读时算法会让历史单的"逾期"
	//     全部消失 —— 与 T-30 的费率快照是同一个坑（政策变一次，去年的考核结论
	//     跟着变）。
	//  2. **要能索引**。`closed_at` 没有索引，而"待复盘 / 逾期"是列表的高频过滤
	//     条件；落一列带索引比给 closed_at 加函数索引更直白（MySQL 8 的函数索引
	//     SQLite 不支持，两种方言两套写法）。
	//
	// NULL = 从未关单（未关单的单没有截止时刻，不是"截止时刻为零"）。
	// 存量已关单的行由 store.BackfillReviewDueAt 在启动迁移时补齐（幂等）。
	ReviewDueAt *time.Time `gorm:"column:review_due_at;index:idx_order_review" json:"review_due_at,omitempty"`
	// ReviewedAt 是**第一次**提交复盘的时刻，write-once。
	//
	// 与 review_json 里的 reviewed_at **不是一回事**：JSON 里那个每次提交都被
	// 覆写（最后一次修订），这一列代表"第一次复盘"。逾期判定要的是后者。
	//
	// 为什么不用 `review_json != '{}'` 判"是否已复盘"：那是关单门禁的写法
	// （order_guards.go），它只需要布尔；而这里要的是**时间**，且要在 SQL 里
	// 过滤/排序。TEXT 列上做不到（同 T-30 拒绝把成本塞 props_json 的理由）。
	ReviewedAt      *time.Time `gorm:"column:reviewed_at" json:"reviewed_at,omitempty"`
	DowntimeMinutes *int       `gorm:"column:downtime_minutes" json:"downtime_minutes,omitempty"`
	// ---- 四列成本（T-30 / FR-406）----
	//
	// 四列里只有两列是"存金额"（备件、外委），另两列是"存输入 + 存费率快照"
	// （人工、停机）。这不是偷懒，是"可复算"的前提：
	//   - 只存算出来的金额 → 半年后没人能解释这张单为什么是 120 元；
	//   - 只存输入、读时按当前费率算 → 改一次费率去年 12 个月的成本全变。
	// 快照两列 write-once（store.UpdateOrderCost 用 COALESCE 落库），所以
	// "历史不变"与"当场可算"同时成立，且不需要费率版本表（表数保持 27）。
	//
	// **未填一律 NULL，0 只表示"确实为零"**。"还不知道"与"没花钱"在报表里
	// 是不同的东西：混用会让单均成本系统性偏低，而且没有任何报错。
	//
	// 为什么是 labor_minutes 而不是 labor_hours：与 downtime_minutes 同单位，
	// 同一张单上两个工时数字用两种单位是"差 60 倍"事故的来源；分钟是整数，
	// 避开 DECIMAL / float 的方言差异（0.5h = 30）。
	LaborMinutes       *int   `gorm:"column:labor_minutes" json:"labor_minutes,omitempty"`
	LaborRateCent      *int64 `gorm:"column:labor_rate_cent" json:"labor_rate_cent,omitempty"`
	PartsCostCent      *int64 `gorm:"column:parts_cost_cent" json:"parts_cost_cent,omitempty"`
	ContractorCostCent *int64 `gorm:"column:contractor_cost_cent" json:"contractor_cost_cent,omitempty"`
	// DowntimeLossRateCent 是停机损失费率快照（分/分钟）。与人工费率分开两个
	// 列：一个是人力的钱，一个是"设施停着不挣钱"的钱；混成一个会在"外委维修
	// 期间人工为 0 但停机损失很大"时算错。
	DowntimeLossRateCent *int64 `gorm:"column:downtime_loss_rate_cent" json:"downtime_loss_rate_cent,omitempty"`
	// ---- SLA 派生（T-30）----
	//
	// 时限与到期时刻**冻结在行上**，理由与费率快照同构：派生输入里唯一会变的
	// 是 mechops_alert_levels.default_sla_minutes。不冻结的话，运维把 P2 从
	// 30 分钟改成 45 分钟，去年所有 P2 单的达成率会一起变 —— 而"当时承诺的
	// 时限"才是绩效该用的口径。
	//
	// 时限的**权威来源是数据库行**（mechops_alert_levels.default_sla_minutes），
	// 不是 Go 常量：业务要改 SLA 只需 UPDATE，不必发版。
	SLAMinutes *int `gorm:"column:sla_minutes" json:"sla_minutes,omitempty"`
	// SLADueAt 必须落库而不是读时算：SLA 扫描要 `WHERE sla_due_at < now`，
	// 派生值进不了索引。
	SLADueAt *time.Time `gorm:"column:sla_due_at;index:idx_order_sla,priority:2" json:"sla_due_at,omitempty"`
	// SLAEscalatedAt 是"这张单因超时被自动升级过"的**唯一幂等键**（write-once）。
	//
	// 它必须留在行上、且**永不清理**：人把单从 escalated 推回 processing 之后
	// 单子仍然超时，如果幂等只靠状态判断就会二次升级。同时它是 T-49 绩效的
	// 输入（"曾经超时"是一个要长期保留的事实）。
	SLAEscalatedAt  *time.Time `gorm:"column:sla_escalated_at;index:idx_order_sla,priority:1" json:"sla_escalated_at,omitempty"`
	RootCause       string     `gorm:"column:root_cause;size:512;not null;default:''" json:"root_cause"`
	Resolution      string     `gorm:"column:resolution;size:1024;not null;default:''" json:"resolution"`
	ImpactScopeJSON string     `gorm:"column:impact_scope_json;type:text;not null" json:"impact_scope_json"`
	AttachmentsJSON string     `gorm:"column:attachments_json;type:longtext;not null" json:"attachments_json"`
	PropsJSON       string     `gorm:"column:props_json;type:text;not null" json:"props_json"`
	ReviewJSON      string     `gorm:"column:review_json;type:text;not null" json:"review_json"`
	// CreatedAt 带 idx_order_created（T-49）：绩效的同期群（cohort）是
	// `WHERE created_at >= ? AND created_at < ?` 的窗口扫描。没有这条索引时
	// 每次读绩效 / 锁绩效 / 生成月报都要全表扫 mechops_work_orders。
	//
	// 索引是**纯增量**（两种方言都是 CREATE INDEX，无数据改写），所以它是本期
	// 唯一一处对既有表的 schema 变更 —— 除此之外 38/39 两张表都是"只加表"。
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime;index:idx_order_created" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_order_no,priority:2" json:"-"`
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
