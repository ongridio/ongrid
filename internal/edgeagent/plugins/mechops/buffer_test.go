package mechops

// S-14 ring-buffer tests. Run with -race: the buffer is touched by the collect
// goroutines (20 max) and the push/flush path concurrently.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// scriptPusher records calls and fails on demand.
type scriptPusher struct {
	mu           sync.Mutex
	calls        [][]tunnel.PromSample
	failures     int  // fail the next N calls
	down         bool // fail every call until cleared
	acceptedZero bool
}

func (p *scriptPusher) Call(_ context.Context, method string, req, resp any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if method != tunnel.MethodPushPromSamples {
		return nil
	}
	in := req.(tunnel.PushPromSamplesRequest)
	if p.down {
		return errors.New("tunnel down")
	}
	if p.failures > 0 {
		p.failures--
		return errors.New("tunnel down")
	}
	p.calls = append(p.calls, in.Samples)
	if r, ok := resp.(*tunnel.PushPromSamplesResponse); ok {
		if p.acceptedZero {
			r.Accepted = 0
		} else {
			r.Accepted = len(in.Samples)
		}
	}
	return nil
}

func (p *scriptPusher) sampleCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.calls {
		n += len(c)
	}
	return n
}

func newTestPlugin(pusher Pusher) *Plugin {
	return New(pusher, func() uint64 { return 7 }, nil)
}

// sampleTarget is a minimal target for push calls.
func sampleTarget() Target {
	return Target{ID: "t1", ResourceID: 1, ResourceType: "server", Interval: 60}
}

func samples(n int, baseMs int64) []Sample {
	out := make([]Sample, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Sample{Metric: "mechops_server_cpu_usage_pct", Value: float64(i), Ts: time.UnixMilli(baseMs + int64(i))})
	}
	return out
}

// TestBufferKeepsSamplesWhenPushFails is the NFR-03 contract: a failed push
// must retain the round instead of dropping it.
func TestBufferKeepsSamplesWhenPushFails(t *testing.T) {
	pusher := &scriptPusher{failures: 1}
	plugin := newTestPlugin(pusher)

	if err := plugin.push(context.Background(), sampleTarget(), samples(10, 1000)); err == nil {
		t.Fatal("push with failing tunnel returned nil error")
	}
	if got := plugin.buf.Depth(); got != 10 { // push() buffers exactly the batch it could not send
		t.Fatalf("buffer depth after failed push = %d, want 10", got)
	}

	// Next successful push drains the backlog first.
	if err := plugin.push(context.Background(), sampleTarget(), samples(5, 5000)); err != nil {
		t.Fatalf("second push: %v", err)
	}
	if got := plugin.buf.Depth(); got != 0 {
		t.Fatalf("buffer depth after recovery = %d, want 0", got)
	}
	if got := pusher.sampleCount(); got != 15 {
		t.Fatalf("delivered samples = %d, want 15 (10 backlog + 5 fresh)", got)
	}
	// The backlog must go FIRST, in observed order, before the fresh batch.
	pusher.mu.Lock()
	first := pusher.calls[0]
	pusher.mu.Unlock()
	if len(first) != 10 {
		t.Fatalf("first delivered batch = %d samples, want the 10 backlog samples", len(first))
	}
	for i := 1; i < len(first); i++ {
		if first[i].TsMs < first[i-1].TsMs {
			t.Fatalf("backlog replay out of order: %v", first)
		}
	}
}

// TestBufferEvictsOldestAndCountsOverflow pins the ceiling behaviour: over the
// configured limits the OLDEST samples go, and the eviction is counted.
func TestBufferEvictsOldestAndCountsOverflow(t *testing.T) {
	restore := SetBufferLimits(5, 0) // 5 samples, byte limit untouched
	defer restore()

	buf := newEdgeBuffer()
	for i := 0; i < 3; i++ {
		buf.Enqueue([]tunnel.PromSample{
			{Name: "m", Value: float64(i * 10), TsMs: int64(1000 + i*10)},
			{Name: "m", Value: float64(i*10 + 1), TsMs: int64(1001 + i*10)},
		})
	}
	if got := buf.Depth(); got != 5 {
		t.Fatalf("depth = %d, want 5 (ceiling)", got)
	}
	total, overflowed := buf.Overflow()
	if !overflowed || total != 1 {
		t.Fatalf("overflow = (%d, %v), want (1, true)", total, overflowed)
	}
	// The oldest sample (TsMs=1000) must be gone; the newest must survive.
	drained := buf.Drain(0)
	if len(drained) != 5 {
		t.Fatalf("drained = %d, want 5", len(drained))
	}
	// 6 samples enqueued, ceiling 5 → exactly the single oldest (TsMs=1000) went.
	if drained[0].TsMs != 1001 {
		t.Fatalf("oldest surviving sample TsMs = %d, want 1001 (evicted oldest)", drained[0].TsMs)
	}
	for i := 1; i < len(drained); i++ {
		if drained[i].TsMs < drained[i-1].TsMs {
			t.Fatalf("drain is not ascending by observed_at: %v", drained)
		}
	}
}

// TestBufferByteCeiling also exercises the byte budget.
func TestBufferByteCeiling(t *testing.T) {
	restore := SetBufferLimits(0, 2048)
	defer restore()

	buf := newEdgeBuffer()
	sample := tunnel.PromSample{
		Name: "mechops_business_app_health_status",
		Labels: map[string]string{
			"resource_id": "1", "resource_type": "business_app",
			"site_code": "S", "section_code": "A",
		},
		TsMs: 1,
	}
	for i := 0; i < 100; i++ {
		buf.Enqueue([]tunnel.PromSample{sample})
	}
	if buf.Bytes() > 2048 {
		t.Fatalf("buffer bytes = %d, want <= 2048", buf.Bytes())
	}
	if _, overflowed := buf.Overflow(); !overflowed {
		t.Fatal("byte ceiling never triggered an eviction")
	}
}

// TestBufferConcurrentEnqueueAndDrain is the -race test: many collect
// goroutines enqueue while another drains.
func TestBufferConcurrentEnqueueAndDrain(t *testing.T) {
	restore := SetBufferLimits(2000, 8<<20)
	defer restore()

	buf := newEdgeBuffer()
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				buf.Enqueue([]tunnel.PromSample{{
					Name: "m", TsMs: int64(worker*1000 + i),
				}})
			}
		}(w)
	}
	stop := make(chan struct{})
	var drained int
	var drainMu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			got := buf.Drain(17)
			drainMu.Lock()
			drained += len(got)
			drainMu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	// Let the writers finish, then stop the drainer.
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(stop)
	}()
	wg.Wait()

	drainMu.Lock()
	rest := buf.Depth()
	drainMu.Unlock()
	if drained+rest == 0 {
		t.Fatal("nothing was enqueued")
	}
	if rest > 2000 {
		t.Fatalf("buffer depth %d exceeded the ceiling", rest)
	}
}

// TestHealthSnapshotReportsBuffer keeps the operator-visible contract: depth
// and overflow travel with the heartbeat.
func TestHealthSnapshotReportsBuffer(t *testing.T) {
	restore := SetBufferLimits(2, 0)
	defer restore()

	plugin := newTestPlugin(&scriptPusher{failures: 5})
	for i := 0; i < 3; i++ {
		_ = plugin.push(context.Background(), sampleTarget(), samples(4, int64(1000+i)))
	}
	h := plugin.HealthSnapshot()
	if h.BufferDepth == 0 {
		t.Fatal("health.BufferDepth = 0, want > 0 while the tunnel is down")
	}
	if !h.BufferOverflow {
		t.Fatal("health.BufferOverflow = false, want true after evictions")
	}
}

// TestOfflineWindowDeliversEverySample is the #48 shape, driven exactly the way
// the acceptance harness will drive it: a fake Pusher that fails while the
// tunnel is "down", then succeeds, asserting that every sample produced during
// the outage is delivered — no loss, ascending observed_at.
func TestOfflineWindowDeliversEverySample(t *testing.T) {
	restore := SetBufferLimits(0, 0) // defaults
	defer restore()

	const rounds, perRound = 30, 10 // 300 samples over the "outage"
	pusher := &scriptPusher{down: true}
	plugin := newTestPlugin(pusher)
	target := sampleTarget()

	var produced []int64
	for i := 0; i < rounds; i++ {
		base := int64(1_000_000 + i*1000)
		batch := samples(perRound, base)
		for _, s := range batch {
			produced = append(produced, s.Ts.UnixMilli())
		}
		// Every round fails → buffered, nothing lost.
		if err := plugin.PushRound(context.Background(), target, batch); err == nil {
			t.Fatalf("round %d: push succeeded while the tunnel was down", i)
		}
	}
	if got := plugin.buf.Depth(); got != rounds*perRound {
		t.Fatalf("buffered = %d, want %d (nothing may be dropped inside the ceiling)", got, rounds*perRound)
	}

	// Tunnel recovers: the next round flushes the backlog and then sends itself.
	pusher.mu.Lock()
	pusher.down = false
	pusher.mu.Unlock()
	if err := plugin.PushRound(context.Background(), target, samples(perRound, 9_000_000)); err != nil {
		t.Fatalf("recovery push: %v", err)
	}
	if got := plugin.buf.Depth(); got != 0 {
		t.Fatalf("buffer depth after recovery = %d, want 0", got)
	}

	// Collect everything the transport received, in delivery order.
	pusher.mu.Lock()
	var delivered []int64
	for _, call := range pusher.calls {
		for _, s := range call {
			delivered = append(delivered, s.TsMs)
		}
	}
	pusher.mu.Unlock()

	if len(delivered) != len(produced)+perRound {
		t.Fatalf("delivered %d samples, want %d (outage %d + recovery round %d)",
			len(delivered), len(produced)+perRound, len(produced), perRound)
	}
	// The outage samples must all be present (no loss), and the backlog must
	// arrive in observed order.
	seen := make(map[int64]int, len(delivered))
	for _, ts := range delivered {
		seen[ts]++
	}
	for _, ts := range produced {
		if seen[ts] != 1 {
			t.Fatalf("sample ts=%d delivered %d times, want exactly 1 (no loss / no duplication)", ts, seen[ts])
		}
	}
	for i := 1; i < len(produced); i++ {
		if delivered[i] < delivered[i-1] {
			t.Fatalf("backlog not ascending at index %d: %d after %d", i, delivered[i], delivered[i-1])
		}
	}
}

// TestFlushFailureKeepsChronologicalOrder is the D-23 regression.
//
// With a backlog LARGER than one flush batch (bufferFlushBatch) and a ceiling
// below the total, a failed replay must put its batch back at the HEAD. If it
// is appended instead, the ring rotates and the head stops being the oldest
// sample, so overflow evicts mid-age samples while keeping the oldest ones.
func TestFlushFailureKeepsChronologicalOrder(t *testing.T) {
	restore := SetBufferLimits(10_000, 0)
	defer restore()

	const rounds, perRound = 12, 1000 // 12,000 total > 10,000 ceiling
	pusher := &scriptPusher{down: true}
	plugin := newTestPlugin(pusher)
	target := sampleTarget()

	var produced []int64
	for i := 0; i < rounds; i++ {
		batch := samples(perRound, int64(1_700_000_000_000)+int64(i*1000))
		for _, s := range batch {
			produced = append(produced, s.Ts.UnixMilli())
		}
		_ = plugin.PushRound(context.Background(), target, batch)
	}
	if got := plugin.buf.Depth(); got != 10_000 {
		t.Fatalf("buffer depth = %d, want 10_000 (ceiling)", got)
	}
	if total, overflowed := plugin.buf.Overflow(); !overflowed || total != 2000 {
		t.Fatalf("overflow = (%d, %v), want (2000, true)", total, overflowed)
	}

	pusher.mu.Lock()
	pusher.down = false
	pusher.mu.Unlock()
	if err := plugin.PushRound(context.Background(), target, nil); err != nil {
		t.Fatalf("recovery push: %v", err)
	}
	if got := plugin.buf.Depth(); got != 0 {
		t.Fatalf("buffer depth after recovery = %d, want 0", got)
	}

	pusher.mu.Lock()
	delivered := make(map[int64]int, 10_000)
	for _, call := range pusher.calls {
		for _, s := range call {
			delivered[s.TsMs]++
		}
	}
	pusher.mu.Unlock()

	if len(delivered) != 10_000 {
		t.Fatalf("delivered %d distinct samples, want 10_000", len(delivered))
	}
	// The 2000 oldest must be gone...
	for _, ts := range produced[:2000] {
		if delivered[ts] != 0 {
			t.Fatalf("ts=%d (旧样本) was delivered — overflow must drop the OLDEST", ts)
		}
	}
	// ...and every surviving sample must be present exactly once, newest intact.
	for _, ts := range produced[2000:] {
		if delivered[ts] != 1 {
			t.Fatalf("ts=%d delivered %d times, want exactly 1 (chronological eviction)", ts, delivered[ts])
		}
	}
	if delivered[produced[len(produced)-1]] != 1 {
		t.Fatal("newest sample missing")
	}
}
