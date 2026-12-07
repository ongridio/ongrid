import { delay, http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { server } from '@/test/msw-server';
import MeChopsScreen from './Screen';

// The screen is the only mechops page where a failed fetch used to render a
// full wall of zeros ("Managed 0 / Online 0"), which on a monitoring wall reads
// as "nothing is deployed" — false data, worse than a blank page. These tests
// pin the three render paths (failure, first paint, success) by their rendered
// copy and button count, never by className.

const SCREEN_URL = '/api/v1/mechops/views/screen';

const payload = {
  computed_at: '2026-12-06T10:00:00Z',
  degraded: false,
  kpi: { total: 73, online: 70, offline: 3, availability_pct: 95.9 },
  segments: [{ resource_type: 'camera', total: 10, online: 9, degraded: 0, offline: 1 }],
  alerts: [{ id: 1, title: 'G3 摄像机离线', last_fired_at: '2026-12-06T09:59:00Z', event_count: 2 }],
  orders: [{ id: 7, order_no: 'WO-G3-0001', status: 'pending', level_code: 'P2' }],
};

function renderScreen() {
  return render(
    <MemoryRouter>
      <MeChopsScreen />
    </MemoryRouter>,
  );
}

describe('mechops screen error semantics', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('renders an error card with one retry button and no zero-value panels on 500', async () => {
    server.use(http.get(SCREEN_URL, () => new HttpResponse('boom', { status: 500 })));

    renderScreen();

    await waitFor(() => expect(screen.getByRole('alert')).toBeInTheDocument());
    expect(screen.getByText('大屏数据加载失败')).toBeInTheDocument();
    // The header must not claim the template loaded while there is no data.
    expect(screen.getByText('数据未就绪')).toBeInTheDocument();
    expect(screen.queryByText('视图模板已加载')).not.toBeInTheDocument();
    // The KPI wall must be gone: "纳管 / Managed" would mean "0 assets".
    expect(screen.queryByText('纳管')).not.toBeInTheDocument();
    expect(screen.queryByText('在线')).not.toBeInTheDocument();
    expect(screen.queryByText('路网态势')).not.toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: '重试' })).toHaveLength(1);
  });

  it('renders the forbidden copy (not the generic failure) on 403', async () => {
    server.use(http.get(SCREEN_URL, () => HttpResponse.json(
      { error: 'forbidden', code: 'mechops.forbidden' }, { status: 403 },
    )));

    renderScreen();

    await waitFor(() => expect(screen.getByText('无权查看大屏数据')).toBeInTheDocument());
    expect(screen.queryByText('大屏数据加载失败')).not.toBeInTheDocument();
    expect(screen.queryByText('纳管')).not.toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: '重试' })).toHaveLength(1);
  });

  it('shows the loading state instead of zeros before the first response', async () => {
    // The loading window must outlive a slow first React commit: with a short
    // delay a loaded CI box can deliver the payload before the assertion runs
    // and the test turns flaky. 250ms keeps the window comfortably open while
    // still finishing well inside the default 5s timeout.
    server.use(http.get(SCREEN_URL, async () => {
      await delay(250);
      return HttpResponse.json(payload);
    }));

    renderScreen();

    expect(await screen.findByText('正在加载大屏数据…')).toBeInTheDocument();
    expect(screen.queryByText('纳管')).not.toBeInTheDocument();
    // And the loading line is replaced once the payload lands.
    expect(await screen.findByText('纳管', {}, { timeout: 3000 })).toBeInTheDocument();
    expect(screen.queryByText('正在加载大屏数据…')).not.toBeInTheDocument();
  });

  it('renders the real KPI values once the payload arrives', async () => {
    server.use(http.get(SCREEN_URL, () => HttpResponse.json(payload)));

    renderScreen();

    expect(await screen.findByText('纳管')).toBeInTheDocument();
    expect(screen.getByText('73')).toBeInTheDocument();
    expect(screen.getByText('95.9%')).toBeInTheDocument();
    expect(screen.getByText('G3 摄像机离线')).toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('describes the schematic as a resource-type distribution, not a route_seq ordering', async () => {
    // 曾经的文案说「连线顺序取 mechops_sites.route_seq」，但 screen payload 里
    // 没有任何站点数据：segments 就是 by_type（资源类型维度）。对外演示时那句
    // 话会被当场问穿，所以文案如实描述现状，节点也不再固定画 9 个空位。
    server.use(http.get(SCREEN_URL, () => HttpResponse.json(payload)));

    renderScreen();

    expect(await screen.findByText('纳管')).toBeInTheDocument();
    expect(screen.queryByText(/route_seq/)).not.toBeInTheDocument();
    expect(screen.getByText(/节点按资源类型分布绘制/)).toBeInTheDocument();

    const svg = screen.getByRole('img', { name: '资源类型分布示意（降级态）' });
    // payload 只有 camera 一类 → 一个节点，不再有 8 个 '—' 占位。
    expect(svg.querySelectorAll('circle')).toHaveLength(1);
    expect(svg.querySelectorAll('text')).toHaveLength(1);
    expect(within(svg).getByText('摄像机')).toBeInTheDocument();
  });
});
