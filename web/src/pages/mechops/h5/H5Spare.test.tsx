// 现场端领件 —— T-39 验收。
//
// 四条断言，都对应"现场会被卡住或被误导"的地方：
//
//  ① 库存不足的 409 要**逐行**说清"要几 / 剩几 / 差几"（`details.lines`），
//     不是一句"库存不足"；
//  ② 盘点进行中的 409 是**整页阻塞**且不给重试按钮（反复点提交只会让人以为是自己填错了）；
//  ③ 已取消/已关闭的单在列表里就不可点，附理由（不让人点进去再吃 409）；
//  ④ 断网时领件**不入离线队列**，只提示"需要联网"（扣减必须在线完成）。

import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { loadQueue, loadInspectionQueue } from '@/lib/offlineQueue';
import H5Spare, { H5SpareOrderList } from './H5Spare';

const ORDERS = '/api/v1/mechops/h5/orders';
const ISSUE = '/api/v1/mechops/h5/orders/:id/part-issues';
const LEVELS = '/api/v1/mechops/h5/stock-levels';

const order = {
  id: 7,
  order_no: 'WO-20261213-0001',
  title: 'K12 摄像机不亮',
  status: 'processing',
  section_code: 'S01',
  dom: 'dom:1',
  created_at: '2026-12-13T00:00:00Z',
};

const level = {
  id: 101,
  part_id: 7,
  part_code: 'SP-0007',
  part_name: '摄像机电源',
  unit: '个',
  part_enabled: true,
  discontinued: false,
  part_deleted: false,
  location_id: 3,
  location_code: 'LOC-S01-01',
  section_code: 'S01',
  qty: 1,
  min_qty: 0,
  max_qty: 10,
  kanban_state: 'low',
};

beforeEach(() => {
  server.resetHandlers();
  localStorage.clear();
});

function serveBase() {
  server.use(
    http.get(ORDERS, () => HttpResponse.json({ items: [order], total: 1 })),
    http.get(LEVELS, () => HttpResponse.json({ items: [level], total: 1 })),
  );
}

function renderIssue() {
  return render(
    <MemoryRouter initialEntries={['/mechops/h5/spare/7']}>
      <Routes>
        <Route path="/mechops/h5/spare/:orderId" element={<H5Spare />} />
        <Route path="/mechops/h5/spare" element={<H5SpareOrderList />} />
      </Routes>
    </MemoryRouter>,
  );
}

describe('H5Spare', () => {
  it('库存不足时逐行显示 要 / 剩 / 差，而不是一句"库存不足"', async () => {
    const user = userEvent.setup();
    serveBase();
    server.use(http.post(ISSUE, () => HttpResponse.json({
      error: 'mechops.stock_shortage: 领用失败：1 行库存不足',
      code: 'mechops.stock_shortage',
      details: {
        lines: [{
          line_no: 1, spare_part_id: 7, part_code: 'SP-0007', location_id: 3,
          location_code: 'LOC-S01-01', requested: 2, available: 1, shortage: 1,
        }],
        actions: [],
      },
    }, { status: 409 })));

    renderIssue();
    // 选件（余量 1，说明服务端在 409 里给的 available 与页面一致）。
    await user.click(await screen.findByRole('button', { name: /摄像机电源/ }));
    // 加到 2 个（比余量多一个）。
    await user.click(screen.getByRole('button', { name: '增加 摄像机电源' }));
    await user.click(screen.getByRole('button', { name: '提交领件' }));

    const block = await screen.findByTestId('h5-shortage');
    expect(block).toHaveTextContent('库存不足，整单未生效（一件都没扣）');
    // 三组数字都要在：要 2 个 / 只剩 1 个 / 差 1。
    expect(block).toHaveTextContent(/要 2 个/);
    expect(block).toHaveTextContent(/LOC-S01-01 只剩 1 个/);
    expect(block).toHaveTextContent(/差 1/);
    // 并且给了下一步（减少数量 / 换库位）。
    expect(block).toHaveTextContent(/减少数量后重试/);
  });

  it('盘点进行中：整页阻塞、给单号、不给重试按钮', async () => {
    const user = userEvent.setup();
    serveBase();
    server.use(http.post(ISSUE, () => HttpResponse.json({
      error: 'mechops.stocktake_in_progress: 盘点进行中，这些库位的备件暂不可领件',
      code: 'mechops.stocktake_in_progress',
      details: { stocktake_id: 9, take_code: 'ST-20261213-0001', actions: [] },
    }, { status: 409 })));

    renderIssue();
    await user.click(await screen.findByRole('button', { name: /摄像机电源/ }));
    await user.click(screen.getByRole('button', { name: '提交领件' }));

    expect(await screen.findByText(/本路段正在盘点，暂时不能领件/)).toBeInTheDocument();
    // 单号要说出来，否则现场不知道该找谁。
    expect(screen.getByText(/ST-20261213-0001/)).toBeInTheDocument();
    // **不给重试**：这不是填错了，反复点只会把现场拖进循环。
    expect(screen.queryByRole('button', { name: '提交领件' })).not.toBeInTheDocument();
    expect(screen.getByRole('link', { name: '返回工单列表' })).toBeInTheDocument();
  });

  it('断网时领件不入离线队列，只说"需要联网"', async () => {
    const user = userEvent.setup();
    serveBase();
    server.use(http.post(ISSUE, () => HttpResponse.error()));

    renderIssue();
    await user.click(await screen.findByRole('button', { name: /摄像机电源/ }));
    await user.click(screen.getByRole('button', { name: '提交领件' }));

    expect(await screen.findByText(/领件不能离线保存/)).toBeInTheDocument();
    // 两条队列都必须还是空的：领件扣库存，离线扣 = 账永远对不上。
    expect(await loadQueue()).toHaveLength(0);
    expect(await loadInspectionQueue()).toHaveLength(0);
  });

  it('已取消的单在列表里就不可点，并说明理由', async () => {
    server.use(http.get(ORDERS, () => HttpResponse.json({
      items: [
        { ...order, id: 8, order_no: 'WO-8', status: 'cancelled' },
        order,
      ],
      total: 2,
    })));

    render(
      <MemoryRouter initialEntries={['/mechops/h5/spare']}>
        <Routes>
          <Route path="/mechops/h5/spare" element={<H5SpareOrderList />} />
        </Routes>
      </MemoryRouter>,
    );

    expect(await screen.findByText(/这张单已结束，不能再领件/)).toBeInTheDocument();
    // 已取消的那张没有可点入口；在途的那张有。
    expect(screen.queryByRole('button', { name: /WO-8/ })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: /WO-20261213-0001/ })).toBeInTheDocument();
  });

  it('同一张单在列表与领件页都按"我的工单"取数：不是我的单直接说清', async () => {
    server.use(http.get(ORDERS, () => HttpResponse.json({ items: [], total: 0 })));
    renderIssue();
    await waitFor(() => expect(screen.getByText(/这张单不在你的工单列表里/)).toBeInTheDocument());
    // 拿不到单就不该画选件区（避免"能点但没有单"的假界面）。
    expect(screen.queryByRole('button', { name: /摄像机电源/ })).not.toBeInTheDocument();
  });

  it('领件成功后重拉水位（D6）：照旧余量再加一件会白吃 409', async () => {
    const user = userEvent.setup();
    let loads = 0;
    server.use(
      http.get(ORDERS, () => HttpResponse.json({ items: [order], total: 1 })),
      // 第一次 5 个，领完之后只剩 0 个 —— 页面必须跟着更新，而不是留着旧数字。
      http.get(LEVELS, () => {
        loads += 1;
        return HttpResponse.json({ items: [{ ...level, qty: loads === 1 ? 5 : 0 }], total: 1 });
      }),
      http.post(ISSUE, () => HttpResponse.json({ lines: [] })),
    );

    renderIssue();
    await user.click(await screen.findByRole('button', { name: /摄像机电源/ }));
    await user.click(screen.getByRole('button', { name: '提交领件' }));
    expect(await screen.findByText(/领件已提交/)).toBeInTheDocument();

    await waitFor(() => expect(loads).toBe(2));
    // 余量刷新之后，这一行的按钮变成不可点（0 个），不会再让人点进去吃 409。
    const row = await screen.findByRole('button', { name: /摄像机电源/ });
    expect(row).toBeDisabled();
    expect(screen.getByText('剩 0')).toBeInTheDocument();
  });

  it('筛选无结果给「清除筛选」（D8）', async () => {
    const user = userEvent.setup();
    serveBase();
    renderIssue();
    await screen.findByRole('button', { name: /摄像机电源/ });

    await user.type(screen.getByLabelText('搜索备件或库位'), '不存在');
    expect(screen.getByText(/没有匹配的备件/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '清除筛选' }));
    // 清掉之后列表回来（而且关键词输入框也空了）。
    expect(await screen.findByRole('button', { name: /摄像机电源/ })).toBeInTheDocument();
  });

  it('断网事件翻转 online 状态（D9）：不用等提交失败才发现', async () => {
    serveBase();
    renderIssue();
    await screen.findByRole('button', { name: /摄像机电源/ });
    // 先加一行，让"提交"这个动作本来是可用的。
    await userEvent.setup().click(screen.getByRole('button', { name: /摄像机电源/ }));
    expect(screen.getByRole('button', { name: '提交领件' })).toBeEnabled();

    // 页面已经打开着，此时断网 —— 原实现只在渲染时读一次 navigator.onLine。
    act(() => {
      window.dispatchEvent(new Event('offline'));
    });
    expect(await screen.findByText(/领件扣减库存，不能离线提交/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '提交领件' })).toBeDisabled();

    act(() => {
      window.dispatchEvent(new Event('online'));
    });
    await waitFor(() => expect(screen.getByRole('button', { name: '提交领件' })).toBeEnabled());
  });

  it('领件成功但水位重拉失败：done 横幅提示余量可能过期（R3）', async () => {
    const user = userEvent.setup();
    let loads = 0;
    server.use(
      http.get(ORDERS, () => HttpResponse.json({ items: [order], total: 1 })),
      // 第一次成功；领件之后的第二次拉取失败（现场信号飘了）。
      http.get(LEVELS, () => {
        loads += 1;
        if (loads > 1) return HttpResponse.error();
        return HttpResponse.json({ items: [level], total: 1 });
      }),
      http.post(ISSUE, () => HttpResponse.json({ lines: [] })),
    );

    renderIssue();
    await user.click(await screen.findByRole('button', { name: /摄像机电源/ }));
    await user.click(screen.getByRole('button', { name: '提交领件' }));

    // 领件确实成功了 —— 但余量没刷新，必须说出来，否则下一件会照旧数字白吃 409。
    expect(await screen.findByText(/领件已提交/)).toBeInTheDocument();
    expect(await screen.findByTestId('h5-levels-stale')).toHaveTextContent('余量未能刷新，提交前请刷新页面');
  });
});
