package store

// ---------------------------------------------------------------------------
// r3 / QA-R3-03 的**存储层**独立验收（真 SQLite）：取消是一步、状态写入带谓词
//
// 缺陷（47 r52 压测后我回报、`e0418a75` 修复）：取消是两步（先 RemovePendingDrafts、
// 再盲写 UpdateCodeRequest）且状态盲写，于是
//
//	形态 A：中间那一瞬「草稿=0、状态还是 open」→ 并发 EnsureCodeDrafts 补回一批 →
//	        随后盲写成 cancelled → cancelled + pending 的孤儿；
//	形态 B：并发审批把单批成 approved（草稿全 approved）→ 盲写**覆盖成 cancelled**
//	        （已赋码的单被取消 = 数据丢失）。
//
// 修复后的两个新 store 方法：
//
//	CancelCodeRequestAtomic(ctx, id, allowedFrom) 单事务：读/锁行 → CAS 改 cancelled
//	                                              → 同事务软删 pending 草稿；
//	UpdateCodeRequestIfStatus(ctx, req, allowedFrom) 可变列写入 + `AND status IN (…)`
//
// 本文件钉六组（自有单号前缀 CR-20261218-7xxx，复用我自己的 qaR3Orphan* 夹具）：
//
//	① 形态 A 的等价顺序：取消了就不许再被补出草稿、也不许再被审批（草稿清零）
//	② 已结束（approved / cancelled）不可取消；取消两次第二次 409；参数校验
//	③ UpdateCodeRequestIfStatus：正路径写进去；谓词落空**一个字段都不写**
//	④ 12 轮 cancel-vs-approve 真库并发：互斥二分的不变式（见下）
//	⑤ 12 轮 cancel-vs-resubmit（Ensure+CAS 提交）真库并发：cancelled ⇒ pending=0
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

// qaR3Cancelable 是"能取消的三个状态"（由状态机反推，不手写第二份）。
func qaR3Cancelable() []string {
	return biz.CodeRequestStatusesLeadingTo(biz.CodeRequestCancelled)
}

// qaR3ApprovedDrafts 数这张单名下 code_state=approved 的活草稿条数。
func qaR3ApprovedDrafts(t *testing.T, r *Repo, reqID uint64) int {
	t.Helper()
	n := 0
	for _, d := range qaR3Drafts(t, r, reqID) {
		if d.CodeState == biz.CodeStateApproved {
			n++
		}
	}
	return n
}

// qaR3OrphanReqWithDrafts 建一张有 qty 条 pending 草稿的申请单（状态由调用方给）。
func qaR3OrphanReqWithDrafts(t *testing.T, r *Repo, status string, qty int) *mechops.CodeRequest {
	t.Helper()
	req := qaR3OrphanReq(t, r, biz.CodeRequestSubmitted, qty)
	ctx := context.Background()
	if _, _, err := r.EnsureCodeDrafts(ctx, req); err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	if status != biz.CodeRequestSubmitted {
		if err := r.ctx(ctx).Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
			Update("status", status).Error; err != nil {
			t.Fatalf("set status %s: %v", status, err)
		}
		req.Status = status
	}
	return req
}

// ① 形态 A 的等价顺序：取消之后，补草稿与审批都被挡住。
func TestQAR3CancelAtomicIsOneStep(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestRejected, 2)
	if got := qaR3Pending(t, r, req.ID); got != 2 {
		t.Fatalf("初始 pending = %d, want 2", got)
	}

	if err := r.CancelCodeRequestAtomic(ctx, req.ID, qaR3Cancelable()); err != nil {
		t.Fatalf("CancelCodeRequestAtomic: %v", err)
	}
	fresh, err := r.GetCodeRequest(ctx, req.ID)
	if err != nil {
		t.Fatalf("GetCodeRequest: %v", err)
	}
	if fresh.Status != biz.CodeRequestCancelled {
		t.Errorf("status = %q, want cancelled", fresh.Status)
	}
	if got := qaR3Pending(t, r, req.ID); got != 0 {
		t.Errorf("取消后 pending = %d, want 0（状态与草稿同一事务）", got)
	}

	// 形态 A 的那一步：并发方在取消之后来对齐草稿 → 必须被守卫挡住（不许补）。
	if _, _, err := r.EnsureCodeDrafts(ctx, req); !errors.Is(err, errs.ErrConflict) {
		t.Errorf("取消后 EnsureCodeDrafts err = %v, want errors.Is errs.ErrConflict", err)
	}
	if got := qaR3Pending(t, r, req.ID); got != 0 {
		t.Errorf("取消后被补回了 %d 条 pending 草稿（形态 A 复发）", got)
	}

	// 形态 B 的那一步：并发审批来赋码 → 没有 pending 草稿，必失败；状态仍是 cancelled。
	approver := uint64(72)
	now := time.Now()
	approved := *fresh
	approved.Status = biz.CodeRequestApproved
	approved.ApproverID = &approver
	approved.ApprovedAt = &now
	approved.AssignedCodesJSON = `["XT5-SB010-ST-T01-0001","XT5-SB010-ST-T01-0002"]`
	err = r.AssignCodesAndApprove(ctx, &approved, []biz.CodeAssignment{
		{ResourceID: 1, Code: "XT5-SB010-ST-T01-0001"},
		{ResourceID: 2, Code: "XT5-SB010-ST-T01-0002"},
	})
	if err == nil {
		t.Fatal("取消之后还能赋码成功（形态 B）")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
	}
	after, _ := r.GetCodeRequest(ctx, req.ID)
	if after.Status != biz.CodeRequestCancelled {
		t.Errorf("审批尝试后 status = %q, want cancelled（不能被覆盖）", after.Status)
	}
	if after.AssignedCodesJSON != "[]" {
		t.Errorf("assigned_codes_json = %q, want []（取消的单不该留下赋码凭据）", after.AssignedCodesJSON)
	}
	if got := qaR3ApprovedDrafts(t, r, req.ID); got != 0 {
		t.Errorf("approved 草稿 = %d, want 0", got)
	}
}

// ② 已结束不可取消；重复取消 409；参数校验。
func TestQAR3CancelAtomicRejectsFinishedAndRepeat(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	allowed := qaR3Cancelable()

	t.Run("approved 不可取消，且已赋码的草稿一条不动", func(t *testing.T) {
		req := qaR3OrphanReq(t, r, biz.CodeRequestApproved, 2)
		d1 := qaR3RawDraft(t, r, req, "XT5-SB010-ST-T01-0101", biz.CodeStateApproved, 1)
		d2 := qaR3RawDraft(t, r, req, "XT5-SB010-ST-T01-0102", biz.CodeStateApproved, 2)

		err := r.CancelCodeRequestAtomic(ctx, req.ID, allowed)
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("err = %v, want errors.Is errs.ErrConflict（approved 不在可取消名单里）", err)
		}
		fresh, _ := r.GetCodeRequest(ctx, req.ID)
		if fresh.Status != biz.CodeRequestApproved {
			t.Errorf("status = %q, want approved（不能被覆盖成 cancelled）", fresh.Status)
		}
		rows := qaR3Drafts(t, r, req.ID)
		if len(rows) != 2 || rows[0].ID != d1 || rows[1].ID != d2 {
			t.Errorf("已赋码草稿被动了：%v", rows)
		}
		for _, d := range rows {
			if d.CodeState != biz.CodeStateApproved {
				t.Errorf("草稿 %d code_state = %q, want approved", d.ID, d.CodeState)
			}
		}
	})

	t.Run("取消两次：第二次 409", func(t *testing.T) {
		req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestSubmitted, 2)
		if err := r.CancelCodeRequestAtomic(ctx, req.ID, allowed); err != nil {
			t.Fatalf("第一次取消失败：%v", err)
		}
		err := r.CancelCodeRequestAtomic(ctx, req.ID, allowed)
		if !errors.Is(err, errs.ErrConflict) {
			t.Errorf("第二次取消 err = %v, want errors.Is errs.ErrConflict", err)
		}
		fresh, _ := r.GetCodeRequest(ctx, req.ID)
		if fresh.Status != biz.CodeRequestCancelled {
			t.Errorf("status = %q, want cancelled", fresh.Status)
		}
	})

	t.Run("参数校验：id=0 / allowedFrom 空 → ErrInvalid；单不存在 → ErrNotFound", func(t *testing.T) {
		if err := r.CancelCodeRequestAtomic(ctx, 0, allowed); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("id=0 err = %v, want errs.ErrInvalid", err)
		}
		req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestSubmitted, 1)
		if err := r.CancelCodeRequestAtomic(ctx, req.ID, nil); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("allowedFrom 空 err = %v, want errs.ErrInvalid", err)
		}
		// 空名单不该把单取消掉。
		fresh, _ := r.GetCodeRequest(ctx, req.ID)
		if fresh.Status != biz.CodeRequestSubmitted {
			t.Errorf("参数非法的调用把状态改成了 %q（应整单回滚）", fresh.Status)
		}
		if err := r.CancelCodeRequestAtomic(ctx, 987655, allowed); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("单不存在 err = %v, want errs.ErrNotFound", err)
		}
	})
}

// ③ UpdateCodeRequestIfStatus：正路径写进去；谓词落空一个字段都不写。
func TestQAR3UpdateCodeRequestIfStatusCas(t *testing.T) {
	r, ctx := qaR3RecodeRepo(t)
	toSubmitted := biz.CodeRequestStatusesLeadingTo(biz.CodeRequestSubmitted)

	req := qaR3OrphanReq(t, r, biz.CodeRequestDraft, 1)
	req.Status = biz.CodeRequestSubmitted
	req.Purpose = "提交后的用途"
	now := time.Now()
	req.SubmittedAt = &now
	if err := r.UpdateCodeRequestIfStatus(ctx, req, toSubmitted); err != nil {
		t.Fatalf("UpdateCodeRequestIfStatus（draft → submitted）: %v", err)
	}
	fresh, _ := r.GetCodeRequest(ctx, req.ID)
	if fresh.Status != biz.CodeRequestSubmitted {
		t.Errorf("status = %q, want submitted", fresh.Status)
	}
	if fresh.Purpose != "提交后的用途" {
		t.Errorf("purpose = %q, want 提交后的用途", fresh.Purpose)
	}
	if fresh.SubmittedAt == nil {
		t.Error("submitted_at 没写进去")
	}

	// 谓词落空：现在状态是 submitted，而名单只允许 draft/rejected → 必须 409 且不写任何字段。
	second := *fresh
	second.Purpose = "不该被写进去的用途"
	err := r.UpdateCodeRequestIfStatus(ctx, &second, toSubmitted)
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("谓词落空 err = %v, want errors.Is errs.ErrConflict", err)
	}
	again, _ := r.GetCodeRequest(ctx, req.ID)
	if again.Purpose != "提交后的用途" {
		t.Errorf("purpose = %q：CAS 落空却写了字段", again.Purpose)
	}
	if again.Status != biz.CodeRequestSubmitted {
		t.Errorf("status = %q, want submitted（CAS 落空不该改状态）", again.Status)
	}

	// 参数校验。
	if err := r.UpdateCodeRequestIfStatus(ctx, req, nil); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("allowedFrom 空 err = %v, want errs.ErrInvalid", err)
	}
	zero := &mechops.CodeRequest{}
	if err := r.UpdateCodeRequestIfStatus(ctx, zero, toSubmitted); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("id=0 err = %v, want errs.ErrInvalid", err)
	}
}

// ④ 12 轮 cancel-vs-approve 真库并发：互斥二分的不变式。
//
//	approved  ⇒ pending=0 且 approved 草稿=qty 且 assigned_codes 非空
//	cancelled ⇒ pending=0 且 approved 草稿=0 且 assigned_codes 为空
//
// 绝不允许第三种组合（QA-R3-03 的形态 B 正是"cancelled 却带 approved 草稿"）。
func TestQAR3CancelVsApproveRaceLeavesConsistentRow(t *testing.T) {
	db := codeRequestTestDB(t)
	r := New(db)
	ctx := context.Background()

	const rounds = 12
	var approvedRounds, cancelledRounds, lockSkips int
	for round := 0; round < rounds; round++ {
		req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestSubmitted, 2)
		drafts := qaR3Drafts(t, r, req.ID)
		if len(drafts) != 2 {
			t.Fatalf("round %d: 草稿 %d 条, want 2", round, len(drafts))
		}
		approver := uint64(73)
		now := time.Now()
		approved := *req
		approved.Status = biz.CodeRequestApproved
		approved.ApproverID = &approver
		approved.Approver = "QA 审批人"
		approved.ApprovedAt = &now
		approved.AssignedCodesJSON = fmt.Sprintf(`["XT5-SB010-ST-T01-%04d","XT5-SB010-ST-T01-%04d"]`,
			round*10+1, round*10+2)
		assignments := []biz.CodeAssignment{
			{ResourceID: drafts[0].ID, Code: fmt.Sprintf("XT5-SB010-ST-T01-%04d", round*10+1),
				EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
			{ResourceID: drafts[1].ID, Code: fmt.Sprintf("XT5-SB010-ST-T01-%04d", round*10+2),
				EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		}
		allowed := qaR3Cancelable()
		reqID := req.ID

		var wg sync.WaitGroup
		var cancelErr, approveErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if round%2 == 1 {
				time.Sleep(time.Duration(round%3) * time.Millisecond)
			}
			cancelErr = r.CancelCodeRequestAtomic(ctx, reqID, allowed)
		}()
		go func() {
			defer wg.Done()
			<-start
			if round%2 == 0 {
				time.Sleep(time.Duration(round%3) * time.Millisecond)
			}
			approveErr = r.AssignCodesAndApprove(ctx, &approved, assignments)
		}()
		close(start)
		wg.Wait()

		// r56（lockContention 兜底）之后：SQLite 的表级死锁与 MySQL 的 1213/1205 都已经是
		// `errs.ErrConflict`（→ 409），**不再有"跳过该轮"**：任何非 nil 且非 ErrConflict
		// 的错误都是会冒到 HTTP 层变 500 的东西，直接红。
		for what, err := range map[string]error{"cancel": cancelErr, "approve": approveErr} {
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
		approvedDrafts := qaR3ApprovedDrafts(t, r, reqID)
		switch fresh.Status {
		case biz.CodeRequestApproved:
			approvedRounds++
			if pending != 0 {
				t.Fatalf("round %d: approved 却仍有 %d 条 pending", round, pending)
			}
			if approvedDrafts != 2 {
				t.Fatalf("round %d: approved 但 approved 草稿 = %d, want 2", round, approvedDrafts)
			}
			if fresh.AssignedCodesJSON == "[]" || fresh.AssignedCodesJSON == "" {
				t.Fatalf("round %d: approved 但 assigned_codes_json = %q", round, fresh.AssignedCodesJSON)
			}
			if cancelErr == nil {
				t.Fatalf("round %d: 单是 approved 但取消也成功了（两者都成功 = 不一致）", round)
			}
		case biz.CodeRequestCancelled:
			cancelledRounds++
			if pending != 0 {
				t.Fatalf("round %d: cancelled 却仍有 %d 条 pending（QA-R3-03 形态 A 复发）", round, pending)
			}
			if approvedDrafts != 0 {
				t.Fatalf("round %d: cancelled 却带 %d 条 approved 草稿（QA-R3-03 形态 B 复发）", round, approvedDrafts)
			}
			if fresh.AssignedCodesJSON != "[]" {
				t.Fatalf("round %d: cancelled 却留了 assigned_codes_json = %q", round, fresh.AssignedCodesJSON)
			}
			if approveErr == nil {
				t.Fatalf("round %d: 单是 cancelled 但审批也成功了（两者都成功 = 不一致）", round)
			}
		default:
			t.Fatalf("round %d: 意外的终态 %q（既没批也没取消成功：cancel=%v approve=%v）",
				round, fresh.Status, cancelErr, approveErr)
		}
	}
	if approvedRounds+cancelledRounds == 0 {
		t.Error("12 轮全被 lock 竞争跳过了 —— 用例没压到并发")
	}
	t.Logf("12 轮：approved %d / cancelled %d；其中 lockContention 映射而来 %d 次；互斥二分不变式全成立",
		approvedRounds, cancelledRounds, lockSkips)
}

// ⑤ 12 轮 cancel-vs-resubmit（Ensure + CAS 提交）真库并发：cancelled ⇒ pending=0。
//
// 这是形态 A 的直接对撞：并发方会先 EnsureCodeDrafts（可能补出草稿）再 CAS 提交。
// 不变式：终态 cancelled ⇒ pending=0；终态 submitted ⇒ pending=qty（草稿齐全）。
func TestQAR3CancelVsResubmitRaceNoOrphan(t *testing.T) {
	db := codeRequestTestDB(t)
	r := New(db)
	ctx := context.Background()

	const rounds = 12
	const qty = 2
	var cancelledRounds, submittedRounds int
	for round := 0; round < rounds; round++ {
		req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestRejected, qty)
		allowed := qaR3Cancelable()
		toSubmitted := biz.CodeRequestStatusesLeadingTo(biz.CodeRequestSubmitted)
		reqID := req.ID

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
			cancelErr = r.CancelCodeRequestAtomic(ctx, reqID, allowed)
		}()
		go func() {
			defer wg.Done()
			<-start
			if round%2 == 0 {
				time.Sleep(time.Duration(round%3) * time.Millisecond)
			}
			// 重提的两步：Ensure 对齐草稿 → CAS 写状态。
			cur, gerr := r.GetCodeRequest(ctx, reqID)
			if gerr != nil {
				submitErr = gerr
				return
			}
			if _, _, err := r.EnsureCodeDrafts(ctx, cur); err != nil {
				submitErr = err
				return
			}
			now := time.Now()
			cur.Status = biz.CodeRequestSubmitted
			cur.SubmittedAt = &now
			submitErr = r.UpdateCodeRequestIfStatus(ctx, cur, toSubmitted)
		}()
		close(start)
		wg.Wait()

		// 同上：只允许 nil 或 errs.ErrConflict（锁竞争已被映射成 409）。
		for what, err := range map[string]error{"cancel": cancelErr, "submit": submitErr} {
			if err == nil || errors.Is(err, errs.ErrConflict) {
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
			// 注意：这里**不能**断言 submitErr != nil ——「先提交成功、随后被取消」是
			// 合法序列（submitted 本来就可以取消），终态 cancelled + pending=0 才是
			// 不变式。与 approve-vs-cancel 不同：approved 不可取消，所以那一边是严格互斥。
		case biz.CodeRequestSubmitted:
			submittedRounds++
			if pending != qty {
				t.Fatalf("round %d: submitted 但 pending = %d, want %d（草稿被取消了却还停在 submitted）",
					round, pending, qty)
			}
			if cancelErr == nil {
				t.Fatalf("round %d: 终态 submitted 但取消也成功了", round)
			}
		default:
			t.Fatalf("round %d: 意外的终态 %q（cancel=%v submit=%v）", round, fresh.Status, cancelErr, submitErr)
		}
	}
	if cancelledRounds+submittedRounds == 0 {
		t.Error("12 轮全被 lock 竞争跳过了 —— 用例没压到并发")
	}
	t.Logf("12 轮：cancelled %d 轮 / submitted %d 轮，cancelled⇒pending=0 全成立",
		cancelledRounds, submittedRounds)
}
