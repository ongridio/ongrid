package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ErrH5IdentityUnmapped 表示"企微身份有效，但这个人没有平台账号 / 没有目录映射"
// （DT-C2-05）。它同时 wrap errs.ErrForbidden（HTTP 仍是 403），但 HTTP 层据此
// 给出专用 code `h5_identity_unmapped`，而不是笼统的 mechops.forbidden ——
// 现场/运维要能一眼分清"权限不够"与"账号还没开通"。
var ErrH5IdentityUnmapped = errors.New("h5_identity_unmapped")

// H5DeviceHeader 是现场端随请求带来的终端/安装实例标识（DT-C-07 终端绑定）。
//
// 前端在首次加载时生成一个随机 UUID 持久化在本地，登录与后续每个 H5 请求都
// 带这个请求头；会话签发时把它写进 JWT 的 device_id claim，auth 中间件在
// 后续请求里比对请求头与 claim —— 换一台终端拿同一枚 cookie 会 403
// h5_device_mismatch。没有该 claim 的旧令牌（灰度/脚本）保持原行为。
const H5DeviceHeader = "X-H5-Device-Id"

// H5DeviceIDMaxLen 是终端标识的长度上限（UUID/指纹都远小于它）。
const H5DeviceIDMaxLen = 128

// NormalizeH5DeviceID 校验并归一请求里的终端标识。
// 空串 = 未提供（允许旧客户端/无头脚本）；非空必须是 ≤128 的可打印 ASCII
// （不含空格与控制字符），避免把任意文本塞进 JWT claim 与日志。
func NormalizeH5DeviceID(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if len(v) > H5DeviceIDMaxLen {
		return "", invalid("device_id is too long (max %d)", H5DeviceIDMaxLen)
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return "", invalid("device_id contains invalid characters")
		}
	}
	return v, nil
}

// ---------------------------------------------------------------------------
// 现场端（H5）身份与设备绑定（FR-106 / T-24）
//
// 两件事：
//
//	身份：企微 OAuth 的 code → 平台用户。走 H5IdentityPort（生产是真实实现，
//	      测试用替身）。**不允许**在 biz 里出现"解析失败就当某个默认用户"这种
//	      兜底 —— 现场端拿错身份等于让他看别人的设备。
//	绑定：扫码得到的设备必须在台账里，**且在 F 的授权中心内或可见范围内**，
//	      否则 409 device_unbound（DT-C2-02 复测裁定：本中心扫到即授权，跨中心
//	      仍拒；旧的严格隔离语义在 Domains 为空时保持）。
// ---------------------------------------------------------------------------

// H5Identity is who the H5 session belongs to.
type H5Identity struct {
	UserID   uint64
	UserName string
	// WeComUserID 是企微侧的 userid 原文，只用于审计与排查，不参与可见性判定
	// （可见性一律用 FieldUserID 的十进制串，见 field_scope.go）。
	WeComUserID string
	// DeviceID 是签发会话时绑定的终端标识（DT-C-07）。非空时写进 JWT 的
	// device_id claim，后续请求必须携带同一请求头（见 H5DeviceHeader）。
	DeviceID string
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
	//	F   → 台账没有 / 不在本中心且不在我的可见范围 → 409 device_unbound；
	//	      判定通过后写扫码留痕（`last_scanned_by`，那是 F 行级隔离的凭据）
	//	      （DT-C2-02 复测：本中心内扫到即授权，见 h5ScanAuthorized）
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
	// 扫码授权判定：既有可见范围（我名下工单的设备 ∪ 我扫过的设备）内的设备
	// 放行；此外按 DT-C2-02 复测裁定新增「本中心扫到即授权」——资源所属中心在
	// 调用方授权域内也放行（跨中心仍 409）。现场报修（T-26）共用同一个入口，
	// 避免"能报修但打不开设备卡"。
	authorized, err := s.h5ScanAuthorized(ctx, sc, res)
	if err != nil {
		return nil, err
	}
	if !authorized {
		return nil, conflict("device_unbound: %s is not among your work orders or scans", resourceCode)
	}

	// 判定通过之后再写扫码留痕（T-25 的写侧；T-56 的读侧靠这一列）。
	//
	// ⚠️ **为什么不是先留痕再判定** —— 那样会让"被拒的扫码"也留下可见性来源，
	// 拒绝就失去了意义。授权只能来自显式规则（本中心扫到即授权 / 已有工单 /
	// 此前扫过），不能靠"先写一笔，下一轮它就可见了"。
	//
	// **口径变更（DT-C2-02 复测裁定，PRD-001 验收缺口）**：原 2026-12-12 的
	// 「保持严格隔离」会让新技师首次在本中心扫任何设备都 409 device_unbound
	// （既无工单又无扫码记录 → 死锁）。现改为「本中心（路段）内扫到即授权，
	// 跨中心仍 409」：判定显式拆到 h5ScanAuthorized 里，带范围条件；不满足
	// Domains 的旧严格用例（Domains 为空）保持原判定。
	if uid := FieldUserID(sc); uid != "" {
		if err := s.dep.Resources.TouchScan(ctx, res.ID, uid, time.Now().UTC()); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// h5ScanAuthorized 是扫码/现场报修两个入口的授权判定（DT-C2-02 复测裁定）。
//
// 两条放行路径（任一成立即可）：
//
//  1. 资源可见：我名下工单的设备 ∪ 我扫过的设备（h5ResourceVisible，仍带
//     中心维度下推，见该函数注释）；
//  2. 本中心（路段）内扫到即授权：资源所属中心在调用方授权中心列表内
//     （domAllowed）。跨中心仍为 false → 调用方保持原 409 device_unbound
//     文案不变。资源未归属中心（dom 为空）不放行。
//
// 注意 domAllowed 对 Domains 为空的 Scope（FieldScopeFor 构造的旧单测/回落
// 形态）恒为 false，因此既有严格隔离用例不被放宽。这里刻意不使用
// IsFieldScope（身份守卫，禁止用于行级/授权谓词）。
func (s *Service) h5ScanAuthorized(ctx context.Context, sc Scope, res *mechops.Resource) (bool, error) {
	if res == nil {
		return false, nil
	}
	if res.Dom != "" && domAllowed(sc, res.Dom) {
		return true, nil
	}
	return s.h5ResourceVisible(ctx, sc, res)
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
	return s.CreateH5SessionWithDevice(ctx, code, "")
}

// CreateH5SessionWithDevice 在换会话的同时绑定终端标识（DT-C-07）。
// deviceID 为空 = 不绑定（兼容无头脚本/旧客户端）；非空会写进会话令牌的
// device_id claim，由 auth 中间件逐请求核对。
func (s *Service) CreateH5SessionWithDevice(ctx context.Context, code, deviceID string) (*H5Session, error) {
	if s.dep.H5Identity == nil || s.dep.H5Issuer == nil {
		return nil, fmt.Errorf("%w: h5 identity or session issuer is not wired", errs.ErrNotWiredYet)
	}
	dev, derr := NormalizeH5DeviceID(deviceID)
	if derr != nil {
		return nil, derr
	}
	id, err := s.dep.H5Identity.ExchangeCode(ctx, code)
	if err != nil {
		return nil, err
	}
	if id == nil {
		return nil, fmt.Errorf("%w: h5 identity is empty", errs.ErrUnauthorized)
	}
	if dev != "" {
		cp := *id
		cp.DeviceID = dev
		id = &cp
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

// ---------------------------------------------------------------------------
// GET /h5/resources/{code} 设备卡（DT-C2-07 / FR-801）
// ---------------------------------------------------------------------------

// H5DeviceFA 是设备卡上的「所属功能体」摘要。
type H5DeviceFA struct {
	ID                uint64 `json:"id"`
	FaCode            string `json:"fa_code"`
	FaType            string `json:"fa_type"`
	TemplateCode      string `json:"template_code,omitempty"`
	State             string `json:"state"`
	CriticalityWeight int    `json:"criticality_weight"`
	Dom               string `json:"dom,omitempty"`
	SectionCode       string `json:"section_code,omitempty"`
	SiteCode          string `json:"site_code,omitempty"`
}

// H5DeviceOrderBrief 是设备卡「最近 3 单」的一行摘要。
type H5DeviceOrderBrief struct {
	ID         uint64     `json:"id"`
	OrderNo    string     `json:"order_no"`
	Title      string     `json:"title"`
	Status     string     `json:"status"`
	LevelCode  string     `json:"level_code,omitempty"`
	FaultStart *time.Time `json:"fault_started_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// H5DeviceKnowledgeBrief 是设备卡「相关知识」的一行（只含已发布条目）。
type H5DeviceKnowledgeBrief struct {
	EntryCode    string `json:"entry_code"`
	Title        string `json:"title"`
	FaultCode    string `json:"fault_code,omitempty"`
	ResourceType string `json:"resource_type,omitempty"`
	Version      int    `json:"version"`
}

// H5DeviceCard 是设备卡响应：Resource 字段保持原样平铺（旧客户端零破坏），
// 追加四段验收要求的内容 —— fa / recent_orders / knowledge / next_actions。
// 三个数组恒为非 nil（无命中给 []，不返回 null）。
type H5DeviceCard struct {
	*mechops.Resource
	FA           *H5DeviceFA              `json:"fa"`
	RecentOrders []H5DeviceOrderBrief     `json:"recent_orders"`
	Knowledge    []H5DeviceKnowledgeBrief `json:"knowledge"`
	NextActions  []string                 `json:"next_actions"`
}

// BuildH5DeviceCard 组装设备卡的四段扩展内容（FR-801 / DT-C2-07）。
//
// 失败降级：FA / 工单 / 知识任一数据源未装配或查询失败都只让对应段为空数组
// （fa 为 null），不让整张设备卡 500 —— 现场扫码的第一诉求是"看到这台设备"。
func (s *Service) BuildH5DeviceCard(ctx context.Context, sc Scope, res *mechops.Resource) *H5DeviceCard {
	card := &H5DeviceCard{
		Resource:     res,
		RecentOrders: []H5DeviceOrderBrief{},
		Knowledge:    []H5DeviceKnowledgeBrief{},
		NextActions:  []string{},
	}
	if res == nil {
		return card
	}
	if fa := s.primaryFAForFieldReport(ctx, res); fa != nil {
		card.FA = &H5DeviceFA{
			ID: fa.ID, FaCode: fa.FaCode, FaType: fa.FaType, TemplateCode: fa.TemplateCode,
			State: fa.State, CriticalityWeight: fa.CriticalityWeight,
			Dom: fa.Dom, SectionCode: fa.SectionCode, SiteCode: fa.SiteCode,
		}
	}

	// 最近 3 张相关工单（主设备 = 这台设备），按创建时间倒序。
	faultCodes := map[string]bool{}
	if s.dep.Orders != nil {
		rows, _, err := s.dep.Orders.ListOrders(ctx, ListOrdersQuery{
			Page:               Page{Page: 1, PageSize: 20},
			PrimaryResourceIDs: []uint64{res.ID},
		})
		if err == nil {
			sort.SliceStable(rows, func(i, j int) bool {
				if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
					return rows[i].CreatedAt.After(rows[j].CreatedAt)
				}
				return rows[i].ID > rows[j].ID
			})
			for _, o := range rows {
				if o == nil {
					continue
				}
				if len(card.RecentOrders) >= 3 {
					break
				}
				card.RecentOrders = append(card.RecentOrders, H5DeviceOrderBrief{
					ID: o.ID, OrderNo: o.OrderNo, Title: o.Title, Status: o.Status,
					LevelCode: o.LevelCode, FaultStart: o.FaultStartedAt, CreatedAt: o.CreatedAt,
				})
				for _, fc := range orderFaultCodes(o) {
					faultCodes[fc] = true
				}
			}
		}
	}

	// 相关知识：只取已发布条目，按「故障码命中优先 → 设备类型匹配（含通用条目）」，
	// 无命中返回空数组。
	if s.dep.KnowledgeRepo != nil {
		rows, _, err := s.dep.KnowledgeRepo.ListEntries(ctx, KnowledgeQuery{
			Page:         Page{Page: 1, PageSize: 20},
			Status:       mechops.KnowledgeStatusPublished,
			ResourceType: res.ResourceType,
		})
		if err == nil {
			matched := make([]*mechops.KnowledgeEntry, 0, len(rows))
			for _, e := range rows {
				if e == nil || e.Status != mechops.KnowledgeStatusPublished {
					continue
				}
				if e.ResourceType != "" && res.ResourceType != "" && e.ResourceType != res.ResourceType {
					continue
				}
				matched = append(matched, e)
			}
			sort.SliceStable(matched, func(i, j int) bool {
				hi := faultCodes[matched[i].FaultCode]
				hj := faultCodes[matched[j].FaultCode]
				if hi != hj {
					return hi
				}
				return matched[i].ID > matched[j].ID
			})
			for _, e := range matched {
				if len(card.Knowledge) >= 5 {
					break
				}
				card.Knowledge = append(card.Knowledge, H5DeviceKnowledgeBrief{
					EntryCode: e.EntryCode, Title: e.Title, FaultCode: e.FaultCode,
					ResourceType: e.ResourceType, Version: e.Version,
				})
			}
		}
	}

	card.NextActions = h5DeviceNextActions(res, card.RecentOrders)
	return card
}

// orderFaultCodes 从工单 props_json 里取故障码相关字段（fault_code / fault_type）。
// 解析失败不是错误：只是这条工单不参与知识排序加成。
func orderFaultCodes(o *mechops.WorkOrder) []string {
	if o == nil || strings.TrimSpace(o.PropsJSON) == "" {
		return nil
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(o.PropsJSON), &props); err != nil {
		return nil
	}
	out := make([]string, 0, 2)
	for _, key := range []string{"fault_code", "fault_type"} {
		if v, ok := props[key].(string); ok && strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

// h5DeviceNextActions 根据设备状态 / 生命周期 / 在途单给出可执行的下一步文案。
func h5DeviceNextActions(res *mechops.Resource, recent []H5DeviceOrderBrief) []string {
	actions := make([]string, 0, 3)
	if res == nil {
		return actions
	}
	var open *H5DeviceOrderBrief
	for i := range recent {
		if isOpenOrderStatus(recent[i].Status) {
			open = &recent[i]
			break
		}
	}
	switch res.LifecycleState {
	case mechops.LifecycleRetired:
		actions = append(actions, "设备已退役：无需现场处置；如仍在用请联系管理员核对台账状态")
		return actions
	case mechops.LifecycleMaintenance:
		actions = append(actions, "设备处于检修中：完成现场检修后按清单逐项复核并填写结果")
	}
	if open != nil {
		actions = append(actions, fmt.Sprintf("已有在途工单 %s（%s）：先跟进该单，避免重复报修", open.OrderNo, open.Status))
	}
	abnormal := res.Status == "offline" || res.Status == "fault" || res.Reachability == "unreachable"
	if abnormal {
		actions = append(actions, "检查设备供电与网络链路；确认无法恢复后点击「报修」")
	}
	if len(actions) == 0 {
		actions = append(actions, "设备状态正常：按计划执行巡检；发现异常请点击「报修」")
	}
	if open != nil && open.Status == mechops.OrderAssigned {
		actions = append(actions, "该工单已派给你：到场处置后填写处置结果")
	}
	return actions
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
