import { http, HttpResponse } from 'msw';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsResources from './Resources';

// ---------------------------------------------------------------------------
// UAT-07 B / O-11：资源详情的时间线按 mechops:audit:list 裁剪
//
// 47 实测：S 打开任意资源详情 → `GET /audit/resource/{id}` 403（路由守卫
// `mechops:audit:list`，S 按 PRD §2.4 不持有）→「状态时间线」下渲染一行红色
// `forbidden`。那是权限事实、不是系统故障，所以：
//
//	① 没有该键：**不发**这次请求，改一行弱化说明（不出现 forbidden）；
//	② 有该键：与原来完全一致（请求照发、时间线照渲染）；
//	③ 同一个 tab 里的趋势（metric-defs）与「变更记录」不受影响。
// ---------------------------------------------------------------------------

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const AUDIT_URL = '/api/v1/mechops/audit/resource/1';
const METRIC_DEFS_URL = '/api/v1/mechops/metric-defs';

const FULL_OBJS = [
  'mechops:resources:list', 'mechops:resources:write', 'mechops:resources:export',
  'mechops:ledger:write', 'mechops:status:manual', 'mechops:collect:write',
];

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_id: number; site_code: string; section_code: string; dom: string; status: string;
  lifecycle_state: string; enabled: boolean; created_at: string; updated_at: string;
};

function row(over: Partial<Row> = {}): Row {
  return {
    id: 1, resource_code: 'TD-G3-001', name: '射流风机 1#', resource_type: 'tunnel_device',
    subtype: 'ventilation', site_id: 2, site_code: 'G3-YTS', section_code: 'G3', dom: 'dom:G3',
    status: 'online', lifecycle_state: 'in_service', enabled: true,
    created_at: '2026-01-02T00:00:00+08:00', updated_at: '2026-01-02T00:00:00+08:00',
    ...over,
  };
}

/** timeline 带一条状态变迁 + 一条审计行（两条都要出现在时间线上）。 */
const TIMELINE = {
  resource: row(),
  status_history: [{
    id: 9, resource_id: 1, from_status: 'online', to_status: 'offline',
    reachability: 'unreachable', health: 'degraded', availability: 'down',
    reason_code: 'sample_timeout', source: 'edge_sample', observed_at: '2026-12-07T09:10:00Z',
  }],
  audit: [{
    id: 5, occurred_at: '2026-12-07T09:20:00Z', user_email: 'ops@example.test',
    action: 'mechops_status_manual', resource_type: 'mechops_resource', resource_id: '1',
    status: 'success', dom: 'dom:G3', trace: '',
  }],
};

const METRIC_DEFS = { items: [], total: 0 };

function permissions(objs: string[]) {
  return {
    doms: ['dom:G3'],
    objs,
    menu: [{ key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list', can_read: true, can_write: true }],
  };
}

/**
 * permsMixed 是 QA-2 的混角色形状：R1 是 S（持 audit:list）、R2 是 V。
 *
 * 关键点：`objs`（并集）里**有** `mechops:audit:list` —— 它在 R1 拿到的。所以
 * 只看并集的话，打开 R2 的资源时按钮亮着、点下去 403。`objs_by_dom` 才是答案。
 */
function permsMixed() {
  return {
    doms: ['dom:R1', 'dom:R2'],
    objs: [...FULL_OBJS, 'mechops:audit:list'],
    objs_by_dom: {
      'dom:R1': [...FULL_OBJS, 'mechops:audit:list'],
      'dom:R2': [...FULL_OBJS],
    },
    roles: { 'dom:R1': 'mechops_section', 'dom:R2': 'mechops_viewer' },
    mixed_roles: true,
    menu: [{ key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list', can_read: true, can_write: true }],
  };
}

/**
 * wiring mounts the ledger + drawer endpoints. `auditCalls` counts the audit
 * requests: "没有权限就不发请求" 只能靠请求计数证明，不能靠断言 DOM。
 *
 * `perm` 覆盖 /permissions/me 的整份响应（QA-2 的混角色用例要用它）；
 * `dom` 覆盖那一行资源的中心（同一个 view 在两个中心下的答案必须不同）。
 */
function wiring(opts: { objs?: string[]; perm?: Record<string, unknown>; dom?: string } = {}) {
  const rows = [row(opts.dom ? { dom: opts.dom } : {})];
  const auditCalls: string[] = [];
  const metricDefsCalls: string[] = [];

  server.use(
    http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(opts.perm ?? permissions(opts.objs ?? FULL_OBJS))),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: rows, total: rows.length })),
    http.get(`${RESOURCES_URL}/:id/changes`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${RESOURCES_URL}/:id/context`, () => HttpResponse.json({ fa: [], open_alerts: 0, open_orders: 0 })),
    http.get(`${RESOURCES_URL}/:id/lifecycle-impact`, () => HttpResponse.json({
      collect_targets: [], fas: [], open_orders: 0, open_alerts: 0,
    })),
    http.get('/api/v1/mechops/resources/ops-summary', () => HttpResponse.json({}, { status: 404 })),
    http.get(METRIC_DEFS_URL, ({ request }) => {
      metricDefsCalls.push(request.url);
      return HttpResponse.json(METRIC_DEFS);
    }),
    http.get(AUDIT_URL, ({ request }) => {
      auditCalls.push(request.url);
      return HttpResponse.json(TIMELINE);
    }),
  );
  return { auditCalls, metricDefsCalls, rows };
}

async function renderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

async function openDrawer(user: ReturnType<typeof userEvent.setup>) {
  await act(async () => { await user.click(await screen.findByText('射流风机 1#')); });
  return screen.findByRole('dialog');
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 's@example.com', role: 'user' });
});

afterEach(() => { vi.restoreAllMocks(); });

describe('资源详情的审计权限裁剪（O-11）', () => {
  it('does not request the audit endpoint and shows a muted note when mechops:audit:list is missing', async () => {
    const { auditCalls, metricDefsCalls } = wiring({ objs: FULL_OBJS });
    const user = userEvent.setup();
    await renderPage();
    const drawer = await openDrawer(user);

    // 权限事实：一行弱化说明，而不是红色 forbidden。
    expect(await within(drawer).findByTestId('timeline-audit-no-permission'))
      .toHaveTextContent('当前账号没有审计查看权限（mechops:audit:list），状态时间线与变更留痕不展示。');
    expect(within(drawer).queryByText(/forbidden/i)).not.toBeInTheDocument();
    expect(drawer.textContent ?? '').not.toMatch(/forbidden/i);

    // 请求计数：一次都没发过（后端必然 403，没必要打）。
    expect(auditCalls).toHaveLength(0);
    // 趋势的指标词典照常加载（不是被权限一起砍掉）。
    expect(metricDefsCalls.length).toBeGreaterThan(0);
    // 「状态时间线」页签仍在（不是把整个 tab 摘了）。
    expect(within(drawer).getByRole('tab', { name: '状态时间线' })).toBeInTheDocument();
  });

  it('still requests the audit endpoint and renders the timeline when the key is held', async () => {
    const { auditCalls } = wiring({ objs: [...FULL_OBJS, 'mechops:audit:list'] });
    const user = userEvent.setup();
    await renderPage();
    const drawer = await openDrawer(user);

    // 有权限：与改动前一致 —— 请求发出、时间线渲染。
    expect(await within(drawer).findByText('在线 → 离线')).toBeInTheDocument();
    expect(within(drawer).getByText(/sample_timeout/)).toBeInTheDocument();
    expect(within(drawer).getByText('mechops_status_manual')).toBeInTheDocument();
    expect(auditCalls).toHaveLength(1);
    expect(within(drawer).queryByTestId('timeline-audit-no-permission')).not.toBeInTheDocument();
    expect(drawer.textContent ?? '').not.toMatch(/forbidden/i);
  });

  it('keeps the change history usable without the audit key', async () => {
    wiring({ objs: FULL_OBJS });
    const user = userEvent.setup();
    await renderPage();
    const drawer = await openDrawer(user);

    // /resources/{id}/changes 的守卫是 resources:list，S 可用 —— 切到变更记录照常。
    await act(async () => { await user.click(within(drawer).getByRole('tab', { name: '变更记录' })) });
    expect(await within(drawer).findByText('尚无变更记录。')).toBeInTheDocument();
  });
});

describe('按中心的审计权限（QA-2）', () => {
  // 混角色账号（R1=S / R2=V）在**别的**中心不该看到按钮、也不该发那次必然
  // 403 的请求。注意这一组不断言错误码名（docs/13 §15.4）：只断言"有没有发请求"
  // 与那个既有 testid。
  it('does not request the audit endpoint for a V centre even though the union holds the key', async () => {
    const { auditCalls, metricDefsCalls } = wiring({ perm: permsMixed(), dom: 'dom:R2' });
    const user = userEvent.setup();
    await renderPage();
    const drawer = await openDrawer(user);

    expect(await within(drawer).findByTestId('timeline-audit-no-permission'))
      .toHaveTextContent('当前账号没有审计查看权限（mechops:audit:list），状态时间线与变更留痕不展示。');
    expect(auditCalls).toHaveLength(0);
    // 其它东西不受影响：指标词典照常加载、「状态时间线」页签仍在。
    expect(metricDefsCalls.length).toBeGreaterThan(0);
    expect(within(drawer).getByRole('tab', { name: '状态时间线' })).toBeInTheDocument();
  });

  it('still requests the audit endpoint for the S centre under the very same view', async () => {
    // 同一份 view（并集相同、objs_by_dom 相同），只把资源换到 R1 —— 答案必须翻转。
    // 这一对才证明"按中心"生效，而不是"把 audit 一起砍了"。
    const { auditCalls } = wiring({ perm: permsMixed(), dom: 'dom:R1' });
    const user = userEvent.setup();
    await renderPage();
    const drawer = await openDrawer(user);

    expect(await within(drawer).findByText('在线 → 离线')).toBeInTheDocument();
    expect(auditCalls).toHaveLength(1);
    expect(within(drawer).queryByTestId('timeline-audit-no-permission')).not.toBeInTheDocument();
  });
});
