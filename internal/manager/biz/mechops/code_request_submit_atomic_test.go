package mechops

// ---------------------------------------------------------------------------
// r4 / Submit 原子化的**用例层**验证（替身，不碰数据库）
//
// 这一组只回答四件事（落库语义在 store/code_request_submit_atomic_test.go）：
//
//	① 仓库**有** CodeRequestSubmitter 时，提交走一步做完的那条路 —— 不调
//	   EnsureCodeDrafts + UpdateCodeRequestIfStatus 两步，也不盲写
//	② store 侧 409（并发取消/审批把单改了）→ biz 重读状态、收敛成专属哨兵
//	   ErrCodeRequestState（不是笼统的 mechops.conflict）
//	③ 仓库**没有**那个能力（替身/降级）→ 退回旧两步，行为与今天一致
//	④ 前置判定顺序不变：字典缺码 / 状态不可迁移 → 一个 store 写调用都不发
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// codeRequestSubmitFake 在 codeRequestFakeRepo 之上补上"提交一步做完"的能力。
//
// 为什么用嵌入而不是给原替身加方法：原替身**故意不实现**这个可选能力（它要
// 继续测降级路径），两种形态都要有用例。
type codeRequestSubmitFake struct {
	*codeRequestFakeRepo
	submitCalls int
	// submitHook 在每次 SubmitCodeRequestAtomic 的**开头**被调用（call 从 1 起），
	// 用来模拟"竞争方在这之前把单改了"。
	submitHook func(call int)
}

func (f *codeRequestSubmitFake) SubmitCodeRequestAtomic(_ context.Context, id uint64,
	allowedFrom []string) (*mechops.CodeRequest, error) {
	f.submitCalls++
	if f.submitHook != nil {
		f.submitHook(f.submitCalls)
	}
	// 照抄 store 的语义：状态不在 allowedFrom → ErrConflict；否则对齐草稿 + CAS。
	cur, ok := f.requests[id]
	if !ok {
		return nil, fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	if !qaFakeInSlice(cur.Status, allowedFrom) {
		return nil, fmt.Errorf("%w: code request %s is %s（不在 %v 里）",
			errs.ErrConflict, cur.RequestNo, cur.Status, allowedFrom)
	}
	if _, _, err := f.codeRequestFakeRepo.EnsureCodeDrafts(context.Background(), cur); err != nil {
		return nil, err
	}
	now := time.Now()
	cur.Status = CodeRequestSubmitted
	cur.SubmittedAt = &now
	cp := *cur
	return &cp, nil
}

// submitAtomicHarness 是一套"仓库带提交能力"的装配 + scope。
type submitAtomicHarness struct {
	svc     *Service
	repo    *codeRequestFakeRepo
	submit  *codeRequestSubmitFake
	section Scope
	admin   Scope
}

func newSubmitAtomicHarness(t *testing.T) *submitAtomicHarness {
	t.Helper()
	repo := newCodeRequestFakeRepo()
	submit := &codeRequestSubmitFake{codeRequestFakeRepo: repo}
	res := newCodeRequestFakeResources()
	sites := &codeRequestFakeSites{sites: []*mechops.Site{
		{ID: 11, SiteCode: "ST-T01", NameZh: "蜀山隧道", Dom: crDomA, SectionCode: "SEC-1"},
	}}
	svc := New(Options{
		Config:       Config{Enabled: true},
		CodeRequests: submit,
		Resources:    res,
		Sites:        sites,
		Status:       &codeRequestStatusFake{},
	})
	return &submitAtomicHarness{
		svc: svc, repo: repo, submit: submit,
		admin:   Scope{UserID: 100, UserName: "管理员", Role: RoleAdmin, Domains: []string{crDomA, crDomB}},
		section: Scope{UserID: 200, UserName: "路段管理员", Role: RoleSection, Domains: []string{crDomA}},
	}
}

// newDraft 建一张 qty 条草稿的申请单（XT5 / SB010 / ST-T01，内容不影响本轮断言）。
func (h *submitAtomicHarness) newDraft(t *testing.T, qty int) *CodeRequestView {
	t.Helper()
	q := qty
	v, err := h.svc.CreateCodeRequest(context.Background(), h.section, CodeRequestInput{
		Dom: crDomA, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: &q, Purpose: "隧道通风扩容",
	})
	if err != nil {
		t.Fatalf("CreateCodeRequest: %v", err)
	}
	return v
}

// ① 有 CodeRequestSubmitter → 走一步做完；不走两步。
func TestSubmitPrefersAtomicSubmitter(t *testing.T) {
	h := newSubmitAtomicHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, 2)

	// CreateCodeRequest 自己会对齐一次草稿（不影响口径，只记下来做对照）。
	ensureAtCreate := h.repo.ensureCalls

	v, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	if h.submit.submitCalls != 1 {
		t.Errorf("SubmitCodeRequestAtomic 调用 = %d 次, want 1", h.submit.submitCalls)
	}
	if h.repo.updateIfStatusCalls != 0 {
		t.Errorf("UpdateCodeRequestIfStatus 被调了 %d 次（有原子能力时不该再走两步）", h.repo.updateIfStatusCalls)
	}
	if h.repo.blindUpdateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）被调了 %d 次", h.repo.blindUpdateCalls)
	}
	if got := h.repo.ensureCalls - ensureAtCreate; got != 1 {
		// 那 1 次是替身的 SubmitCodeRequestAtomic 内部做的对齐（真实现是一个事务
		// 里做的）—— 关键是没有"biz 自己又调了一次"。
		t.Errorf("提交期间 EnsureCodeDrafts 增量 = %d, want 1（只在原子路径内部那一次）", got)
	}
	if v.Status != CodeRequestSubmitted {
		t.Errorf("status = %q, want submitted", v.Status)
	}
	if v.SubmittedAt == nil {
		t.Error("视图里 submitted_at 为空")
	}
	drafts, _ := h.repo.ListCodeDrafts(ctx, draft.ID)
	if len(drafts) != 2 {
		t.Errorf("草稿 = %d 条, want 2", len(drafts))
	}
}

// ② store 侧 409 → 重读状态 → 专属 409 状态错（From = 实际状态）。
func TestSubmitAtomicConflictConvergesToStateError(t *testing.T) {
	h := newSubmitAtomicHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, 1)

	// 竞争方在原子提交开始之前把单取消了 → 替身按 store 语义回 ErrConflict。
	h.submit.submitHook = func(call int) {
		if cur, ok := h.repo.requests[draft.ID]; ok {
			cur.Status = CodeRequestCancelled
		}
	}
	_, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if err == nil {
		t.Fatal("SubmitCodeRequest = nil, want 409 状态错")
	}
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want 命中 ErrCodeRequestState（不新造错误码）", err)
	}
	var stateErr *codeRequestStateError
	if !errors.As(err, &stateErr) {
		t.Fatalf("err 类型 = %T, want *codeRequestStateError", err)
	}
	if stateErr.From != CodeRequestCancelled {
		t.Errorf("From = %q, want %q（重读到的真实状态）", stateErr.From, CodeRequestCancelled)
	}
	if stateErr.To != CodeRequestSubmitted {
		t.Errorf("To = %q, want %q", stateErr.To, CodeRequestSubmitted)
	}
	// 被取消的单不许被"复活"，草稿也不许被补回来。
	if cur := h.repo.requests[draft.ID]; cur.Status != CodeRequestCancelled {
		t.Errorf("单状态被改成 %q, want 保持 cancelled", cur.Status)
	}
	if drafts, _ := h.repo.ListCodeDrafts(ctx, draft.ID); len(drafts) != 0 {
		t.Errorf("取消之后还留着 %d 条草稿", len(drafts))
	}
}

// ③ 没有那个能力（替身 / 降级）→ 退回旧两步，行为不变。
func TestSubmitFallsBackWithoutSubmitter(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 2)

	v, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("SubmitCodeRequest（降级两步）: %v", err)
	}
	if v.Status != CodeRequestSubmitted {
		t.Errorf("status = %q, want submitted", v.Status)
	}
	// 降级路径的指纹：带谓词的状态写入被调过（而不是原子能力）。
	if h.repo.updateIfStatusCalls == 0 {
		t.Error("降级路径没有走 UpdateCodeRequestIfStatus（那它就不是旧两步，也不是原子路径）")
	}
	if h.repo.blindUpdateCalls != 0 {
		t.Errorf("降级路径出现了盲写 %d 次（会被并发取消/审批覆盖）", h.repo.blindUpdateCalls)
	}
	drafts, _ := h.repo.ListCodeDrafts(ctx, draft.ID)
	if len(drafts) != 2 {
		t.Errorf("草稿 = %d 条, want 2", len(drafts))
	}
}

// ③ 附加：降级路径下并发取消仍收敛成 409 状态错（与 r3 的行为一致）。
func TestSubmitFallbackConflictConvergesToStateError(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	// 两次带谓词写入里，把单改成 cancelled（模拟竞争方在 Ensure 之后、CAS 之前取消）。
	h.repo.beforeCasWrite = func() {
		if cur, ok := h.repo.requests[draft.ID]; ok {
			cur.Status = CodeRequestCancelled
		}
	}
	_, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want 命中 ErrCodeRequestState", err)
	}
}

// ④ 前置判定顺序：字典缺码 / 状态不可迁移 → 一个 store 写调用都不发。
func TestSubmitAtomicPreconditionsGateBeforeWrite(t *testing.T) {
	h := newSubmitAtomicHarness(t)
	ctx := context.Background()

	t.Run("字典缺码 → ErrCodeDictMissing 且不提交", func(t *testing.T) {
		// 直接用一张码不在字典里的单（替身建单不校验字典，所以造得出来）。
		id := uint64(9001)
		h.repo.requests[id] = &mechops.CodeRequest{
			ID: id, RequestNo: "CR-20261218-9001", ApplicantID: 200, Dom: crDomA,
			SystemCode: "XT5", EquCode: "SB999", EquName: "不存在的码",
			EquPositionCode: "ST-T01", Qty: 1, Status: CodeRequestDraft,
			AssignedCodesJSON: "[]", AssignedResourceIDsJSON: "[]",
		}
		_, err := h.svc.SubmitCodeRequest(ctx, h.section, id)
		if !errors.Is(err, ErrCodeDictMissing) {
			t.Fatalf("err = %v, want ErrCodeDictMissing", err)
		}
		if h.submit.submitCalls != 0 {
			t.Errorf("字典都没过就调了 SubmitCodeRequestAtomic %d 次", h.submit.submitCalls)
		}
	})

	t.Run("状态不可迁移 → 状态错且不提交", func(t *testing.T) {
		draft := h.newDraft(t, 2)
		if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
			t.Fatalf("第一次提交: %v", err)
		}
		callsAfterFirst := h.submit.submitCalls
		// 第二次：状态已是 submitted，CanTransition(submitted → submitted) 为假。
		_, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
		if !errors.Is(err, ErrCodeRequestState) {
			t.Fatalf("重复提交 err = %v, want ErrCodeRequestState", err)
		}
		if h.submit.submitCalls != callsAfterFirst {
			t.Errorf("状态已不可迁移还调了原子提交（%d → %d 次）", callsAfterFirst, h.submit.submitCalls)
		}
	})

	t.Run("越权中心 → CODE_DOM_FORBIDDEN 且不提交", func(t *testing.T) {
		draft := h.newDraft(t, 1)
		other := Scope{UserID: 500, UserName: "别的中心", Role: RoleSection, Domains: []string{crDomB}}
		before := h.submit.submitCalls
		_, err := h.svc.SubmitCodeRequest(ctx, other, draft.ID)
		if !errors.Is(err, ErrCodeDomForbidden) {
			t.Fatalf("err = %v, want ErrCodeDomForbidden", err)
		}
		if h.submit.submitCalls != before {
			t.Errorf("越权调用居然发了 %d 次原子提交", h.submit.submitCalls-before)
		}
	})
}
