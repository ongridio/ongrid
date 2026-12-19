package frontierbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	edgebiz "github.com/ongridio/ongrid/internal/manager/biz/edge"
	bizlogs "github.com/ongridio/ongrid/internal/manager/biz/logs"
	metricbiz "github.com/ongridio/ongrid/internal/manager/biz/metric"
	pkgpromwrite "github.com/ongridio/ongrid/internal/pkg/promwrite"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// PromwriteIngester is the narrow surface the push_prom_samples handler
// needs from internal/manager/biz/promwrite. Declared here as an interface
// so this package does not import the biz package directly (matches the
// MetricIngester pattern). A nil value means Prom is disabled — the
// handler still installs but silently 200s so edges back off cleanly.
//
// Post-split (May 2026): the deviceID arg is the host device id resolved
// from the tunnel-side edge_id via the edge_devices(type=host) junction.
// The pre-launch backfill keeps the values numerically equal so naive
// callers that pass edge_id continue to work; new code should resolve
// through DeviceResolver below for correctness.
type PromwriteIngester interface {
	Push(ctx context.Context, deviceID uint64, source string, samples []tunnel.PromSample) error
	PushKubernetes(ctx context.Context, clusterID uint64, source string, samples []tunnel.PromSample) error
}

// DeviceResolver resolves a tunnel-side edge_id to its host device_id
// via the edge_devices(type=host) junction. Optional in Wiring; nil
// falls back to the legacy "edge_id == device_id" assumption (true for
// pre-launch data thanks to the migration's integer reuse).
type DeviceResolver interface {
	LookupHostDevice(ctx context.Context, edgeID uint64) (uint64, error)
}

// KubernetesRegistry reconciles optional Kubernetes metadata from register_edge.
// Implemented by manager/service/k8s without importing that package here.
type KubernetesRegistry interface {
	HandleRegister(ctx context.Context, edgeID uint64, deviceID *uint64, info tunnel.KubernetesInfo) error
	PrepareNodeHost(ctx context.Context, edgeID uint64, info tunnel.KubernetesInfo, host tunnel.HostInfo) (tunnel.HostInfo, error)
	HandleControllerHeartbeat(ctx context.Context, edgeID uint64) error
	LookupControllerCluster(ctx context.Context, edgeID uint64) (uint64, error)
}

// KubernetesInventoryIngester persists controller-pushed Kubernetes snapshots.
type KubernetesInventoryIngester interface {
	IngestInventory(ctx context.Context, edgeID uint64, in tunnel.KubernetesInventoryRequest) (acceptedNodes int, acceptedWorkloads int, acceptedPods int, acceptedEvents int, err error)
}

// NetworkDiscoveryIngester persists passive network-neighbor observations.
// It is optional during rollout so managers can accept newer Edges before
// the network discovery tables are wired into the runtime.
type NetworkDiscoveryIngester interface {
	IngestNetworkDiscovery(ctx context.Context, edgeID uint64, in tunnel.NetworkDiscoveryRequest) (accepted int, err error)
}

// EdgeAuthenticator is the credential surface needed by tunnel lifecycle and
// register_edge. Declaring it at the consumer keeps reconnect recovery
// testable without coupling Wiring to one concrete implementation.
type EdgeAuthenticator interface {
	Authenticate(ctx context.Context, accessKey, secretKey string) (tunnel.Session, error)
}

// TargetHealthSink receives one plugin's per-target health from a heartbeat.
// Implemented in cmd/ongrid (adapter over the mechops domain).
type TargetHealthSink interface {
	IngestTargetHealth(ctx context.Context, edgeID uint64, plugin string, targets []edgebiz.PluginTargetHealth) error
}

// MechopsEventIngester consumes the Edge event-priority channel (FR-205):
// link-state events the Edge noticed outside the collection loop (syslog
// lines, SNMPv2c traps). Declared here, implemented in cmd/ongrid over
// biz/mechops so this package stays free of the domain import.
//
// Optional: a nil value means the manager does not install
// push_mechops_events at all, and an Edge that opens the channel gets the
// "method not found" answer it would get from an older manager.
type MechopsEventIngester interface {
	IngestMechopsEvents(ctx context.Context, edgeID uint64, events []tunnel.MechopsEventItem) (accepted int, err error)
}

// Wiring is the set of biz dependencies the manager-side handlers need.
// It is supplied by cmd/ongrid/main.go and consumed by Install.
type Wiring struct {
	EdgeAuthn      EdgeAuthenticator
	EdgeUC         *edgebiz.Usecase
	// TargetHealthSink is optional. When non-nil, the per-target plugin health
	// piggybacked on the heartbeat is forwarded to the plugin's owning domain
	// (mechops), so a restarted manager re-learns target state from the next
	// heartbeat instead of waiting for a full collection round (D-21).
	TargetHealthSink TargetHealthSink
	// MechopsEventIngester is optional. When non-nil, Install registers
	// MethodPushMechopsEvents so an Edge can report link-state events ahead of
	// the sample path (FR-205). When nil the method is not registered and the
	// sample-driven path stays the only one.
	MechopsEventIngester MechopsEventIngester
	MetricIngester metricbiz.IngestService
	// PromIngester is optional — nil means Prom is disabled. When nil the
	// push_prom_samples handler still installs but silently accepts and
	// drops every batch so edges (which don't know the cloud's Prom state)
	// don't churn on errors.
	PromIngester PromwriteIngester
	// PluginConfigUC is optional. When non-nil, Install registers
	// MethodGetPluginConfigs so edges can pull their plugin config
	// snapshot via tunnel.
	PluginConfigUC PluginConfigFetcher
	// PluginSecrets is optional during rolling upgrades. New edges use it to
	// pull a fixed manager-owned secret slot only after authenticating their
	// tunnel session, then acknowledge configuration application.
	PluginSecrets PluginSecretProvider
	// WebshellRouter routes edge-to-manager shell_output / shell_exit
	// pushes to the live WebSocket bridge for that session. Optional —
	// when nil the two handlers don't install and webshell is disabled.
	WebshellRouter WebshellRouter
	// DeviceResolver, when non-nil, is consulted on every push to map
	// the tunnel session's edge_id to the host device_id used as the
	// metric/log/trace label. Missing or unresolved bindings return zero;
	// callers drop the data instead of substituting an Edge ID.
	DeviceResolver   DeviceResolver
	K8sRegistry      KubernetesRegistry
	K8sInventory     KubernetesInventoryIngester
	NetworkDiscovery NetworkDiscoveryIngester
	Log              *slog.Logger
}

// PluginConfigFetcher is the narrow surface frontierbound needs from
// WebshellRouter is the narrow surface needed by the shell_output /
// shell_exit handlers — *biz/webshell.Router satisfies it.
type WebshellRouter interface {
	DispatchOutput(sid string, data []byte) error
	DispatchExit(sid string, exitCode int, errMsg string)
}

// the edge biz PluginConfigUC. *edgebiz.PluginConfigUC satisfies it.
type PluginConfigFetcher interface {
	FetchForEdge(ctx context.Context, edgeID uint64, unifiedClusterIdentity bool) (*edgebiz.WireSnapshot, error)
}

type PluginSecretProvider interface {
	PluginSecretForEdge(ctx context.Context, edgeID uint64, plugin, slot string, generation uint64) (*bizlogs.PluginSecret, error)
	MarkApplied(ctx context.Context, edgeID, generation uint64, probeID, applyErr string) error
}

// ResolveEdgeID turns the Meta JSON carried on an edge dial into a canonical
// edge id, authenticating the access key on the way. It is the logic behind
// frontier's GetEdgeID callback, exported so the "unregistered edge is
// rejected" contract (SRS 8.1 #37) is assertable without a live frontier
// service: any failure returns (0, err) — the manager never allocates an
// anonymous id, and credential failures collapse to errs.ErrUnauthorized
// inside AccessKeyAuthenticator so the caller cannot enumerate edges.
func ResolveEdgeID(ctx context.Context, authn EdgeAuthenticator, meta []byte, log *slog.Logger) (uint64, error) {
	if log == nil {
		log = slog.Default()
	}
	if authn == nil {
		return 0, errs.ErrNotWiredYet
	}
	var m tunnel.Meta
	if err := json.Unmarshal(meta, &m); err != nil {
		log.Warn("frontierbound: GetEdgeID: bad meta", slog.Any("err", err))
		return 0, fmt.Errorf("bad meta: %w", err)
	}
	sess, err := authn.Authenticate(ctx, m.AccessKey, m.SecretKey)
	if err != nil {
		// AccessKeyAuthenticator already collapses all failure paths to
		// errs.ErrUnauthorized so we don't leak enumeration here.
		log.Warn("frontierbound: edge authn failed", slog.Any("err", err))
		return 0, err
	}
	log.Info("frontierbound: GetEdgeID: authn ok", slog.Uint64("edge_id", sess.EdgeID))
	return sess.EdgeID, nil
}

// Install registers all manager-side reverse-call handlers and the three
// lifecycle callbacks (GetEdgeID, EdgeOnline, EdgeOffline) on the client.
//
// Method names match the constants in internal/pkg/tunnel/messages.go;
// edges send those exact strings on the wire. Payloads are JSON in the
// shapes declared in that same file.
func Install(ctx context.Context, c *Client, w Wiring) error {
	log := w.Log
	if log == nil {
		log = slog.Default()
	}

	// Disabled client (NewDisabled): nothing to register against; report
	// success so main.go's bring-up sequence can continue to the HTTP
	// server. Edge-facing reverse calls won't ever fire, but that is the
	// whole point of the e2e harness path.
	if c.svc == nil {
		log.Info("frontierbound: Install skipped — client is disabled")
		return nil
	}

	if w.EdgeAuthn == nil {
		return fmt.Errorf("frontierbound: Install: EdgeAuthn is required")
	}
	if w.EdgeUC == nil {
		return fmt.Errorf("frontierbound: Install: EdgeUC is required")
	}
	if w.MetricIngester == nil {
		return fmt.Errorf("frontierbound: Install: MetricIngester is required")
	}

	resolveEdgeID := func(meta []byte) (uint64, error) {
		return ResolveEdgeID(ctx, w.EdgeAuthn, meta, log)
	}

	// Lifecycle: GetEdgeID parses the edge's Meta JSON, runs access-key
	// authentication, and returns the resolved EdgeID. Any failure path
	// returns 0 + error so frontier rejects the dial — the manager never
	// allocates anonymous IDs.
	if err := c.RegisterGetEdgeID(ctx, resolveEdgeID); err != nil {
		return fmt.Errorf("frontierbound: register GetEdgeID: %w", err)
	}

	if err := c.RegisterEdgeOnline(ctx, func(edgeID uint64, meta []byte, addr net.Addr) error {
		canonicalEdgeID, err := resolveEdgeID(meta)
		if err == nil {
			c.bindEdgeTransportAt(edgeID, canonicalEdgeID, safeAddr(addr))
		}
		log.Info("frontierbound: edge online",
			slog.Uint64("edge_id", canonicalEdgeID),
			slog.Uint64("transport_edge_id", edgeID),
			slog.String("addr", safeAddr(addr)),
		)
		if err != nil {
			return err
		}
		// Real-time edge_offline alerting was removed in
		// The metric_raw rule on edge_last_seen_seconds_ago auto-resolves
		// once PipelineEvaluator's next tick refreshes the gauge to 0.
		return nil
	}); err != nil {
		return fmt.Errorf("frontierbound: register EdgeOnline: %w", err)
	}

	if err := c.RegisterEdgeOffline(ctx, func(edgeID uint64, _ []byte, addr net.Addr) error {
		// Translate the frontier transport id to the canonical Edge.ID
		// before unbinding — we need the canonical id for the alert
		// notifier and the unbind clears the mapping.
		canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
		if !c.unbindEdgeTransport(edgeID, canonicalEdgeID, safeAddr(addr)) {
			log.Debug("frontierbound: stale or unknown edge offline ignored",
				slog.Uint64("transport_edge_id", edgeID),
				slog.String("addr", safeAddr(addr)),
			)
			return nil
		}
		log.Info("frontierbound: edge offline",
			slog.Uint64("edge_id", canonicalEdgeID),
			slog.Uint64("transport_edge_id", edgeID),
			slog.String("addr", safeAddr(addr)),
		)
		// Persist status=offline so the UI / list endpoints stop showing
		// this edge as online once the tunnel closes. Without this the
		// edges row sticks at status=online with a stale last_seen_at
		// until the next ticker / re-handshake cleans it up.
		if w.EdgeUC != nil && canonicalEdgeID != 0 {
			if err := w.EdgeUC.HandleOffline(ctx, canonicalEdgeID, time.Now().UTC()); err != nil {
				log.Warn("frontierbound: handle offline failed",
					slog.Uint64("edge_id", canonicalEdgeID),
					slog.Any("err", err))
			}
		}
		// Real-time edge_offline alerting was removed in
		// PipelineEvaluator's metric_raw rule on edge_last_seen_seconds_ago
		// fires within one ticker interval (default 30s).
		return nil
	}); err != nil {
		return fmt.Errorf("frontierbound: register EdgeOffline: %w", err)
	}

	// register_edge: persist HostInfo + flip status=online.
	if err := c.Register(ctx, tunnel.MethodRegisterEdge, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
		var in tunnel.RegisterEdgeRequest
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, fmt.Errorf("register_edge: decode: %w", err)
		}
		// Frontier authenticates the tunnel Meta during dial and appends that
		// canonical edge ID to every forwarded RPC. Manager restarts lose only
		// this process-local map while Frontier can keep the authenticated TCP
		// connection alive, so rebuild the identity binding from req.ClientID().
		// Do not trust the legacy credentials in this request body: current edges
		// intentionally leave them empty and carry credentials only in Meta.
		canonicalEdgeID := edgeID
		if canonicalEdgeID == 0 {
			return nil, fmt.Errorf("register_edge: authenticated edge id is missing")
		}
		c.bindEdgeTransport(edgeID, canonicalEdgeID)
		if in.Kubernetes != nil && isKubernetesControllerRole(in.Kubernetes.Role) {
			if err := w.EdgeUC.ClearHostDeviceLink(rpcCtx, canonicalEdgeID); err != nil {
				return nil, fmt.Errorf("register_edge: k8s controller clear host link: %w", err)
			}
			if w.K8sRegistry != nil {
				if err := w.K8sRegistry.HandleRegister(rpcCtx, canonicalEdgeID, nil, *in.Kubernetes); err != nil {
					log.Error("frontierbound: k8s controller register",
						slog.Uint64("edge_id", canonicalEdgeID),
						slog.Uint64("cluster_id", in.Kubernetes.ClusterID),
						slog.Any("err", err),
					)
					return nil, fmt.Errorf("register_edge: k8s controller: %w", err)
				}
			}
			if err := w.EdgeUC.HandleHeartbeat(rpcCtx, canonicalEdgeID, time.Now().UTC()); err != nil {
				return nil, fmt.Errorf("register_edge: k8s controller heartbeat: %w", err)
			}
			c.setKubernetesController(canonicalEdgeID, true)
		} else {
			// Normalize old and new Agent payloads before the generic Host lookup.
			if in.Kubernetes != nil {
				if w.K8sRegistry == nil {
					return nil, fmt.Errorf("register_edge: k8s registry is unavailable")
				}
				var err error
				in.HostInfo, err = w.K8sRegistry.PrepareNodeHost(rpcCtx, canonicalEdgeID, *in.Kubernetes, in.HostInfo)
				if err != nil {
					return nil, fmt.Errorf("register_edge: k8s node: %w", err)
				}
			}
			if err := w.EdgeUC.HandleRegister(rpcCtx, canonicalEdgeID, in.HostInfo, in.AgentVersion); err != nil {
				log.Error("frontierbound: HandleRegister",
					slog.Uint64("edge_id", canonicalEdgeID),
					slog.Uint64("transport_edge_id", edgeID),
					slog.Any("err", err),
				)
				return nil, fmt.Errorf("register_edge: %w", err)
			}
			if in.Kubernetes != nil && w.K8sRegistry != nil {
				var deviceID *uint64
				if w.DeviceResolver != nil {
					if resolved, err := w.DeviceResolver.LookupHostDevice(rpcCtx, canonicalEdgeID); err == nil {
						deviceID = &resolved
					}
				}
				if err := w.K8sRegistry.HandleRegister(rpcCtx, canonicalEdgeID, deviceID, *in.Kubernetes); err != nil {
					return nil, fmt.Errorf("register_edge: k8s node: %w", err)
				}
			}
			c.setKubernetesController(canonicalEdgeID, false)
		}
		c.bindEdgeTransport(edgeID, canonicalEdgeID)
		out := tunnel.RegisterEdgeResponse{
			EdgeID:             canonicalEdgeID,
			ServerTime:         time.Now().UTC().Unix(),
			MetricsCompression: tunnel.MetricsCompressionSnappy,
		}
		return json.Marshal(out)
	}); err != nil {
		return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodRegisterEdge, err)
	}

	// heartbeat: bump last_seen_at.
	if err := c.Register(ctx, tunnel.MethodHeartbeat, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
		var in tunnel.HeartbeatRequest
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, fmt.Errorf("heartbeat: decode: %w", err)
		}
		canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
		if canonicalEdgeID == 0 {
			return nil, fmt.Errorf("heartbeat: edge binding not ready; re-register required")
		}
		if in.EdgeID != 0 && in.EdgeID != canonicalEdgeID {
			return nil, fmt.Errorf("heartbeat: edge id mismatch")
		}
		ts := time.Unix(in.Ts, 0).UTC()
		if in.Ts == 0 {
			ts = time.Now().UTC()
		}
		if err := w.EdgeUC.HandleHeartbeat(rpcCtx, canonicalEdgeID, ts); err != nil {
			log.Warn("frontierbound: HandleHeartbeat",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Uint64("transport_edge_id", edgeID),
				slog.Any("err", err),
			)
			return nil, fmt.Errorf("heartbeat: %w", err)
		}
		if err := refreshKubernetesControllerHeartbeat(rpcCtx, c, w.K8sRegistry, canonicalEdgeID); err != nil {
			log.Warn("frontierbound: refresh k8s controller heartbeat",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Any("err", err),
			)
		}
		// Piggybacked plugin health (best-effort, in-memory only). Lets the
		// UI show "logs: crashed — binary missing" instead of silent empty
		// telemetry. Never fail the heartbeat on this.
		if len(in.Plugins) > 0 {
			items := make([]edgebiz.PluginHealth, 0, len(in.Plugins))
			for _, p := range in.Plugins {
				targets := make([]edgebiz.PluginTargetHealth, 0, len(p.Targets))
				for _, t := range p.Targets {
					targets = append(targets, edgebiz.PluginTargetHealth{
						ID:            t.ID,
						Name:          t.Name,
						Kind:          t.Kind,
						State:         t.State,
						LastError:     t.LastError,
						Samples:       t.Samples,
						LastSuccessAt: unixOrZero(t.LastSuccessAt),
						UpdatedAt:     unixOrZero(t.UpdatedAt),
					})
				}
				if w.TargetHealthSink != nil && p.Name == "mechops" && len(targets) > 0 {
					if err := w.TargetHealthSink.IngestTargetHealth(rpcCtx, canonicalEdgeID, p.Name, targets); err != nil {
						log.Warn("frontierbound: mechops target health sink", slog.Any("err", err))
					}
				}
				items = append(items, edgebiz.PluginHealth{
					Candidates:     p.Candidates,
					DiscoveryError: p.DiscoveryError,
					Name:           p.Name,
					State:          p.State,
					LastError:      p.LastError,
					RestartCount:   p.RestartCount,
					PID:            p.PID,
					StartedAt:      unixOrZero(p.StartedAt),
					UpdatedAt:      unixOrZero(p.UpdatedAt),
					Targets:        targets,
					// S-14 edge ring buffer (mechops only; zero for the rest).
					BufferDepth:    p.BufferDepth,
					BufferOverflow: p.BufferOverflow,
				})
			}
			w.EdgeUC.RecordPluginHealth(canonicalEdgeID, items)
		}
		return json.Marshal(tunnel.HeartbeatResponse{})
	}); err != nil {
		return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodHeartbeat, err)
	}

	if err := c.Register(ctx, tunnel.MethodPushK8sInventory, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
		var in tunnel.KubernetesInventoryRequest
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, fmt.Errorf("push_k8s_inventory: decode: %w", err)
		}
		canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
		if in.EdgeID != 0 && canonicalEdgeID != 0 && in.EdgeID != canonicalEdgeID {
			log.Warn("frontierbound: k8s inventory edge_id mismatch ignored",
				slog.Uint64("body_edge_id", in.EdgeID),
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Uint64("transport_edge_id", edgeID),
				slog.Uint64("cluster_id", in.ClusterID),
			)
		}
		if canonicalEdgeID == 0 {
			return json.Marshal(tunnel.KubernetesInventoryResponse{})
		}
		if w.K8sInventory == nil {
			return json.Marshal(tunnel.KubernetesInventoryResponse{
				AcceptedNodes:     len(in.Nodes),
				AcceptedWorkloads: len(in.Workloads),
				AcceptedPods:      len(in.Pods),
				AcceptedEvents:    len(in.Events),
			})
		}
		acceptedNodes, acceptedWorkloads, acceptedPods, acceptedEvents, err := w.K8sInventory.IngestInventory(rpcCtx, canonicalEdgeID, in)
		if err != nil {
			log.Warn("frontierbound: k8s inventory ingest",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Uint64("transport_edge_id", edgeID),
				slog.Uint64("cluster_id", in.ClusterID),
				slog.Int("nodes", len(in.Nodes)),
				slog.Int("workloads", len(in.Workloads)),
				slog.Int("pods", len(in.Pods)),
				slog.Int("events", len(in.Events)),
				slog.Any("err", err),
			)
			return nil, fmt.Errorf("push_k8s_inventory: %w", err)
		}
		return json.Marshal(tunnel.KubernetesInventoryResponse{
			AcceptedNodes:     acceptedNodes,
			AcceptedWorkloads: acceptedWorkloads,
			AcceptedPods:      acceptedPods,
			AcceptedEvents:    acceptedEvents,
		})
	}); err != nil {
		return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodPushK8sInventory, err)
	}

	// push_host_metrics: forward batches to the ingester.
	if err := c.Register(ctx, tunnel.MethodPushHostMetrics, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
		var in tunnel.PushHostMetricsRequest
		if err := tunnel.DecodeMetricsRequest(body, &in); err != nil {
			return nil, fmt.Errorf("push_host_metrics: decode: %w", err)
		}
		canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
		if in.EdgeID != 0 && canonicalEdgeID != 0 && in.EdgeID != canonicalEdgeID {
			return nil, fmt.Errorf("push_host_metrics: edge id mismatch")
		}
		if canonicalEdgeID == 0 {
			// Edge hasn't completed register_edge yet (race on first
			// connect). Silent drop — edge will retry once the binding
			// is set up. Letting transport ID through would create
			// ghost edge_id labels in Prom (v0.7.39 fix).
			return json.Marshal(tunnel.PushHostMetricsResponse{Accepted: 0})
		}
		deviceID := resolveDeviceID(rpcCtx, w.DeviceResolver, canonicalEdgeID)
		if deviceID == 0 {
			// Host junction missing — drop rather than write edge_id as a
			// bogus device_id label (issue #96). Accepted=0 lets the edge
			// retry; the link is created by register_edge.
			log.Warn("frontierbound: push_host_metrics dropped — device_id unresolved (edge_devices host junction missing; edge needs to (re)register)",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Uint64("transport_edge_id", edgeID),
				slog.Int("n", len(in.Points)),
			)
			return json.Marshal(tunnel.PushHostMetricsResponse{Accepted: 0})
		}
		if err := w.MetricIngester.Push(rpcCtx, deviceID, in.Points); err != nil {
			// Defensive symmetry with push_prom_samples: today's
			// MetricIngester (metric.IngestService / the no-op host
			// ingester) never returns a remote_write error, but if it is
			// ever backed by Prom again a permanent rejection must be
			// confirmed-and-dropped instead of retried by the Edge.
			if dropPermanentPromSamples(log, err, canonicalEdgeID, "host_metrics", len(in.Points)) {
				return json.Marshal(tunnel.PushHostMetricsResponse{Accepted: uint32(len(in.Points))})
			}
			log.Warn("frontierbound: ingest push",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Uint64("transport_edge_id", edgeID),
				slog.Int("n", len(in.Points)),
				slog.Any("err", err),
			)
			return nil, fmt.Errorf("push_host_metrics: %w", err)
		}
		out := tunnel.PushHostMetricsResponse{Accepted: uint32(len(in.Points))}
		return json.Marshal(out)
	}); err != nil {
		return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodPushHostMetrics, err)
	}

	// push_prom_samples: forward open-set samples to Prometheus via the
	// promwrite ingester. When the ingester is nil (Prom disabled), accept
	// silently — the edge has no business knowing the cloud's Prom state.
	if err := c.Register(ctx, tunnel.MethodPushPromSamples, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
		var in tunnel.PushPromSamplesRequest
		if err := tunnel.DecodeMetricsRequest(body, &in); err != nil {
			return nil, fmt.Errorf("push_prom_samples: decode: %w", err)
		}
		canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
		if in.EdgeID != 0 && canonicalEdgeID != 0 && in.EdgeID != canonicalEdgeID {
			return nil, fmt.Errorf("push_prom_samples: edge id mismatch")
		}
		n := len(in.Samples)
		if canonicalEdgeID == 0 {
			// Registration is incomplete. Do not write a transport ID as an
			// edge label or acknowledge data that has not reached ingestion.
			return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: 0})
		}
		if w.PromIngester == nil {
			// Prom disabled / not wired. Quiet drop, return Accepted=n so the
			// edge does not retry. We still log at DEBUG for diagnosis.
			log.Debug("frontierbound: push_prom_samples dropped (prom disabled)",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Uint64("transport_edge_id", edgeID),
				slog.String("source", in.Source),
				slog.Int("n", n),
			)
			return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: n})
		}
		if isKubernetesPromSource(in.Source) {
			clusterID := lookupK8sControllerCluster(rpcCtx, w.K8sRegistry, canonicalEdgeID, log)
			if clusterID == 0 {
				log.Warn("frontierbound: k8s push_prom_samples dropped — controller cluster unresolved",
					slog.Uint64("edge_id", canonicalEdgeID),
					slog.Uint64("transport_edge_id", edgeID),
					slog.String("source", in.Source),
					slog.Int("n", n),
				)
				return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: 0})
			}
			if err := w.PromIngester.PushKubernetes(rpcCtx, clusterID, in.Source, in.Samples); err != nil {
				if dropPermanentPromSamples(log, err, canonicalEdgeID, in.Source, n) {
					return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: n})
				}
				log.Warn("frontierbound: k8s prom ingest push",
					slog.Uint64("edge_id", canonicalEdgeID),
					slog.Uint64("transport_edge_id", edgeID),
					slog.Uint64("cluster_id", clusterID),
					slog.String("source", in.Source),
					slog.Int("n", n),
					slog.Any("err", err),
				)
				return nil, fmt.Errorf("push_prom_samples: %w", err)
			}
			return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: n})
		}
		deviceID := resolveDeviceID(rpcCtx, w.DeviceResolver, canonicalEdgeID)
		if deviceID == 0 {
			clusterID := lookupK8sControllerCluster(rpcCtx, w.K8sRegistry, canonicalEdgeID, log)
			if clusterID != 0 {
				if err := w.PromIngester.PushKubernetes(rpcCtx, clusterID, in.Source, in.Samples); err != nil {
					if dropPermanentPromSamples(log, err, canonicalEdgeID, in.Source, n) {
						return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: n})
					}
					log.Warn("frontierbound: k8s prom ingest push",
						slog.Uint64("edge_id", canonicalEdgeID),
						slog.Uint64("transport_edge_id", edgeID),
						slog.Uint64("cluster_id", clusterID),
						slog.String("source", in.Source),
						slog.Int("n", n),
						slog.Any("err", err),
					)
					return nil, fmt.Errorf("push_prom_samples: %w", err)
				}
				return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: n})
			}
			// Host junction missing: leave the snapshot unconfirmed so a
			// later collection tick can retry after registration repairs it.
			log.Warn("frontierbound: push_prom_samples dropped — device_id unresolved (edge_devices host junction missing; edge needs to (re)register)",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Uint64("transport_edge_id", edgeID),
				slog.String("source", in.Source),
				slog.Int("n", n),
			)
			return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: 0})
		}
		if err := w.PromIngester.Push(rpcCtx, deviceID, in.Source, in.Samples); err != nil {
			if dropPermanentPromSamples(log, err, canonicalEdgeID, in.Source, n) {
				return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: n})
			}
			log.Warn("frontierbound: prom ingest push",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Uint64("transport_edge_id", edgeID),
				slog.String("source", in.Source),
				slog.Int("n", n),
				slog.Any("err", err),
			)
			return nil, fmt.Errorf("push_prom_samples: %w", err)
		}
		return json.Marshal(tunnel.PushPromSamplesResponse{Accepted: n})
	}); err != nil {
		return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodPushPromSamples, err)
	}

	// push_mechops_events: the event-priority channel (FR-205). Registered only
	// when the mechops domain is wired — an installation without it keeps the
	// pre-FR-205 surface instead of silently accepting events nobody applies.
	if w.MechopsEventIngester != nil {
		if err := c.Register(ctx, tunnel.MethodPushMechopsEvents, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
			var in tunnel.PushMechopsEventsRequest
			if err := json.Unmarshal(body, &in); err != nil {
				return nil, fmt.Errorf("push_mechops_events: decode: %w", err)
			}
			canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
			// Same rule as push_prom_samples: the body's edge_id is a claim,
			// the authenticated tunnel identity is the fact.
			if in.EdgeID != 0 && canonicalEdgeID != 0 && in.EdgeID != canonicalEdgeID {
				return nil, fmt.Errorf("push_mechops_events: edge id mismatch")
			}
			if canonicalEdgeID == 0 {
				// Registration incomplete: acknowledge nothing so the Edge does
				// not believe the event landed.
				return json.Marshal(tunnel.PushMechopsEventsResponse{Accepted: 0})
			}
			accepted, err := w.MechopsEventIngester.IngestMechopsEvents(rpcCtx, canonicalEdgeID, in.Events)
			if err != nil {
				log.Warn("frontierbound: mechops event ingest",
					slog.Uint64("edge_id", canonicalEdgeID),
					slog.Uint64("transport_edge_id", edgeID),
					slog.Int("n", len(in.Events)),
					slog.Any("err", err),
				)
				return nil, fmt.Errorf("push_mechops_events: %w", err)
			}
			log.Info("frontierbound: mechops events ingested",
				slog.Uint64("edge_id", canonicalEdgeID),
				slog.Int("n", len(in.Events)),
				slog.Int("accepted", accepted),
			)
			return json.Marshal(tunnel.PushMechopsEventsResponse{Accepted: accepted})
		}); err != nil {
			return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodPushMechopsEvents, err)
		}
	}

	if err := c.Register(ctx, tunnel.MethodPushNetworkDiscovery, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
		var in tunnel.NetworkDiscoveryRequest
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, fmt.Errorf("push_network_discovery: decode: %w", err)
		}
		canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
		if in.EdgeID != 0 && canonicalEdgeID != 0 && in.EdgeID != canonicalEdgeID {
			return nil, fmt.Errorf("push_network_discovery: edge id mismatch")
		}
		if canonicalEdgeID == 0 || w.NetworkDiscovery == nil {
			return json.Marshal(tunnel.NetworkDiscoveryResponse{Accepted: 0})
		}
		accepted, err := w.NetworkDiscovery.IngestNetworkDiscovery(rpcCtx, canonicalEdgeID, in)
		if err != nil {
			return nil, fmt.Errorf("push_network_discovery: %w", err)
		}
		return json.Marshal(tunnel.NetworkDiscoveryResponse{Accepted: accepted})
	}); err != nil {
		return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodPushNetworkDiscovery, err)
	}

	// get_plugin_configs: serve the edge its own plugin config snapshot
	//Optional — only registered when PluginConfigUC is wired
	// (lets ongrid run without the plugin runtime when no plugins are
	// in use).
	if w.PluginConfigUC != nil {
		if err := c.Register(ctx, tunnel.MethodGetPluginConfigs, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
			if len(body) > 16<<10 {
				return nil, fmt.Errorf("get_plugin_configs: request too large")
			}
			var in tunnel.GetPluginConfigsRequest
			if len(body) != 0 {
				if err := json.Unmarshal(body, &in); err != nil {
					return nil, fmt.Errorf("get_plugin_configs: decode: %w", err)
				}
			}
			canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
			snap, err := w.PluginConfigUC.FetchForEdge(rpcCtx, canonicalEdgeID, in.UnifiedClusterIdentity)
			if err != nil {
				return nil, fmt.Errorf("get_plugin_configs: %w", err)
			}
			// Convert biz snapshot to wire snapshot (same shape, separate
			// types so internal/pkg/tunnel stays biz-free).
			labelDeviceID := resolveDeviceID(rpcCtx, w.DeviceResolver, canonicalEdgeID)
			out := tunnel.GetPluginConfigsResponse{
				EdgeID:   labelDeviceID,
				DeviceID: labelDeviceID,
				Configs:  make(map[string]tunnel.GetPluginConfigsEntry, len(snap.Configs)),
			}
			for name, cfg := range snap.Configs {
				out.Configs[name] = tunnel.GetPluginConfigsEntry{
					Enabled:  cfg.Enabled,
					Endpoint: cfg.Endpoint,
					Spec:     cfg.Spec,
				}
			}
			return json.Marshal(out)
		}); err != nil {
			return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodGetPluginConfigs, err)
		}
	}

	if w.PluginSecrets != nil {
		if err := c.Register(ctx, tunnel.MethodGetPluginSecret, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
			if len(body) > 16<<10 {
				return nil, fmt.Errorf("get_plugin_secret: request too large")
			}
			var in tunnel.GetPluginSecretRequest
			if err := json.Unmarshal(body, &in); err != nil {
				return nil, fmt.Errorf("get_plugin_secret: decode: %w", err)
			}
			canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
			if canonicalEdgeID == 0 {
				return nil, fmt.Errorf("get_plugin_secret: edge binding not ready")
			}
			secret, err := w.PluginSecrets.PluginSecretForEdge(rpcCtx, canonicalEdgeID, in.Plugin, in.Slot, in.Generation)
			if err != nil {
				return nil, fmt.Errorf("get_plugin_secret: %w", err)
			}
			return json.Marshal(tunnel.GetPluginSecretResponse{
				Generation: secret.Generation,
				Content:    secret.Content,
				SHA256:     secret.SHA256,
			})
		}); err != nil {
			return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodGetPluginSecret, err)
		}
	}

	if err := c.Register(ctx, tunnel.MethodReportPluginConfigApplied, func(rpcCtx context.Context, edgeID uint64, body []byte) ([]byte, error) {
		if len(body) > 16<<10 {
			return nil, fmt.Errorf("report_plugin_config_applied: request too large")
		}
		var in tunnel.ReportPluginConfigAppliedRequest
		if err := json.Unmarshal(body, &in); err != nil {
			return nil, fmt.Errorf("report_plugin_config_applied: decode: %w", err)
		}
		if in.Plugin != "logs" && in.Plugin != "profiles" {
			return nil, fmt.Errorf("report_plugin_config_applied: unsupported plugin")
		}
		canonicalEdgeID := c.canonicalizeEdgeID(edgeID)
		if canonicalEdgeID == 0 {
			return nil, fmt.Errorf("report_plugin_config_applied: edge binding not ready")
		}
		if in.Plugin == "profiles" {
			state := "running"
			lastError := ""
			if !in.Applied {
				state = "crashed"
				lastError = strings.TrimSpace(in.ErrorClass)
				if lastError == "" {
					lastError = "configuration rejected"
				}
			}
			w.EdgeUC.RecordPluginHealthUpdate(canonicalEdgeID, edgebiz.PluginHealth{Name: "profiles", State: state, LastError: lastError})
			return json.Marshal(tunnel.ReportPluginConfigAppliedResponse{OK: true})
		}
		if w.PluginSecrets == nil {
			return nil, fmt.Errorf("report_plugin_config_applied: plugin secrets unavailable")
		}
		applyErr := ""
		if !in.Applied {
			applyErr = strings.TrimSpace(in.ErrorClass)
			if applyErr == "" {
				applyErr = "configuration rejected"
			}
		}
		if err := w.PluginSecrets.MarkApplied(rpcCtx, canonicalEdgeID, in.Generation, in.ProbeID, applyErr); err != nil {
			return nil, fmt.Errorf("report_plugin_config_applied: %w", err)
		}
		return json.Marshal(tunnel.ReportPluginConfigAppliedResponse{OK: true})
	}); err != nil {
		return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodReportPluginConfigApplied, err)
	}

	// shell_output / shell_exit: edge-to-manager pushes for the WebSSH
	// streaming layer. Each chunk is routed by SessionID to the live
	// WebSocket bridge.
	if w.WebshellRouter != nil {
		if err := c.Register(ctx, tunnel.MethodShellOutput, func(rpcCtx context.Context, _ uint64, body []byte) ([]byte, error) {
			var in tunnel.ShellOutputRequest
			if err := json.Unmarshal(body, &in); err != nil {
				return nil, fmt.Errorf("shell_output: decode: %w", err)
			}
			if err := w.WebshellRouter.DispatchOutput(in.SessionID, in.Data); err != nil {
				log.Warn("frontierbound: shell_output dispatch",
					slog.String("session_id", in.SessionID), slog.Any("err", err))
			}
			return json.Marshal(tunnel.ShellOutputResponse{})
		}); err != nil {
			return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodShellOutput, err)
		}
		if err := c.Register(ctx, tunnel.MethodShellExit, func(rpcCtx context.Context, _ uint64, body []byte) ([]byte, error) {
			var in tunnel.ShellExitRequest
			if err := json.Unmarshal(body, &in); err != nil {
				return nil, fmt.Errorf("shell_exit: decode: %w", err)
			}
			w.WebshellRouter.DispatchExit(in.SessionID, in.ExitCode, in.Err)
			return json.Marshal(tunnel.ShellExitResponse{})
		}); err != nil {
			return fmt.Errorf("frontierbound: register %q: %w", tunnel.MethodShellExit, err)
		}
	}

	log.Info("frontierbound: handlers installed")
	return nil
}

func isKubernetesControllerRole(role string) bool {
	switch role {
	case "controller":
		return true
	default:
		return false
	}
}

// dropPermanentPromSamples reports whether a failed ingest must be
// confirmed-and-discarded rather than surfaced as an RPC error.
//
// Permanent rejections (4xx such as Prometheus 400 "out of order sample"
// for samples older than storage.tsdb.out_of_order_time_window) can never
// be satisfied by replaying the same bytes: the batch is already too old.
// The Edge only advances its per-source snapshot cursor once the RPC
// reports the batch as accepted, so returning an error here makes every
// MetricsInterval re-encode and re-send the identical stale snapshot
// forever. Accepting it with Accepted=n and a nil error is the same
// contract the "Prom disabled" branch of push_prom_samples already relies
// on ("Quiet drop, return Accepted=n so the edge does not retry"); the
// difference is that this path discards real data, so it logs at WARN —
// that WARN is the primary signal for the resulting data gap.
//
// Retryable failures (5xx, 408, 429, transport timeouts) are NOT dropped
// here: callers keep the previous behaviour of returning the error so the
// Edge retries on its next tick.
//
// The boolean is computed with errors.As rather than IsPermanent because
// the WARN wants the structured status/body.
func dropPermanentPromSamples(log *slog.Logger, err error, edgeID uint64, source string, n int) bool {
	var perr *pkgpromwrite.PermanentError
	if !errors.As(err, &perr) {
		return false
	}
	log.Warn("frontierbound: prom samples dropped — permanent remote_write rejection (batch can never be accepted; confirm to the Edge to stop the replay loop)",
		slog.Uint64("edge_id", edgeID),
		slog.String("source", source),
		slog.Int("n", n),
		slog.Int("status", perr.Status),
		slog.String("body", perr.Body),
	)
	return true
}

// NotifyPluginConfigsChanged pushes a reload notification to one edge.
// Cloud → edge RPC; the edge handler simply triggers Supervisor.Reload.
// Body is empty by design — edge re-fetches via MethodGetPluginConfigs
// to avoid wire-format coupling between push payload and pull response.
//
// Failure modes are caller's responsibility to log; in particular this
// is fire-and-forget for the biz layer because the edge's 60s
// safety-net poll catches missed pushes anyway.
// Implements edgebiz.EdgeReloadNotifier.
func (c *Client) NotifyPluginConfigsChanged(ctx context.Context, edgeID uint64) error {
	_, err := c.Call(ctx, edgeID, tunnel.MethodPluginConfigsChanged, []byte("{}"))
	return err
}

// safeAddr renders a net.Addr without panicking on nil.
func safeAddr(a net.Addr) string {
	if a == nil {
		return ""
	}
	return a.String()
}

// resolveDeviceID maps a tunnel-side edge_id to the host device_id
// labelled into the push pipeline. Returns the resolved device_id, or 0
// when it cannot be resolved.
//
// It MUST NOT fall back to edge_id. After the edge/device entity split
// (May 2026) edge_id and device.ID are independent auto-increment
// sequences, so a fallback writes a WRONG device_id label into the
// immutable Prometheus TSDB (issue #96 — Monitor showed edge_ids like
// 10/11/12 that don't exist on the Devices page). Callers MUST drop the
// batch when this returns 0 rather than persist a bogus label.
func resolveDeviceID(ctx context.Context, dr DeviceResolver, edgeID uint64) uint64 {
	if dr == nil || edgeID == 0 {
		return 0
	}
	id, err := dr.LookupHostDevice(ctx, edgeID)
	if err != nil || id == 0 {
		// Host junction not resolvable (edge not yet linked to a device).
		// Return 0 so the caller drops this batch instead of polluting
		// history with edge_id-as-device_id.
		return 0
	}
	return id
}

func isKubernetesPromSource(source string) bool {
	return strings.HasPrefix(strings.TrimSpace(source), "k8s:")
}

func lookupK8sControllerCluster(ctx context.Context, reg KubernetesRegistry, edgeID uint64, log *slog.Logger) uint64 {
	if reg == nil || edgeID == 0 {
		return 0
	}
	clusterID, err := reg.LookupControllerCluster(ctx, edgeID)
	if err != nil {
		if log != nil {
			log.Warn("frontierbound: lookup k8s controller cluster failed",
				slog.Uint64("edge_id", edgeID),
				slog.Any("err", err),
			)
		}
		return 0
	}
	return clusterID
}

func refreshKubernetesControllerHeartbeat(ctx context.Context, c *Client, reg KubernetesRegistry, edgeID uint64) error {
	if reg == nil || edgeID == 0 {
		return nil
	}
	isController, known := c.kubernetesControllerState(edgeID)
	if !known {
		clusterID, err := reg.LookupControllerCluster(ctx, edgeID)
		if err != nil {
			return fmt.Errorf("lookup controller cluster: %w", err)
		}
		isController = clusterID != 0
		c.setKubernetesController(edgeID, isController)
	}
	if !isController {
		return nil
	}
	if err := reg.HandleControllerHeartbeat(ctx, edgeID); err != nil {
		return fmt.Errorf("handle controller heartbeat: %w", err)
	}
	return nil
}

// unixOrZero converts a unix-seconds wire value to a UTC time, returning the
// zero time for 0 (the edge sends 0 for "never started" / unset).
func unixOrZero(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}
