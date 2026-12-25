package mechops

import (
	"testing"
)

// ---------------------------------------------------------------------------
// D-06：MinRule 解析的验收
//
// 三条硬要求：
//  1. 18 类模板的 MinRule **全部**能分类（ratio / percent / phrase），原文可回溯；
//  2. "3/3（双 RSU 可 1/2）" 解出 {"rsu":1}；
//  3. "≥2/3 风机" 解出 {"fan":2}；
//  4. 裸比例（"3/3"）**不许**凭空产出组规则 —— 哪怕模板里有冗余组。
// ---------------------------------------------------------------------------

func TestParseMinRuleCoversAllTemplates(t *testing.T) {
	tpls := AllFaTemplates()
	if len(tpls) != 18 {
		// 这一条本身是别的用例在守的，但这里也要它失败得明白：18 类变了，
		// 下面的分类计数就得跟着改。
		t.Fatalf("模板数 = %d, want 18（附录 B）", len(tpls))
	}
	kinds := map[string]int{}
	for _, tpl := range tpls {
		spec := ParseMinRule(tpl.MinRule)
		if spec.Source != tpl.MinRule {
			t.Errorf("%s: Source = %q, want 原文 %q（解析结果必须能回溯）", tpl.Code, spec.Source, tpl.MinRule)
		}
		switch spec.Kind {
		case MinRuleRatio, MinRulePercent, MinRulePhrase:
		default:
			t.Errorf("%s: MinRule %q 归不了类（kind=%q）", tpl.Code, tpl.MinRule, spec.Kind)
		}
		kinds[spec.Kind]++
		// 比例写法必须解出分子分母，否则 MinRequired 当年是怎么来的说不清。
		if spec.Kind == MinRuleRatio && (spec.Need <= 0 || spec.Total <= 0) {
			t.Errorf("%s: ratio %q 解出 need=%d total=%d", tpl.Code, tpl.MinRule, spec.Need, spec.Total)
		}
	}
	// 分布写死：改动模板文本会让这里失败，逼着人重新看解析是否还成立。
	want := map[string]int{MinRuleRatio: 9, MinRulePercent: 3, MinRulePhrase: 6}
	for kind, n := range want {
		if kinds[kind] != n {
			t.Errorf("kind=%s 的模板数 = %d, want %d（全部：%v）", kind, kinds[kind], n, kinds)
		}
	}
}

func TestMinRuleGroupsForDualRSUAndFanBank(t *testing.T) {
	t.Run("etc_gantry_parses_rsu_one_of_two", func(t *testing.T) {
		tpl, ok := FaTemplateByCode("etc_gantry")
		if !ok {
			t.Fatal("etc_gantry 不在模板目录里")
		}
		if got := tpl.RedundancyRules["rsu"]; got != 1 {
			t.Fatalf("RedundancyRules = %v, want rsu=1（原文 %q）", tpl.RedundancyRules, tpl.MinRule)
		}
		if len(tpl.RedundancyRules) != 1 {
			t.Fatalf("RedundancyRules = %v, want 只有 rsu 一条", tpl.RedundancyRules)
		}
	})

	t.Run("tunnel_ventilation_parses_fan_two_of_three", func(t *testing.T) {
		tpl, ok := FaTemplateByCode("tunnel_ventilation_segment")
		if !ok {
			t.Fatal("tunnel_ventilation_segment 不在模板目录里")
		}
		if got := tpl.RedundancyRules["fan"]; got != 2 {
			t.Fatalf("RedundancyRules = %v, want fan=2（原文 %q）", tpl.RedundancyRules, tpl.MinRule)
		}
	})

	// 裸比例不许产出组规则：video_point 的 "3/3" 说的是整条功能体的底线，
	// 它的灯具组（3 台）不是"3 台里至少 3 台"的意思 —— 若解析器把裸比例也往
	// 组上套，这里就会冒出 lamp=3，然后灯具坏一台直接把视频点判 down。
	t.Run("bare_ratio_does_not_invent_group_rules", func(t *testing.T) {
		for _, code := range []string{"video_point", "toll_lane", "toll_station"} {
			tpl, ok := FaTemplateByCode(code)
			if !ok {
				t.Fatalf("%s 不在模板目录里", code)
			}
			if len(tpl.RedundancyRules) != 0 {
				t.Fatalf("%s: MinRule=%q 解析出了 %v，裸比例不该产出组规则",
					code, tpl.MinRule, tpl.RedundancyRules)
			}
		}
	})

	// 目录里的 7 条裸比例模板恰好都没有冗余组，所以上面那条守不住"裸比例 + 有组"
	// 这个组合。这里用合成模板把边界钉死：同样的成员，规则写成裸 "3/3" 不是组规则，
	// 写成 "≥2/3 风机" 才是。
	t.Run("synthetic_bare_ratio_with_a_group_is_still_not_a_group_rule", func(t *testing.T) {
		tpl := FaTemplate{
			Code: "synthetic", MinRule: "3/3",
			Members: []FaTemplateMember{
				{Label: "风机", Role: FaMemberRedundant, RedundancyGroup: "fan", Qty: 3},
			},
		}
		if rules := tpl.ResolveRedundancyRules(); len(rules) != 0 {
			t.Fatalf("裸 3/3 解析出了 %v，want 空（裸比例约束整条功能体，不是某一组）", rules)
		}
		tpl.MinRule = "≥2/3 风机"
		if rules := tpl.ResolveRedundancyRules(); rules["fan"] != 2 {
			t.Fatalf("≥2/3 风机 解析出 %v, want fan=2", rules)
		}
	})

	// 百分比写法也不许瞎猜：≥80% 门架 需要知道门架台数才能换算，解析器不做这个。
	t.Run("percent_rule_does_not_invent_group_rules", func(t *testing.T) {
		tpl, ok := FaTemplateByCode("gantry_group")
		if !ok {
			t.Fatal("gantry_group 不在模板目录里")
		}
		if len(tpl.RedundancyRules) != 0 {
			t.Fatalf("gantry_group: MinRule=%q 解析出了 %v", tpl.MinRule, tpl.RedundancyRules)
		}
	})
}

func TestParseMinRuleShapes(t *testing.T) {
	cases := []struct {
		text   string
		kind   string
		need   int
		total  int
		scoped bool
	}{
		{"3/3", MinRuleRatio, 3, 3, false},
		{"≥2/3 风机", MinRuleRatio, 2, 3, true},
		{"3/3（双 RSU 可 1/2）", MinRuleRatio, 1, 2, true},
		{"≥80% 门架", MinRulePercent, 0, 0, false},
		{"加权 ≥60%", MinRulePercent, 0, 0, false},
		{"单路径可用", MinRulePhrase, 0, 0, false},
	}
	for _, c := range cases {
		spec := ParseMinRule(c.text)
		if spec.Kind != c.kind || spec.Need != c.need || spec.Total != c.total || spec.GroupScoped != c.scoped {
			t.Errorf("ParseMinRule(%q) = {%s %d/%d scoped=%v}, want {%s %d/%d scoped=%v}",
				c.text, spec.Kind, spec.Need, spec.Total, spec.GroupScoped,
				c.kind, c.need, c.total, c.scoped)
		}
	}
}
