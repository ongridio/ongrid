import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { selectOption } from '@/test/select-option';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsLedgerCheck from './LedgerCheck';

// 台账抽检页（FR-107 / T-11）。
//
// 断言落在四个「不做就会算错账」的点上：
//   1. 未判定计数可见，且明确写了不进分母
//   2. 提交被 409 挡住时显示后端原文并给「去处理整改工单」入口
//   3. 已提交的单整页只读（判定下拉禁用 + 只读横幅），不是个别按钮禁用
//   4. 种子留空 = 后端派生，建单后单号与种子都可见（可复算）

const CHECKS_URL = '/api/v1/mechops/ledger-checks';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

const checkRow = (over: Record<string, unknown> = {}) => ({
  id: 5,
  check_code: 'LC-2026Q1-1',
  period: '2026-Q1',
  random_seed: 20260101,
  state: 'draft',
  accuracy: null,
  submitted_at: null,
  created_at: '2026-12-01T08:00:00Z',
  ...over,
});

const item = (over: Record<string, unknown> = {}) => ({
  id: 1,
  check_id: 5,
  resource_id: 101,
  stratum: 'camera|SEC-1',
  result: 'pending',
  error_type: '',
  note: '',
  ...over,
});

const detailOf = (check: Record<string, unknown>, items: Record<string, unknown>[], accuracy: Record<string, unknown>) => ({
  check, items, accuracy,
});

const permissions = (objs: string[]) => ({
  doms: ['dom-a'],
  objs,
  menu: [{ key: 'ledger', path: '/mechops/ledger-checks', obj_act: 'mechops:resources:list', can_read: true, can_write: true }],
});

/**
 * click 把「点击 + 它触发的请求 + 请求回来的重渲染」一起放进同一个 act。
 *
 * Base UI 的 Select 在异步数据到达后才挂载，它同步内部状态的那次 setState 会
 * 落在 click 的 act 之外 —— 断言仍然通过，但测试输出会刷上百条 act 警告。
 * 把 click 包进异步 act 就能让请求的回调也在 act 内结算。
 */
async function click(el: HTMLElement) {
  await act(async () => {
    await userEvent.setup().click(el);
  });
}

async function renderPage() {
  // 详情区有指向工单页的 Link，需要 Router 上下文。
  await act(async () => {
    render(
      <MemoryRouter>
        <MeChopsLedgerCheck />
      </MemoryRouter>,
    );
  });
  // 首屏的列表请求是异步的：不在这里把它和 Select 的内部状态同步一起结算，
  // 测试输出会被几百条 act() 警告刷屏（断言仍通过，但会淹没真问题）。
  await act(async () => {
    await new Promise((resolve) => { setTimeout(resolve, 0); });
  });
  await act(async () => {
    await new Promise((resolve) => { setTimeout(resolve, 0); });
  });
}
describe('mechops ledger check page', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(['mechops:resources:list', 'mechops:ledger:write']))),
    );
  });

  it('未判定计数可见，并说明它不进准确率分母', async () => {
    const check = checkRow();
    const accuracy = { correct: 2, wrong: 1, pending: 3, decided: 3, accuracy: 66.67, accuracy_set: true };
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [
        item({ id: 1, result: 'correct' }),
        item({ id: 2, result: 'correct' }),
        item({ id: 3, result: 'wrong', error_type: 'field_wrong', order_id: 77 }),
        item({ id: 4, resource_id: 104 }),
        item({ id: 5, resource_id: 105 }),
        item({ id: 6, resource_id: 106 }),
      ], accuracy))),
    );

    await renderPage();
    await click(await screen.findByRole('button', { name: '打开' }));

    // 准确率 = 正确 ÷ 已判定 = 2/3，不是 2/6
    expect(await screen.findByText('66.67%')).toBeInTheDocument();
    expect(screen.getByText('正确 2 · 错误 1')).toBeInTheDocument();
    // 未判定既出现在 KPI 卡里，也出现在每行的判定下拉里 —— 按 KPI 卡自己的
    // 说明文字定位，避免「有这个词就算过」的松断言。
    const pendingHint = screen.getByText('不计入准确率分母');
    const pendingCard = pendingHint.parentElement as HTMLElement;
    expect(pendingCard).toHaveTextContent('未判定');
    expect(pendingCard).toHaveTextContent('3');
  });

  it('提交被未关闭整改单挡住：原文照显，并给去处理整改单的入口', async () => {
    const check = checkRow();
    const items = [item({ id: 3, result: 'wrong', error_type: 'field_wrong', order_id: 77 })];
    const accuracy = { correct: 0, wrong: 1, pending: 0, decided: 1, accuracy: 0, accuracy_set: true };
    const refusal = 'conflict: 1 remediation order(s) are still open (RL20261201-3); close them before submitting';
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, items, accuracy))),
      http.post(`${CHECKS_URL}/5/submit`, () =>
        HttpResponse.json({ error: refusal, code: 'mechops.conflict' }, { status: 409 })),
    );

    await renderPage();
    await click(await screen.findByRole('button', { name: '打开' }));
    await click(await screen.findByRole('button', { name: '提交并锁定' }));

    const alert = await screen.findByRole('alert');
    // 后端点名了哪张单没关，必须原样给出来，否则运营无从下手
    expect(alert).toHaveTextContent('RL20261201-3');
    expect(screen.getByRole('link', { name: '去处理整改工单' })).toBeInTheDocument();
  });

  it('已提交的单整页只读：横幅 + 判定下拉全部禁用', async () => {
    const check = checkRow({ state: 'submitted', accuracy: 100, submitted_at: '2026-12-02T08:00:00Z' });
    const items = [item({ id: 1, result: 'correct' })];
    const accuracy = { correct: 1, wrong: 0, pending: 0, decided: 1, accuracy: 100, accuracy_set: true };
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, items, accuracy))),
    );

    await renderPage();
    await click(await screen.findByRole('button', { name: '打开' }));

    expect(await screen.findByText(/整单已提交/)).toBeInTheDocument();
    // 判定与错误类型两个下拉都必须禁用，而不是只禁用提交按钮
    expect(screen.getByLabelText('资源 101 的判定')).toBeDisabled();
    expect(screen.getByLabelText('资源 101 的错误类型')).toBeDisabled();
    expect(screen.getByRole('button', { name: '提交并锁定' })).toBeDisabled();
  });

  it('建单：种子留空交给后端派生，建单后单号与种子可见', async () => {
    let posted: unknown = null;
    const check = checkRow({ random_seed: 987654 });
    const created = detailOf(check, [item()], { correct: 0, wrong: 0, pending: 1, decided: 0, accuracy: 0, accuracy_set: false });
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(CHECKS_URL, async ({ request }) => {
        posted = await request.json();
        return HttpResponse.json(created);
      }),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(created)),
    );

    await renderPage();
    await click((await screen.findAllByRole('button', { name: '新建抽检单' }))[0]);

    // 用户要看懂「留空 = 派生、同种子可复现」
    expect(screen.getByText(/同一种子 \+ 同一台账 = 同一批抽样/)).toBeInTheDocument();

    await click(screen.getByRole('button', { name: '抽样并建单' }));

    expect(await screen.findByText('LC-2026Q1-1')).toBeInTheDocument();
    expect(screen.getByText(/种子 987654/)).toBeInTheDocument();
    // 留空时不发 random_seed，交给后端派生
    expect(posted).toEqual({});
  });

  it('首次无数据：卡片内给「新建抽检单」入口', async () => {
    server.use(http.get(CHECKS_URL, () => HttpResponse.json({ items: [], total: 0 })));

    await renderPage();

    expect(await screen.findByText('还没有做过台账抽检')).toBeInTheDocument();
    const entries = await screen.findAllByRole('button', { name: '新建抽检单' });
    expect(entries).toHaveLength(2);
  });

// P1 回归（review 后补）：判错必须「两段式」——先选错误、再选类型，齐备后一次
// PATCH。先发 {result:"wrong"} 会被后端 400 打回，而 item.result 仍是 pending，
// 错误类型下拉按 result!=='wrong' 永远禁用，判错路径自我死锁：既判不了错，也
// 开不出整改单，准确率的「错误」分子恒为 0。
it('判错两段式：选「错误」不发请求，类型齐备后只发一次 PATCH 且带齐两个字段', async () => {
  const check = checkRow();
  let current = item({ id: 1, result: 'pending' });
  const patches: { result?: string; error_type?: string }[] = [];
  server.use(
    http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
    http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [current], {
      correct: 0, wrong: 0, pending: 1, decided: 0, accuracy: 0, accuracy_set: false,
    }))),
    http.patch(`${CHECKS_URL}/5/items/1`, async ({ request }) => {
      const body = await request.json() as { result?: string; error_type?: string };
      patches.push(body);
      // 真实后端的规则：判错必须归类，否则 400 invalid_argument
      if (body.result === 'wrong' && !body.error_type) {
        return HttpResponse.json({
          error: 'invalid_argument: error_type must be one of [missing extra ...] when the item is judged wrong',
          code: 'mechops.invalid_argument',
        }, { status: 400 });
      }
      current = item({ id: 1, result: body.result ?? current.result, error_type: body.error_type ?? '' });
      return HttpResponse.json(current);
    }),
  );

  await renderPage();
  await click(await screen.findByRole('button', { name: '打开' }));

  const resultSelect = await screen.findByRole('combobox', { name: '资源 101 的判定' });
  expect(screen.getByRole('combobox', { name: '资源 101 的错误类型' })).toBeDisabled();

  await selectOption(resultSelect, '错误');

  // ① 一个请求都不发：后端必然 400，不能先打出去再让运营看错误
  expect(patches).toHaveLength(0);
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  // ② 错误类型下拉立刻可用（这是「补得齐」的前提）
  await waitFor(() => expect(screen.getByRole('combobox', { name: '资源 101 的错误类型' })).toBeEnabled());

  await selectOption(screen.getByRole('combobox', { name: '资源 101 的错误类型' }), '字段错误（IP/序列号/型号）');

  // ③ 只发一次，且两个字段齐备
  await waitFor(() => expect(patches).toHaveLength(1));
  expect(patches[0]).toEqual({ result: 'wrong', error_type: 'field_wrong' });
  // ④ 落库后回填，全程没有错误提示
  await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
});

it('选了「错误」又改回「正确」：待选标记清掉，错误类型下拉重新禁用', async () => {
  const check = checkRow();
  let current = item({ id: 1, result: 'pending' });
  const patches: unknown[] = [];
  server.use(
    http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
    http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [current], {
      correct: 0, wrong: 0, pending: 1, decided: 0, accuracy: 0, accuracy_set: false,
    }))),
    http.patch(`${CHECKS_URL}/5/items/1`, async ({ request }) => {
      const body = await request.json() as { result?: string };
      patches.push(body);
      current = item({ id: 1, result: body.result ?? 'pending' });
      return HttpResponse.json(current);
    }),
  );

  await renderPage();
  await click(await screen.findByRole('button', { name: '打开' }));

  const resultSelect = await screen.findByRole('combobox', { name: '资源 101 的判定' });
  await selectOption(resultSelect, '错误');
  await waitFor(() => expect(screen.getByRole('combobox', { name: '资源 101 的错误类型' })).toBeEnabled());

  await selectOption(screen.getByRole('combobox', { name: '资源 101 的判定' }), '正确');

  // 改主意只发一条正常判定；中间态不能粘住，否则错误类型下拉会一直亮着
  await waitFor(() => expect(patches).toEqual([{ result: 'correct' }]));
  await waitFor(() => expect(screen.getByRole('combobox', { name: '资源 101 的错误类型' })).toBeDisabled());
});

it('中间态可见：选「错误」后判定列就显示「错误」并带「待选类型（尚未保存）」标记', async () => {
  const check = checkRow();
  const current = item({ id: 1, result: 'pending' });
  const patches: unknown[] = [];
  server.use(
    http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
    http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [current], {
      correct: 0, wrong: 0, pending: 1, decided: 0, accuracy: 0, accuracy_set: false,
    }))),
    http.patch(`${CHECKS_URL}/5/items/1`, async ({ request }) => {
      patches.push(await request.json());
      return HttpResponse.json(current);
    }),
  );

  await renderPage();
  await click(await screen.findByRole('button', { name: '打开' }));

  const resultSelect = await screen.findByRole('combobox', { name: '资源 101 的判定' });
  expect(resultSelect).toHaveTextContent('未判定');
  expect(screen.queryByText('待选类型（尚未保存）')).not.toBeInTheDocument();

  await selectOption(resultSelect, '错误');

  // 判定列本身必须跟着变：否则运营以为这行没选，300 条的单子里会静默漏判
  await waitFor(() => expect(screen.getByRole('combobox', { name: '资源 101 的判定' })).toHaveTextContent('错误'));
  // 同时明确「还没保存」，避免反过来以为已落库
  expect(screen.getByText('待选类型（尚未保存）')).toBeInTheDocument();
  expect(patches).toHaveLength(0);

  // 补齐类型后标记消失
  await selectOption(screen.getByRole('combobox', { name: '资源 101 的错误类型' }), '台账缺失（现场有、账上没有）');
  await waitFor(() => expect(screen.queryByText('待选类型（尚未保存）')).not.toBeInTheDocument());
});

it('补类型失败（500）：待选标记保留、类型下拉仍可用，可直接重选', async () => {
  const check = checkRow();
  let current = item({ id: 1, result: 'pending' });
  let fail = true;
  const patches: { result?: string; error_type?: string }[] = [];
  server.use(
    http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
    http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [current], {
      correct: 0, wrong: 0, pending: 1, decided: 0, accuracy: 0, accuracy_set: false,
    }))),
    http.patch(`${CHECKS_URL}/5/items/1`, async ({ request }) => {
      const body = await request.json() as { result?: string; error_type?: string };
      patches.push(body);
      if (fail) {
        fail = false;
        return HttpResponse.json({ error: 'internal: database is unavailable', code: 'mechops.internal' }, { status: 500 });
      }
      current = item({ id: 1, result: 'wrong', error_type: body.error_type ?? '' });
      return HttpResponse.json(current);
    }),
  );

  await renderPage();
  await click(await screen.findByRole('button', { name: '打开' }));

  await selectOption(await screen.findByRole('combobox', { name: '资源 101 的判定' }), '错误');
  await selectOption(screen.getByRole('combobox', { name: '资源 101 的错误类型' }), '字段错误（IP/序列号/型号）');

  // 失败后：标记还在（不要求用户重走「选错误」这一步），下拉仍可用
  await waitFor(() => expect(screen.getByRole('alert')).toBeInTheDocument());
  expect(screen.getByText('待选类型（尚未保存）')).toBeInTheDocument();
  expect(screen.getByRole('combobox', { name: '资源 101 的错误类型' })).toBeEnabled();

  // 直接重选类型即可成功
  await selectOption(screen.getByRole('combobox', { name: '资源 101 的错误类型' }), '字段错误（IP/序列号/型号）');
  await waitFor(() => expect(patches).toHaveLength(2));
  expect(patches[1]).toEqual({ result: 'wrong', error_type: 'field_wrong' });
  await waitFor(() => expect(screen.queryByText('待选类型（尚未保存）')).not.toBeInTheDocument());
});
});
