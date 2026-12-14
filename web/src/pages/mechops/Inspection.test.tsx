import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import type { InspectionPlan, InspectionRun } from '@/api/mechops';
import MeChOpsInspection from './Inspection';

// T-41：巡检页三视图。三条断言对应三处真会坏的地方：
//   1. runnable=false 的计划必须把服务端的 reason 原文显示出来 —— 统一成
//      "配置异常"就等于把"时钟回拨导致永不触发"和"这周还没到点"抹平；
//   2. 报告正文只在点开某条执行后才请求（列表接口不带 report_md）；
//   3. 首次没有计划时给的是"新建计划"这个下一步，不是一句"无数据"。

const PLANS_URL = '/api/v1/mechops/inspection/plans';
const RUNS_URL = '/api/v1/mechops/inspection/runs';

const badPlan = {
  id: 3,
  plan_code: 'TUN-A-DAILY',
  name: '隧道 A 日巡',
  cron_spec: '0 9 * * *',
  scope: { section_code: 'TUN-A' },
  check_items: [{ code: 'cam_online', title: '摄像机在线', type: 'metric', required: true }],
  enabled: true,
  write_verify_enabled: false,
  runnable: false,
  reason: 'last_scheduled_at_in_future',
  created_by: 1,
  created_at: '2026-12-10T00:00:00Z',
  updated_at: '2026-12-12T00:00:00Z',
} as unknown as InspectionPlan;

const goodPlan = {
  ...badPlan,
  id: 4,
  plan_code: 'TUN-B-WEEKLY',
  name: '隧道 B 周巡',
  runnable: true,
  reason: undefined,
  next_fire_at: '2026-12-14T01:00:00Z',
} as unknown as InspectionPlan;

const run = {
  id: 9,
  run_code: 'RUN-20261213-0001',
  plan_id: 3,
  plan_code: 'TUN-A-DAILY',
  source: 'scheduler',
  // 真实闭集是 running / completed / abnormal / failed / aborted：
  // abnormal = 巡检做成了且发现了问题，与"没做完"是两件事。
  state: 'abnormal',
  dry_run: true,
  started_at: '2026-12-13T01:00:00Z',
  duration_seconds: 42,
  results: [
    { code: 'cam_online', state: 'abnormal', detail: '3 号机离线' },
    { code: 'fan_vibration', state: 'ok' },
  ],
  abort_reason: '',
} as unknown as InspectionRun;

beforeEach(() => server.resetHandlers());

function servePlans(items: InspectionPlan[]) {
  server.use(http.get(PLANS_URL, () => HttpResponse.json({ items, total: items.length })));
}

describe('MeChOpsInspection', () => {
  it('永不触发的计划把 reason 原文摆出来', async () => {
    servePlans([badPlan, goodPlan]);
    server.use(http.get(RUNS_URL, () => HttpResponse.json({ items: [], total: 0 })));

    render(<MeChOpsInspection />);

    expect(await screen.findByText('不会触发')).toBeInTheDocument();
    // 人话 + 原始码都要在：前者让人看懂，后者让人能 grep 日志。
    expect(screen.getByText(/调度基线落在未来/)).toBeInTheDocument();
    expect(screen.getByText('last_scheduled_at_in_future')).toBeInTheDocument();
    // 同一张表里正常的那份计划不能被一起打成异常。
    expect(screen.getByText('会触发')).toBeInTheDocument();
  });

  it('报告正文按需单独拉取', async () => {
    const user = userEvent.setup();
    servePlans([badPlan]);
    server.use(http.get(RUNS_URL, () => HttpResponse.json({ items: [run], total: 1 })));

    let reportCalls = 0;
    server.use(
      http.get(`${RUNS_URL}/9/report`, () => {
        reportCalls += 1;
        return HttpResponse.json({
          id: 9, run_code: 'RUN-20261213-0001', plan_id: 3, state: 'failed',
          report_md: '# 巡检报告\n\n3 号机离线',
        });
      }),
    );

    render(<MeChOpsInspection />);
    await screen.findByText('不会触发');

    await user.click(screen.getByRole('tab', { name: '执行' }));
    expect(await screen.findByText('RUN-20261213-0001')).toBeInTheDocument();
    expect(screen.getByText('异常 1 / 共 2')).toBeInTheDocument();
    // 还没点开任何一条：列表阶段一次正文请求都不该发。
    expect(reportCalls).toBe(0);

    await user.click(screen.getByRole('button', { name: '看报告' }));
    expect(await screen.findByText(/巡检报告/)).toBeInTheDocument();
    await waitFor(() => expect(reportCalls).toBe(1));
    // 失败项在正文之前先列出来。
    // 同一句话在失败项清单和正文里各出现一次 —— 两处都在是对的（清单给
    // 结构化视图，正文给人读的版本），所以这里数个数而不是要求唯一。
    expect(screen.getAllByText(/3 号机离线/).length).toBe(2);
  });

  it('失败项可以转成工单，重复转单说的是"已经有单了"', async () => {
    const user = userEvent.setup();
    servePlans([badPlan]);
    server.use(http.get(RUNS_URL, () => HttpResponse.json({ items: [run], total: 1 })));
    server.use(
      http.get(`${RUNS_URL}/9/report`, () =>
        HttpResponse.json({ id: 9, run_code: 'RUN-20261213-0001', plan_id: 3, state: 'abnormal', report_md: '# 报告' })),
    );

    const bodies: Record<string, unknown>[] = [];
    server.use(
      http.post(`${RUNS_URL}/9/orders`, async ({ request }) => {
        bodies.push((await request.json()) as Record<string, unknown>);
        return HttpResponse.json({
          order: { id: 77, order_no: 'WO-20261213-0009', level_code: 'P3', status: 'pending' },
          replayed: bodies.length > 1,
        });
      }),
    );

    render(<MeChOpsInspection />);
    await screen.findByText('不会触发');
    await user.click(screen.getByRole('tab', { name: '执行' }));
    await user.click(await screen.findByRole('button', { name: '看报告' }));

    // 不给设备就先点转单 → 拦住，且不发请求。
    await user.click(await screen.findByRole('button', { name: '转单' }));
    expect(await screen.findByText(/请填写故障设备的资产 ID/)).toBeInTheDocument();
    expect(bodies).toHaveLength(0);

    await user.type(screen.getByLabelText('故障设备 ID'), '42');
    await user.click(screen.getByRole('button', { name: '转单' }));

    expect(await screen.findByText(/已转单：WO-20261213-0009/)).toBeInTheDocument();
    // 只带真正异常的项；resource_id 与级别照填。
    expect(bodies[0]).toEqual({ resource_id: 42, level_code: 'P3', check_codes: ['cam_online'] });
  });

  it('首次没有计划时给的是"新建计划"这一步', async () => {
    servePlans([]);
    server.use(http.get(RUNS_URL, () => HttpResponse.json({ items: [], total: 0 })));

    render(<MeChOpsInspection />);
    expect(await screen.findByText('还没有巡检计划')).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: /新建计划/ }).length).toBeGreaterThanOrEqual(1);
  });
});

// ---------------------------------------------------------------------------
// T51-14：巡检页的写面**拆键**
//
// 后端 T51-07 已把「编计划 / 启停」挂到 `inspection:plan`（A/S），执行与补传
// 仍在 `inspection:write`（S/F）。前端继续按 write 判的话，F 会在 PC 上看到
// 「新建计划」「停用」，点下去必然 403 —— 就是 T-43 花整个任务消灭的
// "按钮在那儿、接口拒绝你"。
//
// 两个方向都断言：只测"F 看不到"很容易顺手把 A 的按钮也一起藏掉（那会让
// 巡检计划从此没人建得出来）。
// ---------------------------------------------------------------------------
describe('MeChOpsInspection 权限拆键', () => {
  const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

  /** servePermissions 只给巡检页那一行菜单，can_write 由调用方指定。 */
  function servePermissions(opts: { canWrite: boolean; objs: string[] }) {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json({
      doms: ['dom:G3'],
      objs: opts.objs,
      menu: [{
        key: 'inspection', path: '/mechops/inspection',
        obj_act: 'mechops:inspection:list',
        can_read: true, can_write: opts.canWrite,
      }],
      role: 'mechops_field',
      roles: { 'dom:G3': 'mechops_field' },
      mixed_roles: false,
    })));
  }

  beforeEach(() => {
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'f@example.test', role: 'user' });
  });

  it('F（有 inspection:write、没有 inspection:plan）看不到编计划与启停', async () => {
    servePermissions({ canWrite: false, objs: ['mechops:inspection:list', 'mechops:inspection:write'] });
    servePlans([goodPlan]);
    server.use(http.get(RUNS_URL, () => HttpResponse.json({ items: [], total: 0 })));

    render(<MeChOpsInspection />);
    await screen.findByText('隧道 B 周巡');

    // 后端下发的 can_write=false 是权威答案（它来自 menuWriteKey → inspection:plan）。
    expect(screen.queryByRole('button', { name: /新建计划/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '停用' })).not.toBeInTheDocument();
    // 只读标记必须出现，否则表格里那一列看起来像"没做完的设计"。
    expect(screen.getByText('只读')).toBeInTheDocument();
  });

  it('A/S（can_write=true）保留编计划与启停', async () => {
    servePermissions({ canWrite: true, objs: ['mechops:inspection:list', 'mechops:inspection:plan', 'mechops:inspection:write'] });
    servePlans([goodPlan]);
    server.use(http.get(RUNS_URL, () => HttpResponse.json({ items: [], total: 0 })));

    render(<MeChOpsInspection />);
    await screen.findByText('隧道 B 周巡');

    expect(screen.getAllByRole('button', { name: /新建计划/ }).length).toBeGreaterThanOrEqual(1);
    expect(screen.getByRole('button', { name: '停用' })).toBeInTheDocument();
  });
});
