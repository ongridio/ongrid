import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { Sidebar } from './Sidebar';
import { useAuth } from '@/store/auth';
import { useUi } from '@/store/ui';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import { server } from '@/test/msw-server';

vi.mock('@/store/me', () => ({
  useMe: () => ({ me: null, loading: false, error: null, refresh: vi.fn() }),
  usePermissions: () => ({ isAdmin: false, canMutate: true, role: 'user' }),
}));

describe('Sidebar configurable sections', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    useAuth.setState({ token: null, refreshToken: null, email: 'user@example.com', role: 'user' });
    useUi.setState({ sidebarCollapsed: false, sessionsCollapsed: false, sessionsPreviewOpen: false, sessionsTriggerHovered: false });
    server.use(
      http.get('/api/v1/chat/sessions', () => HttpResponse.json({ items: [], total: 0 })),
      http.get('/api/v1/system-settings', () => HttpResponse.json({ items: [], total: 0 })),
    );
  });

  it('reveals auto-hidden sessions from the menu header only on chat routes', () => {
    useUi.setState({ sessionsCollapsed: true });
    const view = render(<MemoryRouter><Sidebar /></MemoryRouter>);
    expect(screen.queryByRole('button', { name: '展开会话栏' })).not.toBeInTheDocument();
    const trigger = screen.getByLabelText('会话栏预览区域');
    fireEvent.pointerEnter(trigger.closest('[data-session-reveal]')!, { pointerType: 'mouse' });
    expect(useUi.getState().sessionsPreviewOpen).toBe(true);
    expect(useUi.getState().sessionsCollapsed).toBe(true);
    view.unmount();
    useUi.setState({ sessionsPreviewOpen: false, sessionsTriggerHovered: false });
    render(<MemoryRouter initialEntries={['/devices']}><Sidebar /></MemoryRouter>);
    expect(screen.queryByRole('button', { name: '展开会话栏' })).not.toBeInTheDocument();
    fireEvent.pointerEnter(screen.getByRole('link', { name: 'Ongrid 首页' }).closest('[data-session-reveal]')!, { pointerType: 'mouse' });
    expect(useUi.getState().sessionsPreviewOpen).toBe(false);
  });

  it('uses the icon rail on narrow screens without overwriting desktop preferences', () => {
    let matches = true;
    let notify: (() => void) | undefined;
    const media = {
      get matches() { return matches; },
      media: '(max-width: 767px)', onchange: null,
      addEventListener: vi.fn((_event: string, listener: () => void) => { notify = listener; }),
      removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn(), dispatchEvent: vi.fn(),
    };
    vi.stubGlobal('matchMedia', vi.fn(() => media));
    try {
      const view = render(<MemoryRouter><Sidebar /></MemoryRouter>);
      fireEvent.click(screen.getAllByRole('button', { name: '展开侧边栏' })[0]);
      expect(screen.getByRole('button', { name: '折叠侧边栏' })).toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: '折叠侧边栏' }));
      expect(useUi.getState().sidebarCollapsed).toBe(false);
      act(() => { matches = false; notify?.(); });
      expect(screen.getByRole('button', { name: '折叠侧边栏' })).toBeInTheDocument();
      act(() => useUi.getState().setSidebarCollapsed(true));
      expect(screen.getAllByRole('button', { name: '展开侧边栏' })).toHaveLength(2);
      view.unmount();
      expect(media.removeEventListener).toHaveBeenCalledWith('change', expect.any(Function));
    } finally { vi.unstubAllGlobals(); }
  });

  it('隐藏子菜单并从父菜单管理入口恢复', async () => {
    const user = userEvent.setup({ skipHover: true });
    render(
      <MemoryRouter>
        <Sidebar />
      </MemoryRouter>,
    );

    expect(await screen.findByRole('link', { name: '网络设备' })).toBeInTheDocument();

      fireEvent.click(screen.getByRole('button', { name: '从侧栏取消固定网络设备' }));


    expect(screen.queryByRole('link', { name: '网络设备' })).not.toBeInTheDocument();
    expect(localStorage.getItem('sidebar.section.resources.hidden')).toContain('network-devices');


      await user.click(screen.getByRole('button', { name: '管理基础设施菜单' }));

    const checkbox = await screen.findByRole('checkbox', { name: '网络设备' });
    expect(checkbox).not.toBeChecked();

      fireEvent.click(checkbox);


    await waitFor(() => {
      expect(screen.getByRole('link', { name: '网络设备' })).toBeInTheDocument();
    });
    expect(localStorage.getItem('sidebar.section.resources.hidden')).toBe('[]');
  }, 20000);

  it.each([null, '[]', '["agent-observability"]'])('Agent 观测不再出现在侧栏及菜单管理，兼容旧设置：%s', async (saved) => {
    if (saved !== null) localStorage.setItem('sidebar.section.observability.hidden', saved);
    const user = userEvent.setup({ skipHover: true });
    render(<MemoryRouter initialEntries={['/traces']}><Sidebar /></MemoryRouter>);

    expect(screen.getByRole('link', { name: '链路' })).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Agent' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '管理监控告警菜单' }));
    expect(await screen.findByRole('checkbox', { name: '链路' })).toBeChecked();
    expect(screen.queryByRole('checkbox', { name: 'Agent' })).not.toBeInTheDocument();
  });

  it('所有可折叠分组都提供菜单管理入口', () => {
    render(
      <MemoryRouter>
        <Sidebar />
      </MemoryRouter>,
    );

    expect(screen.getByRole('button', { name: '管理Agent菜单' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '管理知识库菜单' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '管理基础设施菜单' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '管理监控告警菜单' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '管理日常菜单' })).toBeInTheDocument();
  });

  it('可选升级菜单设置读取失败时仍保持默认导航', async () => {
    server.use(
      http.get('/api/v1/system-settings', () => HttpResponse.error()),
    );

    render(
      <MemoryRouter>
        <Sidebar />
      </MemoryRouter>,
    );

    expect(await screen.findByRole('link', { name: '网络设备' })).toBeInTheDocument();
  });

  it('keeps chat sessions out of the navigation menu', () => {
    render(<MemoryRouter><Sidebar /></MemoryRouter>);
    expect(screen.queryByText('会话')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '批量删除会话' })).not.toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// 机电运维分组按 /permissions/me 的 menu[].can_read 过滤
//
// 后端每个 mechops 端点都有自己的 obj:act 守卫，所以这里的过滤只是「别把点了
// 必然 403 的入口摆出来」。因此失败时必须 fail-open：权限接口抖一下就让所有人
// 看不见整个模块，比多显示几个进不去的入口糟糕得多。
// ---------------------------------------------------------------------------
describe('Sidebar mechops menu gating', () => {
  const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

  /**
   * MENU_PATHS is every entry the mechops group lists, in sidebar order.
   *
   * 这份清单必须跟着侧栏一起长：它是「全部可读」用例的输入，也是
   * 「只显示可读的三项」用例里 can_read=false 的来源。少了哪一条，menuCanRead
   * 就会对那条 fail-open（不在 payload 里的路径一律可见），于是「只显示三项」
   * 会多出几个入口、「全部不可读」也不再全隐 —— 这个用例从 T-09 起就是这样
   * 红着的（当时新增了数据契约与台账抽检两条却没人更新清单），T-10 又加了
   * 功能体建模，一并补齐：15 条。T-41 加了巡检计划，共 16 条；T-42 加了备件库存（/mechops/spare），共 17 条；
   * T-52 加了系统设置（/mechops/settings），共 18 条；T-45 加了知识库
   * （/mechops/knowledge），共 19 条；T-54 加了绩效评价（/mechops/performance）与
   * 周期报表（/mechops/reports），共 **21** 条（后端菜单 22 条 = 21 + /mechops/h5）。
   *
   * ⚠️ 这里与 Go 侧 permissions_menu_test.go 的 sidebarMechopsPaths 必须**双向相等**：
   * 后端菜单多一条 = 一个谁也用不上的授权说明；侧栏多一条 = 那个入口对所有角色
   * 都是 fail-open 显示、点进去 403。两边各写一次是刻意的摩擦。
   */
  const MENU_PATHS = [
    '/mechops/screen', '/mechops/overview', '/mechops/sites', '/mechops/resources',
    '/mechops/functional-assets', '/mechops/types', '/mechops/contracts', '/mechops/collect',
    '/mechops/alerts', '/mechops/rules', '/mechops/diagnosis', '/mechops/orders',
    '/mechops/inspection', '/mechops/spare', '/mechops/ledger-checks', '/mechops/audit', '/mechops/views',
    '/mechops/settings', '/mechops/knowledge',
    '/mechops/performance', '/mechops/reports',
  ];

  /** payloadFor builds a /permissions/me body where exactly `readable` is readable. */
  function payloadFor(readable: string[]) {
    return {
      doms: ['dom:G3'],
      objs: readable.map((path) => `${path}:list`),
      menu: MENU_PATHS.map((path) => ({
        key: path.replace('/mechops/', ''),
        path,
        obj_act: `${path}:list`,
        can_read: readable.includes(path),
        can_write: false,
      })),
    };
  }

  /** mechopsLinks reads the rendered mechops entries off their href. */
  function mechopsLinks(): Element[] {
    return Array.from(document.querySelectorAll('a[href^="/mechops/"]'));
  }

  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    // 缓存是模块级单例：不清掉上一个用例的结果会串到这个用例。
    clearMechopsPermissions();
    // token 必须在，否则 hook 按「未登录」处理、根本不发请求。
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
    useUi.setState({ sidebarCollapsed: false, sessionsCollapsed: false, sessionsPreviewOpen: false, sessionsTriggerHovered: false });
    server.use(
      http.get('/api/v1/chat/sessions', () => HttpResponse.json({ items: [], total: 0 })),
      http.get('/api/v1/system-settings', () => HttpResponse.json({ items: [], total: 0 })),
    );
  });

  it('显示全部 21 个入口当每一项都可读', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(payloadFor(MENU_PATHS))));

    render(<MemoryRouter><Sidebar /></MemoryRouter>);

    await waitFor(() => expect(mechopsLinks()).toHaveLength(MENU_PATHS.length));
    for (const name of ['运维大屏', '总览', '站点管理', '资产台账', '功能体建模', '类型与指标',
      '数据契约', '采集配置', '告警中心', '告警规则', '故障定位', '处置工单',
      '巡检计划', '备件库存', '台账抽检', '日志留痕', '视图模板', '系统设置',
      '绩效评价', '周期报表']) {
      expect(screen.getByRole('link', { name })).toBeInTheDocument();
    }
  });

  it('只显示可读的三项，分组标题保留', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(
      payloadFor(['/mechops/resources', '/mechops/alerts', '/mechops/views']),
    )));

    render(<MemoryRouter><Sidebar /></MemoryRouter>);

    await waitFor(() => expect(mechopsLinks()).toHaveLength(3));
    expect(screen.getByRole('link', { name: '资产台账' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '告警中心' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '视图模板' })).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: '站点管理' })).not.toBeInTheDocument();
    expect(screen.queryByRole('link', { name: '运维大屏' })).not.toBeInTheDocument();
    // 还有可读项，所以分组标题（含它的菜单管理入口）必须留着。
    expect(screen.getByRole('button', { name: '管理机电运维菜单' })).toBeInTheDocument();
  });

  it('全部不可读时连分组标题一起隐藏', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(payloadFor([]))));

    render(<MemoryRouter><Sidebar /></MemoryRouter>);

    await waitFor(() => expect(screen.queryByRole('button', { name: '管理机电运维菜单' })).not.toBeInTheDocument());
    expect(mechopsLinks()).toHaveLength(0);
    expect(screen.queryByText('机电运维')).not.toBeInTheDocument();
    // 别的分组不受影响 —— 过滤只作用于机电运维这一组。
    expect(screen.getByRole('link', { name: '网络设备' })).toBeInTheDocument();
  });

  it('权限接口失败时 fail-open：21 个入口照常显示', async () => {
    server.use(http.get(PERMISSIONS_URL, () => new HttpResponse('boom', { status: 500 })));

    render(<MemoryRouter><Sidebar /></MemoryRouter>);

    await waitFor(() => expect(mechopsLinks()).toHaveLength(MENU_PATHS.length));
    expect(screen.getByRole('link', { name: '资产台账' })).toBeInTheDocument();
  });
});
