import { useState } from 'react';
import { AlertTriangle, Clock } from 'lucide-react';
import { Button, Chip, Input, Label } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  updateOrderCost,
  type CostSummary,
  type OrderDetail,
  type SLAView,
  type WorkOrder,
  type WorkOrderEvent,
} from '@/api/mechops';
import { errorText, formatTime, isConflict, isInvalidArgument } from './_shared';

// ---------------------------------------------------------------------------
// T-40：工单详情的成本与 SLA 面板
//
// 面板只做三件事，其余都交给后端：
//   1. 把四列成本**分开**显示（人工 / 备件 / 外委 / 停机损失）—— 合成一个数就
//      回答不了"钱花在哪"；
//   2. 把"不知道"显式说出来。`cost_known_cent` 与 `cost_total_cent` 是两个不同
//      的数，服务端用 null 表达"还差几列"，界面绝不能把它渲染成 0；
//   3. 把超时标出来（SLA breached），并把"人工勾的 sla_met 与系统口径不一致"
//      也标出来（disagreement）—— 那是唯一能发现口径打架的信号。
//
// 领件记录不另开端点：part_issued 就在工单事件链里，按 event_type 筛出来即可。
// ---------------------------------------------------------------------------

/** formatCents renders cents as ¥ with two decimals; null is an em dash, never 0. */
export function formatCents(v?: number | null): string {
  if (v == null) return '—';
  return `¥${(v / 100).toLocaleString('zh-CN', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;
}

/** blockerLabel pairs each server blocker code with operator-facing copy. */
const blockerLabel: Record<string, [string, string]> = {
  labor_minutes_missing: ['未填工时', 'Labour minutes missing'],
  labor_rate_missing: ['工时费率未配置', 'Labour rate not configured'],
  parts_cost_missing: ['备件金额未填', 'Parts cost missing'],
  parts_cost_pending: ['已领件但金额未补录', 'Parts issued, cost not recorded'],
  contractor_cost_missing: ['外委金额未填', 'Contractor cost missing'],
  downtime_minutes_missing: ['停机时长未产生（单未恢复）', 'Downtime not measurable yet'],
  downtime_rate_missing: ['停机损失费率未配置', 'Downtime rate not configured'],
};

const slaTone: Record<string, 'success' | 'danger' | 'info' | 'default'> = {
  met: 'success',
  breached: 'danger',
  running: 'info',
  unknown: 'default',
};

const slaLabel: Record<string, [string, string]> = {
  met: ['已达成', 'Met'],
  breached: ['已超时', 'Breached'],
  running: ['进行中', 'Running'],
  unknown: ['无法判定', 'Unknown'],
};

const costBlockerUnknown: [string, string] = ['未识别', 'Unrecognized'];

/** CostPanel is the cost + SLA block inside the order detail card. */
export function CostPanel({
  detail,
  events,
  canWrite,
  onSaved,
}: {
  detail: OrderDetail;
  events: WorkOrderEvent[];
  canWrite: boolean;
  onSaved: () => void | Promise<void>;
}) {
  const { tr } = useI18n();
  const cost = detail.cost;
  const sla = detail.sla;
  const order = detail.order;
  const [draft, setDraft] = useState<{ labor: string; parts: string; contractor: string }>({ labor: '', parts: '', contractor: '' });
  const [saving, setSaving] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const [saved, setSaved] = useState(false);

  const partIssues = events.filter((e) => e.event_type === 'part_issued');

  async function save() {
    // Only keys the operator actually typed are sent: the PATCH treats a
    // missing key as "leave this column alone", and an empty box is not a user
    // statement that the cost is zero.
    const patch: { labor_minutes?: number; parts_cost_cent?: number; contractor_cost_cent?: number } = {};
    if (draft.labor.trim() !== '') patch.labor_minutes = Number(draft.labor);
    if (draft.parts.trim() !== '') patch.parts_cost_cent = Math.round(Number(draft.parts) * 100);
    if (draft.contractor.trim() !== '') patch.contractor_cost_cent = Math.round(Number(draft.contractor) * 100);
    if (Object.keys(patch).length === 0) return;
    setSaving(true);
    setErr(null);
    setSaved(false);
    try {
      await updateOrderCost(order.id, patch);
      setDraft({ labor: '', parts: '', contractor: '' });
      setSaved(true);
      await onSaved();
    } catch (e) {
      setErr(e);
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="space-y-3 border-t border-zinc-800/60 pt-3">
      <SlaBlock sla={sla} order={order} tr={tr} />

      <div>
        <div className="mb-1 flex items-center justify-between text-xs text-zinc-500">
          <span>{tr('成本四列', 'Cost breakdown')}</span>
          <span className="font-mono text-[11px]">
            {cost?.cost_complete
              ? tr('已知合计 ', 'Complete ') + formatCents(cost?.cost_total_cent)
              : tr('已知 ', 'Known ') + formatCents(cost?.cost_known_cent)}
          </span>
        </div>
        <table className="w-full table-auto text-[11px]">
          <thead>
            <tr className="text-left text-zinc-500">
              <th className="py-1 font-medium">{tr('项', 'Item')}</th>
              <th className="py-1 font-medium">{tr('口径', 'Basis')}</th>
              <th className="py-1 font-medium">{tr('金额', 'Amount')}</th>
            </tr>
          </thead>
          <tbody className="text-zinc-300">
            <CostRow
              label={tr('人工', 'Labour')}
              basis={cost?.labor_minutes != null
                ? `${cost.labor_minutes} ${tr('分钟', 'min')} × ${formatCents(cost.labor_rate_cent)}`
                : tr('未填工时', 'No minutes')}
              amount={cost?.labor_cost_cent}
            />
            <CostRow
              label={tr('备件', 'Parts')}
              basis={partIssues.length > 0
                ? tr(`${partIssues.length} 次领用`, `${partIssues.length} issue(s)`)
                : tr('无领用', 'No issues')}
              amount={cost?.parts_cost_cent}
            />
            <CostRow label={tr('外委', 'Contractor')} basis={tr('录入值', 'Entered')} amount={cost?.contractor_cost_cent} />
            <CostRow
              label={tr('停机损失', 'Downtime')}
              basis={cost?.downtime_minutes != null
                ? `${cost.downtime_minutes} ${tr('分钟', 'min')} × ${formatCents(cost.downtime_loss_rate_cent)}`
                : tr('未产生', 'Not yet')}
              amount={cost?.downtime_loss_cent}
            />
          </tbody>
        </table>
        {cost && !cost.cost_complete && (
          <div className="mt-2 rounded border border-amber-500/30 bg-amber-500/10 px-2 py-1.5 text-[11px] text-amber-200">
            <div className="flex items-center gap-1">
              <AlertTriangle size={12} aria-hidden="true" />
              {tr('成本待补录：', 'Cost incomplete: ')}
              {(cost.blockers ?? []).length === 0
                ? tr('存在未填列', 'Some columns are empty')
                : (cost.blockers ?? [])
                  .map((b) => tr(...(blockerLabel[b] ?? costBlockerUnknown)))
                  .join(tr('、', ', '))}
            </div>
          </div>
        )}
      </div>

      {canWrite && (
        <div className="space-y-2">
          <div className="grid grid-cols-3 gap-2">
            <div>
              <Label htmlFor="cost-labor">{tr('工时（分钟）', 'Labour (min)')}</Label>
              <Input id="cost-labor" type="number" min={0} value={draft.labor}
                onChange={(e) => setDraft({ ...draft, labor: e.target.value })} />
            </div>
            <div>
              <Label htmlFor="cost-parts">{tr('备件（元）', 'Parts (¥)')}</Label>
              <Input id="cost-parts" type="number" min={0} step="0.01" value={draft.parts}
                onChange={(e) => setDraft({ ...draft, parts: e.target.value })} />
            </div>
            <div>
              <Label htmlFor="cost-contractor">{tr('外委（元）', 'Contractor (¥)')}</Label>
              <Input id="cost-contractor" type="number" min={0} step="0.01" value={draft.contractor}
                onChange={(e) => setDraft({ ...draft, contractor: e.target.value })} />
            </div>
          </div>
          <div className="flex items-center gap-2">
            <Button size="sm" disabled={saving} onClick={() => void save()}>
              {saving ? tr('保存中…', 'Saving…') : tr('保存成本', 'Save cost')}
            </Button>
            {saved && <span className="text-[11px] text-emerald-400">{tr('已保存', 'Saved')}</span>}
            {err != null && (
              <span role="alert" className="text-[11px] text-red-300">
                {isConflict(err)
                  ? tr('费率未配置，先到系统设置里补工时/停机费率', 'Rate not configured: add it under system settings first')
                  : isInvalidArgument(err)
                    ? errorText(err)
                    : tr('保存失败，重试或查看 Manager 日志', 'Save failed; retry or check the Manager log')}
              </span>
            )}
          </div>
        </div>
      )}

      {partIssues.length > 0 && (
        <div>
          <div className="mb-1 text-xs text-zinc-500">{tr('领件记录', 'Part issues')}</div>
          <ul className="space-y-0.5 text-[11px] text-zinc-400">
            {partIssues.map((e) => (
              <li key={e.id} className="flex gap-2">
                <span className="w-28 shrink-0 text-zinc-500">{formatTime(e.created_at)}</span>
                <span className="min-w-0 break-words">{e.note || tr('领用备件', 'Part issued')}</span>
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}

function CostRow({ label, basis, amount }: { label: string; basis: string; amount?: number | null }) {
  return (
    <tr className="border-b border-zinc-800/40 last:border-0">
      <td className="py-1 pr-2 text-zinc-300">{label}</td>
      <td className="py-1 pr-2 text-zinc-500">{basis}</td>
      <td className="py-1 font-mono text-zinc-200">{formatCents(amount)}</td>
    </tr>
  );
}

function SlaBlock({
  sla,
  order,
  tr,
}: {
  sla?: SLAView;
  order: WorkOrder;
  tr: (zh: string, en: string) => string;
}) {
  if (!sla) return null;
  const breached = sla.state === 'breached';
  return (
    <div
      className={`rounded border px-2 py-1.5 text-[11px] ${
        breached
          ? 'border-red-500/40 bg-red-500/10 text-red-200'
          : 'border-zinc-800/60 bg-zinc-900/40 text-zinc-300'
      }`}
    >
      <div className="flex flex-wrap items-center gap-2">
        <Clock size={12} aria-hidden="true" />
        <span>{tr('SLA', 'SLA')}</span>
        <Chip dense tone={slaTone[sla.state] ?? 'default'}>
          {tr(...(slaLabel[sla.state] ?? ['未知', 'Unknown']))}
        </Chip>
        <span className="text-zinc-500">
          {sla.sla_minutes != null ? tr(`时限 ${sla.sla_minutes} 分钟`, `${sla.sla_minutes} min limit`) : tr('无时限', 'No limit')}
          {sla.sla_due_at ? ` · ${tr('截止', 'due')} ${formatTime(sla.sla_due_at)}` : ''}
        </span>
        {sla.remaining_minutes != null && !breached && (
          <span className="text-zinc-400">{tr(`剩余 ${sla.remaining_minutes} 分钟`, `${sla.remaining_minutes} min left`)}</span>
        )}
        {breached && sla.elapsed_minutes != null && (
          <span className="font-medium">
            {tr(`已超时（已用 ${sla.elapsed_minutes} 分钟）`, `Breached (${sla.elapsed_minutes} min elapsed)`)}
          </span>
        )}
        {sla.escalated && <Chip dense tone="warning">{tr('已升级', 'Escalated')}</Chip>}
      </div>
      {sla.state === 'unknown' && (
        <div className="mt-1 text-zinc-400">
          {sla.unknown_reason === 'source_missing'
            ? tr('故障起点不可考（手工单或未带来源），无法判定 SLA', 'Fault start is unknown, so SLA cannot be derived')
            : tr('该级别没有配置时限（mechops_alert_levels）', 'This priority has no time limit configured')}
        </div>
      )}
      {sla.disagreement && (
        <div className="mt-1 text-amber-200">
          {tr('复盘里人工勾选的 SLA 结论与系统口径不一致', 'The review says otherwise about SLA; both are kept')}
        </div>
      )}
      {order.status === 'closed' && sla.state === 'running' && (
        <div className="mt-1 text-zinc-500">{tr('工单已关闭但时限仍在计时，请检查 resolved_at', 'Closed but still counting; check resolved_at')}</div>
      )}
    </div>
  );
}

/**
 * CostSummaryStrip shows the rolling average cost above the order table.
 *
 * Two averages, named: the main one only divides by orders whose four columns
 * are all known, the lower bound divides by every closed order (unknown as 0).
 * Showing a single number invites "average cost is ¥12" on a deployment where
 * 40 of 43 orders have no cost recorded at all.
 */
export function CostSummaryStrip({ summary, error }: { summary: CostSummary | null; error?: unknown }) {
  const { tr } = useI18n();
  if (error) {
    return <div className="text-[11px] text-zinc-500">{tr('单均成本读取失败（不影响工单列表）', 'Average cost unavailable (the list still works)')}</div>;
  }
  if (!summary) return null;
  const o = summary.overall;
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-zinc-400">
      <span>
        {tr('近 30 天单均成本', '30-day average cost')}{' '}
        <span className="font-mono text-zinc-200">{formatCents(o.avg_cost_cent)}</span>
      </span>
      <span className="text-zinc-500">
        {tr('（分母 ', '(over ')}{o.orders_cost_complete}{tr(' 张四列齐全的单', ' fully costed orders)')}
        {o.avg_cost_lower_bound_cent != null && (
          <>
            {tr('；含未知按 0 的下界 ', '; lower bound ')}
            <span className="font-mono">{formatCents(o.avg_cost_lower_bound_cent)}</span>
          </>
        )}
        {')'}
      </span>
      {o.orders_cost_pending > 0 && (
        <span className="text-amber-300">{tr(`有 ${o.orders_cost_pending} 张单成本待补录`, `${o.orders_cost_pending} order(s) await cost entry`)}</span>
      )}
      {summary.orders_rate_missing > 0 && (
        <span className="text-amber-300">{tr(`${summary.orders_rate_missing} 张单缺费率快照`, `${summary.orders_rate_missing} order(s) have no rate snapshot`)}</span>
      )}
    </div>
  );
}
