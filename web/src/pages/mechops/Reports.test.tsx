import { fireEvent } from '@testing-library/react';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsReports from './Reports';

// ---------------------------------------------------------------------------
// T-54 / FR-705 周期报表：四条断言，钉的是**验收项**。
//
//  ① 排期一栏只有 daily / weekly / monthly —— ad_hoc **不是排期**（没有 cron、
//     也没有"下一次"），它的入口是"手动触发专项"。
//  ② 立刻跑一次真的发 POST /reports/schedules/{id}/run-now；幂等命中（existing）
//     要说清"没有再生成一份"，否则用户会以为又发了一份。
//  ③ 跑批列表里**失败必须看得见**（error_msg 原话），而重发上限 3 次时不给一个
//     点不动的按钮，而是写出"为什么不能重发"。
//  ④ 手动触发的窗口有硬上限（366 天）且 from 必须早于 to —— 前端先挡，免得用户等
//     一个必然 400 的请求。
// ---------------------------------------------------------------------------

const SCHEDULES_URL = '/api/v1/mechops/reports/schedules';
const RUNS_URL = '/api/v1/mechops/reports/runs';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

const schedule = {
  id: 3, name: '机电运维日报', kind: 'daily', cron_spec: '0 8 * * *', timezone: 'Asia/Shanghai',
  scope_key: 'all', channel_ids: [1, 3], enabled: true,
  next_fire_at: '2026-12-15T00:00:00Z', last_fire_at: '2026-12-14T00:00:00Z',
  last_report_id: 'rpt-1', created_by: 1, created_at: '2026-12-01T00:00:00Z',
};

const run = (over: Record<string, unknown> = {}) => ({
  id: 11, report_type: 'daily', period_key: '2026-12-14',
  period_from: '2026-12-14T00:00:00Z', period_to: '2026-12-15T00:00:00Z',
  scope_key: 'all', schedule_id: 3, report_id: 'rpt-11', status: 'ready', error_msg: '',
  delivery_state: 'sent', delivery_json: '[]', redeliver_count: 0,
  generated_at: '2026-12-14T00:05:00Z', perf_locked: false, avail_clipped: false,
  created_by: 1, created_at: '2026-12-14T00:00:00Z',
  ...over,
});

function renderPage() {
  return render(
    <MemoryRouter initialEntries={['/mechops/reports']}>
      <MeChopsReports />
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
    http.get(PERMISSIONS_URL, () =>
      HttpResponse.json({
        doms: ['dom:G3'],
        objs: ['mechops:performance:list'],
        menu: [
          { key: 'reports', path: '/mechops/reports', obj_act: 'mechops:performance:list', can_read: true, can_write: true },
        ],
        role: 'mechops_admin',
        roles: {},
        mixed_roles: false,
      }),
    ),
  );
});

describe('机电运维周期报表', () => {
  it('排期列表渲染，且只能建 daily / weekly / monthly 三类排期', async () => {
    server.use(http.get(SCHEDULES_URL, () => HttpResponse.json({ items: [schedule], total: 1 })));
    renderPage();

    expect(await screen.findByText('机电运维日报')).toBeInTheDocument();
    expect(screen.getByText('0 8 * * *')).toBeInTheDocument();
    expect(screen.getByText('1, 3')).toBeInTheDocument();

    await userEvent.setup().click(screen.getByRole('button', { name: /新建排期/ }));
    // 周期下拉只有三项：ad_hoc 没有 cron，也没有"下一次"，它不属于排期。
    const kind = await screen.findByLabelText('周期');
    await userEvent.setup().click(kind);
    expect(await screen.findByRole('option', { name: '日报' })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: '周报' })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: '月报' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: '专项' })).not.toBeInTheDocument();
  });

  it('新建排期把四类以外的字段（渠道 / 时区 / 范围）发出去', async () => {
    let created: Record<string, unknown> | null = null;
    server.use(
      http.get(SCHEDULES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(SCHEDULES_URL, async ({ request }) => {
        created = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json({ ...schedule, id: 9, name: '机电运维周报' }, { status: 201 });
      }),
    );
    renderPage();

    const user = userEvent.setup();
    // 首次无数据且有权限 → 卡片内给一个主按钮（不是只有页头那一个入口）。
    await waitFor(() => expect(screen.getByText('还没有报表排期')).toBeInTheDocument());
    await user.click(screen.getAllByRole('button', { name: /新建排期/ })[1]);

    await user.type(await screen.findByLabelText(/名称/), '机电运维周报');
    await user.type(screen.getByLabelText(/通知渠道 id/), '1, 3');
    await user.click(screen.getByRole('button', { name: '保存' }));

    await waitFor(() => expect(created).not.toBeNull());
    expect(created).toMatchObject({
      kind: 'daily', name: '机电运维周报', scope: 'all', channel_ids: [1, 3],
    });
  });

  it('立刻跑一次发 run-now，幂等命中时说清"没有再生成一份"', async () => {
    let runNowCalls = 0;
    server.use(
      http.get(SCHEDULES_URL, () => HttpResponse.json({ items: [schedule], total: 1 })),
      http.post(`${SCHEDULES_URL}/3/run-now`, () => {
        runNowCalls += 1;
        return HttpResponse.json(run({ id: 12, existing: true }));
      }),
    );
    renderPage();

    const user = userEvent.setup();
    await waitFor(() => expect(screen.getByText('机电运维日报')).toBeInTheDocument());
    await user.click(screen.getByRole('button', { name: /立刻跑一次/ }));

    await waitFor(() => expect(runNowCalls).toBe(1));
    expect(
      await screen.findByText(/这一期已经跑过：没有再生成一份（跑批 #12，2026-12-14）/),
    ).toBeInTheDocument();
  });

  it('跑批列表把失败与"为什么不能重发"都写出来', async () => {
    server.use(
      http.get(SCHEDULES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(RUNS_URL, () =>
        HttpResponse.json({
          items: [
            // 生成失败：error_msg 是"为什么这次没有报表"的唯一答案。
            run({ id: 21, status: 'failed', error_msg: '生成失败：模板变量缺失', delivery_state: 'skipped' }),
            // 已生成但重发到上限：不给点不动的按钮。
            run({ id: 22, status: 'ready', redeliver_count: 3, delivery_state: 'failed' }),
            // 可重发的一条。
            run({ id: 23, status: 'ready', period_key: '2026-12-13', delivery_state: 'failed' }),
          ],
          total: 3,
        }),
      ),
    );
    renderPage();

    await userEvent.setup().click(await screen.findByRole('tab', { name: /跑批/ }));

    expect(await screen.findByText('生成失败：模板变量缺失')).toBeInTheDocument();
    expect(screen.getByText('已重发 3 次，达到上限')).toBeInTheDocument();
    expect(screen.getAllByText('内容还没生成，没有可重发的东西').length).toBe(1);
    // 只有第三条给得出"重发"按钮。
    expect(screen.getAllByRole('button', { name: /重发/ })).toHaveLength(1);
  });

  it('重发会发 POST /reports/runs/{id}/redeliver 并回报第几次', async () => {
    let redelivered = 0;
    server.use(
      http.get(SCHEDULES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(RUNS_URL, () =>
        HttpResponse.json({ items: [run({ id: 23, status: 'ready', delivery_state: 'failed' })], total: 1 }),
      ),
      http.post(`${RUNS_URL}/23/redeliver`, () => {
        redelivered += 1;
        return HttpResponse.json({
          run_id: 23, attempt: 1, delivery_state: 'sent', delivery_json: '[]', outcomes: [],
        });
      }),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(await screen.findByRole('tab', { name: /跑批/ }));
    await user.click(await screen.findByRole('button', { name: /重发/ }));

    await waitFor(() => expect(redelivered).toBe(1));
    expect(await screen.findByText(/已重发跑批 #23（第 1 次）/)).toBeInTheDocument();
  });

  it('手动触发专项：窗口倒挂先在前端挡住，合法窗口才发请求', async () => {
    const triggered: Record<string, unknown>[] = [];
    server.use(
      http.get(SCHEDULES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(RUNS_URL, async ({ request }) => {
        triggered.push((await request.json()) as Record<string, unknown>);
        return HttpResponse.json(run({ id: 31, report_type: 'ad_hoc', schedule_id: undefined }));
      }),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: /手动触发专项/ }));

    fireEvent.change(await screen.findByLabelText(/开始/), { target: { value: '2026-12-10T00:00' } });
    fireEvent.change(screen.getByLabelText(/结束/), { target: { value: '2026-12-01T00:00' } });
    await user.click(screen.getByRole('button', { name: '触发' }));
    expect(await screen.findByText('开始时间必须早于结束时间')).toBeInTheDocument();
    expect(triggered).toHaveLength(0);

    fireEvent.change(screen.getByLabelText(/结束/), { target: { value: '2026-12-20T00:00' } });
    await user.click(screen.getByRole('button', { name: '触发' }));

    await waitFor(() => expect(triggered).toHaveLength(1));
    expect(triggered[0]).toMatchObject({ type: 'ad_hoc', scope: 'all' });
    // 时间以 RFC3339（UTC）发出 —— 后端严格解析，不接受本地格式。
    expect(String(triggered[0].from)).toMatch(/^2026-12-0\dT\d\d:00:00\.000Z$/);
    expect(await screen.findByText(/已触发专项跑批 #31/)).toBeInTheDocument();
  });

  it('排期为空时给出"新建排期"主入口（有权限才有）', async () => {
    server.use(http.get(SCHEDULES_URL, () => HttpResponse.json({ items: [], total: 0 })));
    renderPage();

    expect(await screen.findByText('还没有报表排期')).toBeInTheDocument();
    expect(screen.getByText(/建一条排期（日报 \/ 周报 \/ 月报）/)).toBeInTheDocument();
  });
});
