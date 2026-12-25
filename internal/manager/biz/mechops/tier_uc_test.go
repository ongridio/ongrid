package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// T-15 第一步的最小闭环：分档判定的纯函数。
//
// 用 2~3 个真实的资源形态验证「T1 由 criticality>=4 或类型白名单派生」以及
// 优先级（T2 会话 > FA 覆盖 > 类型/关键度 > T0）。
// ---------------------------------------------------------------------------

func tierOf(code, resourceType string) *mechops.Resource {
	return &mechops.Resource{ResourceCode: code, ResourceType: resourceType}
}

func TestClassifyTierCriticalityDerivesT1(t *testing.T) {
	// lane_device 不在白名单里：只能靠关键度抬升。
	res := tierOf("LANE-CTRL-1", "lane_device")

	low := ClassifyTier(TierInput{Resource: res, FaCriticality: 3})
	if low.Tier != TierT0 || low.Reason != TierReasonDefault {
		t.Fatalf("criticality=3 → %s/%s, want T0/default", low.Tier, low.Reason)
	}
	if low.IntervalSeconds != TierT0IntervalSeconds {
		t.Fatalf("T0 interval = %d, want %d", low.IntervalSeconds, TierT0IntervalSeconds)
	}

	high := ClassifyTier(TierInput{Resource: res, FaCriticality: TierT1Criticality})
	if high.Tier != TierT1 || high.Reason != TierReasonCriticality {
		t.Fatalf("criticality=4 → %s/%s, want T1/criticality", high.Tier, high.Reason)
	}
	if high.IntervalSeconds != TierT1IntervalSeconds {
		t.Fatalf("T1 interval = %d, want %d", high.IntervalSeconds, TierT1IntervalSeconds)
	}

	// 边界：4 是「>=」，3 不是。这条能杀掉把 >= 写成 > 的改动。
	if ClassifyTier(TierInput{Resource: res, FaCriticality: 3}).Tier == TierT1 {
		t.Fatal("criticality=3 被判成 T1，门槛写错了")
	}
}

func TestClassifyTierTypeWhitelistDerivesT1(t *testing.T) {
	// 摄像机不属于任何功能体（criticality 0），但类型本身就要 60 秒。
	cam := ClassifyTier(TierInput{Resource: tierOf("CAM-1", "camera")})
	if cam.Tier != TierT1 || cam.Reason != TierReasonTypeWhitelist {
		t.Fatalf("camera → %s/%s, want T1/type_whitelist", cam.Tier, cam.Reason)
	}
	// 依据必须能说出来（预览要展示给运营）。
	if cam.Detail == "" {
		t.Fatal("白名单命中却没有说明依据")
	}

	// 不在白名单、也不在关键功能体里 → T0。
	env := ClassifyTier(TierInput{Resource: tierOf("TH-1", "datacenter_env")})
	if env.Tier != TierT0 {
		t.Fatalf("datacenter_env → %s, want T0", env.Tier)
	}
}

func TestClassifyTierPrecedence(t *testing.T) {
	// 同一个资源，四种输入同时具备：会话 > FA 覆盖 > 关键度 > 白名单。
	cam := tierOf("CAM-2", "camera") // 白名单命中 → 本来 T1

	if got := ClassifyTier(TierInput{Resource: cam, FaCriticality: 5, FaOverride: TierT0}); got.Tier != TierT0 || got.Reason != TierReasonFAOverride {
		t.Fatalf("FA 覆盖 T0 → %s/%s, want T0/fa_override", got.Tier, got.Reason)
	}
	if got := ClassifyTier(TierInput{Resource: cam, FaCriticality: 5, FaOverride: TierT0, T2SessionActive: true}); got.Tier != TierT2 || got.Reason != TierReasonSession {
		t.Fatalf("T2 会话 → %s/%s, want T2/t2_session（会话压过 FA 覆盖）", got.Tier, got.Reason)
	}
	if got := ClassifyTier(TierInput{Resource: cam, FaCriticality: 5}); got.Reason != TierReasonCriticality {
		t.Fatalf("关键度与白名单同时命中时 reason = %s, want criticality（先判关键度）", got.Reason)
	}
}

func TestClassifyTierT2Session(t *testing.T) {
	got := ClassifyTier(TierInput{Resource: tierOf("SRV-1", "server"), T2SessionActive: true})
	if got.Tier != TierT2 {
		t.Fatalf("会话中 → %s, want T2", got.Tier)
	}
	if got.IntervalSeconds != TierT2IntervalSeconds {
		t.Fatalf("T2 interval = %d, want %d", got.IntervalSeconds, TierT2IntervalSeconds)
	}
}

func TestClassifyTierIgnoresGarbageOverride(t *testing.T) {
	// 拼错的覆盖值不许把设备推成深采：回落既有规则。
	for _, bad := range []string{"", " ", "T3", "t9", "深采"} {
		got := ClassifyTier(TierInput{Resource: tierOf("SRV-2", "server"), FaOverride: bad})
		if got.Tier != TierT0 || got.Reason != TierReasonDefault {
			t.Fatalf("override=%q → %s/%s, want T0/default（无法识别的覆盖值必须忽略）",
				bad, got.Tier, got.Reason)
		}
	}
	// 大小写与空白要能被接受（运营手填的常见形态）。
	for raw, want := range map[string]string{"t1": TierT1, " T0 ": TierT0, "t2": TierT2} {
		if got := ClassifyTier(TierInput{Resource: tierOf("SRV-3", "server"), FaOverride: raw}); got.Tier != want {
			t.Fatalf("override=%q → %s, want %s", raw, got.Tier, want)
		}
	}
}

// ---------------------------------------------------------------------------
// 下发侧：generation 递增、行数不变、spec 里带出档位周期
// ---------------------------------------------------------------------------

type tierFakeCollect struct {
	CollectRepo
	profiles map[uint64]*mechops.CollectProfile
	targets  []*mechops.CollectTarget
	lastGen  int64
	tierHits int
}

func (f *tierFakeCollect) TargetsByEdge(_ context.Context, edgeID uint64) ([]*mechops.CollectTarget, error) {
	out := make([]*mechops.CollectTarget, 0, len(f.targets))
	for _, t := range f.targets {
		if t.EdgeID == edgeID && t.DeleteMarker == 0 {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *tierFakeCollect) GetProfile(_ context.Context, id uint64) (*mechops.CollectProfile, error) {
	p, ok := f.profiles[id]
	if !ok {
		return nil, errs.ErrNotFound
	}
	return p, nil
}

func (f *tierFakeCollect) MarkDispatched(_ context.Context, _ uint64, generation int64) error {
	f.lastGen = generation
	// 与 store 实现同语义：只 UPDATE 既有行，不新增。
	for _, t := range f.targets {
		t.Generation = generation
	}
	return nil
}

// CreateTarget 只为了让「下发不得新增行」这条变异有意义：如果实现改成 INSERT，
// 这里就会真的多出一行，用例立刻数得出来。
func (f *tierFakeCollect) CreateTarget(_ context.Context, t *mechops.CollectTarget) error {
	t.ID = uint64(1000 + len(f.targets))
	f.targets = append(f.targets, t)
	return nil
}

func (f *tierFakeCollect) UpdateTargetTier(_ context.Context, targetID uint64, tier string, intervalSeconds int) error {
	f.tierHits++
	for _, t := range f.targets {
		if t.ID != targetID {
			continue
		}
		override := map[string]any{}
		if t.SpecOverrideJSON != "" {
			_ = json.Unmarshal([]byte(t.SpecOverrideJSON), &override)
		}
		override["tier"] = tier
		override["interval_seconds"] = intervalSeconds
		raw, _ := json.Marshal(override)
		t.SpecOverrideJSON = string(raw)
	}
	return nil
}

// tierFakeEdgeConfig 记录"下发了几次 / 最后一次的 generation 与 spec"。
//
// ⚠️ **带锁**：`Dispatch` 会被后台 goroutine 调用（`RunDeepDiveSweepLoop` 的
// 到期回收那一拍），而用例在主 goroutine 里读计数与 spec —— 裸字段就是一处
// DATA RACE（`-race` 在 `TestDeepDiveSweepLoopReclaimsExpiredSession` 上报的就是
// 它）。所有访问都必须走下面的访问器：`Calls()` / `Snapshot()` /
// `LastSpec()`。改这个替身时**不要**再把字段拿出来直接读。
type tierFakeEdgeConfig struct {
	mu       sync.Mutex
	calls    int
	lastGen  int64
	lastSpec string
}

func (f *tierFakeEdgeConfig) Dispatch(_ context.Context, _ uint64, generation int64, specJSON string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastGen = generation
	f.lastSpec = specJSON
	return nil
}

// Calls 返回下发次数（跨 goroutine 读点的唯一合法入口）。
func (f *tierFakeEdgeConfig) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// LastSpec 返回最后一次下发的 spec（没下发过时是空串）。
//
// 单独给一个按值的访问器是为了让 `parseDispatchedSpec(t, edgeCfg.LastSpec())`
// 这类读点保持一行：即使 goroutine 已经退出（happens-before 成立），也不留
// "顺手直接读字段"的先例 —— 下一个复制这行的人不一定在 goroutine 退出之后。
func (f *tierFakeEdgeConfig) LastSpec() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastSpec
}

// Snapshot 一次取齐三个字段（同一把锁下的自洽快照）。
func (f *tierFakeEdgeConfig) Snapshot() (calls int, lastGen int64, lastSpec string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.lastGen, f.lastSpec
}

func (f *tierFakeEdgeConfig) StageCredentials(context.Context, uint64, int64, map[string]string) error {
	return nil
}

func newTierService(collect *tierFakeCollect, edgeCfg *tierFakeEdgeConfig, resources *fakeResourceRepo, fa *fakeFaRepo) *Service {
	return New(Options{
		Collect: collect, EdgeConfig: edgeCfg, Resources: resources, FA: fa,
		Config: Config{MaxTargetsPerEdge: 100},
	})
}

// TestApplyEdgeTiersBumpsGenerationWithoutNewRows 覆盖「重复下发 generation+1
// 不新增行」：两次应用之后 target 数量不变，generation 依次 1、2。
func TestApplyEdgeTiersBumpsGenerationWithoutNewRows(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{ResourceCode: "CAM-1", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	env := res.add(&mechops.Resource{ResourceCode: "TH-1", ResourceType: "datacenter_env", Dom: "dom-a"}, mechops.LifecycleInService)

	collect := &tierFakeCollect{
		profiles: map[uint64]*mechops.CollectProfile{
			1: {ID: 1, ProfileCode: "P1", AdapterKey: "snmp", Protocol: "snmp", IntervalSeconds: 60, SpecJSON: "{}"},
		},
		targets: []*mechops.CollectTarget{
			{ID: 11, Enabled: true, ProfileID: 1, ResourceID: &cam.ID, EdgeID: 7, TargetKey: "cam-1", SpecOverrideJSON: "{}"},
			{ID: 12, Enabled: true, ProfileID: 1, ResourceID: &env.ID, EdgeID: 7, TargetKey: "th-1", SpecOverrideJSON: "{}"},
		},
	}
	edgeCfg := &tierFakeEdgeConfig{}
	svc := newTierService(collect, edgeCfg, res, newFakeFaRepo())

	for i := 1; i <= 2; i++ {
		out, err := svc.ApplyEdgeTiers(ctx, 7, 0)
		if err != nil {
			t.Fatalf("apply #%d: %v", i, err)
		}
		if out.Generation != int64(i) {
			t.Fatalf("第 %d 次下发 generation = %d, want %d", i, out.Generation, i)
		}
		if len(collect.targets) != 2 {
			t.Fatalf("第 %d 次下发后 target 行数 = %d, want 2（下发不得新增行）", i, len(collect.targets))
		}
	}
	if collect.tierHits != 4 {
		t.Fatalf("分档写入次数 = %d, want 4（两次下发 × 两台）", collect.tierHits)
	}
}

// TestDispatchSpecCarriesTierInterval 覆盖「三档配置生效」：编译出来的 spec 里
// 每台设备的 interval_seconds 来自档位，而不是 profile 的默认值。
func TestDispatchSpecCarriesTierInterval(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{ResourceCode: "CAM-1", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	env := res.add(&mechops.Resource{ResourceCode: "TH-1", ResourceType: "datacenter_env", Dom: "dom-a"}, mechops.LifecycleInService)

	collect := &tierFakeCollect{
		profiles: map[uint64]*mechops.CollectProfile{
			// profile 默认 60s；T0 的设备必须被压到 120s，否则档位没生效。
			1: {ID: 1, ProfileCode: "P1", AdapterKey: "snmp", Protocol: "snmp", IntervalSeconds: 60, SpecJSON: "{}"},
		},
		targets: []*mechops.CollectTarget{
			{ID: 11, Enabled: true, ProfileID: 1, ResourceID: &cam.ID, EdgeID: 7, TargetKey: "cam-1", SpecOverrideJSON: "{}"},
			{ID: 12, Enabled: true, ProfileID: 1, ResourceID: &env.ID, EdgeID: 7, TargetKey: "th-1", SpecOverrideJSON: "{}"},
		},
	}
	edgeCfg := &tierFakeEdgeConfig{}
	svc := newTierService(collect, edgeCfg, res, newFakeFaRepo())

	if _, err := svc.ApplyEdgeTiers(ctx, 7, 0); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if edgeCfg.Calls() != 1 {
		t.Fatalf("EdgeConfig.Dispatch 调了 %d 次, want 1", edgeCfg.Calls())
	}

	var spec struct {
		Generation int64 `json:"generation"`
		Targets    []struct {
			ID              string         `json:"id"`
			IntervalSeconds int            `json:"interval_seconds"`
			Spec            map[string]any `json:"spec"`
		} `json:"targets"`
	}
	if err := json.Unmarshal([]byte(edgeCfg.LastSpec()), &spec); err != nil {
		t.Fatalf("spec 不是合法 JSON: %v", err)
	}
	byID := map[string]int{}
	for _, tg := range spec.Targets {
		byID[tg.ID] = tg.IntervalSeconds
		// 档位键不能漏进 Edge 的适配器参数对象。
		if _, leaked := tg.Spec["tier"]; leaked {
			t.Fatalf("target %s 的 spec 里出现了 tier 键", tg.ID)
		}
	}
	if byID["cam-1"] != TierT1IntervalSeconds {
		t.Fatalf("camera 的 interval = %d, want %d（T1）", byID["cam-1"], TierT1IntervalSeconds)
	}
	if byID["th-1"] != TierT0IntervalSeconds {
		t.Fatalf("datacenter_env 的 interval = %d, want %d（T0），说明档位没覆盖 profile 默认值",
			byID["th-1"], TierT0IntervalSeconds)
	}
	if spec.Generation != 1 {
		t.Fatalf("spec.generation = %d, want 1", spec.Generation)
	}
}

// ---------------------------------------------------------------------------
// FA 级覆盖（functional_assets.collect_tier_override）
// ---------------------------------------------------------------------------

func TestFATierOverrideWinsAndCanBeCleared(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{ResourceCode: "CAM-OV", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)

	fa := newFakeFaRepo()
	parent := &mechops.FunctionalAsset{
		FaCode: "FA-OV", FaType: "video_point", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, MinRequired: 1,
		State: mechops.FaStateUnknown, Enabled: true,
	}
	if err := fa.CreateFA(ctx, parent); err != nil {
		t.Fatalf("create fa: %v", err)
	}
	if err := fa.AddMember(ctx, &mechops.FaMember{
		FaID: parent.ID, ResourceID: cam.ID, MemberRole: mechops.FaMemberRequired, Weight: 1,
	}); err != nil {
		t.Fatalf("add member: %v", err)
	}

	collect := &tierFakeCollect{
		profiles: map[uint64]*mechops.CollectProfile{
			1: {ID: 1, ProfileCode: "P1", AdapterKey: "snmp", Protocol: "snmp", IntervalSeconds: 60, SpecJSON: "{}"},
		},
		targets: []*mechops.CollectTarget{
			{ID: 11, Enabled: true, ProfileID: 1, ResourceID: &cam.ID, EdgeID: 7, TargetKey: "cam-ov", SpecOverrideJSON: "{}"},
		},
	}
	svc := newTierService(collect, &tierFakeEdgeConfig{}, res, fa)

	// 无覆盖时：camera 走白名单 → T1。
	preview, err := svc.PreviewCollectTiers(ctx, superScope(), TierPreviewQuery{})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Rows[0].Tier != TierT1 {
		t.Fatalf("无覆盖时 = %s, want T1（camera 白名单）", preview.Rows[0].Tier)
	}

	// 设 T0 覆盖 → 该 FA 的成员降到 T0，而且 reason 指向覆盖。
	if _, err := svc.UpdateFA(ctx, superScope(), parent.ID, &mechops.FunctionalAsset{CollectTierOverride: TierT0}); err != nil {
		t.Fatalf("set override: %v", err)
	}
	preview, err = svc.PreviewCollectTiers(ctx, superScope(), TierPreviewQuery{})
	if err != nil {
		t.Fatalf("preview after override: %v", err)
	}
	if preview.Rows[0].Tier != TierT0 || preview.Rows[0].Reason != TierReasonFAOverride {
		t.Fatalf("覆盖后 = %s/%s, want T0/fa_override", preview.Rows[0].Tier, preview.Rows[0].Reason)
	}

	// 下发侧同样生效：spec 里这台设备必须是 120s。
	edgeCfg := &tierFakeEdgeConfig{}
	svc.dep.EdgeConfig = edgeCfg
	if _, err := svc.ApplyEdgeTiers(ctx, 7, 0); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !strings.Contains(edgeCfg.LastSpec(), `"interval_seconds":120`) {
		t.Fatalf("覆盖后 spec 里没有 120s 周期：%s", edgeCfg.LastSpec())
	}

	// 清空覆盖（'auto'）→ 回落白名单 T1。
	if _, err := svc.UpdateFA(ctx, superScope(), parent.ID, &mechops.FunctionalAsset{CollectTierOverride: "auto"}); err != nil {
		t.Fatalf("clear override: %v", err)
	}
	preview, err = svc.PreviewCollectTiers(ctx, superScope(), TierPreviewQuery{})
	if err != nil {
		t.Fatalf("preview after clear: %v", err)
	}
	if preview.Rows[0].Tier != TierT1 || preview.Rows[0].Reason != TierReasonTypeWhitelist {
		t.Fatalf("清空后 = %s/%s, want T1/type_whitelist（回落全局规则）",
			preview.Rows[0].Tier, preview.Rows[0].Reason)
	}
}

func TestFATierOverrideRejectsGarbageAtWriteTime(t *testing.T) {
	ctx := context.Background()
	fa := newFakeFaRepo()
	parent := &mechops.FunctionalAsset{
		FaCode: "FA-BAD", FaType: "video_point", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, MinRequired: 1,
		State: mechops.FaStateUnknown, Enabled: true,
	}
	if err := fa.CreateFA(ctx, parent); err != nil {
		t.Fatalf("create fa: %v", err)
	}
	svc := New(Options{FA: fa})
	if _, err := svc.UpdateFA(ctx, superScope(), parent.ID, &mechops.FunctionalAsset{CollectTierOverride: "T9"}); err != nil {
		t.Fatalf("非法覆盖不该报错（配置脏值不能让采集停摆）：%v", err)
	}
	got, err := fa.GetFA(ctx, parent.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CollectTierOverride != "" {
		t.Fatalf("非法覆盖被存成 %q, want 空串", got.CollectTierOverride)
	}
}

// TestFACollectTierOverrideClearedByExplicitEmptyString 钉住 47 r21 复验 N2：
// PATCH 里显式带 "collect_tier_override": "" 必须清掉覆盖；请求省略该键时
// （UpdateFA 传空串）则保留现值。
func TestFACollectTierOverrideClearedByExplicitEmptyString(t *testing.T) {
	ctx := context.Background()
	fa := newFakeFaRepo()
	parent := &mechops.FunctionalAsset{
		FaCode: "FA-CLR", FaType: "video_point", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, MinRequired: 1,
		State: mechops.FaStateUnknown, Enabled: true,
	}
	if err := fa.CreateFA(ctx, parent); err != nil {
		t.Fatalf("create fa: %v", err)
	}
	svc := New(Options{FA: fa})

	// 先设 T0 覆盖。
	if _, err := svc.UpdateFAWithPresence(ctx, superScope(), parent.ID,
		&mechops.FunctionalAsset{CollectTierOverride: TierT0}, true); err != nil {
		t.Fatalf("set override: %v", err)
	}
	got, err := fa.GetFA(ctx, parent.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CollectTierOverride != TierT0 {
		t.Fatalf("collect_tier_override = %q, want %q", got.CollectTierOverride, TierT0)
	}

	// 省略该字段（普通 UpdateFA 传空串）→ 保持 T0。
	if _, err := svc.UpdateFA(ctx, superScope(), parent.ID,
		&mechops.FunctionalAsset{MinRequired: 1}); err != nil {
		t.Fatalf("patch other field: %v", err)
	}
	got, err = fa.GetFA(ctx, parent.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CollectTierOverride != TierT0 {
		t.Fatalf("省略字段却改了覆盖：%q, want %q", got.CollectTierOverride, TierT0)
	}

	// 显式空串 → 清掉覆盖。
	if _, err := svc.UpdateFAWithPresence(ctx, superScope(), parent.ID,
		&mechops.FunctionalAsset{CollectTierOverride: ""}, true); err != nil {
		t.Fatalf("clear override: %v", err)
	}
	got, err = fa.GetFA(ctx, parent.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CollectTierOverride != "" {
		t.Fatalf("显式空串没清掉覆盖：%q（N2）", got.CollectTierOverride)
	}
}

// ---------------------------------------------------------------------------
// T2 深采会话（T2SessionStore）
//
// 七条验收里跟会话有关的五条：≤5、过期释放、过期后不再抬档、只有列出的 FA
// 被抬档、并发不 panic 不超限。
// ---------------------------------------------------------------------------

func TestT2SessionStoreLimitPerEdge(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	store := NewT2SessionStore(func() time.Time { return now })

	for i := 0; i < MaxT2SessionsPerEdge; i++ {
		if _, err := store.Create(7, []uint64{1}, time.Hour); err != nil {
			t.Fatalf("第 %d 个会话创建失败：%v", i+1, err)
		}
	}
	_, err := store.Create(7, []uint64{1}, time.Hour)
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("第 6 个会话返回 %v, want errs.ErrConflict（PRD：≤5 会话/Edge）", err)
	}
	// 另一条 Edge 不受影响。
	if _, err := store.Create(8, []uint64{1}, time.Hour); err != nil {
		t.Fatalf("另一条 Edge 被误拦：%v", err)
	}
}

func TestT2SessionRequiresAtLeastOneFA(t *testing.T) {
	store := NewT2SessionStore(nil)
	// 空 FaIDs 等于"整条边深采"，与 FA 级语义矛盾 —— 直接拒。
	if _, err := store.Create(7, nil, time.Hour); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("空 FaIDs 返回 %v, want invalid", err)
	}
}

func TestT2SessionStoreExpiryFreesSlot(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	store := NewT2SessionStore(func() time.Time { return now })

	for i := 0; i < MaxT2SessionsPerEdge; i++ {
		if _, err := store.Create(7, []uint64{1}, time.Minute); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	// 时间推到 2 小时后：会话全部过期，名额自动释放（惰性清理）。
	now = now.Add(2 * time.Hour)
	if _, err := store.Create(7, []uint64{1}, time.Hour); err != nil {
		t.Fatalf("过期会话没有释放名额：%v", err)
	}
	if got := store.ActiveFor(7); len(got) != 1 {
		t.Fatalf("清理后活跃会话 = %d, want 1", len(got))
	}
}

// TestT2SessionOnlyBumpsListedFAs 是「会话是 FA 级不是 Edge 级」的守卫：
// 同一台 Edge 上两个 FA，会话只点名其中一个，另一个必须保持原档。
func TestT2SessionOnlyBumpsListedFAs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	res := newFakeResourceRepo()
	// 两台 datacenter_env：不建模时都是 T0；只有被会话点名的那个 FA 才该变 T2。
	thA := res.add(&mechops.Resource{ResourceCode: "TH-A", ResourceType: "datacenter_env", Dom: "dom-a"}, mechops.LifecycleInService)
	thB := res.add(&mechops.Resource{ResourceCode: "TH-B", ResourceType: "datacenter_env", Dom: "dom-a"}, mechops.LifecycleInService)

	fa := newFakeFaRepo()
	faA := &mechops.FunctionalAsset{
		FaCode: "FA-A", FaType: "comm_station", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, MinRequired: 1,
		State: mechops.FaStateUnknown, Enabled: true,
	}
	faB := &mechops.FunctionalAsset{
		FaCode: "FA-B", FaType: "comm_station", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, MinRequired: 1,
		State: mechops.FaStateUnknown, Enabled: true,
	}
	for _, f := range []*mechops.FunctionalAsset{faA, faB} {
		if err := fa.CreateFA(ctx, f); err != nil {
			t.Fatalf("create fa: %v", err)
		}
	}
	if err := fa.AddMember(ctx, &mechops.FaMember{FaID: faA.ID, ResourceID: thA.ID, MemberRole: mechops.FaMemberRequired, Weight: 1}); err != nil {
		t.Fatalf("add member A: %v", err)
	}
	if err := fa.AddMember(ctx, &mechops.FaMember{FaID: faB.ID, ResourceID: thB.ID, MemberRole: mechops.FaMemberRequired, Weight: 1}); err != nil {
		t.Fatalf("add member B: %v", err)
	}

	collect := &tierFakeCollect{
		profiles: map[uint64]*mechops.CollectProfile{
			1: {ID: 1, ProfileCode: "P1", AdapterKey: "snmp", Protocol: "snmp", IntervalSeconds: 60, SpecJSON: "{}"},
		},
		targets: []*mechops.CollectTarget{
			{ID: 11, Enabled: true, ProfileID: 1, ResourceID: &thA.ID, EdgeID: 7, TargetKey: "th-a", SpecOverrideJSON: "{}"},
			{ID: 12, Enabled: true, ProfileID: 1, ResourceID: &thB.ID, EdgeID: 7, TargetKey: "th-b", SpecOverrideJSON: "{}"},
		},
	}
	svc := newTierService(collect, &tierFakeEdgeConfig{}, res, fa)
	svc.t2 = NewT2SessionStore(func() time.Time { return now })

	if _, err := svc.t2.Create(7, []uint64{faA.ID}, time.Hour); err != nil {
		t.Fatalf("create session: %v", err)
	}

	preview, err := svc.PreviewCollectTiers(ctx, superScope(), TierPreviewQuery{EdgeID: 7})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	byCode := map[string]TierPreviewRow{}
	for _, row := range preview.Rows {
		byCode[row.ResourceCode] = row
	}
	if got := byCode["TH-A"]; got.Tier != TierT2 || got.Reason != TierReasonSession {
		t.Fatalf("被点名的 FA 成员 = %s/%s, want T2/t2_session", got.Tier, got.Reason)
	}
	if got := byCode["TH-B"]; got.Tier != TierT0 {
		t.Fatalf("同一台 Edge 上未被点名的 FA 成员 = %s, want T0（会话是 FA 级的）", got.Tier)
	}
}

// TestT2SessionExpiryStopsBumping 用注入时钟推进验证：过期后不再抬档。
func TestT2SessionExpiryStopsBumping(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	res := newFakeResourceRepo()
	th := res.add(&mechops.Resource{ResourceCode: "TH-E", ResourceType: "datacenter_env", Dom: "dom-a"}, mechops.LifecycleInService)
	fa := newFakeFaRepo()
	f := &mechops.FunctionalAsset{
		FaCode: "FA-E", FaType: "comm_station", Pattern: mechops.FaPatternSegment, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone, MinRequired: 1,
		State: mechops.FaStateUnknown, Enabled: true,
	}
	if err := fa.CreateFA(ctx, f); err != nil {
		t.Fatalf("create fa: %v", err)
	}
	if err := fa.AddMember(ctx, &mechops.FaMember{FaID: f.ID, ResourceID: th.ID, MemberRole: mechops.FaMemberRequired, Weight: 1}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	collect := &tierFakeCollect{
		profiles: map[uint64]*mechops.CollectProfile{
			1: {ID: 1, ProfileCode: "P1", AdapterKey: "snmp", Protocol: "snmp", IntervalSeconds: 60, SpecJSON: "{}"},
		},
		targets: []*mechops.CollectTarget{
			{ID: 11, Enabled: true, ProfileID: 1, ResourceID: &th.ID, EdgeID: 7, TargetKey: "th-e", SpecOverrideJSON: "{}"},
		},
	}
	svc := newTierService(collect, &tierFakeEdgeConfig{}, res, fa)
	svc.t2 = NewT2SessionStore(func() time.Time { return now })

	if _, err := svc.t2.Create(7, []uint64{f.ID}, time.Minute); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if got := svc.PreviewRowsTier(ctx, t, TierPreviewQuery{EdgeID: 7}); got != TierT2 {
		t.Fatalf("会话有效期内 = %s, want T2", got)
	}
	now = now.Add(2 * time.Minute) // 会话过期
	if got := svc.PreviewRowsTier(ctx, t, TierPreviewQuery{EdgeID: 7}); got != TierT0 {
		t.Fatalf("会话过期后 = %s, want T0（过期后不再抬档）", got)
	}
}

// PreviewRowsTier 取预览里唯一一行的档位，省掉每个用例重复展开。
func (s *Service) PreviewRowsTier(ctx context.Context, t *testing.T, q TierPreviewQuery) string {
	t.Helper()
	p, err := s.PreviewCollectTiers(ctx, superScope(), q)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(p.Rows) != 1 {
		t.Fatalf("预览行数 = %d, want 1", len(p.Rows))
	}
	return p.Rows[0].Tier
}

// TestT2SessionConcurrentAccess 用并发读写验证 RWMutex 真的护住了（本机 cgo
// 关闭跑不了 -race，所以这里靠"不 panic + 不超限"兜底，并在 CI 上用 -race 复跑）。
func TestT2SessionConcurrentAccess(t *testing.T) {
	store := NewT2SessionStore(nil)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(3)
		go func(i int) {
			defer wg.Done()
			sess, err := store.Create(uint64(100+i%4), []uint64{1}, time.Hour)
			if err == nil {
				_ = store.End(sess.ID)
			}
		}(i)
		go func() {
			defer wg.Done()
			_ = store.ActiveFor(100)
		}()
		go func() {
			defer wg.Done()
			_ = store.ActiveForFA(100, 1)
		}()
	}
	wg.Wait()

	for edge := uint64(100); edge < 104; edge++ {
		if got := len(store.ActiveFor(edge)); got > MaxT2SessionsPerEdge {
			t.Fatalf("edge %d 上有 %d 个会话，超过了上限 %d", edge, got, MaxT2SessionsPerEdge)
		}
	}
}

// ListResources 是 PreviewCollectTiers 走的读路径，s0 的 fake 只服务单条资源的
// 用例，这里补一个最小实现（按类型过滤 + 按 id 排序，保证断言可复现）。
func (f *fakeResourceRepo) ListResources(_ context.Context, q ResourceQuery) ([]*mechops.Resource, int64, error) {
	out := make([]*mechops.Resource, 0, len(f.byID))
	for _, r := range f.byID {
		if q.ResourceType != "" && r.ResourceType != q.ResourceType {
			continue
		}
		// 与 store 的谓词同语义：FieldUserID 非空时只看"我扫过的"（fake 没有工单
		// 表，工单来源那半边由 store 用例覆盖）。
		if q.FieldUserID != "" && r.LastScannedBy != q.FieldUserID {
			continue
		}
		out = append(out, r)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID < out[j-1].ID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, int64(len(out)), nil
}

// GetResourceByCode 是 H5 设备绑定（T-24）走的读路径，s0 的 fake 没实现。
func (f *fakeResourceRepo) GetResourceByCode(_ context.Context, code string) (*mechops.Resource, error) {
	for _, r := range f.byID {
		if r.ResourceCode == code {
			return r, nil
		}
	}
	return nil, errs.ErrNotFound
}
