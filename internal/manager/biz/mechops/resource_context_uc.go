package mechops

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// Resource 360° context (R-03) & lifecycle impact / side effects (R-05)
//
// The ledger drawer used to show the asset row and nothing else, while the H5
// device card already carried FA / recent orders / next actions / knowledge.
// These use cases give the PC drawer the same operational picture and let the
// lifecycle panel show what a retire/replace is about to touch before it runs.
// ---------------------------------------------------------------------------

// ContextFA is one functional-asset membership shown in the resource context.
type ContextFA struct {
	ID              uint64  `json:"id"`
	FaCode          string  `json:"fa_code"`
	FaType          string  `json:"fa_type"`
	State           string  `json:"state"`
	MemberRole      string  `json:"member_role,omitempty"`
	RedundancyGroup string  `json:"redundancy_group,omitempty"`
	Weight          float64 `json:"weight,omitempty"`
}

// ContextAlert is one open alert brief on the resource.
type ContextAlert struct {
	ID          uint64    `json:"id"`
	Title       string    `json:"title"`
	LevelCode   string    `json:"level_code"`
	Severity    string    `json:"severity"`
	Status      string    `json:"status"`
	LastFiredAt time.Time `json:"last_fired_at"`
}

// ContextOrder is one recent work-order brief on the resource.
type ContextOrder struct {
	ID        uint64    `json:"id"`
	OrderNo   string    `json:"order_no"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	LevelCode string    `json:"level_code"`
	CreatedAt time.Time `json:"created_at"`
}

// ResourceContext is GET /resources/{id}/context.
type ResourceContext struct {
	Resource   *mechops.Resource    `json:"resource"`
	FA         []ContextFA          `json:"fa"`
	OpenAlerts int                  `json:"open_alerts"`
	Alerts     []ContextAlert       `json:"alerts"`
	OpenOrders int                  `json:"open_orders"`
	Orders     []ContextOrder       `json:"orders"`
	Collect    *ResourceCollectInfo `json:"collect,omitempty"`
}

// GetResourceContext assembles the cross-module context of one asset. Any
// missing repository or query failure degrades that section to empty instead
// of failing the drawer — the ledger row itself is the primary payload.
func (s *Service) GetResourceContext(ctx context.Context, sc Scope, id uint64) (*ResourceContext, error) {
	detail, err := s.GetResource(ctx, sc, id)
	if err != nil {
		return nil, err
	}
	out := &ResourceContext{
		Resource: detail.Resource,
		FA:       []ContextFA{},
		Alerts:   []ContextAlert{},
		Orders:   []ContextOrder{},
		Collect:  detail.Collect,
	}
	if s.dep.FA != nil {
		if faIDs, err := s.dep.FA.FAsOfResource(ctx, id); err == nil {
			for _, faID := range faIDs {
				fa, err := s.dep.FA.GetFA(ctx, faID)
				if err != nil || fa == nil {
					continue
				}
				item := ContextFA{ID: fa.ID, FaCode: fa.FaCode, FaType: fa.FaType, State: fa.State}
				if m, err := s.dep.FA.GetMember(ctx, faID, id); err == nil && m != nil {
					item.MemberRole = m.MemberRole
					item.RedundancyGroup = m.RedundancyGroup
					item.Weight = m.Weight
				}
				out.FA = append(out.FA, item)
			}
		}
	}
	if s.dep.Alerts != nil {
		if rows, total, err := s.ListAlerts(ctx, sc, IncidentQuery{
			Page: Page{Page: 1, PageSize: 5}, ResourceID: id, Status: "open",
		}); err == nil {
			out.OpenAlerts = int(total)
			for _, r := range rows {
				if r == nil {
					continue
				}
				out.Alerts = append(out.Alerts, ContextAlert{
					ID: r.ID, Title: r.Title, LevelCode: r.LevelCode,
					Severity: r.Severity, Status: r.Status, LastFiredAt: r.LastFiredAt,
				})
			}
		}
	}
	if s.dep.Orders != nil {
		if rows, _, err := s.dep.Orders.ListOrders(ctx, OrderListQuery(sc,
			Page{Page: 1, PageSize: 100}, OrderListFilter{ResourceID: id})); err == nil {
			for _, o := range rows {
				if o == nil {
					continue
				}
				if isOpenOrderStatus(o.Status) {
					out.OpenOrders++
				}
				if len(out.Orders) < 5 {
					out.Orders = append(out.Orders, ContextOrder{
						ID: o.ID, OrderNo: o.OrderNo, Title: o.Title,
						Status: o.Status, LevelCode: o.LevelCode, CreatedAt: o.CreatedAt,
					})
				}
			}
		}
	}
	return out, nil
}

// LifecycleFAImpact is one FA membership that a retire would touch.
type LifecycleFAImpact struct {
	ID          uint64 `json:"id"`
	FaCode      string `json:"fa_code"`
	State       string `json:"state"`
	MemberCount int64  `json:"member_count"`
	MinRequired int    `json:"min_required"`
	WillDetach  bool   `json:"will_detach"`
}

// LifecycleTargetImpact is one live collect target that a retire would stop.
type LifecycleTargetImpact struct {
	ID        uint64 `json:"id"`
	TargetKey string `json:"target_key"`
	EdgeID    uint64 `json:"edge_id"`
	State     string `json:"state"`
	Enabled   bool   `json:"enabled"`
}

// LifecycleImpact is GET /resources/{id}/lifecycle-impact.
type LifecycleImpact struct {
	FAs            []LifecycleFAImpact     `json:"fas"`
	CollectTargets []LifecycleTargetImpact `json:"collect_targets"`
	OpenOrders     int                     `json:"open_orders"`
	OpenAlerts     int                     `json:"open_alerts"`
}

// GetResourceLifecycleImpact previews what retiring this asset will touch, so
// the confirmation panel can show the consequences before the operator commits.
func (s *Service) GetResourceLifecycleImpact(ctx context.Context, sc Scope, id uint64) (*LifecycleImpact, error) {
	_, err := s.GetResource(ctx, sc, id)
	if err != nil {
		return nil, err
	}
	out := &LifecycleImpact{FAs: []LifecycleFAImpact{}, CollectTargets: []LifecycleTargetImpact{}}
	if s.dep.FA != nil {
		if faIDs, err := s.dep.FA.FAsOfResource(ctx, id); err == nil {
			for _, faID := range faIDs {
				fa, err := s.dep.FA.GetFA(ctx, faID)
				if err != nil || fa == nil {
					continue
				}
				count, _ := s.dep.FA.CountMembers(ctx, faID)
				floor := fa.MinRequired
				if floor < mechops.FaMemberMin {
					floor = mechops.FaMemberMin
				}
				out.FAs = append(out.FAs, LifecycleFAImpact{
					ID: fa.ID, FaCode: fa.FaCode, State: fa.State,
					MemberCount: count, MinRequired: floor,
					WillDetach: count-1 >= int64(floor),
				})
			}
		}
	}
	if s.dep.Collect != nil {
		if targets, err := s.dep.Collect.TargetsByResource(ctx, id); err == nil {
			for _, t := range targets {
				if t == nil || !t.Enabled {
					continue
				}
				out.CollectTargets = append(out.CollectTargets, LifecycleTargetImpact{
					ID: t.ID, TargetKey: t.TargetKey, EdgeID: t.EdgeID,
					State: t.State, Enabled: t.Enabled,
				})
			}
		}
	}
	if s.dep.Orders != nil {
		if rows, _, err := s.dep.Orders.ListOrders(ctx, OrderListQuery(sc,
			Page{Page: 1, PageSize: 100}, OrderListFilter{ResourceID: id})); err == nil {
			for _, o := range rows {
				if o != nil && isOpenOrderStatus(o.Status) {
					out.OpenOrders++
				}
			}
		}
	}
	if s.dep.Alerts != nil {
		if _, n, err := s.ListAlerts(ctx, sc, IncidentQuery{
			Page: Page{Page: 1, PageSize: 1}, ResourceID: id, Status: "open",
		}); err == nil {
			out.OpenAlerts = int(n)
		}
	}
	return out, nil
}

// releaseResourceBindings stops collect targets and (when the FA floor allows)
// detaches the resource from its functional assets. It is the shared side
// effect for lifecycle retire and hard delete (R-05).
//
// forceDetach=true is used by DELETE after the reference guard has already
// refused any asset that still has references.
func (s *Service) releaseResourceBindings(ctx context.Context, res *mechops.Resource, forceDetach bool) (detachedFAs []string, warnings []string, disabledTargets int) {
	if res == nil {
		return nil, nil, 0
	}
	if s.dep.Collect != nil {
		// Use the existing CollectRepo surface (TargetsByResource +
		// UpdateTargetEnabled) so lightweight test fakes keep working.
		if targets, err := s.dep.Collect.TargetsByResource(ctx, res.ID); err == nil {
			for _, t := range targets {
				if t == nil || !t.Enabled {
					continue
				}
				if err := s.dep.Collect.UpdateTargetEnabled(ctx, t.ID, false); err != nil {
					warnings = append(warnings, fmt.Sprintf("停用采集目标 #%d 失败：%v", t.ID, err))
					continue
				}
				disabledTargets++
			}
		}
	}
	if s.dep.FA != nil {
		faIDs, err := s.dep.FA.FAsOfResource(ctx, res.ID)
		if err != nil {
			return detachedFAs, warnings, disabledTargets
		}
		for _, faID := range faIDs {
			fa, err := s.dep.FA.GetFA(ctx, faID)
			if err != nil || fa == nil {
				continue
			}
			count, err := s.dep.FA.CountMembers(ctx, faID)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("读取功能体 %s 成员数失败", fa.FaCode))
				continue
			}
			floor := fa.MinRequired
			if floor < mechops.FaMemberMin {
				floor = mechops.FaMemberMin
			}
			if !forceDetach && count-1 < int64(floor) {
				warnings = append(warnings, fmt.Sprintf(
					"功能体 %s 至少保留 %d 台成员，未自动移出该设备（请先在功能体页调整成员或下限）",
					fa.FaCode, floor))
				continue
			}
			if err := s.dep.FA.DeleteMember(ctx, faID, res.ID); err != nil {
				warnings = append(warnings, fmt.Sprintf("移出功能体 %s 失败：%v", fa.FaCode, err))
				continue
			}
			detachedFAs = append(detachedFAs, fa.FaCode)
		}
	}
	return detachedFAs, warnings, disabledTargets
}

// migrateCollectTargetsOnReplace moves the old asset's enabled collect targets
// onto the replacement (same profile/edge/spec) and stops the old ones (R-05).
func (s *Service) migrateCollectTargetsOnReplace(ctx context.Context, old, next *mechops.Resource) []string {
	if s.dep.Collect == nil || old == nil || next == nil {
		return nil
	}
	targets, err := s.dep.Collect.TargetsByResource(ctx, old.ID)
	if err != nil || len(targets) == 0 {
		return nil
	}
	var warnings []string
	var newTargetID, newEdgeID uint64
	for _, t := range targets {
		if t == nil || !t.Enabled {
			continue
		}
		endpoint := t.Endpoint
		if endpoint == "" || endpoint == old.IP {
			endpoint = next.IP
		}
		nt := &mechops.CollectTarget{
			ProfileID: t.ProfileID, ResourceID: &next.ID, EdgeID: t.EdgeID,
			TargetKey:        fmt.Sprintf("mechops-%d-%d", t.EdgeID, next.ID),
			Endpoint:         endpoint,
			SpecOverrideJSON: t.SpecOverrideJSON,
			Enabled:          true,
			State:            "stopped",
		}
		if err := s.dep.Collect.CreateTarget(ctx, nt); err != nil {
			warnings = append(warnings, fmt.Sprintf("迁移采集目标 #%d 失败：%v", t.ID, err))
			continue
		}
		if err := s.dep.Collect.UpdateTargetEnabled(ctx, t.ID, false); err != nil {
			warnings = append(warnings, fmt.Sprintf("停用旧采集目标失败：%v", err))
		}
		newTargetID = nt.ID
		newEdgeID = t.EdgeID
	}
	if newTargetID != 0 {
		next.EdgeID = &newEdgeID
		next.CollectTargetID = &newTargetID
		if err := s.dep.Resources.UpdateResource(ctx, next); err != nil {
			warnings = append(warnings, fmt.Sprintf("回写新设备采集归属失败：%v", err))
		}
	}
	return warnings
}

// migrateInspectionScopesOnReplace rewrites pinned resource_ids in inspection
// plan scopes from the old asset to the replacement (R-05).
func (s *Service) migrateInspectionScopesOnReplace(ctx context.Context, oldID, newID uint64) []string {
	if s.dep.Inspections == nil || oldID == 0 || newID == 0 {
		return nil
	}
	plans, err := s.dep.Inspections.ListPlans(ctx, InspectionPlanQuery{})
	if err != nil {
		return nil
	}
	var warnings []string
	for _, p := range plans {
		if p == nil {
			continue
		}
		scope, err := ParseInspectionScope(p.ScopeJSON)
		if err != nil {
			continue
		}
		changed := false
		for i, rid := range scope.ResourceIDs {
			if rid == oldID {
				scope.ResourceIDs[i] = newID
				changed = true
			}
		}
		if !changed {
			continue
		}
		normalized := scope.normalize()
		p.ScopeJSON = marshalJSON(normalized)
		if err := s.dep.Inspections.UpdatePlan(ctx, p); err != nil {
			warnings = append(warnings, fmt.Sprintf("更新巡检计划 %s 范围失败：%v", p.PlanCode, err))
		}
	}
	return warnings
}
