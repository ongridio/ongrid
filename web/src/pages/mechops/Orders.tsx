import { useCallback, useEffect, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { Button, Card, PageHeader, PaginationFooter, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  createOrder, getOrder, listOrders, reviewOrder, transitionOrder,
  type WorkOrder, type WorkOrderEvent,
} from '@/api/mechops';
import { LevelChip, MeTable, OrderStatusChip, PageEmpty, StaleBanner, blockState, formatTime } from './_shared';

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

// Orders — 处置工单闭环。工单一律人工创建且必须关联告警（S-13）。
export default function MeChOpsOrders() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<WorkOrder[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [status, setStatus] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [selected, setSelected] = useState<WorkOrder | null>(null);
  const [events, setEvents] = useState<WorkOrderEvent[]>([]);
  const [creating, setCreating] = useState(false);
  const [draft, setDraft] = useState<Partial<WorkOrder>>({ level_code: 'P3', title: '' });

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listOrders({ page: page + 1, page_size: 20, status: status || undefined });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [page, status]);

  useEffect(() => { void load(); }, [load]);

  async function open(o: WorkOrder) {
    setSelected(o);
    try {
      const detail = await getOrder(o.id);
      setEvents(detail.events ?? []);
      setSelected(detail.order);
    } catch (err) {
      setError(err);
    }
  }

  async function move(o: WorkOrder, to: string) {
    try {
      const detail = await transitionOrder(o.id, to, '');
      setSelected(detail.order);
      setEvents(detail.events ?? []);
      await load();
    } catch (err) {
      setError(err);
    }
  }

  async function submitReview() {
    if (!selected) return;
    try {
      await reviewOrder(selected.id, {
        root_cause_class: window.prompt(tr('根因分类', 'Root cause class')) ?? 'unknown',
        timeline: [],
        improvements: [],
        sla_met: window.confirm(tr('是否达成 SLA？', 'Was the SLA met?')),
      });
      await open(selected);
    } catch (err) {
      setError(err);
    }
  }

  const listState = blockState({ error, rowCount: rows.length, loading, hasFilters: status !== '' });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('处置工单', 'Work orders')}
        subtitle={tr('一张工单可承载多资源；P1/P2 未复盘不得关闭', 'One order may cover many resources; P1/P2 cannot close without a review')}
        actions={
          <>
            <Button variant="ghost" onClick={() => void load()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>
            <Button onClick={() => setCreating(true)}>{tr('建单', 'New order')}</Button>
          </>
        }
        extra={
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
        }
      />

      <div className="grid gap-4 px-6 py-4 lg:grid-cols-[minmax(0,1fr)_400px]">
        <div className="min-w-0 space-y-3">
          {listState === 'ready' && error ? <StaleBanner error={error} /> : null}
          {creating && (
            <Card className="space-y-2 p-4">
              <div className="text-xs text-zinc-400">{tr('建单必须关联告警 ID，主责资源由告警推导', 'An order must reference an incident id; the resource is derived from it')}</div>
              <input type="number" placeholder={tr('告警 ID', 'incident_id')} className="w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                value={draft.incident_id ?? ''} onChange={(e) => setDraft({ ...draft, incident_id: Number(e.target.value) })} />
              <input placeholder={tr('标题', 'title')} className="w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                value={draft.title ?? ''} onChange={(e) => setDraft({ ...draft, title: e.target.value })} />
              <div className="flex gap-2">
                <Button onClick={async () => {
                  try { await createOrder(draft); setCreating(false); setDraft({ level_code: 'P3', title: '' }); await load(); }
                  catch (err) { setError(err); }
                }}>{tr('创建', 'Create')}</Button>
                <Button variant="ghost" onClick={() => setCreating(false)}>{tr('取消', 'Cancel')}</Button>
              </div>
            </Card>
          )}
          {listState === 'ready' ? (
            <MeTable head={[tr('工单号', 'Order'), tr('标题', 'Title'), tr('级别', 'Level'), tr('状态', 'Status'), tr('创建时间', 'Created')]}>
              {rows.map((o) => (
                <tr key={o.id} onClick={() => void open(o)}
                  className={`cursor-pointer border-b border-zinc-800/40 last:border-0 hover:bg-zinc-800/30 ${selected?.id === o.id ? 'bg-zinc-800/40' : ''}`}>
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
              action={listState === 'error' || listState === 'forbidden'
                ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
                : undefined}
            />
          )}
          <PaginationFooter page={page} pageSize={20} shown={rows.length} total={total} loading={loading} onPageChange={setPage} />
        </div>

        <div className="min-w-0">
          {!selected ? (
            <Card className="p-4 text-xs text-zinc-500">{tr('选择工单查看事件流与流转操作', 'Select an order to see its event stream')}</Card>
          ) : (
            <Card className="space-y-3 p-4">
              <div>
                <div className="flex items-center gap-2">
                  <OrderStatusChip status={selected.status} />
                  <span className="text-sm text-zinc-200">{selected.title}</span>
                </div>
                <div className="mt-1 font-mono text-[11px] text-zinc-500">{selected.order_no} · {selected.section_code} · {selected.level_code}</div>
              </div>
              <div className="flex flex-wrap gap-2">
                {(nextStates[selected.status] ?? []).map((n) => (
                  <Button key={n.value} size="sm" onClick={() => void move(selected, n.value)}>{tr(n.label[0], n.label[1])}</Button>
                ))}
                <Button size="sm" variant="ghost" onClick={() => void submitReview()}>{tr('提交复盘', 'Submit review')}</Button>
              </div>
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
              {selected.review_json && selected.review_json !== '{}' && (
                <pre className="max-h-40 overflow-auto rounded bg-zinc-950/60 p-2 text-[11px] text-zinc-400">{selected.review_json}</pre>
              )}
            </Card>
          )}
        </div>
      </div>
    </div>
  );
}
