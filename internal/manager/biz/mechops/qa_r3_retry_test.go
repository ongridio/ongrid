package mechops

// ---------------------------------------------------------------------------
// r3 / QA O-2 的**独立**验收（QA）：赋码取号撞唯一键 → 重取号重试
//
// 症状（并发压测 ①）：取号在**事务外**（MaxResourceCodeSeq 读的是库里的现状），
// 两个并发审批会算出同一批号；输的一方撞 `uk_res_code`，整单回滚并返回 409
// `mechops.conflict`。回滚后草稿仍 pending、单仍 submitted —— 所以**重取号重试
// 是安全的**，而重试必须重新读号（拿同一个号再撞一次只是白跑）。
//
// docs/15 §5.2 / §5.5 的契约（本文件的断言对象）：
//
//	① 撞键 1 次 → 重试成功，且**号是重取的**（第二次的号 != 第一次的号）
//	② 连续 3 次撞键 → 返回 ErrCodeSeqConflict（errors.Is errs.ErrConflict，409）
//	③ 撞键以外的 ErrConflict（输掉竞争）→ **不重试**，收敛成 409 准确的
//	   code_request_state_invalid（只调 1 次 AssignCodesAndApprove）
//	④ 撞键以外的 ErrConflict 且状态仍是 submitted → 原样上抛（不退化成状态错）
//	⑤ ctx 已取消 → 立刻 ctx.Err()，不再重试
//	⑥ EnsureCodeDrafts 自己撞键 → 同样计入重试（下一轮就地复用草稿）
//	⑦ 真并发语义：同一张单两个 goroutine 审批 → 恰 1 个成功，另一个 409 状态错
//
// 替身是**自己的**（qaR3RetryRepo），不复用工程师的 codeRequestFakeRepo：
// 这里要能按"第几次调用"脚本化返回值与状态（uAssaign 撞键 / 竞争方抢先）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR3RetryRepo 是一个脚本化的 CodeRequestRepo：只有"审批赋码"这一条链路用到
// 的方法被实现（其余靠内嵌接口占位，调到了就是用例写错）。
type qaR3RetryRepo struct {
	CodeRequestRepo

	mu     sync.Mutex
	req    *mechops.CodeRequest
	drafts []*mechops.Resource

	// maxSeq 是"同前缀最大序号"。撞键时调用方（或 onAssign）会把它推高，
	// 模拟"并发方已经落库了那个号"。
	maxSeq      int
	maxSeqCalls int
	ensureCalls int
	assignCalls int

	// ensureScript 按调用序号（1 起）注入 EnsureCodeDrafts 的错误。
	ensureScript []error
	// onAssign 在 AssignCodesAndApprove 的**开头**被调用（call 从 1 起）；
	// 返回非 nil 时该次调用就以那个错误结束（不落库）。用例用它模拟
	// "并发方抢先撞键"与"别人把这张单批了"。
	onAssign func(r *qaR3RetryRepo, call int) error
	// onEnsure 在 EnsureCodeDrafts **返回之后**被调用：用来模拟"别人在这两次
	// 调用之间把这张单批完了"（草稿全部 approved、单 approved）。
	onEnsure func(r *qaR3RetryRepo, call int)
	// ensureBefore 在 EnsureCodeDrafts 的**开头**被调用（store 的"已结束的单不造
	// 草稿"守卫之前）：模拟竞争方正好在业务层读到 submitted 之后、Ensure 之前把单
	// 批完 / 取消（r52 孤儿草稿 QA-R3-02 的窗口）。
	ensureBefore func(r *qaR3RetryRepo, call int)
	// updateCalls 是 UpdateCodeRequest（**盲写**）被调用的次数（断言"没有盲写状态"）。
	updateCalls int
	// updateIfStatusCalls / cancelAtomicCalls 是可选能力 CodeRequestStatusWriter
	// （QA-R3-03 的 CAS 写）的调用次数 —— 断言"走的是 CAS 那条路"。
	updateIfStatusCalls int
	cancelAtomicCalls   int
	// onBeforeCancelAtomic 在 CancelCodeRequestAtomic 的 CAS 判断**之前**触发
	// （模拟"业务层读完状态之后、CAS 之前，别人把单批完了/取消了"）。
	onBeforeCancelAtomic func(r *qaR3RetryRepo)
	// onBeforeCASWrite 在 UpdateCodeRequestIfStatus 的 CAS 判断之前触发（同上）。
	onBeforeCASWrite func(r *qaR3RetryRepo)
	// nextDraftID 是 EnsureCodeDrafts 补造草稿时分配的新 id。
	nextDraftID uint64
	// getCalls 是 GetCodeRequest 的调用次数（断言"当轮收敛"而不是"再转一轮"）。
	getCalls int

	// assignedPerCall 留每次 AssignCodesAndApprove 收到的赋码入参（断言"取号变了"）。
	assignedPerCall [][]CodeAssignment
	// pendingDraftsAfter 是最后一次成功落库后草稿的状态快照（断言无孤儿）。
	approvedDrafts int
}

func qaR3NewRetryRepo(qty int) *qaR3RetryRepo {
	r := &qaR3RetryRepo{
		req: &mechops.CodeRequest{
			ID: 7, RequestNo: "CR-20261218-0007", Dom: qaR3DomA,
			SystemCode: "XT5", EquCode: "SB010", EquPositionCode: "ST-T01", Qty: qty,
			Status: CodeRequestSubmitted, ApplicantID: 500, Applicant: "申请人",
			AssignedCodesJSON: "[]", AssignedResourceIDsJSON: "[]",
		},
	}
	r.nextDraftID = uint64(qty) + 1
	for i := 0; i < qty; i++ {
		id := uint64(i + 1)
		reqID := r.req.ID
		r.drafts = append(r.drafts, &mechops.Resource{
			ID: id, ResourceCode: fmt.Sprintf("PENDING-%s-%02d", r.req.RequestNo, i+1),
			CodeState: CodeStatePending, CodeRequestID: &reqID, Dom: qaR3DomA,
			Name: "待赋码草稿", ResourceType: "tunnel_device",
		})
	}
	return r
}

func (r *qaR3RetryRepo) GetCodeRequest(_ context.Context, id uint64) (*mechops.CodeRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getCalls++
	if r.req == nil || r.req.ID != id {
		return nil, fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	cp := *r.req
	return &cp, nil
}

func (r *qaR3RetryRepo) EnsureCodeDrafts(_ context.Context, req *mechops.CodeRequest) ([]uint64, []string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCalls++
	call := r.ensureCalls
	if r.ensureBefore != nil {
		r.ensureBefore(r, call)
	}
	// store 的新守卫（a6cf8027 / QA-R3-02）：**已结束的单不造也不删草稿**。
	// 事务里先读一次申请单状态，approved / cancelled 直接返回 ErrConflict。
	if r.req != nil && (r.req.Status == CodeRequestApproved || r.req.Status == CodeRequestCancelled) {
		return nil, nil, fmt.Errorf(
			"%w: code request %s is already %s (no draft is created or removed)",
			errs.ErrConflict, req.RequestNo, r.req.Status)
	}
	if n := len(r.ensureScript); n > call-1 {
		if err := r.ensureScript[call-1]; err != nil {
			return nil, nil, err
		}
	}
	// 对齐（少补多删）——复刻 store 的幂等语义，这样"孤儿"才是真的可观察：
	// 已结束的单被挡住了，但仍然是 pending 的单会被补齐。
	qty := req.Qty
	if qty < 0 {
		qty = 0
	}
	if len(r.drafts) > qty {
		r.drafts = r.drafts[:qty]
	}
	for i := len(r.drafts); i < qty; i++ {
		id := r.nextDraftID
		r.nextDraftID++
		reqID := req.ID
		r.drafts = append(r.drafts, &mechops.Resource{
			ID: id, ResourceCode: fmt.Sprintf("PENDING-%s-%02d", req.RequestNo, i+1),
			CodeState: CodeStatePending, CodeRequestID: &reqID, Dom: req.Dom,
			Name: "待赋码草稿", ResourceType: "tunnel_device",
		})
	}
	ids := make([]uint64, 0, len(r.drafts))
	codes := make([]string, 0, len(r.drafts))
	for _, d := range r.drafts {
		ids = append(ids, d.ID)
		codes = append(codes, d.ResourceCode)
	}
	if r.onEnsure != nil {
		// 钩子在解锁后调用太麻烦：这里直接持锁调（钩子只改 r 的字段）。
		r.onEnsure(r, r.ensureCalls)
	}
	return ids, codes, nil
}

// CancelCodeRequestAtomic 复刻 store 的单事务 CAS 取消：状态不在 allowedFrom 里
// → `errs.ErrConflict`（不删草稿）；否则改状态并软删 pending 草稿（一个事务）。
func (r *qaR3RetryRepo) CancelCodeRequestAtomic(_ context.Context, id uint64, allowedFrom []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelAtomicCalls++
	if r.onBeforeCancelAtomic != nil {
		r.onBeforeCancelAtomic(r)
	}
	if r.req == nil || r.req.ID != id {
		return fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	if !qaR3InSlice(r.req.Status, allowedFrom) {
		return fmt.Errorf("%w: code request %d is %s, not cancellable", errs.ErrConflict, id, r.req.Status)
	}
	r.req.Status = CodeRequestCancelled
	kept := make([]*mechops.Resource, 0, len(r.drafts))
	for _, d := range r.drafts {
		if d.CodeState == CodeStatePending {
			continue // 软删 pending 草稿（同事务）
		}
		kept = append(kept, d)
	}
	r.drafts = kept
	return nil
}

// UpdateCodeRequestIfStatus 复刻 store 的带谓词写入：谓词不成立 → ErrConflict
// 且**一个字段都不写**。
func (r *qaR3RetryRepo) UpdateCodeRequestIfStatus(_ context.Context, req *mechops.CodeRequest, allowedFrom []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updateIfStatusCalls++
	if r.onBeforeCASWrite != nil {
		r.onBeforeCASWrite(r)
	}
	if r.req == nil || r.req.ID != req.ID {
		return fmt.Errorf("%w: code request %d", errs.ErrNotFound, req.ID)
	}
	if !qaR3InSlice(r.req.Status, allowedFrom) {
		return fmt.Errorf("%w: code request %s is no longer in %v", errs.ErrConflict, req.RequestNo, allowedFrom)
	}
	cp := *req
	r.req = &cp
	return nil
}

// qaR3InSlice 是"在不在这个名单里"的小工具。
func qaR3InSlice(s string, list []string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// UpdateCodeRequest 只是记账 + 覆盖（断言"没有盲写状态"用）。
func (r *qaR3RetryRepo) UpdateCodeRequest(_ context.Context, req *mechops.CodeRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updateCalls++
	cp := *req
	r.req = &cp
	return nil
}

func (r *qaR3RetryRepo) ListCodeDrafts(_ context.Context, _ uint64) ([]*mechops.Resource, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*mechops.Resource, 0, len(r.drafts))
	for _, d := range r.drafts {
		if d.CodeState != CodeStatePending {
			continue
		}
		cp := *d
		out = append(out, &cp)
	}
	return out, nil
}

func (r *qaR3RetryRepo) MaxResourceCodeSeq(_ context.Context, _ string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.maxSeqCalls++
	return r.maxSeq, nil
}

func (r *qaR3RetryRepo) ListDictVersions(context.Context, string) ([]*mechops.CodeDictVersion, error) {
	return nil, nil
}

// AssignCodesAndApprove 复刻 store 的两条 CAS（草稿 pending、申请单 submitted）
// 与 uk_res_code 撞键：任何一条不满足就是 409，撞键是 ErrCodeSeqConflict 哨兵。
func (r *qaR3RetryRepo) AssignCodesAndApprove(_ context.Context, req *mechops.CodeRequest, assignments []CodeAssignment) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.assignCalls++
	call := r.assignCalls
	r.assignedPerCall = append(r.assignedPerCall, append([]CodeAssignment{}, assignments...))
	if r.onAssign != nil {
		if err := r.onAssign(r, call); err != nil {
			return err
		}
	}
	// 申请单 CAS：status 必须还是 submitted。
	if r.req.Status != CodeRequestSubmitted {
		return fmt.Errorf("%w: code request %s is no longer submitted", errs.ErrConflict, req.RequestNo)
	}
	byID := map[uint64]*mechops.Resource{}
	for _, d := range r.drafts {
		byID[d.ID] = d
	}
	// 草稿 CAS + 唯一键：整单原子 —— 先校验全部，再统一落库（模拟事务回滚）。
	for _, a := range assignments {
		d, ok := byID[a.ResourceID]
		if !ok || d.CodeState != CodeStatePending {
			return fmt.Errorf("%w: draft resource %d is no longer pending", errs.ErrConflict, a.ResourceID)
		}
		for _, other := range r.drafts {
			if other.CodeState == CodeStateApproved && other.ResourceCode == a.Code {
				return fmt.Errorf("%w: resource code already taken (request %s)", ErrCodeSeqConflict, req.RequestNo)
			}
		}
	}
	for _, a := range assignments {
		d := byID[a.ResourceID]
		d.ResourceCode, d.CodeState = a.Code, CodeStateApproved
		d.EquipNameCode, d.EquipPositionCode = a.EquipNameCode, a.EquipPositionCode
		r.approvedDrafts++
	}
	cp := *req
	r.req = &cp
	return nil
}

// qaR3ApproveScope 是一个"本中心 A"的审批人（四眼原则：不能是申请人 500）。
func qaR3ApproveScope() Scope {
	return Scope{UserID: 900, UserName: "QA 审批人", Role: "member",
		Domains: []string{qaR3DomA}, MechopsRoles: map[string]string{qaR3DomA: RoleAdmin}}
}

// qaR3ApproveService 用给定替身装配一个最小 Service。
func qaR3ApproveService(repo *qaR3RetryRepo) *Service {
	return New(Options{Config: Config{Enabled: true}, CodeRequests: repo})
}

// --- ① 撞键一次后成功，且号是重取的 -----------------------------------------

func TestQAR3ApproveRetriesAndReassignsSeq(t *testing.T) {
	repo := qaR3NewRetryRepo(1)
	repo.onAssign = func(r *qaR3RetryRepo, call int) error {
		if call == 1 {
			// 并发方已经落库了 0001：它一落库，MaxResourceCodeSeq 立刻能看到。
			r.maxSeq = 1
			return fmt.Errorf("%w: resource code already taken", ErrCodeSeqConflict)
		}
		return nil
	}
	svc := qaR3ApproveService(repo)

	start := time.Now()
	view, err := svc.ApproveCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	if err != nil {
		t.Fatalf("撞键一次后就该重试成功：%v", err)
	}
	if repo.assignCalls != 2 {
		t.Errorf("AssignCodesAndApprove 调用 %d 次, want 2（首次撞键 + 一次重试）", repo.assignCalls)
	}
	// 重试**必须重取号**：两次调的号不能相同（同一个号重试只是再撞一次）。
	first := repo.assignedPerCall[0][0].Code
	second := repo.assignedPerCall[1][0].Code
	if first == second {
		t.Errorf("两次都赋了 %q —— 重试没有重取号（重试的意义就是拿新号）", first)
	}
	if first != "XT5-SB010-ST-T01-0001" || second != "XT5-SB010-ST-T01-0002" {
		t.Errorf("赋码 = %q → %q, want 0001 → 0002", first, second)
	}
	if repo.maxSeqCalls != 2 {
		t.Errorf("MaxResourceCodeSeq 调用 %d 次, want 2（每轮都重新读号）", repo.maxSeqCalls)
	}
	// 落库的结果用的是第二次的号，且申请单已 approved。
	if len(view.AssignedCodes) != 1 || view.AssignedCodes[0] != second {
		t.Errorf("AssignedCodes = %v, want [%s]", view.AssignedCodes, second)
	}
	if repo.req.Status != CodeRequestApproved {
		t.Errorf("status = %q, want approved", repo.req.Status)
	}
	if repo.approvedDrafts != 1 {
		t.Errorf("approved 草稿 %d 条, want 1", repo.approvedDrafts)
	}
	// 退避只有一轮（10ms + jitter），不该慢到秒级。
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("一次重试耗时 %v（退避应≤50ms）", d)
	}
}

// --- ② 连续 3 次撞键 → 409 语义（不新造错误码） ------------------------------

func TestQAR3ApproveExhaustsRetriesAndReturnsConflict(t *testing.T) {
	repo := qaR3NewRetryRepo(1)
	repo.onAssign = func(_ *qaR3RetryRepo, _ int) error {
		return fmt.Errorf("%w: resource code already taken", ErrCodeSeqConflict)
	}
	svc := qaR3ApproveService(repo)

	start := time.Now()
	_, err := svc.ApproveCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("连续撞键不该成功")
	}
	if repo.assignCalls != approveAssignAttempts {
		t.Errorf("AssignCodesAndApprove 调用 %d 次, want %d（常量 approveAssignAttempts）",
			repo.assignCalls, approveAssignAttempts)
	}
	if !errors.Is(err, ErrCodeSeqConflict) {
		t.Errorf("err = %v, want ErrCodeSeqConflict", err)
	}
	// 409 语义：既是内部哨兵，也命中通用 ErrConflict（mapError 落到既有
	// 409 mechops.conflict —— 不新造客户端错误码）。
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict（→ 409 mechops.conflict）", err)
	}
	if errors.Is(err, errs.ErrForbidden) || errors.Is(err, errs.ErrInvalid) {
		t.Errorf("err = %v 落到了 403/400（撞键是 409）", err)
	}
	// 重试耗尽后单仍是 submitted、草稿仍 pending（每轮都在最后一刻才失败）。
	if repo.req.Status != CodeRequestSubmitted {
		t.Errorf("status = %q, want submitted（失败路径不该改状态）", repo.req.Status)
	}
	for _, d := range repo.drafts {
		if d.CodeState != CodeStatePending {
			t.Errorf("草稿 %d 的 code_state = %q, want pending", d.ID, d.CodeState)
		}
	}
	// 两次退避：下界 2×10ms（jitter 只会更大），上界给足余量。
	if elapsed < 2*approveRetryMinDelay {
		t.Errorf("耗时 %v < 2×%v：两次重试之间的退避没有走", elapsed, approveRetryMinDelay)
	}
}

// --- ③ 输掉竞争（非撞键的 ErrConflict）→ 只调 1 次，收敛成状态错 ---------------

func TestQAR3ApproveLostRaceDoesNotRetry(t *testing.T) {
	repo := qaR3NewRetryRepo(1)
	repo.onAssign = func(r *qaR3RetryRepo, _ int) error {
		// 另一个审批赢了：单变成 approved，本次拿到的是普通 409（不是撞键哨兵）。
		r.req.Status = CodeRequestApproved
		return fmt.Errorf("%w: code request %s is no longer submitted", errs.ErrConflict, r.req.RequestNo)
	}
	svc := qaR3ApproveService(repo)

	start := time.Now()
	_, err := svc.ApproveCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("输掉竞争不该成功")
	}
	if repo.assignCalls != 1 {
		t.Errorf("AssignCodesAndApprove 调用 %d 次, want 1（非撞键冲突不重试）", repo.assignCalls)
	}
	// 收敛成准确的 409：code_request_state_invalid（From/To 都是 approved）。
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError", err, err)
	}
	if se.From != CodeRequestApproved || se.To != CodeRequestApproved {
		t.Errorf("state error = {from:%q, to:%q}, want {approved, approved}", se.From, se.To)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict（409）", err)
	}
	// 不重试 → 不该有退避等待。
	if elapsed > approveRetryMinDelay {
		t.Errorf("耗时 %v：非撞键冲突不该退避", elapsed)
	}
}

// --- ④ 非撞键的 ErrConflict 且状态仍是 submitted → 原样上抛 -------------------

func TestQAR3ApproveOtherConflictSurfacesAsIs(t *testing.T) {
	repo := qaR3NewRetryRepo(1)
	boom := fmt.Errorf("%w: draft resource 1 is no longer pending", errs.ErrConflict)
	repo.onAssign = func(_ *qaR3RetryRepo, _ int) error { return boom }
	svc := qaR3ApproveService(repo)

	_, err := svc.ApproveCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	if err == nil {
		t.Fatal("冲突不该成功")
	}
	if repo.assignCalls != 1 {
		t.Errorf("AssignCodesAndApprove 调用 %d 次, want 1", repo.assignCalls)
	}
	var se *codeRequestStateError
	if errors.As(err, &se) {
		t.Fatalf("err = %v 被错报成 code_request_state_invalid（单还是 submitted，状态没错）", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
	}
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want 原样上抛 %v", err, boom)
	}
}

// --- ⑤ ctx 已取消 → 立即返回 ctx.Err() --------------------------------------

func TestQAR3ApproveRetryRespectsContext(t *testing.T) {
	repo := qaR3NewRetryRepo(1)
	repo.onAssign = func(_ *qaR3RetryRepo, _ int) error {
		return fmt.Errorf("%w: resource code already taken", ErrCodeSeqConflict)
	}
	svc := qaR3ApproveService(repo)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := svc.ApproveCodeRequest(ctx, qaR3ApproveScope(), repo.req.ID)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled（退避必须尊重 ctx）", err)
	}
	if repo.assignCalls != 1 {
		t.Errorf("AssignCodesAndApprove 调用 %d 次, want 1（ctx 已取消就不再打库）", repo.assignCalls)
	}
	if elapsed > 2*approveRetryMinDelay {
		t.Errorf("耗时 %v：ctx 已取消时不该真的睡完退避", elapsed)
	}
}

// --- ⑥ EnsureCodeDrafts 自己撞键同样计入重试 ---------------------------------

func TestQAR3ApproveRetriesWhenEnsureDraftsCollides(t *testing.T) {
	repo := qaR3NewRetryRepo(1)
	repo.ensureScript = []error{
		fmt.Errorf("%w: duplicate key (PENDING placeholder)", errs.ErrConflict),
		nil,
	}
	svc := qaR3ApproveService(repo)

	view, err := svc.ApproveCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts 撞键应计入重试：%v", err)
	}
	if repo.ensureCalls != 2 {
		t.Errorf("EnsureCodeDrafts 调用 %d 次, want 2", repo.ensureCalls)
	}
	if repo.assignCalls != 1 {
		t.Errorf("AssignCodesAndApprove 调用 %d 次, want 1（第二轮才成功）", repo.assignCalls)
	}
	if len(view.AssignedCodes) != 1 {
		t.Errorf("AssignedCodes = %v, want 1 条", view.AssignedCodes)
	}
}

// --- ⑧ 确定性复现：EnsureCodeDrafts 与 ListCodeDrafts 之间输掉竞争 ------------
//
// ⚠️ 这一条目前是**红**的（缺陷 QA-R3-01，已按 Round 1 的规则回报工程师）：
//
//	ListCodeDrafts 返回 0 条 pending 时，biz 直接给 400 invalid（"has no pending
//	draft to assign"），而那个 0 条的成因正是"别人刚把这张单批完了" —— 该报的是
//	409 code_request_state_invalid（docs/15 §5.2 的「输掉竞争的一律收敛为 409」
//	与 §5.3 ①「其余 7 个 409」）。
//
// 最小复现（确定性，无 goroutine）：EnsureCodeDrafts 成功后把单与草稿都改成已批，
// ListCodeDrafts 于是返回 0。修法见回报（在 len(drafts)==0 处先复查单状态，
// 与 ErrConflict 分支同一形状的 3 行）。
func TestQAR3ApproveDraftGoneRaceConvergesToStateError(t *testing.T) {
	repo := qaR3NewRetryRepo(1)
	repo.onEnsure = func(r *qaR3RetryRepo, call int) {
		if call != 1 {
			return
		}
		// 竞争方在这一瞬提交了审批：单 approved、草稿 approved（不再 pending）。
		r.req.Status = CodeRequestApproved
		for _, d := range r.drafts {
			d.CodeState = CodeStateApproved
			d.ResourceCode = "XT5-SB010-ST-T01-0001"
		}
	}
	svc := qaR3ApproveService(repo)

	_, err := svc.ApproveCodeRequest(context.Background(), qaR3ApproveScope(), repo.req.ID)
	if err == nil {
		t.Fatal("单已被批过，不该成功")
	}
	if errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v：输掉竞争被报成 400 invalid（「has no pending draft to assign」），"+
			"该报 409 code_request_state_invalid", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError（409 状态错）", err, err)
	}
	if se.From != CodeRequestApproved {
		t.Errorf("state error From = %q, want %q", se.From, CodeRequestApproved)
	}
}

// --- ⑦ 并发语义：同一张单两个 goroutine 审批，只 1 个成功 ---------------------

func TestQAR3ApproveConcurrentOnlyOneWins(t *testing.T) {
	repo := qaR3NewRetryRepo(1)
	svc := qaR3ApproveService(repo)
	sc := qaR3ApproveScope()

	const workers = 4
	// 先取 id：goroutine 里直接读 repo.req.ID 会与胜者的 AssignCodesAndApprove
	// 写 r.req（切指针）构成 DATA RACE（r5 全包 -race 抓到，qa_r3_retry_test.go:591）。
	reqID := repo.req.ID
	start := make(chan struct{})
	errsCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.ApproveCodeRequest(context.Background(), sc, reqID)
			errsCh <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errsCh)

	ok, conflicts, other := 0, 0, 0
	for err := range errsCh {
		switch {
		case err == nil:
			ok++
		case errors.As(err, new(*codeRequestStateError)),
			errors.Is(err, ErrCodeSeqConflict),
			errors.Is(err, errs.ErrConflict):
			conflicts++
		default:
			other++
			t.Errorf("意料外的错误（5xx 级 / 非 409 语义）：%v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("成功 %d 个, want 恰 1 个（%d 个并发审批同一张单）", ok, workers)
	}
	if conflicts != workers-1 {
		t.Errorf("409 个数 = %d, want %d", conflicts, workers-1)
	}
	if other != 0 {
		t.Errorf("其它错误 %d 个, want 0", other)
	}
	// 无重复码 + 无孤儿 pending 草稿。
	if repo.req.Status != CodeRequestApproved {
		t.Errorf("status = %q, want approved", repo.req.Status)
	}
	codes := map[string]int{}
	for _, d := range repo.drafts {
		if d.CodeState == CodeStatePending {
			t.Errorf("草稿 %d 仍是 pending（孤儿草稿）", d.ID)
		}
		if d.CodeState == CodeStateApproved {
			codes[d.ResourceCode]++
		}
	}
	if len(codes) != 1 {
		t.Errorf("approved 草稿 = %v, want 恰 1 条（qty=1）", codes)
	}
	for code, n := range codes {
		if n != 1 {
			t.Errorf("码 %s 被赋了 %d 次（重复码）", code, n)
		}
	}
}

// TestQAR3ErrCodeSeqConflictIsAnInternalSentinel：哨兵本身的语义。
//
// 它是**内部**谓词，不是客户端错误码：`Is` 同时命中 errs.ErrConflict（→ 既有
// 409 mechops.conflict）与自身。包一层 %w 之后两条都还得判得中（store 就是
// 用 fmt.Errorf("%w: …", biz.ErrCodeSeqConflict) 返回的）。
func TestQAR3ErrCodeSeqConflictIsAnInternalSentinel(t *testing.T) {
	if !errors.Is(ErrCodeSeqConflict, errs.ErrConflict) {
		t.Error("ErrCodeSeqConflict 必须命中 errs.ErrConflict（否则 mapError 会给 500）")
	}
	wrapped := fmt.Errorf("%w: resource code already taken (request CR-1)", ErrCodeSeqConflict)
	if !errors.Is(wrapped, ErrCodeSeqConflict) {
		t.Error("包一层之后 errors.Is(ErrCodeSeqConflict) 必须仍然为真")
	}
	if !errors.Is(wrapped, errs.ErrConflict) {
		t.Error("包一层之后 errors.Is(errs.ErrConflict) 必须仍然为真")
	}
	if errors.Is(wrapped, errs.ErrForbidden) || errors.Is(wrapped, errs.ErrNotFound) {
		t.Error("撞键哨兵不能把自己伪装成 403/404")
	}
	if ErrCodeSeqConflict.Error() == "" {
		t.Error("哨兵的 Error() 不能是空串（会变成一行没有信息的 409）")
	}
}
