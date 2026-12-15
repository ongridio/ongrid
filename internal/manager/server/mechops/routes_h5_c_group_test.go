package mechops

// ---------------------------------------------------------------------------
// PRD-001 v1.1 C 组残余缺陷的 HTTP 层回归：
//
//	DT-C2-05 未映射企微身份 → 403 code=h5_identity_unmapped；H5 401 是 JSON 信封
//	DT-C2-07 GET /h5/resources/{code} 设备卡带 FA / 最近 3 单 / 知识 / 下一步
//	DT-C-07  会话绑定终端 + 中间件拒绝换终端重放
//	FR-501   H5 离线巡检一次收整条 run + /h5/sync 幂等重放
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auth"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// --- minimal ports for the HTTP regressions ---------------------------------

type c2H5Identity struct {
	id  *biz.H5Identity
	err error
}

func (f c2H5Identity) ExchangeCode(context.Context, string) (*biz.H5Identity, error) {
	return f.id, f.err
}

type c2FaRepo struct {
	biz.FaRepo
	fas map[uint64]*mechops.FunctionalAsset
}

func (f *c2FaRepo) FAsOfResource(_ context.Context, resourceID uint64) ([]uint64, error) {
	out := make([]uint64, 0, len(f.fas))
	for id, fa := range f.fas {
		if fa != nil && fa.ID != 0 {
			// 测试夹具只挂一台设备：所有 FA 都视为它的归属；真实归属由 store 决定。
			_ = resourceID
			out = append(out, id)
		}
	}
	return out, nil
}

func (f *c2FaRepo) GetFA(_ context.Context, id uint64) (*mechops.FunctionalAsset, error) {
	if fa, ok := f.fas[id]; ok {
		return fa, nil
	}
	return nil, fmt.Errorf("%w: fa", errs.ErrNotFound)
}

type c2KnowledgeRepo struct {
	biz.KnowledgeRepo
	rows []*mechops.KnowledgeEntry
}

func (f *c2KnowledgeRepo) ListEntries(_ context.Context, _ biz.KnowledgeQuery) ([]*mechops.KnowledgeEntry, int64, error) {
	return f.rows, int64(len(f.rows)), nil
}

// --- DT-C2-05 -----------------------------------------------------------------

func TestH5SessionUnmappedIdentityUsesDedicatedCode(t *testing.T) {
	domain := biz.New(biz.Options{
		H5Identity: c2H5Identity{err: fmt.Errorf("%w: %w: wecom user acc-nobody has no platform account",
			errs.ErrForbidden, biz.ErrH5IdentityUnmapped)},
		H5Issuer: c2NoopIssuer{},
	})
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	h.RegisterH5(r)

	req := httptest.NewRequest(http.MethodPost, "/v1/mechops/h5/session", strings.NewReader(`{"code":"acc-nobody"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("未映射身份 = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("403 不是 JSON 信封：%q", rec.Body.String())
	}
	if body.Code != "h5_identity_unmapped" {
		t.Fatalf("code = %q, want h5_identity_unmapped（不是笼统 mechops.forbidden）", body.Code)
	}
	if !strings.Contains(body.Error, "no platform account") {
		t.Fatalf("error = %q，应保留可读原因", body.Error)
	}
}

type c2NoopIssuer struct{}

func (c2NoopIssuer) IssueH5Token(context.Context, *biz.H5Identity, int) (string, error) {
	return "tok", nil
}

// TestH5UnauthorizedIsJSONEnvelopeThroughRouter：带 auth 中间件的 H5 路由组
// 匿名请求返回 JSON `{error, code}`（不是纯文本 missing bearer token）。
func TestH5UnauthorizedIsJSONEnvelopeThroughRouter(t *testing.T) {
	signer := auth.NewSigner("test-secret-0123456789", time.Hour, 24*time.Hour)
	domain := biz.New(biz.Options{})
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	r.Group(func(h5 chi.Router) {
		h5.Use(auth.MiddlewareWithOptions(signer, auth.Options{
			AllowCookie: true, CookieName: biz.H5SessionCookieName,
			PublicPaths: []string{"/v1/mechops/h5/session"},
		}))
		h.RegisterH5(h5)
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/h5/me", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 /h5/me = %d, want 401", rec.Code)
	}
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("401 不是 JSON 信封：%q", rec.Body.String())
	}
	if body.Error == "" || body.Code != "mechops.unauthenticated" {
		t.Fatalf("401 body = %+v, want error 非空 + code=mechops.unauthenticated", body)
	}
}

// --- DT-C-07 终端绑定（会话签发 → cookie → 逐请求核对）-------------------------

func TestH5SessionBindsTerminalHeaderAndRejectsReplayFromAnotherDevice(t *testing.T) {
	signer := auth.NewSigner("test-secret-0123456789", time.Hour, 24*time.Hour)
	domain := biz.New(biz.Options{
		Orders:     newRouteOrderRepo(),
		H5Identity: c2H5Identity{id: &biz.H5Identity{UserID: 42, UserName: "张三"}},
		H5Issuer:   svc.NewSignerIssuer(signer),
	})
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	r.Group(func(h5 chi.Router) {
		h5.Use(auth.MiddlewareWithOptions(signer, auth.Options{
			AllowCookie: true, CookieName: biz.H5SessionCookieName,
			PublicPaths: []string{"/v1/mechops/h5/session"},
		}))
		h.RegisterH5(h5)
	})

	// 1) 登录：带终端头 → 签发绑定该终端的 cookie。
	req := httptest.NewRequest(http.MethodPost, "/v1/mechops/h5/session", strings.NewReader(`{"code":"acc-field"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(biz.H5DeviceHeader, "device-A")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("session = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("session 没有种 cookie")
	}
	var sessionBody struct {
		DeviceBound bool `json:"device_bound"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sessionBody)
	if !sessionBody.DeviceBound {
		t.Fatalf("响应 device_bound=false，应标明会话已绑定终端：%s", rec.Body.String())
	}
	tok := cookies[0].Value

	// 2) 同一终端头访问 → 200。
	call := func(header string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/mechops/h5/me", nil)
		req.AddCookie(&http.Cookie{Name: biz.H5SessionCookieName, Value: tok})
		if header != "" {
			req.Header.Set(biz.H5DeviceHeader, header)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("device-A"); rec.Code != http.StatusOK {
		t.Fatalf("同终端 /h5/me = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	for _, hdr := range []string{"device-B", ""} {
		rec := call(hdr)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("换终端 header=%q = %d, want 403（body=%s）", hdr, rec.Code, rec.Body.String())
		}
		var eb struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &eb); err != nil || eb.Code != "h5_device_mismatch" {
			t.Fatalf("换终端错误体 = %q（err=%v），want code=h5_device_mismatch", rec.Body.String(), err)
		}
	}
}

// --- DT-C2-07 设备卡四段 ------------------------------------------------------

func TestH5DeviceCardReturnsFAOrdersKnowledgeNextActions(t *testing.T) {
	orders := newRouteOrderRepo()
	for i := 0; i < 4; i++ {
		orders.add(&mechops.WorkOrder{
			ID:                uint64(i + 1),
			OrderNo:           fmt.Sprintf("MO-CARD-%d", i+1),
			Title:             fmt.Sprintf("工单 %d", i+1),
			Status:            mechops.OrderProcessing,
			PrimaryResourceID: t51ResourceVisible,
			LevelCode:         mechops.LevelP3,
			PropsJSON:         `{"fault_code":"camera_offline"}`,
			CreatedAt:         time.Now().Add(time.Duration(i) * time.Hour),
		})
	}
	resources := &t51ResourceRepo{
		byID: map[uint64]*mechops.Resource{
			t51ResourceVisible: {
				ID: t51ResourceVisible, ResourceCode: "CAM-701", Name: "扫过的摄像机",
				ResourceType: "camera", Subtype: "bullet", SectionCode: "SEC-1",
				SiteCode: "SITE-1", Dom: "dom:1", Status: "offline", Reachability: "unreachable",
				LifecycleState: mechops.LifecycleInService,
			},
		},
		visible: map[uint64]bool{t51ResourceVisible: true},
	}
	faRepo := &c2FaRepo{fas: map[uint64]*mechops.FunctionalAsset{
		11: {
			ID: 11, FaCode: "FA-CAM-1", FaType: "camera_group", Pattern: "single",
			Dom: "dom:1", Enabled: true, CriticalityWeight: 4, State: mechops.FaStateDegraded,
		},
	}}
	kRepo := &c2KnowledgeRepo{rows: []*mechops.KnowledgeEntry{
		{ID: 1, EntryCode: "KB-CARD-1", Title: "摄像机离线处置", Status: mechops.KnowledgeStatusPublished, ResourceType: "camera", FaultCode: "camera_offline", Version: 2},
		{ID: 2, EntryCode: "KB-CARD-DRAFT", Title: "草稿", Status: mechops.KnowledgeStatusDraft, ResourceType: "camera", Version: 1},
		{ID: 3, EntryCode: "KB-CARD-OTHER", Title: "其他设备", Status: mechops.KnowledgeStatusPublished, ResourceType: "rsu", Version: 1},
	}}
	domain := biz.New(biz.Options{
		Orders: orders, Resources: resources, FA: faRepo, KnowledgeRepo: kRepo,
		Log: inspectionQuietLogger(),
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withStockRole("mechops_field", false))
	handler.RegisterH5(router)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/h5/resources/CAM-701", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("设备卡 = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出响应：%v", err)
	}
	// Resource 字段仍旧平铺在顶层（旧客户端不破坏）。
	if string(body["resource_code"]) != `"CAM-701"` {
		t.Fatalf("resource_code = %s, want 平铺 CAM-701", body["resource_code"])
	}
	var fa struct {
		ID     uint64 `json:"id"`
		FaCode string `json:"fa_code"`
	}
	if err := json.Unmarshal(body["fa"], &fa); err != nil || fa.FaCode != "FA-CAM-1" {
		t.Fatalf("fa = %s（err=%v），want FA-CAM-1", body["fa"], err)
	}
	var recent []struct {
		OrderNo string `json:"order_no"`
	}
	if err := json.Unmarshal(body["recent_orders"], &recent); err != nil || len(recent) != 3 {
		t.Fatalf("recent_orders = %s（err=%v），want 3 条", body["recent_orders"], err)
	}
	if recent[0].OrderNo != "MO-CARD-4" {
		t.Fatalf("最近一单 = %q, want MO-CARD-4（倒序）", recent[0].OrderNo)
	}
	var kb []struct {
		EntryCode string `json:"entry_code"`
	}
	if err := json.Unmarshal(body["knowledge"], &kb); err != nil || len(kb) != 1 || kb[0].EntryCode != "KB-CARD-1" {
		t.Fatalf("knowledge = %s（err=%v），want 仅已发布且类型匹配的 KB-CARD-1", body["knowledge"], err)
	}
	var actions []string
	if err := json.Unmarshal(body["next_actions"], &actions); err != nil || len(actions) == 0 {
		t.Fatalf("next_actions = %s（err=%v），want 非空可执行建议", body["next_actions"], err)
	}
	if len(body["recent_orders"]) == 0 || string(body["knowledge"]) == "null" || string(body["next_actions"]) == "null" {
		t.Fatal("四段内容不能是 null")
	}
}

// --- FR-501 / FR-804：H5 断网巡检一次收整条 run + /h5/sync 幂等重放 -----------

func TestH5OfflineInspectionCanBeCompletedViaSync(t *testing.T) {
	s := newH5FieldServer(t, "mechops_field", false, nil)
	seeded := s.seedRunningRun(t, []biz.CheckItem{
		{Code: "cam_online", Type: mechops.InspectionItemManual, Required: true},
	})

	body := fmt.Sprintf(`{"items":[{"kind":"inspection_run","client_op_id":"op-offline-run-1","plan_id":%d,"started_at":"2026-12-15T08:00:00+08:00","results":[{"code":"cam_online","state":"ok"}]}]}`, seeded.PlanID)
	rec := s.send(t, http.MethodPost, "/v1/mechops/h5/sync", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var out struct {
		Results []struct {
			ClientOpID string `json:"client_op_id"`
			Kind       string `json:"kind"`
			State      string `json:"state"`
			RunID      uint64 `json:"run_id"`
		} `json:"results"`
		Synced int `json:"synced"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解不出响应：%v（body=%s）", err, rec.Body.String())
	}
	if len(out.Results) != 1 || out.Results[0].State != "created" || out.Results[0].RunID == 0 {
		t.Fatalf("首传回执 = %+v，want created 且带 run_id", out.Results)
	}
	runID := out.Results[0].RunID
	stored := s.insp.runs[runID]
	if stored == nil {
		t.Fatalf("run %d 没有落库", runID)
	}
	if stored.Source != mechops.InspectionSourceH5Offline {
		t.Fatalf("source = %q, want %q（离线补传强制 h5_offline）", stored.Source, mechops.InspectionSourceH5Offline)
	}
	if stored.State == mechops.InspectionRunning {
		t.Fatalf("一次收整条 run 后仍为 running：%+v", stored)
	}
	results := biz.ParseResults(stored.ResultsJSON)
	if len(results) != 1 || results[0].Code != "cam_online" || results[0].State != mechops.InspectionResultOK {
		t.Fatalf("落库结果 = %+v，want cam_online ok（断网完成的巡检必须完整保留）", results)
	}

	// 重放同一 client_op_id：幂等，不新建第二条 run。
	before := len(s.insp.runs)
	rec2 := s.send(t, http.MethodPost, "/v1/mechops/h5/sync", body)
	if rec2.Code != http.StatusOK {
		t.Fatalf("重放 sync = %d, want 200（body=%s）", rec2.Code, rec2.Body.String())
	}
	var out2 struct {
		Results []struct {
			State string `json:"state"`
			RunID uint64 `json:"run_id"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &out2); err != nil {
		t.Fatalf("解不出重放响应：%v", err)
	}
	if len(out2.Results) != 1 || out2.Results[0].State != "replayed" || out2.Results[0].RunID != runID {
		t.Fatalf("重放回执 = %+v，want replayed 且 run_id=%d", out2.Results, runID)
	}
	if len(s.insp.runs) != before {
		t.Fatalf("重放新建了 run：%d → %d", before, len(s.insp.runs))
	}
}

// TestH5SecurityEventHandlerWritesAudit：截屏/切后台事件上报落审计（DT-C-07）。
// 路由挂载由主理人统一加（routes.go 不改）：见交付说明的 h.r 行。
func TestH5SecurityEventHandlerWritesAudit(t *testing.T) {
	recorder := &auditRowRecorder{}
	domain := biz.New(biz.Options{Orders: newRouteOrderRepo()})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withStockRole("mechops_field", false))
	router.Post("/v1/mechops/h5/security-events", handler.h5SecurityEvent)

	req := httptest.NewRequest(http.MethodPost, "/v1/mechops/h5/security-events",
		strings.NewReader(`{"event":"screenshot_key","detail":"PrintScreen"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(biz.H5DeviceHeader, "device-A")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("security-events = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(recorder.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1", len(recorder.rows))
	}
	row := recorder.rows[0]
	if row.Action != "mechops_h5_security_event" {
		t.Fatalf("action = %q, want mechops_h5_security_event", row.Action)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if payload["event"] != "screenshot_key" || payload["device_id"] != "device-A" {
		t.Fatalf("payload = %v, want event=screenshot_key device_id=device-A", payload)
	}
}
