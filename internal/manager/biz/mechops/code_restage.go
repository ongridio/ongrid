package mechops

// ---------------------------------------------------------------------------
// C2（docs/21 §4）：存量主码位置段二次重赋（AZ 位置码）的**纯逻辑**一半
//
// 为什么是"新能力"而不是"重跑一遍 T-66b"（docs/21 §4.1 的三条事实）：
//
//	① 目标判据不同：`recode` 的"已重赋"判据是并集 `ValidateProvinceCode`，
//	   而 47 的 133 条本来就已经是合法并集码 → 全被 skippedExisting。
//	   C2 的判据是**位置段已经是 AZ 形态**（`IsPositionRestageTarget`）。
//	② 位置段来源不同：`recode` 取行上的 `equip_position_code` 列（47 是
//	   `ACC-*` 站点码）；C2 必须由 `--site-az-map` 的站点映射**查表**得到
//	   （AZ 取值是业务裁定，写进代码等于把待确认项编译进去）。
//	③ 落库两列同改：只改主码会让 `equip_position_code` 与主码互不自洽 —— 那是
//	   store 的事（`ReassignResourceCodeAndPosition`）。
//
// 本文件不碰数据库、不读环境变量：`PlanPositionRestage` 把"哪一行拿哪个号"
// 做成纯函数，`rows` 的取数、分批、审计、CSV 全在 CLI（restage_province_codes.go）。
//
// 纪律（与 T-66b/T-66c 同源，改这个文件前先读）：
//
//  1. **不猜值**：站点不在映射表里 → 跳过（`skippedNoMapping`），绝不回落成
//     行上旧的 `equip_position_code`（那会把 `ACC-*` 又写回主码）。
//  2. **全量一次性规划**：`used[prefix]` 只从传入的 rows 里算，按批调用会每批
//     从 1 重号 → 跨批必撞（docs/21 §4.2「一次规划」）。
//  3. **保留不回收**：`recode` 的号段不因 C2 被回收 —— 第一趟仍然把所有合法
//     并集码（含"旧形态"的 `ACC-*` 主码、含软删行的号由 CLI 的 reserved 兜）
//     的当前最大序号收进 `used`，新号只会顺延。
//  4. **`PlanProvinceCodeAssignments` 一行不动**：`recode-province-codes` 的
//     行为与它的单测是这个子命令的回归面（docs/21 R-7）。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// AzigPositionPattern 是**位置段**的目标形态：`AZ` + 4 位数字（共 6 个字符）。
//
// 依据 docs/21 Q-01（2026-12-19 已答）：省标原文「AZ + 2 位一级 + 1 位二级 +
// 1 位三级（共 6 位，硬性）」+ 全部示例（AZ0114 / AZ0399 / AZ0599）。
//
// 它是 `ProvinceCodeAzig6Pattern`（`^(?:XT[1-5]|XT9)-SB\d{3}-AZ\d{4}-\d{4}$`，
// code_request_rule.go）的位置段投影 —— 两处必须同源。同步关系由
// `TestRestageAzigPositionPatternMatchesProvinceAzig6` 钉住：这个常量改了而
// 那条没改（或反过来），测试会红。
const AzigPositionPattern = `^AZ\d{4}$`

// azigPositionRe 是 AzigPositionPattern 的编译结果（字面量，编译失败即代码错）。
var azigPositionRe = regexp.MustCompile(AzigPositionPattern)

// IsAzigPositionCode 判断 s 是不是目标形态的位置码（`AZ0599` 真、`AZ011401`
// 与 `ACC-1216-TUN` 假）。
//
// 两处用它：① CLI 校验 `--site-az-map` 的 `az_code` 列（非法行直接报错退 1，
// 不写库）；② 规划里判 `posOf` 给的映射值能不能进主码。
func IsAzigPositionCode(s string) bool {
	return azigPositionRe.MatchString(strings.TrimSpace(s))
}

// IsPositionRestageTarget 是 C2 的"这一行已达标"判据。
//
// 判据 = **并集合法 且 位置段是 AZ 形态**（docs/21 §4.2「目标判据」）。写成
// "并集合法 && 位置段 AZ" 而不是只跑 `ProvinceCodeAzig6Pattern`：两者对今天
// 的主码是等价的（Azig6 是并集的子集），但这样写判据的**两个条件各自可见**
// —— 将来并集收紧（C1-d）时，这里不会变成"悄悄放宽/收紧"的暗门。
//
// 位置段的取法：主码形如 `XT?-SB???-<pos>-<seq4>`，最后一段是 seq4；位置段
// 是去掉 seq4 之后剩下来的**整个中间段**（`ACC-1216-TUN` 这种含 `-` 的站点码
// 也整段算位置段）—— 所以这里不按 `-` 切段，而是"前缀校验由并集正则做，
// 位置段由 Azig 正则整体匹配"，避免把 `ACC-1216-TUN` 切错。
func IsPositionRestageTarget(code string) bool {
	trimmed := strings.TrimSpace(code)
	if !ValidateProvinceCode(trimmed) {
		return false
	}
	pos, ok := positionSegmentOfCode(trimmed)
	if !ok {
		return false
	}
	return IsAzigPositionCode(pos)
}

// positionSegmentOfCode 从一条**已通过并集正则**的主码里取出位置段。
//
// 主码 = `{system}-{equ_name}-{position}-{seq4}`：
//
//	最后 4 位是 seq4（`codeSeqTailRe` 保证是 4 位数字）；
//	去掉 `-{seq4}` 之后，剩下的 `XT?-SB???-` 前缀是定长可判的，
//	再往后到串尾就是位置段。
//
// 返回 ok=false 表示"形态上取不出来"（并集正则已保证不会发生，兜底不 panic）。
func positionSegmentOfCode(code string) (string, bool) {
	i := strings.LastIndex(code, "-")
	if i <= 0 || i+1 >= len(code) {
		return "", false
	}
	head := code[:i]
	// head = `XT?-SB???-<pos>`：前缀两段定长（3 + 1 + 5 + 1 = 10 个字符：
	// "XT1" + "-" + "SB006" + "-"），位置段从第 10 个字符开始。
	const headPrefixLen = 3 + 1 + 5 + 1
	if len(head) <= headPrefixLen {
		return "", false
	}
	return head[headPrefixLen:], true
}

// 规划里"这一行为什么被跳过"的 reason 闭集（CSV 的 `reason` 列；status=skipped）。
//
// 四个值各有唯一来源，不要混：
//
//	already_target  已是 AZ 位置段（幂等：重跑 applied=0，不靠 CAS 报 conflict）
//	no_mapping      site_code 不在 --site-az-map 里（**不猜值**，docs/21 §4.2）
//	missing_meta    缺 system / equ_name 段（走既有 ValidSystemCode / ValidDictCode
//	                口径，与 `recode` 的 skippedMissing 同纪律）
//	seq_exhausted   同前缀的 seq4 已到 9999（四位十进制用完，算不出号）
const (
	RestageReasonAlreadyTarget = "already_target"
	RestageReasonNoMapping     = "no_mapping"
	RestageReasonMissingMeta   = "missing_meta"
	RestageReasonSeqExhausted  = "seq_exhausted"
)

// PositionRestagePlanRow 是一条"位置段重赋"的计划行（含**被跳过的行**）。
//
// 为什么跳过行也在计划里：dry-run 的 CSV 是操作者复核的第一手材料，行数必须
// 等于 `total`（47 = 150 行 = 133 planned + 17 skipped），否则"150 行只重赋了
// 133 行"要靠人数 —— 这正是 T-66c QA-R4-03 修过的口径。
type PositionRestagePlanRow struct {
	ResourceID   uint64 `json:"resource_id"`
	Dom          string `json:"dom"`
	Name         string `json:"name"`
	ResourceType string `json:"resource_type"`
	// SiteCode 是行上的站点码（原样，未归一 —— CSV 要回显台账里的取值）。
	SiteCode string `json:"site_code"`
	// OldPositionCode 是行上旧的 `equip_position_code`（47 是 `ACC-*`），**逐字节
	// 原样**读出来：它只用于"回滚要换回什么"与 CSV 回显，**绝不作为新主码的位置
	// 段**（docs/21 §4.1）。
	//
	// ⚠️ 不做 trim/大写归一：这一列会**原样进 CAS 谓词**（`WHERE
	// equip_position_code = ?`），归一过的值在库里有大小写/空白差异时会让 CAS
	// 全部落空（cas_miss）。形态校验用归一后的副本做（见 PlanPositionRestage）。
	OldPositionCode string `json:"old_position_code"`
	// NewPositionCode 是站点映射查表得到的目标 AZ 位置码（跳过行为空串）。
	NewPositionCode string `json:"new_position_code"`
	OldCode         string `json:"old_code"`
	// NewCode 是新主码 `{system}-{equ_name}-{AZ????}-{seq4}`（跳过行为空串）。
	NewCode string `json:"new_code"`
	// Skip=true 表示这一行不进计划（不改库），原因见 Reason。
	Skip bool `json:"skip"`
	// Reason 只在 Skip=true 时有值，取值见 RestageReason* 闭集。
	Reason string `json:"reason,omitempty"`
}

// PlanPositionRestage 对一批存量资源一次性 dry-run 出"每一台的位置段该换成
// 什么、主码会变成什么"（纯计算：不落库、不改任何列）。
//
// 参数（口径与 docs/21 §4.2 的核心签名一致）：
//
//	rows      live 行（CLI 用 ListResourcesForRestage 取，已按 id 升序）
//	systemOf  资源类型 → 系统码（CLI 传 SystemCodeOfResourceType；nil = 全判缺）
//	posOf     行 → (目标位置码, reason)。**必须查站点映射表**，不许读行上的
//	          `equip_position_code`（那是 C2 要替换掉的旧形态）。返回空串表示
//	          "这一行拿不到位置码"，由 reason 说明原因（缺省 no_mapping）。
//	isTarget  主码是否**已达标**（nil = IsPositionRestageTarget）
//
// 返回：
//
//	plan              全量计划行（含跳过行），按 id 升序
//	skippedExisting   已达标（AZ 位置段）→ 不进计划
//	skippedMissing    缺 system / equ_name 段，或同前缀 seq4 用完
//	skippedNoMapping  站点无映射（posOf 拿不到 AZ 位置码）
//
// 取号规则与 `PlanProvinceCodeAssignments` 逐条一致（同一前缀取当前最大序号
// +1 顺延、第一次出现的前缀从 0001 起），所以"dry-run 看到的号 = 真跑时的号"。
// 唯一的**有意差异**：这里先把 rows 按 id 升序排一遍再取号 —— 取号顺序因此
// 与传入顺序无关（纯函数不该有"入参顺序决定号码"的隐式约定；`recode` 那边
// 靠 CLI 的 `ORDER BY id` 兜着，这里两道都做）。
func PlanPositionRestage(
	rows []*mechops.Resource,
	systemOf func(*mechops.Resource) string,
	posOf func(*mechops.Resource) (posCode, reason string),
	isTarget func(string) bool,
) (plan []PositionRestagePlanRow, skippedExisting, skippedMissing, skippedNoMapping int) {
	if isTarget == nil {
		isTarget = IsPositionRestageTarget
	}
	ordered := make([]*mechops.Resource, 0, len(rows))
	for _, r := range rows {
		if r != nil {
			ordered = append(ordered, r)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	plan = make([]PositionRestagePlanRow, 0, len(ordered))

	// 第一趟：收所有**合法并集主码**的当前最大序号，避免新号与既有码撞。
	// 注意这里判的是并集（不是 AZ）—— 旧形态的 `ACC-*` 主码占的号段同样不该
	// 被新号撞上，它们是"标签已经贴在设备上"的号（docs/21 §4.2 保留不回收）。
	used := map[string]int{}
	for _, r := range ordered {
		if !ValidateProvinceCode(r.ResourceCode) {
			continue
		}
		if i := strings.LastIndex(r.ResourceCode, "-"); i > 0 {
			prefix := r.ResourceCode[:i+1]
			if n, ok := CodeSeqOf(prefix, r.ResourceCode); ok && n > used[prefix] {
				used[prefix] = n
			}
		}
	}

	// 第二趟：逐行判"跳过 / 取号"。
	for _, r := range ordered {
		row := PositionRestagePlanRow{
			ResourceID:      r.ID,
			Dom:             r.Dom,
			Name:            r.Name,
			ResourceType:    r.ResourceType,
			SiteCode:        strings.TrimSpace(r.SiteCode),
			OldPositionCode: r.EquipPositionCode, // 原样（会进 CAS 谓词，见字段注释）
			OldCode:         r.ResourceCode,
		}
		// ① 已达标（幂等：已 AZ 的行不再进计划，重跑 applied=0 —— 不靠 CAS 报 conflict）。
		if isTarget(r.ResourceCode) {
			skippedExisting++
			row.Skip, row.Reason = true, RestageReasonAlreadyTarget
			plan = append(plan, row)
			continue
		}
		// ② 缺元数据（system / equ_name / 旧位置码三段）：与 `recode` 的
		//    skippedMissing 同纪律 —— 口径判在**映射之前**，所以"缺段"的行一律归
		//    skippedMissing，不会因为站点没映射而跑到另一个桶里（47 的 17 行 =
		//    T-66c 未补码的那 17 行，同集合）。
		//
		//    旧位置码缺（空串 / 形态非法）也算缺：它是两列 CAS 的谓词之一，空串
		//    谓词既不能改（store 侧 ErrInvalid）也不能回滚。
		system := ""
		if systemOf != nil {
			system = systemOf(r)
		}
		equ := strings.ToUpper(strings.TrimSpace(r.EquipNameCode))
		oldPosNorm := strings.ToUpper(strings.TrimSpace(r.EquipPositionCode))
		if !ValidSystemCode(system) || !ValidDictCode(DictTypeEquName, equ) ||
			!ValidDictCode(DictTypeEquPosition, oldPosNorm) {
			skippedMissing++
			row.Skip, row.Reason = true, RestageReasonMissingMeta
			plan = append(plan, row)
			continue
		}
		// ③ 位置段来自**站点映射**（不读行上的旧列）。
		pos, posReason := "", ""
		if posOf != nil {
			pos, posReason = posOf(r)
		}
		if !IsAzigPositionCode(pos) {
			reason := restageSkipReasonOf(posReason)
			if reason == RestageReasonMissingMeta {
				skippedMissing++
			} else {
				skippedNoMapping++
				reason = RestageReasonNoMapping
			}
			row.Skip, row.Reason = true, reason
			plan = append(plan, row)
			continue
		}
		// ④ 取号：同前缀顺延 +1（与 ApproveCodeRequest / PlanProvinceCodeAssignments 同规则）。
		prefix := system + "-" + equ + "-" + pos + "-"
		seq := used[prefix] + 1
		if seq > MaxCodeSeq {
			// 四位十进制用完：算不出号，与 `recode` 同归 skippedMissing。
			skippedMissing++
			row.Skip, row.Reason = true, RestageReasonSeqExhausted
			plan = append(plan, row)
			continue
		}
		used[prefix] = seq
		row.NewPositionCode = pos
		row.NewCode = fmt.Sprintf("%s%04d", prefix, seq)
		plan = append(plan, row)
	}
	return plan, skippedExisting, skippedMissing, skippedNoMapping
}

// restageSkipReasonOf 把 posOf 给的 reason 归一进跳过原因的闭集。
//
// 只有 `missing_meta` 会被原样保留（那是"缺段"桶，计数要落到 skippedMissing）；
// 其余一切（空串 / `no_mapping` / 手写的乱值）都归 `no_mapping` —— reason 列
// 必须是闭集，操作者要能按它 filter，不能出现"第 3 方发明的第 5 个词"。
func restageSkipReasonOf(reason string) string {
	if strings.TrimSpace(reason) == RestageReasonMissingMeta {
		return RestageReasonMissingMeta
	}
	return RestageReasonNoMapping
}

// CountRestageByPrefix 按前缀汇总**要改的**计划行：每个前缀的行数 + 分到的号段。
//
// 跳过行（Skip=true）不进统计 —— 它的 NewCode 是空串，进不了号段统计，硬算
// 只会得到一串 (none)。口径与 `recode` 的 `CountPlanByPrefix` 一致（同一个
// `RecodeCount` 类型，摘要格式才可比对）。
func CountRestageByPrefix(plan []PositionRestagePlanRow) []RecodeCount {
	type acc struct {
		count       int
		first, last int
	}
	byPrefix := map[string]*acc{}
	for _, p := range plan {
		if p.Skip || p.NewCode == "" {
			continue
		}
		i := strings.LastIndex(p.NewCode, "-")
		if i <= 0 {
			continue
		}
		prefix := p.NewCode[:i+1]
		seq, ok := CodeSeqOf(prefix, p.NewCode)
		if !ok {
			continue
		}
		a, found := byPrefix[prefix]
		if !found {
			byPrefix[prefix] = &acc{count: 1, first: seq, last: seq}
			continue
		}
		a.count++
		if seq < a.first {
			a.first = seq
		}
		if seq > a.last {
			a.last = seq
		}
	}
	out := make([]RecodeCount, 0, len(byPrefix))
	for prefix, a := range byPrefix {
		out = append(out, RecodeCount{
			Key: prefix, Count: a.count,
			Range: fmt.Sprintf("%04d-%04d", a.first, a.last),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// RestageSamples 取前 limit 条**要改的**计划行做摘要样例（跳过行不上样例：
// 它没有 new_code，打了也只是噪声）。
func RestageSamples(plan []PositionRestagePlanRow, limit int) []PositionRestagePlanRow {
	if limit <= 0 {
		return nil
	}
	out := make([]PositionRestagePlanRow, 0, limit)
	for _, p := range plan {
		if p.Skip {
			continue
		}
		out = append(out, p)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// RestagePlanSummary 是一次 restage dry-run / apply 的摘要（CLI 打到 stderr）。
//
// 与 `RecodePlanSummary` 分开而不是复用：C2 多一个 `skippedNoMapping` 桶
// （站点无映射 —— 那是"映射文件错了"的唯一信号，摘要里必须有），硬塞进
// recode 的结构体就会改动 T-66b 的摘要口径（回归面）。
type RestagePlanSummary struct {
	Mode             string
	Total            int
	Planned          int
	Applied          int
	SkippedExisting  int
	SkippedMissing   int
	SkippedNoMapping int
	Conflicts        int
	ByPrefix         []RecodeCount
	ByResourceType   []RecodeCount
	UnmappedTypes    []string
	// Sample 是前若干条要改的计划行（CLI 传前 20 条）。
	Sample []PositionRestagePlanRow
	// OutPath 是 --out 落在哪（摘要里必须打，否则操作者不知道该去 cp 哪个文件）。
	OutPath string
}

// FormatRestageSummary 把摘要渲染成 stderr 上的那几行文本（纯函数，便于本地断言）。
//
// 格式与 `FormatRecodeSummary` 同形（`key=value` 一行汇总 + 缩进分组 + 样例 +
// out 路径），只多 `skippedNoMapping` 一段；**不打时间戳** —— 摘要要能在 47 的
// 两次 dry-run 之间直接 diff（docs/21 §4.4 的必查项就是对着这行数字核的）。
func FormatRestageSummary(s RestagePlanSummary) string {
	var b strings.Builder
	mode := s.Mode
	if mode == "" {
		mode = "dry-run"
	}
	fmt.Fprintf(&b, "restage-province-codes: %s\n", mode)
	fmt.Fprintf(&b,
		"total=%d planned=%d applied=%d skippedExisting=%d skippedMissing=%d skippedNoMapping=%d conflicts=%d\n",
		s.Total, s.Planned, s.Applied, s.SkippedExisting, s.SkippedMissing,
		s.SkippedNoMapping, s.Conflicts)
	b.WriteString("by_prefix:\n")
	if len(s.ByPrefix) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, c := range s.ByPrefix {
		if c.Range != "" {
			fmt.Fprintf(&b, "  %s %d (%s)\n", c.Key, c.Count, c.Range)
			continue
		}
		fmt.Fprintf(&b, "  %s %d\n", c.Key, c.Count)
	}
	b.WriteString("by_resource_type:\n")
	if len(s.ByResourceType) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, c := range s.ByResourceType {
		fmt.Fprintf(&b, "  %s %d\n", c.Key, c.Count)
	}
	b.WriteString("unmapped_types: ")
	if len(s.UnmappedTypes) == 0 {
		b.WriteString("(none)")
	} else {
		b.WriteString(strings.Join(s.UnmappedTypes, ", "))
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "sample (first %d):\n", len(s.Sample))
	if len(s.Sample) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, p := range s.Sample {
		fmt.Fprintf(&b, "  id=%d dom=%s site=%s %s -> %s (pos=%s)\n",
			p.ResourceID, p.Dom, p.SiteCode, p.OldCode, p.NewCode, p.NewPositionCode)
	}
	if s.OutPath != "" {
		fmt.Fprintf(&b, "out: %s\n", s.OutPath)
	}
	return b.String()
}
