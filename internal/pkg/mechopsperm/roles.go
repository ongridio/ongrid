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
	// RoleViewer (V 只读) reads everything except the three export keys,
	// performance (P0-3.1 / P0-3.2) and, since PRD-001 §2.4, the two audit keys
	// (M9 平台管理对 V 是「—」). She DOES hold h5:use: H5 is read-only for her
	// because the write routes hang on orders:write / inspection:write.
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
// The counts are frozen by design §3.2 + PRD-001 §2.4 and asserted by
// TestGrantsMatchFrozenCounts: A 45 / D 27 / S 30 / V 15 / F 13 = 130 casbin
// p rows (was 126 before PRD-001 §2.4).
//
// PRD-001 §2.4 的四处改动（键面不动，只改这张表）：
//
//	M9 平台管理 「—」→ D/S/V 收回 audit:list / audit:export（审计读面按 §2.4 只属 A）；
//	M5 巡检备件 「执行」→ D 补 inspection:write；M6 知识 AI 「回填」→ D 补 knowledge:write；
//	M4 工单 「域内读写」→ S 补 orders:action（该键的端点属 FR-404 二期，已登记欠账）；
//	M8 现场端 H5 → 全体补 h5:use（它是"H5 入口/只读面"键，写面挂回 PC 同义键）；
//	M2 遥测 / M3 告警 「读」→ F 补 collect:list / status:list / alerts:list
//	（三个读面同时补了行级谓词，见 biz/mechops/field_scope.go）。
//
// alerts:export (T-51 P0-3.1 review) goes to A / D / S only: the two alert
// exports used to borrow alerts:list, which V holds, so V could pull a CSV.
// V and F deliberately never get an export key.
var grants = map[string][]string{
	RoleAdmin: nil,

	// D 值班员 27 键（PRD-001 §2.4 对齐后）。
	//
	// PRD-001 §2.4：+inspection:write（M5 执行）、+knowledge:write（M6 回填）、
	// +h5:use（M8 使用）、−audit:list / −audit:export（M9 平台管理对 D 是「—」）。
	//
	// ⚠️ 收授权必须同时删掉 casbin 里的陈旧 p 行，否则 roleGrants 会拿旧行放行
	// —— 本轮的做法是 authz.PruneMechopsPolicies（声明式收敛，见 §2.2.4）。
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
		"mechops:views:list", "mechops:screen:view",
		"mechops:fa:list",
		"mechops:inspection:list", "mechops:inspection:write",
		"mechops:symptoms:write", "mechops:spare:list",
		"mechops:knowledge:list", "mechops:knowledge:write",
		"mechops:h5:use",
	},

	// S 路段管理员 30 键（PRD-001 §2.4 对齐后）。
	//
	// PRD-001 §2.4：+orders:action（M4「域内读写」）、+h5:use（M8 使用）、
	// −audit:list / −audit:export（M9 平台管理对 S 是「—」）。
	//
	// ⚠️ 与 D 一样，收紧的两处靠 authz.PruneMechopsPolicies 删掉陈旧 p 行 ——
	// 只改矩阵不删行 = 没有任何实际收紧。
	//
	// Deliberately absent: the config-class keys (types:write, collect:write,
	// collect:dispatch, alerts:write, views:write, iam:list, settings:write,
	// governance:write) and the A/D-only triage keys (collect:test,
	// status:manual, contracts:write, ledger:write).
	RoleSection: {
		"mechops:types:list",
		"mechops:sites:list", "mechops:sites:write",
		"mechops:resources:list", "mechops:resources:write", "mechops:resources:export",
		"mechops:collect:list",
		"mechops:status:list", "mechops:status:export",
		"mechops:alerts:list", "mechops:alerts:ack", "mechops:alerts:escalate",
		"mechops:alerts:export",
		"mechops:diagnosis:list",
		"mechops:orders:list", "mechops:orders:write", "mechops:orders:action",
		"mechops:views:list", "mechops:screen:view",
		"mechops:fa:list", "mechops:fa:write",
		"mechops:inspection:write", "mechops:inspection:list", "mechops:inspection:plan",
		"mechops:stock:write",
		"mechops:symptoms:write", "mechops:spare:list", "mechops:knowledge:list",
		"mechops:performance:list", "mechops:h5:use",
	},

	// V 只读 15 键（PRD-001 §2.4 对齐后）。
	//
	// PRD-001 §2.4：+h5:use（M8「只读」—— 于是 V 能进 H5、能扫码看设备卡），
	// −audit:list（M9 平台管理对 V 是「—」；§1.3 V 行的"稽核"与 §2.4 冲突，
	// 本轮按 §2.4 执行，见 W2）。
	//
	// Never: the three export keys (P0-3.1), performance:list (P0-3.2) and now
	// audit:list/audit:export (M9) — V 的"H5 只读"由**写键缺失**表达：
	// h5:use 只挂在纯读/入口路由上，写路由挂 orders:write / inspection:write，
	// 而 V 两个都没有（§2.2.3）。
	RoleViewer: {
		"mechops:types:list",
		"mechops:sites:list",
		"mechops:resources:list",
		"mechops:collect:list",
		"mechops:status:list",
		"mechops:alerts:list",
		"mechops:diagnosis:list",
		"mechops:orders:list",
		"mechops:views:list", "mechops:screen:view",
		"mechops:fa:list",
		"mechops:inspection:list",
		"mechops:spare:list", "mechops:knowledge:list", "mechops:h5:use",
	},

	// F 现场技师 13 键（PRD-001 §2.4 对齐后）。
	//
	// PRD-001 §2.4：+collect:list / status:list（M2 读）、+alerts:list（M3 读本 FA）。
	// 这三个读键**各自都补了行级谓词**（§2.2.5，biz/mechops/field_scope.go 的
	// FieldScopedResourceIDsSubquery）—— 授键与收窄必须在同一批落地，只授不收
	// 等于让现场看到全中心的告警与状态。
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
		"mechops:collect:list", "mechops:status:list", "mechops:alerts:list",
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
	out := make([][4]string, 0, 130)
	for _, role := range Roles {
		for _, key := range KeysOf(role) {
			out = append(out, [4]string{role, "*", key, ActOf(key)})
		}
	}
	return out
}
