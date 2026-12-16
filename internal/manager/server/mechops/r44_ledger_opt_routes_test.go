package mechops

// ---------------------------------------------------------------------------
// r44 增量（设备台账优化）· server 层验收（三条新路由 + 两条 H5 入口）
//
// 六个用例，逐条对应设计 §7.3：
//
//	TestOpsSummaryRouteShape          200 + 12 个键齐；无 resources:list → 403
//	TestOpsSummaryNotWiredIs501       端口未装配 → 501（不是 200 全 0）
//	TestListResourcesIncludeRetiredParam  ?include_retired=1 必须传进 biz
//	TestPurgeRetiredRoute             无 body → 400；dry_run → 200 + 审计 1 条
//	TestH5Report409Body               409 的 details.existing_orders[0].order_no；force → 201
//	TestH5SyncReplayAlwaysForces      离线回放恒不被 409 拦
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
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// fakes
// ---------------------------------------------------------------------------

// r44RouteResourceRepo 只实现这三条路由真正走到的资源端口方法。
// 嵌套 biz.ResourceRepo（nil）是为了"没用到的方法一旦被调到就 panic 而不是
// 静默返回零值"。
type r44RouteResourceRepo struct {
	biz.ResourceRepo
	queries []biz.ResourceQuery
	res     map[uint64]*mechops.Resource
}

func newR44RouteResourceRepo(resources ...*mechops.Resource) *r44RouteResourceRepo {
	out := &r44RouteResourceRepo{res: map[uint64]*mechops.Resource{}}
	for _, r := range resources {
		out.res[r.ID] = r
	}
	return out
}

func (f *r44RouteResourceRepo) ListResources(_ context.Context, q biz.ResourceQuery) ([]*mechops.Resource, int64, error) {
	f.queries = append(f.queries, q)
	return []*mechops.Resource{}, 0, nil
}

func (f *r44RouteResourceRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.res[id]; ok {
		return r, nil
	}
	return nil, errs.ErrNotFound
}

func (f *r44RouteResourceRepo) GetResourceByCode(_ context.Context, code string) (*mechops.Resource, error) {
	for _, r := range f.res {
		if r.ResourceCode == code {
			return r, nil
		}
	}
	return nil, errs.ErrNotFound
}

func (f *r44RouteResourceRepo) TouchScan(_ context.Context, _ uint64, _ string, _ time.Time) error {
	return nil
}

func (f *r44RouteResourceRepo) FieldVisibleResourceID(_ context.Context, _ uint64, _ string, _ []string) (bool, error) {
	return true, nil
}

// r44RouteOpsRepo 多实现一个**可选能力**接口 → 健康条 200。
type r44RouteOpsRepo struct{ *r44RouteResourceRepo }

func (f *r44RouteOpsRepo) ResourceOpsSummary(_ context.Context, _ biz.ResourceQuery) (*biz.ResourceOpsSummary, error) {
	return &biz.ResourceOpsSummary{
		Total: 161, Retired: 5, RetiredBound: 0, Collecting: 13, CollectFailed: 21,
		CollectStopped: 0, CollectBound: 34, CollectUnbound: 122, NotInFA: 68,
		HasOpenOrder: 8, HasOpenAlert: 21, WarrantyExpired: 0,
	}, nil
}

// r44RouteFaRepo 是 purge 路由的 FA 端口替身。
type r44RouteFaRepo struct {
	biz.FaRepo
	fas         map[uint64]*mechops.FunctionalAsset
	members     []*mechops.FaMember
	deletes     int
	transitions int
}

func newR44RouteFaRepo(fas ...*mechops.FunctionalAsset) *r44RouteFaRepo {
	out := &r44RouteFaRepo{fas: map[uint64]*mechops.FunctionalAsset{}}
	for _, fa := range fas {
		out.fas[fa.ID] = fa
	}
	return out
}

func (f *r44RouteFaRepo) GetFA(_ context.Context, id uint64) (*mechops.FunctionalAsset, error) {
	if fa, ok := f.fas[id]; ok {
		return fa, nil
	}
	return nil, errs.ErrNotFound
}

func (f *r44RouteFaRepo) ListFAs(_ context.Context, q biz.FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	out := make([]*mechops.FunctionalAsset, 0, len(f.fas))
	for _, fa := range f.fas {
		out = append(out, fa)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID < out[j-1].ID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	start := q.Offset()
	if start >= len(out) {
		return []*mechops.FunctionalAsset{}, int64(len(out)), nil
	}
	return out[start:], int64(len(out)), nil
}

func (f *r44RouteFaRepo) ListMembers(_ context.Context, faID uint64) ([]*mechops.FaMember, error) {
	out := []*mechops.FaMember{}
	for _, m := range f.members {
		if m.FaID == faID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *r44RouteFaRepo) CountMembers(_ context.Context, faID uint64) (int64, error) {
	var n int64
	for _, m := range f.members {
		if m.FaID == faID {
			n++
		}
	}
	return n, nil
}

func (f *r44RouteFaRepo) DeleteMember(_ context.Context, faID, resourceID uint64) error {
	for i, m := range f.members {
		if m.FaID == faID && m.ResourceID == resourceID {
			f.members = append(f.members[:i], f.members[i+1:]...)
			f.deletes++
			return nil
		}
	}
	return errs.ErrNotFound
}

func (f *r44RouteFaRepo) ApplyFAStateTransition(_ context.Context, faID uint64, tr biz.FAStateTransition) error {
	f.transitions++
	if fa := f.fas[faID]; fa != nil {
		fa.State = tr.State
		fa.StateReason = tr.StateReason
	}
	return nil
}

// r44RouteFeed 是 purge apply 需要的实时取数端口。
type r44RouteFeed struct {
	biz.FAStateFeed
	fa *r44RouteFaRepo
}

func (f *r44RouteFeed) LoadLiveState(_ context.Context, faID uint64) (*biz.FALiveState, error) {
	live := &biz.FALiveState{}
	for _, m := range f.fa.members {
		if m.FaID != faID {
			continue
		}
		live.Members = append(live.Members, biz.FAMemberSnapshot{
			ResourceID: m.ResourceID, Role: m.MemberRole,
			State: mechops.FaStateNormal, ObservedAt: time.Now(),
		})
	}
	return live, nil
}

// r44RouteServer 装一台"PC 组 + H5 组"的最小服务（照 h5spec62 的形状）。
type r44RouteServer struct {
	t      *testing.T
	router chi.Router
	audit  *auditRowRecorder
}

// res 由调用方自己持有：@include_retired 那条断言要读它记下的查询（biz 层的
// 端口是接口，测试不该再去反向解析一个接口）。
func newR44RouteServer(t *testing.T, role string, res biz.ResourceRepo, fa *r44RouteFaRepo) *r44RouteServer {
	t.Helper()
	domain := biz.Options{Resources: res, Log: inspectionQuietLogger()}
	if fa != nil {
		domain.FA = fa
		domain.FAState = &r44RouteFeed{fa: fa}
	}
	handler := New(svc.New(biz.New(domain), &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withStockRole(role, false))
	handler.Register(router)
	handler.RegisterH5(router)
	return &r44RouteServer{t: t, router: router, audit: recorder}
}

func (s *r44RouteServer) do(method, path, body string) *httptest.ResponseRecorder {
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

// ---------------------------------------------------------------------------
// A1：GET /resources/ops-summary
// ---------------------------------------------------------------------------

// TestOpsSummaryRouteShape：200 + 12 个键齐；缺 resources:list 的角色 403。
func TestOpsSummaryRouteShape(t *testing.T) {
	base := newR44RouteResourceRepo()
	s := newR44RouteServer(t, "viewer", &r44RouteOpsRepo{base}, nil)
	rec := s.do(http.MethodGet, "/v1/mechops/resources/ops-summary", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("ops-summary = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出响应：%v", err)
	}
	want := []string{"total", "retired", "retired_bound", "collecting", "collect_failed",
		"collect_stopped", "collect_bound", "collect_unbound", "not_in_fa",
		"has_open_order", "has_open_alert", "warranty_expired"}
	if len(body) != len(want) {
		t.Fatalf("响应键 = %v，want 恰好 %d 个（§2.1.1 的 JSON）", body, len(want))
	}
	for _, k := range want {
		if _, ok := body[k]; !ok {
			t.Fatalf("响应缺键 %q（拿到 %v）", k, body)
		}
	}
	if body["total"] != float64(161) || body["collect_unbound"] != float64(122) {
		t.Fatalf("total/collect_unbound = %v/%v，want 161/122", body["total"], body["collect_unbound"])
	}

	// 没有 resources:list 的角色 → 403（守卫先挡，handler 一次都不进）。
	// 这里顺带证明"新路由没有偷偷借一个别人没有的键"。
	denied := newR44RouteServer(t, "nobody", &r44RouteOpsRepo{newR44RouteResourceRepo()}, nil)
	if rec := denied.do(http.MethodGet, "/v1/mechops/resources/ops-summary", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("无 resources:list 的角色 = %d，want 403（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestOpsSummaryNotWiredIs501：端口未实现 → 501 mechops.not_wired，
// **不是** 200 全 0（前端据状态码决定"整块不渲染"，全 0 会被当成"真的一台都没有"）。
func TestOpsSummaryNotWiredIs501(t *testing.T) {
	s := newR44RouteServer(t, "viewer", newR44RouteResourceRepo(), nil)
	rec := s.do(http.MethodGet, "/v1/mechops/resources/ops-summary", "")
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("ops-summary = %d，want 501（body=%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mechops.not_wired") {
		t.Fatalf("501 的 code 不是 mechops.not_wired：%s", rec.Body.String())
	}
}

// TestListResourcesIncludeRetiredParam：`?include_retired=1` 必须传进 biz；
// 不带时是 false（默认在役口径）。
func TestListResourcesIncludeRetiredParam(t *testing.T) {
	base := newR44RouteResourceRepo()
	s := newR44RouteServer(t, "viewer", base, nil)
	if rec := s.do(http.MethodGet, "/v1/mechops/resources?collect_state=unbound&include_retired=1", ""); rec.Code != http.StatusOK {
		t.Fatalf("列表 = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(base.queries) != 1 {
		t.Fatalf("ListResources 被调 %d 次，want 1", len(base.queries))
	}
	q := base.queries[0]
	if !q.IncludeRetired {
		t.Fatal("include_retired=1 没有传成 IncludeRetired=true")
	}
	if q.CollectState != "unbound" {
		t.Fatalf("collect_state = %q，want unbound（参数被 include_retired 挤掉了）", q.CollectState)
	}
	if rec := s.do(http.MethodGet, "/v1/mechops/resources?collect_state=unbound", ""); rec.Code != http.StatusOK {
		t.Fatalf("列表 = %d，want 200", rec.Code)
	}
	if q := base.queries[1]; q.IncludeRetired {
		t.Fatal("不带 include_retired 时 IncludeRetired 却是 true（默认在役口径被破坏）")
	}
	// 导出同源：同一个开关必须也生效（否则"页面 122 / 导出 127"会被报成 bug）。
	// 导出走的是 resources:export（V 没有这个键），所以这里换 operator。
	exporter := newR44RouteServer(t, "operator", base, nil)
	if rec := exporter.do(http.MethodGet,
		"/v1/mechops/resources/export?collect_state=unbound&include_retired=1", ""); rec.Code != http.StatusOK {
		t.Fatalf("导出 = %d，want 200（body=%.120s）", rec.Code, rec.Body.String())
	}
	if len(base.queries) != 3 || !base.queries[2].IncludeRetired {
		t.Fatalf("导出没有把 include_retired 透传下去：%+v", base.queries)
	}
}

// ---------------------------------------------------------------------------
// A6：POST /fa/members/purge-retired
// ---------------------------------------------------------------------------

// TestPurgeRetiredRoute：无 body → 400；`{"dry_run":true}` → 200 + 审计 1 条。
func TestPurgeRetiredRoute(t *testing.T) {
	retired := &mechops.Resource{
		ID: 13, ResourceCode: "ACC-A-FAN-03", Name: "验收射流风机03",
		ResourceType: "fan", Dom: "dom:1", LifecycleState: mechops.LifecycleRetired,
	}
	res := newR44RouteResourceRepo(retired)
	fa := &mechops.FunctionalAsset{
		ID: 7, FaCode: "ACC-A-FA-VENT2", FaType: "tunnel_fan",
		Pattern: mechops.FaPatternChannel, Dom: "dom:1", MinRequired: 2, Enabled: true,
		State: mechops.FaStateDown, StateReason: "required_unavailable",
		RedundancyRulesJSON: "{}",
	}
	faRepo := newR44RouteFaRepo(fa)
	faRepo.members = append(faRepo.members, &mechops.FaMember{
		ID: 31, FaID: fa.ID, ResourceID: retired.ID, MemberRole: mechops.FaMemberRequired, Weight: 1,
	})
	for i := 0; i < 5; i++ {
		faRepo.members = append(faRepo.members, &mechops.FaMember{
			ID: uint64(32 + i), FaID: fa.ID, ResourceID: uint64(100 + i),
			MemberRole: mechops.FaMemberRequired, Weight: 1,
		})
	}

	// ① 无 body → 400（decode 失败）。role=section 持 fa:write。
	noBody := newR44RouteServer(t, "section", res, faRepo)
	rec := noBody.do(http.MethodPost, "/v1/mechops/fa/members/purge-retired", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("无 body = %d，want 400（body=%s）", rec.Code, rec.Body.String())
	}

	// ② dry-run → 200 + 审计恰好 1 条（action 复用 mechops_fa_member_remove）。
	s := newR44RouteServer(t, "section", res, faRepo)
	rec = s.do(http.MethodPost, "/v1/mechops/fa/members/purge-retired",
		`{"dry_run":true,"reason":"r44 P1-03 存量退役成员清理"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("dry-run = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body biz.FaRetiredPurgeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出回执：%v（body=%s）", err, rec.Body.String())
	}
	if !body.DryRun || body.Detached != 0 || len(body.Candidates) != 1 {
		t.Fatalf("回执 = %+v，want dry_run=true / detached=0 / 1 个候选", body)
	}
	if faRepo.deletes != 0 {
		t.Fatalf("dry-run 删了 %d 行", faRepo.deletes)
	}
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计 %d 条，want 1（一次调用一条）", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Action != auditmodel.ActionMechopsFAMemberRemove {
		t.Fatalf("审计 action = %q，want %q（复用既有常量，不新增枚举）",
			row.Action, auditmodel.ActionMechopsFAMemberRemove)
	}
	payload := string(row.PayloadJSON)
	for _, want := range []string{`"dataset":"retired_member_purge"`, `"dry_run":true`,
		`"reason":"r44 P1-03 存量退役成员清理"`, `ACC-A-FA-VENT2`} {
		if !strings.Contains(payload, want) {
			t.Fatalf("审计 payload 缺 %s：%s", want, payload)
		}
	}

	// ③ 无 fa:write 的角色 → 403。
	denied := newR44RouteServer(t, "viewer", res, faRepo)
	if rec := denied.do(http.MethodPost, "/v1/mechops/fa/members/purge-retired",
		`{"dry_run":true,"reason":"x"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("reviewer 视角 = %d，want 403（body=%s）", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// A7 / A11：H5 报修 409 + 离线回放恒不被拦
// ---------------------------------------------------------------------------

// TestH5Report409Body：409 body 的 details.existing_orders[0].order_no 存在；
// 带 force=true + 理由 → 201。
func TestH5Report409Body(t *testing.T) {
	s := newH5Spec62Server(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "MO-R44-EXIST", Title: "同设备同类在途单",
		PrimaryResourceID: t51ResourceVisible, Status: mechops.OrderPending,
		LevelCode: mechops.LevelP3, Dom: "dom:1", SectionCode: "SEC-1",
		PropsJSON: `{"source":"field_report","fault_type":"camera"}`,
	})
	rec := s.send(s.h5, http.MethodPost, "/v1/mechops/h5/reports",
		`{"resource_code":"CAM-701","fault_type":"camera","description":"画面全黑"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("同设备同类型在途单 = %d，want 409（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Code    string `json:"code"`
		Details struct {
			RelatedCount   int  `json:"related_count"`
			AcceptForce    bool `json:"accept_force"`
			ExistingOrders []struct {
				OrderNo string `json:"order_no"`
			} `json:"existing_orders"`
		} `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出 409 body：%v（body=%s）", err, rec.Body.String())
	}
	if body.Code != "mechops.order_duplicate" {
		t.Fatalf("code = %q，want mechops.order_duplicate", body.Code)
	}
	if len(body.Details.ExistingOrders) != 1 || body.Details.ExistingOrders[0].OrderNo != "MO-R44-EXIST" {
		t.Fatalf("details.existing_orders = %+v，want 1 条且 order_no=MO-R44-EXIST", body.Details.ExistingOrders)
	}
	if body.Details.RelatedCount != 1 || !body.Details.AcceptForce {
		t.Fatalf("details = %+v，want related_count=1 / accept_force=true", body.Details)
	}
	if strings.Contains(rec.Body.String(), `"existing_orders":null`) {
		t.Fatalf("existing_orders 是 null（前端会按「没有清单」渲染）：%s", rec.Body.String())
	}

	// force + ≥4 字理由 → 201（409 有出口，现场不会被卡死）。
	rec = s.send(s.h5, http.MethodPost, "/v1/mechops/h5/reports",
		`{"resource_code":"CAM-701","fault_type":"camera","description":"现场已核实在途单，确认为新故障",`+
			`"force":true,"dedupe_bypass_reason":"现场已核实在途单，确认为新故障"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("force 重提 = %d，want 201（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestH5SyncReplayAlwaysForces：离线队列回放**恒定 force** —— 库里已有在途单，
// 回执仍必须是 created（不是 failed/409）：被拒等于把现场那趟活静默丢掉。
func TestH5SyncReplayAlwaysForces(t *testing.T) {
	s := newH5Spec62Server(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "MO-R44-EXIST", Title: "同设备同类在途单",
		PrimaryResourceID: t51ResourceVisible, Status: mechops.OrderPending,
		LevelCode: mechops.LevelP3, Dom: "dom:1", SectionCode: "SEC-1",
		PropsJSON: `{"source":"field_report","fault_type":"camera"}`,
	})
	rec := s.send(s.h5, http.MethodPost, "/v1/mechops/h5/sync", `{"items":[
		{"kind":"report","client_op_id":"r44-op-1","resource_code":"CAM-701","fault_type":"camera"}
	]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Results []struct {
			ClientOpID string `json:"client_op_id"`
			State      string `json:"state"`
			Code       string `json:"code"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解不出回执：%v（body=%s）", err, rec.Body.String())
	}
	if len(body.Results) != 1 {
		t.Fatalf("回执 %d 条，want 1", len(body.Results))
	}
	if got := body.Results[0].State; got != "created" {
		t.Fatalf("回放回执 state = %q，want created（离线补传永不被判重拦下，code=%q）",
			got, body.Results[0].Code)
	}
}
