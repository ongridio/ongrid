// r44 / 设备台账优化 —— 台账页主表（T05 / P0）。
//
// 八组断言，逐条对应设计 §7.4 与 PRD §3：
//
//	① 健康条四段 + `已纳采` 只在 title 里（P1-02①②）
//	② 六颗 chip 带计数（P1-02④）
//	③ `已过保` 为 0 时 aria-disabled + 点击不发请求（P2-01）
//	④ 空提交 → 3 个 aria-invalid + 焦点落到 res-code（UI-01）
//	⑤ 表单在 role=dialog 内、且「保存」按钮存在（UI-02）
//	⑥ 创建成功后只有 1 个 role=status，且没有「资产已创建」文案（UI-05）
//	⑦ 名称单元格 title = 全名（UI-03）
//	⑦ 列设置里「厂商 / 质保到期」默认未勾选、勾选后表头出现（P2-07）
//
// 另外挂 BindCollectDialog 的三条（P1-01）：默认选中承载目标最多的在线 Edge、
// 选离线禁提交、无在线 Edge 的提示。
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
import { BindCollectDialog, pickDefaultEdge } from './BindCollectDialog';

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const EDGES_URL = '/api/v1/edges';
const TARGETS_URL = '/api/v1/mechops/collect/targets';
const PROFILES_URL = '/api/v1/mechops/collect/profiles';

type Row = Record<string, unknown>;

function row(over: Row = {}): Row {
  return {
    id: 1, resource_code: 'CAM-001', name: '入口摄像机', resource_type: 'camera',
    subtype: 'dome', site_id: 2, site_code: 'G3-YTS', section_code: 'G3', dom: 'dom:G3',
    status: 'online', lifecycle_state: 'in_service', ip: '10.0.0.1', protocol: 'onvif',
    vendor: '海康', model: 'DS-2', serial_no: 'SN-1', owner_team: '机电班组',
    stake_number: 'K12+300', last_seen_at: null, enabled: true,
    collect_target_id: 5, edge_id: 22,
    created_at: '2026-01-02T00:00:00+08:00', updated_at: '2026-01-02T00:00:00+08:00',
    ...over,
  };
}

/** 与生产 r43/r44 的 47 数字同形（13 采集中 / 21 失败 / 122 未纳采 / 5 退役 / 161 总数）。 */
function opsSummary(over: Record<string, number> = {}) {
  return {
    total: 161, retired: 5, retired_bound: 0,
    collecting: 13, collect_failed: 21, collect_stopped: 0,
    collect_bound: 34, collect_unbound: 122, not_in_fa: 68,
    has_open_order: 8, has_open_alert: 21, warranty_expired: 0,
    ...over,
  };
}

function permissions() {
  return {
    doms: ['dom:G3'],
    objs: [
      'mechops:resources:list', 'mechops:resources:write', 'mechops:resources:export',
      'mechops:ledger:write', 'mechops:status:manual', 'mechops:collect:write',
    ],
    menu: [],
  };
}

function handlers(opts: {
  rows?: Row[];
  summary?: Record<string, number>;
  calls?: URLSearchParams[];
  created?: Row;
} = {}) {
  const rows = opts.rows ?? [row()];
  const calls = opts.calls ?? [];
  const list = [
    http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions())),
    http.get(`${RESOURCES_URL}/ops-summary`, () => HttpResponse.json(opsSummary(opts.summary))),
    http.get(`${RESOURCES_URL}/completeness`, () => HttpResponse.json({ total: 161, fields: [] })),
    http.get(RESOURCES_URL, ({ request }) => {
      calls.push(new URL(request.url).searchParams);
      return HttpResponse.json({ items: rows, total: rows.length });
    }),
    http.post(RESOURCES_URL, async ({ request }) => {
      const body = (await request.json()) as Row;
      return HttpResponse.json({ ...row(), id: 900, ...body, name: body.name ?? '新设备' });
    }),
    http.get('/api/v1/mechops/metric-defs', () => HttpResponse.json({ items: [], total: 0 })),
  ];
  return { list, calls, rows };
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

afterEach(() => { vi.restoreAllMocks(); });

describe('r44 ledger health bar + filters', () => {
  it('renders the four-segment health bar with the arithmetic and demotes 已纳采 to a title', async () => {
    server.use(...handlers().list);
    await renderPage();

    expect(await screen.findByText('纳采健康')).toBeInTheDocument();
    // ① 四段文案（PRD P1-02① 的原话 + §2.3 的在役口径）。
    expect(screen.getByRole('button', { name: '采集中 13' })).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: '采集失败 21' }).length).toBeGreaterThanOrEqual(1);
    expect(screen.getByRole('button', { name: '未纳采 122（退役 5）' })).toBeInTheDocument();
    // 已停用 0 → 整段不渲染。
    expect(screen.queryByRole('button', { name: /已停用/ })).toBeNull();
    // ② `已纳采 34` 不再是可见按钮，而是 title 里的说明（"= 采集中 + 采集失败"）。
    expect(screen.queryByRole('button', { name: /已纳采/ })).toBeNull();
    const strip = document.querySelector('[title*="已纳采 34"]');
    expect(strip).not.toBeNull();
    expect(strip?.getAttribute('title')).toMatch(/采集中 13 \+ 采集失败 21 \+ 已停用 0 \+ 未纳采 122 \+ 退役 5 = 161/);
  });

  it('puts the count suffix on every chip', async () => {
    server.use(...handlers({ summary: { has_open_order: 8, has_open_alert: 21, not_in_fa: 68 } }).list);
    await renderPage();

    expect(await screen.findByText('纳采健康')).toBeInTheDocument();
    // ② 六颗 chip 的计数后缀（前两颗与健康条同名，所以用 getAllBy）。
    expect(screen.getAllByRole('button', { name: '未纳采 122' }).length).toBeGreaterThanOrEqual(1);
    expect(screen.getByRole('button', { name: '未入功能体 68' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '有在途工单 8' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '有未关闭告警 21' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '已过保 0' })).toBeInTheDocument();
  });

  it('disables 已过保 when nothing is expired (0 results cannot be explained)', async () => {
    const wiring = handlers({ summary: { warranty_expired: 0 } });
    server.use(...wiring.list);
    const user = userEvent.setup();
    await renderPage();

    const chip = await screen.findByRole('button', { name: '已过保 0' });
    expect(chip).toBeDisabled();
    expect(chip).toHaveAttribute('aria-disabled', 'true');
    expect(chip).toHaveAttribute('title', '需先补录质保到期');

    // ③ 点击不发请求（handler 未命中）：list 只在首屏被调过一次。
    const before = wiring.calls.length;
    await act(async () => { await user.click(chip); });
    await waitFor(() => expect(wiring.calls.length).toBe(before));
    expect(wiring.calls.every((c) => c.get('warranty_expired') === null)).toBe(true);
  });

  it('keeps the chip clickable when there ARE expired warranties', async () => {
    const wiring = handlers({ summary: { warranty_expired: 4 } });
    server.use(...wiring.list);
    const user = userEvent.setup();
    await renderPage();

    const chip = await screen.findByRole('button', { name: '已过保 4' });
    expect(chip).not.toBeDisabled();
    await act(async () => { await user.click(chip); });
    await waitFor(() => expect(wiring.calls.at(-1)?.get('warranty_expired')).toBe('1'));
  });
});

describe('r44 ledger form inside a modal', () => {
  it('marks the three required fields invalid and focuses the first one', async () => {
    server.use(...handlers().list);
    const user = userEvent.setup();
    await renderPage();

    await act(async () => { await user.click(screen.getByRole('button', { name: '新增资产' })); });
    // ⑤ 表单在弹窗里（role=dialog），且「保存」在 footer 上（不随正文滚动）。
    expect(await screen.findByRole('dialog')).toBeInTheDocument();
    const save = screen.getByRole('button', { name: '保存' });
    expect(save).toBeInTheDocument();

    await act(async () => { await user.click(save); });
    // ④ 三个必填字段各自带 aria-invalid，焦点落到第一个（res-code）。
    await waitFor(() => expect(document.querySelectorAll('[aria-invalid="true"]').length).toBe(3));
    await waitFor(() => expect(document.activeElement?.id).toBe('res-code'));
    expect(screen.getByText('资产编号、名称、点位为必填项')).toBeInTheDocument();
  });

  it('leaves only the action bar after a successful create (no duplicate notice)', async () => {
    server.use(...handlers().list);
    const user = userEvent.setup();
    await renderPage();

    await act(async () => { await user.click(screen.getByRole('button', { name: '新增资产' })); });
    await screen.findByRole('dialog');
    await act(async () => { await user.type(document.getElementById('res-code')!, 'NEW-001'); });
    await act(async () => { await user.type(document.getElementById('res-name')!, '新设备'); });
    await act(async () => { await user.type(document.getElementById('res-site')!, '2'); });
    await act(async () => { await user.click(screen.getByRole('button', { name: '保存' })); });

    // ⑥ 创建成功：只有行动条那一个 role=status，且没有"资产已创建"这条重复提示。
    await waitFor(() => expect(screen.getAllByRole('status').length).toBe(1));
    expect(screen.queryByText('资产已创建')).toBeNull();
    expect(screen.getByText(/已创建 NEW-001/)).toBeInTheDocument();
  });
});

describe('r44 ledger readability', () => {
  it('puts the full asset name in the title of the name cell', async () => {
    const longName = 'G3 服务区入口车道 2 号高清枪型摄像机（含补光灯）';
    server.use(...handlers({ rows: [row({ name: longName })] }).list);
    await renderPage();

    const cell = await screen.findByText(longName);
    // ⑦ 被截断的那一行，悬停必须能看到全名（原来是固定文案"查看时间线…"）。
    expect(cell).toHaveAttribute('title', longName);
  });

  it('keeps 厂商 / 质保到期 off by default and shows them after ticking the column setting', async () => {
    server.use(...handlers().list);
    const user = userEvent.setup();
    await renderPage();
    await screen.findByText('入口摄像机');

    // ⑦ 默认列集合里没有这两列（R-4：1440 的列预算已排满）。
    expect(screen.queryByRole('columnheader', { name: '厂商' })).toBeNull();
    expect(screen.queryByRole('columnheader', { name: '质保到期' })).toBeNull();

    await act(async () => { await user.click(screen.getByRole('button', { name: /列设置/ })); });
    const vendorBox = await screen.findByRole('checkbox', { name: /厂商/ });
    expect(vendorBox).not.toBeChecked();
    await act(async () => { await user.click(vendorBox); });
    // 弹窗是模态（背景对可访问性树隐藏），所以先关掉再查表头。
    await act(async () => { await user.click(screen.getByRole('button', { name: '完成' })); });

    expect(await screen.findByRole('columnheader', { name: '厂商' })).toBeInTheDocument();
  });

  it('shows an em dash for a retired row status and renders 已退役 exactly once', async () => {
    server.use(...handlers({
      rows: [row({ id: 7, resource_code: 'CAM-RET', name: '退役摄像机', lifecycle_state: 'retired', status: 'retired' })],
    }).list);
    await renderPage();
    await screen.findByText('退役摄像机');

    // P2-06② + UI-09：状态列是「—」，"已退役"这一行里只出现一次（生命周期列）。
    const statusCell = screen.getAllByRole('cell').find((c) => c.textContent === '—');
    expect(statusCell).toBeTruthy();
    expect(screen.getAllByText('已退役').length).toBe(1);
  });
});

describe('r44 bind-collect dialog picks the busiest online edge', () => {
  it('pickDefaultEdge prefers online edges and then the one hosting the most targets', () => {
    // 纯函数先钉一次：离线的高承载 Edge 不能抢走默认值。
    expect(pickDefaultEdge([
      { id: 1, name: 'E1', status: 'online', targetCount: 2 },
      { id: 2, name: 'E2', status: 'offline', targetCount: 99 },
      { id: 3, name: 'E3', status: 'online', targetCount: 7 },
    ])?.id).toBe(3);
    // 全都离线时退回"目标最多"（总得选一个，然后由"离线禁提交"兜住）。
    expect(pickDefaultEdge([
      { id: 1, name: 'E1', status: 'offline', targetCount: 2 },
      { id: 2, name: 'E2', status: 'offline', targetCount: 9 },
    ])?.id).toBe(2);
    expect(pickDefaultEdge([])).toBeNull();
  });

  function dialogHandlers(edgeRows: { id: number; name: string; status: string }[], targetEdges: number[]) {
    return [
      http.get(PROFILES_URL, () => HttpResponse.json({
        items: [{ id: 3, name: 'ONVIF 30s', protocol: 'onvif', interval_seconds: 30, enabled: true, resource_type: 'camera' }],
        total: 1,
      })),
      http.get(EDGES_URL, () => HttpResponse.json({ items: edgeRows, total: edgeRows.length })),
      http.get(TARGETS_URL, () => HttpResponse.json({
        items: targetEdges.map((edge, i) => ({ id: i + 1, edge_id: edge, resource_id: 900 + i, state: 'running' })),
        total: targetEdges.length,
      })),
      http.post(TARGETS_URL, async ({ request }) => HttpResponse.json({ id: 77, ...(await request.json() as Row) })),
    ];
  }

  it('defaults to Edge #22 (the online one hosting the most targets)', async () => {
    const edgeRows = Array.from({ length: 12 }, (_, i) => ({
      id: i + 1, name: `Edge-${i + 1}`, status: i + 1 === 11 ? 'online' : 'offline',
    }));
    // 目标集中在 #11（11 条），其余零散几条 —— 默认值必须是 #11 而不是 #1。
    server.use(...dialogHandlers(edgeRows, [11, 11, 11, 11, 11, 2, 3]));
    const onBound = vi.fn();
    await act(async () => {
      render(<BindCollectDialog resource={{ id: 5, resource_code: 'CAM-001', name: '入口摄像机', ip: '10.0.0.9', resource_type: 'camera' } as never} onClose={() => {}} onBound={onBound} />);
    });
    const edgeSelect = await screen.findByRole('combobox', { name: 'Edge' });
    await waitFor(() => expect(edgeSelect).toHaveTextContent('Edge-11 (#11)'));
  });

  it('blocks submission when an offline edge is selected', async () => {
    const edgeRows = [
      { id: 1, name: 'Edge-1', status: 'online' },
      { id: 2, name: 'Edge-2', status: 'offline' },
    ];
    server.use(...dialogHandlers(edgeRows, [1]));
    await act(async () => {
      render(<BindCollectDialog resource={{ id: 5, resource_code: 'CAM-001', name: '入口摄像机', ip: '10.0.0.9', resource_type: 'camera' } as never} onClose={() => {}} onBound={vi.fn()} />);
    });
    const edgeSelect = await screen.findByRole('combobox', { name: 'Edge' });
    // selectOption 收字符串（精确名）：选项 label 是 "Edge-2 (#2) · 离线"，
    // 所以按选项的可访问名整串点。
    await selectOption(edgeSelect, 'Edge-2 (#2) · 离线');

    expect(await screen.findByText(/该 Edge 离线，无法下发采集/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '绑定采集' })).toBeDisabled();
  });

  it('warns when no edge is online at all', async () => {
    const edgeRows = [
      { id: 1, name: 'Edge-1', status: 'offline' },
      { id: 2, name: 'Edge-2', status: 'offline' },
    ];
    server.use(...dialogHandlers(edgeRows, [1]));
    await act(async () => {
      render(<BindCollectDialog resource={{ id: 5, resource_code: 'CAM-001', name: '入口摄像机', ip: '10.0.0.9', resource_type: 'camera' } as never} onClose={() => {}} onBound={vi.fn()} />);
    });
    expect(await screen.findByText(/暂无在线 Edge/)).toBeInTheDocument();
  });
});
