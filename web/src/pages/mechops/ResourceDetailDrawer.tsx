import { useCallback, useEffect, useMemo, useState } from 'react';
import { X } from 'lucide-react';
import { Link } from 'react-router-dom';
import {
  Button, Chip, Dialog, DialogContent, DialogTitle, Input, Label, Select, Tabs, TabsContent, TabsList, TabsTrigger, Textarea,
} from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { Sparkline } from '@/components/Sparkline';
import {
  auditByResource, createResourceChange, getResource, getResourceContext, listMetricDefs, listResourceChanges, listResources, queryMetrics,
  CODE_STATE_LABELS, STD_STATUS_LABELS, isPendingCodeDraft,
  CHANGE_TYPE_LABELS, VERIFY_STATE_LABELS, STATUS_LABELS,
  type AssetChange, type AssetChangeType, type MeResource, type MetricDef, type ResourceContext, type ResourceTimeline,
} from '@/api/mechops';
import { QrPrintBlock } from './QrPrintBlock';
import { BindCollectDialog } from './BindCollectDialog';
import { LifecycleChip, StatusChip, errorText, formatTime } from './_shared';
import { hasObjActForDom, useMechopsPermissions } from '@/store/mechopsPermissions';

// ---------------------------------------------------------------------------
// ResourceDetailDrawer — 设备台账的右侧详情抽屉（FR-102 / FR-702）
//
// 为什么从「页内面板」改成抽屉：时间线原先插在列表上方，页面下滚后点一行
// 名称，面板开在视口外（r40 实测 top=-936），用户以为点击没反应。抽屉不改变
// 列表滚动位置，并把生命周期、变更记录、资产信息收在同一个容器里。
//
// 三个 tab 各自独立加载、独立失败：时间线依赖审计/指标（Prometheus），
// 变更记录依赖 asset_changes 表，资产信息只用行数据；任何一块失败都不该
// 把整张抽屉变成错误页。
//
// 审计留痕按权限裁剪（UAT-07 B / O-11）：`GET /audit/resource/{id}` 的守卫是
// `mechops:audit:list`，S/V 按 PRD §2.4 不持有它 —— 抽屉却无条件去取，于是
// 一打开详情就在「状态与变更」下渲染一行红色 forbidden。这不是错误，是权限
// 事实，所以 canAudit=false 时**根本不发请求**、并改一行弱化说明；同一个
// tab 里的趋势（metric-defs / status metrics）与「变更记录」
// （resources:list）都照常。canAudit 按**这台设备的中心**判（QA-2）：
// `hasObjActForDom(permsView, current.dom, AUDIT_OBJ_ACT)` —— 并集里有
// `audit:list` 不代表在**这个中心**有（在 A 中心是 S、B 中心是 V 的账号就是
// 那个反例）。view=null 时仍 fail-open，与菜单/按钮同一口径：这一层只是省一次
// 必然 403 的请求，真正的拦截在服务端。
// ---------------------------------------------------------------------------

/** AUDIT_OBJ_ACT is the route guard key of GET /audit/resource/{id}. */
const AUDIT_OBJ_ACT = 'mechops:audit:list';

type Translator = (zh: string, en: string) => string;

const REACHABILITY_LABELS: Record<string, [string, string]> = {
  reachable: ['可达', 'Reachable'],
  unreachable: ['不可达', 'Unreachable'],
  unknown: ['未知', 'Unknown'],
};

const HEALTH_LABELS: Record<string, [string, string]> = {
  healthy: ['正常', 'Healthy'],
  degraded: ['降级', 'Degraded'],
  unhealthy: ['异常', 'Unhealthy'],
  unknown: ['未知', 'Unknown'],
};

const AVAILABILITY_LABELS: Record<string, [string, string]> = {
  available: ['可用', 'Available'],
  down: ['不可用', 'Down'],
  unknown: ['未知', 'Unknown'],
};

/** AUDIT_ACTION_LABELS translates the ledger audit codes shown on the timeline. */
const AUDIT_ACTION_LABELS: Record<string, [string, string]> = {
  mechops_resource_create: ['创建资产', 'Asset created'],
  mechops_resource_update: ['编辑资产', 'Asset edited'],
  mechops_resource_delete: ['删除资产', 'Asset deleted'],
  mechops_resource_lifecycle: ['生命周期变更', 'Lifecycle changed'],
  mechops_resource_qr_print: ['打印二维码', 'QR printed'],
  mechops_status_manual: ['人工置态', 'Manual status'],
  mechops_asset_change_create: ['登记变更', 'Change recorded'],
  mechops_resources_export: ['导出台账', 'Ledger exported'],
  mechops_resources_import: ['导入台账', 'Ledger imported'],
};

function enumLabel(map: Record<string, [string, string]>, code?: string): string {
  if (!code) return '—';
  const pair = map[code];
  return pair ? pair[0] : code;
}

/** TimelineItem is one merged row; kind drives the label and colour. */
type TimelineItem = {
  key: string;
  at: string;
  kind: 'status' | 'audit';
  title: string;
  detail: string;
  actionCode?: string;
};

function statusPair(code: string): [string, string] {
  return STATUS_LABELS[code] ?? [code, code];
}

const COLLECT_STATE_LABELS: Record<string, [string, string]> = {
  running: ['采集中', 'Collecting'],
  failed: ['采集失败', 'Failed'],
  stopped: ['已停用', 'Stopped'],
};

function collectStatePair(code?: string): [string, string] {
  if (!code) return ['未纳采', 'Not bound'];
  return COLLECT_STATE_LABELS[code] ?? [code, code];
}

/** mergeTimeline interleaves audit rows and status transitions, newest first. */
function mergeTimeline(timeline: ResourceTimeline | null, tr: Translator): TimelineItem[] {
  if (!timeline) return [];
  const out: TimelineItem[] = [];
  for (const h of timeline.status_history ?? []) {
    const from = h.from_status ? tr(...statusPair(h.from_status)) : '—';
    const to = tr(...statusPair(h.to_status));
    out.push({
      key: `s-${h.id}`, at: h.observed_at, kind: 'status',
      title: `${from} → ${to}`,
      detail: [h.reason_code, h.source].filter(Boolean).join(' · '),
    });
  }
  for (const a of timeline.audit ?? []) {
    const pair = AUDIT_ACTION_LABELS[a.action];
    out.push({
      key: `a-${a.id}`, at: a.occurred_at, kind: 'audit',
      title: pair ? tr(pair[0], pair[1]) : a.action,
      detail: [a.status, a.user_email].filter(Boolean).join(' · '),
      actionCode: pair ? a.action : undefined,
    });
  }
  out.sort((x, y) => Date.parse(y.at) - Date.parse(x.at));
  return out.slice(0, 40);
}

function InfoRow({ label, value, mono = false }: { label: string; value?: string | null; mono?: boolean }) {
  return (
    <div className="flex items-baseline justify-between gap-4 border-b border-zinc-800/50 py-1.5 last:border-b-0">
      <dt className="shrink-0 text-[11px] text-zinc-500">{label}</dt>
      <dd className={`min-w-0 break-words text-right text-xs text-zinc-300 ${mono ? 'font-mono' : ''}`}>
        {value && value.trim() !== '' ? value : '—'}
      </dd>
    </div>
  );
}

function dateOnly(v?: string): string {
  if (!v) return '';
  return v.length >= 10 ? v.slice(0, 10) : v;
}

function ipPort(r: MeResource): string {
  const ip = (r.ip ?? '').trim();
  if (!ip) return '';
  return r.port ? `${ip}:${r.port}` : ip;
}

export type ResourceDetailDrawerProps = {
  resource: MeResource;
  /** Resolved labels from the page's catalog/site tree (so the drawer stays pure). */
  typeLabel?: string;
  subtypeLabel?: string;
  siteLabel?: string;
  /** mechops:resources:write — gates mutation UI inside the drawer. */
  canWrite: boolean;
  /** mechops:collect:write — gates the inline "bind collection" dialog. */
  canBindCollect?: boolean;
  onClose: () => void;
  /** Called after a change/lifecycle action so the page can refresh the list. */
  onChanged?: () => void;
};

export function ResourceDetailDrawer({
  resource,
  typeLabel,
  subtypeLabel,
  siteLabel,
  canWrite,
  canBindCollect = false,
  onClose,
  onChanged,
}: ResourceDetailDrawerProps) {
  const { tr } = useI18n();
  const { view: permsView } = useMechopsPermissions();
  const [current, setCurrent] = useState<MeResource>(resource);
  // QA-2：按**这台设备的中心**求值（并集不够 —— 见文件头）。`current` 必须已经
  // 声明（上面那一行）：这条不能提到 useState 之前。
  const canAudit = hasObjActForDom(permsView, current.dom, AUDIT_OBJ_ACT);

  // Timeline + trend state
  const [timeline, setTimeline] = useState<ResourceTimeline | null>(null);
  const [timelineLoading, setTimelineLoading] = useState(false);
  const [timelineError, setTimelineError] = useState<unknown>(null);
  const [metrics, setMetrics] = useState<MetricDef[]>([]);
  const [metricName, setMetricName] = useState('');
  const [trend, setTrend] = useState<number[]>([]);
  const [trendError, setTrendError] = useState('');

  // Changes state
  const [changes, setChanges] = useState<AssetChange[]>([]);
  const [changesLoading, setChangesLoading] = useState(false);
  const [changesError, setChangesError] = useState<unknown>(null);
  const [changeType, setChangeType] = useState<AssetChangeType>('reconfig');
  const [newResourceId, setNewResourceId] = useState('');
  const [changeReason, setChangeReason] = useState('');
  const [downtimeMinutes, setDowntimeMinutes] = useState('');
  const [creating, setCreating] = useState(false);
  const [changeError, setChangeError] = useState('');
  const [changeNotice, setChangeNotice] = useState('');
  const [replaceCandidates, setReplaceCandidates] = useState<MeResource[]>([]);

  // R-03: cross-module context (FA / open alerts / in-flight orders / collect)
  const [ctx, setCtx] = useState<ResourceContext | null>(null);
  const [ctxError, setCtxError] = useState<unknown>(null);
  const [bindOpen, setBindOpen] = useState(false);
  const [ctxNotice, setCtxNotice] = useState('');

  useEffect(() => {
    setCurrent(resource);
  }, [resource]);

  // Load timeline + metric dictionary whenever the drawer points at a new asset.
  //
  // O-11: 没有 mechops:audit:list 时 auditByResource 直接不发（它必然 403，
  // 而那一行的红色 forbidden 会被读成"系统坏了"）。指标词典与趋势不分权限：
  // 它们的守卫是 resources:list / status:metrics，S/V 可用。
  useEffect(() => {
    let alive = true;
    setTimeline(null);
    setTimelineError(null);
    setTimelineLoading(true);
    setMetrics([]);
    setMetricName('');
    setTrend([]);
    setTrendError('');
    Promise.all([
      canAudit ? auditByResource(current.id) : Promise.resolve(null),
      listMetricDefs({ resource_type: current.resource_type, page: 1, page_size: 100 }).catch(() => null),
    ])
      .then(([tl, defs]) => {
        if (!alive) return;
        setTimeline(tl);
        const list = defs?.items ?? [];
        setMetrics(list);
        if (list.length > 0) setMetricName(list[0].metric_name);
      })
      .catch((err) => { if (alive) setTimelineError(err); })
      .finally(() => { if (alive) setTimelineLoading(false); });
    return () => { alive = false; };
  }, [current.id, current.resource_type, current.dom, canAudit]);

  // Trend: last 6 hours, 60s step. Failure only degrades the trend area.
  useEffect(() => {
    if (!metricName) return;
    let alive = true;
    const to = new Date();
    const from = new Date(to.getTime() - 6 * 3600 * 1000);
    queryMetrics({
      resource_id: current.id, metric_name: metricName,
      from: from.toISOString(), to: to.toISOString(), step: 60,
    })
      .then((res) => {
        if (!alive) return;
        const values = res.series?.[0]?.values ?? [];
        setTrend(values.map((v) => v.Value));
        setTrendError('');
      })
      .catch((err) => { if (alive) setTrendError(errorText(err)); });
    return () => { alive = false; };
  }, [current.id, metricName]);

  const loadChanges = useCallback(async () => {
    setChangesLoading(true);
    try {
      const res = await listResourceChanges(current.id, { page: 1, page_size: 20 });
      setChanges(res.items ?? []);
      setChangesError(null);
    } catch (err) {
      setChangesError(err);
    } finally {
      setChangesLoading(false);
    }
  }, [current.id]);

  useEffect(() => { void loadChanges(); }, [loadChanges]);

  const loadContext = useCallback(async () => {
    try {
      const res = await getResourceContext(current.id);
      setCtx(res);
      setCtxError(null);
      if (res.collect) {
        setCurrent((prev) => ({
          ...prev,
          collect_state: res.collect?.state,
          collect_failure_reason: res.collect?.failure_reason,
          collect_last_at: res.collect?.last_collect_at,
        }));
      }
    } catch (err) {
      setCtxError(err);
    }
  }, [current.id]);

  useEffect(() => {
    setCtx(null);
    setCtxError(null);
    setCtxNotice('');
    setBindOpen(false);
    void loadContext();
  }, [loadContext]);

  // Replace needs the list of possible replacement devices (same type, same
  // page-sized sample). Loaded only when the operator picks 换机.
  useEffect(() => {
    if (changeType !== 'replace') return;
    let alive = true;
    listResources({ resource_type: current.resource_type, page_size: 200 })
      .then((res) => {
        if (!alive) return;
        setReplaceCandidates((res.items ?? []).filter((r) => r.id !== current.id && r.lifecycle_state !== 'retired'));
      })
      .catch(() => { if (alive) setReplaceCandidates([]); });
    return () => { alive = false; };
  }, [changeType, current.id, current.resource_type]);

  const items = useMemo(() => mergeTimeline(timeline, tr), [timeline, tr]);

  async function refreshCurrent() {
    try {
      const fresh = await getResource(current.id);
      setCurrent(fresh);
    } catch {
      /* keep the last known row; the list refresh below will still run */
    }
  }

  async function submitChange() {
    const reason = changeReason.trim();
    if (changeType === 'replace' && !newResourceId) {
      setChangeError(tr('换机必须选择新设备', 'Pick the replacement device'));
      return;
    }
    if ((changeType === 'replace' || changeType === 'retire') && !reason) {
      setChangeError(tr('换机与退役必须填写原因，便于事后追溯', 'A reason is required for replace and retire changes'));
      return;
    }
    const minutes = downtimeMinutes.trim();
    if (minutes !== '' && (!Number.isFinite(Number(minutes)) || Number(minutes) < 0)) {
      setChangeError(tr('停机分钟必须是不小于 0 的数字', 'Downtime must be a non-negative number'));
      return;
    }
    setCreating(true);
    setChangeError('');
    setChangeNotice('');
    try {
      await createResourceChange(current.id, {
        change_type: changeType,
        ...(changeType === 'replace' ? { new_resource_id: Number(newResourceId) } : {}),
        reason,
        ...(minutes !== '' ? { downtime_minutes: Number(minutes) } : {}),
      });
      setChangeNotice(tr('变更已登记', 'Change recorded'));
      setChangeReason('');
      setNewResourceId('');
      setDowntimeMinutes('');
      await Promise.all([loadChanges(), refreshCurrent()]);
      onChanged?.();
    } catch (err) {
      setChangeError(errorText(err));
    } finally {
      setCreating(false);
    }
  }

  const changeTypeOptions = (Object.keys(CHANGE_TYPE_LABELS) as AssetChangeType[]).map((key) => {
    const pair = CHANGE_TYPE_LABELS[key];
    return { value: key, label: tr(pair[0], pair[1]) };
  });

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent placement="right" className="!max-w-2xl overflow-y-auto p-4">
        <div className="mb-3 flex items-start justify-between gap-3">
          <div className="min-w-0">
            <DialogTitle className="truncate text-base font-semibold text-zinc-100">{tr('资源详情', 'Asset details')} · {current.name}</DialogTitle>
            <div className="mt-0.5 font-mono text-[11px] text-zinc-500">
              {current.resource_code} · {current.site_code || '—'}
            </div>
            <div className="mt-2 flex flex-wrap items-center gap-2">
              <StatusChip status={current.status} />
              <LifecycleChip state={current.lifecycle_state} />
              {/* FR-109：草稿资源的赋码状态。它不是运行状态、也不是生命周期 ——
                  是「这台设备拿不到正式主码」的第三件事，所以单列一枚徽标。 */}
              {isPendingCodeDraft(current) ? (
                <Chip tone="warning" dense data-testid="code-pending-badge">
                  {tr(CODE_STATE_LABELS.pending[0], CODE_STATE_LABELS.pending[1])}
                </Chip>
              ) : null}
            </div>
          </div>
          <Button variant="ghost" size="sm" aria-label={tr('关闭详情', 'Close details')} onClick={onClose}>
            <X size={14} />
          </Button>
        </div>

        {/* R-03: 360° summary strip — one glance at what this asset is doing
            across FA / alerts / orders / collection, each with a jump link. */}
        <div className="mb-3 grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
          <div className="rounded border border-zinc-800/70 px-2.5 py-2 text-[11px]">
            <div className="text-zinc-500">{tr('所属功能体', 'Functional asset')}</div>
            {ctx?.fa?.length ? (
              <div className="mt-1 min-w-0">
                {ctx.fa.slice(0, 2).map((f) => (
                  <Link key={f.id} to={`/mechops/functional-assets/${f.id}`}
                    className="block truncate font-mono text-zinc-200 hover:text-sky-300 hover:underline">
                    {f.fa_code} · {f.state}
                  </Link>
                ))}
                {ctx.fa.length > 2 ? <span className="text-zinc-500">+{ctx.fa.length - 2}</span> : null}
              </div>
            ) : <div className="mt-1 text-zinc-500">{tr('未归属', 'None')}</div>}
          </div>
          <div className="rounded border border-zinc-800/70 px-2.5 py-2 text-[11px]">
            <div className="text-zinc-500">{tr('未关闭告警', 'Open alerts')}</div>
            <Link to={`/mechops/alerts?resource_id=${current.id}`}
              className={`mt-1 block hover:underline ${ctx && ctx.open_alerts > 0 ? 'text-red-300' : 'text-zinc-300'}`}>
              {ctx ? ctx.open_alerts : '—'}
            </Link>
          </div>
          <div className="rounded border border-zinc-800/70 px-2.5 py-2 text-[11px]">
            <div className="text-zinc-500">{tr('在途工单', 'Open orders')}</div>
            <Link to={`/mechops/orders?resource_id=${current.id}`}
              className={`mt-1 block hover:underline ${ctx && ctx.open_orders > 0 ? 'text-amber-300' : 'text-zinc-300'}`}>
              {ctx ? ctx.open_orders : '—'}
            </Link>
          </div>
          <div className="rounded border border-zinc-800/70 px-2.5 py-2 text-[11px]">
            <div className="text-zinc-500">{tr('采集', 'Collection')}</div>
            <div className="mt-1 flex flex-wrap items-center gap-1.5">
              <span className={ctx?.collect ? (ctx.collect.state === 'running' ? 'text-emerald-300' : 'text-amber-300') : 'text-zinc-500'}>
                {tr(...collectStatePair(ctx?.collect?.state))}
              </span>
              {ctx?.collect ? (
                <Link to="/mechops/collect" className="text-zinc-500 hover:text-sky-300 hover:underline">
                  {tr(`Edge #${ctx.collect.edge_id}`, `Edge #${ctx.collect.edge_id}`)}
                </Link>
              ) : canBindCollect ? (
                <Button size="sm" variant="ghost" className="h-5 px-1.5 text-[11px]" onClick={() => setBindOpen(true)}>
                  {tr('绑定采集', 'Bind')}
                </Button>
              ) : null}
            </div>
          </div>
        </div>
        {ctxError ? (
          <p className="mb-2 text-[11px] text-amber-300">
            {tr(`跨模块上下文加载失败：${errorText(ctxError)}`, `Failed to load cross-module context: ${errorText(ctxError)}`)}
          </p>
        ) : null}
        {ctxNotice ? (
          <p role="status" className="mb-2 rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-1.5 text-[11px] text-emerald-200">
            {ctxNotice}
          </p>
        ) : null}

        <Tabs defaultValue="timeline">
          <TabsList>
            <TabsTrigger value="timeline">{tr('状态时间线', 'Status timeline')}</TabsTrigger>
            <TabsTrigger value="changes">{tr('变更记录', 'Changes')}</TabsTrigger>
            <TabsTrigger value="info">{tr('资产信息', 'Asset info')}</TabsTrigger>
          </TabsList>

          {/* ---------------- 状态时间线 ---------------- */}
          <TabsContent value="timeline" className="pt-3">
            <h3 className="text-sm font-medium text-zinc-200">{tr('资源时间线', 'Asset timeline')}</h3>
            <div className="mt-3 grid gap-4 md:grid-cols-[minmax(0,1fr)_180px]">
              <div className="min-w-0">
                <div className="mb-1 text-xs text-zinc-500">{tr('最近 6 小时趋势', 'Trend, last 6 hours')}</div>
                {metrics.length === 0 ? (
                  <p className="text-[11px] text-zinc-600">
                    {tr('该类型尚未登记指标，趋势不可用。', 'No metric is registered for this type yet — the trend is unavailable.')}
                  </p>
                ) : (
                  <div className="flex flex-wrap items-center gap-3">
                    <Select
                      value={metricName}
                      onValueChange={setMetricName}
                      className="w-56"
                      aria-label={tr('趋势指标', 'Trend metric')}
                      options={metrics.map((m) => ({ value: m.metric_name, label: m.metric_name }))}
                    />
                    {trendError ? (
                      <span className="text-[11px] text-amber-300">
                        {tr(`趋势取数失败：${trendError}`, `Trend query failed: ${trendError}`)}
                      </span>
                    ) : trend.length < 2 ? (
                      <span className="text-[11px] text-zinc-600">
                        {tr('该窗口内样本不足，画不出曲线', 'Not enough samples in this window to draw a line')}
                      </span>
                    ) : (
                      <Sparkline data={trend} width={180} height={36} ariaLabel={tr('指标趋势', 'Metric trend')} />
                    )}
                    <span className="text-[11px] text-zinc-600">
                      {tr(`样本 ${trend.length} 点`, `${trend.length} points`)}
                    </span>
                  </div>
                )}

                <div className="mb-1 mt-4 text-xs text-zinc-500">{tr('状态与变更', 'Status and changes')}</div>
                {!canAudit ? (
                  // 权限事实，不是错误：一行弱化说明，红色代价（forbidden）不出现。
                  <p className="text-[11px] text-zinc-600" data-testid="timeline-audit-no-permission">
                    {tr('当前账号没有审计查看权限（mechops:audit:list），状态时间线与变更留痕不展示。',
                      'This account lacks mechops:audit:list; the timeline and audit history are hidden.')}
                  </p>
                ) : timelineLoading ? (
                  <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
                ) : timelineError ? (
                  <p className="text-[11px] text-red-300">{errorText(timelineError)}</p>
                ) : items.length === 0 ? (
                  <p className="text-[11px] text-zinc-600">
                    {tr('该资源还没有状态变迁或台账变更记录。', 'No status transition or ledger change recorded for this asset yet.')}
                  </p>
                ) : (
                  <ul className="max-h-72 space-y-1 overflow-auto text-[11px]">
                    {items.map((it) => (
                      <li key={it.key} className="flex gap-2 text-zinc-400">
                        <span className="w-28 shrink-0 text-zinc-500">{formatTime(it.at)}</span>
                        <span className={`w-14 shrink-0 ${it.kind === 'status' ? 'text-sky-300' : 'text-zinc-300'}`}>
                          {it.kind === 'status' ? tr('状态', 'Status') : tr('变更', 'Change')}
                        </span>
                        <span className="min-w-0 flex-1 break-words">
                          <span className="text-zinc-300">{it.title}</span>
                          {it.actionCode ? <span className="ml-1 font-mono text-[10px] text-zinc-500">{it.actionCode}</span> : null}
                          {it.detail ? <span className="text-zinc-500"> · {it.detail}</span> : null}
                        </span>
                      </li>
                    ))}
                  </ul>
                )}
              </div>

              <div className="min-w-0 text-[11px] text-zinc-500">
                <div className="text-xs text-zinc-500">{tr('当前状态', 'Current status')}</div>
                <div className="mt-1"><StatusChip status={current.status} /></div>
                <div className="mt-3 space-y-1">
                  <div>{tr('可达性', 'Reachability')}：{enumLabel(REACHABILITY_LABELS, current.reachability)}</div>
                  <div>{tr('健康', 'Health')}：{enumLabel(HEALTH_LABELS, current.health)}</div>
                  <div>{tr('可用率', 'Availability')}：{enumLabel(AVAILABILITY_LABELS, current.availability)}</div>
                  <div>{tr('最近采集', 'Last seen')}：{formatTime(current.last_seen_at)}</div>
                </div>
              </div>
            </div>
          </TabsContent>

          {/* ---------------- 变更记录 ---------------- */}
          <TabsContent value="changes" className="pt-3">
            <div className="mb-2 flex items-center justify-between">
              <h3 className="text-sm font-medium text-zinc-200">{tr('变更记录', 'Change history')}</h3>
              <Button variant="ghost" size="sm" onClick={() => void loadChanges()}>
                {tr('刷新', 'Refresh')}
              </Button>
            </div>
            {canWrite ? (
              <div className="mb-4 rounded border border-zinc-800/70 p-3">
                <div className="mb-2 text-xs font-medium text-zinc-300">{tr('登记变更', 'Record a change')}</div>
                <div className="grid gap-3 sm:grid-cols-2">
                  <div>
                    <Label htmlFor="change-type">{tr('变更类型', 'Change type')}</Label>
                    <Select
                      id="change-type"
                      className="mt-1 w-full"
                      value={changeType}
                      onValueChange={(v) => { setChangeType(v as AssetChangeType); setChangeError(''); setChangeNotice(''); }}
                      options={changeTypeOptions}
                      aria-label={tr('变更类型', 'Change type')}
                    />
                  </div>
                  {changeType === 'replace' ? (
                    <div>
                      <Label htmlFor="change-new">{tr('新设备', 'Replacement asset')}</Label>
                      <Select
                        id="change-new"
                        className="mt-1 w-full"
                        value={newResourceId}
                        onValueChange={setNewResourceId}
                        options={[
                          { value: '', label: tr('请选择新设备', 'Pick the replacement') },
                          ...replaceCandidates.map((c) => ({ value: String(c.id), label: `${c.name} (${c.resource_code})` })),
                        ]}
                        aria-label={tr('新设备', 'Replacement asset')}
                      />
                    </div>
                  ) : null}
                  <div>
                    <Label htmlFor="change-downtime">{tr('停机分钟', 'Downtime (min)')}</Label>
                    <Input
                      id="change-downtime"
                      className="mt-1"
                      type="number"
                      min={0}
                      value={downtimeMinutes}
                      onChange={(e) => setDowntimeMinutes(e.target.value)}
                    />
                  </div>
                </div>
                <div className="mt-3">
                  <Label htmlFor="change-reason">{tr('原因', 'Reason')}{changeType === 'replace' || changeType === 'retire' ? tr('（必填）', ' (required)') : null}</Label>
                  <Textarea
                    id="change-reason"
                    className="mt-1"
                    rows={2}
                    value={changeReason}
                    onChange={(e) => setChangeReason(e.target.value)}
                    placeholder={tr('例如：K12+300 摄像机镜头故障，整机更换', 'e.g. camera at K12+300 replaced after lens failure')}
                  />
                </div>
                <p className="mt-1 text-[11px] text-zinc-600">
                  {changeType === 'replace'
                    ? tr('换机会把旧设备置为已退役，并把功能体成员关系继承给新设备；验证结果会写进变更记录。',
                      'A replace retires the old asset and copies its functional-asset membership to the new one; verification lands in the history.')
                    : changeType === 'retire'
                      ? tr('退役会把设备生命周期置为已退役、停止采集与告警；原因必填。',
                        'Retire moves the lifecycle to retired and stops collection/alerting; a reason is required.')
                      : tr('变更事件只追加不修改；如填错，再登记一条更正即可。',
                        'Changes are append-only; record a correcting entry instead of editing.')}
                </p>
                {changeError ? <p className="mt-1 text-xs text-red-300">{changeError}</p> : null}
                {changeNotice ? <p className="mt-1 text-xs text-emerald-300">{changeNotice}</p> : null}
                <div className="mt-2">
                  <Button disabled={creating} onClick={() => void submitChange()}>
                    {creating ? tr('提交中…', 'Submitting…') : tr('登记变更', 'Record change')}
                  </Button>
                </div>
              </div>
            ) : (
              <p className="mb-3 text-[11px] text-zinc-500">
                {tr('当前账号没有编辑台账权限（mechops:resources:write），仅可查看变更记录。',
                  'This account is read-only on the ledger (mechops:resources:write is missing); change history is visible only.')}
              </p>
            )}

            {changesLoading ? (
              <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
            ) : changesError ? (
              <p className="text-[11px] text-red-300">{errorText(changesError)}</p>
            ) : changes.length === 0 ? (
              <p className="text-[11px] text-zinc-600">{tr('尚无变更记录。', 'No change recorded yet.')}</p>
            ) : (
              <ul className="space-y-2">
                {changes.map((c) => {
                  const typePair = CHANGE_TYPE_LABELS[c.change_type] ?? [c.change_type, c.change_type];
                  const verifyPair = VERIFY_STATE_LABELS[c.verification_state] ?? [c.verification_state, c.verification_state];
                  return (
                    <li key={c.id} className="rounded border border-zinc-800/60 px-3 py-2 text-[11px] text-zinc-400">
                      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                        <span className="font-mono text-zinc-300">{c.change_code}</span>
                        <span className="text-zinc-200">{tr(typePair[0], typePair[1])}</span>
                        <span className="rounded border border-zinc-700 px-1.5 py-0.5 text-[10px] text-zinc-400">
                          {tr(verifyPair[0], verifyPair[1])}
                        </span>
                        <span className="text-zinc-500">{formatTime(c.occurred_at)}</span>
                      </div>
                      {c.new_resource_id ? (
                        <div className="mt-1">{tr('新设备：#', 'New asset: #')}{c.new_resource_id}</div>
                      ) : null}
                      <div className="mt-1 text-zinc-300">{c.reason || tr('（未填写原因）', '(no reason)')}</div>
                      {c.downtime_minutes !== undefined && c.downtime_minutes !== null ? (
                        <div className="mt-0.5 text-zinc-500">{tr(`停机 ${c.downtime_minutes} 分钟`, `Downtime ${c.downtime_minutes} min`)}</div>
                      ) : null}
                    </li>
                  );
                })}
              </ul>
            )}
          </TabsContent>

          {/* ---------------- 资产信息 ---------------- */}
          <TabsContent value="info" className="pt-3">
            <h3 className="mb-2 text-sm font-medium text-zinc-200">{tr('资产信息', 'Asset info')}</h3>
            <div className="mb-1 text-[11px] font-medium text-zinc-500">{tr('省标编码（FR-108）', 'Province code (FR-108)')}</div>
            <dl className="mb-4 text-xs" data-testid="resource-province-block">
              <InfoRow label={tr('省标主码', 'Province code')} value={current.resource_code} mono />
              <InfoRow label={tr('旧码（换码前）', 'Legacy code')} value={current.legacy_code || ''} mono />
              <InfoRow label={tr('设备名称码', 'Name code')} value={current.equip_name_code || ''} mono />
              <InfoRow label={tr('安装位置码', 'Position code')} value={current.equip_position_code || ''} mono />
              <InfoRow label={tr('安装位置', 'Position')} value={current.equip_position || ''} />
              <InfoRow label={tr('省标状态', 'Std status')} value={(() => {
                const pair = STD_STATUS_LABELS[current.std_status ?? ''];
                return pair ? tr(pair[0], pair[1]) : '';
              })()} />
              <InfoRow label={tr('赋码状态', 'Code state')} value={(() => {
                const state = current.code_state || 'approved';
                const pair = CODE_STATE_LABELS[state];
                return pair ? tr(pair[0], pair[1]) : state;
              })()} />
              <InfoRow label={tr('经纬度', 'Coordinates')}
                value={current.longitude !== undefined && current.latitude !== undefined
                  ? `${current.longitude}, ${current.latitude}`
                  : ''} mono />
            </dl>
            {isPendingCodeDraft(current) ? (
              <p className="mb-3 rounded border border-amber-500/30 bg-amber-500/5 px-3 py-2 text-[11px] text-amber-200">
                {tr('未审批赋码的草稿资源：不得进入在役（in_service）、不可启用采集、不可贴标打印。请到台账页「编码申请与审批」页签完成审批。',
                  'A draft pending code approval cannot enter service, collect or print a label. Approve it under the "Code requests" tab.')}
              </p>
            ) : null}
            <div className="mb-1 text-[11px] font-medium text-zinc-500">{tr('基础信息', 'Basics')}</div>
            <dl className="mb-4 text-xs">
              <InfoRow label={tr('类型', 'Type')} value={typeLabel || current.resource_type} />
              <InfoRow label={tr('子类型', 'Subtype')} value={subtypeLabel || current.subtype} />
              <InfoRow label={tr('点位', 'Site')} value={siteLabel || current.site_code} />
              <InfoRow label={tr('IP', 'IP')} value={ipPort(current)} mono />
              <InfoRow label={tr('协议', 'Protocol')} value={current.protocol} />
              <InfoRow label={tr('厂商', 'Vendor')} value={current.vendor} />
              <InfoRow label={tr('型号', 'Model')} value={current.model} />
              <InfoRow label={tr('序列号', 'Serial no.')} value={current.serial_no} mono />
            </dl>
            <div className="mb-1 text-[11px] font-medium text-zinc-500">{tr('运维归属', 'Operations')}</div>
            <dl className="mb-4 text-xs">
              <InfoRow label={tr('责任班组', 'Owner team')} value={current.owner_team} />
              <InfoRow label={tr('桩号', 'Stake')} value={current.stake_number} />
              <InfoRow label={tr('采集归属', 'Collection binding')}
                value={ctx?.collect
                  ? [
                    `Edge #${ctx.collect.edge_id}`,
                    tr(`目标 #${ctx.collect.target_id}`, `target #${ctx.collect.target_id}`),
                    tr(...collectStatePair(ctx.collect.state)),
                  ].join(' · ')
                  : (current.edge_id || current.collect_target_id
                    ? [current.edge_id ? tr(`Edge #${current.edge_id}`, `Edge #${current.edge_id}`) : '', current.collect_target_id ? tr(`采集目标 #${current.collect_target_id}`, `target #${current.collect_target_id}`) : ''].filter(Boolean).join(' · ')
                    : '')} />
              {ctx?.collect?.last_collect_at ? (
                <InfoRow label={tr('最近采集', 'Last collect')} value={formatTime(ctx.collect.last_collect_at)} />
              ) : null}
              {ctx?.collect && (ctx.collect.failure_reason || ctx.collect.last_error) ? (
                <InfoRow label={tr('采集失败原因', 'Collect failure')}
                  value={[ctx.collect.failure_reason, ctx.collect.last_error].filter(Boolean).join(' · ')} />
              ) : null}
              <InfoRow label={tr('最近扫码', 'Last scanned')} value={formatTime(current.last_scanned_at)} />
              <InfoRow label={tr('最近采集', 'Last seen')} value={formatTime(current.last_seen_at)} />
              <InfoRow label={tr('标签', 'Labels')} value={current.labels_json && current.labels_json !== '{}' ? current.labels_json : ''} mono />
              <InfoRow label={tr('创建时间', 'Created')} value={formatTime(current.created_at)} />
            </dl>
            <div className="mb-1 text-[11px] font-medium text-zinc-500">{tr('采购与质保', 'Procurement & warranty')}</div>
            <dl className="mb-4 text-xs">
              <InfoRow label={tr('制造商', 'Manufacturer')} value={current.manufacturer} />
              <InfoRow label={tr('维保厂商', 'Maintenance vendor')} value={current.maintenance_vendor} />
              <InfoRow label={tr('安装日期', 'Installed')} value={dateOnly(current.install_date)} />
              <InfoRow label={tr('质保到期', 'Warranty until')} value={dateOnly(current.warranty_until)} />
            </dl>
            {ctx?.collect && canBindCollect ? (
              <div className="mb-3 flex flex-wrap gap-2">
                <Button size="sm" variant="ghost" onClick={() => setBindOpen(true)}>
                  {tr('更换采集绑定', 'Change collection binding')}
                </Button>
                <Link to="/mechops/collect" className="inline-flex items-center text-[11px] text-zinc-500 hover:text-sky-300 hover:underline">
                  {tr('去采集页管理目标', 'Manage targets on the Collection page')}
                </Link>
              </div>
            ) : null}
            <QrPrintBlock resource={current} canPrint={canWrite} />
          </TabsContent>
        </Tabs>

        {bindOpen ? (
          <BindCollectDialog
            resource={current}
            existing={ctx?.collect ?? null}
            onClose={() => setBindOpen(false)}
            onBound={(message) => {
              setBindOpen(false);
              setCtxNotice(message);
              void loadContext();
              void refreshCurrent();
              onChanged?.();
            }}
          />
        ) : null}
      </DialogContent>
    </Dialog>
  );
}
