import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import { selectOption } from '@/test/select-option';
import MeChopsLedgerCheck from './LedgerCheck';

// 抽检页补充测试（T-11 复核）。
//
// 为什么另起一个文件：LedgerCheck.test.tsx 的 5 条用例里，只读态只用
// **1 条明细**验证，而且只断言了两个下拉 + 提交按钮；「每一行都只读」
// 「不能提交第二次」「逐条判定真的发 PATCH 并回填」这三件事没有任何断言。
// 这里补的正是这三条 —— 它们是这张单的会计属性（提交即锁账），
// 单行通过不代表 10 行通过。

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

const permissions = (objs: string[]) => ({ doms: ['dom-a'], objs, menu: [] });

async function tick() {
  await act(async () => { await new Promise((resolve) => { setTimeout(resolve, 0); }); });
}

async function renderPage() {
  await act(async () => {
    render(
      <MemoryRouter>
        <MeChopsLedgerCheck />
      </MemoryRouter>,
    );
  });
  await tick();
  await tick();
}

describe('mechops ledger check page — 只读彻底性与逐条判定', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(['mechops:resources:list', 'mechops:ledger:write']))),
    );
  });

  it('已提交：三行明细的判定/错误类型/备注全部禁用，且不再出现「开整改单」', async () => {
    const check = checkRow({ state: 'submitted', accuracy: 33.33, submitted_at: '2026-12-02T08:00:00Z' });
    const items = [
      item({ id: 1, resource_id: 101, result: 'correct' }),
      item({ id: 2, resource_id: 102, result: 'wrong', error_type: 'field_wrong', order_id: 77 }),
      item({ id: 3, resource_id: 103, result: 'wrong', error_type: 'missing' }),
    ];
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, items))),
    );

    await renderPage();
    const user = userEvent.setup();
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '打开' }));
    });

    // 每一行 × 两个下拉 + 一个备注框，逐个断言，不是只查第一行/表头
    for (const id of [101, 102, 103]) {
      expect(screen.getByRole('combobox', { name: `资源 ${id} 的判定` })).toBeDisabled();
      expect(screen.getByRole('combobox', { name: `资源 ${id} 的错误类型` })).toBeDisabled();
      expect(screen.getByLabelText(`资源 ${id} 的备注`)).toBeDisabled();
    }
    // 第 3 行是 wrong 且没有整改单：只读后不应再给「开整改单」入口
    expect(screen.queryByRole('button', { name: '开整改单' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '提交并锁定' })).toBeDisabled();
  });

  it('已提交：再点提交不会发第二次请求（不只是按钮变灰）', async () => {
    const check = checkRow({ state: 'submitted', accuracy: 100, submitted_at: '2026-12-02T08:00:00Z' });
    let submitCalls = 0;
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [item({ result: 'correct' })]))),
      http.post(`${CHECKS_URL}/5/submit`, () => {
        submitCalls += 1;
        return HttpResponse.json(detailOf(check, [item({ result: 'correct' })]));
      }),
    );

    await renderPage();
    const user = userEvent.setup();
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '打开' }));
    });

    const submit = await screen.findByRole('button', { name: '提交并锁定' });
    await act(async () => { await user.click(submit); });
    await tick();

    expect(submitCalls).toBe(0);
    // 点不动是「禁用」的结果，不是「点了才被后端拒」的结果：后端一次都没被打到
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('选「错误」不发请求、错误类型下拉立刻可用；改回「正确」再改回「错误」仍只发一次带齐的 PATCH', async () => {
    const check = checkRow();
    let current = item({ result: 'pending' });
    const patches: { result?: string; error_type?: string }[] = [];
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [current]))),
      http.patch(`${CHECKS_URL}/5/items/1`, async ({ request }) => {
        const body = await request.json() as { result?: string; error_type?: string };
        patches.push(body);
        // 真实后端规则（ledger_uc.go:263-270）：判错不带 error_type 一律 400。
        // 这个 mock 不是「顺着实现写」——它让「先发一半」的写法无处可逃。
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
    const user = userEvent.setup();
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '打开' }));
    });

    const resultSelect = await screen.findByRole('combobox', { name: '资源 101 的判定' });
    const errorSelect = screen.getByRole('combobox', { name: '资源 101 的错误类型' });
    // 未判错时错误类型下拉禁用（后端对「非 wrong 却带 error_type」同样 400）
    expect(errorSelect).toBeDisabled();

    // ① 选「错误」：一个请求都不发，错误类型下拉立刻可用
    await selectOption(resultSelect, '错误');
    expect(patches).toHaveLength(0);
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    await waitFor(() => expect(errorSelect).toBeEnabled());

    // ② 改主意选「正确」：待选标记必须清掉，否则类型下拉会一直亮着
    await selectOption(resultSelect, '正确');
    await waitFor(() => expect(patches).toEqual([{ result: 'correct' }]));
    await waitFor(() => expect(errorSelect).toBeDisabled());

    // ③ 再改回「错误」：仍然不发请求（中间态不粘、也不重复提交）
    await selectOption(resultSelect, '错误');
    expect(patches).toHaveLength(1);
    await waitFor(() => expect(errorSelect).toBeEnabled());

    // ④ 补类型 → 只发一次，两个字段齐备
    await selectOption(errorSelect, '字段错误（IP/序列号/型号）');
    await waitFor(() => expect(patches).toHaveLength(2));
    expect(patches[1]).toEqual({ result: 'wrong', error_type: 'field_wrong' });
    expect(current).toMatchObject({ result: 'wrong', error_type: 'field_wrong' });
    // 落库后不再有错误提示，判定下拉回填为「错误」
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
    expect(screen.getByRole('combobox', { name: '资源 101 的判定' })).toHaveTextContent('错误');
  });

  it('历史回填的判错行：改错误类型直接一次 PATCH，不走两段式', async () => {
    const check = checkRow();
    // 后端回填的历史判错：result 已是 wrong 且带 error_type
    let current = item({ id: 1, result: 'wrong', error_type: 'missing' });
    const patches: { result?: string; error_type?: string }[] = [];
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [current]))),
      http.patch(`${CHECKS_URL}/5/items/1`, async ({ request }) => {
        const body = await request.json() as { result?: string; error_type?: string };
        patches.push(body);
        current = item({ id: 1, result: body.result ?? current.result, error_type: body.error_type ?? '' });
        return HttpResponse.json(current);
      }),
    );

    await renderPage();
    const user = userEvent.setup();
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '打开' }));
    });

    const errorSelect = await screen.findByRole('combobox', { name: '资源 101 的错误类型' });
    // 已经是 wrong：类型下拉必须直接可用，不需要再选一次「错误」
    expect(errorSelect).toBeEnabled();

    await selectOption(errorSelect, '台账缺失（现场有、账上没有）');
    await waitFor(() => expect(patches).toHaveLength(1));
    expect(patches[0]).toEqual({ result: 'wrong', error_type: 'missing' });
  });

  it('PATCH 失败（500）后：不落库、不假装成功，重选「错误」+ 类型即可重试', async () => {
    const check = checkRow();
    let current = item({ id: 1, result: 'pending' });
    let attempts = 0;
    const patches: { result?: string; error_type?: string }[] = [];
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [current]))),
      http.patch(`${CHECKS_URL}/5/items/1`, async ({ request }) => {
        const body = await request.json() as { result?: string; error_type?: string };
        patches.push(body);
        attempts += 1;
        if (attempts === 1) {
          return HttpResponse.json({ error: 'internal error', code: 'mechops.internal' }, { status: 500 });
        }
        current = item({ id: 1, result: body.result ?? current.result, error_type: body.error_type ?? '' });
        return HttpResponse.json(current);
      }),
    );

    await renderPage();
    const user = userEvent.setup();
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '打开' }));
    });

    await selectOption(await screen.findByRole('combobox', { name: '资源 101 的判定' }), '错误');
    await selectOption(screen.getByRole('combobox', { name: '资源 101 的错误类型' }), '字段错误（IP/序列号/型号）');

    // 第一次被打回：错误必须露出来，且服务端状态没被改成 wrong
    expect(await screen.findByRole('alert')).toHaveTextContent('internal error');
    expect(current).toMatchObject({ result: 'pending', error_type: '' });

    // 重试路径可用：再选一次「错误」+ 类型，仍是「带齐两个字段」的一条 PATCH
    await selectOption(screen.getByRole('combobox', { name: '资源 101 的判定' }), '错误');
    await selectOption(screen.getByRole('combobox', { name: '资源 101 的错误类型' }), '字段错误（IP/序列号/型号）');
    await waitFor(() => expect(patches).toHaveLength(2));
    expect(patches[1]).toEqual({ result: 'wrong', error_type: 'field_wrong' });
    expect(current).toMatchObject({ result: 'wrong', error_type: 'field_wrong' });
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
  });

  // ⚠️ 本条按后端真实契约（biz/mechops/ledger_uc.go:263-270 与
  // ledger_uc_test.go:217-219「want invalid_argument for a wrong item without
  // error_type」）收紧 mock：判错必须同时带 error_type。当前实现必挂，交给
  // Engineer 修：「判定」下拉选中「错误」时不应立刻发 {result:"wrong"}，
  // 而应让错误类型下拉先可用，两者齐备后用一次 PATCH 提交。
  it('判错可达：选「错误」后必须能补错误类型并落库，不能被后端 400 卡死', async () => {
    const check = checkRow();
    let current = item({ result: 'pending' });
    const patches: { result?: string; error_type?: string }[] = [];
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({ items: [check], total: 1 })),
      http.get(`${CHECKS_URL}/5`, () => HttpResponse.json(detailOf(check, [current]))),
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
        current = item({ result: body.result ?? current.result, error_type: body.error_type ?? '' });
        return HttpResponse.json(current);
      }),
    );

    await renderPage();
    const user = userEvent.setup();
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '打开' }));
    });

    await selectOption(await screen.findByRole('combobox', { name: '资源 101 的判定' }), '错误');

    // 1) 不允许把后端一定会 400 的请求发出去再报错给运营看
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
    // 2) 错误类型下拉必须立刻可用，否则补不齐 error_type
    await waitFor(() => expect(screen.getByRole('combobox', { name: '资源 101 的错误类型' })).toBeEnabled());
    // 3) 补齐后一次 PATCH 落库
    await selectOption(screen.getByRole('combobox', { name: '资源 101 的错误类型' }), '字段错误（IP/序列号/型号）');
    await waitFor(() => expect(current).toMatchObject({ result: 'wrong', error_type: 'field_wrong' }));
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });
});

/** detailOf wraps one check + its items in the shape GET /ledger-checks/{id} returns. */
function detailOf(check: Record<string, unknown>, items: Record<string, unknown>[]) {
  const decided = items.filter((i) => i.result !== 'pending').length;
  const correct = items.filter((i) => i.result === 'correct').length;
  const wrong = items.filter((i) => i.result === 'wrong').length;
  return {
    check,
    items,
    accuracy: {
      correct,
      wrong,
      pending: items.length - decided,
      decided,
      accuracy: decided ? Math.round((correct / decided) * 10000) / 100 : 0,
      accuracy_set: decided > 0,
    },
  };
}
