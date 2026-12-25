import { fireEvent } from '@testing-library/react';
import { http, HttpResponse } from 'msw';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { server } from '@/test/msw-server';
import { setLocale } from '@/i18n/locale';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsKnowledge from './Knowledge';
import MeChopsPerformance from './Performance';
import MeChopsReports from './Reports';
import { MechopsPageGuard } from './PageGuard';

// ---------------------------------------------------------------------------
// T-54 前端三页（知识 / 绩效 / 报表）：独立验证补测（review）
//
// 为什么不改 Knowledge.test.tsx / Performance.test.tsx / Reports.test.tsx：
// 那 17 条是实现者自己写的证据。验证者只在旁边补**它们区分不了**的地方 ——
// 每一条都对着一个能静默通过的变异：
//
//  ① 引用落点：T-45 的用例只断言"落到带 ?code= 的详情"。把详情里四个锚点
//     `id` 改名（symptom→kb-symptom），T-45 四条照样全绿，而线上"点引用"只会
//     停在页首 —— 引用 URL 就是 `?code=...#cause`，id 是那条 URL 的另一半。
//  ② 五维矩阵的 0 分母：只断言"90.00% 有出现"的用例，对
//     `bpText(null) → '0.00%'` 这个变异是瞎的（0% 与"没有样本"是两件事）。
//  ③ 「五维合计一致」角标：只有"一致"那一侧的夹具，钉不住 `totalsAgree`
//     真的在算 —— 把函数体换成 `return true` 也照样绿。这里给一组**不一致**
//     的合计，角标必须翻面。
//  ④ 审核弹窗的 ≥5 字门槛**驳回侧**：实现者的用例只走"通过并发布"。只在
//     approve 上守 `tooShort`，驳回照样会把 2 字意见发出去。
//  ⑤ 手动触发专项的 **366 天窗口**：实现者的用例只测了"起止倒挂"。把
//     MAX_WINDOW_DAYS 那段删掉，那条用例照样绿，而用户会等一个必然 400 的请求。
//  ⑥ 重发的 **ad_hoc 无排期**分支：实现者的用例里被挡住的那两条分别是
//     "生成失败"和"到上限"，`schedule_id == null` 这条分支没被走过 ——
//     删掉它只是多画一个点了必 400 的"重发"按钮。
//  ⑦ V 的 403：实现者断言了整页文案。这里再钉一次"页面正文一次都不挂载"，
//     因为把 403 换成"暂无数据"正是最省事的错误改法。
// ---------------------------------------------------------------------------

const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

function mechopsMenu(path: string, objAct: string, canRead: boolean) {
  return { key: path.replace('/mechops/', ''), path, obj_act: objAct, can_read: canRead, can_write: canRead };
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
  clearMechopsPermissions();
  useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
  server.use(
    http.get('/api/v1/chat/sessions', () => HttpResponse.json({ items: [], total: 0 })),
    http.get('/api/v1/system-settings', () => HttpResponse.json({ items: [], total: 0 })),
  );
});

afterEach(() => act(() => setLocale('zh-CN')));

// ---------------------------------------------------------------------------
// ① 知识页：引用的落点是"锚点"，不只是"?code="
// ---------------------------------------------------------------------------

describe('T-54 知识页：引用可点击的落点', () => {
  const SEARCH_URL = '/api/v1/mechops/knowledge/search';
  const HITS_URL = '/api/v1/mechops/knowledge/entries/KB-202612-0007/hits';
  const ENTRY_URL = '/api/v1/mechops/knowledge/entries/KB-202612-0007';

  const searchResult = {
    retrieval_mode: 'vector',
    degraded: '',
    min_score: 0.62,
    refusal: { refused: false, reason: '', message: '' },
    answer: {
      mode: 'extractive',
      sections: [{ entry_code: 'KB-202612-0007', anchor: 'cause', heading: '原因判断', text: '栏杆机限位开关失效' }],
    },
    citations: [
      {
        entry_code: 'KB-202612-0007',
        title: '收费车道栏杆机不落杆',
        version: 3,
        anchor: 'cause',
        heading: '原因判断',
        snippet: '栏杆机限位开关失效',
        url: '/mechops/knowledge?code=KB-202612-0007#cause',
        weak: false,
      },
    ],
    took_ms: 41,
    total: 1,
  };

  const entryView = {
    entry_code: 'KB-202612-0007',
    title: '收费车道栏杆机不落杆',
    fault_code: 'E-LANE-BARRIER',
    fault_family: 'unreachable',
    resource_type: 'lane_barrier',
    symptom: '车辆通过后栏杆不落下',
    cause: '栏杆机限位开关失效',
    actions: ['断电复位栏杆机', '更换限位开关'],
    conditions: ['适用于直流栏杆机'],
    tags: ['栏杆机'],
    status: 'published',
    version: 3,
    self_reviewed: false,
    created_by: 1,
    created_by_name: '李管理员',
    reviewed_by: null,
    reviewed_by_name: '李管理员',
    reviewed_at: null,
    published_at: null,
    archived_at: null,
    archive_reason: '',
    source_order_id: null,
    hit_count: 0,
    adopt_count: 0,
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
    anchors: ['symptom', 'cause', 'actions', 'conditions'],
    index: { state: 'indexed', attempts: 1, error: '', indexed_at: null },
  };

  it('点开引用后详情里真的存在 symptom/cause/actions/conditions 四个锚点', async () => {
    server.use(
      http.get(PERMISSIONS_URL, () =>
        HttpResponse.json({
          doms: ['dom:G3'],
          objs: ['mechops:knowledge:list'],
          menu: [mechopsMenu('/mechops/knowledge', 'mechops:knowledge:list', true)],
          role: 'mechops_viewer',
          roles: {},
          mixed_roles: false,
        }),
      ),
      http.get(SEARCH_URL, () => HttpResponse.json(searchResult)),
      http.post(HITS_URL, () => HttpResponse.json({ hit_count: 1 })),
      http.get(ENTRY_URL, () => HttpResponse.json(entryView)),
    );

    render(
      <MemoryRouter>
        <MeChopsKnowledge />
      </MemoryRouter>,
    );

    await userEvent.type(screen.getByLabelText('检索词'), '栏杆机');
    await userEvent.click(screen.getByRole('button', { name: /检索/ }));
    await waitFor(() => expect(screen.getByText('收费车道栏杆机不落杆')).toBeInTheDocument());

    await userEvent.click(screen.getByText('收费车道栏杆机不落杆'));
    await waitFor(() => expect(screen.getByText('条目详情')).toBeInTheDocument());

    // 四个锚点必须逐个在位 —— 引用 URL 是 ?code=...#cause，id 少了那一段，
    // 点开只会停在页首。
    for (const id of ['symptom', 'cause', 'actions', 'conditions']) {
      expect(document.getElementById(id)).not.toBeNull();
    }
    // 而且锚点必须**包住那一段的正文**，不是散落在别处的一个空壳 id。
    const cause = document.getElementById('cause') as HTMLElement;
    expect(cause.textContent).toContain('原因判断');
    expect(cause.textContent).toContain('栏杆机限位开关失效');
    const actions = document.getElementById('actions') as HTMLElement;
    expect(actions.textContent).toContain('1. 断电复位栏杆机');
  });

  it('审核弹窗：2 字意见在"驳回"这条路上同样不发请求', async () => {
    let rejected = 0;
    server.use(
      http.get(PERMISSIONS_URL, () =>
        HttpResponse.json({
          doms: ['dom:G3'],
          objs: ['mechops:knowledge:list', 'mechops:knowledge:write'],
          menu: [mechopsMenu('/mechops/knowledge', 'mechops:knowledge:list', true)],
          role: 'mechops_admin',
          roles: {},
          mixed_roles: false,
        }),
      ),
      http.get('/api/v1/mechops/knowledge/entries', () =>
        HttpResponse.json({
          items: [{ ...entryView, status: 'draft', version: 1, anchors: [] }],
          total: 1,
        }),
      ),
      http.post('/api/v1/mechops/knowledge/entries/KB-202612-0007/publish', () => {
        rejected += 1;
        return HttpResponse.json({ ...entryView, status: 'draft', version: 1 });
      }),
    );

    render(
      <MemoryRouter>
        <MeChopsKnowledge />
      </MemoryRouter>,
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole('tab', { name: /条目/ }));
    await user.click(await screen.findByRole('button', { name: '审核' }));

    await user.type(await screen.findByLabelText(/审核意见/), '不行');
    await user.click(screen.getByRole('button', { name: '驳回' }));

    // 驳回与通过共用同一个门槛：2 字的意见不该变成一次审核动作。
    expect(await screen.findByText(/审核意见至少 5 字（现在 2 字）/)).toBeInTheDocument();
    expect(rejected).toBe(0);
  });
});

// ---------------------------------------------------------------------------
// ② 绩效五维：0 分母不是 0%，"合计一致"角标真的在算
// ---------------------------------------------------------------------------

describe('T-54 绩效五维：没有样本 ≠ 0%', () => {
  const PERF_URL = '/api/v1/mechops/performance';

  const DIMS: [string, string][] = [
    ['center', '中心'],
    ['team', '班组'],
    ['contractor', '外委'],
    ['supplier', '供应商'],
    ['manufacturer', '制造商'],
  ];

  const emptyMetrics = {
    received: 0,
    timeliness: { num: 0, den: 0, rate_bp: null },
    repair: { num: 0, den: 0, rate_bp: null },
    rework: { num: 0, den: 0, rate_bp: null },
    handle: { num: 0, den: 0, minutes: null },
    availability: { num: 0, den: 0, rate_bp: null, clipped: false },
  };

  const emptyAdditive = {
    received: 0, cancelled: 0, resolved: 0, sla_judgeable: 0, sla_met: 0,
    labeled: 0, rework_yes: 0, repair_minutes_sum: 0, avail_up_cnt: 0, avail_total_cnt: 0,
    cost_complete_n: 0, cost_complete_cent: 0, cost_closed_n: 0, cost_known_cent: 0,
  };

  function view(over: Record<string, unknown> = {}, dimPatch: (dim: string) => Record<string, unknown> = () => ({})) {
    return {
      period_key: '2026-11',
      period_from: '2026-11-01T00:00:00Z',
      period_to: '2026-12-01T00:00:00Z',
      scope_key: 'all',
      source: 'live',
      locked: false,
      locked_at: null,
      locked_by: null,
      as_of: '2026-12-01T00:00:00Z',
      cohort: { received: 0, cancelled: 0, effective: 0 },
      metrics: emptyMetrics,
      dimensions: DIMS.map(([dim, label]) => ({
        dim,
        label,
        buckets: [{ bucket: 'b1', label: 'G3', additive: emptyAdditive, metrics: emptyMetrics }],
        total: { additive: emptyAdditive, metrics: emptyMetrics },
        ...dimPatch(dim),
      })),
      labeled_ratio: { num: 0, den: 0, rate_bp: null },
      drift: { since: null, orders: 0, stale: false },
      availability_clipped: false,
      ...over,
    };
  }

  function renderPage() {
    return render(
      <MemoryRouter initialEntries={['/mechops/performance']}>
        <MeChopsPerformance />
      </MemoryRouter>,
    );
  }

  beforeEach(() => {
    server.use(
      http.get(PERMISSIONS_URL, () =>
        HttpResponse.json({
          doms: ['dom:G3'],
          objs: ['mechops:performance:list'],
          menu: [mechopsMenu('/mechops/performance', 'mechops:performance:list', true)],
          role: 'mechops_admin',
          roles: {},
          mixed_roles: false,
        }),
      ),
    );
  });

  it('0 分母渲染成「—」而不是 0.00%，且每维都有一行合计', async () => {
    server.use(http.get(PERF_URL, () => HttpResponse.json(view())));
    renderPage();

    await waitFor(() => expect(screen.getAllByText('合计')).toHaveLength(5));
    // KPI 卡 + 每张表的桶行与合计行都该是「—」。"0.00%" 一次都不许出现 ——
    // "拿不到样本"被画成"百分之零"是在给一个不存在的考核结果。
    expect(screen.getAllByText('—').length).toBeGreaterThanOrEqual(5);
    expect(screen.queryByText('0.00%')).not.toBeInTheDocument();
    // 没有已标注工单时返修率没有分母，这行话也要在（不是静默 0）。
    expect(screen.getByText(/窗口内没有标注，返修率无分母/)).toBeInTheDocument();
  });

  it('五个维度的合计不一致时，角标必须翻成「不一致」', async () => {
    server.use(
      http.get(PERF_URL, () =>
        HttpResponse.json(
          view({}, (dim) =>
            dim === 'team'
              ? {
                  total: {
                    additive: { ...emptyAdditive, received: 3 },
                    metrics: { ...emptyMetrics, received: 3 },
                  },
                }
              : {},
          ),
        ),
      ),
    );
    renderPage();

    expect(await screen.findByText('五维合计不一致')).toBeInTheDocument();
    expect(screen.queryByText('五维合计一致（五维之和 = 总量）')).not.toBeInTheDocument();
  });

  it('V（没有 performance:list）进这一页：整页 403，正文一行都不挂载', async () => {
    server.use(
      http.get(PERMISSIONS_URL, () =>
        HttpResponse.json({
          doms: ['dom:G3'],
          objs: ['mechops:orders:list'],
          menu: [mechopsMenu('/mechops/performance', 'mechops:performance:list', false)],
          role: 'mechops_viewer',
          roles: {},
          mixed_roles: false,
        }),
      ),
      http.get(PERF_URL, () => HttpResponse.json({ code: 'mechops.forbidden' }, { status: 403 })),
    );

    render(
      <MemoryRouter initialEntries={['/mechops/performance']}>
        <Routes>
          <Route element={<MechopsPageGuard />}>
            <Route path="/mechops/performance" element={<MeChopsPerformance />} />
          </Route>
        </Routes>
      </MemoryRouter>,
    );

    expect(await screen.findByText('没有这个页面的访问权限')).toBeInTheDocument();
    // 403 不是空态：这两句一句都不许出现（"暂无数据"是最省事的错误改法）。
    expect(screen.queryByText(/暂无/)).not.toBeInTheDocument();
    expect(screen.queryByText('五维矩阵')).not.toBeInTheDocument();
    expect(screen.queryByText('锁定该周期')).not.toBeInTheDocument();
  });
});

// ---------------------------------------------------------------------------
// ③ 周期报表：366 天窗口、ad_hoc 无排期、重发上限的边界
// ---------------------------------------------------------------------------

describe('T-54 周期报表：重发与窗口的三条边界', () => {
  const SCHEDULES_URL = '/api/v1/mechops/reports/schedules';
  const RUNS_URL = '/api/v1/mechops/reports/runs';

  const schedule = {
    id: 3, name: '机电运维日报', kind: 'daily', cron_spec: '0 8 * * *', timezone: 'Asia/Shanghai',
    scope_key: 'all', channel_ids: [1, 3], enabled: true,
    next_fire_at: '2026-12-15T00:00:00Z', last_fire_at: '2026-12-14T00:00:00Z',
    last_report_id: 'rpt-1', created_by: 1, created_at: '2026-12-01T00:00:00Z',
  };

  const run = (over: Record<string, unknown> = {}) => ({
    id: 41, report_type: 'daily', period_key: '2026-12-14',
    period_from: '2026-12-14T00:00:00Z', period_to: '2026-12-15T00:00:00Z',
    scope_key: 'all', schedule_id: 3, report_id: 'rpt-41', status: 'ready', error_msg: '',
    delivery_state: 'failed', delivery_json: '[]', redeliver_count: 0,
    generated_at: '2026-12-14T00:05:00Z', perf_locked: false, avail_clipped: false,
    created_by: 1, created_at: '2026-12-14T00:00:00Z',
    ...over,
  });

  function renderPage() {
    return render(
      <MemoryRouter initialEntries={['/mechops/reports']}>
        <MeChopsReports />
      </MemoryRouter>,
    );
  }

  beforeEach(() => {
    server.use(
      http.get(PERMISSIONS_URL, () =>
        HttpResponse.json({
          doms: ['dom:G3'],
          objs: ['mechops:performance:list'],
          menu: [mechopsMenu('/mechops/reports', 'mechops:performance:list', true)],
          role: 'mechops_admin',
          roles: {},
          mixed_roles: false,
        }),
      ),
      http.get(SCHEDULES_URL, () => HttpResponse.json({ items: [schedule], total: 1 })),
    );
  });

  it('手动触发专项：窗口超过 366 天在前端就挡住，一个请求都不发', async () => {
    const triggered: Record<string, unknown>[] = [];
    server.use(
      http.post(RUNS_URL, async ({ request }) => {
        triggered.push((await request.json()) as Record<string, unknown>);
        return HttpResponse.json(run({ id: 51, report_type: 'ad_hoc', schedule_id: undefined }));
      }),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: /手动触发专项/ }));

    // 2025-01-01 → 2026-12-01 ≈ 700 天：后端 CostSummaryMaxWindowDays 是 366。
    fireEvent.change(await screen.findByLabelText(/开始/), { target: { value: '2025-01-01T00:00' } });
    fireEvent.change(screen.getByLabelText(/结束/), { target: { value: '2026-12-01T00:00' } });
    await user.click(screen.getByRole('button', { name: '触发' }));

    expect(await screen.findByText('窗口最多 366 天')).toBeInTheDocument();
    expect(triggered).toHaveLength(0);

    // 收到 366 天以内才放行（这条同时证明上面不是"永远不发请求"的假绿）。
    fireEvent.change(screen.getByLabelText(/开始/), { target: { value: '2025-12-01T00:00' } });
    await user.click(screen.getByRole('button', { name: '触发' }));
    await waitFor(() => expect(triggered).toHaveLength(1));
  });

  it('ad_hoc 跑批没有排期 → 不给"重发"按钮，而是写出为什么', async () => {
    server.use(
      http.get(RUNS_URL, () =>
        HttpResponse.json({
          items: [
            // 专项：没有排期 ⇒ 没配过渠道 ⇒ 重发必被后端 400 挡掉。
            run({ id: 61, report_type: 'ad_hoc', schedule_id: undefined, report_id: 'rpt-61' }),
            // 对照：同状态但挂在排期上的那一条，必须给得出重发按钮。
            run({ id: 62, period_key: '2026-12-13', report_id: 'rpt-62' }),
          ],
          total: 2,
        }),
      ),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(await screen.findByRole('tab', { name: /跑批/ }));

    expect(await screen.findByText('专项跑批没有排期，因此没有配过渠道')).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: /重发/ })).toHaveLength(1);
  });

  it('重发上限 3：第 2 次还能重发，第 3 次到顶只给理由', async () => {
    server.use(
      http.get(RUNS_URL, () =>
        HttpResponse.json({
          items: [
            run({ id: 71, period_key: '2026-12-12', redeliver_count: 2 }),
            run({ id: 72, period_key: '2026-12-11', redeliver_count: 3 }),
          ],
          total: 2,
        }),
      ),
    );
    renderPage();

    const user = userEvent.setup();
    await user.click(await screen.findByRole('tab', { name: /跑批/ }));

    // 2/3 还有一次机会 —— 边界写成 `>= REDELIVER_MAX` 或 `> ` 都不能改变这个答案。
    expect(await screen.findByText('2/3')).toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: /重发/ })).toHaveLength(1);
    expect(screen.getByText('已重发 3 次，达到上限')).toBeInTheDocument();
    expect(screen.getByText('3/3')).toBeInTheDocument();
  });
});
