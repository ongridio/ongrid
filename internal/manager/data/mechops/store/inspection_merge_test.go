package store

// ---------------------------------------------------------------------------
// T-39 存储层验收：`MergeRunResults` 的 CAS
//
// 这条 UPDATE 是"两个人的结论都不丢"的**全部机制**，所以只测一件事：
//
//	拿**旧的** results_json 去写 → 0 行，且库里一个字节都没变；
//	拿**当前**的 results_json 去写 → 1 行。
//
// 前端/用例层的"重试一次"靠的就是这个返回值：0 = 我读到的那一版已经被别人换掉了。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func TestMergeRunResultsIsCompareAndSwap(t *testing.T) {
	t.Parallel()
	repo, db := inspectionDB(t)
	ctx := context.Background()
	plan := newTestPlan("TUN-A-DAILY")
	if err := repo.CreatePlan(ctx, plan); err != nil {
		t.Fatalf("create plan: %v", err)
	}
	// 调度器建的空壳 run：results_json='[]'，state=running。
	run := newTestRun("IR-1-20261213090000", plan.ID, mechops.InspectionRunning)
	run.ResultsJSON = "[]"
	if err := repo.CreateRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	stale := run.ResultsJSON // 第一版原文（后面会被换掉）

	// ① 用当前原文写 → 成功。
	first := `[{"code":"a","state":"skipped"}]`
	n, err := repo.MergeRunResults(ctx, biz.MergeRunResultsWrite{
		RunID: run.ID, ExpectResultsJSON: stale, ResultsJSON: first,
		State: mechops.InspectionRunning, ReportMd: "",
	})
	if err != nil {
		t.Fatalf("第一次合并: %v", err)
	}
	if n != 1 {
		t.Fatalf("第一次合并 RowsAffected = %d, want 1", n)
	}

	// ② 拿**已经过期**的原文再写一次 → 0 行（这就是"别人先写了"）。
	n2, err := repo.MergeRunResults(ctx, biz.MergeRunResultsWrite{
		RunID: run.ID, ExpectResultsJSON: stale, ResultsJSON: `[{"code":"a","state":"ok"}]`,
		State: mechops.InspectionCompleted, ReportMd: "# 覆盖掉了",
	})
	if err != nil {
		t.Fatalf("第二次合并: %v", err)
	}
	if n2 != 0 {
		t.Fatalf("拿过期原文写 RowsAffected = %d, want 0（CAS 没生效，别人的结论会被静默覆盖）", n2)
	}

	// ③ 库里必须一个字都没变（不是"改了但返回 0"）。
	var got mechops.InspectionRun
	if err := db.Where("id = ?", run.ID).First(&got).Error; err != nil {
		t.Fatalf("读回 run: %v", err)
	}
	if got.ResultsJSON != first || got.State != mechops.InspectionRunning {
		t.Fatalf("CAS 落空之后库里被改了：results=%s state=%s", got.ResultsJSON, got.State)
	}

	// ④ 用新的原文写 → 成功，且 `FinishedAt` 指针原样透传（这里传的是**非 NULL**）。
	//
	// 写 NULL 的那条路径（分批中间批）**当前不可达**：能走到合并的 run 一定是
	// `running`，而 `running` 的 run 的 `finished_at` 本来就是 NULL —— 用
	// `Updates` 写一个 nil 只会把它再写一遍 NULL，等价于没写。
	// 所以这条用例验的是"指针透传"（传什么写什么），不是"能把非 NULL 清成 NULL"。
	n3, err := repo.MergeRunResults(ctx, biz.MergeRunResultsWrite{
		RunID: run.ID, ExpectResultsJSON: first, ResultsJSON: `[{"code":"a","state":"ok"}]`,
		State: mechops.InspectionCompleted, ReportMd: "# 完成", FinishedAt: ptrTime(time.Now()),
	})
	if err != nil {
		t.Fatalf("第三次合并: %v", err)
	}
	if n3 != 1 {
		t.Fatalf("第三次合并 RowsAffected = %d, want 1", n3)
	}
	if err := db.Where("id = ?", run.ID).First(&got).Error; err != nil {
		t.Fatalf("读回 run: %v", err)
	}
	if got.State != mechops.InspectionCompleted || got.FinishedAt == nil {
		t.Fatalf("终态没落库：state=%s finished_at=%v", got.State, got.FinishedAt)
	}

	// ⑤ 不存在的 run → 0 行（不是报错：上层据此走重试分支）。
	n4, err := repo.MergeRunResults(ctx, biz.MergeRunResultsWrite{
		RunID: 9999, ExpectResultsJSON: "[]", ResultsJSON: "[]", State: mechops.InspectionRunning,
	})
	if err != nil {
		t.Fatalf("不存在的 run 应返回 0 行而不是错: %v", err)
	}
	if n4 != 0 {
		t.Fatalf("不存在的 run RowsAffected = %d, want 0", n4)
	}
}

// ptrTime 是 store 测试里唯一缺的一个小工具（其它文件各自内联）。
func ptrTime(v time.Time) *time.Time { return &v }
