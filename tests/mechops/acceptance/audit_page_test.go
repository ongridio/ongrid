package acceptance

import (
	"net/http"
	"testing"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// TestAuditPageSeesAPIRows is the D-7 regression: it drives the write side
// through the HTTP API and then reads the audit page back through the HTTP API,
// so the two halves are compared as the product actually connects them.
//
// The defect it locks down: /mechops/audit and /audit/resource/{id} filtered on
// resource_type = "mechops_resource" while every mechops write records
// resource_type = "mechops" (internal/pkg/auditctx/event.go). Result: the pages
// returned 0 rows for every mutation the API had ever recorded, in every
// deployment. The earlier tests missed it because they seeded audit_logs
// directly with the *reader's* spelling, which made the fixtures agree with the
// query instead of with the writer.
//
// What is asserted:
//
//	① POST /resources → 200, the created row carries an id;
//	② GET /audit lists a row for that id with the create action and the caller's
//	   email (a real write, not a fixture);
//	③ GET /audit/resource/{id} returns the same row through the per-asset path;
//	④ a second mutation on the same asset appears as well, so the query is not
//	   somehow frozen to the first row.
func TestAuditPageSeesAPIRows(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	created := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
		"resource_code": "FX-D7-0001", "name": "审计可见性夹具",
		"resource_type": "camera", "subtype": "bullet",
		"site_id": h.DS.DomAStationID, "labels_json": "{}", "props_json": "{}",
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create resource status = %d (body %.300s)", created.Status, created.Body)
	}
	var res struct {
		ID uint64 `json:"id"`
	}
	created.JSON(t, &res)
	if res.ID == 0 {
		t.Fatalf("created resource has no id: %.300s", created.Body)
	}

	// A second mutation so ④ has something to find beyond the create row.
	patched := h.do(http.MethodPatch, "/v1/mechops/resources/"+uitoa(res.ID),
		map[string]any{"name": "审计可见性夹具（改名）"}, super)
	if patched.Status != http.StatusOK {
		t.Fatalf("patch resource status = %d (body %.300s)", patched.Status, patched.Body)
	}

	type auditItem struct {
		ID           uint64 `json:"id"`
		UserEmail    string `json:"user_email"`
		Action       string `json:"action"`
		ResourceType string `json:"resource_type"`
		ResourceID   string `json:"resource_id"`
		Status       string `json:"status"`
		Dom          string `json:"dom"`
	}
	list := func(dst *struct {
		Items []auditItem `json:"items"`
		Total int64       `json:"total"`
	}, query string, as caller) {
		t.Helper()
		got := h.do(http.MethodGet, "/v1/mechops/audit"+query, nil, as)
		if got.Status != http.StatusOK {
			t.Fatalf("GET /audit%s status = %d (body %.300s)", query, got.Status, got.Body)
		}
		got.JSON(t, dst)
	}

	var all struct {
		Items []auditItem `json:"items"`
		Total int64       `json:"total"`
	}
	list(&all, "", super)

	wantActions := map[string]bool{
		"mechops_resource_create": false,
		"mechops_resource_update": false,
	}
	wantID := uitoa(res.ID)
	for _, row := range all.Items {
		if row.ResourceID != wantID {
			continue
		}
		if row.ResourceType != "mechops" {
			t.Fatalf("audit row resource_type = %q, want %q (write side)", row.ResourceType, "mechops")
		}
		if row.UserEmail == "" {
			t.Fatalf("audit row %d has no user_email: %+v", row.ID, row)
		}
		if row.Dom != fixtures.DomA {
			t.Fatalf("audit row %d dom = %q, want %q (the join must resolve the asset's domain)", row.ID, row.Dom, fixtures.DomA)
		}
		if _, ok := wantActions[row.Action]; ok {
			wantActions[row.Action] = true
		}
	}
	for action, found := range wantActions {
		if !found {
			t.Fatalf("GET /audit shows no %s row for resource %d (items=%d total=%d); the reader and the writer disagree again",
				action, res.ID, len(all.Items), all.Total)
		}
	}

	// ③ the per-asset path reads the same ledger.
	var perResource struct {
		Audit []auditItem `json:"audit"`
	}
	got := h.do(http.MethodGet, "/v1/mechops/audit/resource/"+uitoa(res.ID), nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("GET /audit/resource/%d status = %d (body %.300s)", res.ID, got.Status, got.Body)
	}
	got.JSON(t, &perResource)
	if len(perResource.Audit) < 2 {
		t.Fatalf("GET /audit/resource/%d returned %d rows, want at least 2 (create + update)", res.ID, len(perResource.Audit))
	}

	// Same rows, scoped caller: section A owns the asset, so it must see them too.
	var bySection struct {
		Items []auditItem `json:"items"`
		Total int64       `json:"total"`
	}
	list(&bySection, "", sectionA)
	if bySection.Total == 0 {
		t.Fatalf("section A sees none of its own audit rows (total=0)")
	}
	// And a caller of another domain must not.
	var foreign struct {
		Items []auditItem `json:"items"`
		Total int64       `json:"total"`
	}
	list(&foreign, "", sectionB)
	for _, row := range foreign.Items {
		if row.ResourceID == wantID {
			t.Fatalf("section B sees section A's audit row %d", row.ID)
		}
	}
}
