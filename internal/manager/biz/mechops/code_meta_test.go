package mechops

// ---------------------------------------------------------------------------
// T-66c 的**纯逻辑**验证（不碰数据库：规则表 / 分类器 / 位置派生 / 计数关系 / 摘要）
//
// 这一组测的是"口径对不对"，而口径的权威来源是 `docs/18-T-66c存量补码业务口径`：
//
//	① 规则表自检（Key 唯一 / 归一化 / 码在字典里 / 类型有系统码 / **没有裸「车道」**）
//	② 分类器逐条（docs/18 §3.1 主表 + J4 不猜值 + ASCII 大小写不敏感）
//	③ 位置码派生四分支（no_site / empty_site_code / bad_site_code / 正常）
//	④ **计数关系**：150 行（47 的分布）→ planned=133 / skippedMissing=17 /
//	   skippedExisting=0 / skippedNoSite=0 / skippedBadSite=0
//	⑤ 半填行只补空列；两列齐全 → existing；字典条目计划（已有/批内重复）
//	⑥ 摘要字段齐全（同一份口径，dry-run 与 apply 只有 mode 不同）
// ---------------------------------------------------------------------------

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// codeMetaDictNameOf 在"本轮新增条目 ∪ 基础字典"里找码名（"" = 找不到）。
func codeMetaDictNameOf(dictType, code string) string {
	for _, e := range CodeMetaNewEquNameEntries {
		if dictType == DictTypeEquName && e.Code == code {
			return e.Name
		}
	}
	return SeededDictName(dictType, code)
}

// ① 规则表自检。
func TestCodeMetaRulesSelfCheck(t *testing.T) {
	if len(CodeMetaRules) == 0 {
		t.Fatal("规则表为空（T-66c 一条都判不出来）")
	}
	keys := map[string]struct{}{}
	fallbackTypes := map[string]string{}
	keywordTypes := map[string]bool{}
	for _, rl := range CodeMetaRules {
		if strings.TrimSpace(rl.Key) == "" {
			t.Errorf("规则缺 Key：%+v", rl)
			continue
		}
		if _, dup := keys[rl.Key]; dup {
			t.Errorf("规则 Key 重复：%q（by_rule 会把两条规则混在一起）", rl.Key)
		}
		keys[rl.Key] = struct{}{}
		if len(rl.ResourceTypes) == 0 {
			t.Errorf("规则 %s 没写 ResourceTypes（会匹配不到任何行）", rl.Key)
		}
		for _, rt := range rl.ResourceTypes {
			if rt != normalizeCodeMetaToken(rt) {
				t.Errorf("规则 %s 的 resource_type %q 未归一（必须小写无空白）", rl.Key, rt)
			}
			if SystemCodeOfResourceType(rt) == "" {
				t.Errorf("规则 %s 的类型 %q 没有系统码（补出来的两码拼不成主码）", rl.Key, rt)
			}
		}
		for _, kw := range rl.NameKeywords {
			if kw == "" || kw != normalizeCodeMetaToken(kw) {
				t.Errorf("规则 %s 的关键字 %q 未归一（必须小写无空白）", rl.Key, kw)
			}
			if kw == "车道" {
				t.Errorf("规则 %s 用了裸「车道」当关键字：会把 `验收车道1-barrier_gate` 误判成车道控制器", rl.Key)
			}
		}
		// 码必须能被字典认出来：否则补出来的两码在提交/审批路径上被判
		// code_dict_missing（"字典不认的码"）。
		if !ValidDictCode(DictTypeEquName, rl.EquNameCode) {
			t.Errorf("规则 %s 的 equ_name_code %q 不符合 SB+3 位形状", rl.Key, rl.EquNameCode)
		}
		dictName := codeMetaDictNameOf(DictTypeEquName, rl.EquNameCode)
		if dictName == "" {
			t.Errorf("规则 %s 的码 %q 既不在 CodeMetaNewEquNameEntries 也不在 SeededDict 里（补出来是字典外的码）",
				rl.Key, rl.EquNameCode)
		} else if dictName != rl.EquName {
			t.Errorf("规则 %s 的码名 %q 与字典条目名 %q 不一致（两处口径会漂开）",
				rl.Key, rl.EquName, dictName)
		}
		if len(rl.NameKeywords) == 0 {
			if !strings.HasSuffix(rl.Key, CodeMetaRuleTypeFallbackSuffix) {
				t.Errorf("兜底规则 %s 的 Key 应以 %q 收尾", rl.Key, CodeMetaRuleTypeFallbackSuffix)
			}
			for _, rt := range rl.ResourceTypes {
				if prev, dup := fallbackTypes[rt]; dup {
					t.Errorf("类型 %q 有两个兜底规则：%s / %s", rt, prev, rl.Key)
				}
				fallbackTypes[rt] = rl.Key
			}
			continue
		}
		if strings.HasSuffix(rl.Key, CodeMetaRuleTypeFallbackSuffix) {
			t.Errorf("关键字规则 %s 不该带 %q 后缀", rl.Key, CodeMetaRuleTypeFallbackSuffix)
		}
		for _, rt := range rl.ResourceTypes {
			keywordTypes[rt] = true
		}
	}
	// 「同一类型既有兜底行又有关键字行」会让 ClassifyCodeMeta 的两趟顺序影响结果
	// （关键字永远赢）。当前口径里相机 / 网络 / 业务系统是"类型即设备"，隧道 /
	// 车道 / 门架是"看名称" —— 两者不重叠，所以这条断言钉住的是那个前提。
	for rt := range keywordTypes {
		if key, dup := fallbackTypes[rt]; dup {
			t.Errorf("类型 %q 同时有关键字规则与兜底规则 %s（口径二义）", rt, key)
		}
	}
}

// ① 附加：11 条新增字典条目（docs/18 §4.1）逐条合规。
func TestCodeMetaNewEquNameEntries(t *testing.T) {
	if got := len(CodeMetaNewEquNameEntries); got != 11 {
		t.Fatalf("equ_name 新增条目 = %d 条, want 11（docs/18 §4.1）", got)
	}
	seen := map[string]struct{}{}
	for _, e := range CodeMetaNewEquNameEntries {
		if !ValidDictCode(DictTypeEquName, e.Code) {
			t.Errorf("条码 %q 形状不合法", e.Code)
		}
		if strings.TrimSpace(e.Name) == "" {
			t.Errorf("条目 %s 缺码名", e.Code)
		}
		if _, dup := seen[e.Code]; dup {
			t.Errorf("条目码 %q 在清单里出现两次", e.Code)
		}
		seen[e.Code] = struct{}{}
		// 8 条内置基线（SB001/SB002/SB010/SB020/SB031/SB040/SB050/SB060）不得复用：
		// docs/18 §2 已裁定它们与表 A.1 逐条冲突，只作历史。
		if SeededDictName(DictTypeEquName, e.Code) != "" {
			t.Errorf("条目码 %q 撞了内置 equ_name 基线（那 8 条与表 A.1 冲突，不得用于补码）", e.Code)
		}
	}
	// 规则表用到的码必须都在清单里（反向也成立：清单是"字典要落什么"的唯一来源）。
	for _, rl := range CodeMetaRules {
		if _, ok := seen[rl.EquNameCode]; !ok {
			t.Errorf("规则 %s 用的码 %q 不在 CodeMetaNewEquNameEntries 里", rl.Key, rl.EquNameCode)
		}
	}
	// 4 条扩展建议稿（SB177~SB180）必须在清单里，且编号接在表 A.1 末条 SB176 之后。
	for _, code := range []string{"SB177", "SB178", "SB179", "SB180"} {
		if _, ok := seen[code]; !ok {
			t.Errorf("扩展建议稿 %s 不在清单里", code)
		}
	}
}

// ② 分类器逐条。
func TestClassifyCodeMeta(t *testing.T) {
	cases := []struct {
		name         string
		rt           string
		resName      string
		wantCode     string
		wantRule     string
		wantOK       bool
		wantReason   string
		wantRulePart bool
	}{
		// J1 类型即设备：名称不参与判定（docs/18 §3.1 camera 那一行）。
		{"camera 名称泛化也判 SB006", "camera", "验收批量设备001", "SB006", "camera.type_fallback", true, "", true},
		{"camera 名字里带别类关键字也判 SB006", "camera", "射流风机旁的摄像机", "SB006", "camera.type_fallback", true, "", true},
		{"network_device 判 SB115", "network_device", "验收-SW-01", "SB115", "network_device.type_fallback", true, "", true},
		{"business_app 判 SB178", "business_app", "ACC-B2-APP-HTTP-301", "SB178", "business_app.type_fallback", true, "", true},

		// tunnel_device：风机 → PLC → COVI → DTU。
		{"隧道射流风机", "tunnel_device", "射流风机1#", "SB158", "tunnel_device.name_fan", true, "", true},
		{"隧道风机（宽关键字）", "tunnel_device", "轴流风机02", "SB158", "tunnel_device.name_fan", true, "", true},
		{"隧道 PLC", "tunnel_device", "隧道PLC-01", "SB039", "tunnel_device.name_plc", true, "", true},
		{"隧道 交通区域控制", "tunnel_device", "交通区域控制单元01", "SB039", "tunnel_device.name_plc", true, "", true},
		{"隧道 COVI", "tunnel_device", "COVI 检测器01", "SB179", "tunnel_device.name_covi", true, "", true},
		{"隧道 CO/VI", "tunnel_device", "co/vi-02", "SB179", "tunnel_device.name_covi", true, "", true},
		{"隧道 DTU", "tunnel_device", "隧道DTU-01", "SB180", "tunnel_device.name_dtu", true, "", true},
		// J4：不猜值。
		{"隧道检修设备 不补", "tunnel_device", "检修设备01", "", "", false, CodeMetaReasonNoRule, false},
		{"隧道泛化名称 不补", "tunnel_device", "B3 隧道设备02", "", "", false, CodeMetaReasonNoRule, false},

		// lane_device：**裸「车道」不是关键字**。
		{"车道 barrier_gate 不是车道控制器", "lane_device", "验收车道1-barrier_gate", "SB096", "lane_device.name_barrier_gate", true, "", true},
		{"车道控制器", "lane_device", "验收车道控制器", "SB177", "lane_device.name_lane_controller", true, "", true},
		{"车道控制（泛化后缀）", "lane_device", "A2 车道控制07", "SB177", "lane_device.name_lane_controller", true, "", true},
		{"栏杆机", "lane_device", "验收栏杆机", "SB096", "lane_device.name_barrier_gate", true, "", true},
		{"ETC 天线（空格）", "lane_device", "ETC 天线-03", "SB074", "lane_device.name_etc_antenna", true, "", true},
		{"ETC天线（无空格）", "lane_device", "ETC天线-04", "SB074", "lane_device.name_etc_antenna", true, "", true},
		{"etc_antenna（小写）", "lane_device", "验收车道5-etc_antenna", "SB074", "lane_device.name_etc_antenna", true, "", true},
		{"车道泛化 不补", "lane_device", "验收B-车道设备01", "", "", false, CodeMetaReasonNoRule, false},

		// gantry_device：RSU → GCTL。
		{"门架 RSU", "gantry_device", "门架RSU-01", "SB074", "gantry_device.name_rsu", true, "", true},
		{"门架 RSU 小写", "gantry_device", "gantry-rsu-02", "SB074", "gantry_device.name_rsu", true, "", true},
		{"门架 GCTL", "gantry_device", "GCTL-01", "SB075", "gantry_device.name_gctl", true, "", true},
		{"门架控制", "gantry_device", "门架控制单元01", "SB075", "gantry_device.name_gctl", true, "", true},

		// 表外 / 非标类型一律不补（docs/18 §5.2）。
		{"acc_1216_type 不补", "acc_1216_type", "自定义类型资源", "", "", false, CodeMetaReasonNoRule, false},
		{"acc_a2_type_01 不补", "acc_a2_type_01", "A2 自定义设备01", "", "", false, CodeMetaReasonNoRule, false},
		{"acc_a2_type_02 不补", "acc_a2_type_02", "A2 自定义设备02", "", "", false, CodeMetaReasonNoRule, false},
		{"acc_c_type_01 不补", "acc_c_type_01", "验收C-新类型设备01", "", "", false, CodeMetaReasonNoRule, false},
		{"service_area_device 不补", "service_area_device", "服务区摄像机", "", "", false, CodeMetaReasonNoRule, false},
		{"等价于空类型", "   ", "摄像机", "", "", false, CodeMetaReasonNoRule, false},
		{"脏数据 resource_type=SB010 不补", "SB010", "某设备", "", "", false, CodeMetaReasonNoRule, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ClassifyCodeMeta(c.rt, c.resName)
			if got.OK != c.wantOK {
				t.Fatalf("OK = %v, want %v（%+v）", got.OK, c.wantOK, got)
			}
			if got.EquNameCode != c.wantCode {
				t.Errorf("EquNameCode = %q, want %q", got.EquNameCode, c.wantCode)
			}
			if c.wantRulePart && got.Rule != c.wantRule {
				t.Errorf("Rule = %q, want %q", got.Rule, c.wantRule)
			}
			if !c.wantOK {
				if got.Rule != "" {
					t.Errorf("未命中时 Rule = %q, want 空", got.Rule)
				}
				if got.Reason != c.wantReason {
					t.Errorf("Reason = %q, want %q", got.Reason, c.wantReason)
				}
			} else if got.Reason != "" {
				t.Errorf("命中时 Reason = %q, want 空", got.Reason)
			}
		})
	}
}

// ② 附加：类型的归一化（" Camera " → camera）与 ASCII 大小写不敏感。
func TestClassifyCodeMetaNormalization(t *testing.T) {
	if got := ClassifyCodeMeta(" Camera ", "随便什么名字"); !got.OK || got.EquNameCode != "SB006" {
		t.Errorf("` Camera ` ⇒ %+v, want SB006", got)
	}
	if got := ClassifyCodeMeta("TUNNEL_DEVICE", "plc-1"); !got.OK || got.EquNameCode != "SB039" {
		t.Errorf("大写类型 + 小写关键字 ⇒ %+v, want SB039", got)
	}
	if got := ClassifyCodeMeta("LANE_DEVICE", "ETC 天线-1"); !got.OK || got.EquNameCode != "SB074" {
		t.Errorf("大写类型 + 大写 ASCII 关键字 ⇒ %+v, want SB074", got)
	}
}

// ③ 位置码派生：三分支（CodeMetaPosition）+ 第四分支 no_site（CodeMetaPositionOf）。
func TestCodeMetaPosition(t *testing.T) {
	t.Run("正常：位置码=站点码、位置名=站点中文名", func(t *testing.T) {
		code, name, reason := CodeMetaPosition("ACC-A-SITE-MOC", "验收管理中心A")
		if reason != "" {
			t.Fatalf("reason = %q, want 空", reason)
		}
		if code != "ACC-A-SITE-MOC" || name != "验收管理中心A" {
			t.Errorf("got (%q,%q), want (ACC-A-SITE-MOC, 验收管理中心A)", code, name)
		}
	})
	t.Run("正常：16 字符站点码合规（ACC-A-SITE-CAB01）", func(t *testing.T) {
		code, _, reason := CodeMetaPosition("ACC-A-SITE-CAB01", "验收隧道机柜")
		if reason != "" || code != "ACC-A-SITE-CAB01" {
			t.Errorf("16 字符站点码被判 (%q,%q)，want 通过（equ_position 上限 %d）",
				code, reason, EquPositionMaxLen)
		}
	})
	t.Run("位置码统一大写", func(t *testing.T) {
		code, _, reason := CodeMetaPosition("acc-b-sec1", "验收B-路段")
		if reason != "" || code != "ACC-B-SEC1" {
			t.Errorf("got (%q,%q), want (ACC-B-SEC1, 空)", code, reason)
		}
	})
	t.Run("位置名为空回落位置码", func(t *testing.T) {
		code, name, reason := CodeMetaPosition("ACC-C-SITE-01", "  ")
		if reason != "" || name != code {
			t.Errorf("got (%q,%q,%q), want 位置名回落成位置码", code, name, reason)
		}
	})
	t.Run("empty_site_code", func(t *testing.T) {
		code, name, reason := CodeMetaPosition("   ", "验收隧道TN01")
		if reason != CodeMetaReasonEmptySiteCode || code != "" || name != "" {
			t.Errorf("got (%q,%q,%q), want (\u0022\u0022,\u0022\u0022,%q)", code, name, reason, CodeMetaReasonEmptySiteCode)
		}
	})
	t.Run("bad_site_code：17 字符超上限", func(t *testing.T) {
		bad := "ACC-A-SITE-CAB01X"
		if len(bad) != EquPositionMaxLen+1 {
			t.Fatalf("夹具长度 %d, want %d", len(bad), EquPositionMaxLen+1)
		}
		code, name, reason := CodeMetaPosition(bad, "超长站点")
		if reason != CodeMetaReasonBadSiteCode || code != "" || name != "" {
			t.Errorf("got (%q,%q,%q), want (%q)", code, name, reason, CodeMetaReasonBadSiteCode)
		}
	})
	t.Run("bad_site_code：非法字符（空格）", func(t *testing.T) {
		if _, _, reason := CodeMetaPosition("SEC 1", "带空格的站点码"); reason != CodeMetaReasonBadSiteCode {
			t.Errorf("reason = %q, want %q", reason, CodeMetaReasonBadSiteCode)
		}
	})
}

// ③ 附加：第四个分支（no_site）。
func TestCodeMetaPositionOf(t *testing.T) {
	if code, name, reason := CodeMetaPositionOf(false, "ACC-A-SITE-MOC", "验收管理中心A"); reason != CodeMetaReasonNoSite ||
		code != "" || name != "" {
		t.Errorf("站点行不存在 ⇒ (%q,%q,%q), want (%q)", code, name, reason, CodeMetaReasonNoSite)
	}
	if code, _, reason := CodeMetaPositionOf(true, "ACC-A-SITE-MOC", "验收管理中心A"); reason != "" || code != "ACC-A-SITE-MOC" {
		t.Errorf("站点行存在 ⇒ (%q,%q), want 通过", code, reason)
	}
	// 站点行存在但 site_code 空 → 是 empty_site_code 而不是 no_site（两类要分流处理）。
	if _, _, reason := CodeMetaPositionOf(true, "", "空码站点"); reason != CodeMetaReasonEmptySiteCode {
		t.Errorf("reason = %q, want %q（站点在、码为空）", reason, CodeMetaReasonEmptySiteCode)
	}
}

// codeMeta47Rows 复刻 47 的 150 行分布（docs/18 §3.1 主表 + 注 1 的实测拆分）。
//
// 数字必须自己就对：camera 70 / tunnel 17（10 命中 + 7 不补）/ lane 35（34 命中
// + 1 不补）/ gantry 3 / network 1 / business_app 15 / acc_* 9 = 150。
func codeMeta47Rows() []CodeMetaRow {
	rows := make([]CodeMetaRow, 0, 150)
	nextID := uint64(1)
	add := func(rt, name string, siteID uint64, siteCode string) {
		rows = append(rows, CodeMetaRow{
			ID: nextID, Dom: "dom:1", ResourceType: rt, Name: name,
			SiteID: siteID, SiteCode: siteCode,
		})
		nextID++
	}
	// camera 70（名称五花八门，J1 一律 SB006）
	for i := 0; i < 70; i++ {
		add("camera", fmt.Sprintf("验收批量设备%03d", i+1), 1, "ACC-A-SITE-TN01")
	}
	// tunnel_device 17 = 风机 7 + PLC 1 + COVI 1 + DTU 1 + 检修 2 + 泛化 5
	for i := 0; i < 7; i++ {
		add("tunnel_device", fmt.Sprintf("射流风机%d#", i+1), 2, "ACC-A-SITE-TN01")
	}
	add("tunnel_device", "隧道PLC-01", 2, "ACC-A-SITE-TN01")
	add("tunnel_device", "COVI 检测器01", 2, "ACC-A-SITE-TN01")
	add("tunnel_device", "隧道DTU-01", 2, "ACC-A-SITE-TN01")
	for i := 0; i < 2; i++ {
		add("tunnel_device", fmt.Sprintf("检修设备%02d", i+1), 2, "ACC-A-SITE-TN01")
	}
	for i := 0; i < 5; i++ {
		add("tunnel_device", fmt.Sprintf("B3 隧道设备%02d", i+1), 2, "ACC-A-SITE-TN01")
	}
	// lane_device 35 = 车道控制 17 + 栏杆机 9 + etc 8 + 泛化 1
	for i := 0; i < 8; i++ {
		add("lane_device", fmt.Sprintf("验收车道%d-lane_controller", i+1), 3, "ACC-A-SITE-LN01")
	}
	add("lane_device", "验收车道控制器", 3, "ACC-A-SITE-LN01")
	for i := 0; i < 8; i++ {
		add("lane_device", fmt.Sprintf("A2 车道控制%02d", i+1), 3, "ACC-A-SITE-LN01")
	}
	for i := 0; i < 8; i++ {
		add("lane_device", fmt.Sprintf("验收车道%d-barrier_gate", i+1), 3, "ACC-A-SITE-LN01")
	}
	add("lane_device", "验收栏杆机", 3, "ACC-A-SITE-LN01")
	for i := 0; i < 8; i++ {
		add("lane_device", fmt.Sprintf("验收车道%d-etc_antenna", i+1), 3, "ACC-A-SITE-LN01")
	}
	add("lane_device", "验收B-车道设备01", 3, "ACC-A-SITE-LN01")
	// gantry_device 3 = RSU 2 + GCTL 1
	add("gantry_device", "门架RSU-01", 4, "ACC-B-SEC1")
	add("gantry_device", "门架RSU-02", 4, "ACC-B-SEC1")
	add("gantry_device", "GCTL-01", 4, "ACC-B-SEC1")
	// network_device 1
	add("network_device", "验收-SW-01", 5, "ACC-A-SITE-MOC")
	// business_app 15
	for i := 0; i < 15; i++ {
		add("business_app", fmt.Sprintf("ACC-B2-APP-HTTP-%03d", 301+i), 6, "ACC-D-CROSS-B1")
	}
	// acc_* 9（非标自建类型，不补）
	for i := 0; i < 4; i++ {
		add("acc_a2_type_01", fmt.Sprintf("A2 自定义设备%02d", i+1), 7, "ACC-1216-TUN")
	}
	for i := 0; i < 3; i++ {
		add("acc_1216_type", fmt.Sprintf("自定义类型资源-%d", i+1), 7, "ACC-1216-TUN")
	}
	add("acc_a2_type_02", "A2 自定义设备02", 7, "ACC-1216-TUN")
	add("acc_c_type_01", "验收C-新类型设备01", 8, "ACC-C-SITE-01")
	return rows
}

// codeMetaSites 是上面那 8 个站点（id → name_zh）。
func codeMetaSites() map[uint64]string {
	return map[uint64]string{
		1: "验收隧道TN01", 2: "验收隧道TN01", 3: "验收3号车道", 4: "验收B-路段",
		5: "验收管理中心A", 6: "验收中心B 测试站", 7: "1216复验-隧道站", 8: "验收C-隧道01",
	}
}

// ④ 计数关系：47 的 150 行 → 133 / 0 / 0 / 0 / 17（docs/18 §6.1 方案 A）。
func TestPlanCodeMetaCountsMatchDocs18(t *testing.T) {
	rows := codeMeta47Rows()
	if len(rows) != 150 {
		t.Fatalf("夹具 = %d 行, want 150", len(rows))
	}
	plan, counts := PlanCodeMeta(rows, codeMetaSites())
	if len(plan) != 150 {
		t.Fatalf("计划 = %d 行, want 150（每行恰好一条记录）", len(plan))
	}
	if counts.Total != 150 || counts.Planned != 133 {
		t.Errorf("Total=%d Planned=%d, want 150/133", counts.Total, counts.Planned)
	}
	if counts.SkippedExisting != 0 {
		t.Errorf("SkippedExisting = %d, want 0（47 的两码 0 行有值）", counts.SkippedExisting)
	}
	if counts.SkippedNoSite != 0 || counts.SkippedBadSite != 0 {
		t.Errorf("SkippedNoSite=%d SkippedBadSite=%d, want 0/0（150 行 site_id 全非空且 join 成功）",
			counts.SkippedNoSite, counts.SkippedBadSite)
	}
	if counts.SkippedMissing != 17 {
		t.Errorf("SkippedMissing = %d, want 17（隧道 7 + 车道 1 + acc 9）", counts.SkippedMissing)
	}
	// 不变式：每行落且只落一个桶。
	sum := counts.Planned + counts.SkippedExisting + counts.SkippedNoSite +
		counts.SkippedBadSite + counts.SkippedMissing
	if sum != counts.Total {
		t.Errorf("桶之和 %d != Total %d（有行没被计数或重复计数）", sum, counts.Total)
	}
	// 逐类型对账（docs/18 注 1 的拆分）。
	wantByType := map[string]int{
		"camera": 70, "tunnel_device": 10, "lane_device": 34, "gantry_device": 3,
		"network_device": 1, "business_app": 15,
	}
	gotByType := map[string]int{}
	for _, p := range plan {
		if p.Skip {
			continue
		}
		gotByType[p.ResourceType]++
	}
	for rt, want := range wantByType {
		if gotByType[rt] != want {
			t.Errorf("按类型补码：%s = %d, want %d", rt, gotByType[rt], want)
		}
	}
	for rt, got := range gotByType {
		if _, ok := wantByType[rt]; !ok {
			t.Errorf("意外的补码类型 %s（%d 行）", rt, got)
		}
	}
	// by_rule / by_equ_code 的合计必须等于 planned。
	byRule := CountCodeMetaByRule(plan)
	byCode := CountCodeMetaByEquCode(plan)
	sumRule, sumCode := 0, 0
	for _, c := range byRule {
		sumRule += c.Count
	}
	for _, c := range byCode {
		sumCode += c.Count
	}
	if sumRule != 133 || sumCode != 133 {
		t.Errorf("by_rule 合计 %d / by_equ_code 合计 %d, want 133/133", sumRule, sumCode)
	}
	// by_equ_code 的明细（docs/18 §6.2 的六档）。
	wantCode := map[string]int{
		"SB006": 70, "SB177": 17, "SB096": 9, "SB074": 10, "SB075": 1,
		"SB115": 1, "SB158": 7, "SB039": 1, "SB179": 1, "SB180": 1, "SB178": 15,
	}
	for _, c := range byCode {
		if wantCode[c.Key] != c.Count {
			t.Errorf("by_equ_code %s = %d, want %d", c.Key, c.Count, wantCode[c.Key])
		}
		delete(wantCode, c.Key)
	}
	if len(wantCode) != 0 {
		t.Errorf("by_equ_code 少了这些码：%v", wantCode)
	}
	// by_equ_code 的 key 必须升序（摘要要能 diff）。
	for i := 1; i < len(byCode); i++ {
		if byCode[i-1].Key > byCode[i].Key {
			t.Errorf("by_equ_code 未按 key 升序：%v", byCode)
			break
		}
	}
	// 不补码的行原因都是 no_rule。
	for _, p := range plan {
		if p.Skip && p.Reason != CodeMetaReasonNoRule {
			t.Errorf("id=%d 跳过原因 %q, want %q", p.ID, p.Reason, CodeMetaReasonNoRule)
		}
	}
}

// ⑤ existing / 半填 / no_site / bad_site 四类在 PlanCodeMeta 里的落桶。
func TestPlanCodeMetaExistingHalfFilledAndSiteBranches(t *testing.T) {
	sites := map[uint64]string{1: "验收隧道TN01", 2: "", 3: ""}
	rows := []CodeMetaRow{
		// ① 两列齐全 → existing（一个字节都不改）
		{ID: 1, ResourceType: "camera", Name: "摄像机1", SiteID: 1, SiteCode: "ACC-A-SITE-TN01",
			EquipNameCode: "SB006", EquipPositionCode: "ACC-A-SITE-TN01"},
		// ② 半填（只有名称码）→ 补位置码，名称码保持
		{ID: 2, ResourceType: "camera", Name: "摄像机2", SiteID: 1, SiteCode: "ACC-A-SITE-TN01",
			EquipNameCode: "SB006"},
		// ③ 半填（只有位置码）→ 补名称码
		{ID: 3, ResourceType: "camera", Name: "摄像机3", SiteID: 1, SiteCode: "ACC-A-SITE-TN01",
			EquipPositionCode: "ACC-A-SITE-TN01"},
		// ④ site_id = 0 → no_site
		{ID: 4, ResourceType: "camera", Name: "摄像机4", SiteID: 0, SiteCode: "ACC-A-SITE-TN01"},
		// ⑤ site_id 不在 map 里（站点行不存在/已软删）→ no_site
		{ID: 5, ResourceType: "camera", Name: "摄像机5", SiteID: 99, SiteCode: "ACC-A-SITE-TN01"},
		// ⑥ site_code 空 → empty_site_code（归 skippedNoSite）
		{ID: 6, ResourceType: "camera", Name: "摄像机6", SiteID: 2, SiteCode: ""},
		// ⑦ site_code 超 16 字符 → bad_site_code
		{ID: 7, ResourceType: "camera", Name: "摄像机7", SiteID: 1, SiteCode: "ACC-A-SITE-CAB01X"},
		// ⑧ 站点名空 → 位置名回落位置码
		{ID: 8, ResourceType: "camera", Name: "摄像机8", SiteID: 2, SiteCode: "ACC-A-SITE-ST01"},
		// ⑨ 判不到规则 + 站点也没有 → 落 skippedMissing（②在③之前的判定顺序）
		{ID: 9, ResourceType: "acc_a2_type_01", Name: "A2 自定义设备", SiteID: 0},
	}
	plan, counts := PlanCodeMeta(rows, sites)
	byID := map[uint64]CodeMetaPlanRow{}
	for _, p := range plan {
		byID[p.ID] = p
	}
	if counts.Total != 9 {
		t.Fatalf("Total = %d, want 9", counts.Total)
	}
	if counts.SkippedExisting != 1 || counts.SkippedNoSite != 3 || counts.SkippedBadSite != 1 ||
		counts.SkippedMissing != 1 || counts.Planned != 3 {
		t.Errorf("counts = %+v, want planned=3 existing=1 noSite=3 badSite=1 missing=1", counts)
	}
	if p := byID[1]; !p.Skip || p.Reason != CodeMetaReasonExisting {
		t.Errorf("id=1（两列齐全）⇒ skip=%v reason=%q, want existing", p.Skip, p.Reason)
	}
	if p := byID[2]; p.Skip || p.NewNameCode != "SB006" || p.NewPosCode != "ACC-A-SITE-TN01" {
		t.Errorf("id=2（半填名称码）⇒ %+v, want 只补位置码、名称码保持 SB006", p)
	}
	if p := byID[3]; p.Skip || p.NewNameCode != "SB006" || p.NewPosCode != "ACC-A-SITE-TN01" {
		t.Errorf("id=3（半填位置码）⇒ %+v, want 只补名称码", p)
	}
	if p := byID[4]; !p.Skip || p.Reason != CodeMetaReasonNoSite {
		t.Errorf("id=4（site_id=0）⇒ skip=%v reason=%q, want no_site", p.Skip, p.Reason)
	}
	if p := byID[5]; !p.Skip || p.Reason != CodeMetaReasonNoSite {
		t.Errorf("id=5（站点行不存在）⇒ skip=%v reason=%q, want no_site", p.Skip, p.Reason)
	}
	if p := byID[6]; !p.Skip || p.Reason != CodeMetaReasonEmptySiteCode {
		t.Errorf("id=6（site_code 空）⇒ skip=%v reason=%q, want empty_site_code", p.Skip, p.Reason)
	}
	if p := byID[7]; !p.Skip || p.Reason != CodeMetaReasonBadSiteCode {
		t.Errorf("id=7（site_code 超长）⇒ skip=%v reason=%q, want bad_site_code", p.Skip, p.Reason)
	}
	if p := byID[8]; p.Skip || p.PosName != "ACC-A-SITE-ST01" {
		t.Errorf("id=8（站点名空）⇒ pos=%q skip=%v, want 位置名回落成位置码", p.PosName, p.Skip)
	}
	if p := byID[9]; !p.Skip || p.Reason != CodeMetaReasonNoRule {
		t.Errorf("id=9（判不到规则）⇒ skip=%v reason=%q, want no_rule（规则先于位置判定）", p.Skip, p.Reason)
	}
	// 跳过的行不该带 new 值（CSV 里不能给一个"看起来会写"的码）。
	for _, p := range plan {
		if p.Skip && (p.NewNameCode != "" || p.NewPosCode != "") && p.Reason != CodeMetaReasonExisting {
			t.Errorf("id=%d 跳过（%s）却带 new 值 %q/%q", p.ID, p.Reason, p.NewNameCode, p.NewPosCode)
		}
	}
}

// ⑤ 附加（QA-R4 N-2）：位置名只在"位置码也是我们补的"时才派生。
//
// 半填行（`equip_position_code` 非空、`equip_position` 空）如果照旧按 site_id
// 派生名字，落库就成了「位置码是别人填的 A、位置名是我们按站点派生的 B」——
// 一行看起来位置齐全、实际两列讲的不是同一个位置。
func TestPlanCodeMetaDoesNotDerivePositionNameOverExistingCode(t *testing.T) {
	sites := map[uint64]string{1: "验收隧道TN01"}
	rows := []CodeMetaRow{
		// 半填：只有位置码（名字空）→ 只补名称码，**不写名字**
		{ID: 1, ResourceType: "camera", Name: "摄像机1", SiteID: 1, SiteCode: "ACC-A-SITE-TN01",
			EquipPositionCode: "ACC-OLD-SITE"},
		// 两列全空 → 位置码 + 名字都写
		{ID: 2, ResourceType: "camera", Name: "摄像机2", SiteID: 1, SiteCode: "ACC-A-SITE-TN01"},
		// 半填：只有名称码（位置码空）→ 位置码与名字都写（位置码是我们补的）
		{ID: 3, ResourceType: "camera", Name: "摄像机3", SiteID: 1, SiteCode: "ACC-A-SITE-TN01",
			EquipNameCode: "SB006"},
	}
	plan, _ := PlanCodeMeta(rows, sites)
	byID := map[uint64]CodeMetaPlanRow{}
	for _, p := range plan {
		byID[p.ID] = p
	}
	p1 := byID[1]
	if p1.Skip {
		t.Fatalf("id=1 被跳过了（半填行应当只补空列）：%+v", p1)
	}
	if p1.NewNameCode != "SB006" {
		t.Errorf("id=1 NewNameCode = %q, want SB006（空的那列要补上）", p1.NewNameCode)
	}
	if p1.NewPosCode != "ACC-OLD-SITE" {
		t.Errorf("id=1 NewPosCode = %q, want 保持 ACC-OLD-SITE（已有的列不许覆盖）", p1.NewPosCode)
	}
	if p1.PosName != "" {
		t.Errorf("id=1 PosName = %q, want 空（位置码不是我们补的，派生名会与它错配）", p1.PosName)
	}
	for _, id := range []uint64{2, 3} {
		p := byID[id]
		if p.Skip || p.PosName != "验收隧道TN01" {
			t.Errorf("id=%d（位置码由本次补）⇒ PosName=%q skip=%v, want 正常派生", id, p.PosName, p.Skip)
		}
	}
}

// ⑤ 附加：CodeMetaPlanRowsFor 只取非跳过行。
func TestCodeMetaPlanRowsFor(t *testing.T) {
	plan, _ := PlanCodeMeta(codeMeta47Rows(), codeMetaSites())
	got := CodeMetaPlanRowsFor(plan, 5)
	if len(got) != 5 {
		t.Fatalf("len = %d, want 5", len(got))
	}
	for _, p := range got {
		if p.Skip {
			t.Errorf("样例里出现了跳过行 id=%d", p.ID)
		}
	}
	if all := CodeMetaPlanRowsFor(plan, 0); len(all) != 133 {
		t.Errorf("limit=0 ⇒ %d 行, want 133（全部非跳过行）", len(all))
	}
}

// ⑤ 字典条目计划：已有跳过 / 批内重复跳过 / 顺序保持。
func TestPlanDictEntries(t *testing.T) {
	versions := []*mechops.CodeDictVersion{{
		DictType:       DictTypeEquName,
		Version:        "v2",
		AddedCodesJSON: DictEntriesJSON([]DictEntry{{Code: "SB006", Name: "摄像机"}}),
	}}
	entries := []DictEntry{
		{Code: "SB006", Name: "摄像机"},        // 已在 v2 → skipped
		{Code: "SB002", Name: "车道控制器"},      // 在内置基线 → skipped
		{Code: "SB158", Name: "风机"},         // 新 → toAdd
		{Code: "SB158", Name: "风机（重复）"},     // 批内重复 → skipped
		{Code: " SB039 ", Name: " PLC 交通区"}, // 前后空白：trim 后算新码
		{Code: "   ", Name: "空码"},           // 非法空码 → skipped
	}
	toAdd, skipped := PlanDictEntries(DictTypeEquName, entries, versions)
	if len(toAdd) != 2 {
		t.Fatalf("toAdd = %d 条（%v）, want 2", len(toAdd), toAdd)
	}
	if toAdd[0].Code != "SB158" || toAdd[1].Code != "SB039" {
		t.Errorf("toAdd 顺序/取值 = %v, want [SB158 SB039]（保持入参顺序）", toAdd)
	}
	if len(skipped) != 4 {
		t.Errorf("skipped = %d 条, want 4（已有/基线/批内重复/空码）", len(skipped))
	}
	// 未生效版本也算"已有"（DictCodeExists 不看 effective_at）。
	future := []*mechops.CodeDictVersion{{
		DictType:       DictTypeEquName,
		Version:        "v3",
		AddedCodesJSON: DictEntriesJSON([]DictEntry{{Code: "SB180", Name: "DTU"}}),
	}}
	if add, _ := PlanDictEntries(DictTypeEquName, []DictEntry{{Code: "SB180", Name: "DTU"}}, future); len(add) != 0 {
		t.Errorf("未生效版本里的码仍被算成新码（会录两版同码）：%v", add)
	}
	// 另一个字典类型的版本不影响本类型（DictCodeExists 按 dict_type 过滤）。
	other := []*mechops.CodeDictVersion{{
		DictType:       DictTypeEquPosition,
		Version:        "v2",
		AddedCodesJSON: DictEntriesJSON([]DictEntry{{Code: "ACC-A-SITE-MOC", Name: "验收管理中心A"}}),
	}}
	if add, _ := PlanDictEntries(DictTypeEquName, []DictEntry{{Code: "SB158", Name: "风机"}}, other); len(add) != 1 {
		t.Errorf("别的字典类型的版本影响了 equ_name 的判重：%v", add)
	}
	// equ_position 的新增条目（站点码）能通过 ValidDictCode。
	if add, _ := PlanDictEntries(DictTypeEquPosition,
		[]DictEntry{{Code: "ACC-A-SITE-CAB01", Name: "验收隧道机柜"}}, nil); len(add) != 1 {
		t.Errorf("站点码进不了 equ_position 字典：%v", add)
	}
}

// ⑥ 摘要字段齐全。
func TestFormatCodeMetaSummary(t *testing.T) {
	plan, counts := PlanCodeMeta(codeMeta47Rows(), codeMetaSites())
	dictLines := []CodeMetaDictLine{
		{
			DictType: DictTypeEquName, FromVersion: "v1", ToVersion: "v2",
			Added: 11, Skipped: 0, Pending: CodeMetaNewEquNameEntries,
		},
		{
			DictType: DictTypeEquPosition, FromVersion: "v1", ToVersion: "v2",
			Added: 12, Skipped: 0,
			Pending: []DictEntry{{Code: "ACC-A-SITE-MOC", Name: "验收管理中心A"}},
		},
	}
	out := FormatCodeMetaSummary(CodeMetaRunSummary{
		Mode: "dry-run", Total: counts.Total, Planned: counts.Planned, Applied: 0,
		SkippedExisting: counts.SkippedExisting, SkippedNoSite: counts.SkippedNoSite,
		SkippedBadSite: counts.SkippedBadSite, SkippedMissing: counts.SkippedMissing,
		ByRule: CountCodeMetaByRule(plan), ByEquCode: CountCodeMetaByEquCode(plan),
		Dict: dictLines, Sample: CodeMetaPlanRowsFor(plan, 3), OutPath: "./out.csv",
	})
	for _, want := range []string{
		"backfill-code-meta: dry-run",
		"total=150 planned=133 applied=0 skippedExisting=0 skippedNoSite=0 skippedBadSite=0 skippedMissing=17",
		"by_rule:",
		"camera.type_fallback 70",
		"tunnel_device.name_fan 7",
		"lane_device.name_lane_controller 17",
		"gantry_device.name_rsu 2",
		"by_equ_code:",
		"SB006 70",
		"SB177 17",
		"dict:",
		"equ_name: v1 -> v2 (+11 new / 0 skipped)",
		"equ_position: v1 -> v2 (+12 new / 0 skipped)",
		"pending (first 20):",
		"equ_name SB006 摄像机",
		"equ_position ACC-A-SITE-MOC 验收管理中心A",
		"sample (first 3):",
		"out: ./out.csv",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("摘要里缺少 %q：\n%s", want, out)
		}
	}
	if strings.Contains(out, "id=0 ") {
		t.Errorf("摘要里的样例 id 不该是 0：\n%s", out)
	}
	// apply 档的 mode 行必须不同（否则两次运行的日志分不出哪次真写了库）。
	applied := FormatCodeMetaSummary(CodeMetaRunSummary{
		Mode: "apply", Total: counts.Total, Planned: counts.Planned, Applied: counts.Planned,
		Dict: dictLines, OutPath: "./out.csv",
	})
	if !strings.HasPrefix(applied, "backfill-code-meta: apply") {
		t.Errorf("apply 摘要首行 = %q", strings.SplitN(applied, "\n", 2)[0])
	}
	if !strings.Contains(applied, "applied=133") {
		t.Errorf("apply 摘要里没有 applied=133：\n%s", applied)
	}
	// 空计划也要打出 (none)，不能打出空行（"没打"与"没有"要分得开）。
	empty := FormatCodeMetaSummary(CodeMetaRunSummary{Mode: "dry-run"})
	for _, want := range []string{"(none)", "skippedMissing=0"} {
		if !strings.Contains(empty, want) {
			t.Errorf("空摘要里缺少 %q：\n%s", want, empty)
		}
	}
	// 字典还没有版本 / 没有待新增条目时的渲染。
	noVer := FormatCodeMetaSummary(CodeMetaRunSummary{
		Mode: "dry-run",
		Dict: []CodeMetaDictLine{{DictType: DictTypeEquName, FromVersion: "", ToVersion: ""}},
	})
	if !strings.Contains(noVer, "equ_name: (none) -> (none) (+0 new / 0 skipped)") {
		t.Errorf("空版本号的渲染不对：\n%s", noVer)
	}
}
