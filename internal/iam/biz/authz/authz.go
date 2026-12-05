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
	"sync"

	"github.com/casbin/casbin/v2"
	"github.com/casbin/casbin/v2/model"
	gormadapter "github.com/casbin/gorm-adapter/v3"
	"gorm.io/gorm"

	iammodel "github.com/ongridio/ongrid/internal/iam/model"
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
// Mechops domain roles (v0.9 S-11 / HLD 11.2.1)
// ---------------------------------------------------------------------------
//
// The mechops domain gates its 78 routes with 28 `mechops:<domain>:<act>`
// permission keys evaluated as (obj = the full key, act = read|write). Until
// now casbin only carried the three generic org roles above, so every mechops
// decision fell through to the caller-side role bridge and the seeding table of
// HLD 11.2.1 existed only on paper.
//
// The seeding table is 28 个权限键 × 4 个角色，按角色授权位展开 (not a full
// cross product): every role grants a different subset, so the p rows below
// total 28 (admin) + 20 (operator) + 19 (section) + 11 (viewer) = 78 rows —
// identical to the endpoint count by construction, not by coincidence.
//
// The names are duplicated here (instead of importing biz/mechops) because the
// iam BC must not depend on a business domain; they are a permission *table*,
// and authz_mechops_test asserts the two stay in sync.

// Mechops permission keys — the closed 28-entry surface of HLD 11.2.1.
var mechopsPermissionMatrix = []struct{ Obj, Act string }{
	{"mechops:types:list", "read"}, {"mechops:types:write", "write"},
	{"mechops:sites:list", "read"}, {"mechops:sites:write", "write"},
	{"mechops:resources:list", "read"}, {"mechops:resources:write", "write"},
	{"mechops:resources:export", "write"},
	{"mechops:collect:list", "read"}, {"mechops:collect:write", "write"},
	{"mechops:collect:test", "write"}, {"mechops:collect:dispatch", "write"},
	{"mechops:status:list", "read"}, {"mechops:status:export", "write"},
	{"mechops:status:manual", "write"},
	{"mechops:alerts:list", "read"}, {"mechops:alerts:write", "write"},
	{"mechops:alerts:ack", "write"}, {"mechops:alerts:escalate", "write"},
	{"mechops:diagnosis:list", "read"},
	{"mechops:orders:list", "read"}, {"mechops:orders:write", "write"},
	{"mechops:orders:action", "write"},
	{"mechops:audit:list", "read"}, {"mechops:audit:export", "write"},
	{"mechops:iam:list", "read"},
	{"mechops:views:list", "read"}, {"mechops:views:write", "write"},
	{"mechops:screen:view", "read"},
}

// Mechops role names, kept in lock-step with biz/mechops.Role*.
//
// The four roles are the A/D/S/V set of HLD 11.2.1: admin (A 运维管理员),
// operator (D 值班员 — the doc's `mechops_duty`, named operator in code),
// section (S 路段管理员) and viewer (V 只读).
const (
	RoleMechopsAdmin    = "mechops_admin"
	RoleMechopsOperator = "mechops_operator"
	RoleMechopsSection  = "mechops_section"
	RoleMechopsViewer   = "mechops_viewer"
)

// REMOVED in v0.10: RoleMechopsAuditor ("mechops_auditor"). The design documents
// only ever defined the A/D/S/V set, so the extra role — which also held the
// admin-only mechops:iam:list key — was dropped. No g rows are cleaned up here
// on purpose: deleting casbin_rule rows is a cross-domain destructive operation
// and no deployment is known to use the role. OPERATIONAL NOTE: if a historical
// environment still has `g, <uid>, mechops_auditor, <dom>` bindings, those users
// now fail closed (they lose every mechops permission) and must be re-granted
// one of the four roles above by hand. The operator SQL for that audit lives in
// the project docs, not in this package.

// mechopsRoleGrants is the A/D/S/V matrix of HLD 11.2.1. nil = every key in
// mechopsPermissionMatrix.
var mechopsRoleGrants = map[string][]string{
	RoleMechopsAdmin: nil,
	RoleMechopsOperator: {
		"mechops:sites:list", "mechops:resources:list", "mechops:resources:export",
		"mechops:collect:list", "mechops:collect:test",
		"mechops:status:list", "mechops:status:export", "mechops:status:manual",
		"mechops:alerts:list", "mechops:alerts:ack", "mechops:alerts:escalate",
		"mechops:diagnosis:list", "mechops:orders:list", "mechops:orders:write",
		"mechops:orders:action", "mechops:audit:list", "mechops:audit:export",
		"mechops:views:list", "mechops:screen:view", "mechops:types:list",
	},
	// Section 路段管理员 (S 列): 域内写类 + 导出类, minus the config-class keys
	// (types:write / collect:write / collect:dispatch / alerts:write /
	// views:write / iam:list) and minus the A/D-only triage keys
	// (collect:test / status:manual / orders:action). 19 keys.
	RoleMechopsSection: {
		"mechops:sites:list", "mechops:sites:write",
		"mechops:resources:list", "mechops:resources:write", "mechops:resources:export",
		"mechops:collect:list",
		"mechops:status:list", "mechops:status:export",
		"mechops:alerts:list", "mechops:alerts:ack", "mechops:alerts:escalate",
		"mechops:diagnosis:list", "mechops:orders:list", "mechops:orders:write",
		"mechops:audit:list", "mechops:audit:export",
		"mechops:views:list", "mechops:screen:view", "mechops:types:list",
	},
	RoleMechopsViewer: {
		"mechops:sites:list", "mechops:resources:list", "mechops:collect:list",
		"mechops:status:list", "mechops:alerts:list", "mechops:diagnosis:list",
		"mechops:orders:list", "mechops:audit:list", "mechops:views:list",
		"mechops:screen:view", "mechops:types:list",
	},
}

// mechopsPolicies expands the matrix × roles into casbin p rows:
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
func mechopsPolicies() [][]string {
	roles := []string{RoleMechopsAdmin, RoleMechopsOperator, RoleMechopsSection, RoleMechopsViewer}
	out := make([][]string, 0, len(roles)*len(mechopsPermissionMatrix))
	for _, role := range roles {
		granted := mechopsRoleGrants[role]
		for _, key := range mechopsPermissionMatrix {
			if granted != nil && !containsString(granted, key.Obj) {
				continue
			}
			out = append(out, []string{role, "*", key.Obj, key.Act})
		}
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// SeedRolePolicies idempotently inserts every row in rolePolicies.
// Safe to call on every boot; AddPolicies is a no-op for duplicates.
func (a *Enforcer) SeedRolePolicies(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows := make([][]string, 0, len(rolePolicies)+len(mechopsPermissionMatrix)*4)
	rows = append(rows, rolePolicies...)
	rows = append(rows, mechopsPolicies()...)
	for _, p := range rows {
		ok, err := a.e.AddPolicy(p[0], p[1], p[2], p[3])
		if err != nil {
			return fmt.Errorf("authz: add policy %v: %w", p, err)
		}
		_ = ok // false = already present
	}
	return nil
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

// SyncMembership upserts a single g rule. Called from biz/membership on
// AddMember / ChangeRole. role is the new role; if a previous role exists
// for (user, org) we strip it before adding the new one — casbin doesn't
// implicitly replace.
func (a *Enforcer) SyncMembership(ctx context.Context, userID, orgID uint64, role string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	uid, oid := uidStr(userID), oidStr(orgID)
	// Strip any existing g (user, *, org) row first.
	groupings, err := a.e.GetFilteredGroupingPolicy(0, uid, "", oid)
	if err != nil {
		return fmt.Errorf("authz: get filtered grouping: %w", err)
	}
	for _, g := range groupings {
		if len(g) >= 3 && g[2] == oid {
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
