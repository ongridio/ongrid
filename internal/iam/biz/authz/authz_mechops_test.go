package authz

import (
	"context"
	"io"
	"log/slog"
	"sort"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	iammodel "github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// emptyMemberships 是测试用的最小 MembershipSource。
//
// 上游把 `New(db, log)` 改成 `New(db, memberships, log)`（OIDC/成员来源装配），
// 而本文件与 qa_prd001_prune_test.go 只验策略矩阵（SeedRolePolicies /
// PruneMechopsPolicies），压根不碰 grants/成员派生 —— 给一个"没有成员"的实现即可，
// 不必为这两个用例造 org_memberships 行。
//
// ⚠️ 用它可以断言 `Enforce(role, …)` / `MechopsGrantsOf(role)`（策略矩阵），但
// **不能**拿它断言 `Allow` / `AllowAnyOrg` 的"放行"：`allowIn` 遍历
// `CurrentGrants` 的行，这里恒返回空切片 ⇒ `Allow` **恒 false**，那样的断言是
// **恒假的绿**（写了也测不到东西）。要断言放行请换一个会返回成员行的 fake
// （见 `qa_t51_rollback_mechanism_test.go` 的 `qaFakeMemberships` +
// `TestQAAllowReadsMembershipsNotGroupingRows`）。
type emptyMemberships struct{}

func (emptyMemberships) CurrentGrants(context.Context, uint64) ([]iammodel.OrgMembership, error) {
	return nil, nil
}

func newTestEnforcer(t *testing.T) *Enforcer {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:authz_seed_test?mode=memory&cache=shared"), &gorm.Config{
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

// policyLen is the current p-row count (the #64 "row count" metric).
func policyLen(enf *Enforcer) int {
	policies, err := enf.e.GetPolicy()
	if err != nil {
		return -1
	}
	return len(policies)
}

// TestSeedRolePoliciesIsIdempotent is #64: seeding twice must leave the row
// count unchanged, and the mechops matrix must be present after the first run.
func TestSeedRolePoliciesIsIdempotent(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()

	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	first := policyLen(enf)
	if want := len(rolePolicies) + len(mechopsPolicies()); first != want {
		t.Fatalf("policy rows after first seed = %d, want %d (base %d + mechops %d)",
			first, want, len(rolePolicies), len(mechopsPolicies()))
	}

	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if second := policyLen(enf); second != first {
		t.Fatalf("policy rows after second seed = %d, want %d (must be stable)", second, first)
	}
}

// TestMechopsRolePoliciesAuthorizeMatrix drives the seeded rows through casbin
// end-to-end: check the matrix actually gates the calls.
//
// It stays as a regression test for `Enforce` on mechops objects even though the
// mechops decision path no longer calls Enforce (T-51 §1.4): the rows are still
// in the policy table, so "what casbin would say" must not quietly diverge from
// the matrix.
//
// ⚠️ 合并 upstream 后 casbin 请求的第一段是**角色**而不是用户 id：上游把
// model.conf 的 matcher 从 `g(r.sub, p.sub, r.dom) && …` 改成 `r.role == p.sub && …`
// （`db537932`/`r = role, dom, obj, act`），成员关系改由 `MembershipSource` 每次
// 读库解析（见 authz.go 的 allowIn：`e.Enforce(row.Role, orgID, obj, act)`）。
// 所以这里直接拿角色名当 sub 传，不再造 g 行 —— g 行现在是"给旧 Manager 看的
// 兼容镜像，永不参与授权"。
func TestMechopsRolePoliciesAuthorizeMatrix(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const dom = "7"

	cases := []struct {
		role, obj, act string
		want           bool
	}{
		{RoleMechopsAdmin, "mechops:resources:write", "write", true},
		{RoleMechopsAdmin, "mechops:iam:list", "read", true},
		{RoleMechopsAdmin, "mechops:inspection:plan", "write", true},
		{RoleMechopsOperator, "mechops:alerts:ack", "write", true},
		{RoleMechopsOperator, "mechops:resources:export", "write", true},
		{RoleMechopsOperator, "mechops:resources:write", "write", false},
		{RoleMechopsOperator, "mechops:iam:list", "read", false},
		// PRD-001 §2.4 M9：平台管理对 D 是「—」，所以两个审计键都不该有。
		{RoleMechopsOperator, "mechops:audit:list", "read", false},
		{RoleMechopsOperator, "mechops:audit:export", "write", false},
		// §2.4 M5「执行」/ M6「回填」/ M8「使用」：D 新增的三个键。
		{RoleMechopsOperator, "mechops:inspection:write", "write", true},
		{RoleMechopsOperator, "mechops:knowledge:write", "write", true},
		{RoleMechopsOperator, "mechops:h5:use", "read", true},
		// Section (S 路段管理员): domain-scoped writes and exports are granted,
		// config-class and A/D-only triage keys are not. T-51 gives S the
		// plan key and takes nothing away.
		{RoleMechopsSection, "mechops:resources:write", "write", true},
		{RoleMechopsSection, "mechops:sites:write", "write", true},
		{RoleMechopsSection, "mechops:status:export", "write", true},
		{RoleMechopsSection, "mechops:inspection:plan", "write", true},
		{RoleMechopsSection, "mechops:types:write", "write", false},
		{RoleMechopsSection, "mechops:collect:write", "write", false},
		{RoleMechopsSection, "mechops:status:manual", "write", false},
		{RoleMechopsSection, "mechops:iam:list", "read", false},
		// §2.4 M9：S 也收回两个审计键；M4「域内读写」给她 orders:action。
		{RoleMechopsSection, "mechops:audit:list", "read", false},
		{RoleMechopsSection, "mechops:audit:export", "write", false},
		{RoleMechopsSection, "mechops:orders:action", "write", true},
		{RoleMechopsViewer, "mechops:resources:list", "read", true},
		{RoleMechopsViewer, "mechops:alerts:ack", "write", false},
		// V is denied the three exports (P0-3.1) and performance (P0-3.2).
		{RoleMechopsViewer, "mechops:resources:export", "write", false},
		{RoleMechopsViewer, "mechops:performance:list", "read", false},
		// §2.4 M9 + M8：V 收回 audit:list，换来 h5:use（只读入口）。
		// 她的"H5 只读"由写键缺失表达 —— 下面两条必须一直是 false。
		{RoleMechopsViewer, "mechops:audit:list", "read", false},
		{RoleMechopsViewer, "mechops:h5:use", "read", true},
		{RoleMechopsViewer, "mechops:orders:write", "write", false},
		{RoleMechopsViewer, "mechops:inspection:write", "write", false},
		// F executes, never plans (P0-1.2).
		{RoleMechopsField, "mechops:h5:use", "read", true},
		{RoleMechopsField, "mechops:inspection:write", "write", true},
		{RoleMechopsField, "mechops:inspection:plan", "write", false},
		{RoleMechopsField, "mechops:resources:write", "write", false},
	}
	for _, tc := range cases {
		// 一次只判一个角色（新模型下 Enforce 的第一段就是角色，天然不会叠加）。
		got, err := enf.e.Enforce(tc.role, dom, tc.obj, tc.act)
		if err != nil {
			t.Fatalf("enforce: %v", err)
		}
		if got != tc.want {
			t.Errorf("%s → (%s, %s) = %v, want %v", tc.role, tc.obj, tc.act, got, tc.want)
		}
	}
}

// TestSeededPoliciesMatchSharedMatrix is the assertion that replaces
// TestMechopsMatrixMatchesFrozenCounts' iam-local self-consistency.
//
// The old test pinned 28 / 78 and only compared the package against itself, so
// the iam copy drifted 8 keys and a whole role away from biz/mechops while it
// stayed green. Now both sides read mechopsperm, and this test proves the rows
// that actually get seeded are exactly the rows the matrix declares.
func TestSeededPoliciesMatchSharedMatrix(t *testing.T) {
	// PRD-001 §2.4：45 / 27 / 30 / 15 / 13 = 130。
	if got := len(mechopsPolicies()); got != 130 {
		t.Fatalf("mechops p rows = %d, want 130 (45/27/30/15/13)", got)
	}
	want := map[string]bool{}
	for _, p := range mechopsperm.ExpectedPolicies() {
		want[p[0]+"|"+p[1]+"|"+p[2]+"|"+p[3]] = true
	}
	got := map[string]bool{}
	for _, p := range mechopsPolicies() {
		got[strings.Join(p, "|")] = true
	}
	if len(want) != len(got) {
		t.Fatalf("seeded rows = %d, matrix expects %d", len(got), len(want))
	}
	for row := range want {
		if !got[row] {
			t.Errorf("matrix row %q is not seeded", row)
		}
	}
	for row := range got {
		if !want[row] {
			t.Errorf("seeded row %q is not in the matrix", row)
		}
	}
	// The five roles must all be there — dropping field silently is exactly the
	// drift this test exists for.
	seenRoles := map[string]bool{}
	for _, p := range mechopsPolicies() {
		seenRoles[p[0]] = true
	}
	var roles []string
	for role := range seenRoles {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	if len(roles) != 5 {
		t.Fatalf("seeded roles = %v, want the 5-role A/D/S/V/F set", roles)
	}
}

// TestMechopsGrantsOfMatchesMatrix covers the read the decision path uses: the
// expanded grant set of every role must equal the matrix, and unknown / retired
// names must expand to nothing rather than to an error or to everything.
func TestMechopsGrantsOfMatchesMatrix(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, role := range mechopsperm.Roles {
		grants, err := enf.MechopsGrantsOf(ctx, role)
		if err != nil {
			t.Fatalf("grants of %s: %v", role, err)
		}
		want := map[string]bool{}
		for _, key := range mechopsperm.KeysOf(role) {
			want[key] = true
		}
		if len(grants) != len(want) {
			t.Fatalf("%s grants %d keys, matrix says %d", role, len(grants), len(want))
		}
		for key := range want {
			if _, ok := grants[key]; !ok {
				t.Errorf("%s is missing key %q", role, key)
			}
		}
	}
	// Admin's nil row must expand through the p rows, not be assumed.
	admin, err := enf.MechopsGrantsOf(ctx, RoleMechopsAdmin)
	if err != nil {
		t.Fatalf("admin grants: %v", err)
	}
	if len(admin) != mechopsperm.KeyCount {
		t.Fatalf("admin grants = %d keys, want %d", len(admin), mechopsperm.KeyCount)
	}
	// Retired / unknown role names converge to "nothing", not to an error.
	for _, name := range []string{"mechops_auditor", "member", ""} {
		grants, err := enf.MechopsGrantsOf(ctx, name)
		if err != nil {
			t.Fatalf("grants of %q must not error: %v", name, err)
		}
		if len(grants) != 0 {
			t.Errorf("grants of %q = %d keys, want 0", name, len(grants))
		}
	}
}

// TestMechopsRoleOfUsesWhitelist guards R-10: a historical `mechops_auditor`
// g row must resolve to "no mechops role", never to a live role via a
// prefix match.
func TestMechopsRoleOfUsesWhitelist(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	const user, org = uint64(42), uint64(7)
	if _, err := enf.e.AddGroupingPolicy(uidStr(user), "mechops_auditor", oidStr(org)); err != nil {
		t.Fatalf("add stale row: %v", err)
	}
	if _, err := enf.e.AddGroupingPolicy(uidStr(user), iammodel.MembershipRoleMember, oidStr(org)); err != nil {
		t.Fatalf("add platform row: %v", err)
	}
	role, found, err := enf.MechopsRoleOf(ctx, user, "dom:7")
	if err != nil {
		t.Fatalf("role of: %v", err)
	}
	if found || role != "" {
		t.Fatalf("mechops_auditor resolved to %q (found=%v), want no role", role, found)
	}
	// A live grant is found, and both dom spellings work.
	if err := enf.SetMechopsRole(ctx, user, org, RoleMechopsSection); err != nil {
		t.Fatalf("set mechops role: %v", err)
	}
	for _, dom := range []string{"7", "dom:7"} {
		role, found, err = enf.MechopsRoleOf(ctx, user, dom)
		if err != nil {
			t.Fatalf("role of %q: %v", dom, err)
		}
		if !found || role != RoleMechopsSection {
			t.Fatalf("role of %q = (%q,%v), want (%q,true)", dom, role, found, RoleMechopsSection)
		}
	}
	// Multi-centre (D-4): the same user may hold a different role per centre.
	if err := enf.SetMechopsRole(ctx, user, 9, RoleMechopsField); err != nil {
		t.Fatalf("set second centre: %v", err)
	}
	roles, err := enf.MechopsRolesOf(ctx, user)
	if err != nil {
		t.Fatalf("roles of: %v", err)
	}
	if roles["7"] != RoleMechopsSection || roles["9"] != RoleMechopsField {
		t.Fatalf("roles = %v, want {7:section, 9:field}", roles)
	}
	if len(roles) != 2 {
		t.Fatalf("roles = %v, want exactly the two mechops rows", roles)
	}
}

// TestSyncMembershipLeavesMechopsRowAndReplacesPlatformRow is the T51-03
// invariant, asserted in both directions: the platform row is replaced, the
// mechops row is untouched, and RevokeMembership still wipes everything.
func TestSyncMembershipLeavesMechopsRowAndReplacesPlatformRow(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	const user, org = uint64(77), uint64(7)

	if err := enf.SyncMembership(ctx, user, org, iammodel.MembershipRoleMember); err != nil {
		t.Fatalf("sync member: %v", err)
	}
	if err := enf.SetMechopsRole(ctx, user, org, RoleMechopsField); err != nil {
		t.Fatalf("set mechops role: %v", err)
	}

	// Changing the platform role must not disturb the mechops grant.
	if err := enf.SyncMembership(ctx, user, org, iammodel.MembershipRoleViewer); err != nil {
		t.Fatalf("sync viewer: %v", err)
	}
	rows := groupingRows(t, enf, user, org)
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want 1 platform + 1 mechops", rows)
	}
	if !rows[iammodel.MembershipRoleViewer] {
		t.Errorf("platform row not replaced: %v", rows)
	}
	if rows[iammodel.MembershipRoleMember] {
		t.Errorf("old platform row survived: %v", rows)
	}
	if !rows[RoleMechopsField] {
		t.Errorf("mechops row was erased by SyncMembership: %v", rows)
	}

	// A second change keeps the invariant (still exactly one platform row).
	if err := enf.SyncMembership(ctx, user, org, iammodel.MembershipRoleAdmin); err != nil {
		t.Fatalf("sync admin: %v", err)
	}
	rows = groupingRows(t, enf, user, org)
	if len(rows) != 2 || !rows[iammodel.MembershipRoleAdmin] || !rows[RoleMechopsField] {
		t.Fatalf("rows after second change = %v, want admin + field", rows)
	}

	// RevokeMembership still removes EVERY row: leaving the org means losing
	// every role in it, mechops included.
	if err := enf.RevokeMembership(ctx, user, org); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if rows = groupingRows(t, enf, user, org); len(rows) != 0 {
		t.Fatalf("rows after revoke = %v, want none", rows)
	}
}

// TestSetMechopsRoleReplacesOnlyThatCentre pins the (user, org, role) atomic
// unit: setting a role in one centre must not touch another centre's role, and
// role=="" clears just that centre.
func TestSetMechopsRoleReplacesOnlyThatCentre(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	const user = uint64(88)

	if err := enf.SetMechopsRole(ctx, user, 7, RoleMechopsSection); err != nil {
		t.Fatalf("set 7: %v", err)
	}
	if err := enf.SetMechopsRole(ctx, user, 9, RoleMechopsField); err != nil {
		t.Fatalf("set 9: %v", err)
	}
	// Change 7 only.
	if err := enf.SetMechopsRole(ctx, user, 7, RoleMechopsAdmin); err != nil {
		t.Fatalf("re-set 7: %v", err)
	}
	roles, err := enf.MechopsRolesOf(ctx, user)
	if err != nil {
		t.Fatalf("roles: %v", err)
	}
	if roles["7"] != RoleMechopsAdmin || roles["9"] != RoleMechopsField {
		t.Fatalf("roles = %v, want {7:admin, 9:field}", roles)
	}
	// Idempotent re-set of the same triple is a no-op, not a duplicate row.
	if err := enf.SetMechopsRole(ctx, user, 7, RoleMechopsAdmin); err != nil {
		t.Fatalf("idempotent re-set: %v", err)
	}
	if rows := groupingRows(t, enf, user, 7); len(rows) != 1 {
		t.Fatalf("rows for (user,7) = %v, want exactly one", rows)
	}
	// Clearing one centre leaves the other alone.
	if err := enf.SetMechopsRole(ctx, user, 7, ""); err != nil {
		t.Fatalf("clear 7: %v", err)
	}
	roles, err = enf.MechopsRolesOf(ctx, user)
	if err != nil {
		t.Fatalf("roles: %v", err)
	}
	if _, ok := roles["7"]; ok {
		t.Fatalf("centre 7 still has role %q after clear", roles["7"])
	}
	if roles["9"] != RoleMechopsField {
		t.Fatalf("clearing centre 7 dropped centre 9 (%v)", roles)
	}
	// An invalid role name is rejected, and nothing is left behind.
	if err := enf.SetMechopsRole(ctx, user, 7, "mechops_auditor"); err == nil {
		t.Fatal("SetMechopsRole accepted a non-mechops role name")
	}
	if rows := groupingRows(t, enf, user, 7); len(rows) != 0 {
		t.Fatalf("rows for (user,7) = %v after a rejected grant, want none", rows)
	}
}

// groupingRows returns the set of role names the (user, org) pair holds.
func groupingRows(t *testing.T, enf *Enforcer, user, org uint64) map[string]bool {
	t.Helper()
	rows, err := enf.e.GetFilteredGroupingPolicy(0, uidStr(user), "", oidStr(org))
	if err != nil {
		t.Fatalf("list groupings: %v", err)
	}
	out := map[string]bool{}
	for _, g := range rows {
		if len(g) >= 3 && g[2] == oidStr(org) {
			out[g[1]] = true
		}
	}
	return out
}

// TestSeedConvergesMechopsRolePolicies 是 PRD-001 §2.2.4 的收敛验收。
//
// 场景：库里残留着一条"矩阵里已经没有"的 p 行（现实中是上一版二进制播下的
// `p, mechops_viewer, *, mechops:audit:list, read`）。AddPolicy 只加不删，所以
// 只要 SeedRolePolicies 不做收敛，那条旧行就会一直在 —— 于是
// `MechopsGrantsOf(viewer)` 仍返回 audit:list，enforce 档照样放行，"收紧了矩阵"
// 等于什么都没发生。
//
// 用例同时证明三件事：
//  1. 陈旧行被删（且返回的计数为 1）；
//  2. 平台角色行数不变（边界：subject ∈ 5 个 mechops 白名单角色）；
//  3. `MechopsGrantsOf(viewer)` 不含 audit:list。
func TestSeedConvergesMechopsRolePolicies(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()

	// 先播一遍，拿到"干净"的基线行数。
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	baseTotal := policyLen(enf)
	platformRows := platformPolicyRows(t, enf)

	// 手工塞**多条**陈旧 mechops 行 —— 本轮 §2.4 收紧的 5 处 (sub,obj,act) 里
	// 挑 3 条（D/S 的 audit:export + V 的 audit:list）。
	//
	// ⚠️ 为什么不能只种一条（这是本用例第一版被 QA 打回的根因）：casbin 的
	// `RemovePolicy` 对 model 内部切片做**原地左移**，所以"边遍历边删"会跳过紧邻
	// 的下一条 —— 单行输入永远看不出跳元素。同时种 3 条（且彼此相邻）才是这个
	// 缺陷的最小复现形状。
	stale := [][4]string{
		{RoleMechopsOperator, "*", "mechops:audit:export", "write"},
		{RoleMechopsSection, "*", "mechops:audit:export", "write"},
		{RoleMechopsViewer, "*", "mechops:audit:list", "read"},
	}
	for _, row := range stale {
		ok, err := enf.e.AddPolicy(row[0], row[1], row[2], row[3])
		if err != nil {
			t.Fatalf("plant stale row %v: %v", row, err)
		}
		if !ok {
			t.Fatalf("plant stale row %v: AddPolicy returned false（那条行本来就在？）", row)
		}
	}
	if got := policyLen(enf); got != baseTotal+len(stale) {
		t.Fatalf("planted row count = %d, want %d", got, baseTotal+len(stale))
	}

	// 收敛：SeedRolePolicies 尾部会调 PruneMechopsPolicies。
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	// **一次调用删净**：不是"多跑几轮就行"。少删一条 = D/S 仍能导出审计，
	// §2.4 M9 就只是注释里的一句话。
	if got := policyLen(enf); got != baseTotal {
		t.Fatalf("after convergence = %d rows, want %d（一次调用必须删净全部 %d 条陈旧行）",
			got, baseTotal, len(stale))
	}
	for _, row := range stale {
		if hasPolicyRow(t, enf, row[0], row[1], row[2], row[3]) {
			t.Errorf("陈旧行 %v 仍在 p 表里 —— 收敛漏删（边遍历边删会跳元素？）", row)
		}
	}
	if platformPolicyRows(t, enf) != platformRows {
		t.Fatalf("平台角色行数从 %d 变成了 %d —— 收敛边界越界（它只该碰 mechops 白名单角色）",
			platformRows, platformPolicyRows(t, enf))
	}
	// 平台角色的通配行必须仍在（边界 ③：obj 不以 mechops: 开头的一行都不碰）。
	if !hasPolicyRow(t, enf, iammodel.MembershipRoleMember, "*", "*", "write") {
		t.Fatal("member 的 (\"*\",\"*\",\"write\") 通配行被删了 —— 收敛碰了平台角色")
	}

	grants, err := enf.MechopsGrantsOf(ctx, RoleMechopsViewer)
	if err != nil {
		t.Fatalf("grants: %v", err)
	}
	if _, ok := grants["mechops:audit:list"]; ok {
		t.Fatal("MechopsGrantsOf(viewer) 仍含 audit:list —— 陈旧 p 行没删掉，收紧无效")
	}
	// D / S 的 audit:export 也必须是干净的：它们不是"viewer 那条"的顺带产物，
	// 而是同一个缺陷会残留的另一半（跳元素时漏掉的正是紧邻的那条）。
	for _, role := range []string{RoleMechopsOperator, RoleMechopsSection} {
		g, gerr := enf.MechopsGrantsOf(ctx, role)
		if gerr != nil {
			t.Fatalf("grants %s: %v", role, gerr)
		}
		if _, ok := g["mechops:audit:export"]; ok {
			t.Errorf("MechopsGrantsOf(%s) 仍含 audit:export —— §2.4 M9 对 D/S 是「—」", role)
		}
	}
	// 反向：viewer 本轮新增的键仍在（收敛不是"把整行删掉"）。
	if _, ok := grants["mechops:h5:use"]; !ok {
		t.Fatal("viewer 丢了 h5:use —— 收敛删多了")
	}

	// 幂等：再跑一次，零删除、行数不变。
	n, err := enf.PruneMechopsPolicies()
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 0 {
		t.Fatalf("无差异时删了 %d 行，want 0（幂等被破坏）", n)
	}
	if got := policyLen(enf); got != baseTotal {
		t.Fatalf("idempotent prune changed the row count: %d, want %d", got, baseTotal)
	}
}

// platformPolicyRows 数"非 mechops 角色"的 p 行 —— 收敛的边界必须让它一动不动。
func platformPolicyRows(t *testing.T, enf *Enforcer) int {
	t.Helper()
	rows, err := enf.e.GetPolicy()
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	n := 0
	for _, row := range rows {
		if len(row) == 4 && !mechopsRoleNames[row[0]] {
			n++
		}
	}
	return n
}

func hasPolicyRow(t *testing.T, enf *Enforcer, sub, dom, obj, act string) bool {
	t.Helper()
	rows, err := enf.e.GetPolicy()
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	for _, row := range rows {
		if len(row) == 4 && row[0] == sub && row[1] == dom && row[2] == obj && row[3] == act {
			return true
		}
	}
	return false
}
