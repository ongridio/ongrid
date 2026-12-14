package mechops

// ---------------------------------------------------------------------------
// T-50 周期报表跑批（FR-705）——第 39 张表 + 四类报表闭集 + period_key 归一
//
// 一个文件一个关注点：这里只放**跑批行**（谁在什么时候为哪个周期生成了一份
// 报表）与周期键的构造。产物（Markdown / JSON）不在本域的表里 —— 它在平台的
// `reports` 表（C-04 的既有裁定：`report_schedules` 复用、产物写 `reports`、
// 本域只建薄表 `mechops_report_runs`）。
//
// 为什么这张表必须存在（不是"多一张表"）：
//
//	平台 `reports` 的同周期唯一索引是
//	`uniq_report_sched_period(schedule_id, period_start, delete_marker)`，
//	而手工/ad_hoc 触发时 `schedule_id` 是 **NULL**（usecase.go:233
//	`ScheduleID: nil`）—— MySQL 与 SQLite 的唯一索引**都允许多个 NULL**。
//	于是「同周期不产生第二行」在 ad_hoc 这条路径上**结构上不成立**。
//	`uk_mrrun_period(report_type, period_key, scope_key)` 是它唯一的载体。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 四类报表闭集（PRD FR-705 原文，不增不减）
// ---------------------------------------------------------------------------

const (
	// ReportTypeDaily 日报（前一天 `[00:00, 24:00)`，排期时区）。
	ReportTypeDaily = "daily"
	// ReportTypeWeekly 周报（上一 ISO 周）。
	ReportTypeWeekly = "weekly"
	// ReportTypeMonthly 月报（上一自然月）。
	ReportTypeMonthly = "monthly"
	// ReportTypeAdHoc 手工窗口（`[from, to)`，上限 366 天）。
	ReportTypeAdHoc = "ad_hoc"
)

// reportTypes 是四类报表的设计顺序（响应/校验都按它）。
var reportTypes = []string{ReportTypeDaily, ReportTypeWeekly, ReportTypeMonthly, ReportTypeAdHoc}

// ReportTypes 返回四类报表闭集的副本。
func ReportTypes() []string {
	out := make([]string, len(reportTypes))
	copy(out, reportTypes)
	return out
}

// IsReportType 报告 raw 是否属于四类闭集。
//
// handler 用它把拼错的 `?type=` 挡成 400，**不静默当"不过滤"**（那会让一个
// 拼错的参数变成"给你看全部"）。
func IsReportType(raw string) bool {
	for _, t := range reportTypes {
		if t == raw {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 跑批状态与投递状态（两个闭集）
// ---------------------------------------------------------------------------

// 跑批状态闭集（与平台 reports.status 同名字，便于对照）。
const (
	ReportRunPending    = "pending"
	ReportRunGenerating = "generating"
	ReportRunReady      = "ready"
	ReportRunFailed     = "failed"
)

// reportRunStatuses 是跑批状态闭集。
var reportRunStatuses = []string{ReportRunPending, ReportRunGenerating, ReportRunReady, ReportRunFailed}

// ReportRunStatuses 返回跑批状态闭集的副本。
func ReportRunStatuses() []string {
	out := make([]string, len(reportRunStatuses))
	copy(out, reportRunStatuses)
	return out
}

// IsReportRunStatus 报告 raw 是否属于跑批状态闭集。
func IsReportRunStatus(raw string) bool {
	for _, s := range reportRunStatuses {
		if s == raw {
			return true
		}
	}
	return false
}

// 投递状态闭集 —— **四态，`skipped` 不是失败**。
//
// 为什么必须把 skipped 单列：排期没配渠道时"没有投出去"是正确行为，而把它
// 记成 failed 会让"推送失败可重试"这条验收的去重逻辑永远在重试一个不可能
// 成功的投递。
const (
	DeliveryStateSkipped = "skipped"
	DeliveryStateSent    = "sent"
	DeliveryStatePartial = "partial"
	DeliveryStateFailed  = "failed"
)

// deliveryStates 是投递状态闭集。
var deliveryStates = []string{DeliveryStateSkipped, DeliveryStateSent, DeliveryStatePartial, DeliveryStateFailed}

// DeliveryStates 返回投递状态闭集的副本。
func DeliveryStates() []string {
	out := make([]string, len(deliveryStates))
	copy(out, deliveryStates)
	return out
}

// IsDeliveryState 报告 raw 是否属于投递状态闭集。
func IsDeliveryState(raw string) bool {
	for _, s := range deliveryStates {
		if s == raw {
			return true
		}
	}
	return false
}

// ReportRunRedeliverMax 是一次跑批允许的手动重发次数上限（D-3：手动重试）。
//
// 上限存在的理由不是配额，是"重发 ≠ 重算"：快照语义下重算会改数，而这条
// run 已经是"发出去过"的事实。无限重发会让一次渠道配置错误重放到失联。
const ReportRunRedeliverMax = 3

// ReportRunErrorMaxRunes 是 error_msg 的截断长度（与平台 generator.go:257 同值）。
const ReportRunErrorMaxRunes = 2000

// ---------------------------------------------------------------------------
// 表 39：mechops_report_runs
// ---------------------------------------------------------------------------

// ReportRun 是"一次跑批"的事实行。**只记跑批，不存产物**。
//
// 三条结构性决定：
//
//  1. `uk_mrrun_period(report_type, period_key, scope_key)` 是「同周期不产生
//     第二行」的落点，而且它是**幂等锚点**（INSERT 撞唯一 → 返回既有行），
//     **不是"先查后写"**（后者有并发窗口）。
//  2. **没有 delete_marker、没有删除端点**：跑批行不提供删除。要"重来一次"
//     只有 manual redeliver（不重算）或等下一个周期。
//  3. `delivery_state` / `delivery_json` 与平台 `reports.delivery_json` 同构，
//     两处镜像：平台侧给前端「报告详情」渲染，本域侧给"谁能重发、还差几次"
//     这类查询。
type ReportRun struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`

	// ReportType 是四类之一；PeriodKey **按日历格子归一**（见 PeriodKeyFor），
	// 不是 period_from 的原样字符串 —— 两次 ad_hoc 请求同一窗口但时区解析
	// 不同会得到两个 period_start 毫秒值。
	ReportType string `gorm:"column:report_type;size:16;not null;uniqueIndex:uk_mrrun_period,priority:1" json:"report_type"`
	PeriodKey  string `gorm:"column:period_key;size:32;not null;uniqueIndex:uk_mrrun_period,priority:2" json:"period_key"`

	PeriodFrom time.Time `gorm:"column:period_from;not null" json:"period_from"`
	PeriodTo   time.Time `gorm:"column:period_to;not null" json:"period_to"`

	// ScopeKey 是 `all` 或 `dom:G3`。
	ScopeKey string `gorm:"column:scope_key;size:64;not null;uniqueIndex:uk_mrrun_period,priority:3" json:"scope_key"`

	// ScheduleID 指向平台 `report_schedules.id`；**ad_hoc 为 NULL**（正因为它
	// 是 NULL，平台那侧的 (schedule_id, period_start) 唯一索引才管不住它）。
	ScheduleID *uint64 `gorm:"column:schedule_id" json:"schedule_id,omitempty"`
	// ReportID 是平台 `reports.id`（char(36)），生成后回填。
	ReportID string `gorm:"column:report_id;size:36;not null;default:''" json:"report_id"`

	Status string `gorm:"column:status;size:16;not null;default:pending" json:"status"`
	// ErrorMsg 失败原因（截断 2000，同平台 generator.go:257）。
	ErrorMsg string `gorm:"column:error_msg;type:text;not null" json:"error_msg"`

	// DeliveryState 是四态闭集；DeliveryJSON 与平台 reports.delivery_json 同构。
	DeliveryState string `gorm:"column:delivery_state;size:16;not null;default:''" json:"delivery_state"`
	DeliveryJSON  string `gorm:"column:delivery_json;type:text;not null" json:"delivery_json"`

	// RedeliverCount 是手动重发次数（上限 ReportRunRedeliverMax）。
	RedeliverCount int `gorm:"column:redeliver_count;not null;default:0" json:"redeliver_count"`

	// GeneratedAt 是内容落库时刻（NULL = 还没生成出来）。
	GeneratedAt *time.Time `gorm:"column:generated_at" json:"generated_at,omitempty"`
	// PerfLocked 记生成本报表时绩效是否已锁（决定读快照还是实时）。
	PerfLocked bool `gorm:"column:perf_locked;not null;default:false" json:"perf_locked"`
	// AvailClipped 记可用率窗口是否已超出状态流水保留期（R-5）。
	//
	// 必须落库而不是读时算：保留期是**可变配置**，把它读时重算会让一份三个月前
	// 的报表今天开始显示"当时分母不全"——而它当时是全的。
	AvailClipped bool `gorm:"column:avail_clipped;not null;default:false" json:"avail_clipped"`

	CreatedBy uint64    `gorm:"column:created_by;not null;default:0" json:"created_by"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

// TableName pins the physical name (see PerformanceSnapshot.TableName).
func (ReportRun) TableName() string { return "mechops_report_runs" }

// ---------------------------------------------------------------------------
// period_key 的构造（唯一实现）
// ---------------------------------------------------------------------------

// PeriodKeyFor 把 (报表类型, 窗口) 归一成一个可进唯一索引的周期键。
//
// 四条规则（**唯一实现**：run 的唯一键、报表标题、drift 对账都用它）：
//
//	daily   → 日期      `2026-11-10`
//	weekly  → ISO 年+周 `2026-W46`
//	monthly → 年-月     `2026-11`
//	ad_hoc  → 窗口的 UTC 压缩时间戳 `20261101T0000-20261130T2359`
//
// **不能用 `period_start` 原样当键**：ad_hoc 两次请求同一窗口，若时区解析或
// 夏令时处理差一点就得到两个 period_start 毫秒值 —— 唯一索引认不出来，于是
// 「同周期不产生第二行」静默失效。按日历格子归一之后，同一格子只有一种写法
// （同 AvailabilityPoint.Bucket 用字符串而不是 time.Time 的既有裁定）。
//
// 未知类型返回空串：调用方必须先做闭集校验（IsReportType），空串**不是**某种
// 兜底键 —— 它会让所有未知类型撞进同一个格子。
func PeriodKeyFor(reportType string, from, to time.Time) string {
	// 时区口径：日历格子一律按 UTC 取（窗口本身已经是 UTC 的 [from, to)。
	// 不按排期时区取，因为键必须只由 (类型, 窗口) 决定 —— 加进时区就多了一个
	// 会让同一窗口得到两个键的输入。
	f := from.UTC()
	switch reportType {
	case ReportTypeDaily:
		return f.Format("2006-01-02")
	case ReportTypeWeekly:
		y, w := f.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", y, w)
	case ReportTypeMonthly:
		return f.Format("2006-01")
	case ReportTypeAdHoc:
		return fmt.Sprintf("%s-%s",
			f.Format("20060102T1504"), to.UTC().Format("20060102T1504"))
	default:
		return ""
	}
}

// ReportTitleFor 是人读的报表标题（Markdown 的第一行 h1 里要用）。
//
// 与平台的 TitleFor 分开：平台那个是"日报 · 2026-11-10"这种给 UI 列表用的
// 短标题，而机电报表的 h1 要带范围（`机电运维月报 · 2026-11（dom:G3）`）——
// 少了范围，集团里 19 个中心拉出来的 19 份月报标题一模一样。
func ReportTitleFor(reportType, periodKey, scopeKey string) string {
	kind := "机电运维报表"
	switch reportType {
	case ReportTypeDaily:
		kind = "机电运维日报"
	case ReportTypeWeekly:
		kind = "机电运维周报"
	case ReportTypeMonthly:
		kind = "机电运维月报"
	case ReportTypeAdHoc:
		kind = "机电运维专项报表"
	}
	scope := scopeKey
	if strings.TrimSpace(scope) == "" {
		scope = PerfScopeAll
	}
	return fmt.Sprintf("%s · %s（%s）", kind, periodKey, scope)
}
