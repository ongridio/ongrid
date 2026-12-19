package mechops

// ---------------------------------------------------------------------------
// T-26 现场报修
//
// 两条验收：30 秒能报完（参数少、默认值齐）、同组设备 24h 内已有在途单要提示。
// 另外三条是这个用例的"笼子"：非 F 拒绝、不可见设备拒绝、什么都没说拒绝 ——
// 它是 S-13（不允许无告警的孤儿工单）的受控例外，必须能被关住。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const fieldUserID uint64 = 42

// fieldReportFixture 造一台"我扫过"（因此可见）的摄像机和一套空仓储。
func fieldReportFixture(t *testing.T) (*Service, *fakeResourceRepo, *fakeOrderRepo, *mechops.Resource) {
	t.Helper()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{
		ResourceCode: "CAM-K12", Name: "K12 车道摄像机", ResourceType: "camera",
		Dom: "dom-a", SectionCode: "G3", SiteCode: "HF-K12",
	}, mechops.LifecycleInService)
	// 可见性来自"我扫过"（T-56 的读谓词），fake 只实现了这一半。
	res.byID[cam.ID].LastScannedBy = FieldUserID(fieldScope(fieldUserID))

	orders := newFakeOrderRepo()
	svc := New(Options{Resources: res, FA: newFakeFaRepo(), Orders: orders})
	return svc, res, orders, cam
}

func TestReportFaultFromFieldCreatesOrder(t *testing.T) {
	svc, _, orders, cam := fieldReportFixture(t)

	out, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-K12",
		FaultType:    "camera",
		Description:  "画面全黑，重启无效",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if out.Order == nil || out.Order.ID == 0 {
		t.Fatalf("没有建出工单: %+v", out.Order)
	}
	if out.Order.OrderNo == "" || out.Order.OrderNo[:2] != "MO" {
		t.Fatalf("order_no = %q, want MO 前缀", out.Order.OrderNo)
	}
	if out.Order.PrimaryResourceID != cam.ID {
		t.Fatalf("primary_resource_id = %d, want %d", out.Order.PrimaryResourceID, cam.ID)
	}
	// 现场默认 P3：设备坏了但服务还在跑，定级交给调度。
	if out.Order.LevelCode != mechops.LevelP3 {
		t.Fatalf("level = %q, want P3", out.Order.LevelCode)
	}
	// 报修人就是当前现场人员 —— 否则这条单没人认领。
	if out.Order.AssigneeID == nil || *out.Order.AssigneeID != fieldUserID {
		t.Fatalf("assignee = %v, want %d", out.Order.AssigneeID, fieldUserID)
	}
	// 域与路段从设备带出来，不能让前端传（现场没有判断依据）。
	if out.Order.Dom != "dom-a" || out.Order.SectionCode != "G3" {
		t.Fatalf("dom/section = %q/%q, want dom-a/G3", out.Order.Dom, out.Order.SectionCode)
	}
	if _, ok := orders.orders[out.Order.ID]; !ok {
		t.Fatalf("工单没有落库")
	}

	// props 里的 source/fault_type 是这个例外的"出口"：没有它，现场报修和
	// 告警工单在数据上分不开，漏报率就算不出来。
	var props map[string]any
	if err := json.Unmarshal([]byte(out.Order.PropsJSON), &props); err != nil {
		t.Fatalf("props 不是合法 JSON: %v", err)
	}
	if props["source"] != "field_report" {
		t.Fatalf("props.source = %v, want field_report", props["source"])
	}
	if props["fault_type"] != "camera" {
		t.Fatalf("props.fault_type = %v, want camera", props["fault_type"])
	}
	if props["description"] != "画面全黑，重启无效" {
		t.Fatalf("props.description = %v", props["description"])
	}
}

// 同组设备 24h 内的在途单要提示 —— 现场最常见的重复劳动是"两个人报同一台"。
func TestReportFaultFromFieldSurfacesExistingOrders(t *testing.T) {
	ctx := context.Background()
	svc, res, orders, cam := fieldReportFixture(t)
	// 同一台设备上已经有一条 2 小时前开的单。
	existing := &mechops.WorkOrder{
		OrderNo: "MO-EXIST", Title: "先前的报修", PrimaryResourceID: cam.ID,
		LevelCode: mechops.LevelP3, Status: mechops.OrderProcessing, Dom: "dom-a",
		CreatedAt: time.Now().UTC().Add(-2 * time.Hour),
	}
	if err := orders.CreateOrder(ctx, existing, &mechops.WorkOrderEvent{}); err != nil {
		t.Fatalf("seed order: %v", err)
	}

	out, err := svc.ReportFaultFromField(ctx, fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-K12", FaultType: "camera",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if len(out.ExistingOrders) != 1 || out.ExistingOrders[0].OrderNo != "MO-EXIST" {
		t.Fatalf("existing = %+v, want 一条 MO-EXIST", out.ExistingOrders)
	}
	_ = res
}

// 24 小时之外的单不提示：那是历史，不是"正在处理中"。
func TestReportFaultFromFieldIgnoresOldOrders(t *testing.T) {
	ctx := context.Background()
	svc, _, orders, cam := fieldReportFixture(t)
	old := &mechops.WorkOrder{
		OrderNo: "MO-OLD", Title: "上周的单", PrimaryResourceID: cam.ID,
		LevelCode: mechops.LevelP3, Status: mechops.OrderProcessing, Dom: "dom-a",
		CreatedAt: time.Now().UTC().Add(-72 * time.Hour),
	}
	if err := orders.CreateOrder(ctx, old, &mechops.WorkOrderEvent{}); err != nil {
		t.Fatalf("seed order: %v", err)
	}

	out, err := svc.ReportFaultFromField(ctx, fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-K12", FaultType: "camera",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if len(out.ExistingOrders) != 0 {
		t.Fatalf("existing = %+v, want 空（超出 24h）", out.ExistingOrders)
	}
}

// 已关闭的单不算在途。
func TestReportFaultFromFieldIgnoresClosedOrders(t *testing.T) {
	ctx := context.Background()
	svc, _, orders, cam := fieldReportFixture(t)
	closed := &mechops.WorkOrder{
		OrderNo: "MO-CLOSED", Title: "已归档", PrimaryResourceID: cam.ID,
		LevelCode: mechops.LevelP3, Status: mechops.OrderClosed, Dom: "dom-a",
		CreatedAt: time.Now().UTC().Add(-time.Hour),
	}
	if err := orders.CreateOrder(ctx, closed, &mechops.WorkOrderEvent{}); err != nil {
		t.Fatalf("seed order: %v", err)
	}

	out, err := svc.ReportFaultFromField(ctx, fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-K12", FaultType: "camera",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if len(out.ExistingOrders) != 0 {
		t.Fatalf("existing = %+v, want 空（已关闭）", out.ExistingOrders)
	}
}

func TestReportFaultFromFieldRejectsNonFieldScope(t *testing.T) {
	svc, _, _, _ := fieldReportFixture(t)
	_, err := svc.ReportFaultFromField(context.Background(), Scope{UserID: 9, Role: RoleOperator}, FieldReportInput{
		ResourceCode: "CAM-K12", FaultType: "camera",
	})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("err = %v, want forbidden（非 F 不能建现场工单）", err)
	}
}

func TestReportFaultFromFieldRejectsInvisibleDevice(t *testing.T) {
	svc, res, _, _ := fieldReportFixture(t)
	other := res.add(&mechops.Resource{ResourceCode: "CAM-OTHER", ResourceType: "camera", Dom: "dom-b"}, mechops.LifecycleInService)
	_ = other

	_, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-OTHER", FaultType: "camera",
	})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict（不可见设备与设备卡同一个 403 口径）", err)
	}
	// 台账里没有的编码同样拒绝。
	if _, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-NOPE", FaultType: "camera",
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict", err)
	}
}

// 什么都没说就报修：这种单派不下去（"有个东西坏了"）。
func TestReportFaultFromFieldRequiresSomeDescription(t *testing.T) {
	svc, _, _, _ := fieldReportFixture(t)
	_, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-K12",
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid", err)
	}
}

// 未知故障类型落 other 而不是拒绝：现场优先于分类准确。
func TestNormalizeFieldFaultType(t *testing.T) {
	cases := map[string]string{
		"camera":          "camera",
		" CAMERA ":        "camera",
		"rsu_link":        "rsu_link",
		"something-weird": "other",
		"":                "",
	}
	for raw, want := range cases {
		if got := NormalizeFieldFaultType(raw); got != want {
			t.Fatalf("NormalizeFieldFaultType(%q) = %q, want %q", raw, got, want)
		}
	}
}
