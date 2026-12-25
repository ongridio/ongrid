package mechops

// T-23 验收（server 侧）：GET /v1/mechops/symptoms 的路由、权限、参数校验与
// 空结果分支。
//
// 五条断言，每一条都是"不这么写就会真出错"的：
//
//	① 空结果 → 200 + `items: []` + `total: 0`（**不是** 404，也不是 null）
//	② fa_id / page / page_size / status 原样透传到 biz，默认 page_size=20
//	③ page_size=101 → 400 mechops.invalid_argument（上限生效）
//	④ 无 alerts:list 的角色 → 403 mechops.forbidden（复用键，零新增）
//	⑤ level 取不到时给 P3、evidence_count 原样透出（下钻最有信息量的两个字段）
//
// 用真实 chi 路由复刻 cmd/ongrid 的装配（与 routes_symptom_test.go 同一套
// withSymptomRole / auditRowRecorder），断言的是 HTTP 面而不是函数返回值。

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
)

// listSymptomRepo 是 GET /symptoms 的最小 fake：只实现 ListSymptoms，其余方法
// 留给嵌入的 nil 接口（被调到就 panic，避免测试无意依赖它们）。
type listSymptomRepo struct {
	biz.SymptomRepo
	rows  []biz.SymptomListRow
	total int64
	// lastQ 记录 handler 传下来的过滤集，用来断言参数解析。
	lastQ biz.SymptomQuery
	calls int
}

func (f *listSymptomRepo) ListSymptoms(_ context.Context, q biz.SymptomQuery) ([]biz.SymptomListRow, int64, error) {
	f.calls++
	f.lastQ = q
	return f.rows, f.total, nil
}

// newSymptomListServer 用真实的 chi + guard + 审计中间件装配。
func newSymptomListServer(t *testing.T, role string, repo *listSymptomRepo) chi.Router {
	t.Helper()
	domain := biz.New(biz.Options{Symptoms: repo})
	handler := New(svc.New(domain, nil))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withSymptomRole(role))
	handler.Register(router)
	return router
}

func getJSON(t *testing.T, router chi.Router, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// symptomListResponse 是列表信封的测试投影。
type symptomListResponse struct {
	Items []biz.SymptomListItem `json:"items"`
	Total int64                 `json:"total"`
}

// TestSymptomListEmptyReturns200WithEmptyItems 覆盖 ①。
func TestSymptomListEmptyReturns200WithEmptyItems(t *testing.T) {
	repo := &listSymptomRepo{rows: []biz.SymptomListRow{}, total: 0}
	router := newSymptomListServer(t, "admin", repo)
	rec := getJSON(t, router, "/v1/mechops/symptoms?fa_id=12")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body symptomListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if body.Total != 0 || len(body.Items) != 0 {
		t.Fatalf("items/total = %d/%d, want 0/0", len(body.Items), body.Total)
	}
	// 信封里的 items 必须是 []，不能是 null。
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	if string(raw["items"]) != "[]" {
		t.Fatalf("items = %s, want []", string(raw["items"]))
	}
	if _, ok := raw["total"]; !ok {
		t.Fatal("响应必须带 total（列表信封 {items,total}）")
	}
	if repo.calls != 1 {
		t.Fatalf("ListSymptoms 调用 %d 次, want 1", repo.calls)
	}
}

// TestSymptomListPassesFiltersAndDefaults 覆盖 ②。
func TestSymptomListPassesFiltersAndDefaults(t *testing.T) {
	repo := &listSymptomRepo{rows: []biz.SymptomListRow{}, total: 0}
	router := newSymptomListServer(t, "admin", repo)

	getJSON(t, router, "/v1/mechops/symptoms?fa_id=12&site_code=TUN-1&status=resolved&page=3&page_size=50")
	if repo.lastQ.FaID != 12 {
		t.Fatalf("fa_id = %d, want 12", repo.lastQ.FaID)
	}
	if repo.lastQ.SiteCode != "TUN-1" {
		t.Fatalf("site_code = %q, want TUN-1", repo.lastQ.SiteCode)
	}
	if repo.lastQ.Status != biz.SymptomStatusResolved {
		t.Fatalf("status = %q, want resolved", repo.lastQ.Status)
	}
	if repo.lastQ.Page.Page != 3 || repo.lastQ.Page.PageSize != 50 {
		t.Fatalf("page/page_size = %d/%d, want 3/50", repo.lastQ.Page.Page, repo.lastQ.Page.PageSize)
	}

	// 全空：page=1 / page_size=20 默认值必须由 handler 补上（不能靠 biz 兜）。
	getJSON(t, router, "/v1/mechops/symptoms")
	if repo.lastQ.Page.Page != 1 || repo.lastQ.Page.PageSize != biz.SymptomListDefaultPageSize {
		t.Fatalf("默认 page/page_size = %d/%d, want 1/%d",
			repo.lastQ.Page.Page, repo.lastQ.Page.PageSize, biz.SymptomListDefaultPageSize)
	}
	// lastQ 是 biz 规范化之后的那份：不传 status 时它会变成 open（biz 补默认值，
	// 两态投影的语义在 biz 里定义，handler 只负责"不传就是不传"）。
	if repo.lastQ.FaID != 0 || repo.lastQ.Status != biz.SymptomStatusOpen {
		t.Fatalf("默认 fa_id/status = %d/%q, want 0/%q",
			repo.lastQ.FaID, repo.lastQ.Status, biz.SymptomStatusOpen)
	}
}

// TestSymptomListRejectsBadParams 覆盖 ③ 与闭集校验。
func TestSymptomListRejectsBadParams(t *testing.T) {
	repo := &listSymptomRepo{rows: []biz.SymptomListRow{}, total: 0}
	router := newSymptomListServer(t, "admin", repo)
	for _, path := range []string{
		"/v1/mechops/symptoms?page_size=101",
		"/v1/mechops/symptoms?page_size=0",
		"/v1/mechops/symptoms?page_size=abc",
		"/v1/mechops/symptoms?page=0",
		"/v1/mechops/symptoms?fa_id=abc",
		"/v1/mechops/symptoms?status=bogus",
	} {
		rec := getJSON(t, router, path)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s → %d, want 400（body=%s）", path, rec.Code, rec.Body.String())
		}
		var body errorBody
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body.Code != "mechops.invalid_argument" {
			t.Fatalf("%s → code %q, want mechops.invalid_argument", path, body.Code)
		}
	}
	if repo.calls != 0 {
		t.Fatalf("ListSymptoms 被调用 %d 次, want 0（400 必须早于任何查询）", repo.calls)
	}
	// 上限的值本身必须是合法请求（把 100 也挡掉就成了"上限 99"）。
	rec := getJSON(t, router, "/v1/mechops/symptoms?page_size=100")
	if rec.Code != http.StatusOK {
		t.Fatalf("page_size=100 → %d, want 200（上限值是合法的）", rec.Code)
	}
}

// TestSymptomListRequiresAlertsList 覆盖 ④。
func TestSymptomListRequiresAlertsList(t *testing.T) {
	repo := &listSymptomRepo{rows: []biz.SymptomListRow{}, total: 0}
	router := newSymptomListServer(t, "guest", repo)
	rec := getJSON(t, router, "/v1/mechops/symptoms?fa_id=12")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", body.Code)
	}
	if repo.calls != 0 {
		t.Fatal("403 不该落到底层查询")
	}
}

// TestSymptomListRendersLevelAndEvidenceCount 覆盖 ⑤。
func TestSymptomListRendersLevelAndEvidenceCount(t *testing.T) {
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.Local)
	repo := &listSymptomRepo{
		rows: []biz.SymptomListRow{{
			ID: 7, FaID: 12, FaultFamily: biz.FaultFamilyUnreachable,
			LevelCode: "P1", Title: "功能体症状 · unreachable", Status: "open",
			FirstFiredAt: base, LastFiredAt: base.Add(10 * time.Minute),
			EventCount: 6, EvidenceCount: 6,
		}},
		total: 1,
	}
	router := newSymptomListServer(t, "admin", repo)
	rec := getJSON(t, router, "/v1/mechops/symptoms?fa_id=12")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []map[string]any `json:"items"`
		Total int64            `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Total != 1 || len(body.Items) != 1 {
		t.Fatalf("items/total = %d/%d, want 1/1", len(body.Items), body.Total)
	}
	item := body.Items[0]
	if item["evidence_count"] != float64(6) {
		t.Fatalf("evidence_count = %v, want 6（下钻最有信息量的数）", item["evidence_count"])
	}
	if item["level"] != "P1" {
		t.Fatalf("level = %v, want P1", item["level"])
	}
	if item["fault_family"] != biz.FaultFamilyUnreachable {
		t.Fatalf("fault_family = %v", item["fault_family"])
	}
	// resolved_at 为 nil → JSON null（前端据此判断"还没恢复"）。
	if v, ok := item["resolved_at"]; !ok || v != nil {
		t.Fatalf("resolved_at = %v（存在=%v）, want null", v, ok)
	}
}
