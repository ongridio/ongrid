// 现场端巡检 —— T-39 验收。
//
// 五条断言，每条对应一处"看起来做了、其实没说清"的地方：
//
//  ① `skipped_codes` 必须逐条说出来（否则现场把别人做过的项当成自己做的划掉）；
//  ② 分批中间批（`state=running`）说"还差几项、可继续补"，**不许**出现"已完成"；
//  ③ 离线时入队、恢复网络后补传，且同一个 `client_op_id` 只留一条；
//  ④ `plans_version` 变了才整批重拉，没变就不动本地计划（版本号取全集、
//     下发取启用子集 —— 前端不许自己算）；
//  ⑤ 已由他人完成的项在录入页是只读的（不给"点了也不生效"的按钮）。

import { MemoryRouter } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { enqueueInspection, loadInspectionQueue, newClientOpId } from '@/lib/offlineQueue';
import H5Inspection from './H5Inspection';
import { saveH5Tasks } from './h5TasksCache';

const TASKS = '/api/v1/mechops/h5/inspection/tasks';
const RUNS = '/api/v1/mechops/h5/inspection/runs';
const RESULTS = '/api/v1/mechops/h5/inspection/runs/:id/results';
const SYNC = '/api/v1/mechops/h5/sync';

const plan = {
  id: 3,
  plan_code: 'TUN-A-DAILY',
  name: '隧道 A 日巡',
  cron_spec: '0 9 * * *',
  check_items: [
    { code: 'cam_online', title: '摄像机在线', type: 'manual', required: true },
    { code: 'fan_vibration', title: '风机振动', type: 'manual', required: true },
  ],
  enabled: true,
  updated_at: '2026-12-13T00:00:00Z',
};

function tasksBody(over: Record<string, unknown> = {}) {
  return { plans: [plan], plans_version: 'v1', runs: [], generated_at: '2026-12-13T01:00:00Z', ...over };
}

beforeEach(() => {
  server.resetHandlers();
  localStorage.clear();
});

function renderPage() {
  return render(
    <MemoryRouter initialEntries={['/mechops/h5/inspection']}>
      <H5Inspection />
    </MemoryRouter>,
  );
}

describe('H5Inspection', () => {
  it('提交后返回 skipped_codes：逐条说明别人做过、未覆盖', async () => {
    const user = userEvent.setup();
    // 场景是**竞态**，也是唯一能出现 skipped_codes 的路径：我打开时这张单还没有
    // cam_online 的结论（results 为空），我录完提交的那一刻别人先交了 —— 所以
    // 只有服务端知道"这一项没写进去"，前端不可能自己算出来。
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody({
        runs: [{
          id: 9, run_code: 'IR-3-1', plan_id: 3, state: 'running', dry_run: true,
          started_at: '2026-12-13T01:00:00Z', source: 'scheduler', results: [],
        }],
      }))),
      http.post(RESULTS, () => HttpResponse.json({
        run_id: 9, state: 'completed', applied_codes: ['fan_vibration'],
        skipped_codes: ['cam_online'], finished_at: '2026-12-13T01:10:00Z',
      })),
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: /继续录入/ }));

    // 两项都录，其中 cam_online 在别人的单里已经做过。
    await user.click(within(screen.getByTestId('h5-item-cam_online')).getByRole('button', { name: '正常' }));
    await user.click(within(screen.getByTestId('h5-item-fan_vibration')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    const block = await screen.findByTestId('h5-skipped-codes');
    // 标题必须点名"别人做过、未覆盖"，而不是一句笼统的"提交成功"。
    expect(block).toHaveTextContent('这 1 项别人已经做过，未覆盖');
    expect(block).toHaveTextContent('摄像机在线');
    // 也不能把它算成"我交上去的"。
    expect(screen.getByText(/已提交 1 项/)).toBeInTheDocument();
  });

  it('中间批 state=running（首建、h5_offline 缺必填）：说还差几项、可继续补，不显示"已完成"', async () => {
    const user = userEvent.setup();
    // ⚠️ 夹具在 D1 之前是**不可达**的：那时 `POST /runs` 恒回终态（`CreateInspectionRun`
    // 无条件写 finished_at），所以这条用例只能证明"拿到 running 会怎么渲染"。
    // D1 之后这是**真路径**：`inspection_uc.go` 对 `source == h5_offline` 且
    // `isMissingRequiredOutcome(outcome)`（`inspection_merge_uc.go:147`）就落
    // running / finished_at=nil / 只存真实上报的结果 —— 下面的响应体与请求体
    // 断言就是照那个分支的形状写的。服务端那一半由 Go 用例
    // `TestH5OfflineCreateKeepsRunningOnPartialBatch` 证明，这里证明前端接得住，
    // 且**这张单没被写死**（还能继续补录）。
    let created = false;
    let sentBody: { plan_id?: number; client_op_id?: string; results?: unknown[] } = {};
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody(created ? {
        runs: [{
          id: 9, run_code: 'IR-3-1', plan_id: 3, state: 'running', dry_run: true,
          started_at: '2026-12-13T01:00:00Z', source: 'h5_offline',
          results: [{ code: 'cam_online', state: 'ok' }],
        }],
      } : {}))),
      // 只交了 2 项必填里的 1 项 → 服务端回 running，**不带 finished_at**
      // （`omitempty`），results 只有真实上报的那一项。
      http.post(RUNS, async ({ request }) => {
        sentBody = (await request.json()) as typeof sentBody;
        created = true;
        return HttpResponse.json({
          id: 9, run_code: 'IR-3-1', plan_id: 3, state: 'running', dry_run: true,
          source: 'h5_offline', started_at: '2026-12-13T01:00:00Z',
          results: [{ code: 'cam_online', state: 'ok' }],
        });
      }),
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: /隧道 A 日巡/ }));
    await user.click(within(screen.getByTestId('h5-item-cam_online')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    // 请求体就是后端那条分支要的形状：带幂等键、只报点过的项。
    expect(sentBody.plan_id).toBe(3);
    expect(sentBody.client_op_id).toBeTruthy();
    expect(sentBody.results).toHaveLength(1);

    // 只交了 1 项、还缺 1 项必填 → 必须说"还差 1 项"。
    expect(await screen.findByText(/还差 1 项，可继续补/)).toBeInTheDocument();
    // 而且**不能**出现"已完成" —— 说错了现场就收工了，而这张单只会被 reaper 推成 aborted。
    expect(screen.queryByText(/已完成/)).not.toBeInTheDocument();

    // 关键：这张单**没被写死**。继续补录要能重抓到同一条 running run 并接着录，
    // 而 D1 之前这条路是 409（终态）—— 现场只能回列表另开一条。
    await user.click(screen.getByRole('button', { name: '继续补录' }));
    expect(await screen.findByTestId('h5-item-cam_online')).toHaveTextContent('已由他人完成');
    expect(within(screen.getByTestId('h5-item-fan_vibration')).getByRole('button', { name: '正常' })).toBeInTheDocument();
  });

  it('已由他人完成的项在录入页是只读的（不给点了也不生效的按钮）', async () => {
    const user = userEvent.setup();
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody({
        runs: [{
          id: 9, run_code: 'IR-3-1', plan_id: 3, state: 'running', dry_run: true,
          started_at: '2026-12-13T01:00:00Z', source: 'scheduler',
          results: [{ code: 'cam_online', state: 'ok', detail: '张三做过了' }],
        }],
      }))),
    );

    renderPage();
    // 计划名在"进行中的巡检"和"可选计划"两处都出现，所以按「继续录入」进 ——
    // 这条用例要的正是"打开一条已经有结论的 run"。
    await user.click(await screen.findByRole('button', { name: /继续录入/ }));

    const locked = screen.getByTestId('h5-item-cam_online');
    expect(locked).toHaveTextContent('已由他人完成');
    expect(within(locked).queryByRole('button', { name: '正常' })).not.toBeInTheDocument();
    // 没做过的那一项照常可以录。
    expect(within(screen.getByTestId('h5-item-fan_vibration')).getByRole('button', { name: '正常' })).toBeInTheDocument();
  });

  it('断网时入队；恢复网络后补传用同一个 client_op_id，且同一批只留一条', async () => {
    const user = userEvent.setup();
    const sent: string[] = [];
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody())),
      // HttpResponse.error() = 网络层失败（status 0），与"服务端拒绝"是两件事。
      http.post(RESULTS, () => HttpResponse.error()),
      http.post(RUNS, () => HttpResponse.error()),
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: /隧道 A 日巡/ }));
    await user.click(within(screen.getByTestId('h5-item-cam_online')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    expect(await screen.findByText(/已离线保存，联网后自动提交/)).toBeInTheDocument();
    const queued = await loadInspectionQueue();
    expect(queued).toHaveLength(1);
    expect(queued[0].results).toEqual([{ code: 'cam_online', state: 'ok', detail: undefined }]);

    // 同一批再入队一次（同一个 client_op_id）→ 覆盖，不是叠两条。
    const opId = queued[0].client_op_id;
    await enqueueInspection({ ...queued[0], queued_at: undefined });
    expect(await loadInspectionQueue()).toHaveLength(1);

    // 恢复网络：挂上成功的批量补传桩，重新挂载页面（模拟重新打开）→ 走 /h5/sync，
    // 队列清空且补传用队列里那个 client_op_id（服务端据它幂等）。
    server.use(
      http.post(SYNC, async ({ request }) => {
        const body = (await request.json()) as { items?: Array<{ client_op_id?: string }> };
        sent.push(body.items?.[0]?.client_op_id ?? '');
        return HttpResponse.json({
          results: [{ client_op_id: opId, kind: 'inspection_run', state: 'created', run_id: 11 }],
          synced: 1, duplicated: 0, failed: 0,
        });
      }),
    );
    renderPage();
    await waitFor(async () => expect(await loadInspectionQueue()).toHaveLength(0));
    // 补传用的是**队列里那个键**（服务端据它幂等），不是新生成的一个。
    expect(sent).toEqual([opId]);
  });

  it('plans_version 变了整批重拉，没变就沿用本地计划', async () => {
    // 本地缓存：版本 v1 + 一份叫「旧计划」的快照。
    saveH5Tasks({
      plans: [{ ...plan, name: '旧计划' }],
      plans_version: 'v1',
      runs: [],
      generated_at: '2026-12-12T00:00:00Z',
    });

    // 服务端：版本还是 v1，但计划名字变了 —— 版本没变，前端**不该**换。
    server.use(http.get(TASKS, () => HttpResponse.json(tasksBody({ plans: [{ ...plan, name: '新计划' }] }))));
    const first = renderPage();
    expect(await screen.findByRole('button', { name: /旧计划/ })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /新计划/ })).not.toBeInTheDocument();
    first.unmount();

    // 版本变成 v2 → 整批替换。
    server.use(http.get(TASKS, () => HttpResponse.json(tasksBody({ plans: [{ ...plan, name: '新计划' }], plans_version: 'v2' }))));
    renderPage();
    expect(await screen.findByRole('button', { name: /新计划/ })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /旧计划/ })).not.toBeInTheDocument();
  });

  it('server 没有启用计划时给的是"联系管理员"，不是空白', async () => {
    server.use(http.get(TASKS, () => HttpResponse.json({ plans: [], runs: [], generated_at: '2026-12-13T01:00:00Z' })));
    renderPage();
    expect(await screen.findByText(/没有启用的巡检计划/)).toBeInTheDocument();
    // 顺带钉住 newClientOpId 可用（离线补传与建 run 都靠它）。
    expect(newClientOpId()).not.toBe('');
  });

  it('补传冲突（单据已被他人更新）：进入人工确认列表，确认后清除', async () => {
    const user = userEvent.setup();
    await enqueueInspection({
      client_op_id: 'op-1',
      plan_id: 3,
      started_at: '2026-12-13T01:00:00Z',
      results: [{ code: 'cam_online', state: 'ok' }],
    });
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody())),
      http.post(SYNC, () => HttpResponse.json({
        results: [{
          client_op_id: 'op-1', kind: 'inspection_run', state: 'conflict',
          code: 'mechops.conflict', reason: 'inspection run IR-3-1 is aborted, not running',
        }],
        synced: 0, duplicated: 0, failed: 1,
      })),
    );

    renderPage();
    const panel = await screen.findByTestId('h5-sync-conflicts');
    expect(panel).toHaveTextContent('有 1 批巡检结果已被他人更新，请确认');
    expect(panel).toHaveTextContent('aborted, not running');
    // 冲突条目已从自动队列移出（否则每次进页面都无限重试），进入人工确认列表。
    expect(await loadInspectionQueue()).toHaveLength(0);
    await user.click(screen.getByRole('button', { name: /我已知晓/ }));
    await waitFor(() => expect(screen.queryByTestId('h5-sync-conflicts')).toBeNull());
  });

  it('同一计划离线提交两次：只留最新一批，并告诉用户上一批被替换', async () => {
    // 单元级：两条"新建"批（run_id 都为空）落同一个 plan_id 会合成一条，
    // 否则联网后各自 POST 一次 → 同一份计划出现两条 run。
    await enqueueInspection({ client_op_id: 'op-a', plan_id: 3, started_at: '2026-12-13T01:00:00Z', results: [{ code: 'a', state: 'ok' }] });
    const res = await enqueueInspection({ client_op_id: 'op-b', plan_id: 3, started_at: '2026-12-13T01:05:00Z', results: [{ code: 'b', state: 'ok' }] });
    expect(res.replaced).toBe(true);
    const queue = await loadInspectionQueue();
    expect(queue).toHaveLength(1);
    expect(queue[0].client_op_id).toBe('op-b');
    // 不同计划互不影响。
    await enqueueInspection({ client_op_id: 'op-c', plan_id: 4, started_at: '2026-12-13T01:06:00Z', results: [{ code: 'c', state: 'ok' }] });
    expect(await loadInspectionQueue()).toHaveLength(2);
  });

  it('runs[].results 为 null 时页面不崩（D10）', async () => {
    server.use(http.get(TASKS, () => HttpResponse.json(tasksBody({
      runs: [{
        id: 9, run_code: 'IR-3-1', plan_id: 3, state: 'running', dry_run: true,
        started_at: '2026-12-13T01:00:00Z', source: 'scheduler', results: null,
      }],
    }))));
    renderPage();
    // 只要求渲染出来且计数是 0：原实现直接读 .length 会让整页白屏。
    expect(await screen.findByRole('button', { name: /继续录入/ })).toBeInTheDocument();
    expect(screen.getByText(/已有 0 项结论/)).toBeInTheDocument();
  });

  it('计划已有一条在跑的 run 时，它不再出现在「可选计划」里，也不会再建一条（R1）', async () => {
    const user = userEvent.setup();
    let createCalls = 0;
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody({
        runs: [{
          id: 9, run_code: 'IR-3-1', plan_id: 3, state: 'running', dry_run: true,
          started_at: '2026-12-13T01:00:00Z', source: 'scheduler',
          results: [{ code: 'cam_online', state: 'ok', detail: '张三做过了' }],
        }],
      }))),
      // 走"新建"就会打到这里 —— 本用例要求它一次都不被调用。
      http.post(RUNS, () => {
        createCalls += 1;
        return HttpResponse.json({
          id: 12, run_code: 'IR-3-2', plan_id: 3, state: 'running', dry_run: true,
          started_at: '2026-12-13T02:00:00Z', results: [],
        });
      }),
      http.post(RESULTS, () => HttpResponse.json({
        run_id: 9, state: 'running', applied_codes: ['fan_vibration'], skipped_codes: [],
      })),
    );

    renderPage();
    // 只有**一个**入口（「进行中的巡检」），「可选计划」里已经没有它了。
    const entries = await screen.findAllByRole('button', { name: /继续录入/ });
    expect(entries).toHaveLength(1);
    expect(screen.queryByRole('button', { name: /开始/ })).not.toBeInTheDocument();
    expect(screen.getByText(/所有计划都在进行中/)).toBeInTheDocument();

    // 打开的是**那条在跑的 run**：cam_online 已有结论所以只读，fan_vibration 还能录。
    await user.click(entries[0]);
    expect(screen.getByTestId('h5-item-cam_online')).toHaveTextContent('已由他人完成');
    await user.click(within(screen.getByTestId('h5-item-fan_vibration')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    // 提交走的是**合并**，一次"新建"都没发生（否则旧那条 run 会悬空成 aborted）。
    await screen.findByText(/还差 0 项|已提交 1 项/);
    expect(createCalls).toBe(0);
  });

  it('离线替换提示只出现一次：再打开一份计划就清掉（R2）', async () => {
    const user = userEvent.setup();
    // 队列里先有一条同计划的新建批 → 下一次入队会把它顶掉。
    await enqueueInspection({ client_op_id: 'op-old', plan_id: 3, started_at: '2026-12-13T00:00:00Z', results: [{ code: 'cam_online', state: 'ok' }] });
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody())),
      http.post(SYNC, () => HttpResponse.error()),
      http.post(RUNS, () => HttpResponse.error()),
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: /隧道 A 日巡/ }));
    await user.click(within(screen.getByTestId('h5-item-cam_online')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    expect(await screen.findByText(/上一批还没交的结果已被本次替换/)).toBeInTheDocument();

    // 回列表、再打开一份计划 —— 那条说明记的是**上一次入队**，不该跟着走。
    await user.click(screen.getByRole('button', { name: '返回任务列表' }));
    await user.click(await screen.findByRole('button', { name: /隧道 A 日巡/ }));
    expect(screen.queryByText(/上一批还没交的结果已被本次替换/)).not.toBeInTheDocument();
  });
});
