package mechops

// ---------------------------------------------------------------------------
// T-34 cron：robfig/cron 的薄包装（不 import biz/report）
//
// 依赖已经在 go.mod:31（`github.com/robfig/cron/v3 v3.0.1`），且主树的
// biz/report/cron.go 与 biz/flow/scheduler.go 已经在用。所以本节的问题**不是
// "引不引依赖"，而是"复用哪一层"**：
//
//	import biz/report      ❌ 跨 BC。report 的任何重构都会变成 mechops 的编译风险，
//	                          而为了 10 行代码付这个代价不值。
//	本文件薄包装（本设计）  ✅ 同一份第三方库、同一套 cron 语义（"0 9 * * 1" 在
//	                          两处必然是同一个意思），但没有跨 BC 依赖。
//	自己实现 5 字段解析      ❌ 200+ 行纯亏，而且"两套 cron 语义"里更容易让
//	                          `0 0 31 2 *` 这类永不触发的表达式静默通过。
//
// 与 biz/report/scheduler.go 的取舍一致：**只借 parser，不用它的调度器** ——
// 调度由本域的 ticker 驱动（RunInspectionLoop）。
// ---------------------------------------------------------------------------

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// InspectionCronNext 算下一次触发时刻（严格晚于 after），时区由调用方给。
//
// ⚠️ **返回零值 = 该表达式永不触发**（如 `0 0 31 2 *`）。robfig 的 Next 对这种
// 表达式返回 time.Time{}，而 `time.Time{}.Before(now)` **恒真** —— 不判零值
// 就会让这类计划每 30 秒触发一次。调用方（Pass A）必须显式判零值。
//
// 这里同时把零值当成 error 返回一道：两道防线是刻意的 —— 调用方读的是
// (time, ok) 而不是靠"记得判零值"。
func InspectionCronNext(spec string, loc *time.Location, after time.Time) (time.Time, error) {
	if loc == nil {
		loc = time.Local
	}
	sched, err := cron.ParseStandard(strings.TrimSpace(spec))
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %w", errs.ErrInvalid, err)
	}
	next := sched.Next(after.In(loc))
	if next.IsZero() {
		// 永不成立的表达式（`0 0 31 2 *`）。**必须在这里拦住**：见上面的注释。
		return time.Time{}, fmt.Errorf("%w: cron %q never fires", errs.ErrInvalid, spec)
	}
	return next.In(loc), nil
}

// ErrInvalidCron 标记"这份 cron 表达式不可用"：语法错，或语法合法但永不触发。
//
// 为什么要单独一个哨兵而不是复用 errs.ErrInvalid（设计 §2.2 明写"错误码用本域
// `ErrInvalidCron`，`mapError` 分支排在 `errs.ErrInvalid` 之前"）：
// `mechops.invalid_argument` 是所有 400 的公共码，前端拿到它只能说"参数不对"，
// 必须再去读 `reason`/`error` 文本才知道是哪个字段错了；而计划表单里 cron 是
// 唯一需要"高亮到输入框"的字段。开销只有一个 mapError 分支，值。
//
// 它同时 wrap `errs.ErrInvalid`：400 这个状态码不变，变的只是细分的 code。
var ErrInvalidCron = errors.New("invalid cron spec")

// ValidateInspectionCron 在**写入时**校验（POST/PATCH 返回 400 `mechops.invalid_cron`）。
//
// 这是第一道防线：cron 表达式解析失败的计划**永远不会触发**，而"永远不触发"
// 在监控里看起来和"计划还没到点"一模一样。report 的 ValidateCronSpec 出于同一
// 理由存在（"reject a bad custom cron at create time rather than silently never
// firing"）。
//
// 除了语法，还要求"至少能算出一次"：`0 0 31 2 *` 语法合法但永不成立，放进来
// 就是一条永远不跑的计划。设计 §2.3 第 160 行要求这类表达式按 invalid 处置；
// 本实现**在写入时就拒**（而不是只靠每轮调度兜底），因为让一条永不触发的计划
// 进库，等于把"看起来正常但永远不跑"变成默认可能。
func ValidateInspectionCron(spec string) error {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return fmt.Errorf("%w: %w: cron_spec is required", ErrInvalidCron, errs.ErrInvalid)
	}
	if len(trimmed) > 64 {
		return fmt.Errorf("%w: %w: cron_spec exceeds 64 characters", ErrInvalidCron, errs.ErrInvalid)
	}
	if _, err := InspectionCronNext(trimmed, time.Local, time.Now()); err != nil {
		return fmt.Errorf("%w: %w: cron_spec %q never fires or cannot be parsed", ErrInvalidCron, errs.ErrInvalid, trimmed)
	}
	return nil
}

// InspectionCronSpecsEqual 判断两个表达式**语义**是否相同（去空白 + 解析后
// 逐字段比较）。
//
// 存在的唯一理由：PATCH 换 cron 时要决定"要不要重置 last_scheduled_at"。
// 用字符串比较会把 "0 9 * * 1" 与 "0 9 * * 1 "（多个空格）判成不同的表达式，
// 于是每次 PATCH 都重置调度状态；而重置会让"已经补过的那次"再补一次。
func InspectionCronSpecsEqual(a, b string) bool {
	pa, errA := cron.ParseStandard(strings.TrimSpace(a))
	pb, errB := cron.ParseStandard(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		// 任一解析失败时退回字符串比较（失败方本来就不会被调度）。
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	sa, okA := pa.(*cron.SpecSchedule)
	sb, okB := pb.(*cron.SpecSchedule)
	if !okA || !okB {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return sa.Location == sb.Location &&
		sa.Minute == sb.Minute &&
		sa.Hour == sb.Hour &&
		sa.Dom == sb.Dom &&
		sa.Month == sb.Month &&
		sa.Dow == sb.Dow
}

// inspectionCronLoc 是调度使用的时区。
//
// **必须是 time.Local**，与 time.Now() 写入的 started_at / created_at 同源。
// 按 UTC 算的话，"09:00 的计划"在东八区会 17:00 触发，且日志里看不出原因 ——
// 域内已有四种时间口径，不要引入第五种。
func inspectionCronLoc() *time.Location { return time.Local }
