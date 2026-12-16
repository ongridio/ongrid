import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { MemoryRouter } from 'react-router-dom';
import MeChopsAlerts from './Alerts';

// HLD 8.5 four-state contract for the alert console:
//   empty      — nothing recorded yet
//   no-result  — a filter hides everything
//   forbidden  — 403, the caller has no grant for the section
//   error      — the request failed
// Assertions are on rendered copy and on how many actionable buttons the state
// offers (only the failure states offer a retry), never on className: a class
// assertion would not survive a theme change and proves nothing about what the
// operator reads.

const ALERTS_URL = '/api/v1/mechops/alerts';
const SITES_URL = '/api/v1/mechops/sites';
const LEVELS_URL = '/api/v1/mechops/alert-levels';

// FR-401 目录：四级 + 各自的 SLA 与升级策略。level catalog 是页面新加的一块，
// 每个用例都要有 handler，否则 MSW 会按未处理请求报错。
const levelsPayload = {
  items: [
    { level_code: 'P1', name_zh: '致命', name_en: 'Critical', mapped_severity: 'critical', priority: 1, color_token: 'red', default_sla_minutes: 15, notify_channels_json: '[]', escalation_policy_json: '{"after_minutes":15,"to_level":"P1"}', enabled: true },
    { level_code: 'P2', name_zh: '严重', name_en: 'Major', mapped_severity: 'critical', priority: 2, color_token: 'amber', default_sla_minutes: 30, notify_channels_json: '[3]', escalation_policy_json: '{"after_minutes":30,"to_level":"P1"}', enabled: true },
    { level_code: 'P3', name_zh: '一般', name_en: 'Minor', mapped_severity: 'warning', priority: 3, color_token: 'sky', default_sla_minutes: 120, notify_channels_json: '[]', escalation_policy_json: '{"after_minutes":120,"to_level":"P2"}', enabled: true },
    { level_code: 'P4', name_zh: '提示', name_en: 'Info', mapped_severity: 'info', priority: 4, color_token: 'emerald', default_sla_minutes: 480, notify_channels_json: '[]', escalation_policy_json: '{}', enabled: true },
  ],
  total: 4,
};

// 路段下拉的数据源：一个路段点位即可覆盖「选项来自哪里」这条契约。
const sitesPayload = {
  items: [{ id: 1, site_code: 'SEC-G3', name_zh: 'G3 路段 A 处', name_en: 'G3 Section A', site_type: 'section', section_code: 'G3', dom: 'dom:1001', enabled: true }],
  total: 1,
};

const incident = {
  id: 11,
  title: 'G3 摄像机离线',
  status: 'open',
  event_count: 3,
  last_fired_at: '2026-12-06T09:59:00Z',
  first_fired_at: '2026-12-06T09:00:00Z',
  dedupe_key: 'mechops:camera_offline:1',
  labels_json: '{"mechops_level":"P2"}',
};

function renderAlerts() {
  return render(<MemoryRouter><MeChopsAlerts /></MemoryRouter>);
}

describe('mechops alerts four-state rendering', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    // The section dropdown and the level catalog are fetched on mount; every
    // test needs handlers or MSW's onUnhandledRequest:'error' would fail the
    // suite.
    server.use(
      http.get(SITES_URL, () => HttpResponse.json(sitesPayload)),
      http.get(LEVELS_URL, () => HttpResponse.json(levelsPayload)),
    );
  });

  it('empty: first run with no alerts at all', async () => {
    server.use(http.get(ALERTS_URL, () => HttpResponse.json({ items: [], total: 0 })));

    renderAlerts();

    expect(await screen.findByText('暂无告警')).toBeInTheDocument();
    expect(screen.getByText('新告警触发后会自动出现在这里')).toBeInTheDocument();
    // Nothing to retry — the request succeeded, the section is simply empty.
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    expect(screen.queryByText('筛选无结果')).not.toBeInTheDocument();
  });

  it('no-result: an active filter hides every alert', async () => {
    // The default view (status=open) returns an alert; once the operator adds a
    // level filter the API returns nothing, which is "no matches", not "empty".
    server.use(http.get(ALERTS_URL, ({ request }) => {
      const level = new URL(request.url).searchParams.get('level_code');
      return HttpResponse.json(level ? { items: [], total: 0 } : { items: [incident], total: 1 });
    }));

    const user = userEvent.setup();
    renderAlerts();

    expect(await screen.findByText('G3 摄像机离线')).toBeInTheDocument();
    // Base UI's Select updates its own state on open; wrap like Controls.test.tsx
    // does so the act() warnings stay out of the suite output.
    await act(async () => { await user.click(screen.getByRole('combobox', { name: '级别' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: 'P1' })); });

    expect(await screen.findByText('筛选无结果')).toBeInTheDocument();
    expect(screen.getByText('调整类型、路段、时间范围或状态后重试')).toBeInTheDocument();
    expect(screen.queryByText('暂无告警')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
  });

  it('forbidden: 403 shows the access-denied copy and exactly one retry', async () => {
    server.use(http.get(ALERTS_URL, () => HttpResponse.json(
      { error: 'forbidden', code: 'mechops.forbidden' }, { status: 403 },
    )));

    renderAlerts();

    expect(await screen.findByText('无权查看')).toBeInTheDocument();
    // 403 的正文逐字对齐说明书 §3.11「无权限访问该资源，请联系管理员」，并且
    // 与整页 403（PageGuard 的 PageForbidden）一字不差 —— 区域级与整页级两种
    // 说法会让"到底是没数据还是我没权限"在同一个产品里有两个答案。
    expect(screen.getByText('无权限访问该资源，请联系管理员')).toBeInTheDocument();
    // A failed request must never be reported as "no data".
    expect(screen.queryByText('暂无告警')).not.toBeInTheDocument();
    expect(screen.queryByText('筛选无结果')).not.toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: '重试' })).toHaveLength(1);
  });

  it('error: 500 shows the failure copy and exactly one retry', async () => {
    server.use(http.get(ALERTS_URL, () => new HttpResponse('boom', { status: 500 })));

    renderAlerts();

    expect(await screen.findByText('加载失败')).toBeInTheDocument();
    expect(screen.getByText(/接口调用失败，请稍后重试/)).toBeInTheDocument();
    expect(screen.queryByText('暂无告警')).not.toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: '重试' })).toHaveLength(1);
  });

  it('invalid argument: the server sentence replaces the retry advice', async () => {
    // 400 是确定性拒绝：服务端已经说明原因，重试只会被再拒一次。
    const refusal = 'invalid argument: level_code "P9" is not a known alert level';
    server.use(http.get(ALERTS_URL, () => HttpResponse.json(
      { error: refusal, code: 'mechops.invalid_argument' }, { status: 400 },
    )));

    renderAlerts();

    expect(await screen.findByText(refusal)).toBeInTheDocument();
    expect(screen.getByText('请求被拒绝')).toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent(refusal);
    expect(screen.queryByText(/请稍后重试/)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    // 失败也不能被报成「没有告警」。
    expect(screen.queryByText('暂无告警')).not.toBeInTheDocument();
  });

  it('recovers: retry after a failure renders the rows again', async () => {
    let fail = true;
    server.use(http.get(ALERTS_URL, () => (fail
      ? new HttpResponse('boom', { status: 500 })
      : HttpResponse.json({ items: [incident], total: 1 }))));

    const user = userEvent.setup();
    renderAlerts();

    expect(await screen.findByText('加载失败')).toBeInTheDocument();
    fail = false;
    await act(async () => { await user.click(screen.getByRole('button', { name: '重试' })); });

    await waitFor(() => expect(screen.getByText('G3 摄像机离线')).toBeInTheDocument());
    expect(screen.queryByText('加载失败')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
  });
});

// FR-404 requires 级别 / 类型 / 路段 / 状态 / 时间范围 组合筛选. The backend
// supported all five from the start (IncidentQuery); these tests pin the three
// dimensions the console had no entry for.
describe('mechops alerts combined filters', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    server.use(
      http.get(SITES_URL, () => HttpResponse.json(sitesPayload)),
      http.get(LEVELS_URL, () => HttpResponse.json(levelsPayload)),
    );
  });

  it('sends resource_type and section_code when the operator narrows the list', async () => {
    const seen: URLSearchParams[] = [];
    server.use(http.get(ALERTS_URL, ({ request }) => {
      seen.push(new URL(request.url).searchParams);
      return HttpResponse.json({ items: [incident], total: 1 });
    }));

    const user = userEvent.setup();
    renderAlerts();
    expect(await screen.findByText('G3 摄像机离线')).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByRole('combobox', { name: '资源类型' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: '摄像机' })); });
    await waitFor(() => expect(seen.at(-1)?.get('resource_type')).toBe('camera'));

    await act(async () => { await user.click(screen.getByRole('combobox', { name: '路段' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: 'G3 路段 A 处' })); });
    await waitFor(() => expect(seen.at(-1)?.get('section_code')).toBe('G3'));
  });

  it('sends a whole-day RFC3339 window so the end date is inclusive', async () => {
    const seen: URLSearchParams[] = [];
    server.use(http.get(ALERTS_URL, ({ request }) => {
      seen.push(new URL(request.url).searchParams);
      return HttpResponse.json({ items: [incident], total: 1 });
    }));

    renderAlerts();
    expect(await screen.findByText('G3 摄像机离线')).toBeInTheDocument();

    const from = screen.getByLabelText('起始日期');
    const to = screen.getByLabelText('结束日期');
    fireEvent.change(from, { target: { value: '2026-12-01' } });
    fireEvent.change(to, { target: { value: '2026-12-07' } });

    await waitFor(() => expect(seen.at(-1)?.get('from')).toBeTruthy());
    const last = seen.at(-1)!;
    // 本地时区当天 00:00:00 → 23:59:59.999，两天都不能被截掉半天。
    expect(new Date(last.get('from')!).getTime()).toBe(new Date('2026-12-01T00:00:00').getTime());
    expect(new Date(last.get('to')!).getTime()).toBe(new Date('2026-12-07T23:59:59.999').getTime());
  });

  it('clear filters drops every dimension and restores the default view', async () => {
    const seen: URLSearchParams[] = [];
    server.use(http.get(ALERTS_URL, ({ request }) => {
      seen.push(new URL(request.url).searchParams);
      return HttpResponse.json({ items: [incident], total: 1 });
    }));

    const user = userEvent.setup();
    renderAlerts();
    expect(await screen.findByText('G3 摄像机离线')).toBeInTheDocument();
    // 默认视图没有「清除筛选」按钮：没有筛选时它没有语义。
    expect(screen.queryByRole('button', { name: '清除筛选' })).not.toBeInTheDocument();

    fireEvent.change(screen.getByLabelText('起始日期'), { target: { value: '2026-12-01' } });
    await waitFor(() => expect(seen.at(-1)?.get('from')).toBeTruthy());

    await act(async () => { await user.click(screen.getByRole('button', { name: '清除筛选' })); });
    await waitFor(() => expect(seen.at(-1)?.get('from')).toBeNull());
    const last = seen.at(-1)!;
    expect(last.get('resource_type')).toBeNull();
    expect(last.get('section_code')).toBeNull();
    expect(last.get('to')).toBeNull();
    expect(last.get('status')).toBe('open');
    expect(screen.queryByRole('button', { name: '清除筛选' })).not.toBeInTheDocument();
  });
});

// FR-401: the four-level catalog is seeded server-side and read-only; the
// console had no way to show mapped severity, SLA or the escalation deadline.
describe('mechops alert level catalog', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    server.use(
      http.get(SITES_URL, () => HttpResponse.json(sitesPayload)),
      http.get(ALERTS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(LEVELS_URL, () => HttpResponse.json(levelsPayload)),
    );
  });

  it('shows severity, SLA and the escalation ladder per level', async () => {
    renderAlerts();

    expect(await screen.findByText('四级告警级别目录')).toBeInTheDocument();
    // P2 → P1 after 30 minutes; P4 is seeded with {} and must not claim a rung.
    expect(await screen.findByText('30 min → P1')).toBeInTheDocument();
    expect(screen.getByText('120 min → P2')).toBeInTheDocument();
    expect(screen.getByText('不自动升级')).toBeInTheDocument();
    expect(screen.getByText('480 min')).toBeInTheDocument();
    // Channel pinning: only P2 carries an explicit channel in the fixture.
    expect(screen.getAllByText('—').length).toBeGreaterThan(0);
    expect(screen.getByText('1')).toBeInTheDocument();
  });

  it('reports a failed catalog read instead of rendering an empty table', async () => {
    server.use(http.get(LEVELS_URL, () => new HttpResponse('boom', { status: 500 })));

    renderAlerts();

    expect(await screen.findByText(/级别目录加载失败/)).toBeInTheDocument();
    // 卡片标题还在（它属于页面结构），但一行 SLA 都不能画出来 —— 空白目录
    // 会让值班员以为「本级别没有时限」。
    expect(screen.getByText('四级告警级别目录')).toBeInTheDocument();
    expect(screen.queryByText('30 min → P1')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// FR-402 / FR-604 / §3.10 P3：症状详情的「根因 Top-5 + 贡献值 + 回退标注」
//
// 三条不能退的约束（每条都有对应用例）：
//   1. 贡献值条的分母是 max_score（后端预算表的刻度上限），不是 100；
//      Σ contribution 必须能与 score 对照（后端不变量的自检在界面上看得见）。
//   2. 非语义检索（retrieval_mode != knowledge）与 fault_code 轴必须标注回退 ——
//      不标注，运维会把「只有模板兜底」读成「知识库给出的根因」。
//   3. 根因读失败只能让这一块变成一行重试，**不许**把事件链带崩。
// ---------------------------------------------------------------------------

const EVENTS_URL = '/api/v1/mechops/alert-events';
const DELIVERIES_URL = '/api/v1/mechops/notifications/deliveries';
const ROOT_CAUSE_URL = '/api/v1/mechops/diagnosis/root-causes';

const rcCandidate = (over: Record<string, unknown> = {}) => ({
  rank: 1,
  resource_id: 101,
  resource_code: 'CAM-G3-001',
  resource_name: 'G3 主线摄像机 1',
  resource_type: 'camera',
  distance: 0,
  axis: 'fault_code',
  fault_code: 'camera_offline',
  fault_family: 'perception',
  title: '电源模块失效',
  basis: 'fault_history',
  factors: [],
  evidence: [],
  raw_score: 90,
  contribution: 50,
  ...over,
});

const rcView = (over: Record<string, unknown> = {}) => ({
  incident_id: 11,
  anchor_resource_id: 101,
  axis: 'fault_code',
  fault_code: 'camera_offline',
  fault_family: 'perception',
  retrieval_mode: 'knowledge',
  score: 100,
  max_score: 100,
  candidates_total: 3,
  scoring_version: 'rc-1',
  generated_at: '2026-12-06T10:05:00Z',
  degraded: [],
  candidates: [
    rcCandidate(),
    rcCandidate({ rank: 2, resource_id: 102, resource_code: 'SW-G3-001', title: '交换机端口震荡', basis: 'active_incident', contribution: 30, raw_score: 70 }),
    rcCandidate({ rank: 3, resource_id: 103, resource_code: 'RSU-G3-001', title: 'RSU 通信链路抖动', basis: 'topology_neighbour', contribution: 20, raw_score: 60 }),
  ],
  ...over,
});

/** openDetail clicks the only row so the detail card (and the root-cause block) mounts. */
async function openDetail() {
  const user = userEvent.setup();
  // findByText 必须在 act 之外 await：放进 act 的回调里会让 act 一直挂在等待
  // 上，整个用例退化成"什么都没渲染出来"。
  const row = await screen.findByText('G3 摄像机离线');
  await act(async () => { await user.click(row); });
}

describe('mechops alert root causes (FR-402 / FR-604)', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    server.use(
      http.get(SITES_URL, () => HttpResponse.json(sitesPayload)),
      http.get(LEVELS_URL, () => HttpResponse.json(levelsPayload)),
      http.get(ALERTS_URL, () => HttpResponse.json({ items: [incident], total: 1 })),
      http.get(EVENTS_URL, () => HttpResponse.json({
        items: [{ id: 1, event_type: 'fired', message: '温度超限触发', occurred_at: '2026-12-06T09:00:00Z' }],
        total: 1,
      })),
      http.get(DELIVERIES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );
  });

  it('lists the top-5 with contributions and self-checks Σ against score', async () => {
    server.use(http.get(ROOT_CAUSE_URL, () => HttpResponse.json(rcView())));

    renderAlerts();
    await openDetail();

    expect(await screen.findByText('根因 Top-5')).toBeInTheDocument();
    // 三行候选、各自的标题与出处徽标。
    expect(screen.getByText('电源模块失效')).toBeInTheDocument();
    expect(screen.getByText('交换机端口震荡')).toBeInTheDocument();
    expect(screen.getByText('RSU 通信链路抖动')).toBeInTheDocument();
    expect(screen.getByText('CAM-G3-001')).toBeInTheDocument();
    expect(screen.getByText('fault_history')).toBeInTheDocument();
    // 贡献值条的分母是 max_score，数值与「合计/总分」的对照都要看得见。
    expect(screen.getByText('贡献 50/100')).toBeInTheDocument();
    expect(screen.getByText('贡献 30/100')).toBeInTheDocument();
    expect(screen.getByText('贡献 20/100')).toBeInTheDocument();
    expect(screen.getByText('贡献值合计 100/100')).toBeInTheDocument();
    // Σ contribution == score → 没有回退标注，也没有降级原因。
    expect(screen.queryByText(/回退：/)).not.toBeInTheDocument();
    expect(screen.queryByText(/降级原因/)).not.toBeInTheDocument();
  });

  it('labels a non-semantic retrieval mode and the fault_code axis as fallbacks', async () => {
    server.use(http.get(ROOT_CAUSE_URL, () => HttpResponse.json(rcView({
      retrieval_mode: 'template_only',
      axis: 'fault_code',
      score: 40,
      max_score: 40,
      candidates: [rcCandidate({ contribution: 40, basis: 'template' })],
    }))));

    renderAlerts();
    await openDetail();

    expect(await screen.findByText('回退：template_only')).toBeInTheDocument();
    expect(screen.getByText('fault_code 回退')).toBeInTheDocument();
    // max_score 不是 100 时，贡献值条的分母必须跟着变（写死 100 就会画成 40%）。
    expect(screen.getByText('贡献 40/40')).toBeInTheDocument();
    expect(screen.getByText('贡献值合计 40/40')).toBeInTheDocument();
  });

  it('says topology is missing instead of pretending the ranking used one', async () => {
    server.use(http.get(ROOT_CAUSE_URL, () => HttpResponse.json(rcView({
      retrieval_mode: 'matched_local',
      degraded: ['topology_unavailable', 'no_history'],
    }))));

    renderAlerts();
    await openDetail();

    expect(await screen.findByText('未建拓扑：候选仅基于故障码与历史')).toBeInTheDocument();
    expect(screen.getByText(/降级原因：topology_unavailable、no_history/)).toBeInTheDocument();
  });

  it('keeps the event chain alive when the root-cause call fails', async () => {
    server.use(http.get(ROOT_CAUSE_URL, () => new HttpResponse('boom', { status: 500 })));

    renderAlerts();
    await openDetail();

    expect(await screen.findByText(/根因取数失败/)).toBeInTheDocument();
    // 事件链与投递记录照常渲染 —— 根因是另一条依赖，不许把它带崩。
    expect(await screen.findByText('温度超限触发')).toBeInTheDocument();
    expect(screen.getByText('通知投递')).toBeInTheDocument();
    expect(screen.queryByText('电源模块失效')).not.toBeInTheDocument();
  });

  it('403 on root causes renders the shared forbidden copy, not a generic failure', async () => {
    server.use(http.get(ROOT_CAUSE_URL, () => HttpResponse.json(
      { error: 'forbidden', code: 'mechops.forbidden' }, { status: 403 },
    )));

    renderAlerts();
    await openDetail();

    expect(await screen.findByText('无权查看')).toBeInTheDocument();
    expect(screen.getByText('无权限访问该资源，请联系管理员')).toBeInTheDocument();
    // 无权限 ≠ 无根因：不能退化成「无根因候选」或「加载失败」。
    expect(screen.queryByText('无根因候选')).not.toBeInTheDocument();
    expect(screen.queryByText(/根因取数失败/)).not.toBeInTheDocument();
    // 事件链不受影响。
    expect(await screen.findByText('温度超限触发')).toBeInTheDocument();
  });
});
