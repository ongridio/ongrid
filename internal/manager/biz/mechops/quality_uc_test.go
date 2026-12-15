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

	// 60 → 1000：16 倍，传感器抽风，丢掉。
	if f.drop(2, "cpu_usage_pct", 60, threshold, now) {
		t.Fatal("first reading must never be dropped")
	}
	if !f.drop(2, "cpu_usage_pct", 1000, threshold, now.Add(5*time.Second)) {
		t.Fatal("60→1000 must be dropped as a glitch")
	}

	// 持续恶化：上一轮已越界，本轮再跳也不算毛刺。
	if f.drop(3, "cpu_usage_pct", 90, threshold, now) {
		t.Fatal("first reading must never be dropped")
	}
	if f.drop(3, "cpu_usage_pct", 400, threshold, now.Add(5*time.Second)) {
		t.Fatal("already-over-threshold previous reading means sustained failure")
	}

	// 从 0 起跳：CO 浓度这类指标从零跳到高值是真实事件，不敢丢。
	if f.drop(4, "co_ppm", 0, 150, now) {
		t.Fatal("first reading must never be dropped")
	}
	if f.drop(4, "co_ppm", 900, 150, now.Add(5*time.Second)) {
		t.Fatal("zero→high may be real (smoke), must not be dropped")
	}
}

func TestSpikeFilterExpiresStaleEntries(t *testing.T) {
	f := newSpikeFilter()
	now := time.Now()
	f.drop(9, "cpu_usage_pct", 10, 85, now)
	// 隔了 TTL 之后再比就没有意义了：不能拿半小时前的值当基线。
	if f.drop(9, "cpu_usage_pct", 1000, 85, now.Add(defaultSpikeTTL+time.Minute)) {
		t.Fatal("a stale baseline must not be used to drop a reading")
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

	if !s.quality.skew(42, now) {
		t.Fatal("first skew must be reported")
	}
	s.raiseClockSkewAlert(ctx, 42, 3*time.Minute, now)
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
	if s.quality.skew(42, now.Add(time.Minute)) {
		t.Fatal("second skew inside the throttle window must not alert")
	}
	// 超过节流窗口后允许再报一次：偏差没有恢复信号，重复提醒是刻意的。
	// 同 dedupe key 会更新既有 incident，不会新建一行。
	if !s.quality.skew(42, now.Add(6*time.Minute)) {
		t.Fatal("skew after the throttle window must alert again")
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
			ReasonTimeout: 1,
		},
		{
			SectionCode: "S2", ResourceType: "camera",
			Resources: 1,
			// 四值全 0：这个桶当前没有失败。
		},
	}}
	collect := &qualityCollectFake{
		profiles: []*mechops.CollectProfile{
			{ID: 1, IntervalSeconds: 5},
			{ID: 2, IntervalSeconds: 60},
		},
		targets: []*mechops.CollectTarget{
			{ID: 1, ProfileID: 1, ResourceID: ptrUint64(101)},
			{ID: 2, ProfileID: 2, ResourceID: ptrUint64(202)},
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

	// 四值分布在桶里可见，且互不合并。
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
