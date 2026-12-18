package store

// ---------------------------------------------------------------------------
// r3 / QA-R3-04 的**存储层**独立验收（WAL 文件库：比 shared-cache 内存库更接近
// MySQL 的「等锁而不是立刻报错」，所以能直接把并发断言收紧成 5xx 防线）
//
// 缺陷（47 r54 探针 + 我在本地 SQLite 并发里同时复现、`d9f5f8ab` 修复）：
// `AssignCodesAndApprove` 事务内**先** UPDATE resources（草稿行）**最后**才 UPDATE
// code_requests；而 `CancelCodeRequestAtomic` / `EnsureCodeDrafts` 都是「申请单行 →
// 草稿行」→ 反向持锁 → InnoDB 1213 死锁 → 冒到 HTTP 是 500 mechops.internal。
//
// 修法：`AssignCodesAndApprove` 事务第一步先 `SELECT … FOR UPDATE`（仅 MySQL 方言）
// 锁申请单行，并在**持锁状态**下校验 `status == submitted`（不是 → `errs.ErrConflict`，
// 一个资源字段都不写）。SQLite 没有 FOR UPDATE（按方言跳过），所以**锁本身只能在
// 47 的 MySQL 上验**；本文件验的是两件本地能验的事：
//
//	① 逻辑那一半：非 submitted（approved / cancelled / draft）调 AssignCodesAndApprove
//	   → `errs.ErrConflict`（→ 409 语义，不是 500），且**一个字节都没写**；单不存在 → 404
//	② 并发那一半（WAL + busy_timeout 的文件库）：cancel-vs-approve 只允许出现
//	   **nil 或 `errs.ErrConflict`** —— 任何别的错误（例如驱动原文冒上来 = 500）都会红；
//	   并同时断言互斥二分的不变式
//
// 用 WAL 文件库而不是 `cache=shared` 内存库的原因：shared-cache 是**表级**锁且立刻报
// `database is locked/deadlocked`，SQLite 跳过 FOR UPDATE 后这个表级 ABBA 必然还在
// （与 MySQL 的行锁无关，纯测试环境产物）；WAL 下写者排队（busy_timeout），不会因为
// 表级锁互相打死，于是"只允许 nil 或 ErrConflict"这条断言才有意义。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR3WALRepo 建一个 WAL 文件库（写者排队，不互相打死）+ Repo。
func qaR3WALRepo(t *testing.T) (*Repo, context.Context) {
	t.Helper()
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "qa_r3_lock.db")) +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open wal sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, cerr := db.DB(); cerr == nil {
			_ = sqlDB.Close()
		}
	})
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return New(db), context.Background()
}

// qaR3ApproveArgs 给一张单造"审批通过"的入参 + 逐条赋码（码带轮次前缀，避免撞 uk）。
func qaR3ApproveArgs(req *mechops.CodeRequest, drafts []mechops.Resource, tag int) (*mechops.CodeRequest, []biz.CodeAssignment) {
	approver := uint64(81)
	now := time.Now()
	approved := *req
	approved.Status = biz.CodeRequestApproved
	approved.ApproverID = &approver
	approved.Approver = "QA 审批人"
	approved.ApprovedAt = &now
	codes := make([]string, 0, len(drafts))
	assignments := make([]biz.CodeAssignment, 0, len(drafts))
	for i := range drafts {
		code := fmt.Sprintf("XT5-SB010-ST-T01-%04d", tag*10+i+1)
		codes = append(codes, code)
		assignments = append(assignments, biz.CodeAssignment{
			ResourceID: drafts[i].ID, Code: code,
			EquipNameCode: "SB010", EquipPositionCode: "ST-T01",
		})
	}
	joined := "["
	for i, c := range codes {
		if i > 0 {
			joined += ","
		}
		joined += `"` + c + `"`
	}
	approved.AssignedCodesJSON = joined + "]"
	return &approved, assignments
}

// ① 非 submitted 的单：AssignCodesAndApprove 必须给 ErrConflict 且一个字节都不写。
func TestQAR3AssignRefusesNonSubmittedRequest(t *testing.T) {
	r, ctx := qaR3WALRepo(t)

	for _, status := range []string{
		biz.CodeRequestApproved, biz.CodeRequestCancelled, biz.CodeRequestDraft, biz.CodeRequestRejected,
	} {
		t.Run(status, func(t *testing.T) {
			req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestSubmitted, 2)
			if err := r.ctx(ctx).Model(&mechops.CodeRequest{}).Where("id = ?", req.ID).
				Update("status", status).Error; err != nil {
				t.Fatalf("set status %s: %v", status, err)
			}
			req.Status = status
			drafts := qaR3Drafts(t, r, req.ID)
			if len(drafts) != 2 {
				t.Fatalf("草稿 %d 条, want 2", len(drafts))
			}
			approved, assignments := qaR3ApproveArgs(req, drafts, int(req.ID))

			err := r.AssignCodesAndApprove(ctx, approved, assignments)
			if err == nil {
				t.Fatalf("status=%s 的单不该能赋码成功", status)
			}
			if !errors.Is(err, errs.ErrConflict) {
				t.Errorf("err = %v, want errors.Is errs.ErrConflict（→ 409，不是 500）", err)
			}
			if errors.Is(err, errs.ErrInvalid) {
				t.Errorf("err = %v：报成 400 了（这是状态冲突，不是入参问题）", err)
			}
			// 一个字节都没写：草稿仍 pending 且仍是占位码、申请单状态与 assigned_codes 未变。
			for i, d := range qaR3Drafts(t, r, req.ID) {
				if d.CodeState != biz.CodeStatePending {
					t.Errorf("草稿 %d 的 code_state = %q, want pending（不该被写）", i+1, d.CodeState)
				}
				if want := biz.PendingCodeOf(req.RequestNo, i+1); d.ResourceCode != want {
					t.Errorf("草稿 %d 的 resource_code = %q, want 占位码 %q", i+1, d.ResourceCode, want)
				}
			}
			fresh, _ := r.GetCodeRequest(ctx, req.ID)
			if fresh.Status != status {
				t.Errorf("申请单状态 = %q, want %q（不该被改）", fresh.Status, status)
			}
			if fresh.AssignedCodesJSON != "[]" {
				t.Errorf("assigned_codes_json = %q, want []（没有任何赋码凭据）", fresh.AssignedCodesJSON)
			}
		})
	}

	t.Run("单不存在 → ErrNotFound", func(t *testing.T) {
		ghost := &mechops.CodeRequest{ID: 986001, RequestNo: "CR-20261218-799999", Status: biz.CodeRequestApproved}
		err := r.AssignCodesAndApprove(ctx, ghost, []biz.CodeAssignment{{ResourceID: 1, Code: "XT5-SB010-ST-T01-0999"}})
		if !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("err = %v, want errors.Is errs.ErrNotFound", err)
		}
	})
}

// ② 正路径：加了持锁状态校验之后，正常审批仍然一次成功。
func TestQAR3AssignHappyPathAfterLockRead(t *testing.T) {
	r, ctx := qaR3WALRepo(t)
	req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestSubmitted, 2)
	drafts := qaR3Drafts(t, r, req.ID)
	approved, assignments := qaR3ApproveArgs(req, drafts, int(req.ID))

	if err := r.AssignCodesAndApprove(ctx, approved, assignments); err != nil {
		t.Fatalf("正常审批失败：%v", err)
	}
	fresh, _ := r.GetCodeRequest(ctx, req.ID)
	if fresh.Status != biz.CodeRequestApproved {
		t.Errorf("status = %q, want approved", fresh.Status)
	}
	if got := qaR3ApprovedDrafts(t, r, req.ID); got != 2 {
		t.Errorf("approved 草稿 = %d, want 2", got)
	}
	if got := qaR3Pending(t, r, req.ID); got != 0 {
		t.Errorf("pending = %d, want 0", got)
	}
	if fresh.AssignedCodesJSON == "[]" {
		t.Errorf("assigned_codes_json = %q, want 非空", fresh.AssignedCodesJSON)
	}
	// 再跑一次同一批 assignment：单已 approved → 必须 409 语义（不是 500），且草稿不被改。
	err := r.AssignCodesAndApprove(ctx, approved, assignments)
	if err == nil {
		t.Fatal("已批过的单不该再赋一次码")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("第二次赋码 err = %v, want errors.Is errs.ErrConflict", err)
	}
	if got := qaR3ApprovedDrafts(t, r, req.ID); got != 2 {
		t.Errorf("第二次赋码后 approved 草稿 = %d, want 2（不该新增）", got)
	}
}

// ③ 并发 cancel-vs-approve：**只允许出现 nil 或 errs.ErrConflict**，并同时断不变式。
//
// 这条就是 47 上那次 500 的本地对位：死锁/锁竞争若再冒出来，驱动原文既不是 nil 也
// 不是 ErrConflict → 直接红（而不只是记个日志跳过）。
func TestQAR3CancelVsApproveRaceOnlyConflictOrSuccess(t *testing.T) {
	r, ctx := qaR3WALRepo(t)

	const rounds = 16
	var approvedRounds, cancelledRounds, conflictRounds, lockMappedRounds int
	for round := 0; round < rounds; round++ {
		req := qaR3OrphanReqWithDrafts(t, r, biz.CodeRequestSubmitted, 2)
		drafts := qaR3Drafts(t, r, req.ID)
		if len(drafts) != 2 {
			t.Fatalf("round %d: 草稿 %d 条, want 2", round, len(drafts))
		}
		approved, assignments := qaR3ApproveArgs(req, drafts, round*20+1)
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
			approveErr = r.AssignCodesAndApprove(ctx, approved, assignments)
		}()
		close(start)
		wg.Wait()

		// **只允许 nil 或 errs.ErrConflict**（→ 409 可重试）。r56 的 lockContention 兜底
		// 落地之后，SQLite 的 `database is locked / deadlocked` 与 MySQL 的 1213/1205 都
		// 已经是 errs.ErrConflict，所以这里**不再有例外名单**：任何别的错误都算失败 ——
		// 那是会冒到 HTTP 层变 500 的东西（`mapError` 的 default）。
		for what, err := range map[string]error{"cancel": cancelErr, "approve": approveErr} {
			if err == nil || errors.Is(err, errs.ErrConflict) {
				// 顺带记账：哪几次是"锁竞争被判 409"（message 带 lock contention），
				// 这证明映射真的在真库路径上生效过（而不是只被测了纯函数）。
				if err != nil && strings.Contains(err.Error(), "lock contention") {
					lockMappedRounds++
				}
				continue
			}
			t.Fatalf("round %d: %s 返回了既非成功也非 errs.ErrConflict 的错误（会变成 500）：%v", round, what, err)
		}
		if cancelErr != nil {
			conflictRounds++
		}
		if approveErr != nil {
			conflictRounds++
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
			if pending != 0 || approvedDrafts != 2 {
				t.Fatalf("round %d: approved 但 pending=%d approved 草稿=%d（want 0/2）", round, pending, approvedDrafts)
			}
			if cancelErr == nil {
				t.Fatalf("round %d: 终态 approved 但取消也成功了", round)
			}
		case biz.CodeRequestCancelled:
			cancelledRounds++
			if pending != 0 || approvedDrafts != 0 {
				t.Fatalf("round %d: cancelled 但 pending=%d approved 草稿=%d（want 0/0）", round, pending, approvedDrafts)
			}
			if approveErr == nil {
				t.Fatalf("round %d: 终态 cancelled 但审批也成功了", round)
			}
		default:
			t.Fatalf("round %d: 意外终态 %q（cancel=%v approve=%v）", round, fresh.Status, cancelErr, approveErr)
		}
	}
	if approvedRounds == 0 || cancelledRounds == 0 {
		t.Errorf("16 轮里只出现了 approved=%d / cancelled=%d —— 没压到两种结局", approvedRounds, cancelledRounds)
	}
	t.Logf("16 轮（WAL 文件库）：approved %d / cancelled %d；失败全为 errs.ErrConflict（%d 次），"+
		"其中由 lockContention 映射而来 %d 次；无其它错误",
		approvedRounds, cancelledRounds, conflictRounds, lockMappedRounds)
}

// ---------------------------------------------------------------------------
// r56（61aeb215）的「锁竞争 → 409」兜底：自己的表驱动 + 真库注入
// ---------------------------------------------------------------------------

// TestQAR3LockContentionMapsTo409NotSeqConflict 钉兜底的**语义边界**（纯函数）。
//
// 三条不能错的边界：
//  1. 1213/1205/SQLite 锁竞争原文 → `errs.ErrConflict`（→ 409），**并保留驱动原文**
//     （4xx 不打服务端日志，审计行是唯一能把原始原因带回去的通道）；
//  2. **不能**命中 `biz.ErrCodeSeqConflict` —— 那是"撞键→重取号重试"的谓词，锁竞争
//     若也去重试只会放大争用；
//  3. `isDuplicateKey` 优先、且两者互斥：1062 仍是撞键（走重取号），1213 不是撞键。
func TestQAR3LockContentionMapsTo409NotSeqConflict(t *testing.T) {
	lockMsgs := []string{
		"Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction",
		"Error 1205 (HY000): Lock wait timeout exceeded; try restarting transaction",
		"database is locked (5) (SQLITE_BUSY)",
		"database table is locked: database is deadlocked (6)",
		"err 1213",
	}
	for _, msg := range lockMsgs {
		label := msg
		if len(label) > 24 {
			label = label[:24]
		}
		t.Run("锁竞争 → ErrConflict："+label, func(t *testing.T) {
			raw := errors.New(msg)
			if !isLockContention(raw) {
				t.Fatalf("isLockContention(%q) = false, want true", msg)
			}
			mapped := lockContention(raw)
			if !errors.Is(mapped, errs.ErrConflict) {
				t.Errorf("mapped = %v, want errors.Is errs.ErrConflict（→ 409，不是 500）", mapped)
			}
			// ② 重试谓词不能吃它。
			if errors.Is(mapped, biz.ErrCodeSeqConflict) {
				t.Errorf("mapped = %v 命中了 ErrCodeSeqConflict（锁竞争会去重取号重试 → 放大争用）", mapped)
			}
			// ① 驱动原文保留。
			if !strings.Contains(mapped.Error(), msg) {
				t.Errorf("mapped = %q 丢了驱动原文 %q（审计要能区分「锁竞争」与「真冲突」）", mapped.Error(), msg)
			}
			// 不是 400。
			if errors.Is(mapped, errs.ErrInvalid) {
				t.Errorf("mapped = %v 落到了 400（锁竞争是 409）", mapped)
			}
			// ③ 1213/1205 也不能被 isDuplicateKey 误判成撞键。
			if isDuplicateKey(raw) {
				t.Errorf("isDuplicateKey(%q) = true（1213/1205 不该被判成唯一键冲突）", msg)
			}
		})
	}

	// 1062（真撞键）仍走撞键那条：uniqueViolation 不回声、且不是锁竞争。
	dupErr := errors.New("Error 1062 (23000): Duplicate entry 'XT5-SB010-ST-T01-0001' for key 'uk_res_code'")
	if isLockContention(dupErr) {
		t.Error("isLockContention(1062) = true（撞键不是锁竞争）")
	}
	wrapped := lockContention(uniqueViolation(dupErr))
	if !errors.Is(wrapped, errs.ErrConflict) {
		t.Errorf("lockContention(uniqueViolation(1062)) = %v, want errors.Is errs.ErrConflict", wrapped)
	}
	if strings.Contains(wrapped.Error(), "lock contention") {
		t.Errorf("1062 被包成了锁竞争：%v", wrapped)
	}
	if !strings.Contains(wrapped.Error(), "duplicate key") {
		t.Errorf("1062 的 uniqueViolation 形状变了：%v", wrapped)
	}

	// 已经是业务哨兵的（ErrConflict / ErrCodeSeqConflict）原样返回，不重复包。
	for _, already := range []error{
		errs.ErrConflict,
		fmt.Errorf("%w: some conflict", errs.ErrConflict),
		fmt.Errorf("%w: resource code already taken", biz.ErrCodeSeqConflict),
	} {
		got := lockContention(already)
		if got != already {
			t.Errorf("lockContention(%v) = %v, want 原样返回（已包装的哨兵不重复包）", already, got)
		}
	}
	if errors.Is(lockContention(errs.ErrConflict), biz.ErrCodeSeqConflict) {
		t.Error("普通 ErrConflict 不该被说成撞键哨兵")
	}

	// nil 安全 + 非锁竞争错误原样返回（不能把 400/404 变成 409）。
	if lockContention(nil) != nil {
		t.Error("lockContention(nil) != nil")
	}
	other := errors.New("no such table: mechops_resources")
	if got := lockContention(other); got != other {
		t.Errorf("lockContention(非锁竞争) = %v, want 原样返回", got)
	}
	if isLockContention(other) {
		t.Error("isLockContention(no such table) = true")
	}
}

// TestQAR3WriteUnderRealLockBecomesConflict 是"接对了线"的证据（真库注入，不是纯函数）。
//
// 手法：`busy_timeout` 调短到 60ms，用**另一条连接** `BEGIN IMMEDIATE` 抢住写锁，
// 再让 repo 去写 → SQLite 报 `database is locked (5) (SQLITE_BUSY)` → store 必须把它
// 变成 `errs.ErrConflict`（不是原文冒上去、也不是 500）。释放锁之后再写一次要成功
// （兜底不能把正常路径弄坏）。
func TestQAR3WriteUnderRealLockBecomesConflict(t *testing.T) {
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "qa_r3_inject.db")) +
		"?_pragma=busy_timeout(60)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, cerr := db.DB(); cerr == nil {
			_ = sqlDB.Close() // 必须先关连接池，否则 t.TempDir 清不掉（Windows 会占着文件）
		}
	})
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	r := New(db)
	ctx := context.Background()
	req := qaR3OrphanReq(t, r, biz.CodeRequestDraft, 1)
	allowed := biz.CodeRequestStatusesLeadingTo(biz.CodeRequestSubmitted)

	sqlDB, derr := db.DB()
	if derr != nil {
		t.Fatalf("db.DB: %v", derr)
	}
	conn, cerr := sqlDB.Conn(ctx)
	if cerr != nil {
		t.Fatalf("Conn: %v", cerr)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}

	req.Status = biz.CodeRequestSubmitted
	werr := r.UpdateCodeRequestIfStatus(ctx, req, allowed)
	if werr == nil {
		t.Fatal("写锁被占着却写成功了 —— 注入没生效")
	}
	if !errors.Is(werr, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict（200 个并发下的 1213/BUSY 都要落 409）", werr)
	}
	if errors.Is(werr, biz.ErrCodeSeqConflict) {
		t.Errorf("err = %v 命中了 ErrCodeSeqConflict（锁竞争不该进重取号重试）", werr)
	}
	if !strings.Contains(werr.Error(), "lock contention") {
		t.Errorf("err = %q 不是由 lockContention 映射来的（说明这条写没接上兜底）", werr.Error())
	}
	if !strings.Contains(strings.ToLower(werr.Error()), "database is locked") {
		t.Errorf("err = %q 丢了驱动原文", werr.Error())
	}
	// 被拒的写不该落任何字段。
	fresh, gerr := r.GetCodeRequest(ctx, req.ID)
	if gerr != nil {
		t.Fatalf("GetCodeRequest: %v", gerr)
	}
	if fresh.Status != biz.CodeRequestDraft {
		t.Errorf("status = %q, want draft（被锁拒绝的写一个字都不该落）", fresh.Status)
	}

	// 放锁后同样的写必须成功（兜底不能把正常路径弄坏）。
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatalf("ROLLBACK: %v", err)
	}
	req.Status = biz.CodeRequestSubmitted
	if err := r.UpdateCodeRequestIfStatus(ctx, req, allowed); err != nil {
		t.Fatalf("放锁后写失败：%v", err)
	}
	after, _ := r.GetCodeRequest(ctx, req.ID)
	if after.Status != biz.CodeRequestSubmitted {
		t.Errorf("status = %q, want submitted", after.Status)
	}
}
