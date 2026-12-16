// r44 / P1-04 —— 告警页的深链落点（T06）。
//
// 四组断言（设计 §7.4）：
//
//	① `?resource_id=8` 时首请求**不含** status（全部状态，含历史）
//	② 无参数时仍带 `status=open`（回归：值班默认视图不变）
//	③ 点「清除筛选」后 URL 仍含 `resource_id`（设备筛选有自己的 chip ×）
//	④ `resource_id=8` 且 0 条 → 「该设备暂无告警记录」+ 返回台账链接
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { MemoryRouter } from 'react-router-dom';
import MeChopsAlerts from './Alerts';

const ALERTS_URL = '/api/v1/mechops/alerts';
const SITES_URL = '/api/v1/mechops/sites';
const LEVELS_URL = '/api/v1/mechops/alert-levels';
const RESOURCES_URL = '/api/v1/mechops/resources';

const incident = {
  id: 11, title: 'G3 摄像机离线', status: 'resolved', event_count: 3,
  last_fired_at: '2026-12-06T09:59:00Z', first_fired_at: '2026-12-06T09:00:00Z',
  dedupe_key: 'mechops:camera_offline:1', labels_json: '{"mechops_level":"P2","resource_id":"8"}',
};

function renderAt(url: string) {
  return render(
    <MemoryRouter initialEntries={[url]}>
      <MeChopsAlerts />
    </MemoryRouter>,
  );
}

function baseHandlers(calls: URLSearchParams[], items: unknown[] = [incident]) {
  return [
    http.get(SITES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(LEVELS_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(ALERTS_URL, ({ request }) => {
      calls.push(new URL(request.url).searchParams);
      return HttpResponse.json({ items, total: items.length });
    }),
  ];
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
});

describe('r44 alerts deep link from the ledger', () => {
  it('drops the default status filter when a resource_id is present', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...baseHandlers(calls));
    renderAt('/mechops/alerts?resource_id=8');

    // ① 首请求不带 status —— 否则"这台设备的历史告警"全被 open 过滤掉，
    //    读者会据此得出"这台设备从来没告过警"（错的）。
    await waitFor(() => expect(calls.length).toBeGreaterThan(0));
    expect(calls[0].get('resource_id')).toBe('8');
    expect(calls[0].get('status')).toBeNull();
    expect(await screen.findByText('G3 摄像机离线')).toBeInTheDocument();
  });

  it('still defaults to status=open without a resource_id (regression)', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...baseHandlers(calls));
    renderAt('/mechops/alerts');

    await waitFor(() => expect(calls.length).toBeGreaterThan(0));
    // ② 值班的默认视图没变：只看还没处理的。
    expect(calls[0].get('status')).toBe('open');
    expect(calls[0].get('resource_id')).toBeNull();
  });

  it('keeps resource_id when clearing the other filters', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...baseHandlers(calls));
    const user = userEvent.setup();
    renderAt('/mechops/alerts?resource_id=8');

    await screen.findByText('G3 摄像机离线');
    // 加一个级别筛选（此刻 narrowed 才为真，"清除筛选"才会出现）。
    await act(async () => { await user.click(screen.getByRole('combobox', { name: '级别' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: 'P2' })); });
    await waitFor(() => expect(calls.at(-1)?.get('level_code')).toBe('P2'));

    await act(async () => { await user.click(screen.getByRole('button', { name: '清除筛选' })); });
    await waitFor(() => expect(calls.at(-1)?.get('level_code')).toBeNull());
    // ③ 清除筛选不摘掉深链：`resource_id` 还在（它是"我在看这台设备"）。
    expect(calls.at(-1)?.get('resource_id')).toBe('8');
    // 而且 status 回到"这台设备的默认" = 不带（不是 open）。
    expect(calls.at(-1)?.get('status')).toBeNull();
    expect(screen.getByText(/仅看设备 #8/)).toBeInTheDocument();
  });

  it('hides 清除筛选 when resource_id is the only filter (a dead button otherwise)', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...baseHandlers(calls));
    renderAt('/mechops/alerts?resource_id=8');

    await screen.findByText('G3 摄像机离线');
    // r44 修复轮 D-4：「清除筛选」摘不掉 resource_id，所以只剩它的时候那颗按钮
    // 点了什么都不会变 —— 不该出现。设备筛选有自己的 chip ×。
    expect(screen.queryByRole('button', { name: '清除筛选' })).toBeNull();
    expect(screen.getByRole('button', { name: '清除设备筛选' })).toBeInTheDocument();
  });

  it('explains an empty asset history and offers the way back to the ledger', async () => {
    const calls: URLSearchParams[] = [];
    server.use(...baseHandlers(calls, []));
    renderAt('/mechops/alerts?resource_id=8');

    // ④ 空态不是"筛选无结果"那种死胡同：说清"这台设备没有告警（含历史）"，
    //    并给一条回台账的出路。
    expect(await screen.findByText('该设备暂无告警记录')).toBeInTheDocument();
    expect(screen.getByText('该设备当前没有任何告警（含历史）')).toBeInTheDocument();
    const back = screen.getByRole('link', { name: '返回台账' });
    expect(back).toHaveAttribute('href', '/mechops/resources?resource=8');
  });
});
