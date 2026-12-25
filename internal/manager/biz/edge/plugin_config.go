package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	model "github.com/ongridio/ongrid/internal/manager/model/edge"
	"github.com/ongridio/ongrid/internal/pkg/autoapm"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// PluginConfigRepo is the narrow persistence contract this biz layer
// needs. *sqlite.PluginConfigRepo satisfies it.
type PluginConfigRepo interface {
	UpdateNodeLogSpec(ctx context.Context, edgeID, expectedHostID uint64, patch func(string) (string, error)) (*model.PluginConfig, error)
	ListByEdge(ctx context.Context, edgeID uint64) ([]*model.PluginConfig, error)
	ListAutoAPMSpecs(ctx context.Context) ([]string, error)
	Get(ctx context.Context, edgeID uint64, plugin string) (*model.PluginConfig, error)
	Upsert(ctx context.Context, in *model.PluginConfig) (*model.PluginConfig, error)
	Delete(ctx context.Context, edgeID uint64, plugin string) error
	CountByPlugin(ctx context.Context) (map[string]int64, error)
}

// EdgeReloadNotifier abstracts "tell this edge to re-fetch its plugin
// configs". Implemented by frontierbound.Client.PluginConfigsChanged.
type EdgeReloadNotifier interface {
	NotifyPluginConfigsChanged(ctx context.Context, edgeID uint64) error
}

// DatabaseMetricsSecretWriter writes a managed databasemetrics credential file
// on an edge. Implemented by the frontierbound client. The manager calls this
// during a UI save and then persists only the non-secret plugin spec.
type DatabaseMetricsSecretWriter interface {
	WriteDatabaseMetricsSecrets(ctx context.Context, edgeID uint64, reqs []tunnel.WriteDatabaseMetricsSecretRequest) error
}

// EndpointResolver returns the data plane endpoint a given plugin
// should push to. Implementation lives at the wiring site (cmd/ongrid)
// because it composes ONGRID_PUBLIC_URL + the per-plugin path AND
// consults system_settings (loki.url / tempo.url) so an admin edit in
// the Integrations UI re-targets edges automatically. Stubbed out as
// an interface so PluginConfigUC stays testable without env.
//
// ctx is threaded through so the resolver can hit the cached settings
// service without inventing a background context that ignores deadlines.
type EndpointResolver interface {
	Endpoint(ctx context.Context, plugin string) string
}

// PluginRuntimeOverlayProvider supplies manager-owned, non-sensitive runtime
// settings that must not be editable through a per-edge plugin row. The log
// backend service uses it to project the selected backend generation into the
// existing logs plugin snapshot while keeping the control channel unchanged.
type PluginRuntimeOverlayProvider interface {
	PluginRuntimeOverlay(ctx context.Context, edgeID uint64, plugin string) (map[string]interface{}, error)
}

// PluginConfigUC is the use-case for managing per-edge plugin configs.
//
// Two consumers:
//   - HTTP API (UI): list / set / delete via internal/manager/server/edge.
//   - Tunnel RPC (edge): FetchForEdge serves the wire snapshot when an
//     edge calls MethodGetPluginConfigs.
//
// On any mutating call, UC fires-and-forgets a reload notification to
// the affected edge so changes propagate within seconds, not within the
// edge's 60s safety-net poll window.
type PluginConfigUC struct {
	hostID                     uint64
	hostTarget                 HostConfigTarget
	kubernetesTelemetryCluster func(context.Context, uint64) (uint64, uint64, error)
	kubernetesLogPaths         func(context.Context, uint64) ([]string, bool, error)
	kubernetesAutoAPM          func(context.Context, uint64) (*autoapm.Spec, bool, error)
	kubernetesAutoAPMSpecs     func(context.Context) ([]string, error)
	repo                       PluginConfigRepo
	notifier                   EdgeReloadNotifier
	secretWriter               DatabaseMetricsSecretWriter
	resolver                   EndpointResolver
	runtime                    PluginRuntimeOverlayProvider
	autoAPMEnvironment         func(context.Context, uint64) (string, string, error)
	log                        *slog.Logger
}

var _ PluginConfigSeeder = (*PluginConfigUC)(nil)

// NewPluginConfigUC builds the use-case. notifier may be nil during
// startup (before frontierbound is wired); calls become no-ops then.
// resolver MUST be non-nil — without it FetchForEdge can't tell the edge
// where to push.
func NewPluginConfigUC(repo PluginConfigRepo, notifier EdgeReloadNotifier, resolver EndpointResolver, log *slog.Logger) *PluginConfigUC {
	if log == nil {
		log = slog.Default()
	}
	return &PluginConfigUC{repo: repo, notifier: notifier, resolver: resolver, log: log}
}

// UpsertSpec implements PluginConfigSeeder for newly created Edge identities.
// Reuse Set so seed rows receive the same validation and persistence behavior
// as operator-managed plugin settings.
func (uc *PluginConfigUC) UpsertSpec(ctx context.Context, edgeID uint64, plugin string, enabled bool, specJSON string) error {
	var spec map[string]interface{}
	if specJSON != "" {
		if err := json.Unmarshal([]byte(specJSON), &spec); err != nil {
			return fmt.Errorf("%w: decode seed spec: %v", errs.ErrInvalid, err)
		}
	}
	_, err := uc.Set(ctx, edgeID, plugin, SetInput{Enabled: enabled, Spec: spec})
	return err
}

// SetNotifier injects the notifier post-construction. cmd/ongrid wires
// the use-case before frontierbound is ready, then back-fills the
// notifier once the tunnel is alive.
func (uc *PluginConfigUC) SetNotifier(n EdgeReloadNotifier) { uc.notifier = n }

// SetDatabaseMetricsSecretWriter injects the edge-side credential writer once
// frontierbound is alive.
func (uc *PluginConfigUC) SetDatabaseMetricsSecretWriter(w DatabaseMetricsSecretWriter) {
	uc.secretWriter = w
}

// SetRuntimeOverlayProvider injects manager-owned plugin runtime overlays.
func (uc *PluginConfigUC) SetRuntimeOverlayProvider(provider PluginRuntimeOverlayProvider) {
	uc.runtime = provider
}

func (uc *PluginConfigUC) SetAutoAPMEnvironmentProvider(provider func(context.Context, uint64) (string, string, error)) {
	uc.autoAPMEnvironment = provider
}

func (uc *PluginConfigUC) SetKubernetesAutoAPMProvider(provider func(context.Context, uint64) (*autoapm.Spec, bool, error), specs func(context.Context) ([]string, error)) {
	uc.kubernetesAutoAPM, uc.kubernetesAutoAPMSpecs = provider, specs
}

func (uc *PluginConfigUC) SetKubernetesTelemetryProvider(provider func(context.Context, uint64) (uint64, uint64, error)) {
	uc.kubernetesTelemetryCluster = provider
}

func (uc *PluginConfigUC) NotifyAutoAPMChanged(ctx context.Context, edgeID uint64) {
	uc.notify(ctx, edgeID, model.PluginNameAutoAPM)
}

type AutoAPMDefaults struct {
	Environment string `json:"environment"`
	ClusterName string `json:"cluster_name"`
}

func (uc *PluginConfigUC) autoAPMDefaults(ctx context.Context, edgeID uint64) (*AutoAPMDefaults, error) {
	if uc.autoAPMEnvironment == nil {
		return nil, nil
	}
	environment, cluster, err := uc.autoAPMEnvironment(ctx, edgeID)
	if err != nil {
		return nil, fmt.Errorf("resolve auto APM environment: %w", err)
	}
	return &AutoAPMDefaults{Environment: environment, ClusterName: cluster}, nil
}

// IsEnabled resolves the effective plugin policy for one Edge. An explicit
// row wins; otherwise the same default used by ListForUI/FetchForEdge applies.
func (uc *PluginConfigUC) IsEnabled(ctx context.Context, edgeID uint64, plugin string) (bool, error) {
	if edgeID == 0 || !model.IsKnownPluginName(plugin) {
		return false, errs.ErrInvalid
	}
	if plugin == model.PluginNameLogs {
		if cfg, managed, err := uc.kubernetesLogsConfig(ctx, edgeID); err != nil || managed {
			return cfg.Enabled, err
		}
	}
	if plugin == model.PluginNameAutoAPM {
		if uc.kubernetesAutoAPM != nil {
			spec, managed, err := uc.kubernetesAutoAPM(ctx, edgeID)
			if err != nil {
				return false, err
			}
			if managed && spec == nil {
				return false, nil
			}
		}
		return true, nil
	}
	row, err := uc.repo.Get(ctx, edgeID, plugin)
	cfg := WireConfig{Enabled: pluginDefaultEnabled[plugin]}
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return false, err
	}
	if row != nil {
		cfg.Enabled, cfg.Spec = row.Enabled, decodeSpec(row.SpecJSON)
	}
	if plugin == model.PluginNameLogs {
		cfg, err = uc.hostLogsConfig(ctx, edgeID, cfg)
		return cfg.Enabled, err
	}
	return cfg.Enabled, nil
}

// PluginRow is the UI/HTTP-friendly view of one plugin row.
type PluginRow struct {
	ClusterManaged bool                   `json:"cluster_managed,omitempty"`
	PluginName     string                 `json:"plugin_name"`
	Enabled        bool                   `json:"enabled"`
	Spec           map[string]interface{} `json:"spec,omitempty"`
	Defaults       *AutoAPMDefaults       `json:"defaults,omitempty"`
}

// pluginDefaultEnabled declares the on-by-default policy for fresh
// edges that don't yet have a row in edge_plugin_configs. Every
// subprocess + push path ships in the edge tarball (install-edge.sh
// drops the binaries into /usr/local/lib/ongrid-edge), so they're
// safe to auto-start on first connect. Without this every freshly
// installed edge shows up with empty Monitor panels and silent log /
// trace ingestion until an operator hand-clicks every toggle on
// /edges/{id}.
//
// Data path:
//   - hostmetrics — node_exporter subprocess exposing :9102/metrics
//   - procmetrics — process_exporter subprocess exposing :9256/metrics
//   - metrics — parent metrics pipeline whose sub-plugins push via
//     the tunnel's push_prom_samples RPC into cloud Prom's
//     remote_write. This is the universal path that works for any
//     edge (local or across the internet). It replaces the legacy
//     prometheus.yml host.docker.internal scrape, which only ever
//     worked for an edge co-resident with the manager.
//   - custommetrics / databasemetrics — operator configured metric
//     sub-plugins. They stay disabled until targets/sources are set.
//   - logs / traces — otelcol-contrib subprocesses pushing direct
//     to manager nginx via publicURL.
//
// Stay off:
//   - profiles — continuous profiling is operator-triggered and has measurable
//     host overhead even though the collectors ship in the install bundle.
//
// Explicit operator opt-out is preserved: Set writes a row with
// Enabled=false, which beats this default (the table lookup wins
// over the map fallback below).
var pluginDefaultEnabled = map[string]bool{
	model.PluginNameMetrics:     true,
	model.PluginNameHostMetrics: true,
	model.PluginNameProcMetrics: true,
	model.PluginNameLogs:        true,
	model.PluginNameTraces:      true,
}

// ListForUI returns every plugin config row for an edge, decoding the
// spec JSON for the UI. Plugins the system knows about but that have no
// row yet are filled in as Enabled=false / empty spec so the UI shows a
// stable list of toggles.
func (uc *PluginConfigUC) ListForUI(ctx context.Context, edgeID uint64) ([]PluginRow, error) {
	rows, err := uc.repo.ListByEdge(ctx, edgeID)
	if err != nil {
		return nil, err
	}
	have := map[string]*model.PluginConfig{}
	for _, r := range rows {
		have[r.PluginName] = r
	}
	knownPlugins := []string{
		model.PluginNameMetrics,
		model.PluginNameLogs,
		model.PluginNameTraces,
		model.PluginNameProfiles,
		model.PluginNameAutoAPM,
		model.PluginNameHostMetrics,
		model.PluginNameProcMetrics,
		model.PluginNameCustomMetrics,
		model.PluginNameDatabaseMetrics,
		model.PluginNameMechOps,
	}
	out := make([]PluginRow, 0, len(knownPlugins))
	for _, name := range knownPlugins {
		row := PluginRow{PluginName: name, Enabled: pluginDefaultEnabled[name]}
		if r, ok := have[name]; ok {
			// Explicit DB row always wins — preserves operator opt-out.
			row.Enabled = r.Enabled
			row.Spec = decodeSpec(r.SpecJSON)
		}
		if name == model.PluginNameLogs {
			cfg, managed, err := uc.kubernetesLogsConfig(ctx, edgeID)
			if err != nil {
				return nil, err
			}
			if managed {
				row.ClusterManaged = true
				row.Enabled = cfg.Enabled
				row.Spec = mergeRuntimeOverlay(row.Spec, cfg.Spec)
			} else {
				effective, err := uc.hostLogsConfig(ctx, edgeID, WireConfig{Enabled: row.Enabled, Spec: row.Spec})
				if err != nil {
					return nil, err
				}
				row.Enabled = effective.Enabled
			}
		}
		if name == model.PluginNameAutoAPM {
			row.Enabled = true
			if uc.kubernetesAutoAPM != nil {
				spec, managed, err := uc.kubernetesAutoAPM(ctx, edgeID)
				if err != nil {
					return nil, err
				}
				if managed {
					row.Spec = nil
					if spec == nil {
						row.Enabled = false
					} else {
						row.Spec = spec.Map()
					}
				}
			}
			row.Defaults, err = uc.autoAPMDefaults(ctx, edgeID)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// SetInput is the mutation payload from the UI / API.
type SetInput struct {
	ClusterManaged bool                   `json:"cluster_managed,omitempty"`
	Enabled        bool                   `json:"enabled"`
	Spec           map[string]interface{} `json:"spec,omitempty"`
}

// Set upserts one plugin config and (best-effort) notifies the edge to
// reload. Validates plugin name + spec marshallability.
func (uc *PluginConfigUC) Set(ctx context.Context, edgeID uint64, plugin string, in SetInput) (*PluginRow, error) {
	if edgeID == 0 && uc.hostID == 0 {
		return nil, fmt.Errorf("%w: edge_id required", errs.ErrInvalid)
	}
	if !model.IsKnownPluginName(plugin) {
		return nil, fmt.Errorf("%w: unknown plugin %q", errs.ErrInvalid, plugin)
	}
	var databaseSecretReqs []tunnel.WriteDatabaseMetricsSecretRequest
	var previous *model.PluginConfig
	switch plugin {
	case model.PluginNameLogs:
		cfg, managed, err := uc.kubernetesLogsConfig(ctx, edgeID)
		if err != nil {
			return nil, err
		}
		if in.ClusterManaged && !managed {
			return nil, fmt.Errorf("%w: node log configuration changed, reload the device", errs.ErrConflict)
		}
		if managed {
			if cfg.Spec["enable_journald"] != true || !in.Enabled {
				return nil, fmt.Errorf("%w: Kubernetes log capture is managed by the cluster", errs.ErrInvalid)
			}
			row, err := uc.nodeJournalUpdate(ctx, edgeID, in)
			if err != nil {
				return nil, err
			}
			uc.notify(ctx, edgeID, plugin)
			return &PluginRow{PluginName: plugin, Enabled: cfg.Enabled, ClusterManaged: true, Spec: mergeRuntimeOverlay(decodeSpec(row.SpecJSON), cfg.Spec)}, nil
		}
	case model.PluginNameAutoAPM:
		if uc.kubernetesAutoAPM != nil {
			_, managed, err := uc.kubernetesAutoAPM(ctx, edgeID)
			if err != nil {
				return nil, err
			}
			if managed {
				return nil, fmt.Errorf("%w: configure Kubernetes capture on the cluster", errs.ErrInvalid)
			}
		}
		// Discovery stays on; an empty selection stops capture.
		in.Enabled = true
		if in.Spec == nil {
			previous, err := uc.repo.Get(ctx, edgeID, plugin)
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				return nil, err
			}
			if previous != nil {
				in.Spec = decodeSpec(previous.SpecJSON)
			}
		}
		if spec, err := autoapm.Parse(in.Spec); err != nil {
			return nil, fmt.Errorf("%w: %s", errs.ErrInvalid, err)
		} else if spec.ClusterID != 0 || spec.K8sClusterID != 0 {
			return nil, fmt.Errorf("%w: cluster identities are manager-owned", errs.ErrInvalid)
		} else if spec.Kubernetes != nil {
			return nil, fmt.Errorf("%w: Kubernetes rules require a cluster", errs.ErrInvalid)
		} else if len(spec.Targets) > 0 {
			in.Spec["targets"] = spec.Targets
		}
	case model.PluginNameCustomMetrics:
		if err := validateCustomMetricsSpec(in.Spec); err != nil {
			return nil, err
		}
	case model.PluginNameProfiles:
		if err := validateProfilesSpec(in.Spec); err != nil {
			return nil, err
		}
		if in.Enabled {
			in.Spec = startProfilesSession(in.Spec)
		}
	case model.PluginNameDatabaseMetrics:
		spec, secretReqs, err := uc.prepareDatabaseMetricsSpec(in.Spec)
		if err != nil {
			return nil, err
		}
		in.Spec = spec
		databaseSecretReqs = secretReqs
		previous, err = uc.repo.Get(ctx, edgeID, plugin)
		if errors.Is(err, errs.ErrNotFound) {
			previous = nil
		} else if err != nil {
			return nil, fmt.Errorf("load previous %s config: %w", plugin, err)
		}
		if previous != nil {
			databaseSecretReqs = append(databaseSecretReqs, databaseMetricsSecretDeleteRequests(decodeSpec(previous.SpecJSON), in.Spec)...)
		}
	}
	specJSON := "{}"
	if in.Spec != nil {
		blob, err := json.Marshal(in.Spec)
		if err != nil {
			return nil, fmt.Errorf("%w: marshal spec: %v", errs.ErrInvalid, err)
		}
		// spec_json is MySQL TEXT; reject oversized autoapm specs here instead of
		// letting the insert fail with Error 1406. Checked on the write path only,
		// so configs saved under older limits stay readable.
		if plugin == model.PluginNameAutoAPM {
			if err := autoapm.CheckSpecSize(blob); err != nil {
				return nil, fmt.Errorf("%w: %s", errs.ErrInvalid, err)
			}
		}
		specJSON = string(blob)
	}
	row, err := uc.repo.Upsert(ctx, &model.PluginConfig{
		EdgeID:     edgeID,
		PluginName: plugin,
		Enabled:    in.Enabled,
		SpecJSON:   specJSON,
	})
	if err != nil {
		return nil, err
	}
	if len(databaseSecretReqs) > 0 {
		if err := uc.writeDatabaseMetricsSecrets(ctx, edgeID, databaseSecretReqs); err != nil {
			if rollbackErr := uc.rollbackPluginConfig(ctx, edgeID, plugin, previous); rollbackErr != nil {
				return nil, errors.Join(err, fmt.Errorf("rollback plugin config: %w", rollbackErr))
			}
			return nil, err
		}
	}
	uc.notify(ctx, edgeID, plugin)
	return &PluginRow{PluginName: row.PluginName, Enabled: row.Enabled, Spec: decodeSpec(row.SpecJSON)}, nil
}

func (uc *PluginConfigUC) rollbackPluginConfig(ctx context.Context, edgeID uint64, plugin string, previous *model.PluginConfig) error {
	if previous != nil {
		_, err := uc.repo.Upsert(ctx, previous)
		return err
	}
	return uc.repo.Delete(ctx, edgeID, plugin)
}

// FetchForEdge is the tunnel-RPC view: returns the wire snapshot the
// edge supervisor consumes. Includes every known plugin (disabled
// ones surface so supervisor can stop them if they were running).
// Endpoint is filled in from EndpointResolver — single source of
// truth.
//
// Default-enable policy is owned by pluginDefaultEnabled (see above):
// freshly installed edges auto-start hostmetrics / procmetrics / logs
// / traces on first connect so Monitor panels and log/trace ingestion
// just work. Any explicit DB row (operator opt-out via UI) beats the
// default — table lookup wins.
func (uc *PluginConfigUC) FetchForEdge(ctx context.Context, edgeID uint64, unifiedClusterIdentity bool) (*WireSnapshot, error) {
	rows, err := uc.repo.ListByEdge(ctx, edgeID)
	if err != nil {
		return nil, err
	}
	var clusterID, k8sClusterID uint64
	if uc.kubernetesTelemetryCluster != nil {
		clusterID, k8sClusterID, err = uc.kubernetesTelemetryCluster(ctx, edgeID)
		if err != nil {
			return nil, fmt.Errorf("resolve telemetry cluster identity: %w", err)
		}
	}
	have := map[string]*model.PluginConfig{}
	for _, r := range rows {
		have[r.PluginName] = r
	}

	knownPlugins := []string{
		model.PluginNameMetrics,
		model.PluginNameLogs,
		model.PluginNameTraces,
		model.PluginNameProfiles,
		model.PluginNameAutoAPM,
		model.PluginNameHostMetrics,
		model.PluginNameProcMetrics,
		model.PluginNameCustomMetrics,
		model.PluginNameDatabaseMetrics,
		model.PluginNameMechOps,
	}
	out := &WireSnapshot{EdgeID: edgeID, Configs: make(map[string]WireConfig, len(knownPlugins))}
	enabledNames := make([]string, 0, len(knownPlugins))
	for _, name := range knownPlugins {
		cfg := WireConfig{
			Endpoint: uc.resolver.Endpoint(ctx, name),
			Enabled:  pluginDefaultEnabled[name],
		}
		if name == model.PluginNameAutoAPM {
			cfg.Endpoint = uc.resolver.Endpoint(ctx, model.PluginNameTraces)
		}
		if r, ok := have[name]; ok {
			// Explicit row wins. This preserves opt-out: an operator
			// who turns hostmetrics off via the UI lands a row with
			// Enabled=false and the default does not override it.
			cfg.Enabled = r.Enabled
			cfg.Spec = decodeSpec(r.SpecJSON)
		}
		if name == model.PluginNameAutoAPM {
			cfg.Enabled = true
			clusterManaged := false
			if uc.kubernetesAutoAPM != nil {
				spec, managed, err := uc.kubernetesAutoAPM(ctx, edgeID)
				if err != nil {
					return nil, fmt.Errorf("resolve Kubernetes capture settings: %w", err)
				}
				clusterManaged = managed
				if managed {
					cfg.Spec = nil
					if spec == nil {
						cfg.Enabled = false
					} else {
						cfg.Spec = spec.Map()
					}
				}
			}
			if !clusterManaged {
				defaults, err := uc.autoAPMDefaults(ctx, edgeID)
				if err != nil {
					return nil, err
				}
				if defaults != nil {
					// The device owns the default, including clearing a legacy Edge value.
					cfg.Spec = mergeRuntimeOverlay(cfg.Spec, map[string]interface{}{"environment": defaults.Environment})
				}
			}
		}
		if uc.runtime != nil {
			overlay, overlayErr := uc.runtime.PluginRuntimeOverlay(ctx, edgeID, name)
			if overlayErr != nil {
				return nil, fmt.Errorf("resolve %s runtime overlay: %w", name, overlayErr)
			}
			if len(overlay) > 0 {
				cfg.Spec = mergeRuntimeOverlay(cfg.Spec, overlay)
			}
		}
		if name == model.PluginNameLogs {
			selected, managed, err := uc.kubernetesLogsConfig(ctx, edgeID)
			if err != nil {
				return nil, fmt.Errorf("resolve Kubernetes log scope: %w", err)
			}
			if managed {
				cfg.Enabled = selected.Enabled
				cfg.Spec = mergeRuntimeOverlay(cfg.Spec, selected.Spec)
			} else {
				cfg, err = uc.hostLogsConfig(ctx, edgeID, cfg)
				if err != nil {
					return nil, err
				}
			}
		}
		if name == model.PluginNameAutoAPM {
			// Capture settings are uniform for hosts and Kubernetes, including
			// configurations saved before these controls were removed from the UI.
			cfg.Spec = mergeRuntimeOverlay(cfg.Spec, map[string]interface{}{
				"sample_ratio": float64(1), "tls_insecure_skip_verify": true,
			})
			if targets, ok := cfg.Spec["targets"].([]interface{}); ok {
				for _, target := range targets {
					if fields, ok := target.(map[string]interface{}); ok {
						delete(fields, "log_path")
					}
				}
			}
		}
		if clusterID != 0 {
			switch name {
			case model.PluginNameAutoAPM:
				if unifiedClusterIdentity && cfg.Spec["kubernetes"] != nil {
					cfg.Spec = mergeRuntimeOverlay(cfg.Spec, map[string]interface{}{"cluster_id": clusterID, "k8s_cluster_id": k8sClusterID})
				}
			case model.PluginNameTraces:
				extra, _ := cfg.Spec["extra_attrs"].(map[string]interface{})
				extra = mergeRuntimeOverlay(extra, map[string]interface{}{"cluster_id": fmt.Sprint(k8sClusterID)})
				delete(extra, "k8s_cluster_id")
				if unifiedClusterIdentity {
					extra["cluster_id"], extra["k8s_cluster_id"] = fmt.Sprint(clusterID), fmt.Sprint(k8sClusterID)
				}
				cfg.Spec = mergeRuntimeOverlay(cfg.Spec, map[string]interface{}{"extra_attrs": extra})
			case model.PluginNameLogs:
				cfg.Spec = mergeRuntimeOverlay(cfg.Spec, map[string]interface{}{"cluster_id": fmt.Sprint(clusterID)})
			}
		}
		if cfg.Enabled {
			enabledNames = append(enabledNames, name)
		}
		out.Configs[name] = cfg
	}
	uc.log.Info("FetchForEdge",
		slog.Uint64("edge_id", edgeID),
		slog.Int("rows", len(rows)),
		slog.Int("configs_out", len(out.Configs)),
		slog.Any("enabled", enabledNames))
	return out, nil
}

func mergeRuntimeOverlay(spec, overlay map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(spec)+len(overlay))
	for key, value := range spec {
		out[key] = value
	}
	for key, value := range overlay {
		out[key] = value
	}
	return out
}

// CountByPlugin proxies to the repo (UI Integrations cards).
func (uc *PluginConfigUC) CountByPlugin(ctx context.Context) (map[string]int64, error) {
	return uc.repo.CountByPlugin(ctx)
}

// notify fires the reload signal to the edge without blocking the
// caller. Errors are logged only — the edge's 60s safety net catches
// missed pushes anyway.
func (uc *PluginConfigUC) notify(ctx context.Context, edgeID uint64, plugin string) {
	if uc.notifier == nil || edgeID == 0 {
		uc.log.Debug("notifier not wired; skipping push", slog.Uint64("edge_id", edgeID))
		return
	}
	if err := uc.notifier.NotifyPluginConfigsChanged(ctx, edgeID); err != nil {
		uc.log.Warn("plugin config reload push failed",
			slog.Uint64("edge_id", edgeID),
			slog.String("plugin", plugin),
			slog.Any("err", err))
	}
}

// WireSnapshot is what the edge sees on a get_plugin_configs RPC.
// Endpoint is server-derived; auth_user/auth_pass are filled in by the
// edge from its own access_key/secret_key (already in env), so secrets
// never traverse the wire on this RPC.
type WireSnapshot struct {
	EdgeID  uint64                `json:"edge_id"`
	Configs map[string]WireConfig `json:"configs"`
}

// WireConfig is one plugin's config as the edge sees it.
type WireConfig struct {
	Enabled  bool                   `json:"enabled"`
	Endpoint string                 `json:"endpoint,omitempty"`
	Spec     map[string]interface{} `json:"spec,omitempty"`
}

func decodeSpec(raw string) map[string]interface{} {
	if raw == "" {
		return nil
	}
	out := map[string]interface{}{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
