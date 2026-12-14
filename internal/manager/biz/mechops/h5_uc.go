package mechops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
	if !sc.IsFieldScope() {
		// H5 只服务 F。非 F 的 scope 走到这里说明接线错了，直接拒，别让它
		// 用"没有隔离"的身份去读设备。
		//
		// 这是**身份**守卫而不是行级谓词（T-51 §4.7.1 A 类）：问的是"这个会话
		// 是不是现场会话"。混合角色（A 中心 S + B 中心 F）的人是 PC 用户，
		// 走 H5 就该被拒（设计 R-13，已知限制）。
		return nil, errs.ErrForbidden
	}
	if s.dep.Resources == nil {
		return nil, fmt.Errorf("%w: resource ledger is not wired", errs.ErrNotWiredYet)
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
