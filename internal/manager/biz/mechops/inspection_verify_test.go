package mechops

// ---------------------------------------------------------------------------
// T-34 独立验证（一）：write_verify 的 dry-run 行为锁
//
// 这个文件只做一件事，但要做到底：**证明"下发端口"在 dry-run 路径下被调用 0 次，
// 而在非 dry-run 路径下被调用 1 次**（任务书第 3 条 / 设计 §4.4 ③）。
//
// 为什么必须写在包内：`deriveInspectionOutcome` 是非导出方法，而
// `CreateInspectionRun` 在 biz 层就把 `dry_run=false` 挡成 400（比任务书预期的
// "HTTP 层 400" 还硬一道 —— biz 层自己也不放行）。于是"端口真的接在后面"这件事
// 只能从包内直接驱动，**不能**靠 HTTP 用例证明。
//
// 断言的是行为（调用次数 + 结论），不是实现细节：不引用任何私有结构体字段。
// ---------------------------------------------------------------------------

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// verifyingActionPort 是计数版的下发端口替身。
//
// 只数次数：本文件的断言全部是"被调了 0 次还是 1 次"，不关心参数。
// 用 sync.Mutex 而不是 atomic：将来有人把它挪到并发用例里也不会假绿。
type verifyingActionPort struct {
	mu    sync.Mutex
	calls []uint64
	err   error
}

func (p *verifyingActionPort) Execute(_ context.Context, resourceID uint64, _ string, _ map[string]any, _ bool) (map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, resourceID)
	if p.err != nil {
		return nil, p.err
	}
	return map[string]any{"detail": "端口已执行"}, nil
}

func (p *verifyingActionPort) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func verifyQuietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// verifyWriteVerifyPlan 造一份只含一个 write_verify 项的计划。
func verifyWriteVerifyPlan(writeVerifyEnabled bool) *mechops.InspectionPlan {
	return &mechops.InspectionPlan{
		ID: 7, PlanCode: "PLAN-WV", Name: "写验证计划",
		CronSpec: "0 9 * * *", ScopeJSON: `{"section_code":"G3"}`,
		Enabled: true, WriteVerifyEnabled: writeVerifyEnabled,
	}
}

var verifyWriteVerifyItems = []CheckItem{
	{Code: "wv_stream", Title: "重新取流验证", Type: mechops.InspectionItemWriteVerify, Required: true,
		Target: &CheckTarget{ResourceType: "camera", MetricName: "online"}},
}

// deriveVerifyOutcome 用给定开关跑一次终态派生。
//
// 形参是接口类型而不是具体指针：**"端口未装配"必须是真正的 nil 接口**。
// 传一个 typed-nil（`var p *verifyingActionPort; Options{InspectionActions: p}`）
// 得到的是"非 nil 接口 + nil 指针"，`s.dep.InspectionActions == nil` 会判成 false
// 然后在 Execute 里 panic —— 这是 Go 的经典坑，不是被测代码的缺陷（bootstrap 里
// 写的是字面量 nil）。
func deriveVerifyOutcome(t *testing.T, plan *mechops.InspectionPlan, port InspectionActionPort, dryRun bool, resources []uint64) InspectionOutcome {
	t.Helper()
	svc := New(Options{Log: verifyQuietLog(), InspectionActions: port})
	ctx := context.Background()
	started := time.Date(2026, 3, 1, 9, 0, 0, 0, time.Local)
	return svc.deriveInspectionOutcome(ctx, plan, verifyWriteVerifyItems, dryRun, resources, nil,
		mechops.InspectionSourceManual, started, started.Add(10*time.Minute))
}

// TestVerifyWriteVerifyMatrix 逐格验证设计 §4.3 的关系矩阵。
//
// 五行（plan.write_verify_enabled × run.dry_run）里有一行本期不可达；
// 不可达的那一行**必须仍然能被证明"打开之后会发生什么"**，否则"功能在、被关着"
// 就退化成"根本没实现"。
func TestVerifyWriteVerifyMatrix(t *testing.T) {
	const target = uint64(42)
	resources := []uint64{target}

	t.Run("关闭开关=dry_run=true → skipped 且端口 0 次", func(t *testing.T) {
		port := &verifyingActionPort{}
		out := deriveVerifyOutcome(t, verifyWriteVerifyPlan(false), port, true, resources)
		if got := out.Results[0].State; got != mechops.InspectionResultSkipped {
			t.Fatalf("state = %q，want skipped（没开不是错，不许记 failed）", got)
		}
		if got := out.Results[0].Detail; got != mechops.InspectionReasonWriteVerifyDisabled {
			t.Fatalf("detail = %q，want %q", got, mechops.InspectionReasonWriteVerifyDisabled)
		}
		if n := port.Count(); n != 0 {
			t.Fatalf("下发端口被调用 %d 次，want 0（开关关着时连端口都不该碰）", n)
		}
	})

	t.Run("打开开关+dry_run=true → dry_run 且端口 0 次", func(t *testing.T) {
		port := &verifyingActionPort{}
		out := deriveVerifyOutcome(t, verifyWriteVerifyPlan(true), port, true, resources)
		if got := out.Results[0].State; got != mechops.InspectionResultDryRun {
			t.Fatalf("state = %q，want dry_run（不是 skipped，也不是 ok）", got)
		}
		if n := port.Count(); n != 0 {
			t.Fatalf("dry-run 路径下下发端口被调用 %d 次，want 0 —— 这就是第二道锁", n)
		}
		detail := out.Results[0].Detail
		if !strings.Contains(detail, "将对 resource_id=42") || !strings.Contains(detail, "演练") {
			t.Fatalf("dry-run 的 detail 必须写明「将对 X 执行 Y（演练）」：%q", detail)
		}
		if !strings.Contains(out.ReportMd, "写验证演练") || !strings.Contains(out.ReportMd, "演练不会向任何设备下发写操作") {
			t.Fatalf("报告里必须有独立的演练段（否则「演练」在报告上看不见）：\n%s", out.ReportMd)
		}
	})

	t.Run("打开开关+dry_run=false（本期不可达，包内直驱）→ 端口 1 次", func(t *testing.T) {
		port := &verifyingActionPort{}
		out := deriveVerifyOutcome(t, verifyWriteVerifyPlan(true), port, false, resources)
		if n := port.Count(); n != 1 {
			t.Fatalf("下发端口被调用 %d 次，want 1 —— 否则「功能在、被关着」不可证", n)
		}
		if port.calls[0] != target {
			t.Fatalf("下发的设备 = %d，want %d", port.calls[0], target)
		}
		if got := out.Results[0].State; got != mechops.InspectionResultOK {
			t.Fatalf("state = %q，want ok", got)
		}
	})

	t.Run("打开开关+dry_run=false+端口未装配 → failed 且端口 0 次", func(t *testing.T) {
		out := deriveVerifyOutcome(t, verifyWriteVerifyPlan(true), nil, false, resources)
		if got := out.Results[0].State; got != mechops.InspectionResultFailed {
			t.Fatalf("state = %q，want failed（绝不静默成功）", got)
		}
		if got := out.Results[0].Detail; got != mechops.InspectionReasonActionNotWired {
			t.Fatalf("detail = %q，want %q", got, mechops.InspectionReasonActionNotWired)
		}
	})

	t.Run("打开开关但 scope 解析出 0 台设备 → skipped，端口 0 次", func(t *testing.T) {
		port := &verifyingActionPort{}
		out := deriveVerifyOutcome(t, verifyWriteVerifyPlan(true), port, false, nil)
		if got := out.Results[0].State; got != mechops.InspectionResultSkipped {
			t.Fatalf("state = %q，want skipped（没有可下发的对象，不许写成 ok）", got)
		}
		if n := port.Count(); n != 0 {
			t.Fatalf("没有设备时下发端口被调用 %d 次，want 0", n)
		}
	})
}

// TestVerifyWriteVerifyPortErrorBecomesFailed 钉住"端口报错 → 该项 failed"，
// 而不是被吞成 ok/skipped：吞掉的话"写验证失败"在报告上会看起来像"验过了"。
func TestVerifyWriteVerifyPortErrorBecomesFailed(t *testing.T) {
	port := &verifyingActionPort{err: errsNew("device unreachable")}
	out := deriveVerifyOutcome(t, verifyWriteVerifyPlan(true), port, false, []uint64{42})
	if got := out.Results[0].State; got != mechops.InspectionResultFailed {
		t.Fatalf("state = %q，want failed", got)
	}
	if !strings.Contains(out.Results[0].Detail, "action_failed") {
		t.Fatalf("detail 必须带上失败原因：%q", out.Results[0].Detail)
	}
	if out.State != mechops.InspectionFailed {
		t.Fatalf("run 终态 = %q，want failed（有 failed 项就是 failed）", out.State)
	}
}

// TestVerifyInspectionRunCodeIsUniqueWithPinnedClock 把 run_code 的唯一性
// 从"墙钟精度"这个变量里摘出来：**now 钉成同一个值**，连生成 2000 条，
// 全部必须互异。
//
// 这条用例不依赖机器时钟台阶（本机 512.8µs、别处可能更细），因此在任何机器上
// 都可复现；旧实现（`IR-%d-%s` + 纳秒格式化）在这里必然红，因为它对同一个 now
// 只能产出同一个串。
func TestVerifyInspectionRunCodeIsUniqueWithPinnedClock(t *testing.T) {
	// 只取 200 次：唯一性若来自"进程内序号"，两次就够；若来自时钟，2000 次也
	// 救不回来（同一 now 只能产出同一个串）。刻意不取大值 —— 序号是**本包共享**
	// 的原子计数器（NewOrderNo 也用它），压测它属于 order_no_test 的事。
	pinned := time.Date(2026, 3, 1, 9, 0, 0, 123456789, time.Local)
	seen := make(map[string]bool, 200)
	for i := 0; i < 200; i++ {
		code := newInspectionRunCode(7, pinned)
		if len(code) > 80 {
			t.Fatalf("run_code 超列宽（80）：%d 字符 %q", len(code), code)
		}
		// 时间前缀保留给运维排查：同一秒内的 run_code 必须仍能看出是哪一秒。
		if !strings.HasPrefix(code, "IR-7-20260301T090000") {
			t.Fatalf("run_code 前缀应是 IR-<plan>-<yyyymmddThhmmss>：%q", code)
		}
		if seen[code] {
			t.Fatalf("第 %d 次与之前生成了同一个 run_code %q —— 唯一性不能从时钟取", i, code)
		}
		seen[code] = true
	}
}

// errsNew 避免为一行错误引入额外 import（errors.New 的等价格式）。
func errsNew(msg string) error { return &verifyError{msg: msg} }

type verifyError struct{ msg string }

func (e *verifyError) Error() string { return e.msg }
