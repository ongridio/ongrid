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
//  3. 节点型的组成互斥（D-04）—— 子节点优先是 FA；同一节点不得既挂子 FA
//     又挂设备。空节点可先挂设备或先挂子 FA，选定一类后另一类即锁死；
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

// FAMemberView is one FA member row **plus the ledger facts the FA page needs
// about the device** (r44 / P1-03 ①).
//
// 为什么在 biz 层拼而不是让前端自己查：FA 详情页原来只有 resource_id，要显示
// 设备名/编号/生命周期得再发 N 次 GET /resources/{id}（一屏 6 个成员 6 次往返），
// 而"这个成员已经退役了"恰恰是本轮 P1-03 要一眼看见的那件事。
//
// 嵌入指针 → JSON 展平（与 ResourceDetail / FADetail 同写法），所以旧客户端读
// 到的键一个不少，只是多了三个。
type FAMemberView struct {
	*mechops.FaMember
	// LifecycleState 是台账的生命周期六态（planning…retired）。取不到设备时是
	// 空串 —— "不知道"不猜成 in_service（猜成在役会让退役成员看起来正常）。
	LifecycleState string `json:"lifecycle_state"`
	ResourceCode   string `json:"resource_code,omitempty"`
	ResourceName   string `json:"resource_name,omitempty"`
}

// FADetail is GET /fa/{id}: the functional asset plus its member rows.
type FADetail struct {
	*mechops.FunctionalAsset
	Members []*FAMemberView `json:"members"`
}

// memberViews 把成员行投影成带台账事实的视图（r44 / P1-03 ①）。
//
// 一次批量 ListResources 取 lifecycle_state / resource_code / name（成员数 ≤ 50，
// 一页装得下；仍按 150 分块，与 enrichLedgerItems 同款，防的是将来放宽上限）。
//
// 退化策略（故意）：Resources 端口为 nil 或查询报错 → **不带生命周期**返回，
// 不让 FA 详情整页 500。FA 页的核心信息是"这台功能体由哪些设备组成"，
// 台账读不到时它仍然可读，只是少了"已退役"这一层标注（前端在生命周期为空
// 串时不渲染芯片）。
func (s *Service) memberViews(ctx context.Context, members []*mechops.FaMember) []*FAMemberView {
	out := make([]*FAMemberView, 0, len(members))
	if len(members) == 0 {
		return out
	}
	facts := s.memberResourceFacts(ctx, members)
	for _, m := range members {
		if m == nil {
			continue
		}
		view := &FAMemberView{FaMember: m}
		if r := facts[m.ResourceID]; r != nil {
			view.LifecycleState = r.LifecycleState
			view.ResourceCode = r.ResourceCode
			view.ResourceName = r.Name
		}
		out = append(out, view)
	}
	return out
}

// memberResourceFacts 批量取成员的台账行（id → Resource）。任何失败都返回空
// map：调用方按"取不到就没有生命周期"处理，见 memberViews 的退化策略。
func (s *Service) memberResourceFacts(ctx context.Context, members []*mechops.FaMember) map[uint64]*mechops.Resource {
	out := make(map[uint64]*mechops.Resource, len(members))
	if s.dep.Resources == nil || len(members) == 0 {
		return out
	}
	const chunkSize = 150 // Page.Normalize caps PageSize at 200
	for start := 0; start < len(members); start += chunkSize {
		end := start + chunkSize
		if end > len(members) {
			end = len(members)
		}
		ids := make([]uint64, 0, end-start)
		for _, m := range members[start:end] {
			if m != nil && m.ResourceID != 0 {
				ids = append(ids, m.ResourceID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		rows, _, err := s.dep.Resources.ListResources(ctx, ResourceQuery{
			IDs: ids, Page: Page{Page: 1, PageSize: len(ids)},
		})
		if err != nil {
			continue
		}
		for _, r := range rows {
			if r != nil {
				out[r.ID] = r
			}
		}
	}
	return out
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
	return &FADetail{FunctionalAsset: fa, Members: s.memberViews(ctx, members)}, nil
}

// ListFAStateHistory returns the state-transition timeline of one functional
// asset, newest first (D-08: FR-105 「状态流水可追溯」 needs an HTTP read path).
//
// Same authorization as GET /fa/{id} (requireDomain on the FA's dom). limit is
// clamped to 1..200 (default 50) so a caller cannot pull an unbounded slice of
// the append-only history.
func (s *Service) ListFAStateHistory(ctx context.Context, sc Scope, faID uint64, limit int) ([]*mechops.FaStateHistory, error) {
	if err := s.requireFA(); err != nil {
		return nil, err
	}
	if s.dep.FAStateHistory == nil {
		return nil, fmt.Errorf("%w: functional asset state history is not wired", errs.ErrNotWiredYet)
	}
	fa, err := s.dep.FA.GetFA(ctx, faID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, fa.Dom); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.dep.FAStateHistory.ListFAStateHistory(ctx, faID, limit)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []*mechops.FaStateHistory{}
	}
	return rows, nil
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
	// The reverse half of D-04: a node that already holds ledger devices must not
	// later gain child functional assets. One node is either device-composed or
	// FA-composed — mixing both makes the parent's weight meaningless (one
	// "member" is a device, another is a whole segment).
	members, err := s.dep.FA.CountMembers(ctx, parent.ID)
	if err != nil {
		return err
	}
	if members > 0 {
		return invalid(
			"parent %s already holds %d device member(s); a node cannot hold both device members and child functional assets",
			parent.FaCode, members)
	}
	return nil
}

// UpdateFA patches the modeling form.
//
// 这个入口无法区分"请求没带 collect_tier_override"与"请求显式带了空串"：
// 两者解出来都是 ""。PATCH /fa/{id} 能区分（JSON 键存在与否），走
// UpdateFAWithPresence；这里的语义保持"非空才改"。
func (s *Service) UpdateFA(ctx context.Context, sc Scope, id uint64, patch *mechops.FunctionalAsset) (*mechops.FunctionalAsset, error) {
	return s.UpdateFAWithPresence(ctx, sc, id, patch, false)
}

// UpdateFAWithPresence is UpdateFA for callers that can distinguish an omitted
// JSON field from an explicitly present empty one (PATCH /fa/{id}).
//
// collectTierOverrideSet=true 表示请求体里出现了 collect_tier_override 键：
// 此时即使值是 "" 也要写下去 —— 归一化把它变成 ""，即清掉覆盖、回落全局
// 分档规则（47 r21 复验 N2：此前用 `!= ""` 判断，导致 "" 清不掉覆盖）。
func (s *Service) UpdateFAWithPresence(ctx context.Context, sc Scope, id uint64, patch *mechops.FunctionalAsset, collectTierOverrideSet bool) (*mechops.FunctionalAsset, error) {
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
		if patch.Pattern != cur.Pattern {
			if err := s.recheckPatternChange(ctx, cur, patch.Pattern); err != nil {
				return nil, err
			}
			cur.Pattern = patch.Pattern
		}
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
	// 三档遥测的人工覆盖（T-15）：非法值不报错，一律归一成空串（回落全局规则）。
	// 空串同样是合法输入 —— 它表示"清掉覆盖"，所以不能用 `!= ""` 判断是否要处理
	// （那会让覆盖永远清不掉）。判断依据是"这次 PATCH 是否表达了这个字段"：
	// 带键到达（collectTierOverrideSet）或值非空都算表达。
	if collectTierOverrideSet || patch.CollectTierOverride != "" {
		cur.CollectTierOverride = NormalizeCollectTier(patch.CollectTierOverride)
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

// ListFAMembers returns the member rows of one FA, with the ledger facts
// (lifecycle_state / resource_code / resource_name) the FA page renders
// (r44 / P1-03 ① / A5 — 与 GET /fa/{id} 同一个投影，两处不会说不一样的话)。
func (s *Service) ListFAMembers(ctx context.Context, sc Scope, faID uint64) ([]*FAMemberView, error) {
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
	members, err := s.dep.FA.ListMembers(ctx, faID)
	if err != nil {
		return nil, err
	}
	return s.memberViews(ctx, members), nil
}

// AddFAMember binds one ledger resource to a functional asset.
//
// Enforced here (and again by uk_fa_member in the database):
//   - a node-pattern FA is device-composed OR child-FA-composed, never both:
//     a node already holding child FAs rejects devices (400), and a node already
//     holding device members rejects further child FAs (400);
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
	// FR-104 规则 3 按 D-04 的裁决执行：**子节点优先是 FA，但同一节点不得既挂
	// 子 FA 又挂设备**。因此只有在"这个节点已经由子功能体组成"时才拒绝设备成员；
	// 空节点允许先挂设备（PRD 附录 B 有 7 类节点型模板的必需成员就是台账设备：
	// 收费站 / 视频点 / 事件检测点 / 情报板 / 通信站 / 网络节点 / 变电所）。
	//
	// 规则 3 原本要防的"隧道直接挂 200 台设备"仍然成立：隧道模板是 child_fa
	// 策略，实例化时先挂子 FA，之后再挂设备就会命中下面的分支（错误码与文案
	// 保持不变，前端已依赖）。
	if fa.Pattern == mechops.FaPatternNode {
		children, err := s.dep.FA.CountChildFAs(ctx, fa.ID)
		if err != nil {
			return nil, err
		}
		if children > 0 {
			return nil, invalid("node-pattern functional asset %s takes child functional assets, not resources", fa.FaCode)
		}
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
	// r44 / P1-03 / D-r44-4：退役设备不得再成为功能体成员。
	//
	// 这一条是"状态计算不含退役"的**第二道口子**（第一道是退役那一刻的
	// releaseResourceBindings，第三道是存量的一次性修复
	// POST /fa/members/purge-retired）。三条合起来让
	// `COUNT(retired ∧ live member) = 0` 由**数据**保证，于是 fa_state.go 的
	// DeriveFAState 不需要在成员筛选里读台账表（那会把两个聚合根的耦合写进
	// 10s 一拍的最热循环）。
	//
	// 400 而不是 409：这不是"已经存在了"，而是请求本身不该被接受 —— 前端沿用
	// 现有错误提示即可（§2.2 错误语义表最后一行）。
	if res.LifecycleState == mechops.LifecycleRetired {
		return nil, invalid("resource %s is retired and cannot join a functional asset", res.ResourceCode)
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

// recheckPatternChange enforces the composition invariant when a PATCH flips
// the pattern (QA F-2).
//
// Without it the node rule is bypassable in one step: a node that already holds
// child FAs could be flipped to channel, and from then on AddFAMember sees
// "not a node" and happily binds ledger devices — producing a non-node FA that
// owns children AND devices, which is exactly what D-04 forbids.
func (s *Service) recheckPatternChange(ctx context.Context, fa *mechops.FunctionalAsset, next string) error {
	children, err := s.dep.FA.CountChildFAs(ctx, fa.ID)
	if err != nil {
		return err
	}
	if children > 0 && next != mechops.FaPatternNode {
		return invalid(
			"functional asset %s is composed of %d child functional asset(s) and cannot be turned into a %s; only a node may hold child functional assets",
			fa.FaCode, children, next)
	}
	members, err := s.dep.FA.CountMembers(ctx, fa.ID)
	if err != nil {
		return err
	}
	if members > 0 && next == mechops.FaPatternNode {
		return invalid(
			"functional asset %s already holds %d device member(s); a node cannot hold both device members and child functional assets",
			fa.FaCode, members)
	}
	return nil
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
	// QA F-3: a node may be composed of child FAs instead of devices (D-04
	// forbids holding both, so the two counts never overlap). Counting only
	// fa_members made a fully assembled tunnel permanently unconfirmable —
	// it could never enter state derivation or the availability denominator.
	children := int64(0)
	if fa.Pattern == mechops.FaPatternNode {
		if children, err = s.dep.FA.CountChildFAs(ctx, id); err != nil {
			return nil, err
		}
	}
	total := count + children
	if total < mechops.FaMemberMin {
		if fa.Pattern == mechops.FaPatternNode {
			return nil, invalid(
				"functional asset %s has no component; add at least %d device member(s) or child functional asset(s) before confirming",
				fa.FaCode, mechops.FaMemberMin)
		}
		return nil, invalid("functional asset %s has no member; add at least %d before confirming",
			fa.FaCode, mechops.FaMemberMin)
	}
	if int64(fa.MinRequired) > total {
		return nil, invalid("min_required %d exceeds the %d component(s) of %s",
			fa.MinRequired, total, fa.FaCode)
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
