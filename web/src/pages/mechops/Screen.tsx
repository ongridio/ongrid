import { useCallback, useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { AlertTriangle, Radio } from 'lucide-react';
import { Button } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import {
  screenPayload,
  screenFaPayload,
  RESOURCE_TYPE_LABELS,
  type ScreenFA,
  type ScreenFAPayload,
  type ScreenPayload,
  type ScreenSite,
} from '@/api/mechops';
import { FaDetailPanel, ScreenFASection } from './ScreenSchematics';
import { FaStateLegend } from '@/components/mechops/FaStateBadge';
import { formatTime, errorText, isForbidden, isInvalidArgument, relativeTime } from './_shared';

/**
 * DATA_TRUST_MIN 是"数据可信度"的可参考下限（FR-703 的口径：可信度 <95% 的
 * 可用率不能当排名/考核依据）。低于它时大屏出一条黄条 —— 一个 99% 的可用率
 * 配上 60% 的可信度，真实含义是「只算清了六成时间」，不标注就是假精确。
 */
const DATA_TRUST_MIN = 95;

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
  // undefined = 首帧未到；null = 这一路失败。FA 层与站点层分开请求，
  // 一路挂了不能让另一路跟着黑屏。
  const [faData, setFaData] = useState<ScreenFAPayload | null | undefined>(undefined);
  const [selectedFA, setSelectedFA] = useState<ScreenFA | null>(null);

  const load = useCallback(async () => {
    try {
      setData(await screenPayload());
      setError(null);
    } catch (err) {
      setError(err);
    }
    try {
      setFaData(await screenFaPayload());
    } catch {
      setFaData(null);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);
  // T-23 要求 30s 刷新：FA 状态由推导循环驱动，分钟级，刷太快只是白白拉数据。
  usePoll(() => { void load(); setNow(new Date()); }, 30000);

  const blocked = Boolean(error) && data === null;
  const kpi = data?.kpi ?? {};
  // 数据可信度（FR-105 / §5.4）：后端在 /views/screen 的 kpi 里给 data_trust_pct。
  // 缺键 ≠ 0：undefined 时卡片显示「—」且不弹黄条（旧 payload 不该让大屏谎报低可信）。
  const trust = kpi.data_trust_pct;
  const trustKnown = typeof trust === 'number' && Number.isFinite(trust);
  const trustPct = trustKnown ? trust : 0;
  const trustLow = trustKnown && trustPct < DATA_TRUST_MIN;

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
              <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-7">
                <Kpi label={tr('纳管', 'Managed')} value={Math.round(kpi.total ?? 0)} />
                <Kpi label={tr('在线', 'Online')} value={Math.round(kpi.online ?? 0)} tone="text-emerald-300" />
                <Kpi label={tr('离线', 'Offline')} value={Math.round(kpi.offline ?? 0)} tone="text-red-300" />
                <Kpi label={tr('可用率', 'Availability')} value={`${(kpi.availability_pct ?? 0).toFixed(1)}%`} />
                <Kpi
                  label={tr('不可用 FA 数', 'Unavailable FAs')}
                  value={Math.round(kpi.unavailable_fa_count ?? 0)}
                  tone={(kpi.unavailable_fa_count ?? 0) > 0 ? 'text-amber-300' : 'text-zinc-100'}
                />
                <Kpi
                  label={tr('在办症状', 'Open symptoms')}
                  value={Math.round(kpi.open_symptom_count ?? 0)}
                  tone={(kpi.open_symptom_count ?? 0) > 0 ? 'text-amber-300' : 'text-zinc-100'}
                />
                {/* FR-105 / §5.4：数据可信度 = 状态已知时长 ÷ 应知时长（unknown 只进分母）。
                    它与可用率是两个数：可用率 99% 但可信度 60% 意思是"算法只算清了
                    六成时间"，只看可用率就会把它当成真实水位。
                    后端没给这个键（旧 payload）时显示「—」，**不能**画成 0%——
                    0% 是"完全没有可信数据"，缺字段是"不知道"，两件事。 */}
                <Kpi
                  label={tr('数据可信度', 'Data trust')}
                  value={trustKnown ? `${trustPct.toFixed(2)}%` : '—'}
                  tone={trustLow ? 'text-amber-300' : 'text-zinc-100'}
                />
              </div>
              {/* §3.10 P1：数据不可信 → 顶部黄条提示。用 role="status" 而不是
                  alert：这是一条持续存在的状态说明，不是突发事件，读屏不该被打断。 */}
              {trustLow ? (
                <div
                  role="status"
                  className="mt-3 rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200"
                >
                  {tr(
                    `数据可信度 ${trustPct.toFixed(2)}% 低于 ${DATA_TRUST_MIN}%，可用率仅供参考`,
                    `Data trust ${trustPct.toFixed(2)}% is below ${DATA_TRUST_MIN}% — treat the availability figure as indicative only`,
                  )}
                </div>
              ) : null}
              {/* 路网态势：降级态线路示意。节点来自 /views/screen 的 topology，
                  后端已按 section + route_seq（NULL 最后）排序，前端只负责定位
                  与着色，不重新排序 —— 两端各排一次必然出现「同一路段两种画法」。
                  有 layout_x/layout_y 时按运营画的坐标定位，否则沿线路均分。 */}
              <RouteSchematic nodes={data.topology ?? []} total={data.topology_total ?? 0} />
            </div>

            <div className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 p-4">
              <div className="mb-2 flex items-center justify-between gap-3">
                <h2 className="shrink-0 text-sm text-zinc-400">{tr('功能体示意', 'Functional assets')}</h2>
                <FaStateLegend />
              </div>
              <ScreenFASection payload={faData} onSelect={setSelectedFA} />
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

      {selectedFA ? <FaDetailPanel fa={selectedFA} onClose={() => setSelectedFA(null)} /> : null}
    </div>
  );
}

/**
 * RouteSchematic is the 路网态势 降级态 (Q-14): a self-drawn line of sites.
 *
 * Contract with the backend: `nodes` arrives already ordered by
 * section_code + route_seq (NULLs last) + sort_order + id, and this component
 * never re-sorts. Re-sorting here would silently contradict the order the
 * acceptance suite pins on the server.
 *
 * Positioning: when a node carries layout_x/layout_y (the operator drew the
 * point), the node is placed at those normalised coordinates; otherwise the
 * nodes are spread evenly along the line in the order the backend returned.
 * Mixing both is allowed — a node without coordinates falls into the even
 * spacing of its index — but the caption reports which mode is in force, so
 * the screen never claims a geographic accuracy it does not have.
 */
const SITE_FILL: Record<string, string> = {
  online: 'fill-emerald-400',
  degraded: 'fill-amber-400',
  offline: 'fill-red-400',
  // §3.11 的五态色表：maintenance 灰（蓝色会被读成"在线"），unknown 灰。
  // 示意图里的节点保持实心点（SVG 虚线圆点在小尺寸下读不出来），虚线只出现在
  // 图例的样块上 —— 见下面的 legend。
  maintenance: 'fill-zinc-400',
  unknown: 'fill-zinc-500',
};

// The legend needs literal `bg-*` classes: Tailwind only generates what it can
// see in source, so deriving them from SITE_FILL at runtime would ship an
// unstyled legend.
const SITE_DOT: Record<string, string> = {
  online: 'bg-emerald-400',
  degraded: 'bg-amber-400',
  offline: 'bg-red-400',
  maintenance: 'bg-zinc-400',
  unknown: 'bg-zinc-500',
};

const SITE_LABEL: Record<string, [string, string]> = {
  online: ['在线', 'Online'],
  degraded: ['降级', 'Degraded'],
  offline: ['离线', 'Offline'],
  maintenance: ['维护', 'Maintenance'],
  unknown: ['未知', 'Unknown'],
};

const SCHEMATIC_W = 800;
const SCHEMATIC_H = 150;
const PAD_X = 40;

function clamp01(v: number): number {
  return Math.min(1, Math.max(0, v));
}

function RouteSchematic({ nodes, total }: { nodes: ScreenSite[]; total: number }) {
  const { tr } = useI18n();
  if (nodes.length === 0) {
    return (
      <div className="mt-4 rounded border border-dashed border-zinc-800 px-4 py-6 text-center text-xs text-zinc-500">
        {tr('暂无点位上图：当前路段没有带资源的站点，或资源尚未接入。',
          'No site to draw: this section has no site carrying resources yet.')}
      </div>
    );
  }

  const placed = nodes.map((n, i) => {
    const drawn = typeof n.layout_x === 'number' && typeof n.layout_y === 'number';
    const x = drawn
      ? PAD_X + clamp01(n.layout_x as number) * (SCHEMATIC_W - 2 * PAD_X)
      : nodes.length === 1
        ? SCHEMATIC_W / 2
        : PAD_X + i * ((SCHEMATIC_W - 2 * PAD_X) / (nodes.length - 1));
    const y = drawn
      ? 30 + clamp01(n.layout_y as number) * (SCHEMATIC_H - 60)
      : SCHEMATIC_H / 2 - 10;
    return { node: n, x, y, drawn };
  });
  const drawnCount = placed.filter((p) => p.drawn).length;
  const allDrawn = drawnCount === placed.length;
  const points = placed.map((p) => `${p.x},${p.y}`).join(' ');
  // At most eight labels, so a 100-node section stays readable.
  const labelEvery = Math.ceil(placed.length / 8);

  return (
    <>
      <svg
        viewBox={`0 0 ${SCHEMATIC_W} ${SCHEMATIC_H}`}
        className="mt-4 h-32 w-full"
        role="img"
        aria-label={tr('路网态势示意（降级态）', 'Network schematic (fallback)')}
      >
        {allDrawn ? (
          <polyline points={points} fill="none" stroke="currentColor" className="text-zinc-700" strokeWidth="3" strokeLinejoin="round" strokeLinecap="round" />
        ) : (
          <line x1={PAD_X / 2} y1={SCHEMATIC_H / 2 - 10} x2={SCHEMATIC_W - PAD_X / 2} y2={SCHEMATIC_H / 2 - 10}
            stroke="currentColor" className="text-zinc-700" strokeWidth="3" strokeLinecap="round" />
        )}
        {placed.map((p, i) => {
          const name = tr(p.node.name_zh || p.node.site_code, p.node.name_en || p.node.site_code);
          return (
            <g key={p.node.site_id}>
              <circle cx={p.x} cy={p.y} r={6} className={SITE_FILL[p.node.status] ?? 'fill-zinc-500'}>
                <title>{`${name} · ${tr('资源', 'resources')} ${p.node.online + p.node.degraded}/${p.node.total}`}</title>
              </circle>
              {i % labelEvery === 0 ? (
                <text x={p.x} y={p.y + 20} textAnchor="middle" className="fill-zinc-500" fontSize="9">
                  {name.length > 10 ? `${name.slice(0, 10)}…` : name}
                </text>
              ) : null}
            </g>
          );
        })}
      </svg>
      <div className="mt-1 flex flex-wrap items-center gap-3 text-[11px] text-zinc-600">
        {(['online', 'degraded', 'offline', 'maintenance', 'unknown'] as const).map((key) => (
          <span key={key} className="inline-flex items-center gap-1">
            {/* maintenance 与 unknown 都是灰点，图例里只靠颜色分不开：unknown 画
                成虚线小方框（节点的 SVG 虚线圆点在小尺寸下读不出来）。 */}
            {key === 'unknown' ? (
              <span className="inline-block h-2.5 w-2.5 rounded-sm border border-dashed border-zinc-500" aria-hidden />
            ) : (
              <span className={`inline-block h-2 w-2 rounded-full ${SITE_DOT[key]}`} aria-hidden />
            )}
            {tr(...SITE_LABEL[key])}
          </span>
        ))}
      </div>
      <p className="mt-1 text-[11px] text-zinc-600">
        {allDrawn
          ? tr('底图未配置或不可达，当前为自绘 SVG 线路示意（降级态）；节点按 mechops_sites.layout_x/layout_y 定位。',
            'No compliant basemap configured/reachable — schematic fallback; nodes are placed by mechops_sites.layout_x/layout_y.')
          : drawnCount > 0
            ? tr('底图未配置或不可达，当前为自绘 SVG 线路示意（降级态）；有坐标的点位按 layout_x/layout_y 定位，其余按 route_seq 顺序沿线路均分。',
              'No compliant basemap configured/reachable — schematic fallback; nodes with coordinates use layout_x/layout_y, the rest are spread along the line in route_seq order.')
            : tr('底图未配置或不可达，当前为自绘 SVG 线路示意（降级态）；节点按 mechops_sites.route_seq 排序。',
              'No compliant basemap configured/reachable — schematic fallback; nodes follow mechops_sites.route_seq order.')}
        {total > placed.length
          ? ` ${tr(`共 ${total} 个点位，当前绘制前 ${placed.length} 个。`,
            `${total} sites in total, drawing the first ${placed.length}.`)}`
          : null}
      </p>
    </>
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
