import { useCallback, useEffect, useMemo, useState } from 'react';
import { CalendarClock, FileBarChart, Play, Plus, RefreshCw, Send } from 'lucide-react';
import {
  Button,
  Chip,
  Input,
  Label,
  PageHeader,
  PaginationFooter,
  Select,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from '@/components/ui';
import { Modal } from '@/components/Modal';
import { useI18n } from '@/i18n/locale';
import {
  REPORT_DELIVERY_LABELS,
  REPORT_STATUS_LABELS,
  REPORT_TYPE_LABELS,
  createReportSchedule,
  listReportRuns,
  listReportSchedules,
  redeliverReportRun,
  runReportScheduleNow,
  triggerReportRun,
  updateReportSchedule,
  type ReportSchedule,
  type ReportRun,
  type ReportType,
} from '@/api/mechops';
import { useMechopsPermissions } from '@/store/mechopsPermissions';
import { MeTable, PageEmpty, blockState, errorText, formatTime } from './_shared';

/**
 * 周期报表（T-54 / FR-705）。
 *
 * 两个 Tab 是两个问题：
 *
 *   排期  "什么时候发、发给谁、现在是不是开着" —— daily / weekly / monthly 三类
 *         **排期**（ad_hoc 不是排期：它没有 cron，也没有"下一次"）。
 *   跑批  "这一期到底跑了没有、发出去没有、失败了能不能重发" —— 四类都在这里，
 *         包括 ad_hoc（窗口由调用方给）。
 *
 * 四条与后端语义绑定的呈现规则，写在这里免得下次改坏：
 *
 *   ① **失败必须看得见**：`status=failed` 的行把 `error_msg` 原话摊在行内，而不是
 *      只画一个红标签 —— "为什么这次没有报表"的答案就在那句话里。
 *   ② **`delivery_state` 是四态闭集**，`skipped` 不是失败（排期没配渠道），所以它
 *      是中性的灰标签，不是红的。
 *   ③ **重发上限 3 次**（`redeliver_count`）。到上限/内容还没生成/ad_hoc 没有排期
 *      时**不画一个点不动的按钮**，而是写出为什么 —— 一个没有解释的 disabled
 *      按钮比一句"已重发 3 次，达到上限"糟得多。
 *   ④ **手动触发的窗口有硬上限**（366 天）与"from 必须早于 to"，前端先挡一遍，
 *      免得用户等一个必然 400 的请求。
 *
 * 整个页面挂在 `mechops:performance:list` 上（与绩效页同一个键）—— V 没有它，
 * 进这一页同样是 `MechopsPageGuard` 的整页 403 空态。
 */

const RUN_PAGE_SIZE = 20;
/** 与后端 CostSummaryMaxWindowDays 同一个数（ad_hoc 窗口上限）。 */
const MAX_WINDOW_DAYS = 366;
/** 与 mechops.ReportRunRedeliverMax 同一个数。 */
const REDELIVER_MAX = 3;

/** numberList 解析"逗号分隔的正整数"（渠道 id）。空串 = 没配渠道。 */
function numberList(raw: string): number[] {
  const out: number[] = [];
  for (const part of raw.split(/[,，\s]+/)) {
    const trimmed = part.trim();
    if (trimmed === '') continue;
    const n = Number(trimmed);
    if (Number.isInteger(n) && n > 0) out.push(n);
  }
  return out;
}

function statusTone(status: string): 'default' | 'success' | 'warning' | 'danger' {
  if (status === 'ready') return 'success';
  if (status === 'failed') return 'danger';
  if (status === 'generating' || status === 'pending') return 'warning';
  return 'default';
}

function deliveryTone(state: string): 'default' | 'success' | 'warning' | 'danger' {
  if (state === 'sent') return 'success';
  if (state === 'failed') return 'danger';
  if (state === 'partial') return 'warning';
  return 'default';
}

/**
 * redeliverBlocked 返回"为什么现在不能重发"（空串 = 可以）。
 *
 * 这三条都是后端会 4xx 挡掉的前置条件（上限 3 / 状态非 ready / ad_hoc 无排期），
 * 提前在界面上说清，比让用户点一下再看报错更省事也更诚实。
 */
function redeliverBlocked(run: ReportRun, tr: (zh: string, en: string) => string): string {
  if (run.redeliver_count >= REDELIVER_MAX) {
    return tr(`已重发 ${run.redeliver_count} 次，达到上限`, `Redelivered ${run.redeliver_count} times, limit reached`);
  }
  if (run.status !== 'ready' || run.report_id === '') {
    return tr('内容还没生成，没有可重发的东西', 'Nothing generated yet, so nothing to resend');
  }
  if (run.schedule_id === undefined || run.schedule_id === null) {
    return tr('专项跑批没有排期，因此没有配过渠道', 'Ad hoc runs have no schedule, so no channels were configured');
  }
  return '';
}

/** toRFC3339 把 datetime-local 的本地时间转成后端要的 RFC3339（UTC）。 */
function toRFC3339(local: string): string {
  if (!local) return '';
  const d = new Date(local);
  if (Number.isNaN(d.getTime())) return '';
  return d.toISOString();
}

export default function MeChopsReports() {
  const { tr } = useI18n();
  const perm = useMechopsPermissions();

  const [tab, setTab] = useState<'schedules' | 'runs'>('schedules');

  const [schedules, setSchedules] = useState<ReportSchedule[]>([]);
  const [schedulesLoading, setSchedulesLoading] = useState(false);
  const [schedulesError, setSchedulesError] = useState<unknown>(null);
  const [schedulesLoaded, setSchedulesLoaded] = useState(false);

  const [runs, setRuns] = useState<ReportRun[]>([]);
  const [runsTotal, setRunsTotal] = useState(0);
  const [runsPage, setRunsPage] = useState(0);
  const [runsLoading, setRunsLoading] = useState(false);
  const [runsError, setRunsError] = useState<unknown>(null);
  const [runsLoaded, setRunsLoaded] = useState(false);
  const [runType, setRunType] = useState('');
  const [runStatus, setRunStatus] = useState('');
  const [runPeriod, setRunPeriod] = useState('');

  const [busy, setBusy] = useState(false);
  const [writeError, setWriteError] = useState('');
  const [notice, setNotice] = useState('');

  const [createNonce, setCreateNonce] = useState(0);
  const [createOpen, setCreateOpen] = useState(false);
  const [editing, setEditing] = useState<ReportSchedule | null>(null);
  const [triggerOpen, setTriggerOpen] = useState(false);

  const scopeOptions = useMemo(() => {
    const doms = perm.view?.doms ?? [];
    return [
      { value: 'all', label: tr('全部中心', 'All centres') },
      ...doms.map((dom) => ({ value: `dom:${dom}`, label: dom })),
    ];
  }, [perm.view, tr]);

  const loadSchedules = useCallback(async () => {
    setSchedulesLoading(true);
    try {
      const data = await listReportSchedules();
      setSchedules(data.items ?? []);
      setSchedulesError(null);
      setSchedulesLoaded(true);
    } catch (err) {
      setSchedulesError(err);
      setSchedulesLoaded(true);
    } finally {
      setSchedulesLoading(false);
    }
  }, []);

  const loadRuns = useCallback(
    async (page = runsPage, opts?: { type?: string; status?: string; period?: string }) => {
      const type = opts?.type ?? runType;
      const status = opts?.status ?? runStatus;
      const period = opts?.period ?? runPeriod;
      setRunsLoading(true);
      try {
        const data = await listReportRuns({
          type: type || undefined,
          status: status || undefined,
          period: period.trim() || undefined,
          page: page + 1,
          page_size: RUN_PAGE_SIZE,
        });
        setRuns(data.items ?? []);
        setRunsTotal(data.total ?? 0);
        setRunsPage(page);
        setRunsError(null);
        setRunsLoaded(true);
      } catch (err) {
        setRunsError(err);
        setRunsLoaded(true);
      } finally {
        setRunsLoading(false);
      }
    },
    [runPeriod, runStatus, runType, runsPage],
  );

  // 两个 Tab 各自的接口按需拉：进页面就打两条，会让"另一块失败"变成首屏的一条红条。
  useEffect(() => {
    if (tab === 'schedules' && !schedulesLoaded) void loadSchedules();
  }, [tab, schedulesLoaded, loadSchedules]);

  useEffect(() => {
    if (tab === 'runs' && !runsLoaded) void loadRuns(0);
  }, [tab, runsLoaded, loadRuns]);

  const schedulesState = blockState({
    error: schedulesError,
    rowCount: schedules.length,
    loading: schedulesLoading,
  });
  const runsState = blockState({
    error: runsError,
    rowCount: runs.length,
    loading: runsLoading,
    hasFilters: runType !== '' || runStatus !== '' || runPeriod.trim() !== '',
  });

  function clearRunFilters() {
    setRunType('');
    setRunStatus('');
    setRunPeriod('');
    void loadRuns(0, { type: '', status: '', period: '' });
  }

  /** applySchedule 把写操作的结果同步进列表（启停/改名的即时反馈）。 */
  function applySchedule(next: ReportSchedule) {
    setSchedules((rows) => rows.map((row) => (row.id === next.id ? next : row)));
  }

  async function toggleSchedule(row: ReportSchedule) {
    setBusy(true);
    setWriteError('');
    try {
      const next = await updateReportSchedule(row.id, { enabled: !row.enabled });
      applySchedule(next);
      setNotice(
        next.enabled
          ? tr(`已启用排期 #${next.id}`, `Schedule #${next.id} enabled`)
          : tr(`已停用排期 #${next.id}（停用后不会自动发，可随时再启用）`, `Schedule #${next.id} disabled (no automatic delivery until re-enabled)`),
      );
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function runNow(row: ReportSchedule) {
    setBusy(true);
    setWriteError('');
    try {
      const run = await runReportScheduleNow(row.id);
      setNotice(
        run.existing
          ? tr(
              `这一期已经跑过：没有再生成一份（跑批 #${run.id}，${run.period_key}）`,
              `This period already ran: nothing new was generated (run #${run.id}, ${run.period_key})`,
            )
          : run.retried
            ? tr(
                `上一跑失败，本次重跑并写同一行（跑批 #${run.id}）`,
                `The last run failed; this retry reused the same row (run #${run.id})`,
              )
            : tr(`已触发跑批 #${run.id}（${run.period_key}）`, `Run #${run.id} triggered (${run.period_key})`),
      );
      setRunsLoaded(false);
      if (tab === 'runs') void loadRuns(0);
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function submitCreate(draft: {
    kind: Exclude<ReportType, 'ad_hoc'>;
    name: string;
    cron_spec: string;
    timezone: string;
    scope: string;
    channels: string;
  }) {
    setBusy(true);
    setWriteError('');
    try {
      const created = await createReportSchedule({
        kind: draft.kind,
        name: draft.name.trim() || undefined,
        cron_spec: draft.cron_spec.trim() || undefined,
        timezone: draft.timezone.trim() || undefined,
        scope: draft.scope || undefined,
        channel_ids: numberList(draft.channels),
      });
      setCreateOpen(false);
      setNotice(
        tr(
          `已建排期 #${created.id}：${created.name}（${created.timezone}，下次 ${formatTime(created.next_fire_at ?? undefined)}）`,
          `Schedule #${created.id} created: ${created.name} (${created.timezone}, next ${formatTime(created.next_fire_at ?? undefined)})`,
        ),
      );
      await loadSchedules();
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function submitEdit(next: { name: string; timezone: string; enabled: boolean }) {
    if (!editing) return;
    // 只发改动过的字段：空 PATCH 会被后端 400（"点了保存但什么都没变"是最常见的
    // 客户端 bug），而全量发送会把"只想改时区"顺手写成"顺手停用了排期"。
    const patch: { name?: string; timezone?: string; enabled?: boolean } = {};
    if (next.name.trim() !== editing.name) patch.name = next.name.trim();
    if (next.timezone.trim() !== editing.timezone) patch.timezone = next.timezone.trim();
    if (next.enabled !== editing.enabled) patch.enabled = next.enabled;
    if (Object.keys(patch).length === 0) {
      setWriteError(tr('没有改动任何字段', 'Nothing has changed'));
      return;
    }
    setBusy(true);
    setWriteError('');
    try {
      const updated = await updateReportSchedule(editing.id, patch);
      applySchedule(updated);
      setEditing(null);
      setNotice(tr(`已更新排期 #${updated.id}`, `Schedule #${updated.id} updated`));
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function submitTrigger(draft: { from: string; to: string; scope: string }) {
    const from = toRFC3339(draft.from);
    const to = toRFC3339(draft.to);
    setBusy(true);
    setWriteError('');
    try {
      const run = await triggerReportRun({ type: 'ad_hoc', from, to, scope: draft.scope });
      setTriggerOpen(false);
      setNotice(
        run.existing
          ? tr(
              `同一窗口已经跑过：没有再生成第二行（跑批 #${run.id}，${run.period_key}）`,
              `This window already ran: no second row was created (run #${run.id}, ${run.period_key})`,
            )
          : tr(`已触发专项跑批 #${run.id}（${run.period_key}）`, `Ad hoc run #${run.id} triggered (${run.period_key})`),
      );
      setRunsLoaded(false);
      if (tab === 'runs') void loadRuns(0);
    } catch (err) {
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function redeliver(run: ReportRun) {
    setBusy(true);
    setWriteError('');
    try {
      const res = await redeliverReportRun(run.id);
      setNotice(
        tr(
          `已重发跑批 #${res.run_id}（第 ${res.attempt} 次），投递状态 ${tr(...(REPORT_DELIVERY_LABELS[res.delivery_state] ?? [res.delivery_state, res.delivery_state]))}`,
          `Run #${res.run_id} redelivered (attempt ${res.attempt}); delivery state ${tr(...(REPORT_DELIVERY_LABELS[res.delivery_state] ?? [res.delivery_state, res.delivery_state]))}`,
        ),
      );
      void loadRuns(runsPage);
    } catch (err) {
      // 400（ad_hoc 没渠道）/ 409（超过 3 次）都原话展示：那句话就是"为什么发不出去"。
      setWriteError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('报表', 'Reports')}
        subtitle={tr(
          '日报 / 周报 / 月报按排期自动生成并推送，专项报表按窗口手动触发；同一窗口不会产生第二份报告',
          'Daily, weekly and monthly reports are generated on schedule; ad hoc reports are triggered for a window. The same window never produces a second report',
        )}
        actions={
          <>
            <Button
              variant="ghost"
              onClick={() => {
                if (tab === 'schedules') void loadSchedules();
                else void loadRuns(runsPage);
              }}
            >
              <RefreshCw size={14} className="mr-1" />
              {tr('刷新', 'Refresh')}
            </Button>
            <Button variant="outline" onClick={() => { setWriteError(''); setTriggerOpen(true); }}>
              <Play size={14} className="mr-1" />
              {tr('手动触发专项', 'Trigger ad hoc')}
            </Button>
            <Button
              variant="primary"
              onClick={() => {
                setCreateNonce((n) => n + 1);
                setWriteError('');
                setCreateOpen(true);
                setTab('schedules');
              }}
            >
              <Plus size={14} className="mr-1" />
              {tr('新建排期', 'New schedule')}
            </Button>
          </>
        }
      />

      <div className="space-y-4 px-6 py-4">
        {notice ? (
          <div
            role="status"
            className="flex items-start gap-2 rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200"
          >
            <span className="min-w-0 break-words">{notice}</span>
            <Button variant="subtle" size="sm" className="ml-auto" onClick={() => setNotice('')}>
              {tr('知道了', 'Dismiss')}
            </Button>
          </div>
        ) : null}

        {writeError ? (
          <div
            role="alert"
            className="flex items-start gap-2 rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200"
          >
            <span className="min-w-0 break-words">{writeError}</span>
            <Button variant="subtle" size="sm" className="ml-auto" onClick={() => setWriteError('')}>
              {tr('知道了', 'Dismiss')}
            </Button>
          </div>
        ) : null}

        <Tabs value={tab} onValueChange={(v) => setTab(String(v) as 'schedules' | 'runs')}>
          <TabsList className="mb-4">
            <TabsTrigger value="schedules">
              <CalendarClock size={14} />
              {tr('排期', 'Schedules')}
            </TabsTrigger>
            <TabsTrigger value="runs">
              <FileBarChart size={14} />
              {tr('跑批', 'Runs')}
            </TabsTrigger>
          </TabsList>

          {/* ① 排期：daily / weekly / monthly 三类（ad_hoc 不是排期）。 */}
          <TabsContent value="schedules" className="space-y-3">
            {schedulesState === 'ready' ? (
              <MeTable
                stickyActions
                head={[
                  tr('名称', 'Name'),
                  tr('周期', 'Kind'),
                  tr('cron', 'cron'),
                  tr('时区', 'Timezone'),
                  tr('范围', 'Scope'),
                  tr('渠道', 'Channels'),
                  tr('状态', 'Status'),
                  tr('下次', 'Next'),
                  tr('上次', 'Last'),
                  tr('操作', 'Actions'),
                ]}
              >
                {schedules.map((row) => (
                  <tr
                    key={row.id}
                    className="border-b border-zinc-800/40 last:border-0"
                  >
                    <td className="min-w-0 px-3 py-2 text-xs text-zinc-200">{row.name}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-300">
                      {tr(...(REPORT_TYPE_LABELS[row.kind] ?? [row.kind, row.kind]))}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">
                      {row.cron_spec || '—'}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                      {row.timezone}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                      {row.scope_key}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                      {((row.channel_ids ?? []).length > 0 ? (row.channel_ids ?? []).join(', ') : tr('未配置', 'None'))}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2">
                      <Chip tone={row.enabled ? 'success' : 'default'} dense>
                        {row.enabled ? tr('已启用', 'Enabled') : tr('已停用', 'Disabled')}
                      </Chip>
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">
                      {formatTime(row.next_fire_at ?? undefined)}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">
                      {formatTime(row.last_fire_at ?? undefined)}
                    </td>
                    <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                      <div className="flex items-center gap-1">
                        <Button size="sm" variant="ghost" onClick={() => void runNow(row)} disabled={busy}>
                          <Play size={12} className="mr-1" />
                          {tr('立刻跑一次', 'Run now')}
                        </Button>
                        <Button size="sm" variant="ghost" onClick={() => void toggleSchedule(row)} disabled={busy}>
                          {row.enabled ? tr('停用', 'Disable') : tr('启用', 'Enable')}
                        </Button>
                        <Button size="sm" variant="ghost" onClick={() => { setWriteError(''); setEditing(row); }} disabled={busy}>
                          {tr('编辑', 'Edit')}
                        </Button>
                      </div>
                    </td>
                  </tr>
                ))}
              </MeTable>
            ) : schedulesState === 'loading' ? null : (
              <PageEmpty
                reason={
                  schedulesState === 'error'
                    ? 'error'
                    : schedulesState === 'forbidden'
                      ? 'forbidden'
                      : 'empty'
                }
                error={schedulesError}
                title={
                  schedulesState === 'empty' ? tr('还没有报表排期', 'No report schedule yet') : undefined
                }
                hint={
                  schedulesState === 'empty'
                    ? tr(
                        '建一条排期（日报 / 周报 / 月报），它会在该周期的边界自动生成并发出。',
                        'Create a schedule (daily / weekly / monthly) and it generates and delivers at each period boundary.',
                      )
                    : undefined
                }
                action={
                  schedulesState === 'error' ? (
                    <Button variant="ghost" onClick={() => void loadSchedules()}>
                      {tr('重试', 'Retry')}
                    </Button>
                  ) : schedulesState === 'empty' ? (
                    <Button
                      variant="primary"
                      onClick={() => {
                        setCreateNonce((n) => n + 1);
                        setWriteError('');
                        setCreateOpen(true);
                      }}
                    >
                      <Plus size={14} className="mr-1" />
                      {tr('新建排期', 'New schedule')}
                    </Button>
                  ) : undefined
                }
              />
            )}
          </TabsContent>

          {/* ② 跑批：四类都在这儿，含 ad_hoc。 */}
          <TabsContent value="runs" className="space-y-3">
            <div className="flex flex-wrap items-end gap-2">
              <div className="w-36">
                <Label htmlFor="run-type">{tr('类型', 'Type')}</Label>
                <Select
                  id="run-type"
                  label={tr('类型', 'Type')}
                  className="w-full"
                  value={runType}
                  onValueChange={(v) => setRunType(String(v))}
                  options={[
                    { value: '', label: tr('全部', 'All') },
                    { value: 'daily', label: tr('日报', 'Daily') },
                    { value: 'weekly', label: tr('周报', 'Weekly') },
                    { value: 'monthly', label: tr('月报', 'Monthly') },
                    { value: 'ad_hoc', label: tr('专项', 'Ad hoc') },
                  ]}
                />
              </div>
              <div className="w-40">
                <Label htmlFor="run-status">{tr('状态', 'Status')}</Label>
                <Select
                  id="run-status"
                  label={tr('状态', 'Status')}
                  className="w-full"
                  value={runStatus}
                  onValueChange={(v) => setRunStatus(String(v))}
                  options={[
                    { value: '', label: tr('全部', 'All') },
                    { value: 'pending', label: tr('待生成', 'Pending') },
                    { value: 'generating', label: tr('生成中', 'Generating') },
                    { value: 'ready', label: tr('已生成', 'Ready') },
                    { value: 'failed', label: tr('失败', 'Failed') },
                  ]}
                />
              </div>
              <div className="w-44">
                <Label htmlFor="run-period">{tr('周期键', 'Period key')}</Label>
                <Input
                  id="run-period"
                  value={runPeriod}
                  onChange={(e) => setRunPeriod(e.target.value)}
                  placeholder={tr('2026-11 / 2026-W46', '2026-11 / 2026-W46')}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') void loadRuns(0, { period: runPeriod });
                  }}
                />
              </div>
              <Button onClick={() => void loadRuns(0, { period: runPeriod })} disabled={runsLoading}>
                {runsLoading ? tr('查询中…', 'Loading…') : tr('查询', 'Apply')}
              </Button>
              {runType !== '' || runStatus !== '' || runPeriod.trim() !== '' ? (
                <Button variant="ghost" onClick={clearRunFilters} className="mb-1">
                  {tr('清除筛选', 'Clear filters')}
                </Button>
              ) : null}
            </div>

            {runsState === 'ready' ? (
              <MeTable
                stickyActions
                head={[
                  tr('编号', 'ID'),
                  tr('类型', 'Type'),
                  tr('周期', 'Period'),
                  tr('范围', 'Scope'),
                  tr('状态', 'Status'),
                  tr('投递', 'Delivery'),
                  tr('重发', 'Redeliveries'),
                  tr('生成时间', 'Generated'),
                  tr('操作', 'Actions'),
                ]}
              >
                {runs.map((run) => {
                  const blocked = redeliverBlocked(run, tr);
                  return (
                    <tr
                      key={run.id}
                      className="border-b border-zinc-800/40 last:border-0"
                    >
                      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                        #{run.id}
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-300">
                        {tr(...(REPORT_TYPE_LABELS[run.report_type] ?? [run.report_type, run.report_type]))}
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                        {run.period_key}
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">
                        {run.scope_key}
                      </td>
                      <td className="min-w-0 px-3 py-2">
                        <Chip tone={statusTone(run.status)} dense>
                          {tr(...(REPORT_STATUS_LABELS[run.status] ?? [run.status, run.status]))}
                        </Chip>
                        {/* 失败必须看得见：error_msg 就是"为什么这次没有报表"的答案。 */}
                        {run.error_msg ? (
                          <div className="mt-1 break-words text-[11px] text-red-300">{run.error_msg}</div>
                        ) : null}
                      </td>
                      <td className="whitespace-nowrap px-3 py-2">
                        <Chip tone={deliveryTone(run.delivery_state)} dense>
                          {tr(
                            ...(REPORT_DELIVERY_LABELS[run.delivery_state] ?? [
                              run.delivery_state,
                              run.delivery_state,
                            ]),
                          )}
                        </Chip>
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                        {run.redeliver_count}/{REDELIVER_MAX}
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">
                        {formatTime(run.generated_at ?? undefined)}
                      </td>
                      <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                        {blocked ? (
                          <span className="text-[11px] text-zinc-500">{blocked}</span>
                        ) : (
                          <Button size="sm" onClick={() => void redeliver(run)} disabled={busy}>
                            <Send size={12} className="mr-1" />
                            {tr('重发', 'Resend')}
                          </Button>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </MeTable>
            ) : runsState === 'loading' ? null : (
              <PageEmpty
                /*
                  403 不能渲染成"还没有跑过任何报表"：那是在说"系统里真的没有"，
                  而真相是"你这个人没有权限"（同整页 403 的口径）。forbidden 由
                  `_shared` 的 emptyReasonMeta 出文案，这里不覆盖 title/hint。
                */
                reason={
                  runsState === 'error'
                    ? 'error'
                    : runsState === 'forbidden'
                      ? 'forbidden'
                      : runsState === 'no-result'
                        ? 'no-result'
                        : 'empty'
                }
                error={runsError}
                title={
                  runsState === 'no-result'
                    ? tr('没有匹配的跑批', 'No runs match the filters')
                    : runsState === 'empty'
                      ? tr('还没有跑过任何报表', 'No report has ever run')
                      : undefined
                }
                hint={
                  runsState === 'no-result'
                    ? tr('换一个筛选条件，或清除筛选后重试', 'Try other filters, or clear them')
                    : runsState === 'empty'
                      ? tr(
                          '排期会在周期边界自动跑；想立刻看一期的数，可以用"手动触发专项"。',
                          'Schedules run at period boundaries; use "Trigger ad hoc" to produce a period immediately.',
                        )
                      : undefined
                }
                action={
                  runsState === 'no-result' ? (
                    <Button variant="ghost" onClick={clearRunFilters}>
                      {tr('清除筛选', 'Clear filters')}
                    </Button>
                  ) : runsState === 'empty' ? (
                    <Button variant="primary" onClick={() => { setWriteError(''); setTriggerOpen(true); }}>
                      <Play size={14} className="mr-1" />
                      {tr('手动触发专项', 'Trigger ad hoc')}
                    </Button>
                  ) : runsState === 'error' ? (
                    <Button variant="ghost" onClick={() => void loadRuns(runsPage)}>
                      {tr('重试', 'Retry')}
                    </Button>
                  ) : undefined
                }
              />
            )}

            <PaginationFooter
              page={runsPage}
              pageSize={RUN_PAGE_SIZE}
              shown={runs.length}
              total={runsTotal}
              loading={runsLoading}
              onPageChange={(next) => void loadRuns(next)}
            />
          </TabsContent>
        </Tabs>
      </div>

      {createOpen ? (
        <CreateScheduleModal
          key={`create-${createNonce}`}
          busy={busy}
          error={writeError}
          scopeOptions={scopeOptions}
          onClose={() => setCreateOpen(false)}
          onSubmit={(draft) => void submitCreate(draft)}
        />
      ) : null}

      {editing ? (
        <EditScheduleModal
          key={`edit-${editing.id}`}
          schedule={editing}
          busy={busy}
          error={writeError}
          onClose={() => setEditing(null)}
          onSubmit={(next) => void submitEdit(next)}
        />
      ) : null}

      {triggerOpen ? (
        <TriggerModal
          key="trigger"
          busy={busy}
          error={writeError}
          scopeOptions={scopeOptions}
          onClose={() => setTriggerOpen(false)}
          onSubmit={(draft) => void submitTrigger(draft)}
        />
      ) : null}
    </div>
  );
}

/** CreateScheduleModal 建一条排期（daily / weekly / monthly）。 */
function CreateScheduleModal({
  busy,
  error,
  scopeOptions,
  onClose,
  onSubmit,
}: {
  busy: boolean;
  error: string;
  scopeOptions: { value: string; label: string }[];
  onClose(): void;
  onSubmit(draft: {
    kind: Exclude<ReportType, 'ad_hoc'>;
    name: string;
    cron_spec: string;
    timezone: string;
    scope: string;
    channels: string;
  }): void;
}) {
  const { tr } = useI18n();
  const [kind, setKind] = useState<Exclude<ReportType, 'ad_hoc'>>('daily');
  const [name, setName] = useState('');
  const [cronSpec, setCronSpec] = useState('');
  const [timezone, setTimezone] = useState('UTC');
  const [scope, setScope] = useState('all');
  const [channels, setChannels] = useState('');

  return (
    <Modal
      open
      onClose={onClose}
      size="md"
      title={tr('新建报表排期', 'New report schedule')}
      footer={
        <div className="flex items-center justify-end gap-2">
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            {tr('取消', 'Cancel')}
          </Button>
          <Button
            variant="primary"
            type="submit"
            form="report-schedule-form"
            disabled={busy}
          >
            {busy ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
          </Button>
        </div>
      }
    >
      <form
        id="report-schedule-form"
        className="space-y-3"
        onSubmit={(event) => {
          event.preventDefault();
          onSubmit({ kind, name, cron_spec: cronSpec, timezone, scope, channels });
        }}
      >
        <div>
          <Label htmlFor="rs-kind">{tr('周期', 'Kind')}</Label>
          <Select
            id="rs-kind"
            label={tr('周期', 'Kind')}
            className="w-full"
            value={kind}
            onValueChange={(v) => setKind(String(v) as Exclude<ReportType, 'ad_hoc'>)}
            options={[
              { value: 'daily', label: tr('日报', 'Daily') },
              { value: 'weekly', label: tr('周报', 'Weekly') },
              { value: 'monthly', label: tr('月报', 'Monthly') },
            ]}
          />
          <p className="mt-1 text-[11px] text-zinc-500">
            {tr(
              '专项报表不是排期（没有 cron，也没有"下一次"）—— 用"手动触发专项"。',
              'Ad hoc reports are not schedules (no cron, no next run) — use "Trigger ad hoc".',
            )}
          </p>
        </div>

        <div>
          <Label htmlFor="rs-name">{tr('名称（留空 = 自动生成）', 'Name (empty = generated)')}</Label>
          <Input id="rs-name" value={name} onChange={(e) => setName(e.target.value)} />
        </div>

        <div className="grid gap-3 sm:grid-cols-2">
          <div>
            <Label htmlFor="rs-cron">{tr('cron（留空 = 按周期缺省）', 'cron (empty = kind default)')}</Label>
            <Input
              id="rs-cron"
              value={cronSpec}
              onChange={(e) => setCronSpec(e.target.value)}
              placeholder={tr('例如 0 8 * * *', 'e.g. 0 8 * * *')}
            />
          </div>
          <div>
            <Label htmlFor="rs-tz">{tr('时区', 'Timezone')}</Label>
            <Input
              id="rs-tz"
              value={timezone}
              onChange={(e) => setTimezone(e.target.value)}
              placeholder={tr('例如 UTC 或 Asia/Shanghai', 'e.g. UTC or Asia/Shanghai')}
            />
          </div>
        </div>

        <div>
          <Label htmlFor="rs-scope">{tr('范围', 'Scope')}</Label>
          <Select
            id="rs-scope"
            label={tr('范围', 'Scope')}
            className="w-full"
            value={scope}
            onValueChange={(v) => setScope(String(v))}
            options={scopeOptions}
          />
        </div>

        <div>
          <Label htmlFor="rs-channels">{tr('通知渠道 id（逗号分隔）', 'Notification channel IDs (comma separated)')}</Label>
          <Input
            id="rs-channels"
            value={channels}
            onChange={(e) => setChannels(e.target.value)}
            placeholder={tr('例如 1, 3（渠道在「设置」里建）', 'e.g. 1, 3 (channels live in Settings)')}
          />
          <p className="mt-1 text-[11px] text-zinc-500">
            {tr(
              '渠道 id 取自「设置 → 通知渠道」。不填就没有人收到推送（投递记为"未配置渠道"）。',
              'IDs come from Settings → Notification channels. Without them nobody is notified (delivery is recorded as "no channels").',
            )}
          </p>
        </div>

        {error ? (
          <p role="alert" className="text-xs text-red-300">
            {error}
          </p>
        ) : null}
      </form>
    </Modal>
  );
}

/** EditScheduleModal 改一条排期的名称 / 时区 / 启停（只发改动过的字段）。 */
function EditScheduleModal({
  schedule,
  busy,
  error,
  onClose,
  onSubmit,
}: {
  schedule: ReportSchedule;
  busy: boolean;
  error: string;
  onClose(): void;
  onSubmit(next: { name: string; timezone: string; enabled: boolean }): void;
}) {
  const { tr } = useI18n();
  const [name, setName] = useState(schedule.name);
  const [timezone, setTimezone] = useState(schedule.timezone);
  const [enabled, setEnabled] = useState(schedule.enabled);

  return (
    <Modal
      open
      onClose={onClose}
      size="md"
      title={tr(`编辑排期 #${schedule.id}`, `Edit schedule #${schedule.id}`)}
      footer={
        <div className="flex items-center justify-end gap-2">
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            {tr('取消', 'Cancel')}
          </Button>
          <Button variant="primary" type="submit" form="report-schedule-edit" disabled={busy}>
            {busy ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
          </Button>
        </div>
      }
    >
      <form
        id="report-schedule-edit"
        className="space-y-3"
        onSubmit={(event) => {
          event.preventDefault();
          onSubmit({ name, timezone, enabled });
        }}
      >
        <div className="rounded border border-zinc-800 bg-zinc-900/40 p-3 text-[11px] text-zinc-400">
          <div className="font-mono">
            {tr(...(REPORT_TYPE_LABELS[schedule.kind] ?? [schedule.kind, schedule.kind]))} ·{' '}
            {schedule.scope_key}
          </div>
          <div className="mt-1">
            {tr('周期与范围建好之后不可改（要改就停用旧的、建一条新的）。', 'Kind and scope cannot change after creation: disable this one and create a new one.')}
          </div>
        </div>

        <div>
          <Label htmlFor="rse-name">{tr('名称', 'Name')}</Label>
          <Input id="rse-name" value={name} onChange={(e) => setName(e.target.value)} />
        </div>

        <div>
          <Label htmlFor="rse-tz">{tr('时区', 'Timezone')}</Label>
          <Input id="rse-tz" value={timezone} onChange={(e) => setTimezone(e.target.value)} />
        </div>

        <div>
          <Label htmlFor="rse-enabled">{tr('启用', 'Enabled')}</Label>
          <Select
            id="rse-enabled"
            label={tr('启用', 'Enabled')}
            className="w-full"
            value={enabled ? 'on' : 'off'}
            onValueChange={(v) => setEnabled(String(v) === 'on')}
            options={[
              { value: 'on', label: tr('启用（按排期自动发）', 'Enabled (send on schedule)') },
              { value: 'off', label: tr('停用', 'Disabled') },
            ]}
          />
        </div>

        {error ? (
          <p role="alert" className="text-xs text-red-300">
            {error}
          </p>
        ) : null}
      </form>
    </Modal>
  );
}

/** TriggerModal 手动触发一次 ad_hoc（窗口由调用方给，上限 366 天）。 */
function TriggerModal({
  busy,
  error,
  scopeOptions,
  onClose,
  onSubmit,
}: {
  busy: boolean;
  error: string;
  scopeOptions: { value: string; label: string }[];
  onClose(): void;
  onSubmit(draft: { from: string; to: string; scope: string }): void;
}) {
  const { tr } = useI18n();
  const [from, setFrom] = useState('');
  const [to, setTo] = useState('');
  const [scope, setScope] = useState('all');
  const [localError, setLocalError] = useState('');

  return (
    <Modal
      open
      onClose={onClose}
      size="md"
      title={tr('手动触发专项报表', 'Trigger an ad hoc report')}
      footer={
        <div className="flex items-center justify-end gap-2">
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            {tr('取消', 'Cancel')}
          </Button>
          <Button variant="primary" type="submit" form="report-trigger-form" disabled={busy}>
            {busy ? tr('触发中…', 'Triggering…') : tr('触发', 'Trigger')}
          </Button>
        </div>
      }
    >
      <form
        id="report-trigger-form"
        className="space-y-3"
        onSubmit={(event) => {
          event.preventDefault();
          if (!from || !to) {
            setLocalError(tr('起止时间都必填', 'Both start and end are required'));
            return;
          }
          const fromMs = new Date(from).getTime();
          const toMs = new Date(to).getTime();
          if (Number.isNaN(fromMs) || Number.isNaN(toMs)) {
            setLocalError(tr('时间格式无法识别', 'Unrecognised date format'));
            return;
          }
          if (fromMs >= toMs) {
            setLocalError(tr('开始时间必须早于结束时间', 'The start must be earlier than the end'));
            return;
          }
          if (toMs - fromMs > MAX_WINDOW_DAYS * 24 * 3600 * 1000) {
            setLocalError(
              tr(`窗口最多 ${MAX_WINDOW_DAYS} 天`, `The window may not exceed ${MAX_WINDOW_DAYS} days`),
            );
            return;
          }
          setLocalError('');
          onSubmit({ from, to, scope });
        }}
      >
        <div className="grid gap-3 sm:grid-cols-2">
          <div>
            <Label htmlFor="rt-from">{tr('开始（本地时间）', 'From (local time)')}</Label>
            <Input id="rt-from" type="datetime-local" value={from} onChange={(e) => setFrom(e.target.value)} />
          </div>
          <div>
            <Label htmlFor="rt-to">{tr('结束（本地时间）', 'To (local time)')}</Label>
            <Input id="rt-to" type="datetime-local" value={to} onChange={(e) => setTo(e.target.value)} />
          </div>
        </div>

        <div>
          <Label htmlFor="rt-scope">{tr('范围', 'Scope')}</Label>
          <Select
            id="rt-scope"
            label={tr('范围', 'Scope')}
            className="w-full"
            value={scope}
            onValueChange={(v) => setScope(String(v))}
            options={scopeOptions}
          />
        </div>

        <p className="text-[11px] text-zinc-500">
          {tr(
            '同一窗口重复触发不会再生成第二份（幂等返回既有跑批）。专项跑批没有排期，因此没有渠道，重发会被拒。',
            'Triggering the same window again does not create a second report (it returns the existing run). Ad hoc runs have no schedule, hence no channels, so redelivery is refused.',
          )}
        </p>

        {localError ? (
          <p role="alert" className="text-xs text-red-300">
            {localError}
          </p>
        ) : null}
        {error ? (
          <p role="alert" className="text-xs text-red-300">
            {error}
          </p>
        ) : null}
      </form>
    </Modal>
  );
}
