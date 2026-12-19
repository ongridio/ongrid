package mechops

// ---------------------------------------------------------------------------
// T-18 验收：GET /v1/mechops/symptoms/shadow 的路由、权限、参数校验与空表分支。
//
// 用真实 chi 路由复刻 cmd/ongrid/http.go 的装配方式（PC 组 + obj:act guard），
// 断言四件在生产上会真出错的事：
//
//	① 空表 → 200，convergence.incidents==0，数组是 [] 而不是 null，
//	   且响应里**没有** {items,total} 信封（报表结构，不是列表结构）
//	② 无 alerts:list 的角色 → 403 mechops.forbidden
//	③ 窗口 200h → 400 mechops.invalid_argument；group_by 非法 → 400
//	④ 路由挂在 Register（PC 组）而不是 RegisterH5
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// routeSymptomRepo 是 server 包自带的最小 fake（server 不能 import biz 的测试
// 文件）。只实现影子报表要用的 ScanShadow；补写方法留给"被调到就 panic"的
// 嵌入接口，避免测试在无意间依赖它们。
type routeSymptomRepo struct {
	biz.SymptomRepo
	rows  []biz.ShadowRow
	total int64
	// formal 是正式口径（事实）的原料：真的落库的症状与它们绑定的证据。
	formal []biz.ConvergenceRow
	err    error
}

func (f *routeSymptomRepo) ScanShadow(_ context.Context, _ biz.ShadowQuery) ([]biz.ShadowRow, int64, error) {
	if f.err != nil {
		return nil, 0, f.err
	}
	total := f.total
	if total == 0 {
		total = int64(len(f.rows))
	}
	return f.rows, total, nil
}

// ScanSymptomConvergence / CountOpenSymptoms 是 T-18 正式版加的端口方法。
//
// 报表末尾现在多一段 formal（正式口径），所以这两个方法必须存在：不实现的话
// 嵌在 struct 里的 nil 接口会在调用时 panic，红的是一个看不懂的栈。它们返回
// "窗口内还没有症状行"这一诚实答案，让影子口径的用例继续只断言影子。
func (f *routeSymptomRepo) ScanSymptomConvergence(_ context.Context, _ biz.ConvergenceQuery) ([]biz.ConvergenceRow, error) {
	return f.formal, nil
}

func (f *routeSymptomRepo) CountOpenSymptoms(_ context.Context) (int, error) { return 0, nil }

// shadowTestBase 是固定的窗口基准（UTC），避免用例随机器时间漂移。
var shadowTestBase = time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

type symptomServer struct {
	router chi.Router
	repo   *routeSymptomRepo
}

func withSymptomRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "op@example.test", Role: role,
			})
			next.ServeHTTP(w, r)
		})
	}
}

func newSymptomServer(t *testing.T, role string, repo *routeSymptomRepo) *symptomServer {
	t.Helper()
	domain := biz.New(biz.Options{Symptoms: repo})
	handler := New(svc.New(domain, nil))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withSymptomRole(role))
	handler.Register(router)
	return &symptomServer{router: router, repo: repo}
}

func (s *symptomServer) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// shadowResponse 是测试用的响应投影（只解出断言要用的字段）。
type shadowResponse struct {
	Window struct {
		BucketSeconds    int  `json:"bucket_seconds"`
		ScannedIncidents int  `json:"scanned_incidents"`
		Truncated        bool `json:"truncated"`
	} `json:"window"`
	Convergence struct {
		OverallRatio   float64  `json:"overall_ratio"`
		FaScopedRatio  *float64 `json:"fa_scoped_ratio"`
		Incidents      int      `json:"incidents"`
		Groups         int      `json:"groups"`
		FaAttributed   int      `json:"fa_attributed"`
		FaUnattributed int      `json:"fa_unattributed"`
		Target         float64  `json:"target"`
		MeetsTarget    bool     `json:"meets_target"`
	} `json:"convergence"`
	P1 struct {
		GroupsWithP1   int    `json:"groups_with_p1"`
		Deferred       bool   `json:"deferred"`
		FormalBehavior string `json:"formal_behavior"`
	} `json:"p1"`
	ByWindow   []biz.WindowBucketRow `json:"by_window"`
	ByFA       []biz.FaGroupRow      `json:"by_fa"`
	ByFamily   []biz.FamilyGroupRow  `json:"by_family"`
	TopGroups  []biz.GroupPreview    `json:"top_groups"`
	Unassigned biz.Unassigned        `json:"unassigned"`
	GoLive     biz.GoLiveReadiness   `json:"go_live"`
	Truncated  bool                  `json:"truncated"`
	Notes      []string              `json:"notes"`
}

// ---------------------------------------------------------------------------
// ① 空表
// ---------------------------------------------------------------------------

func TestSymptomShadowReturnsEmptyReportOnEmptyTable(t *testing.T) {
	s := newSymptomServer(t, "admin", &routeSymptomRepo{})
	rec := s.get(t, "/v1/mechops/symptoms/shadow")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body shadowResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if body.Convergence.Incidents != 0 || body.Convergence.Groups != 0 {
		t.Fatalf("incidents/groups = %d/%d, want 0/0", body.Convergence.Incidents, body.Convergence.Groups)
	}
	if body.Convergence.OverallRatio != 0 {
		t.Fatalf("overall_ratio = %v, want 0", body.Convergence.OverallRatio)
	}
	// 没有可归因样本时 fa_scoped_ratio 是 null，不是 0。
	if body.Convergence.FaScopedRatio != nil {
		t.Fatalf("fa_scoped_ratio = %v, want null", *body.Convergence.FaScopedRatio)
	}
	if body.Convergence.Target != biz.ConvergenceTarget {
		t.Fatalf("target = %v, want %v", body.Convergence.Target, biz.ConvergenceTarget)
	}
	if body.Window.BucketSeconds != biz.SymptomWindowSeconds {
		t.Fatalf("bucket_seconds = %d, want %d", body.Window.BucketSeconds, biz.SymptomWindowSeconds)
	}
	// 数组必须是 []（不是 null）：前端拿 null 会崩。
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	for _, key := range []string{"by_window", "by_fa", "by_family", "top_groups", "notes"} {
		if string(raw[key]) == "null" {
			t.Fatalf("%s 是 null，必须是 []", key)
		}
	}
	// 响应里不能出现 {items,total} 信封。
	for _, banned := range []string{"items", "total"} {
		if _, ok := raw[banned]; ok {
			t.Fatalf("报表响应不该有 %q 字段（用报表结构，不是 {items,total}）", banned)
		}
	}
	if len(body.Notes) == 0 {
		t.Fatal("notes 必须声明口径")
	}
	if body.GoLive.Ready {
		t.Fatal("空表不该 go_live ready")
	}
}

// TestSymptomShadowReportsSixToOne 用六条同 FA 同族的告警走完整链路。
func TestSymptomShadowReportsSixToOne(t *testing.T) {
	rows := make([]biz.ShadowRow, 0, 6)
	for i := uint64(0); i < 6; i++ {
		rows = append(rows, biz.ShadowRow{
			IncidentID:   9000 + i,
			FaID:         12,
			FaultFamily:  biz.FaultFamilyUnreachable,
			FirstFiredAt: shadowTestBase.Add(time.Duration(i) * time.Minute),
			LevelCode:    "P2",
			FaCode:       "S01-T1-LANE03",
		})
	}
	s := newSymptomServer(t, "admin", &routeSymptomRepo{rows: rows})
	rec := s.get(t, "/v1/mechops/symptoms/shadow")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body shadowResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Convergence.Groups != 1 {
		t.Fatalf("groups = %d, want 1", body.Convergence.Groups)
	}
	if body.Convergence.FaScopedRatio == nil || *body.Convergence.FaScopedRatio != 6 {
		t.Fatalf("fa_scoped_ratio = %v, want 6", body.Convergence.FaScopedRatio)
	}
	if !body.Convergence.MeetsTarget {
		t.Fatal("6:1 应达到验收口径")
	}
	if len(body.TopGroups) != 1 || len(body.TopGroups[0].IncidentIDs) != 6 {
		t.Fatalf("top_groups = %+v, want 1 组含 6 个 id", body.TopGroups)
	}
	if body.TopGroups[0].FaCode != "S01-T1-LANE03" {
		t.Fatalf("fa_code = %q, want S01-T1-LANE03", body.TopGroups[0].FaCode)
	}
}

// ---------------------------------------------------------------------------
// ② 权限
// ---------------------------------------------------------------------------

func TestSymptomShadowRequiresAlertsList(t *testing.T) {
	s := newSymptomServer(t, "guest", &routeSymptomRepo{})
	rec := s.get(t, "/v1/mechops/symptoms/shadow")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", body.Code)
	}
}

// ---------------------------------------------------------------------------
// ③ 参数校验
// ---------------------------------------------------------------------------

func TestSymptomShadowRejectsOversizedWindow(t *testing.T) {
	s := newSymptomServer(t, "admin", &routeSymptomRepo{})
	rec := s.get(t, "/v1/mechops/symptoms/shadow?from=2026-12-01T00:00:00Z&to=2026-12-09T08:00:00Z")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", body.Code)
	}
}

func TestSymptomShadowRejectsUnknownGroupBy(t *testing.T) {
	s := newSymptomServer(t, "admin", &routeSymptomRepo{})
	rec := s.get(t, "/v1/mechops/symptoms/shadow?group_by=nonsense")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", body.Code)
	}
}

func TestSymptomShadowRejectsBadLimitAndReversedWindow(t *testing.T) {
	s := newSymptomServer(t, "admin", &routeSymptomRepo{})
	for _, path := range []string{
		"/v1/mechops/symptoms/shadow?limit=0",
		"/v1/mechops/symptoms/shadow?limit=51",
		"/v1/mechops/symptoms/shadow?from=2026-12-12T10:00:00Z&to=2026-12-12T09:00:00Z",
		"/v1/mechops/symptoms/shadow?fa_id=abc",
	} {
		rec := s.get(t, path)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s → %d, want 400（body=%s）", path, rec.Code, rec.Body.String())
		}
	}
}

// TestSymptomShadowGroupBySelectsView 确认 group_by 只裁剪视图，不动核心数字。
func TestSymptomShadowGroupBySelectsView(t *testing.T) {
	rows := []biz.ShadowRow{{
		IncidentID: 1, FaID: 12, FaultFamily: biz.FaultFamilyUnreachable,
		FirstFiredAt: shadowTestBase, LevelCode: "P2", FaCode: "FA-12",
	}}
	s := newSymptomServer(t, "admin", &routeSymptomRepo{rows: rows})
	rec := s.get(t, "/v1/mechops/symptoms/shadow?group_by=fa")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body shadowResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.ByFA) != 1 {
		t.Fatalf("by_fa = %d 行, want 1", len(body.ByFA))
	}
	if len(body.ByWindow) != 0 || len(body.ByFamily) != 0 {
		t.Fatalf("by_window/by_family = %d/%d, want 0/0（group_by=fa）",
			len(body.ByWindow), len(body.ByFamily))
	}
	if body.Convergence.Incidents != 1 {
		t.Fatalf("convergence.incidents = %d, want 1（视图选择不影响核心数字）", body.Convergence.Incidents)
	}
}

// TestSymptomShadowNotWiredIs501 是"端口没接上报 not-wired"的 HTTP 面：501 而
// 不是 200 空报表（空报表看起来像"一切安静"）。
func TestSymptomShadowNotWiredIs501(t *testing.T) {
	domain := biz.New(biz.Options{}) // 没有 Symptoms
	handler := New(svc.New(domain, nil))
	router := chi.NewRouter()
	// 与 newSymptomServer 同样的装配（审计中间件负责建立 tenantctx 的槽位，
	// 少了它 Scope() 会直接 401，测的就不是 not-wired 了）。
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withSymptomRole("admin"))
	handler.Register(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/symptoms/shadow", nil))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.not_wired" {
		t.Fatalf("code = %q, want mechops.not_wired", body.Code)
	}
}

// TestParseShadowQueryKeepsCallerTimeBasis 是 QA 时区缺陷在 handler 层的回归。
//
// 两条断言：
//   - RFC3339 带偏移的入参**原样保留**（不许改写成 Z）；
//   - 不传 from/to 时默认窗口落在 time.Local —— 与 evaluator 写 first_fired_at
//     用的 time.Now() 同一基准，也与既有 parseWindow 一致。
//
// 背景：first_fired_at 是按进程本地时区写入的，SQLite 存的是带偏移的字符串，
// 窗口若被强制 UTC，比较会失配（实测本地区间 3 行、UTC 区间 0 行）。
func TestParseShadowQueryKeepsCallerTimeBasis(t *testing.T) {
	// ① 显式偏移必须保留（+08:00 在 query string 里要写成 %2B）。
	r := httptest.NewRequest(http.MethodGet,
		"/v1/mechops/symptoms/shadow?from=2026-12-12T00:00:00%2B08:00&to=2026-12-12T08:00:00%2B08:00", nil)
	q, err := parseShadowQuery(r)
	if err != nil {
		t.Fatalf("parseShadowQuery: %v", err)
	}
	if got := q.From.Format(time.RFC3339); got != "2026-12-12T00:00:00+08:00" {
		t.Fatalf("from = %s, want 2026-12-12T00:00:00+08:00（入参偏移必须原样保留）", got)
	}
	if got := q.To.Format(time.RFC3339); got != "2026-12-12T08:00:00+08:00" {
		t.Fatalf("to = %s, want 2026-12-12T08:00:00+08:00", got)
	}

	// ② 默认窗口用本地 now。
	q, err = parseShadowQuery(httptest.NewRequest(http.MethodGet, "/v1/mechops/symptoms/shadow", nil))
	if err != nil {
		t.Fatalf("parseShadowQuery(默认): %v", err)
	}
	if q.To.Location() != time.Local {
		t.Fatalf("默认 to 的基准 = %s, want time.Local（必须与 first_fired_at 的写入基准一致）",
			q.To.Location())
	}
	if q.From.Location() != time.Local {
		t.Fatalf("默认 from 的基准 = %s, want time.Local", q.From.Location())
	}
	if d := q.To.Sub(q.From); d != biz.ShadowDefaultWindow {
		t.Fatalf("默认窗口跨度 = %s, want %s", d, biz.ShadowDefaultWindow)
	}
}

// ---------------------------------------------------------------------------
// ④ 路由必须挂在 PC 组
// ---------------------------------------------------------------------------

func TestSymptomShadowRouteIsMountedOnThePCRouter(t *testing.T) {
	domain := biz.New(biz.Options{Symptoms: &routeSymptomRepo{}})
	h := New(svc.New(domain, nil))
	pc := chi.NewRouter()
	h.Register(pc)
	h5 := chi.NewRouter()
	h.RegisterH5(h5)

	walk := func(r chi.Router, method, path string) bool {
		found := false
		_ = chi.Walk(r, func(m, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if m == method && route == path {
				found = true
			}
			return nil
		})
		return found
	}
	if !walk(pc, http.MethodGet, "/v1/mechops/symptoms/shadow") {
		t.Fatal("GET /symptoms/shadow 必须挂在 PC 组（Register）")
	}
	if walk(h5, http.MethodGet, "/v1/mechops/symptoms/shadow") {
		t.Fatal("/symptoms/shadow 不该出现在 H5 组（H5 是现场端，没有这张表）")
	}
}
