import { http, HttpResponse } from 'msw';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { setLocale } from '@/i18n/locale';
import MeChOpsSpare from './Spare';

// ---------------------------------------------------------------------------
// T-42 前端备件库存页：独立验证补测（review）
//
// 为什么不改 Spare.test.tsx：那 4 条是实现者自己写的证据，验证者只在旁边
// 补它**没有覆盖**的那几条。每一条都对应一句实现者的声称，而原 4 条里没有
// 任何一条能区分「照做」与「做错」的地方：
//
//  ① 原「不禁用操作」的断言只遍历现存的按钮 —— 把停产行的按钮**删掉**照样绿
//     （已用变异实测：disabled 变红、render null 变绿）。这里补「行数与按钮数
//     相等」+「三个标志同格并存时该行操作仍在」。
//  ② 原「低库存只认 min>0」的断言无法区分有没有 `min_qty>0` 那条守卫
//     （qty 恒非负，`qty<0` 永不成立），更无法证明页面**不读**服务端的 `low`。
//     这里用「服务端 low 说反话」的两条反向夹具把「只认数字」钉住。
//  ③ 原 409 动作的断言里，服务端给的路径单号与本地单号同为 9 —— 前端自己拼
//     `/stocktakes/${picked.id}/reopen` 也会得到同一个 URL。这里让服务端给一个
//     **不同的单号**，并要求 abandon 的 method 是 DELETE（不是硬编码 POST）。
//  ④ 原 409 夹具只有 1 行 details.items，看不出「只渲染第一行」。
// ---------------------------------------------------------------------------

const URLS = {
  parts: '/api/v1/mechops/spare-parts',
  locations: '/api/v1/mechops/stock-locations',
  levels: '/api/v1/mechops/stock-levels',
  repls: '/api/v1/mechops/replenishments',
  movements: '/api/v1/mechops/stock-movements',
  takes: '/api/v1/mechops/stocktakes',
};

beforeEach(() => server.resetHandlers());
// 语言是模块级 + localStorage 的全局状态，跨用例必须还原，否则第二个用例
// 会在英文态下跑而断言中文文案。
afterEach(() => act(() => setLocale('zh-CN')));

const part = {
  id: 7, part_code: 'SP-0007', name: '摄像机电源', vendor: '', model: '', unit: '个',
  enabled: true, discontinued: false,
  stock: 9, stock_cached: 9, stock_mismatch: 0, low_stock_locations: 1,
  created_at: '2026-12-01T00:00:00Z', updated_at: '2026-12-01T00:00:00Z',
};

const cabinet = {
  id: 3, location_code: 'LOC-S01-01', location_type: 'station', section_code: 'S01',
  name: 'S01-01 站级柜', enabled: true, parent_location_id: 2,
  created_at: '2026-12-01T00:00:00Z', updated_at: '2026-12-01T00:00:00Z',
};

function level(patch: Record<string, unknown>) {
  return {
    id: 101, part_id: 7, part_code: 'SP-0007', part_name: '摄像机电源', unit: '个',
    part_enabled: true, discontinued: false, part_deleted: false,
    location_id: 3, location_code: 'LOC-S01-01', location_type: 'station', section_code: 'S01',
    location_enabled: true,
    qty: 1, min_qty: 2, max_qty: 10, reorder_point: 0, kanban_state: 'low', low: true,
    updated_at: '2026-12-13T00:00:00Z',
    ...patch,
  };
}

const takeDraft = {
  id: 9, take_code: 'ST-20261213-0001', section_code: 'S01', scope_all: false, state: 'draft',
  line_count: 1, counted_count: 1, unentered_count: 0, excluded_count: 0,
  created_by: 42, created_at: '2026-12-13T00:00:00Z',
};

const takeItem = {
  id: 11, stocktake_id: 9, part_id: 7, part_code: 'SP-0007', part_name: '摄像机电源', unit: '个',
  part_enabled: true, part_discontinued: false, part_deleted: false,
  location_id: 3, location_code: 'LOC-S01-01', location_enabled: true, location_deleted: false,
  book_qty: 5, actual_qty: 2, state: 'counted', diff_reason: 'issue_unlogged', note: '',
  diff_qty: -3, direction: 'shortage', updated_at: '2026-12-13T00:00:00Z',
};

function serveBase(opts: { levels?: unknown[]; takes?: unknown[] } = {}) {
  const levels = opts.levels ?? [level({})];
  const takes = opts.takes ?? [];
  server.use(
    http.get(URLS.parts, () => HttpResponse.json({ items: [part], total: 1 })),
    http.get(URLS.locations, () => HttpResponse.json({ items: [cabinet], total: 1 })),
    http.get(URLS.levels, () => HttpResponse.json({ items: levels, total: levels.length })),
    http.get(URLS.repls, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(URLS.movements, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(URLS.takes, () => HttpResponse.json({ items: takes, total: takes.length })),
  );
}

/**
 * rowOf 按库位编码取水位表那一行。
 *
 * 不能用 getByText：同一个库位编码在左侧库位树里也出现一次，而两个元素都
 * 「有」这个文案。直接按 tbody 的行去匹配文本，断言才不会随布局漂移。
 */
function rowOf(locationCode: string): HTMLElement {
  const rows = Array.from(document.querySelectorAll('tbody tr'));
  const hit = rows.find((r) => r.textContent?.includes(locationCode));
  if (!hit) throw new Error(`no table row for ${locationCode}`);
  return hit as HTMLElement;
}

describe('MeChOpsSpare 复核', () => {
  // ① 三个标志同格并存，且操作不是被「藏起来」
  it('停用 + 停产 + 主数据已删除同格并存：三个独立 Chip，该行操作仍可用', async () => {
    serveBase({
      levels: [
        level({ id: 101, location_code: 'LOC-A', qty: 3, min_qty: 0, low: false,
          part_enabled: false, discontinued: true, part_deleted: true }),
        level({ id: 102, location_code: 'LOC-B' }),
        level({ id: 103, location_code: 'LOC-C', qty: 0, min_qty: 0, low: false,
          kanban_state: 'empty' }),
      ],
    });

    render(<MeChOpsSpare />);
    await screen.findAllByText('LOC-A');

    const row = rowOf('LOC-A');
    const statusCell = row.querySelectorAll('td')[4] as HTMLElement;
    // 三个标志各自成一个 Chip（不是合成一个"不可用"，也不是拼成一句话）。
    const chips = Array.from(statusCell.querySelectorAll('[data-slot="badge"]'));
    expect(chips.map((c) => c.textContent)).toEqual(['停用', '停产', '主数据已删除']);
    // 色调分开：停用是中性的灰，停产与删除是红。
    expect(chips.map((c) => c.getAttribute('data-tone'))).toEqual(['default', 'danger', 'danger']);
    // 三者并存时不该再画「正常」。
    expect(within(statusCell).queryByText('正常')).not.toBeInTheDocument();

    // 操作仍在**同一个单元格外的操作列**里，且可用：把按钮删掉也算「不禁用」的
    // 反例，所以这里按行取按钮、再按全表数按钮。
    const rowScan = within(row).getByRole('button', { name: /空箱扫码/ });
    expect(rowScan).toBeEnabled();
    expect(within(row).getByRole('button', { name: '设水位' })).toBeEnabled();
    // 每一行都有自己的空箱扫码（3 行 → 3 颗），而不是「只在正常行上有」。
    expect(screen.getAllByRole('button', { name: /空箱扫码/ })).toHaveLength(3);
  });

  // ② 低库存只认数字，不读服务端 low
  it('服务端 low 说反话时，黄标仍只跟着 qty/min_qty 走', async () => {
    serveBase({
      levels: [
        // 数字上是低库存（1 < 2），但服务端 low=false：页面必须说它低。
        level({ id: 101, location_code: 'LOC-A', qty: 1, min_qty: 2, low: false }),
        // 数字上不低（9 ≥ 2），但服务端 low=true：页面不许说它低。
        level({ id: 102, location_code: 'LOC-B', qty: 9, min_qty: 2, max_qty: 10, low: true,
          kanban_state: 'full' }),
      ],
    });

    render(<MeChOpsSpare />);
    await screen.findAllByText('LOC-A');

    const belowChips = screen.getAllByText('低于下限');
    expect(belowChips).toHaveLength(1);
    expect(rowOf('LOC-A')).toContainElement(belowChips[0]);
    expect(within(rowOf('LOC-B')).queryByText('低于下限')).not.toBeInTheDocument();
    // 条的三态也同源。
    expect(rowOf('LOC-A').querySelector('[data-level-state]')?.getAttribute('data-level-state')).toBe('low');
    expect(rowOf('LOC-B').querySelector('[data-level-state]')?.getAttribute('data-level-state')).toBe('full');
    // 计数与黄标同一口径（都是这一条规则算的）。
    expect(screen.getByText('低于下限 1 条')).toBeInTheDocument();
  });

  // ③ min_qty=0 且 qty=0 的下边界
  it('下限为 0 且数量为 0：是「空箱」，不是「低于下限」，上限显示未设置', async () => {
    serveBase({
      levels: [level({ id: 101, location_code: 'LOC-A', qty: 0, min_qty: 0, max_qty: 0,
        kanban_state: 'empty', low: true })],
    });

    render(<MeChOpsSpare />);
    await screen.findAllByText('LOC-A');

    const row = rowOf('LOC-A');
    expect(within(row).queryByText('低于下限')).not.toBeInTheDocument();
    // 空箱是另一件事：红色 + 自己的文案，与「低于下限」互不替代。
    const bar = row.querySelector('[data-level-state]') as HTMLElement;
    expect(bar.getAttribute('data-level-state')).toBe('empty');
    expect(within(bar).getByRole('img')).toHaveAccessibleName(/数量 0 下限 0 上限 未设置 空箱/);
    expect(screen.getByText('空箱 1 条')).toBeInTheDocument();
    expect(screen.getByText('低于下限 0 条')).toBeInTheDocument();
    // 没设上限时列表列画「—」，不画 0（0 会被读成「上限是 0」）。
    expect(within(row).getByText('0 / —')).toBeInTheDocument();
  });

  // ② 的英文侧：三个标签并排时的实际文案（版面需浏览器实看，这里钉住的是
  // 「三处都不缺英文」与「水位条的可访问名也是英文」）。
  it('英文态：Below floor / Discontinued / Part deleted 三标签同格，水位条语义也走英文', async () => {
    act(() => setLocale('en-US'));
    serveBase({
      levels: [level({ id: 101, location_code: 'LOC-A', part_enabled: false,
        discontinued: true, part_deleted: true })],
    });

    render(<MeChOpsSpare />);
    await screen.findAllByText('LOC-A');

    const row = rowOf('LOC-A');
    const statusCell = row.querySelectorAll('td')[4] as HTMLElement;
    // 三条英文标签都在同一个状态单元格里（并排而不是各占一行、也没有被截断成前缀）。
    for (const label of ['Below floor', 'Discontinued', 'Part deleted']) {
      expect(within(statusCell).getByText(label)).toBeInTheDocument();
    }
    expect(within(row).getByRole('img')).toHaveAccessibleName(/Qty 1 floor 2 ceiling 10 Below floor/);
    expect(within(row).getByRole('button', { name: /Empty scan/ })).toBeEnabled();
  });

  // ④ 409：动作的 label / method / path 全部照抄服务端（含与本地单号不同的路径），
  //    并且 details.items 的**每一行**都渲染
  it('409 的两个动作照抄服务端给的 method+path，details.items 逐行渲染', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const calls: { method: string; path: string }[] = [];
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 88.5, rate_denominator_note: '口径', diff_lines: 1,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [takeItem], total: 1 })),
      http.post(`${URLS.takes}/9/submit`, () => HttpResponse.json({
        error: 'mechops.stocktake_book_changed: x',
        code: 'mechops.stocktake_book_changed',
        details: {
          items: [
            { item_id: 11, part_id: 7, part_code: 'SP-0007', location_id: 3, location_code: 'LOC-S01-01',
              book_qty: 5, current_qty: 3, delta: -2 },
            { item_id: 12, part_id: 8, part_code: 'SP-0008', location_id: 4, location_code: 'LOC-S01-02',
              book_qty: 2, current_qty: 4, delta: 2 },
          ],
          // 服务端给的路径单号（77）故意与本地单号（9）不同：照抄服务端才走 77。
          actions: [
            { action: 'reopen', label: '服务端说：按当前账面重开', method: 'POST', path: '/v1/mechops/stocktakes/77/reopen' },
            { action: 'abandon', label: '服务端说：放弃本单', method: 'DELETE', path: '/v1/mechops/stocktakes/77' },
          ],
        },
      }, { status: 409 })),
      http.post(`${URLS.takes}/77/reopen`, ({ request }) => {
        calls.push({ method: request.method, path: new URL(request.url).pathname });
        return HttpResponse.json({ ...takeDraft, id: 78, take_code: 'ST-0002' }, { status: 201 });
      }),
      http.delete(`${URLS.takes}/77`, ({ request }) => {
        calls.push({ method: request.method, path: new URL(request.url).pathname });
        return HttpResponse.json({ ok: true });
      }),
      http.get(`${URLS.takes}/78/items`, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));
    await user.click(await screen.findByRole('button', { name: '提交并调账' }));

    // 标签原文来自响应，前端不改写。
    expect(await screen.findByRole('button', { name: '服务端说：按当前账面重开' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '服务端说：放弃本单' })).toBeInTheDocument();
    // details.items 两行都要出现（只画第一行会让「等 N 行」变成谎话）。
    expect(screen.getByText(/SP-0007@LOC-S01-01/)).toBeInTheDocument();
    expect(screen.getByText(/SP-0008@LOC-S01-02/)).toBeInTheDocument();
    expect(screen.getByText(/账面 2 → 现在 4/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '服务端说：按当前账面重开' }));
    await waitFor(() => expect(calls).toEqual([
      { method: 'POST', path: '/api/v1/mechops/stocktakes/77/reopen' },
    ]));
  });

  it('409 的 abandon 用服务端给的 DELETE 打过去（不是硬编码 POST）', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const calls: { method: string; path: string }[] = [];
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [takeItem], total: 1 })),
      http.post(`${URLS.takes}/9/submit`, () => HttpResponse.json({
        error: 'x', code: 'mechops.stocktake_book_changed',
        details: {
          items: [],
          actions: [
            { action: 'abandon', label: '放弃（服务端）', method: 'DELETE', path: '/v1/mechops/stocktakes/55' },
          ],
        },
      }, { status: 409 })),
      http.delete(`${URLS.takes}/55`, ({ request }) => {
        calls.push({ method: request.method, path: new URL(request.url).pathname });
        return HttpResponse.json({ ok: true });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));
    await user.click(await screen.findByRole('button', { name: '提交并调账' }));

    await user.click(await screen.findByRole('button', { name: '放弃（服务端）' }));
    await waitFor(() => expect(calls).toEqual([
      { method: 'DELETE', path: '/api/v1/mechops/stocktakes/55' },
    ]));
    // 放弃之后回到列表：没有单可看，不该继续显示明细面板。
    await waitFor(() => expect(screen.queryByRole('button', { name: '返回列表' })).not.toBeInTheDocument());
  });
});

// ---------------------------------------------------------------------------
// 第二轮复验：把上一轮报的三个 High（P1/P2/P3）与 P4/P5/P6 从「人读代码」变成
// 「机器可证伪」。每条都对应一句修复声明，写断言的方式是让它**能被改坏**：
// 分页按 page 参数取数、模板路径不渲染、清空不发任何包、固定列不透底、详情
// 未知时不画 0%、计数器只在 ready 时出现。
// ---------------------------------------------------------------------------

const takeSubmitted = {
  ...takeDraft, state: 'submitted', counted_count: 1, unentered_count: 0,
};

const unenteredItem = (patch: Record<string, unknown>) => ({
  ...takeItem, actual_qty: null, state: 'unentered', diff_reason: '', note: '',
  diff_qty: null, direction: '', ...patch,
});

describe('MeChOpsSpare 复核 · 第二轮', () => {
  // ---- P1：分页 ----
  it('P1 · 250 行的单能翻页：第二页带 page=2 取数，旧「只显示前 N 行」文案已消失', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const asked: string[] = [];
    const row = (id: number, code: string) => unenteredItem({ id, part_code: code });
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, line_count: 250, counted_count: 0, unentered_count: 250,
        rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, ({ request }) => {
        const u = new URL(request.url);
        asked.push(`${u.searchParams.get('page')}/${u.searchParams.get('page_size')}/${u.searchParams.get('state')}`);
        return u.searchParams.get('page') === '2'
          ? HttpResponse.json({ items: [row(201, 'SP-0201')], total: 250 })
          : HttpResponse.json({ items: [row(101, 'SP-0101'), row(102, 'SP-0102')], total: 250 });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    expect(await screen.findByText('SP-0101')).toBeInTheDocument();
    // 首页带的是 page=1 / page_size=200（服务端 Page.Normalize 的上限）/
    // state=unentered（默认视图就是"把剩下的录完"）。
    expect(asked[0]).toBe('1/200/unentered');
    // 分页脚按**服务端总数**算，而不是"本页有几行"。
    expect(screen.getByText('1-2 / 共 250 条')).toBeInTheDocument();
    expect(screen.getByText(/本页 2 行 \/ 共 250 行/)).toBeInTheDocument();
    // 旧的假陈述必须消失（它把"一页 200"说成了"这张单就这么长"）。
    expect(screen.queryByText(/只显示前/)).not.toBeInTheDocument();
    expect(screen.queryByText(/差量大时建议按中心或库位拆成多张单/)).not.toBeInTheDocument();
    // 两个上限各说各的：200 是读，800 是存。
    expect(screen.getByText(/一页最多读 200 行.*一次最多保存 800 行/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /下一页/ }));
    await waitFor(() => expect(asked).toContain('2/200/unentered'));
    expect(await screen.findByText('SP-0201')).toBeInTheDocument();
    expect(screen.queryByText('SP-0101')).not.toBeInTheDocument();
    expect(await screen.findByText('201-201 / 共 250 条')).toBeInTheDocument();
  });

  it('P1 · 「只看未盘」下录完一页保存后，该页行移出，并按同一视图重取', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const asked: string[] = [];
    const patches: unknown[] = [];
    let saved = false;
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, line_count: 1, counted_count: saved ? 1 : 0, unentered_count: saved ? 0 : 1,
        rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, ({ request }) => {
        const u = new URL(request.url);
        asked.push(`${u.searchParams.get('state')}`);
        // 保存之后这一行不再是"未盘"，所以默认视图里它消失了。
        const items = saved && u.searchParams.get('state') === 'unentered' ? [] : [unenteredItem({})];
        return HttpResponse.json({ items, total: items.length });
      }),
      http.patch(`${URLS.takes}/9/items`, async ({ request }) => {
        patches.push(await request.json());
        saved = true;
        return HttpResponse.json({ ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 1 });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    await user.type(await screen.findByLabelText(/实盘数 SP-0007@LOC-S01-01/), '3');
    await user.click(screen.getByRole('button', { name: '保存录入' }));

    await waitFor(() => expect(patches).toHaveLength(1));
    expect((patches[0] as { items: { actual_qty?: number }[] }).items[0].actual_qty).toBe(3);
    // 保存后重取的仍是同一视图（state=unentered），不是偷偷切回"全部"。
    await waitFor(() => expect(asked.filter((s) => s === 'unentered').length).toBeGreaterThanOrEqual(2));
    // 录完的行移出本页，并且文案说清了"移出"，不是让用户以为行丢了。
    await waitFor(() => expect(screen.queryByLabelText(/实盘数 SP-0007@LOC-S01-01/)).not.toBeInTheDocument());
    // R7：提示点明「本页」——保存只提交当前页的行，跨页草稿另算。
    // 断言的意图不变（仍是同一视图重取、已录行移出本页、文案说清"移出"），
    // 改的只是被断言那句提示的字面量。
    expect(await screen.findByText(/已保存本页 1 行（当前只看「未盘」，已录的行已移出本页）/)).toBeInTheDocument();
  });

  // ---- P2：模板路径 + 逐行排除 ----
  it('P2 · 400 里含 {item_id} 的动作不渲染，逐行排除用真实 item_id 顺序发出', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const order: string[] = [];
    let inFlight = 0;
    let maxInFlight = 0;
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [unenteredItem({})], total: 1 })),
      http.post(`${URLS.takes}/9/submit`, () => HttpResponse.json({
        error: 'x', code: 'mechops.stocktake_unentered',
        details: {
          unentered_count: 3,
          lines: [
            { item_id: 101, part_code: 'SP-0007', location_code: 'LOC-S01-01', book_qty: 5 },
            { item_id: 102, part_code: 'SP-0008', location_code: 'LOC-S01-02', book_qty: 2 },
            { item_id: 103, part_code: 'SP-0009', location_code: 'LOC-S01-03', book_qty: 1 },
          ],
          // 服务端修正后不再给动作；这里故意塞一条模板路径的动作和一条"看起来合法"
          // 的，验证前端**两道**都拦得住（apiActions 过滤 + runServerAction 兜底）。
          actions: [
            { action: 'exclude_remaining', label: '把剩下的行标记未盘并排除', method: 'POST', path: '/v1/mechops/stocktakes/9/items/{item_id}/exclude' },
            { action: 'wait', label: '等一会儿再提交', method: 'POST', path: '/v1/mechops/stocktakes/9/submit' },
          ],
        },
      }, { status: 400 })),
      http.post(`${URLS.takes}/9/items/:itemId/exclude`, async ({ params }) => {
        inFlight += 1;
        maxInFlight = Math.max(maxInFlight, inFlight);
        order.push(String(params.itemId));
        await new Promise((r) => setTimeout(r, 10));
        inFlight -= 1;
        return HttpResponse.json({ ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0 });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));
    await user.click(await screen.findByRole('button', { name: '提交并调账' }));

    // ① 含占位符的动作一颗按钮都不渲染；能执行的那条照常渲染。
    expect(await screen.findByRole('button', { name: '等一会儿再提交' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '把剩下的行标记未盘并排除' })).not.toBeInTheDocument();

    // ② 逐行排除由 details.lines 的真实 item_id 驱动，且**顺序**（不并发）。
    await user.click(screen.getByRole('button', { name: '把这 3 行标记「未盘并排除」' }));
    await waitFor(() => expect(order).toEqual(['101', '102', '103']));
    expect(maxInFlight).toBe(1);

    // ③ 文案按动作分支：排除 ≠ "已按当前账面重开"。
    expect(await screen.findByText(/已把 3 行标记「未盘并排除」（不计入相符率分母）/)).toBeInTheDocument();
    expect(screen.queryByText(/已按当前账面重开/)).not.toBeInTheDocument();
  });

  it('P2 · 非 reopen 的动作返回单头时，文案是「已执行…」而不是「已按当前账面重开」', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [takeItem], total: 1 })),
      http.post(`${URLS.takes}/9/submit`, () => HttpResponse.json({
        error: 'x', code: 'mechops.stocktake_book_changed',
        details: {
          items: [],
          actions: [
            { action: 'split_by_section', label: '按中心拆单', method: 'POST', path: '/v1/mechops/stocktakes/9/reopen' },
          ],
        },
      }, { status: 409 })),
      http.post(`${URLS.takes}/9/reopen`, () => HttpResponse.json({
        ...takeDraft, id: 78, take_code: 'ST-0002', rate: 0, rate_denominator_note: '', diff_lines: 0,
      }, { status: 201 })),
      http.get(`${URLS.takes}/78/items`, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));
    await user.click(await screen.findByRole('button', { name: '提交并调账' }));
    await user.click(await screen.findByRole('button', { name: '按中心拆单' }));

    // 返回体里有 id（单头），但动作名不是 reopen —— 不能套用"已重开"的文案。
    expect(await screen.findByText(/已执行「按中心拆单」/)).toBeInTheDocument();
    expect(screen.queryByText(/已按当前账面重开/)).not.toBeInTheDocument();
  });

  // ---- P3：清空实盘数 ----
  it('P3 · 清空实盘数不发 actual_qty、也绝不发 diff_reason 空串，并给出可执行的下一步', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const patches: unknown[] = [];
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 1,
      })),
      // 这一行：book=5 / actual=3 / 原因=领用未登记。
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [takeItem], total: 1 })),
      http.patch(`${URLS.takes}/9/items`, async ({ request }) => {
        patches.push(await request.json());
        return HttpResponse.json({ ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 1 });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    const input = await screen.findByLabelText(/实盘数 SP-0007@LOC-S01-01/);
    await user.clear(input);
    await user.click(screen.getByRole('button', { name: '保存录入' }));

    // 一个包都没发：接口没有"改回未盘"这回事，前端不许假装有。
    expect(patches).toHaveLength(0);
    // 并且要说清"没提交"以及"撤销请用未盘并排除"—— 不是默默吞掉。
    expect(await screen.findByText(/实盘数被清空，但\*\*没有提交\*\*/)).toBeInTheDocument();
    expect(screen.getByText(/要撤销请用「未盘并排除」/)).toBeInTheDocument();

    // 改数时原因**跟着**提交；原因没变就不重发（尤其不发空串）。
    await user.type(input, '4');
    await user.click(screen.getByRole('button', { name: '保存录入' }));
    await waitFor(() => expect(patches).toHaveLength(1));
    const body = patches[0] as { items: Record<string, unknown>[] };
    expect(body.items[0].actual_qty).toBe(4);
    expect('diff_reason' in body.items[0]).toBe(false);
  });

  it('P3 · 把实盘数改回账面数时也不发 diff_reason 空串（收回原因交给服务端）', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const patches: unknown[] = [];
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 1,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [takeItem], total: 1 })),
      http.patch(`${URLS.takes}/9/items`, async ({ request }) => {
        patches.push(await request.json());
        return HttpResponse.json({ ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0 });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    const input = await screen.findByLabelText(/实盘数 SP-0007@LOC-S01-01/);
    await user.clear(input);
    await user.type(input, '5'); // = book_qty，改完就是"无差异"
    await user.click(screen.getByRole('button', { name: '保存录入' }));

    await waitFor(() => expect(patches).toHaveLength(1));
    const body = patches[0] as { items: Record<string, unknown>[] };
    expect(body.items[0].actual_qty).toBe(5);
    // 关键：不发 `diff_reason: ""` —— 那正是上一轮把"有差异无原因"写进库里的路径。
    expect('diff_reason' in body.items[0]).toBe(false);
  });

  // ---- P4：固定操作列不透底 + 收窄 ----
  it('P4 · 每张表的固定操作列单元格都有不透明底色与 w-px（横向滚动不透视）', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    render(<MeChOpsSpare />);
    // 等**表格里**那一行，而不是等库位树里的同名编码（两者都会出现 LOC-S01-01）。
    await waitFor(() => expect(rowOf('LOC-S01-01')).toBeInTheDocument());

    // 库存表（默认 Tab）里就有固定操作列。
    const levelCells = Array.from(document.querySelectorAll('td.sticky'));
    expect(levelCells.length).toBeGreaterThan(0);
    for (const cell of levelCells) {
      expect(cell.className).toContain('bg-zinc-950');
      expect(cell.className).toContain('w-px');
      expect(cell.className).toContain('whitespace-nowrap');
    }

    // 盘点明细表同样（这是列最多、必然横向滚动的那张）。
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [takeItem], total: 1 })),
    );
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));
    await screen.findByRole('button', { name: '提交并调账' });
    await waitFor(() => expect(screen.getByText('SP-0007')).toBeInTheDocument());
    const itemCells = Array.from(document.querySelectorAll('td.sticky'));
    expect(itemCells.length).toBeGreaterThan(0);
    for (const cell of itemCells) {
      expect(cell.className).toContain('bg-zinc-950');
      expect(cell.className).toContain('w-px');
    }
  });

  // ---- P5：详情未知时不画假相符率 ----
  it('P5 · 详情取不到时不相符率不画 0%，画「—（详情未取到）」', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeSubmitted] });

    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({ error: 'boom' }, { status: 500 })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '查看' }));
    await screen.findByRole('button', { name: '返回列表' });

    expect(await screen.findByText(/相符率 —（详情未取到）/)).toBeInTheDocument();
    expect(screen.queryByText(/相符率 0%/)).not.toBeInTheDocument();
    expect(screen.queryByText(/有差异 0 行/)).not.toBeInTheDocument();
  });

  // ---- P6：计数器只在 ready 时出现，并用 total 说"共 N 条" ----
  it('P6 · 水位接口失败时不画「低于下限 0 条」，加载中同理', async () => {
    server.use(
      http.get(URLS.parts, () => HttpResponse.json({ items: [part], total: 1 })),
      http.get(URLS.locations, () => HttpResponse.json({ items: [cabinet], total: 1 })),
      http.get(URLS.levels, () => HttpResponse.json({ error: 'boom' }, { status: 500 })),
      http.get(URLS.repls, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(URLS.movements, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(URLS.takes, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChOpsSpare />);
    // 失败态：区域显示"加载失败"，而计数器一句都不该出现（0 条会读成"一个都不缺"）。
    expect(await screen.findByText('加载失败')).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByText(/低于下限 \d+ 条/)).not.toBeInTheDocument());
    expect(screen.queryByText(/空箱 \d+ 条/)).not.toBeInTheDocument();
  });

  it('P6 · 一页取不满时用 total 说「已加载 M / 共 N 条」', async () => {
    serveBase({
      levels: [level({ id: 101, location_code: 'LOC-A' }), level({ id: 102, location_code: 'LOC-B' })],
    });
    server.use(http.get(URLS.levels, () => HttpResponse.json({
      items: [level({ id: 101, location_code: 'LOC-A' }), level({ id: 102, location_code: 'LOC-B' })],
      total: 300, // 服务端还有 298 条没取（一页上限 200，页面只取一页）
    })));

    render(<MeChOpsSpare />);
    await screen.findAllByText('LOC-A');

    expect(screen.getByText('已加载 2 / 共 300 条')).toBeInTheDocument();
    // 计数仍然只按已加载的那一页算，但**同时**把 2/300 说出来 —— 读者不会把
    // "这一页有 2 条低于下限"误读成"全库只有 2 条"。
    expect(screen.getByText('低于下限 2 条')).toBeInTheDocument();
  });

  // ---- P8（方向由 team-lead 定案）：明细侧也不再抑制「停用」 ----
  it('P8 · 明细行同时显示「停用 + 停产 + 主数据已删除」，与库存表同一口径', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({
        items: [{
          ...takeItem, part_enabled: false, part_discontinued: true, part_deleted: true,
        }],
        total: 1,
      })),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    const row = await waitFor(() => {
      const hit = Array.from(document.querySelectorAll('tbody tr'))
        .find((r) => r.textContent?.includes('LOC-S01-01'));
      if (!hit) throw new Error('no detail row');
      return hit as HTMLElement;
    });
    const chips = Array.from(row.querySelectorAll('[data-slot="badge"]'))
      .filter((c) => ['停用', '停产', '主数据已删除'].includes(c.textContent ?? ''));
    // 三个都画、顺序稳定（停用 → 停产 → 删除）：抑制「停用」会把 fail-closed
    // 那条事实（系统里查不到一件可用的）藏起来，而删除只解释"为什么"。
    expect(chips.map((c) => c.textContent)).toEqual(['停用', '停产', '主数据已删除']);
    expect(chips.map((c) => c.getAttribute('data-tone'))).toEqual(['default', 'danger', 'danger']);
  });
});
