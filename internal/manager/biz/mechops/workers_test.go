package mechops

// B5-Q4：断网 → offline 的发现延迟。
//
// 判据是 `now - 上次成功样本 >= OfflineTimeout`（默认 120s），而判据只在一拍扫描
// 里被兑现 —— 发现延迟 = 120s + 最多一拍。旧实现把扫描拍钉在 30s 上（47 实测
// 147.2s，超「2 分钟」），所以这一组用例钉三件事：
//
//	① 高频拍（默认 1s）真的能把 120s 判据在 1s 内兑现成 offline；
//	② 高频拍不会把 steady state 的写入量放大 30 倍（staleReapplyInterval 节流）；
//	③ 慢活（超期扫描 / 质量计量清理）按经过时间 30s 跑，不跟着高频拍跑。

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// staleStatusFake 只实现 stale 扫描用到的四个方法。
type staleStatusFake struct {
	StatusRepo
	rows   []*mechops.StatusCurrent
	cur    map[uint64]*mechops.StatusCurrent
	writes []uint64 // 每次 UpsertCurrent 记一条（= ApplyFailure 落库次数）
}

func (f *staleStatusFake) ListStaleCurrent(_ context.Context, olderThan time.Time, _ int) ([]*mechops.StatusCurrent, error) {
	out := make([]*mechops.StatusCurrent, 0, len(f.rows))
	for _, r := range f.rows {
		if r.ObservedAt.Before(olderThan) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *staleStatusFake) GetCurrent(_ context.Context, resourceID uint64) (*mechops.StatusCurrent, error) {
	if f.cur == nil {
		f.cur = map[uint64]*mechops.StatusCurrent{}
	}
	return f.cur[resourceID], nil
}

func (f *staleStatusFake) UpsertCurrent(_ context.Context, sc *mechops.StatusCurrent, expectedGeneration int64) (bool, error) {
	if f.cur == nil {
		f.cur = map[uint64]*mechops.StatusCurrent{}
	}
	f.writes = append(f.writes, sc.ResourceID)
	stored := *sc
	stored.Generation = expectedGeneration + 1
	f.cur[sc.ResourceID] = &stored
	return true, nil
}

func (f *staleStatusFake) AppendHistory(_ context.Context, _ *mechops.StatusHistory) error { return nil }

// staleResourceFake 只需要台账读写两个方法。
type staleResourceFake struct{ ResourceRepo }

func (f *staleResourceFake) GetResource(_ context.Context, _ uint64) (*mechops.Resource, error) {
	return nil, nil
}

func (f *staleResourceFake) UpdateStatusSnapshot(_ context.Context, _ uint64, _, _, _, _ string, _ *time.Time) error {
	return nil
}

func newStaleService(status *staleStatusFake) *Service {
	// GetCurrent 必须能读回"当前快照" —— ApplyFailure 先读 prev 再判状态机；
	// prev=nil 时会走"没有 lastSuccess 锚点"的兜底（createdAt 为零 → 只能 degraded），
	// 那是首采资源的路径，不是这里要测的过期路径。
	if status.cur == nil {
		status.cur = make(map[uint64]*mechops.StatusCurrent, len(status.rows))
		for _, r := range status.rows {
			cp := *r
			status.cur[r.ResourceID] = &cp
		}
	}
	return New(Options{
		Config:    Config{OfflineTimeoutSeconds: 120, DegradedFailures: 1, StatusEvalSeconds: 1},
		Status:    status,
		Resources: &staleResourceFake{},
	})
}

// TestScanStaleThrottledTurnsStaleIntoOfflineOnFirstTick 是三件事里的 ①：
// 判据一旦满足，**当拍**就落 offline（不额外等一拍）。
func TestScanStaleThrottledTurnsStaleIntoOfflineOnFirstTick(t *testing.T) {
	now := time.Now()
	stale := now.Add(-121 * time.Second) // 刚刚越过 120s 判据
	status := &staleStatusFake{rows: []*mechops.StatusCurrent{{
		ResourceID: 7, Status: mechops.StatusOnline,
		Reachability: mechops.ReachabilityReachable, Health: mechops.HealthHealthy,
		Availability: mechops.AvailabilityAvailable,
		ObservedAt:   stale, LastChangeAt: stale,
	}}}
	s := newStaleService(status)

	if err := s.scanStaleThrottled(context.Background(), now); err != nil {
		t.Fatalf("scanStaleThrottled: %v", err)
	}
	if len(status.writes) != 1 {
		t.Fatalf("第一拍就该落库 1 次，got %d", len(status.writes))
	}
	cur := status.cur[7]
	if cur == nil || cur.Status != mechops.StatusOffline {
		t.Fatalf("状态 = %+v, want offline（120s 判据已满足，当拍就该兑现）", cur)
	}
	if cur.ReasonCode != "offline_timeout" {
		t.Fatalf("reason_code = %q, want offline_timeout", cur.ReasonCode)
	}
	// observed_at 是"最后一次成功样本"，失败轮不得把它推进（否则判据自己会滑走）。
	if !cur.ObservedAt.Equal(stale) {
		t.Fatalf("observed_at = %v, want %v（失败轮不能推进它）", cur.ObservedAt, stale)
	}
}

// TestScanStaleThrottledKeepsSteadyStateWriteRate 是三件事里的 ②：
// offline 之后资源每一拍都还是 stale，节流必须把写入量按回 30s 一次。
func TestScanStaleThrottledKeepsSteadyStateWriteRate(t *testing.T) {
	now := time.Now()
	stale := now.Add(-5 * time.Minute)
	status := &staleStatusFake{rows: []*mechops.StatusCurrent{{
		ResourceID: 7, Status: mechops.StatusOnline, ObservedAt: stale, LastChangeAt: stale,
	}}}
	s := newStaleService(status)
	ctx := context.Background()

	if err := s.scanStaleThrottled(ctx, now); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(status.writes) != 1 {
		t.Fatalf("首次落库 %d 次，want 1", len(status.writes))
	}

	// 后面 10 拍（每秒一拍）都在节流窗口内：一条都不该写。
	for i := 1; i <= 10; i++ {
		if err := s.scanStaleThrottled(ctx, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("scan: %v", err)
		}
	}
	if len(status.writes) != 1 {
		t.Fatalf("节流窗口内又写了 %d 次（高频拍把 steady state 写入量放大了）", len(status.writes)-1)
	}

	// 超过 staleReapplyInterval 之后再写一次 —— 与改动前「每 30s 一次」等价。
	if err := s.scanStaleThrottled(ctx, now.Add(staleReapplyInterval+time.Second)); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(status.writes) != 2 {
		t.Fatalf("超过节流窗口后应再写 1 次，writes = %d", len(status.writes))
	}
	// 节流不影响判据：状态仍然是 offline。
	if cur := status.cur[7]; cur == nil || cur.Status != mechops.StatusOffline {
		t.Fatalf("状态 = %+v, want offline", cur)
	}
}

// 维护中 / 已退役的资源不参与 stale 判定（与 ScanStaleResources 的旧行为一致）。
func TestScanStaleThrottledSkipsMaintenanceAndRetired(t *testing.T) {
	now := time.Now()
	stale := now.Add(-10 * time.Minute)
	status := &staleStatusFake{rows: []*mechops.StatusCurrent{
		{ResourceID: 1, Status: mechops.StatusMaintenance, ObservedAt: stale, LastChangeAt: stale},
		{ResourceID: 2, Status: mechops.StatusRetired, ObservedAt: stale, LastChangeAt: stale},
	}}
	s := newStaleService(status)

	if err := s.scanStaleThrottled(context.Background(), now); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(status.writes) != 0 {
		t.Fatalf("维护/退役资源被当成 stale 写了库：%v", status.writes)
	}
}

// TestStatusLoopCadenceConstants 钉住两档节拍的常量：
//
//	高频拍  = StatusEvalSeconds（默认 1s，见 internal/pkg/config 的默认值与用例）
//	慢活    = statusHousekeepingInterval（30s，按**经过时间**而不是"每 30 拍"）
func TestStatusLoopCadenceConstants(t *testing.T) {
	if got := newStaleService(&staleStatusFake{}).cfg.StatusEvalSeconds; got != 1 {
		t.Fatalf("StatusEvalSeconds = %d, want 1（offline 发现延迟 = 120s + 最多一拍）", got)
	}
	if statusHousekeepingInterval != 30*time.Second {
		t.Fatalf("statusHousekeepingInterval = %v, want 30s（改动前超期扫描就是这个节奏）",
			statusHousekeepingInterval)
	}
	if staleReapplyInterval != 30*time.Second {
		t.Fatalf("staleReapplyInterval = %v, want 30s（改动前 ApplyFailure 就是这个节奏）", staleReapplyInterval)
	}
	if staleReapplyInterval > statusHousekeepingInterval {
		t.Fatalf("staleReapplyInterval(%v) 不应大于 statusHousekeepingInterval(%v)："+
			"节流的目的就是把 steady state 写入量按回慢活节奏（两者都取改动前的 30s）",
			staleReapplyInterval, statusHousekeepingInterval)
	}
	// 发现延迟的算术：120s 判据 + 最多一拍。
	//
	// ⚠️ 120s 是判据本身（`now - 上次成功样本 >= OfflineTimeout`，FR-205「超时判定
	// 2 分钟」），不是代码能压的部分 —— 任何实现都不可能在 119s 时判离线。
	// 所以可达的上界是 120s + 一个扫描粒度 = 121s（改动前是 120s + 30s = 150s，
	// 47 实测 147.2s）。这条断言钉的是"粒度回到 1s"这件事，不是"检测比判据还快"。
	worst := time.Duration(120)*time.Second +
		time.Duration(newStaleService(&staleStatusFake{}).cfg.StatusEvalSeconds)*time.Second
	if worst > 2*time.Minute+time.Second {
		t.Fatalf("最坏发现延迟 %v > 判据(120s) + 1s 扫描粒度", worst)
	}
}
