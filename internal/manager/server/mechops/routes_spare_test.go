package mechops

// ---------------------------------------------------------------------------
// T-55 / T-04 验收：两个端点的路由、权限、空表分支与写入链路
//
// 用一个真实的 chi 路由复刻 cmd/ongrid/http.go 的装配方式（PC 组 + obj:act
// guard），断言的是四件在生产上会真出错的事：
//
//	① 空表 → 200 + rows:[] + state=accumulating（验收「不报错」）
//	② 无 resources:list 的角色 → 403 + mechops.forbidden
//	③ POST 写入的事件能被同一个 domain service 的月度聚合扫到（整链）
//	④ qty=0 → 400 / 工单不存在 → 404（错误码不塌成 500）
//
// ⑤ 顺带钉住两条路由挂在 Register（PC 组）而不是 RegisterH5：H5 领件属 T-39。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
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
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// ---------------------------------------------------------------------------
// fakes（server 包不能 import biz 的 test 文件，所以这里自带一份最小的）
// ---------------------------------------------------------------------------

type routeOrderRepo struct {
	biz.OrderRepo
	orders map[uint64]*mechops.WorkOrder
	events []*mechops.WorkOrderEvent
	// updates 记下每一次 UpdateOrder（T-21 关单链路要断言"真的走到了写"）。
	updates int
}

func newRouteOrderRepo() *routeOrderRepo {
	return &routeOrderRepo{orders: map[uint64]*mechops.WorkOrder{}}
}

func (f *routeOrderRepo) add(o *mechops.WorkOrder) {
	f.orders[o.ID] = o
}

func (f *routeOrderRepo) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
}

// UpdateOrder / ListOrderEvents 是 T-21 关单链路补的两个方法：关单成功后会走
// UpdateOrder 落状态、再 GetOrder 读回事件链。嵌入的 nil 接口在这两步只会
// panic，而用例要的是一条可读的断言失败。
func (f *routeOrderRepo) UpdateOrder(_ context.Context, o *mechops.WorkOrder, _ *mechops.WorkOrderEvent) error {
	f.orders[o.ID] = o
	f.updates++
	return nil
}

func (f *routeOrderRepo) ListOrderEvents(_ context.Context, id uint64) ([]*mechops.WorkOrderEvent, error) {
	out := make([]*mechops.WorkOrderEvent, 0, len(f.events))
	for _, ev := range f.events {
		if ev.OrderID == id {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (f *routeOrderRepo) AppendOrderEvent(_ context.Context, ev *mechops.WorkOrderEvent) error {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now()
	}
	f.events = append(f.events, ev)
	return nil
}

// routeSpareRepo implements just enough of SpareRepo for the two endpoints plus
// the monthly aggregation that the POST test chains into.
type routeSpareRepo struct {
	biz.SpareRepo
	parts     map[uint64]*mechops.SparePart
	locations map[uint64]*mechops.StockLocation
	orders    *routeOrderRepo
	forecasts []*mechops.SpareForecast
	presets   []biz.PartIssueEvent
}

func newRouteSpareRepo(orders *routeOrderRepo) *routeSpareRepo {
	return &routeSpareRepo{
		parts: map[uint64]*mechops.SparePart{
			// Enabled: T-37 起"停用件不进补货建议"（D-3），而这条夹具同时服务
			// 领用与补货两条路；显式写 true 而不是靠零值，免得读者以为它停用了。
			7: {ID: 7, PartCode: "SP-0007", Name: "摄像机电源", Unit: "个", Enabled: true},
		},
		locations: map[uint64]*mechops.StockLocation{
			// T-51 P1-1：库位必有中心归属（dom='' 的未归属行对任何人不可见）。
			3: {ID: 3, LocationCode: "LOC-S01-C", SectionCode: "S01", LocationType: mechops.LocationTypeCenter, Enabled: true, Dom: "dom:1"},
		},
		orders: orders,
	}
}

func (f *routeSpareRepo) GetPart(_ context.Context, id uint64) (*mechops.SparePart, error) {
	if p, ok := f.parts[id]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("%w: spare part", errs.ErrNotFound)
}

func (f *routeSpareRepo) GetLocation(_ context.Context, id uint64) (*mechops.StockLocation, error) {
	if l, ok := f.locations[id]; ok {
		return l, nil
	}
	return nil, fmt.Errorf("%w: stock location", errs.ErrNotFound)
}

func (f *routeSpareRepo) ListPartIssuedEvents(_ context.Context, from, to time.Time, afterID uint64, limit int) ([]biz.PartIssueEvent, error) {
	all := append([]biz.PartIssueEvent{}, f.presets...)
	for i, ev := range f.orders.events {
		if ev.EventType != mechops.WOEventPartIssued {
			continue
		}
		section := ""
		if o, ok := f.orders.orders[ev.OrderID]; ok {
			section = o.SectionCode
		}
		all = append(all, biz.PartIssueEvent{
			EventID: uint64(1000 + i), OrderID: ev.OrderID, SectionCode: section,
			PayloadJSON: ev.PayloadJSON, CreatedAt: ev.CreatedAt,
		})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].EventID < all[j].EventID })

	out := make([]biz.PartIssueEvent, 0, len(all))
	for _, ev := range all {
		if ev.EventID <= afterID || ev.CreatedAt.Before(from) || !ev.CreatedAt.Before(to) {
			continue
		}
		out = append(out, ev)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *routeSpareRepo) ForecastHistory(_ context.Context, partIDs []uint64, windowStart string) (biz.ForecastHistoryMap, error) {
	out := biz.ForecastHistoryMap{}
	wanted := map[uint64]struct{}{}
	for _, id := range partIDs {
		wanted[id] = struct{}{}
	}
	for _, row := range f.forecasts {
		if row.PeriodMonth < windowStart {
			continue
		}
		if _, ok := wanted[row.SparePartID]; !ok {
			continue
		}
		key := biz.ForecastKey{SparePartID: row.SparePartID, SectionCode: row.SectionCode}
		months := out[key]
		if months == nil {
			months = map[string]int{}
			out[key] = months
		}
		months[row.PeriodMonth] = int(row.SamplesMonths)
	}
	return out, nil
}

func (f *routeSpareRepo) UpsertForecasts(_ context.Context, rows []*mechops.SpareForecast) error {
	for _, row := range rows {
		var hit *mechops.SpareForecast
		for _, cur := range f.forecasts {
			if cur.SparePartID == row.SparePartID && cur.SectionCode == row.SectionCode &&
				cur.PeriodMonth == row.PeriodMonth {
				hit = cur
				break
			}
		}
		if hit == nil {
			f.forecasts = append(f.forecasts, row)
			continue
		}
		hit.ActualQty, hit.SamplesMonths, hit.ComputedAt = row.ActualQty, row.SamplesMonths, row.ComputedAt
	}
	return nil
}

func (f *routeSpareRepo) ListForecasts(_ context.Context, q biz.ForecastQuery) ([]biz.SpareForecastRow, int64, error) {
	rows := make([]biz.SpareForecastRow, 0, len(f.forecasts))
	for _, fc := range f.forecasts {
		if q.SectionCode != "" && fc.SectionCode != q.SectionCode {
			continue
		}
		if q.PartID > 0 && fc.SparePartID != q.PartID {
			continue
		}
		if q.FromPeriod != "" && fc.PeriodMonth < q.FromPeriod {
			continue
		}
		if q.ToPeriod != "" && fc.PeriodMonth > q.ToPeriod {
			continue
		}
		row := biz.SpareForecastRow{
			SparePartID: fc.SparePartID, SectionCode: fc.SectionCode, PeriodMonth: fc.PeriodMonth,
			ActualQty: fc.ActualQty, Method: fc.Method, SamplesMonths: fc.SamplesMonths,
			ComputedAt: fc.ComputedAt,
		}
		if p, ok := f.parts[fc.SparePartID]; ok {
			row.PartCode, row.PartName, row.Unit = p.PartCode, p.Name, p.Unit
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].PeriodMonth != rows[j].PeriodMonth {
			return rows[i].PeriodMonth > rows[j].PeriodMonth
		}
		return rows[i].SparePartID < rows[j].SparePartID
	})
	total := int64(len(rows))
	if q.Limit > 0 && len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	return rows, total, nil
}

func (f *routeSpareRepo) CountForecastMonths(_ context.Context, sectionCode string) (int, error) {
	months := map[string]struct{}{}
	for _, fc := range f.forecasts {
		if sectionCode != "" && fc.SectionCode != sectionCode {
			continue
		}
		months[fc.PeriodMonth] = struct{}{}
	}
	return len(months), nil
}

// ---------------------------------------------------------------------------
// router
// ---------------------------------------------------------------------------

type spareServer struct {
	router chi.Router
	domain *biz.Service
	spares *routeSpareRepo
	orders *routeOrderRepo
	audit  *auditRowRecorder
}

// withSpareRole sets the caller's role (and no doms). Roles with an empty
// fallback list (unknown names) are denied everything: that is how the 403 test
// gets a caller without mechops:resources:list.
func withSpareRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "op@example.test", Role: role,
			})
			next.ServeHTTP(w, r)
		})
	}
}

func newSpareServer(t *testing.T, role string) *spareServer {
	t.Helper()
	orders := newRouteOrderRepo()
	spares := newRouteSpareRepo(orders)
	// T-37 起领用走 IssueParts（扣库存 + 写事件一个事务），所以这个 T-55 的
	// 装置也必须装库存端口：少装一个端口的后果不是"用例变红"，而是"领用不扣
	// 库存"这个缺陷会以 501 的形式被当成装配问题。
	stock := newRouteSpareStockRepo(spares, orders)
	stock.addLevel(7, 3, 10)
	domain := biz.New(biz.Options{Spares: spares, Orders: orders, SpareStock: stock})
	handler := New(svc.New(domain, nil))
	recorder := &auditRowRecorder{}

	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withSpareRole(role))
	handler.Register(router)
	return &spareServer{router: router, domain: domain, spares: spares, orders: orders, audit: recorder}
}

func (s *spareServer) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func (s *spareServer) post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec
}

// ---------------------------------------------------------------------------
// ① 空表：200 + rows:[] + accumulating
// ---------------------------------------------------------------------------

func TestSpareForecastsReturnsAccumulatingOnEmptyTable(t *testing.T) {
	s := newSpareServer(t, "admin")
	rec := s.get(t, "/v1/mechops/spare-forecasts")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Accumulation biz.Accumulation       `json:"accumulation"`
		Rows         []biz.SpareForecastRow `json:"rows"`
		Totals       biz.ConsumptionTotals  `json:"totals"`
		Truncated    bool                   `json:"truncated"`
		Notes        []string               `json:"notes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if body.Rows == nil || len(body.Rows) != 0 {
		t.Fatalf("rows = %v, want []（不是 null）", body.Rows)
	}
	if body.Accumulation.State != biz.AccumulationStateAccumulating {
		t.Fatalf("state = %q, want accumulating", body.Accumulation.State)
	}
	if body.Accumulation.MonthsAccumulated != 0 {
		t.Fatalf("months_accumulated = %d, want 0", body.Accumulation.MonthsAccumulated)
	}
	if body.Accumulation.MonthsRequired != biz.ForecastMonthWindow {
		t.Fatalf("months_required = %d, want %d", body.Accumulation.MonthsRequired, biz.ForecastMonthWindow)
	}
	if body.Totals.ActualQty != 0 || body.Totals.Parts != 0 || body.Totals.Sections != 0 {
		t.Fatalf("totals = %+v, want 全 0", body.Totals)
	}
	if body.Truncated {
		t.Fatal("空表不该 truncated")
	}
	if len(body.Notes) == 0 {
		t.Fatal("notes 必须声明口径")
	}
	// 响应里不能出现 {items,total} 那个信封：它是列表的形状，套在报表上
	// 会让前端把 accumulation 漏掉。
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	for _, banned := range []string{"items", "total"} {
		if _, ok := raw[banned]; ok {
			t.Fatalf("报表响应不该有 %q 字段（用报表结构，不是 {items,total}）", banned)
		}
	}
}

// ---------------------------------------------------------------------------
// ② 权限：没有 resources:list 的角色 → 403
// ---------------------------------------------------------------------------

func TestSpareForecastsRequiresResourcesList(t *testing.T) {
	s := newSpareServer(t, "guest") // 未知角色：roleFallback 无条目 → fail-closed
	rec := s.get(t, "/v1/mechops/spare-forecasts")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", body.Code)
	}
}

func TestPartIssueRequiresOrdersWrite(t *testing.T) {
	s := newSpareServer(t, "viewer") // V 没有 orders:write
	s.orders.add(&mechops.WorkOrder{ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing, Dom: "dom:1"})
	rec := s.post(t, "/v1/mechops/orders/1/part-issues", `{"spare_part_id":7,"qty":2}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.orders.events) != 0 {
		t.Fatalf("被拒绝的请求不该写事件，got %d", len(s.orders.events))
	}
}

// ---------------------------------------------------------------------------
// ③ 整链：POST 写入的事件被月度聚合扫到
// ---------------------------------------------------------------------------

func TestPartIssueIsPickedUpByMonthlyAggregation(t *testing.T) {
	s := newSpareServer(t, "admin")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing, SectionCode: "S01", Dom: "dom:1",
	})
	rec := s.post(t, "/v1/mechops/orders/1/part-issues",
		`{"spare_part_id":7,"qty":2,"location_id":3,"note":"现场更换"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Event *mechops.WorkOrderEvent `json:"event"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Event == nil || body.Event.EventType != mechops.WOEventPartIssued {
		t.Fatalf("响应没带 part_issued 事件：%s", rec.Body.String())
	}
	// 审计行：动作必须是 mechops_part_issue，payload 带 part/qty。
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Action != auditmodel.ActionMechopsPartIssue {
		t.Fatalf("审计 action = %q, want %q", row.Action, auditmodel.ActionMechopsPartIssue)
	}
	if !strings.Contains(string(row.PayloadJSON), "spare_part_id") ||
		!strings.Contains(string(row.PayloadJSON), "qty") {
		t.Fatalf("审计 payload 缺 part/qty：%s", string(row.PayloadJSON))
	}

	// 同一个 domain service（同一份 fake）跑月度聚合 → actual_qty 必须出现。
	period := time.Now().UTC().Format("2006-01")
	ctx := context.Background()
	res, err := s.domain.ComputeMonthlyConsumption(ctx, period)
	if err != nil {
		t.Fatalf("compute: %v", err)
	}
	if res.RowsUpserted != 1 {
		t.Fatalf("rows = %d, want 1（登记的事件应汇总成一行）", res.RowsUpserted)
	}
	report, err := s.domain.SpareConsumptionReport(ctx, biz.Scope{IsSuperuser: true}, biz.SpareConsumptionQuery{})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if len(report.Rows) != 1 {
		t.Fatalf("报表行 = %d, want 1", len(report.Rows))
	}
	if report.Rows[0].ActualQty != 2 || report.Rows[0].SectionCode != "S01" {
		t.Fatalf("报表行 = %+v, want actual_qty=2 section=S01", report.Rows[0])
	}
	if report.Rows[0].PartCode != "SP-0007" {
		t.Fatalf("备件展示列没带上：%+v", report.Rows[0])
	}
}

// ---------------------------------------------------------------------------
// ④ 错误码
// ---------------------------------------------------------------------------

func TestPartIssueRejectsZeroQty(t *testing.T) {
	s := newSpareServer(t, "admin")
	s.orders.add(&mechops.WorkOrder{ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing, Dom: "dom:1"})
	rec := s.post(t, "/v1/mechops/orders/1/part-issues", `{"spare_part_id":7,"qty":0}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", body.Code)
	}
}

func TestPartIssueUnknownOrderIsNotFound(t *testing.T) {
	s := newSpareServer(t, "admin")
	rec := s.post(t, "/v1/mechops/orders/999/part-issues", `{"spare_part_id":7,"qty":2}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404（body=%s）", rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.not_found" {
		t.Fatalf("code = %q, want mechops.not_found", body.Code)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 路由必须挂在 PC 组（Register），不是 RegisterH5
// ---------------------------------------------------------------------------

func TestSpareRoutesAreMountedOnThePCRouter(t *testing.T) {
	domain := biz.New(biz.Options{
		Spares: newRouteSpareRepo(newRouteOrderRepo()),
		Orders: newRouteOrderRepo(),
	})
	h := New(svc.New(domain, nil))

	pc := chi.NewRouter()
	h.Register(pc)
	h5 := chi.NewRouter()
	h.RegisterH5(h5)

	walk := func(r chi.Router, method, path string) bool {
		found := false
		_ = chi.Walk(r, func(m, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if m == method && route == path {
				found = true
			}
			return nil
		})
		return found
	}
	if !walk(pc, http.MethodGet, "/v1/mechops/spare-forecasts") {
		t.Fatal("GET /spare-forecasts 必须挂在 PC 组")
	}
	if !walk(pc, http.MethodPost, "/v1/mechops/orders/{id}/part-issues") {
		t.Fatal("POST /orders/{id}/part-issues 必须挂在 PC 组")
	}
	if walk(h5, http.MethodGet, "/v1/mechops/spare-forecasts") ||
		walk(h5, http.MethodPost, "/v1/mechops/orders/{id}/part-issues") {
		t.Fatal("T-55 的两个端点不该出现在 H5 组（H5 领件属 T-39）")
	}
}
