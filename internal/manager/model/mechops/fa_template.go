package mechops

import "strings"

// ---------------------------------------------------------------------------
// 一期 18 类功能体模板（PRD 附录 B）
//
// 模板是**受版本管理的代码资产**，不是表：PRD 40 表清单里没有 fa_templates，
// 排期文档 §4.1 的 23 张表也不含它，而 T-01 已经建好的 functional_assets /
// fa_members 只承载「实例」。因此模板与「AI 评测金标集」采用同一策略
// （§4.4：不建表，作为受版本管理的种子资产）。实例化 = 把模板行落成真正的
// functional_assets + fa_members 记录。
//
// 模板本身不含 resource_id：设备在台账里，模板只声明「这一类功能体需要哪些
// 类型的设备、各自什么角色、最少要几个」。实例必须现场确认（FR-104 规则 4）。
//
// 释义约定（PRD 附录 B 给的是中文设备名，不是类型码，这里逐行给出映射）：
//   - ResourceType 取 13 类内置资源之一；
//   - Subtype 为空表示「该类型下任一子类型都可」；
//   - MemberPolicy 声明该模板的成员是台账设备还是子功能体——附录 B 第 17 行
//     （隧道）的必需成员是「照明/通风/消防/监控/供配电子体」，其余是设备。
// ---------------------------------------------------------------------------

// 成员来源（模板级）：设备 or 子功能体。
const (
	// FaMemberPolicyResource 成员是台账设备（附录 B 除隧道外的 17 类）。
	FaMemberPolicyResource = "resource"
	// FaMemberPolicyChildFA 成员是子功能体（附录 B 第 17 行 隧道）。
	FaMemberPolicyChildFA = "child_fa"
)

// FaTemplateMember is one member slot of a template. It never carries a
// resource id: the ledger owns devices, the template only says what kind of
// device this slot needs.
type FaTemplateMember struct {
	// Label is the Chinese device name exactly as PRD 附录 B writes it, so a
	// reviewer can diff the table against this catalog line by line.
	Label        string `json:"label"`
	ResourceType string `json:"resource_type"`
	// Subtype is the required subtype, empty = any subtype of ResourceType.
	Subtype string `json:"subtype"`
	// Role is the member_role the slot is created with.
	Role string `json:"role"`
	// RedundancyGroup groups redundant slots (风机群 / 光纤环 / 主备).
	RedundancyGroup string `json:"redundancy_group,omitempty"`
	// Qty is how many devices the slot expects (双 RSU = 2).
	Qty int `json:"qty"`
	// Weight is the SA weight of one device in this slot.
	Weight float64 `json:"weight"`
}

// FaTemplate is one row of PRD 附录 B.
type FaTemplate struct {
	Code string `json:"code"`
	// Ord is the 1-based row number of PRD 附录 B; kept so a test (and a
	// reviewer) can assert "18 rows, numbered 1..18" without trusting order.
	Ord          int    `json:"ord"`
	NameZh       string `json:"name_zh"`
	NameEn       string `json:"name_en"`
	FaType       string `json:"fa_type"`
	Pattern      string `json:"pattern"`
	FaLevel      int    `json:"fa_level"`
	MemberPolicy string `json:"member_policy"`
	// MinRequired is the 最小可用 column, resolved to an integer count:
	// "3/3" → 3, "≥2/3 风机" → 2, "单路径可用"/"回路可用" → 1.
	MinRequired    int    `json:"min_required"`
	RedundancyMode string `json:"redundancy_mode"`
	// CriticalityWeight is the SA default for an instance of this template
	// (1..5). Tunnels and core systems weigh more than a single video point.
	CriticalityWeight int `json:"criticality_weight"`
	// KPI is the 核心 KPI column, kept verbatim for the modeling UI.
	KPI []string `json:"kpi"`
	// MinRule is the 最小可用 column verbatim, so the resolved integer above
	// can always be traced back to the PRD wording.
	MinRule string             `json:"min_rule"`
	Members []FaTemplateMember `json:"members"`
	// ChildFaTypes (member_policy=child_fa only) lists the sub functional
	// assets a tunnel is composed of, in modeling order.
	ChildFaTypes []string `json:"child_fa_types,omitempty"`
	// RedundancyRules 是 MinRule 里**只约束某一个冗余组**的那部分，组名 → 该组
	// 的最小可用台数（D-06）。由 init() 从 MinRule 解析后填入，规则见
	// min_rule.go 的 ResolveRedundancyRules：解析不出就是 nil，不猜。
	// 实例化时这份 map 会被序列化快照进 functional_assets.redundancy_rules_json
	// ——模板改了不影响已确认实例（PRD FR-104 规则 4）。
	// 只读：map 是共享的，调用方不要就地修改。
	RedundancyRules map[string]int `json:"redundancy_rules,omitempty"`
}

// faTemplates is the 18-row catalog of PRD 附录 B, in table order.
var faTemplates = []FaTemplate{
	{
		Code: "toll_lane", Ord: 1, NameZh: "收费车道", NameEn: "Toll Lane",
		FaType: "toll_lane", Pattern: FaPatternChannel, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 3, MinRule: "3/3",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 5,
		KPI: []string{"交易成功率", "抬杆率"},
		Members: []FaTemplateMember{
			{Label: "控制器", ResourceType: "lane_device", Subtype: "lane_controller", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "RSU", ResourceType: "lane_device", Subtype: "etc_antenna", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "栏杆机", ResourceType: "lane_device", Subtype: "barrier_gate", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "费显", ResourceType: "vms", Subtype: "toll_display", Role: FaMemberOptional, Qty: 1, Weight: 1},
			{Label: "ANPR", ResourceType: "camera", Subtype: "anpr", Role: FaMemberOptional, Qty: 1, Weight: 1},
			{Label: "线圈", ResourceType: "lane_device", Subtype: "loop_detector", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "toll_station", Ord: 2, NameZh: "收费站", NameEn: "Toll Station",
		FaType: "toll_station", Pattern: FaPatternNode, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 3, MinRule: "3/3",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 5,
		KPI: []string{"站可用率"},
		Members: []FaTemplateMember{
			{Label: "站服务器", ResourceType: "server", Subtype: "physical", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "收费网络", ResourceType: "network_device", Subtype: "switch", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "UPS", ResourceType: "power_device", Subtype: "ups", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "票据打印机", ResourceType: "business_app", Subtype: "toll_system", Role: FaMemberOptional, Qty: 1, Weight: 1},
			{Label: "站监控", ResourceType: "camera", Subtype: "dome", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "etc_gantry", Ord: 3, NameZh: "ETC 门架", NameEn: "ETC Gantry",
		FaType: "etc_gantry", Pattern: FaPatternChannel, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 3, MinRule: "3/3（双 RSU 可 1/2）",
		RedundancyMode: FaRedundancyNOfM, CriticalityWeight: 5,
		KPI: []string{"匹配率", "图片可用率"},
		Members: []FaTemplateMember{
			// 双 RSU：两个冗余成员同组，min_required 按「1/2」而非「2/2」计。
			{Label: "RSU", ResourceType: "gantry_device", Subtype: "rsu", Role: FaMemberRedundant, RedundancyGroup: "rsu", Qty: 2, Weight: 0.5},
			{Label: "门架工控", ResourceType: "gantry_device", Subtype: "gantry_controller", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "交换机", ResourceType: "network_device", Subtype: "switch", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "ANPR", ResourceType: "camera", Subtype: "anpr", Role: FaMemberOptional, Qty: 1, Weight: 1},
			{Label: "补光", ResourceType: "power_device", Subtype: "", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "gantry_group", Ord: 4, NameZh: "门架组", NameEn: "Gantry Group",
		FaType: "gantry_group", Pattern: FaPatternSegment, FaLevel: 2,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 2, MinRule: "≥80% 门架",
		RedundancyMode: FaRedundancyNOfM, CriticalityWeight: 4,
		KPI: []string{"路径识别完整率"},
		Members: []FaTemplateMember{
			{Label: "连续门架", ResourceType: "gantry_device", Subtype: "", Role: FaMemberRedundant, RedundancyGroup: "gantry", Qty: 3, Weight: 0.34},
			{Label: "路段网络", ResourceType: "network_device", Subtype: "", Role: FaMemberRequired, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "video_point", Ord: 5, NameZh: "视频点", NameEn: "Video Point",
		FaType: "video_point", Pattern: FaPatternNode, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 3, MinRule: "3/3",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 3,
		KPI: []string{"图像可用率"},
		Members: []FaTemplateMember{
			{Label: "摄像机", ResourceType: "camera", Subtype: "bullet", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "电源", ResourceType: "power_device", Subtype: "distribution_panel", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "传输", ResourceType: "network_device", Subtype: "optical_transceiver", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "杆件", ResourceType: "service_area_device", Subtype: "", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "event_detect_point", Ord: 6, NameZh: "事件检测点", NameEn: "Event Detection Point",
		FaType: "event_detect_point", Pattern: FaPatternNode, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 2, MinRule: "2/2",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 4,
		KPI: []string{"检出率", "误报率"},
		Members: []FaTemplateMember{
			{Label: "摄像机或雷达", ResourceType: "camera", Subtype: "event_detect", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "处理器", ResourceType: "server", Subtype: "industrial_pc", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "补光", ResourceType: "power_device", Subtype: "", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "vms_board", Ord: 7, NameZh: "情报板", NameEn: "VMS Board",
		FaType: "vms_board", Pattern: FaPatternNode, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 3, MinRule: "3/3",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 4,
		KPI: []string{"显示可用率"},
		Members: []FaTemplateMember{
			{Label: "屏体", ResourceType: "vms", Subtype: "gantry_vms", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "控制器", ResourceType: "lane_device", Subtype: "lane_controller", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "通信", ResourceType: "network_device", Subtype: "", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "电源备份", ResourceType: "power_device", Subtype: "eps", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "comm_station", Ord: 8, NameZh: "通信站", NameEn: "Communication Station",
		FaType: "comm_station", Pattern: FaPatternNode, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 3, MinRule: "3/3",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 4,
		KPI: []string{"站可用率"},
		Members: []FaTemplateMember{
			{Label: "传输设备", ResourceType: "network_device", Subtype: "optical_transceiver", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "配线", ResourceType: "network_device", Subtype: "", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "电源", ResourceType: "power_device", Subtype: "distribution_panel", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "环监", ResourceType: "datacenter_env", Subtype: "", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "comm_ring", Ord: 9, NameZh: "通信环", NameEn: "Communication Ring",
		FaType: "comm_ring", Pattern: FaPatternSystem, FaLevel: 2,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 1, MinRule: "单路径可用",
		RedundancyMode: FaRedundancyGroup, CriticalityWeight: 5,
		KPI: []string{"链路可用率"},
		Members: []FaTemplateMember{
			{Label: "节点间光纤环", ResourceType: "network_device", Subtype: "optical_transceiver", Role: FaMemberRedundant, RedundancyGroup: "ring", Qty: 2, Weight: 0.5},
		},
	},
	{
		Code: "network_node", Ord: 10, NameZh: "网络节点", NameEn: "Network Node",
		FaType: "network_node", Pattern: FaPatternNode, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 1, MinRule: "主链路可用",
		RedundancyMode: FaRedundancyNOfM, CriticalityWeight: 5,
		KPI: []string{"节点可用率"},
		Members: []FaTemplateMember{
			{Label: "核心/汇聚交换机", ResourceType: "network_device", Subtype: "switch", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "接入交换机", ResourceType: "network_device", Subtype: "switch", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "substation", Ord: 11, NameZh: "变电所", NameEn: "Substation",
		FaType: "substation", Pattern: FaPatternNode, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 3, MinRule: "3/3",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 5,
		KPI: []string{"供电可用率"},
		Members: []FaTemplateMember{
			{Label: "高压柜", ResourceType: "power_device", Subtype: "distribution_panel", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "变压器", ResourceType: "power_device", Subtype: "transformer", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "低压柜", ResourceType: "power_device", Subtype: "distribution_panel", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "保护装置", ResourceType: "power_device", Subtype: "lightning_protection", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "distribution_loop", Ord: 12, NameZh: "配电回路", NameEn: "Distribution Loop",
		FaType: "distribution_loop", Pattern: FaPatternSegment, FaLevel: 2,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 1, MinRule: "回路可用",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 4,
		KPI: []string{"回路可用率"},
		Members: []FaTemplateMember{
			{Label: "断路器", ResourceType: "power_device", Subtype: "distribution_panel", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "电缆", ResourceType: "power_device", Subtype: "", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "负载", ResourceType: "power_device", Subtype: "", Role: FaMemberRequired, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "ups_system", Ord: 13, NameZh: "UPS 系统", NameEn: "UPS System",
		FaType: "ups_system", Pattern: FaPatternSystem, FaLevel: 2,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 2, MinRule: "UPS+电池",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 5,
		KPI: []string{"后备时长", "切换"},
		Members: []FaTemplateMember{
			{Label: "UPS", ResourceType: "power_device", Subtype: "ups", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "电池组", ResourceType: "power_device", Subtype: "", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "旁路", ResourceType: "power_device", Subtype: "distribution_panel", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "tunnel_lighting_segment", Ord: 14, NameZh: "隧道照明段", NameEn: "Tunnel Lighting Segment",
		FaType: "tunnel_lighting_segment", Pattern: FaPatternSegment, FaLevel: 2,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 2, MinRule: "≥80% 回路",
		RedundancyMode: FaRedundancyNOfM, CriticalityWeight: 4,
		KPI: []string{"亮灯率", "调光响应"},
		Members: []FaTemplateMember{
			{Label: "灯具", ResourceType: "tunnel_device", Subtype: "lighting", Role: FaMemberRedundant, RedundancyGroup: "lamp", Qty: 3, Weight: 0.34},
			{Label: "回路", ResourceType: "power_device", Subtype: "distribution_panel", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "调光器", ResourceType: "tunnel_device", Subtype: "plc", Role: FaMemberRequired, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "tunnel_ventilation_segment", Ord: 15, NameZh: "隧道通风区段", NameEn: "Tunnel Ventilation Segment",
		FaType: "tunnel_ventilation_segment", Pattern: FaPatternSegment, FaLevel: 2,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 2, MinRule: "≥2/3 风机",
		RedundancyMode: FaRedundancyNOfM, CriticalityWeight: 5,
		KPI: []string{"风机可用率", "CO 达标"},
		Members: []FaTemplateMember{
			{Label: "射流风机群", ResourceType: "tunnel_device", Subtype: "ventilation", Role: FaMemberRedundant, RedundancyGroup: "fan", Qty: 3, Weight: 0.34},
			{Label: "控制柜", ResourceType: "tunnel_device", Subtype: "plc", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "CO/VI", ResourceType: "tunnel_device", Subtype: "co_vi", Role: FaMemberRequired, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "tunnel_fire_zone", Ord: 16, NameZh: "隧道消防分区", NameEn: "Tunnel Fire Zone",
		FaType: "tunnel_fire_zone", Pattern: FaPatternSegment, FaLevel: 2,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 4, MinRule: "安全项全可用",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 5,
		KPI: []string{"消防功能可用率"},
		Members: []FaTemplateMember{
			{Label: "消火栓", ResourceType: "tunnel_device", Subtype: "fire", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "水成膜", ResourceType: "tunnel_device", Subtype: "fire", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "消防泵", ResourceType: "tunnel_device", Subtype: "fire", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "报警", ResourceType: "tunnel_device", Subtype: "fire", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "疏散指示", ResourceType: "tunnel_device", Subtype: "", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
	{
		Code: "tunnel", Ord: 17, NameZh: "隧道", NameEn: "Tunnel",
		FaType: "tunnel", Pattern: FaPatternNode, FaLevel: 1,
		MemberPolicy: FaMemberPolicyChildFA, MinRequired: 1, MinRule: "加权 ≥60%",
		RedundancyMode: FaRedundancyNone, CriticalityWeight: 5,
		KPI: []string{"综合可用率"},
		// 附录 B：必需成员是「照明、通风、消防、监控、供配电子体」——子功能体，
		// 所以这条模板没有设备成员，实例化后由 operator 逐个建子 FA。
		ChildFaTypes: []string{
			"tunnel_lighting_segment", "tunnel_ventilation_segment", "tunnel_fire_zone",
			"video_point", "ups_system",
		},
		Members: []FaTemplateMember{},
	},
	{
		Code: "core_system", Ord: 18, NameZh: "核心业务系统", NameEn: "Core Business System",
		FaType: "core_system", Pattern: FaPatternSystem, FaLevel: 1,
		MemberPolicy: FaMemberPolicyResource, MinRequired: 2, MinRule: "主备可用",
		RedundancyMode: FaRedundancyGroup, CriticalityWeight: 5,
		KPI: []string{"系统可用率", "P95"},
		Members: []FaTemplateMember{
			{Label: "服务器集群", ResourceType: "server", Subtype: "virtual", Role: FaMemberRedundant, RedundancyGroup: "app", Qty: 2, Weight: 0.5},
			{Label: "DB", ResourceType: "database", Subtype: "", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "中间件", ResourceType: "middleware", Subtype: "", Role: FaMemberRequired, Qty: 1, Weight: 1},
			{Label: "缓存", ResourceType: "middleware", Subtype: "cache", Role: FaMemberOptional, Qty: 1, Weight: 1},
		},
	},
}

// AllFaTemplates returns the 18-row catalog in PRD 附录 B order.
func AllFaTemplates() []FaTemplate {
	out := make([]FaTemplate, len(faTemplates))
	copy(out, faTemplates)
	return out
}

// FaTemplateByCode resolves one template by code.
func FaTemplateByCode(code string) (FaTemplate, bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	for _, t := range faTemplates {
		if t.Code == code {
			return t, true
		}
	}
	return FaTemplate{}, false
}

// FaTemplatesByPattern filters the catalog by modeling pattern (the wizard's
// first step: 先定模式，再定成员).
func FaTemplatesByPattern(pattern string) []FaTemplate {
	if pattern == "" {
		return AllFaTemplates()
	}
	out := make([]FaTemplate, 0, len(faTemplates))
	for _, t := range faTemplates {
		if t.Pattern == pattern {
			out = append(out, t)
		}
	}
	return out
}

// MemberSlots is how many devices one template instance expects in total.
func (t FaTemplate) MemberSlots() int {
	n := 0
	for _, m := range t.Members {
		q := m.Qty
		if q <= 0 {
			q = 1
		}
		n += q
	}
	return n
}

// RequiredSlots is how many of those slots are non-optional — the number an
// operator has to fill before the instance can be confirmed.
func (t FaTemplate) RequiredSlots() int {
	n := 0
	for _, m := range t.Members {
		if m.Role == FaMemberOptional {
			continue
		}
		q := m.Qty
		if q <= 0 {
			q = 1
		}
		n += q
	}
	return n
}

// init fills RedundancyRules from MinRule once. 模板是静态代码资产（不建表），
// 所以这里不是"启动时从库里读"，而是"编译进去的 18 行文本解析一次"。
// 解析失败留下 nil，由 DeriveFAState 的 n=1 兜底 —— 不做任何文本猜测。
func init() {
	for i := range faTemplates {
		faTemplates[i].RedundancyRules = faTemplates[i].ResolveRedundancyRules()
	}
}
