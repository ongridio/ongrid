package store

// D-01 / FR-205 的存储层回归：`ApplyManualStatus` 必须把"当前快照"与"一行
// 流水"写进同一笔事务。
//
// 这三个用例针对的是 47 验收记录里那条**看起来最矛盾**的现场证据：
// `mechops_status_history` 里有 10 行 `from='' → online`（res 11/12/13/21/22、
// res 1/2、res 100），而 `mechops_status_current` 只有 1 行 —— "流水说有、当前
// 说不存在"。根因是 biz 先 AppendHistory（成功）再 UpsertCurrent（MySQL 1292
// 零日期，失败），中间没有事务。SQLite 不拒零日期，所以旧实现的两个动作在单测
// 里都能成功 → 旧测试永远发现不了这件事；**能发现它的是"第二步失败时第一步必须
// 回滚"这条断言**（TestApplyManualStatusRollsBackHistoryWhenSnapshotFails）。

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// manualSnapshot 造一份"手工置 online"的快照与流水（与 biz.ManualStatus 组装
// 出来的形状逐字段一致：observed_at 取同一个 now，source=manual）。
func manualSnapshot(resourceID uint64, from, to string, now time.Time) (*mechops.StatusCurrent, *mechops.StatusHistory) {
	next := &mechops.StatusCurrent{
		ResourceID: resourceID, Status: to,
		Reachability: mechops.ReachabilityUnknown, Health: mechops.HealthUnknown,
		Availability: mechops.AvailabilityUnknown,
		ReasonCode:   "manual", ReasonDetail: "维护窗口内校正", Source: mechops.SourceManual,
		ObservedAt: now, LastChangeAt: now,
	}
	h := &mechops.StatusHistory{
		ResourceID: resourceID, FromStatus: from, ToStatus: to,
		Reachability: mechops.ReachabilityUnknown, Health: mechops.HealthUnknown,
		Availability: mechops.AvailabilityUnknown,
		ReasonCode:   "manual", Source: mechops.SourceManual,
		SampleJSON: `{"reason":"维护窗口内校正"}`, ObservedAt: now,
	}
	return next, h
}

// TestApplyManualStatusWritesSnapshotAndHistoryWithSameObservedAt 是无快照资源
// 的首次手工置状态：两张表都要有行，且 observed_at 逐字相同。
//
// "首次"是关键：47 上所有成功的 200 都发生在**已有** status_current 行的资源
// 上（走 UPDATE 路径），没行的一律 500。所以这条用例必须从一个**空表**开始。
func TestApplyManualStatusWritesSnapshotAndHistoryWithSameObservedAt(t *testing.T) {
	t.Parallel()
	db, cap := captureDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "D01-CAM-1", "dom-a", "")

	// 前提：这个资源没有任何快照行（GET /status/current 404 的那种）。
	if _, err := repo.GetCurrent(ctx, res.ID); !errIsNotFound(err) {
		t.Fatalf("前提不成立：新资源不该有 status_current 行，got %v", err)
	}

	now := time.Now()
	next, h := manualSnapshot(res.ID, "", mechops.StatusOnline, now)
	applied, err := repo.ApplyManualStatus(ctx, next, 0, h)
	if err != nil {
		t.Fatalf("ApplyManualStatus(首次): %v", err)
	}
	if !applied {
		t.Fatal("ApplyManualStatus(首次) 返回 applied=false：空表上的第一次写必须成功")
	}

	cur, err := repo.GetCurrent(ctx, res.ID)
	if err != nil {
		t.Fatalf("GetCurrent: %v", err)
	}
	if cur.Status != mechops.StatusOnline || cur.Source != mechops.SourceManual {
		t.Fatalf("快照没写进去：status=%q source=%q", cur.Status, cur.Source)
	}
	if cur.Generation != 1 {
		t.Fatalf("generation = %d, want 1（CAS 每次成功 +1）", cur.Generation)
	}
	if cur.ObservedAt.IsZero() {
		t.Fatal("observed_at 是零值 —— MySQL 的 NO_ZERO_DATE 会拒这一行（D-01 的直接成因）")
	}
	if !cur.ObservedAt.Equal(now) {
		t.Fatalf("observed_at = %v, want %v", cur.ObservedAt, now)
	}

	rows, total, err := repo.ListHistory(ctx, biz.Page{Page: 1, PageSize: 50}, res.ID, nil, nil, "")
	if err != nil {
		t.Fatalf("ListHistory: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("流水 %d 行, want 1（首次置状态必须留一条 from='' → online）", total)
	}
	if rows[0].FromStatus != "" || rows[0].ToStatus != mechops.StatusOnline {
		t.Fatalf("流水 = %q → %q, want \"\" → online", rows[0].FromStatus, rows[0].ToStatus)
	}
	// 两表的 observed_at 必须逐字相同：不同的话，"最后一次观测"在同一台设备上
	// 有两个答案，stale 判定（RunStatusLoop 按 status_current.observed_at 判）
	// 与流水时间线会各说各话。
	if !rows[0].ObservedAt.Equal(cur.ObservedAt) {
		t.Fatalf("status_current.observed_at=%v ≠ status_history.observed_at=%v（两表必须同源）",
			cur.ObservedAt, rows[0].ObservedAt)
	}
	_ = cap // 本用例不断言 SQL 形状（它在 SQLite 上行为已足够）

	// 第二次置状态（UPDATE 路径）：generation 前进，observed_at 必须是新的 now。
	now2 := now.Add(time.Minute)
	next2, h2 := manualSnapshot(res.ID, mechops.StatusOnline, mechops.StatusOffline, now2)
	if _, err := repo.ApplyManualStatus(ctx, next2, 1, h2); err != nil {
		t.Fatalf("ApplyManualStatus(第二次): %v", err)
	}
	cur2, err := repo.GetCurrent(ctx, res.ID)
	if err != nil {
		t.Fatalf("GetCurrent(2): %v", err)
	}
	if cur2.Status != mechops.StatusOffline || cur2.Generation != 2 {
		t.Fatalf("第二次置状态后 status=%q generation=%d, want offline/2", cur2.Status, cur2.Generation)
	}
	if !cur2.ObservedAt.After(cur.ObservedAt) {
		t.Fatalf("UPDATE 路径的 observed_at 没有推进（%v → %v）—— 手工置的状态 10 分钟后会被判 stale",
			cur.ObservedAt, cur2.ObservedAt)
	}
}

// TestApplyManualStatusRollsBackHistoryWhenSnapshotFails 是**原子性**的那条腿：
// 快照写不进去时，流水一行都不许落。
//
// 怎么造"快照写失败"：把 mechops_status_current 表 drop 掉（等价于 47 上那条
// 1292 —— 第二步在数据库侧被拒）。这正是 47 上发生的事：第一步成功、第二步
// 失败，留下 10 行"流水说有、当前说没有"的脏数据。
func TestApplyManualStatusRollsBackHistoryWhenSnapshotFails(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "D01-CAM-2", "dom-a", "")

	if err := db.Migrator().DropTable(&mechops.StatusCurrent{}); err != nil {
		t.Fatalf("drop status_current: %v", err)
	}

	now := time.Now()
	next, h := manualSnapshot(res.ID, "", mechops.StatusOnline, now)
	applied, err := repo.ApplyManualStatus(ctx, next, 0, h)
	if err == nil {
		t.Fatal("快照表没了，ApplyManualStatus 必须返回 error（不能静默当成 CAS 落空）")
	}
	if applied {
		t.Fatal("applied 必须为 false")
	}

	var count int64
	if err := db.Model(&mechops.StatusHistory{}).Where("resource_id = ?", res.ID).Count(&count).Error; err != nil {
		t.Fatalf("count history: %v", err)
	}
	if count != 0 {
		t.Fatalf("流水落了 %d 行 —— 快照写失败时流水必须一起回滚（这正是 47 上 10 行脏流水的成因）", count)
	}
}

// TestApplyManualStatusLostCASRollsBackHistory：CAS 没抢到（generation 已被别人
// 推进）时，快照不动、流水也不落。"流水有、当前无"不该以任何形式回来。
func TestApplyManualStatusLostCASRollsBackHistory(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "D01-CAM-3", "dom-a", "")

	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := db.Create(&mechops.StatusCurrent{
		ResourceID: res.ID, Status: mechops.StatusUnknown,
		Reachability: mechops.ReachabilityUnknown, Health: mechops.HealthUnknown,
		Availability: mechops.AvailabilityUnknown, Source: mechops.SourceEdgeSample,
		ObservedAt: base, LastChangeAt: base, Generation: 7,
	}).Error; err != nil {
		t.Fatalf("seed status_current: %v", err)
	}

	now := time.Now()
	next, h := manualSnapshot(res.ID, mechops.StatusUnknown, mechops.StatusOnline, now)
	// 期望 generation=0，库里是 7 → UPDATE 撞 0 行、INSERT 撞唯一索引。
	applied, err := repo.ApplyManualStatus(ctx, next, 0, h)
	if err != nil {
		t.Fatalf("CAS 落空不该是 error（它是并发下的正常分支），got %v", err)
	}
	if applied {
		t.Fatal("generation 不匹配却报告 applied=true")
	}
	cur, err := repo.GetCurrent(ctx, res.ID)
	if err != nil {
		t.Fatalf("GetCurrent: %v", err)
	}
	if cur.Generation != 7 || cur.Status != mechops.StatusUnknown {
		t.Fatalf("落空的 CAS 改动了快照：generation=%d status=%q, want 7/unknown", cur.Generation, cur.Status)
	}
	var count int64
	if err := db.Model(&mechops.StatusHistory{}).Where("resource_id = ?", res.ID).Count(&count).Error; err != nil {
		t.Fatalf("count history: %v", err)
	}
	if count != 0 {
		t.Fatalf("落空的 CAS 仍写了 %d 行流水（流水必须与快照同生同灭）", count)
	}
}
