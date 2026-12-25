package acceptance

import (
	"net/http"
	"sort"
	"testing"

	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// TestSRS81_01_BuiltinTypesSeededIdempotently is SRS 8.1 #1 (FR-101).
//
// 空库启动 Manager 1 次 → SELECT COUNT(*) FROM mechops_resource_types
// WHERE builtin=true = 9，9 类 name 集合精确匹配；二次启动后计数仍 = 9。
func TestSRS81_01_BuiltinTypesSeededIdempotently(t *testing.T) {
	db := fixtures.OpenSQLiteUnseeded(t) // schema only: 空库

	countBuiltin := func() map[string]bool {
		var rows []mechops.ResourceType
		if err := db.Where("builtin = ? AND delete_marker = 0", true).Find(&rows).Error; err != nil {
			t.Fatalf("select builtin types: %v", err)
		}
		out := map[string]bool{}
		for _, r := range rows {
			out[r.Name] = true
		}
		return out
	}

	if got := len(countBuiltin()); got != 0 {
		t.Fatalf("empty database already has %d builtin types, want 0", got)
	}

	// 第一次启动
	if err := mechopsdata.Migrate(db, true); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	first := countBuiltin()
	if len(first) != 13 {
		t.Fatalf("builtin types after first boot = %d, want 13 (PRD 3.1)", len(first))
	}
	want := append([]string(nil), fixtures.ResourceTypeNames...)
	got := make([]string, 0, len(first))
	for name := range first {
		got = append(got, name)
	}
	sort.Strings(got)
	sort.Strings(want)
	if !equalStrings(got, want) {
		t.Fatalf("builtin names = %v, want %v", got, want)
	}

	// 第二次启动（播种幂等）
	if err := mechopsdata.Migrate(db, true); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if second := countBuiltin(); len(second) != 13 {
		t.Fatalf("builtin types after second boot = %d, want 13", len(second))
	}
}

// TestSRS81_02_BuiltinTypeCannotBeDeleted is SRS 8.1 #2 (FR-101), v0.9.1 勘误口径.
//
// 本域**不提供** `DELETE /resource-types/{name}`（6.3 API 表只定义
// GET/POST/PATCH/validate），所以「内置类型不可删除」的保护落在 405 上：
//   - `DELETE /resource-types/{name}` → **405**，且对自定义类型同样是 405
//     （证明是「不提供服务」而不是「只保护 builtin」）；
//   - 行仍在（未被任何路径删掉）；
//   - `PATCH enabled=false` → **200**，落库生效。
//
// v0.9 的 8.1 #2 曾要求 409 `mechops.conflict`，与 6.3 API 表自相矛盾；
// v0.9.1 已把 8.1 #2 与 5.3 码表同步为 405（78 端点是冻结定值，不加端点）。
func TestSRS81_02_BuiltinTypeCannotBeDeleted(t *testing.T) {
	h := newHarness(t)

	// ---- 内置类型：DELETE 不提供服务 ----
	got := h.do(http.MethodDelete, "/v1/mechops/resource-types/server", nil, super)
	if got.Status != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE builtin type: status = %d, want 405（本域不提供该端点；body %.200s）",
			got.Status, got.Body)
	}

	// 行仍在
	var n int64
	if err := h.DB.Model(&mechops.ResourceType{}).
		Where("name = ? AND delete_marker = 0", "server").Count(&n).Error; err != nil {
		t.Fatalf("count server type: %v", err)
	}
	if n != 1 {
		t.Errorf("builtin type row count = %d, want 1 (must not be deleted)", n)
	}

	// ---- 自定义类型同样 405：证明是「端点不存在」而非「只挡 builtin」----
	created := h.do(http.MethodPost, "/v1/mechops/resource-types", map[string]any{
		"name":              "fx_deletable_type",
		"display_name_zh":   "可删测试类型",
		"display_name_en":   "Deletable Test Type",
		"category":          "field_device",
		"status_source":     "edge_sample",
		"spec_schema_json":  `{"type":"object"}`,
		"subtype_defs_json": `[]`,
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("POST custom type: status = %d, want 200 (body %.200s)", created.Status, created.Body)
	}
	custom := h.do(http.MethodDelete, "/v1/mechops/resource-types/fx_deletable_type", nil, super)
	if custom.Status != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE custom type: status = %d, want 405（与 builtin 同一行为）", custom.Status)
	}
	var customRows int64
	if err := h.DB.Model(&mechops.ResourceType{}).
		Where("name = ? AND delete_marker = 0", "fx_deletable_type").Count(&customRows).Error; err != nil {
		t.Fatalf("count custom type: %v", err)
	}
	if customRows != 1 {
		t.Errorf("custom type row count = %d, want 1", customRows)
	}

	// ---- 停用语义仍在：PATCH enabled=false → 200 ----
	patch := h.do(http.MethodPatch, "/v1/mechops/resource-types/server",
		map[string]any{"enabled": false}, super)
	if patch.Status != http.StatusOK {
		t.Fatalf("PATCH disable: status = %d, want 200 (body %.200s)", patch.Status, patch.Body)
	}
	var updated mechops.ResourceType
	if err := h.DB.Where("name = ? AND delete_marker = 0", "server").First(&updated).Error; err != nil {
		t.Fatalf("reload server type: %v", err)
	}
	if updated.Enabled {
		t.Fatal("PATCH enabled=false did not persist")
	}
}

// TestSRS81_03_CustomTypeIsConfigurationOnly is SRS 8.1 #3 (FR-101 / FR-901).
//
// 仅配置新增 1 个自定义类型 → GET /resource-types 的 total +1 且含新 name。
//
// SRS 的 `.go 文件数 = 0` 一半无法在单测内判定（它是对提交的 git 断言），
// 由提交前 `git diff --name-only` 核验，这里只断言可执行的那一半。
func TestSRS81_03_CustomTypeIsConfigurationOnly(t *testing.T) {
	h := newHarness(t)

	before := h.do(http.MethodGet, "/v1/mechops/resource-types?page_size=200", nil, super)
	var list resourceTypeList
	before.JSON(t, &list)

	created := h.do(http.MethodPost, "/v1/mechops/resource-types", map[string]any{
		"name":              "toll_robot",
		"display_name_zh":   "收费机器人",
		"display_name_en":   "Toll Robot",
		"category":          "field_device",
		"icon_key":          "robot",
		"status_source":     "edge_sample",
		"spec_schema_json":  `{"type":"object","properties":{"arm_no":{"type":"integer"}}}`,
		"subtype_defs_json": `["arm","gantry"]`,
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("POST custom type: status = %d, want 200 (body %s)", created.Status, created.Body)
	}

	after := h.do(http.MethodGet, "/v1/mechops/resource-types?page_size=200", nil, super)
	var list2 resourceTypeList
	after.JSON(t, &list2)

	if list2.Total != list.Total+1 {
		t.Fatalf("total %d → %d, want +1", list.Total, list2.Total)
	}
	found := false
	for _, it := range list2.Items {
		if it.Name == "toll_robot" {
			found = true
		}
	}
	if !found {
		t.Fatalf("new type absent from list (total=%d)", list2.Total)
	}
	// 自定义类型不是 builtin（不能污染 #1 的种子计数）
	var builtin int64
	if err := h.DB.Model(&mechops.ResourceType{}).
		Where("name = ? AND builtin = ?", "toll_robot", true).Count(&builtin).Error; err != nil {
		t.Fatalf("count custom builtin: %v", err)
	}
	if builtin != 0 {
		t.Fatal("custom type was created as builtin")
	}
}
