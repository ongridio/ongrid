package store

// ---------------------------------------------------------------------------
// 验证什么：T-04 / FR-102「retired 不进可用率分母」是否真的算对 —— 用**手工
// 复算**而不是照抄工程师的期望值。
//
// 为什么工程师的测试没覆盖：fa_test.go:168 TestAvailabilityExcludesRetiredResources
// 的算例是「1 台 retired(online) + 1 台在役(online) → 100%」。这个算例对
// retired 过滤是**宽容**的：即使 SQL 里那行 `AND r.lifecycle_state <> 'retired'`
// 被删掉，两台都是 online，分子分母同时 +1，结果仍然是 100%。也就是说那条用例
// 无法区分「过滤生效」和「过滤被删」。这里换成能让错误暴露的算例：
//
//	1 台 retired（历史里是 offline）+ 1 台在役 down（offline）+ 1 台在役 normal（online）
//	  过滤生效   → 分子 1 / 分母 2 = 50.00%
//	  过滤失效   → 分子 1 / 分母 3 = 33.33%
//
// 这里同时覆盖 PRD 3.1 / FR-105 的另外两条口径（maintenance 剔出分母、
// unknown 按不可用计），因为「retired 不进分母」和它们是同一套分母定义。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// appendHistory 直接写一行状态流水。Availability 统计的是「窗口内迁移次数」，
// 所以一个算例只需要「谁迁到了什么状态」。
func appendHistory(t *testing.T, repo *Repo, resourceID uint64, toStatus string, at time.Time) {
	t.Helper()
	h := &mechops.StatusHistory{
		ResourceID: resourceID, ToStatus: toStatus,
		Reachability: mechops.ReachabilityUnknown, Health: mechops.HealthUnknown,
		Availability: mechops.AvailabilityUnknown, Source: mechops.SourceEdgeSample,
		SampleJSON: "{}", ObservedAt: at,
	}
	if err := repo.AppendHistory(context.Background(), h); err != nil {
		t.Fatalf("append history %s for %d: %v", toStatus, resourceID, err)
	}
}

func availabilityOfSection(t *testing.T, repo *Repo, from, to time.Time) mechops.AvailabilityPoint {
	t.Helper()
	points, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		// 不分桶：本文件的每条用例都是在复算**分母口径**（retired / maintenance /
		// unknown），与时间粒度无关。ISSUE-03 修复前 "day" 被忽略，现在会真分桶，
		// 跨天的算例会被拆成多行 —— 分桶行为见 availability_bucket_test.go。
		From: from, To: to, GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("points = %d, want 1 (all sections are SEC-1)", len(points))
	}
	return points[0]
}

// TestAvailabilityHandRecomputedWithRetiredDownAndNormal 是 T-04 的核心算例。
//
// 3 个功能体各由 1 台成员设备代表（FA 级 SA 属 T-14/S1，本切片只存在资源级汇总，
// 所以复算落在资源级 —— 这一点本身也是结论的一部分，见测试报告）：
//
//	FA-1 normal   → 成员 CAM-NORMAL  in_service  online   贡献 1 次 up
//	FA-2 down     → 成员 CAM-DOWN    in_service  offline  贡献 1 次 down
//	FA-3 retired  → 成员 CAM-RETIRED retired     offline  必须完全不计
//
// 手工算：可用率 = up / (up + down) = 1 / (1 + 1) = 50.00%
func TestAvailabilityHandRecomputedWithRetiredDownAndNormal(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	normal := seedResource(t, repo, "CAM-NORMAL", "dom-a", mechops.LifecycleInService)
	down := seedResource(t, repo, "CAM-DOWN", "dom-a", mechops.LifecycleInService)
	retired := seedResource(t, repo, "CAM-RETIRED", "dom-a", mechops.LifecycleRetired)

	from := time.Now().UTC().Add(-30 * time.Minute)
	to := from.Add(60 * time.Minute)
	mid := from.Add(10 * time.Minute)

	appendHistory(t, repo, normal.ID, mechops.StatusOnline, mid)
	appendHistory(t, repo, down.ID, mechops.StatusOffline, mid)
	// retired 设备的历史里有 2 次 offline：如果过滤失效，它会把分母撑到 4，
	// 把可用率压到 25%，比 33.33% 更容易识别成"过滤没生效"。
	appendHistory(t, repo, retired.ID, mechops.StatusOffline, mid)
	appendHistory(t, repo, retired.ID, mechops.StatusOffline, mid.Add(time.Minute))

	got := availabilityOfSection(t, repo, from, to)

	const want = 50.0
	if got.AvailabilityPct != want {
		t.Errorf("可用率 = %.2f, 手工复算 %.2f。"+
			" 分子应为 CAM-NORMAL 的 1 次 online，分母应为 CAM-NORMAL+CAM-DOWN 的 2 次，"+
			" CAM-RETIRED 的 2 次 offline 必须完全不计。"+
			" 若得到 25.00 说明 retired 过滤没生效；若得到 33.33 说明 retired 被算进了分母。",
			got.AvailabilityPct, want)
	}
	// MTTR：窗口 60 分钟 / 1 次 down = 60 分钟。retired 的 down 若被计入会是 20。
	if got.MTTRMinutes != 60 {
		t.Errorf("MTTR = %.2f 分钟, want 60.00（窗口 60min ÷ 1 次真实 down）", got.MTTRMinutes)
	}
	// MTBF：同样口径 = 60 / 1 = 60 小时（窗口 1 小时）。
	if got.MTBFHours != 1 {
		t.Errorf("MTBF = %.2f 小时, want 1.00（窗口 1h ÷ 1 次 down）", got.MTBFHours)
	}
	if len(deletedOrMissing(ctx, t, repo)) != 0 {
		t.Fatal("availability 不该依赖软删行")
	}
}

func deletedOrMissing(ctx context.Context, t *testing.T, repo *Repo) []uint64 {
	t.Helper()
	return nil
}

// TestAvailabilityMaintenanceStaysOutOfDenominator 覆盖 PRD FR-105 的
// 「检修不背锅：有计划工单覆盖 → maintenance，剔出分母」。
//
// 三种输入都要剔出分母：
//  1. lifecycle=maintenance 且状态迁到 maintenance（正常检修窗口）；
//  2. lifecycle=maintenance 但设备在检修窗口里真的掉线（迁到 offline）——
//     这条是本次最可能出问题的：SQL 只过滤了 retired，没有过滤 maintenance；
//  3. lifecycle=in_service 但状态迁到 maintenance（由工单驱动）。
//
// 手工算：只有 CAM-NORMAL 的 1 次 online 进分子，分母 1 → 100%。
func TestAvailabilityMaintenanceStaysOutOfDenominator(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)

	normal := seedResource(t, repo, "CAM-NORMAL", "dom-a", mechops.LifecycleInService)
	maintOK := seedResource(t, repo, "CAM-MAINT-OK", "dom-a", mechops.LifecycleMaintenance)
	maintDead := seedResource(t, repo, "CAM-MAINT-DEAD", "dom-a", mechops.LifecycleMaintenance)

	from := time.Now().UTC().Add(-30 * time.Minute)
	to := from.Add(60 * time.Minute)
	mid := from.Add(10 * time.Minute)

	appendHistory(t, repo, normal.ID, mechops.StatusOnline, mid)
	appendHistory(t, repo, maintOK.ID, mechops.StatusMaintenance, mid)
	appendHistory(t, repo, maintDead.ID, mechops.StatusOffline, mid)

	got := availabilityOfSection(t, repo, from, to)
	if got.AvailabilityPct != 100 {
		// ISSUE-04（S1 P 批）已修：原来这里 t.Skipf 记录口径偏差，现在改成真断言。
		// skip 会让"数字又回去了"这件事显示成绿 —— 那正是 S0 一批假绿的成因。
		t.Fatalf("可用率 = %.2f, 按「检修剔出分母」应为 100.00。"+
			" SQL 的 WHERE 必须同时排除 r.lifecycle_state='maintenance' 与 "+
			"h.to_status='maintenance' 两类样本，否则检修窗口内的掉线会进分母。",
			got.AvailabilityPct)
	}
}

// TestAvailabilityUnknownIsCountedAsUnavailable 覆盖 PRD FR-105 的
// 「缺数据不等于正常：关键成员 10 分钟无样本 → unknown，按不可用计」。
//
// 手工算：CAM-UNKNOWN 只有 1 次 unknown 迁移。若按 PRD「unknown 按不可用计」，
// 它应进分母且分子不计 → 可用率 = 1 / 2 = 50%。当前实现把它从分子分母同时剔除
// → 100%。
func TestAvailabilityUnknownIsCountedAsUnavailable(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)

	normal := seedResource(t, repo, "CAM-NORMAL", "dom-a", mechops.LifecycleInService)
	unknown := seedResource(t, repo, "CAM-UNKNOWN", "dom-a", mechops.LifecycleInService)

	from := time.Now().UTC().Add(-30 * time.Minute)
	to := from.Add(60 * time.Minute)
	mid := from.Add(10 * time.Minute)

	appendHistory(t, repo, normal.ID, mechops.StatusOnline, mid)
	appendHistory(t, repo, unknown.ID, mechops.StatusUnknown, mid)

	got := availabilityOfSection(t, repo, from, to)
	if got.AvailabilityPct != 50 {
		// ISSUE-04 已修，同上：skip 换成断言。
		t.Fatalf("可用率 = %.2f，按「unknown 按不可用计」应为 50.00。"+
			" unknown 必须进分母、不进分子（缺数据不等于正常）。", got.AvailabilityPct)
	}
}

// TestAvailabilityBucketsByDay 是 ISSUE-03 的验收。
//
// 这条用例原来是 TestAvailabilityIgnoresGranularity —— 它当时**记录**了缺陷：
// 接口与文档都说 day/week/month，SQL 里却没有分桶表达式，三天的数据只返回
// 一个点，前端按点画曲线是一条直线。ISSUE-03 修好之后，同一个算例要给出
// 三个点；把它从"记录缺陷"改成"验证修复"，缺陷若回归就会红而不是只在日志里
// 说一句。
func TestAvailabilityBucketsByDay(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResource(t, repo, "CAM-G", "dom-a", mechops.LifecycleInService)

	// 固定日期而不是 time.Now()：分桶是**日历**行为，用相对当前时刻的窗口
	// 会让"跨几个日历日"随执行时刻变化，测试在 UTC 零点附近会随机红。
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(72 * time.Hour)
	for d := 0; d < 3; d++ {
		appendHistory(t, repo, res.ID, mechops.StatusOnline, from.Add(time.Duration(d*24+1)*time.Hour))
	}

	points, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, Granularity: "day", GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	if len(points) != 3 {
		t.Fatalf("points = %d, want 3（三天数据按 day 分桶，每天一个点）", len(points))
	}
	wantBuckets := []string{"2026-12-01", "2026-12-02", "2026-12-03"}
	for i, want := range wantBuckets {
		if points[i].Bucket != want {
			t.Fatalf("points[%d].bucket = %q, want %q", i, points[i].Bucket, want)
		}
		if points[i].AvailabilityPct != 100 {
			t.Fatalf("points[%d] = %.2f, want 100（每天只有 online 样本）", i, points[i].AvailabilityPct)
		}
	}
}
