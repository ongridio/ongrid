package fixtures

import (
	"context"
	"fmt"
	"sync"
	"time"

	edgeplugin "github.com/ongridio/ongrid/internal/edgeagent/plugins/mechops"
)

// FakeLatency is the fixed fake-device response time required by assertion
// #50 ("假设备固定响应 20ms、不超时、retry_max=0").
const FakeLatency = 20 * time.Millisecond

// DeviceMode selects the behaviour of a fake device for the next rounds.
type DeviceMode string

const (
	// DeviceOK answers in FakeLatency with healthy samples (default).
	DeviceOK DeviceMode = "ok"
	// DeviceTimeout blocks until the caller's context expires, so a test can
	// exercise the timeout path without waiting for a real 3s socket timeout.
	DeviceTimeout DeviceMode = "timeout"
	// DeviceAuthFail returns an authentication error after one round.
	DeviceAuthFail DeviceMode = "auth_fail"
	// DeviceJitter answers with a value that drifts up and down, for the
	// 去抖 / 抖动 assertions.
	DeviceJitter DeviceMode = "jitter"
)

// FakeDevice is one protocol adapter backed by no real device. It implements
// edgeplugin.Adapter, so it can be registered into a real
// edgeplugin.Registry and driven by the real plugin loop.
type FakeDevice struct {
	key       string
	protocols []string

	mu          sync.Mutex
	latency     time.Duration
	defaultMode DeviceMode
	modes       map[string]DeviceMode
	calls       map[string]int
	lastError   map[string]string
}

var _ edgeplugin.Adapter = (*FakeDevice)(nil)

// NewFakeDevice builds a fake for one protocol set. latency <= 0 falls back
// to FakeLatency.
func NewFakeDevice(key string, protocols []string, latency time.Duration) *FakeDevice {
	if latency <= 0 {
		latency = FakeLatency
	}
	return &FakeDevice{
		key:         key,
		protocols:   append([]string(nil), protocols...),
		latency:     latency,
		defaultMode: DeviceOK,
		modes:       map[string]DeviceMode{},
		calls:       map[string]int{},
		lastError:   map[string]string{},
	}
}

// NewFakeONVIF serves the camera protocol (取流/在线).
func NewFakeONVIF() *FakeDevice {
	return NewFakeDevice("onvif", []string{edgeplugin.ProtocolONVIF}, FakeLatency)
}

// NewFakeModbus serves vms / datacenter_env register reads.
func NewFakeModbus() *FakeDevice {
	return NewFakeDevice("modbus_tcp", []string{edgeplugin.ProtocolModbusTCP}, FakeLatency)
}

// NewFakeSNMP serves network_device / server OID walks.
func NewFakeSNMP() *FakeDevice {
	return NewFakeDevice("snmp", []string{edgeplugin.ProtocolSNMP}, FakeLatency)
}

// NewFakeDryContact serves 干接点 (serial dry contact) tunnel devices.
func NewFakeDryContact() *FakeDevice {
	return NewFakeDevice("serial_drycontact", []string{edgeplugin.ProtocolSerialDryContact}, FakeLatency)
}

// FakeDeviceRegistry returns a registry holding only the four fakes, so a
// test never touches a real socket. onvif / modbus_tcp / snmp / 干接点 are
// exactly the four protocols SRS 8.3 requires.
func FakeDeviceRegistry() *edgeplugin.Registry {
	r := edgeplugin.NewRegistry()
	for _, a := range []edgeplugin.Adapter{
		NewFakeONVIF(), NewFakeModbus(), NewFakeSNMP(), NewFakeDryContact(),
	} {
		if err := r.Register(a); err != nil {
			panic(err) // static set: a duplicate key is a programming error
		}
	}
	return r
}

// Key implements edgeplugin.Adapter.
func (d *FakeDevice) Key() string { return d.key }

// Protocols implements edgeplugin.Adapter.
func (d *FakeDevice) Protocols() []string { return append([]string(nil), d.protocols...) }

// Validate implements edgeplugin.Adapter. The fake accepts any spec because
// spec validation is the real adapters' job.
func (d *FakeDevice) Validate(map[string]any) error { return nil }

// Collect implements edgeplugin.Adapter: it sleeps exactly FakeLatency (so
// #50 can measure the 60s / 250-probe cadence) and returns one primary metric
// plus a latency sample.
func (d *FakeDevice) Collect(ctx context.Context, t edgeplugin.Target) ([]edgeplugin.Sample, error) {
	mode := d.ModeOf(t.ID)

	d.mu.Lock()
	d.calls[t.ID]++
	round := d.calls[t.ID]
	latency := d.latency
	d.mu.Unlock()

	if mode == DeviceTimeout {
		<-ctx.Done()
		d.recordError(t.ID, "timeout")
		return nil, fmt.Errorf("fixture device %s: %w", t.ID, ctx.Err())
	}

	timer := time.NewTimer(latency)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		d.recordError(t.ID, "timeout")
		return nil, fmt.Errorf("fixture device %s: %w", t.ID, ctx.Err())
	case <-timer.C:
	}

	if mode == DeviceAuthFail {
		d.recordError(t.ID, "auth_failed")
		return nil, fmt.Errorf("fixture device %s: authentication failed", t.ID)
	}

	now := time.Now()
	metric := PrimaryMetricByType[t.ResourceType]
	if metric == "" {
		metric = "up"
	}
	value := 1.0
	if mode == DeviceJitter {
		// Deterministic ±10% drift around 1.0: 1.0, 0.9, 1.1, 1.0, ...
		switch round % 4 {
		case 1:
			value = 0.9
		case 2:
			value = 1.1
		}
	}
	return []edgeplugin.Sample{
		{Metric: "mechops_" + t.ResourceType + "_" + metric, Value: value, Ts: now},
		{Metric: "mechops_" + t.ResourceType + "_latency_ms", Value: float64(latency.Milliseconds()), Ts: now},
	}, nil
}

// SetMode overrides the behaviour of one target.
func (d *FakeDevice) SetMode(targetID string, mode DeviceMode) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.modes[targetID] = mode
}

// SetDefaultMode overrides the behaviour of every target.
func (d *FakeDevice) SetDefaultMode(mode DeviceMode) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.defaultMode = mode
}

// ModeOf reports the behaviour currently configured for a target.
func (d *FakeDevice) ModeOf(targetID string) DeviceMode {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m, ok := d.modes[targetID]; ok {
		return m
	}
	return d.defaultMode
}

// Calls returns how many rounds a target has executed.
func (d *FakeDevice) Calls(targetID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[targetID]
}

// TotalCalls returns the round count summed over all targets.
func (d *FakeDevice) TotalCalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.calls {
		n += c
	}
	return n
}

// LastError returns the last injected error string for a target, or "".
func (d *FakeDevice) LastError(targetID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastError[targetID]
}

func (d *FakeDevice) recordError(targetID, msg string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastError[targetID] = msg
}
