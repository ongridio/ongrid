/**
 * QA 独立验证（严过关）：机电运维侧栏严格等于 PRD-001 附录 C 的 14 个页面。
 *
 * 这个文件**不复用** Sidebar.test.tsx 的常量：附录 C 的路径与中文名在这里
 * 另抄一遍。抄第二遍是刻意的摩擦 —— 实现（Sidebar.tsx）改错时，两份独立清单
 * 才会打架；只抄一份，改错了测试就跟着一起错。
 *
 * 断三件事：
 *   ① 条数恰好 14；
 *   ② href 顺序逐条等于附录 C 的顺序；
 *   ③ 链接文案逐条等于附录 C 的中文名（且 7 个超纲模块名一个都不许出现）。
 */
import { render, screen, waitFor } from '@testing-library/react';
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

const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

/** 附录 C #1..#14 的路由，按附录编号排序。 */
const APPENDIX_C_PATHS = [
  '/mechops/overview',
  '/mechops/screen',
  '/mechops/resources',
  '/mechops/functional-assets',
  '/mechops/sites',
  '/mechops/collect',
  '/mechops/alerts',
  '/mechops/orders',
  '/mechops/inspection',
  '/mechops/spare',
  '/mechops/knowledge',
  '/mechops/performance',
  '/mechops/reports',
  '/mechops/settings',
];

/** 附录 C #1..#14 的中文名，与 APPENDIX_C_PATHS 一一对应。 */
const APPENDIX_C_LABELS = [
  '总览', '一屏统管', '设备台账', '功能体', '点位', '采集', '告警与症状',
  '工单', '巡检', '备件与库存', '知识', '绩效', '报表', '设置',
];

/** 附录 C 之外、本轮删掉的 7 个模块（名字与路由都不许再出现）。 */
const OUTLAWED_LABELS = ['类型与指标', '数据契约', '告警规则', '故障定位', '台账抽检', '日志留痕', '视图模板'];
const OUTLAWED_PATHS = ['/mechops/types', '/mechops/contracts', '/mechops/rules', '/mechops/diagnosis', '/mechops/ledger-checks', '/mechops/audit', '/mechops/views'];

function allReadablePayload() {
  return {
    doms: ['dom:G3'],
    objs: APPENDIX_C_PATHS.map((p) => `${p}:list`),
    menu: APPENDIX_C_PATHS.map((path) => ({
      key: path.replace('/mechops/', ''),
      path,
      obj_act: `${path}:list`,
      can_read: true,
      can_write: false,
    })),
  };
}

function mechopsLinks(): HTMLAnchorElement[] {
  return Array.from(document.querySelectorAll('a[href^="/mechops/"]')) as HTMLAnchorElement[];
}

describe('Sidebar 机电运维菜单 == PRD-001 附录 C', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    clearMechopsPermissions();
    useAuth.setState({ token: 'qa-token', refreshToken: null, email: 'qa@example.com', role: 'user' });
    useUi.setState({ sidebarCollapsed: false, sessionsCollapsed: false, sessionsPreviewOpen: false, sessionsTriggerHovered: false });
    server.use(
      http.get('/api/v1/chat/sessions', () => HttpResponse.json({ items: [], total: 0 })),
      http.get('/api/v1/system-settings', () => HttpResponse.json({ items: [], total: 0 })),
    );
  });

  it('14 条：条数、href 顺序、中文名逐条等于附录 C', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(allReadablePayload())));

    render(<MemoryRouter><Sidebar /></MemoryRouter>);

    await waitFor(() => expect(mechopsLinks()).toHaveLength(14));
    expect(mechopsLinks().map((a) => a.getAttribute('href'))).toEqual(APPENDIX_C_PATHS);
    expect(mechopsLinks().map((a) => (a.textContent ?? '').trim())).toEqual(APPENDIX_C_LABELS);
  });

  it('每个附录 C 中文名都能按链接名找到，且指向对应的路由', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(allReadablePayload())));

    render(<MemoryRouter><Sidebar /></MemoryRouter>);

    await waitFor(() => expect(mechopsLinks()).toHaveLength(14));
    APPENDIX_C_LABELS.forEach((label, i) => {
      const link = screen.getByRole('link', { name: label });
      expect(link).toHaveAttribute('href', APPENDIX_C_PATHS[i]);
    });
  });

  it('7 个超纲模块名与路由一个都不出现', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(allReadablePayload())));

    render(<MemoryRouter><Sidebar /></MemoryRouter>);

    await waitFor(() => expect(mechopsLinks()).toHaveLength(14));
    for (const name of OUTLAWED_LABELS) {
      expect(screen.queryByRole('link', { name })).not.toBeInTheDocument();
    }
    const hrefs = mechopsLinks().map((a) => a.getAttribute('href'));
    for (const bad of OUTLAWED_PATHS) {
      expect(hrefs).not.toContain(bad);
    }
  });

  it('后端菜单里多出一条超纲菜单项也不会渲染出入口', async () => {
    // 后端 payload 里塞进 types：侧栏的 mechopsItems 里根本没有这一项，
    // 所以 menuCanRead 再怎么 fail-open 也渲染不出来 —— 这是"删干净了"的第二重证据。
    const payload = allReadablePayload();
    payload.menu.push({ key: 'types', path: '/mechops/types', obj_act: 'mechops:types:list', can_read: true, can_write: false });
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(payload)));

    render(<MemoryRouter><Sidebar /></MemoryRouter>);

    await waitFor(() => expect(mechopsLinks()).toHaveLength(14));
    expect(mechopsLinks().map((a) => a.getAttribute('href'))).toEqual(APPENDIX_C_PATHS);
    expect(screen.queryByRole('link', { name: '类型与指标' })).not.toBeInTheDocument();
  });
});
