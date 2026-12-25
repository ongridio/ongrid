package mechops

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// F（现场技师）的行级隔离（S-11 / T-56 / T-51 D-4）
//
// 角色只回答"能不能做这件事"（功能权限），回答不了"能看到哪些行"。F 的两条
// 行级约束在这里：
//
//	工单：只看 assignee_id = 我
//	设备：看 我名下工单里的设备 ∪ last_scanned_by = 我
//
// 三条设计线（v1.1 / D-4 重写）：
//
//  1. **判据只有一处：fieldDoms()**。它只认 per-中心的 mechops 角色
//     （Scope.MechopsRoles，来源是 casbin g 规则），不认请求参数、不认 header、
//     不认 IsSuperuser、不认任何新增的标志位。非 F 的中心的过滤一个字都不变。
//     ⚠️ 唯一允许的例外是"单值回落"：MechopsRoles 为空且 Role==mechops_field
//     时，全部可见中心都算 F（off 档 / H5 会话 / 单测构造的 Scope 走这条）。
//     这不是第二个判据，它是同一个判据在"只有一份角色信息"时的退化形态。
//  2. **一个用户可以在不同中心有不同角色**（A 中心 S + B 中心 F 合法，D-4）。
//     所以"是不是 F"不是一个布尔，而是"哪些中心是 F"。
//     IsFieldScope() 只回答"这个会话是不是纯现场会话"，**禁止用于行级谓词**。
//  3. 过滤下推到 SQL（单语句谓词，复合 OR 形态）。先查后过滤在分页下会少页。
//
// 三段话的分工写死如下，违反任何一条都是引入越权或裸奔：
//
//	① fieldDoms()    —— 唯一行级判据（"我在哪些中心是 F"）
//	② RoleIn(dom)    —— 单点判定（"我在这个中心是什么角色"），写面守卫的唯一入口
//	③ IsFieldScope() —— 只回答"这个会话是不是现场会话"，**禁止用于行级**
//
// 身份字符串只有一种写法（设计线 3 的旧文）：Scope.UserID 的十进制字符串。
// 架构师点名的坑：写侧存企微 userid（如 "zhangsan"）、读侧比对
// strconv.FormatUint(Scope.UserID)，**永远不相等且不报错**。所以 T-25 写
// last_scanned_by 时必须用同一个函数 FieldUserID(sc)。
// ---------------------------------------------------------------------------

// fieldDoms returns the centres in which I am F, plus whether that is ALL of my
// visible centres.
//
// Two sources, in priority order:
//  1. multi-centre (new): the doms whose MechopsRoles entry is mechops_field;
//  2. single-value fallback: MechopsRoles empty AND Role == mechops_field → every
//     visible centre counts as F. This is NOT a lenient safety net; it is the
//     literal reading of "when there is only one piece of role information, that
//     role is the role in every centre".
//
// Who actually takes the fallback — and this is the honest list (T-51 v1.2 更正):
//
//	(a) 单测 / 内部手工构造的 Scope（`Scope{Role: RoleField}`，绝大多数 bite
//	    用例都是这么建的）；
//	(b) off 档：`service.Scope()` 在那一段不解析 MechopsRoles，`Role` 就是平台
//	    角色经 legacy 映射后的值；
//	(c) 后台任务与缓存里"只有一份角色信息"的 Scope。
//
// **H5 的 7 个 handler 不走这条回落**：它们和 PC 端用同一个构造器
// `svc.Scope(r.Context())`（handler_h5.go:65/83/103/126/148/182/225），同样解析
// MechopsRoles。`FieldScopeFor` 只被 biz 用例与测试直接调用（`internal/` 里
// **零生产调用点**），它构造的 Scope 是不带 MechopsRoles 的那种"只有一份角色
// 信息"的形态 —— 这才是它落在回落的真实原因，与"H5 生产路径"无关。
// v1.1 的注释把这条因果写反了（原文说"H5's Scope is built by FieldScopeFor"），
// v1.2 改成上面这段事实描述，行为一个字没动。
//
// all=true means "do not bother building a dom predicate": it exists purely so
// that the single-centre F query stays byte-for-byte what it is today (that is
// what keeps the regression surface at zero; see store/order.go).
func (s Scope) fieldDoms() (doms []string, all bool) {
	if len(s.MechopsRoles) > 0 {
		// Intersect with Domains: a role in a centre the caller cannot see grants
		// nothing, and letting it into the predicate would push `dom IN (field)`
		// onto a centre outside the visible set. MechopsRoles keys already come
		// from DomainsOf, so this is belt-and-braces against a hand-built Scope.
		visible := make(map[string]struct{}, len(s.Domains))
		for _, d := range s.Domains {
			visible[d] = struct{}{}
		}
		for dom, role := range s.MechopsRoles {
			// Canonicalise before comparing: the map normally holds the g-row
			// spelling, but a hand-built scope (tests, jobs) may hold an alias.
			if canonicalMechopsRole(role) != RoleField {
				continue
			}
			if _, ok := visible[dom]; !ok && !s.AllDomains() {
				continue
			}
			doms = append(doms, dom)
		}
		sort.Strings(doms)
		if len(doms) == 0 {
			return nil, false
		}
		return doms, len(doms) == len(s.Domains)
	}
	// 单值回落（见上）。
	if canonicalMechopsRole(s.Role) == RoleField {
		return nil, true
	}
	return nil, false
}

// RoleIn returns my mechops role in the given centre ("" = no role there).
// Same single-value fallback as fieldDoms: an empty MechopsRoles means "Role is
// the role everywhere".
//
// **This is the only entry point for "may I write in this object's centre"**
// (dispatch, part issue, technician profile).
func (s Scope) RoleIn(dom string) string {
	if len(s.MechopsRoles) > 0 {
		// Canonicalised for the same reason as fieldDoms: callers compare the
		// answer with == RoleField, and a "field" alias must not read as "not F"
		// (that would silently drop a write-side guard).
		return canonicalMechopsRole(s.MechopsRoles[dom])
	}
	return canonicalMechopsRole(s.Role)
}

// IsFieldScope reports whether this session IS a field session (pure F).
//
// Use it in exactly two kinds of place, and nowhere else:
//
//	A 类 身份守卫 (4)
//	  h5_uc.go            BindH5Device
//	  report_uc.go        ReportFaultFromField
//	  report_uc.go        PreviewFieldReport
//	  permissions_uc.go   PermissionsMe（菜单白名单）
//	C 类 写面守卫 (2)
//	  spare_stock_uc.go   checkIssueActor（第一条条件）
//	  technician_uc.go    CreateTechnician（早期那条，保持纯 F 的 403 优先级）
//
// 共 6 处，由 TestIsFieldScopeHasExactlySixProductionSites 逐**函数名**点名钉死
// （T51-08）。为什么按函数名而不是行号：行号每次重构都会漂，漂了之后门禁只剩
// "数字对得上"，而那正是能被蒙过去的形式。
//
// **禁止用于行级谓词**：行级要看"哪些中心的哪些行"，那是 fieldDoms() /
// RoleIn(dom) 的活。混合角色（S in A + F in B）在这里得到 false —— 他是 PC
// 用户，菜单不该被裁成 3 项。
func (s Scope) IsFieldScope() bool {
	// H5 现场会话令牌的 role 恒为 mechops_field（h5_auth.go），PC 平台角色只有
	// admin / org_admin / member / viewer：令牌本身就是"这是现场会话"的证明。
	// 不能只用 fieldDoms() 的 all 判定 —— 一个在多个中心有基础可见性、但只在
	// 其中一个中心任 F 的技师会让 all=false：设备卡落入非 F 分支（绕过 F 行级
	// 隔离），现场报修预检 403。
	if canonicalMechopsRole(s.Role) == RoleField {
		return true
	}
	_, all := s.fieldDoms()
	return all
}

// fieldRestricted reports whether the caller is F in AT LEAST ONE centre.
//
// It exists for exactly one situation: **the object has no centre column**, so
// "my role in the object's centre" cannot be asked (today: inspection runs and
// plans — `mechops_inspection_runs` carries only executor_id, the plan hides the
// section inside scope_json; P1 adds the dom column).
//
// When the centre is unknown, the safe reading is the strict one: as soon as the
// caller is F anywhere, he may only touch his own rows. The lenient reading
// ("no centre → no F restriction") would let an F in centre B merge an
// inspection run performed by anybody in centre A, and merging rewrites verdicts.
//
// This is NOT a second judgement: it is fieldDoms() with the "all" answer
// widened to "any". Use it only where there is no centre to ask about — every
// place that HAS a centre must use RoleIn(dom).
func (s Scope) fieldRestricted() bool {
	doms, all := s.fieldDoms()
	return all || len(doms) > 0
}

// FieldUserID is the canonical identity string written to / compared against
// last_scanned_by. 只有一个写法，写侧读侧都调它 —— 两边各自拼字符串是这类
// bug 的唯一来源。
func FieldUserID(sc Scope) string {
	if sc.UserID == 0 {
		return ""
	}
	return strconv.FormatUint(sc.UserID, 10)
}

// ListOrdersQuery is the storage query for the order list.
//
// AssigneeID 非 0 时只返回该负责人名下的工单（F 的行级隔离）。用 0 而不是
// 指针：0 是"没有用户"，本来也不该匹配到任何人的工单。
//
// FieldDoms 是 T-51 新增的第二维（见 ports.ResourceQuery 的同名字段）：非空且
// 与 Domains 不等时，store 拼复合谓词 `(dom IN (非F) OR (dom IN (F) AND
// assignee_id = ?))`，一条 SQL 完成逐行判断，分页仍然正确。
type ListOrdersQuery struct {
	Page        Page
	Domains     []string
	FieldDoms   []string
	Status      string
	LevelCode   string
	SectionCode string
	AssigneeID  uint64
	// PrimaryResourceIDs 非空时只返回主设备落在该集合里的工单（T-26 的
	// 「同 FA 同故障 24h 提示既有单」用它查同一组设备的在途单）。
	//
	// 为什么按「主设备」而不是 resource_ids_json：后者是 JSON 文本，LIKE 匹配
	// 会把 12 命中到 123 —— 这种错在联调时表现为"偶尔多出一条提示"。
	PrimaryResourceIDs []uint64
	// CreatedAfter 只看该时刻之后创建的（T-26 的 24 小时窗口）。
	CreatedAfter *time.Time

	// ---- T-29 判重与症状转单的过滤面 ----
	//
	// FaID / FaultFamily 是 24h 判重键的两维：0 / "" 都表示**不过滤**（判重键
	// 不完整时不该退化成"查全部单"）。
	FaID        uint64
	FaultFamily string
	// LiveSince 非空时只返回"仍占判重位"的单：
	//
	//	status NOT IN ('cancelled', 'closed')
	//
	// 口径 = 2026-12-16 PRD-001 严格验收 S-01 修正后（closed 永不占位，闭环即
	// 让位）—— 早期版本这里写的是 `status <> 'cancelled' AND (status <> 'closed'
	// OR closed_at > *LiveSince)`（closed 冷却 24h），已按 S-02b 收敛：SQL 侧与
	// Go 侧 `orderOccupiesDedupeSlot` 必须逐条同口径，否则会出现"预检说放行、
	// 提交说 409"的错位。字段名保留（判重查询的既有契约）。
	//
	// 把这条业务规则放进查询结构体是**有意的**：它是占位口径的唯一 SQL 落点。
	// 摊成三个通用字段（Statuses + ClosedAfter + 排除 cancelled）会让调用方自己
	// 拼出一个可以拼错的谓词，而拼错的后果是**硬 409 误伤**。
	LiveSince *time.Time
	// IncidentID 非空时只返回来源为该 incident / 症状的单（症状转单反查：
	// `GET /orders?incident_id=<symptomID>`，走 idx_order_incident）。
	IncidentID uint64

	// ---- T-33 复盘状态 ----
	//
	// ReviewState 非空（0 值）时只返回处于该复盘状态的单，四值闭集见
	// review_state.go。空串 = **不过滤**（列表默认行集合与改动前完全一致）。
	//
	// 为什么下推一个闭集字符串而不是四个布尔：四种状态的 SQL 谓词互相排斥且
	// 必须与 biz 的 ReviewStateOf **逐条对应**；摊成
	// `ReviewPending / ReviewOverdue / ReviewDone / ReviewNotClosed` 之后，
	// 调用方就能拼出 "overdue AND done" 这种没有意义的组合，而那种查询返回
	// 空集 —— 看起来像"没有逾期的单"。
	//
	// 谓词形状（与 ReviewStateOf 的判定顺序一一对应）：
	//
	//	done        reviewed_at IS NOT NULL
	//	not_closed  reviewed_at IS NULL AND review_due_at IS NULL
	//	pending     reviewed_at IS NULL AND review_due_at IS NOT NULL AND review_due_at >= now
	//	overdue     reviewed_at IS NULL AND review_due_at IS NOT NULL AND review_due_at <  now
	//
	// 四者互斥且穷尽。`not_closed` 看似多余（没关单的单本来不该进"待复盘"），
	// 但少了它 `?review_state=not_closed` 会返回空集，而空集无法与"没有未关单
	// 的单"区分。
	ReviewState string
}

// OrderListFilter 是 GET /orders 的查询维度（T-29 把判重与反查用到的三个
// 过滤键也放进来，让 handler 只用一个结构体传给用例）。
//
// 与 ListOrdersQuery 分开：那个是**存储**查询（含分页偏移与下推谓词），这个是
// **调用方**的过滤意图；dom / assignee 这两层由用例按 Scope 补上，handler
// 不能传。
type OrderListFilter struct {
	Status      string
	LevelCode   string
	SectionCode string
	FaID        uint64
	FaultFamily string
	IncidentID  uint64
	// ReviewState 是 T-33 的唯一新过滤维度（四值闭集；空串 = 不过滤）。
	// 合法性由 ListOrders 校验（非法 → 400），handler 只做透传 ——
	// 与 status / level_code 的既有分层一致。
	ReviewState string
	// ResourceID narrows the list to orders whose primary resource is this id
	// (R-03/R-07: "这台设备上的在途工单"). 0 = no filter.
	ResourceID uint64
}

// OrderListQuery builds the storage query from the caller's scope.
//
// 这里是"F 只看到自己的单"的唯一入口：其它角色 AssigneeID 恒为 0，
// SQL 里那条谓词根本不会出现。
//
// 三种形态（store/order.go 的谓词与它们一一对应）：
//
//	纯 F（含超管+F 的单值回落） → AssigneeID 单独成谓词，SQL 与今天逐字节相同
//	非 F / 无角色               → FieldDoms 留空，SQL 与今天逐字节相同
//	混合（A 中心 S + B 中心 F）  → FieldDoms 非空，走复合 OR 谓词
//
// 超管（AllDomains）不填 FieldDoms：dom 谓词本来就不下推，若还把
// `dom IN (field)` 拼进去，超管反而会被"自己是 F 的那些中心"限制住 ——
// 这正是 newH5FieldServer(..., true, nil) 那族用例在守的行为。
func OrderListQuery(sc Scope, p Page, f OrderListFilter) ListOrdersQuery {
	q := ListOrdersQuery{
		Page: p, Status: f.Status, LevelCode: f.LevelCode, SectionCode: f.SectionCode,
		FaID: f.FaID, FaultFamily: f.FaultFamily, IncidentID: f.IncidentID,
		ReviewState: f.ReviewState,
	}
	if f.ResourceID > 0 {
		q.PrimaryResourceIDs = []uint64{f.ResourceID}
	}
	q.Domains, _ = domFilter(sc)
	doms, all := sc.fieldDoms()
	switch {
	case all:
		q.AssigneeID = sc.UserID
	case len(doms) > 0 && !sc.AllDomains():
		q.FieldDoms = doms
		q.AssigneeID = sc.UserID
	}
	return q
}

// ResourceQueryForField narrows a resource query to what an F may see.
//
// 非 F 原样返回（FieldUserID 为空 = 不加谓词），这条是"别把隔离做成裸奔"的
// 反方向保证：隔离只做加法，不做减法。
func ResourceQueryForField(sc Scope, q ResourceQuery) ResourceQuery {
	doms, all := sc.fieldDoms()
	switch {
	case all:
		// 纯 F（含单值回落 / 超管+F）：单谓词，与今天逐字节相同。
		q.FieldUserID = FieldUserID(sc)
	case len(doms) > 0 && !sc.AllDomains():
		// 混合角色：复合谓词，只把"我是 F 的中心"收窄。
		q.FieldDoms = doms
		q.FieldUserID = FieldUserID(sc)
	}
	return q
}

// FieldVisibleResourceIDsClause is the SQL predicate used for F's device list.
//
//	设备可见 = 我名下工单里的设备 ∪ 我扫过的设备
//
// 两个来源用一条 WHERE 表达（不是两次查询再合并）：合并要处理去重与分页，
// 而 SQL 的 OR 天然做完了。子查询走 idx_order_assignee（assignee_id 上已有
// 索引），last_scanned_by 走单列索引（迁移时加的 idx_res_scanned）。
const FieldVisibleResourceIDsClause = `(id IN (SELECT primary_resource_id FROM mechops_work_orders
	WHERE assignee_id = ? AND delete_marker = 0) OR last_scanned_by = ?)`

// FieldVisibleResourceArgs returns the bind values of the clause above (the
// user id appears twice: once for the order subquery, once for last_scanned_by).
func FieldVisibleResourceArgs(userID string) []any {
	return []any{userID, userID}
}

// FieldScopedResourceIDsSubquery is the "device id set" form of the predicate
// above — the SAME visible set, expressed as a SELECT so an arbitrary resource
// foreign key can be `IN`-ed into it.
//
// 为什么要第二个形态（PRD-001 §2.2.5）：告警 / 状态 / 采集三个读面在拿到
// `alerts:list` / `status:list` / `collect:list` 之前只有 dom 过滤；把这三个键
// 授给 F 而不补谓词，现场就能看到全中心的告警与状态，直接违反 §1.3「F 只能看
// 派给自己的工单和自己扫码的设备」。判据**不新造**：它就是把
// FieldVisibleResourceIDsClause 包进一层 SELECT，所以"列表可见"和"明细可见"
// 永远是同一个集合。
//
// ⚠️ 占位符顺序固定为 (userID, userID)，与 FieldVisibleResourceArgs 一致。
// store 侧的绑定写法一律是：
//
//	db.Where("<col> IN "+FieldScopedResourceIDsSubquery, arg, arg)
//
// 且**只在 userID != "" 时**才拼这一句 —— 空串时 SQL 必须与改动前逐字节相同，
// 这是"隔离只做加法"的反向保证（非 F 的路径零变化）。
const FieldScopedResourceIDsSubquery = `(SELECT id FROM mechops_resources WHERE delete_marker = 0 AND (id IN (SELECT primary_resource_id FROM mechops_work_orders WHERE assignee_id = ? AND delete_marker = 0) OR last_scanned_by = ?))`

// fieldUserIDForRows answers "should this list read carry the row-level
// predicate?". It is the list-read twin of ResourceQueryForField: the same
// three-way verdict (pure F → yes / mixed role → yes / anyone else → no), so a
// role that is not F in any centre gets a byte-identical query.
//
// 空串 = 不加谓词（非 F、无角色，或"我在任何中心都不是 F"）。
func fieldUserIDForRows(sc Scope) string {
	doms, all := sc.fieldDoms()
	if all || (len(doms) > 0 && !sc.AllDomains()) {
		return FieldUserID(sc)
	}
	return ""
}

// normalizeScannedBy trims and lowercases a scanned-by value on read, so a
// row written by an older integration (mixed case) still matches.
func normalizeScannedBy(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}
