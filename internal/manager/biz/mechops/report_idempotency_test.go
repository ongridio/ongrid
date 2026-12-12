package mechops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func notFoundOrder() error { return fmt.Errorf("%w: order", errs.ErrNotFound) }

func conflictErr(msg string) error { return fmt.Errorf("%w: %s", errs.ErrConflict, msg) }

// T-27：同一 client_op_id 只建一张单；命中已关闭的单转补充记录。
//
// 这两个行为在真机上极难复现（要真的断网、真的几天后补传），只能靠单测钉住。
// fake 的约束照着真实实现写：CreateOrder 会像唯一索引那样拒绝重复键。

type idemOrderFake struct {
	OrderRepo
	byOpID   map[string]*mechops.WorkOrder
	orders   []*mechops.WorkOrder
	events   []*mechops.WorkOrderEvent
	created  int
	nextID   uint64
	cloneErr error
}

func newIdemOrderFake() *idemOrderFake {
	return &idemOrderFake{byOpID: map[string]*mechops.WorkOrder{}, nextID: 100}
}

func (f *idemOrderFake) GetOrderByClientOpID(_ context.Context, opID string) (*mechops.WorkOrder, error) {
	if o, ok := f.byOpID[opID]; ok {
		return o, nil
	}
	return nil, notFoundOrder()
}

func (f *idemOrderFake) CreateOrder(_ context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	if o.ClientOpID != nil {
		if _, exists := f.byOpID[*o.ClientOpID]; exists {
			// 唯一索引 uk_order_client_op 的真实行为。
			return conflictErr("duplicate client_op_id")
		}
	}
	f.created++
	o.ID = f.nextID
	f.nextID++
	if o.ClientOpID != nil {
		f.byOpID[*o.ClientOpID] = o
	}
	f.orders = append(f.orders, o)
	if ev != nil {
		ev.OrderID = o.ID
		f.events = append(f.events, ev)
	}
	return nil
}

func (f *idemOrderFake) ListOrders(_ context.Context, _ ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	return nil, 0, nil
}

func (f *idemOrderFake) AppendOrderEvent(_ context.Context, ev *mechops.WorkOrderEvent) error {
	f.events = append(f.events, ev)
	return nil
}

func idemFieldScope() Scope {
	return Scope{UserID: 42, UserName: "张三", Role: RoleField}
}

func newReportService(orders *idemOrderFake, res *mechops.Resource) *Service {
	s := New(Options{
		Config:    Config{Enabled: true},
		Resources: &qualityResourceFake{rows: []*mechops.Resource{res}},
		Orders:    orders,
		Status:    &qualityStatusFake{},
	})
	return s
}

func TestReportFaultFromFieldIsIdempotent(t *testing.T) {
	res := &mechops.Resource{
		ID: 7, ResourceCode: "HF-RSU-001", Name: "合福 K12 RSU",
		ResourceType: "gantry_device", Subtype: "rsu", Dom: "dom-a", SectionCode: "G3",
	}
	orders := newIdemOrderFake()
	s := newReportService(orders, res)

	in := FieldReportInput{
		ResourceCode: "HF-RSU-001", FaultType: "rsu_link",
		Description: "链路中断", ClientOpID: "op-123",
	}
	first, err := s.ReportFaultFromField(context.Background(), idemFieldScope(), in)
	if err != nil {
		t.Fatalf("first report: %v", err)
	}
	if orders.created != 1 {
		t.Fatalf("created = %d, want 1", orders.created)
	}
	if first.Order.ClientOpID == nil || *first.Order.ClientOpID != "op-123" {
		t.Fatalf("client_op_id not persisted: %+v", first.Order.ClientOpID)
	}

	// 补传重放：同一键再来一次，不能建第二张单。
	second, err := s.ReportFaultFromField(context.Background(), idemFieldScope(), in)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if orders.created != 1 {
		t.Fatalf("replay created another order: created = %d", orders.created)
	}
	if second.Order.OrderNo != first.Order.OrderNo {
		t.Fatalf("replay returned a different order: %q vs %q", second.Order.OrderNo, first.Order.OrderNo)
	}
}

func TestReportFaultReplayOnClosedOrderAppendsNote(t *testing.T) {
	res := &mechops.Resource{
		ID: 7, ResourceCode: "HF-RSU-001", Name: "合福 K12 RSU",
		ResourceType: "gantry_device", Subtype: "rsu", Dom: "dom-a",
	}
	orders := newIdemOrderFake()
	closed := &mechops.WorkOrder{
		ID: 55, OrderNo: "MO-EXIST", Status: mechops.OrderClosed,
		PrimaryResourceID: 7, ClientOpID: ptrStr("op-closed"),
	}
	orders.byOpID["op-closed"] = closed
	s := newReportService(orders, res)

	out, err := s.ReportFaultFromField(context.Background(), idemFieldScope(), FieldReportInput{
		ResourceCode: "HF-RSU-001", FaultType: "rsu_link",
		Description: "补一句：雨停后又好了", ClientOpID: "op-closed",
	})
	if err != nil {
		t.Fatalf("replay on closed: %v", err)
	}
	if out.Order.ID != 55 {
		t.Fatalf("returned order = %d, want the closed one", out.Order.ID)
	}
	if orders.created != 0 {
		t.Fatal("closed-order replay must not create a new order")
	}
	if len(orders.events) != 1 {
		t.Fatalf("events = %d, want one supplement note", len(orders.events))
	}
	ev := orders.events[0]
	if ev.EventType != mechops.WOEventNote {
		t.Fatalf("event type = %q, want note", ev.EventType)
	}
	if ev.FromStatus != mechops.OrderClosed || ev.ToStatus != mechops.OrderClosed {
		t.Fatalf("note must not move status: %q -> %q", ev.FromStatus, ev.ToStatus)
	}
	if !strings.Contains(ev.Note, "离线补传") {
		t.Fatalf("note = %q, want it to say this came from an offline replay", ev.Note)
	}
	if !strings.Contains(ev.Note, "雨停后又好了") {
		t.Fatalf("note must carry the field text, got %q", ev.Note)
	}
}


func ptrStr(v string) *string { return &v }

var _ = errors.Is
