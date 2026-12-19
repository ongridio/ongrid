package mechops

// ---------------------------------------------------------------------------
// r4 / Submit 原子化的**独立**用例层验收（QA，`fe72cdbc`）
//
// `fe72cdbc` 给 store 加了 `SubmitCodeRequestAtomic`（一个事务里：锁行 → 校验状态
// → 按**事务内读到的** qty 对齐草稿 → CAS 改 submitted），biz 的
// `SubmitCodeRequest` 优先走这个可选能力 `CodeRequestSubmitter`，缺能力时退回旧的
// 两步（EnsureCodeDrafts → 带谓词的状态写入）并记一行 warn。
//
// 本文件钉六组（自有替身 qaR4SubmitRepo / qaR4LegacyRepo，不复用工程师的 fake：
// 要能分别断言「有能力的仓库」与「没能力的仓库」两条路，并记录每一步的调用次数）：
//
//	① 有能力时：**一步做完**（原子方法 1 次、CAS 写 0 次、盲写 0 次、Ensure 0 次）
//	② 缺能力时：退回两步且仍成功（Ensure 1 次 + 带谓词写 1 次、盲写 0 次）
//	③ 原子能力返 409（并发输给取消）：收敛成 *codeRequestStateError{cancelled → submitted}
//	   —— 不复活、不新造客户端错误码
//	④ 原子能力返别的错：原样上抛（不误报成状态错）
//	⑤ 前置判定（字典缺码 / 状态不可迁移 / 越权中心）**一个写调用都不发**
//	⑥ 盲写调用必须始终为 0（SubmitCodeRequest 不许再走 UpdateCodeRequest）
//
// 状态机常量 / 作用域沿用我 r3 那两个文件里的最小定义（qaR3DomA / qaR3ApproveScope），
// 替身是新的（qaR4*），不碰 qa_r3_*.go 里的任何断言。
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

// qaR4InSlice 是"在不在这个名单里"的小工具。
func qaR4InSlice(s string, list []string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// qaR4LegacyRepo 是**没有** SubmitCodeRequestAtomic 的仓库（= 旧两步那条路）。
//
// 只实现提交链路真正用到的方法；其余靠内嵌接口占位（调到了就是用例写错）。
type qaR4LegacyRepo struct {
	CodeRequestRepo

	mu     sync.Mutex
	req    *mechops.CodeRequest
	drafts []*mechops.Resource

	getCalls            int
	ensureCalls         int
	updateIfStatusCalls int
	updateCalls         int

	// dictVersions 是 ListDictVersions 的返回（缺码用例要能把它清空）。
	dictVersions []*mechops.CodeDictVersion
	// ensureErr / updateIfStatusErr 用来脚本化"这一步失败"。
	ensureErr         error
	updateIfStatusErr error
	// onBeforeEnsure 在 EnsureCodeDrafts 开头触发（模拟并发方抢先改了状态）。
	onBeforeEnsure func(r *qaR4LegacyRepo)
	nextDraftID    uint64
}

// qaR4NewLegacyRepo 造一张指定状态/数量的单（草稿由 qty 决定）。
func qaR4NewLegacyRepo(status string, qty int) *qaR4LegacyRepo {
	req := &mechops.CodeRequest{
		ID: 8, RequestNo: "CR-20261219-9008", Dom: qaR3DomA,
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: qty, Status: status,
		ApplicantID: 500, Applicant: "申请人",
		AssignedCodesJSON: "[]", AssignedResourceIDsJSON: "[]",
	}
	return &qaR4LegacyRepo{req: req, nextDraftID: 100}
}

// qaR4AlignDraftsLocked 复刻 store 的 ensureCodeDraftsTx（少补多删）。
//
// 注意：调用方必须已持锁。
func (r *qaR4LegacyRepo) qaR4AlignDraftsLocked() error {
	if r.req == nil {
		return fmt.Errorf("%w: code request", errs.ErrNotFound)
	}
	if r.req.Status == CodeRequestApproved || r.req.Status == CodeRequestCancelled {
		return fmt.Errorf("%w: code request %s is already %s (no draft is created or removed)",
			errs.ErrConflict, r.req.RequestNo, r.req.Status)
	}
	qty := r.req.Qty
	if qty < 0 {
		qty = 0
	}
	if len(r.drafts) > qty {
		r.drafts = r.drafts[:qty]
	}
	for i := len(r.drafts); i < qty; i++ {
		id := r.nextDraftID
		r.nextDraftID++
		reqID := r.req.ID
		r.drafts = append(r.drafts, &mechops.Resource{
			ID: id, ResourceCode: PendingCodeOf(r.req.RequestNo, i+1),
			CodeState: CodeStatePending, CodeRequestID: &reqID, Dom: r.req.Dom,
			Name: "待赋码草稿", ResourceType: r.req.EquCode,
		})
	}
	return nil
}

func (r *qaR4LegacyRepo) GetCodeRequest(_ context.Context, id uint64) (*mechops.CodeRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getCalls++
	if r.req == nil || r.req.ID != id {
		return nil, fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	cp := *r.req
	return &cp, nil
}

func (r *qaR4LegacyRepo) ListDictVersions(context.Context, string) ([]*mechops.CodeDictVersion, error) {
	return r.dictVersions, nil
}

func (r *qaR4LegacyRepo) ListCodeDrafts(_ context.Context, _ uint64) ([]*mechops.Resource, error) {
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

func (r *qaR4LegacyRepo) EnsureCodeDrafts(_ context.Context, _ *mechops.CodeRequest) ([]uint64, []string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCalls++
	if r.onBeforeEnsure != nil {
		r.onBeforeEnsure(r)
	}
	if r.ensureErr != nil {
		return nil, nil, r.ensureErr
	}
	if err := r.qaR4AlignDraftsLocked(); err != nil {
		return nil, nil, err
	}
	ids := make([]uint64, 0, len(r.drafts))
	codes := make([]string, 0, len(r.drafts))
	for _, d := range r.drafts {
		ids = append(ids, d.ID)
		codes = append(codes, d.ResourceCode)
	}
	return ids, codes, nil
}

func (r *qaR4LegacyRepo) UpdateCodeRequestIfStatus(_ context.Context, req *mechops.CodeRequest, allowedFrom []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updateIfStatusCalls++
	if r.updateIfStatusErr != nil {
		return r.updateIfStatusErr
	}
	if r.req == nil || r.req.ID != req.ID {
		return fmt.Errorf("%w: code request %d", errs.ErrNotFound, req.ID)
	}
	if !qaR4InSlice(r.req.Status, allowedFrom) {
		return fmt.Errorf("%w: code request %s is no longer in %v", errs.ErrConflict, req.RequestNo, allowedFrom)
	}
	cp := *req
	r.req = &cp
	return nil
}

// CancelCodeRequestAtomic 补上 CodeRequestStatusWriter 的另一个方法。
//
// 为什么必须有它：`CodeRequestStatusWriter` 是「取消 + 带谓词写」两个方法一起的
// 可选能力（r3）。这个替身要模拟的正是**生产形状**——r3 的能力有了、r4 的
// SubmitCodeRequestAtomic 还没有（降级路径的对照）。
func (r *qaR4LegacyRepo) CancelCodeRequestAtomic(_ context.Context, id uint64, allowedFrom []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.req == nil || r.req.ID != id {
		return fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	if !qaR4InSlice(r.req.Status, allowedFrom) {
		return fmt.Errorf("%w: code request %d is %s, not cancellable", errs.ErrConflict, id, r.req.Status)
	}
	r.req.Status = CodeRequestCancelled
	kept := make([]*mechops.Resource, 0, len(r.drafts))
	for _, d := range r.drafts {
		if d.CodeState == CodeStatePending {
			continue
		}
		kept = append(kept, d)
	}
	r.drafts = kept
	return nil
}

// UpdateCodeRequest 是**盲写**（只记账：断言"提交路径不再盲写"）。
func (r *qaR4LegacyRepo) UpdateCodeRequest(_ context.Context, req *mechops.CodeRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updateCalls++
	cp := *req
	r.req = &cp
	return nil
}

// qaR4SubmitRepo 是**有** SubmitCodeRequestAtomic 的仓库（= 生产形状）。
type qaR4SubmitRepo struct {
	*qaR4LegacyRepo

	subAtomicCalls int
	subAtomicErr   error
	// onBeforeSubAtomic 在原子方法的 CAS 判断之前触发（模拟并发取消/审批）。
	onBeforeSubAtomic func(r *qaR4SubmitRepo)
}

// SubmitCodeRequestAtomic 复刻 store 的单事务语义：状态不符 → ErrConflict
// （一个字段都不写）；成功 → 按**当前** qty 对齐草稿并改 submitted。
func (r *qaR4SubmitRepo) SubmitCodeRequestAtomic(_ context.Context, id uint64, allowedFrom []string) (*mechops.CodeRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subAtomicCalls++
	if r.onBeforeSubAtomic != nil {
		r.onBeforeSubAtomic(r)
	}
	if r.subAtomicErr != nil {
		return nil, r.subAtomicErr
	}
	if r.req == nil || r.req.ID != id {
		return nil, fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	if !qaR4InSlice(r.req.Status, allowedFrom) {
		return nil, fmt.Errorf("%w: code request %d is %s, not submittable", errs.ErrConflict, id, r.req.Status)
	}
	if err := r.qaR4AlignDraftsLocked(); err != nil {
		return nil, err
	}
	now := time.Now()
	r.req.Status = CodeRequestSubmitted
	r.req.SubmittedAt = &now
	cp := *r.req
	return &cp, nil
}

// qaR4SubmitService 用给定仓库装配一个最小 Service。
func qaR4SubmitService(repo CodeRequestRepo) *Service {
	return New(Options{Config: Config{Enabled: true}, CodeRequests: repo})
}

// qaR4PendingCount 数替身里还挂着的 pending 草稿。
func qaR4PendingCount(drafts []*mechops.Resource) int {
	n := 0
	for _, d := range drafts {
		if d.CodeState == CodeStatePending {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// ① 有能力 → 一步做完
// ---------------------------------------------------------------------------

func TestQAR4SubmitUsesAtomicCapability(t *testing.T) {
	for _, status := range []string{CodeRequestDraft, CodeRequestRejected} {
		t.Run(status, func(t *testing.T) {
			base := qaR4NewLegacyRepo(status, 2)
			repo := &qaR4SubmitRepo{qaR4LegacyRepo: base}
			svc := qaR4SubmitService(repo)

			view, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), base.req.ID)
			if err != nil {
				t.Fatalf("SubmitCodeRequest: %v", err)
			}
			if view == nil {
				t.Fatal("返回了 nil 视图")
			}
			if view.Status != CodeRequestSubmitted {
				t.Errorf("视图 status = %q, want submitted", view.Status)
			}
			if base.req.Status != CodeRequestSubmitted {
				t.Errorf("库里 status = %q, want submitted", base.req.Status)
			}
			if base.req.SubmittedAt == nil {
				t.Error("submitted_at 没写（提交要留时间，审批超时靠它）")
			}
			// 核心断言：**一步做完**。
			if repo.subAtomicCalls != 1 {
				t.Errorf("SubmitCodeRequestAtomic 调用 %d 次, want 1（提交必须走原子能力）", repo.subAtomicCalls)
			}
			if base.ensureCalls != 0 {
				t.Errorf("EnsureCodeDrafts 调用 %d 次, want 0（原子路径内部已经把草稿对齐了）", base.ensureCalls)
			}
			if base.updateIfStatusCalls != 0 {
				t.Errorf("UpdateCodeRequestIfStatus 调用 %d 次, want 0（原子路径里那次 CAS 是它自己做的）",
					base.updateIfStatusCalls)
			}
			if base.updateCalls != 0 {
				t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", base.updateCalls)
			}
			// 草稿条数 = qty（视图的 PendingDrafts 读的是库里的当下事实）。
			if view.PendingDrafts != 2 {
				t.Errorf("视图 PendingDrafts = %d, want 2", view.PendingDrafts)
			}
			if got := qaR4PendingCount(base.drafts); got != 2 {
				t.Errorf("pending 草稿 = %d, want 2", got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// ② 缺能力 → 退回两步（对照）
// ---------------------------------------------------------------------------

func TestQAR4SubmitFallsBackToTwoStepsWithoutCapability(t *testing.T) {
	base := qaR4NewLegacyRepo(CodeRequestDraft, 2)
	svc := qaR4SubmitService(base)

	view, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), base.req.ID)
	if err != nil {
		t.Fatalf("SubmitCodeRequest（降级路径）: %v", err)
	}
	if view.Status != CodeRequestSubmitted {
		t.Errorf("视图 status = %q, want submitted", view.Status)
	}
	// 降级路径：Ensure 1 次 + 带谓词的状态写入 1 次，**盲写 0 次**。
	if base.ensureCalls != 1 {
		t.Errorf("EnsureCodeDrafts 调用 %d 次, want 1", base.ensureCalls)
	}
	if base.updateIfStatusCalls != 1 {
		t.Errorf("UpdateCodeRequestIfStatus 调用 %d 次, want 1（谓词写，不是盲写）", base.updateIfStatusCalls)
	}
	if base.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", base.updateCalls)
	}
	if got := qaR4PendingCount(base.drafts); got != 2 {
		t.Errorf("pending 草稿 = %d, want 2", got)
	}
	if base.req.SubmittedAt == nil {
		t.Error("降级路径也没写 submitted_at")
	}
}

// ---------------------------------------------------------------------------
// ③ 原子能力返 409（并发输给取消）→ 收敛成 409 状态错
// ---------------------------------------------------------------------------

func TestQAR4SubmitAtomicConflictConvergesToStateError(t *testing.T) {
	base := qaR4NewLegacyRepo(CodeRequestDraft, 2)
	repo := &qaR4SubmitRepo{qaR4LegacyRepo: base}
	repo.onBeforeSubAtomic = func(r *qaR4SubmitRepo) {
		// 竞争方在这一瞬把单取消了（草稿也清掉了）：store 的 CAS 会落空。
		r.req.Status = CodeRequestCancelled
		r.drafts = nil
	}
	svc := qaR4SubmitService(repo)

	_, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), base.req.ID)
	if err == nil {
		t.Fatal("单已被并发取消，不该提交成功")
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *codeRequestStateError（409 状态错）", err, err)
	}
	if se.From != CodeRequestCancelled || se.To != CodeRequestSubmitted {
		t.Errorf("state error = {%q → %q}, want {cancelled → submitted}", se.From, se.To)
	}
	if se.RequestID != base.req.ID {
		t.Errorf("state error RequestID = %d, want %d", se.RequestID, base.req.ID)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
	}
	if errors.Is(err, errs.ErrInvalid) {
		t.Errorf("err = %v：报成 400 了（这是状态机/并发拒绝，不是入参问题）", err)
	}
	// 不复活：状态仍是 cancelled、submitted_at 没被写。
	if base.req.Status != CodeRequestCancelled {
		t.Errorf("库里 status = %q, want cancelled（不能复活成 submitted）", base.req.Status)
	}
	if base.req.SubmittedAt != nil {
		t.Errorf("submitted_at 被写了：%v", base.req.SubmittedAt)
	}
	if base.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", base.updateCalls)
	}
	if repo.subAtomicCalls != 1 {
		t.Errorf("SubmitCodeRequestAtomic 调用 %d 次, want 1（只该试一次，不重试）", repo.subAtomicCalls)
	}
}

// ---------------------------------------------------------------------------
// ④ 原子能力返非冲突错误 → 原样上抛
// ---------------------------------------------------------------------------

func TestQAR4SubmitAtomicOtherErrorPropagates(t *testing.T) {
	base := qaR4NewLegacyRepo(CodeRequestDraft, 1)
	boom := errors.New("qa-r4: 数据库连接断了")
	repo := &qaR4SubmitRepo{qaR4LegacyRepo: base, subAtomicErr: boom}
	svc := qaR4SubmitService(repo)

	_, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), base.req.ID)
	if err == nil {
		t.Fatal("底层报错却提交成功了")
	}
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want 原样上抛（errors.Is boom）", err)
	}
	var se *codeRequestStateError
	if errors.As(err, &se) {
		t.Errorf("err = %v：把「底层故障」误报成了状态错（客户端会以为改改状态就能重试）", err)
	}
	if base.req.Status != CodeRequestDraft {
		t.Errorf("status = %q, want draft（失败不该改状态）", base.req.Status)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 前置判定：一个写调用都不发
// ---------------------------------------------------------------------------

func TestQAR4SubmitPreconditionsWriteNothing(t *testing.T) {
	t.Run("字典缺码 → 409/400 码字典错，且零写调用", func(t *testing.T) {
		base := qaR4NewLegacyRepo(CodeRequestDraft, 1)
		base.req.EquCode = "SB777" // 形状合法但不在字典里
		repo := &qaR4SubmitRepo{qaR4LegacyRepo: base}
		svc := qaR4SubmitService(repo)

		_, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), base.req.ID)
		if err == nil {
			t.Fatal("字典里没有的码竟然提交成功了")
		}
		var dm *codeDictMissingError
		if !errors.As(err, &dm) {
			t.Fatalf("err = %v (%T), want *codeDictMissingError", err, err)
		}
		if len(dm.Missing) == 0 {
			t.Error("codeDictMissingError 里没有 Missing 明细（客户端不知道改哪个字段）")
		}
		if dm.Missing[0].Field != "equ_code" || dm.Missing[0].Value != "SB777" {
			t.Errorf("Missing[0] = %+v, want equ_code=SB777", dm.Missing[0])
		}
		if len(dm.Missing[0].Candidates) == 0 {
			t.Error("Missing[0].Candidates 是空的（400 的 data.candidates 会空）")
		}
		assertNoWrite(t, "字典缺码", repo, base)
	})

	t.Run("位置码缺码 → 同样不发写调用", func(t *testing.T) {
		base := qaR4NewLegacyRepo(CodeRequestDraft, 1)
		base.req.EquPositionCode = "ZZ-9999"
		repo := &qaR4SubmitRepo{qaR4LegacyRepo: base}
		svc := qaR4SubmitService(repo)

		_, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), base.req.ID)
		var dm *codeDictMissingError
		if !errors.As(err, &dm) {
			t.Fatalf("err = %v, want *codeDictMissingError", err)
		}
		found := false
		for _, m := range dm.Missing {
			if m.Field == "equ_position_code" {
				found = true
			}
		}
		if !found {
			t.Errorf("Missing 里没有 equ_position_code：%+v", dm.Missing)
		}
		assertNoWrite(t, "位置码缺码", repo, base)
	})

	t.Run("状态不可迁移（已 approved）→ 409 状态错，零写调用", func(t *testing.T) {
		base := qaR4NewLegacyRepo(CodeRequestApproved, 1)
		repo := &qaR4SubmitRepo{qaR4LegacyRepo: base}
		svc := qaR4SubmitService(repo)

		_, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), base.req.ID)
		var se *codeRequestStateError
		if !errors.As(err, &se) {
			t.Fatalf("err = %v (%T), want *codeRequestStateError", err, err)
		}
		if se.From != CodeRequestApproved || se.To != CodeRequestSubmitted {
			t.Errorf("state error = {%q → %q}, want {approved → submitted}", se.From, se.To)
		}
		assertNoWrite(t, "状态不可迁移", repo, base)
		if base.req.Status != CodeRequestApproved {
			t.Errorf("status = %q, want approved", base.req.Status)
		}
	})

	t.Run("越权中心 → 403，零写调用", func(t *testing.T) {
		base := qaR4NewLegacyRepo(CodeRequestDraft, 1)
		repo := &qaR4SubmitRepo{qaR4LegacyRepo: base}
		svc := qaR4SubmitService(repo)
		// 别的中心的普通成员：不是本域 A/S，也没超管。
		other := Scope{UserID: 901, UserName: "别的中心", Role: "member",
			Domains: []string{"dom:qa-r4-other"}, MechopsRoles: map[string]string{"dom:qa-r4-other": RoleAdmin}}

		_, err := svc.SubmitCodeRequest(context.Background(), other, base.req.ID)
		if err == nil {
			t.Fatal("越权中心竟然提交成功了")
		}
		if !errors.Is(err, ErrCodeDomForbidden) {
			t.Errorf("err = %v, want errors.Is ErrCodeDomForbidden（403 而不是 400/409）", err)
		}
		assertNoWrite(t, "越权中心", repo, base)
	})

	t.Run("单不存在 → 404，零写调用", func(t *testing.T) {
		base := qaR4NewLegacyRepo(CodeRequestDraft, 1)
		repo := &qaR4SubmitRepo{qaR4LegacyRepo: base}
		svc := qaR4SubmitService(repo)

		_, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), 987654)
		if !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("err = %v, want errors.Is errs.ErrNotFound", err)
		}
		assertNoWrite(t, "单不存在", repo, base)
	})
}

// assertNoWrite 断言一次失败调用没有发出任何写调用（含原子能力）。
func assertNoWrite(t *testing.T, what string, repo *qaR4SubmitRepo, base *qaR4LegacyRepo) {
	t.Helper()
	if repo.subAtomicCalls != 0 {
		t.Errorf("%s：SubmitCodeRequestAtomic 调用 %d 次, want 0（前置判定没过就写库）",
			what, repo.subAtomicCalls)
	}
	if base.ensureCalls != 0 {
		t.Errorf("%s：EnsureCodeDrafts 调用 %d 次, want 0", what, base.ensureCalls)
	}
	if base.updateIfStatusCalls != 0 {
		t.Errorf("%s：UpdateCodeRequestIfStatus 调用 %d 次, want 0", what, base.updateIfStatusCalls)
	}
	if base.updateCalls != 0 {
		t.Errorf("%s：UpdateCodeRequest（盲写）调用 %d 次, want 0", what, base.updateCalls)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 降级路径输给并发取消时也不复活（对照 r3 的口径）
// ---------------------------------------------------------------------------

func TestQAR4SubmitFallbackLosesRaceToCancel(t *testing.T) {
	base := qaR4NewLegacyRepo(CodeRequestDraft, 2)
	base.onBeforeEnsure = func(r *qaR4LegacyRepo) {
		// 并发的取消已经把单改成 cancelled（草稿被它清掉）。
		r.req.Status = CodeRequestCancelled
		r.drafts = nil
	}
	svc := qaR4SubmitService(base)

	_, err := svc.SubmitCodeRequest(context.Background(), qaR3ApproveScope(), base.req.ID)
	if err == nil {
		t.Fatal("单已被并发取消，降级路径也不该提交成功")
	}
	// 守卫（已结束的单不造草稿）挡住了 Ensure → 409。状态错也能收敛，
	// 关键是**不复活**。
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
	}
	if base.req.Status != CodeRequestCancelled {
		t.Errorf("status = %q, want cancelled（不许复活成 submitted）", base.req.Status)
	}
	if base.req.SubmittedAt != nil {
		t.Errorf("submitted_at 被写了：%v", base.req.SubmittedAt)
	}
	if base.updateCalls != 0 {
		t.Errorf("UpdateCodeRequest（盲写）调用 %d 次, want 0", base.updateCalls)
	}
	if base.updateIfStatusCalls != 0 {
		t.Errorf("Ensure 已经失败，不该再发一次状态写入（调用 %d 次）", base.updateIfStatusCalls)
	}
}
