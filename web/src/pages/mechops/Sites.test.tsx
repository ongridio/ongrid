import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import MeChopsSites from './Sites';

// 站点管理页：树 + 详情双栏。断言落在渲染出的文案和按钮上（树节点名、详情
// 字段、409 的可读提示），不用 className —— 类名断言在换主题后会失效，
// 也证明不了运维实际看到什么。

const TREE_URL = '/api/v1/mechops/sites/tree';
const SITE_DELETE_URL = '/api/v1/mechops/sites/:id';

const tree = [
  {
    id: 1,
    site_code: 'G3',
    name_zh: 'G3 高速路段',
    name_en: 'G3 expressway',
    site_type: 'section',
    section_code: 'G3',
    dom: 'dom:G3',
    stake_number: '',
    enabled: true,
    resource_count: 3,
    children: [
      {
        id: 2,
        site_code: 'G3-K12',
        name_zh: 'K12 收费站',
        name_en: 'K12 toll station',
        site_type: 'toll_station',
        parent_id: 1,
        section_code: 'G3',
        dom: 'dom:G3',
        stake_number: 'K12+300',
        enabled: true,
        resource_count: 2,
        children: [
          {
            id: 3,
            site_code: 'G3-K12-R1',
            name_zh: 'K12 机房',
            name_en: 'K12 machine room',
            site_type: 'machine_room',
            parent_id: 2,
            section_code: 'G3',
            dom: 'dom:G3',
            stake_number: 'K12+300',
            enabled: true,
            resource_count: 2,
          },
        ],
      },
    ],
  },
];

// renderSites mounts the page and lets the mount-time fetch settle inside act,
// so the "not wrapped in act(...)" noise does not bury real warnings.
async function renderSites() {
  await act(async () => { render(<MeChopsSites />); });
}

describe('mechops site management', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('renders the whole tree and the detail of a picked node', async () => {
    server.use(http.get(TREE_URL, () => HttpResponse.json({ items: tree })));

    const user = userEvent.setup();
    await renderSites();

    // 默认全展开：三级点位一次可见。
    expect(await screen.findByText('G3 高速路段')).toBeInTheDocument();
    expect(screen.getByText('K12 收费站')).toBeInTheDocument();
    expect(screen.getByText('K12 机房')).toBeInTheDocument();
    // 行内副标题带点位类型与编码，include_counts 打开时还带子树资源数。
    expect(screen.getByText('路段 · G3 · 资源 3')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '新建点位' })).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByRole('button', { name: /K12 收费站/ })); });

    // 详情面板按字段名 + 值渲染。
    expect(await screen.findByText('权限域')).toBeInTheDocument();
    expect(screen.getByText('dom:G3')).toBeInTheDocument();
    expect(screen.getByText('子树资源数')).toBeInTheDocument();
    expect(screen.getByText('G3-K12')).toBeInTheDocument();
    expect(screen.getByText('K12+300')).toBeInTheDocument();
    // 选中节点后可编辑、可删除，且能继续新建子点位。
    expect(screen.getByRole('button', { name: '编辑' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '删除' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '新建子点位' })).toBeInTheDocument();
  });

  it('explains a 409 delete instead of showing a failure state', async () => {
    server.use(
      http.get(TREE_URL, () => HttpResponse.json({ items: tree })),
      http.delete(SITE_DELETE_URL, () => HttpResponse.json(
        { error: 'site has 1 children and 2 resources', code: 'mechops.conflict' },
        { status: 409 },
      )),
    );
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true);

    const user = userEvent.setup();
    await renderSites();

    await act(async () => { await user.click(await screen.findByRole('button', { name: /K12 收费站/ })); });
    await act(async () => { await user.click(screen.getByRole('button', { name: '删除' })); });

    expect(await screen.findByText('该点位下还有子点位或资源，无法删除')).toBeInTheDocument();
    // 业务冲突不是接口故障：树与详情必须留在屏幕上。
    expect(screen.queryByText('加载失败')).not.toBeInTheDocument();
    expect(within(screen.getByRole('tree')).getByText('K12 机房')).toBeInTheDocument();
    confirmSpy.mockRestore();
  });

  it('error: a failed tree fetch reports failure and offers a retry', async () => {
    server.use(http.get(TREE_URL, () => new HttpResponse('boom', { status: 500 })));

    await renderSites();

    expect(await screen.findByText('加载失败')).toBeInTheDocument();
    expect(screen.queryByText('暂无站点')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument();
  });
});
