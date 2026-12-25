package mechops

// ---------------------------------------------------------------------------
// PRD-001 v1.1 C 组残余缺陷回归：
//
//	DT-C2-03 现场报修持久化 fa_id（无 FA / 停用 / 跨中心保持 NULL）
//	DT-C2-04 fault_started_at 与读取侧同用本地时区（创建响应不再是 UTC Z）
//	DT-C2-07 设备卡返回 FA / 最近 3 单 / 知识 / 下一步建议
//	DT-C-07  会话绑定终端标识
//	FR-506   兼容级别接受 PRD 的 partial 并归一为 adapted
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

// --- DT-C2-03 ---

func TestReportFaultFromFieldPersistsPrimaryFA(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{
		ResourceCode: "CAM-FA-1", Name: "摄像机", ResourceType: "camera",
		Dom: "dom-a", SectionCode: "G3", SiteCode: "HF-K12",
	}, mechops.LifecycleInService)
	res.byID[cam.ID].LastScannedBy = FieldUserID(fieldScope(fieldUserID))

	faRepo := newFakeFaRepo()
	// 低关键度 + 高关键度两个 FA：应绑定关键度更高的那个。
	low := &mechops.FunctionalAsset{
		FaCode: "FA-LOW", FaType: "tunnel", Pattern: "single", Dom: "dom-a",
		Enabled: true, CriticalityWeight: 2,
	}
	if err := faRepo.CreateFA(ctx, low); err != nil {
		t.Fatal(err)
	}
	high := &mechops.FunctionalAsset{
		FaCode: "FA-HIGH", FaType: "tunnel", Pattern: "single", Dom: "dom-a",
		Enabled: true, CriticalityWeight: 5,
	}
	if err := faRepo.CreateFA(ctx, high); err != nil {
		t.Fatal(err)
	}
	// 跨中心的高权重 FA 必须被域校验排除（不能挂到 B 中心的功能体上）。
	foreign := &mechops.FunctionalAsset{
		FaCode: "FA-FOREIGN", FaType: "tunnel", Pattern: "single", Dom: "dom-b",
		Enabled: true, CriticalityWeight: 9,
	}
	if err := faRepo.CreateFA(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	for _, faID := range []uint64{low.ID, high.ID, foreign.ID} {
		if err := faRepo.AddMember(ctx, &mechops.FaMember{FaID: faID, ResourceID: cam.ID, MemberRole: "required"}); err != nil {
			t.Fatal(err)
		}
	}
	orders := newFakeOrderRepo()
	svc := New(Options{Resources: res, FA: faRepo, Orders: orders})

	out, err := svc.ReportFaultFromField(ctx, fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-FA-1", FaultType: "camera",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if out.Order.FaID == nil || *out.Order.FaID != high.ID {
		t.Fatalf("fa_id = %v, want %d（同中心最高关键度 FA）", out.Order.FaID, high.ID)
	}
	if got := orders.orders[out.Order.ID].FaID; got == nil || *got != high.ID {
		t.Fatalf("落库 fa_id = %v, want %d", got, high.ID)
	}
}

func TestReportFaultFromFieldKeepsFaIDNullWhenNoFA(t *testing.T) {
	svc, _, _, _ := fieldReportFixture(t)
	out, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-K12", FaultType: "camera",
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if out.Order.FaID != nil {
		t.Fatalf("无 FA 时 fa_id = %v, want nil（不猜 0）", out.Order.FaID)
	}
}

// --- DT-C2-04 ---

func TestReportFaultFromFieldFaultStartedAtUsesLocalZone(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := fieldReportFixture(t)

	// 固定一个 +08:00 的现场时刻（窗口内）——创建响应必须与读取侧同样按
	// 进程本地时区序列化，而不是 UTC `…Z`。
	loc := time.FixedZone("CST", 8*3600)
	reported := time.Now().In(loc).Add(-2 * time.Hour).Truncate(time.Second)
	out, err := svc.ReportFaultFromField(ctx, fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "CAM-K12", FaultType: "camera", ClientReportedAt: &reported,
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if out.Order.FaultStartedAt == nil {
		t.Fatal("fault_started_at 为空")
	}
	if !out.Order.FaultStartedAt.Equal(reported) {
		t.Fatalf("fault_started_at = %v, want 同一时刻 %v", out.Order.FaultStartedAt, reported)
	}
	if _, off := out.Order.FaultStartedAt.Zone(); off != zoneOffsetSeconds(time.Now()) {
		t.Fatalf("fault_started_at 时区偏移 = %d, want 本地偏移 %d（创建响应与读取同口径）",
			off, zoneOffsetSeconds(time.Now()))
	}
	raw, err := json.Marshal(out.Order)
	if err != nil {
		t.Fatal(err)
	}
	var view map[string]any
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	s, _ := view["fault_started_at"].(string)
	if s == "" {
		t.Fatal("响应缺 fault_started_at")
	}
	if _, lerr := time.Parse(time.RFC3339Nano, s); lerr != nil {
		t.Fatalf("fault_started_at 不是 RFC3339: %q", s)
	}
	if len(s) > 0 && s[len(s)-1] == 'Z' && zoneOffsetSeconds(time.Now()) != 0 {
		t.Fatalf("fault_started_at = %q 仍是 UTC Z，与读取侧本地时区不一致", s)
	}
}

func zoneOffsetSeconds(at time.Time) int {
	_, off := at.Zone()
	return off
}

// --- DT-C2-07 ---

func TestBuildH5DeviceCardCarriesFAOrdersKnowledgeAndNextActions(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{
		ResourceCode: "CAM-CARD-1", Name: "摄像机", ResourceType: "camera",
		Dom: "dom-a", Status: "offline", Reachability: "unreachable",
	}, mechops.LifecycleInService)

	faRepo := newFakeFaRepo()
	fa := &mechops.FunctionalAsset{
		FaCode: "FA-K12", FaType: "tunnel", Pattern: "single", Dom: "dom-a",
		Enabled: true, CriticalityWeight: 4, State: mechops.FaStateDegraded,
	}
	if err := faRepo.CreateFA(ctx, fa); err != nil {
		t.Fatal(err)
	}
	if err := faRepo.AddMember(ctx, &mechops.FaMember{FaID: fa.ID, ResourceID: cam.ID, MemberRole: "required"}); err != nil {
		t.Fatal(err)
	}

	orders := newFakeOrderRepo()
	base := time.Now().Add(-4 * time.Hour)
	for i := 0; i < 4; i++ {
		o := &mechops.WorkOrder{
			OrderNo: "MO-CARD-" + string(rune('A'+i)), Title: "单" + string(rune('A'+i)),
			PrimaryResourceID: cam.ID, Status: mechops.OrderProcessing,
			CreatedAt: base.Add(time.Duration(i) * time.Hour),
			PropsJSON: `{"fault_code":"camera_offline"}`,
		}
		if err := orders.CreateOrder(ctx, o, &mechops.WorkOrderEvent{}); err != nil {
			t.Fatal(err)
		}
	}

	kRepo := newFakeKnowledgeRepo()
	kRepo.put(&mechops.KnowledgeEntry{
		EntryCode: "KB-1", Title: "摄像机离线处置", Status: mechops.KnowledgeStatusPublished,
		ResourceType: "camera", FaultCode: "camera_offline", Version: 2,
	})
	kRepo.put(&mechops.KnowledgeEntry{
		EntryCode: "KB-2", Title: "通用摄像机检查", Status: mechops.KnowledgeStatusPublished,
		ResourceType: "camera", Version: 1,
	})
	kRepo.put(&mechops.KnowledgeEntry{
		EntryCode: "KB-3", Title: "其他类型", Status: mechops.KnowledgeStatusPublished,
		ResourceType: "rsu", Version: 1,
	})
	kRepo.put(&mechops.KnowledgeEntry{
		EntryCode: "KB-4", Title: "草稿不该出现", Status: mechops.KnowledgeStatusDraft,
		ResourceType: "camera", Version: 1,
	})

	svc := New(Options{Resources: res, FA: faRepo, Orders: orders, KnowledgeRepo: kRepo})
	card := svc.BuildH5DeviceCard(ctx, fieldScope(fieldUserID), cam)

	if card.Resource == nil || card.Resource.ResourceCode != "CAM-CARD-1" {
		t.Fatalf("资源字段没有平铺保留：%+v", card.Resource)
	}
	if card.FA == nil || card.FA.FaCode != "FA-K12" {
		t.Fatalf("fa = %+v, want FA-K12", card.FA)
	}
	if len(card.RecentOrders) != 3 {
		t.Fatalf("recent_orders = %d 条, want 最近 3 条", len(card.RecentOrders))
	}
	if card.RecentOrders[0].OrderNo != "MO-CARD-D" {
		t.Fatalf("最近一单 = %q, want MO-CARD-D（按创建时间倒序）", card.RecentOrders[0].OrderNo)
	}
	if len(card.Knowledge) != 2 {
		t.Fatalf("knowledge = %+v, want 2 条已发布且类型匹配（无草稿/其他类型）", card.Knowledge)
	}
	if card.Knowledge[0].EntryCode != "KB-1" {
		t.Fatalf("knowledge 第一条 = %q, want KB-1（故障码命中优先）", card.Knowledge[0].EntryCode)
	}
	if len(card.NextActions) == 0 {
		t.Fatal("next_actions 为空：现场看不到下一步建议")
	}
	joined := ""
	for _, a := range card.NextActions {
		joined += a + "\n"
	}
	if !containsString(card.NextActions, "已有在途工单 MO-CARD-D（processing）：先跟进该单，避免重复报修") {
		t.Fatalf("next_actions 缺在途单提示：%s", joined)
	}
	if !containsString(card.NextActions, "检查设备供电与网络链路；确认无法恢复后点击「报修」") {
		t.Fatalf("next_actions 缺离线处置建议：%s", joined)
	}
}

func TestBuildH5DeviceCardEmptySectionsAreArraysNotEmptyNull(t *testing.T) {
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{
		ResourceCode: "CAM-CARD-2", Name: "摄像机", ResourceType: "camera", Status: "online",
		Reachability: "reachable", Dom: "dom-a",
	}, mechops.LifecycleInService)
	svc := New(Options{Resources: res})
	card := svc.BuildH5DeviceCard(context.Background(), fieldScope(fieldUserID), cam)
	if card.FA != nil {
		t.Fatalf("无 FA 时 fa = %+v, want nil", card.FA)
	}
	if card.RecentOrders == nil || len(card.RecentOrders) != 0 {
		t.Fatalf("recent_orders = %#v, want 空数组", card.RecentOrders)
	}
	if card.Knowledge == nil || len(card.Knowledge) != 0 {
		t.Fatalf("knowledge = %#v, want 空数组", card.Knowledge)
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var view map[string]json.RawMessage
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"recent_orders", "knowledge", "next_actions"} {
		if string(view[key]) != "[]" && len(view[key]) == 0 {
			t.Errorf("%s 序列化为 %s, want JSON 数组", key, view[key])
		}
		if len(view[key]) > 0 && view[key][0] != '[' {
			t.Errorf("%s 序列化为 %s, want JSON 数组（不要 null）", key, view[key])
		}
	}
}

// --- DT-C-07 会话绑定终端 ---

type c2Issuer struct {
	last *H5Identity
}

func (f *c2Issuer) IssueH5Token(_ context.Context, id *H5Identity, _ int) (string, error) {
	cp := *id
	f.last = &cp
	return "tok", nil
}

func TestCreateH5SessionWithDeviceBindsDevice(t *testing.T) {
	ctx := context.Background()
	issuer := &c2Issuer{}
	id := &H5Identity{UserID: 42, UserName: "张三"}
	svc := New(Options{H5Identity: fakeH5Identity{id: id}, H5Issuer: issuer})

	out, err := svc.CreateH5SessionWithDevice(ctx, "code-1", "  device-abc  ")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if out.Identity.DeviceID != "device-abc" {
		t.Fatalf("session device = %q, want device-abc", out.Identity.DeviceID)
	}
	if issuer.last == nil || issuer.last.DeviceID != "device-abc" {
		t.Fatalf("签发器收到的 identity = %+v, want 带 device_id", issuer.last)
	}
	// 非法终端标识：空格/控制字符/超长 → 400 invalid，而不是塞进 JWT claim。
	for _, bad := range []string{"bad id", "bad\x00id", string(make([]byte, H5DeviceIDMaxLen+1))} {
		if _, err := svc.CreateH5SessionWithDevice(ctx, "code-1", bad); !errorsIsInvalid(err) {
			t.Fatalf("device %q: err = %v, want invalid", bad, err)
		}
	}
	// 老入口不绑定（兼容）。
	old, err := svc.CreateH5Session(ctx, "code-1")
	if err != nil {
		t.Fatalf("old create: %v", err)
	}
	if old.Identity.DeviceID != "" {
		t.Fatalf("未提供 device 时不该猜绑定：%q", old.Identity.DeviceID)
	}
}

func errorsIsInvalid(err error) bool { return err != nil && errors.Is(err, errs.ErrInvalid) }

// --- FR-506 partial 别名 ---

func TestCompatibilityAcceptsPRDPartialAlias(t *testing.T) {
	ctx := context.Background()
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-ALIAS-1", Name: "原型号", Unit: "个", Enabled: true})
	alt := master.addPart(&mechops.SparePart{PartCode: "SP-ALIAS-2", Name: "替代型号", Unit: "个", Enabled: true})
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	sub, err := svc.CreateSubstitute(ctx, Scope{UserID: 1}, part.ID, &SubstituteInput{
		AltPartID: alt.ID, Compatibility: "partial", Remark: "按 PRD 用词登记，需改接线",
	})
	if err != nil {
		t.Fatalf("compatibility=partial 必须被接受（PRD 用词），got %v", err)
	}
	if sub.Compatibility != mechops.CompatibilityAdapted {
		t.Fatalf("归一后 compatibility = %q, want %q", sub.Compatibility, mechops.CompatibilityAdapted)
	}
	// 读侧仍是既有规范值 adapted，旧数据无需迁移。
	rows, err := svc.ListSubstitutes(ctx, Scope{UserID: 1}, part.ID, DirectionOut)
	if err != nil || len(rows) != 1 || rows[0].Compatibility != mechops.CompatibilityAdapted {
		t.Fatalf("读侧 row = %+v, err = %v；既有 adapted 数据应可读", rows, err)
	}
	// PATCH 同样接受别名（大小写/空白归一）。
	patched := " PARTIAL "
	updated, err := svc.UpdateSubstitute(ctx, Scope{UserID: 1}, part.ID, sub.ID, SubstitutePatch{Compatibility: &patched})
	if err != nil {
		t.Fatalf("patch partial: %v", err)
	}
	if updated.Compatibility != mechops.CompatibilityAdapted {
		t.Fatalf("patch 后 = %q, want adapted", updated.Compatibility)
	}
	// 仍然拒绝闭集外的值。
	bad := "compatible"
	if _, err := svc.UpdateSubstitute(ctx, Scope{UserID: 1}, part.ID, sub.ID, SubstitutePatch{Compatibility: &bad}); !errorsIsInvalid(err) {
		t.Fatalf("未知兼容级别 err = %v, want invalid", err)
	}
}
