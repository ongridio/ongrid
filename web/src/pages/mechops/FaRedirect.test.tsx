import { describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router-dom';
import { MECHOPS_FA_REDIRECTS } from '@/App';

// 附录 C #4：`/mechops/fa` → `/mechops/functional-assets` 重定向。
//
// 两条路由从 App.tsx 的 MECHOPS_FA_REDIRECTS **导入**而不是在这里再抄一遍：抄一遍
// 就只能测出"我抄的两行能跑"，改错 App.tsx 里的目标地址也测不出来 —— 那是最容易
// 犯的一类"测试通过但功能坏了"。
//
// 断言落在"地址栏变成什么"和"落到哪个页面"上，不看 className。

/** LocationProbe 把当前 pathname 写进 DOM，供断言用。 */
function LocationProbe() {
  const loc = useLocation();
  return <div data-testid="location">{loc.pathname}</div>;
}

function renderAt(entry: string) {
  return render(
    <MemoryRouter initialEntries={[entry]}>
      <LocationProbe />
      <Routes>
        {MECHOPS_FA_REDIRECTS.map((r) => (
          <Route key={r.path} path={r.path} element={r.element} />
        ))}
        <Route path="/mechops/functional-assets" element={<div>FA-LIST-PAGE</div>} />
        <Route path="/mechops/functional-assets/:id" element={<div>FA-DETAIL-PAGE</div>} />
      </Routes>
    </MemoryRouter>,
  );
}

describe('mechops /mechops/fa redirects', () => {
  it('sends /mechops/fa to the functional-asset list', async () => {
    renderAt('/mechops/fa');

    expect(await screen.findByText('FA-LIST-PAGE')).toBeInTheDocument();
    await waitFor(() => expect(screen.getByTestId('location')).toHaveTextContent('/mechops/functional-assets'));
  });

  it('keeps the id when redirecting /mechops/fa/:id', async () => {
    // Navigate 的 to 不会插值：字面量 `:id` 会被当成路径段发出去，详情页就 404。
    renderAt('/mechops/fa/42');

    expect(await screen.findByText('FA-DETAIL-PAGE')).toBeInTheDocument();
    await waitFor(() => expect(screen.getByTestId('location')).toHaveTextContent('/mechops/functional-assets/42'));
  });
});
