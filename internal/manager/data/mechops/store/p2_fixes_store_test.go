package store

import (
	"context"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// P2-7 / FR-405: store-level review-rate aggregation over the same scope and
// filters as ListOrders.
func TestOrderReviewRateAggregatesLikeReviewState(t *testing.T) {
	db := reviewOrderDB(t)
	now := time.Now()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	reviewedAt := now.Add(-30 * time.Minute)

	seedReviewOrder(t, db, "NO-REVIEWED", mechops.OrderClosed, &past, &past, &reviewedAt)
	seedReviewOrder(t, db, "NO-OVERDUE", mechops.OrderClosed, &past, &past, nil)
	seedReviewOrder(t, db, "NO-PENDING", mechops.OrderClosed, &past, &future, nil)
	seedReviewOrder(t, db, "NO-PROCESSING", mechops.OrderProcessing, nil, nil, nil)
	// A different domain must be excluded by the domain filter.
	other := seedReviewOrder(t, db, "NO-OTHER-DOM", mechops.OrderClosed, &past, &past, nil)
	if err := db.Model(&mechops.WorkOrder{}).Where("id = ?", other.ID).Update("dom", "dom-b").Error; err != nil {
		t.Fatalf("update dom: %v", err)
	}

	repo := New(db)
	counts, err := repo.OrderReviewRate(context.Background(), biz.ListOrdersQuery{Domains: []string{"dom-a"}}, now)
	if err != nil {
		t.Fatalf("OrderReviewRate: %v", err)
	}
	if counts.Total != 4 || counts.Reviewed != 1 || counts.OverdueUnreviewed != 1 || counts.PendingReview != 1 || counts.NotClosed != 1 {
		t.Fatalf("counts = %+v, want total=4 reviewed=1 overdue=1 pending=1 not_closed=1", counts)
	}
	// Domain filter pushed down.
	countsB, err := repo.OrderReviewRate(context.Background(), biz.ListOrdersQuery{Domains: []string{"dom-b"}}, now)
	if err != nil {
		t.Fatalf("OrderReviewRate dom-b: %v", err)
	}
	if countsB.Total != 1 || countsB.OverdueUnreviewed != 1 {
		t.Fatalf("dom-b counts = %+v, want total=1 overdue=1", countsB)
	}
}

// P2-3: seeded alert levels define a non-empty notify channel policy without
// hard-coded channel IDs ("*" resolves at runtime).
func TestSeededAlertLevelsDefineNotifyChannels(t *testing.T) {
	db := newIsolatedDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("migrate with seeds: %v", err)
	}
	var levels []*mechops.AlertLevel
	if err := db.Order("priority asc").Find(&levels).Error; err != nil {
		t.Fatalf("list alert levels: %v", err)
	}
	if len(levels) != 4 {
		t.Fatalf("seeded levels = %d, want 4", len(levels))
	}
	for _, l := range levels {
		all, ids := biz.ParseLevelNotifyChannels(l.NotifyChannelsJSON)
		if !all || len(ids) != 0 {
			t.Errorf("level %s notify_channels_json = %q, want wildcard selector (resolved at runtime)", l.LevelCode, l.NotifyChannelsJSON)
		}
	}
	// Existing rows that still carry [] are backfilled to the wildcard; an
	// explicit channel list is preserved.
	if err := db.Model(&mechops.AlertLevel{}).Where("level_code = ?", "P1").Update("notify_channels_json", "[]").Error; err != nil {
		t.Fatalf("reset P1: %v", err)
	}
	if err := db.Model(&mechops.AlertLevel{}).Where("level_code = ?", "P2").Update("notify_channels_json", "[7]").Error; err != nil {
		t.Fatalf("custom P2: %v", err)
	}
	if err := seedAlertLevels(db); err != nil {
		t.Fatalf("re-seed levels: %v", err)
	}
	var p1, p2 mechops.AlertLevel
	db.Where("level_code = ?", "P1").First(&p1)
	db.Where("level_code = ?", "P2").First(&p2)
	if p1.NotifyChannelsJSON != NotifyChannelsAll {
		t.Fatalf("legacy [] not backfilled: %q", p1.NotifyChannelsJSON)
	}
	if p2.NotifyChannelsJSON != "[7]" {
		t.Fatalf("custom list overwritten: %q", p2.NotifyChannelsJSON)
	}
}

// P2-4: disabling keeps the row + generation; MarkDispatched skips disabled.
func TestTargetDisableKeepsGenerationAndSkipsDispatchStamp(t *testing.T) {
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	rid := uint64(42)
	tgt := &mechops.CollectTarget{
		ProfileID: 1, ResourceID: &rid, EdgeID: 1, TargetKey: "k-1",
		Endpoint: "10.0.0.1", SpecOverrideJSON: "{}", Enabled: true, State: "stopped",
	}
	if err := repo.CreateTarget(ctx, tgt); err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}
	if err := repo.MarkDispatched(ctx, 1, 5); err != nil {
		t.Fatalf("MarkDispatched: %v", err)
	}
	if err := repo.UpdateTargetEnabled(ctx, tgt.ID, false); err != nil {
		t.Fatalf("UpdateTargetEnabled: %v", err)
	}
	got, err := repo.GetTarget(ctx, tgt.ID)
	if err != nil {
		t.Fatalf("GetTarget: %v", err)
	}
	if got.Enabled || got.State != "stopped" {
		t.Fatalf("disabled target = enabled:%v state:%s", got.Enabled, got.State)
	}
	if got.Generation != 5 {
		t.Fatalf("generation = %d, want 5 (preserved on disable)", got.Generation)
	}
	if err := repo.MarkDispatched(ctx, 1, 6); err != nil {
		t.Fatalf("MarkDispatched 2: %v", err)
	}
	got, _ = repo.GetTarget(ctx, tgt.ID)
	if got.Generation != 5 {
		t.Fatalf("disabled target generation = %d, want 5 (skipped by dispatch stamp)", got.Generation)
	}
	if _, err := repo.GetTarget(ctx, tgt.ID); err != nil {
		t.Fatalf("disabled target row was removed: %v", err)
	}
	targets, err := repo.TargetsByResource(ctx, rid)
	if err != nil || len(targets) != 1 {
		t.Fatalf("TargetsByResource = %v, %v; want 1 row", targets, err)
	}
}

// P2-1: pool-saturation signal maps to a compilable P3 rule template.
func TestCollectPoolSaturatedSeedRuleCompiles(t *testing.T) {
	var found *mechops.RuleTemplate
	for i := range seedRules {
		if seedRules[i].code != "collect_pool_saturated" {
			continue
		}
		r := seedRules[i]
		if r.level != "P3" {
			t.Fatalf("level = %q, want P3", r.level)
		}
		if !strings.Contains(r.expr, "mechops_collect_pool_saturated") {
			t.Fatalf("expr = %q, does not reference the saturation metric", r.expr)
		}
		tpl := mechops.RuleTemplate{
			TemplateCode: r.code, NameZh: r.zh, ResourceType: r.rt, LevelCode: r.level,
			MetricName: r.metric, ExprTemplate: r.expr, DebounceSeconds: r.debounce,
			ScopeType: "global", JoinMode: "all",
		}
		compiled, err := biz.Compile(tpl)
		if err != nil {
			t.Fatalf("collect_pool_saturated template does not compile: %v", err)
		}
		if compiled.RuleKey != "mechops_collect_pool_saturated" {
			t.Fatalf("rule_key = %q", compiled.RuleKey)
		}
		found = &tpl
	}
	if found == nil {
		t.Fatal("collect_pool_saturated seed rule missing")
	}
}
