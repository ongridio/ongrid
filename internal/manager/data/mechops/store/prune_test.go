package store

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestPruneHistoryHonoursLimit is the D-22 regression.
//
// GORM's Delete builder emits only DELETE/FROM/WHERE, so `.Limit()` on a
// Delete chain is silently dropped: the old implementation removed the ENTIRE
// expired backlog in one statement and returned e.g. 7000 rows for a
// limit=1000 call, which made CleanupOnce's 1000-row batching (and its 200ms
// pacing) purely decorative. With 5000+ expired rows the bug is invisible in
// the SRS scenario that happens to equal the cap, so this test deliberately
// over-fills.
func TestPruneHistoryHonoursLimit(t *testing.T) {
	t.Parallel()
	db := enabledZeroDB(t)
	repo := New(db)
	ctx := context.Background()

	now := time.Now()
	const expired, keep = 7000, 25
	rows := make([]*mechops.StatusHistory, 0, expired+keep)
	for i := 0; i < expired; i++ {
		rows = append(rows, &mechops.StatusHistory{
			ResourceID: 1, FromStatus: "unknown", ToStatus: "online",
			Reachability: "reachable", Health: "healthy", Availability: "available",
			ReasonCode: "fx", Source: "edge_sample", SampleJSON: "{}",
			ObservedAt: now.AddDate(0, 0, -10),
		})
	}
	for i := 0; i < keep; i++ {
		rows = append(rows, &mechops.StatusHistory{
			ResourceID: 1, FromStatus: "unknown", ToStatus: "online",
			Reachability: "reachable", Health: "healthy", Availability: "available",
			ReasonCode: "fx", Source: "edge_sample", SampleJSON: "{}",
			ObservedAt: now.Add(-time.Minute),
		})
	}
	if err := db.CreateInBatches(rows, 500).Error; err != nil {
		t.Fatalf("seed history: %v", err)
	}

	cutoff := now.AddDate(0, 0, -1) // the 10-day-old rows are outside retention

	// 1) One call must never exceed the cap.
	got, err := repo.PruneHistory(ctx, cutoff, 1000)
	if err != nil {
		t.Fatalf("PruneHistory: %v", err)
	}
	if got != 1000 {
		t.Fatalf("first batch deleted %d rows, want exactly 1000 (limit must reach the SQL)", got)
	}

	// 2) Batching walks the backlog down without touching in-window rows.
	batches := 1
	for {
		n, err := repo.PruneHistory(ctx, cutoff, 1000)
		if err != nil {
			t.Fatalf("PruneHistory batch %d: %v", batches+1, err)
		}
		if n == 0 {
			break
		}
		if n > 1000 {
			t.Fatalf("batch %d deleted %d rows, want <= 1000", batches+1, n)
		}
		batches++
		if batches > 20 {
			t.Fatal("prune did not converge")
		}
	}
	if batches < 7 {
		t.Fatalf("batches = %d, want >= 7 (7000 expired rows at 1000/批)", batches)
	}

	var remainingExpired, remainingKeep int64
	if err := db.Model(&mechops.StatusHistory{}).
		Where("observed_at < ?", cutoff).Count(&remainingExpired).Error; err != nil {
		t.Fatalf("count expired: %v", err)
	}
	if err := db.Model(&mechops.StatusHistory{}).
		Where("observed_at >= ?", cutoff).Count(&remainingKeep).Error; err != nil {
		t.Fatalf("count kept: %v", err)
	}
	if remainingExpired != 0 {
		t.Fatalf("expired rows remaining = %d, want 0", remainingExpired)
	}
	if remainingKeep != keep {
		t.Fatalf("in-window rows = %d, want %d (must never be pruned)", remainingKeep, keep)
	}
}

// TestPruneHistoryRejectsNonPositiveLimit pins the safety valve: a zero or
// negative limit must not degenerate into "delete everything".
func TestPruneHistoryRejectsNonPositiveLimit(t *testing.T) {
	t.Parallel()
	db := enabledZeroDB(t)
	repo := New(db)
	ctx := context.Background()

	row := &mechops.StatusHistory{
		ResourceID: 1, FromStatus: "unknown", ToStatus: "online",
		Reachability: "reachable", Health: "healthy", Availability: "available",
		ReasonCode: "fx", Source: "edge_sample", SampleJSON: "{}",
		ObservedAt: time.Now().AddDate(0, 0, -10),
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("seed history: %v", err)
	}
	for _, limit := range []int{0, -1} {
		n, err := repo.PruneHistory(ctx, time.Now().AddDate(0, 0, -1), limit)
		if err != nil {
			t.Fatalf("PruneHistory(limit=%d): %v", limit, err)
		}
		if n != 0 {
			t.Fatalf("PruneHistory(limit=%d) deleted %d rows, want 0", limit, n)
		}
	}
	var count int64
	if err := db.Model(&mechops.StatusHistory{}).Count(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("rows = %d, want 1 (non-positive limit must be a no-op)", count)
	}
}
