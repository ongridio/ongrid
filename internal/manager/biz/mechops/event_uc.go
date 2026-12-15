package mechops

// FR-205「事件优先通道」— Manager 侧用例。
//
// ## 什么是"事件优先"
//
// 常规路径是 sample 驱动：Edge 每 N 秒采一轮 → IngestSamples → ApplySample →
// EvaluateState。那里有两条**故意**的迟滞：
//
//	① 去抖（Debounce）约束"回到 online"的边：状态刚变过就再变回来，先判
//	   degraded/debounce_wait，等下一个窗口；
//	② offline 需要 consecutive_failures ≥ N **且** 距上次成功 ≥ OfflineTimeout。
//
// 这两条对"慢慢劣化"是对的（避免抖动刷告警），但对"链路刚刚断了"是错的：
// 器件在 syslog / SNMP trap 里**已经告诉你了**，还要再等两分钟就只是慢。
//
// 所以事件通道直接写状态快照，**不走 EvaluateState**：去抖与阈值都不参与，
// 事件说什么状态就是什么状态。三条硬约束：
//
//	1. offline 事件不推进 observed_at / last_seen_at —— 那两个字段的语义是
//	   "最后一次成功采样"，一条断链通知不是一次成功采样。把它推进去，后续的
//	   offline 判定和"设备多久没数据"都会失真。
//	2. online 事件把 observed_at / last_seen_at 置为事件时间 —— 器件说自己活了
//	   就是一次可见性证据；不推进的话资源会在 stale 扫描里被打回 unknown。
//	3. 同一状态重复事件不再追加状态流水（幂等）—— 一台设备掉线时 trap 会重发，
//	   流水是"变迁"历史而不是通知日志，重复追加会把可用性统计刷坏。
//
// 状态变化的写入沿用 ApplySample 的 persistState（状态流水 + generation CAS
// 快照 + 资源台账快照 + 降级告警同步），不另开第二条写路径。

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// EventItem is one event-priority notification as the domain sees it. The
// tunnel wire type (tunnel.MechopsEventItem) is mapped onto this by the
// cmd/ongrid adapter so biz keeps its own vocabulary (same shape as
// SampleEvent for the sample tap).
type EventItem struct {
	ResourceID uint64
	Source     string
	State      string
	Reason     string
	Ts         time.Time
}

// IngestMechopsEvents applies a batch of Edge-reported events and returns how
// many were consumed.
//
// A single bad event never fails the batch: an event that cannot be applied
// (unknown resource, resource not bound to that edge, unknown state) is logged
// and skipped, and the count says how many did land. The Edge treats the channel
// as fire-and-forget, so "accepted" is a diagnostic, not a retry contract.
func (s *Service) IngestMechopsEvents(ctx context.Context, edgeID uint64, events []EventItem) (int, error) {
	if s == nil {
		return 0, fmt.Errorf("%w: mechops.service_not_wired", errs.ErrNotWiredYet)
	}
	if edgeID == 0 || len(events) == 0 {
		return 0, nil
	}
	accepted := 0
	for _, ev := range events {
		if err := s.ApplyEvent(ctx, ev.ResourceID, edgeID, ev.Source, ev.State, ev.Reason, ev.Ts); err != nil {
			s.log.Warn("mechops: event rejected",
				"edge", edgeID, "resource", ev.ResourceID, "state", ev.State,
				"reason", ev.Reason, "err", err)
			continue
		}
		accepted++
	}
	return accepted, nil
}

// ApplyEvent applies one event-priority link-state transition.
//
// It bypasses both sample gates on purpose (see the file header): no debounce
// on the return to online, no consecutive-failure / offline-timeout threshold
// on the way down. The transition itself still goes through persistState, so it
// keeps the generation CAS, appends a status history row only when the state
// actually changed, and updates the resource snapshot.
//
// Returns an error when the event is refused (unknown state, resource unknown
// or not bound to this edge, store failure). A "nothing to do" case (state
// already equal to the event state) returns nil — it is consumed, just not
// written.
func (s *Service) ApplyEvent(ctx context.Context, resourceID, edgeID uint64, source, state, reason string, ts time.Time) error {
	if s.dep.Status == nil || s.dep.Resources == nil {
		// persistState 会写 state 快照 + 资源台账快照；两者缺一都说明这条通道没
		// 装配好（而不是"这次事件没落地"），所以报 not-wired 而不是静默成功。
		return fmt.Errorf("%w: mechops.event_channel_not_wired", errs.ErrNotWiredYet)
	}
	if resourceID == 0 {
		return fmt.Errorf("%w: mechops.event_invalid: resource_id is required", errs.ErrInvalid)
	}
	target, ok := eventTargetStatus(state)
	if !ok {
		return fmt.Errorf("%w: mechops.event_invalid: unknown state %q", errs.ErrInvalid, state)
	}
	if err := s.verifyEventEdge(ctx, resourceID, edgeID); err != nil {
		return err
	}
	now := time.Now()
	evAt := eventTime(ts, now)
	if reason == "" {
		reason = eventDefaultReason(target)
	}

	prev, err := s.dep.Status.GetCurrent(ctx, resourceID)
	if err != nil {
		prev = nil
	}
	if prev != nil && prev.Status == mechops.StatusMaintenance {
		// 维护窗口抑制告警也抑制事件改状态（与 ApplySample / ApplyFailure 同一
		// 口径）：事件被消费，但状态保持 maintenance。
		return nil
	}

	changed := prev == nil || prev.Status != target
	res := StateResult{
		Status:      target,
		ReasonCode:  reason,
		EventSource: source,
		Changed:     changed,
		PrevStatus:  statusOf(prev),
	}
	switch target {
	case mechops.StatusOffline:
		res.Reachability = mechops.ReachabilityUnreachable
		res.Health = mechops.HealthUnhealthy
		res.Availability = mechops.AvailabilityUnavailable
		// 事件不是一次采集轮次：consecutive_failures 保持原值（不 +1，那条计数
		// 的语义是"连续采集失败次数"，由 ApplyFailure 维护）。LastSeenAt 保持
		// nil → observed_at / last_seen_at 都不被这条事件推进。
		if prev != nil {
			res.Failures = prev.ConsecutiveFailures
		}
	case mechops.StatusOnline:
		res.Reachability = mechops.ReachabilityReachable
		res.Health = mechops.HealthHealthy
		res.Availability = mechops.AvailabilityAvailable
		res.Failures = 0
		// 事件自己带来的时间戳就是一次"看得见"的证据。
		seen := evAt
		res.LastSeenAt = &seen
		res.ObservedAt = &seen
	}

	if !changed {
		// 幂等（约束 3）：同一状态的重复事件不再追加流水。
		//   · offline 重复事件：什么都不写（没有新信息）。
		//   · online 重复事件：只把"最后可见时间"往前推（约束 2），不写流水。
		if target != mechops.StatusOnline {
			return nil
		}
		if prev != nil && !evAt.After(prev.ObservedAt) {
			return nil
		}
	}
	return s.persistState(ctx, resourceID, prev, res, now)
}

// verifyEventEdge confirms the resource is bound to the edge that reported the
// event.
//
// An event carries a resource_id chosen by the Edge, so without this check any
// edge could flip any resource's status. The binding is the collect-target
// relation (mechops_collect_targets.edge_id), which is exactly the relation
// that makes an edge the device's observer.
//
// Fail-closed: if the relation cannot be read (port not wired / query failed)
// the event is refused rather than trusted — a dropped link-state event only
// costs latency, the sample path still converges, whereas a forged one writes a
// wrong status into history.
func (s *Service) verifyEventEdge(ctx context.Context, resourceID, edgeID uint64) error {
	if edgeID == 0 {
		return fmt.Errorf("%w: mechops.event_rejected: edge_id is required", errs.ErrInvalid)
	}
	if s.dep.Collect == nil {
		return fmt.Errorf("%w: mechops.event_rejected: collect targets not wired", errs.ErrNotWiredYet)
	}
	if s.dep.Resources != nil {
		if _, err := s.dep.Resources.GetResource(ctx, resourceID); err != nil {
			return fmt.Errorf("%w: mechops.event_rejected: resource %d not found", errs.ErrNotFound, resourceID)
		}
	}
	targets, err := s.dep.Collect.TargetsByResource(ctx, resourceID)
	if err != nil {
		return fmt.Errorf("%w: mechops.event_rejected: list targets of resource %d: %v", errs.ErrNotWiredYet, resourceID, err)
	}
	for _, t := range targets {
		if t != nil && t.EdgeID == edgeID {
			return nil
		}
	}
	return fmt.Errorf("%w: mechops.event_rejected: resource %d is not bound to edge %d", errs.ErrForbidden, resourceID, edgeID)
}

// eventTargetStatus maps the wire state onto a mechops status value.
func eventTargetStatus(state string) (string, bool) {
	switch state {
	case mechops.StatusOffline:
		return mechops.StatusOffline, true
	case mechops.StatusOnline:
		return mechops.StatusOnline, true
	}
	return "", false
}

// eventDefaultReason is the reason code used when the Edge sent none. It stays
// inside the event_* namespace so a missing reason is still recognisable as an
// event-driven transition.
func eventDefaultReason(target string) string {
	if target == mechops.StatusOffline {
		return "event_offline"
	}
	return "event_online"
}

// eventTime clamps the event timestamp: zero (missing) and future timestamps
// both fall back to the manager's now. A future stamp comes from an Edge clock
// that is ahead, and letting it through would write a last_seen_at that lies
// about the future and never age out of the stale scan.
func eventTime(ts, now time.Time) time.Time {
	if ts.IsZero() || ts.After(now) {
		return now
	}
	return ts
}

// statusOf returns the previous status, or "" when there is no snapshot yet
// (which is what the history row's from_status must be for a first insert).
func statusOf(prev *mechops.StatusCurrent) string {
	if prev == nil {
		return ""
	}
	return prev.Status
}
