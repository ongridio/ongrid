package mechops

// ---------------------------------------------------------------------------
// r7 QA 独立验收：字典条目「物理停用」的 **HTTP 边界**（docs/22 §4.5 / §4.7）
//
// 与工程师自测（handler_code_dict_deprecation_test.go）不重名、不共用断言：
// 这里自己往版本表塞**旧行（deprecated_codes_json = NULL）**，再走真实路由核对
//
//	① POST /code-dict/versions 收 `deprecated_codes`（added 可为空）→ 201
//	② GET /code-dict/versions：旧行 `deprecated_codes_json` 是 JSON `null`
//	   （列可空、tag 没有 omitempty → 键在、值为 null），新行是 `[{code,name}]`
//	③ 审计：action 仍是 `mechops_code_dict_add_version`（Q-B 复用，**不新增**
//	   常量 → 审计 action 仍 10），payload 带 added_count / deprecated_count /
//	   deprecated_codes，且 `deprecated_codes` 只截前 20 条（21 条 → 20）
//	④ 守卫键仍是 `mechops:types:write`：非 A（V/S/字段）403 + 拒绝审计
//	⑤ 重复停用 409 `mechops.code_dict_duplicate`、两个清单都空 400 且不落库
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// qaR7DictPage 解 GET /code-dict/versions 的 writeItems 信封（保留原始 JSON，
// 为了区分"键不存在"与"键存在但为 null"）。
type qaR7DictPage struct {
	Items []map[string]json.RawMessage `json:"items"`
	Total int64                        `json:"total"`
}

func qaR7GetVersions(t *testing.T, s *crHTTPServer, dictType string) qaR7DictPage {
	t.Helper()
	rec := s.do(t, "GET", "/v1/mechops/code-dict/versions?dict_type="+dictType, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET versions = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var page qaR7DictPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode versions page: %v", err)
	}
	return page
}

func qaR7FindVersion(t *testing.T, page qaR7DictPage, version string) map[string]json.RawMessage {
	t.Helper()
	for _, it := range page.Items {
		var v string
		if raw, ok := it["version"]; ok {
			_ = json.Unmarshal(raw, &v)
		}
		if v == version {
			return it
		}
	}
	t.Fatalf("版本列表里找不到 %s（items=%d）", version, len(page.Items))
	return nil
}

func qaR7Payload(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode audit payload %q: %v", raw, err)
	}
	return out
}

// TestQAR7CodeDictDeprecateHTTPAndLegacyRowNull ①~⑤ 的主链。
func TestQAR7CodeDictDeprecateHTTPAndLegacyRowNull(t *testing.T) {
	s := newCRHTTPServer(t, "admin")

	// 旧行（加列之前写进去的）：deprecated_codes_json 是 nil（NULL）。
	s.repo.versions = []*mechops.CodeDictVersion{{
		ID: 1, DictType: "equ_position", Version: "v1",
		AddedCodesJSON: `[{"code":"ACC-1216-TUN","name":"1216 隧道"},` +
			`{"code":"ACC-1216-SEC","name":"1216 隧道变电所"}]`,
		DeprecatedCodesJSON: nil,
		EffectiveAt:         time.Now().Add(-24 * time.Hour),
		OwnerID:             1, Owner: "admin", Remark: "r60 基线",
	}}
	s.repo.nextVer = 2

	// ② 前的旧行形状：键在、值为 null（不是被 omitempty 省略掉）。
	page := qaR7GetVersions(t, s, "equ_position")
	oldRow := qaR7FindVersion(t, page, "v1")
	raw, present := oldRow["deprecated_codes_json"]
	if !present {
		t.Fatal("旧行的响应里没有 deprecated_codes_json 键（tag 加了 omitempty？前端的 parseDictEntries 会拿到 undefined）")
	}
	if string(raw) != "null" {
		t.Errorf("旧行 deprecated_codes_json = %s, want null（NULL 旧行必须能被读出）", string(raw))
	}

	// ① 停用一版：added_codes 显式给空数组 + deprecated 只给 code（name 后端派生）。
	rec := s.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_position","added_codes":[],`+
			`"deprecated_codes":[{"code":"ACC-1216-TUN"}],`+
			`"expected_version":"v1","remark":"停用 ACC-1216-TUN"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("停用一版 = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	var created mechops.CodeDictVersion
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created version: %v", err)
	}
	if created.Version != "v2" || created.AddedCodesJSON != "[]" {
		t.Errorf("created = version %q added %q, want v2 / \"[]\"", created.Version, created.AddedCodesJSON)
	}
	if created.DeprecatedCodesJSON == nil ||
		*created.DeprecatedCodesJSON != `[{"code":"ACC-1216-TUN","name":"1216 隧道"}]` {
		t.Errorf("created deprecated_codes_json = %v, want 派生 name 的 JSON", created.DeprecatedCodesJSON)
	}

	// ③ 审计：一条行、action 复用、payload 能分辨"纯停用的一版"。
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1（每追加一版 1 行）", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Action != "mechops_code_dict_add_version" {
		t.Errorf("审计 action = %q, want mechops_code_dict_add_version（Q-B 复用，不新增）", row.Action)
	}
	if row.ResourceID != "v2" || row.ResourceName != "equ_position" {
		t.Errorf("审计对象 = %q/%q, want v2/equ_position", row.ResourceID, row.ResourceName)
	}
	if row.Status != "success" {
		t.Errorf("审计 status = %q, want success", row.Status)
	}
	payload := qaR7Payload(t, row.PayloadJSON)
	if got := payload["dict_type"]; got != "equ_position" {
		t.Errorf("payload.dict_type = %v, want equ_position", got)
	}
	if got := payload["version"]; got != "v2" {
		t.Errorf("payload.version = %v, want v2", got)
	}
	if got, ok := payload["added_count"].(float64); !ok || got != 0 {
		t.Errorf("payload.added_count = %v, want 0（纯停用的一版）", payload["added_count"])
	}
	if got, ok := payload["deprecated_count"].(float64); !ok || got != 1 {
		t.Errorf("payload.deprecated_count = %v, want 1", payload["deprecated_count"])
	}
	codes, ok := payload["deprecated_codes"].([]any)
	if !ok || len(codes) != 1 || codes[0] != "ACC-1216-TUN" {
		t.Errorf("payload.deprecated_codes = %v, want [ACC-1216-TUN]", payload["deprecated_codes"])
	}
	if _, ok := payload["effective_at"]; !ok {
		t.Error("payload 缺 effective_at（既有字段不该被这次改动挤掉）")
	}

	// ② 后的 GET：旧行仍是 null，新行是 [{...}]。
	page = qaR7GetVersions(t, s, "equ_position")
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("版本数 = %d/%d, want 2（v1 旧行 + v2 停用版）", page.Total, len(page.Items))
	}
	if raw := qaR7FindVersion(t, page, "v1")["deprecated_codes_json"]; string(raw) != "null" {
		t.Errorf("停用之后旧行 v1 的 deprecated_codes_json = %s, want 仍为 null", string(raw))
	}
	newRaw, ok := qaR7FindVersion(t, page, "v2")["deprecated_codes_json"]
	if !ok {
		t.Fatal("v2 的响应缺 deprecated_codes_json 键")
	}
	// 列是 `*string`（TEXT 存 JSON 文本）→ 响应里是一层**字符串**，要解两次。
	var depJSON string
	if err := json.Unmarshal(newRaw, &depJSON); err != nil {
		t.Fatalf("v2 deprecated_codes_json 不是 JSON 字符串（%s）: %v", string(newRaw), err)
	}
	var depEntries []struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(depJSON), &depEntries); err != nil {
		t.Fatalf("decode v2 deprecated_codes_json %q: %v", depJSON, err)
	}
	if len(depEntries) != 1 || depEntries[0].Code != "ACC-1216-TUN" || depEntries[0].Name != "1216 隧道" {
		t.Errorf("v2 deprecated_codes_json = %+v, want 单条 ACC-1216-TUN/1216 隧道", depEntries)
	}

	// ⑤ 重复停用 → 409 duplicate（同一码只能停一次，不新增错误码）。
	rec = s.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_position","deprecated_codes":[{"code":"ACC-1216-TUN"}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复停用 = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	if code, _ := errBodyOf(t, rec); code != "mechops.code_dict_duplicate" {
		t.Errorf("重复停用 code = %q, want mechops.code_dict_duplicate", code)
	}

	// ⑤ 两个清单都空 → 400 invalid_argument，且版本表不增行。
	before := len(s.repo.versions)
	rec = s.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_position","added_codes":[],"deprecated_codes":[],"remark":"空的一版"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("added/deprecated 都空 = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if code, _ := errBodyOf(t, rec); code != "mechops.invalid_argument" {
		t.Errorf("两个清单都空的 code = %q, want mechops.invalid_argument", code)
	}
	if len(s.repo.versions) != before {
		t.Errorf("被拒的空版本落了库：%d → %d", before, len(s.repo.versions))
	}
}

// TestQAR7CodeDictDeprecateAuditCodesCap：`deprecated_codes` 只截前 20 条 code
// （§4.5：一版最多 200 条，审计 payload 不该被字典清单塞满；计数仍是全量）。
func TestQAR7CodeDictDeprecateAuditCodesCap(t *testing.T) {
	s := newCRHTTPServer(t, "admin")
	const n = 21

	added := make([]map[string]string, 0, n)
	codes := make([]map[string]string, 0, n)
	for i := 1; i <= n; i++ {
		code := fmt.Sprintf("CMP%03d", i)
		if i == 1 {
			added = append(added, map[string]string{"code": code, "name": "条目" + code})
		} else {
			added = append(added, map[string]string{"code": code, "name": "条目" + code})
		}
		codes = append(codes, map[string]string{"code": code})
	}
	body, err := json.Marshal(map[string]any{
		"dict_type": "component", "added_codes": added, "remark": "21 条组件码",
	})
	if err != nil {
		t.Fatalf("marshal v1 body: %v", err)
	}
	rec := s.do(t, "POST", "/v1/mechops/code-dict/versions", string(body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("v1（21 条） = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}

	body, err = json.Marshal(map[string]any{
		"dict_type": "component", "added_codes": []any{},
		"deprecated_codes": codes, "expected_version": "v1", "remark": "整批停用 21 条",
	})
	if err != nil {
		t.Fatalf("marshal v2 body: %v", err)
	}
	rec = s.do(t, "POST", "/v1/mechops/code-dict/versions", string(body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("v2（停用 21 条） = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	var created mechops.CodeDictVersion
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode v2: %v", err)
	}
	var dep []struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if created.DeprecatedCodesJSON == nil {
		t.Fatal("v2 的 deprecated_codes_json 是 nil，want 21 条")
	}
	if err := json.Unmarshal([]byte(*created.DeprecatedCodesJSON), &dep); err != nil {
		t.Fatalf("decode v2 deprecated_codes_json: %v", err)
	}
	if len(dep) != n {
		t.Fatalf("落库的停用条目 = %d 条, want %d（**库里**是全量，截断只发生审计）", len(dep), n)
	}
	if dep[0].Name != "条目CMP001" {
		t.Errorf("dep[0].Name = %q, want 从 v1 派生的 条目CMP001", dep[0].Name)
	}

	// 审计 payload：计数是全量 21，清单截到 20。
	if len(s.audit.rows) != 2 {
		t.Fatalf("审计行 = %d, want 2（两次 POST）", len(s.audit.rows))
	}
	payload := qaR7Payload(t, s.audit.rows[1].PayloadJSON)
	if got, ok := payload["deprecated_count"].(float64); !ok || int(got) != n {
		t.Errorf("payload.deprecated_count = %v, want %d（全量计数）", payload["deprecated_count"], n)
	}
	list, ok := payload["deprecated_codes"].([]any)
	if !ok {
		t.Fatalf("payload.deprecated_codes 类型 = %T, want 数组", payload["deprecated_codes"])
	}
	if len(list) != 20 {
		t.Errorf("payload.deprecated_codes = %d 条, want 20（只记前 20 条 code）", len(list))
	}
	if list[0] != "CMP001" || list[len(list)-1] != "CMP020" {
		t.Errorf("payload.deprecated_codes 首尾 = %v..%v, want CMP001..CMP020", list[0], list[len(list)-1])
	}
}

// TestQAR7CodeDictDeprecateHTTPForbidden：守卫键不变（`mechops:types:write`）——
// 非 A 打停用档 → 403 `mechops.forbidden`，且拒绝审计记的是那把键。
func TestQAR7CodeDictDeprecateHTTPForbidden(t *testing.T) {
	for _, role := range []string{"viewer", "mechops_section", "mechops_field"} {
		s := newCRHTTPServer(t, role)
		rec := s.do(t, "POST", "/v1/mechops/code-dict/versions",
			`{"dict_type":"equ_position","deprecated_codes":[{"code":"ST-C01"}]}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s 停用字典条目 = %d, want 403（body=%s）", role, rec.Code, rec.Body.String())
		}
		if code, _ := errBodyOf(t, rec); code != "mechops.forbidden" {
			t.Errorf("%s 的 403 code = %q, want mechops.forbidden", role, code)
		}
		if len(s.audit.rows) != 1 || s.audit.rows[0].Action != "mechops:types:write" {
			t.Errorf("%s 的拒绝审计 = %+v, want 1 行 mechops:types:write", role, s.audit.rows)
		}
		if len(s.repo.versions) != 0 {
			t.Errorf("%s 被拒后版本表落了 %d 行", role, len(s.repo.versions))
		}
	}

	// 读守卫没被这次改动收紧：viewer 持 types:list → GET 仍 200。
	s := newCRHTTPServer(t, "viewer")
	if rec := s.do(t, "GET", "/v1/mechops/code-dict/versions", ""); rec.Code != http.StatusOK {
		t.Errorf("viewer GET versions = %d, want 200（读守卫仍是 types:list）", rec.Code)
	}
}
