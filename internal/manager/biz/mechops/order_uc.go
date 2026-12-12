package mechops

import (
	"context"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ListOrders returns the work-order page.
func (s *Service) ListOrders(ctx context.Context, sc Scope, p Page, status, levelCode, sectionCode string) ([]*mechops.WorkOrder, int64, error) {
	p.Normalize()
	if status != "" && !mechops.IsValidOrderStatus(status) {
		return nil, 0, invalid("invalid status")
	}
	if levelCode != "" && !mechops.IsValidLevelCode(levelCode) {
		return nil, 0, invalid("invalid level_code")
	}
	// F 只看到自己的单：谓词在这里生成（AssigneeID），下推到 SQL（field_scope.go）。
	return s.dep.Orders.ListOrders(ctx, OrderListQuery(sc, p, status, levelCode, sectionCode))
}

// OrderDetail bundles the order with its event chain.
type OrderDetail struct {
	Order  *mechops.WorkOrder        `json:"order"`
	Events []*mechops.WorkOrderEvent `json:"events"`
}

// GetOrder loads one order with a domain check.
func (s *Service) GetOrder(ctx context.Context, sc Scope, id uint64) (*OrderDetail, error) {
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, err
	}
	events, err := s.dep.Orders.ListOrderEvents(ctx, id)
	if err != nil {
		return nil, err
	}
	return &OrderDetail{Order: o, Events: events}, nil
}

// CreateOrder creates a work order by hand. It MUST reference an incident
// (S-13: 本期不自动建单，也不允许无告警的孤儿工单), and the incident's
// resource supplies the domain / section / impact scope.
func (s *Service) CreateOrder(ctx context.Context, sc Scope, in *mechops.WorkOrder) (*mechops.WorkOrder, error) {
	if in.IncidentID == nil || *in.IncidentID == 0 {
		return nil, invalid("incident_id is required: work orders are always created from an alert")
	}
	inc, err := s.alertWithDomain(ctx, sc, *in.IncidentID)
	if err != nil {
		return nil, err
	}
	resourceID := incidentResourceID(inc)
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if in.PrimaryResourceID == 0 {
		in.PrimaryResourceID = res.ID
	}
	if in.Title == "" {
		in.Title = inc.Title
	}
	if in.LevelCode == "" {
		in.LevelCode = currentLevel(inc)
	}
	if !mechops.IsValidLevelCode(in.LevelCode) {
		return nil, invalid("invalid level_code")
	}
	in.Dom = res.Dom
	in.SectionCode = res.SectionCode
	in.SiteCode = res.SiteCode
	if in.ResourceIDsJSON == "" || in.ResourceIDsJSON == "[]" {
		in.ResourceIDsJSON = marshalJSON([]uint64{in.PrimaryResourceID})
	}
	in.Status = mechops.OrderPending
	in.OrderNo = "MO" + time.Now().Format("20060102150405")
	in.ImpactScopeJSON = jsonOrEmpty(in.ImpactScopeJSON)
	in.AttachmentsJSON = jsonOrEmptyArray(in.AttachmentsJSON)
	in.PropsJSON = jsonOrEmpty(in.PropsJSON)
	in.ReviewJSON = "{}"
	in.ID = 0
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventCreated, ToStatus: mechops.OrderPending,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(map[string]any{"incident_id": *in.IncidentID}),
		Note:        "工作单创建",
	}
	if err := s.dep.Orders.CreateOrder(ctx, in, ev); err != nil {
		return nil, err
	}
	return in, nil
}

// orderTransitions is the closed edge set of HLD 7.4.
var orderTransitions = map[string]map[string]string{
	mechops.OrderPending:    {mechops.OrderAssigned: mechops.WOEventAssigned, mechops.OrderCancelled: mechops.WOEventCancelled},
	mechops.OrderAssigned:   {mechops.OrderProcessing: mechops.WOEventAcknowledged, mechops.OrderCancelled: mechops.WOEventCancelled},
	mechops.OrderProcessing: {mechops.OrderResolved: mechops.WOEventResolved, mechops.OrderEscalated: mechops.WOEventEscalated},
	mechops.OrderEscalated:  {mechops.OrderProcessing: mechops.WOEventAcknowledged, mechops.OrderResolved: mechops.WOEventResolved},
	mechops.OrderResolved:   {mechops.OrderClosed: mechops.WOEventClosed, mechops.OrderProcessing: mechops.WOEventReopened},
}

// TransitionOrder applies one state edge and appends its event atomically.
// P1/P2 orders cannot leave resolved without a review (409).
func (s *Service) TransitionOrder(ctx context.Context, sc Scope, id uint64, toStatus, note string) (*OrderDetail, error) {
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, err
	}
	if !mechops.IsValidOrderStatus(toStatus) {
		return nil, invalid("invalid to_status")
	}
	edges, ok := orderTransitions[o.Status]
	if !ok {
		return nil, conflict("order %s is terminal", o.Status)
	}
	eventType, ok := edges[toStatus]
	if !ok {
		return nil, conflict("illegal transition %s -> %s", o.Status, toStatus)
	}
	// T-21 关单三问门禁。放在 P1/P2 复盘门禁**之前**：标注是**全量**条件
	// （P3 也要），复盘是**分级**条件（仅 P1/P2）。先报全量再报分级，P1/P2 的
	// 用户不会"先补复盘、提交、再发现还要标注"来回两趟。
	//
	// 只在 resolved→closed 这条边上（toStatus == closed 时，edges 已保证
	// from 状态是 resolved）：工单关闭是全仓唯一一条关单路径，也是 PRD 5.4
	// 「工单关闭时强制回答三问」的字面落点。
	//
	// **不加在 incident 侧**：evaluator.go 与 sample_uc.go 都会调
	// ResolveByDedupeKey 做系统自动恢复，没有用户在场也没有 UI 可以填三问，
	// 加在那里会让"采集恢复后告警永远关不掉"。
	//
	// cancelled 不设门禁：取消的常见原因就是误报本身（告警是假的、单子作废），
	// 而取消是先于排查的动作 —— 此时逼出来的只会是 unknown。
	if toStatus == mechops.OrderClosed {
		if err := s.requireAlertLabel(ctx, o); err != nil {
			return nil, err
		}
	}
	if toStatus == mechops.OrderClosed && (o.LevelCode == mechops.LevelP1 || o.LevelCode == mechops.LevelP2) {
		if o.ReviewJSON == "" || o.ReviewJSON == "{}" {
			return nil, conflict("P1/P2 orders require a review before closing")
		}
	}
	from := o.Status
	now := time.Now()
	o.Status = toStatus
	switch toStatus {
	case mechops.OrderAssigned:
		o.AssigneeID = &sc.UserID
	case mechops.OrderProcessing:
		if o.AcknowledgedAt == nil {
			o.AcknowledgedAt = &now
		}
	case mechops.OrderResolved:
		o.ResolvedAt = &now
		if o.FaultStartedAt != nil {
			mins := int(now.Sub(*o.FaultStartedAt).Minutes())
			o.DowntimeMinutes = &mins
		}
	case mechops.OrderClosed:
		o.ClosedAt = &now
	}
	ev := &mechops.WorkOrderEvent{
		EventType: eventType, FromStatus: from, ToStatus: toStatus,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(map[string]string{"note": note}), Note: note,
	}
	if err := s.dep.Orders.UpdateOrder(ctx, o, ev); err != nil {
		return nil, err
	}
	return s.GetOrder(ctx, sc, id)
}

// ReviewInput is the POST /orders/{id}/review payload (FR-504).
type ReviewInput struct {
	RootCauseClass string   `json:"root_cause_class"`
	Timeline       []string `json:"timeline"`
	Improvements   []string `json:"improvements"`
	SLAMet         bool     `json:"sla_met"`
}

// SubmitReview stores the post-incident review. Closing still requires a
// separate transition so the guard is exercised on the resolved→closed edge.
func (s *Service) SubmitReview(ctx context.Context, sc Scope, id uint64, in ReviewInput) (*mechops.WorkOrder, error) {
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, err
	}
	if o.Status != mechops.OrderResolved && o.Status != mechops.OrderProcessing {
		return nil, conflict("review can only be submitted on processing or resolved orders")
	}
	mttr := 0.0
	if o.FaultStartedAt != nil {
		end := time.Now()
		if o.ResolvedAt != nil {
			end = *o.ResolvedAt
		}
		mttr = end.Sub(*o.FaultStartedAt).Minutes()
	}
	o.ReviewJSON = marshalJSON(map[string]any{
		"root_cause_class": in.RootCauseClass,
		"timeline":         in.Timeline,
		"improvements":     in.Improvements,
		"sla_met":          in.SLAMet,
		"mttr_minutes":     mttr,
		"reviewed_by":      sc.UserID,
		"reviewed_at":      time.Now().Format(time.RFC3339),
	})
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventNote, FromStatus: o.Status, ToStatus: o.Status,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: o.ReviewJSON, Note: "复盘提交",
	}
	if err := s.dep.Orders.UpdateOrder(ctx, o, ev); err != nil {
		return nil, err
	}
	return o, nil
}

// ListSkills returns the registered EP-6 action skills.
func (s *Service) ListSkills(ctx context.Context) ([]SkillInfo, error) {
	if s.dep.Skills == nil {
		return []SkillInfo{}, nil
	}
	return s.dep.Skills.List(ctx)
}

// RunOrderAction executes one EP-6 skill action and records it as an event.
// Failed actions keep the scene: no automatic retry chain (FR-503).
func (s *Service) RunOrderAction(ctx context.Context, sc Scope, id uint64, skillKey string, params map[string]any) (map[string]any, error) {
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, err
	}
	if s.dep.Skills == nil {
		return nil, fmtErrNotImplemented()
	}
	result, err := s.dep.Skills.Run(ctx, skillKey, params, sc.UserID)
	// #59: the action event must be auditable on its own — what the operator
	// expected, what actually happened, and how to undo it. expectation /
	// rollback come from the action spec (params), result from the skill.
	// #59: a failed action must be readable as "failed" from result alone —
	// the error text goes in `error`, but `result` is the outcome field an
	// operator/报表 reads first.
	var resultField any = result
	if err != nil {
		resultField = "failed"
	}
	payload := marshalJSON(map[string]any{
		"skill_key":   skillKey,
		"params":      params,
		"expectation": actionParam(params, "expectation"),
		"result":      resultField,
		"rollback":    actionParam(params, "rollback"),
		"error":       errString(err),
	})
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventAction, FromStatus: o.Status, ToStatus: o.Status,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceSkill,
		PayloadJSON: payload, Note: skillKey,
	}
	if e := s.dep.Orders.UpdateOrder(ctx, o, ev); e != nil {
		s.log.Warn("mechops: action event not persisted", "order", id, "err", e)
	}
	if err != nil {
		return map[string]any{"error": err.Error()}, err
	}
	return result, nil
}
