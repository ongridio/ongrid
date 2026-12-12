import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsContracts from './Contracts';

// 契约页补充测试（T-09 复核）。
//
// 为什么另起一个文件：Contracts.test.tsx 的 5 条用例覆盖了「首次空 / 筛选空 /
// 409 保留输入 / 版本 0 说明 / 编辑态不可改」，以下四件事它一条都没有断言：
//   1. 无写权限（决策表第 4 行「不渲染不可用的创建按钮」）—— 原测试只验证了
//      「有权限时有两个入口」，fail-open 的 hasObjAct(null) 让它在权限没加载时
//      也通过，等于没测权限分支。
//   2. test_cases_json 逐字内容 —— 原测试只断言 length === 3，三条用例互相
//      串位或丢字段（name/input/expected 映射错）仍然通过。
//   3. 「请求失败」行的重试按钮是否真的重新取数 —— 原测试从未点过它。
//   4. 可访问名称是否走 tr() —— 原测试只在中文下取名字，英文下未验证。

const CONTRACTS_URL = '/api/v1/mechops/data-contracts';
const TYPES_URL = '/api/v1/mechops/resource-types';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

const ROW = {
  id: 11,
  contract_code: 'DC-CAM-ONVIF',
  resource_type: 'camera',
  vendor: 'hikvision',
  model: 'ds-2cd',
  protocol: 'onvif',
  point_table_template_json: '{"points":[]}',
  state_mapping_json: '{}',
  test_cases_json: '[]',
  firmware_range: '',
  version: 1,
  owner: '张工',
  status: 'active',
  updated_at: '2026-12-01T08:00:00Z',
};

const permissions = (objs: string[]) => ({ doms: ['dom-a'], objs, menu: [] });

/** act 包裹的交互：不包会按「每个按键一条」刷 act 警告（见复核第 6 项）。 */
async function tick() {
  await act(async () => { await new Promise((resolve) => { setTimeout(resolve, 0); }); });
}

async function renderPage() {
  await act(async () => {
    render(
      <MemoryRouter>
        <MeChopsContracts />
      </MemoryRouter>,
    );
  });
  await tick();
  await tick();
}

describe('mechops data contract page — 权限、序列化与错误恢复', () => {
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
    );
  });

  it('只读账号：空态卡片不渲染新建入口，页头入口保持禁用并说明缺少哪个 obj:act', async () => {
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(['mechops:types:list', 'mechops:contracts:read']))),
      http.get(CONTRACTS_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );

    await renderPage();
    await screen.findByText('还没有任何数据契约');

    // 决策表第 4 行：无权限时不渲染创建按钮。页头那一个是「保持禁用 + 说明原因」，
    // 不是「消失」，所以这里断言的是「整页只剩 1 个『新建契约』且它不可用」。
    const entries = screen.getAllByRole('button', { name: '新建契约' });
    expect(entries).toHaveLength(1);
    await waitFor(() => expect(entries[0]).toBeDisabled());
    expect(entries[0]).toHaveAttribute('title', expect.stringContaining('mechops:contracts:write'));
    // 空态卡片里既没有创建入口，也不该冒出「清除筛选」或「重试」这种无关动作。
    expect(screen.queryByRole('button', { name: '清除筛选' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
  });

  it('保存时 test_cases_json 逐字带上 3 条用例的 name / input / expected', async () => {
    let posted: { test_cases_json?: string } | null = null;
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(['mechops:types:list', 'mechops:contracts:write']))),
      http.get(CONTRACTS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(CONTRACTS_URL, async ({ request }) => {
        posted = await request.json() as { test_cases_json?: string };
        return HttpResponse.json({ ...ROW, contract_code: 'DC-CAM-ONVIF' });
      }),
    );

    await renderPage();
    const user = userEvent.setup();
    await act(async () => {
      await user.click(screen.getAllByRole('button', { name: '新建契约' })[0]);
    });

    await act(async () => {
      await user.type(screen.getByLabelText('契约码'), 'DC-CAM-ONVIF');
      // 三条用例给不同的 input/expected：串位或映射反了都能被发现
      await user.type(screen.getByLabelText('第 1 条用例名称'), 'up');
      await user.type(screen.getByLabelText('第 1 条用例输入'), '1');
      await user.type(screen.getByLabelText('第 1 条用例期望'), 'available');
      await user.type(screen.getByLabelText('第 2 条用例名称'), 'down');
      await user.type(screen.getByLabelText('第 2 条用例输入'), '0');
      await user.type(screen.getByLabelText('第 2 条用例期望'), 'unavailable');
      await user.type(screen.getByLabelText('第 3 条用例名称'), 'recover');
    });
    await act(async () => {
      await user.click(screen.getByRole('button', { name: '保存' }));
    });

    await waitFor(() => expect(posted).not.toBeNull());
    const body = posted as unknown as { test_cases_json: string };
    expect(JSON.parse(body.test_cases_json)).toEqual([
      { name: 'up', input: '1', expected: 'available' },
      { name: 'down', input: '0', expected: 'unavailable' },
      { name: 'recover', input: '', expected: '' },
    ]);
  });

  it('列表请求失败：进入失败态，重试按钮真的重新取数并画出表格', async () => {
    let calls = 0;
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(['mechops:types:list', 'mechops:contracts:write']))),
      http.get(CONTRACTS_URL, () => {
        calls += 1;
        return calls === 1
          ? HttpResponse.json({ error: 'upstream unavailable', code: 'mechops.internal' }, { status: 503 })
          : HttpResponse.json({ items: [ROW], total: 1 });
      }),
    );

    await renderPage();
    // 决策表「加载中 / 请求失败」行：失败必须给重试，且不能显示成「没有数据」
    expect(await screen.findByText('加载失败')).toBeInTheDocument();
    expect(screen.queryByText('还没有任何数据契约')).not.toBeInTheDocument();

    await act(async () => {
      await screen.getByRole('button', { name: '重试' }).click();
    });

    expect(await screen.findByText('DC-CAM-ONVIF')).toBeInTheDocument();
    expect(calls).toBe(2);
  });

  it('en-US 下表单与用例行的可访问名称走 tr()，不是写死中文', async () => {
    localStorage.setItem('ongrid-locale', 'en-US');
    server.use(
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissions(['mechops:types:list', 'mechops:contracts:write']))),
      http.get(CONTRACTS_URL, () => HttpResponse.json({ items: [ROW], total: 1 })),
    );

    await renderPage();
    const user = userEvent.setup();
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: 'Edit' }));
    });

    // 三处 aria-label：带 label 的输入、下拉、以及模板字符串拼出来的动态名称
    expect(screen.getByLabelText('Contract code')).toHaveValue('DC-CAM-ONVIF');
    expect(screen.getByRole('combobox', { name: 'Protocol' })).toBeInTheDocument();
    expect(screen.getByLabelText('Case 1 name')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Remove case 1' })).toBeInTheDocument();
    // 中文名不应在同一份 DOM 里残留
    expect(screen.queryByLabelText('第 1 条用例名称')).not.toBeInTheDocument();
  });
});
