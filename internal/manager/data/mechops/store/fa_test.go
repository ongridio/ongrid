package store

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func seedFA(t *testing.T, repo *Repo, code, pattern, dom string) *mechops.FunctionalAsset {
	t.Helper()
	fa := &mechops.FunctionalAsset{
		FaCode: code, FaType: "tunnel", Pattern: pattern, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: dom,
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, MinRequired: 1,
		State: mechops.FaStateUnknown, Enabled: true,
	}
	if err := repo.CreateFA(context.Background(), fa); err != nil {
		t.Fatalf("seed fa %s: %v", code, err)
	}
	return fa
}

func seedResource(t *testing.T, repo *Repo, code, dom, lifecycle string) *mechops.Resource {
	t.Helper()
	r := &mechops.Resource{
		ResourceCode: code, Name: code, ResourceType: "camera",
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: dom,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if lifecycle != "" {
		r.LifecycleState = lifecycle
	}
	if err := repo.CreateResource(context.Background(), r); err != nil {
		t.Fatalf("seed resource %s: %v", code, err)
	}
	return r
}

// TestFAMemberUniquenessIsADatabaseInvariant covers FR-104's "同一 FA 内
// resource_id 不重复": the use case pre-checks it, uk_fa_member guarantees it.
func TestFAMemberUniquenessIsADatabaseInvariant(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := seedFA(t, repo, "FA-LANE-1", mechops.FaPatternChannel, "dom-a")
	res := seedResource(t, repo, "CAM-1", "dom-a", "")

	first := &mechops.FaMember{FaID: fa.ID, ResourceID: res.ID, MemberRole: mechops.FaMemberRequired, Weight: 1}
	if err := repo.AddMember(ctx, first); err != nil {
		t.Fatalf("add member: %v", err)
	}
	dup := &mechops.FaMember{FaID: fa.ID, ResourceID: res.ID, MemberRole: mechops.FaMemberOptional, Weight: 1}
	if err := repo.AddMember(ctx, dup); err == nil {
		t.Fatal("duplicate (fa_id, resource_id) was accepted")
	}
	count, err := repo.CountMembers(ctx, fa.ID)
	if err != nil || count != 1 {
		t.Fatalf("CountMembers = %d, %v; want 1", count, err)
	}
}

// TestDeleteFACascadesMembers makes sure a deleted FA leaves no orphan member
// rows behind (they would keep a resource "member of" something unreachable).
func TestDeleteFACascadesMembers(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := seedFA(t, repo, "FA-SEG-1", mechops.FaPatternSegment, "dom-a")
	res := seedResource(t, repo, "CAM-2", "dom-a", "")
	if err := repo.AddMember(ctx, &mechops.FaMember{FaID: fa.ID, ResourceID: res.ID, MemberRole: mechops.FaMemberRequired, Weight: 1}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	if err := repo.DeleteFA(ctx, fa.ID); err != nil {
		t.Fatalf("delete fa: %v", err)
	}
	members, err := repo.ListMembers(ctx, fa.ID)
	if err != nil {
		t.Fatalf("list members: %v", err)
	}
	if len(members) != 0 {
		t.Fatalf("members after delete = %d, want 0", len(members))
	}
	ids, err := repo.FAsOfResource(ctx, res.ID)
	if err != nil {
		t.Fatalf("fas of resource: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("FAsOfResource after delete = %v, want empty", ids)
	}
}

// TestCountChildFAs covers the delete guard: a FA that still holds child FAs
// must be reported, so the use case can refuse with 409.
func TestCountChildFAs(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	parent := seedFA(t, repo, "FA-TUNNEL", mechops.FaPatternNode, "dom-a")
	children := 0
	for i := 0; i < 2; i++ {
		child := seedFA(t, repo, "FA-TUNNEL-SEG-"+string(rune('A'+i)), mechops.FaPatternSegment, "dom-a")
		child.ParentFaID = &parent.ID
		child.FaLevel = 2
		if err := repo.UpdateFA(ctx, child); err != nil {
			t.Fatalf("attach child: %v", err)
		}
		children++
	}
	got, err := repo.CountChildFAs(ctx, parent.ID)
	if err != nil {
		t.Fatalf("count children: %v", err)
	}
	if int(got) != children {
		t.Fatalf("CountChildFAs = %d, want %d", got, children)
	}
}

// TestListFAsFilters covers GET /fa's whitelisted filters, including the
// resolved site-id list the use case hands over.
func TestListFAsFilters(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	seedFA(t, repo, "FA-1", mechops.FaPatternChannel, "dom-a")
	seedFA(t, repo, "FA-2", mechops.FaPatternNode, "dom-b")

	rows, total, err := repo.ListFAs(context.Background(), biz.FaQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Domains: []string{"dom-a"},
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].FaCode != "FA-1" {
		t.Fatalf("dom filter returned %d/%d: %+v", len(rows), total, rows)
	}
	rows, total, err = repo.ListFAs(context.Background(), biz.FaQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Pattern: mechops.FaPatternNode,
	})
	if err != nil {
		t.Fatalf("list by pattern: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].FaCode != "FA-2" {
		t.Fatalf("pattern filter returned %d/%d: %+v", len(rows), total, rows)
	}
}

// TestAvailabilityExcludesRetiredResources is FR-102's "retired 不进可用率分母".
//
// The case is built to DISCRIMINATE: two retired assets are DOWN, one in-service
// asset is down, one in-service asset is up. With the `lifecycle_state <>
// 'retired'` clause the denominator is 2 (1 up + 1 down) → 50%; without it the
// denominator is 4 (1 up + 3 down) → 25%. An earlier version of this test had
// every asset online, so the numerator and denominator moved together and the
// assertion held even with the clause deleted (QA S0-R2).
func TestAvailabilityExcludesRetiredResources(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	type seed struct {
		code      string
		lifecycle string
		status    string
	}
	seeds := []seed{
		{"CAM-RET-1", mechops.LifecycleRetired, mechops.StatusOffline},
		{"CAM-RET-2", mechops.LifecycleRetired, mechops.StatusOffline},
		{"CAM-LIVE-DOWN", mechops.LifecycleInService, mechops.StatusOffline},
		{"CAM-LIVE-UP", mechops.LifecycleInService, mechops.StatusOnline},
	}
	now := time.Now().UTC()
	for _, s := range seeds {
		r := seedResource(t, repo, s.code, "dom-a", s.lifecycle)
		h := &mechops.StatusHistory{
			ResourceID: r.ID, ToStatus: s.status,
			Reachability: mechops.ReachabilityReachable, Health: mechops.HealthHealthy,
			Availability: mechops.AvailabilityAvailable, Source: mechops.SourceEdgeSample,
			SampleJSON: "{}", ObservedAt: now,
		}
		if err := db.Create(h).Error; err != nil {
			t.Fatalf("seed history for %s: %v", s.code, err)
		}
	}
	points, err := repo.Availability(ctx, biz.AvailabilityQuery{
		// Granularity 刻意留空：这条用例验证的是**分母口径**（retired 不进分母），
		// 不验证分桶。ISSUE-03 修好之前 "day" 是被静默忽略的，所以写不写都一样；
		// 修好之后 day 会真分桶，MTBF/MTTR 的时长基准从「整窗」变成「一天」，
		// 下面按整窗复算的断言就不再成立 —— 那是另一件事，由
		// availability_bucket_test.go 覆盖，不该混在这里。
		From: now.Add(-time.Hour), To: now.Add(time.Hour), GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("points = %d, want 1", len(points))
	}
	// 1 up / (1 up + 1 down) = 50.00%. If retired rows leaked into the
	// denominator the number would be 25.00%.
	if points[0].AvailabilityPct != 50 {
		t.Fatalf("availability = %.2f, want 50.00 (the 2 retired assets must stay out of the denominator)",
			points[0].AvailabilityPct)
	}
	// MTTR is derived from down_cnt, which must also be 1 (not 3):
	// window is 2h, so 120 min / 1 = 120.00; leaking the retired rows would
	// give 120/3 = 40.00.
	windowMinutes := now.Add(time.Hour).Sub(now.Add(-time.Hour)).Minutes()
	wantMTTR := round2(windowMinutes / 1)
	if points[0].MTTRMinutes != wantMTTR {
		t.Fatalf("MTTR = %.2f, want %.2f (down_cnt must count only the in-service outage)",
			points[0].MTTRMinutes, wantMTTR)
	}
}

// TestLifecycleDefaultsToInService asserts the rolling-release safety of the
// new column: a resource inserted the way the pre-S0 code inserted it (no
// lifecycle_state) reads back as in_service, not as an empty string.
func TestLifecycleDefaultsToInService(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResource(t, repo, "CAM-DEFAULT", "dom-a", "")
	got, err := repo.GetResource(context.Background(), res.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.LifecycleState != mechops.LifecycleInService {
		t.Fatalf("lifecycle_state = %q, want %q", got.LifecycleState, mechops.LifecycleInService)
	}
	if err := repo.SetLifecycleState(context.Background(), res.ID, mechops.LifecycleMaintenance); err != nil {
		t.Fatalf("set lifecycle: %v", err)
	}
	got, _ = repo.GetResource(context.Background(), res.ID)
	if got.LifecycleState != mechops.LifecycleMaintenance {
		t.Fatalf("lifecycle_state = %q, want maintenance", got.LifecycleState)
	}
}

// TestAssetChangeListCoversBothSides covers "旧设备历史可查": the history of a
// replaced asset must be visible from the old side and from the new side.
func TestAssetChangeListCoversBothSides(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	oldRes := seedResource(t, repo, "CAM-OLD", "dom-a", mechops.LifecycleInService)
	newRes := seedResource(t, repo, "CAM-NEW", "dom-a", mechops.LifecycleInService)
	change := &mechops.AssetChange{
		ChangeCode: "AC-TEST-1", ChangeType: mechops.AssetChangeReplace,
		OldResourceID: &oldRes.ID, NewResourceID: &newRes.ID,
		VerificationState: mechops.AssetVerifyPending, VerificationJSON: "{}",
		OccurredAt: time.Now().UTC(),
	}
	if err := repo.CreateAssetChange(ctx, change); err != nil {
		t.Fatalf("create change: %v", err)
	}
	for _, id := range []uint64{oldRes.ID, newRes.ID} {
		rows, total, err := repo.ListAssetChanges(ctx, biz.Page{Page: 1, PageSize: 20}, id, "")
		if err != nil {
			t.Fatalf("list changes for %d: %v", id, err)
		}
		if total != 1 || len(rows) != 1 {
			t.Fatalf("changes for resource %d = %d/%d, want 1", id, len(rows), total)
		}
	}
	// Verification outcome is the only mutable part of the row.
	change.VerificationState = mechops.AssetVerifyPassed
	change.VerificationJSON = `{"verdict":"passed"}`
	if err := repo.UpdateAssetChange(ctx, change); err != nil {
		t.Fatalf("update change: %v", err)
	}
	rows, _, _ := repo.ListAssetChanges(ctx, biz.Page{Page: 1, PageSize: 20}, oldRes.ID, "")
	if rows[0].VerificationState != mechops.AssetVerifyPassed {
		t.Fatalf("verification state = %q, want passed", rows[0].VerificationState)
	}
}
