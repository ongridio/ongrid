// Shared presentational helpers for the 机电运维 page group. Keeping the
// chips and the table shell here stops the ten pages from drifting apart
// (见 docs/design/frontend-design-language.md).
import type { ReactNode } from 'react';
import {
  AlertTriangle, Archive, CircleAlert, CircleCheck, CircleHelp, CircleX, Inbox, Info, OctagonAlert,
  SearchX, ShieldAlert, TriangleAlert, Wrench,
} from 'lucide-react';
import { tr as translate, useI18n } from '@/i18n/locale';
import type { IconType } from '@/lib/icon';
import { cn } from '@/lib/cn';
import { EmptyState, EmptyStateCard } from '@/components/ui';
import { LIFECYCLE_LABELS, STATUS_LABELS, LEVEL_LABELS, ORDER_STATUS_LABELS } from '@/api/mechops';

const statusTone: Record<string, string> = {
  online: 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300',
  degraded: 'border-amber-500/30 bg-amber-500/10 text-amber-300',
  offline: 'border-red-500/30 bg-red-500/10 text-red-300',
  unknown: 'border-zinc-600/50 bg-zinc-700/30 text-zinc-300',
  // 维护/检修用灰（说明书 §3.11 的五态色表）：蓝色会被读成"在线"，而检修是
  // 「已知且不计入可用率」的第三态 —— 它既不是好也不是坏。
  maintenance: 'border-zinc-600/50 bg-zinc-700/30 text-zinc-300',
  retired: 'border-zinc-700 bg-zinc-800/40 text-zinc-500',
};

/**
 * statusIcon 是设备六态的第二重表达（颜色 + 图标 + 文字）。
 *
 * 设计语言要求语义不能只靠颜色传达（色弱 / 灰度截图 / 强光下的手机屏）。
 * 图标 `aria-hidden`：可访问名仍然是文字，`getByText` / `toHaveTextContent`
 * 一个字都不变。
 */
const statusIcon: Record<string, IconType> = {
  online: CircleCheck,
  degraded: TriangleAlert,
  offline: CircleX,
  maintenance: Wrench,
  unknown: CircleHelp,
  retired: Archive,
};

export function StatusChip({ status }: { status: string }) {
  const { tr } = useI18n();
  const pair = STATUS_LABELS[status] ?? ['未知', 'Unknown'];
  const Icon = statusIcon[status] ?? CircleHelp;
  // unknown 额外加虚线边框：它和 maintenance 都是灰，但 unknown 是"不知道
  // （缺数据）"、maintenance 是"检修中（已知）"—— 两者必须可分。
  const tone = statusTone[status] ?? statusTone.unknown;
  const toneClass =
    status === 'unknown' ? cn(tone, 'border-dashed') : tone;
  return (
    // whitespace-nowrap: a squeezed status column used to wrap 「维护中」 into
    // one glyph per line (30x46px), which reads as a broken cell.
    <span className={cn('inline-flex items-center gap-1 whitespace-nowrap rounded border px-1.5 py-0.5 text-[11px]', toneClass)}>
      <Icon size={12} aria-hidden="true" />
      {tr(pair[0], pair[1])}
    </span>
  );
}

/**
 * lifecycleTone / lifecycleIcon 是 FR-102 六态生命周期的颜色 + 图标 + 文字
 * 三重表达。它与 StatusChip（运行状态：在线/离线…）是两个不同的维度，
 * 台账里并排出现时必须一眼分得清：运行状态回答「现在通不通」，生命周期
 * 回答「处在采购到退役的哪一步」。
 */
const lifecycleTone: Record<string, string> = {
  planning: 'border-sky-500/30 bg-sky-500/10 text-sky-300',
  purchased: 'border-sky-500/30 bg-sky-500/10 text-sky-300',
  installed: 'border-sky-500/30 bg-sky-500/10 text-sky-300',
  in_service: 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300',
  maintenance: 'border-amber-500/30 bg-amber-500/10 text-amber-300',
  retired: 'border-zinc-700 bg-zinc-800/40 text-zinc-500',
};

const lifecycleIcon: Record<string, IconType> = {
  planning: CircleHelp,
  purchased: CircleHelp,
  installed: CircleHelp,
  in_service: CircleCheck,
  maintenance: Wrench,
  retired: Archive,
};

/** LifecycleChip renders one of the six FR-102 lifecycle states. */
export function LifecycleChip({ state }: { state?: string }) {
  const { tr } = useI18n();
  const key = state || 'in_service';
  const pair = LIFECYCLE_LABELS[key] ?? [key, key];
  const Icon = lifecycleIcon[key] ?? CircleHelp;
  return (
    <span className={cn(
      'inline-flex items-center gap-1 whitespace-nowrap rounded border px-1.5 py-0.5 text-[11px]',
      lifecycleTone[key] ?? lifecycleTone.in_service,
    )}>
      <Icon size={12} aria-hidden="true" />
      {tr(pair[0], pair[1])}
    </span>
  );
}

const levelTone: Record<string, string> = {
  P1: 'border-red-500/40 bg-red-500/10 text-red-300',
  // P2 橙 / P3 黄 / P4 蓝：说明书 §3.11 的告警级别色表。之前是 amber/sky/emerald，
  // 那套是从"绿=好"推出来的，而 P2 是「严重」不是「差不多好」。
  P2: 'border-orange-500/40 bg-orange-500/10 text-orange-300',
  P3: 'border-yellow-500/40 bg-yellow-500/10 text-yellow-300',
  P4: 'border-sky-500/40 bg-sky-500/10 text-sky-300',
};

/** levelIcon 是告警级别的第二重表达（图标 + 颜色 + 文字）。 */
const levelIcon: Record<string, IconType> = {
  P1: OctagonAlert,
  P2: TriangleAlert,
  P3: CircleAlert,
  P4: Info,
};

/**
 * LevelChip renders the alert level. `compact` keeps only the level code and
 * moves the word («P2 严重» / «P2 Major») into the title.
 *
 * The nine-column rule-template table needs it: at 1280px the English chip
 * «P1 Critical» costs ~37px more than the Chinese one, and that alone decided
 * whether the table fitted. The colour already encodes the level and the code
 * is the identifier, so slimming the chip costs no meaning — the word stays on
 * hover. The default (full label) is unchanged for every other mechops page.
 *
 * `compact` 也渲染图标（12px 比省下的字宽更小）：级别是"扫一列"的信息，图标
 * 是灰度截图里唯一还剩下的语义。
 */
export function LevelChip({ level, compact = false }: { level: string; compact?: boolean }) {
  const { tr } = useI18n();
  const pair = LEVEL_LABELS[level] ?? [level, level];
  const full = tr(pair[0], pair[1]);
  const Icon = levelIcon[level] ?? Info;
  return (
    <span
      className={cn('inline-flex items-center gap-1 rounded border px-1.5 py-0.5 text-[11px]', levelTone[level] ?? levelTone.P3)}
      title={compact ? full : undefined}
    >
      <Icon size={12} aria-hidden="true" />
      {compact ? level : full}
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

// ---------------------------------------------------------------------------
// 页面根与横向溢出（踩过的坑，改布局前先读这 20 行）
//
// mechops 在 Layout 内的每个页面根都写成：
//   flex min-h-0 w-full min-w-0 flex-col overflow-y-auto
// 三个类名各自解决一个独立问题，缺一个就复现一个 bug：
//   min-w-0         根是 Layout `flex-1 min-w-0 overflow-hidden` 的 flex item，
//                   flex item 的 min-width:auto 会取内容的 min-content，页面
//                   就再也收不回视口宽度（实测 390 视口下根宽 773）。
//   overflow-y-auto shell 是 overflow:hidden，页面不自带滚动条就没有任何滚动
//                   容器——站点/采集/导入的表单比视口高时，保存键永远点不到。
//   w-full truncate 之外没有兜底，别指望父级替子级收窄。
//
// ⚠️ 但 `overflow-y: auto` 会按 CSS 规定把 `overflow-x` 一并计算成 `auto`。
// 后果是：残留的横向溢出不再表现为「元素被裁掉」，而是「能滚」——用「元素
// rect 是否越过容器」的探针、并且跳过 overflow 为 auto/scroll 的祖先时，这类
// 溢出会被静默清零（Types / Overview 的 412px 就是这样漏掉的）。
//
// 判横向溢出只有一条口径：
//   pageRoot.scrollWidth - pageRoot.clientWidth === 0
// 唯一豁免是 `.og-resource-table` 自己那一层有意设计的内滚动。
// 不要用 documentElement.scrollWidth —— Layout 是 `w-screen overflow-hidden`，
// 全局把溢出裁掉了，那个差值恒为 0，断言永远 PASS。
//
// grid 还要多一层：grid item 的 min-width:auto 会把表格 `min-w-[720px]` 的
// min-content 算进轨道（实测 gridTemplateColumns 变成 "722px"，而根只有
// 334px），给表格外层加 min-w-0 管不到轨道这一级。所以装密集表格的 grid item
// 一律要 min-w-0，固定列 + 弹性列写作 `lg:grid-cols-[320px_minmax(0,1fr)]`。
// ---------------------------------------------------------------------------

/** MeTable renders the dense resource table with the sticky action column. */
export function MeTable({
  head,
  children,
  empty,
  stickyActions = false,
}: {
  head: ReactNode[];
  children: ReactNode;
  empty?: ReactNode;
  /**
   * stickyActions pins the last header cell to the right edge, for tables whose
   * body cells carry `sticky right-0`. Without it the action column's icons are
   * pinned but its title scrolls away: on an en table at 1280 the 「Actions」
   * header sat 92px outside the viewport while the icons stayed visible, so the
   * column had no label at all.
   */
  stickyActions?: boolean;
}) {
  return (
    // max-w-full + min-w-0 keep the scroll container from taking its
    // min-content width (the table's min-w-[720px]) as its own width: without
    // them the whole page grew to 720+ on a 390px viewport and the sticky
    // action column was clipped instead of scrolling inside this box.
    <div className="og-resource-table max-w-full min-w-0 overflow-x-auto rounded-lg border border-zinc-800/60">
      <table className="w-full min-w-[720px] border-collapse text-sm">
        <thead>
          <tr className="border-b border-zinc-800/60 bg-zinc-900/50 text-left text-xs text-zinc-500">
            {head.map((h, i) => {
              const isActionHead = stickyActions && i === head.length - 1;
              return (
                <th key={i} className={cn('whitespace-nowrap px-3 py-2 font-medium', isActionHead && 'me-actions-head')}>
                  {h}
                </th>
              );
            })}
          </tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
      {empty}
    </div>
  );
}

// ---------------------------------------------------------------------------
// Four-state data regions (HLD 8.5)
//
// Every data region distinguishes:
//   empty     首次无数据        first run, nothing recorded yet
//   no-result 筛选无结果        a filter is active and hides everything
//   forbidden 无权限            the caller has no grant for this section (403)
//   error     失败              the request failed
// One generic "no data" card for all four was the bug: a 403 or a 500 used to
// render "暂无工单" under the error banner, and a filtered 0-hit list claimed the
// ledger itself was empty.
// ---------------------------------------------------------------------------

/** EmptyReason is the state of a data region that has no rows to draw. */
export type EmptyReason = 'empty' | 'no-result' | 'forbidden' | 'error';

/**
 * BlockState is the full render decision for one data region: the four HLD 8.5
 * states plus the two states a region also needs — still loading, or ready to
 * draw rows.
 */
export type BlockState = EmptyReason | 'loading' | 'ready';

/** isForbidden reports whether err is the mechops 403 (ApiError from @/api/client). */
export function isForbidden(err: unknown): boolean {
  const e = err as { status?: number; code?: string } | null | undefined;
  return Boolean(e) && (e?.status === 403 || e?.code === 'mechops.forbidden');
}

/**
 * isConflict reports whether err is the mechops 409 (site still has children or
 * resources, a resource already bound to a profile on that edge, a stale
 * version bump, ...). Callers turn it into a readable sentence instead of
 * surfacing the raw envelope.
 */
export function isConflict(err: unknown): boolean {
  const e = err as { status?: number; code?: string } | null | undefined;
  return Boolean(e) && (e?.status === 409 || e?.code === 'mechops.conflict');
}

/**
 * isInvalidArgument reports whether err is a deterministic 400 — the server
 * looked at the request and refused it ("site filter matches 25000 sites, above
 * the 20000 limit; narrow it with section, resource_type or subtype"). It is
 * the opposite of a transient failure: retrying the same request will be
 * refused the same way, so the UI must show the server's own sentence and must
 * NOT offer a retry button. Same duck typing as isForbidden so a plain object
 * from a test works.
 */
export function isInvalidArgument(err: unknown): boolean {
  const e = err as { status?: number; code?: string } | null | undefined;
  return Boolean(e) && (e?.status === 400 || e?.code === 'mechops.invalid_argument');
}

/** errorText narrows an unknown fetch error to its message. */
export function errorText(err: unknown): string {
  if (err instanceof Error) return err.message;
  return err == null ? '' : String(err);
}

/**
 * emptyReasonFor picks the state of a region with no rows. An error always wins
 * over the empty copy (a failed fetch must never claim "no data"), and an active
 * filter turns a plain empty region into no-result.
 */
export function emptyReasonFor(err: unknown, hasFilters = false): EmptyReason {
  if (err) return isForbidden(err) ? 'forbidden' : 'error';
  return hasFilters ? 'no-result' : 'empty';
}

/**
 * blockState collapses the condition every page used to inline
 * (`rows.length === 0 && !loading`) into one decision:
 *
 *   rows > 0                       -> ready   (a stale table stays visible when a
 *                                              poll refresh fails; the page keeps
 *                                              its inline warning banner)
 *   no rows + error                -> forbidden | error
 *   no rows + first load in flight -> loading (deliberately no skeleton: the
 *                                              design language forbids placeholder
 *                                              shapes, so the region stays blank
 *                                              instead of flashing a wrong label)
 *   no rows otherwise              -> no-result | empty
 */
export function blockState(opts: {
  error: unknown;
  rowCount: number;
  loading?: boolean;
  hasFilters?: boolean;
}): BlockState {
  if (opts.rowCount > 0) return 'ready';
  if (opts.error) return emptyReasonFor(opts.error, opts.hasFilters);
  if (opts.loading) return 'loading';
  return opts.hasFilters ? 'no-result' : 'empty';
}

/** Pair is one tr('中文','English') pair. */
type Pair = [string, string];

/** emptyReasonMeta is the icon and default copy of each state. */
const emptyReasonMeta: Record<EmptyReason, { icon: IconType; title: Pair; hint: Pair }> = {
  empty: {
    icon: Inbox,
    title: ['暂无数据', 'No data yet'],
    hint: ['该数据块还没有任何记录', 'Nothing has been recorded in this block yet'],
  },
  'no-result': {
    icon: SearchX,
    title: ['筛选无结果', 'No matches'],
    hint: ['清除筛选条件后重试', 'Clear the filters and retry'],
  },
  forbidden: {
    icon: ShieldAlert,
    title: ['无权查看', 'Access denied'],
    // 文案逐字对齐说明书 §3.11：「无权限访问该资源，请联系管理员；不暴露资源是否
    // 存在」。**必须与整页 403（PageGuard 的 PageForbidden）逐字相同** —— 区域级
    // 与整页级给出两种说法，会让"到底是没数据还是我没权限"这个问题在同一个产品
    // 里有两个答案。
    //
    // 旧文案曾把「这是权限问题，不是没有数据」写成正文（意图是对的：先说是权限
    // 问题）。正文回到说明书原文后，这套意图的落点是：区域级与整页级的句子一字
    // 不差 + 403 的 body 统一 mechops.forbidden（后端不区分资源是否存在）。
    hint: [
      '无权限访问该资源，请联系管理员',
      'You have no permission to access this resource. Contact an administrator.',
    ],
  },
  error: {
    icon: AlertTriangle,
    title: ['加载失败', 'Failed to load'],
    hint: [
      '接口调用失败，请稍后重试；若持续失败请查看 Manager 日志。',
      'The request failed. Retry shortly; if it persists, check the Manager log.',
    ],
  },
};

/** InTableEmpty keeps the header visible while showing a region state. */
export function InTableEmpty({
  title,
  hint,
  reason = 'empty',
  error,
}: {
  title?: string;
  hint?: string;
  reason?: EmptyReason;
  /** Same contract as PageEmpty: a reason="error" cell that is a deterministic
   *  400 shows the server's own sentence instead of the generic copy. */
  error?: unknown;
}) {
  const { tr } = useI18n();
  const meta = emptyReasonMeta[reason];
  const refused = reason === 'error' && isInvalidArgument(error);
  return (
    <tr>
      <td colSpan={99}>
        <EmptyState
          role={reason === 'error' ? 'alert' : undefined}
          icon={meta.icon}
          title={refused ? tr('请求被拒绝', 'Request rejected') : title ?? tr(...meta.title)}
          hint={refused ? errorText(error) : hint ?? tr(...meta.hint)}
        />
      </td>
    </tr>
  );
}

/**
 * InCardEmpty keeps the "already inside a Card" state without nesting a second
 * card inside it.
 *
 * `PageEmpty` renders `EmptyStateCard` (its own border + surface). Putting that
 * inside an existing `Card` produces a card-in-card: two borders, two surfaces,
 * and the inner one silently re-centres content that the outer card already
 * frames. The design language is explicit about it — 独立列表用
 * `EmptyStateCard`，已有容器内用 `EmptyState`. This is the in-container twin of
 * `InTableEmpty` (which exists for table bodies).
 */
export function InCardEmpty({
  title,
  hint,
  action,
  reason = 'empty',
  error,
}: {
  title?: string;
  hint?: string;
  action?: ReactNode;
  reason?: EmptyReason;
  error?: unknown;
}) {
  const { tr } = useI18n();
  const meta = emptyReasonMeta[reason];
  // Same refusal rule as PageEmpty: a deterministic 400 shows the server's own
  // sentence and gets no retry entry (retrying cannot change the answer).
  const refused = reason === 'error' && isInvalidArgument(error);
  return (
    <EmptyState
      role={reason === 'error' ? 'alert' : undefined}
      icon={meta.icon}
      title={refused ? tr('请求被拒绝', 'Request rejected') : title ?? tr(...meta.title)}
      hint={refused ? errorText(error) : hint ?? tr(...meta.hint)}
      action={refused ? undefined : action}
      className="flex min-h-40 flex-col items-center justify-center gap-2 px-2 py-4 text-center"
    />
  );
}

export function PageEmpty({
  title,
  hint,
  action,
  reason = 'empty',
  error,
}: {
  title?: string;
  hint?: string;
  action?: ReactNode;
  reason?: EmptyReason;
  /**
   * The failure behind reason="error"/"forbidden". Passing it lets the card tell
   * a refusal from a transient failure; without it the card renders the generic
   * copy and whatever action the caller passed.
   */
  error?: unknown;
}) {
  const { tr } = useI18n();
  const meta = emptyReasonMeta[reason];
  // 400 invalid_argument is a refusal, not an outage: the server already said
  // what is wrong and retrying cannot change the answer. Show that sentence in
  // place of the 「请稍后重试」 hint (which would be advice that cannot work) and
  // drop the retry button (every caller passes a retry for reason="error").
  const refused = reason === 'error' && isInvalidArgument(error);
  return (
    <EmptyStateCard
      // The failure card is the only announcement a screen reader gets when the
      // region has no rows; without a live role the refusal would be silent.
      role={reason === 'error' ? 'alert' : undefined}
      icon={meta.icon}
      title={refused ? tr('请求被拒绝', 'Request rejected') : title ?? tr(...meta.title)}
      hint={refused ? errorText(error) : hint ?? tr(...meta.hint)}
      action={refused ? undefined : action}
    />
  );
}

/**
 * StaleBanner is the inline warning above rows that are still on screen from the
 * last successful load while the latest poll failed. Keeping the rows visible is
 * deliberate (a blip must not wipe the console), but they are labelled as stale
 * so the operator never mistakes them for current values.
 */
export function StaleBanner({ error }: { error: unknown }) {
  const { tr } = useI18n();
  const refused = isInvalidArgument(error);
  return (
    <div role="status" className="rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200">
      {tr('刷新失败，以下为上一次成功加载的数据：', 'Refresh failed; showing the last successful load:')}
      {refused ? (
        // 服务端原文是一整句英文，直接接在中文提示后面会读成中英夹生；独占
        // 一行并用 <code> 标出「这是后端原话」，读屏也按块读。
        <code className="mt-1 block break-words font-mono text-[11px]">{errorText(error)}</code>
      ) : (
        <span> {errorText(error)}</span>
      )}
    </div>
  );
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

/**
 * buildTypeLabelMap 把资源类型目录折叠成 `name → [中文名, 英文名]`（r44 / §4.4）。
 *
 * 为什么提到 _shared：台账页与总览页都要按**目录**显示类型名（不是前端硬编码
 * 的 RESOURCE_TYPE_LABELS），而两页各写一遍必然漂 —— P2-02③ 的验收原文就是
 * 「总览与台账同名」。`RESOURCE_TYPE_LABELS` 仍作为目录拉不到时的兜底（见调用方）。
 */
export function buildTypeLabelMap(types: { name: string; display_name_zh?: string; display_name_en?: string }[]): Map<string, [string, string]> {
  const m = new Map<string, [string, string]>();
  for (const t of types) {
    const zh = t.display_name_zh?.trim() || t.name;
    const en = t.display_name_en?.trim() || t.name;
    m.set(t.name, [zh, en]);
  }
  return m;
}

/**
 * OrderDuplicateView / OrderDuplicateDetail 是 409 `mechops.order_duplicate`
 * 的 `details` 段（r44 / P2-11 / A7+A8）。
 *
 * `existing_orders` 是**最新在前、最多 10 条**的命中清单，`related_count` 是
 * 全量命中数 —— 所以 UI 必须两个都显示（"共 29 张，最新 5 张是这些"），
 * 只列清单不报总数会把 29 张的现场说成 10 张。
 */
export type OrderDuplicateView = {
  id: number;
  order_no: string;
  status: string;
  level_code: string;
  title: string;
  created_at: string;
};

export type OrderDuplicateDetail = {
  existing_order?: OrderDuplicateView;
  existing_orders?: OrderDuplicateView[];
  related_count?: number;
  accept_force?: boolean;
};

/**
 * orderDuplicateDetail 从任意错误里取出判重 details（PC 的 ApiError 与 H5 的
 * H5ApiError 都带 `code`/`payload`，这里 duck typing 取，不 import 两个类）。
 *
 * 返回 `null` = 这不是判重 409（别的 409 原样展示后端文案，不许弹"仍然建单"）。
 */
export function orderDuplicateDetail(err: unknown): OrderDuplicateDetail | null {
  if (!err || typeof err !== 'object') return null;
  const e = err as { code?: string; payload?: unknown };
  if (e.code !== 'mechops.order_duplicate') return null;
  const payload = e.payload as { details?: Record<string, unknown>; data?: Record<string, unknown> } | null | undefined;
  const raw = (payload?.details ?? payload?.data) as Record<string, unknown> | undefined;
  if (!raw) return null;
  const list = Array.isArray(raw.existing_orders)
    ? (raw.existing_orders as OrderDuplicateView[])
    : raw.existing_order ? [raw.existing_order as OrderDuplicateView] : [];
  return {
    existing_order: raw.existing_order as OrderDuplicateView | undefined,
    existing_orders: list,
    related_count: typeof raw.related_count === 'number' ? raw.related_count : list.length,
    accept_force: raw.accept_force === true,
  };
}
