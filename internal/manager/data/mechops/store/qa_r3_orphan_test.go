package store

// ---------------------------------------------------------------------------
// r3 / QA-R3-02 的**存储层**独立验收（真 SQLite）：已结束的单不造也不删草稿
//
// 47 的 r52 压测后查库查出来的真数据缺陷：请求 #12（approved）名下多出 2 条
// `code_state='pending'` 的孤儿草稿。窗口是「失败方读完 submitted」→「胜者批完」
// →「失败方 EnsureCodeDrafts 只查 pending=0，按 qty 又造一批」。
//
// 修法（`a6cf8027`）：`EnsureCodeDrafts` 事务内先读申请单当前状态，`approved` /
// `cancelled` 直接返回 `errs.ErrConflict`，**不造也不删**。
//
// 本文件按 docs 的口径钉六组（用自有夹具与自有单号前缀 CR-20261218-8xxx）：
//
//	① approved + 草稿已 approved（胜者批完的真实形状）→ 冲突、pending 仍 0、
//	   已赋码的草稿一条不动
//	② approved + 仍挂 pending（脏状态）→ 冲突、**既不造也不删**（pending 仍 2）
//	③ cancelled 同上两种形状
//	④ draft / rejected / submitted 三态回归：仍少补多删（尤其 rejected ——
//	   "驳回 → 改 → 重提"走的就是它）
//	⑤ 单不存在 → notFound（不替它造草稿）
//	⑥ 2 goroutine × N 轮真库并发：不变式「单 approved ⇒ 名下 pending 必须 0」
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR3OrphanSeq 让每张单有不同单号（uk_code_req_no 是唯一的）。
var qaR3OrphanSeq int

// qaR3OrphanReq 建一张指定状态的申请单（qty 条草稿由调用方决定怎么来）。
func qaR3OrphanReq(t *testing.T, r *Repo, status string, qty int) *mechops.CodeRequest {
	t.Helper()
	qaR3OrphanSeq++
	req := &mechops.CodeRequest{
		RequestNo:   fmt.Sprintf("CR-20261218-8%03d", qaR3OrphanSeq),
		ApplicantID: 11, Applicant: "QA 孤儿验收", Dom: qaR3DomA(),
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: qty, Status: status, AssignedCodesJSON: "[]", AssignedResourceIDsJSON: "[]",
	}
	if err := r.CreateCodeRequest(context.Background(), req); err != nil {
		t.Fatalf("CreateCodeRequest: %v", err)
	}
	return req
}

// qaR3Pending 数这张单名下还挂着的 pending 草稿条数。
func qaR3Pending(t *testing.T, r *Repo, reqID uint64) int {
	t.Helper()
	var n int64
	if err := r.ctx(context.Background()).Model(&mechops.Resource{}).
		Where("code_request_id = ? AND code_state = ? AND delete_marker = 0", reqID, biz.CodeStatePending).
		Count(&n).Error; err != nil {
		t.Fatalf("count pending: %v", err)
	}
	return int(n)
}

// qaR3Drafts 取这张单名下所有活草稿（不分状态）。
func qaR3Drafts(t *testing.T, r *Repo, reqID uint64) []mechops.Resource {
	t.Helper()
	var rows []mechops.Resource
	if err := r.ctx(context.Background()).
		Where("code_request_id = ? AND delete_marker = 0", reqID).
		Order("id asc").Find(&rows).Error; err != nil {
		t.Fatalf("list drafts: %v", err)
	}
	return rows
}

// qaR3RawDraft 直接插一条草稿（绕过 Ensure —— 用来造"脏状态"与"胜者赋完码"的形状）。
func qaR3RawDraft(t *testing.T, r *Repo, req *mechops.CodeRequest, code, codeState string, idx int) uint64 {
	t.Helper()
	reqID := req.ID
	row := &mechops.Resource{
		ResourceCode: code, Name: fmt.Sprintf("草稿 %d", idx), ResourceType: "tunnel_device",
		SiteCode: "ST-T01", SectionCode: "SEC-1", Dom: req.Dom,
		Status: mechops.StatusUnknown, LifecycleState: mechops.LifecycleInService,
		CodeState: codeState, CodeRequestID: &reqID,
		LabelsJSON: "[]", PropsJSON: "{}",
	}
	if err := r.ctx(context.Background()).Create(row).Error; err != nil {
		t.Fatalf("create raw draft: %v", err)
	}
	return row.ID
}

// TestQAR3OrphanEnsureRefusesApprovedRequest ① + ②。
func TestQAR3OrphanEnsureRefusesApprovedRequest(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)

	t.Run("胜者批完的真实形状：草稿全 approved → 冲突且不新增", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestApproved, 2)
		id1 := qaR3RawDraft(t, r, req, "XT5-SB010-ST-T01-0001", biz.CodeStateApproved, 1)
		id2 := qaR3RawDraft(t, r, req, "XT5-SB010-ST-T01-0002", biz.CodeStateApproved, 2)

		_, _, err := r.EnsureCodeDrafts(ctx, req)
		if err == nil {
			t.Fatal("已 approved 的单不该再被对齐出草稿（这正是 #12 的孤儿）")
		}
		if !errors.Is(err, errs.ErrConflict) {
			t.Errorf("err = %v, want errors.Is errs.ErrConflict（biz 靠它收敛成 409 状态错）", err)
		}
		if got := qaR3Pending(t, r, req.ID); got != 0 {
			t.Errorf("pending = %d, want 0（已结束的单不造草稿）", got)
		}
		rows := qaR3Drafts(t, r, req.ID)
		if len(rows) != 2 {
			t.Fatalf("草稿数 = %d, want 2（守卫不该增删）", len(rows))
		}
		if rows[0].ID != id1 || rows[1].ID != id2 {
			t.Errorf("草稿 id = %d/%d, want %d/%d（已赋码的草稿一条都不能动）", rows[0].ID, rows[1].ID, id1, id2)
		}
		for _, d := range rows {
			if d.CodeState != biz.CodeStateApproved {
				t.Errorf("草稿 %d 的 code_state = %q, want approved（不被逐删或改状态）", d.ID, d.CodeState)
			}
		}
	})

	t.Run("脏状态：approved 但还挂 2 条 pending → 冲突且既不造也不删", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestApproved, 2)
		qaR3RawDraft(t, r, req, "PENDING-"+req.RequestNo+"-01", biz.CodeStatePending, 1)
		qaR3RawDraft(t, r, req, "PENDING-"+req.RequestNo+"-02", biz.CodeStatePending, 2)

		_, _, err := r.EnsureCodeDrafts(ctx, req)
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("err = %v, want errors.Is errs.ErrConflict", err)
		}
		// 关键：守卫是"不造也不删"。把它写成"已结束就清一遍草稿"会静默删掉数据 ——
		// 已结束的单名下有什么，是历史事实，不该由一次 Ensure 决定。
		if got := qaR3Pending(t, r, req.ID); got != 2 {
			t.Errorf("pending = %d, want 2（既不造也不删）", got)
		}
		if rows := qaR3Drafts(t, r, req.ID); len(rows) != 2 {
			t.Errorf("草稿数 = %d, want 2", len(rows))
		}
	})
}

// TestQAR3OrphanEnsureRefusesCancelledRequest ③。
func TestQAR3OrphanEnsureRefusesCancelledRequest(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)

	t.Run("cancelled + 无草稿 → 冲突且不补造", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestCancelled, 2)
		_, _, err := r.EnsureCodeDrafts(ctx, req)
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("err = %v, want errors.Is errs.ErrConflict", err)
		}
		if got := qaR3Pending(t, r, req.ID); got != 0 {
			t.Errorf("pending = %d, want 0（已取消的单不能造草稿）", got)
		}
		if rows := qaR3Drafts(t, r, req.ID); len(rows) != 0 {
			t.Errorf("草稿数 = %d, want 0", len(rows))
		}
	})

	t.Run("cancelled + 仍挂 pending（脏）→ 冲突且不删", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestCancelled, 2)
		qaR3RawDraft(t, r, req, "PENDING-"+req.RequestNo+"-01", biz.CodeStatePending, 1)
		_, _, err := r.EnsureCodeDrafts(ctx, req)
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("err = %v, want errors.Is errs.ErrConflict", err)
		}
		if got := qaR3Pending(t, r, req.ID); got != 1 {
			t.Errorf("pending = %d, want 1（不造也不删）", got)
		}
	})
}

// TestQAR3OrphanEnsureStillAlignsLiveStates ④：draft / rejected / submitted 三态回归。
//
// 守卫只拦 `{approved, cancelled}` —— 把"必须 ∈ {draft, rejected, submitted}"当判据
// 会让历史/脏状态值把提交与审批的必经路径整条堵死。这三态必须逐条仍然"少补多删"。
func TestQAR3OrphanEnsureStillAlignsLiveStates(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)

	t.Run("draft：0 条 → 补 qty 条", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestDraft, 2)
		ids, codes, err := r.EnsureCodeDrafts(ctx, req)
		if err != nil {
			t.Fatalf("EnsureCodeDrafts(draft): %v", err)
		}
		if len(ids) != 2 || len(codes) != 2 {
			t.Fatalf("补出 %d 条草稿, want 2", len(ids))
		}
		if got := qaR3Pending(t, r, req.ID); got != 2 {
			t.Errorf("pending = %d, want 2", got)
		}
	})

	t.Run("rejected：2 条 pending → 一条不动（驳回后重提走的就是这条）", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestRejected, 2)
		// rejected 是"草稿还在"的正常形状：先把草稿对齐出来，再把状态改成 rejected。
		if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
			t.Fatalf("EnsureCodeDrafts(submitted): %v", err)
		}
		if err := r.ctx(ctx).Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
			Update("status", biz.CodeRequestRejected).Error; err != nil {
			t.Fatalf("reject: %v", err)
		}
		before := qaR3Drafts(t, r, req.ID)
		ids, _, err := r.EnsureCodeDrafts(ctx, req)
		if err != nil {
			t.Fatalf("EnsureCodeDrafts(rejected): %v（rejected 必须照旧放行）", err)
		}
		if len(ids) != 2 {
			t.Fatalf("返回 %d 条草稿, want 2", len(ids))
		}
		after := qaR3Drafts(t, r, req.ID)
		if len(after) != 2 || after[0].ID != before[0].ID || after[1].ID != before[1].ID {
			t.Errorf("草稿被换了一批：%v → %v（rejected 的重提要复用既有草稿）", before, after)
		}
	})

	t.Run("submitted：3 条 → 砍到 1 条（多删）", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestSubmitted, 3)
		if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
			t.Fatalf("EnsureCodeDrafts(3): %v", err)
		}
		if got := qaR3Pending(t, r, req.ID); got != 3 {
			t.Fatalf("pending = %d, want 3", got)
		}
		req.Qty = 1
		if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
			t.Fatalf("EnsureCodeDrafts(qty=1): %v", err)
		}
		if got := qaR3Pending(t, r, req.ID); got != 1 {
			t.Errorf("pending = %d, want 1（多删）", got)
		}
	})

	t.Run("submitted：1 条 → 补到 3 条（少补）", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestSubmitted, 1)
		if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
			t.Fatalf("EnsureCodeDrafts(1): %v", err)
		}
		req.Qty = 3
		if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
			t.Fatalf("EnsureCodeDrafts(qty=3): %v", err)
		}
		if got := qaR3Pending(t, r, req.ID); got != 3 {
			t.Errorf("pending = %d, want 3（少补）", got)
		}
	})
}

// TestQAR3OrphanEnsureMissingRequestIsNotFound ⑤：单不存在 → 404 语义，不造草稿。
func TestQAR3OrphanEnsureMissingRequestIsNotFound(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	ghost := &mechops.CodeRequest{
		ID: 987654, RequestNo: "CR-20261218-899999", Qty: 2, Dom: qaR3DomA(),
	}
	_, _, err := r.EnsureCodeDrafts(ctx, ghost)
	if err == nil {
		t.Fatal("单不存在时不该「成功对齐出草稿」")
	}
	if !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("err = %v, want errors.Is errs.ErrNotFound", err)
	}
	if errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v：把「单不存在」报成了撞键（biz 会去重试/收敛成 409 状态错）", err)
	}
	var n int64
	if err := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("code_request_id = ?", ghost.ID).Count(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("给一张不存在的单造了 %d 条草稿", n)
	}
}

// TestQAR3OrphanInvariantUnderApproveConcurrency ⑥：真库 2 goroutine × N 轮。
//
// 不变式（比 QA-R3-02 的现象更本质）：**一张单一旦 approved，它名下的 pending 必须为 0**。
// 一个 goroutine 走"胜者"路径（AssignCodesAndApprove），另一个反复对齐草稿（Ensure），
// 随机错开 0~3ms 好压在 ①③ 的窗口上；每轮检查不变式。
func TestQAR3OrphanInvariantUnderApproveConcurrency(t *testing.T) {
	db := codeRequestTestDB(t)
	r := New(db)
	ctx := context.Background()

	const rounds = 12
	checked := 0
	// -race + 全包并行时 SQLite 共享缓存库的写锁冲突会变密（r5 全包 -race 实测
	// 10/12 轮被跳过 → checked 只有 2/12）。锁冲突轮不消耗轮次：重试到攒满
	// rounds 个有效轮次或 attempt 到上限为止；codes 的序号用 attempt，避免重试
	// 复用上一轮可能已落库的码。
	for round, attempt := 0, 0; round < rounds && attempt < rounds*5; attempt++ {
		req := qaR3OrphanReq(t, r, biz.CodeRequestSubmitted, 2)
		if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
			t.Fatalf("round %d (attempt %d): EnsureCodeDrafts: %v", round, attempt, err)
		}
		drafts := qaR3Drafts(t, r, req.ID)
		if len(drafts) != 2 {
			t.Fatalf("round %d (attempt %d): 草稿 %d 条, want 2", round, attempt, len(drafts))
		}

		approver := uint64(70)
		now := time.Now()
		approved := *req
		approved.Status = biz.CodeRequestApproved
		approved.ApproverID = &approver
		approved.Approver = "QA 审批人"
		approved.ApprovedAt = &now
		codes := []string{
			fmt.Sprintf("XT5-SB010-ST-T01-%04d", attempt*10+1),
			fmt.Sprintf("XT5-SB010-ST-T01-%04d", attempt*10+2),
		}
		assignments := []biz.CodeAssignment{
			{ResourceID: drafts[0].ID, Code: codes[0], EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
			{ResourceID: drafts[1].ID, Code: codes[1], EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		}

		var wg sync.WaitGroup
		var ensureErr, approveErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() { // 胜者：批完（单事务）
			defer wg.Done()
			<-start
			approveErr = r.AssignCodesAndApprove(ctx, &approved, assignments)
		}()
		go func() { // 失败方：反复对齐草稿
			defer wg.Done()
			<-start
			time.Sleep(time.Duration(attempt%4) * time.Millisecond)
			_, _, ensureErr = r.EnsureCodeDrafts(ctx, req)
		}()
		close(start)
		wg.Wait()

		// SQLite 的共享缓存库在并发写下可能报 "table is locked"：那是测试环境限制，
		// 不是被测逻辑的失败。该轮作废并重试（不变式由攒满的有效轮次给出证据）。
		if ensureErr != nil && strings.Contains(strings.ToLower(ensureErr.Error()), "lock") {
			t.Logf("round %d (attempt %d): sqlite lock contention(ensure): %v（重试该轮）", round, attempt, ensureErr)
			continue
		}
		if ensureErr != nil && !errors.Is(ensureErr, errs.ErrConflict) {
			t.Fatalf("round %d (attempt %d): EnsureCodeDrafts 返回意料外的错误：%v", round, attempt, ensureErr)
		}

		fresh, gerr := r.GetCodeRequest(ctx, req.ID)
		if gerr != nil {
			t.Fatalf("round %d (attempt %d): GetCodeRequest: %v", round, attempt, gerr)
		}
		pending := qaR3Pending(t, r, req.ID)
		if fresh.Status == biz.CodeRequestApproved && pending != 0 {
			t.Fatalf("round %d (attempt %d): 单已 approved 却仍有 %d 条 pending 草稿（孤儿，QA-R3-02 复发）", round, attempt, pending)
		}
		if fresh.Status != biz.CodeRequestApproved {
			// 胜者侧同样可能撞 SQLite 写锁（approveErr 为锁冲突）而没走到
			// approved：这一轮没有压到「approved 之后 pending=0」的不变式，
			// 也重试该轮；若 approve 是对别的错误持续失败，attempts 用尽后
			// checked < rounds/2 仍会红。
			t.Logf("round %d (attempt %d): approve 未成功（approveErr=%v ensureErr=%v），重试该轮", round, attempt, approveErr, ensureErr)
			continue
		}
		checked++
		round++
	}
	// 至少要有几轮真的走到 approved（否则这条用例等于空转）。
	if checked < rounds/2 {
		t.Errorf("只有 %d/%d 轮走到 approved —— 用例没真正压到审批路径", checked, rounds)
	}
	t.Logf("不变式检查：%d/%d 轮走到 approved，pending 全为 0", checked, rounds)
}
