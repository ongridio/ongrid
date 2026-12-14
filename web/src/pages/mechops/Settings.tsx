import { useCallback, useEffect, useState } from 'react';
import { BellRing, RefreshCw, Save } from 'lucide-react';
import { Button, Card, PageHeader, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  getOpsSettings,
  getRetentionStatus,
  testNotification,
  updateOpsSettings,
  type OpsSettingItem,
  type OpsSettingsView,
  type RetentionStatus,
  type TestNotificationResult,
} from '@/api/mechops';
import { useMechopsPermissions, menuCanWrite } from '@/store/mechopsPermissions';
import { PageEmpty, blockState, errorText, formatTime } from './_shared';

// ---------------------------------------------------------------------------
// T-52 / T-53：系统设置（运行开关 + 通知渠道 + 数据保留）
//
// 三块各自回答一个问题，刻意不合并：
//
//   功能开关  "现在的值是什么、它是从库里来的还是默认值"（source 字段）
//   通知可达  "渠道配了哪些、总开关开着没有、发一条测试消息能不能到"
//   数据保留  "留多久、清理跑过没有、还剩多少过期数据"
//
// 为什么"通知可达"必须能**发测试消息**：配置页最没用的形态是"填了一个 webhook，
// 页面全绿，但实际一条都发不出去"。测试消息是唯一能当场证伪的东西。
//
// 为什么"数据保留"要显示 overdue 而不是只显示 retention_days：验收原文是
// "清理后过期数据为 0"，那只证明删除跑了不够，必须回头数一遍。overdue_known
// 为 false 的表示"这张表根本没测"——**不能当成 0**（所以下面显式列出原因）。
// ---------------------------------------------------------------------------

/** SELF_PATH 必须是后端菜单里的精确路径（PageGuard 按它做整页 403）。 */
const SELF_PATH = '/mechops/settings';

type Draft = {
  notifications_enabled: boolean;
  notify_min_severity: string;
  retention_status_history_days: number;
  retention_fa_state_history_days: number;
  retention_alert_labels_days: number;
};

function draftFrom(view: OpsSettingsView): Draft {
  const byKey = new Map(view.items.map((item) => [item.key, item]));
  const num = (key: string) => {
    const n = Number(byKey.get(key)?.value ?? '0');
    return Number.isFinite(n) ? n : 0;
  };
  return {
    notifications_enabled: byKey.get('notifications_enabled')?.value === 'true',
    notify_min_severity: byKey.get('notify_min_severity')?.value ?? '',
    retention_status_history_days: num('retention_status_history_days'),
    retention_fa_state_history_days: num('retention_fa_state_history_days'),
    retention_alert_labels_days: num('retention_alert_labels_days'),
  };
}

/** sourceLabel 把后端的来源标记翻成人话 —— 这是"改了为什么不生效"的答案。 */
function sourceLabel(source: string, tr: (zh: string, en: string) => string): string {
  switch (source) {
    case 'db':
      return tr('已配置', 'Configured');
    case 'default':
      return tr('默认值', 'Default');
    case 'stale':
      return tr('读库失败，沿用上次的值', 'Read failed, using last known value');
    case 'invalid':
      return tr('库里的值非法，已退回默认', 'Invalid stored value, using default');
    default:
      return source;
  }
}

export default function MeChopsSettings() {
  const { tr } = useI18n();
  const perm = useMechopsPermissions();
  const canWrite = menuCanWrite(perm.view, SELF_PATH);

  const [view, setView] = useState<OpsSettingsView | null>(null);
  const [retention, setRetention] = useState<RetentionStatus | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [saveError, setSaveError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [loading, setLoading] = useState(true);
  const [probe, setProbe] = useState<TestNotificationResult | null>(null);
  const [probeError, setProbeError] = useState<unknown>(null);
  const [probing, setProbing] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const [settings, status] = await Promise.all([getOpsSettings(), getRetentionStatus()]);
      setView(settings);
      setDraft(draftFrom(settings));
      setRetention(status);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  async function save() {
    if (!draft) return;
    setSaving(true);
    setSaveError(null);
    try {
      const next = await updateOpsSettings(draft);
      setView(next);
      setDraft(draftFrom(next));
      // 保存会改变保留期 → 过期行数的判据也变了，所以顺手刷新保留期现状。
      setRetention(await getRetentionStatus());
    } catch (err) {
      setSaveError(err);
    } finally {
      setSaving(false);
    }
  }

  async function sendProbe() {
    setProbing(true);
    setProbeError(null);
    try {
      setProbe(await testNotification({ severity: 'warning' }));
    } catch (err) {
      setProbeError(err);
    } finally {
      setProbing(false);
    }
  }

  const listState = blockState({ error, rowCount: view ? 1 : 0, loading });
  const item = (key: string): OpsSettingItem | undefined => view?.items.find((it) => it.key === key);
  /** overdueSummary 把"过期数据为 0"讲成一句可判定的话。 */
  function overdueSummary(status: RetentionStatus | null): { ok: boolean; text: string } {
    if (!status) return { ok: false, text: tr('尚未读取', 'Not read yet') };
    const measured = status.tables.filter((t) => t.enabled);
    if (measured.length === 0) {
      return { ok: true, text: tr('清理已在全部表上禁用（保留期 0）', 'Cleanup disabled on every table (retention 0)') };
    }
    const unmeasured = measured.filter((t) => !t.overdue_known);
    const stillOverdue = measured.filter((t) => t.overdue_known && t.overdue > 0);
    if (unmeasured.length > 0) {
      return {
        ok: false,
        text: tr(
          `有 ${unmeasured.length} 张表没测到过期行数（端口未装配），不能判定为 0`,
          `${unmeasured.length} table(s) not measured, cannot be called zero`,
        ),
      };
    }
    if (stillOverdue.length > 0) {
      return {
        ok: false,
        text: tr(
          `仍有 ${stillOverdue.reduce((n, t) => n + t.overdue, 0)} 行过期数据等待下一轮清理`,
          `${stillOverdue.reduce((n, t) => n + t.overdue, 0)} overdue row(s) remain`,
        ),
      };
    }
    return { ok: true, text: tr('过期数据为 0（已实测）', 'Zero overdue rows (measured)') };
  }
  const overdue = overdueSummary(retention);

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('系统设置', 'System settings')}
        subtitle={tr(
          '功能开关与数据保留期，改完即生效（无需重启）',
          'Feature switches and retention periods; changes apply without a restart',
        )}
        actions={
          <Button variant="ghost" onClick={() => void load()}>
            <RefreshCw size={14} className="mr-1" />
            {tr('刷新', 'Refresh')}
          </Button>
        }
      />
      <div className="space-y-3 px-6 py-4">
        {listState === 'loading' ? null : listState !== 'ready' ? (
          <PageEmpty
            reason={listState}
            error={error}
            title={listState === 'forbidden' ? tr('没有权限查看系统设置', 'No access to system settings') : undefined}
            hint={
              listState === 'forbidden'
                ? tr('需要 mechops:settings:write（只有运维管理员持有）', 'Requires mechops:settings:write (admin only)')
                : undefined
            }
            action={<Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>}
          />
        ) : null}

        {listState === 'ready' && view ? (
          <>
            {/*
              两个"不健康"横幅分开说：degraded = 读库失败（值可能是旧的），
              !wired = 后端没接配置库（值全是代码默认）。合成一条会让运维去查
              数据库，而真正的问题可能是装配。
            */}
            {!view.wired ? (
              <Card className="border-amber-500/40 p-3 text-xs text-amber-300">
                {tr(
                  '配置库未装配：下面显示的都是代码默认值，保存不会生效。',
                  'The settings store is not wired: every value below is a code default and saving will not work.',
                )}
              </Card>
            ) : null}
            {view.degraded ? (
              <Card className="border-amber-500/40 p-3 text-xs text-amber-300">
                {tr(
                  '部分配置读取失败，下面显示的是上一次成功的值。',
                  'Some settings could not be read; the values below are from the last successful read.',
                )}
              </Card>
            ) : null}

            <Card className="space-y-4 p-4">
              <div className="flex items-center justify-between">
                <div>
                  <div className="text-sm text-zinc-200">{tr('功能开关', 'Feature switches')}</div>
                  <div className="text-xs text-zinc-500">
                    {tr(
                      `最长 ${view.refresh_within_seconds}s 内在全部实例上生效；本页保存后立刻生效`,
                      `Takes effect on all instances within ${view.refresh_within_seconds}s; immediately after saving here`,
                    )}
                  </div>
                </div>
                {/*
                  按钮权限按 menu[].can_write 判（后端算的，前端不自己拼键 ——
                  两类键的映射只存在于后端 menuWriteKey）。
                */}
                <Button onClick={() => void save()} disabled={!canWrite || saving || !draft}>
                  <Save size={14} className="mr-1" />
                  {saving ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
                </Button>
              </div>

              <label className="flex items-start gap-3 text-sm text-zinc-200">
                <input
                  type="checkbox"
                  className="mt-0.5"
                  disabled={!canWrite}
                  checked={draft?.notifications_enabled ?? false}
                  onChange={(e) => setDraft((d) => (d ? { ...d, notifications_enabled: e.target.checked } : d))}
                />
                <span>
                  <span className="block">{tr('投递告警通知', 'Deliver alert notifications')}</span>
                  <span className="block text-xs text-zinc-500">
                    {tr(
                      '关掉只停发消息，不停止告警本身：incident、事件时间线、大屏与工单照常产生。',
                      'Turning this off stops messages only — incidents, timelines, the screen and work orders are unaffected.',
                    )}
                    {' '}
                    <span className="font-mono text-[11px] text-zinc-600">
                      {sourceLabel(item('notifications_enabled')?.source ?? 'default', tr)}
                    </span>
                  </span>
                </span>
              </label>

              <div className="flex items-center gap-3 text-sm text-zinc-200">
                <span className="w-40">{tr('最低通知级别', 'Minimum notify severity')}</span>
                <Select
                  value={draft?.notify_min_severity ?? ''}
                  onValueChange={(v) => setDraft((d) => (d ? { ...d, notify_min_severity: v } : d))}
                  disabled={!canWrite}
                  options={[
                    { value: '', label: tr('不限（全部级别）', 'Any severity') },
                    { value: 'info', label: 'info' },
                    { value: 'warning', label: 'warning' },
                    { value: 'critical', label: 'critical' },
                  ]}
                  className="w-56"
                  aria-label={tr('最低通知级别', 'Minimum notify severity')}
                />
                <span className="text-xs text-zinc-600">
                  {sourceLabel(item('notify_min_severity')?.source ?? 'default', tr)}
                </span>
              </div>

              {saveError ? (
                <div className="rounded border border-red-500/40 bg-red-500/10 p-2 text-xs text-red-300">
                  {tr('保存失败', 'Save failed')}: {errorText(saveError)}
                </div>
              ) : null}
            </Card>

            <Card className="space-y-3 p-4">
              <div className="flex items-center justify-between">
                <div>
                  <div className="text-sm text-zinc-200">{tr('通知渠道', 'Notification channels')}</div>
                  <div className="text-xs text-zinc-500">
                    {view.notify.enabled
                      ? tr('总开关：开', 'Master switch: on')
                      : tr('总开关：关（生产告警不会投递，测试消息仍可发送）', 'Master switch: off (production alerts are not delivered; the test message still sends)')}
                  </div>
                </div>
                <Button variant="ghost" onClick={() => void sendProbe()} disabled={probing || !canWrite}>
                  <BellRing size={14} className="mr-1" />
                  {probing ? tr('发送中…', 'Sending…') : tr('发送测试消息', 'Send test message')}
                </Button>
              </div>
              {!view.notify.channels_wired ? (
                <div className="text-xs text-amber-300">
                  {tr('渠道清单未装配，无法确认会投递到哪里', 'Channel list is not wired; delivery targets are unknown')}
                </div>
              ) : view.notify.channels.length === 0 ? (
                <div className="text-xs text-zinc-500">
                  {tr(
                    '还没有启用的通知渠道：先在告警通知设置里配一个，再回来发测试消息。',
                    'No enabled channel yet: configure one in the alert notification settings, then send a test message.',
                  )}
                </div>
              ) : (
                <ul className="space-y-1 text-xs text-zinc-300">
                  {view.notify.channels.map((ch) => (
                    <li key={ch.id} className="flex items-center gap-2">
                      <span className="font-mono text-[11px] text-zinc-500">#{ch.id}</span>
                      <span>{ch.name}</span>
                      <span className="text-zinc-500">{ch.channel_type}</span>
                      {ch.match_severity_min ? (
                        <span className="text-zinc-600">
                          {tr('级别下限', 'floor')}: {ch.match_severity_min}
                        </span>
                      ) : null}
                    </li>
                  ))}
                </ul>
              )}
              {probe ? (
                <div
                  className={`rounded border p-2 text-xs ${
                    probe.sent > 0
                      ? 'border-emerald-500/40 bg-emerald-500/10 text-emerald-300'
                      : 'border-amber-500/40 bg-amber-500/10 text-amber-300'
                  }`}
                >
                  {tr(
                    `已发送 ${probe.sent} 条，失败 ${probe.failed} 条（${formatTime(probe.sent_at)}）`,
                    `${probe.sent} sent, ${probe.failed} failed (${formatTime(probe.sent_at)})`,
                  )}
                  {probe.sent === 0 && probe.failed === 0 ? (
                    <div className="mt-1 text-amber-200/80">
                      {tr(
                        '没有任何渠道收下这条消息：可能全部低于其级别下限，或没有启用渠道。',
                        'No channel accepted it: they may all be above its severity floor, or none is enabled.',
                      )}
                    </div>
                  ) : null}
                </div>
              ) : null}
              {probeError ? (
                <div className="rounded border border-red-500/40 bg-red-500/10 p-2 text-xs text-red-300">
                  {tr('测试发送失败', 'Test send failed')}: {errorText(probeError)}
                </div>
              ) : null}
            </Card>

            <Card className="space-y-3 p-4">
              <div className="flex items-center justify-between">
                <div>
                  <div className="text-sm text-zinc-200">{tr('数据保留', 'Data retention')}</div>
                  <div className="text-xs text-zinc-500">
                    {tr(
                      `每批 ≤${retention?.batch_ceiling ?? 5000} 行、批间隔 ≥${retention?.pace_millis ?? 250}ms，每 6 小时跑一次`,
                      `≤${retention?.batch_ceiling ?? 5000} rows per batch, ≥${retention?.pace_millis ?? 250}ms apart, every 6 hours`,
                    )}
                  </div>
                </div>
                <span className={`text-xs ${overdue.ok ? 'text-emerald-300' : 'text-amber-300'}`}>{overdue.text}</span>
              </div>

              <div className="grid gap-3 md:grid-cols-3">
                {/*
                  三个保留期各自一个输入框 —— 它们**互不影响**（同一张表配 30 天、
                  另一张 365 天是合法的），所以不能做成一个共用的"保留期"。
                  0 = 完全禁用该表的清理（外部归档场景），页面上写明。
                */}
                {([
                  ['retention_status_history_days', '资源状态流水', 'Status history'],
                  ['retention_fa_state_history_days', '功能体状态流水', 'Functional-asset history'],
                  ['retention_alert_labels_days', '告警标注', 'Alert labels'],
                ] as const).map(([key, zh, en]) => (
                  <label key={key} className="space-y-1 text-xs text-zinc-400">
                    <span className="block text-zinc-300">{tr(zh, en)}</span>
                    <span className="flex items-center gap-2">
                      <input
                        type="number"
                        min={0}
                        max={item(key)?.max ?? 7300}
                        disabled={!canWrite}
                        value={draft ? draft[key] : 0}
                        onChange={(e) => {
                          const n = Number(e.target.value);
                          setDraft((d) => (d ? { ...d, [key]: Number.isFinite(n) ? n : 0 } : d));
                        }}
                        className="w-24 rounded border border-zinc-700 bg-zinc-900 px-2 py-1 text-sm text-zinc-100"
                        aria-label={tr(zh, en)}
                      />
                      <span>{tr('天', 'days')}</span>
                    </span>
                    <span className="block font-mono text-[10px] text-zinc-600">
                      {tr('默认', 'default')} {item(key)?.default ?? '—'} · {sourceLabel(item(key)?.source ?? 'default', tr)}
                    </span>
                  </label>
                ))}
              </div>

              {retention ? (
                <div className="overflow-x-auto">
                  <table className="w-full text-xs text-zinc-300">
                    <thead className="text-zinc-500">
                      <tr>
                        <th className="px-2 py-1 text-left">{tr('表', 'Table')}</th>
                        <th className="px-2 py-1 text-right">{tr('保留期', 'Retention')}</th>
                        <th className="px-2 py-1 text-right">{tr('过期行', 'Overdue')}</th>
                        <th className="px-2 py-1 text-right">{tr('上轮删除', 'Last pruned')}</th>
                        <th className="px-2 py-1 text-left">{tr('最近清理', 'Last sweep')}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {retention.tables.map((row) => (
                        <tr key={row.table} className="border-t border-zinc-800/40">
                          <td className="px-2 py-1 font-mono text-[11px] text-zinc-400">{row.table}</td>
                          <td className="px-2 py-1 text-right tabular-nums">
                            {row.enabled ? `${row.retention_days}` : tr('已禁用', 'disabled')}
                          </td>
                          <td className="px-2 py-1 text-right tabular-nums">
                            {row.enabled ? (row.overdue_known ? row.overdue : tr('未测', 'not measured')) : '—'}
                          </td>
                          <td className="px-2 py-1 text-right tabular-nums">{row.last_pruned}</td>
                          <td className="px-2 py-1 text-zinc-500">
                            {row.enabled ? formatTime(row.last_run_at) || tr('尚未运行', 'never') : '—'}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                  <div className="pt-2 text-[11px] text-zinc-600">
                    {tr(
                      '“未测”表示这张表没有过期行计数端口，不能当成 0 —— 验收口径是“数出来为 0”。',
                      '"not measured" means the table has no overdue counter; it must not be read as 0 — acceptance requires a measured zero.',
                    )}
                  </div>
                </div>
              ) : null}
            </Card>
          </>
        ) : null}
      </div>
    </div>
  );
}
