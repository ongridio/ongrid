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
			{ID: 11, ProfileID: 1, ResourceID: &cam.ID, EdgeID: 7, TargetKey: "cam-1", SpecOverrideJSON: "{}"},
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
	if edgeCfg.calls != 1 {
		t.Fatalf("开会话后下发次数 = %d, want 1（升档）", edgeCfg.calls)
	}
	if start.Dispatch == nil || start.Dispatch.Generation != 1 {
		t.Fatalf("升档 generation = %+v, want 1", start.Dispatch)
	}
	up := parseDispatchedSpec(t, edgeCfg.lastSpec)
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
	if edgeCfg.calls != 2 {
		t.Fatalf("结束会话后下发次数 = %d, want 2（恰好两次）", edgeCfg.calls)
	}
	if stop.Dispatch == nil || stop.Dispatch.Generation != 2 {
		t.Fatalf("回退 generation = %+v, want 2", stop.Dispatch)
	}
	down := parseDispatchedSpec(t, edgeCfg.lastSpec)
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
	if edgeCfg.calls != 2 {
		t.Fatalf("两次开会话后下发次数 = %d, want 2", edgeCfg.calls)
	}

	if _, err := svc.StopDeepDive(ctx, 7, a.Session.ID); err != nil {
		t.Fatalf("stop a: %v", err)
	}
	mid := parseDispatchedSpec(t, edgeCfg.lastSpec)
	if mid.Targets[0].IntervalSeconds != TierT2IntervalSeconds {
		t.Fatalf("关掉一个会话后 interval = %d, want %d（b 仍在深采）",
			mid.Targets[0].IntervalSeconds, TierT2IntervalSeconds)
	}

	if _, err := svc.StopDeepDive(ctx, 7, b.Session.ID); err != nil {
		t.Fatalf("stop b: %v", err)
	}
	final := parseDispatchedSpec(t, edgeCfg.lastSpec)
	if final.Targets[0].IntervalSeconds != 60 {
		t.Fatalf("两个会话都关掉后 interval = %d, want 60", final.Targets[0].IntervalSeconds)
	}
	// 每个会话一次开会话下发 + 一次关会话下发 = 4 次。
	if edgeCfg.calls != 4 {
		t.Fatalf("下发总次数 = %d, want 4", edgeCfg.calls)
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
	if edgeCfg.calls != 1 {
		t.Fatalf("下发次数 = %d, want 1", edgeCfg.calls)
	}

	// 未过期：扫描不应产生任何下发。
	if edges, err := svc.SweepExpiredDeepDives(ctx); err != nil || len(edges) != 0 {
		t.Fatalf("未过期时 sweep = %v / %v, want 空", edges, err)
	}
	if edgeCfg.calls != 1 {
		t.Fatalf("未过期时不该下发，calls = %d", edgeCfg.calls)
	}

	now = now.Add(2 * time.Minute)
	edges, err := svc.SweepExpiredDeepDives(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(edges) != 1 || edges[0] != 7 {
		t.Fatalf("sweep 返回 = %v, want [7]", edges)
	}
	if edgeCfg.calls != 2 {
		t.Fatalf("过期后下发次数 = %d, want 2", edgeCfg.calls)
	}
	if got := parseDispatchedSpec(t, edgeCfg.lastSpec).Targets[0].IntervalSeconds; got != 60 {
		t.Fatalf("过期回退后 interval = %d, want 60", got)
	}
}
