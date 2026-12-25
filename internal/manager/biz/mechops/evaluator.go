package mechops

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// evaluatorBatchSize caps one UPSERT transaction (HLD 5.1.10.2).
const evaluatorBatchSize = 500

// EvaluatorStats is the observable snapshot of one evaluation round.
type EvaluatorStats struct {
	LastRunAt       time.Time `json:"last_run_at"`
	Rules           int       `json:"rules"`
	Hits            int       `json:"hits"`
	Created         int       `json:"created"`
	Resolved        int       `json:"resolved"`
	StormSuppressed int       `json:"storm_suppressed"`
	Errors          int       `json:"errors"`
}

// evaluatorState is process-local. The single-instance advisory lock (S-8)
// makes it authoritative: no second manager evaluates the same rules.
type evaluatorState struct {
	lastFired map[string]map[string]struct{} // rule_key -> dedupe_key set
	stormSeen map[string]time.Time           // dedupe_key -> window start
	// stormAdmitted / stormWindowStart implement the S-5 quota as a WINDOW
	// budget: at most StormMaxPerWindow NEW incidents per StormWindowSeconds,
	// no matter how many evaluator ticks fall inside the window (#51). Resetting
	// per tick would admit 50 per tick instead of 50 per minute.
	stormAdmitted    int
	stormWindowStart time.Time
	stats            EvaluatorStats
}

func newEvaluatorState() *evaluatorState {
	return &evaluatorState{
		lastFired: map[string]map[string]struct{}{},
		stormSeen: map[string]time.Time{},
	}
}

// RunEvaluatorLoop drives the evaluation ticker.
func (s *Service) RunEvaluatorLoop(ctx context.Context) error {
	if s.dep.Metrics == nil {
		s.log.Warn("mechops evaluator disabled: no metric port wired")
		return nil
	}
	s.seedEvaluatorState(ctx)
	ticker := time.NewTicker(time.Duration(s.cfg.RuleEvalSeconds) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.EvaluateOnce(ctx); err != nil {
				s.log.Warn("mechops evaluator round failed", "err", err)
			}
		}
	}
}

// seedEvaluatorState bootstraps lastFired from the active incident set so a
// restart does not re-fire already-open alerts.
func (s *Service) seedEvaluatorState(ctx context.Context) {
	rows, err := s.dep.Alerts.ActiveIncidentsByPrefix(ctx)
	if err != nil {
		s.log.Warn("mechops: evaluator seed failed", "err", err)
		return
	}
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	for _, r := range rows {
		if s.eval.lastFired[r.Rule] == nil {
			s.eval.lastFired[r.Rule] = map[string]struct{}{}
		}
		s.eval.lastFired[r.Rule][r.DedupeKey] = struct{}{}
	}
	s.log.Info("mechops: evaluator seeded", "active_incidents", len(rows))
}

// EvaluatorStats returns the last round's counters.
func (s *Service) EvaluatorStats() EvaluatorStats {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	return s.eval.stats
}

// hit is one rule hit for one resource.
type hit struct {
	ruleKey    string
	ruleName   string
	resourceID uint64
	// templateCode 是命中这一拍的规则模板 code（T-18）。故障族只从它推导：
	// 由模板 code 映射是封闭表（fault_family.go），不需要再读 template 行。
	templateCode string
	up           IncidentUpsert
}

// EvaluateOnce runs one deterministic evaluation round.
func (s *Service) EvaluateOnce(ctx context.Context) error {
	start := time.Now()
	templates, err := s.dep.Alerts.EnabledRuleTemplates(ctx)
	if err != nil {
		return err
	}
	stats := EvaluatorStats{LastRunAt: start, Rules: len(templates)}
	failedRules := map[string]struct{}{}
	hitsByRule := map[string][]hit{}
	for i := range templates {
		tpl := templates[i]
		compiled, cerr := Compile(*tpl)
		if cerr != nil {
			stats.Errors++
			IncRuleEvalError(tpl.TemplateCode)
			s.log.Warn("mechops: bad rule template skipped", "template", tpl.TemplateCode, "err", cerr)
			continue
		}
		series, qerr := s.dep.Metrics.Query(ctx, compiled.Expr)
		if qerr != nil {
			// A failed query must skip recovery for this rule (invariant #18).
			stats.Errors++
			IncRuleEvalError(compiled.RuleKey)
			failedRules[compiled.RuleKey] = struct{}{}
			continue
		}
		for _, ser := range series {
			rid := parseUint(ser.Labels["resource_id"])
			if rid == 0 {
				stats.Errors++
				IncRuleEvalError(compiled.RuleKey)
				continue
			}
			stats.Hits++
			hitsByRule[compiled.RuleKey] = append(hitsByRule[compiled.RuleKey], hit{
				ruleKey: compiled.RuleKey, ruleName: compiled.Name, resourceID: rid,
				templateCode: tpl.TemplateCode,
				up: IncidentUpsert{
					DedupeKey:   DedupeKey(compiled.RuleKey, rid),
					RuleKey:     compiled.RuleKey,
					RuleName:    compiled.Name,
					Severity:    compiled.Severity,
					LevelCode:   tpl.LevelCode,
					ResourceID:  rid,
					Title:       compiled.Name,
					Summary:     ruleSummary(compiled),
					LabelsJSON:  hitLabels(rid, tpl.LevelCode),
					Annotations: compiled.AnnotationsJSON,
					RunbookURL:  compiled.RunbookURL,
					FiredAt:     start,
				},
			})
		}
	}

	// Deterministic storm shaping: sort by dedupe_key, allow at most
	// StormMaxPerWindow NEW incidents, count each suppressed key once per
	// window (S-5 / invariant #19).
	flat := make([]hit, 0)
	for _, list := range hitsByRule {
		flat = append(flat, list...)
	}
	sort.Slice(flat, func(i, j int) bool { return flat[i].up.DedupeKey < flat[j].up.DedupeKey })

	s.evalMu.Lock()
	windowStart := start.Add(-time.Duration(s.cfg.StormWindowSeconds) * time.Second)
	if s.eval.stormWindowStart.IsZero() || s.eval.stormWindowStart.Before(windowStart) {
		// Window rolled over (or first tick): the budget is replenished once.
		s.eval.stormWindowStart = start
		s.eval.stormAdmitted = 0
	}
	quota := s.cfg.StormMaxPerWindow - s.eval.stormAdmitted
	batch := make([]*IncidentUpsert, 0, len(flat))
	for i := range flat {
		h := &flat[i]
		_, known := s.eval.lastFired[h.ruleKey][h.up.DedupeKey]
		if known {
			batch = append(batch, &h.up)
			continue
		}
		if quota <= 0 {
			if seen, ok := s.eval.stormSeen[h.up.DedupeKey]; !ok || seen.Before(windowStart) {
				s.eval.stormSeen[h.up.DedupeKey] = start
				stats.StormSuppressed++
				IncStormSuppressed(h.ruleKey)
			}
			continue
		}
		quota--
		s.eval.stormAdmitted++
		batch = append(batch, &h.up)
	}
	s.evalMu.Unlock()

	// T-18：批量反查「资源 → 归属功能体」，把 fa_id / fault_family 写进本拍的
	// 写入意图。放在锁外：这是一次只读查询，不该占着 evaluator 的状态锁；也放在
	// writeIncidents 之前 —— 反查失败时 batch 里的 FaScope 保持 Resolved=false，
	// 两列不写，告警照常落库。
	s.resolveFaAttribution(ctx, flat)

	silences := s.ActiveSilences(ctx)
	writes, err := s.writeIncidents(ctx, batch)
	if err != nil {
		return err
	}
	seen := map[string]map[string]struct{}{}
	for _, w := range writes {
		rid := incidentResourceID(w.Row)
		if seen[w.Row.Rule] == nil {
			seen[w.Row.Rule] = map[string]struct{}{}
		}
		seen[w.Row.Rule][w.Row.DedupeKey] = struct{}{}
		switch {
		case w.Created:
			stats.Created++
			s.appendSystemEvent(ctx, w.Row, "firing")
		case w.Reopened:
			s.appendSystemEvent(ctx, w.Row, "reopened")
		}
		// D-3: a created / reopened incident is the normal notify trigger.
		// The third clause keeps the debounce path alive: a rule with
		// debounce_seconds > 0 creates the incident on tick N and must still
		// send its single notification on the first tick at or after
		// first_fired_at + debounce — by then w.Created is false. An already
		// notified incident is filtered out inside shouldNotify.
		notifyPending := w.Created || w.Reopened || w.Row.LastNotifiedAt == nil
		if notifyPending && s.shouldNotify(ctx, w.Row) && !silenceHit(silences, w.Row.Rule, rid) {
			s.notifyIncident(ctx, w.Row, rid)
		}
	}

	resolved, rerr := s.resolveMissing(ctx, seen, failedRules)
	if rerr != nil {
		return rerr
	}
	stats.Resolved = resolved

	s.evalMu.Lock()
	s.eval.lastFired = seen
	// Drop storm bookkeeping that rolled out of the window.
	for k, v := range s.eval.stormSeen {
		if v.Before(windowStart) {
			delete(s.eval.stormSeen, k)
		}
	}
	s.eval.stats = stats
	s.evalMu.Unlock()
	return nil
}

// resolveFaAttribution 批量反查归属，把结果写进每个 hit 的写入意图（T-18）。
//
// 三件事必须同时成立，缺一条都会在两周后变成"数据看着对、数字不对"：
//
//  1. **批量**：每拍最多一次索引 range scan（500 个 distinct resource 一块），
//     而不是每 hit 一次点查。50 hits/拍 × 10s = 432 万次点查/天，直接否。
//  2. **失败降级**：反查报错 → FaScope 保持 zero value（Resolved=false）→
//     store 两个分支都**跳过**这两列 → 保留旧值，告警照常写入。一次
//     fa_members 抖动不该让 50 条真告警消失，也不该把已算出的归属洗成 NULL。
//  3. **family 只在 Resolved 时确定**：它和 fa_id 是同一次判断的两面（"谁坏了、
//     为什么坏"），分开写会出现"fa_id 写了新的、族还是旧的"这种半更新。
//
// len(flat)==0 时直接返回：这是稳态下最常见的一拍（没有规则命中）。
func (s *Service) resolveFaAttribution(ctx context.Context, flat []hit) {
	if len(flat) == 0 {
		return
	}
	if s.dep.FA == nil {
		// 端口没接上（单测 / 只跑告警的部署）：保持 Resolved=false，两列不写。
		// 用 Debug 而不是 Warn：这是配置事实，不是每拍都该报的故障。
		s.log.Debug("mechops: fa repo not wired; skipping fa attribution")
		return
	}
	ids := make([]uint64, 0, len(flat))
	seen := make(map[uint64]struct{}, len(flat))
	for i := range flat {
		rid := flat[i].resourceID
		if rid == 0 {
			continue
		}
		if _, ok := seen[rid]; ok {
			continue
		}
		seen[rid] = struct{}{}
		ids = append(ids, rid)
	}
	byResource := map[uint64]uint64{}
	if len(ids) > 0 {
		resolved, err := s.dep.FA.FaIDsOfResources(ctx, ids)
		if err != nil {
			s.log.Warn("mechops: fa attribution lookup failed, keeping previous values",
				"err", err, "resources", len(ids), "hits", len(flat))
			return
		}
		if resolved != nil {
			byResource = resolved
		}
	}
	for i := range flat {
		attribution := FaAttribution{
			Resolved: true,
			Family:   FaultFamilyOfTemplate(flat[i].templateCode),
		}
		if faID, ok := byResource[flat[i].resourceID]; ok && faID > 0 {
			id := faID
			attribution.FaID = &id
		}
		// map 里没有这个资源 = 不属于任何活跃 FA → FaID 保持 nil → 写 NULL。
		// 这正是"移出 FA 能自愈"的落地方式。
		flat[i].up.FaScope = attribution
	}
}

func (s *Service) writeIncidents(ctx context.Context, batch []*IncidentUpsert) ([]*IncidentWrite, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	var out []*IncidentWrite
	for start := 0; start < len(batch); start += evaluatorBatchSize {
		end := start + evaluatorBatchSize
		if end > len(batch) {
			end = len(batch)
		}
		writes, err := s.dep.Alerts.UpsertIncidents(ctx, batch[start:end])
		if err != nil {
			return out, err
		}
		out = append(out, writes...)
	}
	return out, nil
}

// resolveMissing batch-resolves incidents whose dedupe_key disappeared from
// this round. Rules that failed to query are excluded entirely.
func (s *Service) resolveMissing(ctx context.Context, seen map[string]map[string]struct{}, failedRules map[string]struct{}) (int, error) {
	s.evalMu.Lock()
	prev := s.eval.lastFired
	s.evalMu.Unlock()
	now := time.Now()
	resolved := 0
	for ruleKey, fired := range prev {
		if _, failed := failedRules[ruleKey]; failed {
			continue
		}
		for dk := range fired {
			if _, ok := seen[ruleKey][dk]; ok {
				continue
			}
			row, err := s.dep.Alerts.ResolveByDedupeKey(ctx, dk, now)
			if err != nil {
				return resolved, err
			}
			if row != nil {
				s.appendSystemEvent(ctx, row, "resolved")
				resolved++
			}
		}
	}
	return resolved, nil
}

// silenceHit reports whether any active silence covers this rule+resource.
func silenceHit(silences []*SilenceRow, ruleKey string, resourceID uint64) bool {
	for _, sl := range silences {
		if SilenceMatches(sl, ruleKey, resourceID) {
			return true
		}
	}
	return false
}

func (s *Service) appendSystemEvent(ctx context.Context, row *IncidentRow, eventType string) {
	_ = s.dep.Alerts.AppendEvent(ctx, &AlertEventRow{
		IncidentID: row.ID, EventType: eventType, StatusAfter: row.Status,
		Severity: row.Severity, Title: row.Title, ActorType: "system",
		Reason: eventType, Message: row.Summary, OccurredAt: time.Now(),
	})
}

// shouldNotify applies the debounce rule (D-3): exactly one notification once
// now - first_fired_at >= debounce_seconds, for firing and reopened alike.
//
// The last_notified_at guard is what makes it "first notification only": the
// evaluator re-evaluates every tick while a condition keeps holding, and
// without the guard each tick produced another page. last_notified_at is
// stamped by notifyIncident after a successful, non-inhibited send.
func (s *Service) shouldNotify(ctx context.Context, row *IncidentRow) bool {
	if row == nil || row.Status != "open" {
		return false
	}
	if row.LastNotifiedAt != nil {
		return false
	}
	debounce := s.debounceFor(ctx, row)
	if debounce <= 0 {
		return true
	}
	return time.Since(row.FirstFiredAt) >= time.Duration(debounce)*time.Second
}

func (s *Service) debounceFor(ctx context.Context, row *IncidentRow) int {
	tpl, err := s.templateByRuleKey(ctx, row.Rule)
	if err != nil {
		return 0
	}
	return tpl.DebounceSeconds
}

func (s *Service) notifyIncident(ctx context.Context, row *IncidentRow, resourceID uint64) {
	if s.dep.Notify == nil {
		return
	}
	// T-52：先过一次**热更新**的运行开关（30s TTL 快照，见 service.go 的
	// OpsSettings）。两道门各自独立：
	//
	//	notifications_enabled=false  一个渠道都不发（incident/事件照常写）
	//	notify_min_severity=critical 只有 critical 及以上才发
	//
	// 为什么放在这里而不是 NotifyChain 里：那个链是纯编排（S-4），加一个"读
	// 配置"的依赖会让它必须知道 system_settings 的存在。开关属于本域的运行
	// 策略，留在本域。
	//
	// ⚠️ 关掉通知**不会**停止告警：incident、alert_events、大屏、工单全都不受影响。
	// "不发消息"与"不产生告警"是两件事，混起来会让运维以为关掉的是告警本身。
	ops := s.OpsSettings(ctx)
	if !ops.NotificationsEnabled {
		s.log.Debug("mechops: notification suppressed by switch", "incident", row.ID)
		return
	}
	if !severityAtLeast(row.Severity, ops.NotifyMinSeverity) {
		s.log.Debug("mechops: notification below severity floor",
			"incident", row.ID, "severity", row.Severity, "floor", ops.NotifyMinSeverity)
		return
	}
	var res *mechops.Resource
	if resourceID != 0 {
		res, _ = s.dep.Resources.GetResource(ctx, resourceID)
	}
	name := row.Title
	if res != nil {
		name = res.Name
	}
	levelCode := currentLevel(row)
	// P2-3 / FR-301: the alert level's notify_channels_json defines which
	// platform channels this level reaches. Seeded as ["*"] (all enabled);
	// resolved at runtime so no channel ID is hard-coded. A nil result leaves
	// the existing resolver (severity/scope/rule pinning) in charge, so an
	// empty/unknown layout never drops the notification.
	channelIDs := s.resolveLevelNotifyChannelIDs(ctx, levelCode)
	result, err := s.dep.Notify.Notify(ctx, NotifyRequest{
		IncidentID: row.ID, RuleKey: row.Rule, RuleName: row.RuleName,
		Severity: row.Severity, LevelCode: levelCode, ResourceID: resourceID,
		ResourceName: name, Summary: row.Summary, Body: row.Summary,
		ChannelIDs: channelIDs,
		Labels:     map[string]string{"rule": row.Rule, "resource_id": uitoa(resourceID)},
	})
	if err != nil {
		s.log.Warn("mechops: notify failed", "incident", row.ID, "err", err)
		return
	}
	// 下面两处写回是"投递留痕"，不是投递本身。Alerts 未装配时跳过而不是
	// panic：T-52 的开关用例只需要 Notify 一个端口就能证明"挡住投递"，
	// 而漏装配 Alerts 的后果已经被别的用例（关单门禁 501）覆盖了。
	if s.dep.Alerts == nil {
		return
	}
	if result.Inhibited {
		_ = s.dep.Alerts.AppendEvent(ctx, &AlertEventRow{
			IncidentID: row.ID, EventType: "inhibited", StatusAfter: row.Status,
			Severity: row.Severity, Title: row.Title, ActorType: "system",
			Reason: result.InhibitReason, OccurredAt: time.Now(),
		})
		return
	}
	now := time.Now()
	_ = s.dep.Alerts.UpdateIncidentState(ctx, row.ID, IncidentStatePatch{LastNotified: &now})
}

// DedupeKey is the single incident identity of this domain (S-2): the
// business resource_id only — device_id / ongrid_source / __name__ never
// participate, so an edge swap cannot fork the incident.
func DedupeKey(ruleKey string, resourceID uint64) string {
	return "mechops:" + ruleKey + ":" + uitoa(resourceID)
}

func ruleSummary(c mechops.CompiledRule) string {
	expr := c.Expr
	if len(expr) > 160 {
		expr = expr[:160] + "…"
	}
	return c.Name + " | " + expr
}

func hitLabels(resourceID uint64, level string) string {
	return marshalJSON(map[string]string{
		"resource_id":      uitoa(resourceID),
		"mechops_priority": level,
		"mechops_level":    level,
	})
}

func parseUint(s string) uint64 {
	if s == "" {
		return 0
	}
	var v uint64
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		v = v*10 + uint64(r-'0')
	}
	return v
}

func (s *Service) templateByRuleKey(ctx context.Context, ruleKey string) (*mechops.RuleTemplate, error) {
	if !strings.HasPrefix(ruleKey, "mechops_") {
		return nil, notFound("not a mechops rule")
	}
	code := strings.TrimPrefix(ruleKey, "mechops_")
	templates, err := s.dep.Alerts.EnabledRuleTemplates(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range templates {
		if t.TemplateCode == code {
			return t, nil
		}
	}
	return nil, notFound("rule template " + code)
}

// LabelsFromJSON decodes an incident labels_json blob.
func LabelsFromJSON(raw string) map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}
