import { useI18n } from '@/i18n/locale';
import { cn } from '@/lib/cn';

// ---------------------------------------------------------------------------
// T-42 / StockLevelBar —— 一条件库存的看板水位条
//
// 它回答一个问题：**这个柜子里的这一件，还剩多少、离下限还有多远**。
// 三个数字（qty / min / max）必须在同一条上，因为它们的意义只在相互比较时
// 才存在：单看 "3" 无法判断是多是少。
//
// 三条口径写死在这里，因为它们是整个备件线的地基：
//
//  1. **低于下限的判定只有一条**：`min_qty > 0 && qty < min_qty`（R-37-3）。
//     `min_qty=0` 表示「这个库位没设下限」，不是「下限是 0 所以永远不低」。
//     服务端的 `below_min` 过滤与 `LevelRow.ComputeLow()` 是两份实现（QA 已验
//     两者一致），前端这里是第三份 —— 三处必须同一条规则，否则同一个柜子在
//     列表、告警和这条上会显示两种状态。**故意不读服务端返回的 `low`**：
//     读它等于把「显示」与「过滤」交给两个来源，而它们某天必然会不一致；
//     这里读原始数字，规则只有一处。
//  2. **空箱（qty=0）不是「低于下限」的下位**：它是另一件事 —— 扫码空箱会
//     开补货单（R-37-7），而「低于下限」只是提醒。所以空箱用红色、低库存用
//     琥珀色，且两者的文案不同。
//  3. **`max_qty=0` 表示没设上限**，不是「上限为 0」：那时条的长度无法用比例
//     表达，用「有量即满格」处理，绝不把 3/0 算成无穷大或 0%（0% 会让一条
//     有货的水位在页面上看起来是空的 —— 那是最坏的一种错）。
// ---------------------------------------------------------------------------

/**
 * isLowStock reports whether a level is below its configured floor.
 *
 * 这是前端唯一的「低于下限」判定，页面上的黄标与条的颜色都调它。参数用原始
 * 数字而不是 `StockLevelRow`：盘点明细、补货单里也有数量，它们该用同一条规则。
 */
export function isLowStock(qty: number, minQty: number): boolean {
  return minQty > 0 && qty < minQty;
}

/** levelBarState 把数量映射成三态（与后端 `kanban_state` 闭集同名）。 */
export type LevelBarState = 'full' | 'low' | 'empty';

export function levelBarState(qty: number, minQty: number): LevelBarState {
  if (qty <= 0) return 'empty';
  return isLowStock(qty, minQty) ? 'low' : 'full';
}

const barTone: Record<LevelBarState, string> = {
  // ⚠️ 轨道底是 `bg-zinc-800`，而 index.css 里 `html.light .bg-zinc-800` 会把它
  // 映射成 slate-200 —— 所以轨道**不是**"固定深色、与主题无关"（P11：这里原先
  // 的注释写错了，差点让下一个人按错的假设去调色）。正确的事实是：深浅两套主题
  // 下轨道都足够淡，而这三条 -500 的前景在两套主题里都有对比度，所以不需要为
  // light 单独写一套值。
  full: 'bg-emerald-500',
  low: 'bg-amber-500',
  empty: 'bg-red-500',
};

export type StockLevelBarProps = {
  qty: number;
  minQty: number;
  maxQty: number;
  /** 单位（个 / 米 / 卷…），只进 aria-label，不占版面 */
  unit?: string;
  /** 收窄轨道宽度用（密集表格里 96px 默认值刚好） */
  className?: string;
};

/**
 * StockLevelBar renders the kanban level bar.
 *
 * 它**不渲染文字状态**（「低于下限」那个黄标由调用方的 `Chip` 负责）：同一条
 * 事实在条上和标签上各写一遍，会让两处有机会说不同的话。这里只画条，并把完整
 * 语义放进 aria-label —— 读屏用户拿到的是一句话，而不是三个数字的拼接。
 */
export function StockLevelBar({ qty, minQty, maxQty, unit, className }: StockLevelBarProps) {
  const { tr } = useI18n();
  const state = levelBarState(qty, minQty);
  // 无上限时的比例基准：取三者最大值兜底，保证有条量就有长度。
  const denominator = maxQty > 0 ? maxQty : Math.max(qty, minQty, 1);
  const filledPct = Math.max(0, Math.min(100, (qty / denominator) * 100));
  const minPct = minQty > 0 ? Math.min(100, (minQty / denominator) * 100) : 0;

  const stateWord =
    state === 'empty' ? tr('空箱', 'Empty') : state === 'low' ? tr('低于下限', 'Below floor') : tr('正常', 'OK');
  const label = [
    tr('数量', 'Qty'), String(qty),
    tr('下限', 'floor'), String(minQty),
    tr('上限', 'ceiling'), maxQty > 0 ? String(maxQty) : tr('未设置', 'not set'),
    stateWord,
    unit ?? '',
  ].filter(Boolean).join(' ');

  return (
    <span className={cn('inline-flex min-w-0 items-center gap-2', className)} data-level-state={state}>
      <span
        role="img"
        aria-label={label}
        className="relative h-1.5 w-24 shrink-0 overflow-hidden rounded-full bg-zinc-800"
      >
        <span
          className={cn('absolute inset-y-0 left-0 rounded-full', barTone[state])}
          style={{ width: `${filledPct}%` }}
        />
        {/* 下限刻度：没有它，「离下限还有多远」只能靠心算两个数字。 */}
        {minPct > 0 && (
          <span
            aria-hidden
            className="absolute inset-y-0 w-px bg-zinc-400/70"
            style={{ left: `${minPct}%` }}
          />
        )}
      </span>
      <span className="shrink-0 tabular-nums text-[11px] text-zinc-300">
        {qty}
        <span className="text-zinc-600">/{maxQty > 0 ? maxQty : '—'}</span>
      </span>
    </span>
  );
}

export default StockLevelBar;
