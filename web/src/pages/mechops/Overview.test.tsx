import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import MeChopsOverview from './Overview';

// FR-304 shipped a working /availability endpoint that no page ever called, and
// the section filter was a hardcoded G3/G35 pair. These tests pin the report
// rows, the site-driven filter options, and the export URL contract.

const BASE = '/api/v1/mechops';

const overview = {
  kpi: { total: 12, online: 10, degraded: 1, offline: 1, availability_pct: 91.7 },
  by_type: [{ resource_type: 'camera', total: 12, online: 10, degraded: 1, offline: 1, unknown: 0 }],
  by_status: [],
  computed_at: '2026-12-07T09:00:00Z',
};

const availability = {
  items: [
    { key: 'camera', availability_pct: 99.42, mtbf_hours: 12.5, mttr_minutes: 43.2, ack_p95_seconds: 87.6 },
    { key: 'network_device', availability_pct: 94.1, mtbf_hours: 3, mttr_minutes: 120, ack_p95_seconds: 12 },
  ],
  total: 2,
};

const sites = {
  items: [
    {
      id: 1, site_code: 'SEC-G3', name_zh: 'G3 路段 A 处', name_en: 'G3 Section A',
      site_type: 'section', section_code: 'G3', dom: 'dom:1001', enabled: true,
    },
  ],
  total: 1,
};

function handlers() {
  return [
    http.get(`${BASE}/status/overview`, () => HttpResponse.json(overview)),
    http.get(`${BASE}/alerts`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${BASE}/orders`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${BASE}/availability`, () => HttpResponse.json(availability)),
    http.get(`${BASE}/sites`, () => HttpResponse.json(sites)),
  ];
}

describe('mechops overview availability report', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    server.use(...handlers());
  });

  it('renders the FR-304 rows with availability, MTBF, MTTR and ack P95', async () => {
    render(<MeChopsOverview />);

    const heading = await screen.findByText('可用率与 SLA');
    const section = heading.closest('section')!;
    // 类型键翻成中文名，而不是把 camera 原样丢给值班员；by_type 表里也有
    // 「摄像机」，所以断言必须限定在可用率这一节内。
    expect(within(section).getByText('摄像机')).toBeInTheDocument();
    expect(within(section).getByText('网络设备')).toBeInTheDocument();
    expect(within(section).getByText('99.42%')).toBeInTheDocument();
    expect(within(section).getByText('12.5 h')).toBeInTheDocument();
    expect(within(section).getByText('43 min')).toBeInTheDocument();
    expect(within(section).getByText('88 s')).toBeInTheDocument();
  });

  it('builds section options from the site tree instead of the old G3/G35 stub', async () => {
    const user = userEvent.setup();
    render(<MeChopsOverview />);
    await screen.findByText('机电运维总览');

    // Base UI 的选项只在弹层打开时进 DOM，所以先展开再断言。
    await act(async () => { await user.click(screen.getByRole('combobox', { name: '路段筛选' })); });
    expect(await screen.findByRole('option', { name: 'G3 路段 A 处' })).toBeInTheDocument();
    // 旧的写死选项必须消失：真实部署里 G35 可能根本不存在。
    expect(screen.queryByRole('option', { name: 'G35' })).not.toBeInTheDocument();
  });

  it('asks the API for the selected grouping and granularity', async () => {
    const seen: URLSearchParams[] = [];
    server.use(http.get(`${BASE}/availability`, ({ request }) => {
      seen.push(new URL(request.url).searchParams);
      return HttpResponse.json(availability);
    }));

    render(<MeChopsOverview />);
    await screen.findByText('可用率与 SLA');

    await screen.findByText('99.42%');
    const last = seen.at(-1)!;
    expect(last.get('granularity')).toBe('day');
    expect(last.get('group_by')).toBe('type');
  });

  it('shows an empty state rather than a row of zeroes', async () => {
    server.use(http.get(`${BASE}/availability`, () => HttpResponse.json({ items: [], total: 0 })));

    render(<MeChopsOverview />);

    expect(await screen.findByText('暂无可用率数据')).toBeInTheDocument();
  });

  // ISSUE-03 之后 /availability 会按 day/week/month 真分桶：同一个分组会按时间
  // 出现多行。这组用例钉住两件事 —— 每行带得出日期、以及 React 的列表 key
  // 不能再用 row.key 单独做（否则同屏出现重复 key，列表会错位且只在控制台警告）。
  it('renders one row per bucket and shows the trend chart when the API buckets', async () => {
    server.use(
      http.get(`${BASE}/availability`, () =>
        HttpResponse.json({
          items: [
            { bucket: '2026-12-01', key: 'camera', availability_pct: 99.9, mtbf_hours: 24, mttr_minutes: 10, ack_p95_seconds: 5 },
            { bucket: '2026-12-02', key: 'camera', availability_pct: 98.1, mtbf_hours: 12, mttr_minutes: 20, ack_p95_seconds: 6 },
          ],
          total: 2,
        })
      )
    );

    render(<MeChopsOverview />);

    const heading = await screen.findByText('可用率与 SLA');
    const section = heading.closest('section')!;
    expect(within(section).getByText('2026-12-01')).toBeInTheDocument();
    expect(within(section).getByText('2026-12-02')).toBeInTheDocument();
    // 同一个「摄像机」出现两次（两天各一行）—— 这正是分桶后的正常形态。
    expect(within(section).getAllByText('摄像机')).toHaveLength(2);
    expect(within(section).getByText('98.10%')).toBeInTheDocument();
    expect(screen.getByTestId('availability-trend')).toBeInTheDocument();
  });

  it('hides the date column and the chart when the API returns no buckets', async () => {
    render(<MeChopsOverview />);
    await screen.findByText('可用率与 SLA');

    // 不分桶时表头没有「时间」列，也不该出现一个画不出趋势的空图。
    expect(screen.queryByText('时间')).toBeNull();
    expect(screen.queryByTestId('availability-trend')).toBeNull();
  });
});
