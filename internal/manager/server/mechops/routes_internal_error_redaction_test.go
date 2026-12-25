package mechops

// ---------------------------------------------------------------------------
// 500 mechops.internal 不再把 SQL/驱动原文甩给调用方
//
// 现场证据（deliverables/acc/C-M5-M9.md 的 DT-C-01）：响应体里能直接读到
// `Error 1064 (42000): You have an error in your SQL syntax; … near
// 'lines, COALESCE(SUM(CASE WHEN state = ? THEN 1 ELSE 0 END), 0) AS unentered'`
// —— 表结构、列名、别名全在里面。它对调用方没有任何用处（他改不了我们的 SQL），
// 只是白送一份结构图。
//
// 三条断言：
//
//	① 未分类错误的响应体里**不含**驱动/SQL 原文
//	② code 仍然是 mechops.internal（状态码与 code 不变，客户端的判断不受影响）
//	③ 有文案和 details 的那类 500（performance_invariant_broken）**不被压掉**
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

func TestInternalErrorBodyDoesNotLeakSQL(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/v1/mechops/stocktakes/1/items", nil)
	raw := `Error 1064 (42000): You have an error in your SQL syntax; check the manual ` +
		`near 'lines, COALESCE(SUM(CASE WHEN state = ? THEN 1 ELSE 0 END), 0) AS unentered FROM' at line 1`
	writeErr(rec, req, errors.New(raw))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500（状态码不能因为不吐原文而变）", rec.Code)
	}
	body := rec.Body.String()
	for _, leak := range []string{"Error 1064", "SQL syntax", "COALESCE", "mechops_stocktake", "SELECT"} {
		if strings.Contains(body, leak) {
			t.Fatalf("500 响应体仍透出 SQL 原文（含 %q）：%s", leak, body)
		}
	}
	var eb errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// code 与状态码是客户端的分支依据，必须一字不变。
	if eb.Code != "mechops.internal" {
		t.Fatalf("code = %q, want mechops.internal", eb.Code)
	}
	if eb.Error == "" {
		t.Fatal("500 的 error 文案不能是空串：客户端至少要知道\"这是服务端内部错误\"")
	}
}

func TestPerformanceInvariantInternalErrorKeepsItsDiagnostics(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/mechops/performance?period=2026-11&scope=all", nil)
	// T-49 读路径不变量：它也是 500，但文案是给人看的诊断，不是 SQL 泄露。
	err := biz.ErrPerfInvariantOnRead
	writeErr(rec, req, err)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var eb errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if eb.Code != "mechops.performance_invariant_broken" {
		t.Fatalf("code = %q, want mechops.performance_invariant_broken", eb.Code)
	}
	if eb.Error == "" || !strings.Contains(eb.Error, "mechops.performance_invariant_broken") {
		t.Fatalf("error = %q：不变量诊断文案被压掉了（压的只是 mechops.internal 那一档）", eb.Error)
	}
}
