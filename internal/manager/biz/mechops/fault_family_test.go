package mechops

import (
	"testing"
)

// T-01 验收：13 条内置模板逐个断言族；未命中 → other；**永不返回空串**；
// 常量集合封闭。

// TestFaultFamilyCoversAllSeededTemplates 是 13 条模板的口径表。
//
// 这张表同时是"族定义是否成立"的可验证判据：UAT-01 的 6 条异构设备告警
// （控制器 / RSU / 栏杆机 / 费显 / camera / 交换机）在这里必须落到**同一个族**
// （unreachable），否则族的轴选错了。
func TestFaultFamilyCoversAllSeededTemplates(t *testing.T) {
	cases := []struct {
		code   string
		family string
	}{
		// 失联 / 通信中断
		{"server_unreachable", FaultFamilyUnreachable},
		{"camera_offline", FaultFamilyUnreachable},
		{"vms_comm_lost", FaultFamilyUnreachable},
		{"tunnel_plc_offline", FaultFamilyUnreachable},
		{"network_unreachable", FaultFamilyUnreachable},
		// 服务 / 实例不可用
		{"database_down", FaultFamilyServiceDown},
		{"middleware_down", FaultFamilyServiceDown},
		{"business_app_down", FaultFamilyServiceDown},
		// 阈值型性能劣化
		{"server_cpu_high", FaultFamilyPerformance},
		{"datacenter_temp_high", FaultFamilyPerformance},
		// 干接点 / 物理报警输入
		{"tunnel_fire_alarm", FaultFamilyAlarmInput},
		{"datacenter_water_leak", FaultFamilyAlarmInput},
		// 采集链路
		{"collect_health", FaultFamilyCollectHealth},
	}
	if len(cases) != 13 {
		t.Fatalf("种子模板 = %d 条，want 13（store/seed_rules.go）", len(cases))
	}
	for _, tc := range cases {
		if got := FaultFamilyOfTemplate(tc.code); got != tc.family {
			t.Errorf("FaultFamilyOfTemplate(%q) = %q, want %q", tc.code, got, tc.family)
		}
	}
}

// TestFaultFamilyNeverReturnsEmptyString 钉住"新代码永不写空串"这条硬要求。
func TestFaultFamilyNeverReturnsEmptyString(t *testing.T) {
	inputs := []string{
		"", " ", "unknown", "rsu_link", "totally_made_up", "server_unreachable ",
		"COLLECT_HEALTH", "mechops_server_unreachable",
	}
	// 再补上全部 13 条模板 code 与 6 个族名本身（族名当 code 传进来也必须是
	// 一个合法族，而不是空串）。
	for code := range faultFamilyByTemplate {
		inputs = append(inputs, code)
	}
	inputs = append(inputs, allFaultFamilies...)
	for _, in := range inputs {
		got := FaultFamilyOfTemplate(in)
		if got == "" {
			t.Fatalf("FaultFamilyOfTemplate(%q) 返回空串 —— 空串只允许由 DDL 默认值产生", in)
		}
		if !IsFaultFamily(got) {
			t.Fatalf("FaultFamilyOfTemplate(%q) = %q，不在 6 个封闭取值里", in, got)
		}
	}
	// 未命中必须落 other，不能落别的族（落别的族等于凭空归类）。
	for _, in := range []string{"", "unknown", "user_custom_rule"} {
		if got := FaultFamilyOfTemplate(in); got != FaultFamilyOther {
			t.Fatalf("未命中 %q → %q, want %q", in, got, FaultFamilyOther)
		}
	}
}

// TestFaultFamilyClosedSet 保证常量集合封闭且与映射表的取值一致。
func TestFaultFamilyClosedSet(t *testing.T) {
	all := AllFaultFamilies()
	if len(all) != 6 {
		t.Fatalf("族 = %d 个，want 6: %v", len(all), all)
	}
	if all[5] != FaultFamilyOther {
		t.Fatalf("最后一个族必须是 other（报表列的固定顺序），got %q", all[5])
	}
	// 空串不是合法族：它没有常量，也不在封闭集合里。
	if IsFaultFamily("") {
		t.Fatal("空串不该是合法族（空串 = 未归类，不是族）")
	}
	if IsFaultFamily("unreachable ") {
		t.Fatal("IsFaultFamily 不该容忍前后空白")
	}
	// 映射表里不许出现集合外的值（拼错的族名会被 FaultFamilyOfTemplate 兜成
	// other，让整条模板静默归错类 —— 这里直接打红）。
	for code, family := range faultFamilyByTemplate {
		if !IsFaultFamily(family) {
			t.Errorf("模板 %q 映射到非法族 %q", code, family)
		}
	}
	// 映射表条数 = 14：漏登记一条会被 store 侧的 seed_rules_test.go 打红，
	// 这里给出同一个数字的第二处锚点。14 = 13 条设备类 + FR-506 的
	// spare_discontinued（DT-C-06，显式登记为 other）。
	if n := len(faultFamilyByTemplate); n != 15 {
		t.Errorf("映射表 = %d 条，want 15（与 seedRules 一一对应）", n)
	}
	// AllFaultFamilies 返回副本：调用方改它不能污染包状态。
	all[0] = "mutated"
	if AllFaultFamilies()[0] == "mutated" {
		t.Fatal("AllFaultFamilies 必须返回副本")
	}
}
