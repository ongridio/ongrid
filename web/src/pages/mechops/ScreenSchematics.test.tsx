import { describe, expect, it, vi } from 'vitest';
import { http, HttpResponse } from 'msw';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { server } from '@/test/msw-server';
import { FaDetailPanel, parseStake, ScreenFASection } from './ScreenSchematics';
import type { ScreenFA, ScreenFAPayload, SymptomListItem } from '@/api/mechops';

// T-22 的三类示意与 T-23 的下钻。断言一律落在渲染出来的文字与可访问名称上，
// 不用 className —— 大屏的视觉一致性由真实浏览器截图验收，测试只钉行为。
//
// T-23 补的一份：FaDetailPanel 里的「该功能体的症状」区块。它钉的是四条会真出错
// 的行为：
//
//	① 懒加载：面板挂载才发一次请求，带 fa_id，且**不随大屏重渲染重拉**
//	② 空态：「这个功能体还没有聚合出症状」（不是「无数据」三个字）
//	③ 失败态：「症状加载失败」+ 可重试（重试成功要真的把行渲染出来）；
//	   403 单独一句「没有查看症状的权限」，不给永远会再失败的重试按钮
//	④ 成功态：fault_family 中文名 · 级别 · 「收敛 N 条」· 相对时间

function fa(over: Partial<ScreenFA>): ScreenFA {
  return {
    id: 1, fa_code: 'FA-1', fa_type: 'tunnel_lighting_segment',
    name_zh: '隧道照明段', name_en: 'Tunnel lighting',
    pattern: 'segment', fa_level: 2, site_id: 1, site_code: 'TUN-1',
    section_code: 'SEC-1', state: 'normal', criticality_weight: 3,
    stake_number: 'K12+300',
    members: [{
      resource_id: 10, resource_code: 'L-1', name: '照明回路 1',
      resource_type: 'tunnel_device', role: 'required', status: 'online',
      stake_number: 'K12+300',
    }],
    ...over,
  };
}

function payloadOf(items: ScreenFA[], sites: ScreenFAPayload['sites'] = []): ScreenFAPayload {
  return { items, sites, total: items.length, returned: items.length, computed_at: '2026-12-12T02:00:00Z' };
}

function renderSection(payload: ScreenFAPayload | null | undefined, onSelect = vi.fn()) {
  render(
    <MemoryRouter>
      <ScreenFASection payload={payload} onSelect={onSelect} />
    </MemoryRouter>,
  );
  return onSelect;
}

describe('parseStake', () => {
  it('reads K-notation into metres', () => {
    expect(parseStake('K12+300')).toBe(12300);
    expect(parseStake('K0+050')).toBe(50);
    expect(parseStake('  K7+045 ')).toBe(7045);
  });

  it('returns null instead of inventing a position', () => {
    expect(parseStake('')).toBeNull();
    expect(parseStake(undefined)).toBeNull();
    expect(parseStake('隧道出口')).toBeNull();
    // 缺“+”的写法不猜：猜错就是几百米的定位误差。
    expect(parseStake('K12300')).toBeNull();
  });
});

describe('ScreenFASection', () => {
  it('renders a tunnel profile for tunnel sites', () => {
    renderSection(
      payloadOf(
        [fa({ id: 1, name_zh: '隧道照明段', stake_number: 'K12+300' }), fa({ id: 2, fa_code: 'FA-2', name_zh: '隧道通风区段', stake_number: 'K12+900' })],
        [{ site_id: 1, site_code: 'TUN-1', name_zh: '云台山隧道', name_en: 'Yuntai', site_type: 'tunnel', section_code: 'SEC-1' }],
      ),
    );
    expect(screen.getByText('云台山隧道')).toBeInTheDocument();
    expect(screen.getByText(/隧道纵断面/)).toBeInTheDocument();
    // 纵断面是 SVG：用可访问名称定位，不依赖具体坐标。
    expect(screen.getByRole('img', { name: /TUN-1 隧道纵断面/ })).toBeInTheDocument();
  });

  it('renders a lane strip when every FA in the site is channel-patterned', () => {
    renderSection(payloadOf([
      fa({ id: 1, fa_type: 'toll_lane', name_zh: '入口 01 车道', pattern: 'channel', site_code: 'TOLL-1' }),
      fa({ id: 2, fa_code: 'FA-2', fa_type: 'toll_lane', name_zh: '出口 02 车道', pattern: 'channel', site_code: 'TOLL-1' }),
    ]));
    expect(screen.getByText(/车道示意/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /入口 01 车道/ })).toBeInTheDocument();
  });

  it('falls back to the station grid for everything else', () => {
    renderSection(payloadOf([fa({ name_zh: '变电所', fa_type: 'substation', site_code: 'STA-1' })]));
    expect(screen.getByText(/站区示意/)).toBeInTheDocument();
  });

  it('shows the "去建模" entry when there is no FA at all', () => {
    renderSection(payloadOf([]));
    expect(screen.getByText('还没有功能体')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /去建模/ })).toHaveAttribute('href', '/mechops/fa');
  });

  it('distinguishes loading from a failed request', () => {
    renderSection(undefined);
    expect(screen.getByText(/正在加载功能体示意/)).toBeInTheDocument();
  });

  it('says the FA layer failed without pretending it is still loading', () => {
    renderSection(null);
    expect(screen.getByText(/功能体示意加载失败/)).toBeInTheDocument();
    expect(screen.queryByText(/正在加载功能体示意/)).not.toBeInTheDocument();
  });

  it('reports the selected FA on click', async () => {
    const onSelect = renderSection(payloadOf([fa({ name_zh: '变电所', fa_type: 'substation' })]));
    await userEvent.click(screen.getByRole('button', { name: /变电所/ }));
    expect(onSelect).toHaveBeenCalledTimes(1);
    expect((onSelect.mock.calls[0][0] as ScreenFA).fa_code).toBe('FA-1');
  });

  it('warns when stakes are unparseable instead of pretending the layout is to scale', () => {
    // 必须给 tunnel 类型的站点，否则会走站区网格，测不到纵断面的降级提示。
    renderSection(
      payloadOf(
        [fa({ stake_number: '' }), fa({ id: 2, fa_code: 'FA-2', stake_number: '' })],
        [{ site_id: 1, site_code: 'TUN-1', name_zh: '云台山隧道', name_en: 'Yuntai', site_type: 'tunnel', section_code: 'SEC-1' }],
      ),
    );
    expect(screen.getByText(/没有可用桩号/)).toBeInTheDocument();
    expect(screen.getByText(/不代表里程位置/)).toBeInTheDocument();
  });
});

describe('FaDetailPanel', () => {
  // 面板一挂载就会请求症状（T-23 的懒加载）。每条用例都要有 handler：msw 设成
  // onUnhandledRequest:'error'，漏一个 handler 会红在别的断言上，很难查。
  const SYMPTOMS_URL = '/api/v1/mechops/symptoms';

  function symptom(over: Partial<SymptomListItem> = {}): SymptomListItem {
    return {
      id: 9001,
      fa_id: 1,
      fault_family: 'unreachable',
      level: 'P1',
      title: '功能体症状 · unreachable',
      status: 'open',
      first_fired_at: '2026-12-12T08:00:00+08:00',
      // 3 分钟前 → relativeTime 渲染成「3 分钟前」（钉相对时间，不钉绝对时间）。
      last_fired_at: new Date(Date.now() - 3 * 60_000).toISOString(),
      event_count: 3,
      evidence_count: 3,
      resolved_at: null,
      ...over,
    };
  }

  /** mockSymptoms 注册一个症状列表 handler，并把每次请求的 URL 记下来。 */
  function mockSymptoms(items: SymptomListItem[], total = items.length) {
    const seen: string[] = [];
    server.use(
      http.get(SYMPTOMS_URL, ({ request }) => {
        seen.push(request.url);
        return HttpResponse.json({ items, total });
      }),
    );
    return seen;
  }

  function mockSymptomsFailure() {
    server.use(http.get(SYMPTOMS_URL, () => HttpResponse.json({ code: 'mechops.internal' }, { status: 500 })));
  }

  function renderPanel(faOver: Partial<ScreenFA> = {}, onClose = vi.fn()) {
    const utils = render(
      <MemoryRouter>
        <FaDetailPanel fa={fa(faOver)} onClose={onClose} />
      </MemoryRouter>,
    );
    return { ...utils, onClose };
  }

  it('lists members with role, stake and state, and links to the FA page', async () => {
    mockSymptoms([]);
    renderPanel({ state: 'degraded', state_reason: '必需成员离线 1/2' });
    expect(screen.getByRole('dialog', { name: '功能体详情' })).toBeInTheDocument();
    expect(screen.getByText('必需成员离线 1/2')).toBeInTheDocument();
    expect(screen.getByText('照明回路 1')).toBeInTheDocument();
    expect(screen.getByText('必需 · K12+300')).toBeInTheDocument();
    // B5-D4：这里原来指向旧路径 `/mechops/fa?id=1`，而 `/mechops/fa` 的重定向
    // 会丢掉 `?id` → 点了只落到功能体列表，那个功能体根本没打开。直接链现行详情
    // 路由，别再绕一层重定向。
    expect(screen.getByRole('link', { name: /在功能体中打开/ })).toHaveAttribute('href', '/mechops/functional-assets/1');
    // 等症状区块落定，避免用例结束后还有 setState 在跑。
    await screen.findByText('这个功能体还没有聚合出症状');
  });

  it('shows an explicit empty state when the FA has no member', async () => {
    mockSymptoms([]);
    renderPanel({ members: [] });
    expect(screen.getByText('该功能体还没有成员设备。')).toBeInTheDocument();
    await screen.findByText('这个功能体还没有聚合出症状');
  });

  it('closes on the X button', async () => {
    mockSymptoms([]);
    const { onClose } = renderPanel();
    await screen.findByText('这个功能体还没有聚合出症状');
    await userEvent.click(screen.getByRole('button', { name: '关闭' }));
    expect(onClose).toHaveBeenCalled();
  });

  // --- 症状区块（T-23） ---------------------------------------------------

  it('fetches the symptoms once when the panel opens, filtered by fa_id', async () => {
    const seen = mockSymptoms([symptom()]);
    renderPanel({ id: 42 });
    expect(screen.getByText('正在加载症状…')).toBeInTheDocument();
    await screen.findByText('失联');
    expect(seen).toHaveLength(1);
    const url = new URL(seen[0]);
    expect(url.pathname).toBe(SYMPTOMS_URL);
    expect(url.searchParams.get('fa_id')).toBe('42');
    expect(url.searchParams.get('page_size')).toBe('20');
  });

  it('does not refetch when the screen re-renders the same FA (the 30s poll)', async () => {
    const seen = mockSymptoms([symptom()]);
    const { rerender } = renderPanel({ id: 42 });
    await screen.findByText('失联');

    // 大屏每 30s 会用新的 payload 重渲染：fa 是**新的对象**，但 id 没变。
    // 依赖 fa.id 而不是 fa 就是为了这一刻 —— 详情面板不该跟着轮询重拉。
    rerender(
      <MemoryRouter>
        <FaDetailPanel fa={fa({ id: 42, state: 'down' })} onClose={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(screen.getByText('失联')).toBeInTheDocument());
    expect(seen).toHaveLength(1);
  });

  it('renders family, level, evidence count and relative time for each symptom', async () => {
    mockSymptoms([symptom({ evidence_count: 3, level: 'P1', fault_family: 'unreachable' })]);
    renderPanel();
    expect(await screen.findByText(/收敛 3 条/)).toBeInTheDocument();
    expect(screen.getByText('失联')).toBeInTheDocument();
    expect(screen.getByText('P1')).toBeInTheDocument();
    expect(screen.getByText(/3 分钟前/)).toBeInTheDocument();
    // 标题带条数：1 条症状
    expect(screen.getByText('该功能体的症状 · 1')).toBeInTheDocument();
  });

  it('falls back to 其他故障 for a family the frontend does not know', async () => {
    // 后端将来新增族而前端表还没跟上时，不能渲染空白：宁可显示"其他故障"。
    mockSymptoms([symptom({ fault_family: '', level: 'P3' })]);
    renderPanel();
    await screen.findByText(/收敛 3 条/);
    expect(screen.getByText('其他故障')).toBeInTheDocument();
  });

  it('says the FA has no symptom yet instead of "无数据"', async () => {
    mockSymptoms([], 0);
    renderPanel();
    expect(await screen.findByText('这个功能体还没有聚合出症状')).toBeInTheDocument();
    expect(screen.queryByText('无数据')).not.toBeInTheDocument();
  });

  it('reports a failed symptom load and retries successfully', async () => {
    mockSymptomsFailure();
    renderPanel();
    expect(await screen.findByText('症状加载失败')).toBeInTheDocument();
    // 失败态不能伪装成空态（那会让人以为聚合没产出）。
    expect(screen.queryByText('这个功能体还没有聚合出症状')).not.toBeInTheDocument();

    // 重试：换上成功的 handler，点一下按钮就该把行渲染出来。
    mockSymptoms([symptom({ evidence_count: 6 })]);
    await userEvent.click(screen.getByRole('button', { name: '重试' }));
    expect(await screen.findByText(/收敛 6 条/)).toBeInTheDocument();
    expect(screen.queryByText('症状加载失败')).not.toBeInTheDocument();
  });

  it('says it lacks permission on 403 instead of offering a useless retry', async () => {
    // 大屏值班岗只有 screen:view；症状端点复用 alerts:list，403 是预期状态。
    server.use(
      http.get(SYMPTOMS_URL, () => HttpResponse.json({ code: 'mechops.forbidden' }, { status: 403 })),
    );
    renderPanel();
    expect(await screen.findByText('没有查看症状的权限')).toBeInTheDocument();
    expect(screen.queryByText('症状加载失败')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
  });
});
