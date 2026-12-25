package acceptance

// ---------------------------------------------------------------------------
// T-51 regression moat: service.Scope() ←→ IAMDomainPort ←→ row-level predicate.
//
// Why this file exists (and why it is an ACCEPTANCE test, not a biz test):
//
//   - Every biz-level T-51 case (permissions_t51_test.go /
//     multicentre_role_test.go / field_scope_test.go) hand-builds a biz.Scope
//     and writes the MechopsRoles key as "dom:<org>" itself. It therefore never
//     executes the one line that turns the port answer into that map.
//   - Every HTTP route case's IAM double returns an EMPTY role map, so
//     Scope() takes the single-value fallback and the assignment is dead code
//     there too.
//   - fixtures.FakeIAM.MechopsRolesByUser existed with a doc comment but, before
//     this file, NO case in the repository ever assigned to it. A 400+ case
//     suite therefore stayed green while the row-level isolation was inert in
//     production (FINDING-1). That is the exact shape of hole this file plugs:
//     the field is now exercised through the REAL svc.Scope(), with the key
//     spelling the PORT CONTRACT (biz/mechops/ports.go, IAMDomainPort.
//     MechopsRolesOf) requires — "dom:<orgID>" — which is what the production
//     adapter in cmd/ongrid/bootstrap_mechops.go actually returns.
//
// The assertion is deliberately on the CONSEQUENCE (OrderListQuery.AssigneeID)
// as well as on the spelling: a spelling assertion alone can be "fixed" by
// rewriting the expectation, while AssigneeID is what P0-4.1 actually needs.
// ---------------------------------------------------------------------------

import (
	"context"
	"sort"
	"testing"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// scopeKeys returns the sorted keys of a centre → role map, so a failure
// message shows the whole spelling instead of one arbitrary key.
func scopeKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestScopeContractKeySpellingNarrowsOrderList is the regression moat for
// FINDING-1. It walks the seam the rest of the suite never walks:
//
//	FakeIAM.MechopsRolesByUser   (contract spelling, "dom:1001")
//	  → svc.Scope()              (the line that used to double-prefix)
//	    → biz.Scope.MechopsRoles (key must equal the Domains spelling)
//	      → OrderListQuery       (must actually push assignee_id)
//
// If someone "simplifies" Scope() back to `sc.MechopsRoles["dom:"+centre]`,
// the key becomes "dom:dom:1001", the intersection in fieldDoms() finds no
// visible centre, and AssigneeID stays 0 — this case goes red.
func TestScopeContractKeySpellingNarrowsOrderList(t *testing.T) {
	h := newHarness(t)
	// First assignment to MechopsRolesByUser in the whole repository: BEFORE
	// this file the field was declared, documented and never written.
	h.IAM.MechopsRolesByUser = map[uint64]map[string]string{
		// fixtures.DomA is "dom:1001": the spelling the port contract mandates.
		fixtures.UserSectionA: {fixtures.DomA: bizmechops.RoleField},
	}

	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{
		UserID: fixtures.UserSectionA, Email: "f@example.test", Role: "user",
	})
	sc, err := h.Svc.Scope(ctx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}

	if len(sc.Domains) != 1 || sc.Domains[0] != fixtures.DomA {
		t.Fatalf("Domains = %v, want [%s]", sc.Domains, fixtures.DomA)
	}
	// The spelling assertion: the map key must be byte-identical to the Domains
	// element. This is the contract /permissions/me publishes (design §4.5) AND
	// the precondition of fieldDoms()/RoleIn()/IsFieldScope().
	if got := scopeKeys(sc.MechopsRoles); len(got) != 1 || got[0] != fixtures.DomA {
		t.Fatalf("MechopsRoles keys = %v, want [%s] — the centre key must be "+
			"spelled exactly as the Domains element (port contract: "+
			"IAMDomainPort.MechopsRolesOf)", got, fixtures.DomA)
	}
	if got := sc.RoleIn(fixtures.DomA); got != bizmechops.RoleField {
		t.Fatalf("RoleIn(%s) = %q, want %q — an empty answer opens every write "+
			"gate (dispatch / part issue / profile) in that centre",
			fixtures.DomA, got, bizmechops.RoleField)
	}
	if !sc.IsFieldScope() {
		t.Fatal("IsFieldScope() = false, want true — an F session in its only " +
			"visible centre must be treated as a field session (otherwise the " +
			"H5 identity guards 403 a backfilled account)")
	}

	// The consequence assertion: P0-4.1's list half. This is the observable the
	// production bug broke.
	q := bizmechops.OrderListQuery(sc, bizmechops.Page{}, bizmechops.OrderListFilter{})
	if q.AssigneeID != fixtures.UserSectionA {
		t.Fatalf("OrderListQuery.AssigneeID = %d, want %d — without this predicate "+
			"F sees EVERY order in the centre (P0-4.1 list half is inert)",
			q.AssigneeID, fixtures.UserSectionA)
	}
}

// TestScopeAcceptsBareCentreKeyAsWell pins the OTHER half of the seam: the
// prefixing step in Scope() is idempotent, so a hand-built / in-process caller
// that keys by the bare org id still lands on the same canonical spelling.
//
// Without this case the natural "cleanup" of Scope() — dropping the
// HasPrefix branch and always prefixing — looks harmless and stays green,
// because the contract-shaped case above only ever passes a prefixed key.
func TestScopeAcceptsBareCentreKeyAsWell(t *testing.T) {
	h := newHarness(t)
	const bareOrg = "1001" // same centre as fixtures.DomA, without the prefix
	h.IAM.MechopsRolesByUser = map[uint64]map[string]string{
		fixtures.UserSectionA: {bareOrg: bizmechops.RoleField},
	}

	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{
		UserID: fixtures.UserSectionA, Email: "f@example.test", Role: "user",
	})
	sc, err := h.Svc.Scope(ctx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	// Both spellings must converge on the Domains spelling — never
	// "dom:dom:1001", which is the FINDING-1 shape.
	if got := scopeKeys(sc.MechopsRoles); len(got) != 1 || got[0] != fixtures.DomA {
		t.Fatalf("MechopsRoles keys = %v, want [%s] — a bare centre id must be "+
			"normalised to exactly one prefix, not zero and not two", got, fixtures.DomA)
	}
	q := bizmechops.OrderListQuery(sc, bizmechops.Page{}, bizmechops.OrderListFilter{})
	if q.AssigneeID != fixtures.UserSectionA {
		t.Fatalf("OrderListQuery.AssigneeID = %d, want %d — the bare-key spelling "+
			"must narrow the list identically", q.AssigneeID, fixtures.UserSectionA)
	}
}

// TestScopeViewerRoleDoesNotNarrowOrderList is the opposite direction: a V in
// the same centre must NOT get an assignee predicate. "Isolation done the wrong
// way" (treating a read-only user as a field tech) would hide rows V is
// entitled to see, and no other case in this package covers it through the
// real Scope().
func TestScopeViewerRoleDoesNotNarrowOrderList(t *testing.T) {
	h := newHarness(t)
	h.IAM.MechopsRolesByUser = map[uint64]map[string]string{
		fixtures.UserSectionA: {fixtures.DomA: bizmechops.RoleViewer},
	}

	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{
		UserID: fixtures.UserSectionA, Email: "v@example.test", Role: "viewer",
	})
	sc, err := h.Svc.Scope(ctx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	if sc.IsFieldScope() {
		t.Fatal("a viewer was classified as a field session")
	}
	q := bizmechops.OrderListQuery(sc, bizmechops.Page{}, bizmechops.OrderListFilter{})
	if q.AssigneeID != 0 || len(q.FieldDoms) != 0 {
		t.Fatalf("viewer's order query carries a row predicate: AssigneeID=%d FieldDoms=%v",
			q.AssigneeID, q.FieldDoms)
	}
}
