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
//  2. **时钟偏差**：样本 Ts 与本地时钟差 >1s **连续 3 次** → P3。偏差不修
//     数据，只报——改时间戳等于替设备撒谎，历史曲线会凭空出现"提前发生的
//     故障"。
//  3. **毛刺过滤**：量程 + 滑动中位数（见 spikeFilter）。单点跳变不进健康度。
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
	// spikeWindowPoints 是滑动中位数窗口的点数。
	//
	// 5 点：少于 3 点算不出有意义的中位数（中位数要"多数点在中间"，2 点退化
	// 成均值），而超过 5 点会让"设备刚刚真的开始过载"被前史拖住 —— 一个
	// 20 点的窗口在 60→95 之后要 10 拍才认这个新基线，那段时间里所有真实的
	// 高负载读数都会被当成毛刺丢掉。5 是"够稳"与"跟得上"之间的折中。
	spikeWindowPoints = 5
	// spikeMinMedianPoints 是算滑动中位数所需的最少点数。
	spikeMinMedianPoints = 3
)

// spikeFilter 判定"单点跳变"（PRD FR-206 口径：量程 + 滑动中位数）。
//
// 两步，顺序即优先级：
//
//	① **量程**：读数落到该指标的物理量程之外（CPU 400%、温度 -200℃）→ 丢。
//	   量程之外的值不可能是真的，与历史无关，所以这一步不看任何窗口。
//	② **滑动中位数**：窗口内最近 5 个**已接受**读数的中位数是基线，本轮同时
//	   > 阈值 且 > 基线×3 → 丢。
//
// 为什么用中位数而不是上一轮的值：上一轮的值本身可能就是那一次毛刺 ——
// 60 → 1000 → 90 这条序列里，如果拿"上一轮"当基线，第二个点会被丢（对），
// 但 60 → 95 → 1000 里 1000 会被拿去跟在 95 后面比（对）；反过来
// 60 → 1000 → 1000 里第一次 1000 被丢、第二次就变成"上一轮已越界 → 持续恶化
// → 不丢"，一次抽风的传感器会被读成真的过载。中位数在 5 点窗口里对单个
// 异常点免疫，不会把噪声变成新基线。
//
// 量程从哪来：closed 的 metricRanges 表（与 metricThreshold 同一份"代码里的
// 指标字典"）。**不从 spec_json / props_json 的 range_min/max 现读** ——
// 这是样本热路径，一次 DB 往返会把 p99 绑在台账表上；而且量程的权威定义就
// 在指标字典里（seedMetricDefs 的 metrics）。要接设备级量程时，在 metricRanges
// 上加 override 入口，不要在这里加 I/O。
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
	at     time.Time
	window []float64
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

// metricRanges 是各指标的量程（闭区间）。超出即"不可能读数"。
//
// 与 metricThreshold 同一份字典：量程和告警阈值都是"这个指标是什么"的一部分，
// 拆成两处常量迟早会分叉（T-17 已经为阈值写过同一条论证）。
//
// 未登记量程的指标不做这步判定（宁可漏过滤，也不要凭猜测把真读数丢掉）——
// 未知指标本来就会被 observe() 忽略，它的读数不会影响健康度。
var metricRanges = map[string][2]float64{
	"cpu_usage_pct":           {0, 100},
	"mem_usage_pct":           {0, 100},
	"disk_used_pct":           {0, 100},
	"stream_success_rate":     {0, 100},
	"error_rate":              {0, 100},
	"http_error_rate":         {0, 100},
	"temperature_c":           {-40, 125},
	"co_ppm":                  {0, 5000},
	"queue_depth":             {0, 1_000_000},
	"replication_lag_seconds": {0, 86400},
	"p95_latency_ms":          {0, 600000},
}

// metricRange returns the declared physical range of one metric.
func metricRange(metric string) (lo, hi float64, ok bool) {
	r, ok := metricRanges[metric]
	if !ok {
		return 0, 0, false
	}
	return r[0], r[1], true
}

// drop 返回 true 表示本次读数应被视为毛刺丢弃（物理量程之外，或超阈值的
// 相对跳变）。
//
// 调用点必须对**每个有阈值的读数**都调用它（见 sample_uc.go 的 spikeDropped），
// 因为滑动中位数窗口只在 drop() 内追加 —— 只喂超阈值读数会让基线永远攒不出来。
//
// 判定顺序（改之前先读上面的类型注释）：
//
//	量程外                     → 丢（不看历史）
//	窗口够 3 点 && 中位数 > 0  → 本轮 > 阈值 且 > 中位数×3 才丢
//	窗口不足 3 点              → 退化成"跟上一次已接受读数比"（老口径）
//	基线已越界 / 基线为 0      → 不丢（持续恶化 / 从零起跳都可能是真的）
func (f *spikeFilter) drop(resourceID uint64, metric string, value, threshold float64, now time.Time) bool {
	key := spikeKey(resourceID, metric)
	sh := f.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	entry, ok := sh.m[key]
	if ok && now.Sub(entry.at) > f.ttl {
		// 上一轮太久了：窗口不能当基线（与改动前的 TTL 语义一致）。
		entry, ok = spikeEntry{}, false
	}

	// ① 量程：物理上不可能的值。不更新窗口 —— 抽风的读数不该变成新基线。
	if lo, hi, has := metricRange(metric); has && (value < lo || value > hi) {
		sh.m[key] = entry
		return true
	}

	// ② 滑动中位数 / 单点相对跃变。
	dropped := false
	baseline := 0.0
	haveBaseline := false
	if ok && len(entry.window) >= spikeMinMedianPoints {
		baseline = medianOf(entry.window)
		haveBaseline = baseline > 0
	} else if ok && len(entry.window) > 0 {
		baseline = entry.window[len(entry.window)-1]
		haveBaseline = baseline > 0
	}
	if haveBaseline && baseline <= threshold && value > threshold && value > baseline*f.jump {
		dropped = true
	}

	if !dropped {
		entry.window = append(entry.window, value)
		if len(entry.window) > spikeWindowPoints {
			entry.window = entry.window[len(entry.window)-spikeWindowPoints:]
		}
	}
	entry.at = now
	sh.m[key] = entry
	return dropped
}

// medianOf returns the median of a non-empty slice without mutating it.
func medianOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := make([]float64, len(values))
	copy(cp, values)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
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
	// skewStreak / lastSkewAt 是「连续 3 次超阈」的计数器（FR-206）。
	//
	// 它们是**进程内**状态，与其它滚动量一样重启清零（Notes 里已声明）。
	// 为什么不是"3 次都记在同一个桶里就开单"：样本会丢、轮次会缺，把"三次"
	// 理解成"三次互不相干的事件"会让一台只在网络抖动时偶发偏差的设备也开 P3。
	skewStreak int
	lastSkewAt time.Time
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

// skew 记一次时钟偏差，并返回 true 表示本次应当发 P3。
//
// PRD FR-206 原文：「时钟偏差 >1s 连续 3 次 → P3」。所以判定有两级：
//
//	① 连续计数：本次偏差与上一次的间隔不超过 skewStreakWindow 才算"连续"，
//	   超过就重新从一开始数。为什么用时间而不是"下一次调用"：样本会丢、采集
//	   轮次会缺，一台偶尔歪一下的设备与一台持续歪着的设备必须在数据上可分。
//	② 连续到 3 次才开单，开完之后同一资源 5 分钟内不再重复开（节流）——
//	   节流与"连续 3 次"是两件事：前者防的是"一台时钟歪掉的设备每 5 秒报一次
//	   会淹掉告警列表"，后者是"什么时候第一次开单"。
func (m *qualityMeter) skew(resourceID uint64, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entry(resourceID, now)
	if e == nil {
		return false
	}
	e.clockSkew++
	e.lastSeen = now
	if e.lastSkewAt.IsZero() || now.Sub(e.lastSkewAt) > clockSkewStreakWindow {
		e.skewStreak = 0
	}
	e.lastSkewAt = now
	e.skewStreak++
	if e.skewStreak < clockSkewConfirmCount {
		return false
	}
	if now.Sub(e.lastSkewAlert) < clockSkewAlertThrottle {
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

	// FailureCounts 是当前处于该失败原因的资源数，四值互斥、不会相加超过
	// Resources。
	//
	// B5-Q2 口径（产品裁定 v1.2 §11.1.5.1）：**单位是资源**，
	// 每个资源按「已启用 target 的最近失败原因」归约成**一个** code
	// （归约规则见 targetFailureRank / betterFailure），再按 (section, type) 求和。
	// 不再是 status_current.reason_code 的分桶 —— 那个词表是
	// offline_timeout / sample_timeout / health_degraded / debounce_wait /
	// event_*，与四值失败原因**永不相交**，这条 SQL 之前恒为 0。
	//
	// 参与统计的集合 = 窗口内 actual_rounds > 0 且落在该 (section, type) 的
	// 资源（与完整度同一批，见 CollectQuality 的 meters 循环）。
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
//   - 资源与状态分布：status_current 快照（持久，重启不丢）
//   - 完整度与失败原因：collect_targets 的有效周期 / 已启用 target 的最近失败
//     原因（持久结构 + 进程计数）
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

	// resource → (section, type)、target 周期与每资源的失败原因归约。
	// target 数量是运维规模（千级），读路径一次全取可接受；不做缓存是为了让
	// 新加的设备立刻出现在报表里。
	resMeta, intervals, failureReasons, err := s.qualityResourceIndex(ctx, sectionCode, resourceType)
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
		// B5-Q2：失败原因按资源计一次（一个资源只能进一个桶，Σ ≤ 参与统计的
		// 资源数）。`meter.rounds > 0` 是"该资源在窗口内真的有样本"——
		// 没有样本的资源不进这个集合（否则重启后/停产设备的旧失败原因会一直挂在
		// 报表上，且与"完整度只算有样本的资源"这条口径不一致）。
		if reason, has := failureReasons[rid]; has && meter.rounds > 0 {
			r.FailureCounts[reason] += 1
		}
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
		"失败原因计数：每个资源取「已启用 target 中 last_collect_at 最新」的那个失败原因（并列按 auth_failed > timeout > offline > collect_failed），一个资源只进一个桶；参与统计的资源是窗口内有样本的那批（与完整度同源）。",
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

// targetFailureRank 是「多个 target 的失败原因并列时取哪个」的优先级
// （产品裁定 v1.2 §11.1.5.1）：auth_failed > timeout > offline > collect_failed。
//
// 为什么 auth 最高：凭证错误会让**所有**轮次失败、重试多少次都不会好，运维该去
// 改密码而不是查链路 —— 与 ClassifyFailure 里"auth 先于 timeout"同一条理由。
//
// 返回 -1 表示该原因不在四值闭集里（脏数据）：不参与归约，绝不让它冒出一个
// failure_counts 里不存在的键（那会打破"四值互斥"与 QA 的逐值自洽校验）。
func targetFailureRank(reason string) int {
	switch reason {
	case FailureAuthFailed:
		return 0
	case FailureTimeout:
		return 1
	case FailureOffline:
		return 2
	case FailureCollectFailed:
		return 3
	}
	return -1
}

// failurePick 是"该资源目前最该报的那个失败原因"的候选。
type failurePick struct {
	reason string
	at     time.Time // target 的 last_collect_at；零值 = 没有采集过
	rank   int
}

// betterFailure 报告 cand 是否应当替换 cur。
//
// 先比 last_collect_at（新的赢；零值视为最旧），时间相同（含都为零值）才比
// 优先级。两条必须都有明确的确定答案，否则同一份数据在两次读里可能选出不同的
// 原因 —— QA 的"逐值相等"自洽校验就会随机失败。
func betterFailure(cand, cur failurePick) bool {
	if cur.reason == "" {
		return true
	}
	if cand.at.After(cur.at) {
		return true
	}
	if cand.at.Before(cur.at) {
		return false
	}
	return cand.rank < cur.rank
}

// reduceFailureReasons 把「每个资源一条候选」折成 resource→code。
//
// 单独抽出来是为了能直接单测：归约规则是产品裁定写死的一张表（先看最新时间、
// 并列看优先级、disabled/空值不参与），藏在 SQL 或循环里就只能端到端猜。
func reduceFailureReasons(picks map[uint64]failurePick) map[uint64]string {
	out := make(map[uint64]string, len(picks))
	for rid, p := range picks {
		if p.reason == "" {
			continue
		}
		out[rid] = p.reason
	}
	return out
}

// qualityResourceIndex builds resource→(section,type) and resource→interval.
// 只取分析需要的列：翻页拿全表的 ListResources 太重，这里用 targets 反查。
//
// 同时产出 resource→失败原因（B5-Q2）：用的就是同一次 ListTargets 的遍历，
// 不额外多打一次表。
func (s *Service) qualityResourceIndex(ctx context.Context, sectionCode, resourceType string) (map[uint64]resourceMeta, map[uint64]int, map[uint64]string, error) {
	meta := map[uint64]resourceMeta{}
	intervals := map[uint64]int{}
	picks := map[uint64]failurePick{}

	// profile → interval
	profileInterval := map[uint64]int{}
	pPage := Page{Page: 1, PageSize: 200}
	for {
		profiles, total, err := s.dep.Collect.ListProfiles(ctx, pPage, "", "")
		if err != nil {
			return nil, nil, nil, err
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
			return nil, nil, nil, err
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
			// B5-Q2：失败原因归约（产品裁定 v1.2 §11.1.5.1）。
			// 只有**已启用**的 target 参与 —— 停用的 target 停在停用那一刻的原因，
			// 把它算进"当前失败"会让一台已经停采的设备永远挂在失败列上。
			// ListTargets 已经排除了软删行（delete_marker = 0）。
			if !t.Enabled {
				continue
			}
			rank := targetFailureRank(t.LastFailureReason)
			if rank < 0 {
				continue // 空值或不认识的取值：不参与归约
			}
			cand := failurePick{reason: t.LastFailureReason, rank: rank}
			if t.LastCollectAt != nil {
				cand.at = *t.LastCollectAt
			}
			if cur, has := picks[rid]; !has || betterFailure(cand, cur) {
				picks[rid] = cand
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
		return meta, intervals, reduceFailureReasons(picks), nil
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
			return nil, nil, nil, err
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
	return meta, intervals, reduceFailureReasons(picks), nil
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

// 时钟偏差阈值：样本时间与平台时钟相差超过 **1 秒** 就记一次偏差。
//
// 口径来自 PRD FR-206 原文「时钟偏差 >1s 连续 3 次 → P3」。此前的实现是
// 1 分钟且不做连续计数（QA 验收缺陷 P1-6），于是 1~60 秒的偏差区间**永远不会
// 触发** —— 而那正是最需要它的一段：NTP 没跑起来的设备通常偏差几十秒，
// 「故障发生在 10:00 还是 10:02」的排障判断就错在这一段上。
//
// 单次超过 1 秒不开单，靠的是下面 clockSkewConfirmCount 的连续 3 次确认，
// 而不是把阈值抬高。这两件事别搞混：抬高阈值会永久放过 1~60 秒的偏差；
// 连续计数只是要求它稳定存在。
//
// 不进 Config 的理由：S1 没有任何运营入口能改它，加一个没人改的配置项只是
// 把常量藏到 env 里。真有现场要求时再走 Config(见 T-15 的做法)。
const clockSkewThreshold = time.Second

// clockSkewConfirmCount 是开 P3 需要的连续超阈次数（PRD 原文：连续 3 次）。
const clockSkewConfirmCount = 3

// clockSkewStreakWindow 是"连续"的判定窗口：两次超阈偏差的间隔超过它，
// 连续计数重新从 0 开始。
//
// 5 分钟：T2 档是 5 秒一轮、T1 是 15~60 秒、T0 是 300 秒，取最长的一档
// （300s）作为允许的最大间隔 —— 一台按 T0 采集的设备，相邻两轮本来就可能
// 差 5 分钟，窗口比它小会把"持续偏差"读成"偶发了一次"。
const clockSkewStreakWindow = 5 * time.Minute

// clockSkewAlertThrottle 是同一资源的 P3 节流窗口（同 dedupe key 会更新既有
// incident，不会新建一行；节流的是 upsert 次数）。
const clockSkewAlertThrottle = 5 * time.Minute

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
