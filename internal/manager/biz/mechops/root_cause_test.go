package mechops

// T-31 T01 验收：**契约地基**。
//
// 四组断言：
//
//	① retrieval_mode 是 7 值闭集，**没有 empty**（多一个值或改一个名字都打红）；
//	② 预算表覆盖全部 7 个取值，且沿阶梯严格不增（兜底不可能显示成满分）；
//	③ FaultCodeOfRule 的正向 / 反向边界（含症状行 `mechops_symptom` 这个坑）；
//	④ **13 个种子模板的反向覆盖**（裁定 Q-1 的必做交付项）：逐个断言能解析出
//	   非空 code。任何新增模板漏登记会打红，而不是静默落 other。
//
// 第 ④ 组是这次唯一"防静默漂移"的机读保障：`fault_code = TemplateCode` 是**推定**
// 口径（全仓没有 fault_code 列），一旦 T-36 的备件绑定另立一套故障码字典，两边
// 会各说各话而没有任何编译错误。

import (
	"testing"
)

func TestRetrievalModeClosedSet(t *testing.T) {
	want := []string{
		"knowledge", "matched_topology", "matched_local",
		"topology_only", "template_only", "family_only", "unclassified",
	}
	got := AllRetrievalModes()
	if len(got) != len(want) {
		t.Fatalf("闭集大小 = %d, want %d（%v）", len(got), len(want), got)
	}
	for i, mode := range got {
		if string(mode) != want[i] {
			t.Fatalf("第 %d 个取值 = %q, want %q（顺序即判定顺序）", i, mode, want[i])
		}
		if !IsRetrievalMode(mode) {
			t.Fatalf("%q 不在闭集里（IsRetrievalMode 说不是）", mode)
		}
	}
	// **没有 empty**：给它一个取值等于给"返回空列表"开一个合法出口，
	// 测试就再也守不住"不空集"这条验收约束。
	for _, banned := range []string{"", "empty", "none", "fault_code", "fault_code_topology"} {
		if IsRetrievalMode(RetrievalMode(banned)) {
			t.Fatalf("%q 被当成了合法的 retrieval_mode（闭集里不许有它）", banned)
		}
	}
}

func TestRootCauseBudgetTable(t *testing.T) {
	// 每一档都必须有预算：漏一档会让 allocateContributions 收到 0 并 panic。
	for _, mode := range AllRetrievalModes() {
		if got := RootCauseBudgetOf(mode); got <= 0 {
			t.Fatalf("mode %q 没有预算（%d）", mode, got)
		}
	}
	// 沿阶梯严格不增：兜底档的"分数"必须低于有证据的档，否则"20 分的诊断"
	// 会画成 100%，把未知伪装成确定。
	ladder := AllRetrievalModes()
	for i := 1; i < len(ladder); i++ {
		prev, cur := RootCauseBudgetOf(ladder[i-1]), RootCauseBudgetOf(ladder[i])
		if cur > prev {
			t.Fatalf("%q 的预算 %d > 上一级 %q 的 %d：兜底档不可能比有证据的档更高",
				ladder[i], cur, ladder[i-1], prev)
		}
	}
	// 两个端点写死：满分那一档正好等于刻度上限，底线那一档是个位数。
	if got := RootCauseBudgetOf(ModeMatchedTopology); got != RootCauseMaxScore {
		t.Fatalf("matched_topology 预算 = %d, want %d", got, RootCauseMaxScore)
	}
	if got := RootCauseBudgetOf(ModeUnclassified); got != 10 {
		t.Fatalf("unclassified 预算 = %d, want 10", got)
	}
	if RootCauseBudgetOf(RetrievalMode("no_such_mode")) != 0 {
		t.Fatal("未知取值必须返回 0（交给 IsRetrievalMode 拒，不能悄悄给个预算）")
	}
}

func TestRootCauseAxisAndBasisClosedSets(t *testing.T) {
	if got := AllRootCauseAxes(); len(got) != 2 || got[0] != AxisFaultCode || got[1] != AxisFaultFamily {
		t.Fatalf("轴闭集 = %v, want [fault_code fault_family]", got)
	}
	if IsRootCauseAxis("fault_type") {
		t.Fatal("轴闭集里混进了不存在的取值")
	}
	bases := AllRootCauseBases()
	if len(bases) != 7 {
		t.Fatalf("basis 闭集大小 = %d, want 7（%v）", len(bases), bases)
	}
	for _, b := range bases {
		if !IsRootCauseBasis(b) {
			t.Fatalf("%q 不在 basis 闭集里", b)
		}
	}
	if IsRootCauseBasis("") || IsRootCauseBasis("conclusion") {
		t.Fatal("basis 闭集里混进了不存在的取值")
	}
}

func TestFaultCodeOfRule(t *testing.T) {
	cases := []struct {
		rule string
		code string
		ok   bool
		why  string
	}{
		{"mechops_server_unreachable", "server_unreachable", true, "常规：前缀 + 模板 code"},
		{"  mechops_camera_offline  ", "camera_offline", true, "trim 后仍能解析（存量行可能带空白）"},
		{"mechops_symptom", "", false, "症状行不是一个故障码，而是一个聚合体的自我描述"},
		{"mechops_", "", false, "前缀后面为空"},
		{"", "", false, "空 rule（非 mechops 规则混入 / 存量异常行）"},
		{"server_unreachable", "", false, "没有 mechops_ 前缀 → 不猜"},
		{"alert_cpu_high", "", false, "别的前缀 → 不猜"},
		{"mechops_symptom_x", "symptom_x", true, "只有**恰好** symptom 才拒，symptom_x 是合法 code"},
	}
	for _, tc := range cases {
		code, ok := FaultCodeOfRule(tc.rule)
		if ok != tc.ok || code != tc.code {
			t.Fatalf("FaultCodeOfRule(%q) = (%q, %v), want (%q, %v) —— %s",
				tc.rule, code, ok, tc.code, tc.ok, tc.why)
		}
	}
	// 逆函数必须与原函数互为反演（两处各自拼前缀是漂移的温床，一个方向一个函数）。
	for _, code := range []string{"server_unreachable", "collect_health"} {
		if back, ok := FaultCodeOfRule(RuleKeyOfFaultCode(code)); !ok || back != code {
			t.Fatalf("code %q 往返后 = (%q, %v)", code, back, ok)
		}
	}
}

// TestFaultCodeOfRule_CoversAllSeedTemplates 是裁定 Q-1 的必做交付项。
//
// 判据是**封闭映射** `faultFamilyByTemplate`（13 行，与 store/seed_rules.go 的
// 种子模板一一对应）：逐个断言 `FaultCodeOfRule("mechops_" + code)` 能还原出
// 非空 code。
//
// 它守住的是"漏登记会打红"：新增一条种子模板却忘了在封闭映射里登记，这条测试
// 不会红（它遍历的是映射表的 key），但 store 包的 seed_rules_test.go 会红；
// 而**这条**测试守的是另一半 —— 有人改动 FaultCodeOfRule 的归一规则（比如"顺手
// 也 TrimPrefix 掉 symptom"或"允许空 code"）时，13 条模板会集体解析失败。
func TestFaultCodeOfRule_CoversAllSeedTemplates(t *testing.T) {
	if len(faultFamilyByTemplate) != 13 {
		t.Fatalf("封闭模板映射有 %d 条，want 13（新增模板必须同时登记族，见 fault_family.go）",
			len(faultFamilyByTemplate))
	}
	for code := range faultFamilyByTemplate {
		if code == "" {
			t.Fatal("封闭映射里出现了空 code")
		}
		ruleKey := RuleKeyOfFaultCode(code)
		got, ok := FaultCodeOfRule(ruleKey)
		if !ok {
			t.Fatalf("模板 %q 解析不出 fault_code（rule=%q）：Top-5 会整批掉到 family_only", code, ruleKey)
		}
		if got != code {
			t.Fatalf("模板 %q 解析成 %q（往返不一致），rule=%q", code, got, ruleKey)
		}
		if FaultFamilyOfTemplate(got) == "" {
			t.Fatalf("模板 %q 的族为空：族是 family_only 那一档的唯一依据", code)
		}
	}
}
