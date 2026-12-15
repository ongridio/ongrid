import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import { MechopsPageGuard } from './PageGuard';

// ---------------------------------------------------------------------------
// T51-14：机电运维 PC 页的整页 403 空态
//
// 这一组断言守的是 S2 交付说明里登记的缺口 #3：「菜单裁剪只挡入口，不挡 URL」。
// 缺口的表现不是"看到 403"，而是**看到一个看起来坏了的页面**：标题、Tab、筛选器
// 全部渲染成功，下面挂六条接口的红色报错条。用户会以为平台故障，而不是"这个
// 账号没有这个权限"。
//
// 四条断言：
//
//  ① can_read=false → 整页 403，且**明确说"不是没有数据"**（两者必须能被分开）；
//  ② can_read=true  → 页面正常渲染（否则守卫就是个全站停机开关）；
//  ③ menu[] 里没有这条 path → 放行（fail-open：新页先上线路由、菜单还没收录时
//     不能白屏）；
//  ④ 混合角色（A 中心 S + B 中心 F）→ 403 里逐中心列出角色，而不是答"你没有
//     角色"（`role` 在混合时是空串，只用它会答错）。
// ---------------------------------------------------------------------------

const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

type MenuRow = { key: string; path: string; obj_act: string; can_read: boolean; can_write: boolean };

/** payload builds a /permissions/me body; `menu` defaults to the spare page only. */
function payload(opts: {
  menu?: MenuRow[];
  roles?: Record<string, string>;
  role?: string;
  mixed?: boolean;
} = {}) {
  return {
    doms: ['dom:G3', 'dom:G4'],
    objs: ['mechops:spare:list'],
    menu: opts.menu ?? [
      { key: 'overview', path: '/mechops/overview', obj_act: 'mechops:status:list', can_read: true, can_write: false },
      { key: 'spare', path: '/mechops/spare', obj_act: 'mechops:spare:list', can_read: false, can_write: false },
    ],
    role: opts.role ?? '',
    roles: opts.roles ?? {},
    mixed_roles: opts.mixed ?? false,
  };
}

/** renderAt mounts the guard as a pathless layout route around a stub page. */
function renderAt(path: string) {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route element={<MechopsPageGuard />}>
          <Route path="/mechops/overview" element={<div>总览页正文</div>} />
          <Route path="/mechops/spare" element={<div>备件页正文</div>} />
          <Route path="/mechops/functional-assets/:id" element={<div>功能体详情正文</div>} />
        </Route>
      </Routes>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  server.resetHandlers();
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
});

describe('MechopsPageGuard', () => {
  it('无权读这一页时给整页 403，并说清"不是没有数据"', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(payload())));
    renderAt('/mechops/spare');

    expect(await screen.findByText('没有这个页面的访问权限')).toBeInTheDocument();
    // 口径 ①：无权限 ≠ 无数据。正文逐字对齐说明书 §3.11，并与区域级 403
    // （_shared.tsx 的 emptyReasonMeta.forbidden.hint）**一字不差** ——
    // 两处各写一套，"是没数据还是我没权限"就会有两个答案。
    expect(screen.getByText('无权限访问该资源，请联系管理员')).toBeInTheDocument();
    expect(screen.getByText(/mechops:spare:list/)).toBeInTheDocument();
    // 页面正文一次都不许渲染 —— 那正是"渲染成功 + 报错条"的那一半。
    expect(screen.queryByText('备件页正文')).not.toBeInTheDocument();
  });

  it('返回入口落到第一个可读的页面，而不是死链或原地打转', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(payload())));
    renderAt('/mechops/spare');

    const back = await screen.findByRole('button', { name: '返回机电运维' });
    await userEvent.setup().click(back);
    // 被拒的正是 /mechops/spare，所以不能退回它（会原地打转）——
    // menu 里第一个可读的是 /mechops/overview。
    expect(await screen.findByText('总览页正文')).toBeInTheDocument();
  });

  it('可读时正常渲染页面', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(payload({
      menu: [{ key: 'spare', path: '/mechops/spare', obj_act: 'mechops:spare:list', can_read: true, can_write: false }],
    }))));
    renderAt('/mechops/spare');

    expect(await screen.findByText('备件页正文')).toBeInTheDocument();
    expect(screen.queryByText('没有这个页面的访问权限')).not.toBeInTheDocument();
  });

  it('菜单里没有这条路径时放行（fail-open）', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(payload())));
    renderAt('/mechops/functional-assets/42');

    // 详情页不在 menu[] 里：父列表页已经判过一次，子页面再用列表的键拦一次
    // 会把"能看列表、不能看详情"这种自相矛盾做实。
    expect(await screen.findByText('功能体详情正文')).toBeInTheDocument();
  });

  it('混合角色在 403 里逐中心列出，而不是答"你没有角色"', async () => {
    server.use(http.get(PERMISSIONS_URL, () => HttpResponse.json(payload({
      roles: { 'dom:G3': 'mechops_section', 'dom:G4': 'mechops_field' },
      // role 在混合角色时是空串（后端契约），所以单用它会把答案变成假话。
      role: '',
      mixed: true,
    }))));
    renderAt('/mechops/spare');

    await screen.findByText('没有这个页面的访问权限');
    const line = screen.getByText(/你的角色/);
    expect(line.textContent).toContain('dom:G3 → mechops_section');
    expect(line.textContent).toContain('dom:G4 → mechops_field');
    expect(line.textContent).toContain('mixed');
    expect(screen.queryByText('没有任何中心的机电运维角色')).not.toBeInTheDocument();
  });

  it('权限接口失败时放行（fail-open）', async () => {
    server.use(http.get(PERMISSIONS_URL, () => new HttpResponse('boom', { status: 500 })));
    renderAt('/mechops/spare');

    expect(await screen.findByText('备件页正文')).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByText('没有这个页面的访问权限')).not.toBeInTheDocument());
  });
});
