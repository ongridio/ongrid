//go:build e2e

package testenv

import (
	"context"
	"testing"
	"time"
)

// These tests verify the fake edge itself; they are infrastructure checks, not
// SRS 8.1 assertions.

func TestFakeEdgeTunnelLifecycle(t *testing.T) {
	e := NewFakeEdge(7, 4101)
	ctx := context.Background()

	if err := e.PushSamples(ctx, []PromSample{sample()}); err != nil {
		t.Fatalf("push while up: %v", err)
	}

	e.DropTunnel()
	if e.TunnelUp() {
		t.Fatal("tunnel still up after DropTunnel")
	}
	if err := e.PushSamples(ctx, []PromSample{sample()}); err != ErrTunnelDown {
		t.Fatalf("push while down = %v, want ErrTunnelDown", err)
	}

	e.Reconnect()
	if !e.TunnelUp() {
		t.Fatal("tunnel still down after Reconnect")
	}
	if err := e.PushSamples(ctx, []PromSample{sample()}); err != nil {
		t.Fatalf("push after reconnect: %v", err)
	}

	if e.Drops() != 1 || e.Reconnects() != 1 {
		t.Fatalf("drops/reconnects = %d/%d, want 1/1", e.Drops(), e.Reconnects())
	}
	if got := e.PushCount("push_prom_samples"); got != 3 {
		t.Fatalf("push attempts = %d, want 3", got)
	}
	if got := e.SuccessfulPushes("push_prom_samples"); got != 2 {
		t.Fatalf("successful pushes = %d, want 2", got)
	}
}

func TestFakeEdgeUnregisteredIdentity(t *testing.T) {
	e := NewFakeEdge(7, 4101)
	ctx := context.Background()

	e.AsUnregistered()
	if e.Registered() {
		t.Fatal("edge still registered after AsUnregistered")
	}
	if err := e.PushRaw(ctx, "write_mechops_secrets", "{}"); err != ErrUnregistered {
		t.Fatalf("push while unregistered = %v, want ErrUnregistered", err)
	}

	e.AsRegistered()
	if err := e.PushRaw(ctx, "write_mechops_secrets", "{}"); err != nil {
		t.Fatalf("push after re-register: %v", err)
	}
}

func TestFakeEdgeSwitchDeviceIDKeepsEdgeID(t *testing.T) {
	e := NewFakeEdge(7, 4101)
	ctx := context.Background()

	if err := e.PushSamples(ctx, []PromSample{sample()}); err != nil {
		t.Fatalf("push: %v", err)
	}
	first := e.Pushes()[0]

	e.SwitchDeviceID(4102)
	if err := e.PushSamples(ctx, []PromSample{sample()}); err != nil {
		t.Fatalf("push after switch: %v", err)
	}
	second := e.Pushes()[1]

	if first.EdgeID != second.EdgeID {
		t.Fatalf("edge id changed %d → %d", first.EdgeID, second.EdgeID)
	}
	if first.DeviceID == second.DeviceID {
		t.Fatalf("device id did not change: %d", first.DeviceID)
	}
	if first.Payload != second.Payload {
		t.Fatalf("payload changed on switch:\n%s\n%s", first.Payload, second.Payload)
	}
}

func TestFakeEdgePromTextIsStable(t *testing.T) {
	e := NewFakeEdge(1, 2)
	ts := time.Unix(1_800_000_000, 0)
	s := PromSample{
		Name: "mechops_camera_online", Value: 1, Ts: ts,
		Labels: map[string]string{
			"section_code": "G3", "site_code": "SITE-G3-TOLL-01",
			"resource_type": "camera", "resource_id": "42",
		},
	}
	if err := e.PushSamples(context.Background(), []PromSample{s}); err != nil {
		t.Fatalf("push: %v", err)
	}
	want := `mechops_camera_online{resource_id="42",resource_type="camera",section_code="G3",site_code="SITE-G3-TOLL-01"} 1 1800000000000` + "\n"
	if got := e.Pushes()[0].Payload; got != want {
		t.Fatalf("payload =\n%s\nwant\n%s", got, want)
	}
}

func sample() PromSample {
	return PromSample{
		Name: "mechops_camera_online", Value: 1, Ts: time.Unix(1_800_000_000, 0),
		Labels: map[string]string{
			"resource_id": "42", "resource_type": "camera",
			"site_code": "SITE-G3-TOLL-01", "section_code": "G3",
		},
	}
}
