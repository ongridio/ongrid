package mechops

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// s0Service builds a Service with the S0 collaborators wired to fakes.
type s0Service struct {
	svc       *Service
	contracts *fakeContractRepo
	resources *fakeResourceRepo
	collect   *fakeCollectRepo
	fa        *fakeFaRepo
	sites     *fakeSiteRepo
	types     *fakeTypeRepo
}

func newS0Service(t *testing.T) *s0Service {
	t.Helper()
	contracts := newFakeContractRepo()
	resources := newFakeResourceRepo()
	collect := newFakeCollectRepo()
	fa := newFakeFaRepo()
	sites := &fakeSiteRepo{sites: map[uint64]*mechops.Site{
		1: {ID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a", SiteType: mechops.SiteTypeTunnel, NameZh: "隧道1"},
	}}
	types := &fakeTypeRepo{types: map[string]*mechops.ResourceType{
		"camera":       {Name: "camera", Enabled: true},
		"lane_device":  {Name: "lane_device", Enabled: true},
		"power_device": {Name: "power_device", Enabled: true},
	}}
	svc := New(Options{
		Contracts: contracts,
		Resources: resources,
		Collect:   collect,
		FA:        fa,
		Sites:     sites,
		Types:     types,
	})
	return &s0Service{svc: svc, contracts: contracts, resources: resources, collect: collect, fa: fa, sites: sites, types: types}
}

func superScope() Scope {
	return Scope{UserID: 7, UserName: "ops", Role: RoleAdmin, IsSuperuser: true}
}

func (s *s0Service) addProfile(protocol, resourceType string) *mechops.CollectProfile {
	p := &mechops.CollectProfile{
		ID: uint64(len(s.collect.profiles) + 1), ProfileCode: "p-" + protocol,
		ResourceType: resourceType, Protocol: protocol, AdapterKey: protocol,
		IntervalSeconds: 60, TimeoutMS: 3000, RetryMax: 1, Enabled: true,
	}
	s.collect.profiles[p.ID] = p
	return p
}

// ---------------------------------------------------------------------------
// T-03 / FR-101: 无有效契约不得启用非 icmp 采集 → 409 mechops.no_contract
// ---------------------------------------------------------------------------

func TestCreateCollectTargetWithoutContractIsRejected(t *testing.T) {
	h := newS0Service(t)
	profile := h.addProfile(mechops.ProtocolSNMP, "camera")
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-1", Name: "摄像机1", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a", Vendor: "hikvision", Model: "ds-2cd",
	}, "")

	_, err := h.svc.CreateCollectTarget(context.Background(), superScope(), &mechops.CollectTarget{
		ProfileID: profile.ID, EdgeID: 3, ResourceID: &res.ID,
	})
	if err == nil {
		t.Fatal("non-icmp target without a contract was accepted")
	}
	if !errors.Is(err, ErrNoContract) {
		t.Fatalf("err = %v, want ErrNoContract (mechops.no_contract)", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want it to also map onto errs.ErrConflict so the status is 409", err)
	}
	if len(h.collect.created) != 0 {
		t.Fatal("a target row was created despite the gate")
	}
}

func TestCreateCollectTargetAllowsICMPWithoutContract(t *testing.T) {
	h := newS0Service(t)
	profile := h.addProfile(mechops.ProtocolICMP, "camera")
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-2", Name: "摄像机2", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
	}, "")

	out, err := h.svc.CreateCollectTarget(context.Background(), superScope(), &mechops.CollectTarget{
		ProfileID: profile.ID, EdgeID: 3, ResourceID: &res.ID,
	})
	if err != nil {
		t.Fatalf("icmp target rejected: %v", err)
	}
	if out == nil || out.ID == 0 {
		t.Fatal("icmp target was not created")
	}
}

func TestCreateCollectTargetWithActiveContractPasses(t *testing.T) {
	h := newS0Service(t)
	h.contracts.add(&mechops.DataContract{
		ContractCode: "dc-cam", ResourceType: "camera", Vendor: "hikvision", Model: "ds-2cd",
		Protocol: mechops.ProtocolSNMP, Owner: "ops", Version: 1, Status: mechops.ContractActive,
	})
	profile := h.addProfile(mechops.ProtocolSNMP, "camera")
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-3", Name: "摄像机3", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a", Vendor: "hikvision", Model: "ds-2cd",
	}, "")

	if _, err := h.svc.CreateCollectTarget(context.Background(), superScope(), &mechops.CollectTarget{
		ProfileID: profile.ID, EdgeID: 3, ResourceID: &res.ID,
	}); err != nil {
		t.Fatalf("target with an active contract rejected: %v", err)
	}
}

func TestResourceBoundToDraftContractIsRejected(t *testing.T) {
	h := newS0Service(t)
	c := h.contracts.add(&mechops.DataContract{
		ContractCode: "dc-draft", ResourceType: "camera", Protocol: mechops.ProtocolSNMP,
		Owner: "ops", Version: 1, Status: mechops.ContractDraft,
	})
	profile := h.addProfile(mechops.ProtocolSNMP, "camera")
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-4", Name: "摄像机4", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a", DataContractID: &c.ID,
	}, "")

	_, err := h.svc.CreateCollectTarget(context.Background(), superScope(), &mechops.CollectTarget{
		ProfileID: profile.ID, EdgeID: 3, ResourceID: &res.ID,
	})
	if !errors.Is(err, ErrNoContract) {
		t.Fatalf("err = %v, want ErrNoContract for a draft-bound asset", err)
	}
}

// TestCreateDataContractRejectsDuplicateTuple is FR-101's contract_conflict 409.
func TestCreateDataContractRejectsDuplicateTuple(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	base := mechops.DataContract{
		ContractCode: "dc-1", ResourceType: "camera", Vendor: "hikvision", Model: "ds-2cd",
		Protocol: mechops.ProtocolONVIF, Owner: "ops",
		TestCasesJSON: `[{"name":"a"},{"name":"b"},{"name":"c"}]`,
	}
	if _, err := h.svc.CreateDataContract(ctx, &base); err != nil {
		t.Fatalf("create v1: %v", err)
	}
	dup := mechops.DataContract{
		ContractCode: "dc-1-again", ResourceType: "camera", Vendor: "hikvision", Model: "ds-2cd",
		Protocol: mechops.ProtocolONVIF, Owner: "ops", Version: 1,
	}
	_, err := h.svc.CreateDataContract(ctx, &dup)
	if !errors.Is(err, ErrContractConflict) {
		t.Fatalf("err = %v, want ErrContractConflict", err)
	}
}

// TestCreateDataContractAutoBumpsVersion covers 契约升版: leaving version at 0
// registers the next version of the same model instead of overwriting v1.
func TestCreateDataContractAutoBumpsVersion(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		c := mechops.DataContract{
			// contract_code is its own unique key, so each version row needs its
			// own code; version is what ties them to the same model.
			ContractCode: "dc-v" + itoa10(i+1), ResourceType: "camera", Vendor: "hikvision", Model: "ds-2cd",
			Protocol: mechops.ProtocolONVIF, Owner: "ops",
			TestCasesJSON: `[{"name":"a"},{"name":"b"},{"name":"c"}]`,
		}
		out, err := h.svc.CreateDataContract(ctx, &c)
		if err != nil {
			t.Fatalf("create #%d: %v", i+1, err)
		}
		if out.Version != i+1 {
			t.Fatalf("version = %d, want %d", out.Version, i+1)
		}
	}
	if len(h.contracts.rows) != 2 {
		t.Fatalf("rows = %d, want 2 (each version is its own row)", len(h.contracts.rows))
	}
}

// TestActiveContractRequiresThreeCases is FR-101's "3 条测试用例".
func TestActiveContractRequiresThreeCases(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	c := mechops.DataContract{
		ContractCode: "dc-thin", ResourceType: "camera", Protocol: mechops.ProtocolONVIF,
		Owner: "ops", Status: mechops.ContractActive,
		TestCasesJSON: `[{"name":"only-one"}]`,
	}
	_, err := h.svc.CreateDataContract(ctx, &c)
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for an active contract with 1 case", err)
	}
}

// TestUpdateDataContractRejectsProtocolChangeOnActive keeps a live contract's
// protocol immutable: devices are already collecting through it.
func TestUpdateDataContractRejectsProtocolChangeOnActive(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	c := mechops.DataContract{
		ContractCode: "dc-live", ResourceType: "camera", Protocol: mechops.ProtocolONVIF,
		Owner: "ops", Status: mechops.ContractActive,
		TestCasesJSON: `[{"name":"a"},{"name":"b"},{"name":"c"}]`,
	}
	created, err := h.svc.CreateDataContract(ctx, &c)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err = h.svc.UpdateDataContract(ctx, created.ID, &mechops.DataContract{Protocol: mechops.ProtocolGB28181})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict when changing an active contract's protocol", err)
	}
}

// ---------------------------------------------------------------------------
// T-05 / FR-104: 功能体建模与成员校验
// ---------------------------------------------------------------------------

func TestCreateFARequiresMinRequired(t *testing.T) {
	h := newS0Service(t)
	_, err := h.svc.CreateFA(context.Background(), superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-1", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 0,
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for a missing min_required", err)
	}
}

func TestCreateFADenormalisesSiteAndRejectsBadPattern(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-LANE-1", FaType: "lane", Pattern: mechops.FaPatternChannel,
		SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if fa.Dom != "dom-a" || fa.SectionCode != "SEC-1" || fa.SiteCode != "SITE-1" {
		t.Fatalf("site denormalisation wrong: %+v", fa)
	}
	if fa.State != mechops.FaStateUnknown {
		t.Fatalf("state = %q, want unknown at modeling time", fa.State)
	}
	if _, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-BAD", FaType: "lane", Pattern: "custom_formula", SiteID: 1, MinRequired: 1,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for an unknown pattern", err)
	}
}

func TestAddFAMemberRejectsDuplicate(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-LANE-2", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create fa: %v", err)
	}
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-10", Name: "c10", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, "")
	if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); err != nil {
		t.Fatalf("first member: %v", err)
	}
	_, err = h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict for a duplicate member", err)
	}
}

// TestNodePatternMembersAreMutuallyExclusive covers D-04: a node may be
// device-composed OR functional-asset-composed, never both. The old blanket
// "node takes no devices" rule was an over-reading of FR-104 rule 3 and blocked
// the 7 device-composed node templates of PRD 附录 B.
func TestNodePatternMembersAreMutuallyExclusive(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()

	// Device-composed node: a device binds fine, then a child FA is refused.
	deviceNode, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-STATION", FaType: "toll_station", Pattern: mechops.FaPatternNode, SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create device node: %v", err)
	}
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-11", Name: "c11", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, "")
	if _, err := h.svc.AddFAMember(ctx, superScope(), deviceNode.ID, &mechops.FaMember{ResourceID: res.ID}); err != nil {
		t.Fatalf("an empty node must accept a device (D-04): %v", err)
	}
	if _, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-STATION-CHILD", FaType: "segment", Pattern: mechops.FaPatternSegment,
		FaLevel: 2, ParentFaID: &deviceNode.ID, SiteID: 1, MinRequired: 1,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("child FA under a device-composed node: err = %v, want invalid_argument", err)
	}

	// FA-composed node: the mirror case — a child FA binds, then a device is refused
	// with the original message the front end already depends on.
	faNode, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-TUNNEL", FaType: "tunnel", Pattern: mechops.FaPatternNode, SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create fa node: %v", err)
	}
	if _, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-TUNNEL-SEG", FaType: "segment", Pattern: mechops.FaPatternSegment,
		FaLevel: 2, ParentFaID: &faNode.ID, SiteID: 1, MinRequired: 1,
	}); err != nil {
		t.Fatalf("an empty node must accept a child FA: %v", err)
	}
	_, err = h.svc.AddFAMember(ctx, superScope(), faNode.ID, &mechops.FaMember{ResourceID: res.ID})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument (节点型已由子功能体组成，不再挂设备)", err)
	}
}

func TestAddFAMemberEnforcesFiftyMemberCeiling(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-BIG", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create fa: %v", err)
	}
	for i := 0; i < mechops.FaMemberMax; i++ {
		res := h.resources.add(&mechops.Resource{
			ResourceCode: "CAM-BULK", Name: "bulk", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
		}, "")
		if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); err != nil {
			t.Fatalf("member #%d: %v", i+1, err)
		}
	}
	extra := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-51", Name: "c51", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, "")
	_, err = h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: extra.ID})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument at the 51st member", err)
	}
}

func TestAddFAMemberRejectsCrossDomainResource(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-CROSS", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create fa: %v", err)
	}
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-OTHER", Name: "other", ResourceType: "camera", SiteID: 1, Dom: "dom-b",
	}, "")
	if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for a cross-domain member", err)
	}
}

func TestRemoveLastFAMemberIsRejected(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, _ := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-ONE", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 1,
	})
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-ONE", Name: "one", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, "")
	if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := h.svc.RemoveFAMember(ctx, superScope(), fa.ID, res.ID); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict when removing the last member", err)
	}
}

// TestRemoveFAMemberCannotDropBelowMinRequired covers the S0-R2 hardening:
// min_required is the instance's OWN floor, not just the global 1. Shrinking
// below it would leave a confirmed functional asset that can never reach normal
// again, with no other endpoint ever complaining about it.
func TestRemoveFAMemberCannotDropBelowMinRequired(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-FLOOR", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 2,
	})
	if err != nil {
		t.Fatalf("create fa: %v", err)
	}
	ids := make([]uint64, 0, 2)
	for i := 0; i < 2; i++ {
		res := h.resources.add(&mechops.Resource{
			ResourceCode: "CAM-FLOOR-" + itoa10(i), Name: "floor", ResourceType: "camera",
			SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
		}, "")
		if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
		ids = append(ids, res.ID)
	}
	if _, err := h.svc.ConfirmFA(ctx, superScope(), fa.ID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	// 2 members, min_required=2 → removing one would leave 1 < 2 → 409.
	if err := h.svc.RemoveFAMember(ctx, superScope(), fa.ID, ids[0]); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict when dropping below min_required", err)
	}
	if count, _ := h.fa.CountMembers(ctx, fa.ID); count != 2 {
		t.Fatalf("成员数 = %d, want 2（拒绝必须原子）", count)
	}
	// Raising the ceiling is the escape hatch: min_required=1 then the same
	// removal is legal.
	if _, err := h.svc.UpdateFA(ctx, superScope(), fa.ID, &mechops.FunctionalAsset{MinRequired: 1}); err != nil {
		t.Fatalf("lower min_required: %v", err)
	}
	if err := h.svc.RemoveFAMember(ctx, superScope(), fa.ID, ids[0]); err != nil {
		t.Fatalf("min_required=1 时删除: %v", err)
	}
}

// TestCreateFARejectsMinRequiredAboveMemberCeiling covers the other half of the
// hardening: a FA whose min_required exceeds the 50-member ceiling can never be
// confirmed, so it must be refused at modeling time instead of being stored.
func TestCreateFARejectsMinRequiredAboveMemberCeiling(t *testing.T) {
	h := newS0Service(t)
	_, err := h.svc.CreateFA(context.Background(), superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-IMPOSSIBLE", FaType: "lane", Pattern: mechops.FaPatternChannel,
		SiteID: 1, MinRequired: mechops.FaMemberMax + 1,
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for min_required above the member ceiling", err)
	}
	fa, err := h.svc.CreateFA(context.Background(), superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-AT-CEILING", FaType: "lane", Pattern: mechops.FaPatternChannel,
		SiteID: 1, MinRequired: mechops.FaMemberMax,
	})
	if err != nil {
		t.Fatalf("min_required == FaMemberMax must be accepted: %v", err)
	}
	if _, err := h.svc.UpdateFA(context.Background(), superScope(), fa.ID, &mechops.FunctionalAsset{
		MinRequired: mechops.FaMemberMax + 1,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("UpdateFA err = %v, want invalid_argument", err)
	}
}

func TestConfirmFARequiresMembers(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, _ := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-EMPTY", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 1,
	})
	if _, err := h.svc.ConfirmFA(ctx, superScope(), fa.ID); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument when confirming without members", err)
	}
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-C", Name: "c", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, "")
	if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); err != nil {
		t.Fatalf("add: %v", err)
	}
	out, err := h.svc.ConfirmFA(ctx, superScope(), fa.ID)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if out.ConfirmedAt == nil {
		t.Fatal("confirmed_at was not written")
	}
}

func TestDeleteFAWithChildrenIsRejected(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	parent, _ := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-P", FaType: "tunnel", Pattern: mechops.FaPatternNode, SiteID: 1, MinRequired: 1,
	})
	if _, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-C", FaType: "segment", Pattern: mechops.FaPatternSegment,
		FaLevel: 2, ParentFaID: &parent.ID, SiteID: 1, MinRequired: 1,
	}); err != nil {
		t.Fatalf("create child: %v", err)
	}
	if err := h.svc.DeleteFA(ctx, superScope(), parent.ID); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict when deleting a FA with children", err)
	}
}

// ---------------------------------------------------------------------------
// T-04 / FR-102: 生命周期与变更事件
// ---------------------------------------------------------------------------

func TestSetResourceLifecycleRejectsIllegalTransition(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-LC", Name: "lc", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleRetired)

	_, err := h.svc.SetResourceLifecycle(ctx, superScope(), res.ID, LifecycleInput{LifecycleState: mechops.LifecycleInService})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict for retired -> in_service", err)
	}
}

func TestSetResourceLifecycleRetiredExitsStatistics(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-RET", Name: "ret", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
		Status: mechops.StatusOnline, Enabled: true,
	}, mechops.LifecycleInService)

	out, err := h.svc.SetResourceLifecycle(ctx, superScope(), res.ID, LifecycleInput{
		LifecycleState: mechops.LifecycleRetired, Reason: "拆除",
	})
	if err != nil {
		t.Fatalf("retire: %v", err)
	}
	if out.From != mechops.LifecycleInService || out.To != mechops.LifecycleRetired {
		t.Fatalf("transition = %s -> %s", out.From, out.To)
	}
	if !h.resources.retired[res.ID] {
		t.Fatal("the legacy retired flag was not set, so alerting would keep the row alive")
	}
	if out.Resource.Status != mechops.StatusRetired {
		t.Fatalf("status = %q, want retired", out.Resource.Status)
	}
}

// TestReplaceInheritsFAMembership is FR-102's headline acceptance:
// 换机后新设备继承功能体成员关系，旧设备历史可查.
func TestReplaceInheritsFAMembership(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-CH", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create fa: %v", err)
	}
	oldRes := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-OLD", Name: "old", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)
	newRes := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-NEW", Name: "new", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInstalled)

	out, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{
		ResourceID: oldRes.ID, MemberRole: mechops.FaMemberRedundant, RedundancyGroup: "grp-a", Weight: 0.5,
	})
	if err != nil {
		t.Fatalf("add member: %v", err)
	}
	if out.RedundancyGroup != "grp-a" {
		t.Fatalf("redundancy group = %q", out.RedundancyGroup)
	}

	change, err := h.svc.CreateAssetChange(ctx, superScope(), oldRes.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace, NewResourceID: &newRes.ID, Reason: "雷击损坏",
	})
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if change.ChangeCode == "" {
		t.Fatal("change_code is empty")
	}
	if change.NewResourceID == nil || *change.NewResourceID != newRes.ID {
		t.Fatal("new_resource_id was not recorded")
	}
	if change.VerificationState != mechops.AssetVerifyPending {
		// No status snapshot exists for the new device yet → unknown, not failed.
		t.Fatalf("verification_state = %q, want pending without a status snapshot", change.VerificationState)
	}
	inherited, err := h.fa.GetMember(ctx, fa.ID, newRes.ID)
	if err != nil {
		t.Fatalf("the replacement did not inherit the membership: %v", err)
	}
	if inherited.MemberRole != mechops.FaMemberRedundant ||
		inherited.RedundancyGroup != "grp-a" || inherited.Weight != 0.5 {
		t.Fatalf("inherited member = %+v, want role/group/weight copied", inherited)
	}
	if !h.resources.retired[oldRes.ID] {
		t.Fatal("the replaced asset was not retired")
	}
}

func TestRetireChangeRequiresNoNewResource(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-R", Name: "r", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)
	newRes := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-R2", Name: "r2", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInstalled)
	if _, err := h.svc.CreateAssetChange(ctx, superScope(), res.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeRetire, NewResourceID: &newRes.ID,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument when a retire change names a new resource", err)
	}
	if _, err := h.svc.CreateAssetChange(ctx, superScope(), res.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeRetire, Reason: "到期报废",
	}); err != nil {
		t.Fatalf("retire: %v", err)
	}
}

func TestReplaceChangeRequiresNewResource(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-X", Name: "x", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)
	if _, err := h.svc.CreateAssetChange(ctx, superScope(), res.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for a replace without a new resource", err)
	}
}

// itoa10 renders a small non-negative int for test codes.
func itoa10(v int) string {
	if v == 0 {
		return "0"
	}
	out := []byte{}
	for v > 0 {
		out = append([]byte{byte('0' + v%10)}, out...)
		v /= 10
	}
	return string(out)
}
