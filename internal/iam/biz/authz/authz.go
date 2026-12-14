// Package authz wraps casbin to provide a narrow, typed authorization
// surface for the iam BC. It owns the casbin Enforcer instance, hides
// the policy file/loader gunk, and exposes:
//
//	Enforcer.Allow(ctx, userID, orgID, obj, act) bool
//
// Invariants:
//   - Subjects are stringified user IDs ("42") in casbin g/p rows;
//     domains are stringified org IDs ("7"). The model uses a "*"
//     wildcard for domain-agnostic policies (today: only the legacy
//     superuser-bypass route, which does NOT go through casbin at all).
//   - Membership truth lives in iam.OrgMembership rows. Authorizer
//     mirrors the truth into casbin g policies via SyncMembership /
//     RevokeMembership / SyncMembershipsForOrg.
//   - Role policies (p rows) are hardcoded in this package — three
//     roles (org_admin / member / viewer), boot-time injected, never
//     edited at runtime.
//
// The middleware that calls Enforcer.Allow lives in the manager server
// layer; the iam BC stays HTTP-agnostic.
package authz

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"github.com/casbin/casbin/v2"
	"github.com/casbin/casbin/v2/model"
	gormadapter "github.com/casbin/gorm-adapter/v3"
	"gorm.io/gorm"

	iammodel "github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

//go:embed model.conf
var modelConf []byte

// Wildcard domain used by superuser policies.
const DomainAny = "*"

// Enforcer wraps casbin.SyncedEnforcer with our typed accessors.
type Enforcer struct {
	mu sync.Mutex
	e  *casbin.SyncedEnforcer
	l  *slog.Logger

	// grantsMu guards grantsCache, the per-role expansion of the mechops p
	// rows (T-51). It is a separate lock from mu so a cached read never queues
	// behind a membership write.
	grantsMu    sync.Mutex
	grantsCache map[string]grantsCacheEntry
}

// New builds an Enforcer backed by gorm-adapter on db. The adapter
// creates table `casbin_rule` automatically; it lives alongside the
// app's other tables and uses the same connection.
//
// Boot order (cmd/ongrid):
//  1. iam Migrate(db) — creates users, orgs, org_memberships
//  2. authz.New(db, log) — creates casbin_rule, loads policies
//  3. authz.Enforcer.SeedRolePolicies() — idempotent inject of the
//     hardcoded role/policy matrix
//  4. authz.Enforcer.HydrateMemberships(memberships) — reflect every
//     OrgMembership row as a casbin g rule
func New(db *gorm.DB, log *slog.Logger) (*Enforcer, error) {
	if log == nil {
		log = slog.Default()
	}
	a, err := gormadapter.NewAdapterByDB(db)
	if err != nil {
		return nil, fmt.Errorf("authz: gorm adapter: %w", err)
	}
	m, err := model.NewModelFromString(string(modelConf))
	if err != nil {
		return nil, fmt.Errorf("authz: parse model: %w", err)
	}
	e, err := casbin.NewSyncedEnforcer(m, a)
	if err != nil {
		return nil, fmt.Errorf("authz: new enforcer: %w", err)
	}
	if err := e.LoadPolicy(); err != nil {
		return nil, fmt.Errorf("authz: load policy: %w", err)
	}
	return &Enforcer{e: e, l: log}, nil
}

// rolePolicies is the hardcoded matrix injected at boot. Domains are
// templated as "{dom}" — actually we use "*" so a single row covers
// every domain. Per-domain policies are unnecessary because membership
// already pins the user to a specific domain via g rules.
var rolePolicies = [][]string{
	// org_admin: full inside their domain, plus member management.
	{iammodel.MembershipRoleAdmin, "*", "org:*", "*"},
	{iammodel.MembershipRoleAdmin, "*", "member:*", "*"},
	{iammodel.MembershipRoleAdmin, "*", "*", "*"},

	// member: read + write + exec on resources, no member management.
	{iammodel.MembershipRoleMember, "*", "*", "read"},
	{iammodel.MembershipRoleMember, "*", "*", "write"},
	{iammodel.MembershipRoleMember, "*", "device:shell", "exec"},

	// viewer: read only. No device:shell access — viewers see audit
	// logs, not live shells.
	{iammodel.MembershipRoleViewer, "*", "*", "read"},

	// superuser is enforced via middleware short-circuit; we keep a
	// fallback policy here so an in-policy decision still resolves
	// allow if a future call routes through casbin without the
	// short-circuit (defense in depth).
	{"superuser", "*", "*", "*"},
}

// ---------------------------------------------------------------------------
// Mechops domain roles (v0.9 S-11 / HLD 11.2.1 / T-51)
// ---------------------------------------------------------------------------
//
// The mechops domain gates its routes with `mechops:<domain>:<act>` permission
// keys. Until T-51 casbin only carried the three generic org roles plus a
// 28-key × 4-role copy of this table, so every mechops decision fell through to
// the caller-side role bridge and the seeding table existed only on paper.
//
// T-51 makes this package ONE of TWO consumers of a single source of truth
// (internal/pkg/mechopsperm): the keys, the acts and the 44 × 5 matrix live
// there, and both `mechopsPolicies` (below) and biz/mechops's bridge derive
// from it. The former duplication is what let the two copies drift by 8 keys
// and one whole role while every test stayed green — a shared package makes
// that failure mode structurally impossible.
//
// The five roles are the A/D/S/V/F set: admin (A 运维管理员), operator
// (D 值班员), section (S 路段管理员), viewer (V 只读) and field (F 现场技师).
const (
	RoleMechopsAdmin    = mechopsperm.RoleAdmin
	RoleMechopsOperator = mechopsperm.RoleOperator
	RoleMechopsSection  = mechopsperm.RoleSection
	RoleMechopsViewer   = mechopsperm.RoleViewer
	RoleMechopsField    = mechopsperm.RoleField
)

// mechopsRoleNames is the closed set of namespaced mechops roles. It is a
// WHITELIST, never a "mechops_" prefix match: a stale `mechops_auditor` g row
// must resolve to "no mechops role" (fail-closed) rather than to a role whose
// grants nobody re-checked. authz.go has already been bitten by exactly that
// (see the REMOVED note above).
var mechopsRoleNames = map[string]bool{
	RoleMechopsAdmin:    true,
	RoleMechopsOperator: true,
	RoleMechopsSection:  true,
	RoleMechopsViewer:   true,
	RoleMechopsField:    true,
}

// platformRoleNames is the whitelist of platform (non-mechops) role names.
// SyncMembership strips only these rows, which is what lets a mechops role row
// coexist with the platform role row for the same (user, org).
//
// The invariant after T-51: at most ONE platform role row + at most ONE mechops
// role row per (user, org). RevokeMembership / RevokeAllForUser /
// RevokeAllForOrg still delete every row — leaving an organisation means
// losing every role in it, including the mechops one.
var platformRoleNames = map[string]bool{
	iammodel.MembershipRoleAdmin:  true,
	iammodel.MembershipRoleMember: true,
	iammodel.MembershipRoleViewer: true,
}

// REMOVED in v0.10: RoleMechopsAuditor ("mechops_auditor"). The design documents
// only ever defined the A/D/S/V/F set, so the extra role — which also held the
// admin-only mechops:iam:list key — was dropped. No g rows are cleaned up here
// on purpose: deleting casbin_rule rows is a cross-domain destructive operation
// and no deployment is known to use the role. OPERATIONAL NOTE: if a historical
// environment still has `g, <uid>, mechops_auditor, <dom>` bindings, those users
// now fail closed (they lose every mechops permission) and must be re-granted
// one of the five roles above by hand. MechopsRoleOf's whitelist is what makes
// them fail closed instead of being mistaken for a live role.

// mechopsPolicies expands the shared matrix into casbin p rows:
// (role, domain=*, obj=<full obj:act key>, act=read|write).
//
// DESIGN NOTE (deliberate, ratified): these rows are ADDITIVE, not an
// isolation mechanism. The generic org roles above keep their ("*","*",act)
// wildcards, so org_admin/member/viewer are unaffected by this block; the
// mechops_* roles exist to GRANT mechops access to non-superuser principals
// (namespace isolation, per S-11 "与既有组织角色隔离" = name isolation).
// Real cross-domain isolation is enforced by DomainsOf + requireDomain's dom
// match, not here. Do not "fix" this by narrowing the wildcards: it would
// change iam-wide behaviour for every BC.
//
// T-51 §1.4: this function's job NARROWS to "expand the matrix into rows". Its
// output is read by MechopsGrantsOf (the authoritative decision source) and is
// still visible to Enforce (whoever calls it), but the mechops decision path no
// longer asks Enforce at all — that is the whole point of swapping the
// decision entry point instead of narrowing a wildcard.
// mechopsPolicyCap is an UPPER BOUND on the rows the mechops matrix expands to.
// It is only ever used as a slice capacity hint.
//
// It is deliberately DERIVED, never written as a number. This literal used to
// read 123 in two places and stayed at 123 after the matrix grew to 126 — the
// exact "copy the count" failure the T-51 review kept finding (the same shape
// as the mechopsTableCount that was missed under tests/, and as
// TestKeySurfaceIsFortyFour, a function name that had started lying). A stale
// capacity is harmless; the number sitting next to it is not, because it
// teaches the next reader the wrong surface size and they will check the code
// against it instead of against mechopsperm.
//
// KeyCount × number of roles is a ceiling, not the exact row count: a capacity
// hint only needs a ceiling, and asking mechopsperm.ExpectedPolicies() for the
// exact total would build that whole slice just to throw it away.
func mechopsPolicyCap() int {
	return mechopsperm.KeyCount * len(mechopsperm.Grants)
}

func mechopsPolicies() [][]string {
	out := make([][]string, 0, mechopsPolicyCap())
	for _, role := range mechopsperm.Roles {
		for _, key := range mechopsperm.KeysOf(role) {
			out = append(out, []string{role, DomainAny, key, mechopsperm.ActOf(key)})
		}
	}
	return out
}

// SeedRolePolicies idempotently inserts every row in rolePolicies plus the
// mechops matrix. Safe to call on every boot; AddPolicies is a no-op for
// duplicates.
func (a *Enforcer) SeedRolePolicies(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows := make([][]string, 0, len(rolePolicies)+mechopsPolicyCap())
	rows = append(rows, rolePolicies...)
	rows = append(rows, mechopsPolicies()...)
	for _, p := range rows {
		ok, err := a.e.AddPolicy(p[0], p[1], p[2], p[3])
		if err != nil {
			return fmt.Errorf("authz: add policy %v: %w", p, err)
		}
		_ = ok // false = already present
	}
	// The matrix is only ever seeded here (boot), so this is the single place
	// the grant cache can go stale. If the matrix ever becomes runtime-editable
	// it needs a versioned cache keyed on system_settings — NOT this one.
	a.invalidateGrants()
	return nil
}

// ---------------------------------------------------------------------------
// Mechops read-only queries + the one write entry point (T-51 §2.1)
// ---------------------------------------------------------------------------
//
// These are the ONLY two reads the mechops decision path performs, and both are
// read-only: no policy is written, no model touched, so every other BC's
// behaviour is byte-for-byte unchanged (§1.4).

// grantsCache memoizes MechopsGrantsOf per role. Roles' grants are static
// (seeded at boot), so the cache can only be wrong if someone edits the matrix
// at runtime, which nothing does.
type grantsCacheEntry struct {
	grants map[string]struct{}
}

// MechopsRoleOf returns the mechops role a user holds in ONE centre.
//
// Only namespaced role names from mechopsRoleNames are recognised; a g row that
// exists but is not a mechops role yields found=false (not an error). A casbin
// read failure returns err, and the caller MUST fail closed.
func (a *Enforcer) MechopsRoleOf(ctx context.Context, userID uint64, dom string) (string, bool, error) {
	roles, err := a.mechopsRolesByDom(userID)
	if err != nil {
		return "", false, err
	}
	role, ok := roles[normalizeDom(dom)]
	return role, ok, nil
}

// MechopsRolesOf returns every (centre → mechops role) pair of a user in ONE
// casbin read. The service layer calls this once per request (design R-5): the
// per-centre loop in AllowedReason then reads a map instead of hitting the
// enforcer 44 times for /permissions/me.
//
// Keys are centre ids in the same form the g rows use ("7"), NOT "dom:7" — the
// "dom:" prefix is a manager-side convention, and iam must stay HTTP/business
// agnostic. The adapter in cmd/ongrid adds the prefix.
//
// NOT cached on purpose: g rows change the moment a grant is written, and the
// "effective immediately" property of SetMechopsRole (P2-2) is exactly this
// method's absence of a cache.
func (a *Enforcer) MechopsRolesOf(ctx context.Context, userID uint64) (map[string]string, error) {
	return a.mechopsRolesByDom(userID)
}

func (a *Enforcer) mechopsRolesByDom(userID uint64) (map[string]string, error) {
	a.mu.Lock()
	groupings, err := a.e.GetFilteredGroupingPolicy(0, uidStr(userID))
	a.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("authz: list mechops roles of user %d: %w", userID, err)
	}
	out := make(map[string]string, len(groupings))
	for _, g := range groupings {
		if len(g) < 3 {
			continue
		}
		if !mechopsRoleNames[g[1]] {
			continue // platform role row, or a retired mechops_* name
		}
		// One mechops row per centre is the invariant; if history left more,
		// the first row wins deterministically instead of depending on map
		// iteration order.
		if _, ok := out[g[2]]; ok {
			continue
		}
		out[g[2]] = g[1]
	}
	return out, nil
}

// MechopsGrantsOf returns the granted key set of one mechops role, expanded
// from the seeded p rows (obj=="*" expands to every key). Process-level cache,
// invalidated when SeedRolePolicies re-seeds.
//
// A read failure returns err and the caller must fail closed — never continue
// with an empty set, which would degrade into "the remaining centres decide",
// granting a wider answer than configured.
func (a *Enforcer) MechopsGrantsOf(ctx context.Context, role string) (map[string]struct{}, error) {
	if !mechopsRoleNames[role] {
		// Unknown role = no grants. This is not an error: it is how a stale
		// name converges to "nothing" instead of blowing up a request.
		return map[string]struct{}{}, nil
	}
	a.grantsMu.Lock()
	if e, ok := a.grantsCache[role]; ok {
		out := e.grants
		a.grantsMu.Unlock()
		return copySet(out), nil
	}
	a.grantsMu.Unlock()

	a.mu.Lock()
	rows, err := a.e.GetFilteredPolicy(0, role)
	a.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("authz: list grants of role %s: %w", role, err)
	}
	out := make(map[string]struct{}, len(rows))
	for _, p := range rows {
		if len(p) < 4 {
			continue
		}
		dom, obj := p[1], p[2]
		if dom != DomainAny {
			continue // mechops p rows are dom-agnostic by construction
		}
		if obj == "*" {
			for _, key := range mechopsperm.Keys {
				out[key] = struct{}{}
			}
			continue
		}
		out[obj] = struct{}{}
	}
	a.grantsMu.Lock()
	if a.grantsCache == nil {
		a.grantsCache = map[string]grantsCacheEntry{}
	}
	a.grantsCache[role] = grantsCacheEntry{grants: out}
	a.grantsMu.Unlock()
	return copySet(out), nil
}

// SetMechopsRole sets or clears a user's mechops role in ONE centre.
// role == "" clears the centre's mechops role.
//
// It strips only that (user, org)'s mechops rows and inserts the new one; the
// platform role row is untouched. That is the implementation guarantee behind
// "at most 1 platform row + 1 mechops row per (user, org)".
//
// Cross-centre role consistency is NOT validated here — after D-4 (multi-centre
// roles are legal) nobody validates it either. (user, org, role) is the atomic
// unit; a bulk grant is N calls.
func (a *Enforcer) SetMechopsRole(ctx context.Context, userID uint64, orgID uint64, role string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	uid, oid := uidStr(userID), oidStr(orgID)
	groupings, err := a.e.GetFilteredGroupingPolicy(0, uid, "", oid)
	if err != nil {
		return fmt.Errorf("authz: get filtered grouping: %w", err)
	}
	for _, g := range groupings {
		if len(g) >= 3 && g[2] == oid && mechopsRoleNames[g[1]] {
			if _, err := a.e.RemoveGroupingPolicy(g[0], g[1], g[2]); err != nil {
				return fmt.Errorf("authz: remove mechops grouping: %w", err)
			}
		}
	}
	if role == "" {
		return nil
	}
	if !mechopsRoleNames[role] {
		return fmt.Errorf("authz: %q is not a mechops role", role)
	}
	if _, err := a.e.AddGroupingPolicy(uid, role, oid); err != nil {
		return fmt.Errorf("authz: add mechops grouping: %w", err)
	}
	return nil
}

func (a *Enforcer) invalidateGrants() {
	a.grantsMu.Lock()
	a.grantsCache = nil
	a.grantsMu.Unlock()
}

func copySet(in map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for k := range in {
		out[k] = struct{}{}
	}
	return out
}

// normalizeDom accepts both the raw org id ("7") and the manager-side form
// ("dom:7"), so a caller cannot silently get "no role" from a prefix mismatch.
func normalizeDom(dom string) string {
	return strings.TrimPrefix(dom, "dom:")
}

// HydrateMemberships reflects every OrgMembership row as a casbin g
// rule (subject=user_id, role, domain=org_id). Idempotent.
//
// We don't bother diffing with what's already in casbin_rule because
// the cost of re-AddGroupingPolicy on duplicates is one no-op insert
// per row. For larger fleets this is the right trade-off (memberships
// are ≪10k for any realistic deployment).
func (a *Enforcer) HydrateMemberships(ctx context.Context, ms []iammodel.OrgMembership) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, m := range ms {
		if _, err := a.e.AddGroupingPolicy(uidStr(m.UserID), m.Role, oidStr(m.OrgID)); err != nil {
			return fmt.Errorf("authz: hydrate membership %d: %w", m.ID, err)
		}
	}
	return nil
}

// SyncMembership upserts a single platform-role g rule. Called from
// biz/membership on AddMember / ChangeRole. role is the new platform role; if a
// previous PLATFORM role exists for (user, org) we strip it before adding the
// new one — casbin doesn't implicitly replace.
//
// T-51 §零①: the strip is deliberately narrowed to platformRoleNames. It used
// to delete every g row of the pair, which meant "change somebody's platform
// role" silently erased their mechops role — and after T-51 the mechops role is
// where every mechops permission comes from, so the erasure would look like a
// sudden permission loss with no write to point at.
//
// New invariant: at most 1 platform role row + at most 1 mechops role row per
// (user, org). Mechops rows are only removed by SetMechopsRole (that centre
// only) and the Revoke* family (every row).
func (a *Enforcer) SyncMembership(ctx context.Context, userID, orgID uint64, role string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	uid, oid := uidStr(userID), oidStr(orgID)
	// Strip the existing PLATFORM g (user, *, org) row first.
	groupings, err := a.e.GetFilteredGroupingPolicy(0, uid, "", oid)
	if err != nil {
		return fmt.Errorf("authz: get filtered grouping: %w", err)
	}
	for _, g := range groupings {
		if len(g) >= 3 && g[2] == oid && platformRoleNames[g[1]] {
			if _, err := a.e.RemoveGroupingPolicy(g[0], g[1], g[2]); err != nil {
				return fmt.Errorf("authz: remove old grouping: %w", err)
			}
		}
	}
	if _, err := a.e.AddGroupingPolicy(uid, role, oid); err != nil {
		return fmt.Errorf("authz: add grouping: %w", err)
	}
	return nil
}

// RevokeMembership removes every g rule for (user, org). Called from
// biz/membership on RemoveMember.
func (a *Enforcer) RevokeMembership(ctx context.Context, userID, orgID uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	uid, oid := uidStr(userID), oidStr(orgID)
	groupings, err := a.e.GetFilteredGroupingPolicy(0, uid, "", oid)
	if err != nil {
		return fmt.Errorf("authz: get filtered grouping: %w", err)
	}
	for _, g := range groupings {
		if len(g) >= 3 && g[2] == oid {
			if _, err := a.e.RemoveGroupingPolicy(g[0], g[1], g[2]); err != nil {
				return fmt.Errorf("authz: remove grouping: %w", err)
			}
		}
	}
	return nil
}

// RevokeAllForOrg removes every g rule referencing the given org.
// Called when the org itself is deleted.
func (a *Enforcer) RevokeAllForOrg(ctx context.Context, orgID uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	oid := oidStr(orgID)
	groupings, err := a.e.GetFilteredGroupingPolicy(2, oid)
	if err != nil {
		return fmt.Errorf("authz: get filtered grouping for org: %w", err)
	}
	for _, g := range groupings {
		if len(g) < 3 {
			continue
		}
		if _, err := a.e.RemoveGroupingPolicy(g[0], g[1], g[2]); err != nil {
			return fmt.Errorf("authz: remove grouping: %w", err)
		}
	}
	return nil
}

// RevokeAllForUser removes every g rule referencing the given user.
// Called when the user is deleted.
func (a *Enforcer) RevokeAllForUser(ctx context.Context, userID uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	uid := uidStr(userID)
	groupings, err := a.e.GetFilteredGroupingPolicy(0, uid)
	if err != nil {
		return fmt.Errorf("authz: get filtered grouping for user: %w", err)
	}
	for _, g := range groupings {
		if len(g) < 3 {
			continue
		}
		if _, err := a.e.RemoveGroupingPolicy(g[0], g[1], g[2]); err != nil {
			return fmt.Errorf("authz: remove grouping: %w", err)
		}
	}
	return nil
}

// Allow runs the enforcer; returns true when the user is permitted
// (obj, act) in the given org. Errors are logged + returned as deny.
func (a *Enforcer) Allow(ctx context.Context, userID, orgID uint64, obj, act string) bool {
	ok, err := a.e.Enforce(uidStr(userID), oidStr(orgID), obj, act)
	if err != nil {
		a.l.Warn("authz: enforce error",
			slog.Uint64("user", userID),
			slog.Uint64("org", orgID),
			slog.String("obj", obj),
			slog.String("act", act),
			slog.Any("err", err))
		return false
	}
	return ok
}

// AllowAnyOrg runs Enforce against every org the user belongs to and
// returns true on the first allow. Used by middleware when the request
// doesn't carry an X-Active-Org header — Phase 1 default.
//
// Implementation note: we walk casbin's grouping policy filtered by the
// user, extract the unique domains, and short-circuit on first allow.
func (a *Enforcer) AllowAnyOrg(ctx context.Context, userID uint64, obj, act string) bool {
	orgs, err := a.userDomains(userID)
	if err != nil {
		a.l.Warn("authz: list user domains", slog.Uint64("user", userID), slog.Any("err", err))
		return false
	}
	for _, oidStr := range orgs {
		ok, err := a.e.Enforce(uidStr(userID), oidStr, obj, act)
		if err != nil {
			continue
		}
		if ok {
			return true
		}
	}
	return false
}

// UserOrgs returns every org id the user is a member of (resolved
// from casbin g policies). Used by middleware default-domain logic.
func (a *Enforcer) UserOrgs(ctx context.Context, userID uint64) ([]uint64, error) {
	doms, err := a.userDomains(userID)
	if err != nil {
		return nil, err
	}
	out := make([]uint64, 0, len(doms))
	for _, d := range doms {
		oid, err := strconv.ParseUint(d, 10, 64)
		if err != nil {
			continue
		}
		out = append(out, oid)
	}
	return out, nil
}

func (a *Enforcer) userDomains(userID uint64) ([]string, error) {
	groupings, err := a.e.GetFilteredGroupingPolicy(0, uidStr(userID))
	if err != nil {
		return nil, errors.Join(err, errors.New("authz: list groupings for user"))
	}
	seen := make(map[string]struct{}, len(groupings))
	out := make([]string, 0, len(groupings))
	for _, g := range groupings {
		if len(g) < 3 {
			continue
		}
		dom := g[2]
		if _, ok := seen[dom]; ok {
			continue
		}
		seen[dom] = struct{}{}
		out = append(out, dom)
	}
	return out, nil
}

// uidStr / oidStr keep the stringification convention central so we
// don't get casbin rules with mixed shapes ("42" vs "0042" vs uint).
func uidStr(id uint64) string { return strconv.FormatUint(id, 10) }
func oidStr(id uint64) string { return strconv.FormatUint(id, 10) }
