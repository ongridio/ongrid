// Shared presentational helpers for the 机电运维 page group. Keeping the
// chips and the table shell here stops the ten pages from drifting apart
// (见 docs/design/frontend-design-language.md).
import type { ReactNode } from 'react';
import { tr as translate, useI18n } from '@/i18n/locale';
import { cn } from '@/lib/cn';
import { EmptyState, EmptyStateCard } from '@/components/ui';
import { STATUS_LABELS, LEVEL_LABELS, ORDER_STATUS_LABELS } from '@/api/mechops';

const statusTone: Record<string, string> = {
  online: 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300',
  degraded: 'border-amber-500/30 bg-amber-500/10 text-amber-300',
  offline: 'border-red-500/30 bg-red-500/10 text-red-300',
  unknown: 'border-zinc-600/50 bg-zinc-700/30 text-zinc-300',
  maintenance: 'border-sky-500/30 bg-sky-500/10 text-sky-300',
  retired: 'border-zinc-700 bg-zinc-800/40 text-zinc-500',
};

export function StatusChip({ status }: { status: string }) {
  const { tr } = useI18n();
  const pair = STATUS_LABELS[status] ?? ['未知', 'Unknown'];
  return (
    <span className={cn('inline-flex items-center rounded border px-1.5 py-0.5 text-[11px]', statusTone[status] ?? statusTone.unknown)}>
      {tr(pair[0], pair[1])}
    </span>
  );
}

const levelTone: Record<string, string> = {
  P1: 'border-red-500/40 bg-red-500/10 text-red-300',
  P2: 'border-amber-500/40 bg-amber-500/10 text-amber-300',
  P3: 'border-sky-500/40 bg-sky-500/10 text-sky-300',
  P4: 'border-emerald-500/40 bg-emerald-500/10 text-emerald-300',
};

export function LevelChip({ level }: { level: string }) {
  const { tr } = useI18n();
  const pair = LEVEL_LABELS[level] ?? [level, level];
  return (
    <span className={cn('inline-flex items-center rounded border px-1.5 py-0.5 text-[11px]', levelTone[level] ?? levelTone.P3)}>
      {tr(pair[0], pair[1])}
    </span>
  );
}

export function OrderStatusChip({ status }: { status: string }) {
  const { tr } = useI18n();
  const pair = ORDER_STATUS_LABELS[status] ?? [status, status];
  return (
    <span className="inline-flex items-center rounded border border-zinc-700 bg-zinc-800/40 px-1.5 py-0.5 text-[11px] text-zinc-300">
      {tr(pair[0], pair[1])}
    </span>
  );
}

export function KpiCard({ label, value, hint }: { label: string; value: ReactNode; hint?: string }) {
  return (
    <div className="rounded-lg border border-zinc-800/60 bg-zinc-900/40 px-4 py-3">
      <div className="text-xs text-zinc-500">{label}</div>
      <div className="mt-1 text-2xl font-semibold tabular-nums text-zinc-100">{value}</div>
      {hint && <div className="mt-0.5 text-[11px] text-zinc-600">{hint}</div>}
    </div>
  );
}

/** MeTable renders the dense resource table with the sticky action column. */
export function MeTable({
  head,
  children,
  empty,
}: {
  head: ReactNode[];
  children: ReactNode;
  empty?: ReactNode;
}) {
  return (
    <div className="og-resource-table overflow-x-auto rounded-lg border border-zinc-800/60">
      <table className="w-full min-w-[720px] border-collapse text-sm">
        <thead>
          <tr className="border-b border-zinc-800/60 bg-zinc-900/50 text-left text-xs text-zinc-500">
            {head.map((h, i) => (
              <th key={i} className="whitespace-nowrap px-3 py-2 font-medium">{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
      {empty}
    </div>
  );
}

/** InTableEmpty keeps the header visible while showing the empty state. */
export function InTableEmpty({ title, hint }: { title: string; hint?: string }) {
  return (
    <tr>
      <td colSpan={99}>
        <EmptyState title={title} hint={hint} />
      </td>
    </tr>
  );
}

export function PageEmpty({ title, hint, action }: { title: string; hint?: string; action?: ReactNode }) {
  return <EmptyStateCard title={title} hint={hint} action={action} />;
}

/** formatTime renders an ISO timestamp in the operator's local time. */
export function formatTime(v?: string): string {
  if (!v) return '—';
  const d = new Date(v);
  if (Number.isNaN(d.getTime())) return v;
  return d.toLocaleString();
}

/** Translator signature: `useI18n().tr` and the standalone `tr` both match. */
type Translator = (zh: string, en: string) => string;

/**
 * relativeTime renders "3 分钟前" / "3 min ago" style ages for the alert feed.
 *
 * `tr` defaults to the standalone translator so a caller outside React still
 * gets the active locale; in-component calls pass their own `tr` so the value
 * is recomputed on a locale switch (the ages are cheap string builds, no memo).
 * Units are translated separately from the number because tr() takes exactly
 * one zh/en pair and no placeholders.
 */
export function relativeTime(v?: string, tr: Translator = translate): string {
  if (!v) return '—';
  const t = new Date(v).getTime();
  if (Number.isNaN(t)) return v;
  const diff = Date.now() - t;
  const min = Math.floor(diff / 60000);
  if (min < 1) return tr('刚刚', 'Just now');
  if (min < 60) return `${min} ${tr('分钟前', 'min ago')}`;
  const hour = Math.floor(min / 60);
  if (hour < 24) return `${hour} ${tr('小时前', 'h ago')}`;
  return `${Math.floor(hour / 24)} ${tr('天前', 'd ago')}`;
}
