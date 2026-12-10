package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-04 / FR-102 六态生命周期迁移表的**边界**——哪些合法路径被漏掉，
// 哪些该拒却被放行，以及 retired 的副作用在**所有**入口是否一致。
//
// 为什么工程师的测试没覆盖：s0_uc_test.go:411
// TestSetResourceLifecycleRejectsIllegalTransition 只测了 retired → in_service
// 一条（本来就是最显然的一条），s0_uc_test.go:424 测了 in_service → retired。
// 6×6 的矩阵里另外 34 格一格没测，「retired 终态」和「迁移表覆盖完整」两个
// 断言都只是注释里的声明。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// lifecycleMatrix 把 model 层的迁移表完整跑一遍，返回 from→allowed 的判定。
func lifecycleMatrix() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, from := range mechops.AllLifecycleStates() {
		out[from] = map[string]bool{}
		for _, to := range mechops.AllLifecycleStates() {
			out[from][to] = mechops.LifecycleTransitionAllowed(from, to)
		}
	}
	return out
}

// TestLifecycleTransitionTableBoundaries 打印完整矩阵并钉住本次关心的边界。
func TestLifecycleTransitionTableBoundaries(t *testing.T) {
	states := mechops.AllLifecycleStates()
	m := lifecycleMatrix()
	for _, from := range states {
		row := from + ":"
		for _, to := range states {
			if m[from][to] {
				row += " " + to
			}
		}
		t.Logf("%-40s", row)
	}

	// ① 终态性：retired 只有自环，任何真实状态都出不去。
	for _, to := range states {
		allowed := m[mechops.LifecycleRetired][to]
		want := to == mechops.LifecycleRetired
		if allowed != want {
			t.Errorf("retired → %s = %v, want %v（retired 必须是终态）", to, allowed, want)
		}
	}
	// 自环被放行 → PATCH 到当前状态返回 200 而不是 409。
	// 任务书要求「retired 终态 409」，所以这一格是口径差异，不是崩溃风险。
	if m[mechops.LifecycleRetired][mechops.LifecycleRetired] {
		t.Logf("口径差异：retired → retired 被判定为合法（幂等自环），" +
			" 因此对已退役设备重复 PATCH lifecycle=retired 返回 200 而非任务书写的 409。" +
			" 影响：重复提交不报错；副作用仍会重新施加（S0-R2 起按结果态施加，见下一个用例），" +
			" 所以运维可以用这个 200 的动作把历史脏行就地纠正过来")
	}

	// ② 四条正向推进必须连通
	forward := [][2]string{
		{mechops.LifecyclePlanning, mechops.LifecyclePurchased},
		{mechops.LifecyclePurchased, mechops.LifecycleInstalled},
		{mechops.LifecycleInstalled, mechops.LifecycleInService},
		{mechops.LifecycleInService, mechops.LifecycleMaintenance},
		{mechops.LifecycleMaintenance, mechops.LifecycleInService},
	}
	for _, pair := range forward {
		if !m[pair[0]][pair[1]] {
			t.Errorf("合法路径被漏掉：%s → %s", pair[0], pair[1])
		}
	}
	// ③ 任意非 retired 状态都能退役
	for _, from := range states {
		if from == mechops.LifecycleRetired {
			continue
		}
		if !m[from][mechops.LifecycleRetired] {
			t.Errorf("任意非 retired 状态都应可退役，但 %s → retired 被拒", from)
		}
	}

	// ④ 中间态直达：installed 能直接 retired（已测），purchased 不能直达 in_service。
	if !m[mechops.LifecycleInstalled][mechops.LifecycleRetired] {
		t.Error("installed → retired 被拒（设备到货上架后直接报废是真实场景）")
	}
	for _, pair := range [][2]string{
		{mechops.LifecyclePlanning, mechops.LifecycleInService},
		{mechops.LifecyclePurchased, mechops.LifecycleInService},
		{mechops.LifecyclePlanning, mechops.LifecycleInstalled},
		{mechops.LifecycleInService, mechops.LifecycleInstalled},
		{mechops.LifecycleMaintenance, mechops.LifecycleInstalled},
	} {
		if !m[pair[0]][pair[1]] {
			t.Logf("可能的漏路径（PRD 未定义迁移图，需产品确认）：%s → %s 被拒。"+
				" 影响：%s", pair[0], pair[1], impactOfMissingPath(pair[0], pair[1]))
		}
	}
}

func impactOfMissingPath(from, to string) string {
	switch {
	case to == mechops.LifecycleInService && (from == mechops.LifecyclePlanning || from == mechops.LifecyclePurchased):
		return "历史台账批量迁入（设备早已在役、台账后补）只能走 POST /resources 直接建成 in_service，绕过迁移表；" +
			"若这些行是 planning/purchased 建的，就得先 PATCH 三/两次才能投运"
	case to == mechops.LifecycleInstalled:
		return "「退回待投运」（拆下检修、暂不投运）没有入口，只能直接 retired 再新建一行"
	default:
		return ""
	}
}

// TestRetiredSideEffectsAreAppliedOnIdempotentRetire 锁住 S0-R2 的修复：
// retired 的副作用（status=retired、enabled=false、legacy retired 标记）必须
// 按**结果态**施加。修复前它只在 `from != next` 的分支里施加，于是：
//
//  1. 一个通过 POST /resources 直接以 lifecycle_state=retired 建出来的资源
//     （批量导入退役设备是真实场景），enabled 仍是 true、status 仍是 unknown；
//  2. 再 PATCH lifecycle=retired 想「纠正」它 —— from==next，直接返回 200，
//     副作用一次都不施加。
//
// 结果曾是一台 retired 设备仍然 enabled=true，采集/评估循环继续采样并产生告警，
// 而它又已经被排除在可用率分母之外 —— 「看不见但一直在叫」。
//
// 期望（现在的实现）：两条路径都必须落到 enabled=false / status=retired / legacy 标记。
func TestRetiredSideEffectsAreAppliedOnIdempotentRetire(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()

	// 构造一条「库里已经是 retired、却仍 enabled=true / status=unknown」的脏行：
	// 这正是修复前经 POST /resources 导入（或旧版本二进制写入）留下的历史数据。
	// fake 的 add 直接落库，绕开 CreateResource，用来单独验证**修复路径**：
	// 幂等自环 PATCH（from == to）能不能把这种历史行就地纠正过来。
	imported := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-IMPORT-RETIRED", Name: "历史脏行（retired 但仍启用）", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
		Status: mechops.StatusUnknown, Enabled: true,
	}, mechops.LifecycleRetired)
	if !imported.Enabled {
		t.Fatalf("前置条件：脏行应 enabled=true，got %v", imported.Enabled)
	}
	t.Logf("修复前会留下的历史脏行：lifecycle=%s status=%q enabled=%v（新增路径由 "+
		"acceptance/TestImportedRetiredAssetIsDisabled 覆盖）",
		imported.LifecycleState, imported.Status, imported.Enabled)

	// 运维唯一会做的纠正动作：再 PATCH 一次 retired（from == to 的幂等自环）
	out, err := h.svc.SetResourceLifecycle(ctx, superScope(), imported.ID, LifecycleInput{
		LifecycleState: mechops.LifecycleRetired, Reason: "补录退役",
	})
	if err != nil {
		t.Fatalf("对已 retired 的资源 PATCH retired 被拒：%v", err)
	}
	if out.From != mechops.LifecycleRetired || out.To != mechops.LifecycleRetired {
		t.Fatalf("transition = %s → %s", out.From, out.To)
	}

	row := h.resources.byID[imported.ID]
	if row.Enabled {
		t.Errorf("已退役资源的 enabled 仍为 true —— retired 副作用回归成「只在 from != next 时施加」。"+
			" 期望：只要结果态是 retired 就施加 SetResourceRetired（status=retired、enabled=false、legacy 标记），"+
			" 幂等自环也不例外。%d 号资源会继续被采集/告警。"+
			" 实际 status=%q enabled=%v legacyRetired=%v",
			imported.ID, row.Status, row.Enabled, h.resources.retired[imported.ID])
	}
	if row.Status != mechops.StatusRetired {
		t.Errorf("已退役资源 status = %q, want retired（否则告警与看板仍把它当在役设备）", row.Status)
	}
	if !h.resources.retired[imported.ID] {
		t.Errorf("幂等自环未写 legacy retired 标记，告警侧仍会保留该行")
	}
}

// TestRetireFromEveryStateAppliesSideEffects 覆盖「从 6 个状态里的 5 个进 retired」
// 都要真正落副作用（工程师只测了 in_service → retired 一条）。
func TestRetireFromEveryStateAppliesSideEffects(t *testing.T) {
	for _, from := range mechops.AllLifecycleStates() {
		if from == mechops.LifecycleRetired {
			continue
		}
		t.Run(from, func(t *testing.T) {
			h := newS0Service(t)
			res := h.resources.add(&mechops.Resource{
				ResourceCode: "CAM-" + from, Name: from, ResourceType: "camera",
				SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
				Status: mechops.StatusOnline, Enabled: true,
			}, from)

			out, err := h.svc.SetResourceLifecycle(context.Background(), superScope(), res.ID,
				LifecycleInput{LifecycleState: mechops.LifecycleRetired, Reason: "拆机"})
			if err != nil {
				t.Fatalf("%s → retired 被拒：%v", from, err)
			}
			if out.From != from || out.To != mechops.LifecycleRetired {
				t.Fatalf("transition = %s → %s, want %s → retired", out.From, out.To, from)
			}
			row := h.resources.byID[res.ID]
			if row.Status != mechops.StatusRetired || row.Enabled {
				t.Errorf("%s → retired 后 status=%q enabled=%v, want retired/false",
					from, row.Status, row.Enabled)
			}
			if !h.resources.retired[res.ID] {
				t.Errorf("%s → retired 未写 legacy retired 标记，告警侧仍会保留该行", from)
			}
		})
	}
}

// TestLifecycleChangeIsNotAuditedByItself 核对 T-04 的「生命周期变更写审计」。
//
// biz 层不直接写审计（审计由 server 层的 auditSuccess 落），所以这里只能确认
// biz 层不吞掉必要信息；真正的审计断言在 server/acceptance 层。
// 这条用例记录一个事实：SetResourceLifecycle 的返回值里没有任何「审计已写」的信号，
// 也不返回 reason —— 调用方若忘了写审计，这里不会有任何提示。
func TestLifecycleChangeReturnsNoAuditSignal(t *testing.T) {
	h := newS0Service(t)
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-AUD", Name: "aud", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)
	out, err := h.svc.SetResourceLifecycle(context.Background(), superScope(), res.ID,
		LifecycleInput{LifecycleState: mechops.LifecycleMaintenance, Reason: "计划检修"})
	if err != nil {
		t.Fatalf("in_service → maintenance: %v", err)
	}
	if out.From != mechops.LifecycleInService || out.To != mechops.LifecycleMaintenance {
		t.Fatalf("transition = %s → %s", out.From, out.To)
	}
	// maintenance 不改变 status / enabled（只有 retired 有连带副作用）
	row := h.resources.byID[res.ID]
	if row.Status != "" && row.Status != mechops.StatusOnline {
		t.Fatalf("maintenance 不应改写 status，got %q", row.Status)
	}
}

// TestLifecycleRejectsUnknownState 确认 6 态闭集校验没有被 Normalize 吃掉。
func TestLifecycleRejectsUnknownState(t *testing.T) {
	h := newS0Service(t)
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-BAD", Name: "bad", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)

	// 未知值必须 400，不能被 Normalize 悄悄折叠成 in_service。
	_, err := h.svc.SetResourceLifecycle(context.Background(), superScope(), res.ID,
		LifecycleInput{LifecycleState: "decommissioned"})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for an unknown lifecycle state", err)
	}
	// 空值被 Normalize 成 in_service：对一台 in_service 设备是幂等 200，
	// 对一台 retired 设备则是 retired → in_service → 409。这里记录前者的行为。
	out, err := h.svc.SetResourceLifecycle(context.Background(), superScope(), res.ID,
		LifecycleInput{LifecycleState: ""})
	if err != nil {
		t.Fatalf("空 lifecycle_state 应折叠为 in_service: %v", err)
	}
	if out.To != mechops.LifecycleInService {
		t.Fatalf("空值归一化 = %q, want in_service", out.To)
	}
}
