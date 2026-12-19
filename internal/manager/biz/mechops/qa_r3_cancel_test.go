package mechops

// ---------------------------------------------------------------------------
// r3 / QA-R3-03 的**独立**验收（QA）：取消必须是一步（单事务 CAS）+ 状态写入带谓词
//
// 47 r52 的压测后我回报的 M 级数据一致性缺陷（QA-R3-03，既有代码）：
//
//	形态 A：cancel 先删草稿、后盲写状态 → 中间那一瞬「草稿=0、状态还是 open」→
//	        并发 EnsureCodeDrafts 补回一批 → 盲写成 cancelled → cancelled + pending 孤儿
//	形态 B：并发审批把单批成 approved（草稿全 approved）→ 盲写把它**覆盖成 cancelled**
//	        （已赋码的单被取消 = 数据丢失）
//
// 修法（`e0418a75`）：
//   store：新增 `CancelCodeRequestAtomic`（单事务：锁/读行 → CAS 改 cancelled →
//          同事务软删 pending 草稿）、`UpdateCodeRequestIfStatus`（可变列 + `AND status IN`）；
//   biz：`CancelCodeRequest` 只调原子方法；`SubmitCodeRequest` / PATCH(`UpdateCodeRequest`) /
//        `RejectCodeRequest` 的状态写入全部换成带谓词的 CAS（谓词由状态机反推
//        `CodeRequestStatusesLeadingTo`）；能力接口是**可选**的（`CodeRequestStatusWriter`）。
//
// 本文件钉 6 组（自有 fake：我已在自己的 `qaR3RetryRepo` 上实现该可选能力，
// store 那半边在 `store/qa_r3_cancel_test.go`，真 SQLite）：
//
//	① draft / submitted / rejected 三态取消都成功，且**走的是原子方法**（盲写 0 次）
//	② 已 approved / 已 cancelled 的单取消 → 409 状态错（不是 400、不是笼统 conflict）
//	③ 取消输给并发审批（读完之后被批完）→ 409 {approved → cancelled}，不删草稿、
//	   不覆盖 approved
//	④ 提交的 CAS 输给并发取消 → 409 {cancelled → submitted}，**不复活**（不写 status、
//	   不写 submitted_at）
//	⑤ PATCH 的 CAS 输给并发取消 → 409，**不把 cancelled 写回 draft**
//	⑥ 驳回的 CAS 输给并发审批 → 409 {approved → rejected}，不覆盖 approved
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR3CancelScope 是"本中心 A"的身份（取消/驳回都要求该中心是 A）。
func qaR3CancelScope() Scope { return qaR3ApproveScope() }

// qaR3CancelStateRepo 造一张指定状态、指定草稿数的替身。
//
//	draft     → 0 条草稿（还没提交过）
//	submitted → qty 条 pending 草稿（已提交）
//	rejected  → qty 条 pending 草稿（驳回后草稿保留，等重提）
func qaR3CancelStateRepo(status string, qty int) *qaR3RetryRepo {
	r := qaR3NewRetryRepo(qty)
	switch status {
	case CodeRequestDraft:
		r.req.Status = CodeRequestDraft
		r.drafts = nil
	case CodeRequestRejected:
		r.req.Status = CodeRequestRejected
	default:
		r.req.Status = status
	}
	return r
}

// qaR3PendingDrafts 数替身里还挂着的 pending 草稿（= 真库里 delete_marker=0 的那批）。
func qaR3PendingDrafts(r *qaR3RetryRepo) int {
	n := 0
	for _, d := range r.drafts {
		if d.CodeState == CodeStatePending {
			n++
		}
	}
	return n
}

// ① 三态取消：走原子方法、盲写 0 次、草稿清零。
func TestQAR3CancelGoesThroughAtomicCapability(t *testing.T) {
	cases := []struct {
		name      string
		status    string
		qty       int
		wantPend  int // 取消后应剩的 pending 草稿数
		wantDraft int // 取消后应剩的草稿总数（pending + approved）
	}{
		{"draft（还没有草稿）", CodeRequestDraft, 2, 0, 0},
		{"submitted（挂 2 条 pending）", CodeRequestSubmitted, 2, 0, 0},
		{"rejected（驳回后草稿保留）", CodeRequestRejected, 2, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := qaR3CancelStateRepo(c.status, c.qty)
			svc := qaR3ApproveService(repo)

			view, err := svc.CancelCodeRequest(context.Background(), qaR3CancelScope(), repo.req.ID)
			if err != nil {
				t.Fatalf("取消失败：%v", err)
			}
			if repo.req.Status != CodeRequestCancelled {
				t.Errorf("库里状态 = %q, want cancelled", repo.req.Status)
			}
			if view.Status != CodeRequestCancelled {
				t.Errorf("返回视图状态 = %q, want cancelled", view.Status)
			}
			// 关键：走的是**原子方法**（单事务 CAS）。盲写计数必须是 0 ——
			// 盲写就是 QA-R3-03 那个窗口的来源。
			if repo.cancelAtomicCalls != 1 {
				t.Errorf("CancelCodeRequestAtomic 调用 %d 次, want 1（取消必须走原子方法）", repo.cancelAtomicCalls)
			}
			if repo.updateCalls != 0 {
				t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", repo.updateCalls)
			}
			if got := qaR3PendingDrafts(repo); got != c.wantPend {
				t.Errorf("pending 草稿 = %d, want %d（取消要把 pending 清干净）", got, c.wantPend)
			}
			if len(repo.drafts) != c.wantDraft {
				t.Errorf("草稿总数 = %d, want %d", len(repo.drafts), c.wantDraft)
			}
			if view.PendingDrafts != 0 {
				t.Errorf("视图 PendingDrafts = %d, want 0", view.PendingDrafts)
			}
		})
	}
}

// ② 已结束的单不能取消：409 状态错，且一次库都不写。
func TestQAR3CancelOnFinishedIsStateError409(t *testing.T) {
	for _, status := range []string{CodeRequestApproved, CodeRequestCancelled} {
		t.Run(status, func(t *testing.T) {
			repo := qaR3CancelStateRepo(status, 1)
			// approved 的真实形状：草稿已赋码；cancelled 的：草稿已清。
			if status == CodeRequestApproved {
				repo.drafts[0].CodeState = CodeStateApproved
				repo.drafts[0].ResourceCode = "XT5-SB010-ST-T01-0001"
			} else {
				repo.drafts = nil
			}
			svc := qaR3ApproveService(repo)

			_, err := svc.CancelCodeRequest(context.Background(), qaR3CancelScope(), repo.req.ID)
			if err == nil {
				t.Fatalf("已 %s 的单不该能取消", status)
			}
			var se *codeRequestStateError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v (%T), want *codeRequestStateError（409 状态错）", err, err)
			}
			if se.From != status {
				t.Errorf("state error From = %q, want %q", se.From, status)
			}
			if se.To != CodeRequestCancelled {
				t.Errorf("state error To = %q, want %q", se.To, CodeRequestCancelled)
			}
			if !errors.Is(err, errs.ErrConflict) {
				t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
			}
			if errors.Is(err, errs.ErrInvalid) {
				t.Errorf("err = %v：报成 400 了（这是状态机拒绝，不是入参问题）", err)
			}
			// 状态机在 biz 就拦住了，连 CAS 都不该发。
			if repo.cancelAtomicCalls != 0 {
				t.Errorf("CancelCodeRequestAtomic 调用 %d 次, want 0（状态机已拒）", repo.cancelAtomicCalls)
			}
			if repo.req.Status != status {
				t.Errorf("状态被改了：%q, want %q", repo.req.Status, status)
			}
		})
	}
}

// ③ 取消输给并发审批：409 {approved → cancelled}，且不删草稿、不覆盖 approved。
func TestQAR3CancelLosesRaceToApproveConverges(t *testing.T) {
	repo := qaR3CancelStateRepo(CodeRequestSubmitted, 2)
	repo.onBeforeCancelAtomic = func(r *qaR3RetryRepo) {
		// 竞争方在这一瞬批完了：单 approved、草稿全部 approved（挂上新码）。
		r.req.Status = CodeRequestApproved
		for i, d := range r.drafts {
			d.CodeState = CodeStateApproved
			d.ResourceCode = []string{"XT5-SB010-ST-T01-0001", "XT5-SB010-ST-T01-0002"}[i]
		}
	}
	svc := qaR3ApproveService(repo)

	_, err := svc.CancelCodeRequest(context.Background(), qaR3CancelScope(), repo.req.ID)
	if err == nil {
		t.Fatal("单已被批完，不该取消成功（这正是 QA-R3-03 形态 B）")
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError", err, err)
	}
	if se.From != CodeRequestApproved || se.To != CodeRequestCancelled {
		t.Errorf("state error = {%q → %q}, want {approved → cancelled}", se.From, se.To)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
	}
	// approved 不能被覆盖。
	if repo.req.Status != CodeRequestApproved {
		t.Errorf("库里状态 = %q, want approved（绝不能被盲写覆盖成 cancelled）", repo.req.Status)
	}
	// 已赋码的草稿一条都不能被删（CAS 落空时整单回滚）。
	if len(repo.drafts) != 2 {
		t.Errorf("草稿数 = %d, want 2（CAS 落空不该删草稿）", len(repo.drafts))
	}
	for i, d := range repo.drafts {
		if d.CodeState != CodeStateApproved {
			t.Errorf("草稿 %d 的 code_state = %q, want approved", i+1, d.CodeState)
		}
	}
	if repo.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", repo.updateCalls)
	}
}

// ④ 提交的 CAS 输给并发取消：409 {cancelled → submitted}，不复活。
func TestQAR3SubmitAfterCancelDuringCASIsNotResurrected(t *testing.T) {
	repo := qaR3CancelStateRepo(CodeRequestDraft, 2)
	repo.req.Purpose = "原用途"
	repo.onBeforeCASWrite = func(r *qaR3RetryRepo) {
		// 并发的 cancel 已经把单改成 cancelled（草稿也被它清掉了）。
		r.req.Status = CodeRequestCancelled
		r.drafts = nil
	}
	svc := qaR3ApproveService(repo)

	_, err := svc.SubmitCodeRequest(context.Background(), qaR3CancelScope(), repo.req.ID)
	if err == nil {
		t.Fatal("单已被并发取消，不该提交成功")
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError", err, err)
	}
	if se.From != CodeRequestCancelled || se.To != CodeRequestSubmitted {
		t.Errorf("state error = {%q → %q}, want {cancelled → submitted}", se.From, se.To)
	}
	// 不复活：状态仍是 cancelled、submitted_at 没被写、盲写 0 次。
	if repo.req.Status != CodeRequestCancelled {
		t.Errorf("库里状态 = %q, want cancelled（不能把 cancelled 复活成 submitted）", repo.req.Status)
	}
	if repo.req.SubmittedAt != nil {
		t.Errorf("submitted_at 被写了：%v（CAS 落空不该落任何一个字段）", repo.req.SubmittedAt)
	}
	if repo.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", repo.updateCalls)
	}
	if repo.updateIfStatusCalls != 1 {
		t.Errorf("UpdateCodeRequestIfStatus 调用 %d 次, want 1（谓词写）", repo.updateIfStatusCalls)
	}
}

// ⑤ PATCH 的 CAS 输给并发取消：不把 cancelled 写回 draft。
func TestQAR3EditDoesNotResurrectCancelled(t *testing.T) {
	repo := qaR3CancelStateRepo(CodeRequestDraft, 2)
	repo.req.Purpose = "原用途"
	repo.onBeforeCASWrite = func(r *qaR3RetryRepo) {
		r.req.Status = CodeRequestCancelled
	}
	svc := qaR3ApproveService(repo)

	_, err := svc.UpdateCodeRequest(context.Background(), qaR3CancelScope(), repo.req.ID,
		CodeRequestInput{Purpose: "改后的用途"})
	if err == nil {
		t.Fatal("单已被并发取消，不该 PATCH 成功")
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError", err, err)
	}
	if se.From != CodeRequestCancelled {
		t.Errorf("state error From = %q, want cancelled", se.From)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
	}
	// 一个字段都不能落：状态仍 cancelled、purpose 仍是原值。
	if repo.req.Status != CodeRequestCancelled {
		t.Errorf("库里状态 = %q, want cancelled", repo.req.Status)
	}
	if repo.req.Purpose != "原用途" {
		t.Errorf("purpose = %q, want 原用途（CAS 落空不该写任何字段）", repo.req.Purpose)
	}
	if repo.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", repo.updateCalls)
	}
}

// ⑥ 驳回的 CAS 输给并发审批：不覆盖 approved。
func TestQAR3RejectLosesRaceToApproveConverges(t *testing.T) {
	repo := qaR3CancelStateRepo(CodeRequestSubmitted, 2)
	repo.onBeforeCASWrite = func(r *qaR3RetryRepo) {
		r.req.Status = CodeRequestApproved
		for i, d := range r.drafts {
			d.CodeState = CodeStateApproved
			d.ResourceCode = []string{"XT5-SB010-ST-T01-0001", "XT5-SB010-ST-T01-0002"}[i]
		}
	}
	svc := qaR3ApproveService(repo)

	_, err := svc.RejectCodeRequest(context.Background(), qaR3CancelScope(), repo.req.ID, "型号不对")
	if err == nil {
		t.Fatal("单已被批完，不该驳回成功")
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError", err, err)
	}
	if se.From != CodeRequestApproved || se.To != CodeRequestRejected {
		t.Errorf("state error = {%q → %q}, want {approved → rejected}", se.From, se.To)
	}
	if repo.req.Status != CodeRequestApproved {
		t.Errorf("库里状态 = %q, want approved（盲写会把 approved 覆盖成 rejected）", repo.req.Status)
	}
	if repo.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", repo.updateCalls)
	}
	// 已赋码的草稿不动。
	for i, d := range repo.drafts {
		if d.CodeState != CodeStateApproved {
			t.Errorf("草稿 %d 的 code_state = %q, want approved", i+1, d.CodeState)
		}
	}
}
