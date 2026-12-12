package mechops

// ---------------------------------------------------------------------------
// T-29 T03 验收：症状转单（逐列映射 / resolved 拒绝 / 判重约束 / 证据上限）
//
// 五个断言组：
//
//	① 逐列映射（设计 §5.3 的表）：incident_id = **症状 id**（T-21 的标注门禁
//	   靠它自动生效）、fa_id / fault_family / fault_started_at 全部继承症状、
//	   resource_ids_json = 证据设备集合且锚点置首、props.source=symptom；
//	② status = resolved 的症状 → 409（Q-4 裁定：等它 reopen）；
//	③ 判重约束照旧：同 FA 同族已有在途单 → 409；force + 理由 → 建第二张并留痕；
//	④ 证据设备上限 200（响应体考虑），evidence_count 仍是**总条数**；
//	⑤ 数据缺口（没有 fa / 没有族 / 没有锚点）→ 409，而不是"绕过判重硬建一张"。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// fakeSymptomOrderRepo 只实现 GetSymptomForOrder（其余方法由嵌入的 nil 接口
// 兜住 —— 本文件不碰症状的其它读法）。
type fakeSymptomOrderRepo struct {
	SymptomRepo
	src   *SymptomOrderSource
	err   error
	calls []uint64
}

func (f *fakeSymptomOrderRepo) GetSymptomForOrder(_ context.Context, id uint64) (*SymptomOrderSource, error) {
	f.calls = append(f.calls, id)
	if f.err != nil {
		return nil, f.err
	}
	return f.src, nil
}

// eventCapturingOrders 记下创建事件（payload 里的 symptom_id / evidence_ids /
// force / duplicate_of 是审计要求，必须能被断言）。
type eventCapturingOrders struct {
	*fakeOrderRepo
	events []*mechops.WorkOrderEvent
}

func (f *eventCapturingOrders) CreateOrder(ctx context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	f.events = append(f.events, ev)
	return f.fakeOrderRepo.CreateOrder(ctx, o, ev)
}

// symptomHarness 是症状转单用例的最小装配。
type symptomHarness struct {
	svc       *Service
	symptoms  *fakeSymptomOrderRepo
	orders    *eventCapturingOrders
	labels    *fakeLabelRepo
	resources *fakeResourceRepo
	anchor    *mechops.Resource
}

func newSymptomHarness(t *testing.T, src *SymptomOrderSource) *symptomHarness {
	t.Helper()
	resources := newFakeResourceRepo()
	anchor := resources.add(&mechops.Resource{
		ResourceCode: "CAM-3101", Name: "3号车道摄像机", ResourceType: "camera",
		SiteID: 1, SectionCode: "S01", SiteCode: "SITE-1", Dom: "dom:1",
	}, "")
	if src != nil && src.AnchorResourceID == 0 {
		src.AnchorResourceID = anchor.ID
	}
	symptoms := &fakeSymptomOrderRepo{src: src}
	orders := &eventCapturingOrders{fakeOrderRepo: newFakeOrderRepo()}
	labels := newLabelsForTests()
	svc := New(Options{
		Labels: labels, Symptoms: symptoms, Resources: resources, Orders: orders,
	})
	// 域过滤需要 Alerts 端口吗？不需要：症状转单的域校验走锚点设备的 dom。
	return &symptomHarness{
		svc: svc, symptoms: symptoms, orders: orders, labels: labels,
		resources: resources, anchor: anchor,
	}
}

// sampleSymptom 是一条"6 台设备证据、锚点在第一台"的症状。
func sampleSymptom(anchorID uint64) *SymptomOrderSource {
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	return &SymptomOrderSource{
		ID: 7001, FaID: 12, FaCode: "FA-TUNNEL-K12", FaultFamily: "unreachable",
		Status: "open", LevelCode: mechops.LevelP2,
		Title: "FA-TUNNEL-K12 · 通信中断（6 台设备）",
		// 故障起点是**症状的 first_fired_at**（不是 time.Now()）。
		FirstFiredAt:        base.Add(-2 * time.Hour),
		AnchorResourceID:    anchorID,
		EvidenceResourceIDs: []uint64{anchorID, anchorID + 1, anchorID + 2, anchorID + 3, anchorID + 4, anchorID + 5},
		EvidenceCount:       6,
	}
}

// ---------------------------------------------------------------------------
// ① 逐列映射
// ---------------------------------------------------------------------------

func TestCreateOrderFromSymptomMapsEveryColumn(t *testing.T) {
	h := newSymptomHarness(t, nil)
	src := sampleSymptom(h.anchor.ID)
	h.symptoms.src = src

	order, err := h.svc.CreateOrderFromSymptom(context.Background(), superScope(), src.ID, SymptomOrderInput{
		Note: "调度派单",
	})
	if err != nil {
		t.Fatalf("CreateOrderFromSymptom: %v", err)
	}

	// 关联字段 = 症状 id：这是 T-21 的标注门禁能零代码覆盖症状单的唯一原因。
	if order.IncidentID == nil || *order.IncidentID != src.ID {
		t.Fatalf("incident_id = %v, want %d（症状行 id）", order.IncidentID, src.ID)
	}
	if order.FaID == nil || *order.FaID != src.FaID {
		t.Fatalf("fa_id = %v, want %d（从症状继承，不反查）", order.FaID, src.FaID)
	}
	if order.FaultFamily != src.FaultFamily {
		t.Fatalf("fault_family = %q, want %q", order.FaultFamily, src.FaultFamily)
	}
	if order.FaultStartedAt == nil || !order.FaultStartedAt.Equal(src.FirstFiredAt) {
		t.Fatalf("fault_started_at = %v, want %v（症状的 first_fired_at；用 now() 会让 MTTR 永远从转单时刻起算）",
			order.FaultStartedAt, src.FirstFiredAt)
	}
	if order.PrimaryResourceID != src.AnchorResourceID {
		t.Fatalf("primary_resource_id = %d, want %d（锚点设备）", order.PrimaryResourceID, src.AnchorResourceID)
	}
	// resource_ids_json = 证据设备集合，**锚点置首**。
	var ids []uint64
	if err := json.Unmarshal([]byte(order.ResourceIDsJSON), &ids); err != nil {
		t.Fatalf("resource_ids_json 不是数组：%q", order.ResourceIDsJSON)
	}
	if len(ids) != 6 {
		t.Fatalf("resource_ids_json 有 %d 个设备, want 6（%v）", len(ids), ids)
	}
	if ids[0] != src.AnchorResourceID {
		t.Fatalf("resource_ids_json[0] = %d, want 锚点 %d（第一台 = 这张单为谁开的）", ids[0], src.AnchorResourceID)
	}
	if order.ImpactScopeJSON != order.ResourceIDsJSON {
		t.Fatal("impact_scope_json 必须等于 resource_ids_json（影响面就是这一组设备）")
	}
	if order.LevelCode != mechops.LevelP2 {
		t.Fatalf("level_code = %q, want 症状级别 P2", order.LevelCode)
	}
	if order.Status != mechops.OrderPending {
		t.Fatalf("status = %q, want pending（建单即待派，assignee 留 NULL）", order.Status)
	}
	if order.AssigneeID != nil {
		t.Fatalf("assignee_id = %v, want NULL（派单是 T-32）", order.AssigneeID)
	}
	if order.Dom != h.anchor.Dom || order.SectionCode != h.anchor.SectionCode || order.SiteCode != h.anchor.SiteCode {
		t.Fatalf("dom/section/site = %q/%q/%q, want 来自锚点设备",
			order.Dom, order.SectionCode, order.SiteCode)
	}
	if order.Title != src.Title {
		t.Fatalf("title = %q, want 沿用症状标题 %q", order.Title, src.Title)
	}
	if !strings.HasPrefix(order.OrderNo, "MO") || len(order.OrderNo) != orderNoLen {
		t.Fatalf("order_no = %q，want MO + 秒级时间戳 + 进程标识 + 自增序号（%d 位；同一秒两次转单不该撞 uk_order_no）",
			order.OrderNo, orderNoLen)
	}

	props := map[string]any{}
	if err := json.Unmarshal([]byte(order.PropsJSON), &props); err != nil {
		t.Fatalf("props_json 不是对象：%q", order.PropsJSON)
	}
	if props["source"] != OrderSourceSymptom {
		t.Fatalf("props.source = %v, want %q", props["source"], OrderSourceSymptom)
	}
	if props["fault_started_source"] != "symptom" {
		t.Fatalf("props.fault_started_source = %v, want symptom（故障起点的来源要能被追溯）",
			props["fault_started_source"])
	}
	if props["symptom_id"] != float64(src.ID) {
		t.Fatalf("props.symptom_id = %v, want %d（冗余但只读不查，查询统一走 incident_id）",
			props["symptom_id"], src.ID)
	}
	if props["evidence_count"] != float64(6) {
		t.Fatalf("props.evidence_count = %v, want 6", props["evidence_count"])
	}

	// 创建事件：payload 带 symptom_id 与 evidence_ids 快照。
	if len(h.orders.events) != 1 {
		t.Fatalf("创建事件 %d 条, want 1", len(h.orders.events))
	}
	ev := h.orders.events[0]
	if ev.EventType != mechops.WOEventCreated {
		t.Fatalf("event_type = %q, want created", ev.EventType)
	}
	payload := map[string]any{}
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("payload 不是对象：%q", ev.PayloadJSON)
	}
	if payload["symptom_id"] != float64(src.ID) {
		t.Fatalf("payload.symptom_id = %v, want %d", payload["symptom_id"], src.ID)
	}
	if idsAny, ok := payload["evidence_ids"].([]any); !ok || len(idsAny) != 6 {
		t.Fatalf("payload.evidence_ids = %v, want 6 个 id", payload["evidence_ids"])
	}
}

// level_code 可被请求体覆盖（调度判断留给人），非法值 → 400。
func TestCreateOrderFromSymptomLevelOverride(t *testing.T) {
	h := newSymptomHarness(t, nil)
	src := sampleSymptom(h.anchor.ID)
	h.symptoms.src = src

	order, err := h.svc.CreateOrderFromSymptom(context.Background(), superScope(), src.ID,
		SymptomOrderInput{LevelCode: mechops.LevelP1})
	if err != nil {
		t.Fatalf("CreateOrderFromSymptom: %v", err)
	}
	if order.LevelCode != mechops.LevelP1 {
		t.Fatalf("level_code = %q, want P1（请求体覆盖症状级别）", order.LevelCode)
	}

	h2 := newSymptomHarness(t, nil)
	src2 := sampleSymptom(h2.anchor.ID)
	h2.symptoms.src = src2
	if _, err := h2.svc.CreateOrderFromSymptom(context.Background(), superScope(), src2.ID,
		SymptomOrderInput{LevelCode: "P9"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid（level_code 闭集）", err)
	}
}

// ---------------------------------------------------------------------------
// ② resolved 的症状不许转单
// ---------------------------------------------------------------------------

func TestCreateOrderFromSymptomRejectsResolved(t *testing.T) {
	h := newSymptomHarness(t, nil)
	src := sampleSymptom(h.anchor.ID)
	src.Status = SymptomStatusResolved
	h.symptoms.src = src

	_, err := h.svc.CreateOrderFromSymptom(context.Background(), superScope(), src.ID, SymptomOrderInput{})
	if err == nil {
		t.Fatal("已恢复的症状转出了工单")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want errs.ErrConflict（409 mechops.conflict）", err)
	}
	if errors.Is(err, ErrOrderDuplicate) {
		t.Fatalf("err = %v：已恢复不是判重，不该用 order_duplicate 码", err)
	}
	if len(h.orders.events) != 0 {
		t.Fatal("被拒的转单不该写库")
	}
}

// ---------------------------------------------------------------------------
// ③ 判重约束照旧
// ---------------------------------------------------------------------------

func TestCreateOrderFromSymptomRespectsDedupe(t *testing.T) {
	h := newSymptomHarness(t, nil)
	src := sampleSymptom(h.anchor.ID)
	h.symptoms.src = src
	ctx := context.Background()

	// 第二次转单：第一张已在途 → 409（一条症状可以转多张，但受判重约束）。
	first, err := h.svc.CreateOrderFromSymptom(ctx, superScope(), src.ID, SymptomOrderInput{})
	if err != nil {
		t.Fatalf("第一次转单：%v", err)
	}
	_, err = h.svc.CreateOrderFromSymptom(ctx, superScope(), src.ID, SymptomOrderInput{})
	var conflictErr *OrderConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("err = %v, want *OrderConflictError（一条症状的第二张单要受判重约束）", err)
	}
	if conflictErr.Existing.ID != first.ID {
		t.Fatalf("existing = %d, want 第一张 %d", conflictErr.Existing.ID, first.ID)
	}

	// force + 理由 → 第二张建出来，且 duplicate_of 落进 props 与事件 payload。
	second, err := h.svc.CreateOrderFromSymptom(ctx, superScope(), src.ID, SymptomOrderInput{
		Force: true, BypassReason: "换班交接，两个班组各留一张单",
	})
	if err != nil {
		t.Fatalf("force 转单失败：%v", err)
	}
	if second.ID == first.ID {
		t.Fatal("force 之后仍然是同一张单")
	}
	props := map[string]any{}
	if err := json.Unmarshal([]byte(second.PropsJSON), &props); err != nil {
		t.Fatalf("props_json: %v", err)
	}
	if props["force"] != true || props["duplicate_of"] != float64(first.ID) {
		t.Fatalf("props = %v, want force=true + duplicate_of=%d（半年后要能回答为什么有两张单）",
			props, first.ID)
	}
	if props["bypass_reason"] != "换班交接，两个班组各留一张单" {
		t.Fatalf("props.bypass_reason = %v", props["bypass_reason"])
	}

	// 无理由的 force → 400，且不建单。
	before := len(h.orders.orders)
	if _, err := h.svc.CreateOrderFromSymptom(ctx, superScope(), src.ID, SymptomOrderInput{Force: true}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid（force 必须带 ≥4 字理由）", err)
	}
	if len(h.orders.orders) != before {
		t.Fatal("被拒的转单不该写库")
	}
}

// ---------------------------------------------------------------------------
// ④ 证据上限
// ---------------------------------------------------------------------------

func TestCreateOrderFromSymptomCapsEvidenceResources(t *testing.T) {
	h := newSymptomHarness(t, nil)
	src := sampleSymptom(h.anchor.ID)
	// 250 台设备（远超上限），总条数 1000（远多于设备数：一台设备多条证据）。
	src.EvidenceResourceIDs = make([]uint64, 0, 250)
	for i := uint64(1); i <= 250; i++ {
		src.EvidenceResourceIDs = append(src.EvidenceResourceIDs, 900000+i)
	}
	src.EvidenceCount = 1000
	h.symptoms.src = src

	order, err := h.svc.CreateOrderFromSymptom(context.Background(), superScope(), src.ID, SymptomOrderInput{})
	if err != nil {
		t.Fatalf("CreateOrderFromSymptom: %v", err)
	}
	var ids []uint64
	if err := json.Unmarshal([]byte(order.ResourceIDsJSON), &ids); err != nil {
		t.Fatalf("resource_ids_json: %v", err)
	}
	if len(ids) != SymptomOrderMaxEvidence {
		t.Fatalf("resource_ids_json 有 %d 个设备, want %d（响应体上限）", len(ids), SymptomOrderMaxEvidence)
	}
	if ids[0] != src.AnchorResourceID {
		t.Fatalf("ids[0] = %d, want 锚点 %d（截断不能把锚点挤掉）", ids[0], src.AnchorResourceID)
	}
	props := map[string]any{}
	_ = json.Unmarshal([]byte(order.PropsJSON), &props)
	if props["evidence_count"] != float64(1000) {
		t.Fatalf("props.evidence_count = %v, want 1000（截断只作用于设备列表，条数仍是全量）",
			props["evidence_count"])
	}
}

// ---------------------------------------------------------------------------
// ⑤ 数据缺口 / 404 / 端口未装配
// ---------------------------------------------------------------------------

func TestCreateOrderFromSymptomRejectsIncompleteSymptom(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*SymptomOrderSource)
		why    string
	}{
		{"no fa", func(s *SymptomOrderSource) { s.FaID = 0 }, "没有功能体就没有判重立足点"},
		{"no family", func(s *SymptomOrderSource) { s.FaultFamily = "" }, "不知道故障族时判同族重复是虚构"},
		{"no anchor", func(s *SymptomOrderSource) { s.AnchorResourceID = 0 }, "定位不到设备就没有 dom，工单建不出来"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSymptomHarness(t, nil)
			src := sampleSymptom(h.anchor.ID)
			tc.mutate(src)
			h.symptoms.src = src

			_, err := h.svc.CreateOrderFromSymptom(context.Background(), superScope(), src.ID, SymptomOrderInput{})
			if !errors.Is(err, errs.ErrConflict) {
				t.Fatalf("err = %v, want errs.ErrConflict（%s）", err, tc.why)
			}
			if len(h.orders.orders) != 0 {
				t.Fatal("数据缺口不该建出工单")
			}
		})
	}
}

func TestCreateOrderFromSymptomNotFound(t *testing.T) {
	h := newSymptomHarness(t, nil)
	h.symptoms.err = fmt.Errorf("%w: symptom 404", errs.ErrNotFound)

	_, err := h.svc.CreateOrderFromSymptom(context.Background(), superScope(), 404, SymptomOrderInput{})
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("err = %v, want errs.ErrNotFound（404 mechops.not_found）", err)
	}
}

func TestCreateOrderFromSymptomNotWired(t *testing.T) {
	// 症状端口没装配 → 501（不是 409、不是 500）：装配缺陷必须报成装配缺陷。
	svc := New(Options{})
	if _, err := svc.CreateOrderFromSymptom(context.Background(), superScope(), 7001, SymptomOrderInput{}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want ErrNotWiredYet", err)
	}
}

// 域校验：锚点设备不在调用者的域内 → 403。
func TestCreateOrderFromSymptomRequiresDomain(t *testing.T) {
	h := newSymptomHarness(t, nil)
	src := sampleSymptom(h.anchor.ID)
	h.symptoms.src = src

	sc := Scope{UserID: 9, Role: RoleSection, Domains: []string{"dom-other"}}
	if _, err := h.svc.CreateOrderFromSymptom(context.Background(), sc, src.ID, SymptomOrderInput{}); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("err = %v, want errs.ErrForbidden（跨域转单）", err)
	}
}
