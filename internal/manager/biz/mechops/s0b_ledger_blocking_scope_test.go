package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-08「存在未关闭整改单时不得提交」的**判定范围**与**关闭口径**。
//
// 为什么工程师的测试没覆盖：
//   - TestLedgerSubmitBlockedByOpenRemediationOrder 只走了「本单自己开的单 →
//     改成 closed → 放行」这一条路径。它没有回答两个决定生产可用性的问题：
//     ① 判定是查**本抽检单关联的**整改单，还是全库任意未关闭单？（后者在有
//        历史遗留单时会永久阻塞所有抽检单）
//     ② 「未关闭」用的是哪些状态？工单状态机有 7 态
//        （pending/assigned/processing/resolved/closed/cancelled/escalated），
//        只把 closed 算关闭的话，一个已经修复但还没归档的 resolved 单会把
//        整张抽检单钉死。
//   - 也没有用例覆盖 Orders 未接线时的行为：ledger_uc.go 里 Orders==nil 直接
//     返回「没有未关闭单」，等于这条完整性规则静默消失。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// s0bJudgedCheck creates one check with a single candidate and returns the
// service plus the check/item ids, leaving the judgement to the caller.
func s0bJudgedCheck(t *testing.T) (*ledgerService, uint64, uint64) {
	t.Helper()
	h := newLedgerService(t)
	h.addCandidate("dom-a", "camera", "SEC-1")
	detail, err := h.svc.CreateLedgerCheck(context.Background(), superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q2", RandomSeed: 4711, CheckCode: "LC-BLOCK",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return h, detail.Check.ID, detail.Items[0].ID
}

// TestRemediationBlockIsScopedToThisCheck is the answer to question ①: an open
// remediation order that does not belong to this check must not block it.
// A global "any open order anywhere" query would make a single stale order from
// last year freeze every quarterly round.
func TestRemediationBlockIsScopedToThisCheck(t *testing.T) {
	h, checkID, _ := s0bJudgedCheck(t)
	ctx := context.Background()
	// An unrelated open order exists in the system, attached to nothing.
	h.orders.CreateOrder(ctx, &mechops.WorkOrder{
		OrderNo: "WO-UNRELATED", Status: mechops.OrderPending, Dom: "dom-a",
	}, nil)
	if len(h.orders.orders) != 1 {
		t.Fatalf("fixture: orders = %d, want 1", len(h.orders.orders))
	}
	out, err := h.svc.SubmitLedgerCheck(ctx, superScope(), checkID)
	if err != nil {
		t.Fatalf("未关联的未关闭工单不该阻塞提交，got err = %v", err)
	}
	if out.Check.State != mechops.LedgerCheckSubmitted {
		t.Fatalf("state = %q, want submitted", out.Check.State)
	}
}

// TestRemediationBlockCoversEveryOpenStatus is the answer to question ②, written
// as a table over the whole 7-state machine so a future status added to
// mechops.AllOrderStatuses() shows up here as an explicit decision.
//
// Current rule (isClosedOrderStatus): closed 与 cancelled 算关闭，其余五态都
// 阻塞。resolved 阻塞是本用例钉住的**有意选择**——工单「已修复」但未归档，
// 表示整改结果还没被确认，此时关账等于把未闭环的错计入准确率。
func TestRemediationBlockCoversEveryOpenStatus(t *testing.T) {
	cases := []struct {
		status  string
		blocked bool
	}{
		{mechops.OrderPending, true},
		{mechops.OrderAssigned, true},
		{mechops.OrderProcessing, true},
		{mechops.OrderResolved, true},
		{mechops.OrderEscalated, true},
		{mechops.OrderClosed, false},
		{mechops.OrderCancelled, false},
	}
	covered := map[string]bool{}
	for _, c := range cases {
		covered[c.status] = true
	}
	// The table must cover the whole state machine, not a hand-picked subset.
	for _, s := range mechops.AllOrderStatuses() {
		if !covered[s] {
			t.Errorf("工单状态 %q 没有出现在关闭口径表里；新增状态必须显式决定它是否阻塞提交", s)
		}
	}

	for _, c := range cases {
		t.Run(c.status, func(t *testing.T) {
			h, checkID, itemID := s0bJudgedCheck(t)
			ctx := context.Background()
			item, err := h.svc.UpdateLedgerItem(ctx, superScope(), checkID, itemID,
				&UpdateLedgerItemInput{
					Result: mechops.LedgerItemWrong, ErrorType: mechops.LedgerErrorMissing,
					CreateOrder: true,
				})
			if err != nil {
				t.Fatalf("judge + open order: %v", err)
			}
			order, err := h.orders.GetOrder(ctx, *item.OrderID)
			if err != nil {
				t.Fatalf("load order: %v", err)
			}
			order.Status = c.status

			_, err = h.svc.SubmitLedgerCheck(ctx, superScope(), checkID)
			if c.blocked {
				if !errors.Is(err, errs.ErrConflict) {
					t.Fatalf("工单状态 %q 时提交 err = %v, want conflict(409)", c.status, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("工单状态 %q 时提交应放行，err = %v", c.status, err)
			}
		})
	}
}

// TestRemediationBlockNamesTheOffendingOrders pins the operator-facing detail:
// the 409 must list which orders are open, otherwise the caller has to guess
// among 300 items.
func TestRemediationBlockNamesTheOffendingOrders(t *testing.T) {
	h, checkID, itemID := s0bJudgedCheck(t)
	ctx := context.Background()
	item, err := h.svc.UpdateLedgerItem(ctx, superScope(), checkID, itemID,
		&UpdateLedgerItemInput{
			Result: mechops.LedgerItemWrong, ErrorType: mechops.LedgerErrorFieldWrong,
			CreateOrder: true, RemediationTitle: "字段不符",
		})
	if err != nil {
		t.Fatalf("judge + open order: %v", err)
	}
	order, err := h.orders.GetOrder(ctx, *item.OrderID)
	if err != nil {
		t.Fatalf("load order: %v", err)
	}
	_, err = h.svc.SubmitLedgerCheck(ctx, superScope(), checkID)
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict", err)
	}
	if !contains(err.Error(), order.OrderNo) {
		t.Fatalf("409 文案没有点出未关闭的工单号 %q：%v", order.OrderNo, err)
	}
}

// TestRemediationBlockSkipsWhenOrdersAreNotWired documents the fail-open: with
// Orders unwired the rule silently disappears and the check submits with an open
// remediation. Production always wires Orders, so this is recorded as a
// layering observation rather than a defect — but it means the rule cannot be
// relied on in a partially-wired deployment (e.g. a future read-only binary).
func TestRemediationBlockSkipsWhenOrdersAreNotWired(t *testing.T) {
	h, checkID, itemID := s0bJudgedCheck(t)
	ctx := context.Background()
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), checkID, itemID,
		&UpdateLedgerItemInput{
			Result: mechops.LedgerItemWrong, ErrorType: mechops.LedgerErrorMissing,
			CreateOrder: true,
		}); err != nil {
		t.Fatalf("judge + open order: %v", err)
	}
	h.svc.dep.Orders = nil
	out, err := h.svc.SubmitLedgerCheck(ctx, superScope(), checkID)
	if err != nil {
		t.Fatalf("Orders 未接线时提交 err = %v；当前实现是 fail-open（直接放行）", err)
	}
	if out.Check.State != mechops.LedgerCheckSubmitted {
		t.Fatalf("state = %q, want submitted（fail-open 现状）", out.Check.State)
	}
}

// TestRemediationOrderCarriesSourceProvenance keeps the remediation order
// distinguishable from an alert-driven one: no incident, and props marks the
// ledger check it came from. Without it the order list cannot tell an
// inspection finding from a live fault.
func TestRemediationOrderCarriesSourceProvenance(t *testing.T) {
	h, checkID, itemID := s0bJudgedCheck(t)
	ctx := context.Background()
	item, err := h.svc.UpdateLedgerItem(ctx, superScope(), checkID, itemID,
		&UpdateLedgerItemInput{
			Result: mechops.LedgerItemWrong, ErrorType: mechops.LedgerErrorMissing,
			CreateOrder: true,
		})
	if err != nil {
		t.Fatalf("judge + open order: %v", err)
	}
	order, err := h.orders.GetOrder(ctx, *item.OrderID)
	if err != nil {
		t.Fatalf("load order: %v", err)
	}
	if order.IncidentID != nil {
		t.Fatal("台账整改单挂了 incident_id：整改不是从告警来的")
	}
	for _, want := range []string{"ledger_check", checkID2Code(t, h, checkID)} {
		if !contains(order.PropsJSON, want) {
			t.Fatalf("props_json 缺少 %q：%s", want, order.PropsJSON)
		}
	}
	if order.Dom != "dom-a" || order.SectionCode == "" {
		t.Fatalf("整改单缺少所属域/路段：dom=%q section=%q", order.Dom, order.SectionCode)
	}
	if order.Status != mechops.OrderPending {
		t.Fatalf("新整改单状态 = %q, want pending", order.Status)
	}
}

func checkID2Code(t *testing.T, h *ledgerService, id uint64) string {
	t.Helper()
	c, err := h.svc.dep.Ledger.GetCheck(context.Background(), id)
	if err != nil {
		t.Fatalf("load check: %v", err)
	}
	return c.CheckCode
}

// contains is a tiny substring helper so the assertions above read as prose.
func contains(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
