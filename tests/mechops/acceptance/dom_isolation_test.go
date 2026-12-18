package acceptance

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// shared helpers for the dom-isolation assertions
// ---------------------------------------------------------------------------

// idSet builds a set from ids.
func idSet(ids []uint64) map[uint64]bool {
	out := make(map[uint64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// csvLines splits a CSV body into rows, dropping the UTF-8 BOM and empty tails.
func csvLines(body []byte) [][]string {
	text := strings.TrimPrefix(string(body), "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var out [][]string
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, strings.Split(line, ","))
	}
	return out
}

// ---------------------------------------------------------------------------
// SRS 8.1 #33 — VP-3: GET /alerts domain filtering
// ---------------------------------------------------------------------------

// alertList is the GET /v1/mechops/alerts envelope.
type alertList struct {
	Items []struct {
		ID        uint64 `json:"id"`
		DedupeKey string `json:"dedupe_key"`
	} `json:"items"`
	Total int64 `json:"total"`
}

// TestSRS81_33_AlertListDomainFilter is SRS 8.1 #33 (VP-3 / R-14 / R-15).
//
// A 域 GET /alerts（B 域存在 1 条 open incident）→ total 与 items 用**夹具预置
// 的 incident→dom 映射直接构造**的 A 域可见集合 S 比对（不查询
// mechops_alert_scope，不以接口自证）；B 域 dedupe_key 出现次数 =0。
// 负例：故意删掉 1 条 A 域投影 → total 相应减 1 且该 id 不在 items（fail-closed）。
func TestSRS81_33_AlertListDomainFilter(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	want := idSet(func() []uint64 {
		var ids []uint64
		for _, inc := range h.DS.IncidentsIn(fixtures.DomA) {
			ids = append(ids, inc.ID)
		}
		return ids
	}())
	foreign := h.DS.OpenIncidentDedupeKeys(fixtures.DomB)
	if len(foreign) == 0 {
		t.Fatal("fixture has no dom B open incident")
	}

	got := h.do(http.MethodGet, "/v1/mechops/alerts?page_size=200", nil, sectionA)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", got.Status, got.Body)
	}
	var list alertList
	got.JSON(t, &list)

	if int64(len(list.Items)) != int64(len(want)) || list.Total != int64(len(want)) {
		t.Fatalf("items/total = %d/%d, want %d", len(list.Items), list.Total, len(want))
	}
	for _, it := range list.Items {
		if !want[it.ID] {
			t.Fatalf("foreign incident leaked: id=%d dedupe=%s", it.ID, it.DedupeKey)
		}
	}
	body := string(got.Body)
	for _, key := range foreign {
		if strings.Contains(body, key) {
			t.Fatalf("dom B dedupe_key %q leaked into the dom A list", key)
		}
	}

	// 负例：删掉 1 条 A 域投影 → fail-closed
	victim := h.DS.IncidentsIn(fixtures.DomA)[0]
	if err := h.DB.Where("incident_id = ?", victim.ID).Delete(&mechops.AlertScope{}).Error; err != nil {
		t.Fatalf("drop projection: %v", err)
	}
	after := h.do(http.MethodGet, "/v1/mechops/alerts?page_size=200", nil, sectionA)
	var list2 alertList
	after.JSON(t, &list2)
	if list2.Total != list.Total-1 {
		t.Fatalf("total after dropping one projection = %d, want %d", list2.Total, list.Total-1)
	}
	for _, it := range list2.Items {
		if it.ID == victim.ID {
			t.Fatalf("unprojected incident %d still visible (fail-closed violated)", victim.ID)
		}
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #34 — VP-4: cross-domain exports
// ---------------------------------------------------------------------------

// TestSRS81_34_CrossDomainExports is SRS 8.1 #34 (VP-4, v0.9 并入
// /availability/export).
//
// ① 跨域 GET /resources/export、/audit/export：每行 dom ∈ 该用户域集合、
// B 域行 =0；列清单与 HLD 11.5 精确相等（13 列 / 9 列，首列固定、含 dom）。
// ② viewer 调 GET /availability/export → 403 mechops.forbidden + denied =1。
// ③ 单路段 S 调 GET /availability/export 时请求外域 section_code → 403 + denied =1。
func TestSRS81_34_CrossDomainExports(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	// 夹具侧造 2 条 audit 行（1 条 A 域资源、1 条 B 域资源），用于验证
	// /audit/export 的 dom 回查与跨域过滤。#34 要求期望值来自夹具映射，
	// 所以这两行由夹具直接写、不经过被测接口。
	h.seedAuditRows(t)

	t.Run("resources/export", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/resources/export", nil, sectionA)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %.200s)", got.Status, got.Body)
		}
		rows := csvLines(got.Body)
		if len(rows) == 0 {
			t.Fatal("empty CSV")
		}
		header := rows[0]
		wantHeader := []string{
			"resource_code", "name", "resource_type", "subtype", "status", "lifecycle_state",
			"site_code", "section_code", "dom", "ip", "port", "protocol", "vendor", "model",
			"serial_no", "owner_team", "stake_number", "maintenance_vendor", "manufacturer",
			"install_date", "warranty_until", "labels_json", "props_json", "created_at", "last_seen_at",
			// FR-108 追加的 6 列（末尾追加，前 25 列不动）。
			"legacy_code", "equip_name_code", "equip_position_code", "equip_position",
			"std_status", "code_state",
		}
		if strings.Join(header, ",") != strings.Join(wantHeader, ",") {
			t.Fatalf("header = %v\nwant %v", header, wantHeader)
		}
		domCol := 8
		data := rows[1:]
		if len(data) != len(h.DS.ResourcesIn(fixtures.DomA)) {
			t.Errorf("rows = %d, want %d (fixture dom A resources)", len(data), len(h.DS.ResourcesIn(fixtures.DomA)))
		}
		for _, row := range data {
			if len(row) != len(wantHeader) {
				t.Fatalf("row has %d columns, want %d: %v", len(row), len(wantHeader), row)
			}
			if row[domCol] != fixtures.DomA {
				t.Errorf("row dom = %q, want %q (B 域行必须为 0)", row[domCol], fixtures.DomA)
			}
		}
	})

	t.Run("audit/export", func(t *testing.T) {
		// `confirm_reason` 是 FR-903「导出需二次授权」的确认理由（DT-C-08）：
		// 缺它 → 400，所以这条导出用例必须像一个真要取证的人那样写明理由。
		got := h.do(http.MethodGet, "/v1/mechops/audit/export?confirm_reason=VP-4+跨域验收取证", nil, sectionA)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %.200s)", got.Status, got.Body)
		}
		rows := csvLines(got.Body)
		if len(rows) == 0 {
			t.Fatal("empty CSV")
		}
		wantHeader := []string{
			"id", "occurred_at", "user_email", "action", "resource_type",
			"resource_id", "status", "dom", "trace",
		}
		if strings.Join(rows[0], ",") != strings.Join(wantHeader, ",") {
			t.Fatalf("header = %v\nwant %v", rows[0], wantHeader)
		}
		domCol := 7
		data := rows[1:]
		if len(data) != 1 {
			t.Errorf("audit rows = %d, want 1 (only the dom A fixture row)", len(data))
		}
		for _, row := range data {
			if row[domCol] != fixtures.DomA {
				t.Errorf("audit row dom = %q, want %q", row[domCol], fixtures.DomA)
			}
			if strings.Contains(strings.Join(row, ","), fixtures.DomB) {
				t.Errorf("dom B audit row leaked: %v", row)
			}
		}
	})

	t.Run("viewer cannot export availability", func(t *testing.T) {
		before := h.deniedCount()
		got := h.do(http.MethodGet, "/v1/mechops/availability/export", nil, viewer)
		if got.Status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %.200s)", got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.forbidden" {
			t.Fatalf("code = %q, want mechops.forbidden", env.Code)
		}
		if got := h.deniedCount() - before; got != 1 {
			t.Fatalf("denied audit rows +%d, want +1", got)
		}
	})

	t.Run("section operator cannot export a foreign section", func(t *testing.T) {
		before := h.deniedCount()
		got := h.do(http.MethodGet, "/v1/mechops/availability/export?section_code="+fixtures.SectionB, nil, sectionA)
		if got.Status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %.300s)", got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.forbidden" {
			t.Fatalf("code = %q, want mechops.forbidden", env.Code)
		}
		if strings.Contains(string(got.Body), fixtures.SectionB) {
			t.Fatalf("foreign section leaked into the CSV body: %.300s", got.Body)
		}
		if got := h.deniedCount() - before; got != 1 {
			t.Fatalf("denied audit rows +%d, want +1", got)
		}
	})
}

// seedAuditRows writes two mechops audit rows (one per domain) so the
// /audit/export join (audit_logs → mechops_resources.dom) is exercised with a
// *known* pair of rows. The rows are fixture data: they are written directly,
// never through the API. ResourceType matches auditctx.ResourceMechops on
// purpose — the read side used to look for "mechops_resource" while every write
// produced "mechops", which is why these fixtures were invisible to the API
// (D-7). The API-write path is covered by TestAuditPageSeesAPIRows.
func (h *harness) seedAuditRows(t *testing.T) {
	t.Helper()
	a := h.DS.ResourcesIn(fixtures.DomA)[0]
	b := h.DS.ResourcesIn(fixtures.DomB)[0]
	now := time.Now().UTC()
	rows := []*auditmodel.Log{
		{
			OccurredAt: now, UserEmail: "section-a@example.test", Role: "user",
			Action: auditctx.ActionMechopsResourceUpdate, ResourceType: auditctx.ResourceMechops,
			ResourceID: uitoa(a.ID), Status: "success", RequestID: "fx-trace-a",
		},
		{
			OccurredAt: now, UserEmail: "section-b@example.test", Role: "user",
			Action: auditctx.ActionMechopsResourceUpdate, ResourceType: auditctx.ResourceMechops,
			ResourceID: uitoa(b.ID), Status: "success", RequestID: "fx-trace-b",
		},
	}
	if err := h.DB.Create(&rows).Error; err != nil {
		t.Fatalf("seed audit rows: %v", err)
	}
}

// ---------------------------------------------------------------------------
// HLD 11.2.1 S 列 — the section administrator writes inside its own section
// ---------------------------------------------------------------------------

// TestMechopsSectionRoleIsDomScoped covers the S (路段管理员, mechops_section)
// row of the HLD 11.2.1 permission matrix, which the design doc grants
// `mechops:resources:write`「域内」and nothing outside its section:
//
//  ① S 对**本路段**站点 POST /resources → 200，落库行的 dom/section_code 由站点
//     派生为本路段（不是由调用方传入）；
//  ② S 对**跨路段**站点做同一操作 → 403 mechops.forbidden + denied 审计 +1；
//  ③ S 不持有 `mechops:iam:list`（配置类仅 A）→ GET /permissions/domains 403。
//
// The harness IAM is scripted to deny every casbin evaluation, which is the
// "fresh install, mechops policy not seeded yet" shape: every allow/deny below
// therefore comes from the role bridge (roleFallback[RoleSection]), so the test
// fails if the S role is missing from the matrix — the exact defect this
// change fixes (the role set used to be A/D/V + an undefined auditor).
func TestMechopsSectionRoleIsDomScoped(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	// No casbin mechops policy: force the role bridge.
	h.IAM.AllowFunc = func(_ context.Context, _ uint64, _, _, _ string) (bool, error) {
		return false, nil
	}

	foreignStationID := func() uint64 {
		for _, s := range h.DS.Sites {
			if s.Dom == fixtures.DomB && s.SiteType == "toll_station" {
				return s.ID
			}
		}
		return 0
	}()
	if foreignStationID == 0 {
		t.Fatal("fixture has no dom B toll station")
	}

	t.Run("own section create is allowed", func(t *testing.T) {
		before := h.auditCount("")
		created := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
			"resource_code": "SECTION-OWN-0001",
			"name":          "本路段新增设备",
			"resource_type": "camera",
			"subtype":       "bullet",
			"site_id":       h.DS.DomAStationID,
			"labels_json":   "{}",
			"props_json":    "{}",
		}, sectionAdmin)
		if created.Status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %.300s)", created.Status, created.Body)
		}
		var row mechops.Resource
		created.JSON(t, &row)
		if row.ID == 0 {
			t.Fatal("create returned no id")
		}
		if row.Dom != fixtures.DomA || row.SectionCode != fixtures.SectionA {
			t.Fatalf("created row dom/section = %q/%q, want %q/%q",
				row.Dom, row.SectionCode, fixtures.DomA, fixtures.SectionA)
		}
		if got := h.auditCount("") - before; got != 1 {
			t.Fatalf("audit rows +%d, want +1 (one success row)", got)
		}
	})

	t.Run("foreign section create is forbidden", func(t *testing.T) {
		before := h.deniedCount()
		got := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
			"resource_code": "SECTION-FOREIGN-0001",
			"name":          "跨路段越权新增",
			"resource_type": "camera",
			"subtype":       "bullet",
			"site_id":       foreignStationID,
			"labels_json":   "{}",
			"props_json":    "{}",
		}, sectionAdmin)
		if got.Status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %.300s)", got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.forbidden" {
			t.Fatalf("code = %q, want mechops.forbidden", env.Code)
		}
		if got := h.deniedCount() - before; got != 1 {
			t.Fatalf("denied audit rows +%d, want +1", got)
		}
		// The refused row must not have been persisted on the foreign side.
		var n int64
		if err := h.DB.Model(&mechops.Resource{}).
			Where("resource_code = ?", "SECTION-FOREIGN-0001").Count(&n).Error; err != nil {
			t.Fatalf("count refused resource: %v", err)
		}
		if n != 0 {
			t.Fatalf("refused resource persisted (%d rows), want 0", n)
		}
	})

	t.Run("iam surface stays admin-only", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/permissions/domains", nil, sectionAdmin)
		if got.Status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (S 不持有 mechops:iam:list；body %.200s)", got.Status, got.Body)
		}
	})
}

// ---------------------------------------------------------------------------
// SRS 8.1 #35 — VP-5: big-screen aggregate ignores a foreign section_code
// ---------------------------------------------------------------------------

type screenPayload struct {
	KPI      map[string]float64 `json:"kpi"`
	Segments []struct {
		ResourceType string `json:"resource_type"`
		Total        int    `json:"total"`
	} `json:"segments"`
	Alerts []struct {
		ID uint64 `json:"id"`
	} `json:"alerts"`
}

// TestSRS81_35_ScreenIgnoresForeignSection is SRS 8.1 #35 (VP-5).
//
// GET /views/screen?section_code=<外域> → 忽略外域 section_code、按用户可见域
// 全集聚合；kpi 合计 = 夹具预置映射直接构造的本域期望集合之和；外域
// section_code 计数不外泄。
func TestSRS81_35_ScreenIgnoresForeignSection(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	// 期望值来自夹具：A 段 5 台，按 status 分桶
	counts := h.DS.StatusCounts(fixtures.DomA)
	wantTotal := 0
	for _, n := range counts {
		wantTotal += n
	}
	if wantTotal != len(h.DS.ResourcesIn(fixtures.DomA)) {
		t.Fatalf("fixture status counts = %d, want %d", wantTotal, len(h.DS.ResourcesIn(fixtures.DomA)))
	}

	got := h.do(http.MethodGet, "/v1/mechops/views/screen?section_code="+fixtures.SectionB, nil, sectionA)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %.300s)", got.Status, got.Body)
	}
	var screen screenPayload
	got.JSON(t, &screen)

	if screen.KPI["total"] != float64(wantTotal) {
		t.Fatalf("kpi.total = %v, want %d (foreign section must be ignored, not added)", screen.KPI["total"], wantTotal)
	}
	// 分桶合计必须等于本域期望（外域不参与）
	sum := 0
	for _, seg := range screen.Segments {
		sum += seg.Total
	}
	if sum != wantTotal {
		t.Fatalf("segments total = %d, want %d", sum, wantTotal)
	}
	// 外域 section_code 不外泄
	if strings.Contains(string(got.Body), fixtures.SectionB) {
		t.Fatalf("foreign section_code leaked in screen payload")
	}
	// alerts 只含本域
	want := idSet(func() []uint64 {
		var ids []uint64
		for _, inc := range h.DS.IncidentsIn(fixtures.DomA) {
			ids = append(ids, inc.ID)
		}
		return ids
	}())
	for _, a := range screen.Alerts {
		if !want[a.ID] {
			t.Fatalf("foreign incident %d leaked into the screen payload", a.ID)
		}
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #55 — VP-3 扩展: the four aggregate endpoints
// ---------------------------------------------------------------------------

type overviewPayload struct {
	KPI      map[string]float64 `json:"kpi"`
	ByStatus []struct {
		Status string `json:"status"`
		Count  int    `json:"count"`
	} `json:"by_status"`
}

type availabilityPayload struct {
	Items []struct {
		Key string `json:"key"`
	} `json:"items"`
	Total int64 `json:"total"`
}

type impactPayload struct {
	AffectedResources []struct {
		ID          uint64 `json:"id"`
		SectionCode string `json:"section_code"`
		Dom         string `json:"dom"`
	} `json:"affected_resources"`
	AffectedSites []string `json:"affected_sites"`
}

type topologyPayload struct {
	Nodes []struct {
		ResourceID  uint64 `json:"resource_id"`
		SectionCode string `json:"section_code"`
	} `json:"nodes"`
}

// TestSRS81_55_AggregatesAreSectionScoped is SRS 8.1 #55 (VP-3 扩展 /
// 不变量 #6).
//
// 单路段角色 S（仅 dom:<section-A>）调 GET /status/overview、/availability、
// /diagnosis/impact、/diagnosis/topology（夹具 A 段 5 台 / 2 条，B 段 3 台 /
// 1 条）→ 四端点返回的资源 id 集合 = 夹具 A 段 5 台，B 段 3 台出现次数 =0；
// status/overview 的 kpi.total =5；impact 的 affected_resources ⊆ A 段 5 台；
// availability 行数 =1（仅 A 段）。
func TestSRS81_55_AggregatesAreSectionScoped(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	wantA := idSet(h.DS.ResourceIDs(fixtures.DomA))
	foreignIDs := h.DS.ResourceIDs(fixtures.DomB)
	if len(wantA) != 5 || len(foreignIDs) != 3 {
		t.Fatalf("fixture dom A/B = %d/%d, want 5/3", len(wantA), len(foreignIDs))
	}

	// ---- 1) /status/overview: kpi.total = 5 -----------------------------
	t.Run("status/overview", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/status/overview", nil, sectionA)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		var ov overviewPayload
		got.JSON(t, &ov)
		if ov.KPI["total"] != float64(len(wantA)) {
			t.Fatalf("kpi.total = %v, want %d", ov.KPI["total"], len(wantA))
		}
		sum := 0
		for _, b := range ov.ByStatus {
			sum += b.Count
		}
		if sum != len(wantA) {
			t.Fatalf("by_status sum = %d, want %d", sum, len(wantA))
		}
	})

	// ---- 2) /availability: 行数 = 1（仅 A 段）---------------------------
	t.Run("availability", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/availability", nil, sectionA)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		var av availabilityPayload
		got.JSON(t, &av)
		if av.Total != 1 || len(av.Items) != 1 {
			t.Fatalf("availability rows = %d/%d, want 1 (only dom A section)", len(av.Items), av.Total)
		}
		if av.Items[0].Key != fixtures.SectionA {
			t.Fatalf("availability key = %q, want %q", av.Items[0].Key, fixtures.SectionA)
		}
	})

	// ---- 3) /diagnosis/impact: affected_resources ⊆ A 段 5 台 -----------
	t.Run("diagnosis/impact", func(t *testing.T) {
		anchor := h.DS.ResourcesIn(fixtures.DomA)[0]
		got := h.do(http.MethodGet, "/v1/mechops/diagnosis/impact?resource_id="+uitoa(anchor.ID), nil, sectionA)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		var im impactPayload
		got.JSON(t, &im)
		if len(im.AffectedResources) == 0 {
			t.Fatal("affected_resources is empty (topology port degraded?)")
		}
		for _, r := range im.AffectedResources {
			if !wantA[r.ID] {
				t.Fatalf("foreign resource %d (dom %s) in affected_resources", r.ID, r.Dom)
			}
			if r.SectionCode != fixtures.SectionA {
				t.Fatalf("affected resource section = %q, want %q", r.SectionCode, fixtures.SectionA)
			}
		}
		if len(im.AffectedResources) > len(wantA) {
			t.Fatalf("affected_resources = %d, want <= %d", len(im.AffectedResources), len(wantA))
		}
	})

	// ---- 4) /diagnosis/topology: 节点只含本域 ---------------------------
	t.Run("diagnosis/topology", func(t *testing.T) {
		anchor := h.DS.ResourcesIn(fixtures.DomA)[0]
		got := h.do(http.MethodGet, "/v1/mechops/diagnosis/topology?resource_id="+uitoa(anchor.ID), nil, sectionA)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		var tp topologyPayload
		got.JSON(t, &tp)
		if len(tp.Nodes) == 0 {
			t.Fatal("topology nodes is empty")
		}
		for _, n := range tp.Nodes {
			if n.ResourceID != 0 && !wantA[n.ResourceID] {
				t.Fatalf("foreign resource %d in topology nodes", n.ResourceID)
			}
			if n.SectionCode != "" && n.SectionCode != fixtures.SectionA {
				t.Fatalf("topology node section = %q, want %q", n.SectionCode, fixtures.SectionA)
			}
		}
	})

	// ---- 附加（lead 要求）：/status/current 同样按域过滤 ----------------
	t.Run("status/current", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/status/current?page_size=200", nil, sectionA)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		var list struct {
			Items []struct {
				ResourceID uint64 `json:"resource_id"`
			} `json:"items"`
			Total int64 `json:"total"`
		}
		got.JSON(t, &list)
		if list.Total != int64(len(wantA)) {
			t.Fatalf("status/current total = %d, want %d", list.Total, len(wantA))
		}
		for _, it := range list.Items {
			if !wantA[it.ResourceID] {
				t.Fatalf("foreign resource %d in status/current", it.ResourceID)
			}
		}
	})

	// ---- 反向：外域资源 id 直接查详情必须 403 --------------------------
	t.Run("foreign detail is forbidden", func(t *testing.T) {
		for _, id := range foreignIDs {
			got := h.do(http.MethodGet, "/v1/mechops/status/current/"+uitoa(id), nil, sectionA)
			if got.Status != http.StatusForbidden {
				t.Fatalf("status/current/%d: status = %d, want 403", id, got.Status)
			}
		}
	})

	// 保证事件/工单枚举没有把外域数据带进 screen（#35 已覆盖），这里只断言
	// 事故记录数与夹具一致，作为 #55「2 条 incident」的载体。
	t.Run("incident count matches fixture", func(t *testing.T) {
		var n int64
		if err := h.DB.Model(&alertmodel.Incident{}).
			Where("dedupe_key LIKE ?", "mechops:%").Count(&n).Error; err != nil {
			t.Fatalf("count incidents: %v", err)
		}
		if n != int64(len(h.DS.Incidents)) {
			t.Fatalf("incidents = %d, want %d", n, len(h.DS.Incidents))
		}
		_ = time.Now
	})
}
