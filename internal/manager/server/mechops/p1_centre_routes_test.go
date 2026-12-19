package mechops

// ---------------------------------------------------------------------------
// T-51 P1：HTTP 层的三条契约
//
// 这三条只能在 HTTP 层证：
//
//	① scope 跨中心 → **409 `mechops.inspection_cross_section`**（不是通用
//	   mechops.conflict）—— 守 mapError 的分支顺序：ErrInspectionCrossSection
//	   必须在 errs.ErrConflict **之前**，否则前端只拿到通用冲突，看不到
//	   details 里的两个动作（收窄 scope / 换中心）。
//	② 多中心调用者建计划/建库位不传 dom → **400**（错误正文点出 dom）。
//	③ 跨中心的巡检报告 → **403 mechops.forbidden**（HTTP 契约零变化：
//	   细分只走 audit 的 deny_code）。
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
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// p1RoutesResourceRepo 只实现"按 id 批量取"（跨中心校验的唯一输入）。
type p1RoutesResourceRepo struct {
	biz.ResourceRepo
	rows []*mechops.Resource
}

func (f *p1RoutesResourceRepo) ListResources(_ context.Context, q biz.ResourceQuery) ([]*mechops.Resource, int64, error) {
	want := map[uint64]bool{}
	for _, id := range q.IDs {
		want[id] = true
	}
	out := make([]*mechops.Resource, 0, len(q.IDs))
	for _, r := range f.rows {
		if len(want) > 0 && !want[r.ID] {
			continue
		}
		if q.ResourceType != "" && r.ResourceType != q.ResourceType {
			continue
		}
		if q.SectionCode != "" && r.SectionCode != q.SectionCode {
			continue
		}
		out = append(out, r)
	}
	return out, int64(len(out)), nil
}

func p1CentreServer(t *testing.T, doms []string, rows ...*mechops.Resource) (chi.Router, *routeInspectionRepo) {
	t.Helper()
	repo := newRouteInspectionRepo()
	domain := biz.New(biz.Options{
		Inspections: repo,
		Resources:   &p1RoutesResourceRepo{rows: rows},
		Log:         inspectionQuietLogger(),
	})
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "s@example.test", Role: "mechops_section",
			})
			next.ServeHTTP(w, r)
		})
	})
	New(svc.New(domain, &routeIAM{doms: doms})).Register(router)
	return router, repo
}

func p1Send(t *testing.T, router chi.Router, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// ① scope 跨中心 → 409 mechops.inspection_cross_section。
func TestP1InspectionCrossSectionIsDistinct409(t *testing.T) {
	router, _ := p1CentreServer(t, []string{"dom:a", "dom:b"},
		&mechops.Resource{ID: 11, ResourceCode: "CAM-11", ResourceType: "camera", Dom: "dom:a"},
		&mechops.Resource{ID: 12, ResourceCode: "CAM-12", ResourceType: "camera", Dom: "dom:b"},
	)
	body := `{"plan_code":"P-X","name":"跨中心","cron_spec":"0 9 * * *",` +
		`"scope":{"resource_ids":[11,12]},"dom":"dom:a",` +
		`"check_items":[{"code":"a","type":"manual","required":true}]}`
	rec := p1Send(t, router, http.MethodPost, "/v1/mechops/inspection/plans", body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	var out errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if out.Code != "mechops.inspection_cross_section" {
		t.Fatalf("code = %q, want mechops.inspection_cross_section —— "+
			"拿到了 mechops.conflict 说明 mapError 的分支排在了 errs.ErrConflict 之后", out.Code)
	}
}

// ② 多中心调用者不带 dom → 400（不是 500、不是静默落空串）。
func TestP1CreatePlanWithoutDomForMultiCentreIs400(t *testing.T) {
	router, repo := p1CentreServer(t, []string{"dom:a", "dom:b"},
		&mechops.Resource{ID: 11, ResourceCode: "CAM-11", ResourceType: "camera", Dom: "dom:a"},
	)
	body := `{"plan_code":"P-NODOM","name":"没中心","cron_spec":"0 9 * * *",` +
		`"scope":{"resource_ids":[11]},` +
		`"check_items":[{"code":"a","type":"manual","required":true}]}`
	rec := p1Send(t, router, http.MethodPost, "/v1/mechops/inspection/plans", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "dom is required") {
		t.Fatalf("错误正文必须点出 dom（否则运维不知道该补哪个字段）：%s", rec.Body.String())
	}
	if len(repo.plans) != 0 {
		t.Fatalf("被拒的请求不该建计划，got %d", len(repo.plans))
	}
}

// ② 反面：单中心调用者不带 dom → 派生 → 201/200（这里按既有的 200 契约）。
func TestP1CreatePlanWithoutDomForSingleCentreDerivesIt(t *testing.T) {
	router, _ := p1CentreServer(t, []string{"dom:a"},
		&mechops.Resource{ID: 11, ResourceCode: "CAM-11", ResourceType: "camera", Dom: "dom:a"},
	)
	body := `{"plan_code":"P-DERIVE","name":"派生","cron_spec":"0 9 * * *",` +
		`"scope":{"resource_ids":[11]},` +
		`"check_items":[{"code":"a","type":"manual","required":true}]}`
	rec := p1Send(t, router, http.MethodPost, "/v1/mechops/inspection/plans", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var view biz.InspectionPlanView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Dom != "dom:a" {
		t.Fatalf("dom = %q, want dom:a（单中心自动派生）", view.Dom)
	}
}

// ③ 跨中心的巡检报告 → 403（HTTP 契约仍是 mechops.forbidden）。
func TestP1InspectionReportCrossCentreIs403OverHTTP(t *testing.T) {
	router, repo := p1CentreServer(t, []string{"dom:b"})
	p := &mechops.InspectionPlan{
		PlanCode: "PL-A", Name: "A", CronSpec: "0 9 * * *",
		ScopeJSON: `{"section_code":"SEC-1"}`, CheckItemsJSON: `[]`,
		Enabled: true, Dom: "dom:a",
	}
	p.ID = repo.nextID
	repo.nextID++
	repo.plans[p.ID] = p
	run := &mechops.InspectionRun{
		RunCode: "IR-A", PlanID: p.ID, Source: mechops.InspectionSourceManual,
		State: mechops.InspectionCompleted, DryRun: true, StartedAt: time.Now(),
		ResultsJSON: "[]", ReportMd: "# A 中心的报告",
	}
	run.ID = repo.nextRun
	repo.nextRun++
	repo.runs[run.ID] = run

	rec := p1Send(t, router, http.MethodGet,
		fmt.Sprintf("/v1/mechops/inspection/runs/%d/report", run.ID), "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "A 中心的报告") {
		t.Fatal("跨中心报告把正文漏出来了")
	}
}
