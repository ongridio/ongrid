// B5-D1 回归：H5 的子路由是 lazy()，H5Gate 必须在 <Outlet /> 外面套 Suspense 边界。
//
// 没有边界时的表现是**整页白屏**（React #426：挂起的子树没有 fallback，React 把
// 整棵树卸载），而"整页刷新就又好了"会让人以为没事 —— 因为刷新是新的根挂载、不走
// 客户端跳转。所以这条用例断的是客户端跳转这条路径本身：
// 在 H5Gate 已经 ready 之后渲染一个**真的会挂起**的 lazy 子路由，它必须先出
// fallback、再落到页面。没有那层 Suspense 时，这里会直接抛错/空白。

import { act, type ReactElement } from 'react';
import { lazy } from 'react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen } from '@testing-library/react';
import { server } from '@/test/msw-server';
import H5Gate from './H5Gate';

const ME_URL = '/api/v1/mechops/h5/me';

// 一个由测试控制何时 resolve 的 lazy 子路由：这样 fallback 一定看得见。
let releaseChild: (() => void) | undefined;
const LazyChild = lazy(
  () =>
    new Promise<{ default: () => ReactElement }>((resolve) => {
      releaseChild = () => resolve({ default: () => <div>H5-LAZY-CHILD</div> });
    }),
);

beforeEach(() => {
  // H5Gate 直接读 window.location；这里造"已有会话、URL 上不带 code"的现场
  // （刷新 / 深链进入的情况），走 GET /h5/me 恢复登录态那条路。
  window.history.pushState({}, '', '/mechops/h5');
  releaseChild = undefined;
  localStorage.clear();
  server.use(http.get(ME_URL, () => HttpResponse.json({ worker_no: 'W-1001', user_name: '张三' })));
});

describe('H5Gate 的 Suspense 边界（B5-D1）', () => {
  it('shows the H5 loading fallback while a lazy child route resolves, then renders the child', async () => {
    render(
      <MemoryRouter initialEntries={['/mechops/h5/devices/HF-RSU-001']}>
        <Routes>
          <Route path="/mechops/h5" element={<H5Gate />}>
            <Route path="devices/:code" element={<LazyChild />} />
          </Route>
        </Routes>
      </MemoryRouter>,
    );

    // ① H5Gate 换会话/恢复会话成功 → 进入 ready，子路由挂起 → 必须看到兜底。
    expect(await screen.findByTestId('h5-route-loading')).toBeInTheDocument();
    // 兜底必须还在 H5 外壳里（深色、带页头工号），否则跳转瞬间会闪一整屏空白。
    expect(screen.getByTestId('h5-worker-no')).toHaveTextContent('W-1001');
    expect(screen.queryByText('H5-LAZY-CHILD')).not.toBeInTheDocument();

    // ② 子路由到位后正常渲染。没有 Suspense 边界时，第 ① 步就已经整页崩了。
    await act(async () => {
      releaseChild?.();
    });
    expect(await screen.findByText('H5-LAZY-CHILD')).toBeInTheDocument();
    expect(screen.queryByTestId('h5-route-loading')).not.toBeInTheDocument();
  });
});
