import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { selectOption } from '@/test/select-option';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsFunctionalAssets from './FunctionalAssets';

// 功能体列表（FR-104 / T-10）。
//
// 断言落在五件事上，每一件都是一次真实会发生的误判：
//   1. 首次无数据 + 写权限 → 卡片里必须有「去建模」（空态决策表第 1 行）
//   2. 未确认的实例必须跟状态一起显示「未确认」：否则 unknown 会被读成「设备全挂了」
//   3. 名称不是表字段，由模板目录反查；模板不在目录里时退回机器码，不能编一个名字
//   4. 建模请求体真的带上了选中的模式与站点（而不是恒为默认的 segment）
//   5. 删除确认框点「取消」时一个 DELETE 都不发

const FA_URL = '/api/v1/mechops/fa';
const TPL_URL = '/api/v1/mechops/fa/templates';
const SITES_URL = '/api/v1/mechops/sites';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

type Row = Record<string, unknown>;

const tpl = (over: Row = {}): Row => ({
  code: 'tunnel_lighting_section',
  ord: 7,
  name_zh: '隧道照明段',
  name_en: 'Tunnel lighting section',
  fa_type: 'tunnel_lighting_section',
  pattern: 'segment',
  fa_level: 2,
  member_policy: 'resource',
  min_required: 2,
  redundancy_mode: 'none',
  criticality_weight: 4,
  kpi: ['可用率'],
  min_rule: '≥2/3 灯具回路',
  members: [
    { label: '灯具回路', resource_type: 'power_device', subtype: 'distribution_panel', role: 'required', qty: 3, weight: 1 },
  ],
  member_slots: 3,
  required_slots: 3,
  device_composable: true,
  ...over,
});

const faRow = (over: Row = {}): Row => ({
  id: 12,
  fa_code: 'FA-TL-01',
  fa_type: 'tunnel_lighting_section',
  template_code: 'tunnel_lighting_section',
  fa_level: 2,
  pattern: 'segment',
  parent_fa_id: 5,
  site_id: 1,
  site_code: 'SITE-T1',
  section_code: 'SEC-1',
  dom: 'dom-a',
  criticality_weight: 4,
  redundancy_mode: 'none',
  min_required: 2,
  state: 'unknown',
  state_reason: '',
  state_mode_override: '',
  confirmed_at: null,
  enabled: true,
  created_at: '2026-12-01T08:00:00Z',
  updated_at: '2026-12-02T09:30:00Z',
  ...over,
});

const siteRow = (over: Row = {}): Row => ({
  id: 1,
  site_code: 'SITE-T1',
  name_zh: '青山隧道',
  name_en: 'Qingshan tunnel',
  site_type: 'tunnel',
  section_code: 'SEC-1',
  stake_number: 'K12+300',
  dom: 'dom-a',
  enabled: true,
  ...over,
});

const permissions = (objs: string[]) => ({
  doms: ['dom-a'],
  objs,
  menu: [{ key: 'fa', path: '/mechops/functional-assets', obj_act: 'mechops:fa:list', can_read: true, can_write: true }],
});

/** click 把「点击 + 它触发的请求 + 请求回来的重渲染」一起放进同一个 act。 */
async function click(el: HTMLElement) {
  await act(async () => {
    await userEvent.setup().click(el);
  });
}

async function renderPage() {
  await act(async () => {
    render(
      <MemoryRouter initialEntries={['/mechops/functional-assets']}>
        <Routes>
          <Route path="/mechops/functional-assets" element={<MeChopsFunctionalAssets />} />
          {/* 建模成功后页面会 navigate 到详情：这里只需证明它跳到了正确的 id。 */}
          <Route path="/mechops/functional-assets/:id" element={<div>FA-DETAIL-PAGE</div>} />
        </Routes>
      </MemoryRouter>,
    );
  });
  // 首屏三个请求（模板目录 / 站点 / 列表）都在微任务里回来：不先结算，
  // 后面每一条断言都会落在半加载的 DOM 上。
  await act(async () => {
    await new Promise((resolve) => { setTimeout(resolve, 0); });
  });
  await act(async () => {
    await new Promise((resolve) => { setTimeout(resolve, 0); });
  });
}

describe('mechops functional asset list', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
    server.use(
      http.get(TPL_URL, () => HttpResponse.json({ items: [tpl()], total: 1 })),
      http.get(SITES_URL, () => HttpResponse.json({ items: [siteRow()], total: 1 })),
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(['mechops:fa:list', 'mechops:fa:write']))),
    );
  });

  it('首次无数据且有写权限：卡片内给出「去建模」主按钮', async () => {
    server.use(http.get(FA_URL, () => HttpResponse.json({ items: [], total: 0 })));

    await renderPage();

    expect(await screen.findByText('还没有任何功能体')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '去建模' })).toBeEnabled();
    // 页头入口与卡片入口都在（设计规范：页头有入口不等于卡片可以省略）
    expect(screen.getByRole('button', { name: '新建功能体' })).toBeEnabled();
  });

  it('未确认的实例：状态旁必须写「未确认」，名称由模板目录反查', async () => {
    server.use(http.get(FA_URL, () => HttpResponse.json({ items: [faRow()], total: 1 })));

    await renderPage();
    const code = await screen.findByText('FA-TL-01');

    // 名称来自模板目录（functional_assets 表里没有 name 列）
    const row = code.closest('tr');
    expect(row).not.toBeNull();
    expect(row).toHaveTextContent('隧道照明段');
    // 5 态字典里的 unknown 与「还没现场确认」是两件事，必须同时可见
    expect(row).toHaveTextContent('未知');
    expect(row).toHaveTextContent('未确认');
    expect(row).toHaveTextContent('L2');
    expect(row).toHaveTextContent('SITE-T1');
    expect(row).toHaveTextContent('区段型');
  });

  it('模板目录里没有的类型：名称退回机器码，不编造', async () => {
    server.use(http.get(FA_URL, () => HttpResponse.json({
      items: [faRow({ template_code: '', fa_type: 'ad_hoc_asset' })],
      total: 1,
    })));

    await renderPage();
    await screen.findByText('FA-TL-01');

    // 类型列与名称列都应是机器码本身
    expect(screen.getAllByText('ad_hoc_asset').length).toBeGreaterThanOrEqual(1);
  });

  it('选「节点型」后说明文案出现，提交体带上该模式与站点', async () => {
    let posted: Row | null = null;
    server.use(
      http.get(FA_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(FA_URL, async ({ request }) => {
        posted = await request.json() as Row;
        return HttpResponse.json(faRow({ id: 42, fa_code: 'FA-NODE-01', pattern: 'node' }));
      }),
    );

    await renderPage();
    await click(screen.getByRole('button', { name: '新建功能体' }));

    // 先定模式：节点型的说明必须现在就说清「由子功能体组成，不直接挂设备」。
    // 断言落在被选中的那个按钮上（aria-pressed），而不是全文里「存在这段文字」——
    // 后者在四个按钮都渲染的情况下会命中多个元素。
    const nodeButton = screen.getByRole('button', { name: /节点型/ });
    await click(nodeButton);
    expect(nodeButton).toHaveAttribute('aria-pressed', 'true');
    expect(nodeButton).toHaveTextContent('由子功能体组成，不直接挂设备');

    const user = userEvent.setup();
    await act(async () => {
      await user.type(screen.getByLabelText('功能体编码'), 'FA-NODE-01');
      await user.type(screen.getByLabelText('类型（fa_type）'), 'tunnel');
    });
    await click(screen.getByRole('button', { name: '建模并去挂成员' }));

    await waitFor(() => expect(posted).not.toBeNull());
    expect(posted).toMatchObject({
      fa_code: 'FA-NODE-01',
      pattern: 'node',
      site_id: 1,
      fa_type: 'tunnel',
    });
    // 建模不等于完事：跳详情页去挂成员
    expect(await screen.findByText('FA-DETAIL-PAGE')).toBeInTheDocument();
  });

  it('筛选无结果：给「清除筛选」，不给「去建模」', async () => {
    server.use(http.get(FA_URL, ({ request }) => {
      const keyword = new URL(request.url).searchParams.get('keyword');
      return HttpResponse.json(keyword
        ? { items: [], total: 0 }
        : { items: [faRow()], total: 1 });
    }));

    await renderPage();
    await screen.findByText('FA-TL-01');

    await act(async () => {
      await userEvent.setup().type(screen.getByLabelText('搜索功能体'), 'nope');
    });

    expect(await screen.findByText('筛选无结果')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '清除筛选' })).toBeEnabled();
    expect(screen.queryByText('还没有任何功能体')).not.toBeInTheDocument();
  });

  it('删除确认框点「取消」：一个 DELETE 都不发', async () => {
    let deleted = 0;
    server.use(
      http.get(FA_URL, () => HttpResponse.json({ items: [faRow()], total: 1 })),
      http.delete(`${FA_URL}/:id`, () => {
        deleted += 1;
        return HttpResponse.json({ ok: true });
      }),
    );
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(false);

    await renderPage();
    await screen.findByText('FA-TL-01');
    await click(screen.getByRole('button', { name: '删除 FA-TL-01' }));

    expect(confirmSpy).toHaveBeenCalledTimes(1);
    expect(deleted).toBe(0);

    // 反向验一次：确认之后必须真的发出去，否则上面的 0 也可能是「按钮没接上」
    confirmSpy.mockReturnValue(true);
    await click(screen.getByRole('button', { name: '删除 FA-TL-01' }));
    await waitFor(() => expect(deleted).toBe(1));
    confirmSpy.mockRestore();
  });

  it('按状态筛选会把 state 传给后端（不是前端过滤）', async () => {
    const seen: string[] = [];
    server.use(http.get(FA_URL, ({ request }) => {
      seen.push(new URL(request.url).searchParams.get('state') ?? '');
      return HttpResponse.json({ items: [faRow()], total: 1 });
    }));

    await renderPage();
    await screen.findByText('FA-TL-01');

    await selectOption(await screen.findByRole('combobox', { name: '按状态筛选' }), '故障');
    // 上面这个选项在 5 态字典里是 down；后端只认机器码
    await waitFor(() => expect(seen).toContain('down'));
  });
});
