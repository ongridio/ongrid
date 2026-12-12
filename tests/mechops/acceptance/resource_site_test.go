package acceptance

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// resourceList is the GET /v1/mechops/resources envelope.
type resourceList struct {
	Items []struct {
		ID           uint64 `json:"id"`
		ResourceCode string `json:"resource_code"`
		ResourceType string `json:"resource_type"`
		Subtype      string `json:"subtype"`
		Dom          string `json:"dom"`
	} `json:"items"`
	Total int64 `json:"total"`
}

// TestSRS81_04_ResourceCRUDAndAudit is SRS 8.1 #4 (FR-102).
//
// 新增资源 1 条、插入重复 resource_code 1 条、按 subtype 查、软删 1 条
// （夹具 FX_COUNT_RESOURCE[all]=10、[subtype=switch]=3）→
// 新增 200；重复 409 mechops.conflict；subtype=switch 筛选 total=3；
// 软删后 total=10（10 + 1 − 1）；audit_logs 新增 =2（新增 + 软删）。
func TestSRS81_04_ResourceCRUDAndAudit(t *testing.T) {
	h := newHarnessWith(t, fixtures.ResourceCRUDOptions())

	// 夹具常量自检：期望值来自 fixtures，不来自被测接口。
	if got := h.DS.ResourceCount(); got != fixtures.FX_COUNT_RESOURCE["all"] {
		t.Fatalf("fixture resources = %d, want %d", got, fixtures.FX_COUNT_RESOURCE["all"])
	}
	if got := h.DS.CountBySubtype("switch"); got != fixtures.FX_COUNT_RESOURCE["subtype=switch"] {
		t.Fatalf("fixture switch resources = %d, want %d", got, fixtures.FX_COUNT_RESOURCE["subtype=switch"])
	}

	auditBefore := h.auditCount("")
	newResource := map[string]any{
		"resource_code": "FX-NEW-0001",
		"name":          "夹具新增资源",
		"resource_type": "camera",
		"subtype":       "bullet",
		"site_id":       h.DS.DomAStationID,
		"labels_json":   "{}",
		"props_json":    "{}",
	}
	created := h.do(http.MethodPost, "/v1/mechops/resources", newResource, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create: status = %d, want 200 (body %s)", created.Status, created.Body)
	}
	var createdRow mechops.Resource
	created.JSON(t, &createdRow)
	if createdRow.ID == 0 {
		t.Fatal("create returned no id")
	}

	dup := h.do(http.MethodPost, "/v1/mechops/resources", newResource, super)
	if dup.Status != http.StatusConflict {
		t.Errorf("duplicate resource_code: status = %d, want 409 (body %s)", dup.Status, dup.Body)
	} else {
		var env errorEnvelope
		dup.JSON(t, &env)
		if env.Code != "mechops.conflict" {
			t.Errorf("duplicate resource_code: code = %q, want mechops.conflict", env.Code)
		}
	}

	bySubtype := h.do(http.MethodGet, "/v1/mechops/resources?subtype=switch&page_size=200", nil, super)
	var switches resourceList
	bySubtype.JSON(t, &switches)
	if switches.Total != int64(fixtures.FX_COUNT_RESOURCE["subtype=switch"]) {
		t.Errorf("subtype=switch total = %d, want %d", switches.Total, fixtures.FX_COUNT_RESOURCE["subtype=switch"])
	}

	del := h.do(http.MethodDelete, "/v1/mechops/resources/"+uitoa(createdRow.ID), nil, super)
	if del.Status != http.StatusOK {
		t.Fatalf("delete: status = %d, want 200 (body %s)", del.Status, del.Body)
	}

	after := h.do(http.MethodGet, "/v1/mechops/resources?page_size=200", nil, super)
	var afterList resourceList
	after.JSON(t, &afterList)
	if afterList.Total != int64(fixtures.FX_COUNT_RESOURCE["all"]) {
		t.Errorf("total after soft delete = %d, want %d (10 + 1 − 1)",
			afterList.Total, fixtures.FX_COUNT_RESOURCE["all"])
	}

	// audit_logs 新增 =2（新增 + 软删；重复 409 不计）
	auditDelta := h.auditCount("") - auditBefore
	if auditDelta != 2 {
		rows := h.auditRows("")
		t.Errorf("audit_logs +%d, want +2 (rows=%+v)", auditDelta, rows)
	}
}

// siteNode is one GET /v1/mechops/sites/tree node.
type siteNode struct {
	ID            uint64      `json:"id"`
	SiteCode      string      `json:"site_code"`
	SiteType      string      `json:"site_type"`
	ResourceCount int64       `json:"resource_count"`
	Children      []*siteNode `json:"children"`
}

func findSite(nodes []*siteNode, code string) *siteNode {
	for _, n := range nodes {
		if n.SiteCode == code {
			return n
		}
		if child := findSite(n.Children, code); child != nil {
			return child
		}
	}
	return nil
}

// siteNode fetches the tree and returns one node by site code.
func (h *harness) siteNode(t *testing.T, code, includeCounts string) *siteNode {
	t.Helper()
	got := h.do(http.MethodGet, "/v1/mechops/sites/tree?include_counts="+includeCounts, nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("tree: status = %d (body %s)", got.Status, got.Body)
	}
	var tree struct {
		Items []*siteNode `json:"items"`
	}
	got.JSON(t, &tree)
	node := findSite(tree.Items, code)
	if node == nil {
		t.Fatalf("site %s missing from tree: %s", code, got.Body)
	}
	return node
}

func sumChildren(n *siteNode) int64 {
	var sum int64
	for _, c := range n.Children {
		sum += c.ResourceCount
	}
	return sum
}

// TestSRS81_05_SiteTreeCountsAndDeleteGuard is SRS 8.1 #5 (FR-103).
//
// GET /sites/tree?include_counts=true（夹具站点 S2 子树预置资源 4 台）→
// S2.resource_count = 4（= FX_SITE_RESOURCE_COUNT[S2]）；子节点之和 = 4；
// 对含子节点的点位 DELETE /sites/{id} → 409 mechops.conflict。
func TestSRS81_05_SiteTreeCountsAndDeleteGuard(t *testing.T) {
	h := newHarnessWith(t, fixtures.SiteTreeOptions())

	s2, ok := h.DS.SiteByCode("S2")
	if !ok {
		t.Fatal("fixture site S2 missing")
	}
	wantCount := fixtures.FX_SITE_RESOURCE_COUNT["S2"]
	if got := h.DS.CountOnSite(h.DS.DomAStationID); got != wantCount {
		t.Fatalf("fixture resources on the S2 subtree = %d, want %d", got, wantCount)
	}

	// SRS 8.1 #5 的触发串逐字为 include_counts=true。
	t.Run("include_counts=true (SRS literal)", func(t *testing.T) {
		node := h.siteNode(t, "S2", "true")
		if node.ResourceCount != int64(wantCount) {
			t.Errorf("S2.resource_count = %d, want %d", node.ResourceCount, wantCount)
		}
		if sum := sumChildren(node); sum != int64(wantCount) {
			t.Errorf("sum(children of S2) = %d, want %d", sum, wantCount)
		}
	})

	// 同参数取 "1" 时计数是对的 —— 用于区分"计数逻辑错"与"参数拼写错"。
	t.Run("include_counts=1 (handler alias)", func(t *testing.T) {
		node := h.siteNode(t, "S2", "1")
		if node.ResourceCount != int64(wantCount) {
			t.Fatalf("S2.resource_count = %d, want %d", node.ResourceCount, wantCount)
		}
		if sum := sumChildren(node); sum != int64(wantCount) {
			t.Fatalf("sum(children of S2) = %d, want %d", sum, wantCount)
		}
	})

	// 含子节点的点位不可删
	del := h.do(http.MethodDelete, "/v1/mechops/sites/"+uitoa(s2.ID), nil, super)
	if del.Status != http.StatusConflict {
		t.Fatalf("delete site with children: status = %d, want 409 (body %s)", del.Status, del.Body)
	}
	var env errorEnvelope
	del.JSON(t, &env)
	if env.Code != "mechops.conflict" {
		t.Fatalf("code = %q, want mechops.conflict", env.Code)
	}
	var still int64
	if err := h.DB.Model(&mechops.Site{}).
		Where("id = ? AND delete_marker = 0", s2.ID).Count(&still).Error; err != nil {
		t.Fatalf("count site: %v", err)
	}
	if still != 1 {
		t.Fatalf("site row count = %d, want 1", still)
	}
}

// TestSRS81_06_ResourceImportIsPerRow is SRS 8.1 #6 (FR-104).
//
// POST /resources/import 上传 1000 行（含 10 行字段错误、2 行 resource_code
// 重复）→ 回执行数 =1000；created=988；skipped=2；errors=10 且每条含行号与
// 字段级错误；错误行入库 =0、正确行全部入库（不整批回滚）；
// 另上传 1001 行 → 400 mechops.invalid_argument、入库 =0。
func TestSRS81_06_ResourceImportIsPerRow(t *testing.T) {
	h := newHarness(t)

	rows := h.DS.ImportRowsN(1000)
	// 10 行字段错误：name 置空（CreateResource 的第一道校验）
	for i := 0; i < 10; i++ {
		rows[i*10].Name = ""
	}
	// 2 行 resource_code 重复（保留首次绑定 → skipped）。两条都必须指向
	// 一个"已成功入库"的行，否则重复行本身会被当作首次绑定创建。
	rows[990].ResourceCode = rows[1].ResourceCode
	rows[991].ResourceCode = rows[2].ResourceCode

	before := h.resourceCountByPrefix("IMP-")
	got := h.do(http.MethodPost, "/v1/mechops/resources/import", map[string]any{"rows": rows}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("import: status = %d, want 200 (body %.400s)", got.Status, got.Body)
	}
	var result struct {
		Created int `json:"created"`
		Skipped int `json:"skipped"`
		Errors  []struct {
			Row     int    `json:"row"`
			Field   string `json:"field"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	got.JSON(t, &result)
	if result.Created != 988 {
		t.Errorf("created = %d, want 988", result.Created)
	}
	if result.Skipped != 2 {
		t.Errorf("skipped = %d, want 2", result.Skipped)
	}
	if len(result.Errors) != 10 {
		t.Errorf("errors = %d, want 10", len(result.Errors))
	}
	for _, e := range result.Errors {
		if e.Row <= 0 || e.Field == "" || e.Message == "" {
			t.Errorf("error row lacks row/field/message: %+v", e)
		}
	}
	if imported := h.resourceCountByPrefix("IMP-") - before; imported != 988 {
		t.Errorf("imported rows = %d, want 988 (10 bad rows must not land, good rows must not roll back)", imported)
	}

	// 1001 行 → 400 且不入库
	tooMany := h.DS.ImportRowsN(1001)
	before2 := h.resourceCountByPrefix("IMP-")
	over := h.do(http.MethodPost, "/v1/mechops/resources/import", map[string]any{"rows": tooMany}, super)
	if over.Status != http.StatusBadRequest {
		t.Fatalf("1001 rows: status = %d, want 400 (body %.300s)", over.Status, over.Body)
	}
	var env errorEnvelope
	over.JSON(t, &env)
	if env.Code != "mechops.invalid_argument" {
		t.Fatalf("1001 rows: code = %q, want mechops.invalid_argument", env.Code)
	}
	if imported := h.resourceCountByPrefix("IMP-") - before2; imported != 0 {
		t.Fatalf("1001-row batch imported %d rows, want 0", imported)
	}
}

// resourceCountByPrefix counts ledger rows whose code starts with prefix.
func (h *harness) resourceCountByPrefix(prefix string) int64 {
	h.TB.Helper()
	var n int64
	if err := h.DB.Model(&mechops.Resource{}).
		Where("resource_code LIKE ? AND delete_marker = 0", prefix+"%").
		Count(&n).Error; err != nil {
		h.TB.Fatalf("count resources: %v", err)
	}
	return n
}

// TestSRS81_07_PromoteCandidateNeverOverwrites is SRS 8.1 #7 (FR-104).
//
// 对 resource_code 已存在的候选 POST /discovery/candidates/{id}/promote →
// 409 mechops.conflict；mechops_resources 行数不变（不覆盖台账）。
func TestSRS81_07_PromoteCandidateNeverOverwrites(t *testing.T) {
	h := newHarnessWith(t, fixtures.ResourceCRUDOptions())

	if len(h.DS.Candidates) == 0 {
		t.Fatal("fixture has no discovery candidate")
	}
	candidateID := h.DS.Candidates[0].ID
	existing := h.DS.ResourcesIn(fixtures.DomA)[0]

	before := h.countRows("mechops_resources")
	got := h.do(http.MethodPost,
		"/v1/mechops/discovery/candidates/"+uitoa(candidateID)+"/promote",
		map[string]any{
			"resource_code": existing.ResourceCode,
			"name":          "候选提升",
			"resource_type": "camera",
			"subtype":       "bullet",
			"site_id":       h.DS.DomAStationID,
		}, super)

	if got.Status != http.StatusConflict {
		t.Fatalf("promote over existing code: status = %d, want 409 (body %s)", got.Status, got.Body)
	}
	var env errorEnvelope
	got.JSON(t, &env)
	if env.Code != "mechops.conflict" {
		t.Fatalf("code = %q, want mechops.conflict", env.Code)
	}
	if after := h.countRows("mechops_resources"); after != before {
		t.Fatalf("resource rows %d → %d, promote must not write", before, after)
	}
}

// TestSRS81_08_CollectIntervalFloor is SRS 8.1 #8 (FR-201).
//
// 保存 interval_seconds < ONGRID_MECHOPS_COLLECT_MIN_INTERVAL_SECONDS
// （默认 15）的模板 → 400 mechops.invalid_argument。
func TestSRS81_08_CollectIntervalFloor(t *testing.T) {
	h := newHarness(t)

	body := map[string]any{
		"profile_code":     "fx-too-fast",
		"name":             "过快模板",
		"resource_type":    "camera",
		"protocol":         "onvif",
		"interval_seconds": 10, // < 15
		"timeout_ms":       3000,
		"retry_max":        0,
	}
	got := h.do(http.MethodPost, "/v1/mechops/collect/profiles", body, super)
	if got.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", got.Status, got.Body)
	}
	var env errorEnvelope
	got.JSON(t, &env)
	if env.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", env.Code)
	}

	// 反向：合法 interval 必须被接受（避免"全拒绝也算通过"）
	body["interval_seconds"] = 15
	body["profile_code"] = "fx-ok-fast"
	ok := h.do(http.MethodPost, "/v1/mechops/collect/profiles", body, super)
	if ok.Status != http.StatusOK {
		t.Fatalf("interval=15: status = %d, want 200 (body %s)", ok.Status, ok.Body)
	}
	var prof mechops.CollectProfile
	ok.JSON(t, &prof)
	if prof.IntervalSeconds != 15 {
		t.Fatalf("persisted interval = %d, want 15", prof.IntervalSeconds)
	}
}

// jsonBody is a tiny helper for tests that need to inspect a raw payload.
func jsonBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return out
}
