import type { TopologyNode, TopologyRelation } from '@/api/topology';

export function isReportedService(node: TopologyNode) {
  return node.type === 'service' && node.props?.source === 'apm';
}

export function serviceContext(node: TopologyNode) {
  if (!isReportedService(node)) return '';
  const { environment, service_namespace } = node.props ?? {};
  return environment || service_namespace ? `${environment || '—'} / ${service_namespace || '—'}` : '';
}

export type ServiceTile = TopologyNode & { group?: { key: string; members: TopologyNode[]; expanded: boolean } };

// Coalesce only equivalent leaf deployments. A dependency, a second host,
// or a manual edge always keeps a distinct tile and its original links.
export function groupDeployments(nodes: TopologyNode[], relations: TopologyRelation[], expansion: Map<string, boolean>, narrow = false) {
  const degree = new Map<number, number>();
  const deployments = new Map<number, TopologyRelation>();
  for (const link of relations) {
    for (const id of [link.src_id, link.dst_id]) degree.set(id, (degree.get(id) ?? 0) + 1);
    if (link.type === 'deployed_on' && link.props?.source === 'apm') deployments.set(link.src_id, link);
  }
  const groups = new Map<string, TopologyNode[]>();
  const tiles: ServiceTile[] = [];
  for (const node of nodes) {
    const edge = deployments.get(node.id);
    if (!isReportedService(node) || !edge || degree.get(node.id) !== 1) {
      tiles.push(node);
      continue;
    }
    const key = JSON.stringify([node.props?.environment, node.props?.service_namespace, edge.dst_id]);
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key)!.push(node);
  }
  const grouped = new Set<number>();
  const links: TopologyRelation[] = [];
  for (const [key, members] of groups) {
    if (members.length === 1) {
      tiles.push(members[0]);
      continue;
    }
    members.sort((a, b) => a.name.localeCompare(b.name) || a.id - b.id);
    const first = members[0];
    // Negative ids are local to React Flow. Only original members can be selected.
    const id = -first.id;
    const expanded = expansion.get(key) ?? (!narrow && members.length <= 6 && nodes.length <= 30);
    tiles.push({ ...first, id, group: { key, members, expanded } });
    for (const member of members) grouped.add(member.id);
    links.push({ ...deployments.get(first.id)!, src_id: id });
  }
  return { tiles, links: links.concat(relations.filter(r => !grouped.has(r.src_id))) };
}
