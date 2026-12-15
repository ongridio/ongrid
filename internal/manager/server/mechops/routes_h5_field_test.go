package mechops

// ---------------------------------------------------------------------------
// T-39 验收：H5 的 6 条新路由（HTTP 层）
//
// 五组断言，都是**只有 HTTP 层能证明**的：
//
//	① 6 条路由都在 H5 组、都不在 PC 组（段数/组别写错时，症状是企微里 404 或
//	   401，而两种都表现为"现场打不开"，看不出是哪一层的问题）；
//	② `POST /h5/inspection/runs` **强制 source=h5_offline**（客户端传 manual 也改写）；
//	③ 合并的响应带 `skipped_codes[]`，且 409 用的是专属码
//	   `mechops.inspection_concurrent_submit`（不是通用 conflict）；
//	④ 权限键与 PC **同键**：viewer 能读工单列表却不能领件（与 PC 一致）；
//	⑤ 任务包一次往返给 plans + runs。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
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

// mergeRunResultsRepo 给 routeInspectionRepo 补上 T-39 的 CAS 方法（原文件只
// 实现了 T-34 那批）。
func (f *routeInspectionRepo) MergeRunResults(_ context.Context, w biz.MergeRunResultsWrite) (int64, error) {
	run, ok := f.runs[w.RunID]
	if !ok {
		return 0, nil
	}
	if run.ResultsJSON != w.ExpectResultsJSON {
		return 0, nil
	}
	run.ResultsJSON = w.ResultsJSON
	run.State = w.State
	run.ReportMd = w.ReportMd
	run.FinishedAt = w.FinishedAt
	return 1, nil
}

// MaxPlanUpdatedAt 供 /h5/inspection/tasks 的版本号用（真实实现取全集）。
func (f *routeInspectionRepo) MaxPlanUpdatedAt(context.Context) (time.Time, error) {
	var out time.Time
	for _, p := range f.plans {
		if p.UpdatedAt.After(out) {
			out = p.UpdatedAt
		}
	}
	return out, nil
}

// alwaysLostCASRepo 让合并永远落空（走 409 专属码那条路）。
type alwaysLostCASRepo struct {
	*routeInspectionRepo
}

func (f *alwaysLostCASRepo) MergeRunResults(context.Context, biz.MergeRunResultsWrite) (int64, error) {
	return 0, nil
}

type h5FieldServer struct {
	router chi.Router
	pc     chi.Router
	insp   *routeInspectionRepo
	orders *routeOrderRepo
	stock  *routeSpareStockRepo
}

// newH5FieldServer 复刻 cmd/ongrid/http.go 的两组装配：PC 组只认 header、
// H5 组额外允许 cookie。两组挂的是同一个 Handler，所以"路由只在其中一组存在"
// 这件事只能靠真实路由表证明。
func newH5FieldServer(
	t *testing.T, role string, superuser bool, wrap func(*routeInspectionRepo) biz.InspectionRepo,
) *h5FieldServer {
	t.Helper()
	orders := newRouteOrderRepo()
	spares := newRouteSpareRepo(orders)
	stock := newRouteSpareStockRepo(spares, orders)
	insp := newRouteInspectionRepo()
	// 领件要水位：给 (件7, 库位3) 放 5 个。
	stock.addLevel(7, 3, 5)

	var repo biz.InspectionRepo = insp
	if wrap != nil {
		repo = wrap(insp)
	}
	domain := biz.New(biz.Options{
		Inspections: repo, Orders: orders, Spares: spares, SpareStock: stock,
		SpareMaster: &routeStockMasterRepo{spares: spares, stock: stock},
		Log:         inspectionQuietLogger(),
	})
	// T-51 P1：巡检计划/run 是中心维度的对象 —— 零中心的现场会话会在建 run
	// 时被 403（不是 bug，是 fail-closed）。给夹具一个真中心。
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}

	pc := chi.NewRouter()
	pc.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	pc.Use(withStockRole(role, superuser))
	handler.Register(pc)

	all := chi.NewRouter()
	all.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	all.Use(withStockRole(role, superuser))
	handler.Register(all)
	handler.RegisterH5(all)

	return &h5FieldServer{router: all, pc: pc, insp: insp, orders: orders, stock: stock}
}

// sendOn 往指定路由组发请求（pc = 只有 PC 组，router = 两组都挂）。
func (s *h5FieldServer) sendOn(r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func (s *h5FieldServer) send(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// seedRunningRun 塞一条调度器建的 running run（results_json 为空数组）。
func (s *h5FieldServer) seedRunningRun(t *testing.T, items []biz.CheckItem) *mechops.InspectionRun {
	t.Helper()
	p := &mechops.InspectionPlan{
		PlanCode: "TUN-A-DAILY", Name: "隧道A日巡", CronSpec: "0 9 * * *",
		ScopeJSON: `{"resource_ids":[]}`, CheckItemsJSON: marshalJSONForTest(t, items),
		Enabled: true, Dom: "dom:1", CreatedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now().Add(-time.Hour),
	}
	p.ID = s.insp.nextID
	s.insp.nextID++
	s.insp.plans[p.ID] = p
	run := &mechops.InspectionRun{
		ID: s.insp.nextRun, RunCode: "IR-1-20261213090000", PlanID: p.ID,
		Source: mechops.InspectionSourceScheduler, State: mechops.InspectionRunning,
		DryRun: true, ResultsJSON: "[]", StartedAt: time.Now(),
	}
	s.insp.nextRun++
	s.insp.runs[run.ID] = run
	return run
}

func marshalJSONForTest(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// ① 组别：T-39 的 6 条 + PRD-001 §2.4 的 6 条 = **12 条**，都在 H5 组、都不在 PC 组。
//
// PRD-001 §2.5 的清单从 6 条长到 12 条（§6.2 补齐的 `/h5/me`、`POST /h5/orders`、
// `/h5/orders/{id}/result`、`/h5/resources/{code}`、`/h5/spare/issue`、`/h5/sync`）。
// 逐条的守卫键断言在 routes_h5_spec62_test.go（那一份是 §6.2 的完整 16 条表）。
func TestH5FieldRoutesLiveInTheH5GroupOnly(t *testing.T) {
	// 用"未知角色"的服务器：守卫会在 handler 之前 403，于是"路由在不在"这件事
	// 与"handler 能不能跑"解耦 —— 否则为了证明存在性还得先备齐每个端点的假端口。
	s := newH5FieldServer(t, "no-such-role", false, nil)
	routes := []struct {
		method, path string
		wantH5       int
	}{
		// T-39 的 6 条
		{http.MethodGet, "/v1/mechops/h5/inspection/tasks", http.StatusForbidden},
		{http.MethodPost, "/v1/mechops/h5/inspection/runs", http.StatusForbidden},
		{http.MethodPost, "/v1/mechops/h5/inspection/runs/9/results", http.StatusForbidden},
		{http.MethodGet, "/v1/mechops/h5/orders", http.StatusForbidden},
		{http.MethodPost, "/v1/mechops/h5/orders/1/part-issues", http.StatusForbidden},
		{http.MethodGet, "/v1/mechops/h5/stock-levels", http.StatusForbidden},
		// PRD-001 §2.4 的 6 条（§6.2 补齐）
		// `/h5/me` 是**空键**身份端点（同 POST /h5/session）：它不挂 obj:act，所以
		// 未知角色也会进 handler → 「路由存在」的信号是"不是 404"，而不是 403。
		{http.MethodGet, "/v1/mechops/h5/me", http.StatusOK},
		{http.MethodPost, "/v1/mechops/h5/orders", http.StatusForbidden},
		{http.MethodPost, "/v1/mechops/h5/orders/1/result", http.StatusForbidden},
		{http.MethodGet, "/v1/mechops/h5/resources/CAM-701", http.StatusForbidden},
		{http.MethodPost, "/v1/mechops/h5/spare/issue", http.StatusForbidden},
		{http.MethodPost, "/v1/mechops/h5/sync", http.StatusForbidden},
	}
	for _, rt := range routes {
		// PC 组：路由不存在 → 404。这是"没塞进 PC 组"的唯一证明方式：
		// 光看 H5 组能通，分不出"两组都挂了"（那会让企微之外的客户端也能调）。
		reqPC := httptest.NewRequest(rt.method, rt.path, strings.NewReader("{}"))
		recPC := httptest.NewRecorder()
		s.pc.ServeHTTP(recPC, reqPC)
		if recPC.Code != http.StatusNotFound {
			t.Fatalf("%s %s 在 PC 组返回 %d, want 404（H5 端点不能挂在 PC 组）",
				rt.method, rt.path, recPC.Code)
		}
		// H5 组：路由存在（403 = 缺键，200 = 空键身份端点）；404 才是没挂上。
		reqH5 := httptest.NewRequest(rt.method, rt.path, strings.NewReader("{}"))
		recH5 := httptest.NewRecorder()
		s.router.ServeHTTP(recH5, reqH5)
		if recH5.Code != rt.wantH5 {
			t.Fatalf("%s %s 在 H5 组返回 %d, want %d（body=%s）",
				rt.method, rt.path, recH5.Code, rt.wantH5, recH5.Body.String())
		}
	}
}

// ④ 权限键：未知角色一律 403（证明每条都挂了键）；viewer 能读单不能领件。
func TestH5FieldRoutesUseTheSamePermissionKeysAsPC(t *testing.T) {
	nobody := newH5FieldServer(t, "no-such-role", false, nil)
	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, "/v1/mechops/h5/inspection/tasks"},
		{http.MethodPost, "/v1/mechops/h5/inspection/runs"},
		{http.MethodPost, "/v1/mechops/h5/inspection/runs/9/results"},
		{http.MethodGet, "/v1/mechops/h5/orders"},
		{http.MethodPost, "/v1/mechops/h5/orders/1/part-issues"},
		{http.MethodGet, "/v1/mechops/h5/stock-levels"},
	} {
		rec := nobody.send(t, rt.method, rt.path, "{}")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s 未知角色返回 %d, want 403（缺键的端点才不会被误挂）",
				rt.method, rt.path, rec.Code)
		}
	}

	// viewer：orders:list 有、orders:write 没有 —— 与 PC 端点的答案必须一致。
	viewer := newH5FieldServer(t, "viewer", false, nil)
	if rec := viewer.send(t, http.MethodGet, "/v1/mechops/h5/orders", ""); rec.Code != http.StatusOK {
		t.Fatalf("viewer 读 /h5/orders = %d, want 200（orders:list）", rec.Code)
	}
	if rec := viewer.send(t, http.MethodPost, "/v1/mechops/h5/orders/1/part-issues", "{}"); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer 领件 = %d, want 403（orders:write）", rec.Code)
	}
	// inspection:write 只有 S/F，viewer 没有。
	if rec := viewer.send(t, http.MethodPost, "/v1/mechops/h5/inspection/runs/9/results", `{"results":[]}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer 合并结果 = %d, want 403（inspection:write）", rec.Code)
	}

	// PRD-001 §2.4.6 的两条新断言（§2.2.3 的"V 只读"）：
	//
	//	`POST /h5/reports` → 403：写路由从 h5:use 重挂到 orders:write。V 现在持
	//	   h5:use（能进 H5），但这条写路由不认那把钥匙 —— 这正是重挂的目的
	//	  （不重挂，V 拿到 h5:use 的那一刻就能建单）。
	//	`GET /h5/devices/{code}` → 不是 403：V 持 h5:use，键级放行。为什么这里
	//	  只断言"不是 403"而不是 200：这个 harness 的 domain 没有 Resources 端口
	//	  （BindH5Device 会返回 501 not_wired），而"键过了没有"才是本条要证明的事。
	//	  真的 200 在 routes_h5_spec62_test.go（那一份装了资源端口）。
	if rec := viewer.send(t, http.MethodPost, "/v1/mechops/h5/reports",
		`{"resource_code":"CAM-701","fault_type":"camera"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer 报修 = %d, want 403（orders:write，不是 h5:use）", rec.Code)
	}
	if rec := viewer.send(t, http.MethodGet, "/v1/mechops/h5/devices/CAM-701", ""); rec.Code == http.StatusForbidden {
		t.Fatalf("viewer 读设备卡 = 403：h5:use 没生效（§2.4 M8「V 只读」要她能扫码看设备卡）")
	}
}

// ② source 强制
func TestH5CreateRunForcesOfflineSource(t *testing.T) {
	s := newH5FieldServer(t, "mechops_field", false, nil)
	seeded := s.seedRunningRun(t, []biz.CheckItem{
		{Code: "cam_online", Type: mechops.InspectionItemManual, Required: true},
	})
	p := *seeded

	// 客户端自称 manual：必须被改写成 h5_offline —— source 是报表区分
	// "计划巡检 vs 现场自主"的唯一依据，不能由它自己选。
	rec := s.send(t, http.MethodPost, "/v1/mechops/h5/inspection/runs",
		`{"plan_id":`+strconv.FormatUint(p.ID, 10)+`,"source":"manual","results":[{"code":"cam_online","state":"ok"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("建 run 返回 %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	// 同一份计划上还有 seedRunningRun 建的那条调度器 run，所以要按 id 区分：
	// 新那条的 ID 更大（CreateRun 单调自增）。用 PlanID 取"最后一条"会随 map
	// 迭代顺序而变 —— 那是上一版这条用例在整包里偶发失败的原因。
	var got *mechops.InspectionRun
	for _, r := range s.insp.runs {
		if r.PlanID != p.ID || r.ID == seeded.ID {
			continue
		}
		if got == nil || r.ID > got.ID {
			cp := *r
			got = &cp
		}
	}
	if got == nil {
		t.Fatal("没有建出新的 run")
	}
	if got.Source != mechops.InspectionSourceH5Offline {
		t.Fatalf("落库的 source = %q, want %q（handler 必须强制）", got.Source, mechops.InspectionSourceH5Offline)
	}
}

// ③ skipped_codes + 409 专属码
func TestH5MergeReturnsSkippedCodes(t *testing.T) {
	s := newH5FieldServer(t, "mechops_field", false, nil)
	run := s.seedRunningRun(t, []biz.CheckItem{
		{Code: "cam_online", Type: mechops.InspectionItemManual, Required: true},
		{Code: "fan_vibration", Type: mechops.InspectionItemManual, Required: true},
	})
	// 别人已经做过 cam_online。
	run.ResultsJSON = marshalJSONForTest(t, []biz.CheckResult{
		{Code: "cam_online", State: mechops.InspectionResultOK, Detail: "他做的"},
	})

	rec := s.send(t, http.MethodPost,
		"/v1/mechops/h5/inspection/runs/"+strconv.FormatUint(run.ID, 10)+"/results",
		`{"results":[{"code":"cam_online","state":"ok","detail":"我做的"},{"code":"fan_vibration","state":"ok"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("合并返回 %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body biz.InspectionMergeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出响应：%v", err)
	}
	if len(body.AppliedCodes) != 1 || body.AppliedCodes[0] != "fan_vibration" {
		t.Fatalf("applied_codes = %v, want [fan_vibration]", body.AppliedCodes)
	}
	if len(body.SkippedCodes) != 1 || body.SkippedCodes[0] != "cam_online" {
		t.Fatalf("skipped_codes = %v, want [cam_online]（少了它 H5 会把别人做的当成自己做的划掉）", body.SkippedCodes)
	}
	if body.State != mechops.InspectionCompleted || body.FinishedAt == nil {
		t.Fatalf("交完之后 = %+v, want completed 且带 finished_at", body)
	}
	// 别人的结论没被覆盖。
	stored := biz.ParseResults(s.insp.runs[run.ID].ResultsJSON)
	for _, r := range stored {
		if r.Code == "cam_online" && r.Detail != "他做的" {
			t.Fatalf("cam_online 被覆盖了：%+v", r)
		}
	}
}

// 两次 CAS 都落空 → 409 且用**专属码**：前端要靠它区分"等一下重试"与
// "这条 run 已交不进去、改为新建一条"。
func TestH5MergeConflictUsesItsOwnCode(t *testing.T) {
	s := newH5FieldServer(t, "mechops_field", false, func(r *routeInspectionRepo) biz.InspectionRepo {
		return &alwaysLostCASRepo{routeInspectionRepo: r}
	})
	run := s.seedRunningRun(t, []biz.CheckItem{
		{Code: "cam_online", Type: mechops.InspectionItemManual, Required: true},
	})

	rec := s.send(t, http.MethodPost,
		"/v1/mechops/h5/inspection/runs/"+strconv.FormatUint(run.ID, 10)+"/results",
		`{"results":[{"code":"cam_online","state":"ok"}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("两次 CAS 落空返回 %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出错误体：%v", err)
	}
	if body.Code != "mechops.inspection_concurrent_submit" {
		t.Fatalf("code = %q, want mechops.inspection_concurrent_submit（通用 conflict 会让前端误建重复 run）", body.Code)
	}
	if body.Details["retryable"] != true {
		t.Fatalf("details = %+v, want retryable=true", body.Details)
	}
}

// ⑤ 任务包：一次往返给 plans + runs
func TestH5InspectionTasksCarriesPlansAndRuns(t *testing.T) {
	s := newH5FieldServer(t, "mechops_field", false, nil)
	run := s.seedRunningRun(t, []biz.CheckItem{
		{Code: "cam_online", Type: mechops.InspectionItemManual, Required: true},
	})

	rec := s.send(t, http.MethodGet, "/v1/mechops/h5/inspection/tasks", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tasks 返回 %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body biz.H5InspectionTasks
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出响应：%v", err)
	}
	if len(body.Plans) != 1 || body.Plans[0].PlanCode != "TUN-A-DAILY" {
		t.Fatalf("plans = %+v, want 一份启用的计划（含 check_items）", body.Plans)
	}
	if len(body.Plans[0].CheckItems) != 1 {
		t.Fatalf("plans[0].check_items = %+v, want 解析后的检查项（离线缓存要它执行）", body.Plans[0].CheckItems)
	}
	if body.PlansVersion == nil {
		t.Fatal("plans_version 缺失：H5 靠它做集合级变更检测")
	}
	if len(body.Runs) != 1 || body.Runs[0].ID != run.ID {
		t.Fatalf("runs = %+v, want 今日 running 的那一条", body.Runs)
	}
}

// 领件：H5 与 PC 同一条用例，领完水位真的减了（不是只回了个 200）。
func TestH5PartIssueDeductsStock(t *testing.T) {
	// superuser=true 只为绕过 requireDomain：测试环境没有 IAM 端口，sc.Domains
	// 恒为空，非 superuser 会在这里 403（与 T-37 的 stockServer 同一处理）。
	//
	// T-51：IsFieldScope() 走**单值回落** —— 测试构造的 Scope 没有 MechopsRoles，
	// 而 tenant 里的角色是 mechops_field，于是 fieldDoms() 返回 all=true，
	// IsFieldScope() 与 RoleIn(dom) 都判成 F。所以"F 只能领自己的单"这条既没被
	// 绕过，也没因为多中心改造而改变行为。
	s := newH5FieldServer(t, "mechops_field", true, nil)
	// 领件要一张能领的工单：现场技师（F）只能领派给自己的单。
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Title: "摄像机不亮", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: func() *uint64 { v := uint64(4242); return &v }(),
	})

	rec := s.send(t, http.MethodPost, "/v1/mechops/h5/orders/1/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":2}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("H5 领件返回 %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if lv := s.stock.level(7, 3); lv == nil || lv.Qty != 3 {
		t.Fatalf("领 2 个之后水位 = %+v, want qty=3", lv)
	}
}

var _ = errs.ErrConflict

// ListOrders 让 /h5/orders 的行为可测（原 fake 只实现了领件链路用到的那几个
// 方法）。**F 的过滤按 q.AssigneeID 走**：这与 PC 是同一条用例同一条谓词。
func (f *routeOrderRepo) ListOrders(_ context.Context, q biz.ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	out := make([]*mechops.WorkOrder, 0, len(f.orders))
	for _, o := range f.orders {
		if q.AssigneeID != 0 && (o.AssigneeID == nil || *o.AssigneeID != q.AssigneeID) {
			continue
		}
		if q.Status != "" && o.Status != q.Status {
			continue
		}
		out = append(out, o)
	}
	return out, int64(len(out)), nil
}

// 领件页的工单来源：F 只看到派给自己的单，且响应带 status 与 section_code
// —— 那两个字段是领件页的前置条件（已取消不能领、库位要同中心）。
func TestH5OrdersIsFieldScopedAndCarriesThePreconditions(t *testing.T) {
	s := newH5FieldServer(t, "mechops_field", false, nil)
	mine := uint64(4242)
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-MINE", Title: "我的单", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: &mine,
	})
	other := uint64(9999)
	s.orders.add(&mechops.WorkOrder{
		ID: 2, OrderNo: "WO-OTHER", Title: "别人的单", Status: mechops.OrderProcessing,
		SectionCode: "S02", Dom: "dom:2", AssigneeID: &other,
	})

	rec := s.send(t, http.MethodGet, "/v1/mechops/h5/orders", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("h5 orders 返回 %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出响应：%v", err)
	}
	if body.Total != 1 || len(body.Items) != 1 {
		t.Fatalf("items = %+v, want 只有派给我的一张（F 的行级过滤在用例里）", body.Items)
	}
	item := body.Items[0]
	if item["order_no"] != "WO-MINE" {
		t.Fatalf("item = %+v, want WO-MINE", item)
	}
	for _, key := range []string{"status", "section_code"} {
		if _, ok := item[key]; !ok {
			t.Fatalf("响应缺 %q：领件页靠它判断「能不能领」与「库位是否同中心」", key)
		}
	}
}

// R4（T-43）：PC 入口的 source 由**路由组**决定，客户端传什么都不看。
//
// 一个调用方可以在 PC 上自称 `h5_offline` —— 那会让"只交一部分、保持 running"
// 变成 PC 也能用的语义，而报表从此分不清"计划巡检"与"现场自主"。收口在 handler：
// PC 组强制 manual，H5 组强制 h5_offline（后者有 TestH5CreateRunForcesOfflineSource）。
func TestPCCreateForcesManualSource(t *testing.T) {
	s := newH5FieldServer(t, "mechops_field", true, nil)
	p := s.seedRunningRun(t, []biz.CheckItem{
		{Code: "cam_online", Type: mechops.InspectionItemManual, Required: true},
	})

	rec := s.sendOn(s.pc, http.MethodPost, "/v1/mechops/inspection/runs",
		`{"plan_id":`+strconv.FormatUint(p.ID, 10)+`,"source":"h5_offline","results":[{"code":"cam_online","state":"ok"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PC 建 run 返回 %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	// 种子里那条是 scheduler；本次建出来的那条必须是 manual（不是请求体里的 h5_offline）。
	var created *mechops.InspectionRun
	for _, r := range s.insp.runs {
		if r.PlanID != p.ID {
			continue
		}
		if r.Source == mechops.InspectionSourceH5Offline {
			t.Fatalf("PC 入口把 h5_offline 落库了：客户端不该能选 source（run=%s）", r.RunCode)
		}
		if r.Source == mechops.InspectionSourceManual && (created == nil || r.ID > created.ID) {
			created = r
		}
	}
	if created == nil {
		t.Fatalf("没有建出 manual 的 run：runs=%d", len(s.insp.runs))
	}
}
