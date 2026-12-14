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

	enf, err := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
// end-to-end: assign the namespaced role to a user in one dom (g rule) and
// check the matrix actually gates the calls.
//
// It stays as a regression test for `Enforce` on mechops objects even though the
// mechops decision path no longer calls Enforce (T-51 §1.4): the rows are still
// in the policy table, so "what casbin would say" must not quietly diverge from
// the matrix.
func TestMechopsRolePoliciesAuthorizeMatrix(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const user, dom = "42", "7"
	assign := func(role string) {
		t.Helper()
		if _, err := enf.e.AddGroupingPolicy(user, role, dom); err != nil {
			t.Fatalf("assign %s: %v", role, err)
		}
	}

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
		{RoleMechopsViewer, "mechops:resources:list", "read", true},
		{RoleMechopsViewer, "mechops:alerts:ack", "write", false},
		// V is denied the three exports (P0-3.1) and performance (P0-3.2).
		{RoleMechopsViewer, "mechops:resources:export", "write", false},
		{RoleMechopsViewer, "mechops:performance:list", "read", false},
		// F executes, never plans (P0-1.2).
		{RoleMechopsField, "mechops:h5:use", "read", true},
		{RoleMechopsField, "mechops:inspection:write", "write", true},
		{RoleMechopsField, "mechops:inspection:plan", "write", false},
		{RoleMechopsField, "mechops:resources:write", "write", false},
	}
	for _, tc := range cases {
		// Fresh grouping set per case: casbin unions policies across all g rows
		// for the subject, so roles must not stack.
		if _, err := enf.e.RemoveFilteredGroupingPolicy(0, user); err != nil {
			t.Fatalf("clear grouping: %v", err)
		}
		assign(tc.role)
		got, err := enf.e.Enforce(user, dom, tc.obj, tc.act)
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
	if got := len(mechopsPolicies()); got != 123 {
		t.Fatalf("mechops p rows = %d, want 123 (44/25/29/15/10)", got)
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
