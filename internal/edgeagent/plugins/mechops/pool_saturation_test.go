package mechops

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

type poolStubAdapter struct{}

func (a *poolStubAdapter) Key() string                   { return "pool_stub" }
func (a *poolStubAdapter) Protocols() []string           { return []string{ProtocolICMP} }
func (a *poolStubAdapter) Validate(map[string]any) error { return nil }
func (a *poolStubAdapter) Collect(_ context.Context, _ Target) ([]Sample, error) {
	return []Sample{{Metric: "mechops_camera_online", Value: 1, Ts: time.Now()}}, nil
}

type poolCapturePusher struct {
	mu      sync.Mutex
	samples []tunnel.PromSample
}

func (p *poolCapturePusher) Call(_ context.Context, _ string, req, resp any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch r := req.(type) {
	case tunnel.PushPromSamplesRequest:
		p.samples = append(p.samples, r.Samples...)
		if pr, ok := resp.(*tunnel.PushPromSamplesResponse); ok {
			pr.Accepted = len(r.Samples)
		}
	case *tunnel.PushPromSamplesRequest:
		p.samples = append(p.samples, r.Samples...)
		if pr, ok := resp.(*tunnel.PushPromSamplesResponse); ok {
			pr.Accepted = len(r.Samples)
		}
	}
	return nil
}

// TestCollectOnceRecordsPoolSaturationWithoutMarkingFailed: when all
// maxConcurrent slots are busy, the round records a saturation signal
// (mechops_collect_pool_saturated) and never marks the target failed — pool
// saturation must map to a P3 signal, not device offline.
func TestCollectOnceRecordsPoolSaturationWithoutMarkingFailed(t *testing.T) {
	pusher := &poolCapturePusher{}
	p := New(pusher, func() uint64 { return 1 }, nil)
	reg := NewRegistry()
	if err := reg.Register(&poolStubAdapter{}); err != nil {
		t.Fatalf("register adapter: %v", err)
	}
	p.registry = reg

	sem := make(chan struct{}, maxConcurrent)
	for i := 0; i < maxConcurrent; i++ {
		sem <- struct{}{}
	}
	target := Target{
		ID: "cam-1", ResourceID: 1, ResourceType: "camera",
		Protocol: ProtocolICMP, AdapterKey: "pool_stub",
		Interval: 60, TimeoutMS: 1000,
	}
	done := make(chan struct{})
	go func() {
		p.collectOnce(context.Background(), sem, target)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for p.PoolSaturatedTotal() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.PoolSaturatedTotal() == 0 {
		t.Fatal("pool saturation was not recorded while all slots were busy")
	}
	// Release one slot so the deferred round can run to completion.
	<-sem
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("collectOnce did not resume after a pool slot was released")
	}

	h := p.HealthSnapshot()
	var th *TargetHealthView
	for i := range h.Targets {
		if h.Targets[i].ID == "cam-1" {
			th = &TargetHealthView{State: h.Targets[i].State, LastError: h.Targets[i].LastError, Samples: h.Targets[i].Samples}
		}
	}
	if th == nil {
		t.Fatal("target health missing")
	}
	if th.State == "failed" || th.LastError != "" {
		t.Fatalf("saturation marked target failed: %+v", *th)
	}
	if th.State != "running" {
		t.Fatalf("target state = %q, want running", th.State)
	}

	pusher.mu.Lock()
	defer pusher.mu.Unlock()
	found := false
	for _, s := range pusher.samples {
		if s.Name == MetricCollectPoolSaturated && s.Value == 1 {
			found = true
		}
		if s.Value == 1 && s.Name != MetricCollectPoolSaturated && s.Name != "mechops_camera_online" {
			t.Fatalf("unexpected sample on saturated round: %s", s.Name)
		}
	}
	if !found {
		t.Fatalf("saturation sample %q was not pushed: %+v", MetricCollectPoolSaturated, pusher.samples)
	}
}

// TargetHealthView is a tiny projection so the test can hold target health
// values without importing plugins.TargetHealth.
type TargetHealthView struct {
	State     string
	LastError string
	Samples   int
}
