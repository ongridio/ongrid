package mechops

// D-01 / FR-205 的 biz 层回归：`PATCH /status/manual`。
//
// 三个断言对应 47 上的三条现场症状（A/B 组各自独立复现）：
//   1. **首次置状态（无快照行）必须成功** —— 47 上对任何"从未采样过"的资源
//      一律 500（MySQL 1292：observed_at 是 '0000-00-00'）。biz 原来是
//      `ObservedAt: prev.ObservedAt`，而 prev 是兜底空结构 → 零值；
//   2. **observed_at 必须推进** —— 即便走上 UPDATE 路径，它就是旧样本的时间，
//      于是 10 分钟后被 RunStatusLoop 判成 stale/unknown，手工置的 online 救不回
//      功能体（FR-105 的 normal 分支因此无法黑盒驱动）；
//   3. **流水与快照必须一次性交给同一个方法**（同一笔事务）—— 原来先
//      AppendHistory 再 UpsertCurrent，第二步失败就留下"流水说有、当前说不存在"
//      （47 上共 10 行脏流水）。
//
// 这里的 fake 只实现这三条路径用到的四个方法；`StatusRepo` / `ResourceRepo` 是
// 内嵌的 nil 接口，所以**任何一处仍在调 AppendHistory / UpsertCurrent 都会
// panic** —— 这正是"biz 不许再分两次写"的守门。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// manualStatusFake 记录 ManualStatus 交给存储层的入参。
type manualStatusFake struct {
	StatusRepo
	cur    *mechops.StatusCurrent
	curErr error

	next         *mechops.StatusCurrent
	expectedGen  int64
	history      *mechops.StatusHistory
	applyCalls   int
	appliedValue bool
}

func (f *manualStatusFake) GetCurrent(_ context.Context, _ uint64) (*mechops.StatusCurrent, error) {
	if f.curErr != nil {
		return nil, f.curErr
	}
	return f.cur, nil
}

func (f *manualStatusFake) ApplyManualStatus(_ context.Context, next *mechops.StatusCurrent,
	expectedGeneration int64, history *mechops.StatusHistory) (bool, error) {
	f.applyCalls++
	f.next = next
	f.expectedGen = expectedGeneration
	f.history = history
	if !f.appliedValue {
		return false, nil
	}
	// 模拟落库：自增 id、created_at 与 generation=expected+1 都是写入时
	// 才产生的值，随后的 GetCurrent 必须能读到这一行（47 r21 复验 N3）。
	stored := *next
	stored.Generation = expectedGeneration + 1
	if f.cur == nil {
		stored.ID = uint64(expectedGeneration) + 1
		stored.CreatedAt = next.ObservedAt
	} else {
		stored.ID = f.cur.ID
		stored.CreatedAt = f.cur.CreatedAt
	}
	f.cur = &stored
	f.curErr = nil
	return true, nil
}

// manualResourceFake 只实现 ManualStatus 用到的两个方法（其余走内嵌 nil 接口，
// 被调到就 panic —— 那是"这条路径多打了一次写"的信号）。
type manualResourceFake struct {
	ResourceRepo
	res *mechops.Resource

	seenAt    *time.Time
	snapCalls int
}

func (f *manualResourceFake) GetResource(_ context.Context, _ uint64) (*mechops.Resource, error) {
	return f.res, nil
}

func (f *manualResourceFake) UpdateStatusSnapshot(_ context.Context, _ uint64,
	_, _, _, _ string, seenAt *time.Time) error {
	f.snapCalls++
	f.seenAt = seenAt
	return nil
}

// newManualStatusService 组装一个只有这两个端口的最小 Service。
func newManualStatusService(status *manualStatusFake, res *manualResourceFake) *Service {
	return New(Options{Status: status, Resources: res})
}

// TestManualStatusOnResourceWithoutSnapshotSucceeds 是 47 上必 500 的那条路径。
func TestManualStatusOnResourceWithoutSnapshotSucceeds(t *testing.T) {
	status := &manualStatusFake{
		curErr:       errs.ErrNotFound, // 从来没有过快照行 → GetCurrent 404
		cur:          nil,
		appliedValue: true,
	}
	res := &manualResourceFake{res: &mechops.Resource{ID: 11, Dom: "dom-a"}}
	svc := newManualStatusService(status, res)

	before := time.Now()
	out, err := svc.ManualStatus(context.Background(), Scope{IsSuperuser: true}, 11, mechops.StatusOnline, "维护窗口内校正")
	if err != nil {
		t.Fatalf("无快照资源的首次手工置状态必须成功（47 上是 MySQL 1292 的 500）：%v", err)
	}
	if status.applyCalls != 1 {
		t.Fatalf("ApplyManualStatus 调用次数 = %d, want 1（流水 + 快照必须一次性交给同一个方法）", status.applyCalls)
	}
	if status.expectedGen != 0 {
		t.Fatalf("expectedGeneration = %d, want 0（无快照行时的兜底 generation）", status.expectedGen)
	}

	// ① observed_at 不许是零值（MySQL NO_ZERO_DATE 的直接成因），且必须"是现在"。
	if out.ObservedAt.IsZero() {
		t.Fatal("observed_at 是零值 '0000-00-00' —— MySQL 会以 1292 拒掉这一行（D-01）")
	}
	if out.ObservedAt.Before(before) || out.ObservedAt.After(time.Now().Add(time.Second)) {
		t.Fatalf("observed_at = %v，不在本次调用的时刻窗口内（before=%v）", out.ObservedAt, before)
	}
	if !out.ObservedAt.Equal(out.LastChangeAt) {
		t.Fatalf("observed_at=%v ≠ last_change_at=%v（手工置状态是一次观测，两者取同一个 now）",
			out.ObservedAt, out.LastChangeAt)
	}

	// ② 流水存在，且它的 observed_at 与快照逐字相同（两表一致）。
	if status.history == nil {
		t.Fatal("状态值变了却没有流水：首次置状态必须留一条 from='' → online")
	}
	if !status.history.ObservedAt.Equal(out.ObservedAt) {
		t.Fatalf("status_history.observed_at=%v ≠ status_current.observed_at=%v（两表必须同源）",
			status.history.ObservedAt, out.ObservedAt)
	}
	if status.history.FromStatus != "" || status.history.ToStatus != mechops.StatusOnline {
		t.Fatalf("流水 = %q → %q, want \"\" → online", status.history.FromStatus, status.history.ToStatus)
	}

	// ③ 从未成功采样过的资源：resources.last_seen_at 必须保持 NULL —— 手工确认
	// 不算一次采样（SRS 验收 manual_status_test.go ① 的同一口径）。
	if res.seenAt != nil {
		t.Fatalf("resources.last_seen_at = %v, want nil（从未采集过的资源没有成功样本）", *res.seenAt)
	}

	// ④ 响应体必须是落库行：id 非 0、generation 已推进（47 r21 复验 N3）。
	if out.ID == 0 {
		t.Fatal("响应 id = 0：手工置状态返回的是写前结构，不是落库行（N3）")
	}
	if out.Generation != 1 {
		t.Fatalf("响应 generation = %d, want 1（写入后 expected+1）", out.Generation)
	}
}

// TestManualStatusRefreshesObservedAtOnUpdatePath：已有快照（UPDATE 路径）时
// observed_at 必须也推进 —— 47 实测它停在上一次 edge 样本时间（08:09:43），
// 于是手工置的 online 十分钟后被判 stale。
func TestManualStatusRefreshesObservedAtOnUpdatePath(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	status := &manualStatusFake{
		cur: &mechops.StatusCurrent{
			ResourceID: 1, Status: mechops.StatusOffline,
			Reachability: mechops.ReachabilityUnreachable, Health: mechops.HealthUnknown,
			Availability: mechops.AvailabilityUnavailable, Source: mechops.SourceEdgeSample,
			ObservedAt: old, LastChangeAt: old, Generation: 4, ConsecutiveFailures: 3,
		},
		appliedValue: true,
	}
	res := &manualResourceFake{res: &mechops.Resource{ID: 1, Dom: "dom-a"}}
	svc := newManualStatusService(status, res)

	out, err := svc.ManualStatus(context.Background(), Scope{IsSuperuser: true}, 1, mechops.StatusOnline, "换完光模块复测")
	if err != nil {
		t.Fatalf("ManualStatus: %v", err)
	}
	if !out.ObservedAt.After(old) {
		t.Fatalf("observed_at 没有推进（%v → %v）—— 手工置的状态十分钟后会被 RunStatusLoop 判成 stale/unknown",
			old, out.ObservedAt)
	}
	if status.expectedGen != 4 {
		t.Fatalf("expectedGeneration = %d, want 4（CAS 要拿读取时的 generation 去比）", status.expectedGen)
	}
	// 非状态列沿用上一份快照：手工置状态只改"状态"，不该顺手抹掉失败计数或置空降级
	// 起算点（那会让 MTTR/去抖从头再来）。
	if out.ConsecutiveFailures != 3 {
		t.Fatalf("consecutive_failures = %d, want 3（非状态列必须沿用上一份快照）", out.ConsecutiveFailures)
	}
	if out.Reachability != mechops.ReachabilityUnreachable {
		t.Fatalf("reachability = %q, want %q（沿用上一份快照）", out.Reachability, mechops.ReachabilityUnreachable)
	}
	if status.history == nil || status.history.FromStatus != mechops.StatusOffline {
		t.Fatalf("流水 from_status 应为 offline：%+v", status.history)
	}
}

// TestManualStatusSameStatusWritesNoHistory：手工"确认当前状态"不算一次变迁 ——
// 快照照写（observed_at 要推进），流水不写。
func TestManualStatusSameStatusWritesNoHistory(t *testing.T) {
	old := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	status := &manualStatusFake{
		cur: &mechops.StatusCurrent{
			ResourceID: 2, Status: mechops.StatusOnline,
			Reachability: mechops.ReachabilityReachable, Health: mechops.HealthHealthy,
			Availability: mechops.AvailabilityAvailable,
			ObservedAt:   old, LastChangeAt: old, Generation: 2,
		},
		appliedValue: true,
	}
	res := &manualResourceFake{res: &mechops.Resource{ID: 2, Dom: "dom-a"}}
	svc := newManualStatusService(status, res)

	out, err := svc.ManualStatus(context.Background(), Scope{IsSuperuser: true}, 2, mechops.StatusOnline, "复测确认仍在线")
	if err != nil {
		t.Fatalf("ManualStatus: %v", err)
	}
	if status.applyCalls != 1 {
		t.Fatalf("ApplyManualStatus 调用次数 = %d, want 1（快照仍然要写）", status.applyCalls)
	}
	if status.history != nil {
		t.Fatalf("状态没变却写了流水：%+v（流水是「变迁」历史，不是确认日志）", status.history)
	}
	if !out.ObservedAt.After(old) {
		t.Fatal("同状态的手工确认也必须推进 observed_at（否则等于没确认）")
	}
}

// TestManualStatusRejectsBlankReason：既有的 400 语义不能被顺手改掉。
func TestManualStatusRejectsBlankReason(t *testing.T) {
	status := &manualStatusFake{}
	res := &manualResourceFake{res: &mechops.Resource{ID: 3, Dom: "dom-a"}}
	svc := newManualStatusService(status, res)

	for _, reason := range []string{"", "   "} {
		if _, err := svc.ManualStatus(context.Background(), Scope{IsSuperuser: true}, 3, mechops.StatusOnline, reason); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("reason=%q 必须 400 invalid，got %v", reason, err)
		}
	}
	if status.applyCalls != 0 {
		t.Fatalf("校验失败后不该触达存储层，applyCalls = %d", status.applyCalls)
	}
}

// TestManualStatusReturnsPersistedRowOnUpdatePath：UPDATE 路径上响应体也必须
// 是回读后的落库行（generation 前进、id/created_at 来自库里那一行）。
func TestManualStatusReturnsPersistedRowOnUpdatePath(t *testing.T) {
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	status := &manualStatusFake{
		cur: &mechops.StatusCurrent{
			ID: 9, ResourceID: 2, Status: mechops.StatusOffline,
			ObservedAt: old, LastChangeAt: old, Generation: 4,
			CreatedAt: old,
		},
		appliedValue: true,
	}
	res := &manualResourceFake{res: &mechops.Resource{ID: 2, Dom: "dom-a"}}
	svc := newManualStatusService(status, res)

	out, err := svc.ManualStatus(context.Background(), Scope{IsSuperuser: true}, 2, mechops.StatusOnline, "复测确认")
	if err != nil {
		t.Fatalf("ManualStatus: %v", err)
	}
	if out.ID != 9 || out.Generation != 5 {
		t.Fatalf("响应 = (id=%d, generation=%d), want (9, 5)（写后落库行）", out.ID, out.Generation)
	}
	if out.Status != mechops.StatusOnline {
		t.Fatalf("响应 status = %q, want online", out.Status)
	}
}

// TestManualStatusLostCASReturnsConflict：CAS 落空（另一个写入方先改了这一行）
// 时不能假装成功返回写前结构，必须 409，由调用方重试。
func TestManualStatusLostCASReturnsConflict(t *testing.T) {
	status := &manualStatusFake{
		cur: &mechops.StatusCurrent{
			ID: 9, ResourceID: 2, Status: mechops.StatusOffline,
			ObservedAt: time.Now(), Generation: 7,
		},
		appliedValue: false,
	}
	res := &manualResourceFake{res: &mechops.Resource{ID: 2, Dom: "dom-a"}}
	svc := newManualStatusService(status, res)

	if _, err := svc.ManualStatus(context.Background(), Scope{IsSuperuser: true}, 2, mechops.StatusOnline, "并发重试"); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("CAS 落空返回 %v, want errs.ErrConflict", err)
	}
	if res.snapCalls != 0 {
		t.Fatalf("CAS 落空后不该再更新资源台账快照，snapCalls = %d", res.snapCalls)
	}
}
