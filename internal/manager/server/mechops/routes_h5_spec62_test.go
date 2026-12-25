package mechops

// ---------------------------------------------------------------------------
// PRD-001 §2.4（说明书 §6.2）：H5 组 **16 条**路由 + 逐条守卫键
//
// 这个文件把 §6.2 的表钉死在代码里。改 §6.2 的代价应该是"必须来改这张表"，
// 而不是"悄悄多一条/少一条路由"—— T-39 的 6 条清单已经证明过一次：清单只写
// "6 条"，第 7 条进来的时候没有任何断言会红。
//
// 三组断言：
//
//	① 16 条路由**都在 H5 组**、**都不在 PC 组**（组别写错时的症状是企微里 404
//	   或 401，两种都表现为"现场打不开"，看不出是哪一层的问题）；
//	② 每条的**守卫键**：用"缺该键的角色 → 403"与"有该键的角色 → 非 403"两
//	   个方向夹出来（键写错时，这两个方向里必有一个不成立）；
//	③ `POST /h5/sync` 的**两层键校验**：viewer 持 h5:use，能进这条路由，但逐条
//	   判定把它挡在 `forbidden` 上（R-5：只挂路由键会让 V 借 sync 建单）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---- 给既有 fake 补上 §2.2.3 / §2.4.4 新走到的两个端口方法 ----------------
//
// 方法定义在本文件（同包），不去改别的用例文件：那些 fake 的宿主文件各自属于
// 别的验收片，多人并行时改它们最容易撞。

// GetResourceByCode 让 t51ResourceRepo 满足 BindH5Device 的非 F 分支（§2.2.3）。
func (f *t51ResourceRepo) GetResourceByCode(_ context.Context, code string) (*mechops.Resource, error) {
	for _, r := range f.byID {
		if r.ResourceCode == code {
			return r, nil
		}
	}
	return nil, fmt.Errorf("%w: resource %s", errs.ErrNotFound, code)
}

// ListResources 让 F 的可见范围判定（h5ResourceVisible）能跑起来。
//
// 它按 FieldUserID + visible 表模拟 FieldVisibleResourceIDsClause 的结果：
// `visible[id]=false` 的那台设备就是"不在我名下工单里、我也没扫过"的设备。
func (f *t51ResourceRepo) ListResources(_ context.Context, q biz.ResourceQuery) ([]*mechops.Resource, int64, error) {
	out := make([]*mechops.Resource, 0, len(f.byID))
	for id, r := range f.byID {
		if q.FieldUserID != "" && !f.visible[id] {
			continue
		}
		if q.ResourceType != "" && r.ResourceType != q.ResourceType {
			continue
		}
		if q.Subtype != "" && r.Subtype != q.Subtype {
			continue
		}
		out = append(out, r)
	}
	return out, int64(len(out)), nil
}

// TouchScan 让 F 那条路（判定通过后写扫码留痕）可跑。本文件只做存在性断言，
// 所以它不记录任何东西 —— 但**方法必须存在**：不给它，那条路会 panic，而
// panic 会被误读成"路由挂了"。
func (f *t51ResourceRepo) TouchScan(_ context.Context, _ uint64, _ string, _ time.Time) error {
	return nil
}

// GetOrderByClientOpID / CreateOrder 让离线补传的 report 那一段能跑起来
// （幂等锚要按 client_op_id 查一次既有单；建单要写回 fake 的 orders 表）。
func (f *routeOrderRepo) GetOrderByClientOpID(_ context.Context, opID string) (*mechops.WorkOrder, error) {
	for _, o := range f.orders {
		if o.ClientOpID != nil && *o.ClientOpID == opID {
			return o, nil
		}
	}
	return nil, fmt.Errorf("%w: order by client_op_id", errs.ErrNotFound)
}

func (f *routeOrderRepo) CreateOrder(_ context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	if o.ID == 0 {
		o.ID = uint64(len(f.orders) + 1)
	}
	f.orders[o.ID] = o
	if ev != nil {
		if ev.OrderID == 0 {
			ev.OrderID = o.ID
		}
		f.events = append(f.events, ev)
	}
	return nil
}

// GetPartByCode 让 routeStockMasterRepo 支持 `POST /h5/spare/issue` 的
// part_code → part_id 解析（§2.4.4）。
func (f *routeStockMasterRepo) GetPartByCode(_ context.Context, code string) (*mechops.SparePart, error) {
	for _, p := range f.spares.parts {
		if p.PartCode == code {
			return p, nil
		}
	}
	return nil, fmt.Errorf("%w: spare part %s", errs.ErrNotFound, code)
}

// h5spec62Server 是"两组各一份 router、同一批端口"的最小装配（照
// cmd/ongrid/http.go 的形状：PC 组只认 header、H5 组额外允许 cookie）。
type h5spec62Server struct {
	t      *testing.T
	h5     chi.Router
	pc     chi.Router
	orders *routeOrderRepo
	stock  *routeSpareStockRepo
	insp   *routeInspectionRepo
	audit  *auditRowRecorder
}

func newH5Spec62Server(t *testing.T, role string) *h5spec62Server {
	t.Helper()
	orders := newRouteOrderRepo()
	spares := newRouteSpareRepo(orders)
	stock := newRouteSpareStockRepo(spares, orders)
	insp := newRouteInspectionRepo()
	stock.addLevel(7, 3, 5)

	resources := &t51ResourceRepo{
		byID: map[uint64]*mechops.Resource{
			t51ResourceVisible: {
				ID: t51ResourceVisible, ResourceCode: "CAM-701", Name: "扫过的摄像机",
				ResourceType: "camera", Subtype: "bullet", SectionCode: "SEC-1",
				SiteCode: "SITE-1", Dom: "dom:1",
			},
		},
		visible: map[uint64]bool{t51ResourceVisible: true},
	}
	domain := biz.New(biz.Options{
		Orders: orders, Inspections: insp, Spares: spares, SpareStock: stock,
		SpareMaster: &routeStockMasterRepo{spares: spares, stock: stock},
		Resources:   resources, Status: &t51StatusRepo{},
		Log: inspectionQuietLogger(),
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}

	pc := chi.NewRouter()
	pc.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	pc.Use(withStockRole(role, false))
	handler.Register(pc)

	all := chi.NewRouter()
	all.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	all.Use(withStockRole(role, false))
	handler.Register(all)
	handler.RegisterH5(all)

	return &h5spec62Server{t: t, h5: all, pc: pc, orders: orders, stock: stock, insp: insp, audit: recorder}
}

func (s *h5spec62Server) send(router chi.Router, method, path, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// h5Spec62Routes 是 §6.2 的 16 条路由表 + 每条的守卫键。
//
// `deniedBy` / `allowedBy` 是"夹出守卫键"的两个角色（见文件头 ②）：
//
//	键在角色手里        → 守卫放行，handler 跑（200 / 400 / 404 / 409 / 501 都可能，
//	                       所以断言是"不是 403"，而不是"是 200"—— 后者会把
//	                       "端口没装配"误判成"键错了"）
//	键不在角色手里      → 守卫短路，403（且**不是 404**：404 意味着路由没挂）
//
// 为什么不用 `mechopsperm` 反查键：RouteKeys() 只给集合、不给"哪条路由用哪个
// 键"。要在 HTTP 层证明"这条路由的键是 X"，唯一诚实的办法是拿两个角色夹。
var h5Spec62Routes = []struct {
	method, path string
	key          string
	deniedBy     string
	allowedBy    string
}{
	{"POST", "/v1/mechops/h5/session", "", "", "viewer"},
	{"GET", "/v1/mechops/h5/me", "", "", "viewer"},
	{"GET", "/v1/mechops/h5/devices/CAM-701", "mechops:h5:use", "nobody", "viewer"},
	{"GET", "/v1/mechops/h5/resources/CAM-701", "mechops:h5:use", "nobody", "viewer"},
	{"POST", "/v1/mechops/h5/reports", "mechops:orders:write", "viewer", "mechops_field"},
	{"POST", "/v1/mechops/h5/orders", "mechops:orders:write", "viewer", "mechops_field"},
	{"POST", "/v1/mechops/h5/orders/1/result", "mechops:orders:write", "viewer", "mechops_field"},
	// ⚠️ allowedBy 是 mechops_field 而不是 viewer：`PreviewFieldReport` 里有一条
	// **A 类身份守卫**（"这个会话必须是现场会话"），所以 V 过了键级仍会 403。
	// 这是 §2.2.3 表第 3 行（把 preview 列为 V 可读）与实现的唯一落差点，已登记；
	// 见 TestH5ReportsPreviewStaysFieldOnly 的注释。
	{"GET", "/v1/mechops/h5/reports/preview", "mechops:orders:list", "nobody", "mechops_field"},
	{"GET", "/v1/mechops/h5/inspection/tasks", "mechops:inspection:list", "nobody", "viewer"},
	{"POST", "/v1/mechops/h5/inspection/runs", "mechops:inspection:write", "viewer", "mechops_field"},
	{"POST", "/v1/mechops/h5/inspection/runs/9/results", "mechops:inspection:write", "viewer", "mechops_field"},
	{"GET", "/v1/mechops/h5/orders", "mechops:orders:list", "nobody", "viewer"},
	{"POST", "/v1/mechops/h5/orders/1/part-issues", "mechops:orders:write", "viewer", "mechops_field"},
	{"POST", "/v1/mechops/h5/spare/issue", "mechops:orders:write", "viewer", "mechops_field"},
	{"GET", "/v1/mechops/h5/stock-levels", "mechops:spare:list", "nobody", "viewer"},
	{"POST", "/v1/mechops/h5/sync", "mechops:h5:use", "nobody", "viewer"},
}

// TestH5Spec62RouteTableIsSixteen 是 ①：16 条都在 H5 组、都不在 PC 组。
func TestH5Spec62RouteTableIsSixteen(t *testing.T) {
	if len(h5Spec62Routes) != 16 {
		t.Fatalf("表里 %d 条路由，want 16（§6.2 的 16 条）", len(h5Spec62Routes))
	}
	// 用"无角色"的服务器：守卫先 403，于是"路由在不在"与"handler 能不能跑"解耦。
	s := newH5Spec62Server(t, "nobody")
	for _, rt := range h5Spec62Routes {
		// PC 组：路由不存在 → 404。这是"没塞进 PC 组"的唯一证明方式。
		if rec := s.send(s.pc, rt.method, rt.path, "{}"); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s 在 PC 组返回 %d，want 404（H5 端点不能挂在 PC 组）",
				rt.method, rt.path, rec.Code)
		}
		// H5 组：路由存在。空键路由会真的进 handler（非 404 即可），其余 403。
		rec := s.send(s.h5, rt.method, rt.path, "{}")
		if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
			t.Errorf("%s %s 在 H5 组返回 %d：路由没挂上", rt.method, rt.path, rec.Code)
		}
	}
}

// TestH5Spec62GuardKeys 是 ②：逐条守卫键，两个方向一起夹。
func TestH5Spec62GuardKeys(t *testing.T) {
	for _, rt := range h5Spec62Routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			if rt.key == "" {
				// 身份端点（/h5/session、/h5/me）**空键**：不挂 obj:act，所以没有任何
				// 角色会被键级拒（与 GET /permissions/me 同形）。这里断言的是
				// "两条角色都不会被 403 挡在门外"，而不是"某个角色 200" —— handler
				// 自己的失败码（501 not_wired / 401）不该被这条键断言绑住。
				for _, role := range []string{rt.deniedBy, rt.allowedBy, "nobody"} {
					s := newH5Spec62Server(t, role)
					if rec := s.send(s.h5, rt.method, rt.path, "{}"); rec.Code == http.StatusForbidden {
						t.Fatalf("角色 %s 打空键路由 %s %s 得到 403：身份端点不该挂 obj:act",
							role, rt.method, rt.path)
					}
				}
				return
			}
			// 缺键的角色 → 403（不是 404：路由在，只是键不在）。
			denied := newH5Spec62Server(t, rt.deniedBy)
			rec := denied.send(denied.h5, rt.method, rt.path, "{}")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("缺键角色 %s 打 %s %s 得到 %d，want 403（键=%q）",
					rt.deniedBy, rt.method, rt.path, rec.Code, rt.key)
			}
			// 有键的角色 → 不是 403（handler 跑到哪一步由端口装配决定）。
			allowed := newH5Spec62Server(t, rt.allowedBy)
			rec = allowed.send(allowed.h5, rt.method, rt.path, "{}")
			if rec.Code == http.StatusForbidden {
				t.Fatalf("有键角色 %s 打 %s %s 仍然 403（键=%q，body=%s）",
					rt.allowedBy, rt.method, rt.path, rt.key, rec.Body.String())
			}
		})
	}
}

// TestH5Spec62ViewerReadsButCannotWrite 是 §2.4 M8「V 只读」的逐端点落点。
//
// 这条不是"再来一遍上面那张表"：它把 V 的**可见面**与**仍被拒面**同时写出来，
// 因为 M8 的验收原文是"能进 H5、能看设备卡、能看自己的任务与库存，写面全部 403"。
// 只有把两边都列出来，"给她 h5:use"这件事才既不多给也不少给。
func TestH5Spec62ViewerReadsButCannotWrite(t *testing.T) {
	v := newH5Spec62Server(t, "viewer")

	// 读面（200）：空键身份端点 + h5:use 的三条 + orders:list / inspection:list / spare:list。
	for _, path := range []string{
		"/v1/mechops/h5/me",
		"/v1/mechops/h5/devices/CAM-701",
		"/v1/mechops/h5/resources/CAM-701",
		"/v1/mechops/h5/orders",
		"/v1/mechops/h5/inspection/tasks",
		"/v1/mechops/h5/stock-levels",
	} {
		rec := v.send(v.h5, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Errorf("viewer GET %s = %d，want 200（body=%s）", path, rec.Code, rec.Body.String())
		}
	}
	// 写面（403）：全部挂在 orders:write / inspection:write 上，V 两个都没有。
	for _, rt := range []struct{ path, body string }{
		{"/v1/mechops/h5/reports", `{"resource_code":"CAM-701","fault_type":"camera"}`},
		{"/v1/mechops/h5/orders", `{"resource_code":"CAM-701","fault_type":"camera"}`},
		{"/v1/mechops/h5/orders/1/result", `{"to_status":"resolved","resolution":"x"}`},
		{"/v1/mechops/h5/orders/1/part-issues", `{"items":[{"spare_part_id":7,"location_id":3,"qty":1}]}`},
		{"/v1/mechops/h5/spare/issue", `{"order_id":1,"part_code":"SP-0007","qty":1,"location_id":3}`},
		{"/v1/mechops/h5/inspection/runs", `{"plan_id":1,"results":[]}`},
		{"/v1/mechops/h5/inspection/runs/9/results", `{"results":[]}`},
	} {
		rec := v.send(v.h5, http.MethodPost, rt.path, rt.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("viewer POST %s = %d，want 403（V 没有写键，body=%s）", rt.path, rec.Code, rec.Body.String())
		}
	}
}

// TestH5ReportsPreviewStaysFieldOnly 把上面那个落差点写成一个**断言**，而不是
// 一句注释。
//
// §2.2.3 的表第 3 行把 `GET /h5/reports/preview` 列进"四个读面 V 都 ✓"，但
// `PreviewFieldReport` 的第一句是 `if !sc.IsFieldScope() { return ErrForbidden }`
// —— 那是 **A 类身份守卫**（"这个会话必须是现场会话"），与 `BindH5Device` 同族，
// 但 PRD-001 §2.2.3 只把 `BindH5Device` 改成了双分支（设备卡是 V 明确要看的
// 读面）。所以 V 打这一条是"键过了、身份拒"→ 403。
//
// 为什么不一起放开：① 它在 IsFieldScope 点名表里有登记（A:report），动它要重排
// 整张表；② 从信息上看 V 没有损失 —— 同一份"在途工单"由 `GET /h5/orders`
// （orders:list）完整给出，V 那条 200；③ 报修页预检是**现场报修页的第一屏**，
// 不是通用读面。已作为偏差登记在交付报告里。
func TestH5ReportsPreviewStaysFieldOnly(t *testing.T) {
	v := newH5Spec62Server(t, "viewer")
	if rec := v.send(v.h5, http.MethodGet,
		"/v1/mechops/h5/reports/preview?resource_code=CAM-701", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer 读报修预检 = %d，want 403（身份守卫，不是键级，body=%s）", rec.Code, rec.Body.String())
	}
	// F 那条路照旧 200：改窄的那一半不能连 F 一起削。
	f := newH5Spec62Server(t, "mechops_field")
	if rec := f.send(f.h5, http.MethodGet,
		"/v1/mechops/h5/reports/preview?resource_code=CAM-701", ""); rec.Code != http.StatusOK {
		t.Fatalf("F 读报修预检 = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestH5SyncChecksKeysPerItem 是 R-5：`POST /h5/sync` 的**两层**键校验。
//
// viewer 持 `h5:use`（§2.4 M8 的只读入口）→ 路由级放行；但逐条判定把它挡在
// `forbidden` 上。这条用例守的就是"有人把逐条判定删掉"：
//
//	· 删掉逐条判定 → 回执变成 created/failed，本用例红；
//	· 把路由键改成 orders:write → viewer 连路由都进不来，上面那条
//	  （allowedBy=viewer → 非 403）会红。
func TestH5SyncChecksKeysPerItem(t *testing.T) {
	v := newH5Spec62Server(t, "viewer")
	rec := v.send(v.h5, http.MethodPost, "/v1/mechops/h5/sync", `{"items":[
		{"kind":"report","client_op_id":"op-1","resource_code":"CAM-701","fault_type":"camera"},
		{"kind":"inspection_run","client_op_id":"op-2","plan_id":1,"results":[]},
		{"kind":"spare_issue","client_op_id":"op-3"}
	]}`)
	// 整批仍然 200：单条被拒不让整批失败（现场会整批重发，而那条会一直失败）。
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer sync = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Results []struct {
			ClientOpID string `json:"client_op_id"`
			Kind       string `json:"kind"`
			State      string `json:"state"`
			Code       string `json:"code"`
		} `json:"results"`
		Synced     int `json:"synced"`
		Duplicated int `json:"duplicated"`
		Failed     int `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出响应：%v（body=%s）", err, rec.Body.String())
	}
	if len(body.Results) != 3 {
		t.Fatalf("回执 = %d 条，want 3（逐条回执，一条都不许吞）", len(body.Results))
	}
	if body.Results[0].State != "forbidden" || body.Results[0].Code != "mechops.forbidden" {
		t.Fatalf("report 回执 = %+v，want forbidden（viewer 没有 orders:write）", body.Results[0])
	}
	if body.Results[1].State != "forbidden" {
		t.Fatalf("inspection_run 回执 = %+v，want forbidden（viewer 没有 inspection:write）", body.Results[1])
	}
	if body.Results[2].State != "unsupported" {
		t.Fatalf("未知 kind 回执 = %+v，want unsupported（不猜它该挂什么键）", body.Results[2])
	}
	if body.Synced != 0 || body.Duplicated != 0 || body.Failed != 2 {
		t.Fatalf("汇总 = synced %d / duplicated %d / failed %d，want 0/0/2（两条 forbidden）",
			body.Synced, body.Duplicated, body.Failed)
	}
}

// TestH5SyncRejectsEmptyAndOversizedBatches 是 §2.4.5 的两条 400。
//
// 空批量是客户端 bug（"点了同步但队列是空的"），超限要分片 —— 两者都是请求
// 本身的问题，所以 400 而不是逐条回执。
func TestH5SyncRejectsEmptyAndOversizedBatches(t *testing.T) {
	s := newH5Spec62Server(t, "mechops_field")

	rec := s.send(s.h5, http.MethodPost, "/v1/mechops/h5/sync", `{"items":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空批量 = %d，want 400（body=%s）", rec.Code, rec.Body.String())
	}
	var eb errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
		t.Fatalf("解不出错误体：%v", err)
	}
	if eb.Code != "mechops.invalid_argument" {
		t.Fatalf("空批量 code = %q，want mechops.invalid_argument", eb.Code)
	}

	items := make([]map[string]any, 0, h5SyncMaxItems+1)
	for i := 0; i < h5SyncMaxItems+1; i++ {
		items = append(items, map[string]any{"kind": "report", "client_op_id": fmt.Sprintf("op-%d", i)})
	}
	payload, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rec = s.send(s.h5, http.MethodPost, "/v1/mechops/h5/sync", string(payload))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("%d 条 = %d，want 400（超限要分片，body=%.200s）",
			len(items), rec.Code, rec.Body.String())
	}
}

// TestH5SyncReportCreatesThenReplays：同一批里同一个 client_op_id 出现两次，
// 第二条必须是 `replayed`（幂等锚在 ReportFaultFromField 里，同步层只负责读出来）。
func TestH5SyncReportCreatesThenReplays(t *testing.T) {
	s := newH5Spec62Server(t, "mechops_field")
	body := `{"items":[
		{"kind":"report","client_op_id":"op-same","resource_code":"CAM-701","fault_type":"camera","description":"看不清"},
		{"kind":"report","client_op_id":"op-same","resource_code":"CAM-701","fault_type":"camera","description":"看不清"}
	]}`
	rec := s.send(s.h5, http.MethodPost, "/v1/mechops/h5/sync", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var out struct {
		Results []struct {
			State   string `json:"state"`
			OrderID uint64 `json:"order_id"`
			OrderNo string `json:"order_no"`
		} `json:"results"`
		Synced     int `json:"synced"`
		Duplicated int `json:"duplicated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解不出响应：%v（body=%s）", err, rec.Body.String())
	}
	if len(out.Results) != 2 {
		t.Fatalf("回执 = %d 条，want 2", len(out.Results))
	}
	if out.Results[0].State != "created" {
		t.Fatalf("第一条 = %+v，want created", out.Results[0])
	}
	if out.Results[1].State != "replayed" {
		t.Fatalf("第二条 = %+v，want replayed（同一个 client_op_id 只能建一张单）", out.Results[1])
	}
	if out.Results[0].OrderID == 0 || out.Results[0].OrderID != out.Results[1].OrderID {
		t.Fatalf("两条回执的 order_id = %d / %d，want 同一个非零 id",
			out.Results[0].OrderID, out.Results[1].OrderID)
	}
	if len(s.orders.orders) != 1 {
		t.Fatalf("库里建了 %d 张单，want 1（幂等锚失效）", len(s.orders.orders))
	}
	if out.Synced != 2 || out.Duplicated != 1 {
		t.Fatalf("汇总 = synced %d / duplicated %d，want 2/1", out.Synced, out.Duplicated)
	}
}

// TestH5OrderResultRejectsIllegalStatusAndMissingResolution 是 §2.4.3 的两条 400。
//
// 关单与取消**不给 H5**：关单门禁（处置措施 / 三问 / 应急件）是 PC 的责任面，
// 放开会绕过它。所以 to_status 只许 processing | resolved。
func TestH5OrderResultRejectsIllegalStatusAndMissingResolution(t *testing.T) {
	s := newH5Spec62Server(t, "mechops_field")
	mine := t51OwnUserID
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "MO-1", Title: "我的单", LevelCode: mechops.LevelP2,
		Status: mechops.OrderProcessing, Dom: "dom:1", SectionCode: "SEC-1",
		AssigneeID: &mine, ReviewJSON: "{}", ResourceIDsJSON: "[]",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
	})
	for _, bad := range []string{
		`{"to_status":"closed","resolution":"x"}`,
		`{"to_status":"cancelled"}`,
		`{"to_status":"escalated"}`,
		`{"to_status":"resolved"}`,                   // resolved 缺 resolution
		`{"to_status":"resolved","resolution":"  "}`, // trim 后为空
	} {
		rec := s.send(s.h5, http.MethodPost, "/v1/mechops/h5/orders/1/result", bad)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s → %d，want 400（body=%s）", bad, rec.Code, rec.Body.String())
		}
	}
	// 合法的 resolved 必须 200 且把 resolution 写进工单。
	rec := s.send(s.h5, http.MethodPost, "/v1/mechops/h5/orders/1/result",
		`{"to_status":"resolved","resolution":"已更换电源模块","note":"现场处置完成"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("合法 resolved = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出响应：%v", err)
	}
	for _, key := range []string{"order", "events", "replayed"} {
		if _, ok := body[key]; !ok {
			t.Errorf("响应缺 %q（形状必须与 transitionOrder 一致 + replayed）", key)
		}
	}
	if s.orders.orders[1].Resolution != "已更换电源模块" {
		t.Fatalf("resolution = %q，want 已更换电源模块", s.orders.orders[1].Resolution)
	}
}

// TestH5OrderResultDeniesSomeoneElsesOrder 是 requireOrderAccess 在 H5 侧的存在证明。
//
// `TransitionOrder` 只判 requireDomain（中心级）—— H5 必须显式补行级那一道，
// 否则现场 F 能用猜到的 id 改掉同中心别人的单（P0-4.1 的同类）。
func TestH5OrderResultDeniesSomeoneElsesOrder(t *testing.T) {
	s := newH5Spec62Server(t, "mechops_field")
	other := t51OtherUserID
	s.orders.add(&mechops.WorkOrder{
		ID: t51OrderOther, OrderNo: "MO-2", Title: "别人的单", LevelCode: mechops.LevelP2,
		Status: mechops.OrderProcessing, Dom: "dom:1", SectionCode: "SEC-1",
		AssigneeID: &other, ReviewJSON: "{}", ResourceIDsJSON: "[]",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
	})
	rec := s.send(s.h5, http.MethodPost,
		fmt.Sprintf("/v1/mechops/h5/orders/%d/result", uint64(t51OrderOther)),
		`{"to_status":"resolved","resolution":"别人填的"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("改别人的单 = %d，want 403（body=%s）", rec.Code, rec.Body.String())
	}
	if s.orders.orders[t51OrderOther].Status != mechops.OrderProcessing {
		t.Fatal("别人的单被改了状态：行级守卫没生效")
	}
}

// TestH5DeviceAdapterServesNonFieldRole 是 §2.2.3 的双分支。
//
// 非 F 走 PC 读面：未命中 → 404 `mechops.not_found`（不是 F 的 409
// `device_unbound`），且**不写 last_scanned_by**（不给非 F 造"我扫过的设备"）。
func TestH5DeviceAdapterServesNonFieldRole(t *testing.T) {
	s := newH5Spec62Server(t, "viewer")
	if rec := s.send(s.h5, http.MethodGet, "/v1/mechops/h5/devices/CAM-701", ""); rec.Code != http.StatusOK {
		t.Fatalf("viewer 读设备卡 = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	rec := s.send(s.h5, http.MethodGet, "/v1/mechops/h5/devices/CAM-999", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("非 F 读不存在的设备 = %d，want 404（body=%s）", rec.Code, rec.Body.String())
	}
	var eb errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
		t.Fatalf("解不出错误体：%v", err)
	}
	if eb.Code != "mechops.not_found" {
		t.Fatalf("code = %q，want mechops.not_found（F 那条路仍是 409 device_unbound）", eb.Code)
	}
}

// TestH5MeCarriesPermissionAndTodos 钉住 `/h5/me` 的四个字段组。
//
// 最要紧的是 `permissions` 与 `/permissions/me` 的 `objs` **同源**：两处不同源
// 就是"按钮在、端点 403"的来源（permissions_uc.go 的注释正在讲这件事）。
func TestH5MeCarriesPermissionAndTodos(t *testing.T) {
	s := newH5Spec62Server(t, "viewer")
	rec := s.send(s.h5, http.MethodGet, "/v1/mechops/h5/me", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("h5/me = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var me biz.H5Me
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("解不出响应：%v（body=%s）", err, rec.Body.String())
	}
	if me.UserID == 0 || me.WorkerNo == "" {
		t.Fatalf("身份三件套没填满：%+v", me)
	}
	if me.Role != biz.RoleViewer {
		t.Fatalf("role = %q，want %q", me.Role, biz.RoleViewer)
	}
	if me.FieldScope {
		t.Fatal("field_scope 对 V 应为 false（它不是现场会话）")
	}
	has := map[string]bool{}
	for _, k := range me.Permissions {
		has[k] = true
	}
	if !has["mechops:h5:use"] {
		t.Error("permissions 里没有 h5:use：V 进得了 H5 却打不开设备卡")
	}
	if has["mechops:orders:write"] || has["mechops:inspection:write"] {
		t.Error("permissions 里有写键：V 的写面必须 403")
	}
	if me.Can.Report || me.Can.FillResult || me.Can.Inspect || me.Can.IssueParts {
		t.Errorf("can.* 全应为 false：%+v", me.Can)
	}
	if me.Todos == nil {
		t.Fatal("todos 为 null：/h5/me 是 H5 的第一跳，不能让整个响应里没有这一段")
	}
	// 同一份 scope 的 /permissions/me objs 必须与这里逐条相同。
	pcRec := s.send(s.h5, http.MethodGet, "/v1/mechops/permissions/me", "")
	if pcRec.Code != http.StatusOK {
		t.Fatalf("/permissions/me = %d，want 200", pcRec.Code)
	}
	var view struct {
		Objs []string `json:"objs"`
	}
	if err := json.Unmarshal(pcRec.Body.Bytes(), &view); err != nil {
		t.Fatalf("解不出 /permissions/me：%v", err)
	}
	if len(view.Objs) != len(me.Permissions) {
		t.Fatalf("两处权限条数不同：/permissions/me %d 条、/h5/me %d 条（必须同源）",
			len(view.Objs), len(me.Permissions))
	}
	for i := range view.Objs {
		if view.Objs[i] != me.Permissions[i] {
			t.Fatalf("第 %d 条不同：%q vs %q（必须同源同序）", i, view.Objs[i], me.Permissions[i])
		}
	}
}

// TestH5SyncRecordsOneAggregateAuditRow：整批写 **1 条** `mechops_h5_sync`。
//
// 批量写没法用单槽 auditSuccess 写 N 条（WithSlot 一次请求一条），所以审计的
// 形状是"一次请求一条 + 聚合计数"。逐条明细在各自的事实日志里。
func TestH5SyncRecordsOneAggregateAuditRow(t *testing.T) {
	s := newH5Spec62Server(t, "mechops_field")
	rec := s.send(s.h5, http.MethodPost, "/v1/mechops/h5/sync", `{"items":[
		{"kind":"report","client_op_id":"op-a","resource_code":"CAM-701","fault_type":"camera"},
		{"kind":"report","client_op_id":"op-a","resource_code":"CAM-701","fault_type":"camera"}
	]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d，want 1（整批一条聚合审计）", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Action != "mechops_h5_sync" {
		t.Fatalf("action = %q，want mechops_h5_sync", row.Action)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		t.Fatalf("解不出 payload：%v", err)
	}
	if payload["channel"] != "h5" {
		t.Fatalf("payload.channel = %v，want h5", payload["channel"])
	}
	if payload["items"] != float64(2) || payload["synced"] != float64(2) || payload["replayed"] != float64(1) {
		t.Fatalf("聚合计数 = %v，want items=2 synced=2 replayed=1", payload)
	}
}
