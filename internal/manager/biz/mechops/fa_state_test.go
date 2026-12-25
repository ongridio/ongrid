package mechops

import (
	"math"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// T-12 的验收：PRD FR-105 的三个算例 + 五条边界。
//
// 断言钉在「状态 + reason 码 + 关键数字」上，而不是「有返回值」：
// 上一批出现过把判定对象删掉仍然全绿的恒真式，所以每个用例都写清
// 「什么坏了 → 为什么是这个状态」。
// ---------------------------------------------------------------------------

func requiredMember(id uint64, state string) MemberState {
	return MemberState{ResourceID: id, Role: mechops.FaMemberRequired, State: state}
}

func redundantMember(id uint64, group, state string) MemberState {
	return MemberState{ResourceID: id, Role: mechops.FaMemberRedundant, RedundancyGroup: group, State: state}
}

func optionalMember(id uint64, state string) MemberState {
	return MemberState{ResourceID: id, Role: mechops.FaMemberOptional, State: state}
}

func childFA(id uint64, state string) ChildState {
	return ChildState{FaID: id, State: state}
}

// fs builds a score expectation. nil (the zero value) means "do not check":
// 用标量的话「忘了写」和「期望 0」分不开，上一版就是这么假绿的。
func fs(v float64) *float64 { return &v }

type want struct {
	state  string
	reason string
	// score nil = 不检查；否则按 1e-9 容差比对。
	score *float64
	// detail is a substring the human sentence must contain ("" = skip).
	detail string
}

func check(t *testing.T, got FAStateResult, w want) {
	t.Helper()
	if got.State != w.state {
		t.Fatalf("state = %q, want %q (reason=%q detail=%q)", got.State, w.state, got.Reason, got.Detail)
	}
	if got.Reason != w.reason {
		t.Fatalf("reason = %q, want %q (detail=%q)", got.Reason, w.reason, got.Detail)
	}
	if w.score != nil && math.Abs(got.Score-*w.score) > 1e-9 {
		t.Fatalf("score = %v, want %v (detail=%q)", got.Score, *w.score, got.Detail)
	}
	if w.detail != "" && !strings.Contains(got.Detail, w.detail) {
		t.Fatalf("detail = %q, want it to contain %q", got.Detail, w.detail)
	}
	// 打印实际值：`go test -v` 里能直接对照 PRD 期望，评审不用去读断言。
	t.Logf("actual: state=%s reason=%s score=%.4f detail=%q", got.State, got.Reason, got.Score, got.Detail)
}

// TestDeriveFAState_PRD1_TunnelFan 是 PRD 算例一：隧道风机 2/3。
//
//	3 台风机（冗余组 fan，min_required=2）：坏 1 台 → degraded；坏 2 台 → down。
func TestDeriveFAState_PRD1_TunnelFan(t *testing.T) {
	fans := func(states ...string) []MemberState {
		out := make([]MemberState, 0, len(states))
		for i, s := range states {
			out = append(out, redundantMember(uint64(101+i), "fan", s))
		}
		return out
	}
	base := FAStateInput{Pattern: mechops.FaPatternSegment, MinRequired: 2}

	t.Run("one_fan_down_is_degraded", func(t *testing.T) {
		in := base
		in.Members = fans("normal", "normal", "down")
		got := DeriveFAState(in)
		check(t, got, want{
			// 丢了一件、但可用数仍在 min_required 之上 → 冗余受损（不是 degraded_partial：
			// partial 留给「没人丢、只是跑在降级状态」那一种）。
			state: mechops.FaStateDegraded, reason: FaReasonRedundancyImpaired,
			score: fs(2.0 / 3.0), detail: "2 of 3",
		})
	})

	t.Run("two_fans_down_is_down", func(t *testing.T) {
		in := base
		in.Members = fans("normal", "down", "down")
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonBelowMinRequired,
			score: fs(1.0 / 3.0), detail: "below min_required 2",
		})
	})

	t.Run("all_fans_up_is_normal", func(t *testing.T) {
		in := base
		in.Members = fans("normal", "normal", "normal")
		check(t, DeriveFAState(in), want{state: mechops.FaStateNormal, reason: FaReasonAllNormal, score: fs(1)})
	})

	// 同一个算例，但把「3 台中至少 2 台」显式声明成冗余组规则：判定不变，
	// 只是 reason 从「低于 min_required」变成「冗余组低于最小值」——两者都是
	// PRD 状态字典里 down 的那一条。
	t.Run("declared_group_min_two_gives_redundancy_reason", func(t *testing.T) {
		in := base
		in.Members = fans("normal", "down", "down")
		in.Groups = []RedundancyGroupRule{{Name: "fan", MinAvailable: 2}}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonRedundancyBelowMin,
			score: fs(1.0 / 3.0), detail: `"fan" has 1 available, below its minimum 2`,
		})
	})
}

// TestDeriveFAState_PRD2_DualRSU 是 PRD 算例二：双 RSU 1/2。
//
//	两台 RSU 属同一冗余组（n_of_m=1），另有 1 台必需件正常：
//	坏 1 台 RSU → degraded（不是 down）；两台都坏 → down。
func TestDeriveFAState_PRD2_DualRSU(t *testing.T) {
	base := FAStateInput{
		Pattern:     mechops.FaPatternChannel,
		MinRequired: 3,
		Members:     []MemberState{requiredMember(200, "normal")},
	}

	t.Run("one_rsu_down_is_degraded_not_down", func(t *testing.T) {
		in := base
		in.Members = append(append([]MemberState{}, base.Members...),
			redundantMember(201, "rsu", "normal"),
			redundantMember(202, "rsu", "down"),
		)
		got := DeriveFAState(in)
		// 关键：这一条是 degraded，不是 down。「丢一台还能服务」正是冗余组的
		// 意义，把它判成 down 会让双 RSU 每次坏一台就报全断。
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonRedundancyImpaired,
			score: fs(2.0 / 3.0), detail: "2 of 3",
		})
	})

	t.Run("both_rsu_down_is_down", func(t *testing.T) {
		in := base
		in.Members = append(append([]MemberState{}, base.Members...),
			redundantMember(201, "rsu", "down"),
			redundantMember(202, "rsu", "unknown"),
		)
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonRedundancyBelowMin,
			score: fs(1.0 / 3.0), detail: `"rsu" has 0 available`,
		})
	})

	t.Run("explicit_group_rule_one_of_two_still_degraded", func(t *testing.T) {
		in := base
		in.Members = append(append([]MemberState{}, base.Members...),
			redundantMember(201, "rsu", "normal"),
			redundantMember(202, "rsu", "down"),
		)
		in.Groups = []RedundancyGroupRule{{Name: "rsu", MinAvailable: 1}}
		check(t, DeriveFAState(in), want{
			state: mechops.FaStateDegraded, reason: FaReasonRedundancyImpaired, score: fs(2.0 / 3.0),
		})
	})

	t.Run("all_up_is_normal", func(t *testing.T) {
		in := base
		in.Members = append(append([]MemberState{}, base.Members...),
			redundantMember(201, "rsu", "normal"),
			redundantMember(202, "rsu", "normal"),
		)
		check(t, DeriveFAState(in), want{state: mechops.FaStateNormal, reason: FaReasonAllNormal, score: fs(1)})
	})
}

// TestDeriveFAState_PRD3_TollStation 是 PRD 算例三：收费站 6/8 车道。
//
//	节点型的组成件是子功能体：8 个车道子 FA，6 个正常 → 0.75 ≥ 0.6 → degraded；
//	4 个正常 → 0.5 < 0.6 → down。
func TestDeriveFAState_PRD3_TollStation(t *testing.T) {
	lanes := func(up, down int) []ChildState {
		out := make([]ChildState, 0, up+down)
		for i := 0; i < up; i++ {
			out = append(out, childFA(uint64(300+i), mechops.FaStateNormal))
		}
		for i := 0; i < down; i++ {
			out = append(out, childFA(uint64(400+i), mechops.FaStateDown))
		}
		return out
	}
	base := FAStateInput{Pattern: mechops.FaPatternNode, MinRequired: 1}

	t.Run("six_of_eight_is_degraded", func(t *testing.T) {
		in := base
		in.Children = lanes(6, 2)
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonWeightedDegraded,
			score: fs(0.75), detail: "weighted availability 0.75",
		})
	})

	t.Run("four_of_eight_is_down", func(t *testing.T) {
		in := base
		in.Children = lanes(4, 4)
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonWeightedBelowTreshold,
			score: fs(0.5), detail: "below 0.60",
		})
	})

	t.Run("all_eight_is_normal", func(t *testing.T) {
		in := base
		in.Children = lanes(8, 0)
		check(t, DeriveFAState(in), want{state: mechops.FaStateNormal, reason: FaReasonAllNormal, score: fs(1)})
	})

	// 节点型也可以由设备组成（附录 B 里 7 类模板就是这样）：成员与子功能体
	// 用同一套权重求和，degraded 的子件按 0.5 计。
	t.Run("members_and_children_share_the_same_weight", func(t *testing.T) {
		in := base
		in.Members = []MemberState{requiredMember(500, "online")}
		in.Children = []ChildState{childFA(501, mechops.FaStateDegraded)}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonWeightedDegraded,
			score: fs(0.75), detail: "2 component(s)",
		})
	})
}

// TestDeriveFAState_RequiredMissingAlwaysDown 是全局规则：必需件不可用即 down，
// 与 min_required 是多少无关（PRD 状态字典：down = 必需件故障**或**冗余低于最小值）。
func TestDeriveFAState_RequiredMissingAlwaysDown(t *testing.T) {
	t.Run("segment_with_enough_members_still_down", func(t *testing.T) {
		// 3 台里 2 台可用、min_required=1 —— 数量上完全够，但其中一台是必需件。
		in := FAStateInput{
			Pattern:     mechops.FaPatternSegment,
			MinRequired: 1,
			Members: []MemberState{
				requiredMember(601, "normal"),
				requiredMember(602, "normal"),
				requiredMember(603, "offline"),
			},
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonRequiredUnavailable,
			score: fs(2.0 / 3.0), detail: "603",
		})
	})

	t.Run("channel_required_down_is_down", func(t *testing.T) {
		in := FAStateInput{
			Pattern:     mechops.FaPatternChannel,
			MinRequired: 1,
			Members:     []MemberState{requiredMember(611, "unreachable")},
		}
		check(t, DeriveFAState(in), want{
			state: mechops.FaStateDown, reason: FaReasonRequiredUnavailable, detail: "611",
		})
	})

	t.Run("unlabelled_role_counts_as_required", func(t *testing.T) {
		// 角色为空 = 调用方漏标。宁可判 down，也不要静默跳过一台坏的设备。
		in := FAStateInput{
			Pattern:     mechops.FaPatternSegment,
			MinRequired: 1,
			Members: []MemberState{
				{ResourceID: 621, State: "normal"},
				{ResourceID: 622, State: "down"}, // 没写 Role
			},
		}
		check(t, DeriveFAState(in), want{
			state: mechops.FaStateDown, reason: FaReasonRequiredUnavailable, detail: "622",
		})
	})
}

// TestDeriveFAState_OptionalFailureDegradesButNeverDowns 锁住 FR-104 规则 2
// 「optional 是坏了只降级」。
//
// 分寸在于两个方向都不能过：
//
//	过松（optional 完全不参与）→ 模板里给收费站配的「票据打印机、站监控」等于
//	不存在，运营看不到它坏了；
//	过紧（optional 参与 min_required / 加权）→ 一个可选件坏掉就能把功能体判成
//	down，与「坏了只降级」相反。
//
// 实现是「先按模式算完，再把 normal 拉成 degraded」，因此它只会降、不会砸。
func TestDeriveFAState_OptionalFailureDegradesButNeverDowns(t *testing.T) {
	base := func(members ...MemberState) FAStateInput {
		return FAStateInput{Pattern: mechops.FaPatternSegment, MinRequired: 1, Members: members}
	}

	t.Run("optional_down_required_ok_is_degraded", func(t *testing.T) {
		in := base(
			requiredMember(701, "normal"),
			optionalMember(702, "down"),
			optionalMember(703, "unknown"),
			optionalMember(704, "offline"),
			optionalMember(705, "normal"),
		)
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonOptionalImpaired,
			// 得分只算组成件（required + redundant）：optional 再好也不能把分拉满，
			// 再坏也不能把分拉下来。
			score: fs(1), detail: "702, 703, 704",
		})
	})

	t.Run("all_good_is_normal", func(t *testing.T) {
		in := base(
			requiredMember(711, "normal"),
			optionalMember(712, "normal"),
		)
		check(t, DeriveFAState(in), want{
			state: mechops.FaStateNormal, reason: FaReasonAllNormal, score: fs(1),
		})
	})

	t.Run("required_down_wins_over_optional", func(t *testing.T) {
		in := base(
			requiredMember(721, "down"),
			optionalMember(722, "down"),
		)
		got := DeriveFAState(in)
		// required 优先：reason 必须指向 required，不能是 optional_impaired。
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonRequiredUnavailable, detail: "721",
		})
	})

	t.Run("redundancy_below_min_wins_over_optional", func(t *testing.T) {
		in := base(
			requiredMember(731, "normal"),
			redundantMember(732, "rsu", "down"),
			redundantMember(733, "rsu", "down"),
			optionalMember(734, "down"),
		)
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonRedundancyBelowMin, detail: `"rsu" has 0 available`,
		})
	})
}

// TestDeriveFAState_SegmentDegradedSources 把 segment 的 degraded 来源钉死成三类：
// 丢件但仍在底线之上、有人跑在降级状态、以及 optional 损坏。第三类由上面那个
// 用例覆盖，这里覆盖前两类 —— 特别是「不能被 below_min_required 吞掉」。
func TestDeriveFAState_SegmentDegradedSources(t *testing.T) {
	base := FAStateInput{Pattern: mechops.FaPatternSegment, MinRequired: 2}

	t.Run("redundant_down_but_group_still_ok_is_degraded_not_down", func(t *testing.T) {
		// 三台风机同组、min_required=2：坏 1 台仍在底线之上，而且是冗余组内的损失，
		// 所以是 redundancy_impaired，不是 below_min_required。
		in := base
		in.Groups = []RedundancyGroupRule{{Name: "fan", MinAvailable: 1}}
		in.Members = []MemberState{
			redundantMember(741, "fan", "normal"),
			redundantMember(742, "fan", "normal"),
			redundantMember(743, "fan", "down"),
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonRedundancyImpaired,
			score: fs(2.0 / 3.0), detail: "2 of 3 component(s) available",
		})
	})

	t.Run("member_degraded_is_degraded_partial", func(t *testing.T) {
		// 一件没丢，但有一台跑在 degraded：服务在，质量掉了。
		in := base
		in.Members = []MemberState{
			requiredMember(751, "normal"),
			requiredMember(752, "degraded"),
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonDegradedPartial,
			score: fs(0.75), detail: "1 of 2 component(s) are fully available",
		})
	})

	t.Run("all_good_is_normal", func(t *testing.T) {
		in := base
		in.Members = []MemberState{
			requiredMember(761, "normal"),
			requiredMember(762, "normal"),
		}
		check(t, DeriveFAState(in), want{
			state: mechops.FaStateNormal, reason: FaReasonAllNormal, score: fs(1),
		})
	})

	// 组规则独立于 min_required：这里 min_required=1、可用数 1 也已经满足，
	// 但风机组的「至少 2 台」没有满足 —— 仍然是 down（PRD：down = 必需件故障
	// **或**冗余低于最小值）。这一条同时是「把组检查删掉」的变异靶子：
	// 删掉之后这里会变成 degraded，用例立刻红。
	t.Run("group_min_above_min_required_still_downs", func(t *testing.T) {
		in := FAStateInput{
			Pattern:     mechops.FaPatternSegment,
			MinRequired: 1,
			Groups:      []RedundancyGroupRule{{Name: "fan", MinAvailable: 2}},
			Members: []MemberState{
				redundantMember(771, "fan", "normal"),
				redundantMember(772, "fan", "down"),
				redundantMember(773, "fan", "down"),
			},
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonRedundancyBelowMin,
			detail: `"fan" has 1 available, below its minimum 2`,
		})
	})
}

// TestDeriveFAState_UnknownCountsAsUnavailable 是 FR-105 边界第 1 条：
// 缺数据不等于正常，unknown 按不可用计（不是跳过）。
func TestDeriveFAState_UnknownCountsAsUnavailable(t *testing.T) {
	members := []MemberState{
		redundantMember(801, "loop", "normal"),
		redundantMember(802, "loop", "normal"),
		redundantMember(803, "loop", "unknown"),
	}

	t.Run("unknown_does_not_count_towards_min_required", func(t *testing.T) {
		in := FAStateInput{Pattern: mechops.FaPatternSegment, MinRequired: 3, Members: members}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonBelowMinRequired,
			score: fs(2.0 / 3.0), detail: "2 of 3",
		})
	})

	t.Run("unknown_still_blocks_normal", func(t *testing.T) {
		in := FAStateInput{Pattern: mechops.FaPatternSegment, MinRequired: 2, Members: members}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonRedundancyImpaired, score: fs(2.0 / 3.0),
		})
	})

	t.Run("empty_state_string_is_unknown", func(t *testing.T) {
		in := FAStateInput{
			Pattern:     mechops.FaPatternChannel,
			MinRequired: 1,
			Members:     []MemberState{requiredMember(811, "")},
		}
		check(t, DeriveFAState(in), want{
			state: mechops.FaStateDown, reason: FaReasonRequiredUnavailable, detail: "811",
		})
	})
}

// TestDeriveFAState_NoComponentIsDown：没有组成件不可能是 normal。
func TestDeriveFAState_NoComponentIsDown(t *testing.T) {
	for _, pattern := range mechops.AllFaPatterns() {
		pattern := pattern
		t.Run(pattern, func(t *testing.T) {
			got := DeriveFAState(FAStateInput{Pattern: pattern, MinRequired: 1})
			check(t, got, want{
				state: mechops.FaStateDown, reason: FaReasonNoComponent, detail: pattern,
			})
		})
	}

	t.Run("only_optional_members_is_still_empty", func(t *testing.T) {
		in := FAStateInput{
			Pattern:     mechops.FaPatternSegment,
			MinRequired: 1,
			Members:     []MemberState{optionalMember(901, "normal")},
		}
		check(t, DeriveFAState(in), want{state: mechops.FaStateDown, reason: FaReasonNoComponent})
	})
}

// TestDeriveFAState_MaintenanceOverride：maintenance 只透传，不推断。
func TestDeriveFAState_MaintenanceOverride(t *testing.T) {
	in := FAStateInput{
		Pattern:             mechops.FaPatternSegment,
		MinRequired:         3,
		MaintenanceOverride: true,
		// 成员全坏也不影响：有计划工单覆盖时，检修不背锅。
		Members: []MemberState{requiredMember(1001, "down")},
	}
	check(t, DeriveFAState(in), want{
		state: mechops.FaStateMaintenance, reason: FaReasonMaintenanceOverride,
	})
}

// TestDeriveFAState_SystemPeers：系统型是「主备/环网」，丢一部分是 degraded，
// 全断才是 down。
func TestDeriveFAState_SystemPeers(t *testing.T) {
	base := FAStateInput{Pattern: mechops.FaPatternSystem, MinRequired: 1}

	t.Run("two_required_peers_one_down_is_down", func(t *testing.T) {
		in := base
		in.Members = []MemberState{requiredMember(1101, "normal"), requiredMember(1102, "down")}
		// 两个都是 required，缺一个就是 down —— 系统型要表达主备，就得把备用
		// 标成 redundant（下面的用例），这条锁的是「required 优先」。
		check(t, DeriveFAState(in), want{
			state: mechops.FaStateDown, reason: FaReasonRequiredUnavailable, detail: "1102",
		})
	})

	t.Run("standby_peer_down_is_degraded", func(t *testing.T) {
		in := base
		in.Members = []MemberState{
			requiredMember(1111, "normal"),
			redundantMember(1112, "peer", "down"),
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonRedundancyImpaired,
			score: fs(0.5), detail: "serving on 1 of 2",
		})
	})

	t.Run("all_peers_down_is_down", func(t *testing.T) {
		in := base
		in.Members = []MemberState{
			redundantMember(1121, "peer", "down"),
			redundantMember(1122, "peer", "down"),
		}
		got := DeriveFAState(in)
		// 系统型走模式规则而不是组规则：组全灭就是全断，reason 是 all_components_down。
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonAllComponentsDown,
			score: fs(0), detail: "all 2 component(s) are unavailable",
		})
	})
}

// TestDeriveFAState_RetiredMemberIgnored：退役设备不参与组成（PRD 3.1）。
func TestDeriveFAState_RetiredMemberIgnored(t *testing.T) {
	in := FAStateInput{
		Pattern:     mechops.FaPatternSegment,
		MinRequired: 2,
		Members: []MemberState{
			redundantMember(1201, "lamp", "normal"),
			redundantMember(1202, "lamp", "normal"),
			redundantMember(1203, "lamp", mechops.LifecycleRetired),
		},
	}
	// 若把 retired 计成不可用，这里会是 degraded（2 of 3）；正确结果是 normal。
	check(t, DeriveFAState(in), want{state: mechops.FaStateNormal, reason: FaReasonAllNormal, score: fs(1)})
}

// TestDeriveFAState_DetailIsDeterministic 防「顺序依赖」：同样的输入调两次，
// Detail 必须逐字相同（不能用 map 迭代拼字符串）。
func TestDeriveFAState_DetailIsDeterministic(t *testing.T) {
	in := FAStateInput{
		Pattern:     mechops.FaPatternChannel,
		MinRequired: 1,
		Members: []MemberState{
			requiredMember(1301, "down"),
			requiredMember(1302, "offline"),
			requiredMember(1303, "unknown"),
		},
	}
	first := DeriveFAState(in)
	for i := 0; i < 20; i++ {
		if got := DeriveFAState(in); got.Detail != first.Detail {
			t.Fatalf("detail is not deterministic: %q vs %q", got.Detail, first.Detail)
		}
	}
	if !strings.Contains(first.Detail, "1301, 1302, 1303") {
		t.Fatalf("detail = %q, want the ids in input order", first.Detail)
	}
}

// TestDeriveFAState_OptionalDoesNotEnterMinRequired 锁住 optional 的**双口径**
// （架构师冻结口径时提的那条交叉约束）：
//
//	① 不进 min_required 的分子与分母 —— min_required 只数「required + 冗余组」，
//	  optional 坏了不会把可用数拉低，所以永远不该因此变成 down；
//	② 但要进 degraded 判定 —— optional 任一损坏，FA 至少 degraded。
//
// 两个方向都被钉住了：只做②不做① → optional 坏掉会 down；只做①不做② → optional
// 等于不存在。断言 Score 是关键证据：Score 只由组成件（required + 冗余组）算出，
// 它不随 optional 变化，就说明 optional 没进分母。
func TestDeriveFAState_OptionalDoesNotEnterMinRequired(t *testing.T) {
	// 风机是三台一组的冗余件，不是「少一台就不算服务」的必需件：
	// 建模成 required 会让「坏一台」直接等于 down（那是第 4 条子用例的语义）。
	fanBank := func(down int) []MemberState {
		out := make([]MemberState, 0, 3)
		for i := 0; i < 3; i++ {
			state := "normal"
			if i < down {
				state = "down"
			}
			out = append(out, redundantMember(uint64(950+i), "fan", state))
		}
		return out
	}

	t.Run("required_ok_optional_all_down_is_degraded_not_down", func(t *testing.T) {
		in := FAStateInput{
			Pattern:     mechops.FaPatternSegment,
			MinRequired: 1,
			Members: []MemberState{
				requiredMember(960, "normal"),
				optionalMember(961, "down"),
				optionalMember(962, "down"),
			},
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonOptionalImpaired,
			// 组成件只有 1 台 required 且全好 → 1.0；optional 全坏没有把它拉下来。
			score: fs(1), detail: "optional member(s) unavailable: 961, 962",
		})
	})

	t.Run("fan_bank_one_down_plus_optional_all_down_stays_degraded", func(t *testing.T) {
		// 就是 team-lead 给的形状：3 台风扇、min_required=2、坏 1 台 + 2 台补光灯全坏。
		// 组成件可用 2 台 == min_required，没被 optional 拖破底线 → 只能 degraded。
		in := FAStateInput{
			Pattern:     mechops.FaPatternSegment,
			MinRequired: 2,
			Members: append(fanBank(1),
				optionalMember(970, "down"),
				optionalMember(971, "offline"),
			),
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonRedundancyImpaired,
			score: fs(2.0 / 3.0), detail: "2 of 3 component(s) available, at or above min_required 2",
		})
	})

	t.Run("node_with_many_optional_down_never_goes_down", func(t *testing.T) {
		// 最尖的一条：节点型按加权算。若 optional 进了加权分母，
		// 2 个正常子件 / (2 + 8) = 0.2 < 0.6 → down；正确实现是组成件 1.0、
		// 只是被 optional 拉成 degraded。
		opts := make([]MemberState, 0, 8)
		for i := 0; i < 8; i++ {
			opts = append(opts, optionalMember(uint64(980+i), "down"))
		}
		in := FAStateInput{
			Pattern:     mechops.FaPatternNode,
			MinRequired: 1,
			Children: []ChildState{
				childFA(990, mechops.FaStateNormal),
				childFA(991, mechops.FaStateNormal),
			},
			Members: opts,
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDegraded, reason: FaReasonOptionalImpaired, score: fs(1),
		})
	})

	// ⚠️ 这一条与「3 台风扇全部 required、坏 1 台 → degraded」的说法**相反**。
	// 风机建模成 required = 「少了这台就不算服务」，按裁决 1/2 与 PRD 状态字典
	// （down = 必需件故障或冗余低于最小值）它必然是 down。要让它 degraded，风机
	// 必须建模成冗余组（上面两条子用例），或者产品口径改写 PRD 那句话。
	t.Run("required_member_down_is_down_not_degraded", func(t *testing.T) {
		in := FAStateInput{
			Pattern:     mechops.FaPatternSegment,
			MinRequired: 2,
			Members: []MemberState{
				requiredMember(900, "normal"),
				requiredMember(901, "normal"),
				requiredMember(902, "down"),
			},
		}
		got := DeriveFAState(in)
		check(t, got, want{
			state: mechops.FaStateDown, reason: FaReasonRequiredUnavailable, detail: "902",
		})
	})
}
