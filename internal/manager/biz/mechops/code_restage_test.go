package mechops

// ---------------------------------------------------------------------------
// C2（docs/21 §4）的**纯逻辑**验证（本机可跑，不碰 DB）
//
// 这一组钉住三件事：
//
//	① 目标判据（docs/21 §7 的 TestAzigPositionPattern）：`AZ0114`/`AZ0599` 合法，
//	   `AZ011401`（8 字符）与 `ACC-1216-TUN` 非法；且 `IsPositionRestageTarget`
//	   与 `ProvinceCodeAzig6Pattern` 必须同源（改一处没改另一处 → 这里红）
//	② 规划的四个桶（planned / skippedExisting / skippedMissing / skippedNoMapping）
//	   与"位置段只来自映射表、绝不回落成行上旧列"这条纪律
//	③ 47 的预期数字骨架：`skippedMissing` 的口径判在映射之前（17 行同集合）、
//	   同前缀顺延不撞、`AZ` 位置段进新码、旧号不回收
// ---------------------------------------------------------------------------

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// restageTestMap 是测试用的站点→AZ 映射（与 docs/21 §3.4 的 6 个码一致）。
func restageTestMap() map[string]string {
	return map[string]string{
		"ACC-A-SITE-MOC":   "AZ0199",
		"ACC-A-SITE-LN01":  "AZ0351",
		"ACC-A-SITE-CAB01": "AZ0519",
		"ACC-A-SITE-ST01":  "AZ0399",
		"ACC-D-CROSS-B1":   "AZ0399",
		"ACC-A-SITE-TN01":  "AZ0599",
		"ACC-B-TUN1":       "AZ0599",
		"ACC-C-SITE-01":    "AZ0599",
		"ACC-1216-TUN":     "AZ0599",
		"ACC-A-SITE-STK01": "AZ0499",
		"ACC-B-SEC1":       "AZ0499",
		"ACC-1216-SEC":     "AZ0499",
	}
}

// restageTestPosOf 造"行 → 位置码"的查表函数（与 CLI 的 restagePositionOf 同形：
// 只查表，**不读** `equip_position_code`）。
func restageTestPosOf(m map[string]string) func(*mechops.Resource) (string, string) {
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

// restageTestRow 造一行"47 形态"的存量资源。
func restageTestRow(id uint64, rt, site, equ, pos, code string) *mechops.Resource {
	return &mechops.Resource{
		ID: id, Dom: "dom:1", Name: "设备", ResourceType: rt, SiteCode: site,
		EquipNameCode: equ, EquipPositionCode: pos, ResourceCode: code,
	}
}

// restageTestPlan 用同一个映射表跑一遍规划（把四个桶一起带回来）。
func restageTestPlan(rows []*mechops.Resource) ([]PositionRestagePlanRow, int, int, int) {
	return PlanPositionRestage(rows,
		func(r *mechops.Resource) string { return SystemCodeOfResourceType(r.ResourceType) },
		restageTestPosOf(restageTestMap()),
		nil)
}

// restageTestRowByID 从计划里按 id 取行（读起来比下标好懂）。
func restageTestRowByID(t *testing.T, plan []PositionRestagePlanRow, id uint64) PositionRestagePlanRow {
	t.Helper()
	for _, p := range plan {
		if p.ResourceID == id {
			return p
		}
	}
	t.Fatalf("计划里没有 id=%d（plan=%d 行）", id, len(plan))
	return PositionRestagePlanRow{}
}

// TestRestageAzigPositionPattern（docs/21 §7 TestAzigPositionPattern）：
// 位置段的目标形态是 `AZ` + **4 位**数字（Q-01，共 6 字符）。
func TestRestageAzigPositionPattern(t *testing.T) {
	cases := []struct {
		pos  string
		want bool
	}{
		{"AZ0114", true},
		{"AZ0399", true},
		{"AZ0599", true},
		{"AZ0199", true},
		{"AZ0351", true},
		{"AZ0519", true},
		{"AZ0499", true},
		// 8 字符（`AZ` + 6 位）是**订正前**的错误形态（Q-01 之前）：必须判假。
		{"AZ011401", false},
		// 站点编码形态（47 的现网值）：判假 —— 它们正是 C2 要换掉的东西。
		{"ACC-1216-TUN", false},
		{"ST-T01", false},
		// 位数不足 / 大小写不符 / 空串 / 多余空白（trim 后为空）。
		{"AZ011", false},
		{"az0599", false},
		{"", false},
		{"   ", false},
		{" AZ0599 ", true}, // 首尾空白 trim 后合法
		{"AZ05999", false},
	}
	for _, c := range cases {
		if got := IsAzigPositionCode(c.pos); got != c.want {
			t.Errorf("IsAzigPositionCode(%q) = %v, want %v", c.pos, got, c.want)
		}
	}
}

// TestRestageAzigPositionPatternMatchesProvinceAzig6：位置段正则与主码的 Azig6
// 正则必须**同源**（改一处没改另一处 → 这里红）。
func TestRestageAzigPositionPatternMatchesProvinceAzig6(t *testing.T) {
	azig6 := regexp.MustCompile(ProvinceCodeAzig6Pattern)
	// 6 个 AZ 码（docs/21 §3.4，Q-03 定稿）逐条：主码必须两边都真。
	for _, az := range []string{"AZ0199", "AZ0351", "AZ0519", "AZ0399", "AZ0599", "AZ0499"} {
		code := "XT1-SB006-" + az + "-0001"
		if !azig6.MatchString(code) {
			t.Fatalf("ProvinceCodeAzig6Pattern 不认 %q（常量与 Q-01 的 4 位口径漂了）", code)
		}
		if !IsPositionRestageTarget(code) {
			t.Errorf("IsPositionRestageTarget(%q) = false, want true", code)
		}
		if !IsAzigPositionCode(az) {
			t.Errorf("IsAzigPositionCode(%q) = false, want true", az)
		}
	}
	// 反例：不是目标形态的主码（旧位置段 / 非并集 / 位数不对 / 占位码）。
	for _, code := range []string{
		"XT5-SB010-ACC-1216-TUN-0004", // 47 现网形态（ACC 站点码）
		"XT5-SB010-ST-T01-0001",       // ST-* 演示基线形态
		"XT1-SB006-AZ05990-0001",      // 位置段 6 位数字（8 字符）
		"XT1-SB006-AZ0599-00010",      // seq 不是 4 位
		"PENDING-REQ-01",              // 待赋码占位
		"",
	} {
		if IsPositionRestageTarget(code) {
			t.Errorf("IsPositionRestageTarget(%q) = true, want false", code)
		}
	}
}

// TestPlanPositionRestage：四个桶 + 取号顺延 + 跳过原因（表驱动）。
func TestPlanPositionRestage(t *testing.T) {
	rows := []*mechops.Resource{
		// ① 已达标（AZ 位置段）：skippedExisting，但它的号要算进 used（顺延起点）。
		restageTestRow(1, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN",
			"XT5-SB010-AZ0599-0007"),
		// ② 同站点同前缀：顺延到 0008（不许从 0001 重号）。
		restageTestRow(2, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN",
			"XT5-SB010-ACC-1216-TUN-0004"),
		// ③ 共用 AZ0599 的另一个隧道站：continue 到 0009（共码是预期的，Q-02）。
		restageTestRow(3, "tunnel_device", "ACC-B-TUN1", "SB010", "ACC-B-TUN1",
			"XT5-SB010-ACC-B-TUN1-0001"),
		// ④ 另一个系统码 + 另一个 AZ 码：XT2-SB158-AZ0351-0001。
		restageTestRow(4, "lane_device", "ACC-A-SITE-LN01", "SB158", "ACC-A-SITE-LN01",
			"XT2-SB158-ACC-A-SITE-LN01-0001"),
		// ⑤ 站点不在映射表（ST-C01 是演示基线站点）→ skippedNoMapping，**不猜值**。
		restageTestRow(5, "tunnel_device", "ST-C01", "SB010", "ACC-1216-TUN",
			"XT5-SB010-ST-C01-0001"),
		// ⑥ 缺 equ_name 段（T-66c 没补上的那 17 行的形状）→ skippedMissing。
		restageTestRow(6, "tunnel_device", "ACC-1216-TUN", "", "",
			"FAN-006"),
		// ⑦ 有 equ_name 但旧位置码空（两列 CAS 的谓词缺一半）→ skippedMissing。
		restageTestRow(7, "tunnel_device", "ACC-C-SITE-01", "SB010", "",
			"XT5-SB010-ACC-C-SITE-01-0005"),
		// ⑧ 表外资源类型（系统码映射不到）→ skippedMissing。
		restageTestRow(8, "custom_type", "ACC-1216-TUN", "SB010", "ACC-1216-TUN",
			"OLD-8"),
	}
	plan, skippedExisting, skippedMissing, skippedNoMapping := restageTestPlan(rows)

	if len(plan) != len(rows) {
		t.Fatalf("计划行数 = %d, want %d（**跳过行也在计划里**：dry-run 的 CSV 行数要等于 total）",
			len(plan), len(rows))
	}
	if skippedExisting != 1 || skippedMissing != 3 || skippedNoMapping != 1 {
		t.Fatalf("skippedExisting=%d skippedMissing=%d skippedNoMapping=%d, want 1/3/1",
			skippedExisting, skippedMissing, skippedNoMapping)
	}

	want := []struct {
		id      uint64
		newPos  string
		newCode string
		skip    bool
		reason  string
	}{
		{1, "", "", true, RestageReasonAlreadyTarget},
		{2, "AZ0599", "XT5-SB010-AZ0599-0008", false, ""},
		{3, "AZ0599", "XT5-SB010-AZ0599-0009", false, ""},
		{4, "AZ0351", "XT2-SB158-AZ0351-0001", false, ""},
		{5, "", "", true, RestageReasonNoMapping},
		{6, "", "", true, RestageReasonMissingMeta},
		{7, "", "", true, RestageReasonMissingMeta},
		{8, "", "", true, RestageReasonMissingMeta},
	}
	for _, w := range want {
		got := restageTestRowByID(t, plan, w.id)
		if got.Skip != w.skip || got.Reason != w.reason {
			t.Errorf("id=%d：skip=%v reason=%q, want skip=%v reason=%q",
				w.id, got.Skip, got.Reason, w.skip, w.reason)
		}
		if got.NewPositionCode != w.newPos || got.NewCode != w.newCode {
			t.Errorf("id=%d：new_pos=%q new_code=%q, want %q / %q",
				w.id, got.NewPositionCode, got.NewCode, w.newPos, w.newCode)
		}
	}
	// 计划必须按 id 升序（与 store 取数顺序一致，两次 dry-run 才好 diff）。
	for i := 1; i < len(plan); i++ {
		if plan[i-1].ResourceID > plan[i].ResourceID {
			t.Fatalf("计划没按 id 升序：%d 在 %d 前面", plan[i-1].ResourceID, plan[i].ResourceID)
		}
	}
	// 旧码/旧位置码要原样带着（回滚要换回它们）。
	if r := restageTestRowByID(t, plan, 2); r.OldCode != "XT5-SB010-ACC-1216-TUN-0004" ||
		r.OldPositionCode != "ACC-1216-TUN" {
		t.Errorf("id=2 的旧值 = %q / %q, want 原样带回", r.OldCode, r.OldPositionCode)
	}
}

// TestPlanPositionRestageDoesNotFallBackToOldPosition：位置段**只来自映射表**。
//
// 站点没有映射时，绝不能回落成行上的 `equip_position_code`（47 那列是 `ACC-*`）
// —— 回落等于把旧形态又写回主码，`isTarget` 永远为假、重跑永远不幂等。
func TestPlanPositionRestageDoesNotFallBackToOldPosition(t *testing.T) {
	// 站点码是旧的 ACC 形态（且行上的位置码也是合法字典码），但**不在**映射表里。
	row := restageTestRow(1, "tunnel_device", "ACC-X-NOT-IN-MAP", "SB010",
		"ACC-1216-TUN", "XT5-SB010-ACC-X-NOT-IN-MAP-0001")
	plan, _, skippedMissing, skippedNoMapping := restageTestPlan([]*mechops.Resource{row})
	if skippedNoMapping != 1 || skippedMissing != 0 {
		t.Fatalf("skippedMissing=%d skippedNoMapping=%d, want 0/1（站点无映射 = 不猜值）",
			skippedMissing, skippedNoMapping)
	}
	p := restageTestRowByID(t, plan, 1)
	if !p.Skip || p.NewCode != "" || p.NewPositionCode != "" {
		t.Errorf("无映射的行不该拿到新码：%+v", p)
	}
	if p.Reason != RestageReasonNoMapping {
		t.Errorf("reason = %q, want %q", p.Reason, RestageReasonNoMapping)
	}
	// 对照组：同一行换个"在映射表里"的站点 → 位置段是映射给的值，**不是**行上旧列。
	row2 := restageTestRow(2, "tunnel_device", "ACC-1216-TUN", "SB010",
		"ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0001")
	plan2, _, _, noMap := restageTestPlan([]*mechops.Resource{row2})
	if noMap != 0 {
		t.Fatalf("对照组 skippedNoMapping = %d, want 0", noMap)
	}
	p2 := restageTestRowByID(t, plan2, 2)
	if p2.NewPositionCode != "AZ0599" {
		t.Errorf("NewPositionCode = %q, want AZ0599（映射值，不是行上旧的 ACC-1216-TUN）",
			p2.NewPositionCode)
	}
	if p2.NewCode != "XT5-SB010-AZ0599-0001" {
		t.Errorf("NewCode = %q, want XT5-SB010-AZ0599-0001", p2.NewCode)
	}
}

// TestPlanPositionRestageCoversSixAZMappings：docs/21 §3.4 的 6 个 AZ 码逐条。
func TestPlanPositionRestageCoversSixAZMappings(t *testing.T) {
	cases := []struct {
		site     string
		rt       string
		equ      string
		wantPos  string
		wantCode string
	}{
		{"ACC-A-SITE-MOC", "server", "SB180", "AZ0199", "XT9-SB180-AZ0199-0001"},
		{"ACC-A-SITE-LN01", "lane_device", "SB158", "AZ0351", "XT2-SB158-AZ0351-0001"},
		{"ACC-A-SITE-CAB01", "datacenter_env", "SB005", "AZ0519", "XT9-SB005-AZ0519-0001"},
		{"ACC-A-SITE-ST01", "lane_device", "SB158", "AZ0399", "XT2-SB158-AZ0399-0001"},
		{"ACC-1216-TUN", "tunnel_device", "SB010", "AZ0599", "XT5-SB010-AZ0599-0001"},
		{"ACC-A-SITE-STK01", "gantry_device", "SB115", "AZ0499", "XT2-SB115-AZ0499-0001"},
	}
	for i, c := range cases {
		row := restageTestRow(uint64(i+1), c.rt, c.site, c.equ, c.site, "OLD-"+c.site)
		plan, _, missing, noMap := restageTestPlan([]*mechops.Resource{row})
		if missing != 0 || noMap != 0 {
			t.Fatalf("%s：skippedMissing=%d skippedNoMapping=%d, want 0/0", c.site, missing, noMap)
		}
		p := restageTestRowByID(t, plan, uint64(i+1))
		if p.NewPositionCode != c.wantPos || p.NewCode != c.wantCode {
			t.Errorf("%s ⇒ pos=%q code=%q, want %q / %q",
				c.site, p.NewPositionCode, p.NewCode, c.wantPos, c.wantCode)
		}
		// AZ 位置段必须真的进了主码，且同时过并集与目标两条正则（docs/21 §7
		// TestPlanPositionRestageKeepsLegacyUnion）—— 并集是超集，掉数就是 bug。
		if !ValidateProvinceCode(p.NewCode) {
			t.Errorf("%q 过不了并集 ProvinceCodePattern", p.NewCode)
		}
		if !IsPositionRestageTarget(p.NewCode) {
			t.Errorf("%q 过不了目标形态 IsPositionRestageTarget", p.NewCode)
		}
	}
}

// TestPlanPositionRestageKeepsLegacyUnion：C2 产出的每个 new_code 必须**同时**
// 过并集与目标两条正则；且新码之间无重复。
func TestPlanPositionRestageKeepsLegacyUnion(t *testing.T) {
	m := restageTestMap()
	rows := make([]*mechops.Resource, 0, 2*len(m))
	id := uint64(0)
	for site := range m {
		for i := 0; i < 2; i++ {
			id++
			rows = append(rows, restageTestRow(id, "tunnel_device", site, "SB010", site,
				"XT5-SB010-"+site+"-000"+string(rune('1'+i))))
		}
	}
	plan, _, _, _ := restageTestPlan(rows)
	seen := map[string]uint64{}
	planned := 0
	for _, p := range plan {
		if p.Skip {
			continue
		}
		planned++
		if !ValidateProvinceCode(p.NewCode) {
			t.Errorf("id=%d 的 %q 过不了并集正则", p.ResourceID, p.NewCode)
		}
		if !IsPositionRestageTarget(p.NewCode) {
			t.Errorf("id=%d 的 %q 过不了目标形态", p.ResourceID, p.NewCode)
		}
		if prev, dup := seen[p.NewCode]; dup {
			t.Errorf("新码 %q 重复（id=%d 与 id=%d）—— 取号没顺延", p.NewCode, prev, p.ResourceID)
		}
		seen[p.NewCode] = p.ResourceID
		// 位置段必须是 AZ 形态，不能是站点码形态。
		if strings.Contains(p.NewCode, p.SiteCode) {
			t.Errorf("id=%d 的 %q 里还嵌着站点码 %q（位置段没换掉）",
				p.ResourceID, p.NewCode, p.SiteCode)
		}
	}
	if planned != len(rows) {
		t.Errorf("planned=%d, want %d（所有行都该进计划）", planned, len(rows))
	}
}

// TestPlanPositionRestageIsOrderIndependent：取号按 id 升序，与传入顺序无关。
func TestPlanPositionRestageIsOrderIndependent(t *testing.T) {
	rows := []*mechops.Resource{
		restageTestRow(3, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0003"),
		restageTestRow(1, "tunnel_device", "ACC-B-TUN1", "SB010", "ACC-B-TUN1", "XT5-SB010-ACC-B-TUN1-0001"),
		restageTestRow(2, "tunnel_device", "ACC-C-SITE-01", "SB010", "ACC-C-SITE-01", "XT5-SB010-ACC-C-SITE-01-0002"),
	}
	forward, _, _, _ := restageTestPlan(rows)
	reverse, _, _, _ := restageTestPlan([]*mechops.Resource{rows[2], rows[1], rows[0]})
	if len(forward) != len(reverse) {
		t.Fatalf("两种顺序的计划行数不同：%d vs %d", len(forward), len(reverse))
	}
	for i := range forward {
		if forward[i].ResourceID != reverse[i].ResourceID ||
			forward[i].NewCode != reverse[i].NewCode {
			t.Fatalf("第 %d 行随传入顺序变了：%+v vs %+v（取号必须按 id 升序）",
				i, forward[i], reverse[i])
		}
	}
	// 且同前缀（4 个隧道站共 AZ0599）的号段是 0001..0003。
	for i, wantCode := range []string{
		"XT5-SB010-AZ0599-0001", "XT5-SB010-AZ0599-0002", "XT5-SB010-AZ0599-0003",
	} {
		if forward[i].NewCode != wantCode {
			t.Errorf("id=%d 的码 = %q, want %q", forward[i].ResourceID, forward[i].NewCode, wantCode)
		}
	}
}

// TestPlanPositionRestageSeqExhausted：同前缀 seq4 到 9999 之后算不出号 →
// skippedMissing（与 `recode` 同归桶），reason=seq_exhausted。
func TestPlanPositionRestageSeqExhausted(t *testing.T) {
	rows := []*mechops.Resource{
		// 已达标行占住 9999：它的号进 used，成为顺延的起点。
		restageTestRow(1, "tunnel_device", "ACC-1216-TUN", "SB010", "AZ0599",
			"XT5-SB010-AZ0599-9999"),
		// 同前缀的下一个号 = 10000 > MaxCodeSeq(9999) → 算不出。
		restageTestRow(2, "tunnel_device", "ACC-B-TUN1", "SB010", "ACC-B-TUN1",
			"XT5-SB010-ACC-B-TUN1-0001"),
	}
	plan, skippedExisting, skippedMissing, skippedNoMapping := restageTestPlan(rows)
	if skippedExisting != 1 || skippedMissing != 1 || skippedNoMapping != 0 {
		t.Fatalf("skippedExisting=%d skippedMissing=%d skippedNoMapping=%d, want 1/1/0",
			skippedExisting, skippedMissing, skippedNoMapping)
	}
	p := restageTestRowByID(t, plan, 2)
	if !p.Skip || p.Reason != RestageReasonSeqExhausted || p.NewCode != "" {
		t.Errorf("id=2 = %+v, want skip + reason=seq_exhausted + 无新码", p)
	}
}

// TestPlanPositionRestageReasonClosedSet：status=skipped 的 reason 必须是闭集
// （操作者要能按它 filter，不能出现"第 5 个词"）。
func TestPlanPositionRestageReasonClosedSet(t *testing.T) {
	closed := map[string]bool{
		RestageReasonAlreadyTarget: true,
		RestageReasonNoMapping:     true,
		RestageReasonMissingMeta:   true,
		RestageReasonSeqExhausted:  true,
	}
	rows := []*mechops.Resource{
		restageTestRow(1, "tunnel_device", "ACC-1216-TUN", "SB010", "AZ0599", "XT5-SB010-AZ0599-0001"),
		restageTestRow(2, "tunnel_device", "ST-C01", "SB010", "ST-C01", "XT5-SB010-ST-C01-0001"),
		restageTestRow(3, "tunnel_device", "ACC-1216-TUN", "", "", "FAN-003"),
		restageTestRow(4, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "XT5-SB010-ACC-1216-TUN-0004"),
	}
	plan, _, _, _ := restageTestPlan(rows)
	for _, p := range plan {
		if !p.Skip {
			if p.Reason != "" {
				t.Errorf("id=%d 没被跳过却带了 reason=%q", p.ResourceID, p.Reason)
			}
			continue
		}
		if !closed[p.Reason] {
			t.Errorf("id=%d 的 reason=%q 不在闭集里", p.ResourceID, p.Reason)
		}
		if p.NewCode != "" || p.NewPositionCode != "" {
			t.Errorf("id=%d 被跳过却带出了新码 %q/%q", p.ResourceID, p.NewCode, p.NewPositionCode)
		}
	}
	// posOf 返回 missing_meta 时桶要落到 skippedMissing（reason 驱动桶，不猜）。
	onlyMissing, _, missing, noMap := PlanPositionRestage(
		[]*mechops.Resource{restageTestRow(9, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "OLD-9")},
		func(*mechops.Resource) string { return "XT5" },
		func(*mechops.Resource) (string, string) { return "", RestageReasonMissingMeta },
		nil)
	if missing != 1 || noMap != 0 {
		t.Fatalf("posOf 说 missing_meta：skippedMissing=%d skippedNoMapping=%d, want 1/0", missing, noMap)
	}
	if p := restageTestRowByID(t, onlyMissing, 9); p.Reason != RestageReasonMissingMeta {
		t.Errorf("reason = %q, want missing_meta", p.Reason)
	}
	// 手写的乱值归 no_mapping（闭集不因为外部字符串而破）。
	_, _, miss2, noMap2 := PlanPositionRestage(
		[]*mechops.Resource{restageTestRow(10, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "OLD-10")},
		func(*mechops.Resource) string { return "XT5" },
		func(*mechops.Resource) (string, string) { return "", "weird_reason" },
		nil)
	if miss2 != 0 || noMap2 != 1 {
		t.Fatalf("乱值：skippedMissing=%d skippedNoMapping=%d, want 0/1", miss2, noMap2)
	}
}

// TestPlanPositionRestageHandlesNil：nil 行、nil 回调都不 panic（CLI 可能传空表）。
func TestPlanPositionRestageHandlesNil(t *testing.T) {
	plan, e, m, n := PlanPositionRestage([]*mechops.Resource{nil}, nil, nil, nil)
	if len(plan) != 0 || e != 0 || m != 0 || n != 0 {
		t.Fatalf("全 nil ⇒ plan=%d e=%d m=%d n=%d, want 全 0", len(plan), e, m, n)
	}
	rows := []*mechops.Resource{restageTestRow(1, "tunnel_device", "ACC-1216-TUN", "SB010", "ACC-1216-TUN", "OLD-1")}
	plan, _, m, n = PlanPositionRestage(rows, nil, nil, nil)
	if len(plan) != 1 || m != 1 || n != 0 {
		t.Fatalf("nil systemOf/posOf ⇒ plan=%d skippedMissing=%d skippedNoMapping=%d, want 1/1/0", len(plan), m, n)
	}
}

// TestCountRestageByPrefix：按前缀汇总**要改的**行（跳过行不进号段统计）。
func TestCountRestageByPrefix(t *testing.T) {
	plan := []PositionRestagePlanRow{
		{ResourceID: 1, NewCode: "XT5-SB010-AZ0599-0008"},
		{ResourceID: 2, NewCode: "XT5-SB010-AZ0599-0009"},
		{ResourceID: 3, NewCode: "XT2-SB158-AZ0351-0001"},
		{ResourceID: 4, NewCode: "XT5-SB010-AZ0599-0012"},
		{ResourceID: 5, Skip: true, Reason: RestageReasonNoMapping},
		{ResourceID: 6, Skip: true, Reason: RestageReasonAlreadyTarget, NewCode: ""},
	}
	got := CountRestageByPrefix(plan)
	if len(got) != 2 {
		t.Fatalf("by_prefix = %v, want 2 个前缀", got)
	}
	if got[0].Key != "XT2-SB158-AZ0351-" || got[0].Count != 1 || got[0].Range != "0001-0001" {
		t.Errorf("by_prefix[0] = %+v, want XT2-SB158-AZ0351- 1 (0001-0001)", got[0])
	}
	if got[1].Key != "XT5-SB010-AZ0599-" || got[1].Count != 3 || got[1].Range != "0008-0012" {
		t.Errorf("by_prefix[1] = %+v, want XT5-SB010-AZ0599- 3 (0008-0012)", got[1])
	}
	// 空计划 = 空切片（不是"一个空键的分组"）。
	if empty := CountRestageByPrefix(nil); len(empty) != 0 {
		t.Errorf("空计划 ⇒ %v, want 空", empty)
	}
}

// TestRestageSamples：样例只取**要改的**行（跳过行没有新码，打出来是噪声）。
func TestRestageSamples(t *testing.T) {
	plan := []PositionRestagePlanRow{
		{ResourceID: 1, Skip: true, Reason: RestageReasonAlreadyTarget},
		{ResourceID: 2, NewCode: "XT5-SB010-AZ0599-0008"},
		{ResourceID: 3, Skip: true, Reason: RestageReasonMissingMeta},
		{ResourceID: 4, NewCode: "XT5-SB010-AZ0599-0009"},
	}
	got := RestageSamples(plan, 1)
	if len(got) != 1 || got[0].ResourceID != 2 {
		t.Fatalf("Samples(limit=1) = %+v, want 只有 id=2", got)
	}
	if all := RestageSamples(plan, 10); len(all) != 2 {
		t.Errorf("Samples(limit=10) = %d 行, want 2（跳过行不上样例）", len(all))
	}
	if none := RestageSamples(plan, 0); len(none) != 0 {
		t.Errorf("limit=0 ⇒ %d 行, want 0", len(none))
	}
}

// TestFormatRestageSummary：摘要字段齐全、与 recode 同形但多 skippedNoMapping。
//
// 47 的 dry-run 结论就是这份文本里那一行数字（docs/21 §4.3/§4.4）：
// `total=150 planned=133 applied=0 skippedExisting=0 skippedMissing=17 skippedNoMapping=0 conflicts=0`。
func TestFormatRestageSummary(t *testing.T) {
	s := RestagePlanSummary{
		Mode: "dry-run", Total: 150, Planned: 133, Applied: 0,
		SkippedExisting: 0, SkippedMissing: 17, SkippedNoMapping: 0, Conflicts: 0,
		ByPrefix:       []RecodeCount{{Key: "XT5-SB010-AZ0599-", Count: 133, Range: "0001-0133"}},
		ByResourceType: []RecodeCount{{Key: "tunnel_device", Count: 40}},
		UnmappedTypes:  []string{"acc_door"},
		Sample: []PositionRestagePlanRow{{
			ResourceID: 12, Dom: "dom:2", SiteCode: "ACC-1216-TUN",
			OldCode: "XT5-SB010-ACC-1216-TUN-0004", NewCode: "XT5-SB010-AZ0599-0008",
			NewPositionCode: "AZ0599",
		}},
		OutPath: "./restage-province-codes-20261219T000000Z.csv",
	}
	out := FormatRestageSummary(s)
	for _, want := range []string{
		"restage-province-codes: dry-run\n",
		"total=150 planned=133 applied=0 skippedExisting=0 skippedMissing=17 skippedNoMapping=0 conflicts=0",
		"by_prefix:",
		"XT5-SB010-AZ0599- 133 (0001-0133)",
		"by_resource_type:",
		"tunnel_device 40",
		"unmapped_types: acc_door",
		"sample (first 1):",
		"id=12 dom=dom:2 site=ACC-1216-TUN XT5-SB010-ACC-1216-TUN-0004 -> XT5-SB010-AZ0599-0008 (pos=AZ0599)",
		"out: ./restage-province-codes-20261219T000000Z.csv",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("摘要里缺少 %q：\n%s", want, out)
		}
	}
	// mode 缺省 = dry-run；apply 档首行必须不同（否则两次运行分不出哪次写了库）。
	if !strings.HasPrefix(FormatRestageSummary(RestagePlanSummary{}), "restage-province-codes: dry-run") {
		t.Error("空 Mode 该回落成 dry-run")
	}
	if !strings.HasPrefix(FormatRestageSummary(RestagePlanSummary{Mode: "apply"}), "restage-province-codes: apply") {
		t.Error("apply 档的首行不对")
	}
	// 空摘要不该 panic、也不该打出空的分组（(none) 兜住）。
	empty := FormatRestageSummary(RestagePlanSummary{})
	for _, want := range []string{"by_prefix:\n  (none)\n", "unmapped_types: (none)", "sample (first 0):\n  (none)\n"} {
		if !strings.Contains(empty, want) {
			t.Errorf("空摘要里缺少 %q：\n%s", want, empty)
		}
	}
	if strings.Contains(empty, "out:") {
		t.Errorf("OutPath 为空时不该打 out 行：\n%s", empty)
	}
}
