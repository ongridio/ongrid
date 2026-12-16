import { useCallback, useEffect, useMemo, useState } from 'react';
import { Download, Gauge, Lock, RefreshCw } from 'lucide-react';
import {
  Button,
  Card,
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
  Textarea,
} from '@/components/ui';
import { Modal } from '@/components/Modal';
import { useI18n } from '@/i18n/locale';
import {
  getPerformance,
  listPerformanceLocks,
  lockPerformance,
  exportPerformanceCsv,
  type PerfAdditive,
  type PerfDimension,
  type PerfLockRow,
  type PerfMetrics,
  type PerformanceView,
} from '@/api/mechops';
import { useMechopsPermissions } from '@/store/mechopsPermissions';
import { InTableEmpty, KpiCard, MeTable, PageEmpty, blockState, errorText, formatTime } from './_shared';

/**
 * 绩效五维（T-54 / FR-704）。
 *
 * 这一页的三件事，各自对应一条验收：
 *
 *   ① **五维矩阵**（中心 / 班组 / 外委 / 供应商 / 制造商 × 六指标）
 *      五个维度是同一份工单切片的五次分组，所以「五个维度的合计逐列相等」。
 *      页面**把它算出来并显示**（`totalsAgree`）—— 只在响应里断言的不变量，
 *      用户看不见；而"报表说 92%、绩效页说 91%"正是要防的那件事。
 *   ② **锁定**（POST /performance/locks）。锁 = 快照冻结，不是"一个布尔值"：
 *      「锁定后不可改」只有在"读过的那份数被存下来了"时才成立。已锁的周期
 *      页面上不再显示"锁定"按钮（重复锁是 409），只显示锁的时刻。
 *   ③ **导出留痕**（GET /performance/export）。未锁也允许导出，所以文件名带
 *      `-live` 后缀 —— 导出的那份数自己就能看出它是实时数还是快照数。
 *
 * 还有一件容易漏的：**`drift`**。锁定之后窗口内仍可能被人补录/改动（事实还在
 * 变），裁决是"这些单算下一期、不重开锁"，但**必须看得见** —— 否则月报说 92%
 * 而现场说"那周我又补了 5 张单"，就没人知道差异从哪来。
 *
 * ⚠️ **V 角色（只读现场）没有 `mechops:performance:list`**，进这一页走的是
 * `MechopsPageGuard` 的整页 403 空态（PRD P0-3.1/3.2：V 不能看绩效）。
 * 本页**不自己写一套 403** —— 区域级的 forbidden 只为"权限接口抖了一下、守卫
 * fail-open"的那种情况兜底。
 */

/**
 * ⚠️ 这一页**刻意不用 `menuCanWrite` 门禁按钮**。
 *
 * 绩效/报表的 13 条路由（含 5 条写路由）全挂在 `mechops:performance:list` 上：
 * 键面冻结在 45 个，没有 `performance:write`；`performance:list` 事实上是 A/S
 * 专属键（D/V/F 都没有）。`menuCanWrite` 的推导式是"把 :list 换成 :write"，
 * 在这里会算出一个**不存在的键** → can_write 恒 false → 连管理员都看不见"锁定"
 * 按钮。真正要保护的是"V 不能看绩效、不能导出"，那两件事在键级就已经拒绝
 * （整页 403 + 一条 denied 审计），按钮层再判一次只会制造一个假 disabled。
 */
const LOCK_PAGE_SIZE = 20;

const DIM_LABELS: Record<string, [string, string]> = {
  center: ['中心', 'Centre'],
  team: ['班组', 'Team'],
  contractor: ['外委', 'Contractor'],
  supplier: ['供应商', 'Supplier'],
  manufacturer: ['制造商', 'Manufacturer'],
};

/** 哨兵桶的中文名。后端已经给了 label，这里只是 label 缺失时的兜底。 */
const BUCKET_FALLBACK: Record<string, [string, string]> = {
  __unassigned__: ['未登记', 'Unassigned'],
  __self__: ['自有', 'In-house'],
  __unknown__: ['未知', 'Unknown'],
};

/** bpText 把万分比渲染成百分比；null = 没有样本（不是 0%）。 */
function bpText(bp: number | null | undefined): string {
  if (bp === null || bp === undefined) return '—';
  return `${(bp / 100).toFixed(2)}%`;
}

/** minutesText 渲染平均处置时长；null = 没有已处置单（不是 0 分钟）。 */
function minutesText(minutes: number | null | undefined): string {
  if (minutes === null || minutes === undefined) return '—';
  return `${minutes}`;
}

/**
 * totalsAgree 复核"五维之和 = 总量"。
 *
 * 服务端在锁定那一刻用两条算法路径对过账（分组求和 vs 独立 SQL 总量），这里
 * 用浏览器能看见的那一份再对一次：**五个维度的 total 必须逐列相等**。比较的是
 * JSON 串而不是逐字段手写 —— 手写一张字段清单会漏掉新加的列，而漏掉的列恰恰
 * 是最容易不等的那个。
 */
function totalsAgree(dims: PerfDimension[]): boolean {
  if (dims.length === 0) return true;
  const first = JSON.stringify([dims[0].total.additive, dims[0].total.metrics]);
  return dims.every((dim) => JSON.stringify([dim.total.additive, dim.total.metrics]) === first);
}

export default function MeChopsPerformance() {
  const { tr } = useI18n();
  const perm = useMechopsPermissions();

  const [tab, setTab] = useState<'matrix' | 'locks'>('matrix');
  // 默认填当月（YYYY-MM）：后端 ParsePerfPeriod 要求 period 必填，空串会 400；
  // 之前默认空 → 进页面第一屏就是「请求被拒绝」，而标签还写着"留空 = 当期"。
  const [period, setPeriod] = useState(() => {
    const d = new Date();
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}`;
  });
  const [scope, setScope] = useState('all');

  const [view, setView] = useState<PerformanceView | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>(null);

  const [locks, setLocks] = useState<PerfLockRow[]>([]);
  const [locksTotal, setLocksTotal] = useState(0);
  const [locksPage, setLocksPage] = useState(0);
  const [locksLoading, setLocksLoading] = useState(false);
  const [locksError, setLocksError] = useState<unknown>(null);
  const [locksLoaded, setLocksLoaded] = useState(false);

  const [lockOpen, setLockOpen] = useState(false);
  const [lockNote, setLockNote] = useState('');
  const [locking, setLocking] = useState(false);
  const [lockError, setLockError] = useState('');
  const [exportError, setExportError] = useState('');
  const [notice, setNotice] = useState('');

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const data = await getPerformance({ period: period.trim() || undefined, scope: scope || undefined });
      setView(data);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [period, scope]);

  const loadLocks = useCallback(async (page = 0) => {
    setLocksLoading(true);
    try {
      const data = await listPerformanceLocks({ page: page + 1, page_size: LOCK_PAGE_SIZE });
      setLocks(data.items ?? []);
      setLocksTotal(data.total ?? 0);
      setLocksPage(page);
      setLocksError(null);
      setLocksLoaded(true);
    } catch (err) {
      setLocksError(err);
      setLocksLoaded(true);
    } finally {
      setLocksLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  // 已锁周期是第二个数据块，进 Tab 才拉（一条无关接口的失败不该污染首屏）。
  useEffect(() => {
    if (tab === 'locks' && !locksLoaded) void loadLocks(0);
  }, [tab, locksLoaded, loadLocks]);

  /** scopeOptions 是调用者有权的中心（`/permissions/me` 的 doms），加一个"全部"。 */
  const scopeOptions = useMemo(() => {
    const doms = perm.view?.doms ?? [];
    return [
      { value: 'all', label: tr('全部中心', 'All centres') },
      ...doms.map((dom) => ({ value: `dom:${dom}`, label: dom })),
    ];
  }, [perm.view, tr]);

  const state = blockState({ error, rowCount: view ? view.dimensions.length : 0, loading });
  const locksState = blockState({ error: locksError, rowCount: locks.length, loading: locksLoading });
  const agree = useMemo(() => (view ? totalsAgree(view.dimensions) : true), [view]);

  async function submitLock() {
    if (!view) return;
    setLocking(true);
    setLockError('');
    try {
      const res = await lockPerformance({
        period: view.period_key,
        scope: view.scope_key,
        note: lockNote.trim(),
      });
      setLockOpen(false);
      setLockNote('');
      setNotice(
        tr(
          `已锁定 ${res.period_key} / ${res.scope_key}（写入 ${res.buckets} 行快照），此后该周期的数不再变`,
          `Locked ${res.period_key} / ${res.scope_key} (${res.buckets} snapshot rows); the numbers no longer change`,
        ),
      );
      setLocksLoaded(false);
      await load();
      if (tab === 'locks') void loadLocks(0);
    } catch (err) {
      // 409 是最常见的失败（别人刚锁过）：原话展示，不吞掉，也不清空备注。
      setLockError(errorText(err));
    } finally {
      setLocking(false);
    }
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('绩效', 'Performance')}
        subtitle={tr(
          '五个维度（中心 / 班组 / 外委 / 供应商 / 制造商）各自给出同样的六项指标；锁定即冻结快照，锁定后不可改',
          'Five dimensions (centre / team / contractor / supplier / manufacturer) each report the same six metrics. Locking freezes a snapshot that cannot be changed afterwards',
        )}
        actions={
          <>
            <Button variant="ghost" onClick={() => void load()} disabled={loading}>
              <RefreshCw size={14} className="mr-1" />
              {tr('刷新', 'Refresh')}
            </Button>
            {/*
              导出：走浏览器跳转（与台账/可用率导出同一做法）。未锁也允许导出 ——
              那是最容易被当成"正式结论"带走的一份数，最该留痕（后端记审计）。
            */}
            <Button
              variant="outline"
              onClick={() => {
                setExportError('');
                void exportPerformanceCsv({
                  period: period.trim() || undefined,
                  scope: scope || undefined,
                }).catch((err: unknown) => setExportError(err instanceof Error ? err.message : String(err)));
              }}
            >
              <Download size={14} className="mr-1" />
              {tr('导出 CSV', 'Export CSV')}
            </Button>
            {exportError ? <span className="text-[11px] text-red-300">{exportError}</span> : null}
            <Button
              variant="primary"
              disabled={!view || view.locked}
              onClick={() => {
                setLockError('');
                setLockOpen(true);
              }}
            >
              <Lock size={14} className="mr-1" />
              {tr('锁定该周期', 'Lock this period')}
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

        <div className="flex flex-wrap items-end gap-3">
          <div className="w-56">
            <Label htmlFor="perf-period">{tr('周期（默认当月，可填 2026-11 / 2026-W46 / 2026-11-10）', 'Period (defaults to this month; 2026-11 / 2026-W46 / 2026-11-10)')}</Label>
            <Input
              id="perf-period"
              value={period}
              onChange={(e) => setPeriod(e.target.value)}
              placeholder={tr('2026-11 / 2026-W46 / 2026-11-10', '2026-11 / 2026-W46 / 2026-11-10')}
            />
          </div>
          <div className="w-52">
            <Label htmlFor="perf-scope">{tr('范围', 'Scope')}</Label>
            <Select
              id="perf-scope"
              label={tr('范围', 'Scope')}
              className="w-full"
              value={scope}
              onValueChange={(v) => setScope(String(v))}
              options={scopeOptions}
            />
          </div>
          <Button onClick={() => void load()} disabled={loading}>
            {loading ? tr('加载中…', 'Loading…') : tr('查询', 'Apply')}
          </Button>
        </div>

        {state === 'forbidden' ? (
          <PageEmpty
            reason="forbidden"
            error={error}
            title={tr('无权查看绩效', 'No access to performance')}
            hint={tr(
              '这是权限问题，不是没有数据：当前账号在该中心没有 mechops:performance:list（403）。V 角色不持这个键，换一个管理员或值班账号就能看到。',
              'This is a permission problem, not missing data: this account has no mechops:performance:list in that centre (403). The field role does not hold this key; a manager or duty account would see it.',
            )}
          />
        ) : state === 'error' ? (
          <PageEmpty
            reason="error"
            error={error}
            action={
              <Button variant="ghost" onClick={() => void load()}>
                {tr('重试', 'Retry')}
              </Button>
            }
          />
        ) : state === 'loading' || !view ? null : (
          <>
            {/* —— 口径条：这是实时数还是快照数、锁过没有、锁后有没有人动过 —— */}
            <div className="flex flex-wrap items-center gap-2 text-[11px] text-zinc-400">
              <Chip tone={view.locked ? 'success' : 'warning'} dense>
                {view.locked
                  ? tr('已锁快照', 'Locked snapshot')
                  : tr('实时聚合（未锁定）', 'Live aggregation (not locked)')}
              </Chip>
              <span className="font-mono">{view.period_key}</span>
              <span className="font-mono">{view.scope_key}</span>
              <span>
                {tr('口径时刻', 'As of')} {formatTime(view.as_of)}
              </span>
              {view.locked ? (
                <span>
                  {tr('锁定于', 'Locked at')} {formatTime(view.locked_at ?? undefined)}
                  {view.locked_by ? ` · #${view.locked_by}` : ''}
                </span>
              ) : null}
              {view.availability_clipped ? (
                <Chip tone="warning" dense>
                  {tr('可用率被保留期截断', 'Availability clipped by retention')}
                </Chip>
              ) : null}
              {view.labeled_ratio.den > 0 ? (
                <span>
                  {tr('返修率分母覆盖', 'Rework denominator cover')} {bpText(view.labeled_ratio.rate_bp)}（
                  {view.labeled_ratio.num}/{view.labeled_ratio.den}）
                </span>
              ) : (
                <span>{tr('窗口内没有标注，返修率无分母', 'No labels in the window, so rework has no denominator')}</span>
              )}
            </div>

            {/* 锁后 drift：事实还在变，必须看得见（裁决 D-2）。 */}
            {view.drift.stale ? (
              <div
                role="status"
                className="rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200"
              >
                {tr(
                  `锁定后窗口内又有 ${view.drift.orders} 张工单被改动（口径时刻 ${formatTime(view.drift.since ?? undefined)}）。这些改动不进本期快照，按裁决算下一期。`,
                  `${view.drift.orders} work orders changed after the lock (as of ${formatTime(view.drift.since ?? undefined)}). Those changes do not enter this snapshot; they count in the next period.`,
                )}
              </div>
            ) : null}

            <Tabs value={tab} onValueChange={(v) => setTab(String(v) as 'matrix' | 'locks')}>
              <TabsList className="mb-4">
                <TabsTrigger value="matrix">
                  <Gauge size={14} />
                  {tr('五维矩阵', 'Five-dimension matrix')}
                </TabsTrigger>
                <TabsTrigger value="locks">
                  <Lock size={14} />
                  {tr('已锁周期', 'Locked periods')}
                </TabsTrigger>
              </TabsList>

              <TabsContent value="matrix" className="space-y-4">
                <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
                  <KpiCard
                    label={tr('接报（含取消）', 'Received (incl. cancelled)')}
                    value={view.cohort.received}
                    hint={tr(
                      `有效 ${view.cohort.effective} · 取消 ${view.cohort.cancelled}`,
                      `${view.cohort.effective} effective · ${view.cohort.cancelled} cancelled`,
                    )}
                  />
                  <KpiCard
                    label={tr('及时率', 'Timeliness')}
                    value={bpText(view.metrics.timeliness.rate_bp)}
                    hint={`${view.metrics.timeliness.num}/${view.metrics.timeliness.den}`}
                  />
                  <KpiCard
                    label={tr('修复率', 'Repair rate')}
                    value={bpText(view.metrics.repair.rate_bp)}
                    hint={`${view.metrics.repair.num}/${view.metrics.repair.den}`}
                  />
                  <KpiCard
                    label={tr('返修率', 'Rework rate')}
                    value={bpText(view.metrics.rework.rate_bp)}
                    hint={`${view.metrics.rework.num}/${view.metrics.rework.den}`}
                  />
                  <KpiCard
                    label={tr('平均处置时长（分钟）', 'Mean handling time (min)')}
                    value={minutesText(view.metrics.handle.minutes)}
                    hint={`${view.metrics.handle.num} / ${view.metrics.handle.den}`}
                  />
                  <KpiCard
                    label={tr('可用率', 'Availability')}
                    value={bpText(view.metrics.availability.rate_bp)}
                    hint={`${view.metrics.availability.num}/${view.metrics.availability.den}`}
                  />
                </div>

                <div className="flex flex-wrap items-center gap-2 text-xs">
                  <Chip tone={agree ? 'success' : 'danger'} dense>
                    {agree
                      ? tr('五维合计一致（五维之和 = 总量）', 'All five totals agree (sum = total)')
                      : tr('五维合计不一致', 'The five totals disagree')}
                  </Chip>
                  <span className="text-zinc-500">
                    {tr(
                      '每个维度的"合计"都等于该维度各桶之和；五个维度的合计必须逐列相等。',
                      'Each dimension total is the sum of its buckets; the five totals must be identical column by column.',
                    )}
                  </span>
                </div>

                {view.dimensions.length === 0 ? (
                  <PageEmpty
                    reason="empty"
                    title={tr('该周期没有工单', 'No work orders in this period')}
                    hint={tr(
                      '窗口内没有工单时，五个维度都为空 —— 这不等于"五维之和 = 总量"为假。',
                      'With no work orders in the window all five dimensions are empty; that is not a proof failure.',
                    )}
                  />
                ) : (
                  view.dimensions.map((dim) => (
                    <Card key={dim.dim} className="p-3">
                      <div className="mb-2 flex flex-wrap items-center gap-2">
                        <span className="text-sm font-medium text-zinc-100">
                          {tr(...(DIM_LABELS[dim.dim] ?? [dim.label, dim.label]))}
                        </span>
                        <span className="font-mono text-[11px] text-zinc-500">{dim.dim}</span>
                        <span className="text-[11px] text-zinc-500">
                          {tr(`${dim.buckets.length} 个桶`, `${dim.buckets.length} buckets`)}
                        </span>
                      </div>
                      <MeTable
                        head={[
                          tr('桶', 'Bucket'),
                          tr('接报', 'Received'),
                          tr('及时率', 'Timeliness'),
                          tr('修复率', 'Repair'),
                          tr('返修率', 'Rework'),
                          tr('平均处置（分钟）', 'Mean handling (min)'),
                          tr('可用率', 'Availability'),
                        ]}
                        empty={
                          <InTableEmpty
                            title={tr('该维度没有桶', 'No buckets in this dimension')}
                            hint={tr(
                              '窗口内没有带这个维度属性的工单',
                              'No work order in the window carries this dimension',
                            )}
                          />
                        }
                      >
                        {dim.buckets.map((bucket) => (
                          <PerfRow
                            key={`${dim.dim}-${bucket.bucket}`}
                            label={
                              bucket.label ||
                              tr(...(BUCKET_FALLBACK[bucket.bucket] ?? [bucket.bucket, bucket.bucket]))
                            }
                            additive={bucket.additive}
                            metrics={bucket.metrics}
                          />
                        ))}
                        {dim.buckets.length > 0 ? (
                          <PerfRow
                            label={tr('合计', 'Total')}
                            additive={dim.total.additive}
                            metrics={dim.total.metrics}
                            emphasis
                          />
                        ) : null}
                      </MeTable>
                    </Card>
                  ))
                )}
              </TabsContent>

              <TabsContent value="locks" className="space-y-3">
                {locksState === 'ready' ? (
                  <MeTable
                    head={[
                      tr('周期', 'Period'),
                      tr('范围', 'Scope'),
                      tr('锁定时刻', 'Locked at'),
                      tr('锁定人', 'Locked by'),
                      tr('快照行数', 'Snapshot rows'),
                      tr('口径时刻', 'As of'),
                    ]}
                  >
                    {locks.map((row) => (
                      <tr
                        key={`${row.period_key}-${row.scope_key}`}
                        className="border-b border-zinc-800/40 last:border-0"
                      >
                        <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-300">
                          {row.period_key}
                        </td>
                        <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                          {row.scope_key}
                        </td>
                        <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-400">
                          {formatTime(row.locked_at ?? undefined)}
                        </td>
                        <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">
                          {row.locked_by ? `#${row.locked_by}` : '—'}
                        </td>
                        <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">
                          {row.buckets}
                        </td>
                        <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">
                          {formatTime(row.as_of ?? undefined)}
                        </td>
                      </tr>
                    ))}
                  </MeTable>
                ) : locksState === 'loading' ? null : (
                  <PageEmpty
                    reason={
                      locksState === 'error' ? 'error' : locksState === 'forbidden' ? 'forbidden' : 'empty'
                    }
                    error={locksError}
                    title={
                      locksState === 'empty'
                        ? tr('还没有锁定过任何周期', 'No period has been locked yet')
                        : undefined
                    }
                    hint={
                      locksState === 'empty'
                        ? tr(
                            '锁定会把这个周期的五维数写成快照，之后不可改 —— 这是"考核数不再变"的唯一方式。',
                            'Locking writes this period\'s five dimensions as a snapshot that cannot change — the only way the numbers stop moving.',
                          )
                        : undefined
                    }
                    action={
                      locksState === 'error' ? (
                        <Button variant="ghost" onClick={() => void loadLocks(locksPage)}>
                          {tr('重试', 'Retry')}
                        </Button>
                      ) : undefined
                    }
                  />
                )}

                <PaginationFooter
                  page={locksPage}
                  pageSize={LOCK_PAGE_SIZE}
                  shown={locks.length}
                  total={locksTotal}
                  loading={locksLoading}
                  onPageChange={(next) => void loadLocks(next)}
                />
              </TabsContent>
            </Tabs>
          </>
        )}
      </div>

      {lockOpen && view ? (
        <Modal
          open
          onClose={() => setLockOpen(false)}
          size="md"
          title={tr('锁定该周期', 'Lock this period')}
          footer={
            <div className="flex items-center justify-end gap-2">
              <Button variant="ghost" onClick={() => setLockOpen(false)} disabled={locking}>
                {tr('取消', 'Cancel')}
              </Button>
              <Button variant="primary" onClick={() => void submitLock()} disabled={locking}>
                {locking ? tr('锁定中…', 'Locking…') : tr('确认锁定', 'Lock')}
              </Button>
            </div>
          }
        >
          <div className="space-y-3">
            <div className="rounded border border-zinc-800 bg-zinc-900/40 p-3 text-xs text-zinc-300">
              <div className="font-mono">
                {view.period_key} · {view.scope_key}
              </div>
              <div className="mt-1 text-zinc-500">
                {tr(
                  '锁 = 快照冻结。写入后这个周期的数不可改；之后补录的工单按裁决算下一期。',
                  'Locking freezes a snapshot. Once written the numbers cannot change; later back-filled orders count in the next period.',
                )}
              </div>
            </div>
            <div>
              <Label htmlFor="perf-lock-note">{tr('备注（可选，进审计）', 'Note (optional, audited)')}</Label>
              <Textarea
                id="perf-lock-note"
                value={lockNote}
                onChange={(e) => setLockNote(e.target.value)}
                rows={2}
              />
            </div>
            {lockError ? (
              <p role="alert" className="text-xs text-red-300">
                {lockError}
              </p>
            ) : null}
          </div>
        </Modal>
      ) : null}
    </div>
  );
}

/**
 * PerfRow 是一个桶（或合计）在六指标上的六个格子。
 *
 * 六列的取值都从 `metrics` 派生，但「接报」取 `additive.received`（可加基数）——
 * 两者应当相等，而可加基数才是"五维之和"那条不变量的那一列。
 */
function PerfRow({
  label,
  additive,
  metrics,
  emphasis,
}: {
  label: string;
  additive: PerfAdditive;
  metrics: PerfMetrics;
  emphasis?: boolean;
}) {
  const { tr } = useI18n();
  const cls = emphasis ? 'bg-zinc-900/40 font-medium text-zinc-200' : 'text-zinc-300';
  return (
    <tr className="border-b border-zinc-800/40 last:border-0">
      <td className={`whitespace-nowrap px-3 py-2 text-xs ${cls}`}>
        {label}
        {emphasis ? (
          <span className="ml-2 text-[10px] font-normal text-zinc-500">
            {tr('各桶之和', 'sum of buckets')}
          </span>
        ) : null}
      </td>
      <td className={`whitespace-nowrap px-3 py-2 text-right font-mono text-[11px] ${cls}`}>
        {additive.received}
      </td>
      <td className={`whitespace-nowrap px-3 py-2 text-right font-mono text-[11px] ${cls}`}>
        {bpText(metrics.timeliness.rate_bp)}
      </td>
      <td className={`whitespace-nowrap px-3 py-2 text-right font-mono text-[11px] ${cls}`}>
        {bpText(metrics.repair.rate_bp)}
      </td>
      <td className={`whitespace-nowrap px-3 py-2 text-right font-mono text-[11px] ${cls}`}>
        {bpText(metrics.rework.rate_bp)}
      </td>
      <td className={`whitespace-nowrap px-3 py-2 text-right font-mono text-[11px] ${cls}`}>
        {minutesText(metrics.handle.minutes)}
      </td>
      <td className={`whitespace-nowrap px-3 py-2 text-right font-mono text-[11px] ${cls}`}>
        {bpText(metrics.availability.rate_bp)}
      </td>
    </tr>
  );
}
