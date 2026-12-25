package mechops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ongridio/ongrid/internal/edgeagent/plugins"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// Name is the plugin registry key; it must match
// model/edge.PluginNameMechOps.
const Name = "mechops"

const (
	defaultPushTimeout = 15 * time.Second
	// defaultMaxConcurrent is the default per-edge collection pool
	// (SRS 3.10.1 采集预算). FR-204: overridable via spec.max_concurrent >
	// ONGRID_MECHOPS_POOL_SIZE > this default.
	defaultMaxConcurrent = 20
	// maxConcurrent 是默认池大小的旧名字，保留给既有调用方/测试。
	maxConcurrent = defaultMaxConcurrent
	minPoolSize   = 1
	maxPoolSize   = 256
	poolSizeEnv   = "ONGRID_MECHOPS_POOL_SIZE"
	// MetricCollectPoolSaturated is emitted (value 1) on a round that had to
	// wait because all collection pool slots were busy. Manager maps
	// it to a P3 rule (collect_pool_saturated) and it must never be turned into
	// a device-offline sample: the device did not fail, the pool is busy.
	MetricCollectPoolSaturated = "mechops_collect_pool_saturated"
)

// Pusher is the tunnel call surface (matches tunnel.Client).
type Pusher interface {
	Call(ctx context.Context, method string, req, resp any) error
}

// EdgeIDProvider returns the registered edge id.
type EdgeIDProvider func() uint64

// Plugin implements plugins.Plugin for the mechops adapters.
type Plugin struct {
	pusher   Pusher
	edgeID   EdgeIDProvider
	registry *Registry
	log      *slog.Logger

	buf        *edgeBuffer
	flushMu    sync.Mutex
	bufMetrics *bufferMetrics

	mu          sync.Mutex
	cfg         plugins.PluginConfig
	wantRunning bool
	cancelRun   context.CancelFunc
	stoppedCh   chan struct{}
	health      plugins.PluginHealth
	targets     map[string]plugins.TargetHealth
	// stopEvents closes the FR-205 event listeners (syslog / SNMP trap). nil
	// when neither env var is set, which is the default configuration.
	stopEvents func()

	// Pool saturation observability (FR-204 / P2-1). poolSaturatedTotal counts
	// every round that had to wait for a pool slot; poolSaturated is mirrored
	// on the edge Prometheus registry when SetMetricsRegisterer is called.
	poolSaturatedTotal atomic.Uint64
	poolSaturated      prometheus.Counter
}

// New builds the plugin with the built-in adapter registry.
func New(pusher Pusher, edgeID EdgeIDProvider, log *slog.Logger) *Plugin {
	if log == nil {
		log = slog.Default()
	}
	if edgeID == nil {
		edgeID = func() uint64 { return 0 }
	}
	return &Plugin{
		pusher: pusher, edgeID: edgeID, registry: DefaultRegistry(),
		buf:     newEdgeBuffer(),
		log:     log.With(slog.String("plugin", Name)),
		targets: map[string]plugins.TargetHealth{},
		health: plugins.PluginHealth{
			Name: Name, State: plugins.StateStopped, UpdatedAt: time.Now(),
		},
	}
}

// Name returns the registry key.
func (p *Plugin) Name() string { return Name }

// SetMetricsRegisterer exports the S-14 buffer counters on the edge process
// registry. Optional: the plugin works without it (PluginHealth still reports
// depth / overflow through the heartbeat).
func (p *Plugin) SetMetricsRegisterer(reg prometheus.Registerer) error {
	m, err := p.buf.registerOn(reg)
	if err != nil {
		return err
	}
	counter := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_collect_pool_saturated_total",
		Help: "Collection rounds that had to wait because all collection pool slots were busy.",
	})
	if rerr := reg.Register(counter); rerr != nil {
		var already prometheus.AlreadyRegisteredError
		if ok := errors.As(rerr, &already); ok {
			if existing, ok := already.ExistingCollector.(prometheus.Counter); ok {
				counter = existing
			}
		}
	}
	p.mu.Lock()
	p.bufMetrics = m
	p.poolSaturated = counter
	p.mu.Unlock()
	return nil
}

// PoolSaturatedTotal reports how many collection rounds had to wait for a
// pool slot. Exported for tests and heartbeat diagnostics.
func (p *Plugin) PoolSaturatedTotal() uint64 { return p.poolSaturatedTotal.Load() }

func (p *Plugin) recordPoolSaturation() {
	p.poolSaturatedTotal.Add(1)
	p.mu.Lock()
	c := p.poolSaturated
	p.mu.Unlock()
	if c != nil {
		c.Inc()
	}
}

// Registry exposes the adapter registry (diagnostics / tests).
func (p *Plugin) Registry() *Registry { return p.registry }

// Configure validates and stores the pushed target list.
func (p *Plugin) Configure(cfg plugins.PluginConfig) error {
	targets, err := parseSpec(cfg.Spec)
	if err != nil {
		return err
	}
	for _, t := range targets {
		adapter, ok := p.registry.Lookup(t.AdapterKey, t.Protocol)
		if !ok {
			return fmt.Errorf("mechops: no adapter for protocol %q (target %s)", t.Protocol, t.ID)
		}
		if err := adapter.Validate(t.Spec); err != nil {
			return fmt.Errorf("mechops: target %s: %w", t.ID, err)
		}
	}
	p.mu.Lock()
	p.cfg = cfg
	p.resetTargetsLocked(targets)
	p.mu.Unlock()
	return nil
}

// Start launches one goroutine per enabled target.
func (p *Plugin) Start(ctx context.Context) error {
	p.mu.Lock()
	if p.wantRunning {
		p.mu.Unlock()
		return nil
	}
	p.wantRunning = true
	runCtx, cancel := context.WithCancel(ctx)
	p.cancelRun = cancel
	p.stoppedCh = make(chan struct{})
	stopped := p.stoppedCh
	cfgCopy := p.cfg
	p.mu.Unlock()

	go p.run(runCtx, cfgCopy, stopped)
	// FR-205: the event-priority channel (syslog / SNMPv2c trap) is opt-in via
	// env and lives for exactly one run — a reconfigure restarts the plugin, so
	// the listeners always match the target list currently in effect.
	if targets, terr := parseSpec(cfgCopy.Spec); terr == nil {
		stop := p.startEventListeners(runCtx, targets)
		p.mu.Lock()
		p.stopEvents = stop
		p.mu.Unlock()
	} else {
		p.log.Warn("mechops: event listeners skipped — spec unparsable", slog.Any("err", terr))
	}
	p.setState(plugins.StateRunning, nil)
	return nil
}

// Stop cancels every target goroutine and waits for the round to drain.
func (p *Plugin) Stop(ctx context.Context) error {
	p.mu.Lock()
	if !p.wantRunning {
		p.mu.Unlock()
		return nil
	}
	p.wantRunning = false
	cancel := p.cancelRun
	stopped := p.stoppedCh
	// FR-205: take the event-listener closer with the same critical section so
	// a Stop racing a Start cannot leave a socket bound after the plugin is
	// reported stopped.
	stopEvents := p.stopEvents
	p.stopEvents = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if stopEvents != nil {
		stopEvents()
	}
	select {
	case <-stopped:
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		p.log.Warn("mechops stop timeout")
	}
	p.setState(plugins.StateStopped, nil)
	return nil
}

// HealthSnapshot reports plugin state plus per-target health.
func (p *Plugin) HealthSnapshot() plugins.PluginHealth {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := p.health
	h.UpdatedAt = time.Now()
	// S-14: buffer state travels with the heartbeat so the manager can show
	// "this edge lost data" without a separate RPC.
	h.BufferDepth = p.buf.Depth()
	if _, overflowed := p.buf.Overflow(); overflowed {
		h.BufferOverflow = true
	}
	h.Targets = make([]plugins.TargetHealth, 0, len(p.targets))
	for _, th := range p.targets {
		h.Targets = append(h.Targets, th)
	}
	sort.Slice(h.Targets, func(i, j int) bool { return h.Targets[i].ID < h.Targets[j].ID })
	return h
}

func (p *Plugin) run(ctx context.Context, cfg plugins.PluginConfig, stopped chan struct{}) {
	defer close(stopped)
	defer func() {
		if r := recover(); r != nil {
			p.log.Error("mechops panic recovered",
				slog.Any("panic", r), slog.String("stack", string(debug.Stack())))
			p.setState(plugins.StateCrashed, fmt.Errorf("panic: %v", r))
		}
	}()
	targets, err := parseSpec(cfg.Spec)
	if err != nil {
		p.setState(plugins.StateCrashed, err)
		return
	}
	poolSize := resolvePoolSize(cfg.Spec, os.Getenv, p.log)
	sem := make(chan struct{}, poolSize)
	var wg sync.WaitGroup
	for _, t := range targets {
		tt := t
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.runTarget(ctx, sem, tt)
		}()
	}
	wg.Wait()
}

// runTarget collects immediately, then on the target's interval. A round that
// overruns the interval is deferred to the next tick instead of piling up —
// that "顺延" behaviour is what /collect/health reports as collect_lag_seconds.
func (p *Plugin) runTarget(ctx context.Context, sem chan struct{}, t Target) {
	interval := time.Duration(t.Interval) * time.Second
	if interval <= 0 {
		interval = 60 * time.Second
	}
	p.collectOnce(ctx, sem, t)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.collectOnce(ctx, sem, t)
		}
	}
}

func (p *Plugin) collectOnce(ctx context.Context, sem chan struct{}, t Target) {
	adapter, ok := p.registry.Lookup(t.AdapterKey, t.Protocol)
	if !ok {
		p.markTarget(t, "failed", 0, fmt.Errorf("no adapter for %s", t.Protocol))
		return
	}
	// Pool acquisition: try non-blocking first so saturation is observable.
	// When full we block (the round is deferred, never failed) and record a
	// saturation signal. The target is NOT marked failed here — pool
	// saturation must surface as a P3 signal, never as device offline.
	saturated := false
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	default:
		saturated = true
		p.recordPoolSaturation()
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return
		}
	}
	// Jitter is applied by callers via Interval; the adapter itself runs with
	// a hard timeout so a hung device cannot stall the pool.
	rctx, cancel := context.WithTimeout(ctx, timeoutOf(t))
	defer cancel()
	samples, err := adapter.Collect(rctx, t)
	if saturated {
		samples = append(samples, Sample{Metric: MetricCollectPoolSaturated, Value: 1, Ts: time.Now()})
	}
	// D-1: every round carries the collection-health flag so a round that
	// yields nothing is still visible per resource. overdue=1 means "no
	// accepted round for longer than 2× the interval"; the manager's
	// collect_health rule alerts on it.
	samples = append(samples, Sample{
		Metric: metricName(t, "collect_overdue"),
		Value:  p.overdueFlag(t),
		Ts:     time.Now(),
	})
	if len(samples) > 0 {
		if pushErr := p.push(ctx, t, samples); pushErr != nil {
			p.log.Warn("mechops push failed", slog.String("target", t.ID), slog.Any("err", pushErr))
			if err == nil {
				err = pushErr
			}
		}
	}
	if err != nil {
		p.markTarget(t, "failed", len(samples), err)
		return
	}
	p.markTarget(t, "running", len(samples), nil)
}

func (p *Plugin) push(ctx context.Context, t Target, samples []Sample) error {
	edgeID := p.edgeID()
	if edgeID == 0 {
		return fmt.Errorf("edge_id=0; waiting for register_edge")
	}
	labels := map[string]string{
		"resource_id":   fmt.Sprintf("%d", t.ResourceID),
		"resource_type": t.ResourceType,
		"site_code":     t.SiteCode,
		"section_code":  t.SectionCode,
	}
	out := make([]tunnel.PromSample, 0, len(samples))
	for _, s := range samples {
		l := make(map[string]string, len(labels))
		for k, v := range labels {
			l[k] = v
		}
		out = append(out, tunnel.PromSample{
			Name: s.Metric, Labels: l, Value: s.Value, TsMs: s.Ts.UnixMilli(),
		})
	}

	// S-14: replay the backlog before the fresh batch so a recovered tunnel
	// delivers in observed order. Only one goroutine flushes at a time; the
	// others proceed straight to their own push (the backlog is shared work,
	// not per-target work).
	p.flushBacklog(ctx)

	err := p.sendSamples(ctx, out)
	if err != nil {
		// NFR-03「离线不丢」: keep the round instead of dropping it. The buffer
		// is bounded, so a long outage evicts the oldest samples and raises the
		// overflow flag rather than growing without limit.
		p.buf.Enqueue(out)
		return err
	}
	return nil
}

// PushRound drives one already-collected round through the SAME push path a
// collect round takes (including the S-14 offline buffer).
//
// It exists because an out-of-process harness cannot reach the unexported
// collectOnce/push pair, and driving real devices is not an option in CI. The
// method adds no behaviour of its own — production never calls it; the
// acceptance suite uses it with a fake Pusher to assert "断网期间产生的样本在
// 恢复后一条不少、按 observed_at 升序送达" (#48).
func (p *Plugin) PushRound(ctx context.Context, t Target, samples []Sample) error {
	if p == nil {
		return fmt.Errorf("mechops: nil plugin")
	}
	return p.push(ctx, t, samples)
}

// flushBacklog drains and sends the whole backlog in bounded batches. It is a
// no-op when the buffer is empty or another goroutine is already flushing.
func (p *Plugin) flushBacklog(ctx context.Context) {
	if p.buf.Depth() == 0 {
		return
	}
	if !p.flushMu.TryLock() {
		return
	}
	defer p.flushMu.Unlock()
	for {
		batch := p.buf.Drain(bufferFlushBatch)
		if len(batch) == 0 {
			return
		}
		if err := p.sendSamples(ctx, batch); err != nil {
			// Tunnel is still down: put the batch back at the HEAD so the ring
			// stays chronological (D-23). Appending would rotate it and make
			// the eviction head positional instead of oldest-first.
			p.buf.EnqueueFront(batch)
			return
		}
	}
}

// bufferFlushBatch bounds one replay call so a large backlog cannot produce an
// oversized tunnel frame.
const bufferFlushBatch = 5000

// sendSamples performs one push_prom_samples call for already-labelled samples.
func (p *Plugin) sendSamples(ctx context.Context, out []tunnel.PromSample) error {
	if len(out) == 0 {
		return nil
	}
	edgeID := p.edgeID()
	if edgeID == 0 {
		return fmt.Errorf("edge_id=0; waiting for register_edge")
	}
	pctx, cancel := context.WithTimeout(ctx, defaultPushTimeout)
	defer cancel()
	var resp tunnel.PushPromSamplesResponse
	if err := p.pusher.Call(pctx, tunnel.MethodPushPromSamples, tunnel.PushPromSamplesRequest{
		EdgeID: edgeID, Source: Name, Samples: out,
	}, &resp); err != nil {
		return err
	}
	if resp.Accepted == 0 {
		// S-9: a host-device binding gap must be loud, not silent.
		return fmt.Errorf("manager accepted 0/%d samples (host device binding missing)", len(out))
	}
	return nil
}

// overdueFlag reports 1 when this target has not produced an accepted round
// within twice its collection interval (0 otherwise, and 0 before the first
// success so a fresh edge does not page immediately).
//
// 深采（suppress_overdue）期间恒为 0：深采把周期压到 5 秒，2×interval 只有
// 10 秒；一次稍慢的 SNMP 往返、或者 Edge 正在给别的 target 让路，就会报
// 「采集过期」。排障的人开深采是为了看数据，结果先看到一条采集失败告警 ——
// 这正是 T-16 要修的东西，不是调大阈值能解决的（阈值一调，正常档位的过期
// 判定也跟着钝掉）。
func (p *Plugin) overdueFlag(t Target) float64 {
	if t.SuppressOverdue {
		return 0
	}
	interval := time.Duration(t.Interval) * time.Second
	if interval <= 0 {
		interval = 60 * time.Second
	}
	p.mu.Lock()
	last := p.targets[t.ID].LastSuccessAt
	p.mu.Unlock()
	if last.IsZero() {
		return 0
	}
	if time.Since(last) > 2*interval {
		return 1
	}
	return 0
}

func (p *Plugin) markTarget(t Target, state string, samples int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	th := p.targets[t.ID]
	th.ID = t.ID
	th.Name = fmt.Sprintf("%s/%d", t.ResourceType, t.ResourceID)
	th.Kind = t.Protocol
	th.State = state
	th.Samples = samples
	th.UpdatedAt = time.Now()
	if err != nil {
		th.LastError = err.Error()
	} else {
		th.LastError = ""
		th.LastSuccessAt = time.Now()
	}
	p.targets[t.ID] = th
	p.health.UpdatedAt = time.Now()
}

func (p *Plugin) resetTargetsLocked(targets []Target) {
	p.targets = make(map[string]plugins.TargetHealth, len(targets))
	for _, t := range targets {
		p.targets[t.ID] = plugins.TargetHealth{
			ID: t.ID, Name: fmt.Sprintf("%s/%d", t.ResourceType, t.ResourceID),
			Kind: t.Protocol, State: "stopped", UpdatedAt: time.Now(),
		}
	}
}

func (p *Plugin) setState(state plugins.PluginState, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.health.State = state
	p.health.UpdatedAt = time.Now()
	if err != nil {
		p.health.LastError = err.Error()
	} else if state == plugins.StateRunning {
		p.health.LastError = ""
	}
}

// resolvePoolSize picks the collection pool size (FR-204):
//
//	spec.max_concurrent (1..256) > ONGRID_MECHOPS_POOL_SIZE (1..256) > 20
//
// Invalid values are ignored (logged as a warning) and fall through to the next
// source; malformed configuration never crashes the plugin.
func resolvePoolSize(spec map[string]any, lookupEnv func(string) string, log *slog.Logger) int {
	if lookupEnv == nil {
		lookupEnv = os.Getenv
	}
	if log == nil {
		log = slog.Default()
	}
	if spec != nil {
		if raw, ok := spec["max_concurrent"]; ok && raw != nil {
			if n, ok := poolSizeFromAny(raw); ok && validPoolSize(n) {
				return n
			}
			log.Warn("mechops: ignoring invalid spec.max_concurrent",
				slog.Any("value", raw), slog.Int("min", minPoolSize), slog.Int("max", maxPoolSize))
		}
	}
	if raw := strings.TrimSpace(lookupEnv(poolSizeEnv)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && validPoolSize(n) {
			return n
		}
		log.Warn("mechops: ignoring invalid "+poolSizeEnv,
			slog.String("value", raw), slog.Int("min", minPoolSize), slog.Int("max", maxPoolSize))
	}
	return defaultMaxConcurrent
}

func validPoolSize(n int) bool { return n >= minPoolSize && n <= maxPoolSize }

func poolSizeFromAny(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x != math.Trunc(x) || x < math.MinInt32 || x > math.MaxInt32 {
			return 0, false
		}
		return int(x), true
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) || float64(x) != math.Trunc(float64(x)) {
			return 0, false
		}
		return int(x), true
	case int:
		return x, true
	case int64:
		return int(x), true
	case uint64:
		if x > math.MaxInt32 {
			return 0, false
		}
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	}
	return 0, false
}

// parseSpec decodes the manager-pushed spec into targets.
func parseSpec(spec map[string]any) ([]Target, error) {
	if spec == nil {
		return nil, nil
	}
	raw, ok := spec["targets"]
	if !ok {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("mechops: spec.targets must be an array")
	}
	out := make([]Target, 0, len(items))
	seen := map[string]struct{}{}
	for i, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("mechops: targets[%d] must be an object", i)
		}
		t := Target{
			ID:            str(m, "id"),
			ResourceID:    uintOf(m["resource_id"]),
			ResourceType:  str(m, "resource_type"),
			SiteCode:      str(m, "site_code"),
			SectionCode:   str(m, "section_code"),
			ProfileID:     uintOf(m["profile_id"]),
			Protocol:      str(m, "protocol"),
			AdapterKey:    str(m, "adapter_key"),
			Endpoint:      str(m, "endpoint"),
			CredentialRef: str(m, "credential_ref"),
		}
		if t.ID == "" || t.Protocol == "" {
			return nil, fmt.Errorf("mechops: targets[%d] missing id or protocol", i)
		}
		if _, dup := seen[t.ID]; dup {
			return nil, fmt.Errorf("mechops: duplicate target id %q", t.ID)
		}
		seen[t.ID] = struct{}{}
		t.Interval = intOf(m["interval_seconds"], 60)
		t.TimeoutMS = intOf(m["timeout_ms"], 3000)
		t.RetryMax = intOf(m["retry_max"], 1)
		t.SuppressOverdue = m["suppress_overdue"] == true
		if s, ok := m["spec"].(map[string]any); ok {
			t.Spec = s
		} else {
			t.Spec = map[string]any{}
		}
		if t.Interval < 5 {
			t.Interval = 5
		}
		// ±10% jitter keeps 250 targets from synchronising on the same second.
		jitter := time.Duration(rand.Int63n(int64(t.Interval))) * time.Second / 10
		t.Interval = t.Interval + int(jitter.Seconds())
		out = append(out, t)
	}
	return out, nil
}

func str(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func intOf(v any, def int) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return def
}

func uintOf(v any) uint64 {
	if f, ok := v.(float64); ok && f >= 0 {
		return uint64(f)
	}
	return 0
}
