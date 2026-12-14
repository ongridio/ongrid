package mechopsperm

// The five mechops roles (A/D/S/V/F of HLD 11.2.1). These strings are the
// casbin subject of every `g, <uid>, <role>, <orgID>` row and of every
// `p, <role>, *, <obj>, <act>` row, so they are also the on-disk names: renaming
// one of them orphans every granted row in a live deployment.
const (
	// RoleAdmin (A 运维管理员) holds the whole surface.
	RoleAdmin = "mechops_admin"
	// RoleOperator (D 值班员) owns triage: orders, alerts, exports.
	RoleOperator = "mechops_operator"
	// RoleSection (S 路段管理员) owns the section's master data and stock ledger.
	RoleSection = "mechops_section"
	// RoleViewer (V 只读) reads everything except the three export keys and
	// performance (P0-3.1 / P0-3.2).
	RoleViewer = "mechops_viewer"
	// RoleField (F 现场技师) is the only role that triggers row-level
	// isolation; it executes, it does not govern.
	RoleField = "mechops_field"
)

// Roles is the closed role set, in matrix order. Read-only by convention, same
// as Keys.
var Roles = []string{RoleAdmin, RoleOperator, RoleSection, RoleViewer, RoleField}

// grants is the 45 × 5 matrix — the single decision table of the domain.
//
// Encoding: nil = every key in Keys; otherwise the exact granted subset.
// A nil row is "everything" rather than a 45-element literal so that adding a
// key cannot silently fail to grant it to the admin (the one row where an
// under-grant is a production outage).
//
// The counts are frozen by design §3.2 and asserted by TestGrantsMatchFrozenCounts:
// A 45 / D 26 / S 30 / V 15 / F 10 = 126 casbin p rows (was 78).
//
// alerts:export (T-51 P0-3.1 review) goes to A / D / S only: the two alert
// exports used to borrow alerts:list, which V holds, so V could pull a CSV.
// V and F deliberately never get an export key.
var grants = map[string][]string{
	RoleAdmin: nil,

	// D 值班员. Today's D column (22 keys) + symptoms:write + spare:list +
	// knowledge:list + alerts:export. Zero removals: tightening a live role is a
	// separate decision with its own migration, and D-1 locked the surface
	// instead.
	RoleOperator: {
		"mechops:types:list",
		"mechops:sites:list",
		"mechops:resources:list", "mechops:resources:export",
		"mechops:collect:list", "mechops:collect:test",
		"mechops:status:list", "mechops:status:export", "mechops:status:manual",
		"mechops:alerts:list", "mechops:alerts:ack", "mechops:alerts:escalate",
		"mechops:alerts:export",
		"mechops:diagnosis:list",
		"mechops:orders:list", "mechops:orders:write", "mechops:orders:action",
		"mechops:audit:list", "mechops:audit:export",
		"mechops:views:list", "mechops:screen:view",
		"mechops:fa:list",
		"mechops:inspection:list",
		"mechops:symptoms:write", "mechops:spare:list", "mechops:knowledge:list",
	},

	// S 路段管理员. Today's S column (24 keys) + inspection:plan +
	// symptoms:write + spare:list + knowledge:list + performance:list +
	// alerts:export.
	//
	// Deliberately absent: the config-class keys (types:write, collect:write,
	// collect:dispatch, alerts:write, views:write, iam:list, settings:write,
	// governance:write) and the A/D-only triage keys (collect:test,
	// status:manual, orders:action, contracts:write, ledger:write).
	RoleSection: {
		"mechops:types:list",
		"mechops:sites:list", "mechops:sites:write",
		"mechops:resources:list", "mechops:resources:write", "mechops:resources:export",
		"mechops:collect:list",
		"mechops:status:list", "mechops:status:export",
		"mechops:alerts:list", "mechops:alerts:ack", "mechops:alerts:escalate",
		"mechops:alerts:export",
		"mechops:diagnosis:list",
		"mechops:orders:list", "mechops:orders:write",
		"mechops:audit:list", "mechops:audit:export",
		"mechops:views:list", "mechops:screen:view",
		"mechops:fa:list", "mechops:fa:write",
		"mechops:inspection:write", "mechops:inspection:list", "mechops:inspection:plan",
		"mechops:stock:write",
		"mechops:symptoms:write", "mechops:spare:list", "mechops:knowledge:list",
		"mechops:performance:list",
	},

	// V 只读. Today's V column (13 keys) + spare:list + knowledge:list.
	// Never: the three export keys (P0-3.1) and performance:list (P0-3.2) —
	// those two omissions are the only carriers of "V cannot take data out".
	RoleViewer: {
		"mechops:types:list",
		"mechops:sites:list",
		"mechops:resources:list",
		"mechops:collect:list",
		"mechops:status:list",
		"mechops:alerts:list",
		"mechops:diagnosis:list",
		"mechops:orders:list",
		"mechops:audit:list",
		"mechops:views:list", "mechops:screen:view",
		"mechops:fa:list",
		"mechops:inspection:list",
		"mechops:spare:list", "mechops:knowledge:list",
	},

	// F 现场技师. Today's F column (8 keys) + spare:list + knowledge:list.
	//
	// The whole point of F in T-51 is what it does NOT hold:
	//   resources:write / fa:write / contracts:* / ledger:* / alerts:write —
	//     "现场只上报，不建设"；
	//   inspection:plan — P0-1.2: the field app executes plans, it never writes
	//     them. This is the one key the whole plan/write split exists for.
	RoleField: {
		"mechops:sites:list",
		"mechops:resources:list",
		"mechops:orders:list", "mechops:orders:write",
		"mechops:fa:list",
		"mechops:h5:use",
		"mechops:inspection:write", "mechops:inspection:list",
		"mechops:spare:list", "mechops:knowledge:list",
	},
}

// Grants is read-only for the same reason Keys is: two consumers (iam's policy
// seeding and the use case's bridge) must read one table, never own it.
var Grants = grants

// IsRole reports whether raw is one of the five canonical role names.
func IsRole(raw string) bool {
	_, ok := grants[raw]
	return ok
}

// KeysOf returns the granted keys of a role, expanded: nil (admin) becomes the
// full KeyCount-key surface. Unknown roles return an empty slice — callers must
// not read that as "granted everything".
func KeysOf(role string) []string {
	list, ok := grants[role]
	if !ok {
		return nil
	}
	if list == nil {
		out := make([]string, len(Keys))
		copy(out, Keys)
		return out
	}
	out := make([]string, len(list))
	copy(out, list)
	return out
}

// ExpectedPolicies returns the casbin p rows the matrix expands to, as
// {subject, domain, obj, act} quadruples. This is the contract between the
// matrix and iam's seeding: TestSeededPoliciesMatchMatrix compares the seeded
// rows against it, so "what boots" and "what the domain decides with" cannot
// drift apart again.
func ExpectedPolicies() [][4]string {
	out := make([][4]string, 0, 126)
	for _, role := range Roles {
		for _, key := range KeysOf(role) {
			out = append(out, [4]string{role, "*", key, ActOf(key)})
		}
	}
	return out
}
