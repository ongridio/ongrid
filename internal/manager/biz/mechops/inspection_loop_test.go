package mechops

// ---------------------------------------------------------------------------
// T-34 验收（四）：调度循环
//
// 五条，每条都对应一个"做错了没人会立刻发现"的点：
//
//	① **最多补一次**：停机 2 小时、每小时一次的计划 → 恢复后只产生 **1** 条 run
//	② `last_scheduled_at` 推进到 **now**（不是推进到 next）
//	③ invalid 计划（坏 cron / 坏 JSON）**不影响其他计划**，也不 panic
//	④ running 超过 2h → aborted(timeout_reaped)（**不加第五个终态**）
//	⑤ `TestWriteVerifyDryRunDoesNotDispatch`：dry-run 端口 0 次 / 非 dry-run 1 次
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// fixedInspectionNow 是一个**槽位中间**的固定时刻（某小时的 :30:00）。
//
// ⚠️ 时间相关的用例必须自己给时钟，不能用 time.Now()。这条是实测踩出来的：
// `0 * * * *` 的计划在 23:59:50 这类时刻，"下一跳"（次日 00:00）会落在
// now+30s 之内 —— 于是"第二拍不该再补"这条断言会因为**跑测试的时刻**而红，
// 而代码是对的。本文件的用例是 00:00:15 那次跑红的（整点边界）。
//
// 为什么是 :30:00 而不是 :00:00（下一个改这条用例的人需要知道这不是随便挑的）：
//
//	cron 是 `0 * * * *`（每整点一次）。基线被推进到 now 之后，后续每拍在
//	now+30s / now+60s。要断言"第二拍不该再补"，就必须保证这几拍之内**不会
//	跨过任何一个整点**：
//	  - now = :00:00 → 基线就是整点，下一跳是下一个整点，安全；但 :00:00
//	    恰好是"这一拍就该触发"的时刻，用它当基线会让"已到点"和"未到点"
//	    两个分支在同一条用例里混着走，读起来分不清。
//	  - now = :59:30 → 下一跳 :00:00 落在 now+30s 之内 → 第二拍**真的到点了**，
//	    建第二条是正确行为，而断言要求它不发生 → 假红（实测过）。
//	  - now = :30:00 → 离前后两个整点各 30 分钟，而每拍只走 30 秒，
//	    两三拍内跨不过任何边界，且明确落在"未到点"那一侧。
//
// 一句话：**"最多补一次"是相对某个 now 说的，用例必须自己指定那个 now。**
func fixedInspectionNow() time.Time {
	return time.Date(2026, 3, 1, 10, 30, 0, 0, time.Local)
}

// duePlan 造一份"已经到点"的计划（每小时一次，上次调度在 2 小时前）。
func duePlan(t *testing.T, repo *fakeInspectionRepo, code string, now time.Time) *mechops.InspectionPlan {
	t.Helper()
	last := now.Add(-2 * time.Hour)
	plan := seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, func(p *mechops.InspectionPlan) {
			p.PlanCode = code
			p.CronSpec = "0 * * * *"
			p.Name = code
			p.LastScheduledAt = &last
		})
	return plan
}

// TestScanInspectionCatchUpAtMostOnce 覆盖 ①②。
//
// 场景：每小时一次的计划，停机 2 小时（last_scheduled_at = now-2h）。恢复后
// 每 30 秒一拍，连跑三拍 —— 必须只产生 **1 条 run**。
//
// 如果 last_scheduled_at 被推进到 **next**（而不是 now），第一拍建完 run 之后
// 基线只前进 1 小时，第二拍会发现"下一跳（now+1h-2h=now-1h）也已过点" → 再补
// 一次。停机越久，恢复瞬间补得越多。
func TestScanInspectionCatchUpAtMostOnce(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	now := fixedInspectionNow()
	plan := duePlan(t, repo, "PLAN-HOURLY", now)

	res, err := svc.ScanInspection(context.Background(), now)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Created != 1 {
		t.Fatalf("停 2 小时后恢复应补 **1** 条 run，got %d（created=%d skipped=%d invalid=%d failed=%d）",
			res.Created, res.Created, res.Skipped, res.Invalid, res.Failed)
	}
	if len(repo.runs) != 1 {
		t.Fatalf("库里 run 数 = %d，want 1", len(repo.runs))
	}

	// ② 基线必须推进到 now，**不是** next。
	stored, err := repo.GetPlan(context.Background(), plan.ID)
	if err != nil {
		t.Fatalf("get plan: %v", err)
	}
	if stored.LastScheduledAt == nil {
		t.Fatal("last_scheduled_at 必须被推进（否则下一拍会再补一次）")
	}
	if !stored.LastScheduledAt.Equal(now) {
		t.Fatalf("last_scheduled_at = %v，want **now** = %v（推进到 next 会变成每个时间点都补）",
			*stored.LastScheduledAt, now)
	}

	// 紧接着的两拍（模拟 30s ticker）什么都不做。
	for i := 0; i < 2; i++ {
		now = now.Add(30 * time.Second)
		res, err = svc.ScanInspection(context.Background(), now)
		if err != nil {
			t.Fatalf("scan %d: %v", i, err)
		}
		if res.Created != 0 {
			t.Fatalf("第 %d 拍不该再补，got created=%d", i+2, res.Created)
		}
	}
	if len(repo.runs) != 1 {
		t.Fatalf("三拍之后库里 run 数 = %d，want 1（「最多补一次」）", len(repo.runs))
	}
	if repo.scheduleCalls != 1 {
		t.Fatalf("CreateScheduledRun 调用次数 = %d，want 1", repo.scheduleCalls)
	}
}

func TestScanInspectionSkipsWhenNotDue(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	now := fixedInspectionNow()
	seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, func(p *mechops.InspectionPlan) {
			p.CronSpec = "0 * * * *"
			p.LastScheduledAt = &now // 下一跳在下一个整点（11:00），离 now 还有 30 分钟
		})

	res, err := svc.ScanInspection(context.Background(), now)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Created != 0 || res.Skipped != 1 {
		t.Fatalf("未到点应 skipped=1 created=0，got created=%d skipped=%d", res.Created, res.Skipped)
	}
	if len(repo.runs) != 0 {
		t.Fatalf("未到点不该建 run，got %d", len(repo.runs))
	}
}

// TestScanInspectionInvalidPlanDoesNotStopOthers 覆盖 ③。
func TestScanInspectionInvalidPlanDoesNotStopOthers(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	now := fixedInspectionNow()
	last := now.Add(-2 * time.Hour)

	// ① 永不成立的 cron（`0 0 31 2 *`）—— 不做零值判断的话它会**每拍触发一次**。
	seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, func(p *mechops.InspectionPlan) {
			p.PlanCode, p.Name, p.CronSpec = "PLAN-NEVER", "永不触发", "0 0 31 2 *"
			p.LastScheduledAt = &last
		})
	// ② 坏 scope_json（手改 DB / 回滚残留）。
	seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, func(p *mechops.InspectionPlan) {
			p.PlanCode, p.Name = "PLAN-BADSCOPE", "坏 scope"
			p.CronSpec = "0 * * * *"
			p.ScopeJSON = `{"section_code":`
			p.LastScheduledAt = &last
		})
	// ③ 坏 check_items_json。
	seedPlan(t, repo, []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		InspectionScope{SectionCode: "TUN-A"}, func(p *mechops.InspectionPlan) {
			p.PlanCode, p.Name = "PLAN-BADITEMS", "坏 items"
			p.CronSpec = "0 * * * *"
			p.CheckItemsJSON = `not json`
			p.LastScheduledAt = &last
		})
	// ④ 健康的计划 —— 必须照跑。
	healthy := duePlan(t, repo, "PLAN-HEALTHY", now)

	res, err := svc.ScanInspection(context.Background(), now)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Plans != 4 {
		t.Fatalf("plans = %d，want 4", res.Plans)
	}
	if res.Invalid != 3 {
		t.Fatalf("invalid = %d，want 3（永不成立 / 坏 scope / 坏 items）", res.Invalid)
	}
	if res.Created != 1 {
		t.Fatalf("健康计划必须照跑，created = %d", res.Created)
	}
	if len(repo.runs) != 1 {
		t.Fatalf("库里 run 数 = %d，want 1（坏计划一条都不许建）", len(repo.runs))
	}
	for _, r := range repo.runs {
		if r.PlanID != healthy.ID {
			t.Fatalf("建出来的 run 属于计划 %d，want %d", r.PlanID, healthy.ID)
		}
	}

	// 永不成立的那个计划：**连补拍都不许触发**（跑第二拍验证零值防线）。
	res, err = svc.ScanInspection(context.Background(), now.Add(30*time.Second))
	if err != nil {
		t.Fatalf("scan 2: %v", err)
	}
	if res.Created != 0 || len(repo.runs) != 1 {
		t.Fatalf("第二拍不该再建任何 run（永不成立的计划每拍触发 = 零值没判），created=%d runs=%d",
			res.Created, len(repo.runs))
	}
}

func TestScheduledRunShape(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	duePlan(t, repo, "PLAN-SHAPE", time.Now())

	if _, err := svc.ScanInspection(context.Background(), time.Now()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(repo.runs) != 1 {
		t.Fatalf("runs = %d", len(repo.runs))
	}
	var run *mechops.InspectionRun
	for _, r := range repo.runs {
		run = r
	}
	if run.Source != mechops.InspectionSourceScheduler {
		t.Fatalf("source = %q，want scheduler", run.Source)
	}
	if run.State != mechops.InspectionRunning {
		t.Fatalf("state = %q，want running（唯一的非终态）", run.State)
	}
	if !run.DryRun {
		t.Fatal("调度产生的 run 必须 dry_run=true（本期强制）")
	}
	if run.FinishedAt != nil {
		t.Fatalf("running 的 run 不该有 finished_at，got %v", run.FinishedAt)
	}
}

// TestScanInspectionReapsStaleRunningRuns 覆盖 ④。
func TestScanInspectionReapsStaleRunningRuns(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	ctx := context.Background()
	now := time.Now()

	stale := now.Add(-3 * time.Hour)    // 超过 2h → 回收
	fresh := now.Add(-30 * time.Minute) // 未超时 → 保持 running
	if err := repo.CreateRun(ctx, &mechops.InspectionRun{
		RunCode: "IR-STALE", PlanID: 1, Source: mechops.InspectionSourceScheduler,
		State: mechops.InspectionRunning, DryRun: true, StartedAt: stale,
		ResultsJSON: "[]", ReportMd: "",
	}); err != nil {
		t.Fatalf("seed stale: %v", err)
	}
	if err := repo.CreateRun(ctx, &mechops.InspectionRun{
		RunCode: "IR-FRESH", PlanID: 1, Source: mechops.InspectionSourceScheduler,
		State: mechops.InspectionRunning, DryRun: true, StartedAt: fresh,
		ResultsJSON: "[]", ReportMd: "",
	}); err != nil {
		t.Fatalf("seed fresh: %v", err)
	}

	res, err := svc.ScanInspection(ctx, now)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Reaped != 1 {
		t.Fatalf("reaped = %d，want 1", res.Reaped)
	}
	for _, r := range repo.runs {
		switch r.RunCode {
		case "IR-STALE":
			if r.State != mechops.InspectionAborted {
				t.Fatalf("超时的 run 应推到 aborted，got %q", r.State)
			}
			if r.AbortReason != mechops.InspectionAbortTimeoutReaped {
				t.Fatalf("abort_reason = %q，want %q", r.AbortReason, mechops.InspectionAbortTimeoutReaped)
			}
			if r.FinishedAt == nil {
				t.Fatal("回收必须盖上 finished_at")
			}
		case "IR-FRESH":
			if r.State != mechops.InspectionRunning {
				t.Fatalf("未超时的 run 不该被动，got %q", r.State)
			}
		}
	}
	// 回收后的 state 必须仍在闭集内，且仍是终态。
	if !mechops.IsTerminalInspectionState(mechops.InspectionAborted) {
		t.Fatal("aborted 必须是终态（不加第五个终态）")
	}
}

func TestScanInspectionReapIsIdempotent(t *testing.T) {
	repo := newFakeInspectionRepo()
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })
	ctx := context.Background()
	now := time.Now()
	if err := repo.CreateRun(ctx, &mechops.InspectionRun{
		RunCode: "IR-STALE", PlanID: 1, State: mechops.InspectionRunning,
		DryRun: true, StartedAt: now.Add(-3 * time.Hour), ResultsJSON: "[]",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	first, err := svc.ScanInspection(ctx, now)
	if err != nil {
		t.Fatalf("scan 1: %v", err)
	}
	if first.Reaped != 1 {
		t.Fatalf("第一拍 reaped = %d，want 1", first.Reaped)
	}
	second, err := svc.ScanInspection(ctx, now.Add(30*time.Second))
	if err != nil {
		t.Fatalf("scan 2: %v", err)
	}
	if second.Reaped != 0 {
		t.Fatalf("第二拍 reaped = %d，want 0（已经是终态，不该被写两次）", second.Reaped)
	}
}

// TestWriteVerifyDryRunDoesNotDispatch 覆盖 ⑤，是设计 §4.4 ③ 的**唯一证据**。
//
// "默认关闭"与"没做"的区别，只能在"打开之后会发生什么"被观察到时成立：
// 计数器 0 → 1 是同一份 fixture 只改了 dryRun 一个变量。
func TestWriteVerifyDryRunDoesNotDispatch(t *testing.T) {
	items := []CheckItem{{Code: "wv", Type: mechops.InspectionItemWriteVerify, Required: true}}
	plan := &mechops.InspectionPlan{ID: 1, PlanCode: "P-WV", Name: "写验证计划", WriteVerifyEnabled: true}
	now := time.Now()
	resources := []uint64{42}

	t.Run("dry_run=true → 调用 0 次", func(t *testing.T) {
		action := &fakeInspectionAction{}
		svc := newInspectionService(func(o *Options) { o.InspectionActions = action })
		out := svc.deriveInspectionOutcome(context.Background(), plan, items, true, resources, nil,
			mechops.InspectionSourceH5Offline, now, now)
		if action.calls != 0 {
			t.Fatalf("dry-run 路径下下发端口被调用 %d 次，want 0", action.calls)
		}
		if out.Results[0].State != mechops.InspectionResultDryRun {
			t.Fatalf("应产出 dry_run 结论（不是 skipped），got %q", out.Results[0].State)
		}
	})

	t.Run("dry_run=false → 调用 1 次（同一 fixture）", func(t *testing.T) {
		action := &fakeInspectionAction{}
		svc := newInspectionService(func(o *Options) { o.InspectionActions = action })
		out := svc.deriveInspectionOutcome(context.Background(), plan, items, false, resources, nil,
			mechops.InspectionSourceManual, now, now)
		if action.calls != 1 {
			t.Fatalf("非 dry-run 路径下下发端口被调用 %d 次，want 1", action.calls)
		}
		if out.Results[0].State != mechops.InspectionResultOK {
			t.Fatalf("下发成功应 ok，got %q", out.Results[0].State)
		}
	})
}
