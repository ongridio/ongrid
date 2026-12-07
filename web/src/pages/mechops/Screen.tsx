import { useCallback, useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { AlertTriangle, Radio } from 'lucide-react';
import { Button } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import { screenPayload, RESOURCE_TYPE_LABELS, type ScreenPayload } from '@/api/mechops';
import { formatTime, errorText, isForbidden, isInvalidArgument, relativeTime } from './_shared';

// Screen — 全屏监控大屏（/mechops/screen，脱离 Layout）。
// 底图优先内网合规 GIS（Q-1/Q-14），不可达时回退自绘 SVG 线路示意并标注降级态。
// 本项目不内嵌地图引擎：无底图配置时直接渲染 SVG 降级视图。
//
// 失败语义（HLD 8.5）：大屏的「纳管 0 / 在线 0」在监控场景里等同于伪数据，比
// 空白更危险 —— 运维会据此判定"全网段无设备"。所以：
//   - 首次请求失败（无历史数据）→ 整块渲染失败卡 + 重试，不渲染任何 0 值面板；
//   - 轮询刷新失败（已有上一轮数据）→ 保留上一轮真实数字，顶部横幅标注数据可能
//     已过期，不把旧数据伪装成当前值；
//   - 首帧（尚无数据、未失败）→ 渲染加载提示，绝不先画一排 0。
export default function MeChopsScreen() {
  const { tr } = useI18n();
  const [data, setData] = useState<ScreenPayload | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [now, setNow] = useState(new Date());

  const load = useCallback(async () => {
    try {
      setData(await screenPayload());
      setError(null);
    } catch (err) {
      setError(err);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);
  usePoll(() => { void load(); setNow(new Date()); }, 15000);

  const blocked = Boolean(error) && data === null;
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
          <span className={data === null ? 'text-zinc-500' : data.degraded ? 'text-amber-300' : 'text-emerald-300'}>
            <Radio size={12} className="mr-1 inline" />
            {data === null
              ? tr('数据未就绪', 'Data not ready')
              : data.degraded
                ? tr('模板降级：使用内建布局', 'Template fallback: built-in layout')
                : tr('视图模板已加载', 'View template loaded')}
          </span>
          <Link to="/mechops/overview" className="rounded border border-zinc-700 px-2 py-1 text-zinc-300 hover:bg-zinc-800">
            {tr('退出大屏', 'Exit')}
          </Link>
        </div>
      </header>

      {blocked ? (
        <main className="p-6">
          <ScreenFailure error={error} onRetry={() => void load()} />
        </main>
      ) : data === null ? (
        <main className="p-6">
          <div className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 px-6 py-10 text-center text-sm text-zinc-500">
            {tr('正在加载大屏数据…', 'Loading screen data…')}
          </div>
        </main>
      ) : (
        <main className="grid gap-4 p-6 lg:grid-cols-3">
          {error ? (
            <div className="lg:col-span-3 rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200">
              {tr('最近一次刷新失败，以下为上一轮数据（可能已过期）：', 'The last refresh failed; the values below are from the previous successful poll:')}
              {/* 与 _shared 的 StaleBanner 同口径：确定性拒绝的原文单独成块，
                  不和中文提示糊在同一行。 */}
              {isInvalidArgument(error)
                ? <code className="mt-1 block break-words font-mono text-[11px]">{errorText(error)}</code>
                : <span> {errorText(error)}</span>}
            </div>
          ) : null}

          <section className="lg:col-span-2 space-y-4">
            <div className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 p-4">
              <h2 className="mb-2 text-sm text-zinc-400">{tr('路网态势', 'Network posture')}</h2>
              <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
                <Kpi label={tr('纳管', 'Managed')} value={Math.round(kpi.total ?? 0)} />
                <Kpi label={tr('在线', 'Online')} value={Math.round(kpi.online ?? 0)} tone="text-emerald-300" />
                <Kpi label={tr('离线', 'Offline')} value={Math.round(kpi.offline ?? 0)} tone="text-red-300" />
                <Kpi label={tr('可用率', 'Availability')} value={`${(kpi.availability_pct ?? 0).toFixed(1)}%`} />
              </div>
              {/* 一个节点 = by_type 里的一类资源（payload 的 segments 是资源类型
                  维度，不含任何站点信息）。九个内置类型时刻度与旧版的
                  60 + i*85 完全一致；类型少了不留 '—' 空位，多了也不会被截断
                  （自定义资源类型可以让 by_type 超过 9 项）。 */}
              <svg viewBox="0 0 800 120" className="mt-4 h-24 w-full" role="img" aria-label={tr('资源类型分布示意（降级态）', 'Resource-type distribution (fallback)')}>
                <line x1="20" y1="60" x2="780" y2="60" stroke="currentColor" className="text-zinc-700" strokeWidth="4" strokeLinecap="round" />
                {Array.from({ length: Math.max((data?.segments ?? []).length, 1) }).map((_, i, all) => {
                  const count = all.length;
                  // count === 1 → 居中；否则首末节点贴住 60/740，均分中间。
                  const x = count === 1 ? 400 : 60 + i * (680 / (count - 1));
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
                {tr('底图未配置或不可达，当前为自绘 SVG 线路示意（降级态）；节点按资源类型分布绘制，不代表站点顺序或地理位置。',
                  'No compliant basemap configured/reachable — schematic fallback; the nodes show the resource-type distribution, not site order or geography.')}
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
      )}
    </div>
  );
}

/**
 * ScreenFailure replaces the whole dashboard when the first fetch fails: an
 * all-zero KPI wall reads as "nothing is deployed", which is the opposite of
 * what a failed request means.
 *
 * 大屏不走 PageEmpty（它要整块替换、且不能出现任何 0 值面板），但失败的分类
 * 口径与其它页一致：403 → 权限说明，400 invalid_argument → 服务端原文且不给
 * 重试（确定性拒绝，重试只会再被拒一次），其余 → 通用失败 + 重试。
 */
function ScreenFailure({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const { tr } = useI18n();
  const forbidden = isForbidden(error);
  const refused = !forbidden && isInvalidArgument(error);
  return (
    <div
      role="alert"
      className="flex flex-col items-center justify-center gap-3 rounded-lg border border-red-500/30 bg-red-500/5 px-6 py-12 text-center"
    >
      <AlertTriangle size={28} className="text-red-400" />
      <div className="text-sm font-medium text-red-200">
        {forbidden
          ? tr('无权查看大屏数据', 'No permission for the screen data')
          : refused ? tr('请求被拒绝', 'Request rejected') : tr('大屏数据加载失败', 'Failed to load screen data')}
      </div>
      <div className="max-w-xl break-words text-xs text-zinc-400">
        {forbidden
          ? tr('当前账号没有该路段的查看权限（403）。请联系管理员授予 mechops_viewer 或以上角色。',
            'This account has no grant for the section (403). Ask an administrator for the mechops_viewer role or above.')
          : refused ? errorText(error)
            : tr(`接口返回异常：${errorText(error)}`, `The request failed: ${errorText(error)}`)}
      </div>
      {refused ? null : <Button onClick={onRetry}>{tr('重试', 'Retry')}</Button>}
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
