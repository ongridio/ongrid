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
	t.Parallel()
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
	t.Parallel()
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

// TestUpdateItemIsGuardedByTheCheckState 记录「store 层到底防不防」。
//
// 本用例原本叫 TestUpdateItemIsNotGuardedByTheCheckState，断言的是**旧现状**：
// 明细的 UPDATE 不带所属单据的状态谓词，"提交后不可改"只是 biz 层的规矩，任何
// 绕开 biz 的调用方（worker / 批量导入 / 修复脚本）都能悄悄改掉已提交单据的
// 明细，于是 accuracy 与明细对不上。
//
// ISSUE-06（S1 P 批）把谓词下沉进了 UPDATE 本身：
//
//	... AND check_id IN (SELECT id FROM mechops_ledger_checks WHERE state='draft')
//
// 结论因此从「不防」翻成「防」，用例保留同样的意图（这是分层边界的记录点），
// 只翻转断言。
func TestUpdateItemIsGuardedByTheCheckState(t *testing.T) {
	t.Parallel()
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
	// 关键断言：绕过 biz 直接写已提交单据的明细，必须被数据库层拒绝，而且
	// 错误必须能映射成 409（errs.ErrConflict）—— 与 biz 层的 conflict 同一语义。
	if err := repo.UpdateItem(ctx, items[0]); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("store 层直接改已提交明细应返回 conflict，得到：%v", err)
	}
	after, err := repo.ListItems(ctx, check.ID)
	if err != nil {
		t.Fatalf("list after: %v", err)
	}
	if after[0].Result != mechops.LedgerItemPending {
		t.Fatalf("item result = %q, want pending（已提交单据的明细一行都不该被改）", after[0].Result)
	}
	// accuracy 与明细仍然一致：这正是把谓词下沉到 store 层要保住的东西。
	counts, err := repo.CountItemsByResult(ctx, check.ID)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if counts[mechops.LedgerItemWrong] != 0 {
		t.Fatalf("counts = %+v, want no wrong item（被拒的写入不该落库）", counts)
	}
}
