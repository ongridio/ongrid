package mechops

// ---------------------------------------------------------------------------
// T-33 / FR-405 HTTP 层验收
//
// 四组断言：
//
//	① `GET /orders?review_state=` 四值都被透传到存储查询（**下推**，不是取回来再筛）
//	② 非法值 → 400 `mechops.invalid_argument`（不静默当"不过滤"）
//	③ `GET /orders/{id}` 的 `review` 段七键齐全，且 state / timing 与行上的数据一致
//	④ `POST /orders/{id}/review` 在 **closed** 单上 200（放开之前这里必 409），
//	   在 cancelled 上 409；body 里的 parts_used / knowledge_candidates 原样透传到 biz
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

// reviewRouteOrders 是复盘相关端点的工单仓储替身。
//
// 刻意**记录最后一次 ListOrders 的入参**：HTTP 层要证的不是"过滤对不对"
// （那是 store 的事），而是"参数有没有被透传下去"。少了这条，handler 把
// review_state 丢掉时整条链路照样绿。
type reviewRouteOrders struct {
	biz.OrderRepo
	orders    map[uint64]*mechops.WorkOrder
	lastQuery biz.ListOrdersQuery
	listCalls int
}

func (f *reviewRouteOrders) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
}

func (f *reviewRouteOrders) UpdateOrder(_ context.Context, o *mechops.WorkOrder, _ *mechops.WorkOrderEvent) error {
	if _, ok := f.orders[o.ID]; !ok {
		return fmt.Errorf("%w: work order", errs.ErrNotFound)
	}
	f.orders[o.ID] = o
	return nil
}

func (f *reviewRouteOrders) ListOrderEvents(_ context.Context, _ uint64) ([]*mechops.WorkOrderEvent, error) {
	return []*mechops.WorkOrderEvent{}, nil
}

func (f *reviewRouteOrders) ListOrders(_ context.Context, q biz.ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	f.lastQuery = q
	f.listCalls++
	out := make([]*mechops.WorkOrder, 0, len(f.orders))
	for _, o := range f.orders {
		out = append(out, o)
	}
	return out, int64(len(out)), nil
}

type reviewRouteServer struct {
	router chi.Router
	orders *reviewRouteOrders
}

// newReviewRouteServer 装配一个真实的 chi 路由树。
//
// 两张单：
//
//	501 已关单 30h、due 已过、未复盘 → overdue
//	502 已取消                        → cancelled（复盘必须 409）
func newReviewRouteServer(t *testing.T, role string) *reviewRouteServer {
	t.Helper()
	now := time.Now()
	closed := now.Add(-30 * time.Hour)
	due := closed.Add(biz.ReviewWindow)
	resourceIDs := "[]"
	orders := &reviewRouteOrders{orders: map[uint64]*mechops.WorkOrder{
		501: {
			ID: 501, OrderNo: "MO-501", Title: "隧道照明离线", LevelCode: mechops.LevelP1,
			Status: mechops.OrderClosed, Dom: "dom:1", SectionCode: "S01",
			ClosedAt: &closed, ReviewDueAt: &due, ReviewJSON: "{}",
			ResourceIDsJSON: resourceIDs, ImpactScopeJSON: "{}",
			AttachmentsJSON: "[]", PropsJSON: "{}",
		},
		502: {
			ID: 502, OrderNo: "MO-502", Title: "误报单", LevelCode: mechops.LevelP3,
			Status: mechops.OrderCancelled, Dom: "dom:1", SectionCode: "S01",
			ReviewJSON: "{}", ResourceIDsJSON: resourceIDs, ImpactScopeJSON: "{}",
			AttachmentsJSON: "[]", PropsJSON: "{}",
		},
	}}
	domain := biz.New(biz.Options{Orders: orders})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	return &reviewRouteServer{router: router, orders: orders}
}

func (s *reviewRouteServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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
// ① review_state 透传到存储查询
// ---------------------------------------------------------------------------

func TestListOrdersPassesReviewStateDown(t *testing.T) {
	for _, state := range biz.AllReviewStates() {
		s := newReviewRouteServer(t, "admin")
		rec := s.do(t, http.MethodGet, "/v1/mechops/orders?review_state="+state, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("review_state=%s → %d, want 200（body=%s）", state, rec.Code, rec.Body.String())
		}
		// **下推**的证据：存储查询的入参里带着它。
		if s.orders.lastQuery.ReviewState != state {
			t.Fatalf("review_state=%s 没有透传到 ListOrdersQuery（got %q）—— "+
				"handler 丢掉参数时列表会返回全部单，而调用方以为在看逾期单",
				state, s.orders.lastQuery.ReviewState)
		}
	}
	// 不传 = 不过滤（既有调用的行集合与改动前完全一致）。
	s := newReviewRouteServer(t, "admin")
	if rec := s.do(t, http.MethodGet, "/v1/mechops/orders", ""); rec.Code != http.StatusOK {
		t.Fatalf("不带 review_state → %d", rec.Code)
	}
	if s.orders.lastQuery.ReviewState != "" {
		t.Fatalf("不带 review_state 时被塞了 %q", s.orders.lastQuery.ReviewState)
	}
}

// ---------------------------------------------------------------------------
// ② 非法值 400
// ---------------------------------------------------------------------------

func TestListOrdersRejectsBadReviewState(t *testing.T) {
	for _, bad := range []string{"overdu", "OPEN", "done,overdue", "1"} {
		s := newReviewRouteServer(t, "admin")
		rec := s.do(t, http.MethodGet, "/v1/mechops/orders?review_state="+bad, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("review_state=%q → %d, want 400（不静默当「不过滤」）", bad, rec.Code)
		}
		env := decodeEnvelope(t, rec)
		if env.Code != "mechops.invalid_argument" {
			t.Fatalf("review_state=%q → code %q", bad, env.Code)
		}
		// 400 必须**早于**任何查询（拼错的参数不该产生一次全表扫）。
		if s.orders.listCalls != 0 {
			t.Fatalf("review_state=%q 被拒之前已经查了一次库", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ GET /orders/{id} 的 review 段
// ---------------------------------------------------------------------------

func TestGetOrderExposesReviewSegment(t *testing.T) {
	s := newReviewRouteServer(t, "admin")
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/501", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Order struct {
			ReviewDueAt *time.Time `json:"review_due_at"`
			ReviewedAt  *time.Time `json:"reviewed_at"`
		} `json:"order"`
		Review struct {
			State       string         `json:"state"`
			Timing      string         `json:"timing"`
			DueAt       *time.Time     `json:"due_at"`
			ReviewedAt  *time.Time     `json:"reviewed_at"`
			LateMinutes int            `json:"late_minutes"`
			Incomplete  bool           `json:"incomplete"`
			Review      map[string]any `json:"review"`
		} `json:"review"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	// order 段追加的两列（既有字段不变，只增）。
	if body.Order.ReviewDueAt == nil {
		t.Fatal("order.review_due_at 没透出")
	}
	if body.Order.ReviewedAt != nil {
		t.Fatal("未复盘时 order.reviewed_at 必须是 null")
	}
	// review 段七键。
	if body.Review.State != string(biz.ReviewStateOverdue) {
		t.Fatalf("review.state = %q, want overdue（关单 30h 未复盘）", body.Review.State)
	}
	if body.Review.Timing != "" {
		t.Fatalf("未复盘时 timing = %q，want 空串（空是「还没复盘」，不是第四种及时性）", body.Review.Timing)
	}
	if body.Review.DueAt == nil || body.Review.ReviewedAt != nil {
		t.Fatalf("due_at / reviewed_at = %v / %v", body.Review.DueAt, body.Review.ReviewedAt)
	}
	if body.Review.LateMinutes != 0 {
		t.Fatalf("未复盘时 late_minutes = %d，want 0", body.Review.LateMinutes)
	}
	if !body.Review.Incomplete {
		t.Fatal("review_json 是 {}：缺 parts_used 时必须 incomplete=true")
	}
	if body.Review.Review == nil {
		t.Fatal("review.review 段缺失（应当是 {} 而不是 null）")
	}
}

// ---------------------------------------------------------------------------
// ④ POST /orders/{id}/review
// ---------------------------------------------------------------------------

func TestReviewOrderOnClosedOrder(t *testing.T) {
	s := newReviewRouteServer(t, "admin")
	body := `{"root_cause_class":"光纤收发器光衰","rework":"no","parts_used":{"status":"used","items":[{"name":"电源模块","qty":1}]},` +
		`"knowledge_candidates":[{"title":"隧道 PLC 失联优先查光纤收发器"}]}`
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/review", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）—— 关单后复盘被拒就等于验收不可实现", rec.Code, rec.Body.String())
	}
	var out struct {
		OK         bool   `json:"ok"`
		ReviewJSON string `json:"review_json"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.OK || out.ReviewJSON == "" {
		t.Fatalf("响应 = %+v（既有形状 {ok, review_json} 不能变）", out)
	}
	// body 里的两个新字段必须原样到 biz（handler 不做业务校验，但也不能丢字段）。
	var review map[string]any
	if err := json.Unmarshal([]byte(out.ReviewJSON), &review); err != nil {
		t.Fatalf("review_json 不是对象：%q", out.ReviewJSON)
	}
	parts, ok := review["parts_used"].(map[string]any)
	if !ok || parts["status"] != "used" {
		t.Fatalf("parts_used 没透传：%v", review["parts_used"])
	}
	cands, ok := review["knowledge_candidates"].([]any)
	if !ok || len(cands) != 1 {
		t.Fatalf("knowledge_candidates 没透传：%v", review["knowledge_candidates"])
	}
	if cands[0].(map[string]any)["status"] != biz.KnowledgeStatusPendingReview {
		t.Fatalf("候选状态 = %v, want %s", cands[0].(map[string]any)["status"], biz.KnowledgeStatusPendingReview)
	}
	// 列 write-once 已写、review_json 不再不完整。
	order := s.orders.orders[501]
	if order.ReviewedAt == nil {
		t.Fatal("reviewed_at 列没写")
	}
	if biz.ReviewIncomplete(review) {
		t.Fatal("备件与候选都填了，仍判不完整")
	}
}

func TestReviewOrderOnCancelledOrder409(t *testing.T) {
	s := newReviewRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/502/review", `{"root_cause_class":"x"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（取消的单没有复盘对象）", rec.Code)
	}
	if env := decodeEnvelope(t, rec); env.Code != "mechops.conflict" {
		t.Fatalf("code = %q, want mechops.conflict", env.Code)
	}
	if s.orders.orders[502].ReviewedAt != nil {
		t.Fatal("409 时不该写 reviewed_at")
	}
}

// body 里的 parts_used 非法 → 400（不是被静默忽略）。
func TestReviewOrderRejectsBadPartsUsed(t *testing.T) {
	s := newReviewRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/review",
		`{"root_cause_class":"x","rework":"no","parts_used":{"status":"maybe"}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", env.Code)
	}
}

// F 也能查、也能复盘自己的单（权限全复用 orders:list / orders:write，零新增键）。
func TestReviewEndpointsReuseOrderPermissions(t *testing.T) {
	s := newReviewRouteServer(t, "field")
	if rec := s.do(t, http.MethodGet, "/v1/mechops/orders?review_state=overdue", ""); rec.Code != http.StatusOK {
		t.Fatalf("F 查逾期单 status = %d, want 200（orders:list）", rec.Code)
	}
	if rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/review", `{"root_cause_class":"x","rework":"no","parts_used":{"status":"none"}}`); rec.Code != http.StatusOK {
		t.Fatalf("F 提交复盘 status = %d, want 200（orders:write）", rec.Code)
	}
}
