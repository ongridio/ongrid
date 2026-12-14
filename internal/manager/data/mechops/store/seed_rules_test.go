package store

import (
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// T-01 验收：穷尽性断言只能放在 store 包 —— store 能 import biz，biz 不能
// import store，所以"每个种子模板都在映射表里"这件事只有这里能验。
//
// 为什么必须穷尽断言而不是允许落 other：other 会让同一 FA 内的自定义规则告警
// 并成一组，收敛比虚高。新增模板忘了登记族，必须在这里打红，而不是在影子报表
// 里静默显示"other 占 90%"。
func TestEverySeedRuleHasAFaultFamily(t *testing.T) {
	t.Parallel()
	if len(seedRules) != 13 {
		t.Fatalf("种子模板 = %d 条，want 13（T-18 的映射表按 13 条覆盖编写）", len(seedRules))
	}
	for _, r := range seedRules {
		family := biz.FaultFamilyOfTemplate(r.code)
		if family == biz.FaultFamilyOther {
			t.Errorf("模板 %q 没有登记故障族（落到 other 了）；请在 biz/mechops/fault_family.go 的 faultFamilyByTemplate 加一行", r.code)
			continue
		}
		if !biz.IsFaultFamily(family) {
			t.Errorf("模板 %q 的族 %q 不在 6 个封闭取值里", r.code, family)
		}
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
