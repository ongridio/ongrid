package mechops

// ---------------------------------------------------------------------------
// T51-13：一次 403 恰好一条留痕 + 8 字段 + deny_code 闭集
//
// 这一组断言在 **HTTP 边界**上跑（真实中间件链 + 真实路由守卫 + 真实 biz 用例），
// 因为"恰好一条"这句话只有在"两个入口都真实存在"的链上才有意义：
//
//	键级入口 —— guard 里的 h.denied，写完就 return，handler 一次都不进；
//	行级入口 —— handler 里 writeErr 的 403 分支。
//
// 结构保证来自 auditctx 的**请求级单槽**：两个入口写的是同一个槽，中间件在请求
// 末尾 Emit 一次。所以"多写"只会覆盖，不会多行；"少写"（两个都不写）则由
// "每次 403 必须留下闭集内的 deny_code"这条逐字段断言兜住。
//
// 三个不许退化的契约（PRD P0-4 的原话）：
//
//	403 不许退化成 404 或 200 空列表；
//	deny_code 必须能区分 out_of_assignee / out_of_scan_scope / out_of_center；
//	响应体里 code 仍是 mechops.forbidden（细分只走审计列，前端不必写 5 个分支）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// --- 替身 -------------------------------------------------------------------

// t51OrderRepo 只实现详情链用到的方法（ListOrderEvents 返回空链即可，
// 事件流与详情是同一个响应、同一条授权）。
type t51OrderRepo struct {
	biz.OrderRepo
	orders map[uint64]*mechops.WorkOrder
}

func (f *t51OrderRepo) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
}

func (f *t51OrderRepo) ListOrderEvents(_ context.Context, _ uint64) ([]*mechops.WorkOrderEvent, error) {
	return nil, nil
}

// t51ResourceRepo 是设备详情链的替身，**实现 T51-10 的单行可见性判定**。
//
// visible 显式给：这一组断言要证明的是"判据被调用并且能拒"，所以替身必须是
// 可控的真实现（恒 true 的空实现会让"未扫过 → 403"这条假绿）。
type t51ResourceRepo struct {
	biz.ResourceRepo
	byID    map[uint64]*mechops.Resource
	visible map[uint64]bool
	calls   int
}

func (f *t51ResourceRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.byID[id]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

func (f *t51ResourceRepo) FieldVisibleResourceID(_ context.Context, id uint64, userID string, doms []string) (bool, error) {
	f.calls++
	if userID == "" {
		return false, nil
	}
	// doms 是 T-51 P1-4 的中心维度（nil = 不限）。替身按同一语义实现，
	// 但本文件的夹具都是"同中心"的设备，所以只记下它有没有被传进来。
	if doms != nil && len(doms) == 0 {
		return false, nil
	}
	return f.visible[id], nil
}

// t51StatusRepo：详情里的状态段取不到就留空（biz 已容错），所以只需非 nil。
type t51StatusRepo struct{ biz.StatusRepo }

func (f *t51StatusRepo) GetCurrent(_ context.Context, _ uint64) (*mechops.StatusCurrent, error) {
	return nil, fmt.Errorf("%w: status", errs.ErrNotFound)
}

// t51TechRepo 只为让"候选"这条路径走到行级判据：`DispatchCandidates` 的第一件事
// 是 requireTechnicians（装配断言），端口为 nil 会在**行级判据之前**返回 501。
//
// 这个是刻意的最小实现：本组断言要证明的是"候选读面被行级挡住"，不是候选算法。
type t51TechRepo struct{ biz.TechnicianRepo }

func (f *t51TechRepo) ListDispatchCandidates(context.Context, biz.DispatchCandidateQuery) ([]biz.TechnicianRow, int64, error) {
	return nil, 0, nil
}

func (f *t51TechRepo) InFlightCounts(context.Context, []uint64) (map[uint64]int, error) {
	return map[uint64]int{}, nil
}

// --- 装配 -------------------------------------------------------------------

const (
	t51OwnUserID       = uint64(4242)
	t51OtherUserID     = uint64(9999)
	t51OrderOwn        = uint64(601)
	t51OrderOther      = uint64(602)
	t51OrderCrossDom   = uint64(603)
	t51ResourceVisible = uint64(701)
	t51ResourceHidden  = uint64(702)
)

type t51Server struct {
	router   chi.Router
	audit    *auditRowRecorder
	resource *t51ResourceRepo
}

// newT51Server 装配"真实中间件 + 真实路由 + 受控仓储"。
//
// role 是**平台**角色字符串；行级用例传 "mechops_field"（与 H5 token 写进
// JWT 的值一致）—— 这样 off 档的单值回落把整个会话判成 F，正是生产 H5 的形态。
func newT51Server(t *testing.T, role string) *t51Server {
	t.Helper()
	assignedToOther := t51OtherUserID
	assignedToMe := t51OwnUserID
	orders := &t51OrderRepo{orders: map[uint64]*mechops.WorkOrder{
		t51OrderOwn: {
			ID: t51OrderOwn, OrderNo: "MO-601", Title: "我名下的单", LevelCode: mechops.LevelP2,
			Status: mechops.OrderProcessing, Dom: "dom:1", SectionCode: "SEC-1",
			AssigneeID: &assignedToMe, ReviewJSON: "{}", ResourceIDsJSON: "[]",
			ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
		},
		t51OrderOther: {
			ID: t51OrderOther, OrderNo: "MO-602", Title: "别人的单", LevelCode: mechops.LevelP2,
			Status: mechops.OrderProcessing, Dom: "dom:1", SectionCode: "SEC-1",
			AssigneeID: &assignedToOther, ReviewJSON: "{}", ResourceIDsJSON: "[]",
			ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
		},
		t51OrderCrossDom: {
			ID: t51OrderCrossDom, OrderNo: "MO-603", Title: "别的中心的单", LevelCode: mechops.LevelP2,
			Status: mechops.OrderProcessing, Dom: "dom:9", SectionCode: "SEC-9",
			AssigneeID: &assignedToOther, ReviewJSON: "{}", ResourceIDsJSON: "[]",
			ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
		},
	}}
	resources := &t51ResourceRepo{
		byID: map[uint64]*mechops.Resource{
			t51ResourceVisible: {ID: t51ResourceVisible, ResourceCode: "CAM-701", Name: "扫过的摄像机", ResourceType: "camera", Dom: "dom:1"},
			t51ResourceHidden:  {ID: t51ResourceHidden, ResourceCode: "CAM-702", Name: "没扫过的摄像机", ResourceType: "camera", Dom: "dom:1"},
		},
		visible: map[uint64]bool{t51ResourceVisible: true, t51ResourceHidden: false},
	}
	domain := biz.New(biz.Options{
		Orders: orders, Resources: resources, Status: &t51StatusRepo{},
		Technicians: &t51TechRepo{},
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	handler.RegisterH5(router)
	return &t51Server{router: router, audit: recorder, resource: resources}
}

func (s *t51Server) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// oneDeniedRow asserts "exactly one row, and it is a denied row".
func (s *t51Server) oneDeniedRow(t *testing.T) auditmodel.Log {
	t.Helper()
	if len(s.audit.rows) != 1 {
		t.Fatalf("audit rows = %d, want 恰好 1 条（0 = 漏记，>1 = 两个入口各写了一条）", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Status != auditmodel.StatusDenied {
		t.Fatalf("audit status = %q, want denied", row.Status)
	}
	return row
}

// assertForbiddenContract 断言"响应契约零变化"：403 + code=mechops.forbidden。
func assertForbiddenContract(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）—— PRD P0-4：越界不许退化成 404 或 200 空列表",
			rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden（细分只走 deny_code 列）", body.Code)
	}
}

// payloadOf 解出 payload_json（审计行里的自由字段）。
func payloadOf(t *testing.T, row auditmodel.Log) map[string]any {
	t.Helper()
	if strings.TrimSpace(row.PayloadJSON) == "" {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(row.PayloadJSON), &out); err != nil {
		t.Fatalf("payload_json 解不出：%v（raw=%s）", err, row.PayloadJSON)
	}
	return out
}

// --- ① 键级：V 写台账 -------------------------------------------------------

// TestKeyLevel403WritesExactlyOneRow。
//
// 8 字段逐个断言，其中两项**允许为空**且必须显式说明为什么：
//
//	center      —— 键级拒绝没有对象，所以没有中心（PRD 允许的唯一空值）；
//	payload.action（业务动作）—— 键级拒绝没有"业务动作"，它就是"这个键你没有"。
func TestKeyLevel403WritesExactlyOneRow(t *testing.T) {
	s := newT51Server(t, "viewer")
	rec := s.do(t, http.MethodPost, "/v1/mechops/resources", `{}`)
	assertForbiddenContract(t, rec)

	row := s.oneDeniedRow(t)
	if row.Action != "mechops:resources:write" {
		t.Fatalf("action = %q, want mechops:resources:write（键级留痕的 action 就是 obj_act）", row.Action)
	}
	if row.ResourceType != auditmodel.ResourceMechops {
		t.Fatalf("resource_type = %q, want %q（键级拒绝没有具体对象）", row.ResourceType, auditmodel.ResourceMechops)
	}
	if row.ResourceID != "" {
		t.Fatalf("resource_id = %q, want 空串（没有对象可指）", row.ResourceID)
	}
	if row.Center != "" {
		t.Fatalf("center = %q, want 空串（键级拒绝没有中心，这是唯一允许为空的字段之一）", row.Center)
	}
	if row.DenyCode != string(biz.DenyNoKey) {
		t.Fatalf("deny_code = %q, want %q（viewer 有角色、只是没这个键）", row.DenyCode, biz.DenyNoKey)
	}
	if row.UserID == nil || *row.UserID != t51OwnUserID {
		t.Fatalf("user_id = %v, want %d（actor 由中间件从租户槽填）", row.UserID, t51OwnUserID)
	}
	payload := payloadOf(t, row)
	if payload["path"] != "/v1/mechops/resources" || payload["method"] != http.MethodPost {
		t.Fatalf("payload = %v, want path+method（8 字段里的路径与方法）", payload)
	}
	if _, ok := payload["action"]; ok {
		t.Fatalf("键级拒绝不该有业务动作，payload.action = %v", payload["action"])
	}
}

// TestKeyLevelDenialNeverReachesTheHandler 守"return 后不进 handler"。
//
// 手法：拿一个**一定会在 handler 里 400** 的请求体去打一个守卫会拒的端点。
// 如果 handler 跑过，状态码会是 400（甚至 409），而不是 403。
func TestKeyLevelDenialNeverReachesTheHandler(t *testing.T) {
	s := newT51Server(t, "viewer")
	// part-issues 的 handler 第一件事是 normalizeIssueInput，空 items 必 400。
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/"+strconv.FormatUint(t51OrderOwn, 10)+"/part-issues", `{}`)
	assertForbiddenContract(t, rec)
	row := s.oneDeniedRow(t)
	if row.Action != "mechops:orders:write" {
		t.Fatalf("action = %q, want mechops:orders:write", row.Action)
	}
	if _, ok := payloadOf(t, row)["action"]; ok {
		t.Fatal("handler 跑过了：payload 里有业务动作，而键级拒绝应该在 guard 就返回")
	}
}

// --- ② 行级：工单 -----------------------------------------------------------

// TestOrderRowLevelDeniesAsOutOfAssignee 覆盖详情 / 成本 / 候选三条读面。
//
// 三条都必须是 out_of_assignee，但业务动作各不相同 —— 这正是 payload.action
// 存在的理由（"他在翻别人的成本"与"他在翻别人的单"要能分开数）。
func TestOrderRowLevelDeniesAsOutOfAssignee(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		business string
	}{
		{"详情", "/v1/mechops/orders/" + strconv.FormatUint(t51OrderOther, 10), biz.ActionOrderDetailRead},
		{"成本", "/v1/mechops/orders/" + strconv.FormatUint(t51OrderOther, 10) + "/cost", biz.ActionOrderCostRead},
		{"候选", "/v1/mechops/orders/" + strconv.FormatUint(t51OrderOther, 10) + "/assign-candidates", biz.ActionOrderCandidatesRead},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newT51Server(t, "mechops_field")
			rec := s.do(t, http.MethodGet, c.path, "")
			assertForbiddenContract(t, rec)

			row := s.oneDeniedRow(t)
			if row.DenyCode != string(biz.DenyOutOfAssignee) {
				t.Fatalf("deny_code = %q, want %q", row.DenyCode, biz.DenyOutOfAssignee)
			}
			if row.Center != "dom:1" {
				t.Fatalf("center = %q, want dom:1（行级拒绝必须带中心）", row.Center)
			}
			if row.ResourceType != biz.TargetWorkOrder {
				t.Fatalf("resource_type = %q, want %q", row.ResourceType, biz.TargetWorkOrder)
			}
			if row.ResourceID != strconv.FormatUint(t51OrderOther, 10) {
				t.Fatalf("resource_id = %q, want %d", row.ResourceID, t51OrderOther)
			}
			if got := payloadOf(t, row)["action"]; got != c.business {
				t.Fatalf("payload.action = %v, want %q", got, c.business)
			}
			// action 列保持键名语义（obj_act），不被业务动作顶掉。
			if row.Action != "mechops:orders:list" {
				t.Fatalf("action = %q, want mechops:orders:list（obj_act 与业务动作分属两列）", row.Action)
			}
		})
	}
}

// TestOwnOrderStaysOpenAndWritesNoDeniedRow：自己的单 200，且**不留 denied 行**。
//
// 反向断言很重要：只测"越界 403"很容易写出一个"所有人都 403"的实现。
func TestOwnOrderStaysOpenAndWritesNoDeniedRow(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/"+strconv.FormatUint(t51OrderOwn, 10), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("自己的单 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("放行的请求不该留 denied 行，rows = %d", len(s.audit.rows))
	}
}

// --- ②b 行级：工单的**写面**（T51-20） -------------------------------------

// TestOrderWriteSurfaceDeniesAsOutOfAssignee 是 T51-20 的 HTTP 一半。
//
// 两条写面（成本补录 / 代派）在 T-51 之前只有 requireDomain：F 持有
// `mechops:orders:write`（roles.go 的 F 列），于是他能给同中心**任何人**的
// 工单改成本、改派单。读面守住了、写面漏了 —— 这是 T-51 第二批的真实缺口。
//
// 两条探针的设计要点（否则测不出东西）：
//
//	成本 —— 用「别人名下的单」+ 合法的 patch 体。若只是键级/中心级拦截，
//	        这里会变成 501（settings 没装配）或 200，而不是 403。
//	代派 —— 收单人**故意填自己**。这样"F 只能派给自己"那条规则必然放行，
//	        唯一能拒的就是行级守卫；如果哪天有人把行级守卫删了，这条会以
//	        「200 / 409」变红，而不是被另一条规则掩盖成 403。
func TestOrderWriteSurfaceDeniesAsOutOfAssignee(t *testing.T) {
	cases := []struct {
		name     string
		method   string
		path     string
		body     string
		business string
	}{
		{
			"成本补录",
			http.MethodPatch,
			"/v1/mechops/orders/" + strconv.FormatUint(t51OrderOther, 10) + "/cost",
			`{"labor_minutes":90}`,
			biz.ActionOrderCostWrite,
		},
		{
			"代派（派给自己也算抢单）",
			http.MethodPost,
			"/v1/mechops/orders/" + strconv.FormatUint(t51OrderOther, 10) + "/assign",
			`{"user_id":` + strconv.FormatUint(t51OwnUserID, 10) + `}`,
			biz.ActionOrderAssign,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newT51Server(t, "mechops_field")
			rec := s.do(t, c.method, c.path, c.body)
			assertForbiddenContract(t, rec)

			row := s.oneDeniedRow(t)
			if row.DenyCode != string(biz.DenyOutOfAssignee) {
				t.Fatalf("deny_code = %q, want %q（写面越界与读面同码：都是「碰了别人的单」）",
					row.DenyCode, biz.DenyOutOfAssignee)
			}
			if row.Center != "dom:1" {
				t.Fatalf("center = %q, want dom:1", row.Center)
			}
			if row.ResourceType != biz.TargetWorkOrder ||
				row.ResourceID != strconv.FormatUint(t51OrderOther, 10) {
				t.Fatalf("target = %s/%s, want %s/%d",
					row.ResourceType, row.ResourceID, biz.TargetWorkOrder, t51OrderOther)
			}
			if got := payloadOf(t, row)["action"]; got != c.business {
				t.Fatalf("payload.action = %v, want %q（写面的业务动作必须与读面分开）", got, c.business)
			}
			// obj_act 列仍是键名：写面两条都挂在 orders:write 上。
			if row.Action != "mechops:orders:write" {
				t.Fatalf("action = %q, want mechops:orders:write", row.Action)
			}
		})
	}
}

// TestOwnOrderWriteSurfaceStaysOpen 反向断言：行级守卫不许把"我名下的单"锁死
// （F 自领后补录工时、改派给自己都是日常动作）。
//
// 断言方式与 TestFieldCrewKeepsExecution 一致：只要**不是 403 且不留 denied 行**，
// 就说明守卫放行了。成本这条会走到 settings 未装配的 501 —— 那是与权限无关的
// 装配结果，正好证明请求已经越过守卫。
func TestOwnOrderWriteSurfaceStaysOpen(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	rec := s.do(t, http.MethodPatch,
		"/v1/mechops/orders/"+strconv.FormatUint(t51OrderOwn, 10)+"/cost", `{"labor_minutes":90}`)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("F 补录自己名下工单的成本被 403 拦了：行级守卫收错了范围（body=%s）", rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("放行的请求不该留 denied 行，rows = %d", len(s.audit.rows))
	}
}



func TestResourceRowLevelDeniesAsOutOfScanScope(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	rec := s.do(t, http.MethodGet, "/v1/mechops/resources/"+strconv.FormatUint(t51ResourceHidden, 10), "")
	assertForbiddenContract(t, rec)

	row := s.oneDeniedRow(t)
	if row.DenyCode != string(biz.DenyOutOfScanScope) {
		t.Fatalf("deny_code = %q, want %q（设备越界必须是这个码，不能与工单越界混用一个）",
			row.DenyCode, biz.DenyOutOfScanScope)
	}
	if row.ResourceType != biz.TargetResource || row.ResourceID != strconv.FormatUint(t51ResourceHidden, 10) {
		t.Fatalf("target = %s/%s, want %s/%d", row.ResourceType, row.ResourceID, biz.TargetResource, t51ResourceHidden)
	}
	if row.Center != "dom:1" {
		t.Fatalf("center = %q, want dom:1", row.Center)
	}
	if got := payloadOf(t, row)["action"]; got != biz.ActionResourceDetailRead {
		t.Fatalf("payload.action = %v, want %q", got, biz.ActionResourceDetailRead)
	}
	// 单行判定真的被调用了（而不是被某个短路放过）。
	if s.resource.calls == 0 {
		t.Fatal("FieldVisibleResourceID 一次都没被调用：行级判据没接上")
	}
}

func TestResourceVisibleStaysOpenAndWritesNoDeniedRow(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	rec := s.do(t, http.MethodGet, "/v1/mechops/resources/"+strconv.FormatUint(t51ResourceVisible, 10), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("扫过的设备 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("放行的请求不该留 denied 行，rows = %d", len(s.audit.rows))
	}
}

// --- ④ 跨中心 ---------------------------------------------------------------

// TestCrossCenter403UsesOutOfCenter：中心级与行级必须能分开。
//
// dom:9 的单对只持 dom:1 的人是**跨中心**（out_of_center），不是 out_of_assignee。
// 两者处置完全不同：前者是派单缺陷（找调度），后者是现场越界（找班组长）。
func TestCrossCenter403UsesOutOfCenter(t *testing.T) {
	s := newT51Server(t, "viewer")
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/"+strconv.FormatUint(t51OrderCrossDom, 10), "")
	assertForbiddenContract(t, rec)

	row := s.oneDeniedRow(t)
	if row.DenyCode != string(biz.DenyOutOfCenter) {
		t.Fatalf("deny_code = %q, want %q", row.DenyCode, biz.DenyOutOfCenter)
	}
	if row.Center != "dom:9" {
		t.Fatalf("center = %q, want dom:9（被拒对象所属中心，不是我的中心）", row.Center)
	}
	if row.ResourceType != biz.TargetWorkOrder || row.ResourceID != strconv.FormatUint(t51OrderCrossDom, 10) {
		t.Fatalf("target = %s/%s, want %s/%d", row.ResourceType, row.ResourceID, biz.TargetWorkOrder, t51OrderCrossDom)
	}
}

// --- ⑥ 键面重挂的两条方向性断言 ---------------------------------------------

// TestFieldCrewCannotWriteInspectionPlans 是 T51-07 / P0-1.2 的后端一半。
//
// 重挂之前 `inspection:write` 同时管"执行"与"编计划"，而 F 持有 write —— 于是
// 现场技师能改巡检范围。重挂之后编计划归 `inspection:plan`（A/S 持有），
// 执行仍归 `inspection:write`（F 持有）。两条方向都必须断言：
// 只测"F 编计划 403"很容易顺手把"F 执行"也一起锁死（那会让现场端全黑）。
func TestFieldCrewCannotWriteInspectionPlans(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	rec := s.do(t, http.MethodPost, "/v1/mechops/inspection/plans", `{}`)
	assertForbiddenContract(t, rec)
	row := s.oneDeniedRow(t)
	if row.DenyCode != string(biz.DenyNoKey) {
		t.Fatalf("deny_code = %q, want %q（F 有角色、矩阵里没有 plan 键）", row.DenyCode, biz.DenyNoKey)
	}
	if row.Action != "mechops:inspection:plan" {
		t.Fatalf("action = %q, want mechops:inspection:plan（重挂后的自有键）", row.Action)
	}
}

// TestFieldCrewKeepsExecution 是上面那条的反方向：执行不许被一起锁死。
//
// 断言方式：守卫必须**放行**（于是请求进到 handler，拿到与权限无关的错/成功）。
// 用一个必然不是 403 的结果来表达"键面没被收错"。
func TestFieldCrewKeepsExecution(t *testing.T) {
	s := newT51Server(t, "mechops_field")
	rec := s.do(t, http.MethodPost, "/v1/mechops/inspection/runs", `{"plan_id":1}`)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("F 执行巡检被 403 拦住了：inspection:write 必须留给现场端（body=%s）", rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("放行的请求不该留 denied 行，rows = %d", len(s.audit.rows))
	}
}

// TestSpareReadsOpenForEveryRole 守重挂的另一个方向：18 条备件读换成 spare:list
// 之后不能把任何内置角色锁在门外（五角色都持该键）。
func TestSpareReadsOpenForEveryRole(t *testing.T) {
	for _, role := range []string{"mechops_admin", "mechops_operator", "mechops_section", "mechops_viewer", "mechops_field"} {
		s := newT51Server(t, role)
		rec := s.do(t, http.MethodGet, "/v1/mechops/spare-parts", "")
		if rec.Code == http.StatusForbidden {
			t.Fatalf("%s 读备件列表被 403 拦住了：spare:list 五个角色都持有，重挂不该收窄读面（body=%s）",
				role, rec.Body.String())
		}
	}
}

// --- ⑦ 闭集 + 单槽 ----------------------------------------------------------

// TestEveryDenyCodeIsInTheClosedSet 扫一遍上面所有 403 的导出集。
func TestEveryDenyCodeIsInTheClosedSet(t *testing.T) {
	probes := []struct{ role, method, path, body string }{
		{"viewer", http.MethodPost, "/v1/mechops/resources", `{}`},
		{"viewer", http.MethodPost, "/v1/mechops/orders/" + strconv.FormatUint(t51OrderOwn, 10) + "/part-issues", `{}`},
		{"mechops_field", http.MethodGet, "/v1/mechops/orders/" + strconv.FormatUint(t51OrderOther, 10), ""},
		{"mechops_field", http.MethodGet, "/v1/mechops/orders/" + strconv.FormatUint(t51OrderOther, 10) + "/cost", ""},
		{"mechops_field", http.MethodGet, "/v1/mechops/resources/" + strconv.FormatUint(t51ResourceHidden, 10), ""},
		{"viewer", http.MethodGet, "/v1/mechops/orders/" + strconv.FormatUint(t51OrderCrossDom, 10), ""},
		{"mechops_field", http.MethodPost, "/v1/mechops/orders/" + strconv.FormatUint(t51OrderOther, 10) + "/part-issues",
			`{"items":[{"spare_part_id":7,"location_id":3,"qty":1}]}`},
		// H5 领件（同一个 biz 用例的第二条路由）：现场端在别人的单上领件
		// 同样必须是 out_of_assignee，而不是 device/route 级的 403。
		{"mechops_field", http.MethodPost, "/v1/mechops/h5/orders/" + strconv.FormatUint(t51OrderOther, 10) + "/part-issues",
			`{"items":[{"spare_part_id":7,"location_id":3,"qty":1}]}`},
	}
	seen := map[string]bool{}
	for _, p := range probes {
		s := newT51Server(t, p.role)
		rec := s.do(t, p.method, p.path, p.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s（%s）status = %d, want 403（body=%s）", p.method, p.path, p.role, rec.Code, rec.Body.String())
		}
		row := s.oneDeniedRow(t)
		if row.DenyCode == "" {
			t.Fatalf("%s %s：deny_code 为空（P0-6.3 禁止空原因码）", p.method, p.path)
		}
		if !biz.IsDenyCode(row.DenyCode) {
			t.Fatalf("%s %s：deny_code = %q 不在闭集 %v 里", p.method, p.path, row.DenyCode, biz.DenyCodes)
		}
		seen[row.DenyCode] = true
	}
	// 三类越界都必须真的能出现，否则"能区分"是空话。
	for _, want := range []biz.DenyCode{biz.DenyNoKey, biz.DenyOutOfAssignee, biz.DenyOutOfScanScope, biz.DenyOutOfCenter} {
		if !seen[string(want)] {
			t.Errorf("这一组探针没有覆盖 deny_code=%q：三类越界必须都能被区分出来", want)
		}
	}
}

// TestSingleSlotOverwritesInsteadOfAppending 是"恰好一条"的**结构**证明。
//
// 它不依赖任何 handler 的写法：往同一个请求的槽里连写两次，中间件在末尾仍然
// 只 Emit 一条，且内容是**后写的那一条**。这就是"两个入口不会各写一行"的
// 全部机制 —— 如果哪天有人把槽换成 append，这条会立刻红。
func TestSingleSlotOverwritesInsteadOfAppending(t *testing.T) {
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Post("/double", func(w http.ResponseWriter, r *http.Request) {
		// 模拟"键级拒了、行级又记一条"这种本该互斥却同时发生的情形：
		// 槽只有一格，所以结果仍然是一行，内容是后写的那条。
		auditctx.SetAuditEvent(r, auditctx.Event{
			Action: "first", ResourceType: auditctx.ResourceMechops,
			Status: auditctx.StatusDenied, DenyCode: "no_key", ErrorMessage: "mechops.forbidden",
		})
		auditctx.SetAuditEvent(r, auditctx.Event{
			Action: "second", ResourceType: auditctx.ResourceMechops,
			Status: auditctx.StatusDenied, DenyCode: "out_of_assignee", ErrorMessage: "mechops.forbidden",
		})
		w.WriteHeader(http.StatusForbidden)
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/double", nil))
	if len(recorder.rows) != 1 {
		t.Fatalf("audit rows = %d, want 1（请求级单槽：多写只覆盖，不追加）", len(recorder.rows))
	}
	if recorder.rows[0].Action != "second" || recorder.rows[0].DenyCode != "out_of_assignee" {
		t.Fatalf("留下的那条 = %+v，want 后写的那条（second / out_of_assignee）", recorder.rows[0])
	}
}
