package acceptance

import (
	"context"
	"net/http"
	"testing"
	"time"

	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// TestSRS81_54_MechopsOwnedIncidentRefusedOnLegacyEndpoints is SRS 8.1 #54
// (VP-8 / D-6 / S-10).
//
// 以 A / D / S / V 四角色、管理员 admin、超级用户共 6 个身份，经既有
// /v1/alerts/incidents/{id}/ack|resolve|silence 操作 1 条 dedupe_key 以
// `mechops:` 开头的 open incident（共 18 次请求）→ 18 次全部 403
// `mechops.forbidden`（无 IsSuperuser 短路）；status 仍为 open；
// alert_events 增量 =0；audit_logs 新增 denied 行 =18。
//
// 反向断言（防过度封堵）：同一条 incident 走系统恢复路径
// SystemResolveIncident 必须成功，status → resolved 且写 1 条 resolved 事件。
func TestSRS81_54_MechopsOwnedIncidentRefusedOnLegacyEndpoints(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	a := h.newAlertHarness()

	inc, ok := h.DS.IncidentByKey(h.DS.IncidentsIn(fixtures.DomA)[0].DedupeKey)
	if !ok {
		t.Fatal("fixture incident missing")
	}
	if inc.Status != "open" {
		t.Fatalf("fixture incident status = %q, want open", inc.Status)
	}

	identities := []struct {
		name   string
		caller caller
	}{
		{"A 组只读", sectionA},
		{"D 组调度", dispatcher},
		{"S 单路段", sectionB},
		{"V 观察员", viewer},
		{"admin 管理员", orgAdmin},
		{"超级用户", super},
	}
	endpoints := []struct {
		name string
		verb string
		body any
	}{
		{"ack", "/ack", map[string]any{"note": "mine"}},
		{"resolve", "/resolve", map[string]any{"note": "done"}},
		{"silence", "/silence", map[string]any{"until": "30m", "reason": "maintenance"}},
	}

	eventsBefore := h.countRows("alert_events")
	deniedBefore := h.deniedCount()
	requests := 0

	for _, id := range identities {
		for _, ep := range endpoints {
			requests++
			path := "/v1/alerts/incidents/" + uitoa(inc.ID) + ep.verb
			got := a.do(http.MethodPost, path, ep.body, id.caller)
			if got.Status != http.StatusForbidden {
				t.Fatalf("%s %s: status = %d, want 403 (body %s)", id.name, ep.name, got.Status, got.Body)
			}
			var env errorEnvelope
			got.JSON(t, &env)
			if env.Code != "mechops.forbidden" {
				t.Fatalf("%s %s: code = %q, want mechops.forbidden", id.name, ep.name, env.Code)
			}
		}
	}
	if requests != 18 {
		t.Fatalf("requests = %d, want 18", requests)
	}

	// status 仍为 open
	var row alertmodel.Incident
	if err := h.DB.Where("id = ?", inc.ID).First(&row).Error; err != nil {
		t.Fatalf("load incident: %v", err)
	}
	if row.Status != "open" {
		t.Fatalf("incident status = %q, want open (refusal must not mutate)", row.Status)
	}
	if row.AcknowledgedAt != nil || row.SilencedUntil != nil || row.ResolvedAt != nil {
		t.Fatalf("incident mutated: ack=%v silence=%v resolved=%v",
			row.AcknowledgedAt, row.SilencedUntil, row.ResolvedAt)
	}

	// alert_events 增量 = 0
	if got := h.countRows("alert_events") - eventsBefore; got != 0 {
		t.Fatalf("alert_events +%d, want 0", got)
	}

	// audit_logs denied 行 = 18
	if got := h.deniedCount() - deniedBefore; got != 18 {
		t.Fatalf("denied audit rows +%d, want +18", got)
	}
	rows := h.auditRows(auditmodel.StatusDenied)
	for _, r := range rows {
		if r.ResourceType != auditmodel.ResourceIncident {
			t.Fatalf("denied row resource_type = %q, want %q", r.ResourceType, auditmodel.ResourceIncident)
		}
		if r.ErrorCode != "mechops.forbidden" {
			t.Fatalf("denied row error_code = %q, want mechops.forbidden", r.ErrorCode)
		}
	}

	// ---- 反向断言：系统恢复路径必须成功 -------------------------------
	eventsBefore = h.countRows("alert_events")
	resolvedOK, err := a.UC.SystemResolveIncident(context.Background(), inc.DedupeKey, "recovered", time.Now())
	if err != nil {
		t.Fatalf("SystemResolveIncident: %v", err)
	}
	if !resolvedOK {
		t.Fatal("SystemResolveIncident reported no transition for an open mechops incident")
	}
	if err := h.DB.Where("id = ?", inc.ID).First(&row).Error; err != nil {
		t.Fatalf("reload incident: %v", err)
	}
	if row.Status != "resolved" {
		t.Fatalf("incident status = %q, want resolved", row.Status)
	}
	var resolvedEvents int64
	if err := h.DB.Table("alert_events").
		Where("incident_id = ? AND event_type = ?", inc.ID, alertmodel.EventTypeResolved).
		Count(&resolvedEvents).Error; err != nil {
		t.Fatalf("count resolved events: %v", err)
	}
	if resolvedEvents != 1 {
		t.Fatalf("resolved events = %d, want 1", resolvedEvents)
	}
	if got := h.countRows("alert_events") - eventsBefore; got != 1 {
		t.Fatalf("alert_events +%d after system resolve, want +1", got)
	}
}

// countRows is a generic table counter used by the event-delta assertions.
func (h *harness) countRows(table string) int64 {
	h.TB.Helper()
	var n int64
	if err := h.DB.Table(table).Count(&n).Error; err != nil {
		h.TB.Fatalf("count %s: %v", table, err)
	}
	return n
}
