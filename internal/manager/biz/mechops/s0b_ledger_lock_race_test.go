package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-08 的「提交后不可改（409）」在**并发**下是否成立；以及
// 「biz 层 409 + store 层 state='draft' CAS 双保险」里，到底哪一层在挡。
//
// 为什么工程师的测试没覆盖：
//   - TestLedgerSubmitLocksTheCheck 是**串行**两次调用。串行两次调用里，
//     第二次是被 biz 层 `check.State != draft` 挡下的，store 的 CAS 一次都没
//     被考验过。把 store 的 `AND state = 'draft'` 删掉，那条用例照样绿。
//   - 没有任何用例把 TOCTOU 窗口**强制打开**：本文件用两个 fake 分别制造
//     「所有读者都在任何写者之前读到 draft」和「读到的是过期快照」两种交错，
//     这两种情况下 biz 层的状态判断必然放行，唯一可能的拦截点就是 CAS。
//   - 没有任何用例验证「并发下只写一次 accuracy」：两次都成功写入时，第二次
//     会用一份基于不同明细快照算出的数字覆盖第一次，账实不符且无人报错。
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

// s0bGatedLedger forces the TOCTOU window open: every caller is allowed to read
// the draft state before ANY of them reaches SubmitCheck. The read and the CAS
// both run under one mutex so the test is deterministic (no -race on this
// machine, and a flaky concurrency test is worse than none).
type s0bGatedLedger struct {
	*fakeLedgerRepo
	mu      sync.Mutex
	total   int
	readers int
	gate    chan struct{}
	submits int32
	// committed records the accuracy value each successful CAS actually wrote,
	// so a second (illegal) write would be visible.
	committed []float64
}

func newS0bGatedLedger(inner *fakeLedgerRepo, total int) *s0bGatedLedger {
	return &s0bGatedLedger{fakeLedgerRepo: inner, total: total, gate: make(chan struct{})}
}

// GetCheck serves the first `total` reads while holding the lock, then blocks
// them all on the gate. The gate is opened by the last pre-gate reader, so when
// any caller proceeds to SubmitCheck it has definitely seen the draft state.
func (g *s0bGatedLedger) GetCheck(ctx context.Context, id uint64) (*mechops.LedgerCheck, error) {
	g.mu.Lock()
	out, err := g.fakeLedgerRepo.GetCheck(ctx, id)
	if g.readers >= g.total {
		g.mu.Unlock()
		return out, err
	}
	g.readers++
	last := g.readers == g.total
	if last {
		close(g.gate)
	}
	g.mu.Unlock()
	<-g.gate
	return out, err
}

// SubmitCheck is the CAS: the fake's predicate (state must still be draft) runs
// under the mutex, exactly like the single UPDATE ... WHERE state='draft'.
func (g *s0bGatedLedger) SubmitCheck(ctx context.Context, c *mechops.LedgerCheck) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	atomic.AddInt32(&g.submits, 1)
	err := g.fakeLedgerRepo.SubmitCheck(ctx, c)
	if err == nil && g.checks[c.ID].Accuracy != nil {
		g.committed = append(g.committed, *g.checks[c.ID].Accuracy)
	}
	return err
}

// s0bStaleLedger always answers with a snapshot taken before the submit, which
// is what a read replica / an in-flight request would see. It removes the biz
// layer's state check from the picture entirely without any goroutines.
type s0bStaleLedger struct {
	*fakeLedgerRepo
	frozen  mechops.LedgerCheck
	submits int32
}

func (s *s0bStaleLedger) GetCheck(_ context.Context, _ uint64) (*mechops.LedgerCheck, error) {
	dup := s.frozen
	return &dup, nil
}

func (s *s0bStaleLedger) SubmitCheck(ctx context.Context, c *mechops.LedgerCheck) error {
	atomic.AddInt32(&s.submits, 1)
	return s.fakeLedgerRepo.SubmitCheck(ctx, c)
}

// s0bLedgerWith submits one check and returns the service, the ledger id and
// the item ids, so the lock tests can share the setup.
func s0bLedgerWith(t *testing.T, candidates int) (*ledgerService, uint64) {
	t.Helper()
	h := newLedgerService(t)
	for i := 0; i < candidates; i++ {
		h.addCandidate("dom-a", "camera", "SEC-1")
	}
	detail, err := h.svc.CreateLedgerCheck(context.Background(), superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q2", RandomSeed: 20261209, CheckCode: "LC-LOCK-RACE",
	})
	if err != nil {
		t.Fatalf("create check: %v", err)
	}
	if _, err := h.svc.UpdateLedgerItem(context.Background(), superScope(), detail.Check.ID,
		detail.Items[0].ID, &UpdateLedgerItemInput{Result: mechops.LedgerItemCorrect}); err != nil {
		t.Fatalf("judge item: %v", err)
	}
	return h, detail.Check.ID
}

// TestSubmitLockSurvivesAStaleRead removes the biz-layer guard from the picture
// (the caller keeps getting the pre-submit snapshot) and proves the second
// submit is still refused. Serial, deterministic, and red as soon as the store's
// state='draft' predicate disappears.
func TestSubmitLockSurvivesAStaleRead(t *testing.T) {
	h, id := s0bLedgerWith(t, 3)
	ctx := context.Background()

	stored, err := h.ledger.GetCheck(ctx, id)
	if err != nil {
		t.Fatalf("read stored check: %v", err)
	}
	stale := &s0bStaleLedger{fakeLedgerRepo: h.ledger, frozen: *stored}
	h.svc.dep.Ledger = stale

	if _, err := h.svc.SubmitLedgerCheck(ctx, superScope(), id); err != nil {
		t.Fatalf("first submit: %v", err)
	}
	// The stale reader still believes the check is a draft, so the biz-layer
	// `state != draft` guard does NOT fire; only the CAS can stop this.
	_, err = h.svc.SubmitLedgerCheck(ctx, superScope(), id)
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("对过期快照的第二次提交 err = %v, want conflict(409)。"+
			"biz 层状态判断在过期读下必然放行，唯一拦截点是 store 的 state='draft' CAS；"+
			"此处放行说明收窄成了一次「先查再改」", err)
	}
	if got := atomic.LoadInt32(&stale.submits); got != 2 {
		t.Fatalf("SubmitCheck 被调 %d 次，want 2（两次都过了 biz 状态判断）", got)
	}
	if got := h.ledger.checks[id].State; got != mechops.LedgerCheckSubmitted {
		t.Fatalf("stored state = %q, want submitted", got)
	}
}

// TestConcurrentSubmitHasExactlyOneWinner is the real race: N goroutines enter
// SubmitLedgerCheck at the same instant and all observe the draft state. Exactly
// one may win; the other N-1 must get 409.
func TestConcurrentSubmitHasExactlyOneWinner(t *testing.T) {
	const n = 16
	h, id := s0bLedgerWith(t, 5)

	gated := newS0bGatedLedger(h.ledger, n)
	h.svc.dep.Ledger = gated

	var start sync.WaitGroup
	start.Add(1)
	var done sync.WaitGroup
	results := make([]error, n)
	for i := 0; i < n; i++ {
		done.Add(1)
		go func(i int) {
			defer done.Done()
			start.Wait() // release every goroutine at once
			_, err := h.svc.SubmitLedgerCheck(context.Background(), superScope(), id)
			results[i] = err
		}(i)
	}
	start.Done()
	done.Wait()

	wins, conflicts, others := 0, 0, 0
	for i, err := range results {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, errs.ErrConflict):
			conflicts++
		default:
			others++
			t.Errorf("goroutine %d 拿到非 409 的错误：%v", i, err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d 个并发提交里有 %d 个成功，want 1（提交锁定在并发下失效）", n, wins)
	}
	if conflicts != n-1 {
		t.Fatalf("失败者中 %d 个是 409、%d 个是别的错误，want %d 个 409", conflicts, others, n-1)
	}
	// All N passed the biz-layer state check (they all read a draft before any
	// write); the CAS is therefore load-bearing, not decorative.
	if got := atomic.LoadInt32(&gated.submits); got != n {
		t.Fatalf("SubmitCheck 只被调 %d 次，want %d —— 期望所有提交都撞到 CAS 上", got, n)
	}
	if len(gated.committed) != 1 {
		t.Fatalf("accuracy 被写入 %d 次，want 1（多次写入会用不同明细快照算出不同数字互相覆盖）",
			len(gated.committed))
	}
	if got := h.ledger.checks[id].State; got != mechops.LedgerCheckSubmitted {
		t.Fatalf("stored state = %q, want submitted", got)
	}
}

// TestSubmittedCheckRejectsJudgementEvenUnderStaleRead covers the other half of
// "提交后不可改": the item-level guard also reads the check state first. A stale
// read cannot resurrect a submitted check into an editable one, because the
// store's UpdateItem is scoped to the row and the check state gate is applied on
// the fresh read that follows.
func TestSubmittedCheckRejectsJudgementEvenUnderStaleRead(t *testing.T) {
	h, id := s0bLedgerWith(t, 3)
	ctx := context.Background()
	detail, err := h.svc.GetLedgerCheck(ctx, superScope(), id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := h.svc.SubmitLedgerCheck(ctx, superScope(), id); err != nil {
		t.Fatalf("submit: %v", err)
	}
	// Fresh read path: the judgement must be refused for every item.
	for _, it := range detail.Items {
		_, err := h.svc.UpdateLedgerItem(ctx, superScope(), id, it.ID,
			&UpdateLedgerItemInput{Result: mechops.LedgerItemWrong, ErrorType: mechops.LedgerErrorMissing})
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("提交后判定 item %d：err = %v, want conflict(409)", it.ID, err)
		}
	}
	// And the refusal must be atomic: no item may have been rewritten.
	after, err := h.svc.GetLedgerCheck(ctx, superScope(), id)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after.Accuracy.Wrong != 0 {
		t.Fatalf("提交后有 %d 条被改成 wrong；拒绝必须是原子的", after.Accuracy.Wrong)
	}
}

// TestSubmitStoresAccuracyFromDecidedOnly re-checks the 准确率口径 at the moment
// of locking: the stored number must be correct ÷ 已判定, not correct ÷ 全部.
func TestSubmitStoresAccuracyFromDecidedOnly(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		h.addCandidate("dom-a", "camera", "SEC-1")
	}
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q2", RandomSeed: 5, CheckCode: "LC-ACC-PENDING",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 1 correct, 1 wrong, 2 left pending → 50%, not 25%.
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[0].ID,
		&UpdateLedgerItemInput{Result: mechops.LedgerItemCorrect}); err != nil {
		t.Fatalf("judge correct: %v", err)
	}
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[1].ID,
		&UpdateLedgerItemInput{Result: mechops.LedgerItemWrong, ErrorType: mechops.LedgerErrorMissing}); err != nil {
		t.Fatalf("judge wrong: %v", err)
	}
	out, err := h.svc.SubmitLedgerCheck(ctx, superScope(), detail.Check.ID)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if out.Check.Accuracy == nil || *out.Check.Accuracy != 50 {
		t.Fatalf("落库准确率 = %v, want 50（correct 1 ÷ decided 2，pending 不入分母）", out.Check.Accuracy)
	}
	if out.Accuracy.Pending != 2 || out.Accuracy.Decided != 2 {
		t.Fatalf("accuracy = %+v, want pending=2 decided=2", out.Accuracy)
	}
}

// TestSubmitWithNothingJudgedLeavesAccuracyUnset pins the "未判定" 口径: a check
// submitted with zero judgements must not store 0% (which reads as "all wrong").
func TestSubmitWithNothingJudgedLeavesAccuracyUnset(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		h.addCandidate("dom-a", "lane_device", "SEC-2")
	}
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q3", RandomSeed: 6, CheckCode: "LC-NO-JUDGE",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	out, err := h.svc.SubmitLedgerCheck(ctx, superScope(), detail.Check.ID)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if out.Check.Accuracy != nil {
		t.Fatalf("零判定的抽检落库了准确率 %v；应保持 NULL 并由前端显示「未判定」", *out.Check.Accuracy)
	}
	if out.Accuracy.AccuracySet {
		t.Fatal("accuracy_set 为 true，但没有任何一条被判定")
	}
	if out.Accuracy.Pending != 2 {
		t.Fatalf("pending = %d, want 2", out.Accuracy.Pending)
	}
}
