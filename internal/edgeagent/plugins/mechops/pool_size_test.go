package mechops

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/edgeagent/plugins"
)

func testPoolLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func envLookup(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestResolvePoolSizeDefaultIsTwenty(t *testing.T) {
	if defaultMaxConcurrent != 20 || maxConcurrent != 20 {
		t.Fatalf("default constants = (%d, %d), want 20", defaultMaxConcurrent, maxConcurrent)
	}
	if got := resolvePoolSize(nil, envLookup(nil), testPoolLogger()); got != defaultMaxConcurrent {
		t.Fatalf("default pool size = %d, want 20", got)
	}
	// spec 里没有 max_concurrent（旧 spec 形状）仍回落默认。
	spec := map[string]any{"targets": []any{}}
	if got := resolvePoolSize(spec, envLookup(nil), testPoolLogger()); got != 20 {
		t.Fatalf("pool size without overrides = %d, want 20", got)
	}
}

func TestResolvePoolSizeEnvIsHonored(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"1", 1},
		{"7", 7},
		{"256", 256},
	} {
		got := resolvePoolSize(nil, envLookup(map[string]string{poolSizeEnv: tc.raw}), testPoolLogger())
		if got != tc.want {
			t.Fatalf("ONGRID_MECHOPS_POOL_SIZE=%q → %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestResolvePoolSizeSpecBeatsEnv(t *testing.T) {
	spec := map[string]any{"targets": []any{}, "max_concurrent": float64(3)}
	got := resolvePoolSize(spec, envLookup(map[string]string{poolSizeEnv: "1"}), testPoolLogger())
	if got != 3 {
		t.Fatalf("spec.max_concurrent should beat env: got %d, want 3", got)
	}
	// JSON 解码后整数是 float64，边界值也要认。
	for _, n := range []float64{1, 256} {
		spec := map[string]any{"max_concurrent": n}
		if got := resolvePoolSize(spec, envLookup(nil), testPoolLogger()); got != int(n) {
			t.Fatalf("spec.max_concurrent=%v → %d, want %d", n, got, int(n))
		}
	}
}

func TestResolvePoolSizeInvalidValuesFallBack(t *testing.T) {
	invalidSpecs := []any{float64(0), float64(257), float64(-1), 1.5, "abc", true, []any{1}}
	for _, bad := range invalidSpecs {
		spec := map[string]any{"max_concurrent": bad}
		// 非法 spec → 忽略并回落到合法 env。
		if got := resolvePoolSize(spec, envLookup(map[string]string{poolSizeEnv: "5"}), testPoolLogger()); got != 5 {
			t.Fatalf("invalid spec.max_concurrent=%v should fall back to env 5, got %d", bad, got)
		}
		// env 也非法 → 回落到默认 20。
		if got := resolvePoolSize(spec, envLookup(map[string]string{poolSizeEnv: "999"}), testPoolLogger()); got != 20 {
			t.Fatalf("invalid spec + invalid env should fall back to 20, got %d", got)
		}
	}
	for _, badEnv := range []string{"0", "257", "-3", "abc", "1.5"} {
		if got := resolvePoolSize(nil, envLookup(map[string]string{poolSizeEnv: badEnv}), testPoolLogger()); got != 20 {
			t.Fatalf("invalid env %q should fall back to 20, got %d", badEnv, got)
		}
	}
}

func TestParseSpecStillAcceptsOptionalMaxConcurrent(t *testing.T) {
	spec := map[string]any{
		"targets": []any{
			map[string]any{"id": "t1", "protocol": ProtocolICMP, "resource_id": float64(11), "resource_type": "camera"},
		},
		"max_concurrent": float64(4),
	}
	ts, err := parseSpec(spec)
	if err != nil {
		t.Fatalf("parseSpec: %v", err)
	}
	if len(ts) != 1 || ts[0].ID != "t1" || ts[0].ResourceID != 11 {
		t.Fatalf("targets = %+v, want original shape preserved", ts)
	}
	// 旧 spec（无 max_concurrent）解析不变。
	old, err := parseSpec(map[string]any{
		"targets": []any{map[string]any{"id": "t2", "protocol": ProtocolICMP}},
	})
	if err != nil || len(old) != 1 || old[0].ID != "t2" {
		t.Fatalf("legacy spec parse changed: targets=%+v err=%v", old, err)
	}
}

type poolBlockingAdapter struct {
	release chan struct{}
}

func (a *poolBlockingAdapter) Key() string                   { return "pool_block" }
func (a *poolBlockingAdapter) Protocols() []string           { return []string{ProtocolICMP} }
func (a *poolBlockingAdapter) Validate(map[string]any) error { return nil }
func (a *poolBlockingAdapter) Collect(ctx context.Context, _ Target) ([]Sample, error) {
	select {
	case <-a.release:
	case <-ctx.Done():
	}
	return nil, nil
}

// TestRunUsesResolvedPoolSizeFromEnv 证明 run 里 make(chan, ?) 真的用了可配置
// 的池大小：env=1 + 两个目标，第二个目标必然观测到池饱和。
func TestRunUsesResolvedPoolSizeFromEnv(t *testing.T) {
	t.Setenv(poolSizeEnv, "1")
	adapter := &poolBlockingAdapter{release: make(chan struct{})}
	released := false
	defer func() {
		if !released {
			close(adapter.release)
		}
	}()

	p := New(&poolCapturePusher{}, func() uint64 { return 1 }, testPoolLogger())
	reg := NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatalf("register adapter: %v", err)
	}
	p.registry = reg
	spec := map[string]any{
		"targets": []any{
			map[string]any{"id": "t1", "resource_id": float64(1), "resource_type": "camera", "protocol": ProtocolICMP, "adapter_key": "pool_block", "interval_seconds": 60},
			map[string]any{"id": "t2", "resource_id": float64(2), "resource_type": "camera", "protocol": ProtocolICMP, "adapter_key": "pool_block", "interval_seconds": 60},
		},
	}
	if err := p.Configure(plugins.PluginConfig{Spec: spec}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for p.PoolSaturatedTotal() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	saturated := p.PoolSaturatedTotal()
	close(adapter.release)
	released = true
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	_ = p.Stop(stopCtx)
	if saturated == 0 {
		t.Fatal("pool size env=1 did not produce saturation signal with 2 targets")
	}
}
