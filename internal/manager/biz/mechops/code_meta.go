package mechops

// ---------------------------------------------------------------------------
// T-66c：存量设备的 `equip_name_code` / `equip_position_code` 补码 —— **纯逻辑**一半
//
// 与 T-66b 的 code_reassign.go 同形：本文件不碰数据库、不读环境变量，只放
// "一张规则表 + 三个派生/规划函数 + 摘要渲染"。CLI
// （cmd/ongrid/backfill_code_meta.go）只做编排（取数 / 字典版本 / 单行 CAS /
// 审计 / CSV）。这样 47 上 dry-run 的结论（planned=133 / skippedMissing=17）
// 在本地就能整表断言，而不是"上 47 看一眼"。
//
// 三条落在这里的纪律：
//
//  1. **只补两码，不动主码**。`resource_code` / `legacy_code` / `code_state` /
//     `lifecycle_state` / `labels_json` / `updated_at` 一个字节都不写（那是 T-66b
//     与审批流程的写面）。补的是"登记信息"，不是"设备的号"。
//  2. **绝不猜值**。判不到就 `OK=false`（CSV `status=skipped reason=no_rule`），
//     由人进"待补录清单"。猜错的后果是标签上印两列错码，而错码比空码贵得多
//     （空码 = 缺登记信息；错码 = 一台设备被登记成另一类设备）。
//  3. **业务取值以 docs/18 为唯一口径**（`docs/17` 只给结构与落点）。规则表里
//     的 SBxxx 一律取**省标附录 A 表 A.1**（内置 `SeededDict(equ_name)` 那 8 条
//     与表 A.1 逐条冲突，已由主理人 r4 裁定"只作历史、不用于补码"，见 docs/18 §2）。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 一、规则表（取值：docs/18 §3 主表）
// ---------------------------------------------------------------------------

// CodeMetaRule 是一条分类规则（数据驱动：改口径就是改这张表）。
//
// 两个字段的组合决定它的"档位"：
//
//	NameKeywords 非空 → 名称关键字规则（J2）：类型匹配 **且** 名称命中任一关键字
//	NameKeywords 为空 → 类型兜底规则（J1/J3）：类型匹配即命中，不看名称
type CodeMetaRule struct {
	// Key 是进 CSV `rule` 列、也是摘要 `by_rule:` 的分组键。
	//
	// ⚠️ 与 docs/17 §A-3 的"类型兜底 Key='type_fallback'"有一处**有意偏离**：
	// 本表有 3 条兜底行（camera / network_device / business_app），若 Key 都写成
	// 同一串字面量，则 docs/17 自己要求的自检「规则表 Key 不重复」与「by_rule
	// 要能分辨是哪条兜底」两条就同时不成立。这里统一写成 `<resource_type>.
	// type_fallback`（后缀常量见 CodeMetaRuleTypeFallbackSuffix）：既保留
	// "type_fallback" 这个词，又让每条规则的 Key 唯一。
	Key string
	// ResourceTypes 是该规则适用的 resource_type（已归一：小写、无首尾空白）。
	ResourceTypes []string
	// NameKeywords 是名称子串关键字（已归一：ASCII 小写、无首尾空白；中文按原样）。
	NameKeywords []string
	// EquNameCode / EquName 是命中的省标设备名称码与码名（码名与字典条目同名）。
	EquNameCode string
	EquName     string
}

// CodeMetaRuleTypeFallbackSuffix 是"类型兜底"规则 Key 的后缀（见 CodeMetaRule.Key）。
const CodeMetaRuleTypeFallbackSuffix = ".type_fallback"

// CodeMetaRules 是分类规则表（**顺序即优先级：先命中先用**）。
//
// 顺序上有两条不能乱：
//
//   - 同一 resource_type 内，**更具体的关键字在前**：`tunnel_device` 的
//     「射流风机 / 风机」必须在最前（"射流风机"含"风机"，两者同码但把宽的那个
//     放前面能保证 rule 列稳定）；`lane_device` 的「车道控制」必须在最前，但
//     **不能**把裸「车道」当关键字 —— 否则 `验收车道1-barrier_gate` 会被误判成
//     车道控制器（docs/18 §3.1 注 1 的实测拆分：车道控制 17 / 栏杆机 9 / ETC 8）。
//   - 兜底行放在表尾（`camera` / `network_device` / `business_app`），它们不看
//     名称，放在前面会让同名设备被类型兜底抢走。
//
// 码名一律照抄 docs/18 §4.1 的字典条目名（表 A.1 7 条 + 扩展建议稿 4 条），
// 这样 CSV 与字典里的名字是同一份口径。
var CodeMetaRules = []CodeMetaRule{
	// --- 隧道机电（XT5）：名称关键字 ---
	{
		Key:           "tunnel_device.name_fan",
		ResourceTypes: []string{"tunnel_device"},
		NameKeywords:  []string{"射流风机", "风机"},
		EquNameCode:   "SB158", EquName: "风机",
	},
	{
		Key:           "tunnel_device.name_plc",
		ResourceTypes: []string{"tunnel_device"},
		NameKeywords:  []string{"plc", "交通区域控制"},
		EquNameCode:   "SB039", EquName: "PLC 交通区域控制单元",
	},
	{
		Key:           "tunnel_device.name_covi",
		ResourceTypes: []string{"tunnel_device"},
		NameKeywords:  []string{"covi", "co/vi"},
		EquNameCode:   "SB179", EquName: "CO/VI 一体检测器",
	},
	{
		Key:           "tunnel_device.name_dtu",
		ResourceTypes: []string{"tunnel_device"},
		NameKeywords:  []string{"dtu"},
		EquNameCode:   "SB180", EquName: "数据传输单元（DTU）",
	},
	// --- 收费车道（XT2）：名称关键字（**不用裸「车道」**）---
	{
		Key:           "lane_device.name_lane_controller",
		ResourceTypes: []string{"lane_device"},
		NameKeywords:  []string{"lane_controller", "车道控制"},
		EquNameCode:   "SB177", EquName: "车道控制器",
	},
	{
		Key:           "lane_device.name_barrier_gate",
		ResourceTypes: []string{"lane_device"},
		NameKeywords:  []string{"barrier_gate", "栏杆机"},
		EquNameCode:   "SB096", EquName: "自动栏杆机",
	},
	{
		Key:           "lane_device.name_etc_antenna",
		ResourceTypes: []string{"lane_device"},
		NameKeywords:  []string{"etc_antenna", "etc 天线", "etc天线"},
		EquNameCode:   "SB074", EquName: "ETC 天线",
	},
	// --- 门架（XT2）：名称关键字 ---
	{
		Key:           "gantry_device.name_rsu",
		ResourceTypes: []string{"gantry_device"},
		NameKeywords:  []string{"rsu"},
		EquNameCode:   "SB074", EquName: "ETC 天线",
	},
	{
		Key:           "gantry_device.name_gctl",
		ResourceTypes: []string{"gantry_device"},
		NameKeywords:  []string{"gctl", "门架控制"},
		EquNameCode:   "SB075", EquName: "ETC 天线控制器",
	},
	// --- 类型即设备（J1）：不看名称 ---
	{
		Key:           "camera" + CodeMetaRuleTypeFallbackSuffix,
		ResourceTypes: []string{"camera"},
		EquNameCode:   "SB006", EquName: "摄像机",
	},
	{
		Key:           "network_device" + CodeMetaRuleTypeFallbackSuffix,
		ResourceTypes: []string{"network_device"},
		EquNameCode:   "SB115", EquName: "交换机",
	},
	{
		Key:           "business_app" + CodeMetaRuleTypeFallbackSuffix,
		ResourceTypes: []string{"business_app"},
		EquNameCode:   "SB178", EquName: "业务应用系统",
	},
}

// CodeMetaNewEquNameEntries 是 T-66c 要追加进 `equ_name` 字典的 11 条（docs/18 §4.1）。
//
// 为什么放在 biz 而不是 CLI 里硬编码：它是**业务口径**，而且规则表的自检要拿它
// 做"规则里写的码必须在这张表或 SeededDict 里"的一致性断言（否则规则写了
// SB099、字典里却没有 → 补出来的码在提交/审批路径上被判 `code_dict_missing`）。
var CodeMetaNewEquNameEntries = []DictEntry{
	{Code: "SB006", Name: "摄像机"},
	{Code: "SB039", Name: "PLC 交通区域控制单元"},
	{Code: "SB074", Name: "ETC 天线"},
	{Code: "SB075", Name: "ETC 天线控制器"},
	{Code: "SB096", Name: "自动栏杆机"},
	{Code: "SB115", Name: "交换机"},
	{Code: "SB158", Name: "风机"},
	{Code: "SB177", Name: "车道控制器"},
	{Code: "SB178", Name: "业务应用系统"},
	{Code: "SB179", Name: "CO/VI 一体检测器"},
	{Code: "SB180", Name: "数据传输单元（DTU）"},
}

// CodeMetaDictRemarkEquName / …Position 是两版字典的 remark（审计里看得到来路）。
const (
	CodeMetaDictRemarkEquName  = "T-66c 存量补码（docs/18 §4.1）：表 A.1 照抄 7 条（SB006/SB039/SB074/SB075/SB096/SB115/SB158）+ 扩展建议稿 4 条（SB177~SB180，待 S0 复核）"
	CodeMetaDictRemarkPosition = "T-66c 存量补码（docs/18 §4.2）：站点 site_code 作过渡位置码（AZ 6 位属 C1，未完成）"
)

// ---------------------------------------------------------------------------
// 二、跳过原因（CSV `reason` 列的闭集，与 docs/17 §A-2 一致）
// ---------------------------------------------------------------------------

const (
	// CodeMetaReasonExisting 两列都已有值（只填空列 → 这行没有可做的）。
	CodeMetaReasonExisting = "existing"
	// CodeMetaReasonNoRule 分类器判不到（J4：不猜值）。
	CodeMetaReasonNoRule = "no_rule"
	// CodeMetaReasonNoSite site_id 为 0 或站点行不存在 / 已软删。
	CodeMetaReasonNoSite = "no_site"
	// CodeMetaReasonEmptySiteCode 站点在，但 site_code 是空串。
	CodeMetaReasonEmptySiteCode = "empty_site_code"
	// CodeMetaReasonBadSiteCode 站点码超形状（超 16 字符 / 含非法字符）——
	// 与 no_site 分开计数，因为两者要人分流处理（前者要补站点码，后者要补站点）。
	CodeMetaReasonBadSiteCode = "bad_site_code"
	// CodeMetaReasonCASMiss CAS 落空（这一行在规划与落库之间被别人改过）。
	CodeMetaReasonCASMiss = "cas_miss"
	// CodeMetaReasonDuplicate 撞唯一键（两列没有唯一索引，正常不会出现）。
	CodeMetaReasonDuplicate = "duplicate"
)

// ---------------------------------------------------------------------------
// 三、分类器
// ---------------------------------------------------------------------------

// CodeMeta 是一行的分类结果。
type CodeMeta struct {
	EquNameCode string
	EquName     string
	// Rule 是命中的规则 Key（类型兜底行形如 `camera.type_fallback`）；未命中为 ""。
	Rule string
	// OK 为假时 EquNameCode 为空、Reason 给原因（绝不猜值）。
	OK bool
	// Reason 只在 OK=false 时有值（"no_rule"）。
	Reason string
}

// normalizeCodeMetaToken 归一化一个待比较的 token：两端空白去掉、ASCII 小写。
//
// `resource_type` 与 `name` 在库里都是运营可改的自由文本（" Camera " / "PLC-01"），
// 而规则表里存的是小写无空白的关键字 —— 归一一次比在每个比较点各写一次可靠。
func normalizeCodeMetaToken(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// ClassifyCodeMeta 把一行（resource_type + name）判到省标设备名称码。
//
// 顺序（docs/18 §3 的 J1~J4）：
//
//	① 关键字规则（NameKeywords 非空的行）：类型匹配 **且** 名称含任一关键字 → 命中
//	② 类型兜底（NameKeywords 为空的行）：类型匹配即命中，不看名称
//	③ 未命中 → OK=false, Reason="no_rule"（**跳过并计数**，不猜）
//
// 规则表是**顺序敏感**的（先命中先用），所以这里按表序走。
func ClassifyCodeMeta(resourceType, name string) CodeMeta {
	rt := normalizeCodeMetaToken(resourceType)
	if rt == "" {
		return CodeMeta{Reason: CodeMetaReasonNoRule}
	}
	nm := normalizeCodeMetaToken(name)
	for _, rl := range CodeMetaRules {
		if len(rl.NameKeywords) == 0 {
			// 兜底行在第二趟处理（见下面的循环）：这里只看关键字规则。
			continue
		}
		if !codeMetaRuleTypeMatches(rl, rt) {
			continue
		}
		for _, kw := range rl.NameKeywords {
			if kw != "" && strings.Contains(nm, kw) {
				return CodeMeta{
					EquNameCode: rl.EquNameCode, EquName: rl.EquName,
					Rule: rl.Key, OK: true,
				}
			}
		}
	}
	for _, rl := range CodeMetaRules {
		if len(rl.NameKeywords) > 0 {
			continue
		}
		if !codeMetaRuleTypeMatches(rl, rt) {
			continue
		}
		return CodeMeta{
			EquNameCode: rl.EquNameCode, EquName: rl.EquName,
			Rule: rl.Key, OK: true,
		}
	}
	return CodeMeta{Reason: CodeMetaReasonNoRule}
}

// codeMetaRuleTypeMatches 判断规则是否适用于该（已归一的）类型。
func codeMetaRuleTypeMatches(rl CodeMetaRule, normalizedType string) bool {
	for _, t := range rl.ResourceTypes {
		if t == normalizedType {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 四、位置码派生
// ---------------------------------------------------------------------------

// CodeMetaPosition 由**已知存在**的站点行派生位置码 / 位置名。
//
// 三条回落（docs/17 §A-3 的表）：
//
//	site_code 是空串                       → reason="empty_site_code"
//	ValidDictCode(equ_position, …) 为假    → reason="bad_site_code"（超 16 字符 /
//	                                          含非法字符 —— 47 的站点码形如
//	                                          ACC-A-SITE-CAB01 刚好 16 字符）
//	正常                                   → posCode=ToUpper(site_code)，posName=name_zh
//
// posName 为空时回落 posCode：`equip_position` 是可读名列，写空串会让台账的
// "位置"列显示空白（人看不出这是"没名字"还是"没填"）。
//
// 「站点行根本不存在 / 已软删」是第四个分支（no_site），由 CodeMetaPositionOf 判
// —— 这里拿不到"站点在不在"的信息。
func CodeMetaPosition(siteCode, siteName string) (posCode, posName, reason string) {
	code := strings.TrimSpace(siteCode)
	if code == "" {
		return "", "", CodeMetaReasonEmptySiteCode
	}
	if !ValidDictCode(DictTypeEquPosition, code) {
		return "", "", CodeMetaReasonBadSiteCode
	}
	posCode = strings.ToUpper(code)
	posName = strings.TrimSpace(siteName)
	if posName == "" {
		posName = posCode
	}
	return posCode, posName, ""
}

// CodeMetaPositionOf 是带"站点行在不在"的四分支入口（CLI 用它）。
//
// sitePresent=false 覆盖两种情形：`site_id == 0`（没挂站点）与 `site_id != 0`
// 但站点行不存在 / 已软删（悬挂外键）。两者都是"这一行补不了位置码"，且都
// 归到 skippedNoSite —— 它们不需要人工分流（补站点即可），而 bad_site_code
// 需要（要改站点码），所以两者分开计数。
func CodeMetaPositionOf(sitePresent bool, siteCode, siteName string) (posCode, posName, reason string) {
	if !sitePresent {
		return "", "", CodeMetaReasonNoSite
	}
	return CodeMetaPosition(siteCode, siteName)
}

// ---------------------------------------------------------------------------
// 五、逐行规划（计数关系的唯一来源）
// ---------------------------------------------------------------------------

// CodeMetaRow 是规划的一条输入（CLI 从 mechops_resources 读出来投影成它）。
type CodeMetaRow struct {
	ID           uint64
	Dom          string
	ResourceType string
	Name         string
	SiteID       uint64
	SiteCode     string
	// EquipNameCode / EquipPositionCode 是库里的**当前值**（存量是空串）。
	EquipNameCode     string
	EquipPositionCode string
}

// CodeMetaPlanRow 是一行的规划结果（CLI 的 CSV 就是它的投影）。
type CodeMetaPlanRow struct {
	ID           uint64
	Dom          string
	ResourceType string
	Name         string
	SiteCode     string
	OldNameCode  string
	OldPosCode   string
	NewNameCode  string
	NewPosCode   string
	PosName      string
	Rule         string
	// Skip=true 表示这一行不落库（Reason 给原因）。
	Skip   bool
	Reason string
}

// CodeMetaCounts 是一次规划的计数（摘要与退出码都看它）。
//
// 不变式：Total == Planned + SkippedExisting + SkippedNoSite + SkippedBadSite +
// SkippedMissing（每行落且只落一个桶，单测直接断言）。
type CodeMetaCounts struct {
	Total           int
	Planned         int
	SkippedExisting int
	SkippedNoSite   int
	SkippedBadSite  int
	SkippedMissing  int
}

// PlanCodeMeta 把一批存量行按规则表归类，返回逐行计划与计数。
//
// siteNames 是 `site_id → 站点 name_zh`（由 store.CodeMetaSiteNames 一次批量取，
// **不是**逐行 N+1 查）。"键在不在"就是"站点行在不在" —— 站点存在但 name_zh
// 为空也会有一个键（值 ""），所以两种情形分得开。
//
// 判定顺序（每行只落一个桶）：
//
//	① 两列都已有值               → SkippedExisting（reason=existing）
//	② 分类器判不到（J4）         → SkippedMissing（reason=no_rule）
//	③ 位置码派生不出来           → SkippedNoSite / SkippedBadSite
//	④ 其余                       → Planned
//
// ① 在 ② 之前是有意的：一行已经两列齐全的存量设备，不该因为今天规则表改了
// 就把它算成"待补录"。而 ② 在 ③ 之前也同样有意：判不到设备名称码的行本来就
// 不补，位置码能不能派生不影响结论（也免得把 acc_* 那 9 行算进位置类跳过）。
func PlanCodeMeta(rows []CodeMetaRow, siteNames map[uint64]string) ([]CodeMetaPlanRow, CodeMetaCounts) {
	plan := make([]CodeMetaPlanRow, 0, len(rows))
	var counts CodeMetaCounts
	for _, row := range rows {
		counts.Total++
		out := CodeMetaPlanRow{
			ID: row.ID, Dom: row.Dom, ResourceType: row.ResourceType,
			Name: row.Name, SiteCode: row.SiteCode,
			OldNameCode: strings.TrimSpace(row.EquipNameCode),
			OldPosCode:  strings.TrimSpace(row.EquipPositionCode),
		}
		// 「两列都已有值」= 没有可填的列。半填行（只有一列有值）不算 existing：
		// store 的 CAS 用 CASE 只填空的那一列（docs/17 §A-5 的 OR 谓词），
		// 双空谓词会让半填行永远补不上。
		if out.OldNameCode != "" && out.OldPosCode != "" {
			out.NewNameCode, out.NewPosCode = out.OldNameCode, out.OldPosCode
			out.Skip, out.Reason = true, CodeMetaReasonExisting
			counts.SkippedExisting++
			plan = append(plan, out)
			continue
		}
		meta := ClassifyCodeMeta(row.ResourceType, row.Name)
		if !meta.OK {
			out.Skip, out.Reason = true, CodeMetaReasonNoRule
			counts.SkippedMissing++
			plan = append(plan, out)
			continue
		}
		siteName, siteFound := "", false
		if row.SiteID != 0 && siteNames != nil {
			siteName, siteFound = siteNames[row.SiteID]
		}
		posCode, posName, reason := CodeMetaPositionOf(row.SiteID != 0 && siteFound, row.SiteCode, siteName)
		if reason != "" {
			out.Skip, out.Reason = true, reason
			if reason == CodeMetaReasonBadSiteCode {
				counts.SkippedBadSite++
			} else {
				counts.SkippedNoSite++
			}
			plan = append(plan, out)
			continue
		}
		// 只填空列：已有一列有值就保留它（与 store 的 CASE 谓词同口径，CSV 里
		// `new_*` 必须是"落库后会是什么值"，否则操作者按 CSV 复核会对不上）。
		out.NewNameCode = firstNonEmptyStr(out.OldNameCode, meta.EquNameCode)
		out.NewPosCode = firstNonEmptyStr(out.OldPosCode, posCode)
		// 位置名**只在位置码也是我们补的（旧值为空）时才写**（QA-R4 N-2）。
		//
		// 否则会造出"位置码是别人填的 A、位置名是我们按 site_id 派生的 B"这种
		// 错配 —— 半填行（`equip_position_code` 非空、`equip_position` 空）正是
		// 这一档：那行看起来位置齐全，其实是名字缺了，而派生名属于**另一个**
		// 位置语义（site_id 指向的站点）。位置码非空时那行的 position 该由人补。
		//
		// 判据放这里而不是 store 的 CASE 里，是因为 MySQL 的单表 UPDATE 赋值是
		// **从左到右**求值：若在 `equip_position` 的 CASE 里判
		// `equip_position_code = ''`，一旦 SET 里 `equip_position_code` 排在前面
		// 就会读到新值（条件失配）。GORM 的 map 赋值目前按 key 排序恰好把
		// `equip_position` 排在前面 —— 靠字母序的正确性不是正确性。
		if out.OldPosCode == "" {
			out.PosName = posName
		}
		out.Rule = meta.Rule
		counts.Planned++
		plan = append(plan, out)
	}
	return plan, counts
}

// CodeMetaPlanRowsFor 把计划里的非跳过行投影成一段区域（摘要的样例用）。
func CodeMetaPlanRowsFor(plan []CodeMetaPlanRow, limit int) []CodeMetaPlanRow {
	out := make([]CodeMetaPlanRow, 0, len(plan))
	for _, p := range plan {
		if p.Skip {
			continue
		}
		out = append(out, p)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// CodeMetaCount = RecodeCount 的别名：by_rule / by_equ_code 两组摘要数据与
// T-66b 的 by_prefix 同形（Key + Count），复用同一个结构与渲染约定。
type CodeMetaCount = RecodeCount

// CountCodeMetaByRule 按 rule 汇总计划里的**非跳过**行（按 key 升序，便于 diff）。
func CountCodeMetaByRule(plan []CodeMetaPlanRow) []CodeMetaCount {
	byKey := map[string]int{}
	for _, p := range plan {
		if p.Skip || p.Rule == "" {
			continue
		}
		byKey[p.Rule]++
	}
	return sortedCodeMetaCounts(byKey)
}

// CountCodeMetaByEquCode 按新设备名称码汇总计划里的**非跳过**行。
func CountCodeMetaByEquCode(plan []CodeMetaPlanRow) []CodeMetaCount {
	byKey := map[string]int{}
	for _, p := range plan {
		if p.Skip || p.NewNameCode == "" {
			continue
		}
		byKey[p.NewNameCode]++
	}
	return sortedCodeMetaCounts(byKey)
}

// sortedCodeMetaCounts 把 map 摊成按 key 升序的切片（stderr 摘要要能 diff）。
func sortedCodeMetaCounts(byKey map[string]int) []CodeMetaCount {
	out := make([]CodeMetaCount, 0, len(byKey))
	for k, n := range byKey {
		out = append(out, CodeMetaCount{Key: k, Count: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// ---------------------------------------------------------------------------
// 六、字典条目计划（判定"已有"的唯一口径在 DictCodeExists）
// ---------------------------------------------------------------------------

// PlanDictEntries 从"想写入的条目"里分出「库里还没有的（toAdd）」与「已有的
// （skipped）」。纯函数，store 只做"列版本 → 算 → 建版"。
//
// 三件事都由它回答（docs/17 §A-4 / §A-8）：
//
//  1. **已有的不进 toAdd**：判定复用 DictCodeExists（基础字典 SeededDict ∪
//     全部版本，含未生效与历史）—— 不在这里另写一份判重。
//  2. **批内自重复去重**：同一批里出现两次同一个码，第二次算 skipped（否则
//     一版里会有两条同码，字典列表上看起来像有两个"摄像机"）。
//  3. **顺序保持**：toAdd 按入参顺序（写进 added_codes_json 的顺序就是人评审
//     时看的顺序）。
func PlanDictEntries(dictType string, entries []DictEntry, versions []*mechops.CodeDictVersion) (toAdd, skipped []DictEntry) {
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		code := strings.TrimSpace(e.Code)
		// 归一化后再进两个返回值：`added_codes_json` 里存的就是最终形态，
		// 带首尾空白的码在字典列表上看起来像"两个不一样的码"。
		norm := DictEntry{Code: code, Name: strings.TrimSpace(e.Name)}
		if code == "" {
			// 空码是非法条目（store 在调用前会整批拒掉）。这里不静默丢：
			// 算 skipped 而不是 toAdd，免得写进一版带空码的字典。
			skipped = append(skipped, norm)
			continue
		}
		if _, dup := seen[code]; dup {
			skipped = append(skipped, norm)
			continue
		}
		seen[code] = struct{}{}
		if DictCodeExists(dictType, code, versions) {
			skipped = append(skipped, norm)
			continue
		}
		toAdd = append(toAdd, norm)
	}
	return toAdd, skipped
}

// DictExtendResult 是 EnsureCodeDictEntries 的结果。
type DictExtendResult struct {
	// Created=true 表示真的追加了新版本；false = 幂等 no-op（什么都没写）。
	Created bool
	// Version 是**结果**版本号（Created=false 时是当前最新版本号，可能为 ""）。
	Version string
	// Added 是实际写进新版的条目数（= Entries 的长度）。
	Added int
	// Skipped 是"库里已有 / 批内重复"而跳过的条目数。
	Skipped int
	// Entries 是实际写入新版的条目（Created=false 时为空）。
	Entries []DictEntry
}

// ---------------------------------------------------------------------------
// 七、摘要渲染（stderr 上那几行文本，纯函数便于本地断言）
// ---------------------------------------------------------------------------

// CodeMetaDictLine 是摘要 `dict:` 段的一行（一个字典类型的版本变化）。
type CodeMetaDictLine struct {
	DictType    string
	FromVersion string
	ToVersion   string
	Added       int
	Skipped     int
	// Pending 是待新增的条目。dry-run **必须**打出来：字典版本是追加式的
	// （AddedCodesJSON 没有停用开关，DictCodeExists 又把历史版本全算进去），
	// 一旦写入，这个码永久属于该字典，回滚只能清资源列、撤不掉字典条目。
	Pending []DictEntry
}

// CodeMetaRunSummary 是一次 dry-run / apply / rollback 的摘要。
type CodeMetaRunSummary struct {
	Mode            string
	Total           int
	Planned         int
	Applied         int
	SkippedExisting int
	SkippedNoSite   int
	SkippedBadSite  int
	SkippedMissing  int
	ByRule          []CodeMetaCount
	ByEquCode       []CodeMetaCount
	Dict            []CodeMetaDictLine
	// Sample 是非跳过行的前若干条（CLI 传前 20 行）。
	Sample []CodeMetaPlanRow
	// OutPath 必须打：否则操作者不知道该去 cp 哪个文件。
	OutPath string
}

// codeMetaSummaryDictSamples 是 `pending` 段最多打多少条（与 sample 同量级）。
const codeMetaSummaryDictSamples = 20

// FormatCodeMetaSummary 把摘要渲染成 stderr 上的文本。
//
// 格式与 T-66b 的 FormatRecodeSummary 同风格：`key=value` 一行汇总 + 缩进分组
// + 样例 + out 路径，**不打时间戳**（47 的两次 dry-run 要能直接 diff）。
func FormatCodeMetaSummary(s CodeMetaRunSummary) string {
	var b strings.Builder
	mode := s.Mode
	if mode == "" {
		mode = "dry-run"
	}
	fmt.Fprintf(&b, "backfill-code-meta: %s\n", mode)
	fmt.Fprintf(&b,
		"total=%d planned=%d applied=%d skippedExisting=%d skippedNoSite=%d skippedBadSite=%d skippedMissing=%d\n",
		s.Total, s.Planned, s.Applied, s.SkippedExisting, s.SkippedNoSite,
		s.SkippedBadSite, s.SkippedMissing)
	b.WriteString("by_rule:\n")
	if len(s.ByRule) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, c := range s.ByRule {
		fmt.Fprintf(&b, "  %s %d\n", c.Key, c.Count)
	}
	b.WriteString("by_equ_code:\n")
	if len(s.ByEquCode) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, c := range s.ByEquCode {
		fmt.Fprintf(&b, "  %s %d\n", c.Key, c.Count)
	}
	b.WriteString("dict:\n")
	if len(s.Dict) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, d := range s.Dict {
		fmt.Fprintf(&b, "  %s: %s -> %s (+%d new / %d skipped)\n",
			d.DictType, codeMetaVersionOrNone(d.FromVersion), codeMetaVersionOrNone(d.ToVersion),
			d.Added, d.Skipped)
	}
	fmt.Fprintf(&b, "pending (first %d):\n", codeMetaSummaryDictSamples)
	pending := 0
	for _, d := range s.Dict {
		for _, e := range d.Pending {
			if pending >= codeMetaSummaryDictSamples {
				break
			}
			fmt.Fprintf(&b, "  %s %s %s\n", d.DictType, e.Code, e.Name)
			pending++
		}
	}
	if pending == 0 {
		b.WriteString("  (none)\n")
	}
	fmt.Fprintf(&b, "sample (first %d):\n", len(s.Sample))
	if len(s.Sample) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, p := range s.Sample {
		fmt.Fprintf(&b, "  id=%d dom=%s %s %s -> %s/%s (%s)\n",
			p.ID, p.Dom, p.ResourceType, p.Name, p.NewNameCode, p.NewPosCode, p.Rule)
	}
	if s.OutPath != "" {
		fmt.Fprintf(&b, "out: %s\n", s.OutPath)
	}
	return b.String()
}

// codeMetaVersionOrNone 让"还没有任何版本"在摘要里显式成 (none) 而不是空白。
func codeMetaVersionOrNone(v string) string {
	if strings.TrimSpace(v) == "" {
		return "(none)"
	}
	return v
}
