package mechops

// S-14 — bounded edge-side ring buffer for metric samples.
//
// The Edge collects into a pusher that talks to the manager over the tunnel.
// Before this buffer existed a failed push (tunnel down, manager restarting,
// NFR-03「离线不丢」) simply dropped the round. The buffer holds the pending
// samples so the next successful push drains the backlog first.
//
// Capacity (S-14 budget, "first limit wins" between count and bytes):
//
//	250 targets × 8 metrics / 60s ≈ 33 samples/s
//	30 min  ≈ 60k samples ≈ 11.4 MB      (well under both limits)
//	2.5 h   ≈ 300k samples ≈ 57 MB       → count/byte ceiling reached
//	30s-class stations double the rate  → ceiling at ≈ 1.25 h
//
// So a 250-target, 60s-class edge survives a ~2.5h outage; 30s-class stations
// survive ~1.25h. Beyond that the OLDEST samples are evicted (a monitoring
// buffer must prefer fresh data over a complete history) and the eviction is
// counted in mechops_edge_buffer_overflow_total + PluginHealth.BufferOverflow.
//
// Concurrency: every collect goroutine (maxConcurrent = 20) may enqueue, and
// the plugin's flush path drains. All buffer state is guarded by a single
// mutex; the drain uses TakeAll so a slow push never holds the lock during I/O.

import (
	"sort"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

const (
	// DefaultBufferMaxSamples / DefaultBufferMaxBytes are the S-14 defaults.
	DefaultBufferMaxSamples = 300_000
	DefaultBufferMaxBytes   = 64 << 20 // 64 MiB

	// sampleOverhead approximates the per-sample bookkeeping (labels + TsMs +
	// slice header) so the byte budget counts something even when every sample
	// carries a tiny value. It is deliberately conservative.
	sampleOverhead = 128
)

// bufferLimits are package-level so a test (or a capacity-tuned build) can
// shrink them without an env var (S-12: no new ONGRID_MECHOPS_* knob).
var (
	bufferLimitMu     sync.RWMutex
	bufferMaxSamples  = DefaultBufferMaxSamples
	bufferMaxBytes    = DefaultBufferMaxBytes
)

// SetBufferLimits overrides the ring buffer ceilings. Values <= 0 restore the
// default for that dimension. Returns a restore func for defer-based tests.
func SetBufferLimits(maxSamples, maxBytes int) func() {
	bufferLimitMu.Lock()
	prevSamples, prevBytes := bufferMaxSamples, bufferMaxBytes
	if maxSamples > 0 {
		bufferMaxSamples = maxSamples
	}
	if maxBytes > 0 {
		bufferMaxBytes = maxBytes
	}
	bufferLimitMu.Unlock()
	return func() {
		bufferLimitMu.Lock()
		bufferMaxSamples, bufferMaxBytes = prevSamples, prevBytes
		bufferLimitMu.Unlock()
	}
}

func currentBufferLimits() (int, int) {
	bufferLimitMu.RLock()
	defer bufferLimitMu.RUnlock()
	return bufferMaxSamples, bufferMaxBytes
}

// bufferedSample is one pending sample plus its accounted size.
type bufferedSample struct {
	sample tunnel.PromSample
	size   int
}

// edgeBuffer is the bounded FIFO ring. Items are appended at the tail and
// evicted from the head (oldest first).
type edgeBuffer struct {
	mu      sync.Mutex
	items   []bufferedSample
	bytes   int
	evicted uint64    // cumulative samples dropped by eviction
	lastAt  time.Time // wall clock of the newest eviction (health/UI)
}

func newEdgeBuffer() *edgeBuffer { return &edgeBuffer{} }

// bufferMetrics is the optional Prometheus surface of the ring buffer. It is
// nil until SetMetricsRegisterer is called, so a build without an edge
// registry (and every unit test) stays allocation-free.
type bufferMetrics struct {
	overflow prometheus.Collector
	depth    prometheus.Collector
}

// registerOn exports mechops_edge_buffer_overflow_total (cumulative evicted
// samples) and mechops_edge_buffer_depth (current backlog). Both are
// label-free on purpose: one mechops plugin per edge process keeps
// cardinality at 1. Overridable for tests via the second call.
func (b *edgeBuffer) registerOn(reg prometheus.Registerer) (*bufferMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	// CounterFunc / GaugeFunc pull the value at scrape time, so the hot path
	// never touches the registry.
	m := &bufferMetrics{
		overflow: prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "mechops_edge_buffer_overflow_total",
			Help: "Metric samples evicted from the mechops edge ring buffer because it hit its sample/byte ceiling (S-14).",
		}, func() float64 {
			total, _ := b.Overflow()
			return float64(total)
		}),
		depth: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "mechops_edge_buffer_depth",
			Help: "Metric samples currently held in the mechops edge ring buffer while the tunnel is down (S-14).",
		}, func() float64 {
			return float64(b.Depth())
		}),
	}
	for _, collector := range []prometheus.Collector{m.overflow, m.depth} {
		if err := reg.Register(collector); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// sampleSize estimates the accounted size of one sample.
func sampleSize(s tunnel.PromSample) int {
	size := sampleOverhead + len(s.Name)
	for k, v := range s.Labels {
		size += len(k) + len(v) + 4
	}
	return size
}

// Enqueue appends a batch at the tail, evicting the oldest samples until both
// ceilings hold. Returns how many samples were evicted by THIS call.
func (b *edgeBuffer) Enqueue(samples []tunnel.PromSample) int {
	if b == nil || len(samples) == 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.appendLocked(samples)
	return b.evictLocked()
}

// EnqueueFront puts a batch back at the HEAD, preserving order.
//
// D-23: the flush-replay path drains a batch, fails to send it, and must put it
// back **in front**. Appending instead (what Enqueue does) rotates the ring:
// with a backlog larger than one flush batch, round N's older samples end up
// behind round N+1's newer ones, so `items[0]` stops being the oldest sample
// and eviction silently becomes positional ("drop whatever is at the head")
// instead of chronological. The ring then loses mid-age samples while KEEPING
// the oldest — the exact opposite of what SRS 8.1 #48 (b) requires, and worst
// at the moment it matters (a long outage crossing the sample ceiling).
func (b *edgeBuffer) EnqueueFront(samples []tunnel.PromSample) int {
	if b == nil || len(samples) == 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	head := make([]bufferedSample, 0, len(samples)+len(b.items))
	for _, s := range samples {
		size := sampleSize(s)
		head = append(head, bufferedSample{sample: s, size: size})
		b.bytes += size
	}
	b.items = append(head, b.items...)
	return b.evictLocked()
}

// appendLocked adds samples at the tail. Caller holds b.mu.
func (b *edgeBuffer) appendLocked(samples []tunnel.PromSample) {
	for _, s := range samples {
		size := sampleSize(s)
		b.items = append(b.items, bufferedSample{sample: s, size: size})
		b.bytes += size
	}
}

// evictLocked drops head samples until both ceilings hold. Caller holds b.mu.
func (b *edgeBuffer) evictLocked() int {
	maxSamples, maxBytes := currentBufferLimits()
	evicted := 0
	for len(b.items) > 1 && (len(b.items) > maxSamples || b.bytes > maxBytes) {
		oldest := b.items[0]
		b.items = b.items[1:]
		b.bytes -= oldest.size
		evicted++
	}
	if evicted > 0 {
		b.evicted += uint64(evicted)
		b.lastAt = time.Now()
	}
	return evicted
}

// Drain removes and returns up to max oldest-first samples, ordered by the
// sample timestamp so a backlog spanning several collection rounds replays in
// observed order. max <= 0 drains everything.
func (b *edgeBuffer) Drain(max int) []tunnel.PromSample {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if len(b.items) == 0 {
		b.mu.Unlock()
		return nil
	}
	take := len(b.items)
	if max > 0 && max < take {
		take = max
	}
	out := make([]tunnel.PromSample, 0, take)
	for i := 0; i < take; i++ {
		out = append(out, b.items[i].sample)
		b.bytes -= b.items[i].size
	}
	b.items = append([]bufferedSample(nil), b.items[take:]...)
	b.mu.Unlock()

	sort.SliceStable(out, func(i, j int) bool { return out[i].TsMs < out[j].TsMs })
	return out
}

// Depth reports the number of buffered samples.
func (b *edgeBuffer) Depth() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.items)
}

// Overflow reports the cumulative evicted-sample count and whether any
// eviction happened since the previous call (the health flag is "sticky" for
// one heartbeat: once data is lost the operator must see it).
func (b *edgeBuffer) Overflow() (total uint64, overflowed bool) {
	if b == nil {
		return 0, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.evicted, b.evicted > 0
}

// Bytes reports the accounted byte size of the buffer (tests / diagnostics).
func (b *edgeBuffer) Bytes() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytes
}
