package authzmw

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// TestRequire403RecordsDeniedAuditEvent covers S-18 at the middleware
// boundary: BOTH fail-closed 403 branches (nil enforcer, AllowAnyOrg
// refusal) must leave exactly one denied audit event in the slot that
// the manager's outer AuditMiddleware turns into an audit_logs row.
func TestRequire403RecordsDeniedAuditEvent(t *testing.T) {
	tests := []struct {
		name       string
		authorizer Authorizer
	}{
		{name: "enforcer nil fails closed", authorizer: nil},
		{name: "allowAnyOrg refusal", authorizer: &mockAuthorizer{
			allowAnyOrgFunc: func(context.Context, uint64, string, string) bool { return false },
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mirror the production chain: AuditMiddleware installs the
			// audit slot OUTSIDE authzmw, so the slot is already present
			// on the request context this middleware sees.
			ctx := auditctx.WithSlot(context.Background())
			ctx = tenantctx.WithSlot(ctx)
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{UserID: 42, Email: "ops@example.test", Role: "user"})

			nextRan := false
			handler := New(tt.authorizer, nil).Require("edge:*", "write")(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) {
					nextRan = true
					w.WriteHeader(http.StatusOK)
				}))

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/edges", nil).WithContext(ctx))

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
			}
			if nextRan {
				t.Fatal("next handler ran on a denied request")
			}
			ev, ok := auditctx.GetAuditEvent(ctx)
			if !ok {
				t.Fatal("no audit event recorded on the 403 path")
			}
			if ev.Status != auditctx.StatusDenied {
				t.Fatalf("audit status = %q, want %q", ev.Status, auditctx.StatusDenied)
			}
			if ev.Action != "edge:*:write" {
				t.Fatalf("audit action = %q, want %q", ev.Action, "edge:*:write")
			}
			if ev.ErrorCode != "forbidden" {
				t.Fatalf("audit error code = %q, want forbidden", ev.ErrorCode)
			}
		})
	}
}

// TestRequireAllowRecordsNoAuditEvent pins the other half of the contract:
// an allowed request must not fabricate an audit row (audit_logs is a
// curated trail, not an access log).
func TestRequireAllowRecordsNoAuditEvent(t *testing.T) {
	ctx := auditctx.WithSlot(context.Background())
	ctx = tenantctx.WithSlot(ctx)
	tenantctx.SetOnSlot(ctx, tenantctx.Tenant{UserID: 7, Role: "user"})

	handler := New(&mockAuthorizer{
		allowAnyOrgFunc: func(context.Context, uint64, string, string) bool { return true },
	}, nil).Require("edge:*", "write")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/edges", nil).WithContext(ctx))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if _, ok := auditctx.GetAuditEvent(ctx); ok {
		t.Fatal("allowed request recorded an audit event")
	}
}
