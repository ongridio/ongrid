package mechops

import (
	"fmt"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 功能体状态推导（FR-105 / T-12）
//
// 这是「成员状态 → 功能体状态」的**纯函数**：不碰数据库、不读时钟、不起
// goroutine、不写日志。调用方（T-13 的定时循环）负责取成员快照、落状态流水、
// 做 unknown 超时判定与抖动抑制；这里只回答一个问题——
// 「给定这些成员此刻的样子，这个功能体是什么状态，为什么」。
//
// 四种模式（FR-104 规则 1：模式决定算法，不允许自定义公式）：
//
//	channel  串行 AND：必需件不可用即 down；冗余受损但还能服务 → degraded
//	segment  n_of_m：可用件数 < min_required 即 down
//	node     加权：组成件 = 成员 + 子功能体（D-04 / D-05），按权重求和
//	system   主备／环网：还能服务但已切备 → degraded；全断 → down
//
// 三条贯穿全部模式的规则（PRD 3.1「状态字典（功能体）」）：
//
//   - down 的定义是「必需件故障**或**冗余低于最小值」，所以 required 不可用与
//     冗余组跌破 n 都是 down，与 min_required 是多少无关；
//   - unknown 按不可用计（「缺数据不等于正常」，FR-105 边界第 1 条），不是跳过；
//   - 空组成件不可能是 normal；
//   - optional 只降不砸（FR-104 规则 2）：坏了把 normal 拉成 degraded，永远不会
//     把 FA 推进 down，也不参与 min_required 与加权得分。
//
// 有意不做（属 T-13）：maintenance 的**推断**（本函数只透传调用方给的
// override）、unknown 的超时判定、连续样本抖动抑制、状态流水落库、可用率
// 与影响分钟数。
//
// 两处口径写在这里，因为调用方无法从函数签名里读出来：
//
//   - **退役设备不参与组成**（PRD「retired 设备不参与功能体可用率」）。退役
//     未销账是台账质量问题（FR-107 的 retired_present），不在这里把功能体
//     判成 down。
//   - **成员级 maintenance 按不可用计**。检修窗口要避免误报，正确做法是调用方
//     对该功能体置 maintenance override（FR-105「检修不背锅」），而不是让本函数
//     猜「检修算不算坏」。
// ---------------------------------------------------------------------------

// 判定用的成员条件。把两套字典收敛成四种：
//
//	台账设备 online/degraded/offline/unknown/maintenance/retired
//	子功能体 normal/degraded/down/maintenance/unknown
type faMemberCondition int

const (
	// faCondUnknown 未知：状态空串、未识别，或调用方明确给了 unknown。
	faCondUnknown faMemberCondition = iota
	// faCondDown 明确不可用：down/offline/unreachable/maintenance。
	faCondDown
	// faCondDegraded 可用但受损：degraded。按 PRD 算「可用」，可用率贡献 0.5。
	faCondDegraded
	// faCondUp 完全可用：normal/online。
	faCondUp
)

// available reports whether the member can serve traffic at all.
func (c faMemberCondition) available() bool {
	return c == faCondUp || c == faCondDegraded
}

// factor is the availability weight of one component (PRD 状态字典：normal 1.0、
// degraded 0.5、down 0、unknown 0)。
func (c faMemberCondition) factor() float64 {
	switch c {
	case faCondUp:
		return 1
	case faCondDegraded:
		return 0.5
	default:
		return 0
	}
}

// faConditionOf normalises a member or child-FA state string.
//
// 未识别的一律按 unknown 处理（而不是按 up）：把不认识的状态当成正常，会让
// 一个名字打错的状态静默变成「一切正常」，这正是 FR-105 要防的「缺数据被
// 当成正常」。
func faConditionOf(state string) faMemberCondition {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "normal", "online", "up", "available", "healthy", "ok", "running":
		return faCondUp
	case "degraded", "warning", "warn", "impaired":
		return faCondDegraded
	case "down", "offline", "unreachable", "unavailable", "unhealthy", "failed", "fault", "maintenance":
		return faCondDown
	default:
		return faCondUnknown
	}
}

// faIsRetired reports whether the state is the resource-lifecycle terminal state.
func faIsRetired(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), mechops.LifecycleRetired)
}

// MemberState is one member's contribution to the derivation.
type MemberState struct {
	ResourceID uint64
	// Role is required / optional / redundant (model/mechops FaMember*). An empty
	// or unrecognised role is treated as required: silently ignoring a member the
	// caller failed to label is the dangerous direction.
	//
	// required 与 redundant 不可混：required 是「每一个都必需」（缺一即 down），
	// redundant 是「组内 n 台可用即可」（跌破 n 才 down）。把冗余件错标成 required，
	// 会让一次单点故障被放大成整个 FA 不可用 —— 三台风扇坏一台本该是 degraded，
	// 错标之后就是 down（对照 fa_state_test.go 的
	// TestDeriveFAState_OptionalDoesNotEnterMinRequired：同样三个数字，required 与
	// redundant 两种建模一个 down 一个 degraded）。
	//
	// 反过来的错标更危险：把必需件标成 redundant，坏一台可能仍判 normal/degraded，
	// 告警被吃掉，运营看到的是一条永远不响的功能体。
	//
	// 这条不只是给代码看的：模板目录（model/mechops/fa_template.go 的 MinRule，
	// T-06）在补全 21 类模板时会遇到同样的判断，那里最容易错标 —— 「≥2/3 风机」
	// 是冗余件的写法，不是 required 的写法。
	Role string
	// RedundancyGroup groups redundant members into one n_of_m unit.
	RedundancyGroup string
	// State is the member's own state: the ledger status dictionary
	// (online/degraded/offline/unknown/maintenance/retired) or an FA state.
	State string
	// Weight is the SA weight (fa_members.weight); <=0 means 1.
	Weight float64
}

// ChildState is one child functional asset of a node-pattern FA (D-04: a node is
// composed of child FAs or of devices, never both).
type ChildState struct {
	FaID   uint64
	State  string
	Weight float64
}

// RedundancyGroupRule declares the n of one redundancy group ("双 RSU 可 1/2" →
// Name="rsu", MinAvailable=1).
//
// ⚠️ 这张表现在是**可选的兜底**，不是规则本身。
//
// 21 张表里没有「每个冗余组的最小可用数」这一列，模型只有功能体级的
// min_required 与成员级的 redundancy_group；而 PRD 附录 B 的模板里是写了的
// （「3/3（双 RSU 可 1/2）」），T-06 把它解析成了一个整数 3，那个 1/2 目前
// **没有落点**（已记为 D-06，落点可能在 redundancy_rules_json 列，或实例化时
// 解析 MinRule 带过来）。
//
// 在那之前，未声明的组按 n=1 兜底：丢一台不算断、组内一台不剩才是 down。
// 这个数字恰好与「双 RSU 1/2」的算例一致，但它是兜底值，不代表产品口径 ——
// 传了 Groups 就以传入的为准。
type RedundancyGroupRule struct {
	Name         string
	MinAvailable int
}

// FAStateInput is one derivation step.
type FAStateInput struct {
	// Pattern is channel / segment / node / system. Empty or unknown collapses to
	// segment via model/mechops.NormalizeFaPattern (its documented fallback), so a
	// malformed row is still derivable instead of panicking.
	Pattern string
	// MinRequired is the instance's own floor (mechops_functional_assets.min_required).
	// Values below FaMemberMin are clamped; segment uses it, node ignores it.
	MinRequired int
	Members     []MemberState
	// Children participate only in the node pattern; D-04 guarantees a node never
	// holds both kinds, so the two lists never double-count the same asset.
	Children []ChildState
	// Groups declares the n_of_m rules of the redundancy groups named by Members.
	Groups []RedundancyGroupRule
	// MaintenanceOverride is set by the caller when a planned work order covers the
	// asset (FR-105「检修不背锅」). The function passes it through, it never infers it.
	MaintenanceOverride bool
}

// FAStateResult is the computed state plus why.
type FAStateResult struct {
	// State is one of the 5 FA states (model/mechops FaState*).
	State string
	// Reason is a stable machine token (see the FaReason* constants) so the state
	// log and the tests can assert on it instead of parsing prose.
	Reason string
	// Detail is one human sentence naming what went wrong (which member, which
	// group, how far below the floor). Deterministic: input order, no maps.
	Detail string
	// Score is the weighted availability of the components (0..1). Every pattern
	// computes it; only node uses it for the decision, the rest use it for audit
	// and for T-14's availability numbers. 0 when there is no component or the
	// asset is under a maintenance override.
	Score float64
}

// Reason tokens. Stable strings: the state log, the SPA and the tests all key on
// them, so they must not be reworded casually.
const (
	FaReasonAllNormal             = "all_normal"
	FaReasonNoComponent           = "no_component"
	FaReasonMaintenanceOverride   = "maintenance_override"
	FaReasonRequiredUnavailable   = "required_unavailable"
	FaReasonRedundancyBelowMin    = "redundancy_below_min"
	FaReasonBelowMinRequired      = "below_min_required"
	FaReasonDegradedPartial       = "degraded_partial"
	FaReasonRedundancyImpaired    = "redundancy_impaired"
	FaReasonOptionalImpaired      = "optional_impaired"
	FaReasonWeightedDegraded      = "weighted_degraded"
	FaReasonWeightedBelowTreshold = "weighted_below_threshold"
	FaReasonAllComponentsDown     = "all_components_down"
)

// faNodeDegradedScore is the node-pattern threshold from PRD FR-105's third
// worked example: 收费站 6/8 车道 = 0.75 → degraded；4/8 = 0.5 → down。
const faNodeDegradedScore = 0.6

// faComponent is one weighted unit of the composition.
type faComponent struct {
	label  string
	cond   faMemberCondition
	weight float64
}

// DeriveFAState is the pure derivation entry point (FR-105).
//
// Order of the rules (and therefore of the Reason on a tie):
//  1. maintenance override — the caller already decided, nothing else matters;
//  2. no component — an empty asset is never normal;
//  3. any required member unavailable — down, regardless of min_required;
//  4. any redundancy group below its minimum — down ("冗余低于最小值");
//  5. the pattern's own rule.
func DeriveFAState(in FAStateInput) FAStateResult {
	pattern := mechops.NormalizeFaPattern(in.Pattern)

	if in.MaintenanceOverride {
		return FAStateResult{
			State:  mechops.FaStateMaintenance,
			Reason: FaReasonMaintenanceOverride,
			Detail: "a planned work order covers the functional asset",
		}
	}

	members := faActiveMembers(in.Members)
	comps := faComponents(members, in.Children, pattern)
	if len(comps) == 0 {
		return FAStateResult{
			State:  mechops.FaStateDown,
			Reason: FaReasonNoComponent,
			Detail: fmt.Sprintf("the %s functional asset has no component", pattern),
		}
	}
	score := faWeightedScore(comps)

	if ids := faUnavailableRequired(members); len(ids) > 0 {
		return FAStateResult{
			State:  mechops.FaStateDown,
			Reason: FaReasonRequiredUnavailable,
			Detail: fmt.Sprintf("required member(s) unavailable: %s", faJoinIDs(ids)),
			Score:  score,
		}
	}

	// 冗余组跌破最小值 = 冗余低于最小值 = down（PRD 状态字典里 down 的第二条）。
	//
	// 系统型不做这一步，因为它的「一组对等服务」本身就是那个组：组全灭 == 全断，
	// 由模式规则给出 all_components_down；组只剩一台则是「已切备」= degraded。
	// 若在这里对 system 也套组规则，一个只有 1 台备机的系统只要备机坏了就会被判
	// 全断，而主用明明还在服务 —— 那是最容易误报的一种。
	if pattern != mechops.FaPatternSystem {
		if name, avail, min := faFailedGroup(members, in.Groups); name != "" {
			return FAStateResult{
				State:  mechops.FaStateDown,
				Reason: FaReasonRedundancyBelowMin,
				Detail: fmt.Sprintf("redundancy group %q has %d available, below its minimum %d", name, avail, min),
				Score:  score,
			}
		}
	}

	minRequired := in.MinRequired
	if minRequired < mechops.FaMemberMin {
		// CreateFA already refuses <1; this clamp only keeps a hand-built input
		// from turning into "0 available satisfies 0 required".
		minRequired = mechops.FaMemberMin
	}

	var res FAStateResult
	switch pattern {
	case mechops.FaPatternSegment:
		res = faDeriveSegment(comps, minRequired, score)
	case mechops.FaPatternNode:
		res = faDeriveNode(comps, score)
	case mechops.FaPatternSystem:
		res = faDeriveSystem(comps, score)
	default: // mechops.FaPatternChannel
		res = faDeriveChannel(comps, score)
	}

	// optional 成员损坏：**只降不砸**（PRD FR-104 规则 2「可选是坏了只降级」）。
	//
	// 它排在最后，所以优先级天然正确：required 缺失、冗余组跌破最小值都已经在上
	// 面返回了 down，轮到这一步时状态最多是 normal。optional 永远不会把 FA 推进
	// down，也不会影响 min_required / 加权得分 —— 它只把「本来正常」拉成 degraded。
	if res.State == mechops.FaStateNormal {
		if ids := faImpairedOptional(members); len(ids) > 0 {
			res.State = mechops.FaStateDegraded
			res.Reason = FaReasonOptionalImpaired
			res.Detail = fmt.Sprintf("optional member(s) unavailable: %s", faJoinIDs(ids))
		}
	}
	return res
}

// faDeriveChannel is the serial AND: every component on the path must work.
//
// Required members and redundancy groups were already settled above, so a
// channel that still has a component below "up" is a path with a damaged link:
// the service runs, the redundancy does not.
func faDeriveChannel(comps []faComponent, score float64) FAStateResult {
	if faAllUp(comps) {
		return FAStateResult{
			State:  mechops.FaStateNormal,
			Reason: FaReasonAllNormal,
			Detail: fmt.Sprintf("all %d component(s) are fully available", len(comps)),
			Score:  score,
		}
	}
	if avail := faAvailableCount(comps); avail < len(comps) {
		// 丢了一件但服务还在：冗余受损。
		return FAStateResult{
			State:  mechops.FaStateDegraded,
			Reason: FaReasonRedundancyImpaired,
			Detail: fmt.Sprintf("%d of %d component(s) available", avail, len(comps)),
			Score:  score,
		}
	}
	// 没有丢件，但有人跑在降级状态。
	return FAStateResult{
		State:  mechops.FaStateDegraded,
		Reason: FaReasonDegradedPartial,
		Detail: fmt.Sprintf("%d of %d component(s) are fully available", faUpCount(comps), len(comps)),
		Score:  score,
	}
}

// faDeriveSegment is n_of_m: the floor is min_required, not "every member".
func faDeriveSegment(comps []faComponent, minRequired int, score float64) FAStateResult {
	avail := faAvailableCount(comps)
	if avail < minRequired {
		return FAStateResult{
			State:  mechops.FaStateDown,
			Reason: FaReasonBelowMinRequired,
			Detail: fmt.Sprintf("%d of %d component(s) available, below min_required %d", avail, len(comps), minRequired),
			Score:  score,
		}
	}
	if avail < len(comps) {
		// 还没跌破 min_required，但已经丢件：冗余受损（不是 down）。
		return FAStateResult{
			State:  mechops.FaStateDegraded,
			Reason: FaReasonRedundancyImpaired,
			Detail: fmt.Sprintf("%d of %d component(s) available, at or above min_required %d",
				avail, len(comps), minRequired),
			Score: score,
		}
	}
	if !faAllUp(comps) {
		return FAStateResult{
			State:  mechops.FaStateDegraded,
			Reason: FaReasonDegradedPartial,
			Detail: fmt.Sprintf("%d of %d component(s) are fully available", faUpCount(comps), len(comps)),
			Score:  score,
		}
	}
	return FAStateResult{
		State:  mechops.FaStateNormal,
		Reason: FaReasonAllNormal,
		Detail: fmt.Sprintf("all %d component(s) are fully available", len(comps)),
		Score:  score,
	}
}

// faDeriveNode is the weighted composition (PRD FR-105 算例 3).
func faDeriveNode(comps []faComponent, score float64) FAStateResult {
	if faAllUp(comps) {
		return FAStateResult{
			State:  mechops.FaStateNormal,
			Reason: FaReasonAllNormal,
			Detail: fmt.Sprintf("all %d component(s) are fully available", len(comps)),
			Score:  score,
		}
	}
	if score >= faNodeDegradedScore {
		return FAStateResult{
			State:  mechops.FaStateDegraded,
			Reason: FaReasonWeightedDegraded,
			Detail: fmt.Sprintf("weighted availability %.2f over %d component(s), at or above %.2f",
				score, len(comps), faNodeDegradedScore),
			Score: score,
		}
	}
	return FAStateResult{
		State:  mechops.FaStateDown,
		Reason: FaReasonWeightedBelowTreshold,
		Detail: fmt.Sprintf("weighted availability %.2f over %d component(s), below %.2f",
			score, len(comps), faNodeDegradedScore),
		Score: score,
	}
}

// faDeriveSystem is the peer/standby set: losing some peers means running on the
// standby (degraded), losing all of them means the service is gone.
func faDeriveSystem(comps []faComponent, score float64) FAStateResult {
	avail := faAvailableCount(comps)
	if avail == 0 {
		return FAStateResult{
			State:  mechops.FaStateDown,
			Reason: FaReasonAllComponentsDown,
			Detail: fmt.Sprintf("all %d component(s) are unavailable", len(comps)),
			Score:  score,
		}
	}
	if avail < len(comps) {
		return FAStateResult{
			State:  mechops.FaStateDegraded,
			Reason: FaReasonRedundancyImpaired,
			Detail: fmt.Sprintf("serving on %d of %d component(s)", avail, len(comps)),
			Score:  score,
		}
	}
	if !faAllUp(comps) {
		return FAStateResult{
			State:  mechops.FaStateDegraded,
			Reason: FaReasonDegradedPartial,
			Detail: fmt.Sprintf("%d of %d component(s) are fully available", faUpCount(comps), len(comps)),
			Score:  score,
		}
	}
	return FAStateResult{
		State:  mechops.FaStateNormal,
		Reason: FaReasonAllNormal,
		Detail: fmt.Sprintf("all %d component(s) are fully available", len(comps)),
		Score:  score,
	}
}

// faActiveMembers drops retired members (PRD: retired devices stay out of the
// availability computation) and keeps everything else, in input order.
func faActiveMembers(members []MemberState) []MemberState {
	out := make([]MemberState, 0, len(members))
	for _, m := range members {
		if faIsRetired(m.State) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// faComponents builds the weighted component list for the pattern.
//
// optional members are NOT components: they count towards no threshold and no
// weighted score, because "坏了只降级" means they may only pull a normal asset
// down to degraded (handled after the pattern decision, never here) — an optional
// member that could satisfy min_required would be a required member with a
// misleading name. Redundant members are counted individually *and* guarded by
// their group; children only exist for node.
func faComponents(members []MemberState, children []ChildState, pattern string) []faComponent {
	out := make([]faComponent, 0, len(members)+len(children))
	for _, m := range members {
		if strings.EqualFold(strings.TrimSpace(m.Role), mechops.FaMemberOptional) {
			continue
		}
		out = append(out, faComponent{
			label:  fmt.Sprintf("member %d", m.ResourceID),
			cond:   faConditionOf(m.State),
			weight: faWeightOrOne(m.Weight),
		})
	}
	if pattern != mechops.FaPatternNode {
		// D-04 forbids children on a non-node asset; ignoring them here keeps the
		// derivation total instead of double-counting a modelling error.
		return out
	}
	for _, c := range children {
		out = append(out, faComponent{
			label:  fmt.Sprintf("child fa %d", c.FaID),
			cond:   faConditionOf(c.State),
			weight: faWeightOrOne(c.Weight),
		})
	}
	return out
}

// faUnavailableRequired lists required members that cannot serve right now.
//
// An unrecognised role counts as required: a member the caller failed to label
// must not be silently dropped from the judgement.
func faUnavailableRequired(members []MemberState) []uint64 {
	var out []uint64
	for _, m := range members {
		switch strings.ToLower(strings.TrimSpace(m.Role)) {
		case mechops.FaMemberOptional, mechops.FaMemberRedundant:
			continue
		}
		if !faConditionOf(m.State).available() {
			out = append(out, m.ResourceID)
		}
	}
	return out
}

// faImpairedOptional lists optional members that are not fully up.
//
// optional 不参与任何阈值与加权得分（它既不能让 FA 到 min_required，也不能把
// 加权分拉到 0.6 以下），但它坏掉必须让 FA 降级 —— 否则模板里给收费站配的
// 「票据打印机、站监控」就等于不存在（FR-104 规则 2「可选是坏了只降级」）。
func faImpairedOptional(members []MemberState) []uint64 {
	var out []uint64
	for _, m := range members {
		if !strings.EqualFold(strings.TrimSpace(m.Role), mechops.FaMemberOptional) {
			continue
		}
		if faConditionOf(m.State) != faCondUp {
			out = append(out, m.ResourceID)
		}
	}
	return out
}

// faFailedGroup returns the first redundancy group (in member order) whose
// available count is below its declared minimum, with both numbers.
//
// Undeclared groups default to n=1: losing one of two still serves (degraded),
// losing the last one is down. That is exactly the 双 RSU 1/2 example.
func faFailedGroup(members []MemberState, rules []RedundancyGroupRule) (name string, avail, min int) {
	mins := make(map[string]int, len(rules))
	for _, r := range rules {
		if strings.TrimSpace(r.Name) == "" {
			continue
		}
		m := r.MinAvailable
		if m < 1 {
			m = 1
		}
		// 键必须与成员侧（:559 的 strings.TrimSpace(m.RedundancyGroup)）同口径。
		// 单侧 trim 的后果是漏报：AddFAMember 只对 redundancy_group 做非空校验、
		// 存的是原值，库里真的可以是 " fan "；规则侧不 trim 就查不到这个组，于是
		// 静默退回兜底 m=1 —— 声明的最小可用数被吃掉，该 down 的报成 degraded。
		mins[strings.TrimSpace(r.Name)] = m
	}
	order := make([]string, 0, 4)
	total := make(map[string]int, 4)
	available := make(map[string]int, 4)
	for _, m := range members {
		if !strings.EqualFold(strings.TrimSpace(m.Role), mechops.FaMemberRedundant) {
			continue
		}
		g := strings.TrimSpace(m.RedundancyGroup)
		if g == "" {
			continue
		}
		if _, seen := total[g]; !seen {
			order = append(order, g)
		}
		total[g]++
		if faConditionOf(m.State).available() {
			available[g]++
		}
	}
	for _, g := range order {
		m := mins[g]
		if m == 0 {
			m = 1
		}
		if available[g] < m {
			return g, available[g], m
		}
	}
	return "", 0, 0
}

// faWeightedScore is Σ(w×factor) / Σ(w); 0 when every weight is zero.
func faWeightedScore(comps []faComponent) float64 {
	var weighted, total float64
	for _, c := range comps {
		weighted += c.weight * c.cond.factor()
		total += c.weight
	}
	if total == 0 {
		return 0
	}
	return weighted / total
}

func faAllUp(comps []faComponent) bool {
	for _, c := range comps {
		if c.cond != faCondUp {
			return false
		}
	}
	return true
}

func faUpCount(comps []faComponent) int {
	n := 0
	for _, c := range comps {
		if c.cond == faCondUp {
			n++
		}
	}
	return n
}

func faAvailableCount(comps []faComponent) int {
	n := 0
	for _, c := range comps {
		if c.cond.available() {
			n++
		}
	}
	return n
}

func faWeightOrOne(w float64) float64 {
	if w <= 0 {
		return 1
	}
	return w
}

// faJoinIDs renders ids in input order (deterministic: no map iteration).
func faJoinIDs(ids []uint64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("%d", id))
	}
	return strings.Join(parts, ", ")
}
