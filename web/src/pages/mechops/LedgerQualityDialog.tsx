import { useCallback, useEffect, useMemo, useState } from 'react';
import { Trash2, X } from 'lucide-react';
import { Button, Checkbox, Dialog, DialogContent, DialogTitle, Input, Label, Select, Textarea } from '@/components/ui';
import { useDialogs } from '@/components/ui/useDialogs';
import { useI18n } from '@/i18n/locale';
import {
  createLedgerCheck, deleteLedgerCheck, getLedgerCheck, listLedgerChecks, submitLedgerCheck, updateLedgerItem,
  LEDGER_ERROR_LABELS, LEDGER_PROVISIONAL_JUDGED_RATE,
  type LedgerCheck, type LedgerCheckDetail, type LedgerCheckItemResult,
} from '@/api/mechops';
import { errorText, formatTime } from './_shared';

// ---------------------------------------------------------------------------
// LedgerQualityDialog — FR-107 台账质量抽检的页内入口（D-1 推荐方案：嵌入设备
// 台账，不新增侧栏项，保持附录 C 的 14 项菜单）。
//
// R-04 v1.1 补齐：
//   - 准确率旁始终显示「已判定 x/y（判定率 z%）」，草稿标注「暂定」；
//   - 判定率 < 80% 时提交二次确认会明确提示低覆盖（软门槛：沿用 FR-107
//     「未判定不入分母」的既有口径，不改变后端提交语义）；
//   - 明细显示资产编号 / 名称 / 点位，而不是只有「资源 #128」；
//   - 判错时可勾选「同时创建整改工单」（接后端既有 create_order）；
//   - 支持只看未判定；草稿可删除（R-09 清理）。
// ---------------------------------------------------------------------------

const RESULT_LABELS: Record<string, [string, string]> = {
  pending: ['未判定', 'Pending'],
  correct: ['正确', 'Correct'],
  wrong: ['错误', 'Wrong'],
};

const STATE_LABELS: Record<string, [string, string]> = {
  draft: ['草稿', 'Draft'],
  submitted: ['已提交', 'Submitted'],
};

/** Low-coverage advisory threshold (D-3, soft gate). */
const RECOMMENDED_COVERAGE = 0.8;

function statePairOf(state: string): [string, string] {
  return STATE_LABELS[state] ?? [state, state];
}

function currentQuarter(): string {
  const now = new Date();
  return `${now.getFullYear()}-Q${Math.floor(now.getMonth() / 3) + 1}`;
}

type Coverage = { decided: number; total: number; ratio: number };

function coverageOf(detail: LedgerCheckDetail | null): Coverage {
  const a = detail?.accuracy;
  const decided = a?.decided ?? 0;
  const total = (a?.correct ?? 0) + (a?.wrong ?? 0) + (a?.pending ?? 0);
  return { decided, total, ratio: total > 0 ? decided / total : 0 };
}

function accuracyText(detail: LedgerCheckDetail | null, tr: (zh: string, en: string) => string): string {
  const a = detail?.accuracy;
  if (!a || !a.accuracy_set) return tr('未判定', 'Not judged yet');
  // The backend already computes accuracy as a percentage (correct/decided*100).
  return `${a.accuracy.toFixed(2)}%`;
}

export function LedgerQualityDialog({
  canWrite,
  onClose,
}: {
  canWrite: boolean;
  onClose: () => void;
}) {
  const { tr } = useI18n();
  const { confirmAction, dialog } = useDialogs();
  const [checks, setChecks] = useState<LedgerCheck[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [detail, setDetail] = useState<LedgerCheckDetail | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailError, setDetailError] = useState<unknown>(null);

  const [createOpen, setCreateOpen] = useState(false);
  const [period, setPeriod] = useState(currentQuarter());
  const [seed, setSeed] = useState('');
  const [creating, setCreating] = useState(false);
  const [createError, setCreateError] = useState('');
  const [notice, setNotice] = useState('');

  const [wrongItemId, setWrongItemId] = useState<number | null>(null);
  const [wrongType, setWrongType] = useState('');
  const [wrongNote, setWrongNote] = useState('');
  const [wrongCreateOrder, setWrongCreateOrder] = useState(false);
  const [wrongOrderTitle, setWrongOrderTitle] = useState('');
  const [itemBusy, setItemBusy] = useState<number | null>(null);
  const [itemError, setItemError] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [onlyPending, setOnlyPending] = useState(false);
  const [deletingId, setDeletingId] = useState<number | null>(null);

  const loadChecks = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listLedgerChecks({ page: 1, page_size: 50 });
      setChecks(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => { void loadChecks(); }, [loadChecks]);

  const openDetail = useCallback(async (id: number) => {
    setDetailLoading(true);
    setDetailError(null);
    setItemError('');
    setWrongItemId(null);
    setOnlyPending(false);
    try {
      const res = await getLedgerCheck(id);
      setDetail(res);
    } catch (err) {
      setDetailError(err);
    } finally {
      setDetailLoading(false);
    }
  }, []);

  async function refreshDetail(id: number) {
    try {
      const res = await getLedgerCheck(id);
      setDetail(res);
    } catch (err) {
      setDetailError(err);
    }
  }

  async function submitCreate() {
    setCreating(true);
    setCreateError('');
    setNotice('');
    try {
      const res = await createLedgerCheck({
        period: period.trim() || undefined,
        random_seed: seed.trim() !== '' && Number.isFinite(Number(seed)) ? Number(seed) : undefined,
      });
      setDetail(res);
      setCreateOpen(false);
      setNotice(tr(`已生成抽检单 ${res.check.check_code}，共 ${res.items.length} 条`, `Check ${res.check.check_code} created with ${res.items.length} items`));
      await loadChecks();
    } catch (err) {
      setCreateError(errorText(err));
    } finally {
      setCreating(false);
    }
  }

  async function mark(checkId: number, itemId: number, body: { result: LedgerCheckItemResult; error_type?: string; note?: string; create_order?: boolean; remediation_title?: string }) {
    setItemBusy(itemId);
    setItemError('');
    try {
      const out = await updateLedgerItem(checkId, itemId, body);
      setWrongItemId(null);
      setWrongCreateOrder(false);
      setWrongOrderTitle('');
      await refreshDetail(checkId);
      await loadChecks();
      if (body.create_order && out?.order_id) {
        setNotice(tr(`已保存判定并创建整改工单 #${out.order_id}`, `Judgement saved and remediation order #${out.order_id} created`));
      }
    } catch (err) {
      setItemError(errorText(err));
    } finally {
      setItemBusy(null);
    }
  }

  async function submitCheck(checkId: number) {
    const cov = coverageOf(detail);
    const lowCoverage = cov.total > 0 && cov.ratio < RECOMMENDED_COVERAGE;
    const ok = await confirmAction(
      lowCoverage
        ? tr(
          `判定率仅 ${cov.decided}/${cov.total}（${(cov.ratio * 100).toFixed(1)}%），低于建议的 80%。提交后准确率只会基于已判定项并整单锁定，确定仍要提交？`,
          `Only ${cov.decided}/${cov.total} (${(cov.ratio * 100).toFixed(1)}%) items are judged, below the recommended 80%. The accuracy will be based on judged items only and the check locks — submit anyway?`,
        )
        : tr('提交后整单锁定，逐条判定不可再修改。确认提交？', 'Once submitted the check is locked and can no longer be edited. Submit?'),
    );
    if (!ok) return;
    setSubmitting(true);
    setItemError('');
    try {
      const res = await submitLedgerCheck(checkId);
      setDetail(res);
      await loadChecks();
    } catch (err) {
      setItemError(errorText(err));
    } finally {
      setSubmitting(false);
    }
  }

  async function removeDraft(c: LedgerCheck) {
    const ok = await confirmAction(tr(
      `删除草稿抽检单 ${c.check_code}？其明细将一并删除，不可恢复。`,
      `Delete draft check ${c.check_code}? Its items are removed as well; this cannot be undone.`,
    ));
    if (!ok) return;
    setDeletingId(c.id);
    setError(null);
    try {
      await deleteLedgerCheck(c.id);
      await loadChecks();
      setNotice(tr(`已删除草稿抽检单 ${c.check_code}`, `Draft check ${c.check_code} deleted`));
    } catch (err) {
      setError(err);
    } finally {
      setDeletingId(null);
    }
  }

  const check = detail?.check ?? null;
  const isDraft = check?.state === 'draft';
  const coverage = coverageOf(detail);
  const visibleItems = useMemo(() => {
    const items = detail?.items ?? [];
    return onlyPending ? items.filter((it) => it.result === 'pending') : items;
  }, [detail, onlyPending]);

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent placement="right" className="!max-w-3xl overflow-y-auto p-4">
        {dialog}
        <div className="mb-3 flex items-start justify-between gap-3">
          <div className="min-w-0">
            <DialogTitle className="text-base font-semibold text-zinc-100">
              {tr('台账质量抽检', 'Ledger quality check')}
            </DialogTitle>
            <p className="mt-1 text-[11px] text-zinc-500">
              {tr('FR-107：按 类型×管理中心 分层抽样，每层 30 条、单次 ≤300；未判定不计入分母；判错须归入 6 类错误；提交后整单锁定。建议判定率达到 80% 再提交，低覆盖会被二次确认提醒。',
                'FR-107: stratified sampling by type × centre, 30 per stratum and ≤300 per run; pending items stay out of the denominator; wrong items need one of 6 error classes; submitted checks are locked. Submit only after ~80% of items are judged; low coverage triggers a confirmation.')}
            </p>
          </div>
          <Button variant="ghost" size="sm" aria-label={tr('关闭台账质量', 'Close ledger quality')} onClick={onClose}>
            <X size={14} />
          </Button>
        </div>

        {notice ? (
          <p role="status" className="mb-3 rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">{notice}</p>
        ) : null}

        {detail ? (
          /* ---------------- 抽检单详情 ---------------- */
          <div>
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
              <Button variant="ghost" size="sm" onClick={() => { setDetail(null); setDetailError(null); setNotice(''); }}>
                {tr('返回列表', 'Back to list')}
              </Button>
              {isDraft && canWrite ? (
                <Button disabled={submitting} onClick={() => void submitCheck(detail.check.id)}>
                  {submitting ? tr('提交中…', 'Submitting…') : tr('提交抽检单', 'Submit check')}
                </Button>
              ) : null}
            </div>
            <div className="rounded border border-zinc-800/60 p-3">
              <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-zinc-300">
                <span className="font-mono">{detail.check.check_code}</span>
                <span>{tr('周期', 'Period')}：{detail.check.period}</span>
                <span>{tr('状态', 'State')}：{tr(...statePairOf(detail.check.state))}</span>
                <span>{tr('种子', 'Seed')}：{detail.check.random_seed}</span>
                <span>
                  {tr('准确率', 'Accuracy')}：
                  <b className="text-zinc-100">{accuracyText(detail, tr)}</b>
                  {isDraft && coverage.decided > 0 ? (
                    <span className="ml-1 text-[11px] text-amber-300">{tr('（暂定）', '(provisional)')}</span>
                  ) : null}
                </span>
                <span className="text-zinc-500">
                  {tr('正确', 'Correct')} {detail.accuracy.correct} · {tr('错误', 'Wrong')} {detail.accuracy.wrong} · {tr('未判定', 'Pending')} {detail.accuracy.pending}
                </span>
              </div>
              <div className="mt-2">
                <div className="flex items-center justify-between text-[11px] text-zinc-400">
                  <span>
                    {tr(
                      `判定率：已判定 ${coverage.decided}/${coverage.total}（${(coverage.ratio * 100).toFixed(1)}%）`,
                      `Coverage: ${coverage.decided}/${coverage.total} judged (${(coverage.ratio * 100).toFixed(1)}%)`,
                    )}
                  </span>
                  {coverage.total > 0 && coverage.ratio < RECOMMENDED_COVERAGE ? (
                    <span className="text-amber-300">{tr('低于建议的 80%', 'below the recommended 80%')}</span>
                  ) : null}
                </div>
                <div className="mt-1 h-1.5 w-full overflow-hidden rounded bg-zinc-800">
                  <div
                    className={coverage.ratio >= RECOMMENDED_COVERAGE ? 'h-full bg-emerald-500/70' : 'h-full bg-amber-500/70'}
                    style={{ width: `${Math.max(1, Math.min(100, coverage.ratio * 100))}%` }}
                  />
                </div>
              </div>
              {detail.check.submitted_at ? (
                <div className="mt-1 text-[11px] text-zinc-500">{tr('提交时间', 'Submitted')}：{formatTime(detail.check.submitted_at)}</div>
              ) : null}
            </div>

            {detail.items.length > 0 ? (
              <div className="mt-3 flex items-center gap-2 text-[11px] text-zinc-400">
                <label className="flex items-center gap-1.5">
                  <Checkbox
                    checked={onlyPending}
                    onCheckedChange={(v: boolean) => setOnlyPending(Boolean(v))}
                    aria-label={tr('仅看未判定', 'Pending only')}
                  />
                  {tr('仅看未判定', 'Pending only')}
                </label>
                <span className="text-zinc-500">
                  {tr(`显示 ${visibleItems.length}/${detail.items.length} 条`, `${visibleItems.length}/${detail.items.length} shown`)}
                </span>
              </div>
            ) : null}

            {itemError ? <p role="alert" className="mt-2 text-xs text-red-300">{itemError}</p> : null}

            <ul className="mt-2 max-h-[52vh] space-y-1.5 overflow-auto pr-1">
              {visibleItems.map((it) => {
                const resultPair = RESULT_LABELS[it.result] ?? [it.result, it.result];
                const errorPair = it.error_type ? LEDGER_ERROR_LABELS[it.error_type] : null;
                const busy = itemBusy === it.id;
                const canJudge = isDraft && canWrite;
                return (
                  <li key={it.id} className="rounded border border-zinc-800/60 px-3 py-2 text-[11px]">
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                      <span className="font-mono text-zinc-500">#{it.id}</span>
                      <span className="text-zinc-200">
                        {it.resource_code
                          ? `${it.resource_code}${it.resource_name ? ` · ${it.resource_name}` : ''}`
                          : tr(`资源 #${it.resource_id}`, `Asset #${it.resource_id}`)}
                      </span>
                      {it.site_code ? <span className="text-zinc-500">{it.site_code}</span> : null}
                      <span className="text-zinc-500">{it.stratum}</span>
                      <span className={it.result === 'correct' ? 'text-emerald-300' : it.result === 'wrong' ? 'text-red-300' : 'text-zinc-400'}>
                        {tr(resultPair[0], resultPair[1])}
                      </span>
                      {errorPair ? <span className="text-amber-300">{tr(errorPair[0], errorPair[1])}</span> : null}
                      {it.order_id ? <span className="text-sky-300">{tr(`整改工单 #${it.order_id}`, `Order #${it.order_id}`)}</span> : null}
                      {it.note ? <span className="text-zinc-500">{it.note}</span> : null}
                      {canJudge ? (
                        <span className="ml-auto flex shrink-0 gap-1">
                          <Button
                            size="sm"
                            variant="ghost"
                            disabled={busy}
                            aria-label={tr(`判为正确 项#${it.id}`, `Mark correct item #${it.id}`)}
                            onClick={() => void mark(detail.check.id, it.id, { result: 'correct' })}
                          >
                            {tr('正确', 'Correct')}
                          </Button>
                          <Button
                            size="sm"
                            variant="ghost"
                            disabled={busy}
                            aria-label={tr(`判为错误 项#${it.id}`, `Mark wrong item #${it.id}`)}
                            onClick={() => {
                              setWrongItemId(it.id);
                              setWrongType(it.error_type || '');
                              setWrongNote(it.note || '');
                              setWrongCreateOrder(false);
                              setWrongOrderTitle('');
                              setItemError('');
                            }}
                          >
                            {tr('错误', 'Wrong')}
                          </Button>
                        </span>
                      ) : null}
                    </div>
                    {canJudge && wrongItemId === it.id ? (
                      <div className="mt-2 grid gap-2 rounded border border-zinc-800/60 bg-zinc-900/30 p-2 sm:grid-cols-2">
                        <div>
                          <Label htmlFor={`err-type-${it.id}`}>{tr('错误类型（6 类之一）', 'Error class (one of 6)')}</Label>
                          <Select
                            id={`err-type-${it.id}`}
                            className="mt-1 w-full"
                            value={wrongType}
                            onValueChange={setWrongType}
                            options={[
                              { value: '', label: tr('请选择错误类型', 'Pick an error class') },
                              ...Object.entries(LEDGER_ERROR_LABELS).map(([key, pair]) => ({ value: key, label: tr(pair[0], pair[1]) })),
                            ]}
                            aria-label={tr('错误类型', 'Error class')}
                          />
                        </div>
                        <div>
                          <Label htmlFor={`err-note-${it.id}`}>{tr('备注', 'Note')}</Label>
                          <Textarea
                            id={`err-note-${it.id}`}
                            className="mt-1"
                            rows={2}
                            value={wrongNote}
                            onChange={(e) => setWrongNote(e.target.value)}
                            placeholder={tr('例如：现场铭牌型号与台账不一致', 'e.g. nameplate model differs from the ledger')}
                          />
                        </div>
                        <label className="flex items-center gap-2 text-xs text-zinc-300 sm:col-span-2">
                          <Checkbox
                            checked={wrongCreateOrder}
                            onCheckedChange={(v: boolean) => setWrongCreateOrder(Boolean(v))}
                            aria-label={tr('同时创建整改工单', 'Also create a remediation order')}
                          />
                          {tr('同时创建整改工单', 'Also create a remediation order')}
                        </label>
                        {wrongCreateOrder ? (
                          <div className="sm:col-span-2">
                            <Label htmlFor={`err-order-title-${it.id}`}>{tr('整改工单标题（可选）', 'Remediation order title (optional)')}</Label>
                            <Input
                              id={`err-order-title-${it.id}`}
                              className="mt-1"
                              value={wrongOrderTitle}
                              onChange={(e) => setWrongOrderTitle(e.target.value)}
                              placeholder={tr('例如：核对 K12+300 摄像机台账型号', 'e.g. verify the camera model at K12+300')}
                            />
                          </div>
                        ) : null}
                        <div className="flex items-center gap-2 sm:col-span-2">
                          <Button
                            size="sm"
                            disabled={busy || wrongType === ''}
                            onClick={() => void mark(detail.check.id, it.id, {
                              result: 'wrong',
                              error_type: wrongType,
                              note: wrongNote.trim(),
                              ...(wrongCreateOrder
                                ? { create_order: true, remediation_title: wrongOrderTitle.trim() || undefined }
                                : {}),
                            })}
                          >
                            {tr('保存判定', 'Save judgement')}
                          </Button>
                          <Button size="sm" variant="ghost" onClick={() => setWrongItemId(null)}>{tr('取消', 'Cancel')}</Button>
                        </div>
                      </div>
                    ) : null}
                  </li>
                );
              })}
            </ul>
          </div>
        ) : (
          /* ---------------- 抽检单列表 + 发起 ---------------- */
          <div>
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
              <span className="text-xs text-zinc-400">{tr(`共 ${total} 张抽检单`, `${total} checks in total`)}</span>
              <div className="flex items-center gap-2">
                <Button variant="ghost" size="sm" onClick={() => void loadChecks()}>{tr('刷新', 'Refresh')}</Button>
                {canWrite ? (
                  <Button size="sm" onClick={() => { setCreateOpen((v) => !v); setCreateError(''); setNotice(''); }}>
                    {tr('发起抽检', 'New check')}
                  </Button>
                ) : (
                  <span className="text-[11px] text-zinc-500">{tr('当前账号只读（缺 mechops:ledger:write）', 'Read-only (mechops:ledger:write missing)')}</span>
                )}
              </div>
            </div>

            {createOpen && canWrite ? (
              <div className="mb-3 grid gap-2 rounded border border-zinc-800/70 p-3 sm:grid-cols-[1fr_1fr_auto]">
                <div>
                  <Label htmlFor="ledger-period">{tr('周期（YYYY-Qn）', 'Period (YYYY-Qn)')}</Label>
                  <Input id="ledger-period" className="mt-1" value={period} onChange={(e) => setPeriod(e.target.value)} placeholder="2026-Q4" />
                </div>
                <div>
                  <Label htmlFor="ledger-seed">{tr('随机种子（可选，0=按周期推导）', 'Random seed (optional)')}</Label>
                  <Input id="ledger-seed" className="mt-1" type="number" value={seed} onChange={(e) => setSeed(e.target.value)} placeholder="0" />
                </div>
                <div className="flex items-end">
                  <Button disabled={creating} onClick={() => void submitCreate()}>
                    {creating ? tr('生成中…', 'Creating…') : tr('生成抽样', 'Generate sample')}
                  </Button>
                </div>
                {createError ? <p role="alert" className="text-xs text-red-300 sm:col-span-3">{createError}</p> : null}
              </div>
            ) : null}

            {loading ? (
              <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
            ) : error ? (
              <p role="alert" className="text-[11px] text-red-300">{errorText(error)}</p>
            ) : checks.length === 0 ? (
              <p className="text-[11px] text-zinc-600">{tr('尚无抽检单。', 'No ledger check yet.')}</p>
            ) : (
              <ul className="space-y-1.5">
                {checks.map((c) => {
                  const statePair = STATE_LABELS[c.state] ?? [c.state, c.state];
                  return (
                    <li key={c.id} className="flex items-center gap-1 rounded border border-zinc-800/60 hover:border-zinc-700 hover:bg-zinc-900/40">
                      <button
                        type="button"
                        onClick={() => void openDetail(c.id)}
                        className="flex min-w-0 flex-1 flex-wrap items-center gap-x-4 gap-y-1 px-3 py-2 text-left text-xs text-zinc-300"
                        aria-label={tr(`查看抽检单 ${c.check_code}`, `Open check ${c.check_code}`)}
                      >
                        <span className="font-mono">{c.check_code}</span>
                        <span>{c.period}</span>
                        <span className={c.state === 'submitted' ? 'text-emerald-300' : 'text-amber-300'}>{tr(statePair[0], statePair[1])}</span>
                        {/* r44 / P1-05 / A10：列表行给出**判定率**（判定了几项 / 共几项），
                            并在判定率不足 80% 时给准确率挂「暂定」徽标。
                            为什么要单列判定率：2/111 张判成 50% 与 111/111 判成 50%
                            是两个完全不同的事实，只看准确率会把前者当结论。
                            `stats` 缺失（老后端）时回落旧的 `accuracy` 渲染。 */}
                        {c.stats ? (
                          <>
                            <span className="text-zinc-500" title={tr('已判定 ÷ 明细总数', 'decided ÷ total items')}>
                              {tr(
                                `判定率 ${c.stats.decided}/${c.stats.total}（${(c.stats.judged_rate * 100).toFixed(1)}%）`,
                                `Judged ${c.stats.decided}/${c.stats.total} (${(c.stats.judged_rate * 100).toFixed(1)}%)`,
                              )}
                            </span>
                            <span className="text-zinc-500">
                              {tr('准确率', 'Accuracy')}：{c.stats.accuracy_set ? `${c.stats.accuracy.toFixed(2)}%` : tr('未判定', 'n/a')}
                            </span>
                            {c.stats.provisional ? (
                              <span
                                className="rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[10px] text-amber-200"
                                title={tr(
                                  `暂定：仅基于已判定的 ${c.stats.decided} 项（覆盖率 ${(c.stats.judged_rate * 100).toFixed(1)}%，低于 ${Math.round(LEDGER_PROVISIONAL_JUDGED_RATE * 100)}%）`,
                                  `Provisional: based on ${c.stats.decided} judged item(s) only (coverage ${(c.stats.judged_rate * 100).toFixed(1)}%, below ${Math.round(LEDGER_PROVISIONAL_JUDGED_RATE * 100)}%)`,
                                )}
                              >
                                {tr('暂定', 'Provisional')}
                              </span>
                            ) : null}
                          </>
                        ) : (
                          <span className="text-zinc-500">
                            {tr('准确率', 'Accuracy')}：{c.accuracy !== undefined && c.accuracy !== null ? `${c.accuracy.toFixed(2)}%` : tr('未判定', 'n/a')}
                          </span>
                        )}
                        <span className="ml-auto text-zinc-500">{formatTime(c.created_at)}</span>
                      </button>
                      {canWrite && c.state === 'draft' ? (
                        <Button
                          size="sm"
                          variant="ghost"
                          disabled={deletingId === c.id}
                          aria-label={tr(`删除抽检单 ${c.check_code}`, `Delete check ${c.check_code}`)}
                          title={tr('删除草稿抽检单', 'Delete draft check')}
                          onClick={() => void removeDraft(c)}
                        >
                          <Trash2 size={13} />
                        </Button>
                      ) : null}
                    </li>
                  );
                })}
              </ul>
            )}
          </div>
        )}

        {detailLoading ? <p className="mt-2 text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p> : null}
        {detailError ? <p role="alert" className="mt-2 text-[11px] text-red-300">{errorText(detailError)}</p> : null}
      </DialogContent>
    </Dialog>
  );
}
