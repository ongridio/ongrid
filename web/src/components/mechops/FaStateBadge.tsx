import { useI18n } from '@/i18n/locale';

// FaStateBadge — 功能体状态徽标（T-22 的交付物之一）。
//
// 颜色刻意不接主题变量：一屏统管是脱离 Layout 的深色大屏（bg-zinc-950），
// 语义色变量在这里解析成浅色主题的深字，反而看不清。其它页面请用
// `text-text-muted` 这类语义类，不要照搬这里的固定色。
//
// 状态取值来自 model.FaState*（normal / degraded / down / maintenance /
// unknown），与设备状态词表不同：设备的 offline 到功能体这一层叫 down。
const TONE: Record<string, { dot: string; text: string; border: string; fill: string; label: [string, string] }> = {
  normal: {
    dot: 'bg-emerald-400',
    text: 'text-emerald-300',
    border: 'border-emerald-400/40',
    fill: 'fill-emerald-400',
    label: ['正常', 'Normal'],
  },
  degraded: {
    dot: 'bg-amber-400',
    text: 'text-amber-300',
    border: 'border-amber-400/40',
    fill: 'fill-amber-400',
    label: ['降级', 'Degraded'],
  },
  down: {
    dot: 'bg-red-400',
    text: 'text-red-300',
    border: 'border-red-400/40',
    fill: 'fill-red-400',
    label: ['不可用', 'Down'],
  },
  maintenance: {
    dot: 'bg-sky-400',
    text: 'text-sky-300',
    border: 'border-sky-400/40',
    fill: 'fill-sky-400',
    label: ['检修', 'Maintenance'],
  },
  unknown: {
    dot: 'bg-zinc-500',
    text: 'text-zinc-400',
    border: 'border-zinc-600',
    fill: 'fill-zinc-500',
    label: ['未知', 'Unknown'],
  },
};

export function faTone(state: string) {
  return TONE[state] ?? TONE.unknown;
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
  return (
    <span className={`inline-flex items-center gap-1.5 ${className}`}>
      <span className={`inline-block h-2 w-2 rounded-full ${tone.dot}`} aria-hidden />
      {showLabel ? <span className={`text-[11px] ${tone.text}`}>{tr(...tone.label)}</span> : null}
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
          <span className={`inline-block h-2 w-2 rounded-full ${TONE[key].dot}`} />
          {tr(...TONE[key].label)}
        </span>
      ))}
    </div>
  );
}
