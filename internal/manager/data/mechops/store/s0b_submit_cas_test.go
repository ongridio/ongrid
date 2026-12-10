package store

// ---------------------------------------------------------------------------
// 验证什么：Repo.SubmitCheck 的 `AND state = 'draft'` 是不是**唯一**的锁，
// 以及它在并发下是否真的只放行一次。
//
// 为什么工程师的测试没覆盖：
//   - ledger_test.go 的 TestSubmitCheckIsSingleUse 是串行两次调用。串行能过，
//     但串行过不代表单语句 CAS 成立（一个「先 SELECT 再 UPDATE」的实现在串行
//     下行为完全一样）。本文件用 8 个 goroutine 同时打同一条 UPDATE 语句。
//   - 没有用例验证 CAS 只影响目标行：WHERE 少写一个 `id = ?` 会让一次提交把
//     所有 draft 单一起锁死，而现有用例只看单张单。
//   - 没有用例验证「提交后 accuracy 只写一次」：并发下若 CAS 失效，后写者会用
//     自己算的数字覆盖先写者，账实不符。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestSubmitCheckIsSingleUseUnderConcurrency is the concurrent form of the
// single-use lock: one UPDATE ... WHERE state='draft' per caller, so exactly one
// may affect a row.
//
// Note on -race: this machine has no gcc, so the data race detector is
// unavailable. What this test actually proves is the SQL-level guarantee (the
// predicate is evaluated by the database, not by Go), which is the property that
// matters here; a Go-level race in the caller would be invisible to it.
func TestSubmitCheckIsSingleUseUnderConcurrency(t *testing.T) {
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "CAM-RACE", "dom-a", mechops.LifecycleInService)
	check := seedLedgerCheck(t, repo, "LC-RACE", []uint64{res.ID})

	const n = 8
	var wins, conflicts int32
	var unexpected atomic.Value
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			now := check.CreatedAt
			acc := float64(i) // 每个 goroutine 算出的数字都不同
			victim := &mechops.LedgerCheck{ID: check.ID, SubmittedAt: &now, Accuracy: &acc}
			<-start
			err := repo.SubmitCheck(ctx, victim)
			switch {
			case err == nil:
				atomic.AddInt32(&wins, 1)
			case errors.Is(err, errs.ErrConflict):
				atomic.AddInt32(&conflicts, 1)
			default:
				unexpected.Store(err.Error())
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if v := unexpected.Load(); v != nil {
		t.Fatalf("并发提交出现非 409 的失败：%v（SQLite 锁竞争需在用例里排除，不能与业务冲突混淆）", v)
	}
	if got := atomic.LoadInt32(&wins); got != 1 {
		t.Fatalf("%d 个并发提交里 %d 个成功，want 1", n, got)
	}
	if got := atomic.LoadInt32(&conflicts); got != n-1 {
		t.Fatalf("冲突数 = %d, want %d", got, n-1)
	}
	stored, err := repo.GetCheck(ctx, check.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if stored.State != mechops.LedgerCheckSubmitted {
		t.Fatalf("state = %q, want submitted", stored.State)
	}
	if stored.Accuracy == nil {
		t.Fatal("accuracy 没有落库")
	}
}

// TestSubmitCheckOnlyLocksTheTargetRow guards the `id = ?` half of the WHERE
// clause: one submit must not lock every other draft check in the deployment.
func TestSubmitCheckOnlyLocksTheTargetRow(t *testing.T) {
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	r1 := seedResource(t, repo, "CAM-A", "dom-a", mechops.LifecycleInService)
	r2 := seedResource(t, repo, "CAM-B", "dom-a", mechops.LifecycleInService)
	target := seedLedgerCheck(t, repo, "LC-TARGET", []uint64{r1.ID})
	bystander := seedLedgerCheck(t, repo, "LC-BYS", []uint64{r2.ID})

	now := target.CreatedAt
	acc := 100.0
	target.SubmittedAt = &now
	target.Accuracy = &acc
	if err := repo.SubmitCheck(ctx, target); err != nil {
		t.Fatalf("submit target: %v", err)
	}
	other, err := repo.GetCheck(ctx, bystander.ID)
	if err != nil {
		t.Fatalf("get bystander: %v", err)
	}
	if other.State != mechops.LedgerCheckDraft {
		t.Fatalf("旁路抽检单被一起锁了：state = %q, want draft", other.State)
	}
	if other.Accuracy != nil {
		t.Fatalf("旁路抽检单被写入了 accuracy = %v", *other.Accuracy)
	}
}

// TestUpdateItemIsNotGuardedByTheCheckState documents the current layering: the
// DB write of an item does not carry the check's state in its predicate, so
// "提交后不可改" is a biz-layer rule only. Any future code path that calls
// UpdateItem directly (a worker, a bulk import) bypasses the lock silently.
//
// The test asserts today's behaviour so the gap is visible and a future
// hardening (adding a state join / predicate) is a deliberate change, not an
// accident.
func TestUpdateItemIsNotGuardedByTheCheckState(t *testing.T) {
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "CAM-UB", "dom-a", mechops.LifecycleInService)
	check := seedLedgerCheck(t, repo, "LC-UB", []uint64{res.ID})
	now := check.CreatedAt
	acc := 100.0
	check.SubmittedAt = &now
	check.Accuracy = &acc
	if err := repo.SubmitCheck(ctx, check); err != nil {
		t.Fatalf("submit: %v", err)
	}
	items, err := repo.ListItems(ctx, check.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	items[0].Result = mechops.LedgerItemWrong
	items[0].ErrorType = mechops.LedgerErrorMissing
	if err := repo.UpdateItem(ctx, items[0]); err != nil {
		t.Fatalf("store 层直接改已提交明细被拒（这是收紧，需同步更新本用例与其注释）：%v", err)
	}
	after, err := repo.ListItems(ctx, check.ID)
	if err != nil {
		t.Fatalf("list after: %v", err)
	}
	if after[0].Result != mechops.LedgerItemWrong {
		t.Fatalf("item result = %q, want wrong（本用例断言的是「store 层不设防」这一现状）", after[0].Result)
	}
	// The stored accuracy now disagrees with the items: this is exactly the
	// "账实不符" the biz-layer lock prevents. Recorded here so the risk is
	// explicit rather than theoretical.
	counts, err := repo.CountItemsByResult(ctx, check.ID)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if counts[mechops.LedgerItemWrong] != 1 {
		t.Fatalf("counts = %+v, want one wrong item", counts)
	}
}
