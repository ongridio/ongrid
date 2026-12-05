import { useCallback, useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { Radio } from 'lucide-react';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import { screenPayload, RESOURCE_TYPE_LABELS, type ScreenPayload } from '@/api/mechops';
import { formatTime, relativeTime } from './_shared';

// Screen — 全屏监控大屏（/mechops/screen，脱离 Layout）。
// 底图优先内网合规 GIS（Q-1/Q-14），不可达时回退自绘 SVG 线路示意并标注降级态。
// 本项目不内嵌地图引擎：无底图配置时直接渲染 SVG 降级视图。
export default function MeChopsScreen() {
  const { tr } = useI18n();
  const [data, setData] = useState<ScreenPayload | null>(null);
  const [error, setError] = useState('');
  const [now, setNow] = useState(new Date());

  const load = useCallback(async () => {
    try {
      setData(await screenPayload());
      setError('');
    } catch (err) {
      setError((err as Error).message);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);
  usePoll(() => { void load(); setNow(new Date()); }, 15000);

  const kpi = data?.kpi ?? {};

  return (
    <div className="min-h-screen bg-zinc-950 text-zinc-200">
      <header className="flex items-center justify-between border-b border-zinc-800/60 px-6 py-3">
        <div>
          <h1 className="text-lg font-semibold tracking-wide">{tr('高速公路机电运维统一监控', 'Highway MechOps Unified Monitoring')}</h1>
          <div className="text-[11px] text-zinc-500">
            {tr('数据时间', 'Computed')} {data ? formatTime(data.computed_at) : '—'} · {now.toLocaleTimeString()}
          </div>
        </div>
        <div className="flex items-center gap-4 text-xs text-zinc-500">
          <span className={data?.degraded ? 'text-amber-300' : 'text-emerald-300'}>
            <Radio size={12} className="mr-1 inline" />
            {data?.degraded ? tr('模板降级：使用内建布局', 'Template fallback: built-in layout') : tr('视图模板已加载', 'View template loaded')}
          </span>
          <Link to="/mechops/overview" className="rounded border border-zinc-700 px-2 py-1 text-zinc-300 hover:bg-zinc-800">
            {tr('退出大屏', 'Exit')}
          </Link>
        </div>
      </header>

      <main className="grid gap-4 p-6 lg:grid-cols-3">
        {error && <div className="lg:col-span-3 rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-300">{error}</div>}

        <section className="lg:col-span-2 space-y-4">
          <div className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 p-4">
            <h2 className="mb-2 text-sm text-zinc-400">{tr('路网态势', 'Network posture')}</h2>
            <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
              <Kpi label={tr('纳管', 'Managed')} value={Math.round(kpi.total ?? 0)} />
              <Kpi label={tr('在线', 'Online')} value={Math.round(kpi.online ?? 0)} tone="text-emerald-300" />
              <Kpi label={tr('离线', 'Offline')} value={Math.round(kpi.offline ?? 0)} tone="text-red-300" />
              <Kpi label={tr('可用率', 'Availability')} value={`${(kpi.availability_pct ?? 0).toFixed(1)}%`} />
            </div>
            <svg viewBox="0 0 800 120" className="mt-4 h-24 w-full" role="img" aria-label={tr('线路示意（降级态）', 'Route schematic (fallback)')}>
              <line x1="20" y1="60" x2="780" y2="60" stroke="currentColor" className="text-zinc-700" strokeWidth="4" strokeLinecap="round" />
              {Array.from({ length: 9 }).map((_, i) => {
                const x = 60 + i * 85;
                const seg = data?.segments?.[i];
                const offline = (seg?.offline ?? 0) > 0;
                return (
                  <g key={i}>
                    <circle cx={x} cy={60} r={7} className={offline ? 'fill-red-400' : 'fill-emerald-400'} />
                    <text x={x} y={92} textAnchor="middle" className="fill-zinc-500" fontSize="10">
                      {seg ? tr(...(RESOURCE_TYPE_LABELS[seg.resource_type] ?? ([seg.resource_type, seg.resource_type] as [string, string]))) : '—'}
                    </text>
                  </g>
                );
              })}
            </svg>
            <p className="text-[11px] text-zinc-600">
              {tr('底图未配置或不可达，当前为自绘 SVG 线路示意（降级态）；连线顺序取 mechops_sites.route_seq。',
                'No compliant basemap configured/reachable — schematic fallback; ordering follows mechops_sites.route_seq.')}
            </p>
          </div>

          <div className="grid grid-cols-2 gap-3 md:grid-cols-5">
            {(data?.segments ?? []).map((s) => {
              const label = RESOURCE_TYPE_LABELS[s.resource_type] ?? [s.resource_type, s.resource_type];
              const ratio = s.total > 0 ? Math.round(((s.online + s.degraded) / s.total) * 100) : 0;
              return (
                <div key={s.resource_type} className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 p-3">
                  <div className="text-xs text-zinc-400">{tr(label[0], label[1])}</div>
                  <div className="mt-1 text-xl font-semibold tabular-nums text-zinc-100">{ratio}%</div>
                  <div className="text-[11px] text-zinc-500">{s.online + s.degraded}/{s.total}</div>
                </div>
              );
            })}
          </div>
        </section>

        <section className="space-y-4">
          <div className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 p-4">
            <h2 className="mb-2 text-sm text-zinc-400">{tr('实时告警滚动', 'Live alert feed')}</h2>
            <ul className="space-y-1.5 text-xs">
              {(data?.alerts ?? []).length === 0 && <li className="text-zinc-600">{tr('暂无未关闭告警', 'No open alerts')}</li>}
              {(data?.alerts ?? []).map((a) => (
                <li key={a.id} className="flex items-start gap-2">
                  <span className="mt-1 h-1.5 w-1.5 shrink-0 rounded-full bg-red-400" />
                  <div className="min-w-0">
                    <div className="truncate text-zinc-200" title={a.title}>{a.title}</div>
                    <div className="text-[11px] text-zinc-500">{relativeTime(a.last_fired_at, tr)} · {tr('事件', 'events')} {a.event_count}</div>
                  </div>
                </li>
              ))}
            </ul>
          </div>

          <div className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 p-4">
            <h2 className="mb-2 text-sm text-zinc-400">{tr('处置进度', 'Dispatch progress')}</h2>
            <ul className="space-y-1 text-xs text-zinc-400">
              {(data?.orders ?? []).length === 0 && <li className="text-zinc-600">{tr('暂无工单', 'No work orders')}</li>}
              {(data?.orders ?? []).map((o) => (
                <li key={o.id} className="flex justify-between gap-2">
                  <span className="truncate">{o.order_no}</span>
                  <span className="shrink-0 text-zinc-500">{o.status} · {o.level_code}</span>
                </li>
              ))}
            </ul>
          </div>
        </section>
      </main>
    </div>
  );
}

function Kpi({ label, value, tone = 'text-zinc-100' }: { label: string; value: string | number; tone?: string }) {
  return (
    <div>
      <div className="text-[11px] text-zinc-500">{label}</div>
      <div className={`text-2xl font-semibold tabular-nums ${tone}`}>{value}</div>
    </div>
  );
}
