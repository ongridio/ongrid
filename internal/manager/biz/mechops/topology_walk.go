package mechops

import "context"

// ImpactGraph is the minimal graph surface the impact walk needs: the
// neighbours of one node and a rendered description of one node. The assembly
// point (cmd/ongrid) adapts the existing topology module onto it, which keeps
// the traversal rules — depth bound and cycle safety (#57) — inside the
// domain where they are testable without a database or an HTTP layer.
type ImpactGraph interface {
	// Neighbours returns the node ids directly connected to nodeID, in any
	// direction. Implementations should bound the page themselves.
	Neighbours(ctx context.Context, nodeID uint64) ([]uint64, error)
	// Describe returns the ImpactNode projection for one id, or nil when the
	// node vanished between the relation read and this call.
	Describe(ctx context.Context, nodeID uint64) (*ImpactNode, error)
}

// WalkImpact returns root plus every node reachable within maxDepth hops,
// breadth-first, with Distance set to the hop count. The visited set makes a
// cyclic graph terminate (an operator can wire A→B→A by hand), and a dangling
// neighbour is skipped rather than failing the whole diagnosis — a broken edge
// must not hide the alert.
func WalkImpact(ctx context.Context, graph ImpactGraph, root uint64, maxDepth int) ([]ImpactNode, error) {
	if graph == nil || root == 0 {
		return nil, nil
	}
	rootNode, err := graph.Describe(ctx, root)
	if err != nil {
		return nil, err
	}
	out := make([]ImpactNode, 0, 8)
	if rootNode != nil {
		described := *rootNode
		described.Distance = 0
		out = append(out, described)
	}
	if maxDepth <= 0 {
		maxDepth = 1
	}
	visited := map[uint64]struct{}{root: {}}
	frontier := []uint64{root}
	for depth := 1; depth <= maxDepth && len(frontier) > 0; depth++ {
		next := make([]uint64, 0, len(frontier))
		for _, current := range frontier {
			peers, err := graph.Neighbours(ctx, current)
			if err != nil {
				return nil, err
			}
			for _, peer := range peers {
				if peer == 0 {
					continue
				}
				if _, seen := visited[peer]; seen {
					continue
				}
				visited[peer] = struct{}{}
				node, err := graph.Describe(ctx, peer)
				if err != nil || node == nil {
					continue
				}
				described := *node
				described.Distance = depth
				out = append(out, described)
				next = append(next, peer)
			}
		}
		frontier = next
	}
	return out, nil
}
