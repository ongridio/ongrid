package mechops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 资源生命周期与变更事件（FR-102）
//
// 生命周期回答「这台设备处在采购到退役的哪一步」；变更事件回答「它被换过、
// 迁过、升级过几次，每次之后有没有验过」。两者都写审计，都不写功能体状态流水。
//
// 换机（replace）是唯一带连带动作的变更：新设备继承旧设备的 FA 成员关系
// （同角色、同冗余组、同权重），旧设备置 retired 并退出可用率分母。
// ---------------------------------------------------------------------------

// LifecycleInput is the body of PATCH /resources/{id}/lifecycle.
type LifecycleInput struct {
	LifecycleState string `json:"lifecycle_state"`
	Reason         string `json:"reason"`
}

// LifecycleResult is the PATCH /resources/{id}/lifecycle response.
type LifecycleResult struct {
	Resource *mechops.Resource `json:"resource"`
	From     string            `json:"from"`
	To       string            `json:"to"`
	// R-05 retire side effects: what was stopped / detached, plus anything the
	// operator must finish by hand (e.g. an FA below its minimum floor).
	DetachedFAs     []string `json:"detached_fas,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
	DisabledTargets int      `json:"disabled_targets,omitempty"`
}

// SetResourceLifecycle moves one asset along the 6-state ledger lifecycle.
//
// A move the transition table does not allow is 409: retiring a device and
// then "un-retiring" it is almost always a mistake that silently re-enters the
// availability denominator.
//
// The retire side effects (status=retired, enabled=false, the legacy retired
// flag) are applied whenever the RESULTING state is retired — not only when
// from != next. That includes the idempotent self-loop (retired → retired,
// which stays a 200), so a row that was imported straight into retired, or one
// an operator re-submits to correct, ends up in exactly one shape. Without
// them the asset is excluded from the availability denominator yet keeps
// being collected and alerted ("invisible but still ringing").
func (s *Service) SetResourceLifecycle(ctx context.Context, sc Scope, id uint64, in LifecycleInput) (*LifecycleResult, error) {
	cur, err := s.dep.Resources.GetResource(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, cur.Dom); err != nil {
		return nil, err
	}
	next := mechops.NormalizeLifecycleState(in.LifecycleState)
	if !mechops.IsValidLifecycleState(next) {
		return nil, invalid("lifecycle_state must be one of %v", mechops.AllLifecycleStates())
	}
	// D-09 / PRD §3.11: retiring is an irreversible dangerous operation
	// (retired is a terminal state — retired -> in_service is refused), so it
	// must carry a non-empty reason. Whitespace-only is empty.
	if next == mechops.LifecycleRetired && strings.TrimSpace(in.Reason) == "" {
		return nil, invalid("reason is required when retiring resource %s", cur.ResourceCode)
	}
	from := mechops.NormalizeLifecycleState(cur.LifecycleState)
	// FR-109 R-109-4：未审批赋码的草稿资源不得进入在役。
	//
	// 判在迁移表**之前**：一张 planning 草稿要直跳 in_service 时，先走迁移表
	// 会得到「planning → in_service 不合法」—— 那是另一件事（要经 purchased、
	// installed 两步）。真正的原因是"它还没赋码"，两句话给的下一步动作完全不同：
	// 前者去改状态，后者去等审批。而 planning → purchased 仍然允许：草稿可以
	// 先采购、先装机，只是不能投运（投运就要被采集、被计入可用率分母）。
	if !IsCodeApproved(cur) && next == mechops.LifecycleInService {
		return nil, NewCodeNotApprovedError(cur.ID, codeRequestIDOf(cur), "resource.lifecycle")
	}
	if !mechops.LifecycleTransitionAllowed(from, next) {
		return nil, conflict("lifecycle transition %s -> %s is not allowed for %s", from, next, cur.ResourceCode)
	}
	if from != next {
		if err := s.dep.Resources.SetLifecycleState(ctx, id, next); err != nil {
			return nil, err
		}
		cur.LifecycleState = next
	}
	// The retire side effects are keyed off the RESULTING state, not off the
	// transition. Keying them off "from != next" left two real paths unhandled
	// (QA S0-R2):
	//
	//   - an asset imported straight as lifecycle_state=retired never ran them,
	//     so it stayed enabled=true and kept collecting and alerting while
	//     being excluded from the availability denominator ("看不见但一直在叫");
	//   - re-PATCHing an already retired asset (retired → retired, a legal
	//     idempotent self-loop) ran them zero times, so the one call an operator
	//     would make to correct such a row did nothing.
	//
	// Applying them whenever the target is retired makes both paths correct and
	// keeps the self-loop idempotent: SetResourceRetired is a plain UPDATE.
	result := &LifecycleResult{Resource: cur, From: from, To: next}
	if next == mechops.LifecycleRetired {
		if err := s.dep.Resources.SetResourceRetired(ctx, id); err != nil {
			return nil, err
		}
		cur.LifecycleState = next
		cur.Status = mechops.StatusRetired
		cur.Enabled = false
		// R-05: a retired asset must stop collecting and leave its functional
		// assets (when the FA floor allows) — before this, retiring left the
		// collect target enabled and the FA membership dangling.
		detached, warnings, disabled := s.releaseResourceBindings(ctx, cur, false)
		result.DetachedFAs = detached
		result.Warnings = warnings
		result.DisabledTargets = disabled
	}
	return result, nil
}

// AssetChangeInput is the body of POST /resources/{id}/changes.
type AssetChangeInput struct {
	ChangeType      string  `json:"change_type"`
	NewResourceID   *uint64 `json:"new_resource_id,omitempty"`
	Reason          string  `json:"reason"`
	DowntimeMinutes *int    `json:"downtime_minutes,omitempty"`
}

// ListAssetChanges returns the change history of one asset (both sides).
//
// Rows still in verification_state=pending are re-evaluated on read. That is
// how FR-102's "变更后 5 分钟内出验证结果" holds without a background loop: the
// evaluation is a pure function over data the manager already has (status
// snapshot + props), so paying it at read time is cheaper than a worker and
// cannot drift from the data it describes.
func (s *Service) ListAssetChanges(ctx context.Context, sc Scope, resourceID uint64, p Page, changeType string) ([]*mechops.AssetChange, int64, error) {
	p.Normalize()
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, 0, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, 0, withTarget(err, TargetResource, uitoa(res.ID))
	}
	// T51-10：变更历史是设备卡的一个 tab（"这台设备被谁动过"）。它比详情更敏感
	// —— 里面有换件记录与停机时长，所以与详情同一条行级判据。
	if err := s.requireResourceVisible(ctx, sc, res, ActionResourceChangesRead); err != nil {
		return nil, 0, err
	}
	if changeType != "" && !mechops.IsValidAssetChangeType(changeType) {
		return nil, 0, invalid("change_type must be one of %v", mechops.AllAssetChangeTypes())
	}
	rows, total, err := s.dep.Resources.ListAssetChanges(ctx, p, resourceID, changeType)
	if err != nil {
		return nil, 0, err
	}
	for _, row := range rows {
		if row.VerificationState != mechops.AssetVerifyPending {
			continue
		}
		if s.reverifyChange(ctx, row) {
			if err := s.dep.Resources.UpdateAssetChange(ctx, row); err != nil {
				s.log.Warn("mechops: asset change verification not persisted", "change", row.ChangeCode, "err", err)
			}
		}
	}
	return rows, total, nil
}

// CreateAssetChange records one change event and applies its side effects.
func (s *Service) CreateAssetChange(ctx context.Context, sc Scope, resourceID uint64, in *AssetChangeInput) (*mechops.AssetChange, error) {
	old, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, old.Dom); err != nil {
		return nil, err
	}
	changeType := mechops.NormalizeAssetChangeType(in.ChangeType)
	if !mechops.IsValidAssetChangeType(changeType) {
		return nil, invalid("change_type must be one of %v", mechops.AllAssetChangeTypes())
	}
	if in.DowntimeMinutes != nil && *in.DowntimeMinutes < 0 {
		return nil, invalid("downtime_minutes must be >= 0")
	}
	var next *mechops.Resource
	if in.NewResourceID != nil && *in.NewResourceID != 0 {
		next, err = s.dep.Resources.GetResource(ctx, *in.NewResourceID)
		if err != nil {
			return nil, err
		}
		if err := requireDomain(sc, next.Dom); err != nil {
			return nil, err
		}
		if next.ID == old.ID {
			return nil, invalid("new_resource_id must differ from the asset being changed")
		}
		if next.Dom != old.Dom {
			return nil, invalid("resource %s belongs to %q, not to the changed asset's domain %q",
				next.ResourceCode, next.Dom, old.Dom)
		}
	}
	switch changeType {
	case mechops.AssetChangeReplace:
		if next == nil {
			return nil, invalid("a replace change must name both the old and the new resource")
		}
	case mechops.AssetChangeRetire:
		if next != nil {
			return nil, invalid("a retire change does not take a new resource")
		}
	}
	change := &mechops.AssetChange{
		ChangeCode:      fmt.Sprintf("AC-%d-%d", time.Now().UnixNano(), old.ID),
		ChangeType:      changeType,
		OldResourceID:   &old.ID,
		NewResourceID:   nil,
		Reason:          strings.TrimSpace(in.Reason),
		DowntimeMinutes: in.DowntimeMinutes,
		OccurredAt:      time.Now(),
		CreatedBy:       sc.UserID,
	}
	if next != nil {
		change.NewResourceID = &next.ID
	}
	if changeType == mechops.AssetChangeReplace {
		inherited, problems, err := s.inheritFAMembership(ctx, old, next)
		if err != nil {
			return nil, err
		}
		change.Reason = joinReason(change.Reason, inherited, problems)
	}
	change.VerificationState, change.VerificationJSON = s.evaluateChange(ctx, old, next)
	if err := s.dep.Resources.CreateAssetChange(ctx, change); err != nil {
		return nil, err
	}
	// Side effects trail the event row on purpose: if the write below fails we
	// would rather have the history entry without the state move (visible,
	// correctable by a second event) than a silent state change with no trace.
	switch changeType {
	case mechops.AssetChangeReplace, mechops.AssetChangeRetire:
		if err := s.dep.Resources.SetLifecycleState(ctx, old.ID, mechops.LifecycleRetired); err != nil {
			s.log.Warn("mechops: asset change recorded but old lifecycle not retired",
				"change", change.ChangeCode, "resource", old.ResourceCode, "err", err)
		}
		if err := s.dep.Resources.SetResourceRetired(ctx, old.ID); err != nil {
			s.log.Warn("mechops: asset change recorded but old status not retired",
				"change", change.ChangeCode, "resource", old.ResourceCode, "err", err)
		}
		detached, warnings, _ := s.releaseResourceBindings(ctx, old, false)
		_ = detached
		if changeType == mechops.AssetChangeReplace && next != nil {
			warnings = append(warnings, s.migrateCollectTargetsOnReplace(ctx, old, next)...)
			warnings = append(warnings, s.migrateInspectionScopesOnReplace(ctx, old.ID, next.ID)...)
		}
		if len(warnings) > 0 {
			s.log.Warn("mechops: asset change side effects incomplete",
				"change", change.ChangeCode, "resource", old.ResourceCode, "warnings", warnings)
		}
	}
	return change, nil
}

// inheritFAMembership copies every (FA, role, redundancy group, weight) of the
// old asset onto the replacement. It returns a human-readable summary for the
// change reason plus the FAs the new asset already belonged to.
func (s *Service) inheritFAMembership(ctx context.Context, old, next *mechops.Resource) (string, []string, error) {
	if s.dep.FA == nil {
		return "", nil, nil
	}
	faIDs, err := s.dep.FA.FAsOfResource(ctx, old.ID)
	if err != nil {
		return "", nil, err
	}
	inherited := make([]string, 0, len(faIDs))
	skipped := make([]string, 0, len(faIDs))
	// FAs that hold (or now hold) the replacement — the old member is released
	// from exactly this set in the second pass (D-06 / PRD §4.6 step 3: 旧设备
	// 退出功能体，新设备加入).
	shared := make([]*mechops.FunctionalAsset, 0, len(faIDs))
	for _, faID := range faIDs {
		fa, err := s.dep.FA.GetFA(ctx, faID)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("fa#%d(not found)", faID))
			continue
		}
		if _, err := s.dep.FA.GetMember(ctx, fa.ID, next.ID); err == nil {
			// Already a member: keep the operator's own role assignment.
			skipped = append(skipped, fa.FaCode+"(already a member)")
			shared = append(shared, fa)
			continue
		}
		src, err := s.dep.FA.GetMember(ctx, fa.ID, old.ID)
		if err != nil {
			skipped = append(skipped, fa.FaCode+"(member row missing)")
			continue
		}
		member := &mechops.FaMember{
			FaID: fa.ID, ResourceID: next.ID,
			MemberRole: src.MemberRole, RedundancyGroup: src.RedundancyGroup,
			Weight: src.Weight,
		}
		if err := s.dep.FA.AddMember(ctx, member); err != nil {
			return "", nil, err
		}
		inherited = append(inherited, fa.FaCode)
		shared = append(shared, fa)
	}

	// Second pass: add-then-remove keeps the FA continuously staffed even if a
	// later AddMember fails (a failure returns before touching the old row), and
	// re-running the change is idempotent (already a member + old already gone).
	released := make([]string, 0, len(shared))
	for _, fa := range shared {
		if _, err := s.dep.FA.GetMember(ctx, fa.ID, old.ID); err != nil {
			continue // old row already released on an earlier attempt
		}
		count, err := s.dep.FA.CountMembers(ctx, fa.ID)
		if err != nil {
			return "", nil, err
		}
		floor := int64(fa.MinRequired)
		if floor < mechops.FaMemberMin {
			floor = mechops.FaMemberMin
		}
		if count-1 < floor {
			// Respect the same floor RemoveFAMember enforces: swapping a device
			// must not leave the asset below min_required / one member.
			skipped = append(skipped, fmt.Sprintf("%s(old member kept: removing it would leave %d below the minimum %d)",
				fa.FaCode, count-1, floor))
			continue
		}
		if err := s.dep.FA.DeleteMember(ctx, fa.ID, old.ID); err != nil {
			return "", nil, err
		}
		released = append(released, fa.FaCode)
	}

	parts := make([]string, 0, 2)
	if len(inherited) > 0 {
		parts = append(parts, "inherited memberships: "+strings.Join(inherited, ", "))
	}
	if len(released) > 0 {
		parts = append(parts, "released old memberships: "+strings.Join(released, ", "))
	}
	return strings.Join(parts, "; "), skipped, nil
}

// joinReason folds the operator's reason, the inheritance summary and any
// skipped FA into the single reason column the table carries.
func joinReason(reason, inherited string, skipped []string) string {
	parts := make([]string, 0, 3)
	if strings.TrimSpace(reason) != "" {
		parts = append(parts, strings.TrimSpace(reason))
	}
	if inherited != "" {
		parts = append(parts, inherited)
	}
	if len(skipped) > 0 {
		parts = append(parts, "skipped: "+strings.Join(skipped, ", "))
	}
	out := strings.Join(parts, " | ")
	// reason is VARCHAR(512) in the schema; truncate rather than let MySQL
	// reject the whole change event for a long text.
	if len(out) > 500 {
		out = out[:500]
	}
	return out
}

// evaluateChange runs the three FR-102 checks and returns the verdict plus its
// evidence document.
//
//	reachability   — the new asset's last status snapshot says reachable
//	point_table    — props_json.point_table diff between old and new
//	smoke          — the snapshot's health dimension is healthy
//
// A missing snapshot is "unknown", not "failed": a device installed ten
// seconds ago has no snapshot yet, and calling that a failure would make every
// legitimate replacement look broken.
func (s *Service) evaluateChange(ctx context.Context, old, next *mechops.Resource) (string, string) {
	evidence := map[string]any{
		"evaluated_at": time.Now().Format(time.RFC3339),
		"old_resource": nil,
		"new_resource": nil,
	}
	if old != nil {
		evidence["old_resource"] = map[string]any{
			"id": old.ID, "resource_code": old.ResourceCode, "status": old.Status,
		}
	}
	if next == nil {
		evidence["reachability"] = "not_applicable"
		evidence["point_table"] = "not_applicable"
		evidence["smoke"] = "not_applicable"
		return mechops.AssetVerifyPassed, marshalJSON(evidence)
	}
	evidence["new_resource"] = map[string]any{
		"id": next.ID, "resource_code": next.ResourceCode, "status": next.Status,
	}
	verdict := mechops.AssetVerifyPending
	reachability := "unknown"
	health := "unknown"
	if s.dep.Status != nil {
		if sc, err := s.dep.Status.GetCurrent(ctx, next.ID); err == nil && sc != nil {
			reachability = sc.Reachability
			health = sc.Health
		}
	}
	evidence["reachability"] = reachability
	evidence["health"] = health
	diff := pointTableDiff(old, next)
	evidence["point_table"] = diff

	failed := reachability == mechops.ReachabilityUnreachable || health == mechops.HealthUnhealthy
	switch {
	case failed:
		verdict = mechops.AssetVerifyFailed
	case reachability == mechops.ReachabilityReachable && health == mechops.HealthHealthy && len(diff["added"]) == 0 && len(diff["removed"]) == 0:
		verdict = mechops.AssetVerifyPassed
	default:
		verdict = mechops.AssetVerifyPending
	}
	evidence["verdict"] = verdict
	return verdict, marshalJSON(evidence)
}

// reverifyChange re-evaluates one pending change in place; it reports whether
// anything changed and therefore needs persisting.
func (s *Service) reverifyChange(ctx context.Context, row *mechops.AssetChange) bool {
	var oldRes, newRes *mechops.Resource
	if row.OldResourceID != nil {
		if r, err := s.dep.Resources.GetResource(ctx, *row.OldResourceID); err == nil {
			oldRes = r
		}
	}
	if row.NewResourceID != nil {
		r, err := s.dep.Resources.GetResource(ctx, *row.NewResourceID)
		if err != nil {
			return false
		}
		newRes = r
	}
	if newRes == nil && oldRes == nil {
		return false
	}
	state, evidence := s.evaluateChange(ctx, oldRes, newRes)
	if state == row.VerificationState && evidence == row.VerificationJSON {
		return false
	}
	row.VerificationState = state
	row.VerificationJSON = evidence
	return true
}

// pointTableDiff compares the point-table snapshot carried in props_json of
// the two assets. Instance point tables live in resources.props_json.point_table
// (排期文档 Q-03: no point_tables table), so the diff is a set comparison over
// the keys the operator actually maintains.
func pointTableDiff(old, next *mechops.Resource) map[string][]string {
	oldKeys := pointTableKeys(old)
	newKeys := pointTableKeys(next)
	out := map[string][]string{"added": {}, "removed": {}}
	for k := range newKeys {
		if !oldKeys[k] {
			out["added"] = append(out["added"], k)
		}
	}
	for k := range oldKeys {
		if !newKeys[k] {
			out["removed"] = append(out["removed"], k)
		}
	}
	return out
}

func pointTableKeys(res *mechops.Resource) map[string]bool {
	out := map[string]bool{}
	if res == nil || strings.TrimSpace(res.PropsJSON) == "" {
		return out
	}
	props := map[string]any{}
	if err := json.Unmarshal([]byte(res.PropsJSON), &props); err != nil {
		return out
	}
	table, ok := props["point_table"]
	if !ok {
		return out
	}
	appendKeys := func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k := range t {
				out[k] = true
			}
		case []any:
			for _, item := range t {
				if m, ok := item.(map[string]any); ok {
					if name, ok := m["name"].(string); ok && name != "" {
						out[name] = true
						continue
					}
					if code, ok := m["code"].(string); ok && code != "" {
						out[code] = true
					}
				}
			}
		}
	}
	appendKeys(table)
	return out
}
