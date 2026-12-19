// r44 / P1-03 —— FA 成员行的"已退役"标签与移出快捷（T06）。
//
// 两组断言（设计 §7.4）：
//
//	① 退役成员行出现「已退役」标签（成员行自带 lifecycle_state，不再为它发一次
//	   GET /resources/{id}）
//	② 移出按钮可用；后端 409（低于 min_required）时**原样**展示后端文案
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsFaDetail from './FaDetail';

const FA_URL = '/api/v1/mechops/fa';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

type Row = Record<string, unknown>;

const faDetail = (members: Row[]): Row => ({
  id: 12, fa_code: 'FA-TUNNEL-01', fa_type: 'tunnel', template_code: '', fa_level: 1,
  pattern: 'channel', parent_fa_id: null, site_id: 1, site_code: 'SITE-T1', section_code: 'SEC-1',
  dom: 'dom-a', criticality_weight: 5, redundancy_mode: 'none', min_required: 2,
  state: 'down', state_reason: 'required_unavailable', state_mode_override: '',
  confirmed_at: null, enabled: true,
  created_at: '2026-12-01T08:00:00Z', updated_at: '2026-12-02T09:30:00Z', members,
});

function memberRow(over: Row = {}): Row {
  return {
    id: 1, fa_id: 12, resource_id: 101, member_role: 'required', redundancy_group: '',
    weight: 1, created_at: '2026-12-02T09:00:00Z', ...over,
  };
}

/** 30 天可用率报表（FaSaReport）。`items` 默认空 —— 只有需要看这块的用例才给。 */
function saReport(over: Row = {}): Row {
  return {
    window_from: '2026-11-07T00:00:00Z', window_to: '2026-12-07T00:00:00Z',
    total: 0, truncated: false, data_trust_pct: null, should_know_seconds: 0, impact_minutes: 0, items: [],
    ...over,
  };
}

async function renderDetail() {
  await act(async () => {
    render(
      <MemoryRouter initialEntries={['/mechops/functional-assets/12']}>
        <Routes>
          <Route path="/mechops/functional-assets/:id" element={<MeChopsFaDetail />} />
          <Route path="/mechops/functional-assets" element={<div>FA-LIST-PAGE</div>} />
        </Routes>
      </MemoryRouter>,
    );
  });
  // 首屏几个请求都在微任务里回来；与既有 FaDetail.test.tsx 同款：再空转两拍，
  // 让 state 落地（否则第一条断言会跑在 loading 上）。
  await act(async () => { await new Promise((resolve) => { setTimeout(resolve, 0); }); });
  await act(async () => { await new Promise((resolve) => { setTimeout(resolve, 0); }); });
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 't', refreshToken: null, email: 'op@example.com', role: 'user' });
  server.use(
    http.get(PERMISSIONS_URL, () => HttpResponse.json({
      doms: ['dom-a'], objs: ['mechops:fa:list', 'mechops:fa:write'], menu: [],
    })),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get('/api/v1/mechops/sites', () => HttpResponse.json({ items: [], total: 0 })),
    // ⚠️ 具体路由必须排在 `/fa/:id` 之前：MSW 按注册顺序匹配，否则
    //    `/fa/availability` 与 `/fa/templates` 会被 `/:id` 吃掉。
    http.get(`${FA_URL}/availability`, () => HttpResponse.json(saReport())),
    http.get(`${FA_URL}/templates`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(FA_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${FA_URL}/:id/state-history`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${FA_URL}/:id`, () => HttpResponse.json(faDetail([
      // r44：成员行自带台账事实（后端 FAMemberView）。resource_code / name 也在，
      // 所以前端不必再查一次 resources 列表（那个列表这里返回的是空）。
      memberRow({ id: 1, resource_id: 101, resource_code: 'ACC-A-FAN-03', resource_name: '验收射流风机03', lifecycle_state: 'retired' }),
      memberRow({ id: 2, resource_id: 102, resource_code: 'ACC-A-FAN-01', resource_name: '验收射流风机01', lifecycle_state: 'in_service' }),
    ]))),
  );
});

describe('r44 FA member lifecycle badge', () => {
  it('tags the retired member and uses the ledger facts carried by the member row', async () => {
    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    // ① 退役成员行有「已退役」标签，在役成员没有。
    await waitFor(() => expect(document.body.textContent).toContain('ACC-A-FAN-03 验收射流风机03'));
    const rows = screen.getAllByRole('row');
    const retiredRow = rows.find((r) => r.textContent?.includes('ACC-A-FAN-03'));
    expect(retiredRow).toBeTruthy();
    expect(retiredRow?.textContent).toContain('已退役');
    const liveRow = rows.find((r) => r.textContent?.includes('ACC-A-FAN-01'));
    expect(liveRow?.textContent).not.toContain('已退役');

    // ② 移出按钮仍然可用（退役设备可以移出；能否越界由后端 min_required 判定）。
    const removeBtn = screen.getByRole('button', { name: '移除成员 ACC-A-FAN-03 验收射流风机03' });
    expect(removeBtn).toBeEnabled();
    expect(removeBtn).toHaveAttribute('title', '退役设备可安全移出（仍受最少可用数约束）');
  });

  it('renders the 数据积累中 placeholder instead of 0.00% when the asset is brand new', async () => {
    // r44 / P2-09②（修复轮 D-2）：建档不到 24h → accumulating=true。
    // 后端把 availability_pct 算成 0.00% 时，界面**不能**把它摆出来 —— 那会被读成
    // "这台设备坏了一整天"，而事实是"它才装好两小时"。
    server.use(
      http.get(`${FA_URL}/availability`, () => HttpResponse.json(saReport({
        total: 1, data_trust_pct: 0, should_know_seconds: 7200, impact_minutes: 120,
        items: [{
          fa_id: 12, fa_code: 'FA-TUNNEL-01', fa_type: 'tunnel',
          site_code: 'SITE-T1', section_code: 'SEC-1',
          window_from: '2026-11-07T00:00:00Z', window_to: '2026-12-07T00:00:00Z',
          effective_from: '2026-12-07T10:00:00Z', accumulating: true,
          counted_seconds: 7200, available_seconds: 0,
          availability_pct: 0, state_seconds: { down: 7200 },
          data_trust_pct: 0, impact_minutes: 120, down_minutes: 120, degraded_minutes: 0,
          should_know_seconds: 7200,
        }],
      }))));
    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    const placeholder = await screen.findByTestId('fa-accumulating');
    expect(placeholder).toHaveTextContent('数据积累中');
    // 0.00% 与那四个 KPI 卡都不渲染（占位取代整块数字）。
    expect(screen.queryByText('0.00%')).toBeNull();
    expect(screen.queryByText('可用率')).toBeNull();
  });

  it('shows the availability numbers when accumulating is absent (老后端/常态)', async () => {
    server.use(
      http.get(`${FA_URL}/availability`, () => HttpResponse.json(saReport({
        total: 1,
        items: [{
          fa_id: 12, fa_code: 'FA-TUNNEL-01', fa_type: 'tunnel',
          site_code: 'SITE-T1', section_code: 'SEC-1',
          window_from: '2026-11-07T00:00:00Z', window_to: '2026-12-07T00:00:00Z',
          counted_seconds: 7200, available_seconds: 7200,
          availability_pct: 100, state_seconds: { normal: 7200 },
          data_trust_pct: 100, impact_minutes: 0, down_minutes: 0, degraded_minutes: 0,
          should_know_seconds: 7200,
        }],
      }))));
    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    // availability_pct 与 data_trust_pct 都是 100 → 两处都会出现 100.00%。
    expect((await screen.findAllByText('100.00%')).length).toBeGreaterThanOrEqual(1);
    expect(screen.queryByTestId('fa-accumulating')).toBeNull();
    // 正常路径仍然渲染那四张 KPI 卡（占位只在 accumulating 时取代它们）。
    expect(screen.getByText('可用率')).toBeInTheDocument();
  });

  it('shows the backend refusal verbatim when removing would break min_required', async () => {
    const refusal = 'mechops.conflict: functional asset FA-TUNNEL-01: min_required=2 but only 2 member(s); '
      + 'removing this one would leave 1, below the minimum-available floor';
    server.use(
      http.delete(`${FA_URL}/:id/members/:resourceId`, () =>
        HttpResponse.json({ error: refusal, code: 'mechops.conflict' }, { status: 409 })),
    );
    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    await act(async () => {
      await userEvent.setup().click(screen.getByRole('button', { name: /移除成员 ACC-A-FAN-03/ }));
    });
    // ② 后端说明白了原因 → 原样展示（前端**不**自己算 min_required 门禁：两处
    // 算式一旦漂，就会出现"界面说能移、点了又 409"）。
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('below the minimum-available floor');
  });
});
