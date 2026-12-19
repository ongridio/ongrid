package mechops

// ---------------------------------------------------------------------------
// T-34 验收（五）：HTTP 层（6 条路由）
//
// 用一个真实的 chi 路由复刻 cmd/ongrid/http.go 的装配方式（PC 组 + obj:act
// guard），断言的是**只有 HTTP 层能证明**的六件事：
//
//	① cron 非法 → 400 `mechops.invalid_argument`（写入时拦住第一道）
//	② scope 全空 → 400，错误正文含 `mechops.empty_scope`
//	③ `dry_run=false` → 400，错误正文含 `mechops.write_verify_locked`
//	④ 列表**不含 `report_md`**（T-35 的验收原文）
//	⑤ `/inspection/runs/{id}/report` 不会被 `/inspection/runs` 吃掉
//	⑥ 权限：V 能读（list）不能写，F 两个都能，未知角色两个都不能
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// ---------------------------------------------------------------------------
// fakes（server 包不能 import biz 的 test 文件，所以自带一份最小的）
// ---------------------------------------------------------------------------

// inspectionQuietLogger 让用例的日志只留 Error（ScanInspection 每拍都会打
// Warn，跑测试时会淹掉真正的断言失败）。
func inspectionQuietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

type routeInspectionRepo struct {
	biz.InspectionRepo
	plans   map[uint64]*mechops.InspectionPlan
	runs    map[uint64]*mechops.InspectionRun
	nextID  uint64
	nextRun uint64
}

func newRouteInspectionRepo() *routeInspectionRepo {
	return &routeInspectionRepo{
		plans: map[uint64]*mechops.InspectionPlan{}, runs: map[uint64]*mechops.InspectionRun{},
		nextID: 1, nextRun: 1,
	}
}

func (f *routeInspectionRepo) CreatePlan(_ context.Context, p *mechops.InspectionPlan) error {
	for _, row := range f.plans {
		if row.PlanCode == p.PlanCode {
			return fmt.Errorf("%w: plan code", errs.ErrConflict)
		}
	}
	p.ID = f.nextID
	f.nextID++
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	f.plans[p.ID] = p
	return nil
}

func (f *routeInspectionRepo) UpdatePlan(_ context.Context, p *mechops.InspectionPlan) error {
	cur, ok := f.plans[p.ID]
	if !ok {
		return fmt.Errorf("%w: inspection plan", errs.ErrNotFound)
	}
	cur.Name, cur.CronSpec = p.Name, p.CronSpec
	cur.ScopeJSON, cur.CheckItemsJSON = p.ScopeJSON, p.CheckItemsJSON
	cur.Enabled, cur.WriteVerifyEnabled = p.Enabled, p.WriteVerifyEnabled
	cur.Dom = p.Dom // T-51 P1-3：dom 也在白名单里（store.UpdatePlan 同形）
	return nil
}

func (f *routeInspectionRepo) GetPlan(_ context.Context, id uint64) (*mechops.InspectionPlan, error) {
	if p, ok := f.plans[id]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, fmt.Errorf("%w: inspection plan", errs.ErrNotFound)
}

func (f *routeInspectionRepo) ListPlans(_ context.Context, q biz.InspectionPlanQuery) ([]*mechops.InspectionPlan, error) {
	out := make([]*mechops.InspectionPlan, 0, len(f.plans))
	for _, p := range f.plans {
		if q.Enabled != nil && p.Enabled != *q.Enabled {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func (f *routeInspectionRepo) ListEnabledPlans(_ context.Context) ([]*mechops.InspectionPlan, error) {
	out := make([]*mechops.InspectionPlan, 0, len(f.plans))
	for _, p := range f.plans {
		if p.Enabled {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *routeInspectionRepo) AdvancePlanSchedule(_ context.Context, planID uint64, at time.Time) error {
	if p, ok := f.plans[planID]; ok {
		if p.LastScheduledAt == nil || p.LastScheduledAt.Before(at) {
			stamp := at
			p.LastScheduledAt = &stamp
		}
	}
	return nil
}

func (f *routeInspectionRepo) CreateRun(_ context.Context, r *mechops.InspectionRun) error {
	for _, row := range f.runs {
		if row.RunCode == r.RunCode {
			return fmt.Errorf("%w: run code", errs.ErrConflict)
		}
		if r.ClientOpID != nil && row.ClientOpID != nil && *row.ClientOpID == *r.ClientOpID {
			return fmt.Errorf("%w: client op id", errs.ErrConflict)
		}
	}
	r.ID = f.nextRun
	f.nextRun++
	f.runs[r.ID] = r
	return nil
}

func (f *routeInspectionRepo) CreateScheduledRun(_ context.Context, r *mechops.InspectionRun, at time.Time) error {
	if err := f.CreateRun(context.Background(), r); err != nil {
		return err
	}
	return f.AdvancePlanSchedule(context.Background(), r.PlanID, at)
}

func (f *routeInspectionRepo) GetRun(_ context.Context, id uint64) (*mechops.InspectionRun, error) {
	if r, ok := f.runs[id]; ok {
		cp := *r
		return &cp, nil
	}
	return nil, fmt.Errorf("%w: inspection run", errs.ErrNotFound)
}

func (f *routeInspectionRepo) GetRunByClientOpID(_ context.Context, opID string) (*mechops.InspectionRun, error) {
	for _, r := range f.runs {
		if r.ClientOpID != nil && *r.ClientOpID == opID {
			cp := *r
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("%w: inspection run", errs.ErrNotFound)
}

func (f *routeInspectionRepo) ListRuns(_ context.Context, q biz.InspectionRunQuery) ([]*mechops.InspectionRun, int64, error) {
	out := make([]*mechops.InspectionRun, 0, len(f.runs))
	for _, r := range f.runs {
		if q.PlanID > 0 && r.PlanID != q.PlanID {
			continue
		}
		if q.State != "" && r.State != q.State {
			continue
		}
		out = append(out, r)
	}
	return out, int64(len(out)), nil
}

func (f *routeInspectionRepo) ReapStaleRunningRuns(_ context.Context, cutoff time.Time, reason string) (int64, error) {
	var n int64
	for _, r := range f.runs {
		if r.State != mechops.InspectionRunning || !r.StartedAt.Before(cutoff) {
			continue
		}
		r.State = mechops.InspectionAborted
		r.AbortReason = reason
		n++
	}
	return n, nil
}

// ---------------------------------------------------------------------------
// router
// ---------------------------------------------------------------------------

type inspectionServer struct {
	router chi.Router
	domain *biz.Service
	repo   *routeInspectionRepo
	audit  *auditRowRecorder
}

func withInspectionRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "op@example.test", Role: role,
			})
			next.ServeHTTP(w, r)
		})
	}
}

func newInspectionServer(t *testing.T, role string) *inspectionServer {
	t.Helper()
	repo := newRouteInspectionRepo()
	domain := biz.New(biz.Options{Inspections: repo, Log: inspectionQuietLogger()})
	// T-51 P1-3：计划与 run 都是**中心维度**的对象，零中心的调用者是
	// fail-closed（新建计划会 400「dom is required」）。所以夹具必须给一个真
	// 中心 —— 复用 routes_label_test.go 的 routeIAM（域解析返回固定 dom）。
	// 单中心 + 请求体不带 dom 时，create 自动派生为该中心（设计 §3.4）。
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}

	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withInspectionRole(role))
	handler.Register(router)
	return &inspectionServer{router: router, domain: domain, repo: repo, audit: recorder}
}

// seedPlan 直接往 fake 里塞一份可跑的计划（不经 HTTP，避免用例互相依赖）。
func (s *inspectionServer) seedPlan(code, scope, items string) *mechops.InspectionPlan {
	p := &mechops.InspectionPlan{
		PlanCode: code, Name: "计划 " + code, CronSpec: "0 9 * * *",
		ScopeJSON: scope, CheckItemsJSON: items, Enabled: true,
		Dom:       "dom:1", // T-51 P1-3：计划必有中心归属
		CreatedAt: time.Now().Add(-24 * time.Hour),
	}
	p.ID = s.repo.nextID
	s.repo.nextID++
	s.repo.plans[p.ID] = p
	return p
}

func (s *inspectionServer) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func (s *inspectionServer) send(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

const validItemsJSON = `[{"code":"cam_online","title":"摄像机在线","type":"metric","required":true,` +
	`"target":{"resource_type":"camera","metric_name":"online"}}]`
const validScopeJSON = `{"section_code":"TUN-A"}`

// ---------------------------------------------------------------------------
// ① cron 非法 → 400
// ---------------------------------------------------------------------------

func TestCreateInspectionPlanRejectsBadCronOverHTTP(t *testing.T) {
	s := newInspectionServer(t, "admin")
	rec := s.send(t, http.MethodPost, "/v1/mechops/inspection/plans",
		`{"plan_code":"P1","name":"坏 cron","cron_spec":"0 0 31 2 *","scope":`+validScopeJSON+
			`,"check_items":`+validItemsJSON+`}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d，want 400（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// 设计 §2.3 要求专用码 `mechops.invalid_cron`（不是公共的
	// `mechops.invalid_argument`）：前端据此直接把 cron 输入框高亮，而不必去读
	// error 文本才判断是哪个字段错了。这条断言同时守住 mapError 里的**顺序** ——
	// ErrInvalidCron 的分支必须排在 errs.ErrInvalid 之前。
	if body.Code != "mechops.invalid_cron" {
		t.Fatalf("code = %q，want mechops.invalid_cron（设计 §2.3）", body.Code)
	}
	if len(s.repo.plans) != 0 {
		t.Fatalf("被拒绝的请求不该建计划，got %d", len(s.repo.plans))
	}
}

// ---------------------------------------------------------------------------
// ② scope 全空 → 400 `mechops.empty_scope`
// ---------------------------------------------------------------------------

func TestCreateInspectionPlanRejectsEmptyScopeOverHTTP(t *testing.T) {
	s := newInspectionServer(t, "admin")
	rec := s.send(t, http.MethodPost, "/v1/mechops/inspection/plans",
		`{"plan_code":"P1","name":"空范围","cron_spec":"0 9 * * *","scope":{},`+
			`"check_items":`+validItemsJSON+`}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d，want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mechops.empty_scope") {
		t.Fatalf("错误正文必须含 mechops.empty_scope（前端据此提示「至少选一个范围」）：%s", rec.Body.String())
	}
}

func TestCreateInspectionPlanSucceedsAndAudits(t *testing.T) {
	s := newInspectionServer(t, "section") // S 是本任务新给 write 的角色
	rec := s.send(t, http.MethodPost, "/v1/mechops/inspection/plans",
		`{"plan_code":"TUN-A-DAILY","name":"隧道A日巡","cron_spec":"0 9 * * *","scope":`+
			validScopeJSON+`,"check_items":`+validItemsJSON+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，want 200（body=%s；S 拿到 write 是 T-34 的验收项）", rec.Code, rec.Body.String())
	}
	var view biz.InspectionPlanView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.WriteVerifyEnabled {
		t.Fatal("write_verify_enabled 缺省必须是 false")
	}
	if !view.Enabled || !view.Runnable {
		t.Fatalf("新建计划应 enabled+runnable：%+v", view)
	}
	if view.NextFireAt == nil {
		t.Fatal("可跑的计划应给出 next_fire_at")
	}
	// 审计：动作必须是 mechops_inspection_plan_create（谁能编计划要看得到）。
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != "mechops_inspection_plan_create" {
		t.Fatalf("审计行错：%+v", s.audit.rows)
	}
}

// ---------------------------------------------------------------------------
// ③ dry_run=false → 400 `mechops.write_verify_locked`
// ---------------------------------------------------------------------------

func TestCreateInspectionRunRejectsDryRunFalseOverHTTP(t *testing.T) {
	s := newInspectionServer(t, "admin")
	plan := s.seedPlan("PLAN-1", validScopeJSON, validItemsJSON)

	rec := s.send(t, http.MethodPost, "/v1/mechops/inspection/runs",
		fmt.Sprintf(`{"plan_id":%d,"dry_run":false,"results":[{"code":"cam_online","state":"ok"}]}`, plan.ID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d，want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mechops.write_verify_locked") {
		t.Fatalf("错误正文必须含 mechops.write_verify_locked（第一道锁）：%s", rec.Body.String())
	}
	if len(s.repo.runs) != 0 {
		t.Fatalf("被 400 挡住的请求不该建 run，got %d", len(s.repo.runs))
	}
}

func TestCreateInspectionRunSucceedsAndIsIdempotent(t *testing.T) {
	s := newInspectionServer(t, "mechops_field")
	plan := s.seedPlan("PLAN-1", validScopeJSON, validItemsJSON)

	body := fmt.Sprintf(`{"plan_id":%d,"source":"h5_offline","client_op_id":"op-7",`+
		`"results":[{"code":"cam_online","state":"abnormal","detail":"3 号机离线"}]}`, plan.ID)
	first := s.send(t, http.MethodPost, "/v1/mechops/inspection/runs", body)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d，want 200（body=%s）", first.Code, first.Body.String())
	}
	var run biz.InspectionRunView
	if err := json.Unmarshal(first.Body.Bytes(), &run); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if run.State != mechops.InspectionAbnormal {
		t.Fatalf("state = %q，want abnormal（发现异常 ≠ 失败）", run.State)
	}
	if !run.DryRun {
		t.Fatal("dry_run 缺省必须是 true")
	}

	// 补传重放：**200 且返回既有 run**（不是 409）。
	second := s.send(t, http.MethodPost, "/v1/mechops/inspection/runs", body)
	if second.Code != http.StatusOK {
		t.Fatalf("重放必须 200（不是 409），got %d（body=%s）", second.Code, second.Body.String())
	}
	var again biz.InspectionRunView
	if err := json.Unmarshal(second.Body.Bytes(), &again); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if again.ID != run.ID {
		t.Fatalf("必须返回既有 run：first=%d second=%d", run.ID, again.ID)
	}
	if len(s.repo.runs) != 1 {
		t.Fatalf("库里 run 数 = %d，want 1", len(s.repo.runs))
	}
}

// ---------------------------------------------------------------------------
// ④ 列表不含 report_md
// ---------------------------------------------------------------------------

func TestListInspectionRunsOmitsReportMdOverHTTP(t *testing.T) {
	s := newInspectionServer(t, "viewer") // V 只有 list
	plan := s.seedPlan("PLAN-1", validScopeJSON, validItemsJSON)

	// 直接塞一条带正文的 run（POST 需要 write，V 没有）。
	s.repo.runs[1] = &mechops.InspectionRun{
		ID: 1, RunCode: "IR-1", PlanID: plan.ID, Source: mechops.InspectionSourceScheduler,
		State: mechops.InspectionCompleted, DryRun: true, StartedAt: time.Now(),
		ResultsJSON: `[{"code":"cam_online","state":"ok"}]`,
		ReportMd:    "# 这是正文，列表里不许出现",
	}
	s.repo.nextRun = 2

	rec := s.get(t, "/v1/mechops/inspection/runs")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "report_md") ||
		strings.Contains(rec.Body.String(), "这是正文") {
		t.Fatalf("列表响应**不许**包含 report_md：%s", rec.Body.String())
	}
	var body struct {
		Items []biz.InspectionRunView `json:"items"`
		Total int                     `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Total != 1 || len(body.Items) != 1 {
		t.Fatalf("列表 = %d / total %d", len(body.Items), body.Total)
	}
	if body.Items[0].PlanCode != "PLAN-1" {
		t.Fatalf("plan_code 应被填上：%+v", body.Items[0])
	}
}

// ---------------------------------------------------------------------------
// ⑤ 报告端点不被列表端点吃掉
// ---------------------------------------------------------------------------

func TestInspectionReportEndpoint(t *testing.T) {
	s := newInspectionServer(t, "viewer")
	plan := s.seedPlan("PLAN-1", validScopeJSON, validItemsJSON)
	s.repo.runs[1] = &mechops.InspectionRun{
		ID: 1, RunCode: "IR-1", PlanID: plan.ID, Source: mechops.InspectionSourceScheduler,
		State: mechops.InspectionCompleted, DryRun: true, StartedAt: time.Now(),
		ResultsJSON: `[]`, ReportMd: "# 巡检报告正文",
	}
	s.repo.nextRun = 2

	rec := s.get(t, "/v1/mechops/inspection/runs/1/report")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，want 200（报告路由被 /inspection/runs 吃掉了？body=%s）", rec.Code, rec.Body.String())
	}
	var report biz.InspectionReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if report.ReportMd != "# 巡检报告正文" || report.RunCode != "IR-1" {
		t.Fatalf("报告正文错：%+v", report)
	}

	// 不存在的 run → 404（不是 500）。
	if rec := s.get(t, "/v1/mechops/inspection/runs/999/report"); rec.Code != http.StatusNotFound {
		t.Fatalf("未知 run 应 404，got %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestInspectionRoutesAreMountedOnThePCRouter 钉住六条路由都在 PC 组，
// 且 `/inspection/runs/{id}/report` 与 `/inspection/runs` 各自命中自己。
func TestInspectionRoutesAreMountedOnThePCRouter(t *testing.T) {
	domain := biz.New(biz.Options{Inspections: newRouteInspectionRepo(), Log: inspectionQuietLogger()})
	h := New(svc.New(domain, nil))

	pc := chi.NewRouter()
	h.Register(pc)
	h5 := chi.NewRouter()
	h.RegisterH5(h5)

	routes := map[string]bool{}
	_ = chi.Walk(pc, func(m, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[m+" "+route] = true
		return nil
	})
	want := []string{
		"GET /v1/mechops/inspection/plans",
		"POST /v1/mechops/inspection/plans",
		"PATCH /v1/mechops/inspection/plans/{id}",
		"GET /v1/mechops/inspection/runs",
		"POST /v1/mechops/inspection/runs",
		"GET /v1/mechops/inspection/runs/{id}/report",
		// T-35：失败项转单。链在 /inspection 下，但建的是工单，权限键是
		// orders:write —— 所以它既要在巡检组里出现，也要在 H5 组里**不**出现。
		"POST /v1/mechops/inspection/runs/{id}/orders",
	}
	for _, key := range want {
		if !routes[key] {
			t.Fatalf("缺路由 %s（PC 组现有 %d 条）", key, len(routes))
		}
	}

	h5Routes := map[string]bool{}
	_ = chi.Walk(h5, func(m, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		h5Routes[m+" "+route] = true
		return nil
	})
	for _, key := range want {
		if h5Routes[key] {
			t.Fatalf("巡检路由 %s 不该挂在 H5 组（H5 的巡检入口由 T-39 承接）", key)
		}
	}
}

// ---------------------------------------------------------------------------
// ⑥ 权限矩阵
// ---------------------------------------------------------------------------

func TestInspectionPermissionMatrix(t *testing.T) {
	cases := []struct {
		role      string
		canList   bool
		canWrite  bool
		roleLabel string
	}{
		{"admin", true, true, "A"},
		// PRD-001 §2.4 M5：D 拿「执行」⇒ inspection:write。旧值是 false（D 只能
		// 看计划不能交 run），本轮按说明书矩阵放开。
		{"operator", true, true, "O"},
		{"section", true, true, "S（计划的下发者）"},
		{"viewer", true, false, "V"},
		{"mechops_field", true, true, "F（执行巡检）"},
		{"guest", false, false, "未知角色 fail-closed"},
	}
	for _, c := range cases {
		t.Run(c.roleLabel, func(t *testing.T) {
			s := newInspectionServer(t, c.role)
			plan := s.seedPlan("PLAN-1", validScopeJSON, validItemsJSON)

			gotList := s.get(t, "/v1/mechops/inspection/plans").Code == http.StatusOK
			if gotList != c.canList {
				t.Fatalf("GET /plans = %v，want %v（role=%s）", gotList, c.canList, c.role)
			}
			body := fmt.Sprintf(`{"plan_id":%d,"results":[{"code":"cam_online","state":"ok"}]}`, plan.ID)
			gotWrite := s.send(t, http.MethodPost, "/v1/mechops/inspection/runs", body).Code == http.StatusOK
			if gotWrite != c.canWrite {
				t.Fatalf("POST /runs = %v，want %v（role=%s）", gotWrite, c.canWrite, c.role)
			}
		})
	}
}

// TestInspectionListIsTheOnlyNewPermissionKey 钉住 inspection 前缀的键面形状。
//
// 为什么不直接断言总量：那会把"以后再加键"变成一次无语义的改数字；
// 这里断言的是**语义**：inspection 前缀下恰好三个键，且没有多余的拆分品
// （没有 inspection:plan:write 之类）。
//
// T-51 把 T-34 时代的两个键变成三个：`inspection:plan` 是"编/启停计划"的独立
// 键（P0-1.2：F 必须没有它，否则现场能改计划）。这是本任务有意增加的那一个。
func TestInspectionListIsTheOnlyNewPermissionKey(t *testing.T) {
	var inspectionKeys []string
	for _, k := range biz.AllObjActs() {
		if strings.HasPrefix(k, "mechops:inspection:") {
			inspectionKeys = append(inspectionKeys, k)
		}
	}
	if len(inspectionKeys) != 3 {
		t.Fatalf("mechops:inspection:* = %v，want 恰好三个（list / write / plan）", inspectionKeys)
	}
	have := map[string]bool{}
	for _, k := range inspectionKeys {
		have[k] = true
	}
	if !have["mechops:inspection:list"] {
		t.Fatal("缺 mechops:inspection:list（本期唯一新增键）")
	}
	if !have["mechops:inspection:write"] {
		t.Fatal("mechops:inspection:write 是 T-24 的既有键，不许改掉")
	}
	// T-51：编计划是独立键（"S 有 / F 没有"由 biz 侧的矩阵断言守，这里只管键存在）。
	if !have["mechops:inspection:plan"] {
		t.Fatal("缺 mechops:inspection:plan（T-51 的拆键）")
	}
}

// TestCreateInspectionRunRapidResubmitsAllUnique 是 QA P1 的 HTTP 层回归。
//
// 场景就是设计要支持的"断网合并补传"：同一个计划、10 组、每组两条**不同**
// `client_op_id` 的补传连着发。全部必须 200，且 20 条 run 的 `run_code` 互不相同。
//
// 对旧实现（`now.Format("...000000000")`）这条**会红**：Windows 墙钟的量化台阶
// 约 512µs（QA 采样 20 万次，199998 次相邻结果相同），同一秒内的两次调用极容易
// 落在同一台阶 → 同一个 run_code → 第二条撞 uk_insp_run_code 回 409。
//
// 修法不是"就地再拼一次时间戳"，而是给 48 bit 随机后缀（见
// newInspectionRunCode 与 NewOrderNo 上方"编号唯一性有两条路"）：
// 唯一性由随机给，时间戳只负责"什么时候"。
func TestCreateInspectionRunRapidResubmitsAllUnique(t *testing.T) {
	s := newInspectionServer(t, "mechops_field")
	plan := s.seedPlan("PLAN-RAPID", validScopeJSON, validItemsJSON)

	codes := make(map[string]int, 20)
	for group := 0; group < 10; group++ {
		for leg := 0; leg < 2; leg++ {
			body := fmt.Sprintf(
				`{"plan_id":%d,"source":"h5_offline","client_op_id":"grp-%d-leg-%d",`+
					`"results":[{"code":"cam_online","state":"ok"}]}`, plan.ID, group, leg)
			rec := s.send(t, http.MethodPost, "/v1/mechops/inspection/runs", body)
			if rec.Code != http.StatusOK {
				t.Fatalf("第 %d 组第 %d 条补传 = %d，want 200（body=%s）——"+
					"同计划同时段的补传必须并存（设计 §7.2），409 等于主用例不可用",
					group, leg, rec.Code, rec.Body.String())
			}
			var run biz.InspectionRunView
			if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if prev, dup := codes[run.RunCode]; dup {
				t.Fatalf("run_code %q 重复（第 %d 组第 %d 条 与 第 %d 组第 %d 条）："+
					"库里有 uk_insp_run_code，重复即 409", run.RunCode, group, leg, prev/2, prev%2)
			}
			codes[run.RunCode] = group*2 + leg
		}
	}
	if len(codes) != 20 {
		t.Fatalf("20 条补传只得到 %d 个不同 run_code", len(codes))
	}
	if len(s.repo.runs) != 20 {
		t.Fatalf("库里 run 数 = %d，want 20", len(s.repo.runs))
	}
	// 同一条 client_op_id 重放仍然是既有 run（幂等没有被唯一性修复破坏）。
	rec := s.send(t, http.MethodPost, "/v1/mechops/inspection/runs",
		fmt.Sprintf(`{"plan_id":%d,"source":"h5_offline","client_op_id":"grp-0-leg-0",`+
			`"results":[{"code":"cam_online","state":"ok"}]}`, plan.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("重放 = %d，want 200", rec.Code)
	}
	if len(s.repo.runs) != 20 {
		t.Fatalf("重放不该新建 run，库里 = %d", len(s.repo.runs))
	}
}
