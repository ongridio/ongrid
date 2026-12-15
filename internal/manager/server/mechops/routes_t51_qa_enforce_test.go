package mechops

// ---------------------------------------------------------------------------
// T-51 独立验证（QA）：enforce 档的 HTTP 边界
//
// 为什么必须另开一组：本包既有的 HTTP 用例（routes_t51_forbidden_test.go 等）
// 的 IAM 替身 `routeIAM.MechopsRolesOf` **恒返回空 map**，而档位取的是进程默认
// （off）。于是它们实际量的是 allowLegacy + 单值回落 —— 对**行级**守卫是有效的
// 证据（行级与档位无关），但对**键级收口**是零证据：enforce 档的
// allowedByCentre 在那些用例里一次都没被执行过。
//
// 这一组用 t.Setenv 把档位钉在 enforce，并让 IAM 替身按端口契约返回每个中心的
// 真实 mechops 角色，于是：
//
//	平台 member（无任何 g 行）→ role_unresolved（P0-2.3 / P0-2.4 的靶心）
//	V（viewer）→ 五个导出端点本该全 403（P0-3.1）
//	跨中心    → 列表 200 空集 + 详情 403 out_of_center（P0-5.1 / P0-5.2 / D-3）
//	伪造参数  → dom / section_code 是筛选，不是授权（P0-5.3）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// --- 替身 -------------------------------------------------------------------

// qaEnforceIAM 按端口契约返回每个中心的角色（键是 "dom:<orgID>"）。
type qaEnforceIAM struct {
	biz.IAMDomainPort
	doms  []string
	roles map[string]string
}

func (f *qaEnforceIAM) DomainsOf(context.Context, uint64) ([]string, error) {
	return append([]string(nil), f.doms...), nil
}

// Allow 恒 false：enforce 档若还在问 casbin，会得到"什么都不许"，
// 于是任何"本该 200"的用例立刻变红 —— 这正是我们要的哨兵。
func (f *qaEnforceIAM) Allow(context.Context, uint64, string, string, string) (bool, error) {
	return false, nil
}

func (f *qaEnforceIAM) Domains() ([]string, error) { return nil, nil }

func (f *qaEnforceIAM) MechopsRolesOf(context.Context, uint64) (map[string]string, error) {
	out := make(map[string]string, len(f.roles))
	for dom, role := range f.roles {
		out[dom] = role
	}
	return out, nil
}

func (f *qaEnforceIAM) MechopsGrantsOf(_ context.Context, role string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, k := range mechopsperm.KeysOf(role) {
		out[k] = struct{}{}
	}
	return out, nil
}

// qaListOrderRepo 是工单列表的替身：它**真的按查询条件过滤**，否则
// "跨中心返回空集"与"伪造参数无效"两条断言都会假绿（恒返回全表就什么也证明不了）。
type qaListOrderRepo struct {
	biz.OrderRepo
	orders []*mechops.WorkOrder
	last   biz.ListOrdersQuery
}

func (f *qaListOrderRepo) ListOrders(_ context.Context, q biz.ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	f.last = q
	var out []*mechops.WorkOrder
	for _, o := range f.orders {
		if len(q.Domains) > 0 && !containsStr(q.Domains, o.Dom) {
			continue
		}
		if q.SectionCode != "" && o.SectionCode != q.SectionCode {
			continue
		}
		if q.AssigneeID > 0 && (o.AssigneeID == nil || *o.AssigneeID != q.AssigneeID) {
			continue
		}
		out = append(out, o)
	}
	return out, int64(len(out)), nil
}

func containsStr(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

type qaEnforceServer struct {
	router chi.Router
	audit  *auditRowRecorder
	orders *qaListOrderRepo
}

const (
	qaDomA = "dom:1"
	qaDomB = "dom:9"
)

// newQAEnforceServer 装配"真实中间件 + 真实路由 + 真实 biz 用例"，档位钉在 enforce。
//
// platformRole 是 JWT 里的平台角色（member / viewer / admin），mechopsRoles 是
// IAM 端口返回的 per-中心角色。两者**分开传**正是本组要证明的事：enforce 档的
// 判定只认后者。
func newQAEnforceServer(t *testing.T, platformRole string, doms []string, mechopsRoles map[string]string) *qaEnforceServer {
	t.Helper()
	t.Setenv(mechopsperm.EnvMode, string(mechopsperm.ModeEnforce))
	mechopsperm.ResetModeCache()
	t.Cleanup(mechopsperm.ResetModeCache)

	me := uint64(4242)
	other := uint64(9999)
	orders := &qaListOrderRepo{orders: []*mechops.WorkOrder{
		{ID: 601, OrderNo: "MO-601", Status: mechops.OrderProcessing, LevelCode: mechops.LevelP2,
			Dom: qaDomA, SectionCode: "SEC-1", AssigneeID: &me,
			ReviewJSON: "{}", ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}"},
		{ID: 603, OrderNo: "MO-603", Status: mechops.OrderProcessing, LevelCode: mechops.LevelP2,
			Dom: qaDomB, SectionCode: "SEC-9", AssigneeID: &other,
			ReviewJSON: "{}", ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}"},
	}}
	resourceRepo := &t51ResourceRepo{
		byID: map[uint64]*mechops.Resource{
			701: {ID: 701, ResourceCode: "CAM-701", Name: "摄像机", ResourceType: "camera", Dom: qaDomA},
		},
		visible: map[uint64]bool{701: true},
	}
	// 详情链要走 GetOrder：qaListOrderRepo 没有 GetOrder，用组合替身补上。
	domain := biz.New(biz.Options{
		Orders:  &qaDetailOrderRepo{qaListOrderRepo: orders},
		Resources: resourceRepo,
		Status:      &t51StatusRepo{},
		Technicians: &t51TechRepo{},
		Alerts:      &qaNoiseAlertRepo{},
		Labels:      &qaLabelRepo{},
	})
	iam := &qaEnforceIAM{doms: doms, roles: mechopsRoles}
	handler := New(svc.New(domain, iam))
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(qaTenant(platformRole))
	handler.Register(router)
	handler.RegisterH5(router)
	return &qaEnforceServer{router: router, audit: recorder, orders: orders}
}

// qaNoiseAlertRepo 让"告警质量板导出"这条探针在**守卫放行之后**能正常返回，
// 而不是靠 nil 端口 panic 来暴露"没有 403"。panic 也能说明守卫没拦，但它会
// 带走同一条用例里后面的探针，而且形状不像一条真实的 200 响应。
type qaNoiseAlertRepo struct {
	biz.AlertRepo
}

func (f *qaNoiseAlertRepo) NoiseRows(context.Context, time.Time, time.Time, []string) ([]biz.NoiseRow, error) {
	return nil, nil
}

// qaLabelRepo 是标注导出链的最小替身（返回空集 = 一份只有表头的 CSV）。
type qaLabelRepo struct {
	biz.LabelRepo
}

func (f *qaLabelRepo) ListLabelsForExport(context.Context, biz.LabelExportQuery) ([]biz.LabelExportRow, int64, error) {
	return nil, 0, nil
}

// qaDetailOrderRepo 只补 GetOrder + ListOrderEvents（详情链），列表仍走真实的过滤逻辑。
type qaDetailOrderRepo struct {
	*qaListOrderRepo
}

func (f *qaDetailOrderRepo) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	for _, o := range f.orders {
		if o.ID == id {
			return o, nil
		}
	}
	return nil, fmt.Errorf("%w: work order %d", errs.ErrNotFound, id)
}

func (f *qaDetailOrderRepo) ListOrderEvents(context.Context, uint64) ([]*mechops.WorkOrderEvent, error) {
	return nil, nil
}

func qaTenant(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "qa@example.test", Role: role,
			})
			next.ServeHTTP(w, r)
		})
	}
}

func (s *qaEnforceServer) do(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// oneDeniedWithCode 断言"恰好一条 denied 行，且原因码是 want"。
//
// 这是 P0-6.1 与 P0-6.3 的合并断言：一条不多（两个入口各写一条会在这里红）、
// 一条不少、码在闭集内且非空。
func (s *qaEnforceServer) oneDeniedWithCode(t *testing.T, want biz.DenyCode) {
	t.Helper()
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 恰好 1 条（body 之外的唯一证据）", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Status != "denied" {
		t.Fatalf("status = %q, want denied", row.Status)
	}
	if row.DenyCode == "" {
		t.Fatal("deny_code 为空：审计里留空串与「没有这一行」无法区分（P0-6.3）")
	}
	if !biz.IsDenyCode(row.DenyCode) {
		t.Fatalf("deny_code = %q 不在闭集 5 值内", row.DenyCode)
	}
	if want != "" && row.DenyCode != string(want) {
		t.Fatalf("deny_code = %q, want %q", row.DenyCode, want)
	}
}

// --- ① 平台 member 收口（P0-2.3 / P0-2.4） ---------------------------------

// TestQAPlatformMemberIsRoleUnresolvedInEnforce 是"整个收口"的靶心。
//
// 一个**只有平台 member**、没有任何 mechops_* g 行的用户，在 enforce 档必须拿到
// role_unresolved。如果它退化成"22 键"或"25 键"（即 operator 列），收口就白做了：
// 那是 T-51 存在的**唯一**理由（设计 §1.2 做法 C 的"是否解决 S/F 不可授予"一格）。
func TestQAPlatformMemberIsRoleUnresolvedInEnforce(t *testing.T) {
	// 注意：既不给 mechops 角色，也不给"未知键"这类旁路 —— 就用最普通的读接口。
	s := newQAEnforceServer(t, "member", []string{qaDomA}, nil)
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("平台 member GET /orders = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	s.oneDeniedWithCode(t, biz.DenyRoleUnresolved)
}

// TestQAPlatformMemberKeepsNothingAcrossTheWholeSurface 把上面那条从"一个端点"
// 扩到"45 键全量"：平台 member 在 enforce 档一个键都拿不到。
//
// 为什么值得单写：现网 member 靠通配拿 36 键，任何"漏收一个键"的实现都会在
// 单端点用例上看起来正常。全量断言把"漏"变成必红。
func TestQAPlatformMemberKeepsNothingAcrossTheWholeSurface(t *testing.T) {
	t.Setenv(mechopsperm.EnvMode, string(mechopsperm.ModeEnforce))
	mechopsperm.ResetModeCache()
	t.Cleanup(mechopsperm.ResetModeCache)

	iam := &qaEnforceIAM{doms: []string{qaDomA}}
	s := biz.New(biz.Options{IAM: iam})
	sc := biz.Scope{
		UserID: 4242, Role: "member", Domains: []string{qaDomA},
		RBACMode: string(mechopsperm.ModeEnforce),
	}
	got := 0
	for _, key := range mechopsperm.Keys {
		ok, code := s.AllowedReason(context.Background(), sc, key)
		if ok {
			t.Errorf("平台 member 在 enforce 档拿到了 %q —— 收口被绕过", key)
			got++
		}
		if code != biz.DenyRoleUnresolved {
			t.Errorf("%q 的原因码 = %q, want role_unresolved", key, code)
		}
	}
	if got != 0 {
		t.Fatalf("平台 member 拿到了 %d 个键，want 0", got)
	}
}

// --- ② V 的导出（P0-3.1） --------------------------------------------------

// TestQAViewerExportsAllForbidden 逐条打 5 个导出端点。
//
// PRD P0-3.1 的原话是「V 逐条请求 5 个导出端点 → 全部 403」，并显式点名
// 「现借 alerts:list 的两个导出端点需一并覆盖」。所以这里列的是 5 条，不是 3 条。
func TestQAViewerExportsAllForbidden(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{"设备台账导出", "/v1/mechops/resources/export"},
		{"可用性导出", "/v1/mechops/availability/export"},
		{"审计导出", "/v1/mechops/audit/export?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"},
		{"告警质量板导出", "/v1/mechops/alerts/quality-board/export?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"},
		{"告警标注导出", "/v1/mechops/alerts/labels/export?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newQAEnforceServer(t, "viewer", []string{qaDomA},
				map[string]string{qaDomA: biz.RoleViewer})
			rec := s.do(t, http.MethodGet, c.path)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s = %d, want 403（V 是只读，导出必须 403；body=%s）",
					c.path, rec.Code, rec.Body.String())
			}
			s.oneDeniedWithCode(t, biz.DenyNoKey)
		})
	}
}

// TestQAViewerReadStillWorks 是反方向的对照：只读用户读列表必须 200。
//
// 没有它，"V 什么都 403"这种把只读角色砍成零权限的实现也会让上面那组全绿。
func TestQAViewerReadStillWorks(t *testing.T) {
	s := newQAEnforceServer(t, "viewer", []string{qaDomA},
		map[string]string{qaDomA: biz.RoleViewer})
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders")
	if rec.Code != http.StatusOK {
		t.Fatalf("V GET /orders = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("放行的请求不该留 denied 行，rows = %d", len(s.audit.rows))
	}
}

// --- ③ 跨中心（P0-5.1 / P0-5.2 / D-3） -------------------------------------

// TestQACrossCentreListIsEmptyNotForbidden：列表跨中心必须 200 空集 + total=0。
//
// D-3 的裁决就是这个形状：列表 200 空集、详情 403 out_of_center。断言 total
// 而不只是 items，是因为"本页少几条"与"一条都没有"在分页下看起来很像。
func TestQACrossCentreListIsEmptyNotForbidden(t *testing.T) {
	// 只有 A 中心，且列表里 A 有一条自己的单：证明"过滤真的发生了"，
	// 而不是"这个用户本来就没数据"。
	s := newQAEnforceServer(t, "member", []string{qaDomA},
		map[string]string{qaDomA: biz.RoleOperator})

	rec := s.do(t, http.MethodGet, "/v1/mechops/orders")
	if rec.Code != http.StatusOK {
		t.Fatalf("同中心列表 = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var same struct {
		Items []map[string]any `json:"items"`
		Total int64            `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &same); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if same.Total != 1 || len(same.Items) != 1 {
		t.Fatalf("同中心列表 total=%d items=%d, want 1/1（前置条件不成立，后面那条就没有意义）",
			same.Total, len(same.Items))
	}

	// 伪造 dom / section_code：两者都**不是授权输入**（P0-5.3）。
	//
	// 断言的口径必须是"可见面不变"，不是"返回空集"：`dom` 参数**根本没有被读**
	// （handler 只取 status/level_code/fa_id/... ），所以它的正确表现是"结果与
	// 不传时逐条相同"；`section_code` 是合法的**筛选**参数，它的正确表现是
	// "在与 dom 谓词求交之后变少"。两种都只允许更窄，永不允许更宽。
	forged := []struct {
		path    string
		wantID  uint64 // 0 = 该查询本来就该是空集
		because string
	}{
		{"/v1/mechops/orders?dom=" + qaDomB, 601,
			"dom 不是授权输入：跨中心 id 的参数不得让 B 中心的单出现"},
		{"/v1/mechops/orders?dom=" + qaDomB + "&section_code=SEC-9", 0,
			"section_code 是筛选：B 中心的路段码与 dom:1 求交之后必须为空"},
		{"/v1/mechops/orders?section_code=SEC-9", 0,
			"section_code 是筛选：不得越出 dom 谓词"},
	}
	for _, c := range forged {
		rec := s.do(t, http.MethodGet, c.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d, want 200（列表跨中心不是 403）", c.path, rec.Code)
		}
		var body struct {
			Items []map[string]any `json:"items"`
			Total int64            `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, it := range body.Items {
			if id, _ := it["id"].(float64); uint64(id) == 603 {
				t.Fatalf("%s 返回了 B 中心的单 603 —— %s", c.path, c.because)
			}
		}
		var wantTotal int64
		if c.wantID != 0 {
			wantTotal = 1
		}
		if body.Total != wantTotal || int64(len(body.Items)) != wantTotal {
			t.Fatalf("%s 返回 total=%d items=%d, want %d/%d —— %s",
				c.path, body.Total, len(body.Items), wantTotal, wantTotal, c.because)
		}
	}
	// 跨中心的对象一个都不许出现在下推谓词里。
	for _, d := range s.orders.last.Domains {
		if d != qaDomA {
			t.Fatalf("下推的 Domains 里出现了 %q（只应包含 dom:1）", d)
		}
	}
}

// TestQACrossCentreDetailIsForbiddenWithOutOfCenter：详情跨中心 403 out_of_center。
func TestQACrossCentreDetailIsForbiddenWithOutOfCenter(t *testing.T) {
	s := newQAEnforceServer(t, "member", []string{qaDomA},
		map[string]string{qaDomA: biz.RoleOperator})
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/603")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨中心详情 = %d, want 403（body=%s）—— 不许退化成 404", rec.Code, rec.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", body.Code)
	}
	s.oneDeniedWithCode(t, biz.DenyOutOfCenter)
	row := s.audit.rows[0]
	if row.Center != qaDomB {
		t.Fatalf("审计 center = %q, want %q（跨中心留痕必须能数出被拒的是哪个中心）", row.Center, qaDomB)
	}
	if row.ResourceID != "603" {
		t.Fatalf("审计 resource_id = %q, want 603", row.ResourceID)
	}
}

// --- ④ 反向：不留 denied 行 ------------------------------------------------

// TestQA200And404LeaveNoDeniedRow：成功与"不存在"都不许写 denied 行。
//
// 只测"越界有痕"很容易写出一个"所有请求都留一条 denied"的实现；反向断言是
// 唯一能发现它的方式（P0-6.1 的"成功请求不写拒绝行"）。
func TestQA200And404LeaveNoDeniedRow(t *testing.T) {
	s := newQAEnforceServer(t, "member", []string{qaDomA},
		map[string]string{qaDomA: biz.RoleOperator})

	if rec := s.do(t, http.MethodGet, "/v1/mechops/orders"); rec.Code != http.StatusOK {
		t.Fatalf("列表 = %d, want 200", rec.Code)
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("200 之后出现了 %d 条审计行", len(s.audit.rows))
	}
	// 404：同中心但不存在的 id。
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/999999")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的单 = %d, want 404（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("404 之后出现了 %d 条审计行，want 0", len(s.audit.rows))
	}
}

// TestQADenyCodesCoverTheWholeClosedSet 逐值核对闭集本身（P0-6.3）。
func TestQADenyCodesCoverTheWholeClosedSet(t *testing.T) {
	want := map[string]bool{
		"no_key": true, "out_of_center": true, "out_of_assignee": true,
		"out_of_scan_scope": true, "role_unresolved": true,
	}
	if len(biz.DenyCodes) != 5 {
		t.Fatalf("DenyCodes = %d 个，want 恰好 5", len(biz.DenyCodes))
	}
	for _, c := range biz.DenyCodes {
		if !want[string(c)] {
			t.Fatalf("闭集里出现了计划外的值 %q", c)
		}
		delete(want, string(c))
	}
	if len(want) != 0 {
		t.Fatalf("闭集缺值：%v", want)
	}
	for _, raw := range []string{"", "denied", "no-key", "ROLE_UNRESOLVED"} {
		if biz.IsDenyCode(raw) {
			t.Fatalf("IsDenyCode(%q) = true，闭集被放宽了", raw)
		}
	}
	if got := biz.DenyCodeOrFallback(""); got != biz.DenyRoleUnresolved {
		t.Fatalf("空码兜底 = %q, want role_unresolved", got)
	}
}

// TestQAUnknownKeyIsRefusedWithoutTouchingTheStore：闭集外的键一律拒且不查后端。
func TestQAUnknownKeyIsRefusedWithoutTouchingTheStore(t *testing.T) {
	iam := &qaEnforceIAM{doms: []string{qaDomA}, roles: map[string]string{qaDomA: biz.RoleAdmin}}
	s := biz.New(biz.Options{IAM: iam})
	sc := biz.Scope{UserID: 4242, Domains: []string{qaDomA}, MechopsRoles: map[string]string{qaDomA: biz.RoleAdmin},
		RBACMode: string(mechopsperm.ModeEnforce)}
	ok, code := s.AllowedReason(context.Background(), sc, "mechops:not-a-key:list")
	if ok || code != biz.DenyNoKey {
		t.Fatalf("未知键 = (%v,%q), want (false,no_key)", ok, code)
	}
}


// TestQAViewerPrintIsForbidden 覆盖 P0-3.3：打印复用 resources:write，V 没有它。
func TestQAViewerPrintIsForbidden(t *testing.T) {
	s := newQAEnforceServer(t, "viewer", []string{qaDomA},
		map[string]string{qaDomA: biz.RoleViewer})
	rec := s.do(t, http.MethodPost, "/v1/mechops/resources/701/qrcode-print")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("V 打印 = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	s.oneDeniedWithCode(t, biz.DenyNoKey)
}

// TestQAViewerPermissionView 是 P0-3.2 的**可验一半**：绩效端点本期不存在
// （PendingEndpoints 登记给 T-49），所以"直接请求绩效端点 403"无从测起；
// 能测也必须测的是 /permissions/me 的 objs 不含 performance:list 与三个导出键。
func TestQAViewerPermissionView(t *testing.T) {
	s := newQAEnforceServer(t, "viewer", []string{qaDomA},
		map[string]string{qaDomA: biz.RoleViewer})
	rec := s.do(t, http.MethodGet, "/v1/mechops/permissions/me")
	if rec.Code != http.StatusOK {
		t.Fatalf("/permissions/me = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var view struct {
		Doms  []string          `json:"doms"`
		Objs  []string          `json:"objs"`
		Role  string            `json:"role"`
		Roles map[string]string `json:"roles"`
		Menu  []struct {
			ObjAct string `json:"obj_act"`
		} `json:"menu"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	denied := []string{
		"mechops:resources:export", "mechops:status:export",
		"mechops:audit:export", "mechops:performance:list",
	}
	have := map[string]bool{}
	for _, k := range view.Objs {
		have[k] = true
	}
	for _, k := range denied {
		if have[k] {
			t.Fatalf("V 的 objs 里出现了 %q（P0-3.1/P0-3.2 的唯一载体就是这几个键不在 V 列）", k)
		}
	}
	if len(view.Objs) != 15 {
		t.Fatalf("V 的 objs = %d 键，want 15（矩阵 V 列）", len(view.Objs))
	}
	if view.Role != biz.RoleViewer {
		t.Fatalf("role = %q, want %q", view.Role, biz.RoleViewer)
	}
	if view.Roles[qaDomA] != biz.RoleViewer {
		t.Fatalf("roles = %v, want {dom:1: mechops_viewer}", view.Roles)
	}
	// D-2：无端点键永不进 menu（否则侧栏出现死入口）。
	for _, item := range view.Menu {
		if _, pending := mechopsperm.PendingEndpoints[item.ObjAct]; pending {
			t.Fatalf("菜单项 %q 挂在无端点键 %q 上", item.ObjAct, item.ObjAct)
		}
	}
}

// TestQAExportRolesCanStillExport 是 Round-2 的反向闸门：修 F2 时只许关掉 V，
// 不许把导出功能整个关掉。
//
// Round-1 我证明过"V 拿不到"，但那只证明了一件事的一半 —— 如果实现把两条导出
// 重挂到一个谁都拿不到的键上，"V 403" 同样成立，而业务上的导出能力却没了。
// 所以这条同时钉住：D（本来的导出主力）与 S 在**同一份代码**上仍然 200。
func TestQAExportRolesCanStillExport(t *testing.T) {
	cases := []struct {
		role string
		path string
	}{
		{biz.RoleOperator, "/v1/mechops/alerts/quality-board/export?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"},
		{biz.RoleOperator, "/v1/mechops/alerts/labels/export?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"},
		{biz.RoleSection, "/v1/mechops/alerts/quality-board/export?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"},
		{biz.RoleSection, "/v1/mechops/alerts/labels/export?from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"},
	}
	for _, c := range cases {
		s := newQAEnforceServer(t, "user", []string{qaDomA}, map[string]string{qaDomA: c.role})
		rec := s.do(t, http.MethodGet, c.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 请求 %s = %d, want 200（body=%s）—— 只许关掉 V，不许关掉导出本身",
				c.role, c.path, rec.Code, rec.Body.String())
		}
		// 导出**会**留一条 success 行的（T-20：导出是"用户可见的一次性取数"），
		// 所以这里只能断言"没有 denied 行"，不能断言 rows 为空。
		for _, row := range s.audit.rows {
			if row.Status == "denied" {
				t.Fatalf("%s 导出成功了却留了一条 denied 行：%+v", c.role, row)
			}
		}
	}
}

// TestQAFieldNeverHoldsAnExportKey：F 是现场端，它不该有任何导出键（新增
// alerts:export 之后这条要一起成立，否则 F 会从告警面把数据带走）。
func TestQAFieldNeverHoldsAnExportKey(t *testing.T) {
	got := map[string]bool{}
	for _, k := range mechopsperm.KeysOf(biz.RoleField) {
		got[k] = true
	}
	for _, k := range []string{
		"mechops:alerts:export", "mechops:resources:export",
		"mechops:status:export", "mechops:audit:export", "mechops:performance:list",
	} {
		if got[k] {
			t.Fatalf("F 持有 %q —— 现场端不该有导出/绩效键", k)
		}
	}
	// 矩阵本身：alerts:export 只给 A/D/S。
	for _, role := range []string{biz.RoleAdmin, biz.RoleOperator, biz.RoleSection} {
		found := false
		for _, k := range mechopsperm.KeysOf(role) {
			if k == "mechops:alerts:export" {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s 没有 mechops:alerts:export —— 导出能力被关死了", role)
		}
	}
	// PRD-001 §2.4 之后的口径：键面 45 不动，其中 **43 个键**各有一条路由在守，
	// 另外 2 个是记账的欠账（symptoms:write 待 T-26 后续、orders:action 的端点
	// 已按 §2.3.2 下线属 FR-404 二期）。原文那半句"44 + alerts:export"是 T-51
	// 时代的算法（在 alerts:export 之前是 44 键），现在要按"43 + 2 欠账"读。
	if mechopsperm.KeyCount != 45 {
		t.Fatalf("KeyCount = %d, want 45（键面冻结：45 = 43 有路由 + 2 欠账）", mechopsperm.KeyCount)
	}
	if got := mechopsperm.KeyCount - len(mechopsperm.PendingEndpoints); got != 43 {
		t.Fatalf("有路由的键 = %d, want 43（45 − 2 欠账）", got)
	}
	if len(mechopsperm.ExpectedPolicies()) != 130 {
		t.Fatalf("p 行 = %d, want 130（45+27+30+15+13，PRD-001 §2.4）", len(mechopsperm.ExpectedPolicies()))
	}
}
