package mechops

// ---------------------------------------------------------------------------
// r3 / T-66b 的**纯逻辑**独立验收（QA）：resource_type → 系统码 的映射表
//
// 这张表决定了 T-66b 全量重赋时每台设备拿到哪个号段（XT1 监控 / XT2 收费 /
// XT3 通信 / XT4 供配电 / XT5 隧道机电 / XT9 其他）。猜错一段 = 一批主码印上
// 标签之后才发现段位不对，所以两条纪律：
//
//	① 内置 13 类必须**逐条**有答案（不能用"默认 XT9"兜住）；
//	② 表外（运营自建类型）与空串必须返回 ""（未确认 → 跳过 → 进 unmapped_types
//	   交用户确认，而不是替业务猜一个值）。
//
// 口径变更（2026-12-19 S0-1 裁定）：`service_area_device`（服务区设备）不再属
// 「未确认」，**默认落 XT9（其他）**。文件里原先钉它是 "" 的断言已迁到 XT9，
// 并由 TestQAR3ServiceAreaDevicePlansOnXT9Segment 从规划/格式两端独立复核。
//
// 另验摘要的三个纯函数（by_resource_type / unmapped_types / by_prefix 号段）——
// 它们是 47 上 dry-run 摘要的正确性载体：摘要是要交给用户确认的交付物。
// ---------------------------------------------------------------------------

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// qaR3BuiltinTypes 是 PRD 3.1 的内置 13 类（model/mechops/enums.go 的
// allowedProtocolsByType 那张表），逐条给出期望的系统码。
//
// 这张期望表与实现侧的映射表**分别手写**：如果从实现导出一份来断言，那这条
// 测试就只是在测"同一个常量等于自己"。
var qaR3BuiltinTypes = []struct {
	resourceType string
	wantSystem   string
}{
	{"camera", "XT1"},
	{"vms", "XT1"},
	{"lane_device", "XT2"},
	{"gantry_device", "XT2"},
	{"network_device", "XT3"},
	{"power_device", "XT4"},
	{"tunnel_device", "XT5"},
	{"server", "XT9"},
	{"database", "XT9"},
	{"middleware", "XT9"},
	{"business_app", "XT9"},
	{"datacenter_env", "XT9"},
	// 第 13 类：服务区设备 —— 2026-12-19 S0-1 裁定默认落 XT9（其他）。
	{"service_area_device", "XT9"},
}

// TestQAR3SystemCodeOfResourceTypeFullTable 全表（含 13 类的完整性）。
func TestQAR3SystemCodeOfResourceTypeFullTable(t *testing.T) {
	for _, c := range qaR3BuiltinTypes {
		if got := SystemCodeOfResourceType(c.resourceType); got != c.wantSystem {
			t.Errorf("SystemCodeOfResourceType(%q) = %q, want %q", c.resourceType, got, c.wantSystem)
		}
	}
	// 内置类型的数量：13 条都列到了（防止将来往实现里加一类而这里没跟上）。
	seen := map[string]bool{}
	for _, c := range qaR3BuiltinTypes {
		if seen[c.resourceType] {
			t.Errorf("期望表里重复了 %q", c.resourceType)
		}
		seen[c.resourceType] = true
	}
	if len(seen) != 13 {
		t.Errorf("内置类型期望表有 %d 条, want 13", len(seen))
	}
	// 每一个非空的答案都必须是系统码闭集里的值（否则主码第一段过不了
	// ValidSystemCode，重赋完 format_ok 全是 false）。
	for _, c := range qaR3BuiltinTypes {
		got := SystemCodeOfResourceType(c.resourceType)
		if got == "" {
			continue
		}
		if !ValidSystemCode(got) {
			t.Errorf("%q → %q 不在系统码闭集 %v 内", c.resourceType, got, SystemCodes())
		}
	}
}

// TestQAR3SystemCodeOfResourceTypeUnmapped 表外 / 空 / 空白 / 大小写。
func TestQAR3SystemCodeOfResourceTypeUnmapped(t *testing.T) {
	// 表外（运营自建类型，FR-101 可以建任何名字）与空 → ""，由 CLI 记进 unmapped_types。
	for _, rt := range []string{
		"", "   ", "自定义类型", "agv", "robot", "viaduct_monitor",
		"service_area", "service_area_devices", // 近似拼写也不能被模糊匹配进去
	} {
		if got := SystemCodeOfResourceType(rt); got != "" {
			t.Errorf("SystemCodeOfResourceType(%q) = %q, want \"\"（表外一律跳过）", rt, got)
		}
	}
	// 归一：大小写 + 两端空白（resource_type 是运营可改的自由字面量）。
	cases := map[string]string{
		" Camera ":            "XT1",
		"CAMERA":              "XT1",
		"\tVMS\n":             "XT1",
		"Tunnel_Device  ":     "XT5",
		"  network_device":    "XT3",
		"Service_Area_Device": "XT9",
	}
	for rt, want := range cases {
		if got := SystemCodeOfResourceType(rt); got != want {
			t.Errorf("SystemCodeOfResourceType(%q) = %q, want %q（大小写/空白必须归一）", rt, got, want)
		}
	}
}

// TestQAR3CountResourcesByType 摘要的 by_resource_type / unmapped_types。
func TestQAR3CountResourcesByType(t *testing.T) {
	rows := []*mechops.Resource{
		{ResourceType: "tunnel_device"},
		{ResourceType: "tunnel_device"},
		{ResourceType: " camera "}, // 归一后算同一类？—— 按 trim 后的原样分组
		{ResourceType: "service_area_device"},
		{ResourceType: "business_app"},
		{ResourceType: "自定义类型"},
		nil, // 防御：nil 行进来不该 panic
	}
	counts, unmapped := CountResourcesByType(rows)

	// 分组键是 trim 后的原样（不做大小写合并 —— 摘要要能反映真实取值分布，
	// 归一是映射那一步的事）。
	got := map[string]int{}
	keys := make([]string, 0, len(counts))
	for _, c := range counts {
		got[c.Key] = c.Count
		keys = append(keys, c.Key)
	}
	if got["tunnel_device"] != 2 {
		t.Errorf("tunnel_device = %d, want 2（%v）", got["tunnel_device"], counts)
	}
	if got["camera"] != 1 {
		t.Errorf("camera = %d, want 1（trim 后分组：%v）", got["camera"], counts)
	}
	if got["service_area_device"] != 1 || got["自定义类型"] != 1 {
		t.Errorf("类型没进 by_resource_type 分组：%v", counts)
	}
	// 键必须升序（两次 dry-run 的摘要要能直接 diff）。
	for i := 1; i < len(keys); i++ {
		if keys[i-1] > keys[i] {
			t.Errorf("by_resource_type 不是键升序：%v", keys)
			break
		}
	}
	// unmapped 只列映射不到的类型，且不含已映射的。
	// S0-1 裁定后 service_area_device 已映射到 XT9 → 只剩表外的「自定义类型」。
	if len(unmapped) != 1 {
		t.Fatalf("unmapped_types = %v, want 1 项（只有表外的 自定义类型）", unmapped)
	}
	if unmapped[0] != "自定义类型" {
		t.Errorf("unmapped_types = %v, want [自定义类型]", unmapped)
	}
	for _, u := range unmapped {
		if u == "tunnel_device" || u == "camera" || u == "business_app" {
			t.Errorf("已映射的类型 %q 出现在 unmapped_types 里", u)
		}
		// 服务区设备默认落 XT9 后，不得再出现在未映射清单里（否则 47 上
		// dry-run 的 unmapped_types 会把已定档的类型再次推给用户确认）。
		if u == "service_area_device" {
			t.Errorf("service_area_device 出现在 unmapped_types 里（已按 S0-1 裁定映射到 XT9）")
		}
	}
}

// TestQAR3CountPlanByPrefix 号段汇总（条数 + 起止序号）。
func TestQAR3CountPlanByPrefix(t *testing.T) {
	plan := []ProvinceCodePlanRow{
		{ResourceID: 1, NewCode: "XT5-SB010-ST-T01-0001"},
		{ResourceID: 2, NewCode: "XT5-SB010-ST-T01-0002"},
		{ResourceID: 3, NewCode: "XT1-SB020-ST-T02-0001"},
		{ResourceID: 4, NewCode: "XT5-SB010-ST-T01-0007"},
		// 脏行：没有序号段 → 跳过（不能让它把整张表的 Range 算成 0000）。
		{ResourceID: 5, NewCode: "XT5-SB010-ST-T01"},
		{ResourceID: 6, NewCode: ""},
	}
	counts := CountPlanByPrefix(plan)
	byKey := map[string]RecodeCount{}
	for _, c := range counts {
		byKey[c.Key] = c
	}
	if _, ok := byKey["XT5-SB010-ST-T01"]; ok {
		t.Errorf("前缀键不该带尾部 '-' 以外的形态：%v", counts)
	}
	tunnel, ok := byKey["XT5-SB010-ST-T01-"]
	if !ok {
		t.Fatalf("缺 XT5-SB010-ST-T01- 这一组：%v", counts)
	}
	if tunnel.Count != 3 {
		t.Errorf("XT5 组条数 = %d, want 3", tunnel.Count)
	}
	if tunnel.Range != "0001-0007" {
		t.Errorf("XT5 组号段 = %q, want 0001-0007（起止，不是顺延条数）", tunnel.Range)
	}
	camera, ok := byKey["XT1-SB020-ST-T02-"]
	if !ok || camera.Count != 1 || camera.Range != "0001-0001" {
		t.Errorf("XT1 组 = %+v, want {count:1 range:0001-0001}", camera)
	}
	if len(counts) != 2 {
		t.Errorf("分组数 = %d, want 2（脏行不入组）", len(counts))
	}
}

// TestQAR3FormatRecodeSummary 摘要的字段齐全（dry-run 与 apply 打印同一份口径）。
func TestQAR3FormatRecodeSummary(t *testing.T) {
	s := RecodePlanSummary{
		Mode: "dry-run", Total: 4, Planned: 2, Applied: 0,
		SkippedExisting: 1, SkippedMissing: 1, Conflicts: 0,
		ByPrefix:       []RecodeCount{{Key: "XT5-SB010-ST-T01-", Count: 2, Range: "0001-0002"}},
		ByResourceType: []RecodeCount{{Key: "tunnel_device", Count: 4}},
		UnmappedTypes:  []string{"custom_type"},
		Sample: []ProvinceCodePlanRow{
			{ResourceID: 11, Dom: "dom:1", OldCode: "OLD-11", NewCode: "XT5-SB010-ST-T01-0001", Name: "射流风机"},
		},
		OutPath: "/tmp/recode.csv",
	}
	out := FormatRecodeSummary(s)

	// 每条关键口径都要在文本里出现（stderr 摘要就是 47 上唯一能交用户确认的东西）。
	for _, want := range []string{
		"dry-run",
		"total=4", "planned=2", "applied=0",
		"skippedExisting=1", "skippedMissing=1", "conflicts=0",
		"by_prefix:", "XT5-SB010-ST-T01- 2 (0001-0002)",
		"by_resource_type:", "tunnel_device 4",
		"unmapped_types: custom_type",
		"id=11 dom=dom:1 OLD-11 -> XT5-SB010-ST-T01-0001 (射流风机)",
		"out: /tmp/recode.csv",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("摘要里缺 %q：\n%s", want, out)
		}
	}
	// 空的分组要打 (none) 而不是留白（留白在 47 的日志里看不出"是空还是没打"）。
	empty := FormatRecodeSummary(RecodePlanSummary{})
	for _, want := range []string{"by_prefix:\n  (none)", "by_resource_type:\n  (none)", "unmapped_types: (none)", "sample (first 0):"} {
		if !strings.Contains(empty, want) {
			t.Errorf("空摘要里缺 %q：\n%s", want, empty)
		}
	}
	// Mode 缺省是 dry-run（默认档就是不许写库 —— 摘要上也不能含糊）。
	if !strings.HasPrefix(empty, "recode-province-codes: dry-run") {
		t.Errorf("缺省 Mode 的摘要头 = %q, want dry-run", strings.SplitN(empty, "\n", 2)[0])
	}
	// 摘要**不打时间戳**：两次 dry-run 的文本要能直接 diff。
	if strings.Contains(out, "2026-") || strings.Contains(out, "T00:") {
		t.Errorf("摘要里出现了时间戳（两次 dry-run 就无法 diff 了）：\n%s", out)
	}
}

// TestQAR3ServiceAreaDevicePlansOnXT9Segment 是 2026-12-19 S0-1 裁定的**独立**
// QA 复核：`service_area_device` 默认 `system_code` = XT9（其他）。
//
// 上面那张映射表只钉住了"查表返回什么"；这条从**规划 + 格式校验**两端再看一遍，
// 因为 47 上真正会出事的地方是主码本身：
//
//	① XT9 必须落在省标主码的并集正则里（code_request_rule.go 的 ProvinceCodePattern
//	   是 `(?:XT[1-5]|XT9)`）—— 否则规划出来的码过不了 ValidateProvinceCode，
//	   重赋完这一批设备全成 format_ok=false；
//	② 带该类型、元数据（equ/position）齐全的行必须**被规划出码**，而不是落进
//	   skippedMissing（落进 skippedMissing 等于这台设备永远拿不到主码）；
//	③ 默认兜底**只给服务区设备**：表外类型、以及近似拼写（service_area_devices）
//	   仍然必须 skippedMissing（不能靠"模糊匹配"把运营自建类型吞进来）。
func TestQAR3ServiceAreaDevicePlansOnXT9Segment(t *testing.T) {
	// ① 段位在并集正则内。
	provinceRe := regexp.MustCompile(ProvinceCodePattern)
	if svc := SystemCodeOfResourceType(" service_area_device "); svc != SystemCodeOther {
		t.Fatalf("SystemCodeOfResourceType(\" service_area_device \") = %q, want %q（S0-1 裁定）",
			svc, SystemCodeOther)
	} else if !ValidSystemCode(svc) {
		t.Fatalf("服务区设备的系统码 %q 不在闭集 %v 内", svc, SystemCodes())
	}
	// 用真实字典码（SB010 射流风机 / ST-T01 蜀山隧道），确保失败只可能来自段位。
	rows := []*mechops.Resource{
		{ID: 101, ResourceType: "service_area_device", Name: "服务区摄像机", Dom: "dom:svc-1",
			EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		// 对照组：表外类型。
		{ID: 102, ResourceType: "custom_type", Name: "运营自建", Dom: "dom:svc-1",
			EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		// 对照组：近似拼写（单复数）不得被模糊匹配进 XT9。
		{ID: 103, ResourceType: "service_area_devices", Name: "服务区设备（复数）", Dom: "dom:svc-1",
			EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
	}
	systemOf := func(r *mechops.Resource) string { return SystemCodeOfResourceType(r.ResourceType) }
	plan, skippedExisting, skippedMissing := PlanProvinceCodeAssignments(rows, systemOf)

	if skippedExisting != 0 {
		t.Errorf("skippedExisting = %d, want 0（三行的 resource_code 都是空的）", skippedExisting)
	}
	// ② 服务区设备必须被规划出来；只有两个对照组落 skippedMissing。
	if skippedMissing != 2 {
		t.Errorf("skippedMissing = %d, want 2（只有表外/近似拼写被跳过，服务区设备不该被跳）", skippedMissing)
	}
	if len(plan) != 1 {
		t.Fatalf("plan = %d 行, want 1（服务区设备那行）：%+v", len(plan), plan)
	}
	got := plan[0]
	if got.ResourceID != 101 {
		t.Errorf("plan[0].ResourceID = %d, want 101", got.ResourceID)
	}
	const wantPrefix = "XT9-SB010-ST-T01-"
	if !strings.HasPrefix(got.NewCode, wantPrefix) {
		t.Fatalf("服务区设备的主码 = %q, want 前缀 %q", got.NewCode, wantPrefix)
	}
	if got.NewCode != wantPrefix+"0001" {
		t.Errorf("服务区设备的主码 = %q, want %q（首台取 0001）", got.NewCode, wantPrefix+"0001")
	}
	if !provinceRe.MatchString(got.NewCode) {
		t.Errorf("主码 %q 不符合 ProvinceCodePattern %q（XT9 不在并集里的话这批码全是非法）",
			got.NewCode, ProvinceCodePattern)
	}
	if !ValidateProvinceCode(got.NewCode) {
		t.Errorf("ValidateProvinceCode(%q) = false, want true", got.NewCode)
	}

	// ③ 摘要侧对齐：号段汇总归到 XT9- 那一组，未映射清单里只剩表外类型。
	if counts := CountPlanByPrefix(plan); len(counts) != 1 ||
		counts[0].Key != wantPrefix || counts[0].Count != 1 || counts[0].Range != "0001-0001" {
		t.Errorf("by_prefix = %+v, want 单组 %s 1 (0001-0001)", counts, wantPrefix)
	}
	_, unmapped := CountResourcesByType(rows)
	if len(unmapped) != 2 || unmapped[0] != "custom_type" || unmapped[1] != "service_area_devices" {
		t.Errorf("unmapped_types = %v, want 升序 [custom_type service_area_devices]（不含 service_area_device）",
			unmapped)
	}
}
