package mechops

// ---------------------------------------------------------------------------
// T-34 / FR-501：巡检计划与执行（第 29、30 张表）
//
//	mechops_inspection_plans  一份计划 = cron + scope + check_items
//	mechops_inspection_runs   一次执行 = 事实行（append-only 语义）
//
// 三条不能改的口径（改动前先读 deliverables/T-34-增量设计-v1.0.md）：
//
//  1. **5 个 state、4 个终态**：running 是唯一的非终态，completed / abnormal /
//     failed / aborted 是终态且**没有出边**。要重跑就新建一条 run。
//  2. **abnormal ≠ failed**。找到问题是巡检**成功**（abnormal），failed 是"这次
//     没做完"。混成一个会让"巡检失败率"变成"设备坏得多不多"。
//  3. **终态由服务端派生，客户端不许传**（设计 §7.1 ⑤）。让客户端决定终态会
//     造出"客户端说是 completed 但其实缺了一半项"的假数据。
// ---------------------------------------------------------------------------

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// run state 的闭集（§5.1）。
const (
	// InspectionRunning 执行中 —— **唯一的非终态**。
	InspectionRunning = "running"
	// InspectionCompleted 全部项完成，且**没有任何异常项**。
	InspectionCompleted = "completed"
	// InspectionAbnormal 全部项完成，但**至少一项异常**。
	//
	// 这一条必须与 failed 分开："巡检成功了，而且它发现了问题" 是巡检**正常**
	// 的工作结果 —— 把它算成 failed 会让"巡检失败率"变成"设备坏得多不多"，
	// 报表立刻失去意义。
	InspectionAbnormal = "abnormal"
	// InspectionFailed 执行中断、无法完成（采集不可达、依赖不可用、内部错）。
	InspectionFailed = "failed"
	// InspectionAborted 人工中止，或**超时被回收**（见 InspectionAbortTimeoutReaped）。
	InspectionAborted = "aborted"
)

// run 的来源（闭集三值，§7.1 ④）。
const (
	// InspectionSourceScheduler 由 RunInspectionLoop 的 Pass A 创建。
	InspectionSourceScheduler = "scheduler"
	// InspectionSourceManual 管理端手工发起。
	InspectionSourceManual = "manual"
	// InspectionSourceH5Offline 现场端离线执行后补传（T-39）。
	InspectionSourceH5Offline = "h5_offline"
)

// abort_reason 的取值。只对 state=aborted 有意义。
const (
	// InspectionAbortTimeoutReaped 卡在 running 超过 InspectionRunTimeout 被回收。
	//
	// 为什么不是第五个终态：**"超时"不是一个业务结果，而是"没有人再来收尾"这个
	// 事实**。做成终态会让报表上多一个永远只有系统能填的状态；做成
	// aborted + abort_reason，业务上"这次没做完"是一个状态、两个原因。
	InspectionAbortTimeoutReaped = "timeout_reaped"
	// InspectionAbortManual 人工中止（本期没有端点，保留给 T-39/T-41）。
	InspectionAbortManual = "manual"
)

// 检查项类型闭集（§6.2，4 型）。
const (
	// InspectionItemMetric 引用 mechops_metric_defs 的自然键（type + metric_name），
	// **本期不自动判定**：判定由执行者给（自动判定需要阈值方向/窗口/聚合语义，
	// 那是 quality 域的能力，塞进巡检会造第二套判定引擎）。
	InspectionItemMetric = "metric"
	// InspectionItemPhoto 执行者上传照片后给结论（照片本体走 T-39 的离线队列，
	// 本期只存 attachment_ref）。
	InspectionItemPhoto = "photo"
	// InspectionItemManual 纯人工判定。
	InspectionItemManual = "manual"
	// InspectionItemWriteVerify 通过向设备下发一次写操作来验证修复是否生效。
	//
	// 本期**双锁**：plan.write_verify_enabled 默认 false；run.dry_run 强制 true
	// （传 false → 400）。dry-run 路径连下发端口都不碰，只在报告里写明意图。
	InspectionItemWriteVerify = "write_verify"
)

// 单项结论的闭集（5 值）。
const (
	// InspectionResultOK 该项正常。
	InspectionResultOK = "ok"
	// InspectionResultAbnormal 该项发现问题（**巡检成功**，不是失败）。
	InspectionResultAbnormal = "abnormal"
	// InspectionResultSkipped 该项没做（没开写验证、非必填未上报、坏项）。
	InspectionResultSkipped = "skipped"
	// InspectionResultDryRun 写验证的演练结论：产出"将对 X 执行 Y"，未真的下发。
	InspectionResultDryRun = "dry_run"
	// InspectionResultFailed 该项执行失败（依赖不可达、下发端口未装配）。
	InspectionResultFailed = "failed"
)

// skipped / failed 的 reason 取值。集中定义，避免各写各的字符串。
const (
	// InspectionReasonWriteVerifyDisabled plan.write_verify_enabled=false。
	// **不是 failed**：没开不是错。
	InspectionReasonWriteVerifyDisabled = "write_verify_disabled"
	// InspectionReasonActionNotWired 下发端口未装配（bootstrap 里恒为 nil）。
	//
	// 绝不静默成功 —— 静默成功会让"演练"变成"以为做过"。
	InspectionReasonActionNotWired = "action_not_wired"
	// InspectionReasonMissingRequiredItems 计划里有 required 项但补传里没有。
	InspectionReasonMissingRequiredItems = "missing_required_items"
	// InspectionReasonNotReported 非必填项本次未上报。
	InspectionReasonNotReported = "not_reported"
	// InspectionReasonBadItem 单项缺字段（code / type 非法）→ 只跳该项。
	InspectionReasonBadItem = "bad_item"
)

// scope 解析的 degraded 标记（§6.1 / §6.3）。
const (
	// InspectionDegradedScopeTruncated 解析出的设备集合超过上限被截断。
	InspectionDegradedScopeTruncated = "scope_truncated"
	// InspectionDegradedResourceMissing scope 里写死的 resource_ids 有设备已不存在。
	InspectionDegradedResourceMissing = "resource_missing"
	// InspectionDegradedUnknownItem 补传的 results 里出现了计划里没有的 code。
	InspectionDegradedUnknownItem = "unknown_item"
)

// InspectionPlan 是一份巡检计划（FR-501）。第 29 张表。
type InspectionPlan struct {
	ID       uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	PlanCode string `gorm:"column:plan_code;size:64;not null;uniqueIndex:uk_insp_plan_code,priority:1" json:"plan_code"`
	Name     string `gorm:"column:name;size:128;not null" json:"name"`
	// CronSpec 是标准 5 字段 cron 表达式，**按进程本地时区解释**（§8.4）。
	//
	// 用 UTC 算的话，"09:00 的计划"在东八区会 17:00 触发，而且日志里看不出
	// 原因 —— 域内已有四种时间口径，不要引入第五种。
	CronSpec string `gorm:"column:cron_spec;size:64;not null" json:"cron_spec"`
	// ScopeJSON 存的是 5 个选择器（resource_ids / resource_types / section_code /
	// site_ids / fa_ids），**语义是并集**，全空即非法（400，见 biz 的
	// ParseInspectionScope）。执行时才解析成设备清单 —— 设备会增删，写入时
	// 固化的清单会立刻过期。
	ScopeJSON string `gorm:"column:scope_json;type:text;not null" json:"scope_json"`
	// Dom 是计划的**中心归属**（T-51 P1-3，设计 §3.4）：`scope_json` 的落库
	// 副本，与 T-38 `scope_all` 同一手法（写一次、读多次，永不与 JSON 打架）。
	//
	// 为什么需要一份标量列：计划只有 5 个选择器的并集（TEXT），SQL 里不解析
	// JSON 是跨方言铁律，所以"这份计划属于哪个中心"在 SQL 里问不出来 ——
	// 而它恰恰是 runs / 报告 / H5 任务包的唯一过滤维度（runs 通过 plan_id 继承）。
	//
	// 写入时校验：scope 解析出的设备集合必须全部落在该 dom 内，否则 409
	// `mechops.inspection_cross_section`。空串 = 未归属 = 对任何人不可见（D-6）。
	Dom string `gorm:"column:dom;size:64;not null;default:'';index:idx_insp_plan_dom" json:"dom"`
	// CheckItemsJSON 是闭集 4 型检查项的数组，计划内 code 唯一、上限 100。
	CheckItemsJSON string `gorm:"column:check_items_json;type:text;not null" json:"check_items_json"`
	Enabled        bool   `gorm:"column:enabled;not null;default:true;index:idx_insp_plan_enabled" json:"enabled"`
	// WriteVerifyEnabled 是"这项计划允许执行写验证"的能力开关，**默认 false**。
	// 与 run.dry_run 是两个粒度：这个是"允许不允许这类动作"，那个是"这次演练
	// 不演练"。
	WriteVerifyEnabled bool `gorm:"column:write_verify_enabled;not null;default:false" json:"write_verify_enabled"`
	// LastScheduledAt 是调度器上一次**决策**的时刻（不是 run 的开始时刻）。
	//
	// 它是"最多补一次"的唯一依据（§三）：Next(spec, last_scheduled_at) <= now
	// 则触发一次，然后推进到 **now**（不是推进到 next —— 那会让"停机 2 小时"
	// 变成"未来 2 小时里每个时间点都补一次"）。
	//
	// 人工不可改（PATCH 不接受这个字段）。**只增不减**。
	//
	// 为什么不从 runs 派生（SELECT MAX(started_at)）：①每 tick 每计划一次查询；
	// ②H5 补传的 run 写的是客户端时间（可能是几小时前），派生方案会以为"上次
	// 调度在几小时前"于是立刻又补一次；③run 可以被人工创建，它与"调度器上次
	// 何时决策"是两件事。
	LastScheduledAt *time.Time `gorm:"column:last_scheduled_at" json:"last_scheduled_at,omitempty"`
	CreatedBy       uint64     `gorm:"column:created_by;not null;default:0" json:"created_by"`
	CreatedAt       time.Time  `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt       *time.Time `gorm:"column:deleted_at" json:"-"`
	// DeleteMarker 参与唯一键（与 uk_tech_user / uk_order_no 同形）：删掉一个
	// 计划再建同名的（换班次重建）允许。
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_insp_plan_code,priority:2" json:"-"`
}

func (InspectionPlan) TableName() string { return "mechops_inspection_plans" }

// InspectionRun 是一次巡检的**事实**（append-only 语义）。
//
// 没有 delete_marker：run 是"发生过的事"，与 mechops_work_order_events 同级，
// 不提供删除（也没有删除端点）。要重跑就新建一条。
type InspectionRun struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	// RunCode 由服务端生成（IR-<plan_id>-<yyyymmddhhmmss>），唯一索引兜底并发：
	// 两个实例同时为同一个到点计划建 run 时，第二条会撞在这里而不是写进去。
	RunCode    string  `gorm:"column:run_code;size:80;not null;uniqueIndex:uk_insp_run_code" json:"run_code"`
	PlanID     uint64  `gorm:"column:plan_id;not null;index:idx_insp_run_plan,priority:1" json:"plan_id"`
	ExecutorID *uint64 `gorm:"column:executor_id" json:"executor_id,omitempty"`
	// Source ∈ {scheduler, manual, h5_offline}（闭集）。
	Source string `gorm:"column:source;size:16;not null;default:manual" json:"source"`
	// State ∈ {running, completed, abnormal, failed, aborted}（§5.1）。
	State string `gorm:"column:state;size:16;not null;default:running;index:idx_insp_run_state,priority:1;index:idx_insp_run_plan,priority:2" json:"state"`
	// DryRun 默认 true 且**本期只能为 true**（§4.3）。写在 run 上而不是读 plan：
	// 事后要能回答"这一次当时是演练吗"，而 plan 的开关会变。
	DryRun bool `gorm:"column:dry_run;not null;default:true" json:"dry_run"`
	// ClientOpID 是现场端补传时生成的幂等键（T-27 同款：指针 + 唯一索引）。
	//
	// 用指针而不是空串：管理端/调度器建的 run 没有这个值（NULL），而
	// MySQL/SQLite 的唯一索引都允许多个 NULL；用空串全库只能有一条"没有幂等键"
	// 的 run。重复补传**返回既有 run（200），不是 409**。
	ClientOpID *string   `gorm:"column:client_op_id;size:64;uniqueIndex:uk_insp_run_client_op" json:"client_op_id,omitempty"`
	StartedAt  time.Time `gorm:"column:started_at;not null;index:idx_insp_run_started" json:"started_at"`
	// FinishedAt 由客户端带（离线场景的真实结束时刻）；running 时为 NULL。
	FinishedAt *time.Time `gorm:"column:finished_at" json:"finished_at,omitempty"`
	// ResultsJSON 是 []CheckResult 的落库形态。
	ResultsJSON string `gorm:"column:results_json;type:text;not null" json:"results_json"`
	// ReportMd 是 T-35 的正文载体，本期先落一个最小 markdown（逐项结论）。
	// 列表接口**不返回**它（T-35 的验收原文），只在 GET /runs/{id}/report 里给。
	ReportMd string `gorm:"column:report_md;type:text;not null" json:"report_md"`
	// AbortReason 只对 state=aborted 有意义（timeout_reaped / manual）。
	AbortReason string    `gorm:"column:abort_reason;size:64;not null;default:''" json:"abort_reason"`
	CreatedAt   time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

func (InspectionRun) TableName() string { return "mechops_inspection_runs" }

// IsTerminalInspectionState 报告一个 run state 是否为终态。
//
// 用**白名单**（4 个终态）而不是"不是 running 就是终态"：将来若有人加了一个
// 中间态（比如 paused），黑名单写法会把它当成终态，于是"卡住不动"变成合法。
func IsTerminalInspectionState(state string) bool {
	switch state {
	case InspectionCompleted, InspectionAbnormal, InspectionFailed, InspectionAborted:
		return true
	default:
		return false
	}
}
