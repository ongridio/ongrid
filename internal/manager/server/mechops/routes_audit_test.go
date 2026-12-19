package mechops

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// auditRowRecorder is the narrow audit Repo the S-18 assertions read.
type auditRowRecorder struct{ rows []auditmodel.Log }

func (r *auditRowRecorder) Insert(_ context.Context, row *auditmodel.Log) error {
	r.rows = append(r.rows, *row)
	return nil
}

func (*auditRowRecorder) List(context.Context, audit.ListFilters) ([]auditmodel.Log, int64, error) {
	return nil, 0, nil
}

func (*auditRowRecorder) DeleteOlderThan(context.Context, time.Time) (int64, error) { return 0, nil }

// withViewerTenant seeds the tenant slot the way auth.Middleware does in
// production. "viewer" is the role with no write capability (HLD 11.2.1).
func withViewerTenant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
			UserID: 4242, Email: "viewer@example.test", Role: "viewer",
		})
		next.ServeHTTP(w, r)
	})
}

// newAuditedRouter mounts the real middleware chain + the mechops routes.
func newAuditedRouter(t *testing.T, repo *auditRowRecorder) chi.Router {
	t.Helper()
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(repo, nil)))
	router.Use(withViewerTenant)
	New(svc.New(biz.New(biz.Options{}), nil)).Register(router)
	return router
}

// TestGuard403WritesOneDeniedAuditRow is the S-18 acceptance test at the
// HTTP boundary: a viewer hitting a write endpoint gets 403
// mechops.forbidden AND exactly one denied audit_logs row carrying the
// route's obj:act as the action.
func TestGuard403WritesOneDeniedAuditRow(t *testing.T) {
	repo := &auditRowRecorder{}
	router := newAuditedRouter(t, repo)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/mechops/resources", strings.NewReader(`{}`)))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", body.Code)
	}
	if len(repo.rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(repo.rows))
	}
	row := repo.rows[0]
	if row.Status != auditmodel.StatusDenied {
		t.Fatalf("audit status = %q, want %q", row.Status, auditmodel.StatusDenied)
	}
	if row.Action != "mechops:resources:write" {
		t.Fatalf("audit action = %q, want mechops:resources:write", row.Action)
	}
	if row.UserID == nil || *row.UserID != 4242 {
		t.Fatalf("audit user_id = %v, want 4242", row.UserID)
	}
	if row.ResourceType != auditmodel.ResourceMechops {
		t.Fatalf("audit resource_type = %q, want %q", row.ResourceType, auditmodel.ResourceMechops)
	}
}

// TestWriteErr403WritesDeniedAuditRow covers the second S-18 landing spot:
// a domain-level 403 raised by the service (requireDomain returning
// errs.ErrForbidden) flows through writeErr and must still be audited.
func TestWriteErr403WritesDeniedAuditRow(t *testing.T) {
	repo := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(repo, nil)))
	router.Get("/v1/mechops/resources/{id}", func(w http.ResponseWriter, r *http.Request) {
		// Simulate the guard having stashed the route's obj:act.
		r = r.WithContext(context.WithValue(r.Context(), objActKey{}, "mechops:resources:list"))
		writeErr(w, r, errs.ErrForbidden)
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/resources/9", nil))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", body.Code)
	}
	if len(repo.rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(repo.rows))
	}
	row := repo.rows[0]
	if row.Status != auditmodel.StatusDenied {
		t.Fatalf("audit status = %q, want %q", row.Status, auditmodel.StatusDenied)
	}
	if row.Action != "mechops:resources:list" {
		t.Fatalf("audit action = %q, want mechops:resources:list", row.Action)
	}
}

// TestUnannotatedRequestWritesNoAuditRow guards the "no fallback" rule the
// audit middleware lost on purpose: a request that never anchors an event
// (here: an unmatched route) must not produce a row, so nothing may
// reintroduce the per-HTTP-method heuristic.
func TestUnannotatedRequestWritesNoAuditRow(t *testing.T) {
	repo := &auditRowRecorder{}
	router := newAuditedRouter(t, repo)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/mechops/not-a-route", nil))

	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 404/405", rec.Code)
	}
	if len(repo.rows) != 0 {
		t.Fatalf("audit rows = %d, want 0", len(repo.rows))
	}
}
