import { http, HttpResponse } from 'msw';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { selectOption } from '@/test/select-option';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsResources from './Resources';

// v1.1 ledger optimisation regressions (R-02/R-03/R-04/R-05/R-06/R-09).
// Assertions land on request params, request bodies and user-visible text.

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const LEDGER_CHECKS_URL = '/api/v1/mechops/ledger-checks';

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_id: number; site_code: string; section_code: string; dom: string; status: string;
  lifecycle_state: string; ip: string; port?: number; protocol: string; vendor: string; model: string;
  serial_no: string; owner_team: string; stake_number: string; last_seen_at: string | null;
  enabled: boolean; created_at: string; updated_at: string;
  collect_target_id?: number; edge_id?: number;
};

function row(over: Partial<Row> = {}): Row {
  return {
    id: 1, resource_code: 'CAM-001', name: '入口摄像机', resource_type: 'camera',
    subtype: 'dome', site_id: 2, site_code: 'G3-YTS', section_code: 'G3', dom: 'dom:G3',
    status: 'unknown', lifecycle_state: 'in_service', ip: '10.0.0.1', protocol: 'onvif',
    vendor: 'V', model: 'M', serial_no: 'SN-1', owner_team: '机电班组', stake_number: 'K12+300',
    last_seen_at: null, enabled: true, created_at: '2026-01-02T00:00:00+08:00',
    updated_at: '2026-01-02T00:00:00+08:00', ...over,
  };
}

const FULL_OBJS = [
  'mechops:resources:list', 'mechops:resources:write', 'mechops:resources:export',
  'mechops:ledger:write', 'mechops:status:manual', 'mechops:collect:write',
];

function permissions(objs = FULL_OBJS) {
  return {
    doms: ['dom:G3'],
    objs,
    menu: [{ key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list', can_read: true, can_write: true }],
  };
}

const ROWS = [
  row({ id: 1, resource_code: 'CAM-001', name: '入口摄像机', status: 'unknown' }), // unbound → 未纳采
  row({ id: 2, resource_code: 'CAM-002', name: '出口摄像机', status: 'online', collect_target_id: 5, edge_id: 22 }),
  row({ id: 3, resource_code: 'CAM-003', name: '广场摄像机', status: 'degraded', collect_target_id: 6, edge_id: 22 }),
];

function baseHandlers(opts: {
  calls?: URLSearchParams[];
  requests?: { method: string; url: string; body?: Record<string, unknown> }[];
  rows?: Row[];
  context?: Record<string, unknown>;
  impact?: Record<string, unknown>;
} = {}) {
  const calls = opts.calls ?? [];
  const requests = opts.requests ?? [];
  const rows = opts.rows ?? ROWS;
  const handlers = [
    http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions())),
    http.get(RESOURCES_URL, ({ request }) => {
      const params = new URL(request.url).searchParams;
      calls.push(params);
      const cs = params.get('collect_state');
      if (cs === 'bound') return HttpResponse.json({ items: rows.filter((r) => r.collect_target_id), total: 2 });
      if (cs === 'failed') return HttpResponse.json({ items: [], total: 0 });
      if (cs === 'unbound') return HttpResponse.json({ items: rows.filter((r) => !r.collect_target_id), total: 1 });
      return HttpResponse.json({ items: rows, total: rows.length });
    }),
    // r44 / P1-02：健康条与六颗 chip 的计数改由**一个** ops-summary 提供
    // （此前是 3 个 `page_size=1` 的列表请求）。数值与上面的 rows 对齐：
    // 3 台里 2 台已纳采（CAM-002 在线 / CAM-003 降级）、1 台未纳采（CAM-001）。
    http.get(`${RESOURCES_URL}/ops-summary`, () => HttpResponse.json({
      total: rows.length, retired: 0, retired_bound: 0,
      collecting: 0, collect_failed: 0, collect_stopped: 0,
      collect_bound: 2, collect_unbound: 1, not_in_fa: 0,
      has_open_order: 0, has_open_alert: 0, warranty_expired: 0,
    })),
    http.get(`${RESOURCES_URL}/completeness`, () => HttpResponse.json({
      total: 161,
      fields: [
        { field: 'serial_no', missing: 161, total: 161, pct: 0 },
        { field: 'owner_team', missing: 0, total: 161, pct: 100 },
      ],
    })),
    http.get(`${RESOURCES_URL}/:id/context`, () => HttpResponse.json(opts.context ?? {
      resource: rows[0],
      fa: [{ id: 11, fa_code: 'FA-VID-01', fa_type: 'video_point', state: 'down' }],
      open_alerts: 2,
      alerts: [],
      open_orders: 1,
      orders: [{ id: 9, order_no: 'MO-9', title: '现场报修', status: 'pending', level_code: 'P3', created_at: '2026-12-16T01:00:00+08:00' }],
      collect: { target_id: 5, edge_id: 22, state: 'failed', enabled: true, last_error: 'tunnel timeout', failure_reason: 'timeout' },
    })),
    http.get(`${RESOURCES_URL}/:id/lifecycle-impact`, () => HttpResponse.json(opts.impact ?? {
      fas: [{ id: 11, fa_code: 'FA-VID-01', state: 'normal', member_count: 2, min_required: 1, will_detach: true }],
      collect_targets: [{ id: 5, target_key: 'mechops-22-2', edge_id: 22, state: 'failed', enabled: true }],
      open_orders: 1,
      open_alerts: 0,
    })),
    http.get('/api/v1/mechops/audit/resource/:id', () => HttpResponse.json({ resource: rows[0], audit: [], status_history: [] })),
    http.get('/api/v1/mechops/metric-defs', () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${RESOURCES_URL}/:id/changes`, () => HttpResponse.json({ items: [], total: 0 })),
    http.patch(`${RESOURCES_URL}/:id/lifecycle`, async ({ request }) => {
      const body = (await request.json()) as Record<string, unknown>;
      requests.push({ method: 'PATCH', url: request.url, body });
      return HttpResponse.json({
        resource: { ...rows[0], lifecycle_state: 'retired', status: 'retired' },
        from: 'in_service', to: 'retired', disabled_targets: 1, detached_fas: ['FA-VID-01'],
      });
    }),
    http.patch(`${RESOURCES_URL}/:id`, async ({ request }) => {
      const body = (await request.json()) as Record<string, unknown>;
      requests.push({ method: 'PATCH', url: request.url, body });
      return HttpResponse.json(rows[0]);
    }),
  ];
  return { handlers, calls, requests, rows };
}

async function renderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('device ledger v1.1: collection strip, quick filters, completeness, drawer context, lifecycle impact, quality', () => {
  it('shows the collection-health strip and turns the quick chip into a collect_state filter', async () => {
    const wiring = baseHandlers();
    server.use(...wiring.handlers);
    const user = userEvent.setup();
    await renderPage();

    expect(await screen.findByText('纳采健康')).toBeInTheDocument();
    // r44 / P1-02：四段是「采集中 / 采集失败 / 未纳采（退役 N）」(+「已停用」仅 >0)。
    // `已纳采 2` 不再是可见按钮 —— 它降级成条上的 title（"= 采集中 + 采集失败"），
    // 因为它只是另两段的和，摆成并列第五段会让人以为它是同级分账。
    expect(screen.getByRole('button', { name: /采集中 0/ })).toBeInTheDocument();
    // 「采集失败 0」在健康条与 chip 上各一个（两处都要能一键筛）→ getAllBy。
    expect(screen.getAllByRole('button', { name: '采集失败 0' }).length).toBeGreaterThanOrEqual(1);
    expect(screen.getByRole('button', { name: /未纳采 1（退役 0）/ })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /已纳采/ })).toBeNull();
    expect(document.querySelector('[title*="已纳采 2"]')).not.toBeNull();
    // 已停用 0 → 整段不渲染（四段里多一个"已停用 0"只会占位置）。
    expect(screen.queryByRole('button', { name: /已停用/ })).toBeNull();

    // 点 chip（不是健康条里那段带括号的）→ 仍然落到 collect_state=unbound。
    await act(async () => { await user.click(screen.getByRole('button', { name: '未纳采 1' })); });
    await waitFor(() => expect(wiring.calls.at(-1)?.get('collect_state')).toBe('unbound'));
  });

  it('opens the completeness card and turns a missing field into a missing= filter', async () => {
    const wiring = baseHandlers();
    server.use(...wiring.handlers);
    const user = userEvent.setup();
    await renderPage();
    await screen.findByText('入口摄像机');

    await act(async () => { await user.click(screen.getByRole('button', { name: /台账完整度/ })); });
    expect(await screen.findByText(/完整率 0.0% · 缺 161 台/)).toBeInTheDocument();
    await act(async () => { await user.click(screen.getAllByRole('button', { name: '筛选缺失' })[0]); });
    await waitFor(() => expect(wiring.calls.at(-1)?.get('missing')).toBe('serial_no'));
    expect(await screen.findByText(/缺少：序列号/)).toBeInTheDocument();
  });

  it('renders the 360° drawer context with deep links to FA, alerts and orders', async () => {
    server.use(...baseHandlers().handlers);
    const user = userEvent.setup();
    await renderPage();
    await screen.findByText('入口摄像机');

    await act(async () => { await user.click(screen.getByRole('button', { name: '入口摄像机' })); });
    expect(await screen.findByRole('link', { name: /FA-VID-01/ })).toHaveAttribute('href', '/mechops/functional-assets/11');
    const alertLink = screen.getByRole('link', { name: '2' });
    expect(alertLink).toHaveAttribute('href', '/mechops/alerts?resource_id=1');
    const orderLink = screen.getByRole('link', { name: '1' });
    expect(orderLink).toHaveAttribute('href', '/mechops/orders?resource_id=1');

    await act(async () => { await user.click(screen.getByRole('tab', { name: '资产信息' })); });
    expect(await screen.findByText(/采集失败原因/)).toBeInTheDocument();
    expect(screen.getByText(/timeout · tunnel timeout/)).toBeInTheDocument();
  });

  it('previews retire impact and reports stop/detach side effects after retiring', async () => {
    const wiring = baseHandlers();
    server.use(...wiring.handlers);
    const user = userEvent.setup();
    await renderPage();
    await screen.findByText('入口摄像机');

    await act(async () => { await user.click(screen.getByRole('button', { name: '变更生命周期 CAM-001' })); });
    await screen.findByText('生命周期 · CAM-001');
    await selectOption(screen.getByRole('combobox', { name: '目标生命周期' }), '已退役');

    expect(await screen.findByText(/退役影响预检/)).toBeInTheDocument();
    expect(await screen.findByText(/FA-VID-01/)).toBeInTheDocument();
    expect(screen.getByText(/采集目标：1 个启用中，将自动停用/)).toBeInTheDocument();

    await act(async () => { await user.type(screen.getByRole('textbox', { name: /变更原因/ }), '已拆除报废'); });
    await act(async () => { await user.click(screen.getByRole('button', { name: '确认变更' })); });
    expect(await screen.findByText(/已停用 1 个采集目标/)).toBeInTheDocument();
    expect(screen.getByText(/已移出功能体：FA-VID-01/)).toBeInTheDocument();
  });

  it('sends clear_fields when an edit form empties a previously filled field', async () => {
    const wiring = baseHandlers();
    server.use(...wiring.handlers);
    const user = userEvent.setup();
    await renderPage();
    await screen.findByText('入口摄像机');

    await act(async () => { await user.click(screen.getAllByRole('button', { name: '编辑资产' })[0]); });
    const modelInput = await screen.findByLabelText('型号');
    await act(async () => { await user.clear(modelInput); });
    await act(async () => { await user.click(screen.getByRole('button', { name: '保存' })); });

    await waitFor(() => expect(screen.getByText(/已保存/)).toBeInTheDocument());
    const patch = wiring.requests.find((r) => r.method === 'PATCH');
    expect(patch?.body?.clear_fields).toEqual(['model']);
  });

  it('shows coverage + asset identity in ledger quality and sends create_order for a wrong item', async () => {
    const requests: { method: string; url: string; body?: Record<string, unknown> }[] = [];
    const wiring = baseHandlers({ requests });
    const check = {
      id: 31, check_code: 'LC-V11', period: '2026-Q4', random_seed: 7, state: 'draft',
      created_at: '2026-12-16T10:00:00+08:00',
    };
    const item = {
      id: 901, check_id: 31, resource_id: 1, resource_code: 'CAM-001', resource_name: '入口摄像机',
      site_code: 'G3-YTS', stratum: 'camera|G3', result: 'pending', error_type: '', note: '',
    };
    let judged = false;
    server.use(
      ...wiring.handlers,
      http.get(LEDGER_CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${LEDGER_CHECKS_URL}/:id`, () => HttpResponse.json({
        check,
        items: [judged ? { ...item, result: 'wrong', error_type: 'field_wrong', order_id: 77 } : item],
        accuracy: judged
          ? { correct: 0, wrong: 1, pending: 0, decided: 1, accuracy: 0, accuracy_set: true }
          : { correct: 0, wrong: 0, pending: 1, decided: 0, accuracy: 0, accuracy_set: false },
      })),
      http.patch(`${LEDGER_CHECKS_URL}/:id/items/:itemId`, async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>;
        requests.push({ method: 'PATCH', url: request.url, body });
        judged = true;
        return HttpResponse.json({ ...item, result: 'wrong', error_type: 'field_wrong', order_id: 77 });
      }),
    );
    const user = userEvent.setup();
    await renderPage();
    await screen.findByText('入口摄像机');

    await act(async () => { await user.click(screen.getByRole('button', { name: /台账质量/ })); });
    await act(async () => { await user.click(await screen.findByRole('button', { name: '查看抽检单 LC-V11' })); });

    expect(await screen.findByText(/判定率：已判定 0\/1（0.0%）/)).toBeInTheDocument();
    expect(screen.getByText(/CAM-001 · 入口摄像机/)).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByRole('button', { name: /判为错误 项#901/ })); });
    await selectOption(screen.getByRole('combobox', { name: '错误类型' }), '字段错误（IP/序列号/型号）');
    await act(async () => { await user.click(screen.getByRole('checkbox', { name: '同时创建整改工单' })); });
    await act(async () => { await user.click(screen.getByRole('button', { name: '保存判定' })); });

    await waitFor(() => expect(requests.length).toBe(1));
    expect(requests[0].body?.create_order).toBe(true);
    expect(await screen.findByText(/已保存判定并创建整改工单 #77/)).toBeInTheDocument();
  });
});
