package mechops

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
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// aFixHistoryRepo is the minimal FAStateHistoryRepo for the D-08 HTTP test.
type aFixHistoryRepo struct {
	biz.FAStateHistoryRepo
	rows     []*mechops.FaStateHistory
	gotLimit int
}

func (f *aFixHistoryRepo) ListFAStateHistory(_ context.Context, faID uint64, limit int) ([]*mechops.FaStateHistory, error) {
	f.gotLimit = limit
	out := make([]*mechops.FaStateHistory, 0, len(f.rows))
	for _, r := range f.rows {
		if r.FunctionalAssetID == faID {
			out = append(out, r)
		}
	}
	return out, nil
}

// TestD08FAStateHistoryRouteHandler wires ONLY the new handler into a chi
// router (routes.go is owned by the integrator) and exercises the D-08 contract:
// 200 + {items,total}, limit clamping, 404 for unknown FA, 400 for bad id/limit.
func TestD08FAStateHistoryRouteHandler(t *testing.T) {
	const faID = uint64(7)
	fa := &mechops.FunctionalAsset{
		ID: faID, FaCode: "FA-D08-HTTP", FaType: "lane", Pattern: "channel",
		SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom:1", State: mechops.FaStateNormal,
	}
	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	hist := &aFixHistoryRepo{rows: []*mechops.FaStateHistory{
		{ID: 2, FunctionalAssetID: faID, FromState: "down", ToState: "normal", Reason: "all_normal", OccurredAt: base.Add(time.Minute)},
		{ID: 1, FunctionalAssetID: faID, FromState: "", ToState: "down", Reason: "required_unavailable", OccurredAt: base},
	}}
	domain := biz.New(biz.Options{FA: &faAvailRepo{fa: fa}, FAStateHistory: hist})
	h := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	r := chi.NewRouter()
	r.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	r.Use(withLabelRole("admin"))
	// The exact line for routes.go:
	// h.r(r, "GET", "/fa/{id}/state-history", "mechops:fa:list", h.listFAStateHistory)
	r.Get("/v1/mechops/fa/{id}/state-history", h.listFAStateHistory)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/fa/7/state-history?limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body %.200s), want 200", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []mechops.FaStateHistory `json:"items"`
		Total int64                    `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Total != 2 || len(body.Items) != 2 || body.Items[0].ToState != "normal" || hist.gotLimit != 10 {
		t.Fatalf("body = %+v (limit=%d), want 2 rows newest-first and limit=10", body, hist.gotLimit)
	}

	// Default limit is 50; oversized clamped to 200.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/fa/7/state-history", nil))
	if rec.Code != http.StatusOK || hist.gotLimit != 50 {
		t.Fatalf("default limit status=%d limit=%d, want 200/50", rec.Code, hist.gotLimit)
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/fa/7/state-history?limit=9999", nil))
	if rec.Code != http.StatusOK || hist.gotLimit != 200 {
		t.Fatalf("clamped limit status=%d limit=%d, want 200/200", rec.Code, hist.gotLimit)
	}

	// Unknown FA → 404 (biz GetFA returns not_found).
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/fa/999/state-history", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown FA status = %d, want 404", rec.Code)
	}
	// Bad id / limit → 400 mechops.invalid_argument.
	for _, path := range []string{"/v1/mechops/fa/abc/state-history", "/v1/mechops/fa/7/state-history?limit=abc"} {
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d (body %.200s), want 400", path, rec.Code, rec.Body.String())
		}
	}
}

// TestD10ScreenFAsHandlerRejectsInvalidFilters covers D-10: ?level / ?state
// are validated (400 mechops.invalid_argument) instead of silently ignored.
func TestD10ScreenFAsHandlerRejectsInvalidFilters(t *testing.T) {
	domain := biz.New(biz.Options{})
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	r.Use(withLabelRole("admin"))
	r.Get("/v1/mechops/views/screen/fas", h.screenFAs)

	cases := []string{
		"/v1/mechops/views/screen/fas?state=bogus",
		"/v1/mechops/views/screen/fas?level=9",
		"/v1/mechops/views/screen/fas?level=0",
		"/v1/mechops/views/screen/fas?level=abc",
	}
	for _, path := range cases {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d (body %.200s), want 400", path, rec.Code, rec.Body.String())
		}
		var eb errorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		if eb.Code != "mechops.invalid_argument" {
			t.Fatalf("%s code = %q, want mechops.invalid_argument", path, eb.Code)
		}
	}
	// Valid level/state pass validation (no FA repo wired → 200 with a note).
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/views/screen/fas?level=1&state=down&site_code=S1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid filters status = %d (body %.200s), want 200", rec.Code, rec.Body.String())
	}
}
