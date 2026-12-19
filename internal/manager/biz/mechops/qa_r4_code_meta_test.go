package mechops

// ---------------------------------------------------------------------------
// r4 / T-66c 的**独立**验收（QA）：存量补码的纯逻辑一半
//
// 被测对象（`596bd6df`，docs/17 §A / docs/18 §3~§4）：
//
//	CodeMetaRules / ClassifyCodeMeta   规则表 + 分类器（判不到就不猜）
//	CodeMetaPosition / …PositionOf     位置码三分支 + no_site 第四分支
//	PlanCodeMeta / CodeMetaCounts      逐行规划与计数（桶之和 == Total）
//	CountCodeMetaByRule / …ByEquCode   摘要分组
//	PlanDictEntries                    字典条目"已有/批内重复"的判定
//	FormatCodeMetaSummary / …PlanRowsFor  摘要与样例（纯文本，可 diff）
//
// 本文件**不复用**工程师的 `code_meta_test.go` 夹具（那边的函数名是 codeMeta*，
// 这边一律 qaR4*）。核心的一条是：把 47 清理后基线的**真实 150 行**（取自
// `.workbuddy/r4-names-all.out`）整表内嵌，逐行断言落点 ——
// 于是「planned=133 / skippedMissing=17」这个口径在本地就能证，而不是"上 47 看一眼"。
//
// 断言清单：
//
//	① 规则表自检：12 条、Key 唯一、SB 码合法且都在字典口径里、**不拿裸「车道」当关键字**
//	② 真实 150 行逐行分类：133 命中 / 17 不命中；码分布 70/7/1/1/1/17/9/10/1/1/15
//	③ 不误配回归：`验收车道1-barrier_gate` → SB096（不是 SB177）、`验收栏杆机` → SB096、
//	   大小写/空白归一、类型未知/为空 → 不猜
//	④ 位置码：空 / 非法 / 正常（16 字符 `ACC-A-SITE-CAB01` 必须过）+ no_site 第四分支
//	⑤ 规划：真实 150 行 → planned=133 / skippedMissing=17 / 其余桶 0，桶之和 == Total
//	⑥ 桶的优先级与半填行：existing 在 no_rule 之前、no_rule 在位置之前；
//	   半填行（只有一列有值）不算 existing、只补空的那列
//	⑦ PlanDictEntries：已有（含未生效/历史版本）跳过、批内自重复跳过、空码跳过、顺序保持
//	⑧ 摘要：dry-run 缺省、空段打 (none)、pending 封顶 20、out 路径必须打
// ---------------------------------------------------------------------------

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 47 的真实 150 行（.workbuddy/r4-names-all.out，清理后基线）
// ---------------------------------------------------------------------------

// qaR4Row 是一行存量设备的（resource_type + name）与**期望**落点。
//
// Want 为空表示"分类器必须判不到"（CSV 里会落 status=skipped reason=no_rule）。
type qaR4Row struct {
	Type string
	Name string
	Want string
}

// qaR4RealRows 返回 47 清理后基线的 150 行。
//
// 名称按类型分段内嵌：连号家族（验收批量设备001~051 / 验收车道1~8-* / B3 摄像机01~06 …）
// 用循环展开（与 47 上的真实名称逐字一致），其余逐条硬编码。
func qaR4RealRows() []qaR4Row {
	rows := make([]qaR4Row, 0, 150)
	add := func(ty, want string, names ...string) {
		for _, n := range names {
			rows = append(rows, qaR4Row{Type: ty, Name: n, Want: want})
		}
	}

	// --- acc_* 自定义类型（9 行）：规则表里没有这些类型 → 绝不猜 ---
	add("acc_1216_type", "",
		"1216复验-无契约资源",
		"1216复验-自定义类型资源",
		"1216复验-自定义类型资源-内部HTTP",
	)
	add("acc_a2_type_01", "",
		"A2 自定义设备01",
		"ACC-B3-MODBUS-01",
		"ACC-B3-SNMP-01",
		"B5 验收-Modbus 链路",
	)
	add("acc_a2_type_02", "", "A2 自定义设备02")
	add("acc_c_type_01", "", "验收C-新类型设备01")

	// --- business_app（15 行）：类型即设备 → SB178 ---
	add("business_app", "SB178",
		"ACC-B2 TLS 401",
		"ACC-B2-APP-HTTP-301",
		"ACC-B2-APP-HTTP-401",
		"ACC-B2-APP-HTTP-5XX",
		"B5 验收-ACC-B5-EVT-SYSLOG",
		"B5 验收-ACC-B5-EVT-TRAP",
		"B5 验收-ACC-B5-HTTP-AUTH",
		"B5 验收-ACC-B5-HTTP-FAIL",
		"B5 验收-ACC-B5-HTTP-FLAP",
		"B5 验收-ACC-B5-HTTP-OK",
		"B5 验收-ACC-B5-HTTP-REFUSED",
		"B5 验收-ACC-B5-HTTP-TIMEOUT",
		"B5 验收-ACC-B5-PROM-GLITCH",
		"B5 验收-ACC-B5-PROM-SKEW",
		"验收B-业务系统253",
	)

	// --- camera（70 行）：类型兜底 → SB006（不看名称）---
	add("camera", "SB006",
		"1216复验-换机新设备",
		"1216复验-摄像机252-ONVIF",
		"1216复验-摄像机253-ONVIF",
	)
	for i := 1; i <= 6; i++ {
		rows = append(rows, qaR4Row{"camera", fmt.Sprintf("B3 摄像机%02d", i), "SB006"})
	}
	add("camera", "SB006",
		"B5 验收-ACC-B5-ICMP-01",
		"验收B-摄像机252",
		"验收B-摄像机253",
		"验收B-摄像机253-ONVIF",
		"验收C-摄像机01",
		"验收单段编码",
		"验收契约绑定相机",
	)
	for i := 1; i <= 51; i++ {
		rows = append(rows, qaR4Row{"camera", fmt.Sprintf("验收批量设备%03d", i), "SB006"})
	}
	add("camera", "SB006",
		"验收摄像机253（真实可达）",
		"验收生命周期设备",
		"验收非法字符编码",
	)

	// --- gantry_device（3 行）：GCTL → SB075、RSU → SB074 ---
	add("gantry_device", "SB075", "验收-GCTL-01")
	add("gantry_device", "SB074", "验收门架RSU01", "验收门架RSU02")

	// --- lane_device（35 行）：17 车道控制 / 9 栏杆机 / 8 ETC 天线 / 1 泛化不补 ---
	for i := 1; i <= 8; i++ {
		rows = append(rows, qaR4Row{"lane_device", fmt.Sprintf("A2 车道控制%02d", i), "SB177"})
	}
	add("lane_device", "", "验收B-车道设备01") // 泛化：含「车道」但不能被判成车道控制器
	add("lane_device", "SB096", "验收栏杆机")
	for i := 1; i <= 8; i++ {
		rows = append(rows,
			qaR4Row{"lane_device", fmt.Sprintf("验收车道%d-barrier_gate", i), "SB096"},
			qaR4Row{"lane_device", fmt.Sprintf("验收车道%d-etc_antenna", i), "SB074"},
			qaR4Row{"lane_device", fmt.Sprintf("验收车道%d-lane_controller", i), "SB177"},
		)
	}
	add("lane_device", "SB177", "验收车道控制器")

	// --- network_device（1 行）→ SB115 ---
	add("network_device", "SB115", "验收-SW-01")

	// --- tunnel_device（17 行）：10 命中 / 7 判不到 ---
	add("tunnel_device", "", "A2 检修设备01", "A2 检修设备02")
	for i := 1; i <= 3; i++ {
		rows = append(rows, qaR4Row{"tunnel_device", fmt.Sprintf("A2 风机%02d", i), "SB158"})
	}
	for i := 2; i <= 5; i++ {
		rows = append(rows, qaR4Row{"tunnel_device", fmt.Sprintf("B3 隧道设备%02d", i), ""})
	}
	add("tunnel_device", "SB180", "B5 验收-ACC-B5-DTU-01")
	add("tunnel_device", "SB179", "验收-COVI-01")
	add("tunnel_device", "SB039", "验收-PLC-01")
	add("tunnel_device", "", "验收B-隧道机电01")
	add("tunnel_device", "SB158", "验收射流风机（换机新件）")
	for i := 1; i <= 3; i++ {
		rows = append(rows, qaR4Row{"tunnel_device", fmt.Sprintf("验收射流风机%02d", i), "SB158"})
	}
	return rows
}

// qaR4WantTypeCounts 是 47 的类型分布（150 行的构成）。
func qaR4WantTypeCounts() map[string]int {
	return map[string]int{
		"camera":         70,
		"lane_device":    35,
		"tunnel_device":  17,
		"business_app":   15,
		"acc_a2_type_01": 4,
		"gantry_device":  3,
		"acc_1216_type":  3,
		"network_device": 1,
		"acc_a2_type_02": 1,
		"acc_c_type_01":  1,
	}
}

// qaR4WantEquCodeCounts 是 docs/18 §6.1 的预期码分布（合计 133）。
func qaR4WantEquCodeCounts() map[string]int {
	return map[string]int{
		"SB006": 70, // 摄像机
		"SB158": 7,  // 风机
		"SB039": 1,  // PLC
		"SB179": 1,  // CO/VI
		"SB180": 1,  // DTU
		"SB177": 17, // 车道控制器
		"SB096": 9,  // 自动栏杆机
		"SB074": 10, // ETC 天线（lane 8 + gantry RSU 2）
		"SB075": 1,  // ETC 天线控制器（GCTL）
		"SB115": 1,  // 交换机
		"SB178": 15, // 业务应用系统
	}
}

// qaR4CountsToMap 把 []CodeMetaCount 摊成 map（比较用）。
func qaR4CountsToMap(list []CodeMetaCount) map[string]int {
	out := make(map[string]int, len(list))
	for _, c := range list {
		out[c.Key] = c.Count
	}
	return out
}

// qaR4CompareCounts 逐键比较两个分布（报出多/少/不等）。
func qaR4CompareCounts(t *testing.T, what string, got, want map[string]int) {
	t.Helper()
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s[%s] = %d, want %d", what, k, got[k], w)
		}
	}
	for k, g := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s 多了键 %q（%d）", what, k, g)
		}
	}
}

// qaR4PlanCountSum 是计数不变式的左边。
func qaR4PlanCountSum(c CodeMetaCounts) int {
	return c.Planned + c.SkippedExisting + c.SkippedNoSite + c.SkippedBadSite + c.SkippedMissing
}

// ---------------------------------------------------------------------------
// ① 规则表自检
// ---------------------------------------------------------------------------

func TestQAR4CodeMetaRuleTableSelfCheck(t *testing.T) {
	if len(CodeMetaRules) != 12 {
		t.Fatalf("规则表 %d 条, want 12（docs/18 §3 主表）", len(CodeMetaRules))
	}
	seenKey := map[string]string{}
	for _, rl := range CodeMetaRules {
		if rl.Key == "" {
			t.Errorf("规则有一条空 Key（%s → %s）", strings.Join(rl.ResourceTypes, ","), rl.EquNameCode)
		}
		if _, dup := seenKey[rl.Key]; dup {
			t.Errorf("规则 Key 重复：%q（by_rule 分组会合并两条规则）", rl.Key)
		}
		seenKey[rl.Key] = rl.EquNameCode
		if len(rl.ResourceTypes) == 0 {
			t.Errorf("规则 %q 没有 resource_type（永远命不中）", rl.Key)
		}
		for _, ty := range rl.ResourceTypes {
			if ty != normalizeCodeMetaToken(ty) {
				t.Errorf("规则 %q 的 resource_type %q 没归一（分类器拿归一后的值比）", rl.Key, ty)
			}
		}
		for _, kw := range rl.NameKeywords {
			if kw != normalizeCodeMetaToken(kw) {
				t.Errorf("规则 %q 的关键字 %q 没归一", rl.Key, kw)
			}
			if kw == "车道" {
				t.Errorf("规则 %q 把裸「车道」当关键字 —— 会把 验收车道1-barrier_gate 误判成车道控制器", rl.Key)
			}
		}
		if !ValidDictCode(DictTypeEquName, rl.EquNameCode) {
			t.Errorf("规则 %q 的设备名称码 %q 不合 SBxxx 形状", rl.Key, rl.EquNameCode)
		}
		if rl.EquName == "" {
			t.Errorf("规则 %q 缺 EquName（CSV/字典条目名要靠它同源）", rl.Key)
		}
	}

	// 规则里写的码必须真的会进字典（否则补出来的码在提交/审批路径被判 code_dict_missing）。
	newCodes := map[string]string{}
	for _, e := range CodeMetaNewEquNameEntries {
		if _, dup := newCodes[e.Code]; dup {
			t.Errorf("CodeMetaNewEquNameEntries 里 %q 重复", e.Code)
		}
		newCodes[e.Code] = e.Name
		if !ValidDictCode(DictTypeEquName, e.Code) {
			t.Errorf("待追加条目 %q 不合 SBxxx 形状", e.Code)
		}
		if e.Name == "" {
			t.Errorf("待追加条目 %q 缺名称", e.Code)
		}
		if SeededDictName(DictTypeEquName, e.Code) != "" {
			t.Errorf("待追加条目 %q 已在内置基础字典里（PlanDictEntries 会跳过它 → 规则用的码补不进字典）", e.Code)
		}
	}
	if len(CodeMetaNewEquNameEntries) != 11 {
		t.Errorf("待追加 equ_name 条目 %d 条, want 11（docs/18 §4.1）", len(CodeMetaNewEquNameEntries))
	}
	wantNewCodes := map[string]string{
		"SB006": "摄像机", "SB039": "PLC 交通区域控制单元", "SB074": "ETC 天线",
		"SB075": "ETC 天线控制器", "SB096": "自动栏杆机", "SB115": "交换机",
		"SB158": "风机", "SB177": "车道控制器", "SB178": "业务应用系统",
		"SB179": "CO/VI 一体检测器", "SB180": "数据传输单元（DTU）",
	}
	qaR4CompareStringMap(t, "CodeMetaNewEquNameEntries", newCodes, wantNewCodes)

	for _, rl := range CodeMetaRules {
		if _, ok := newCodes[rl.EquNameCode]; !ok {
			t.Errorf("规则 %q 用的码 %q 不在待追加条目里（补出来的码不在字典 → 提交被判 code_dict_missing）",
				rl.Key, rl.EquNameCode)
		}
		if newCodes[rl.EquNameCode] != rl.EquName {
			t.Errorf("规则 %q 的码名 %q 与字典条目名 %q 不一致（标签与字典两处口径）",
				rl.Key, rl.EquName, newCodes[rl.EquNameCode])
		}
	}
	// 三条类型兜底的 Key 必须自带后缀（否则 by_rule 分不出是哪条兜底）。
	for _, rl := range CodeMetaRules {
		if len(rl.NameKeywords) == 0 && !strings.HasSuffix(rl.Key, CodeMetaRuleTypeFallbackSuffix) {
			t.Errorf("类型兜底规则 Key = %q，缺后缀 %q", rl.Key, CodeMetaRuleTypeFallbackSuffix)
		}
	}
	if CodeMetaRuleTypeFallbackSuffix != ".type_fallback" {
		t.Errorf("CodeMetaRuleTypeFallbackSuffix = %q", CodeMetaRuleTypeFallbackSuffix)
	}
}

// qaR4CompareStringMap 逐键比较两个 string→string 表。
func qaR4CompareStringMap(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s[%s] = %q, want %q", what, k, got[k], w)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s 多了键 %q", what, k)
		}
	}
}

// ---------------------------------------------------------------------------
// ② 真实 150 行逐行分类
// ---------------------------------------------------------------------------

func TestQAR4ClassifyReal47Rows(t *testing.T) {
	rows := qaR4RealRows()
	if len(rows) != 150 {
		t.Fatalf("夹具 %d 行, want 150（47 清理后基线）", len(rows))
	}
	byType := map[string]int{}
	byCode := map[string]int{}
	hit, miss := 0, 0
	for _, r := range rows {
		byType[r.Type]++
		got := ClassifyCodeMeta(r.Type, r.Name)
		if r.Want == "" {
			// 判不到：OK=false、码为空、reason=no_rule（**绝不猜值**）。
			if got.OK {
				t.Errorf("%s/%q 判成了 %s（规则 %s）—— 这一类必须留在整改清单里",
					r.Type, r.Name, got.EquNameCode, got.Rule)
			}
			if got.EquNameCode != "" || got.EquName != "" {
				t.Errorf("%s/%q 判不到却带出了码 %q/%q", r.Type, r.Name, got.EquNameCode, got.EquName)
			}
			if got.Reason != CodeMetaReasonNoRule {
				t.Errorf("%s/%q reason = %q, want %q", r.Type, r.Name, got.Reason, CodeMetaReasonNoRule)
			}
			miss++
			continue
		}
		if !got.OK {
			t.Errorf("%s/%q 没命中，want %s（reason=%q）", r.Type, r.Name, r.Want, got.Reason)
			continue
		}
		if got.EquNameCode != r.Want {
			t.Errorf("%s/%q → %s（规则 %s）, want %s", r.Type, r.Name, got.EquNameCode, got.Rule, r.Want)
			continue
		}
		if got.EquName == "" || got.Rule == "" {
			t.Errorf("%s/%q 命中但缺 EquName/Rule（%q/%q）", r.Type, r.Name, got.EquName, got.Rule)
		}
		if got.Reason != "" {
			t.Errorf("%s/%q 命中却带 reason=%q", r.Type, r.Name, got.Reason)
		}
		byCode[got.EquNameCode]++
		hit++
	}
	if hit != 133 || miss != 17 {
		t.Errorf("命中 %d / 不命中 %d, want 133 / 17（docs/18 §6.1）", hit, miss)
	}
	qaR4CompareCounts(t, "type", byType, qaR4WantTypeCounts())
	qaR4CompareCounts(t, "equ_name_code", byCode, qaR4WantEquCodeCounts())
}

// ---------------------------------------------------------------------------
// ③ 不误配 + 归一化
// ---------------------------------------------------------------------------

func TestQAR4ClassifierDoesNotOvermatch(t *testing.T) {
	cases := []struct {
		name       string
		ty, nm     string
		wantCode   string
		wantRule   string
		wantNoRule bool
	}{
		// 「车道」不能当关键字：这三条是 docs/18 §3.1 注 1 的实测拆分。
		{"barrier_gate 不得被判成车道控制器", "lane_device", "验收车道1-barrier_gate", "SB096", "lane_device.name_barrier_gate", false},
		{"etc_antenna 不得被判成车道控制器", "lane_device", "验收车道1-etc_antenna", "SB074", "lane_device.name_etc_antenna", false},
		{"lane_controller → SB177", "lane_device", "验收车道1-lane_controller", "SB177", "lane_device.name_lane_controller", false},
		{"中文 栏杆机 → SB096", "lane_device", "验收栏杆机", "SB096", "lane_device.name_barrier_gate", false},
		{"车道控制（中文）→ SB177", "lane_device", "A2 车道控制01", "SB177", "lane_device.name_lane_controller", false},
		{"泛化「车道设备」不猜", "lane_device", "验收B-车道设备01", "", "", true},

		// 大小写 / 空白归一（resource_type 与 name 都是运营可改的自由文本）。
		{"大写关键字", "lane_device", "LANE_CONTROLLER-01", "SB177", "lane_device.name_lane_controller", false},
		{"小写 ETC 天线", "lane_device", "etc_antenna#3", "SB074", "lane_device.name_etc_antenna", false},
		{"中文 + 大小写混合 ETC 天线", "lane_device", "验收ETC天线02", "SB074", "lane_device.name_etc_antenna", false},
		{"名称首尾空白", "lane_device", "  验收栏杆机  ", "SB096", "lane_device.name_barrier_gate", false},
		{"类型大写", "CAMERA", "随便什么名字", "SB006", "camera" + CodeMetaRuleTypeFallbackSuffix, false},
		{"类型带空白", " camera ", "随便什么名字", "SB006", "camera" + CodeMetaRuleTypeFallbackSuffix, false},

		// 隧道机电四条关键字。
		{"射流风机", "tunnel_device", "验收射流风机（换机新件）", "SB158", "tunnel_device.name_fan", false},
		{"宽关键字 风机", "tunnel_device", "A2 风机01", "SB158", "tunnel_device.name_fan", false},
		{"PLC", "tunnel_device", "验收-PLC-01", "SB039", "tunnel_device.name_plc", false},
		{"交通区域控制（中文）", "tunnel_device", "隧道交通区域控制单元", "SB039", "tunnel_device.name_plc", false},
		{"COVI", "tunnel_device", "验收-COVI-01", "SB179", "tunnel_device.name_covi", false},
		{"CO/VI 写法", "tunnel_device", "CO/VI 一体检测器", "SB179", "tunnel_device.name_covi", false},
		{"DTU", "tunnel_device", "B5 验收-ACC-B5-DTU-01", "SB180", "tunnel_device.name_dtu", false},
		{"隧道泛化不猜", "tunnel_device", "验收B-隧道机电01", "", "", true},
		{"隧道设备（B3）不猜", "tunnel_device", "B3 隧道设备02", "", "", true},

		// 门架两条。
		{"RSU", "gantry_device", "验收门架RSU01", "SB074", "gantry_device.name_rsu", false},
		{"GCTL", "gantry_device", "验收-GCTL-01", "SB075", "gantry_device.name_gctl", false},
		{"门架控制（中文）", "gantry_device", "门架控制单元01", "SB075", "gantry_device.name_gctl", false},

		// 类型兜底三态。
		{"camera 不看名称", "camera", "完全不含关键字的名字", "SB006", "camera" + CodeMetaRuleTypeFallbackSuffix, false},
		{"network_device → SB115", "network_device", "验收-SW-01", "SB115", "network_device" + CodeMetaRuleTypeFallbackSuffix, false},
		{"business_app → SB178", "business_app", "验收B-业务系统253", "SB178", "business_app" + CodeMetaRuleTypeFallbackSuffix, false},

		// 不猜。
		{"类型为空", "", "验收栏杆机", "", "", true},
		{"类型未知", "acc_a2_type_01", "ACC-B3-MODBUS-01", "", "", true},
		{"名称为空且类型无兜底", "lane_device", "", "", "", true},
		{"名称为空且类型有兜底", "camera", "", "SB006", "camera" + CodeMetaRuleTypeFallbackSuffix, false},
		{"类型只是长得像", "camera_x", "摄像机", "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ClassifyCodeMeta(c.ty, c.nm)
			if c.wantNoRule {
				if got.OK {
					t.Fatalf("判成了 %s（规则 %s），want 不猜", got.EquNameCode, got.Rule)
				}
				if got.Reason != CodeMetaReasonNoRule {
					t.Errorf("reason = %q, want %q", got.Reason, CodeMetaReasonNoRule)
				}
				return
			}
			if !got.OK {
				t.Fatalf("没命中（reason=%q），want %s", got.Reason, c.wantCode)
			}
			if got.EquNameCode != c.wantCode {
				t.Errorf("equ_name_code = %q, want %q", got.EquNameCode, c.wantCode)
			}
			if got.Rule != c.wantRule {
				t.Errorf("rule = %q, want %q", got.Rule, c.wantRule)
			}
		})
	}
}

// TestQAR4BarrierGateNeverLandsOnLaneController 是那条最重要的回归的"钉子"：
// 规则表若被人加了裸「车道」关键字，这里必须红。整表扫 8 条 barrier_gate。
func TestQAR4BarrierGateNeverLandsOnLaneController(t *testing.T) {
	for i := 1; i <= 8; i++ {
		name := fmt.Sprintf("验收车道%d-barrier_gate", i)
		got := ClassifyCodeMeta("lane_device", name)
		if !got.OK || got.EquNameCode != "SB096" {
			t.Errorf("%s → %q（OK=%v）, want SB096（自动栏杆机）", name, got.EquNameCode, got.OK)
		}
		if strings.HasSuffix(got.Rule, "name_lane_controller") {
			t.Errorf("%s 命中了车道控制器规则 %q（误配）", name, got.Rule)
		}
	}
}

// ---------------------------------------------------------------------------
// ④ 位置码派生
// ---------------------------------------------------------------------------

func TestQAR4CodeMetaPosition(t *testing.T) {
	// 47 的站点码形状刚好卡在上限上：16 字符必须通过（判据是 len <= 16）。
	const maxLenCode = "ACC-A-SITE-CAB01"
	if len(maxLenCode) != 16 {
		t.Fatalf("夹具长度 %d, want 16", len(maxLenCode))
	}
	if len(maxLenCode) != EquPositionMaxLen {
		t.Fatalf("EquPositionMaxLen = %d, want 16（equ_position 列宽 size:16）", EquPositionMaxLen)
	}
	tooLong := maxLenCode + "X" // 17 字符

	cases := []struct {
		name       string
		code, zh   string
		wantCode   string
		wantName   string
		wantReason string
	}{
		{"空站点码 → empty_site_code", "", "蜀山隧道", "", "", CodeMetaReasonEmptySiteCode},
		{"只有空白 → empty_site_code", "   ", "蜀山隧道", "", "", CodeMetaReasonEmptySiteCode},
		{"16 字符站点码通过", maxLenCode, "47 验收站点", maxLenCode, "47 验收站点", ""},
		{"17 字符 → bad_site_code", tooLong, "超长站点", "", "", CodeMetaReasonBadSiteCode},
		{"小写站点码被归一成大写", "acc-a-site-cab01", "验收站点", maxLenCode, "验收站点", ""},
		{"含空格 → bad_site_code", "ACC A", "带空格", "", "", CodeMetaReasonBadSiteCode},
		{"双连字符 → bad_site_code", "ACC--A-SITE", "双连字符", "", "", CodeMetaReasonBadSiteCode},
		{"非 ASCII → bad_site_code", "站点01", "中文码", "", "", CodeMetaReasonBadSiteCode},
		{"站点名空 → 回落成位置码", "ST-T01", "", "ST-T01", "ST-T01", ""},
		{"站点名只有空白 → 回落成位置码", "ST-T01", "   ", "ST-T01", "ST-T01", ""},
		{"站点名去空白", "ST-T01", "  蜀山隧道  ", "ST-T01", "蜀山隧道", ""},
		{"站点码两端空白被去掉", "  ST-T01  ", "蜀山隧道", "ST-T01", "蜀山隧道", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, name, reason := CodeMetaPosition(c.code, c.zh)
			if reason != c.wantReason {
				t.Errorf("reason = %q, want %q", reason, c.wantReason)
			}
			if code != c.wantCode {
				t.Errorf("posCode = %q, want %q", code, c.wantCode)
			}
			if name != c.wantName {
				t.Errorf("posName = %q, want %q", name, c.wantName)
			}
			if reason != "" && (code != "" || name != "") {
				t.Errorf("回落分支不该带出位置码/位置名：%q/%q", code, name)
			}
		})
	}
	// 判据与 ValidDictCode 同源：这里的每一条 bad 都必须被 ValidDictCode 也判假。
	for _, bad := range []string{tooLong, "ACC A", "ACC--A-SITE", "站点01", ""} {
		if ValidDictCode(DictTypeEquPosition, bad) {
			t.Errorf("夹具 %q 竟然过了 ValidDictCode（CodeMetaPosition 的判据不只靠它）", bad)
		}
	}
	if !ValidDictCode(DictTypeEquPosition, maxLenCode) {
		t.Errorf("%q 没过 ValidDictCode（16 字符是上限内的合法形状）", maxLenCode)
	}
}

func TestQAR4CodeMetaPositionOfFourthBranch(t *testing.T) {
	// 站点行不存在 / site_id=0 → no_site（不需要人工分流，补站点即可）。
	if code, name, reason := CodeMetaPositionOf(false, "ACC-A-SITE-CAB01", "有名字也没用"); reason != CodeMetaReasonNoSite ||
		code != "" || name != "" {
		t.Errorf("sitePresent=false → %q/%q/%q, want \"\"/\"\"/%q", code, name, reason, CodeMetaReasonNoSite)
	}
	// 站点在 → 落到三分支。
	if _, _, reason := CodeMetaPositionOf(true, "ACC-A-SITE-CAB01", "验收站点"); reason != "" {
		t.Errorf("sitePresent=true 正路径 reason = %q, want 空", reason)
	}
	if _, _, reason := CodeMetaPositionOf(true, "", "验收站点"); reason != CodeMetaReasonEmptySiteCode {
		t.Errorf("站点在但码空 → reason = %q, want %q", reason, CodeMetaReasonEmptySiteCode)
	}
	if _, _, reason := CodeMetaPositionOf(true, "ACC-A-SITE-CAB01X", "验收站点"); reason != CodeMetaReasonBadSiteCode {
		t.Errorf("站点码超长 → reason = %q, want %q", reason, CodeMetaReasonBadSiteCode)
	}
	// no_site 与 bad_site_code 必须互斥（两者要人分流处理）。
	if CodeMetaReasonNoSite == CodeMetaReasonBadSiteCode {
		t.Error("no_site 与 bad_site_code 成了同一个串（分流就没了）")
	}
}

// ---------------------------------------------------------------------------
// ⑤ 真实 150 行的规划与计数
// ---------------------------------------------------------------------------

func TestQAR4PlanCodeMetaReal150Rows(t *testing.T) {
	rows := qaR4RealRows()
	if len(rows) != 150 {
		t.Fatalf("夹具 %d 行, want 150", len(rows))
	}
	const siteID = uint64(47)
	const siteCode = "ACC-A-SITE-CAB01" // 16 字符
	const siteName = "47 验收站点"
	siteNames := map[uint64]string{siteID: siteName}

	in := make([]CodeMetaRow, 0, len(rows))
	for i, r := range rows {
		in = append(in, CodeMetaRow{
			ID: uint64(i + 1), Dom: "dom:2", ResourceType: r.Type, Name: r.Name,
			SiteID: siteID, SiteCode: siteCode,
			// 存量基线：两列都是空串（45 的现状）。
			EquipNameCode: "", EquipPositionCode: "",
		})
	}
	plan, counts := PlanCodeMeta(in, siteNames)

	// 1) 计数口径（docs/18 §6.1 方案 A）。
	if counts.Total != 150 {
		t.Errorf("Total = %d, want 150", counts.Total)
	}
	if counts.Planned != 133 {
		t.Errorf("Planned = %d, want 133", counts.Planned)
	}
	if counts.SkippedMissing != 17 {
		t.Errorf("SkippedMissing = %d, want 17", counts.SkippedMissing)
	}
	if counts.SkippedExisting != 0 {
		t.Errorf("SkippedExisting = %d, want 0（存量两列都是空串）", counts.SkippedExisting)
	}
	if counts.SkippedNoSite != 0 {
		t.Errorf("SkippedNoSite = %d, want 0（site_id 全非空）", counts.SkippedNoSite)
	}
	if counts.SkippedBadSite != 0 {
		t.Errorf("SkippedBadSite = %d, want 0（16 字符站点码合法）", counts.SkippedBadSite)
	}
	// 2) 每行落且只落一个桶。
	if got := qaR4PlanCountSum(counts); got != counts.Total {
		t.Errorf("桶之和 = %d, Total = %d（有行落进两个桶或一个都没落）", got, counts.Total)
	}
	if len(plan) != len(in) {
		t.Fatalf("计划 %d 行, want %d 行（计划必须与输入一一对应）", len(plan), len(in))
	}

	// 3) 码分布（by_equ_code）。
	qaR4CompareCounts(t, "by_equ_code", qaR4CountsToMap(CountCodeMetaByEquCode(plan)), qaR4WantEquCodeCounts())

	// 4) 规则分组（by_rule）：合计必须等于 Planned，且按 key 升序。
	byRule := CountCodeMetaByRule(plan)
	ruleSum := 0
	for i, c := range byRule {
		ruleSum += c.Count
		if i > 0 && byRule[i-1].Key >= c.Key {
			t.Errorf("by_rule 未按 key 升序：%q 在 %q 之前", byRule[i-1].Key, c.Key)
		}
	}
	if ruleSum != counts.Planned {
		t.Errorf("by_rule 合计 = %d, want Planned = %d", ruleSum, counts.Planned)
	}
	wantByRule := map[string]int{
		"tunnel_device.name_fan":                          7,
		"tunnel_device.name_plc":                          1,
		"tunnel_device.name_covi":                         1,
		"tunnel_device.name_dtu":                          1,
		"lane_device.name_lane_controller":                17,
		"lane_device.name_barrier_gate":                   9,
		"lane_device.name_etc_antenna":                    8,
		"gantry_device.name_rsu":                          2,
		"gantry_device.name_gctl":                         1,
		"camera" + CodeMetaRuleTypeFallbackSuffix:         70,
		"network_device" + CodeMetaRuleTypeFallbackSuffix: 1,
		"business_app" + CodeMetaRuleTypeFallbackSuffix:   15,
	}
	qaR4CompareCounts(t, "by_rule", qaR4CountsToMap(byRule), wantByRule)

	// 5) 逐行不变量：规划行有两码 + 位置名；跳过行一个码都不带。
	for i, p := range plan {
		if p.ID != in[i].ID {
			t.Errorf("第 %d 行 id = %d, want %d（顺序不能变，CSV 按它复核）", i, p.ID, in[i].ID)
		}
		if p.Skip {
			if p.Reason != CodeMetaReasonNoRule {
				t.Errorf("id=%d 跳过原因 = %q, want %q", p.ID, p.Reason, CodeMetaReasonNoRule)
			}
			if p.NewNameCode != "" || p.NewPosCode != "" || p.PosName != "" {
				t.Errorf("id=%d 跳过了却带出新值 %q/%q/%q", p.ID, p.NewNameCode, p.NewPosCode, p.PosName)
			}
			if p.Rule != "" {
				t.Errorf("id=%d 跳过了却有 rule=%q", p.ID, p.Rule)
			}
			continue
		}
		if p.NewNameCode == "" {
			t.Errorf("id=%d 规划了但没有设备名称码", p.ID)
		}
		if p.NewPosCode != siteCode {
			t.Errorf("id=%d NewPosCode = %q, want %q", p.ID, p.NewPosCode, siteCode)
		}
		if p.PosName != siteName {
			t.Errorf("id=%d PosName = %q, want %q", p.ID, p.PosName, siteName)
		}
		if p.Rule == "" {
			t.Errorf("id=%d 规划了但没有 rule（CSV 的 rule 列会空）", p.ID)
		}
		if p.OldNameCode != "" || p.OldPosCode != "" {
			t.Errorf("id=%d 存量的 old_* 应该是空串：%q/%q", p.ID, p.OldNameCode, p.OldPosCode)
		}
		if p.SiteCode != siteCode || p.ResourceType == "" || p.Name == "" || p.Dom != "dom:2" {
			t.Errorf("id=%d 的投影字段丢了：%+v", p.ID, p)
		}
	}
}

// TestQAR4PlanCodeMetaSampleLimit 摘要样例的截断（前 20 行、跳过行不计）。
func TestQAR4PlanCodeMetaSampleLimit(t *testing.T) {
	rows := qaR4RealRows()
	in := make([]CodeMetaRow, 0, len(rows))
	for i, r := range rows {
		in = append(in, CodeMetaRow{
			ID: uint64(i + 1), Dom: "dom:2", ResourceType: r.Type, Name: r.Name,
			SiteID: 47, SiteCode: "ACC-A-SITE-CAB01",
		})
	}
	siteNames := map[uint64]string{47: "47 验收站点"}
	plan, _ := PlanCodeMeta(in, siteNames)

	sample := CodeMetaPlanRowsFor(plan, 20)
	if len(sample) != 20 {
		t.Fatalf("sample = %d 行, want 20", len(sample))
	}
	for _, p := range sample {
		if p.Skip {
			t.Errorf("样例里混进了跳过行 id=%d（reason=%s）", p.ID, p.Reason)
		}
	}
	// limit<=0 = 全部非跳过行（= Planned）。
	if all := CodeMetaPlanRowsFor(plan, 0); len(all) != 133 {
		t.Errorf("limit=0 取到 %d 行, want 133（全部规划行）", len(all))
	}
	// 空计划 → 空切片而不是 nil panic 的形态。
	if got := CodeMetaPlanRowsFor(nil, 20); len(got) != 0 {
		t.Errorf("空计划取了 %d 行, want 0", len(got))
	}
}

// ---------------------------------------------------------------------------
// ⑥ 桶的优先级与半填行
// ---------------------------------------------------------------------------

func TestQAR4PlanCodeMetaBuckets(t *testing.T) {
	const siteID = uint64(88)
	siteNames := map[uint64]string{siteID: "验收站点"}

	t.Run("两列都已填 → existing（即使类型判不到）", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 1, ResourceType: "acc_a2_type_01", Name: "ACC-B3-MODBUS-01",
			SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01",
			EquipNameCode: "SB010", EquipPositionCode: "ST-T01",
		}}, siteNames)
		if counts.SkippedExisting != 1 || counts.SkippedMissing != 0 || counts.Planned != 0 {
			t.Fatalf("counts = %+v, want 只有 SkippedExisting=1（existing 在 no_rule 之前）", counts)
		}
		p := plan[0]
		if p.Reason != CodeMetaReasonExisting {
			t.Errorf("reason = %q, want %q", p.Reason, CodeMetaReasonExisting)
		}
		// new_* 必须是"落库后会是什么值"（= 旧值，因为一列都不该被改）。
		if p.NewNameCode != "SB010" || p.NewPosCode != "ST-T01" {
			t.Errorf("new_* = %q/%q, want 旧值 SB010/ST-T01", p.NewNameCode, p.NewPosCode)
		}
		if p.Rule != "" {
			t.Errorf("existing 行不该带 rule：%q", p.Rule)
		}
	})

	t.Run("判不到（no_rule）在位置派生之前 → 计入 SkippedMissing 而不是 no_site", func(t *testing.T) {
		_, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 2, ResourceType: "acc_1216_type", Name: "1216复验-无契约资源",
			SiteID: 0, // 连站点都没挂
		}}, nil)
		if counts.SkippedMissing != 1 || counts.SkippedNoSite != 0 {
			t.Fatalf("counts = %+v, want SkippedMissing=1 / SkippedNoSite=0", counts)
		}
	})

	t.Run("半填行：只填了名称码 → 补位置码，名称码不动", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 3, ResourceType: "camera", Name: "验收批量设备001",
			SiteID: siteID, SiteCode: "acc-a-site-cab01",
			EquipNameCode: "SB010", EquipPositionCode: "",
		}}, siteNames)
		if counts.Planned != 1 || counts.SkippedExisting != 0 {
			t.Fatalf("counts = %+v, want Planned=1（半填行不算 existing，否则永远补不上）", counts)
		}
		p := plan[0]
		if p.NewNameCode != "SB010" {
			t.Errorf("NewNameCode = %q, want 旧值 SB010（只填空列）", p.NewNameCode)
		}
		if p.NewPosCode != "ACC-A-SITE-CAB01" {
			t.Errorf("NewPosCode = %q, want 派生出来的位置码", p.NewPosCode)
		}
		if p.OldNameCode != "SB010" || p.OldPosCode != "" {
			t.Errorf("old_* = %q/%q, want SB010/空", p.OldNameCode, p.OldPosCode)
		}
		// 位置码是我们补的（旧值为空）→ 位置名也照派生（N-2 的另一半：
		// 判据是"旧位置码为空"，不是"位置名为空"）。
		if p.PosName != "验收站点" {
			t.Errorf("PosName = %q, want 验收站点（位置码是我们补的，名字一起补）", p.PosName)
		}
	})

	t.Run("半填行：只填了位置码 → 补名称码，位置码不动", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 4, ResourceType: "tunnel_device", Name: "验收-PLC-01",
			SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01",
			EquipNameCode: "", EquipPositionCode: "ST-T01",
		}}, siteNames)
		if counts.Planned != 1 || counts.SkippedExisting != 0 {
			t.Fatalf("counts = %+v, want Planned=1", counts)
		}
		p := plan[0]
		if p.NewNameCode != "SB039" {
			t.Errorf("NewNameCode = %q, want SB039", p.NewNameCode)
		}
		if p.NewPosCode != "ST-T01" {
			t.Errorf("NewPosCode = %q, want 旧值 ST-T01（不能覆盖已有位置码）", p.NewPosCode)
		}
		// N-2：位置码是**别人填的**（旧值非空）→ 不派生位置名。否则会造出
		// 「位置码 ST-T01 / 位置名 = 按 site_id 派生的另一个站点名」的错配。
		if p.PosName != "" {
			t.Errorf("PosName = %q, want 空（位置码不是我们补的，不许盖一个派生的位置名上去）", p.PosName)
		}
	})

	t.Run("site_id=0 → no_site", func(t *testing.T) {
		_, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 5, ResourceType: "camera", Name: "x", SiteID: 0, SiteCode: "ACC-A-SITE-CAB01",
		}}, siteNames)
		if counts.SkippedNoSite != 1 || counts.Planned != 0 {
			t.Errorf("counts = %+v, want SkippedNoSite=1", counts)
		}
	})

	t.Run("site_id 悬挂（站点行不存在/已软删）→ no_site", func(t *testing.T) {
		_, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 6, ResourceType: "camera", Name: "x", SiteID: 999, SiteCode: "ACC-A-SITE-CAB01",
		}}, siteNames) // 999 不在 map 里
		if counts.SkippedNoSite != 1 || counts.Planned != 0 {
			t.Errorf("counts = %+v, want SkippedNoSite=1", counts)
		}
	})

	t.Run("站点在但 name_zh 为空 → 位置名回落成位置码（仍算 planned）", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 7, ResourceType: "camera", Name: "x", SiteID: 42, SiteCode: "ST-T01",
		}}, map[uint64]string{42: ""})
		if counts.Planned != 1 {
			t.Fatalf("counts = %+v, want Planned=1", counts)
		}
		if plan[0].PosName != "ST-T01" {
			t.Errorf("PosName = %q, want 回落成 ST-T01（空位置名在台账上是一列空白）", plan[0].PosName)
		}
	})

	t.Run("站点在但 site_code 空 → 计入 SkippedNoSite（reason=empty_site_code）", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 8, ResourceType: "camera", Name: "x", SiteID: 42, SiteCode: "",
		}}, map[uint64]string{42: "有站点"})
		if counts.SkippedNoSite != 1 || counts.SkippedBadSite != 0 || counts.Planned != 0 {
			t.Errorf("counts = %+v, want SkippedNoSite=1（摘要只有 noSite/badSite 两个计数）", counts)
		}
		if plan[0].Reason != CodeMetaReasonEmptySiteCode {
			t.Errorf("reason = %q, want %q（CSV 里要能区分「码空」与「站点缺失」）",
				plan[0].Reason, CodeMetaReasonEmptySiteCode)
		}
	})

	t.Run("站点码超长 → SkippedBadSite（reason=bad_site_code）", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 9, ResourceType: "camera", Name: "x", SiteID: 42, SiteCode: "ACC-A-SITE-CAB01X",
		}}, map[uint64]string{42: "有站点"})
		if counts.SkippedBadSite != 1 || counts.SkippedNoSite != 0 || counts.Planned != 0 {
			t.Errorf("counts = %+v, want SkippedBadSite=1", counts)
		}
		if plan[0].Reason != CodeMetaReasonBadSiteCode {
			t.Errorf("reason = %q, want %q", plan[0].Reason, CodeMetaReasonBadSiteCode)
		}
	})

	t.Run("混合 6 行：桶之和 == Total", func(t *testing.T) {
		rows := []CodeMetaRow{
			{ID: 11, ResourceType: "camera", Name: "c1", SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01"},       // planned
			{ID: 12, ResourceType: "acc_c_type_01", Name: "x", SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01"}, // missing
			{ID: 13, ResourceType: "camera", Name: "c2", SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01",
				EquipNameCode: "SB006", EquipPositionCode: "ACC-A-SITE-CAB01"}, // existing
			{ID: 14, ResourceType: "camera", Name: "c3", SiteID: 0, SiteCode: "ACC-A-SITE-CAB01"},   // no_site
			{ID: 15, ResourceType: "camera", Name: "c4", SiteID: 42, SiteCode: "ACC-A-SITE-CAB01X"}, // bad_site
			{ID: 16, ResourceType: "lane_device", Name: "验收车道1-barrier_gate", SiteID: siteID,
				SiteCode: "ACC-A-SITE-CAB01", EquipPositionCode: "ST-T01"}, // planned（半填）
		}
		_, counts := PlanCodeMeta(rows, map[uint64]string{
			siteID: "验收站点", 42: "超长站点",
		})
		if counts.Total != 6 {
			t.Errorf("Total = %d, want 6", counts.Total)
		}
		if counts.Planned != 2 || counts.SkippedMissing != 1 || counts.SkippedExisting != 1 ||
			counts.SkippedNoSite != 1 || counts.SkippedBadSite != 1 {
			t.Errorf("counts = %+v, want planned=2/other=1 each", counts)
		}
		if got := qaR4PlanCountSum(counts); got != counts.Total {
			t.Errorf("桶之和 = %d, Total = %d", got, counts.Total)
		}
	})

	t.Run("空输入 → 零计数零计划", func(t *testing.T) {
		plan, counts := PlanCodeMeta(nil, nil)
		if len(plan) != 0 || counts != (CodeMetaCounts{}) {
			t.Errorf("空输入得到 plan=%d counts=%+v", len(plan), counts)
		}
	})
}

// TestQAR4PlanPosNameOnlyWhenPosCodeEmpty 是 QA N-2 的规划侧钉子。
//
// 判据是「**旧位置码为空**」而不是「位置名为空」：位置码若是别人填的（旧值非空），
// 那一行的位置名该由人补 —— 我们按 `site_id` 派生的名字属于**另一个**位置语义，
// 写进去就是"位置码是 A、位置名是 B"的错配（台账上看起来还"齐全"，最难查）。
//
// 三形态逐条钉住，并保留"真实 150 行仍全部派生 PosName"这条正路径不变量。
func TestQAR4PlanPosNameOnlyWhenPosCodeEmpty(t *testing.T) {
	const siteID = uint64(88)
	siteNames := map[uint64]string{siteID: "47 验收站点"}

	t.Run("旧位置码有值 → 不派生位置名", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 1, ResourceType: "tunnel_device", Name: "验收-PLC-01",
			SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01", EquipPositionCode: "ST-T01",
		}}, siteNames)
		if counts.Planned != 1 {
			t.Fatalf("counts = %+v, want Planned=1", counts)
		}
		p := plan[0]
		if p.PosName != "" {
			t.Errorf("PosName = %q, want 空（位置码不是我们补的）", p.PosName)
		}
		if p.NewNameCode != "SB039" || p.NewPosCode != "ST-T01" {
			t.Errorf("new = %q/%q, want SB039/ST-T01", p.NewNameCode, p.NewPosCode)
		}
	})

	t.Run("旧名称码有值、位置码空 → 位置名照派生", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 2, ResourceType: "camera", Name: "验收批量设备001",
			SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01", EquipNameCode: "SB010",
		}}, siteNames)
		if counts.Planned != 1 {
			t.Fatalf("counts = %+v, want Planned=1", counts)
		}
		p := plan[0]
		if p.PosName != "47 验收站点" {
			t.Errorf("PosName = %q, want 47 验收站点（位置码是空的，名字该一起补）", p.PosName)
		}
		if p.NewPosCode != "ACC-A-SITE-CAB01" || p.NewNameCode != "SB010" {
			t.Errorf("new = %q/%q, want ACC-A-SITE-CAB01/SB010", p.NewPosCode, p.NewNameCode)
		}
	})

	t.Run("两列全空 → 位置名照派生", func(t *testing.T) {
		plan, counts := PlanCodeMeta([]CodeMetaRow{{
			ID: 3, ResourceType: "camera", Name: "验收批量设备002",
			SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01",
		}}, siteNames)
		if counts.Planned != 1 {
			t.Fatalf("counts = %+v, want Planned=1", counts)
		}
		if plan[0].PosName != "47 验收站点" {
			t.Errorf("PosName = %q, want 47 验收站点", plan[0].PosName)
		}
	})

	t.Run("真实 150 行（两列全空）→ 133 条规划行全部派生 PosName（正路径不退化）", func(t *testing.T) {
		rows := qaR4RealRows()
		in := make([]CodeMetaRow, 0, len(rows))
		for i, r := range rows {
			in = append(in, CodeMetaRow{
				ID: uint64(i + 1), Dom: "dom:2", ResourceType: r.Type, Name: r.Name,
				SiteID: siteID, SiteCode: "ACC-A-SITE-CAB01",
			})
		}
		plan, counts := PlanCodeMeta(in, siteNames)
		if counts.Planned != 133 {
			t.Fatalf("Planned = %d, want 133", counts.Planned)
		}
		missing := 0
		for _, p := range plan {
			if p.Skip {
				continue
			}
			if p.PosName != "47 验收站点" {
				missing++
			}
		}
		if missing != 0 {
			t.Errorf("133 条规划行里有 %d 条没有派生 PosName（正路径被 N-2 的收紧改坏了）", missing)
		}
	})
}

// ---------------------------------------------------------------------------
// ⑦ 字典条目计划
// ---------------------------------------------------------------------------

// qaR4Version 造一版字典（EffectiveAt 缺省是未来 —— 用来证"查重不看生效时间"）。
func qaR4Version(dictType, version, codesJSON string, effectiveAt time.Time) *mechops.CodeDictVersion {
	return &mechops.CodeDictVersion{
		DictType: dictType, Version: version,
		AddedCodesJSON: codesJSON, EffectiveAt: effectiveAt,
	}
}

func TestQAR4PlanDictEntries(t *testing.T) {
	entries11 := CodeMetaNewEquNameEntries
	if len(entries11) != 11 {
		t.Fatalf("夹具 %d 条, want 11", len(entries11))
	}

	t.Run("没有任何版本 + 全是新码 → 全部进 toAdd，顺序保持", func(t *testing.T) {
		toAdd, skipped := PlanDictEntries(DictTypeEquName, entries11, nil)
		if len(toAdd) != 11 || len(skipped) != 0 {
			t.Fatalf("toAdd=%d skipped=%d, want 11/0", len(toAdd), len(skipped))
		}
		for i, e := range toAdd {
			if e.Code != entries11[i].Code {
				t.Errorf("第 %d 条 = %q, want %q（added_codes_json 的顺序就是评审时看的顺序）",
					i, e.Code, entries11[i].Code)
			}
		}
	})

	t.Run("内置基础字典里已有的码 → skipped", func(t *testing.T) {
		// SB002 是 SeededDict(equ_name) 里的（"车道控制器"）——已存在就不该再写一版。
		toAdd, skipped := PlanDictEntries(DictTypeEquName, []DictEntry{
			{Code: "SB002", Name: "车道控制器"},
			{Code: "SB006", Name: "摄像机"},
		}, nil)
		if len(toAdd) != 1 || toAdd[0].Code != "SB006" {
			t.Errorf("toAdd = %v, want 只有 SB006", toAdd)
		}
		if len(skipped) != 1 || skipped[0].Code != "SB002" {
			t.Errorf("skipped = %v, want 只有 SB002", skipped)
		}
	})

	t.Run("已有版本里的码 → skipped（含未生效版本：查重不看生效时间）", func(t *testing.T) {
		future := time.Now().Add(30 * 24 * time.Hour)
		versions := []*mechops.CodeDictVersion{
			qaR4Version(DictTypeEquName, "v1", DictEntriesJSON([]DictEntry{
				{Code: "SB006", Name: "摄像机"},
			}), future),
		}
		// 关键契约：DictCodeExists 不看 effective_at（否则今天录了"下月生效"，
		// 明天再录一次同码就会有两个条目）。
		if !DictCodeExists(DictTypeEquName, "SB006", versions) {
			t.Fatal("夹具前提不成立：未来生效版本里的码应被 DictCodeExists 判为已有")
		}
		toAdd, skipped := PlanDictEntries(DictTypeEquName, []DictEntry{
			{Code: "SB006", Name: "摄像机"},
			{Code: "SB158", Name: "风机"},
		}, versions)
		if len(toAdd) != 1 || toAdd[0].Code != "SB158" {
			t.Errorf("toAdd = %v, want 只有 SB158", toAdd)
		}
		if len(skipped) != 1 || skipped[0].Code != "SB006" {
			t.Errorf("skipped = %v, want 只有 SB006", skipped)
		}
	})

	t.Run("另一个字典类型的版本不算「已有」", func(t *testing.T) {
		versions := []*mechops.CodeDictVersion{
			qaR4Version(DictTypeEquPosition, "v1", DictEntriesJSON([]DictEntry{
				{Code: "SB006", Name: "别的字典里的同码"}}), time.Now()),
		}
		toAdd, skipped := PlanDictEntries(DictTypeEquName, []DictEntry{{Code: "SB006", Name: "摄像机"}}, versions)
		if len(toAdd) != 1 || len(skipped) != 0 {
			t.Errorf("toAdd=%d skipped=%d, want 1/0（dict_type 必须参与比较）", len(toAdd), len(skipped))
		}
	})

	t.Run("批内自重复 → 第二次进 skipped", func(t *testing.T) {
		toAdd, skipped := PlanDictEntries(DictTypeEquName, []DictEntry{
			{Code: "SB177", Name: "车道控制器"},
			{Code: "SB177", Name: "车道控制器"},
		}, nil)
		if len(toAdd) != 1 || len(skipped) != 1 {
			t.Fatalf("toAdd=%d skipped=%d, want 1/1（一版里两个同码在列表上像两个设备）",
				len(toAdd), len(skipped))
		}
	})

	t.Run("空码进 skipped 而不是 toAdd", func(t *testing.T) {
		toAdd, skipped := PlanDictEntries(DictTypeEquName, []DictEntry{
			{Code: "", Name: "空码"},
			{Code: "   ", Name: "只有空白"},
			{Code: "SB006", Name: "摄像机"},
		}, nil)
		if len(toAdd) != 1 || toAdd[0].Code != "SB006" {
			t.Errorf("toAdd = %v, want 只有 SB006", toAdd)
		}
		if len(skipped) != 2 {
			t.Errorf("skipped = %d, want 2（空码不能写进一版字典）", len(skipped))
		}
	})

	t.Run("两端空白被归一（写进 added_codes_json 的是最终形态）", func(t *testing.T) {
		toAdd, skipped := PlanDictEntries(DictTypeEquName, []DictEntry{
			{Code: "  SB006  ", Name: "  摄像机  "},
		}, nil)
		if len(toAdd) != 1 || skipped != nil {
			t.Fatalf("toAdd=%v skipped=%v", toAdd, skipped)
		}
		if toAdd[0].Code != "SB006" || toAdd[0].Name != "摄像机" {
			t.Errorf("归一后 = %+v, want {SB006 摄像机}", toAdd[0])
		}
	})

	t.Run("带空白的已有码同样被认出（归一在判重之前）", func(t *testing.T) {
		toAdd, skipped := PlanDictEntries(DictTypeEquName, []DictEntry{
			{Code: " SB002 ", Name: "车道控制器"},
		}, nil)
		if len(toAdd) != 0 || len(skipped) != 1 {
			t.Errorf("toAdd=%v skipped=%v, want 全 skipped", toAdd, skipped)
		}
	})

	t.Run("空输入 → 两边都空", func(t *testing.T) {
		toAdd, skipped := PlanDictEntries(DictTypeEquName, nil, nil)
		if len(toAdd) != 0 || len(skipped) != 0 {
			t.Errorf("toAdd=%d skipped=%d, want 0/0", len(toAdd), len(skipped))
		}
	})

	t.Run("equ_position 同样可用（12 条站点码）", func(t *testing.T) {
		entries := make([]DictEntry, 0, 12)
		for i := 1; i <= 12; i++ {
			entries = append(entries, DictEntry{Code: fmt.Sprintf("ACC-A-SITE-%03d", i), Name: fmt.Sprintf("站点 %d", i)})
		}
		toAdd, skipped := PlanDictEntries(DictTypeEquPosition, entries, nil)
		if len(toAdd) != 12 || len(skipped) != 0 {
			t.Errorf("toAdd=%d skipped=%d, want 12/0（equ_position 走同一份判重）", len(toAdd), len(skipped))
		}
		// 内置 equ_position 基线里的码（ST-T01）同样算已有。
		toAdd2, skipped2 := PlanDictEntries(DictTypeEquPosition, []DictEntry{
			{Code: "ST-T01", Name: "蜀山隧道"},
			{Code: "ACC-A-SITE-013", Name: "新站点"},
		}, nil)
		if len(toAdd2) != 1 || len(skipped2) != 1 {
			t.Errorf("toAdd=%d skipped=%d, want 1/1", len(toAdd2), len(skipped2))
		}
	})
}

// ---------------------------------------------------------------------------
// ⑧ 摘要渲染（stderr 上的那几行，纯文本可 diff）
// ---------------------------------------------------------------------------

func TestQAR4FormatCodeMetaSummary(t *testing.T) {
	plan := []CodeMetaPlanRow{
		{ID: 1, Dom: "dom:2", ResourceType: "camera", Name: "B3 摄像机01",
			NewNameCode: "SB006", NewPosCode: "ACC-A-SITE-CAB01", PosName: "47 验收站点",
			Rule: "camera" + CodeMetaRuleTypeFallbackSuffix},
		{ID: 2, Dom: "dom:2", ResourceType: "acc_1216_type", Name: "1216复验-无契约资源",
			Skip: true, Reason: CodeMetaReasonNoRule},
	}

	t.Run("缺省 mode 是 dry-run；汇总行键序稳定", func(t *testing.T) {
		out := FormatCodeMetaSummary(CodeMetaRunSummary{
			Total: 150, Planned: 133, SkippedMissing: 17,
			ByRule:    CountCodeMetaByRule(plan),
			ByEquCode: CountCodeMetaByEquCode(plan),
			Sample:    CodeMetaPlanRowsFor(plan, 20),
			OutPath:   "/tmp/meta.csv",
		})
		lines := strings.Split(out, "\n")
		if lines[0] != "backfill-code-meta: dry-run" {
			t.Errorf("首行 = %q, want %q", lines[0], "backfill-code-meta: dry-run")
		}
		wantSummary := "total=150 planned=133 applied=0 skippedExisting=0 skippedNoSite=0 skippedBadSite=0 skippedMissing=17"
		if !strings.Contains(out, wantSummary) {
			t.Errorf("汇总行缺失：\n%s\n（want 含 %q）", out, wantSummary)
		}
		if !strings.Contains(out, "by_rule:\n  camera.type_fallback 1") {
			t.Errorf("by_rule 段不对：\n%s", out)
		}
		if !strings.Contains(out, "by_equ_code:\n  SB006 1") {
			t.Errorf("by_equ_code 段不对：\n%s", out)
		}
		if !strings.Contains(out, "sample (first 1):\n  id=1 dom=dom:2 camera B3 摄像机01 -> SB006/ACC-A-SITE-CAB01 (camera.type_fallback)") {
			t.Errorf("sample 段不对：\n%s", out)
		}
		if !strings.Contains(out, "out: /tmp/meta.csv") {
			t.Errorf("缺 out 路径（操作者不知道该去 cp 哪个文件）：\n%s", out)
		}
		// dry-run 必须把"要新增的字典条目"打出来（字典条目撤不掉）。
		if !strings.Contains(out, "dict:") {
			t.Errorf("缺 dict 段：\n%s", out)
		}
	})

	t.Run("空段打 (none)，空版本号打 (none)", func(t *testing.T) {
		out := FormatCodeMetaSummary(CodeMetaRunSummary{
			Mode: "dry-run",
			Dict: []CodeMetaDictLine{
				{DictType: DictTypeEquName, FromVersion: "", ToVersion: "v1", Added: 11, Skipped: 0,
					Pending: CodeMetaNewEquNameEntries},
			},
		})
		if !strings.Contains(out, "by_rule:\n  (none)\n") {
			t.Errorf("空 by_rule 应打 (none)：\n%s", out)
		}
		if !strings.Contains(out, "by_equ_code:\n  (none)\n") {
			t.Errorf("空 by_equ_code 应打 (none)：\n%s", out)
		}
		if !strings.Contains(out, "sample (first 0):\n  (none)\n") {
			t.Errorf("空 sample 应打 (none)：\n%s", out)
		}
		if !strings.Contains(out, "  equ_name: (none) -> v1 (+11 new / 0 skipped)") {
			t.Errorf("dict 行不对（空版本号必须显式 (none)）：\n%s", out)
		}
		if strings.Contains(out, "out:") {
			t.Errorf("OutPath 为空时不该打 out 行：\n%s", out)
		}
	})

	t.Run("pending 封顶 20 条", func(t *testing.T) {
		many := make([]DictEntry, 0, 25)
		for i := 1; i <= 25; i++ {
			many = append(many, DictEntry{Code: fmt.Sprintf("SB%03d", i), Name: fmt.Sprintf("设备 %d", i)})
		}
		out := FormatCodeMetaSummary(CodeMetaRunSummary{
			Mode: "dry-run",
			Dict: []CodeMetaDictLine{{DictType: DictTypeEquName, ToVersion: "v2", Added: 25, Pending: many}},
		})
		if !strings.Contains(out, "pending (first 20):") {
			t.Errorf("pending 段标题不对：\n%s", out)
		}
		if strings.Contains(out, "SB025") {
			t.Errorf("pending 段没封顶（出现了第 25 条）：\n%s", out)
		}
		if !strings.Contains(out, "  equ_name SB020 设备 20") {
			t.Errorf("第 20 条应该还在：\n%s", out)
		}
	})

	t.Run("没有字典行时 pending 打 (none)", func(t *testing.T) {
		out := FormatCodeMetaSummary(CodeMetaRunSummary{Mode: "apply", Applied: 3})
		if !strings.Contains(out, "backfill-code-meta: apply") {
			t.Errorf("mode 没打出来：\n%s", out)
		}
		if !strings.Contains(out, "pending (first 20):\n  (none)\n") {
			t.Errorf("空 pending 应打 (none)：\n%s", out)
		}
		if !strings.Contains(out, "dict:\n  (none)\n") {
			t.Errorf("空 dict 应打 (none)：\n%s", out)
		}
	})
}

// ---------------------------------------------------------------------------
// 九、字典扩展结果的形状（纯数据结构，被 CLI 摘要直接映射）
// ---------------------------------------------------------------------------

func TestQAR4DictExtendResultShape(t *testing.T) {
	// 幂等出口：Created=false 时 Version 仍是"当前版本号"，Entries 为空。
	// 这条只是把 biz 侧的契约写下来（真库行为见 store/qa_r4_code_meta_test.go）。
	noop := DictExtendResult{Created: false, Version: "v1", Added: 0, Skipped: 11}
	if noop.Created || noop.Added != 0 || noop.Skipped != 11 {
		t.Errorf("幂等结果的形状不对：%+v", noop)
	}
	if codeMetaVersionOrNone("") != "(none)" || codeMetaVersionOrNone("  ") != "(none)" {
		t.Error("空版本号必须渲染成 (none)")
	}
	if codeMetaVersionOrNone("v2") != "v2" {
		t.Error("非空版本号不该被改")
	}
	// 摘要里 pending 段的条目名必须与字典条目同源（否则 CSV 与字典两处口径）。
	for _, e := range CodeMetaNewEquNameEntries {
		if got := SeededDictName(DictTypeEquName, e.Code); got != "" {
			t.Errorf("%s 在内置基础字典里已有名字 %q（待追加条目与基础字典撞码）", e.Code, got)
		}
	}
}
