package mechops

// ---------------------------------------------------------------------------
// docs/22 §4.5 / §6 的 **HTTP 边界**验证（字典条目停用）
//
// 打三件事（都只能在"真实路由 + 真实 biz 用例 + 真实审计中间件"的链上验）：
//
//	① `POST /code-dict/versions` 收 `deprecated_codes`（added 可为空）→ 201，
//	   落库的版本行 `added_codes_json="[]"` + `deprecated_codes_json=[…]`；
//	② 审计：**复用** `mechops_code_dict_add_version`（不新增 action，仍 10 个），
//	   payload 里能分辨新增与停用（added_count / deprecated_count / deprecated_codes）；
//	③ `GET /code-dict/versions` 能读出 `deprecated_codes_json`；
//	   非 A（V/S）打这条写路由 → 403 `mechops.forbidden`（守卫键 types:write 不变）。
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func TestCodeDictDeprecateVersionHTTP(t *testing.T) {
	s := newCRHTTPServer(t, "admin")

	// ① 先落 v1（两个条目）：其中一个待会儿要停用。
	rec := s.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_position","added_codes":[`+
			`{"code":"ACC-1216-TUN","name":"1216 隧道"},`+
			`{"code":"ACC-1216-SEC","name":"1216 隧道变电所"}],"remark":"r60 基线"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("加 v1 = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}

	// ② 停用一版：added 为空、deprecated 只给 code（name 由后端从字典派生）。
	rec = s.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_position","deprecated_codes":[{"code":"ACC-1216-TUN"}],`+
			`"expected_version":"v1","remark":"停用 ACC-1216-TUN"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("停用一版 = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	var out mechops.CodeDictVersion
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode deprecate version: %v", err)
	}
	if out.Version != "v2" {
		t.Errorf("version = %q, want v2", out.Version)
	}
	if out.AddedCodesJSON != "[]" {
		t.Errorf("added_codes_json = %q, want \"[]\"（只停用的一版）", out.AddedCodesJSON)
	}
	if out.DeprecatedCodesJSON == nil ||
		*out.DeprecatedCodesJSON !=
			`[{"code":"ACC-1216-TUN","name":"1216 隧道"}]` {
		t.Errorf("deprecated_codes_json = %v, want 带 ACC-1216-TUN 且 name 从字典派生的 JSON",
			out.DeprecatedCodesJSON)
	}

	// ③ 审计：两次调用两条行，**同一个 action**；停用那条的 payload 里能分辨。
	if len(s.audit.rows) != 2 {
		t.Fatalf("审计行 = %d, want 2（每追加一版 1 行）", len(s.audit.rows))
	}
	stopRow := s.audit.rows[1]
	if stopRow.Action != "mechops_code_dict_add_version" {
		t.Errorf("停用版的审计 action = %q, want mechops_code_dict_add_version（复用，不新增）", stopRow.Action)
	}
	if !strings.Contains(stopRow.PayloadJSON, `"deprecated_count":1`) {
		t.Errorf("审计 payload 没记 deprecated_count：%s", stopRow.PayloadJSON)
	}
	if !strings.Contains(stopRow.PayloadJSON, "ACC-1216-TUN") {
		t.Errorf("审计 payload 没记停用清单：%s", stopRow.PayloadJSON)
	}
	if !strings.Contains(stopRow.PayloadJSON, `"added_count":0`) {
		t.Errorf("审计 payload 的 added_count 应为 0（纯停用的一版）：%s", stopRow.PayloadJSON)
	}
	// 新增那条的 payload 也带两个计数（口径统一，读日志的人不用记哪版有哪个字段）。
	if !strings.Contains(s.audit.rows[0].PayloadJSON, `"deprecated_count":0`) {
		t.Errorf("新增版的审计 payload 也该带 deprecated_count=0：%s", s.audit.rows[0].PayloadJSON)
	}

	// ④ GET 能读出停用列（v2 的停用 + v1 的 "[]"）。
	rec = s.do(t, "GET", "/v1/mechops/code-dict/versions?dict_type=equ_position", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("字典列表 = %d, want 200", rec.Code)
	}
	var page struct {
		Items []mechops.CodeDictVersion `json:"items"`
		Total int64                     `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode versions: %v", err)
	}
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("字典列表 = %+v, want 2 条（v1 + v2）", page)
	}
	seenDep := ""
	for _, it := range page.Items {
		if it.Version == "v2" && it.DeprecatedCodesJSON != nil {
			seenDep = *it.DeprecatedCodesJSON
		}
	}
	if !strings.Contains(seenDep, "ACC-1216-TUN") {
		t.Errorf("GET 里 v2 的 deprecated_codes_json = %q, want 含 ACC-1216-TUN", seenDep)
	}

	// ⑤ 重复停用 → 409 code_dict_duplicate（同一版已经停过这个码）。
	rec = s.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_position","deprecated_codes":[{"code":"ACC-1216-TUN"}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复停用 = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	if code, _ := errBodyOf(t, rec); code != "mechops.code_dict_duplicate" {
		t.Errorf("重复停用的 code = %q, want mechops.code_dict_duplicate（复用既有哨兵）", code)
	}

	// ⑥ 停用档的守卫键与新增档同一个（types:write）：非 A 打不了这条路由。
	for _, role := range []string{"viewer", "mechops_section"} {
		other := newCRHTTPServer(t, role)
		rec = other.do(t, "POST", "/v1/mechops/code-dict/versions",
			`{"dict_type":"equ_position","deprecated_codes":[{"code":"ACC-1216-TUN"}]}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s 停用字典条目 = %d, want 403（body=%s）", role, rec.Code, rec.Body.String())
		}
		if code, _ := errBodyOf(t, rec); code != "mechops.forbidden" {
			t.Errorf("%s 的 403 code = %q, want mechops.forbidden", role, code)
		}
		if len(other.audit.rows) != 1 || other.audit.rows[0].Action != "mechops:types:write" {
			t.Errorf("%s 的拒绝审计 = %+v, want 记 mechops:types:write", role, other.audit.rows)
		}
	}
}

// TestCodeDictDeprecateUnknownCodeHTTP：停一个字典里没有的码 → 400（不是 409/500）。
//
// 停用不可逆（docs/22 §4.8）：一条永远不生效的停用记录也要当场拒掉，否则
// "清单里少写一条/写错一条"会以 201 的样子落库。
func TestCodeDictDeprecateUnknownCodeHTTP(t *testing.T) {
	s := newCRHTTPServer(t, "admin")
	rec := s.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_position","deprecated_codes":[{"code":"ACC-9999-NONE"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("停用不存在的码 = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if code, _ := errBodyOf(t, rec); code != "mechops.invalid_argument" {
		t.Errorf("code = %q, want mechops.invalid_argument", code)
	}
	// 一个版本都没落（400 不该留下半截数据）。
	if len(s.repo.versions) != 0 {
		t.Errorf("被拒的请求落了 %d 个版本", len(s.repo.versions))
	}
}
