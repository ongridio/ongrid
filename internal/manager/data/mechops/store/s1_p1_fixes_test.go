package store

// ---------------------------------------------------------------------------
// S1 P 批两条「把规矩下沉到数据库」的修复的验收：
//
//	ISSUE-05  mechops_fa_members.member_role 加 CHECK —— 绕开 biz 也种不进
//	          非法角色（否则状态推导把它当 unknown，静默错算）。
//	ISSUE-06  Repo.UpdateItem 带「所属单据仍是 draft」谓词 —— 已提交的单据
//	          在 store 层就改不动（biz 层那道 409 之前还有一层）。
//
// 两条都**不走 biz**：直接 Exec / 直接调 store，这才是它们要守的边界。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// insertMemberRaw writes one fa_members row with raw SQL, bypassing AddMember.
// 这就是判据：biz 的校验在这条路径上根本不在场。
func insertMemberRaw(t *testing.T, repo *Repo, faID, resourceID uint64, role string) error {
	t.Helper()
	now := time.Now().UTC()
	return repo.db.Exec(`INSERT INTO mechops_fa_members
		(fa_id, resource_id, member_role, redundancy_group, weight, created_at, updated_at, delete_marker)
		VALUES (?, ?, ?, '', 1, ?, ?, 0)`,
		faID, resourceID, role, now, now).Error
}

// TestFaMemberRoleIsEnforcedByTheDatabase 覆盖 ISSUE-05 的验收：直接 SQL 插入
// 非法 member_role 必须被数据库拒绝，合法三态照常。
func TestFaMemberRoleIsEnforcedByTheDatabase(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	fa := seedFA(t, repo, "FA-CHECK-1", mechops.FaPatternChannel, "dom-a")

	t.Run("illegal_role_is_rejected", func(t *testing.T) {
		res := seedResource(t, repo, "CAM-ILLEGAL", "dom-a", "")
		// 'primary' 是这套系统里从没定义过的第四种角色。以前它能存进去，
		// 然后 DeriveFAState 把它当 unknown 处理 —— 不报错、只是算错。
		err := insertMemberRaw(t, repo, fa.ID, res.ID, "primary")
		if err == nil {
			t.Fatalf("member_role='primary' 被数据库接受了（CHECK 没生效）")
		}
	})

	t.Run("legal_roles_are_accepted", func(t *testing.T) {
		for i, role := range mechops.AllFaMemberRoles() {
			res := seedResource(t, repo, "CAM-OK-"+role, "dom-a", "")
			if err := insertMemberRaw(t, repo, fa.ID, res.ID, role); err != nil {
				t.Fatalf("合法角色 %q 被拒（第 %d 个）：%v", role, i, err)
			}
		}
	})
}

// TestFaMemberRoleCheckSurvivesMigration 覆盖迁移的两个前提：
//   - SQLite 加 CHECK 要重建表，**旧行必须保留**；
//   - 重复 Migrate 幂等（每次启动都会跑一次 AutoMigrate）。
func TestFaMemberRoleCheckSurvivesMigration(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	repo := New(db)
	fa := seedFA(t, repo, "FA-MIG-1", mechops.FaPatternChannel, "dom-a")
	res := seedResource(t, repo, "CAM-MIG", "dom-a", "")
	if err := insertMemberRaw(t, repo, fa.ID, res.ID, mechops.FaMemberRedundant); err != nil {
		t.Fatalf("insert before re-migrate: %v", err)
	}

	// 第二次迁移：模拟进程重启。CHECK 已存在时 GORM 不该重建/丢数据。
	if err := Migrate(db, false); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	var n int64
	if err := db.Table("mechops_fa_members").Where("delete_marker = 0").Count(&n).Error; err != nil {
		t.Fatalf("count after re-migrate: %v", err)
	}
	if n != 1 {
		t.Fatalf("重跑迁移后成员行数 = %d, want 1（旧数据必须保留）", n)
	}
	// CHECK 仍然生效（迁移没有把它丢掉）
	res2 := seedResource(t, repo, "CAM-MIG-2", "dom-a", "")
	if err := insertMemberRaw(t, repo, fa.ID, res2.ID, "primary"); err == nil {
		t.Fatal("重跑迁移后 CHECK 失效了：非法角色又能插进去")
	}
}

// TestUpdateItemRefusesSubmittedCheckAtStoreLayer 覆盖 ISSUE-06：不经 biz 直接
// 调 store.UpdateItem，已提交单据必须拿到 conflict，且一行都没落库。
func TestUpdateItemRefusesSubmittedCheckAtStoreLayer(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "CAM-LK", "dom-a", "")
	check := seedLedgerCheck(t, repo, "LC-LK", []uint64{res.ID})

	items, err := repo.ListItems(ctx, check.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	item := items[0]
	item.Result = mechops.LedgerItemCorrect

	// 先证 draft 期间**能**改：否则下面的"改不动"可能只是因为别的原因。
	if err := repo.UpdateItem(ctx, item); err != nil {
		t.Fatalf("draft 期间应允许修改：%v", err)
	}

	now := check.CreatedAt
	acc := 100.0
	check.SubmittedAt = &now
	check.Accuracy = &acc
	if err := repo.SubmitCheck(ctx, check); err != nil {
		t.Fatalf("submit: %v", err)
	}

	item.Result = mechops.LedgerItemWrong
	item.ErrorType = mechops.LedgerErrorMissing
	if err := repo.UpdateItem(ctx, item); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("已提交单据的明细应返回 conflict，得到：%v", err)
	}
	after, err := repo.ListItems(ctx, check.ID)
	if err != nil {
		t.Fatalf("list after: %v", err)
	}
	if after[0].Result != mechops.LedgerItemCorrect {
		t.Fatalf("result = %q, want correct（被拒的写入不能落库）", after[0].Result)
	}
}

// TestUpdateItemMissingItemIsNotFound 守住 0 行时两条错误路径的区别：
// 明细不存在仍是 404 语义（not found），不能一律报 conflict —— 否则前端会
// 把"这行没了"提示成"单子已提交"。
func TestUpdateItemMissingItemIsNotFound(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "CAM-NF", "dom-a", "")
	check := seedLedgerCheck(t, repo, "LC-NF", []uint64{res.ID})

	ghost := &mechops.LedgerCheckItem{
		ID: 999999, CheckID: check.ID, ResourceID: res.ID,
		Result: mechops.LedgerItemCorrect, Stratum: "camera|SEC-1",
	}
	err := repo.UpdateItem(ctx, ghost)
	if err == nil {
		t.Fatal("更新不存在的明细竟然成功了")
	}
	if errors.Is(err, errs.ErrConflict) {
		t.Fatalf("明细不存在应报 not found，不该报 conflict：%v", err)
	}
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("err = %v, want errs.ErrNotFound", err)
	}
}

// TestFaMemberRoleCheckIsAddedToAnExistingTable 覆盖**升级路径**：老库里的
// mechops_fa_members 没有 CHECK，新版本启动时会跑一次 AutoMigrate。
//
// 这条必须存在，否则「新装环境有约束、老环境没有」这种最尴尬的情况会一直绿：
// 前面三条用例都在 Migrate 之后建表，天然带 CHECK，证明不了升级有效。
func TestFaMemberRoleCheckIsAddedToAnExistingTable(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)

	// 1) 建一张"老版本"表：列与旧 schema 一致，不含 CHECK。
	oldDDL := `CREATE TABLE mechops_fa_members (
		id integer PRIMARY KEY AUTOINCREMENT,
		fa_id integer NOT NULL,
		resource_id integer NOT NULL,
		member_role varchar(16) NOT NULL,
		redundancy_group varchar(32) NOT NULL DEFAULT '',
		weight decimal(4,2) NOT NULL DEFAULT 1.00,
		created_at datetime,
		updated_at datetime,
		deleted_at datetime,
		delete_marker integer NOT NULL DEFAULT 0
	)`
	if err := db.Exec(oldDDL).Error; err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	// 2) 老数据：一行合法成员。
	now := time.Now().UTC()
	if err := db.Exec(`INSERT INTO mechops_fa_members
		(fa_id, resource_id, member_role, redundancy_group, weight, created_at, updated_at, delete_marker)
		VALUES (1, 1, 'required', '', 1, ?, ?, 0)`, now, now).Error; err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}

	// 3) 升级：正常启动时执行的同一次迁移。
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate over legacy table: %v", err)
	}

	// 4) 老行还在（SQLite 重建表必须把数据搬过去）。
	var n int64
	if err := db.Table("mechops_fa_members").Where("delete_marker = 0").Count(&n).Error; err != nil {
		t.Fatalf("count after upgrade: %v", err)
	}
	if n != 1 {
		t.Fatalf("升级后被保留的成员行 = %d, want 1", n)
	}
	// 5) 约束真的挂上了（不是只在新装环境生效）。
	if err := db.Exec(`INSERT INTO mechops_fa_members
		(fa_id, resource_id, member_role, redundancy_group, weight, created_at, updated_at, delete_marker)
		VALUES (1, 2, 'primary', '', 1, ?, ?, 0)`, now, now).Error; err == nil {
		t.Fatal("升级后 CHECK 没生效：老库里仍能插入 member_role='primary'")
	}
	var ddl string
	if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type='table' AND name='mechops_fa_members'`).Scan(&ddl).Error; err != nil {
		t.Fatalf("read ddl: %v", err)
	}
	if !strings.Contains(ddl, "chk_fa_member_role") {
		t.Fatalf("表 DDL 里没有约束名：%s", ddl)
	}
}
