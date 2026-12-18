package mechops

// ---------------------------------------------------------------------------
// r3 / QA-R3-02 的**独立**验收（QA）：已结束的单不许再被"对齐出"草稿
//
// 47 的 r52 压测后查库查出来的**真数据缺陷**：请求 #12 已 approved、assigned
// 两个码，名下却多出 2 条 `code_state='pending'` 的孤儿草稿
// （`PENDING-CR-20261218-0012-01/02`）。
//
// 窗口在 `ApproveCodeRequest` 重试循环的 ① 与 ③ 之间：
//
//	① 失败方 GetCodeRequest 读到 submitted
//	  ↓ 胜者完成 AssignCodesAndApprove（草稿全部 approved、单 approved）
//	③ 失败方 EnsureCodeDrafts：只查 pending → 0 条 → 按 qty **又造一批**
//	  ↓ 随后申请单 CAS 失败 → 失败方拿 409 走人，但草稿已经在它自己那个事务里
//	    落了库 → 孤儿
//
// 修法（`a6cf8027`）两层：
//   - store（根治）：`EnsureCodeDrafts` 事务内先读单状态，`approved`/`cancelled`
//     → `errs.ErrConflict`，不造也不删；
//   - biz（收敛）：Ensure 的 ErrConflict 分两种 —— 「单已结束」当轮收敛成
//     `*codeRequestStateError`（不白睡退避）；「PENDING 占位码被抢」仍可重试。
//
// 本文件钉 biz 这一层的四条（store 那半边在 `store/qa_r3_orphan_test.go`，真 SQLite）：
//
//	① 竞争方已批完 + Ensure 撞守卫 → 当轮 409 状态错、0 次赋值调用、不睡退避、无新草稿
//	② 对照组：Ensure 撞的是「占位码被抢」而单仍 submitted → 仍重试（不能被守卫顺手吃掉）
//	③ 提交撞「并发已取消」→ 409 状态错（cancelled→submitted），且**没有盲写状态**
//	④ 对照组：正常提交仍然成功（证明上面两条不是因为 submit 坏了）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR3OrphanApproveRepo 造一个"审批进行中"的替身：单 submitted + qty 条 pending 草稿。
func qaR3OrphanApproveRepo(qty int) *qaR3RetryRepo {
	return qaR3NewRetryRepo(qty)
}

// qaR3OrphanDraftRepo 造一个"刚建好、还没提交"的替身：单 draft + 无草稿。
func qaR3OrphanDraftRepo(qty int) *qaR3RetryRepo {
	r := qaR3NewRetryRepo(qty)
	r.req.Status = CodeRequestDraft
	r.drafts = nil
	return r
}

// ① 竞争方已批完 → Ensure 撞守卫 → 当轮收敛成 409 状态错。
//
// 这是 QA-R3-02 的**确定性复现**：占位符 `ensureBefore` 在 store 守卫判断之前把
// 单与草稿改成"已批完"（等价于"胜者在我们读完 ① 之后提交了"）。
func TestQAR3OrphanEnsureGuardConvergesToStateError(t *testing.T) {
	repo := qaR3OrphanApproveRepo(2)
	repo.ensureBefore = func(r *qaR3RetryRepo, call int) {
		if call != 1 {
			return
		}
		// 胜者批完：单 approved、草稿全部 approved（挂上新码）。
		r.req.Status = CodeRequestApproved
		for i, d := range r.drafts {
			d.CodeState = CodeStateApproved
			d.ResourceCode = []string{"XT5-SB010-ST-T01-0001", "XT5-SB010-ST-T01-0002"}[i]
		}
	}
	svc := qaR3ApproveService(repo)

	start := time.Now()
	_, err := svc.ApproveCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("单已被别人批完，不该成功")
	}
	// 409 状态错（不是 400、不是笼统 409 mechops.conflict）。
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError（409 code_request_state_invalid）", err, err)
	}
	if se.From != CodeRequestApproved {
		t.Errorf("state error From = %q, want %q", se.From, CodeRequestApproved)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict（409）", err)
	}
	if errors.Is(err, errs.ErrInvalid) {
		t.Errorf("err = %v：收敛成 400 了（该报 409 状态错）", err)
	}
	// 撞守卫就收敛：不调 Assign、不重试、不睡退避。
	if repo.assignCalls != 0 {
		t.Errorf("AssignCodesAndApprove 调用 %d 次, want 0（输了竞争不该再写库）", repo.assignCalls)
	}
	if repo.ensureCalls != 1 {
		t.Errorf("EnsureCodeDrafts 调用 %d 次, want 1（当轮就收敛，不重试）", repo.ensureCalls)
	}
	// 整个调用恰好读 3 次单：入口判角色/状态 1 次、循环 ① 1 次、撞守卫后的复查
	// 1 次。这个计数把"当轮收敛"的形状钉住（退避重试那条路同样是 3 次，区别在
	// 中间睡了一次 —— 由上面的耗时断言与下面那条 ctx 用例一起钉，见下）。
	if repo.getCalls != 3 {
		t.Errorf("GetCodeRequest 调用 %d 次, want 3（入口 1 + ① 1 + 撞守卫复查 1）", repo.getCalls)
	}
	if elapsed > approveRetryMinDelay {
		t.Errorf("耗时 %v：撞守卫不该睡退避（它already是终局，重试只会反复看到同一个已决状态）", elapsed)
	}
	// 无孤儿：没有新造出 pending 草稿，原有两条仍挂着胜者赋的码。
	pending := 0
	for _, d := range repo.drafts {
		if d.CodeState == CodeStatePending {
			pending++
		}
	}
	if pending != 0 {
		t.Errorf("单 approved 却留下 %d 条 pending 草稿（孤儿），want 0", pending)
	}
	if len(repo.drafts) != 2 {
		t.Errorf("草稿数 = %d, want 2（守卫不该增删）", len(repo.drafts))
	}
}

// TestQAR3OrphanEnsureGuardDoesNotEnterBackoff：撞守卫**不进退避**（确定性判据）。
//
// 判据用"在 Ensure 撞守卫那一刻把 ctx 取消"：撞守卫就当轮收敛的实现不会碰 ctx
// （它立刻复查状态并返回 409）；若退回成"睡一轮再重试"，`waitApproveRetry` 会
// 立刻返回 `ctx.Err()` —— 于是拿到的会是 context.Canceled 而不是状态错。
// 这条不依赖机器速度（与耗时断言互补）。
func TestQAR3OrphanEnsureGuardDoesNotEnterBackoff(t *testing.T) {
	repo := qaR3OrphanApproveRepo(1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo.ensureBefore = func(r *qaR3RetryRepo, call int) {
		if call != 1 {
			return
		}
		r.req.Status = CodeRequestApproved
		for _, d := range r.drafts {
			d.CodeState = CodeStateApproved
		}
		cancel() // 退避一开始就会命中它
	}
	svc := qaR3ApproveService(repo)

	_, err := svc.ApproveCodeRequest(ctx, qaR3ApproveScope(), repo.req.ID)
	if err == nil {
		t.Fatal("单已被批完，不该成功")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v：撞守卫后还进了退避等待（该当轮就收敛成 409 状态错）", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError", err, err)
	}
	if se.From != CodeRequestApproved {
		t.Errorf("state error From = %q, want %q", se.From, CodeRequestApproved)
	}
}

// ② 对照组：Ensure 撞的是「占位码被抢」而单仍 submitted → 仍可重试。
func TestQAR3OrphanEnsureConflictOnLiveRequestStillRetries(t *testing.T) {
	repo := qaR3OrphanApproveRepo(1)
	repo.ensureScript = []error{
		// 占位码 PENDING-… 被并发的另一单抢了（uk_res_code）：可重试条件。
		fmt.Errorf("%w: duplicate key (PENDING placeholder)", errs.ErrConflict),
		nil,
	}
	svc := qaR3ApproveService(repo)

	view, err := svc.ApproveCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	if err != nil {
		t.Fatalf("占位码撞键是可重试条件，不该收敛成终局错误：%v", err)
	}
	if repo.ensureCalls != 2 {
		t.Errorf("EnsureCodeDrafts 调用 %d 次, want 2（撞键重试一轮）", repo.ensureCalls)
	}
	if repo.assignCalls != 1 {
		t.Errorf("AssignCodesAndApprove 调用 %d 次, want 1", repo.assignCalls)
	}
	if len(view.AssignedCodes) != 1 {
		t.Errorf("AssignedCodes = %v, want 1 条", view.AssignedCodes)
	}
}

// ③ 提交撞「并发已取消」→ 409 状态错，且绝不能盲写状态。
//
// `UpdateCodeRequest` 没有状态谓词（store 层注释明说"不检查 RowsAffected"），所以
// 如果 biz 在 Ensure 失败后继续往下走，就会把一张 cancelled 的单写回 submitted。
// 这条同时钉住"报了准确状态错"与"没写库"。
func TestQAR3OrphanSubmitAfterCancelConverges(t *testing.T) {
	repo := qaR3OrphanDraftRepo(2)
	repo.ensureBefore = func(r *qaR3RetryRepo, call int) {
		if call != 1 {
			return
		}
		// 并发的 cancel 已经把单改成 cancelled（它先删草稿、再改状态，两步都在
		// 我们 Ensure 之前落地）。
		r.req.Status = CodeRequestCancelled
	}
	svc := qaR3ApproveService(repo)

	_, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	if err == nil {
		t.Fatal("单已被并发取消，不该提交成功")
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError（409 状态错，不是笼统 mechops.conflict）", err, err)
	}
	if se.From != CodeRequestCancelled || se.To != CodeRequestSubmitted {
		t.Errorf("state error = {%q → %q}, want {cancelled → submitted}", se.From, se.To)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
	}
	// 没有盲写：UpdateCodeRequest 一次都不该被调，库里状态仍是 cancelled。
	if repo.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest 调用 %d 次, want 0（不能在 Ensure 失败后继续盲写状态）", repo.updateCalls)
	}
	if repo.req.Status != CodeRequestCancelled {
		t.Errorf("库里状态 = %q, want cancelled（不能被写回 submitted）", repo.req.Status)
	}
}

// ④ 对照组：正常提交仍然成功（少补草稿 + 状态迁移 + 落库）。
func TestQAR3OrphanSubmitHappyPathStillWorks(t *testing.T) {
	repo := qaR3OrphanDraftRepo(2)
	svc := qaR3ApproveService(repo)

	view, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	if err != nil {
		t.Fatalf("正常提交失败：%v", err)
	}
	if repo.req.Status != CodeRequestSubmitted {
		t.Errorf("库里状态 = %q, want submitted", repo.req.Status)
	}
	// 提交的状态写入走**带谓词的 CAS**（QA-R3-03 / e0418a75）：盲写计数必须是 0。
	if repo.updateIfStatusCalls != 1 {
		t.Errorf("UpdateCodeRequestIfStatus 调用 %d 次, want 1（走 CAS）", repo.updateIfStatusCalls)
	}
	if repo.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", repo.updateCalls)
	}
	if repo.ensureCalls != 1 {
		t.Errorf("EnsureCodeDrafts 调用 %d 次, want 1", repo.ensureCalls)
	}
	pending := 0
	for _, d := range repo.drafts {
		if d.CodeState == CodeStatePending {
			pending++
		}
	}
	if pending != 2 {
		t.Errorf("提交后 pending 草稿 = %d, want 2（= qty）", pending)
	}
	if view.PendingDrafts != 2 {
		t.Errorf("视图 PendingDrafts = %d, want 2", view.PendingDrafts)
	}
}
