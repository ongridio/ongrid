package mechops

import (
	"context"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// allObjActs is the closed permission surface (HLD 11.2.1). The server layer
// registers its routes against these same constants.
//
// S0 extends the original 28 with exactly the four keys its own surface
// declares (FR-101 契约写、FR-104 功能体读/写、FR-107 抽检写). The remaining 12
// keys of the 44-key target belong to the slices that introduce their
// endpoints — adding a key before its routes exist would only widen the menu
// with pages that cannot load.
//
// mechops:ledger:write is the one key registered ahead of its endpoints: the
// S0 interface contract already freezes POST /ledger-checks (T-07/T-08, same
// slice, different assignee), and a key with no route grants nothing until
// those routes are mounted.
var allObjActs = []string{
	"mechops:types:list", "mechops:types:write",
	"mechops:sites:list", "mechops:sites:write",
	"mechops:resources:list", "mechops:resources:write", "mechops:resources:export",
	"mechops:collect:list", "mechops:collect:write", "mechops:collect:dispatch", "mechops:collect:test",
	"mechops:status:list", "mechops:status:export", "mechops:status:manual",
	"mechops:alerts:list", "mechops:alerts:write", "mechops:alerts:ack", "mechops:alerts:escalate",
	"mechops:diagnosis:list",
	"mechops:orders:list", "mechops:orders:write", "mechops:orders:action",
	"mechops:audit:list", "mechops:audit:export",
	"mechops:iam:list",
	"mechops:views:list", "mechops:views:write", "mechops:screen:view",
	// S0 additions (FR-101 / FR-104 / FR-107).
	"mechops:contracts:write",
	"mechops:fa:list", "mechops:fa:write",
	"mechops:ledger:write",
	// S1 T-56/T-24 additions. 这两个键不给 F 之外的任何角色（见 roleFallback），
	// 但必须先进入封闭集合，否则 Allowed() 会在第一行就把它们判成 unknown。
	"mechops:h5:use", "mechops:inspection:write",
	// T-34：巡检的**读**键（本期唯一新增的权限键）。
	//
	// 为什么要单独一个键：`write` 从 T-24 起就只给了 F，而"看计划与报告"是
	// O（调度）/S（路段管理员）/V（只读）的日常 —— 没有 list 他们连巡检页都
	// 打不开，而给 write 又会让他们能改计划和执行。
	//
	// ⚠️ 已知粒度问题（设计 R-4 / Q-6，登记给 T-51 与 T-43）：
	//   ① `write` 同时覆盖"执行巡检"与"编计划"。F 有 write 意味着 F 也能建/改
	//      计划 —— 这是 T-24 的既成事实，本期**不拆键**（拆了会动 T-39 已用的
	//      键），把"执行"与"编计划"拆成两键归 T-51。
	//   ② 菜单项（下方 PermissionsMe）仍挂在 `write` 上，所以 O/S/V 拿到 list
	//      也看不到巡检菜单。归 T-43 一起修。
	"mechops:inspection:list",
	// T-36：备件**物账**的写键（备件主数据 / 库位 / 水位 / 绑定 / 替代 /
	// 补货入库 / 盘点）。
	//
	// 为什么不给 O（operator / D 值班员）：D 的写面是工单与告警（19 键），
	// 库存实物账在「中心库管」= S 手上。给了 D 会让"谁动了柜子"出现两个角色，
	// 而盘点差异的追责链正建立在"只有一个角色能改账"上。
	//
	// 为什么不复用 `resources:write`：备件主数据属**台账**，库存属**物账**。
	// T-51 要做 44 键的行级过滤时必须能把两者分开授 —— 一旦合并，"只让他维护
	// 备件目录、不让他改库存数字"这件事就再也表达不出来。
	//
	// **不进 Menu**：本期无前端页面（T-42 承接），加一条挂不上页面的菜单会让
	// /permissions/me 出现死入口（permissions_uc.go:32 的既有教训）。
	"mechops:stock:write",
}

// AllObjActs returns the permission keys (read-only copy).
func AllObjActs() []string {
	out := make([]string, len(allObjActs))
	copy(out, allObjActs)
	return out
}

// PermissionView is the GET /permissions/me payload.
type PermissionView struct {
	Doms []string   `json:"doms"`
	Objs []string   `json:"objs"`
	Menu []MenuItem `json:"menu"`
}

// MenuItem is one sidebar entry gated by an obj:act.
type MenuItem struct {
	Key      string `json:"key"`
	Path     string `json:"path"`
	ObjAct   string `json:"obj_act"`
	CanRead  bool   `json:"can_read"`
	CanWrite bool   `json:"can_write"`
}

// PermissionsMe resolves domains and the menu visibility for the caller.
func (s *Service) PermissionsMe(ctx context.Context, sc Scope) (*PermissionView, error) {
	doms := sc.Domains
	if sc.AllDomains() && s.dep.IAM != nil {
		if all, err := s.dep.IAM.Domains(); err == nil && len(all) > 0 {
			doms = all
		}
	}
	out := &PermissionView{Doms: doms, Objs: []string{}, Menu: []MenuItem{}}
	for _, objAct := range allObjActs {
		// One evaluation path for /permissions/me and every route guard:
		// casbin first, then the role bridge (S-11 统一映射).
		if s.Allowed(ctx, sc, objAct) {
			out.Objs = append(out.Objs, objAct)
		}
	}
	// Order matches the SPA sidebar, so the client can render it verbatim.
	// Every entry names the obj:act its route guard uses (routes.go), which is
	// what makes can_read an honest answer: a page is visible exactly when its
	// own read endpoint would accept the caller.
	out.Menu = []MenuItem{
		{Key: "screen", Path: "/mechops/screen", ObjAct: "mechops:screen:view"},
		// The overview page reads GET /status/overview (guard mechops:status:list,
		// routes.go:94) plus alerts and orders; it never calls a views:* endpoint.
		// Gating the entry on mechops:views:list made "entry visible" and "page can
		// load" two different questions under fine-grained casbin grants. All four
		// built-in roles hold both keys, so nothing changes for them.
		{Key: "overview", Path: "/mechops/overview", ObjAct: "mechops:status:list"},
		{Key: "sites", Path: "/mechops/sites", ObjAct: "mechops:sites:list"},
		{Key: "resources", Path: "/mechops/resources", ObjAct: "mechops:resources:list"},
		// T-43：功能体建模（FR-104）。读端点 GET /fa 的守卫是 mechops:fa:list
		// （routes.go:95）—— 与 A/S/V/F 都持有该键的现状一致：入口可见 == 页面打得开。
		{Key: "functional-assets", Path: "/mechops/functional-assets", ObjAct: "mechops:fa:list"},
		{Key: "types", Path: "/mechops/types", ObjAct: "mechops:types:list"},
		// T-43：数据契约（FR-101）。契约是类型目录的延伸，**读**端点
		// GET /data-contracts 用的是 mechops:types:list（routes.go:88），只有写才是
		// contracts:write（A 独有）。按 write 门禁会把"能看契约、不能改"的 S/V
		// 整页藏掉，而他们本来就能读。
		{Key: "contracts", Path: "/mechops/contracts", ObjAct: "mechops:types:list"},
		{Key: "collect", Path: "/mechops/collect", ObjAct: "mechops:collect:list"},
		{Key: "alerts", Path: "/mechops/alerts", ObjAct: "mechops:alerts:list"},
		// The rule-template page is the alerting console's second tab and its
		// list endpoint is guarded by mechops:alerts:list, so it shares the
		// alerting read key instead of inventing a 29th obj:act.
		{Key: "rules", Path: "/mechops/rules", ObjAct: "mechops:alerts:list"},
		{Key: "diagnosis", Path: "/mechops/diagnosis", ObjAct: "mechops:diagnosis:list"},
		{Key: "orders", Path: "/mechops/orders", ObjAct: "mechops:orders:list"},
		// T-43：备件库存（T-36/37/38 三片的前端落点）。这一页的读端点全部用
		// `mechops:resources:list`（routes.go 的 /spare-parts、/stock-levels、
		// /replenishments、/stocktakes 同键），写另按 stock:write 在页内隐藏。
		{Key: "spare", Path: "/mechops/spare", ObjAct: "mechops:resources:list"},
		// T-43：台账质量抽检（FR-107）。读端点 GET /ledger-checks 的守卫是
		// mechops:resources:list（routes.go:114，那里的原文是"抽检读的是台账"），
		// 写是 ledger:write。
		{Key: "ledger-checks", Path: "/mechops/ledger-checks", ObjAct: "mechops:resources:list"},
		{Key: "audit", Path: "/mechops/audit", ObjAct: "mechops:audit:list"},
		{Key: "views", Path: "/mechops/views", ObjAct: "mechops:views:list"},
		// T-24：现场端（F）的两个入口。h5 是设备卡/扫码，inspection 是巡检执行；
		// 普通角色没有 h5:use / inspection:write，CanRead 自然是 false。
		{Key: "h5", Path: "/mechops/h5", ObjAct: "mechops:h5:use"},
		// T-41：管理端的巡检页（计划 / 执行 / 报告）。门禁用 **list** 而不是
		// T-24 时的 write：这一页的主调用是 GET /inspection/plans（守卫
		// inspection:list），按 write 门禁会让「能看不能建」的 O / V 两个角色
		// 连入口都看不见，而"入口可见 == 它的读取端点会接受你"才是诚实的答案。
		// 建计划/启停按钮在页内另按 write 隐藏；F 仍持有 write，所以现场端入口
		// 不受影响。
		{Key: "inspection", Path: "/mechops/inspection", ObjAct: "mechops:inspection:list"},
	}
	for i := range out.Menu {
		out.Menu[i].CanRead = containsString(out.Objs, out.Menu[i].ObjAct)
		out.Menu[i].CanWrite = containsString(out.Objs, strings.TrimSuffix(out.Menu[i].ObjAct, ":list")+":write")
	}
	// F 的菜单只留三件事：设备卡/扫码、我的工单、巡检执行。
	//
	// 用白名单裁剪而不是靠 CanRead 过滤：F 也有 resources:list（要能读设备卡），
	// 只按权限过滤会让"资产台账"整页出现在现场端 —— 那是一个能翻全场设备的入口，
	// 与"只看自己名下的"这条行级约束自相矛盾。
	if sc.FieldOnly() {
		allow := map[string]bool{"h5": true, "orders": true, "inspection": true}
		field := out.Menu[:0]
		for _, item := range out.Menu {
			if allow[item.Key] {
				field = append(field, item)
			}
		}
		out.Menu = field
	}
	return out, nil
}

// Domains returns the dom tree (flat list; the SPA renders the nesting from
// section_code / parent relations on sites).
func (s *Service) Domains(ctx context.Context, sc Scope) ([]string, error) {
	if s.dep.IAM == nil {
		return sc.Domains, nil
	}
	return s.dep.IAM.Domains()
}

// PermissionCheck is the GET /permissions/check result.
type PermissionCheck struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`
}

// CheckPermission evaluates one (dom, obj, act) tuple, optionally narrowing
// to one resource's domain.
func (s *Service) CheckPermission(ctx context.Context, sc Scope, dom, obj, act string, resourceID *uint64) (*PermissionCheck, error) {
	if !containsString(allObjActs, obj) {
		return &PermissionCheck{Allowed: false, Reason: "unknown obj"}, nil
	}
	if dom == "" {
		return &PermissionCheck{Allowed: false, Reason: "dom is required"}, nil
	}
	if resourceID != nil {
		res, err := s.dep.Resources.GetResource(ctx, *resourceID)
		if err != nil {
			return nil, err
		}
		if res.Dom != dom {
			return &PermissionCheck{Allowed: false, Reason: "resource belongs to another dom"}, nil
		}
	}
	if s.dep.IAM == nil {
		return &PermissionCheck{Allowed: sc.AllDomains(), Reason: "iam not wired"}, nil
	}
	ok, err := s.dep.IAM.Allow(ctx, sc.UserID, dom, obj, act)
	if err != nil {
		return nil, err
	}
	if !ok && (sc.IsSuperuser || sc.AllDomains() || containsString(sc.Domains, dom)) {
		// Same mapping as Allowed: a caller with no casbin policy yet still
		// gets the mechops role answer for the dom they belong to.
		if roleAllows(sc.Role, obj) {
			return &PermissionCheck{Allowed: true, Reason: "role fallback"}, nil
		}
	}
	reason := "allowed"
	if !ok {
		reason = "casbin denied"
	}
	return &PermissionCheck{Allowed: ok, Reason: reason}, nil
}

// Mechops role identifiers (S-11 / HLD 11.2.1). The casbin seeding matrix in
// internal/iam/biz/authz and this bridge share these names, so a policy miss
// (fresh install, stale casbin cache) degrades to the same answer casbin would
// have given. The four names are the A/D/S/V set of the design doc: admin,
// operator (D 值班员, same name as HLD 11.2.1 from v0.10), section (S 路段管理员) and
// viewer.
const (
	RoleAdmin    = "mechops_admin"
	RoleOperator = "mechops_operator"
	RoleSection  = "mechops_section"
	RoleViewer   = "mechops_viewer"
	// RoleField 是 F（现场技师）：只做执行与上报，不碰台账/规则/抽检。
	// 它同时是**唯一**会触发行级隔离的角色（见 Scope.FieldOnly）。
	RoleField = "mechops_field"
)

// MechopsRole maps a caller's platform role onto the namespaced mechops role.
// Legacy platform role names stay accepted (they are what tenantctx carries
// today), so nothing breaks for a user whose membership predates S-11.
func MechopsRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case RoleAdmin, "admin", "org_admin":
		return RoleAdmin
	case RoleOperator, "operator", "user", "member", "org_member":
		return RoleOperator
	case RoleSection, "section":
		return RoleSection
	case RoleViewer, "viewer":
		return RoleViewer
	case RoleField, "field", "technician", "field_engineer", "inspector":
		return RoleField
	default:
		return role
	}
}

// roleFallback is the bridge used when casbin has no mechops policy for the
// caller (fresh install before policy seeding). It mirrors the A/D/S/V matrix
// of HLD 11.2.1: config-class acts are admin-only, exports are denied to
// viewers, everything else is readable by every authenticated role.
var roleFallback = map[string][]string{
	RoleAdmin: nil, // nil == everything
	RoleOperator: {
		"mechops:sites:list", "mechops:resources:list", "mechops:resources:export",
		"mechops:collect:list", "mechops:collect:test",
		"mechops:status:list", "mechops:status:export", "mechops:status:manual",
		"mechops:alerts:list", "mechops:alerts:ack", "mechops:alerts:escalate",
		"mechops:diagnosis:list", "mechops:orders:list", "mechops:orders:write",
		"mechops:orders:action", "mechops:audit:list", "mechops:audit:export",
		"mechops:views:list", "mechops:screen:view", "mechops:types:list",
		// FR-104: every role may read the functional-asset model; only A/S write it.
		"mechops:fa:list",
		// T-34：调度要看计划与报告，但计划由路段管理员编（不给他 write）。
		"mechops:inspection:list",
	},
	// Section: domain-scoped writes plus the exports, no config-class keys and
	// no A/D-only triage keys (19 keys, HLD 11.2.1 S 列).
	RoleSection: {
		"mechops:sites:list", "mechops:sites:write",
		"mechops:resources:list", "mechops:resources:write", "mechops:resources:export",
		"mechops:collect:list",
		"mechops:status:list", "mechops:status:export",
		"mechops:alerts:list", "mechops:alerts:ack", "mechops:alerts:escalate",
		"mechops:diagnosis:list", "mechops:orders:list", "mechops:orders:write",
		"mechops:audit:list", "mechops:audit:export",
		"mechops:views:list", "mechops:screen:view", "mechops:types:list",
		// FR-104 S 列：功能体建模是路段管理员的日常动作。
		"mechops:fa:list", "mechops:fa:write",
		// T-34：**计划的下发者是 S** —— 不给 S 就没人能建计划（只给 F 会让计划
		// 只能由现场编，那不是分工）。write 与 list 都要。
		"mechops:inspection:list", "mechops:inspection:write",
		// T-36：库存实物账的写键只给 S（中心库管）。读用 resources:list（S 已有）。
		//
		// O / V / F 刻意不给：D（值班员）的写面是工单与告警，V 只读，F 只执行。
		// 三者都能**读**备件目录与绑定（台账读键），但改数量、改用量、补货入库
		// 这些动作必须只有一个角色能做 —— 否则盘点差异无法归因到人。
		"mechops:stock:write",
	},
	RoleViewer: {
		"mechops:sites:list", "mechops:resources:list", "mechops:collect:list",
		"mechops:status:list", "mechops:alerts:list", "mechops:diagnosis:list",
		"mechops:orders:list", "mechops:audit:list", "mechops:views:list",
		"mechops:screen:view", "mechops:types:list", "mechops:fa:list",
		// T-34：只读角色能看巡检计划与报告，不能建也不能执行。
		"mechops:inspection:list",
	},
	// F（现场技师）：设备卡/扫码（h5:use）、我的工单（orders:read/write）、
	// 巡检执行（inspection:write + inspection:list，T-34 补 list）。
	//
	// 刻意**不给**的键，都是"现场不决策"的那一类：
	//   resources:write  改台账 —— 现场只上报，台账由路段管理员维护
	//   fa:write         功能体建模 —— 建模是服务端的事
	//   contracts:*      数据契约 —— 管理面
	//   ledger:*         台账质量抽检 —— 抽检必须由不由被抽检方做
	//   alerts:write     告警规则 —— 规则治理不在一线
	RoleField: {
		"mechops:resources:list",
		"mechops:fa:list",
		"mechops:orders:list", "mechops:orders:write",
		"mechops:sites:list",
		// T-34：巡检的 list 与 write 都要 —— 少一个 H5 就打不开巡检列表
		// （write 从 T-24 起就有；list 是本任务新增的）。
		"mechops:h5:use", "mechops:inspection:write", "mechops:inspection:list",
	},
}

// roleAllows consults the legacy bridge for one obj:act.
func roleAllows(role, objAct string) bool {
	list, ok := roleFallback[MechopsRole(role)]
	if !ok {
		return false
	}
	if list == nil {
		return true
	}
	return containsString(list, objAct)
}

// Allowed evaluates one obj:act for the caller. Casbin wins when it has any
// policy for the user; otherwise the legacy role bridge applies. An unknown
// role with no policy is denied (fail-closed).
func (s *Service) Allowed(ctx context.Context, sc Scope, objAct string) bool {
	if !containsString(allObjActs, objAct) {
		return false
	}
	if s.dep.IAM != nil && len(sc.Domains) > 0 {
		for _, dom := range sc.Domains {
			if ok, err := s.dep.IAM.Allow(ctx, sc.UserID, dom, objAct, actFor(objAct)); err == nil && ok {
				return true
			}
		}
	}
	if sc.IsSuperuser {
		return true
	}
	return roleAllows(sc.Role, objAct)
}

// actFor buckets an obj:act onto the casbin action vocabulary.
func actFor(objAct string) string {
	switch {
	case strings.HasSuffix(objAct, ":write"), strings.HasSuffix(objAct, ":manual"),
		strings.HasSuffix(objAct, ":ack"), strings.HasSuffix(objAct, ":escalate"),
		strings.HasSuffix(objAct, ":dispatch"), strings.HasSuffix(objAct, ":action"),
		strings.HasSuffix(objAct, ":test"), strings.HasSuffix(objAct, ":export"):
		return "write"
	default:
		return "read"
	}
}

// AuditList returns the mechops audit page.
func (s *Service) AuditList(ctx context.Context, sc Scope, q AuditQuery) ([]*AuditRow, int64, error) {
	q.Page.Normalize()
	q.Domains, _ = domFilter(sc)
	if s.dep.Audit == nil {
		return []*AuditRow{}, 0, nil
	}
	return s.dep.Audit.ListInDomain(ctx, q)
}

// AuditByResource merges the ledger changes and status history of one asset.
func (s *Service) AuditByResource(ctx context.Context, sc Scope, resourceID uint64, from, to string) (map[string]any, error) {
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	fromT := parseTime(from)
	toT := parseTime(to)
	out := map[string]any{"resource": res, "audit": []*AuditRow{}, "status_history": []*mechops.StatusHistory{}}
	if s.dep.Audit != nil {
		rows, _, err := s.dep.Audit.ListByResource(ctx, resourceID, nil, fromT, toT)
		if err == nil {
			out["audit"] = rows
		}
	}
	if rows, _, err := s.dep.Status.ListHistory(ctx, Page{Page: 1, PageSize: 200}, resourceID, fromT, toT); err == nil {
		out["status_history"] = rows
	}
	return out, nil
}

// parseTime accepts RFC3339 or unix seconds; empty / malformed yields nil so
// a bad filter degrades to "no time bound" rather than failing the page.
func parseTime(raw string) *time.Time {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return &t
	}
	return nil
}
