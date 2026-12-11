package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-12「功能体状态推导」纯函数的五条关键口径 + PRD 三个算例 +
// 边界，以及 engineer 的 38 个子用例有没有恒真式。
//
// 为什么 fa_state_test.go 之外还要写这一份：
//   - 它的 optional 用例都只断言 state/reason，**没有一条断言「Score 不随
//     optional 变化」**，也没有一条从 detail 的 "N of M" 里读出 M —— 而 M 才是
//     "optional 有没有混进组成件"最硬的证据（state 可以用别的路径凑对）。
//   - 它的 degraded 三源用例里，redundancy_impaired 与 degraded_partial 只在
//     segment 上各验一次，channel / system 的落点（:323/:330、:417/:424）
//     完全没有用例；三个 reason 也没有「同时成立时报哪个」的用例。
//   - system 不套组规则只在「组全灭」时验过（all_components_down），没有
//     「同一份输入换成 segment 就会 down」的对照组 —— 没有对照组就无法区分
//     "豁免" 与 "组检查根本没生效"。
//   - 节点型 `min_required` 被忽略（代码注释说 "node ignores it"）没有任何用例；
//     required 成员退役（不是冗余件退役）也没有用例。
//   - 组名的 trim 只做在成员侧、不做在规则侧（fa_state.go:540-580），带空白的
//     组名会静默把 n 降成 1；没有任何用例覆盖「声明了组最小 N 但没生效」。
// ---------------------------------------------------------------------------

import (
	"math"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// --- 构造器（自有，避免与 fa_state_test.go 的同名 helper 冲突） -------------

func s1Req(id uint64, state string) MemberState {
	return MemberState{ResourceID: id, Role: mechops.FaMemberRequired, State: state}
}

func s1Red(id uint64, group, state string) MemberState {
	return MemberState{ResourceID: id, Role: mechops.FaMemberRedundant, RedundancyGroup: group, State: state}
}

func s1Opt(id uint64, state string) MemberState {
	return MemberState{ResourceID: id, Role: mechops.FaMemberOptional, State: state}
}

func s1Child(id uint64, state string) ChildState {
	return ChildState{FaID: id, State: state}
}

// s1Assert 严格比状态 + reason +（可选）score；不给默认值，漏写就是编译期的事。
func s1Assert(t *testing.T, label string, got FAStateResult, state, reason string) {
	t.Helper()
	if got.State != state || got.Reason != reason {
		t.Fatalf("%s: state=%q reason=%q, want state=%q reason=%q (detail=%q)",
			label, got.State, got.Reason, state, reason, got.Detail)
	}
}

// s1AssertScore 用 1e-9 容差比对加权分。
func s1AssertScore(t *testing.T, label string, got FAStateResult, want float64) {
	t.Helper()
	if math.Abs(got.Score-want) > 1e-9 {
		t.Fatalf("%s: score = %.6f, want %.6f (detail=%q)", label, got.Score, want, got.Detail)
	}
}

// ===========================================================================
// 怀疑 1：optional 的双口径交叉
// ===========================================================================

// TestS1OptionalDoesNotEnterTheDenominator 用三种互相独立的证据证明 optional
// 没有混进组成件：state 不因此变 down、Score 不因此变化、detail 里的 M 不变。
func TestS1OptionalDoesNotEnterTheDenominator(t *testing.T) {
	t.Run("required_ok_plus_two_optional_down_is_degraded_not_down", func(t *testing.T) {
		// 3 台 required（min_required=2）+ 2 台 optional 全坏。
		// 若 optional 进了 faComponents，avail 会变成 3/5 里 … 其实更关键的是
		// 若 optional 进了「必需件」判定，这里会直接 down。
		in := FAStateInput{
			Pattern:     mechops.FaPatternSegment,
			MinRequired: 2,
			Members: []MemberState{
				s1Req(1001, "normal"), s1Req(1002, "normal"), s1Req(1003, "normal"),
				s1Opt(1101, "down"), s1Opt(1102, "down"),
			},
		}
		got := DeriveFAState(in)
		s1Assert(t, "optional 全坏", got, mechops.FaStateDegraded, FaReasonOptionalImpaired)
		// 组成件只有那 3 台 required，全好 → 加权分必须是 1.0。
		// 若 optional 混进分母，这里会是 3/5=0.6 或更低。
		s1AssertScore(t, "optional 不进加权分母", got, 1.0)
		if want := "optional member(s) unavailable: 1101, 1102"; got.Detail != want {
			t.Fatalf("detail = %q, want %q", got.Detail, want)
		}
	})

	t.Run("detail_M_is_component_count_not_member_count", func(t *testing.T) {
		// 这条是 M 的直接读数：3 台组成件（1 台 degraded → 2 台完全可用）+ 5 台
		// optional 常态。detail 必须说 "2 of 3"，说 "2 of 8" 就是 optional 进了分母。
		members := []MemberState{
			s1Req(1201, "normal"), s1Req(1202, "normal"), s1Req(1203, "degraded"),
		}
		for i := 0; i < 5; i++ {
			members = append(members, s1Opt(uint64(1300+i), "normal"))
		}
		got := DeriveFAState(FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 2, Members: members,
		})
		s1Assert(t, "1 degraded + 5 optional", got, mechops.FaStateDegraded, FaReasonDegradedPartial)
		if want := "2 of 3 component(s) are fully available"; got.Detail != want {
			t.Fatalf("detail = %q, want %q（M 必须是组成件数 3，不是成员数 8）", got.Detail, want)
		}
		s1AssertScore(t, "3 台组成件 2 全好 1 降级", got, (1.0+1.0+0.5)/3)
	})

	t.Run("score_is_invariant_to_optional_state", func(t *testing.T) {
		// 同一份组成件（3 台 required 全好），只改 2 台 optional 的状态：
		// Score 一纳秒都不许动。组成件全好 → 模式规则给 normal，所以 optional
		// 这一层才有机会把 normal 拉成 degraded。
		base := []MemberState{
			s1Req(1401, "normal"), s1Req(1402, "normal"), s1Req(1403, "normal"),
		}
		allUp := FAStateInput{Pattern: mechops.FaPatternSegment, MinRequired: 2}
		allUp.Members = append(append([]MemberState{}, base...), s1Opt(1501, "normal"), s1Opt(1502, "normal"))
		allDead := FAStateInput{Pattern: mechops.FaPatternSegment, MinRequired: 2}
		allDead.Members = append(append([]MemberState{}, base...), s1Opt(1501, "down"), s1Opt(1502, "unknown"))

		a, b := DeriveFAState(allUp), DeriveFAState(allDead)
		if math.Abs(a.Score-b.Score) > 1e-12 {
			t.Fatalf("optional 从全好变全坏，Score 从 %.6f 变成 %.6f —— optional 进了加权分母",
				a.Score, b.Score)
		}
		// Score 不变但状态必须变：这才是「只降不砸」。
		s1Assert(t, "optional 全好", a, mechops.FaStateNormal, FaReasonAllNormal)
		s1Assert(t, "optional 全坏", b, mechops.FaStateDegraded, FaReasonOptionalImpaired)
	})

	t.Run("optional_never_downs_a_node_with_many_optional_down", func(t *testing.T) {
		// 节点型按加权算，是 optional 混进分母最容易被发现的地方：
		// 2 台正常子件 / (2 + 8 optional) = 0.2 < 0.6 会变 down。
		children := []ChildState{s1Child(1601, mechops.FaStateNormal), s1Child(1602, mechops.FaStateNormal)}
		members := make([]MemberState, 0, 8)
		for i := 0; i < 8; i++ {
			members = append(members, s1Opt(uint64(1700+i), "down"))
		}
		got := DeriveFAState(FAStateInput{
			Pattern: mechops.FaPatternNode, MinRequired: 1, Children: children, Members: members,
		})
		s1Assert(t, "node + 8 optional down", got, mechops.FaStateDegraded, FaReasonOptionalImpaired)
		s1AssertScore(t, "node 加权只算子件", got, 1.0)
	})

	t.Run("optional_down_never_wins_over_required_down", func(t *testing.T) {
		in := FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 1,
			Members: []MemberState{s1Req(1801, "down"), s1Opt(1802, "down")},
		}
		s1Assert(t, "required 与 optional 同时坏", DeriveFAState(in),
			mechops.FaStateDown, FaReasonRequiredUnavailable)
	})
}

// ===========================================================================
// 怀疑 2：优先级是结构保证还是 if 顺序碰巧
// ===========================================================================

// TestS1PriorityRequiredBeatsEverything 与 TestS1PriorityGroupBeatsOptional
// 钉住「靠前的规则靠前返回」。真正的结构性证据是变异实验（把 optional 判定
// 搬进 switch 之前），见报告；这里先把可观测行为钉死。
func TestS1PriorityRequiredBeatsEverything(t *testing.T) {
	// required 坏 + 冗余组跌破 + optional 坏 + 有 degraded 件，四件事同时发生。
	in := FAStateInput{
		Pattern:     mechops.FaPatternSegment,
		MinRequired: 1,
		Groups:      []RedundancyGroupRule{{Name: "fan", MinAvailable: 2}},
		Members: []MemberState{
			s1Req(1901, "normal"),
			s1Req(1902, "down"), // required 坏
			s1Red(1903, "fan", "down"),
			s1Red(1904, "fan", "degraded"), // 组只剩 1 台可用 < 2
			s1Opt(1905, "down"),            // optional 也坏
		},
	}
	s1Assert(t, "四者同时成立", DeriveFAState(in), mechops.FaStateDown, FaReasonRequiredUnavailable)
}

// TestS1PriorityGroupBeatsOptional 去掉 required 那一层，让冗余组当第一顺位。
//
// 三档对照，一起证明「优先级是结构性的」：
//
//	① 组没跌破、但丢了件、optional 也坏 → redundancy_impaired（丢件这一层先吃掉，
//	  optional 只在 normal 时才改写 reason，所以它连改写的资格都没有）
//	② 组跌破 + optional 坏 → redundancy_below_min（down 压过一切）
//	③ 没有丢件、只有 optional 坏 → optional_impaired（前两层都不成立时才轮到它）
func TestS1PriorityGroupBeatsOptional(t *testing.T) {
	groups := []RedundancyGroupRule{{Name: "fan", MinAvailable: 2}}

	// ① 组内可用 2 台（normal + degraded），min 2 达标；但整体丢了一台。
	in := FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1, Groups: groups,
		Members: []MemberState{
			s1Red(2001, "fan", "normal"),
			s1Red(2002, "fan", "down"),
			s1Red(2003, "fan", "degraded"),
			s1Opt(2004, "down"),
		},
	}
	s1Assert(t, "组未跌破 + 丢件 + optional 坏", DeriveFAState(in),
		mechops.FaStateDegraded, FaReasonRedundancyImpaired)

	// ② 组可用 1 台 < 2 → down，压过 optional。
	in2 := FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1, Groups: groups,
		Members: []MemberState{
			s1Red(2011, "fan", "normal"),
			s1Red(2012, "fan", "down"),
			s1Red(2013, "fan", "down"),
			s1Opt(2014, "down"),
		},
	}
	s1Assert(t, "组跌破 + optional 坏", DeriveFAState(in2), mechops.FaStateDown, FaReasonRedundancyBelowMin)

	// ③ 组成件全好，只有 optional 坏 → 这才轮到 optional_impaired。
	in3 := FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1, Groups: groups,
		Members: []MemberState{
			s1Red(2021, "fan", "normal"),
			s1Red(2022, "fan", "normal"),
			s1Opt(2023, "down"),
		},
	}
	s1Assert(t, "只有 optional 坏", DeriveFAState(in3), mechops.FaStateDegraded, FaReasonOptionalImpaired)

	// ④ 模式规则自己给出的 down（跌破 min_required）也必须压过 optional。
	// 这是「把 optional 判定提到 switch 之前」唯一会泄漏的那一层：required 与
	// 冗余组都是提前 return，而 below_min_required / weighted_below_threshold /
	// all_components_down 是 switch 里的结果 —— optional 若在不带 normal 门的情况下
	// 提到 switch 之前，这里就会从 down 掉成 degraded。
	in4 := FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 3,
		Members: []MemberState{
			s1Req(2031, "normal"), s1Req(2032, "normal"), s1Req(2033, "down"),
			s1Opt(2034, "down"),
		},
	}
	// 注意 2033 是 required，会先被 required 规则拦住；换成 redundant 才能
	// 让「跌破 min_required」成为唯一下因。
	in4.Members = []MemberState{
		s1Red(2041, "loop", "normal"), s1Red(2042, "loop", "normal"), s1Red(2043, "loop", "down"),
		s1Opt(2044, "down"),
	}
	s1Assert(t, "跌破 min_required + optional 坏", DeriveFAState(in4),
		mechops.FaStateDown, FaReasonBelowMinRequired)

	// ⑤ 节点型加权跌破阈值同理。
	in5 := FAStateInput{
		Pattern: mechops.FaPatternNode, MinRequired: 1,
		Children: []ChildState{
			s1Child(2051, "normal"), s1Child(2052, "down"),
		},
		Members: []MemberState{s1Opt(2053, "down")},
	}
	s1Assert(t, "加权跌破 0.6 + optional 坏", DeriveFAState(in5),
		mechops.FaStateDown, FaReasonWeightedBelowTreshold)
}

// TestS1PriorityLostComponentBeatsDegradedComponent 是「丢件 > 降级」这一层：
// 同一份组成里既有不可用件、又有 degraded 件时，reason 必须是
// redundancy_impaired，不能是 degraded_partial（后者留给「一件没丢」）。
func TestS1PriorityLostComponentBeatsDegradedComponent(t *testing.T) {
	for _, pattern := range []string{
		mechops.FaPatternChannel, mechops.FaPatternSegment, mechops.FaPatternSystem,
	} {
		pattern := pattern
		t.Run(pattern, func(t *testing.T) {
			// 冗余组 aux 有两台（1 可用 1 不可用），min=1 → 组达标，不会提前 down。
			// 于是「丢件」这件事只能由模式规则来表达 —— 正是要验的那一层。
			in := FAStateInput{
				Pattern:     pattern,
				MinRequired: 1,
				Groups:      []RedundancyGroupRule{{Name: "aux", MinAvailable: 1}},
				Members: []MemberState{
					s1Req(2111, "normal"),
					s1Req(2112, "degraded"), // 降级件
					s1Red(2113, "aux", "normal"),
					s1Red(2114, "aux", "down"), // 丢件，但组内还有 1 台 ≥ min 1
				},
			}
			got := DeriveFAState(in)
			s1Assert(t, pattern+" 丢件+降级件", got, mechops.FaStateDegraded, FaReasonRedundancyImpaired)
			// detail 必须说「3 of 4 可用」，不是「1 of 4 完全可用」（后者是 degraded_partial 的口径）。
			if want := "3 of 4"; !strings.Contains(got.Detail, want) {
				t.Fatalf("%s: detail = %q, want it to contain %q", pattern, got.Detail, want)
			}
		})
	}
}

// ===========================================================================
// 怀疑 3：冗余组规则独立于 min_required；system 豁免
// ===========================================================================

func TestS1GroupRuleIsIndependentOfMinRequired(t *testing.T) {
	// min_required=1 且可用数=1 已经满足，但组要求「3 台里至少 2 台」没满足。
	in := FAStateInput{
		Pattern:     mechops.FaPatternSegment,
		MinRequired: 1,
		Groups:      []RedundancyGroupRule{{Name: "fan", MinAvailable: 2}},
		Members: []MemberState{
			s1Red(2201, "fan", "normal"),
			s1Red(2202, "fan", "down"),
			s1Red(2203, "fan", "down"),
		},
	}
	got := DeriveFAState(in)
	s1Assert(t, "组独立于 min_required", got, mechops.FaStateDown, FaReasonRedundancyBelowMin)
	if want := `redundancy group "fan" has 1 available, below its minimum 2`; got.Detail != want {
		t.Fatalf("detail = %q, want %q", got.Detail, want)
	}

	// 对照：同一份输入去掉 Groups（n 兜底为 1）→ 组不再跌破，只剩 below_min_required
	// 这条路 —— 但 min_required=1、可用 1，所以也不 down，而是 degraded。
	// 这条对照证明「down 是组规则给的，不是 min_required 给的」。
	in.Groups = nil
	got = DeriveFAState(in)
	s1Assert(t, "去掉组规则后", got, mechops.FaStateDegraded, FaReasonRedundancyImpaired)
}

func TestS1SystemPatternIsExemptFromGroupRules(t *testing.T) {
	// 1 主（required）1 备（redundant，组 peer，min=1）：备机坏了，主机还在服务。
	members := []MemberState{
		s1Req(2301, "normal"),
		s1Red(2302, "peer", "down"),
	}
	groups := []RedundancyGroupRule{{Name: "peer", MinAvailable: 1}}

	sys := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSystem, MinRequired: 1, Members: members, Groups: groups,
	})
	s1Assert(t, "system 豁免组规则", sys, mechops.FaStateDegraded, FaReasonRedundancyImpaired)

	// 对照组：一模一样的数据换成 segment —— 组只有 0 台可用 < 1，必须 down。
	// 有这条对照，才能证明 system 是「豁免」而不是「组检查根本没写」。
	seg := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1, Members: members, Groups: groups,
	})
	s1Assert(t, "同样数据换成 segment", seg, mechops.FaStateDown, FaReasonRedundancyBelowMin)

	if sys.State == seg.State {
		t.Fatal("system 与 segment 对同一份输入给出了同一个状态：组规则的 system 豁免没有生效")
	}
}

// ===========================================================================
// 怀疑 4：三个 degraded reason 的边界（channel / segment / system 三个落点）
// ===========================================================================

func TestS1ThreeDegradedReasonsAreDistinct(t *testing.T) {
	seen := map[string]string{}

	// ① redundancy_impaired：丢了件，但可用数仍在底线之上。
	for _, pattern := range []string{
		mechops.FaPatternChannel, mechops.FaPatternSegment, mechops.FaPatternSystem,
	} {
		pattern := pattern
		in := FAStateInput{
			Pattern: pattern, MinRequired: 1,
			Groups: []RedundancyGroupRule{{Name: "aux", MinAvailable: 1}},
			Members: []MemberState{
				s1Req(2401, "normal"),
				s1Red(2402, "aux", "normal"),
				s1Red(2403, "aux", "down"), // 丢件，但组内还有 1 台 ≥ min 1
			},
		}
		got := DeriveFAState(in)
		s1Assert(t, pattern+" 丢件未破底线", got, mechops.FaStateDegraded, FaReasonRedundancyImpaired)
		seen[pattern] = got.Reason
	}

	// ② degraded_partial：一件没丢，只是有人跑在 0.5。
	for _, pattern := range []string{
		mechops.FaPatternChannel, mechops.FaPatternSegment, mechops.FaPatternSystem,
	} {
		pattern := pattern
		in := FAStateInput{
			Pattern: pattern, MinRequired: 1,
			Members: []MemberState{s1Req(2501, "normal"), s1Req(2502, "degraded")},
		}
		got := DeriveFAState(in)
		s1Assert(t, pattern+" 无人丢件但有降级件", got, mechops.FaStateDegraded, FaReasonDegradedPartial)
	}

	// ③ optional_impaired：组成件全好，只有 optional 坏。
	in := FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1,
		Members: []MemberState{s1Req(2601, "normal"), s1Opt(2602, "down")},
	}
	s1Assert(t, "只有 optional 坏", DeriveFAState(in), mechops.FaStateDegraded, FaReasonOptionalImpaired)

	// 三者互不相等，且都不是 all_normal。
	distinct := map[string]bool{
		FaReasonRedundancyImpaired: true, FaReasonDegradedPartial: true, FaReasonOptionalImpaired: true,
	}
	if len(distinct) != 3 {
		t.Fatal("三个 reason 码有重复")
	}
	_ = seen
}

// TestS1NodeDegradedReasonsAreSeparate 把节点型的 degraded 来源单独钉一遍：
// 它有自己的一套 reason（weighted_degraded），不应该和上面三个混用。
func TestS1NodeDegradedReasonsAreSeparate(t *testing.T) {
	got := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternNode, MinRequired: 1,
		Children: []ChildState{s1Child(2701, "normal"), s1Child(2702, "down")},
	})
	// 1/2 = 0.5 < 0.6 → down，不是 degraded。换成 3 台里坏 1 台 = 0.667。
	s1Assert(t, "2 台子件坏 1 台", got, mechops.FaStateDown, FaReasonWeightedBelowTreshold)

	got = DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternNode, MinRequired: 1,
		Children: []ChildState{s1Child(2711, "normal"), s1Child(2712, "normal"), s1Child(2713, "down")},
	})
	s1Assert(t, "3 台子件坏 1 台", got, mechops.FaStateDegraded, FaReasonWeightedDegraded)
	s1AssertScore(t, "2/3", got, 2.0/3.0)
}

// ===========================================================================
// PRD FR-105 三个算例（按 team-lead 澄清的角色建模）
// ===========================================================================

func TestS1PRDWorkedExamples(t *testing.T) {
	t.Run("PRD1_风机2of3", func(t *testing.T) {
		// 3 台风机 = redundant + 同一组、组最小 2（不是 3 台 required）。
		fans := func(states ...string) []MemberState {
			out := make([]MemberState, 0, 3)
			for i, s := range states {
				out = append(out, s1Red(uint64(2800+i), "fan", s))
			}
			return out
		}
		in := FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 2,
			Groups: []RedundancyGroupRule{{Name: "fan", MinAvailable: 2}},
		}

		in.Members = fans("normal", "normal", "down")
		got := DeriveFAState(in)
		s1Assert(t, "坏 1 台", got, mechops.FaStateDegraded, FaReasonRedundancyImpaired)
		s1AssertScore(t, "坏 1 台", got, 2.0/3.0)

		in.Members = fans("normal", "down", "down")
		got = DeriveFAState(in)
		s1Assert(t, "坏 2 台", got, mechops.FaStateDown, FaReasonRedundancyBelowMin)
		s1AssertScore(t, "坏 2 台", got, 1.0/3.0)

		in.Members = fans("normal", "normal", "normal")
		s1Assert(t, "全好", DeriveFAState(in), mechops.FaStateNormal, FaReasonAllNormal)
	})

	t.Run("PRD2_双RSU", func(t *testing.T) {
		// 2 台 RSU = redundant + 组最小 1，另加 1 台必需件。
		base := []MemberState{s1Req(2900, "normal")}
		groups := []RedundancyGroupRule{{Name: "rsu", MinAvailable: 1}}
		in := FAStateInput{Pattern: mechops.FaPatternChannel, MinRequired: 3, Groups: groups}

		in.Members = append(append([]MemberState{}, base...),
			s1Red(2901, "rsu", "normal"), s1Red(2902, "rsu", "down"))
		got := DeriveFAState(in)
		s1Assert(t, "坏 1 台 RSU", got, mechops.FaStateDegraded, FaReasonRedundancyImpaired)
		s1AssertScore(t, "坏 1 台 RSU", got, 2.0/3.0)

		in.Members = append(append([]MemberState{}, base...),
			s1Red(2901, "rsu", "down"), s1Red(2902, "rsu", "down"))
		s1Assert(t, "两台都坏", DeriveFAState(in), mechops.FaStateDown, FaReasonRedundancyBelowMin)
	})

	t.Run("PRD3_收费站车道", func(t *testing.T) {
		lanes := func(up, down int) []ChildState {
			out := make([]ChildState, 0, up+down)
			for i := 0; i < up; i++ {
				out = append(out, s1Child(uint64(3000+i), mechops.FaStateNormal))
			}
			for i := 0; i < down; i++ {
				out = append(out, s1Child(uint64(3100+i), mechops.FaStateDown))
			}
			return out
		}
		base := FAStateInput{Pattern: mechops.FaPatternNode, MinRequired: 1}

		in := base
		in.Children = lanes(6, 2)
		got := DeriveFAState(in)
		s1Assert(t, "6/8", got, mechops.FaStateDegraded, FaReasonWeightedDegraded)
		s1AssertScore(t, "6/8", got, 0.75)

		in.Children = lanes(4, 4)
		got = DeriveFAState(in)
		s1Assert(t, "4/8", got, mechops.FaStateDown, FaReasonWeightedBelowTreshold)
		s1AssertScore(t, "4/8", got, 0.5)

		// 阈值边界：0.60 是闭区间（>= 才 degraded）。10 台里 6 台可用 = 0.6。
		in.Children = lanes(6, 4)
		got = DeriveFAState(in)
		if math.Abs(got.Score-0.6) > 1e-12 {
			t.Fatalf("score = %v, want 0.6", got.Score)
		}
		s1Assert(t, "恰好 0.60", got, mechops.FaStateDegraded, FaReasonWeightedDegraded)

		in.Children = lanes(5, 5)
		s1Assert(t, "恰好 0.50", DeriveFAState(in), mechops.FaStateDown, FaReasonWeightedBelowTreshold)
	})
}

// ===========================================================================
// 边界
// ===========================================================================

func TestS1Boundaries(t *testing.T) {
	t.Run("empty_composition_is_down_for_all_four_patterns", func(t *testing.T) {
		for _, pattern := range mechops.AllFaPatterns() {
			got := DeriveFAState(FAStateInput{Pattern: pattern, MinRequired: 1})
			s1Assert(t, "空组成件 "+pattern, got, mechops.FaStateDown, FaReasonNoComponent)
			s1AssertScore(t, "空组成件 "+pattern, got, 0)
		}
	})

	t.Run("only_optional_is_an_empty_composition", func(t *testing.T) {
		got := DeriveFAState(FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 1,
			Members: []MemberState{s1Opt(3201, "normal"), s1Opt(3202, "normal")},
		})
		s1Assert(t, "只有 optional", got, mechops.FaStateDown, FaReasonNoComponent)
	})

	t.Run("unknown_is_unavailable_not_skipped", func(t *testing.T) {
		// unknown 若被跳过，3 台里 2 好 1 unknown 会按 2/2 判 normal。
		in := FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 3,
			Members: []MemberState{
				s1Red(3301, "loop", "normal"), s1Red(3302, "loop", "normal"),
				s1Red(3303, "loop", "unknown"),
			},
		}
		got := DeriveFAState(in)
		s1Assert(t, "unknown 计入不可用", got, mechops.FaStateDown, FaReasonBelowMinRequired)
		s1AssertScore(t, "unknown 因子 0", got, 2.0/3.0)
	})

	t.Run("retired_required_member_is_excluded", func(t *testing.T) {
		// 退役件不参与组成 —— 即使它是 required。engineer 的用例只覆盖了
		// redundant 退役，required 退役会走另一条分支（faUnavailableRequired）。
		in := FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 2,
			Members: []MemberState{
				s1Req(3401, "normal"), s1Req(3402, "normal"),
				s1Req(3403, mechops.LifecycleRetired),
			},
		}
		got := DeriveFAState(in)
		s1Assert(t, "required 退役", got, mechops.FaStateNormal, FaReasonAllNormal)
		s1AssertScore(t, "required 退役", got, 1.0)
	})

	t.Run("retired_optional_does_not_degrade", func(t *testing.T) {
		in := FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 1,
			Members: []MemberState{s1Req(3501, "normal"), s1Opt(3502, mechops.LifecycleRetired)},
		}
		s1Assert(t, "optional 退役", DeriveFAState(in), mechops.FaStateNormal, FaReasonAllNormal)
	})

	t.Run("unknown_pattern_falls_back_to_segment", func(t *testing.T) {
		// 空 pattern / 拼错 pattern 走 NormalizeFaPattern 的兜底（segment），
		// 不能 panic，也不能当成 channel。判别方式：给 min_required=2 且只有 1
		// 台可用 —— segment 会判 below_min_required（down），channel 只会判
		// redundancy_impaired（degraded），两条路可区分。
		for _, p := range []string{"", "segemnt", "   "} {
			got := DeriveFAState(FAStateInput{
				Pattern: p, MinRequired: 2,
				Members: []MemberState{s1Red(3601, "g", "normal"), s1Red(3602, "g", "down")},
			})
			s1Assert(t, "pattern="+p+" 兜底到 segment", got,
				mechops.FaStateDown, FaReasonBelowMinRequired)
		}
		// 大小写与空白要被吃掉："  NODE  " 必须是 node（加权），不是 segment。
		got := DeriveFAState(FAStateInput{
			Pattern: "  NODE  ", MinRequired: 1,
			Children: []ChildState{s1Child(3611, "normal"), s1Child(3612, "down")},
		})
		s1Assert(t, `pattern="  NODE  "`, got, mechops.FaStateDown, FaReasonWeightedBelowTreshold)
	})

	t.Run("maintenance_override_zeroes_the_score", func(t *testing.T) {
		got := DeriveFAState(FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 1, MaintenanceOverride: true,
			Members: []MemberState{s1Req(3701, "normal")},
		})
		s1Assert(t, "检修覆盖", got, mechops.FaStateMaintenance, FaReasonMaintenanceOverride)
		s1AssertScore(t, "检修覆盖", got, 0)
	})

	t.Run("detail_is_deterministic_across_many_groups", func(t *testing.T) {
		// engineer 的确定性用例只有一个组；这里造 6 个组、5 个同时跌破，
		// 任何一个用 map 迭代拼 detail 的实现都会在这里抖。
		in := FAStateInput{
			Pattern: mechops.FaPatternSegment, MinRequired: 1,
			Groups: []RedundancyGroupRule{
				{Name: "g1", MinAvailable: 2}, {Name: "g2", MinAvailable: 2},
				{Name: "g3", MinAvailable: 2}, {Name: "g4", MinAvailable: 2},
				{Name: "g5", MinAvailable: 2}, {Name: "g6", MinAvailable: 1},
			},
		}
		for i := 1; i <= 6; i++ {
			state := "down"
			if i == 6 {
				state = "normal"
			}
			// 每个组 2 台，前 5 组只有 1 台可用 → 跌破 min 2。
			in.Members = append(in.Members,
				s1Red(uint64(3800+i*10), "g"+itoa10(i), "normal"),
				s1Red(uint64(3800+i*10+1), "g"+itoa10(i), state),
			)
		}
		first := DeriveFAState(in)
		s1Assert(t, "多组跌破", first, mechops.FaStateDown, FaReasonRedundancyBelowMin)
		for i := 0; i < 50; i++ {
			if got := DeriveFAState(in); got.Detail != first.Detail {
				t.Fatalf("detail 抖动：第 %d 次 %q，第一次 %q", i+2, got.Detail, first.Detail)
			}
		}
		// 报的必须是「成员顺序里第一个跌破的组」，也就是 g1。
		if want := `redundancy group "g1" has 1 available, below its minimum 2`; first.Detail != want {
			t.Fatalf("detail = %q, want %q", first.Detail, want)
		}
	})

	t.Run("member_state_alias_normalisation", func(t *testing.T) {
		// 台账字典 online / 子 FA 字典 normal 都要认；大小写与空白要吃掉。
		for _, s := range []string{"online", "NORMAL", " normal ", "Running"} {
			got := DeriveFAState(FAStateInput{
				Pattern: mechops.FaPatternSegment, MinRequired: 1,
				Members: []MemberState{s1Req(3901, s)},
			})
			s1Assert(t, "状态别名 "+s, got, mechops.FaStateNormal, FaReasonAllNormal)
		}
	})
}

// ===========================================================================
// 反向错标的后果（Known Issues / T-06 提醒）
// ===========================================================================

// TestS1MislabelRequiredAsRedundant 证明「把必需件错标成冗余件」会把 down 降成
// degraded —— 告警从「服务中断」降级为「服务受损」。这不是 T-12 的缺陷（T-12 按
// 传入角色正确推导），但它量化了模板 MinRule 解析错标的代价（T-06）。
func TestS1MislabelRequiredAsRedundant(t *testing.T) {
	// 正确建模：3 台 required，坏 1 台 → down（PRD：必需件故障）。
	correct := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 2,
		Members: []MemberState{
			s1Req(4001, "normal"), s1Req(4002, "normal"), s1Req(4003, "down"),
		},
	})
	s1Assert(t, "正确建模（required）", correct, mechops.FaStateDown, FaReasonRequiredUnavailable)

	// 错标：同样 3 台设备、同样坏 1 台，但都标成 redundant，组最小 1。
	mislabeled := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 2,
		Groups: []RedundancyGroupRule{{Name: "bank", MinAvailable: 1}},
		Members: []MemberState{
			s1Red(4001, "bank", "normal"), s1Red(4002, "bank", "normal"),
			s1Red(4003, "bank", "down"),
		},
	})
	s1Assert(t, "错标成 redundant", mislabeled, mechops.FaStateDegraded, FaReasonRedundancyImpaired)

	if mislabeled.State == correct.State {
		t.Fatal("错标没有改变判定，无法量化错标代价")
	}
	t.Logf("错标代价：%s/%s（正确建模）→ %s/%s（错标成 redundant）；"+
		"告警级别从「服务中断」降为「服务受损」，不会完全静默",
		correct.State, correct.Reason, mislabeled.State, mislabeled.Reason)
}

// TestS1MislabelRequiredAsOptional 是更危险的一种错标：必需件被标成 optional
// 时不只降级，它的**可用性完全不参与判定**，只要别的件都好就是 normal ——
// 这是完整的静默失效（连 degraded 都不给）。
func TestS1MislabelRequiredAsOptional(t *testing.T) {
	// 3 台设备：1 台必需（好）、2 台本来也是必需但被错标成 optional，其中 1 台坏。
	correct := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1,
		Members: []MemberState{
			s1Req(4101, "normal"), s1Req(4102, "normal"), s1Req(4103, "down"),
		},
	})
	s1Assert(t, "正确建模", correct, mechops.FaStateDown, FaReasonRequiredUnavailable)

	mislabeled := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1,
		Members: []MemberState{
			s1Req(4101, "normal"), s1Opt(4102, "normal"), s1Opt(4103, "down"),
		},
	})
	// optional 坏 → degraded。仍然不是 normal，所以「静默失效」需要另一条件：
	// 只有当坏的那台连 optional 都不算（例如根本不在组成件里）才会 normal。
	s1Assert(t, "错标成 optional", mislabeled, mechops.FaStateDegraded, FaReasonOptionalImpaired)

	// 真正的静默失效：错标的件被完全排除在模型之外（例如模板漏配这个槽位）。
	silent := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1,
		Members: []MemberState{s1Req(4101, "normal"), s1Req(4102, "normal")},
	})
	s1Assert(t, "槽位漏配（那台设备根本不在成员里）", silent,
		mechops.FaStateNormal, FaReasonAllNormal)
	t.Logf("静默失效的成立条件：坏件必须完全不在 Members 里；" +
		"只要它在（哪怕标成 optional），最低也是 degraded")
}

// ===========================================================================
// 组名 trim 的不对称（fa_state.go:540-580）
// ===========================================================================

// TestS1GroupRuleNameWithPaddingIsHonoured 是**红用例**：faFailedGroup 把成员
// 侧的组名 strings.TrimSpace 了，却没有 trim 规则侧的 Name，于是
//
//	RedundancyGroupRule{Name: " fan ", MinAvailable: 2}
//
// 查不到，m 退化成 1 —— 声明的最小可用数被静默忽略，结果从 down 变 degraded。
//
// 这是「漏报」方向（该报警的没报），与文件里反复强调的口径一致地不该发生。
// 触发条件：Rules 的 Name 与成员的 RedundancyGroup 只要有一侧带空白就失配；
// 而 AddFAMember 存的是**未 trim** 的 redundancy_group，T-13 若按库里原样回填
// Groups，就会踩到。
func TestS1GroupRuleNameWithPaddingIsHonoured(t *testing.T) {
	members := []MemberState{
		s1Red(4201, "fan", "normal"),
		s1Red(4202, "fan", "down"),
		s1Red(4203, "fan", "down"),
	}
	// 精确名字 → 规则生效 → down。
	exact := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1,
		Groups:  []RedundancyGroupRule{{Name: "fan", MinAvailable: 2}},
		Members: members,
	})
	s1Assert(t, "组名精确匹配", exact, mechops.FaStateDown, FaReasonRedundancyBelowMin)

	// 带空白 → 应当同样生效（成员侧已经 trim 了，规则侧没有理由不 trim）。
	padded := DeriveFAState(FAStateInput{
		Pattern: mechops.FaPatternSegment, MinRequired: 1,
		Groups:  []RedundancyGroupRule{{Name: " fan ", MinAvailable: 2}},
		Members: members,
	})
	if padded.State != mechops.FaStateDown {
		t.Fatalf("组名带空白 %q：state=%q reason=%q，want down/redundancy_below_min。\n"+
			"fa_state.go:540-551 用 r.Name 原样做 map 键，而 :559 把成员组名 TrimSpace 了，"+
			"两侧不对称 → 声明的最小可用数被静默降为 1（漏报方向：该 down 的报 degraded）",
			" fan ", padded.State, padded.Reason)
	}
}
