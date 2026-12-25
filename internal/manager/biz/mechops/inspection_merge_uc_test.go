package mechops

// ---------------------------------------------------------------------------
// T-39 验收：巡检结果合并（`MergeInspectionRunResults`）与 H5 任务包
//
// 五组断言，每组对应一处"看起来实现了、其实没有"的地方：
//
//	① **`skipped` 可被覆盖，其余四种结论不可**（表驱动逐状态）。判据写成
//	   "code 存在就算已有"也能让"不覆盖"看起来成立 —— 只有逐状态过一遍，
//	   才能区分"尊重别人的结论"与"第一批的 skipped 永久挡住后来人"。
//	② 分批中间批**仍是 running、不写 finished_at**，且只落真实上报的结论
//	   （不落 deriveInspectionOutcome 补出来的 `skipped(not_reported)`）。
//	③ CAS 落空 → 重试一次 → 成功；两次都落空 → 409 专属码（不是通用 conflict）。
//	④ 终态 / 不可合并来源 → 409，且**不是**并发那个码（前端处置不同）。
//	⑤ 任务包只给启用的计划、今日 running 的 run，且 `plans_version` 是
//	   集合级 max(updated_at)。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// fakeInspectionRepo 的合并实现（CAS 语义与 store 一致：原文不等 → 0 行）。
//
// 写在测试文件里而不是 s0_fakes_test.go：那个文件是三个切片共用的替身集合，
// T-39 的方法只被本文件用到，放一起能让"这条 CAS 证据来自哪一片"一眼看出来。
func (f *fakeInspectionRepo) MergeRunResults(_ context.Context, w MergeRunResultsWrite) (int64, error) {
	run, ok := f.runs[w.RunID]
	if !ok {
		return 0, nil
	}
	if run.ResultsJSON != w.ExpectResultsJSON {
		// 读到之后有人先写了：条件不成立，一行都不动。
		return 0, nil
	}
	run.ResultsJSON = w.ResultsJSON
	run.State = w.State
	run.ReportMd = w.ReportMd
	run.FinishedAt = w.FinishedAt
	return 1, nil
}

// MaxPlanUpdatedAt 让任务包的版本号可测（真实实现取全集，含停用/软删）。
func (f *fakeInspectionRepo) MaxPlanUpdatedAt(context.Context) (time.Time, error) {
	var out time.Time
	for _, p := range f.plans {
		if p.UpdatedAt.After(out) {
			out = p.UpdatedAt
		}
	}
	return out, nil
}

// lostCASInspectionRepo 让前 N 次合并"输掉 CAS"，用来走重试与耗尽两条路径。
type lostCASInspectionRepo struct {
	*fakeInspectionRepo
	losses int
}

func (f *lostCASInspectionRepo) MergeRunResults(ctx context.Context, w MergeRunResultsWrite) (int64, error) {
	if f.losses > 0 {
		f.losses--
		return 0, nil
	}
	return f.fakeInspectionRepo.MergeRunResults(ctx, w)
}

type mergeHarness struct {
	svc  *Service
	insp *fakeInspectionRepo
	plan *mechops.InspectionPlan
}

// newMergeHarness 造一份计划 + 一条调度器建的 running run（results_json='[]'）。
func newMergeHarness(t *testing.T, items []CheckItem, existing ...CheckResult) *mergeHarness {
	t.Helper()
	insp := newFakeInspectionRepo()
	plan := insp.addPlan(&mechops.InspectionPlan{
		PlanCode:       "TUN-A-DAILY",
		Name:           "隧道A日巡",
		CronSpec:       "0 9 * * *",
		ScopeJSON:      `{"resource_ids":[]}`,
		CheckItemsJSON: marshalJSON(items),
		Enabled:        true,
	})
	run := &mechops.InspectionRun{
		ID: 9, RunCode: "IR-1-20261213090000", PlanID: plan.ID,
		Source: mechops.InspectionSourceScheduler, State: mechops.InspectionRunning,
		DryRun: true, ResultsJSON: marshalJSON(existing),
		StartedAt: time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local),
	}
	insp.runs[run.ID] = run
	svc := New(Options{Inspections: insp})
	return &mergeHarness{svc: svc, insp: insp, plan: plan}
}

func manualItem(code string, required bool) CheckItem {
	return CheckItem{Code: code, Title: code, Type: mechops.InspectionItemManual, Required: required}
}

// ① 逐状态：只有 skipped 能被覆盖
func TestMergeOnlyOverridesSkipped(t *testing.T) {
	cases := []struct {
		existing  string
		overrides bool
	}{
		{mechops.InspectionResultOK, false},
		{mechops.InspectionResultAbnormal, false},
		{mechops.InspectionResultFailed, false},
		{mechops.InspectionResultDryRun, false},
		// 唯一可被覆盖的一种：它表示"这项没做"，不是结论。
		{mechops.InspectionResultSkipped, true},
	}
	for _, c := range cases {
		t.Run(c.existing, func(t *testing.T) {
			h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)},
				CheckResult{Code: "cam_online", State: c.existing, Detail: "别人做的"})
			out, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
				&InspectionMergeInput{Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK, Detail: "我做的"}}})
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			got := ParseResults(h.insp.runs[9].ResultsJSON)
			if c.overrides {
				if len(out.AppliedCodes) != 1 || out.AppliedCodes[0] != "cam_online" {
					t.Fatalf("skipped 必须可被覆盖，applied=%v skipped=%v", out.AppliedCodes, out.SkippedCodes)
				}
				if len(got) != 1 || got[0].Detail != "我做的" {
					t.Fatalf("结果是 %+v, want 覆盖成「我做的」", got)
				}
				return
			}
			// 不可覆盖：一个字节都不该写，且必须**告诉调用方**是谁挡住的。
			if len(out.AppliedCodes) != 0 {
				t.Fatalf("%s 已有人做过，不该被覆盖，applied=%v", c.existing, out.AppliedCodes)
			}
			if len(out.SkippedCodes) != 1 || out.SkippedCodes[0] != "cam_online" {
				t.Fatalf("skipped_codes = %v, want [cam_online]（不给它，H5 会把别人做的当成自己做的）", out.SkippedCodes)
			}
			if len(got) != 1 || got[0].Detail != "别人做的" {
				t.Fatalf("结果是 %+v, want 保留别人的结论", got)
			}
		})
	}
}

// ② 分批：中间批仍是 running，交完后才落终态
func TestMergeKeepsRunningUntilRequiredItemsAreAllIn(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{
		manualItem("cam_online", true),
		manualItem("fan_vibration", true),
	})

	// 第一批：只交一项。缺必填项 ⇒ **仍是 running**（这是分批能工作的前提；
	// 判成 failed 的话第二批就再也写不进去了）。
	first, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
		&InspectionMergeInput{Results: []CheckResult{
			{Code: "cam_online", State: mechops.InspectionResultOK},
			// 计划外的 code 也要保留（断网时手里是旧计划）。
			{Code: "cabinet_lock", State: mechops.InspectionResultOK},
		}})
	if err != nil {
		t.Fatalf("第一批: %v", err)
	}
	if first.State != mechops.InspectionRunning {
		t.Fatalf("第一批之后 state = %q, want running（还没交完）", first.State)
	}
	if first.FinishedAt != nil {
		t.Fatalf("还有必填项没交，finished_at 不该被写：%v", first.FinishedAt)
	}
	stored := ParseResults(h.insp.runs[9].ResultsJSON)
	for _, r := range stored {
		// 不许出现 deriveInspectionOutcome 补出来的 skipped(not_reported)：
		// 那是"这次没交"的结论，提前落库会让中途读报告的人以为这些项被处理过。
		if r.Code == "fan_vibration" {
			t.Fatalf("未上报的必填项不该被提前落库：%+v", r)
		}
	}

	// 第二批：把剩下的交完 → 终态 + finished_at。
	second, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
		&InspectionMergeInput{Results: []CheckResult{
			{Code: "fan_vibration", State: mechops.InspectionResultOK},
		}})
	if err != nil {
		t.Fatalf("第二批: %v", err)
	}
	if second.State != mechops.InspectionCompleted {
		t.Fatalf("交完之后 state = %q, want completed", second.State)
	}
	if second.FinishedAt == nil {
		t.Fatal("交完之后必须写 finished_at")
	}
	// 第一批交的项与计划外项都还在（合并不丢别人的结论）。
	codes := map[string]bool{}
	for _, r := range ParseResults(h.insp.runs[9].ResultsJSON) {
		codes[r.Code] = true
	}
	for _, want := range []string{"cam_online", "fan_vibration", "cabinet_lock"} {
		if !codes[want] {
			t.Fatalf("合并后的结果里缺 %q（三批结论必须都在）：%+v", want, codes)
		}
	}
}

// ③ CAS 落空 → 重试一次成功；两次都落空 → 409 专属码
func TestMergeRetriesOnceAfterLostCAS(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)})
	racing := &lostCASInspectionRepo{fakeInspectionRepo: h.insp, losses: 1}
	h.svc.dep.Inspections = racing

	out, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
		&InspectionMergeInput{Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}}})
	if err != nil {
		t.Fatalf("第一次 CAS 落空后应该重试成功，got %v", err)
	}
	if len(out.AppliedCodes) != 1 || out.State != mechops.InspectionCompleted {
		t.Fatalf("重试之后 = %+v, want 落库且 completed", out)
	}
}

func TestMergeGivesUpAfterTwoLostCAS(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)})
	racing := &lostCASInspectionRepo{fakeInspectionRepo: h.insp, losses: 2}
	h.svc.dep.Inspections = racing

	_, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
		&InspectionMergeInput{Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}}})
	if !errors.Is(err, ErrInspectionConcurrentSubmit) {
		t.Fatalf("两次都落空 → %v, want ErrInspectionConcurrentSubmit", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("必须同时 Is(errs.ErrConflict)，否则 mapError 走不到 409，got %v", err)
	}
}

// ④ 终态 / 不可合并来源 → 普通 409（不是并发那个码）
func TestMergeRejectsNonMergeableRuns(t *testing.T) {
	t.Run("终态", func(t *testing.T) {
		h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)})
		h.insp.runs[9].State = mechops.InspectionAborted
		_, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
			&InspectionMergeInput{Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}}})
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("终态 run → %v, want 409", err)
		}
		if errors.Is(err, ErrInspectionConcurrentSubmit) {
			t.Fatalf("终态用的必须是通用 conflict 码：前端对它的处置是「改为新建一条」，不是「重试」")
		}
	})
	t.Run("manual 来源", func(t *testing.T) {
		h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)})
		h.insp.runs[9].Source = mechops.InspectionSourceManual
		_, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
			&InspectionMergeInput{Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}}})
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("manual 来源 → %v, want 409（它在创建时就一次交完，没有「进行中」的阶段）", err)
		}
	})
	t.Run("空 results", func(t *testing.T) {
		h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)})
		if _, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
			&InspectionMergeInput{}); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("空提交 → %v, want 400", err)
		}
	})
}

// ⑤ 任务包
func TestListH5InspectionTasksCarriesPlansAndTodaysRunningRuns(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)})
	// 再加一份**停用**的计划，并把它做成**最新**的那一份。
	//
	// 这正是 P2-1 的场景：停用的计划不下发（否则现场会按它去执行），但
	// plans_version 必须**因为它变了而变** —— 否则 H5 的整批重拉判据不触发，
	// 现场会继续按一张已停用的计划执行到本地 7 天 TTL 到期。
	disabledUpdatedAt := time.Now().Add(time.Hour)
	h.insp.addPlan(&mechops.InspectionPlan{
		PlanCode: "TUN-A-WEEKLY", Name: "周巡", CronSpec: "0 9 * * 1",
		ScopeJSON: `{"resource_ids":[]}`, CheckItemsJSON: marshalJSON([]CheckItem{manualItem("x", false)}),
		Enabled: false, UpdatedAt: disabledUpdatedAt,
	})
	h.plan.UpdatedAt = time.Now()

	out, err := h.svc.ListH5InspectionTasks(context.Background(), superScope())
	if err != nil {
		t.Fatalf("tasks: %v", err)
	}
	if len(out.Plans) != 1 || out.Plans[0].PlanCode != "TUN-A-DAILY" {
		t.Fatalf("plans = %+v, want 只含启用的那一份", out.Plans)
	}
	if len(out.Runs) != 1 || out.Runs[0].ID != 9 {
		t.Fatalf("runs = %+v, want 今日 running 的那一条", out.Runs)
	}
	// 版本号取全集：最新的是那份**停用**的计划 → 必须是它，而不是启用子集的 max。
	if out.PlansVersion == nil || !out.PlansVersion.Equal(disabledUpdatedAt) {
		t.Fatalf("plans_version = %v, want 停用计划 B 的 %v（版本号取全集、下发取启用子集）",
			out.PlansVersion, disabledUpdatedAt)
	}
}

// h5_offline 来源同样可合并：现场自己建的那条 run 也可能分几批补交。
// （manual 不行 —— 见 TestMergeRejectsNonMergeableRuns 的第二个子用例。）
func TestMergeAcceptsH5OfflineSource(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)})
	h.insp.runs[9].Source = mechops.InspectionSourceH5Offline

	out, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
		&InspectionMergeInput{Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}}})
	if err != nil {
		t.Fatalf("h5_offline 来源应可合并，got %v", err)
	}
	if len(out.AppliedCodes) != 1 || out.State != mechops.InspectionCompleted {
		t.Fatalf("out = %+v, want 落库且 completed", out)
	}
}

// P3-1：把同一批 `skipped` 再交一次 → **不写库**，也不能报 409。
//
// 这条在 SQLite 上测不出原来的 bug（它数匹配行），所以这里换一个**方言无关**的
// 证法：让 MergeRunResults 永远返回 0（模拟 MySQL 的"改同值算 0 行"）。
//
//	· 没有加固 → 两次 0 → 假 409「被并发提交」，而根本没人并发；
//	· 有加固   → 根本不会调用它 → 200 + applied_codes=[a]（它算「被处理了」）。
func TestMergeIdenticalSkippedReplayDoesNotWrite(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)},
		CheckResult{Code: "cam_online", State: mechops.InspectionResultSkipped, Detail: "没做"})
	// 永远"CAS 落空"：任何一次真正的写库都会变成 409。
	h.svc.dep.Inspections = &lostCASInspectionRepo{fakeInspectionRepo: h.insp, losses: 1 << 30}

	out, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
		&InspectionMergeInput{Results: []CheckResult{
			{Code: "cam_online", State: mechops.InspectionResultSkipped, Detail: "没做"},
		}})
	if err != nil {
		t.Fatalf("重放同一批 skipped 返回 %v, want 200（写库才是错的：内容逐字节相同）", err)
	}
	if len(out.AppliedCodes) != 1 || out.AppliedCodes[0] != "cam_online" {
		t.Fatalf("applied_codes = %v, want [cam_online]（skipped 不是结论，所以它算「被处理了」）", out.AppliedCodes)
	}
	if out.State != mechops.InspectionRunning {
		t.Fatalf("state = %q, want running（什么都没变）", out.State)
	}
}

// ---------------------------------------------------------------------------
// D1：h5_offline 的**首批**提交，缺必填项不等于失败
//
// 三条一起验，缺一条就会"顺手把 PC 那条路径也改了"：
//
//	① h5_offline 只交部分必填 → 落库 running、finished_at 为 nil、只落真实上报的
//	② 接着用合并端点交齐 → 终态（说明这张单没被封死）
//	③ PC 手工 create 的行为**一字不变**（缺必填仍是 failed 终态）
// ---------------------------------------------------------------------------

func TestH5OfflineCreateKeepsRunningOnPartialBatch(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{
		manualItem("cam_online", true),
		manualItem("fan_vibration", true),
	})
	ctx := context.Background()

	view, replayed, err := h.svc.CreateInspectionRun(ctx, superScope(), &InspectionRunInput{
		PlanID: h.plan.ID,
		// 客户端声明什么都不算：handler 会强制成 h5_offline，这里直接给同值。
		Source:  mechops.InspectionSourceH5Offline,
		Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}},
	})
	if err != nil || replayed {
		t.Fatalf("首批建 run: err=%v replayed=%v", err, replayed)
	}
	if view.State != mechops.InspectionRunning {
		t.Fatalf("首批只交了一半，state = %q, want running（原实现会落 failed 终态并封单）", view.State)
	}
	if view.FinishedAt != nil {
		t.Fatalf("还没交完就写了 finished_at：%v", view.FinishedAt)
	}
	// 只落真实上报的那一项：不落 deriveInspectionOutcome 补出来的 skipped(not_reported)。
	for _, r := range view.Results {
		if r.Code == "fan_vibration" {
			t.Fatalf("未上报的必填项被提前落库：%+v（那会让「还差几项」变成假的）", r)
		}
	}
	if len(view.Results) != 1 || view.Results[0].Code != "cam_online" {
		t.Fatalf("results = %+v, want 只有 cam_online", view.Results)
	}

	// ② 接着用合并端点交齐 → 终态。这一步证明"首批没把单封死"。
	out, err := h.svc.MergeInspectionRunResults(ctx, superScope(), view.ID, &InspectionMergeInput{
		Results: []CheckResult{{Code: "fan_vibration", State: mechops.InspectionResultOK}},
	})
	if err != nil {
		t.Fatalf("补交剩下的一项: %v（首批若是终态，这里会 409）", err)
	}
	if out.State != mechops.InspectionCompleted || out.FinishedAt == nil {
		t.Fatalf("补交完 = %+v, want completed 且带 finished_at", out)
	}
}

func TestManualCreateStillFailsOnMissingRequired(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{
		manualItem("cam_online", true),
		manualItem("fan_vibration", true),
	})
	view, _, err := h.svc.CreateInspectionRun(context.Background(), superScope(), &InspectionRunInput{
		PlanID:  h.plan.ID,
		Source:  mechops.InspectionSourceManual,
		Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}},
	})
	if err != nil {
		t.Fatalf("PC 手工建 run: %v", err)
	}
	// PC 是"一次交完"的会话形态：缺必填就是失败，**不能**跟着 h5_offline 一起改。
	if view.State != mechops.InspectionFailed {
		t.Fatalf("PC 手工缺必填 state = %q, want failed（偏离只对 h5_offline 开）", view.State)
	}
	if view.FinishedAt == nil {
		t.Fatal("PC 手工的终态必须有 finished_at")
	}
}
