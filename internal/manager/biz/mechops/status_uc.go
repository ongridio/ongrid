package mechops

import (
	"context"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// StatusOverview is the KPI bundle of GET /status/overview. It reads the
// derived summary table, never a full scan of mechops_status_current.
type StatusOverview struct {
	KPI        map[string]float64 `json:"kpi"`
	ByType     []TypeCount        `json:"by_type"`
	ByStatus   []StatusCount      `json:"by_status"`
	ComputedAt time.Time          `json:"computed_at"`
}

// TypeCount is one resource-type bucket.
type TypeCount struct {
	ResourceType string `json:"resource_type"`
	Total        int    `json:"total"`
	Online       int    `json:"online"`
	Degraded     int    `json:"degraded"`
	Offline      int    `json:"offline"`
	Unknown      int    `json:"unknown"`
	// Retired is the terminal-lifecycle bucket, excluded from the health
	// columns but included in Total so the ledger reconciles (R-01).
	Retired int `json:"retired"`
}

// StatusCount is one status bucket.
type StatusCount struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
}

// ListStatusCurrent returns the current snapshot page.
func (s *Service) ListStatusCurrent(ctx context.Context, sc Scope, p Page, status, sectionCode, resourceType, subtype string) ([]*mechops.StatusCurrent, int64, error) {
	p.Normalize()
	if status != "" && !mechops.IsValidStatus(status) {
		return nil, 0, invalid("invalid status")
	}
	domains, _ := domFilter(sc)
	// T-51 F 读面行级隔离（PRD-001 §2.2.5）：F 拿到 status:list 之后，快照列表
	// 必须与设备列表同一可见集。非 F 恒为 ""，SQL 一个字不变。
	return s.dep.Status.ListCurrent(ctx, p, domains, status, sectionCode, resourceType, subtype, fieldUserIDForRows(sc))
}

// GetStatusCurrent loads one snapshot with a resource domain check and (T51-10)
// the row-level field check.
func (s *Service) GetStatusCurrent(ctx context.Context, sc Scope, resourceID uint64) (*mechops.StatusCurrent, error) {
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, withTarget(err, TargetResource, uitoa(res.ID))
	}
	// 状态是设备卡的另一半：详情 403 而状态 200 等于把同一台设备的在线情况
	// 从侧门漏出去（"我不能看它，但我知道它掉线了"）。
	if err := s.requireResourceVisible(ctx, sc, res, ActionResourceStatusRead); err != nil {
		return nil, err
	}
	return s.dep.Status.GetCurrent(ctx, resourceID)
}

// ListStatusHistory returns the transition ledger page.
func (s *Service) ListStatusHistory(ctx context.Context, sc Scope, p Page, resourceID uint64, from, to *time.Time) ([]*mechops.StatusHistory, int64, error) {
	p.Normalize()
	if resourceID != 0 {
		res, err := s.dep.Resources.GetResource(ctx, resourceID)
		if err != nil {
			return nil, 0, err
		}
		if err := requireDomain(sc, res.Dom); err != nil {
			return nil, 0, withTarget(err, TargetResource, uitoa(res.ID))
		}
		if err := s.requireResourceVisible(ctx, sc, res, ActionResourceStatusRead); err != nil {
			return nil, 0, err
		}
	}
	return s.dep.Status.ListHistory(ctx, p, resourceID, from, to, fieldUserIDForRows(sc))
}

// MetricQueryResult is the PromQL proxy payload of GET /status/metrics.
type MetricQueryResult struct {
	Series []MetricSeries `json:"series"`
}

// QueryMetrics proxies one PromQL range query after checking resource domain.
func (s *Service) QueryMetrics(ctx context.Context, sc Scope, resourceID uint64, metricName string, from, to time.Time, step time.Duration) (*MetricQueryResult, error) {
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, withTarget(err, TargetResource, uitoa(res.ID))
	}
	if err := s.requireResourceVisible(ctx, sc, res, ActionResourceStatusRead); err != nil {
		return nil, err
	}
	if s.dep.Metrics == nil {
		return &MetricQueryResult{Series: []MetricSeries{}}, nil
	}
	expr := metricName + `{resource_id="` + uitoa(resourceID) + `"}`
	series, err := s.dep.Metrics.QueryRange(ctx, expr, from, to, step)
	if err != nil {
		return nil, err
	}
	return &MetricQueryResult{Series: series}, nil
}

// Overview aggregates the summary table into KPI + per-type + per-status.
func (s *Service) Overview(ctx context.Context, sc Scope, sectionCode string) (*StatusOverview, error) {
	domains, _ := domFilter(sc)
	rows, err := s.dep.Status.ListSummary(ctx, domains, sectionCode)
	if err != nil {
		return nil, err
	}
	computedAt, _ := s.dep.Status.SummaryComputedAt(ctx)
	out := buildStatusOverview(rows, computedAt)
	// D-10：总览与一屏共用 KPI 口径 —— /status/overview 也给出「不可用 FA 数」
	// 与「在办症状数」。ScreenWithSite 会用 site 过滤后的值覆盖这两个键。
	if out.KPI == nil {
		out.KPI = map[string]float64{}
	}
	out.KPI["unavailable_fa_count"] = float64(s.countUnavailableFAs(ctx, sc, sectionCode, "", nil, true))
	out.KPI["open_symptom_count"] = float64(s.countOpenSymptomsForScreen(ctx, sc, sectionCode, "", nil, true))
	return out, nil
}

// overviewForSites is Overview scoped to an explicit site subtree (D-10).
func (s *Service) overviewForSites(ctx context.Context, sc Scope, sectionCode string, siteIDs []uint64) (*StatusOverview, error) {
	domains, _ := domFilter(sc)
	rows, err := s.dep.Status.ListSummaryForSites(ctx, domains, sectionCode, siteIDs)
	if err != nil {
		return nil, err
	}
	computedAt, _ := s.dep.Status.SummaryComputedAt(ctx)
	return buildStatusOverview(rows, computedAt), nil
}

// buildStatusOverview turns summary rows into the KPI payload.
func buildStatusOverview(rows []*mechops.StatusSummary, computedAt time.Time) *StatusOverview {
	out := &StatusOverview{KPI: map[string]float64{}, ByType: []TypeCount{}, ByStatus: []StatusCount{}, ComputedAt: computedAt}
	byType := map[string]*TypeCount{}
	byStatus := map[string]int{}
	total, online, degraded, offline, unknown, retired := 0, 0, 0, 0, 0, 0
	for _, r := range rows {
		total += r.ResourceCount
		byStatus[r.Status] += r.ResourceCount
		tc := byType[r.ResourceType]
		if tc == nil {
			tc = &TypeCount{ResourceType: r.ResourceType}
			byType[r.ResourceType] = tc
		}
		tc.Total += r.ResourceCount
		switch r.Status {
		case mechops.StatusOnline:
			tc.Online += r.ResourceCount
			online += r.ResourceCount
		case mechops.StatusDegraded:
			tc.Degraded += r.ResourceCount
			degraded += r.ResourceCount
		case mechops.StatusOffline:
			tc.Offline += r.ResourceCount
			offline += r.ResourceCount
		case mechops.StatusUnknown:
			tc.Unknown += r.ResourceCount
			// PRD-001 §2.6.3：unknown 原来只进 by_type / by_status，KPI 里没有它的
			// 位置 —— 于是前端要回答"这个可用率有多可信"只能自己反推三个桶。
			unknown += r.ResourceCount
		case mechops.LifecycleRetired:
			// R-01: retired assets are counted separately (not unavailable, not
			// unknown) and excluded from data_trust / availability denominators.
			tc.Retired += r.ResourceCount
			retired += r.ResourceCount
		}
	}
	out.KPI["total"] = float64(total)
	out.KPI["online"] = float64(online)
	out.KPI["degraded"] = float64(degraded)
	out.KPI["offline"] = float64(offline)
	out.KPI["retired"] = float64(retired)
	out.KPI["availability_pct"] = AvailabilityRate(online, degraded, offline)
	// PRD-001 §2.6.3 / FR-105 的两个新 KPI 键（`KPI` 是 map[string]float64，
	// 天然可扩，不改既有键的语义）。
	//
	// ⚠️ `availability_pct` **不改**（§2.6.4 的裁决）：它用 AvailabilityRate，
	// unknown 不进分母；而 data_trust_pct 把 unknown 放进分母。
	// 两个数一起看就是"可用率 99%，但只算了 60% 的设备"—— 改前者会整体下调
	// 已进验收留痕的 KPI，属改语义而不是补字段。
	out.KPI["unknown"] = float64(unknown)
	out.KPI["data_trust_pct"] = dataTrustKPI(online, degraded, offline, unknown)
	for _, tc := range byType {
		out.ByType = append(out.ByType, *tc)
	}
	for st, c := range byStatus {
		out.ByStatus = append(out.ByStatus, StatusCount{Status: st, Count: c})
	}
	return out
}

// dataTrustKPI 是 /views/screen 与 /status/overview 的 KPI「数据可信度」：
// known / (known + unknown) × 100，其中 known = online + degraded + offline。
//
// denom == 0 → 0：KPI 是 map[string]float64，表达不了 null；而"没有设备"时给 0
// 与同响应里 availability_pct 的 0 同约定（AvailabilityRate 在分母为 0 时也是 0）。
// 设备层的可信度用的是**同一段 SQL 的三个计数**（store/status.go 的
// AvailabilityPoint.DataTrustPct），两处的公式必须逐字相同 —— 否则大屏的
// KPI 与 /availability 曲线会给出两个可信度。
func dataTrustKPI(online, degraded, offline, unknown int) float64 {
	denom := online + degraded + offline + unknown
	if denom <= 0 {
		return 0
	}
	return roundSa(float64(online+degraded+offline) / float64(denom) * 100)
}

// Availability returns the SLA statistics for the requested window.
func (s *Service) Availability(ctx context.Context, sc Scope, from, to time.Time, granularity, groupBy, sectionCode string) ([]mechops.AvailabilityPoint, error) {
	if from.IsZero() {
		from = time.Now().AddDate(0, 0, -7)
	}
	if to.IsZero() {
		to = time.Now()
	}
	if !to.After(from) {
		return nil, invalid("to must be after from")
	}
	switch granularity {
	case "", "day", "week", "month":
	default:
		return nil, invalid("granularity must be day/week/month")
	}
	switch groupBy {
	case "", "section", "type", "vendor":
	default:
		return nil, invalid("group_by must be section/type/vendor")
	}
	// D-9: an explicitly requested section is an authorization subject, not a
	// mere filter. Sections ARE doms in this domain (site_uc derives
	// dom = "dom:"+section_code for a section site), so a foreign section must
	// be refused with 403 mechops.forbidden instead of quietly returning an
	// empty page — the difference between "no data" and "not yours" matters
	// for export endpoints (#34).
	if sectionCode != "" && !sc.AllDomains() && !domAllowed(sc, "dom:"+sectionCode) {
		return nil, fmtForbidden()
	}
	domains, _ := domFilter(sc)
	return s.dep.Status.Availability(ctx, AvailabilityQuery{
		Domains: domains, From: from, To: to,
		Granularity: orDefault(granularity, "day"),
		GroupBy:     orDefault(groupBy, "section"),
		SectionCode: sectionCode,
	})
}

// ManualStatus patches the state by hand (maintenance window / correction).
// Manual writes are audited by the HTTP layer.
func (s *Service) ManualStatus(ctx context.Context, sc Scope, resourceID uint64, status, reason string) (*mechops.StatusCurrent, error) {
	if !mechops.IsValidStatus(status) {
		return nil, invalid("invalid status")
	}
	// Trim before the emptiness test: a single space used to pass the check and
	// land in reason_detail and the status history as a blank justification.
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, invalid("reason is required")
	}
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	prev, err := s.dep.Status.GetCurrent(ctx, resourceID)
	if err != nil && prev == nil {
		prev = &mechops.StatusCurrent{ResourceID: resourceID, Generation: 0}
	}
	now := time.Now()
	next := &mechops.StatusCurrent{
		ResourceID:   resourceID,
		Status:       status,
		Reachability: prev.Reachability,
		Health:       prev.Health,
		Availability: prev.Availability,
		ReasonCode:   "manual",
		ReasonDetail: reason,
		Source:       mechops.SourceManual,
		// D-01：手工置状态**本身就是一次观测**（运维在维护窗口里按下了这个
		// 按钮，那一刻的状态就是它声称的值），所以 observed_at 取 now，与同一
		// 笔事务里那条流水的 observed_at 逐字相同。
		//
		// 原来这里拷的是 prev.ObservedAt：
		//   1. 首次置状态的资源没有快照行（prev 是兜底空结构）→ 零值
		//      '0000-00-00' 被 MySQL 的 NO_ZERO_DATE 拒绝 → 500（47 上 100% 命中）；
		//   2. 即便走 UPDATE 路径，observed_at 也停在上一次 edge 样本的时间 →
		//      10 分钟后 RunStatusLoop 把它判成 stale/unknown，手工置的 online
		//      根本救不回功能体（FR-105 的 normal 分支因此无法黑盒驱动）。
		ObservedAt:          now,
		LastChangeAt:        now,
		Generation:          prev.Generation,
		ConsecutiveFailures: prev.ConsecutiveFailures,
	}
	if next.Reachability == "" {
		next.Reachability = mechops.ReachabilityUnknown
	}
	if next.Health == "" {
		next.Health = mechops.HealthUnknown
	}
	if next.Availability == "" {
		next.Availability = mechops.AvailabilityUnknown
	}
	// 流水先攒在手里，和快照一起交给 ApplyManualStatus —— 它俩必须落在同一笔
	// 事务里（D-01：先 AppendHistory 后 UpsertCurrent 的非原子写，在 MySQL 上
	// 留下了 10 行"流水说有、当前无"的脏数据）。
	var history *mechops.StatusHistory
	if status != prev.Status {
		history = &mechops.StatusHistory{
			ResourceID: resourceID, FromStatus: prev.Status, ToStatus: status,
			Reachability: next.Reachability, Health: next.Health, Availability: next.Availability,
			ReasonCode: "manual", Source: mechops.SourceManual,
			SampleJSON: marshalJSON(map[string]string{"reason": reason}), ObservedAt: now,
		}
	}
	applied, err := s.dep.Status.ApplyManualStatus(ctx, next, prev.Generation, history)
	if err != nil {
		return nil, err
	}
	if !applied {
		// CAS 没抢到：另一个写入方先推进了 generation，整笔事务（含流水）已
		// 回滚。此时不能把构造的 next 当结果返回 —— 那会和库里真实状态不符。
		return nil, conflict("status of resource %d changed concurrently; retry", resourceID)
	}
	// last_seen_at 是"最后一次成功采样的时刻"，手工确认不算采样：从未被采集过的
	// 资源必须保持 NULL（零值曾让台账渲染成"1/1/0001"）。判据看资源行自己的
	// last_seen_at，不能看 prev.ObservedAt —— 上一次手工确认已把 observed_at 写成
	// now（见上），两次确认之间会把 never-collected 误认成"采过"。已采过的资源则
	// 把 last_seen_at 推进到这次确认的时刻（与 observed_at 同源）。
	var seenAt *time.Time
	if res.LastSeenAt != nil {
		seenAt = timePtr(now)
	}
	_ = s.dep.Resources.UpdateStatusSnapshot(ctx, resourceID, status, next.Reachability, next.Health, next.Availability, seenAt)
	// 响应体必须是落库后的那一行：自增 id、created_at、generation（expected+1）
	// 都是写入时才产生的值，直接返回构造的 next 会给出 id=0 / generation=旧值
	// （47 r21 复验 N3）。回读失败时至少把 generation 补正，避免对外撒谎。
	if stored, gerr := s.dep.Status.GetCurrent(ctx, resourceID); gerr == nil && stored != nil {
		return stored, nil
	}
	next.Generation = prev.Generation + 1
	return next, nil
}

// RefreshSummary recomputes mechops_status_summary from the current table.
// Called by the background worker every summary_refresh_seconds. The store
// performs a single GROUP BY and upserts ~4.5k rows; passing nil rows means
// "recompute in place".
func (s *Service) RefreshSummary(ctx context.Context) error {
	return s.dep.Status.ReplaceSummary(ctx, nil)
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	buf := [20]byte{}
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
