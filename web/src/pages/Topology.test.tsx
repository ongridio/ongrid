import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { http, HttpResponse } from 'msw';
import { MemoryRouter } from 'react-router-dom';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import type { TopologyNode } from '@/api/topology';
import TopologyPage from './Topology';

vi.mock('@/components/topology/Graph', () => ({
  TopologyGraph: ({ nodes, onSelect }: { nodes: TopologyNode[]; onSelect: (node: TopologyNode) => void }) =>
    <>{nodes.map((node) => <button key={node.id} onClick={() => onSelect(node)}>{node.name}</button>)}</>,
}));

beforeEach(() => {
  useAuth.setState({ role: 'admin' });
  localStorage.setItem('ongrid-locale', 'zh-CN');
});
afterEach(() => useAuth.getState().logout());

it.each(['图谱', '节点 + 关系'])('%s keeps synced and cluster membership relations read-only from either endpoint', async (tab) => {
  const user = userEvent.setup();
  const nodes = [
    { id: 1, name: 'test-host', type: 'device' },
    { id: 2, name: 'test-cluster', type: 'cluster' },
    { id: 3, name: 'test-service', type: 'service' },
    { id: 4, name: 'reported-service', type: 'service', props: { source: 'apm', service_name: 'reported-service', service_namespace: 'shop', environment: 'prod' } },
  ];
  const relations = [
    { id: 1, src_id: 1, dst_id: 2, type: 'member_of', props: { source: 'manual' } },
    ...['edge_enrollment', 'kubernetes', 'network_discovery'].map((source, i) =>
      ({ id: i + 2, src_id: 1, dst_id: 3, type: 'connected_to', props: { source } })),
    { id: 5, src_id: 1, dst_id: 3, type: 'depends_on', props: {} },
    { id: 6, src_id: 4, dst_id: 1, type: 'deployed_on', props: { source: 'apm' } },
  ];
  server.use(
    http.get('/api/v1/topology/nodes', () => HttpResponse.json({ items: nodes, total: nodes.length })),
    http.get('/api/v1/topology/nodes/:id', ({ params }) => HttpResponse.json(nodes.find((node) => node.id === Number(params.id)))),
    http.get('/api/v1/topology/node-types', () => HttpResponse.json({ items: [] })),
    http.get('/api/v1/topology/relation-types', () => HttpResponse.json({ items: [] })),
    http.get('/api/v1/topology/relations', ({ request }) => {
      const id = Number(new URL(request.url).searchParams.get('src_or_dst_id'));
      const items = relations.filter((rel) => !id || rel.src_id === id || rel.dst_id === id);
      return HttpResponse.json({ items, total: items.length });
    }),
  );
  render(<MemoryRouter><TopologyPage /></MemoryRouter>);
  if (tab !== '图谱') await user.click(screen.getByRole('tab', { name: tab }));
  await user.click(await screen.findByText('test-host'));
  const list = await screen.findByRole('list');
  expect(await within(list).findAllByText('托管')).toHaveLength(5);
  const manualRow = within(list).getByText('depends_on').closest('li')!;
  expect(await within(manualRow).findByRole('button', { name: '删除关系' })).toBeInTheDocument();
  expect(within(list).getAllByRole('button', { name: '删除关系' })).toHaveLength(1);
  await user.click(screen.getByRole('button', { name: '关闭' }));
  await user.click(screen.getByText('test-cluster'));
  const clusterList = await screen.findByRole('list');
  expect(await within(clusterList).findByText('托管')).toHaveAttribute('title', '请在集群内管理成员关系。');
  expect(within(clusterList).queryByRole('button', { name: '删除关系' })).not.toBeInTheDocument();
  await user.click(screen.getByRole('button', { name: '关闭' }));
  await user.click(screen.getByText('reported-service'));
  expect(await screen.findByText('此服务及其设备关联由遥测上报自动维护，不能手动修改。')).toBeInTheDocument();
  const serviceList = await screen.findByRole('list');
  expect(await within(serviceList).findByText('托管')).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: '删除关系' })).not.toBeInTheDocument();
  expect(screen.queryByRole('button', { name: '删除节点' })).not.toBeInTheDocument();
  expect(screen.getByRole('link', { name: '查看服务' })).toHaveAttribute('href', '/apm?service_name=reported-service&service_namespace=shop&environment=prod');
});

it('shares activity scope across tabs, counts visible nodes and retains unbound services', async () => {
  const user = userEvent.setup();
  const nodes = [
    { id: 1, type: 'device', name: 'host' },
    { id: 2, type: 'service', name: 'deployed' },
    { id: 3, type: 'service', name: 'unbound', service_active: true, props: { source: 'apm' } },
    { id: 4, type: 'service', name: 'archived', service_active: false, props: { source: 'apm', environment: 'qa', service_namespace: 'billing' } },
  ];
  const edges: string[] = [];
  server.use(
    http.get('/api/v1/topology/nodes', ({ request }) => {
      const recent = new URL(request.url).searchParams.get('service_scope') === 'recent';
      const items = recent ? nodes.slice(0, 3) : nodes;
      return HttpResponse.json({ items, total: items.length, hidden_services: recent ? 1 : 0, service_snapshot: recent ? 'current' : 'stale' });
    }),
    http.get('/api/v1/topology/relations', ({ request }) => {
      edges.push(new URL(request.url).searchParams.get('service_scope') ?? '');
      return HttpResponse.json({ items: [{ id: 1, src_id: 2, dst_id: 1, type: 'deployed_on' }], total: 1 });
    }),
    http.get('/api/v1/topology/node-types', () => HttpResponse.json({ items: [] })),
    http.get('/api/v1/topology/relation-types', () => HttpResponse.json({ items: [] })),
  );
  render(<MemoryRouter><TopologyPage /></MemoryRouter>);
  expect(await screen.findByText('3 节点 · 1 关系')).toBeVisible();
  expect(screen.getByText('unbound')).toBeVisible();
  expect(screen.getByText('已隐藏 1 个近期无上报的服务')).toBeVisible();
  expect(screen.queryByText('archived')).toBeNull();
  await user.click(screen.getByRole('checkbox'));
  expect(screen.getByText('2 节点 · 1 关系')).toBeVisible();
  expect(screen.queryByText('unbound')).toBeNull();
  await user.click(screen.getByRole('checkbox'));
  await user.click(screen.getByRole('button', { name: '全部服务' }));
  expect(await screen.findByText('4 节点 · 1 关系')).toBeVisible();
  expect(screen.getByText('服务同步延迟，显示上次成功同步的结果')).toBeVisible();
  expect(edges).toEqual(['recent', 'all']);
  await user.click(screen.getByRole('tab', { name: '节点 + 关系' }));
  expect(await screen.findByText('archived')).toBeVisible();
  expect(screen.getByText('qa / billing')).toBeVisible();
  await user.click(screen.getByRole('button', { name: '近 5 分钟活跃' }));
  expect(await screen.findByText('共 3 个节点')).toBeVisible();
  expect(screen.queryByText('archived')).toBeNull();
});
