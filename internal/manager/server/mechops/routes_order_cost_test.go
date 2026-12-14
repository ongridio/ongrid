package mechops

// ---------------------------------------------------------------------------
// T-30 HTTP 层验收（FR-406）
//
// 五组断言：
//
//	① 缺费率 → 409 `mechops.cost_rate_missing`，且 `details` 带 category / key /
//	   endpoint / reason（"去哪儿配"不用去翻代码）；文案里必须出现确切的
//	   `mechops_cost/labor_rate_cent_per_hour` 与 `PUT /v1/system-settings/...`。
//	② 参数错误 → 400（一个成本列都没带 / 数值越界），且**不带 details**。
//	③ 正常路径 → 200，响应里的 `cost` 段是派生值（不是入参回显）。
//	④ **路由顺序**：`/orders/cost-summary` 不能被 `/orders/{id}` 吃掉。
//	⑤ 权限：成本补录要 `mechops:orders:write`，没有该键的角色拿 403。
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
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// routeCostOrders 是成本用例的工单仓储替身：只实现这三个端点真正走到的方法。
type routeCostOrders struct {
	biz.OrderRepo
	orders     map[uint64]*mechops.WorkOrder
	events     []*mechops.WorkOrderEvent
	costWrites []biz.OrderCostWrite
}

func (f *routeCostOrders) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
}

func (f *routeCostOrders) ListOrderEvents(_ context.Context, _ uint64) ([]*mechops.WorkOrderEvent, error) {
	return append([]*mechops.WorkOrderEvent{}, f.events...), nil
}

func (f *routeCostOrders) UpdateOrderCost(_ context.Context, w biz.OrderCostWrite, ev *mechops.WorkOrderEvent) error {
	o, ok := f.orders[w.OrderID]
	if !ok {
		return fmt.Errorf("%w: work order", errs.ErrNotFound)
	}
	f.costWrites = append(f.costWrites, w)
	if w.LaborMinutes != nil {
		o.LaborMinutes = w.LaborMinutes
	}
	if w.PartsCostCent != nil {
		o.PartsCostCent = w.PartsCostCent
	}
	if w.ContractorCostCent != nil {
		o.ContractorCostCent = w.ContractorCostCent
	}
	// COALESCE：只在行上为 NULL 时写快照。
	if w.LaborRateCent != nil && o.LaborRateCent == nil {
		o.LaborRateCent = w.LaborRateCent
	}
	if w.DowntimeLossRateCent != nil && o.DowntimeLossRateCent == nil {
		o.DowntimeLossRateCent = w.DowntimeLossRateCent
	}
	if ev != nil {
		f.events = append(f.events, ev)
	}
	return nil
}

func (f *routeCostOrders) ListOrdersForSLAScan(_ context.Context, _ time.Time, _ int) ([]*biz.SLAHistoryRow, error) {
	return nil, nil
}

func (f *routeCostOrders) CostSummary(_ context.Context, _ biz.CostSummaryQuery) ([]biz.CostSummaryAggRow, error) {
	return nil, nil
}

// routeCostSettings 是 SettingsPort 的替身（两个旋钮：未配置 / 查不了）。
type routeCostSettings struct {
	values map[string]string
	err    error
}

func (f *routeCostSettings) Get(_ context.Context, category, key string) (string, bool, error) {
	if f.err != nil {
		return "", false, f.err
	}
	v, ok := f.values[category+"|"+key]
	return v, ok, nil
}

// Set 是 T-52 给 SettingsPort 加的写侧。本文件只测成本路由的读，写路径
// 由 handler_settings 的用例覆盖，这里老实写入内存即可。
func (f *routeCostSettings) Set(_ context.Context, category, key, value string, _ bool) error {
	if f.err != nil {
		return f.err
	}
	f.values[category+"|"+key] = value
	return nil
}

type costRouteServer struct {
	router   chi.Router
	orders   *routeCostOrders
	settings *routeCostSettings
}

func newCostRouteServer(t *testing.T, role string) *costRouteServer {
	t.Helper()
	orders := &routeCostOrders{orders: map[uint64]*mechops.WorkOrder{
		// 一张"四列里备件未知"的 P1 单：用来验证 cost 段的派生形状。
		501: {
			ID: 501, OrderNo: "MO-501", Title: "隧道 K12 照明回路失联",
			LevelCode: mechops.LevelP1, Status: mechops.OrderPending, Dom: "dom:1",
			DowntimeMinutes: intPtrHTTP(120),
			ReviewJSON:      "{}",
			PropsJSON:       `{"source":"alert","fault_started_source":"incident"}`,
		},
	}}
	settings := &routeCostSettings{values: map[string]string{}}
	domain := biz.New(biz.Options{Orders: orders, Settings: settings})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	return &costRouteServer{router: router, orders: orders, settings: settings}
}

func intPtrHTTP(v int) *int { return &v }

func int64PtrHTTP(v int64) *int64 { return &v }

// timeNowPlus 返回 now + d（SLA 到期时刻的测试取值）。
func timeNowPlus(d time.Duration) time.Time { return time.Now().Add(d) }

// containsText 是"错误文案里必须出现这段可照抄的文本"的断言辅助。
func containsText(haystack, needle string) bool { return strings.Contains(haystack, needle) }

func (s *costRouteServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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

// ---------------------------------------------------------------------------
// ① 缺费率 → 409 + 可操作的 details
// ---------------------------------------------------------------------------

func TestPatchOrderCostWithoutRateReturns409(t *testing.T) {
	s := newCostRouteServer(t, "admin")
	rec := s.do(t, http.MethodPatch, "/v1/mechops/orders/501/cost", `{"labor_minutes":90}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env.Code != "mechops.cost_rate_missing" {
		t.Fatalf("code = %q, want mechops.cost_rate_missing（拿到 mechops.conflict 说明 mapError 的分支顺序反了）", env.Code)
	}
	if len(env.Details) == 0 {
		t.Fatal("409 必须带 details（否则运维找不到要配哪个 key）")
	}
	var detail struct {
		Category string `json:"category"`
		Key      string `json:"key"`
		Endpoint string `json:"endpoint"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(env.Details, &detail); err != nil {
		t.Fatalf("decode details: %v（raw=%s）", err, env.Details)
	}
	if detail.Category != "mechops_cost" || detail.Key != "labor_rate_cent_per_hour" {
		t.Fatalf("details = %+v, want mechops_cost / labor_rate_cent_per_hour", detail)
	}
	if detail.Endpoint != "PUT /v1/system-settings/mechops_cost/labor_rate_cent_per_hour" {
		t.Fatalf("endpoint = %q, want the exact settings endpoint", detail.Endpoint)
	}
	if detail.Reason != "missing" {
		t.Fatalf("reason = %q, want missing", detail.Reason)
	}
	// 文案本身也必须能照着做（不是只有 details 里有信息）：
	// 逐字模板 + 两个键 + 两个端点 + **两个单位**。
	for _, want := range []string{
		"mechops.cost_rate_missing: 成本费率未配置，无法计算成本。",
		"请先在系统设置中配置以下项后重试：",
		"mechops_cost/labor_rate_cent_per_hour",
		"PUT /v1/system-settings/mechops_cost/labor_rate_cent_per_hour",
		"（人工费率，单位：分/小时）",
		"PUT /v1/system-settings/mechops_cost/downtime_loss_cent_per_minute",
		"（停机损失费率，单位：分/分钟）",
	} {
		if !containsText(env.Error, want) {
			t.Fatalf("error text is missing %q:\n%s", want, env.Error)
		}
	}
	if len(s.orders.costWrites) != 0 {
		t.Fatal("被拒绝的请求不能写任何列")
	}
}

// ---------------------------------------------------------------------------
// ② 参数错误 → 400，且不带 details
// ---------------------------------------------------------------------------

func TestPatchOrderCostBadRequest(t *testing.T) {
	s := newCostRouteServer(t, "admin")
	for _, body := range []string{`{}`, `{"labor_minutes":-1}`, `{"parts_cost_cent":-5}`} {
		rec := s.do(t, http.MethodPatch, "/v1/mechops/orders/501/cost", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s → status %d, want 400（%s）", body, rec.Code, rec.Body.String())
		}
		env := decodeEnvelope(t, rec)
		if env.Code != "mechops.invalid_argument" {
			t.Fatalf("body %s → code %q, want mechops.invalid_argument", body, env.Code)
		}
		if len(env.Details) != 0 {
			t.Fatalf("body %s → details must stay absent on 400（%s）", body, env.Details)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ 正常路径 → 200 + 派生 cost 段
// ---------------------------------------------------------------------------

func TestPatchOrderCostReturnsDerivedView(t *testing.T) {
	s := newCostRouteServer(t, "admin")
	s.settings.values["mechops_cost|labor_rate_cent_per_hour"] = "12000"
	s.settings.values["mechops_cost|downtime_loss_cent_per_minute"] = "500"

	rec := s.do(t, http.MethodPatch, "/v1/mechops/orders/501/cost",
		`{"labor_minutes":90,"parts_cost_cent":0,"contractor_cost_cent":0}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Cost struct {
			LaborCostCent    *int64   `json:"labor_cost_cent"`
			DowntimeLossCent *int64   `json:"downtime_loss_cent"`
			CostKnownCent    int64    `json:"cost_known_cent"`
			CostTotalCent    *int64   `json:"cost_total_cent"`
			CostComplete     bool     `json:"cost_complete"`
			LaborRateCent    *int64   `json:"labor_rate_cent"`
			Blockers         []string `json:"blockers"`
		} `json:"cost"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v（%s）", err, rec.Body.String())
	}
	if body.Cost.LaborCostCent == nil || *body.Cost.LaborCostCent != 18000 {
		t.Fatalf("labor_cost_cent = %v, want 18000", body.Cost.LaborCostCent)
	}
	if body.Cost.DowntimeLossCent == nil || *body.Cost.DowntimeLossCent != 60000 {
		t.Fatalf("downtime_loss_cent = %v, want 60000", body.Cost.DowntimeLossCent)
	}
	if body.Cost.CostKnownCent != 78000 {
		t.Fatalf("cost_known_cent = %d, want 78000", body.Cost.CostKnownCent)
	}
	if !body.Cost.CostComplete || body.Cost.CostTotalCent == nil || *body.Cost.CostTotalCent != 78000 {
		t.Fatalf("total = %v (complete %v), want 78000", body.Cost.CostTotalCent, body.Cost.CostComplete)
	}
	if body.Cost.Blockers == nil {
		t.Fatal("blockers must serialize as [] not null")
	}
	if body.Cost.LaborRateCent == nil || *body.Cost.LaborRateCent != 12000 {
		t.Fatalf("labor_rate_cent = %v, want the frozen 12000", body.Cost.LaborRateCent)
	}
}

// TestGetOrderCarriesCostAndSLA 钉住详情响应的两段派生视图（只增字段）。
func TestGetOrderCarriesCostAndSLA(t *testing.T) {
	s := newCostRouteServer(t, "admin")
	o := s.orders.orders[501]
	o.LaborMinutes = intPtrHTTP(90)
	o.LaborRateCent = int64PtrHTTP(12000)
	o.SLAMinutes = intPtrHTTP(15)
	started := timeNowPlus(-5 * time.Minute)
	o.FaultStartedAt = &started
	// 15 分钟，不是 15 纳秒。写成 timeNowPlus(15) 时，到期时刻只比 now 晚
	// 15ns —— 处理这个请求要花微秒级，`now > due` 立刻成立，于是断言拿到的
	// 是 breached。这个错误在 Windows 上**看不出来**：那里的时钟粒度是
	// 0.5–15ms，两次 time.Now() 会落进同一格，now 与 due 相等，`After` 为
	// false，用例假通过；Linux 的纳秒级时钟一跑就红。本机跑不了 manager，
	// 所以它一直绿着。
	due := timeNowPlus(15 * time.Minute)
	o.SLADueAt = &due

	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/501", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（%s）", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	for _, key := range []string{"order", "events", "cost", "sla"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("response is missing the %q key（%s）", key, rec.Body.String())
		}
	}
	var sla struct {
		State      string `json:"state"`
		SLAMinutes *int   `json:"sla_minutes"`
	}
	if err := json.Unmarshal(body["sla"], &sla); err != nil {
		t.Fatalf("decode sla: %v", err)
	}
	if sla.State != "running" || sla.SLAMinutes == nil || *sla.SLAMinutes != 15 {
		t.Fatalf("sla = %+v, want running with 15 minutes", sla)
	}
}

// ---------------------------------------------------------------------------
// ④ 路由顺序
// ---------------------------------------------------------------------------

// TestCostSummaryIsNotShadowedByOrderID 钉住"静态段排在 {id} 之前"。
//
// 若顺序写反，`/orders/cost-summary` 会进 getOrder，pathID("id") 解析
// "cost-summary" 失败 → 400。所以"200 + 含 overall 键"就是顺序正确的证明。
func TestCostSummaryIsNotShadowedByOrderID(t *testing.T) {
	s := newCostRouteServer(t, "admin")
	s.settings.values["mechops_cost|labor_rate_cent_per_hour"] = "12000"
	s.settings.values["mechops_cost|downtime_loss_cent_per_minute"] = "500"

	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/cost-summary", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（被 /orders/{id} 吃掉了？body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		RateConfigured bool `json:"rate_configured"`
		Overall        struct {
			Scope             string `json:"scope"`
			OrdersTotal       int    `json:"orders_total"`
			AvgCostCent       *int64 `json:"avg_cost_cent"`
			AvgCostLowerBound *int64 `json:"avg_cost_lower_bound_cent"`
		} `json:"overall"`
		ByLevel []struct {
			Scope string `json:"scope"`
		} `json:"by_level"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v（%s）", err, rec.Body.String())
	}
	if !body.RateConfigured {
		t.Fatal("rate_configured = false, want true（两个键都配了）")
	}
	if body.Overall.Scope != "overall" {
		t.Fatalf("overall.scope = %q, want overall", body.Overall.Scope)
	}
	if body.Overall.AvgCostCent != nil || body.Overall.AvgCostLowerBound != nil {
		t.Fatalf("空窗口的平均值 = %v / %v, want both null（不是 0）",
			body.Overall.AvgCostCent, body.Overall.AvgCostLowerBound)
	}
	if len(body.ByLevel) != 4 {
		t.Fatalf("by_level = %d rows, want 4（P1..P4 恒给出）", len(body.ByLevel))
	}
}

// ---------------------------------------------------------------------------
// ⑤ 权限
// ---------------------------------------------------------------------------

func TestPatchOrderCostRequiresWritePermission(t *testing.T) {
	// "guest" 在 roleFallback 里没有条目 → fail-closed 403。
	s := newCostRouteServer(t, "guest")
	rec := s.do(t, http.MethodPatch, "/v1/mechops/orders/501/cost", `{"labor_minutes":90}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.orders.costWrites) != 0 {
		t.Fatal("无权限的请求不能写库")
	}
	// 读成本汇总只要 orders:list —— 但 guest 连它也没有，同样 403。
	if rec := s.do(t, http.MethodGet, "/v1/mechops/orders/cost-summary", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("cost-summary status = %d, want 403 for a role without orders:list", rec.Code)
	}
}
