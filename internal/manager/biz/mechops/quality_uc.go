package mechops

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// T-17 时序质量治理（FR-206）。
//
// 四件事，一件比一件难：
//
//  1. **失败原因四值**（offline / collect_failed / timeout / auth_failed）——
//     这一条最容易被做成"字符串包含就映射"，然后 auth 超时被算成 auth_failed、
//     设备断电被算成 collect_failed。分类规则写在 ClassifyFailure 里，顺序即优先级。
//  2. **时钟偏差**：样本 Ts 与本地时钟差超阈值 → P3。偏差不修数据，只报——
//     改时间戳等于替设备撒谎，历史曲线会凭空出现"提前发生的故障"。
//  3. **毛刺过滤**：单点跳变不进健康度。这里刻意不做滑动窗口（见 spikeFilter）。
//  4. **频率归一**：5s 档和 300s 档直接比"失败条数"没有意义，必须换算成
//     「实际轮数 / 应有轮数」才能横向比较路段。
//
// 进程内存的边界：归一计数与时钟偏差计数是**进程内**滚动量，重启清零。
// 报告里带 window_started_at，让调用方知道这不是历史统计——这一点写死在
// Notes 里，不允许前端把它当"近 7 天"用。

// 四值失败原因。值直接落进 status_current.reason_code 与
// collect_targets.last_failure_reason，改动任一处都要同步 store 侧 SQL。
const (
	FailureOffline       = "offline"
	FailureCollectFailed = "collect_failed"
	FailureTimeout       = "timeout"
	FailureAuthFailed    = "auth_failed"
)

// failureReasonOrder 是报表列的固定顺序。用切片而不是 map 遍历，保证
// 每次返回的列顺序一致——否则前端表头会随进程重启变序。
var failureReasonOrder = []string{
	FailureOffline, FailureCollectFailed, FailureTimeout, FailureAuthFailed,
}

// FailureReasons returns the four codes in report order.
func FailureReasons() []string { return append([]string(nil), failureReasonOrder...) }

// 关键词表。顺序有意义：认证先于超时，超时先于离线。
//
// 为什么 auth 必须在 timeout 前面：企微/SNMPv3 的错误串常是
// "authentication failed: i/o timeout"，若先匹配 timeout，一个凭证错误会被
// 统计成网络超时，运维会去查链路而不是查密码。
var (
	authFailureMarkers = []string{
		"auth", "401", "403", "credential", "password", "login", "forbidden", "unauthorized",
	}
	timeoutFailureMarkers = []string{
		"timeout", "timed out", "deadline exceeded", "etimedout", "context deadline",
	}
	offlineFailureMarkers = []string{
		"offline", "unreachable", "no route", "connection refused", "connection reset",
		"connection closed", "network is down", "host down", "device down", "not responding",
		"dial tcp", "broken pipe",
	}
)

// 成功原因不需要分类。裸 "error" 这类无法判定的词也归到 collect_failed，
// 绝不归 offline——把认不出来的错误算成离线，会让离线率虚高，进而让
// 「设备离线」这个最需要准确的指标失去意义。
var successReasons = map[string]bool{
	"": true, "sample_ok": true, "ok": true, "healthy": true, "none": true, "success": true,
}

// ClassifyFailure maps a raw error string onto one of the four codes.
// It returns "" when the input carries no failure (success or empty).
func ClassifyFailure(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if successReasons[s] {
		return ""
	}
	for _, m := range authFailureMarkers {
		if strings.Contains(s, m) {
			return FailureAuthFailed
		}
	}
	for _, m := range timeoutFailureMarkers {
		if strings.Contains(s, m) {
			return FailureTimeout
		}
	}
	for _, m := range offlineFailureMarkers {
		if strings.Contains(s, m) {
			return FailureOffline
		}
	}
	return FailureCollectFailed
}

// FailureReason is ClassifyFailure with the "cannot tell" fallback made
// explicit: a failed round always produces a code.
func FailureReason(raw string) string {
	if c := ClassifyFailure(raw); c != "" {
		return c
	}
	return FailureCollectFailed
}

// FailureReasonForHealth classifies one target health report. A target that
// reports no error is not failing, even if its state string is unfamiliar.
func FailureReasonForHealth(state, lastError string) string {
	if strings.TrimSpace(lastError) == "" {
		return ""
	}
	st := strings.ToLower(strings.TrimSpace(state))
	switch st {
	case "running", "ok", "healthy", "up", "collecting":
		return ""
	}
	return FailureReason(lastError)
}

// ---------------------------------------------------------------------------
// 毛刺过滤
// ---------------------------------------------------------------------------

const (
	spikeShardCount  = 16
	defaultSpikeTTL  = 30 * time.Minute
	defaultSpikeJump = 3.0
	maxSpikeEntries  = 20000
)

// spikeFilter 判定"单点跳变"。
//
// 只做两步，不保存三点窗口：
//
//	上一轮正常、本轮 > 阈值×3   → 可疑，丢弃一次（不进健康度、不告警）
//	下一轮仍超阈值（任何幅度）  → 真异常，正常降级
//
// 为什么不用"连续 3 点确认"：SRS 8.1 #13 要求的只是「单点跳变不产生新告警」，
// 一次可疑判定就够；三点窗口要在热路径上维护每资源每指标的浮点队列，代价
// 与收益不成比例。代价是"真的瞬间坏了又瞬间好了"会被丢一次——但那正是
// 毛刺的定义。
type spikeFilter struct {
	shards [spikeShardCount]spikeShard
	ttl    time.Duration
	jump   float64
}

type spikeShard struct {
	mu sync.Mutex
	m  map[string]spikeEntry
}

type spikeEntry struct {
	value   float64
	at      time.Time
	suspect bool
}

func newSpikeFilter() *spikeFilter {
	f := &spikeFilter{ttl: defaultSpikeTTL, jump: defaultSpikeJump}
	for i := range f.shards {
		f.shards[i].m = make(map[string]spikeEntry)
	}
	return f
}

func (f *spikeFilter) shard(key string) *spikeShard {
	return &f.shards[spikeKeyHash(key)%spikeShardCount]
}

func spikeKeyHash(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

func spikeKey(resourceID uint64, metric string) string {
	buf := make([]byte, 0, 24)
	buf = appendUint(buf, resourceID)
	buf = append(buf, '|')
	return string(append(buf, metric...))
}

func appendUint(b []byte, v uint64) []byte {
	if v == 0 {
		return append(b, '0')
	}
	var tmp [20]byte
	i := len(tmp)
	for v > 0 {
		i--
		tmp[i] = byte('0' + v%10)
		v /= 10
	}
	return append(b, tmp[i:]...)
}

// drop 返回 true 表示本次超阈值读数应被视为毛刺丢弃。
//
// 判定用的是**相对上一轮的跃变倍数**，不是相对阈值的倍数：
//
//	CPU 60% → 95%   1.6 倍，不丢（95% 是真实的高负载）
//	CPU 60% → 1000% 16 倍，丢（传感器抽风）
//
// 两条保守边界，宁可漏过滤也不误杀：
//   - 上一轮已越界：持续恶化不是毛刺
//   - 上一轮为 0：从零起跳可能是真实事件（CO 浓度、队列长度、流量），
//     任何倍数都可能是真的
func (f *spikeFilter) drop(resourceID uint64, metric string, value, threshold float64, now time.Time) bool {
	key := spikeKey(resourceID, metric)
	sh := f.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	prev, ok := sh.m[key]
	if ok && now.Sub(prev.at) > f.ttl {
		ok = false // 上一轮太久了，不能拿来比
	}
	sh.m[key] = spikeEntry{value: value, at: now, suspect: false}

	if !ok {
		return false
	}
	if prev.value > threshold {
		return false
	}
	if prev.value <= 0 {
		return false
	}
	return value > threshold && value > prev.value*f.jump
}

// sweep drops entries that have not been touched for longer than the TTL.
// Called from the status loop, never from the sample hot path.
func (f *spikeFilter) sweep(now time.Time) int {
	removed := 0
	for i := range f.shards {
		sh := &f.shards[i]
		sh.mu.Lock()
		for k, e := range sh.m {
			if now.Sub(e.at) > f.ttl {
				delete(sh.m, k)
				removed++
			}
		}
		sh.mu.Unlock()
	}
	return removed
}

// ---------------------------------------------------------------------------
// 归一与计数
// ---------------------------------------------------------------------------

const maxMeteredResources = 20000

// qualityMeter 是进程内的滚动计量。重启清零，报告里用 window_started_at
// 明示这一点。
//
// 只记"轮数"和"计数"，不记样本值：样本值属于 Prom 存储，这里多存一份既
// 增加内存，又会和真实时序对不上（两套时钟）。
type qualityMeter struct {
	mu        sync.Mutex
	startedAt time.Time
	res       map[uint64]*resourceMeter
	dropped   int64
	spike     *spikeFilter
}

type resourceMeter struct {
	firstSeen     time.Time
	lastSeen      time.Time
	rounds        int64
	clockSkew     int64
	spikes        int64
	lastSkewAlert time.Time
}

func newQualityMeter() *qualityMeter {
	return &qualityMeter{
		startedAt: time.Now(),
		res:       make(map[uint64]*resourceMeter),
		spike:     newSpikeFilter(),
	}
}

func (m *qualityMeter) entry(resourceID uint64, now time.Time) *resourceMeter {
	e := m.res[resourceID]
	if e == nil {
		if len(m.res) >= maxMeteredResources {
			m.dropped++
			return nil
		}
		e = &resourceMeter{firstSeen: now}
		m.res[resourceID] = e
	}
	return e
}

// round 记一次成功的采集轮（一个资源在同一轮里的多条指标算一轮）。
func (m *qualityMeter) round(resourceID uint64, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entry(resourceID, now)
	if e == nil {
		return
	}
	e.rounds++
	e.lastSeen = now
}

// skew 记一次时钟偏差，并返回 true 表示本次应当发 P3（每资源最短 5 分钟一次）。
func (m *qualityMeter) skew(resourceID uint64, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entry(resourceID, now)
	if e == nil {
		return false
	}
	e.clockSkew++
	e.lastSeen = now
	if now.Sub(e.lastSkewAlert) < 5*time.Minute {
		return false
	}
	e.lastSkewAlert = now
	return true
}

func (m *qualityMeter) countSpike(resourceID uint64, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entry(resourceID, now)
	if e == nil {
		return
	}
	e.spikes++
	e.lastSeen = now
}

// snapshot 复制一份读视图。浅拷贝 per-resource 结构体（值类型，无指针）。
func (m *qualityMeter) snapshot() (time.Time, map[uint64]resourceMeter, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[uint64]resourceMeter, len(m.res))
	for k, v := range m.res {
		out[k] = *v
	}
	return m.startedAt, out, m.dropped
}

// ---------------------------------------------------------------------------
// 读模型与用例
// ---------------------------------------------------------------------------

// QualityRow is one (section, resource_type) bucket of GET /collect/quality.
type QualityRow struct {
	SectionCode  string `json:"section_code"`
	ResourceType string `json:"resource_type"`

	Resources int `json:"resources"`
	Degraded  int `json:"degraded"`
	Offline   int `json:"offline"`
	Unknown   int `json:"unknown"`

	// FailureCounts 是当前处于该失败原因的资源数（来自 status_current 快照），
	// 四值互斥、不会相加超过 Resources。
	FailureCounts map[string]int `json:"failure_counts"`

	// 归一后的采集完整度：实际轮数 / 应有轮数。应有轮数按每个 target 的
	// 有效周期（spec 覆盖优先于 profile）累计。
	ExpectedRounds  int64   `json:"expected_rounds"`
	ActualRounds    int64   `json:"actual_rounds"`
	CompletenessPct float64 `json:"completeness_pct"`

	ClockSkew    int64 `json:"clock_skew"`
	SpikeDropped int64 `json:"spike_dropped"`
}

// QualityReport is the whole payload.
type QualityReport struct {
	WindowSeconds   int          `json:"window_seconds"`
	WindowStartedAt time.Time    `json:"window_started_at"`
	Rows            []QualityRow `json:"rows"`
	Totals          QualityRow   `json:"totals"`
	Notes           []string     `json:"notes,omitempty"`
}

// CollectQuality builds the FR-206 report.
//
// 三段数据来源，刻意分开：
//   - 资源与失败分布：status_current 快照（持久，重启不丢）
//   - 完整度：collect_targets 的有效周期 × 计量窗口（持久结构 + 进程计数）
//   - 时钟偏差/毛刺：进程内计数（重启清零，Notes 里声明）
func (s *Service) CollectQuality(ctx context.Context, sectionCode, resourceType string) (*QualityReport, error) {
	windowStart, meters, dropped := s.quality.snapshot()
	now := time.Now()
	windowSeconds := int(now.Sub(windowStart).Seconds())
	if windowSeconds < 1 {
		windowSeconds = 1
	}

	snap, err := s.dep.Status.QualitySnapshot(ctx, sectionCode, resourceType)
	if err != nil {
		return nil, err
	}

	// resource → (section, type) 与 target 周期。target 数量是运维规模
	// （千级），读路径一次全取可接受；不做缓存是为了让新加的设备立刻出现在
	// 报表里。
	resMeta, intervals, err := s.qualityResourceIndex(ctx, sectionCode, resourceType)
	if err != nil {
		return nil, err
	}

	byKey := map[string]*QualityRow{}
	rowOf := func(section, rtype string) *QualityRow {
		k := section + "\x00" + rtype
		r := byKey[k]
		if r == nil {
			r = &QualityRow{
				SectionCode:   section,
				ResourceType:  rtype,
				FailureCounts: map[string]int{},
			}
			for _, code := range failureReasonOrder {
				r.FailureCounts[code] = 0
			}
			byKey[k] = r
		}
		return r
	}

	for _, sr := range snap {
		r := rowOf(sr.SectionCode, sr.ResourceType)
		r.Resources += sr.Resources
		r.Degraded += sr.Degraded
		r.Offline += sr.Offline
		r.Unknown += sr.UnknownCount
		r.FailureCounts[FailureOffline] += sr.ReasonOffline
		r.FailureCounts[FailureCollectFailed] += sr.ReasonCollectFailed
		r.FailureCounts[FailureTimeout] += sr.ReasonTimeout
		r.FailureCounts[FailureAuthFailed] += sr.ReasonAuthFailed
	}

	// 归一：每个真的收到过样本的资源，其应有轮数 = 窗口 / 有效周期。
	// 没见过样本的资源不参与归一（否则新增设备一上线就把完整度拉低）。
	for rid, meter := range meters {
		meta, ok := resMeta[rid]
		if !ok {
			continue
		}
		r := rowOf(meta.sectionCode, meta.resourceType)
		interval := intervals[rid]
		if interval <= 0 {
			interval = s.cfg.DefaultIntervalSeconds
		}
		expected := int64(windowSeconds) / int64(interval)
		if expected < 1 {
			expected = 1
		}
		r.ExpectedRounds += expected
		if meter.rounds > expected {
			r.ActualRounds += expected // 超出部分不计，完整度封顶 100%
		} else {
			r.ActualRounds += meter.rounds
		}
		r.ClockSkew += meter.clockSkew
		r.SpikeDropped += meter.spikes
	}

	rows := make([]QualityRow, 0, len(byKey))
	totals := QualityRow{FailureCounts: map[string]int{}}
	for _, code := range failureReasonOrder {
		totals.FailureCounts[code] = 0
	}
	for _, r := range byKey {
		if r.ExpectedRounds > 0 {
			r.CompletenessPct = round2(float64(r.ActualRounds) * 100 / float64(r.ExpectedRounds))
		}
		rows = append(rows, *r)

		totals.Resources += r.Resources
		totals.Degraded += r.Degraded
		totals.Offline += r.Offline
		totals.Unknown += r.Unknown
		totals.ExpectedRounds += r.ExpectedRounds
		totals.ActualRounds += r.ActualRounds
		totals.ClockSkew += r.ClockSkew
		totals.SpikeDropped += r.SpikeDropped
		for _, code := range failureReasonOrder {
			totals.FailureCounts[code] += r.FailureCounts[code]
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].SectionCode != rows[j].SectionCode {
			return rows[i].SectionCode < rows[j].SectionCode
		}
		return rows[i].ResourceType < rows[j].ResourceType
	})
	if totals.ExpectedRounds > 0 {
		totals.CompletenessPct = round2(float64(totals.ActualRounds) * 100 / float64(totals.ExpectedRounds))
	}

	notes := []string{
		"完整度、时钟偏差与毛刺计数是进程内滚动量，重启清零，不是历史统计。",
		"应有轮数按每个 target 的有效采集周期累计（spec 覆盖优先于 profile）。",
	}
	if dropped > 0 {
		notes = append(notes, "计量条目已达上限，部分资源的轮次未计入。")
	}

	return &QualityReport{
		WindowSeconds:   windowSeconds,
		WindowStartedAt: windowStart.UTC(),
		Rows:            rows,
		Totals:          totals,
		Notes:           notes,
	}, nil
}

type resourceMeta struct {
	sectionCode  string
	resourceType string
}

// qualityResourceIndex builds resource→(section,type) and resource→interval.
// 只取分析需要的列：翻页拿全表的 ListResources 太重，这里用 targets 反查。
func (s *Service) qualityResourceIndex(ctx context.Context, sectionCode, resourceType string) (map[uint64]resourceMeta, map[uint64]int, error) {
	meta := map[uint64]resourceMeta{}
	intervals := map[uint64]int{}

	// profile → interval
	profileInterval := map[uint64]int{}
	pPage := Page{Page: 1, PageSize: 200}
	for {
		profiles, total, err := s.dep.Collect.ListProfiles(ctx, pPage, "", "")
		if err != nil {
			return nil, nil, err
		}
		for _, p := range profiles {
			profileInterval[p.ID] = p.IntervalSeconds
		}
		if int64(pPage.Page*pPage.PageSize) >= total || len(profiles) == 0 {
			break
		}
		pPage.Page++
		if pPage.Page > 50 {
			break
		}
	}

	const targetPageSize = 500
	const maxTargetPages = 20
	tPage := Page{Page: 1, PageSize: targetPageSize}
	for {
		targets, total, err := s.dep.Collect.ListTargets(ctx, tPage, nil, "", nil, "")
		if err != nil {
			return nil, nil, err
		}
		for _, t := range targets {
			if t.ResourceID == nil || *t.ResourceID == 0 {
				continue
			}
			rid := *t.ResourceID
			interval := profileInterval[t.ProfileID]
			if iv := specIntervalSeconds(t.SpecOverrideJSON); iv > 0 {
				interval = iv
			}
			if interval > 0 {
				intervals[rid] = interval
			}
		}
		if int64(tPage.Page*tPage.PageSize) >= total || len(targets) == 0 {
			break
		}
		tPage.Page++
		if tPage.Page > maxTargetPages {
			break
		}
	}

	// section/type 从资源行取。只取命中的 id，避免全表扫描。
	ids := make([]uint64, 0, len(intervals))
	for rid := range intervals {
		ids = append(ids, rid)
	}
	if len(ids) == 0 {
		return meta, intervals, nil
	}
	const chunk = 500
	for i := 0; i < len(ids); i += chunk {
		end := i + chunk
		if end > len(ids) {
			end = len(ids)
		}
		rows, _, err := s.dep.Resources.ListResources(ctx, ResourceQuery{
			Page: Page{Page: 1, PageSize: chunk}, IDs: ids[i:end],
		})
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			if sectionCode != "" && r.SectionCode != sectionCode {
				continue
			}
			if resourceType != "" && r.ResourceType != resourceType {
				continue
			}
			meta[r.ID] = resourceMeta{sectionCode: r.SectionCode, resourceType: r.ResourceType}
		}
	}
	return meta, intervals, nil
}

// specIntervalSeconds reads interval_seconds out of a target spec override
// without pulling in a JSON schema: the only key this path cares about.
func specIntervalSeconds(spec string) int {
	if spec == "" {
		return 0
	}
	const key = `"interval_seconds"`
	i := strings.Index(spec, key)
	if i < 0 {
		return 0
	}
	rest := spec[i+len(key):]
	colon := strings.Index(rest, ":")
	if colon < 0 {
		return 0
	}
	rest = strings.TrimSpace(rest[colon+1:])
	n := 0
	seen := false
	for _, c := range rest {
		if c < '0' || c > '9' {
			if !seen {
				return 0
			}
			break
		}
		seen = true
		n = n*10 + int(c-'0')
		if n > 86400 {
			return 0
		}
	}
	return n
}

// sweepQualityMeters is called from the status loop; it keeps the process
// maps bounded on a long-running manager.
func (s *Service) sweepQualityMeters(now time.Time) {
	if s.quality == nil {
		return
	}
	s.quality.spike.sweep(now)
}

// ---------------------------------------------------------------------------
// 时钟偏差（FR-206）
// ---------------------------------------------------------------------------

// 时钟偏差阈值：样本时间与平台时钟相差超过 1 分钟就报。
//
// 为什么是 1 分钟而不是 5 秒：经 NTP 后的 Windows/嵌入式设备仍有秒级抖动，
// 5 秒会让一半设备常驻告警；而 1 分钟的偏差已经足以让「故障发生在 10:00
// 还是 10:02」这类排障判断出错——这正是本项要防的错误，不是精度竞赛。
//
// 不进 Config 的理由：S1 没有任何运营入口能改它，加一个没人改的配置项只是
// 把常量藏到 env 里。真有现场要求时再走 Config(见 T-15 的做法)。
const clockSkewThreshold = time.Minute

const clockSkewRuleKey = "mechops_clock_skew"

// raiseClockSkewAlert 为一次超阈偏差开 P3。
//
// 只开不关：偏差是持续状态而不是一次事件，代码侧没有"时钟已校准"的信号
// （样本只带时间戳，不带设备的 NTP 状态）。自动 resolve 需要猜，猜错就是
// "告警已经关了但数据仍然是歪的"。由人确认关闭。
func (s *Service) raiseClockSkewAlert(ctx context.Context, resourceID uint64, skew time.Duration, now time.Time) {
	if s.dep.Alerts == nil {
		return
	}
	level := "P3"
	title := "采集时钟偏差"
	if resource, err := s.dep.Resources.GetResource(ctx, resourceID); err == nil && resource != nil && resource.Name != "" {
		title = "采集时钟偏差：" + resource.Name
	}
	writes, err := s.dep.Alerts.UpsertIncidents(ctx, []*IncidentUpsert{{
		DedupeKey:   DedupeKey(clockSkewRuleKey, resourceID),
		RuleKey:     clockSkewRuleKey,
		RuleName:    "采集时钟偏差（P3）",
		Severity:    mechops.SeverityForLevel(level),
		LevelCode:   level,
		ResourceID:  resourceID,
		Title:       title,
		Summary:     fmt.Sprintf("样本时间与平台时钟相差 %d 秒，超过 %d 秒阈值", int(skew.Seconds()), int(clockSkewThreshold.Seconds())),
		LabelsJSON:  hitLabels(resourceID, level),
		Annotations: "{}",
		FiredAt:     now,
	}})
	if err != nil {
		s.log.Warn("mechops: clock skew alert upsert failed", "resource", resourceID, "err", err)
		return
	}
	for _, w := range writes {
		if w.Created || w.Reopened {
			s.appendSystemEvent(ctx, w.Row, "firing")
		}
	}
}
