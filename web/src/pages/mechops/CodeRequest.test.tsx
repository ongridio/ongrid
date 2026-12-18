import { http, HttpResponse } from 'msw';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { selectOption } from '@/test/select-option';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import { setLocale } from '@/i18n/locale';
import MeChopsResources from './Resources';

// ---------------------------------------------------------------------------
// FR-109 前端（T-68）：页签、申请单全链路、字典版本、查询导出、台账 pending 守卫
//
// 断言落在**用户可见文本**与**真实请求**（方法 / 路径 / 请求体）上，不绑 className：
// className 在换主题后失效，也证明不了后端实际收到了什么。
//
// 权限一律通过 /permissions/me 的 objs 控制（方案 A 的键面）：
//
//	S    resources:list + resources:write + resources:export
//	A    + types:write + types:list（能审批、能维护字典）
//	V    只有 list 键（能看、不能写、不能导出）
// ---------------------------------------------------------------------------

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const SITES_URL = '/api/v1/mechops/sites';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const CODE_REQUESTS_URL = '/api/v1/mechops/code-requests';
const CODE_DICT_URL = '/api/v1/mechops/code-dict/versions';
const CODE_QUERY_URL = '/api/v1/mechops/code-query';

const S_OBJS = ['mechops:resources:list', 'mechops:resources:write', 'mechops:resources:export', 'mechops:types:list'];
const A_OBJS = [...S_OBJS, 'mechops:types:write'];
const V_OBJS = ['mechops:resources:list', 'mechops:types:list'];

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_id: number; site_code: string; section_code: string; dom: string; status: string;
  lifecycle_state: string; ip: string; vendor: string; model: string; serial_no: string;
  owner_team: string; stake_number: string; last_seen_at: string | null; enabled: boolean;
  created_at: string; updated_at: string; code_state?: string; std_status?: string;
  legacy_code?: string; equip_name_code?: string; equip_position_code?: string; equip_position?: string;
};

function resourceRow(over: Partial<Row> = {}): Row {
  return {
    id: 1, resource_code: 'XT5-SB010-ST-T01-0001', name: '射流风机 1#', resource_type: 'tunnel_device',
    subtype: 'ventilation', site_id: 2, site_code: 'G3-YTS', section_code: 'G3', dom: 'dom:G3',
    status: 'online', lifecycle_state: 'in_service', ip: '10.0.0.1', vendor: 'V', model: 'M',
    serial_no: 'SN-1', owner_team: '机电班组', stake_number: 'K12+300', last_seen_at: null,
    enabled: true, created_at: '2026-01-02T00:00:00+08:00', updated_at: '2026-01-02T00:00:00+08:00',
    code_state: 'approved', std_status: '1', ...over,
  };
}

type Req = {
  id: number; request_no: string; applicant_id: number; applicant: string; sys_org: string; dom: string;
  system_code: string; equ_code: string; equ_name: string; equ_position_code: string; qty: number;
  purpose: string; status: string; approver: string; approver_id?: number; reject_reason: string;
  submitted_at?: string; approved_at?: string;
  assigned_codes_json: string; assigned_resource_ids_json: string;
  created_at: string; updated_at: string;
  overdue: boolean; assigned_codes: string[]; assigned_resource_ids?: number[];
  pending_drafts?: number; allowed_next: string[];
};

function reqRow(over: Partial<Req> = {}): Req {
  return {
    id: 1, request_no: 'CR-20261217-0001', applicant_id: 200, applicant: 's@example.com',
    sys_org: 'dom:G3', dom: 'dom:G3', system_code: 'XT5', equ_code: 'SB010',
    equ_name: '射流风机', equ_position_code: 'ST-T01', qty: 2, purpose: '隧道通风扩容',
    status: 'draft', approver: '', reject_reason: '', assigned_codes_json: '[]',
    assigned_resource_ids_json: '[]', created_at: '2026-12-17T08:00:00+08:00',
    updated_at: '2026-12-17T08:00:00+08:00', overdue: false, assigned_codes: [],
    assigned_resource_ids: [], pending_drafts: 0, allowed_next: ['submitted', 'cancelled'], ...over,
  };
}

const VERSIONS = {
  items: [
    { id: 1, dict_type: 'equ_name', version: 'v1', added_codes_json: '[{"code":"SB010","name":"射流风机"},{"code":"SB020","name":"高清摄像机"}]', effective_at: '2026-12-01T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: '附录 A 基线', created_at: '2026-12-01T00:00:00+08:00', updated_at: '2026-12-01T00:00:00+08:00' },
    { id: 2, dict_type: 'equ_position', version: 'v1', added_codes_json: '[{"code":"ST-T01","name":"蜀山隧道"},{"code":"ST-T02","name":"大阳垾隧道"}]', effective_at: '2026-12-01T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: '附录 B 基线', created_at: '2026-12-01T00:00:00+08:00', updated_at: '2026-12-01T00:00:00+08:00' },
  ],
  total: 2,
};

function permissions(objs: string[], centres: Centres = {}) {
  return {
    doms: centres.doms ?? ['dom:G3'],
    objs,
    // roles 只在显式给了才出现（缺省 = 老后端/off 档的响应形状）。
    ...(centres.roles ? { roles: centres.roles } : {}),
    menu: [
      { key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list', can_read: true, can_write: objs.includes('mechops:resources:write') },
    ],
  };
}

/** Centres 是 /permissions/me 里与"我能落哪些中心"有关的两条字段。 */
type Centres = { doms?: string[]; roles?: Record<string, string> };

type Wiring = {
  rows?: Row[];
  requests?: Req[];
  objs?: string[];
  centres?: Centres;
  /** sites：超管回落路径（权限面问不出中心时，表单从站点 dom 列取候选）。 */
  sites?: { dom: string }[];
  email?: string;
  onPost?: (url: string, body: Record<string, unknown>) => Response | undefined;
  onPatch?: (url: string, body: Record<string, unknown>) => Response | undefined;
};

function wiring(opts: Wiring = {}) {
  const rows = opts.rows ?? [resourceRow()];
  const requests = opts.requests ?? [reqRow()];
  const sites = opts.sites ?? [];
  const siteCalls: URLSearchParams[] = [];
  const posts: { url: string; body: Record<string, unknown> }[] = [];
  const patches: { url: string; body: Record<string, unknown> }[] = [];
  const codeCalls: URLSearchParams[] = [];
  const exportCalls: URLSearchParams[] = [];

  server.use(
    http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get(SITES_URL, ({ request }) => {
      siteCalls.push(new URL(request.url).searchParams);
      return HttpResponse.json({ items: sites, total: sites.length });
    }),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(opts.objs ?? S_OBJS, opts.centres))),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: rows, total: rows.length })),
    http.get(`${RESOURCES_URL}/:id/changes`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get('/api/v1/mechops/audit/resource/:id', ({ request }) => {
      const id = Number(new URL(request.url).pathname.split('/').pop());
      const row = rows.find((r) => r.id === id) ?? rows[0];
      return HttpResponse.json({ resource: row, audit: [], status_history: [] });
    }),
    http.get('/api/v1/mechops/metric-defs', () => HttpResponse.json({ items: [], total: 0 })),
    // 详情抽屉会读跨模块上下文；生命周期面板在选中「已退役」时读影响预检。
    // 两个都给默认空响应（否则 MSW 会把未拦截的请求打成 red herring 噪音）。
    http.get(`${RESOURCES_URL}/:id/context`, () => HttpResponse.json({ fa: [], open_alerts: 0, open_orders: 0 })),
    http.get(`${RESOURCES_URL}/:id/lifecycle-impact`, () => HttpResponse.json({
      collect_targets: [], fas: [], open_orders: 0, open_alerts: 0,
    })),
    http.get('/api/v1/mechops/resources/ops-summary', () => HttpResponse.json({}, { status: 404 })),
    http.get(`${CODE_REQUESTS_URL}/:id`, ({ request }) => {
      const id = Number(new URL(request.url).pathname.split('/').pop());
      const found = requests.find((r) => r.id === id) ?? requests[0];
      return HttpResponse.json(found);
    }),
    http.get(CODE_REQUESTS_URL, ({ request }) => {
      const q = new URL(request.url).searchParams;
      codeCalls.push(q);
      const status = q.get('status');
      const items = status ? requests.filter((r) => r.status === status) : requests;
      return HttpResponse.json({ items, total: items.length });
    }),
    http.get(CODE_DICT_URL, () => HttpResponse.json(VERSIONS)),
    http.get(CODE_QUERY_URL, ({ request }) => {
      const q = new URL(request.url).searchParams;
      codeCalls.push(q);
      const kw = q.get('keyword') ?? '';
      const hit = rows.find((r) => r.resource_code.includes(kw));
      return HttpResponse.json({
        items: hit
          ? [{
            code: hit.resource_code, format_ok: true, exists: true, legacy_matched: false,
            resource_id: hit.id, name: hit.name, type_code: hit.resource_type, dom: hit.dom,
            lifecycle_state: hit.lifecycle_state, code_state: hit.code_state, site_name: '云台山隧道',
            std_status: hit.std_status,
          }]
          : [{
            code: kw, format_ok: false, exists: false, legacy_matched: false, name: '—',
            type_code: '—', dom: '—', lifecycle_state: '', code_state: '', site_name: '—', std_status: '',
          }],
        total: 1,
      });
    }),
    http.get(`${CODE_QUERY_URL}/export`, ({ request }) => {
      exportCalls.push(new URL(request.url).searchParams);
      return new HttpResponse('\ufeffcode,exists\nXT5-SB010-ST-T01-0001,true\n', {
        status: 200,
        headers: { 'Content-Type': 'text/csv; charset=utf-8', 'Content-Disposition': 'attachment; filename="mechops-code-query.csv"' },
      });
    }),
    http.post(CODE_REQUESTS_URL, async ({ request }) => {
      const body = (await request.json()) as Record<string, unknown>;
      posts.push({ url: request.url, body });
      const custom = opts.onPost?.(request.url, body);
      if (custom) return custom;
      return HttpResponse.json(reqRow({
        id: 9, request_no: 'CR-20261217-0009', status: 'draft',
        system_code: String(body.system_code), equ_code: String(body.equ_code),
        equ_name: String(body.equ_name ?? ''), equ_position_code: String(body.equ_position_code),
        qty: Number(body.qty ?? 1), purpose: String(body.purpose ?? ''),
      }), { status: 201 });
    }),
    http.post(`${CODE_REQUESTS_URL}/:id/:action`, async ({ request, params }) => {
      const body = ((await request.json().catch(() => ({}))) ?? {}) as Record<string, unknown>;
      posts.push({ url: request.url, body });
      const custom = opts.onPost?.(request.url, body);
      if (custom) return custom;
      const id = Number(params.id);
      const base = requests.find((r) => r.id === id) ?? requests[0];
      const action = String(params.action);
      if (action === 'approve') {
        return HttpResponse.json(reqRow({
          ...base, status: 'approved', approver: 'admin', overdue: false,
          assigned_codes: ['XT5-SB010-ST-T01-0001', 'XT5-SB010-ST-T01-0002'],
          assigned_resource_ids: [101, 102], allowed_next: [], pending_drafts: 0,
        }));
      }
      if (action === 'reject') {
        return HttpResponse.json(reqRow({
          ...base, status: 'rejected', reject_reason: String(body.reason ?? ''), allowed_next: ['submitted', 'cancelled'],
        }));
      }
      if (action === 'submit') {
        return HttpResponse.json(reqRow({
          ...base, status: 'submitted', pending_drafts: base.qty, allowed_next: ['approved', 'rejected', 'cancelled'],
        }));
      }
      return HttpResponse.json(reqRow({ ...base, status: 'cancelled', allowed_next: [] }));
    }),
    http.patch(`${CODE_REQUESTS_URL}/:id`, async ({ request, params }) => {
      const body = (await request.json()) as Record<string, unknown>;
      patches.push({ url: request.url, body });
      const custom = opts.onPatch?.(request.url, body);
      if (custom) return custom;
      const base = requests.find((r) => r.id === Number(params.id)) ?? requests[0];
      return HttpResponse.json({ ...base, ...body } as Req);
    }),
    http.post(CODE_DICT_URL, async ({ request }) => {
      const body = (await request.json()) as Record<string, unknown>;
      posts.push({ url: request.url, body });
      const custom = opts.onPost?.(request.url, body);
      if (custom) return custom;
      return HttpResponse.json({
        id: 3, dict_type: String(body.dict_type), version: 'v2',
        added_codes_json: JSON.stringify(body.added_codes ?? []),
        effective_at: '2026-12-17T00:00:00+08:00', owner_id: 1, owner: 'admin',
        remark: String(body.remark ?? ''), created_at: '2026-12-17T00:00:00+08:00',
        updated_at: '2026-12-17T00:00:00+08:00',
      }, { status: 201 });
    }),
  );
  return { rows, requests, posts, patches, codeCalls, exportCalls, siteCalls };
}

async function renderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

/** openCodeTab 切到「编码申请与审批」页签（面板在这一刻才挂载）。 */
async function openCodeTab(user: ReturnType<typeof userEvent.setup>) {
  const tab = await screen.findByTestId('resource-tab-code');
  await act(async () => { await user.click(tab); });
  await screen.findByTestId('code-request-panel');
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
  URL.createObjectURL = vi.fn(() => 'blob:mock');
  URL.revokeObjectURL = vi.fn();
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('FR-109 页签与申请单列表', () => {
  it('keeps the ledger tab mounted by default and only loads code requests after switching tab', async () => {
    const { codeCalls } = wiring();
    const user = userEvent.setup();
    await renderPage();

    // 台账页签是默认页：既有列表照常渲染，编码申请面板**还没挂载**（零请求）。
    expect(await screen.findByText('射流风机 1#')).toBeInTheDocument();
    expect(screen.queryByTestId('code-request-panel')).not.toBeInTheDocument();
    expect(codeCalls).toHaveLength(0);

    await openCodeTab(user);
    await waitFor(() => expect(codeCalls.some((q) => q.get('page') === '1')).toBe(true));
    expect(await screen.findByText('CR-20261217-0001')).toBeInTheDocument();
  });

  it('filters by status with the Select (query carries status=submitted)', async () => {
    const { codeCalls } = wiring({ requests: [reqRow(), reqRow({ id: 2, request_no: 'CR-20261217-0002', status: 'submitted', allowed_next: ['approved', 'rejected', 'cancelled'] })] });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);
    await screen.findByText('CR-20261217-0002');

    const panel = screen.getByTestId('code-request-panel');
    await selectOption(within(panel).getByRole('combobox', { name: '状态' }), '待审批');
    await waitFor(() => expect(codeCalls.some((q) => q.get('status') === 'submitted')).toBe(true));
  });

  it('localizes the overdue badge in English on the list and in the detail (one shared pair)', async () => {
    // QA Round 1 / D-1：详情里的徽标曾写成 tr(zh, zh)，英文界面下永远是中文。
    // 这条把「列表与详情同源」钉住：两处都用 codeRequestText 的同一对文案。
    wiring({
      requests: [reqRow({
        status: 'submitted', overdue: true,
        allowed_next: ['approved', 'rejected', 'cancelled'],
      })],
    });
    const user = userEvent.setup();
    await renderPage();
    act(() => { setLocale('en-US'); });
    await openCodeTab(user);

    expect(await screen.findByTestId('code-request-overdue')).toHaveTextContent('Approval overdue (draft Q70)');
    await act(async () => { await user.click(screen.getByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    expect(within(detail).getByTestId('code-request-overdue-detail'))
      .toHaveTextContent('Approval overdue (draft Q70)');
  });

  it('shows the overdue chip for a submitted request flagged overdue (draft Q70)', async () => {
    wiring({
      requests: [reqRow({
        status: 'submitted', overdue: true, submitted_at: '2026-12-01T00:00:00+08:00',
        allowed_next: ['approved', 'rejected', 'cancelled'],
      })],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);
    const badge = await screen.findByTestId('code-request-overdue');
    expect(badge).toHaveTextContent('待审批超时（建议稿 Q70）');
  });
});

describe('FR-109 申请单全链路（S 建单 → 提交 → A 审批赋码）', () => {
  it('creates a draft request from the form and sends the province code三段', async () => {
    const { posts } = wiring();
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    // 表单三个下拉都来自字典（系统码是闭集）。
    expect(await screen.findByTestId('code-request-drawer')).toBeInTheDocument();
    await selectOption(screen.getByRole('combobox', { name: '系统码' }), 'XT5 · 隧道机电');
    await selectOption(screen.getByRole('combobox', { name: '设备名称码' }), 'SB010 · 射流风机');
    await selectOption(screen.getByRole('combobox', { name: '安装位置码' }), 'ST-T01 · 蜀山隧道');
    const qty = screen.getByTestId('code-request-field-qty');
    await act(async () => { await user.clear(qty); await user.type(qty, '3'); });
    await act(async () => { await user.type(screen.getByTestId('code-request-field-purpose'), '扩容'); });

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });

    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].url).toContain('/code-requests');
    expect(posts[0].body).toMatchObject({
      system_code: 'XT5', equ_code: 'SB010', equ_name: '射流风机',
      equ_position_code: 'ST-T01', qty: 3, purpose: '扩容',
    });
    // 保存后直接开详情（新单号来自响应）。
    const detail = await screen.findByTestId('code-request-detail');
    // 单号在抽屉里出现两次（标题 + 字段行），所以用 getAllByText。
    expect(within(detail).getAllByText(/CR-20261217-0009/).length).toBeGreaterThan(0);
  });

  it('submits a draft: POST /submit, status becomes 待审批 and drafts are reported', async () => {
    const { posts } = wiring({ requests: [reqRow({ qty: 2 })] });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    await act(async () => { await user.click(within(detail).getByTestId('code-request-send')); });

    await waitFor(() => expect(posts.some((p) => p.url.endsWith('/code-requests/1/submit'))).toBe(true));
    // 提交后：状态徽标变「待审批」，并给出待赋码草稿提示（守卫的另一种说法）。
    expect(await within(detail).findByText('待审批')).toBeInTheDocument();
    expect(within(detail).getByText(/待赋码草稿 2 条/)).toBeInTheDocument();
  });

  it('approves a submitted request, shows the preview and the receipt with assigned codes', async () => {
    const { posts } = wiring({
      objs: A_OBJS,
      requests: [reqRow({
        status: 'submitted', qty: 2, allowed_next: ['approved', 'rejected', 'cancelled'],
        pending_drafts: 2, submitted_at: '2026-12-16T08:00:00+08:00',
      })],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    // 赋码预览（前缀 + seq4 占位）在审批前就能看到。
    expect(within(detail).getByTestId('code-request-assign-preview')).toHaveTextContent('XT5-SB010-ST-T01-####');

    await act(async () => { await user.click(within(detail).getByTestId('code-request-approve')); });
    await waitFor(() => expect(posts.some((p) => p.url.endsWith('/code-requests/1/approve'))).toBe(true));

    const receipt = await within(detail).findByTestId('code-request-result');
    expect(receipt).toHaveTextContent('XT5-SB010-ST-T01-0001');
    expect(receipt).toHaveTextContent('XT5-SB010-ST-T01-0002');
    expect(receipt).toHaveTextContent('资源草稿 #101');
  });

  it('blocks an empty reject reason locally, then rejects with the reason it was given', async () => {
    const { posts } = wiring({
      objs: A_OBJS,
      requests: [reqRow({ status: 'submitted', allowed_next: ['approved', 'rejected', 'cancelled'] })],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    await act(async () => { await user.click(within(detail).getByTestId('code-request-reject')); });
    await act(async () => { await user.click(within(detail).getByTestId('code-request-reject-submit')); });

    // 空原因：本地拦下（不调接口），并把"为什么要填"说出来。
    expect(await within(detail).findByRole('alert')).toHaveTextContent('驳回原因必填');
    expect(posts.filter((p) => p.url.endsWith('/reject'))).toHaveLength(0);

    await act(async () => {
      await user.type(within(detail).getByTestId('code-request-reject-reason'), '位置码需按附录 B 核定');
    });
    await act(async () => { await user.click(within(detail).getByTestId('code-request-reject-submit')); });

    await waitFor(() => expect(posts.some((p) => p.url.endsWith('/code-requests/1/reject'))).toBe(true));
    const rejectCall = posts.find((p) => p.url.endsWith('/reject'));
    expect(rejectCall?.body).toEqual({ reason: '位置码需按附录 B 核定' });
    expect(await within(detail).findByText('已驳回')).toBeInTheDocument();
    expect(within(detail).getByText(/驳回原因：位置码需按附录 B 核定/)).toBeInTheDocument();
  });

  it('lets the applicant edit a rejected request and resubmit it', async () => {
    const { posts, patches } = wiring({ requests: [reqRow({ status: 'rejected', reject_reason: '数量过大', allowed_next: ['submitted', 'cancelled'] })] });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    await act(async () => { await user.click(within(detail).getByTestId('code-request-update')); });

    const drawer = await screen.findByTestId('code-request-drawer');
    // 编辑不改中心：原单的 dom 只读展示，没有选择器（O-10）。
    expect(within(drawer).queryByTestId('code-request-field-dom')).not.toBeInTheDocument();
    expect(within(drawer).getByTestId('code-request-field-dom-fixed')).toHaveTextContent('dom:G3');
    const qty = within(drawer).getByTestId('code-request-field-qty');
    await act(async () => { await user.clear(qty); await user.type(qty, '1'); });
    // 保存按钮在 Modal 的 footer 里（三段式外壳），所以从 dialog 里找而不是 drawer。
    const modal = screen.getByRole('dialog');
    await act(async () => { await user.click(within(modal).getByTestId('code-request-submit')); });

    await waitFor(() => expect(patches).toHaveLength(1));
    expect(patches[0].url).toContain('/code-requests/1');
    expect(patches[0].body).toMatchObject({ qty: 1, equ_code: 'SB010', dom: 'dom:G3' });

    // 回到详情：rejected 单提供「修改后重提」。
    const detail2 = await screen.findByTestId('code-request-detail');
    const send = await within(detail2).findByTestId('code-request-send');
    expect(send).toHaveTextContent('修改后重提');
    await act(async () => { await user.click(send); });
    await waitFor(() => expect(posts.some((p) => p.url.endsWith('/code-requests/1/submit'))).toBe(true));
  });

  it('cancels a cancelled-allowed request and sends no draft-delete call of its own', async () => {
    const { posts } = wiring({ requests: [reqRow({ status: 'draft', allowed_next: ['submitted', 'cancelled'] })] });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    await act(async () => { await user.click(within(detail).getByTestId('code-request-cancel')); });
    await waitFor(() => expect(posts.some((p) => p.url.endsWith('/code-requests/1/cancel'))).toBe(true));
    expect(await within(detail).findByText('已取消')).toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// UAT-07 B / O-10：建单必带 dom
//
// 后端建单要 dom（`resolveCodeRequestDom`），而表单原来**从不传** —— 验收 S 的
// 组织被授权两个中心、mechops 角色只在一个中心上，浏览器新建必 400（API 显式
// 带 dom 能建单，所以 UAT 的 API 口径把这个问题盖住了）。这里钉住三条：
// 单中心自动带、多中心必须选、一个都没有就不带（后端按角色中心派生）。
// ---------------------------------------------------------------------------

describe('FR-109 所属中心（O-10）', () => {
  it('auto-carries the single mechops-role centre and hides the picker', async () => {
    // 生产形状：平台组织在 dom:G3 / dom:G5 两个中心，mechops 角色只在 dom:G3。
    const { posts, siteCalls } = wiring({ centres: { roles: { 'dom:G3': 'mechops_section' }, doms: ['dom:G3', 'dom:G5'] } });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');
    // 单中心：不显示选择器（S 不需要懂 dom），但有一行只读说明。
    expect(within(form).queryByTestId('code-request-field-dom')).not.toBeInTheDocument();
    expect(within(form).getByTestId('code-request-field-dom-fixed')).toHaveTextContent('dom:G3');
    // 权限面已经问得出中心 → 不去打站点接口（S 路径不许多一次请求）。
    expect(siteCalls).toHaveLength(0);

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body).toMatchObject({ dom: 'dom:G3' });
  });

  it('requires picking a centre when two role centres exist, then sends the picked one', async () => {
    const { posts } = wiring({
      centres: { roles: { 'dom:G3': 'mechops_section', 'dom:G4': 'mechops_operator' } },
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');
    const picker = within(form).getByTestId('code-request-field-dom');
    const combo = within(picker).getByRole('combobox', { name: '所属中心' });

    // 未选就保存：本地拦下（不调接口），也不替人默默挑第一个。
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    expect(await screen.findByRole('alert')).toHaveTextContent('请选择所属中心');
    expect(posts).toHaveLength(0);

    await selectOption(combo, 'dom:G4');
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body).toMatchObject({ dom: 'dom:G4' });
  });

  it('omits the centre when neither the permission view nor the sites list names one', async () => {
    const { posts } = wiring({ centres: { doms: [] }, sites: [] });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');
    expect(within(form).queryByTestId('code-request-field-dom')).not.toBeInTheDocument();
    expect(within(form).queryByTestId('code-request-field-dom-fixed')).not.toBeInTheDocument();

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body.dom).toBeUndefined();
  });

  it('falls back to the site list when the permission view carries no centre (superuser, r46)', async () => {
    // 47 r46 实测的 A 形态：/permissions/me 回 doms:null, roles:{} —— 一个中心都
    // 问不出来，于是既不渲染选择器也不带 dom、保存必被后端 400（超管没有唯一
    // 角色中心可派生）。admin 能读全量站点，站点自带 dom → 拿它当候选。
    const { posts, siteCalls } = wiring({
      centres: { doms: [], roles: {} },
      sites: [{ dom: 'dom:2' }, { dom: 'dom:3' }, { dom: 'dom:2' }, { dom: '  ' }],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');
    // 候选来自站点（dom 去重、去空、排序）→ 两个中心 → 必填选择器。
    const field = await within(form).findByTestId('code-request-field-dom');
    const combo = within(field).getByRole('combobox', { name: '所属中心' });
    expect(siteCalls).toHaveLength(1);
    expect(siteCalls[0].get('page')).toBe('1');

    // 未选就保存：本地拦下，一个请求都不发（不替人默默挑第一个中心）。
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    expect(await screen.findByRole('alert')).toHaveTextContent('请选择所属中心');
    expect(posts).toHaveLength(0);

    // 选项 = 站点里的中心（去重、去空、排序），不是"站点行"。
    await act(async () => { await user.click(combo); });
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels).toEqual(['请选择所属中心', 'dom:2', 'dom:3']);
    await act(async () => { await user.click(screen.getByRole('option', { name: 'dom:3' })); });

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body).toMatchObject({ dom: 'dom:3' });
  });

  it('auto-carries a single site-derived centre when the site page is complete', async () => {
    // 站点不足一页且全属一个中心 → 那就是事实上的唯一中心：只读行 + 自动带入。
    const { posts } = wiring({
      centres: { doms: [], roles: {} },
      sites: [{ dom: 'dom:2' }, { dom: 'dom:2' }],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');
    expect(await within(form).findByTestId('code-request-field-dom-fixed')).toHaveTextContent('dom:2');
    expect(within(form).queryByTestId('code-request-field-dom')).not.toBeInTheDocument();

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body).toMatchObject({ dom: 'dom:2' });
  });

  it('refuses to auto-fix the centre when the site page is full (candidates may be truncated)', async () => {
    // 200 条 = 正好一页：站点可能还有下一页，"只看到 dom:2 一个中心"只是样本
    // 结论。此时**不能**自动带入 —— 否则站点跨中心、而第一页恰好同属一个中心时
    // A 会被静默落进那个中心（resolveWriteDom 那条"不猜一个"的反面）。
    const fullPage = Array.from({ length: 200 }, () => ({ dom: 'dom:2' }));
    const { posts } = wiring({ centres: { doms: [], roles: {} }, sites: fullPage });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');
    // 仍然给选择器（只有一个选项也要显式点一下），不给只读行。
    const field = await within(form).findByTestId('code-request-field-dom');
    expect(within(form).queryByTestId('code-request-field-dom-fixed')).not.toBeInTheDocument();

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    expect(await screen.findByRole('alert')).toHaveTextContent('请选择所属中心');
    expect(posts).toHaveLength(0);

    await selectOption(within(field).getByRole('combobox', { name: '所属中心' }), 'dom:2');
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body).toMatchObject({ dom: 'dom:2' });
  });
});

describe('FR-109 权限裁剪与四眼', () => {

  it('hides approve/reject for a non-admin (no types:write) and explains why', async () => {
    wiring({ objs: S_OBJS, requests: [reqRow({ status: 'submitted', allowed_next: ['approved', 'rejected', 'cancelled'] })] });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    expect(within(detail).queryByTestId('code-request-approve')).not.toBeInTheDocument();
    expect(within(detail).queryByTestId('code-request-reject')).not.toBeInTheDocument();
    expect(within(detail).getByText(/mechops:types:write/)).toBeInTheDocument();
    // 但提交/取消仍然在（S 有 resources:write；submitted 可取消）。
    expect(within(detail).getByTestId('code-request-cancel')).toBeInTheDocument();
  });

  it('hides approve/reject for the applicant themself (four-eyes) even with types:write', async () => {
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'a@example.com', role: 'admin' });
    wiring({
      objs: A_OBJS,
      requests: [reqRow({ status: 'submitted', applicant: 'a@example.com', allowed_next: ['approved', 'rejected', 'cancelled'] })],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    expect(within(detail).queryByTestId('code-request-approve')).not.toBeInTheDocument();
    expect(within(detail).getByText(/四眼原则/)).toBeInTheDocument();
  });

  it('hides create/submit for a read-only viewer (only resources:list)', async () => {
    wiring({ objs: V_OBJS });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await screen.findByText('CR-20261217-0001');
    expect(screen.queryByTestId('code-request-create')).not.toBeInTheDocument();
    await act(async () => { await user.click(screen.getByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    expect(within(detail).queryByTestId('code-request-send')).not.toBeInTheDocument();
    expect(within(detail).queryByTestId('code-request-cancel')).not.toBeInTheDocument();
  });

  it('surfaces the backend business code as a readable sentence (approve forbidden)', async () => {
    wiring({
      objs: A_OBJS,
      requests: [reqRow({ status: 'submitted', allowed_next: ['approved', 'rejected', 'cancelled'] })],
      onPost: (url) => (url.endsWith('/approve')
        ? HttpResponse.json({ code: 'mechops.code_self_approval', message: 'mechops.code_self_approval: ...', error: 'x' }, { status: 403 })
        : undefined),
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    await act(async () => { await user.click(within(detail).getByTestId('code-request-approve')); });
    expect(await within(detail).findByRole('alert')).toHaveTextContent('四眼原则');
  });
});

describe('FR-109 字典版本', () => {
  it('lists versions and appends a new one with expected_version (optimistic lock)', async () => {
    const { posts } = wiring({ objs: A_OBJS });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    const table = await screen.findByTestId('code-dict-version-table');
    // 两类字典各有一版 v1（equ_name / equ_position），所以用 getAllByText。
    expect(within(table).getAllByText('v1').length).toBeGreaterThanOrEqual(2);
    expect(within(table).getByText(/SB010 射流风机/)).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByTestId('code-dict-add')); });
    await act(async () => { await user.type(screen.getByTestId('code-dict-add-code'), 'SB900'); });
    await act(async () => { await user.type(screen.getByTestId('code-dict-add-name'), '新增设备'); });
    await act(async () => { await user.click(screen.getByTestId('code-dict-add-submit')); });

    await waitFor(() => expect(posts.some((p) => p.url.includes('/code-dict/versions'))).toBe(true));
    const call = posts.find((p) => p.url.includes('/code-dict/versions'));
    expect(call?.body).toMatchObject({
      dict_type: 'equ_name',
      added_codes: [{ code: 'SB900', name: '新增设备' }],
      expected_version: 'v1',
    });
  });

  it('turns a 409 version conflict into a refresh-and-retry sentence', async () => {
    wiring({
      objs: A_OBJS,
      onPost: (url) => (url.includes('/code-dict/versions')
        ? HttpResponse.json({ code: 'mechops.code_dict_version_conflict', message: 'conflict', error: 'conflict' }, { status: 409 })
        : undefined),
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-dict-add')); });
    await act(async () => { await user.type(screen.getByTestId('code-dict-add-code'), 'SB900'); });
    await act(async () => { await user.type(screen.getByTestId('code-dict-add-name'), '新增设备'); });
    await act(async () => { await user.click(screen.getByTestId('code-dict-add-submit')); });

    expect(await screen.findByRole('alert')).toHaveTextContent('字典版本已被他人更新');
  });

  it('disables the add-entry button for a non-admin', async () => {
    wiring({ objs: S_OBJS });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    const add = await screen.findByTestId('code-dict-add');
    expect(add).toBeDisabled();
    expect(screen.getByText(/仅 A 持有/)).toBeInTheDocument();
  });
});

describe('FR-109 编码查询与导出', () => {
  it('queries with the keyword, renders a hit, and reports an invalid format on a miss', async () => {
    const { codeCalls } = wiring();
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    const input = await screen.findByLabelText('编码查询关键字');
    await act(async () => { await user.type(input, 'XT5-SB010-ST-T01-0001'); });
    expect(screen.getByTestId('code-query-validation')).toHaveTextContent('格式校验：合法');
    await act(async () => { await user.click(screen.getByTestId('code-query-run')); });

    await waitFor(() => expect(codeCalls.some((q) => q.get('keyword') === 'XT5-SB010-ST-T01-0001')).toBe(true));
    const result = await screen.findByTestId('code-query-result');
    expect(within(result).getByText('存在')).toBeInTheDocument();
    expect(within(result).getByText('射流风机 1#')).toBeInTheDocument();

    // 未命中：后端回单行 exists=false，页面显示「不存在」而不是错误。
    await act(async () => { await user.clear(input); await user.type(input, 'NOT-A-CODE'); });
    expect(screen.getByTestId('code-query-validation')).toHaveTextContent('格式校验：不合法');
    await act(async () => { await user.click(screen.getByTestId('code-query-run')); });
    await waitFor(() => expect(codeCalls.some((q) => q.get('keyword') === 'NOT-A-CODE')).toBe(true));
    expect(within(await screen.findByTestId('code-query-result')).getByText('不存在')).toBeInTheDocument();
  });

  it('does not query on an empty keyword (never dumps the whole ledger)', async () => {
    const { codeCalls } = wiring();
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-query-run')); });
    expect(codeCalls.filter((q) => q.get('keyword') !== null)).toHaveLength(0);
    expect(await screen.findByText('请输入关键字')).toBeInTheDocument();
  });

  it('exports through the authenticated download endpoint and disables it without resources:export', async () => {
    const { exportCalls } = wiring();
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    const input = await screen.findByLabelText('编码查询关键字');
    await act(async () => { await user.type(input, 'XT5-SB010'); });
    await act(async () => { await user.click(screen.getByTestId('code-query-export')); });

    await waitFor(() => expect(exportCalls.some((q) => q.get('keyword') === 'XT5-SB010')).toBe(true));
    expect(clickSpy).toHaveBeenCalled();
    expect(await screen.findByText(/已写入审计/)).toBeInTheDocument();
  });

  it('disables the export button for a role without the export key', async () => {
    wiring({ objs: V_OBJS });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    expect(await screen.findByTestId('code-query-export')).toBeDisabled();
    expect(screen.getByText(/不含导出权限/)).toBeInTheDocument();
  });
});

describe('FR-109 台账侧的待赋码草稿守卫', () => {
  it('badges a pending-code draft in the ledger table', async () => {
    wiring({
      rows: [resourceRow({
        id: 5, resource_code: 'PENDING-CR-20261217-0001-01', name: '待赋码风机',
        lifecycle_state: 'planning', code_state: 'pending',
      })],
    });
    await renderPage();
    expect(await screen.findByText('待赋码风机')).toBeInTheDocument();
    expect(screen.getByTestId('code-pending-badge')).toHaveTextContent('待审批赋码');
  });

  it('replaces the QR payload with a guard note and disables →在役 for a pending draft', async () => {
    wiring({
      rows: [resourceRow({
        id: 5, resource_code: 'PENDING-CR-20261217-0001-01', name: '待赋码风机',
        lifecycle_state: 'installed', code_state: 'pending', std_status: '1',
        legacy_code: 'CAM-OLD-1', equip_name_code: 'SB010', equip_position_code: 'ST-T01',
        equip_position: '蜀山隧道',
      })],
    });
    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('待赋码风机')).toBeInTheDocument();

    // 详情抽屉：省标字段块 + 待赋码提示；二维码换成守卫提示（不生成载荷）。
    await act(async () => { await user.click(screen.getByText('待赋码风机')); });
    const drawer = await screen.findByRole('dialog');
    await act(async () => { await user.click(within(drawer).getByRole('tab', { name: '资产信息' })); });
    expect(await within(drawer).findByTestId('resource-province-block')).toHaveTextContent('CAM-OLD-1');
    expect(within(drawer).getByTestId('qr-pending-blocked')).toHaveTextContent('不可贴标打印');
    expect(within(drawer).queryByAltText(/二维码/)).not.toBeInTheDocument();

    // 关掉抽屉，打开生命周期面板：installed 的下一步只有 in_service / retired，
    // pending 草稿把 in_service 摘掉并写明原因（投运要等审批通过）。
    await act(async () => { await user.click(within(drawer).getByRole('button', { name: '关闭详情' })); });
    const lifecycleBtn = await screen.findByRole('button', { name: /变更生命周期/ });
    await act(async () => { await user.click(lifecycleBtn); });
    expect(await screen.findByText(/不得进入在役（in_service）/)).toBeInTheDocument();
    await act(async () => { await user.click(screen.getByRole('combobox', { name: '目标生命周期' })); });
    const options = screen.getAllByRole('option').map((o) => o.textContent ?? '');
    expect(options.join('|')).not.toContain('在役');
    expect(options.join('|')).toContain('已退役');
  });
});
