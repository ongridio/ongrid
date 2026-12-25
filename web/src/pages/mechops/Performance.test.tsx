import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import { performanceExportUrl } from '@/api/mechops';
import MeChopsPerformance from './Performance';
import { MechopsPageGuard } from './PageGuard';

// ---------------------------------------------------------------------------
// T-54 / FR-704 绩效五维：四条断言，钉的是**验收项**而不是样式。
//
//  ① 五维矩阵真的渲染出来（五个维度 × 六指标 + 每个维度的合计），并且
//     页面自己复核"五个维度的合计逐列相等" —— 只在响应里断言的不变量用户看不见。
//  ② 锁定是真的发 POST /performance/locks，且发出去的 period/scope 就是当前
//     视图那一个（锁错周期比锁不上更糟）。
//  ③ 已锁的周期不再给"锁定"按钮（重复锁是 409），并把 **drift** 显式说出来
//     —— "锁后又有 3 张单被改动"必须是可见的，否则月报和现场对不上账。
//  ④ **V 角色进不来**：没有 mechops:performance:list 时整页 403 空态（PRD
//     P0-3.1/3.2）。这一条走的是 T-51 的 MechopsPageGuard，不是页面自己画的。
// ---------------------------------------------------------------------------

const PERF_URL = '/api/v1/mechops/performance';
const LOCKS_URL = '/api/v1/mechops/performance/locks';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

const metrics = {
  received: 10,
  timeliness: { num: 8, den: 10, rate_bp: 8000 },
  repair: { num: 9, den: 10, rate_bp: 9000 },
  rework: { num: 1, den: 10, rate_bp: 1000 },
  handle: { num: 100, den: 10, minutes: 10 },
  availability: { num: 95, den: 100, rate_bp: 9500, clipped: false },
};

const additive = {
  received: 10, cancelled: 0, resolved: 10, sla_judgeable: 10, sla_met: 9,
  labeled: 10, rework_yes: 1, repair_minutes_sum: 100, avail_up_cnt: 95, avail_total_cnt: 100,
  cost_complete_n: 0, cost_complete_cent: 0, cost_closed_n: 0, cost_known_cent: 0,
};

const DIMS: [string, string, string][] = [
  ['center', '中心', 'G3'],
  ['team', '班组', '机电一组'],
  ['contractor', '外委', '某外委'],
  ['supplier', '供应商', '某供应商'],
  ['manufacturer', '制造商', '某制造商'],
];

function view(over: Record<string, unknown> = {}) {
  return {
    period_key: '2026-11',
    period_from: '2026-11-01T00:00:00Z',
    period_to: '2026-12-01T00:00:00Z',
    scope_key: 'all',
    source: 'live',
    locked: false,
    locked_at: null,
    locked_by: null,
    as_of: '2026-12-01T00:00:00Z',
    cohort: { received: 10, cancelled: 0, effective: 10 },
    metrics,
    // 五个维度的 total 逐列相等 —— 这正是"五维之和 = 总量"的可见那一半。
    dimensions: DIMS.map(([dim, label, bucketLabel]) => ({
      dim,
      label,
      buckets: [{ bucket: 'b1', label: bucketLabel, additive, metrics }],
      total: { additive, metrics },
    })),
    labeled_ratio: { num: 10, den: 10, rate_bp: 10000 },
    drift: { since: null, orders: 0, stale: false },
    availability_clipped: false,
    ...over,
  };
}

function permissionPayload(canRead: boolean) {
  return {
    doms: ['dom:G3'],
    objs: canRead ? ['mechops:performance:list'] : ['mechops:orders:list'],
    menu: [
      { key: 'overview', path: '/mechops/overview', obj_act: 'mechops:status:list', can_read: true, can_write: false },
      { key: 'performance', path: '/mechops/performance', obj_act: 'mechops:performance:list', can_read: canRead, can_write: canRead },
    ],
    role: canRead ? 'mechops_admin' : 'mechops_field',
    roles: {},
    mixed_roles: false,
  };
}

function renderPage() {
  return render(
    <MemoryRouter initialEntries={['/mechops/performance']}>
      <MeChopsPerformance />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
  server.use(
    http.get('/api/v1/chat/sessions', () => HttpResponse.json({ items: [], total: 0 })),
    http.get('/api/v1/system-settings', () => HttpResponse.json({ items: [], total: 0 })),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionPayload(true))),
  );
});

describe('机电运维绩效五维', () => {
  it('渲染五维矩阵、六指标与合计，并复核"五维之和 = 总量"', async () => {
    server.use(http.get(PERF_URL, () => HttpResponse.json(view())));
    renderPage();

    // 五个维度各一张表；每个维度都带一行"合计"。
    await waitFor(() => expect(screen.getAllByText('合计')).toHaveLength(5));
    for (const [, label] of DIMS) {
      expect(screen.getByText(label)).toBeInTheDocument();
    }
    // 六指标列头（每张表一份 + KPI 卡片上的同名标签）。
    for (const head of ['接报', '及时率', '修复率', '返修率', '可用率']) {
      expect(screen.getAllByText(head).length).toBeGreaterThan(0);
    }
    // 五维合计一致是页面**自己算出来**的，不是从响应里抄的一行文字。
    expect(screen.getByText('五维合计一致（五维之和 = 总量）')).toBeInTheDocument();
    // 速率是万分比渲染成百分比，0 分母是"没有样本"而不是 0%。
    expect(screen.getAllByText('90.00%').length).toBeGreaterThan(0);
    expect(screen.getByText('实时聚合（未锁定）')).toBeInTheDocument();
  });

  it('锁定会把当前周期与范围发出去，并被记成"已锁"', async () => {
    let locked: Record<string, unknown> | null = null;
    server.use(
      http.get(PERF_URL, () => HttpResponse.json(view())),
      http.post(LOCKS_URL, async ({ request }) => {
        locked = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json({
          period_key: '2026-11', scope_key: 'all', locked: true,
          locked_at: '2026-12-02T00:00:00Z', locked_by: 1, as_of: '2026-12-02T00:00:00Z', buckets: 25,
        });
      }),
    );
    renderPage();

    const user = userEvent.setup();
    await waitFor(() => expect(screen.getByText('实时聚合（未锁定）')).toBeInTheDocument());
    await user.click(screen.getByRole('button', { name: /锁定该周期/ }));

    await user.type(await screen.findByLabelText(/备注/), '十一月考核');
    await user.click(screen.getByRole('button', { name: '确认锁定' }));

    await waitFor(() => expect(locked).not.toBeNull());
    expect(locked).toEqual({ period: '2026-11', scope: 'all', note: '十一月考核' });
    expect(await screen.findByText(/已锁定 2026-11 \/ all（写入 25 行快照）/)).toBeInTheDocument();
  });

  it('已锁周期不再给锁定入口，并把锁后 drift 显出来', async () => {
    server.use(
      http.get(PERF_URL, () =>
        HttpResponse.json(
          view({
            source: 'snapshot',
            locked: true,
            locked_at: '2026-12-02T00:00:00Z',
            locked_by: 1,
            drift: { since: '2026-12-02T00:00:00Z', orders: 3, stale: true },
          }),
        ),
      ),
    );
    renderPage();

    await waitFor(() => expect(screen.getByText('已锁快照')).toBeInTheDocument());
    // 重复锁是 409 —— 与其让用户点一下再看报错，不如不给这个入口。
    expect(screen.getByRole('button', { name: /锁定该周期/ })).toBeDisabled();
    // 锁后补录的单不进本期快照，但必须看得见（裁决 D-2）。
    expect(screen.getByText(/锁定后窗口内又有 3 张工单被改动/)).toBeInTheDocument();
  });

  it('已锁周期列表能打开，并显示快照行数', async () => {
    server.use(
      http.get(PERF_URL, () => HttpResponse.json(view({ locked: true, source: 'snapshot' }))),
      http.get(LOCKS_URL, () =>
        HttpResponse.json({
          items: [
            {
              period_key: '2026-11', period_from: '2026-11-01T00:00:00Z', period_to: '2026-12-01T00:00:00Z',
              scope_key: 'all', locked_at: '2026-12-02T00:00:00Z', locked_by: 7,
              as_of: '2026-12-02T00:00:00Z', buckets: 25,
            },
          ],
          total: 1,
        }),
      ),
    );
    renderPage();

    await waitFor(() => expect(screen.getByText('已锁快照')).toBeInTheDocument());
    await userEvent.setup().click(screen.getByRole('tab', { name: /已锁周期/ }));
    await waitFor(() => expect(screen.getByText('25')).toBeInTheDocument());
    expect(screen.getByText('#7')).toBeInTheDocument();
  });

  it('V 角色（没有 performance:list）进这一页是整页 403 空态', async () => {
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionPayload(false))),
      http.get(PERF_URL, () => HttpResponse.json({ code: 'mechops.forbidden' }, { status: 403 })),
    );
    render(
      <MemoryRouter initialEntries={['/mechops/performance']}>
        <Routes>
          <Route element={<MechopsPageGuard />}>
            <Route path="/mechops/performance" element={<MeChopsPerformance />} />
          </Route>
        </Routes>
      </MemoryRouter>,
    );

    expect(await screen.findByText('没有这个页面的访问权限')).toBeInTheDocument();
    // 无权限 ≠ 无数据：正文是说明书 §3.11 的原话（与区域级 403 逐字相同），
    // 缺的是哪个键由下面那行 obj:act 给出。
    expect(screen.getByText('无权限访问该资源，请联系管理员')).toBeInTheDocument();
    expect(screen.getByText(/mechops:performance:list/)).toBeInTheDocument();
    // 页面正文一次都不许渲染（否则就是"看起来坏了的界面"）。
    expect(screen.queryByText('五维矩阵')).not.toBeInTheDocument();
  });

  it('权限接口挂掉时（守卫 fail-open）接口 403 仍然给出权限说明，而不是"没有数据"', async () => {
    server.use(
      http.get(PERMISSIONS_URL, () => new HttpResponse('boom', { status: 500 })),
      http.get(PERF_URL, () => HttpResponse.json({ code: 'mechops.forbidden' }, { status: 403 })),
    );
    renderPage();

    expect(await screen.findByText('无权查看绩效')).toBeInTheDocument();
    expect(screen.getByText(/这是权限问题，不是没有数据/)).toBeInTheDocument();
  });

  it('导出地址带着当前周期与范围（未锁也允许导出，文件名带 -live）', () => {
    expect(performanceExportUrl({ period: '2026-11', scope: 'dom:G3' })).toBe(
      '/api/v1/mechops/performance/export?period=2026-11&scope=dom%3AG3',
    );
    expect(performanceExportUrl()).toBe('/api/v1/mechops/performance/export');
  });
});
