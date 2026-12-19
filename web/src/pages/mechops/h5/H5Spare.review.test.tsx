// 现场端领件 —— T-39 复验补的缺口用例。
//
// 已有 `H5Spare.test.tsx` 覆盖了"逐行要/剩/差"、"盘点整页阻塞"、"断网不入队"、
// "已取消的单不可点"、"不是我的单说清楚"。这里补它**证伪不到**的两处：
//
//  ① 缺口用例的数字必须是**服务端那三个数**，不是页面本地算出来的。
//     原用例里 `level.qty=1`、`requested=2`、服务端 `available=1` 三者自洽 ——
//     于是"用本地余量当剩量、本地相减当差量"的实现同样能通过。这里让服务端的
//     余量与页面加载时的余量**不一致**（现场最常见的情况：页面开着，别人领走了）。
//
//  ② 短缺行只有 `part_code` / `spare_part_id` / `location_id` 等 id 与编码，**没有
//     `part_name` / `unit`**（`biz/mechops/spare_stock_uc.go:93-102`），所以页面的
//     件名是靠 `(spare_part_id, location_id)` 反查**已加载的水位行**补出来的。
//     行本地取不到时（提交失败后把该行减到 0，行已被移除，而短缺卡片还在）退路
//     必须是**件号**，不能是空字符串或错行 —— 现场照着改数量时会看着这块卡片。

import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { loadInspectionQueue, loadQueue } from '@/lib/offlineQueue';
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
  qty: 5,
  min_qty: 0,
  max_qty: 10,
  kanban_state: 'low',
};

function shortageBody(over: Record<string, unknown> = {}) {
  return {
    error: 'mechops.stock_shortage: 领用失败：1 行库存不足',
    code: 'mechops.stock_shortage',
    details: {
      lines: [{
        line_no: 1, spare_part_id: 7, part_code: 'SP-0007', location_id: 3,
        location_code: 'LOC-S01-01', requested: 3, available: 1, shortage: 2,
        ...over,
      }],
      actions: [],
    },
  };
}

beforeEach(() => {
  server.resetHandlers();
  localStorage.clear();
});

function serveBase(qty: number) {
  server.use(
    http.get(ORDERS, () => HttpResponse.json({ items: [order], total: 1 })),
    http.get(LEVELS, () => HttpResponse.json({ items: [{ ...level, qty }], total: 1 })),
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

describe('H5Spare 复验', () => {
  it('短缺的三个数字取服务端：页面余量过期时以 409 里的剩量为准', async () => {
    const user = userEvent.setup();
    // 页面加载时柜里还有 5 个；提交时服务端只剩 1 个（别人刚领走）。
    serveBase(5);
    server.use(http.post(ISSUE, () => HttpResponse.json(shortageBody(), { status: 409 })));

    renderIssue();
    await user.click(await screen.findByRole('button', { name: /摄像机电源/ }));
    await user.click(screen.getByRole('button', { name: '增加 摄像机电源' }));
    await user.click(screen.getByRole('button', { name: '增加 摄像机电源' }));
    await user.click(screen.getByRole('button', { name: '提交领件' }));

    const block = await screen.findByTestId('h5-shortage');
    // 要 3（我点的）、只剩 1（服务端此刻的余量，不是页面上的 5）、差 2。
    expect(block).toHaveTextContent(/要 3 个/);
    expect(block).toHaveTextContent(/LOC-S01-01 只剩 1 个/);
    expect(block).toHaveTextContent(/差 2/);
    // 用页面上的 5 现算会得到"差 -2"或"剩 5"，两种都不许出现。
    expect(block).not.toHaveTextContent(/只剩 5/);
    expect(block).not.toHaveTextContent(/差 -/);
  });

  it('本地行没了（被减到 0）时，短缺行退回件号，不留空白', async () => {
    const user = userEvent.setup();
    serveBase(5);
    server.use(http.post(ISSUE, () => HttpResponse.json(shortageBody(), { status: 409 })));

    renderIssue();
    await user.click(await screen.findByRole('button', { name: /摄像机电源/ }));
    await user.click(screen.getByRole('button', { name: '增加 摄像机电源' }));
    await user.click(screen.getByRole('button', { name: '增加 摄像机电源' }));
    await user.click(screen.getByRole('button', { name: '提交领件' }));

    const block = await screen.findByTestId('h5-shortage');
    expect(block).toHaveTextContent('摄像机电源');

    // 把这一行减到 0（行被移除），短缺卡片仍在 —— 此时按 id 已经反查不到件名了。
    for (let i = 0; i < 3; i += 1) {
      await user.click(screen.getByRole('button', { name: '减少 摄像机电源' }));
    }
    await screen.findByRole('button', { name: '提交领件' });

    const after = screen.getByTestId('h5-shortage');
    // 退路是件号：说得清"是哪一件"，而不是一个空标题或别人的名字。
    expect(within(after).getByText('SP-0007')).toBeInTheDocument();
    // 领件的失败路径一条也不许进队（扣减必须在线完成）。
    expect(await loadQueue()).toHaveLength(0);
    expect(await loadInspectionQueue()).toHaveLength(0);
  });

  it('online/offline 监听在卸载时按同一引用移除（D9）：进出多次不会越积越多', () => {
    const add = vi.spyOn(window, 'addEventListener');
    const remove = vi.spyOn(window, 'removeEventListener');
    try {
      const { unmount } = renderIssue();
      const handlers = (spy: typeof add, type: string) =>
        spy.mock.calls.filter(([t]) => t === type).map(([, fn]) => fn);

      // 只注册一次（effect 的依赖是 []，每次挂载一对）。
      expect(handlers(add, 'offline')).toHaveLength(1);
      expect(handlers(add, 'online')).toHaveLength(1);
      const offHandler = handlers(add, 'offline')[0];
      const onHandler = handlers(add, 'online')[0];

      unmount();

      // 移除的必须是**同一个函数引用**：用一个新的箭头函数"移除"等于没移除，
      // 而这个页面在 H5 里是会被反复进出的（返列表→再进单）。
      expect(handlers(remove, 'offline')).toContain(offHandler);
      expect(handlers(remove, 'online')).toContain(onHandler);
    } finally {
      add.mockRestore();
      remove.mockRestore();
    }
  });
});
