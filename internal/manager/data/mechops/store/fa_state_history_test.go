package store

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// T-13 的存储侧：流水只追加 + 分批清理 + 实时取数（成员状态 join 采集时刻）
// ---------------------------------------------------------------------------

func seedFAWithID(t *testing.T, repo *Repo, code string, id uint64) *mechops.FunctionalAsset {
	t.Helper()
	fa := &mechops.FunctionalAsset{
		FaCode: code, FaType: "tunnel", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, MinRequired: 1,
		State: mechops.FaStateUnknown, Enabled: true, RedundancyRulesJSON: "{}",
	}
	if id != 0 {
		fa.ID = id
	}
	if err := repo.CreateFA(context.Background(), fa); err != nil {
		t.Fatalf("seed fa %s: %v", code, err)
	}
	return fa
}

func TestAppendAndListFAStateHistory(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := seedFAWithID(t, repo, "FA-HIST-1", 0)

	base := time.Now().UTC().Add(-3 * time.Hour)
	for i, to := range []string{mechops.FaStateNormal, mechops.FaStateDegraded, mechops.FaStateDown} {
		if err := repo.AppendFAStateHistory(ctx, &mechops.FaStateHistory{
			FunctionalAssetID: fa.ID, FaCode: fa.FaCode,
			FromState: mechops.FaStateUnknown, ToState: to, Reason: "test",
			Score: 1, OccurredAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	rows, err := repo.ListFAStateHistory(ctx, fa.ID, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	// 时间线是"最近的在最前"。
	if rows[0].ToState != mechops.FaStateDown || rows[2].ToState != mechops.FaStateNormal {
		t.Fatalf("顺序不对：%s %s %s", rows[0].ToState, rows[1].ToState, rows[2].ToState)
	}
}

func TestPruneFAStateHistoryIsBatchedAndKeepsRecent(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := seedFAWithID(t, repo, "FA-PRUNE-1", 0)
	now := time.Now().UTC()

	// 3 条过期（200 天前）+ 1 条新鲜。
	for i := 0; i < 3; i++ {
		if err := repo.AppendFAStateHistory(ctx, &mechops.FaStateHistory{
			FunctionalAssetID: fa.ID, ToState: mechops.FaStateNormal, OccurredAt: now.Add(-200 * 24 * time.Hour),
		}); err != nil {
			t.Fatalf("append old: %v", err)
		}
	}
	if err := repo.AppendFAStateHistory(ctx, &mechops.FaStateHistory{
		FunctionalAssetID: fa.ID, ToState: mechops.FaStateDegraded, OccurredAt: now,
	}); err != nil {
		t.Fatalf("append fresh: %v", err)
	}

	cutoff := now.Add(-mechops.FaStateHistoryRetentionDays * 24 * time.Hour)
	// 每批 2 条：第一次删 2 条，第二次删 1 条，第三次 0 条 —— 分批语义。
	if n, err := repo.PruneFAStateHistory(ctx, cutoff, 2); err != nil || n != 2 {
		t.Fatalf("第一批删了 %d 条 (err=%v), want 2", n, err)
	}
	if n, err := repo.PruneFAStateHistory(ctx, cutoff, 2); err != nil || n != 1 {
		t.Fatalf("第二批删了 %d 条 (err=%v), want 1", n, err)
	}
	if n, err := repo.PruneFAStateHistory(ctx, cutoff, 2); err != nil || n != 0 {
		t.Fatalf("第三批删了 %d 条 (err=%v), want 0", n, err)
	}

	rows, err := repo.ListFAStateHistory(ctx, fa.ID, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 || rows[0].ToState != mechops.FaStateDegraded {
		t.Fatalf("清理后剩下 %d 行（%v），want 只留最近那行", len(rows), rows)
	}
}

func TestLoadLiveStateJoinsMemberStatusAndObservation(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	parent := seedFAWithID(t, repo, "FA-PARENT", 0)
	child := &mechops.FunctionalAsset{
		FaCode: "FA-CHILD", FaType: "tunnel_lighting_segment", Pattern: mechops.FaPatternSegment,
		FaLevel: 2, ParentFaID: &parent.ID, SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1",
		Dom: "dom-a", CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone,
		MinRequired: 1, State: mechops.FaStateDegraded, Enabled: true, RedundancyRulesJSON: "{}",
	}
	if err := repo.CreateFA(ctx, child); err != nil {
		t.Fatalf("seed child: %v", err)
	}
	res := seedResource(t, repo, "CAM-LIVE", "dom-a", mechops.LifecycleInService)
	m := &mechops.FaMember{
		FaID: parent.ID, ResourceID: res.ID, MemberRole: mechops.FaMemberRedundant,
		RedundancyGroup: "fan", Weight: 1,
	}
	if err := repo.AddMember(ctx, m); err != nil {
		t.Fatalf("add member: %v", err)
	}

	observed := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	if _, err := repo.UpsertCurrent(ctx, &mechops.StatusCurrent{
		ResourceID: res.ID, Status: mechops.StatusDegraded,
		Reachability: mechops.ReachabilityReachable, Health: mechops.HealthDegraded,
		Availability: mechops.AvailabilityAvailable, Source: mechops.SourceEdgeSample,
		ObservedAt: observed, LastChangeAt: observed,
	}, 0); err != nil {
		t.Fatalf("upsert current: %v", err)
	}

	live, err := repo.LoadLiveState(ctx, parent.ID)
	if err != nil {
		t.Fatalf("load live: %v", err)
	}
	if len(live.Members) != 1 {
		t.Fatalf("members = %d, want 1", len(live.Members))
	}
	got := live.Members[0]
	if got.State != mechops.StatusDegraded {
		t.Fatalf("member state = %q, want degraded（来自 status_current）", got.State)
	}
	if !got.ObservedAt.Equal(observed) {
		t.Fatalf("observed_at = %v, want %v（unknown 超时要靠它）", got.ObservedAt, observed)
	}
	if got.RedundancyGroup != "fan" || got.Role != mechops.FaMemberRedundant {
		t.Fatalf("member = %+v, want 冗余组 fan", got)
	}
	if len(live.Children) != 1 || live.Children[0].State != mechops.FaStateDegraded {
		t.Fatalf("children = %+v, want 一个 degraded 子功能体", live.Children)
	}
}

// 没有 status_current 行的成员：State 空、ObservedAt 零值 —— 这正是"从未采到"，
// 由评估层按 unknown 处理，store 不替它编一个默认状态。
func TestLoadLiveStateWithoutCurrentRowIsEmptyNotNormal(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := seedFAWithID(t, repo, "FA-NOCUR", 0)
	res := seedResource(t, repo, "CAM-NOCUR", "dom-a", mechops.LifecycleInService)
	if err := repo.AddMember(ctx, &mechops.FaMember{
		FaID: fa.ID, ResourceID: res.ID, MemberRole: mechops.FaMemberRequired, Weight: 1,
	}); err != nil {
		t.Fatalf("add member: %v", err)
	}

	live, err := repo.LoadLiveState(ctx, fa.ID)
	if err != nil {
		t.Fatalf("load live: %v", err)
	}
	if len(live.Members) != 1 {
		t.Fatalf("members = %d, want 1", len(live.Members))
	}
	if live.Members[0].State != "" {
		t.Fatalf("state = %q, want 空串（没有采集记录就不该有状态）", live.Members[0].State)
	}
	if !live.Members[0].ObservedAt.IsZero() {
		t.Fatalf("observed_at = %v, want 零值", live.Members[0].ObservedAt)
	}
}
