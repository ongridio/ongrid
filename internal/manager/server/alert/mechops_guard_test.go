package alert

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	bizalert "github.com/ongridio/ongrid/internal/manager/biz/alert"
	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// auditRowSink captures the audit_logs rows the middleware would persist.
type auditRowSink struct{ rows []auditmodel.Log }

func (s *auditRowSink) Insert(_ context.Context, row *auditmodel.Log) error {
	s.rows = append(s.rows, *row)
	return nil
}

func (*auditRowSink) List(context.Context, audit.ListFilters) ([]auditmodel.Log, int64, error) {
	return nil, 0, nil
}

func (*auditRowSink) DeleteOlderThan(context.Context, time.Time) (int64, error) { return 0, nil }

// newAuditedAlertRouter mounts the alert routes behind the real audit
// middleware so the VP-8 refusal path can be asserted down to the row.
func newAuditedAlertRouter(h *Handler, sink *auditRowSink, tenant tenantctx.Tenant) http.Handler {
	r := chi.NewRouter()
	r.Use(auditmw.AuditMiddleware(audit.New(sink, nil)))
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			tenantctx.SetOnSlot(req.Context(), tenant)
			next.ServeHTTP(w, req.WithContext(req.Context()))
		})
	})
	h.Register(r)
	return r
}

// TestMechopsOwnedIncidentRefusedOverHTTP is the VP-8 / S-10 acceptance
// test: the existing ack / resolve / silence endpoints must answer 403
// with code "mechops.forbidden" for an incident the mechops domain owns,
// and must leave one denied audit row each — using the pre-existing
// action constants, unchanged success semantics.
func TestMechopsOwnedIncidentRefusedOverHTTP(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		body   string
		action string
	}{
		{
			name:   "ack",
			path:   "/v1/alerts/incidents/77/ack",
			body:   `{"note":"mine"}`,
			action: auditmodel.ActionIncidentAck,
		},
		{
			name:   "resolve",
			path:   "/v1/alerts/incidents/77/resolve",
			body:   `{"note":"done"}`,
			action: auditmodel.ActionIncidentResolve,
		},
		{
			name:   "silence",
			path:   "/v1/alerts/incidents/77/silence",
			body:   `{"until":"30m","reason":"maintenance"}`,
			action: auditmodel.ActionIncidentSilence,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeService{
				ackIncidentErr:     bizalert.ErrMechopsOwned,
				resolveIncidentErr: bizalert.ErrMechopsOwned,
				silenceIncidentErr: bizalert.ErrMechopsOwned,
			}
			sink := &auditRowSink{}
			router := newAuditedAlertRouter(NewHandler(f, f, f), sink,
				tenantctx.Tenant{UserID: 55, Email: "ops@example.test", Role: "user"})

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
			}
			var body errorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body.Error != "forbidden" || body.Code != mechopsForbiddenCode {
				t.Fatalf("body = %+v, want {forbidden, %s}", body, mechopsForbiddenCode)
			}

			if len(sink.rows) != 1 {
				t.Fatalf("audit rows = %d, want 1", len(sink.rows))
			}
			row := sink.rows[0]
			if row.Status != auditmodel.StatusDenied {
				t.Fatalf("audit status = %q, want %q", row.Status, auditmodel.StatusDenied)
			}
			if row.Action != tc.action {
				t.Fatalf("audit action = %q, want %q", row.Action, tc.action)
			}
			if row.ResourceID != "77" {
				t.Fatalf("audit resource_id = %q, want 77", row.ResourceID)
			}
			if row.ErrorCode != mechopsForbiddenCode {
				t.Fatalf("audit error_code = %q, want %q", row.ErrorCode, mechopsForbiddenCode)
			}
		})
	}
}
