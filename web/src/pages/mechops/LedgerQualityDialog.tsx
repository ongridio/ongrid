import { useCallback, useEffect, useState } from 'react';
import { X } from 'lucide-react';
import { Button, Dialog, DialogContent, DialogTitle, Input, Label, Select, Textarea } from '@/components/ui';
import { useDialogs } from '@/components/ui/useDialogs';
import { useI18n } from '@/i18n/locale';
import {
  createLedgerCheck, getLedgerCheck, listLedgerChecks, submitLedgerCheck, updateLedgerItem,
  LEDGER_ERROR_LABELS,
  type LedgerCheck, type LedgerCheckDetail, type LedgerCheckItemResult,
} from '@/api/mechops';
import { errorText, formatTime } from './_shared';

// ---------------------------------------------------------------------------
// LedgerQualityDialog — FR-107 台账质量抽检的页内入口（D-1 推荐方案：嵌入设备
// 台账，不新增侧栏项，保持附录 C 的 14 项菜单）。
//
// 后端 5 个端点都已存在（列表 / 发起 / 详情 / 逐项判定 / 提交），这里只补
// 前端入口：发起抽检 → 逐条判「正确 / 错误」→ 错误必须选 6 类之一（可选转
// 整改工单）→ 提交锁定。准确率口径由后端每次由明细重算，前端只展示。
//
// 写操作按 mechops:ledger:write 门控（A 持有；S/D/V/F 只读）。只读角色仍然
// 可以打开抽检单查看历史结果 —— 读键是 mechops:resources:list，与台账同域。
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

function statePairOf(state: string): [string, string] {
  return STATE_LABELS[state] ?? [state, state];
}

function currentQuarter(): string {
  const now = new Date();
  return `${now.getFullYear()}-Q${Math.floor(now.getMonth() / 3) + 1}`;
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
  const [itemBusy, setItemBusy] = useState<number | null>(null);
  const [itemError, setItemError] = useState('');
  const [submitting, setSubmitting] = useState(false);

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
      await updateLedgerItem(checkId, itemId, body);
      setWrongItemId(null);
      await refreshDetail(checkId);
      await loadChecks();
    } catch (err) {
      setItemError(errorText(err));
    } finally {
      setItemBusy(null);
    }
  }

  async function submitCheck(checkId: number) {
    const ok = await confirmAction(tr('提交后整单锁定，逐条判定不可再修改。确认提交？', 'Once submitted the check is locked and can no longer be edited. Submit?'));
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

  const check = detail?.check ?? null;
  const isDraft = check?.state === 'draft';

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
              {tr('FR-107：按 类型×管理中心 分层抽样，每层 30 条、单次 ≤300；未判定不计入分母；判错须归入 6 类错误；提交后整单锁定。',
                'FR-107: stratified sampling by type × centre, 30 per stratum and ≤300 per run; pending items stay out of the denominator; wrong items need one of 6 error classes; submitted checks are locked.')}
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
                <span>{tr('准确率', 'Accuracy')}：<b className="text-zinc-100">{accuracyText(detail, tr)}</b></span>
                <span className="text-zinc-500">
                  {tr('正确', 'Correct')} {detail.accuracy.correct} · {tr('错误', 'Wrong')} {detail.accuracy.wrong} · {tr('未判定', 'Pending')} {detail.accuracy.pending}
                </span>
              </div>
              {detail.check.submitted_at ? (
                <div className="mt-1 text-[11px] text-zinc-500">{tr('提交时间', 'Submitted')}：{formatTime(detail.check.submitted_at)}</div>
              ) : null}
            </div>

            {itemError ? <p role="alert" className="mt-2 text-xs text-red-300">{itemError}</p> : null}

            <ul className="mt-3 max-h-[58vh] space-y-1.5 overflow-auto pr-1">
              {detail.items.map((it) => {
                const resultPair = RESULT_LABELS[it.result] ?? [it.result, it.result];
                const errorPair = it.error_type ? LEDGER_ERROR_LABELS[it.error_type] : null;
                const busy = itemBusy === it.id;
                const canJudge = isDraft && canWrite;
                return (
                  <li key={it.id} className="rounded border border-zinc-800/60 px-3 py-2 text-[11px]">
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                      <span className="font-mono text-zinc-400">#{it.id}</span>
                      <span className="text-zinc-300">{tr('资源', 'Asset')} #{it.resource_id}</span>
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
                            onClick={() => { setWrongItemId(it.id); setWrongType(it.error_type || ''); setWrongNote(it.note || ''); setItemError(''); }}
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
                        <div className="flex items-center gap-2 sm:col-span-2">
                          <Button
                            size="sm"
                            disabled={busy || wrongType === ''}
                            onClick={() => void mark(detail.check.id, it.id, {
                              result: 'wrong', error_type: wrongType, note: wrongNote.trim(),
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
                  <Label htmlFor="ledger-period">{tr('周期', 'Period')}</Label>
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
                    <li key={c.id}>
                      <button
                        type="button"
                        onClick={() => void openDetail(c.id)}
                        className="flex w-full flex-wrap items-center gap-x-4 gap-y-1 rounded border border-zinc-800/60 px-3 py-2 text-left text-xs text-zinc-300 hover:border-zinc-700 hover:bg-zinc-900/40"
                        aria-label={tr(`查看抽检单 ${c.check_code}`, `Open check ${c.check_code}`)}
                      >
                        <span className="font-mono">{c.check_code}</span>
                        <span>{c.period}</span>
                        <span className={c.state === 'submitted' ? 'text-emerald-300' : 'text-amber-300'}>{tr(statePair[0], statePair[1])}</span>
                        <span className="text-zinc-500">
                          {tr('准确率', 'Accuracy')}：{c.accuracy !== undefined && c.accuracy !== null ? `${c.accuracy.toFixed(2)}%` : tr('未判定', 'n/a')}
                        </span>
                        <span className="ml-auto text-zinc-500">{formatTime(c.created_at)}</span>
                      </button>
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
