package mechops

// T-32 / FR-403：**派单候选**与**代派**两个用例。
//
// 两条口径写死在这里：
//
//  1. **候选只出本中心**（`section_code` 相等），写入口再判一次。
//     列表过滤与写入口拒绝是两道独立的关：客户端可能缓存了旧列表，也可能有人直接
//     构造请求 —— 写入口必须自己判，不能依赖"列表已经过滤过"。
//  2. **首派与改派走两条不同的路**。`pending→assigned` 是状态机合法边；
//     `assigned→assigned` **不是边**，改派绝不能塞进 TransitionOrder（会被 409
//     打回），而是直接写 assignee_id + 追加一条 `from_status == to_status` 的事件
//     （与 note / action / part_issued 同形）。
//
// 跨中心为什么是 409 而不是 403：调用方明明有 orders:write，403 会让他去求权限、
// 找管理员，而真正的问题是"这个人不在你的路段"。409 的语义是"请求与当前状态/
// 组织边界冲突"，**能改的是请求本身**（与 T-29 用 409 表达"同故障已有在途单"
// 是同一用法）。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 两个派单哨兵。与档案的哨兵同理：它们同时 wrap errs.ErrConflict，mapError 是
// 顺序 switch，必须排在 errs.ErrConflict 之前判定。
var (
	// ErrDispatchCrossSection 技术员的驻地不在订单的路段内。
	ErrDispatchCrossSection = errors.New("mechops.dispatch_cross_section")
	// ErrDispatchNotAllowed 该状态下不允许派单（processing 及之后）。
	ErrDispatchNotAllowed = errors.New("mechops.dispatch_not_allowed")
)

// crossSectionError 带 `details{technician_section, order_section}`：
// 调用方一眼能看出"是 A 路段的人被派给了 B 路段的单"。
type crossSectionError struct {
	TechnicianSection string
	TechnicianDom     string
	OrderSection      string
	OrderDom          string
}

func (e *crossSectionError) Error() string {
	return fmt.Sprintf("mechops.dispatch_cross_section: 技术员驻地属于路段 %q，与订单的路段 %q 不同；跨中心派单需要先调整技术员的驻地站点",
		e.TechnicianSection, e.OrderSection)
}

func (e *crossSectionError) Is(target error) bool {
	return target == ErrDispatchCrossSection || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 `details` 段。
func (e *crossSectionError) ErrorDetail() any {
	return map[string]any{
		"technician_section": e.TechnicianSection,
		"order_section":      e.OrderSection,
		"technician_dom":     e.TechnicianDom,
		"order_dom":          e.OrderDom,
	}
}

// dispatchNotAllowedError 表达"人已经在干了，改派等于抢活"。
type dispatchNotAllowedError struct{ Status string }

func (e *dispatchNotAllowedError) Error() string {
	return fmt.Sprintf("mechops.dispatch_not_allowed: 订单当前状态是 %q，只能在 pending（首派）或 assigned（改派）时派单；已开工/已结束的单要换人请先取消重开",
		e.Status)
}

func (e *dispatchNotAllowedError) Is(target error) bool {
	return target == ErrDispatchNotAllowed || target == errs.ErrConflict
}

func (e *dispatchNotAllowedError) ErrorDetail() any {
	return map[string]any{"status": e.Status}
}

// ---------------------------------------------------------------------------
// 候选查询（GET /orders/{id}/assign-candidates）
// ---------------------------------------------------------------------------

// DispatchCandidates 返回这张单的可派候选（只读、幂等）。
//
// 步骤与设计 §10.1 的顺序一致，其中两步的顺序是有理由的：
//   - **停用账号过滤在打分之前**：被过滤的人不该占用 total，也不该参与排序；
//   - **站点树索引只建一次**：候选集 ≤ 一个路段的人，但树是每次请求都要用的。
func (s *Service) DispatchCandidates(ctx context.Context, sc Scope, orderID uint64, limit int) (*DispatchCandidatesView, error) {
	if err := s.requireTechnicians(); err != nil {
		return nil, err
	}
	o, err := s.dep.Orders.GetOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, withTarget(err, TargetWorkOrder, uitoa(o.ID))
	}
	// T51-09：候选面板是**这张单**的派生视图（姓名 / 班组 / 当班 / 在途单数），
	// 所以它和详情同一条行级判据。少了它，F 用别人的单号就能把整个路段的花名册
	// 与排班拉出来 —— 那是比"看到一张单"大得多的信息面。
	if err := requireOrderAccess(sc, o, ActionOrderCandidatesRead); err != nil {
		return nil, err
	}
	now := time.Now()
	target := s.dispatchTarget(ctx, o)

	q := DispatchCandidateQuery{SectionCode: o.SectionCode, Dom: o.Dom}
	if q.Dom == "" {
		// 存量工单（dom 为空串）不能因此匹配不到任何人：退到 Scope 的域集合。
		q.Domains, _ = domFilter(sc)
	}
	rows, sectionTotal, err := s.dep.Technicians.ListDispatchCandidates(ctx, q)
	if err != nil {
		return nil, err
	}

	statuses, directoryAvailable := s.userStatuses(ctx)

	view := &DispatchCandidatesView{
		Items: []DispatchCandidate{}, Reason: DispatchReasonNone,
		DirectoryAvailable: directoryAvailable, Target: target,
	}

	// 站点树索引：一次全量（几十到几百行），用于算 LCA 距离。
	siteIndex := s.siteParentIndex(ctx, sc)

	// 在途单数只查这一批人（一次 GROUP BY）。
	userIDs := make([]uint64, 0, len(rows))
	for _, row := range rows {
		userIDs = append(userIDs, row.UserID)
	}
	counts, err := s.dep.Technicians.InFlightCounts(ctx, userIDs)
	if err != nil {
		return nil, err
	}

	scored := make([]DispatchCandidate, 0, len(rows))
	for _, row := range rows {
		// 账号停用 / 已删除 → 过滤并计数。派给已停用账号 = 工单扔进黑洞：
		// 没人能登录、没人接、SLA 一路 breach 到 T-30 自动升级。
		if directoryAvailable {
			if status, ok := statuses[row.UserID]; !ok || status != UserStatusActive {
				view.ExcludedInactive++
				continue
			}
		}
		skills, registered, invalid := ParseTechnicianSkills(row.SkillsJSON)
		distance := SiteDistance(siteIndex, row.HomeSiteID, target.SiteID)
		skillScore := SkillScore(skills, registered, target.ResourceType, target.FaultFamily)
		locationScore := LocationScore(distance)
		inFlight := counts[row.UserID]
		loadScore := LoadScore(inFlight)
		dutyState := DeriveDutyState(row.OnDuty, row.OnDutyUpdatedAt, now)
		scored = append(scored, DispatchCandidate{
			TechnicianID: row.ID, UserID: row.UserID, Name: row.Name, TeamCode: row.TeamCode,
			HomeSiteID: row.HomeSiteID, HomeSiteCode: row.HomeSiteCode,
			Distance: distance, DutyState: dutyState, InFlight: inFlight,
			// score 由 factors 复算得出（不手写第二遍算式）：这是
			// "Σ factors×weight == score" 的构造保证，不是事后检查。
			Score:              DispatchScore(skillScore, locationScore, loadScore),
			MaxScore:           MaxDispatchScore,
			Factors:            DispatchFactors(skillScore, locationScore, loadScore),
			SkillsUnregistered: !registered, SkillsInvalid: invalid,
			DutyStale: dutyState == DutyStateStale,
		})
	}

	SortDispatchCandidates(scored)
	view.Total = len(scored)
	if limit <= 0 {
		limit = DispatchDefaultLimit
	}
	if limit > DispatchMaxLimit {
		limit = DispatchMaxLimit
	}
	if len(scored) > limit {
		scored = scored[:limit]
	}
	view.Items = scored

	// 空列表的三种原因（**200 + 空数组，不是 409**：空结果不是错误）。
	if len(scored) == 0 {
		switch {
		case sectionTotal == 0:
			view.Reason = DispatchReasonNoTechnicians
		case len(rows) == 0:
			view.Reason = DispatchReasonNoOnDuty
		default:
			// 有当班的人，但全部被账号目录过滤掉了。
			view.Reason = DispatchReasonAllInactive
		}
	}
	return view, nil
}

// dispatchTarget 推导"这张单需要什么"。
//
// 需求从**工单自己的列**推，不查 incident、不查 symptom（设计 §3.3）：
//   - resource_type 来自主设备（一次查，派单面板本来就要显示设备名）；
//   - fault_family 来自 `order.fault_family`（T-29 加的列，零查询）。
//
// ⚠️ 不查 `incident.rule`（= fault_code）：①症状单的 rule 是 mechops_symptom，
// 解析不出码；②现场报修 / 台账整改的单没有 incident；③多一次跨表查询换来的
// 只是更细的轴，而人不会按规则码声明技能。
func (s *Service) dispatchTarget(ctx context.Context, o *mechops.WorkOrder) DispatchTarget {
	target := DispatchTarget{
		ResourceID: o.PrimaryResourceID, FaultFamily: o.FaultFamily,
		SectionCode: o.SectionCode,
	}
	if o.PrimaryResourceID == 0 || s.dep.Resources == nil {
		return target
	}
	res, err := s.dep.Resources.GetResource(ctx, o.PrimaryResourceID)
	if err != nil {
		// 设备行不存在（软删 / 台账错误）不是派单的阻断条件：技能维度退化成
		// 中性 50，位置维度退化成未知 50，候选照样出得来。
		// 但**数据库故障不能吞**：吞掉会让 panel 显示"这张单不需要技能"。
		if !errors.Is(err, errs.ErrNotFound) {
			s.log.Warn("mechops: dispatch target resource lookup failed", "order", o.ID, "err", err)
		}
		return target
	}
	if res == nil {
		return target
	}
	target.ResourceType = res.ResourceType
	target.SiteID = res.SiteID
	return target
}

// siteParentIndex 建 id → parent_id 的索引（失败时返回空索引 = 全部未知距离）。
//
// 失败不阻断：位置维度退化成中性 50，与"技术员没登记驻地"是同一种降级。
// **但必须留日志** —— 静默的空索引会让所有人位置同分，而读者以为那是真实排序。
func (s *Service) siteParentIndex(ctx context.Context, sc Scope) map[uint64]*uint64 {
	index := map[uint64]*uint64{}
	if s.dep.Sites == nil {
		return index
	}
	domains, _ := domFilter(sc)
	rows, err := s.dep.Sites.SiteParentIndex(ctx, domains)
	if err != nil {
		s.log.Warn("mechops: site parent index unavailable; location scores fall back to neutral", "err", err)
		return index
	}
	for _, row := range rows {
		index[row.ID] = row.ParentID
	}
	return index
}

// ---------------------------------------------------------------------------
// 代派（POST /orders/{id}/assign）
// ---------------------------------------------------------------------------

// AssignOrder 把订单派给一名技术员（人工选定才写工单 —— 候选接口本身不写库）。
//
// 三种情形与它们的事件形态（设计 §7.1）：
//
//	情形      状态变化              事件             payload
//	自领      pending→assigned      assigned(既有)   mode=self
//	代派首派  pending→assigned      assigned(既有)   mode=dispatched + 收单人
//	改派      assigned→assigned     assigned(既有)   + previous_assignee_id
//
// **不扩事件闭集**（仍 11 类）：新类型不携带新信息（`actor_id` 是谁、payload 给谁/
// 原来是谁、`to_status` 变成什么已经穷尽），而扩闭集的成本是每次都要同步
// `IsValidWOEventType` 与那个名字里带数字的测试。
func (s *Service) AssignOrder(ctx context.Context, sc Scope, orderID, targetUserID uint64, note string) (*OrderDetail, error) {
	if err := s.requireTechnicians(); err != nil {
		return nil, err
	}
	if targetUserID == 0 {
		return nil, invalid("user_id is required")
	}
	o, err := s.dep.Orders.GetOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, err
	}
	// 行级：派单是**写面**，与候选（ActionOrderCandidatesRead）同一条判据 ——
	// "先能读候选，才谈得上派"。T-51 之前这里只有 requireDomain，于是 F
	// （持有 orders:write）能给同中心**任何人**的工单改派，包括把别人名下的
	// 单改派给自己（= 抢单）。下面那条"F 只能派给自己"挡的是**收单人**，挡不住
	// 抢别人已经接下的单。
	//
	// 两条守卫是不同层次，别合并：
	//
	//	requireOrderAccess  —— 这张单**轮到谁碰**（单的行归属）
	//	下面那条 RoleIn 判据 —— 你**能派给谁**（收单人的选择范围）
	//
	// 顺序也重要：行级在前，则"别人名下的单"无论派给谁都是 out_of_assignee
	// 一条码；把 F 派单限制放前面会让它变成裸 403（deny_code 落兜底值），
	// 审计里从此分不出"抢单"与"想派给别人"。
	if err := requireOrderAccess(sc, o, ActionOrderAssign); err != nil {
		return nil, err
	}
	// F（现场技师）只能把单派给自己（= 自领）；派给别人是 403。
	//
	// 判据必须是**这张工单所在中心**的角色（T-51 §4.7.1 #1）：在 A 中心是 S 的
	// 人可以在 A 中心给别人派单；在 B 中心是 F 的人只能派给自己。用
	// IsFieldScope() 会把"我在 A 是 S"的能力一起砍掉 —— 那是多中心角色最常见的
	// 误伤方向。
	if sc.RoleIn(o.Dom) == RoleField && targetUserID != sc.UserID {
		return nil, fmtForbidden()
	}
	tech, err := s.dep.Technicians.GetTechnicianByUser(ctx, targetUserID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, &technicianNotFoundError{UserID: targetUserID}
		}
		return nil, err
	}
	site, err := s.requireHomeSite(ctx, tech.HomeSiteID)
	if err != nil {
		return nil, err
	}
	// 跨中心：section 与 dom 两条都要过（dom 是防御历史数据不一致：站点换域、
	// 或 section 站点被手改成别的 dom）。order.Dom 为空时只能比 section。
	if o.SectionCode == "" || site.SectionCode != o.SectionCode ||
		(o.Dom != "" && site.Dom != o.Dom) {
		return nil, &crossSectionError{
			TechnicianSection: site.SectionCode, TechnicianDom: site.Dom,
			OrderSection: o.SectionCode, OrderDom: o.Dom,
		}
	}
	// P2-8 / FR-403: the candidate list hard-filters on_duty=false; the write
	// path must enforce the same rule instead of accepting an off-duty tech
	// (a cached candidate list or a hand-built request must not bypass it).
	// 400 (mechops.invalid_argument) with a clear message: the caller can fix
	// the request by choosing an on-duty technician.
	if !tech.OnDuty {
		return nil, invalid("technician %d (%s) is off duty (on_duty=false); choose an on-duty technician or set on_duty=true first",
			tech.UserID, tech.Name)
	}

	from := o.Status
	mode := "dispatched"
	if sc.UserID == tech.UserID {
		mode = "self"
	}
	payload := map[string]any{
		"mode": mode, "assignee_id": tech.UserID,
		"assignee_team": tech.TeamCode, "technician_id": tech.ID,
	}
	switch o.Status {
	case mechops.OrderPending:
		// 首派：状态机里 pending→assigned 是合法边（order_uc.go 的
		// orderTransitions），但这里**不能调 TransitionOrder**：它把
		// `o.AssigneeID` 写死成调用者 sc.UserID（自领语义），代派会被写错人。
		o.Status = mechops.OrderAssigned
	case mechops.OrderAssigned:
		// 改派：`assigned→assigned` **不是状态机的边**，所以走这里 ——
		// 直接写 assignee_id 并追加一条 from==to 的事件（与 part_issued 同形）。
		// 塞进 TransitionOrder 会被 orderTransitions 判成"非法流转"打 409。
		previous := uint64(0)
		if o.AssigneeID != nil {
			previous = *o.AssigneeID
		}
		payload["previous_assignee_id"] = previous
	default:
		// processing 及之后：人已经在干了，改派等于抢活（要换人走取消重开）。
		return nil, &dispatchNotAllowedError{Status: o.Status}
	}
	// ⚠️ 写进工单的是 **technician.user_id**，不是 technician.id。
	// 写错会让 field_scope.go 的 F 行级隔离静默失效（SQL 不报错，只是查不到）。
	assignee := tech.UserID
	o.AssigneeID = &assignee
	o.AssigneeTeam = tech.TeamCode

	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventAssigned, FromStatus: from, ToStatus: o.Status,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(payload), Note: note,
	}
	if err := s.dep.Orders.UpdateOrder(ctx, o, ev); err != nil {
		return nil, err
	}
	return s.GetOrder(ctx, sc, orderID)
}
