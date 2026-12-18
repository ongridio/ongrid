package mechops

// ---------------------------------------------------------------------------
// T-16 的两条追加验收（方案 §2.4.1）
//
//	1. 一次深采会话产生**恰好 2 次** generation 递增，回退后 interval 回到原值；
//	2. 并发两会话不互相踩踏。
//
// 这两条之所以要单独钉，是因为它们测的是"下发次数"，而次数错了不会报错：
// 多下发一次只是 Edge 多做一次全量重配，少下发一次只是档位没生效 —— 两种都
// 表现为"系统正常运行"，只有数 generation 才看得出来。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

type specTarget struct {
	ID              string `json:"id"`
	IntervalSeconds int    `json:"interval_seconds"`
	SuppressOverdue bool   `json:"suppress_overdue"`
}

type specDoc struct {
	Generation int64        `json:"generation"`
	Targets    []specTarget `json:"targets"`
}

func parseDispatchedSpec(t *testing.T, raw string) specDoc {
	t.Helper()
	var doc specDoc
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("spec 不是合法 JSON: %v\n%s", err, raw)
	}
	if len(doc.Targets) == 0 {
		t.Fatalf("spec.targets 为空，无法断言档位")
	}
	return doc
}

// deepDiveFixture 搭一台设备 + 一条挂在它上面的功能体，供深采会话覆盖。
func deepDiveFixture(t *testing.T) (*Service, *tierFakeCollect, *tierFakeEdgeConfig, uint64) {
	t.Helper()
	ctx := context.Background()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{ResourceCode: "CAM-1", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)

	faRepo := newFakeFaRepo()
	fa := &mechops.FunctionalAsset{
		FaCode: "FA-1", FaType: "tunnel", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "S1", SectionCode: "G3", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, RedundancyRulesJSON: "{}",
		MinRequired: 1, State: mechops.FaStateNormal, Enabled: true,
	}
	if err := faRepo.CreateFA(ctx, fa); err != nil {
		t.Fatalf("create fa: %v", err)
	}
	if err := faRepo.AddMember(ctx, &mechops.FaMember{FaID: fa.ID, ResourceID: cam.ID, MemberRole: "required"}); err != nil {
		t.Fatalf("add member: %v", err)
	}

	collect := &tierFakeCollect{
		profiles: map[uint64]*mechops.CollectProfile{
			// profile 默认 60s：深采要把它压到 5s，结束后必须回到 60s。
			1: {ID: 1, ProfileCode: "P1", AdapterKey: "snmp", Protocol: "snmp", IntervalSeconds: 60, SpecJSON: "{}"},
		},
		targets: []*mechops.CollectTarget{
			{ID: 11, Enabled: true, ProfileID: 1, ResourceID: &cam.ID, EdgeID: 7, TargetKey: "cam-1", SpecOverrideJSON: "{}"},
		},
	}
	edgeCfg := &tierFakeEdgeConfig{}
	svc := newTierService(collect, edgeCfg, res, faRepo)
	return svc, collect, edgeCfg, fa.ID
}

func TestDeepDiveSessionDrivesExactlyTwoDispatches(t *testing.T) {
	ctx := context.Background()
	svc, _, edgeCfg, faID := deepDiveFixture(t)

	start, err := svc.StartDeepDive(ctx, 7, []uint64{faID}, 30*time.Minute)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if start.Session == nil || start.Session.ID == "" {
		t.Fatalf("start 没有返回会话: %+v", start)
	}
	if edgeCfg.Calls() != 1 {
		t.Fatalf("开会话后下发次数 = %d, want 1（升档）", edgeCfg.Calls())
	}
	if start.Dispatch == nil || start.Dispatch.Generation != 1 {
		t.Fatalf("升档 generation = %+v, want 1", start.Dispatch)
	}
	up := parseDispatchedSpec(t, edgeCfg.LastSpec())
	if up.Targets[0].IntervalSeconds != TierT2IntervalSeconds {
		t.Fatalf("深采期 interval = %d, want %d", up.Targets[0].IntervalSeconds, TierT2IntervalSeconds)
	}
	if !up.Targets[0].SuppressOverdue {
		t.Fatalf("深采期 spec 未带 suppress_overdue：Edge 仍会按 2×interval 判采集过期")
	}

	stop, err := svc.StopDeepDive(ctx, 7, start.Session.ID)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if edgeCfg.Calls() != 2 {
		t.Fatalf("结束会话后下发次数 = %d, want 2（恰好两次）", edgeCfg.Calls())
	}
	if stop.Dispatch == nil || stop.Dispatch.Generation != 2 {
		t.Fatalf("回退 generation = %+v, want 2", stop.Dispatch)
	}
	down := parseDispatchedSpec(t, edgeCfg.LastSpec())
	if down.Targets[0].IntervalSeconds != 60 {
		t.Fatalf("结束后 interval = %d, want 60（回到 profile 原值）", down.Targets[0].IntervalSeconds)
	}
	if down.Targets[0].SuppressOverdue {
		t.Fatalf("结束后仍带 suppress_overdue：正常档位的采集过期判定被永久关掉了")
	}
}

// 两个会话同时开着：关掉其中一个不能让整条边掉回原档 —— 另一个还在排障。
// 这类 bug 在界面上表现为"另一个人的深采突然变慢了"，归因极难。
func TestConcurrentDeepDiveSessionsDoNotCollide(t *testing.T) {
	ctx := context.Background()
	svc, _, edgeCfg, faID := deepDiveFixture(t)

	a, err := svc.StartDeepDive(ctx, 7, []uint64{faID}, 30*time.Minute)
	if err != nil {
		t.Fatalf("start a: %v", err)
	}
	b, err := svc.StartDeepDive(ctx, 7, []uint64{faID}, 30*time.Minute)
	if err != nil {
		t.Fatalf("start b: %v", err)
	}
	if edgeCfg.Calls() != 2 {
		t.Fatalf("两次开会话后下发次数 = %d, want 2", edgeCfg.Calls())
	}

	if _, err := svc.StopDeepDive(ctx, 7, a.Session.ID); err != nil {
		t.Fatalf("stop a: %v", err)
	}
	mid := parseDispatchedSpec(t, edgeCfg.LastSpec())
	if mid.Targets[0].IntervalSeconds != TierT2IntervalSeconds {
		t.Fatalf("关掉一个会话后 interval = %d, want %d（b 仍在深采）",
			mid.Targets[0].IntervalSeconds, TierT2IntervalSeconds)
	}

	if _, err := svc.StopDeepDive(ctx, 7, b.Session.ID); err != nil {
		t.Fatalf("stop b: %v", err)
	}
	final := parseDispatchedSpec(t, edgeCfg.LastSpec())
	if final.Targets[0].IntervalSeconds != 60 {
		t.Fatalf("两个会话都关掉后 interval = %d, want 60", final.Targets[0].IntervalSeconds)
	}
	// 每个会话一次开会话下发 + 一次关会话下发 = 4 次。
	if edgeCfg.Calls() != 4 {
		t.Fatalf("下发总次数 = %d, want 4", edgeCfg.Calls())
	}
}

// ---------------------------------------------------------------------------
// T-16 的 HTTP 接线（FR-207 / 验收缺陷 P1-3）带来的三条新用例
//
// 三种入参解析、会话列表、按 id 结束 —— 都是新端点真正调到的 biz 方法。
// ---------------------------------------------------------------------------

// deepDiveResolveFixture 与 deepDiveFixture 同形，但额外返回设备 id，并把
// 设备的 edge_id 填上（edgeOfFA 要靠它反查"这个功能体在哪条边上"）。
func deepDiveResolveFixture(t *testing.T) (svc *Service, camID, faID uint64) {
	t.Helper()
	ctx := context.Background()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{
		ResourceCode: "CAM-9", ResourceType: "camera", Dom: "dom-a",
		EdgeID: uint64Ptr(7),
	}, mechops.LifecycleInService)

	faRepo := newFakeFaRepo()
	fa := &mechops.FunctionalAsset{
		FaCode: "FA-9", FaType: "tunnel", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "S1", SectionCode: "G3", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, RedundancyRulesJSON: "{}",
		MinRequired: 1, State: mechops.FaStateNormal, Enabled: true,
	}
	if err := faRepo.CreateFA(ctx, fa); err != nil {
		t.Fatalf("create fa: %v", err)
	}
	if err := faRepo.AddMember(ctx, &mechops.FaMember{FaID: fa.ID, ResourceID: cam.ID, MemberRole: "required"}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	collect := &tierFakeCollect{
		profiles: map[uint64]*mechops.CollectProfile{
			1: {ID: 1, ProfileCode: "P1", AdapterKey: "snmp", Protocol: "snmp", IntervalSeconds: 60, SpecJSON: "{}"},
		},
		targets: []*mechops.CollectTarget{
			{ID: 11, Enabled: true, ProfileID: 1, ResourceID: &cam.ID, EdgeID: 7, TargetKey: "cam-9", SpecOverrideJSON: "{}"},
		},
	}
	return newTierService(collect, &tierFakeEdgeConfig{}, res, faRepo), cam.ID, fa.ID
}

// TestResolveDeepDiveTargetAcceptsFaOrResourceAndResolvesTheEdge：
// fa_id 与 resource_id 两种入参都要落到同一对 (edge, fa)。
func TestResolveDeepDiveTargetAcceptsFaOrResourceAndResolvesTheEdge(t *testing.T) {
	ctx := context.Background()
	svc, camID, faID := deepDiveResolveFixture(t)
	all := Scope{IsSuperuser: true}

	byFa, err := svc.ResolveDeepDiveTarget(ctx, all, 0, []uint64{faID}, 0)
	if err != nil {
		t.Fatalf("按 fa_id 解析: %v", err)
	}
	if byFa.EdgeID != 7 || len(byFa.FaIDs) != 1 || byFa.FaIDs[0] != faID {
		t.Fatalf("按 fa_id 解析 = %+v，want edge 7 / fa %d", byFa, faID)
	}

	byRes, err := svc.ResolveDeepDiveTarget(ctx, all, 0, nil, camID)
	if err != nil {
		t.Fatalf("按 resource_id 解析: %v", err)
	}
	if byRes.EdgeID != byFa.EdgeID || len(byRes.FaIDs) != 1 || byRes.FaIDs[0] != faID {
		t.Fatalf("按 resource_id 解析 = %+v，want 与按 fa_id 同一对 (%d, [%d])", byRes, byFa.EdgeID, faID)
	}

	// 什么都不给 → 400（会话必须点名至少一个功能体）。
	if _, err := svc.ResolveDeepDiveTarget(ctx, all, 7, nil, 0); err == nil {
		t.Fatal("既没有 fa_id 也没有 resource_id 时应报错")
	}

	// 跨中心 → 403。
	other := Scope{Domains: []string{"dom-b"}}
	if _, err := svc.ResolveDeepDiveTarget(ctx, other, 0, []uint64{faID}, 0); err == nil {
		t.Fatal("跨中心开深采应该被 403 拦住")
	}
}

// TestResolveDeepDiveTargetRejectsResourceOutsideAnyFA：
// 会话是 FA 级的 —— 不属于任何功能体的设备不能开深采（否则等于给它自己开 5 秒档）。
func TestResolveDeepDiveTargetRejectsResourceOutsideAnyFA(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	lonely := res.add(&mechops.Resource{
		ResourceCode: "CAM-LONE", ResourceType: "camera", Dom: "dom-a", EdgeID: uint64Ptr(7),
	}, mechops.LifecycleInService)
	svc := newTierService(&tierFakeCollect{}, &tierFakeEdgeConfig{}, res, newFakeFaRepo())

	if _, err := svc.ResolveDeepDiveTarget(ctx, Scope{IsSuperuser: true}, 0, nil, lonely.ID); err == nil {
		t.Fatal("不属于任何功能体的设备应该被拒（会话是 FA 级的）")
	}
}

// TestListAndStopDeepDiveByID：会话列表能列出来，按 id 结束不必再传 edge。
func TestListAndStopDeepDiveByID(t *testing.T) {
	ctx := context.Background()
	svc, _, edgeCfg, faID := deepDiveFixture(t)

	if list, err := svc.ListDeepDiveSessions(nil); err != nil || len(list) != 0 {
		t.Fatalf("空库会话列表 = %v / %v，want 空", list, err)
	}

	start, err := svc.StartDeepDive(ctx, 7, []uint64{faID}, 30*time.Minute)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	list, err := svc.ListDeepDiveSessions(nil)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].ID != start.Session.ID || list[0].EdgeID != 7 {
		t.Fatalf("会话列表 = %+v，want 一条 (%s, edge 7)", list, start.Session.ID)
	}
	// 按 edge 过滤：不在那条边上的边号查不到它。
	otherEdge := uint64(99)
	if filtered, err := svc.ListDeepDiveSessions(&otherEdge); err != nil || len(filtered) != 0 {
		t.Fatalf("按别的 edge 过滤 = %v / %v，want 空", filtered, err)
	}
	edge7 := uint64(7)
	if filtered, err := svc.ListDeepDiveSessions(&edge7); err != nil || len(filtered) != 1 {
		t.Fatalf("按 edge 7 过滤 = %v / %v，want 1 条", filtered, err)
	}

	// 按 id 结束：不需要调用方知道 edge（EdgeID 从会话里取）。
	if _, err := svc.StopDeepDiveByID(ctx, start.Session.ID, 0); err != nil {
		t.Fatalf("stop by id: %v", err)
	}
	if edgeCfg.Calls() != 2 {
		t.Fatalf("下发次数 = %d，want 2（开 + 关）", edgeCfg.Calls())
	}
	if list, _ := svc.ListDeepDiveSessions(nil); len(list) != 0 {
		t.Fatalf("结束之后会话列表 = %+v，want 空", list)
	}

	// 再结束一次（连点两次"结束"）：不报错、也不再多下发一次。
	if _, err := svc.StopDeepDiveByID(ctx, start.Session.ID, 0); err != nil {
		t.Fatalf("重复结束应该幂等: %v", err)
	}
	if edgeCfg.Calls() != 2 {
		t.Fatalf("重复结束产生了额外的下发，calls = %d", edgeCfg.Calls())
	}
}

// TestDeepDiveSweepLoopReclaimsExpiredSession：worker 循环真的会回收（P1-3 的
// "无到期回收 worker"那一半）。用 short interval 驱动一拍即可。
func TestDeepDiveSweepLoopReclaimsExpiredSession(t *testing.T) {
	ctx := context.Background()
	svc, _, edgeCfg, faID := deepDiveFixture(t)

	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	svc.t2 = NewT2SessionStore(func() time.Time { return now })
	if _, err := svc.StartDeepDive(ctx, 7, []uint64{faID}, time.Minute); err != nil {
		t.Fatalf("start: %v", err)
	}
	if edgeCfg.Calls() != 1 {
		t.Fatalf("下发次数 = %d，want 1", edgeCfg.Calls())
	}

	// 把时钟推过 TTL：循环的第一拍就该拿到这个过期会话并回退档位。
	now = now.Add(2 * time.Minute)
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.RunDeepDiveSweepLoop(loopCtx, time.Millisecond) }()

	deadline := time.Now().Add(2 * time.Second)
	for edgeCfg.Calls() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("循环必须把取消当正常退出: %v", err)
	}
	// 这里用 Snapshot 一次取齐（计数 + 最后一次 spec 必须自洽）：goroutine 已经
	// 退出、happens-before 成立，但读点统一走访问器 —— 下一个复制这行的人不一定
	// 在退出之后。
	calls, _, spec := edgeCfg.Snapshot()
	if calls != 2 {
		t.Fatalf("到期回收没有下发，calls = %d（want 2）", calls)
	}
	if got := parseDispatchedSpec(t, spec).Targets[0].IntervalSeconds; got != 60 {
		t.Fatalf("到期回退后 interval = %d，want 60", got)
	}
}

// 过期也要回退：会话 TTL 到了但没人点"结束"，Edge 不能一直 5 秒采下去。
func TestSweepExpiredDeepDivesRestoresTier(t *testing.T) {
	ctx := context.Background()
	svc, _, edgeCfg, faID := deepDiveFixture(t)

	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	svc.t2 = NewT2SessionStore(func() time.Time { return now })

	if _, err := svc.StartDeepDive(ctx, 7, []uint64{faID}, time.Minute); err != nil {
		t.Fatalf("start: %v", err)
	}
	if edgeCfg.Calls() != 1 {
		t.Fatalf("下发次数 = %d, want 1", edgeCfg.Calls())
	}

	// 未过期：扫描不应产生任何下发。
	if edges, err := svc.SweepExpiredDeepDives(ctx); err != nil || len(edges) != 0 {
		t.Fatalf("未过期时 sweep = %v / %v, want 空", edges, err)
	}
	if edgeCfg.Calls() != 1 {
		t.Fatalf("未过期时不该下发，calls = %d", edgeCfg.Calls())
	}

	now = now.Add(2 * time.Minute)
	edges, err := svc.SweepExpiredDeepDives(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(edges) != 1 || edges[0] != 7 {
		t.Fatalf("sweep 返回 = %v, want [7]", edges)
	}
	if edgeCfg.Calls() != 2 {
		t.Fatalf("过期后下发次数 = %d, want 2", edgeCfg.Calls())
	}
	if got := parseDispatchedSpec(t, edgeCfg.LastSpec()).Targets[0].IntervalSeconds; got != 60 {
		t.Fatalf("过期回退后 interval = %d, want 60", got)
	}
}
