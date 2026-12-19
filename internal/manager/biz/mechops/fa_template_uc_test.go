package mechops

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// addSecondSite registers a site in another domain, so the "copy the template to
// another centre" case is a real cross-domain copy and not a same-site re-run.
func addSecondSite(h *s0Service) {
	h.sites.sites[2] = &mechops.Site{
		ID: 2, SiteCode: "SITE-2", SectionCode: "SEC-2", Dom: "dom-b",
		SiteType: mechops.SiteTypeTunnel, NameZh: "隧道2",
	}
}

// addDevice creates one ledger device with an explicit type/subtype. QA F-4
// made the instantiate path enforce the slot's declared device kind, so fixtures
// must now carry a realistic subtype instead of an empty one.
func addDevice(t *testing.T, h *s0Service, code, resourceType, subtype, dom string, siteID uint64, section string) uint64 {
	t.Helper()
	res := h.resources.add(&mechops.Resource{
		ResourceCode: code, Name: code, ResourceType: resourceType, Subtype: subtype,
		SiteID: siteID, SectionCode: section, Dom: dom,
	}, mechops.LifecycleInService)
	return res.ID
}

// addTollLaneDevices seeds the three required devices of 附录 B 第 1 行:
// 控制器 / RSU / 栏杆机, all lane_device but with distinct subtypes.
func addTollLaneDevices(t *testing.T, h *s0Service, dom, prefix string) []uint64 {
	t.Helper()
	return []uint64{
		addDevice(t, h, prefix+"-CTRL", "lane_device", "lane_controller", dom, 1, "SEC-1"),
		addDevice(t, h, prefix+"-RSU", "lane_device", "etc_antenna", dom, 1, "SEC-1"),
		addDevice(t, h, prefix+"-BARRIER", "lane_device", "barrier_gate", dom, 1, "SEC-1"),
	}
}

// addTollStationDevices seeds 附录 B 第 2 行: 站服务器 / 收费网络 / UPS.
func addTollStationDevices(t *testing.T, h *s0Service, dom, prefix string) []uint64 {
	t.Helper()
	return []uint64{
		addDevice(t, h, prefix+"-SRV", "server", "physical", dom, 1, "SEC-1"),
		addDevice(t, h, prefix+"-NET", "network_device", "switch", dom, 1, "SEC-1"),
		addDevice(t, h, prefix+"-UPS", "power_device", "ups", dom, 1, "SEC-1"),
	}
}

// TestInstantiateTollLaneTemplate covers T-06's "模板套用": the instance carries
// the template's modeling parameters, the members inherit the slot roles, and an
// incomplete instance reports how many required slots are still empty.
func TestInstantiateTollLaneTemplate(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	ids := addTollLaneDevices(t, h, "dom-a", "LANE1")

	out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_lane", &InstantiateFaInput{
		FaCode: "FA-LANE-01", SiteID: 1, ResourceIDs: ids,
	})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	fa := out.FunctionalAsset
	if fa.TemplateCode != "toll_lane" || fa.Pattern != mechops.FaPatternChannel {
		t.Fatalf("fa = %+v, want template toll_lane / channel", fa)
	}
	if fa.MinRequired != 3 || fa.FaType != "toll_lane" || fa.CriticalityWeight != 5 {
		t.Fatalf("fa = %+v, want min_required 3, fa_type toll_lane, criticality 5", fa)
	}
	if fa.State != mechops.FaStateUnknown || fa.ConfirmedAt != nil {
		t.Fatalf("a fresh instance must be unknown and unconfirmed, got state=%q confirmed=%v",
			fa.State, fa.ConfirmedAt)
	}
	if fa.Dom != "dom-a" || fa.SectionCode != "SEC-1" {
		t.Fatalf("site denormalisation wrong: %+v", fa)
	}
	if len(out.Members) != 3 {
		t.Fatalf("members = %d, want the 3 required slots", len(out.Members))
	}
	for _, m := range out.Members {
		if m.MemberRole != mechops.FaMemberRequired {
			t.Fatalf("member %d role = %q, want required (the first 3 slots)", m.ID, m.MemberRole)
		}
		if m.Weight != 1 {
			t.Fatalf("member %d weight = %v, want 1", m.ID, m.Weight)
		}
	}
	if out.MissingRequired != 0 {
		t.Fatalf("missing_required = %d, want 0 (all required slots bound)", out.MissingRequired)
	}
	// The template's optional slots stay visible so the UI can offer them.
	if len(out.Slots) != 6 {
		t.Fatalf("slots = %d, want the 6 member slots of 附录 B 第 1 行", len(out.Slots))
	}
	if len(out.Slots[3].BoundResourceIDs) != 0 {
		t.Fatalf("optional slot %q reported %d bound ids, want 0", out.Slots[3].Label, len(out.Slots[3].BoundResourceIDs))
	}
}

// TestInstantiateShellReportsMissingRequired covers the "先建壳再绑设备" path:
// without resource ids the instance is created and the response says exactly how
// many required slots are still open.
func TestInstantiateShellReportsMissingRequired(t *testing.T) {
	h := newS0Service(t)
	out, err := h.svc.InstantiateFaTemplate(context.Background(), superScope(), "toll_lane",
		&InstantiateFaInput{FaCode: "FA-LANE-SHELL", SiteID: 1})
	if err != nil {
		t.Fatalf("instantiate shell: %v", err)
	}
	if len(out.Members) != 0 {
		t.Fatalf("members = %d, want 0", len(out.Members))
	}
	if out.MissingRequired != 3 {
		t.Fatalf("missing_required = %d, want the 3 required slots", out.MissingRequired)
	}
}

// TestTemplateCopyToAnotherCentreLeavesConfirmedInstanceAlone is T-06's headline
// acceptance: 模板复制到另一中心不改已确认实例.
func TestTemplateCopyToAnotherCentreLeavesConfirmedInstanceAlone(t *testing.T) {
	h := newS0Service(t)
	addSecondSite(h)
	ctx := context.Background()

	first := addTollLaneDevices(t, h, "dom-a", "A-LANE")
	created, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_lane", &InstantiateFaInput{
		FaCode: "FA-A-01", SiteID: 1, ResourceIDs: first,
	})
	if err != nil {
		t.Fatalf("instantiate A: %v", err)
	}
	confirmed, err := h.svc.ConfirmFA(ctx, superScope(), created.FunctionalAsset.ID)
	if err != nil {
		t.Fatalf("confirm A: %v", err)
	}
	if confirmed.ConfirmedAt == nil {
		t.Fatal("confirm did not stamp confirmed_at")
	}
	confirmedAt := *confirmed.ConfirmedAt
	beforeMembers, _ := h.fa.CountMembers(ctx, created.FunctionalAsset.ID)

	// Copy to the other centre: different site, different devices.
	second := []uint64{
		addDevice(t, h, "B-CTRL", "lane_device", "lane_controller", "dom-b", 2, "SEC-2"),
		addDevice(t, h, "B-RSU", "lane_device", "etc_antenna", "dom-b", 2, "SEC-2"),
		addDevice(t, h, "B-BARRIER", "lane_device", "barrier_gate", "dom-b", 2, "SEC-2"),
	}
	copied, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_lane", &InstantiateFaInput{
		FaCode: "FA-B-01", SiteID: 2, ResourceIDs: second,
	})
	if err != nil {
		t.Fatalf("instantiate B: %v", err)
	}
	if copied.FunctionalAsset.ID == created.FunctionalAsset.ID {
		t.Fatal("the copy reused the original instance row")
	}
	if copied.FunctionalAsset.Dom != "dom-b" {
		t.Fatalf("copy dom = %q, want dom-b", copied.FunctionalAsset.Dom)
	}
	if copied.FunctionalAsset.ConfirmedAt != nil {
		t.Fatal("the copy inherited the original's confirmation")
	}
	// The confirmed instance must be byte-for-byte untouched.
	after, err := h.svc.GetFA(ctx, superScope(), created.FunctionalAsset.ID)
	if err != nil {
		t.Fatalf("reload A: %v", err)
	}
	if after.ConfirmedAt == nil || !after.ConfirmedAt.Equal(confirmedAt) {
		t.Fatalf("A's confirmed_at changed: %v → %v", confirmedAt, after.ConfirmedAt)
	}
	if len(after.Members) != int(beforeMembers) || len(after.Members) != 3 {
		t.Fatalf("A's members changed: %d → %d", beforeMembers, len(after.Members))
	}
	for _, m := range after.Members {
		if m.ResourceID != 0 && m.FaID != created.FunctionalAsset.ID {
			t.Fatalf("member %d belongs to fa %d, want %d", m.ID, m.FaID, created.FunctionalAsset.ID)
		}
	}
}

// TestInstantiateRefusesMoreResourcesThanSlots guards the slot assignment: an
// extra id would otherwise be silently dropped (or bound with an empty role).
func TestInstantiateRefusesMoreResourcesThanSlots(t *testing.T) {
	h := newS0Service(t)
	ids := addTollLaneDevices(t, h, "dom-a", "OVER")
	extra := addDevice(t, h, "OVER-EXTRA", "camera", "bullet", "dom-a", 1, "SEC-1")
	ids = append(ids, extra, extra+1000, extra+1001, extra+1002)

	before := len(h.fa.fas)
	_, err := h.svc.InstantiateFaTemplate(context.Background(), superScope(), "toll_lane",
		&InstantiateFaInput{FaCode: "FA-OVER", SiteID: 1, ResourceIDs: ids})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument when more ids than slots are supplied", err)
	}
	if len(h.fa.fas) != before {
		t.Fatalf("a functional asset was created despite the refusal (%d → %d)", before, len(h.fa.fas))
	}
}

// TestInstantiateNodeTemplateWithDevicesSucceeds is the D-04 outcome for the 7
// device-composed node templates (附录 B 第 2/5/6/7/8/10/11 行): 收费站 etc. must
// be modelable with their real devices, because "节点型不直接挂设备" was an
// over-reading of FR-104 rule 3. The node rule now only forbids MIXING device
// members with child functional assets on the same node.
func TestInstantiateNodeTemplateWithDevicesSucceeds(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	ids := addTollStationDevices(t, h, "dom-a", "STATION")

	out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_station",
		&InstantiateFaInput{FaCode: "FA-STATION", SiteID: 1, ResourceIDs: ids})
	if err != nil {
		t.Fatalf("node template with its required devices: %v", err)
	}
	if out.FunctionalAsset.Pattern != mechops.FaPatternNode {
		t.Fatalf("pattern = %q, want node", out.FunctionalAsset.Pattern)
	}
	if len(out.Members) != 3 || out.MissingRequired != 0 {
		t.Fatalf("members = %d missing_required = %d, want 3 / 0", len(out.Members), out.MissingRequired)
	}
	// Once device-composed, the node refuses a child FA (the reverse half of D-04).
	if _, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-STATION-CHILD", FaType: "segment", Pattern: mechops.FaPatternSegment,
		FaLevel: 2, ParentFaID: &out.FunctionalAsset.ID, SiteID: 1, MinRequired: 1,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("child FA under a device-composed node: err = %v, want invalid_argument", err)
	}
}

// TestTemplateDeviceComposabilityFollowsMemberPolicy pins the flag the modeling
// wizard reads: device-composed templates are composable, FA-composed ones are
// not — regardless of pattern.
func TestTemplateDeviceComposabilityFollowsMemberPolicy(t *testing.T) {
	h := newS0Service(t)
	views, err := h.svc.ListFaTemplates(context.Background(), "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	composable, blocked := 0, 0
	for _, v := range views {
		switch v.MemberPolicy {
		case mechops.FaMemberPolicyResource:
			composable++
			if !v.DeviceComposable {
				t.Errorf("template %s (%s) is device-composed but reports device_composable=false", v.Code, v.Pattern)
			}
			if v.BlockedReason != "" {
				t.Errorf("template %s is composable yet carries blocked_reason %q", v.Code, v.BlockedReason)
			}
		case mechops.FaMemberPolicyChildFA:
			blocked++
			if v.DeviceComposable {
				t.Errorf("template %s is FA-composed but reports device_composable=true", v.Code)
			}
			if v.BlockedReason == "" {
				t.Errorf("template %s cannot take devices but has no blocked_reason", v.Code)
			}
		}
	}
	if composable != 17 || blocked != 1 {
		t.Fatalf("device_composable distribution = %d composable / %d blocked, want 17 / 1 (only 隧道 is FA-composed)",
			composable, blocked)
	}
	// 8 templates are node-pattern (附录 B 第 2/5/6/7/8/10/11/17 行); the 7
	// device-composed ones are composable, the tunnel (child_fa) is not.
	nodeComposable := 0
	for _, v := range views {
		if v.Pattern == mechops.FaPatternNode && v.DeviceComposable {
			nodeComposable++
		}
	}
	if nodeComposable != 7 {
		t.Fatalf("node-pattern composable templates = %d, want 7 (the tunnel is FA-composed)", nodeComposable)
	}
}

// TestInstantiateTunnelTemplateIsShellOnly covers 附录 B 第 17 行: the tunnel is
// composed of sub functional assets, so it takes no resource ids at all.
func TestInstantiateTunnelTemplateIsShellOnly(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "tunnel", &InstantiateFaInput{
		FaCode: "FA-TUNNEL-01", SiteID: 1,
	})
	if err != nil {
		t.Fatalf("instantiate tunnel: %v", err)
	}
	if len(out.ChildFaTypes) != 5 {
		t.Fatalf("child_fa_types = %v, want the 5 sub-FAs", out.ChildFaTypes)
	}
	if len(out.Members) != 0 || len(out.Slots) != 0 {
		t.Fatalf("tunnel instance has %d members / %d slots, want 0", len(out.Members), len(out.Slots))
	}
	// A tunnel must not accept ledger devices.
	ids := addTollLaneDevices(t, h, "dom-a", "TUN")
	if _, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "tunnel", &InstantiateFaInput{
		FaCode: "FA-TUNNEL-02", SiteID: 1, ResourceIDs: ids,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument when a tunnel is instantiated with devices", err)
	}
}

// TestInstantiateUnknownTemplateIs404 keeps the endpoint honest for typos.
func TestInstantiateUnknownTemplateIs404(t *testing.T) {
	h := newS0Service(t)
	_, err := h.svc.InstantiateFaTemplate(context.Background(), superScope(), "no_such_template",
		&InstantiateFaInput{FaCode: "FA-X", SiteID: 1})
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("err = %v, want not_found", err)
	}
}

// TestInstantiateRejectsWrongSlotResourceType is F-4's guard: the template's
// whole value is "this kind of functional asset needs these kinds of devices",
// so a mismatched device must be refused with the slot, the expectation and the
// actual type named in the message.
func TestInstantiateRejectsWrongSlotResourceType(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()

	// Wrong resource_type on the very first slot (站服务器 expects server).
	cams := []uint64{
		addDevice(t, h, "CAM-1", "camera", "bullet", "dom-a", 1, "SEC-1"),
		addDevice(t, h, "CAM-2", "camera", "bullet", "dom-a", 1, "SEC-1"),
		addDevice(t, h, "CAM-3", "camera", "bullet", "dom-a", 1, "SEC-1"),
	}
	before := len(h.fa.fas)
	_, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_station",
		&InstantiateFaInput{FaCode: "FA-WRONG-TYPE", SiteID: 1, ResourceIDs: cams})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for a camera in a server slot", err)
	}
	for _, want := range []string{"站服务器", "server", "camera"} {
		if !contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q (slot / expected / actual)", err, want)
		}
	}
	// The shell may exist (documented atomicity), but no member may be bound to
	// the wrong kind of device.
	for _, fa := range h.fa.fas {
		if fa.FaCode != "FA-WRONG-TYPE" {
			continue
		}
		if n, _ := h.fa.CountMembers(ctx, fa.ID); n != 0 {
			t.Fatalf("a rejected slot still bound %d member(s)", n)
		}
	}
	_ = before

	// Discriminating case for the *type* check alone: a camera whose subtype
	// happens to equal the slot's declared subtype (physical). Only the
	// resource_type comparison can reject this one, so a regression that drops
	// the type check cannot hide behind the subtype check.
	if _, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_station", &InstantiateFaInput{
		FaCode: "FA-TYPE-ONLY", SiteID: 1,
		ResourceIDs: []uint64{addDevice(t, h, "CAMP-PHYS", "camera", "physical", "dom-a", 1, "SEC-1")},
	}); !errors.Is(err, errs.ErrInvalid) || !contains(err.Error(), "server") {
		t.Fatalf("err = %v, want invalid_argument naming the expected server type", err)
	}

	// Right type, wrong declared subtype (控制器 expects lane_controller).
	if _, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_lane", &InstantiateFaInput{
		FaCode: "FA-WRONG-SUBTYPE", SiteID: 1,
		ResourceIDs: []uint64{addDevice(t, h, "LANE-IND", "lane_device", "lane_indicator", "dom-a", 1, "SEC-1")},
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for a mismatched subtype", err)
	}
}

// TestConfirmFAComposesNodeFromChildFAs is F-3's active guard: a node assembled
// from child functional assets must be confirmable. Counting only fa_members
// made a fully built tunnel permanently unconfirmable, so it could never enter
// state derivation or the availability denominator.
func TestConfirmFAComposesNodeFromChildFAs(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	tunnel, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "tunnel", &InstantiateFaInput{
		FaCode: "FA-TUNNEL-CONFIRM", SiteID: 1,
	})
	if err != nil {
		t.Fatalf("instantiate tunnel: %v", err)
	}
	// No members at all yet → still refused, and the message must speak about
	// components (members OR child FAs), not just "member".
	if _, err := h.svc.ConfirmFA(ctx, superScope(), tunnel.FunctionalAsset.ID); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument before composition", err)
	} else if !contains(err.Error(), "child functional asset") {
		t.Fatalf("node-pattern refusal must mention child functional assets: %v", err)
	}
	// Attach child FAs (D-04: a node with children takes no devices, so this is
	// the only legal way to compose it).
	for i, code := range []string{
		"tunnel_lighting_segment", "tunnel_ventilation_segment", "tunnel_fire_zone", "video_point",
	} {
		if _, err := h.svc.InstantiateFaTemplate(ctx, superScope(), code, &InstantiateFaInput{
			FaCode: "FA-TUNNEL-KID-" + itoa10(i), SiteID: 1, ParentFaID: &tunnel.FunctionalAsset.ID,
		}); err != nil {
			t.Fatalf("child %s: %v", code, err)
		}
	}
	confirmed, err := h.svc.ConfirmFA(ctx, superScope(), tunnel.FunctionalAsset.ID)
	if err != nil {
		t.Fatalf("隧道挂满 4 个子功能体后仍无法确认：%v", err)
	}
	if confirmed.ConfirmedAt == nil {
		t.Fatal("confirm did not stamp confirmed_at")
	}
	// A non-node FA still counts members only: two children are irrelevant to it
	// because D-04 forbids a non-node from holding child FAs in the first place.
	lane, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_lane", &InstantiateFaInput{
		FaCode: "FA-LANE-MEMBERS", SiteID: 1, ResourceIDs: addTollLaneDevices(t, h, "dom-a", "LCM"),
	})
	if err != nil {
		t.Fatalf("instantiate lane: %v", err)
	}
	if _, err := h.svc.ConfirmFA(ctx, superScope(), lane.FunctionalAsset.ID); err != nil {
		t.Fatalf("channel-type confirm: %v", err)
	}
}
