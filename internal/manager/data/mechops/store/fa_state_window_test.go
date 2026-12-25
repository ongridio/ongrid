package store

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// T-14 / FR-105 —— 窗口取数（ListFAStateHistoryWindow）
//
// SA 计算最容易错的地方是"窗口开头那一段的状态从哪来"。流水只在状态变化时
// 写一行，所以 (from, to] 区间里根本没有 from 时刻的状态。少带前面那一条，
// 整段开头会被当成 unknown —— SA 偏低，而且偏多少取决于窗口怎么切，
// 这种错在报表上看起来像"这个月质量下降了"。
// ---------------------------------------------------------------------------

func TestListFAStateHistoryWindowIncludesLeadingRow(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := seedFAWithID(t, repo, "FA-WIN-1", 0)

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rows := []*mechops.FaStateHistory{
		// 窗口之前：它是窗口起点那一刻的真实状态。
		{FunctionalAssetID: fa.ID, ToState: mechops.FaStateDown, OccurredAt: base},
		// 窗口之内。
		{FunctionalAssetID: fa.ID, FromState: mechops.FaStateDown, ToState: mechops.FaStateNormal, OccurredAt: base.Add(10 * time.Hour)},
		// 窗口之后：不能夹带回来，否则会把 to 之后的状态算进这个窗口。
		{FunctionalAssetID: fa.ID, ToState: mechops.FaStateDown, OccurredAt: base.Add(30 * time.Hour)},
	}
	for _, r := range rows {
		if err := repo.AppendFAStateHistory(ctx, r); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	got, err := repo.ListFAStateHistoryWindow(ctx, fa.ID, base.Add(5*time.Hour), base.Add(20*time.Hour))
	if err != nil {
		t.Fatalf("window: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2 (leading row + the one inside the window)", len(got))
	}
	if got[0].ToState != mechops.FaStateDown {
		t.Fatalf("leading row state = %q, want down", got[0].ToState)
	}
	if !got[1].OccurredAt.Equal(base.Add(10 * time.Hour)) {
		t.Fatalf("second row at %v, want +10h", got[1].OccurredAt)
	}
}

// 没有任何流水的功能体（刚建模、还没跑过评估）：返回空切片，不是错误。
// 上层据此算出的 SA 是 0%（整窗 unknown），这是有意的保守值。
func TestListFAStateHistoryWindowEmptyIsNotAnError(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	fa := seedFAWithID(t, repo, "FA-WIN-EMPTY", 0)

	now := time.Now()
	got, err := repo.ListFAStateHistoryWindow(context.Background(), fa.ID, now.Add(-24*time.Hour), now)
	if err != nil {
		t.Fatalf("window on empty history: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("rows = %d, want 0", len(got))
	}
}
