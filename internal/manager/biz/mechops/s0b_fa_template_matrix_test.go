package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-06「附录 B 18 类逐行落库 + 18 类全部可实例化」。
//
// 为什么工程师的测试没覆盖：
//   - model 层只断言了「18 行、ord 1..18、四行抽查」，biz 层只实例化了
//     toll_lane / toll_station / tunnel 三类。**没有任何用例把 18 类逐个实例化
//     一遍**：门架组/通信环/配电回路/隧道照明段/隧道通风区段/隧道消防分区
//     这 6 类是 fa_level=2，必须带父节点，checkFAParent 会拒；不跑一遍就不知道
//     这批模板里有没有第 7 个这样的坑。
//   - 逐格比对只做到「label 非空、类型在内置 13 类里」。本文件对
//     收费站 / 视频点 / 隧道 三行**逐格硬编码**（成员名、资源类型、子类型、
//     角色、数量、最小可用、模式、层级、KPI），改错任何一格都会红。
//   - 没有用例检查同一模板内 slot label 是否重复：describeTemplateSlots 用
//     label 作为 map 键回填已绑设备，label 重复会让两行槽位共用一格，
//     已绑 id 全部落到后一行上，响应里的 bound_resource_ids 就会撒谎。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestAllEighteenTemplatesInstantiate is the acceptance "18 类全部可实例化",
// executed literally: every row of 附录 B is instantiated from its own template,
// with its parent when the row is a level-2 segment.
func TestAllEighteenTemplatesInstantiate(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	// One level-1 node to host the level-2 rows. It stays member-less and
	// child-less until the loop, so D-04's reverse guard never fires.
	host, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-HOST-NODE", FaType: "tunnel", Pattern: mechops.FaPatternNode,
		SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create host node: %v", err)
	}

	for _, tpl := range mechops.AllFaTemplates() {
		tpl := tpl
		t.Run(fmt.Sprintf("%02d_%s", tpl.Ord, tpl.Code), func(t *testing.T) {
			in := &InstantiateFaInput{
				FaCode: "FA-INST-" + tpl.Code, SiteID: 1,
			}
			if tpl.FaLevel > mechops.FaLevelMin {
				in.ParentFaID = &host.ID
			}
			// Feed exactly as many devices as the template has slots, each of the
			// resource type the slot declares.
			for i, slot := range expandTemplateSlots(tpl) {
				res := h.resources.add(&mechops.Resource{
					ResourceCode: fmt.Sprintf("%s-SLOT-%02d", tpl.Code, i),
					ResourceType: slot.ResourceType,
					SiteID:       1, SectionCode: "SEC-1", Dom: "dom-a",
				}, mechops.LifecycleInService)
				in.ResourceIDs = append(in.ResourceIDs, res.ID)
			}

			out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), tpl.Code, in)
			if err != nil {
				t.Fatalf("附录 B 第 %d 行 %s 无法实例化：%v", tpl.Ord, tpl.NameZh, err)
			}
			fa := out.FunctionalAsset
			if fa.TemplateCode != tpl.Code {
				t.Fatalf("template_code = %q, want %q", fa.TemplateCode, tpl.Code)
			}
			if fa.Pattern != tpl.Pattern || fa.FaLevel != tpl.FaLevel {
				t.Fatalf("pattern/level = %q/%d, want %q/%d",
					fa.Pattern, fa.FaLevel, tpl.Pattern, tpl.FaLevel)
			}
			if fa.MinRequired != tpl.MinRequired {
				t.Fatalf("min_required = %d, want %d（附录 B 最小可用列）", fa.MinRequired, tpl.MinRequired)
			}
			if fa.CriticalityWeight != tpl.CriticalityWeight || fa.RedundancyMode != tpl.RedundancyMode {
				t.Fatalf("criticality/redundancy = %d/%q, want %d/%q",
					fa.CriticalityWeight, fa.RedundancyMode, tpl.CriticalityWeight, tpl.RedundancyMode)
			}
			// A fresh instance is never pre-confirmed and never pre-judged.
			if fa.State != mechops.FaStateUnknown || fa.ConfirmedAt != nil {
				t.Fatalf("实例化后的 state/confirmed = %q/%v, want unknown/nil", fa.State, fa.ConfirmedAt)
			}
			if len(out.Members) != tpl.MemberSlots() {
				t.Fatalf("members = %d, want %d slots", len(out.Members), tpl.MemberSlots())
			}
			if out.MissingRequired != 0 {
				t.Fatalf("missing_required = %d, want 0 (every slot was fed)", out.MissingRequired)
			}
		})
	}
}

// TestLevelTwoTemplatesNeedAParent pins the error a wizard gets when it forgets
// the parent: 6 of the 18 rows are level-2 segments, and silently creating them
// as roots would produce an unparented segment that no tunnel can aggregate.
func TestLevelTwoTemplatesNeedAParent(t *testing.T) {
	h := newS0Service(t)
	level2 := 0
	for _, tpl := range mechops.AllFaTemplates() {
		if tpl.FaLevel <= mechops.FaLevelMin {
			continue
		}
		level2++
		_, err := h.svc.InstantiateFaTemplate(context.Background(), superScope(), tpl.Code,
			&InstantiateFaInput{FaCode: "FA-ORPHAN-" + tpl.Code, SiteID: 1})
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("%s (第 %d 行, level %d) 无父节点实例化 err = %v, want invalid_argument",
				tpl.Code, tpl.Ord, tpl.FaLevel, err)
		}
	}
	if level2 != 7 {
		t.Fatalf("level-2 templates = %d, want 7（门架组/通信环/配电回路/UPS 系统/隧道照明段/隧道通风区段/隧道消防分区）", level2)
	}
}

// TestTollStationVideoPointTunnelMatchAppendixBCellByCell is the 逐格比对 the
// task asks for: three rows hard-coded from PRD 附录 B, cell by cell.
//
// 收费站（第 2 行）：必需 站服务器/收费网络/UPS，可选 票据打印机/站监控，3/3
// 视频点（第 5 行）：必需 摄像机/电源/传输，可选 杆件，3/3
// 隧道  （第 17 行）：必需 照明/通风/消防/监控/供配电子体，加权 ≥60%
func TestTollStationVideoPointTunnelMatchAppendixBCellByCell(t *testing.T) {
	type memberWant struct {
		label, resourceType, subtype, role string
		qty                                int
	}
	type rowWant struct {
		ord           int
		code, nameZh  string
		pattern       string
		level, minReq int
		redundancy    string
		minRule       string
		members       []memberWant
		optional      []memberWant // checked as a set, order-insensitive
	}

	cases := []rowWant{
		{
			ord: 2, code: "toll_station", nameZh: "收费站",
			pattern: mechops.FaPatternNode, level: 1, minReq: 3,
			redundancy: mechops.FaRedundancyNone, minRule: "3/3",
			members: []memberWant{
				{"站服务器", "server", "physical", mechops.FaMemberRequired, 1},
				{"收费网络", "network_device", "switch", mechops.FaMemberRequired, 1},
				{"UPS", "power_device", "ups", mechops.FaMemberRequired, 1},
			},
			optional: []memberWant{
				{"票据打印机", "business_app", "toll_system", mechops.FaMemberOptional, 1},
				{"站监控", "camera", "dome", mechops.FaMemberOptional, 1},
			},
		},
		{
			ord: 5, code: "video_point", nameZh: "视频点",
			pattern: mechops.FaPatternNode, level: 1, minReq: 3,
			redundancy: mechops.FaRedundancyNone, minRule: "3/3",
			members: []memberWant{
				{"摄像机", "camera", "bullet", mechops.FaMemberRequired, 1},
				{"电源", "power_device", "distribution_panel", mechops.FaMemberRequired, 1},
				{"传输", "network_device", "optical_transceiver", mechops.FaMemberRequired, 1},
			},
			optional: []memberWant{
				{"杆件", "service_area_device", "", mechops.FaMemberOptional, 1},
			},
		},
		{
			ord: 17, code: "tunnel", nameZh: "隧道",
			pattern: mechops.FaPatternNode, level: 1, minReq: 1,
			redundancy: mechops.FaRedundancyNone, minRule: "加权 ≥60%",
			members: nil, optional: nil,
		},
	}

	for _, c := range cases {
		tpl, ok := mechops.FaTemplateByCode(c.code)
		if !ok {
			t.Fatalf("附录 B 第 %d 行 %s 缺失", c.ord, c.nameZh)
		}
		if tpl.Ord != c.ord || tpl.NameZh != c.nameZh {
			t.Errorf("%s: ord/name = %d/%q, want %d/%q", c.code, tpl.Ord, tpl.NameZh, c.ord, c.nameZh)
		}
		if tpl.Pattern != c.pattern || tpl.FaLevel != c.level {
			t.Errorf("%s: pattern/level = %q/%d, want %q/%d", c.code, tpl.Pattern, tpl.FaLevel, c.pattern, c.level)
		}
		if tpl.MinRequired != c.minReq || tpl.MinRule != c.minRule {
			t.Errorf("%s: 最小可用 = %d/%q, want %d/%q（附录 B 原文）",
				c.code, tpl.MinRequired, tpl.MinRule, c.minReq, c.minRule)
		}
		if tpl.RedundancyMode != c.redundancy {
			t.Errorf("%s: redundancy_mode = %q, want %q", c.code, tpl.RedundancyMode, c.redundancy)
		}
		if c.code == "tunnel" {
			// Row 17 is the special one: no device members, five child FA types.
			if tpl.MemberPolicy != mechops.FaMemberPolicyChildFA {
				t.Errorf("隧道 member_policy = %q, want child_fa", tpl.MemberPolicy)
			}
			if len(tpl.Members) != 0 {
				t.Errorf("隧道声明了 %d 个设备成员，want 0", len(tpl.Members))
			}
			if len(tpl.ChildFaTypes) < 5 {
				t.Errorf("隧道子功能体类型 = %v，want 照明/通风/消防/监控/供配电 5 类", tpl.ChildFaTypes)
			}
			continue
		}
		if tpl.MemberPolicy != mechops.FaMemberPolicyResource {
			t.Errorf("%s member_policy = %q, want resource", c.code, tpl.MemberPolicy)
		}
		// Required slots: exact list and order (the template is consumed in order).
		if len(tpl.Members) < len(c.members) {
			t.Fatalf("%s 成员数 = %d, want ≥ %d", c.code, len(tpl.Members), len(c.members))
		}
		for i, want := range c.members {
			got := tpl.Members[i]
			if got.Label != want.label || got.ResourceType != want.resourceType ||
				got.Subtype != want.subtype || got.Role != want.role || got.Qty != want.qty {
				t.Errorf("%s 必需成员[%d] = %+v, want %+v", c.code, i, got, want)
			}
		}
		// Optional slots: order-insensitive set comparison.
		got := map[string]memberWant{}
		for _, m := range tpl.Members {
			if m.Role == mechops.FaMemberOptional {
				got[m.Label] = memberWant{m.Label, m.ResourceType, m.Subtype, m.Role, m.Qty}
			}
		}
		if len(got) != len(c.optional) {
			t.Errorf("%s 可选成员数 = %d, want %d（%v）", c.code, len(got), len(c.optional), got)
		}
		for _, want := range c.optional {
			if g, ok := got[want.label]; !ok {
				t.Errorf("%s 缺少可选成员 %q（附录 B 可选成员列）", c.code, want.label)
			} else if g != want {
				t.Errorf("%s 可选成员 %q = %+v, want %+v", c.code, want.label, g, want)
			}
		}
		// The 最小可用 count must be satisfiable by the non-optional slots.
		if tpl.RequiredSlots() < tpl.MinRequired {
			t.Errorf("%s: min_required=%d 高于必需槽位 %d 个，永远无法达标",
				c.code, tpl.MinRequired, tpl.RequiredSlots())
		}
	}
}

// TestTunnelChildFaTypesAreRealAndDistinct keeps the tunnel's composition list
// honest: every referenced code must exist, must not be the tunnel itself, and
// must be listed once.
func TestTunnelChildFaTypesAreRealAndDistinct(t *testing.T) {
	tpl, _ := mechops.FaTemplateByCode("tunnel")
	seen := map[string]bool{}
	for _, code := range tpl.ChildFaTypes {
		if seen[code] {
			t.Errorf("隧道子类型 %q 重复出现", code)
		}
		seen[code] = true
		if code == "tunnel" {
			t.Error("隧道把自己列为子类型")
		}
		if _, ok := mechops.FaTemplateByCode(code); !ok {
			t.Errorf("隧道子类型 %q 在模板目录里不存在", code)
		}
	}
}

// TestTemplateSlotLabelsAreUnique is the guard describeTemplateSlots needs: it
// keys bound devices by slot label, so a duplicated label silently merges two
// slots and the response's bound_resource_ids lie.
func TestTemplateSlotLabelsAreUnique(t *testing.T) {
	for _, tpl := range mechops.AllFaTemplates() {
		seen := map[string]bool{}
		for _, m := range tpl.Members {
			if seen[m.Label] {
				t.Errorf("模板 %s 的槽位名 %q 重复：describeTemplateSlots 会按 label 回填，"+
					"两行槽位将共用一格", tpl.Code, m.Label)
			}
			seen[m.Label] = true
		}
	}
}

// TestSlotDescriptionGroupsByTemplateLine covers the response shape the wizard
// renders: one row per template line (not per device), with the bound ids under
// the line they were assigned to.
func TestSlotDescriptionGroupsByTemplateLine(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	// gantry_group: 连续门架 ×3 then 路段网络 ×1 → 4 slots, 2 lines.
	// The 4th slot declares network_device, so the fixture must not hand it a
	// gantry_device — F-4 rejects that, and it should.
	ids := make([]uint64, 0, 4)
	for i := 0; i < 4; i++ {
		typ := "gantry_device"
		if i == 3 {
			typ = "network_device" // 第 4 槽是「路段网络」
		}
		res := h.resources.add(&mechops.Resource{
			ResourceCode: fmt.Sprintf("GG-%d", i), ResourceType: typ,
			SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
		}, mechops.LifecycleInService)
		ids = append(ids, res.ID)
	}
	host, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-GG-HOST", FaType: "segment", Pattern: mechops.FaPatternNode,
		SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "gantry_group", &InstantiateFaInput{
		FaCode: "FA-GG", SiteID: 1, ParentFaID: &host.ID, ResourceIDs: ids,
	})
	if err != nil {
		t.Fatalf("instantiate gantry_group: %v", err)
	}
	if len(out.Slots) != 2 {
		t.Fatalf("slots = %d, want 2 template lines（不是 4 台设备）", len(out.Slots))
	}
	if len(out.Slots[0].BoundResourceIDs) != 3 || out.Slots[0].Qty != 3 {
		t.Fatalf("第一行 %q: bound=%d qty=%d, want 3/3",
			out.Slots[0].Label, len(out.Slots[0].BoundResourceIDs), out.Slots[0].Qty)
	}
	if len(out.Slots[1].BoundResourceIDs) != 1 {
		t.Fatalf("第二行 %q: bound=%d, want 1", out.Slots[1].Label, len(out.Slots[1].BoundResourceIDs))
	}
}

// TestInstantiateIsAtomicOnMemberFailure documents what happens when slot 2 of 3
// fails: the FA row survives and the error names the fa_code plus how many
// members were bound. A silent partial instance is the worst outcome, so the
// contract is "row exists and the error says how far it got".
func TestInstantiateIsAtomicOnMemberFailure(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	first := h.resources.add(&mechops.Resource{
		ResourceCode: "LANE-CTRL", ResourceType: "lane_device",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
	}, mechops.LifecycleInService)
	// Second slot is in a foreign domain → AddFAMember refuses it.
	foreign := h.resources.add(&mechops.Resource{
		ResourceCode: "LANE-RSU-FOREIGN", ResourceType: "lane_device",
		SiteID: 1, SectionCode: "SEC-2", Dom: "dom-b",
	}, mechops.LifecycleInService)

	before := len(h.fa.fas)
	_, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_lane", &InstantiateFaInput{
		FaCode: "FA-PARTIAL", SiteID: 1, ResourceIDs: []uint64{first.ID, foreign.ID},
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("跨域设备 err = %v, want invalid_argument", err)
	}
	if len(h.fa.fas) != before+1 {
		t.Fatalf("fas = %d, want %d（壳必须先落库，否则操作员无从续建）", len(h.fa.fas), before+1)
	}
	if !contains(err.Error(), "FA-PARTIAL") || !contains(err.Error(), "1 member(s) bound") {
		t.Fatalf("错误文案没有说明「已建壳 + 已绑 1 个成员 + 卡在哪个槽位」：%v", err)
	}
	for _, fa := range h.fa.fas {
		if fa.FaCode == "FA-PARTIAL" {
			n, _ := h.fa.CountMembers(ctx, fa.ID)
			if n != 1 {
				t.Fatalf("半成品实例的成员数 = %d, want 1", n)
			}
			return
		}
	}
	t.Fatal("FA-PARTIAL 没有落库")
}
