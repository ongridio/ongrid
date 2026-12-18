package authz

// ---------------------------------------------------------------------------
// QA（严过关）独立复核：PRD-001 §2.2.4 声明式收敛（PruneMechopsPolicies）
//
// 与工程师的 TestSeedConvergesMechopsRolePolicies 的差别（三处，都是"如果
// 实现写坏了、他我不会同时红"的差别）：
//
//	① 陈旧行不止 viewer 一条：D/S/V 三处收紧共 5 个 (sub,obj,act)，我逐条种、
//	   逐条断言，而不是只验 viewer 的 audit:list；
//	② **边界**要能从反面证明：`mechops_auditor`（前缀像但不是白名单）、
//	   mechops 角色的非 mechops obj 行、平台角色的通配行，三者都不能被删；
//	③ 回滚：删掉之后旧二进制重启会把旧矩阵 Add 回来 —— 断言"同一条行能再次
//	   AddPolicy 成功"，否则"回滚安全"只是注释里的一句话。
//
// 用独立 DSN：和工程师的 file:authz_seed_test 不共享内存库，避免任一方
// 的 cleanup 顺序影响另一方。
// ---------------------------------------------------------------------------

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	iammodel "github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

func qaPRD001Enforcer(t *testing.T) *Enforcer {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:qa_prd001_prune_test?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	enf, err := New(db, emptyMemberships{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	return enf
}

func qaPRD001Rows(t *testing.T, enf *Enforcer) [][]string {
	t.Helper()
	rows, err := enf.e.GetPolicy()
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	return rows
}

func qaPRD001Has(t *testing.T, enf *Enforcer, sub, dom, obj, act string) bool {
	t.Helper()
	for _, r := range qaPRD001Rows(t, enf) {
		if len(r) == 4 && r[0] == sub && r[1] == dom && r[2] == obj && r[3] == act {
			return true
		}
	}
	return false
}

// TestQAPRD001PruneRemovesEveryTightenedRow：本轮 §2.4 收紧的 5 条 p 行逐条删。
//
// 清单来自矩阵 diff（而不是从实现里读）：
//
//	D −audit:list  −audit:export      （M9 对 D 是「—」）
//	S −audit:list  −audit:export      （M9 对 S 是「—」）
//	V −audit:list                     （M9 对 V 是「—」）
func TestQAPRD001PruneRemovesEveryTightenedRow(t *testing.T) {
	enf := qaPRD001Enforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	base := len(qaPRD001Rows(t, enf))

	stale := [][4]string{
		{RoleMechopsOperator, "*", "mechops:audit:list", "read"},
		{RoleMechopsOperator, "*", "mechops:audit:export", "write"},
		{RoleMechopsSection, "*", "mechops:audit:list", "read"},
		{RoleMechopsSection, "*", "mechops:audit:export", "write"},
		{RoleMechopsViewer, "*", "mechops:audit:list", "read"},
	}
	for _, s := range stale {
		ok, err := enf.e.AddPolicy(s[0], s[1], s[2], s[3])
		if err != nil {
			t.Fatalf("plant %v: %v", s, err)
		}
		if !ok {
			t.Fatalf("plant %v: 行本来就在（上一轮的清理没生效？）", s)
		}
	}
	if got := len(qaPRD001Rows(t, enf)); got != base+len(stale) {
		t.Fatalf("种完陈旧行 = %d 行，want %d", got, base+len(stale))
	}

	// 收敛：走 SeedRolePolicies（生产启动路径），不是直接调 Prune。
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed#2: %v", err)
	}
	if got := len(qaPRD001Rows(t, enf)); got != base {
		t.Fatalf("收敛后 = %d 行，want %d（5 条陈旧行必须全删）", got, base)
	}
	for _, s := range stale {
		if qaPRD001Has(t, enf, s[0], s[1], s[2], s[3]) {
			t.Errorf("%v 仍在 p 表里 —— 收紧无效", s)
		}
	}
	// 三个角色的授权集合必须与矩阵逐条一致（不是"少删就行"，也不是"删多了"）。
	for _, role := range []string{RoleMechopsOperator, RoleMechopsSection, RoleMechopsViewer} {
		grants, err := enf.MechopsGrantsOf(ctx, role)
		if err != nil {
			t.Fatalf("grants %s: %v", role, err)
		}
		want := map[string]bool{}
		for _, k := range mechopsperm.KeysOf(role) {
			want[k] = true
		}
		if len(grants) != len(want) {
			t.Errorf("%s 的 casbin 授权 = %d 条，矩阵 %d 条（两者必须逐条相等）",
				role, len(grants), len(want))
		}
		for k := range want {
			if _, ok := grants[k]; !ok {
				t.Errorf("%s 在 casbin 侧缺 %s", role, k)
			}
		}
		for k := range grants {
			if !want[k] {
				t.Errorf("%s 在 casbin 侧多出 %s（矩阵里没有）", role, k)
			}
		}
	}
}

// TestQAPRD001PruneBoundaries：三重边界的反面证明。
//
// 每一条都是"写错了会删错东西"的具体形态：
//
//	① `mechops_auditor`（前缀像白名单但不在 5 个名字里）→ 保留；
//	② mechops 角色 + 非 mechops obj（例如平台菜单键）→ 保留；
//	③ 平台角色（member/org_admin/viewer）的行 → 一行都不能动；
//	④ g 行（成员关系）→ 一行都不能动。
func TestQAPRD001PruneBoundaries(t *testing.T) {
	enf := qaPRD001Enforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// ① 退役/自造角色 + mechops obj
	if _, err := enf.e.AddPolicy("mechops_auditor", "*", "mechops:audit:list", "read"); err != nil {
		t.Fatalf("plant mechops_auditor: %v", err)
	}
	// ② 白名单角色 + 非 mechops obj（一个假想的平台键）
	if _, err := enf.e.AddPolicy(RoleMechopsField, "*", "platform:reports:list", "read"); err != nil {
		t.Fatalf("plant foreign obj: %v", err)
	}
	// ④ 一条 mechops 角色的 g 行
	if _, err := enf.e.AddGroupingPolicy("1007", RoleMechopsField, "2"); err != nil {
		t.Fatalf("plant g row: %v", err)
	}

	before := len(qaPRD001Rows(t, enf))
	gBefore, err := enf.e.GetGroupingPolicy()
	if err != nil {
		t.Fatalf("get g: %v", err)
	}

	n, err := enf.PruneMechopsPolicies()
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 0 {
		t.Fatalf("无陈旧行时删了 %d 行，want 0（边界被击穿了）", n)
	}
	if got := len(qaPRD001Rows(t, enf)); got != before {
		t.Fatalf("p 行数 %d → %d，边界被击穿", before, got)
	}
	if !qaPRD001Has(t, enf, "mechops_auditor", "*", "mechops:audit:list", "read") {
		t.Error("mechops_auditor 的行被删了 —— 白名单被写成了前缀匹配")
	}
	if !qaPRD001Has(t, enf, RoleMechopsField, "*", "platform:reports:list", "read") {
		t.Error("mechops_field 的非 mechops obj 行被删了 —— 边界③没生效")
	}
	gAfter, err := enf.e.GetGroupingPolicy()
	if err != nil {
		t.Fatalf("get g#2: %v", err)
	}
	if len(gAfter) != len(gBefore) {
		t.Fatalf("g 行 %d → %d：收敛碰了成员关系", len(gBefore), len(gAfter))
	}
	// ③ 平台角色的通配行（member 的 read/write、org_admin 的 */*）
	for _, s := range [][4]string{
		{iammodel.MembershipRoleMember, "*", "*", "read"},
		{iammodel.MembershipRoleMember, "*", "*", "write"},
		{iammodel.MembershipRoleAdmin, "*", "*", "*"},
		{iammodel.MembershipRoleViewer, "*", "*", "read"},
	} {
		if !qaPRD001Has(t, enf, s[0], s[1], s[2], s[3]) {
			t.Errorf("平台行 %v 被删了 —— 收敛越界到平台角色", s)
		}
	}
}

// TestQAPRD001PruneIsIdempotentAndRollbackSafe：幂等 + 回滚双向收敛。
//
// 幂等：无差异 → 0 删除，行数不变。
// 回滚：老二进制的矩阵是"多给了 audit"的那一版，它启动时 AddPolicy 会成功把
// 旧行加回来（**证明 AddPolicy 对已删除的行仍然有效**），再回到新二进制又会被
// 删掉 —— 双向都收敛，所以运维步骤是"升级/回滚后重启"即可，没有手改 SQL。
func TestQAPRD001PruneIsIdempotentAndRollbackSafe(t *testing.T) {
	enf := qaPRD001Enforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	base := len(qaPRD001Rows(t, enf))

	for i := 0; i < 3; i++ {
		n, err := enf.PruneMechopsPolicies()
		if err != nil {
			t.Fatalf("prune#%d: %v", i, err)
		}
		if n != 0 {
			t.Fatalf("第 %d 次无差异 prune 删了 %d 行", i, n)
		}
		if got := len(qaPRD001Rows(t, enf)); got != base {
			t.Fatalf("第 %d 次 prune 后行数 %d != %d", i, got, base)
		}
	}

	// 回滚：老二进制的 SeedRolePolicies 会重新 Add 旧行 —— AddPolicy 必须返回 true。
	ok, err := enf.e.AddPolicy(RoleMechopsViewer, "*", "mechops:audit:list", "read")
	if err != nil {
		t.Fatalf("rollback add: %v", err)
	}
	if !ok {
		t.Fatal("回滚 AddPolicy 返回 false：旧二进制重启加不回旧矩阵")
	}
	if got := len(qaPRD001Rows(t, enf)); got != base+1 {
		t.Fatalf("回滚后 %d 行，want %d", got, base+1)
	}
	if _, err := enf.PruneMechopsPolicies(); err != nil {
		t.Fatalf("prune after rollback: %v", err)
	}
	if got := len(qaPRD001Rows(t, enf)); got != base {
		t.Fatalf("二次收敛后 %d 行，want %d", got, base)
	}
}

// TestQAPRD001SeededRowsEqualMatrix：p 表里的 mechops 行必须**恰好**等于矩阵，
// 不多不少（130 条）。这条是"播种 == 决策"的唯一硬约束。
func TestQAPRD001SeededRowsEqualMatrix(t *testing.T) {
	enf := qaPRD001Enforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	got := map[string]int{}
	for _, r := range qaPRD001Rows(t, enf) {
		if len(r) == 4 && mechopsRoleNames[r[0]] {
			got[r[0]+"|"+r[2]+"|"+r[3]]++
		}
	}
	want := map[string]int{}
	for _, p := range mechopsperm.ExpectedPolicies() {
		want[p[0]+"|"+p[2]+"|"+p[3]]++
	}
	if len(got) != len(want) {
		t.Fatalf("seeded mechops p 行 = %d 条，ExpectedPolicies = %d 条", len(got), len(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("矩阵有而 p 表没有（或条数不同）：%s（want %d, got %d）", k, v, got[k])
		}
	}
	for k := range got {
		if want[k] == 0 {
			t.Errorf("p 表有而矩阵没有：%s（陈旧行没被收敛掉）", k)
		}
	}
}
