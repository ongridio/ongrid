package mechops

// ---------------------------------------------------------------------------
// T-34 巡检调度与回收（RunInspectionLoop）
//
// 一个 loop 两个 pass，同一个 tick（默认 30s，TuningConfig.InspectionTick）：
//
//	Pass A 调度：对每个 enabled 计划算 next-fire，到点则创建一条 running run
//	             并推进 last_scheduled_at（"最多补一次"就在这里）
//	Pass B 回收：把 started_at 超时且仍在 running 的 run 推到 aborted
//
// 为什么两个 pass 放一个 loop 而不是两个 worker：它们共享同一个 tick 节奏与
// 同一组表，拆开只会多一份 advisory-lock 内的 goroutine 与两套日志前缀。
// 与 RunSymptomLoop 的 Pass A/B/C 是同一种做法。
//
// **必须挂在 cmd/ongrid 的 advisory-lock 组里**（与 RunOrderSLALoop 并列）：
// Pass A 会创建 run 行并推进 plans.last_scheduled_at —— 两个实例同时跑会给
// 同一个到点计划建两条 run（run_code 的唯一键能挡住，但会白烧写与日志）；
// Pass B 是 UPDATE，并发跑会把同一条 run 写两次 aborted。
//
// 争表分析（§8.3）：本 loop 只写 inspection 两张表，对 mechops_resources /
// mechops_metric_defs / mechops_fa_members 只做**读**（解析 scope），不加锁。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// InspectionScanResult 是一轮巡检 loop 的结果。
//
// 五个计数分开给：只报"建了 N 条"会让"循环根本没跑"和"计划都未到点"看起来
// 完全一样（与 OrderSLAScanResult 同一条纪律）。
type InspectionScanResult struct {
	// Plans 本轮看到的 enabled 计划数。
	Plans int
	// Created Pass A 真的建了几条 run。
	Created int
	// Skipped 未到点。
	Skipped int
	// Invalid cron 非法 / scope 或 check_items 是坏 JSON / 永不触发。
	Invalid int
	// Reaped Pass B 回收到 aborted 的 run 数。
	Reaped int
	// Failed 单条失败（解析之后的读写错误，不影响其他计划）。
	Failed int
}

// RunInspectionLoop 是巡检的调度与回收循环（T-34）。
func (s *Service) RunInspectionLoop(ctx context.Context) error {
	if s.dep.Inspections == nil {
		// 端口没接上时报 not-wired，而不是挂一个空转的循环：后者会让"巡检从来
		// 没有触发过"看起来像"计划都还没到点"。
		return fmt.Errorf("%w: mechops.inspection_not_wired", errs.ErrNotWiredYet)
	}
	tick := time.NewTicker(s.inspectionTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			res, err := s.ScanInspection(ctx, time.Now())
			if err != nil {
				s.log.Warn("mechops: inspection scan failed", "err", err)
				continue
			}
			if res.Plans > 0 || res.Reaped > 0 {
				s.log.Info("mechops: inspection scan done",
					"plans", res.Plans, "created", res.Created, "skipped", res.Skipped,
					"invalid", res.Invalid, "reaped", res.Reaped, "failed", res.Failed)
			}
		}
	}
}

// ScanInspection 跑一轮（导出以便测试直接驱动，不必等 ticker）。
//
// `now` 是显式参数而不是内部调 time.Now()：`-count=N` 之外，本任务唯一能验证
// "停机 2 小时只补一次"的方式就是喂一个造出来的 now。
//
// 失败语义与 ScanOrderSLA 同风格：**单条失败只 log + 计数，不中断整批**；
// 列出计划本身失败才把错误抛给调用方（此时本轮跳过，下一拍重试）。
func (s *Service) ScanInspection(ctx context.Context, now time.Time) (InspectionScanResult, error) {
	var res InspectionScanResult
	if s.dep.Inspections == nil {
		return res, fmt.Errorf("%w: mechops.inspection_not_wired", errs.ErrNotWiredYet)
	}
	plans, err := s.dep.Inspections.ListEnabledPlans(ctx)
	if err != nil {
		return res, err
	}
	res.Plans = len(plans)
	for _, plan := range plans {
		if plan == nil {
			continue
		}
		if s.scheduleInspectionRun(ctx, plan, now, &res) {
			res.Created++
		}
	}

	// Pass B：回收卡在 running 的 run。
	//
	// 2h 之前建的、仍在 running 的 → aborted(timeout_reaped)。**不加第五个终态**：
	// "超时"不是业务结果，而是"没有人再来收尾"这个事实。
	//
	// Pass A 失败不影响 Pass B：回收是安全性动作（不回收会让 run 永远挂着，
	// 报表上的"在跑"越来越多）。
	cutoff := now.Add(-InspectionRunTimeout)
	reaped, rerr := s.dep.Inspections.ReapStaleRunningRuns(ctx, cutoff, mechops.InspectionAbortTimeoutReaped)
	if rerr != nil {
		s.log.Warn("mechops: inspection stale run reap failed", "err", rerr)
	} else {
		res.Reaped = int(reaped)
	}
	return res, nil
}

// scheduleInspectionRun 处理一个计划，返回"是否建了一条 run"。
//
// 四条分支，顺序即代码顺序（§三 / §6.3）：
//
//	① 计划不可跑（坏 cron / 坏 scope / 坏 check_items）→ invalid，**跳过它，不影响别人**
//	② next-fire 算不出（零值）→ invalid（这一条必须显式判，见下）
//	③ next > now → 未到点，什么都不做
//	④ next <= now（含"错过了"）→ 建 **一次** run，然后 last_scheduled_at = **now**
func (s *Service) scheduleInspectionRun(ctx context.Context, plan *mechops.InspectionPlan, now time.Time, res *InspectionScanResult) bool {
	scope, err := ParseInspectionScope(plan.ScopeJSON)
	if err != nil {
		// 坏 JSON 只废掉这个计划。一次 panic 会让**所有计划**停摆。
		s.log.Warn("mechops: inspection plan skipped, unreadable scope_json",
			"plan", plan.ID, "plan_code", plan.PlanCode, "err", err)
		res.Invalid++
		return false
	}
	items, err := ParseCheckItems(plan.CheckItemsJSON)
	if err != nil {
		s.log.Warn("mechops: inspection plan skipped, unreadable check_items_json",
			"plan", plan.ID, "plan_code", plan.PlanCode, "err", err)
		res.Invalid++
		return false
	}
	next, ok := s.inspectionNextFire(plan, now)
	if !ok {
		// ② 两道防线里的第二道：`sched.Next` 对永不成立的表达式（`0 0 31 2 *`）
		// 返回零值 time.Time{}，而 `time.Time{}.Before(now)` **恒真** —— 不判
		// 零值就会让这类计划每 30 秒触发一次。InspectionCronNext 已经把零值变成
		// error，这里再显式判一次（防御的是有人改成直接用 cron 的 Next）。
		s.log.Warn("mechops: inspection plan skipped, cron never fires or is invalid",
			"plan", plan.ID, "plan_code", plan.PlanCode, "cron_spec", plan.CronSpec)
		res.Invalid++
		return false
	}
	if inspectionBaselineInFuture(plan, now) {
		// 第四种"永不触发"的形状，与上面三种（坏 cron / 坏 scope / 坏 items）同形：
		// 每拍一条 Warn。
		//
		// ⚠️ 这条 Warn 曾经**不存在**：当时判定"基线在未来属数据损坏态、每拍 Warn
		// 会日志洪水、列表的 reason 已能看到"，所以让它静默混进 Skipped。这个判定
		// 被推翻了 —— 同一个函数里另外三种"永不触发"**都是每拍每条 Warn**，所以
		// "会洪水"不是本代码库的约束，只是一个不成立的类比（设计 §3.3.2）。
		//
		// 行为**一个字节都不变**：仍然跳过、仍然 Skipped++、仍然不建 run。
		// 这里加的不是判定，是可见性 —— 判据来自 inspectionBaselineInFuture，
		// 与列表 reason 同源，不存在第二份。
		s.log.Warn("mechops: inspection plan will not fire, schedule baseline is in the future",
			"plan", plan.ID, "plan_code", plan.PlanCode,
			"last_scheduled_at", plan.LastScheduledAt.Format(time.RFC3339),
			"now", now.Format(time.RFC3339),
			"reason", "last_scheduled_at_in_future",
			"hint", "clock rollback or manual DB edit; this plan will not fire until the baseline is corrected")
		res.Skipped++
		return false
	}
	if next.After(now) {
		// 未到点：**唯一合法的静默分支**。这里不 Warn 是对的 —— 正常运行的计划
		// 每拍都会走到这里，Warn 会把它变成噪声。
		res.Skipped++
		return false
	}

	resolved, rerr := s.ResolveInspectionScope(ctx, scope)
	if rerr != nil {
		// 解析失败是读库问题（不是数据问题）：计数 + Warn，下一拍重试。
		s.log.Warn("mechops: inspection scope resolution failed",
			"plan", plan.ID, "plan_code", plan.PlanCode, "err", rerr)
		res.Failed++
		return false
	}

	run := &mechops.InspectionRun{
		RunCode: newInspectionRunCode(plan.ID, now),
		PlanID:  plan.ID,
		Source:  mechops.InspectionSourceScheduler,
		State:   mechops.InspectionRunning,
		// 本期**强制 true**：调度产生的 run 从不真下发写操作。
		DryRun:      true,
		StartedAt:   now,
		ResultsJSON: marshalJSON([]CheckResult{}),
		ReportMd:    renderScheduledRunReport(plan, items, now, len(resolved.ResourceIDs), resolved.Degraded),
	}
	// "建 run + 推进 last_scheduled_at" 必须同一个事务：决策与状态不能分家，
	// 否则崩溃会导致重复触发（或者永远不再触发）。
	if err := s.dep.Inspections.CreateScheduledRun(ctx, run, now); err != nil {
		s.log.Warn("mechops: inspection run creation failed",
			"plan", plan.ID, "plan_code", plan.PlanCode, "err", err)
		res.Failed++
		return false
	}
	s.log.Info("mechops: inspection run scheduled",
		"plan", plan.ID, "plan_code", plan.PlanCode,
		"run", run.ID, "run_code", run.RunCode, "resources", len(resolved.ResourceIDs),
		// 关键诊断：next 早于 now 多少 —— "补跑"必须能从日志里被看见。
		"late_by", now.Sub(next).String())
	return true
}

// inspectionNextFire 算这个计划的下一跳，返回 (时刻, 是否可算)。
//
// 基线（`after`）取 last_scheduled_at；从未调度过就取 created_at（"建好之后
// 应该什么时候第一次跑"）；两者都没有（手造的坏行）取 now，保守地往后排 ——
// 宁可晚一个周期，也不要因为一个零值时间点立刻触发。
func (s *Service) inspectionNextFire(plan *mechops.InspectionPlan, now time.Time) (time.Time, bool) {
	if plan == nil {
		return time.Time{}, false
	}
	after := now
	if plan.LastScheduledAt != nil && !plan.LastScheduledAt.IsZero() {
		after = *plan.LastScheduledAt
	} else if !plan.CreatedAt.IsZero() {
		after = plan.CreatedAt
	}
	next, err := InspectionCronNext(plan.CronSpec, inspectionCronLoc(), after)
	if err != nil || next.IsZero() {
		return time.Time{}, false
	}
	return next, true
}

// renderScheduledRunReport 是调度 pass 建 run 时写的初始正文。
//
// 它存在的理由：这条 run 在被 H5 补传之前一直停在 running，而"一条没有任何
// 正文的 run"在报告页上是一片空白，与"报告生成失败"无法区分。写清"等谁来做
// 什么、覆盖多少台"让空白变成可解释的状态。
func renderScheduledRunReport(plan *mechops.InspectionPlan, items []CheckItem, at time.Time, resourceCount int, degraded []string) string {
	report := fmt.Sprintf(`# 巡检报告：%s（%s）

- 执行方式：演练（dry_run=true，未向设备下发任何写操作）
- 来源：scheduler
- 计划触发：%s
- 覆盖设备：%d 台
- 结论：running（等待执行者提交结果）

## 待检查项

| 检查项 | 标题 | 类型 | 必填 |
| --- | --- | --- | --- |
`, plan.Name, plan.PlanCode, at.Format(time.RFC3339), resourceCount)
	for _, it := range items {
		required := "否"
		if it.Required {
			required = "是"
		}
		report += fmt.Sprintf("| %s | %s | %s | %s |\n", it.Code, mdCell(it.Title), it.Type, required)
	}
	if len(degraded) > 0 {
		report += "\n## 范围解析告警\n\n"
		for _, d := range degraded {
			report += fmt.Sprintf("- %s\n", d)
		}
	}
	return report
}
