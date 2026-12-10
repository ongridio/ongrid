package mechops

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeGraph is a scripted adjacency map for the impact walk.
type fakeGraph struct {
	edges    map[uint64][]uint64
	missing  map[uint64]bool
	peersErr map[uint64]error
}

func (g *fakeGraph) Neighbours(_ context.Context, nodeID uint64) ([]uint64, error) {
	if err := g.peersErr[nodeID]; err != nil {
		return nil, err
	}
	return g.edges[nodeID], nil
}

func (g *fakeGraph) Describe(_ context.Context, nodeID uint64) (*ImpactNode, error) {
	if g.missing[nodeID] {
		return nil, nil
	}
	return &ImpactNode{NodeID: nodeID, NodeType: "device", Name: "node-" + uitoa(nodeID)}, nil
}

// TestWalkImpactBreadthFirstWithDistance covers #57's ordering contract: root
// first (distance 0), then each hop layer in order.
func TestWalkImpactBreadthFirstWithDistance(t *testing.T) {
	graph := &fakeGraph{edges: map[uint64][]uint64{
		1: {2, 3},
		2: {4},
		3: {5},
		4: {}, 5: {},
	}}
	nodes, err := WalkImpact(context.Background(), graph, 1, 2)
	if err != nil {
		t.Fatalf("WalkImpact: %v", err)
	}
	want := []struct {
		id   uint64
		dist int
	}{{1, 0}, {2, 1}, {3, 1}, {4, 2}, {5, 2}}
	if len(nodes) != len(want) {
		t.Fatalf("nodes = %d, want %d (%+v)", len(nodes), len(want), nodes)
	}
	for i, w := range want {
		if nodes[i].NodeID != w.id || nodes[i].Distance != w.dist {
			t.Fatalf("node[%d] = {id:%d dist:%d}, want {id:%d dist:%d}",
				i, nodes[i].NodeID, nodes[i].Distance, w.id, w.dist)
		}
	}
}

// TestWalkImpactRespectsMaxDepth pins the ONGRID_MECHOPS_IMPACT_MAX_DEPTH bound.
func TestWalkImpactRespectsMaxDepth(t *testing.T) {
	graph := &fakeGraph{edges: map[uint64][]uint64{
		1: {2}, 2: {3}, 3: {4}, 4: {},
	}}
	nodes, err := WalkImpact(context.Background(), graph, 1, 2)
	if err != nil {
		t.Fatalf("WalkImpact: %v", err)
	}
	if len(nodes) != 3 {
		t.Fatalf("nodes = %d, want 3 (root + 2 hops): %+v", len(nodes), nodes)
	}
	for _, n := range nodes {
		if n.Distance > 2 {
			t.Fatalf("node %d at distance %d exceeds maxDepth 2", n.NodeID, n.Distance)
		}
	}
}

// TestWalkImpactTerminatesOnCycle is the cycle-safety half of #57: a hand-wired
// A→B→A graph must terminate instead of looping forever.
func TestWalkImpactTerminatesOnCycle(t *testing.T) {
	graph := &fakeGraph{edges: map[uint64][]uint64{
		1: {2}, 2: {1, 3}, 3: {2},
	}}
	done := make(chan struct{})
	var nodes []ImpactNode
	var err error
	go func() {
		nodes, err = WalkImpact(context.Background(), graph, 1, 8)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WalkImpact did not terminate on a cyclic graph")
	}
	if err != nil {
		t.Fatalf("WalkImpact: %v", err)
	}
	if len(nodes) != 3 {
		t.Fatalf("nodes = %d, want 3 unique nodes: %+v", len(nodes), nodes)
	}
}

// TestWalkImpactSkipsDanglingNeighbour keeps a stale relation from failing the
// whole diagnosis.
func TestWalkImpactSkipsDanglingNeighbour(t *testing.T) {
	graph := &fakeGraph{
		edges:   map[uint64][]uint64{1: {2, 99}},
		missing: map[uint64]bool{99: true},
	}
	nodes, err := WalkImpact(context.Background(), graph, 1, 2)
	if err != nil {
		t.Fatalf("WalkImpact: %v", err)
	}
	if len(nodes) != 2 || nodes[1].NodeID != 2 {
		t.Fatalf("nodes = %+v, want root + node 2 only", nodes)
	}
}

// TestWalkImpactPropagatesNeighbourError keeps a real DB failure visible.
func TestWalkImpactPropagatesNeighbourError(t *testing.T) {
	graph := &fakeGraph{
		edges:    map[uint64][]uint64{1: {2}},
		peersErr: map[uint64]error{2: errors.New("db down")},
	}
	if _, err := WalkImpact(context.Background(), graph, 1, 2); err == nil {
		t.Fatal("WalkImpact swallowed a neighbour error")
	}
}

func TestWalkImpactEmptyInputs(t *testing.T) {
	graph := &fakeGraph{}
	if nodes, err := WalkImpact(context.Background(), nil, 1, 3); err != nil || nodes != nil {
		t.Fatalf("nil graph → (%v, %v), want (nil, nil)", nodes, err)
	}
	if nodes, err := WalkImpact(context.Background(), graph, 0, 3); err != nil || nodes != nil {
		t.Fatalf("zero root → (%v, %v), want (nil, nil)", nodes, err)
	}
}
