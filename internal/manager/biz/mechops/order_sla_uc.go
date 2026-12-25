package mechops

// ---------------------------------------------------------------------------
// T-30 工单 SLA 派生与超时自动升级（FR-406）
//
// 两件事：
//
//  1. **建单时冻结 SLA**（stampSLAOnCreate）：时限读数据库行
//     `mechops_alert_levels.default_sla_minutes`，起点读
//     `fault_started_at` + `props.fault_started_source`（T-29 的裁定）。
//     四条建单路径（告警 / 症状 / 现场报修 / 台账整改）**都调同一个函数**，
//     哪怕其中两条必然是 no-op —— 否则下一个人无法从代码里回答"这张单为什么
//     没有 sla_minutes"。
//
//  2. **超时扫描**（RunOrderSLALoop / ScanOrderSLA）：把"已承诺时限、未升级、
//     仍在途、确已超时"的单升级成 escalated。幂等靠 `sla_escalated_at`
//     write-once（含"被人从 escalated 推回 processing 后不再升级"）。
//
// 三条最容易写错的边界，逐条写在这里：
//
//   - **时限不硬编码**：P1=15 / P2=30 / P3=120 / P4=480 只是 `seed_catalog.go`
//     里的种子值，权威来源是**数据库行**。业务改 SLA 只需 UPDATE，不必发版。
//     写一个 Go 常量就是第二真相源。
//   - **不自动降级**：自动降级会擦掉"曾经超时"这个事实，而 SLA 违规要进 T-49
//     的五维绩效。既有 `escalated→processing` / `escalated→resolved` 两条出边
//     已经够用。
//   - **在途状态闭集两处一致**：SQL（store.ListOrdersForSLAScan）与 Go
//     （escalateOverdueOrder 的二次判定）都用 `orderSLAInFlightStatuses`。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// orderSLAScanLimit 是单批升级上限（按 sla_due_at 升序，最老的先处理）。
	//
	// 200 是"一拍之内做完"的约束而不是性能数字：升级要写工单行 + 事件，积压
	// 几千张单的部署第一拍不该把数据库按住；剩下的下一拍继续（60s/拍）。
	orderSLAScanLimit = 200

	// orderSLAActorName 是自动升级事件的 actor_name。
	//
	// actor_id 留 NULL（不是 0：0 不是合法用户 id）。这样详情页与审计能一眼
	// 分出"这不是谁按的按钮"。
	orderSLAActorName = "system"
)

// OrderSLAScanResult 是一轮 SLA 扫描的结果。
//
// 三个计数分开给：`Scanned`（扫到多少）、`Escalated`（真的升级了多少）、
// `Skipped`（扫到但被内存里的二次判定挡下）、`Failed`（单条失败）。
// 只报"升级了 N 条"会让"扫描根本没跑"和"扫到了但都被挡住"看起来完全一样。
type OrderSLAScanResult struct {
	Scanned   int
	Escalated int
	Skipped   int
	Failed    int
}

// RunOrderSLALoop 是 T-30 的超时升级 worker。
//
// 必须挂在 cmd/ongrid 的 **advisory-lock 组**里（与 RunStatusLoop /
// RunFAStateLoop 并列）：升级会写工单行 + 追加事件，多实例同时跑会对同一张单
// 写两条 escalated 事件。`sla_escalated_at` 的 write-once 能挡住重复的**时间
// 戳**，但挡不住重复的事件行 —— 单实例约束在代码里看不出来，只能靠挂载位置。
func (s *Service) RunOrderSLALoop(ctx context.Context) error {
	if s.dep.Orders == nil {
		// 端口没接上时报 not-wired，而不是挂一个空转的循环：后者会让
		// "从来没有单被升级过"看起来像"没有单超时"。
		return fmt.Errorf("%w: mechops.order_sla_not_wired", errs.ErrNotWiredYet)
	}
	tick := time.NewTicker(s.orderSLATick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			res, err := s.ScanOrderSLA(ctx)
			if err != nil {
				s.log.Warn("mechops: order sla scan failed", "err", err)
				continue
			}
			if res.Scanned > 0 {
				s.log.Info("mechops: order sla scan done",
					"scanned", res.Scanned, "escalated", res.Escalated,
					"skipped", res.Skipped, "failed", res.Failed)
			}
		}
	}
}

// ScanOrderSLA 跑一轮扫描（导出以便测试直接驱动，不必等 ticker）。
//
// 失败语义与 RunCleanupLoop 同风格：**单条失败只 log + 计数，不中断整批**；
// 查询本身失败才把错误抛给调用方（此时本轮跳过，下一拍重试）。
func (s *Service) ScanOrderSLA(ctx context.Context) (OrderSLAScanResult, error) {
	var res OrderSLAScanResult
	if s.dep.Orders == nil {
		return res, fmt.Errorf("%w: mechops.order_sla_not_wired", errs.ErrNotWiredYet)
	}
	now := time.Now()
	rows, err := s.dep.Orders.ListOrdersForSLAScan(ctx, now, orderSLAScanLimit)
	if err != nil {
		return res, err
	}
	res.Scanned = len(rows)
	for _, row := range rows {
		if row == nil {
			continue
		}
		escalated, err := s.escalateOverdueOrder(ctx, row.ID, now)
		switch {
		case err != nil:
			s.log.Warn("mechops: order sla escalate failed", "order", row.ID, "err", err)
			res.Failed++
		case escalated:
			res.Escalated++
		default:
			res.Skipped++
		}
	}
	return res, nil
}

// escalateOverdueOrder 升级一张单，返回"是否真的升级了"。
//
// 三道闸在**内存里再判一次**（SQL 已经判过一遍）：扫描到写库之间可能已经有人
// 把单推走，而用扫描时的快照写回会覆盖别人的改动。三道闸对应：
//
//	① sla_escalated_at != nil        → 已经升级过（**推回 processing 后仍超时**的
//	                                   情形全靠这一条挡住，最容易被漏写）
//	② 状态不在在途闭集里             → 已 resolved / closed / cancelled
//	③ sla_due_at 为空或不早于 now    → 未超时，或 SLA 未知（手工单）
//
// 不自动降级：升级之后单子交给既有两条出边（escalated→processing /
// escalated→resolved）处理，`sla_escalated_at` 与 breached 状态永久保留。
func (s *Service) escalateOverdueOrder(ctx context.Context, id uint64, now time.Time) (bool, error) {
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return false, err
	}
	if o.SLAEscalatedAt != nil {
		return false, nil
	}
	if !containsString(orderSLAInFlightStatuses, o.Status) {
		return false, nil
	}
	if o.SLADueAt == nil || !o.SLADueAt.Before(now) {
		return false, nil
	}
	from := o.Status
	stamp := now
	o.Status = mechops.OrderEscalated
	o.SLAEscalatedAt = &stamp

	ev := &mechops.WorkOrderEvent{
		EventType:  mechops.WOEventEscalated,
		FromStatus: from,
		ToStatus:   mechops.OrderEscalated,
		// actor_id 为 NULL、source 为 system：这是"没有人在场"的写入方。
		ActorID:   nil,
		ActorName: orderSLAActorName,
		Source:    mechops.EventSourceSystem,
		PayloadJSON: marshalJSON(map[string]any{
			"from_status":     from,
			"to_status":       mechops.OrderEscalated,
			"sla_minutes":     o.SLAMinutes,
			"sla_due_at":      o.SLADueAt.Format(time.RFC3339),
			"overdue_minutes": int(now.Sub(*o.SLADueAt) / time.Minute),
			"reason":          "sla_breached",
		}),
		Note: "SLA 超时自动升级",
	}
	if err := s.dep.Orders.UpdateOrder(ctx, o, ev); err != nil {
		return false, err
	}
	return true, nil
}

// stampSLAOnCreate 在建单时把 SLA 时限与到期时刻**冻结**到工单行上。
//
// 四种情况，两种写、两种不写：
//
//	来源不可考（props.fault_started_source 不是 symptom/incident）→ 不写，
//	  读侧得到 unknown / source_missing。手工单、台账整改单、调用方显式传
//	  fault_started_at 的告警单都属于这一类。
//	查不到该级别的时限（级别不在 mechops_alert_levels 里，或 <= 0）→ 不写，
//	  读侧得到 unknown / level_unknown。
//
// 为什么宁可留 NULL 也不写一个 0：`sla_due_at = fault_started_at` 会让每一张
// 单都"立刻超时"，那是一次性的、不可逆的数据污染（历史单的达成率全变 0）。
func (s *Service) stampSLAOnCreate(ctx context.Context, o *mechops.WorkOrder) {
	if o == nil {
		return
	}
	start, ok := OrderSLAStart(o)
	if !ok {
		return
	}
	minutes := s.levelSLAMinutes(ctx, o.LevelCode)
	if minutes <= 0 {
		return
	}
	due := start.Add(time.Duration(minutes) * time.Minute)
	o.SLAMinutes = &minutes
	o.SLADueAt = &due
}

// levelSLAMinutes 按 level_code 读 `mechops_alert_levels.default_sla_minutes`。
//
// **这是全仓唯一读这一列的地方**。不设默认值、不写常量：这一列的权威是数据库
// 行，写死一个值就等于"业务改 SLA 必须发版"。
//
// 目录读失败时**不阻断建单**（现场正在报修，一张建不出来的单比一张 SLA 未知的
// 单糟得多），返回 0 让读侧如实显示 unknown / level_unknown —— 不允许静默。
func (s *Service) levelSLAMinutes(ctx context.Context, levelCode string) int {
	code := strings.TrimSpace(levelCode)
	if s.dep.Types == nil || code == "" {
		return 0
	}
	levels, err := s.dep.Types.ListAlertLevels(ctx)
	if err != nil {
		s.log.Warn("mechops: alert levels unreadable, SLA left unknown",
			"level", code, "err", err)
		return 0
	}
	for _, l := range levels {
		if l == nil || l.LevelCode != code {
			continue
		}
		return l.DefaultSLAMinutes
	}
	return 0
}
