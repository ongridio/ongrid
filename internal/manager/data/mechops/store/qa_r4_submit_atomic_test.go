package store

// ---------------------------------------------------------------------------
// r4 / Submit 原子化的**独立**存储层验收（真 SQLite，`fe72cdbc`）
//
// 旧实现是**两个事务**：① EnsureCodeDrafts（造/对齐 qty 条 pending 草稿）
// ② UpdateCodeRequestIfStatus（CAS 改状态）。中间那一瞬「草稿已建、状态还是
// draft/rejected」可被观察，于是有两种坏形态：
//
//	形态 A：并发取消清掉草稿并把单改成 cancelled → 失败方的 CAS 落空拿 409，但它
//	        那个**已提交**的事务里已经把草稿落库 → cancelled + pending 的孤儿；
//	        同类还有：并发审批把单批成 approved，踩上 EnsureCodeDrafts 的"已结束"
//	        守卫（守卫拦的是 approved/cancelled）→ 失败方拿 409。
//	形态 B：qty 在两次读之间被改过 → 草稿按旧 qty 建 → "单说 3 个号、台账 2 条"。
//
// 新方法 `SubmitCodeRequestAtomic(ctx, id, allowedFrom) (*CodeRequest, error)`：
// 一个事务里 读/锁整行 → status ∈ allowedFrom → 用**事务内读到的行**（含最新 qty）
// 对齐草稿 → CAS 改 submitted（谓词仍带 status IN）。任一步失败整单回滚。
//
// 断言清单：
//
//	① draft / rejected 正路径：改状态 + 对齐草稿 + submitted_at 只写一次
//	② 形态 B：qty 在调用前被改（+1 / -1）→ 草稿按**最新** qty 对齐
//	③ 非法状态（submitted / approved / cancelled / 脏值）→ ErrConflict 且
//	   **一个字段都不写**、**一条草稿都不造**（已赋码的草稿也不动）
//	④ 单不存在 → ErrNotFound；参数校验 → ErrInvalid
//	⑤ 事务内失败整单回滚：草稿建到一半撞键 → 状态回 draft、pending=0、不残留
//	⑥ 重复提交不二次写 submitted_at
//	⑦ 12 轮并发 cancel-vs-submit：只允许 nil / ErrConflict；不变式
//	   「submitted ⇒ pending == qty；cancelled ⇒ pending == 0」
//
// 夹具自建（qaR4*，单号前缀 CR-20261219-9xxx），不复用工程师的
// code_request_submit_atomic_test.go。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR4ReqSeq 让每张单有不同单号（uk_code_req_no 唯一）。
var qaR4ReqSeq atomic.Int64

// qaR4SubmitAllowedFrom 是"允许提交的状态"（由状态机反推，不手写第二份）。
func qaR4SubmitAllowedFrom() []string {
	return biz.CodeRequestStatusesLeadingTo(biz.CodeRequestSubmitted)
}

// qaR4CancelAllowedFrom 是"允许取消的状态"。
func qaR4CancelAllowedFrom() []string {
	return biz.CodeRequestStatusesLeadingTo(biz.CodeRequestCancelled)
}

// qaR4NewReq 建一张指定状态的申请单。
func qaR4NewReq(t *testing.T, r *Repo, status string, qty int) *mechops.CodeRequest {
	t.Helper()
	req := &mechops.CodeRequest{
		RequestNo:   fmt.Sprintf("CR-20261219-9%03d", qaR4ReqSeq.Add(1)),
		ApplicantID: 21, Applicant: "QA 提交原子化", Dom: qaR3DomA(),
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: qty, Status: status,
		Purpose: "QA r4 验收", AssignedCodesJSON: "[]", AssignedResourceIDsJSON: "[]",
	}
	if err := r.CreateCodeRequest(context.Background(), req); err != nil {
		t.Fatalf("CreateCodeRequest: %v", err)
	}
	return req
}

// qaR4PendingOf 数这张单名下还挂着的 pending 草稿条数。
func qaR4PendingOf(t *testing.T, r *Repo, reqID uint64) int {
	t.Helper()
	var n int64
	if err := r.ctx(context.Background()).Model(&mechops.Resource{}).
		Where("code_request_id = ? AND code_state = ? AND delete_marker = 0", reqID, biz.CodeStatePending).
		Count(&n).Error; err != nil {
		t.Fatalf("count pending: %v", err)
	}
	return int(n)
}

// qaR4DraftsOf 取这张单名下所有活草稿（id 升序）。
func qaR4DraftsOf(t *testing.T, r *Repo, reqID uint64) []mechops.Resource {
	t.Helper()
	var rows []mechops.Resource
	if err := r.ctx(context.Background()).
		Where("code_request_id = ? AND delete_marker = 0", reqID).
		Order("id asc").Find(&rows).Error; err != nil {
		t.Fatalf("list drafts: %v", err)
	}
	return rows
}

// qaR4RawReq 重读申请单整行（断言"一个字段都没写"）。
func qaR4RawReq(t *testing.T, r *Repo, id uint64) mechops.CodeRequest {
	t.Helper()
	var out mechops.CodeRequest
	if err := r.ctx(context.Background()).Unscoped().First(&out, id).Error; err != nil {
		t.Fatalf("reload request %d: %v", id, err)
	}
	return out
}

// ---------------------------------------------------------------------------
// ① 正路径：draft / rejected
// ---------------------------------------------------------------------------

func TestQAR4SubmitAtomicFromDraft(t *testing.T) {
	r, ctx := qaR4DB(t)
	req := qaR4NewReq(t, r, biz.CodeRequestDraft, 2)
	if got := qaR4PendingOf(t, r, req.ID); got != 0 {
		t.Fatalf("draft 单本来不该有草稿，得到 %d 条", got)
	}

	out, err := r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom())
	if err != nil {
		t.Fatalf("SubmitCodeRequestAtomic: %v", err)
	}
	if out == nil {
		t.Fatal("返回了 nil（biz 要用事务内读到的那一行）")
	}
	if out.ID != req.ID {
		t.Errorf("返回 id = %d, want %d", out.ID, req.ID)
	}
	if out.Status != biz.CodeRequestSubmitted {
		t.Errorf("返回 status = %q, want submitted", out.Status)
	}
	if out.SubmittedAt == nil || out.SubmittedAt.IsZero() {
		t.Errorf("返回 submitted_at = %v, want 已就位", out.SubmittedAt)
	}
	// 库里的状态。
	fresh := qaR4RawReq(t, r, req.ID)
	if fresh.Status != biz.CodeRequestSubmitted {
		t.Errorf("库里 status = %q, want submitted", fresh.Status)
	}
	if fresh.SubmittedAt == nil {
		t.Fatal("库里 submitted_at 是 NULL（提交没留时间）")
	}
	if out.SubmittedAt != nil && !fresh.SubmittedAt.Equal(*out.SubmittedAt) {
		t.Errorf("返回的 submitted_at %v != 库里的 %v（视图与库要一致）", out.SubmittedAt, fresh.SubmittedAt)
	}
	// 草稿：qty 条、占位码、状态、归属。
	drafts := qaR4DraftsOf(t, r, req.ID)
	if len(drafts) != 2 {
		t.Fatalf("草稿 %d 条, want 2", len(drafts))
	}
	for i, d := range drafts {
		wantCode := biz.PendingCodeOf(req.RequestNo, i+1)
		if d.ResourceCode != wantCode {
			t.Errorf("第 %d 条草稿码 = %q, want %q", i+1, d.ResourceCode, wantCode)
		}
		if !biz.IsPendingCode(d.ResourceCode) {
			t.Errorf("草稿码 %q 不是 PENDING 占位码", d.ResourceCode)
		}
		if d.CodeState != biz.CodeStatePending {
			t.Errorf("第 %d 条 code_state = %q, want pending", i+1, d.CodeState)
		}
		if d.CodeRequestID == nil || *d.CodeRequestID != req.ID {
			t.Errorf("第 %d 条 code_request_id = %v, want %d", i+1, d.CodeRequestID, req.ID)
		}
		if d.EquipNameCode != req.EquCode || d.EquipPositionCode != req.EquPositionCode {
			t.Errorf("第 %d 条草稿两码 = %q/%q, want %q/%q",
				i+1, d.EquipNameCode, d.EquipPositionCode, req.EquCode, req.EquPositionCode)
		}
		if d.EquipPosition != biz.SeededDictName(biz.DictTypeEquPosition, req.EquPositionCode) {
			t.Errorf("第 %d 条 equip_position = %q, want 字典名 %q",
				i+1, d.EquipPosition, biz.SeededDictName(biz.DictTypeEquPosition, req.EquPositionCode))
		}
		if d.LifecycleState != mechops.LifecyclePlanning {
			t.Errorf("第 %d 条 lifecycle_state = %q, want planning（未赋码不该进在役）", i+1, d.LifecycleState)
		}
		if d.Dom != req.Dom {
			t.Errorf("第 %d 条 dom = %q, want %q", i+1, d.Dom, req.Dom)
		}
	}
}

func TestQAR4SubmitAtomicFromRejectedKeepsDrafts(t *testing.T) {
	r, ctx := qaR4DB(t)
	// rejected 的正常形状：草稿还在（驳回后等重提）。
	req := qaR4NewReq(t, r, biz.CodeRequestRejected, 2)
	if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	before := qaR4DraftsOf(t, r, req.ID)
	if len(before) != 2 {
		t.Fatalf("前置草稿 %d 条, want 2", len(before))
	}

	out, err := r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom())
	if err != nil {
		t.Fatalf("SubmitCodeRequestAtomic(rejected): %v", err)
	}
	if out.Status != biz.CodeRequestSubmitted {
		t.Errorf("status = %q, want submitted", out.Status)
	}
	after := qaR4DraftsOf(t, r, req.ID)
	if len(after) != 2 {
		t.Fatalf("草稿 %d 条, want 2", len(after))
	}
	// 重提必须复用既有草稿（换一批等于把占位码重发一遍）。
	for i := range after {
		if after[i].ID != before[i].ID {
			t.Errorf("第 %d 条草稿 id %d → %d（rejected 重提应复用既有草稿）",
				i+1, before[i].ID, after[i].ID)
		}
		if after[i].ResourceCode != before[i].ResourceCode {
			t.Errorf("第 %d 条草稿码被改了：%q → %q", i+1, before[i].ResourceCode, after[i].ResourceCode)
		}
	}
	if got := qaR4PendingOf(t, r, req.ID); got != 2 {
		t.Errorf("pending = %d, want 2", got)
	}
}

// ---------------------------------------------------------------------------
// ② 形态 B：qty 在调用前被改过 → 用事务内读到的最新 qty
// ---------------------------------------------------------------------------

func TestQAR4SubmitAtomicUsesFreshQty(t *testing.T) {
	r, ctx := qaR4DB(t)

	t.Run("qty 2 → 3：补到 3 条", func(t *testing.T) {
		req := qaR4NewReq(t, r, biz.CodeRequestDraft, 2)
		// 模拟"biz 读到 qty=2 之后、提交之前"，有人把 qty 改成了 3（PATCH）。
		if err := r.ctx(ctx).Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
			Update("qty", 3).Error; err != nil {
			t.Fatalf("bump qty: %v", err)
		}
		out, err := r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom())
		if err != nil {
			t.Fatalf("SubmitCodeRequestAtomic: %v", err)
		}
		if out.Qty != 3 {
			t.Errorf("返回 qty = %d, want 3（必须用事务内读到的行）", out.Qty)
		}
		if got := qaR4PendingOf(t, r, req.ID); got != 3 {
			t.Errorf("pending = %d, want 3（形态 B：单说 3 个号、台账就得有 3 条草稿）", got)
		}
	})

	t.Run("qty 3 → 1：砍到 1 条", func(t *testing.T) {
		req := qaR4NewReq(t, r, biz.CodeRequestRejected, 3)
		if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
			t.Fatalf("EnsureCodeDrafts: %v", err)
		}
		if got := qaR4PendingOf(t, r, req.ID); got != 3 {
			t.Fatalf("前置 pending = %d, want 3", got)
		}
		if err := r.ctx(ctx).Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
			Update("qty", 1).Error; err != nil {
			t.Fatalf("shrink qty: %v", err)
		}
		if _, err := r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom()); err != nil {
			t.Fatalf("SubmitCodeRequestAtomic: %v", err)
		}
		if got := qaR4PendingOf(t, r, req.ID); got != 1 {
			t.Errorf("pending = %d, want 1（多删）", got)
		}
		// 留哪一条：id 最小的那一条（与 EnsureCodeDrafts 同口径 = 赋码顺序）。
		drafts := qaR4DraftsOf(t, r, req.ID)
		if len(drafts) != 1 || drafts[0].ResourceCode != biz.PendingCodeOf(req.RequestNo, 1) {
			t.Errorf("留下的草稿 = %+v, want 第 1 条占位码", drafts)
		}
	})
}

// ---------------------------------------------------------------------------
// ③ 非法状态：409 且一个字段都不写（连草稿都不对齐）
// ---------------------------------------------------------------------------

func TestQAR4SubmitAtomicRejectsInvalidStatusWithoutWriting(t *testing.T) {
	r, ctx := qaR4DB(t)
	cases := []struct {
		name   string
		status string
	}{
		{"已 submitted", biz.CodeRequestSubmitted},
		{"已 approved", biz.CodeRequestApproved},
		{"已 cancelled", biz.CodeRequestCancelled},
		{"脏值", "legacy_state"},
		{"空串", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := qaR4NewReq(t, r, biz.CodeRequestDraft, 2)
			// 状态用原始 UPDATE 钉成目标值（status 列有 default:draft，Create 时
			// 零值会被省略 —— 包括"空串"那一档）。
			if err := r.ctx(ctx).Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
				UpdateColumn("status", c.status).Error; err != nil {
				t.Fatalf("pin status %q: %v", c.status, err)
			}
			// 造一条"已经挂在那"的 pending 草稿：非法状态的提交**一条都不能动它**。
			reqID := req.ID
			seed := &mechops.Resource{
				ResourceCode: biz.PendingCodeOf(req.RequestNo, 1),
				Name:         "既有草稿", ResourceType: req.EquCode,
				SiteCode: "ST-T01", SectionCode: "SEC-1", Dom: req.Dom,
				Status: mechops.StatusUnknown, LifecycleState: mechops.LifecyclePlanning,
				CodeState: biz.CodeStatePending, CodeRequestID: &reqID,
				LabelsJSON: "[]", PropsJSON: "{}",
			}
			if err := r.ctx(ctx).Create(seed).Error; err != nil {
				t.Fatalf("seed draft: %v", err)
			}
			pre := qaR4RawReq(t, r, req.ID)
			if pre.Status != c.status {
				t.Fatalf("夹具前提不成立：库里 status = %q, want %q", pre.Status, c.status)
			}

			out, err := r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom())
			if err == nil {
				t.Fatalf("状态 %q 竟然提交成功了（out=%+v）", c.status, out)
			}
			if out != nil {
				t.Errorf("失败时不该返回行：%+v", out)
			}
			if !errors.Is(err, errs.ErrConflict) {
				t.Errorf("err = %v, want errors.Is errs.ErrConflict（biz 靠它收敛成 409 状态错）", err)
			}
			if errors.Is(err, errs.ErrNotFound) {
				t.Errorf("err = %v：把「状态不符」报成了 404", err)
			}
			post := qaR4RawReq(t, r, req.ID)
			if post.Status != pre.Status {
				t.Errorf("status 被改了：%q → %q（非法状态必须一个字段都不写）", pre.Status, post.Status)
			}
			if post.SubmittedAt != nil {
				t.Errorf("submitted_at 被写了：%v", post.SubmittedAt)
			}
			if !post.UpdatedAt.Equal(pre.UpdatedAt) {
				t.Errorf("updated_at 被改了：%v → %v", pre.UpdatedAt, post.UpdatedAt)
			}
			if post.Purpose != pre.Purpose || post.Qty != pre.Qty {
				t.Errorf("别的字段也被改了：%+v → %+v", pre, post)
			}
			// 草稿：既有那条不动，也不许补出第二条（连对齐都不做）。
			drafts := qaR4DraftsOf(t, r, req.ID)
			if len(drafts) != 1 {
				t.Errorf("草稿 %d 条, want 1（非法状态连草稿都不该对齐）", len(drafts))
			} else if drafts[0].ID != seed.ID || drafts[0].CodeState != biz.CodeStatePending {
				t.Errorf("既有草稿被动了：%+v", drafts[0])
			}
		})
	}
}

// ---------------------------------------------------------------------------
// ④ 单不存在 / 参数校验
// ---------------------------------------------------------------------------

func TestQAR4SubmitAtomicParamsAndNotFound(t *testing.T) {
	r, ctx := qaR4DB(t)

	t.Run("单不存在 → ErrNotFound（不是冲突、不造草稿）", func(t *testing.T) {
		const ghost = 987654
		_, err := r.SubmitCodeRequestAtomic(ctx, ghost, qaR4SubmitAllowedFrom())
		if err == nil {
			t.Fatal("不存在的单竟然提交成功了")
		}
		if !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("err = %v, want errors.Is errs.ErrNotFound", err)
		}
		if errors.Is(err, errs.ErrConflict) {
			t.Errorf("err = %v：「不存在」不该报成冲突（biz 会拿它去重读状态）", err)
		}
		var n int64
		if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("code_request_id = ?", ghost).
			Count(&n).Error; err != nil {
			t.Fatalf("count drafts: %v", err)
		}
		if n != 0 {
			t.Errorf("给一张不存在的单造了 %d 条草稿", n)
		}
	})

	t.Run("id=0 → ErrInvalid", func(t *testing.T) {
		if _, err := r.SubmitCodeRequestAtomic(ctx, 0, qaR4SubmitAllowedFrom()); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("err = %v, want errors.Is errs.ErrInvalid", err)
		}
	})

	t.Run("allowedFrom 为空 → ErrInvalid（不能当成「什么都允许」）", func(t *testing.T) {
		req := qaR4NewReq(t, r, biz.CodeRequestDraft, 1)
		if _, err := r.SubmitCodeRequestAtomic(ctx, req.ID, nil); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("err = %v, want errors.Is errs.ErrInvalid", err)
		}
		if further := qaR4RawReq(t, r, req.ID); further.Status != biz.CodeRequestDraft {
			t.Errorf("参数非法却把状态改了：%q", further.Status)
		}
		if got := qaR4PendingOf(t, r, req.ID); got != 0 {
			t.Errorf("参数非法却造了 %d 条草稿", got)
		}
	})
}

// ---------------------------------------------------------------------------
// ⑤ 事务内失败整单回滚
// ---------------------------------------------------------------------------

// TestQAR4SubmitAtomicRollsBackWhenDraftFails 草稿建到一半撞唯一键（uk_res_code）
// → 整单回滚：状态回 draft、submitted_at 不写、**第一条草稿也不残留**。
func TestQAR4SubmitAtomicRollsBackWhenDraftFails(t *testing.T) {
	r, ctx := qaR4DB(t)
	req := qaR4NewReq(t, r, biz.CodeRequestDraft, 2)

	// 把第 2 条占位码先占住（模拟"有人手写过这个占位码"的唯一键冲突）。
	occupied := qaR4SeedRes(t, r, &mechops.Resource{
		ResourceCode: biz.PendingCodeOf(req.RequestNo, 2),
		Name:         "占位码已被占", Dom: req.Dom,
	})
	pre := qaR4RawReq(t, r, req.ID)

	out, err := r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom())
	if err == nil {
		t.Fatalf("撞唯一键竟然提交成功（out=%+v）", out)
	}
	if out != nil {
		t.Errorf("失败时不该返回行：%+v", out)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict（撞键要能被 biz 收敛成 409）", err)
	}
	post := qaR4RawReq(t, r, req.ID)
	if post.Status != biz.CodeRequestDraft {
		t.Errorf("回滚后 status = %q, want draft", post.Status)
	}
	if post.SubmittedAt != nil {
		t.Errorf("回滚后 submitted_at 被写了：%v", post.SubmittedAt)
	}
	if !post.UpdatedAt.Equal(pre.UpdatedAt) {
		t.Errorf("回滚后 updated_at 被改了：%v → %v", pre.UpdatedAt, post.UpdatedAt)
	}
	// 关键：第 1 条草稿（本该建成功的那条）也不许残留 —— 一个事务要么全成要么全不成。
	if got := qaR4PendingOf(t, r, req.ID); got != 0 {
		t.Errorf("回滚后仍挂 %d 条 pending 草稿（事务没回滚干净）", got)
	}
	if drafts := qaR4DraftsOf(t, r, req.ID); len(drafts) != 0 {
		t.Errorf("回滚后草稿 %d 条, want 0", len(drafts))
	}
	// 被占的那一行一个字都没被改。
	still := qaR4Reload(t, r, occupied)
	if still.Name != "占位码已被占" {
		t.Errorf("被占行被改了：%+v", still)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 重复提交不二次写 submitted_at
// ---------------------------------------------------------------------------

func TestQAR4SubmitAtomicSecondCallIsConflict(t *testing.T) {
	r, ctx := qaR4DB(t)
	req := qaR4NewReq(t, r, biz.CodeRequestDraft, 1)
	first, err := r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom())
	if err != nil {
		t.Fatalf("第一次 SubmitCodeRequestAtomic: %v", err)
	}
	if first.SubmittedAt == nil {
		t.Fatal("第一次提交没有 submitted_at")
	}
	firstAt := *first.SubmittedAt

	// 时间过去一点再提交一次：submitted_at 不许被刷新。
	time.Sleep(2 * time.Millisecond)
	if _, err := r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom()); err == nil {
		t.Fatal("已 submitted 的单第二次提交竟然成功")
	} else if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("第二次 err = %v, want errors.Is errs.ErrConflict", err)
	}
	post := qaR4RawReq(t, r, req.ID)
	if post.SubmittedAt == nil || !post.SubmittedAt.Equal(firstAt) {
		t.Errorf("submitted_at 被二次写了：%v → %v", firstAt, post.SubmittedAt)
	}
	if got := qaR4PendingOf(t, r, req.ID); got != 1 {
		t.Errorf("pending = %d, want 1（重复提交不该多造草稿）", got)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 并发 cancel-vs-submit
// ---------------------------------------------------------------------------

// TestQAR4SubmitAtomicRaceWithCancel 12 轮真库并发。
//
// 不变式（比现象更本质）：
//
//	submitted ⇒ 名下 pending == qty（提交了就该有 qty 条草稿）
//	cancelled ⇒ 名下 pending == 0（取消了就该一条不留）
//	任何一方都不许把终态"复活"（状态只会是 submitted 或 cancelled 之一）
//
// 旧的两步实现会在这里产出「cancelled + pending 的孤儿」（形态 A）。
func TestQAR4SubmitAtomicRaceWithCancel(t *testing.T) {
	db := codeRequestTestDB(t)
	r := New(db)
	ctx := context.Background()

	const rounds = 12
	const qty = 2
	checked, badShape := 0, 0
	for round := 0; round < rounds; round++ {
		req := qaR4NewReq(t, r, biz.CodeRequestDraft, qty)

		var wg sync.WaitGroup
		var subErr, canErr error
		start := make(chan struct{})
		wg.Add(2)
		// 两个方向都要压到：偶数轮拖 cancel（submit 先），奇数轮拖 submit（cancel 先）。
		// 只压一个方向的话，"cancelled ⇒ pending=0" 这条不变式可以靠"取消总在后面"
		// 侥幸通过，而形态 A 的窗口恰恰在另一个方向上。
		cancelDelay := time.Duration(0)
		submitDelay := time.Duration(0)
		if round%2 == 0 {
			cancelDelay = time.Duration(round%3) * time.Millisecond
		} else {
			submitDelay = time.Duration((round%3)+1) * time.Millisecond
		}
		go func() {
			defer wg.Done()
			<-start
			if submitDelay > 0 {
				time.Sleep(submitDelay)
			}
			_, subErr = r.SubmitCodeRequestAtomic(ctx, req.ID, qaR4SubmitAllowedFrom())
		}()
		go func() {
			defer wg.Done()
			<-start
			if cancelDelay > 0 {
				time.Sleep(cancelDelay)
			}
			canErr = r.CancelCodeRequestAtomic(ctx, req.ID, qaR4CancelAllowedFrom())
		}()
		close(start)
		wg.Wait()

		// 允许的返回：nil 或 ErrConflict（SQLite 的锁等待也是包装成 ErrConflict 的）。
		for who, e := range map[string]error{"submit": subErr, "cancel": canErr} {
			if e == nil {
				continue
			}
			if !errors.Is(e, errs.ErrConflict) {
				if strings.Contains(strings.ToLower(e.Error()), "lock") {
					t.Logf("round %d: %s 遇到 sqlite 锁等待：%v", round, who, e)
					continue
				}
				t.Fatalf("round %d: %s 返回意料外的错误：%v", round, who, e)
			}
		}
		// 注意：**两者都返回 nil 是合法的** —— 取消允许从 submitted 发起，
		// 所以「submit 先成功、cancel 后成功」的顺序下两个 nil 是正确结果
		// （终态 cancelled + pending 0，由下面的不变式兜住）。
		// 反向不可能：cancel 成功后 submit 必须 409（draft 已不在 allowedFrom 里）。
		if canErr == nil && subErr == nil {
			t.Logf("round %d: submit 与 cancel 都成功（顺序 = submit → cancel）", round)
		}

		fresh := qaR4RawReq(t, r, req.ID)
		pending := qaR4PendingOf(t, r, req.ID)
		switch fresh.Status {
		case biz.CodeRequestSubmitted:
			if pending != qty {
				badShape++
				t.Errorf("round %d: submitted 但 pending = %d, want %d（形态 A 的孪生：单说提交了、台账缺草稿）",
					round, pending, qty)
			}
			if fresh.SubmittedAt == nil {
				t.Errorf("round %d: submitted 但没有 submitted_at", round)
			}
		case biz.CodeRequestCancelled:
			if pending != 0 {
				badShape++
				t.Errorf("round %d: cancelled 但仍有 %d 条 pending 草稿（形态 A 的孤儿）", round, pending)
			}
		default:
			badShape++
			t.Errorf("round %d: 状态 = %q, want submitted 或 cancelled", round, fresh.Status)
		}
		checked++
	}
	t.Logf("并发不变式检查：%d/%d 轮通过，badShape=%d", checked, rounds, badShape)
	if checked != rounds {
		t.Errorf("只检查了 %d/%d 轮", checked, rounds)
	}
}
