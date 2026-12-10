package acceptance

// D-8 / S-9 regression tests.
//
// D-8: every catalog "create" answers enabled=true when the payload omits the
// flag. `Enabled` is a plain bool, so an omitted field used to read as an
// explicit false — creating a resource type returned 200 but every resource of
// that type was then rejected with "resource type is disabled" (#42).
//
// S-9: a collection spec may only be dispatched to a host-bound edge.

import (
	"context"
	"net/http"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// TestCreateDefaultsEnabledTrue is the D-8 table: none of these payloads send
// "enabled", and every created row must come back enabled.
func TestCreateDefaultsEnabledTrue(t *testing.T) {
	h := newHarness(t)

	t.Run("resource_type", func(t *testing.T) {
		got := h.do(http.MethodPost, "/v1/mechops/resource-types", map[string]any{
			"name": "d8_probe_type", "display_name_zh": "D8 探测类型", "category": "field_device",
			"status_source": "edge_sample", "spec_schema_json": "{}", "subtype_defs_json": "[]",
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		out := decodeAs[mechops.ResourceType](t, got)
		if !out.Enabled {
			t.Fatal("resource_type created disabled")
		}
	})

	t.Run("metric_def", func(t *testing.T) {
		got := h.do(http.MethodPost, "/v1/mechops/metric-defs", map[string]any{
			"resource_type": "business_app", "metric_name": "mechops_business_app_d8_probe",
			"source_field": "d8_probe", "value_type": "boolean", "thresholds_json": `{"crit":0}`,
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		out := decodeAs[mechops.MetricDef](t, got)
		if !out.Enabled {
			t.Fatal("metric_def created disabled")
		}
	})

	t.Run("site", func(t *testing.T) {
		got := h.do(http.MethodPost, "/v1/mechops/sites", map[string]any{
			"site_code": "D8-S1", "name_zh": "D8 站点", "site_type": "stake",
			"parent_id": h.DS.DomASectionID, "props_json": "{}",
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		out := decodeAs[mechops.Site](t, got)
		if !out.Enabled {
			t.Fatal("site created disabled")
		}
	})

	t.Run("resource", func(t *testing.T) {
		// Reuse a fixture resource's (type, subtype) pair so the subtype is
		// guaranteed to be declared by that type's subtype_defs_json.
		seed := h.DS.ResourcesIn(fixtures.DomA)[0]
		got := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
			"resource_code": "D8-R1", "name": "D8 资源",
			"resource_type": seed.ResourceType, "subtype": seed.Subtype,
			"site_id": h.DS.DomAStationID, "props_json": "{}",
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		out := decodeAs[mechops.Resource](t, got)
		if !out.Enabled {
			t.Fatal("resource created disabled")
		}
	})

	t.Run("collect_profile", func(t *testing.T) {
		got := h.do(http.MethodPost, "/v1/mechops/collect/profiles", map[string]any{
			"profile_code": "d8-probe", "name": "D8 采集模板",
			"resource_type": "business_app", "protocol": "http_probe",
			"interval_seconds": 60, "timeout_ms": 3000, "retry_max": 0,
			"spec_json": `{"path":"/healthz"}`,
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		out := decodeAs[mechops.CollectProfile](t, got)
		if !out.Enabled {
			t.Fatal("collect_profile created disabled")
		}
	})

	t.Run("view_template", func(t *testing.T) {
		got := h.do(http.MethodPost, "/v1/mechops/views/templates", map[string]any{
			"template_code": "d8_view", "name_zh": "D8 视图", "scope": "detail",
			"resource_type": "business_app",
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		out := decodeAs[mechops.ViewTemplate](t, got)
		if !out.Enabled {
			t.Fatal("view_template created disabled")
		}
	})

	t.Run("rule_template", func(t *testing.T) {
		got := h.do(http.MethodPost, "/v1/mechops/rule-templates", map[string]any{
			"template_code": "d8_rule", "name_zh": "D8 规则", "resource_type": "business_app",
			"level_code": "P3", "expr_template": `mechops_business_app_d8_probe == 0`,
			"debounce_seconds": 0,
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		out := decodeAs[mechops.RuleTemplate](t, got)
		if !out.Enabled {
			t.Fatal("rule_template created disabled")
		}
	})

	t.Run("collect_target", func(t *testing.T) {
		// Needs a profile + resource of the same type; reuse the fixture pair.
		profile := h.do(http.MethodGet, "/v1/mechops/collect/profiles?page_size=50", nil, super)
		var profiles resourceListOf[mechops.CollectProfile]
		profile.JSON(t, &profiles)
		if len(profiles.Items) == 0 {
			t.Fatalf("夹具前置不满足：mechops_collect_profiles 期望 ≥1 行，实际 0 行" +
				"（D-8 的 collect_target 子用例需要一条同类型的 profile + resource 对）")
		}
		resources := h.do(http.MethodGet, "/v1/mechops/resources?page_size=200", nil, super)
		var list resourceListOf[mechops.Resource]
		resources.JSON(t, &list)
		// Skip resources already bound to a target (one resource ↔ one target).
		bound := map[uint64]bool{}
		existing := h.do(http.MethodGet, "/v1/mechops/collect/targets?page_size=200", nil, super)
		var targets resourceListOf[mechops.CollectTarget]
		existing.JSON(t, &targets)
		for _, t2 := range targets.Items {
			if t2.ResourceID != nil {
				bound[*t2.ResourceID] = true
			}
		}
		var seedType, seedSubtype string
		for i := range list.Items {
			item := &list.Items[i]
			if item.ResourceType == profiles.Items[0].ResourceType && !bound[item.ID] {
				seedType, seedSubtype = item.ResourceType, item.Subtype
				break
			}
		}
		if seedType == "" {
			// Every matching resource is bound: mint a fresh one so the assertion
			// stays real instead of skipping.
			for i := range list.Items {
				if list.Items[i].ResourceType == profiles.Items[0].ResourceType {
					seedType, seedSubtype = list.Items[i].ResourceType, list.Items[i].Subtype
					break
				}
			}
		}
		if seedType == "" {
			t.Fatalf("夹具前置不满足：mechops_resources 期望含 ≥1 台 resource_type=%q 的资源，"+
				"实际 0 台（profile %q 没有同类资源，无法建 target）",
				profiles.Items[0].ResourceType, profiles.Items[0].ResourceType)
		}
		created := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
			"resource_code": "D8-TGT-1", "name": "D8 采集对象",
			"resource_type": seedType, "subtype": seedSubtype,
			"site_id": h.DS.DomAStationID, "props_json": `{"system_code":"d8"}`,
		}, super)
		if created.Status != http.StatusOK {
			t.Fatalf("seed resource: status = %d (body %.300s)", created.Status, created.Body)
		}
		target := decodeAs[mechops.Resource](t, created)
		// FR-101 / T-03: 无契约不得启用非 icmp 采集。先断言 409 mechops.no_contract，
		// 再为该型号登记一条在用契约，然后同一次提交必须成功 —— 这一步把
		// 「契约是采集准入条件」变成可执行的断言，而不是只写在文档里。
		if profiles.Items[0].Protocol != mechops.ProtocolICMP {
			denied := h.do(http.MethodPost, "/v1/mechops/collect/targets", map[string]any{
				"profile_id": profiles.Items[0].ID, "edge_id": 1, "resource_id": target.ID,
				"endpoint": "127.0.0.1:1", "spec_override_json": "{}",
			}, super)
			if denied.Status != http.StatusConflict {
				t.Fatalf("无契约建 target: status = %d, want 409 (body %.300s)", denied.Status, denied.Body)
			}
			var deniedBody struct {
				Code string `json:"code"`
			}
			denied.JSON(t, &deniedBody)
			if deniedBody.Code != "mechops.no_contract" {
				t.Fatalf("无契约建 target: code = %q, want mechops.no_contract", deniedBody.Code)
			}
			contract := h.do(http.MethodPost, "/v1/mechops/data-contracts", map[string]any{
				"contract_code":             "d8_contract",
				"resource_type":             profiles.Items[0].ResourceType,
				"protocol":                  profiles.Items[0].Protocol,
				"owner":                     "acceptance",
				"status":                    "active",
				"point_table_template_json": `{"points":[]}`,
				"state_mapping_json":        `{}`,
				"test_cases_json":           `[{"name":"up"},{"name":"down"},{"name":"recover"}]`,
			}, super)
			if contract.Status != http.StatusOK {
				t.Fatalf("登记契约: status = %d (body %.300s)", contract.Status, contract.Body)
			}
		}
		got := h.do(http.MethodPost, "/v1/mechops/collect/targets", map[string]any{
			"profile_id": profiles.Items[0].ID, "edge_id": 1, "resource_id": target.ID,
			"endpoint": "127.0.0.1:1", "spec_override_json": "{}",
		}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		out := decodeAs[mechops.CollectTarget](t, got)
		if !out.Enabled {
			t.Fatal("collect_target created disabled")
		}
	})
}

// TestDispatchRequiresHostBoundEdge is S-9: dispatch to a non-host-bound edge
// must fail with 409 mechops.conflict before any spec is written.
func TestDispatchRequiresHostBoundEdge(t *testing.T) {
	h := newHarness(t)
	const edgeID = uint64(4242)

	h.Domain.SetEdgeDevicePort(stubEdgeBinding{bound: false})
	denied := h.do(http.MethodPost, "/v1/mechops/collect/dispatch", map[string]any{"edge_id": edgeID}, super)
	if denied.Status != http.StatusConflict {
		t.Fatalf("non-host-bound dispatch: status = %d, want 409 (body %.300s)", denied.Status, denied.Body)
	}
	var env errorEnvelope
	denied.JSON(t, &env)
	if env.Code != "mechops.conflict" {
		t.Fatalf("code = %q, want mechops.conflict", env.Code)
	}

	// Host-bound edge passes the gate and reaches the target lookup (which has
	// nothing for this id → 400 invalid, never 409).
	h.Domain.SetEdgeDevicePort(stubEdgeBinding{bound: true})
	allowed := h.do(http.MethodPost, "/v1/mechops/collect/dispatch", map[string]any{"edge_id": edgeID}, super)
	if allowed.Status == http.StatusConflict {
		t.Fatalf("host-bound dispatch refused with 409: %.300s", allowed.Body)
	}
}

// stubEdgeBinding is the injectable EdgeDevicePort used by the S-9 test.
type stubEdgeBinding struct{ bound bool }

func (s stubEdgeBinding) IsHostBound(context.Context, uint64) (bool, error) { return s.bound, nil }

// decodeAs decodes a response body into T.
func decodeAs[T any](t *testing.T, r response) T {
	t.Helper()
	var out T
	r.JSON(t, &out)
	return out
}

// resourceListOf is the generic {items,total} envelope.
type resourceListOf[T any] struct {
	Items []T   `json:"items"`
	Total int64 `json:"total"`
}
