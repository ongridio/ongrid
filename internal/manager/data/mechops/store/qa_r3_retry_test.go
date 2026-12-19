package store

// ---------------------------------------------------------------------------
// r3 / QA O-2 的**存储层**独立验收（真 SQLite）：撞键哨兵 + 事务回滚
//
// 为什么必须在真库上跑：唯一的判据是数据库驱动的**错误原文**
// （SQLite "UNIQUE constraint failed" / MySQL "Duplicate entry … ERR 1062"），
// 内存替身永远测不到它 —— 而 `isDuplicateKey` 就是靠这段原文分辨
// "能重试的撞键"与"不能重试的冲突"。
//
// 三组断言（docs/15 §5.5）：
//
//	① 草稿更新撞 `uk_res_code` → 错误命中 biz.ErrCodeSeqConflict **且**
//	   errs.ErrConflict（→ 409 mechops.conflict，不新造错误码）
//	② 事务**整单**回滚：多行赋码时前面的行也不能留下（单仍 submitted、
//	   草稿仍 pending + 仍是占位码）—— 只测 1 行看不出"整单"这件事
//	③ 撞键以外的冲突（草稿不是 pending / 单不是 submitted）**不能**被标成
//	   撞键哨兵：那会让 biz 对着一个已决状态白白重试三轮
//
// 另加判重谓词 `isDuplicateKey` 自己的表（认驱动原文，不认已包装的业务哨兵）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR3ReqSeq 让同一用例里建的多张单有不同单号（uk_code_req_no 是唯一的）。
var qaR3ReqSeq int

// qaR3SubmittedRequest 建一张 submitted 的申请单（自带 qty 条 pending 草稿）。
func qaR3SubmittedRequest(t *testing.T, r *Repo, qty int) (*mechops.CodeRequest, []uint64) {
	t.Helper()
	ctx := context.Background()
	// 单号带自增后缀：同一用例里建多张单时，uk_code_req_no 不能撞。
	qaR3ReqSeq++
	req := &mechops.CodeRequest{
		RequestNo: fmt.Sprintf("CR-20261218-90%02d", qaR3ReqSeq), ApplicantID: 7, Applicant: "QA 申请人",
		Dom: qaR3DomA(), SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: qty, Status: biz.CodeRequestSubmitted,
		AssignedCodesJSON: "[]", AssignedResourceIDsJSON: "[]",
	}
	if err := r.CreateCodeRequest(ctx, req); err != nil {
		t.Fatalf("CreateCodeRequest: %v", err)
	}
	ids, _, err := r.EnsureCodeDrafts(ctx, req)
	if err != nil {
		t.Fatalf("EnsureCodeDrafts: %v", err)
	}
	if len(ids) != qty {
		t.Fatalf("EnsureCodeDrafts 造了 %d 条草稿, want %d", len(ids), qty)
	}
	return req, ids
}

func qaR3DomA() string { return "dom:qa-r3-1" }

// qaR3ApprovedReq 把一张单改成"已批准"的入参（AssignCodesAndApprove 写的就是它）。
func qaR3ApprovedReq(req *mechops.CodeRequest, codes ...string) *mechops.CodeRequest {
	approver := uint64(99)
	now := time.Now()
	out := *req
	out.Status = biz.CodeRequestApproved
	out.ApproverID = &approver
	out.Approver = "QA 审批人"
	out.ApprovedAt = &now
	joined := "["
	for i, c := range codes {
		if i > 0 {
			joined += ","
		}
		joined += `"` + c + `"`
	}
	out.AssignedCodesJSON = joined + "]"
	return &out
}

// qaR3OccupyCode 让另一个活行先占住一个主码（模拟"并发的另一张单先落了库"）。
func qaR3OccupyCode(t *testing.T, r *Repo, code string) {
	t.Helper()
	if err := r.ctx(context.Background()).Create(&mechops.Resource{
		ResourceCode: code, Name: "QA 并发方的行", ResourceType: "tunnel_device",
		SiteCode: "ST-T01", SectionCode: "SEC-1", Dom: qaR3DomA(),
		Status: mechops.StatusUnknown, LifecycleState: mechops.LifecycleInService,
		CodeState: biz.CodeStateApproved,
	}).Error; err != nil {
		t.Fatalf("occupy code %s: %v", code, err)
	}
}

// TestQAR3AssignCodesAndApproveCollisionIsRetryableSentinel（①②）。
func TestQAR3AssignCodesAndApproveCollisionIsRetryableSentinel(t *testing.T) {
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req, ids := qaR3SubmittedRequest(t, repo, 2)

	// 第二行想要的号已被占用（第一行是"好"的）—— 这样才能验证**整单**回滚。
	taken := "XT5-SB010-ST-T01-0002"
	qaR3OccupyCode(t, repo, taken)

	approved := qaR3ApprovedReq(req, "XT5-SB010-ST-T01-0001", taken)
	err := repo.AssignCodesAndApprove(ctx, approved, []biz.CodeAssignment{
		{ResourceID: ids[0], Code: "XT5-SB010-ST-T01-0001", EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		{ResourceID: ids[1], Code: taken, EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
	})
	if err == nil {
		t.Fatal("撞 uk_res_code 必须失败，而不是静默改写")
	}
	// ① 哨兵 + 409 语义。
	if !errors.Is(err, biz.ErrCodeSeqConflict) {
		t.Errorf("err = %v, want 命中 biz.ErrCodeSeqConflict（biz 的重试谓词）", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want 命中 errs.ErrConflict（→ 409 mechops.conflict）", err)
	}
	if errors.Is(err, errs.ErrInvalid) || errors.Is(err, errs.ErrForbidden) {
		t.Errorf("err = %v 落到了 400/403（撞键是 409）", err)
	}

	// ② 整单回滚：单还是 submitted。
	fresh, gerr := repo.GetCodeRequest(ctx, req.ID)
	if gerr != nil {
		t.Fatalf("GetCodeRequest: %v", gerr)
	}
	if fresh.Status != biz.CodeRequestSubmitted {
		t.Errorf("回滚后 status = %q, want submitted", fresh.Status)
	}
	if fresh.AssignedCodesJSON != "[]" {
		t.Errorf("回滚后 assigned_codes_json = %q, want []（半截结果不能留在单上）", fresh.AssignedCodesJSON)
	}
	// ② 第一行（本该成功的那个）也不能留下：草稿仍 pending 且挂着占位码。
	for i, id := range ids {
		var d mechops.Resource
		if err := db.First(&d, id).Error; err != nil {
			t.Fatalf("read draft %d: %v", id, err)
		}
		if d.CodeState != biz.CodeStatePending {
			t.Errorf("回滚后草稿 %d 的 code_state = %q, want pending（否则重试不安全）", i+1, d.CodeState)
		}
		wantCode := biz.PendingCodeOf(req.RequestNo, i+1)
		if d.ResourceCode != wantCode {
			t.Errorf("回滚后草稿 %d 的 resource_code = %q, want 占位码 %q", i+1, d.ResourceCode, wantCode)
		}
	}
	// 占码的那一行（并发方）没被动过。
	var other mechops.Resource
	if err := db.Where("resource_code = ?", taken).First(&other).Error; err != nil {
		t.Fatalf("并发方的那一行不见了：%v", err)
	}
}

// TestQAR3AssignCodesAndApproveWithoutCollisionSucceeds：一次"正常"的审批落库
// （作为上面那条的对照组：同一份夹具，把占码去掉就成功）。
func TestQAR3AssignCodesAndApproveWithoutCollisionSucceeds(t *testing.T) {
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)
	req, ids := qaR3SubmittedRequest(t, repo, 1)

	code := "XT5-SB010-ST-T01-0001"
	approved := qaR3ApprovedReq(req, code)
	if err := repo.AssignCodesAndApprove(ctx, approved, []biz.CodeAssignment{
		{ResourceID: ids[0], Code: code, EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
	}); err != nil {
		t.Fatalf("正常赋码失败：%v", err)
	}
	var d mechops.Resource
	if err := db.First(&d, ids[0]).Error; err != nil {
		t.Fatalf("read draft: %v", err)
	}
	if d.CodeState != biz.CodeStateApproved || d.ResourceCode != code {
		t.Errorf("草稿 = {code_state:%q, resource_code:%q}, want {approved, %s}", d.CodeState, d.ResourceCode, code)
	}
	fresh, err := repo.GetCodeRequest(ctx, req.ID)
	if err != nil {
		t.Fatalf("GetCodeRequest: %v", err)
	}
	if fresh.Status != biz.CodeRequestApproved {
		t.Errorf("status = %q, want approved", fresh.Status)
	}
}

// TestQAR3AssignCodesAndApproveOtherConflictsAreNotSeqConflict（③）。
func TestQAR3AssignCodesAndApproveOtherConflictsAreNotSeqConflict(t *testing.T) {
	db := codeRequestTestDB(t)
	ctx := context.Background()
	repo := New(db)

	t.Run("草稿已不是 pending（别人先改了）→ 409 但不是撞键", func(t *testing.T) {
		req, ids := qaR3SubmittedRequest(t, repo, 1)
		if err := db.Model(&mechops.Resource{}).Where("id = ?", ids[0]).
			Update("code_state", biz.CodeStateApproved).Error; err != nil {
			t.Fatalf("tamper draft: %v", err)
		}
		err := repo.AssignCodesAndApprove(ctx, qaR3ApprovedReq(req, "XT5-SB010-ST-T09-0001"),
			[]biz.CodeAssignment{{ResourceID: ids[0], Code: "XT5-SB010-ST-T09-0001"}})
		if err == nil {
			t.Fatal("非 pending 草稿应失败")
		}
		if errors.Is(err, biz.ErrCodeSeqConflict) {
			t.Errorf("err = %v 被标成撞键哨兵（会让 biz 白重试三轮）", err)
		}
		if !errors.Is(err, errs.ErrConflict) {
			t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
		}
	})

	t.Run("申请单已不是 submitted（CAS 落空）→ 409 但不是撞键", func(t *testing.T) {
		req, ids := qaR3SubmittedRequest(t, repo, 1)
		if err := db.Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
			Update("status", biz.CodeRequestApproved).Error; err != nil {
			t.Fatalf("tamper request: %v", err)
		}
		err := repo.AssignCodesAndApprove(ctx, qaR3ApprovedReq(req, "XT5-SB010-ST-T09-0002"),
			[]biz.CodeAssignment{{ResourceID: ids[0], Code: "XT5-SB010-ST-T09-0002"}})
		if err == nil {
			t.Fatal("非 submitted 的申请单应失败")
		}
		if errors.Is(err, biz.ErrCodeSeqConflict) {
			t.Errorf("err = %v 被标成撞键哨兵（CAS 落空不是撞键）", err)
		}
		if !errors.Is(err, errs.ErrConflict) {
			t.Errorf("err = %v, want errors.Is errs.ErrConflict", err)
		}
		// 草稿没有被半改：整单回滚。
		var d mechops.Resource
		if err := db.First(&d, ids[0]).Error; err != nil {
			t.Fatalf("read draft: %v", err)
		}
		if d.CodeState != biz.CodeStatePending {
			t.Errorf("回滚后草稿 code_state = %q, want pending", d.CodeState)
		}
	})
}

// TestQAR3IsDuplicateKeyPredicate 是判重谓词自己的表。
//
// 两条纪律：
//
//	认**驱动原文**（SQLite / MySQL / Postgres 的四种拼写 + "duplicate" / "err 1062"）；
//	**不认**已经包装好的业务哨兵 —— `errors.Is(err, errs.ErrConflict)` 为真不代表
//	"数据库刚报了一次唯一键"，把它算进去，撞键以外的冲突会被当成可重试的撞键。
func TestQAR3IsDuplicateKeyPredicate(t *testing.T) {
	wrappedConflict := fmt.Errorf("%w: duplicate key", errs.ErrConflict)

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"SQLite 唯一键原文", errors.New("UNIQUE constraint failed: mechops_resources.resource_code"), true},
		{"MySQL 1062 原文", errors.New("Error 1062 (23000): Duplicate entry 'XT5-SB010-ST-T01-0001' for key 'uk_res_code'"), true},
		{"Postgres 原文", errors.New(`ERROR: duplicate key value violates unique constraint "uk_res_code"`), true},
		{"带 duplicate 字样", errors.New("duplicate code"), true},
		{"带 err 1062 字样", errors.New("err 1062"), true},
		{"大小写不敏感", errors.New("UNIQUE CONSTRAINT FAILED: x"), true},
		{"与唯一键无关的库错", errors.New("no such table: mechops_resources"), false},
		{"空消息", errors.New(""), false},
		{"已经包装好的业务哨兵（不算撞键）", wrappedConflict, false},
		{"撞键哨兵自身（已经是业务结论）", biz.ErrCodeSeqConflict, false},
		{"普通 409（不是库里报的）", fmt.Errorf("%w: draft is not pending", errs.ErrConflict), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isDuplicateKey(c.err); got != c.want {
				t.Errorf("isDuplicateKey(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}

	// uniqueViolation 的行为一字未改：撞键 → 包 errs.ErrConflict；其它错原样返回。
	if err := uniqueViolation(wrappedConflict); !errors.Is(err, errs.ErrConflict) {
		t.Errorf("uniqueViolation(已是 ErrConflict) = %v, want 原样（errors.Is 仍为真）", err)
	}
	if err := uniqueViolation(errors.New("UNIQUE constraint failed: x")); !errors.Is(err, errs.ErrConflict) {
		t.Errorf("uniqueViolation(撞键原文) = %v, want 包 errs.ErrConflict", err)
	}
	if err := uniqueViolation(errors.New("connection reset")); errors.Is(err, errs.ErrConflict) {
		t.Errorf("uniqueViolation(非撞键) = %v, want 原样（不能把普通错误变成 409）", err)
	}
}
