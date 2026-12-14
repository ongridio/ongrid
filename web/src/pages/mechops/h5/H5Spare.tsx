// 现场端领件 —— T-39。
//
// 两条**互斥**的路径，本页的全部复杂度都在这儿：
//
//	库存不足（409 mechops.stock_shortage）→ 换个数量或换个件就能过去，给「减少数量重试」
//	盘点进行中（409 mechops.stocktake_in_progress）→ 谁都不能领，等库管提交完
//
// 所以两者的文案不同，而且后者**不给重试按钮**：它会把现场拖进"反复点提交"的循环，
// 而他能做的只有等。这条要整页阻塞，不能做成一次失败的提交提示。
//
// 三个硬约束，都是后端语义直接推出来的：
//
//  1. **领件不做离线**（设计 §16.3 的边界）：扣减是库存变动，离线扣 = 本地扣、
//     服务端不知道、别人还能把同一件领走；而 409 的短缺明细必须在现场看到才有
//     意义。所以断网时输入区与提交都禁用，并说明理由 —— 不做一个点了必然失败的
//     按钮。
//  2. **库存水位不缓存**（同一节的另一面）：余量随时在变，缓存会让现场白跑一趟。
//     工单列表可以缓 24h（"我有哪些单"变得慢），余量不行。
//  3. **领件页只从工单进入**：路由带 order_id，没有"自由领件"入口 —— 这是
//     「不存在无单领件」在界面上的表达。用 id 而不是 order_no 寻址，与 PC 端点
//     `/orders/{id}/part-issues` 同一个路径参数。

import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { AlertTriangle, ArrowLeft, ClipboardX, Minus, Plus, RefreshCw, ShoppingCart } from 'lucide-react';
import { EmptyStateCard } from '@/components/ui';
import {
  H5ApiError,
  fetchH5Orders,
  fetchH5StockLevels,
  h5ErrorDetails,
  h5ShortageLines,
  issueH5Parts,
  type H5OrderRow,
  type H5ShortageLine,
  type H5StockLevel,
} from '@/api/h5';
import { tr } from '@/i18n/locale';
import { InCardEmpty } from '../_shared';
import { describeAge } from './h5DeviceCache';

const STATUS_LABELS: Record<string, [string, string]> = {
  pending: ['待派', 'Pending'],
  assigned: ['已派', 'Assigned'],
  processing: ['处理中', 'Processing'],
  escalated: ['已升级', 'Escalated'],
  resolved: ['已修复', 'Resolved'],
  closed: ['已关闭', 'Closed'],
  cancelled: ['已取消', 'Cancelled'],
};

/** 领件只对这几类在途单开放（已关闭/已取消的单领件会挂到一张不结算的单上）。 */
const ISSUABLE: Record<string, true> = { pending: true, assigned: true, processing: true, escalated: true };

const ORDERS_KEY = 'ongrid.h5.orders';
const ORDERS_TTL_MS = 24 * 60 * 60 * 1000;

type CachedOrders = { savedAt: number; items: H5OrderRow[] };

function saveOrders(items: H5OrderRow[]): void {
  try {
    const env: CachedOrders = { savedAt: Date.now(), items };
    localStorage.setItem(ORDERS_KEY, JSON.stringify(env));
  } catch {
    // 配额满 / 隐私模式：缓存是优化。
  }
}

/** loadOrders 读 24h 内的工单快照（"我有哪些单"变得慢，可以缓存）。 */
function loadOrders(): { items: H5OrderRow[]; ageMs: number } | null {
  try {
    const raw = localStorage.getItem(ORDERS_KEY);
    if (!raw) return null;
    const env = JSON.parse(raw) as CachedOrders;
    if (!Array.isArray(env?.items) || typeof env.savedAt !== 'number') return null;
    const age = Date.now() - env.savedAt;
    if (age < 0 || age > ORDERS_TTL_MS) {
      localStorage.removeItem(ORDERS_KEY);
      return null;
    }
    return { items: env.items, ageMs: age };
  } catch {
    return null;
  }
}

// ---------------------------------------------------------------------------
// 工单列表
// ---------------------------------------------------------------------------

export function H5SpareOrderList() {
  const navigate = useNavigate();
  const [orders, setOrders] = useState<H5OrderRow[]>([]);
  const [offlineAge, setOfflineAge] = useState<number | null>(null);
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(true);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await fetchH5Orders({ page_size: 50 });
      setOrders(res.items ?? []);
      setOfflineAge(null);
      setError('');
      saveOrders(res.items ?? []);
    } catch (err) {
      if (err instanceof H5ApiError && err.status === 0) {
        const cached = loadOrders();
        if (cached) {
          setOrders(cached.items);
          setOfflineAge(cached.ageMs);
          setError('');
          return;
        }
        setError(tr('连不上服务器，本机也没有缓存的工单。', 'Cannot reach the server, and no order list is cached.'));
        return;
      }
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <div className="space-y-4">
      <div className="space-y-1">
        <h2 className="text-base font-medium">{tr('我的工单', 'My work orders')}</h2>
        <p className="text-xs text-zinc-400">
          {tr('从工单进入领件：领用的件会记到这张单的成本里。', 'Open an order to issue parts; issues are booked to that order.')}
        </p>
      </div>

      {offlineAge !== null ? (
        <p className="rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-200" role="status">
          {tr(`离线：显示 ${describeAge(offlineAge, tr)}缓存的工单；领件需要联网`,
            `Offline: showing orders cached ${describeAge(offlineAge, tr)}; issuing parts needs a connection`)}
        </p>
      ) : null}
      {error ? (
        <div role="alert" className="space-y-2 rounded border border-red-500/30 bg-red-500/10 p-3">
          <p className="text-xs text-red-200">{error}</p>
          {/* D4：列表页同样要有重试 —— 现场站在设备旁边，退出去重进一遍是三个动作。 */}
          <button
            type="button"
            className="inline-flex items-center gap-1 rounded border border-red-400/40 px-3 py-2 text-[11px] text-red-100"
            onClick={() => { setError(''); void load(); }}
          >
            <RefreshCw className="h-3.5 w-3.5" aria-hidden />
            {tr('重试', 'Retry')}
          </button>
        </div>
      ) : null}
      {loading && orders.length === 0 ? <p className="py-8 text-center text-xs text-zinc-500">{tr('加载中…', 'Loading…')}</p> : null}

      {!loading && orders.length === 0 && !error ? (
        // 独立列表的空态用 EmptyStateCard；工单由调度派，现场没有建单入口 ——
        // 这里只解释"为什么是空的"，不放按钮。
        <EmptyStateCard
          icon={ClipboardX}
          title={tr('没有派给你的在途工单', 'No open order is assigned to you')}
          hint={tr('领件只能从工单进入；需要领件请先让调度派单。', 'Parts can only be issued against an order — ask the dispatcher to assign one.')}
        />
      ) : null}

      <ul className="space-y-2">
        {orders.map((o) => {
          const st = STATUS_LABELS[o.status] ?? [o.status, o.status];
          const issuable = Boolean(ISSUABLE[o.status]);
          return (
            <li key={o.id}>
              {issuable ? (
                <button
                  type="button"
                  className="w-full rounded border border-zinc-700 bg-zinc-900/60 px-3 py-3 text-left"
                  onClick={() => navigate(`/mechops/h5/spare/${o.id}`)}
                >
                  <div className="flex items-baseline justify-between gap-2">
                    <span className="line-clamp-2 min-w-0 flex-1 text-sm text-zinc-100">{o.title}</span>
                    <span className="shrink-0 text-[11px] text-zinc-400">{tr(st[0], st[1])}</span>
                  </div>
                  <div className="mt-0.5 font-mono text-[11px] text-zinc-500">
                    {o.order_no} · {o.section_code || '—'}
                  </div>
                </button>
              ) : (
                <div className="rounded border border-zinc-800 bg-zinc-900/40 px-3 py-3">
                  <div className="flex items-baseline justify-between gap-2">
                    <span className="line-clamp-2 min-w-0 flex-1 text-sm text-zinc-400">{o.title}</span>
                    <span className="shrink-0 text-[11px] text-zinc-500">{tr(st[0], st[1])}</span>
                  </div>
                  {/* 已关闭/已取消的单不能领：领用会挂到一张永远不会被结算的单上。
                      做成不可点的卡片并说明理由，而不是让用户点进去再吃 409。 */}
                  <div className="mt-0.5 font-mono text-[11px] text-zinc-600">{o.order_no}</div>
                  <div className="mt-1 text-[11px] text-zinc-500">{tr('这张单已结束，不能再领件', 'This order is closed; parts cannot be issued')}</div>
                </div>
              )}
            </li>
          );
        })}
      </ul>

      <Link to="/mechops/h5" className="-my-3 block w-full py-3 text-center text-xs text-zinc-500">
        {tr('返回入口', 'Back')}
      </Link>
    </div>
  );
}

// ---------------------------------------------------------------------------
// 领件
// ---------------------------------------------------------------------------

type Line = { key: string; part_id: number; location_id: number; part_code: string; part_name: string; location_code: string; unit: string; qty: number; available: number };

export default function H5Spare() {
  const { orderId = '' } = useParams();
  const id = Number(orderId);
  const [order, setOrder] = useState<H5OrderRow | null>(null);
  const [levels, setLevels] = useState<H5StockLevel[]>([]);
  const [lines, setLines] = useState<Line[]>([]);
  const [filter, setFilter] = useState('');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [shortage, setShortage] = useState<H5ShortageLine[]>([]);
  const [blocked, setBlocked] = useState<{ takeCode: string; takeID: number } | null>(null);
  const [done, setDone] = useState(false);
  /** levelsStale = 领件成功后重拉水位失败，页面上的余量可能已经过期（R3）。 */
  const [levelsStale, setLevelsStale] = useState(false);
  // D9：online 必须是**状态**，不是渲染时的快照。取快照的话，页面打开后断网
  // 不会翻转 —— 提交按钮仍是可点的，点下去才失败，而现场会以为是件数填错了。
  const [online, setOnline] = useState(() => (typeof navigator === 'undefined' ? true : navigator.onLine !== false));
  useEffect(() => {
    const up = () => setOnline(true);
    const down = () => setOnline(false);
    window.addEventListener('online', up);
    window.addEventListener('offline', down);
    return () => {
      window.removeEventListener('online', up);
      window.removeEventListener('offline', down);
    };
  }, []);

  const load = useCallback(async () => {
    if (!Number.isFinite(id) || id <= 0) {
      setError(tr('工单号无效。', 'Invalid order id.'));
      setLoading(false);
      return;
    }
    setLoading(true);
    try {
      // 工单本身：从列表里找（列表是唯一来源；没有 GET /h5/orders/{id}）。
      const res = await fetchH5Orders({ page_size: 50 });
      saveOrders(res.items ?? []);
      const found = (res.items ?? []).find((o) => o.id === id) ?? null;
      setOrder(found);
      if (!found) {
        setError(tr('这张单不在你的工单列表里（可能已关闭或不属于你）。',
          'This order is not in your list (it may be closed, or not yours).'));
        return;
      }
      if (!ISSUABLE[found.status]) {
        setError(tr('这张单已结束，不能再领件。', 'This order is closed; parts cannot be issued.'));
        return;
      }
      // 水位按**工单所属中心**过滤：跨中心领用会被 409 stock_cross_section 拦住，
      // 与其让现场点进一个必然失败的流程，不如一开始就只给他本中心的柜子。
      const lv = await fetchH5StockLevels({ section_code: found.section_code || undefined });
      setLevels(lv.items ?? []);
      setError('');
    } catch (err) {
      if (err instanceof H5ApiError && err.status === 0) {
        setError(tr('领件需要联网：请到有信号的地方再试。', 'Issuing parts needs a connection. Retry where you have signal.'));
        return;
      }
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }, [id]);

  useEffect(() => {
    void load();
  }, [load]);

  const shown = useMemo(() => {
    const q = filter.trim().toLowerCase();
    if (!q) return levels;
    return levels.filter((l) => `${l.part_code} ${l.part_name} ${l.location_code}`.toLowerCase().includes(q));
  }, [levels, filter]);

  function addLine(lv: H5StockLevel) {
    setDone(false);
    setLines((prev) => {
      const key = `${lv.part_id}:${lv.location_id}`;
      const hit = prev.find((x) => x.key === key);
      if (hit) {
        return prev.map((x) => (x.key === key ? { ...x, qty: x.qty + 1 } : x));
      }
      return [...prev, {
        key,
        part_id: lv.part_id,
        location_id: lv.location_id,
        part_code: lv.part_code,
        part_name: lv.part_name,
        location_code: lv.location_code,
        unit: lv.unit,
        qty: 1,
        available: lv.qty,
      }];
    });
  }

  function bump(key: string, delta: number) {
    setDone(false);
    setLines((prev) => prev
      .map((x) => (x.key === key ? { ...x, qty: Math.max(0, x.qty + delta) } : x))
      .filter((x) => x.qty > 0));
  }

  async function submit() {
    if (lines.length === 0) return;
    setBusy(true);
    setError('');
    setShortage([]);
    setBlocked(null);
    try {
      await issueH5Parts(id, {
        items: lines.map((l) => ({ part_id: l.part_id, location_id: l.location_id, qty: l.qty })),
      });
      setDone(true);
      setLines([]);
      // D6：**重拉水位**而不是本地扣减。本地扣减要自己算"扣完剩几个"，而同一时刻
      // 别人可能也在领 —— 那会把"剩 N"变成一个新的谎。多一次请求换一个不会骗人的数字。
      if (order) {
        try {
          const lv = await fetchH5StockLevels({ section_code: order.section_code || undefined });
          setLevels(lv.items ?? []);
          setLevelsStale(false);
        } catch {
          // R3：重拉失败不影响"已经领成功"这个事实，但**页面上的余量从此是旧的** ——
          // 安静地留着它，下一次点提交就会拿旧数字去撞 409。所以要留一句提示。
          setLevelsStale(true);
        }
      }
    } catch (err) {
      const code = err instanceof H5ApiError ? err.code ?? '' : '';
      const details = h5ErrorDetails(err);
      if (code === 'mechops.stocktake_in_progress') {
        // 盘点封路：**整页阻塞**，不给重试按钮。反复点提交只会让现场以为是自己填错了。
        setBlocked({
          takeCode: String(details?.take_code ?? ''),
          takeID: Number(details?.stocktake_id ?? 0),
        });
        return;
      }
      const bad = h5ShortageLines(err);
      if (bad.length > 0) {
        setShortage(bad);
        // 顺手把"剩几个"更新到本地行上：下一次点提交前用户就能看到自己超了多少。
        setLines((prev) => prev.map((l) => {
          const hit = bad.find((b) => b.spare_part_id === l.part_id && b.location_id === l.location_id);
          return hit ? { ...l, available: hit.available } : l;
        }));
        return;
      }
      if (err instanceof H5ApiError && err.status === 0) {
        // **不入离线队列**：扣减必须在线完成（见文件头第 1 条）。
        setError(tr('网络中断，领件未提交（领件不能离线保存）。请到有信号的地方重试。',
          'Network lost; the issue was NOT submitted (issuing cannot be queued offline). Retry where you have signal.'));
        return;
      }
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  if (loading) {
    return <p className="py-10 text-center text-sm text-zinc-400">{tr('加载中…', 'Loading…')}</p>;
  }

  if (blocked) {
    return (
      <div className="space-y-4">
        <div className="space-y-2 rounded border border-amber-500/40 bg-amber-500/10 p-4" role="alert">
          <div className="flex items-center gap-1.5 text-sm font-medium text-amber-100">
            <AlertTriangle className="h-4 w-4" aria-hidden />
            {tr('本路段正在盘点，暂时不能领件', 'A stocktake is running in this section — issuing is blocked')}
          </div>
          <p className="text-xs leading-relaxed text-amber-200/80">
            {tr(`盘点单 ${blocked.takeCode || `#${blocked.takeID}`} 录入期间，同中心的领件会被拒绝。盘点提交后才能领件。`,
              `While stocktake ${blocked.takeCode || `#${blocked.takeID}`} is being counted, issuing in the same section is rejected. You can issue again after it is submitted.`)}
          </p>
          <p className="text-[11px] text-amber-200/60">
            {tr('这不是你填错了 —— 等库管提交完再回来，不需要重试。',
              'Nothing you filled in is wrong — wait for the storekeeper to submit, then come back.')}
          </p>
        </div>
        <Link to="/mechops/h5/spare" className="block w-full rounded border border-zinc-700 px-4 py-3 text-center text-sm text-zinc-200">
          {tr('返回工单列表', 'Back to orders')}
        </Link>
      </div>
    );
  }

  return (
    <div className="space-y-4">
      <Link to="/mechops/h5/spare" className="-my-3 inline-flex items-center gap-1 py-3 text-xs text-zinc-400">
        <ArrowLeft className="h-3.5 w-3.5" aria-hidden />
        {tr('返回工单列表', 'Back to orders')}
      </Link>

      <div className="space-y-0.5">
        <h2 className="text-base font-medium">{order?.title ?? tr('领件', 'Issue parts')}</h2>
        <p className="font-mono text-[11px] text-zinc-500">
          {order?.order_no} · {order?.section_code || '—'}
        </p>
      </div>

      {!online ? (
        <p className="rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-200" role="status">
          {tr('当前没有网络：领件扣减库存，不能离线提交。', 'No connection: issuing deducts stock and cannot be queued offline.')}
        </p>
      ) : null}
      {error ? (
        <div role="alert" className="space-y-2 rounded border border-red-500/30 bg-red-500/10 p-3">
          <p className="text-xs text-red-200">{error}</p>
          {/* D4：失败后只给"返回"等于让人重走一遍。巡检页有刷新，这里也要有。 */}
          <button
            type="button"
            className="inline-flex items-center gap-1 rounded border border-red-400/40 px-3 py-2 text-[11px] text-red-100"
            onClick={() => { setError(''); setDone(false); void load(); }}
          >
            <RefreshCw className="h-3.5 w-3.5" aria-hidden />
            {tr('重试', 'Retry')}
          </button>
        </div>
      ) : null}

      {done ? (
        <div className="space-y-1 rounded border border-emerald-500/30 bg-emerald-500/10 p-3" role="status">
          <p className="text-xs text-emerald-200">{tr('领件已提交，库存已扣减。', 'Issued — stock has been deducted.')}</p>
          {levelsStale ? (
            // R3：余量没刷新成功就得说出来 —— 否则下一件会照着旧数字提交，白吃一次 409。
            <p className="text-[11px] text-amber-200" data-testid="h5-levels-stale">
              {tr('余量未能刷新，提交前请刷新页面。', 'Stock levels could not be refreshed — reload before issuing again.')}
            </p>
          ) : null}
        </div>
      ) : null}

      {/* 短缺：逐行卡片，不做 toast（toast 会被划掉，而这几行数字是现场要照着改的）。 */}
      {shortage.length > 0 ? (
        <div className="space-y-2 rounded border border-red-500/40 bg-red-500/10 p-3" role="alert" data-testid="h5-shortage">
          <p className="text-xs font-medium text-red-100">
            {tr('库存不足，整单未生效（一件都没扣）', 'Not enough stock — nothing was deducted')}
          </p>
          <ul className="space-y-1.5">
            {shortage.map((s) => {
              const local = lines.find((l) => l.part_id === s.spare_part_id && l.location_id === s.location_id);
              return (
                <li key={`${s.line_no}-${s.spare_part_id}-${s.location_id}`} className="rounded bg-red-500/10 px-2 py-1.5 text-[11px] text-red-100">
                  <div className="font-medium">{local?.part_name || s.part_code}</div>
                  <div className="text-red-200/80">
                    {tr(`要 ${s.requested} ${local?.unit ?? ''}，${s.location_code} 只剩 ${s.available} ${local?.unit ?? ''}，差 ${s.shortage}`,
                      `Need ${s.requested}, ${s.location_code} has ${s.available}, short by ${s.shortage}`)}
                  </div>
                </li>
              );
            })}
          </ul>
          <p className="text-[11px] text-red-200/60">
            {tr('下一步：减少数量后重试，或换一个库位/替代件。', 'Next: reduce the quantity, or use another cabinet or a substitute part.')}
          </p>
        </div>
      ) : null}

      {/* 已加的行 */}
      {lines.length > 0 ? (
        <section className="space-y-2">
          <h3 className="flex items-center gap-1 text-xs text-zinc-400">
            <ShoppingCart className="h-3.5 w-3.5" aria-hidden />
            {tr(`待领 ${lines.length} 行`, `${lines.length} line(s)`)}
          </h3>
          <ul className="space-y-2">
            {lines.map((l) => (
              <li key={l.key} className="flex items-center gap-2 rounded border border-zinc-700 bg-zinc-900/60 px-3 py-2">
                <div className="min-w-0 flex-1">
                  <div className="line-clamp-2 text-sm text-zinc-100">{l.part_name}</div>
                  <div className="font-mono text-[11px] text-zinc-500">{l.part_code} @ {l.location_code}</div>
                </div>
                <div className="flex shrink-0 items-center gap-1">
                  <button
                    type="button"
                    aria-label={tr(`减少 ${l.part_name}`, `Decrease ${l.part_name}`)}
                    className="inline-flex min-h-11 min-w-11 items-center justify-center rounded border border-zinc-700 text-zinc-300"
                    onClick={() => bump(l.key, -1)}
                  >
                    <Minus className="h-3.5 w-3.5" aria-hidden />
                  </button>
                  <span className="w-8 text-center text-sm tabular-nums text-zinc-100">{l.qty}</span>
                  <button
                    type="button"
                    aria-label={tr(`增加 ${l.part_name}`, `Increase ${l.part_name}`)}
                    className="inline-flex min-h-11 min-w-11 items-center justify-center rounded border border-zinc-700 text-zinc-300"
                    onClick={() => bump(l.key, 1)}
                  >
                    <Plus className="h-3.5 w-3.5" aria-hidden />
                  </button>
                </div>
              </li>
            ))}
          </ul>
        </section>
      ) : null}

      <section className="space-y-2">
        <h3 className="text-xs text-zinc-400">{tr('选件（本中心库位）', 'Pick a part (this section)')}</h3>
        <input
          aria-label={tr('搜索备件或库位', 'Search parts or cabinets')}
          className="w-full rounded border border-zinc-700 bg-zinc-900 px-3 py-2.5 text-sm text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500 focus:outline-none"
          placeholder={tr('搜索编码 / 名称 / 库位', 'Search code / name / cabinet')}
          inputMode="search"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
        {shown.length === 0 ? (
          // 用公共空态组件而不是手写虚线框（决策表：不各页手写占位）。
          // 筛选无结果给出口；「这个中心没配水位」是系统数据，不放按钮。
          <InCardEmpty
            reason={filter ? 'no-result' : 'empty'}
            title={filter
              ? tr('没有匹配的备件，换个关键词试试。', 'No match — try another keyword.')
              : tr('这个中心还没有配水位。', 'No stock level is configured in this section.')}
            hint={filter
              ? tr('清除筛选后可以看到本中心的全部备件。', 'Clear the filter to see every part in this section.')
              : tr('请库管在这个中心的柜子上配好水位。', 'Ask the storekeeper to configure levels in this section.')}
            action={filter
              ? (
                <button
                  type="button"
                  className="-my-3 py-3 text-xs text-emerald-300 underline-offset-2 hover:underline"
                  onClick={() => setFilter('')}
                >
                  {tr('清除筛选', 'Clear filter')}
                </button>
              )
              : undefined}
          />
        ) : (
          <ul className="space-y-2">
            {shown.map((lv) => {
              const empty = lv.qty <= 0;
              return (
                <li key={lv.id}>
                  <button
                    type="button"
                    className="w-full rounded border border-zinc-700 bg-zinc-900/60 px-3 py-2.5 text-left disabled:opacity-40"
                    disabled={empty || !online}
                    onClick={() => addLine(lv)}
                  >
                    <div className="flex items-baseline justify-between gap-2">
                      <span className="line-clamp-2 min-w-0 flex-1 text-sm text-zinc-100">{lv.part_name}</span>
                      <span className={`shrink-0 text-[11px] tabular-nums ${empty ? 'text-red-300' : 'text-zinc-400'}`}>
                        {tr(`剩 ${lv.qty}`, `${lv.qty} left`)}
                      </span>
                    </div>
                    <div className="mt-0.5 font-mono text-[11px] text-zinc-500">
                      {lv.part_code} @ {lv.location_code}
                    </div>
                  </button>
                </li>
              );
            })}
          </ul>
        )}
      </section>

      <button
        type="button"
        className="w-full rounded bg-emerald-600 px-4 py-3 text-sm font-medium text-white disabled:opacity-40"
        disabled={busy || lines.length === 0 || !online}
        onClick={() => void submit()}
      >
        {busy ? tr('提交中…', 'Submitting…') : tr('提交领件', 'Issue parts')}
      </button>
      <p className="text-center text-[11px] leading-relaxed text-zinc-500">
        {tr('领件是原子操作：任一行不足，整单都不生效。', 'Issuing is atomic: if any line is short, nothing is booked.')}
      </p>
    </div>
  );
}
