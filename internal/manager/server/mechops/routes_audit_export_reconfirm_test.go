package mechops

// ---------------------------------------------------------------------------
// FR-903「导出需二次授权」（DT-C-08）的 HTTP 层验收
//
// 缺陷原文：`exportAudit` 只校验权限键 `mechops:audit:export`，无二次认证/审批/口令。
// 修法：导出必须带一句**导出理由**（头 `X-Confirm-Reason` 或查询参数
// `confirm_reason`，≥4 字），缺失/过短 → 400；通过后理由进审计 payload。
//
// 五条断言：
//
//	① 只有权限键、没有理由 → 400 mechops.invalid_argument（不是 403，也不导出字节）
//	② 理由过短（"ok"）→ 同样是 400（走过场的确认等于没有确认）
//	③ 请求头带理由 → 200 + CSV + 审计 payload 里有 reason
//	④ 查询参数带理由（浏览器下载链接只能用它）→ 200 + 审计 payload 里有 reason
//	⑤ 被拒的尝试也留一条 failure 审计（谁在什么时候试图导出、缺什么）
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// auditExportRepo 是只读审计端口的最小替身：一行 A 域数据。
type auditExportRepo struct{ rows []*biz.AuditRow }

func (r *auditExportRepo) ListInDomain(_ context.Context, _ biz.AuditQuery) ([]*biz.AuditRow, int64, error) {
	return r.rows, int64(len(r.rows)), nil
}

func (r *auditExportRepo) ListByResource(_ context.Context, _ uint64, _ []string, _, _ *time.Time) ([]*biz.AuditRow, int64, error) {
	return nil, 0, nil
}

// newAuditExportRouter 装出"有 mechops:audit:export 的管理员 + 可读审计端口"的栈。
func newAuditExportRouter(t *testing.T) (chi.Router, *auditRowRecorder) {
	t.Helper()
	recorder := &auditRowRecorder{}
	rows := &auditExportRepo{rows: []*biz.AuditRow{{
		ID: 1, OccurredAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
		UserEmail: "admin@example.test", Action: "mechops_spare_part_create",
		ResourceType: "mechops", ResourceID: "1", Status: "success", Dom: "dom-a",
	}}}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withAdminTenant)
	New(svc.New(biz.New(biz.Options{Audit: rows}), nil)).Register(router)
	return router, recorder
}

func doAuditExport(router chi.Router, path, headerReconfirm string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if headerReconfirm != "" {
		req.Header.Set(auditExportConfirmHeader, headerReconfirm)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestAuditExportWithoutConfirmReasonIsRefused(t *testing.T) {
	router, recorder := newAuditExportRouter(t)
	rec := doAuditExport(router, "/v1/mechops/audit/export", "")

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（没写导出理由的审计导出必须被拒；body=%s）",
			rec.Code, rec.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument（缺的是必填理由，不是权限）", body.Code)
	}
	// 错误文案必须告诉调用方"补什么"，否则前端只能猜。
	for _, want := range []string{auditExportConfirmHeader, auditExportConfirmQuery} {
		if !strings.Contains(body.Error, want) {
			t.Errorf("错误文案没提到 %q：%s", want, body.Error)
		}
	}
	// 一个字节的审计数据都不能出去（连表头都不给：给了表头就等于"导出了一份空文件"）。
	if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("被拒的请求仍然回了 CSV：%q", ct)
	}
	// 被拒的尝试也留痕（failure + reconfirm=missing）。
	if len(recorder.rows) != 1 {
		t.Fatalf("审计行数 = %d, want 1", len(recorder.rows))
	}
	row := recorder.rows[0]
	if row.Action != auditmodel.ActionMechopsAuditExport {
		t.Fatalf("审计 action = %q, want %q", row.Action, auditmodel.ActionMechopsAuditExport)
	}
	if row.Status != auditmodel.StatusFailure {
		t.Fatalf("审计状态 = %q, want failure", row.Status)
	}
	if !strings.Contains(string(row.PayloadJSON), `"reconfirm":"missing"`) {
		t.Fatalf("审计 payload 没写明缺的是二次授权：%s", string(row.PayloadJSON))
	}
}

func TestAuditExportWithTooShortReasonIsRefused(t *testing.T) {
	router, _ := newAuditExportRouter(t)
	// "ok" 是走过场：确认必须留下能读的理由。
	rec := doAuditExport(router, "/v1/mechops/audit/export", "ok")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（理由过短等于是走过场）", rec.Code)
	}
	// 全空白的头同样不算。
	rec = doAuditExport(router, "/v1/mechops/audit/export", "     ")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（纯空白不是理由）", rec.Code)
	}
}

func TestAuditExportWithConfirmHeaderSucceedsAndRecordsReason(t *testing.T) {
	router, recorder := newAuditExportRouter(t)
	const reason = "2026Q4 内审取证"
	rec := doAuditExport(router, "/v1/mechops/audit/export", reason)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, svc.AuditExportHeader[0]) {
		t.Fatalf("CSV 缺表头：%.120s", body)
	}
	if !strings.Contains(body, "mechops_spare_part_create") {
		t.Fatalf("CSV 缺数据行：%.200s", body)
	}
	if len(recorder.rows) != 1 || recorder.rows[0].Status != auditmodel.StatusSuccess {
		t.Fatalf("审计行 = %+v, want 一条 success", recorder.rows)
	}
	// 二次授权唯一的产物就是这句理由 —— 不记它等于这一步什么都没留下。
	payload := string(recorder.rows[0].PayloadJSON)
	if !strings.Contains(payload, reason) {
		t.Fatalf("审计 payload 没记导出理由：%s", payload)
	}
	if !strings.Contains(payload, `"rows":1`) {
		t.Fatalf("审计 payload 没记导出行数：%s", payload)
	}
}

func TestAuditExportWithConfirmQuerySucceeds(t *testing.T) {
	router, recorder := newAuditExportRouter(t)
	// 浏览器的下载链接只能带查询参数（带不了自定义头）。
	rec := doAuditExport(router, "/v1/mechops/audit/export?confirm_reason=季度+审计+抽样", "")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(recorder.rows) != 1 {
		t.Fatalf("审计行数 = %d, want 1", len(recorder.rows))
	}
	if !strings.Contains(string(recorder.rows[0].PayloadJSON), "季度 审计 抽样") {
		t.Fatalf("查询参数里的理由没落进审计：%s", string(recorder.rows[0].PayloadJSON))
	}
}

// TestAuditExportHeaderWinsOverQuery：两个都带时以请求头为准（头的载体更可信：
// 不进 URL，不会被日志/历史复现）。
func TestAuditExportHeaderWinsOverQuery(t *testing.T) {
	router, recorder := newAuditExportRouter(t)
	rec := doAuditExport(router, "/v1/mechops/audit/export?confirm_reason=查询参数里的理由",
		"请求头里的理由")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	payload := string(recorder.rows[0].PayloadJSON)
	if !strings.Contains(payload, "请求头里的理由") || strings.Contains(payload, "查询参数里的理由") {
		t.Fatalf("理由取值不对（应取请求头）：%s", payload)
	}
}
