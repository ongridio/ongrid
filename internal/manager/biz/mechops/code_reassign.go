package mechops

// ---------------------------------------------------------------------------
// T-66b：主码全量重赋（`ongrid recode-province-codes`）的**纯逻辑**一半
//
// 本文件不碰数据库、不读环境变量：一张"resource_type → 系统码"的映射表，
// 加两个把规划结果汇总成可读摘要的纯函数。CLI（cmd/ongrid/recode_province_codes.go）
// 只做编排（取数 / 规划 / CAS 落库 / 审计 / CSV），所以这些口径在本地就能整表测。
//
// 为什么映射表在 biz 而不是 CLI：system_code 是 FR-108 的业务口径（PD-02 的
// 主码第一段），它属于领域知识，不属于某个命令行工具。将来 T-66c 把它挪进
// 字典（位置码字典出 AZ6 位版本）时，改的还是这个文件。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// systemCodeByResourceType 是内置 13 类资源 → 省标系统码（XT1~XT5 / XT9）的映射。
//
// 口径来源（docs/15 §6.3）：系统码的闭集在 code_request_rule.go（XT1 监控 /
// XT2 收费 / XT3 通信 / XT4 供配电 / XT5 隧道机电 / XT9 其他），本表只回答
// "这一类设备属于哪个系统"。
//
// **`service_area_device`（服务区设备）默认落 XT9（其他）**：归属系统原在「仍未
// 确认」清单里（设计 §4.1 + §6.3），2026-12-19 的 S0-1 裁定把它定为默认 XT9。
// 这里只落"默认映射"这一半；服务区设备可按实际设备做单资源覆盖并留痕的口径属于
// 后续项，覆盖/审计逻辑不在本表里实现。
//
// 仍然返回 "" 的只有：运营自建类型（表外）/ 空串 —— 由 CLI 记进 `unmapped_types`
// 交给用户确认（`SystemCodeOfResourceType` 返回 "" = 未映射 = 跳过）。
var systemCodeByResourceType = map[string]string{
	// XT1 监控（视频类）
	"camera": "XT1",
	"vms":    "XT1",
	// XT2 收费（车道 / 门架）
	"lane_device":   "XT2",
	"gantry_device": "XT2",
	// XT3 通信
	"network_device": "XT3",
	// XT4 供配电
	"power_device": "XT4",
	// XT5 隧道机电
	"tunnel_device": "XT5",
	// XT9 其他（机房与 IT 底座）
	"server":         SystemCodeOther,
	"database":       SystemCodeOther,
	"middleware":     SystemCodeOther,
	"business_app":   SystemCodeOther,
	"datacenter_env": SystemCodeOther,
	// XT9 其他（服务区设备：S0-1 裁定的默认兜底，单资源覆盖留待后续）
	"service_area_device": SystemCodeOther,
}

// SystemCodeOfResourceType 返回该资源类型的省标系统码（"" = 映射不到 → 跳过）。
//
// 大小写与两端空白归一（`" Camera "` → XT1）：resource_type 在库里是运营可改的
// 自由字面量，而主码的第一段只能是大写闭集值 —— 归一一次比在每个调用点各写一次
// 可靠。空串与表外类型返回 ""（调用方据此记 skippedMissing / unmapped_types）。
func SystemCodeOfResourceType(rt string) string {
	key := strings.ToLower(strings.TrimSpace(rt))
	if key == "" {
		return ""
	}
	return systemCodeByResourceType[key]
}

// RecodeCount 是摘要里的一个分组计数（by_prefix / by_resource_type）。
type RecodeCount struct {
	// Key 是分组键：by_prefix 是主码前缀（含尾部 "-"），by_resource_type 是类型名。
	Key string `json:"key"`
	// Count 是该分组的行数。
	Count int `json:"count"`
	// Range 只有 by_prefix 用：该号段的起止序号（"0001-0003"）；其它分组为空。
	Range string `json:"range,omitempty"`
}

// RecodePlanSummary 是一次 dry-run / apply 的摘要（CLI 打到 stderr）。
//
// 为什么摘要要留在纯逻辑里：47 上 dry-run 的结论（planned=0 / skippedMissing=150
// 这一组数字）是**要交用户确认**的交付物，所以它的格式必须能在本地断言，而不是
// 靠"在 47 上看一眼"。
type RecodePlanSummary struct {
	Mode            string
	Total           int
	Planned         int
	Applied         int
	SkippedExisting int
	SkippedMissing  int
	Conflicts       int
	ByPrefix        []RecodeCount
	ByResourceType  []RecodeCount
	UnmappedTypes   []string
	// Sample 是前若干行的样例（CLI 传前 20 行）。
	Sample []ProvinceCodePlanRow
	// OutPath 是 --out 落在哪（摘要里必须打，否则操作者不知道该去 cp 哪个文件）。
	OutPath string
}

// CountResourcesByType 按 resource_type 统计行数，并单独列出映射不到系统码的类型。
//
// 这两张表是 47 上**唯一**能确认"真实取值分布"的手段（本机连不到 47 的库）：
// by_resource_type 说明台账里有哪些类型，unmapped_types 说明哪些类型这次没被
// 处理。映射表若与实际不符，改的是 systemCodeByResourceType 那张表。
//
// 两个返回值都按 key 升序：stderr 上的摘要要能在两次运行之间直接 diff。
func CountResourcesByType(rows []*mechops.Resource) (counts []RecodeCount, unmapped []string) {
	byType := map[string]int{}
	unmappedSet := map[string]struct{}{}
	for _, r := range rows {
		if r == nil {
			continue
		}
		key := strings.TrimSpace(r.ResourceType)
		byType[key]++
		if SystemCodeOfResourceType(key) == "" {
			unmappedSet[key] = struct{}{}
		}
	}
	counts = make([]RecodeCount, 0, len(byType))
	for k, n := range byType {
		counts = append(counts, RecodeCount{Key: k, Count: n})
	}
	sort.Slice(counts, func(i, j int) bool { return counts[i].Key < counts[j].Key })
	unmapped = make([]string, 0, len(unmappedSet))
	for k := range unmappedSet {
		unmapped = append(unmapped, k)
	}
	sort.Strings(unmapped)
	return counts, unmapped
}

// CountPlanByPrefix 按主码前缀汇总计划行：每个前缀的行数 + 分到的号段。
func CountPlanByPrefix(plan []ProvinceCodePlanRow) []RecodeCount {
	type acc struct {
		count       int
		first, last int
	}
	byPrefix := map[string]*acc{}
	for _, p := range plan {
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

// FormatRecodeSummary 把摘要渲染成 stderr 上的那几行文本（纯函数，便于本地断言）。
//
// 格式约定：`key=value` 一行汇总 + 缩进的分组表 + 样例 + out 路径。**不打时间戳**
// —— 摘要要能在 47 的两次 dry-run 之间直接 diff。
func FormatRecodeSummary(s RecodePlanSummary) string {
	var b strings.Builder
	mode := s.Mode
	if mode == "" {
		mode = "dry-run"
	}
	fmt.Fprintf(&b, "recode-province-codes: %s\n", mode)
	fmt.Fprintf(&b, "total=%d planned=%d applied=%d skippedExisting=%d skippedMissing=%d conflicts=%d\n",
		s.Total, s.Planned, s.Applied, s.SkippedExisting, s.SkippedMissing, s.Conflicts)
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
		fmt.Fprintf(&b, "  id=%d dom=%s %s -> %s (%s)\n", p.ResourceID, p.Dom, p.OldCode, p.NewCode, p.Name)
	}
	if s.OutPath != "" {
		fmt.Fprintf(&b, "out: %s\n", s.OutPath)
	}
	return b.String()
}
