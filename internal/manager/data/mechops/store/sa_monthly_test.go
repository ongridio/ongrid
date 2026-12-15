package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestSAMonthlyClosingRoundTripAndUnique(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	if _, err := repo.GetSAMonthlyClosing(ctx, "2026-12", "all"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("missing row err = %v, want errs.ErrNotFound", err)
	}

	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)
	to := time.Date(2027, 1, 1, 0, 0, 0, 0, time.Local)
	row := &mechops.SAMonthlyClosing{
		Month:      "2026-12",
		ScopeKey:   "all",
		WindowFrom: from,
		WindowTo:   to,
		Payload:    `{"items":[],"ranking":[],"total":0}`,
		ClosedBy:   "ops",
		ClosedAt:   time.Now().Truncate(time.Second),
	}
	if err := repo.CreateSAMonthlyClosing(ctx, row); err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.ID == 0 {
		t.Fatal("CreateSAMonthlyClosing did not fill ID")
	}

	got, err := repo.GetSAMonthlyClosing(ctx, "2026-12", "all")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ID != row.ID || got.Month != "2026-12" || got.ScopeKey != "all" ||
		got.Payload != row.Payload || got.ClosedBy != "ops" {
		t.Fatalf("round trip mismatch: got %+v want %+v", got, row)
	}
	if !got.WindowFrom.Equal(from) || !got.WindowTo.Equal(to) {
		t.Fatalf("window = %v..%v, want %v..%v", got.WindowFrom, got.WindowTo, from, to)
	}

	// 同一 (month, scope_key) 第二次插入 → 唯一键冲突（映射为 ErrConflict）。
	dup := &mechops.SAMonthlyClosing{
		Month: "2026-12", ScopeKey: "all", WindowFrom: from, WindowTo: to,
		Payload: `{}`, ClosedBy: "other", ClosedAt: time.Now(),
	}
	if err := repo.CreateSAMonthlyClosing(ctx, dup); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("duplicate create err = %v, want errs.ErrConflict", err)
	}
	// 不同 scope_key 不冲突。
	other := &mechops.SAMonthlyClosing{
		Month: "2026-12", ScopeKey: "dom:2", WindowFrom: from, WindowTo: to,
		Payload: `{"scope":"dom:2"}`, ClosedBy: "u2", ClosedAt: time.Now(),
	}
	if err := repo.CreateSAMonthlyClosing(ctx, other); err != nil {
		t.Fatalf("other scope create: %v", err)
	}
	// 按 scope_key 点查不会命中别人的行。
	if _, err := repo.GetSAMonthlyClosing(ctx, "2026-12", "dom:3"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-scope get err = %v, want errs.ErrNotFound", err)
	}
}
