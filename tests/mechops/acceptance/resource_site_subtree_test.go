package acceptance

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// GET /resources?site_code=... — 该点位及其整棵子树
//
// 现场：隧道机电设备不是挂在隧道那一个点位上，而是挂在隧道下面的桩号 /
// 车道 / 机柜。旧实现是 `site_code = ?` 精确匹配，所以「按 G3-YTS 筛」只命中
// 点位编码恰好等于 G3-YTS 的资产，隧道里几千台一台都筛不出来 —— 筛选口径与
// 分组口径（前端按祖宗节点归并）不一致，功能等于没做。
//
// 本用例建四级点位：路段 → 隧道 → 桩号 → 机柜，资产分别挂三级，
// 断言 site_code 过滤覆盖整棵子树，且导出与列表同口径。
// ---------------------------------------------------------------------------

// siteSubtreeRow is one GET /v1/mechops/resources item, trimmed to the fields
// this test asserts on.
type siteSubtreeRow struct {
	ID           uint64 `json:"id"`
	ResourceCode string `json:"resource_code"`
	SiteCode     string `json:"site_code"`
	SiteID       uint64 `json:"site_id"`
}

// createSite posts one site under parentID and returns its id.
func (h *harness) createSite(t *testing.T, code, nameZh, siteType string, parentID uint64) uint64 {
	t.Helper()
	got := h.do(http.MethodPost, "/v1/mechops/sites", map[string]any{
		"site_code": code, "name_zh": nameZh, "site_type": siteType,
		"parent_id": parentID, "props_json": "{}",
	}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("create site %s: status = %d (body %.300s)", code, got.Status, got.Body)
	}
	out := decodeAs[mechops.Site](t, got)
	if out.ID == 0 {
		t.Fatalf("create site %s returned no id", code)
	}
	return out.ID
}

// createTunnelDevice posts one tunnel_device asset on siteID.
func (h *harness) createTunnelDevice(t *testing.T, code string, siteID uint64) {
	t.Helper()
	got := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
		"resource_code": code, "name": "隧道机电 " + code,
		"resource_type": "tunnel_device", "subtype": "ventilation",
		"site_id": siteID, "props_json": "{}",
	}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("create resource %s: status = %d (body %.300s)", code, got.Status, got.Body)
	}
}

// subtreeCodes lists the resource codes the list endpoint returns for
// site_code=code.
func (h *harness) subtreeCodes(t *testing.T, code string) ([]string, int64) {
	t.Helper()
	got := h.do(http.MethodGet, "/v1/mechops/resources?site_code="+code+"&page_size=200", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("list site_code=%s: status = %d (body %.300s)", code, got.Status, got.Body)
	}
	page := decodeAs[resourceListOf[siteSubtreeRow]](t, got)
	codes := make([]string, 0, len(page.Items))
	for _, it := range page.Items {
		codes = append(codes, it.ResourceCode)
	}
	return codes, page.Total
}

// TestSiteCodeFiltersWholeSubtree is the regression this change exists for.
//
// 建成 路段 SEC-G3 → 隧道 SUB-YTS → 桩号 SUB-YTS-L1 → 机柜 SUB-YTS-L1-C1，
// 三台资产分别挂在隧道 / 桩号 / 机柜上：
//   - site_code=SUB-YTS     → 3 台（旧实现只有 1 台）
//   - site_code=SUB-YTS-L1  → 2 台（桩号 + 机柜，不含隧道本身）
//   - site_code=SUB-NOT-EXIST → 0 台（不退化成全量）
//   - 导出 site_code=SUB-YTS → 3 行数据
func TestSiteCodeFiltersWholeSubtree(t *testing.T) {
	h := newHarness(t)

	tunnelID := h.createSite(t, "SUB-YTS", "云台山隧道", "tunnel", h.DS.DomASectionID)
	stakeID := h.createSite(t, "SUB-YTS-L1", "云台山隧道左洞 K12+100", "stake", tunnelID)
	cabinetID := h.createSite(t, "SUB-YTS-L1-C1", "云台山隧道左洞 1# 机柜", "cabinet", stakeID)

	h.createTunnelDevice(t, "SUB-DEV-TUNNEL", tunnelID)
	h.createTunnelDevice(t, "SUB-DEV-STAKE", stakeID)
	h.createTunnelDevice(t, "SUB-DEV-CABINET", cabinetID)

	t.Run("tunnel returns its own asset and every descendant", func(t *testing.T) {
		codes, total := h.subtreeCodes(t, "SUB-YTS")
		if total != 3 {
			t.Fatalf("site_code=SUB-YTS total = %d, want 3 (codes=%v)", total, codes)
		}
		for _, want := range []string{"SUB-DEV-TUNNEL", "SUB-DEV-STAKE", "SUB-DEV-CABINET"} {
			if !contains(codes, want) {
				t.Errorf("site_code=SUB-YTS missing %s (codes=%v)", want, codes)
			}
		}
	})

	t.Run("stake returns itself and its cabinet but not the tunnel", func(t *testing.T) {
		codes, total := h.subtreeCodes(t, "SUB-YTS-L1")
		if total != 2 {
			t.Fatalf("site_code=SUB-YTS-L1 total = %d, want 2 (codes=%v)", total, codes)
		}
		if !contains(codes, "SUB-DEV-STAKE") || !contains(codes, "SUB-DEV-CABINET") {
			t.Errorf("site_code=SUB-YTS-L1 codes = %v, want the stake and cabinet assets", codes)
		}
		if contains(codes, "SUB-DEV-TUNNEL") {
			t.Errorf("site_code=SUB-YTS-L1 leaked the tunnel-level asset (codes=%v)", codes)
		}
	})

	t.Run("unknown code returns nothing instead of degrading to the whole ledger", func(t *testing.T) {
		codes, total := h.subtreeCodes(t, "SUB-NOT-EXIST")
		if total != 0 || len(codes) != 0 {
			t.Fatalf("site_code=SUB-NOT-EXIST total = %d (codes=%v), want 0", total, codes)
		}
	})

	t.Run("a non-tunnel node still filters by its own subtree", func(t *testing.T) {
		// 语义统一为「该点位及其下」，不对 tunnel 类型特判：收费站只是普通点位。
		codes, total := h.subtreeCodes(t, "SITE-G3-TOLL-01")
		if total == 0 {
			t.Fatalf("station subtree returned 0 rows, want the fixture assets mounted on it (codes=%v)", codes)
		}
	})

	t.Run("export follows the same subtree", func(t *testing.T) {
		got := h.do(http.MethodGet, "/v1/mechops/resources/export?site_code=SUB-YTS", nil, super)
		if got.Status != http.StatusOK {
			t.Fatalf("export: status = %d (body %.300s)", got.Status, got.Body)
		}
		rows := csvLines(got.Body)
		if len(rows) < 2 {
			t.Fatalf("export rows = %d, want header + 3", len(rows))
		}
		body := string(got.Body)
		for _, want := range []string{"SUB-DEV-TUNNEL", "SUB-DEV-STAKE", "SUB-DEV-CABINET"} {
			if !strings.Contains(body, want) {
				t.Errorf("export missing %s (rows=%d)", want, len(rows)-1)
			}
		}
		if data := len(rows) - 1; data != 3 {
			t.Errorf("export data rows = %d, want 3", data)
		}
	})

	t.Run("subtree resolution stays inside the caller's domains", func(t *testing.T) {
		// dom B 的操作员不该因为知道隧道编码就看到 dom A 的设备。
		got := h.do(http.MethodGet, "/v1/mechops/resources?site_code=SUB-YTS&page_size=200", nil, sectionB)
		if got.Status != http.StatusOK {
			t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
		}
		page := decodeAs[resourceListOf[siteSubtreeRow]](t, got)
		if page.Total != 0 {
			t.Fatalf("dom B caller saw %d rows of a dom A tunnel (items=%+v)", page.Total, page.Items)
		}
	})
}
