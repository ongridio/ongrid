package mechops

// ---------------------------------------------------------------------------
// T-66b 的纯逻辑验证（本机可跑）：映射表全表 + 摘要格式
//
// 映射表是"哪个资源类型归哪个系统"的唯一出处（docs/15 §6.3）。这张表错了，后果
// 是一批设备的主码印上标签之后才发现段位不对 —— 所以整表逐个钉住，包括
// **必须返回空**的那一类（service_area_device / 表外类型 / 空串）。
// ---------------------------------------------------------------------------

import (
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestSystemCodeOfResourceTypeWholeTable：内置 13 类逐条 + 未确认/表外/空串。
func TestSystemCodeOfResourceTypeWholeTable(t *testing.T) {
	cases := []struct {
		rt   string
		want string
	}{
		// XT1 监控
		{"camera", "XT1"},
		{"vms", "XT1"},
		// XT2 收费
		{"lane_device", "XT2"},
		{"gantry_device", "XT2"},
		// XT3 通信
		{"network_device", "XT3"},
		// XT4 供配电
		{"power_device", "XT4"},
		// XT5 隧道机电
		{"tunnel_device", "XT5"},
		// XT9 其他
		{"server", "XT9"},
		{"database", "XT9"},
		{"middleware", "XT9"},
		{"business_app", "XT9"},
		{"datacenter_env", "XT9"},
		// 未确认（docs/15 §4.1「仍未确认」清单）：必须是空 —— 猜一个值等于把
		// 业务决策写死在映射表里。
		{"service_area_device", ""},
		// 表外（运营自建类型 FR-101）
		{"custom_type", ""},
		{"", ""},
		{"   ", ""},
		// 大小写 / 空白归一
		{" Camera ", "XT1"},
		{"TUNNEL_DEVICE", "XT5"},
		{"  vms  ", "XT1"},
	}
	for _, c := range cases {
		if got := SystemCodeOfResourceType(c.rt); got != c.want {
			t.Errorf("SystemCodeOfResourceType(%q) = %q, want %q", c.rt, got, c.want)
		}
	}
}

// TestSystemCodeOfResourceTypeCoversBuiltinTable：映射表里的每个值都必须是
// 系统码闭集里的（XT1~XT5 / XT9），否则规划出来的主码连自己的格式校验都过不了。
func TestSystemCodeOfResourceTypeCoversBuiltinTable(t *testing.T) {
	for rt, code := range systemCodeByResourceType {
		if !ValidSystemCode(code) {
			t.Errorf("表里 %q → %q 不在系统码闭集 %v 里", rt, code, SystemCodes())
		}
		if got := SystemCodeOfResourceType(rt); got != code {
			t.Errorf("表里 %q → %q，但函数返回 %q（查表路径与表不一致）", rt, code, got)
		}
	}
	// 未确认的类型**不能**在表里（在表里就等于"已经确认了"）。
	if _, ok := systemCodeByResourceType["service_area_device"]; ok {
		t.Error("service_area_device 不该在映射表里：它的 system_code 尚未确认（docs/15 §4.1）")
	}
}

// TestCountResourcesByType：by_resource_type 与 unmapped_types 的分布统计。
func TestCountResourcesByType(t *testing.T) {
	rows := []*mechops.Resource{
		{ID: 1, ResourceType: "tunnel_device"},
		{ID: 2, ResourceType: "tunnel_device"},
		{ID: 3, ResourceType: "camera"},
		{ID: 4, ResourceType: "service_area_device"},
		{ID: 5, ResourceType: "custom_type"},
		nil, // 防御：规划会跳过 nil，统计也不能 panic
	}
	counts, unmapped := CountResourcesByType(rows)
	wantCounts := []RecodeCount{
		{Key: "camera", Count: 1},
		{Key: "custom_type", Count: 1},
		{Key: "service_area_device", Count: 1},
		{Key: "tunnel_device", Count: 2},
	}
	if len(counts) != len(wantCounts) {
		t.Fatalf("by_resource_type = %v, want %v", counts, wantCounts)
	}
	for i, w := range wantCounts {
		if counts[i] != w {
			t.Errorf("by_resource_type[%d] = %+v, want %+v（必须按 key 升序）", i, counts[i], w)
		}
	}
	if len(unmapped) != 2 || unmapped[0] != "custom_type" || unmapped[1] != "service_area_device" {
		t.Errorf("unmapped_types = %v, want [custom_type service_area_device]", unmapped)
	}
}

// TestCountPlanByPrefix：按前缀汇总条数与号段。
func TestCountPlanByPrefix(t *testing.T) {
	plan := []ProvinceCodePlanRow{
		{ResourceID: 1, NewCode: "XT5-SB010-ST-T01-0001"},
		{ResourceID: 2, NewCode: "XT5-SB010-ST-T01-0002"},
		{ResourceID: 3, NewCode: "XT1-SB020-ST-C01-0001"},
		{ResourceID: 4, NewCode: "XT5-SB010-ST-T01-0005"},
	}
	got := CountPlanByPrefix(plan)
	if len(got) != 2 {
		t.Fatalf("by_prefix = %v, want 2 个前缀", got)
	}
	// 按前缀升序：XT1… 在 XT5… 之前。
	if got[0].Key != "XT1-SB020-ST-C01-" || got[0].Count != 1 || got[0].Range != "0001-0001" {
		t.Errorf("by_prefix[0] = %+v, want XT1-SB020-ST-C01- 1 (0001-0001)", got[0])
	}
	if got[1].Key != "XT5-SB010-ST-T01-" || got[1].Count != 3 || got[1].Range != "0001-0005" {
		t.Errorf("by_prefix[1] = %+v, want XT5-SB010-ST-T01- 3 (0001-0005)", got[1])
	}
	if empty := CountPlanByPrefix(nil); len(empty) != 0 {
		t.Errorf("空计划应得空切片，got %v", empty)
	}
}

// TestFormatRecodeSummary 断言 stderr 摘要的字段齐全（47 上的 dry-run 结论就是
// 这份文本 — 它必须能在本地被钉住）。
func TestFormatRecodeSummary(t *testing.T) {
	out := FormatRecodeSummary(RecodePlanSummary{
		Mode: "dry-run", Total: 151, Planned: 0, Applied: 0,
		SkippedExisting: 1, SkippedMissing: 150, Conflicts: 0,
		ByPrefix:       []RecodeCount{{Key: "XT5-SB010-ST-T01-", Count: 3, Range: "0001-0003"}},
		ByResourceType: []RecodeCount{{Key: "tunnel_device", Count: 120}, {Key: "camera", Count: 31}},
		UnmappedTypes:  []string{"service_area_device"},
		Sample: []ProvinceCodePlanRow{{
			ResourceID: 12, Dom: "dom:2", Name: "射流风机 1#",
			OldCode: "FAN-001", NewCode: "XT5-SB010-ST-T01-0001",
		}},
		OutPath: "./recode.csv",
	})
	for _, want := range []string{
		"recode-province-codes: dry-run",
		"total=151 planned=0 applied=0 skippedExisting=1 skippedMissing=150 conflicts=0",
		"by_prefix:",
		"XT5-SB010-ST-T01- 3 (0001-0003)",
		"by_resource_type:",
		"tunnel_device 120",
		"unmapped_types: service_area_device",
		"id=12 dom=dom:2 FAN-001 -> XT5-SB010-ST-T01-0001 (射流风机 1#)",
		"out: ./recode.csv",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("摘要里缺少 %q：\n%s", want, out)
		}
	}
	// 空分组 / 无未映射类型时不能留一个空列表让人猜"是没跑还是 0 条"。
	sparse := FormatRecodeSummary(RecodePlanSummary{Mode: "apply", Total: 3, Planned: 0})
	for _, want := range []string{"(none)", "unmapped_types: (none)", "sample (first 0):"} {
		if !strings.Contains(sparse, want) {
			t.Errorf("空摘要里缺少 %q：\n%s", want, sparse)
		}
	}
	// Mode 缺省是 dry-run（最保守的那个口径）。
	if got := FormatRecodeSummary(RecodePlanSummary{}); !strings.HasPrefix(got, "recode-province-codes: dry-run") {
		t.Errorf("Mode 缺省应为 dry-run，got：%q", got)
	}
}
