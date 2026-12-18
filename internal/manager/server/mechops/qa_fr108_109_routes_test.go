package mechops

// ---------------------------------------------------------------------------
// FR-108 / FR-109 的路由与错误映射**独立**验证（QA）
//
// 三条不变量，任何一条破了都不该合：
//
//	① 路由总数：h.r 注册 257 条（外加 h5/session 一条 = chi 路由表 258 条）；
//	   方案 A 的键面不动：mechopsperm.KeyCount 仍 45，且 RouteKeys() 里不出现
//	   任何新的 code_request / code_query / code_dict 键。
//	② 12 条新路由的**角色矩阵**（A/S/D/V/F 五档，逐条打）：这是"守卫键选对了"
//	   的黑盒证据 —— 键选错时表现出来的一定是某个角色多开或少开一条。
//	③ 9 个业务错误码 → HTTP 状态码的映射：顺序 switch 里业务哨兵必须排在
//	   通用兜底之前（排反了前端只看到 mechops.conflict）。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// TestQAFR109_RouteCountAndKeySurface 断言"加了 12 条路由、没加一个权限键"。
//
// 计数口径（与 routes.go 注释里那条 grep 警告一致：grep 会多算 2 行注释）：
//
//	PC  Register()    → 239 条
//	H5  RegisterH5()  → 16 条 h.r + 1 条 h5/session（不走 obj:act 守卫）
//	合计 h.r 注册      → 255 条（FR-109 新增的 12 条在 PC 组里）
func TestQAFR109_RouteCountAndKeySurface(t *testing.T) {
	s := newCRHTTPServer(t, "viewer")
	walk := func(r chi.Router) []string {
		var out []string
		if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			out = append(out, method+" "+route)
			return nil
		}); err != nil {
			t.Fatalf("chi.Walk: %v", err)
		}
		return out
	}
	pc := walk(s.router)
	if len(pc) != 239 {
		t.Errorf("PC 路由表条数 = %d, want 239", len(pc))
	}
	// H5 组是另一个入口（RegisterH5），单独数：16 条守卫路由 + 1 条匿名登录口。
	h5Router := chi.NewRouter()
	h5Handler := New(svc.New(biz.New(biz.Options{Config: biz.Config{Enabled: true}}), &routeIAM{doms: []string{"dom:1"}}))
	h5Handler.RegisterH5(h5Router)
	if got := len(walk(h5Router)); got != 17 {
		t.Errorf("H5 路由表条数 = %d, want 17（16 h.r + h5/session）", got)
	}
	// 12 条新路由逐条在表里（不靠总数推断）。
	wantNew := []string{
		"GET /v1/mechops/code-requests",
		"POST /v1/mechops/code-requests",
		"GET /v1/mechops/code-requests/{id}",
		"PATCH /v1/mechops/code-requests/{id}",
		"POST /v1/mechops/code-requests/{id}/submit",
		"POST /v1/mechops/code-requests/{id}/cancel",
		"POST /v1/mechops/code-requests/{id}/approve",
		"POST /v1/mechops/code-requests/{id}/reject",
		"GET /v1/mechops/code-dict/versions",
		"POST /v1/mechops/code-dict/versions",
		"GET /v1/mechops/code-query",
		"GET /v1/mechops/code-query/export",
	}
	present := map[string]bool{}
	for _, p := range pc {
		present[p] = true
	}
	for _, want := range wantNew {
		if !present[want] {
			t.Errorf("缺路由 %q", want)
		}
	}

	// 方案 A：键面冻结在 45，且路由上没有出现任何新的 code_* 键。
	if mechopsperm.KeyCount != 45 {
		t.Errorf("mechopsperm.KeyCount = %d, want 45（方案 A 不加键）", mechopsperm.KeyCount)
	}
	for _, k := range RouteKeys() {
		if len(k) > 8 && (k[8:] == "code" || containsFold(k, "code_request") || containsFold(k, "code_dict") || containsFold(k, "code-query")) {
			t.Errorf("路由上出现了新的编码域权限键：%q（方案 A 不允许）", k)
		}
		if !mechopsperm.Has(k) {
			t.Errorf("路由守卫键 %q 不在 45 键闭集里", k)
		}
	}
	// 五档角色的授权键数不因本次改动漂移（方案 A 的另一半）。
	want := map[string]int{
		mechopsperm.RoleAdmin: 45, mechopsperm.RoleOperator: 27, mechopsperm.RoleSection: 30,
		mechopsperm.RoleViewer: 15, mechopsperm.RoleField: 13,
	}
	for role, n := range want {
		grants := mechopsperm.Grants[role]
		if n == 45 && grants == nil {
			continue // A 的授权是 nil = 全部键
		}
		if len(grants) != n {
			t.Errorf("角色 %s 授权键数 = %d, want %d", role, len(grants), n)
		}
	}
}

func containsFold(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if len(s)-i >= len(sub) && s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestQAFR109_TwelveRoutesGuardMatrix 逐角色打 12 条新路由：方案 A 的五把钥匙
// 决定了每个角色该开哪几条。
//
// 期望值（"开" = 不是 403）：
//
//	                     A   S    D    V    F
//	GET    code-requests 开  开   开   开   开    resources:list
//	POST   code-requests 开  开   403  403  403   resources:write
//	GET    code-req/{id} 开  开   开   开   开    resources:list
//	PATCH  code-req/{id} 开  开   403  403  403   resources:write
//	POST   .../submit    开  开   403  403  403   resources:write
//	POST   .../cancel    开  开   403  403  403   resources:write
//	POST   .../approve   开  403  403  403  403   types:write（仅 A）
//	POST   .../reject    开  403  403  403  403   types:write（仅 A）
//	GET    code-dict     开  开   开   开   403   types:list
//	POST   code-dict     开  403  403  403  403   types:write（仅 A）
//	GET    code-query    开  开   开   开   开    resources:list
//	GET    .../export    开  开   开   403  403   resources:export
func TestQAFR109_TwelveRoutesGuardMatrix(t *testing.T) {
	roles := []struct {
		name    string
		role    string
		allowed map[string]bool
	}{
		{"A", "admin", map[string]bool{}},
		{"S", "mechops_section", map[string]bool{
			"approve": false, "reject": false, "dict-write": false,
		}},
		{"D", "user", map[string]bool{
			"create": false, "patch": false, "submit": false, "cancel": false,
			"approve": false, "reject": false, "dict-write": false,
		}},
		{"V", "viewer", map[string]bool{
			"create": false, "patch": false, "submit": false, "cancel": false,
			"approve": false, "reject": false, "dict-write": false, "export": false,
		}},
		{"F", "mechops_field", map[string]bool{
			"create": false, "patch": false, "submit": false, "cancel": false,
			"approve": false, "reject": false, "dict-write": false, "export": false,
			"dict-read": false,
		}},
	}

	for _, rc := range roles {
		rc := rc
		t.Run(rc.name, func(t *testing.T) {
			s := newCRHTTPServer(t, rc.role)
			// 一张 submitted 的单（申请人 999 ≠ 触发器里的 4242，避开四眼）。
			seeded := s.seedRequest(biz.CodeRequestSubmitted, 999, 1)

			type call struct {
				key, method, path, body string
			}
			calls := []call{
				{"list", http.MethodGet, "/v1/mechops/code-requests", ""},
				{"create", http.MethodPost, "/v1/mechops/code-requests",
					`{"dom":"dom:1","system_code":"XT5","equ_code":"SB010","equ_position_code":"ST-T01"}`},
				{"get", http.MethodGet, fmt.Sprintf("/v1/mechops/code-requests/%d", seeded.ID), ""},
				{"patch", http.MethodPatch, fmt.Sprintf("/v1/mechops/code-requests/%d", seeded.ID), `{"purpose":"x"}`},
				{"submit", http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/submit", seeded.ID), ""},
				{"cancel", http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/cancel", seeded.ID), ""},
				{"approve", http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", seeded.ID), ""},
				{"reject", http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/reject", seeded.ID), `{"reason":"x"}`},
				{"dict-read", http.MethodGet, "/v1/mechops/code-dict/versions", ""},
				{"dict-write", http.MethodPost, "/v1/mechops/code-dict/versions",
					`{"dict_type":"equ_name","added_codes":[{"code":"SB900","name":"x"}]}`},
				{"query", http.MethodGet, "/v1/mechops/code-query?keyword=x", ""},
				{"export", http.MethodGet, "/v1/mechops/code-query/export?keyword=x", ""},
			}
			for _, c := range calls {
				rec := s.do(t, c.method, c.path, c.body)
				wantAllowed, decided := rc.allowed[c.key]
				if !decided {
					wantAllowed = true // 没在表里点名的 = 该角色持有这把钥匙
				}
				isForbidden := rec.Code == http.StatusForbidden
				if wantAllowed && isForbidden {
					t.Errorf("%s %s 被 403 挡了（角色 %s 应持有守卫键）：%.200s",
						c.method, c.path, rc.role, rec.Body.String())
				}
				if !wantAllowed && !isForbidden {
					t.Errorf("%s %s 返回 %d（角色 %s 不该有这把钥匙）：%.200s",
						c.method, c.path, rec.Code, rc.role, rec.Body.String())
				}
			}
		})
	}
}

// TestQAFR109_ErrorCodeMapping 九个业务码 → HTTP 状态码：业务哨兵必须排在通用
// 兜底（ErrForbidden / ErrConflict / ErrInvalid）之前。
func TestQAFR109_ErrorCodeMapping(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"self_approval", biz.ErrCodeSelfApproval, http.StatusForbidden, "mechops.code_self_approval"},
		{"approve_forbidden", biz.ErrCodeApproveForbidden, http.StatusForbidden, "mechops.code_approve_forbidden"},
		{"dom_forbidden", biz.ErrCodeDomForbidden, http.StatusForbidden, "mechops.code_dom_forbidden"},
		{"export_forbidden", biz.ErrCodeExportForbidden, http.StatusForbidden, "mechops.code_export_forbidden"},
		{"state_invalid", biz.ErrCodeRequestState, http.StatusConflict, "mechops.code_request_state_invalid"},
		{"dict_duplicate", biz.ErrCodeDictDuplicate, http.StatusConflict, "mechops.code_dict_duplicate"},
		{"dict_version_conflict", biz.ErrCodeDictVersionConflict, http.StatusConflict, "mechops.code_dict_version_conflict"},
		{"code_not_approved", biz.ErrCodeNotApproved, http.StatusConflict, "mechops.code_not_approved"},
		{"dict_missing", biz.ErrCodeDictMissing, http.StatusBadRequest, "mechops.code_dict_missing"},
		// 通用兜底不能被新码抢走（顺序反了会把既有 409/400 变成业务码）。
		{"generic_conflict", errs.ErrConflict, http.StatusConflict, "mechops.conflict"},
		{"generic_invalid", errs.ErrInvalid, http.StatusBadRequest, "mechops.invalid_argument"},
		{"generic_forbidden", errs.ErrForbidden, http.StatusForbidden, "mechops.forbidden"},
	}
	for _, tc := range cases {
		status, code := mapError(tc.err)
		if status != tc.status || code != tc.code {
			t.Errorf("%s: mapError = (%d, %q), want (%d, %q)", tc.name, status, code, tc.status, tc.code)
		}
	}
}

// TestQAFR108_ExportHeadersCarryProvinceColumns 导出列序是契约：既有 25 列一个
// 都不动，6 个省标列追加在末尾（老脚本按列名解析不受影响）。
func TestQAFR108_ExportHeadersCarryProvinceColumns(t *testing.T) {
	if got := len(svc.ResourceExportHeader); got != 31 {
		t.Fatalf("台账导出表头 = %d 列, want 31（25 + 6 个省标列）", got)
	}
	first25 := svc.ResourceExportHeader[:25]
	wantPrefix := []string{
		"resource_code", "name", "resource_type", "subtype", "status", "lifecycle_state",
		"site_code", "section_code", "dom", "ip", "port", "protocol", "vendor", "model",
		"serial_no", "owner_team", "stake_number", "maintenance_vendor", "manufacturer",
		"install_date", "warranty_until", "labels_json", "props_json", "created_at", "last_seen_at",
	}
	for i, col := range wantPrefix {
		if first25[i] != col {
			t.Errorf("既有列第 %d 列 = %q, want %q（既有列序不许动）", i+1, first25[i], col)
		}
	}
	wantTail := []string{
		"legacy_code", "equip_name_code", "equip_position_code", "equip_position",
		"std_status", "code_state",
	}
	for i, col := range wantTail {
		if svc.ResourceExportHeader[25+i] != col {
			t.Errorf("新增列第 %d 列 = %q, want %q", 25+i+1, svc.ResourceExportHeader[25+i], col)
		}
	}
	if got := len(svc.CodeQueryExportHeader); got != 13 {
		t.Errorf("编码查询导出表头 = %d 列, want 13", got)
	}
}
