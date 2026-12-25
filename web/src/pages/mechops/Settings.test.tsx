import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import { useAuth } from '@/store/auth';
import MeChopsSettings from './Settings';

// T-52 / T-53 的设置页：三块各自一条断言，钉的是**口径**而不是样式。
//
//  ① "未测 ≠ 0"：overdue_known=false 的表必须显示"未测"，而且整页的结论
//     不能是"过期数据为 0"（验收原文是"数出来 0"，不是"没人反对"）。
//  ② 来源必须显示：source=default 与 source=db 在界面上要能分辨，否则"我改了
//     为什么没生效"无从回答。
//  ③ 测试消息：sent>0 是成功色；0/0 必须解释成"没有任何渠道收下"，
//     而不是"发送成功"。

const SETTINGS_URL = '/api/v1/mechops/settings';
const RETENTION_URL = '/api/v1/mechops/retention/status';
const PROBE_URL = '/api/v1/mechops/notifications/test';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

const settingsPayload = {
  category: 'mechops_ops',
  items: [
    { key: 'notifications_enabled', kind: 'bool', value: 'true', default: 'true', source: 'default' },
    { key: 'notify_min_severity', kind: 'severity', value: '', default: '', source: 'default' },
    { key: 'retention_status_history_days', kind: 'days', value: '90', default: '90', source: 'default', max: 7300, unit: 'days' },
    { key: 'retention_fa_state_history_days', kind: 'days', value: '120', default: '180', source: 'db', max: 7300, unit: 'days' },
    { key: 'retention_alert_labels_days', kind: 'days', value: '365', default: '365', source: 'default', max: 7300, unit: 'days' },
  ],
  refresh_within_seconds: 30,
  degraded: false,
  wired: true,
  notify: {
    channels_wired: true,
    channels: [{ id: 1, name: '企微机器人', channel_type: 'wecom', enabled: true, match_severity_min: '' }],
    enabled: true,
    min_severity: '',
  },
};

const retentionPayload = {
  tables: [
    { table: 'mechops_status_history', retention_days: 90, enabled: true, wired: false, overdue: 0, overdue_known: false, last_pruned: 0 },
    { table: 'mechops_fa_state_history', retention_days: 120, enabled: true, wired: true, overdue: 0, overdue_known: true, last_pruned: 42, last_run_at: '2026-12-14T10:00:00Z' },
    { table: 'mechops_alert_labels', retention_days: 365, enabled: true, wired: true, overdue: 0, overdue_known: true, last_pruned: 7, last_run_at: '2026-12-14T10:00:00Z' },
  ],
  batch_ceiling: 5000,
  pace_millis: 250,
  degraded: false,
  sweep_at: '2026-12-14T10:00:00Z',
};

function renderSettings() {
  return render(<MeChopsSettings />);
}

describe('mechops settings page', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'admin@example.com', role: 'admin' });
    server.use(
      http.get(PERMISSIONS_URL, () =>
        HttpResponse.json({
          doms: ['dom:G3'],
          objs: ['mechops:settings:write'],
          // can_write 由后端算（menuWriteKey 显式映射），前端只用它的答案。
          menu: [{ key: 'settings', path: '/mechops/settings', obj_act: 'mechops:settings:write', can_read: true, can_write: true }],
        }),
      ),
      http.get(SETTINGS_URL, () => HttpResponse.json(settingsPayload)),
      http.get(RETENTION_URL, () => HttpResponse.json(retentionPayload)),
    );
  });

  it('显示三个保留期与它们的来源，且热更新延迟来自后端', async () => {
    renderSettings();

    // 三项保留期都在（各自一个输入框 —— 它们互不影响）。
    expect(await screen.findByLabelText('资源状态流水')).toBeInTheDocument();
    expect(screen.getByLabelText('功能体状态流水')).toHaveValue(120);
    expect(screen.getByLabelText('告警标注')).toHaveValue(365);

    // source=db 与 source=default 必须在界面上能分辨（"我改了为什么没生效"
    // 的第一个答案就是"库里到底有没有这一行"）。
    expect(screen.getAllByText(/已配置/).length).toBeGreaterThan(0);
    expect(screen.getAllByText(/默认值/).length).toBeGreaterThan(0);

    // "最长 30s 内在全部实例上生效" —— 数字来自后端 refresh_within_seconds。
    expect(screen.getByText(/最长 30s/)).toBeInTheDocument();
  });

  it('未测的过期计数显示"未测"，且不把结论说成过期数据为 0', async () => {
    renderSettings();
    await screen.findByText(/过期数据|仍有|没测到/);
    // mechops_status_history 没有计数端口 → 表格里必须写"未测"。
    expect(screen.getAllByText('未测').length).toBeGreaterThan(0);
    // 结论句里必须点名"有表没测到"，而不是一句"过期数据为 0"。
    expect(screen.getByText(/张表没测到过期行数/)).toBeInTheDocument();
  });

  it('发送测试消息后显示 sent/failed 两个数', async () => {
    server.use(
      http.post(PROBE_URL, () =>
        HttpResponse.json({
          sent: 1,
          failed: 0,
          inhibited: false,
          channels: settingsPayload.notify.channels,
          sent_at: '2026-12-14T10:05:00Z',
          notifications_enabled: true,
        }),
      ),
    );
    renderSettings();
    const button = await screen.findByRole('button', { name: /发送测试消息/ });
    await userEvent.click(button);

    await waitFor(() => expect(screen.getByText(/已发送 1 条，失败 0 条/)).toBeInTheDocument());
  });

  it('没有任何渠道收下消息时如实说明原因', async () => {
    server.use(
      http.post(PROBE_URL, () =>
        HttpResponse.json({
          sent: 0,
          failed: 0,
          inhibited: false,
          channels: [],
          sent_at: '2026-12-14T10:05:00Z',
          notifications_enabled: true,
        }),
      ),
    );
    renderSettings();
    await userEvent.click(await screen.findByRole('button', { name: /发送测试消息/ }));

    await waitFor(() =>
      expect(screen.getByText(/没有任何渠道收下这条消息/)).toBeInTheDocument(),
    );
  });

  it('保存把三块开关一次提交（一次 PATCH，不是一个字段一次）', async () => {
    let bodies = 0;
    server.use(
      http.patch(SETTINGS_URL, async ({ request }) => {
        bodies += 1;
        const body = (await request.json()) as Record<string, unknown>;
        // 一整份 draft 一次提交：五个键都在（这样"改了 A 但漏提交 B"不会发生）。
        expect(Object.keys(body).sort()).toEqual([
          'notifications_enabled',
          'notify_min_severity',
          'retention_alert_labels_days',
          'retention_fa_state_history_days',
          'retention_status_history_days',
        ]);
        return HttpResponse.json(settingsPayload);
      }),
    );
    renderSettings();
    await userEvent.click(await screen.findByRole('button', { name: /保存/ }));
    await waitFor(() => expect(bodies).toBe(1));
  });
});
