package mechops

// T-18 正式版：`GET /alerts?parent_id=` 的过滤、边界与权限（T04 验收的 HTTP 面）。
//
// 四条必须成立的：
//	① `parent_id=<症状id>` → 只返回该症状的证据行（T-23 的现成下钻接口）
//	② 不传 / `parent_id=0` → **行集合与改动前一模一样**（决策 D-2：默认不隐藏
//	   证据行；本期不改前端，没有"展开证据"的入口，默认隐藏会让子告警彻底不可达）
//	③ `parent_id=abc` → 400 mechops.invalid_argument（早期失败，不能静默变成
//	   "不过滤"——运维会以为自己在看一个症状的证据，其实在看全部告警）
//	④ 权限键仍是 `mechops:alerts:list`（不新增端点、不新增权限键）
//
// 用真实的 chi 路由 + 真实 handler + 一个只实现 ListIncidents 的 fake 仓储：
// 这样断言的既包括参数解析，也包括"解析出来的值真的到了 biz"。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// routeListAlertRepo 只实现 ListIncidents：本文件的用例要断言的正是"query 里的
// parent_id 有没有被透传到仓储"，其余方法留给嵌入的 nil 接口。
//
// 名字带 List 前缀是为了避开 routes_label_test.go 里的 routeAlertRepo（同包，
// 那份只实现 GetIncident，服务的是标注链路的域校验）。
type routeListAlertRepo struct {
	biz.AlertRepo
	rows     []*biz.IncidentRow
	lastCall biz.IncidentQuery
	calls    int
}

func (f *routeListAlertRepo) ListIncidents(_ context.Context, q biz.IncidentQuery) ([]*biz.IncidentRow, int64, error) {
	f.calls++
	f.lastCall = q
	if q.ParentID == 0 {
		return f.rows, int64(len(f.rows)), nil
	}
	out := make([]*biz.IncidentRow, 0, len(f.rows))
	for _, row := range f.rows {
		if row.ParentID != nil && *row.ParentID == q.ParentID {
			out = append(out, row)
		}
	}
	return out, int64(len(out)), nil
}

// alertFilterSuite 是一次路由装配。
type alertFilterSuite struct {
	router chi.Router
	repo   *routeListAlertRepo
}

func newAlertFilterSuite(t *testing.T, role string, repo *routeListAlertRepo) *alertFilterSuite {
	t.Helper()
	domain := biz.New(biz.Options{Alerts: repo})
	handler := New(svc.New(domain, nil))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "op@example.test", Role: role,
			})
			next.ServeHTTP(w, r)
		})
	})
	handler.Register(router)
	return &alertFilterSuite{router: router, repo: repo}
}

func (s *alertFilterSuite) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// alertListResponse 是 {items,total} 信封（GET /alerts 的既有形状，本期不改）。
type alertListResponse struct {
	Items []struct {
		ID       uint64  `json:"id"`
		ParentID *uint64 `json:"parent_id"`
	} `json:"items"`
	Total int64 `json:"total"`
}

// alertFilterRows 造 1 条症状 + 6 条证据 + 1 条无关告警。
func alertFilterRows() []*biz.IncidentRow {
	const symptomID = 900
	rows := []*biz.IncidentRow{{
		ID: symptomID, Rule: biz.SymptomRuleKey, ScopeType: biz.SymptomScopeTypeFA,
		Status: "open", Title: "症状",
	}}
	for i := uint64(1); i <= 6; i++ {
		parent := uint64(symptomID)
		rows = append(rows, &biz.IncidentRow{
			ID: i, Rule: "mechops_server_unreachable", ScopeType: "resource",
			Status: "open", Title: "服务器不可达", ParentID: &parent,
		})
	}
	rows = append(rows, &biz.IncidentRow{
		ID: 50, Rule: "mechops_camera_offline", ScopeType: "resource",
		Status: "open", Title: "摄像机离线",
	})
	return rows
}

// TestListAlertsParentIDFilter 覆盖 ①：parent_id 下钻返回 6 条证据。
func TestListAlertsParentIDFilter(t *testing.T) {
	repo := &routeListAlertRepo{rows: alertFilterRows()}
	s := newAlertFilterSuite(t, "admin", repo)
	rec := s.get(t, "/v1/mechops/alerts?parent_id=900")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body alertListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Items) != 6 || body.Total != 6 {
		t.Fatalf("items=%d total=%d, want 6/6（只返回该症状的证据行）", len(body.Items), body.Total)
	}
	for _, item := range body.Items {
		if item.ParentID == nil || *item.ParentID != 900 {
			t.Fatalf("item %d 的 parent_id = %v, want 900", item.ID, item.ParentID)
		}
	}
	if repo.lastCall.ParentID != 900 {
		t.Fatalf("透传到仓储的 ParentID = %d, want 900", repo.lastCall.ParentID)
	}
}

// TestListAlertsWithoutParentIDKeepsDefaultSet 覆盖 ②：默认行为不变。
func TestListAlertsWithoutParentIDKeepsDefaultSet(t *testing.T) {
	repo := &routeListAlertRepo{rows: alertFilterRows()}
	s := newAlertFilterSuite(t, "admin", repo)

	// 不传参数
	rec := s.get(t, "/v1/mechops/alerts")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body alertListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// 1 症状 + 6 证据 + 1 无关 = 8 行：**证据行默认可见**（本期不改前端，
	// 默认隐藏会让子告警在 UI 里彻底不可达）。
	if len(body.Items) != 8 {
		t.Fatalf("默认行集合 = %d 行, want 8（默认不隐藏证据行）", len(body.Items))
	}
	if repo.lastCall.ParentID != 0 {
		t.Fatalf("不传参数时 ParentID = %d, want 0", repo.lastCall.ParentID)
	}

	// 显式 parent_id=0 必须与不传等价（0 不是合法 incident id）
	repo2 := &routeListAlertRepo{rows: alertFilterRows()}
	s2 := newAlertFilterSuite(t, "admin", repo2)
	rec = s2.get(t, "/v1/mechops/alerts?parent_id=0")
	if rec.Code != http.StatusOK {
		t.Fatalf("parent_id=0 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body2 alertListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body2.Items) != len(body.Items) || repo2.lastCall.ParentID != 0 {
		t.Fatalf("parent_id=0 的行集合 (%d) 与不传 (%d) 必须一致", len(body2.Items), len(body.Items))
	}
}

// TestListAlertsRejectsBadParentID 覆盖 ③。
func TestListAlertsRejectsBadParentID(t *testing.T) {
	repo := &routeListAlertRepo{rows: alertFilterRows()}
	s := newAlertFilterSuite(t, "admin", repo)
	for _, raw := range []string{"abc", "-1", "1.5", "0x10", "900abc"} {
		rec := s.get(t, "/v1/mechops/alerts?parent_id="+raw)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("parent_id=%q → %d, want 400（body=%s）", raw, rec.Code, rec.Body.String())
		}
		var body errorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Code != "mechops.invalid_argument" {
			t.Fatalf("parent_id=%q code = %q, want mechops.invalid_argument", raw, body.Code)
		}
	}
	// 非法参数不该打到仓储（400 必须早于任何查询）。
	if repo.calls != 0 {
		t.Fatalf("非法 parent_id 触发了 %d 次仓储查询，want 0", repo.calls)
	}
}

// TestListAlertsParentIDKeepsPermissionKey 覆盖 ④：权限键仍是 mechops:alerts:list。
func TestListAlertsParentIDKeepsPermissionKey(t *testing.T) {
	repo := &routeListAlertRepo{rows: alertFilterRows()}
	s := newAlertFilterSuite(t, "guest", repo)
	rec := s.get(t, "/v1/mechops/alerts?parent_id=900")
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
	// 根因：guard 用的是既有键，本参数没有引入新端点也没有新权限键。
	if repo.calls != 0 {
		t.Fatalf("被拦下的请求仍打到了仓储（%d 次）", repo.calls)
	}
}
