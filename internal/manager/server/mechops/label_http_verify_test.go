package mechops

// ---------------------------------------------------------------------------
// T-21 独立验证（QA）：**HTTP → biz → store 三层贯通**的关单门禁。
//
// 为什么单独在 server 包再写一遍：验收原文要的是「→ 必须 409 **且** error code
// 是 mechops.label_required（不是 mechops.conflict）」。这个 code 只由
// routes.go:mapError 的顺序 switch 决定，biz 层看不到它 —— 只在 biz 层断言
// errors.Is(err, ErrLabelRequired) 是**证不了**前端的触发条件的。
//
// 与工程师自测（routes_label_test.go 用假仓储）的区别：这里用真实 SQLite +
// 真实 store.Repo + 真实 chi 路由。假仓储能证明"分支顺序"，但证明不了
// "装好的生产那条链上真的会走到那个分支"。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	auditbiz "github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	store "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// qaLabelStack 是"真实库 + 真实路由"的一套装配。
type qaLabelStack struct {
	router chi.Router
	db     *gorm.DB
	repo   *store.Repo
	audit  *auditRowRecorder
}

// qaStackOpts 是装配的两种"故障注入"：
//
//	dropLabels   模拟 bootstrap 漏装配 Labels 端口（fail-closed → 501）
//	brokenLookup 模拟标注仓储查询失败（"查不了" → 500，不是 409）
type qaStackOpts struct {
	dropLabels   bool
	brokenLookup bool
}

// qaBrokenLabels 只让 GetLabel 失败，其余走真实仓储。
type qaBrokenLabels struct{ *store.Repo }

func (qaBrokenLabels) GetLabel(_ context.Context, _ uint64) (*biz.AlertLabelRow, error) {
	return nil, errors.New("qa: sqlite: database is locked")
}

// newQALabelStack 复刻 cmd/ongrid 的装配顺序：先 Migrate 两套 schema，再把
// **同一个** *store.Repo 交给 Labels / Alerts / Resources / Orders。
func newQALabelStack(t *testing.T) *qaLabelStack {
	t.Helper()
	return newQALabelStackWith(t, qaStackOpts{})
}

func newQALabelStackWith(t *testing.T, opts qaStackOpts) *qaLabelStack {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", name)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.Migrate(db, false); err != nil {
		t.Fatalf("mechops Migrate: %v", err)
	}
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("alert store Migrate: %v", err)
	}

	repo := store.New(db)
	var labels biz.LabelRepo = repo
	switch {
	case opts.dropLabels:
		labels = nil
	case opts.brokenLookup:
		labels = qaBrokenLabels{Repo: repo}
	}
	domain := biz.New(biz.Options{
		Labels: labels, Alerts: repo, Resources: repo, Orders: repo,
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))

	router := chi.NewRouter()
	rows := &auditRowRecorder{}
	router.Use(auditmw.AuditMiddleware(auditbiz.New(rows, nil)))
	router.Use(qaAdminTenant)
	handler.Register(router)
	return &qaLabelStack{router: router, db: db, repo: repo, audit: rows}
}

// qaAdminTenant 给每个请求塞一个 superuser 租户（域校验与权限闸门都靠它）。
func qaAdminTenant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
			UserID: 4242, Email: "qa@example.test", Role: "admin", IsSuperuser: true,
		})
		next.ServeHTTP(w, r)
	})
}

func (s *qaLabelStack) call(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// qaSeedResolvedOrder 造一条"告警已恢复、工单停在 resolved"的现场。
func (s *qaLabelStack) qaSeedResolvedOrder(t *testing.T) (incidentID, orderID uint64) {
	t.Helper()
	res := &mechops.Resource{
		ResourceCode: "CAM-QA-1", Name: "QA 摄像机", ResourceType: "camera",
		SiteID: 1, SectionCode: "S01", Dom: "dom:1", Enabled: true,
	}
	if err := s.db.Create(res).Error; err != nil {
		t.Fatalf("create resource: %v", err)
	}
	resolvedAt := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	inc := &alertmodel.Incident{
		Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
		Scope: "mechops", ScopeType: "resource", Severity: "critical",
		Status: alertmodel.StatusResolved, Title: "摄像机离线",
		DedupeKey:  biz.DedupeKey("mechops_server_unreachable", res.ID),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, res.ID),
		EventCount: 1, FirstFiredAt: resolvedAt, LastFiredAt: resolvedAt, ResolvedAt: &resolvedAt,
	}
	if err := s.db.Create(inc).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	order := &mechops.WorkOrder{
		OrderNo: "MO-QA-1", Title: "摄像机离线", PrimaryResourceID: res.ID,
		ResourceIDsJSON: fmt.Sprintf("[%d]", res.ID), IncidentID: &inc.ID,
		LevelCode: mechops.LevelP3, Status: mechops.OrderResolved,
		Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1",
		// T-29 起关单的第一道门禁是"处置措施未填"（零依赖，排在标注之前）。
		// 本文件量的是标注门禁的 HTTP 形状，所以 fixture 先满足第一道门。
		Resolution:      "已处置（QA fixture）",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}",
	}
	if err := s.db.Create(order).Error; err != nil {
		t.Fatalf("create order: %v", err)
	}
	return inc.ID, order.ID
}

// TestVerifyHTTPCloseWithoutLabelReturnsLabelRequiredCode 是验收 ① 的完整链路。
func TestVerifyHTTPCloseWithoutLabelReturnsLabelRequiredCode(t *testing.T) {
	s := newQALabelStack(t)
	incidentID, orderID := s.qaSeedResolvedOrder(t)

	// 未标注 → 409，且 code 必须是 mechops.label_required。
	rec := s.call(t, http.MethodPost,
		fmt.Sprintf("/v1/mechops/orders/%d/events", orderID),
		`{"to_status":"closed","note":"关单"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v（body=%s）", err, rec.Body.String())
	}
	if body.Code != "mechops.label_required" {
		t.Fatalf("code = %q, want mechops.label_required（拿到 mechops.conflict 说明 mapError 的 switch 顺序反了，关单三问弹窗就没有触发条件）", body.Code)
	}
	if body.Code == "mechops.conflict" {
		t.Fatal("门禁退化成了通用 conflict：前端无法把它与非法流转/复盘未提交区分开")
	}
	if !strings.Contains(body.Error, "mechops.label_required") {
		t.Fatalf("error 文本没带哨兵：%q", body.Error)
	}

	// 工单必须停在 resolved —— 409 不是"关了一半"。
	stored, err := s.repo.GetOrder(t.Context(), orderID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if stored.Status != mechops.OrderResolved || stored.ClosedAt != nil {
		t.Fatalf("409 之后 status=%s closed_at=%v, want resolved/nil",
			stored.Status, stored.ClosedAt)
	}

	// 标注（真实端点）→ 200
	put := s.call(t, http.MethodPost,
		fmt.Sprintf("/v1/mechops/alerts/%d/label", incidentID),
		`{"is_true":"false","root_cause_confirmed":"suspected","rework":"no","note":"QA"}`)
	if put.Code != http.StatusOK {
		t.Fatalf("POST label status = %d, want 200（body=%s）", put.Code, put.Body.String())
	}

	// 关单 → 200，且真的落库
	rec = s.call(t, http.MethodPost,
		fmt.Sprintf("/v1/mechops/orders/%d/events", orderID), `{"to_status":"closed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("已标注后关单 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	stored, err = s.repo.GetOrder(t.Context(), orderID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if stored.Status != mechops.OrderClosed || stored.ClosedAt == nil {
		t.Fatalf("关单后 status=%s closed_at=%v, want closed/非 nil",
			stored.Status, stored.ClosedAt)
	}
}

// 报表端点也要在真实链路上跑通：空窗口时比率是 null（不是 0）。
func TestVerifyHTTPLabelRateEmptyWindowIsNull(t *testing.T) {
	s := newQALabelStack(t)
	rec := s.call(t, http.MethodGet,
		"/v1/mechops/alerts/labels/rate?from=2026-01-01T00:00:00Z&to=2026-01-31T00:00:00Z", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var payload struct {
		Window struct {
			Basis string `json:"basis"`
		} `json:"window"`
		Overall struct {
			ResolvedIncidents int      `json:"resolved_incidents"`
			LabelRate         *float64 `json:"label_rate"`
		} `json:"overall"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if payload.Window.Basis != "resolved_at" {
		t.Fatalf("window.basis = %q, want resolved_at", payload.Window.Basis)
	}
	if payload.Overall.ResolvedIncidents != 0 {
		t.Fatalf("resolved_incidents = %d, want 0", payload.Overall.ResolvedIncidents)
	}
	if payload.Overall.LabelRate != nil {
		t.Fatalf("空窗口的 label_rate = %v, want null（0 会被读成「一条都没标」）",
			*payload.Overall.LabelRate)
	}
}

// 装配缺陷必须报成装配缺陷：门禁 fail-closed → 501 mechops.not_wired。
// 报成 409「确实没标注」会让运维去催用户标注，而真正要查的是 bootstrap。
func TestVerifyHTTPMissingLabelPortIsNotWired(t *testing.T) {
	s := newQALabelStackWith(t, qaStackOpts{dropLabels: true})
	_, orderID := s.qaSeedResolvedOrder(t)

	rec := s.call(t, http.MethodPost,
		fmt.Sprintf("/v1/mechops/orders/%d/events", orderID), `{"to_status":"closed"}`)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501（装配缺陷不能报成业务拒绝，body=%s）",
			rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.not_wired" {
		t.Fatalf("code = %q, want mechops.not_wired", body.Code)
	}
	if body.Code == "mechops.label_required" {
		t.Fatal("漏装配被报成了 label_required：运维会去催用户标注")
	}
}

// "查不到 ≠ 查不了"：查询失败必须 500（不放行、也不当业务拒绝）。
func TestVerifyHTTPLabelLookupFailureIs500(t *testing.T) {
	s := newQALabelStackWith(t, qaStackOpts{brokenLookup: true})
	_, orderID := s.qaSeedResolvedOrder(t)

	rec := s.call(t, http.MethodPost,
		fmt.Sprintf("/v1/mechops/orders/%d/events", orderID), `{"to_status":"closed"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500（查不了不能当成没标注，body=%s）",
			rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code == "mechops.label_required" || body.Code == "mechops.conflict" {
		t.Fatalf("code = %q：DB 故障被报成了业务拒绝", body.Code)
	}

	// 也不许放行：工单必须还在 resolved。
	stored, err := s.repo.GetOrder(t.Context(), orderID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if stored.Status != mechops.OrderResolved {
		t.Fatalf("查询失败时工单被放行了：status = %s", stored.Status)
	}
}

// 偏差 ③ 的支撑证据：导出复用 ActionMechopsAlertExport，靠 payload 的 dataset
// 区分两份数据集；标注写入则用 ActionMechopsAlertLabel 留痕（覆写也要留）。
func TestVerifyHTTPExportAuditCarriesDataset(t *testing.T) {
	s := newQALabelStack(t)
	incidentID, _ := s.qaSeedResolvedOrder(t)

	put := s.call(t, http.MethodPost,
		fmt.Sprintf("/v1/mechops/alerts/%d/label", incidentID),
		`{"is_true":"true","root_cause_confirmed":"confirmed","rework":"no"}`)
	if put.Code != http.StatusOK {
		t.Fatalf("POST label status = %d, want 200（body=%s）", put.Code, put.Body.String())
	}

	// 导出的窗口按 labeled_at（标注刚刚写入）。
	from := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	to := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	exp := s.call(t, http.MethodGet,
		fmt.Sprintf("/v1/mechops/alerts/labels/export?from=%s&to=%s", from, to), "")
	if exp.Code != http.StatusOK {
		t.Fatalf("export status = %d, want 200（body=%s）", exp.Code, exp.Body.String())
	}

	var labelAudits, exportAudits int
	var payload string
	for _, row := range s.audit.rows {
		switch row.Action {
		case "mechops_alert_label":
			labelAudits++
		case "mechops_alert_export":
			exportAudits++
			payload = row.PayloadJSON
		}
	}
	if labelAudits < 1 {
		t.Fatal("标注写入没有留痕：误报率就没有防篡改线了（设计 R-2）")
	}
	if exportAudits != 1 {
		t.Fatalf("导出审计行 = %d, want 1", exportAudits)
	}
	if !strings.Contains(payload, "mechops-eval-v1") {
		t.Fatalf("导出审计 payload 没有 dataset 标记，两份导出无法区分：%s", payload)
	}
}
