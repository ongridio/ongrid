package mechops

// T-18 症状聚合：故障族（fault_family）。
//
// 族的语义是「**为什么坏**」（故障性质），不是「哪里坏」（子系统 / 设备类型）。
// 两者正交，这正是副作用最小的建模方式：
//
//	哪里坏  → alert_incidents.fa_id（归属到哪个功能体）
//	为什么坏 → alert_incidents.fault_family（本文件）
//
// 为什么**不**按子系统分族（rsu_link / toll_lane / power_supply 那种轴）：
// UAT-01 的算例是「控制器离线、RSU 离线、栏杆机离线、费显离线、camera 离线、
// 交换机端口 down → 1 条症状」，6 条告警来自 4 种以上资源类型。按子系统分族
// 会得到 6 个族 → 6 个组 → 收敛比恒为 1:1，影子期跑两周的结论必然是"不达标"，
// 而错的不是聚合算法，是族的定义。
//
// 为什么**不**读 labels_json：labels_json 现在只有 {resource_id,
// mechops_priority, mechops_level} 三个键（evaluator.go 的 hitLabels），没有
// 任何故障分类信息。要靠它就得往 label 里塞新键，那等于让 alert 侧和 mechops
// 侧对"label 里有什么"产生新耦合（会签单要求 alert 域零改动），而且 label 是
// text 列，读它要在 10s 一拍的热路径上反序列化每条告警的 JSON。
//
// 为什么**不**建映射表：本期不允许新增表（mechops 表数必须保持 26），而且族的
// 权威取值集合尚未定稿（T-18 设计 R-1 / Q-1），建表会把一个未定稿的口径固化
// 进 schema，改名要走 DDL。
//
// 为什么**不**按 ResourceType 推导：collect_health 模板的 resource_type 写的是
// server，但它的表达式是 {__name__=~"mechops_.+_collect_overdue"}，实际覆盖全部
// 9 类资源（store/seed_rules.go）。按资源类型推导会给所有采集延迟告警判成
// server 族，与它真实覆盖的范围不符。

// 6 个封闭取值。改这个集合要同时改：
//   - faultFamilyByTemplate（下面的映射表）
//   - fault_family_test.go 的封闭性断言
//   - 报表 notes 的文案（symptom_uc.go）
const (
	// FaultFamilyUnreachable 失联 / 通信中断：探活、取流、SNMP/ICMP、PLC 通信失败。
	FaultFamilyUnreachable = "unreachable"
	// FaultFamilyServiceDown 服务 / 实例不可用：数据库、中间件、业务系统的健康检查失败。
	FaultFamilyServiceDown = "service_down"
	// FaultFamilyPerformance 阈值型性能劣化：CPU、温度这类"还能用但变差了"。
	FaultFamilyPerformance = "performance"
	// FaultFamilyAlarmInput 干接点 / 物理报警输入：消防、水浸这类设备主动报出的开关量。
	FaultFamilyAlarmInput = "alarm_input"
	// FaultFamilyCollectHealth 采集链路自身的问题（连不上、拿不到样本），不是设备故障。
	FaultFamilyCollectHealth = "collect_health"
	// FaultFamilyOther 已判定为「其他故障」：映射未命中（含用户自建模板）。
	//
	// 它和空串**不是**一回事：空串是"我们没有归类信息"（存量行 / 回滚期间的旧
	// 二进制写入，由 DDL DEFAULT '' 产生），other 是"我们看过，判定为其他"。
	// 报表对两者的处理不同（空串逐条成组、单独统计），混用会把一个季度前的
	// 存量行和今天的新行归成同一类。
	FaultFamilyOther = "other"
)

// 注意：**没有** FaultFamilyUnknown 常量。空串不是本域的取值，是"未归类"的
// 存量标记，由数据库 DEFAULT '' 产生，不由这段代码产生。

// allFaultFamilies 是封闭取值集合，顺序即报表列的固定顺序（用切片而不是
// map 遍历，否则前端表头会随进程重启变序，与 failureReasonOrder 同做法）。
var allFaultFamilies = []string{
	FaultFamilyUnreachable,
	FaultFamilyServiceDown,
	FaultFamilyPerformance,
	FaultFamilyAlarmInput,
	FaultFamilyCollectHealth,
	FaultFamilyOther,
}

// AllFaultFamilies returns a copy of the 6-value closed set.
func AllFaultFamilies() []string {
	out := make([]string, len(allFaultFamilies))
	copy(out, allFaultFamilies)
	return out
}

// IsFaultFamily reports whether v is one of the 6 closed values. 空串**不**是
// 合法族（见 FaultFamilyOther 的注释）。
func IsFaultFamily(v string) bool {
	for _, f := range allFaultFamilies {
		if f == v {
			return true
		}
	}
	return false
}

// faultFamilyByTemplate 是**封闭**的 template_code → fault_family 映射，
// 覆盖 store/seed_rules.go 的全部内置模板。
//
// 新增规则模板必须同时在这里登记一行：store 包的 seed_rules_test.go 会遍历
// seedRules 断言"每个种子模板都有自己的族"，漏登记会打红那条测试，而不是
// 静默落 other（other 会让同 FA 的自定义告警并成一组，收敛比虚高）。
//
// 判据（保持稳定，别按"看起来像"改）：
//   - 探活 / 取流 / 通信探测失败 → unreachable
//   - 实例或进程级健康检查失败   → service_down
//   - 阈值型劣化（还能用但变差） → performance
//   - 干接点 / 开关量报警输入     → alarm_input
//   - 采集链路自身的问题          → collect_health
var faultFamilyByTemplate = map[string]string{
	// 失联 / 通信中断（5 条）
	"server_unreachable":  FaultFamilyUnreachable,
	"camera_offline":      FaultFamilyUnreachable,
	"vms_comm_lost":       FaultFamilyUnreachable,
	"tunnel_plc_offline":  FaultFamilyUnreachable,
	"network_unreachable": FaultFamilyUnreachable,

	// 服务 / 实例不可用（3 条）
	"database_down":     FaultFamilyServiceDown,
	"middleware_down":   FaultFamilyServiceDown,
	"business_app_down": FaultFamilyServiceDown,

	// 阈值型性能劣化（2 条）
	"server_cpu_high":      FaultFamilyPerformance,
	"datacenter_temp_high": FaultFamilyPerformance,

	// 干接点 / 物理报警输入（2 条）
	"tunnel_fire_alarm":     FaultFamilyAlarmInput,
	"datacenter_water_leak": FaultFamilyAlarmInput,

	// 采集链路（2 条）
	"collect_health":         FaultFamilyCollectHealth,
	"collect_pool_saturated": FaultFamilyCollectHealth,

	// 备件供应链（1 条，FR-506）。登记为 other 是**刻意的**：它不是设备故障，
	// 六个族里没有"备件风险"这一类，硬塞进 unreachable / service_down 会让
	// 症状聚合把"这个件停产了"和"这台设备连不上"并进同一组 —— 那是一次
	// 虚构的收敛。写在这里而不是让它落到默认的 other，是为了让"登记过、
	// 判定为其他"与"漏登记"在 store 的穷尽断言里可区分（见
	// TemplateHasFaultFamily）。
	"spare_discontinued": FaultFamilyOther,
}

// TemplateHasFaultFamily reports whether a template code has an **explicit**
// registration in faultFamilyByTemplate.
//
// 与 FaultFamilyOfTemplate 的区别就是"漏登记"与"登记为 other"：
//   - FaultFamilyOfTemplate 对两者都返回 other（读路径必须有一个可用的族）
//   - TemplateHasFaultFamily 只对登记过的返回 true
//
// 穷尽性断言（store 包的 seed_rules_test.go）用后来那个：新增模板忘了登记要
// 打红，而"我确实想把它归到 other"只需显式写一行。
func TemplateHasFaultFamily(templateCode string) bool {
	family, ok := faultFamilyByTemplate[templateCode]
	return ok && IsFaultFamily(family)
}

// FaultFamilyOfTemplate 返回规则模板的故障族。
//
// 未命中 → other（**不是**空串）。空串的语义是"未归类"，拿它当兜底值有两个
// 后果：
//
//  1. 报表无法区分"旧数据"和"我们判定它是其他故障"。影子报表对空串的处理是
//     "逐条成组、单独统计"，对 other 的处理是"正常参与分组"；混用会把一个季度
//     前的存量行和今天的新行归成同一类。
//  2. 空串会被聚成一个大组，虚构收敛比。窗口内所有未归类的告警只要同属一个 FA
//     就会并成一组 —— 那不是聚合，那是把"我们不知道"当成"它们一样"。
//
// 传空串（模板 code 缺失）同样返回 other：new code 永不写空串。
func FaultFamilyOfTemplate(templateCode string) string {
	if family, ok := faultFamilyByTemplate[templateCode]; ok {
		// 映射表里登记了非法值（拼错）也落 other：宁可归类错，不可写脏值。
		if IsFaultFamily(family) {
			return family
		}
	}
	return FaultFamilyOther
}
