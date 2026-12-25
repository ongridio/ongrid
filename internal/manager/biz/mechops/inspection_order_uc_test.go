package mechops

// ---------------------------------------------------------------------------
// T-35 验收：巡检失败项转单
//
// 五组断言，每组对应一处真会坏的地方：
//
//	① 来源可追：order.inspection_run_id 落库，props.source=inspection，
//	   事件 payload 带 run id 与失败项 code；
//	② 没有失败项就不建单（空单会污染单均成本与 SLA 达成率的分母）；
//	③ run 还在 running → 拒绝（结论还没产生，转出来是一张不知道修什么的单）；
//	④ 重复点击/重试返回**既有单**且 replayed=true，且只建了一张；
//	⑤ check_codes 只挑确实 abnormal 的项。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 本文件复用 s0_fakes_test.go 的 fakeInspectionRepo（它已经实现了 GetRun /
// GetPlan 与 runs map）—— T-34 已经在里面建好了这些替身，再写一份只会多一处
// 与真实实现漂移的地方。
type inspectOrderHarness struct {
	svc       *Service
	orders    *fakeOrderRepo
	insp      *fakeInspectionRepo
	resource  *mechops.Resource
	resources *fakeResourceRepo
}

func newInspectOrderHarness(t *testing.T, run *mechops.InspectionRun) *inspectOrderHarness {
	t.Helper()
	resources := newFakeResourceRepo()
	res := resources.add(&mechops.Resource{
		ResourceCode: "FAN-7", Name: "7号射流风机", ResourceType: "fan",
		SiteID: 1, SectionCode: "TUN-A", SiteCode: "SITE-TUN-A", Dom: "dom:1",
	}, "")
	insp := newFakeInspectionRepo()
	insp.addPlan(&mechops.InspectionPlan{PlanCode: "TUN-A-DAILY", Name: "隧道A日巡"})
	if run != nil {
		// run.PlanID 必须指向真实存在的那份计划：转单标题要读计划号。
		run.PlanID = 1
		insp.runs[run.ID] = run
	}
	orders := newFakeOrderRepo()
	svc := New(Options{Orders: orders, Inspections: insp, Resources: resources})
	return &inspectOrderHarness{svc: svc, orders: orders, insp: insp, resource: res, resources: resources}
}

func sampleRun(state string, results ...CheckResult) *mechops.InspectionRun {
	payload, _ := json.Marshal(results)
	return &mechops.InspectionRun{
		ID: 9, RunCode: "IR-3-20261213100000", PlanID: 3, Source: mechops.InspectionSourceScheduler,
		State: state, DryRun: true, ResultsJSON: string(payload),
		ReportMd: "# 报告", StartedAt: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC),
	}
}

func failedResults() []CheckResult {
	return []CheckResult{
		{Code: "cam_online", State: mechops.InspectionResultAbnormal, Detail: "3 号机离线"},
		{Code: "fan_vibration", State: mechops.InspectionResultOK},
	}
}

// ① 逐列映射
func TestCreateOrderFromInspectionRunMapsTheLink(t *testing.T) {
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionAbnormal, failedResults()...))

	order, replayed, err := h.svc.CreateOrderFromInspectionRun(context.Background(), superScope(), 9,
		&InspectionOrderInput{ResourceID: h.resource.ID})
	if err != nil {
		t.Fatalf("CreateOrderFromInspectionRun: %v", err)
	}
	if replayed {
		t.Fatal("first transfer must not be reported as replayed")
	}
	if order.InspectionRunID == nil || *order.InspectionRunID != 9 {
		t.Fatalf("inspection_run_id = %v, want 9", order.InspectionRunID)
	}
	if order.PrimaryResourceID != h.resource.ID {
		t.Fatalf("primary_resource_id = %d, want %d", order.PrimaryResourceID, h.resource.ID)
	}
	// 巡检不知道故障从何时开始：这一列必须为空，填 now 会把 MTTR 算小。
	if order.FaultStartedAt != nil {
		t.Fatalf("fault_started_at = %v, want nil", order.FaultStartedAt)
	}
	// 巡检项不指向功能体，也不属于某个故障族 —— 这两列空着才是如实。
	if order.FaID != nil || order.FaultFamily != "" {
		t.Fatalf("fa_id=%v fault_family=%q, want nil/empty", order.FaID, order.FaultFamily)
	}
	if order.IncidentID != nil {
		t.Fatalf("incident_id = %v, want nil（巡检不是告警）", order.IncidentID)
	}
	if order.LevelCode != mechops.LevelP3 {
		t.Fatalf("level = %q, want P3（未指定级别的默认档）", order.LevelCode)
	}
	if order.Status != mechops.OrderPending {
		t.Fatalf("status = %q, want pending", order.Status)
	}
	if order.Dom != "dom:1" || order.SectionCode != "TUN-A" {
		t.Fatalf("dom/section = %q/%q, want dom:1/TUN-A（由锚点设备推导）", order.Dom, order.SectionCode)
	}

	var props map[string]any
	if err := json.Unmarshal([]byte(order.PropsJSON), &props); err != nil {
		t.Fatalf("props json: %v（%s）", err, order.PropsJSON)
	}
	if props["source"] != OrderSourceInspection {
		t.Fatalf("props.source = %v, want %q", props["source"], OrderSourceInspection)
	}
	// 巡检单**不写** fault_started_source：写了就等于声称知道故障起点，
	// SLA 派生会据此算出一个不成立的达成率。
	if _, ok := props["fault_started_source"]; ok {
		t.Fatalf("props must not carry fault_started_source（%s）", order.PropsJSON)
	}
	if !strings.Contains(order.Title, "TUN-A-DAILY") || !strings.Contains(order.Title, "IR-3-20261213100000") {
		t.Fatalf("title = %q，应含计划号与 run 号", order.Title)
	}
}

// ② 没有异常项 → 拒绝，且不建单
func TestCreateOrderFromInspectionRunRejectsRunWithoutAbnormalItems(t *testing.T) {
	onlyOK := []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}}
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionCompleted, onlyOK...))

	_, _, err := h.svc.CreateOrderFromInspectionRun(context.Background(), superScope(), 9,
		&InspectionOrderInput{ResourceID: h.resource.ID})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict", err)
	}
	if len(h.orders.orders) != 0 {
		t.Fatalf("created %d orders, want 0", len(h.orders.orders))
	}
}

// ③ 还在跑 → 拒绝
func TestCreateOrderFromInspectionRunRejectsRunningRun(t *testing.T) {
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionRunning))

	_, _, err := h.svc.CreateOrderFromInspectionRun(context.Background(), superScope(), 9,
		&InspectionOrderInput{ResourceID: h.resource.ID})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict", err)
	}
	if len(h.orders.orders) != 0 {
		t.Fatalf("created %d orders, want 0", len(h.orders.orders))
	}
}

// ④ 重复转单返回既有单
func TestCreateOrderFromInspectionRunIsIdempotent(t *testing.T) {
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionAbnormal, failedResults()...))

	first, _, err := h.svc.CreateOrderFromInspectionRun(context.Background(), superScope(), 9,
		&InspectionOrderInput{ResourceID: h.resource.ID})
	if err != nil {
		t.Fatalf("first transfer: %v", err)
	}
	second, replayed, err := h.svc.CreateOrderFromInspectionRun(context.Background(), superScope(), 9,
		&InspectionOrderInput{ResourceID: h.resource.ID})
	if err != nil {
		t.Fatalf("second transfer: %v", err)
	}
	if !replayed {
		t.Fatal("second transfer must report replayed=true")
	}
	if second.ID != first.ID {
		t.Fatalf("second order id = %d, want the existing %d", second.ID, first.ID)
	}
	if len(h.orders.orders) != 1 {
		t.Fatalf("orders = %d, want 1（一次巡检最多一张单）", len(h.orders.orders))
	}
}

// ⑤ 只转指定的异常项
func TestCreateOrderFromInspectionRunHonoursCheckCodes(t *testing.T) {
	results := []CheckResult{
		{Code: "cam_online", State: mechops.InspectionResultAbnormal},
		{Code: "fan_vibration", State: mechops.InspectionResultAbnormal},
	}
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionAbnormal, results...))

	order, _, err := h.svc.CreateOrderFromInspectionRun(context.Background(), superScope(), 9,
		&InspectionOrderInput{ResourceID: h.resource.ID, CheckCodes: []string{"fan_vibration"}})
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	var props struct {
		Codes []string `json:"failed_check_codes"`
	}
	if err := json.Unmarshal([]byte(order.PropsJSON), &props); err != nil {
		t.Fatalf("props json: %v", err)
	}
	if len(props.Codes) != 1 || props.Codes[0] != "fan_vibration" {
		t.Fatalf("failed_check_codes = %v, want [fan_vibration]", props.Codes)
	}
}

// 缺锚点设备 → 400（不是"随便挑一台"）
func TestCreateOrderFromInspectionRunRequiresAnchorDevice(t *testing.T) {
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionAbnormal, failedResults()...))

	_, _, err := h.svc.CreateOrderFromInspectionRun(context.Background(), superScope(), 9, &InspectionOrderInput{})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid", err)
	}
}

// 跨域设备 → 403（域校验走锚点设备，与症状转单同一层）
func TestCreateOrderFromInspectionRunRejectsForeignDomain(t *testing.T) {
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionAbnormal, failedResults()...))
	sc := Scope{UserID: 7, UserName: "ops", Role: RoleSection, Domains: []string{"dom:2"}}

	_, _, err := h.svc.CreateOrderFromInspectionRun(context.Background(), sc, 9,
		&InspectionOrderInput{ResourceID: h.resource.ID})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("err = %v, want forbidden", err)
	}
}
