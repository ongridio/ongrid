package mechops

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// adapterCatalog mirrors the Edge-side Registry (EP-2). Listing it from the
// manager keeps GET /collect/adapters truthful: one adapter may implement
// several protocols.
func adapterCatalog() []mechops.CollectAdapterInfo {
	return []mechops.CollectAdapterInfo{
		{Key: "snmp", Protocols: []string{mechops.ProtocolSNMP}},
		{Key: "icmp", Protocols: []string{mechops.ProtocolICMP}},
		{Key: "http_probe", Protocols: []string{mechops.ProtocolHTTPProbe}},
		{Key: "agent_prom", Protocols: []string{mechops.ProtocolAgentProm}},
		{Key: "modbus_tcp", Protocols: []string{mechops.ProtocolModbusTCP}},
		{Key: "onvif", Protocols: []string{mechops.ProtocolONVIF}},
		{Key: "gb28181", Protocols: []string{mechops.ProtocolGB28181}},
		{Key: "serial_drycontact", Protocols: []string{mechops.ProtocolSerialDryContact}},
	}
}

// ListAdapters returns the adapter registry.
func (s *Service) ListAdapters(_ context.Context) []mechops.CollectAdapterInfo {
	return adapterCatalog()
}

// ListCollectProfiles returns the profile page.
func (s *Service) ListCollectProfiles(ctx context.Context, p Page, resourceType, protocol string) ([]*mechops.CollectProfile, int64, error) {
	p.Normalize()
	if protocol != "" && !mechops.IsValidProtocol(protocol) {
		return nil, 0, invalid("invalid protocol")
	}
	return s.dep.Collect.ListProfiles(ctx, p, resourceType, protocol)
}

// SaveCollectProfile validates and persists a profile template. Short-cycle
// templates must use timeout_ms <= 3000 and retry_max <= 1 (D-1/FR-201).
func (s *Service) SaveCollectProfile(ctx context.Context, in *mechops.CollectProfile) (*mechops.CollectProfile, error) {
	if in.ProfileCode == "" || in.ResourceType == "" || in.Protocol == "" {
		return nil, invalid("profile_code, resource_type and protocol are required")
	}
	if !mechops.IsValidProtocol(in.Protocol) {
		return nil, invalid("protocol must be one of the 8 benchmark protocols")
	}
	if !mechops.ProtocolAllowed(in.ResourceType, in.Protocol) {
		return nil, invalid("protocol %q is not allowed for type %q", in.Protocol, in.ResourceType)
	}
	if in.IntervalSeconds <= 0 {
		in.IntervalSeconds = s.cfg.DefaultIntervalSeconds
	}
	if in.IntervalSeconds < s.cfg.MinIntervalSeconds {
		return nil, invalid("interval_seconds must be >= %d", s.cfg.MinIntervalSeconds)
	}
	if in.TimeoutMS <= 0 {
		in.TimeoutMS = 3000
	}
	if in.RetryMax < 0 {
		return nil, invalid("retry_max must be >= 0")
	}
	if in.IntervalSeconds < 60 && (in.TimeoutMS > 3000 || in.RetryMax > 1) {
		return nil, invalid("interval_seconds < 60 requires timeout_ms <= 3000 and retry_max <= 1")
	}
	in.Enabled = true // D-8: bool zero value == "omitted"; create enables.
	if in.AdapterKey == "" {
		in.AdapterKey = in.Protocol
	}
	in.SpecJSON = jsonOrEmpty(in.SpecJSON)
	in.Enabled = true
	if in.Version <= 0 {
		in.Version = 1
	}
	in.ID = 0
	if err := s.dep.Collect.CreateProfile(ctx, in); err != nil {
		return nil, err
	}
	return in, nil
}

// GetCollectProfile returns one collection profile (D-24 before-state read).
func (s *Service) GetCollectProfile(ctx context.Context, id uint64) (*mechops.CollectProfile, error) {
	return s.dep.Collect.GetProfile(ctx, id)
}

// UpdateCollectProfile patches a template and bumps its version so edges can
// detect the change by generation.
func (s *Service) UpdateCollectProfile(ctx context.Context, id uint64, patch *mechops.CollectProfile) (*mechops.CollectProfile, error) {
	cur, err := s.dep.Collect.GetProfile(ctx, id)
	if err != nil {
		return nil, err
	}
	if patch.IntervalSeconds > 0 {
		cur.IntervalSeconds = patch.IntervalSeconds
	}
	if patch.TimeoutMS > 0 {
		cur.TimeoutMS = patch.TimeoutMS
	}
	if patch.RetryMax > 0 {
		cur.RetryMax = patch.RetryMax
	}
	if patch.SpecJSON != "" {
		cur.SpecJSON = patch.SpecJSON
	}
	if patch.CredentialRef != "" {
		cur.CredentialRef = patch.CredentialRef
	}
	if patch.Name != "" {
		cur.Name = patch.Name
	}
	if cur.IntervalSeconds < s.cfg.MinIntervalSeconds {
		return nil, invalid("interval_seconds must be >= %d", s.cfg.MinIntervalSeconds)
	}
	if cur.IntervalSeconds < 60 && (cur.TimeoutMS > 3000 || cur.RetryMax > 1) {
		return nil, invalid("interval_seconds < 60 requires timeout_ms <= 3000 and retry_max <= 1")
	}
	cur.Version++
	if patch.Version > 0 {
		cur.Version = patch.Version
	}
	if err := s.dep.Collect.UpdateProfile(ctx, cur); err != nil {
		return nil, err
	}
	return cur, nil
}

// DeleteCollectProfile removes an unused template.
func (s *Service) DeleteCollectProfile(ctx context.Context, id uint64) error {
	if _, err := s.dep.Collect.GetProfile(ctx, id); err != nil {
		return err
	}
	return s.dep.Collect.DeleteProfile(ctx, id)
}

// ListCollectTargets returns the target page.
//
// T-51：加了 sc 形参。采集目标行带着 resource_id（哪台设备在用哪个模板），
// F 在 T-51 拿到 collect:list 之后必须与设备列表同一可见集 —— 否则现场能
// 从 `?resource_id=` 之外的一列读到全中心在采哪些设备。
func (s *Service) ListCollectTargets(ctx context.Context, sc Scope, p Page, edgeID *uint64, state string, profileID *uint64) ([]*mechops.CollectTarget, int64, error) {
	p.Normalize()
	return s.dep.Collect.ListTargets(ctx, p, edgeID, state, profileID, fieldUserIDForRows(sc))
}

// CreateCollectTarget binds a resource to a profile on one edge. A resource
// may only be bound to one profile (SRS 3.2 边界情况) and one edge may not
// exceed ONGRID_MECHOPS_MAX_COLLECT_TARGETS_PER_EDGE.
func (s *Service) CreateCollectTarget(ctx context.Context, sc Scope, in *mechops.CollectTarget) (*mechops.CollectTarget, error) {
	if in.ProfileID == 0 || in.EdgeID == 0 || in.ResourceID == nil {
		return nil, invalid("profile_id, edge_id and resource_id are required")
	}
	profile, err := s.dep.Collect.GetProfile(ctx, in.ProfileID)
	if err != nil {
		return nil, err
	}
	res, err := s.dep.Resources.GetResource(ctx, *in.ResourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	// FR-109 R-109-4：未审批赋码的草稿资源不得启用采集。
	//
	// 采集是"这台设备开始产生样本"的入口，而样本会进状态机、进告警、进可用率
	// 分母 —— 一个还没拿到省标主码、连标签都印不了的草稿设备不该有这些数字。
	// 建目标时挡（而不是只在下发时跳）是关键：目标一旦建出来，收数就只差一次
	// dispatch，而 dispatch 是定时任务，人不会盯着它。
	if !IsCodeApproved(res) {
		return nil, NewCodeNotApprovedError(res.ID, codeRequestIDOf(res), "collect.target.create")
	}
	if profile.ResourceType != res.ResourceType {
		return nil, invalid("profile type %q does not match resource type %q", profile.ResourceType, res.ResourceType)
	}
	if profile.IntervalSeconds < 60 && (profile.TimeoutMS > 3000 || profile.RetryMax > 1) {
		return nil, invalid("profile violates the short-cycle constraint")
	}
	// FR-101: 无契约不得启用非 icmp 采集. A non-icmp channel must be backed by an
	// active data contract, otherwise the point table / state mapping the Edge
	// would apply are guesses. icmp is exempt by design: reachability probing
	// needs no per-model definition.
	if profile.Protocol != mechops.ProtocolICMP {
		if _, err := s.RequireActiveContract(ctx, res); err != nil {
			return nil, err
		}
	}
	existing, err := s.dep.Collect.TargetsByEdge(ctx, in.EdgeID)
	if err != nil {
		return nil, err
	}
	for _, t := range existing {
		if t.ResourceID != nil && *t.ResourceID == res.ID {
			return nil, conflict("resource %d is already bound to profile %d", res.ID, t.ProfileID)
		}
	}
	if len(existing) >= s.cfg.MaxTargetsPerEdge {
		return nil, invalid("edge %d already holds %d targets (max %d)", in.EdgeID, len(existing), s.cfg.MaxTargetsPerEdge)
	}
	if in.TargetKey == "" {
		in.TargetKey = fmt.Sprintf("mechops-%d-%d", in.EdgeID, res.ID)
	}
	if in.Endpoint == "" {
		in.Endpoint = res.IP
	}
	in.SpecOverrideJSON = jsonOrEmpty(in.SpecOverrideJSON)
	in.State = "stopped"
	in.Enabled = true
	in.ID = 0
	if err := s.dep.Collect.CreateTarget(ctx, in); err != nil {
		return nil, err
	}
	res.CollectTargetID = &in.ID
	res.EdgeID = &in.EdgeID
	if err := s.dep.Resources.UpdateResource(ctx, res); err != nil {
		s.log.Warn("mechops: target created but resource backfill failed", "resource", res.ID, "err", err)
	}
	return in, nil
}

// DeleteCollectTarget unbinds one target and reconciles the resource pointer
// with the remaining live targets (P2-4). Previously the delete always cleared
// collect_target_id but left edge_id behind (and ignored other targets of the
// same resource on another edge), so the ledger and the target table disagreed.
func (s *Service) DeleteCollectTarget(ctx context.Context, sc Scope, id uint64) error {
	t, err := s.dep.Collect.GetTarget(ctx, id)
	if err != nil {
		return err
	}
	if t.ResourceID != nil {
		if res, err := s.dep.Resources.GetResource(ctx, *t.ResourceID); err == nil {
			if err := requireDomain(sc, res.Dom); err != nil {
				return err
			}
		}
	}
	if err := s.dep.Collect.DeleteTarget(ctx, id); err != nil {
		return err
	}
	if t.ResourceID != nil {
		if err := s.reconcileResourceTargetPointer(ctx, *t.ResourceID); err != nil {
			s.log.Warn("mechops: target deleted but resource pointer reconcile failed",
				"resource", *t.ResourceID, "err", err)
		}
	}
	return nil
}

// SetCollectTargetEnabled toggles a target without deleting the row (P2-4 /
// FR-202「停用后保留历史」). A disabled target keeps its generation and
// collection history, is skipped by Dispatch/ApplyEdgeTiers, and no longer
// backs the resource's collect_target_id / edge_id pointer.
func (s *Service) SetCollectTargetEnabled(ctx context.Context, sc Scope, id uint64, enabled bool) (*mechops.CollectTarget, error) {
	t, err := s.dep.Collect.GetTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.ResourceID != nil {
		if res, err := s.dep.Resources.GetResource(ctx, *t.ResourceID); err == nil {
			if err := requireDomain(sc, res.Dom); err != nil {
				return nil, err
			}
			// FR-109 R-109-4：**启用**一个指向 pending 草稿的目标同样要拒。
			// 停用（enabled=false）不拒 —— 那是"把它关掉"，方向相反（而且挡住
			// 停用会让运维连"先别采"都做不到）。
			if enabled && !IsCodeApproved(res) {
				return nil, NewCodeNotApprovedError(res.ID, codeRequestIDOf(res), "collect.target.enable")
			}
		}
	}
	if err := s.dep.Collect.UpdateTargetEnabled(ctx, id, enabled); err != nil {
		return nil, err
	}
	if t.ResourceID != nil {
		if err := s.reconcileResourceTargetPointer(ctx, *t.ResourceID); err != nil {
			s.log.Warn("mechops: target enable toggled but resource pointer reconcile failed",
				"resource", *t.ResourceID, "err", err)
		}
	}
	return s.dep.Collect.GetTarget(ctx, id)
}

// reconcileResourceTargetPointer keeps mechops_resources.edge_id /
// collect_target_id consistent with the remaining enabled targets. No live
// target -> both pointers are cleared; several -> the lowest-id target wins
// (deterministic across calls and dialects).
func (s *Service) reconcileResourceTargetPointer(ctx context.Context, resourceID uint64) error {
	if resourceID == 0 || s.dep.Resources == nil || s.dep.Collect == nil {
		return nil
	}
	res, err := s.dep.Resources.GetResource(ctx, resourceID)
	if err != nil || res == nil {
		return nil // resource gone: nothing to reconcile
	}
	targets, err := s.dep.Collect.TargetsByResource(ctx, resourceID)
	if err != nil {
		return err
	}
	var chosen *mechops.CollectTarget
	for _, t := range targets {
		if t == nil || !t.Enabled {
			continue
		}
		if chosen == nil || t.ID < chosen.ID {
			chosen = t
		}
	}
	if chosen != nil {
		id := chosen.ID
		edge := chosen.EdgeID
		res.CollectTargetID = &id
		res.EdgeID = &edge
	} else {
		res.CollectTargetID = nil
		res.EdgeID = nil
	}
	return s.dep.Resources.UpdateResource(ctx, res)
}

// DispatchResult reports one generation push.
type DispatchResult struct {
	Dispatched int   `json:"dispatched"`
	Generation int64 `json:"generation"`
	// Applied is how many credential slots were staged on the Edge in this
	// dispatch; FailedTargets lists the resource codes whose credential could
	// not be resolved (the spec itself still went out — a missing secret must
	// not block collection config).
	Applied       int      `json:"applied"`
	FailedTargets []string `json:"failed_targets"`
	// Skipped lists the resource codes left out of this dispatch because their
	// code_state is still pending (FR-109 R-109-4：未审批赋码的草稿不得采集).
	//
	// omitempty 是有意的：没有跳过时这个键**不出现**，响应字节与改动前一致。
	Skipped []string `json:"skipped,omitempty"`
}

// credentialBatch is the per-call ceiling for credential staging. The tunnel
// RPC is called ONCE (frozen: one method, one call) with all slots of the
// dispatch; the batch size bounds the work done per loop iteration while
// assembling them.
const credentialBatch = 50

// Dispatch compiles the full target set of one edge into PluginConfig.Spec
// and pushes it through the EdgeConfigPort. Credentials travel separately via
// write_mechops_secrets (stage-then-swap).
func (s *Service) Dispatch(ctx context.Context, edgeID uint64, generation int64) (*DispatchResult, error) {
	if edgeID == 0 {
		return nil, invalid("edge_id is required")
	}
	// S-9: only a host-bound edge owns a collector runtime. Dispatching to a
	// gateway edge would look successful and then never collect, so refuse it
	// up front with 409 mechops.conflict (routes.go maps ErrConflict).
	if s.dep.Edges != nil {
		bound, err := s.dep.Edges.IsHostBound(ctx, edgeID)
		if err != nil {
			return nil, err
		}
		if !bound {
			return nil, conflict("edge %d is not host-bound; a collection spec can only run on a host agent", edgeID)
		}
	}
	allTargets, err := s.dep.Collect.TargetsByEdge(ctx, edgeID)
	if err != nil {
		return nil, err
	}
	// P2-4: a disabled target stays in the table (history/generation kept) but
	// is not pushed to the Edge. Dispatch only ships enabled targets.
	targets := make([]*mechops.CollectTarget, 0, len(allTargets))
	for _, t := range allTargets {
		if t != nil && t.Enabled {
			targets = append(targets, t)
		}
	}
	// skippedCodes 是本次因"未审批赋码"被跳过的资源码（FR-109 R-109-4）。
	var skippedCodes []string
	if len(targets) == 0 {
		return nil, invalid("edge %d has no collection targets", edgeID)
	}
	// FR-109 R-109-4：**已建成**的目标也可能指向一张后来才变 pending 的资源
	// （历史数据 / 手工改库），所以下发前再筛一次。
	//
	// 这里的选择是**跳过并记 skipped**，而不是拒绝整次下发：一条草稿不该让
	// 同一台 Edge 上另外 200 个目标的配置推不下去（采集配置是整包覆盖的，
	// 整次失败等于全体停采）。跳过的资源码回带在 DispatchResult.Skipped，
	// 定时任务把它记进日志（"有东西没下发"必须是可查的，不能静默消失）。
	if s.dep.Resources != nil {
		kept := make([]*mechops.CollectTarget, 0, len(targets))
		skipped := make([]string, 0)
		for _, t := range targets {
			if t == nil {
				continue
			}
			if t.ResourceID != nil {
				if res, err := s.dep.Resources.GetResource(ctx, *t.ResourceID); err == nil && !IsCodeApproved(res) {
					code := res.ResourceCode
					if code == "" {
						code = fmt.Sprintf("resource:%d", res.ID)
					}
					skipped = append(skipped, code)
					continue
				}
			}
			kept = append(kept, t)
		}
		if len(skipped) > 0 {
			s.log.Warn("mechops: dispatch skipped targets whose resource code is not approved",
				"edge_id", edgeID, "skipped", len(skipped), "codes", skipped)
			if len(kept) == 0 {
				return nil, invalid("edge %d has no collectable targets: %d target(s) point at resources pending code approval",
					edgeID, len(skipped))
			}
			targets = kept
			skippedCodes = skipped
		}
	}
	if len(targets) > s.cfg.MaxTargetsPerEdge {
		return nil, invalid("edge %d exceeds the %d target ceiling", edgeID, s.cfg.MaxTargetsPerEdge)
	}
	if generation <= 0 {
		for _, t := range targets {
			if t.Generation > generation {
				generation = t.Generation
			}
		}
		generation++
	}
	spec := s.buildEdgeSpec(ctx, edgeID, generation, targets)
	if err := s.dep.EdgeConfig.Dispatch(ctx, edgeID, generation, spec); err != nil {
		return nil, err
	}
	applied, failed := s.stageCredentials(ctx, edgeID, generation, targets)
	if err := s.dep.Collect.MarkDispatched(ctx, edgeID, generation); err != nil {
		return nil, err
	}
	return &DispatchResult{
		Dispatched: len(targets), Generation: generation,
		Applied: applied, FailedTargets: failed, Skipped: skippedCodes,
	}, nil
}

// stageCredentials assembles the credential slots of one edge and hands them to
// the Edge in a single write_mechops_secrets call (D-4).
//
// Only the sealed payload leaves the manager: the map value is what
// CredentialPort.Seal returned, and nothing here logs it. A resource without a
// credential_ref simply contributes no slot; a ref that fails to resolve is
// reported back in failed_targets (and counted) without failing the dispatch.
func (s *Service) stageCredentials(ctx context.Context, edgeID uint64, generation int64, targets []*mechops.CollectTarget) (int, []string) {
	failed := []string{}
	if s.dep.Credential == nil || len(targets) == 0 {
		return 0, failed
	}
	secrets := make(map[string]string, len(targets))
	withCredential := 0
	for start := 0; start < len(targets); start += credentialBatch {
		end := start + credentialBatch
		if end > len(targets) {
			end = len(targets)
		}
		for _, t := range targets[start:end] {
			if t == nil || t.ResourceID == nil {
				continue
			}
			res, err := s.dep.Resources.GetResource(ctx, *t.ResourceID)
			if err != nil || res == nil || res.CredentialRef == "" {
				continue
			}
			withCredential++
			payload, err := s.dep.Credential.Seal(ctx, res.CredentialRef)
			if err != nil {
				failed = append(failed, res.ResourceCode)
				if s.dep.MetricWriter != nil {
					s.dep.MetricWriter.IncCredentialFailed()
				}
				s.log.Warn("mechops: credential resolve failed",
					"resource", res.ResourceCode, "ref", res.CredentialRef, "err", err)
				continue
			}
			// Key = "<resource_code>/<slot>"; the adapter splits it back into the
			// WriteMechopsSecretRequest pair.
			secrets[res.ResourceCode+"/"+credentialSlotOf(res)] = payload
		}
	}
	if withCredential == 0 {
		return 0, failed
	}
	if s.dep.MetricWriter != nil {
		s.dep.MetricWriter.IncCredentialTargets(withCredential)
		s.dep.MetricWriter.IncCredentialWriteCall("configure")
	}
	if err := s.dep.EdgeConfig.StageCredentials(ctx, edgeID, generation, secrets); err != nil {
		if s.dep.MetricWriter != nil {
			s.dep.MetricWriter.IncCredentialFailed()
		}
		s.log.Warn("mechops: credential staging failed", "edge", edgeID, "err", err)
		return 0, failed
	}
	if s.dep.MetricWriter != nil {
		s.dep.MetricWriter.IncCredentialApplied(len(secrets))
	}
	return len(secrets), failed
}

// credentialSlotOf derives the credential slot from the resource type, so the
// Edge writes one file per (resource, slot) instead of an ambiguous blob.
func credentialSlotOf(res *mechops.Resource) string {
	switch {
	case res == nil:
		return "default"
	case res.Protocol == mechops.ProtocolSNMP:
		return "snmp_community"
	case res.Protocol == mechops.ProtocolModbusTCP:
		return "modbus_account"
	case res.Protocol == mechops.ProtocolONVIF:
		return "onvif_account"
	case res.Protocol == "":
		return "default"
	default:
		return res.Protocol
	}
}

// buildEdgeSpec renders the JSON handed to PluginConfig.Spec. It contains no
// secrets: credentials are referenced by slot name only.
func (s *Service) buildEdgeSpec(ctx context.Context, edgeID uint64, generation int64, targets []*mechops.CollectTarget) string {
	type targetSpec struct {
		ID              string         `json:"id"`
		ResourceID      uint64         `json:"resource_id"`
		ResourceType    string         `json:"resource_type"`
		SiteCode        string         `json:"site_code"`
		SectionCode     string         `json:"section_code"`
		ProfileID       uint64         `json:"profile_id"`
		Protocol        string         `json:"protocol"`
		AdapterKey      string         `json:"adapter_key"`
		Endpoint        string         `json:"endpoint"`
		IntervalSeconds int            `json:"interval_seconds"`
		TimeoutMS       int            `json:"timeout_ms"`
		RetryMax        int            `json:"retry_max"`
		Spec            map[string]any `json:"spec"`
		CredentialRef   string         `json:"credential_ref,omitempty"`
		// SuppressOverdue 把「这个 target 在深采」这件事传给 Edge（T-16）。
		//
		// 为什么传这个而不传 tier：tier 是 manager 的运营分类，Edge 不该理解；
		// 但「别拿 2×interval 判采集过期」是采集语义，Edge 必须理解。两者刻意
		// 分开，见 adapter.go 里 Target.SuppressOverdue 的注释。
		SuppressOverdue bool `json:"suppress_overdue,omitempty"`
	}
	out := make([]targetSpec, 0, len(targets))
	for _, t := range targets {
		profile, err := s.dep.Collect.GetProfile(ctx, t.ProfileID)
		if err != nil {
			continue
		}
		override := parseJSONObject(t.SpecOverrideJSON)
		merged := parseJSONObject(profile.SpecJSON)
		for k, v := range override {
			// tier / interval_seconds 是 manager 侧的档位概念（T-15），不进
			// Edge 的适配器参数对象 —— 它们只影响下面的 IntervalSeconds。
			if k == TierOverrideKey || k == TierIntervalOverrideKey {
				continue
			}
			merged[k] = v
		}
		// 三档配置生效点：target 上带的档位周期覆盖 profile 的默认周期。
		// 队列里没有档位（老目标 / 从未分档）时保持 profile 的行为不变。
		interval := profile.IntervalSeconds
		if n := jsonPositiveInt(override[TierIntervalOverrideKey]); n > 0 {
			interval = n
		}
		// T-16：深采档随 spec 下发一条「抑制采集过期判定」的指令。
		// tier 本身仍然不透传（见上面 merge 循环里的注释）。
		tierNow, _ := override[TierOverrideKey].(string)
		item := targetSpec{
			ID: t.TargetKey, ProfileID: t.ProfileID, Protocol: profile.Protocol,
			AdapterKey: profile.AdapterKey, Endpoint: t.Endpoint,
			IntervalSeconds: interval, TimeoutMS: profile.TimeoutMS,
			RetryMax: profile.RetryMax, Spec: merged, CredentialRef: profile.CredentialRef,
			SuppressOverdue: tierNow == TierT2,
		}
		if t.ResourceID != nil {
			item.ResourceID = *t.ResourceID
			if res, err := s.dep.Resources.GetResource(ctx, *t.ResourceID); err == nil {
				item.ResourceType = res.ResourceType
				item.SiteCode = res.SiteCode
				item.SectionCode = res.SectionCode
				if item.Endpoint == "" {
					item.Endpoint = res.IP
				}
				if item.CredentialRef == "" {
					item.CredentialRef = res.CredentialRef
				}
			}
		}
		out = append(out, item)
	}
	return marshalJSON(map[string]any{
		"generation": generation,
		"edge_id":    edgeID,
		"targets":    out,
	})
}

// IngestTargetHealth applies one edge's piggybacked plugin target health
// (D-21). The manager keeps target state in memory only, so a restart forgets
// it; feeding the next heartbeat back through here restores last_collect_at /
// state without waiting for a fresh collection round.
func (s *Service) IngestTargetHealth(ctx context.Context, edgeID uint64, health []TargetHealth) error {
	if edgeID == 0 || len(health) == 0 || s.dep.Collect == nil {
		return nil
	}
	// T-17：原始错误串保留在 LastError，同时归一成四值落 last_failure_reason。
	// 在 biz 层归一而不是 store 层：分类规则属于业务语义，换一套词表不该
	// 牵动存储实现；Edge 也只负责上报它看到的错误文本。
	for i := range health {
		health[i].FailureReason = FailureReasonForHealth(health[i].State, health[i].LastError)
		if s.collectHealth != nil {
			s.collectHealth.observe(edgeID, health[i])
		}
	}
	return s.dep.Collect.ApplyTargetHealth(ctx, edgeID, health)
}

// CollectHealthItem is one row of GET /collect/health.
type CollectHealthItem struct {
	TargetID          uint64     `json:"target_id"`
	TargetKey         string     `json:"target_key"`
	EdgeID            uint64     `json:"edge_id"`
	State             string     `json:"state"`
	LastError         string     `json:"last_error"`
	LastCollectAt     *time.Time `json:"last_collect_at,omitempty"`
	CollectLagSeconds int        `json:"collect_lag_seconds"`
	// BufferDepth / BufferOverflow come from the Edge plugin heartbeat (S-14):
	// depth > 0 means the edge is holding samples because the tunnel is down,
	// overflow means it already had to evict the oldest ones.
	BufferDepth    int  `json:"buffer_depth"`
	BufferOverflow bool `json:"buffer_overflow"`
	// GapSince / GapUntil would delimit a data gap. The tunnel does not carry
	// gap boundaries today, so they stay nil rather than being guessed (see
	// the report note); BufferDepth/Overflow already tell the operator that a
	// gap exists.
	GapSince *time.Time `json:"gap_since,omitempty"`
	GapUntil *time.Time `json:"gap_until,omitempty"`
	// Accepted0Streak is how many consecutive collection rounds produced zero
	// accepted samples (S-9). "Accepted" is the manager's own admission of the
	// round — a failed round never lands samples, so the streak is exactly the
	// resource's consecutive_failures; exposing it on /collect/health makes an
	// edge that is up but yields nothing (wrong credentials, empty register
	// map) visible instead of only "running".
	Accepted0Streak int `json:"accepted_0_streak"`
	// LastFailureReason is the normalized four-value code of LastError
	// (offline / collect_failed / timeout / auth_failed).
	LastFailureReason string `json:"last_failure_reason"`
	// P2-2 / FR-204: success rate and timeout ratio over the rolling health
	// window (CollectHealthWindow). The denominator is the target-health
	// observations reported by the Edge heartbeat in that window; a heartbeat
	// with state=running & no error counts as success, a failed round with
	// FailureReason=timeout counts as timeout. `observed_rounds` is the
	// denominator, and both rates are null when it is 0 (no data is not 0%).
	// The window is process-local and resets on restart, like /collect/quality.
	HealthWindowSeconds int      `json:"health_window_seconds"`
	ObservedRounds      int      `json:"observed_rounds"`
	SuccessRatePct      *float64 `json:"success_rate_pct"`
	TimeoutRatePct      *float64 `json:"timeout_rate_pct"`
}

// CollectHealth returns per-edge target health plus the collection lag.
func (s *Service) CollectHealth(ctx context.Context, edgeID *uint64) ([]*CollectHealthItem, int64, error) {
	var targets []*mechops.CollectTarget
	var err error
	if edgeID != nil {
		targets, err = s.dep.Collect.TargetsByEdge(ctx, *edgeID)
	} else {
		targets, _, err = s.dep.Collect.ListTargets(ctx, Page{Page: 1, PageSize: 200}, nil, "", nil, "")
	}
	if err != nil {
		return nil, 0, err
	}
	now := time.Now()
	out := make([]*CollectHealthItem, 0, len(targets))
	for _, t := range targets {
		item := &CollectHealthItem{
			TargetID: t.ID, TargetKey: t.TargetKey, EdgeID: t.EdgeID, State: t.State,
			LastError: t.LastError, LastCollectAt: t.LastCollectAt,
			LastFailureReason:   t.LastFailureReason,
			HealthWindowSeconds: int(CollectHealthWindow / time.Second),
		}
		if s.collectHealth != nil {
			total, success, timeout := s.collectHealth.rates(t.EdgeID, t.TargetKey, now)
			item.ObservedRounds = total
			if total > 0 {
				successPct := round2(float64(success) * 100 / float64(total))
				timeoutPct := round2(float64(timeout) * 100 / float64(total))
				item.SuccessRatePct = &successPct
				item.TimeoutRatePct = &timeoutPct
			}
		}
		if t.LastCollectAt != nil {
			lag := int(now.Sub(*t.LastCollectAt).Seconds())
			if lag > 0 {
				item.CollectLagSeconds = lag
			}
		}
		// S-14: buffer state is per edge, so read it once per item (the port is
		// in-memory on the manager side).
		if s.dep.EdgeHealth != nil {
			depth, overflow, ok, err := s.dep.EdgeHealth.BufferHealth(ctx, t.EdgeID)
			if err == nil && ok {
				item.BufferDepth = depth
				item.BufferOverflow = overflow
			}
		}
		// S-9: the streak lives on the resource's status row; one extra read per
		// target (bounded by the 200-row page) keeps the target table schema
		// frozen.
		if t.ResourceID != nil && s.dep.Status != nil {
			if cur, err := s.dep.Status.GetCurrent(ctx, *t.ResourceID); err == nil && cur != nil {
				item.Accepted0Streak = cur.ConsecutiveFailures
			}
		}
		out = append(out, item)
	}
	return out, int64(len(out)), nil
}

// TestTarget performs a synchronous reachability probe from the manager
// side. It intentionally probes only the endpoint (not the device protocol):
// a positive result means "the network path exists", which is what an
// operator needs before dispatching to an edge.
func (s *Service) TestTarget(ctx context.Context, id uint64) (map[string]any, error) {
	t, err := s.dep.Collect.GetTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	endpoint := t.Endpoint
	if endpoint == "" && t.ResourceID != nil {
		if res, err := s.dep.Resources.GetResource(ctx, *t.ResourceID); err == nil {
			endpoint = res.IP
		}
	}
	if endpoint == "" {
		return map[string]any{"reachable": false, "latency_ms": 0, "error": "endpoint is empty"}, nil
	}
	profile, _ := s.dep.Collect.GetProfile(ctx, t.ProfileID)
	start := time.Now()
	err = probeEndpoint(ctx, profile, endpoint, 3*time.Second)
	latency := time.Since(start).Milliseconds()
	out := map[string]any{"reachable": err == nil, "latency_ms": latency}
	if err != nil {
		out["error"] = err.Error()
	}
	return out, nil
}

// protocolDefaultPort 是"探测语义"下每个基准协议的默认端口。
//
// 为什么必须按协议取端口，而不是一律 :161：SNMP 之外的协议在 161 上没有服务
// （摄像机 80、Modbus 502、agent exporter 9100）。一律 dial 161 会让
// `POST /collect/targets/{id}/test` 对真实设备**系统性假阴性** —— QA 在 47 上
// 实测 4 个目标全部 reachable=false，而同一台机器 ping/80/443/554/8080 全通
// （验收缺陷 P1-2/P1-3）。可达性探测的目的是"网络路径存在"，不是"这个端口
// 就是设备的采集端口"。
//
// 各协议的取值依据：
//
//	snmp            161   （RFC 3411，v2c/v3 统一的 agent 端口）
//	modbus_tcp      502   （Modbus/TCP 规范）
//	onvif           80    （WS-Discovery/device service 的 HTTP 端口；https 443
//	                       由 spec_json.port 覆盖）
//	agent_prom      9100  （node_exporter 默认端口，全行业约定）
//	gb28181         5060  （SIP 信令端口，GB/T 28181 的会话建立口）
//	http_probe      80    （走 HTTP 探测分支，此值只用于"endpoint 没写 scheme"时）
var protocolDefaultPort = map[string]int{
	mechops.ProtocolSNMP:      161,
	mechops.ProtocolModbusTCP: 502,
	mechops.ProtocolONVIF:     80,
	mechops.ProtocolAgentProm: 9100,
	mechops.ProtocolGB28181:   5060,
	mechops.ProtocolHTTPProbe: 80,
}

// icmpFallbackPorts 是 icmp 目标的兜底探测端口。
//
// icmp 协议本身没有端口，而 manager 侧没有 raw socket / CAP_NET_RAW 时开不了
// ICMP echo（跨平台还要区分 Windows 的 ICMP DLL）。既然本函数的语义是"网络
// 路径是否存在"，就用一组"几乎所有在线设备都会开一个"的 TCP 端口代替：只要
// 有一个握手成功，网络路径就成立。
//
// 为什么不是单个 :161 或单个 :80：单个端口关闭会被读成"设备不在"，而这正是
// 本次要消灭的假阴性。四个端口串行探测，每个独立超时（见 icmpPortProbeTimeout），
// 最坏 4×800ms，远小于 3s 的总预算。
var icmpFallbackPorts = []int{80, 443, 161, 22}

// icmpPortProbeTimeout 是 icmp 兜底探测里**单个端口**的预算。
const icmpPortProbeTimeout = 800 * time.Millisecond

// probeEndpoint 回答的是「从 manager 到这个 endpoint 的网络路径通不通」。
//
// 三条语义边界，改之前先读：
//
//  1. **不跟随重定向**：`CheckRedirect → http.ErrUseLastResponse` 把 3xx 当成
//     最终响应。跟随 301 会撞到目标的自签 HTTPS 证书上（QA 实测
//     `x509: cannot validate certificate … no IP SANs`），于是"HTTP 活着、
//     只是把流量导到 https"被压成 reachable=false —— 这是本轮最典型的假阴性。
//  2. **不校验证书**：探测只断网络可达，不做信任判定。证书链属于设备配置，
//     与本函数的问句无关（`TLSClientConfig.InsecureSkipVerify`）。
//  3. **按协议选端口**（protocolDefaultPort），spec_json 的 `port` 优先。
//     无法合理探测的协议（serial_drycontact 根本没有 TCP 端点）给明确 error，
//     绝不瞎 dial 一个端口。
func probeEndpoint(ctx context.Context, profile *mechops.CollectProfile, endpoint string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	spec := map[string]any{}
	protocol := ""
	if profile != nil {
		protocol = profile.Protocol
		spec = parseJSONObject(profile.SpecJSON)
	}
	if protocol == mechops.ProtocolHTTPProbe {
		return probeHTTP(ctx, spec, endpoint, timeout)
	}
	return probeTCP(ctx, protocol, spec, endpoint, timeout)
}

// probeHTTP 在 HTTP/HTTPS 端点上确认可达：任何 <500 的响应（含 3xx/4xx）都算
// "路径存在"。5xx 保留为失败：那说明对端虽然有响应，但它自己不自洽（QA 的
// 口径是"5xx 不算可达"），与改动前一致。
func probeHTTP(ctx context.Context, spec map[string]any, endpoint string, timeout time.Duration) error {
	url := endpoint
	if !strings.HasPrefix(url, "http") {
		url = "http://" + url
	}
	path := "/health"
	if p, ok := spec["path"].(string); ok && p != "" {
		path = p
	}
	if !strings.HasSuffix(url, path) {
		url = strings.TrimSuffix(url, "/") + path
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			//nolint:gosec // G402: 探测只断网络可达，不校验证书链（见 probeEndpoint ②）
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("http status %d", resp.StatusCode)
	}
	return nil
}

// probeTCP dials the protocol's port (spec_json.port wins).
func probeTCP(ctx context.Context, protocol string, spec map[string]any, endpoint string, timeout time.Duration) error {
	if protocol == mechops.ProtocolSerialDryContact {
		// 串口干接点没有 IP 端点：从 manager 探测它属于"问错了问题"，
		// 给一句能看懂的 error，而不是 dial 一个不存在的端口。
		return invalid("serial_drycontact has no IP endpoint; reachability can only be probed by the edge that owns the serial port")
	}
	if hasExplicitPort(endpoint) {
		return dialProbe(ctx, endpoint)
	}
	if p := jsonPositiveInt(spec["port"]); p > 0 && p <= 65535 {
		return dialProbe(ctx, net.JoinHostPort(endpoint, strconv.Itoa(p)))
	}
	if protocol == mechops.ProtocolICMP {
		return probeICMPFallback(ctx, endpoint)
	}
	port, ok := protocolDefaultPort[protocol]
	if !ok {
		return invalid("protocol %q has no probe port; set spec_json.port to make the target testable", protocol)
	}
	return dialProbe(ctx, net.JoinHostPort(endpoint, strconv.Itoa(port)))
}

// probeICMPFallback tries the fallback TCP ports one by one.
func probeICMPFallback(ctx context.Context, endpoint string) error {
	var firstErr error
	for _, port := range icmpFallbackPorts {
		sub, cancel := context.WithTimeout(ctx, icmpPortProbeTimeout)
		err := dialProbe(sub, net.JoinHostPort(endpoint, strconv.Itoa(port)))
		cancel()
		if err == nil {
			return nil
		}
		if firstErr == nil {
			firstErr = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no tcp port accepted a connection")
	}
	return fmt.Errorf("icmp host %s unreachable on any of %v: %w", endpoint, icmpFallbackPorts, firstErr)
}

// dialProbe opens and immediately closes one TCP connection.
func dialProbe(ctx context.Context, addr string) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

// hasExplicitPort reports whether the endpoint already carries ":port".
//
// 用 net.SplitHostPort 而不是 strings.Contains(":")：IPv6 字面量（"[::1]"）里
// 的冒号不是端口分隔符，按 Contains 判会得出"已经有端口"然后 dial 一个坏地址。
func hasExplicitPort(endpoint string) bool {
	_, _, err := net.SplitHostPort(endpoint)
	return err == nil
}

// jsonPositiveInt reads a positive int out of a decoded JSON value.
//
// JSON 解出来是 float64（encoding/json 的默认），但 spec_override_json 也可能
// 被别的写者塞成字符串；两种都接受，非正数一律当"没有覆盖"。
func jsonPositiveInt(v any) int {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return int(n)
		}
	case int:
		if n > 0 {
			return n
		}
	case int64:
		if n > 0 {
			return int(n)
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// FR-204 / P2-2: per-target rolling success & timeout rates
// ---------------------------------------------------------------------------

// CollectHealthWindow is the rolling window for /collect/health rates.
const CollectHealthWindow = time.Hour

// collectHealthObs is one target-health observation (one Edge heartbeat row).
type collectHealthObs struct {
	at      time.Time
	ok      bool
	timeout bool
}

// collectHealthMeter keeps a bounded, process-local window of target health
// observations. Keyed by (edge_id, target_key) so an edge id can never collide
// with another edge's target key. Memory is bounded by maxHealthObservations
// per target; old observations are pruned on every write and on read.
type collectHealthMeter struct {
	mu       sync.Mutex
	window   time.Duration
	byTarget map[string][]collectHealthObs
	now      func() time.Time
}

const maxHealthObservations = 256

func newCollectHealthMeter() *collectHealthMeter {
	return &collectHealthMeter{
		window:   CollectHealthWindow,
		byTarget: map[string][]collectHealthObs{},
		now:      time.Now,
	}
}

func healthMeterKey(edgeID uint64, targetKey string) string {
	return uitoa(edgeID) + "/" + targetKey
}

func (m *collectHealthMeter) observe(edgeID uint64, h TargetHealth) {
	if m == nil {
		return
	}
	state := strings.ToLower(strings.TrimSpace(h.State))
	if state == "" || state == "stopped" {
		// Not a collection round observation (never started / configured but
		// stopped): counting it as a failure would understate the success rate.
		return
	}
	obs := collectHealthObs{at: m.now()}
	obs.ok = h.FailureReason == "" && (state == "running" || state == "ok" || state == "healthy" || state == "up" || state == "collecting")
	obs.timeout = h.FailureReason == FailureTimeout
	key := healthMeterKey(edgeID, h.ID)
	m.mu.Lock()
	defer m.mu.Unlock()
	list := append(m.byTarget[key], obs)
	cutoff := obs.at.Add(-m.window)
	// drop observations outside the window and cap the slice length
	trim := 0
	for trim < len(list) && (list[trim].at.Before(cutoff) || len(list)-trim > maxHealthObservations) {
		trim++
	}
	if trim > 0 {
		list = append([]collectHealthObs(nil), list[trim:]...)
	}
	m.byTarget[key] = list
}

func (m *collectHealthMeter) rates(edgeID uint64, targetKey string, now time.Time) (total, success, timeout int) {
	if m == nil {
		return 0, 0, 0
	}
	key := healthMeterKey(edgeID, targetKey)
	cutoff := now.Add(-m.window)
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.byTarget[key]
	total = len(list)
	for _, o := range list {
		if o.at.Before(cutoff) {
			total--
			continue
		}
		if o.ok {
			success++
		}
		if o.timeout {
			timeout++
		}
	}
	return total, success, timeout
}
