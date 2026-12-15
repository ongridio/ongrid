package mechops

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// statusHousekeepingInterval 是「慢活」的最小间隔：ScanCollectOverruns 与
// sweepQualityMeters 不必跟着高频拍跑。
//
// 为什么拆频率（B5-Q4）：offline 判据是 `now - 上次成功样本 >= OfflineTimeout`，
// 而判据只在一拍扫描里被兑现 —— 所以**发现延迟 = 判据 + 最多一拍**。旧实现把
// 扫描拍与「超期计数 / 指标清理」绑在同一个 30s ticker 上，实测断网 147.2s 才
// 变 offline（判据 120s + 27s 等待），超「2 分钟」27 秒。把失效扫描拆成 1s 高频
// 拍之后，最坏发现时间 = 120s + 1s = 121s。
//
// 但超期扫描（500 target × GetProfile）与质量计量清理不能跟着每秒跑：那会把
// 一条原本 30s 一次的读放大 30 倍。所以它们按**经过时间**每 30s 跑一次。
//
// 用"经过时间"而不是"每 30 拍"：如果部署把 ONGRID_MECHOPS_STATUS_EVAL_INTERVAL_SECONDS
// 显式钉成 30（.env 里就写过），"每 30 拍"会变成 900s —— 超期计数从 30s 一次
// 退化成 15 分钟一次，那是把一个修复变成另一个回归。
const statusHousekeepingInterval = 30 * time.Second

// staleReapplyInterval 是同一资源两次 ApplyFailure 之间的最小间隔。
//
// 高频拍会反复扫到同一批 stale 资源（offline 之后 observed_at 停在上次成功样本，
// 于是每一拍都还是 stale）。Every-tick 调 ApplyFailure 会让
// consecutive_failures 按 1/s 长（旧节奏是 1/30s），并且每个离线资源每秒一条
// UPDATE。用进程内的"上次已处理时刻"把它们按回 30s 一次：**首次判离线不受影响**
// （那是这一拍该做的事），steady state 的写入量与改动前逐字相同。
//
// 进程内状态的理由与 qualityMeter 相同：它是节流不是事实，重启清零只会让下一次
// 扫描多写一条，不影响正确性。
const staleReapplyInterval = 30 * time.Second

// RunStatusLoop is the timeout fallback scan: it only handles "the samples
// stopped" case. Normal transitions are sample-driven (see IngestSamples).
//
// 两档节拍（B5-Q4）：
//
//	高频拍（StatusEvalSeconds，默认 1s）   → ScanStaleResources：offline 判据的
//	                                        扫描粒度，决定"断网多久变 offline"
//	每 30s（statusHousekeepingInterval）    → ScanCollectOverruns + sweepQualityMeters
func (s *Service) RunStatusLoop(ctx context.Context) error {
	interval := time.Duration(s.cfg.StatusEvalSeconds) * time.Second
	if interval <= 0 {
		// 兜底与 newService 的归一保持一致：StatusEvalSeconds 的默认量级是 1s，
		// 但 0（手工构造的 Service）不能变成 time.NewTicker(0) 直接 panic。
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastHousekeeping := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			if err := s.scanStaleThrottled(ctx, now); err != nil {
				s.log.Warn("mechops: stale scan failed", "err", err)
			}
			if lastHousekeeping.IsZero() || now.Sub(lastHousekeeping) >= statusHousekeepingInterval {
				lastHousekeeping = now
				if err := s.ScanCollectOverruns(ctx); err != nil {
					s.log.Warn("mechops: overrun scan failed", "err", err)
				}
				// T-17：毛刺过滤器的过期条目在状态循环里清，不放进样本热路径。
				s.sweepQualityMeters(now)
			}
		}
	}
}

// scanStaleThrottled 是 ScanStaleResources 的高频拍外壳：只对"上次处理已超过
// staleReapplyInterval"的资源调 ApplyFailure（见该常量的注释）。
func (s *Service) scanStaleThrottled(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-time.Duration(s.cfg.OfflineTimeoutSeconds) * time.Second)
	rows, err := s.dep.Status.ListStaleCurrent(ctx, cutoff, 500)
	if err != nil {
		return err
	}
	due := make([]*mechops.StatusCurrent, 0, len(rows))
	s.staleMu.Lock()
	if s.staleLast == nil {
		s.staleLast = map[uint64]time.Time{}
	}
	for _, sc := range rows {
		if sc.Status == mechops.StatusMaintenance || sc.Status == mechops.StatusRetired {
			continue
		}
		if last, ok := s.staleLast[sc.ResourceID]; ok && now.Sub(last) < staleReapplyInterval {
			continue
		}
		s.staleLast[sc.ResourceID] = now
		due = append(due, sc)
	}
	// 顺手清掉已经不 stale 的条目，避免 map 随历史设备无限长。
	if len(s.staleLast) > len(rows) {
		live := make(map[uint64]struct{}, len(rows))
		for _, sc := range rows {
			live[sc.ResourceID] = struct{}{}
		}
		for rid := range s.staleLast {
			if _, ok := live[rid]; !ok {
				delete(s.staleLast, rid)
			}
		}
	}
	s.staleMu.Unlock()
	for _, sc := range due {
		if err := s.ApplyFailure(ctx, sc.ResourceID, "sample_timeout"); err != nil {
			s.log.Debug("mechops: stale apply failed", "resource", sc.ResourceID, "err", err)
		}
	}
	return nil
}

// ScanStaleResources promotes silent resources to degraded/offline per the
// single offline criterion.
func (s *Service) ScanStaleResources(ctx context.Context) error {
	cutoff := time.Now().Add(-time.Duration(s.cfg.OfflineTimeoutSeconds) * time.Second)
	rows, err := s.dep.Status.ListStaleCurrent(ctx, cutoff, 500)
	if err != nil {
		return err
	}
	for _, sc := range rows {
		if sc.Status == mechops.StatusMaintenance || sc.Status == mechops.StatusRetired {
			continue
		}
		if err := s.ApplyFailure(ctx, sc.ResourceID, "sample_timeout"); err != nil {
			s.log.Debug("mechops: stale apply failed", "resource", sc.ResourceID, "err", err)
		}
	}
	return nil
}

// collectOverrunTargetPage bounds one overrun scan. The collection fleet is
// operator-curated and the scan runs every statusHousekeepingInterval (30s,
// B5-Q4), so one page keeps the tick cheap; a larger fleet simply rotates by
// ordering on id.
const collectOverrunTargetPage = 500

// ScanCollectOverruns counts collection targets whose last accepted round is
// older than twice their configured interval (D-1).
//
// Why the manager and not the Edge: the tunnel carries PromSamples, not
// counters — an Edge-side counter would have no path to the manager's
// registry. The manager already stores last_collect_at per target, so the
// overrun is directly observable here. The per-resource alerting path is the
// collect_overdue sample the Edge emits (seed rule collect_health); this
// counter is the fleet-level series operators graph.
func (s *Service) ScanCollectOverruns(ctx context.Context) error {
	if s.dep.MetricWriter == nil || s.dep.Collect == nil {
		return nil
	}
	targets, _, err := s.dep.Collect.ListTargets(ctx, Page{Page: 1, PageSize: collectOverrunTargetPage}, nil, "", nil, "")
	if err != nil {
		return err
	}
	now := time.Now()
	for _, t := range targets {
		if t == nil || t.LastCollectAt == nil {
			continue // never collected yet: not an overrun
		}
		protocol := ""
		intervalSeconds := s.cfg.DefaultIntervalSeconds
		if profile, err := s.dep.Collect.GetProfile(ctx, t.ProfileID); err == nil && profile != nil {
			protocol = profile.Protocol
			if profile.IntervalSeconds > 0 {
				intervalSeconds = profile.IntervalSeconds
			}
		}
		if intervalSeconds <= 0 {
			continue
		}
		if now.Sub(*t.LastCollectAt) > 2*time.Duration(intervalSeconds)*time.Second {
			s.dep.MetricWriter.IncCollectRoundOverrun(protocol)
		}
	}
	return nil
}

// RunEscalationLoop drives the FR-405 timeout scan. It belongs to the
// single-instance worker set (S-8): two managers promoting the same incident
// would each write an `escalated` event and each send a notification, because
// alert_events has no unique key to deduplicate them.
func (s *Service) RunEscalationLoop(ctx context.Context) error {
	tick := time.NewTicker(s.escalationTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if _, err := s.ScanEscalations(ctx); err != nil {
				s.log.Warn("mechops: escalation scan failed", "err", err)
			}
		}
	}
}

// RunSpareForecastLoop 每月跑一次上月领用汇总（T-55）。
//
// 每 spareForecastTick（1h）看一次挂钟：上一个 UTC 自然月若还没跑过就跑一次，
// 跑成功才记下 lastSparePeriod。失败不记 —— 下个小时会重试，一个月里最多
// 重试 700 次，代价只是一条日志。
//
// 启动时先立刻跑一遍：进程重启发生在月初时，等待一小时才出上月数据是不可
// 接受的；而重跑是幂等的（actual_qty 由当月事件重新累加，samples_months
// 沿用已记录值），所以"每次重启多跑一次"不会改数字，只会刷新 computed_at。
//
// ⚠️ 必须与 RunStatusLoop 一起挂在 cmd/ongrid 的 advisory-lock 组里：
// samples_months 是"读-改-写"，两个 manager 同时跑会让两条语句交叉、
// 把月数多加一次。单实例约束在代码里看不出来，只能靠挂载位置保证。
func (s *Service) RunSpareForecastLoop(ctx context.Context) error {
	if s.dep.Spares == nil {
		// 端口没接上时直接报 not-wired，而不是挂个空转的循环 —— 后者会让
		// "备件报表一直是空的"看起来像"没人领用过备件"。
		return fmt.Errorf("%w: mechops.spare_not_wired", errs.ErrNotWiredYet)
	}
	tick := time.NewTicker(spareForecastTick)
	defer tick.Stop()
	for {
		s.runSpareForecastOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// runSpareForecastOnce runs at most one monthly aggregation.
func (s *Service) runSpareForecastOnce(ctx context.Context) {
	period, _, _ := previousUTCMonth(time.Now())

	s.spareMu.Lock()
	done := s.lastSparePeriod
	s.spareMu.Unlock()
	if done == period {
		return // 本月已经跑过这个月了
	}

	res, err := s.ComputeMonthlyConsumption(ctx, period)
	if err != nil {
		s.log.Warn("mechops: spare consumption compute failed", "period", period, "err", err)
		return
	}
	s.spareMu.Lock()
	s.lastSparePeriod = period
	s.spareMu.Unlock()
	s.log.Info("mechops: spare consumption computed",
		"period", res.PeriodMonth, "scanned", res.EventsScanned, "skipped", res.EventsSkipped,
		"keys", res.Keys, "rows", res.RowsUpserted, "elapsed_ms", res.Elapsed.Milliseconds())
}

// LastSparePeriod reports the last month the worker completed (process-local).
// Exported for the worker wiring log and for tests.
func (s *Service) LastSparePeriod() string {
	s.spareMu.Lock()
	defer s.spareMu.Unlock()
	return s.lastSparePeriod
}

// RunSummaryLoop recomputes mechops_status_summary on a fixed cadence. It is
// asynchronous and never sits on the ≤5s visibility path.
func (s *Service) RunSummaryLoop(ctx context.Context, every time.Duration) error {
	if every <= 0 {
		every = 30 * time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.RefreshSummary(ctx); err != nil {
				s.log.Warn("mechops: summary refresh failed", "err", err)
			}
		}
	}
}

// RunProjectionLoop projects alert_incidents into mechops_alert_scope. It
// runs on every manager instance (idempotent by incident id watermark); the
// 60s reconcile pass also repairs rows the incremental sweep missed.
func (s *Service) RunProjectionLoop(ctx context.Context) error {
	watermark, err := s.dep.Alerts.MaxProjectedIncidentID(ctx)
	if err != nil {
		s.log.Warn("mechops: projection watermark read failed", "err", err)
	}
	tick := time.NewTicker(s.projectionTick)
	defer tick.Stop()
	reconcile := time.NewTicker(60 * time.Second)
	defer reconcile.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			next, err := s.ProjectScopes(ctx, watermark)
			if err != nil {
				s.log.Warn("mechops: projection failed", "err", err)
				continue
			}
			watermark = next
		case <-reconcile.C:
			if err := s.ReconcileScopes(ctx); err != nil {
				s.log.Warn("mechops: scope reconcile failed", "err", err)
			}
			if wm, err := s.dep.Alerts.MaxProjectedIncidentID(ctx); err == nil && wm > watermark {
				watermark = wm
			}
		}
	}
}

// ProjectScopes sweeps up to 500 incidents after the watermark. Incidents
// whose resource cannot be resolved are skipped (fail-closed) and counted.
func (s *Service) ProjectScopes(ctx context.Context, afterID uint64) (uint64, error) {
	rows, err := s.dep.Alerts.ListUnprojectedIncidents(ctx, afterID, 500)
	if err != nil {
		return afterID, err
	}
	if len(rows) == 0 {
		return afterID, nil
	}
	scopes := make([]*mechops.AlertScope, 0, len(rows))
	next := afterID
	for _, inc := range rows {
		if inc.ID > next {
			next = inc.ID
		}
		rid := incidentResourceID(inc)
		if rid == 0 {
			s.log.Debug("mechops: incident without resource_id label skipped", "incident", inc.ID)
			continue
		}
		res, err := s.dep.Resources.GetResource(ctx, rid)
		if err != nil {
			s.log.Debug("mechops: scope resource missing, skipped", "incident", inc.ID, "resource", rid)
			continue
		}
		scopes = append(scopes, buildScope(inc, res, scopes, 0))
	}
	if len(scopes) > 0 {
		if err := s.dep.Alerts.UpsertScope(ctx, scopes); err != nil {
			return afterID, err
		}
	}
	return next, nil
}

// ReconcileScopes refreshes the mirrored status of active incidents.
func (s *Service) ReconcileScopes(ctx context.Context) error {
	rows, err := s.dep.Alerts.ReconcileScopes(ctx)
	if err != nil {
		return err
	}
	scopes := make([]*mechops.AlertScope, 0, len(rows))
	for _, inc := range rows {
		rid := incidentResourceID(inc)
		if rid == 0 {
			continue
		}
		res, err := s.dep.Resources.GetResource(ctx, rid)
		if err != nil {
			continue
		}
		scopes = append(scopes, buildScope(inc, res, scopes, 0))
	}
	if len(scopes) == 0 {
		return nil
	}
	return s.dep.Alerts.UpsertScope(ctx, scopes)
}

func buildScope(inc *IncidentRow, res *mechops.Resource, _ []*mechops.AlertScope, _ int) *mechops.AlertScope {
	level := currentLevel(inc)
	return &mechops.AlertScope{
		IncidentID: inc.ID, Dom: res.Dom, SectionCode: res.SectionCode,
		SiteCode: res.SiteCode, PrimaryResourceID: res.ID, ResourceType: res.ResourceType,
		Subtype: res.Subtype, LevelCode: level, Priority: mechops.PriorityForLevel(level),
		Status: inc.Status, FirstFiredAt: timePtr(inc.FirstFiredAt), ResolvedAt: inc.ResolvedAt,
	}
}

// CleanupResult is one retention pass, broken down so the batch policy
// (≤historyBatchSize rows per statement, ≥cleanupPace between statements) is
// observable instead of being an implementation detail (#67).
type CleanupResult struct {
	PrunedHistory int64
	PrunedScopes  int64
	// T-53：两张新纳入保留期的表。分字段而不是合成一个总数 —— 验收要分别证明
	// "流水 180 天"和"标注 1 年"，一个合数证明不了任何一边。
	PrunedFAStateHistory int64
	PrunedAlertLabels    int64
	// Skipped records the T-53 tables this pass did not touch and why
	// ("disabled" / "not_wired"). 空 map 是健康状态。
	Skipped  map[string]string
	Batches  int
	PerBatch []int64
	Elapsed  time.Duration
}

const (
	// historyBatchSize is the per-statement ceiling for both prunes.
	historyBatchSize = 1000
	// cleanupPace is the pause between statements so a large backlog cannot
	// saturate the DB.
	cleanupPace = 200 * time.Millisecond
)

// CleanupOnce runs exactly one retention pass. RunCleanupLoop calls it on its
// 6h ticker; exporting it lets SRS 8.1 #67 assert the batch policy without
// waiting six hours.
//
// ⚠️ 这个函数的**分批/节奏骨架是 S2 已验收的**（每批 ≤historyBatchSize、
// 批间 ≥cleanupPace、删到 0 行才退出）。T-53 只在末尾**追加**了两张表的清理
// （RunRetentionPass），一行都没有改前面的循环。改前三思：改掉分批 = 让一个
// 积压大的部署在凌晨被一条 DELETE 锁住；改掉节奏 = 让 S2 的 PerBatch 证据失效。
func (s *Service) CleanupOnce(ctx context.Context) (CleanupResult, error) {
	started := time.Now()
	out := CleanupResult{PerBatch: []int64{}, Skipped: map[string]string{}}
	before := time.Now().AddDate(0, 0, -s.cfg.HistoryRetentionDays)

	for {
		n, err := s.dep.Status.PruneHistory(ctx, before, historyBatchSize)
		if err != nil {
			s.log.Warn("mechops: prune history failed", "err", err)
			out.Elapsed = time.Since(started)
			return out, err
		}
		if n == 0 {
			break
		}
		out.PrunedHistory += n
		out.Batches++
		out.PerBatch = append(out.PerBatch, n)
		if s.dep.MetricWriter != nil {
			s.dep.MetricWriter.IncHistoryPruned(n)
		}
		if !sleepOrDone(ctx, cleanupPace) {
			out.Elapsed = time.Since(started)
			return out, nil
		}
	}
	for {
		n, err := s.dep.Alerts.DeleteOrphanScopes(ctx, historyBatchSize)
		if err != nil {
			s.log.Warn("mechops: prune scopes failed", "err", err)
			out.Elapsed = time.Since(started)
			return out, err
		}
		if n == 0 {
			break
		}
		out.PrunedScopes += n
		out.Batches++
		out.PerBatch = append(out.PerBatch, n)
		if !sleepOrDone(ctx, cleanupPace) {
			out.Elapsed = time.Since(started)
			return out, nil
		}
	}

	// ---- T-53：fa_state_history（180 天）/ alert_labels（1 年）----
	//
	// 保留期从**热更新的运行开关**读（OpsSettings，30s TTL），不是从启动时的
	// cfg 读：运维把 180 天改成 90 天，下一轮清理就该按 90 天删，不该等到重启。
	// 三个保留期各自可配、且 `<= 0` 表示**完全禁用**（对齐 audit.RunRetention），
	// 见 retention_uc.go 的 RetentionPolicy。
	ret, err := s.RunRetentionPass(ctx)
	out.PrunedFAStateHistory = ret.PrunedFAStateHistory
	out.PrunedAlertLabels = ret.PrunedAlertLabels
	out.Batches += ret.Batches
	out.PerBatch = append(out.PerBatch, ret.LastPerBatch...)
	for table, reason := range ret.Skipped {
		out.Skipped[table] = reason
	}
	// 记一次"什么时候扫过、每张表删了几行"，供 GET /retention/status 度量
	// "清理后过期数据为 0"。记的是**实际发生**的，不是配置。
	// RunRetentionPass 已经记了后两张表，这里补上状态流水那一张（它的删除
	// 走的是 StatusRepo.PruneHistory，不在 RetentionRepo 上）。
	s.recordRetention(started, map[string]int64{
		retentionTableStatusHistory:  out.PrunedHistory,
		retentionTableFAStateHistory: out.PrunedFAStateHistory,
		retentionTableAlertLabels:    out.PrunedAlertLabels,
	}, s.RetentionPolicyNow(ctx))
	if err != nil {
		s.log.Warn("mechops: retention pass failed", "err", err)
		out.Elapsed = time.Since(started)
		return out, err
	}

	out.Elapsed = time.Since(started)
	return out, nil
}

// sleepOrDone waits d, returning false when the context is cancelled.
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// RunCleanupLoop prunes status history and orphan scope rows on the 6h cadence
// by delegating to CleanupOnce (same bounded-batch behaviour as before).
//
// T-53 起 CleanupOnce 还顺带清 mechops_fa_state_history / mechops_alert_labels。
// 调度**保持 6h ticker**，不改成 biz/audit 那样的每日 03:00 墙钟 —— 理由写在
// retention_uc.go 的文件头（幂等、分摊 IO、无报表时序依赖、不擅改已验证行为）。
func (s *Service) RunCleanupLoop(ctx context.Context) error {
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			res, err := s.CleanupOnce(ctx)
			if err != nil {
				s.log.Warn("mechops: cleanup pass failed", "err", err)
				continue
			}
			s.log.Info("mechops: cleanup pass done",
				"pruned_history", res.PrunedHistory, "pruned_scopes", res.PrunedScopes,
				"pruned_fa_state_history", res.PrunedFAStateHistory,
				"pruned_alert_labels", res.PrunedAlertLabels,
				"skipped", len(res.Skipped),
				"batches", res.Batches, "elapsed_ms", res.Elapsed.Milliseconds())
		}
	}
}
