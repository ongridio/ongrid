package mechops

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// fakes — embed the port and implement only what FR-206 touches
// ---------------------------------------------------------------------------

type qualityStatusFake struct {
	StatusRepo
	rows []QualitySnapshotRow
}

func (f *qualityStatusFake) QualitySnapshot(_ context.Context, sectionCode, resourceType string) ([]QualitySnapshotRow, error) {
	out := make([]QualitySnapshotRow, 0, len(f.rows))
	for _, r := range f.rows {
		if sectionCode != "" && r.SectionCode != sectionCode {
			continue
		}
		if resourceType != "" && r.ResourceType != resourceType {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

type qualityCollectFake struct {
	CollectRepo
	profiles []*mechops.CollectProfile
	targets  []*mechops.CollectTarget
}

func (f *qualityCollectFake) ListProfiles(_ context.Context, p Page, _, _ string) ([]*mechops.CollectProfile, int64, error) {
	return f.profiles, int64(len(f.profiles)), nil
}

func (f *qualityCollectFake) ListTargets(_ context.Context, p Page, _ *uint64, _ string, _ *uint64, _ string) ([]*mechops.CollectTarget, int64, error) {
	return f.targets, int64(len(f.targets)), nil
}

type qualityResourceFake struct {
	ResourceRepo
	rows []*mechops.Resource
}

func (f *qualityResourceFake) GetResourceByCode(_ context.Context, code string) (*mechops.Resource, error) {
	for _, r := range f.rows {
		if r.ResourceCode == code {
			return r, nil
		}
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

func (f *qualityResourceFake) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	for _, r := range f.rows {
		if r.ID == id {
			return r, nil
		}
	}
	return nil, nil
}

func (f *qualityResourceFake) ListResources(_ context.Context, q ResourceQuery) ([]*mechops.Resource, int64, error) {
	if len(q.IDs) == 0 {
		return f.rows, int64(len(f.rows)), nil
	}
	want := map[uint64]bool{}
	for _, id := range q.IDs {
		want[id] = true
	}
	out := make([]*mechops.Resource, 0, len(q.IDs))
	for _, r := range f.rows {
		if want[r.ID] {
			out = append(out, r)
		}
	}
	return out, int64(len(out)), nil
}

type qualityAlertFake struct {
	AlertRepo
	calls     int
	dedupeKey string
	level     string
}

func (f *qualityAlertFake) UpsertIncidents(_ context.Context, batch []*IncidentUpsert) ([]*IncidentWrite, error) {
	f.calls++
	out := make([]*IncidentWrite, 0, len(batch))
	for _, b := range batch {
		f.dedupeKey = b.DedupeKey
		f.level = b.LevelCode
		// Created stays false: appendSystemEvent is not what this test observes,
		// and keeping it out avoids stub-ing the event log port.
		out = append(out, &IncidentWrite{Row: &IncidentRow{DedupeKey: b.DedupeKey}})
	}
	return out, nil
}

func newQualityService(t *testing.T, status StatusRepo, collect CollectRepo, res ResourceRepo, alerts AlertRepo) *Service {
	t.Helper()
	return New(Options{
		Config:    Config{Enabled: true, DefaultIntervalSeconds: 60},
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Status:    status,
		Collect:   collect,
		Resources: res,
		Alerts:    alerts,
	})
}

// ---------------------------------------------------------------------------
// 四值
// ---------------------------------------------------------------------------

func TestClassifyFailureKeepsFourValuesApart(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty is not a failure", "", ""},
		{"success marker", "sample_ok", ""},

		// 认证优先于超时：凭证错误常伴随 i/o timeout 文案，若被算成超时，
		// 运维会去查链路而不是查密码。
		{"auth beats timeout", "authentication failed: i/o timeout", FailureAuthFailed},
		{"snmp authorizationError", "snmp: authorizationError", FailureAuthFailed},
		{"http 401", "collect failed: status 401", FailureAuthFailed},

		{"plain timeout", "dial tcp 10.0.0.9:161: i/o timeout", FailureTimeout},
		{"context deadline", "context deadline exceeded", FailureTimeout},

		{"connection refused is offline", "dial tcp 10.0.0.9:161: connect: connection refused", FailureOffline},
		{"unreachable is offline", "network is unreachable", FailureOffline},
		{"device offline", "device offline since 10:02", FailureOffline},

		// 认不出来的错误归 collect_failed，绝不归 offline：把未知算成离线
		// 会让离线率虚高，而离线率是最需要准确的指标。
		{"unknown stays collect_failed", "unexpected end of snmp payload", FailureCollectFailed},
		{"bare error", "ERROR", FailureCollectFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyFailure(tc.raw); got != tc.want {
				t.Fatalf("ClassifyFailure(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFailureReasonForHealthIgnoresHealthyState(t *testing.T) {
	if got := FailureReasonForHealth("running", "stale error from last week"); got != "" {
		t.Fatalf("a healthy target must not report a failure, got %q", got)
	}
	if got := FailureReasonForHealth("failed", "connection refused"); got != FailureOffline {
		t.Fatalf("got %q, want offline", got)
	}
	if got := FailureReasonForHealth("failed", ""); got != "" {
		t.Fatalf("no error text means no code, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// 毛刺
// ---------------------------------------------------------------------------

func TestSpikeFilterDropsOnlyRelativeJumps(t *testing.T) {
	f := newSpikeFilter()
	now := time.Now()
	const threshold = 85 // cpu_usage_pct

	// 60 → 95：1.6 倍，是真实的高负载，不能丢。
	if f.drop(1, "cpu_usage_pct", 60, threshold, now) {
		t.Fatal("first reading must never be dropped")
	}
	if f.drop(1, "cpu_usage_pct", 95, threshold, now.Add(5*time.Second)) {
		t.Fatal("60→95 is a real load spike, not a glitch")
	}

	// 60 → 1000：16 倍且超出量程（CPU 0~100），传感器抽风，丢掉。
	if f.drop(2, "cpu_usage_pct", 60, threshold, now) {
		t.Fatal("first reading must never be dropped")
	}
	if !f.drop(2, "cpu_usage_pct", 1000, threshold, now.Add(5*time.Second)) {
		t.Fatal("60→1000 must be dropped as a glitch")
	}

	// 持续恶化：基线（上一轮）已越界，本轮再跳也不算毛刺。
	if f.drop(3, "cpu_usage_pct", 90, threshold, now) {
		t.Fatal("first reading must never be dropped")
	}
	if f.drop(3, "cpu_usage_pct", 98, threshold, now.Add(5*time.Second)) {
		t.Fatal("already-over-threshold baseline means sustained failure")
	}

	// 从 0 起跳：CO 浓度这类指标从零跳到高值是真实事件，不敢丢。
	if f.drop(4, "co_ppm", 0, 150, now) {
		t.Fatal("first reading must never be dropped")
	}
	if f.drop(4, "co_ppm", 900, 150, now.Add(5*time.Second)) {
		t.Fatal("zero→high may be real (smoke), must not be dropped")
	}
}

// TestSpikeFilterRejectsOutOfRangeReadings 是 PRD「量程」那一半：
// 物理上不可能的读数与历史无关，一律丢（连窗口都不进）。
func TestSpikeFilterRejectsOutOfRangeReadings(t *testing.T) {
	f := newSpikeFilter()
	now := time.Now()

	// cpu_usage_pct 的量程是 0~100：400% 不可能。
	// 即便基线已经越界（90），400 也要被丢 —— 量程判定先于中位数判定。
	if f.drop(1, "cpu_usage_pct", 90, 85, now) {
		t.Fatal("first reading must never be dropped")
	}
	if !f.drop(1, "cpu_usage_pct", 400, 85, now.Add(5*time.Second)) {
		t.Fatal("400% CPU is outside the 0..100 range and must be dropped")
	}
	// 负值同理（cpu 不可能为负）。
	if !f.drop(1, "cpu_usage_pct", -1, 85, now.Add(10*time.Second)) {
		t.Fatal("negative CPU is outside the 0..100 range and must be dropped")
	}
	// 温度的量程是 -40~125℃。
	if f.drop(2, "temperature_c", 25, 30, now) {
		t.Fatal("first reading must never be dropped")
	}
	if !f.drop(2, "temperature_c", 999, 30, now.Add(5*time.Second)) {
		t.Fatal("999℃ is outside the -40..125 range and must be dropped")
	}
	if f.drop(2, "temperature_c", 35, 30, now.Add(10*time.Second)) {
		t.Fatal("35℃ is inside the range and only 1.4x the baseline: must not be dropped")
	}
}

// TestSpikeFilterUsesSlidingMedianBaseline 是 PRD「滑动中位数」那一半。
//
// 窗口里的 5 个已接受读数构成基线：单个异常点不该把基线带偏，而"跨过一个
// 稳定基线的大跳"必须被丢掉。
func TestSpikeFilterUsesSlidingMedianBaseline(t *testing.T) {
	f := newSpikeFilter()
	now := time.Now()
	const threshold = 85

	// 先攒 5 个平稳点（都在阈值以下，逐点都不该被丢）。
	base := []float64{20, 21, 20, 22, 21}
	for i, v := range base {
		if f.drop(7, "cpu_usage_pct", v, threshold, now.Add(time.Duration(i)*5*time.Second)) {
			t.Fatalf("平稳点 %v 被丢", v)
		}
	}
	// 中位数 = 21 → 95 > 85 且 > 21×3 = 63 → 判毛刺。
	if !f.drop(7, "cpu_usage_pct", 95, threshold, now.Add(30*time.Second)) {
		t.Fatal("越过平稳基线的 95 必须判毛刺（滑动中位数口径）")
	}
	// 被丢掉的读数不进窗口：基线仍是 21，所以再来一次还是毛刺。
	if !f.drop(7, "cpu_usage_pct", 95, threshold, now.Add(35*time.Second)) {
		t.Fatal("毛刺读数不该成为新基线")
	}
	// 读数回到基线附近 → 正常接受。
	if f.drop(7, "cpu_usage_pct", 22, threshold, now.Add(40*time.Second)) {
		t.Fatal("22 是正常读数")
	}
}

func TestSpikeFilterExpiresStaleEntries(t *testing.T) {
	f := newSpikeFilter()
	now := time.Now()
	f.drop(9, "cpu_usage_pct", 10, 85, now)
	// 隔了 TTL 之后再比就没有意义了：不能拿半小时前的值当基线。
	// 用 90（量程内）而不是 1000：量程外的读数与基线无关，永远会被丢。
	if f.drop(9, "cpu_usage_pct", 90, 85, now.Add(defaultSpikeTTL+time.Minute)) {
		t.Fatal("a stale baseline must not be used to drop a reading")
	}
}

// TestHotPathSpikeGateDropsGlitchAfterNormalReadings 是 **B5-Q1 的回归**
// （47 实测：23×6 之后 120×2 全入库、spike_dropped=0）。
//
// 病灶不在 spikeFilter 里，在**接线**：IngestSamples 过去只在
// `sm.Value > threshold` 时才调用 drop()，而滑动中位数窗口只在 drop() 内
// 追加 —— 于是正常读数永远进不了窗口，中位数那一支判据永不成立，只剩量程
// 那一支还在工作。
//
// 这里的指标选 temperature_c（阈值 30℃、量程 -40..125℃）：120℃ **在量程内**，
// 所以只有"基线攒得起来"这条路径能拦住它 —— 用 cpu_usage_pct 会落入量程分支，
// 测不出这个 bug（120% CPU 落在 0..100 之外，旧代码也会丢）。
func TestHotPathSpikeGateDropsGlitchAfterNormalReadings(t *testing.T) {
	s := newQualityService(t, nil, nil, nil, nil)
	now := time.Now()

	// ① 6 个正常读数（23℃）必须先被接受、并且进窗口当基线。
	for i := 0; i < 6; i++ {
		if s.spikeDropped(77, "temperature_c", 23, now.Add(time.Duration(i)*5*time.Second)) {
			t.Fatalf("正常读数 23℃ 被当成毛刺丢掉（第 %d 次）", i+1)
		}
	}
	// ② 120℃：> 50℃ 阈值?不,> 30℃ 阈值 且 > 中位数 23×3=69 → 判毛刺。
	if !s.spikeDropped(77, "temperature_c", 120, now.Add(35*time.Second)) {
		t.Fatal("23×6 之后的 120℃ 必须判毛刺（滑动中位数口径）—— 否则就是 B5-Q1 复发：" +
			"正常读数没有进窗口，基线攒不出来")
	}
	// ③ 被丢的读数不进窗口：再来一次还是毛刺。
	if !s.spikeDropped(77, "temperature_c", 120, now.Add(40*time.Second)) {
		t.Fatal("毛刺读数不该成为新基线")
	}
	// ④ 毛刺计数要看得见（/collect/quality 的 spike_dropped）。
	_, meters, _ := s.quality.snapshot()
	if got := meters[77].spikes; got != 2 {
		t.Fatalf("spike_dropped = %d, want 2", got)
	}
	// ⑤ 读数回到正常值 → 照常接受。
	if s.spikeDropped(77, "temperature_c", 24, now.Add(45*time.Second)) {
		t.Fatal("24℃ 是正常读数，不该被丢")
	}
}

// TestHotPathSpikeGateKeepsRealJumps 保证"放开调用点"没有把真实跃升也丢掉：
// 60→95 是 1.6 倍，小于 3 倍的毛刺线。
func TestHotPathSpikeGateKeepsRealJumps(t *testing.T) {
	s := newQualityService(t, nil, nil, nil, nil)
	now := time.Now()
	// cpu_usage_pct：阈值 85、量程 0..100。60 攒基线，95 是真实高负载。
	for i := 0; i < 6; i++ {
		if s.spikeDropped(88, "cpu_usage_pct", 60, now.Add(time.Duration(i)*5*time.Second)) {
			t.Fatalf("平稳读数 60 被丢（第 %d 次）", i+1)
		}
	}
	if s.spikeDropped(88, "cpu_usage_pct", 95, now.Add(35*time.Second)) {
		t.Fatal("60→95 是真实负载跃升（1.6 倍 < 3 倍），不能丢")
	}
}

// TestSpikeGateWithOnlyOverThresholdReadingsNeverDrops 把 B5-Q1 的**旧接线**
// 固定成反例：只把超阈值读数送进 drop()，基线永远攒不出来 → 120℃ 全入库。
//
// 谁把热路径改回"只有超阈值才调用 drop"，上面那条回归就会红，而这条会绿 ——
// 两条一起看才知道"为什么会红"。
func TestSpikeGateWithOnlyOverThresholdReadingsNeverDrops(t *testing.T) {
	f := newSpikeFilter()
	now := time.Now()
	// 模拟旧接线：23℃ 这些正常读数根本不会进 drop()，窗口一直是空的。
	if f.drop(1, "temperature_c", 120, 30, now) {
		t.Fatal("窗口为空时没有基线可比 → 旧接线不会丢（这正是 B5-Q1 的现象）")
	}
	if f.drop(1, "temperature_c", 120, 30, now.Add(5*time.Second)) {
		t.Fatal("第二个 120 因为基线已越界（90→98 同理）也不会被丢")
	}
	// 同样的数据，只要正常读数进过窗口，就必须被丢（对照组）。
	f2 := newSpikeFilter()
	for i := 0; i < 3; i++ {
		f2.drop(1, "temperature_c", 23, 30, now.Add(time.Duration(i)*5*time.Second))
	}
	if !f2.drop(1, "temperature_c", 120, 30, now.Add(20*time.Second)) {
		t.Fatal("基线攒起来之后，同样的 120 必须被丢")
	}
}

// 量程那一支对所有读数生效（含阈值以下的读数）：-50℃ 落在 -40..125 之外，
// 物理上不可能，与阈值无关。放开调用点之后这条才被 hot path 走到。
func TestHotPathSpikeGateRejectsOutOfRangeBelowThreshold(t *testing.T) {
	s := newQualityService(t, nil, nil, nil, nil)
	if !s.spikeDropped(99, "temperature_c", -50, time.Now()) {
		t.Fatal("-50℃ 超出温度量程 -40..125，必须当毛刺丢弃（与是否超阈值无关）")
	}
}

// ---------------------------------------------------------------------------
// 时钟偏差
// ---------------------------------------------------------------------------

func TestClockSkewRaisesOneP3PerFiveMinutes(t *testing.T) {
	alerts := &qualityAlertFake{}
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, alerts)
	ctx := context.Background()
	now := time.Now()

	// PRD FR-206：连续 3 次超阈才开 P3。前两次只计数，不开单。
	if s.quality.skew(42, now) {
		t.Fatal("第 1 次偏差不该开单（要连续 3 次）")
	}
	if s.quality.skew(42, now.Add(5*time.Second)) {
		t.Fatal("第 2 次偏差不该开单（要连续 3 次）")
	}
	if !s.quality.skew(42, now.Add(10*time.Second)) {
		t.Fatal("第 3 次连续偏差必须开 P3")
	}
	s.raiseClockSkewAlert(ctx, 42, 3*time.Second, now)
	if alerts.calls != 1 {
		t.Fatalf("alert upserts = %d, want 1", alerts.calls)
	}
	if alerts.level != "P3" {
		t.Fatalf("level = %q, want P3", alerts.level)
	}
	if alerts.dedupeKey != DedupeKey(clockSkewRuleKey, 42) {
		t.Fatalf("dedupe key = %q", alerts.dedupeKey)
	}

	// 五分钟内不再重复开单：一台时钟歪掉的设备每 5 秒报一次会淹掉告警列表。
	if s.quality.skew(42, now.Add(20*time.Second)) {
		t.Fatal("throttle window 内不得重复开单")
	}
	// 超过节流窗口后允许再报一次：偏差没有恢复信号，重复提醒是刻意的。
	// 同 dedupe key 会更新既有 incident，不会新建一行。
	//
	// 注意"再报"仍然要重新攒够连续 3 次（节流与连续计数是两件事）：6 分钟后
	// 的第 1 次已经超出 streak 窗口 → 计数从 1 开始，第 3 次才开单。
	later := now.Add(6 * time.Minute)
	if s.quality.skew(42, later) {
		t.Fatal("节流窗口之后重新计数的第 1 次不该开单")
	}
	if s.quality.skew(42, later.Add(5*time.Second)) {
		t.Fatal("第 2 次不该开单")
	}
	if !s.quality.skew(42, later.Add(10*time.Second)) {
		t.Fatal("节流窗口过去、又连续 3 次 → 必须再开一次")
	}
}

// TestClockSkewStreakResetsAfterAGap 钉住"连续"两个字：
// 两次偏差间隔超过 clockSkewStreakWindow 就重新从一开始数 —— 否则一台每周
// 歪一下的设备迟早会攒够 3 次开单。
func TestClockSkewStreakResetsAfterAGap(t *testing.T) {
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{},
		&qualityResourceFake{}, &qualityAlertFake{})
	now := time.Now()

	if s.quality.skew(43, now) {
		t.Fatal("第 1 次不该开单")
	}
	if s.quality.skew(43, now.Add(5*time.Second)) {
		t.Fatal("第 2 次不该开单")
	}
	// 断了一大截（超过 streak 窗口）→ 连续计数清零，这一次变成第 1 次。
	gap := clockSkewStreakWindow + time.Minute
	if s.quality.skew(43, now.Add(gap)) {
		t.Fatal("间隔超过连续窗口后必须重新计数")
	}
	// 重新攒够 3 次才开单。
	if s.quality.skew(43, now.Add(gap+5*time.Second)) {
		t.Fatal("重新计数的第 2 次不该开单")
	}
	if !s.quality.skew(43, now.Add(gap+10*time.Second)) {
		t.Fatal("重新计数的第 3 次必须开单")
	}
}

// TestClockSkewThresholdIsOneSecond 钉住阈值本身（PRD 原文 >1s）。
func TestClockSkewThresholdIsOneSecond(t *testing.T) {
	if clockSkewThreshold != time.Second {
		t.Fatalf("clockSkewThreshold = %v，want 1s（PRD FR-206「>1s」）", clockSkewThreshold)
	}
}

// ---------------------------------------------------------------------------
// 归一
// ---------------------------------------------------------------------------

func TestQualityReportNormalisesByTargetInterval(t *testing.T) {
	status := &qualityStatusFake{rows: []QualitySnapshotRow{
		{
			SectionCode: "S1", ResourceType: "rsu",
			Resources: 1, Degraded: 1,
		},
		{
			SectionCode: "S2", ResourceType: "camera",
			Resources: 1,
			// 这个桶当前没有失败。
		},
	}}
	now0 := time.Now()
	collect := &qualityCollectFake{
		profiles: []*mechops.CollectProfile{
			{ID: 1, IntervalSeconds: 5},
			{ID: 2, IntervalSeconds: 60},
		},
		targets: []*mechops.CollectTarget{
			// B5-Q2：失败原因取自**已启用 target 的最近失败原因**（不再是
			// status_current.reason_code —— 那个词表与四值永不相交）。
			{ID: 1, ProfileID: 1, ResourceID: ptrUint64(101), Enabled: true,
				LastFailureReason: FailureTimeout, LastCollectAt: &now0},
			{ID: 2, ProfileID: 2, ResourceID: ptrUint64(202), Enabled: true},
		},
	}
	resources := &qualityResourceFake{rows: []*mechops.Resource{
		{ID: 101, SectionCode: "S1", ResourceType: "rsu"},
		{ID: 202, SectionCode: "S2", ResourceType: "camera"},
	}}
	s := newQualityService(t, status, collect, resources, &qualityAlertFake{})

	// 61 秒窗口：5s 档应有 12 轮，60s 档应有 1 轮。
	now := time.Now()
	s.quality.mu.Lock()
	s.quality.startedAt = now.Add(-61 * time.Second)
	s.quality.mu.Unlock()
	for i := 0; i < 12; i++ {
		s.quality.round(101, now)
	}
	s.quality.round(202, now)

	report, err := s.CollectQuality(context.Background(), "", "")
	if err != nil {
		t.Fatalf("CollectQuality: %v", err)
	}
	if len(report.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(report.Rows))
	}
	for _, row := range report.Rows {
		if row.ExpectedRounds == 0 {
			t.Fatalf("%s/%s has no expected rounds — interval lookup failed", row.SectionCode, row.ResourceType)
		}
		if row.ActualRounds != row.ExpectedRounds {
			t.Fatalf("%s/%s actual %d != expected %d", row.SectionCode, row.ResourceType, row.ActualRounds, row.ExpectedRounds)
		}
		if row.CompletenessPct != 100 {
			t.Fatalf("%s/%s completeness = %v, want 100", row.SectionCode, row.ResourceType, row.CompletenessPct)
		}
	}

	// 失败原因按资源计数、四值互不合并。
	var rsu *QualityRow
	for i := range report.Rows {
		if report.Rows[i].ResourceType == "rsu" {
			rsu = &report.Rows[i]
		}
	}
	if rsu == nil {
		t.Fatal("rsu row missing")
	}
	if rsu.FailureCounts[FailureTimeout] != 1 {
		t.Fatalf("timeout count = %d, want 1", rsu.FailureCounts[FailureTimeout])
	}
	if rsu.FailureCounts[FailureOffline] != 0 {
		t.Fatalf("offline must not absorb timeout, got %d", rsu.FailureCounts[FailureOffline])
	}
	if report.Totals.Resources != 2 {
		t.Fatalf("total resources = %d, want 2", report.Totals.Resources)
	}
}

func TestQualityReportRespectsSpecIntervalOverride(t *testing.T) {
	status := &qualityStatusFake{rows: []QualitySnapshotRow{{SectionCode: "S1", ResourceType: "rsu", Resources: 1}}}
	collect := &qualityCollectFake{
		profiles: []*mechops.CollectProfile{{ID: 1, IntervalSeconds: 60}},
		targets: []*mechops.CollectTarget{{
			ID: 1, ProfileID: 1, ResourceID: ptrUint64(101),
			// T-15 的档位下发把 interval 写在这里；归一必须用生效值，
			// 否则深采过的 target 会永远算不完整。
			SpecOverrideJSON: `{"tier":"T1","interval_seconds":5}`,
		}},
	}
	resources := &qualityResourceFake{rows: []*mechops.Resource{{ID: 101, SectionCode: "S1", ResourceType: "rsu"}}}
	s := newQualityService(t, status, collect, resources, &qualityAlertFake{})

	now := time.Now()
	s.quality.mu.Lock()
	s.quality.startedAt = now.Add(-61 * time.Second)
	s.quality.mu.Unlock()
	for i := 0; i < 12; i++ {
		s.quality.round(101, now)
	}

	report, err := s.CollectQuality(context.Background(), "", "")
	if err != nil {
		t.Fatalf("CollectQuality: %v", err)
	}
	if len(report.Rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(report.Rows))
	}
	if got := report.Rows[0].ExpectedRounds; got != 12 {
		t.Fatalf("expected rounds = %d, want 12 (spec override 5s must win over profile 60s)", got)
	}
}

func TestSpecIntervalSeconds(t *testing.T) {
	cases := map[string]int{
		"":                              0,
		`{"tier":"T1"}`:                 0,
		`{"interval_seconds":5}`:        5,
		`{"interval_seconds": 300 }`:    300,
		`{"a":1,"interval_seconds":60}`: 60,
		`{"interval_seconds":"5"}`:      0, // string form is not what T-15 writes
	}
	for spec, want := range cases {
		if got := specIntervalSeconds(spec); got != want {
			t.Fatalf("specIntervalSeconds(%q) = %d, want %d", spec, got, want)
		}
	}
}

func ptrUint64(v uint64) *uint64 { return &v }

// ---------------------------------------------------------------------------
// B5-Q2：失败原因按资源归约（产品裁定 v1.2 §11.1.5.1）
//
// 口径原文：单位 = 资源，failure_counts[code] = 该桶里有多少个**资源**当前处于
// 这类采集失败。目标→资源的归约只有一条规则：
//
//	① 取该资源所有 enabled=1 且未删除的 target 的 last_failure_reason（空值忽略）；
//	② 多个非空时取 last_collect_at 最新的；并列或为空时按
//	   auth_failed > timeout > offline > collect_failed；
//	③ 参与集合 = 窗口内 actual_rounds > 0 且落在该 (section, type) 的资源；
//	④ 自洽：Σ failure_counts ≤ 参与统计的资源数（一个资源只能进一个桶）。
// ---------------------------------------------------------------------------

func TestTargetFailureRankOrder(t *testing.T) {
	// 并列时的优先级：auth_failed > timeout > offline > collect_failed。
	order := []string{FailureAuthFailed, FailureTimeout, FailureOffline, FailureCollectFailed}
	for i := 0; i < len(order)-1; i++ {
		if targetFailureRank(order[i]) >= targetFailureRank(order[i+1]) {
			t.Fatalf("优先级必须严格递减：%s(%d) 应优于 %s(%d)",
				order[i], targetFailureRank(order[i]), order[i+1], targetFailureRank(order[i+1]))
		}
	}
	for _, bad := range []string{"", "sample_timeout", "offline_timeout", "unknown_thing"} {
		if got := targetFailureRank(bad); got != -1 {
			t.Fatalf("targetFailureRank(%q) = %d, want -1（不在四值闭集里就不参与归约）", bad, got)
		}
	}
}

func TestBetterFailurePrefersNewestThenRank(t *testing.T) {
	base := time.Now()
	newer := failurePick{reason: FailureOffline, at: base.Add(time.Minute), rank: 2}
	older := failurePick{reason: FailureAuthFailed, at: base, rank: 0}

	// 时间新的赢，哪怕对方优先级更高。
	if !betterFailure(newer, older) {
		t.Fatal("last_collect_at 更新的候选必须赢（时间优先于优先级）")
	}
	if betterFailure(older, newer) {
		t.Fatal("更旧的候选不能替换更新的")
	}
	// 时间相同 → 优先级高的赢（older 是 auth_failed@base，对手是 timeout@base）。
	timeoutAtSameTime := failurePick{reason: FailureTimeout, at: base, rank: 1}
	if !betterFailure(older, timeoutAtSameTime) {
		t.Fatal("时间相同时 auth_failed 必须赢")
	}
	if betterFailure(timeoutAtSameTime, older) {
		t.Fatal("优先级低的不能替换优先级高的")
	}
	// 两个都没有 last_collect_at（零值并列）→ 仍然按优先级。
	noTimeLow := failurePick{reason: FailureCollectFailed, at: time.Time{}, rank: 3}
	noTimeHigh := failurePick{reason: FailureTimeout, at: time.Time{}, rank: 1}
	if !betterFailure(noTimeHigh, noTimeLow) {
		t.Fatal("都为空的 last_collect_at 视为并列，仍按优先级取 timeout")
	}
	// 空候选一律替换（还没有任何候选时）。
	if !betterFailure(noTimeLow, failurePick{}) {
		t.Fatal("空候选必须被替换")
	}
}

// TestQualityFailureCountsReducePerResource 走完整 CollectQuality：
// 一个资源多个 target、禁用 target、无样本资源三种边界一次说清。
func TestQualityFailureCountsReducePerResource(t *testing.T) {
	now := time.Now()
	old := now.Add(-10 * time.Minute)
	recent := now.Add(-1 * time.Minute)

	status := &qualityStatusFake{rows: []QualitySnapshotRow{{SectionCode: "S1", ResourceType: "rsu", Resources: 4}}}
	collect := &qualityCollectFake{
		profiles: []*mechops.CollectProfile{{ID: 1, IntervalSeconds: 5}},
		targets: []*mechops.CollectTarget{
			// 资源 101：两个启用 target，last_collect_at 更新的那个是 offline
			// → 取 offline（不是 auth_failed，哪怕 auth 优先级更高）。
			{ID: 1, ProfileID: 1, ResourceID: ptrUint64(101), Enabled: true,
				LastFailureReason: FailureAuthFailed, LastCollectAt: &old},
			{ID: 2, ProfileID: 1, ResourceID: ptrUint64(101), Enabled: true,
				LastFailureReason: FailureOffline, LastCollectAt: &recent},
			// 资源 102：两个启用 target，last_collect_at 并列 → 优先级
			// auth_failed > timeout，取 auth_failed。
			{ID: 3, ProfileID: 1, ResourceID: ptrUint64(102), Enabled: true,
				LastFailureReason: FailureTimeout, LastCollectAt: &recent},
			{ID: 4, ProfileID: 1, ResourceID: ptrUint64(102), Enabled: true,
				LastFailureReason: FailureAuthFailed, LastCollectAt: &recent},
			// 资源 103：唯一的 target 已停用 → 不参与，哪怕它还挂着 timeout。
			{ID: 5, ProfileID: 1, ResourceID: ptrUint64(103), Enabled: false,
				LastFailureReason: FailureTimeout, LastCollectAt: &recent},
			// 资源 104：启用但失败原因为空 → 正常资源，不进任何桶。
			{ID: 6, ProfileID: 1, ResourceID: ptrUint64(104), Enabled: true, LastCollectAt: &recent},
		},
	}
	resources := &qualityResourceFake{rows: []*mechops.Resource{
		{ID: 101, SectionCode: "S1", ResourceType: "rsu"},
		{ID: 102, SectionCode: "S1", ResourceType: "rsu"},
		{ID: 103, SectionCode: "S1", ResourceType: "rsu"},
		{ID: 104, SectionCode: "S1", ResourceType: "rsu"},
	}}
	s := newQualityService(t, status, collect, resources, &qualityAlertFake{})

	// 101/102/104 窗口内有样本；103 只有 stale 的失败原因但没有 meter（0 轮）
	// —— 这就是 §11.1.5.1 ③ 的"参与集合"。
	s.quality.round(101, now)
	s.quality.round(102, now)
	s.quality.round(104, now)
	// 一个 meter 存在但 rounds=0 的资源：计它为"无样本"，不进任何桶。
	s.quality.countSpike(105, now)

	report, err := s.CollectQuality(context.Background(), "", "")
	if err != nil {
		t.Fatalf("CollectQuality: %v", err)
	}
	if len(report.Rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(report.Rows))
	}
	row := report.Rows[0]
	if row.FailureCounts[FailureOffline] != 1 {
		t.Fatalf("offline = %d, want 1（资源 101：最新 last_collect_at 的那个）",
			row.FailureCounts[FailureOffline])
	}
	if row.FailureCounts[FailureAuthFailed] != 1 {
		t.Fatalf("auth_failed = %d, want 1（资源 102：时间并列时 auth 优先）",
			row.FailureCounts[FailureAuthFailed])
	}
	if row.FailureCounts[FailureTimeout] != 0 {
		t.Fatalf("timeout = %d, want 0（103 的 target 已停用，不该计入）",
			row.FailureCounts[FailureTimeout])
	}
	if row.FailureCounts[FailureCollectFailed] != 0 {
		t.Fatalf("collect_failed = %d, want 0", row.FailureCounts[FailureCollectFailed])
	}
	// ④ 自洽：Σ failure_counts ≤ 参与统计的资源数（101/102/104 = 3 个有样本）。
	sum := 0
	for _, code := range failureReasonOrder {
		sum += row.FailureCounts[code]
	}
	if sum > 3 {
		t.Fatalf("Σ failure_counts = %d > 参与统计的资源数 3（一个资源不能进两个桶）", sum)
	}
	// 一个资源两个 target 只能贡献一次（否则 101 会让 offline 变成 2）。
	if row.FailureCounts[FailureOffline] > 1 {
		t.Fatalf("多 target 的资源被重复计数：offline=%d", row.FailureCounts[FailureOffline])
	}
}

// 没有 meter（窗口内 0 轮）的资源即使挂着失败原因也不进桶 —— 与"完整度只算
// 收到过样本的资源"同一口径；否则 manager 重启后报表会立刻显示一批它还没见过
// 数据的设备。
func TestQualityFailureCountsSkipResourcesWithoutSamples(t *testing.T) {
	now := time.Now()
	status := &qualityStatusFake{rows: []QualitySnapshotRow{{SectionCode: "S1", ResourceType: "rsu", Resources: 1}}}
	collect := &qualityCollectFake{
		profiles: []*mechops.CollectProfile{{ID: 1, IntervalSeconds: 5}},
		targets: []*mechops.CollectTarget{{
			ID: 1, ProfileID: 1, ResourceID: ptrUint64(201), Enabled: true,
			LastFailureReason: FailureTimeout, LastCollectAt: &now,
		}},
	}
	resources := &qualityResourceFake{rows: []*mechops.Resource{{ID: 201, SectionCode: "S1", ResourceType: "rsu"}}}
	s := newQualityService(t, status, collect, resources, &qualityAlertFake{})

	report, err := s.CollectQuality(context.Background(), "", "")
	if err != nil {
		t.Fatalf("CollectQuality: %v", err)
	}
	for _, row := range report.Rows {
		for _, code := range failureReasonOrder {
			if row.FailureCounts[code] != 0 {
				t.Fatalf("%s = %d, want 0（这个资源窗口内 0 轮样本，不该进失败桶）",
					code, row.FailureCounts[code])
			}
		}
	}
}
