package mechops

import (
	"regexp"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// MinRule 解析（D-06）
//
// PRD 附录 B 的「最小可用」列是给人看的文本（"3/3"、"≥2/3 风机"、
// "3/3（双 RSU 可 1/2）"、"加权 ≥60%"），而状态推导需要的是数字。T-06 当时
// 把主数量解析成了 MinRequired，括号里的**组规则**（双 RSU 可 1/2）没地方放，
// 记为 D-06。
//
// 这里把文本解析成三样东西：
//   - Kind：这条规则是哪一种写法（比例 / 百分比 / 整句）；
//   - Need/Total：比例写法的分子分母（"≥2/3 风机" → 2/3）；
//   - GroupScoped：这条比例是不是**只约束某一个冗余组**（有名词后缀，或写在
//     括号里带"可 N/M"）——只有它才可能翻译成 RedundancyRules。
//
// 解析不出来就是解析不出来：调用方拿到的组规则是空 map，**不猜**。
// 一个猜错的组规则会让本该 down 的功能体报 degraded（或反过来），属于漏报，
// 比缺省 n=1 的兜底难查得多。
// ---------------------------------------------------------------------------

// MinRule kinds.
const (
	// MinRuleRatio 形如 "3/3"、"2/2"、"≥2/3 风机"。
	MinRuleRatio = "ratio"
	// MinRulePercent 形如 "≥80% 门架"、"加权 ≥60%"。
	MinRulePercent = "percent"
	// MinRulePhrase 没有数字的整句，如 "单路径可用"、"主备可用"、"UPS+电池"。
	MinRulePhrase = "phrase"
)

var (
	// ratioRe 匹配 "3/3"、"≥2/3"，取**第一个**出现（主数量总在句首或括号前）。
	ratioRe = regexp.MustCompile(`(\d+)\s*/\s*(\d+)`)
	// percentRe 匹配 "≥80%"、"60 %"。
	percentRe = regexp.MustCompile(`(\d+)\s*%`)
	// groupClauseRe 匹配括号里的 "可 1/2"（"3/3（双 RSU 可 1/2）"）。
	groupClauseRe = regexp.MustCompile(`可\s*(\d+)\s*/\s*(\d+)`)
	// nounAfterRatioRe 判断比例后面是否紧跟名词（"≥2/3 风机" 是，裸 "3/3" 不是）。
	nounAfterRatioRe = regexp.MustCompile(`^\s*[^\x00-\x7f]`)
)

// MinRuleSpec is one parsed MinRule.
type MinRuleSpec struct {
	// Source 原样保留，任何解析结果都能回溯到 PRD 附录 B 的原文。
	Source string
	Kind   string
	// Need/Total 只在 Kind == ratio 时有意义。
	Need  int
	Total int
	// Percent 只在 Kind == percent 时有意义。
	Percent int
	// GroupScoped 表示这条比例只约束某个冗余组（"双 RSU 可 1/2"、">=2/3 风机"）。
	// 裸 "3/3" 是整条功能体的最小可用数，不是组规则。
	GroupScoped bool
}

// ParseMinRule parses one 最小可用 cell of PRD appendix B.
func ParseMinRule(text string) MinRuleSpec {
	spec := MinRuleSpec{Source: text}
	trimmed := strings.TrimSpace(text)

	// 括号里的组规则优先：它比裸比例更具体。
	if m := groupClauseRe.FindStringSubmatch(trimmed); m != nil {
		spec.Kind = MinRuleRatio
		spec.Need = atoiOr(m[1], 0)
		spec.Total = atoiOr(m[2], 0)
		spec.GroupScoped = true
		return spec
	}
	if idx := ratioRe.FindStringSubmatchIndex(trimmed); idx != nil {
		spec.Kind = MinRuleRatio
		spec.Need = atoiOr(trimmed[idx[2]:idx[3]], 0)
		spec.Total = atoiOr(trimmed[idx[4]:idx[5]], 0)
		// "≥2/3 风机" 的 2/3 之后紧跟名词 → 只约束那组风机；
		// "3/3" 后面什么都没有 → 整条功能体的底线。
		//
		// 必须按**匹配结束位置**切（idx[1]），不能按 len(m[0]) 从 0 切：
		// "≥2/3 风机" 的比例从下标 1 开始，用长度切会切到 "3 风机"，把名词吞掉，
		// 结果把一条明确的组规则当成整条底线（这个 bug 我第一版就写错了）。
		rest := trimmed[idx[1]:]
		spec.GroupScoped = nounAfterRatioRe.MatchString(rest)
		return spec
	}
	if m := percentRe.FindStringSubmatch(trimmed); m != nil {
		spec.Kind = MinRulePercent
		spec.Percent = atoiOr(m[1], 0)
		return spec
	}
	spec.Kind = MinRulePhrase
	return spec
}

func atoiOr(s string, def int) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

// ResolveRedundancyRules turns a template's MinRule into per-group minimums.
//
// 翻译规则刻意收得很窄 —— 只有同时满足下面三条才产出组规则：
//  1. 写法明确约束某个组（括号里的"可 N/M"，或"≥N/M 名词"）；
//  2. 模板里**恰好只有一个**冗余组（多个组时括号没点名是谁，猜不得）；
//  3. 该组的总台数等于规则的分母（"1/2" 必须对上两台，对不上说明这条规则
//     说的不是这个组）。
//
// 任一条不满足就返回 nil：调用方（DeriveFAState）会用 n=1 兜底，那是"没有
// 更好的信息"时的保守值，而不是从文本里瞎猜出来的。
func (t FaTemplate) ResolveRedundancyRules() map[string]int {
	spec := ParseMinRule(t.MinRule)
	if spec.Kind != MinRuleRatio || !spec.GroupScoped {
		return nil
	}
	groups := map[string]int{}
	for _, m := range t.Members {
		g := strings.TrimSpace(m.RedundancyGroup)
		if g == "" {
			continue
		}
		q := m.Qty
		if q <= 0 {
			q = 1
		}
		groups[g] += q
	}
	if len(groups) != 1 {
		return nil
	}
	for name, qty := range groups {
		if spec.Total != qty || spec.Need <= 0 {
			return nil
		}
		return map[string]int{name: spec.Need}
	}
	return nil
}
