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

// r41 设备台账改造：鉴权导出 / 权限门控 / 生命周期退役 / 详情抽屉与变更登记 /
// 台账质量抽检 / 列设置 / 排序 / 已退役与生命周期筛选。
//
// 断言落在请求参数、请求体与用户可见文本上，不绑 className。

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const LEDGER_CHECKS_URL = '/api/v1/mechops/ledger-checks';

const TYPES = [{
  id: 7, name: 'tunnel_device', display_name_zh: '隧道机电', display_name_en: 'Tunnel Device',
  category: 'field_device', icon_key: 'tunnel', status_source: 'edge_sample', spec_schema_json: '{}',
  subtype_defs_json: '["ventilation","lighting"]', builtin: true, enabled: true, sort_order: 70,
}];

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_id: number; site_code: string; section_code: string; dom: string; status: string;
  lifecycle_state: string; ip: string; port?: number; vendor: string; model: string;
  serial_no: string; owner_team: string; stake_number: string; warranty_until?: string;
  install_date?: string; manufacturer?: string; maintenance_vendor?: string;
  last_seen_at: string | null; enabled: boolean; created_at: string; updated_at: string;
};

function row(over: Partial<Row> = {}): Row {
  return {
    id: 1, resource_code: 'TD-G3-001', name: '射流风机 1#', resource_type: 'tunnel_device',
    subtype: 'ventilation', site_id: 2, site_code: 'G3-YTS', section_code: 'G3', dom: 'dom:G3',
    status: 'online', lifecycle_state: 'in_service', ip: '10.0.0.1', vendor: 'V',
    model: 'M', serial_no: 'SN-1', owner_team: '机电班组', stake_number: 'K12+300',
    warranty_until: '2029-01-02T00:00:00+08:00', install_date: '2026-01-02T00:00:00+08:00',
    last_seen_at: null, enabled: true, created_at: '2026-01-02T00:00:00+08:00',
    updated_at: '2026-01-02T00:00:00+08:00', ...over,
  };
}

function permissions(objs: string[]) {
  return {
    doms: ['dom:G3'],
    objs,
    menu: [{ key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list', can_read: true, can_write: objs.includes('mechops:resources:write') }],
  };
}

const FULL_OBJS = [
  'mechops:resources:list', 'mechops:resources:write', 'mechops:resources:export',
  'mechops:ledger:write', 'mechops:status:manual',
];

function wiring(opts: {
  rows?: Row[];
  objs?: string[];
  onPatch?: (url: string, body: Record<string, unknown>) => Response | undefined;
} = {}) {
  const rows = opts.rows ?? [row()];
  const calls: URLSearchParams[] = [];
  const requests: { method: string; url: string; body?: Record<string, unknown> }[] = [];
  server.use(
    http.get(TYPES_URL, () => HttpResponse.json({ items: TYPES, total: 1 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(opts.objs ?? FULL_OBJS))),
    http.get(RESOURCES_URL, ({ request }) => {
      calls.push(new URL(request.url).searchParams);
      return HttpResponse.json({ items: rows, total: rows.length });
    }),
    http.get('/api/v1/mechops/audit/resource/:id', () => HttpResponse.json({
      resource: rows[0], audit: [], status_history: [],
    })),
    http.get('/api/v1/mechops/metric-defs', () => HttpResponse.json({ items: [], total: 0 })),
    http.get('/api/v1/mechops/resources/:id/changes', () => HttpResponse.json({ items: [], total: 0 })),
    http.patch('/api/v1/mechops/resources/:id', async ({ request }) => {
      const body = (await request.json()) as Record<string, unknown>;
      requests.push({ method: 'PATCH', url: request.url, body });
      return HttpResponse.json(rows[0]);
    }),
  );
  return { rows, calls, requests };
}

async function renderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
  // jsdom has no object URL support; the export path only needs them to exist.
  URL.createObjectURL = vi.fn(() => 'blob:mock');
  URL.revokeObjectURL = vi.fn();
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('device ledger r41: export, permissions, lifecycle, drawer, quality', () => {
  it('downloads the filtered CSV with the bearer token instead of navigating', async () => {
    const { calls } = wiring();
    let exportAuth: string | null = null;
    let exportUrl = '';
    server.use(http.get(`${RESOURCES_URL}/export`, ({ request }) => {
      exportAuth = request.headers.get('authorization');
      exportUrl = request.url;
      return new HttpResponse('\ufeffresource_code,name\nTD-G3-001,射流风机 1#\n', {
        status: 200,
        headers: {
          'Content-Type': 'text/csv; charset=utf-8',
          'Content-Disposition': 'attachment; filename="mechops-resources.csv"',
        },
      });
    }));
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});

    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '导出 CSV' })); });

    await waitFor(() => expect(exportAuth).toBe('Bearer test-token'));
    expect(clickSpy).toHaveBeenCalledTimes(1);
    expect(URL.createObjectURL).toHaveBeenCalledTimes(1);
    expect(new URL(exportUrl).searchParams.get('page')).toBeNull();
    expect(calls.length).toBeGreaterThan(0);
  });

  it('hides write and export affordances for a read-only role and shows the read-only note', async () => {
    wiring({ objs: ['mechops:resources:list'] });

    await renderPage();
    expect(await screen.findByText(/只读视图/)).toBeInTheDocument();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    expect(screen.queryByRole('button', { name: '导出 CSV' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '批量导入' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '新增资产' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '编辑资产' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '变更生命周期 TD-G3-001' })).not.toBeInTheDocument();
    // 操作列整列收起。
    expect(screen.queryByRole('columnheader', { name: '操作' })).not.toBeInTheDocument();
    // 只读角色仍然可以看台账质量（读键与台账同域）。
    expect(screen.getByRole('button', { name: /台账质量/ })).toBeInTheDocument();
  });

  it('retires through the lifecycle endpoint with a required reason (no DELETE)', async () => {
    const { calls } = wiring();
    const lifecycleBodies: Record<string, unknown>[] = [];
    server.use(http.patch('/api/v1/mechops/resources/:id/lifecycle', async ({ request }) => {
      const body = (await request.json()) as Record<string, unknown>;
      lifecycleBodies.push(body);
      const state = String(body.lifecycle_state);
      return HttpResponse.json({
        resource: row({ lifecycle_state: state, status: state === 'retired' ? 'retired' : 'online' }),
        from: 'in_service', to: state,
      });
    }));

    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '变更生命周期 TD-G3-001' })); });
    expect(await screen.findByText('生命周期 · TD-G3-001')).toBeInTheDocument();

    await selectOption(screen.getByRole('combobox', { name: '目标生命周期' }), '已退役');
    // 不填原因直接提交：前端拦住，不发请求。
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '确认变更' })); });
    expect(await screen.findByText(/退役必须填写原因/)).toBeInTheDocument();
    expect(lifecycleBodies).toHaveLength(0);

    await act(async () => {
      await userEvent.type(screen.getByRole('textbox', { name: /变更原因/ }), '已拆除报废');
    });
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '确认变更' })); });

    await waitFor(() => expect(lifecycleBodies).toHaveLength(1));
    expect(lifecycleBodies[0]).toEqual({ lifecycle_state: 'retired', reason: '已拆除报废' });
    expect(await screen.findByText(/已将 TD-G3-001 的生命周期从「在役」改为「已退役」/)).toBeInTheDocument();
    // 列表重新拉取以反映退役后的行（仍在台账里，不是软删消失）。
    await waitFor(() => expect(calls.length).toBeGreaterThan(1));
  });

  it('opens the detail drawer on the right, records a change and shows warranty fields', async () => {
    wiring();
    const changeBodies: Record<string, unknown>[] = [];
    let changeList: Record<string, unknown>[] = [];
    server.use(
      http.get('/api/v1/mechops/resources/:id/changes', () => HttpResponse.json({ items: changeList, total: changeList.length })),
      http.post('/api/v1/mechops/resources/:id/changes', async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>;
        changeBodies.push(body);
        changeList = [{
          id: 9, change_code: 'AC-9', change_type: body.change_type, old_resource_id: 1,
          reason: body.reason, verification_state: 'pending', occurred_at: '2026-12-16T10:00:00+08:00',
        }];
        return HttpResponse.json(changeList[0]);
      }),
      http.get('/api/v1/mechops/resources/:id', () => HttpResponse.json(row())),
    );

    await renderPage();
    await act(async () => { await userEvent.click(await screen.findByRole('button', { name: '射流风机 1#' })); });

    expect(await screen.findByText('资源时间线')).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: '变更记录' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: '资产信息' })).toBeInTheDocument();

    await act(async () => { await userEvent.click(screen.getByRole('tab', { name: '变更记录' })); });
    expect(await screen.findByText('尚无变更记录。')).toBeInTheDocument();
    await act(async () => {
      await userEvent.type(screen.getByLabelText('原因'), '调整采集参数');
    });
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '登记变更' })); });

    await waitFor(() => expect(changeBodies).toHaveLength(1));
    expect(changeBodies[0]).toMatchObject({ change_type: 'reconfig', reason: '调整采集参数' });
    expect(await screen.findByText('AC-9')).toBeInTheDocument();

    await act(async () => { await userEvent.click(screen.getByRole('tab', { name: '资产信息' })); });
    expect(await screen.findByText('质保到期')).toBeInTheDocument();
    expect(screen.getByText('2029-01-02')).toBeInTheDocument();
    expect(screen.getByText('2026-01-02')).toBeInTheDocument();
  });

  it('supports the retired status filter, lifecycle filter and header sorting', async () => {
    const { calls } = wiring({ rows: [row({ lifecycle_state: 'retired', status: 'retired' })] });

    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    await selectOption(screen.getByRole('combobox', { name: '状态' }), '已退役');
    await waitFor(() => expect(calls.at(-1)?.get('status')).toBe('retired'));

    await selectOption(screen.getByRole('combobox', { name: '生命周期' }), '检修中');
    await waitFor(() => expect(calls.at(-1)?.get('lifecycle_state')).toBe('maintenance'));

    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '按名称排序' })); });
    await waitFor(() => expect(calls.at(-1)?.get('sort_by')).toBe('name'));
    expect(calls.at(-1)?.get('order')).toBe('asc');
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '按名称排序' })); });
    await waitFor(() => expect(calls.at(-1)?.get('order')).toBe('desc'));
  });

  it('lets the operator hide a column in the column settings dialog', async () => {
    wiring();
    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();
    expect(screen.getAllByRole('columnheader').map((h) => h.textContent)).toContain('生命周期');

    await act(async () => { await userEvent.click(screen.getByRole('button', { name: /列设置/ })); });
    const box = await screen.findByRole('checkbox', { name: '生命周期' });
    await act(async () => { await userEvent.click(box); });
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '完成' })); });

    await waitFor(() => expect(screen.getAllByRole('columnheader').map((h) => h.textContent)).not.toContain('生命周期'));
    expect(localStorage.getItem('ongrid-mechops-ledger-columns') ?? '').not.toContain('lifecycle');
  });

  it('embeds ledger quality checks: list → detail → judge an item → submit', async () => {
    wiring();
    let itemResult = 'pending';
    let checkState = 'draft';
    const itemPatches: Record<string, unknown>[] = [];
    let submitted = 0;
    server.use(
      http.get(LEDGER_CHECKS_URL, () => HttpResponse.json({
        items: [{ id: 3, check_code: 'LC-2026-Q4-7', period: '2026-Q4', random_seed: 7, state: checkState, created_at: '2026-12-16T09:00:00+08:00' }],
        total: 1,
      })),
      http.get(`${LEDGER_CHECKS_URL}/3`, () => HttpResponse.json({
        check: { id: 3, check_code: 'LC-2026-Q4-7', period: '2026-Q4', random_seed: 7, state: checkState },
        items: [{ id: 501, check_id: 3, resource_id: 1, stratum: 'tunnel_device|G3', result: itemResult, error_type: '', note: '' }],
        accuracy: { correct: itemResult === 'correct' ? 1 : 0, wrong: 0, pending: itemResult === 'pending' ? 1 : 0, decided: itemResult === 'pending' ? 0 : 1, accuracy: 100, accuracy_set: itemResult !== 'pending' },
      })),
      http.patch(`${LEDGER_CHECKS_URL}/3/items/501`, async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>;
        itemPatches.push(body);
        itemResult = String(body.result);
        return HttpResponse.json({ id: 501, check_id: 3, resource_id: 1, stratum: 'tunnel_device|G3', result: itemResult, error_type: '', note: '' });
      }),
      http.post(`${LEDGER_CHECKS_URL}/3/submit`, () => {
        submitted += 1;
        checkState = 'submitted';
        return HttpResponse.json({
          check: { id: 3, check_code: 'LC-2026-Q4-7', period: '2026-Q4', random_seed: 7, state: checkState, submitted_at: '2026-12-16T10:00:00+08:00' },
          items: [{ id: 501, check_id: 3, resource_id: 1, stratum: 'tunnel_device|G3', result: 'correct', error_type: '', note: '' }],
          accuracy: { correct: 1, wrong: 0, pending: 0, decided: 1, accuracy: 100, accuracy_set: true },
        });
      }),
    );

    await renderPage();
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();

    await act(async () => { await userEvent.click(screen.getByRole('button', { name: /台账质量/ })); });
    expect(await screen.findByText('台账质量抽检')).toBeInTheDocument();
    const openCheck = await screen.findByRole('button', { name: '查看抽检单 LC-2026-Q4-7' });
    await act(async () => { await userEvent.click(openCheck); });

    const judgeBtn = await screen.findByRole('button', { name: '判为正确 项#501' });
    await act(async () => { await userEvent.click(judgeBtn); });
    await waitFor(() => expect(itemPatches).toHaveLength(1));
    expect(itemPatches[0]).toEqual({ result: 'correct' });

    await waitFor(() => expect(screen.getByText('100.00%')).toBeInTheDocument());
    await act(async () => { await userEvent.click(screen.getByRole('button', { name: '提交抽检单' })); });
    // 提交需二次确认。
    const confirm = await screen.findByRole('button', { name: '确认' });
    await act(async () => { await userEvent.click(confirm); });
    await waitFor(() => expect(submitted).toBe(1));
    expect(await screen.findByText(/状态：已提交/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '提交抽检单' })).not.toBeInTheDocument();
  });
});
