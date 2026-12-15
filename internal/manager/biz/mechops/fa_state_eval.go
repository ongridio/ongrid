package mechops

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 功能体状态评估（FR-105 / T-13）
//
// DeriveFAState（T-12）只回答「此刻这些成员是什么状态」；这一层补三件事，
// 全部是"时间"带来的：
//
//  1. unknown 超时：成员状态超过 10 分钟没更新 → 当它是 unknown（按不可用计）。
//     缺数据不等于正常 —— 这是 FR-105 边界第 1 条，也是生产上最常见的
//     假可用率来源（设备掉线后采集停了，旧状态还挂在 status_current 里）。
//  2. 抖动抑制：A→B 要连续 3 个样本都是 B，或 B 已经持续 2 分钟。设备抖一下
//     就写两条流水，会让复盘时看到一堆无意义的来回。
//  3. 只在"生效状态"真的变了时告诉调用方写流水（Changed）。
//
// 时钟一律从参数进（Now / ObservedAt），函数内部不调 time.Now() —— 否则
// 抖动抑制和超时这两个都以时间为输入的规则根本没法测。
// ---------------------------------------------------------------------------

// FAStateDebounce is the flapping guard: commit a new state only after it has
// been seen Samples times *or* for at least Window.
type FAStateDebounce struct {
	Samples int
	Window  time.Duration
}

// FAStatePending is the not-yet-committed candidate state of one FA.
//
// 它由调用方（循环）在内存里保存并回传：S1 是单实例，不需要落库；重启后
// 从头开始计数，代价只是重启后的第一次变更确认慢一个周期。
type FAStatePending struct {
	// State 是当前生效（已落库 / 已写流水）的状态。
	State string
	// Reason 是当前生效状态对应的 state_reason（N-01）：抖动抑制窗口内候选
	// 状态还没提交时，对外展示的原因必须解释**已生效的** State，而不是候选。
	Reason string
	// PendingState / Since / Samples 描述那个还没确认的候选。
	PendingState   string
	PendingSince   time.Time
	PendingSamples int
}

// FAStateEvalInput is one evaluation step for one FA.
type FAStateEvalInput struct {
	Fa   *mechops.FunctionalAsset
	Live *FALiveState
	// Groups 是实例的冗余组规则（D-06 快照，来自 redundancy_rules_json）。
	Groups []RedundancyGroupRule
	// Maintenance 由调用方判断（计划工单覆盖全部必需件时置 true），本层不推断。
	Maintenance bool
	Prev        FAStatePending
	Now         time.Time
	// UnknownTimeout 是成员"多久没更新就当 unknown"的阈值。
	UnknownTimeout time.Duration
	Debounce       FAStateDebounce
}

// FAStateDecision is the outcome of one step.
type FAStateDecision struct {
	State     string
	Reason    string
	Detail    string
	Score     float64
	FromState string
	// Changed 为真时调用方写一行流水；抑制窗口内它是 false（状态保持原样）。
	Changed bool
	// UnknownMembers 列出被超时判成 unknown 的成员，便于运维定位"哪台不报数了"。
	UnknownMembers []uint64
	// Next 是下一次调用要带回来的 pending（含本次累积的样本数）。
	Next FAStatePending
}

// EffectiveDebounce fills production defaults.
//
// 默认值取自 PRD FR-105 边界：「抖动不刷状态：连续 3 个样本或 2 分钟一致才迁移」。
func EffectiveDebounce(d FAStateDebounce) FAStateDebounce {
	if d.Samples <= 0 {
		d.Samples = 3
	}
	if d.Window <= 0 {
		d.Window = 2 * time.Minute
	}
	return d
}

// DefaultFAUnknownTimeout is PRD FR-105's "关键成员 10 分钟无样本 → unknown".
const DefaultFAUnknownTimeout = 10 * time.Minute

// ParseFAStateGroups decodes redundancy_rules_json into rewrite rules.
//
// 空串、非法 JSON、非正整数都被忽略：一条坏的组规则宁可退化成 n=1 的兜底，
// 也不要让整个循环因为一行数据停摆。
func ParseFAStateGroups(raw string) []RedundancyGroupRule {
	if raw == "" || raw == "{}" {
		return nil
	}
	var m map[string]int
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	out := make([]RedundancyGroupRule, 0, len(m))
	for name, n := range m {
		if name == "" || n <= 0 {
			continue
		}
		out = append(out, RedundancyGroupRule{Name: name, MinAvailable: n})
	}
	// map 迭代无序 → 排序保证 Evaluate 的 Detail 与测试可复现。
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Name < out[j-1].Name; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// EvaluateFAState applies unknown timeout + derivation + debounce.
func EvaluateFAState(in FAStateEvalInput) FAStateDecision {
	debounce := EffectiveDebounce(in.Debounce)
	timeout := in.UnknownTimeout
	if timeout <= 0 {
		timeout = DefaultFAUnknownTimeout
	}
	if in.Fa == nil {
		return FAStateDecision{FromState: in.Prev.State, Next: in.Prev}
	}

	faInput, unknown := faStateInputFrom(in, timeout)

	res := DeriveFAState(faInput)
	// N-01: the reason persisted on the FA must describe the state that is
	// actually in force. While a candidate is being debounced, `res.Reason`
	// belongs to the *candidate* (e.g. down/all_normal is contradictory), so
	// keep the last committed reason instead. Fall back to the entity's stored
	// reason, then to the candidate only when no committed reason is known at
	// all (legacy in-memory pending constructed without Reason).
	committedReason := in.Prev.Reason
	if committedReason == "" && in.Fa != nil && in.Fa.State == in.Prev.State {
		committedReason = in.Fa.StateReason
	}
	if committedReason == "" {
		committedReason = res.Reason
	}
	out := FAStateDecision{
		Score:          res.Score,
		FromState:      in.Prev.State,
		Reason:         res.Reason,
		Detail:         res.Detail,
		UnknownMembers: unknown,
	}

	// 首次评估：没有"原状态"，直接生效（否则新功能体要等 3 个周期才出现第一条
	// 状态，页面上一片 unknown）。
	if in.Prev.State == "" {
		out.State = res.State
		out.Changed = true
		out.Next = FAStatePending{State: res.State, Reason: res.Reason}
		return out
	}

	// 状态没变：清掉候选，不写流水；原因保持上一次已生效的值（N-01）。
	if res.State == in.Prev.State {
		out.State = in.Prev.State
		out.Reason = committedReason
		out.Changed = false
		out.Next = FAStatePending{State: in.Prev.State, Reason: committedReason}
		return out
	}

	// 候选累积：同一个候选才累加，换候选就重新计数。
	next := FAStatePending{State: in.Prev.State, Reason: committedReason, PendingState: res.State, PendingSince: in.Now, PendingSamples: 1}
	if in.Prev.PendingState == res.State {
		next.PendingSince = in.Prev.PendingSince
		next.PendingSamples = in.Prev.PendingSamples + 1
	}

	// 确认条件：样本数够了，或者候选已经持续够久。
	// 注意 Since 为零值（理论上不会）时不满足时间条件，只靠样本数。
	longEnough := !next.PendingSince.IsZero() && in.Now.Sub(next.PendingSince) >= debounce.Window
	if next.PendingSamples >= debounce.Samples || longEnough {
		out.State = res.State
		out.Reason = res.Reason
		out.Changed = true
		out.Next = FAStatePending{State: res.State, Reason: res.Reason}
		return out
	}

	// 抑制窗口内：保持原状态与原原因（N-01），不写流水，但**把候选带回下一次**。
	out.State = in.Prev.State
	out.Reason = committedReason
	out.Changed = false
	out.Next = next
	return out
}

// faStateInputFrom converts the live snapshot into a derivation input, applying
// the unknown timeout on the way.
func faStateInputFrom(in FAStateEvalInput, timeout time.Duration) (FAStateInput, []uint64) {
	// 组规则的唯一来源是实例列（D-06 快照）。in.Groups 只是给测试/特殊调用
	// 留的显式覆盖；正常路径（循环）不传，由这里就地解析，避免"调用方忘了传
	// 组规则 → 悄悄退化成 n=1"这种静默降级。
	groups := in.Groups
	if groups == nil && in.Fa != nil {
		groups = ParseFAStateGroups(in.Fa.RedundancyRulesJSON)
	}
	input := FAStateInput{
		Pattern:             in.Fa.Pattern,
		MinRequired:         in.Fa.MinRequired,
		Groups:              groups,
		MaintenanceOverride: in.Maintenance,
	}
	var unknown []uint64
	for _, m := range in.Live.Members {
		state := m.State
		if stateStale(m.ObservedAt, in.Now, timeout) {
			state = mechops.StatusUnknown
			unknown = append(unknown, m.ResourceID)
		}
		input.Members = append(input.Members, MemberState{
			ResourceID:      m.ResourceID,
			Role:            m.Role,
			RedundancyGroup: m.RedundancyGroup,
			State:           state,
			Weight:          m.Weight,
		})
	}
	for _, c := range in.Live.Children {
		state := c.State
		if stateStale(c.ObservedAt, in.Now, timeout) {
			state = mechops.FaStateUnknown
			unknown = append(unknown, c.FaID)
		}
		input.Children = append(input.Children, ChildState{FaID: c.FaID, State: state, Weight: c.Weight})
	}
	return input, unknown
}

// stateStale reports whether an observation is too old to trust.
//
// 零值（从未采到）也算过期：一个从没上报过的成员如果按"正常"算，会让整条
// 功能体在没有任何数据的情况下显示 normal。
func stateStale(observed, now time.Time, timeout time.Duration) bool {
	if observed.IsZero() {
		return true
	}
	return now.Sub(observed) > timeout
}

// FAStateHistoryRow builds the append-only row for a decision that changed state.
func FAStateHistoryRow(fa *mechops.FunctionalAsset, d FAStateDecision, now time.Time) *mechops.FaStateHistory {
	if fa == nil {
		return nil
	}
	return &mechops.FaStateHistory{
		FunctionalAssetID: fa.ID,
		FaCode:            fa.FaCode,
		FromState:         d.FromState,
		ToState:           d.State,
		Reason:            truncateReason(d.Reason),
		Score:             d.Score,
		OccurredAt:        now.UTC(),
	}
}

// truncateReason keeps the column contract (varchar(64)) without a DB error.
func truncateReason(r string) string {
	const max = 64
	if len(r) <= max {
		return r
	}
	return r[:max]
}

// SnapshotRedundancyRules serialises a template's group rules for the instance.
//
// 空规则写成 "{}" 而不是 "null"：列的默认值就是 '{}'，让"没有组规则"只有一种
// 表示，读的地方不用判两种。
func SnapshotRedundancyRules(rules map[string]int) string {
	if len(rules) == 0 {
		return "{}"
	}
	b, err := json.Marshal(rules)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// describeGroups is used by tests and logs; kept unexported.
func describeGroups(rules []RedundancyGroupRule) string {
	if len(rules) == 0 {
		return "none"
	}
	out := ""
	for i, r := range rules {
		if i > 0 {
			out += ","
		}
		out += fmt.Sprintf("%s>=%d", r.Name, r.MinAvailable)
	}
	return out
}
