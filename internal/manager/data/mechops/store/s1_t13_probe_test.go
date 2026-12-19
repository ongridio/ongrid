package store

// ---------------------------------------------------------------------------
// 验证什么：T-13 的在 store 侧的三件事 —— 尤其是「循环回写 FA 状态」到底有没有
// 真的落到 functional_assets.state。
//
// 为什么 fa_state_loop_test.go 没覆盖：
//   它用的是 fakeFA，`UpdateFA` 只把计数器 +1，**从不检查写进去的是哪些列**。
//   于是"循环回写状态"这条在测试里永远是绿的，而 store 的 UpdateFA 是一份
//   白名单 `Select(...)`：只要 state / state_reason / computed_at 不在名单里，
//   回写就是空操作，页面永远停在 unknown —— 正是这段代码的注释说要修的那个问题。
//   这个差异只有在真库上才看得见。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// s1f13FA inserts one functional asset row.
func s1f13FA(t *testing.T, repo *Repo, code string) *mechops.FunctionalAsset {
	t.Helper()
	fa := &mechops.FunctionalAsset{
		FaCode: code, FaType: "segment", Pattern: mechops.FaPatternSegment,
		FaLevel: 1, SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		MinRequired: 1, CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone,
		State: mechops.FaStateUnknown, Enabled: true, RedundancyRulesJSON: "{}",
	}
	if err := repo.CreateFA(context.Background(), fa); err != nil {
		t.Fatalf("create fa: %v", err)
	}
	return fa
}

// TestS1UpdateFAPersistsStateWriteBack 是 suspicion 6 的根：循环把 state /
// state_reason / computed_at 写在 FA 对象上再调 UpdateFA，这三列必须真的落库。
//
// 期望：GetFA 读回来 state=degraded、state_reason 非空、computed_at 非空。
// 现状：UpdateFA 的 Select 白名单里没有这三列 → 回写是空操作。
func TestS1UpdateFAPersistsStateWriteBack(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := s1f13FA(t, repo, "FA-WRITEBACK")
	before, err := repo.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("get fa: %v", err)
	}

	// 模拟 fa_state_loop 的回写：T-13 修复后走 ApplyFAStateTransition
	// （实体状态与流水同事务）。入口变了，断言不变 —— 三列必须真的落库。
	computed := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if err := repo.ApplyFAStateTransition(ctx, fa.ID, biz.FAStateTransition{
		State:       mechops.FaStateDegraded,
		StateReason: "redundancy_impaired",
		ComputedAt:  computed,
		History: &mechops.FaStateHistory{
			FunctionalAssetID: fa.ID, FaCode: fa.FaCode,
			FromState: mechops.FaStateUnknown, ToState: mechops.FaStateDegraded,
			Reason: "redundancy_impaired", OccurredAt: computed,
		},
	}); err != nil {
		t.Fatalf("apply transition: %v", err)
	}

	got, err := repo.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("get fa again: %v", err)
	}
	// updated_at 是子功能体 observed_at 的兜底来源，一并记录：如果它也不动，
	// 节点型 FA 的子件会在 10 分钟后集体判 unknown（见下一个用例）。
	t.Logf("回写后：state=%q state_reason=%q computed_at=%v updated_at=%v（回写前 updated_at=%v）",
		got.State, got.StateReason, got.ComputedAt, got.UpdatedAt, before.UpdatedAt)
	if got.State != mechops.FaStateDegraded {
		t.Fatalf("回写后 functional_assets.state = %q, want degraded。\n"+
			"store/fa.go:25 的 UpdateFA 用 Select 白名单，名单里没有 state / state_reason / computed_at，"+
			"所以 fa_state_loop.go:178-184 的回写是空操作 —— 页面会永远停在 unknown",
			got.State)
	}
	if got.StateReason != "redundancy_impaired" {
		t.Fatalf("回写后 state_reason = %q, want redundancy_impaired", got.StateReason)
	}
	if got.ComputedAt == nil {
		t.Fatal("回写后 computed_at 仍是 NULL")
	}
}

// TestS1LoadLiveStateReadsMemberObservedAt 验实时取数的三个关键点：
//   - 成员状态与 observed_at 来自 mechops_status_current（LEFT JOIN，没有就是零值）；
//   - 子功能体的 observed_at 优先取 computed_at；
//   - 没有 status_current 行的成员必须带零值 ObservedAt（评估层据此判 unknown）。
func TestS1LoadLiveStateReadsMemberObservedAt(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := s1f13FA(t, repo, "FA-LIVE")

	fresh := seedResource(t, repo, "CAM-FRESH", "dom-a", mechops.LifecycleInService)
	stale := seedResource(t, repo, "CAM-STALE", "dom-a", mechops.LifecycleInService)
	silent := seedResource(t, repo, "CAM-SILENT", "dom-a", mechops.LifecycleInService)
	for _, r := range []*mechops.Resource{fresh, stale, silent} {
		if err := repo.AddMember(ctx, &mechops.FaMember{
			FaID: fa.ID, ResourceID: r.ID, MemberRole: mechops.FaMemberRequired, Weight: 1,
		}); err != nil {
			t.Fatalf("add member: %v", err)
		}
	}
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		id    uint64
		state string
		at    time.Time
	}{
		{fresh.ID, mechops.StatusOnline, now.Add(-30 * time.Second)},
		{stale.ID, mechops.StatusOnline, now.Add(-11 * time.Minute)},
	} {
		if err := db.Create(&mechops.StatusCurrent{
			ResourceID: row.id, Status: row.state, ObservedAt: row.at,
		}).Error; err != nil {
			t.Fatalf("seed status_current: %v", err)
		}
	}

	live, err := repo.LoadLiveState(ctx, fa.ID)
	if err != nil {
		t.Fatalf("load live: %v", err)
	}
	if len(live.Members) != 3 {
		t.Fatalf("members = %d, want 3", len(live.Members))
	}
	byID := map[uint64]int{}
	for i, m := range live.Members {
		byID[m.ResourceID] = i
	}
	if m := live.Members[byID[fresh.ID]]; m.State != mechops.StatusOnline || m.ObservedAt.IsZero() {
		t.Fatalf("fresh member = %+v, want online with an observed_at", m)
	}
	if m := live.Members[byID[stale.ID]]; m.ObservedAt.IsZero() || now.Sub(m.ObservedAt) < 10*time.Minute {
		t.Fatalf("stale member observed_at = %v, want ~11min ago", m.ObservedAt)
	}
	// 没有 status_current 行 → 状态空串 + 零值时间，评估层据此判 unknown。
	if m := live.Members[byID[silent.ID]]; m.State != "" || !m.ObservedAt.IsZero() {
		t.Fatalf("silent member = %+v, want empty state and zero observed_at", m)
	}
}

// TestS1ChildStateNeverUpdatesSoNodesStayDown 是上一条的连锁后果，单独列出来
// 是因为它比"页面停在 unknown"严重得多：
//
//	节点型 FA（隧道）的组成件是子 FA。父的实时取数从
//	mechops_functional_assets.state 读子件状态，而这一列**永远不会被回写更新**
//	（同一个 UpdateFA 白名单问题）。于是子件恒为 unknown → 按不可用计 →
//	节点加权分恒为 0 → 任何"由子 FA 组成"的节点永远 down。
//
// 期望：回写子件状态后，父的 LoadLiveState 能读到 degraded。
func TestS1ChildStateNeverUpdatesSoNodesStayDown(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	parent := s1f13FA(t, repo, "FA-NODE-PARENT")
	parent.Pattern = mechops.FaPatternNode
	if err := repo.UpdateFA(ctx, parent); err != nil {
		t.Fatalf("set node pattern: %v", err)
	}
	child := &mechops.FunctionalAsset{
		FaCode: "FA-NODE-CHILD", FaType: "segment", Pattern: mechops.FaPatternSegment,
		FaLevel: 2, ParentFaID: &parent.ID, SiteID: 1, SiteCode: "SITE-1",
		SectionCode: "SEC-1", Dom: "dom-a", MinRequired: 1, CriticalityWeight: 3,
		RedundancyMode: mechops.FaRedundancyNone, State: mechops.FaStateUnknown,
		Enabled: true, RedundancyRulesJSON: "{}",
	}
	if err := repo.CreateFA(ctx, child); err != nil {
		t.Fatalf("create child: %v", err)
	}

	// 子件自己的评估循环把它判成 degraded，然后回写 —— 与 fa_state_loop.go:178-184 同一条路径。
	computed := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if err := repo.ApplyFAStateTransition(ctx, child.ID, biz.FAStateTransition{
		State:       mechops.FaStateDegraded,
		StateReason: "redundancy_impaired",
		ComputedAt:  computed,
	}); err != nil {
		t.Fatalf("write back child state: %v", err)
	}

	live, err := repo.LoadLiveState(ctx, parent.ID)
	if err != nil {
		t.Fatalf("load parent live: %v", err)
	}
	if len(live.Children) != 1 {
		t.Fatalf("children = %d, want 1", len(live.Children))
	}
	if got := live.Children[0].State; got != mechops.FaStateDegraded {
		t.Fatalf("父读到的子件状态 = %q, want degraded。\n"+
			"子件回写没落库 → 父永远读到 unknown → 按不可用计 → 加权分 0 → 节点型 FA 永远 down",
			got)
	}
}

// TestS1HistoryIsAppendOnlyAndPrunable pins the two store operations the loop
// depends on: append without any update path, and retention pruning by时间.
func TestS1HistoryIsAppendOnlyAndPrunable(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := s1f13FA(t, repo, "FA-HIST")
	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	for i := 0; i < 5; i++ {
		if err := repo.AppendFAStateHistory(ctx, &mechops.FaStateHistory{
			FunctionalAssetID: fa.ID, FaCode: fa.FaCode,
			FromState: mechops.FaStateNormal, ToState: mechops.FaStateDegraded,
			Reason: "redundancy_impaired", Score: 0.5,
			OccurredAt: base.Add(time.Duration(i) * time.Hour),
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	rows, err := repo.ListFAStateHistory(ctx, fa.ID, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 5 {
		t.Fatalf("rows = %d, want 5", len(rows))
	}
	// 最新在前。
	if rows[0].OccurredAt.Before(rows[4].OccurredAt) {
		t.Fatalf("list 顺序错误：first=%v last=%v", rows[0].OccurredAt, rows[4].OccurredAt)
	}
	// 保留期清理：只删 cutoff 之前的。
	n, err := repo.PruneFAStateHistory(ctx, base.Add(2*time.Hour+time.Minute), 100)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 3 {
		t.Fatalf("prune 删了 %d 行, want 3", n)
	}
	left, err := repo.ListFAStateHistory(ctx, fa.ID, 0)
	if err != nil {
		t.Fatalf("list after prune: %v", err)
	}
	if len(left) != 2 {
		t.Fatalf("清理后剩 %d 行, want 2", len(left))
	}
}
