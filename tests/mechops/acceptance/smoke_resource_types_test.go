package acceptance

import (
	"net/http"
	"sort"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/auditctx"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// resourceTypeList is the GET /v1/mechops/resource-types envelope.
type resourceTypeList struct {
	Items []struct {
		Name          string `json:"name"`
		DisplayNameZh string `json:"display_name_zh"`
		Category      string `json:"category"`
		Builtin       bool   `json:"builtin"`
		Enabled       bool   `json:"enabled"`
	} `json:"items"`
	Total int64 `json:"total"`
}

// errorEnvelope is the shared error body (HLD 6.5).
type errorEnvelope struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// TestSmokeResourceTypesEndpoint is the round-1 smoke assertion: the whole
// stack (chi routes → obj:act guard → service → biz → store → SQLite) answers
// GET /v1/mechops/resource-types, and the guard on that same path cannot be
// bypassed.
//
// It is intentionally not a numbered SRS row: it is the liveness proof that
// the fixture + SQLite通道 + auth injection wiring works before #1~#70 land.
func TestSmokeResourceTypesEndpoint(t *testing.T) {
	h := newHarness(t)

	t.Run("unauthenticated is rejected", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/resource-types", nil, unauthenticated)
		if got.Status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.unauthenticated" {
			t.Fatalf("code = %q, want mechops.unauthenticated", env.Code)
		}
	})

	t.Run("write path is not bypassed by a read-only caller", func(t *testing.T) {
		body := map[string]any{
			"name": "fixture_type", "display_name_zh": "夹具类型",
			"display_name_en": "Fixture", "category": "it_infra",
		}
		got := h.do(http.MethodPost, "/v1/mechops/resource-types", body, viewer)
		if got.Status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %s)", got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.forbidden" {
			t.Fatalf("code = %q, want mechops.forbidden", env.Code)
		}
		// S-18 / NFR-04: the short-circuit must leave an audit row behind.
		rows := h.auditRows(auditctx.StatusDenied)
		if len(rows) != 1 {
			t.Fatalf("denied audit rows = %d, want 1", len(rows))
		}
		if rows[0].Action != "mechops:types:write" {
			t.Fatalf("audit action = %q, want mechops:types:write", rows[0].Action)
		}
	})

	t.Run("superuser gets the 9 seeded resource types", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/resource-types", nil, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", got.Status, got.Body)
		}
		if len(got.Body) == 0 {
			t.Fatal("empty response body")
		}
		var list resourceTypeList
		got.JSON(t, &list)
		if len(list.Items) == 0 {
			t.Fatal("items is empty")
		}
		if list.Total != int64(len(fixtures.ResourceTypeNames)) {
			t.Fatalf("total = %d, want %d", list.Total, len(fixtures.ResourceTypeNames))
		}

		names := make([]string, 0, len(list.Items))
		for _, it := range list.Items {
			if it.Name == "" {
				t.Fatal("item with empty name")
			}
			names = append(names, it.Name)
		}
		sort.Strings(names)
		want := append([]string(nil), fixtures.ResourceTypeNames...)
		sort.Strings(want)
		if !equalStrings(names, want) {
			t.Fatalf("names = %v, want %v", names, want)
		}
	})

	t.Run("section operator reads its own catalog", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/resource-types", nil, sectionA)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", got.Status, got.Body)
		}
		var list resourceTypeList
		got.JSON(t, &list)
		if list.Total != int64(len(fixtures.ResourceTypeNames)) {
			t.Fatalf("total = %d, want %d", list.Total, len(fixtures.ResourceTypeNames))
		}
	})

	t.Run("obj:act-free route still requires a caller", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/permissions/me", nil, unauthenticated)
		if got.Status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %s)", got.Status, got.Body)
		}
	})
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
