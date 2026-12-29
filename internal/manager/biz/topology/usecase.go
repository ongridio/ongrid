package topology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	model "github.com/ongridio/ongrid/internal/manager/model/topology"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// Usecase is the biz-layer facade over the four topology repos. HTTP
// handlers (and future tools) call into Usecase rather than the repos
// directly so all validation lives in one place.
type Usecase struct {
	serviceDevices      ServiceDeviceResolver
	lastServiceSync     atomic.Int64
	clusterDevices      ClusterDeviceResolver
	nodes               NodeRepo
	relations           RelationRepo
	types               RelationTypeRepo
	nodeTypes           NodeTypeRepo
	clusterDeleteGuards []ClusterDeleteGuard
	log                 *slog.Logger
}

// ClusterDeleteGuard lets dependent domains refuse deletion while they still
// own live records referencing a topology cluster.
type ClusterDeleteGuard interface {
	ValidateClusterDelete(ctx context.Context, clusterNodeID uint64) error
}

// NewUsecase builds the usecase. Any repo may be nil — methods touching
// a nil repo return ErrNotWiredYet so callers degrade cleanly during
// boot/test wiring.
func NewUsecase(nodes NodeRepo, relations RelationRepo, types RelationTypeRepo, nodeTypes NodeTypeRepo, log *slog.Logger) *Usecase {
	return &Usecase{nodes: nodes, relations: relations, types: types, nodeTypes: nodeTypes, log: log}
}

// AddClusterDeleteGuard registers one dependent-domain lifecycle check.
func (u *Usecase) AddClusterDeleteGuard(guard ClusterDeleteGuard) {
	if u == nil || guard == nil {
		return
	}
	u.clusterDeleteGuards = append(u.clusterDeleteGuards, guard)
}

// ---------- Node ------------------------------------------------------------

// CreateNode validates + persists a new Node. Type and Name are
// required; PropsJSON, if non-empty, must parse as JSON (we don't
// schema-validate the shape — operators are trusted on the props bag).
func (u *Usecase) CreateNode(ctx context.Context, typ, name, propsJSON string) (*model.Node, error) {
	if u.nodes == nil {
		return nil, errs.ErrNotWiredYet
	}
	typ = strings.TrimSpace(typ)
	name = strings.TrimSpace(name)
	if typ == "" || name == "" {
		return nil, fmt.Errorf("%w: type and name required", errs.ErrInvalid)
	}
	if propsJSON != "" {
		if !json.Valid([]byte(propsJSON)) {
			return nil, fmt.Errorf("%w: props_jsonb is not valid JSON", errs.ErrInvalid)
		}
	}
	n := &model.Node{Type: typ, Name: name, PropsJSON: propsJSON}
	if typ == string(model.NodeTypeCluster) {
		if err := validateClusterEnvironmentProps(propsJSON); err != nil {
			return nil, err
		}
	}
	if topologyPropsSource(propsJSON) == "apm" {
		return nil, fmt.Errorf("%w: reported service nodes are managed by telemetry", errs.ErrConflict)
	}
	if err := u.nodes.Create(ctx, n); err != nil {
		return nil, err
	}
	if u.log != nil {
		u.log.Info("node created", slog.Uint64("id", n.ID), slog.String("type", n.Type), slog.String("name", n.Name))
	}
	return n, nil
}

// UpdateNode rewrites Name and/or PropsJSON. Type is immutable — moving
// a row between types breaks any references downstream entities have
// pegged to it (device.node_id presumes node.type='device').
func (u *Usecase) UpdateNode(ctx context.Context, id uint64, name, propsJSON string) error {
	if u.nodes == nil {
		return errs.ErrNotWiredYet
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("%w: name required", errs.ErrInvalid)
	}
	if propsJSON != "" && !json.Valid([]byte(propsJSON)) {
		return fmt.Errorf("%w: props_jsonb is not valid JSON", errs.ErrInvalid)
	}
	node, err := u.nodes.Get(ctx, id)
	if err != nil {
		return err
	}
	if isReportedService(node) || topologyPropsSource(propsJSON) == "apm" {
		return fmt.Errorf("%w: reported service nodes are managed by telemetry", errs.ErrConflict)
	}
	if node.Type == string(model.NodeTypeCluster) {
		if err := validateClusterEnvironmentProps(propsJSON); err != nil {
			return err
		}
	}
	return u.nodes.Update(ctx, id, name, propsJSON)
}

func validateClusterEnvironmentProps(raw string) error {
	if raw == "" {
		return nil
	}
	var props struct {
		Environment string `json:"environment"`
	}
	if err := json.Unmarshal([]byte(raw), &props); err != nil {
		return fmt.Errorf("%w: invalid cluster properties", errs.ErrInvalid)
	}
	return validateClusterEnvironment(props.Environment)
}

func validateClusterEnvironment(environment string) error {
	if len(environment) > 256 || environment != strings.TrimSpace(environment) || strings.ContainsAny(environment, "\x00\r\n$") {
		return fmt.Errorf("%w: invalid environment", errs.ErrInvalid)
	}
	return nil
}

// GetNode returns one node by id.
func (u *Usecase) GetNode(ctx context.Context, id uint64) (*model.Node, error) {
	if u.nodes == nil {
		return nil, errs.ErrNotWiredYet
	}
	return u.nodes.Get(ctx, id)
}

// SetClusterEnvironment changes only the operator-owned capture default.
func (u *Usecase) SetClusterEnvironment(ctx context.Context, id uint64, environment string) error {
	if err := validateClusterEnvironment(environment); err != nil {
		return err
	}
	node, err := u.GetNode(ctx, id)
	if err != nil {
		return err
	}
	if node.Type != string(model.NodeTypeCluster) {
		return fmt.Errorf("%w: node must be a cluster", errs.ErrInvalid)
	}
	props, err := json.Marshal(map[string]string{"environment": environment})
	if err != nil {
		return err
	}
	return u.nodes.MergeProps(ctx, id, nil, string(props))
}

func (u *Usecase) DeviceClusterEnvironment(ctx context.Context, deviceNodeID uint64) (string, string, error) {
	id, name, err := u.ResolveDeviceCluster(ctx, deviceNodeID)
	if err != nil || id == 0 {
		return "", "", err
	}
	node, err := u.GetNode(ctx, id)
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(node.PropsJSON) == "" {
		return "", name, nil
	}
	var props struct {
		Environment string `json:"environment"`
	}
	if err := json.Unmarshal([]byte(node.PropsJSON), &props); err != nil {
		return "", "", fmt.Errorf("cluster environment: %w", err)
	}
	return props.Environment, name, nil
}

// ListNodes returns nodes matching f.
func (u *Usecase) ListNodes(ctx context.Context, f NodeListFilter) ([]*model.Node, int64, error) {
	if u.nodes == nil {
		return nil, 0, errs.ErrNotWiredYet
	}
	items, err := u.nodes.List(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	total, err := u.nodes.Count(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// CountHiddenServices counts matching inactive services before pagination.
// Non-service kinds are unaffected by the activity filter.
func (u *Usecase) CountHiddenServices(ctx context.Context, f NodeListFilter, visible int64) (int64, error) {
	if !f.RecentServices || (f.Type != "" && f.Type != "service") {
		return 0, nil
	}
	f.RecentServices = false
	all, err := u.nodes.Count(ctx, f)
	return max(0, all-visible), err
}

// DeleteNode removes a node. Caller is expected to have already cut
// any inbound / outbound relations — we don't cascade because the
// concrete entity table (device / service / ...) might still have a
// node_id pointing at this row and orphaning that FK is worse than
// surfacing the error.
func (u *Usecase) DeleteNode(ctx context.Context, id uint64) error {
	if u.nodes == nil || u.relations == nil {
		return errs.ErrNotWiredYet
	}
	node, err := u.nodes.Get(ctx, id)
	if err != nil {
		return err
	}
	if isReportedService(node) {
		return fmt.Errorf("%w: reported service nodes are managed by telemetry", errs.ErrConflict)
	}
	if node.Type == string(model.NodeTypeDevice) {
		return fmt.Errorf("%w: device topology nodes must be deleted from Devices", errs.ErrConflict)
	}
	if node.Type == string(model.NodeTypeCluster) {
		if _, owned, _ := topologyKubernetesClusterProps(node.PropsJSON); owned {
			return fmt.Errorf("%w: kubernetes-owned topology clusters must be deleted from Kubernetes", errs.ErrConflict)
		}
		for _, guard := range u.clusterDeleteGuards {
			if err := guard.ValidateClusterDelete(ctx, id); err != nil {
				return err
			}
		}
	}
	references, err := u.relations.Count(ctx, RelationListFilter{SrcOrDstID: id})
	if err != nil {
		return err
	}
	if references > 0 {
		return fmt.Errorf("%w: topology node %d still has %d relation(s)", errs.ErrConflict, id, references)
	}
	return u.nodes.Delete(ctx, id)
}

// ---------- Relation --------------------------------------------------------

// CreateRelation validates + persists a new edge. Both endpoints must
// exist (we look them up) and the relation type must be registered
// (built-in or operator-added).
func (u *Usecase) CreateRelation(ctx context.Context, srcID, dstID uint64, typ, propsJSON string) (*model.Relation, error) {
	if u.relations == nil || u.nodes == nil || u.types == nil {
		return nil, errs.ErrNotWiredYet
	}
	typ = strings.TrimSpace(typ)
	if srcID == 0 || dstID == 0 || typ == "" {
		return nil, fmt.Errorf("%w: src_id, dst_id, type required", errs.ErrInvalid)
	}
	if srcID == dstID {
		return nil, fmt.Errorf("%w: self-edge not allowed", errs.ErrInvalid)
	}
	if propsJSON != "" && !json.Valid([]byte(propsJSON)) {
		return nil, fmt.Errorf("%w: props_jsonb is not valid JSON", errs.ErrInvalid)
	}
	// Endpoints must exist.
	endpoints, err := u.nodes.GetMany(ctx, []uint64{srcID, dstID})
	if err != nil {
		return nil, err
	}
	if _, ok := endpoints[srcID]; !ok {
		return nil, fmt.Errorf("%w: src node %d", errs.ErrNotFound, srcID)
	}
	if _, ok := endpoints[dstID]; !ok {
		return nil, fmt.Errorf("%w: dst node %d", errs.ErrNotFound, dstID)
	}
	if topologyPropsSource(propsJSON) == "apm" ||
		(isReportedService(endpoints[srcID]) && endpoints[dstID].Type == string(model.NodeTypeDevice)) ||
		(isReportedService(endpoints[dstID]) && endpoints[srcID].Type == string(model.NodeTypeDevice)) {
		return nil, fmt.Errorf("%w: service deployments are managed by telemetry", errs.ErrConflict)
	}
	if typ == model.RelMemberOf &&
		endpoints[srcID].Type == string(model.NodeTypeDevice) &&
		endpoints[dstID].Type == string(model.NodeTypeCluster) {
		if err := validateDeviceClusterMembership(endpoints[dstID], propsJSON); err != nil {
			return nil, err
		}
	}
	// Relation type must be registered.
	if _, err := u.types.Get(ctx, typ); err != nil {
		return nil, fmt.Errorf("relation type %q: %w", typ, err)
	}
	r := &model.Relation{SrcID: srcID, DstID: dstID, Type: typ, PropsJSON: propsJSON}
	if err := u.relations.Create(ctx, r); err != nil {
		return nil, err
	}
	if u.log != nil {
		u.log.Info("relation created",
			slog.Uint64("id", r.ID), slog.Uint64("src", srcID), slog.Uint64("dst", dstID), slog.String("type", typ))
	}
	return r, nil
}

func validateDeviceClusterMembership(cluster *model.Node, propsJSON string) error {
	clusterSource := topologyPropsSource(cluster.PropsJSON)
	relationSource := topologyPropsSource(propsJSON)
	switch {
	case clusterSource == "kubernetes" && relationSource != "kubernetes":
		return fmt.Errorf("%w: kubernetes-owned clusters only accept kubernetes membership", errs.ErrInvalid)
	case clusterSource != "kubernetes" && relationSource == "kubernetes":
		return fmt.Errorf("%w: kubernetes membership requires a kubernetes-owned cluster", errs.ErrInvalid)
	default:
		return nil
	}
}

func topologyPropsSource(propsJSON string) string {
	var props map[string]any
	if err := json.Unmarshal([]byte(propsJSON), &props); err != nil {
		return ""
	}
	source, _ := props["source"].(string)
	return source
}

// EnsureDeviceConnection mirrors an observed physical adjacency into the
// generic topology graph. Device IDs are ordered so repeated discovery
// reports produce one canonical undirected relation.
func (u *Usecase) EnsureDeviceConnection(ctx context.Context, deviceID, peerDeviceID uint64, propsJSON string) error {
	if deviceID == 0 || peerDeviceID == 0 || deviceID == peerDeviceID {
		return fmt.Errorf("%w: two distinct device ids are required", errs.ErrInvalid)
	}
	if deviceID > peerDeviceID {
		deviceID, peerDeviceID = peerDeviceID, deviceID
	}
	existing, err := u.relations.List(ctx, RelationListFilter{
		SrcID: deviceID, DstID: peerDeviceID, Type: model.RelConnectedTo, Limit: 1,
	})
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		if existing[0].PropsJSON == propsJSON {
			return nil
		}
		return u.relations.Update(ctx, existing[0].ID, propsJSON)
	}
	_, err = u.CreateRelation(ctx, deviceID, peerDeviceID, model.RelConnectedTo, propsJSON)
	return err
}

// EnsureNetworkCollection mirrors a configured scanner Host -> target relation.
// Only relations owned by network discovery are replaced; manual and physical
// connections remain untouched. It is safe to retry after partial failure.
func (u *Usecase) EnsureNetworkCollection(ctx context.Context, hostNodeID, targetNodeID uint64, propsJSON string) error {
	if hostNodeID == 0 || targetNodeID == 0 || hostNodeID == targetNodeID {
		return fmt.Errorf("%w: distinct scanner and target nodes are required", errs.ErrInvalid)
	}
	existing, err := u.relations.List(ctx, RelationListFilter{SrcID: hostNodeID, DstID: targetNodeID, Type: model.RelCollectsFrom})
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		if _, err := u.CreateRelation(ctx, hostNodeID, targetNodeID, model.RelCollectsFrom, propsJSON); err != nil {
			return err
		}
	} else if existing[0].PropsJSON != propsJSON {
		// An operator-owned relation on this same pair must not be overwritten.
		if topologyPropsSource(existing[0].PropsJSON) == "network_collection" {
			if err := u.relations.Update(ctx, existing[0].ID, propsJSON); err != nil {
				return err
			}
		}
	}
	// Read all pages before deleting, so pagination cannot skip shifted rows.
	var stale []*model.Relation
	for offset := 0; ; offset += 200 {
		rows, err := u.relations.List(ctx, RelationListFilter{SrcOrDstID: targetNodeID, Limit: 200, Offset: offset})
		if err != nil {
			return err
		}
		for _, row := range rows {
			source := topologyPropsSource(row.PropsJSON)
			oldScanner := row.Type == model.RelCollectsFrom && row.DstID == targetNodeID && row.SrcID != hostNodeID && source == "network_collection"
			legacyDiscovery := row.Type == model.RelConnectedTo && source == "network_discovery"
			if oldScanner || legacyDiscovery {
				stale = append(stale, row)
			}
		}
		if len(rows) < 200 {
			break
		}
	}
	for _, row := range stale {
		if err := u.relations.Delete(ctx, row.ID); err != nil {
			return err
		}
	}
	return nil
}

// UpdateRelation rewrites only the props bag — the (src, dst, type)
// triple is the identity and changing it is just "delete and recreate".
func (u *Usecase) UpdateRelation(ctx context.Context, id uint64, propsJSON string) error {
	if u.relations == nil {
		return errs.ErrNotWiredYet
	}
	if propsJSON != "" && !json.Valid([]byte(propsJSON)) {
		return fmt.Errorf("%w: props_jsonb is not valid JSON", errs.ErrInvalid)
	}
	relation, err := u.relations.Get(ctx, id)
	if err != nil {
		return err
	}
	if topologyPropsSource(relation.PropsJSON) == "apm" || topologyPropsSource(propsJSON) == "apm" {
		return fmt.Errorf("%w: service deployments are managed by telemetry", errs.ErrConflict)
	}
	return u.relations.Update(ctx, id, propsJSON)
}

// GetRelation returns one relation by id.
func (u *Usecase) GetRelation(ctx context.Context, id uint64) (*model.Relation, error) {
	if u.relations == nil {
		return nil, errs.ErrNotWiredYet
	}
	return u.relations.Get(ctx, id)
}

// ListRelations returns relations matching f.
func (u *Usecase) ListRelations(ctx context.Context, f RelationListFilter) ([]*model.Relation, int64, error) {
	if u.relations == nil {
		return nil, 0, errs.ErrNotWiredYet
	}
	items, err := u.relations.List(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	total, err := u.relations.Count(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// DeleteRelation soft-deletes one edge.
func (u *Usecase) DeleteRelation(ctx context.Context, id uint64) error {
	if u.relations == nil {
		return errs.ErrNotWiredYet
	}
	relation, err := u.relations.Get(ctx, id)
	if err != nil {
		return err
	}
	if topologyPropsSource(relation.PropsJSON) == "apm" {
		return fmt.Errorf("%w: service deployments are managed by telemetry", errs.ErrConflict)
	}
	return u.relations.Delete(ctx, id)
}

// ---------- DeviceMirror ----------------------------------------------------

// EnsureNodeForDevice 按设备 ID 复用已有关联，节点创建与绑定由仓储原子完成。
func (u *Usecase) EnsureNodeForDevice(ctx context.Context, deviceID uint64, deviceName string) (uint64, error) {
	if u.nodes == nil {
		return 0, errs.ErrNotWiredYet
	}
	deviceName = strings.TrimSpace(deviceName)
	if deviceName == "" {
		return 0, fmt.Errorf("%w: device name required", errs.ErrInvalid)
	}
	if deviceID == 0 {
		return 0, fmt.Errorf("%w: device ID required", errs.ErrInvalid)
	}
	n, err := u.nodes.EnsureForDevice(ctx, deviceID, deviceName)
	if err != nil {
		return 0, err
	}
	if u.log != nil {
		u.log.Info("topology: mirrored device → node",
			slog.Uint64("device_id", deviceID), slog.Uint64("node_id", n.ID), slog.String("name", deviceName))
	}
	return n.ID, nil
}

// EnsureNetworkDeviceNode mirrors a network Device and marks the node so
// topology clients can render it separately from host devices.
func (u *Usecase) EnsureNetworkDeviceNode(ctx context.Context, deviceID uint64, deviceName string) (uint64, error) {
	nodeID, err := u.EnsureNodeForDevice(ctx, deviceID, deviceName)
	if err != nil {
		return 0, err
	}
	n, err := u.nodes.Get(ctx, nodeID)
	if err != nil {
		return 0, err
	}
	props := map[string]any{}
	if strings.TrimSpace(n.PropsJSON) != "" {
		if err := json.Unmarshal([]byte(n.PropsJSON), &props); err != nil {
			props = map[string]any{}
		}
	}
	props["device_id"] = deviceID
	props["device_kind"] = "network"
	propsJSON, err := json.Marshal(props)
	if err != nil {
		return 0, fmt.Errorf("marshal network device node props: %w", err)
	}
	if n.PropsJSON != string(propsJSON) {
		if err := u.nodes.Update(ctx, nodeID, n.Name, string(propsJSON)); err != nil {
			return 0, err
		}
	}
	return nodeID, nil
}

// DeleteNodeForDevice removes the topology node owned by a deleted device.
// Device deletion is the source of truth here, so every relation touching
// the node is removed before the node itself.
func (u *Usecase) DeleteNodeForDevice(ctx context.Context, deviceID, nodeID uint64) error {
	if u.nodes == nil || u.relations == nil {
		return errs.ErrNotWiredYet
	}
	if deviceID == 0 || nodeID == 0 {
		return fmt.Errorf("%w: device_id and node_id are required", errs.ErrInvalid)
	}
	n, err := u.nodes.Get(ctx, nodeID)
	if err != nil {
		return err
	}
	if n.Type != string(model.NodeTypeDevice) {
		return fmt.Errorf("%w: topology node %d is %q, not device", errs.ErrInvalid, nodeID, n.Type)
	}
	rels, err := u.relations.List(ctx, RelationListFilter{SrcOrDstID: nodeID})
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if rel == nil {
			continue
		}
		if err := u.relations.Delete(ctx, rel.ID); err != nil && !errors.Is(err, errs.ErrNotFound) {
			return err
		}
	}
	if err := u.nodes.Delete(ctx, nodeID); err != nil {
		return err
	}
	if u.log != nil {
		u.log.Info("topology: removed deleted device node",
			slog.Uint64("device_id", deviceID),
			slog.Uint64("node_id", nodeID),
			slog.Int("relations", len(rels)))
	}
	return nil
}

// ValidateEnrollmentCluster verifies that an Edge enrollment profile points
// at a live generic topology cluster. The profile stores the node id, so a
// client claiming the token cannot redirect itself to another cluster.
func (u *Usecase) ValidateEnrollmentCluster(ctx context.Context, clusterNodeID uint64) error {
	if u.nodes == nil {
		return errs.ErrNotWiredYet
	}
	if clusterNodeID == 0 {
		return fmt.Errorf("%w: cluster_node_id required", errs.ErrInvalid)
	}
	node, err := u.nodes.Get(ctx, clusterNodeID)
	if err != nil {
		return err
	}
	if node.Type != string(model.NodeTypeCluster) {
		return fmt.Errorf("%w: topology node %d is %q, not cluster", errs.ErrInvalid, clusterNodeID, node.Type)
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(node.PropsJSON), &props); err == nil && props["source"] == "kubernetes" {
		return fmt.Errorf("%w: kubernetes-owned cluster nodes cannot be used by edge enrollment", errs.ErrInvalid)
	}
	return nil
}

// ResolveDeviceCluster returns the generic topology cluster currently owning a
// device node. Cluster membership is optional, so an unbound device returns a
// zero id and empty name without an error. The relation repository enforces a
// single device --member_of--> cluster edge; the defensive conflict check
// prevents ambiguous telemetry labels if legacy data violates that invariant.
func (u *Usecase) ResolveDeviceCluster(ctx context.Context, deviceNodeID uint64) (uint64, string, error) {
	if u.nodes == nil || u.relations == nil {
		return 0, "", errs.ErrNotWiredYet
	}
	if deviceNodeID == 0 {
		return 0, "", fmt.Errorf("%w: device_node_id required", errs.ErrInvalid)
	}
	relations, err := u.relations.List(ctx, RelationListFilter{
		SrcID: deviceNodeID,
		Type:  model.RelMemberOf,
	})
	if err != nil {
		return 0, "", err
	}
	if len(relations) == 0 {
		return 0, "", nil
	}
	destinationIDs := make([]uint64, 0, len(relations))
	for _, relation := range relations {
		if relation != nil && relation.DstID != 0 {
			destinationIDs = append(destinationIDs, relation.DstID)
		}
	}
	if len(destinationIDs) == 0 {
		return 0, "", nil
	}
	nodes, err := u.nodes.GetMany(ctx, destinationIDs)
	if err != nil {
		return 0, "", err
	}
	var cluster *model.Node
	for _, destinationID := range destinationIDs {
		node := nodes[destinationID]
		if node == nil || node.Type != string(model.NodeTypeCluster) {
			continue
		}
		if cluster != nil && cluster.ID != node.ID {
			return 0, "", fmt.Errorf("%w: device node %d belongs to multiple clusters", errs.ErrConflict, deviceNodeID)
		}
		cluster = node
	}
	if cluster == nil {
		return 0, "", nil
	}
	return cluster.ID, cluster.Name, nil
}

// ValidateUpgradeCluster verifies that every requested device node is a
// current member of the same operator-managed device cluster. This prevents a
// caller from attaching an arbitrary Edge rollout to an unrelated cluster's
// history.
func (u *Usecase) ValidateUpgradeCluster(ctx context.Context, clusterNodeID uint64, deviceNodeIDs []uint64) error {
	if len(deviceNodeIDs) == 0 {
		return fmt.Errorf("%w: device nodes are required", errs.ErrInvalid)
	}
	if err := u.ValidateEnrollmentCluster(ctx, clusterNodeID); err != nil {
		return err
	}
	relations, err := u.relations.List(ctx, RelationListFilter{
		DstID: clusterNodeID,
		Type:  model.RelMemberOf,
	})
	if err != nil {
		return err
	}
	members := make(map[uint64]struct{}, len(relations))
	for _, relation := range relations {
		members[relation.SrcID] = struct{}{}
	}
	for _, deviceNodeID := range deviceNodeIDs {
		if deviceNodeID == 0 {
			return fmt.Errorf("%w: device node id must be positive", errs.ErrInvalid)
		}
		if _, ok := members[deviceNodeID]; !ok {
			return fmt.Errorf("%w: device node %d is not a member of cluster %d", errs.ErrConflict, deviceNodeID, clusterNodeID)
		}
	}
	return nil
}

// AssignEnrollmentDevice creates the automatic Device --member_of--> Cluster
// relation for a cluster-mode Edge enrollment. It is idempotent for retries
// and refuses to move an automatically assigned device between clusters.
// Manual and Kubernetes-owned relations remain untouched.
func (u *Usecase) AssignEnrollmentDevice(ctx context.Context, clusterNodeID, deviceNodeID, profileID, deviceID uint64) error {
	if u.nodes == nil || u.relations == nil || u.types == nil {
		return errs.ErrNotWiredYet
	}
	if clusterNodeID == 0 || deviceNodeID == 0 || profileID == 0 || deviceID == 0 {
		return fmt.Errorf("%w: cluster_node_id, device_node_id, profile_id and device_id required", errs.ErrInvalid)
	}
	if err := u.ValidateEnrollmentCluster(ctx, clusterNodeID); err != nil {
		return err
	}
	deviceNode, err := u.nodes.Get(ctx, deviceNodeID)
	if err != nil {
		return err
	}
	if deviceNode.Type != string(model.NodeTypeDevice) {
		return fmt.Errorf("%w: topology node %d is %q, not device", errs.ErrInvalid, deviceNodeID, deviceNode.Type)
	}

	props, err := json.Marshal(map[string]any{
		"source":     "edge_enrollment",
		"profile_id": profileID,
		"device_id":  deviceID,
	})
	if err != nil {
		return fmt.Errorf("marshal edge enrollment relation props: %w", err)
	}
	relations, err := u.relations.List(ctx, RelationListFilter{SrcID: deviceNodeID, Type: model.RelMemberOf})
	if err != nil {
		return err
	}
	for _, relation := range relations {
		var current map[string]any
		if err := json.Unmarshal([]byte(relation.PropsJSON), &current); err != nil {
			current = nil // Malformed legacy props are treated as operator-owned.
		}
		if current["source"] == "edge_enrollment" && relation.DstID != clusterNodeID {
			return fmt.Errorf("%w: device is already assigned by another enrollment cluster", errs.ErrConflict)
		}
		if relation.DstID != clusterNodeID {
			continue
		}
		if current["source"] != "edge_enrollment" {
			// The requested membership already exists and is operator- or
			// Kubernetes-owned. Do not overwrite its provenance.
			return nil
		}
		if relation.PropsJSON == string(props) {
			return nil
		}
		return u.relations.Update(ctx, relation.ID, string(props))
	}
	_, err = u.CreateRelation(ctx, deviceNodeID, clusterNodeID, model.RelMemberOf, string(props))
	return err
}

// EnsureKubernetesCluster mirrors one onboarded Kubernetes cluster into the
// generic topology graph as a type=cluster node. currentNodeID is the stable
// k8s_clusters.node_id pointer when the k8s table already has one.
func (u *Usecase) EnsureKubernetesCluster(ctx context.Context, clusterID uint64, currentNodeID *uint64, name, uid, mode, status string) (uint64, error) {
	if u.nodes == nil {
		return 0, errs.ErrNotWiredYet
	}
	if clusterID == 0 {
		return 0, fmt.Errorf("%w: cluster_id required", errs.ErrInvalid)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, fmt.Errorf("%w: cluster name required", errs.ErrInvalid)
	}
	propsJSON, err := kubernetesClusterPropsJSON(clusterID, uid, mode, status)
	if err != nil {
		return 0, err
	}
	if currentNodeID != nil && *currentNodeID != 0 {
		n, err := u.nodes.Get(ctx, *currentNodeID)
		if err == nil && n.Type == string(model.NodeTypeCluster) {
			if match, owned := topologyPropsMatchKubernetesCluster(n.PropsJSON, clusterID); owned && match {
				if n.Name != name || n.PropsJSON != propsJSON {
					if err := u.nodes.MergeProps(ctx, n.ID, &name, propsJSON); err != nil {
						return 0, err
					}
				}
				return n.ID, nil
			}
		}
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return 0, err
		}
	}
	if n, err := u.findKubernetesClusterNode(ctx, clusterID, name); err != nil {
		return 0, err
	} else if n != nil {
		if n.Name != name || n.PropsJSON != propsJSON {
			if err := u.nodes.MergeProps(ctx, n.ID, &name, propsJSON); err != nil {
				return 0, err
			}
		}
		return n.ID, nil
	}
	n := &model.Node{Type: string(model.NodeTypeCluster), Name: name, PropsJSON: propsJSON}
	if err := u.nodes.Create(ctx, n); err != nil {
		return 0, err
	}
	if u.log != nil {
		u.log.Info("topology: mirrored kubernetes cluster",
			slog.Uint64("k8s_cluster_id", clusterID), slog.Uint64("node_id", n.ID), slog.String("name", name))
	}
	return n.ID, nil
}

func (u *Usecase) findKubernetesClusterNode(ctx context.Context, clusterID uint64, name string) (*model.Node, error) {
	rows, err := u.nodes.List(ctx, NodeListFilter{
		Type:  string(model.NodeTypeCluster),
		Q:     name,
		Limit: 100,
	})
	if err != nil {
		return nil, err
	}
	for _, n := range rows {
		if !strings.EqualFold(n.Name, name) {
			continue
		}
		match, _ := topologyPropsMatchKubernetesCluster(n.PropsJSON, clusterID)
		if match {
			return n, nil
		}
	}
	return nil, nil
}

// EnsureKubernetesNodeMembership mirrors one Kubernetes node's backing device
// into the graph as device --member_of--> Kubernetes cluster.
func (u *Usecase) EnsureKubernetesNodeMembership(ctx context.Context, clusterNodeID, deviceNodeID, clusterID, deviceID uint64, nodeName, nodeUID string) error {
	if u.nodes == nil || u.relations == nil || u.types == nil {
		return errs.ErrNotWiredYet
	}
	if clusterNodeID == 0 || deviceNodeID == 0 || clusterID == 0 || deviceID == 0 {
		return fmt.Errorf("%w: cluster_node_id, device_node_id, cluster_id and device_id required", errs.ErrInvalid)
	}
	propsJSON, err := kubernetesNodeMembershipPropsJSON(clusterID, deviceID, nodeName, nodeUID)
	if err != nil {
		return err
	}
	existing, err := u.relations.List(ctx, RelationListFilter{
		SrcID: deviceNodeID,
		DstID: clusterNodeID,
		Type:  model.RelMemberOf,
		Limit: 1,
	})
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		if existing[0].PropsJSON != propsJSON {
			return u.relations.Update(ctx, existing[0].ID, propsJSON)
		}
		return nil
	}
	_, err = u.CreateRelation(ctx, deviceNodeID, clusterNodeID, model.RelMemberOf, propsJSON)
	return err
}

// PruneKubernetesNodeMemberships removes stale Kubernetes-owned member_of
// edges under a mirrored Kubernetes cluster. Manual member_of edges are left
// untouched because they do not carry source=kubernetes in props.
func (u *Usecase) PruneKubernetesNodeMemberships(ctx context.Context, clusterNodeID, clusterID uint64, keepDeviceNodeIDs []uint64) error {
	if u.relations == nil {
		return errs.ErrNotWiredYet
	}
	if clusterNodeID == 0 || clusterID == 0 {
		return fmt.Errorf("%w: cluster_node_id and cluster_id required", errs.ErrInvalid)
	}
	keep := make(map[uint64]struct{}, len(keepDeviceNodeIDs))
	for _, id := range keepDeviceNodeIDs {
		if id != 0 {
			keep[id] = struct{}{}
		}
	}
	rels, err := u.relations.List(ctx, RelationListFilter{
		DstID: clusterNodeID,
		Type:  model.RelMemberOf,
	})
	if err != nil {
		return err
	}
	for _, rel := range rels {
		if _, ok := keep[rel.SrcID]; ok {
			continue
		}
		if match, owned := topologyPropsMatchKubernetesCluster(rel.PropsJSON, clusterID); owned && match {
			if err := u.relations.Delete(ctx, rel.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteKubernetesCluster removes topology rows owned by a deleted Kubernetes
// cluster. It deletes every relation attached to the mirrored cluster node
// first, then deletes the cluster node itself. Device nodes are preserved.
func (u *Usecase) DeleteKubernetesCluster(ctx context.Context, clusterID uint64, currentNodeID *uint64) error {
	if u.nodes == nil || u.relations == nil {
		return errs.ErrNotWiredYet
	}
	if clusterID == 0 {
		return fmt.Errorf("%w: cluster_id required", errs.ErrInvalid)
	}
	nodes, err := u.findOwnedKubernetesClusterNodes(ctx, clusterID, currentNodeID)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		rels, err := u.relations.List(ctx, RelationListFilter{SrcOrDstID: n.ID})
		if err != nil {
			return err
		}
		for _, rel := range rels {
			if err := u.relations.Delete(ctx, rel.ID); err != nil {
				return err
			}
		}
		if err := u.nodes.Delete(ctx, n.ID); err != nil && !errors.Is(err, errs.ErrNotFound) {
			return err
		}
		if u.log != nil {
			u.log.Info("topology: removed kubernetes cluster node",
				slog.Uint64("k8s_cluster_id", clusterID),
				slog.Uint64("node_id", n.ID),
				slog.Int("relations", len(rels)))
		}
	}
	return nil
}

// PruneDeletedKubernetesClusters removes mirrored Kubernetes cluster nodes
// whose source cluster no longer exists in the Kubernetes inventory. Device
// nodes and manually created cluster nodes are preserved.
func (u *Usecase) PruneDeletedKubernetesClusters(ctx context.Context, activeClusterIDs []uint64) error {
	if u.nodes == nil || u.relations == nil {
		return errs.ErrNotWiredYet
	}
	active := make(map[uint64]struct{}, len(activeClusterIDs))
	for _, id := range activeClusterIDs {
		if id != 0 {
			active[id] = struct{}{}
		}
	}
	type staleCluster struct {
		clusterID uint64
		nodeID    uint64
	}
	stale := make([]staleCluster, 0)
	seen := map[uint64]struct{}{}
	const pageSize = 200
	for offset := 0; ; offset += pageSize {
		rows, err := u.nodes.List(ctx, NodeListFilter{
			Type:   string(model.NodeTypeCluster),
			Limit:  pageSize,
			Offset: offset,
		})
		if err != nil {
			return err
		}
		for _, n := range rows {
			if _, ok := seen[n.ID]; ok {
				continue
			}
			clusterID, owned, validID := topologyKubernetesClusterProps(n.PropsJSON)
			if !owned || !validID {
				continue
			}
			if _, ok := active[clusterID]; ok {
				continue
			}
			stale = append(stale, staleCluster{clusterID: clusterID, nodeID: n.ID})
			seen[n.ID] = struct{}{}
		}
		if len(rows) < pageSize {
			break
		}
	}
	for _, item := range stale {
		nodeID := item.nodeID
		if err := u.DeleteKubernetesCluster(ctx, item.clusterID, &nodeID); err != nil {
			return fmt.Errorf("delete stale k8s topology cluster %d: %w", item.clusterID, err)
		}
	}
	return nil
}

func (u *Usecase) findOwnedKubernetesClusterNodes(ctx context.Context, clusterID uint64, currentNodeID *uint64) ([]*model.Node, error) {
	out := make([]*model.Node, 0, 1)
	seen := map[uint64]struct{}{}
	if currentNodeID != nil && *currentNodeID != 0 {
		n, err := u.nodes.Get(ctx, *currentNodeID)
		if err == nil {
			if n.Type == string(model.NodeTypeCluster) {
				if match, owned := topologyPropsMatchKubernetesCluster(n.PropsJSON, clusterID); owned && match {
					out = append(out, n)
					seen[n.ID] = struct{}{}
				}
			}
		} else if !errors.Is(err, errs.ErrNotFound) {
			return nil, err
		}
	}
	const pageSize = 200
	for offset := 0; ; offset += pageSize {
		rows, err := u.nodes.List(ctx, NodeListFilter{
			Type:   string(model.NodeTypeCluster),
			Limit:  pageSize,
			Offset: offset,
		})
		if err != nil {
			return nil, err
		}
		for _, n := range rows {
			if _, ok := seen[n.ID]; ok {
				continue
			}
			if match, owned := topologyPropsMatchKubernetesCluster(n.PropsJSON, clusterID); owned && match {
				out = append(out, n)
				seen[n.ID] = struct{}{}
			}
		}
		if len(rows) < pageSize {
			return out, nil
		}
	}
}

func kubernetesClusterPropsJSON(clusterID uint64, uid, mode, status string) (string, error) {
	props := struct {
		Source       string `json:"source"`
		K8sClusterID uint64 `json:"k8s_cluster_id"`
		ClusterUID   string `json:"k8s_cluster_uid,omitempty"`
		Mode         string `json:"mode,omitempty"`
		Status       string `json:"status,omitempty"`
	}{
		Source:       "kubernetes",
		K8sClusterID: clusterID,
		ClusterUID:   strings.TrimSpace(uid),
		Mode:         strings.TrimSpace(mode),
		Status:       strings.TrimSpace(status),
	}
	b, err := json.Marshal(props)
	if err != nil {
		return "", fmt.Errorf("marshal k8s cluster topology props: %w", err)
	}
	return string(b), nil
}

func kubernetesNodeMembershipPropsJSON(clusterID, deviceID uint64, nodeName, nodeUID string) (string, error) {
	props := struct {
		Source       string `json:"source"`
		K8sClusterID uint64 `json:"k8s_cluster_id"`
		DeviceID     uint64 `json:"device_id"`
		NodeName     string `json:"k8s_node_name,omitempty"`
		NodeUID      string `json:"k8s_node_uid,omitempty"`
	}{
		Source:       "kubernetes",
		K8sClusterID: clusterID,
		DeviceID:     deviceID,
		NodeName:     strings.TrimSpace(nodeName),
		NodeUID:      strings.TrimSpace(nodeUID),
	}
	b, err := json.Marshal(props)
	if err != nil {
		return "", fmt.Errorf("marshal k8s membership topology props: %w", err)
	}
	return string(b), nil
}

func topologyPropsMatchKubernetesCluster(propsJSON string, clusterID uint64) (match bool, owned bool) {
	id, owned, validID := topologyKubernetesClusterProps(propsJSON)
	return owned && validID && id == clusterID, owned
}

func topologyKubernetesClusterProps(propsJSON string) (clusterID uint64, owned bool, validID bool) {
	propsJSON = strings.TrimSpace(propsJSON)
	if propsJSON == "" {
		return 0, false, false
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(propsJSON), &props); err != nil {
		return 0, false, false
	}
	source, _ := props["source"].(string)
	if source != "kubernetes" {
		return 0, false, false
	}
	id, ok := jsonUint64(props["k8s_cluster_id"])
	return id, true, ok
}

func jsonUint64(v any) (uint64, bool) {
	switch n := v.(type) {
	case float64:
		if n < 0 || n != float64(uint64(n)) {
			return 0, false
		}
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case uint64:
		return n, true
	case string:
		var out uint64
		if _, err := fmt.Sscanf(n, "%d", &out); err != nil {
			return 0, false
		}
		return out, true
	default:
		return 0, false
	}
}

// ---------- RelationType ----------------------------------------------------

// RegisterRelationType is the operator entry point for adding new
// relation kinds. Mandatory: name, direction, semantics_tag. Built-in
// types are owned by the migrator; the validator rejects collisions
// with the seed set.
func (u *Usecase) RegisterRelationType(ctx context.Context, rt model.RelationType) (*model.RelationType, error) {
	if u.types == nil {
		return nil, errs.ErrNotWiredYet
	}
	rt.Name = strings.TrimSpace(rt.Name)
	rt.DisplayName = strings.TrimSpace(rt.DisplayName)
	rt.DisplayNameEN = strings.TrimSpace(rt.DisplayNameEN)
	rt.Direction = strings.TrimSpace(rt.Direction)
	rt.SemanticsTag = strings.TrimSpace(rt.SemanticsTag)
	if rt.Name == "" {
		return nil, fmt.Errorf("%w: name required", errs.ErrInvalid)
	}
	if !model.IsValidDirection(rt.Direction) {
		return nil, fmt.Errorf("%w: direction must be one of src_to_dst|dst_to_src|bidirectional", errs.ErrInvalid)
	}
	if !model.IsValidSemanticsTag(rt.SemanticsTag) {
		return nil, fmt.Errorf("%w: semantics_tag must be one of the canonical buckets (hard_dep / runtime_dep / aggregation / redundancy / observation / traffic / annotation)", errs.ErrInvalid)
	}
	// Reject overwriting built-in rows. Lookup; if existing and
	// Builtin=true, refuse.
	existing, err := u.types.Get(ctx, rt.Name)
	if err == nil && existing != nil && existing.Builtin {
		return nil, fmt.Errorf("%w: %q is a built-in relation type", errs.ErrConflict, rt.Name)
	}
	// Operator-registered rows are never Builtin.
	rt.Builtin = false
	if err := u.types.Upsert(ctx, &rt); err != nil {
		return nil, err
	}
	if u.log != nil {
		u.log.Info("relation type registered",
			slog.String("name", rt.Name), slog.String("direction", rt.Direction), slog.String("semantics_tag", rt.SemanticsTag))
	}
	return &rt, nil
}

// ListRelationTypes returns every registered relation type (built-in
// + operator-added) sorted by name.
func (u *Usecase) ListRelationTypes(ctx context.Context) ([]*model.RelationType, error) {
	if u.types == nil {
		return nil, errs.ErrNotWiredYet
	}
	return u.types.List(ctx)
}

// GetRelationType returns one relation type by name.
func (u *Usecase) GetRelationType(ctx context.Context, name string) (*model.RelationType, error) {
	if u.types == nil {
		return nil, errs.ErrNotWiredYet
	}
	return u.types.Get(ctx, name)
}

// DeleteRelationType removes an operator-registered type. Built-in rows
// can't be deleted (returned as ErrConflict); types with existing
// relations referencing them can't either (deleting would orphan
// `relations.type → relation_types.name`).
func (u *Usecase) DeleteRelationType(ctx context.Context, name string) error {
	if u.types == nil {
		return errs.ErrNotWiredYet
	}
	existing, err := u.types.Get(ctx, name)
	if err != nil {
		return err
	}
	if existing.Builtin {
		return fmt.Errorf("%w: %q is a built-in relation type", errs.ErrConflict, name)
	}
	refs, err := u.types.CountRelationsByType(ctx, name)
	if err != nil {
		return err
	}
	if refs > 0 {
		return fmt.Errorf("%w: %d relation(s) still reference %q", errs.ErrConflict, refs, name)
	}
	return u.types.Delete(ctx, name)
}

// ---------- NodeType --------------------------------------------------------

// RegisterNodeType is the operator entry for adding new node kinds.
// Mandatory: name, display_name. Tier defaults to 99 (catch-all
// bottom band) if 0 isn't explicitly intended — operators meaning
// "top tier" should pass tier=0 explicitly.
func (u *Usecase) RegisterNodeType(ctx context.Context, nt model.NodeType) (*model.NodeType, error) {
	if u.nodeTypes == nil {
		return nil, errs.ErrNotWiredYet
	}
	nt.Name = strings.TrimSpace(nt.Name)
	nt.DisplayName = strings.TrimSpace(nt.DisplayName)
	nt.DisplayNameEN = strings.TrimSpace(nt.DisplayNameEN)
	if nt.Name == "" {
		return nil, fmt.Errorf("%w: name required", errs.ErrInvalid)
	}
	if nt.DisplayName == "" {
		// Reasonable fallback: display_name = name. Operators wanting
		// localised label should pass it explicitly; this just makes
		// "minimum viable" registration painless.
		nt.DisplayName = nt.Name
	}
	if nt.Tier < 0 {
		nt.Tier = 99
	}
	// Reject overwriting a builtin row — those are the migrator's
	// territory. Custom rows are upsertable (Update is just re-register).
	existing, err := u.nodeTypes.Get(ctx, nt.Name)
	if err == nil && existing != nil && existing.Builtin {
		return nil, fmt.Errorf("%w: %q is a built-in node type", errs.ErrConflict, nt.Name)
	}
	nt.Builtin = false
	if err := u.nodeTypes.Upsert(ctx, &nt); err != nil {
		return nil, err
	}
	if u.log != nil {
		u.log.Info("node type registered",
			slog.String("name", nt.Name), slog.String("display_name", nt.DisplayName), slog.Int("tier", nt.Tier))
	}
	return &nt, nil
}

// ListNodeTypes returns every registered node type (builtin +
// operator) sorted by tier then name. UI uses this to build the chip
// bar labels — display_name shows in the chip, name stays the
// canonical key the rest of the system filters on.
func (u *Usecase) ListNodeTypes(ctx context.Context) ([]*model.NodeType, error) {
	if u.nodeTypes == nil {
		return nil, errs.ErrNotWiredYet
	}
	return u.nodeTypes.List(ctx)
}

// GetNodeType returns one type by name.
func (u *Usecase) GetNodeType(ctx context.Context, name string) (*model.NodeType, error) {
	if u.nodeTypes == nil {
		return nil, errs.ErrNotWiredYet
	}
	return u.nodeTypes.Get(ctx, name)
}

// DeleteNodeType removes an operator-registered type. Refuses if the
// type is builtin or if any `nodes` rows still reference it (would
// orphan them and break the chip filter logic).
func (u *Usecase) DeleteNodeType(ctx context.Context, name string) error {
	if u.nodeTypes == nil {
		return errs.ErrNotWiredYet
	}
	existing, err := u.nodeTypes.Get(ctx, name)
	if err != nil {
		return err
	}
	if existing.Builtin {
		return fmt.Errorf("%w: %q is a built-in node type", errs.ErrConflict, name)
	}
	refs, err := u.nodeTypes.CountNodesByType(ctx, name)
	if err != nil {
		return err
	}
	if refs > 0 {
		return fmt.Errorf("%w: %d node(s) still reference %q — delete them first", errs.ErrConflict, refs, name)
	}
	return u.nodeTypes.Delete(ctx, name)
}
