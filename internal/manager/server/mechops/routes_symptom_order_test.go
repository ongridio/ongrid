package mechops

// ---------------------------------------------------------------------------
// T-29 T05 验收：症状转单的 HTTP 全链路
//
// 一条链把四件事串起来（这是"零代码覆盖"那一格的证明）：
//
//	① `POST /v1/mechops/symptoms/{id}/orders` → 200，工单的 incident_id = **症状
//	   行 id**、fa_id / fault_family 从症状继承、resource_ids_json = 证据设备集合；
//	② 同一条症状再转一次 → 409 `mechops.order_duplicate`（判重就是幂等层）；
//	③ 推进到 resolved 后不带标注关单 → **409 `mechops.label_required`** ——
//	   T-21 的标注门禁对症状单**零代码生效**（门禁读 GetLabel(incident_id)，
//	   而 incident_id 就是症状 id）；
//	④ 给症状打三问之后关单 → 200。
//
// 另外两条边界：`status = resolved` 的症状 → 409（等它 reopen）；
// 不存在的症状 id → 404（不能当成"普通告警"继续）。
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func TestSymptomOrderHappyPathAndLabelGate(t *testing.T) {
	s := newOrderRouteServer(t, "admin")

	// ① 转单。
	rec := s.do(t, http.MethodPost, "/v1/mechops/symptoms/7001/orders", `{"note":"调度派单"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var order mechops.WorkOrder
	if err := json.Unmarshal(rec.Body.Bytes(), &order); err != nil {
		t.Fatalf("decode order: %v", err)
	}
	if order.IncidentID == nil || *order.IncidentID != 7001 {
		t.Fatalf("incident_id = %v, want 7001（= 症状行 id，T-21 的标注门禁靠它生效）", order.IncidentID)
	}
	if order.FaID == nil || *order.FaID != 12 || order.FaultFamily != "unreachable" {
		t.Fatalf("判重键 = (%v, %q), want (12, unreachable)", order.FaID, order.FaultFamily)
	}
	if order.Status != mechops.OrderPending || order.AssigneeID != nil {
		t.Fatalf("status/assignee = %q/%v, want pending/nil（建单即待派）", order.Status, order.AssigneeID)
	}
	var ids []uint64
	if err := json.Unmarshal([]byte(order.ResourceIDsJSON), &ids); err != nil {
		t.Fatalf("resource_ids_json: %v", err)
	}
	if len(ids) != 3 || ids[0] != 3101 {
		t.Fatalf("resource_ids_json = %v, want 3 个设备且锚点 3101 置首", ids)
	}

	// ② 同一条症状再转一次 → 判重。
	again := s.do(t, http.MethodPost, "/v1/mechops/symptoms/7001/orders", "")
	if again.Code != http.StatusConflict {
		t.Fatalf("第二次转单 status = %d, want 409（body=%s）", again.Code, again.Body.String())
	}
	env := decodeEnvelope(t, again)
	if env.Code != "mechops.order_duplicate" {
		t.Fatalf("code = %q, want mechops.order_duplicate", env.Code)
	}

	// ③ 推进到 resolved，不带标注关单 → T-21 的门禁必须拦住这张症状单。
	for _, to := range []string{mechops.OrderAssigned, mechops.OrderProcessing, mechops.OrderResolved} {
		step := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", order.ID),
			fmt.Sprintf(`{"to_status":%q}`, to))
		if step.Code != http.StatusOK {
			t.Fatalf("%s status = %d（body=%s）", to, step.Code, step.Body.String())
		}
	}
	// 先补复盘，让"标注缺失"成为唯一的 blocker（证明它确实是标注门禁）。
	// 复盘是必须的：症状级别是 P2，而 P1/P2 关单要求复盘 —— 症状单继承级别，
	// 所以它同样受那条**分级**门禁约束（这是一条真实约束，不是用例的麻烦）。
	// 处置措施随关单请求一起带（见下面的 close 请求体）。
	reviewRec := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/review", order.ID),
		`{"root_cause_class":"hardware","timeline":["08:00 告警"],"improvements":["备件前置"],"sla_met":true,"rework":"no","parts_used":{"status":"none"}}`)
	if reviewRec.Code != http.StatusOK {
		t.Fatalf("复盘 status = %d, want 200（body=%s）", reviewRec.Code, reviewRec.Body.String())
	}
	closeRec := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", order.ID),
		`{"to_status":"closed","resolution":"已更换光模块","note":"关单"}`)
	if closeRec.Code != http.StatusConflict {
		t.Fatalf("关单 status = %d, want 409（body=%s）", closeRec.Code, closeRec.Body.String())
	}
	closeEnv := decodeEnvelope(t, closeRec)
	if closeEnv.Code != "mechops.label_required" {
		t.Fatalf("code = %q, want mechops.label_required（症状单必须被打上三问才能关：这是 incident_id = 症状 id 的直接结果）",
			closeEnv.Code)
	}

	// ④ 给**症状**（incident 7001）打三问 → 关单成功。
	if rec := s.do(t, http.MethodPost, "/v1/mechops/alerts/7001/label",
		`{"is_true":"true","root_cause_confirmed":"confirmed","rework":"no","note":"光模块失效"}`); rec.Code != http.StatusOK {
		t.Fatalf("给症状打标注 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if rec := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/orders/%d/events", order.ID),
		`{"to_status":"closed","resolution":"已更换光模块","note":"关单"}`); rec.Code != http.StatusOK {
		t.Fatalf("标注后关单 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestSymptomOrderRejectsResolvedSymptom(t *testing.T) {
	s := newOrderRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/symptoms/7002/orders", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	// resolved 不是判重：错误码必须是 mechops.conflict，否则前端会弹"已有单"的
	// 对话框，而真实原因是"它已经好了"。
	if env.Code != "mechops.conflict" {
		t.Fatalf("code = %q, want mechops.conflict", env.Code)
	}
	if len(env.Details) != 0 {
		t.Fatalf("状态拒绝不该带 details：%s", env.Details)
	}
}

func TestSymptomOrderNotFound(t *testing.T) {
	s := newOrderRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/symptoms/888888/orders", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404（body=%s）", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env.Code != "mechops.not_found" {
		t.Fatalf("code = %q, want mechops.not_found", env.Code)
	}
}

// 权限：转单用 mechops:orders:write（F 有；viewer 没有）→ viewer 403。
func TestSymptomOrderRequiresOrdersWrite(t *testing.T) {
	s := newOrderRouteServer(t, "viewer")
	rec := s.do(t, http.MethodPost, "/v1/mechops/symptoms/7001/orders", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.orders.orders) != 0 {
		t.Fatal("403 的请求不该建单")
	}
}

// 路由挂载：POST /symptoms/{id}/orders 与 GET /symptoms/shadow 不冲突。
func TestSymptomOrderRouteIsMounted(t *testing.T) {
	s := newOrderRouteServer(t, "admin")
	var found bool
	for _, line := range walkAll(s.router) {
		if line == "POST /v1/mechops/symptoms/{id}/orders" {
			found = true
		}
	}
	if !found {
		t.Fatal("POST /v1/mechops/symptoms/{id}/orders 没有挂到 Register（PC 组）")
	}
	// 静态段仍然挂着（chi 按整段匹配，{id} 不会抢走 shadow）。
	//
	// 这里只查路由表、**不发请求**：本用例的 SymptomRepo 替身只实现了
	// GetSymptomForOrder，真去打 /symptoms/shadow 会在嵌入的 nil 接口上 panic
	// —— 那是"路由存在"与"接口实现齐全"两件事的混淆，前者才是本断言的对象。
	var shadowMounted bool
	for _, line := range walkAll(s.router) {
		if line == "GET /v1/mechops/symptoms/shadow" {
			shadowMounted = true
		}
	}
	if !shadowMounted {
		t.Fatal("GET /symptoms/shadow 没挂上（{id}/orders 抢走了静态段路由）")
	}
}
