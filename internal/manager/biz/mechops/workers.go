package mechops

import (
	"context"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// RunStatusLoop is the timeout fallback scan: it only handles "the samples
// stopped" case. Normal transitions are sample-driven (see IngestSamples).
func (s *Service) RunStatusLoop(ctx context.Context) error {
	interval := time.Duration(s.cfg.StatusEvalSeconds) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.ScanStaleResources(ctx); err != nil {
				s.log.Warn("mechops: stale scan failed", "err", err)
			}
			if err := s.ScanCollectOverruns(ctx); err != nil {
				s.log.Warn("mechops: overrun scan failed", "err", err)
			}
			// T-17：毛刺过滤器的过期条目在状态循环里清，不放进样本热路径。
			s.sweepQualityMeters(time.Now())
		}
	}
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
// operator-curated and the scan runs every StatusEvalSeconds, so one page keeps
// the tick cheap; a larger fleet simply rotates by ordering on id.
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
	targets, _, err := s.dep.Collect.ListTargets(ctx, Page{Page: 1, PageSize: collectOverrunTargetPage}, nil, "", nil)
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
	Batches       int
	PerBatch      []int64
	Elapsed       time.Duration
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
func (s *Service) CleanupOnce(ctx context.Context) (CleanupResult, error) {
	started := time.Now()
	out := CleanupResult{PerBatch: []int64{}}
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
				"batches", res.Batches, "elapsed_ms", res.Elapsed.Milliseconds())
		}
	}
}
