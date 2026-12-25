package mechops

import (
	"context"
	"fmt"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 功能体模板用例（FR-104 / PRD 附录 B 的 18 类）
//
// 模板是代码资产（见 model/mechops/fa_template.go 的说明），因此这里没有
// Repo：列表直接读目录，实例化 = 用模板字段建一个真实的 FunctionalAsset，
// 再把调用方给的台账设备按槽位绑上去。
//
// 「模板不等于实例」体现在三处：
//  1. 实例化不复制任何 state（新实例是 unknown、未确认）；
//  2. 已确认的实例不会被模板变更影响（模板根本没有写路径）；
//  3. 复制到另一个中心 = 用另一个 site_id 再实例化一次，两次之间没有共享行。
// ---------------------------------------------------------------------------

// FaTemplateView is one catalog row plus the two facts the modeling wizard
// needs before it offers a template: how many device slots it expects, and
// whether this build can actually bind devices to it right now.
type FaTemplateView struct {
	mechops.FaTemplate
	MemberSlots   int `json:"member_slots"`
	RequiredSlots int `json:"required_slots"`
	// DeviceComposable tells the wizard whether this template binds ledger
	// devices. Under D-04 it follows the member policy, not the pattern: the 7
	// device-composed node templates (收费站/视频点/…) are composable, only the
	// FA-composed ones (隧道) are not.
	DeviceComposable bool   `json:"device_composable"`
	BlockedReason    string `json:"blocked_reason,omitempty"`
}

// ListFaTemplates returns the catalog, optionally filtered by pattern.
func (s *Service) ListFaTemplates(_ context.Context, pattern string) ([]FaTemplateView, error) {
	if pattern != "" && !mechops.IsValidFaPattern(pattern) {
		return nil, invalid("pattern must be one of %v", mechops.AllFaPatterns())
	}
	tpls := mechops.FaTemplatesByPattern(pattern)
	out := make([]FaTemplateView, 0, len(tpls))
	for _, t := range tpls {
		view := FaTemplateView{
			FaTemplate: t, MemberSlots: t.MemberSlots(), RequiredSlots: t.RequiredSlots(),
			DeviceComposable: t.MemberPolicy == mechops.FaMemberPolicyResource,
		}
		if !view.DeviceComposable {
			view.BlockedReason = fmt.Sprintf(
				"%s 由子功能体组成（附录 B 第 %d 行），先实例化并挂子功能体，不直接绑定台账设备",
				t.NameZh, t.Ord)
		}
		out = append(out, view)
	}
	return out, nil
}

// GetFaTemplate returns one template by code.
func (s *Service) GetFaTemplate(_ context.Context, code string) (*mechops.FaTemplate, error) {
	tpl, ok := mechops.FaTemplateByCode(code)
	if !ok {
		return nil, notFound("functional asset template " + code)
	}
	return &tpl, nil
}

// InstantiateFaInput is the body of POST /fa/templates/{code}/instantiate.
//
// ResourceIDs is optional on purpose: an operator may create the shell first
// (the modeling wizard) and bind devices afterwards. Slots are filled in
// template order — required slots first, then optional — so the same body
// always produces the same assignment.
type InstantiateFaInput struct {
	FaCode            string   `json:"fa_code"`
	SiteID            uint64   `json:"site_id"`
	ParentFaID        *uint64  `json:"parent_fa_id,omitempty"`
	CriticalityWeight *int     `json:"criticality_weight,omitempty"`
	ResourceIDs       []uint64 `json:"resource_ids,omitempty"`
}

// FaTemplateSlot is one expected member slot of an instantiated template.
type FaTemplateSlot struct {
	Label        string `json:"label"`
	ResourceType string `json:"resource_type"`
	Subtype      string `json:"subtype"`
	Role         string `json:"role"`
	Qty          int    `json:"qty"`
	// BoundResourceIDs is empty while the slot is still unfilled.
	BoundResourceIDs []uint64 `json:"bound_resource_ids,omitempty"`
}

// InstantiateFaResult is the response of the instantiate endpoint: the new
// (unconfirmed) functional asset, the members that were actually bound, and
// the slots that still need a device.
type InstantiateFaResult struct {
	FunctionalAsset *mechops.FunctionalAsset `json:"fa"`
	Members         []*mechops.FaMember      `json:"members"`
	Slots           []FaTemplateSlot         `json:"slots"`
	MissingRequired int                      `json:"missing_required"`
	ChildFaTypes    []string                 `json:"child_fa_types,omitempty"`
}

// InstantiateFaTemplate creates one functional asset from a template.
func (s *Service) InstantiateFaTemplate(ctx context.Context, sc Scope, code string, in *InstantiateFaInput) (*InstantiateFaResult, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	tpl, ok := mechops.FaTemplateByCode(code)
	if !ok {
		return nil, notFound("functional asset template " + code)
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	if tpl.MemberPolicy == mechops.FaMemberPolicyChildFA && len(in.ResourceIDs) > 0 {
		return nil, invalid(
			"template %s is composed of child functional assets (%s), not of ledger devices",
			tpl.Code, strings.Join(tpl.ChildFaTypes, ", "))
	}
	slots := expandTemplateSlots(tpl)
	if len(in.ResourceIDs) > len(slots) {
		return nil, invalid("template %s has %d member slot(s), got %d resource id(s)",
			tpl.Code, len(slots), len(in.ResourceIDs))
	}
	// QA F-1: the instance's level follows its parent, not the template. The 18
	// templates of 附录 B are written for the level they usually occupy (a
	// video_point is level 1 at a road section), but the same template nested
	// under a tunnel must be a level-2 sub-asset. Deriving it from the parent
	// keeps "同一模板在不同位置是不同层级" true without adding an override
	// parameter the caller could get wrong.
	level := tpl.FaLevel
	if in.ParentFaID != nil && *in.ParentFaID != 0 {
		parent, err := s.dep.FA.GetFA(ctx, *in.ParentFaID)
		if err != nil {
			return nil, err
		}
		derived := parent.FaLevel + 1
		if derived > mechops.FaLevelMax {
			return nil, invalid(
				"parent %s is at fa_level %d; a child would be level %d which exceeds the maximum %d",
				parent.FaCode, parent.FaLevel, derived, mechops.FaLevelMax)
		}
		// Only move down: a level-3 template must not be flattened into level 2
		// just because it was attached under a level-1 parent.
		if tpl.FaLevel < derived {
			level = derived
		}
	}
	criticality := tpl.CriticalityWeight
	if in.CriticalityWeight != nil {
		criticality = *in.CriticalityWeight
	}
	fa := &mechops.FunctionalAsset{
		FaCode:            strings.TrimSpace(in.FaCode),
		FaType:            tpl.FaType,
		TemplateCode:      tpl.Code,
		FaLevel:           level,
		Pattern:           tpl.Pattern,
		ParentFaID:        in.ParentFaID,
		SiteID:            in.SiteID,
		CriticalityWeight: criticality,
		RedundancyMode:    tpl.RedundancyMode,
		MinRequired:       tpl.MinRequired,
		// D-06：把模板里「只约束某个冗余组」的那部分快照到实例上。
		// 模板是代码资产、随发版变化，而实例必须留住建模当天的口径
		// （FR-104 规则 4）；状态循环读实例这一列，不再回头读模板。
		RedundancyRulesJSON: SnapshotRedundancyRules(tpl.RedundancyRules),
	}
	// CreateFA owns every modeling rule (site denormalisation, domain check,
	// parent level/pattern, min_required bounds), so instantiation cannot drift
	// from a hand-built functional asset.
	created, err := s.CreateFA(ctx, sc, fa)
	if err != nil {
		return nil, err
	}
	out := &InstantiateFaResult{FunctionalAsset: created, Members: []*mechops.FaMember{}, ChildFaTypes: tpl.ChildFaTypes}
	for i, resourceID := range in.ResourceIDs {
		slot := slots[i]
		// QA F-4: a template's whole point is "this kind of functional asset
		// needs these kinds of devices". Binding without checking the type let
		// three cameras fill 收费站's 站服务器/收费网络/UPS slots and report
		// missing_required=0 — the template would then only contribute default
		// roles, and mismatched assets would count toward the FA's availability.
		if err := s.checkTemplateSlot(ctx, slot, resourceID); err != nil {
			return nil, fmt.Errorf("%w (fa %s created, %d member(s) bound before slot %q)",
				err, created.FaCode, len(out.Members), slot.Label)
		}
		member, err := s.AddFAMember(ctx, sc, created.ID, &mechops.FaMember{
			ResourceID:      resourceID,
			MemberRole:      slot.Role,
			RedundancyGroup: slot.RedundancyGroup,
			Weight:          slot.Weight,
		})
		if err != nil {
			// The FA row already exists: report which slot failed and how many
			// were bound, so the operator can finish in the modeling UI instead
			// of guessing how far the call got.
			return nil, fmt.Errorf("%w (fa %s created, %d member(s) bound before slot %q)",
				err, created.FaCode, len(out.Members), slot.Label)
		}
		out.Members = append(out.Members, member)
	}
	out.Slots = describeTemplateSlots(tpl, slots, in.ResourceIDs)
	for _, slot := range out.Slots {
		if slot.Role != mechops.FaMemberOptional && len(slot.BoundResourceIDs) < slot.Qty {
			out.MissingRequired += slot.Qty - len(slot.BoundResourceIDs)
		}
	}
	return out, nil
}

// checkTemplateSlot compares one candidate device with the slot's declared
// device kind (QA F-4).
//
// resource_type is ALWAYS enforced — that is the template's real value: "this
// kind of functional asset needs these kinds of devices". It is what stops three
// cameras from filling 收费站's 站服务器 / 收费网络 / UPS slots.
//
// subtype is enforced only when BOTH sides declare one. That degradation is
// deliberate, and the cost must stay written down here:
//
//   - CreateResource itself allows an empty subtype (existing contract), so a
//     binding check must not be stricter than the creation check;
//   - the surveyed ledger is mostly empty-subtype today (普查才刚起步), and S1's
//     tunnel sample depends on modeling with those rows;
//   - so an empty-subtype device is admitted on TYPE alone: the template then
//     guarantees "it is a lane_device", NOT "it is the lane_controller this slot
//     wants". Closing that gap is the ledger quality check's job (one of the 6
//     error classes of FR-107 / T-07), not the template's.
//
// In other words: subtype gaps degrade the precision of the composition, they
// must not block composition altogether.
func (s *Service) checkTemplateSlot(ctx context.Context, slot templateSlot, resourceID uint64) error {
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return err
	}
	if res.ResourceType != slot.ResourceType {
		return invalid(
			"slot %q expects a %s device, resource %s is a %s",
			slot.Label, slot.ResourceType, res.ResourceCode, res.ResourceType)
	}
	if slot.Subtype != "" && res.Subtype != "" && res.Subtype != slot.Subtype {
		return invalid(
			"slot %q expects a %s/%s device, resource %s is %s/%s",
			slot.Label, slot.ResourceType, slot.Subtype, res.ResourceCode, res.ResourceType, res.Subtype)
	}
	return nil
}

// templateSlot is one concrete device slot (Qty expanded).
type templateSlot struct {
	mechops.FaTemplateMember
}

// expandTemplateSlots flattens Qty so slot i holds exactly one device.
func expandTemplateSlots(tpl mechops.FaTemplate) []templateSlot {
	out := make([]templateSlot, 0, tpl.MemberSlots())
	for _, m := range tpl.Members {
		q := m.Qty
		if q <= 0 {
			q = 1
		}
		for i := 0; i < q; i++ {
			out = append(out, templateSlot{FaTemplateMember: m})
		}
	}
	return out
}

// describeTemplateSlots pairs the expanded slots with the resource ids that
// were actually bound, in the same order InstantiateFaTemplate consumed them.
func describeTemplateSlots(tpl mechops.FaTemplate, slots []templateSlot, bound []uint64) []FaTemplateSlot {
	// Group back by label so the UI shows one row per template line with all
	// the devices bound to it, instead of one row per device.
	index := map[string]int{}
	out := make([]FaTemplateSlot, 0, len(tpl.Members))
	for _, m := range tpl.Members {
		q := m.Qty
		if q <= 0 {
			q = 1
		}
		index[m.Label] = len(out)
		out = append(out, FaTemplateSlot{
			Label: m.Label, ResourceType: m.ResourceType, Subtype: m.Subtype,
			Role: m.Role, Qty: q,
		})
	}
	for i, id := range bound {
		if i >= len(slots) {
			break
		}
		pos, ok := index[slots[i].Label]
		if !ok {
			continue
		}
		out[pos].BoundResourceIDs = append(out[pos].BoundResourceIDs, id)
	}
	return out
}

// requireLedger is the not-wired guard for the ledger use cases.
func (s *Service) requireLedger() error {
	if s.dep.Ledger == nil {
		return fmt.Errorf("%w: ledger checks are not wired", errs.ErrNotWiredYet)
	}
	return nil
}
