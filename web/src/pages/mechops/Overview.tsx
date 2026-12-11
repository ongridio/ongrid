import { useCallback, useEffect, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { Button, PageHeader, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import {
  availability, availabilityExportUrl, listAlerts, listOrders, listSites, statusOverview,
  RESOURCE_TYPE_LABELS,
  type AvailabilityPoint, type Incident, type Overview, type WorkOrder,
} from '@/api/mechops';
import { KpiCard, LevelChip, MeTable, InTableEmpty, PageEmpty, StaleBanner, StatusChip, OrderStatusChip, blockState, relativeTime, formatTime } from './_shared';

// Overview — 总览：KPI + 九类资源健康 + 最新告警 + 处置进度。
// Reads /status/overview (the derived summary table), never the raw current
// snapshot table, so a 73k-asset install does not full-scan on every poll.
export default function MeChopsOverview() {
  const { tr } = useI18n();
  const [data, setData] = useState<Overview | null>(null);
  const [alerts, setAlerts] = useState<Incident[]>([]);
  const [orders, setOrders] = useState<WorkOrder[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [section, setSection] = useState('');
  const [sections, setSections] = useState<{ code: string; label: string }[]>([]);
  // FR-304 报表：按类型/路段分组、日/周/月粒度。默认 7 天窗口由后端补，前端
  // 只送 granularity 与 group_by。
  const [groupBy, setGroupBy] = useState<'type' | 'section'>('type');
  const [granularity, setGranularity] = useState<'day' | 'week' | 'month'>('day');
  const [availabilityRows, setAvailabilityRows] = useState<AvailabilityPoint[]>([]);
  const [loading, setLoading] = useState(true);

  const load = useCallback(async () => {
    try {
      const [ov, al, od, av] = await Promise.all([
        statusOverview(section || undefined),
        listAlerts({ page: 1, page_size: 8, status: 'open' }),
        listOrders({ page: 1, page_size: 6 }),
        availability({ granularity, group_by: groupBy, section_code: section || undefined }),
      ]);
      setData(ov);
      setAlerts(al.items ?? []);
      setOrders(od.items ?? []);
      setAvailabilityRows(av.items ?? []);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [section, groupBy, granularity]);

  useEffect(() => { void load(); }, [load]);
  usePoll(load, 30000);

  // 路段下拉取自点位树的路段层。之前是两个写死的示例值（G3/G35），在真实
  // 部署上要么选不到本路段、要么选了个不存在的路段。失败不阻塞页面。
  useEffect(() => {
    let alive = true;
    listSites({ page: 1, page_size: 100, site_type: 'section' })
      .then((res) => {
        if (!alive) return;
        setSections((res.items ?? []).map((s) => ({
          code: s.section_code || s.site_code,
          label: s.name_zh || s.site_code,
        })));
      })
      .catch(() => { /* filter options only */ });
    return () => { alive = false; };
  }, []);

  const kpi = data?.kpi ?? {};
  // 路段筛选会同时收窄 KPI 与三张子表，是这一页唯一的筛选维度（空值 = 全部路段）。
  const filtered = section !== '';
  // KPI 卡在 data 为空时渲染 0，和 /mechops/screen 一样属于伪数据：首次拉取
  // 失败时整块换成错误卡，轮询失败则保留上一轮真实数字并标注可能已过期。
  const pageState = blockState({ error, rowCount: data ? 1 : 0, loading, hasFilters: filtered });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('机电运维总览', 'MechOps Overview')}
        subtitle={tr('九类机电资源健康、告警与处置进度', 'Health, alerts and dispatch progress across 9 asset classes')}
        actions={
          <>
            <Select value={section} onValueChange={setSection} className="w-40" aria-label={tr('路段筛选', 'Section filter')}>
              <option value="">{tr('全部路段', 'All sections')}</option>
              {sections.map((s) => (
                <option key={s.code} value={s.code}>{s.label}</option>
              ))}
            </Select>
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
          </>
        }
      />

      <div className="space-y-4 px-6 py-5">
        {pageState === 'ready' && error ? <StaleBanner error={error} /> : null}
        {pageState === 'error' || pageState === 'forbidden' ? (
          <PageEmpty
            reason={pageState}
            error={error}
            action={<Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>}
          />
        ) : pageState === 'loading' ? null : (
        <>
        <div className="grid grid-cols-2 gap-3 lg:grid-cols-5">
          <KpiCard label={tr('纳管资源', 'Managed assets')} value={Math.round(kpi.total ?? 0)} />
          <KpiCard label={tr('在线', 'Online')} value={Math.round(kpi.online ?? 0)} />
          <KpiCard label={tr('降级', 'Degraded')} value={Math.round(kpi.degraded ?? 0)} />
          <KpiCard label={tr('离线', 'Offline')} value={Math.round(kpi.offline ?? 0)} />
          <KpiCard
            label={tr('可用率', 'Availability')}
            value={`${(kpi.availability_pct ?? 0).toFixed(1)}%`}
            hint={data?.computed_at ? `${tr('数据时间', 'Computed')} ${formatTime(data.computed_at)}` : undefined}
          />
        </div>

        <section className="min-w-0">
          <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('九类资源健康', 'Health by asset class')}</h2>
          <MeTable head={[tr('资源类型', 'Type'), tr('合计', 'Total'), tr('在线', 'Online'), tr('降级', 'Degraded'), tr('离线', 'Offline'), tr('未知', 'Unknown')]}>
            {(data?.by_type ?? []).length === 0 ? (
              <SubEmpty filtered={filtered}
                title={tr('暂无状态汇总', 'No summary yet')}
                hint={tr('状态判定 worker 完成首轮汇总后展示', 'Shown after the first summary pass')} />
            ) : (
              (data?.by_type ?? []).map((row) => {
                const label = RESOURCE_TYPE_LABELS[row.resource_type] ?? [row.resource_type, row.resource_type];
                return (
                  <tr key={row.resource_type} className="border-b border-zinc-800/40 last:border-0">
                    <td className="px-3 py-2 text-zinc-200">{tr(label[0], label[1])}</td>
                    <td className="px-3 py-2 tabular-nums text-zinc-300">{row.total}</td>
                    <td className="px-3 py-2 tabular-nums text-emerald-300">{row.online}</td>
                    <td className="px-3 py-2 tabular-nums text-amber-300">{row.degraded}</td>
                    <td className="px-3 py-2 tabular-nums text-red-300">{row.offline}</td>
                    <td className="px-3 py-2 tabular-nums text-zinc-400">{row.unknown}</td>
                  </tr>
                );
              })
            )}
          </MeTable>
        </section>

        <div className="grid gap-4 lg:grid-cols-2">
          <section className="min-w-0">
            <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('实时告警', 'Live alerts')}</h2>
            <MeTable head={[tr('级别', 'Level'), tr('标题', 'Title'), tr('状态', 'Status'), tr('最近触发', 'Last fired')]}>
              {alerts.length === 0 ? (
                <SubEmpty filtered={filtered} title={tr('当前无未关闭告警', 'No open alerts')} />
              ) : alerts.map((a) => {
                const lv = (() => {
                  try { return JSON.parse(a.labels_json)?.mechops_priority as string | undefined; } catch { return undefined; }
                })();
                return (
                  <tr key={a.id} className="border-b border-zinc-800/40 last:border-0">
                    <td className="px-3 py-2"><LevelChip level={lv ?? 'P3'} /></td>
                    <td className="max-w-[220px] truncate px-3 py-2 text-zinc-200" title={a.title}>{a.title}</td>
                    <td className="px-3 py-2"><StatusChip status={a.status === 'open' ? 'offline' : 'degraded'} /></td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{relativeTime(a.last_fired_at, tr)}</td>
                  </tr>
                );
              })}
            </MeTable>
          </section>

          <section className="min-w-0">
            <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('处置进度', 'Dispatch progress')}</h2>
            <MeTable head={[tr('工单号', 'Order'), tr('级别', 'Level'), tr('状态', 'Status'), tr('创建', 'Created')]}>
              {orders.length === 0 ? (
                <SubEmpty filtered={filtered}
                  title={tr('暂无工单', 'No work orders')}
                  hint={tr('值班员在告警详情人工建单', 'Created manually from an alert')} />
              ) : orders.map((o) => (
                <tr key={o.id} className="border-b border-zinc-800/40 last:border-0">
                  <td className="px-3 py-2 font-mono text-xs text-zinc-300">{o.order_no}</td>
                  <td className="px-3 py-2"><LevelChip level={o.level_code} /></td>
                  <td className="px-3 py-2"><OrderStatusChip status={o.status} /></td>
                  <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{relativeTime(o.created_at, tr)}</td>
                </tr>
              ))}
            </MeTable>
          </section>
        </div>
        <section className="min-w-0">
          <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-sm font-medium text-zinc-300">{tr('可用率与 SLA', 'Availability & SLA')}</h2>
            <div className="flex flex-wrap items-center gap-2">
              <Select value={groupBy} onValueChange={(v) => setGroupBy(v as 'type' | 'section')}
                className="w-32" aria-label={tr('分组维度', 'Group by')}
                options={[
                  { value: 'type', label: tr('按类型', 'By type') },
                  { value: 'section', label: tr('按路段', 'By section') },
                ]} />
              <Select value={granularity} onValueChange={(v) => setGranularity(v as 'day' | 'week' | 'month')}
                className="w-28" aria-label={tr('统计粒度', 'Granularity')}
                options={[
                  { value: 'day', label: tr('按天', 'Daily') },
                  { value: 'week', label: tr('按周', 'Weekly') },
                  { value: 'month', label: tr('按月', 'Monthly') },
                ]} />
              <Button variant="ghost" onClick={() => {
                window.location.href = availabilityExportUrl({
                  granularity, group_by: groupBy, section_code: section || undefined,
                });
              }}>{tr('导出 CSV', 'Export CSV')}</Button>
            </div>
          </div>
          <MeTable head={[tr('分组', 'Group'), tr('可用率', 'Availability'), tr('MTBF', 'MTBF'), tr('MTTR', 'MTTR'), tr('响应 P95', 'Ack P95')]}>
            {availabilityRows.length === 0 ? (
              <SubEmpty filtered={filtered}
                title={tr('暂无可用率数据', 'No availability data')}
                hint={tr('状态历史累积后按天/周/月汇总', 'Rolled up from status history once it accumulates')} />
            ) : availabilityRows.map((row) => {
              const label = groupBy === 'type'
                ? tr(...(RESOURCE_TYPE_LABELS[row.key] ?? [row.key, row.key] as [string, string]))
                : row.key || tr('全部', 'All');
              return (
                <tr key={row.key} className="border-b border-zinc-800/40 last:border-0">
                  <td className="px-3 py-2 text-zinc-200">{label}</td>
                  <td className={`px-3 py-2 tabular-nums ${row.availability_pct >= 99 ? 'text-emerald-300' : row.availability_pct >= 95 ? 'text-amber-300' : 'text-red-300'}`}>
                    {row.availability_pct.toFixed(2)}%
                  </td>
                  <td className="px-3 py-2 tabular-nums text-zinc-300">{row.mtbf_hours.toFixed(1)} h</td>
                  <td className="px-3 py-2 tabular-nums text-zinc-300">{Math.round(row.mttr_minutes)} min</td>
                  <td className="px-3 py-2 tabular-nums text-zinc-300">{Math.round(row.ack_p95_seconds)} s</td>
                </tr>
              );
            })}
          </MeTable>
        </section>

        <div className="text-[11px] text-zinc-600">
          {tr('说明：可用率分子为 online+degraded，maintenance / unknown / retired 不计入分母。',
            'Availability counts online+degraded as up; maintenance / unknown / retired are excluded from the denominator.')}
        </div>
        </>
        )}
      </div>
    </div>
  );
}

/**
 * SubEmpty renders one table's empty row. Within a ready page only two states
 * apply: no-result when the section filter is active, empty otherwise — the
 * page-level error/forbidden/loading states replace the whole content area
 * before any table renders, so they never reach here.
 */
function SubEmpty({ filtered, title, hint }: { filtered: boolean; title: string; hint?: string }) {
  if (filtered) return <InTableEmpty reason="no-result" />;
  return <InTableEmpty reason="empty" title={title} hint={hint} />;
}
