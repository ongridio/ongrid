import {
  CircleCheck, CircleHelp, CircleX, TriangleAlert, Wrench,
} from 'lucide-react';
import { useI18n } from '@/i18n/locale';
import type { IconType } from '@/lib/icon';

// FaStateBadge — 功能体状态徽标（T-22 的交付物之一）。
//
// 颜色刻意不接主题变量：一屏统管是脱离 Layout 的深色大屏（bg-zinc-950），
// 语义色变量在这里解析成浅色主题的深字，反而看不清。其它页面请用
// `text-text-muted` 这类语义类，不要照搬这里的固定色。
//
// 状态取值来自 model.FaState*（normal / degraded / down / maintenance /
// unknown），与设备状态词表不同：设备的 offline 到功能体这一层叫 down。
//
// 五态色表（说明书 §3.11，全站唯一真源在这里；其它页面用同样的类）：
//   normal      emerald 实心
//   degraded    amber   实心
//   down        red     实心
//   maintenance zinc    实心（**灰** —— 蓝色会被读成"在线"，而检修是"已知且不
//                        计入可用率"的第三态，既不是好也不是坏）
//   unknown     zinc    **虚线边框**（缺数据 ≠ 检修中：两者都是灰，只有虚线能把
//                        "不知道"和"在检修"分开）
const TONE: Record<string, { dot: string; text: string; border: string; fill: string; label: [string, string] }> = {
  normal: {
    dot: 'bg-emerald-400',
    text: 'text-emerald-300',
    border: 'border-emerald-500/30',
    fill: 'fill-emerald-400',
    label: ['正常', 'Normal'],
  },
  degraded: {
    dot: 'bg-amber-400',
    text: 'text-amber-300',
    border: 'border-amber-500/30',
    fill: 'fill-amber-400',
    label: ['降级', 'Degraded'],
  },
  down: {
    dot: 'bg-red-400',
    text: 'text-red-300',
    border: 'border-red-500/30',
    fill: 'fill-red-400',
    label: ['不可用', 'Down'],
  },
  maintenance: {
    dot: 'bg-zinc-400',
    text: 'text-zinc-300',
    border: 'border-zinc-600/50',
    fill: 'fill-zinc-400',
    label: ['检修', 'Maintenance'],
  },
  unknown: {
    dot: 'bg-zinc-500',
    text: 'text-zinc-400',
    border: 'border-zinc-600/50 border-dashed',
    fill: 'fill-zinc-500',
    label: ['未知', 'Unknown'],
  },
};

/**
 * FA_STATE_ICONS 是五态的第二重表达（颜色 + 图标 + 文字）。
 *
 * 图标只做 `aria-hidden`：可访问名仍是文字，`getByText` 一个字都不变；而灰度
 * 截图 / 色弱 / 强光下的手机屏上，颜色分不开时还有形状。
 */
export const FA_STATE_ICONS: Record<string, IconType> = {
  normal: CircleCheck,
  degraded: TriangleAlert,
  down: CircleX,
  maintenance: Wrench,
  unknown: CircleHelp,
};

export function faTone(state: string) {
  return TONE[state] ?? TONE.unknown;
}

/** faStateIcon 给未知状态兜底到 unknown 的问号（不画一个"正常"的对勾）。 */
export function faStateIcon(state: string): IconType {
  return FA_STATE_ICONS[state] ?? CircleHelp;
}

/**
 * FaStateIcon renders only the state glyph (12px, aria-hidden).
 *
 * 给"外面已经有文字"的地方用（示意图节点、图例）：那里再叠一个文字徽标会让
 * 一行里出现两个「正常」。
 */
export function FaStateIcon({ state, size = 12, className = '' }: { state: string; size?: number; className?: string }) {
  const Icon = faStateIcon(state);
  return <Icon size={size} className={className} aria-hidden="true" />;
}

export function FaStateBadge({
  state,
  showLabel = true,
  className = '',
}: {
  state: string;
  showLabel?: boolean;
  className?: string;
}) {
  const { tr } = useI18n();
  const tone = faTone(state);
  const Icon = faStateIcon(state);
  return (
    <span className={`inline-flex items-center gap-1.5 ${className}`}>
      <span className={`inline-flex items-center gap-1 rounded border px-1 py-0.5 ${tone.border}`}>
        <span className={`inline-block h-2 w-2 rounded-full ${tone.dot}`} aria-hidden />
        <Icon size={12} aria-hidden="true" />
        {showLabel ? <span className={`text-[11px] ${tone.text}`}>{tr(...tone.label)}</span> : null}
      </span>
      <span className="sr-only">{tr(...tone.label)}</span>
    </span>
  );
}

export function FaStateLegend() {
  const { tr } = useI18n();
  return (
    <div className="flex flex-wrap items-center gap-3 text-[11px] text-zinc-500">
      {(['normal', 'degraded', 'down', 'maintenance', 'unknown'] as const).map((key) => (
        <span key={key} className="inline-flex items-center gap-1">
          {/* unknown 的图例样块画成**虚线小方框**：示意图里的节点仍是实心点
              （SVG 虚线圆点在小尺寸下不可读），所以图例是唯一能把"灰点=不知道"
              与"灰点=检修中"分开的地方。 */}
          {key === 'unknown' ? (
            <span className="inline-block h-2.5 w-2.5 rounded-sm border border-dashed border-zinc-500" aria-hidden />
          ) : (
            <span className={`inline-block h-2 w-2 rounded-full ${TONE[key].dot}`} aria-hidden />
          )}
          <FaStateIcon state={key} />
          {tr(...TONE[key].label)}
        </span>
      ))}
    </div>
  );
}
