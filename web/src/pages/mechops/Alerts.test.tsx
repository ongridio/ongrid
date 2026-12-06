import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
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
  return render(<MeChopsAlerts />);
}

describe('mechops alerts four-state rendering', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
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
    expect(screen.getByText('切换状态或级别后重试')).toBeInTheDocument();
    expect(screen.queryByText('暂无告警')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
  });

  it('forbidden: 403 shows the access-denied copy and exactly one retry', async () => {
    server.use(http.get(ALERTS_URL, () => HttpResponse.json(
      { error: 'forbidden', code: 'mechops.forbidden' }, { status: 403 },
    )));

    renderAlerts();

    expect(await screen.findByText('无权查看')).toBeInTheDocument();
    expect(screen.getByText(/没有该路段的权限（403）/)).toBeInTheDocument();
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
