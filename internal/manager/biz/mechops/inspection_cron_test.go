package mechops

// ---------------------------------------------------------------------------
// T-34 验收（二）：cron 薄包装
//
// 这个文件里最重要的一条不是"合法表达式能算"，而是**永不成立的表达式必须被
// 挡住**：`0 0 31 2 *`（2 月 31 日）语法完全合法，而 robfig 的 Next 对它返回
// 零值 time.Time{}；`time.Time{}.Before(now)` **恒真** —— 不判零值就会让这类
// 计划每 30 秒触发一次。
//
// 两道防线都在这条链上：
//
//	写入时  ValidateInspectionCron   → 400（POST/PATCH）
//	每轮    InspectionCronNext       → 零值变成 error，Pass A 跳过 + Warn
//
// 下面第一条用例先把"零值"这个事实钉住（直接调 robfig），再验两道防线。
// ---------------------------------------------------------------------------

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestRobfigNextReturnsZeroForNeverFiringSpec 钉住这条链的根因。
//
// 它不测我们的代码，测的是**依赖的行为**。依赖哪天改了（比如返回 error 而不
// 是零值），这里会红，而下一个人会知道"两道防线可以简化成一道"。
func TestRobfigNextReturnsZeroForNeverFiringSpec(t *testing.T) {
	sched, err := cron.ParseStandard("0 0 31 2 *")
	if err != nil {
		t.Fatalf("`0 0 31 2 *` 语法**是合法的**（2 月没有 31 日，但表达式能解析）: %v", err)
	}
	next := sched.Next(time.Now())
	if !next.IsZero() {
		t.Fatalf("robfig 对永不成立的表达式应返回零值，got %v（这条前提变了，请重读设计 §2.3）", next)
	}
	// 零值比任何时刻都早 —— 这就是"每 30 秒触发一次"的成因。
	if !next.Before(time.Now()) {
		t.Fatal("零值应当早于 now（time.Time{}.Before(now) 恒真）")
	}
}

func TestInspectionCronNextTable(t *testing.T) {
	// 固定基准：本地时区 2026-03-01 00:00（不是 UTC，见 §8.4）。
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.Local)

	cases := []struct {
		name  string
		spec  string
		after time.Time
		want  time.Time
	}{
		{"每天 09:00", "0 9 * * *", base, time.Date(2026, 3, 1, 9, 0, 0, 0, time.Local)},
		{"每 5 分钟", "*/5 * * * *", base, time.Date(2026, 3, 1, 0, 5, 0, 0, time.Local)},
		{"周一 09:00（当天是周日）", "0 9 * * 1", base, time.Date(2026, 3, 2, 9, 0, 0, 0, time.Local)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := InspectionCronNext(c.spec, time.Local, c.after)
			if err != nil {
				t.Fatalf("InspectionCronNext(%q): %v", c.spec, err)
			}
			if !got.Equal(c.want) {
				t.Fatalf("next = %v, want %v", got, c.want)
			}
		})
	}
}

// TestInspectionCronUsesLocalTimezone 钉住"cron 按进程本地时区算"。
//
// 按 UTC 算的话，"09:00 的计划"在东八区会 17:00 触发，而且日志里看不出原因。
// 断言的是**偏移量**而不是字符串：CI 换时区时这条会暴露口径不一致。
func TestInspectionCronUsesLocalTimezone(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.Local)
	got, err := InspectionCronNext("0 9 * * *", time.Local, base)
	if err != nil {
		t.Fatalf("InspectionCronNext: %v", err)
	}
	if h, _, _ := got.Clock(); h != 9 {
		t.Fatalf("按本地时区应算出 09:00，got %02d:%02d（%v）", got.Hour(), got.Minute(), got)
	}
	_, localOffset := base.Zone()
	_, gotOffset := got.Zone()
	if localOffset != gotOffset {
		t.Fatalf("返回值的时区必须与 time.Local 一致：base offset=%d got=%d", localOffset, gotOffset)
	}
}

func TestInspectionCronNextRejectsNeverFiring(t *testing.T) {
	// 第二道防线：零值 → error（不是"很久以前"）。
	if _, err := InspectionCronNext("0 0 31 2 *", time.Local, time.Now()); err == nil {
		t.Fatal("永不成立的表达式必须返回错误（否则计划每 30 秒触发一次）")
	} else if !strings.Contains(err.Error(), "never fires") {
		t.Fatalf("错误应说明 never fires，got %v", err)
	}
}

func TestInspectionCronNextRejectsInvalidSpec(t *testing.T) {
	for _, spec := range []string{"", "not a cron", "0 9 * *", "60 9 * * *", "* * * * * *", "0 9 * * MON#9"} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("非法 spec %q 让解析 panic 了：%v", spec, r)
				}
			}()
			if _, err := InspectionCronNext(spec, time.Local, time.Now()); err == nil {
				t.Fatalf("非法 spec %q 必须返回错误", spec)
			} else if !strings.Contains(err.Error(), errs.ErrInvalid.Error()) {
				t.Fatalf("必须是 invalid（→ 400），got %v", err)
			}
		}()
	}
}

func TestValidateInspectionCron(t *testing.T) {
	ok := []string{"0 9 * * *", "*/30 * * * *", "0 9 * * 1-5", " 0 9 * * * "}
	for _, spec := range ok {
		if err := ValidateInspectionCron(spec); err != nil {
			t.Fatalf("%q 应通过：%v", spec, err)
		}
	}
	// 空、超长、语法非法、永不成立 —— 四种都必须在**写入时**被拦住。
	bad := []string{"", "   ", strings.Repeat("a", 65), "0 9 * *", "0 0 31 2 *"}
	for _, spec := range bad {
		if err := ValidateInspectionCron(spec); err == nil {
			t.Fatalf("%q 必须被拒绝（第一道防线在写入时）", spec)
		}
	}
}

func TestInspectionCronSpecsEqual(t *testing.T) {
	same := [][2]string{
		{"0 9 * * 1", " 0 9 * * 1 "},
		{"*/5 * * * *", "*/5 * * * *"},
	}
	for _, pair := range same {
		if !InspectionCronSpecsEqual(pair[0], pair[1]) {
			t.Fatalf("%q 与 %q 语义相同，不该判成变化（会重置 last_scheduled_at → 多补一次）", pair[0], pair[1])
		}
	}
	diff := [][2]string{
		{"0 9 * * 1", "0 10 * * 1"},
		{"0 9 * * 1", "0 9 * * 2"},
		{"0 9 * * *", "*/5 * * * *"},
	}
	for _, pair := range diff {
		if InspectionCronSpecsEqual(pair[0], pair[1]) {
			t.Fatalf("%q 与 %q 语义不同，必须判成变化", pair[0], pair[1])
		}
	}
	// 两边都非法时退回字符串比较，不 panic。
	if !InspectionCronSpecsEqual("bogus", "bogus") || InspectionCronSpecsEqual("bogus", "other") {
		t.Fatal("非法表达式应退回字符串比较")
	}
}

func TestInspectionNextFireBaseline(t *testing.T) {
	svc := newInspectionService()
	base := time.Date(2026, 3, 1, 8, 0, 0, 0, time.Local)

	t.Run("从未调度过 → 基线取 created_at", func(t *testing.T) {
		plan := planWith("0 9 * * *", base, nil)
		next, ok := svc.inspectionNextFire(plan, base)
		if !ok {
			t.Fatal("应能算出下一跳")
		}
		want := time.Date(2026, 3, 1, 9, 0, 0, 0, time.Local)
		if !next.Equal(want) {
			t.Fatalf("next = %v, want %v", next, want)
		}
	})

	t.Run("已调度过 → 基线取 last_scheduled_at（不是 created_at）", func(t *testing.T) {
		last := base.Add(24 * time.Hour)
		plan := planWith("0 9 * * *", base, &last)
		next, ok := svc.inspectionNextFire(plan, last)
		if !ok {
			t.Fatal("应能算出下一跳")
		}
		want := time.Date(2026, 3, 2, 9, 0, 0, 0, time.Local)
		if !next.Equal(want) {
			t.Fatalf("next = %v, want %v（基线用错会让「最多补一次」失效）", next, want)
		}
	})

	t.Run("永不成立 → ok=false（Pass A 据此跳过 + Warn）", func(t *testing.T) {
		plan := planWith("0 0 31 2 *", base, nil)
		if _, ok := svc.inspectionNextFire(plan, base); ok {
			t.Fatal("永不成立的表达式必须返回 ok=false")
		}
	})

	t.Run("nil 计划 → ok=false，不 panic", func(t *testing.T) {
		if _, ok := svc.inspectionNextFire(nil, base); ok {
			t.Fatal("nil 计划不该算出下一跳")
		}
	})
}

// TestNewInspectionRunCodeUniqueWithinOneWallClockTick 是 QA 缺陷 1 的回归用例。
//
// 缺陷本体：`run_code` 曾经用 `now.Format("20060102T150405.000000000")` 生成 ——
// 看起来精确到纳秒，但**真实墙钟有量化台阶**（本机实测相邻采样的台阶约 0.5ms），
// 于是同一秒内两次补传会拿到同一个 run_code，第二条撞 uk_insp_run_code 变 409。
// 而"断网合并补传"正是本任务的核心场景。
//
// 这条用例把 `now` **钉成同一个值**：旧实现（只用时间戳）下 2000 次调用全部
// 相同，必然红；修复后唯一性来自 48 bit 随机后缀（见 newInspectionRunCode 与
// NewOrderNo 上方"编号唯一性有两条路"），所以几乎必然互不相同 —— 2000 次抽取
// 在 2^48 空间里的碰撞概率约 7e-9，不是这条用例会偶发红的量级。
// 用同一个 now 而不是"连发两次"，是为了**不依赖机器时钟的台阶大小** —— 后者
// 换台机器/换操作系统就可能绿，那是最糟的一类用例。
func TestNewInspectionRunCodeUniqueWithinOneWallClockTick(t *testing.T) {
	now := time.Date(2026, 3, 1, 9, 0, 0, 123456789, time.Local)
	const n = 2000

	seen := make(map[string]int, n)
	for i := 0; i < n; i++ {
		code := newInspectionRunCode(7, now)
		if prev, dup := seen[code]; dup {
			t.Fatalf("同一个 now 下第 %d 与第 %d 次生成了同一个 run_code %q —— "+
				"唯一键会变成 409，而不同 client_op_id 的两条补传本该并存", i, prev, code)
		}
		seen[code] = i
		// 前缀必须仍是可读的 IR-<plan>-<时间>：运维排查要从 run_code 看出时间。
		if !strings.HasPrefix(code, "IR-7-20260301T090000-") {
			t.Fatalf("run_code 前缀被改坏：%q", code)
		}
		if len(code) > 80 {
			t.Fatalf("run_code 超列宽（80）：%d 字符 %q", len(code), code)
		}
	}
}

// TestValidateInspectionCronHasDedicatedSentinel 钉住设计 §2.2/§2.3 的错误码契约。
//
// 要 400 **`mechops.invalid_cron`**（前端据此直接高亮 cron 输入框），而不是公共的
// `mechops.invalid_argument`。两个哨兵必须同时命中：专用码给前端，errs.ErrInvalid
// 保证状态码仍是 400（否则 mapError 会落到 default 变成 500）。
func TestValidateInspectionCronHasDedicatedSentinel(t *testing.T) {
	for _, spec := range []string{"", "0 0 31 2 *", "not a cron", strings.Repeat("a", 65)} {
		err := ValidateInspectionCron(spec)
		if err == nil {
			t.Fatalf("%q 应被拒绝", spec)
		}
		if !errors.Is(err, ErrInvalidCron) {
			t.Fatalf("%q 必须命中 ErrInvalidCron（→ 400 mechops.invalid_cron），got %v", spec, err)
		}
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("%q 必须同时命中 errs.ErrInvalid（否则状态码会变成 500），got %v", spec, err)
		}
	}
	if err := ValidateInspectionCron("0 9 * * *"); err != nil {
		t.Fatalf("合法表达式被拒：%v", err)
	}
}
