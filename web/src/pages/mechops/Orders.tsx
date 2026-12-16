import { useCallback, useEffect, useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { RefreshCw } from 'lucide-react';
import { Button, Card, PageHeader, PaginationFooter, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  createOrder, getOrder, listOrders, orderCostSummary, reviewOrder, transitionOrder,
  type CostSummary, type OrderDetail, type WorkOrder, type WorkOrderEvent,
} from '@/api/mechops';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import { CostPanel, CostSummaryStrip } from './CostPanel';
import {
  InCardEmpty, LevelChip, MeTable, OrderStatusChip, PageEmpty, StaleBanner, blockState, formatTime,
  orderDuplicateDetail, type OrderDuplicateDetail,
} from './_shared';

// 工单状态机的可选后继边（与 HLD 7.4 一致；reopened 是事件不是状态）。
const nextStates: Record<string, { value: string; label: [string, string] }[]> = {
  pending: [
    { value: 'assigned', label: ['指派', 'Assign'] },
    { value: 'cancelled', label: ['取消', 'Cancel'] },
  ],
  assigned: [
    { value: 'processing', label: ['接单', 'Accept'] },
    { value: 'cancelled', label: ['取消', 'Cancel'] },
  ],
  processing: [
    { value: 'resolved', label: ['处置完成', 'Resolve'] },
    { value: 'escalated', label: ['升级', 'Escalate'] },
  ],
  escalated: [
    { value: 'processing', label: ['继续处置', 'Back to work'] },
    { value: 'resolved', label: ['处置完成', 'Resolve'] },
  ],
  resolved: [
    { value: 'closed', label: ['复核通过', 'Close'] },
    { value: 'processing', label: ['复核驳回', 'Reopen'] },
  ],
};

// Orders — 工单闭环。工单一律人工创建且必须关联告警（S-13）。
export default function MeChOpsOrders() {
  const { tr } = useI18n();
  const perm = useMechopsPermissions();
  const canWrite = hasObjAct(perm.view, 'mechops:orders:write');
  const [rows, setRows] = useState<WorkOrder[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [status, setStatus] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [selected, setSelected] = useState<OrderDetail | null>(null);
  const [events, setEvents] = useState<WorkOrderEvent[]>([]);
  const [summary, setSummary] = useState<CostSummary | null>(null);
  const [summaryError, setSummaryError] = useState<unknown>(null);
  const [creating, setCreating] = useState(false);
  // r44 / P2-11：建单 409 `mechops.order_duplicate` 的在途单清单 + 「仍然建单」。
  //
  // 之前这个 409 只会走到 `setError(err)` —— 用户看到一行 `mechops.order_duplicate`
  // 的红字，既看不到是哪张单在途，也没有出口（只能去列表里翻、或放弃建单）。
  // 服务端早就把单号清单放在 `details.existing_orders` 里了。
  const [duplicate, setDuplicate] = useState<OrderDuplicateDetail | null>(null);
  const [draft, setDraft] = useState<Partial<WorkOrder>>({ level_code: 'P3', title: '' });
  // R-03/R-07: /mechops/orders?resource_id=N deep link from the ledger drawer.
  const [searchParams, setSearchParams] = useSearchParams();
  const resourceFilter = searchParams.get('resource_id') || '';

  function clearResourceFilter() {
    const next = new URLSearchParams(searchParams);
    next.delete('resource_id');
    setSearchParams(next, { replace: true });
    setPage(0);
  }

  /**
   * submitCreate 建单（r44 / P2-11）。
   *
   * `force=true` 只在"用户看过在途单清单并点了仍然建单"时才走 —— 理由固定成
   * 一句可读的话（服务端要求 ≥4 字，且它要进 created 事件 payload：半年后
   * 有人问"为什么同故障有两张单"，答案就在那一条）。
   */
  async function submitCreate(force: boolean) {
    try {
      await createOrder(force
        ? { ...draft, force: true, dedupe_bypass_reason: 'PC 端已核实在途单，确认为新故障' }
        : draft);
      setCreating(false);
      setDuplicate(null);
      setError(null);
      setDraft({ level_code: 'P3', title: '' });
      await load();
    } catch (err) {
      const detail = orderDuplicateDetail(err);
      if (detail) {
        // 判重 409：把在途单摆出来，并把"出口"给出来（不是一行红字）。
        setDuplicate(detail);
        setError(null);
        return;
      }
      // 别的 409 / 4xx 保持原样（后端文案照抄）。
      setDuplicate(null);
      setError(err);
    }
  }

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listOrders({ page: page + 1, page_size: 20, status: status || undefined, resource_id: resourceFilter || undefined });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [page, status, resourceFilter]);

  // 单均成本与列表分开取：它失败不该把工单列表变成错误态（反过来也一样）。
  const loadSummary = useCallback(async () => {
    try {
      setSummary(await orderCostSummary());
      setSummaryError(null);
    } catch (err) {
      setSummaryError(err);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);
  useEffect(() => { void loadSummary(); }, [loadSummary]);

  async function open(o: WorkOrder) {
    try {
      const detail = await getOrder(o.id);
      setEvents(detail.events ?? []);
      setSelected(detail);
    } catch (err) {
      setError(err);
    }
  }

  async function reloadSelected() {
    if (!selected) return;
    const detail = await getOrder(selected.order.id);
    setEvents(detail.events ?? []);
    setSelected(detail);
    await loadSummary();
  }

  async function move(o: WorkOrder, to: string) {
    try {
      const detail = await transitionOrder(o.id, to, '');
      setEvents(detail.events ?? []);
      setSelected(detail.order ? { ...detail, cost: selected?.cost, sla: selected?.sla } : null);
      await load();
    } catch (err) {
      setError(err);
    }
  }

  async function submitReview() {
    if (!selected) return;
    const rootCause = window.prompt(tr('根因分类（必填）', 'Root cause class (required)'));
    if (rootCause === null || rootCause.trim() === '') {
      setError(new Error(tr('复盘必须填写根因分类', 'Root cause class is required')));
      return;
    }
    const rework = window.confirm(tr('是否需要返修？', 'Does this need rework?')) ? 'yes' : 'no';
    const usedParts = window.confirm(tr('本次是否使用了备件？', 'Were spare parts used?'));
    let partsUsed: { status: string; items?: Array<{ name: string; qty: number }> } = { status: 'none' };
    if (usedParts) {
      const name = (window.prompt(tr('备件名称', 'Spare part name')) ?? '').trim();
      const qtyRaw = window.prompt(tr('数量', 'Quantity')) ?? '1';
      const qty = Math.max(1, Number.parseInt(qtyRaw, 10) || 1);
      if (name === '') {
        setError(new Error(tr('选择了使用备件时必须填写备件名称', 'Spare part name is required when parts were used')));
        return;
      }
      partsUsed = { status: 'used', items: [{ name, qty }] };
    }
    try {
      await reviewOrder(selected.order.id, {
        root_cause_class: rootCause.trim(),
        rework,
        parts_used: partsUsed,
        timeline: [],
        improvements: [],
        sla_met: window.confirm(tr('是否达成 SLA？', 'Was the SLA met?')),
      });
      await reloadSelected();
    } catch (err) {
      setError(err);
    }
  }

  const listState = blockState({ error, rowCount: rows.length, loading, hasFilters: status !== '' || resourceFilter !== '' });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('工单', 'Work orders')}
        subtitle={tr('一张工单可承载多资源；关闭后 24 小时内完成复盘', 'One order may cover many resources; review within 24h of closing')}
        actions={
          <>
            <Button variant="ghost" onClick={() => void load()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>
            <Button onClick={() => setCreating(true)}>{tr('建单', 'New order')}</Button>
          </>
        }
        extra={
          <>
          <Select value={status} onValueChange={(v) => { setStatus(v); setPage(0); }}
            options={[
              { value: '', label: tr('全部状态', 'All states') },
              { value: 'pending', label: tr('待派单', 'Pending') },
              { value: 'assigned', label: tr('已指派', 'Assigned') },
              { value: 'processing', label: tr('处置中', 'Processing') },
              { value: 'resolved', label: tr('已解决', 'Resolved') },
              { value: 'closed', label: tr('已关闭', 'Closed') },
            ]}
            className="w-36" aria-label={tr('状态', 'Status')} />
          {resourceFilter ? (
            <span className="inline-flex items-center gap-1 rounded-full border border-sky-500/50 bg-sky-500/15 px-2 py-1 text-[11px] text-sky-200">
              {tr(`仅看设备 #${resourceFilter}`, `Asset #${resourceFilter} only`)}
              <button type="button" aria-label={tr('清除设备筛选', 'Clear asset filter')} onClick={clearResourceFilter} className="hover:text-white">×</button>
            </span>
          ) : null}
          </>
        }
      />

      <div className="grid gap-4 px-6 py-4 lg:grid-cols-[minmax(0,1fr)_400px]">
        <div className="min-w-0 space-y-3">
          {listState === 'ready' && error ? <StaleBanner error={error} /> : null}
          <CostSummaryStrip summary={summary} error={summaryError} />
          {creating && (
            <Card className="space-y-2 p-4">
              <div className="text-xs text-zinc-400">{tr('建单必须关联告警 ID，主责资源由告警推导', 'An order must reference an incident id; the resource is derived from it')}</div>
              <input type="number" placeholder={tr('告警 ID', 'incident_id')} className="w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                value={draft.incident_id ?? ''} onChange={(e) => setDraft({ ...draft, incident_id: Number(e.target.value) })} />
              <input placeholder={tr('标题', 'title')} className="w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                value={draft.title ?? ''} onChange={(e) => setDraft({ ...draft, title: e.target.value })} />
              {duplicate ? (
                <div
                  data-testid="order-duplicate-panel"
                  className="space-y-1.5 rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-100"
                >
                  <p>
                    {tr(
                      `同一故障已有 ${duplicate.related_count ?? 0} 张在途单，请先确认不是同一件事：`,
                      `${duplicate.related_count ?? 0} order(s) are already in flight for this fault — confirm before creating another:`,
                    )}
                  </p>
                  <ul className="space-y-0.5">
                    {(duplicate.existing_orders ?? []).map((o) => (
                      <li key={o.id} className="flex items-center gap-2">
                        <span className="font-mono">{o.order_no}</span>
                        <span className="text-amber-200/80">{o.title}</span>
                        <span className="text-amber-200/60">{o.status}</span>
                      </li>
                    ))}
                  </ul>
                  <Button size="sm" onClick={() => void submitCreate(true)}>
                    {tr('仍然建单', 'Create anyway')}
                  </Button>
                </div>
              ) : null}
              <div className="flex gap-2">
                <Button onClick={() => void submitCreate(false)}>{tr('创建', 'Create')}</Button>
                <Button variant="ghost" onClick={() => { setCreating(false); setDuplicate(null); }}>{tr('取消', 'Cancel')}</Button>
              </div>
            </Card>
          )}
          {listState === 'ready' ? (
            <MeTable head={[tr('工单号', 'Order'), tr('标题', 'Title'), tr('级别', 'Level'), tr('状态', 'Status'), tr('创建时间', 'Created')]}>
              {rows.map((o) => (
                <tr key={o.id} onClick={() => void open(o)}
                  className={`cursor-pointer border-b border-zinc-800/40 last:border-0 hover:bg-zinc-800/30 ${selected?.order.id === o.id ? 'bg-zinc-800/40' : ''}`}>
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{o.order_no}</td>
                  <td className="max-w-[260px] truncate px-3 py-2 text-zinc-200">{o.title}</td>
                  <td className="px-3 py-2"><LevelChip level={o.level_code} /></td>
                  <td className="px-3 py-2"><OrderStatusChip status={o.status} /></td>
                  <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(o.created_at)}</td>
                </tr>
              ))}
            </MeTable>
          ) : listState === 'loading' ? null : (
            <PageEmpty
              reason={listState}
              error={error}
              title={listState === 'no-result'
                ? tr('筛选无结果', 'No matches')
                : listState === 'empty' ? tr('暂无工单', 'No work orders') : undefined}
              hint={listState === 'no-result'
                ? tr('清除筛选条件后重试', 'Clear the filters and retry')
                : listState === 'empty' ? tr('从告警详情人工建单', 'Create one from an alert detail') : undefined}
              action={listState === 'no-result'
                // 筛选无结果必须给出口：`status` 是用户自己选的，能清。
                ? <Button onClick={() => { setStatus(''); setPage(0); clearResourceFilter(); }}>{tr('清除筛选', 'Clear filters')}</Button>
                // 首次无数据 + 有权限 → 卡片里给一个明确主按钮（决策表）。
                // 页头已有「建单」不代表卡片内可以省 —— 空列表正是最需要它的时刻。
                : listState === 'empty' && canWrite
                  ? <Button onClick={() => setCreating(true)}>{tr('建单', 'New order')}</Button>
                : listState === 'error' || listState === 'forbidden'
                  ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
                  : undefined}
            />
          )}
          <PaginationFooter page={page} pageSize={20} shown={rows.length} total={total} loading={loading} onPageChange={setPage} />
        </div>

        <div className="min-w-0">
          {!selected ? (
            <Card>
              {/* 决策表里的「等待选择资源」：说明前置条件、不放假按钮 —— 入口就是左边
                  那一行，配一个按钮反而会出现「点了也没反应」的控件。 */}
              <InCardEmpty
                reason="empty"
                title={tr('还没有选择工单', 'No order selected')}
                hint={tr('点左边任意一行查看事件流与流转操作', 'Pick a row on the left to see its event stream and transitions')}
              />
            </Card>
          ) : (
            <Card className="space-y-3 p-4">
              <div>
                <div className="flex items-center gap-2">
                  <OrderStatusChip status={selected.order.status} />
                  <span className="text-sm text-zinc-200">{selected.order.title}</span>
                </div>
                <div className="mt-1 font-mono text-[11px] text-zinc-500">
                  {selected.order.order_no} · {selected.order.section_code} · {selected.order.level_code}
                  {selected.order.primary_resource_id ? (
                    <>
                      {' · '}
                      <Link
                        to={`/mechops/resources?resource=${selected.order.primary_resource_id}`}
                        className="font-sans text-zinc-400 hover:text-sky-300 hover:underline"
                      >
                        {tr(`设备 #${selected.order.primary_resource_id}`, `asset #${selected.order.primary_resource_id}`)}
                      </Link>
                    </>
                  ) : null}
                  {/* 巡检来源单独标出来：这张单是"被谁发现的"，与告警单/现场报修
                      是同一层级的信息，藏在 props 里就没人会去查。 */}
                  {selected.order.inspection_run_id != null && (
                    <> · {tr(`巡检 #${selected.order.inspection_run_id}`, `inspection #${selected.order.inspection_run_id}`)}</>
                  )}
                </div>
              </div>
              <div className="flex flex-wrap gap-2">
                {(nextStates[selected.order.status] ?? []).map((n) => (
                  <Button key={n.value} size="sm" onClick={() => void move(selected.order, n.value)}>{tr(n.label[0], n.label[1])}</Button>
                ))}
                <Button size="sm" variant="ghost" onClick={() => void submitReview()}>{tr('提交复盘', 'Submit review')}</Button>
              </div>
              <CostPanel
                detail={selected}
                events={events}
                canWrite={canWrite}
                onSaved={reloadSelected}
              />
              <div>
                <div className="mb-1 text-xs text-zinc-500">{tr('事件流', 'Event stream')}</div>
                <ul className="max-h-64 space-y-1 overflow-auto text-[11px] text-zinc-400">
                  {events.length === 0 && <li className="text-zinc-600">{tr('暂无事件', 'No events')}</li>}
                  {events.map((e) => (
                    <li key={e.id} className="flex gap-2">
                      <span className="w-28 shrink-0 text-zinc-500">{formatTime(e.created_at)}</span>
                      <span className="w-24 shrink-0 text-zinc-300">{e.event_type}</span>
                      <span>{e.from_status ? `${e.from_status}→${e.to_status}` : e.note}</span>
                    </li>
                  ))}
                </ul>
              </div>
              {selected.review && selected.review.state !== 'not_closed' && (
                <div className="text-[11px] text-zinc-400">
                  {tr('复盘', 'Review')}：{selected.review.state}
                  {selected.review.due_at ? ` · ${tr('截止', 'due')} ${formatTime(selected.review.due_at)}` : ''}
                  {selected.review.late_minutes > 0 ? ` · ${tr(`逾期 ${selected.review.late_minutes} 分钟`, `${selected.review.late_minutes} min late`)}` : ''}
                  {selected.review.incomplete ? ` · ${tr('信息不全', 'incomplete')}` : ''}
                </div>
              )}
              {selected.order.review_json && selected.order.review_json !== '{}' && (
                <pre className="max-h-40 overflow-auto rounded bg-zinc-950/60 p-2 text-[11px] text-zinc-400">{selected.order.review_json}</pre>
              )}
            </Card>
          )}
        </div>
      </div>
    </div>
  );
}
