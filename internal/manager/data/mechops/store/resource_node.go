package store

import (
	"context"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ResourceIDByNode 反查绑定在某个拓扑节点上的在册资源（FR-402 根因候选的
// 拓扑邻居映射）。一个节点最多对应一台资源（mechops_resources.node_id 是
// 单值外键语义）；没有绑定返回 (0, nil)，不当作错误。
func (r *Repo) ResourceIDByNode(ctx context.Context, nodeID uint64) (uint64, error) {
	if nodeID == 0 {
		return 0, nil
	}
	var id uint64
	err := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("node_id = ? AND delete_marker = 0", nodeID).
		Order("id ASC").Limit(1).Pluck("id", &id).Error
	if err != nil {
		return 0, err
	}
	return id, nil
}
