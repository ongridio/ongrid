package mechops

import (
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// F（现场技师）的行级隔离（S-11 / T-56）
//
// 角色只回答"能不能做这件事"（功能权限），回答不了"能看到哪些行"。F 的两条
// 行级约束在这里：
//
//	工单：只看 assignee_id = 我
//	设备：看 我名下工单里的设备 ∪ last_scanned_by = 我
//
// 三条设计线：
//
//  1. **只对 F 生效**。AllDomains / 域过滤对其它角色一个字都不变 —— 隔离做错
//     方向的代价是"所有人裸奔"，比不做隔离还糟。所以判定只有一处：
//     Scope.FieldOnly()，且它只认角色，不认别的标志位。
//  2. **过滤下推到 SQL**（单语句谓词）。先查后过滤在分页下会少页：把别人的行
//     取回来再丢，页大小就对不上了，前端会看到"这一页只有 2 条"。
//  3. **身份字符串只有一种写法**：Scope.UserID 的十进制字符串。
//     架构师点名的坑：写侧存企微 userid（如 "zhangsan"）、读侧比对
//     strconv.FormatUint(Scope.UserID)，**永远不相等且不报错**。所以 T-25 写
//     last_scanned_by 时必须用同一个函数 FieldUserID(sc)。
// ---------------------------------------------------------------------------

// FieldOnly reports whether row-level isolation applies to this caller.
//
// 只认角色，不看任何请求参数：行级隔离不能是可选项，否则一个拼错的 header
// 就能让现场端看到全场。
func (s Scope) FieldOnly() bool {
	return MechopsRole(s.Role) == RoleField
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
type ListOrdersQuery struct {
	Page        Page
	Domains     []string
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
	//	status <> 'cancelled' AND (status <> 'closed' OR closed_at > *LiveSince)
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
}

// OrderListQuery builds the storage query from the caller's scope.
//
// 这里是"F 只看到自己的单"的唯一入口：其它角色 AssigneeID 恒为 0，
// SQL 里那条谓词根本不会出现。
func OrderListQuery(sc Scope, p Page, f OrderListFilter) ListOrdersQuery {
	q := ListOrdersQuery{
		Page: p, Status: f.Status, LevelCode: f.LevelCode, SectionCode: f.SectionCode,
		FaID: f.FaID, FaultFamily: f.FaultFamily, IncidentID: f.IncidentID,
		ReviewState: f.ReviewState,
	}
	q.Domains, _ = domFilter(sc)
	if sc.FieldOnly() {
		q.AssigneeID = sc.UserID
	}
	return q
}

// ResourceQueryForField narrows a resource query to what an F may see.
//
// 非 F 原样返回（FieldUserID 为空 = 不加谓词），这条是"别把隔离做成裸奔"的
// 反方向保证：隔离只做加法，不做减法。
func ResourceQueryForField(sc Scope, q ResourceQuery) ResourceQuery {
	if sc.FieldOnly() {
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

// normalizeScannedBy trims and lowercases a scanned-by value on read, so a
// row written by an older integration (mixed case) still matches.
func normalizeScannedBy(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}
