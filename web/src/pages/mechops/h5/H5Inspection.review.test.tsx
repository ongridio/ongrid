// 现场端巡检 —— T-39 复验补的缺口用例。
//
// 已有 `H5Inspection.test.tsx` 覆盖了"逐项说 skipped"、"中间批不许说已完成"、
// "离线入队 + 幂等键"、"版本号比对"。这里只补它**证伪不到**的三处：
//
//  ① 判终态只能看 `state`。`MergeResult.finished_at` 与 `InspectionRunView.finished_at`
//     都是 `json:"finished_at,omitempty"`（后端 `inspection_merge_uc.go:92`、
//     `inspection_uc.go:150`），即**字段可以整条不出现**。原用例里"中间批"用的是
//     `state=running` **且**不带 finished_at，`state=completed` 那条又带了 finished_at
//     —— 于是 `if (!resp.finished_at) return '未完成'` 这种写法两条都能通过，一条
//     断言也不会红。本文件第一条就是补这个洞：终态 + 缺 finished_at 必须按终态收尾。
//
//  ② `state=running` 有两个来源，两条都要有。原用例第二条把 `POST /runs` 的响应
//     造成 `state=running`，当时那是**不可达夹具**（D1 之前 `CreateInspectionRun`
//     恒写 finished_at，只产出 completed/abnormal/failed）。D1 之后 h5_offline
//     的首批部分提交**真的**回 running，所以那条夹具已被改成真路径断言（见
//     `H5Inspection.test.tsx`，含请求体与"继续补录还能接着录"）；本文件的第二条
//     仍走**合并**路径（另一半真实来源），并把"不许出现完成字样"的断言收紧到
//     `/完成/` —— 原文的 `/已完成/` 挡不住"全部完成""巡检结束"这类换词。
//
//  ③ 整批都被别人做过时 `applied_codes=[]`、`state` 仍是 running（后端提前返回，
//     不写库）。这时 skipped 的逐项说明**不能**被 `applied>0` 门控掉。
//
//  ④ 补传的确定性拒绝要**看得见**（D2 复验）：真实的触发是 run 已终态 → 409
//     `mechops.conflict`，而不是 400；且"红条出现"与"条目已被移除"必须同时为真
//     —— 只满足一个，现场就会以为交上了。

import { MemoryRouter } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { enqueueInspection, loadInspectionQueue } from '@/lib/offlineQueue';
import H5Inspection from './H5Inspection';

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

const runningRun = {
  id: 9,
  run_code: 'IR-3-1',
  plan_id: 3,
  state: 'running',
  dry_run: true,
  started_at: '2026-12-13T01:00:00Z',
  source: 'scheduler',
  results: [],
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

describe('H5Inspection 复验', () => {
  it('终态但响应没带 finished_at：仍按终态收尾，不说"还差几项、可继续补"', async () => {
    const user = userEvent.setup();
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody())),
      // 两条必填项都录了 → 服务端算 completed。**刻意不带 finished_at**：
      // 它是 omitempty，前端不许拿它判终态（判据只有 state）。
      http.post(RUNS, () => HttpResponse.json({
        id: 9, run_code: 'IR-3-1', plan_id: 3, state: 'completed', dry_run: true,
        started_at: '2026-12-13T01:00:00Z', results: [],
      })),
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: /隧道 A 日巡/ }));
    await user.click(within(screen.getByTestId('h5-item-cam_online')).getByRole('button', { name: '正常' }));
    await user.click(within(screen.getByTestId('h5-item-fan_vibration')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    // 终态分支：说清结论是「已完成」。
    expect(await screen.findByText(/本次巡检结论：已完成/)).toBeInTheDocument();
    // 中间批的文案与出口都不许出现 —— 出现了现场就会以为这张单还开着。
    expect(screen.queryByText(/可继续补/)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '继续补录' })).not.toBeInTheDocument();
  });

  it('合并路径的中间批：全页不出现"完成"字样，且给出继续补的出口', async () => {
    const user = userEvent.setup();
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody({ runs: [runningRun] }))),
      http.post(RESULTS, () => HttpResponse.json({
        run_id: 9, state: 'running', applied_codes: ['cam_online'], skipped_codes: [],
      })),
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: /继续录入/ }));
    await user.click(within(screen.getByTestId('h5-item-cam_online')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    expect(await screen.findByText(/还差 1 项，可继续补/)).toBeInTheDocument();
    // 收紧到 `/完成/`：`/已完成/` 挡不住"全部完成""巡检结束"这类换词。
    expect(screen.queryByText(/完成/)).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '继续补录' })).toBeInTheDocument();
  });

  it('整批都被别人做过（applied 为空）时，skipped 仍逐项列出并说"已提交 0 项"', async () => {
    const user = userEvent.setup();
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody({ runs: [runningRun] }))),
      // 后端在"整批都已被别人做过"时提前返回：不写库、state 仍是 running、
      // applied_codes 为空、skipped_codes 全量。这个分支在页面上不能退化成一句成功。
      http.post(RESULTS, () => HttpResponse.json({
        run_id: 9, state: 'running', applied_codes: [],
        skipped_codes: ['cam_online', 'fan_vibration'],
      })),
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: /继续录入/ }));
    await user.click(within(screen.getByTestId('h5-item-cam_online')).getByRole('button', { name: '正常' }));
    await user.click(within(screen.getByTestId('h5-item-fan_vibration')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    const block = await screen.findByTestId('h5-skipped-codes');
    expect(block).toHaveTextContent('这 2 项别人已经做过，未覆盖');
    // 两个 code 的**名字**都要在（只给数量等于什么都没说）。
    expect(block).toHaveTextContent('摄像机在线');
    expect(block).toHaveTextContent('风机振动');
    // 一项都没落库 → 不许说成"已提交 N 项"。
    expect(screen.getByText(/已提交 0 项/)).toBeInTheDocument();
  });

  it('补传冲突（单据已结束）：逐条进入人工确认列表，且队列条目确实被移除', async () => {
    // 两条**不同计划**的待补传批次：同一计划会被 D3 的去重合成一条，那样就验不出累加。
    await enqueueInspection({
      client_op_id: 'op-a', plan_id: 3, started_at: '2026-12-13T01:00:00Z',
      results: [{ code: 'cam_online', state: 'ok' }],
    });
    await enqueueInspection({
      client_op_id: 'op-b', plan_id: 4, started_at: '2026-12-13T01:00:00Z',
      results: [{ code: 'cam_online', state: 'ok' }],
    });
    expect(await loadInspectionQueue()).toHaveLength(2);

    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody())),
      http.post(SYNC, () => HttpResponse.json({
        results: [
          { client_op_id: 'op-a', kind: 'inspection_run', state: 'conflict', code: 'mechops.conflict', reason: 'inspection run IR-3-1 is aborted, not running' },
          { client_op_id: 'op-b', kind: 'inspection_run', state: 'conflict', code: 'mechops.conflict', reason: 'inspection run IR-4-1 is completed, not running' },
        ],
        synced: 0, duplicated: 0, failed: 2,
      })),
    );

    renderPage();
    const notice = await screen.findByTestId('h5-sync-conflicts');
    expect(notice).toHaveTextContent('有 2 批巡检结果已被他人更新，请确认');
    expect(notice).toHaveTextContent('aborted, not running');
    expect(notice).toHaveTextContent('completed, not running');
    // "条目被移除"与"提示出现"必须同时为真：只移除不提示 = 静默丢数据；
    // 只提示不移除 = 队列永远不归零（每条都堵住后面所有条目）。
    expect(await loadInspectionQueue()).toHaveLength(0);
    // 队列空了，所以不能再显示"本机还有 N 批待补传"（那句话会让人以为还会自动交）。
    expect(screen.queryByText(/本机还有 \d+ 批巡检结果待补传/)).not.toBeInTheDocument();
  });

  it('同一计划离线交两批：队列只留一条，且"上一批被替换"说给现场听（D3）', async () => {
    const user = userEvent.setup();
    server.use(
      http.get(TASKS, () => HttpResponse.json(tasksBody())),
      http.post(RUNS, () => HttpResponse.error()), // 一直断网
    );

    renderPage();
    await user.click(await screen.findByRole('button', { name: /隧道 A 日巡/ }));
    await user.click(within(screen.getByTestId('h5-item-cam_online')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));
    expect(await screen.findByText(/已离线保存/)).toBeInTheDocument();
    expect(await loadInspectionQueue()).toHaveLength(1);

    // 回列表再"开始"会拿到**新的** client_op_id（openPlan 里重生成），所以只靠
    // "同 op 覆盖"挡不住——必须靠按 plan_id 去重，否则联网后同一份计划建出两条 run。
    await user.click(screen.getByRole('button', { name: '返回任务列表' }));
    await user.click(await screen.findByRole('button', { name: /隧道 A 日巡/ }));
    await user.click(within(screen.getByTestId('h5-item-fan_vibration')).getByRole('button', { name: '正常' }));
    await user.click(screen.getByRole('button', { name: '提交已录的项' }));

    // 数据侧：只留最新这一批（换成上一批就说明去重没生效）。
    expect(await screen.findByText(/上一批还没交的结果已被本次替换/)).toBeInTheDocument();
    const queue = await loadInspectionQueue();
    expect(queue).toHaveLength(1);
    expect(queue[0].results).toEqual([{ code: 'fan_vibration', state: 'ok', detail: undefined }]);
  });
});
