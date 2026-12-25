package mechops

// ---------------------------------------------------------------------------
// r8 / C2（docs/21 §4）的**独立 QA 复核** —— 纯逻辑一半（本机可跑、不碰 DB）
//
// 这个文件是 QA 侧独立写的验收断言，不复用工程师 code_restage_test.go 的辅助
// 函数、不照抄它的用例表：辅助函数全部 `qaR8` 前缀，期望值从 docs/21 §3.4 /
// §4.3 与 docs/23 §9.2 的契约值独立推导一遍，用来交叉验证"实现与文档一致"。
//
// 覆盖（对应验收单要求的 a~e）：
//
//	a) 映射正确性：站点 → AZ 位置码 → 新主码（前缀按字段值取，不写死）
//	b) 已达标（AZ 位置段）→ skippedExisting，且它的号仍占位（不回收）
//	c) 无站点映射 → skippedNoMapping；缺必需元数据 → skippedMissing（含优先级）
//	d) 同前缀顺延不撞、跨前缀互不干扰、旧号/已达标行的号不被复用
//	e) isTarget 判据（`AZ\d{4}` 才算达标）与"目标形态 ⊆ 并集"的并集关系
//	f) 47 形态的聚合骨架（total 150 / planned 133 / skippedMissing 17 / …）
//	g) 规划是纯函数：不改入参、按 id 升序、与传入顺序无关
//	h) 摘要字段名与顺序（docs/23 §9.2 K4 逐字）
// ---------------------------------------------------------------------------

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// qaR8SiteAZ 是 docs/21 §3.4（Q-03 定稿）的 12 站点 → **6 个** AZ 码映射。
//
// 这里逐条抄文档而不是抄工程师的测试数据：两边若有一处不同，就说明"文档/实现"
// 漂了 —— 那正是 QA 要抓的。
func qaR8SiteAZ() map[string]string {
	return map[string]string{
		"ACC-A-SITE-MOC":   "AZ0199", // 管理处-其他位置（1 站）
		"ACC-A-SITE-LN01":  "AZ0351", // 收费车道-入口（1 站，Q-03 默认取入口）
		"ACC-A-SITE-CAB01": "AZ0519", // 隧道-机房（1 站）
		"ACC-A-SITE-ST01":  "AZ0399", // 收费站-其他位置（2 站）
		"ACC-D-CROSS-B1":   "AZ0399",
		"ACC-A-SITE-TN01":  "AZ0599", // 隧道-其他位置（4 站，Q-02 已答共码）
		"ACC-B-TUN1":       "AZ0599",
		"ACC-C-SITE-01":    "AZ0599",
		"ACC-1216-TUN":     "AZ0599",
		"ACC-A-SITE-STK01": "AZ0499", // 道路干线-其他位置（3 站）
		"ACC-B-SEC1":       "AZ0499",
		"ACC-1216-SEC":     "AZ0499",
	}
}

// qaR8Sites 返回 12 个站点码（固定顺序，便于复现）。
func qaR8Sites() []string {
	return []string{
		"ACC-A-SITE-MOC", "ACC-A-SITE-LN01", "ACC-A-SITE-CAB01", "ACC-A-SITE-ST01",
		"ACC-D-CROSS-B1", "ACC-A-SITE-TN01", "ACC-B-TUN1", "ACC-C-SITE-01",
		"ACC-1216-TUN", "ACC-A-SITE-STK01", "ACC-B-SEC1", "ACC-1216-SEC",
	}
}

// qaR8PosOf 是"行 → 目标位置码"的查表闭包（与 CLI 的 restagePositionOf 同义：
// **只查站点映射表**，绝不读行上的 equip_position_code）。
func qaR8PosOf(m map[string]string) func(*mechops.Resource) (string, string) {
	return func(r *mechops.Resource) (string, string) {
		if r == nil {
			return "", RestageReasonNoMapping
		}
		az, ok := m[strings.ToUpper(strings.TrimSpace(r.SiteCode))]
		if !ok || az == "" {
			return "", RestageReasonNoMapping
		}
		return az, ""
	}
}

// qaR8Sys 把 resource_type 映射成系统码（与 CLI 传的 systemOf 同源）。
func qaR8Sys(r *mechops.Resource) string {
	if r == nil {
		return ""
	}
	return SystemCodeOfResourceType(r.ResourceType)
}

// qaR8Row 造一行存量资源（位置段是旧站点码形态）。
func qaR8Row(id uint64, rt, site, equ, pos, code string) *mechops.Resource {
	return &mechops.Resource{
		ID: id, Dom: "dom:1", Name: "QA 设备", ResourceType: rt, SiteCode: site,
		EquipNameCode: equ, EquipPositionCode: pos, ResourceCode: code,
	}
}

// qaR8Plan 用 docs/21 §3.4 的映射跑一遍规划（isTarget 传 nil = 用 biz 默认判据）。
func qaR8Plan(rows []*mechops.Resource) ([]PositionRestagePlanRow, int, int, int) {
	return PlanPositionRestage(rows, qaR8Sys, qaR8PosOf(qaR8SiteAZ()), nil)
}

// qaR8ByID 按 id 取计划行（读起来比下标好懂）。
func qaR8ByID(t *testing.T, plan []PositionRestagePlanRow, id uint64) PositionRestagePlanRow {
	t.Helper()
	for _, p := range plan {
		if p.ResourceID == id {
			return p
		}
	}
	t.Fatalf("计划里没有 id=%d（计划共 %d 行）", id, len(plan))
	return PositionRestagePlanRow{}
}

// TestQAR8RestageMappingUsesRowFields（a）：新主码的前缀**取自行上的字段**
// （系统码来自 resource_type、设备码来自 equip_name_code），位置段来自站点映射。
//
// 三组前缀各不相同 → 一起证明"新码不是写死的固定串"。
func TestQAR8RestageMappingUsesRowFields(t *testing.T) {
	cases := []struct {
		name    string
		rt      string
		site    string
		equ     string
		oldCode string
		wantPos string
		wantNew string
	}{
		{"车道设备 → XT2", "lane_device", "ACC-A-SITE-LN01", "SB158",
			"XT2-SB158-ACC-A-SITE-LN01-0007", "AZ0351", "XT2-SB158-AZ0351-0001"},
		{"摄像机 → XT1（同站点、不同系统/设备码）", "camera", "ACC-A-SITE-LN01", "SB006",
			"XT1-SB006-ACC-A-SITE-LN01-0001", "AZ0351", "XT1-SB006-AZ0351-0001"},
		{"隧道机电 → XT5", "tunnel_device", "ACC-1216-TUN", "SB010",
			"XT5-SB010-ACC-1216-TUN-0004", "AZ0599", "XT5-SB010-AZ0599-0001"},
		{"机房环境 → XT9", "datacenter_env", "ACC-A-SITE-CAB01", "SB005",
			"XT9-SB005-ACC-A-SITE-CAB01-0002", "AZ0519", "XT9-SB005-AZ0519-0001"},
	}
	for i, c := range cases {
		id := uint64(i + 1)
		rows := []*mechops.Resource{qaR8Row(id, c.rt, c.site, c.equ, c.site, c.oldCode)}
		plan, existing, missing, noMap := qaR8Plan(rows)
		if existing != 0 || missing != 0 || noMap != 0 {
			t.Fatalf("%s：skippedExisting/Missing/NoMapping = %d/%d/%d, want 0/0/0",
				c.name, existing, missing, noMap)
		}
		p := qaR8ByID(t, plan, id)
		if p.NewPositionCode != c.wantPos {
			t.Errorf("%s：new_position_code = %q, want %q", c.name, p.NewPositionCode, c.wantPos)
		}
		if p.NewCode != c.wantNew {
			t.Errorf("%s：new_code = %q, want %q", c.name, p.NewCode, c.wantNew)
		}
		// 旧码/旧位置码要原样带出（回滚与两列 CAS 的谓词全靠它们）。
		if p.OldCode != c.oldCode || p.OldPositionCode != c.site {
			t.Errorf("%s：old_code/old_position = %q / %q, want 原样 %q / %q",
				c.name, p.OldCode, p.OldPositionCode, c.oldCode, c.site)
		}
		// 新码必须同时过并集与目标两条正则（并集是超集，掉数就是 bug）。
		if !ValidateProvinceCode(p.NewCode) {
			t.Errorf("%s：%q 过不了并集 ProvinceCodePattern", c.name, p.NewCode)
		}
		if !IsPositionRestageTarget(p.NewCode) {
			t.Errorf("%s：%q 过不了目标判据 IsPositionRestageTarget", c.name, p.NewCode)
		}
		// 位置段换了，站点码就不该再出现在新码里（含 "-" 的站点码也是整段替换）。
		if strings.Contains(p.NewCode, c.site) {
			t.Errorf("%s：新码 %q 里还嵌着站点码 %q（位置段没换掉）", c.name, p.NewCode, c.site)
		}
	}
}

// TestQAR8RestageSkipsAlreadyTargetAndKeepsItsSeq（b + d）：已达标行使
// skippedExisting（不进改动计划），但它占的号**不回收** —— 同前缀的下一个号要顺延。
func TestQAR8RestageSkipsAlreadyTargetAndKeepsItsSeq(t *testing.T) {
	rows := []*mechops.Resource{
		// 已达标：位置段已是 AZ0351，seq=0005。
		qaR8Row(1, "lane_device", "ACC-A-SITE-LN01", "SB158", "AZ0351",
			"XT2-SB158-AZ0351-0005"),
		// 同站点（→ 同 AZ0351、同前缀）但位置段还是站点码 → 要重赋，从 0006 起。
		qaR8Row(2, "lane_device", "ACC-A-SITE-LN01", "SB158", "ACC-A-SITE-LN01",
			"XT2-SB158-ACC-A-SITE-LN01-0004"),
	}
	plan, existing, missing, noMap := qaR8Plan(rows)
	if existing != 1 || missing != 0 || noMap != 0 {
		t.Fatalf("skippedExisting/Missing/NoMapping = %d/%d/%d, want 1/0/0", existing, missing, noMap)
	}
	if len(plan) != len(rows) {
		t.Fatalf("计划行数 = %d, want %d（跳过行也要在计划里：dry-run CSV 行数 = total）",
			len(plan), len(rows))
	}
	done := qaR8ByID(t, plan, 1)
	if !done.Skip || done.Reason != RestageReasonAlreadyTarget {
		t.Errorf("id=1：skip=%v reason=%q, want skip=true / reason=%q",
			done.Skip, done.Reason, RestageReasonAlreadyTarget)
	}
	if done.NewCode != "" || done.NewPositionCode != "" {
		t.Errorf("id=1 已达标却拿到了新码 %q / %q（重跑会重复改）", done.NewCode, done.NewPositionCode)
	}
	next := qaR8ByID(t, plan, 2)
	if next.Skip {
		t.Fatalf("id=2 不该被跳过：%+v", next)
	}
	if next.NewCode != "XT2-SB158-AZ0351-0006" {
		t.Errorf("id=2 的新码 = %q, want XT2-SB158-AZ0351-0006（0005 已被已达标行占住，不许回收）",
			next.NewCode)
	}
}

// TestQAR8RestageSkipBucketsAndPrecedence（c）：三个跳过桶各自的入口，以及
// "缺元数据判在映射之前"的优先级（否则 17 行会跑到 skippedNoMapping 桶里）。
func TestQAR8RestageSkipBucketsAndPrecedence(t *testing.T) {
	rows := []*mechops.Resource{
		// 站点不在映射表（其他字段都齐全）→ skippedNoMapping。
		qaR8Row(1, "tunnel_device", "ST-C01", "SB010", "ST-C01", "XT5-SB010-ST-C01-0001"),
		// 站点码为空 → 同样拿不到映射（不猜值）。
		qaR8Row(2, "tunnel_device", "", "SB010", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0002"),
		// 缺 equ_name 段 → skippedMissing。
		qaR8Row(3, "tunnel_device", "ACC-1216-TUN", "", "ACC-1216-TUN", "FAN-003"),
		// 资源类型映射不到系统码 → skippedMissing。
		qaR8Row(4, "acc_door", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004"),
		// 旧位置码为空（两列 CAS 的谓词缺一半）→ skippedMissing。
		qaR8Row(5, "tunnel_device", "ACC-A-SITE-TN01", "SB010", "", "XT5-SB010-ACC-A-SITE-TN01-0005"),
		// 同时缺 equ_name **且** 站点无映射 → 必须落 skippedMissing（元数据判在映射之前）。
		qaR8Row(6, "tunnel_device", "ACC-UNKNOWN-SITE", "", "", "FAN-006"),
		// 正常对照行：三个桶都不该收它。
		qaR8Row(7, "tunnel_device", "ACC-B-TUN1", "SB010", "ACC-B-TUN1", "XT5-SB010-ACC-B-TUN1-0007"),
	}
	plan, existing, missing, noMap := qaR8Plan(rows)
	if existing != 0 {
		t.Fatalf("skippedExisting = %d, want 0（这批没有已达标行）", existing)
	}
	if missing != 4 {
		t.Errorf("skippedMissing = %d, want 4（id=3/4/5/6：缺 equ_name、表外类型、缺旧位置码、双缺）", missing)
	}
	if noMap != 2 {
		t.Errorf("skippedNoMapping = %d, want 2（id=1/2：站点不在表里 / 站点码为空）", noMap)
	}
	want := map[uint64]string{
		1: RestageReasonNoMapping,
		2: RestageReasonNoMapping,
		3: RestageReasonMissingMeta,
		4: RestageReasonMissingMeta,
		5: RestageReasonMissingMeta,
		6: RestageReasonMissingMeta, // 优先级：缺段优先于无映射
	}
	for id, reason := range want {
		p := qaR8ByID(t, plan, id)
		if !p.Skip || p.Reason != reason {
			t.Errorf("id=%d：skip=%v reason=%q, want skip=true / %q", id, p.Skip, p.Reason, reason)
		}
		if p.NewCode != "" || p.NewPositionCode != "" {
			t.Errorf("id=%d 被跳过却带出了新码 %q / %q", id, p.NewCode, p.NewPositionCode)
		}
	}
	if good := qaR8ByID(t, plan, 7); good.Skip {
		t.Errorf("对照行 id=7 被误跳过：%+v", good)
	}
	// posOf 明确说 missing_meta 时，桶要跟着落到 skippedMissing（reason 驱动桶）。
	_, _, m2, n2 := PlanPositionRestage(
		[]*mechops.Resource{qaR8Row(9, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "OLD-9")},
		qaR8Sys,
		func(*mechops.Resource) (string, string) { return "", RestageReasonMissingMeta },
		nil)
	if m2 != 1 || n2 != 0 {
		t.Errorf("posOf=missing_meta：skippedMissing/NoMapping = %d/%d, want 1/0", m2, n2)
	}
	// 第三方乱值必须被归进闭集（不能出现第 5 个 reason 词）。
	_, _, m3, n3 := PlanPositionRestage(
		[]*mechops.Resource{qaR8Row(10, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "OLD-10")},
		qaR8Sys,
		func(*mechops.Resource) (string, string) { return "", "qa_made_up_reason" },
		nil)
	if m3 != 0 || n3 != 1 {
		t.Errorf("乱值 reason：skippedMissing/NoMapping = %d/%d, want 0/1", m3, n3)
	}
}

// TestQAR8RestageSequencePerPrefixIndependent（d）：同前缀顺延、跨前缀互不干扰、
// 旧号（旧形态主码占的号段）同样不被复用。
func TestQAR8RestageSequencePerPrefixIndependent(t *testing.T) {
	rows := []*mechops.Resource{
		// 旧形态码占了 XT5-SB010-ACC-1216-TUN-0009：那个前缀的号不回收，但不影响 AZ 前缀。
		qaR8Row(1, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0009"),
		// 三个共用 AZ0599 的隧道站（XT5-SB010-AZ0599-*）→ 0001/0002/0003。
		qaR8Row(2, "tunnel_device", "ACC-B-TUN1", "SB010", "ACC-B-TUN1", "XT5-SB010-ACC-B-TUN1-0002"),
		qaR8Row(3, "tunnel_device", "ACC-C-SITE-01", "SB010", "ACC-C-SITE-01", "XT5-SB010-ACC-C-SITE-01-0003"),
		// 另一个 AZ 码（AZ0351）的号段必须自己从 0001 起（跨前缀互不干扰）。
		qaR8Row(4, "lane_device", "ACC-A-SITE-LN01", "SB158", "ACC-A-SITE-LN01", "XT2-SB158-ACC-A-SITE-LN01-0004"),
		// 同 AZ 码但不同系统码 → 前缀不同 → 也从 0001 起。
		qaR8Row(5, "camera", "ACC-A-SITE-LN01", "SB006", "ACC-A-SITE-LN01", "XT1-SB006-ACC-A-SITE-LN01-0005"),
		// 同前缀第四行 → AZ0599 的 0004。
		qaR8Row(6, "tunnel_device", "ACC-A-SITE-TN01", "SB010", "ACC-A-SITE-TN01", "XT5-SB010-ACC-A-SITE-TN01-0006"),
	}
	plan, existing, missing, noMap := qaR8Plan(rows)
	if existing != 0 || missing != 0 || noMap != 0 {
		t.Fatalf("skippedExisting/Missing/NoMapping = %d/%d/%d, want 0/0/0", existing, missing, noMap)
	}
	wantCode := map[uint64]string{
		1: "XT5-SB010-AZ0599-0001",
		2: "XT5-SB010-AZ0599-0002",
		3: "XT5-SB010-AZ0599-0003",
		4: "XT2-SB158-AZ0351-0001",
		5: "XT1-SB006-AZ0351-0001",
		6: "XT5-SB010-AZ0599-0004",
	}
	seen := map[string]uint64{}
	for id, want := range wantCode {
		p := qaR8ByID(t, plan, id)
		if p.NewCode != want {
			t.Errorf("id=%d：new_code = %q, want %q", id, p.NewCode, want)
		}
		if prev, dup := seen[p.NewCode]; dup {
			t.Errorf("新码 %q 重复（id=%d 与 id=%d）—— 取号没顺延", p.NewCode, prev, id)
		}
		seen[p.NewCode] = id
	}
	// 六个新码两两不同、且没有任何一个等于任何一行现有的旧码。
	for _, p := range plan {
		for _, r := range rows {
			if p.NewCode != "" && p.NewCode == r.ResourceCode {
				t.Errorf("id=%d 的新码 %q 与 id=%d 的现有码撞了（旧号段被复用）",
					p.ResourceID, p.NewCode, r.ID)
			}
		}
	}
	// by_prefix 的号段应按前缀各自独立（AZ0599 0001-0004 / AZ0351 各 0001-0001）。
	got := CountRestageByPrefix(plan)
	byKey := map[string]RecodeCount{}
	for _, c := range got {
		byKey[c.Key] = c
	}
	for key, want := range map[string]struct {
		count int
		rng   string
	}{
		"XT5-SB010-AZ0599-": {4, "0001-0004"},
		"XT2-SB158-AZ0351-": {1, "0001-0001"},
		"XT1-SB006-AZ0351-": {1, "0001-0001"},
	} {
		c, ok := byKey[key]
		if !ok {
			t.Errorf("by_prefix 里没有 %q：%v", key, got)
			continue
		}
		if c.Count != want.count || c.Range != want.rng {
			t.Errorf("by_prefix[%s] = %d (%s), want %d (%s)", key, c.Count, c.Range, want.count, want.rng)
		}
	}
	if len(got) != 3 {
		t.Errorf("by_prefix 有 %d 个前缀, want 3：%v", len(got), got)
	}
}

// TestQAR8RestageIsTargetVerdict（e）：`isTarget` 只认"并集合法 && 位置段是
// `AZ` + 4 位数字"；目标形态是并集的**子集**。
func TestQAR8RestageIsTargetVerdict(t *testing.T) {
	cases := []struct {
		code string
		want bool
		why  string
	}{
		{"XT1-SB006-AZ0351-0001", true, "Q-03 的 6 个码形态"},
		{"XT2-SB158-AZ0519-0001", true, ""},
		{"XT5-SB010-AZ0599-9999", true, "seq 上界也合法"},
		{"XT9-SB180-AZ0199-0001", true, "XT9（其他）也在并集里"},
		// 形态合法、但不在 Q-03 落地的 6 个码里：isTarget 是**形态**判据，不是
		// 字典成员判据（AZ 值由 --site-az-map 决定，见 docs/21 §4.2「不写死」）。
		{"XT2-SB158-AZ0352-0001", true, "AZ0352 不落，但形态本身合法"},
		// 47 现网形态：位置段是站点码 → 不是目标（这正是 C2 要换掉的）。
		{"XT5-SB010-ACC-1216-TUN-0004", false, "含 - 的站点码位置段"},
		{"XT2-SB158-ACC-A-SITE-LN01-0007", false, ""},
		{"XT2-SB158-acc-a-site-ln01-0003", false, "小写站点码位置段"},
		{"XT5-SB010-ST-T01-0001", false, "ST-* 演示基线形态"},
		// 位数不对：3 / 5 / 6 / 8 位都不是目标（Q-01 定稿 = 4 位）。
		{"XT1-SB006-AZ035-0001", false, "3 位"},
		{"XT1-SB006-AZ03511-0001", false, "5 位"},
		{"XT1-SB006-AZ035100-0001", false, "6 位数字"},
		{"XT1-SB006-AZ011401-0001", false, "8 字符（Q-01 前的错口径）"},
		{"XT1-SB006-az0351-0001", false, "小写 az"},
		// 并集本身不成立 → 一律不是目标（判据第一半）。
		{"XT1-SB006-AZ0351-00010", false, "seq 不是 4 位"},
		{"XT7-SB006-AZ0351-0001", false, "系统码 XT7 不在闭集"},
		{"XT1-SB06-AZ0351-0001", false, "设备码不是 SB+3 位"},
		{"PENDING-REQ-0001-01", false, "待赋码占位"},
		{"", false, "空串"},
		{"XT1-SB006-AZ0351-0001 ", true, "尾部空白 trim 后合法"},
	}
	azig6 := regexp.MustCompile(ProvinceCodeAzig6Pattern)
	for _, c := range cases {
		if got := IsPositionRestageTarget(c.code); got != c.want {
			t.Errorf("IsPositionRestageTarget(%q) = %v, want %v（%s）", c.code, got, c.want, c.why)
		}
		// 并集关系：任何被判"已达标"的码必须同时是并集合法码（目标 ⊆ 并集）。
		if c.want && !ValidateProvinceCode(c.code) {
			t.Errorf("%q 被判达标却不是并集合法码（目标形态不是并集的子集）", c.code)
		}
		// 与 ProvinceCodeAzig6Pattern 同源：被判达标的码必须命中 Azig6 正则。
		if c.want && !azig6.MatchString(strings.TrimSpace(c.code)) {
			t.Errorf("%q 被判达标却不命中 ProvinceCodeAzig6Pattern（两处口径漂了）", c.code)
		}
	}
	// 位置码形态判据本身（CLI 校验 --site-az-map 用的就是它）。
	for pos, want := range map[string]bool{
		"AZ0199": true, "AZ0351": true, "AZ0399": true, "AZ0499": true,
		"AZ0519": true, "AZ0599": true,
		"AZ0352": true, // 形态合法（只是业务上不落）
		"AZ035":  false, "AZ03511": false, "AZ011401": false,
		"az0599": false, "ACC-1216-TUN": false, "ST-T01": false,
		"": false, "   ": false, "AZ 0599": false,
	} {
		if got := IsAzigPositionCode(pos); got != want {
			t.Errorf("IsAzigPositionCode(%q) = %v, want %v", pos, got, want)
		}
	}
}

// TestQAR8RestageSixAZCodesCoverTwelveSites（a/e）：12 站点逐条映射，聚合到
// **6 个** AZ 码，站点数分布 1/1/1/2/4/3 = 12，且 AZ0352 一个都不出现。
func TestQAR8RestageSixAZCodesCoverTwelveSites(t *testing.T) {
	siteAZ := qaR8SiteAZ()
	if len(siteAZ) != 12 {
		t.Fatalf("映射表 = %d 条站点, want 12（docs/21 §3.4）", len(siteAZ))
	}
	sites := qaR8Sites()
	rows := make([]*mechops.Resource, 0, len(sites))
	for i, site := range sites {
		if _, ok := siteAZ[site]; !ok {
			t.Fatalf("站点 %q 不在 Q-03 映射里（12 站点必须全覆盖）", site)
		}
		rows = append(rows, qaR8Row(uint64(i+1), "tunnel_device", site, "SB010", site,
			fmt.Sprintf("XT5-SB010-%s-%04d", site, i+1)))
	}
	plan, existing, missing, noMap := qaR8Plan(rows)
	if existing != 0 || missing != 0 || noMap != 0 {
		t.Fatalf("skippedExisting/Missing/NoMapping = %d/%d/%d, want 0/0/0", existing, missing, noMap)
	}
	azCount := map[string]int{}
	for _, p := range plan {
		if p.Skip {
			t.Fatalf("id=%d 被跳过了：%+v", p.ResourceID, p)
		}
		if p.NewPositionCode != siteAZ[p.SiteCode] {
			t.Errorf("id=%d site=%s：new_position_code = %q, want %q（映射）",
				p.ResourceID, p.SiteCode, p.NewPositionCode, siteAZ[p.SiteCode])
		}
		if p.NewPositionCode == "AZ0352" {
			t.Errorf("id=%d 落了 AZ0352（Q-03 明确「AZ0352 不落」）", p.ResourceID)
		}
		if !strings.HasPrefix(p.NewCode, "XT5-SB010-"+p.NewPositionCode+"-") {
			t.Errorf("id=%d：新码 %q 的位置段不是映射给的 %q", p.ResourceID, p.NewCode, p.NewPositionCode)
		}
		azCount[p.NewPositionCode]++
	}
	wantCount := map[string]int{
		"AZ0199": 1, "AZ0351": 1, "AZ0519": 1, "AZ0399": 2, "AZ0599": 4, "AZ0499": 3,
	}
	if len(azCount) != 6 {
		t.Fatalf("落到 %d 个 AZ 码, want 6：%v", len(azCount), azCount)
	}
	for az, want := range wantCount {
		if azCount[az] != want {
			t.Errorf("%s 覆盖 %d 站, want %d（docs/21 §3.4 的站点数分布 1/1/1/2/4/3）",
				az, azCount[az], want)
		}
	}
}

// TestQAR8Restage47ShapeAggregates（f）：47 形态（150 live / 133 有元数据 /
// 17 缺元数据）的聚合骨架 —— 对应 docs/21 §4.3 与 docs/23 §9.2 K4 的预期数字。
//
// 这是"本机唯一能验证 47 预期数字的方式"：真实 47 的 dry-run 要等 r62 镜像，
// 而规划是纯函数，同样形状的输入就该给出同样的桶计数。
func TestQAR8Restage47ShapeAggregates(t *testing.T) {
	const (
		filled  = 133 // 已赋码（T-66b 同批）
		missing = 17  // 缺 equ_name（T-66c 未补码的同集合）
	)
	sites := qaR8Sites()
	siteAZ := qaR8SiteAZ()
	rows := make([]*mechops.Resource, 0, filled+missing)
	expectedByAZ := map[string]int{}
	for i := 0; i < filled; i++ {
		site := sites[i%len(sites)]
		id := uint64(len(rows) + 1)
		rows = append(rows, qaR8Row(id, "tunnel_device", site, "SB010", site,
			fmt.Sprintf("XT5-SB010-%s-%04d", site, i+1)))
		expectedByAZ[siteAZ[site]]++
	}
	for i := 0; i < missing; i++ {
		id := uint64(len(rows) + 1)
		rows = append(rows, qaR8Row(id, "tunnel_device", sites[i%len(sites)], "", "", fmt.Sprintf("FAN-%03d", i+1)))
	}

	plan, existing, miss, noMap := qaR8Plan(rows)
	if len(plan) != filled+missing {
		t.Fatalf("计划行数 = %d, want %d（150 = 133 planned + 17 skipped，CSV 行数 = total）",
			len(plan), filled+missing)
	}
	if existing != 0 {
		t.Errorf("skippedExisting = %d, want 0（C2 前无一行是 AZ 形态）", existing)
	}
	if miss != missing {
		t.Errorf("skippedMissing = %d, want %d（缺元数据的同集合）", miss, missing)
	}
	if noMap != 0 {
		t.Errorf("skippedNoMapping = %d, want 0（12 站点全在映射表里）", noMap)
	}

	// 现有主码集合（新码一个都不许落在里面 —— 旧号不回收）。
	oldCodes := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		if r.ResourceCode != "" {
			oldCodes[r.ResourceCode] = struct{}{}
		}
	}
	planned, skipped := 0, 0
	seen := map[string]uint64{}
	gotByAZ := map[string]int{}
	for i, p := range plan {
		if p.ResourceID != uint64(i+1) {
			t.Fatalf("计划没按 id 升序：第 %d 行的 id=%d", i, p.ResourceID)
		}
		if p.Skip {
			skipped++
			if p.Reason != RestageReasonMissingMeta {
				t.Errorf("id=%d 的 reason = %q, want missing_meta", p.ResourceID, p.Reason)
			}
			if p.NewCode != "" || p.NewPositionCode != "" {
				t.Errorf("id=%d 被跳过却带出了新码 %q / %q", p.ResourceID, p.NewCode, p.NewPositionCode)
			}
			continue
		}
		planned++
		gotByAZ[p.NewPositionCode]++
		if !regexp.MustCompile(ProvinceCodeAzig6Pattern).MatchString(p.NewCode) {
			t.Errorf("id=%d 的新码 %q 不过 Azig6 目标形态", p.ResourceID, p.NewCode)
		}
		if prev, dup := seen[p.NewCode]; dup {
			t.Errorf("新码 %q 重复（id=%d 与 id=%d）—— 47 上 conflicts 会因此 >0",
				p.NewCode, prev, p.ResourceID)
		}
		seen[p.NewCode] = p.ResourceID
		// 新码不得等于任何一行的现有主码（旧号不回收）。
		if _, taken := oldCodes[p.NewCode]; taken {
			t.Errorf("id=%d 的新码 %q 与某行现有主码同名（旧号段被复用）", p.ResourceID, p.NewCode)
		}
	}
	if planned != filled {
		t.Errorf("planned = %d, want %d", planned, filled)
	}
	if skipped != missing {
		t.Errorf("skipped 行数 = %d, want %d", skipped, missing)
	}
	if planned+skipped != len(rows) {
		t.Errorf("planned+skipped = %d, want total %d", planned+skipped, len(rows))
	}
	// 每个 AZ 后缀的号段：从 0001 起连续（同前缀顺延）。
	for az, want := range expectedByAZ {
		if gotByAZ[az] != want {
			t.Errorf("%s 拿到 %d 个号, want %d", az, gotByAZ[az], want)
		}
	}
	prefixes := CountRestageByPrefix(plan)
	if len(prefixes) != 6 {
		t.Fatalf("by_prefix 有 %d 个前缀, want 6：%v", len(prefixes), prefixes)
	}
	sum := 0
	for _, c := range prefixes {
		sum += c.Count
		if want := fmt.Sprintf("0001-%04d", c.Count); c.Range != want {
			t.Errorf("by_prefix[%s] 的号段 = %q, want %q（从 0001 连续）", c.Key, c.Range, want)
		}
	}
	if sum != filled {
		t.Errorf("by_prefix 计数之和 = %d, want %d", sum, filled)
	}
}

// TestQAR8RestagePlanIsPureAndDoesNotMutateRows（g）：规划不改入参（含行上的
// 每一列），且取号与传入顺序无关。
func TestQAR8RestagePlanIsPureAndDoesNotMutateRows(t *testing.T) {
	rows := []*mechops.Resource{
		qaR8Row(3, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0003"),
		qaR8Row(1, "tunnel_device", "ACC-B-TUN1", "SB010", "ACC-B-TUN1", "XT5-SB010-ACC-B-TUN1-0001"),
		qaR8Row(2, "lane_device", "ACC-A-SITE-LN01", "SB158", "ACC-A-SITE-LN01", "XT2-SB158-ACC-A-SITE-LN01-0002"),
	}
	type snap struct {
		code, site, equ, pos, rt, dom, name string
	}
	before := make([]snap, 0, len(rows))
	for _, r := range rows {
		before = append(before, snap{r.ResourceCode, r.SiteCode, r.EquipNameCode,
			r.EquipPositionCode, r.ResourceType, r.Dom, r.Name})
	}

	forward, _, _, _ := qaR8Plan(rows)
	for i, r := range rows {
		after := snap{r.ResourceCode, r.SiteCode, r.EquipNameCode,
			r.EquipPositionCode, r.ResourceType, r.Dom, r.Name}
		if after != before[i] {
			t.Errorf("id=%d 的入参行被规划改动了：%+v → %+v（规划必须是纯函数）",
				r.ID, before[i], after)
		}
	}

	// 倒序传入 → 计划仍按 id 升序、且每个 id 拿到的新码逐字相同。
	reversed := []*mechops.Resource{rows[1], rows[2], rows[0]}
	back, _, _, _ := qaR8Plan(reversed)
	if len(back) != len(forward) {
		t.Fatalf("两种传入顺序的计划行数不同：%d vs %d", len(back), len(forward))
	}
	for i := range forward {
		if forward[i].ResourceID != back[i].ResourceID || forward[i].NewCode != back[i].NewCode {
			t.Fatalf("第 %d 行随传入顺序变了：%+v vs %+v（取号必须按 id 升序）",
				i, forward[i], back[i])
		}
	}
	for i, want := range []string{
		"XT5-SB010-AZ0599-0001", // id=1（ACC-B-TUN1）
		"XT2-SB158-AZ0351-0001", // id=2
		"XT5-SB010-AZ0599-0002", // id=3
	} {
		if forward[i].NewCode != want {
			t.Errorf("第 %d 行（id=%d）新码 = %q, want %q", i, forward[i].ResourceID, forward[i].NewCode, want)
		}
	}
}

// TestQAR8RestageKeepsRawOldPositionForCAS（h/边界）：`old_position_code` 与
// `site_code` **原样**进计划（前者要逐字节进 CAS 谓词），而形态校验走归一后的副本。
//
// 这条是两列 CAS 的命门：如果规划把旧位置码 trim/大写后再去当谓词，库里大小写
// 或空白不同的行会全部 cas_miss（47 的 133 行全落空 = 退出码 2）。
func TestQAR8RestageKeepsRawOldPositionForCAS(t *testing.T) {
	raw := " acc-a-site-ln01 " // 首尾空白 + 小写
	rows := []*mechops.Resource{{
		ID: 1, Dom: "dom:1", Name: "QA 设备", ResourceType: "lane_device",
		SiteCode: " acc-a-site-ln01 ", // 站点码带空白/小写 → 查表要归一
		// 设备码小写 → 新码前缀必须回大写（否则过不了 Azig6 的 `SB\d{3}`）
		EquipNameCode: "sb158", EquipPositionCode: raw,
		ResourceCode: "XT2-SB158-acc-a-site-ln01-0003",
	}}
	plan, existing, missing, noMap := qaR8Plan(rows)
	if existing != 0 || missing != 0 || noMap != 0 {
		t.Fatalf("skippedExisting/Missing/NoMapping = %d/%d/%d, want 0/0/0（归一后都该合格）",
			existing, missing, noMap)
	}
	p := qaR8ByID(t, plan, 1)
	if p.Skip {
		t.Fatalf("id=1 被跳过了：%+v", p)
	}
	if p.OldPositionCode != raw {
		t.Errorf("old_position_code = %q, want **逐字节原样** %q（它要进 CAS 谓词）", p.OldPositionCode, raw)
	}
	if p.OldCode != "XT2-SB158-acc-a-site-ln01-0003" {
		t.Errorf("old_code = %q, want 原样（CAS 谓词 + 回滚依据）", p.OldCode)
	}
	if p.SiteCode != "acc-a-site-ln01" {
		t.Errorf("site_code = %q, want trim 后原样 \"acc-a-site-ln01\"（CSV 要回显台账取值）",
			p.SiteCode)
	}
	if p.NewPositionCode != "AZ0351" {
		t.Errorf("new_position_code = %q, want AZ0351（站点码归一后查表）", p.NewPositionCode)
	}
	if p.NewCode != "XT2-SB158-AZ0351-0001" {
		t.Errorf("new_code = %q, want XT2-SB158-AZ0351-0001（前缀取自字段且回大写）", p.NewCode)
	}
	if !regexp.MustCompile(ProvinceCodeAzig6Pattern).MatchString(p.NewCode) {
		t.Errorf("新码 %q 不过 Azig6（小写设备码没被归一进前缀）", p.NewCode)
	}
}

// TestQAR8RestageSummaryContractLine（h）：摘要那行数字的字段名与顺序是
// docs/23 §9.2 K4 的契约（47 的 dry-run 结论就是照这行核的）。
func TestQAR8RestageSummaryContractLine(t *testing.T) {
	out := FormatRestageSummary(RestagePlanSummary{
		Mode: "dry-run", Total: 150, Planned: 133, Applied: 0,
		SkippedExisting: 0, SkippedMissing: 17, SkippedNoMapping: 0, Conflicts: 0,
	})
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("摘要少于 2 行：\n%s", out)
	}
	if lines[0] != "restage-province-codes: dry-run" {
		t.Errorf("摘要首行 = %q, want restage-province-codes: dry-run", lines[0])
	}
	const wantLine = "total=150 planned=133 applied=0 skippedExisting=0 " +
		"skippedMissing=17 skippedNoMapping=0 conflicts=0"
	if lines[1] != wantLine {
		t.Errorf("摘要第 2 行 = %q,\n                    want %q（顺序即契约）", lines[1], wantLine)
	}
	// 七个字段逐个在场（防"合并了两个字段"这类静默改动）。
	for _, key := range []string{
		"total=", "planned=", "applied=", "skippedExisting=", "skippedMissing=",
		"skippedNoMapping=", "conflicts=",
	} {
		if !strings.Contains(lines[1], key) {
			t.Errorf("摘要第 2 行缺字段 %q：%s", key, lines[1])
		}
	}
	// 段名逐个在场（by_prefix / by_resource_type / unmapped_types / sample / out）。
	for _, section := range []string{"by_prefix:", "by_resource_type:", "unmapped_types:", "sample (first 0):"} {
		if !strings.Contains(out, section) {
			t.Errorf("摘要缺段落 %q：\n%s", section, out)
		}
	}
	// Mode 为空回落 dry-run；apply 档首行必须与 dry-run 不同（否则两次运行分不出哪次写了库）。
	if !strings.HasPrefix(FormatRestageSummary(RestagePlanSummary{}), "restage-province-codes: dry-run\n") {
		t.Error("空 Mode 该回落成 dry-run")
	}
	if got := FormatRestageSummary(RestagePlanSummary{Mode: "apply"}); !strings.HasPrefix(got, "restage-province-codes: apply\n") {
		t.Errorf("apply 档首行 = %q", strings.SplitN(got, "\n", 2)[0])
	}
	// 摘要里不能有时间戳（否则两次 dry-run 没法直接 diff，docs/21 §4.4）。
	if regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}`).MatchString(out) {
		t.Errorf("摘要里出现了时间戳（两次 dry-run 就无法直接 diff）：\n%s", out)
	}
}
