package acceptance

import (
	"context"
	"net/http"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// state-machine helpers (fixture-style time injection, never real sleeping)
// ---------------------------------------------------------------------------

// stateConfig is the production default trio the SRS pins.
func stateConfig(debounceSeconds int) bizmechops.Config {
	return bizmechops.Config{
		Enabled: true, SeedCatalogs: true,
		OfflineTimeoutSeconds: 180, DegradedFailures: 3, StateDebounceSeconds: debounceSeconds,
	}
}

// resetStatus clears the status snapshot + history of one resource so a test
// starts from a known "unknown" baseline (the fixture seeds both tables).
func (h *harness) resetStatus(resourceID uint64) {
	h.TB.Helper()
	if err := h.DB.Where("resource_id = ?", resourceID).Delete(&mechops.StatusCurrent{}).Error; err != nil {
		h.TB.Fatalf("reset status current: %v", err)
	}
	if err := h.DB.Where("resource_id = ?", resourceID).Delete(&mechops.StatusHistory{}).Error; err != nil {
		h.TB.Fatalf("reset status history: %v", err)
	}
	if err := h.DB.Model(&mechops.Resource{}).Where("id = ?", resourceID).
		Updates(map[string]any{"status": "unknown", "reachability": "unknown"}).Error; err != nil {
		h.TB.Fatalf("reset resource snapshot: %v", err)
	}
}

// setStatusFields patches the current snapshot for time-compression.
func (h *harness) setStatusFields(resourceID uint64, fields map[string]any) {
	h.TB.Helper()
	if err := h.DB.Model(&mechops.StatusCurrent{}).Where("resource_id = ?", resourceID).
		Updates(fields).Error; err != nil {
		h.TB.Fatalf("patch status current: %v", err)
	}
}

// seedCurrent writes one status snapshot directly (fixture state).
func (h *harness) seedCurrent(row *mechops.StatusCurrent) {
	h.TB.Helper()
	if err := h.DB.Where("resource_id = ?", row.ResourceID).Delete(&mechops.StatusCurrent{}).Error; err != nil {
		h.TB.Fatalf("clear status current: %v", err)
	}
	if err := h.DB.Create(row).Error; err != nil {
		h.TB.Fatalf("seed status current: %v", err)
	}
}

// statusOf loads the current snapshot of one resource.
func (h *harness) statusOf(resourceID uint64) *mechops.StatusCurrent {
	h.TB.Helper()
	var row mechops.StatusCurrent
	if err := h.DB.Where("resource_id = ?", resourceID).First(&row).Error; err != nil {
		h.TB.Fatalf("load status current: %v", err)
	}
	return &row
}

// historyOf returns the transition ledger of one resource (oldest first).
func (h *harness) historyOf(resourceID uint64) []mechops.StatusHistory {
	h.TB.Helper()
	var rows []mechops.StatusHistory
	if err := h.DB.Where("resource_id = ?", resourceID).Order("id asc").Find(&rows).Error; err != nil {
		h.TB.Fatalf("load status history: %v", err)
	}
	return rows
}

// transitionCount counts history rows with a given from→to edge.
func (h *harness) transitionCount(resourceID uint64, from, to string) int64 {
	h.TB.Helper()
	var n int64
	q := h.DB.Model(&mechops.StatusHistory{}).Where("resource_id = ? AND to_status = ?", resourceID, to)
	if from != "" {
		q = q.Where("from_status = ?", from)
	}
	if err := q.Count(&n).Error; err != nil {
		h.TB.Fatalf("count transitions: %v", err)
	}
	return n
}

// countStatusResources counts resources currently in one status.
func (h *harness) countStatusResources(status string) int64 {
	h.TB.Helper()
	var n int64
	if err := h.DB.Model(&mechops.StatusCurrent{}).Where("status = ?", status).Count(&n).Error; err != nil {
		h.TB.Fatalf("count status %s: %v", status, err)
	}
	return n
}

// superScope is the caller scope the domain use cases expect.
func superScope() bizmechops.Scope {
	return bizmechops.Scope{
		UserID: fixtures.UserAdminA, UserName: "admin@example.test",
		Role: "admin", IsSuperuser: true,
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #12 — single offline criterion, both branches
// ---------------------------------------------------------------------------

// TestSRS81_12_OfflineCriterionTwoBranches is SRS 8.1 #12 (FR-204 / 3.10.3).
//
// 连续失败 3 次后注入 1 次成功，按「距最近成功时长」跑两支（夹具直接写
// last_success_at，不真实等待）：
//
//	(a) 距最近成功 100s → status=degraded、P3 告警 =1、offline 计数 =0
//	(b) 距最近成功 181s → status=offline
//
// 恢复后需持续成功 ≥ STATE_DEBOUNCE_SECONDS 才回 online，且
// consecutive_failures=0。测试期把 debounce 置 0（SRS 8.3 允许），报告注明。
func TestSRS81_12_OfflineCriterionTwoBranches(t *testing.T) {
	// debounce=0：SRS 8.3「时间压缩口径」允许测试期注入，生产默认 60s 不变。
	h := newHarnessWithConfig(t, fixtures.SectionABOptions(), stateConfig(0))
	ctx := context.Background()
	res := h.DS.ResourcesIn(fixtures.DomA)[0]
	h.resetStatus(res.ID)

	// (a) 距最近成功 100s，已连续失败 2 次
	h.seedCurrent(&mechops.StatusCurrent{
		ResourceID: res.ID, Status: "online", Reachability: "reachable",
		Health: "healthy", Availability: "available", Source: "edge_sample",
		ObservedAt:   time.Now().Add(-100 * time.Second),
		LastChangeAt: time.Now().Add(-100 * time.Second), ConsecutiveFailures: 2,
	})
	if err := h.Domain.ApplyFailure(ctx, res.ID, "probe_timeout"); err != nil {
		t.Fatalf("apply failure (a): %v", err)
	}
	cur := h.statusOf(res.ID)
	if cur.ConsecutiveFailures != 3 {
		t.Fatalf("(a) consecutive_failures = %d, want 3", cur.ConsecutiveFailures)
	}
	if cur.Status != "degraded" {
		t.Fatalf("(a) status = %q, want degraded (距最近成功 100s < 180s)", cur.Status)
	}
	// "offline 计数" 指**该资源**被推入 offline 的次数，不是全局行数
	// （夹具里 B 段本来就有一台 offline 资源）。
	if got := h.transitionCount(res.ID, "", "offline"); got != 0 {
		t.Fatalf("(a) offline 跃迁 = %d, want 0", got)
	}

	// (a) 的 P3 告警：FR-204 要求「连续失败达阈值置 degraded（并生成 P3 告警）」。
	// 状态机本身不建 incident，也没有任何种子模板盯 degraded 状态 → 断言 0 会红。
	var p3 int64
	if err := h.DB.Raw(`SELECT COUNT(*) FROM alert_incidents
		WHERE scope = ? AND rule LIKE 'mechops!_%' ESCAPE '!'
		  AND json_extract(labels_json,'$.mechops_level') = ?`,
		"mechops", "P3").Scan(&p3).Error; err != nil {
		t.Fatalf("count P3 incidents: %v", err)
	}
	if p3 != 1 {
		t.Errorf("(a) P3 告警数 = %d, want 1 —— FR-204「采集异常置 degraded + P3」缺少告警通路"+
			"（状态机 persistState 不创建 incident，种子的 11 个模板也没有盯 degraded 的规则）", p3)
	}

	// (b) 距最近成功 181s，已连续失败 2 次 → offline
	h.seedCurrent(&mechops.StatusCurrent{
		ResourceID: res.ID, Status: "degraded", Reachability: "unreachable",
		Health: "unhealthy", Availability: "unavailable", Source: "edge_sample",
		ObservedAt:   time.Now().Add(-181 * time.Second),
		LastChangeAt: time.Now().Add(-181 * time.Second), ConsecutiveFailures: 2,
	})
	if err := h.Domain.ApplyFailure(ctx, res.ID, "probe_timeout"); err != nil {
		t.Fatalf("apply failure (b): %v", err)
	}
	cur = h.statusOf(res.ID)
	if cur.Status != "offline" {
		t.Fatalf("(b) status = %q, want offline (距最近成功 181s ≥ 180s)", cur.Status)
	}
	if cur.ConsecutiveFailures != 3 {
		t.Fatalf("(b) consecutive_failures = %d, want 3", cur.ConsecutiveFailures)
	}

	// 恢复前先验证 SRS 8.3 要求的测试期注入点：去抖置 0 必须真的生效。
	if got := h.Domain.Config().StateDebounceSeconds; got != 0 {
		t.Errorf("StateDebounceSeconds = %d, want 0 —— SRS 8.3 要求测试期可置 0，但 New() 把 <=0 强制改回 60，"+
			"注入点失效（#12/#48 的「持续成功 ≥60s 才回 online」只能靠回拨 last_change_at 模拟）", got)
	}

	// 恢复：持续成功 ≥ 去抖窗口 → online 且 failures 归零。
	// 因注入点失效，这里回拨 last_change_at 满足窗口（与 #13 同一手法）。
	h.setStatusFields(res.ID, map[string]any{"last_change_at": time.Now().Add(-61 * time.Second)})
	if err := h.Domain.ApplySample(ctx, res.ID, mechops.HealthHealthy, mechops.AvailabilityAvailable, "sample_ok"); err != nil {
		t.Fatalf("apply recovery sample: %v", err)
	}
	cur = h.statusOf(res.ID)
	if cur.Status != "online" {
		t.Fatalf("recovery status = %q, want online", cur.Status)
	}
	if cur.ConsecutiveFailures != 0 {
		t.Fatalf("recovery consecutive_failures = %d, want 0", cur.ConsecutiveFailures)
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #13 — flapping only produces one transition down
// ---------------------------------------------------------------------------

// TestSRS81_13_FlappingProducesSingleDownTransition is SRS 8.1 #13
// (FR-301 / FR-302 / FR-204).
//
// online 资源注入失败/成功样本往复 6 轮（间隔 <60s，debounce 取生产默认 60s）→
// 往复期间恰 1 行 online→degraded（下行即时、不去抖），degraded→online =0；
// 持续成功 ≥60s（夹具回拨 last_change_at，不真实等待）后恰 1 行
// degraded→online；maintenance 期间告警增量 =0；PromSample label 恒为 4 个且
// 不含 edge_id。
func TestSRS81_13_FlappingProducesSingleDownTransition(t *testing.T) {
	h := newHarnessWithConfig(t, fixtures.SectionABOptions(), stateConfig(60))
	ctx := context.Background()
	res := h.DS.ResourcesIn(fixtures.DomA)[0]
	h.resetStatus(res.ID)

	// 基线：一次成功样本 → online
	if err := h.Domain.ApplySample(ctx, res.ID, mechops.HealthHealthy, mechops.AvailabilityAvailable, "sample_ok"); err != nil {
		t.Fatalf("baseline sample: %v", err)
	}
	if got := h.statusOf(res.ID).Status; got != "online" {
		t.Fatalf("baseline status = %q, want online", got)
	}
	historyBefore := int64(len(h.historyOf(res.ID)))
	incidentsBefore := h.countRows("alert_incidents")

	// 6 轮 失败/成功 往复，全部在 60s 去抖窗口内
	for i := 0; i < 6; i++ {
		if err := h.Domain.ApplyFailure(ctx, res.ID, "probe_timeout"); err != nil {
			t.Fatalf("round %d failure: %v", i+1, err)
		}
		if err := h.Domain.ApplySample(ctx, res.ID, mechops.HealthHealthy, mechops.AvailabilityAvailable, "sample_ok"); err != nil {
			t.Fatalf("round %d success: %v", i+1, err)
		}
	}
	if got := h.transitionCount(res.ID, "online", "degraded"); got != 1 {
		t.Fatalf("online→degraded = %d, want 1 (下行即时、不重复)", got)
	}
	if got := h.transitionCount(res.ID, "degraded", "online"); got != 0 {
		t.Fatalf("degraded→online = %d, want 0 (回 online 受 60s 去抖约束)", got)
	}
	if got := int64(len(h.historyOf(res.ID))) - historyBefore; got != 1 {
		t.Fatalf("history rows +%d during flapping, want +1", got)
	}
	if got := h.countRows("alert_incidents") - incidentsBefore; got != 0 {
		t.Fatalf("alert_incidents +%d during flapping, want 0", got)
	}

	// 持续成功 ≥60s：回拨 last_change_at 模拟窗口已过（不真实等待）
	h.setStatusFields(res.ID, map[string]any{"last_change_at": time.Now().Add(-61 * time.Second)})
	if err := h.Domain.ApplySample(ctx, res.ID, mechops.HealthHealthy, mechops.AvailabilityAvailable, "sample_ok"); err != nil {
		t.Fatalf("sustained success: %v", err)
	}
	if got := h.statusOf(res.ID).Status; got != "online" {
		t.Fatalf("status after debounce window = %q, want online", got)
	}
	if got := h.transitionCount(res.ID, "degraded", "online"); got != 1 {
		t.Fatalf("degraded→online = %d, want 1", got)
	}

	// maintenance：告警增量 =0，样本照收
	incidentsBefore = h.countRows("alert_incidents")
	if _, err := h.Domain.ManualStatus(ctx, superScope(), res.ID, "maintenance", "fixture window"); err != nil {
		t.Fatalf("manual maintenance: %v", err)
	}
	if err := h.Domain.ApplyFailure(ctx, res.ID, "probe_timeout"); err != nil {
		t.Fatalf("failure during maintenance: %v", err)
	}
	h.Domain.IngestSamples(ctx, []bizmechops.SampleEvent{{
		Name:   "mechops_server_cpu_usage_pct",
		Labels: map[string]string{"resource_id": uitoa(res.ID), "resource_type": res.ResourceType},
		Value:  99, Ts: time.Now(),
	}})
	if got := h.statusOf(res.ID).Status; got != "maintenance" {
		t.Fatalf("status during maintenance = %q, want maintenance", got)
	}
	if got := h.countRows("alert_incidents") - incidentsBefore; got != 0 {
		t.Fatalf("alert_incidents +%d during maintenance, want 0", got)
	}

	// PromSample label 恒为 4 个，且不含 edge_id（SRS 3.10.3 / 不变量 #5）
	labels := h.Domain.MetricLabelAllowlist()
	if len(labels) != 4 {
		t.Fatalf("label allowlist = %v, want exactly 4", labels)
	}
	for _, want := range []string{"resource_id", "resource_type", "site_code", "section_code"} {
		if !contains(labels, want) {
			t.Fatalf("label allowlist missing %q: %v", want, labels)
		}
	}
	for _, banned := range []string{"edge_id", "device_id", "ongrid_source", "__name__"} {
		if contains(labels, banned) {
			t.Fatalf("label allowlist contains forbidden %q", banned)
		}
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #14 — reachability decides, Edge Online does not
// ---------------------------------------------------------------------------

// TestSRS81_14_UnhealthyButReachableIsDegraded is SRS 8.1 #14 (FR-301).
//
// Edge 上报 `online=0`（Online=false）但样本仍然到达（reachability=up）→
// /status/current.status = degraded，不得为 offline。
func TestSRS81_14_UnhealthyButReachableIsDegraded(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	ctx := context.Background()

	var camera *mechops.Resource
	for _, r := range h.DS.ResourcesIn(fixtures.DomA) {
		if r.ResourceType == "camera" {
			camera = r
			break
		}
	}
	if camera == nil {
		t.Fatal("fixture has no dom A camera")
	}
	h.resetStatus(camera.ID)

	// 样本在线到达、但业务指标 online=0
	h.Domain.IngestSamples(ctx, []bizmechops.SampleEvent{{
		Name: "mechops_camera_online",
		Labels: map[string]string{
			"resource_id": uitoa(camera.ID), "resource_type": "camera",
			"site_code": camera.SiteCode, "section_code": camera.SectionCode,
		},
		Value: 0, Ts: time.Now(),
	}})

	cur := h.statusOf(camera.ID)
	if cur.Status != "degraded" {
		t.Fatalf("status = %q, want degraded (样本已到达 → 不可判 offline)", cur.Status)
	}
	if cur.Reachability != "reachable" {
		t.Fatalf("reachability = %q, want reachable", cur.Reachability)
	}

	// HTTP 侧同样可见
	got := h.do(http.MethodGet, "/v1/mechops/status/current/"+uitoa(camera.ID), nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status/current: status = %d", got.Status)
	}
	var apiRow mechops.StatusCurrent
	got.JSON(t, &apiRow)
	if apiRow.Status != "degraded" {
		t.Fatalf("API status = %q, want degraded", apiRow.Status)
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #15 — latency / capacity pressure test (conditional)
// ---------------------------------------------------------------------------

// TestSRS81_15_Note documents that SRS 8.1 #15 is a conditional assertion:
// it needs a CI / isolated load environment (≥30min, rolling 5min windows,
// ≥1000 samples per window, histogram [0.5,1,2,3,5,8,10]s) which this machine
// does not have (no GNU make, no docker, no Prometheus). It is recorded as
// 未验证 in the report rather than asserted here — a local micro-benchmark
// would not measure the documented observation points.
func TestSRS81_15_Note(t *testing.T) {
	t.Log("未验证：#15 时效压测条件性断言（需 CI/隔离压测环境；本机无 make/docker/Prometheus）")
}

// ---------------------------------------------------------------------------
// SRS 8.1 #16 — availability ratio recomputation
// ---------------------------------------------------------------------------

// TestSRS81_16_AvailabilityFormulaIsExact is SRS 8.1 #16 (FR-304 / Q-4).
//
// 构造 6 态各 N 条后 GET /availability：
//
//	分母 = online + degraded + offline + unknown
//	分子 = online + degraded
//	剔除 = maintenance（不在检修期背锅）+ retired（退役不进分母）
//
// unknown 进分母是 FR-105 边界第 1 条：缺数据不等于没故障。这条在 ISSUE-04
// 之前是反的（unknown 分子分母都不计），S1 开工前已按 PRD 修正，此处断言随之
// 从 75% 改为 50%。用可整除的构成避免浮点容差。
func TestSRS81_16_AvailabilityFormulaIsExact(t *testing.T) {
	h := newHarnessWith(t, fixtures.AvailabilityOptions())

	// 夹具构成自检：online 2 / degraded 1 / offline 1 / 其余 6
	counts := h.DS.StatusCounts(fixtures.DomA)
	want := map[string]int{"online": 2, "degraded": 1, "offline": 1, "maintenance": 2, "unknown": 2, "retired": 2}
	for status, n := range want {
		if counts[status] != n {
			t.Fatalf("fixture %s = %d, want %d", status, counts[status], n)
		}
	}
	denom := counts["online"] + counts["degraded"] + counts["offline"] + counts["unknown"]
	wantRate := float64(counts["online"]+counts["degraded"]) / float64(denom) * 100
	if wantRate != 50 {
		t.Fatalf("expected rate = %v, want exactly 50 (chosen to avoid rounding)", wantRate)
	}

	got := h.do(http.MethodGet, "/v1/mechops/availability", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
	}
	var payload availabilityPayload
	got.JSON(t, &payload)
	if payload.Total != 1 || len(payload.Items) != 1 {
		t.Fatalf("availability rows = %d/%d, want 1", len(payload.Items), payload.Total)
	}
	var full struct {
		Items []struct {
			AvailabilityPct float64 `json:"availability_pct"`
		} `json:"items"`
	}
	got.JSON(t, &full)
	if rate := full.Items[0].AvailabilityPct; rate != 50 {
		t.Fatalf("availability_pct = %v, want 50 (unknown enters the denominator but never the numerator; maintenance/retired leave the denominator)", rate)
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #17 — summary recompute matches CURRENT
// ---------------------------------------------------------------------------

// TestSRS81_17_SummaryRecomputeMatchesCurrent is SRS 8.1 #17
// (FR-304 / 汇总表 R-08).
//
// 静止写入窗口内触发 1 次 mechops_status_summary 重算后，与
// `SELECT … GROUP BY FROM mechops_status_current` 比对：差异行 =0；
// computed_at 与重算触发时刻差 ≤ 1 个重算周期（30s）。
//
// 注：SRS 8.3 说的 `mechops.status.summary_refresh_seconds` 置 0 注入点在代码里
// 不存在（RunSummaryLoop 硬编码 30s），所以本用例直接调用
// `Service.RefreshSummary` 触发一次重算——这正是 SRS 触发列描述的「触发 1 次
// 重算」，不依赖等待。
func TestSRS81_17_SummaryRecomputeMatchesCurrent(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	ctx := context.Background()

	// 先制造「汇总已过期」：改一批状态但不重算
	res := h.DS.ResourcesIn(fixtures.DomA)[0]
	if err := h.DB.Model(&mechops.StatusCurrent{}).Where("resource_id = ?", res.ID).
		Update("status", "offline").Error; err != nil {
		t.Fatalf("dirty status: %v", err)
	}
	var stale int64
	if err := h.DB.Model(&mechops.StatusSummary{}).
		Where("status = ? AND section_code = ?", "offline", fixtures.SectionA).Count(&stale).Error; err != nil {
		t.Fatalf("count stale summary: %v", err)
	}

	triggeredAt := time.Now()
	if err := h.Domain.RefreshSummary(ctx); err != nil {
		t.Fatalf("refresh summary: %v", err)
	}

	// 期望集合：同一 GROUP BY（与实现同一口径，但独立执行）
	type key struct {
		Section, ResourceType, Subtype, Status string
	}
	var agg []struct {
		SectionCode   string
		ResourceType  string
		Subtype       string
		Status        string
		ResourceCount int
	}
	if err := h.DB.Raw(`
		SELECT r.section_code AS section_code, r.resource_type AS resource_type,
		       r.subtype AS subtype, sc.status AS status, COUNT(*) AS resource_count
		FROM mechops_status_current sc
		JOIN mechops_resources r ON r.id = sc.resource_id AND r.delete_marker = 0
		GROUP BY r.section_code, r.resource_type, r.subtype, sc.status`).Scan(&agg).Error; err != nil {
		t.Fatalf("group by current: %v", err)
	}
	want := map[key]int{}
	for _, a := range agg {
		want[key{a.SectionCode, a.ResourceType, a.Subtype, a.Status}] = a.ResourceCount
	}

	var rows []mechops.StatusSummary
	if err := h.DB.Find(&rows).Error; err != nil {
		t.Fatalf("load summary: %v", err)
	}
	got := map[key]int{}
	for _, r := range rows {
		got[key{r.SectionCode, r.ResourceType, r.Subtype, r.Status}] = r.ResourceCount
		if d := r.ComputedAt.Sub(triggeredAt); d > 30*time.Second || d < -30*time.Second {
			t.Errorf("computed_at off by %v, want ≤1 个重算周期(30s)", d)
		}
	}

	diff := 0
	for k, v := range want {
		if got[k] != v {
			diff++
			t.Errorf("summary row %v = %d, want %d", k, got[k], v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			diff++
			t.Errorf("summary has a row absent from CURRENT: %v", k)
		}
	}
	if diff != 0 {
		t.Fatalf("summary diff rows = %d, want 0", diff)
	}
	if stale > 0 && h.countStatusResources("offline") == 0 {
		t.Fatal("fixture invariant broken: stale offline row but no offline resource")
	}
	t.Log("未验证：summary_refresh_seconds=0 的测试期注入点不存在（RunSummaryLoop 硬编码 30s），" +
		"本用例改为直接触发 RefreshSummary，等价于 SRS 的「触发 1 次重算」")
}
