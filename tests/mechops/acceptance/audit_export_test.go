package acceptance

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// secretPattern is the G-1 credential/plaintext scan (SRS #28 / #30 / NFR-04).
var secretPattern = regexp.MustCompile(`(?i)(password|passwd|secret|credential|api[_-]?key|token\s*[:=]\s*\S{8,})`)

// TestSRS81_28_SixMutationsAreAudited is SRS 8.1 #28 (FR-601).
//
// 执行 6 类变更操作各 1 次（资源 CRUD / 模板 / 采集 / 规则 / 告警 / 工单，
// 夹具 FX_MUTATIONS=6）→ audit_logs 增量 =6；每条含 actor / obj / act / trace；
// 对新增行执行 G-1 凭据明文正则，命中 =0。
func TestSRS81_28_SixMutationsAreAudited(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := h.DS.IncidentsIn(fixtures.DomA)[0]

	// 6 类变更，各 1 次（顺序固定，便于逐项对照增量）
	ops := []struct {
		name string
		run  func() response
	}{
		{"资源 CRUD", func() response {
			return h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
				"resource_code": "FX-AUDIT-0001", "name": "审计夹具资源",
				"resource_type": "camera", "subtype": "bullet",
				"site_id": h.DS.DomAStationID, "labels_json": "{}", "props_json": "{}",
			}, super)
		}},
		{"类型模板", func() response {
			return h.do(http.MethodPost, "/v1/mechops/resource-types", map[string]any{
				"name": "audit_type", "display_name_zh": "审计类型", "display_name_en": "Audit",
				"category": "it_infra", "icon_key": "x", "status_source": "edge_sample",
				"spec_schema_json": `{"type":"object"}`, "subtype_defs_json": `["a"]`,
			}, super)
		}},
		{"采集", func() response {
			return h.do(http.MethodPost, "/v1/mechops/collect/profiles", map[string]any{
				"profile_code": "fx-audit-profile", "name": "审计采集模板",
				"resource_type": "camera", "protocol": "onvif",
				"interval_seconds": 60, "timeout_ms": 3000, "retry_max": 0,
			}, super)
		}},
		{"规则", func() response {
			return h.do(http.MethodPost, "/v1/mechops/rule-templates", map[string]any{
				"template_code": "fx_audit_rule", "name_zh": "审计规则", "name_en": "Audit rule",
				"resource_type": "camera", "level_code": "P3",
				"expr_template":       `mechops_camera_online{resource_type="camera"} == 0`,
				"eval_window_seconds": 300, "for_duration_seconds": 300, "enabled": true,
			}, super)
		}},
		{"告警", func() response {
			return h.do(http.MethodPost, "/v1/mechops/alerts/"+uitoa(inc.ID)+"/silence",
				map[string]any{
					"until":  time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339),
					"reason": "fixture audit",
				}, super)
		}},
		{"工单", func() response {
			return h.do(http.MethodPost, "/v1/mechops/orders", map[string]any{
				"incident_id": inc.ID, "level_code": "P3", "title": "审计夹具工单",
			}, super)
		}},
	}

	const fxMutations = 6
	if len(ops) != fxMutations {
		t.Fatalf("ops = %d, want %d (FX_MUTATIONS)", len(ops), fxMutations)
	}

	before := h.auditCount("")
	var perOp []int64
	for _, op := range ops {
		cur := h.auditCount("")
		got := op.run()
		if got.Status != http.StatusOK {
			t.Fatalf("%s: status = %d (body %.300s)", op.name, got.Status, got.Body)
		}
		delta := h.auditCount("") - cur
		perOp = append(perOp, delta)
		if delta != 1 {
			t.Errorf("%s: audit_logs +%d, want +1（action=%s 未写成功审计）", op.name, delta, op.name)
		}
	}
	total := h.auditCount("") - before
	if total != fxMutations {
		var names []string
		for i, op := range ops {
			names = append(names, op.name+"="+itoa(uint64(perOp[i])))
		}
		t.Fatalf("audit_logs 增量 = %d, want %d（逐项：%s）", total, fxMutations, strings.Join(names, " "))
	}

	// 每条审计行的字段完整性 + G-1
	rows := h.auditRows("")
	var missing []string
	for _, r := range rows[before:len(rows)] {
		if r.Action == "" {
			missing = append(missing, "act")
		}
		if r.ResourceType == "" {
			missing = append(missing, "obj")
		}
		if r.UserEmail == "" || r.UserID == nil {
			missing = append(missing, "actor")
		}
		if r.RequestID == "" {
			missing = append(missing, "trace")
		}
		if secretPattern.MatchString(r.PayloadJSON) || secretPattern.MatchString(r.ResourceName) ||
			secretPattern.MatchString(r.ErrorMessage) {
			t.Errorf("G-1 命中：audit row %d 含凭据明文（action=%s payload=%s）",
				r.ID, r.Action, r.PayloadJSON)
		}
	}
	if len(missing) > 0 {
		t.Errorf("审计行缺字段 %v（actor/dom/obj/act/trace）", dedupeStrings(missing))
	}
}

func dedupeStrings(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// TestSRS81_30_ExportColumnListsAndRedaction is SRS 8.1 #30 (FR-603).
//
// GET /audit/export、GET /resources/export → 按 HLD 11.5 导出 CSV 列清单
// 逐行扫描敏感字段；两处首列固定、含 dom；含 credential/secret/明文口令行 =0；
// 导出动作审计增量 =1（每个导出各 1 行）。
func TestSRS81_30_ExportColumnListsAndRedaction(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	h.seedAuditRows(t) // 夹具侧 2 条 mechops 审计（A/B 各 1）

	cases := []struct {
		name   string
		path   string
		header []string
		// domCol is the index of the dom column in the CSV.
		domCol int
	}{
		{
			name: "/resources/export",
			path: "/v1/mechops/resources/export",
			header: []string{
				"resource_code", "name", "resource_type", "subtype", "status", "lifecycle_state",
				"site_code", "section_code", "dom", "ip", "port", "protocol", "vendor", "model",
				"serial_no", "owner_team", "stake_number", "maintenance_vendor", "manufacturer",
				"install_date", "warranty_until", "labels_json", "props_json", "created_at", "last_seen_at",
				// FR-108 追加 6 列（省标元数据 + 派生 std_status + 赋码状态），
				// **追加在末尾**：既有 25 列的名字与位置一个都没动。
				"legacy_code", "equip_name_code", "equip_position_code", "equip_position",
				"std_status", "code_state",
			},
			domCol: 8,
		},
		{
			name: "/audit/export",
			// `confirm_reason` 是 FR-903「导出需二次授权」的确认理由（DT-C-08）：
			// 缺它 → 400 mechops.invalid_argument（不是 403：请求缺了必填的理由）。
			path: "/v1/mechops/audit/export?confirm_reason=SRS+8.1+30+列清单取证",
			header: []string{
				"id", "occurred_at", "user_email", "action", "resource_type",
				"resource_id", "status", "dom", "trace",
			},
			domCol: 7,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := h.auditCount("")
			got := h.do(http.MethodGet, tc.path, nil, super)
			if got.Status != http.StatusOK {
				t.Fatalf("status = %d (body %.200s)", got.Status, got.Body)
			}
			rows := csvLines(got.Body)
			if len(rows) == 0 {
				t.Fatal("empty CSV")
			}
			if strings.Join(rows[0], ",") != strings.Join(tc.header, ",") {
				t.Fatalf("header = %v\nwant %v", rows[0], tc.header)
			}
			if rows[0][0] != tc.header[0] {
				t.Fatalf("首列 = %q, want %q", rows[0][0], tc.header[0])
			}
			if !contains(tc.header, "dom") {
				t.Fatal("列清单缺 dom")
			}
			// 敏感字段扫描（G-1）
			for i, row := range rows[1:] {
				if len(row) != len(tc.header) {
					t.Fatalf("row %d has %d columns, want %d", i+1, len(row), len(tc.header))
				}
				if secretPattern.MatchString(strings.Join(row, ",")) {
					t.Errorf("row %d 含凭据明文: %v", i+1, row)
				}
				if row[tc.domCol] == "" {
					// 超管 /audit/export 只对设备行回填 dom（r23 起）：导出动作
					// 自身（mechops_resources_export / mechops_audit_export）没有
					// 资源对象，dom 列本就为空，不再要求非空。
					allowEmpty := tc.name == "/audit/export" && len(row) > 3 &&
						(row[3] == "mechops_resources_export" || row[3] == "mechops_audit_export")
					if !allowEmpty {
						t.Errorf("row %d dom 列为空: %v", i+1, row)
					}
				}
			}
			// 导出动作审计增量 =1
			if delta := h.auditCount("") - before; delta != 1 {
				t.Errorf("导出动作 audit_logs +%d, want +1", delta)
			}
			// 导出动作的 action 常量
			rowsAudit := h.auditRows("")
			last := rowsAudit[len(rowsAudit)-1]
			wantAction := map[string]string{
				"/resources/export": "mechops_resources_export",
				"/audit/export":     "mechops_audit_export",
			}[tc.name]
			if last.Action != wantAction {
				t.Errorf("导出审计 action = %q, want %q", last.Action, wantAction)
			}
			t.Logf("%s rows=%d", tc.name, len(rows)-1)
		})
	}

	// 写侧与读侧现在共用 auditctx.ResourceMechops（D-7 已修，见
	// store/view_audit.go 与 TestAuditPageSeesAPIRows）。这里只保留写入侧的
	// 存在性检查：导出动作本身必须留下审计行，写不进去就不是查询的问题。
	var mechopsRows int64
	if err := h.DB.Model(&auditmodel.Log{}).
		Where("resource_type = ?", auditctx.ResourceMechops).Count(&mechopsRows).Error; err != nil {
		t.Fatalf("count mechops audit rows: %v", err)
	}
	if mechopsRows == 0 {
		t.Fatal("no audit row with resource_type=mechops; D-2 审计写入可能回退")
	}
	t.Logf("info: audit_logs 中 resource_type=mechops 的行 = %d", mechopsRows)
}
