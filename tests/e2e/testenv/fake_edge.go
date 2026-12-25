//go:build e2e

package testenv

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrTunnelDown is returned by every FakeEdge push performed while the
// simulated tunnel is dropped (SRS 8.1 #48a: 假 Edge DropTunnel() 断网).
var ErrTunnelDown = errors.New("testenv: edge tunnel is down")

// ErrUnregistered is returned when the edge has been switched to the
// unregistered identity (SRS 8.1 #37).
var ErrUnregistered = errors.New("testenv: edge is not registered")

// PromSample is one sample the fake edge reports. Labels must carry the four
// business labels of SRS 3.10.3: resource_id / resource_type / site_code /
// section_code.
type PromSample struct {
	Name   string
	Value  float64
	Ts     time.Time
	Labels map[string]string
}

// EdgePush records one attempted push so a test can assert what the edge tried
// to send (and whether it succeeded) without a real tunnel.
type EdgePush struct {
	Method   string
	Payload  string
	At       time.Time
	Err      string
	EdgeID   uint64
	DeviceID uint64
}

// EdgeTransport performs one push. The default in-memory transport records the
// attempt and returns an empty acknowledgement; an e2e test that needs the
// real manager can supply one that calls the tunnel client.
type EdgeTransport interface {
	Push(ctx context.Context, method string, payload string) error
}

// memoryTransport is the default: it never fails, it only records.
type memoryTransport struct{}

func (memoryTransport) Push(context.Context, string, string) error { return nil }

// FakeEdge simulates one edge agent for the mechops assertions that depend on
// Edge-side behaviour (#37 未注册 Edge, #48 断网重建, #50 探测节拍, #53 换机).
//
// It owns three pieces of state a real edge has:
//   - tunnel state: DropTunnel / Reconnect
//   - registration state: AsUnregistered / AsRegistered
//   - identity: SwitchDeviceID (换机后 device_id 变化、edge_id 不变)
//
// It is safe for concurrent use.
type FakeEdge struct {
	mu         sync.Mutex
	edgeID     uint64
	deviceID   uint64
	registered bool
	tunnelUp   bool
	pushes     []EdgePush
	drops      int
	reconnects int
	transport  EdgeTransport
	onPush     func(EdgePush)
}

// NewFakeEdge builds a registered edge with its tunnel up.
func NewFakeEdge(edgeID, deviceID uint64) *FakeEdge {
	return &FakeEdge{
		edgeID:     edgeID,
		deviceID:   deviceID,
		registered: true,
		tunnelUp:   true,
		transport:  memoryTransport{},
	}
}

// EdgeID returns the (stable) edge id.
func (e *FakeEdge) EdgeID() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.edgeID
}

// DeviceID returns the current device identity.
func (e *FakeEdge) DeviceID() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deviceID
}

// SwitchDeviceID replaces the device identity — the "same resource reported by
// a different edge" scenario of SRS 8.1 #53. The edge id is unchanged because
// the manager still talks to the same tunnel endpoint.
func (e *FakeEdge) SwitchDeviceID(deviceID uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deviceID = deviceID
}

// DropTunnel simulates a network cut: pushers now see ErrTunnelDown, which is
// what makes the edge buffer locally (#48a).
func (e *FakeEdge) DropTunnel() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tunnelUp = false
	e.drops++
}

// Reconnect restores the tunnel.
func (e *FakeEdge) Reconnect() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tunnelUp = true
	e.reconnects++
}

// TunnelUp reports the current tunnel state.
func (e *FakeEdge) TunnelUp() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tunnelUp
}

// AsUnregistered drops the enrollment credentials, so every manager-side call
// must answer 401 mechops.unauthenticated (#37). It also takes the tunnel
// down: an unregistered edge has no session.
func (e *FakeEdge) AsUnregistered() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.registered = false
	e.tunnelUp = false
}

// AsRegistered restores the enrollment credentials (#37 recovery).
func (e *FakeEdge) AsRegistered() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.registered = true
	e.tunnelUp = true
}

// Registered reports the current enrollment state.
func (e *FakeEdge) Registered() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.registered
}

// Drops / Reconnects are the counters used to assert the outage was actually
// injected (a test that forgets to drop the tunnel would otherwise pass #48
// trivially).
func (e *FakeEdge) Drops() int      { return e.count(&e.drops) }
func (e *FakeEdge) Reconnects() int { return e.count(&e.reconnects) }

func (e *FakeEdge) count(p *int) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return *p
}

// WithTransport swaps the push transport (e.g. for a real tunnel client).
func (e *FakeEdge) WithTransport(t EdgeTransport) *FakeEdge {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t != nil {
		e.transport = t
	}
	return e
}

// OnPush installs an observer called after each push attempt.
func (e *FakeEdge) OnPush(fn func(EdgePush)) *FakeEdge {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onPush = fn
	return e
}

// PushSamples reports one batch of samples under the edge's current identity.
// It is the seam #48 (buffer / gap / overflow) and #53 (换机) assert through.
func (e *FakeEdge) PushSamples(ctx context.Context, samples []PromSample) error {
	return e.push(ctx, "push_prom_samples", renderPromText(samples))
}

// PushRaw reports an arbitrary tunnel method, for the non-sample assertions
// (get_plugin_configs / write_mechops_secrets).
func (e *FakeEdge) PushRaw(ctx context.Context, method, payload string) error {
	return e.push(ctx, method, payload)
}

func (e *FakeEdge) push(ctx context.Context, method, payload string) error {
	e.mu.Lock()
	if !e.registered {
		rec := EdgePush{Method: method, Payload: payload, At: time.Now(),
			Err: ErrUnregistered.Error(), EdgeID: e.edgeID, DeviceID: e.deviceID}
		e.pushes = append(e.pushes, rec)
		observer := e.onPush
		e.mu.Unlock()
		if observer != nil {
			observer(rec)
		}
		return ErrUnregistered
	}
	if !e.tunnelUp {
		rec := EdgePush{Method: method, Payload: payload, At: time.Now(),
			Err: ErrTunnelDown.Error(), EdgeID: e.edgeID, DeviceID: e.deviceID}
		e.pushes = append(e.pushes, rec)
		observer := e.onPush
		e.mu.Unlock()
		if observer != nil {
			observer(rec)
		}
		return ErrTunnelDown
	}
	transport := e.transport
	edgeID := e.edgeID
	deviceID := e.deviceID
	e.mu.Unlock()

	err := transport.Push(ctx, method, payload)

	e.mu.Lock()
	rec := EdgePush{Method: method, Payload: payload, At: time.Now(), EdgeID: edgeID, DeviceID: deviceID}
	if err != nil {
		rec.Err = err.Error()
	}
	e.pushes = append(e.pushes, rec)
	observer := e.onPush
	e.mu.Unlock()

	if observer != nil {
		observer(rec)
	}
	return err
}

// Pushes returns a copy of every attempted push, in order.
func (e *FakeEdge) Pushes() []EdgePush {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]EdgePush(nil), e.pushes...)
}

// PushCount returns how many pushes were attempted with a given method ("" =
// every method).
func (e *FakeEdge) PushCount(method string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, p := range e.pushes {
		if method == "" || p.Method == method {
			n++
		}
	}
	return n
}

// SuccessfulPushes counts pushes that reached the transport.
func (e *FakeEdge) SuccessfulPushes(method string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, p := range e.pushes {
		if p.Err == "" && (method == "" || p.Method == method) {
			n++
		}
	}
	return n
}

// Reset clears the push log and counters (between phases of one scenario).
func (e *FakeEdge) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pushes = nil
	e.drops = 0
	e.reconnects = 0
}

// renderPromText serialises samples in the Prometheus text exposition format
// with sorted label keys, so a push payload is byte-stable and diffable.
func renderPromText(samples []PromSample) string {
	var b strings.Builder
	for _, s := range samples {
		b.WriteString(s.Name)
		if len(s.Labels) > 0 {
			keys := make([]string, 0, len(s.Labels))
			for k := range s.Labels {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteString("{")
			for i, k := range keys {
				if i > 0 {
					b.WriteString(",")
				}
				b.WriteString(k)
				b.WriteString(`="`)
				b.WriteString(s.Labels[k])
				b.WriteString(`"`)
			}
			b.WriteString("}")
		}
		b.WriteString(" ")
		b.WriteString(strconv.FormatFloat(s.Value, 'g', -1, 64))
		ts := s.Ts
		if ts.IsZero() {
			ts = time.Now()
		}
		fmt.Fprintf(&b, " %d\n", ts.UnixMilli())
	}
	return b.String()
}
