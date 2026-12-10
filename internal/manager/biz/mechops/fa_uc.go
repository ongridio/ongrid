package mechops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 功能体建模用例（FR-104）
//
// 功能体是「若干台账设备 + 角色 + 最小可用数」的组合视图。建模期的四条硬规则
// 全部落在这一层：
//
//  1. 先定模式再定成员 —— pattern 决定状态算法，成员只填角色/权重；
//  2. 必需件与冗余件分开 —— required / redundant / optional 三态；
//  3. 节点型不直接挂设备 —— pattern=node 的功能体只挂子功能体；
//  4. 模板不等于实例 —— 实例必须现场确认（confirmed_at）才生效。
//
// 成员数量 1~50、min_required 必填、同 FA 内 resource_id 不重复 三条在这里和
// 数据库唯一索引上各挡一次。
// ---------------------------------------------------------------------------

// requireFA fails fast when the FA repository is not wired, so every FA use
// case reports mechops.not_wired instead of dereferencing a nil repo.
func (s *Service) requireFA() error {
	if s.dep.FA == nil {
		return fmt.Errorf("%w: functional assets are not wired", errs.ErrNotWiredYet)
	}
	return nil
}

// FADetail is GET /fa/{id}: the functional asset plus its member rows.
type FADetail struct {
	*mechops.FunctionalAsset
	Members []*mechops.FaMember `json:"members"`
}

// ListFAs returns the functional-asset page.
//
// A site_code filter is expanded to the whole subtree exactly like the ledger:
// a tunnel's FAs hang off the stakes / lanes inside it, so `site_code = ?`
// alone would return almost nothing.
func (s *Service) ListFAs(ctx context.Context, sc Scope, q FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	if err := s.requireFA(); err != nil {
		return nil, 0, err
	}
	q.Page.Normalize()
	q.Domains, _ = domFilter(sc)
	if q.Pattern != "" && !mechops.IsValidFaPattern(q.Pattern) {
		return nil, 0, invalid("invalid pattern")
	}
	if q.State != "" && !mechops.IsValidFaState(q.State) {
		return nil, 0, invalid("invalid state")
	}
	if q.Level != 0 && (q.Level < mechops.FaLevelMin || q.Level > mechops.FaLevelMax) {
		return nil, 0, invalid("fa_level must be within %d..%d", mechops.FaLevelMin, mechops.FaLevelMax)
	}
	if q.SiteCode != "" {
		ids, found, err := s.siteSubtreeIDs(ctx, q.Domains, q.SiteCode)
		if err != nil {
			return nil, 0, err
		}
		if !found {
			return []*mechops.FunctionalAsset{}, 0, nil
		}
		if len(ids) > s.cfg.MaxSiteFilterIDs {
			return nil, 0, invalid("site filter %q matches %d sites, above the %d limit",
				q.SiteCode, len(ids), s.cfg.MaxSiteFilterIDs)
		}
		q.SiteIDs, q.SiteCode = ids, ""
	}
	return s.dep.FA.ListFAs(ctx, q)
}

// GetFA loads one functional asset with its members.
func (s *Service) GetFA(ctx context.Context, sc Scope, id uint64) (*FADetail, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	fa, err := s.dep.FA.GetFA(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, fa.Dom); err != nil {
		return nil, err
	}
	members, err := s.dep.FA.ListMembers(ctx, id)
	if err != nil {
		return nil, err
	}
	if members == nil {
		members = []*mechops.FaMember{}
	}
	return &FADetail{FunctionalAsset: fa, Members: members}, nil
}

// CreateFA creates a functional asset in the modeling state (unconfirmed,
// state unknown). Members are added afterwards — a FA is created before its
// member list is complete, so the 1~50 rule is enforced on add / confirm, not
// on create.
func (s *Service) CreateFA(ctx context.Context, sc Scope, in *mechops.FunctionalAsset) (*mechops.FunctionalAsset, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.FaCode) == "" {
		return nil, invalid("fa_code is required")
	}
	if strings.TrimSpace(in.FaType) == "" {
		return nil, invalid("fa_type is required")
	}
	if in.SiteID == 0 {
		return nil, invalid("site_id is required")
	}
	// min_required 必填 (FR-104): a FA whose minimum availability is unknown
	// cannot be derived later, so refuse the omission instead of defaulting it
	// silently — the DB default of 1 is a migration helper, not an API default.
	if in.MinRequired < mechops.FaMemberMin {
		return nil, invalid("min_required is required and must be >= %d", mechops.FaMemberMin)
	}
	// Upper bound: a FA may hold at most FaMemberMax members, so a min_required
	// above that describes a service that can never be satisfied — it would be
	// created successfully and then refuse every ConfirmFA forever (QA S0-R2).
	if in.MinRequired > mechops.FaMemberMax {
		return nil, invalid("min_required %d exceeds the %d member ceiling; such a functional asset can never be confirmed",
			in.MinRequired, mechops.FaMemberMax)
	}
	if in.Pattern == "" {
		return nil, invalid("pattern is required")
	}
	if !mechops.IsValidFaPattern(in.Pattern) {
		return nil, invalid("pattern must be one of %v", mechops.AllFaPatterns())
	}
	if in.FaLevel == 0 {
		in.FaLevel = mechops.FaLevelMin
	}
	if in.FaLevel < mechops.FaLevelMin || in.FaLevel > mechops.FaLevelMax {
		return nil, invalid("fa_level must be within %d..%d", mechops.FaLevelMin, mechops.FaLevelMax)
	}
	if in.CriticalityWeight == 0 {
		in.CriticalityWeight = 3
	}
	if in.CriticalityWeight < mechops.FaCriticalityMin || in.CriticalityWeight > mechops.FaCriticalityMax {
		return nil, invalid("criticality_weight must be within %d..%d",
			mechops.FaCriticalityMin, mechops.FaCriticalityMax)
	}
	if in.RedundancyMode == "" {
		in.RedundancyMode = mechops.FaRedundancyNone
	}
	if !mechops.IsValidFaRedundancy(in.RedundancyMode) {
		return nil, invalid("redundancy_mode must be one of none / n_of_m / group")
	}
	site, err := s.dep.Sites.GetSite(ctx, in.SiteID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, site.Dom); err != nil {
		return nil, err
	}
	in.SiteCode = site.SiteCode
	in.SectionCode = site.SectionCode
	in.Dom = site.Dom
	if err := s.checkFAParent(ctx, sc, in); err != nil {
		return nil, err
	}
	in.ID = 0
	in.State = mechops.FaStateUnknown
	in.StateReason = ""
	in.ConfirmedAt = nil
	in.ComputedAt = nil
	in.Enabled = true
	if err := s.dep.FA.CreateFA(ctx, in); err != nil {
		if isDuplicate(err) {
			return nil, conflict("functional asset %q already exists", in.FaCode)
		}
		return nil, err
	}
	return in, nil
}

// checkFAParent validates the self-reference: the parent must exist, be in a
// domain the caller may write, be exactly one level up, and — FR-104 rule 3 —
// only a node-pattern FA may carry child FAs, so a parent of any other pattern
// is a modeling error.
func (s *Service) checkFAParent(ctx context.Context, sc Scope, in *mechops.FunctionalAsset) error {
	if in.ParentFaID == nil || *in.ParentFaID == 0 {
		in.ParentFaID = nil
		if in.FaLevel != mechops.FaLevelMin {
			return invalid("a level-%d functional asset needs a parent", in.FaLevel)
		}
		return nil
	}
	parent, err := s.dep.FA.GetFA(ctx, *in.ParentFaID)
	if err != nil {
		return err
	}
	if err := requireDomain(sc, parent.Dom); err != nil {
		return err
	}
	if parent.Pattern != mechops.FaPatternNode {
		return invalid("only a node-pattern functional asset may hold child functional assets (parent %s is %s)",
			parent.FaCode, parent.Pattern)
	}
	if in.FaLevel != parent.FaLevel+1 {
		return invalid("fa_level %d does not match parent %s at level %d",
			in.FaLevel, parent.FaCode, parent.FaLevel)
	}
	if parent.Dom != in.Dom {
		return invalid("parent %s belongs to another domain", parent.FaCode)
	}
	return nil
}

// UpdateFA patches the modeling form.
func (s *Service) UpdateFA(ctx context.Context, sc Scope, id uint64, patch *mechops.FunctionalAsset) (*mechops.FunctionalAsset, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	cur, err := s.dep.FA.GetFA(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, cur.Dom); err != nil {
		return nil, err
	}
	if patch.FaType != "" {
		cur.FaType = patch.FaType
	}
	if patch.TemplateCode != "" {
		cur.TemplateCode = patch.TemplateCode
	}
	if patch.Pattern != "" {
		if !mechops.IsValidFaPattern(patch.Pattern) {
			return nil, invalid("pattern must be one of %v", mechops.AllFaPatterns())
		}
		cur.Pattern = patch.Pattern
	}
	if patch.RedundancyMode != "" {
		if !mechops.IsValidFaRedundancy(patch.RedundancyMode) {
			return nil, invalid("redundancy_mode must be one of none / n_of_m / group")
		}
		cur.RedundancyMode = patch.RedundancyMode
	}
	if patch.MinRequired != 0 {
		if patch.MinRequired < mechops.FaMemberMin {
			return nil, invalid("min_required must be >= %d", mechops.FaMemberMin)
		}
		if patch.MinRequired > mechops.FaMemberMax {
			return nil, invalid("min_required %d exceeds the %d member ceiling", patch.MinRequired, mechops.FaMemberMax)
		}
		cur.MinRequired = patch.MinRequired
	}
	if patch.CriticalityWeight != 0 {
		if patch.CriticalityWeight < mechops.FaCriticalityMin || patch.CriticalityWeight > mechops.FaCriticalityMax {
			return nil, invalid("criticality_weight must be within %d..%d",
				mechops.FaCriticalityMin, mechops.FaCriticalityMax)
		}
		cur.CriticalityWeight = patch.CriticalityWeight
	}
	if patch.StateModeOverride != "" {
		if !mechops.IsValidFaPattern(patch.StateModeOverride) {
			return nil, invalid("state_mode_override must be one of %v", mechops.AllFaPatterns())
		}
		cur.StateModeOverride = patch.StateModeOverride
	}
	if patch.SiteID != 0 && patch.SiteID != cur.SiteID {
		site, err := s.dep.Sites.GetSite(ctx, patch.SiteID)
		if err != nil {
			return nil, err
		}
		if err := requireDomain(sc, site.Dom); err != nil {
			return nil, err
		}
		cur.SiteID, cur.SiteCode, cur.SectionCode, cur.Dom = site.ID, site.SiteCode, site.SectionCode, site.Dom
	}
	if patch.ParentFaID != nil && (cur.ParentFaID == nil || *cur.ParentFaID != *patch.ParentFaID) {
		cur.ParentFaID = patch.ParentFaID
		if err := s.checkFAParent(ctx, sc, cur); err != nil {
			return nil, err
		}
	}
	if patch.FaLevel != 0 && patch.FaLevel != cur.FaLevel {
		prev := cur.FaLevel
		cur.FaLevel = patch.FaLevel
		if err := s.checkFAParent(ctx, sc, cur); err != nil {
			cur.FaLevel = prev
			return nil, err
		}
	}
	// enabled is not patchable here: a disabled FA is a deleted FA (DELETE
	// /fa/{id}). A bool PATCH field could not tell "omitted" from "false", and
	// silently disabling a monitored service is worse than refusing the call.
	if err := s.dep.FA.UpdateFA(ctx, cur); err != nil {
		return nil, err
	}
	return cur, nil
}

// DeleteFA removes a functional asset and its members. A FA that still has
// child FAs is refused (409): deleting a tunnel would otherwise orphan every
// segment under it.
func (s *Service) DeleteFA(ctx context.Context, sc Scope, id uint64) error {
	if err := s.requireFA(); err != nil {
		return err
	}
	fa, err := s.dep.FA.GetFA(ctx, id)
	if err != nil {
		return err
	}
	if err := requireDomain(sc, fa.Dom); err != nil {
		return err
	}
	children, err := s.dep.FA.CountChildFAs(ctx, id)
	if err != nil {
		return err
	}
	if children > 0 {
		return conflict("functional asset %s still holds %d child functional assets", fa.FaCode, children)
	}
	return s.dep.FA.DeleteFA(ctx, id)
}

// ListFAMembers returns the member rows of one FA.
func (s *Service) ListFAMembers(ctx context.Context, sc Scope, faID uint64) ([]*mechops.FaMember, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	fa, err := s.dep.FA.GetFA(ctx, faID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, fa.Dom); err != nil {
		return nil, err
	}
	return s.dep.FA.ListMembers(ctx, faID)
}

// AddFAMember binds one ledger resource to a functional asset.
//
// Enforced here (and again by uk_fa_member in the database):
//   - node-pattern FA takes child FAs, never resources (400);
//   - the resource must exist and live in the FA's domain (400);
//   - member_role is one of the three roles, redundant needs a group (400);
//   - the same resource may not appear twice in one FA (409);
//   - a FA holds at most 50 members (400).
func (s *Service) AddFAMember(ctx context.Context, sc Scope, faID uint64, in *mechops.FaMember) (*mechops.FaMember, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	fa, err := s.dep.FA.GetFA(ctx, faID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, fa.Dom); err != nil {
		return nil, err
	}
	if fa.Pattern == mechops.FaPatternNode {
		return nil, invalid("node-pattern functional asset %s takes child functional assets, not resources", fa.FaCode)
	}
	if in.ResourceID == 0 {
		return nil, invalid("resource_id is required")
	}
	res, err := s.dep.Resources.GetResource(ctx, in.ResourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	if res.Dom != fa.Dom {
		return nil, invalid("resource %s belongs to %q, not to the functional asset's domain %q",
			res.ResourceCode, res.Dom, fa.Dom)
	}
	if in.MemberRole == "" {
		in.MemberRole = mechops.FaMemberRequired
	}
	if !mechops.IsValidFaMemberRole(in.MemberRole) {
		return nil, invalid("member_role must be one of %v", mechops.AllFaMemberRoles())
	}
	if in.MemberRole == mechops.FaMemberRedundant && strings.TrimSpace(in.RedundancyGroup) == "" {
		return nil, invalid("redundancy_group is required for a redundant member")
	}
	if in.MemberRole != mechops.FaMemberRedundant {
		in.RedundancyGroup = ""
	}
	if in.Weight <= 0 {
		in.Weight = 1
	}
	if _, err := s.dep.FA.GetMember(ctx, faID, in.ResourceID); err == nil {
		return nil, conflict("resource %s is already a member of functional asset %s",
			res.ResourceCode, fa.FaCode)
	} else if !errors.Is(err, errs.ErrNotFound) {
		return nil, err
	}
	count, err := s.dep.FA.CountMembers(ctx, faID)
	if err != nil {
		return nil, err
	}
	if count >= mechops.FaMemberMax {
		return nil, invalid("functional asset %s already holds %d members (max %d)",
			fa.FaCode, count, mechops.FaMemberMax)
	}
	in.ID = 0
	in.FaID = faID
	if err := s.dep.FA.AddMember(ctx, in); err != nil {
		if isDuplicate(err) {
			return nil, conflict("resource %s is already a member of functional asset %s",
				res.ResourceCode, fa.FaCode)
		}
		return nil, err
	}
	return in, nil
}

// RemoveFAMember unbinds one resource. The last member cannot be removed: a FA
// with no members has no derivable state, and FR-104 fixes the floor at 1.
func (s *Service) RemoveFAMember(ctx context.Context, sc Scope, faID, resourceID uint64) error {
	if err := s.requireFA(); err != nil {
		return err
	}
	fa, err := s.dep.FA.GetFA(ctx, faID)
	if err != nil {
		return err
	}
	if err := requireDomain(sc, fa.Dom); err != nil {
		return err
	}
	if _, err := s.dep.FA.GetMember(ctx, faID, resourceID); err != nil {
		return err
	}
	count, err := s.dep.FA.CountMembers(ctx, faID)
	if err != nil {
		return err
	}
	if count <= mechops.FaMemberMin {
		return conflict("functional asset %s must keep at least %d member", fa.FaCode, mechops.FaMemberMin)
	}
	// min_required is this instance's own floor, not just a global constant:
	// shrinking below it turns a confirmed, currently-served functional asset
	// into one that can never reach normal again (permanently down, permanently
	// dragging the availability number down) with no error anywhere (QA S0-R2).
	if count-1 < int64(fa.MinRequired) {
		return conflict(
			"functional asset %s: min_required=%d but only %d member(s); removing this one would leave %d, "+
				"below the minimum-available floor — lower min_required first, otherwise the asset can never reach normal again",
			fa.FaCode, fa.MinRequired, count, count-1)
	}
	return s.dep.FA.DeleteMember(ctx, faID, resourceID)
}

// ConfirmFA marks the instance as field-confirmed (FR-104 现场确认后生效).
//
// Confirmation is the gate between "a drawing" and "a monitored service": it
// requires at least one member and a min_required the member set can actually
// satisfy, otherwise the FA would be born permanently down.
func (s *Service) ConfirmFA(ctx context.Context, sc Scope, id uint64) (*mechops.FunctionalAsset, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	fa, err := s.dep.FA.GetFA(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, fa.Dom); err != nil {
		return nil, err
	}
	count, err := s.dep.FA.CountMembers(ctx, id)
	if err != nil {
		return nil, err
	}
	if count < mechops.FaMemberMin {
		return nil, invalid("functional asset %s has no member; add at least %d before confirming",
			fa.FaCode, mechops.FaMemberMin)
	}
	if int64(fa.MinRequired) > count {
		return nil, invalid("min_required %d exceeds the %d member(s) of %s",
			fa.MinRequired, count, fa.FaCode)
	}
	now := time.Now()
	fa.ConfirmedAt = &now
	if err := s.dep.FA.UpdateFA(ctx, fa); err != nil {
		return nil, err
	}
	return fa, nil
}

// FAOfResource is the reverse lookup used by the 换机 flow: which functional
// assets a resource belongs to. Missing membership is an empty list, not an
// error — most assets are not part of any FA yet.
func (s *Service) FAOfResource(ctx context.Context, resourceID uint64) ([]uint64, error) {
	if s.dep.FA == nil {
		return nil, nil
	}
	return s.dep.FA.FAsOfResource(ctx, resourceID)
}
