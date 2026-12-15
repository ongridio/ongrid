package mechops

// FR-205 事件优先通道 — biz 层用例。
//
// 四条断言对应"事件优先"这个说法的全部内容：
//   1. offline 事件**立即** offline —— 前态 online、去抖窗口内（Debounce=120s）、
//      连续失败数为 0 也一样；并且 observed_at 不被推进（断链通知不是一次成功采样）；
//   2. online 事件**绕过去抖** —— 同一份 Debounce 在 sample 路径上会判成
//      degraded/debounce_wait，事件路径必须直接 online 并把 observed_at 置为事件时间；
//   3. 同一状态的重复事件不再追加状态流水（幂等，避免 trap 重发刷坏可用性统计）；
//   4. 未知资源 / 不属于该 edge 的资源一律拒绝（否则任意 edge 能改任何设备的状态）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// fakes
// ---------------------------------------------------------------------------

// eventStatusFake 只实现事件路径用到的三个方法（其余方法走内嵌 nil 接口，
// 被调到就 panic —— 那是"这条路径多打了一次写"的信号）。
type eventStatusFake struct {
	StatusRepo
	cur *mechops.StatusCurrent

	curCalls     int
	upserts      int
	lastNext     *mechops.StatusCurrent
	lastExpected int64
	histories    []*mechops.StatusHistory
}

func (f *eventStatusFake) GetCurrent(_ context.Context, _ uint64) (*mechops.StatusCurrent, error) {
	f.curCalls++
	if f.cur == nil {
		return nil, nil
	}
	return f.cur, nil
}

func (f *eventStatusFake) UpsertCurrent(_ context.Context, sc *mechops.StatusCurrent, expectedGeneration int64) (bool, error) {
	f.upserts++
	f.lastNext = sc
	f.lastExpected = expectedGeneration
	stored := *sc
	stored.Generation = expectedGeneration + 1
	f.cur = &stored
	return true, nil
}

func (f *eventStatusFake) AppendHistory(_ context.Context, h *mechops.StatusHistory) error {
	f.histories = append(f.histories, h)
	return nil
}

// eventResourceFake 只实现归属校验与台账快照更新。
type eventResourceFake struct {
	ResourceRepo
	res      *mechops.Resource
	getErr   error
	snapSeen int
	snapAt   *time.Time
}

func (f *eventResourceFake) GetResource(_ context.Context, _ uint64) (*mechops.Resource, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.res, nil
}

func (f *eventResourceFake) UpdateStatusSnapshot(_ context.Context, _ uint64,
	_, _, _, _ string, seenAt *time.Time) error {
	f.snapSeen++
	f.snapAt = seenAt
	return nil
}

// eventCollectFake 只实现 TargetsByResource（归属判定的唯一数据来源）。
type eventCollectFake struct {
	CollectRepo
	byResource map[uint64][]*mechops.CollectTarget
	err        error
	calls      int
}

func (f *eventCollectFake) TargetsByResource(_ context.Context, resourceID uint64) ([]*mechops.CollectTarget, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.byResource[resourceID], nil
}

// newEventService 组装一个最小 Service：StateDebounceSeconds 刻意留大（120s），
// 这样"事件绕过去抖"这件事才有可证伪性。
func newEventService(status *eventStatusFake, res *eventResourceFake, collect *eventCollectFake) *Service {
	return New(Options{
		Status:    status,
		Resources: res,
		Collect:   collect,
		Config: Config{
			DegradedFailures:      3,
			OfflineTimeoutSeconds: 120,
			StateDebounceSeconds:  120,
		},
	})
}

func boundTargets(resourceID, edgeID uint64) map[uint64][]*mechops.CollectTarget {
	rid := resourceID
	return map[uint64][]*mechops.CollectTarget{
		resourceID: {{ID: 1, ResourceID: &rid, EdgeID: edgeID, Enabled: true}},
	}
}

// ---------------------------------------------------------------------------
// 1. offline 事件立即 offline，即使前态 online 且去抖窗口未过
// ---------------------------------------------------------------------------

func TestApplyEventOfflineBypassesDebounceAndThreshold(t *testing.T) {
	justNow := time.Now().Add(-5 * time.Second).Truncate(time.Second)
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 7, Status: mechops.StatusOnline,
		Reachability: mechops.ReachabilityReachable, Health: mechops.HealthHealthy,
		Availability: mechops.AvailabilityAvailable,
		ObservedAt:   justNow, LastChangeAt: justNow, Generation: 3,
		ConsecutiveFailures: 0,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 7}}
	collect := &eventCollectFake{byResource: boundTargets(7, 21)}
	svc := newEventService(status, res, collect)

	if err := svc.ApplyEvent(context.Background(), 7, 21, "mechops", "offline", "event_syslog", time.Now()); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}

	if status.upserts != 1 || status.lastNext == nil {
		t.Fatalf("快照写入次数 = %d, want 1", status.upserts)
	}
	next := status.lastNext
	if next.Status != mechops.StatusOffline {
		t.Fatalf("status = %q, want offline（事件优先：不去抖、不数失败次数）", next.Status)
	}
	if next.Reachability != mechops.ReachabilityUnreachable ||
		next.Health != mechops.HealthUnhealthy ||
		next.Availability != mechops.AvailabilityUnavailable {
		t.Fatalf("三件套 = (%q,%q,%q)，want (unreachable,unhealthy,unavailable)",
			next.Reachability, next.Health, next.Availability)
	}
	if next.ReasonCode != "event_syslog" {
		t.Fatalf("reason_code = %q, want event_syslog", next.ReasonCode)
	}
	// observed_at / last_seen_at 不得被这条事件推进。
	if !next.ObservedAt.Equal(justNow) {
		t.Fatalf("observed_at = %v, want %v（断链通知不是一次成功采样）", next.ObservedAt, justNow)
	}
	if res.snapAt != nil {
		t.Fatalf("resources.last_seen_at = %v, want nil", *res.snapAt)
	}
	// 事件不是采集轮次：失败计数保持原值（那条计数由 ApplyFailure 维护）。
	if next.ConsecutiveFailures != 0 {
		t.Fatalf("consecutive_failures = %d, want 0", next.ConsecutiveFailures)
	}
	// 状态变了 → 必须追加一条流水。
	if len(status.histories) != 1 {
		t.Fatalf("流水条数 = %d, want 1", len(status.histories))
	}
	h := status.histories[0]
	if h.FromStatus != mechops.StatusOnline || h.ToStatus != mechops.StatusOffline {
		t.Fatalf("流水 = %q → %q, want online → offline", h.FromStatus, h.ToStatus)
	}
	if h.ReasonCode != "event_syslog" {
		t.Fatalf("流水 reason_code = %q, want event_syslog", h.ReasonCode)
	}
	if !eventJSONHas(h.SampleJSON, "event_syslog") {
		t.Fatalf("流水 sample_json = %q，应记录事件通道来源", h.SampleJSON)
	}
	// CAS 必须拿读取时的 generation。
	if status.lastExpected != 3 {
		t.Fatalf("expectedGeneration = %d, want 3", status.lastExpected)
	}
}

// ---------------------------------------------------------------------------
// 2. online 事件绕过去抖，并把 observed_at 置为事件时间
// ---------------------------------------------------------------------------

func TestApplyEventOnlineBypassesDebounce(t *testing.T) {
	changed := time.Now().Add(-5 * time.Second).Truncate(time.Second)
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 8, Status: mechops.StatusOffline,
		Reachability: mechops.ReachabilityUnreachable, Health: mechops.HealthUnhealthy,
		Availability: mechops.AvailabilityUnavailable,
		ObservedAt:   changed, LastChangeAt: changed, Generation: 1,
		ConsecutiveFailures: 4,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 8}}
	collect := &eventCollectFake{byResource: boundTargets(8, 21)}
	svc := newEventService(status, res, collect)

	eventAt := time.Now().Add(-2 * time.Second).Truncate(time.Second)
	if err := svc.ApplyEvent(context.Background(), 8, 21, "mechops", "online", "event_snmp_trap", eventAt); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}
	next := status.lastNext
	if next == nil {
		t.Fatal("没有写快照")
	}
	// 距上次状态变化只有 5 秒，Debounce=120s：sample 路径会判 degraded/debounce_wait，
	// 事件路径必须直接 online。
	if next.Status != mechops.StatusOnline {
		t.Fatalf("status = %q, want online（事件优先，去抖不参与）", next.Status)
	}
	if next.Reachability != mechops.ReachabilityReachable ||
		next.Health != mechops.HealthHealthy ||
		next.Availability != mechops.AvailabilityAvailable {
		t.Fatalf("三件套 = (%q,%q,%q)，want (reachable,healthy,available)",
			next.Reachability, next.Health, next.Availability)
	}
	if !next.ObservedAt.Equal(eventAt) {
		t.Fatalf("observed_at = %v, want %v（online 事件的 event time）", next.ObservedAt, eventAt)
	}
	if res.snapAt == nil || !res.snapAt.Equal(eventAt) {
		t.Fatalf("resources.last_seen_at = %v, want %v", res.snapAt, eventAt)
	}
	if next.ConsecutiveFailures != 0 {
		t.Fatalf("consecutive_failures = %d, want 0", next.ConsecutiveFailures)
	}
	if len(status.histories) != 1 || status.histories[0].ToStatus != mechops.StatusOnline {
		t.Fatalf("流水 = %+v, want 一条 offline → online", status.histories)
	}
}

// 基线对照：同一份 Service 配置下，sample 路径**确实**会被去抖拦住 ——
// 没有这条，"事件绕过去抖"就只是没被证明过的说法。
func TestApplySampleIsStillDebouncedOnReturnToOnline(t *testing.T) {
	changed := time.Now().Add(-5 * time.Second).Truncate(time.Second)
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 9, Status: mechops.StatusOffline,
		ObservedAt: changed, LastChangeAt: changed, Generation: 1,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 9}}
	svc := newEventService(status, res, &eventCollectFake{byResource: boundTargets(9, 21)})

	if err := svc.ApplySample(context.Background(), 9, mechops.HealthHealthy, mechops.AvailabilityAvailable, "sample_ok"); err != nil {
		t.Fatalf("ApplySample: %v", err)
	}
	if status.lastNext == nil {
		t.Fatal("没有写快照")
	}
	if status.lastNext.Status == mechops.StatusOnline {
		t.Fatal("sample 路径在去抖窗口内不该直接回 online（否则本条对照失去意义）")
	}
	if status.lastNext.ReasonCode != "debounce_wait" {
		t.Fatalf("reason_code = %q, want debounce_wait", status.lastNext.ReasonCode)
	}
}

// ---------------------------------------------------------------------------
// 3. 同一状态重复事件不追加流水
// ---------------------------------------------------------------------------

func TestApplyEventIsIdempotentOnRepeatedOffline(t *testing.T) {
	old := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 10, Status: mechops.StatusOffline,
		Reachability: mechops.ReachabilityUnreachable, Health: mechops.HealthUnhealthy,
		Availability: mechops.AvailabilityUnavailable, ReasonCode: "event_syslog",
		ObservedAt: old, LastChangeAt: old, Generation: 6,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 10}}
	svc := newEventService(status, res, &eventCollectFake{byResource: boundTargets(10, 21)})

	// trap 重发：同一条 offline 事件再来两次。
	for i := 0; i < 2; i++ {
		if err := svc.ApplyEvent(context.Background(), 10, 21, "mechops", "offline", "event_snmp_trap", time.Now()); err != nil {
			t.Fatalf("第 %d 次重复事件返回错误：%v", i+1, err)
		}
	}
	if len(status.histories) != 0 {
		t.Fatalf("重复 offline 事件写了 %d 条流水，want 0（幂等，避免刷屏）", len(status.histories))
	}
	if status.upserts != 0 {
		t.Fatalf("重复 offline 事件写了 %d 次快照，want 0（没有新信息就不写）", status.upserts)
	}
}

func TestApplyEventRepeatedOnlineRefreshesSeenWithoutHistory(t *testing.T) {
	old := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 11, Status: mechops.StatusOnline,
		Reachability: mechops.ReachabilityReachable, Health: mechops.HealthHealthy,
		Availability: mechops.AvailabilityAvailable, ReasonCode: "event_snmp_trap",
		ObservedAt: old, LastChangeAt: old, Generation: 2,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 11}}
	svc := newEventService(status, res, &eventCollectFake{byResource: boundTargets(11, 21)})

	eventAt := time.Now().Add(-time.Second).Truncate(time.Second)
	if err := svc.ApplyEvent(context.Background(), 11, 21, "mechops", "online", "event_snmp_trap", eventAt); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}
	if len(status.histories) != 0 {
		t.Fatalf("同状态 online 事件写了 %d 条流水，want 0", len(status.histories))
	}
	if status.lastNext == nil || !status.lastNext.ObservedAt.Equal(eventAt) {
		t.Fatalf("observed_at = %+v, want %v（online 事件仍刷新最后可见时间）", status.lastNext, eventAt)
	}
	if !status.lastNext.LastChangeAt.Equal(old) {
		t.Fatalf("last_change_at = %v, want %v（状态没变，变迁时间不变）", status.lastNext.LastChangeAt, old)
	}
}

// 比快照更旧（或相等）的 online 重复事件：连快照都不写。
func TestApplyEventStaleOnlineIsNoOp(t *testing.T) {
	recent := time.Now().Add(-time.Minute).Truncate(time.Second)
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 12, Status: mechops.StatusOnline,
		ObservedAt: recent, LastChangeAt: recent, Generation: 5,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 12}}
	svc := newEventService(status, res, &eventCollectFake{byResource: boundTargets(12, 21)})

	if err := svc.ApplyEvent(context.Background(), 12, 21, "mechops", "online", "event_snmp_trap",
		recent.Add(-time.Hour)); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}
	if status.upserts != 0 {
		t.Fatalf("更旧的同状态事件写了 %d 次快照，want 0", status.upserts)
	}
}

// ---------------------------------------------------------------------------
// 4. 归属校验：未知资源 / 别人的资源一律拒绝
// ---------------------------------------------------------------------------

func TestApplyEventRejectsUnknownResource(t *testing.T) {
	status := &eventStatusFake{}
	// 资源台账里没有这一行。
	res := &eventResourceFake{getErr: errNotFoundStub{}}
	collect := &eventCollectFake{byResource: map[uint64][]*mechops.CollectTarget{}}
	svc := newEventService(status, res, collect)

	err := svc.ApplyEvent(context.Background(), 404, 21, "mechops", "offline", "event_syslog", time.Now())
	if err == nil {
		t.Fatal("未知资源必须被拒绝（不许凭空写一条快照）")
	}
	if status.upserts != 0 || len(status.histories) != 0 {
		t.Fatalf("被拒绝的事件仍然写了库：upserts=%d histories=%d", status.upserts, len(status.histories))
	}
}

func TestApplyEventRejectsResourceOfAnotherEdge(t *testing.T) {
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 13, Status: mechops.StatusOnline, Generation: 1,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 13}}
	// 资源绑定在 edge 99 上，事件却来自 edge 21。
	collect := &eventCollectFake{byResource: boundTargets(13, 99)}
	svc := newEventService(status, res, collect)

	if err := svc.ApplyEvent(context.Background(), 13, 21, "mechops", "offline", "event_syslog", time.Now()); err == nil {
		t.Fatal("不属于该 edge 的资源必须被拒绝")
	}
	if status.upserts != 0 || len(status.histories) != 0 {
		t.Fatalf("被拒绝的事件仍然写了库：upserts=%d histories=%d", status.upserts, len(status.histories))
	}
}

// 归属关系读不到时保守拒绝（fail-closed）：丢一条事件只损失延迟，
// 而信任一条伪造事件会写进一条错的状态历史。
func TestApplyEventFailsClosedWhenBindingUnreadable(t *testing.T) {
	status := &eventStatusFake{cur: &mechops.StatusCurrent{ResourceID: 14, Status: mechops.StatusOnline, Generation: 1}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 14}}
	collect := &eventCollectFake{err: errNotFoundStub{}}
	svc := newEventService(status, res, collect)

	if err := svc.ApplyEvent(context.Background(), 14, 21, "mechops", "offline", "event_syslog", time.Now()); err == nil {
		t.Fatal("归属关系查不到时必须拒绝（fail-closed）")
	}

	// Collect 端口没装配（nil）同样拒绝。
	svcNoCollect := New(Options{Status: status, Resources: res})
	if err := svcNoCollect.ApplyEvent(context.Background(), 14, 21, "mechops", "offline", "event_syslog", time.Now()); err == nil {
		t.Fatal("Collect 端口未装配时必须拒绝")
	}
	if status.upserts != 0 {
		t.Fatalf("被拒绝的事件写了 %d 次快照", status.upserts)
	}
}

func TestApplyEventRejectsUnknownStateAndEmptyResource(t *testing.T) {
	status := &eventStatusFake{}
	svc := newEventService(status, &eventResourceFake{}, &eventCollectFake{byResource: boundTargets(1, 21)})

	if err := svc.ApplyEvent(context.Background(), 1, 21, "mechops", "degraded", "event_syslog", time.Now()); err == nil {
		t.Fatal("被支持的事件状态只有 online / offline —— degraded 必须被拒绝")
	}
	if err := svc.ApplyEvent(context.Background(), 0, 21, "mechops", "offline", "event_syslog", time.Now()); err == nil {
		t.Fatal("resource_id=0 必须被拒绝")
	}
	if status.upserts != 0 {
		t.Fatalf("被拒绝的事件写了 %d 次快照", status.upserts)
	}
}

// ---------------------------------------------------------------------------
// 批量入口：accepted 计数只算真正被消费的事件
// ---------------------------------------------------------------------------

func TestIngestMechopsEventsCountsAccepted(t *testing.T) {
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 30, Status: mechops.StatusOnline,
		Reachability: mechops.ReachabilityReachable, Health: mechops.HealthHealthy,
		Availability: mechops.AvailabilityAvailable,
		ObservedAt:   time.Now().Add(-time.Minute), LastChangeAt: time.Now().Add(-time.Minute), Generation: 1,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 30}}
	collect := &eventCollectFake{byResource: boundTargets(30, 21)}
	svc := newEventService(status, res, collect)

	accepted, err := svc.IngestMechopsEvents(context.Background(), 21, []EventItem{
		{ResourceID: 30, Source: "mechops", State: "offline", Reason: "event_syslog", Ts: time.Now()},
		{ResourceID: 31, Source: "mechops", State: "offline", Reason: "event_syslog", Ts: time.Now()}, // 未知资源
		{ResourceID: 30, Source: "mechops", State: "weird", Reason: "event_syslog", Ts: time.Now()},   // 非法状态
	})
	if err != nil {
		t.Fatalf("IngestMechopsEvents: %v", err)
	}
	if accepted != 1 {
		t.Fatalf("accepted = %d, want 1（只有第一条是可用事件）", accepted)
	}
	if status.lastNext == nil || status.lastNext.Status != mechops.StatusOffline {
		t.Fatalf("最终状态 = %+v, want offline", status.lastNext)
	}
	// edge_id=0 / 空批次直接返回 0，不打库。
	empty, err := svc.IngestMechopsEvents(context.Background(), 0, []EventItem{{ResourceID: 30, State: "offline"}})
	if err != nil || empty != 0 {
		t.Fatalf("edge_id=0: accepted=%d err=%v, want (0,nil)", empty, err)
	}
}

// 维护窗口：事件被消费但不改状态（与 ApplySample 同一口径）。
func TestApplyEventRespectsMaintenanceWindow(t *testing.T) {
	status := &eventStatusFake{cur: &mechops.StatusCurrent{
		ResourceID: 40, Status: mechops.StatusMaintenance, Generation: 2,
	}}
	res := &eventResourceFake{res: &mechops.Resource{ID: 40}}
	svc := newEventService(status, res, &eventCollectFake{byResource: boundTargets(40, 21)})

	if err := svc.ApplyEvent(context.Background(), 40, 21, "mechops", "offline", "event_syslog", time.Now()); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}
	if status.upserts != 0 || len(status.histories) != 0 {
		t.Fatalf("维护窗口内的事件改了状态：upserts=%d histories=%d", status.upserts, len(status.histories))
	}
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

// errNotFoundStub 是一个"存储说没这行"的错误（只要 non-nil 即可）。
type errNotFoundStub struct{}

func (errNotFoundStub) Error() string { return "not found" }

// eventJSONHas 断言 sample_json 里出现某个串（sample_json 是 map 序列化结果，
// 键序不稳定，所以只做包含判断）。
func eventJSONHas(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
