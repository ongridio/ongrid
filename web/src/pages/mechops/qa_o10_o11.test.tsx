import { http, HttpResponse } from 'msw';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { selectOption } from '@/test/select-option';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import { centreOptionsOf } from './CodeRequestForm';
import MeChopsResources from './Resources';

// ---------------------------------------------------------------------------
// UAT-07 B / O-10 + O-11 **独立**前端验证（QA）
//
// 与工程师的 CodeRequest.test.tsx / ResourceDetailAudit.test.tsx 不共享夹具：
// 自己的中心码（dom:Q7 / dom:Q9）、自己的行数据、自己的端点计数。断言仍然只落在
// 「用户看得见的文本」与「真实发出的请求（方法 / 路径 / 请求体 / 次数）」上。
//
// O-10 要点：Web 表单新建申请必须带 dom（后端 resolveCodeRequestDom 才不用去猜），
//   S 的形态（roles 1 个 / doms 2 个）自动带；A 的形态（roles 0 个 / doms 2 个）
//   必选；编辑态不给选择器、中心只读。
// O-11 要点：没有 mechops:audit:list 就**一次都不发** GET /audit/resource/{id}，
//   时间线区换成弱化说明（不是红色 forbidden）；有该键 / 权限未加载（null）行为不变。
// ---------------------------------------------------------------------------

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const METRIC_DEFS_URL = '/api/v1/mechops/metric-defs';
const CODE_REQUESTS_URL = '/api/v1/mechops/code-requests';
const CODE_DICT_URL = '/api/v1/mechops/code-dict/versions';
const AUDIT_URL = '/api/v1/mechops/audit/resource/7';

// QA 自己的中心码：Q7 = 角色中心，Q9 = 只有平台组织关系的第二个中心。
const DOM_Q7 = 'dom:Q7';
const DOM_Q9 = 'dom:Q9';

const S_OBJS = ['mechops:resources:list', 'mechops:resources:write', 'mechops:types:list'];
const S_OBJS_WITH_AUDIT = [...S_OBJS, 'mechops:audit:list'];

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_id: number; site_code: string; section_code: string; dom: string; status: string;
  lifecycle_state: string; enabled: boolean; created_at: string; updated_at: string;
};

function resourceRow(over: Partial<Row> = {}): Row {
  return {
    id: 7, resource_code: 'XX9-SB020-ST-T02-0007', name: 'QA 独立摄像机', resource_type: 'tunnel_device',
    subtype: 'camera', site_id: 3, site_code: 'QA-T02', section_code: 'QA', dom: DOM_Q7,
    status: 'offline', lifecycle_state: 'in_service', enabled: true,
    created_at: '2026-02-01T00:00:00+08:00', updated_at: '2026-02-01T00:00:00+08:00',
    ...over,
  };
}

type Req = {
  id: number; request_no: string; applicant_id: number; applicant: string; sys_org: string; dom: string;
  system_code: string; equ_code: string; equ_name: string; equ_position_code: string; qty: number;
  purpose: string; status: string; approver: string; reject_reason: string;
  assigned_codes_json: string; assigned_resource_ids_json: string;
  created_at: string; updated_at: string; overdue: boolean; assigned_codes: string[];
  pending_drafts: number; allowed_next: string[];
};

function reqRow(over: Partial<Req> = {}): Req {
  return {
    id: 41, request_no: 'CR-20260201-0041', applicant_id: 700, applicant: 'qa.s@example.com',
    sys_org: DOM_Q7, dom: DOM_Q7, system_code: 'XT5', equ_code: 'SB020', equ_name: '高清摄像机',
    equ_position_code: 'ST-T01', qty: 1, purpose: 'QA 独立验证', status: 'draft', approver: '',
    reject_reason: '', assigned_codes_json: '[]', assigned_resource_ids_json: '[]',
    created_at: '2026-02-01T08:00:00+08:00', updated_at: '2026-02-01T08:00:00+08:00',
    overdue: false, assigned_codes: [], pending_drafts: 0,
    allowed_next: ['submitted', 'cancelled'], ...over,
  };
}

const VERSIONS = {
  items: [
    {
      id: 11, dict_type: 'equ_name', version: 'v1',
      added_codes_json: '[{"code":"SB020","name":"高清摄像机"}]',
      effective_at: '2026-02-01T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: 'QA',
      created_at: '2026-02-01T00:00:00+08:00', updated_at: '2026-02-01T00:00:00+08:00',
    },
    {
      id: 12, dict_type: 'equ_position', version: 'v1',
      added_codes_json: '[{"code":"ST-T01","name":"蜀山隧道"}]',
      effective_at: '2026-02-01T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: 'QA',
      created_at: '2026-02-01T00:00:00+08:00', updated_at: '2026-02-01T00:00:00+08:00',
    },
  ],
  total: 2,
};

const TIMELINE = {
  resource: resourceRow(),
  status_history: [{
    id: 3, resource_id: 7, from_status: 'online', to_status: 'offline',
    reachability: 'unreachable', health: 'degraded', availability: 'down',
    reason_code: 'qa_sample_timeout', source: 'edge_sample', observed_at: '2026-02-02T09:00:00Z',
  }],
  audit: [{
    id: 8, occurred_at: '2026-02-02T09:05:00Z', user_email: 'qa@example.test',
    action: 'mechops_status_manual', resource_type: 'mechops_resource', resource_id: '7',
    status: 'success', dom: DOM_Q7, trace: '',
  }],
};

type PermOpts = {
  objs?: string[];
  roles?: Record<string, string>;
  doms?: string[];
  /** permsFails=true → /permissions/me 返回 500（权限未加载：view 保持 null）。 */
  permsFails?: boolean;
  /** auditStatus=403 → 复现 O-11 的原始症状（红 forbidden）。 */
  auditStatus?: number;
};

type WiringOpts = PermOpts & {
  requests?: Req[];
  /**
   * sites：`/permissions/me` 给不出任何中心时，表单可能改从站点接口的 dom 列
   * 取候选（A 超管 r46 形态的回落）。这两种实现形态下给空列表都成立，所以默认
   * 空列表 —— 断言不会被"有没有这条回落"左右。
   */
  sites?: { dom: string }[];
};

function wiring(opts: WiringOpts = {}) {
  const rows = [resourceRow()];
  const requests = opts.requests ?? [reqRow()];
  const sites = opts.sites ?? [];
  const auditCalls: string[] = [];
  const metricDefsCalls: number[] = [];
  const siteCalls: URLSearchParams[] = [];
  const posts: { url: string; body: Record<string, unknown> }[] = [];
  const patches: { url: string; body: Record<string, unknown> }[] = [];

  const permsBody = {
    doms: opts.doms ?? [DOM_Q7],
    objs: opts.objs ?? S_OBJS,
    ...(opts.roles ? { roles: opts.roles } : {}),
    menu: [{
      key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list',
      can_read: true, can_write: true,
    }],
  };

  server.use(
    http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get('/api/v1/mechops/sites', ({ request }) => {
      siteCalls.push(new URL(request.url).searchParams);
      return HttpResponse.json({ items: sites, total: sites.length });
    }),
    http.get(PERMISSIONS_URL, () => (opts.permsFails
      ? HttpResponse.json({ error: 'qa_permissions_unavailable' }, { status: 500 })
      : HttpResponse.json(permsBody))),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: rows, total: rows.length })),
    http.get(`${RESOURCES_URL}/:id/changes`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${RESOURCES_URL}/:id/context`, () => HttpResponse.json({ fa: [], open_alerts: 0, open_orders: 0 })),
    http.get(`${RESOURCES_URL}/:id/lifecycle-impact`, () => HttpResponse.json({
      collect_targets: [], fas: [], open_orders: 0, open_alerts: 0,
    })),
    http.get('/api/v1/mechops/resources/ops-summary', () => HttpResponse.json({}, { status: 404 })),
    http.get(METRIC_DEFS_URL, () => {
      metricDefsCalls.push(1);
      return HttpResponse.json({ items: [], total: 0 });
    }),
    http.get(AUDIT_URL, ({ request }) => {
      auditCalls.push(request.url);
      if (opts.auditStatus && opts.auditStatus >= 400) {
        return HttpResponse.json({ error: 'forbidden' }, { status: opts.auditStatus });
      }
      return HttpResponse.json(TIMELINE);
    }),
    http.get(CODE_DICT_URL, () => HttpResponse.json(VERSIONS)),
    http.get(`${CODE_REQUESTS_URL}/:id`, ({ params }) =>
      HttpResponse.json(requests.find((r) => r.id === Number(params.id)) ?? requests[0])),
    http.get(CODE_REQUESTS_URL, () => HttpResponse.json({ items: requests, total: requests.length })),
    http.post(CODE_REQUESTS_URL, async ({ request }) => {
      const body = (await request.json()) as Record<string, unknown>;
      posts.push({ url: request.url, body });
      return HttpResponse.json(reqRow({
        id: 42, request_no: 'CR-20260201-0042', status: 'draft',
        dom: String(body.dom ?? ''), sys_org: String(body.dom ?? ''),
        system_code: String(body.system_code), equ_code: String(body.equ_code),
        equ_name: String(body.equ_name ?? ''), equ_position_code: String(body.equ_position_code),
        qty: Number(body.qty ?? 1), purpose: String(body.purpose ?? ''),
      }), { status: 201 });
    }),
    http.patch(`${CODE_REQUESTS_URL}/:id`, async ({ request, params }) => {
      const body = (await request.json()) as Record<string, unknown>;
      patches.push({ url: request.url, body });
      const base = requests.find((r) => r.id === Number(params.id)) ?? requests[0];
      return HttpResponse.json({ ...base, ...body } as Req);
    }),
  );
  return { auditCalls, metricDefsCalls, siteCalls, posts, patches };
}

async function renderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

async function openDrawer(user: ReturnType<typeof userEvent.setup>) {
  await act(async () => { await user.click(await screen.findByText('QA 独立摄像机')); });
  return screen.findByRole('dialog');
}

async function openCodeTab(user: ReturnType<typeof userEvent.setup>) {
  await act(async () => { await user.click(await screen.findByTestId('resource-tab-code')); });
  await screen.findByTestId('code-request-panel');
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'qa-token', refreshToken: null, email: 'qa.s@example.com', role: 'user' });
});

afterEach(() => { vi.restoreAllMocks(); });

// ---------------------------------------------------------------------------
// O-11：审计时间线的权限裁剪
// ---------------------------------------------------------------------------

describe('O-11 资源详情的时间线按 mechops:audit:list 裁剪（QA 独立）', () => {
  it('没有该键：GET /audit/resource/{id} 一次都不发，且抽屉里没有任何 forbidden 字样', async () => {
    const { auditCalls, metricDefsCalls } = wiring({ objs: S_OBJS, auditStatus: 403 });
    const user = userEvent.setup();
    await renderPage();
    const drawer = await openDrawer(user);

    // 弱化说明（文案逐字钉住：文案是给验收看的，改了就是改契约）。
    expect(await within(drawer).findByTestId('timeline-audit-no-permission')).toHaveTextContent(
      '当前账号没有审计查看权限（mechops:audit:list），状态时间线与变更留痕不展示。');

    // 请求计数才是"没发"的证据（DOM 上看不出一次被吃掉的请求）。
    expect(auditCalls).toHaveLength(0);
    // 同一块里的趋势词典照旧加载（不是被权限一起砍掉）。
    expect(metricDefsCalls.length).toBeGreaterThan(0);
    // 整个抽屉（含红色错误位）都不该出现 forbidden —— O-11 的表症就是这一行红字。
    expect(drawer.textContent ?? '').not.toMatch(/forbidden/i);
    expect(within(drawer).queryByText(/forbidden/i)).not.toBeInTheDocument();
    // 时间线页签仍在（摘掉的是一行请求，不是整个页签）。
    expect(within(drawer).getByRole('tab', { name: '状态时间线' })).toBeInTheDocument();
  });

  it('有该键：恰好发一次审计请求并渲染时间线（与改动前完全一致）', async () => {
    const { auditCalls } = wiring({ objs: S_OBJS_WITH_AUDIT });
    const user = userEvent.setup();
    await renderPage();
    const drawer = await openDrawer(user);

    expect(await within(drawer).findByText('在线 → 离线')).toBeInTheDocument();
    expect(within(drawer).getByText(/qa_sample_timeout/)).toBeInTheDocument();
    expect(within(drawer).getByText('mechops_status_manual')).toBeInTheDocument();
    expect(auditCalls).toHaveLength(1);
    expect(within(drawer).queryByTestId('timeline-audit-no-permission')).not.toBeInTheDocument();
    expect(drawer.textContent ?? '').not.toMatch(/forbidden/i);
  });

  it('权限未加载（view=null，/permissions/me 500）：保持 fail-open 行为不变', async () => {
    // 这一条记录的是**刻意保留**的 fail-open（hasObjAct(null) → true）：
    // 权限接口挂掉时抽屉仍然去取审计、由服务端裁决。代价是这次又会出现
    // 一行红 forbidden —— 记在这里，免得以后有人把 fail-open 当成 bug 顺手改成
    // fail-closed（那会让权限接口一抖，所有人都看不见时间线）。
    const { auditCalls } = wiring({ permsFails: true, auditStatus: 403 });
    const user = userEvent.setup();
    await renderPage();
    const drawer = await openDrawer(user);

    await waitFor(() => expect(auditCalls).toHaveLength(1));
    expect(within(drawer).queryByTestId('timeline-audit-no-permission')).not.toBeInTheDocument();
    expect(await within(drawer).findByText('forbidden')).toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// O-10：表单自带的所属中心
// ---------------------------------------------------------------------------

describe('O-10 编码申请表单的所属中心（QA 独立）', () => {
  it('S 真实形态（roles 1 个 / doms 2 个）：自动带角色中心，不出现选择器', async () => {
    const { posts, siteCalls } = wiring({
      objs: S_OBJS,
      roles: { [DOM_Q7]: 'mechops_section' },
      doms: [DOM_Q7, DOM_Q9],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');

    // 只读行（不是选择器）：S 不该被要求懂 dom。
    expect(within(form).getByTestId('code-request-field-dom-fixed')).toHaveTextContent(DOM_Q7);
    expect(within(form).queryByTestId('code-request-field-dom')).not.toBeInTheDocument();
    // 权限面已经问得出中心 → 不许多打一次站点接口（S 路径不变慢）。
    expect(siteCalls).toHaveLength(0);

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    // 请求体必须带 dom（O-10 的根因就是"表单从不传 dom"）。
    expect(posts[0].body.dom).toBe(DOM_Q7);
    // 系统码下拉默认是闭集第一个（XT1）—— 这里只钉住"顺带把别的字段也带齐了"。
    expect(posts[0].body).toMatchObject({ system_code: 'XT1', equ_code: 'SB020', qty: 1 });
  });

  it('A 超管形态（roles 0 个 / doms 2 个）：必填 Select，未选本地拦下，选中后 payload 带对应 dom', async () => {
    const { posts } = wiring({ objs: S_OBJS, doms: [DOM_Q7, DOM_Q9] });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');

    const field = within(form).getByTestId('code-request-field-dom');
    const combo = within(field).getByRole('combobox', { name: '所属中心' });
    expect(within(form).queryByTestId('code-request-field-dom-fixed')).not.toBeInTheDocument();

    // 没选就保存：本地拦下，一个请求都不发（不替人默默挑第一个中心）。
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    expect(await screen.findByRole('alert')).toHaveTextContent('请选择所属中心');
    expect(posts).toHaveLength(0);

    // 选第二个中心（不是列表里第一个）→ payload 必须跟着选择走。
    await selectOption(combo, DOM_Q9);
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body.dom).toBe(DOM_Q9);
  });

  it('编辑态（多中心）：不出现选择器，中心只读原值，PATCH 带原 dom 且不改中心', async () => {
    const { patches } = wiring({
      objs: S_OBJS,
      roles: { [DOM_Q7]: 'mechops_section' },
      doms: [DOM_Q7, DOM_Q9],
      requests: [reqRow({ id: 41, dom: DOM_Q7, sys_org: DOM_Q7 })],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20260201-0041')); });
    const detail = await screen.findByTestId('code-request-detail');
    await act(async () => { await user.click(within(detail).getByTestId('code-request-update')); });

    const form = await screen.findByTestId('code-request-drawer');
    expect(within(form).queryByTestId('code-request-field-dom')).not.toBeInTheDocument();
    const fixed = within(form).getByTestId('code-request-field-dom-fixed');
    expect(fixed).toHaveTextContent(DOM_Q7);
    expect(fixed).toHaveTextContent('建单时确定，不可更改');

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(patches).toHaveLength(1));
    expect(patches[0].url).toContain('/code-requests/41');
    expect(patches[0].body.dom).toBe(DOM_Q7);
  });

  it('权限视图与站点都给不出中心：不显示也不带 dom（交给后端兜底）', async () => {
    const { posts } = wiring({ objs: S_OBJS, doms: [], sites: [] });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');
    expect(within(form).queryByTestId('code-request-field-dom')).not.toBeInTheDocument();
    expect(within(form).queryByTestId('code-request-field-dom-fixed')).not.toBeInTheDocument();

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    // 关键：字段不存在（不是 dom: ''）—— 空串会让后端把它当"显式传了空 dom"。
    expect('dom' in posts[0].body).toBe(false);
  });

  it('A 超管（roles/doms 都问不出中心）→ 用站点 dom 列当候选：必填 Select、未选被拦、选中后 payload 跟选择走', async () => {
    // 7f28f0b8：47 r46 上 admin 的 /permissions/me 是 doms:null, roles:{} —— 一个
    // 中心都问不出来，于是页面既不渲染选择器也不带 dom，保存必被后端 400（超管没有
    // "唯一角色中心"可派生）。回落用数据里真实存在的中心（站点 dom 列）当候选。
    // 前端这条路的前提是 admin 能读 /sites（守卫 mechops:sites:list，
    // allowedByCentre 对 IsSuperuser 直接放行 —— 我另外核过，见 QA 报告）。
    const { posts, siteCalls } = wiring({
      objs: S_OBJS,
      roles: {},
      doms: [],
      // 站点里的中心：重复 + 纯空白都要被清掉，剩下的就是两个候选。
      sites: [{ dom: DOM_Q9 }, { dom: DOM_Q7 }, { dom: DOM_Q7 }, { dom: '   ' }],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');

    const field = await within(form).findByTestId('code-request-field-dom');
    const combo = within(field).getByRole('combobox', { name: '所属中心' });
    expect(siteCalls).toHaveLength(1);
    expect(siteCalls[0].get('page')).toBe('1');

    // 候选来自站点：去重、去空、排序（不是"站点行"）。
    await act(async () => { await user.click(combo); });
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels).toEqual(['请选择所属中心', DOM_Q7, DOM_Q9]);
    await act(async () => { await user.keyboard('{Escape}'); });

    // 未选就保存：本地拦下，一个请求都不发（不替人默默挑第一个中心）。
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    expect(await screen.findByRole('alert')).toHaveTextContent('请选择所属中心');
    expect(posts).toHaveLength(0);

    await selectOption(combo, DOM_Q9);
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body.dom).toBe(DOM_Q9);
  });

  it('站点整页（200 条）跨两个中心：仍必填 Select，选项恰好两个', async () => {
    // 满页本身不改变"多中心必须选"的规则；这一例确认满页分支没有把多中心
    // 误判成单中心（也不会把两个候选吞成一个）。
    const { posts } = wiring({
      objs: S_OBJS,
      roles: {},
      doms: [],
      sites: [
        ...Array.from({ length: 199 }, () => ({ dom: DOM_Q7 })),
        { dom: DOM_Q9 },
      ],
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');

    const field = await within(form).findByTestId('code-request-field-dom');
    expect(within(form).queryByTestId('code-request-field-dom-fixed')).not.toBeInTheDocument();
    const combo = within(field).getByRole('combobox', { name: '所属中心' });

    await act(async () => { await user.click(combo); });
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels).toEqual(['请选择所属中心', DOM_Q7, DOM_Q9]);
    await act(async () => { await user.keyboard('{Escape}'); });

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    expect(await screen.findByRole('alert')).toHaveTextContent('请选择所属中心');
    expect(posts).toHaveLength(0);

    // 选少数派那个中心（1 条站点的那个）：payload 必须跟选择走，不是按站点条数。
    await selectOption(combo, DOM_Q9);
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body.dom).toBe(DOM_Q9);
  });

  it('站点整页（200 条）全是同一个中心：不认"恰好一个中心"，只读行不出现、必须显式点选', async () => {
    // afb95eb8：回落路径只取一页（200 = 后端 Page.Normalize 的上限）。取满一页
    // 意味着站点可能还有下一页 —— 此时"只看到一个中心"是**样本结论**、不是事实，
    // 据此自动带入就是替人认定中心（我上一轮报的那条边角）。
    const { posts } = wiring({
      objs: S_OBJS,
      roles: {},
      doms: [],
      sites: Array.from({ length: 200 }, () => ({ dom: DOM_Q7 })),
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');

    // 有选择器、没有只读行（候选不全时不自动带）。
    const field = await within(form).findByTestId('code-request-field-dom');
    expect(within(form).queryByTestId('code-request-field-dom-fixed')).not.toBeInTheDocument();
    const combo = within(field).getByRole('combobox', { name: '所属中心' });

    // 只有一个选项也仍然要显式选一次（占位项在前）。
    await act(async () => { await user.click(combo); });
    const labels = (await screen.findAllByRole('option')).map((o) => o.textContent ?? '');
    expect(labels).toEqual(['请选择所属中心', DOM_Q7]);
    await act(async () => { await user.keyboard('{Escape}'); });

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    expect(await screen.findByRole('alert')).toHaveTextContent('请选择所属中心');
    expect(posts).toHaveLength(0);

    await selectOption(combo, DOM_Q7);
    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body.dom).toBe(DOM_Q7);
  });

  it('站点未取满一页（199 条）且只有一个中心：仍按"事实"处理 —— 只读行自动带入', async () => {
    // 同一条规则的**反面**：短页说明站点已经取全，"只有一个中心"就是事实，
    // 该自动带就自动带（A 的正常体验不变）。
    const { posts } = wiring({
      objs: S_OBJS,
      roles: {},
      doms: [],
      sites: Array.from({ length: 199 }, () => ({ dom: DOM_Q7 })),
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')); });
    const form = await screen.findByTestId('code-request-drawer');

    expect(await within(form).findByTestId('code-request-field-dom-fixed')).toHaveTextContent(DOM_Q7);
    expect(within(form).queryByTestId('code-request-field-dom')).not.toBeInTheDocument();

    await act(async () => { await user.click(screen.getByTestId('code-request-submit')); });
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body.dom).toBe(DOM_Q7);
  });
});

// ---------------------------------------------------------------------------
// centreOptionsOf：选项来源的优先级（纯函数，不用渲染）
// ---------------------------------------------------------------------------

describe('O-10 centreOptionsOf（选项来源优先级）', () => {
  it('roles 非空时只用 roles（doms 的第二个中心不进选项）', () => {
    expect(centreOptionsOf({ roles: { [DOM_Q7]: 'mechops_section' }, doms: [DOM_Q7, DOM_Q9] }))
      .toEqual([DOM_Q7]);
  });

  it('roles 缺失/为空时回落到 doms，并去重排序', () => {
    expect(centreOptionsOf({ roles: {}, doms: [DOM_Q9, DOM_Q7, DOM_Q7] })).toEqual([DOM_Q7, DOM_Q9]);
    expect(centreOptionsOf({ doms: [DOM_Q9, DOM_Q7] })).toEqual([DOM_Q7, DOM_Q9]);
  });

  it('空白键与空中心被过滤；null 视图回答空数组（调用方据此不带 dom）', () => {
    expect(centreOptionsOf({ roles: { '  ': 'mechops_section' }, doms: [DOM_Q7, ' '] })).toEqual([DOM_Q7]);
    expect(centreOptionsOf(null)).toEqual([]);
  });
});
