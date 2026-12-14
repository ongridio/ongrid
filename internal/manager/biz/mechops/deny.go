package mechops

// DenyCode is the closed set of "why was this refused" reasons (T-51 §6).
//
// Why a code and not a boolean: the audit trail has to answer "who crossed which
// line, where" (P2-1), and a boolean cannot be grouped by. The five values are
// the whole vocabulary — anything outside it is a bug, not a new reason.
type DenyCode string

const (
	// DenyNoKey: the caller has a mechops role, but that role's matrix has no
	// such key. This is the everyday "V tried to export" case.
	DenyNoKey DenyCode = "no_key"
	// DenyOutOfCenter: the target row belongs to a centre outside the caller's
	// centre set (produced by requireDomain).
	DenyOutOfCenter DenyCode = "out_of_center"
	// DenyOutOfAssignee: an F touched a row assigned to somebody else.
	DenyOutOfAssignee DenyCode = "out_of_assignee"
	// DenyOutOfScanScope: an F opened a device outside "my orders ∪ my scans".
	DenyOutOfScanScope DenyCode = "out_of_scan_scope"
	// DenyRoleUnresolved: no mechops role in any centre, or the policy store
	// could not be read. Also the mandatory fallback — an empty deny_code is
	// forbidden (P0-6.3), because a blank reason is indistinguishable from a
	// missing audit row.
	DenyRoleUnresolved DenyCode = "role_unresolved"
)

// DenyCodes is the closed set, used by the audit gate and by tests that assert
// "every emitted deny_code ∈ closed set".
var DenyCodes = []DenyCode{
	DenyNoKey, DenyOutOfCenter, DenyOutOfAssignee, DenyOutOfScanScope, DenyRoleUnresolved,
}

// IsDenyCode reports whether raw belongs to the closed set.
func IsDenyCode(raw string) bool {
	for _, c := range DenyCodes {
		if string(c) == raw {
			return true
		}
	}
	return false
}

// DenyCodeOrFallback never returns an empty code: an empty one would make the
// audit row look like "not a denial" (P0-6.3). Callers that failed to resolve a
// reason get role_unresolved, which is the honest answer for "we could not tell".
func DenyCodeOrFallback(code DenyCode) DenyCode {
	if code == "" {
		return DenyRoleUnresolved
	}
	return code
}
