import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsContracts from './Contracts';

// 契约页（FR-101 / T-09）。
//
// 断言只落在运维真正会遇到的四件事上：
//   1. 首次空数据且有写权限 → 卡片内有「新建契约」按钮（空态决策表第 1 行）
//   2. 筛选无结果 → 「清除筛选」而不是「新建契约」
//   3. 409 冲突 → 显示后端原文，且用户填的内容还在（不清空表单）
//   4. 保存时 test_cases_json 真的带上了编辑的 3 条用例

const CONTRACTS_URL = '/api/v1/mechops/data-contracts';
const TYPES_URL = '/api/v1/mechops/resource-types';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

type Row = Record<string, unknown>;

const contractRow = (over: Row = {}): Row => ({
  id: 11,
  contract_code: 'DC-CAM-ONVIF',
  resource_type: 'camera',
  vendor: 'hikvision',
  model: 'ds-2cd',
  protocol: 'onvif',
  point_table_template_json: '{"points":[{"key":"online"}]}',
  state_mapping_json: '{"1":"available"}',
  test_cases_json: JSON.stringify([
    { name: 'up', input: '1', expected: 'available' },
    { name: 'down', input: '0', expected: 'unavailable' },
    { name: 'recover', input: '1', expected: 'available' },
  ]),
  firmware_range: '>=5.5.0',
  version: 1,
  owner: '机电部 张工',
  status: 'active',
  updated_at: '2026-12-01T08:00:00Z',
  ...over,
});

const permissions = (objs: string[]) => ({
  doms: ['dom-a'],
  objs,
  menu: [{ key: 'contracts', path: '/mechops/contracts', obj_act: 'mechops:types:list', can_read: true, can_write: true }],
});

/**
 * click 把「点击 + 它触发的请求 + 请求回来的重渲染」一起放进同一个 act。
 *
 * Base UI 的 Select 在异步数据到达后才挂载，它同步内部状态的那次 setState 会
 * 落在 click 的 act 之外 —— 断言仍然通过，但测试输出会刷上百条 act 警告。
 * 把 click 包进异步 act 就能让请求的回调也在 act 内结算。
 */
async function click(el: HTMLElement) {
  await act(async () => {
    await userEvent.setup().click(el);
  });
}

async function renderPage() {
  // 页面底部有「去采集配置」的 Link，必须有 Router 上下文（同 Screen.test.tsx）。
  await act(async () => {
    render(
      <MemoryRouter>
        <MeChopsContracts />
      </MemoryRouter>,
    );
  });
  // 首屏的列表请求是异步的：不在这里把它和 Select 的内部状态同步一起结算，
  // 测试输出会被几百条 act() 警告刷屏（断言仍通过，但会淹没真问题）。
  await act(async () => {
    await new Promise((resolve) => { setTimeout(resolve, 0); });
  });
}
/** fillMinimalContract fills the fields the backend needs for a first save. */
async function fillMinimalContract(user: ReturnType<typeof userEvent.setup>) {
  // 整段打字放进同一个 act：user-event 逐字符直接派发事件，不经过 RTL 的
  // act 包装，漏包就按「每个按键一条」刷 act 警告（复核实测 27 个字符 = 27 条）。
  await act(async () => {
    await user.type(screen.getByLabelText('契约码'), 'DC-CAM-ONVIF');
    // 类型下拉已经默认选中第一项（camera），协议随之变成 onvif。
    await user.type(screen.getByLabelText('负责人'), '张工');
    await user.type(screen.getByLabelText('第 1 条用例名称'), 'up');
    await user.type(screen.getByLabelText('第 2 条用例名称'), 'down');
    await user.type(screen.getByLabelText('第 3 条用例名称'), 'recover');
  });
}

describe('mechops data contract page', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json({
        items: [{ id: 1, name: 'camera', display_name_zh: '摄像机', display_name_en: 'Camera', category: 'field_device' }],
        total: 1,
      })),
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(['mechops:types:list', 'mechops:contracts:write']))),
    );
  });

  it('首次无数据且有写权限：卡片内给出「新建契约」主按钮', async () => {
    server.use(http.get(CONTRACTS_URL, () => HttpResponse.json({ items: [], total: 0 })));

    await renderPage();

    expect(await screen.findByText('还没有任何数据契约')).toBeInTheDocument();
    // 设计规范第 1 行：页头已有入口不意味着卡片内省略入口 —— 这里必须两个都有。
    const entries = await screen.findAllByRole('button', { name: '新建契约' });
    expect(entries).toHaveLength(2);
    for (const button of entries) expect(button).toBeEnabled();
  });

  it('筛选无结果：给「清除筛选」，不给「新建契约」', async () => {
    server.use(http.get(CONTRACTS_URL, ({ request }) => {
      const keyword = new URL(request.url).searchParams.get('keyword');
      return HttpResponse.json(keyword
        ? { items: [], total: 0 }
        : { items: [contractRow()], total: 1 });
    }));

    await renderPage();
    await screen.findByText('DC-CAM-ONVIF');

    // 搜索框逐键重取（每键一次 GET），漏包 act 会按「每次响应 6 次 setState」刷警告。
    await act(async () => {
      await userEvent.setup().type(screen.getByLabelText('搜索契约'), 'nope');
    });

    expect(await screen.findByText('筛选无结果')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '清除筛选' })).toBeEnabled();
    expect(screen.queryByText('还没有任何数据契约')).not.toBeInTheDocument();
  });

  it('409 契约冲突：显示后端原文，且表单里已填的内容不丢', async () => {
    const conflict = 'conflict: mechops.contract_conflict: contract for (camera, , , v1) already exists as DC-CAM-ONVIF';
    let posted: unknown = null;
    server.use(
      http.get(CONTRACTS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(CONTRACTS_URL, async ({ request }) => {
        posted = await request.json();
        return HttpResponse.json({ error: conflict, code: 'mechops.contract_conflict' }, { status: 409 });
      }),
    );

    await renderPage();
    const user = userEvent.setup();
    await click((await screen.findAllByRole('button', { name: '新建契约' }))[0]);
    await fillMinimalContract(user);
    await click(screen.getByRole('button', { name: '保存' }));

    // 后端原文照抄，而不是「保存失败」这种没法行动的提示
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('already exists as DC-CAM-ONVIF');
    // 失败保留输入：契约码还在输入框里，用户改一个字段就能重提
    expect(screen.getByLabelText('契约码')).toHaveValue('DC-CAM-ONVIF');
    expect(screen.getByLabelText('负责人')).toHaveValue('张工');
    // 请求体里确实带上了 3 条用例
    const body = posted as { test_cases_json: string; owner: string; protocol: string };
    expect(body.owner).toBe('张工');
    expect(body.protocol).toBe('onvif');
    expect((JSON.parse(body.test_cases_json) as unknown[]).length).toBe(3);
  });

  it('版本填 0 有明确说明：不是错误值，而是自动升版', async () => {
    server.use(http.get(CONTRACTS_URL, () => HttpResponse.json({ items: [], total: 0 })));

    await renderPage();
    await click((await screen.findAllByRole('button', { name: '新建契约' }))[0]);

    expect(screen.getByLabelText('版本')).toHaveValue(0);
    expect(screen.getByText('填 0 = 自动升到该型号的下一个版本（不是错误值）')).toBeInTheDocument();
    // 新建时不再解释「版本不可改」，避免两段说明互相打架
    expect(screen.queryByText(/版本号不可改/)).not.toBeInTheDocument();
  });

  it('列表展示版本、协议与状态，操作列可进入编辑', async () => {
    server.use(http.get(CONTRACTS_URL, () => HttpResponse.json({ items: [contractRow()], total: 1 })));

    await renderPage();
    await screen.findByText('DC-CAM-ONVIF');

    expect(screen.getByText('v1')).toBeInTheDocument();
    expect(screen.getByText('ONVIF')).toBeInTheDocument();
    expect(screen.getByText('在用')).toBeInTheDocument();

    await click(screen.getByRole('button', { name: '编辑' }));
    // 编辑态：契约码与版本不可改（唯一键与审计留痕）
    await waitFor(() => expect(screen.getByLabelText('契约码')).toBeDisabled());
    expect(screen.getByLabelText('版本')).toBeDisabled();
    expect(screen.getByText(/版本号不可改/)).toBeInTheDocument();
  });
});
