// Package mechops is the edge-side protocol adapter plugin for the highway
// mechanical/electrical operations domain (模块代号 mechops).
//
// It implements plugins.Plugin: the manager pushes a Spec containing the
// target list, the plugin runs one goroutine per target, and every round
// emits mechops_<type>_<metric> PromSamples through push_prom_samples plus a
// TargetHealth entry surfaced through heartbeats.
//
// Adapters are dispatched by protocol, never by resource type — that is the
// precondition for "adding a device type touches zero Go code" (EP-1).
package mechops

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Protocol identifiers — the closed 8-value set shared with the manager.
const (
	ProtocolSNMP             = "snmp"
	ProtocolICMP             = "icmp"
	ProtocolHTTPProbe        = "http_probe"
	ProtocolONVIF            = "onvif"
	ProtocolGB28181          = "gb28181"
	ProtocolModbusTCP        = "modbus_tcp"
	ProtocolSerialDryContact = "serial_drycontact"
	ProtocolAgentProm        = "agent_prom"
)

// Target is one collection target pushed by the manager.
type Target struct {
	// ID is mechops_collect_targets.target_key and matches TargetHealth.ID.
	ID string `json:"id"`
	// ResourceID / ResourceType / SiteCode / SectionCode become the 4 business
	// labels of every emitted sample.
	ResourceID   uint64 `json:"resource_id"`
	ResourceType string `json:"resource_type"`
	SiteCode     string `json:"site_code"`
	SectionCode  string `json:"section_code"`
	ProfileID    uint64 `json:"profile_id"`
	Protocol     string `json:"protocol"`
	AdapterKey   string `json:"adapter_key"`
	Endpoint     string `json:"endpoint"`
	Interval     int    `json:"interval_seconds"`
	TimeoutMS    int    `json:"timeout_ms"`
	RetryMax     int    `json:"retry_max"`
	Spec         map[string]any `json:"spec"`
	CredentialRef string `json:"credential_ref,omitempty"`
}

// Sample is one metric point emitted by an adapter. Metric is the full name
// mechops_<type>_<metric>.
type Sample struct {
	Metric string
	Value  float64
	Ts     time.Time
}

// Adapter turns one device protocol into samples.
type Adapter interface {
	// Key is the registry key and must equal mechops_collect_profiles.adapter_key.
	Key() string
	// Protocols lists the protocol identifiers this adapter handles.
	Protocols() []string
	// Validate checks the spec at Configure time. A failure leaves the plugin
	// in crashed state with TargetHealth.LastError populated.
	Validate(spec map[string]any) error
	// Collect performs one round. Returning an error marks the target failed
	// for that round; partial samples are still pushed.
	Collect(ctx context.Context, t Target) ([]Sample, error)
}

// Registry holds the adapters. Adding a protocol = one implementation + one
// Register call.
type Registry struct {
	byKey  map[string]Adapter
	byProt map[string]Adapter
}

// NewRegistry builds an empty registry.
func NewRegistry() *Registry {
	return &Registry{byKey: map[string]Adapter{}, byProt: map[string]Adapter{}}
}

// Register adds one adapter and indexes its protocols.
func (r *Registry) Register(a Adapter) error {
	if a == nil || a.Key() == "" {
		return errors.New("mechops: adapter key is required")
	}
	if _, exists := r.byKey[a.Key()]; exists {
		return fmt.Errorf("mechops: duplicate adapter key %q", a.Key())
	}
	r.byKey[a.Key()] = a
	for _, p := range a.Protocols() {
		if existing, ok := r.byProt[p]; ok {
			return fmt.Errorf("mechops: protocol %q already served by %q", p, existing.Key())
		}
		r.byProt[p] = a
	}
	return nil
}

// Lookup resolves an adapter by key, falling back to the protocol index.
func (r *Registry) Lookup(key, protocol string) (Adapter, bool) {
	if a, ok := r.byKey[key]; ok {
		return a, true
	}
	a, ok := r.byProt[protocol]
	return a, ok
}

// Keys returns the registered adapter keys (for GET /collect/adapters parity).
func (r *Registry) Keys() []string {
	out := make([]string, 0, len(r.byKey))
	for k := range r.byKey {
		out = append(out, k)
	}
	return out
}

// DefaultRegistry builds the built-in 8-protocol registry.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	for _, a := range []Adapter{
		&ICMPAdapter{}, &HTTPProbeAdapter{}, &SNMPAdapter{}, &AgentPromAdapter{},
		&ModbusAdapter{}, &ONVIFAdapter{}, &GB28181Adapter{}, &DryContactAdapter{},
	} {
		if err := r.Register(a); err != nil {
			panic(err) // static registry: a duplicate key is a programming error
		}
	}
	return r
}
