// r44 / UI-08（修复轮 D-3）—— 跳过导航链接。
//
// 判据（主理人裁定）：**1 次 Tab 出现跳过链接，Enter / 点击后焦点进入主内容**。
// 为什么是这条而不是原来的"Tab ≤5 到搜索框"：那条判据在侧栏有十几个导航项的
// 页面上不可能满足（`tabIndex={-1}` 只砍掉每个菜单项的第 2 个停点），而用户真正
// 需要的是"跳过导航"这个能力本身（PRD D-6 选项 B）。
import { act, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { Layout } from './Layout';

vi.mock('./Sidebar', () => ({
  // 侧栏整块换成 12 个导航链接的替身：本用例只关心"能不能跳过它"。
  Sidebar: () => (
    <nav aria-label="侧栏导航">
      {Array.from({ length: 12 }, (_, i) => (
        <a key={i} href={`/nav-${i + 1}`}>导航项 {i + 1}</a>
      ))}
    </nav>
  ),
}));
vi.mock('./CommandPalette', () => ({ CommandPalette: () => null }));

function renderLayout() {
  return render(
    <MemoryRouter initialEntries={['/page']}>
      <Routes>
        <Route element={<Layout />}>
          <Route path="/page" element={<main><h1>页面标题</h1><input aria-label="搜索设备" /></main>} />
        </Route>
      </Routes>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
});

describe('r44 layout skip link', () => {
  it('offers a skip link on the first Tab and moves focus into the main region', async () => {
    const user = userEvent.setup();
    renderLayout();

    // ① 第 1 次 Tab 就落到跳过链接（它常态 sr-only，但有焦点会显形）。
    await act(async () => { await user.tab(); });
    const skip = screen.getByRole('link', { name: '跳到主内容' });
    expect(document.activeElement).toBe(skip);
    expect(skip).toHaveAttribute('href', '#og-main-content');

    // ② 焦点进入主内容容器（tabIndex=-1 让它可编程聚焦），之后 Tab 不再逐个
    //    穿过那 12 个导航链接，而是直接进主内容里的第一个可聚焦控件。
    await act(async () => { await user.keyboard('{Enter}'); });
    const main = document.querySelector('#og-main-content') as HTMLElement;
    expect(main).not.toBeNull();
    expect(document.activeElement).toBe(main);
    expect(main).toHaveAttribute('tabindex', '-1');

    await act(async () => { await user.tab(); });
    expect(document.activeElement).toBe(screen.getByRole('textbox', { name: '搜索设备' }));
  });
});
