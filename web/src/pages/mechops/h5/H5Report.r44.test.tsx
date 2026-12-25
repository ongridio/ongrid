// r44 / P2-11 —— H5 报修的 409 → 在途单卡片 → 勾选确认 → force 重提（T06）。
//
// 设计 §7.4 的一条断言：409（`details.existing_orders`）→ 出现既有在途单区块与
// 勾选框 → 勾选后重提带 `force:true`。
//
// 另外钉住 W-6：卡片只摆**最新 5 条** + 总数（手机上 29 条会把整个表单挤到屏幕外）。
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import H5Report from './H5Report';

const PREVIEW_URL = '/api/v1/mechops/h5/reports/preview';
const REPORT_URL = '/api/v1/mechops/h5/reports';

const brief = (i: number) => ({
  id: 900 + i,
  order_no: `MO-R44-${i}`,
  title: '车道设备故障',
  status: i === 1 ? 'pending' : 'processing',
  created_at: `2026-12-16T0${i}:00:00+08:00`,
});

function renderReport() {
  return render(
    <MemoryRouter initialEntries={['/mechops/h5/devices/HF-RSU-001/report']}>
      <Routes>
        <Route path="/mechops/h5/devices/:code/report" element={<H5Report />} />
        <Route path="/mechops/h5/devices/:code" element={<div>device-page</div>} />
      </Routes>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  window.history.pushState({}, '', '/mechops/h5');
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
});

describe('r44 H5 report duplicate handling', () => {
  it('turns a 409 into the in-flight order list and re-submits with force after confirmation', async () => {
    const posted: Record<string, unknown>[] = [];
    server.use(
      http.get(PREVIEW_URL, () => HttpResponse.json({
        resource_code: 'HF-RSU-001', device_name: '合福 K12 上行 RSU', existing_orders: [],
      })),
      http.post(REPORT_URL, async ({ request }) => {
        const body = (await request.json()) as Record<string, unknown>;
        posted.push(body);
        if (!body.force) {
          // 第一次：同设备同类型已有 29 张在途单 —— 服务端给 related_count + 清单。
          return HttpResponse.json({
            code: 'mechops.order_duplicate',
            message: 'mechops.order_duplicate: 29 order(s) already in flight',
            details: {
              existing_order: brief(1),
              existing_orders: Array.from({ length: 10 }, (_, i) => brief(i + 1)),
              related_count: 29,
              accept_force: true,
            },
          }, { status: 409 });
        }
        return HttpResponse.json({
          order: { ...brief(1), id: 990, order_no: 'MO-R44-NEW', level_code: 'P3', primary_resource_id: 12 },
          existing_orders: [],
        }, { status: 201 });
      }),
    );

    renderReport();
    // 选一个故障类型（最少两次交互：选类型 → 提交）。
    const typeButton = await screen.findByRole('button', { name: /RSU/ });
    await userEvent.click(typeButton);

    await userEvent.click(screen.getByRole('button', { name: /提交报修|提交|Submit/ }));

    // 409 → 在途单区块出现，并说明"共 29 张"（related_count），但只列 5 条。
    const panel = await screen.findByTestId('h5-existing-orders');
    expect(panel).toHaveTextContent('29 条在途单');
    expect(panel).toHaveTextContent('MO-R44-1');
    expect(panel).not.toHaveTextContent('MO-R44-7');
    expect(panel).toHaveTextContent('另有 24 条未列出');

    // 勾选确认再提交 → 带 force + 理由。
    const confirm = screen.getByRole('checkbox', { name: /确认是新故障/ });
    await userEvent.click(confirm);
    await waitFor(() => expect(confirm).toBeChecked());
    await userEvent.click(screen.getByRole('button', { name: /提交报修|提交|Submit/ }));

    await waitFor(() => expect(posted.length).toBe(2));
    expect(posted[1].force).toBe(true);
    expect(String(posted[1].dedupe_bypass_reason ?? '').length).toBeGreaterThanOrEqual(4);
    expect(await screen.findByText('MO-R44-NEW')).toBeInTheDocument();
  });
});
