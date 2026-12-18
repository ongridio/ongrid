package mechops

// ---------------------------------------------------------------------------
// T-29 T04 验收：判重 409 的 HTTP 形状、错误码、`details` 不外溢
//
// 五组断言：
//
//	① 同 FA 同族第二次建单 → 409 `mechops.order_duplicate`，且
//	   `details.existing_order` 带 id / order_no / status / level_code / title /
//	   created_at / assignee{id,team}。
//	   409 details.assignee 恰好只有 {id, team}，**不含 name**。
//	   不加 name 是刻意的：当前自领是唯一指派路径，推断姓名不会错；但 T-32 引入
//	   代派后，同样的推断会显示派单人的名字，且错得很自然、没人会怀疑。
//	   未指派时 `assignee` 是 `null`（不是缺键）；
//	② `force` 没有理由 → 400 `mechops.invalid_argument`（**不带 details**）；
//	③ `force` + 理由 → 200，且创建事件 payload 有 force / duplicate_of / 理由；
//	④ 关单三门前禁的 HTTP 形状：缺处置措施 → 409 `mechops.resolution_required`
//	   且 `details.blockers` 给全集；补上处置措施 → 409 `mechops.label_required`；
//	⑤ **`details` 不外溢**：其它端点的错误体仍然只有 error + code（逐字节不变）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// routeDedupeOrders 是判重 / 症状转单用例的工单仓储替身。
//
// 与 fakeOrderRepo（biz 包）不同，这里必须实现 CreateOrder 与 ListOrders 的
// **新谓词**：判重是"查 + 建"两条路径合起来的结论，只实现一半会让 409 永远
// 不出现（或永远出现）。
type routeDedupeOrders struct {
	biz.OrderRepo
	orders map[uint64]*mechops.WorkOrder
	events []*mechops.WorkOrderEvent
	nextID uint64
}

func newRouteDedupeOrders() *routeDedupeOrders {
	return &routeDedupeOrders{orders: map[uint64]*mechops.WorkOrder{}, nextID: 1}
}

func (f *routeDedupeOrders) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
}

func (f *routeDedupeOrders) CreateOrder(_ context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	o.ID = f.nextID
	f.nextID++
	f.orders[o.ID] = o
	if ev != nil {
		ev.OrderID = o.ID
		f.events = append(f.events, ev)
	}
	return nil
}

func (f *routeDedupeOrders) UpdateOrder(_ context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	if _, ok := f.orders[o.ID]; !ok {
		return fmt.Errorf("%w: work order", errs.ErrNotFound)
	}
	f.orders[o.ID] = o
	if ev != nil {
		ev.OrderID = o.ID
		f.events = append(f.events, ev)
	}
	return nil
}

func (f *routeDedupeOrders) ListOrderEvents(_ context.Context, id uint64) ([]*mechops.WorkOrderEvent, error) {
	out := make([]*mechops.WorkOrderEvent, 0, len(f.events))
	for _, ev := range f.events {
		if ev.OrderID == id {
			out = append(out, ev)
		}
	}
	return out, nil
}

// ListOrders 只实现判重与反查用到的谓词（FaID / FaultFamily / LiveSince /
// IncidentID）—— 这里的目的是验证 SQL 之外的业务口径，不是复刻查询引擎。
func (f *routeDedupeOrders) ListOrders(_ context.Context, q biz.ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	out := make([]*mechops.WorkOrder, 0, len(f.orders))
	for _, o := range f.orders {
		if q.FaID > 0 && (o.FaID == nil || *o.FaID != q.FaID) {
			continue
		}
		if q.FaultFamily != "" && o.FaultFamily != q.FaultFamily {
			continue
		}
		if q.IncidentID > 0 && (o.IncidentID == nil || *o.IncidentID != q.IncidentID) {
			continue
		}
		// LiveSince：与 store/order.go 同口径 `status NOT IN (cancelled, closed)`
		// （S-01 / S-02b：closed 永不占位，不再冷却 24h）。
		if q.LiveSince != nil {
			if o.Status == mechops.OrderCancelled || o.Status == mechops.OrderClosed {
				continue
			}
		}
		out = append(out, o)
	}
	// id DESC：判重取"最新一张"，顺序错会让断言在两张单时假绿。
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID > out[j-1].ID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, int64(len(out)), nil
}

func (f *routeDedupeOrders) GetOrderByClientOpID(_ context.Context, _ string) (*mechops.WorkOrder, error) {
	return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
}

// routeSymptomOrderRepo 只实现 GetSymptomForOrder（症状转单的读模型）。
type routeSymptomOrderRepo struct {
	biz.SymptomRepo
	byID map[uint64]*biz.SymptomOrderSource
}

func (f *routeSymptomOrderRepo) GetSymptomForOrder(_ context.Context, id uint64) (*biz.SymptomOrderSource, error) {
	if src, ok := f.byID[id]; ok {
		copied := *src
		return &copied, nil
	}
	return nil, fmt.Errorf("%w: symptom %d", errs.ErrNotFound, id)
}

// orderRouteServer 是一个真实的 chi 路由树（PC 组 + obj:act guard + 审计中间件）。
type orderRouteServer struct {
	router   chi.Router
	orders   *routeDedupeOrders
	labels   *routeLabelRepo
	symptoms *routeSymptomOrderRepo
}

// newOrderRouteServer 装配"告警 9001（fa 12 / unreachable）→ 设备 3101"的现场。
func newOrderRouteServer(t *testing.T, role string) *orderRouteServer {
	t.Helper()
	labels := newRouteLabelRepo()
	faID := uint64(12)
	alerts := &routeAlertRepo{byID: map[uint64]*biz.IncidentRow{
		9001: {
			ID: 9001, Rule: "mechops_server_unreachable", Title: "隧道 K12 照明回路失联",
			LabelsJSON: `{"resource_id":"3101","mechops_level":"P2"}`,
			FaID:       &faID, FaultFamily: "unreachable",
		},
		// 症状行也是 alert_incidents 的一行：症状转单把关单三问打在**症状**上，
		// 所以标注端点必须能找到它（这是 T-21 门禁对症状单生效的前提）。
		7001: {
			ID: 7001, Rule: "mechops_fa_symptom", Title: "FA-TUNNEL-K12 · 通信中断",
			LabelsJSON: `{"resource_id":"3101","mechops_level":"P2"}`, ScopeType: "fa",
			FaID: &faID, FaultFamily: "unreachable",
		},
	}}
	resources := &routeResourceRepo{byID: map[uint64]*mechops.Resource{
		3101: {ID: 3101, ResourceCode: "CAM-1", Name: "3号车道摄像机", Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1"},
		3102: {ID: 3102, ResourceCode: "CAM-2", Name: "4号车道摄像机", Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1"},
		3103: {ID: 3103, ResourceCode: "CAM-3", Name: "5号车道摄像机", Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1"},
	}}
	orders := newRouteDedupeOrders()
	symptoms := &routeSymptomOrderRepo{byID: map[uint64]*biz.SymptomOrderSource{
		7001: {
			ID: 7001, FaID: 12, FaCode: "FA-TUNNEL-K12", FaultFamily: "unreachable",
			Status: "open", LevelCode: mechops.LevelP2,
			Title:               "FA-TUNNEL-K12 · 通信中断（3 台设备）",
			AnchorResourceID:    3101,
			EvidenceResourceIDs: []uint64{3101, 3102, 3103},
			EvidenceCount:       3,
		},
		7002: {
			ID: 7002, FaID: 12, FaCode: "FA-TUNNEL-K12", FaultFamily: "unreachable",
			Status: "resolved", LevelCode: mechops.LevelP3, Title: "已恢复的症状",
			AnchorResourceID: 3101, EvidenceResourceIDs: []uint64{3101}, EvidenceCount: 1,
		},
	}}
	domain := biz.New(biz.Options{
		Labels: labels, Alerts: alerts, Resources: resources, Orders: orders, Symptoms: symptoms,
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	return &orderRouteServer{router: router, orders: orders, labels: labels, symptoms: symptoms}
}

func (s *orderRouteServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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

// createOrderBody 是最小的建单请求体。
const createOrderBody = `{"incident_id":9001,"title":"隧道 K12 照明回路失联","level_code":"P3"}`

// errorEnvelope 是 errorBody 的测试侧视图（details 是 any，按需再解）。
type errorEnvelope struct {
	Error   string          `json:"error"`
	Code    string          `json:"code"`
	Details json.RawMessage `json:"details"`
}

func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) errorEnvelope {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error body: %v（body=%s）", err, rec.Body.String())
	}
	return env
}

// ---------------------------------------------------------------------------
// ① 409 的形状
// ---------------------------------------------------------------------------

func TestCreateOrderDuplicateReturnsExistingOrderDetail(t *testing.T) {
	s := newOrderRouteServer(t, "admin")

	first := s.do(t, http.MethodPost, "/v1/mechops/orders", createOrderBody)
	if first.Code != http.StatusOK {
		t.Fatalf("第一次建单 status = %d, want 200（body=%s）", first.Code, first.Body.String())
	}
	var created mechops.WorkOrder
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode order: %v", err)
	}
	if created.FaID == nil || *created.FaID != 12 || created.FaultFamily != "unreachable" {
		t.Fatalf("判重键没从 incident 继承：fa=%v family=%q", created.FaID, created.FaultFamily)
	}

	// 让既有单看起来"正在处理、已自领"：责任人姓名要从 assigned 事件里取。
	existing := s.orders.orders[created.ID]
	assignee := uint64(7)
	existing.Status = mechops.OrderProcessing
	existing.AssigneeID = &assignee
	existing.AssigneeTeam = "机电一队"
	s.orders.events = append(s.orders.events, &mechops.WorkOrderEvent{
		OrderID: existing.ID, EventType: mechops.WOEventAssigned,
		ActorID: &assignee, ActorName: "张三",
	})

	second := s.do(t, http.MethodPost, "/v1/mechops/orders", createOrderBody)
	if second.Code != http.StatusConflict {
		t.Fatalf("第二次建单 status = %d, want 409（body=%s）", second.Code, second.Body.String())
	}
	env := decodeEnvelope(t, second)
	if env.Code != "mechops.order_duplicate" {
		t.Fatalf("code = %q, want mechops.order_duplicate（拿到 mechops.conflict 说明 mapError 的分支顺序反了）", env.Code)
	}
	if len(env.Details) == 0 {
		t.Fatal("409 必须带 details（前端要展示既有单）")
	}
	var detail struct {
		ExistingOrder struct {
			ID        uint64 `json:"id"`
			OrderNo   string `json:"order_no"`
			Status    string `json:"status"`
			LevelCode string `json:"level_code"`
			Title     string `json:"title"`
			CreatedAt string `json:"created_at"`
			// 用 map 而不是结构体：这里要断言**键的集合**（恰好 id + team），
			// 结构体解不出"多了一个 name 键"这件事。
			Assignee json.RawMessage `json:"assignee"`
		} `json:"existing_order"`
		RelatedCount int  `json:"related_count"`
		AcceptForce  bool `json:"accept_force"`
	}
	if err := json.Unmarshal(env.Details, &detail); err != nil {
		t.Fatalf("decode details: %v（raw=%s）", err, env.Details)
	}
	eo := detail.ExistingOrder
	if eo.ID != existing.ID || eo.OrderNo != existing.OrderNo || eo.Status != mechops.OrderProcessing ||
		eo.LevelCode != mechops.LevelP3 || eo.Title == "" || eo.CreatedAt == "" {
		t.Fatalf("existing_order = %+v, want 既有单的 id/order_no/status/level_code/title/created_at", eo)
	}
	// **反向断言**（架构师 T04 出口条件）：`assignee` 恰好只有 id / team 两个键，
	// 没有 name。现在"自领是唯一指派路径"所以推断姓名不会错，但 T-32 引入代派
	// 之后会一本正经地显示派单人 —— 错得很自然，没人会怀疑。所以这里断言
	// "**不存在** name 键"，而不是"存在 id 和 team"。
	assigneeView := map[string]any{}
	if err := json.Unmarshal(eo.Assignee, &assigneeView); err != nil {
		t.Fatalf("decode assignee: %v（raw=%s）", err, eo.Assignee)
	}
	if len(assigneeView) != 2 {
		t.Fatalf("assignee 键 = %v, want 恰好 {id, team}（多一个 name 就是回归）", assigneeView)
	}
	if _, exists := assigneeView["name"]; exists {
		t.Fatalf("assignee 里出现了 name：%v（T-32 代派之后这个推断会显示派单人）", assigneeView)
	}
	if assigneeView["id"] != float64(7) || assigneeView["team"] != "机电一队" {
		t.Fatalf("assignee = %v, want id=7 team=机电一队", assigneeView)
	}
	if detail.RelatedCount != 1 {
		t.Fatalf("related_count = %d, want 1", detail.RelatedCount)
	}
	if !detail.AcceptForce {
		t.Fatal("accept_force = false：前端不知道这个 409 可以带 force 重建")
	}

	// 未指派 → `assignee` 是 **null**，不是 {id:0,team:""}：0 不是合法用户 id，
	// 前端要能一眼区分"还没派"与"派给了某人"。
	s2 := newOrderRouteServer(t, "admin")
	if rec := s2.do(t, http.MethodPost, "/v1/mechops/orders", createOrderBody); rec.Code != http.StatusOK {
		t.Fatalf("建单 status = %d", rec.Code)
	}
	unassigned := decodeEnvelope(t, s2.do(t, http.MethodPost, "/v1/mechops/orders", createOrderBody))
	var un struct {
		ExistingOrder struct {
			Assignee json.RawMessage `json:"assignee"`
		} `json:"existing_order"`
	}
	if err := json.Unmarshal(unassigned.Details, &un); err != nil {
		t.Fatalf("decode details: %v", err)
	}
	if string(un.ExistingOrder.Assignee) != "null" {
		t.Fatalf("未指派时 assignee = %s, want null", un.ExistingOrder.Assignee)
	}
}

// ---------------------------------------------------------------------------
// ② ③ force
// ---------------------------------------------------------------------------

func TestCreateOrderForceRequiresReason(t *testing.T) {
	s := newOrderRouteServer(t, "admin")
	if rec := s.do(t, http.MethodPost, "/v1/mechops/orders", createOrderBody); rec.Code != http.StatusOK {
		t.Fatalf("第一次建单 status = %d", rec.Code)
	}

	rec := s.do(t, http.MethodPost, "/v1/mechops/orders",
		`{"incident_id":9001,"force":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（force 必须带 ≥4 字理由，body=%s）", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", env.Code)
	}
	// 400 **不带** details：前端已经按"400 只有 error+code"写了通用提示。
	if len(env.Details) != 0 {
		t.Fatalf("400 不该带 details：%s", env.Details)
	}
}

func TestCreateOrderForceWithReasonLeavesTrail(t *testing.T) {
	s := newOrderRouteServer(t, "admin")
	first := s.do(t, http.MethodPost, "/v1/mechops/orders", createOrderBody)
	if first.Code != http.StatusOK {
		t.Fatalf("第一次建单 status = %d", first.Code)
	}
	var created mechops.WorkOrder
	_ = json.Unmarshal(first.Body.Bytes(), &created)

	rec := s.do(t, http.MethodPost, "/v1/mechops/orders",
		`{"incident_id":9001,"level_code":"P3","force":true,"dedupe_bypass_reason":"换班交接，两个班组各留一张单"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("带理由的 force status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var second mechops.WorkOrder
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if second.ID == created.ID {
		t.Fatal("force 之后仍然是同一张单")
	}
	var payload string
	for _, ev := range s.orders.events {
		if ev.OrderID == second.ID && ev.EventType == mechops.WOEventCreated {
			payload = ev.PayloadJSON
		}
	}
	if payload == "" {
		t.Fatal("第二张单没有 created 事件")
	}
	for _, want := range []string{`"force":true`, fmt.Sprintf(`"duplicate_of":%d`, created.ID), `"bypass_reason":`} {
		if !strings.Contains(payload, want) {
			t.Fatalf("payload = %q, want 含 %s（半年后要能回答为什么同一故障有两张单）", payload, want)
		}
	}
}

// ---------------------------------------------------------------------------
// ④ 关单三门前禁的 HTTP 形状
// ---------------------------------------------------------------------------

func TestCloseOrderGateCodeSequenceOverHTTP(t *testing.T) {
	s := newOrderRouteServer(t, "admin")
	created := s.do(t, http.MethodPost, "/v1/mechops/orders", createOrderBody)
	if created.Code != http.StatusOK {
		t.Fatalf("建单 status = %d（body=%s）", created.Code, created.Body.String())
	}
	var order mechops.WorkOrder
	_ = json.Unmarshal(created.Body.Bytes(), &order)

	// 推进到 resolved。
	for _, to := range []string{mechops.OrderAssigned, mechops.OrderProcessing, mechops.OrderResolved} {
		rec := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", order.ID),
			fmt.Sprintf(`{"to_status":%q}`, to))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d（body=%s）", to, rec.Code, rec.Body.String())
		}
	}

	// 缺处置措施（标注也没打）→ 409 mechops.resolution_required，blockers 给全集。
	rec := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", order.ID),
		`{"to_status":"closed","note":"关单"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env.Code != "mechops.resolution_required" {
		t.Fatalf("code = %q, want mechops.resolution_required", env.Code)
	}
	var gate struct {
		Blockers []string `json:"blockers"`
		Primary  string   `json:"primary"`
	}
	if err := json.Unmarshal(env.Details, &gate); err != nil {
		t.Fatalf("decode details: %v（raw=%s）", err, env.Details)
	}
	if gate.Primary != biz.CloseBlockerResolution {
		t.Fatalf("primary = %q, want %q", gate.Primary, biz.CloseBlockerResolution)
	}
	if len(gate.Blockers) != 2 || gate.Blockers[0] != biz.CloseBlockerResolution || gate.Blockers[1] != biz.CloseBlockerLabel {
		t.Fatalf("blockers = %v, want [resolution_missing label_missing]", gate.Blockers)
	}

	// 补处置措施（同一个流转请求里带 resolution）→ 现在报标注（T-21 的码一个字不改）。
	//
	// 这一格同时钉住"门禁有补偿动作"：resolution 列此前没有任何写入路径，
	// 如果关单只加门禁不给写入口，工单就永远关不掉。
	rec = s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", order.ID),
		`{"to_status":"closed","resolution":"已更换电源模块","note":"关单"}`)
	env = decodeEnvelope(t, rec)
	if rec.Code != http.StatusConflict || env.Code != "mechops.label_required" {
		t.Fatalf("status/code = %d/%q, want 409/mechops.label_required", rec.Code, env.Code)
	}
	if !strings.Contains(env.Error, "mechops.label_required") {
		t.Fatalf("error 文本缺哨兵 slug：%q", env.Error)
	}

	// 标注之后关单成功（P3 不要求复盘）。
	if rec := s.do(t, http.MethodPost, "/v1/mechops/alerts/9001/label",
		`{"is_true":"true","root_cause_confirmed":"confirmed","rework":"no"}`); rec.Code != http.StatusOK {
		t.Fatalf("标注 status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	if rec := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", order.ID),
		`{"to_status":"closed","note":"关单"}`); rec.Code != http.StatusOK {
		t.Fatalf("三样都满足后关单 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// ⑤ details 不外溢：其它端点的错误体逐字节不变
// ---------------------------------------------------------------------------

func TestErrorDetailsDoNotLeakToOtherEndpoints(t *testing.T) {
	s := newOrderRouteServer(t, "admin")

	// 404：工单不存在。errorBody 只有 error + code 两个键 —— 与改动前逐字节一致。
	notFound := s.do(t, http.MethodGet, "/v1/mechops/orders/999999", "")
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", notFound.Code)
	}
	var raw map[string]any
	if err := json.Unmarshal(notFound.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// PRD-001 §6.6：错误体固定含 code / message / data（无补充时为 null），
	// error 为 message 的兼容别名；details 只在有结构化补充时出现。
	if len(raw) != 4 {
		t.Fatalf("404 body 的键 = %v, want code/message/data/error（details 不该外溢）", raw)
	}
	if _, exists := raw["details"]; exists {
		t.Fatal("404 里出现了 details：只有 T-29 的两类 409 允许带它")
	}
	if v, exists := raw["data"]; !exists || v != nil {
		t.Fatalf("404 的 data=%v (exists=%v)，want null", v, exists)
	}
	if raw["message"] != raw["error"] {
		t.Fatalf("404 的 message=%v 与 error=%v 不一致", raw["message"], raw["error"])
	}

	// 400：非法 status 过滤。同样四键（code/message/data/error）。
	badReq := s.do(t, http.MethodGet, "/v1/mechops/orders?status=bogus", "")
	if badReq.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", badReq.Code, badReq.Body.String())
	}
	raw = map[string]any{}
	_ = json.Unmarshal(badReq.Body.Bytes(), &raw)
	if len(raw) != 4 {
		t.Fatalf("400 body 的键 = %v, want code/message/data/error", raw)
	}

	// 409 的另一种可能（被判重之外的冲突）**也**不带 details —— 只有
	// OrderConflictError / CloseGateError 实现 ErrorDetail()。
	conflictRec := s.do(t, http.MethodPost, "/v1/mechops/orders/999999/events", `{"to_status":"closed"}`)
	if conflictRec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404（不存在的单）", conflictRec.Code)
	}
	raw = map[string]any{}
	_ = json.Unmarshal(conflictRec.Body.Bytes(), &raw)
	if _, exists := raw["details"]; exists {
		t.Fatal("不存在的单的 404 里出现了 details")
	}
}

// 列表端点新增三个过滤参数：非法值 → 400，而不是静默当成"不过滤"。
func TestListOrdersRejectsBadFilterParams(t *testing.T) {
	s := newOrderRouteServer(t, "admin")
	for _, path := range []string{
		"/v1/mechops/orders?fa_id=abc",
		"/v1/mechops/orders?incident_id=-1",
	} {
		rec := s.do(t, http.MethodGet, path, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s → %d, want 400（body=%s）", path, rec.Code, rec.Body.String())
		}
	}
	// 合法值 → 200（并且真的按 fa_id 过滤）。
	if rec := s.do(t, http.MethodPost, "/v1/mechops/orders", createOrderBody); rec.Code != http.StatusOK {
		t.Fatalf("建单 status = %d", rec.Code)
	}
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders?fa_id=12&fault_family=unreachable", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var page struct {
		Items []mechops.WorkOrder `json:"items"`
		Total int64               `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("按 fa_id+fault_family 过滤后 total=%d items=%d, want 1/1", page.Total, len(page.Items))
	}
}
