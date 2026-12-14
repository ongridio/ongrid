package store

// ---------------------------------------------------------------------------
// T-34 存储层验收：唯一键、调度谓词、回收 UPDATE
//
// 这个文件只测**存储语义**（判定与派生在 biz 的用例里），四条：
//
//	① 三个唯一键：uk_insp_plan_code / uk_insp_run_code / uk_insp_run_client_op
//	② `AdvancePlanSchedule` **只增不减**（能回退一次就等于能立刻造一次重复补跑）
//	③ `CreateScheduledRun` 是一个事务：建 run 与推进基线同生共死
//	④ `ReapStaleRunningRuns` 返回**受影响行数**且幂等
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// inspectionDB 开一个干净的库并只跑 mechops 的 AutoMigrate（不播种）。
func inspectionDB(t *testing.T) (*Repo, *gorm.DB) {
	t.Helper()
	db := testDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return New(db), db
}

func newTestPlan(code string) *mechops.InspectionPlan {
	return &mechops.InspectionPlan{
		PlanCode:       code,
		Name:           "计划 " + code,
		CronSpec:       "0 9 * * *",
		ScopeJSON:      `{"section_code":"TUN-A"}`,
		// T-51 P1-3：计划必有中心归属；`dom=''` 的未归属对任何人不可见（D-6），
		// 所以夹具必须给一个真中心。
		Dom: "dom-a",
		CheckItemsJSON: `[{"code":"a","type":"manual","required":true}]`,
		Enabled:        true,
	}
}

func newTestRun(code string, planID uint64, state string) *mechops.InspectionRun {
	return &mechops.InspectionRun{
		RunCode:     code,
		PlanID:      planID,
		Source:      mechops.InspectionSourceManual,
		State:       state,
		DryRun:      true,
		StartedAt:   time.Now().Add(-time.Minute),
		ResultsJSON: "[]",
		ReportMd:    "# report",
	}
}

func TestInspectionPlanCodeIsUnique(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()

	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-1")); err != nil {
		t.Fatalf("first create: %v", err)
	}
	err := repo.CreatePlan(ctx, newTestPlan("PLAN-1"))
	if err == nil {
		t.Fatal("重复 plan_code 必须被拒")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("必须是 errs.ErrConflict（→ 409），got %v", err)
	}
}

func TestInspectionRunCodeAndClientOpAreUnique(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()

	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-1")); err != nil {
		t.Fatalf("plan: %v", err)
	}
	plan, err := repo.GetPlan(ctx, 1)
	if err != nil {
		t.Fatalf("get plan: %v", err)
	}

	if err := repo.CreateRun(ctx, newTestRun("IR-1", plan.ID, mechops.InspectionRunning)); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if err := repo.CreateRun(ctx, newTestRun("IR-1", plan.ID, mechops.InspectionRunning)); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("重复 run_code 必须 ErrConflict，got %v", err)
	}

	// client_op_id：两条都带同一个 → 第二条撞唯一键。
	op := "op-1"
	runA := newTestRun("IR-A", plan.ID, mechops.InspectionCompleted)
	runA.ClientOpID = &op
	if err := repo.CreateRun(ctx, runA); err != nil {
		t.Fatalf("run with op id: %v", err)
	}
	runB := newTestRun("IR-B", plan.ID, mechops.InspectionCompleted)
	runB.ClientOpID = &op
	if err := repo.CreateRun(ctx, runB); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("重复 client_op_id 必须 ErrConflict（幂等键的硬约束），got %v", err)
	}

	// 没有 client_op_id 的 run 可以有多条（NULL 不参与唯一性）。
	// 用空串会全库只允许一条 —— 这就是 model 里用 *string 而不是 string 的理由。
	for i := 0; i < 3; i++ {
		code := "IR-NULL-" + string(rune('a'+i))
		if err := repo.CreateRun(ctx, newTestRun(code, plan.ID, mechops.InspectionCompleted)); err != nil {
			t.Fatalf("第 %d 条无幂等键的 run 应能插入（NULL 不撞唯一键）: %v", i+1, err)
		}
	}
}

func TestGetRunByClientOpID(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()
	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-1")); err != nil {
		t.Fatalf("plan: %v", err)
	}
	plan, _ := repo.GetPlan(ctx, 1)

	op := "offline-op-42"
	run := newTestRun("IR-OP", plan.ID, mechops.InspectionAbnormal)
	run.ClientOpID = &op
	if err := repo.CreateRun(ctx, run); err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := repo.GetRunByClientOpID(ctx, op)
	if err != nil {
		t.Fatalf("get by op: %v", err)
	}
	if got.ID != run.ID || got.State != mechops.InspectionAbnormal {
		t.Fatalf("回读到 %+v，want id=%d state=abnormal", got, run.ID)
	}
	if _, err := repo.GetRunByClientOpID(ctx, "never-used"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("未命中必须 ErrNotFound（不是错误，调用方据此走新建分支），got %v", err)
	}
}

func TestAdvancePlanScheduleOnlyMovesForward(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()
	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-1")); err != nil {
		t.Fatalf("plan: %v", err)
	}
	plan, _ := repo.GetPlan(ctx, 1)

	now := time.Now().Truncate(time.Second)
	if err := repo.AdvancePlanSchedule(ctx, plan.ID, now); err != nil {
		t.Fatalf("advance: %v", err)
	}
	got, _ := repo.GetPlan(ctx, plan.ID)
	if got.LastScheduledAt == nil || !got.LastScheduledAt.Equal(now) {
		t.Fatalf("last_scheduled_at = %v，want %v", got.LastScheduledAt, now)
	}

	// 往**前**推：必须被忽略（能回退一次就等于能立刻造一次重复补跑）。
	past := now.Add(-2 * time.Hour)
	if err := repo.AdvancePlanSchedule(ctx, plan.ID, past); err != nil {
		t.Fatalf("advance backwards: %v", err)
	}
	got, _ = repo.GetPlan(ctx, plan.ID)
	if got.LastScheduledAt == nil || !got.LastScheduledAt.Equal(now) {
		t.Fatalf("last_scheduled_at 被改回去了：%v，want %v（只增不减）", got.LastScheduledAt, now)
	}

	// 往**后**推：允许（停机很久之后恢复正常推进）。
	later := now.Add(time.Hour)
	if err := repo.AdvancePlanSchedule(ctx, plan.ID, later); err != nil {
		t.Fatalf("advance forward: %v", err)
	}
	got, _ = repo.GetPlan(ctx, plan.ID)
	if !got.LastScheduledAt.Equal(later) {
		t.Fatalf("last_scheduled_at = %v，want %v", got.LastScheduledAt, later)
	}
}

func TestUpdatePlanDoesNotTouchLastScheduledAt(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()
	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-1")); err != nil {
		t.Fatalf("plan: %v", err)
	}
	plan, _ := repo.GetPlan(ctx, 1)
	stamped := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := repo.AdvancePlanSchedule(ctx, plan.ID, stamped); err != nil {
		t.Fatalf("advance: %v", err)
	}

	// 内存里把 last_scheduled_at 改成零值，调 UpdatePlan —— 库里必须原样。
	plan.LastScheduledAt = nil
	plan.Name = "改名了"
	plan.Enabled = false
	if err := repo.UpdatePlan(ctx, plan); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, _ := repo.GetPlan(ctx, plan.ID)
	if got.LastScheduledAt == nil || !got.LastScheduledAt.Equal(stamped) {
		t.Fatalf("UpdatePlan 动了 last_scheduled_at（它不在白名单里）：%v", got.LastScheduledAt)
	}
	if got.Name != "改名了" || got.Enabled {
		t.Fatalf("白名单列没写进去：name=%q enabled=%v", got.Name, got.Enabled)
	}
}

func TestCreateScheduledRunAdvancesBaselineInOneTransaction(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()
	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-1")); err != nil {
		t.Fatalf("plan: %v", err)
	}
	plan, _ := repo.GetPlan(ctx, 1)

	now := time.Now().Truncate(time.Second)
	run := newTestRun("IR-SCHED", plan.ID, mechops.InspectionRunning)
	run.Source = mechops.InspectionSourceScheduler
	run.StartedAt = now
	if err := repo.CreateScheduledRun(ctx, run, now); err != nil {
		t.Fatalf("create scheduled run: %v", err)
	}
	if run.ID == 0 {
		t.Fatal("事务内 Create 必须回填 id")
	}
	got, _ := repo.GetPlan(ctx, plan.ID)
	if got.LastScheduledAt == nil || !got.LastScheduledAt.Equal(now) {
		t.Fatalf("基线没被推进：%v", got.LastScheduledAt)
	}

	// 同一个 run_code 再建一次 → 撞唯一键，而且**基线不该被第二次推进**。
	later := now.Add(time.Minute)
	dup := newTestRun("IR-SCHED", plan.ID, mechops.InspectionRunning)
	dup.StartedAt = later
	if err := repo.CreateScheduledRun(ctx, dup, later); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("重复 run_code 必须 ErrConflict，got %v", err)
	}
	got, _ = repo.GetPlan(ctx, plan.ID)
	if !got.LastScheduledAt.Equal(now) {
		t.Fatalf("失败的建 run 不该推进基线：%v，want %v（事务必须回滚）", got.LastScheduledAt, now)
	}
}

func TestListEnabledPlansAndListRunsFilters(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()

	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-ON")); err != nil {
		t.Fatalf("plan on: %v", err)
	}
	off := newTestPlan("PLAN-OFF")
	off.Enabled = false
	if err := repo.CreatePlan(ctx, off); err != nil {
		t.Fatalf("plan off: %v", err)
	}

	enabled, err := repo.ListEnabledPlans(ctx)
	if err != nil {
		t.Fatalf("list enabled: %v", err)
	}
	if len(enabled) != 1 || enabled[0].PlanCode != "PLAN-ON" {
		t.Fatalf("ListEnabledPlans = %v，want 只有 PLAN-ON", enabled)
	}

	all, err := repo.ListPlans(ctx, biz.InspectionPlanQuery{})
	if err != nil {
		t.Fatalf("list plans: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("ListPlans = %d，want 2", len(all))
	}

	plan, _ := repo.GetPlan(ctx, enabled[0].ID)
	for i, state := range []string{mechops.InspectionCompleted, mechops.InspectionAbnormal, mechops.InspectionFailed} {
		run := newTestRun("IR-FILTER-"+string(rune('a'+i)), plan.ID, state)
		run.StartedAt = time.Now().Add(time.Duration(i) * time.Minute)
		if err := repo.CreateRun(ctx, run); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}

	runs, total, err := repo.ListRuns(ctx, biz.InspectionRunQuery{
		Page:   biz.Page{Page: 1, PageSize: 20},
		PlanID: plan.ID,
		State:  mechops.InspectionAbnormal,
	})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || total != 1 || runs[0].State != mechops.InspectionAbnormal {
		t.Fatalf("state 过滤失效：%d 行 / total %d", len(runs), total)
	}

	// 时间窗过滤：只取最后一分钟之后开始的。
	cut := time.Now().Add(90 * time.Second)
	runs, _, err = repo.ListRuns(ctx, biz.InspectionRunQuery{
		Page:   biz.Page{Page: 1, PageSize: 20},
		PlanID: plan.ID,
		From:   &cut,
	})
	if err != nil {
		t.Fatalf("list by window: %v", err)
	}
	if len(runs) != 1 || runs[0].State != mechops.InspectionFailed {
		t.Fatalf("时间窗过滤失效，got %d 行", len(runs))
	}
}

func TestReapStaleRunningRuns(t *testing.T) {
	t.Parallel()
	repo, db := inspectionDB(t)
	ctx := context.Background()
	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-1")); err != nil {
		t.Fatalf("plan: %v", err)
	}
	plan, _ := repo.GetPlan(ctx, 1)

	now := time.Now()
	stale := newTestRun("IR-STALE", plan.ID, mechops.InspectionRunning)
	stale.StartedAt = now.Add(-3 * time.Hour)
	fresh := newTestRun("IR-FRESH", plan.ID, mechops.InspectionRunning)
	fresh.StartedAt = now.Add(-30 * time.Minute)
	done := newTestRun("IR-DONE", plan.ID, mechops.InspectionCompleted)
	done.StartedAt = now.Add(-5 * time.Hour)
	for _, r := range []*mechops.InspectionRun{stale, fresh, done} {
		if err := repo.CreateRun(ctx, r); err != nil {
			t.Fatalf("create %s: %v", r.RunCode, err)
		}
	}

	n, err := repo.ReapStaleRunningRuns(ctx, now.Add(-biz.InspectionRunTimeout), mechops.InspectionAbortTimeoutReaped)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if n != 1 {
		t.Fatalf("受影响行数 = %d，want 1（只回收 stale 的那条）", n)
	}

	var got mechops.InspectionRun
	if err := db.Where("run_code = ?", "IR-STALE").First(&got).Error; err != nil {
		t.Fatalf("read stale: %v", err)
	}
	if got.State != mechops.InspectionAborted || got.AbortReason != mechops.InspectionAbortTimeoutReaped {
		t.Fatalf("回收结果错：state=%q reason=%q", got.State, got.AbortReason)
	}
	if got.FinishedAt == nil {
		t.Fatal("回收必须盖上 finished_at（否则耗时算不出来）")
	}

	var freshRow mechops.InspectionRun
	_ = db.Where("run_code = ?", "IR-FRESH").First(&freshRow).Error
	if freshRow.State != mechops.InspectionRunning {
		t.Fatalf("未超时的 run 被动了：%q", freshRow.State)
	}
	var doneRow mechops.InspectionRun
	_ = db.Where("run_code = ?", "IR-DONE").First(&doneRow).Error
	if doneRow.State != mechops.InspectionCompleted {
		t.Fatalf("终态被动了：%q（终态无出边）", doneRow.State)
	}

	// 幂等：第二拍一行都不动（返回 0 而不是 error）。
	again, err := repo.ReapStaleRunningRuns(ctx, now.Add(-biz.InspectionRunTimeout), mechops.InspectionAbortTimeoutReaped)
	if err != nil {
		t.Fatalf("reap again: %v", err)
	}
	if again != 0 {
		t.Fatalf("第二次回收受影响行数 = %d，want 0", again)
	}
}

func TestInspectionIndexesExist(t *testing.T) {
	t.Parallel()
	_, db := inspectionDB(t)
	// 三条关键谓词各自的索引：调度扫 enabled、回收扫 state、列表按时间倒序。
	for table, want := range map[string][]string{
		"mechops_inspection_plans": {"idx_insp_plan_enabled", "uk_insp_plan_code"},
		"mechops_inspection_runs": {
			"idx_insp_run_plan", "idx_insp_run_state", "idx_insp_run_started",
			"uk_insp_run_code", "uk_insp_run_client_op",
		},
	} {
		have := map[string]bool{}
		rows, err := db.Raw("PRAGMA index_list('" + table + "')").Rows()
		if err != nil {
			t.Fatalf("index_list(%s): %v", table, err)
		}
		for rows.Next() {
			var (
				seq     int
				name    string
				unique  int
				origin  string
				partial int
			)
			if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
				rows.Close()
				t.Fatalf("scan index_list(%s): %v", table, err)
			}
			have[name] = true
		}
		rows.Close()
		for _, name := range want {
			if !have[name] {
				t.Fatalf("%s 缺索引 %s（现有：%v）", table, name, have)
			}
		}
	}
}

// TestCreatePlanPersistsEnabledFalse 是 GORM「零值 + 默认值」那处坑的回归用例。
//
// `enabled` 的 DDL 默认值是 true，而 GORM 在 Create 时会把**零值**（false）从
// INSERT 里省略，让数据库默认值生效 —— 一份"建好先别跑"的计划会静默变成启用，
// 而且没有任何报错、Schema 看起来也完全正常。
//
// 第二层坑：GORM 在 SQLite 上用 RETURNING 回读带默认值的列，所以 Create 之后
// 结构体里的 `p.Enabled` 已经被改写成 true。补写的判断必须用 **Create 之前** 的值。
func TestCreatePlanPersistsEnabledFalse(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()

	p := newTestPlan("PLAN-DISABLED")
	p.Enabled = false
	if err := repo.CreatePlan(ctx, p); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := repo.GetPlan(ctx, p.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Enabled {
		t.Fatal("enabled=false 被静默写成 true：新建的停用计划会立刻开始跑")
	}

	// 默认值仍然可用：不填 Enabled 的调用方（测试/脚本）拿到 true。
	on := newTestPlan("PLAN-ENABLED")
	if err := repo.CreatePlan(ctx, on); err != nil {
		t.Fatalf("create enabled: %v", err)
	}
	gotOn, _ := repo.GetPlan(ctx, on.ID)
	if !gotOn.Enabled {
		t.Fatal("默认值 true 应生效")
	}
}

// TestCreatePlanAndRunReturnWhatTheyPersisted 是 QA 缺陷 2 的回归用例。
//
// 缺陷本体：`enabled` / `dry_run` 的 DDL 默认值是 true，而 GORM 在 Create 时
// ① 把零值（false）从 INSERT 里省略、交给数据库默认值，② **并且**在 SQLite 上
// 用 RETURNING 把默认值回读进结构体字段。于是补写 DB 的那条 UPDATE 之后，
// 结构体里仍然是 true —— 库里是 0、API 与审计里是 true。
//
// 后果：POST /plans `{"enabled":false}` 的响应里 `enabled:true, runnable:true,
// next_fire_at:<明天 09:00>`，前端据此显示"已启用、明天会跑"，而它永不触发；
// handler 的审计 payload 也记了错的值。dry_run 同理（去掉 400 那道锁之后，
// 一条**真下发**的记录会在 API 与审计里显示成演练）。
//
// 断言的是**返回值**而不是库里（库里本来就对，QA 已有 raw SQL 用例钉住）。
func TestCreatePlanAndRunReturnWhatTheyPersisted(t *testing.T) {
	t.Parallel()
	repo, db := inspectionDB(t)
	ctx := context.Background()

	t.Run("enabled=false 的回读值必须是 false", func(t *testing.T) {
		p := newTestPlan("PLAN-OFF")
		p.Enabled = false
		if err := repo.CreatePlan(ctx, p); err != nil {
			t.Fatalf("create: %v", err)
		}
		if p.Enabled {
			t.Fatal("CreatePlan 返回后 p.Enabled 被改写成 true：响应与审计会说「已启用」，而库里是 0")
		}
		var raw mechops.InspectionPlan
		if err := db.First(&raw, p.ID).Error; err != nil {
			t.Fatalf("read: %v", err)
		}
		if raw.Enabled {
			t.Fatal("库里也不该是启用")
		}

	})

	t.Run("dry_run=false 的回读值必须是 false", func(t *testing.T) {
		p := newTestPlan("PLAN-DR")
		if err := repo.CreatePlan(ctx, p); err != nil {
			t.Fatalf("plan: %v", err)
		}
		run := newTestRun("IR-DR", p.ID, mechops.InspectionCompleted)
		run.DryRun = false
		if err := repo.CreateRun(ctx, run); err != nil {
			t.Fatalf("create run: %v", err)
		}
		if run.DryRun {
			t.Fatal("CreateRun 返回后 run.DryRun 被改写成 true：真下发的记录会在 API/审计里显示成演练")
		}
		var rawRun mechops.InspectionRun
		if err := db.Where("run_code = ?", "IR-DR").First(&rawRun).Error; err != nil {
			t.Fatalf("read run: %v", err)
		}
		if rawRun.DryRun {
			t.Fatal("库里 dry_run 也不该是 true")
		}

		// 调度路径同一个坑。
		sched := newTestRun("IR-SCHED-DR", p.ID, mechops.InspectionRunning)
		sched.DryRun = false
		if err := repo.CreateScheduledRun(ctx, sched, time.Now()); err != nil {
			t.Fatalf("create scheduled run: %v", err)
		}
		if sched.DryRun {
			t.Fatal("CreateScheduledRun 返回后 run.DryRun 被改写成 true")
		}
	})
}

func boolPtr(v bool) *bool { return &v }

// TestDisabledPlanResponseMatchesRawSQL 是负责人要求的两条必补用例之二：
// **POST /plans {enabled:false} 的响应里 enabled 必须是 false，且与 raw SQL 一致**
// —— 响应与库不能各说一套。
//
// 为什么必须在 store 包里做（而不是在 server 或 biz 的用例里）：这条缝只有
// **真实 GORM + 真实 SQLite** 才照得出来。biz/server 的 fake repo 是手写的，
// 不经过 `RETURNING`，所以"库里 0、响应里 true"在 fake 上根本不可能出现 ——
// 这也是这个缺陷逃过我上一轮自测的原因。
//
// 缺陷本体三层叠在一起：
//  1. `enabled` 的 DDL 默认值是 true；
//  2. GORM 在 Create 时把**零值**（false）从 INSERT 里省略，交给数据库默认值；
//  3. SQLite 上 GORM 用 RETURNING 把默认值**回读进结构体**，于是 `p.Enabled`
//     在 Create 之后变成 true；补写只改库不改内存，视图据此渲染出
//     `enabled:true, runnable:true, next_fire_at:明天 09:00`。
func TestDisabledPlanResponseMatchesRawSQL(t *testing.T) {
	t.Parallel()
	repo, db := inspectionDB(t)
	svc := biz.New(biz.Options{
		Inspections: repo,
		Log:         slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
	})
	ctx := context.Background()

	no := false
	view, err := svc.CreateInspectionPlan(ctx, biz.Scope{UserID: 42, IsSuperuser: true}, &biz.InspectionPlanCreateInput{
		Dom: "dom-a",
		PlanCode: "PLAN-DISABLED", Name: "建好先别跑", CronSpec: "0 9 * * *",
		Scope:      &biz.InspectionScope{SectionCode: "TUN-A"},
		CheckItems: []biz.CheckItem{{Code: "a", Type: mechops.InspectionItemManual, Required: true}},
		Enabled:    &no,
	})
	if err != nil {
		t.Fatalf("CreateInspectionPlan: %v", err)
	}

	// ① 响应（前端看到的东西）
	if view.Enabled {
		t.Fatal("响应里 enabled = true：前端会显示「已启用」，而它永不触发")
	}
	// runnable 与 enabled 正交：配置本身没坏，只是被关掉了。
	// 判成 false 会把「坏了」和「关着」混成一个信号（见 inspection_uc.go 的注释）。
	if !view.Runnable {
		t.Fatalf("停用的计划配置是好的，runnable 应为 true（reason=%q）", view.Reason)
	}
	if view.NextFireAt != nil {
		// 但 next_fire_at 是**实际**触发时刻：停用即不存在。否则前端会在这个
		// 永不触发的计划上显示「下次 09:00 跑」—— 那正是 QA 报的误读。
		t.Fatalf("停用的计划不该给出 next_fire_at：%v", view.NextFireAt)
	}

	// ② raw SQL（库里的事实）必须与响应一致。
	var rawEnabled int
	if err := db.Raw("SELECT enabled FROM mechops_inspection_plans WHERE id = ?", view.ID).
		Scan(&rawEnabled).Error; err != nil {
		t.Fatalf("raw SQL: %v", err)
	}
	if rawEnabled != 0 {
		t.Fatalf("库里 enabled = %d，want 0", rawEnabled)
	}

	// ③ 停用的计划不进调度扫描 —— 这是"永不触发"的直接证据。
	enabled, err := repo.ListEnabledPlans(ctx)
	if err != nil {
		t.Fatalf("ListEnabledPlans: %v", err)
	}
	for _, p := range enabled {
		if p.ID == view.ID {
			t.Fatal("停用的计划出现在 ListEnabledPlans 里：调度会照样触发它")
		}
	}

	// ④ 对照组：显式 enabled:true 与不传（默认 true）都要真的是 true。
	yes := true
	for _, tc := range []struct {
		name    string
		enabled *bool
	}{{"显式 true", &yes}, {"不传", nil}} {
		v, cerr := svc.CreateInspectionPlan(ctx, biz.Scope{UserID: 42, IsSuperuser: true}, &biz.InspectionPlanCreateInput{
			Dom: "dom-a",
			PlanCode: "PLAN-ON-" + tc.name, Name: "对照组 " + tc.name, CronSpec: "0 9 * * *",
			Scope:      &biz.InspectionScope{SectionCode: "TUN-A"},
			CheckItems: []biz.CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
			Enabled:    tc.enabled,
		})
		if cerr != nil {
			t.Fatalf("%s: %v", tc.name, cerr)
		}
		if !v.Enabled {
			t.Fatalf("%s 应 enabled=true", tc.name)
		}
	}
}
