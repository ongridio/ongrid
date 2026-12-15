// 现场端（H5）验收 —— T-24。
//
// 断言落在"现场技师看到什么"和"服务端被调了几次"上，不碰 className：
//   1. code 换 session 在 StrictMode 下只发一次（否则第二个请求必然 40029）；
//   2. 换成功后 code 从地址栏消失（否则刷新即失效）；
//   3. device_unbound 给的是"找调度确认"，不是裸 403；
//   4. 设备卡把编码/名称/状态念出来。

import { StrictMode } from 'react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { act } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import H5DeviceCard from './H5DeviceCard';
import H5Entry, { extractScannedCode } from './H5Entry';
import H5Gate from './H5Gate';
import { FieldSessionProvider, H5Shell } from './H5Shell';
import H5Report, { offlineReportPayload } from './H5Report';
import { H5_DEVICE_CACHE_TTL_MS, saveH5Device } from './h5DeviceCache';
import { enqueueReport, loadQueue, loadSyncConflicts } from '@/lib/offlineQueue';

const SESSION_URL = '/api/v1/mechops/h5/session';
const DEVICE_URL = '/api/v1/mechops/h5/devices/:code';

const device = {
  id: 12,
  resource_code: 'HF-RSU-001',
  name: '合福 K12 上行 RSU',
  resource_type: 'network_device',
  subtype: 'rsu',
  site_code: 'HF-K12',
  section_code: 'G3',
  stake_number: 'K12+300',
  status: 'online',
  reachability: 'reachable',
  health: 'good',
  lifecycle_state: 'in_service',
  vendor: '华为',
  model: 'RSU-6200',
  serial_no: 'SN-0001',
  ip: '10.7.30.11',
  owner_team: '合肥机电所',
  last_seen_at: '2026-12-11T09:30:00+08:00',
};

beforeEach(() => {
  // H5Gate 直接读 window.location，测试靠 pushState 造出「从企微带 code 回来」的现场。
  window.history.pushState({}, '', '/mechops/h5');
  // 设备卡的离线缓存是跨用例的全局状态：不清的话，"断网该报错"的用例会读到
  // 上一个用例存下的快照，断言就变成"缓存生效"而不是"网络失败"。
  localStorage.clear();
});

describe('H5Gate', () => {
  it('code 换 session 在 StrictMode 下只发一次，并把 code 从地址栏清掉', async () => {
    let calls = 0;
    server.use(
      http.post(SESSION_URL, async () => {
        calls += 1;
        return HttpResponse.json({ user_name: '张三', worker_no: 'W-1001', expires_in: 28800 });
      })
    );
    window.history.pushState({}, '', '/mechops/h5?code=once-only');

    render(
      <StrictMode>
        <MemoryRouter initialEntries={['/mechops/h5']}>
          <Routes>
            <Route path="/mechops/h5" element={<H5Gate />}>
              <Route index element={<div>entry</div>} />
            </Route>
          </Routes>
        </MemoryRouter>
      </StrictMode>
    );

    await waitFor(() => expect(screen.getByTestId('h5-worker-no')).toHaveTextContent('W-1001'));
    expect(calls).toBe(1);
    expect(window.location.search).not.toContain('code=');
  });

  it('企微账号没有平台映射时给出可操作的提示，而不是空白页', async () => {
    server.use(
      http.post(SESSION_URL, () =>
        HttpResponse.json({ error: 'forbidden: no platform account', code: 'mechops.forbidden' }, { status: 403 })
      )
    );
    window.history.pushState({}, '', '/mechops/h5?code=unmapped');

    render(
      <MemoryRouter initialEntries={['/mechops/h5']}>
        <Routes>
          <Route path="/mechops/h5" element={<H5Gate />}>
            <Route index element={<div>entry</div>} />
          </Route>
        </Routes>
      </MemoryRouter>
    );

    expect(await screen.findByRole('alert')).toHaveTextContent(/开通|provision/i);
  });
});

describe('H5Entry', () => {
  const ME_URL = '/api/v1/mechops/h5/me';

  const mePayload = (todos: Record<string, unknown>) => ({
    user_id: 1007,
    user_name: '张三',
    worker_no: 'W-1001',
    role: 'mechops_field',
    roles: { S01: 'mechops_field' },
    field_scope: true,
    permissions: ['mechops:h5:use'],
    can: { report: true, fill_result: true, inspect: true, issue_parts: true },
    todos,
  });

  beforeEach(() => {
    // 入口页会读一次 /h5/me（待办合计）。不给 handler 就是 unhandled request。
    server.use(http.get(ME_URL, () => HttpResponse.json(mePayload({
      open_orders: 3, runnable_plans: 2, running_runs: 1,
    }))));
  });

  it('输入设备编码后进入设备卡路由', async () => {
    render(
      <MemoryRouter initialEntries={['/mechops/h5']}>
        <Routes>
          <Route path="/mechops/h5" element={<H5Entry />} />
          <Route path="/mechops/h5/devices/:code" element={<div>device-page</div>} />
        </Routes>
      </MemoryRouter>
    );

    await userEvent.type(screen.getByLabelText(/设备编码|Device code/), 'HF-RSU-001');
    await userEvent.click(screen.getByRole('button', { name: /查看设备|Open device/ }));

    expect(await screen.findByText('device-page')).toBeInTheDocument();
  });

  it('扫码结果既接受纯编码，也从链接里取出编码', () => {
    expect(extractScannedCode('HF-RSU-001')).toBe('HF-RSU-001');
    expect(extractScannedCode('https://ops.example.com/mechops/h5/devices/HF-RSU-002')).toBe('HF-RSU-002');
    expect(extractScannedCode('https://ops.example.com/s?code=HF-RSU-003')).toBe('HF-RSU-003');
    expect(extractScannedCode('   ')).toBe('');
  });
});

describe('H5DeviceCard', () => {
  const renderCard = (code = 'HF-RSU-001') =>
    render(
      <MemoryRouter initialEntries={[`/mechops/h5/devices/${code}`]}>
        <Routes>
          <Route path="/mechops/h5/devices/:code" element={<H5DeviceCard />} />
        </Routes>
      </MemoryRouter>
    );

  it('渲染设备身份与位置', async () => {
    server.use(http.get(DEVICE_URL, () => HttpResponse.json(device)));
    renderCard();

    expect(await screen.findByText('合福 K12 上行 RSU')).toBeInTheDocument();
    expect(screen.getByTestId('h5-device-code')).toHaveTextContent('HF-RSU-001');
    expect(screen.getByText('K12+300')).toBeInTheDocument();
    expect(screen.getByText(/华为 · RSU-6200/)).toBeInTheDocument();
  });

  it('渲染所属 FA / 最近 3 单 / 相关知识 / 下一步建议（DT-C2-07）', async () => {
    server.use(http.get(DEVICE_URL, () => HttpResponse.json({
      ...device,
      fa: { id: 11, fa_code: 'FA-RSU-1', fa_type: 'rsu_link', state: 'degraded', criticality_weight: 4, section_code: 'G3' },
      recent_orders: [
        { id: 3, order_no: 'MO-3', title: '最新一单', status: 'processing', created_at: '2026-12-15T08:00:00+08:00' },
        { id: 2, order_no: 'MO-2', title: '第二单', status: 'closed', created_at: '2026-12-14T08:00:00+08:00' },
        { id: 1, order_no: 'MO-1', title: '第三单', status: 'resolved', created_at: '2026-12-13T08:00:00+08:00' },
      ],
      knowledge: [
        { entry_code: 'KB-1', title: 'RSU 链路排查', fault_code: 'rsu_link' },
      ],
      next_actions: ['已有在途工单 MO-3（processing）：先跟进该单，避免重复报修'],
    })));
    renderCard();

    const fa = await screen.findByTestId('h5-device-fa');
    expect(fa).toHaveTextContent('FA-RSU-1');
    expect(screen.getByTestId('h5-device-orders')).toHaveTextContent('MO-3');
    expect(screen.getByTestId('h5-device-orders')).toHaveTextContent('MO-2');
    expect(screen.getByTestId('h5-device-orders')).toHaveTextContent('MO-1');
    expect(screen.getByTestId('h5-device-knowledge')).toHaveTextContent('RSU 链路排查');
    expect(screen.getByTestId('h5-device-next-actions')).toHaveTextContent('先跟进该单');
  });

  it('四段内容为空时给出明确空态而不是留白', async () => {
    server.use(http.get(DEVICE_URL, () => HttpResponse.json({ ...device, fa: null, recent_orders: [], knowledge: [], next_actions: [] })));
    renderCard();
    expect(await screen.findByTestId('h5-device-fa')).toHaveTextContent(/未归属/);
    expect(screen.getByTestId('h5-device-orders')).toHaveTextContent(/暂无相关工单/);
    expect(screen.getByTestId('h5-device-knowledge')).toHaveTextContent(/暂无相关知识条目/);
    expect(screen.getByTestId('h5-device-next-actions')).toHaveTextContent(/暂无建议/);
  });

  it('device_unbound 引导找调度，且不给"重试"（重试也不会变）', async () => {
    server.use(
      http.get(DEVICE_URL, () =>
        HttpResponse.json(
          { error: 'conflict: device_unbound: HF-RSU-009 is not in the ledger', code: 'mechops.conflict' },
          { status: 409 }
        )
      )
    );
    renderCard('HF-RSU-009');

    expect(await screen.findByText(/无法打开这台设备|cannot be opened/)).toBeInTheDocument();
    expect(screen.getByText(/调度|dispatcher/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /重试|Retry/ })).toBeNull();
  });

  it('网络失败可以重试', async () => {
    let calls = 0;
    server.use(
      http.get(DEVICE_URL, () => {
        calls += 1;
        return calls === 1 ? HttpResponse.error() : HttpResponse.json(device);
      })
    );
    renderCard();

    expect(await screen.findByText(/连不上服务器|Cannot reach the server/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: /重试|Retry/ }));
    expect(await screen.findByText('合福 K12 上行 RSU')).toBeInTheDocument();
  });
});

// T-26 现场报修：预检提示 + 最少两次交互提交。
describe('H5Report', () => {
  const PREVIEW_URL = '/api/v1/mechops/h5/reports/preview';
  const REPORT_URL = '/api/v1/mechops/h5/reports';

  const renderReport = (code = 'HF-RSU-001') =>
    render(
      <MemoryRouter initialEntries={[`/mechops/h5/devices/${code}/report`]}>
        <Routes>
          <Route path="/mechops/h5/devices/:code/report" element={<H5Report />} />
          <Route path="/mechops/h5/devices/:code" element={<div>device-page</div>} />
        </Routes>
      </MemoryRouter>
    );

  it('打开报修页就提示同组设备的在途单', async () => {
    server.use(
      http.get(PREVIEW_URL, () =>
        HttpResponse.json({
          resource_code: 'HF-RSU-001',
          device_name: '合福 K12 上行 RSU',
          existing_orders: [
            { id: 1, order_no: 'MO-EXIST', title: '先前报修', status: 'processing', created_at: '2026-12-12T06:00:00Z' },
          ],
        })
      )
    );
    renderReport();

    const box = await screen.findByTestId('h5-existing-orders');
    expect(box).toHaveTextContent('MO-EXIST');
    expect(box).toHaveTextContent(/1 条在途单|1 open order/);
  });

  it('选一个故障类型再提交，就能拿到单号（两次交互）', async () => {
    server.use(
      http.get(PREVIEW_URL, () =>
        HttpResponse.json({ resource_code: 'HF-RSU-001', device_name: '合福 K12 上行 RSU', existing_orders: [] })
      ),
      http.post(REPORT_URL, async ({ request }) => {
        const body = (await request.json()) as { resource_code: string; fault_type: string; client_reported_at?: string };
        expect(body.resource_code).toBe('HF-RSU-001');
        expect(body.fault_type).toBe('camera');
        // 在线首提**不传** client_reported_at（FR-804 的"原时间戳"只对补传有意义）：
        // 服务端此刻收到的就是现场此刻报的，多传一个客户端时钟只会引入时钟偏差。
        expect(body.client_reported_at).toBeUndefined();
        return HttpResponse.json(
          {
            order: {
              id: 9, order_no: 'MO202612120800001', title: '报修', status: 'pending',
              created_at: '2026-12-12T08:00:00Z', level_code: 'P3', primary_resource_id: 12,
            },
            existing_orders: [],
          },
          { status: 201 }
        );
      })
    );
    renderReport();

    await userEvent.click(await screen.findByRole('button', { name: /视频/ }));
    await userEvent.click(screen.getByRole('button', { name: /提交报修|Submit/ }));

    expect(await screen.findByTestId('h5-report-order-no')).toHaveTextContent('MO202612120800001');
  });

  it('设备不在可见范围时给出可操作提示，而不是空白表单', async () => {
    server.use(
      http.get(PREVIEW_URL, () =>
        HttpResponse.json(
          { error: 'conflict: device_unbound: HF-RSU-009 is not in the ledger', code: 'mechops.conflict' },
          { status: 409 }
        )
      )
    );
    renderReport('HF-RSU-009');

    expect(await screen.findByRole('alert')).toHaveTextContent(/调度|dispatcher/);
  });
});

// T-25 验收「离线读 7 天缓存」。四条边界都要钉住：
// 有缓存能用、过期不能用、被别人拒绝时不能用、离线时不给报修入口。
describe('H5DeviceCard offline cache', () => {
  const CACHE_KEY = 'ongrid.h5.device.HF-RSU-001';

  const renderCard = (code = 'HF-RSU-001') =>
    render(
      <MemoryRouter initialEntries={[`/mechops/h5/devices/${code}`]}>
        <Routes>
          <Route path="/mechops/h5/devices/:code" element={<H5DeviceCard />} />
        </Routes>
      </MemoryRouter>
    );

  beforeEach(() => {
    // 缓存是跨用例的全局状态，不清会让"没有缓存"的用例读到上一个用例存下的卡。
    localStorage.removeItem(CACHE_KEY);
  });

  it('断网时用 7 天内的缓存，并标明这是离线数据', async () => {
    saveH5Device(device as Parameters<typeof saveH5Device>[0]);
    server.use(http.get(DEVICE_URL, () => HttpResponse.error()));
    renderCard();

    expect(await screen.findByTestId('h5-offline-banner')).toHaveTextContent(/离线|Offline/);
    expect(screen.getByTestId('h5-device-code')).toHaveTextContent('HF-RSU-001');
    // 离线不能报修：写操作缓存不了，给一个点了必然失败的按钮比不给更糟。
    expect(screen.getByRole('button', { name: /离线中|Offline/ })).toBeDisabled();
  });

  it('缓存超过 7 天就不再拿出来用', async () => {
    localStorage.setItem(
      CACHE_KEY,
      JSON.stringify({ savedAt: Date.now() - H5_DEVICE_CACHE_TTL_MS - 60_000, device })
    );
    server.use(http.get(DEVICE_URL, () => HttpResponse.error()));
    renderCard();

    expect(await screen.findByText(/连不上服务器|Cannot reach the server/)).toBeInTheDocument();
    expect(screen.queryByTestId('h5-offline-banner')).toBeNull();
  });

  // 服务端明确拒绝（403/409）时绝不能拿缓存顶上 —— 那不是离线能力，是用旧
  // 数据绕过一次授权判断。
  it('被服务端拒绝时不回落到缓存', async () => {
    saveH5Device(device as Parameters<typeof saveH5Device>[0]);
    server.use(
      http.get(DEVICE_URL, () =>
        HttpResponse.json({ error: 'conflict: device_unbound', code: 'mechops.conflict' }, { status: 409 })
      )
    );
    renderCard();

    expect(await screen.findByText(/无法打开这台设备|cannot be opened/)).toBeInTheDocument();
    expect(screen.queryByTestId('h5-offline-banner')).toBeNull();
  });
});

// T-27：断网时先落本地队列，不能让人在隧道里干等。
describe('H5Report offline queue', () => {
  const PREVIEW_URL = '/api/v1/mechops/h5/reports/preview';
  const REPORT_URL = '/api/v1/mechops/h5/reports';

  it('saves the report locally when the network is down and says it will not duplicate', async () => {
    localStorage.removeItem('ongrid.h5.reportQueue');
    server.use(
      http.get(PREVIEW_URL, () =>
        HttpResponse.json({ resource_code: 'HF-RSU-001', device_name: '合福 K12 上行 RSU', existing_orders: [] })
      ),
      http.post(REPORT_URL, () => HttpResponse.error())
    );

    render(
      <MemoryRouter initialEntries={['/mechops/h5/devices/HF-RSU-001/report']}>
        <Routes>
          <Route path="/mechops/h5/devices/:code/report" element={<H5Report />} />
          <Route path="/mechops/h5/devices/:code" element={<div>device-page</div>} />
        </Routes>
      </MemoryRouter>
    );

    await userEvent.click(await screen.findByRole('button', { name: /视频/ }));
    await userEvent.click(screen.getByRole('button', { name: /提交报修|Submit/ }));

    expect(await screen.findByText(/已离线保存/)).toBeInTheDocument();
    const queued = await loadQueue();
    expect(queued).toHaveLength(1);
    expect(queued[0].resource_code).toBe('HF-RSU-001');
    expect(queued[0].fault_type).toBe('camera');
    // 幂等键必须随队列入库：补传时后端靠它去重。
    expect(queued[0].client_op_id).toBeTruthy();
  });

  // FR-804「补传按原时间戳」：补传时必须把**入队那一刻**交给服务端，否则一张
  // 6 小时前在隧道里报的单会被记成"刚报的"，而 fault_started_at 是 MTTR /
  // downtime_minutes 的分子起点 —— MTTR 会被系统性低估。
  // DT-C2-06：批量端点优先 —— 前端补传走 POST /h5/sync 并把 queued_at 作为
  // 该条的时间戳交给服务端（服务端映射到 client_reported_at / fault_started_at）。
  it('flushes through /h5/sync with the original queued_at (batch path)', async () => {
    localStorage.removeItem('ongrid.h5.reportQueue');
    const queuedAt = Date.now() - 5 * 3600 * 1000;
    await enqueueReport(
      {
        client_op_id: 'op-offline-0001',
        resource_code: 'HF-RSU-001',
        fault_type: 'power',
        description: '隧道内无信号时报的',
      },
      queuedAt,
    );

    let syncedBody: { items?: Array<Record<string, unknown>> } | null = null;
    server.use(
      http.get(PREVIEW_URL, () =>
        HttpResponse.json({ resource_code: 'HF-RSU-001', device_name: '合福 K12 上行 RSU', existing_orders: [] })
      ),
      http.post('/api/v1/mechops/h5/sync', async ({ request }) => {
        syncedBody = (await request.json()) as { items?: Array<Record<string, unknown>> };
        return HttpResponse.json({
          results: [{ client_op_id: 'op-offline-0001', kind: 'report', state: 'created', order_id: 9 }],
          synced: 1,
          duplicated: 0,
          failed: 0,
        });
      }),
    );

    render(
      <MemoryRouter initialEntries={['/mechops/h5/devices/HF-RSU-001/report']}>
        <Routes>
          <Route path="/mechops/h5/devices/:code/report" element={<H5Report />} />
          <Route path="/mechops/h5/devices/:code" element={<div>device-page</div>} />
        </Routes>
      </MemoryRouter>
    );

    // 进页面就会补传一次（useEffect 首跑），不需要点任何按钮。
    await waitFor(() => expect(syncedBody).not.toBeNull());
    const sent = syncedBody!.items![0];
    expect(sent.kind).toBe('report');
    expect(sent.queued_at).toBe(new Date(queuedAt).toISOString());
    expect(sent.client_op_id).toBe('op-offline-0001');
    expect(sent.fault_type).toBe('power');
    // 补传成功 → 该条从队列移除（不然下次进页面又补一遍）。
    await waitFor(async () => expect(await loadQueue()).toHaveLength(0));
  });

  it('falls back to per-item POST /h5/reports when /h5/sync is unavailable', async () => {
    localStorage.removeItem('ongrid.h5.reportQueue');
    const queuedAt = Date.now() - 3 * 3600 * 1000;
    await enqueueReport(
      {
        client_op_id: 'op-offline-fallback',
        resource_code: 'HF-RSU-001',
        fault_type: 'power',
        description: '旧服务端没有批量端点时的降级',
      },
      queuedAt,
    );

    let posted: Record<string, unknown> | null = null;
    server.use(
      http.get(PREVIEW_URL, () =>
        HttpResponse.json({ resource_code: 'HF-RSU-001', device_name: '合福 K12 上行 RSU', existing_orders: [] })
      ),
      http.post('/api/v1/mechops/h5/sync', () =>
        HttpResponse.json({ error: 'not found', code: 'mechops.not_found' }, { status: 404 })
      ),
      http.post(REPORT_URL, async ({ request }) => {
        posted = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json(
          {
            order: {
              id: 9, order_no: 'MO-OFFLINE-1', title: '报修', status: 'pending',
              created_at: '2026-12-12T08:00:00Z', level_code: 'P3', primary_resource_id: 12,
            },
            existing_orders: [],
          },
          { status: 201 }
        );
      }),
    );

    render(
      <MemoryRouter initialEntries={['/mechops/h5/devices/HF-RSU-001/report']}>
        <Routes>
          <Route path="/mechops/h5/devices/:code/report" element={<H5Report />} />
          <Route path="/mechops/h5/devices/:code" element={<div>device-page</div>} />
        </Routes>
      </MemoryRouter>
    );

    await waitFor(() => expect(posted).not.toBeNull());
    expect(posted!.client_reported_at).toBe(new Date(queuedAt).toISOString());
    expect(posted!.client_op_id).toBe('op-offline-fallback');
    await waitFor(async () => expect(await loadQueue()).toHaveLength(0));
  });

  it('surfaces conflict receipts for manual confirmation instead of silently dropping', async () => {
    localStorage.removeItem('ongrid.h5.reportQueue');
    localStorage.removeItem('ongrid.h5.syncConflicts');
    await enqueueReport({
      client_op_id: 'op-conflict-1',
      resource_code: 'HF-RSU-001',
      fault_type: 'power',
      description: '冲突样例',
    });
    server.use(
      http.get(PREVIEW_URL, () =>
        HttpResponse.json({ resource_code: 'HF-RSU-001', device_name: '合福 K12 上行 RSU', existing_orders: [] })
      ),
      http.post('/api/v1/mechops/h5/sync', () =>
        HttpResponse.json({
          results: [{
            client_op_id: 'op-conflict-1', kind: 'report', state: 'conflict',
            code: 'mechops.conflict', reason: 'resource is no longer visible',
          }],
          synced: 0, duplicated: 0, failed: 1,
        })
      ),
    );

    render(
      <MemoryRouter initialEntries={['/mechops/h5/devices/HF-RSU-001/report']}>
        <Routes>
          <Route path="/mechops/h5/devices/:code/report" element={<H5Report />} />
          <Route path="/mechops/h5/devices/:code" element={<div>device-page</div>} />
        </Routes>
      </MemoryRouter>
    );

    const panel = await screen.findByTestId('h5-sync-conflicts');
    expect(panel).toHaveTextContent(/已被他人更新，请确认/);
    expect(panel).toHaveTextContent('resource is no longer visible');
    // 自动队列已移除该条，避免每次进页面无限冲突。
    expect(await loadQueue()).toHaveLength(0);
    expect(await loadSyncConflicts()).toHaveLength(1);
    await userEvent.click(screen.getByRole('button', { name: /我已知晓/ }));
    await waitFor(async () => expect(await loadSyncConflicts()).toHaveLength(0));
    expect(screen.queryByTestId('h5-sync-conflicts')).toBeNull();
  });

  it('drops client_reported_at instead of throwing when queued_at is unusable', async () => {
    // 时间戳不可解析时（手改过 localStorage、或值超出 Date 范围）：整个字段不传，
    // 服务端退回 now。**不能抛**：new Date(x).toISOString() 抛的 RangeError 会被
    // flushReports 判成"不可重试"，一条坏数据就会把整条队列卡死。
    // （走不到页面路径的原因：loadQueue 的 TTL 过滤已经用 NaN 比较把 queued_at
    //  非数字的条目丢掉了，所以要直接钉这个纯函数。）
    const bad = offlineReportPayload({
      client_op_id: 'op-bad-1',
      resource_code: 'HF-RSU-001',
      fault_type: 'power',
      description: '坏时间戳',
      queued_at: Number.NaN,
    });
    expect('client_reported_at' in bad).toBe(false);
    expect(bad.client_op_id).toBe('op-bad-1');

    // 正常时间戳：epoch 毫秒 → RFC3339（后端 time.Parse 的口径）。
    const at = Date.parse('2026-12-12T02:00:00.000Z');
    const ok = offlineReportPayload({
      client_op_id: 'op-ok-1',
      resource_code: 'HF-RSU-001',
      fault_type: 'power',
      description: '正常',
      queued_at: at,
    });
    expect(ok.client_reported_at).toBe('2026-12-12T02:00:00.000Z');
  });
});

// ---------------------------------------------------------------------------
// §2.4.2「我有几件事要办」：GET /h5/me 的 todos
//
// 三个字段服务端给的是 *int —— **null 是"不知道"，0 是"没有"**。所以 null 只能
// 被跳过，不能被当成 0 加进去（那会把"查不到在办工单"显示成「待办 0 件」= 你没活
// 干）；三个全 null 时整行不渲染。整条端点挂了也不能阻塞首页：现场要扫码/手输码。
// ---------------------------------------------------------------------------
describe('H5Entry todos from /h5/me', () => {
  const ME_URL = '/api/v1/mechops/h5/me';

  const renderEntry = () =>
    render(
      <MemoryRouter initialEntries={['/mechops/h5']}>
        <Routes>
          <Route path="/mechops/h5" element={<H5Entry />} />
          <Route path="/mechops/h5/devices/:code" element={<div>device-page</div>} />
        </Routes>
      </MemoryRouter>,
    );

  const me = (todos: Record<string, unknown>) => ({
    user_id: 1007, user_name: '张三', worker_no: 'W-1001', role: 'mechops_field',
    roles: { S01: 'mechops_field' }, field_scope: true,
    permissions: ['mechops:h5:use'], can: { report: true, fill_result: true, inspect: true, issue_parts: true },
    todos,
  });

  it('adds the three todo counters up into 待办 N 件', async () => {
    server.use(http.get(ME_URL, () => HttpResponse.json(me({
      open_orders: 3, runnable_plans: 2, running_runs: 1,
    }))));

    renderEntry();

    expect(await screen.findByTestId('h5-todos')).toHaveTextContent('待办 6 件');
  });

  it('counts only the fields the server actually reported', async () => {
    // open_orders 是 null（那个数据源没装配）→ 只有巡检那两项进合计。
    server.use(http.get(ME_URL, () => HttpResponse.json(me({
      open_orders: null, runnable_plans: 2, running_runs: null,
    }))));

    renderEntry();

    expect(await screen.findByTestId('h5-todos')).toHaveTextContent('待办 2 件');
  });

  it('renders no todo line at all when every counter is null', async () => {
    server.use(http.get(ME_URL, () => HttpResponse.json(me({
      open_orders: null, runnable_plans: null, running_runs: null,
    }))));

    renderEntry();

    // 「待办 0 件」会是假话，所以宁可不显示。
    expect(screen.queryByTestId('h5-todos')).toBeNull();
    expect(screen.queryByText(/待办/)).toBeNull();
    // 入口本身照常可用。
    expect(screen.getByLabelText(/设备编码|Device code/)).toBeInTheDocument();
  });

  it('keeps the entry usable when /h5/me fails', async () => {
    server.use(http.get(ME_URL, () => new HttpResponse('boom', { status: 500 })));

    renderEntry();

    await userEvent.type(screen.getByLabelText(/设备编码|Device code/), 'HF-RSU-001');
    await userEvent.click(screen.getByRole('button', { name: /查看设备|Open device/ }));
    expect(await screen.findByText('device-page')).toBeInTheDocument();
    expect(screen.queryByTestId('h5-todos')).toBeNull();
  });
});

// ---------------------------------------------------------------------------
// §2.4.7 / FR-805：覆盖层水印 = 工号 + 时间（HH:mm）
//
// 只有工号的截图回答不了"什么时候拍的"。页头仍只显示工号（h5-worker-no）——
// 时间只在水印上。
// ---------------------------------------------------------------------------
describe('H5Shell watermark with time', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('stamps the worker number and HH:mm on the overlay watermark', () => {
    vi.useFakeTimers({ now: new Date('2026-12-20T09:05:00'), toFake: ['Date'] });

    render(
      <FieldSessionProvider workerNo="W-1001">
        <H5Shell>
          <div>body</div>
        </H5Shell>
      </FieldSessionProvider>,
    );

    expect(screen.getByTestId('h5-watermark')).toHaveTextContent(/W-1001 \d{2}:\d{2}/);
    expect(screen.getByTestId('h5-watermark')).toHaveTextContent('W-1001 09:05');
    // 页头只有工号，没有时间。
    expect(screen.getByTestId('h5-worker-no')).toHaveTextContent(/^W-1001$/);
  });

  it('refreshes the watermark minute every 60 seconds', () => {
    vi.useFakeTimers({
      now: new Date('2026-12-20T09:05:00'),
      toFake: ['Date', 'setInterval', 'clearInterval'],
    });

    render(
      <FieldSessionProvider workerNo="W-1001">
        <H5Shell>
          <div>body</div>
        </H5Shell>
      </FieldSessionProvider>,
    );

    expect(screen.getByTestId('h5-watermark')).toHaveTextContent('W-1001 09:05');

    // advanceTimersByTime 同时推进被 fake 的 Date，所以走完 60s 时钟就是 09:06。
    act(() => { vi.advanceTimersByTime(60_000); });

    // 分钟位跟上来了：水印不是"打开那一刻"的死文本。
    expect(screen.getByTestId('h5-watermark')).toHaveTextContent('W-1001 09:06');
  });

  it('includes the terminal identifier in the watermark (DT-C-07)', () => {
    vi.useFakeTimers({ now: new Date('2026-12-20T09:05:00'), toFake: ['Date'] });
    localStorage.clear();
    render(
      <FieldSessionProvider workerNo="W-1001">
        <H5Shell>
          <div>body</div>
        </H5Shell>
      </FieldSessionProvider>,
    );
    const wm = screen.getByTestId('h5-watermark');
    expect(wm).toHaveTextContent('W-1001 09:05');
    // 追加了终端短标识（8 位）
    expect(wm.textContent ?? '').toMatch(/W-1001 09:05 [A-Za-z0-9-]{8}/);
  });

  it('shows a privacy mask when the page goes to background and records PrintScreen', async () => {
    let reported: Record<string, unknown> | null = null;
    server.use(
      http.post('/api/v1/mechops/h5/security-events', async ({ request }) => {
        reported = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json({ ok: true, event: String(reported.event), device_id: String(reported.device_id ?? '') });
      }),
    );
    render(
      <FieldSessionProvider workerNo="W-1001">
        <H5Shell>
          <div>body</div>
        </H5Shell>
      </FieldSessionProvider>,
    );
    const original = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    Object.defineProperty(document, 'visibilityState', { value: 'hidden', configurable: true });
    act(() => { document.dispatchEvent(new Event('visibilitychange')); });
    expect(await screen.findByTestId('h5-privacy-mask')).toBeInTheDocument();
    Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
    act(() => { document.dispatchEvent(new Event('visibilitychange')); });
    expect(screen.queryByTestId('h5-privacy-mask')).toBeNull();
    if (original) Object.defineProperty(document, 'visibilityState', original);

    act(() => { document.dispatchEvent(new KeyboardEvent('keydown', { key: 'PrintScreen', code: 'PrintScreen', bubbles: true })); });
    expect(await screen.findByTestId('h5-security-notice')).toHaveTextContent(/截屏行为/);
    expect(reported).not.toBeNull();
    expect(reported!.event).toBe('screenshot_key');
  });

  it('renders no watermark without a worker number (existing behaviour kept)', () => {
    render(
      <FieldSessionProvider workerNo="">
        <H5Shell>
          <div>body</div>
        </H5Shell>
      </FieldSessionProvider>,
    );

    expect(screen.queryByTestId('h5-watermark')).toBeNull();
    expect(screen.queryByTestId('h5-worker-no')).toBeNull();
  });
});
