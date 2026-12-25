package mechops

// ---------------------------------------------------------------------------
// T-49 绩效五维评价的用例与纯函数（FR-704）
//
// 一个文件两个区块：
//
//	§一..§三  闭集、错误哨兵、**纯函数**（RateBp / BucketKey / GroupByDims /
//	          DeriveMetrics / FiveDimCommonTotal）—— 全都可以不连库测
//	§四..§八  用例（装配 / 读 / 锁 / 列锁 / 导出 / drift）
//
// 六条纪律，每条都在下游有个具体后果：
//
//  1. **一条 SQL 取 cohort → 五次分组在这里做**（GroupByDims）。五个维度划的是
//     **同一份内存切片**，所以「五个维度的总量逐列相等」在结构上不可能不成立；
//     漏行只可能是分组函数的 bug，而那会被不变量当场抓住（不连库就能测）。
//  2. **总量不落库，就是五个桶的和**。落库就会有两个可能不一致的副本 ——
//     「五维之和 = 总量」在数据层是恒等式，我们只额外钉一条"五个维度的总量
//     逐列相等"（那条才是真正能被实现错的）。
//  3. **可加列全是整数**（int 计数 / int64 分 / int64 分钟），**全链路零 float**；
//     比率一律 `int` 万分比，只在派生层算一次，**0 分母 → null 而不是 0**
//     （0 会被读成 0%，真相是没有样本）。**不返回"五维比率之和"** ——
//     那不是不变量，是错的数学（总量比率是加权 Σnum/Σden）。
//  4. **锁 = 一个 `(period_key, scope_key)` 的快照行集**。重复锁靠**唯一索引撞
//     409**，不靠先查后写（先查后写有并发窗口：两个请求都查到 0 行）。用例里
//     那次"先查"只为了**给出 details**（谁什么时候锁的），它不承担并发正确性。
//  5. **对账走两条算法路径**：A = GroupByDims 的 Go 分组求和，B =
//     store.CohortTotal 的另一条 SQL。算法不同，相等才有信息量。锁定时任一处
//     不等 → 拒绝锁定（409）；读时不等 → 500（两处算同一个数却不等说明代码
//     错了，静默取一边会让错的那边永远发现不了）。
//  6. **绩效页与报表同源**：两者都调 AssemblePerformance。报表不许自己再写一套
//     聚合 —— 那会让"报表说 92%、绩效页说 91%"成为可能。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// §一、闭集常量与上限
// ---------------------------------------------------------------------------

const (
	// PerfSourceLive 未锁 → 实时聚合。
	PerfSourceLive = "live"
	// PerfSourceSnapshot 已锁 → 读快照。
	PerfSourceSnapshot = "snapshot"
)

// 两个"快照维度不齐"的 field 名（进 PerfInvariantError.Field，也就是 409/500
// details 里的那个 field）。
//
// 为什么值得两个常量：`PerfInvariantError` 的 message 说的是"桶之和 ≠ 另一条
// 路径"，而这两种错**不是**数对不上 —— 是快照缺了/多了维度。field 用
// `dim_missing` / `dim_unknown` 让人一眼看出该去查锁的那次写入，而不是去查
// SQL 的 WHERE。
const (
	invFieldDimMissing = "dim_missing"
	invFieldDimUnknown = "dim_unknown"
)

// PerfCohortMax 是单次绩效聚合允许的同期群规模上限（窗口内的工单数）。
//
// 20000 是"能一次读进内存做 5 次分组"的量级，也是"这个窗口已经不是月报而是
// 三年报表"的信号。撞上限 → 400 mechops.window_too_large，**不截断**：截断会
// 给出一个看起来正常、实际漏了单的结论。
//
// 要更高的上限，正确出路是给工单落 `sla_state` 列（改 T-30 的"派生不落库"
// 裁定），**不是**把 SLA 下推成"两处判定"。
const PerfCohortMax = 20000

// PeriodWindow 是一个按日历格子归一的绩效窗口（半开 `[From, To)`）。
type PeriodWindow struct {
	// PeriodKey 是归一后的键：`2026-11` / `2026-W46` / `2026-11-10`。
	PeriodKey string
	From      time.Time
	To        time.Time
}

// ---------------------------------------------------------------------------
// §二、错误哨兵与带 details 的结构
//
// ⚠️ 顺序陷阱（T-21/T-29/T-36/T-37/T-38 反复踩过）：server 的 mapError 是**顺序
// switch**，新 code 必须排在它 wrap 的通用哨兵（errs.ErrConflict）**之前**，否则
// 前端永远只看到 mechops.conflict，拿不到 details 里的下一步动作。
// ---------------------------------------------------------------------------

var (
	// ErrPeriodLocked 这个周期的这个范围已经锁过（409）。
	ErrPeriodLocked = errors.New("mechops.period_locked")
	// ErrPerfInvariantBroken 「五维之和 = 总量」在锁定时不成立（409）→ 拒绝锁定。
	ErrPerfInvariantBroken = errors.New("mechops.performance_invariant_broken")
	// ErrPerfInvariantOnRead 同一个不变量在**读**路径上不成立（500）。
	//
	// 为什么分成两个哨兵而不是一个：状态码不同（锁时 409、读时 500），而
	// mapError 的 switch 只能给每个哨兵一个状态。**code 字符串是同一个**
	// （mechops.performance_invariant_broken）—— 对客户端来说这是同一件事，只是
	// 一个"拒绝"，一个"我们算错了"。
	ErrPerfInvariantOnRead = errors.New("mechops.performance_invariant_broken_on_read")
	// ErrWindowTooLarge 窗口内的同期群超过 PerfCohortMax（400）。
	ErrWindowTooLarge = errors.New("mechops.window_too_large")
	// ErrNothingToLock 这个窗口里一张单都没有，没有东西可以冻结（400）。
	//
	// 为什么不允许"锁一个空窗口"：「已锁」的定义是"存在这些快照行"，而 0 个桶
	// 等于 0 行 —— 于是这次锁什么也没留下，第二次锁会再成功一次，"锁定后不可改"
	// 就没有载体了。拒绝并说清楚，比留下一个查不出痕迹的空操作好。
	ErrNothingToLock = errors.New("mechops.performance_nothing_to_lock")
)

// PeriodLockedError 是"这个 `(period, scope)` 已经锁过"的 409。
//
// details 必须带**既有锁信息**：只说"重复"而不给"谁什么时候锁的"，用户没有
// 下一步动作（同 ErrOrderDuplicate 报 409 必须带既有工单 ID/状态/责任人）。
type PeriodLockedError struct {
	PeriodKey string
	ScopeKey  string
	LockedAt  time.Time
	LockedBy  uint64
	AsOf      time.Time
}

func (e *PeriodLockedError) Error() string {
	return fmt.Sprintf("%s: 周期 %s（%s）已于 %s 被锁定（locked_by=%d）。"+
		"锁定后不可修改；本期的数据口径时刻是 %s，之后的改动会出现在 drift 里并计入下一期",
		ErrPeriodLocked.Error(), e.PeriodKey, e.ScopeKey,
		e.LockedAt.UTC().Format(time.RFC3339), e.LockedBy,
		e.AsOf.UTC().Format(time.RFC3339))
}

// Is 同时命中专属哨兵与 errs.ErrConflict（409 兜底）。
func (e *PeriodLockedError) Is(target error) bool {
	return target == ErrPeriodLocked || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 details 段。
//
// 注意 details 里没有 `locked_by_name`：快照表只落 `locked_by`（uint64），
// 本用例的这一条路径上没有用户名录端口可查。要给名字需要在快照上加一列
// （那是 schema 变更，不在本期范围）—— 登记为设计偏差，不为了好看现查一次库
// 并在查不到时返回空名字。
func (e *PeriodLockedError) ErrorDetail() any {
	return map[string]any{
		"period_key": e.PeriodKey,
		"scope_key":  e.ScopeKey,
		"locked_at":  e.LockedAt.UTC().Format(time.RFC3339),
		"locked_by":  e.LockedBy,
		"as_of":      e.AsOf.UTC().Format(time.RFC3339),
	}
}

// PerfInvariantError 是「五维之和 = 总量」被证明不成立。
//
// `OnRead` 决定状态码（见 ErrPerfInvariantOnRead 的注释）；`Is` 也据此分支 ——
// 一个 errs.ErrConflict 的兜底匹配只能出现在锁定时（读路径要 500，不能被
// ErrConflict 分支吞成 409）。
type PerfInvariantError struct {
	// Dim / Field 指出**哪一维的哪一列**对不上（报错要能定位）。
	Dim   string
	Field string
	// SumOfBuckets 是 A 路径（桶求和）的数，Total 是 B 路径的数。
	SumOfBuckets int64
	Total        int64
	OnRead       bool
}

func (e *PerfInvariantError) Error() string {
	return fmt.Sprintf("%s: 维度 %q 的 %s 对不上 —— 桶之和 %d ≠ 另一条路径 %d。"+
		"这两条路径算的是同一批工单，不等说明有行被漏掉（INNER JOIN / 漏哨兵桶 / 漏某个 status）",
		ErrPerfInvariantBroken.Error(), e.Dim, e.Field, e.SumOfBuckets, e.Total)
}

func (e *PerfInvariantError) Is(target error) bool {
	if e.OnRead {
		return target == ErrPerfInvariantOnRead
	}
	return target == ErrPerfInvariantBroken || target == errs.ErrConflict
}

// ErrorDetail 返回 details 段：`{dim, field, sum_of_buckets, total}`。
func (e *PerfInvariantError) ErrorDetail() any {
	return map[string]any{
		"dim":            e.Dim,
		"field":          e.Field,
		"sum_of_buckets": e.SumOfBuckets,
		"total":          e.Total,
	}
}

// NothingToLockError 是"空窗口不能锁"的 400。
type NothingToLockError struct {
	PeriodKey string
	ScopeKey  string
}

func (e *NothingToLockError) Error() string {
	return fmt.Sprintf("%s: 周期 %s（%s）在窗口内没有任何工单，没有可冻结的基数。"+
		"空快照等于 0 行，「已锁」就没有载体 —— 请确认周期是否选错",
		ErrNothingToLock.Error(), e.PeriodKey, e.ScopeKey)
}

func (e *NothingToLockError) Is(target error) bool { return target == ErrNothingToLock }

func (e *NothingToLockError) ErrorDetail() any {
	return map[string]any{"period_key": e.PeriodKey, "scope_key": e.ScopeKey}
}

// ---------------------------------------------------------------------------
// §三、纯函数（不连库、可表驱动测）
// ---------------------------------------------------------------------------

// ParsePerfPeriod 把 `?period=` 解析成按日历格子归一的窗口。
//
// 三种写法（**与 PeriodKeyFor 的三种完全一致**，它们是同一个格子的两种入口）：
//
//	2026-11-10  → 那一天 `[00:00, 次日 00:00)`（UTC）
//	2026-W46    → 那一 ISO 周（周一 00:00 起 7 天，UTC）
//	2026-11     → 那一个自然月（1 日 00:00 起，到次月 1 日）
//
// 一律按 UTC：窗口只由字符串决定，不受调用方时区影响 —— 否则同一个 `period`
// 在两个时区的部署上会给出两个窗口，而它们会写进同一个 `period_key`。
func ParsePerfPeriod(period string) (PeriodWindow, error) {
	raw := strings.TrimSpace(period)
	if raw == "" {
		return PeriodWindow{}, invalid("period 必填（2026-11 / 2026-W46 / 2026-11-10）")
	}
	// ① 日
	if t, err := time.ParseInLocation("2006-01-02", raw, time.UTC); err == nil {
		return PeriodWindow{PeriodKey: t.Format("2006-01-02"), From: t, To: t.AddDate(0, 0, 1)}, nil
	}
	// ② 月
	if t, err := time.ParseInLocation("2006-01", raw, time.UTC); err == nil {
		return PeriodWindow{PeriodKey: t.Format("2006-01"), From: t, To: t.AddDate(0, 1, 0)}, nil
	}
	// ③ ISO 周。Go 的 time.Parse **没有周令牌**（`2006-W06` 不是合法布局），
	//    所以这里自己算：1 月 4 日永远在 ISO 第 1 周，它的周一就是第 1 周的周一。
	if y, w, ok := parseISOWeek(raw); ok {
		jan4 := time.Date(y, time.January, 4, 0, 0, 0, 0, time.UTC)
		offset := (int(jan4.Weekday()) + 6) % 7 // Monday=0
		from := jan4.AddDate(0, 0, -offset).AddDate(0, 0, 7*(w-1))
		// 回验：52 周的年份里 W53 会被算到下一年的第 1 周去，那种输入必须拒。
		if gotY, gotW := from.ISOWeek(); gotY != y || gotW != w {
			return PeriodWindow{}, invalid("period 的 ISO 周不存在：%q", raw)
		}
		return PeriodWindow{
			PeriodKey: fmt.Sprintf("%04d-W%02d", y, w),
			From:      from,
			To:        from.AddDate(0, 0, 7),
		}, nil
	}
	return PeriodWindow{}, invalid("period 必须是 2026-11 / 2026-W46 / 2026-11-10 之一：%q", raw)
}

// parseISOWeek 解 `YYYY-Www`（周号必须两位）。
func parseISOWeek(raw string) (int, int, bool) {
	if len(raw) != 8 || raw[4] != '-' || (raw[5] != 'W' && raw[5] != 'w') {
		return 0, 0, false
	}
	y, ok := parseDigits(raw[:4])
	if !ok {
		return 0, 0, false
	}
	w, ok := parseDigits(raw[6:])
	if !ok || w < 1 || w > 53 {
		return 0, 0, false
	}
	return y, w, true
}

// parseDigits 只接受纯数字（拒绝 `+`/`-`/空格 —— strconv 会接受前缀符号）。
func parseDigits(s string) (int, bool) {
	n := 0
	if s == "" {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, true
}

// RateBp 是"整数万分比"的唯一实现：`(num*10000 + den/2) / den`。
//
// **分母为 0 → nil 而不是 0**：0 会被读成"0%"，而真相是"没有样本"（同
// costAverage 的 nil）。四舍五入只发生在这一个纯函数里（同 laborCostCent 的
// `(x*rate+30)/60` 手法），全链路零 float。
func RateBp(num, den int64) *int {
	if den <= 0 {
		return nil
	}
	v := int((num*10000 + den/2) / den)
	return &v
}

// avgInt 是"分母为 0 → nil，否则整数除法"的唯一实现（同 costAverage）。
//
// 向下取整而不是四舍五入：平均处置时长的用途是给量级，且整数除法在 Go 与 SQL
// 两侧行为一致（"可复算"的前提）。
func avgInt(num, den int64) *int64 {
	if den <= 0 {
		return nil
	}
	v := num / den
	return &v
}

// BucketKey 把原始列值归一成桶键：空串 → 该维度的哨兵桶。
//
// **绝不让空串成为桶键**：空串会让前端出现一个没有名字的行，而且它会和"确实
// 叫这个名字的桶"撞在一起。同 model 的哨兵桶常量（`__unassigned__` /
// `__self__` / `__unknown__`）。
//
// 只 TrimSpace，**不做大小写归一**：`G3` 与 `g3` 是两行台账，把它们合成一个桶
// 是替运维猜；而"未归中心"与"未登记"这类语义归一是维度表的事（空值哨兵），
// 不是字符串处理的事。
func BucketKey(raw, sentinel string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return sentinel
	}
	return v
}

// PerfAggRow 是"一个 (维度, 桶) 的可加基数" —— GroupByDims 的产物，也是快照行
// 的直接来源。
type PerfAggRow struct {
	Dim         string
	Bucket      string
	BucketLabel string
	Additive    PerfAdditive
}

// orderDimValue 按维度的取列名从工单读模型里取值（`PerfDimColumn.OrderColumn`）。
//
// 未知列名返回空串 → 落进该维的哨兵桶而不是"跳过这张单"。这一条是刻意的：
// 漏一张单会让该维的总量变小，而不变量立刻报红；"跳过"更糟 —— 它会静默地少算。
func orderDimValue(row *PerfOrderRow, column string) string {
	switch column {
	case "dom":
		return row.Dom
	case "assignee_team":
		return row.AssigneeTeam
	case "maintenance_vendor":
		return row.MaintenanceVendor
	case "vendor":
		return row.Vendor
	case "manufacturer":
		return row.Manufacturer
	case "owner_team":
		// 工单侧不取 owner_team（那是可用率侧的列，见 PerfDimTeam 的注释）。
		return row.OwnerTeam
	default:
		return ""
	}
}

// WorkOrder 把读模型还原成 `*mechops.WorkOrder`，好让 DeriveOrderSLA /
// DeriveOrderCost **原封不动**地复用（T-30 的既有纯函数）。
//
// 为什么不把这两个判定抄一遍：抄一遍就是第二份口径，而 SLA 判定还要读
// props_json（跨方言禁止下推 SQL）。T-49 的全部意义是**复用** T-30 的口径，
// 不是再造一个。
func (r PerfOrderRow) WorkOrder() *mechops.WorkOrder {
	return &mechops.WorkOrder{
		ID:                   r.ID,
		OrderNo:              r.OrderNo,
		Dom:                  r.Dom,
		AssigneeTeam:         r.AssigneeTeam,
		Status:               r.Status,
		IncidentID:           r.IncidentID,
		FaID:                 r.FaID,
		FaultStartedAt:       r.FaultStartedAt,
		CreatedAt:            r.CreatedAt,
		UpdatedAt:            r.UpdatedAt,
		ResolvedAt:           r.ResolvedAt,
		ClosedAt:             r.ClosedAt,
		SLAMinutes:           r.SLAMinutes,
		SLADueAt:             r.SLADueAt,
		SLAEscalatedAt:       r.SLAEscalatedAt,
		LaborMinutes:         r.LaborMinutes,
		LaborRateCent:        r.LaborRateCent,
		PartsCostCent:        r.PartsCostCent,
		ContractorCostCent:   r.ContractorCostCent,
		DowntimeMinutes:      r.DowntimeMinutes,
		DowntimeLossRateCent: r.DowntimeLossRateCent,
		PropsJSON:            r.PropsJSON,
	}
}

// OrderAdditive 把一张工单折算成它对 14 个可加列的贡献。
//
// 五条口径（每一条都能对上 order_cost.go 的既有裁定）：
//
//	cancelled   只进 received 与 cancelled —— **所有比率的分母剔除取消单**
//	            （"取消的含义是这件事不做了"）。所以它一进来就 return。
//	resolved    非取消且 resolved_at 非空（③ 的分母）。
//	sla         met / breached 两种状态才进分母（②）；unknown（来源不可考 /
//	            级别查不到）与 running（在途未超时）**进不了分母** —— 把 unknown
//	            当 breached 会误罚，当 met 会虚高。
//	labeled     有标注行才进分母（④）；没有告警的单（现场报修 / 台账整改）
//	            永远没有标注行 → 返修率的分母必然小于总单数。
//	minutes     `resolved_at - created_at` 的**整数分钟（截断）**，不用
//	            fault_started_at —— 那样会把无告警来源的单丢掉，丢掉就破坏
//	            分区性（那是 downtime_minutes 的 MTTR 口径，另一个数、另一个名字）。
func OrderAdditive(row *PerfOrderRow, asOf time.Time) PerfAdditive {
	var a PerfAdditive
	if row == nil {
		return a
	}
	a.Received = 1
	if row.Status == mechops.OrderCancelled {
		a.Cancelled = 1
		return a
	}
	wo := row.WorkOrder()

	// ③ 与 ⑤：处置相关。
	if row.ResolvedAt != nil {
		a.Resolved = 1
		minutes := int64(row.ResolvedAt.Sub(row.CreatedAt) / time.Minute)
		if minutes > 0 {
			// 负数只可能来自时钟偏移 / 脏数据。加法里混进负数会让"处置分钟之和"
			// 变小，而那个数还要除以单数得平均值 —— 不如显式归零。
			a.RepairMinutesSum = minutes
		}
	}

	// ② 及时率：复用 T-30 的判定，不另写一份。
	switch DeriveOrderSLA(wo, asOf).State {
	case SLAStateMet:
		a.SLAJudgeable = 1
		a.SLAMet = 1
	case SLAStateBreached:
		a.SLAJudgeable = 1
	}

	// ④ 返修率：有标注行才进分母。
	if row.LabelID != 0 {
		a.Labeled = 1
		if row.Rework == mechops.ReworkYes {
			a.ReworkYes = 1
		}
	}

	// 成本四列（T-50 复用）：已关单才进两个成本口径。
	//
	// `partIssued` 传 false：那条信息在 part_issued 事件里，本查询不连事件表。
	// 它只影响 blockers 的**说法**（parts_cost_missing vs parts_cost_pending），
	// 不影响 CostComplete / CostKnownCent —— 也就是说不影响这里用到的两个数。
	if row.Status == mechops.OrderClosed {
		cv := DeriveOrderCost(wo, false)
		a.CostClosedN = 1
		a.CostKnownCent = cv.CostKnownCent
		if cv.CostComplete && cv.CostTotalCent != nil {
			a.CostCompleteN = 1
			a.CostCompleteCent = *cv.CostTotalCent
		}
	}
	return a
}

// GroupByDims 对**同一份 cohort 切片**做五次分组，返回 5 维 × 桶的可加基数。
//
// 这是整个 T-49 最重要的一个函数：五个维度不是五次查询，而是**同一次切片的
// 五次分组**。于是：
//
//   - 一张单在每个维度里恰好落进一个桶（互斥完备）→「该维桶之和 = 总量」是恒等式；
//   - 五个维度划的是同一批工单 →「五个维度的总量逐列相等」在结构上不可能不成立；
//   - 分组是纯函数 → 不连库就能把孤儿单 / 取消单 / 缺失标注 / 空值桶全测一遍。
//
// 返回顺序：维度按设计顺序（PerfDims），桶按字典序 —— 快照行的写入顺序与
// 响应的桶顺序都依赖它，所以**不能**依赖 map 的随机遍历顺序。
func GroupByDims(rows []PerfOrderRow, asOf time.Time) []PerfAggRow {
	cols := mechops.PerfDimColumns()
	type bucketRef struct{ dim, bucket string }
	acc := make(map[bucketRef]*PerfAdditive, len(rows))
	order := make([]bucketRef, 0, 5*8)

	for i := range rows {
		row := &rows[i]
		add := OrderAdditive(row, asOf)
		for _, c := range cols {
			bucket := BucketKey(orderDimValue(row, c.OrderColumn), c.EmptyBucket)
			k := bucketRef{dim: c.Dim, bucket: bucket}
			got, ok := acc[k]
			if !ok {
				got = &PerfAdditive{}
				acc[k] = got
				order = append(order, k)
			}
			got.Add(add)
		}
	}

	dimIndex := make(map[string]int, len(cols))
	for i, c := range cols {
		dimIndex[c.Dim] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		if dimIndex[order[i].dim] != dimIndex[order[j].dim] {
			return dimIndex[order[i].dim] < dimIndex[order[j].dim]
		}
		return order[i].bucket < order[j].bucket
	})

	out := make([]PerfAggRow, 0, len(order))
	for _, k := range order {
		out = append(out, PerfAggRow{
			Dim:         k.dim,
			Bucket:      k.bucket,
			BucketLabel: mechops.PerfBucketLabel(k.dim, k.bucket),
			Additive:    *acc[k],
		})
	}
	return out
}

// DeriveMetrics 由可加基数派生六指标（**唯一一处实现**）。
//
// 三个比率与平均值全部由 num/den 现算；**没有任何"五维之和 = 某个比率"的说法**
// （那不是不变量，是错的数学）。
//
// `effective = received - cancelled` 是"有效总量"：received 含取消单（接报过
// 是事实），但所有比率的分母剔除取消单。
func DeriveMetrics(a PerfAdditive, clipped bool) PerfMetrics {
	effective := int64(a.Received - a.Cancelled)
	if effective < 0 {
		effective = 0
	}
	return PerfMetrics{
		Received: int64(a.Received),
		Timeliness: PerfRate{
			Num:    int64(a.SLAMet),
			Den:    int64(a.SLAJudgeable),
			RateBp: RateBp(int64(a.SLAMet), int64(a.SLAJudgeable)),
		},
		Repair: PerfRate{
			Num:    int64(a.Resolved),
			Den:    effective,
			RateBp: RateBp(int64(a.Resolved), effective),
		},
		Rework: PerfRate{
			Num:    int64(a.ReworkYes),
			Den:    int64(a.Labeled),
			RateBp: RateBp(int64(a.ReworkYes), int64(a.Labeled)),
		},
		Handle: PerfHandle{
			Num:     a.RepairMinutesSum,
			Den:     int64(a.Resolved),
			Minutes: avgInt(a.RepairMinutesSum, int64(a.Resolved)),
		},
		Availability: PerfAvail{
			Num:     a.AvailUpCnt,
			Den:     a.AvailTotalCnt,
			RateBp:  RateBp(a.AvailUpCnt, a.AvailTotalCnt),
			Clipped: clipped,
		},
	}
}

// SumBuckets 求一个维度全部桶的合计（逐列整数加法）。
//
// 这是"总量"的**唯一来源** —— 总量不落库、也不单独计算，它就是这五个桶的和。
func SumBuckets(dim PerfDimension) PerfAdditive {
	var total PerfAdditive
	for _, b := range dim.Buckets {
		total.Add(b.Additive)
	}
	return total
}

// FiveDimCommonTotal 是那条**真正能被实现错的**不变量：
//
//	∀ dim₁, dim₂ :  total[dim₁] == total[dim₂]   （逐列相等）
//	∀ dim        :  Σ buckets == total            （逐列，恒等式）
//
// 五个维度划的是同一批工单，总量必然相同。只要任何一维漏了行（INNER JOIN /
// 漏哨兵桶 / 漏某个 status），第二条立刻变红，并且报错能指出"哪一维的哪一列
// 少了多少"。`onRead` 只决定错误的状态码（读 500 / 锁 409），不改变判定。
func FiveDimCommonTotal(dims []PerfDimension, onRead bool) (PerfAdditive, error) {
	if len(dims) == 0 {
		return PerfAdditive{}, nil
	}
	// ① 每维：桶之和 == 该维的 total（total 由 sumBuckets 得到，这里回验一次，
	//    免得将来有人把 total 改成"另算一遍"而悄悄分叉）。
	for _, d := range dims {
		sum := SumBuckets(d)
		for _, f := range PerfAdditiveFields {
			got, _ := sum.Field(f)
			want, _ := d.Total.Additive.Field(f)
			if got != want {
				return PerfAdditive{}, &PerfInvariantError{
					Dim: d.Dim, Field: f, SumOfBuckets: got, Total: want, OnRead: onRead,
				}
			}
		}
	}
	// ② 跨维：五个维度的总量逐列相等。
	ref := dims[0]
	refTotal := SumBuckets(ref)
	for _, d := range dims[1:] {
		got := SumBuckets(d)
		for _, f := range PerfAdditiveFields {
			g, _ := got.Field(f)
			w, _ := refTotal.Field(f)
			if g != w {
				return PerfAdditive{}, &PerfInvariantError{
					Dim: d.Dim, Field: f, SumOfBuckets: g, Total: w, OnRead: onRead,
				}
			}
		}
	}
	return refTotal, nil
}

// ---------------------------------------------------------------------------
// §四、范围的解析与校验
// ---------------------------------------------------------------------------

// perfScope 把 `?scope=` 解析成 `(scope_key, 下推的 dom 列表)`。
//
// 三条规矩：
//
//	缺省 / "all" → 只有**全域视野**的调用者能看（A / 超管）。别人给 403 +
//	              deny_code=out_of_center，不新建拦截器（走既有 requireDomain
//	              那一族）。
//	"dom:G3"     → 跨中心访问由 requireDomain 挡住（403 + deny_code 留痕）。
//	其它写法      → 400。**不把它当"all"**：一个拼错的 scope 变成"给你看全域"
//	              是最容易被忽略的越权形状。
func perfScope(sc Scope, raw string) (string, []string, error) {
	v := strings.TrimSpace(raw)
	if v == "" || v == mechops.PerfScopeAll {
		if !sc.AllDomains() {
			return "", nil, withBusiness(
				newDeny(DenyOutOfCenter, "", mechops.PerfScopeAll, "", ""), "performance.read")
		}
		return mechops.PerfScopeAll, nil, nil
	}
	if !strings.HasPrefix(v, mechops.PerfScopeDomPrefix) || len(v) <= len(mechops.PerfScopeDomPrefix) {
		return "", nil, invalid("scope 必须是 all 或 dom:<中心>：%q", raw)
	}
	if err := requireDomain(sc, v); err != nil {
		return "", nil, withBusiness(err, "performance.read")
	}
	return v, []string{v}, nil
}

// perfDimsSelection 校验 `?dims=`（缺省 = 五维全给）。
//
// 拼错的维度**400**，不静默当"全部"：一个拼错的筛选项变成"给你看全部"是
// 最容易被忽略的一类误读（同 knowledge_uc 的闭集纪律）。
func perfDimsSelection(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return mechops.PerfDims(), nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(raw))
	for _, d := range raw {
		v := strings.TrimSpace(d)
		if v == "" {
			continue
		}
		if !mechops.IsPerfDim(v) {
			return nil, invalid("未知维度 %q（合法值：%s）", d, strings.Join(mechops.PerfDims(), " / "))
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if len(out) == 0 {
		return mechops.PerfDims(), nil
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// §五、装配（绩效页与报表的唯一入口）
// ---------------------------------------------------------------------------

// AssembleQuery 是装配的入参。
type AssembleQuery struct {
	Window   PeriodWindow
	ScopeKey string
	Domains  []string
	// Dims 为空 = 五维全给。
	Dims []string
}

// PerfAssembly 是一次装配的结果（PerformanceView 与报表事实都从它派生）。
type PerfAssembly struct {
	PeriodKey  string
	PeriodFrom time.Time
	PeriodTo   time.Time
	ScopeKey   string

	Source   string
	Locked   bool
	LockedAt *time.Time
	LockedBy *uint64
	AsOf     time.Time

	Dims  []PerfDimension
	Total PerfAdditive

	Metrics             PerfMetrics
	LabeledRatio        PerfRate
	Drift               PerfDrift
	AvailabilityClipped bool
}

// AssemblePerformance 是绩效的**唯一**聚合入口（绩效页、锁、导出、月报都走它）。
//
// 已锁 → 读快照（`source=snapshot`）；未锁 → 实时聚合（`source=live`）。
// 「锁后不可改」与「绩效页/报表同源」两件事都靠这一个分叉成立。
func (s *Service) AssemblePerformance(ctx context.Context, q AssembleQuery) (PerfAssembly, error) {
	if s.dep.Performance == nil {
		return PerfAssembly{}, fmt.Errorf("%w: performance store is not wired", errs.ErrNotWiredYet)
	}
	asm := PerfAssembly{
		PeriodKey:           q.Window.PeriodKey,
		PeriodFrom:          q.Window.From,
		PeriodTo:            q.Window.To,
		ScopeKey:            q.ScopeKey,
		AvailabilityClipped: s.availabilityClipped(ctx, q.Window),
	}

	snap, err := s.dep.Performance.GetSnapshot(ctx, q.Window.PeriodKey, q.ScopeKey)
	if err != nil {
		return PerfAssembly{}, err
	}
	if len(snap) > 0 {
		asm.Source = PerfSourceSnapshot
		asm.Locked = true
		lockedAt := snap[0].LockedAt
		lockedBy := snap[0].LockedBy
		asm.LockedAt = &lockedAt
		asm.LockedBy = &lockedBy
		asm.AsOf = snap[0].AsOf
		dims, derr := dimsFromSnapshot(snap, asm.AvailabilityClipped)
		if derr != nil {
			// 读路径的不变量破了 → 500（不静默补一维：那份快照本身是坏的，
			// 修出个"看起来完整"的响应会让坏快照永远发现不了）。
			return PerfAssembly{}, derr
		}
		asm.Dims = dims
		if n, err := s.dep.Performance.CountDrift(ctx, PerfDriftQuery{
			From: q.Window.From, To: q.Window.To, Domains: q.Domains, AsOf: asm.AsOf,
		}); err == nil {
			since := asm.AsOf
			asm.Drift = PerfDrift{Since: &since, Orders: n, Stale: n > 0}
		} else {
			// 数不出来不阻断读：drift 是"看得见"的补充，不是绩效本身的数。
			// 但也不会静默 —— 记一行 warn，读者看日志就知道这个数是缺的。
			s.log.Warn("mechops: performance drift count failed",
				"period", asm.PeriodKey, "scope", asm.ScopeKey, "err", err)
		}
	} else {
		asm.Source = PerfSourceLive
		asm.AsOf = time.Now().UTC()
		dims, err := s.aggregateLive(ctx, q, true)
		if err != nil {
			return PerfAssembly{}, err
		}
		asm.Dims = dims
	}

	// 不变量：五个维度的总量逐列相等。**读路径上不成立 → 500**（静默取一边会让
	// 错的那边永远发现不了）。
	common, err := FiveDimCommonTotal(asm.Dims, true)
	if err != nil {
		return PerfAssembly{}, err
	}
	asm.Total = common
	asm.Metrics = DeriveMetrics(common, asm.AvailabilityClipped)

	effective := int64(common.Received - common.Cancelled)
	if effective < 0 {
		effective = 0
	}
	asm.LabeledRatio = PerfRate{
		Num:    int64(common.Labeled),
		Den:    effective,
		RateBp: RateBp(int64(common.Labeled), effective),
	}

	// 维度筛选放在不变量之后：先证明五个维度是同一批工单，再按调用方要的子集
	// 裁剪（在子集上做那条断言就变成"单维恒等式"，没有意义）。
	if sel := q.Dims; len(sel) > 0 && len(sel) < len(asm.Dims) {
		keep := map[string]struct{}{}
		for _, d := range sel {
			keep[d] = struct{}{}
		}
		filtered := make([]PerfDimension, 0, len(sel))
		for _, d := range asm.Dims {
			if _, ok := keep[d.Dim]; ok {
				filtered = append(filtered, d)
			}
		}
		asm.Dims = filtered
	}
	return asm, nil
}

// aggregateLive 是未锁时的实时聚合（A 路径 + B 路径对账）。
//
// 顺序是有讲究的：**先算 B 路径的独立总量**，一来看窗口是否超上限（超了就
// 不用把几万行读进内存），二来它是 A 路径的参照。
func (s *Service) aggregateLive(ctx context.Context, q AssembleQuery, onRead bool) ([]PerfDimension, error) {
	cq := PerfCohortQuery{From: q.Window.From, To: q.Window.To, Domains: q.Domains}

	total, err := s.dep.Performance.CohortTotal(ctx, cq)
	if err != nil {
		return nil, err
	}
	if total.Received > PerfCohortMax {
		return nil, fmt.Errorf("%w: 窗口内 %d 张工单，上限 %d。请缩小 period 或按中心（scope）分别查看",
			ErrWindowTooLarge, total.Received, PerfCohortMax)
	}

	rows, err := s.dep.Performance.ListCohortOrders(ctx, cq)
	if err != nil {
		return nil, err
	}
	agg := GroupByDims(rows, time.Now().UTC())

	avail, err := s.dep.Performance.AggregateAvailabilityByDim(ctx, PerfAvailQuery{
		From: q.Window.From, To: q.Window.To, Domains: q.Domains,
	})
	if err != nil {
		return nil, err
	}

	clipped := s.availabilityClipped(ctx, q.Window)
	dims := buildDims(agg, avail, clipped)

	// A/B 对账：Σ 桶 与 那条不连资源表的独立 SQL 必须相等。不等 = 有行被漏掉
	// （典型就是把 LEFT JOIN 写成了 INNER JOIN）。
	//
	// `onRead` 只决定状态码（读 500 / 锁 409）：锁定那一刻这是"拒绝锁定"，
	// 不是"我们读错了" —— 两者都拒绝，但给前端的话不一样。
	if err := reconcileWithCohortTotal(dims, total, onRead); err != nil {
		return nil, err
	}
	return dims, nil
}

// reconcileWithCohortTotal 把 A 路径（Go 分组求和）与 B 路径（独立 SQL）对上。
//
// 只比 B 路径能算的 5 列（received / cancelled / resolved / labeled /
// rework_yes）—— 其余列（sla_* / repair_minutes_sum / avail_* / cost_*）需要
// props_json、跨方言时间差或另一张表，下推就是"两处各写一遍判定"（§4.1 的
// 裁定）。它们由"五维逐列相等"那条更强的断言覆盖。
func reconcileWithCohortTotal(dims []PerfDimension, want PerfCohortTotal, onRead bool) error {
	common, err := FiveDimCommonTotal(dims, onRead)
	if err != nil {
		return err
	}
	checks := []struct {
		field string
		want  int64
	}{
		{"received", int64(want.Received)},
		{"cancelled", int64(want.Cancelled)},
		{"resolved", int64(want.Resolved)},
		{"labeled", int64(want.Labeled)},
		{"rework_yes", int64(want.ReworkYes)},
	}
	for _, c := range checks {
		got, _ := common.Field(c.field)
		if got != c.want {
			return &PerfInvariantError{
				Dim: "all", Field: c.field, SumOfBuckets: got, Total: c.want, OnRead: onRead,
			}
		}
	}
	return nil
}

// buildDims 把"工单侧的 5 维桶"与"可用率侧的 5 维桶"合并成响应里的 5 个维度。
//
// 合并按 (dim, bucket) 做并集：两边可能各有对方没有的桶（一张单的设备登记了
// 供应商但窗口内没有状态样本，反之亦然）。**不做任何跨指标的相互解释** ——
// team 维两侧取的是不同的列（工单侧 assignee_team、可用率侧 owner_team），
// 所以同一维度下"工单指标"与"可用率指标"的桶不是同一批对象的桶。
func buildDims(agg []PerfAggRow, avail []PerfAvailRow, clipped bool) []PerfDimension {
	type ref struct{ dim, bucket string }
	index := map[ref]*PerfAdditive{}
	labels := map[ref]string{}
	order := map[string][]string{} // dim → bucket 列表（去重后排序）

	ensure := func(dim, bucket, label string) *PerfAdditive {
		k := ref{dim, bucket}
		got, ok := index[k]
		if !ok {
			got = &PerfAdditive{}
			index[k] = got
			if label == "" {
				label = mechops.PerfBucketLabel(dim, bucket)
			}
			labels[k] = label
			order[dim] = append(order[dim], bucket)
		}
		return got
	}
	for _, row := range agg {
		ensure(row.Dim, row.Bucket, row.BucketLabel).Add(row.Additive)
	}
	for _, row := range avail {
		got := ensure(row.Dim, row.Bucket, "")
		got.AvailUpCnt += row.UpCnt
		got.AvailTotalCnt += row.TotalCnt
	}

	dims := make([]PerfDimension, 0, len(mechops.PerfDims()))
	for _, dim := range mechops.PerfDims() {
		buckets := order[dim]
		sort.Strings(buckets)
		out := PerfDimension{
			Dim:     dim,
			Label:   mechops.PerfDimLabel(dim),
			Buckets: make([]PerfBucket, 0, len(buckets)),
		}
		for _, b := range buckets {
			add := *index[ref{dim, b}]
			out.Buckets = append(out.Buckets, PerfBucket{
				Bucket:   b,
				Label:    labels[ref{dim, b}],
				Additive: add,
				Metrics:  DeriveMetrics(add, clipped),
			})
		}
		total := SumBuckets(out)
		out.Total = PerfTotal{Additive: total, Metrics: DeriveMetrics(total, clipped)}
		dims = append(dims, out)
	}
	return dims
}

// dimsFromSnapshot 把快照行还原成 5 个维度。
//
// 顺序信任 `id`（= 写入顺序 = 维度设计序 × 桶字典序，store 的 GetSnapshot 按
// 它排序）。**不重算任何可加列** —— 快照就是"证明过的数"，重新聚合等于把
// 「锁定后不可改」这条验收撤销。
//
// 五维**必须齐**，缺一个 / 多一个都直接报错（不再是注释里的约定，见函数尾部）。
func dimsFromSnapshot(rows []mechops.PerformanceSnapshot, clipped bool) ([]PerfDimension, error) {
	byDim := map[string][]mechops.PerformanceSnapshot{}
	seenDim := make([]string, 0, len(mechops.PerfDims()))
	for _, row := range rows {
		if _, ok := byDim[row.Dim]; !ok {
			seenDim = append(seenDim, row.Dim)
		}
		byDim[row.Dim] = append(byDim[row.Dim], row)
	}
	out := make([]PerfDimension, 0, len(seenDim))
	for _, dim := range seenDim {
		buckets := make([]PerfBucket, 0, len(byDim[dim]))
		for _, row := range byDim[dim] {
			add := PerfAdditive{
				Received:         row.Received,
				Cancelled:        row.Cancelled,
				Resolved:         row.Resolved,
				SLAJudgeable:     row.SLAJudgeable,
				SLAMet:           row.SLAMet,
				Labeled:          row.Labeled,
				ReworkYes:        row.ReworkYes,
				RepairMinutesSum: row.RepairMinutesSum,
				AvailUpCnt:       row.AvailUpCnt,
				AvailTotalCnt:    row.AvailTotalCnt,
				CostCompleteN:    row.CostCompleteN,
				CostCompleteCent: row.CostCompleteCent,
				CostClosedN:      row.CostClosedN,
				CostKnownCent:    row.CostKnownCent,
			}
			buckets = append(buckets, PerfBucket{
				Bucket:   row.Bucket,
				Label:    row.BucketLabel,
				Additive: add,
				Metrics:  DeriveMetrics(add, clipped),
			})
		}
		d := PerfDimension{
			Dim:     dim,
			Label:   mechops.PerfDimLabel(dim),
			Buckets: buckets,
		}
		total := SumBuckets(d)
		d.Total = PerfTotal{Additive: total, Metrics: DeriveMetrics(total, clipped)}
		out = append(out, d)
	}
	// ---- 真护栏：按 `PerfDims()` 逐个校验五维齐备 ----
	//
	// ⚠️ 更正（QA 独立复验指出的）：这段原本只写了一句注释，声称"不补零，补零会
	// 让 FiveDimCommonTotal 对缺的那一维给全 0 并报红"。**那是错的** ——
	// FiveDimCommonTotal 只遍历**已提供的**维度，所以"快照少写一维"它根本看不见
	// （它只会比 4 个维度，4 个一样就通过）。即：那条注释描述的护栏不存在。
	//
	// 这条路径**不可达**（锁是单事务写全五维，且每维至少一个桶），但"不可达"
	// 不该由一句注释承担 —— 现在它是一条真断言：缺维 / 多出未知维都报读路径
	// 不变量错（→ 500 `mechops.performance_invariant_broken`，details 给 dim）。
	//
	// 为什么不改成"按 PerfDims() 补零"：补零会让缺失的那一维与其余四维**不等**
	// → FiveDimCommonTotal 报红，但报出来的是"某列 0 ≠ N"，读的人还得反推
	// "是不是少了一维"。直接说"哪一维不见了"比让下游猜便宜。
	ordered := make([]PerfDimension, 0, len(out))
	for _, want := range mechops.PerfDims() {
		hit := false
		for i := range out {
			if out[i].Dim == want {
				ordered = append(ordered, out[i])
				hit = true
				break
			}
		}
		if !hit {
			return nil, &PerfInvariantError{
				Dim: want, Field: invFieldDimMissing, OnRead: true,
			}
		}
	}
	if len(out) != len(ordered) {
		// 多出来的维度：只可能是快照行来自不认识的版本（维度闭集被改过）。
		extra := ""
		for _, d := range out {
			known := false
			for _, want := range mechops.PerfDims() {
				if d.Dim == want {
					known = true
					break
				}
			}
			if !known {
				extra = d.Dim
				break
			}
		}
		return nil, &PerfInvariantError{
			Dim: extra, Field: invFieldDimUnknown, OnRead: true,
		}
	}
	return ordered, nil
}

// availabilityClipped 判定"可用率窗口是否已超出状态流水保留期"（R-5）。
//
// 只**读** `RetentionPolicyNow(ctx).StatusHistoryDays`，**不给两张新表加保留期**
// （那会动 T-53 冻结的三表口径：`RetentionPolicy` 结构、`system_settings` 键、
// `/retention/status` 的断言，跨线连带）。
//
// 判定：清理把 `observed_at < now - days` 的样本删掉。若那个截止时刻**晚于**
// 窗口起点，窗口前段就已经被删了 → 分母不全 → clipped。保留期为 0（禁用清理）
// 时永不 clipped（数据都在）。
func (s *Service) availabilityClipped(ctx context.Context, win PeriodWindow) bool {
	days := s.RetentionPolicyNow(ctx).StatusHistoryDays
	if days <= 0 {
		return false
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days)
	return cutoff.After(win.From)
}

// ---------------------------------------------------------------------------
// §六、用例：读
// ---------------------------------------------------------------------------

// GetPerformance 是 GET /v1/mechops/performance。
func (s *Service) GetPerformance(ctx context.Context, sc Scope, q PerformanceQuery) (PerformanceView, error) {
	win, err := ParsePerfPeriod(q.Period)
	if err != nil {
		return PerformanceView{}, err
	}
	scopeKey, domains, err := perfScope(sc, q.Scope)
	if err != nil {
		return PerformanceView{}, err
	}
	dims, err := perfDimsSelection(q.Dims)
	if err != nil {
		return PerformanceView{}, err
	}
	asm, err := s.AssemblePerformance(ctx, AssembleQuery{
		Window: win, ScopeKey: scopeKey, Domains: domains, Dims: dims,
	})
	if err != nil {
		return PerformanceView{}, err
	}
	return performanceView(asm), nil
}

// performanceView 把装配结果摊成响应体。
func performanceView(asm PerfAssembly) PerformanceView {
	effective := int64(asm.Total.Received - asm.Total.Cancelled)
	if effective < 0 {
		effective = 0
	}
	return PerformanceView{
		PeriodKey:  asm.PeriodKey,
		PeriodFrom: asm.PeriodFrom,
		PeriodTo:   asm.PeriodTo,
		ScopeKey:   asm.ScopeKey,
		Source:     asm.Source,
		Locked:     asm.Locked,
		LockedAt:   asm.LockedAt,
		LockedBy:   asm.LockedBy,
		AsOf:       asm.AsOf,
		Cohort: PerfCohort{
			Received:  int64(asm.Total.Received),
			Cancelled: int64(asm.Total.Cancelled),
			Effective: effective,
		},
		Metrics:             asm.Metrics,
		Dimensions:          asm.Dims,
		LabeledRatio:        asm.LabeledRatio,
		Drift:               asm.Drift,
		AvailabilityClipped: asm.AvailabilityClipped,
	}
}

// ListPerformanceLocks 是 GET /v1/mechops/performance/locks。
//
// 只列调用者有权的范围：全域视野看全部，其他人只看自己那几个 `dom:`。
// 非 nil 的**空切片** = 什么都看不见（fail-closed）—— 传 nil 会变成"不限"，
// 那是最容易写错的一处（同 domFilter 的裁定）。
func (s *Service) ListPerformanceLocks(ctx context.Context, sc Scope, q PerformanceLocksQuery) ([]PerfLockRow, int64, error) {
	if s.dep.Performance == nil {
		return nil, 0, fmt.Errorf("%w: performance store is not wired", errs.ErrNotWiredYet)
	}
	var keys []string
	if !sc.AllDomains() {
		keys = append([]string{}, sc.Domains...)
	}
	return s.dep.Performance.ListLockedPeriods(ctx, keys, q.Page)
}

// ---------------------------------------------------------------------------
// §七、用例：锁
// ---------------------------------------------------------------------------

// LockPerformance 是 POST /v1/mechops/performance/locks —— 冻结一个
// `(period, scope)` 的绩效快照。
//
// 五步，顺序不能换：
//
//  1. 解析周期与范围（跨中心 403）。
//  2. 实时聚合 + **双路径对账**（A=桶求和，B=独立 SQL）。任一处不等 → 拒绝锁定
//     （409 mechops.performance_invariant_broken，details 给 dim/field/两者）。
//     → 「五维之和 = 总量」在被冻结的那一刻是**被主动证明过的**。
//  3. 空窗口拒绝（ErrNothingToLock）：0 个桶 = 0 行，「已锁」就没有载体。
//  4. **INSERT 全部桶行（单事务）**。重复锁靠唯一索引撞 409，不靠先查后写。
//  5. 返回锁信息（locked_at / locked_by / as_of 同一 `(period, scope)` 全行同值）。
//
// 这里那次"先查 GetSnapshot"只为**给出 details**（谁什么时候锁的）；并发正确性
// 由 `uk_perf_snapshot` 承担。撞索引后再回读一次，两条路径给出同一个 409 形状。
func (s *Service) LockPerformance(ctx context.Context, sc Scope, in LockPerformanceInput) (LockResult, error) {
	if s.dep.Performance == nil {
		return LockResult{}, fmt.Errorf("%w: performance store is not wired", errs.ErrNotWiredYet)
	}
	win, err := ParsePerfPeriod(in.Period)
	if err != nil {
		return LockResult{}, err
	}
	scopeKey, domains, err := perfScope(sc, in.Scope)
	if err != nil {
		return LockResult{}, err
	}

	// ② 已经锁过就早退（给 details 用；并发由唯一索引兜底）。
	if snap, err := s.dep.Performance.GetSnapshot(ctx, win.PeriodKey, scopeKey); err != nil {
		return LockResult{}, err
	} else if len(snap) > 0 {
		return LockResult{}, lockedFromSnapshot(win.PeriodKey, scopeKey, snap)
	}

	// ①② 实时聚合 + 对账（onRead=false → 409 而不是 500：这一刻是"拒绝锁定"，
	// 不是"我们读错了"）。
	asm, err := s.assembleForLock(ctx, AssembleQuery{Window: win, ScopeKey: scopeKey, Domains: domains})
	if err != nil {
		return LockResult{}, err
	}
	if len(asm.Dims) == 0 {
		return LockResult{}, &NothingToLockError{PeriodKey: win.PeriodKey, ScopeKey: scopeKey}
	}

	lockedAt := time.Now().UTC()
	asOf := asm.AsOf
	rows := snapshotRows(asm, win, scopeKey, lockedAt, sc.UserID, asOf)
	if len(rows) == 0 {
		return LockResult{}, &NothingToLockError{PeriodKey: win.PeriodKey, ScopeKey: scopeKey}
	}

	// ④ 单事务写入。撞唯一索引 = 有人先锁上了（并发窗口）。
	if err := s.dep.Performance.InsertSnapshot(ctx, rows); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			if snap, e := s.dep.Performance.GetSnapshot(ctx, win.PeriodKey, scopeKey); e == nil && len(snap) > 0 {
				return LockResult{}, lockedFromSnapshot(win.PeriodKey, scopeKey, snap)
			}
			return LockResult{}, &PeriodLockedError{
				PeriodKey: win.PeriodKey, ScopeKey: scopeKey,
				LockedAt: lockedAt, LockedBy: sc.UserID, AsOf: asOf,
			}
		}
		return LockResult{}, err
	}

	return LockResult{
		PeriodKey: win.PeriodKey,
		ScopeKey:  scopeKey,
		Locked:    true,
		LockedAt:  lockedAt,
		LockedBy:  sc.UserID,
		AsOf:      asOf,
		Buckets:   len(rows),
	}, nil
}

// assembleForLock 是锁定时走的聚合：**没有快照分支**（锁之前不该有快照），
// 且不变量用的是 409 语义（OnRead=false）。
func (s *Service) assembleForLock(ctx context.Context, q AssembleQuery) (PerfAssembly, error) {
	clipped := s.availabilityClipped(ctx, q.Window)
	dims, err := s.aggregateLive(ctx, q, false)
	if err != nil {
		return PerfAssembly{}, err
	}
	common, err := FiveDimCommonTotal(dims, false)
	if err != nil {
		return PerfAssembly{}, err
	}
	return PerfAssembly{
		PeriodKey: q.Window.PeriodKey, PeriodFrom: q.Window.From, PeriodTo: q.Window.To,
		ScopeKey: q.ScopeKey, Source: PerfSourceLive, AsOf: time.Now().UTC(),
		Dims: dims, Total: common, AvailabilityClipped: clipped,
	}, nil
}

// snapshotRows 把装配结果摊成快照行（5 维 × 桶）。
//
// 同一次锁写下的所有行带**同一个** locked_at / locked_by / as_of —— 由同一个
// 事务写入，所以"同值"不是约定而是结果（锁信息不需要第二张锁头表，这正是 §2.1
// 把锁头表合进快照表的理由）。
func snapshotRows(asm PerfAssembly, win PeriodWindow, scopeKey string, lockedAt time.Time, lockedBy uint64, asOf time.Time) []mechops.PerformanceSnapshot {
	out := make([]mechops.PerformanceSnapshot, 0, 5*8)
	for _, d := range asm.Dims {
		for _, b := range d.Buckets {
			a := b.Additive
			out = append(out, mechops.PerformanceSnapshot{
				PeriodKey:        win.PeriodKey,
				PeriodFrom:       win.From,
				PeriodTo:         win.To,
				ScopeKey:         scopeKey,
				Dim:              d.Dim,
				Bucket:           b.Bucket,
				BucketLabel:      b.Label,
				Received:         a.Received,
				Cancelled:        a.Cancelled,
				Resolved:         a.Resolved,
				SLAJudgeable:     a.SLAJudgeable,
				SLAMet:           a.SLAMet,
				Labeled:          a.Labeled,
				ReworkYes:        a.ReworkYes,
				RepairMinutesSum: a.RepairMinutesSum,
				AvailUpCnt:       a.AvailUpCnt,
				AvailTotalCnt:    a.AvailTotalCnt,
				CostCompleteN:    a.CostCompleteN,
				CostCompleteCent: a.CostCompleteCent,
				CostClosedN:      a.CostClosedN,
				CostKnownCent:    a.CostKnownCent,
				LockedAt:         lockedAt,
				LockedBy:         lockedBy,
				AsOf:             asOf,
			})
		}
	}
	return out
}

// lockedFromSnapshot 由既有快照行拼 409（**不重算**，只报"谁什么时候锁的"）。
func lockedFromSnapshot(periodKey, scopeKey string, snap []mechops.PerformanceSnapshot) error {
	return &PeriodLockedError{
		PeriodKey: periodKey,
		ScopeKey:  scopeKey,
		LockedAt:  snap[0].LockedAt,
		LockedBy:  snap[0].LockedBy,
		AsOf:      snap[0].AsOf,
	}
}

// ---------------------------------------------------------------------------
// §八、用例：导出与 drift
// ---------------------------------------------------------------------------

// ExportPerformance 是 GET /v1/mechops/performance/export 的取数侧。
//
// **未锁也允许导出**（那是最容易被当成"正式结论"带走的一份数，最该留痕），
// 所以结果里必须带上 `Source` —— 文件名后缀 `-live` 与审计 payload 的 source
// 都由它来。留痕在 handler 做（审计是 HTTP 层的事）。
func (s *Service) ExportPerformance(ctx context.Context, sc Scope, q PerformanceQuery) (PerformanceExport, error) {
	win, err := ParsePerfPeriod(q.Period)
	if err != nil {
		return PerformanceExport{}, err
	}
	scopeKey, domains, err := perfScope(sc, q.Scope)
	if err != nil {
		return PerformanceExport{}, err
	}
	dims, err := perfDimsSelection(q.Dims)
	if err != nil {
		return PerformanceExport{}, err
	}
	asm, err := s.AssemblePerformance(ctx, AssembleQuery{
		Window: win, ScopeKey: scopeKey, Domains: domains, Dims: dims,
	})
	if err != nil {
		return PerformanceExport{}, err
	}
	out := PerformanceExport{
		PeriodKey: win.PeriodKey,
		ScopeKey:  scopeKey,
		Source:    asm.Source,
		AsOf:      asm.AsOf,
		Dims:      make([]string, 0, len(asm.Dims)),
		Rows:      make([]PerfExportRow, 0, 5*8),
	}
	for _, d := range asm.Dims {
		out.Dims = append(out.Dims, d.Dim)
		for _, b := range d.Buckets {
			out.Rows = append(out.Rows, PerfExportRow{
				Dim: d.Dim, Bucket: b.Bucket, Label: b.Label,
				Additive: b.Additive, Metrics: b.Metrics,
			})
		}
	}
	return out, nil
}

// PerfDriftFor 数"锁后窗口内又被改动的工单"（锁信息由调用方给）。
//
// 快照一旦写下就不再变（不可改），但事实还在变 —— 两件事都要能看见。D-2 的
// 裁决是：**锁后补录落已锁窗口的单算下一期**（不重开锁、不重算），`drift` 就是
// 让"月报说 92%"与"列表里多出 3 张单"之间有解释的那个字段。
func (s *Service) PerfDriftFor(ctx context.Context, win PeriodWindow, scopeKey string, domains []string, asOf time.Time) (PerfDrift, error) {
	if s.dep.Performance == nil {
		return PerfDrift{}, fmt.Errorf("%w: performance store is not wired", errs.ErrNotWiredYet)
	}
	if asOf.IsZero() {
		return PerfDrift{}, nil
	}
	n, err := s.dep.Performance.CountDrift(ctx, PerfDriftQuery{
		From: win.From, To: win.To, Domains: domains, AsOf: asOf,
	})
	if err != nil {
		return PerfDrift{}, err
	}
	since := asOf
	return PerfDrift{Since: &since, Orders: n, Stale: n > 0}, nil
}
