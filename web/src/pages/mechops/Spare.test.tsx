import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import type {
  ReplenishmentRow,
  SparePartView,
  StockLevelRow,
  StockLocationRow,
  StocktakeItemRow,
  StocktakeRow,
} from '@/api/mechops';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChOpsSpare from './Spare';

// ---------------------------------------------------------------------------
// T-42 前端备件库存页：四条断言，对应四处「做错就会误导人」的地方
//
//  ① 三个状态标志分开画：停产红标 / 停用灰标 / 主数据已删除，而**低库存黄标**
//     只由 `min_qty > 0 && qty < min_qty` 决定（min_qty=0 不算低）。
//     三种标签混成一个「不可用」会把「这件件还能用」从界面上抹掉。
//  ② 盘点提交 409 必须把服务端给的两个动作**照原样**渲染，连路径都用响应里的
//     （不是前端拼 `/stocktakes/9/reopen`）。
//  ③ 空态区分「首次无数据」与「筛选无结果」，前者给主按钮。
//  ④ 空箱扫码是幂等接口：第二次扫同一个柜子返回既有单，文案必须说「已经有一条」。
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

// ---- 夹具 ----

const part: SparePartView = {
  id: 7, part_code: 'SP-0007', name: '摄像机电源', vendor: '', model: '', unit: '个',
  enabled: true, discontinued: false,
  stock: 9, stock_cached: 9, stock_mismatch: 0, low_stock_locations: 1,
  created_at: '2026-12-01T00:00:00Z', updated_at: '2026-12-01T00:00:00Z',
};

const partDiscontinued: SparePartView = {
  ...part, id: 8, part_code: 'SP-0008', name: '老型号电源', discontinued: true,
  discontinued_at: '2026-11-01T00:00:00Z',
};

const cabinet: StockLocationRow = {
  id: 3, location_code: 'LOC-S01-01', location_type: 'station', section_code: 'S01',
  name: 'S01-01 站级柜', enabled: true, parent_location_id: 2,
  created_at: '2026-12-01T00:00:00Z', updated_at: '2026-12-01T00:00:00Z',
};

function level(patch: Partial<StockLevelRow>): StockLevelRow {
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

const takeDraft: StocktakeRow = {
  id: 9, take_code: 'ST-20261213-0001', section_code: 'S01', scope_all: false, state: 'draft',
  line_count: 1, counted_count: 1, unentered_count: 0, excluded_count: 0,
  created_by: 42, created_at: '2026-12-13T00:00:00Z',
};

const takeItem: StocktakeItemRow = {
  id: 11, stocktake_id: 9, part_id: 7, part_code: 'SP-0007', part_name: '摄像机电源', unit: '个',
  part_enabled: true, part_discontinued: false, part_deleted: false,
  location_id: 3, location_code: 'LOC-S01-01', location_enabled: true, location_deleted: false,
  book_qty: 5, actual_qty: 2, state: 'counted', diff_reason: 'issue_unlogged', note: '',
  diff_qty: -3, direction: 'shortage', updated_at: '2026-12-13T00:00:00Z',
};

const repl = (patch: Partial<ReplenishmentRow> = {}): ReplenishmentRow => ({
  id: 5, repl_code: 'RPL-20261213-0001', part_id: 7, part_code: 'SP-0007', part_name: '摄像机电源',
  unit: '个', part_discontinued: false, from_location_id: 2, from_location_code: 'LOC-S01-C',
  to_location_id: 3, to_location_code: 'LOC-S01-01', requested_qty: 4, received_qty: 0,
  state: 'open', source: 'kanban_scan', note: '', created_by: 42,
  created_at: '2026-12-13T00:00:00Z', ...patch,
});

/**
 * serveBase 装上页面挂载时一定会发的六个读请求。
 *
 * 不装的话 msw 会把未匹配的请求判为 unhandled，页面落进错误态 —— 那会让
 * 「空态」与「加载失败」混在一起，而这两件事正是本文件要分开验的。
 */
function serveBase(opts: {
  parts?: SparePartView[];
  levels?: StockLevelRow[];
  takes?: StocktakeRow[];
} = {}) {
  const parts = opts.parts ?? [part];
  const levels = opts.levels ?? [level({})];
  server.use(
    http.get(URLS.parts, () => HttpResponse.json({ items: parts, total: parts.length })),
    http.get(URLS.locations, () => HttpResponse.json({ items: [cabinet], total: 1 })),
    http.get(URLS.levels, () => HttpResponse.json({ items: levels, total: levels.length })),
    http.get(URLS.repls, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(URLS.movements, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(URLS.takes, () => HttpResponse.json({ items: opts.takes ?? [], total: (opts.takes ?? []).length })),
  );
}

describe('MeChOpsSpare', () => {
  // ① 三态
  it('低库存黄标只认 min>0，停产/停用/删除各自成标签且不禁用操作', async () => {
    serveBase({
      parts: [part, partDiscontinued],
      levels: [
        // 黄标：qty 1 < min 2
        level({}),
        // 停产件的同 (件, 柜)：不低（min=0），但带红标
        level({ id: 102, part_id: 8, part_code: 'SP-0008', discontinued: true, qty: 6, min_qty: 0, max_qty: 10, low: false, kanban_state: 'full' }),
        // 主数据已被软删：fail-closed 的 part_deleted
        level({ id: 103, part_id: 99, part_code: 'SP-0099', part_deleted: true, part_enabled: false, qty: 3, min_qty: 0, max_qty: 10, low: false }),
        // min_qty=0 且 qty=1 的边界：**不算**低于下限
        level({ id: 104, qty: 1, min_qty: 0, low: false }),
      ],
    });

    render(<MeChOpsSpare />);

    // 等待水位表出现。柜号在左侧库位树和表格里各出现一次，所以用 findAll。
    await screen.findAllByText('LOC-S01-01');

    // 黄标只出现一次：只有 qty1/min2 那条。min_qty=0 的两条不许被算成低库存。
    expect(screen.getAllByText('低于下限')).toHaveLength(1);
    expect(screen.getByText('停产')).toBeInTheDocument();
    expect(screen.getByText('主数据已删除')).toBeInTheDocument();
    // 停用与停产仍可领用 → 它们对应的「空箱扫码」按钮必须是**可用**的：
    // 把按钮禁掉等于告诉运维「这个柜子不用管了」，而柜子里确实有 6 个件。
    for (const btn of screen.getAllByRole('button', { name: /空箱扫码/ })) {
      expect(btn).toBeEnabled();
    }
    // 水位条的语义写在 aria-label 里（数量/下限/上限/状态），条本身不撒谎。
    expect(screen.getByRole('img', { name: /数量 1 下限 2 上限 10 低于下限/ })).toBeInTheDocument();
  });

  // ② 409 的两个动作
  it('盘点提交 409 渲染服务端给的两个动作，并按响应里的路径发请求', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    let reopenedPath = '';
    server.use(
      // 打开明细会重新取一次详情（列表投影里没有相符率，见 openTake 的注释）。
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '相符率 = 无差异行数 ÷ 本单提交行数', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [takeItem], total: 1 })),
      http.post(`${URLS.takes}/9/submit`, () => HttpResponse.json({
        error: 'mechops.stocktake_book_changed: 盘点单 ST-20261213-0001 提交时账面已变动',
        code: 'mechops.stocktake_book_changed',
        details: {
          items: [
            { item_id: 11, part_id: 7, part_code: 'SP-0007', location_id: 3, location_code: 'LOC-S01-01', book_qty: 5, current_qty: 3, delta: -2 },
          ],
          actions: [
            { action: 'reopen', label: '按当前账面重开（保留已录实盘数）', method: 'POST', path: '/v1/mechops/stocktakes/9/reopen' },
            { action: 'abandon', label: '放弃本单（再次盘点需重新建单）', method: 'DELETE', path: '/v1/mechops/stocktakes/9' },
          ],
        },
      }, { status: 409 })),
      http.post(`${URLS.takes}/9/reopen`, ({ request }) => {
        reopenedPath = new URL(request.url).pathname;
        return HttpResponse.json({ ...takeDraft, id: 10, take_code: 'ST-20261213-0002', rate: 0, rate_denominator_note: '', diff_lines: 0 }, { status: 201 });
      }),
      http.get(`${URLS.takes}/10/items`, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));

    // 打开这张草稿单的录入界面。
    await user.click(await screen.findByRole('button', { name: '录入' }));
    // 单号在「会拦住领件」的横幅与明细页头各出现一次，所以按「明细页头才有
    // 的那颗提交按钮」确认已经打开了这张单。
    expect(await screen.findByRole('button', { name: '提交并调账' })).toBeInTheDocument();
    expect(screen.getAllByText('ST-20261213-0001').length).toBeGreaterThanOrEqual(1);

    await user.click(screen.getByRole('button', { name: '提交并调账' }));

    // 两个动作的**标签原文**来自响应，前端不改写。
    const reopen = await screen.findByRole('button', { name: '按当前账面重开（保留已录实盘数）' });
    expect(screen.getByRole('button', { name: '放弃本单（再次盘点需重新建单）' })).toBeInTheDocument();
    // 受影响的行与「账面 5 → 现在 3」也要看得见。
    expect(screen.getByText(/SP-0007@LOC-S01-01/)).toBeInTheDocument();
    expect(screen.getByText(/账面 5 → 现在 3/)).toBeInTheDocument();
    // 重开必须提示「已录实盘数会保留」—— 那是用户点它的全部理由。
    expect(screen.getByText(/你已录的实盘数会原样保留/)).toBeInTheDocument();

    // 点下去必须打到**响应里给的**那条路径（不是前端自己拼的）。
    await user.click(reopen);
    await waitFor(() => expect(reopenedPath).toBe('/api/v1/mechops/stocktakes/9/reopen'));
  });

  // ③ 空态（无备件 / 无盘点）
  it('无备件与无盘点各给一条带主按钮的空态', async () => {
    const user = userEvent.setup();
    serveBase({ parts: [], levels: [], takes: [] });

    render(<MeChOpsSpare />);

    expect(await screen.findByText('还没有备件主数据')).toBeInTheDocument();
    // 首次无数据 + 有写权限 → 卡片内给主按钮（不是只有页头一个入口）。
    expect(screen.getByRole('button', { name: '新建备件' })).toBeInTheDocument();

    await user.click(screen.getByRole('tab', { name: '盘点' }));
    expect(await screen.findByText('还没有盘点单')).toBeInTheDocument();
    // 页头与空态卡片共用同一个处理函数，所以入口有两个 —— 这正是决策表
    // 「页头已有入口不意味着卡片内省略入口」的要求。
    const newTake = screen.getAllByRole('button', { name: '新建盘点' });
    expect(newTake.length).toBeGreaterThanOrEqual(1);
    expect(newTake[0]).toBeEnabled();
    // 「还没有备件」的卡片不该跑到盘点 Tab 里来（两个空态各管一块）。
    expect(screen.queryByText('还没有备件主数据')).not.toBeInTheDocument();
  });

  // ④ 空箱扫码幂等
  it('空箱扫码第二次返回既有单时说的是「已经有一条」，不是「又建了一张」', async () => {
    const user = userEvent.setup();
    serveBase({ levels: [level({ qty: 0, min_qty: 2, kanban_state: 'empty', low: true })] });

    let scans = 0;
    server.use(
      http.post(`${URLS.levels}/101/empty-scans`, () => {
        scans += 1;
        const body = repl({ requested_qty: 10 });
        return HttpResponse.json(scans === 1
          ? { ...body, existing: false, message: '已生成补货需求' }
          : { ...body, existing: true, message: '这个柜子已经有一条待补货需求' });
      }),
    );

    render(<MeChOpsSpare />);
    const buttons = await screen.findAllByRole('button', { name: /空箱扫码/ });

    await user.click(buttons[0]);
    expect(await screen.findByText(/已生成补货需求 RPL-20261213-0001/)).toBeInTheDocument();

    await user.click(buttons[0]);
    // 第二次：单号相同、文案说「已经有一条」——这正是幂等对用户的意义。
    expect(await screen.findByText(/已经有一条待补货需求：RPL-20261213-0001（未重复建单）/)).toBeInTheDocument();
    expect(scans).toBe(2);
  });

  // ---------------------------------------------------------------------------
  // P1：300 行的单必须能翻页 —— 服务端把 page_size 顶在 200，没有分页时
  // 第 201 行之后在界面上根本不存在，用户录不进也排除不了，提交永远 400。
  // ---------------------------------------------------------------------------
  it('总行数超过一页时能翻页，并且每页都真的按 page 参数取数', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    // 一页 200 行：只造 3 行真数据 + total=250，是为了让用例跑得快而不失证明力
    // （200 行 × 9 个控件的 jsdom 渲染只会拖慢测试，不会多证明任何东西）。
    const rowOf = (id: number, code: string): StocktakeItemRow => ({
      ...takeItem, id, part_code: code, part_name: `件 ${code.slice(-4)}`, actual_qty: null, state: 'unentered',
      diff_reason: '', diff_qty: null, direction: '',
    });
    const pages: Record<string, StocktakeItemRow[]> = {
      '1': [rowOf(101, 'SP-0101'), rowOf(102, 'SP-0102'), rowOf(103, 'SP-0103')],
      '2': [rowOf(201, 'SP-0201'), rowOf(202, 'SP-0202')],
    };
    const asked: string[] = [];
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, line_count: 250, counted_count: 0, unentered_count: 250, rate: 0,
        rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, ({ request }) => {
        const page = new URL(request.url).searchParams.get('page') ?? '1';
        asked.push(page);
        return HttpResponse.json({ items: pages[page] ?? [], total: 250 });
      }),
      http.post(`${URLS.takes}/9/submit`, () => HttpResponse.json({
        ...takeDraft, state: 'submitted', line_count: 250, counted_count: 250, unentered_count: 0,
        rate: 100, rate_denominator_note: '口径', diff_lines: 0,
      })),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    // 第一页：3 行可见，但**总数是 250** —— 分页脚必须按 total 算能不能翻。
    expect(await screen.findByText('SP-0101')).toBeInTheDocument();
    expect(screen.getByText('1-3 / 共 250 条')).toBeInTheDocument();
    expect(screen.getByText(/本页 3 行 \/ 共 250 行/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /下一页/ }));
    // 第二页：page=2 真的发出去了，且渲染的是第二页的行。
    await waitFor(() => expect(asked).toContain('2'));
    expect(await screen.findByText('SP-0201')).toBeInTheDocument();
    expect(screen.queryByText('SP-0101')).not.toBeInTheDocument();

    // 而且这张 250 行的单**能提交**（P1 的后果就是"永远提交不了"）。
    await user.click(screen.getByRole('button', { name: '提交并调账' }));
    expect(await screen.findByText('已提交，库存已按实盘调整')).toBeInTheDocument();
  });

  // ---------------------------------------------------------------------------
  // P2：带模板占位符的动作一律不渲染
  // ---------------------------------------------------------------------------
  it('details.actions 里带 {item_id} 的动作不渲染，能执行的那条照常渲染', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [takeItem], total: 1 })),
      http.post(`${URLS.takes}/9/submit`, () => HttpResponse.json({
        error: 'x', code: 'mechops.stocktake_unentered',
        details: {
          unentered_count: 1,
          lines: [{ item_id: 31, part_code: 'SP-0101', location_code: 'LOC-S01-01', book_qty: 2 }],
          actions: [
            { action: 'exclude_remaining', label: '把剩下的行标记未盘并排除', method: 'POST', path: '/v1/mechops/stocktakes/9/items/{item_id}/exclude' },
            { action: 'abandon', label: '放弃本单', method: 'DELETE', path: '/v1/mechops/stocktakes/9' },
          ],
        },
      }, { status: 400 })),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));
    await user.click(await screen.findByRole('button', { name: '提交并调账' }));

    // 模板路径的按钮**不存在**（点下去只会打到 %7Bitem_id%7D）。
    expect(await screen.findByRole('button', { name: '放弃本单' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '把剩下的行标记未盘并排除' })).not.toBeInTheDocument();
    // 逐行排除由 details.lines 的真实 item_id 驱动，所以这条按钮在。
    expect(screen.getByRole('button', { name: '把这 1 行标记「未盘并排除」' })).toBeInTheDocument();
  });

  // ---------------------------------------------------------------------------
  // P3：清空实盘数不发 diff_reason: ""（那会造出"有差异、无原因"的行）
  // ---------------------------------------------------------------------------
  it('清空实盘数不提交任何东西，更不会发 diff_reason 空串', async () => {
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
        return HttpResponse.json({ ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 1 });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    // 这一行是 book=5 / actual=3 / 原因=领用未登记。把实盘数清空。
    const input = await screen.findByRole('spinbutton', { name: /实盘数 SP-0007@LOC-S01-01/ });
    await user.clear(input);
    await user.click(screen.getByRole('button', { name: '保存录入' }));

    // 一个请求都没发：清空只改本地视图，接口没有"改回未盘"这回事。
    expect(patches).toHaveLength(0);
    expect(await screen.findByText(/行的实盘数被清空，但/)).toBeInTheDocument();

    // 反向：真正改数时，原因必须跟着提交（不是"干脆不发原因"）。
    // 这一行的 actual 原本是 2（book=5），改成 4 才算"改过"。
    await user.type(input, '4');
    await user.click(screen.getByRole('button', { name: '保存录入' }));
    await waitFor(() => expect(patches).toHaveLength(1));
    const body = patches[0] as { items: { actual_qty?: number; diff_reason?: string }[] };
    expect(body.items[0].actual_qty).toBe(4);
    // 原因没变就不重发；**更不会**发空串（发空串正是 P3 的 bug）。
    expect(body.items[0].diff_reason).toBeUndefined();
  });

  // ---------------------------------------------------------------------------
  // R1（High）：已提交单的「查看」路径必须是"看全部"，不是"只看未盘"
  //
  // 上一轮为了修"盘不完"把默认视图写死成 unentered，于是已提交单一进来就是
  // 0 行，界面写「这张单没有明细行」—— 而同一屏还写着"已盘 3 / 共 3"。
  // 这是账实对账的证据页，自相矛盾比没有更糟。
  // ---------------------------------------------------------------------------
  it('已提交单点「查看」按全部行取数，不会显示「这张单没有明细行」', async () => {
    const user = userEvent.setup();
    const submitted: StocktakeRow = {
      ...takeDraft, state: 'submitted', line_count: 3, counted_count: 3, unentered_count: 0,
      submitted_at: '2026-12-13T02:00:00Z',
    };
    serveBase({ takes: [submitted] });

    const askedState: (string | null)[] = [];
    const rows = [101, 102, 103].map((id) => ({
      ...takeItem, id, part_code: `SP-0${id}`, part_name: `件 ${id}`,
    }));
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...submitted, rate: 100, rate_denominator_note: '口径', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, ({ request }) => {
        const st = new URL(request.url).searchParams.get('state');
        askedState.push(st);
        // 服务端真的按 state 过滤：一张已提交单没有"未盘"行。
        if (st === 'unentered') return HttpResponse.json({ items: [], total: 0 });
        return HttpResponse.json({ items: rows, total: rows.length });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '查看' }));

    // 三行都看得见，且没有"这张单没有明细行"那句话。
    expect(await screen.findByText('SP-0101')).toBeInTheDocument();
    expect(screen.getByText('SP-0102')).toBeInTheDocument();
    expect(screen.getByText('SP-0103')).toBeInTheDocument();
    expect(screen.queryByText('这张单没有明细行')).not.toBeInTheDocument();
    expect(screen.queryByText(/没有未盘的行/)).not.toBeInTheDocument();
    // 而且取数时**没有**带 state=unentered（那是草稿视图）。
    expect(askedState).not.toContain('unentered');
  });

  // ---------------------------------------------------------------------------
  // R2：未录行只改备注也必须存得进去（服务端明确允许这条路径）
  // ---------------------------------------------------------------------------
  it('未录行只改备注时发出 1 个 PATCH：带 note、不带 actual_qty', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const patches: unknown[] = [];
    const blank: StocktakeItemRow = {
      ...takeItem, actual_qty: null, state: 'unentered', diff_reason: '', diff_qty: null, direction: '',
    };
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, counted_count: 0, unentered_count: 1, rate: 0, rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, () => HttpResponse.json({ items: [blank], total: 1 })),
      http.patch(`${URLS.takes}/9/items`, async ({ request }) => {
        patches.push(await request.json());
        return HttpResponse.json({ ...takeDraft, rate: 0, rate_denominator_note: '', diff_lines: 0 });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    await user.type(await screen.findByLabelText(/备注 SP-0007@LOC-S01-01/), '明天再盘');
    await user.click(screen.getByRole('button', { name: '保存录入' }));

    await waitFor(() => expect(patches).toHaveLength(1));
    const body = patches[0] as { items: Record<string, unknown>[] };
    expect(body.items[0].note).toBe('明天再盘');
    // 没录的数不许被"顺手补成 0"或空串。
    expect('actual_qty' in body.items[0]).toBe(false);
    expect('diff_reason' in body.items[0]).toBe(false);
    // R7：提示里的「行」只算**本页**提交的行，跨页草稿另算，所以文案点明「本页」。
    // 草稿单默认视图是「只看未盘」，因此后面还会跟一句「已录的行已移出本页」。
    expect(await screen.findByText(/已保存本页 1 行/)).toBeInTheDocument();
  });

  // ---------------------------------------------------------------------------
  // R3：翻页不许静默清空未保存的输入
  // ---------------------------------------------------------------------------
  it('第 1 页输入的实盘数翻到第 2 页再回来仍在，且不提示"没有需要保存的修改"', async () => {
    const user = userEvent.setup();
    serveBase({ takes: [takeDraft] });

    const pageOne: StocktakeItemRow = {
      ...takeItem, id: 101, part_code: 'SP-0101', part_name: '件 0101',
      actual_qty: null, state: 'unentered', diff_reason: '', diff_qty: null, direction: '',
    };
    const pageTwo: StocktakeItemRow = { ...pageOne, id: 201, part_code: 'SP-0201', part_name: '件 0201' };
    server.use(
      http.get(`${URLS.takes}/9`, () => HttpResponse.json({
        ...takeDraft, line_count: 2, counted_count: 0, unentered_count: 2, rate: 0,
        rate_denominator_note: '', diff_lines: 0,
      })),
      http.get(`${URLS.takes}/9/items`, ({ request }) => {
        const page = new URL(request.url).searchParams.get('page') ?? '1';
        const items = page === '2' ? [pageTwo] : [pageOne];
        return HttpResponse.json({ items, total: 2 });
      }),
    );

    render(<MeChOpsSpare />);
    await user.click(await screen.findByRole('tab', { name: '盘点' }));
    await user.click(await screen.findByRole('button', { name: '录入' }));

    await user.type(await screen.findByLabelText(/实盘数 SP-0101@LOC-S01-01/), '3');
    await user.click(screen.getByRole('button', { name: /下一页/ }));
    expect(await screen.findByText('SP-0201')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /上一页/ }));
    const back = await screen.findByLabelText(/实盘数 SP-0101@LOC-S01-01/);
    // 草稿按 item_id 键、天然跨页 —— 翻回来必须还在。
    expect((back as HTMLInputElement).value).toBe('3');
  });
});

// ---------------------------------------------------------------------------
// T51-14：没有 `spare:list` 时这一页给整页 403，而不是"空表 + 六条报错条"
//
// 备件页的读面在 T51-07 从借用的 `resources:list` 换成了自有键 `spare:list`
// （18 条读路由一起换）。页面上仍然带着旧口径的话，就会出现
// 「有 resources:list、没有 spare:list」的账号看到页面、然后每个 Tab 都红。
//
// 两个方向：无键 → 403 空态（且不许写成"暂无数据"）；有键 → 正常渲染。
// ---------------------------------------------------------------------------
describe('MeChOpsSpare 读权限', () => {
  const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

  function servePermissions(objs: string[]) {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json({
      doms: ['dom:S01'],
      objs,
      menu: [{
        key: 'spare', path: '/mechops/spare',
        obj_act: 'mechops:spare:list',
        can_read: objs.includes('mechops:spare:list'),
        can_write: objs.includes('mechops:stock:write'),
      }],
      role: 'mechops_viewer',
      roles: { 'dom:S01': 'mechops_viewer' },
      mixed_roles: false,
    })));
  }

  beforeEach(() => {
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'v@example.test', role: 'user' });
  });

  it('没有 spare:list → 整页 403，且不写成"暂无数据"', async () => {
    // 只有借来的旧键：正是重挂之后会漏的那种账号。
    servePermissions(['mechops:resources:list']);

    render(<MeChOpsSpare />);

    expect(await screen.findByText('没有这个页面的访问权限')).toBeInTheDocument();
    // 与区域级 403 逐字相同（说明书 §3.11 原话）。
    expect(screen.getByText('无权限访问该资源，请联系管理员')).toBeInTheDocument();
    expect(screen.getByText(/mechops:spare:list/)).toBeInTheDocument();
    // 三个 Tab 与空表都不该出现：它们会让人以为"备件库是空的"。
    expect(screen.queryByRole('tab', { name: '库存' })).not.toBeInTheDocument();
    expect(screen.queryByText('暂无数据')).not.toBeInTheDocument();
  });

  it('有 spare:list → 正常渲染（不许顺手把整页锁死）', async () => {
    servePermissions(['mechops:spare:list']);
    server.use(
      http.get(URLS.parts, () => HttpResponse.json({ items: [part], total: 1 })),
      http.get(URLS.locations, () => HttpResponse.json({ items: [cabinet], total: 1 })),
      http.get(URLS.levels, () => HttpResponse.json({ items: [level({})], total: 1 })),
      http.get(URLS.repls, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(URLS.movements, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(URLS.takes, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChOpsSpare />);

    expect(await screen.findByRole('tab', { name: '库存' })).toBeInTheDocument();
    expect(screen.queryByText('没有这个页面的访问权限')).not.toBeInTheDocument();
  });
});
