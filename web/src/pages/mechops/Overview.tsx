import { useCallback, useEffect, useMemo, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { CartesianGrid, Line, LineChart, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts';
import { Button, PageHeader, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import { chartTooltipStyle, chartTooltipLabelStyle } from '@/lib/chartTheme';
import {
  availability, exportAvailabilityCsv, listAlerts, listOrders, listResourceTypes, listSites, statusOverview,
  resourceTypeLabelPair,
  type AvailabilityPoint, type Incident, type Overview, type ResourceType, type WorkOrder,
} from '@/api/mechops';
import {
  KpiCard, LevelChip, MeTable, InTableEmpty, PageEmpty, StaleBanner, StatusChip, OrderStatusChip, blockState,
  buildTypeLabelMap, relativeTime, formatTime,
} from './_shared';

// 曲线配色与 apm 页面共用同一组色值：同一个产品里两套图表配色，运维会以为是
// 两种不同的度量。
const TREND_COLORS = ['#6366f1', '#0ea5e9', '#d97706', '#10b981', '#a855f7', '#e11d48'];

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
  const [exportError, setExportError] = useState('');
  // r44 / P2-02③：类型名以**目录**为准（与台账页同一份映射），否则总览会说
  // "车道设备"、台账说"车道设备(自定义)"，同一个东西两个名字。目录拉不到时
  // 退化成 resourceTypeLabelPair（内置表）—— 不让筛选/渲染因为一个目录请求挂掉。
  const [types, setTypes] = useState<ResourceType[]>([]);
  const typeLabels = useMemo(() => buildTypeLabelMap(types), [types]);

  useEffect(() => {
    let alive = true;
    listResourceTypes({ page_size: 50 })
      .then((r) => { if (alive) setTypes(r.items ?? []); })
      .catch(() => { if (alive) setTypes([]); });
    return () => { alive = false; };
  }, []);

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
  // R-01: the overview reconciles with the ledger — total includes unknown and
  // retired assets, and data_trust is computed over (known + unknown), retired
  // excluded. "known" is what the availability number is actually measured on.
  const known = Math.round((kpi.online ?? 0) + (kpi.degraded ?? 0) + (kpi.offline ?? 0));
  const unknownCount = Math.round(kpi.unknown ?? 0);
  const retiredCount = Math.round(kpi.retired ?? 0);
  const trustPct = kpi.data_trust_pct ?? 0;

  // 趋势曲线的宽表整形：API 给的是长表 (bucket, key, pct)，recharts 要宽表。
  //
  // 刻意不做「总计」序列：可用率是比率，只有各分组的 pct、没有各自样本数时，
  // 总量 **不能** 由平均 pct 得出（Σup / Σdenom ≠ mean(pct)，分组样本量不等时
  // 会明显偏）。想要一条总计曲线，得让后端返回一个带计数的汇总行，那是数据
  // 契约的事；在这里用平均值糊一条看着对的线，比没有这条线更坏。
  const trend = useMemo(() => {
    const buckets = Array.from(
      new Set(availabilityRows.map((r) => r.bucket).filter(Boolean) as string[])
    ).sort();
    if (buckets.length === 0) return null;
    const keys = Array.from(new Set(availabilityRows.map((r) => r.key)));
    const byBucket = new Map<string, Record<string, string | number>>();
    for (const b of buckets) byBucket.set(b, { bucket: b });
    for (const r of availabilityRows) {
      if (!r.bucket) continue;
      byBucket.get(r.bucket)![r.key] = r.availability_pct;
    }
    return { rows: buckets.map((b) => byBucket.get(b)!), keys };
  }, [availabilityRows]);

  // 曲线图例的名称也要与表格同一套（目录 → 内置表），否则同一条曲线在图上叫
  // "lane_device"、在表里叫"车道设备"。
  const seriesLabel = (key: string) =>
    groupBy === 'type'
      ? tr(...(typeLabels.get(key) ?? resourceTypeLabelPair(key)))
      : key || tr('全部', 'All');

  // KPI 卡在 data 为空时渲染 0，和 /mechops/screen 一样属于伪数据：首次拉取
  // 失败时整块换成错误卡，轮询失败则保留上一轮真实数字并标注可能已过期。
  const pageState = blockState({ error, rowCount: data ? 1 : 0, loading, hasFilters: filtered });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('机电运维总览', 'MechOps Overview')}
        // r44 / P2-02①：副标题里的"九类"是写死的（目录加了 4 类之后它就是在说谎）。
        subtitle={tr('机电资源健康、告警与处置进度', 'Health, alerts and dispatch progress across asset classes')}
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
        <div className="grid grid-cols-2 gap-3 lg:grid-cols-4 xl:grid-cols-7">
          <KpiCard
            label={tr('台账资源', 'Ledger assets')}
            value={Math.round(kpi.total ?? 0)}
            hint={tr(`已纳采 ${known} · 未知 ${unknownCount} · 退役 ${retiredCount}`, `Collected ${known} · unknown ${unknownCount} · retired ${retiredCount}`)}
          />
          <KpiCard label={tr('在线', 'Online')} value={Math.round(kpi.online ?? 0)} />
          <KpiCard label={tr('降级', 'Degraded')} value={Math.round(kpi.degraded ?? 0)} />
          <KpiCard label={tr('离线', 'Offline')} value={Math.round(kpi.offline ?? 0)} />
          <KpiCard
            label={tr('可用率', 'Availability')}
            value={`${(kpi.availability_pct ?? 0).toFixed(1)}%`}
            hint={`${tr(`按已纳采 ${known} 台计算 · 数据可信度 ${trustPct.toFixed(1)}%`, `Over ${known} collected · trust ${trustPct.toFixed(1)}%`)}${data?.computed_at ? ` · ${formatTime(data.computed_at)}` : ''}`}
          />
          <KpiCard label={tr('不可用 FA 数', 'Unavailable FAs')} value={Math.round(kpi.unavailable_fa_count ?? 0)} />
          <KpiCard label={tr('在办症状', 'Open symptoms')} value={Math.round(kpi.open_symptom_count ?? 0)} />
        </div>

        <section className="min-w-0">
          {/* r44 / P2-02②：标题跟着"这一屏到底有几类"走（目录加类就跟着变，
              不再写死"九类"）。
              修复轮 D-6：**一行都没有时不写「0 类资源健康」** —— 汇总还没产出时
              那句话读起来像"这台平台上没有任何资源"，而真相是"状态工人还没跑完
              第一轮"。没数就不报数。 */}
          <h2 className="mb-2 text-sm font-medium text-zinc-300">
            {(data?.by_type ?? []).length > 0
              ? tr(`${(data?.by_type ?? []).length} 类资源健康`, `Health by asset class (${(data?.by_type ?? []).length})`)
              : tr('资源健康', 'Health by asset class')}
          </h2>
          <MeTable head={[tr('资源类型', 'Type'), tr('合计', 'Total'), tr('在线', 'Online'), tr('降级', 'Degraded'), tr('离线', 'Offline'), tr('未知', 'Unknown'), tr('退役', 'Retired')]}>
            {(data?.by_type ?? []).length === 0 ? (
              <SubEmpty filtered={filtered}
                title={tr('暂无状态汇总', 'No summary yet')}
                hint={tr('状态判定 worker 完成首轮汇总后展示', 'Shown after the first summary pass')} />
            ) : (
              (data?.by_type ?? []).map((row) => {
                // r44 / P2-02③：目录名（与台账页同名）→ 内置表（含 T-02 新增的
                // 四类，lane_device / gantry_device 等不再显示成机器码）→ 原样。
                const label = typeLabels.get(row.resource_type) ?? resourceTypeLabelPair(row.resource_type);
                return (
                  <tr key={row.resource_type} className="border-b border-zinc-800/40 last:border-0">
                    <td className="px-3 py-2 text-zinc-200">{tr(label[0], label[1])}</td>
                    <td className="px-3 py-2 tabular-nums text-zinc-300">{row.total}</td>
                    <td className="px-3 py-2 tabular-nums text-emerald-300">{row.online}</td>
                    <td className="px-3 py-2 tabular-nums text-amber-300">{row.degraded}</td>
                    <td className="px-3 py-2 tabular-nums text-red-300">{row.offline}</td>
                    <td className="px-3 py-2 tabular-nums text-zinc-400">{row.unknown}</td>
                    <td className="px-3 py-2 tabular-nums text-zinc-500">{row.retired ?? 0}</td>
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
                setExportError('');
                void exportAvailabilityCsv({
                  granularity, group_by: groupBy, section_code: section || undefined,
                }).catch((err: unknown) => setExportError(err instanceof Error ? err.message : String(err)));
              }}>{tr('导出 CSV', 'Export CSV')}</Button>
              {exportError ? <span className="text-[11px] text-red-300">{exportError}</span> : null}
            </div>
          </div>
          {/* 趋势曲线：只在后端真的分桶时出现（有 bucket）。不分桶时这一块
              隐藏 —— 单点画不出趋势，画出来只是一条无意义的水平线。 */}
          {trend ? (
            <div className="mb-3 h-56 w-full" data-testid="availability-trend">
              <ResponsiveContainer width="100%" height="100%">
                <LineChart data={trend.rows} margin={{ left: 0, right: 12, top: 5, bottom: 0 }}>
                  <CartesianGrid stroke="rgb(var(--border))" strokeDasharray="3 3" />
                  <XAxis dataKey="bucket" tick={{ fontSize: 10, fill: 'rgb(var(--text-muted))' }} minTickGap={24} />
                  {/* 下界跟着数据走：可用率实际长期在 99% 附近，固定 0~100 会把
                      所有曲线压在顶端一条线上，波动看不出来。上界仍是 100。 */}
                  <YAxis
                    width={46}
                    domain={[(min: number) => Math.max(0, Math.floor(min) - 1), 100]}
                    tick={{ fontSize: 10, fill: 'rgb(var(--text-muted))' }}
                    tickFormatter={(v: number) => `${v}%`}
                  />
                  <Tooltip
                    contentStyle={chartTooltipStyle}
                    labelStyle={chartTooltipLabelStyle}
                    formatter={(value: number, name: string) => [`${value.toFixed(2)}%`, name]}
                  />
                  {trend.keys.map((k, i) => (
                    // connectNulls 刻意关掉：某天某个分组没有样本时线要断开。
                    // 连起来看着漂亮，但那是把「没采到数」画成了「一直正常」。
                    <Line key={k} type="monotone" dataKey={k} name={seriesLabel(k)}
                      stroke={TREND_COLORS[i % TREND_COLORS.length]} strokeWidth={1.5}
                      dot={false} connectNulls={false} isAnimationActive={false} />
                  ))}
                </LineChart>
              </ResponsiveContainer>
            </div>
          ) : null}
          <MeTable head={trend
            ? [tr('时间', 'Bucket'), tr('分组', 'Group'), tr('可用率', 'Availability'), tr('MTBF', 'MTBF'), tr('MTTR', 'MTTR'), tr('响应 P95', 'Ack P95')]
            : [tr('分组', 'Group'), tr('可用率', 'Availability'), tr('MTBF', 'MTBF'), tr('MTTR', 'MTTR'), tr('响应 P95', 'Ack P95')]}>
            {availabilityRows.length === 0 ? (
              <SubEmpty filtered={filtered}
                title={tr('暂无可用率数据', 'No availability data')}
                hint={tr('状态历史累积后按天/周/月汇总', 'Rolled up from status history once it accumulates')} />
            ) : availabilityRows.map((row) => {
              // key 必须带上 bucket：分桶后同一个分组会按时间出现多行，只用
              // row.key 会让 React 拿到重复 key（列表错位/丢行，且只在控制台警告）。
              const rowKey = `${row.bucket ?? ''}|${row.key}`;
              return (
                <tr key={rowKey} className="border-b border-zinc-800/40 last:border-0">
                  {trend ? (
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-400">{row.bucket}</td>
                  ) : null}
                  <td className="px-3 py-2 text-zinc-200">{seriesLabel(row.key)}</td>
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

        {/* 口径说明必须与后端 SQL 一致（store/status.go 的 Availability）。
            这句话原来写的是「maintenance / unknown / retired 不计入分母」，
            ISSUE-04 修完之后 unknown 是**计入分母、不计入分子**的 —— 页面留着
            旧说法会让运维按错的口径解读数字，而数字本身是对的，最难查。 */}
        <div className="text-[11px] text-zinc-600">
          {tr('说明：台账资源 = 台账全部在册资产（含未知与退役）；可用率按已纳采设备计算（分子 online+degraded，分母不含 unknown/退役）；数据可信度 = 已纳采 ÷（已纳采 + 未知），退役不计入。',
            'Ledger assets = every asset on the ledger (including unknown and retired). Availability is measured on collected assets only (up = online+degraded; unknown/retired excluded). Data trust = collected ÷ (collected + unknown); retired excluded.')}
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
