import { delay, http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { server } from '@/test/msw-server';
import MeChopsScreen from './Screen';

// The screen is the only mechops page where a failed fetch used to render a
// full wall of zeros ("Managed 0 / Online 0"), which on a monitoring wall reads
// as "nothing is deployed" — false data, worse than a blank page. These tests
// pin the three render paths (failure, first paint, success) by their rendered
// copy and button count, never by className.

const SCREEN_URL = '/api/v1/mechops/views/screen';
const SCREEN_FA_URL = '/api/v1/mechops/views/screen/fas';

const emptyFaPayload = {
  items: [], sites: [], total: 0, returned: 0,
  computed_at: '2026-12-06T10:00:00Z',
};

const payload = {
  computed_at: '2026-12-06T10:00:00Z',
  degraded: false,
  // data_trust_pct 是 FR-105 / §5.4 新增的 KPI 键（后端 map[string]float64 扩键）。
  kpi: { total: 73, online: 70, offline: 3, availability_pct: 95.9, unknown: 4, data_trust_pct: 96.25 },
  segments: [{ resource_type: 'camera', total: 10, online: 9, degraded: 0, offline: 1 }],
  // 后端按 section + route_seq 排好序；前端只按这个顺序画，不重排。
  topology: [
    {
      site_id: 11, site_code: 'SITE-G3-TOLL-01', name_zh: 'G3 收费站', name_en: 'G3 Toll',
      site_type: 'toll_station', section_code: 'G3', route_seq: 10,
      total: 4, online: 3, degraded: 0, offline: 1, unknown: 0, maintenance: 0, status: 'offline',
    },
    {
      site_id: 12, site_code: 'STAKE-G3-K10', name_zh: 'K10 桩号', name_en: 'K10',
      site_type: 'stake', section_code: 'G3', route_seq: 20,
      total: 2, online: 2, degraded: 0, offline: 0, unknown: 0, maintenance: 0, status: 'online',
    },
  ],
  topology_total: 2,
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
    // FA 层是独立请求：不给默认 handler 会变成 unhandled request，
    // 而且这一路失败会让页面多出一条"功能体示意加载失败"，干扰本文件的断言。
    server.use(http.get(SCREEN_FA_URL, () => HttpResponse.json(emptyFaPayload)));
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

  it('draws the 路网态势 line from the topology nodes in the order the backend returned', async () => {
    // The old schematic claimed a route_seq ordering while drawing the
    // by_type histogram. The payload now carries real sites; the node order is
    // the backend's route_seq order and the caption must say so.
    server.use(http.get(SCREEN_URL, () => HttpResponse.json(payload)));

    renderScreen();

    expect(await screen.findByText('纳管')).toBeInTheDocument();
    expect(screen.getByText(/节点按 mechops_sites\.route_seq 排序/)).toBeInTheDocument();

    const svg = screen.getByRole('img', { name: '路网态势示意（降级态）' });
    // One circle per site (2), not per resource type (1).
    expect(svg.querySelectorAll('circle')).toHaveLength(2);
    // The labels follow the backend order: 收费站 (route_seq 10) then 桩号 (20).
    const labels = Array.from(svg.querySelectorAll('text')).map((el) => el.textContent);
    expect(labels).toEqual(['G3 收费站', 'K10 桩号']);
    // The offline node is red, the healthy one green — the fill literally
    // mirrors ScreenSite.status.
    const fills = Array.from(svg.querySelectorAll('circle')).map((el) => el.getAttribute('class'));
    expect(fills[0]).toContain('fill-red-400');
    expect(fills[1]).toContain('fill-emerald-400');
  });

  it('says "showing N of M" instead of silently dropping nodes past the cap', async () => {
    server.use(http.get(SCREEN_URL, () => HttpResponse.json({ ...payload, topology_total: 128 })));

    renderScreen();

    expect(await screen.findByText(/共 128 个点位，当前绘制前 2 个/)).toBeInTheDocument();
  });

  it('renders an explicit empty state when the section has no site to draw', async () => {
    server.use(http.get(SCREEN_URL, () => HttpResponse.json({ ...payload, topology: [], topology_total: 0 })));

    renderScreen();

    expect(await screen.findByText(/暂无点位上图/)).toBeInTheDocument();
    expect(screen.queryByRole('img', { name: '路网态势示意（降级态）' })).not.toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// FR-105 / §5.4 / §3.10 P1：数据可信度
//
// 「可用率 99% 但可信度 60%」意思是「算法只算清了六成时间」。两个数必须同屏，
// 而且低于 95% 时要有一条黄条把那句话说出来 —— 否则那个 99% 会被当成真实水位。
// 缺键（旧 payload）显示「—」且不弹黄条：0% 是"完全没有可信数据"，缺字段是
// "不知道"，把后者画成前者就是谎报。
// ---------------------------------------------------------------------------

describe('mechops screen data trust KPI', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    server.use(http.get(SCREEN_FA_URL, () => HttpResponse.json(emptyFaPayload)));
  });

  it('shows 数据可信度 with two decimals and no banner when it is at or above 95', async () => {
    server.use(http.get(SCREEN_URL, () => HttpResponse.json(payload)));

    renderScreen();

    expect(await screen.findByText('数据可信度')).toBeInTheDocument();
    // 2 位小数：96.25 而不是 96.3，也不是 96%。
    expect(screen.getByText('96.25%')).toBeInTheDocument();
    expect(screen.queryByText(/低于 95%/)).not.toBeInTheDocument();
    expect(screen.queryByText(/可用率仅供参考/)).not.toBeInTheDocument();
  });

  it('warns with a status banner when the data trust is below 95', async () => {
    server.use(http.get(SCREEN_URL, () => HttpResponse.json({
      ...payload,
      kpi: { ...payload.kpi, data_trust_pct: 82.31 },
    })));

    renderScreen();

    expect(await screen.findByText('数据可信度')).toBeInTheDocument();
    expect(screen.getByText('82.31%')).toBeInTheDocument();
    // role="status"：这是持续存在的状态说明，不是突发事件，读屏不该被 alert 打断。
    const banner = screen.getByRole('status');
    expect(banner).toHaveTextContent('数据可信度 82.31% 低于 95%，可用率仅供参考');
  });

  it('renders a dash instead of 0% when the backend does not report data trust', async () => {
    const { data_trust_pct: _dropped, ...kpiWithoutTrust } = payload.kpi as Record<string, number>;
    server.use(http.get(SCREEN_URL, () => HttpResponse.json({ ...payload, kpi: kpiWithoutTrust })));

    renderScreen();

    expect(await screen.findByText('数据可信度')).toBeInTheDocument();
    // 「—」不是 0%：缺字段是"不知道"，0% 是"完全没有可信数据"。
    expect(screen.queryByText('0.00%')).not.toBeInTheDocument();
    expect(screen.getByText('—')).toBeInTheDocument();
    expect(screen.queryByText(/低于 95%/)).not.toBeInTheDocument();
  });
});
