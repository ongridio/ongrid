import { expect, it } from 'vitest';
import type { TopologyNode, TopologyRelation } from '@/api/topology';
import { groupDeployments, serviceContext } from './services';

function service(id: number, environment = 'prod', namespace = 'shop'): TopologyNode {
  return { id, type: 'service', name: 'orders-' + id, created_at: '', updated_at: '',
    props: { source: 'apm', environment, service_namespace: namespace } };
}
function deployment(src_id: number, dst_id = 100): TopologyRelation {
  return { id: src_id, type: 'deployed_on', src_id, dst_id, created_at: '', props: { source: 'apm' } };
}

it('only groups equivalent APM leaves with the same host, environment and namespace', () => {
  const nodes = [
    service(1), service(2), service(3, 'stage'), service(4, 'prod', 'other'),
    service(5), service(6), service(7), { ...service(8), props: null },
  ];
  const links = nodes.map(n => deployment(n.id, n.id === 5 ? 101 : 100));
  links.push({ ...deployment(6, 101), id: 9 }, { ...deployment(7, 1_000), id: 10, type: 'depends_on' });
  const graph = groupDeployments(nodes, links, new Map());
  const group = graph.tiles.find(n => n.group)!;
  expect(group.id).toBeLessThan(0);
  expect(group.group?.members.map(n => n.id)).toEqual([1, 2]);
  expect(serviceContext(group)).toBe('prod / shop');
  expect(serviceContext(nodes[7])).toBe('');
  expect(graph.tiles.filter(n => !n.group).map(n => n.id).sort()).toEqual([3, 4, 5, 6, 7, 8]);
  expect(graph.links).toHaveLength(9);
  expect(graph.links.filter(r => r.src_id === group.id)).toEqual([{ ...links[0], src_id: group.id }]);
  expect(graph.links.some(r => r.src_id === 7 && r.type === 'depends_on')).toBe(true);
  expect(links[0].src_id).toBe(1);
  const expanded = new Map([[group.group!.key, false]]);
  expect(groupDeployments(nodes, links, expanded).tiles.find(n => n.group)?.group?.expanded).toBe(false);
});

it('does not group across ambiguous display labels or user-maintained links', () => {
  const nodes = [service(1, 'a / b', 'c'), service(2, 'a', 'b / c'), service(3, 'a', 'b / c')];
  const links = [deployment(1), deployment(2), { ...deployment(3), props: {} }];
  const { tiles } = groupDeployments(nodes, links, new Map());
  expect(tiles.every(n => !n.group)).toBe(true);
});
