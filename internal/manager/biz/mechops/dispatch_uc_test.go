package mechops

// ---------------------------------------------------------------------------
// T-32 / FR-403 派单用例的矩阵验证（候选 + 代派）
//
// 六组断言，全部对应验收原文与设计里的裁定：
//
//	① `on_duty=false` **硬过滤**（不进候选，但计入 sectionTotal → 空态可区分）
//	② `stale` **保留 + 降权 + 显式标记**（不自动当 off，也不假装 on）
//	③ 跨中心 409（section 不等）+ 同中心不同 dom 也 409
//	④ 改派 `assigned→assigned` 的 `from == to` 事件 + **不经过 TransitionOrder**
//	⑤ F 代派给自己 200（mode=self）/ 派给别人 403；processing 之后 409
//	⑥ 目录三态：未装配 / 报错 / 正常（含停用账号过滤与 excluded_inactive）
//	   + 同一 fixture 连查两次逐项相同（确定性）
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

// 站点树（与 dispatch_test.go 的 testSiteTree 同一形状，但带业务字段）：
//
//	10 section SEC-1 (dom-a)
//	└─ 20 management_office SEC-1
//	   ├─ 30 tunnel  SEC-1   ← 订单主设备的站点
//	   │  └─ 40 stake SEC-1
//	   └─ 50 toll_station SEC-1
//	80 tunnel SEC-2 (dom-a)  ← 跨中心的那一位
//	90 tunnel SEC-1 (dom-b)  ← 域不一致（站点被手改成别的 dom 的历史数据）
func dispatchSites() map[uint64]*mechops.Site {
	id := func(v uint64) *uint64 { return &v }
	site := func(id uint64, code, section, dom, kind string, parent *uint64) *mechops.Site {
		return &mechops.Site{
			ID: id, SiteCode: code, SectionCode: section, Dom: dom,
			SiteType: kind, ParentID: parent, NameZh: code,
		}
	}
	return map[uint64]*mechops.Site{
		10: site(10, "SEC-1", "SEC-1", "dom-a", mechops.SiteTypeSection, nil),
		20: site(20, "MO-1", "SEC-1", "dom-a", mechops.SiteTypeManagementOffice, id(10)),
		30: site(30, "TUN-A", "SEC-1", "dom-a", mechops.SiteTypeTunnel, id(20)),
		40: site(40, "STAKE-A1", "SEC-1", "dom-a", mechops.SiteTypeStake, id(30)),
		50: site(50, "TS-A", "SEC-1", "dom-a", mechops.SiteTypeTollStation, id(20)),
		80: site(80, "TUN-B", "SEC-2", "dom-a", mechops.SiteTypeTunnel, nil),
		90: site(90, "TUN-C", "SEC-1", "dom-b", mechops.SiteTypeTunnel, nil),
	}
}

// dispatchHarness 是一套完整的 T-32 依赖（工单 / 技术员 / 站点 / 设备 / 目录）。
type dispatchHarness struct {
	svc       *Service
	orders    *fakeOrderRepo
	techs     *fakeTechnicianRepo
	dir       *fakeUserDirectory
	sites     *fakeSiteRepo
	resources *fakeResourceRepo
	order     *mechops.WorkOrder
}

const (
	techZhang  = uint64(1001) // 张伟：同站点、技能全中
	techLi     = uint64(1002) // 李强：同管理处另一站点、只声明了类型、手上有活
	techWang   = uint64(1003) // 王五：**跨中心**（SEC-2）
	techZhao   = uint64(1004) // 赵六：未登记技能、父子站点
	techOff    = uint64(1005) // 下班
	techStale  = uint64(1006) // 声明当班但 13h 没确认
	techNoName = uint64(1007) // 有技能但档案名为空（面板显示 #1007）
	techDomMis = uint64(1008) // 同 section 但驻地在 dom-b 的站点
)

func newDispatchHarness(t *testing.T) *dispatchHarness {
	t.Helper()
	sites := dispatchSites()
	base := newS0Service(t)
	base.sites.sites = sites
	orders := newFakeOrderRepo()
	techs := newFakeTechnicianRepo(sites)
	resources := newFakeResourceRepo()

	res := resources.add(&mechops.Resource{
		ResourceCode: "CAM-1", Name: "3 号隧道摄像机", ResourceType: "camera",
		SiteID: 30, SiteCode: "TUN-A", SectionCode: "SEC-1", Dom: "dom-a",
	}, "")

	order := &mechops.WorkOrder{
		ID: 1, OrderNo: "MO-1", Title: "摄像机离线", LevelCode: mechops.LevelP2,
		Status: mechops.OrderPending, PrimaryResourceID: res.ID,
		SectionCode: "SEC-1", SiteCode: "TUN-A", Dom: "dom-a",
		FaultFamily: FaultFamilyUnreachable, ReviewJSON: "{}",
		ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
	}
	orders.orders[order.ID] = order

	now := time.Now()
	recent := now.Add(-30 * time.Minute)
	old := now.Add(-13 * time.Hour)
	cameraSkills := `{"resource_types":["camera","vms"],"fault_families":["unreachable"]}`

	techs.add(&mechops.Technician{
		UserID: techZhang, Name: "张伟", TeamCode: "TUN-A-1", HomeSiteID: 30,
		SkillsJSON: cameraSkills, OnDuty: true, OnDutyUpdatedAt: &recent,
	})
	techs.add(&mechops.Technician{
		UserID: techLi, Name: "李强", TeamCode: "TUN-A-2", HomeSiteID: 50,
		SkillsJSON: `{"resource_types":["camera"]}`, OnDuty: true, OnDutyUpdatedAt: &recent,
	})
	techs.add(&mechops.Technician{
		UserID: techWang, Name: "王五", TeamCode: "TUN-B-1", HomeSiteID: 80,
		SkillsJSON: cameraSkills, OnDuty: true, OnDutyUpdatedAt: &recent,
	})
	techs.add(&mechops.Technician{
		UserID: techZhao, Name: "赵六", TeamCode: "TUN-A-1", HomeSiteID: 40,
		SkillsJSON: "", OnDuty: true, OnDutyUpdatedAt: &recent,
	})
	techs.add(&mechops.Technician{
		UserID: techOff, Name: "孙七", TeamCode: "TUN-A-1", HomeSiteID: 30,
		SkillsJSON: cameraSkills, OnDuty: false, OnDutyUpdatedAt: &old,
	})
	techs.add(&mechops.Technician{
		UserID: techStale, Name: "周八", TeamCode: "TUN-A-1", HomeSiteID: 30,
		SkillsJSON: cameraSkills, OnDuty: true, OnDutyUpdatedAt: &old,
	})
	techs.add(&mechops.Technician{
		UserID: techNoName, TeamCode: "TUN-A-2", HomeSiteID: 30,
		SkillsJSON: cameraSkills, OnDuty: true, OnDutyUpdatedAt: &recent,
	})
	techs.add(&mechops.Technician{
		UserID: techDomMis, Name: "吴九", TeamCode: "TUN-C-1", HomeSiteID: 90,
		SkillsJSON: cameraSkills, OnDuty: true, OnDutyUpdatedAt: &recent,
	})
	// 李强手上有 1 张在途单（负荷 80）。
	techs.inFlight[techLi] = 1

	dir := &fakeUserDirectory{statuses: map[uint64]string{
		techZhang: "active", techLi: "active", techWang: "active", techZhao: "active",
		techOff: "active", techStale: "active", techNoName: "active", techDomMis: "active",
	}}

	base.svc.dep.Orders = orders
	base.svc.dep.Resources = resources
	base.svc.dep.Technicians = techs
	base.svc.dep.Users = dir

	return &dispatchHarness{
		svc: base.svc, orders: orders, techs: techs, dir: dir,
		sites: base.sites, resources: resources, order: order,
	}
}

// fieldAs 是"某个 F 用户"的 Scope（复用了 field_scope_test.go 的 fieldScope
// 语义，只多一个 UserName：事件留痕要写 actor_name）。
func fieldAs(userID uint64) Scope {
	sc := fieldScope(userID)
	sc.UserName = "field@example.test"
	return sc
}

func candidates(t *testing.T, h *dispatchHarness, limit int) *DispatchCandidatesView {
	t.Helper()
	view, err := h.svc.DispatchCandidates(context.Background(), superScope(), h.order.ID, limit)
	if err != nil {
		t.Fatalf("DispatchCandidates: %v", err)
	}
	return view
}

func candidateUserIDs(view *DispatchCandidatesView) []uint64 {
	out := make([]uint64, 0, len(view.Items))
	for _, item := range view.Items {
		out = append(out, item.UserID)
	}
	return out
}

// ---------------------------------------------------------------------------
// ① on_duty=false 硬过滤
// ---------------------------------------------------------------------------

func TestDispatchCandidatesHardFiltersOffDuty(t *testing.T) {
	h := newDispatchHarness(t)
	view := candidates(t, h, DispatchMaxLimit)

	for _, item := range view.Items {
		if item.UserID == techOff {
			t.Fatal("on_duty=false 的人出现在候选里 —— 违反验收原文的硬过滤")
		}
	}
	// 跨中心的人也不该出现（SQL 谓词那一半由 store 测试验证，这里验契约）。
	for _, item := range view.Items {
		if item.UserID == techWang {
			t.Fatal("跨中心（SEC-2）的人出现在候选里 —— 候选只出本中心")
		}
	}
	if len(view.Items) == 0 {
		t.Fatal("同中心当班的人一个都没出（fixture 里至少有张伟）")
	}
}

// 有技术员但当班为 0 → 200 + 空列表 + `no_on_duty`（不是 409，也不是空原因）。
func TestDispatchCandidatesNoOnDutyReason(t *testing.T) {
	h := newDispatchHarness(t)
	for _, row := range h.techs.rows {
		row.OnDuty = false
	}
	view := candidates(t, h, DispatchDefaultLimit)
	if len(view.Items) != 0 {
		t.Fatalf("全员下班时不该有候选，got %d", len(view.Items))
	}
	if view.Reason != DispatchReasonNoOnDuty {
		t.Fatalf("reason = %q, want %q", view.Reason, DispatchReasonNoOnDuty)
	}
}

// 本路段一个人都没登记 → `no_technicians`（与 no_on_duty 是可区分的两种空态）。
func TestDispatchCandidatesNoTechniciansReason(t *testing.T) {
	h := newDispatchHarness(t)
	h.techs.rows = nil
	view := candidates(t, h, DispatchDefaultLimit)
	if view.Reason != DispatchReasonNoTechnicians {
		t.Fatalf("reason = %q, want %q", view.Reason, DispatchReasonNoTechnicians)
	}
}

// ---------------------------------------------------------------------------
// ② stale 保留 + 降权 + 标记
// ---------------------------------------------------------------------------

func TestDispatchCandidatesKeepStaleWithPenalty(t *testing.T) {
	h := newDispatchHarness(t)
	view := candidates(t, h, DispatchMaxLimit)

	var stale, on *DispatchCandidate
	for i := range view.Items {
		switch view.Items[i].UserID {
		case techStale:
			stale = &view.Items[i]
		case techZhang:
			on = &view.Items[i]
		}
	}
	if stale == nil {
		t.Fatal("stale 的人被丢出候选了：把 stale 当 off 会让「某天没人点上班」变成整中心无人可派")
	}
	if stale.DutyState != DutyStateStale || !stale.DutyStale {
		t.Fatalf("stale 行必须带 duty_state=stale + duty_stale=true，got %q/%v", stale.DutyState, stale.DutyStale)
	}
	if on == nil {
		t.Fatal("张伟不在候选里")
	}
	if on.DutyState != DutyStateOn {
		t.Fatalf("张伟的 duty_state = %q, want on", on.DutyState)
	}
	// 两人分数相同（同站点、同技能、同负荷），但 on 必须排在 stale 前面 ——
	// 这就是"降权"的落点（第二维 tiebreak），不是改分数。
	if on.Score != stale.Score {
		t.Fatalf("同条件两人的 score 应该相同（降权发生在 tiebreak 而不是分数），got %d vs %d", on.Score, stale.Score)
	}
	if candidateUserIDs(view)[0] != techZhang {
		t.Fatalf("同分时 on 必须排在 stale 之前，实际序列 %v", candidateUserIDs(view))
	}
}

// ---------------------------------------------------------------------------
// ③ 跨中心 409
// ---------------------------------------------------------------------------

func TestAssignCrossSectionIsConflict(t *testing.T) {
	h := newDispatchHarness(t)
	_, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techWang, "")
	if err == nil {
		t.Fatal("跨中心派单被接受了")
	}
	if !errors.Is(err, ErrDispatchCrossSection) || !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want ErrDispatchCrossSection + errs.ErrConflict（409 而不是 403：能改的是请求本身）", err)
	}
	// dom 也要校验：section 相同但驻地在 dom-b 的站点（历史数据不一致）同样拒绝。
	if _, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techDomMis, ""); !errors.Is(err, ErrDispatchCrossSection) {
		t.Fatalf("section 相同但 dom 不同也必须 409，got %v", err)
	}
	// 拒绝时**一个字节都不能写**。
	if h.order.AssigneeID != nil {
		t.Fatalf("被拒绝的派单写了 assignee_id = %v", *h.order.AssigneeID)
	}
	if len(h.orders.events) != 0 {
		t.Fatalf("被拒绝的派单写了事件：%d 条", len(h.orders.events))
	}
}

// 跨中心的 details 必须带两侧的 section（否则调用方不知道差在哪）。
func TestCrossSectionErrorDetail(t *testing.T) {
	h := newDispatchHarness(t)
	_, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techWang, "")
	var detailed interface{ ErrorDetail() any }
	if !errors.As(err, &detailed) {
		t.Fatalf("err %v 不带 details", err)
	}
	payload, _ := json.Marshal(detailed.ErrorDetail())
	var detail map[string]string
	if uerr := json.Unmarshal(payload, &detail); uerr != nil {
		t.Fatalf("decode details: %v", uerr)
	}
	if detail["technician_section"] != "SEC-2" || detail["order_section"] != "SEC-1" {
		t.Fatalf("details = %v, want technician_section=SEC-2 / order_section=SEC-1", detail)
	}
}

// ---------------------------------------------------------------------------
// ④ 首派 / 改派 / 不允许
// ---------------------------------------------------------------------------

func TestAssignFirstDispatchUsesPendingEdge(t *testing.T) {
	h := newDispatchHarness(t)
	detail, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techZhang, "张工在 3 号隧道附近")
	if err != nil {
		t.Fatalf("AssignOrder: %v", err)
	}
	if detail.Order.Status != mechops.OrderAssigned {
		t.Fatalf("status = %q, want assigned", detail.Order.Status)
	}
	// ⚠️ 工单上必须是 **technician.user_id**，不是技术员表自增主键。
	// 写错会让 field_scope 的 F 行级隔离静默失效（SQL 不报错，只是查不到）。
	if detail.Order.AssigneeID == nil || *detail.Order.AssigneeID != techZhang {
		t.Fatalf("assignee_id = %v, want user_id %d", detail.Order.AssigneeID, techZhang)
	}
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	if *detail.Order.AssigneeID != tech.UserID || *detail.Order.AssigneeID == tech.ID {
		t.Fatalf("assignee_id 必须等于 technician.user_id(%d) 而不是 technician.id(%d)", tech.UserID, tech.ID)
	}
	if detail.Order.AssigneeTeam != "TUN-A-1" {
		t.Fatalf("assignee_team = %q, want 从 team_code 复制的快照 TUN-A-1", detail.Order.AssigneeTeam)
	}
	if len(h.orders.events) != 1 {
		t.Fatalf("首派应有且只有一条事件，got %d", len(h.orders.events))
	}
	ev := h.orders.events[0]
	if ev.EventType != mechops.WOEventAssigned || ev.FromStatus != mechops.OrderPending || ev.ToStatus != mechops.OrderAssigned {
		t.Fatalf("事件 = %s %s→%s, want assigned pending→assigned", ev.EventType, ev.FromStatus, ev.ToStatus)
	}
	if !mechops.IsValidWOEventType(ev.EventType) {
		t.Fatalf("事件类型 %q 不在 11 类闭集里", ev.EventType)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload["mode"] != "dispatched" {
		t.Fatalf("payload.mode = %v, want dispatched（actor != assignee）", payload["mode"])
	}
	if payload["technician_id"] == nil || payload["assignee_id"] == nil {
		t.Fatalf("payload 缺 technician_id / assignee_id：%v", payload)
	}
}

func TestAssignReassignUsesFromEqualsToEvent(t *testing.T) {
	h := newDispatchHarness(t)
	if _, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techZhang, ""); err != nil {
		t.Fatalf("first assign: %v", err)
	}
	detail, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techLi, "换李强")
	if err != nil {
		t.Fatalf("reassign: %v", err)
	}
	if detail.Order.Status != mechops.OrderAssigned {
		t.Fatalf("改派不该改变状态，got %q", detail.Order.Status)
	}
	if detail.Order.AssigneeID == nil || *detail.Order.AssigneeID != techLi {
		t.Fatalf("改派后 assignee_id = %v, want %d", detail.Order.AssigneeID, techLi)
	}
	if len(h.orders.events) != 2 {
		t.Fatalf("改派应追加一条事件，got %d 条", len(h.orders.events))
	}
	ev := h.orders.events[1]
	// `assigned→assigned` **不是状态机的边**：它靠 from==to 的事件表达（与
	// note / action / part_issued 同形）。这条断言就是"改派没走 TransitionOrder"
	// 的证据 —— 走了的话这里会是 409，根本不会有第二条事件。
	if ev.FromStatus != mechops.OrderAssigned || ev.ToStatus != mechops.OrderAssigned {
		t.Fatalf("改派事件 from/to = %s/%s, want assigned/assigned（from==to）", ev.FromStatus, ev.ToStatus)
	}
	if ev.EventType != mechops.WOEventAssigned {
		t.Fatalf("事件类型 = %q, want assigned（不扩闭集）", ev.EventType)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if got, _ := payload["previous_assignee_id"].(float64); uint64(got) != techZhang {
		t.Fatalf("payload.previous_assignee_id = %v, want %d（改派必须留痕「原来是谁」）", payload["previous_assignee_id"], techZhang)
	}
	// 状态机**一条边都没加**：assigned 的出边仍然是 {processing, cancelled, escalated}。
	edges := orderTransitions[mechops.OrderAssigned]
	if _, self := edges[mechops.OrderAssigned]; self {
		t.Fatal("orderTransitions 出现了 assigned→assigned 自环 —— 改派不是状态流转，T-32 一条边都不该加")
	}
	if len(edges) != 3 {
		t.Fatalf("assigned 的出边 = %v（%d 条），want 3 条（T-32 不加边）", edges, len(edges))
	}
}

func TestAssignRejectedAfterProcessing(t *testing.T) {
	h := newDispatchHarness(t)
	if _, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techZhang, ""); err != nil {
		t.Fatalf("assign: %v", err)
	}
	h.order.Status = mechops.OrderProcessing
	_, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techLi, "")
	if !errors.Is(err, ErrDispatchNotAllowed) {
		t.Fatalf("processing 之后改派 err = %v, want ErrDispatchNotAllowed（人已在干，改派等于抢活）", err)
	}
}

func TestAssignUnknownTechnicianIsNotFound(t *testing.T) {
	h := newDispatchHarness(t)
	_, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, 999999, "")
	if !errors.Is(err, ErrTechnicianNotFound) || !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("err = %v, want ErrTechnicianNotFound + errs.ErrNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// ⑤ F 的写面
// ---------------------------------------------------------------------------

func TestAssignByFieldToOtherForbidden(t *testing.T) {
	h := newDispatchHarness(t)
	h.order.AssigneeID = nil
	_, err := h.svc.AssignOrder(context.Background(), fieldAs(techZhang), h.order.ID, techLi, "")
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("F 派给别人 err = %v, want 403", err)
	}
	if h.order.AssigneeID != nil {
		t.Fatal("403 时不该写 assignee_id")
	}
}

func TestAssignByFieldToSelfIsSelfClaim(t *testing.T) {
	h := newDispatchHarness(t)
	detail, err := h.svc.AssignOrder(context.Background(), fieldAs(techZhang), h.order.ID, techZhang, "我自己去")
	if err != nil {
		t.Fatalf("F 自领: %v", err)
	}
	if detail.Order.AssigneeID == nil || *detail.Order.AssigneeID != techZhang {
		t.Fatalf("assignee_id = %v, want %d", detail.Order.AssigneeID, techZhang)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(h.orders.events[0].PayloadJSON), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload["mode"] != "self" {
		t.Fatalf("payload.mode = %v, want self（actor == assignee 即自领，不看 source）", payload["mode"])
	}
}

// TestAssignByFieldOnOthersOrderForbidden 是 T51-20 的**行级**一半。
//
// 上面那条只挡"派给别人"（收单人维度的规则）。别人**已经接下**的单是另一个
// 维度：F 把别人名下的单改派给自己，收单人就是他自己，那条规则一句都拦不住
// —— 这正是 T-51 之前真实存在的抢单路径（orders:write + 同中心 = 放行）。
//
// 所以本用例的收单人**故意选自己**：这样只有 requireOrderAccess 能拒。
func TestAssignByFieldOnOthersOrderForbidden(t *testing.T) {
	h := newDispatchHarness(t)
	other := techLi
	h.order.AssigneeID = &other

	_, err := h.svc.AssignOrder(context.Background(), fieldAs(techZhang), h.order.ID, techZhang, "")
	if !errsIsForbidden(err) {
		t.Fatalf("F 抢别人名下的单 err = %v, want 403", err)
	}
	var deny *DenyError
	if !errors.As(err, &deny) {
		t.Fatalf("err = %T，want *DenyError（行级越界必须带 deny_code 进审计）", err)
	}
	if deny.Code != DenyOutOfAssignee {
		t.Fatalf("deny_code = %q, want %q", deny.Code, DenyOutOfAssignee)
	}
	if deny.Business != ActionOrderAssign {
		t.Fatalf("business = %q, want %q（写面与候选读面各有一个动作名）", deny.Business, ActionOrderAssign)
	}
	if h.order.AssigneeID == nil || *h.order.AssigneeID != other {
		t.Fatalf("403 时改动了 assignee_id：%v（越界请求一行都不许写）", h.order.AssigneeID)
	}
}

// TestAssignByFieldOnOwnOrderStaysOpen 是上一条的反方向：行级守卫不许顺手把
// "我名下的单"也锁死（那会让现场端在自领之后不能再调整自己的单）。
func TestAssignByFieldOnOwnOrderStaysOpen(t *testing.T) {
	h := newDispatchHarness(t)
	mine := techZhang
	h.order.AssigneeID = &mine

	if _, err := h.svc.AssignOrder(context.Background(), fieldAs(techZhang), h.order.ID, techZhang, "还是我"); err != nil {
		t.Fatalf("F 在自己名下的单上派给自己 err = %v, want nil", err)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 目录三态 + 确定性
// ---------------------------------------------------------------------------

func TestDispatchCandidatesDirectoryStates(t *testing.T) {
	// 正常：李强的账号被停用 → 被排除并计数。
	h := newDispatchHarness(t)
	h.dir.statuses[techLi] = "disabled"
	view := candidates(t, h, DispatchMaxLimit)
	if !view.DirectoryAvailable {
		t.Fatal("目录正常时 directory_available 必须是 true")
	}
	if view.ExcludedInactive != 1 {
		t.Fatalf("excluded_inactive = %d, want 1（停用的李强）", view.ExcludedInactive)
	}
	for _, id := range candidateUserIDs(view) {
		if id == techLi {
			t.Fatal("停用账号出现在候选里：派给停用账号 = 工单扔进黑洞")
		}
	}

	// 报错：不做过滤，但候选照常返回、directory_available=false。
	h2 := newDispatchHarness(t)
	h2.dir.err = errors.New("iam unreachable")
	viewErr := candidates(t, h2, DispatchMaxLimit)
	if viewErr.DirectoryAvailable {
		t.Fatal("目录报错时 directory_available 必须是 false")
	}
	if len(viewErr.Items) == 0 {
		t.Fatal("目录报错不能把候选变空：过滤依据缺失 ≠ 没人可派（fail-closed 会让派单功能整个死掉）")
	}
	if viewErr.ExcludedInactive != 0 {
		t.Fatalf("目录报错时 excluded_inactive = %d, want 0", viewErr.ExcludedInactive)
	}

	// 未装配（端口 nil）：同上，但**不记 degraded**（未装配不是故障）。
	h3 := newDispatchHarness(t)
	h3.svc.dep.Users = nil
	viewNil := candidates(t, h3, DispatchMaxLimit)
	if viewNil.DirectoryAvailable {
		t.Fatal("端口未装配时 directory_available 必须是 false")
	}
	if len(viewNil.Items) == 0 {
		t.Fatal("端口未装配不能把候选变空")
	}
}

// 同一 fixture 连查两次，逐项比 user_id 序列（五维 tiebreak 的存在理由）。
func TestDispatchCandidatesDeterministic(t *testing.T) {
	h := newDispatchHarness(t)
	first := candidateUserIDs(candidates(t, h, DispatchMaxLimit))
	if len(first) < 3 {
		t.Fatalf("fixture 至少要出 3 个候选才谈得上排序，got %v", first)
	}
	for i := 0; i < 5; i++ {
		again := candidateUserIDs(candidates(t, h, DispatchMaxLimit))
		if len(again) != len(first) {
			t.Fatalf("第 %d 次候选数变了：%v vs %v", i, again, first)
		}
		for j := range first {
			if again[j] != first[j] {
				t.Fatalf("第 %d 次顺序分叉：%v vs %v（少了 user_id 这一维 tiebreak）", i, again, first)
			}
		}
	}
}

// limit 只截断 items，不动 total；且排序在截断之前。
func TestDispatchCandidatesLimit(t *testing.T) {
	h := newDispatchHarness(t)
	full := candidates(t, h, DispatchMaxLimit)
	limited := candidates(t, h, 1)
	if len(limited.Items) != 1 {
		t.Fatalf("limit=1 却返回 %d 条", len(limited.Items))
	}
	if limited.Total != full.Total {
		t.Fatalf("total 必须先是截断前的候选数：got %d, want %d", limited.Total, full.Total)
	}
	if limited.Items[0].UserID != full.Items[0].UserID {
		t.Fatal("截断必须发生在排序之后（第一项应与不截断时一致）")
	}
}

// target 段必须回显"系统认为需要什么"，否则调派人看不懂为什么某人第一。
func TestDispatchCandidatesEchoTarget(t *testing.T) {
	h := newDispatchHarness(t)
	view := candidates(t, h, DispatchDefaultLimit)
	if view.Target.ResourceType != "camera" {
		t.Fatalf("target.resource_type = %q, want camera（来自主设备而不是 incident）", view.Target.ResourceType)
	}
	if view.Target.FaultFamily != FaultFamilyUnreachable {
		t.Fatalf("target.fault_family = %q, want %q（来自工单自己的列，零查询）", view.Target.FaultFamily, FaultFamilyUnreachable)
	}
	if view.Target.SiteID != 30 || view.Target.SectionCode != "SEC-1" {
		t.Fatalf("target = %+v, want site 30 / SEC-1", view.Target)
	}
	// 张伟技能全中 + 同站点 + 无在途 → 满分，必须排第一。
	top := view.Items[0]
	if top.UserID != techZhang {
		t.Fatalf("第一名 = %d, want %d", top.UserID, techZhang)
	}
	if top.Score != MaxDispatchScore || top.MaxScore != MaxDispatchScore {
		t.Fatalf("满分行 score/max = %d/%d, want %d/%d", top.Score, top.MaxScore, MaxDispatchScore, MaxDispatchScore)
	}
	if top.Distance != 0 {
		t.Fatalf("同站点距离 = %d, want 0", top.Distance)
	}
	if top.InFlight != 0 {
		t.Fatalf("张伟在途 = %d, want 0", top.InFlight)
	}
	// 可复算：Σ factors×weight == score，且三个因子都在。
	if got := RecomputeDispatchScore(top.Factors); got != top.Score {
		t.Fatalf("Σ factors×weight = %d, want score %d（factors=%v）", got, top.Score, top.Factors)
	}
	// 未登记技能的人必须逐行标记（否则"看起来是技能排序"其实不是）。
	var zhao *DispatchCandidate
	for i := range view.Items {
		if view.Items[i].UserID == techZhao {
			zhao = &view.Items[i]
		}
	}
	if zhao == nil {
		t.Fatal("赵六不在候选里")
	}
	if !zhao.SkillsUnregistered {
		t.Fatal("未登记技能的候选必须带 skills_unregistered=true（设计 R-2 的唯一可见性）")
	}
	if skillOf(t, *zhao) != SkillScoreUnregistered {
		t.Fatalf("未登记技能的人技能分 = %d, want %d（中性，不判 0）", skillOf(t, *zhao), SkillScoreUnregistered)
	}
	// 档案名为空的人照常返回（面板显示 #<user_id>），不能因此过滤。
	found := false
	for _, id := range candidateUserIDs(view) {
		if id == techNoName {
			found = true
		}
	}
	if !found {
		t.Fatal("档案名为空的人被过滤了：name 是展示字段，缺失最多显示 #<user_id>，绝不能让列表变空")
	}
}

// skillOf 从 factors 里取技能因子的值（不猜顺序，按 id 找）。
func skillOf(t *testing.T, c DispatchCandidate) int {
	t.Helper()
	for _, f := range c.Factors {
		if f.ID == FactorSkill {
			return f.Value
		}
	}
	t.Fatalf("候选 %d 的 factors 里没有 skill", c.UserID)
	return 0
}

// 装配缺陷：Technicians 端口 nil → 501 not_wired（不是"这个路段没人"）。
func TestDispatchCandidatesWithoutPortIs501(t *testing.T) {
	h := newDispatchHarness(t)
	h.svc.dep.Technicians = nil
	if _, err := h.svc.DispatchCandidates(context.Background(), superScope(), h.order.ID, 5); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want errs.ErrNotWiredYet", err)
	}
}
