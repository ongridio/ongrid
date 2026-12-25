package store

import (
	"strings"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// T-01 验收：穷尽性断言只能放在 store 包 —— store 能 import biz，biz 不能
// import store，所以"每个种子模板都在映射表里"这件事只有这里能验。
//
// 为什么必须穷尽断言而不是允许落 other：other 会让同一 FA 内的自定义规则告警
// 并成一组，收敛比虚高。新增模板忘了登记族，必须在这里打红，而不是在影子报表
// 里静默显示"other 占 90%"。
func TestEverySeedRuleHasAFaultFamily(t *testing.T) {
	t.Parallel()
	// 14 条：13 条设备类（T-18 按它们编写了族映射）+ FR-506 的
	// spare_discontinued（DT-C-06，登记为 other，理由见 fault_family.go）。
	if len(seedRules) != 15 {
		t.Fatalf("种子模板 = %d 条，want 15", len(seedRules))
	}
	for _, r := range seedRules {
		family := biz.FaultFamilyOfTemplate(r.code)
		// 穷尽性断言用 TemplateHasFaultFamily：它把"漏登记"与"显式登记为
		// other"分开 —— 前者必须打红，后者是合法裁定（spare_discontinued）。
		if !biz.TemplateHasFaultFamily(r.code) {
			t.Errorf("模板 %q 没有登记故障族（落到默认 other 了）；请在 biz/mechops/fault_family.go 的 faultFamilyByTemplate 加一行", r.code)
			continue
		}
		if !biz.IsFaultFamily(family) {
			t.Errorf("模板 %q 的族 %q 不在 6 个封闭取值里", r.code, family)
		}
	}
}

// TestSpareDiscontinuedTemplateIsSeeded 是 FR-506 / DT-C-06 的落地断言：
// "停产预警走规则模板"要有那张模板，且它走的是同一条治理线（P3、enabled、
// 表达式合法可编译）。
func TestSpareDiscontinuedTemplateIsSeeded(t *testing.T) {
	t.Parallel()
	var found *seedRule
	for i := range seedRules {
		if seedRules[i].code == "spare_discontinued" {
			found = &seedRules[i]
			break
		}
	}
	if found == nil {
		t.Fatal("备件停产预警模板没种下去（FR-506 / DT-C-06）")
	}
	if found.zh != "备件停产预警" {
		t.Errorf("name_zh = %q，want 备件停产预警", found.zh)
	}
	if found.level != "P3" {
		t.Errorf("level = %q，want P3（供应链风险不是正在发生的故障）", found.level)
	}
	if !strings.Contains(found.expr, "mechops_spare_part_discontinued") {
		t.Errorf("expr = %q，没有引用停产指标", found.expr)
	}
	// 表达式必须能过编译器（占位符与语法都由它把关）。
	tpl := mechops.RuleTemplate{
		TemplateCode: found.code, NameZh: found.zh, ResourceType: found.rt,
		LevelCode: found.level, MetricName: found.metric, ExprTemplate: found.expr,
		DebounceSeconds: found.debounce, ScopeType: "global", JoinMode: "all",
	}
	if _, err := biz.Compile(tpl); err != nil {
		t.Fatalf("种子模板编译失败（会变成一张永远没有影子规则的模板）：%v", err)
	}
}

// TestSeedRuleCodesAreUnique 是映射表一一对应的前提：模板 code 重复会让
// faultFamilyByTemplate 的覆盖变得不可判定。
func TestSeedRuleCodesAreUnique(t *testing.T) {
	t.Parallel()
	seen := map[string]struct{}{}
	for _, r := range seedRules {
		if _, dup := seen[r.code]; dup {
			t.Fatalf("模板 code 重复：%q", r.code)
		}
		seen[r.code] = struct{}{}
	}
}
