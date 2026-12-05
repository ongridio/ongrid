package acceptance

// SRS 8.1 #48 — NFR-03「Edge 断网期间样本不丢」+ S-14 有界缓冲.
//
// 观测面：SRS 的判据是「两侧 `target_key + observed_at` 去重后的样本数差」，
// 两侧 = Edge 产出 vs Manager 收到。本用例把 Manager 侧换成 fake Pusher ——
// S-14 的隧道出口本来就可注入（`mechops.New(pusher, edgeID, log)`），
// 所以断言的是「Edge 交给 tunnel 的样本集合」，这正是「不丢」的实际判定面。
//
// Manager 侧那三项（`/collect/health` 的 `gap_since/gap_until`、缺口期
// `status=unknown` 且不为 `offline`、`absent()` P1 增量 =0）需要真实
// Edge↔Manager 链路，属 e2e 范畴，见 TestSRS81_48_ManagerSideNote。
//
// 两个场景必须分开（上限不同，结论相反）：
//   ① 全量 30min ≈6.4 万样本 < 30 万默认上限 → `buffer_overflow` 必须 =0；
//   ② 上限注入 10,000 且投 12,000 → `buffer_overflow` 必须 =true，最旧被淘汰。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	edgemechops "github.com/ongridio/ongrid/internal/edgeagent/plugins/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// fakeTunnelPusher stands in for the Manager across a simulated outage.
//
// `down` is a switch, NOT a "fail the next N calls" counter: while the tunnel is
// offline every PushRound issues two calls (flush the backlog first, then the
// fresh batch), so a counter-based fake drifts out of phase with the code.
type fakeTunnelPusher struct {
	mu     sync.Mutex
	down   bool
	frames [][]tunnel.PromSample
}

func (p *fakeTunnelPusher) Call(_ context.Context, method string, req, resp any) error {
	if method != tunnel.MethodPushPromSamples {
		return nil
	}
	in, ok := req.(tunnel.PushPromSamplesRequest)
	if !ok {
		return errors.New("unexpected push request type")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		return errors.New("tunnel down (simulated offline edge)")
	}
	p.frames = append(p.frames, in.Samples)
	// S-9: the edge treats Accepted:0 as a failure, so a healthy Manager must
	// echo the batch size back.
	if r, ok := resp.(*tunnel.PushPromSamplesResponse); ok {
		r.Accepted = len(in.Samples)
	}
	return nil
}

func (p *fakeTunnelPusher) setDown(down bool) {
	p.mu.Lock()
	p.down = down
	p.mu.Unlock()
}

// delivered returns every sample the transport received, frame by frame.
func (p *fakeTunnelPusher) delivered() [][]tunnel.PromSample {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]tunnel.PromSample, len(p.frames))
	copy(out, p.frames)
	return out
}

// outageRound builds one collection round of samples. TsMs values continue
// across rounds so the whole outage is a strictly increasing sequence — the
// same shape as a real 60s cadence.
func outageRound(resourceID uint64, n int, baseMs int64) []edgemechops.Sample {
	out := make([]edgemechops.Sample, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, edgemechops.Sample{
			Metric: "mechops_server_cpu_usage_pct",
			Value:  float64(i),
			Ts:     time.UnixMilli(baseMs + int64(i)),
		})
	}
	return out
}

func bufferTestTarget() edgemechops.Target {
	return edgemechops.Target{
		ID: "fx-offline-1", ResourceID: 9001, ResourceType: "server",
		SiteCode: "S1", SectionCode: "G3", Interval: 60,
	}
}

const outageEpochMs = int64(1_700_000_000_000)

// TestSRS81_48_OfflineWindowNoLoss is SRS 8.1 #48 支 (a): 断网一整段、恢复后
// 「两侧样本数差 = 0」。
//
// 30min × 33 样本/s ≈ 60,000，取 480 轮 × 133 = 63,840（与 SRS 的「≈64,000
// 样本，与生产 30min 等量」一致），全程不触碰 30 万 / 64MiB 上限。
func TestSRS81_48_OfflineWindowNoLoss(t *testing.T) {
	restore := edgemechops.SetBufferLimits(
		edgemechops.DefaultBufferMaxSamples, edgemechops.DefaultBufferMaxBytes)
	defer restore()

	const rounds, perRound = 480, 133
	const produced = rounds * perRound // 63,840

	pusher := &fakeTunnelPusher{down: true}
	plugin := edgemechops.New(pusher, func() uint64 { return 7 }, nil)
	target := bufferTestTarget()
	ctx := context.Background()

	var want []int64
	for i := 0; i < rounds; i++ {
		batch := outageRound(target.ResourceID, perRound, outageEpochMs+int64(i*perRound))
		for _, s := range batch {
			want = append(want, s.Ts.UnixMilli())
		}
		if err := plugin.PushRound(ctx, target, batch); err == nil {
			t.Fatalf("第 %d 轮：断网期间 push 竟然成功", i+1)
		}
	}

	// 断网期间：样本全部留缓冲，且 6.4 万 << 30 万，溢出必须为 0。
	health := plugin.HealthSnapshot()
	if health.BufferDepth != produced {
		t.Fatalf("BufferDepth = %d, want %d（断网期间不得丢样本）", health.BufferDepth, produced)
	}
	if health.BufferOverflow {
		t.Errorf("BufferOverflow = true，want false（%d 样本 < %d 默认上限）",
			produced, edgemechops.DefaultBufferMaxSamples)
	}

	// 恢复：推一次空轮，flush 把整段积压发出去。
	pusher.setDown(false)
	if err := plugin.PushRound(ctx, target, nil); err != nil {
		t.Fatalf("恢复后 flush: %v", err)
	}
	if got := plugin.HealthSnapshot().BufferDepth; got != 0 {
		t.Fatalf("恢复后 BufferDepth = %d, want 0（积压必须清空）", got)
	}

	// 两侧去重后数量差 = 0：按 (resource_id, observed_at) 建键。
	got := map[[2]int64]int{}
	var delivered int
	for _, frame := range pusher.delivered() {
		for _, s := range frame {
			got[[2]int64{parseResourceID(s.Labels["resource_id"]), s.TsMs}]++
			delivered++
		}
	}
	if delivered != len(want) {
		t.Fatalf("送达 %d 条，want %d（差值 =0 是 NFR-03 的判据）", delivered, len(want))
	}
	var missing, duplicated int
	for _, ts := range want {
		switch got[[2]int64{int64(target.ResourceID), ts}] {
		case 0:
			missing++
		case 1:
		default:
			duplicated++
		}
	}
	if missing != 0 || duplicated != 0 {
		t.Fatalf("缺失 %d 条 / 重复 %d 条，want 0 / 0（断网样本必须一条不少且不重）", missing, duplicated)
	}
	// 每一帧内部必须按 observed_at 升序（重放的有序性）。
	for i, frame := range pusher.delivered() {
		for j := 1; j < len(frame); j++ {
			if frame[j].TsMs < frame[j-1].TsMs {
				t.Fatalf("第 %d 帧内乱序：index %d 的 %d 出现在 %d 之后",
					i+1, j, frame[j].TsMs, frame[j-1].TsMs)
			}
		}
	}
	t.Logf("info: 断网 %d 轮灌入 %d 条，恢复后送达 %d 条、帧数 %d、零丢失零重复",
		rounds, produced, delivered, len(pusher.delivered()))
}

// TestSRS81_48_OverflowEvictsOldest is SRS 8.1 #48 支 (b): 把上限注入为
// 10,000 样本，投 12,000 → `buffer_overflow` = true，且**最旧样本被淘汰**、
// 最新样本必须还在。
func TestSRS81_48_OverflowEvictsOldest(t *testing.T) {
	const ceiling = 10_000
	restore := edgemechops.SetBufferLimits(ceiling, 0)
	defer restore()

	const total, perRound = 12_000, 1_000
	evictedWant := int64(total - ceiling) // 最旧的 2,000 条

	pusher := &fakeTunnelPusher{down: true}
	plugin := edgemechops.New(pusher, func() uint64 { return 7 }, nil)
	target := bufferTestTarget()
	ctx := context.Background()

	var want []int64
	for i := 0; i < total/perRound; i++ {
		batch := outageRound(target.ResourceID, perRound, outageEpochMs+int64(i*perRound))
		for _, s := range batch {
			want = append(want, s.Ts.UnixMilli())
		}
		if err := plugin.PushRound(ctx, target, batch); err == nil {
			t.Fatalf("第 %d 轮：断网期间 push 竟然成功", i+1)
		}
	}

	health := plugin.HealthSnapshot()
	if !health.BufferOverflow {
		t.Fatalf("BufferOverflow = false，want true（投 %d 条 > 上限 %d）", total, ceiling)
	}
	if health.BufferDepth != ceiling {
		t.Fatalf("BufferDepth = %d, want %d（上限内应尽量多留）", health.BufferDepth, ceiling)
	}

	pusher.setDown(false)
	if err := plugin.PushRound(ctx, target, nil); err != nil {
		t.Fatalf("恢复后 flush: %v", err)
	}

	var delivered []int64
	for _, frame := range pusher.delivered() {
		for _, s := range frame {
			delivered = append(delivered, s.TsMs)
		}
	}
	if len(delivered) != ceiling {
		t.Fatalf("送达 %d 条，want %d（上限内样本必须全送）", len(delivered), ceiling)
	}
	seen := make(map[int64]bool, len(delivered))
	for _, ts := range delivered {
		seen[ts] = true
	}
	// 最旧被淘汰：最早的那批不得出现。
	if seen[want[0]] {
		t.Errorf("最旧样本 ts=%d 仍被送达 —— 溢出时必须淘汰最旧（SRS #48 支 b）", want[0])
	}
	var oldSurvived, newLost int
	for i := int64(0); i < evictedWant; i++ {
		if seen[want[i]] {
			oldSurvived++
		}
	}
	for i := len(want) - int(evictedWant); i < len(want); i++ {
		if !seen[want[i]] {
			newLost++
		}
	}
	if oldSurvived != 0 || newLost != 0 {
		t.Errorf("应淘汰最旧的 %d 条：其中 %d 条仍被送达；同时最新 %d 条中被丢了 %d 条 —— "+
			"淘汰按「位置」而非「observed_at」进行（缓冲区被流式重排过）",
			evictedWant, oldSurvived, evictedWant, newLost)
	}
	// 最新样本必须还在。
	newest := want[len(want)-1]
	if !seen[newest] {
		t.Fatalf("最新样本 ts=%d 被淘汰了 —— 溢出不允先丢新数据", newest)
	}
	t.Logf("info: 上限 %d，投 %d 条，溢出淘汰 %d 条，恢复后送达 %d 条",
		ceiling, total, evictedWant, len(delivered))
}

// TestSRS81_48_ManagerSideNote records the half of #48 that B 方案 cannot reach:
// the fake Pusher is the Manager's stand-in, so the Manager-side observations
// (`gap_since/gap_until` one segment, gap-window `status=unknown` and not
// `offline`, `absent()` P1 increment =0) need a real Edge↔Manager run.
func TestSRS81_48_ManagerSideNote(t *testing.T) {
	t.Log("未验证（e2e 范畴）：#48 的 Manager 侧三项 —— `/collect/health` 的 " +
		"gap_since/gap_until =1 段、缺口期 status=unknown 且不为 offline、" +
		"absent() 规则 P1 增量 =0 —— 需要真实 Edge↔Manager 链路。" +
		"Edge 侧「断网不丢 + 溢出淘汰最旧」已由本文件两个用例覆盖。")
}

// parseResourceID is the label → id conversion the Edge writes as a string.
func parseResourceID(s string) int64 {
	var n int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return -1
		}
		n = n*10 + int64(s[i]-'0')
	}
	return n
}
