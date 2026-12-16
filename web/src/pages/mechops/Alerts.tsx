import { useCallback, useEffect, useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { RefreshCw } from 'lucide-react';
import { Button, Card, Input, PageHeader, PaginationFooter, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import {
  ackAlert, escalateAlert, listAlertEvents, listAlertLevels, listAlerts, listDeliveries, listSites, resolveAlert, silenceAlert,
  RESOURCE_TYPE_LABELS,
  type AlertEvent, type AlertLevel, type Incident,
} from '@/api/mechops';
import { LevelChip, MeTable, PageEmpty, StaleBanner, blockState, formatTime, relativeTime } from './_shared';
import { RootCausePanel } from './RootCausePanel';

const statusOptions = [
  { value: '', label: '全部状态' },
  { value: 'open', label: '未确认' },
  { value: 'acknowledged', label: '已确认' },
  { value: 'silenced', label: '已静默' },
  { value: 'resolved', label: '已恢复' },
];

// 升级阶梯：P4 → P3 → P2 → P1，P1 为终点（人工升级与 FR-405 自动升级同一口径）。
const NEXT_LEVEL: Record<string, string> = { P4: 'P3', P3: 'P2', P2: 'P1' };

// Alerts — 告警与症状。人工操作的唯一入口是本域端点（既有 /v1/alerts 对
// mechops: 前缀 incident 一律 403，VP-8）。
export default function MeChopsAlerts() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<Incident[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [status, setStatus] = useState('open');
  const [level, setLevel] = useState('');
  // FR-404 要求按级别/类型/路段/状态/时间范围组合筛选；类型、路段、时间三
  // 维后端早已支持（IncidentQuery），缺的一直是前端入口。
  const [resourceType, setResourceType] = useState('');
  const [section, setSection] = useState('');
  const [from, setFrom] = useState('');
  const [to, setTo] = useState('');
  const [sections, setSections] = useState<{ code: string; label: string }[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [selected, setSelected] = useState<Incident | null>(null);
  const [events, setEvents] = useState<AlertEvent[]>([]);
  const [deliveries, setDeliveries] = useState<{ id: number; channel_id: number; status: string; error_message: string }[]>([]);
  // R-03: /mechops/alerts?resource_id=N deep link from the ledger drawer.
  const [searchParams, setSearchParams] = useSearchParams();
  const resourceFilter = searchParams.get('resource_id') || '';

  function clearResourceFilter() {
    const next = new URLSearchParams(searchParams);
    next.delete('resource_id');
    setSearchParams(next, { replace: true });
    setPage(0);
  }

  function resourceIdOf(inc: Incident | null): string {
    if (!inc) return '';
    try { return String(JSON.parse(inc.labels_json)?.resource_id || ''); } catch { return ''; }
  }

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listAlerts({
        page: page + 1, page_size: 20,
        status: status || undefined, level_code: level || undefined,
        resource_type: resourceType || undefined,
        section_code: section || undefined,
        resource_id: resourceFilter || undefined,
        // 后端只接受 RFC3339 / unix 秒（service.Time）。日期输入按本地时区
        // 取当天首尾，所以「结束日期」当天 23:59:59 的告警不会被漏掉。
        from: from ? new Date(`${from}T00:00:00`).toISOString() : undefined,
        to: to ? new Date(`${to}T23:59:59.999`).toISOString() : undefined,
      });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [page, status, level, resourceType, section, from, to, resourceFilter]);

  useEffect(() => { void load(); }, [load]);
  usePoll(load, 15000);

  // 路段下拉取自点位树的路段层。它只是筛选器的便利项：拉取失败不能连累
  // 告警列表，所以错误吞掉、下拉保持"全部路段"。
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

  async function openDetail(inc: Incident) {
    setSelected(inc);
    try {
      const [ev, dl] = await Promise.all([
        listAlertEvents(inc.id, { page: 1, page_size: 50 }),
        listDeliveries(inc.id, { page: 1, page_size: 20 }),
      ]);
      setEvents(ev.items ?? []);
      setDeliveries(dl.items ?? []);
    } catch (err) {
      setError(err);
    }
  }

  async function act(kind: 'ack' | 'resolve' | 'silence' | 'escalate') {
    if (!selected) return;
    try {
      if (kind === 'ack') await ackAlert(selected.id, window.prompt(tr('确认备注', 'Ack note')) ?? '');
      if (kind === 'resolve') {
        const reason = window.prompt(tr('恢复原因（必填）', 'Resolve reason (required)'));
        if (!reason) return;
        await resolveAlert(selected.id, reason);
      }
      if (kind === 'silence') {
        const reason = window.prompt(tr('静默原因', 'Silence reason'));
        if (!reason) return;
        const until = new Date(Date.now() + 2 * 3600 * 1000).toISOString();
        await silenceAlert(selected.id, until, reason);
      }
      if (kind === 'escalate') {
        // 升级是「提一级」，不是固定打到 P1：后端拒绝同级升级（会重复写
        // escalated 事件并重复通知同一批人），所以按钮在 P1 上禁用。
        const next = NEXT_LEVEL[levelOf(selected)];
        if (!next) return;
        await escalateAlert(selected.id, next, tr('人工升级', 'Manual escalation'));
      }
      await load();
      await openDetail(selected);
    } catch (err) {
      setError(err);
    }
  }

  function levelOf(inc: Incident): string {
    try { return (JSON.parse(inc.labels_json)?.mechops_level as string) || 'P3'; } catch { return 'P3'; }
  }

  // status 的默认视图是 open，只有偏离默认才算"用户加了筛选"。
  const narrowed = status !== 'open' || level !== '' || resourceType !== '' || section !== '' || from !== '' || to !== '' || resourceFilter !== '';
  const listState = blockState({ error, rowCount: rows.length, loading, hasFilters: narrowed });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('告警与症状', 'Alerts & symptoms')}
        subtitle={tr('确认 / 静默 / 升级 / 人工恢复，全链路留痕', 'Ack, silence, escalate and resolve — every step audited')}
        actions={<Button variant="ghost" onClick={() => void load()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>}
        extra={
          <div className="flex flex-wrap gap-2">
            <Select value={status} onValueChange={(v) => { setStatus(v); setPage(0); }}
              options={statusOptions.map((o) => ({ value: o.value, label: tr(o.label, o.value || 'All states') }))}
              className="w-36" aria-label={tr('状态', 'Status')} />
            <Select value={level} onValueChange={(v) => { setLevel(v); setPage(0); }}
              options={[
                { value: '', label: tr('全部级别', 'All levels') },
                { value: 'P1', label: 'P1' }, { value: 'P2', label: 'P2' },
                { value: 'P3', label: 'P3' }, { value: 'P4', label: 'P4' },
              ]}
              className="w-32" aria-label={tr('级别', 'Level')} />
            <Select value={resourceType} onValueChange={(v) => { setResourceType(v); setPage(0); }}
              options={[
                { value: '', label: tr('全部类型', 'All types') },
                ...Object.entries(RESOURCE_TYPE_LABELS).map(([t, label]) => ({ value: t, label: tr(label[0], label[1]) })),
              ]}
              className="w-36" aria-label={tr('资源类型', 'Resource type')} />
            <Select value={section} onValueChange={(v) => { setSection(v); setPage(0); }}
              options={[
                { value: '', label: tr('全部路段', 'All sections') },
                ...sections.map((s) => ({ value: s.code, label: s.label })),
              ]}
              className="w-40" aria-label={tr('路段', 'Section')} />
            <Input type="date" value={from} max={to || undefined}
              onChange={(e) => { setFrom(e.target.value); setPage(0); }}
              aria-label={tr('起始日期', 'From date')} className="w-40" />
            <Input type="date" value={to} min={from || undefined}
              onChange={(e) => { setTo(e.target.value); setPage(0); }}
              aria-label={tr('结束日期', 'To date')} className="w-40" />
            {resourceFilter ? (
              <span className="inline-flex items-center gap-1 rounded-full border border-sky-500/50 bg-sky-500/15 px-2 py-1 text-[11px] text-sky-200">
                {tr(`仅看设备 #${resourceFilter}`, `Asset #${resourceFilter} only`)}
                <button type="button" aria-label={tr('清除设备筛选', 'Clear asset filter')} onClick={clearResourceFilter} className="hover:text-white">×</button>
              </span>
            ) : null}
            {narrowed ? (
              <Button variant="ghost" onClick={() => {
                setStatus('open'); setLevel(''); setResourceType(''); setSection(''); setFrom(''); setTo(''); setPage(0); clearResourceFilter();
              }}>{tr('清除筛选', 'Clear filters')}</Button>
            ) : null}
          </div>
        }
      />

      <div className="grid gap-4 px-6 py-4 lg:grid-cols-[minmax(0,1fr)_420px]">
        <div className="min-w-0 space-y-3">
          {listState === 'ready' && error ? <StaleBanner error={error} /> : null}
          {listState === 'ready' ? (
            <MeTable head={[tr('级别', 'Level'), tr('标题', 'Title'), tr('状态', 'Status'), tr('次数', 'Count'), tr('最近触发', 'Last fired')]}>
              {rows.map((a) => (
                <tr key={a.id} onClick={() => void openDetail(a)}
                  className={`cursor-pointer border-b border-zinc-800/40 last:border-0 hover:bg-zinc-800/30 ${selected?.id === a.id ? 'bg-zinc-800/40' : ''}`}>
                  <td className="px-3 py-2"><LevelChip level={levelOf(a)} /></td>
                  <td className="max-w-[320px] truncate px-3 py-2 text-zinc-200" title={a.title}>{a.title}</td>
                  <td className="px-3 py-2 text-zinc-300">{a.status}</td>
                  <td className="px-3 py-2 tabular-nums text-zinc-400">{a.event_count}</td>
                  <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{relativeTime(a.last_fired_at, tr)}</td>
                </tr>
              ))}
            </MeTable>
          ) : listState === 'loading' ? null : (
            <PageEmpty
              reason={listState}
              error={error}
              title={listState === 'no-result'
                ? tr('筛选无结果', 'No matches')
                : listState === 'empty' ? tr('暂无告警', 'No alerts yet') : undefined}
              hint={listState === 'no-result'
                ? tr('调整类型、路段、时间范围或状态后重试', 'Change the type, section, date range or status filter')
                : listState === 'empty' ? tr('新告警触发后会自动出现在这里', 'Firing alerts show up here automatically') : undefined}
              action={listState === 'error' || listState === 'forbidden'
                ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
                : undefined}
            />
          )}
          <PaginationFooter page={page} pageSize={20} shown={rows.length} total={total} loading={loading} onPageChange={setPage} />
          <LevelCatalog />
        </div>

        <div className="min-w-0">
          {!selected ? (
            <Card className="p-4 text-xs text-zinc-500">{tr('选择一条告警查看事件链与投递记录', 'Select an alert to inspect its event chain and deliveries')}</Card>
          ) : (
            <Card className="space-y-3 p-4">
              <div>
                <div className="flex items-center gap-2">
                  <LevelChip level={levelOf(selected)} />
                  <span className="text-sm text-zinc-200">{selected.title}</span>
                </div>
                <div className="mt-1 font-mono text-[11px] text-zinc-500">{selected.dedupe_key}</div>
                <div className="mt-1 text-[11px] text-zinc-500">
                  {tr('首次触发', 'First fired')} {formatTime(selected.first_fired_at)} · {tr('事件数', 'events')} {selected.event_count}
                </div>
                {resourceIdOf(selected) ? (
                  <div className="mt-1 flex flex-wrap gap-3 text-[11px]">
                    <Link to={`/mechops/resources?resource=${resourceIdOf(selected)}`} className="text-zinc-400 hover:text-sky-300 hover:underline">
                      {tr(`在设备台账中查看设备 #${resourceIdOf(selected)}`, `Open asset #${resourceIdOf(selected)} in the ledger`)}
                    </Link>
                    <Link to={`/mechops/orders?resource_id=${resourceIdOf(selected)}`} className="text-zinc-400 hover:text-sky-300 hover:underline">
                      {tr('该设备的工单', 'Orders on this asset')}
                    </Link>
                  </div>
                ) : null}
              </div>
              <div className="flex flex-wrap gap-2">
                <Button size="sm" onClick={() => void act('ack')}>{tr('确认', 'Ack')}</Button>
                <Button size="sm" onClick={() => void act('silence')}>{tr('静默 2h', 'Silence 2h')}</Button>
                <Button size="sm"
                  disabled={!NEXT_LEVEL[levelOf(selected)]}
                  title={NEXT_LEVEL[levelOf(selected)]
                    ? undefined
                    : tr('已是 P1，无法再升级', 'Already P1 — nothing above it')}
                  onClick={() => void act('escalate')}>{tr('升级', 'Escalate')}</Button>
                <Button size="sm" variant="danger" onClick={() => void act('resolve')}>{tr('人工恢复', 'Resolve')}</Button>
              </div>
              {/* 根因 Top-5（FR-402 / FR-604 / §3.10 P3）：独立取数、独立失败，
                  自成一个区块组件（400 行的 Alerts 不该再长）。放在事件链之前：
                  「为什么会这样」比「已经发生了什么」更值得先看到。 */}
              <RootCausePanel incidentId={selected.id} />
              <div>
                <div className="mb-1 text-xs text-zinc-500">{tr('事件链', 'Event chain')}</div>
                <ul className="max-h-56 space-y-1 overflow-auto text-[11px]">
                  {events.length === 0 && <li className="text-zinc-600">{tr('暂无事件', 'No events')}</li>}
                  {events.map((e) => (
                    <li key={e.id} className="flex gap-2 text-zinc-400">
                      <span className="w-28 shrink-0 text-zinc-500">{formatTime(e.occurred_at)}</span>
                      <span className="w-24 shrink-0 text-zinc-300">{e.event_type}</span>
                      <span className="truncate" title={e.message}>{e.message || e.title}</span>
                    </li>
                  ))}
                </ul>
              </div>
              <div>
                <div className="mb-1 text-xs text-zinc-500">{tr('通知投递', 'Notification deliveries')}</div>
                <ul className="space-y-1 text-[11px] text-zinc-400">
                  {deliveries.length === 0 && <li className="text-zinc-600">{tr('暂无投递记录', 'No deliveries')}</li>}
                  {deliveries.map((d) => (
                    <li key={d.id} className="flex justify-between gap-2">
                      <span>#{d.channel_id}</span>
                      <span className={d.status === 'success' ? 'text-emerald-300' : 'text-red-300'}>{d.status}</span>
                      <span className="truncate text-zinc-500">{d.error_message}</span>
                    </li>
                  ))}
                </ul>
              </div>
            </Card>
          )}
        </div>
      </div>
    </div>
  );
}

/**
 * LevelCatalog renders the four-level catalog (FR-401): severity mapping,
 * response SLA, escalation deadline and channel pinning. The catalog is seeded
 * at startup and read-only at runtime, so it is fetched once per mount and
 * never polled — but a failure is shown with a retry instead of vanishing,
 * because "no catalog" and "catalog failed to load" mean different things to
 * the operator reading the SLA column.
 */
function LevelCatalog() {
  const { tr } = useI18n();
  const [levels, setLevels] = useState<AlertLevel[]>([]);
  const [failed, setFailed] = useState(false);

  const load = useCallback(async () => {
    try {
      const res = await listAlertLevels();
      setLevels(res.items ?? []);
      setFailed(false);
    } catch {
      setFailed(true);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);

  return (
    <Card className="p-4">
      <div className="mb-2 flex items-center justify-between">
        <h2 className="text-sm font-medium text-zinc-300">{tr('四级告警级别目录', 'Alert level catalog')}</h2>
        {failed ? (
          <Button size="sm" variant="ghost" onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
        ) : null}
      </div>
      {failed ? (
        <p className="text-xs text-red-300">{tr('级别目录加载失败；SLA 与升级时限暂不可见。', 'The catalog failed to load; SLA and escalation deadlines are hidden.')}</p>
      ) : levels.length === 0 ? (
        <p className="text-xs text-zinc-600">{tr('目录尚未播种', 'Catalog not seeded yet')}</p>
      ) : (
        <MeTable head={[tr('级别', 'Level'), tr('严重度映射', 'Severity'), tr('响应时限', 'Response SLA'), tr('升级策略', 'Escalation'), tr('通知渠道', 'Channels')]}>
          {levels.map((lv) => (
            <tr key={lv.level_code} className="border-b border-zinc-800/40 last:border-0">
              <td className="px-3 py-2"><LevelChip level={lv.level_code} /></td>
              <td className="px-3 py-2 text-zinc-400">{lv.mapped_severity}</td>
              <td className="whitespace-nowrap px-3 py-2 tabular-nums text-zinc-300">{lv.default_sla_minutes} min</td>
              <td className="px-3 py-2 text-zinc-400">{escalationText(lv.escalation_policy_json, tr)}</td>
              <td className="px-3 py-2 text-zinc-400">{channelCount(lv.notify_channels_json)}</td>
            </tr>
          ))}
        </MeTable>
      )}
    </Card>
  );
}

/** escalationText renders {"after_minutes":30,"to_level":"P1"} as "30 min → P1". */
export function escalationText(raw: string, tr: (zh: string, en: string) => string): string {
  try {
    const p = JSON.parse(raw || '{}') as { after_minutes?: number; to_level?: string };
    if (!p.after_minutes || !p.to_level) return tr('不自动升级', 'No auto-escalation');
    return `${p.after_minutes} min → ${p.to_level}`;
  } catch {
    return tr('策略不可解析', 'Unparsable policy');
  }
}

/** channelCount counts the pinned channel ids; "[]" means level-default routing. */
function channelCount(raw: string): string {
  try {
    const ids = JSON.parse(raw || '[]');
    return Array.isArray(ids) && ids.length > 0 ? String(ids.length) : '—';
  } catch {
    return '—';
  }
}
