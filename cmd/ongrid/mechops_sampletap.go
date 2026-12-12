package main

import (
	"context"
	"log/slog"
	"strings"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/service/frontierbound"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// mechopsSampleTap decorates the PromIngester (touch point ⑫). It validates
// the Edge-side business label allowlist BEFORE Ingester.Push adds the
// platform labels (device_id / ongrid_source), then forwards a non-blocking
// copy of each mechops_* sample to the status machine.
//
// The allowed set is the 4 Edge business labels; platform-injected labels are
// not part of the check (S-1).
type mechopsSampleTap struct {
	inner   frontierbound.PromwriteIngester
	svc     *bizmechops.Service
	allow   map[string]struct{}
	queue   chan []bizmechops.SampleEvent
	dropped int64
	log     *slog.Logger
}

// sampleTapQueueDepth bounds memory: at 400 edges × 250 targets a burst can be
// large, so excess is dropped instead of blocking the tunnel.
const sampleTapQueueDepth = 64

func newMechopsSampleTap(svc *bizmechops.Service, log *slog.Logger) *mechopsSampleTap {
	if svc == nil {
		return nil
	}
	allow := make(map[string]struct{})
	for _, l := range svc.MetricLabelAllowlist() {
		allow[l] = struct{}{}
	}
	return &mechopsSampleTap{
		svc: svc, allow: allow,
		queue: make(chan []bizmechops.SampleEvent, sampleTapQueueDepth),
		log:   log.With(slog.String("comp", "mechops-sampletap")),
	}
}

// Attach installs the tap around the existing ingester.
func (t *mechopsSampleTap) Attach(inner frontierbound.PromwriteIngester) frontierbound.PromwriteIngester {
	if t == nil || inner == nil {
		return inner
	}
	t.inner = inner
	return t
}

// Push forwards every sample to Prom first (the write path must not depend on
// mechops), then enqueues the mechops subset for the state machine.
func (t *mechopsSampleTap) Push(ctx context.Context, deviceID uint64, source string, samples []tunnel.PromSample) error {
	err := t.inner.Push(ctx, deviceID, source, samples)
	t.enqueue(samples)
	return err
}

// PushKubernetes is a pure pass-through: Kubernetes samples are never mechops.
func (t *mechopsSampleTap) PushKubernetes(ctx context.Context, clusterID uint64, source string, samples []tunnel.PromSample) error {
	return t.inner.PushKubernetes(ctx, clusterID, source, samples)
}

func (t *mechopsSampleTap) enqueue(samples []tunnel.PromSample) {
	out := make([]bizmechops.SampleEvent, 0, len(samples))
	for _, sm := range samples {
		if !strings.HasPrefix(sm.Name, "mechops_") {
			continue
		}
		if !t.labelsAllowed(sm.Labels) {
			continue
		}
		labels := make(map[string]string, len(sm.Labels))
		for k, v := range sm.Labels {
			labels[k] = v
		}
		out = append(out, bizmechops.SampleEvent{
			Name: sm.Name, Labels: labels, Value: sm.Value,
			Ts: timeFromMs(sm.TsMs),
		})
	}
	if len(out) == 0 {
		return
	}
	select {
	case t.queue <- out:
	default:
		t.dropped++
		if t.dropped%1000 == 1 {
			t.log.Warn("mechops: sample queue full, dropping batch", slog.Int64("dropped_total", t.dropped))
		}
	}
}

func (t *mechopsSampleTap) labelsAllowed(labels map[string]string) bool {
	if _, ok := labels["resource_id"]; !ok {
		return false
	}
	for k := range labels {
		if _, ok := t.allow[k]; ok {
			continue
		}
		if k == "device_id" || k == "ongrid_source" || k == "__name__" {
			// Platform labels are injected later; tolerating them on input is
			// required so an edge that echoes them is not silently rejected.
			continue
		}
		return false
	}
	return true
}

// Run drains the queue into the state machine until ctx is cancelled.
func (t *mechopsSampleTap) Run(ctx context.Context) error {
	if t == nil {
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case batch := <-t.queue:
			t.svc.IngestSamples(ctx, batch)
		}
	}
}

func timeFromMs(ms int64) time.Time {
	if ms <= 0 {
		return time.Now()
	}
	return time.UnixMilli(ms)
}

// mechopsPromIngester installs the sample tap around the real ingester when
// the domain is enabled; otherwise the original ingester is returned as-is.
func mechopsPromIngester(mod *mechopsModule, inner frontierbound.PromwriteIngester) frontierbound.PromwriteIngester {
	if mod == nil || !mod.enabled || mod.sampleTap == nil || inner == nil {
		return inner
	}
	mod.sampleTap.inner = inner
	return mod.sampleTap
}
