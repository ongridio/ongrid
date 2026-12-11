import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link } from 'react-router-dom';
import { ClipboardCheck, Plus, RefreshCw } from 'lucide-react';
import {
  Button, Card, Chip, Input, Label, PageHeader, Select,
} from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  LEDGER_ERROR_LABELS,
  createLedgerCheck, getLedgerCheck, listLedgerChecks, submitLedgerCheck, updateLedgerItem,
  type LedgerCheck, type LedgerCheckDetail, type LedgerCheckItem, type LedgerCheckItemResult,
} from '@/api/mechops';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import {
  InTableEmpty, MeTable, PageEmpty, StaleBanner, blockState, errorText, formatTime,
} from './_shared';

const LEDGER_WRITE = 'mechops:ledger:write';

const RESULT_OPTIONS: { value: LedgerCheckItemResult; label: [string, string] }[] = [
  { value: 'pending', label: ['未判定', 'Not judged'] },
  { value: 'correct', label: ['正确', 'Correct'] },
  { value: 'wrong', label: ['错误', 'Wrong'] },
];

const ERROR_OPTIONS = Object.entries(LEDGER_ERROR_LABELS);
// 行内两个下拉的 options 必须在渲染前定好：Base UI 的 Select 用 options 的引用
// 同步内部状态，逐行新建数组会陷入「同步 → setState → 再 render」的循环
// （实测每页数百条 act() 警告）。与同组其它页面用常量数组的做法一致。
const RESULT_CHOICES = RESULT_OPTIONS.map((o) => ({ value: o.value, label: o.label }));
const ERROR_CHOICES = [
  { value: '', label: ['未选择', 'Not set'] as [string, string] },
  ...ERROR_OPTIONS.map(([value, pair]) => ({ value, label: pair as [string, string] })),
];

/** LedgerCheck — 台账质量抽检（FR-107 / T-07 + T-08）。 */
export default function MeChopsLedgerCheck() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<LedgerCheck[]>([]);
  const [total, setTotal] = useState(0);
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);

  const [detail, setDetail] = useState<LedgerCheckDetail | null>(null);
  const [detailError, setDetailError] = useState<unknown>(null);
  const [submitError, setSubmitError] = useState('');
  // 判错是「两段式」：先选「错误」（本地进入待选类型，不发请求），再选 6 类
  // 之一，两者齐备后发一次 PATCH。后端对 result=wrong 强制要求合法 error_type
  // （400 invalid_argument），先发一半只会让这条路径被自己堵死：item.result 停在
  // pending，错误类型下拉按 result!=='wrong' 永远禁用，于是再也判不了错、
  // 也开不出整改单。这个集合只存在于 UI，不落库、不参与提交。
  const [pendingWrong, setPendingWrong] = useState<Set<number>>(new Set());
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState('');

  const [creating, setCreating] = useState(false);
  const [period, setPeriod] = useState('');
  const [seed, setSeed] = useState('');
  const [createError, setCreateError] = useState('');

  const { view } = useMechopsPermissions();
  const canWrite = hasObjAct(view, LEDGER_WRITE);

  // 行内下拉的选项只在语言变化时重建：Base UI 的 Select 用 options 引用同步内部
  // 状态，逐行新建数组会让它反复 setState（实测数百条 act 警告）。
  const resultChoices = useMemo(
    () => RESULT_CHOICES.map((o) => ({ value: o.value, label: tr(o.label[0], o.label[1]) })),
    [tr],
  );
  const errorChoices = useMemo(
    () => ERROR_CHOICES.map((o) => ({ value: o.value, label: tr(o.label[0], o.label[1]) })),
    [tr],
  );

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listLedgerChecks({ page: 1, page_size: 50 });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);

  const openCheck = useCallback(async (id: number) => {
    setSubmitError('');
    setNotice('');
    try {
      setDetail(await getLedgerCheck(id));
      setDetailError(null);
    } catch (err) {
      setDetail(null);
      setDetailError(err);
    }
  }, []);

  async function create() {
    setCreateError('');
    setBusy(true);
    try {
      const created = await createLedgerCheck({
        period: period.trim() || undefined,
        // 留空交给后端派生；派生值同样落库，所以这一批永远可复算。
        random_seed: seed.trim() ? Number(seed) : undefined,
      });
      setCreating(false);
      setPeriod('');
      setSeed('');
      setNotice(tr(`抽检单 ${created.check.check_code} 已生成，共 ${created.items.length} 条待判定。`,
        `Check ${created.check.check_code} created with ${created.items.length} item(s) to judge.`));
      setDetail(created);
      await load();
    } catch (err) {
      setCreateError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function judge(item: LedgerCheckItem, patch: { result?: LedgerCheckItemResult; error_type?: string; note?: string; create_order?: boolean }) {
    if (!detail) return;
    const checkID = detail.check.id;
    try {
      await updateLedgerItem(checkID, item.id, patch);
      setDetail(await getLedgerCheck(checkID));
      // 只有「判错 + 带类型」这一次提交才算把中间态走完。改备注（onBlur 也走
      // judge）不能顺手清掉别人的待选标记，否则同一行的待选态会被无关操作吞掉。
      if (patch.result === 'wrong' && patch.error_type) {
        setPendingWrong((prev) => {
          if (!prev.has(item.id)) return prev;
          const next = new Set(prev);
          next.delete(item.id);
          return next;
        });
      }
      setSubmitError('');
    } catch (err) {
      setSubmitError(errorText(err));
    }
  }

  async function submit() {
    if (!detail) return;
    setSubmitError('');
    setBusy(true);
    try {
      const done = await submitLedgerCheck(detail.check.id);
      setDetail(done);
      setNotice(tr(`抽检单 ${done.check.check_code} 已提交并锁定；准确率 ${done.accuracy.accuracy_set
        ? `${done.accuracy.accuracy}%` : '未判定'}`,
      `Check ${done.check.check_code} submitted and locked; accuracy ${done.accuracy.accuracy_set
        ? `${done.accuracy.accuracy}%` : 'not judged yet'}`));
      await load();
    } catch (err) {
      // 409：存在未关闭整改单 / 已提交 —— 后端文案点名了单号，原样展示。
      setSubmitError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  const state = blockState({ error, rowCount: rows.length, loading });
  const readOnly = detail?.check.state === 'submitted';

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('台账质量抽检', 'Ledger quality checks')}
        subtitle={tr('按「类型 × 管理中心」分层抽样，每层 30 条、单次最多 300；同一随机种子可复现同一批。准确率 = 正确 ÷ 已判定，未判定不进分母。',
          'Stratified sampling by type × management centre (30 per stratum, 300 max). The same seed reproduces the same draw. Accuracy = correct ÷ judged; unjudged items stay out of the denominator.')}
        actions={
          <div className="flex gap-2">
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button
              disabled={!canWrite}
              title={canWrite ? undefined : tr('只读账号不能发起抽检（缺少 mechops:ledger:write）',
                'Read-only accounts cannot start a check (needs mechops:ledger:write)')}
              onClick={() => { setCreating(true); setCreateError(''); setNotice(''); }}
            >
              <Plus size={14} className="mr-1" />{tr('新建抽检单', 'New check')}
            </Button>
          </div>
        }
      />

      <div className="space-y-4 px-6 py-5">
        {notice ? (
          <div role="status" className="rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
            {notice}
          </div>
        ) : null}

        {creating ? (
          <Card className="space-y-3 p-4">
            <h2 className="text-sm font-medium text-zinc-300">{tr('新建抽检单', 'New ledger check')}</h2>
            <div className="grid gap-3 md:grid-cols-2">
              <div>
                <Label htmlFor="lc-period">{tr('周期', 'Period')}</Label>
                <Input
                  id="lc-period"
                  className="mt-1"
                  value={period}
                  placeholder="2026-Q1"
                  onChange={(e) => setPeriod(e.target.value)}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {tr('留空则取当前季度（YYYY-Qn）。', 'Leave empty for the current quarter (YYYY-Qn).')}
                </div>
              </div>
              <div>
                <Label htmlFor="lc-seed">{tr('随机种子', 'Random seed')}</Label>
                <Input
                  id="lc-seed"
                  className="mt-1 tabular-nums"
                  inputMode="numeric"
                  value={seed}
                  placeholder={tr('留空自动派生', 'Leave empty to derive')}
                  onChange={(e) => setSeed(e.target.value)}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {tr('同一种子 + 同一台账 = 同一批抽样；种子随单落库，事后可复算。',
                    'Same seed over the same ledger reproduces the same sample; the seed is stored with the check, so it can be replayed.')}
                </div>
              </div>
            </div>
            {createError ? (
              <div role="alert" className="rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
                {createError}
              </div>
            ) : null}
            <div className="flex gap-2">
              <Button type="button" disabled={busy} onClick={() => void create()}>
                {busy ? tr('生成中…', 'Sampling…') : tr('抽样并建单', 'Draw the sample')}
              </Button>
              <Button type="button" variant="ghost" onClick={() => { setCreating(false); setCreateError(''); }}>
                {tr('取消', 'Cancel')}
              </Button>
            </div>
          </Card>
        ) : null}

        {state === 'loading' ? null : state === 'ready' || rows.length > 0 ? (
          <>
            {error ? <div className="mb-2"><StaleBanner error={error} /></div> : null}
            <MeTable
              stickyActions
              head={[
                tr('单号', 'Check'), tr('周期', 'Period'), tr('状态', 'State'),
                tr('准确率', 'Accuracy'), tr('提交时间', 'Submitted'), tr('操作', 'Actions'),
              ]}
            >
              {rows.length === 0 ? (
                <InTableEmpty reason="empty" title={tr('还没有抽检单', 'No ledger check yet')} />
              ) : rows.map((row) => (
                <tr key={row.id} className="border-b border-zinc-800/40 last:border-0">
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-300">{row.check_code}</td>
                  <td className="whitespace-nowrap px-3 py-2 tabular-nums text-zinc-400">{row.period || '—'}</td>
                  <td className="whitespace-nowrap px-3 py-2">
                    <Chip tone={row.state === 'submitted' ? 'success' : 'warning'} dense>
                      {row.state === 'submitted' ? tr('已提交', 'Submitted') : tr('进行中', 'Draft')}
                    </Chip>
                  </td>
                  <td className="whitespace-nowrap px-3 py-2 tabular-nums text-zinc-300">
                    {row.accuracy == null ? '—' : `${row.accuracy}%`}
                  </td>
                  <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">{formatTime(row.submitted_at)}</td>
                  <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                    <Button size="sm" variant="ghost" onClick={() => void openCheck(row.id)}>
                      {tr('打开', 'Open')}
                    </Button>
                  </td>
                </tr>
              ))}
            </MeTable>
            <div className="mt-2 text-[11px] text-zinc-600">
              {tr(`共 ${total} 张抽检单。已判定 / 未判定 / 总数在打开单据后的统计区里（列表端点不返回明细计数，避免逐单拉详情）。`,
                `${total} check(s). Judged / unjudged / total live in the detail statistics — the list endpoint carries no item counts, and fetching them per row would mean one request per check.`)}
            </div>
          </>
        ) : (
          <PageEmpty
            reason={state}
            error={error}
            title={state === 'empty' ? tr('还没有做过台账抽检', 'No ledger check has been run yet') : undefined}
            hint={state === 'empty'
              ? tr('季度抽检按「类型 × 管理中心」分层抽样，一次最多 300 条；建单后逐条判定，提交即锁定。',
                'A quarterly check samples 30 per type × centre (300 max). Judge each item, then submit to lock the round.')
              : undefined}
            action={
              state === 'empty' && canWrite ? (
                <Button onClick={() => setCreating(true)}>
                  <Plus size={14} className="mr-1" />{tr('新建抽检单', 'New check')}
                </Button>
              ) : state === 'error' || state === 'forbidden' ? (
                <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              ) : undefined
            }
          />
        )}

        {detailError ? (
          <div role="alert" className="rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
            {errorText(detailError)}
          </div>
        ) : null}

        {detail ? (
          <Card className="space-y-3 p-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                <h2 className="text-sm font-medium text-zinc-300">
                  {tr('抽检单', 'Check')} <span className="font-mono text-[12px] text-zinc-200">{detail.check.check_code}</span>
                </h2>
                <Chip tone={readOnly ? 'success' : 'warning'} dense>
                  {readOnly ? tr('已提交 · 只读', 'Submitted · read-only') : tr('进行中', 'Draft')}
                </Chip>
                <span className="text-[11px] text-zinc-500">
                  {tr('周期', 'Period')} {detail.check.period || '—'} · {tr('种子', 'seed')} {detail.check.random_seed}
                </span>
              </div>
              <div className="flex gap-2">
                <Button size="sm" variant="ghost" onClick={() => void openCheck(detail.check.id)}>
                  <RefreshCw size={13} className="mr-1" />{tr('刷新明细', 'Refresh')}
                </Button>
                <Button
                  size="sm"
                  disabled={readOnly || !canWrite || busy}
                  title={readOnly
                    ? tr('已提交的抽检单不能再改', 'A submitted check is locked')
                    : canWrite ? undefined : tr('只读账号不能提交（缺少 mechops:ledger:write）',
                      'Read-only accounts cannot submit (needs mechops:ledger:write)')}
                  onClick={() => void submit()}
                >
                  {tr('提交并锁定', 'Submit & lock')}
                </Button>
              </div>
            </div>

            {readOnly ? (
              <div role="status" className="rounded border border-zinc-700 bg-zinc-800/40 px-3 py-2 text-xs text-zinc-300">
                {tr('整单已提交：判定、备注与整改单入口全部只读。需要重抽请另建一张单。',
                  'This check is submitted: judging, notes and remediation entries are read-only. Start a new check to re-sample.')}
              </div>
            ) : null}

            <div className="grid gap-3 sm:grid-cols-4">
              <div className="rounded border border-zinc-800/60 px-3 py-2">
                <div className="text-[11px] text-zinc-500">{tr('准确率', 'Accuracy')}</div>
                <div className="mt-0.5 text-lg font-semibold tabular-nums text-zinc-100">
                  {detail.accuracy.accuracy_set ? `${detail.accuracy.accuracy}%` : tr('未判定', 'Not judged')}
                </div>
                <div className="text-[11px] text-zinc-600">{tr('正确 ÷ 已判定', 'correct ÷ judged')}</div>
              </div>
              <div className="rounded border border-zinc-800/60 px-3 py-2">
                <div className="text-[11px] text-zinc-500">{tr('已判定', 'Judged')}</div>
                <div className="mt-0.5 text-lg font-semibold tabular-nums text-zinc-100">{detail.accuracy.decided}</div>
                <div className="text-[11px] text-zinc-600">
                  {tr(`正确 ${detail.accuracy.correct} · 错误 ${detail.accuracy.wrong}`, `correct ${detail.accuracy.correct} · wrong ${detail.accuracy.wrong}`)}
                </div>
              </div>
              <div className="rounded border border-amber-500/30 bg-amber-500/5 px-3 py-2">
                <div className="text-[11px] text-amber-300">{tr('未判定', 'Unjudged')}</div>
                <div className="mt-0.5 text-lg font-semibold tabular-nums text-amber-200">{detail.accuracy.pending}</div>
                <div className="text-[11px] text-amber-300/80">{tr('不计入准确率分母', 'excluded from the denominator')}</div>
              </div>
              <div className="rounded border border-zinc-800/60 px-3 py-2">
                <div className="text-[11px] text-zinc-500">{tr('抽样总数', 'Sampled')}</div>
                <div className="mt-0.5 text-lg font-semibold tabular-nums text-zinc-100">{detail.items.length}</div>
                <div className="text-[11px] text-zinc-600">{tr('每层 ≤30，单次 ≤300', '≤30 per stratum, ≤300 per check')}</div>
              </div>
            </div>

            {submitError ? (
              <div role="alert" className="rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
                <div className="break-words">{submitError}</div>
                {/remediation order/i.test(submitError) ? (
                  <div className="mt-1">
                    <Link to="/mechops/orders" className="text-indigo-300 hover:underline">
                      {tr('去处理整改工单', 'Go to the remediation work orders')}
                    </Link>
                  </div>
                ) : null}
              </div>
            ) : null}

            <MeTable
              head={[
                tr('分层', 'Stratum'), tr('资源 ID', 'Resource'), tr('判定', 'Result'),
                tr('错误类型', 'Error class'), tr('备注', 'Note'), tr('整改单', 'Remediation'),
              ]}
            >
              {detail.items.length === 0 ? (
                <InTableEmpty reason="empty" title={tr('这张单没有明细', 'This check has no item')} />
              ) : detail.items.map((item) => (
                <tr key={item.id} className="border-b border-zinc-800/40 last:border-0">
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">{item.stratum || '—'}</td>
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-300">#{item.resource_id}</td>
                  <td className="px-3 py-2">
                    {/* 中间态必须在这列就看得见：选了「错误」但还没选类型时，
                        不显示出来的话运营会以为这行已判完（300 条的单子里很容易
                        跳过），提交后它仍是未判定、不进准确率分子 = 静默漏判。 */}
                    <Select
                      aria-label={tr(`资源 ${item.resource_id} 的判定`, `Result for resource ${item.resource_id}`)}
                      className="w-32"
                      value={pendingWrong.has(item.id) ? 'wrong' : item.result}
                      disabled={readOnly || !canWrite}
                      onValueChange={(v) => {
                        const result = v as LedgerCheckItemResult;
                        if (result === 'wrong') {
                          // 已经带类型的（后端回填的历史判错）直接一次提交；
                          // 否则只标记本地待选，等错误类型补齐再发。
                          if (item.error_type) {
                            void judge(item, { result: 'wrong', error_type: item.error_type });
                          } else {
                            setPendingWrong((prev) => new Set(prev).add(item.id));
                          }
                          return;
                        }
                        // 改主意选回正确/未判定：清掉待选标记，再按非错误提交。
                        setPendingWrong((prev) => {
                          const next = new Set(prev);
                          next.delete(item.id);
                          return next;
                        });
                        void judge(item, { result });
                      }}
                      options={resultChoices}
                    />
                    {pendingWrong.has(item.id) ? (
                      <div className="mt-1 text-[11px] text-amber-300">
                        {tr('待选类型（尚未保存）', 'Pick a type (not saved yet)')}
                      </div>
                    ) : null}
                  </td>
                  <td className="px-3 py-2">
                    <Select
                      aria-label={tr(`资源 ${item.resource_id} 的错误类型`, `Error class for resource ${item.resource_id}`)}
                      className="w-56"
                      value={item.error_type}
                      // 判错后、或刚选了「错误」正在等类型时可用；其余状态禁用
                      // （后端对「非 wrong 却带 error_type」同样 400，不能放宽）。
                      disabled={readOnly || !canWrite || (item.result !== 'wrong' && !pendingWrong.has(item.id))}
                      onValueChange={(v) => {
                        // 一次带齐两个字段：后端不接受只有 result 的判错。
                        // 标记由 judge 的成功分支清除 —— 提前清会在请求失败后
                        // 把类型下拉重新禁用，用户得从头再选一遍。
                        void judge(item, { result: 'wrong', error_type: v });
                      }}
                      options={errorChoices}
                    />
                  </td>
                  <td className="px-3 py-2">
                    <Input
                      aria-label={tr(`资源 ${item.resource_id} 的备注`, `Note for resource ${item.resource_id}`)}
                      className="w-full min-w-[160px]"
                      defaultValue={item.note}
                      disabled={readOnly || !canWrite}
                      placeholder={tr('现场核对说明', 'Field verification note')}
                      onBlur={(e) => {
                        if (e.target.value !== item.note) void judge(item, { note: e.target.value });
                      }}
                    />
                  </td>
                  <td className="whitespace-nowrap px-3 py-2">
                    {item.order_id ? (
                      <Link to="/mechops/orders" className="text-[11px] text-indigo-300 hover:underline">
                        #{item.order_id}
                      </Link>
                    ) : item.result === 'wrong' && !readOnly && canWrite ? (
                      <Button
                        size="sm"
                        variant="ghost"
                        onClick={() => void judge(item, { create_order: true })}
                      >
                        {tr('开整改单', 'Open order')}
                      </Button>
                    ) : (
                      <span className="text-[11px] text-zinc-600">—</span>
                    )}
                  </td>
                </tr>
              ))}
            </MeTable>
            <div className="text-[11px] text-zinc-600">
              {tr('判错必须选 6 类错误之一，否则后端会拒绝保存；整改单未关闭前提交整单会被 409 挡住。',
                'A wrong item needs one of the 6 error classes, and the whole check cannot be submitted while a remediation order is still open.')}
            </div>
          </Card>
        ) : null}

        <div className="flex items-center gap-1 text-[11px] text-zinc-600">
          <ClipboardCheck size={13} />
          {tr('抽检的是「台账与现场是否一致」，不是设备是否在线；退役设备不进抽样池。',
            'This samples ledger-vs-field consistency, not device uptime; retired assets never enter the pool.')}
        </div>
      </div>
    </div>
  );
}
