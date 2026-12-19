import { http, HttpResponse } from 'msw';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsResources from './Resources';
import { canApproveNow, canCancelNow, canSubmitNow, codeRequestErrorText } from './codeRequestText';
import {
  CODE_REQUEST_ERROR_TEXT, isPendingCodeDraft, validateProvinceCode, type CodeRequestView,
} from '@/api/mechops';

// ---------------------------------------------------------------------------
// FR-109 前端（T-68）的**独立**验证（QA）
//
// 与 CodeRequest.test.tsx 分工：那边走「一条申请单的一生」，本文件只钉四类
// **容易在后续改动里被悄悄改掉、但改错代价很高**的不变量：
//
//	① 按钮裁剪按**权限键集合**而不是角色名：给一个"有 types:write 但没有
//	   resources:write"的怪账号，审批按钮该在、新建按钮该不在；
//	② 乐观锁传的是**当前最新版本**（v1 与 v2 并存时必须是 v2）；
//	③ 英文界面下新文案必须是英文（中英混排的徽标 = i18n 缺陷）；
//	④ 前端与后端口径一致：9 个业务错误码逐个有中英文、主码正则与后端同形、
//	   缺 code_state 的存量行**不能**被当成待赋码草稿。
// ---------------------------------------------------------------------------

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const CODE_REQUESTS_URL = '/api/v1/mechops/code-requests';
const CODE_DICT_URL = '/api/v1/mechops/code-dict/versions';

const S_OBJS = ['mechops:resources:list', 'mechops:resources:write', 'mechops:resources:export', 'mechops:types:list'];
const A_OBJS = [...S_OBJS, 'mechops:types:write'];
// 怪账号：有配置治理权（types:write）却没有资源写权（resources:write）。
// 方案 A 把"审批"挂在 types:write 上，所以它**应该**能审批 —— 这条只有在
// 裁剪真的按权限键而不是按角色名猜的时候才成立。
const APPROVER_WITHOUT_WRITE_OBJS = ['mechops:resources:list', 'mechops:types:list', 'mechops:types:write'];

const trZh = (zh: string) => zh;
const trEn = (_zh: string, en: string) => en;

function permissions(objs: string[]) {
  return {
    doms: ['dom:G3'],
    objs,
    menu: [
      { key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list', can_read: true, can_write: objs.includes('mechops:resources:write') },
    ],
  };
}

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_id: number; site_code: string; section_code: string; dom: string; status: string;
  lifecycle_state: string; enabled: boolean; created_at: string; updated_at: string;
  code_state?: string; std_status?: string; legacy_code?: string;
};

function resourceRow(over: Partial<Row> = {}): Row {
  return {
    id: 1, resource_code: 'XT5-SB010-ST-T01-0001', name: '射流风机 1#', resource_type: 'tunnel_device',
    subtype: 'ventilation', site_id: 2, site_code: 'G3-YTS', section_code: 'G3', dom: 'dom:G3',
    status: 'online', lifecycle_state: 'in_service', enabled: true,
    created_at: '2026-01-02T00:00:00+08:00', updated_at: '2026-01-02T00:00:00+08:00',
    code_state: 'approved', std_status: '1', ...over,
  };
}

function requestView(over: Partial<CodeRequestView> = {}): CodeRequestView {
  return {
    id: 1, request_no: 'CR-20261217-0001', applicant_id: 200, applicant: 's@example.com',
    sys_org: 'dom:G3', dom: 'dom:G3', system_code: 'XT5', equ_code: 'SB010', equ_name: '射流风机',
    equ_position_code: 'ST-T01', qty: 2, purpose: '隧道通风扩容', status: 'submitted', approver: '',
    reject_reason: '', assigned_codes_json: '[]', assigned_resource_ids_json: '[]',
    created_at: '2026-12-17T08:00:00+08:00', updated_at: '2026-12-17T08:00:00+08:00',
    overdue: true, assigned_codes: [], assigned_resource_ids: [], pending_drafts: 2,
    allowed_next: ['approved', 'rejected', 'cancelled'], ...over,
  };
}

type Wiring = {
  rows?: Row[];
  requests?: CodeRequestView[];
  versions?: { items: unknown[]; total: number };
  objs?: string[];
  email?: string;
  locale?: 'zh-CN' | 'en-US';
};

const DEFAULT_VERSIONS = {
  items: [
    { id: 1, dict_type: 'equ_name', version: 'v1', added_codes_json: '[{"code":"SB010","name":"射流风机"}]', effective_at: '2026-12-01T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: '', created_at: '2026-12-01T00:00:00+08:00', updated_at: '2026-12-01T00:00:00+08:00' },
    { id: 2, dict_type: 'equ_position', version: 'v1', added_codes_json: '[{"code":"ST-T01","name":"蜀山隧道"}]', effective_at: '2026-12-01T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: '', created_at: '2026-12-01T00:00:00+08:00', updated_at: '2026-12-01T00:00:00+08:00' },
  ],
  total: 2,
};

function wiring(opts: Wiring = {}) {
  const rows = opts.rows ?? [resourceRow()];
  const requests = opts.requests ?? [requestView()];
  const posts: { url: string; body: Record<string, unknown> }[] = [];
  localStorage.setItem('ongrid-locale', opts.locale ?? 'zh-CN');

  server.use(
    http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(opts.objs ?? A_OBJS))),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: rows, total: rows.length })),
    http.get(`${RESOURCES_URL}/:id/changes`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get('/api/v1/mechops/audit/resource/:id', ({ request }) => {
      const id = Number(new URL(request.url).pathname.split('/').pop());
      const row = rows.find((r) => r.id === id) ?? rows[0];
      return HttpResponse.json({ resource: row, audit: [], status_history: [] });
    }),
    http.get('/api/v1/mechops/metric-defs', () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${RESOURCES_URL}/:id/context`, () => HttpResponse.json({ fa: [], open_alerts: 0, open_orders: 0 })),
    http.get(`${RESOURCES_URL}/:id/lifecycle-impact`, () => HttpResponse.json({
      collect_targets: [], fas: [], open_orders: 0, open_alerts: 0,
    })),
    http.get('/api/v1/mechops/resources/ops-summary', () => HttpResponse.json({}, { status: 404 })),
    http.get(CODE_DICT_URL, () => HttpResponse.json(opts.versions ?? DEFAULT_VERSIONS)),
    http.get(CODE_REQUESTS_URL, ({ request }) => {
      const status = new URL(request.url).searchParams.get('status');
      const items = status ? requests.filter((r) => r.status === status) : requests;
      return HttpResponse.json({ items, total: items.length });
    }),
    http.get(`${CODE_REQUESTS_URL}/:id`, ({ request }) => {
      const id = Number(new URL(request.url).pathname.split('/').pop());
      return HttpResponse.json(requests.find((r) => r.id === id) ?? requests[0]);
    }),
    http.post(CODE_DICT_URL, async ({ request }) => {
      const body = (await request.json()) as Record<string, unknown>;
      posts.push({ url: request.url, body });
      return HttpResponse.json({ id: 9, dict_type: 'equ_name', version: 'v3', added_codes_json: '[]' }, { status: 201 });
    }),
    http.post(`${CODE_REQUESTS_URL}/:id/:action`, async ({ request }) => {
      posts.push({ url: request.url, body: (await request.json().catch(() => ({}))) as Record<string, unknown> });
      return HttpResponse.json(requests[0]);
    }),
  );
  return { rows, requests, posts };
}

async function renderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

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

// ---------------------------------------------------------------------------
// ① 按权限键裁剪（不是按角色名）
// ---------------------------------------------------------------------------

describe('FR-109 按钮裁剪按权限键而不是角色名', () => {
  it('shows approve/reject for types:write and hides write actions without resources:write', async () => {
    wiring({ objs: APPROVER_WITHOUT_WRITE_OBJS });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    // 没有 resources:write → 新建按钮不渲染（不是禁用）。
    expect(screen.queryByTestId('code-request-create')).not.toBeInTheDocument();

    // 打开一张别人提的单：有 types:write 且不是申请人 → 通过 / 驳回都在。
    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    expect(within(detail).getByTestId('code-request-approve')).toBeInTheDocument();
    expect(within(detail).getByTestId('code-request-reject')).toBeInTheDocument();

    // 同期没有 resources:write → 提交 / 取消 / 编辑都不渲染。
    expect(within(detail).queryByTestId('code-request-send')).not.toBeInTheDocument();
    expect(within(detail).queryByTestId('code-request-cancel')).not.toBeInTheDocument();
    expect(within(detail).queryByTestId('code-request-update')).not.toBeInTheDocument();
  });

  it('hides approve/reject when types:write is missing even for resources:write (S cannot approve)', async () => {
    wiring({ objs: S_OBJS });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    const detail = await screen.findByTestId('code-request-detail');
    expect(within(detail).queryByTestId('code-request-approve')).not.toBeInTheDocument();
    expect(within(detail).queryByTestId('code-request-reject')).not.toBeInTheDocument();
    expect(within(detail).getByText(/types:write/)).toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// ② 乐观锁取"当前最新版本"
// ---------------------------------------------------------------------------

describe('FR-109 字典乐观锁', () => {
  it('sends the latest version as expected_version (v2 wins over v1 in any order)', async () => {
    // 刻意按**升序**给：如果实现取的是列表首个元素（而不是最新的那一版），
    // 这里会发出 expected_version=v1，后端就会 409 —— 该断言就是那个 bug 的哨兵。
    const { posts } = wiring({
      versions: {
        items: [
          { id: 1, dict_type: 'equ_name', version: 'v1', added_codes_json: '[{"code":"SB010","name":"射流风机"}]', effective_at: '2026-12-01T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: '', created_at: '2026-12-01T00:00:00+08:00', updated_at: '2026-12-01T00:00:00+08:00' },
          { id: 8, dict_type: 'equ_name', version: 'v2', added_codes_json: '[{"code":"SB020","name":"高清摄像机"}]', effective_at: '2026-12-10T00:00:00+08:00', owner_id: 1, owner: 'admin', remark: '', created_at: '2026-12-10T00:00:00+08:00', updated_at: '2026-12-10T00:00:00+08:00' },
        ],
        total: 2,
      },
    });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-dict-add')); });
    await act(async () => { await user.type(screen.getByTestId('code-dict-add-code'), 'SB900'); });
    await act(async () => { await user.type(screen.getByTestId('code-dict-add-name'), '新增设备'); });
    await act(async () => { await user.click(screen.getByTestId('code-dict-add-submit')); });

    await screen.findByTestId('code-dict-version-table');
    const call = posts.find((p) => p.url.includes('/code-dict/versions'));
    expect(call?.body.expected_version).toBe('v2');
  });
});

// ---------------------------------------------------------------------------
// ③ 英文界面：新文案必须是英文
// ---------------------------------------------------------------------------

describe('FR-109 英文界面文案', () => {
  it('renders the ledger badge and the code tab in English', async () => {
    wiring({
      locale: 'en-US',
      rows: [resourceRow({
        id: 5, resource_code: 'PENDING-CR-20261217-0001-01', name: 'Draft asset',
        lifecycle_state: 'planning', code_state: 'pending',
      })],
    });
    const user = userEvent.setup();
    await renderPage();

    expect((await screen.findAllByTestId('code-pending-badge')).length).toBeGreaterThan(0);
    expect(screen.getAllByTestId('code-pending-badge')[0]).toHaveTextContent('Pending code');

    await openCodeTab(user);
    expect(screen.getByTestId('code-request-create')).toHaveTextContent('New request');
    expect(screen.getByTestId('code-query-export')).toHaveTextContent('Export code list');

    // 列表里的超时徽标（英文）。
    expect(screen.getAllByTestId('code-request-overdue')[0]).toHaveTextContent('Approval overdue');
  });

  it('renders the overdue badge inside the request detail in English too', async () => {
    wiring({ locale: 'en-US' });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByText('CR-20261217-0001')); });
    await screen.findByTestId('code-request-detail');
    const chip = await screen.findByTestId('code-request-overdue-detail');
    expect(chip.textContent ?? '').toMatch(/overdue/i);
    expect(chip.textContent ?? '').not.toMatch(/[\u4e00-\u9fff]/);
  });
});

// ---------------------------------------------------------------------------
// ③b 表单可访问性：每个 <label for> 都要指向真实控件
// ---------------------------------------------------------------------------

describe('FR-109 表单标签关联', () => {
  const danglingIn = (root: HTMLElement) => {
    const out: string[] = [];
    root.querySelectorAll('label[for]').forEach((l) => {
      const target = l.getAttribute('for') ?? '';
      if (target && !document.getElementById(target)) out.push(target);
    });
    return out;
  };

  it('points every label[for] in the request form at a real control', async () => {
    wiring({ objs: A_OBJS });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-request-create')) });
    const form = await screen.findByTestId('code-request-drawer');
    expect(danglingIn(form)).toEqual([]);
  });

  it('points every label[for] in the dictionary modal at a real control', async () => {
    wiring({ objs: A_OBJS });
    const user = userEvent.setup();
    await renderPage();
    await openCodeTab(user);

    await act(async () => { await user.click(await screen.findByTestId('code-dict-add')) });
    const modal = await screen.findByTestId('code-dict-add-type');
    expect(danglingIn(modal.parentElement as HTMLElement)).toEqual([]);
  });
});

// ---------------------------------------------------------------------------
// ④ 与后端口径一致
// ---------------------------------------------------------------------------

describe('FR-109 与后端同口径', () => {
  const BACKEND_CODES = [
    'mechops.code_self_approval', 'mechops.code_approve_forbidden', 'mechops.code_dom_forbidden',
    'mechops.code_export_forbidden', 'mechops.code_request_state_invalid', 'mechops.code_dict_duplicate',
    'mechops.code_dict_version_conflict', 'mechops.code_not_approved', 'mechops.code_dict_missing',
  ];

  it('maps every backend business code to a readable sentence in both languages', () => {
    for (const code of BACKEND_CODES) {
      const pair = CODE_REQUEST_ERROR_TEXT[code];
      expect(pair, `缺少 ${code} 的文案`).toBeDefined();
      expect(pair[0]).not.toBe('');
      expect(pair[1]).not.toBe('');
      // 英文文案里不该残留中文（中英混排会被当成漏翻）。
      expect(pair[1]).not.toMatch(/[\u4e00-\u9fff]/);
      // 英文文案必须是"句子"而不是把 code 原样吐出来。
      expect(pair[1]).not.toContain('mechops.code_');
      expect(codeRequestErrorText({ code }, trZh)).toBe(pair[0]);
      expect(codeRequestErrorText({ code }, trEn)).toBe(pair[1]);
    }
    // 未收录的码返回空串 → 调用方回落 errorText（不吞错、不硬编）。
    expect(codeRequestErrorText({ code: 'mechops.something_new' }, trZh)).toBe('');
    expect(codeRequestErrorText(new Error('boom'), trZh)).toBe('');
  });

  it('validates province codes the same way the backend pattern does', () => {
    // 与后端 biz.ProvinceCodePattern 同一批用例（后端那批在 Go 侧已实跑）。
    expect(validateProvinceCode('XT5-SB010-ST-T01-0001')).toBe(true);
    expect(validateProvinceCode('XT9-SB031-ST-C01-9999')).toBe(true);
    expect(validateProvinceCode('XT2-SB031-AZ123456-0007')).toBe(true);
    expect(validateProvinceCode('  XT1-SB002-ST-01L1-0001  ')).toBe(true);
    // 占位码绝不匹配（R-109-4 的结构性保证在两侧都成立）。
    expect(validateProvinceCode('PENDING-CR-20261217-0001-01')).toBe(false);
    // 五位数 / 非闭集系统码 / 乱码。
    expect(validateProvinceCode('XT5-SB010-ST-T01-00001')).toBe(false);
    expect(validateProvinceCode('XT6-SB010-ST-T01-0001')).toBe(false);
    expect(validateProvinceCode('XT5-SB10-ST-T01-0001')).toBe(false);
    expect(validateProvinceCode('')).toBe(false);
  });

  it('treats a row without code_state as approved (legacy rows are never drafts)', () => {
    expect(isPendingCodeDraft({})).toBe(false);
    expect(isPendingCodeDraft({ code_state: '' })).toBe(false);
    expect(isPendingCodeDraft({ code_state: 'approved' })).toBe(false);
    expect(isPendingCodeDraft({ code_state: 'pending' })).toBe(true);
    expect(isPendingCodeDraft(null)).toBe(false);
    expect(isPendingCodeDraft(undefined)).toBe(false);
  });

  it('decides action availability from state + permission only', () => {
    const submitted = requestView({ status: 'submitted', allowed_next: ['approved', 'rejected', 'cancelled'] });
    // 四眼：same applicant id → cannot approve；not the applicant → can.
    expect(canApproveNow(submitted, true, submitted.applicant_id)).toBe(false);
    expect(canApproveNow(submitted, true, 999)).toBe(true);
    expect(canApproveNow(submitted, false)).toBe(false);
    expect(canApproveNow(requestView({ status: 'draft' }), true)).toBe(false);
    // 提交 / 取消只看状态与写权。
    expect(canSubmitNow(requestView({ status: 'draft' }), true)).toBe(true);
    expect(canSubmitNow(requestView({ status: 'rejected' }), true)).toBe(true);
    expect(canSubmitNow(requestView({ status: 'draft' }), false)).toBe(false);
    expect(canCancelNow(requestView({ status: 'draft' }), true)).toBe(true);
    expect(canCancelNow(requestView({ status: 'approved', allowed_next: [] }), true)).toBe(false);
    expect(canCancelNow(requestView({ status: 'draft' }), false)).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// ⑤ 台账侧：只给待赋码草稿打徽标；存量行不打；省标字段只读展示
// ---------------------------------------------------------------------------

describe('FR-109 台账侧的省标展示与草稿徽标', () => {
  it('never badges a legacy row that has no code_state, and shows std_status/legacy_code read-only', async () => {
    const legacyRow = resourceRow({
      id: 7, resource_code: 'CAM-OLD-7', name: '存量摄像机', lifecycle_state: 'retired',
      legacy_code: 'CAM-OLD-7', std_status: '3', code_state: undefined,
    });
    wiring({ rows: [legacyRow] });
    const user = userEvent.setup();
    await renderPage();

    expect(await screen.findByText('存量摄像机')).toBeInTheDocument();
    // 缺 code_state 的存量行不能被打成"待审批赋码"（后端把空串当 approved）。
    expect(screen.queryByTestId('code-pending-badge')).not.toBeInTheDocument();

    await act(async () => { await user.click(screen.getByText('存量摄像机')); });
    const drawer = await screen.findByRole('dialog');
    await act(async () => { await user.click(within(drawer).getByRole('tab', { name: '资产信息' })) });
    const block = await within(drawer).findByTestId('resource-province-block');
    expect(block).toHaveTextContent('CAM-OLD-7');
    // std_status=3 → 「报废」；且该块是只读展示（没有输入框）。
    expect(block).toHaveTextContent('报废');
    expect(within(block).queryByRole('textbox')).not.toBeInTheDocument();
  });

  it('keeps →已采购 available for a planning pending draft but drops →在役', async () => {
    wiring({
      rows: [resourceRow({
        id: 5, resource_code: 'PENDING-CR-20261217-0001-01', name: '待赋码风机',
        lifecycle_state: 'planning', code_state: 'pending',
      })],
    });
    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('待赋码风机')).toBeInTheDocument();

    await act(async () => { await user.click(await screen.findByRole('button', { name: /变更生命周期/ })) });
    expect(await screen.findByText(/不得进入在役（in_service）/)).toBeInTheDocument();
    await act(async () => { await user.click(screen.getByRole('combobox', { name: '目标生命周期' })) });
    const options = screen.getAllByRole('option').map((o) => o.textContent ?? '').join('|');
    // planning 的两条出边：purchased（可走）/ retired（可走）；in_service 本来不在表里，
    // 这里要证明的是"过滤只摘 in_service，不会把采购也一起摘掉"。
    expect(options).toContain('已采购');
    expect(options).toContain('已退役');
    expect(options).not.toContain('在役');
  });
});
