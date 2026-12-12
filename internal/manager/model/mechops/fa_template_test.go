package mechops

import (
	"testing"
)

// builtinTypeNames is the 13-type catalog of PRD 3.1, duplicated here on
// purpose: the template catalog must stay inside it, and a test that imported
// the seeded rows from store/ would create an import cycle (store → model).
var builtinTypeNames = map[string]bool{
	"server": true, "database": true, "middleware": true, "business_app": true,
	"camera": true, "vms": true, "tunnel_device": true, "network_device": true,
	"datacenter_env": true, "lane_device": true, "gantry_device": true,
	"power_device": true, "service_area_device": true,
}

// TestFaTemplateCatalogMatchesAppendixB is T-06's "PRD 附录 B 18 类逐行落库":
// 18 rows, numbered 1..18 without gaps, each carrying a traceable 最小可用
// wording (MinRule) so a reviewer can diff the table against this file.
func TestFaTemplateCatalogMatchesAppendixB(t *testing.T) {
	all := AllFaTemplates()
	if len(all) != 18 {
		t.Fatalf("templates = %d, want 18 (PRD 附录 B 一期)", len(all))
	}
	byOrd := map[int]FaTemplate{}
	codes := map[string]bool{}
	for _, tpl := range all {
		if tpl.Ord < 1 || tpl.Ord > 18 {
			t.Errorf("template %s has ord %d, want 1..18", tpl.Code, tpl.Ord)
		}
		if _, dup := byOrd[tpl.Ord]; dup {
			t.Errorf("ord %d is used twice", tpl.Ord)
		}
		byOrd[tpl.Ord] = tpl
		if codes[tpl.Code] {
			t.Errorf("template code %q is duplicated", tpl.Code)
		}
		codes[tpl.Code] = true
		if tpl.NameZh == "" || tpl.NameEn == "" || tpl.FaType == "" {
			t.Errorf("template %s has an empty name or fa_type", tpl.Code)
		}
		if tpl.MinRule == "" {
			t.Errorf("template %s does not record the 最小可用 wording from 附录 B", tpl.Code)
		}
	}
	for i := 1; i <= 18; i++ {
		if _, ok := byOrd[i]; !ok {
			t.Errorf("附录 B 第 %d 行没有对应模板", i)
		}
	}
	// Spot-check the four rows whose wording is most load-bearing, so a careless
	// edit that renumbers the table cannot pass silently.
	wantOrd := map[int]string{1: "toll_lane", 3: "etc_gantry", 17: "tunnel", 18: "core_system"}
	for ord, code := range wantOrd {
		if byOrd[ord].Code != code {
			t.Errorf("附录 B 第 %d 行 = %s, want %s", ord, byOrd[ord].Code, code)
		}
	}
}

// TestFaTemplateMembersAreModelable checks every member slot against the
// modeling rules the use case enforces later: it must reference a built-in
// resource type, use a valid role, and a redundant slot must name its group.
func TestFaTemplateMembersAreModelable(t *testing.T) {
	for _, tpl := range AllFaTemplates() {
		if !IsValidFaPattern(tpl.Pattern) {
			t.Errorf("template %s has invalid pattern %q", tpl.Code, tpl.Pattern)
		}
		if tpl.FaLevel < FaLevelMin || tpl.FaLevel > FaLevelMax {
			t.Errorf("template %s has fa_level %d", tpl.Code, tpl.FaLevel)
		}
		if tpl.MinRequired < FaMemberMin || tpl.MinRequired > FaMemberMax {
			t.Errorf("template %s has min_required %d, outside [1, %d]", tpl.Code, tpl.MinRequired, FaMemberMax)
		}
		if tpl.CriticalityWeight < FaCriticalityMin || tpl.CriticalityWeight > FaCriticalityMax {
			t.Errorf("template %s has criticality %d", tpl.Code, tpl.CriticalityWeight)
		}
		if !IsValidFaRedundancy(tpl.RedundancyMode) {
			t.Errorf("template %s has redundancy_mode %q", tpl.Code, tpl.RedundancyMode)
		}
		switch tpl.MemberPolicy {
		case FaMemberPolicyResource:
			if len(tpl.Members) == 0 {
				t.Errorf("template %s is device-composed but declares no member", tpl.Code)
			}
			if tpl.RequiredSlots() < tpl.MinRequired {
				t.Errorf("template %s has min_required %d above its %d non-optional slot(s)",
					tpl.Code, tpl.MinRequired, tpl.RequiredSlots())
			}
		case FaMemberPolicyChildFA:
			if len(tpl.Members) != 0 {
				t.Errorf("template %s is FA-composed and must not declare device members", tpl.Code)
			}
			if len(tpl.ChildFaTypes) == 0 {
				t.Errorf("template %s declares no child functional asset type", tpl.Code)
			}
			for _, child := range tpl.ChildFaTypes {
				if _, ok := FaTemplateByCode(child); !ok {
					t.Errorf("template %s references unknown child template %q", tpl.Code, child)
				}
			}
		default:
			t.Errorf("template %s has unknown member_policy %q", tpl.Code, tpl.MemberPolicy)
		}
		for _, m := range tpl.Members {
			if m.Label == "" {
				t.Errorf("template %s has a member without a label", tpl.Code)
			}
			if !builtinTypeNames[m.ResourceType] {
				t.Errorf("template %s member %q uses unknown resource_type %q",
					tpl.Code, m.Label, m.ResourceType)
			}
			if !IsValidFaMemberRole(m.Role) {
				t.Errorf("template %s member %q has invalid role %q", tpl.Code, m.Label, m.Role)
			}
			if m.Role == FaMemberRedundant && m.RedundancyGroup == "" {
				t.Errorf("template %s member %q is redundant without a redundancy_group", tpl.Code, m.Label)
			}
			if m.Qty < 1 {
				t.Errorf("template %s member %q has qty %d", tpl.Code, m.Label, m.Qty)
			}
			if m.Weight <= 0 || m.Weight > 1 {
				t.Errorf("template %s member %q has weight %v, want (0,1]", tpl.Code, m.Label, m.Weight)
			}
		}
		if got := tpl.MemberSlots(); got > FaMemberMax {
			t.Errorf("template %s expands to %d slots, above the %d member ceiling", tpl.Code, got, FaMemberMax)
		}
	}
}

// TestFaTemplateTunnelIsComposedOfChildFAs pins the one row that is structurally
// different: 附录 B 第 17 行 的必需成员是「照明/通风/消防/监控/供配电子体」。
func TestFaTemplateTunnelIsComposedOfChildFAs(t *testing.T) {
	tpl, ok := FaTemplateByCode("tunnel")
	if !ok {
		t.Fatal("tunnel template is missing")
	}
	if tpl.Pattern != FaPatternNode {
		t.Fatalf("tunnel pattern = %q, want node", tpl.Pattern)
	}
	if tpl.MemberPolicy != FaMemberPolicyChildFA {
		t.Fatalf("tunnel member_policy = %q, want child_fa", tpl.MemberPolicy)
	}
	if len(tpl.Members) != 0 {
		t.Fatalf("tunnel declares %d device members, want 0", len(tpl.Members))
	}
	if len(tpl.ChildFaTypes) != 5 {
		t.Fatalf("tunnel child types = %v, want the 5 sub-FAs of 附录 B 第 17 行", tpl.ChildFaTypes)
	}
}

// TestFaTemplatesByPatternFilters covers the wizard's first step.
func TestFaTemplatesByPatternFilters(t *testing.T) {
	for _, pattern := range AllFaPatterns() {
		rows := FaTemplatesByPattern(pattern)
		if len(rows) == 0 {
			t.Errorf("pattern %q has no template; the 4-pattern wizard would show an empty step", pattern)
		}
		for _, r := range rows {
			if r.Pattern != pattern {
				t.Errorf("FaTemplatesByPattern(%q) returned %s with pattern %q", pattern, r.Code, r.Pattern)
			}
		}
	}
	if got := len(FaTemplatesByPattern("")); got != 18 {
		t.Fatalf("unfiltered templates = %d, want 18", got)
	}
}
