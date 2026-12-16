// Package authz wraps casbin to provide a narrow, typed authorization
// surface for the iam BC. It owns the casbin Enforcer instance, hides
// the policy file/loader gunk, and exposes:
//
//	Enforcer.Allow(ctx, userID, orgID, obj, act) bool
//
// Invariants:
//   - Memberships come from the shared database on every decision. The
//     Casbin request carries the role and domain from the same row.
//   - Grouping rows remain a compatibility mirror for older Managers.
//     Their process-local copies can be stale and never authorize a request.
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

type MembershipSource interface {
	CurrentGrants(context.Context, uint64) ([]iammodel.OrgMembership, error)
}

// Enforcer wraps casbin.SyncedEnforcer with our typed accessors.
type Enforcer struct {
	memberships MembershipSource
	mu          sync.Mutex
	e           *casbin.SyncedEnforcer
	l           *slog.Logger
}

// New builds an Enforcer backed by gorm-adapter on db. The adapter
// creates table `casbin_rule` automatically; it lives alongside the
// app's other tables and uses the same connection.
//
// Boot order (cmd/ongrid):
//  1. iam Migrate(db) — creates users, orgs, org_memberships
//  2. authz.New(db, memberships, log) — creates casbin_rule, loads policies
//  3. authz.Enforcer.SeedRolePolicies() — idempotent inject of the
//     hardcoded role/policy matrix
//  4. authz.Enforcer.HydrateMemberships(memberships) — reflect every
//     OrgMembership row as a casbin g rule
func New(db *gorm.DB, memberships MembershipSource, log *slog.Logger) (*Enforcer, error) {
	if memberships == nil {
		return nil, errors.New("authz: missing membership source")
	}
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
	return &Enforcer{memberships: memberships, e: e, l: log}, nil
}

// rolePolicies is the hardcoded matrix injected at boot. Domains are
// templated as "{dom}" — actually we use "*" so a single row covers
// every domain. Per-domain policies are unnecessary because membership
// already pins the role to a specific domain.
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

// SeedRolePolicies idempotently inserts every row in rolePolicies.
// Safe to call on every boot; AddPolicies is a no-op for duplicates.
func (a *Enforcer) SeedRolePolicies(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range rolePolicies {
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

// Allow evaluates the current membership only in the requested organization.
func (a *Enforcer) Allow(ctx context.Context, userID, orgID uint64, obj, act string) bool {
	return orgID != 0 && a.allowIn(ctx, userID, orgID, obj, act)
}

// AllowAnyOrg allows the action if any current membership permits it.
// Resources that have an owning organization should use Allow instead.
func (a *Enforcer) AllowAnyOrg(ctx context.Context, userID uint64, obj, act string) bool {
	return a.allowIn(ctx, userID, 0, obj, act)
}

func (a *Enforcer) allowIn(ctx context.Context, userID, orgID uint64, obj, act string) bool {
	rows, err := a.memberships.CurrentGrants(ctx, userID)
	if err != nil {
		a.l.Warn("authz: read memberships", slog.Uint64("user", userID), slog.Any("err", err))
		return false
	}
	for _, row := range rows {
		if orgID != 0 && row.OrgID != orgID {
			continue
		}
		if !iammodel.IsValidMembershipRole(row.Role) {
			continue
		}
		ok, err := a.e.Enforce(row.Role, oidStr(row.OrgID), obj, act)
		if err != nil {
			a.l.Warn("authz: enforce", slog.Uint64("user", userID), slog.Uint64("org", row.OrgID), slog.Any("err", err))
			return false
		}
		if ok {
			return true
		}
	}
	return false
}

// UserOrgs uses the same membership snapshot as authorization.
func (a *Enforcer) UserOrgs(ctx context.Context, userID uint64) ([]uint64, error) {
	rows, err := a.memberships.CurrentGrants(ctx, userID)
	if err != nil {
		return nil, err
	}
	ids := make([]uint64, 0, len(rows))
	for _, row := range rows {
		if iammodel.IsValidMembershipRole(row.Role) {
			ids = append(ids, row.OrgID)
		}
	}
	return ids, nil
}

// uidStr / oidStr keep the stringification convention central so we
// don't get casbin rules with mixed shapes ("42" vs "0042" vs uint).
func uidStr(id uint64) string { return strconv.FormatUint(id, 10) }
func oidStr(id uint64) string { return strconv.FormatUint(id, 10) }
