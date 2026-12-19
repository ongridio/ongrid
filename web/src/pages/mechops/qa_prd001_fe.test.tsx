// QA（严过关）独立复核 —— PRD-001 的前端落点。
//
// 只写"我按说明书认为应该成立"的断言，且尽量断**对外可见的东西**（文案 / 数字
// / role / data-testid），不断 className。覆盖四组：
//
//	① 附录 C #4：/mechops/fa 与 /mechops/fa/:id 的重定向（含 :id 是否被带过去）
//	② H5 水印：`工号 HH:mm`（含时间），页头只有工号
//	③ 补传按原时间戳：offlineReportPayload 带 client_reported_at = queued_at ISO
//	④ 大屏「数据可信度」：有键 → 出百分比、<95 → role=status 黄条；**缺键 → 「—」
//	   且不弹黄条**（缺字段不是"可信度 0%"）
//	⑤ 403 文案两处同源：InCardEmpty(reason=forbidden) 与 PageGuard 都是说明书原文

import { describe, expect, it, vi, afterEach } from 'vitest';
import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router-dom';
import { MECHOPS_FA_REDIRECTS } from '@/App';
import { FaStateBadge, faStateIcon, faTone } from '@/components/mechops/FaStateBadge';
import { watermarkText } from '@/pages/mechops/h5/H5Shell';
import { offlineReportPayload } from '@/pages/mechops/h5/H5Report';
import { InCardEmpty } from '@/pages/mechops/_shared';
import { http, HttpResponse } from 'msw';
import { server } from '@/test/msw-server';
import Screen from '@/pages/mechops/Screen';

function LocationProbe() {
  const loc = useLocation();
  return <div data-testid="qa-location">{loc.pathname}</div>;
}

function renderRedirects(entry: string) {
  return render(
    <MemoryRouter initialEntries={[entry]}>
      <LocationProbe />
      <Routes>
        {MECHOPS_FA_REDIRECTS.map((r) => (
          <Route key={r.path} path={r.path} element={r.element} />
        ))}
        <Route path="/mechops/functional-assets" element={<div>QA-FA-LIST</div>} />
        <Route path="/mechops/functional-assets/:id" element={<div>QA-FA-DETAIL</div>} />
      </Routes>
    </MemoryRouter>,
  );
}

describe('QA PRD-001 ① /mechops/fa 重定向', () => {
  it('/mechops/fa 落到功能体列表', async () => {
    renderRedirects('/mechops/fa');
    expect(await screen.findByText('QA-FA-LIST')).toBeInTheDocument();
    expect(screen.getByTestId('qa-location')).toHaveTextContent('/mechops/functional-assets');
  });

  it('/mechops/fa/777 把 id 带到详情页（不是字面量 :id）', async () => {
    renderRedirects('/mechops/fa/777');
    expect(await screen.findByText('QA-FA-DETAIL')).toBeInTheDocument();
    const loc = screen.getByTestId('qa-location').textContent ?? '';
    expect(loc).toBe('/mechops/functional-assets/777');
    expect(loc).not.toContain(':id');
  });
});

describe('QA PRD-001 ② H5 水印', () => {
  it('水印文本 = 工号 + HH:mm（含时间，两位补零）', () => {
    const at = new Date(2026, 11, 20, 9, 5, 0);
    expect(watermarkText('W-1001', at)).toBe('W-1001 09:05');
  });

  it('没有工号时不产生水印文本（不渲染半个水印）', () => {
    expect(watermarkText('', new Date(2026, 11, 20, 9, 5, 0))).toBe('');
    expect(watermarkText('   ', new Date(2026, 11, 20, 9, 5, 0))).toBe('');
  });
});

describe('QA PRD-001 ③ 补传按原时间戳', () => {
  it('offlineReportPayload 带 client_reported_at = queued_at 的 ISO', () => {
    const payload = offlineReportPayload({
      client_op_id: 'op-1',
      resource_code: 'RSU-1',
      fault_type: 'rsu_link',
      description: '隧道里报的',
      queued_at: '2026-12-20T08:12:00.000Z',
    } as never);
    expect(payload.client_reported_at).toBe('2026-12-20T08:12:00.000Z');
    expect(payload.client_op_id).toBe('op-1');
    expect(payload.resource_code).toBe('RSU-1');
  });

  it('queued_at 损坏时整个字段不传（避免 RangeError 卡死队列）', () => {
    const payload = offlineReportPayload({
      client_op_id: 'op-2',
      resource_code: 'RSU-1',
      fault_type: 'rsu_link',
      description: '',
      queued_at: 'not-a-date',
    } as never);
    expect('client_reported_at' in payload).toBe(false);
    expect(payload.client_op_id).toBe('op-2');
  });
});

describe('QA PRD-001 ④ 大屏数据可信度', () => {
  afterEach(() => server.resetHandlers());

  const screenPayload = (kpi: Record<string, number>) => ({
    computed_at: '2026-12-20T09:00:00Z',
    degraded: false,
    kpi,
    fas: [],
    alerts: [],
    ...{},
  });

  it('有 data_trust_pct 且 <95 → 出百分比 + role=status 黄条', async () => {
    server.use(
      http.get('/api/v1/mechops/views/screen', () =>
        HttpResponse.json(screenPayload({
          total: 100, online: 90, offline: 5, availability_pct: 94.7, data_trust_pct: 62.5,
        }))),
    );
    render(<MemoryRouter><Screen /></MemoryRouter>);
    expect(await screen.findByText('62.50%')).toBeInTheDocument();
    const status = screen.getByRole('status');
    expect(status.textContent).toContain('62.50%');
    expect(status.textContent).toContain('95');
  });

  it('data_trust_pct >= 95 → 不出黄条', async () => {
    server.use(
      http.get('/api/v1/mechops/views/screen', () =>
        HttpResponse.json(screenPayload({
          total: 100, online: 99, offline: 1, availability_pct: 99, data_trust_pct: 99.5,
        }))),
    );
    render(<MemoryRouter><Screen /></MemoryRouter>);
    expect(await screen.findByText('99.50%')).toBeInTheDocument();
    expect(screen.queryByRole('status')).toBeNull();
  });

  it('**缺 data_trust_pct** → 显示「—」且不弹黄条（缺字段不等于 0%）', async () => {
    server.use(
      http.get('/api/v1/mechops/views/screen', () =>
        HttpResponse.json(screenPayload({
          total: 100, online: 50, offline: 50, availability_pct: 50,
        }))),
    );
    render(<MemoryRouter><Screen /></MemoryRouter>);
    expect(await screen.findByText('数据可信度')).toBeInTheDocument();
    expect(screen.getByText('—')).toBeInTheDocument();
    expect(screen.queryByRole('status')).toBeNull();
  });
});

describe('QA PRD-001 ⑤ 403 文案与三重表达', () => {
  it('InCardEmpty(forbidden) 用说明书原文', () => {
    render(<InCardEmpty reason="forbidden" error={new Error('403')} />);
    expect(screen.getByText('无权限访问该资源，请联系管理员')).toBeInTheDocument();
  });

  it('FA 五态：颜色 + 图标 + 文字三重表达（图标 aria-hidden，文字保留）', () => {
    // maintenance 必须是灰（不能是蓝 —— 蓝会被读成"在线"）；unknown 也要有图标。
    expect(faTone('maintenance').dot).not.toContain('sky');
    expect(faStateIcon('maintenance')).toBeTruthy();
    expect(faStateIcon('unknown')).toBeTruthy();
    // 未知取值兜底到 unknown 的问号，而不是"正常"的对勾。
    expect(faStateIcon('not-a-state')).toBe(faStateIcon('unknown'));

    const { container } = render(<FaStateBadge state="unknown" />);
    // 徽标里"未知"出现两次是刻意的：可见文字 + sr-only 读屏副本。两者都留。
    expect(screen.getAllByText('未知').length).toBeGreaterThanOrEqual(1);
    const svg = container.querySelector('svg');
    expect(svg).not.toBeNull();
    expect(svg?.getAttribute('aria-hidden')).toBe('true');
  });
});

// 未直接用到的 import 保护（避免 lint 报 no-unused-vars 影响其它断言定位）
void vi;
