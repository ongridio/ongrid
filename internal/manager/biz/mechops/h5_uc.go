package mechops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 现场端（H5）身份与设备绑定（FR-106 / T-24）
//
// 两件事：
//
//	身份：企微 OAuth 的 code → 平台用户。走 H5IdentityPort（生产是真实实现，
//	      测试用替身）。**不允许**在 biz 里出现"解析失败就当某个默认用户"这种
//	      兜底 —— 现场端拿错身份等于让他看别人的设备。
//	绑定：扫码得到的设备必须在台账里，**且在 F 的可见范围内**，否则 403
//	      device_unbound。可见范围复用 T-56 的 field_scope 谓词，不另起一套。
// ---------------------------------------------------------------------------

// H5Identity is who the H5 session belongs to.
type H5Identity struct {
	UserID   uint64
	UserName string
	// WeComUserID 是企微侧的 userid 原文，只用于审计与排查，不参与可见性判定
	// （可见性一律用 FieldUserID 的十进制串，见 field_scope.go）。
	WeComUserID string
}

// H5IdentityPort exchanges a WeCom OAuth code for a platform identity.
//
// 错误约定（HTTP 层据此分流，别都报 401）：
//   - code 无效 / 已使用 → errs.ErrUnauthorized（401）
//   - 企微不可达 / 5xx      → ErrH5Upstream（502）
//   - 企微用户没有平台账号   → errs.ErrForbidden（403 h5_identity_unmapped）
type H5IdentityPort interface {
	ExchangeCode(ctx context.Context, code string) (*H5Identity, error)
}

// FieldScopeFor builds the caller scope of an H5 session.
//
// 角色恒为 F：H5 端点只服务现场技师，身份来自企微，不存在"用 PC 角色访问 H5"
// 这条路径。Domains 留空 = AllDomains 为假 → 由行级隔离收口（F 只看到自己的）。
//
// ⚠️ 这个 Scope 刻意**不填 MechopsRoles**（T-51 D-4）：H5 token 只带一个
// 角色，没有 per-中心的信息可填。行级判据因此走 fieldDoms() 的单值回落
// （MechopsRoles 为空 且 Role==mechops_field → 全部可见中心都算 F），
// 而身份守卫走 IsFieldScope()（同一份回落）。把回落去掉会让现场端立刻裸奔，
// 也会让 H5 三条主链全 403 —— 这是 T-51 最容易被写错的一处（设计 §十 9.2）。
func FieldScopeFor(id *H5Identity) Scope {
	if id == nil {
		return Scope{}
	}
	return Scope{UserID: id.UserID, UserName: id.UserName, Role: RoleField}
}

// BindH5Device resolves a scanned device for the field app.
//
// 校验顺序（顺序即错误码优先级）：
//  1. 台账里没有这个 code → 403 device_unbound（不是 404：对现场来说"这台设备
//     不在台账里"和"你不能扫它"是同一件事，都不该继续）；
//  2. 在台账但不在我的可见范围 → 也是 403 device_unbound，但 reason 里说明
//     "不在你名下的工单或扫描记录里"（运维排查时才分得清是哪种）。
//
// 为什么用同一个错误码：现场技师看到两个不同的码只会来问"这两个有什么区别"，
// 而两种情况他都要做的事完全相同 —— 找调度确认。区分留在 reason 里。
func (s *Service) BindH5Device(ctx context.Context, sc Scope, resourceCode string) (*mechops.Resource, error) {
	if resourceCode == "" {
		return nil, invalid("resource_code is required")
	}
	if s.dep.Resources == nil {
		return nil, fmt.Errorf("%w: resource ledger is not wired", errs.ErrNotWiredYet)
	}
	// PRD-001 §2.2.3：**两个分支**。
	//
	// 触发这条改动的事实：§2.4 M8 把 `h5:use` 给了五个角色（V 也要"能进 H5、能
	// 扫码看设备卡"），而这里原来第一句就是 `if !sc.IsFieldScope() { 403 }`
	// —— 那是**身份**守卫（"这个会话是不是现场会话"），不是权限键。只改矩阵不
	// 改这里，D/S/V/A 打 `/h5/devices/{code}` 会全部 403，M8 那一列就只写在纸上。
	//
	// 两个分支的**判据不同，所以失败码也不同**（R-13 的替代方案，已登记风险）：
	//
	//	F   → 原严格路径，一字不改：台账没有 / 不在我的可见范围 → 409 device_unbound
	//	      并写扫码留痕（`last_scanned_by`，那是 F 行级隔离的凭据）
	//	非F → 走 PC 读面：GetResourceByCode + requireDomain（等价于
	//	      GET /scan/{code} 的读法）；未命中 → 404 mechops.not_found
	//	      **不写 last_scanned_by**：扫码留痕是 F 的行级隔离凭据，给非 F 写会
	//	      把隔离面搅乱（他在 A 中心扫一下，就把那台设备挂进了他自己的
	//	      "我扫过的设备"集合 —— 而他自己并不受那个集合约束）
	//
	// 为什么非 F 不改用 409：404 是 PC 读面的既有契约（scanResource 找不到就是
	// not_found），且"非 F 打不开一台设备"与"这台设备不在台账里"对调度是同一个
	// 待办（去补台账 / 去要权限）。
	if !sc.IsFieldScope() {
		res, err := s.dep.Resources.GetResourceByCode(ctx, resourceCode)
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				return nil, notFound(fmt.Sprintf("device %s is not in the ledger", resourceCode))
			}
			return nil, err
		}
		if err := requireDomain(sc, res.Dom); err != nil {
			return nil, withTarget(err, TargetResource, uitoa(res.ID))
		}
		return res, nil
	}
	res, err := s.dep.Resources.GetResourceByCode(ctx, resourceCode)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, conflict("device_unbound: %s is not in the ledger", resourceCode)
		}
		return nil, err
	}
	// 可见范围：与列表同一套谓词（我名下工单的设备 ∪ 我扫过的设备）。
	// 抽成方法而不是内联，是因为现场报修（T-26）要用同一套判定 —— 两处各写
	// 一遍，迟早会出现"能报修但打不开设备卡"。
	visible, err := s.h5ResourceVisible(ctx, sc, res)
	if err != nil {
		return nil, err
	}
	if !visible {
		return nil, conflict("device_unbound: %s is not among your work orders or scans", resourceCode)
	}

	// 判定通过之后再写扫码留痕（T-25 的写侧；T-56 的读侧靠这一列）。
	//
	// ⚠️ **为什么不是先留痕再判定** —— 那样"第一次扫就能看"，体验更好，但
	// 可见范围本身就包含「我扫过的设备」：先写等于自己给自己发通行证，行级隔离
	// 会退化成"扫谁看谁"（F 拿到任意设备编码就能打开它的设备卡）。
	//
	// **口径已定（2026-12-12 裁决）：保持严格隔离。** 现场第一次扫必须先有工单
	// （或此前扫过该设备）。这与方案 §2.7「谁扫谁处理」的表述有张力，取舍是：
	// 隔离是安全边界，体验是效率问题 —— 让技师找调度开单，比让任何人凭一个
	// 设备编码打开设备卡要可接受得多。
	//
	// 若将来要放开，正确做法是在这里加一条**显式的**"扫到即授权"规则（最好是
	// 带范围条件：本路段内才授权）并同步改隔离用例，而不是把这两行代码往上挪。
	if uid := FieldUserID(sc); uid != "" {
		if err := s.dep.Resources.TouchScan(ctx, res.ID, uid, time.Now().UTC()); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// h5ResourceVisible reports whether one ledger resource is inside the caller's
// field scope (devices on my work orders ∪ devices I have scanned).
//
// 两次查询是刻意的：第一次带资源类型收窄（走 idx_res_type_status），没命中
// 再去掉类型过滤精确确认 —— 台账里 subtype 填错时，类型过滤会把本该可见的
// 设备挡在外面，现场表现为"扫了打不开"。
//
// 调用方必须先通过 IsFieldScope 校验：这个函数不判角色，它假设 sc 已经是 F。
func (s *Service) h5ResourceVisible(ctx context.Context, sc Scope, res *mechops.Resource) (bool, error) {
	if res == nil {
		return false, nil
	}
	// T-51 P1-4 ①：**扫描可见也必须限制在授权中心内**。
	//
	// 这两个查询此前只带 `ResourceQueryForField`（行级谓词），没带中心维度：
	// 一个在 A 中心是 F 的人，如果曾在 C 中心扫过一台设备，`last_scanned_by = 我`
	// 就足以让 `GET /h5/devices/{code}` 把 C 中心的设备卡打开 —— 列表被 dom
	// 谓词挡住了，H5 这条读面没有。补的是同一个维度（`domFilter` 的三态：
	// AllDomains 不下推、零中心非超管 `dom IN ('')` 匹配不到）。
	//
	// 为什么不在函数入口直接拒（"中心不属于我 → device_unbound"）：这条读面
	// 的既有失败形态是 **409 device_unbound**（不是 403），现场只看得懂那一个
	// 提示；改成 403 会把"这个设备不归你"变成一个新的契约。让谓词把它筛掉，
	// 落回原来的 device_unbound 即可。
	doms, applyDom := domFilter(sc)
	base := func() ResourceQuery {
		q := ResourceQuery{}
		if applyDom {
			q.Domains = doms
		}
		return q
	}
	q1 := base()
	q1.Page, q1.ResourceType, q1.Subtype = Page{Page: 1, PageSize: 1}, res.ResourceType, res.Subtype
	rows, _, err := s.dep.Resources.ListResources(ctx, ResourceQueryForField(sc, q1))
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.ID == res.ID {
			return true, nil
		}
	}
	q2 := base()
	q2.Page = Page{Page: 1, PageSize: 200}
	all, _, err := s.dep.Resources.ListResources(ctx, ResourceQueryForField(sc, q2))
	if err != nil {
		return false, err
	}
	for _, row := range all {
		if row.ID == res.ID {
			return true, nil
		}
	}
	return false, nil
}

// ErrH5Upstream 表示"企微侧不可用"（超时、5xx、access_token 拿不到）。
//
// 必须与"code 无效"分开：前者该重试、该告警运维；后者是用户重开一次页面的事。
// 都报 401 会让监控看不到企微故障。
var ErrH5Upstream = errors.New("h5 upstream unavailable")

// H5SessionCookieName is the HttpOnly cookie the H5 login drops.
//
// 为什么不用 localStorage：企微内嵌浏览器里 localStorage 能被任何注入脚本读走，
// 而 H5 是"把手机交给现场人员"的场景。HttpOnly + Secure + SameSite=Lax 让 token
// 不出现在 JS 可达的地方。
const H5SessionCookieName = "ongrid_h5_token"

// H5SessionTTL 是一个班次：8 小时。
const H5SessionTTL = 8 * 60 * 60

// H5SessionIssuerPort issues the JWT an H5 session carries.
//
// 为什么要走端口而不是直接调 auth.Signer：biz 不 import 具体鉴权实现，
// 而 TTL（8 小时一个班次）是**业务决定**，放在这里、签发算法留在适配器。
type H5SessionIssuerPort interface {
	IssueH5Token(ctx context.Context, id *H5Identity, ttlSeconds int) (string, error)
}

// H5Session is the result of a successful code exchange.
type H5Session struct {
	Identity *H5Identity
	Token    string
}

// CreateH5Session exchanges a WeCom OAuth code for a field session.
func (s *Service) CreateH5Session(ctx context.Context, code string) (*H5Session, error) {
	if s.dep.H5Identity == nil || s.dep.H5Issuer == nil {
		return nil, fmt.Errorf("%w: h5 identity or session issuer is not wired", errs.ErrNotWiredYet)
	}
	id, err := s.dep.H5Identity.ExchangeCode(ctx, code)
	if err != nil {
		return nil, err
	}
	token, err := s.dep.H5Issuer.IssueH5Token(ctx, id, H5SessionTTL)
	if err != nil {
		return nil, err
	}
	return &H5Session{Identity: id, Token: token}, nil
}

// FieldUserLabel is what the watermark shows as the worker id.
func FieldUserLabel(id *H5Identity) string {
	if id == nil {
		return ""
	}
	if id.UserName != "" {
		return id.UserName
	}
	return strconv.FormatUint(id.UserID, 10)
}

// ---------------------------------------------------------------------------
// GET /h5/me（PRD-001 §2.4.2）
// ---------------------------------------------------------------------------

// H5Me 是 `GET /v1/mechops/h5/me` 的响应。
//
// 为什么 H5 必须自带一份身份与权限："H5 用 cookie 鉴权，而 PC 的
// `/permissions/me` 只认 Authorization header —— 现场端拿不到那一份，就没有
// 任何依据决定'哪个按钮该出现'。" 两份必须是同一个实现（同一个 `Allowed`），
// 否则会出现"按钮在、端点 403"。
type H5Me struct {
	UserID   uint64 `json:"user_id"`
	UserName string `json:"user_name"`
	// WorkerNo 与 `POST /h5/session` 的 `worker_no` 同源同算法（FieldUserLabel）：
	// 两处不一致会让水印上的工号与登录响应里的工号是两个字符串。
	WorkerNo string `json:"worker_no"`
	// Role 是"所有中心一致"时的便捷值（混合角色时是 ""）；Roles 才是权威。
	// 与 /permissions/me 同口径（permissionRoles）。
	Role  string            `json:"role"`
	Roles map[string]string `json:"roles"`
	// FieldScope 只是前端降级提示（"写按钮是否可能出现"），**不是权限判据**。
	FieldScope  bool     `json:"field_scope"`
	Permissions []string `json:"permissions"`
	Can         H5MeCan  `json:"can"`
	// Todos 是"可办事项"。它是**指针**：null = 不知道（数据源未装配或查询失败），
	// 0 = 没有。两者必须可区分 —— `/h5/me` 是 H5 的第一跳，它挂了整端都打不开。
	Todos *H5MeTodos `json:"todos"`
}

// H5MeCan 是 `permissions` 的四个便利视图（"入口可见 == 端点会接受你"）。
//
// 四个键只来自三个 obj:act：`orders:write` 承载 report / fill_result /
// issue_parts，`inspection:write` 承载 inspect。**不是新的权限判据**。
type H5MeCan struct {
	Report     bool `json:"report"`
	FillResult bool `json:"fill_result"`
	Inspect    bool `json:"inspect"`
	IssueParts bool `json:"issue_parts"`
}

// H5MeTodos 是三个可办事项计数。全用 *int：见 H5Me.Todos。
type H5MeTodos struct {
	// OpenOrders = 在办工单数（全量 total 减去 closed 与 cancelled）。
	//
	// 为什么减两次而不是加一个"多状态"过滤：`OrderListFilter` 只有一个
	// `Status string`，硬凑多状态会在用例层造出第二套过滤口径。三次 COUNT
	// 都走索引，代价可以接受，换来的是"在办"这个词只有一个定义。
	OpenOrders *int `json:"open_orders"`
	// RunnablePlans / RunningRuns 与 `GET /h5/inspection/tasks` **同一个数据源**
	// （ListH5InspectionTasks）—— 否则会出现"入口说 2 条、点进去 0 条"。
	RunnablePlans *int `json:"runnable_plans"`
	RunningRuns   *int `json:"running_runs"`
}

// H5Me 组装现场端的身份、权限与可办事项。
//
// 权限判定与 `/permissions/me` 完全同源：`AllObjActs()` 逐个过 `Allowed()`
// （同一条求值路径，见 permissions_uc.go 的注释）。
func (s *Service) H5Me(ctx context.Context, sc Scope) (*H5Me, error) {
	roles, primary, _ := permissionRoles(sc)
	if roles == nil {
		// 单值回落（off 档 / H5 会话）时 roles 没有 per-中心 数据可填 —— 给 {} 而
		// 不是 null，让客户端少一个分支（`role` 字段仍带便捷值）。
		roles = map[string]string{}
	}
	out := &H5Me{
		UserID:      sc.UserID,
		UserName:    sc.UserName,
		WorkerNo:    FieldUserLabel(&H5Identity{UserID: sc.UserID, UserName: sc.UserName}),
		Role:        primary,
		Roles:       roles,
		FieldScope:  sc.IsFieldScope(),
		Permissions: []string{},
		Todos:       &H5MeTodos{},
	}
	for _, objAct := range AllObjActs() {
		if s.Allowed(ctx, sc, objAct) {
			out.Permissions = append(out.Permissions, objAct)
		}
	}
	out.Can = H5MeCan{
		Report:     s.Allowed(ctx, sc, "mechops:orders:write"),
		FillResult: s.Allowed(ctx, sc, "mechops:orders:write"),
		Inspect:    s.Allowed(ctx, sc, "mechops:inspection:write"),
		IssueParts: s.Allowed(ctx, sc, "mechops:orders:write"),
	}

	// 三个计数各自失败各自为 null（不让整个 /h5/me 501/500）。
	if n, err := s.h5OpenOrderCount(ctx, sc); err == nil {
		out.Todos.OpenOrders = &n
	}
	if tasks, err := s.ListH5InspectionTasks(ctx, sc); err == nil && tasks != nil {
		plans, runs := len(tasks.Plans), len(tasks.Runs)
		out.Todos.RunnablePlans = &plans
		out.Todos.RunningRuns = &runs
	}
	return out, nil
}

// h5OpenOrderCount = 在办工单数（PRD-001 §2.4.2 的裁定：全量 − closed − cancelled）。
func (s *Service) h5OpenOrderCount(ctx context.Context, sc Scope) (int, error) {
	page := Page{Page: 1, PageSize: 1}
	_, total, err := s.ListOrders(ctx, sc, page, OrderListFilter{})
	if err != nil {
		return 0, err
	}
	_, closed, err := s.ListOrders(ctx, sc, page, OrderListFilter{Status: mechops.OrderClosed})
	if err != nil {
		return 0, err
	}
	_, cancelled, err := s.ListOrders(ctx, sc, page, OrderListFilter{Status: mechops.OrderCancelled})
	if err != nil {
		return 0, err
	}
	n := int(total - closed - cancelled)
	if n < 0 {
		// 三次 COUNT 之间有行被改状态时可能出现负数；0 比负数诚实（"没有"而不是
		// "欠 -1 件"），而这类瞬态本来就无法在单次请求里消除。
		n = 0
	}
	return n, nil
}

// PartIDByCode 把备件业务编码换成 id，供 `POST /h5/spare/issue` 的请求体整形用。
//
// 为什么这个解析必须在 biz 而不是 handler：端口（SpareMaster.GetPartByCode）是
// 业务依赖，handler 只该做"解码 + 调用例 + 写响应"。未命中返回 `errs.ErrNotFound`
// （→ 404 mechops.not_found），与 PC 侧"备件不存在"同一个码。
func (s *Service) PartIDByCode(ctx context.Context, code string) (uint64, error) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return 0, invalid("part_code is required")
	}
	if s.dep.SpareMaster == nil {
		return 0, fmt.Errorf("%w: mechops.spare_master_not_wired", errs.ErrNotWiredYet)
	}
	part, err := s.dep.SpareMaster.GetPartByCode(ctx, trimmed)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return 0, notFound(fmt.Sprintf("spare part %s is not in the master data", trimmed))
		}
		return 0, err
	}
	if part == nil {
		return 0, notFound(fmt.Sprintf("spare part %s is not in the master data", trimmed))
	}
	return part.ID, nil
}
