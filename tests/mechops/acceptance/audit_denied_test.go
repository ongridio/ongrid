package acceptance

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/authzmw"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// fakeAuthorizer is a scripted authzmw.Authorizer.
type fakeAuthorizer struct{ allowAnyOrg bool }

func (f fakeAuthorizer) Allow(context.Context, uint64, uint64, string, string) bool {
	return f.allowAnyOrg
}
func (f fakeAuthorizer) AllowAnyOrg(context.Context, uint64, string, string) bool {
	return f.allowAnyOrg
}

// TestSRS81_31_CrossDomainDetailIsForbiddenAndAudited is SRS 8.1 #31 (VP-1).
//
// A 域用户 GET /resources/{B_id}、GET /orders/{B_id} → 2 条均 403
// `mechops.forbidden`；响应体不含 B 域 resource_code；`Status=denied` 新增 =2
// （无条件留痕，S-18）。
func TestSRS81_31_CrossDomainDetailIsForbiddenAndAudited(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	bResource := h.DS.ResourcesIn(fixtures.DomB)[0]
	bOrder, ok := h.DS.WorkOrderIn(fixtures.DomB)
	if !ok {
		t.Fatal("fixture has no dom B work order")
	}
	before := h.deniedCount()

	cases := []struct {
		name string
		path string
		// leaked is the string that must never appear in the 403 body.
		leaked string
	}{
		{"resource detail", "/v1/mechops/resources/" + uitoa(bResource.ID), bResource.ResourceCode},
		{"order detail", "/v1/mechops/orders/" + uitoa(bOrder.ID), bOrder.OrderNo},
	}
	for _, tc := range cases {
		got := h.do(http.MethodGet, tc.path, nil, sectionA)
		if got.Status != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403 (body %s)", tc.name, got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.forbidden" {
			t.Fatalf("%s: code = %q, want mechops.forbidden", tc.name, env.Code)
		}
		if strings.Contains(string(got.Body), tc.leaked) {
			t.Fatalf("%s: 403 body leaked %q: %s", tc.name, tc.leaked, got.Body)
		}
	}

	if got := h.deniedCount() - before; got != 2 {
		rows := h.auditRows(auditmodel.StatusDenied)
		t.Fatalf("denied audit rows +%d, want +2 (rows: %+v)", got, rows)
	}
	for _, row := range h.auditRows(auditmodel.StatusDenied) {
		if row.UserID == nil || *row.UserID != fixtures.UserSectionA {
			t.Fatalf("denied row actor = %v, want %d", row.UserID, fixtures.UserSectionA)
		}
	}
}

// TestSRS81_32_ShortCircuitForbiddenWritesAudit is SRS 8.1 #32 (VP-2).
//
// 无 mechops:orders:write token POST /orders → 403 `mechops.forbidden`；
// `Status=denied` 新增 =1（短路路径亦须落审计，S-18）。
//
// The SRS pins the 403 to the authzmw short-circuit ("handler 未执行"), so the
// assertion mounts authzmw exactly like cmd/ongrid does for its other domains
// and proves the handler body never runs. It then re-checks the production
// in-handler guard (mechops/guard → Allowed) for the same input, because that
// is the layer actually wired in front of /v1/mechops today.
func TestSRS81_32_ShortCircuitForbiddenWritesAudit(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	t.Run("authzmw short-circuit", func(t *testing.T) {
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		authz := authzmw.New(fakeAuthorizer{allowAnyOrg: false}, log)

		handlerRan := false
		router := chi.NewRouter()
		router.Use(auditmw.AuditMiddleware(h.Audit))
		router.Use(h.identityMiddleware)
		// Mount the real mechops handler behind the authz guard, so a denial
		// provably short-circuits before the route body.
		inner := chi.NewRouter()
		mechopsserver.New(h.Svc).Register(inner)
		router.With(authz.Require("mechops:orders", "write")).Post("/v1/mechops/orders", func(w http.ResponseWriter, r *http.Request) {
			handlerRan = true
			inner.ServeHTTP(w, r)
		})

		srv := httptest.NewServer(router)
		defer srv.Close()

		before := h.deniedCount()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/mechops/orders", strings.NewReader(`{"title":"x"}`))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(callerSelector, sectionA.Name)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)

		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %s)", resp.StatusCode, body)
		}
		if handlerRan {
			t.Fatal("authz short-circuit did not stop the handler")
		}
		if got := h.deniedCount() - before; got != 1 {
			t.Fatalf("denied audit rows +%d, want +1", got)
		}
		rows := h.auditRows(auditmodel.StatusDenied)
		last := rows[len(rows)-1]
		if last.Action != "mechops:orders:write" {
			t.Fatalf("audit action = %q, want mechops:orders:write", last.Action)
		}
		if last.ResourceType != auditctx.ResourceAuth {
			t.Fatalf("audit resource_type = %q, want %q (authzmw branch)", last.ResourceType, auditctx.ResourceAuth)
		}
	})

	t.Run("mechops in-handler guard", func(t *testing.T) {
		before := h.deniedCount()
		var beforeOrders int64
		h.DB.Table("mechops_work_orders").Count(&beforeOrders)

		got := h.do(http.MethodPost, "/v1/mechops/orders",
			map[string]any{"title": "x", "primary_resource_id": 1}, viewer)
		if got.Status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %s)", got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.forbidden" {
			t.Fatalf("code = %q, want mechops.forbidden", env.Code)
		}
		if got := h.deniedCount() - before; got != 1 {
			t.Fatalf("denied audit rows +%d, want +1", got)
		}

		var afterOrders int64
		h.DB.Table("mechops_work_orders").Count(&afterOrders)
		if afterOrders != beforeOrders {
			t.Fatalf("work orders %d → %d, a refused request must not create one", beforeOrders, afterOrders)
		}
	})
}
