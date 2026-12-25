package store

import (
	"context"
	"errors"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func seedLedgerCheck(t *testing.T, repo *Repo, code string, resources []uint64) *mechops.LedgerCheck {
	t.Helper()
	check := &mechops.LedgerCheck{
		CheckCode: code, Period: "2026-Q1", RandomSeed: 42,
		StratumJSON: `{"camera|SEC-1":2}`, State: mechops.LedgerCheckDraft,
	}
	items := make([]*mechops.LedgerCheckItem, 0, len(resources))
	for _, id := range resources {
		items = append(items, &mechops.LedgerCheckItem{
			ResourceID: id, Stratum: "camera|SEC-1", Result: mechops.LedgerItemPending,
		})
	}
	if err := repo.CreateCheck(context.Background(), check, items); err != nil {
		t.Fatalf("create check: %v", err)
	}
	return check
}

// TestSamplingCandidatesExcludesRetiredAndForeign protects the two filters that
// decide the sampling universe: a retired asset must never be sampled (it is no
// longer on the ledger), and a foreign domain must stay invisible.
func TestSamplingCandidatesExcludesRetiredAndForeign(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	live := seedResource(t, repo, "CAM-LIVE", "dom-a", mechops.LifecycleInService)
	gone := seedResource(t, repo, "CAM-RETIRED", "dom-a", mechops.LifecycleRetired)
	foreign := seedResource(t, repo, "CAM-FOREIGN", "dom-b", mechops.LifecycleInService)

	all, err := repo.SamplingCandidates(ctx, nil)
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("unfiltered candidates = %d, want 2 (retired excluded)", len(all))
	}
	for _, c := range all {
		if c.ResourceID == gone.ID {
			t.Fatal("a retired asset entered the sampling universe")
		}
	}
	scoped, err := repo.SamplingCandidates(ctx, []string{"dom-a"})
	if err != nil {
		t.Fatalf("scoped candidates: %v", err)
	}
	if len(scoped) != 1 || scoped[0].ResourceID != live.ID {
		t.Fatalf("dom-a candidates = %+v, want only %s", scoped, live.ResourceCode)
	}
	for _, c := range scoped {
		if c.ResourceID == foreign.ID {
			t.Fatal("a foreign-domain asset entered the sampling universe")
		}
	}
}

// TestCreateCheckWritesItemsInOneTransaction covers the invariant that a check
// is never stored without its items (an empty denominator would read as 0%).
func TestCreateCheckWritesItemsInOneTransaction(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	r1 := seedResource(t, repo, "CAM-1", "dom-a", mechops.LifecycleInService)
	r2 := seedResource(t, repo, "CAM-2", "dom-a", mechops.LifecycleInService)

	check := seedLedgerCheck(t, repo, "LC-1", []uint64{r1.ID, r2.ID})
	items, err := repo.ListItems(ctx, check.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	for _, it := range items {
		if it.CheckID != check.ID {
			t.Fatalf("item %d has check_id %d, want %d", it.ID, it.CheckID, check.ID)
		}
		if it.Result != mechops.LedgerItemPending {
			t.Fatalf("item %d result = %q, want pending", it.ID, it.Result)
		}
	}
}

// TestSubmitCheckIsSingleUse is the DB half of "提交后不可改": the UPDATE is
// guarded by state='draft', so the second submit changes zero rows and the
// caller turns that into 409 instead of overwriting the stored accuracy.
func TestSubmitCheckIsSingleUse(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	r1 := seedResource(t, repo, "CAM-S", "dom-a", mechops.LifecycleInService)
	check := seedLedgerCheck(t, repo, "LC-SUBMIT", []uint64{r1.ID})

	now := time.Now().UTC()
	acc := 100.0
	check.SubmittedAt = &now
	check.Accuracy = &acc
	if err := repo.SubmitCheck(ctx, check); err != nil {
		t.Fatalf("first submit: %v", err)
	}
	second := &mechops.LedgerCheck{ID: check.ID, SubmittedAt: &now, Accuracy: &acc}
	if err := repo.SubmitCheck(ctx, second); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("second submit err = %v, want conflict", err)
	}
	stored, err := repo.GetCheck(ctx, check.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if stored.State != mechops.LedgerCheckSubmitted {
		t.Fatalf("state = %q, want submitted", stored.State)
	}
	if stored.Accuracy == nil || *stored.Accuracy != 100 {
		t.Fatalf("stored accuracy = %v, want 100", stored.Accuracy)
	}
}

// TestCountItemsByResultIgnoresNothingAndCountsPending makes the accuracy
// denominator auditable: pending must be visible in the map so the use case can
// report it separately (未判定不入分母 是口径，不是"看不见").
func TestCountItemsByResultIgnoresNothingAndCountsPending(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	ids := make([]uint64, 0, 4)
	for _, code := range []string{"CAM-A", "CAM-B", "CAM-C", "CAM-D"} {
		ids = append(ids, seedResource(t, repo, code, "dom-a", mechops.LifecycleInService).ID)
	}
	check := seedLedgerCheck(t, repo, "LC-ACC", ids)
	items, err := repo.ListItems(ctx, check.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	wants := []string{
		mechops.LedgerItemCorrect, mechops.LedgerItemCorrect,
		mechops.LedgerItemWrong, mechops.LedgerItemPending,
	}
	for i, it := range items {
		it.Result = wants[i]
		if it.Result == mechops.LedgerItemWrong {
			it.ErrorType = mechops.LedgerErrorFieldWrong
		}
		if err := repo.UpdateItem(ctx, it); err != nil {
			t.Fatalf("update item %d: %v", i, err)
		}
	}
	counts, err := repo.CountItemsByResult(ctx, check.ID)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if counts[mechops.LedgerItemCorrect] != 2 || counts[mechops.LedgerItemWrong] != 1 || counts[mechops.LedgerItemPending] != 1 {
		t.Fatalf("counts = %+v, want correct=2 wrong=1 pending=1", counts)
	}
}

// TestListChecksFiltersByDomainThroughItems covers the fail-closed domain
// filter: a check whose items are all foreign is invisible to this caller.
func TestListChecksFiltersByDomainThroughItems(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	mine := seedResource(t, repo, "CAM-MINE", "dom-a", mechops.LifecycleInService)
	theirs := seedResource(t, repo, "CAM-THEIRS", "dom-b", mechops.LifecycleInService)
	seedLedgerCheck(t, repo, "LC-MINE", []uint64{mine.ID})
	seedLedgerCheck(t, repo, "LC-THEIRS", []uint64{theirs.ID})

	rows, total, err := repo.ListChecks(ctx, biz.Page{Page: 1, PageSize: 20}, "", "", []string{"dom-a"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].CheckCode != "LC-MINE" {
		t.Fatalf("domain filter returned %d/%d rows: %+v", len(rows), total, rows)
	}
}
