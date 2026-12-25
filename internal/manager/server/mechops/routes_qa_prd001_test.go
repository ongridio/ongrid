package mechops

// ---------------------------------------------------------------------------
// QA（严过关）独立复核：PRD-001 的 HTTP 层行为
//
// 这份文件**不是**工程师用例的副本。它自带装配（newQAPRD001Server）、自带种子
// 数据（订单号 / 设备码 / 用户 id 全部与工程师那批不同），断言的是"我读说明书
// 之后认为应该发生什么"，而不是"代码现在输出什么"。
//
// 覆盖（对应派工的 D2/D4/D5/D6/F）：
//
//	① 五条被删端点在两张路由表里都不存在（404），且不是 mechops.* 业务错；
//	   `GET /extension-points` 仍在（200）；`POST /orders` 仍能建单。
//	② V@H5：读面 6 条 200、写面 7 条 403。
//	③ FR-405：P1 无复盘 → 关单成功；复盘后 review_state=done；关单时
//	   review_due_at 被冻结；逾期后 ?review_state=overdue 能查到；
//	   resolution 缺失 / label 缺失仍然阻塞。
//	④ `POST /h5/orders/{id}/result`：同 client_op_id 重放 → replayed=true 且
//	   **只产生一次状态流转**。
//	⑤ `POST /h5/sync`：混合 items 的逐条回执（至少四种 state）+ 逐条键判定，
//	   V 的 report 是 forbidden 而 F 照跑；`client_reported_at` 的窗口语义。
//	⑥ `POST /h5/spare/issue`：缺 order_id 400、part 未命中 404、正常出库。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// qaPRD001Server 是两张路由表 + 一套端口的最小装配。
type qaPRD001Server struct {
	h5     chi.Router
	pc     chi.Router
	orders *routeOrderRepo
	stock  *routeSpareStockRepo
	labels *routeLabelRepo
	audit  *auditRowRecorder
	res    *t51ResourceRepo
}

func newQAPRD001Server(t *testing.T, role string) *qaPRD001Server {
	t.Helper()
	orders := newRouteOrderRepo()
	spares := newRouteSpareRepo(orders)
	stock := newRouteSpareStockRepo(spares, orders)
	labels := newRouteLabelRepo()
	// 备件 SP-0007 在库位 3 有 5 个（领件要水位）。
	stock.addLevel(7, 3, 5)

	resources := &t51ResourceRepo{
		byID: map[uint64]*mechops.Resource{
			qaRes: {
				ID: qaRes, ResourceCode: "RSU-QA-1", Name: "QA 门架 RSU",
				ResourceType: "rsu", Subtype: "rsu", SectionCode: "SEC-QA",
				SiteCode: "SITE-QA", Dom: "dom:1",
			},
		},
		visible: map[uint64]bool{qaRes: true},
	}
	alerts := &routeAlertRepo{byID: map[uint64]*biz.IncidentRow{
		8801: {ID: 8801, Rule: "mechops_rsu_offline", LabelsJSON: `{"resource_id":"9101"}`},
	}}
	domain := biz.New(biz.Options{
		Orders: orders, Spares: spares, SpareStock: stock, Labels: labels,
		Alerts:      alerts,
		SpareMaster: &routeStockMasterRepo{spares: spares, stock: stock},
		Resources:   resources, Status: &t51StatusRepo{},
		Inspections: newRouteInspectionRepo(),
		Log:         inspectionQuietLogger(),
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}

	pc := chi.NewRouter()
	pc.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	pc.Use(withStockRole(role, false))
	handler.Register(pc)

	all := chi.NewRouter()
	all.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	all.Use(withStockRole(role, false))
	handler.Register(all)
	handler.RegisterH5(all)

	return &qaPRD001Server{h5: all, pc: pc, orders: orders, stock: stock,
		labels: labels, audit: recorder, res: resources}
}

const qaRes = uint64(9101)

func (s *qaPRD001Server) do(t *testing.T, router chi.Router, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// qaOrder 造一张形状完整的工单（各 JSON 列都给合法最小串，避免 fake 读回 nil）。
func qaOrder(id uint64, level, status string, assignee *uint64) *mechops.WorkOrder {
	return &mechops.WorkOrder{
		ID: id, OrderNo: fmt.Sprintf("QA-MO-%d", id), Title: "QA 单",
		LevelCode: level, Status: status, Dom: "dom:1", SectionCode: "SEC-QA",
		AssigneeID: assignee, ReviewJSON: "{}", ResourceIDsJSON: "[]",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
		Resolution: "已更换 RSU 电源模块",
	}
}

func (s *qaPRD001Server) order(id uint64) *mechops.WorkOrder { return s.orders.orders[id] }

// ---------------------------------------------------------------------------
// ① 被删端点：五条都不该存在，且不许以 mechops.* 业务错的形式出现
// ---------------------------------------------------------------------------

// TestQAPRD001DeletedEndpointsAreGone 是裁决③的 HTTP 面证据。
//
// "不存在"的判据用 404 + body 不是 mechops.* 错误码：那两条 403 也可能来自
// 守卫短路（那说明路由还在，只是权限不够），所以必须用 admin 身份打。
func TestQAPRD001DeletedEndpointsAreGone(t *testing.T) {
	if routeKeyUsed("mechops:orders:action") {
		t.Error("仍有路由挂在 mechops:orders:action 上 —— 该键已进欠账表（端点按裁决③删除）")
	}
	s := newQAPRD001Server(t, "mechops_admin")
	gone := []struct{ method, path string }{
		{http.MethodGet, "/v1/mechops/discovery/candidates"},
		{http.MethodPost, "/v1/mechops/discovery/candidates/1/promote"},
		{http.MethodPost, "/v1/mechops/orders/1/actions"},
		{http.MethodGet, "/v1/mechops/extension-points/skills"},
		{http.MethodGet, "/v1/mechops/spare-forecasts"},
	}
	for _, g := range gone {
		for name, router := range map[string]chi.Router{"pc": s.pc, "h5": s.h5} {
			rec := s.do(t, router, g.method, g.path, "{}")
			if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s 在 %s 组返回 %d，want 404/405（端点应已删除，body=%s）",
					g.method, g.path, name, rec.Code, strings.TrimSpace(rec.Body.String()))
			}
			if strings.Contains(rec.Body.String(), "mechops.") {
				t.Errorf("%s %s 返回了 mechops.* 业务错误：%s（说明路由还在）",
					g.method, g.path, strings.TrimSpace(rec.Body.String()))
			}
		}
	}

	// 反面对照：同一前缀下**保留**的那条仍在（否则上面五条"删对了"可能只是
	// 整棵子树没挂）。
	if rec := s.do(t, s.pc, http.MethodGet, "/v1/mechops/extension-points", ""); rec.Code != http.StatusOK {
		t.Errorf("GET /extension-points = %d，want 200（FR-906 保留）", rec.Code)
	}
	// 建单主链路仍在（删的是 actions，不是 POST /orders）：判据是"路由在"，
	// 不是"这次的 body 合法"—— 所以只断言不是 404/405。
	if rec := s.do(t, s.pc, http.MethodPost, "/v1/mechops/orders",
		`{"title":"QA 建单","level_code":"P3","resource_ids":[9101]}`); rec.Code == http.StatusNotFound ||
		rec.Code == http.StatusMethodNotAllowed {
		t.Errorf("POST /orders = %d：建单主链路被删了", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// ② V@H5：读面 6 条 200 / 写面 7 条 403
// ---------------------------------------------------------------------------

func TestQAPRD001ViewerH5IsReadOnly(t *testing.T) {
	v := newQAPRD001Server(t, "viewer")
	v.orders.add(qaOrder(1, mechops.LevelP3, mechops.OrderProcessing, nil))

	for _, p := range []string{
		"/v1/mechops/h5/me",
		"/v1/mechops/h5/devices/RSU-QA-1",
		"/v1/mechops/h5/resources/RSU-QA-1",
		"/v1/mechops/h5/orders",
		"/v1/mechops/h5/stock-levels",
		"/v1/mechops/h5/inspection/tasks",
	} {
		if rec := v.do(t, v.h5, http.MethodGet, p, ""); rec.Code != http.StatusOK {
			t.Errorf("V GET %s = %d，want 200（body=%.160s）", p, rec.Code, rec.Body.String())
		}
	}
	for _, rt := range []struct{ path, body string }{
		{"/v1/mechops/h5/reports", `{"resource_code":"RSU-QA-1","fault_type":"rsu_link"}`},
		{"/v1/mechops/h5/orders", `{"resource_code":"RSU-QA-1","fault_type":"rsu_link"}`},
		{"/v1/mechops/h5/orders/1/result", `{"to_status":"resolved","resolution":"x"}`},
		{"/v1/mechops/h5/spare/issue", `{"order_id":1,"part_code":"SP-0007","qty":1,"location_id":3}`},
		{"/v1/mechops/h5/inspection/runs", `{"plan_id":1,"results":[]}`},
		{"/v1/mechops/h5/sync", `{"items":[{"kind":"report","client_op_id":"v-1","resource_code":"RSU-QA-1","fault_type":"rsu_link"}]}`},
		{"/v1/mechops/h5/orders/1/part-issues", `{"items":[{"spare_part_id":7,"location_id":3,"qty":1}]}`},
	} {
		// /h5/sync 是"整批 200 + 逐条 forbidden"的形态（下面单独断言），
		// 其余六条写路由必须直接被键级短路成 403。
		if rt.path == "/v1/mechops/h5/sync" {
			continue
		}
		rec := v.do(t, v.h5, http.MethodPost, rt.path, rt.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("V POST %s = %d，want 403（write 面必须拒，body=%.200s）",
				rt.path, rec.Code, rec.Body.String())
		}
	}
	// V 的 sync：整批 200，但逐条 forbidden —— 不能建出单来。
	//
	// ⚠️ 两种 kind 都要打：report 那一条即使删掉逐条键判定，也会在
	// ReportFaultFromField 的 A 类身份守卫上被拒（回执同样是 forbidden）——
	// 也就是**只有 inspection_run 这一条**能证明"逐条键判定"真的存在
	// （变异验证实测：短路它，report 仍 forbidden 而 inspection_run 不再是）。
	rec := v.do(t, v.h5, http.MethodPost, "/v1/mechops/h5/sync",
		`{"items":[
			{"kind":"report","client_op_id":"v-2","resource_code":"RSU-QA-1","fault_type":"rsu_link"},
			{"kind":"inspection_run","client_op_id":"v-3","plan_id":1,"results":[]}
		]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("V sync = %d，want 200（逐条回执的批量入口）", rec.Code)
	}
	var out struct {
		Results []struct {
			ClientOpID string `json:"client_op_id"`
			State      string `json:"state"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解不出 sync 响应：%v", err)
	}
	if len(out.Results) != 2 {
		t.Fatalf("回执 %d 条，want 2", len(out.Results))
	}
	for _, r := range out.Results {
		if r.State != "forbidden" {
			t.Fatalf("V 的 %s item 回执 = %q，want forbidden（逐条键判定）", r.ClientOpID, r.State)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ FR-405：关单不再以复盘为前置，复盘改为"关单后 24h 的欠账"
// ---------------------------------------------------------------------------

func TestQAPRD001FR405CloseNeedsNoReview(t *testing.T) {
	s := newQAPRD001Server(t, "mechops_admin")
	// P1（最严的一档）：resolution 已填、无 incident（于是没有 label 门禁）。
	s.orders.add(qaOrder(11, mechops.LevelP1, mechops.OrderResolved, nil))
	s.order(11).ResolvedAt = qaTimePtr(time.Now().UTC().Add(-time.Hour))
	// 关单前 review_json 只有 "{}"、reviewed_at 为 nil。
	rec := s.do(t, s.pc, http.MethodPost, "/v1/mechops/orders/11/events",
		`{"to_status":"closed","note":"现场关单"}`)
	if rec.Code == http.StatusConflict {
		var eb errorBody
		_ = json.Unmarshal(rec.Body.Bytes(), &eb)
		t.Fatalf("P1 无复盘关单 = 409（%s）—— FR-405 要求复盘是**关单后** 24h 内的事，"+
			"说明 review_missing 门禁还在（body=%s）", eb.Code, rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("P1 关单 = %d，want 200（body=%.240s）", rec.Code, rec.Body.String())
	}
	o := s.order(11)
	if o.Status != mechops.OrderClosed {
		t.Fatalf("关单后 status = %s，want closed", o.Status)
	}
	// 关单必须冻结 review_due_at（= closed_at + 24h），否则"逾期"永远算不出来。
	if o.ReviewDueAt == nil {
		t.Fatal("关单后 review_due_at 仍是 nil —— 复盘窗口没起算，逾期判定无法成立")
	}
	due := *o.ReviewDueAt
	if o.ClosedAt == nil {
		t.Fatal("关单后 closed_at 为空")
	}
	if d := due.Sub(*o.ClosedAt); d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("review_due_at - closed_at = %v，want 24h", d)
	}

	// 关单后仍能提交复盘（SubmitReview 对 closed 放开），提交后状态 = done。
	rec = s.do(t, s.pc, http.MethodPost, "/v1/mechops/orders/11/review",
		`{"root_cause_class":"power","timeline":["t0 掉线"],"improvements":["加电源监测"],"sla_met":true,"rework":"no","parts_used":{"status":"none"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("关单后补复盘 = %d，want 200（body=%.240s）", rec.Code, rec.Body.String())
	}
	if s.order(11).ReviewedAt == nil {
		t.Fatal("复盘后 reviewed_at 仍为空")
	}
	// 冻结的 due 不能被复盘动作改写。
	if !s.order(11).ReviewDueAt.Equal(due) {
		t.Fatalf("复盘改写了 review_due_at：%v → %v（它只在关单时冻结一次）",
			due, *s.order(11).ReviewDueAt)
	}
	if got := biz.ReviewStateOf(s.order(11), time.Now().UTC()); string(got) != "done" {
		t.Fatalf("复盘后 ReviewStateOf = %q，want done", got)
	}
}

// TestQAPRD001FR405OverdueAndFilters：逾期成立 + 四态过滤能查到。
func TestQAPRD001FR405OverdueAndFilters(t *testing.T) {
	s := newQAPRD001Server(t, "mechops_admin")
	closed := time.Now().UTC().Add(-48 * time.Hour)
	due := closed.Add(24 * time.Hour)

	// 12：已关单 48h、未复盘 → overdue
	o12 := qaOrder(12, mechops.LevelP1, mechops.OrderClosed, nil)
	o12.ClosedAt, o12.ReviewDueAt, o12.ResolvedAt = &closed, &due, &closed
	s.orders.add(o12)
	// 13：刚关单 → pending
	recent := time.Now().UTC().Add(-time.Hour)
	due13 := recent.Add(24 * time.Hour)
	o13 := qaOrder(13, mechops.LevelP2, mechops.OrderClosed, nil)
	o13.ClosedAt, o13.ReviewDueAt, o13.ResolvedAt = &recent, &due13, &recent
	s.orders.add(o13)
	// 14：在途 → not_closed
	s.orders.add(qaOrder(14, mechops.LevelP3, mechops.OrderResolved, nil))

	if got := biz.ReviewStateOf(o12, time.Now().UTC()); string(got) != "overdue" {
		t.Fatalf("超 24h 未复盘 = %q，want overdue", got)
	}
	if got := biz.ReviewStateOf(o13, time.Now().UTC()); string(got) != "pending" {
		t.Fatalf("刚关单 = %q，want pending", got)
	}
	if got := biz.ReviewStateOf(s.order(14), time.Now().UTC()); string(got) != "not_closed" {
		t.Fatalf("在途单 = %q，want not_closed", got)
	}

	// 非法取值必须 400（闭集防笔误）—— 这一条走 HTTP，因为校验在 ListOrders 里。
	if rec := s.do(t, s.pc, http.MethodGet, "/v1/mechops/orders?review_state=whatever", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("?review_state=whatever = %d，want 400（闭集校验）", rec.Code)
	}
	// 注：`?review_state=overdue` 的**过滤结果**不在这一层验 —— 本包的路由级
	// fake（routeOrderRepo.ListOrders）不实现下推谓词，验它只会验出 fake 的自洽。
	// 真正的过滤断言放在 store 层的 qa_prd001_isolation_test.go（真实 SQLite）。
}

// TestQAPRD001FR405OtherCloseGatesStillBlock：摘掉的是 review_missing **一条**。
// resolution 缺失与 label 缺失都必须仍然阻塞关单，且 details 里不再出现 review_missing。
func TestQAPRD001FR405OtherCloseGatesStillBlock(t *testing.T) {
	s := newQAPRD001Server(t, "mechops_admin")

	// (a) 没填处置措施
	noRes := qaOrder(21, mechops.LevelP1, mechops.OrderResolved, nil)
	noRes.Resolution = "   "
	s.orders.add(noRes)
	rec := s.do(t, s.pc, http.MethodPost, "/v1/mechops/orders/21/events", `{"to_status":"closed"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("缺处置措施关单 = %d，want 409（body=%.200s）", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	if !strings.Contains(raw, biz.CloseBlockerResolution) {
		t.Errorf("409 details 里没有 %q：%s", biz.CloseBlockerResolution, raw)
	}
	if strings.Contains(raw, "review_missing") {
		t.Errorf("409 details 里仍有 review_missing（门禁未摘）：%s", raw)
	}

	// (b) 有 incident 但没标注 → label_missing
	inc := uint64(8801)
	withLabel := qaOrder(22, mechops.LevelP1, mechops.OrderResolved, nil)
	withLabel.IncidentID = &inc
	s.orders.add(withLabel)
	rec = s.do(t, s.pc, http.MethodPost, "/v1/mechops/orders/22/events", `{"to_status":"closed"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("缺标注关单 = %d，want 409（body=%.200s）", rec.Code, rec.Body.String())
	}
	if raw := rec.Body.String(); !strings.Contains(raw, biz.CloseBlockerLabel) ||
		strings.Contains(raw, "review_missing") {
		t.Errorf("409 details 应为 label_missing 且不含 review_missing：%s", raw)
	}

	// (c) 补上标注后可关单（P1 且**没有复盘**）—— 这正是 FR-405 的落点。
	if rec := s.do(t, s.pc, http.MethodPost, "/v1/mechops/alerts/8801/label",
		`{"is_true":"true","root_cause_confirmed":"confirmed","rework":"no","note":"QA 标注"}`); rec.Code != http.StatusOK {
		t.Fatalf("补标注 = %d，want 200（body=%.200s）", rec.Code, rec.Body.String())
	}
	if rec := s.do(t, s.pc, http.MethodPost, "/v1/mechops/orders/22/events", `{"to_status":"closed"}`); rec.Code != http.StatusOK {
		t.Fatalf("标注补齐后 P1 关单 = %d，want 200（body=%.240s）", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// ④ /h5/orders/{id}/result 的幂等重放
// ---------------------------------------------------------------------------

func TestQAPRD001H5OrderResultReplaysOnce(t *testing.T) {
	s := newQAPRD001Server(t, "mechops_field")
	mine := uint64(4242) // withStockRole 的 UserID
	s.orders.add(qaOrder(31, mechops.LevelP2, mechops.OrderProcessing, &mine))

	body := `{"to_status":"resolved","resolution":"已更换 RSU 电源模块","note":"现场完成","client_op_id":"qa-op-31"}`
	rec := s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/orders/31/result", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次填结果 = %d，want 200（body=%.240s）", rec.Code, rec.Body.String())
	}
	first := s.orders.updates
	var out struct {
		Order    json.RawMessage `json:"order"`
		Events   []json.RawMessage
		Replayed bool `json:"replayed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解不出响应：%v", err)
	}
	if out.Replayed {
		t.Fatal("首次提交 replayed = true（幂等锚记错了）")
	}
	if s.order(31).Status != mechops.OrderResolved {
		t.Fatalf("首次填结果后 status = %s，want resolved", s.order(31).Status)
	}

	// 同一个 client_op_id 重放：200 + replayed=true，且不再流转一次。
	rec = s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/orders/31/result", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("重放 = %d，want 200（body=%.240s）", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解不出重放响应：%v", err)
	}
	if !out.Replayed {
		t.Fatalf("重放 replayed = false（幂等失效：现场会看到两次成功）body=%.240s", rec.Body.String())
	}
	if s.orders.updates != first {
		t.Fatalf("重放又写了一次库：updates %d → %d（第二条状态流转）", first, s.orders.updates)
	}
}

// ---------------------------------------------------------------------------
// ⑤ /h5/sync 混合批 + client_reported_at
// ---------------------------------------------------------------------------

func TestQAPRD001H5SyncMixedReceipts(t *testing.T) {
	s := newQAPRD001Server(t, "mechops_field")
	// 先建一条：让第二个 item（同 client_op_id）能回 replayed。
	s.orders.add(func() *mechops.WorkOrder {
		o := qaOrder(41, mechops.LevelP3, mechops.OrderPending, nil)
		op := "qa-dup"
		o.ClientOpID = &op
		return o
	}())
	// 一个注定 400 的 report（缺 resource_code）：逐条 failed，不拖整批。
	rec := s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/sync", `{"items":[
		{"kind":"report","client_op_id":"qa-new","resource_code":"RSU-QA-1","fault_type":"rsu_link","description":"门架链路断"},
		{"kind":"report","client_op_id":"qa-dup","resource_code":"RSU-QA-1","fault_type":"rsu_link"},
		{"kind":"report","client_op_id":"qa-bad","fault_type":"rsu_link"},
		{"kind":"spare_issue","client_op_id":"qa-unsup"},
		{"kind":"inspection_run","client_op_id":"qa-insp","plan_id":777,"results":[]}
	]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("混合批 = %d，want 200（单条失败不能让整批失败，body=%.240s）", rec.Code, rec.Body.String())
	}
	var out struct {
		Results []struct {
			ClientOpID string `json:"client_op_id"`
			State      string `json:"state"`
			Reason     string `json:"reason"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解不出响应：%v（body=%.300s）", err, rec.Body.String())
	}
	if len(out.Results) != 5 {
		t.Fatalf("回执 %d 条，want 5（逐条回执，一条都不许吞）", len(out.Results))
	}
	states := map[string]string{}
	for _, r := range out.Results {
		states[r.ClientOpID] = r.State
	}
	if states["qa-new"] != "created" {
		t.Errorf("qa-new = %q，want created", states["qa-new"])
	}
	if states["qa-dup"] != "replayed" {
		t.Errorf("qa-dup = %q，want replayed（幂等锚命中）", states["qa-dup"])
	}
	if states["qa-bad"] != "failed" {
		t.Errorf("qa-bad = %q，want failed（缺 resource_code）", states["qa-bad"])
	}
	if states["qa-unsup"] != "unsupported" {
		t.Errorf("qa-unsup = %q，want unsupported（领件不入离线队列）", states["qa-unsup"])
	}
	// 至少四种 state 必须同时出现过（这就是"混合 items"的意义）。
	distinct := map[string]bool{}
	for _, st := range states {
		distinct[st] = true
	}
	if len(distinct) < 4 {
		t.Errorf("本批只出现 %d 种 state：%v，want ≥4 种", len(distinct), states)
	}
	// 汇总计数必须与逐条回执一致（否则前端的分片/重试逻辑会错）。
	var sum struct {
		Synced     int `json:"synced"`
		Duplicated int `json:"duplicated"`
		Failed     int `json:"failed"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sum)
	if sum.Duplicated != 1 {
		t.Errorf("duplicated = %d，want 1", sum.Duplicated)
	}
	if sum.Failed < 2 {
		t.Errorf("failed = %d，want ≥2（failed + unsupported 至少两条不成功）", sum.Failed)
	}
	// 只新建了 1 张单（qa-new）。qa-dup 是重放、qa-bad 失败、其余不支持。
	if n := len(s.orders.orders); n != 2 {
		t.Errorf("库里共 %d 张单，want 2（1 预置 + 1 新建）", n)
	}
}

// TestQAPRD001H5SyncClientReportedAtWindow：「补传按原时间戳」的三条边界。
//
// 窗口内 → fault_started_at = 原时刻；越界（太老 / 未来）与缺省 → 退回 now。
// created_at 任何情况下都不改（它是审计与判重的时间锚）。
func TestQAPRD001H5SyncClientReportedAtWindow(t *testing.T) {
	s := newQAPRD001Server(t, "mechops_field")
	inWindow := time.Now().UTC().Add(-3 * time.Hour).Format(time.RFC3339)
	tooOld := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	tooNew := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)

	cases := []struct {
		id   string
		body string
		want time.Time // 期望的 fault_started_at（零值 = 期望"接近 now"）
	}{
		{"qa-at-ok", fmt.Sprintf(`{"kind":"report","client_op_id":"qa-at-ok","resource_code":"RSU-QA-1","fault_type":"rsu_link","queued_at":%q}`, inWindow), mustParse(inWindow)},
		{"qa-at-old", fmt.Sprintf(`{"kind":"report","client_op_id":"qa-at-old","resource_code":"RSU-QA-1","fault_type":"rsu_link","queued_at":%q}`, tooOld), time.Time{}},
		{"qa-at-future", fmt.Sprintf(`{"kind":"report","client_op_id":"qa-at-future","resource_code":"RSU-QA-1","fault_type":"rsu_link","queued_at":%q}`, tooNew), time.Time{}},
		{"qa-at-none", `{"kind":"report","client_op_id":"qa-at-none","resource_code":"RSU-QA-1","fault_type":"rsu_link"}`, time.Time{}},
	}
	for _, c := range cases {
		rec := s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/sync", `{"items":[`+c.body+`]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: sync = %d（body=%.200s）", c.id, rec.Code, rec.Body.String())
		}
	}
	byOp := map[string]*mechops.WorkOrder{}
	for _, o := range s.orders.orders {
		if o.ClientOpID != nil {
			byOp[*o.ClientOpID] = o
		}
	}
	okOrder, found := byOp["qa-at-ok"]
	if !found {
		t.Fatal("窗口内的补传没建出单（qa-at-ok）")
	}
	if okOrder.FaultStartedAt == nil {
		t.Fatal("fault_started_at 为空")
	}
	if d := okOrder.FaultStartedAt.Sub(mustParse(inWindow)); d > time.Minute || d < -time.Minute {
		t.Errorf("窗口内 client_reported_at 没落到 fault_started_at：差 %v", d)
	}
	// 越界 / 缺省 → 退回 now（用"接近 now"而不是精确相等：实现取的是 time.Now）。
	for _, id := range []string{"qa-at-old", "qa-at-future", "qa-at-none"} {
		o, ok := byOp[id]
		if !ok {
			t.Fatalf("%s 没建出单", id)
		}
		if o.FaultStartedAt == nil {
			t.Fatalf("%s: fault_started_at 为空", id)
		}
		if d := time.Since(*o.FaultStartedAt); d > 2*time.Minute {
			t.Errorf("%s: fault_started_at 距 now %v，want 退回 now（越界/缺省不该被采用）", id, d)
		}
	}
	// 在线首提（POST /h5/reports）走的是 `client_reported_at` 这个字段名 ——
	// 两条入口的字段名不同（sync 用队列里的 queued_at），都要认，否则前端按
	// api/h5.ts 传 client_reported_at 时服务端会静默当成"没带"。
	//
	// r44 / P2-11：上面 4 条补传已经在 RSU-QA-1 上留下了同类型（rsu_link）的
	// 在途单，这条在线首提会被「同设备同来源类型」门禁拦成 409。本用例要证的是
	// 「字段名认不认」，与判重无关 —— 按 D-r44-1 的出口带 `force` + 理由（测试里
	// 也留痕），而不是弱化门禁（R-6 的裁定）。
	rec := s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/reports", fmt.Sprintf(
		`{"client_op_id":"qa-online-at","resource_code":"RSU-QA-1","fault_type":"rsu_link","client_reported_at":%q,`+
			`"force":true,"dedupe_bypass_reason":"qa: 校验 client_reported_at 窗口字段名"}`, inWindow))
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("在线报修 = %d，want 201（body=%.240s）", rec.Code, rec.Body.String())
	}
	for _, o := range s.orders.orders {
		if o.ClientOpID != nil && *o.ClientOpID == "qa-online-at" {
			if o.FaultStartedAt == nil {
				t.Fatal("在线报修的 fault_started_at 为空")
			}
			if d := o.FaultStartedAt.Sub(mustParse(inWindow)); d > time.Minute || d < -time.Minute {
				t.Errorf("POST /h5/reports 的 client_reported_at 没落到 fault_started_at：差 %v", d)
			}
		}
	}
}

func mustParse(s string) time.Time {
	v, _ := time.Parse(time.RFC3339, s)
	return v
}

func qaTimePtr(v time.Time) *time.Time { return &v }

// ---------------------------------------------------------------------------
// ⑥ /h5/spare/issue：字段整形 + 404 + 正常出库
// ---------------------------------------------------------------------------

func TestQAPRD001H5SpareIssueShapes(t *testing.T) {
	s := newQAPRD001Server(t, "mechops_field")
	mine := uint64(4242)
	o51 := qaOrder(51, mechops.LevelP3, mechops.OrderProcessing, &mine)
	// 库位 3 属 S01（fake 的既有夹具），工单必须同中心，否则领件会先撞
	// stock_cross_section（那是另一条正确行为，但不是本用例要量的）。
	o51.SectionCode = "S01"
	s.orders.add(o51)

	// 缺 order_id → 400
	if rec := s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/spare/issue",
		`{"part_code":"SP-0007","qty":1,"location_id":3}`); rec.Code != http.StatusBadRequest {
		t.Errorf("缺 order_id = %d，want 400（body=%.200s）", rec.Code, rec.Body.String())
	}
	// part_code 未命中 → 404
	if rec := s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/spare/issue",
		`{"order_id":51,"part_code":"SP-NOPE","qty":1,"location_id":3}`); rec.Code != http.StatusNotFound {
		t.Errorf("未命中备件 = %d，want 404（body=%.200s）", rec.Code, rec.Body.String())
	}
	// 正常：出库 2 个（水位 5 → 3）
	rec := s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/spare/issue",
		`{"order_id":51,"part_code":"SP-0007","qty":2,"location_id":3,"note":"QA 现场更换"}`)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("正常领件 = %d，want 200/201（body=%.240s）", rec.Code, rec.Body.String())
	}
	if l := s.stock.level(7, 3); l == nil || l.Qty != 3 {
		t.Errorf("出库后库位 7/3 余量 = %+v，want Qty=3（5 - 2）", l)
	}
	// 别名与主路由同 handler：再用 part-issues 领 1 个，行为必须一致。
	rec = s.do(t, s.h5, http.MethodPost, "/v1/mechops/h5/orders/51/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":1}]}`)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("part-issues = %d，want 200/201（body=%.240s）", rec.Code, rec.Body.String())
	}
	if l := s.stock.level(7, 3); l == nil || l.Qty != 2 {
		t.Errorf("两次出库后余量 = %+v，want Qty=2", l)
	}
}

// 让 context 被用到（Harness 里部分断言走 context 传值路径）。
var _ = context.Background

// strconv 供路径拼接用（保持与既有用例一致的写法）。
var _ = strconv.FormatUint
