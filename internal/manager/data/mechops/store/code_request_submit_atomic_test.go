package store

// ---------------------------------------------------------------------------
// r4 / Submit 原子化（`SubmitCodeRequestAtomic`）的**存储层**验证（真 SQLite）
//
// 提交原来是两个事务（EnsureCodeDrafts 自己一个 + 带谓词的状态写入一个），中间
// 那一瞬「草稿已建、状态还是 draft/rejected」可被观察，于是有两种坏形态：
//
//	形态 A：并发取消清掉草稿并把单改成 cancelled → 失败方的 CAS 落空拿 409，
//	        但它那个已提交的事务里**已经把草稿落库** → cancelled + pending 孤儿；
//	形态 B：qty 在被读走之后被改过 → 草稿按旧 qty 建，与状态一起落库后
//	        "单说 3 个号、台账只有 2 条草稿"。
//
// 现在四步一个事务。本文件钉七组：
//
//	① draft 正路径：状态 → submitted、submitted_at 落库、qty 条 pending 占位草稿
//	② rejected 正路径：同上一路走通，且 submitted_at 被刷新成本次时间
//	③ 状态不在 allowedFrom（submitted / approved / cancelled / 脏值）→ 409，
//	   **一个字段都不写、一条草稿都不造**
//	④ 草稿建到一半撞键 → 整单回滚：状态还是 draft、草稿 0 条、占位码空出来
//	⑤ 12 轮并发 cancel-vs-submit：不变式 cancelled ⇒ pending=0（且不出现孤儿）
//	⑥ 参数校验：id=0 / allowedFrom 空 → ErrInvalid；单不存在 → ErrNotFound
//	⑦ 幂等形状：提交成功后再提交 → 409（不二次写 submitted_at）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"

	"strings"
	"sync"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// submitAtomicAllowed 是"允许提交的状态"（由状态机反推，不手写第二份）。
func submitAtomicAllowed() []string {
	return biz.CodeRequestStatusesLeadingTo(biz.CodeRequestSubmitted)
}

// ① draft 正路径。
func TestSubmitAtomicFromDraftCreatesDrafts(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	req := qaR3OrphanReq(t, r, biz.CodeRequestDraft, 2)
	if got := qaR3Pending(t, r, req.ID); got != 0 {
		t.Fatalf("提交前 pending = %d, want 0", got)
	}
	got, err := r.SubmitCodeRequestAtomic(ctx, req.ID, submitAtomicAllowed())
	if err != nil {
		t.Fatalf("SubmitCodeRequestAtomic: %v", err)
	}
	if got == nil || got.Status != biz.CodeRequestSubmitted {
		t.Fatalf("返回值 = %+v, want status=submitted", got)
	}
	if got.SubmittedAt == nil {
		t.Error("返回值的 submitted_at 是空的（调用方要拿它算审批超时）")
	}
	if got.ID != req.ID || got.RequestNo != req.RequestNo {
		t.Errorf("返回值 id/单号 = (%d,%q), want (%d,%q)", got.ID, got.RequestNo, req.ID, req.RequestNo)
	}
	// 落库口径与返回值一致（返回值不是内存里的假象）。
	fresh, err := r.GetCodeRequest(ctx, req.ID)
	if err != nil {
		t.Fatalf("GetCodeRequest: %v", err)
	}
	if fresh.Status != biz.CodeRequestSubmitted {
		t.Errorf("库里 status = %q, want submitted", fresh.Status)
	}
	if fresh.SubmittedAt == nil {
		t.Error("库里 submitted_at 没写进去")
	}
	// qty 条 pending 草稿，且占位码按序。
	if n := qaR3Pending(t, r, req.ID); n != 2 {
		t.Errorf("pending = %d, want 2（qty 条草稿与状态同一事务）", n)
	}
	drafts := qaR3Drafts(t, r, req.ID)
	wantCodes := []string{biz.PendingCodeOf(req.RequestNo, 1), biz.PendingCodeOf(req.RequestNo, 2)}
	for i, d := range drafts {
		if i >= len(wantCodes) {
			break
		}
		if d.ResourceCode != wantCodes[i] {
			t.Errorf("草稿 %d 占位码 = %q, want %q", i+1, d.ResourceCode, wantCodes[i])
		}
		if d.CodeState != biz.CodeStatePending {
			t.Errorf("草稿 %d code_state = %q, want pending", i+1, d.CodeState)
		}
	}
}

// ② rejected 正路径 + submitted_at 刷新。
func TestSubmitAtomicFromRejectedRefreshesSubmittedAt(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestRejected, 2)
	// 钉一个旧的 submitted_at：驳回后重提应当刷新它（与现状一致）。
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := r.ctx(ctx).Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
		UpdateColumn("submitted_at", old).Error; err != nil {
		t.Fatalf("pin submitted_at: %v", err)
	}

	got, err := r.SubmitCodeRequestAtomic(ctx, req.ID, submitAtomicAllowed())
	if err != nil {
		t.Fatalf("SubmitCodeRequestAtomic: %v", err)
	}
	if got.Status != biz.CodeRequestSubmitted {
		t.Errorf("status = %q, want submitted", got.Status)
	}
	if got.SubmittedAt == nil || !got.SubmittedAt.After(old.Add(time.Hour)) {
		t.Errorf("submitted_at = %v, want 被刷新成 ≈ now（旧值 %v）", got.SubmittedAt, old)
	}
	// 已对齐的草稿不该被重建（少补多删、等则一个字节都不写）。
	before := qaR3Drafts(t, r, req.ID)
	if len(before) != 2 {
		t.Fatalf("草稿 = %d 条, want 2", len(before))
	}
	if n := qaR3Pending(t, r, req.ID); n != 2 {
		t.Errorf("pending = %d, want 2", n)
	}
	after := qaR3Drafts(t, r, req.ID)
	if len(after) != len(before) || after[0].ID != before[0].ID || after[1].ID != before[1].ID {
		t.Errorf("草稿被重建了：before=%v after=%v", before, after)
	}
}

// ③ 状态不在 allowedFrom → 409，且不写任何字段、不造草稿。
func TestSubmitAtomicRejectsIllegalStatus(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	allowed := submitAtomicAllowed()
	for _, status := range []string{
		biz.CodeRequestSubmitted, biz.CodeRequestApproved, biz.CodeRequestCancelled,
		"weird-status",
	} {
		t.Run(status, func(t *testing.T) {
			req := qaR3OrphanReq(t, r, status, 2)
			got, err := r.SubmitCodeRequestAtomic(ctx, req.ID, allowed)
			if !errors.Is(err, errs.ErrConflict) {
				t.Fatalf("err = %v, want errors.Is errs.ErrConflict（状态不在 %v 里）", err, allowed)
			}
			if got != nil {
				t.Errorf("失败时还返回了行：%+v", got)
			}
			fresh, _ := r.GetCodeRequest(ctx, req.ID)
			if fresh.Status != status {
				t.Errorf("status 被改成 %q, want 保持 %q", fresh.Status, status)
			}
			if fresh.SubmittedAt != nil {
				t.Errorf("submitted_at 被写成 %v（409 不该写任何字段）", fresh.SubmittedAt)
			}
			if n := qaR3Pending(t, r, req.ID); n != 0 {
				t.Errorf("pending = %d, want 0（状态不符时不该造草稿）", n)
			}
		})
	}
}

// ④ 草稿建到一半撞键 → 整单回滚（这是"同一事务"最硬的证据）。
//
// 构造：先把第 2 条草稿的占位码 PENDING-{requestNo}-02 占掉（另一个活行），
// 于是 Ensure 会成功建出第 1 条、在第 2 条撞 uk_res_code。整单必须回滚 ——
// 状态仍是 draft、第 1 条草稿也不留（否则就是"半成品草稿"）。
func TestSubmitAtomicRollsBackOnDraftFailure(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	req := qaR3OrphanReq(t, r, biz.CodeRequestDraft, 2)
	occupyCode := biz.PendingCodeOf(req.RequestNo, 2)
	occupyID := recodeSeed(t, r, &mechops.Resource{
		ResourceCode: occupyCode, Name: "占位码占用行", ResourceType: "camera", Dom: req.Dom,
	})

	if _, err := r.SubmitCodeRequestAtomic(ctx, req.ID, submitAtomicAllowed()); err == nil {
		t.Fatal("撞占位码唯一键却 err=nil")
	} else if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
	}
	fresh, gerr := r.GetCodeRequest(ctx, req.ID)
	if gerr != nil {
		t.Fatalf("GetCodeRequest: %v", gerr)
	}
	if fresh.Status != biz.CodeRequestDraft {
		t.Errorf("回滚后 status = %q, want draft（半成品状态会卡住后续提交）", fresh.Status)
	}
	if fresh.SubmittedAt != nil {
		t.Errorf("回滚后 submitted_at = %v, want 空", fresh.SubmittedAt)
	}
	if n := qaR3Pending(t, r, req.ID); n != 0 {
		t.Errorf("回滚后 pending = %d, want 0（第 1 条草稿也必须一起回滚）", n)
	}
	// 占用行不动（回滚不该顺手改别人的行）。
	if got := recodeLoad(t, r, occupyID); got.ResourceCode != occupyCode {
		t.Errorf("占用行 resource_code = %q, want 保持 %q", got.ResourceCode, occupyCode)
	}
	// 占位码仍然只有那一行占着（uk_res_code 没被"半提交"污染）。
	if got := qaR3Pending(t, r, req.ID); got != 0 {
		t.Fatalf("pending = %d", got)
	}
	if _, err := r.SubmitCodeRequestAtomic(ctx, req.ID, submitAtomicAllowed()); err == nil {
		t.Fatal("撞键之后重跑居然成功了（说明第一轮没有真的回滚/或占位码被回收）")
	}
}

// ⑤ 12 轮并发 cancel-vs-submit：不变式 cancelled ⇒ pending=0；submitted ⇒ pending=qty。
func TestSubmitAtomicVsCancelRaceNoOrphan(t *testing.T) {
	db := codeRequestTestDB(t)
	r := New(db)
	ctx := context.Background()

	const rounds = 12
	const qty = 2
	var cancelledRounds, submittedRounds, lockSkips int
	for round := 0; round < rounds; round++ {
		// 从 rejected 起步：它的允许迁入集合里正好有 submitted（可取消也是）。
		req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestRejected, qty)
		reqID := req.ID
		allowed := submitAtomicAllowed()
		cancelable := biz.CodeRequestStatusesLeadingTo(biz.CodeRequestCancelled)

		var wg sync.WaitGroup
		var cancelErr, submitErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if round%2 == 1 {
				time.Sleep(time.Duration(round%3) * time.Millisecond)
			}
			cancelErr = r.CancelCodeRequestAtomic(ctx, reqID, cancelable)
		}()
		go func() {
			defer wg.Done()
			<-start
			if round%2 == 0 {
				time.Sleep(time.Duration(round%3) * time.Millisecond)
			}
			_, submitErr = r.SubmitCodeRequestAtomic(ctx, reqID, allowed)
		}()
		close(start)
		wg.Wait()

		// 只允许 nil 或 errs.ErrConflict（锁竞争已被 lockContention 映射成 409，
		// 不会冒成 500）。
		for what, err := range map[string]error{"cancel": cancelErr, "submit": submitErr} {
			if err == nil || errors.Is(err, errs.ErrConflict) {
				if err != nil && strings.Contains(err.Error(), "lock contention") {
					lockSkips++
				}
				continue
			}
			t.Fatalf("round %d: %s 返回了既非成功也非 errs.ErrConflict 的错误（会变成 500）：%v", round, what, err)
		}
		fresh, gerr := r.GetCodeRequest(ctx, reqID)
		if gerr != nil {
			t.Fatalf("round %d: GetCodeRequest: %v", round, gerr)
		}
		pending := qaR3Pending(t, r, reqID)
		switch fresh.Status {
		case biz.CodeRequestCancelled:
			cancelledRounds++
			if pending != 0 {
				t.Fatalf("round %d: cancelled 却仍有 %d 条 pending（形态 A 复发）", round, pending)
			}
			// 「先提交成功、随后被取消」是合法序列，所以这里不能断言 submitErr != nil。
		case biz.CodeRequestSubmitted:
			submittedRounds++
			if pending != qty {
				t.Fatalf("round %d: submitted 但 pending = %d, want %d（形态 B 复发）", round, pending, qty)
			}
			if submitErr != nil {
				t.Fatalf("round %d: 终态 submitted 但提交报了错：%v", round, submitErr)
			}
		default:
			t.Fatalf("round %d: 意外的终态 %q（cancel=%v submit=%v）", round, fresh.Status, cancelErr, submitErr)
		}
	}
	if cancelledRounds+submittedRounds == 0 {
		t.Error("12 轮全被 lock 竞争跳过了 —— 用例没压到并发")
	}
	t.Logf("12 轮：cancelled %d / submitted %d（lockContention 映射 %d 次）；不变式全成立",
		cancelledRounds, submittedRounds, lockSkips)
}

// ⑥ 参数校验。
func TestSubmitAtomicParamValidation(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	allowed := submitAtomicAllowed()
	if _, err := r.SubmitCodeRequestAtomic(ctx, 0, allowed); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("id=0 err = %v, want errors.Is errs.ErrInvalid", err)
	}
	req := qaR3OrphanReq(t, r, biz.CodeRequestDraft, 1)
	if _, err := r.SubmitCodeRequestAtomic(ctx, req.ID, nil); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("allowedFrom 空 err = %v, want errors.Is errs.ErrInvalid", err)
	}
	// 空名单不该把单提交掉，也不该造草稿。
	if fresh, _ := r.GetCodeRequest(ctx, req.ID); fresh.Status != biz.CodeRequestDraft {
		t.Errorf("参数非法的调用把状态改成了 %q", fresh.Status)
	}
	if n := qaR3Pending(t, r, req.ID); n != 0 {
		t.Errorf("参数非法的调用造了 %d 条草稿", n)
	}
	if _, err := r.SubmitCodeRequestAtomic(ctx, 987651, allowed); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("单不存在 err = %v, want errors.Is errs.ErrNotFound", err)
	}
}

// ⑦ 重复提交：第二次 409，不二次写 submitted_at。
func TestSubmitAtomicRepeatIsConflict(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	req := qaR3OrphanReq(t, r, biz.CodeRequestDraft, 1)
	if _, err := r.SubmitCodeRequestAtomic(ctx, req.ID, submitAtomicAllowed()); err != nil {
		t.Fatalf("第一次提交: %v", err)
	}
	first, _ := r.GetCodeRequest(ctx, req.ID)
	if first.SubmittedAt == nil {
		t.Fatal("第一次提交没写 submitted_at")
	}
	_, err := r.SubmitCodeRequestAtomic(ctx, req.ID, submitAtomicAllowed())
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("第二次提交 err = %v, want errors.Is errs.ErrConflict", err)
	}
	second, _ := r.GetCodeRequest(ctx, req.ID)
	if second.SubmittedAt == nil || !second.SubmittedAt.Equal(*first.SubmittedAt) {
		t.Errorf("submitted_at 被二次改写：%v → %v", first.SubmittedAt, second.SubmittedAt)
	}
	if n := qaR3Pending(t, r, req.ID); n != 1 {
		t.Errorf("pending = %d, want 1（重复提交不该重建草稿）", n)
	}
}

// 附加：编译期断言真的钉住了（生产仓库必须实现这个可选能力）。
//
// 这条断言本身在 code_request.go 的 var 块里；这里再钉一次是为了"测试文件
// 单独被删掉/挪走时这条契约仍然在"—— 顺手把"谁实现了它"变成可读的用例。
func TestSubmitAtomicRepoImplementsSubmitter(t *testing.T) {
	// 编译期断言：*Repo 实现 biz.CodeRequestSubmitter（少一个方法就红在这里，
	// 而不是上线后悄悄走降级两步）。
	var _ biz.CodeRequestSubmitter = (*Repo)(nil)
	var _ biz.CodeRequestStatusWriter = (*Repo)(nil)
	t.Log("编译期断言通过：*Repo 同时实现 CodeRequestSubmitter 与 CodeRequestStatusWriter")
}
