package mechops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// SampleEvent is one PromSample copy delivered by the PromIngester decorator
// (touch point ⑫). Labels already passed the allowlist check.
type SampleEvent struct {
	Name   string
	Labels map[string]string
	Value  float64
	Ts     time.Time
}

// MetricLabelAllowlist returns the 4 business labels the Edge may send.
func (s *Service) MetricLabelAllowlist() []string {
	if len(s.cfg.MetricLabelAllowlist) == 0 {
		return []string{"resource_id", "resource_type", "site_code", "section_code"}
	}
	return s.cfg.MetricLabelAllowlist
}

// IngestSamples is the non-blocking sample entry used by the decorator. It
// groups samples by resource, derives health, and applies the state machine
// immediately (sample_driven, so ≤5s visibility holds).
//
// T-17 在这条热路径上加了两件事，都刻意保持 O(1)：
//
//  1. **毛刺丢弃**：只有"数值型越界"会被质疑，0/1 信号量的跳变是真实状态。
//     被丢掉的那一条不进健康度、不产告警，只加一个计数。
//  2. **时钟偏差**：以资源为单位取本轮最大偏差，一轮记一次——按样本条数记
//     会让一台设备带 10 个指标就变成 10 次偏差。
func (s *Service) IngestSamples(ctx context.Context, samples []SampleEvent) {
	if len(samples) == 0 {
		return
	}
	now := time.Now()
	byResource := map[uint64]*sampleAggregate{}
	maxSkew := map[uint64]time.Duration{}
	for _, sm := range samples {
		rid := parseUint(sm.Labels["resource_id"])
		if rid == 0 {
			continue
		}
		if !sm.Ts.IsZero() {
			d := now.Sub(sm.Ts)
			if d < 0 {
				d = -d
			}
			if d > maxSkew[rid] {
				maxSkew[rid] = d
			}
		}
		agg := byResource[rid]
		if agg == nil {
			agg = &sampleAggregate{health: mechops.HealthHealthy, availability: mechops.AvailabilityAvailable}
			byResource[rid] = agg
		}
		short := metricShortName(sm.Name, sm.Labels["resource_type"])
		if s.spikeDropped(rid, short, sm.Value, now) {
			continue
		}
		agg.observe(sm)
	}
	for rid, agg := range byResource {
		if err := s.ApplySample(ctx, rid, agg.health, agg.availability, agg.reason()); err != nil {
			s.log.Debug("mechops: apply sample failed", "resource", rid, "err", err)
			continue
		}
		s.quality.round(rid, now)
	}
	for rid, skew := range maxSkew {
		if skew <= clockSkewThreshold {
			continue
		}
		if s.quality.skew(rid, now) {
			s.raiseClockSkewAlert(ctx, rid, skew, now)
		}
	}
}

type sampleAggregate struct {
	health       string
	availability string
	reasonCode   string
}

// spikeDropped 是样本热路径上的毛刺判定（FR-206 / PRD「量程 + 滑动中位数」）。
//
// ⚠️ **必须对每一个有阈值的读数都调用**，而不是只对超阈值的读数调用。
// spikeFilter 的滑动中位数基线是在 drop() 里追加的 —— 窗口只在 drop() 内更新。
// 只把超阈值读数送进去，正常读数永远攒不出基线（spikeMinMedianPoints=3），
// 中位数那一支判据就永远不成立，只剩"量程"那一支还在工作：B5-Q1 在 47 上的
// 表现就是这个 —— 23×6 之后 120×2 全入库（在量程内），spike_dropped=0，
// 资源被一次单点跳变打成 degraded 约 2 分钟。
//
// drop() 内部本来就有 `value > threshold` 的判定，所以放开调用点**不改变
// "哪些读数算毛刺"的口径**（不超阈值的读数仍不会被判毛刺，除非它落在物理
// 量程之外 —— 那种读数本来就不可能是真的），只是让基线重新攒得起来。
//
// 返回 true 表示这条读数被判成毛刺：调用方跳过 observe()，但保留本轮的
// 时钟偏差统计（那也是本条样本的信息）。
func (s *Service) spikeDropped(resourceID uint64, short string, value float64, now time.Time) bool {
	threshold, ok := metricThreshold(short)
	if !ok || s.quality == nil {
		return false
	}
	if !s.quality.spike.drop(resourceID, short, value, threshold, now) {
		return false
	}
	s.quality.countSpike(resourceID, now)
	return true
}

// observe folds one sample into the aggregate. Only the closed metric set of
// the metric dictionary can downgrade health; unknown metrics are ignored so
// a vendor extension never flips a device into degraded.
func (a *sampleAggregate) observe(sm SampleEvent) {
	short := metricShortName(sm.Name, sm.Labels["resource_type"])
	// The two health-vocabulary branches match the canonical *tail*, because a
	// type's metric dictionary may name the metric <vendor>_<canonical>
	// (business_app's "kiosk_health_status" is still a health_status signal —
	// source_field in mechops_metric_defs is exactly that canonical short name).
	if name, ok := canonicalMetric(short, zeroMeansUnhealthy...); ok {
		if sm.Value == 0 {
			a.health = mechops.HealthUnhealthy
			a.availability = mechops.AvailabilityUnavailable
			a.reasonCode = name + "_zero"
		}
		return
	}
	if name, ok := canonicalMetric(short, nonZeroMeansAlarm...); ok {
		if sm.Value >= 1 {
			a.health = mechops.HealthUnhealthy
			a.reasonCode = name + "_alarm"
		}
		return
	}
	switch short {
	case "cpu_usage_pct", "mem_usage_pct", "disk_used_pct", "temperature_c", "co_ppm",
		"queue_depth", "error_rate", "http_error_rate", "replication_lag_seconds":
		if isOverThreshold(short, sm.Value) && a.health == mechops.HealthHealthy {
			a.health = mechops.HealthDegraded
			if a.availability == mechops.AvailabilityAvailable {
				a.availability = mechops.AvailabilityPartial
			}
			a.reasonCode = short + "_over_threshold"
		}
	case "stream_success_rate":
		if sm.Value < 90 && a.health == mechops.HealthHealthy {
			a.health = mechops.HealthDegraded
			a.availability = mechops.AvailabilityPartial
			a.reasonCode = "stream_success_low"
		}
	}
}

func (a *sampleAggregate) reason() string {
	if a.reasonCode == "" {
		return "sample_ok"
	}
	return a.reasonCode
}

// zeroMeansUnhealthy / nonZeroMeansAlarm are the closed health vocabulary
// (SRS 3.10.2). Unknown metrics are ignored so a vendor extension can never
// flip a resource into degraded.
var (
	zeroMeansUnhealthy = []string{"online", "up", "reachable", "comm_status", "plc_online", "health_status"}
	nonZeroMeansAlarm  = []string{"fire_alarm", "water_leak", "smoke", "ups_bypass"}
)

// canonicalMetric reports which closed-vocabulary name short denotes. An exact
// match wins; otherwise the canonical tail is accepted so a metric named
// <vendor>_<canonical> keeps its meaning.
func canonicalMetric(short string, closed ...string) (string, bool) {
	for _, want := range closed {
		if short == want {
			return want, true
		}
	}
	for _, want := range closed {
		if strings.HasSuffix(short, "_"+want) {
			return want, true
		}
	}
	return "", false
}

// metricShortName strips the `mechops_<resource_type>_` prefix from a sample
// name, using the resource_type label the Edge actually sent.
//
// D-15: the prefix MUST be matched against the real type, not guessed from the
// first underscore. Four of the nine resource types are multi-word
// (business_app / tunnel_device / network_device / datacenter_env), so the old
// "cut at the first underscore" produced app_health_status /
// device_plc_online — names that never appear in the closed metric vocabulary,
// which silently disabled the whole health-downgrade chain for those types
// (FR-301 / SRS 3.10.2).
func metricShortName(full, resourceType string) string {
	if resourceType != "" {
		if trimmed := strings.TrimPrefix(full, "mechops_"+resourceType+"_"); trimmed != full {
			return trimmed
		}
	}
	// Fallback for samples without a usable resource_type label: keep the
	// legacy single-segment strip so the one-word types still resolve, and
	// never panic on a malformed name.
	if !strings.HasPrefix(full, "mechops_") {
		return full
	}
	rest := strings.TrimPrefix(full, "mechops_")
	if i := strings.Index(rest, "_"); i >= 0 {
		return rest[i+1:]
	}
	return rest
}

// isOverThreshold is the default warning floor per metric (SRS 3.10.2). It
// only drives health=degraded; alert thresholds live in rule templates.
func isOverThreshold(short string, v float64) bool {
	t, ok := metricThreshold(short)
	return ok && v > t
}

// metricThreshold is the single source of the per-metric warning floors.
//
// T-17 的毛刺过滤必须和判级用同一份阈值：倘若过滤按 85、判级按 80，
// 80~85 之间跳一次就会被过滤掉，而判级本来就认为它是正常的——两套常量
// 迟早会分叉。
func metricThreshold(short string) (float64, bool) {
	switch short {
	case "cpu_usage_pct", "mem_usage_pct":
		return 85, true
	case "disk_used_pct":
		return 90, true
	case "temperature_c":
		return 30, true
	case "co_ppm":
		return 150, true
	case "queue_depth":
		return 1000, true
	case "error_rate", "http_error_rate":
		return 5, true
	case "replication_lag_seconds":
		return 30, true
	}
	return 0, false
}

// ApplySample evaluates and persists one resource state transition.
func (s *Service) ApplySample(ctx context.Context, resourceID uint64, health, availability, reason string) error {
	prev, err := s.dep.Status.GetCurrent(ctx, resourceID)
	if err != nil {
		prev = nil
	}
	if prev != nil && prev.Status == mechops.StatusMaintenance {
		return nil // maintenance suppresses alerting but keeps collecting
	}
	now := time.Now()
	res := EvaluateState(StateInput{
		Prev: prev, Now: now, Sample: true,
		Health:       orDefault(health, mechops.HealthHealthy),
		Availability: orDefault(availability, mechops.AvailabilityAvailable),
		Reason:       reason, Source: mechops.SourceEdgeSample,
		DegradedFailures: s.cfg.DegradedFailures,
		OfflineTimeout:   time.Duration(s.cfg.OfflineTimeoutSeconds) * time.Second,
		Debounce:         time.Duration(s.cfg.StateDebounceSeconds) * time.Second,
	})
	return s.persistState(ctx, resourceID, prev, res, now)
}

// ApplyFailure records one failed collection round (timeout scan or a failed
// target health report).
func (s *Service) ApplyFailure(ctx context.Context, resourceID uint64, reason string) error {
	prev, err := s.dep.Status.GetCurrent(ctx, resourceID)
	if err != nil {
		prev = nil
	}
	if prev != nil && prev.Status == mechops.StatusMaintenance {
		return nil
	}
	now := time.Now()
	// A manual confirmation on a never-collected asset writes observed_at=now
	// while resources.last_seen_at stays NULL (D-01); that observed_at is NOT a
	// sample, so the failure path must not treat it as last success.
	noSample := false
	if s.dep.Resources != nil {
		if row, rerr := s.dep.Resources.GetResource(ctx, resourceID); rerr == nil && row != nil && row.LastSeenAt == nil {
			noSample = true
		}
	}
	res := EvaluateState(StateInput{
		Prev: prev, Now: now, Sample: false, Reason: reason, Source: mechops.SourceEdgeSample,
		NoSuccessfulSample: noSample,
		DegradedFailures: s.cfg.DegradedFailures,
		OfflineTimeout:   time.Duration(s.cfg.OfflineTimeoutSeconds) * time.Second,
		Debounce:         time.Duration(s.cfg.StateDebounceSeconds) * time.Second,
	})
	return s.persistState(ctx, resourceID, prev, res, now)
}

// persistState writes the snapshot with a generation CAS and appends history
// only when the state actually changed (invariant #1 / #2).
func (s *Service) persistState(ctx context.Context, resourceID uint64, prev *mechops.StatusCurrent, res StateResult, now time.Time) error {
	next := &mechops.StatusCurrent{
		ResourceID:          resourceID,
		Status:              res.Status,
		Reachability:        orDefault(res.Reachability, mechops.ReachabilityUnknown),
		Health:              orDefault(res.Health, mechops.HealthUnknown),
		Availability:        orDefault(res.Availability, mechops.AvailabilityUnknown),
		ReasonCode:          res.ReasonCode,
		Source:              mechops.SourceEdgeSample,
		ObservedAt:          now,
		LastChangeAt:        now,
		ConsecutiveFailures: res.Failures,
	}
	if prev != nil {
		next.Generation = prev.Generation
		next.DegradedSince = prev.DegradedSince
		next.AvailabilityRate = prev.AvailabilityRate
		if res.LastSeenAt != nil {
			next.ObservedAt = *res.LastSeenAt
		} else {
			next.ObservedAt = prev.ObservedAt
		}
		if !res.Changed {
			next.LastChangeAt = prev.LastChangeAt
		}
	}
	// FR-205: an explicit observation instant (the online event's own event
	// time) wins over the inherited one, including on the first snapshot.
	if res.ObservedAt != nil && !res.ObservedAt.IsZero() {
		next.ObservedAt = *res.ObservedAt
	}
	if res.Status == mechops.StatusDegraded && (prev == nil || prev.Status != mechops.StatusDegraded) {
		next.DegradedSince = &now
	}
	if res.Status == mechops.StatusOnline {
		next.DegradedSince = nil
	}
	if res.Changed {
		from := ""
		if prev != nil {
			from = prev.Status
		}
		// FR-205: an event-driven transition records which event channel caused
		// it next to the sample bookkeeping, so the timeline can answer "why did
		// this flip at 03:14 without a collection round?".
		meta := map[string]any{"failures": res.Failures, "reason": next.ReasonCode}
		if res.EventSource != "" {
			meta["channel"] = "event"
			meta["event_source"] = res.EventSource
		}
		if err := s.dep.Status.AppendHistory(ctx, &mechops.StatusHistory{
			ResourceID: resourceID, FromStatus: from, ToStatus: res.Status,
			Reachability: next.Reachability, Health: next.Health, Availability: next.Availability,
			ReasonCode: next.ReasonCode, Source: mechops.SourceEdgeSample,
			SampleJSON: marshalJSON(meta),
			ObservedAt: now,
		}); err != nil {
			return err
		}
	}
	ok, err := s.dep.Status.UpsertCurrent(ctx, next, next.Generation)
	if err != nil {
		return err
	}
	if !ok {
		return nil // lost the CAS race; another worker owns this transition
	}
	_ = s.dep.Resources.UpdateStatusSnapshot(ctx, resourceID, next.Status, next.Reachability, next.Health, next.Availability, res.LastSeenAt)
	// Runs on every persisted round: the threshold crossing is what matters,
	// and that can happen on a round that does NOT change the status (a
	// resource that entered degraded on its first failed sample reaches the
	// threshold later). syncDegradedAlert is idempotent by dedupe key.
	s.syncDegradedAlert(ctx, resourceID, prev, res, now)
	return nil
}

// ---------------------------------------------------------------------------
// FR-204 — 「采集异常置 degraded(并生成 P3 告警)」
// ---------------------------------------------------------------------------
//
// The rule evaluator can only see Prom series, and a status transition is not
// one: making degraded visible as a *seed rule* would require an emitter that
// does not exist (and the acceptance harness evaluates no PromQL at all). The
// transition itself is the only place that knows the event, so the alert is
// raised here — deliberately *not* by changing any state decision: the status
// is already computed by EvaluateState, this only mirrors it into an incident.
//
// Gate: the row must have crossed the consecutive-failure threshold. A
// single-sample health blip can also enter degraded (flapping), and SRS 8.1 #13
// requires zero new incidents during such a flap — only the threshold-driven
// entry is "采集异常" per FR-204.
const collectDegradedRuleKey = "mechops_collect_degraded"

// syncDegradedAlert opens the P3 incident when a resource enters degraded via
// the failure threshold, and resolves it when the resource returns to online.
func (s *Service) syncDegradedAlert(ctx context.Context, resourceID uint64, prev *mechops.StatusCurrent, res StateResult, now time.Time) {
	if s.dep.Alerts == nil {
		return
	}
	dedupeKey := DedupeKey(collectDegradedRuleKey, resourceID)
	prevFailures := 0
	if prev != nil {
		prevFailures = prev.ConsecutiveFailures
	}
	// "Crossing" (not merely "being above") the threshold keeps the alert
	// exactly-once per episode: a resource that keeps failing does not re-alert
	// every round, and the flapping path of #13 (failures oscillate 1→0) never
	// crosses at all.
	crossed := res.Failures >= s.cfg.DegradedFailures && prevFailures < s.cfg.DegradedFailures
	switch {
	case res.Status == mechops.StatusDegraded && crossed:
		title := "采集异常"
		if resource, err := s.dep.Resources.GetResource(ctx, resourceID); err == nil && resource != nil && resource.Name != "" {
			title = "采集异常：" + resource.Name
		}
		level := "P3"
		writes, err := s.dep.Alerts.UpsertIncidents(ctx, []*IncidentUpsert{{
			DedupeKey:   dedupeKey,
			RuleKey:     collectDegradedRuleKey,
			RuleName:    "采集异常（degraded）",
			Severity:    mechops.SeverityForLevel(level),
			LevelCode:   level,
			ResourceID:  resourceID,
			Title:       title,
			Summary:     fmt.Sprintf("连续 %d 次采集失败，资源置 degraded", res.Failures),
			LabelsJSON:  hitLabels(resourceID, level),
			Annotations: "{}",
			FiredAt:     now,
		}})
		if err != nil {
			s.log.Warn("mechops: degraded alert upsert failed", "resource", resourceID, "err", err)
			return
		}
		for _, w := range writes {
			if w.Created || w.Reopened {
				s.appendSystemEvent(ctx, w.Row, "firing")
			}
		}
	case res.Status == mechops.StatusOnline && prev != nil && prev.Status == mechops.StatusDegraded:
		row, err := s.dep.Alerts.ResolveByDedupeKey(ctx, dedupeKey, now)
		if err != nil || row == nil {
			return
		}
		s.appendSystemEvent(ctx, row, "resolved")
	}
}
