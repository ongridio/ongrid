import { useMemo } from 'react';
import { Link } from 'react-router-dom';
import { ArrowRight, X } from 'lucide-react';
import { useI18n } from '@/i18n/locale';
import { FaStateBadge, faTone } from '@/components/mechops/FaStateBadge';
import type { ScreenFA, ScreenFAPayload, ScreenFASite } from '@/api/mechops';

// 一屏统管的三类示意图（T-22）。
//
// 为什么隧道用 SVG、车道和站区用 HTML：隧道纵断面的横轴是**桩号**，位置有
// 物理意义，必须按米定位（12+300 和 12+900 之间的距离就是 600 米），只能用
// SVG 算坐标；车道和站区是等宽的离散格子，用 grid 反而能跟着视口走，硬塞进
// 定宽 SVG 会在窄屏上糊成一团。
//
// 三类怎么分：站点类型优先（tunnel → 纵断面），其次看 FA 的 pattern
// （channel → 车道），其余进站区网格。不靠 fa_type 字符串猜——模板可以新增，
// 分组规则不能每加一个模板就改一次。

const PROFILE_W = 800;
const PROFILE_H = 150;
const PAD = 44;

/** parseStake 把 "K12+300" 解析成米数；无法解析返回 null（不编造位置）。 */
export function parseStake(raw?: string): number | null {
  if (!raw) return null;
  const m = /^K?(\d+)\+(\d+)/i.exec(raw.trim());
  if (!m) return null;
  return Number(m[1]) * 1000 + Number(m[2]);
}

function groupBySite(items: ScreenFA[]): Map<string, ScreenFA[]> {
  const out = new Map<string, ScreenFA[]>();
  for (const fa of items) {
    const key = fa.site_code || '(未挂站点)';
    const list = out.get(key);
    if (list) list.push(fa);
    else out.set(key, [fa]);
  }
  return out;
}

function siteTypeOf(sites: ScreenFASite[], code: string): string {
  return sites.find((s) => s.site_code === code)?.site_type ?? '';
}

type Kind = 'tunnel' | 'lane' | 'station';

function kindOf(siteType: string, fas: ScreenFA[]): Kind {
  if (siteType === 'tunnel') return 'tunnel';
  if (fas.length > 0 && fas.every((f) => f.pattern === 'channel')) return 'lane';
  return 'station';
}

// ---------------------------------------------------------------------------
// 隧道纵断面
// ---------------------------------------------------------------------------

function TunnelProfile({
  siteCode,
  fas,
  onSelect,
}: {
  siteCode: string;
  fas: ScreenFA[];
  onSelect: (fa: ScreenFA) => void;
}) {
  const { tr } = useI18n();
  const placed = useMemo(() => {
    const withStake = fas
      .map((fa) => ({ fa, m: parseStake(fa.stake_number) }))
      .filter((x): x is { fa: ScreenFA; m: number } => x.m !== null);
    const missing = fas.filter((fa) => parseStake(fa.stake_number) === null);
    if (withStake.length === 0) {
      // 一个桩号都解析不出来：不能假装有位置，退化成等距排列并明说。
      return {
        points: fas.map((fa, i) => ({
          fa,
          x: fas.length === 1 ? PROFILE_W / 2 : PAD + (i * (PROFILE_W - 2 * PAD)) / (fas.length - 1),
          y: PROFILE_H / 2,
        })),
        missing,
        fallback: true,
      };
    }
    const min = Math.min(...withStake.map((x) => x.m));
    const max = Math.max(...withStake.map((x) => x.m));
    const span = max - min || 1;
    return {
      points: withStake.map(({ fa, m }, i) => ({
        fa,
        x: withStake.length === 1 ? PROFILE_W / 2 : PAD + ((m - min) / span) * (PROFILE_W - 2 * PAD),
        // 上下两行交错，桩号接近的两个 FA 不会叠在一起。
        y: i % 2 === 0 ? PROFILE_H / 2 - 26 : PROFILE_H / 2 + 26,
      })),
      missing,
      fallback: false,
    };
  }, [fas]);

  return (
    <div>
      <svg
        viewBox={`0 0 ${PROFILE_W} ${PROFILE_H}`}
        className="h-36 w-full"
        role="img"
        aria-label={tr(`${siteCode} 隧道纵断面`, `${siteCode} tunnel profile`)}
      >
        <line
          x1={PAD / 2}
          y1={PROFILE_H / 2}
          x2={PROFILE_W - PAD / 2}
          y2={PROFILE_H / 2}
          stroke="currentColor"
          className="text-zinc-700"
          strokeWidth="2"
        />
        {placed.points.map(({ fa, x, y }) => {
          const tone = faTone(fa.state);
          const label = tr(fa.name_zh, fa.name_en);
          return (
            <g key={fa.id} className="cursor-pointer" onClick={() => onSelect(fa)}>
              <rect
                x={x - 44}
                y={y - 13}
                width={88}
                height={26}
                rx={5}
                className={`${tone.fill} stroke-current ${tone.text}`}
                style={{ fillOpacity: 0.18 }}
                strokeWidth="1"
              />
              <text x={x} y={y} textAnchor="middle" dominantBaseline="central" fontSize="10" className={tone.text}>
                {label.length > 7 ? `${label.slice(0, 7)}…` : label}
              </text>
              <title>{`${label} · ${fa.stake_number ?? ''}`}</title>
            </g>
          );
        })}
      </svg>
      <p className="text-[11px] text-zinc-600">
        {placed.fallback
          ? tr('成员设备没有可用桩号，按 FA 顺序等距排列（不代表里程位置）。',
              'Members carry no usable stake number — FAs are spaced evenly and the layout is not to scale.')
          : tr('横轴按成员设备桩号定位，上下交错仅为避免重叠。',
              'Horizontal position follows member stake numbers; alternating rows only avoid overlap.')}
        {placed.missing.length > 0
          ? ` ${tr(`${placed.missing.length} 个 FA 无桩号，未上图。`, `${placed.missing.length} FA(s) without a stake are not drawn.`)}`
          : null}
      </p>
    </div>
  );
}

// ---------------------------------------------------------------------------
// 车道示意 / 站区示意
// ---------------------------------------------------------------------------

function FaTile({ fa, onSelect }: { fa: ScreenFA; onSelect: (fa: ScreenFA) => void }) {
  const { tr } = useI18n();
  const tone = faTone(fa.state);
  return (
    <button
      type="button"
      onClick={() => onSelect(fa)}
      className={`min-w-0 rounded-md border ${tone.border} bg-zinc-900/60 px-2.5 py-2 text-left transition hover:bg-zinc-800/70 focus:outline-none focus-visible:ring-2 focus-visible:ring-zinc-400`}
      title={fa.fa_code}
    >
      <div className="flex items-center gap-1.5">
        <span className={`inline-block h-2 w-2 shrink-0 rounded-full ${tone.dot}`} aria-hidden />
        <span className="truncate text-xs text-zinc-200">{tr(fa.name_zh, fa.name_en)}</span>
      </div>
      <div className="mt-0.5 truncate text-[11px] text-zinc-500">
        {fa.stake_number ? `${fa.stake_number} · ` : ''}
        {tr('成员', 'members')} {fa.members.length}
      </div>
    </button>
  );
}

function LaneStrip({ fas, onSelect }: { fas: ScreenFA[]; onSelect: (fa: ScreenFA) => void }) {
  const { tr } = useI18n();
  return (
    <div>
      <div className="flex flex-wrap gap-2">
        {fas.map((fa) => (
          <div key={fa.id} className="w-[132px]">
            <FaTile fa={fa} onSelect={onSelect} />
          </div>
        ))}
      </div>
      <p className="mt-1 text-[11px] text-zinc-600">
        {tr('车道型功能体按入口/出口顺序排列；颜色表示当前状态。',
            'Channel FAs are laid out in entry/exit order; colour is the current state.')}
      </p>
    </div>
  );
}

function StationGrid({ fas, onSelect }: { fas: ScreenFA[]; onSelect: (fa: ScreenFA) => void }) {
  const { tr } = useI18n();
  return (
    <div>
      <div className="grid grid-cols-2 gap-2 md:grid-cols-3">
        {fas.map((fa) => (
          <FaTile key={fa.id} fa={fa} onSelect={onSelect} />
        ))}
      </div>
      <p className="mt-1 text-[11px] text-zinc-600">
        {tr('站区内的功能体平铺展示，不表示物理位置。',
            'FAs in this site are tiled; the grid carries no physical meaning.')}
      </p>
    </div>
  );
}

// ---------------------------------------------------------------------------
// 下钻：FA → 成员设备（L2 → L3）
// ---------------------------------------------------------------------------

const ROLE_LABEL: Record<string, [string, string]> = {
  required: ['必需', 'Required'],
  redundant: ['冗余', 'Redundant'],
  optional: ['可选', 'Optional'],
};

export function FaDetailPanel({ fa, onClose }: { fa: ScreenFA; onClose: () => void }) {
  const { tr } = useI18n();
  return (
    <aside
      className="fixed right-0 top-0 z-40 flex h-full w-[380px] max-w-[92vw] flex-col border-l border-zinc-800 bg-zinc-950/95 backdrop-blur"
      role="dialog"
      aria-label={tr('功能体详情', 'Functional asset detail')}
    >
      <header className="flex items-start justify-between gap-3 border-b border-zinc-800 px-4 py-3">
        <div className="min-w-0">
          <div className="truncate text-sm font-medium text-zinc-100">{tr(fa.name_zh, fa.name_en)}</div>
          <div className="mt-0.5 truncate font-mono text-[11px] text-zinc-500">{fa.fa_code}</div>
        </div>
        <button
          type="button"
          onClick={onClose}
          className="rounded p-1 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-200"
          aria-label={tr('关闭', 'Close')}
        >
          <X size={16} />
        </button>
      </header>

      <div className="space-y-3 overflow-y-auto px-4 py-3 text-xs">
        <div className="flex items-center justify-between">
          <span className="text-zinc-500">{tr('状态', 'State')}</span>
          <FaStateBadge state={fa.state} />
        </div>
        {fa.state_reason ? (
          <div className="flex items-start justify-between gap-3">
            <span className="shrink-0 text-zinc-500">{tr('原因', 'Reason')}</span>
            <span className="break-words text-right text-zinc-300">{fa.state_reason}</span>
          </div>
        ) : null}
        <div className="flex items-center justify-between">
          <span className="text-zinc-500">{tr('桩号', 'Stake')}</span>
          <span className="text-zinc-300">{fa.stake_number || '—'}</span>
        </div>
        <div className="flex items-center justify-between">
          <span className="text-zinc-500">{tr('站点 / 路段', 'Site / section')}</span>
          <span className="text-zinc-300">{fa.site_code || '—'} / {fa.section_code || '—'}</span>
        </div>

        <div>
          <div className="mb-1.5 text-zinc-500">
            {tr('成员设备', 'Members')} · {fa.members.length}
          </div>
          {fa.members.length === 0 ? (
            <div className="rounded border border-dashed border-zinc-800 px-3 py-4 text-center text-[11px] text-zinc-500">
              {tr('该功能体还没有成员设备。', 'This FA has no member device yet.')}
            </div>
          ) : (
            <ul className="divide-y divide-zinc-800/70 rounded border border-zinc-800">
              {fa.members.map((m) => (
                <li key={m.resource_id} className="flex items-center justify-between gap-2 px-2.5 py-2">
                  <div className="min-w-0">
                    <div className="truncate text-zinc-200" title={m.name}>{m.name || m.resource_code}</div>
                    <div className="text-[11px] text-zinc-500">
                      {tr(...(ROLE_LABEL[m.role] ?? ['成员', 'Member']))}
                      {m.redundancy_group ? ` · ${m.redundancy_group}` : ''}
                      {m.stake_number ? ` · ${m.stake_number}` : ''}
                    </div>
                  </div>
                  <FaStateBadge state={m.status} />
                </li>
              ))}
            </ul>
          )}
        </div>

        <Link
          to={`/mechops/fa?id=${fa.id}`}
          className="inline-flex items-center gap-1 text-[11px] text-zinc-400 hover:text-zinc-200"
        >
          {tr('在功能体建模中打开', 'Open in FA modelling')}
          <ArrowRight size={12} />
        </Link>
      </div>
    </aside>
  );
}

// ---------------------------------------------------------------------------
// 汇总区
// ---------------------------------------------------------------------------

export function ScreenFASection({
  payload,
  onSelect,
}: {
  // undefined = 还在加载第一帧；null = 这一路请求失败。两者不能混：把失败
  // 画成「加载中」会让人一直等一个永远不会来的结果。
  payload: ScreenFAPayload | null | undefined;
  onSelect: (fa: ScreenFA) => void;
}) {
  const { tr } = useI18n();
  const groups = useMemo(() => (payload ? groupBySite(payload.items) : new Map<string, ScreenFA[]>()), [payload]);

  if (payload === undefined) {
    return <div className="text-xs text-zinc-500">{tr('正在加载功能体示意…', 'Loading functional assets…')}</div>;
  }
  if (payload === null) {
    return (
      <div className="rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-200">
        {tr('功能体示意加载失败，站点级数据不受影响。', 'The FA layer failed to load; site-level data is unaffected.')}
      </div>
    );
  }
  if (payload.items.length === 0) {
    return (
      <div className="rounded border border-dashed border-zinc-800 px-4 py-8 text-center">
        <div className="text-sm text-zinc-400">{tr('还没有功能体', 'No functional asset yet')}</div>
        <div className="mt-1 text-[11px] text-zinc-500">
          {tr('先按模板把一条隧道/收费站的功能体建出来，这里才会出现示意。',
              'Model the FAs of a tunnel or toll station from a template first; the schematics appear after that.')}
        </div>
        <Link
          to="/mechops/fa"
          className="mt-3 inline-flex items-center gap-1 rounded border border-zinc-700 px-3 py-1.5 text-xs text-zinc-200 hover:bg-zinc-800"
        >
          {tr('去建模', 'Model an FA')}
          <ArrowRight size={13} />
        </Link>
      </div>
    );
  }

  return (
    <div className="space-y-4">
      {Array.from(groups.entries()).map(([siteCode, fas]) => {
        const siteType = payload.sites.length > 0 ? siteTypeOf(payload.sites, siteCode) : '';
        const kind = kindOf(siteType, fas);
        const site = payload.sites.find((s) => s.site_code === siteCode);
        const title = site ? tr(site.name_zh, site.name_en) : siteCode;
        return (
          <div key={siteCode}>
            <div className="mb-1.5 flex items-center justify-between">
              <h3 className="text-xs text-zinc-300">
                {title}
                <span className="ml-2 text-[11px] text-zinc-600">
                  {kind === 'tunnel'
                    ? tr('隧道纵断面', 'Tunnel profile')
                    : kind === 'lane'
                      ? tr('车道示意', 'Lane layout')
                      : tr('站区示意', 'Station layout')}
                  {' · '}
                  {tr(`${fas.length} 个功能体`, `${fas.length} FA(s)`)}
                </span>
              </h3>
            </div>
            {kind === 'tunnel' ? (
              <TunnelProfile siteCode={siteCode} fas={fas} onSelect={onSelect} />
            ) : kind === 'lane' ? (
              <LaneStrip fas={fas} onSelect={onSelect} />
            ) : (
              <StationGrid fas={fas} onSelect={onSelect} />
            )}
          </div>
        );
      })}
      {payload.notes?.length ? (
        <ul className="text-[11px] text-zinc-600">
          {payload.notes.map((n) => (
            <li key={n}>{n}</li>
          ))}
        </ul>
      ) : null}
    </div>
  );
}
