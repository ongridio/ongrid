package store

// ---------------------------------------------------------------------------
// T-39 QA 补测（不重写实现者已有的 7+5+8 条，只补三个缺口）
//
// 缺口一：`MergeInspectionRunResults` 的**端到端**证据只到 biz 的替身为止。
// 而"不覆盖"这件事最容易做成的假象是 `merged = existing ++ applied` ——
// 响应的 `applied_codes` 里有那个 code、HTTP 也是 200，看起来完全正确；错的
// 只有落库的那份 JSON：`deriveInspectionOutcome` 对重复 code 取**第一条**
// （它容忍客户端重试），于是旧的 `skipped` 赢，覆盖根本没发生。
// 所以判据只能是**直接读库**：该 code 在 results_json 里恰好一条，且 state = ok。
//
// 缺口二：分批中间批的 `state` / `finished_at` 也只被响应断言覆盖过。响应里
// 写 running 而库里落 failed 的话，第一批就把 run 打死了（第二批撞 409），
// 而"第一批交的结论留在死单上"不会有任何测试变红。这里每一批都读库。
//
// 缺口三：CAS 前提（"0 行只可能意味着条件不成立"）的反例。整批都是
// `skipped`（唯一可重复写入的状态）时，merged 与库里原文**逐字节相同**，
// `len(applied) > 0` 却"没有变化"。这条用例证明 biz 在这种重复提交上仍然
// 回 200 而不是 `mechops.inspection_concurrent_submit`。
// ---------------------------------------------------------------------------

// 缺口四："runs[] 只含**今日** running"这条在两个替身里都是**无法证伪**的：
// `fakeInspectionRepo.ListRuns` 与 server 侧的 `routeInspectionRepo.ListRuns`
// 都不实现 `q.From`，于是把 `From: &dayStart` 从用例里删掉，biz 与 HTTP 两层的
// 用例仍然全绿。只有真库（store 的 ListRuns 把 From 下推成 `started_at >= ?`）
// 能证明"昨天的 run 不会被下发" —— 而这条正是 H5 不重复建单的依据。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// twoRequiredPlan 造一份"两个必填人工项"的计划：只有一个必填项时，交
// `skipped` 也算"上报过了"，run 会直接进终态，测不出分批。
func twoRequiredPlan(t *testing.T, repo *Repo) *mechops.InspectionPlan {
	t.Helper()
	p := newTestPlan("TUN-A-DAILY")
	p.ScopeJSON = `{"resource_ids":[]}`
	p.CheckItemsJSON = `[{"code":"cam_online","type":"manual","required":true},` +
		`{"code":"fan_vibration","type":"manual","required":true}]`
	if err := repo.CreatePlan(context.Background(), p); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	return p
}

// p1MergeScope 是这些用例的调用方身份：只授 A 中心。
//
// T-51 P1-3（收尾）起 `MergeInspectionRunResults` 也有中心守卫（与读面的
// InspectionReport 对齐）。夹具里的计划由 newTestPlan 建，dom 是 "dom-a"，
// 所以调用方必须带着 dom-a —— 零中心的 Scope 会被 403，那是**正确**行为，
// 所以这里只补夹具数据，断言一条没改。
var p1MergeScope = biz.Scope{Domains: []string{"dom-a"}}

// mergedRun 起一条**调度器建的** running run（空 results_json）——只有
// scheduler / h5_offline 两个来源可合并，manual 不可（见 biz 的 409）。
func mergedRun(t *testing.T, repo *Repo, planID uint64) *mechops.InspectionRun {
	t.Helper()
	run := newTestRun("IR-1-20261213090000", planID, mechops.InspectionRunning)
	run.Source = mechops.InspectionSourceScheduler
	run.ResultsJSON = "[]"
	if err := repo.CreateRun(context.Background(), run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	return run
}

// TestMergeThreeBatchesTrajectoryFromDB 是缺口一 + 缺口二：
// 三批提交，每一批都**读库**断言 state / finished_at / results_json。
func TestMergeThreeBatchesTrajectoryFromDB(t *testing.T) {
	t.Parallel()
	repo, db := inspectionDB(t)
	ctx := context.Background()
	plan := twoRequiredPlan(t, repo)
	run := mergedRun(t, repo, plan.ID)
	svc := biz.New(biz.Options{Inspections: repo})

	// writeBatch 提交一批并返回响应。
	writeBatch := func(results ...biz.CheckResult) *biz.InspectionMergeResult {
		t.Helper()
		out, err := svc.MergeInspectionRunResults(ctx, p1MergeScope, run.ID,
			&biz.InspectionMergeInput{Results: results})
		if err != nil {
			t.Fatalf("合并 %v: %v", results, err)
		}
		return out
	}
	// readRun 直接读库（不看响应）。
	readRun := func() (state string, finishedAt any, results []biz.CheckResult) {
		t.Helper()
		var got mechops.InspectionRun
		if err := db.Where("id = ?", run.ID).First(&got).Error; err != nil {
			t.Fatalf("读回 run: %v", err)
		}
		if got.FinishedAt == nil {
			finishedAt = nil
		} else {
			finishedAt = *got.FinishedAt
		}
		return got.State, finishedAt, biz.ParseResults(got.ResultsJSON)
	}

	// ---- 第一批：只交 cam_online=skipped，fan_vibration 还没做 ----
	first := writeBatch(biz.CheckResult{Code: "cam_online", State: mechops.InspectionResultSkipped})
	if len(first.AppliedCodes) != 1 || first.AppliedCodes[0] != "cam_online" {
		t.Fatalf("第一批 applied_codes = %v, want [cam_online]", first.AppliedCodes)
	}
	state, finishedAt, results := readRun()
	if state != mechops.InspectionRunning {
		t.Fatalf("第一批之后**库里** state = %q, want running（落成 failed 的话第二批就撞 409，前面交的结论留在死单上）", state)
	}
	if finishedAt != nil {
		t.Fatalf("第一批之后**库里** finished_at = %v, want NULL（分批中间批不是终态）", finishedAt)
	}
	if len(results) != 1 || results[0].Code != "cam_online" || results[0].State != mechops.InspectionResultSkipped {
		t.Fatalf("第一批落库 = %+v, want 只有 cam_online=skipped（不许落 deriveInspectionOutcome 补出来的 skipped(not_reported)）", results)
	}

	// ---- 第二批：把 cam_online 补成 ok（这就是"先 skipped 后 ok"）----
	second := writeBatch(biz.CheckResult{Code: "cam_online", State: mechops.InspectionResultOK, Detail: "我做的"})
	if len(second.SkippedCodes) != 0 {
		t.Fatalf("第二批 skipped_codes = %v, want 空（skipped 不是结论，必须允许被覆盖）", second.SkippedCodes)
	}
	if len(second.AppliedCodes) != 1 || second.AppliedCodes[0] != "cam_online" {
		t.Fatalf("第二批 applied_codes = %v, want [cam_online]", second.AppliedCodes)
	}
	state, finishedAt, results = readRun()
	if state != mechops.InspectionRunning || finishedAt != nil {
		t.Fatalf("第二批之后库里 state=%q finished_at=%v, want running / NULL（fan_vibration 仍缺）", state, finishedAt)
	}
	// ⚠️ 这四行是整片验收的判据：追加实现会让这里有两条 cam_online，
	// 而 deriveInspectionOutcome 取第一条 → 落库的还是 skipped。
	got := make([]biz.CheckResult, 0, 2)
	for _, r := range results {
		if r.Code == "cam_online" {
			got = append(got, r)
		}
	}
	if len(got) != 1 {
		t.Fatalf("库里 cam_online 有 %d 条（%+v），want 恰好 1 条：追加实现会让重复 code 存在，"+
			"而派生终态取第一条 ⇒ 旧的 skipped 赢，覆盖看起来发生了、实际没发生", len(got), got)
	}
	if got[0].State != mechops.InspectionResultOK || got[0].Detail != "我做的" {
		t.Fatalf("库里 cam_online = %+v, want state=ok detail=我做的", got[0])
	}

	// ---- 第三批：补齐必填项 → 才终态 ----
	third := writeBatch(biz.CheckResult{Code: "fan_vibration", State: mechops.InspectionResultOK})
	if third.State != mechops.InspectionCompleted || third.FinishedAt == nil {
		t.Fatalf("第三批响应 = %+v, want completed + finished_at", third)
	}
	state, finishedAt, results = readRun()
	if state != mechops.InspectionCompleted {
		t.Fatalf("第三批之后库里 state = %q, want completed", state)
	}
	if finishedAt == nil {
		t.Fatal("第三批之后库里 finished_at 必须是终态时刻")
	}
	codes := make(map[string]string, len(results))
	for _, r := range results {
		codes[r.Code] = r.State
	}
	if len(results) != 2 || codes["cam_online"] != mechops.InspectionResultOK ||
		codes["fan_vibration"] != mechops.InspectionResultOK {
		t.Fatalf("终态落库 = %+v, want cam_online=ok / fan_vibration=ok 两条", results)
	}

	// ---- 第四批：终态不可写入 → 409（不是并发那个码）----
	if _, err := svc.MergeInspectionRunResults(ctx, p1MergeScope, run.ID,
		&biz.InspectionMergeInput{Results: []biz.CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}}}); err == nil {
		t.Fatal("终态 run 仍然接受合并：run 是事实，不是可编辑对象")
	}
}

// TestMergeReapplyingIdenticalSkippedIsNotAConflict 是缺口三：
// CAS 的前提"RowsAffected==0 只可能意味着条件不成立"。
//
// 反例：库里已有 `cam_online=skipped`，再交一次**一模一样**的 skipped。
// `existing[code].state == skipped` 不是结论 ⇒ 照规则要写入 ⇒ `len(applied) == 1`，
// 但合并后的 JSON 与库里原文逐字节相同（status 仍是 running、report 未变）。
// 也就是说"要写"与"有变化"**不是同一件事**，前提的上半句不成立。
//
// MySQL 默认不开 CLIENT_FOUND_ROWS，`RowsAffected` 数的是**实际改变**的行；
// 这条 UPDATE 唯一变化的是 `updated_at`，同一毫秒内重放就会拿到 0 → 重试 → 0
// → 假 409 `mechops.inspection_concurrent_submit`（现场会看到"被别人同时提交"，
// 而根本没有人并发）。SQLite 数的是匹配行，所以本机看不到 —— 这正是必须留一条
// 断言把"重复提交 skipped 不许 409"钉在用例层的原因。
func TestMergeReapplyingIdenticalSkippedIsNotAConflict(t *testing.T) {
	t.Parallel()
	repo, _ := inspectionDB(t)
	ctx := context.Background()
	plan := twoRequiredPlan(t, repo)
	run := mergedRun(t, repo, plan.ID)
	svc := biz.New(biz.Options{Inspections: repo})

	batch := []biz.CheckResult{{Code: "cam_online", State: mechops.InspectionResultSkipped}}
	if _, err := svc.MergeInspectionRunResults(ctx, p1MergeScope, run.ID,
		&biz.InspectionMergeInput{Results: batch}); err != nil {
		t.Fatalf("第一次交 skipped: %v", err)
	}
	// 逐字节相同的第二次（离线队列重放 / 现场双击）。
	out, err := svc.MergeInspectionRunResults(ctx, p1MergeScope, run.ID,
		&biz.InspectionMergeInput{Results: batch})
	if err != nil {
		t.Fatalf("重放一批完全相同的 skipped → %v，want 200。"+
			"CAS 把「正常无变化」误报成并发冲突：RowsAffected==0 并不只意味着条件不成立"+
			"（MySQL 默认数的是实际改变的行，而这条写只改了 updated_at）", err)
	}
	if len(out.AppliedCodes) != 1 || len(out.SkippedCodes) != 0 {
		t.Fatalf("重放之后 applied=%v skipped=%v, want [cam_online] / []", out.AppliedCodes, out.SkippedCodes)
	}
	if out.State != mechops.InspectionRunning {
		t.Fatalf("重放之后 state = %q, want running（fan_vibration 仍缺）", out.State)
	}
}

// TestListH5InspectionTasksRealDayBoundary 是缺口四：真库上的
// GET /h5/inspection/tasks（用例层）—— 今日边界、只含启用的计划、
// plans_version 由服务端算且等于 max(updated_at)。
func TestListH5InspectionTasksRealDayBoundary(t *testing.T) {
	t.Parallel()
	repo, db := inspectionDB(t)
	ctx := context.Background()
	svc := biz.New(biz.Options{Inspections: repo})

	// 三份计划：A 启用、B 停用（且 updated_at **最新**）、C 启用。
	planA := twoRequiredPlan(t, repo) // PlanCode = TUN-A-DAILY
	planB := newTestPlan("TUN-B-DAILY")
	planB.CheckItemsJSON = `[{"code":"cam_online","type":"manual","required":true}]`
	planB.Enabled = false
	if err := repo.CreatePlan(ctx, planB); err != nil {
		t.Fatalf("create plan B: %v", err)
	}
	planC := newTestPlan("TUN-C-DAILY")
	planC.CheckItemsJSON = `[{"code":"cam_online","type":"manual","required":true}]`
	if err := repo.CreatePlan(ctx, planC); err != nil {
		t.Fatalf("create plan C: %v", err)
	}
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	// B 的 updated_at 调到**全库最新**：版本号必须取到它（见下面的 ③）。
	// 这也顺带证明"版本号不是从下发子集里推出来的"——B 根本不在 plans[] 里。
	newest := now.Add(time.Hour)
	if err := db.Model(&mechops.InspectionPlan{}).Where("id = ?", planB.ID).
		Update("updated_at", newest).Error; err != nil {
		t.Fatalf("touch plan B: %v", err)
	}

	// 四条 run：今日 running（唯一该下发）、昨日 running、今日 completed、今日 aborted。
	mk := func(code string, state string, startedAt time.Time) *mechops.InspectionRun {
		run := newTestRun(code, planA.ID, state)
		run.Source = mechops.InspectionSourceScheduler
		run.StartedAt = startedAt
		run.ResultsJSON = "[]"
		if err := repo.CreateRun(ctx, run); err != nil {
			t.Fatalf("create run %s: %v", code, err)
		}
		return run
	}
	todayRunning := mk("IR-1-TODAY-RUNNING", mechops.InspectionRunning, now)
	mk("IR-1-YESTERDAY-RUNNING", mechops.InspectionRunning, dayStart.Add(-time.Hour))
	mk("IR-1-TODAY-COMPLETED", mechops.InspectionCompleted, now)
	mk("IR-1-TODAY-ABORTED", mechops.InspectionAborted, now)

	// T-51 P1-3：任务包按中心过滤（计划的 dom 全是夹具里的 dom-a）。
	// 零中心的非超管是 fail-closed（一条都看不到），所以这里给一个真中心。
	out, err := svc.ListH5InspectionTasks(ctx, biz.Scope{Domains: []string{"dom-a"}})
	if err != nil {
		t.Fatalf("tasks: %v", err)
	}

	// ① 只下发启用的计划（停用的会让现场按它去执行）。
	codes := make(map[string]bool, len(out.Plans))
	for _, p := range out.Plans {
		codes[p.PlanCode] = true
		if len(p.CheckItems) == 0 {
			t.Fatalf("计划 %s 没带 check_items：离线缓存要靠它才能执行", p.PlanCode)
		}
		if p.UpdatedAt.IsZero() {
			t.Fatalf("计划 %s 没带 updated_at：H5 靠它做集合级变更检测", p.PlanCode)
		}
	}
	if len(out.Plans) != 2 || !codes["TUN-A-DAILY"] || !codes["TUN-C-DAILY"] {
		t.Fatalf("plans = %v, want 只有 A/C 两份启用计划（B 已停用）", codes)
	}
	if codes["TUN-B-DAILY"] {
		t.Fatalf("plans[] 里出现了停用的 B（%v）：停用的计划不能让现场照着执行", codes)
	}

	// ② runs[] 只含今日 running —— 这条只有真库能证明（替身不实现 From）。
	if len(out.Runs) != 1 || out.Runs[0].ID != todayRunning.ID {
		t.Fatalf("runs = %+v, want 只有今日 running 的那一条 #%d（昨日 running / 今日终态都不该下发）",
			out.Runs, todayRunning.ID)
	}
	if len(out.Runs[0].Results) != 0 {
		t.Fatalf("runs[0].results = %+v, want 空数组（离线缓存要它，但空 run 不能是 null）", out.Runs[0].Results)
	}

	// ③ plans_version 由服务端算，且取**全部计划**（含停用、含软删）的 max(updated_at)。
	//
	// ⚠️ 这个**不对称是有意的**，不要"顺手对齐"：
	//   版本号取**全集** —— 为了让「停用一张计划」立刻改变信号、触发 H5 整批重拉；
	//   下发取**子集** —— 因为停用的计划不该被现场执行。
	// 两者取同一个集合就会让"停用"静默失效：只在启用子集上取 max 时，把
	// **最新的**那份计划停用不会改变 max，H5 的判据不触发，现场会继续按一张
	// 已停用的计划执行，最长到本地 7 天 TTL 到期 —— 这恰好是 plans[] 只下发
	// 启用计划想防的那件事。代价是停用/改计划各引起一次整批重拉（计划是十级），
	// 这个方向的取舍比反过来明确。
	//
	// 所以这里的期望值是那份**停用**计划 B 的 updated_at，而 B 并不在 plans[] 里
	// （① 已断言）—— 两件事在同一个响应里同时成立。
	//
	// 已知残留（已登记进交付说明，用例不覆盖）：**软删**不一定推 `updated_at`，
	// 所以"删掉一张计划"仍可能不改变版本号。
	if out.PlansVersion == nil {
		t.Fatal("plans_version 缺失")
	}
	if !out.PlansVersion.Equal(newest) {
		t.Fatalf("plans_version = %v, want %v（= max(**全部**计划的 updated_at)，这里是停用计划 B 的）；"+
			"取成启用子集的 max 会让「停用最新计划」不触发重拉", out.PlansVersion, newest)
	}
}
