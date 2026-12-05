package authz

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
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
// count unchanged, and the mechops 28-key matrix must be present after the
// first run.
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
// check the 28-key matrix actually gates the calls.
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
		{RoleMechopsOperator, "mechops:alerts:ack", "write", true},
		{RoleMechopsOperator, "mechops:resources:export", "write", true},
		{RoleMechopsOperator, "mechops:resources:write", "write", false},
		{RoleMechopsOperator, "mechops:iam:list", "read", false},
		{RoleMechopsViewer, "mechops:resources:list", "read", true},
		{RoleMechopsViewer, "mechops:alerts:ack", "write", false},
		{RoleMechopsAuditor, "mechops:audit:export", "write", true},
		{RoleMechopsAuditor, "mechops:resources:write", "write", false},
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

// TestMechopsMatrixMatchesFrozenCounts pins the frozen numbers: 28 permission
// keys (v0.9 lock) and 71 seeded rows (admin 28 + operator 20 + viewer 11 +
// auditor 12).
func TestMechopsMatrixMatchesFrozenCounts(t *testing.T) {
	if got := len(mechopsPermissionMatrix); got != 28 {
		t.Fatalf("mechops permission matrix = %d keys, want 28", got)
	}
	if got := len(mechopsPolicies()); got != 71 {
		t.Fatalf("mechops policy rows = %d, want 71", got)
	}
	for _, role := range []string{RoleMechopsAdmin, RoleMechopsOperator, RoleMechopsViewer, RoleMechopsAuditor} {
		if _, ok := mechopsRoleGrants[role]; !ok {
			t.Fatalf("role %s has no grant row", role)
		}
	}
	// Every granted key must exist in the matrix (typo guard).
	known := make(map[string]struct{}, len(mechopsPermissionMatrix))
	for _, key := range mechopsPermissionMatrix {
		known[key.Obj] = struct{}{}
	}
	for role, keys := range mechopsRoleGrants {
		for _, key := range keys {
			if _, ok := known[key]; !ok {
				t.Fatalf("role %s grants unknown key %q", role, key)
			}
		}
	}
}
