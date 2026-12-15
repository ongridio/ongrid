package mechops

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// allObjActs is the closed permission surface (HLD 11.2.1 + T-51).
//
// It is DERIVED from internal/pkg/mechopsperm, never written here: the iam BC
// seeds its p rows from the same table, so a key cannot exist on one side only.
// That drift is exactly what T-51 exists to remove (the old copies had already
// diverged by 8 keys and a whole role while every test stayed green).
//
// 45 keys (mechopsperm.KeyCount) — T-51 closed the surface at 45 (44 + the
// alerts:export split out by P0-3.1), and PRD-001 §2.4 keeps it at 45 (zero
// added, zero removed). `PendingEndpoints` (2 as of PRD-001 §2.3.2:
// symptoms:write + orders:action) have no route yet; they are still created
// because `Allowed()` treats the set as closed — a key that does not exist is
// refused at step ①, so building keys ahead of endpoints is the safe direction.
// Routes-first would make the endpoint "borrow" a key, and borrowed keys are
// the debt this increment pays off.
var allObjActs = mechopsperm.Keys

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
	// Role is the convenient primary role: the role value when every centre
	// agrees, otherwise "". Do NOT gate buttons on it — a mixed-role caller gets
	// "" and every button would vanish. That is what Roles is for.
	Role string `json:"role"`
	// Roles is the AUTHORITATIVE centre → role map. Use this one.
	Roles map[string]string `json:"roles"`
	// MixedRoles is true when the caller holds more than one distinct role, i.e.
	// when "role" is empty and the UI must show per-centre styling.
	MixedRoles bool `json:"mixed_roles"`
}

// MenuItem is one sidebar entry gated by an obj:act.
type MenuItem struct {
	Key      string `json:"key"`
	Path     string `json:"path"`
	ObjAct   string `json:"obj_act"`
	CanRead  bool   `json:"can_read"`
	CanWrite bool   `json:"can_write"`
}

// menuWriteKey overrides the default "<obj_act minus :list> + :write" derivation
// for the two menu entries whose write action is NOT the read key's sibling.
//
// Only two rows: everything else keeps the derived key, so this map cannot grow
// into a second "key → page" table (design R-7).
var menuWriteKey = map[string]string{
	// 巡检页主调用是 GET /inspection/plans（list）；页内写按钮是"编计划/启停"，
	// 那是 inspection:plan。执行在 H5，按 inspection:write。
	"inspection": "mechops:inspection:plan",
	// 备件页的写是物账（stock:write），不是台账写。
	"spare": "mechops:stock:write",
	// T-52：系统设置页的 obj_act 已经是 settings:write（该域没有读键），
	// 推导式会算出 "mechops:settings:write:write" —— 一个不存在的键，
	// 结果是"管理员看得见设置页，但页内所有保存按钮都被隐藏"。
	"settings": "mechops:settings:write",
}

// menuWriteKeyAsReadKey 登记"该页只有写键、没有读键"的菜单项（T-52）。
//
// # 为什么需要这张表
//
// 菜单门禁的诚实性靠一条不变式：**入口可见 == 它的读端点会接受你**。绝大多数
// 页面的实现方式是"menu.obj_act 就是读端点的守卫键"，于是 permissions_menu_test
// 的 TestMenuItemsNameARealReadKey 用一个机械代理来钉它：obj_act 必须落在 casbin
// 的 **read** 分桶里。
//
// 系统设置页是这条代理**唯一**覆盖不到的形状：settings 域没有读键（T-51 的
// D-2 把键面冻结在 45 个，只建了 settings:write），而这一页的读端点
// （GET /settings）本身就挂在 settings:write 上 —— 整页都是平台配置，A 之外
// 连只读都不该给。于是"入口可见 == 页面打得开"是**字面成立**的，只是它用写键
// 表达。
//
// 代理失效时正确的做法是**登记例外并留理由**，而不是把断言改松：改松会让
// 下一个页面真用写键门禁"能读不能写"的角色时不再变红。所以这里与
// menuPathsWithoutSidebar 同一形状 —— 例外必须逐条具名 + 写清理由。
var menuWriteKeyAsReadKey = map[string]string{
	"settings": "T-52：settings 域无读键（键面冻结 45），GET /settings 自身即挂 " +
		"mechops:settings:write；该页无「能读不能写」的角色（只有 admin 持有该键），" +
		"用写键门禁不会藏掉任何人的可读页面。",
}

// PermissionsMe resolves domains and the menu visibility for the caller.
func (s *Service) PermissionsMe(ctx context.Context, sc Scope) (*PermissionView, error) {
	doms := sc.Domains
	if sc.AllDomains() && s.dep.IAM != nil {
		if all, err := s.dep.IAM.Domains(); err == nil && len(all) > 0 {
			doms = all
		}
	}
	roles, primary, mixed := permissionRoles(sc)
	out := &PermissionView{
		Doms: doms, Objs: []string{}, Menu: []MenuItem{},
		Role: primary, Roles: roles, MixedRoles: mixed,
	}
	for _, objAct := range allObjActs {
		// One evaluation path for /permissions/me and every route guard.
		//
		// T-51 §2.2 (b): do NOT read the matrix directly here. A second
		// evaluation path is how /permissions/me and the route guards drifted
		// apart before T-43, and the drift shows up as "the button is there but
		// the API 403s". 44 × AllowedReason costs 44 cache lookups.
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
		// T-43：备件库存（T-36/37/38 三片的前端落点）。
		//
		// T51-07：`obj_act` 从借用的 `mechops:resources:list` 改成**自有键**
		// `mechops:spare:list`，与 18 条备件读路由**同一次提交**落地。
		// 为什么必须同步：菜单的 `can_read` 是 `containsString(objs, ObjAct)`，
		// 而路由守卫换键后 `spare:list` 才是"页面打得开"的真答案。只改路由
		// 不改菜单 → 入口对"有 resources:list 但没有 spare:list"的账号显示、
		// 点进去 403（"入口可见 == 页面打得开"当场破）；只改菜单不改路由 →
		// 反过来，页面打得开而入口不显示。两个方向都是静默缺陷。
		//
		// 五角色都持 `spare:list`，所以内置角色的可见性零变化；写按钮仍按
		// `stock:write`（menuWriteKey 明确映射，见上）。
		{Key: "spare", Path: "/mechops/spare", ObjAct: "mechops:spare:list"},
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
		// T-52：系统设置（运行开关 / 通知渠道 / 数据保留）。
		//
		// 门禁键是 **mechops:settings:write**，不是读键 —— 因为 settings 域
		// 没有读键（键面冻结在 45），而这一页的读端点 GET /settings 自己就挂
		// 在这个键上。登记与理由见 menuWriteKeyAsReadKey（上方）。
		//
		// 效果：只有 mechops_admin 看得到入口，且看得到就打得开；D/S/V/F 既
		// 看不到入口，直连 URL 也会被 MechopsPageGuard 判成整页 403（而不是
		// "页面正常渲染 + 六条红报错"）。
		{Key: "settings", Path: "/mechops/settings", ObjAct: "mechops:settings:write"},
		// T-45：知识库（FR-601/602 的检索面）。
		//
		// 门禁键是 **mechops:knowledge:list**，与 `GET /knowledge/entries` /
		// `GET /knowledge/search` 的守卫同键 —— 五角色都持有它，所以 D/S/V 直接
		// 可见可打开，A 额外看到写按钮（CanWrite 由 menuWriteKey 推导到
		// knowledge:write，只有 A 持有）。
		//
		// **F 被侧栏白名单裁掉**（下方 allow 只有 h5/orders/inspection）：F 持有
		// knowledge:list，但没有桌面侧栏入口。理由是现场端在手机上，
		// "F 的菜单只留三件事"是既有裁定（T-44/45 设计 §7.3）；他仍能直连
		// /mechops/knowledge（页面守卫按 knowledge:list 放行）。
		//
		// 为什么这一页**有**菜单（与备件线"不加菜单"的结论相反）：备件线没页面，
		// 加了就是死入口；知识线有最小页（检索框 + 引用 + 拒答态），而 T-45 的
		// 验收项"引用可点击"必须有一个能点的界面 —— 没有菜单项，验收人只能自己
		// 拼 URL。
		{Key: "knowledge", Path: "/mechops/knowledge", ObjAct: "mechops:knowledge:list"},
		// T-54：绩效评价（FR-704）与周期报表（FR-705）。
		//
		// 两条的门禁键都是 **mechops:performance:list** —— 与 13 条绩效/报表路由
		// 的守卫同键（routes.go 的 ① .. ⑬：**含 5 条写路由**）。为什么写路由能挂
		// 在读键上：键面冻结在 45、没有 performance:write，而这个键事实上是
		// A/S 专属（roles.go 三段逐一核过：D / V / F 都没有）。所以"入口可见 ==
		// 页面打得开"在两条上都是字面成立的。
		//
		// 这一条同时是 **PRD P0-3.1/3.2（V 不能看绩效、不能导出）的界面落点**：
		// V 的 objs 里没有这个键 → CanRead=false → 侧栏不显示入口；直连
		// /mechops/performance 会被 MechopsPageGuard 判成整页 403 空态
		// （而不是"页面正常 + 十三条红报错"）。
		//
		// 为什么现在才加菜单（T-49/T-50 的 §3.8-① 曾裁定"不加菜单"，理由是页面
		// 还不存在 = 死入口）：T-54 把两个页面做出来了，菜单才有落点。两条都是
		// 独立页面，所以各占一条菜单项 —— 与 alerts/rules 两项共用一个键的现状
		// 同一形状。
		{Key: "performance", Path: "/mechops/performance", ObjAct: "mechops:performance:list"},
		{Key: "reports", Path: "/mechops/reports", ObjAct: "mechops:performance:list"},
	}
	for i := range out.Menu {
		out.Menu[i].CanRead = containsString(out.Objs, out.Menu[i].ObjAct)
		writeKey := strings.TrimSuffix(out.Menu[i].ObjAct, ":list") + ":write"
		if override, ok := menuWriteKey[out.Menu[i].Key]; ok {
			writeKey = override
		}
		out.Menu[i].CanWrite = containsString(out.Objs, writeKey)
	}
	// F 的菜单只留三件事：设备卡/扫码、我的工单、巡检执行。
	//
	// 用白名单裁剪而不是靠 CanRead 过滤：F 也有 resources:list（要能读设备卡），
	// 只按权限过滤会让"资产台账"整页出现在现场端 —— 那是一个能翻全场设备的入口，
	// 与"只看自己名下的"这条行级约束自相矛盾。
	//
	// 判据是 IsFieldScope()（身份），不是 fieldDoms()（行级）：菜单是整页粒度，
	// 不 per 中心。混合角色（A 中心 S + B 中心 F）的人有 PC 权限 → 不该被裁成 3 项。
	if sc.IsFieldScope() {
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

// permissionRoles derives the three role fields of PermissionView from a scope.
//
// authoritative map first, convenience value second (design §4.5):
//
//	roles       — centre → role, the field the UI must use;
//	role        — non-empty only when every centre agrees (or when only a single
//	              legacy Role is known, i.e. the off stage);
//	mixed_roles — true when more than one distinct role is held.
//
// objs[] is the UNION over centres. That is not "he may do anything anywhere":
// every request is still decided against the centre of its object. The union
// only answers "should this button appear on this page", and the server keeps
// the last word.
func permissionRoles(sc Scope) (roles map[string]string, primary string, mixed bool) {
	roles = map[string]string{}
	distinct := map[string]struct{}{}
	if len(sc.MechopsRoles) > 0 {
		for dom, role := range sc.MechopsRoles {
			if role == "" {
				continue
			}
			roles[dom] = role
			distinct[role] = struct{}{}
		}
	} else if legacy := legacyMechopsRole(sc.Role); legacy != "" {
		// Off stage / H5 session: the single Role is the role everywhere, but we
		// have no per-centre data to fill `roles` with. Leaving it empty is the
		// honest answer; `role` still carries the convenience value so 90% of
		// single-role callers need no change.
		primary = legacy
	}
	if len(distinct) == 1 {
		for role := range distinct {
			primary = role
		}
	}
	mixed = len(distinct) > 1
	return roles, primary, mixed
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
// internal/iam/biz/authz and this bridge share these names — both sides read
// them from internal/pkg/mechopsperm, so neither can drift.
const (
	RoleAdmin    = mechopsperm.RoleAdmin
	RoleOperator = mechopsperm.RoleOperator
	RoleSection  = mechopsperm.RoleSection
	RoleViewer   = mechopsperm.RoleViewer
	// RoleField 是 F（现场技师）：只做执行与上报，不碰台账/规则/抽检。
	// 它同时是**唯一**会触发行级隔离的角色（见 field_scope.go）。
	RoleField = mechopsperm.RoleField
)

// MechopsRole canonicalises a role name for the ENFORCE stage: it maps the
// retired mechops_* aliases onto the five standard names and everything else
// onto "".
//
// It deliberately does NOT accept platform role names any more (admin /
// org_admin / member / user / operator / viewer). That mapping was the channel
// through which "platform member" impersonated a mechops role, and keeping it
// would leave a second open door right next to the one T-51 closes.
//
// The off stage still needs the old mapping; that is legacyMechopsRole, a
// separate function on purpose. Two functions, not one function branching on a
// mode: branching would make "which path used the old mapping" impossible to
// grep, and a security review has to be able to answer that question.
func MechopsRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case RoleAdmin, RoleOperator, RoleSection, RoleViewer, RoleField:
		return strings.ToLower(strings.TrimSpace(role))
	case "section":
		return RoleSection
	case "field", "technician", "field_engineer", "inspector":
		return RoleField
	default:
		return ""
	}
}

// legacyMechopsRole is the pre-T-51 mapping, platform role names included.
// ONLY the off stage (the rollback path) and the /permissions/me convenience
// field may call it. Never route an enforce-stage decision through it.
func legacyMechopsRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case RoleAdmin, "admin", "org_admin":
		return RoleAdmin
	case RoleOperator, "operator", "user", "member", "org_member":
		return RoleOperator
	case RoleSection:
		return RoleSection
	case RoleViewer, "viewer":
		return RoleViewer
	case RoleField:
		return RoleField
	default:
		return ""
	}
}

// canonicalMechopsRole accepts BOTH the canonical names and the legacy platform
// aliases. It exists for the two places that legitimately see either spelling:
// roleAllows (fed by the off stage's platform role or by a g-row role name) and
// Scope's single-value fallback (fed by an H5 token's "mechops_field" or by a
// test-built Scope).
func canonicalMechopsRole(role string) string {
	if canon := MechopsRole(role); canon != "" {
		return canon
	}
	return legacyMechopsRole(role)
}

// roleFallback is the bridge used when a role's casbin grants are unavailable.
// It IS the shared matrix — nil (admin) means every key — so the bridge can only
// ever be as permissive as the matrix, never more.
var roleFallback = mechopsperm.Grants

// roleAllows consults the legacy bridge for one obj:act.
func roleAllows(role, objAct string) bool {
	list, ok := roleFallback[canonicalMechopsRole(role)]
	if !ok {
		return false
	}
	if list == nil {
		return true // admin: every key
	}
	return containsString(list, objAct)
}

// mode resolves the RBAC stage for one decision.
//
// sc.RBACMode is what the service layer resolved when it built the scope, so a
// scope that travelled (background job, cached) is judged by the stage it was
// built under; a hand-built scope (tests, jobs) falls back to the process
// setting.
func (s *Service) mode(sc Scope) mechopsperm.Mode {
	if sc.RBACMode != "" {
		return mechopsperm.ParseMode(sc.RBACMode)
	}
	return s.rbacMode()
}

// rbacMode reads the stage from ONGRID_MECHOPS_RBAC_V2 (5s cache, see
// mechopsperm.CurrentMode). Flipping it takes effect within five seconds and
// needs no restart — that is the whole point of the three-stage rollout.
func (s *Service) rbacMode() mechopsperm.Mode { return mechopsperm.CurrentMode() }

// AllowedReason evaluates one obj:act AND says why it was refused.
//
// Order is semantics — read the reason before changing it:
//
//	① objAct ∉ 44-key closed set → false, no_key. Nothing else is consulted,
//	   which is the only guarantee that an unknown key can never fail open.
//	② superuser → true, "". Same short-circuit as before.
//	③ walk sc.MechopsRoles (dom → role), stopping at the first centre that
//	   grants the key; the degraded bridge (roleAllows) is consulted per role so
//	   a policy-store miss cannot turn into a 403 storm.
//	④ nothing granted: no roles at all → role_unresolved, otherwise no_key.
//
// Step ③ deliberately does NOT call IAM.Allow(user, dom, obj, act). That is the
// single "swap the decision entry point" of the whole design (§1.2 做法 C): the
// generic wildcards in rolePolicies stay untouched, and mechops simply stops
// asking the question they answer.
//
// ⚠️ D-4: the role used inside the loop is the role OF THAT CENTRE, never
// sc.Role. Anybody who puts sc.Role into this loop reintroduces the bug.
//
// The **off** branch keeps the pre-T-51 answer (allowedLegacy, byte-for-byte the
// rollback guarantee) but now also classifies the refusal: the boolean is
// untouched, only the audit row gains a reason. That is why offDenyCode cannot
// change any decision — it is a pure function of the same inputs, called only
// after the answer is already false.
func (s *Service) AllowedReason(ctx context.Context, sc Scope, objAct string) (bool, DenyCode) {
	mode := s.mode(sc)
	switch mode {
	case mechopsperm.ModeEnforce:
		return s.allowedByCentre(ctx, sc, objAct)
	case mechopsperm.ModeShadow:
		legacy := s.allowedLegacy(ctx, sc, objAct)
		fresh, code := s.allowedByCentre(ctx, sc, objAct)
		if legacy != fresh {
			// Shadow NEVER writes an audit row: a "denied" line for a request that
			// was in fact allowed would corrupt the very metric P0-6.1 relies on.
			// Per-key structured logging is the interim counter until T51-16 adds
			// the Prometheus series (mechops_perm_shadow_deny_total{key,old,new}).
			s.log.Warn("mechops: rbac shadow divergence",
				slog.String("key", objAct),
				slog.Bool("legacy", legacy),
				slog.Bool("v2", fresh),
				slog.String("deny_code", string(code)),
				slog.Uint64("user", sc.UserID))
		}
		if legacy {
			return true, ""
		}
		// 旧路径拒绝时，用**新路径的原因码**做审计（旧路径本身给不出原因）：
		// shadow 档的答案由 legacy 决定，但"为什么被拒"这件事新路径答得更准。
		return false, code
	default:
		ok := s.allowedLegacy(ctx, sc, objAct)
		if ok {
			return true, ""
		}
		return false, offDenyCode(sc, objAct)
	}
}

// offDenyCode classifies a refusal on the rollback stage.
//
// Why it exists: 键级 403 也要写 deny_code，而 off 档的判定路径只回答"行不行"。
// 这个函数**只在已经判成 false 之后**被调用，且不参与任何决策 —— 所以它再怎么
// 保守也不会改变 off 档的行为（P0：off 档必须与今天完全一致）。
//
// 两个出口，与 enforce 档对齐（§6 键级三值里的两个）：
//
//	角色解析不出来（平台角色也不认）→ role_unresolved
//	有角色但这个键不在它的列里      → no_key
func offDenyCode(sc Scope, objAct string) DenyCode {
	if !mechopsperm.Has(objAct) {
		return DenyNoKey
	}
	if len(sc.MechopsRoles) == 0 && legacyMechopsRole(sc.Role) == "" {
		return DenyRoleUnresolved
	}
	return DenyNoKey
}

// allowedLegacy is the pre-T-51 decision path, kept verbatim for the off stage
// so that "ONGRID_MECHOPS_RBAC_V2=off" really is the rollback guarantee it is
// documented to be.
func (s *Service) allowedLegacy(ctx context.Context, sc Scope, objAct string) bool {
	if !mechopsperm.Has(objAct) {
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

// allowedByCentre is the per-centre, two-dimensional decision (centre × role).
func (s *Service) allowedByCentre(ctx context.Context, sc Scope, objAct string) (bool, DenyCode) {
	if !mechopsperm.Has(objAct) {
		return false, DenyNoKey
	}
	if sc.IsSuperuser {
		return true, ""
	}
	if len(sc.MechopsRoles) == 0 {
		// No per-centre role information at all. In enforce mode this is a
		// REFUSAL, not a reason to trust sc.Role: falling back to the platform
		// role here would hand every backfill-missed "member" the operator column
		// (i.e. keep the 14 keys the closure exists to take away), and it would
		// hide the one backfill step that matters most — the H5 field accounts
		// (§十二 12.1 ③: "漏了这一步 = 灰度当天现场端全黑"). Fail closed and say why.
		return false, DenyRoleUnresolved
	}
	for _, dom := range sortedMechopsDoms(sc.MechopsRoles) {
		role := sc.MechopsRoles[dom]
		if role == "" {
			continue
		}
		granted, code := s.roleGrants(ctx, role, objAct)
		if code != "" {
			// Fail closed: continuing with the remaining centres would let a
			// policy-store hiccup widen the answer beyond what was configured.
			return false, code
		}
		if granted {
			return true, ""
		}
		// Degraded bridge per role: a fresh install whose p rows are not seeded
		// yet still answers with the matrix instead of 403-ing everyone.
		if roleAllows(role, objAct) {
			return true, ""
		}
	}
	return false, DenyNoKey
}

// roleGrants asks the IAM port for one role's expanded key set. A missing port
// or a read error is reported as a non-empty deny code, which callers turn into
// fail-closed.
func (s *Service) roleGrants(ctx context.Context, role, objAct string) (bool, DenyCode) {
	if s.dep.IAM == nil {
		return false, ""
	}
	grants, err := s.dep.IAM.MechopsGrantsOf(ctx, role)
	if err != nil {
		s.log.Warn("mechops: role grants unreadable; denying",
			slog.String("role", role), slog.Any("err", err))
		return false, DenyRoleUnresolved
	}
	if len(grants) == 0 {
		return false, ""
	}
	_, ok := grants[objAct]
	return ok, ""
}

// Allowed is the thin wrapper the 30+ existing call sites use.
func (s *Service) Allowed(ctx context.Context, sc Scope, objAct string) bool {
	ok, _ := s.AllowedReason(ctx, sc, objAct)
	return ok
}

// sortedMechopsDoms keeps the centre walk deterministic. Map iteration order
// would otherwise make "which centre decided" (and therefore anything logged or
// cached per request) vary between identical requests.
func sortedMechopsDoms(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// actFor buckets an obj:act onto the casbin action vocabulary.
//
// It MUST agree with mechopsperm.ActOf for every key (asserted per key by
// TestActForMatchesMatrix). `:plan` is the suffix T-51 adds; without it
// inspection:plan would bucket to "read" and its p row would be unreachable.
func actFor(objAct string) string {
	switch {
	case strings.HasSuffix(objAct, ":write"), strings.HasSuffix(objAct, ":manual"),
		strings.HasSuffix(objAct, ":ack"), strings.HasSuffix(objAct, ":escalate"),
		strings.HasSuffix(objAct, ":dispatch"), strings.HasSuffix(objAct, ":action"),
		strings.HasSuffix(objAct, ":test"), strings.HasSuffix(objAct, ":export"),
		strings.HasSuffix(objAct, ":plan"):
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
		return nil, withTarget(err, TargetResource, uitoa(res.ID))
	}
	// T51-10：按设备查审计是设备卡的第三个读面。它与变更历史是同一批行的两种
	// 视角，漏了它等于"变更 tab 403、审计 tab 200"。
	if err := s.requireResourceVisible(ctx, sc, res, ActionResourceAuditRead); err != nil {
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
	if rows, _, err := s.dep.Status.ListHistory(ctx, Page{Page: 1, PageSize: 200}, resourceID, fromT, toT, ""); err == nil {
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
