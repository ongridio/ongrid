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
// r3 / QA-2 的**独立**验收（QA）：资源详情抽屉的审计区按**资源所在中心**求值
//
// 症状（47 实测，O-11 的镜像）：混角色账号（Q1=S / Q2=V）打开 Q2 中心的资源
// 详情时，并集里有 `mechops:audit:list`（来自 Q1）→ 抽屉发出 `GET /audit/resource/{id}`
// → 后端 403 → 页面上一行红色 forbidden。那不是系统故障，是权限事实。
//
// 验收口径（docs/15 §3.4）：**只断言"有没有发请求"与既有 testid**，不断言错误码名
// （docs/13 §15.4）。三组：
//
//	① 资源在 Q2（V）→ 不发请求 + 渲染 timeline-audit-no-permission
//	② 同一份 view，资源在 Q1（S）→ 发请求 + 时间线渲染
//	③ 资源所在中心不在 objs_by_dom 里 → 退回并集（发请求）：老后端 / 无角色中心
//
// 本文件用自己的中心码（dom:qa-r3-1/2/3）与自己的行数据，不复用工程师的
// ResourceDetailAudit.test.tsx 夹具。
// ---------------------------------------------------------------------------

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const AUDIT_URL = '/api/v1/mechops/audit/resource/1';
const METRIC_DEFS_URL = '/api/v1/mechops/metric-defs';

const Q1 = 'dom:qa-r3-1'; // S（并集里的 audit:list 来自这里）
const Q2 = 'dom:qa-r3-2'; // V
const Q3 = 'dom:qa-r3-3'; // 组织上属于、但没 mechops 角色（不在 objs_by_dom 里）

const BASE_OBJS = [
  'mechops:resources:list', 'mechops:resources:write', 'mechops:ledger:write',
  'mechops:status:manual', 'mechops:collect:write',
];
const AUDIT_KEY = 'mechops:audit:list';

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_id: number; site_code: string; section_code: string; dom: string; status: string;
  lifecycle_state: string; enabled: boolean; created_at: string; updated_at: string;
};

function qaRow(dom: string): Row {
  return {
    id: 1, resource_code: 'QA-FAN-001', name: '蜀山隧道 1# 射流风机', resource_type: 'tunnel_device',
    subtype: 'ventilation', site_id: 3, site_code: 'ST-T01', section_code: 'SEC-QA', dom,
    status: 'online', lifecycle_state: 'in_service', enabled: true,
    created_at: '2026-02-03T00:00:00+08:00', updated_at: '2026-02-03T00:00:00+08:00',
  };
}

const QA_TIMELINE = {
  resource: qaRow(Q1),
  status_history: [{
    id: 21, resource_id: 1, from_status: 'online', to_status: 'offline',
    reachability: 'unreachable', health: 'degraded', availability: 'down',
    reason_code: 'qa_sample_lost', source: 'edge_sample', observed_at: '2026-12-18T01:00:00Z',
  }],
  audit: [{
    id: 31, occurred_at: '2026-12-18T01:05:00Z', user_email: 'ops@example.test',
    action: 'mechops_status_manual', resource_type: 'mechops_resource', resource_id: '1',
    status: 'success', dom: Q1, trace: '',
  }],
};

/**
 * qaPerms 是混角色 view：并集**有** audit:list（来自 Q1），只有 Q1 的按中心列表有。
 * `extraUnion: true` 时把 audit:list 放进并集（与后端并集口径一致）。
 */
function qaPerms() {
  return {
    doms: [Q1, Q2, Q3],
    // 并集里有 audit:list —— 只看并集的实现会让 Q2 也"有权限"，这正是要被拦的。
    objs: [...BASE_OBJS, AUDIT_KEY],
    objs_by_dom: {
      [Q1]: [...BASE_OBJS, AUDIT_KEY],
      [Q2]: [...BASE_OBJS],
    },
    roles: { [Q1]: 'mechops_section', [Q2]: 'mechops_viewer' },
    mixed_roles: true,
    menu: [{
      key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list',
      can_read: true, can_write: true,
    }],
  };
}

/** qaWire 挂起台账与抽屉的端点，返回这两个请求计数（"没发请求"只能靠计数证明）。 */
function qaWire(opts: { dom: string; perm?: Record<string, unknown> }) {
  const rows = [qaRow(opts.dom)];
  const auditCalls: string[] = [];
  const metricDefsCalls: string[] = [];

  server.use(
    http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(opts.perm ?? qaPerms())),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: rows, total: rows.length })),
    http.get(`${RESOURCES_URL}/:id/changes`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${RESOURCES_URL}/:id/context`, () => HttpResponse.json({ fa: [], open_alerts: 0, open_orders: 0 })),
    http.get(`${RESOURCES_URL}/:id/lifecycle-impact`, () => HttpResponse.json({
      collect_targets: [], fas: [], open_orders: 0, open_alerts: 0,
    })),
    http.get('/api/v1/mechops/resources/ops-summary', () => HttpResponse.json({}, { status: 404 })),
    http.get(METRIC_DEFS_URL, ({ request }) => {
      metricDefsCalls.push(request.url);
      return HttpResponse.json({ items: [], total: 0 });
    }),
    http.get(AUDIT_URL, ({ request }) => {
      auditCalls.push(request.url);
      return HttpResponse.json(QA_TIMELINE);
    }),
  );
  return { auditCalls, metricDefsCalls };
}

async function qaRenderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

async function qaOpenDrawer(user: ReturnType<typeof userEvent.setup>) {
  await act(async () => { await user.click(await screen.findByText('蜀山隧道 1# 射流风机')); });
  return screen.findByRole('dialog');
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'qa-r3-token', refreshToken: null, email: 'qa@example.com', role: 'user' });
});

afterEach(() => { vi.restoreAllMocks(); });

describe('按中心的审计权限（r3 QA 独立验收）', () => {
  it('① 资源在 V 中心（Q2）→ 不发 /audit/resource 且显示无权限说明', async () => {
    const { auditCalls, metricDefsCalls } = qaWire({ dom: Q2 });
    const user = userEvent.setup();
    await qaRenderPage();
    const drawer = await qaOpenDrawer(user);

    expect(await within(drawer).findByTestId('timeline-audit-no-permission'))
      .toHaveTextContent('当前账号没有审计查看权限（mechops:audit:list），状态时间线与变更留痕不展示。');
    // 请求计数：一次都没发（后端必然 403，没必要打）。
    expect(auditCalls).toHaveLength(0);
    // 不该出现 forbidden（权限事实不能渲染成系统故障）。
    expect(drawer.textContent ?? '').not.toMatch(/forbidden/i);
    // 其它东西不受影响：指标词典照常加载、「状态时间线」页签仍在。
    expect(metricDefsCalls.length).toBeGreaterThan(0);
    expect(within(drawer).getByRole('tab', { name: '状态时间线' })).toBeInTheDocument();
  });

  it('② 同一份 view，资源在 S 中心（Q1）→ 发请求并渲染时间线', async () => {
    // 只换资源所在中心（perm 完全相同）：答案必须翻转 —— 这才证明"按中心"生效，
    // 而不是"把审计一起砍了"。
    const { auditCalls } = qaWire({ dom: Q1 });
    const user = userEvent.setup();
    await qaRenderPage();
    const drawer = await qaOpenDrawer(user);

    expect(await within(drawer).findByText('在线 → 离线')).toBeInTheDocument();
    expect(within(drawer).getByText(/qa_sample_lost/)).toBeInTheDocument();
    expect(within(drawer).getByText('mechops_status_manual')).toBeInTheDocument();
    expect(auditCalls).toHaveLength(1);
    expect(within(drawer).queryByTestId('timeline-audit-no-permission')).not.toBeInTheDocument();
    expect(drawer.textContent ?? '').not.toMatch(/forbidden/i);
  });

  it('③ 资源中心不在 objs_by_dom 里（Q3）→ 退回并集（发请求）', async () => {
    // 老后端（r48）不回 objs_by_dom / 无 mechops 角色的中心：两种都走"退回并集"，
    // 观感必须与改动前一致 —— 并集里有键就发请求。
    const { auditCalls } = qaWire({ dom: Q3 });
    const user = userEvent.setup();
    await qaRenderPage();
    const drawer = await qaOpenDrawer(user);

    expect(await within(drawer).findByText('在线 → 离线')).toBeInTheDocument();
    expect(auditCalls).toHaveLength(1);
    expect(within(drawer).queryByTestId('timeline-audit-no-permission')).not.toBeInTheDocument();
  });
});
