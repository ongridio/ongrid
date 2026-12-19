package auditctx

// ---------------------------------------------------------------------------
// T-51 独立验证（QA）：P0-6.1「一次 403 恰好一条留痕」的结构前提
//
// 这条契约在两个入口上实现（routes.go 的 h.denied 与 writeErr），两者写的是
// **同一个请求级单槽**，中间件在请求末尾 Emit 一次。所以"同一请求内多处拒绝
// 只留一条"不是靠纪律，而是靠槽的形状：后写覆盖先写，永远只有一份。
//
// 既有 context_test.go 只测了"请求间不串"，没测"请求内覆盖"。少了这一条，
// 有人把槽改成"追加列表"时全部用例照样绿 —— 而那时一次 403 会写两行。
// ---------------------------------------------------------------------------

import (
	"net/http/httptest"
	"testing"
)

// TestSingleSlotKeepsOnlyTheLastEvent 断言请求内多次写入只保留最后一份。
func TestSingleSlotKeepsOnlyTheLastEvent(t *testing.T) {
	req := httptest.NewRequest("POST", "/test", nil).WithContext(WithSlot(t.Context()))

	// 模拟"同一个请求里先被键级拒、再被行级拒"这种形状（真实链路里两者互斥，
	// 但槽必须对任何顺序都只留一份）。
	SetAuditEvent(req, Event{Action: "mechops:orders:list", Status: StatusDenied, DenyCode: "no_key"})
	SetAuditEvent(req, Event{Action: "mechops:orders:list", Status: StatusDenied, DenyCode: "out_of_assignee"})

	ev, ok := GetAuditEvent(req.Context())
	if !ok {
		t.Fatal("槽里没有事件")
	}
	if ev.DenyCode != "out_of_assignee" {
		t.Fatalf("deny_code = %q, want 后写的那一份（单槽=覆盖，不是追加）", ev.DenyCode)
	}

	// 反向：一次都没写时必须是"未记录"，否则中间件会给每个请求都发一行。
	bare := httptest.NewRequest("GET", "/test", nil).WithContext(WithSlot(t.Context()))
	if _, recorded := GetAuditEvent(bare.Context()); recorded {
		t.Fatal("没有 SetAuditEvent 的请求被判成了「有事件」：中间件会为每个请求写一行")
	}
}
