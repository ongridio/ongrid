// 现场端巡检 —— T-39。
//
// 三件事：选计划（或继续一条在跑的 run）→ 逐项录入 → 提交。三处**必须做对**
// 的地方，都是后端语义直接推出来的：
//
//  1. **`skipped_codes` 要逐条说出来**。服务端只写"还没有别人结论"的那几项，
//     其余原样跳过并回列。只回一句"提交成功"的后果是：技师把别人做过的项当成
//     自己做的，从待办里划掉，而现场实际漏检 —— 没人会发现。
//  2. **判断是否结束只能看 `state`**。`finished_at` 在分批中间批**不出现**
//     （omitempty），拿它判断就会把"还差三项"读成"已完成"。
//  3. **`skipped` 不是结论**（与后端 `isConclusiveCheckState` 同一判据）：
//     它表示"这项没做"，所以既不能挡住别人后来的结论，界面上也不该显示成
//     "已完成"。判据只写在这一处，别在渲染里再散一遍。
//
// 离线：断网时把这一批结论落进 `offlineQueue` 的第二条队列（`QueuedInspection`），
// 联网后自动补传。巡检结果是一份**观察**，晚到只是延迟 —— 这与领件相反（见
// H5Spare 的注释）。

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { AlertTriangle, CheckCircle2, ClipboardList, RefreshCw } from 'lucide-react';
import { EmptyStateCard } from '@/components/ui';
import {
  H5ApiError,
  createH5InspectionRun,
  fetchH5InspectionTasks,
  mergeH5InspectionResults,
  type H5CheckItem,
  type H5CheckResult,
  type H5InspectionPlan,
  type H5InspectionRun,
  type H5InspectionTasks,
  type H5MergeResult,
} from '@/api/h5';
import { tr } from '@/i18n/locale';
import {
  enqueueInspection,
  isQueueEncryptionDegraded,
  loadInspectionQueue,
  loadSyncConflicts,
  newClientOpId,
  removeSyncConflict,
} from '@/lib/offlineQueue';
import type { SyncConflict } from '@/lib/offlineQueue';
import { describeAge } from './h5DeviceCache';
import { flushInspectionQueue } from './h5OfflineSync';
import { loadH5Tasks, mergeTaskBundle, saveH5Tasks } from './h5TasksCache';

/**
 * conclusive 是「这一项已经有答案」的唯一前端判据。
 *
 * 与后端 `isConclusiveCheckState` 逐字对应：`ok / abnormal / failed / dry_run`
 * 算结论，**`skipped` 不算**（它表示"没做"）。两处判据必须一致 —— 不一致的表现
 * 是界面把"别人没做"显示成"别人做过了"，于是这一项谁也不会再去补。
 */
export function isConclusiveResult(state: string): boolean {
  return state === 'ok' || state === 'abnormal' || state === 'failed' || state === 'dry_run';
}

const RESULT_LABELS: Record<string, [string, string]> = {
  ok: ['正常', 'OK'],
  abnormal: ['异常', 'Abnormal'],
  skipped: ['没做', 'Not done'],
  dry_run: ['演练', 'Dry run'],
  failed: ['失败', 'Failed'],
};

const RUN_STATE_LABELS: Record<string, [string, string]> = {
  running: ['进行中', 'Running'],
  completed: ['已完成', 'Completed'],
  abnormal: ['发现异常', 'Abnormal'],
  failed: ['执行失败', 'Failed'],
  aborted: ['已中止', 'Aborted'],
};

type Draft = { state: string; detail: string };

/** 从一条 run 的已有结果里取出"已经有答案"的那些（后续一律不覆盖）。 */
function lockedFromRun(run: H5InspectionRun | null): Record<string, H5CheckResult> {
  const out: Record<string, H5CheckResult> = {};
  for (const r of run?.results ?? []) {
    if (isConclusiveResult(r.state)) out[r.code] = r;
  }
  return out;
}

/** missingRequired 数出"还没交的必填项"。它决定界面说"还差几项"。 */
function missingRequired(
  items: H5CheckItem[],
  covered: Record<string, unknown>,
): H5CheckItem[] {
  return items.filter((it) => it.required && !covered[it.code]);
}

export default function H5Inspection() {
  const [phase, setPhase] = useState<'loading' | 'pick' | 'fill' | 'done'>('loading');
  const [tasks, setTasks] = useState<H5InspectionTasks | null>(null);
  const [offlineAge, setOfflineAge] = useState<number | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  // 正在录的那一张：计划 + （如果服务端已经有在跑的 run）run_id。
  const [plan, setPlan] = useState<H5InspectionPlan | null>(null);
  const [run, setRun] = useState<H5InspectionRun | null>(null);
  const [drafts, setDrafts] = useState<Record<string, Draft>>({});
  const [result, setResult] = useState<H5MergeResult | null>(null);
  const [queuedCount, setQueuedCount] = useState(0);
  // D2：flushInspections 的 rejected 是"这条永远发不出去、已被移除"。只取 remaining
  // 的话，条目没了、计数归 0，现场会以为交上了 —— 而实际上那句结果被丢掉了。
  const [flushRejected, setFlushRejected] = useState(0);
  const [conflicts, setConflicts] = useState<SyncConflict[]>([]);
  const [encryptionDegraded, setEncryptionDegraded] = useState(false);
  /** replaceNotice 是"上一批被这一批顶掉"的一次性说明（D3）。 */
  const [replaceNotice, setReplaceNotice] = useState('');

  // 一条"本次提交"的身份：同一批结果的重试必须复用同一个 client_op_id，
  // 换一个键重试会让后端当成第二次巡检（建出第二条 run）。
  const opIdRef = useRef(newClientOpId());
  const startedAtRef = useRef(new Date().toISOString());

  const load = useCallback(async () => {
    setBusy(true);
    try {
      const fresh = await fetchH5InspectionTasks();
      const cached = loadH5Tasks();
      const merged = mergeTaskBundle(cached ? { tasks: cached.tasks, version: cached.version } : null, fresh);
      setTasks(merged.tasks);
      setOfflineAge(null);
      setError('');
      // 只在"整批替换"时写缓存：版本没变时本地那份是等价的，重写只会把
      // savedAt 推新，让 7 天 TTL 变成"永远不过期"。
      if (merged.replaced) saveH5Tasks(fresh);
    } catch (err) {
      if (err instanceof H5ApiError && err.status === 0) {
        // 断网：退回本地缓存，并把"这是什么时候的"写在界面上。
        const cached = loadH5Tasks();
        if (cached) {
          setTasks(cached.tasks);
          setOfflineAge(cached.ageMs);
          setError('');
          return;
        }
        setError(tr('连不上服务器，本机也没有缓存的巡检任务。', 'Cannot reach the server, and no task bundle is cached on this device.'));
        return;
      }
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const confirmConflict = async (key: string) => {
    await removeSyncConflict(key);
    setConflicts(await loadSyncConflicts());
  };

  // 补传：进页面先试一次，恢复联网再试。失败不弹错 —— 现场看的是"还有几条没交"。
  // DT-C2-06：优先走 /h5/sync 批量端点（逐条回执能区分冲突/拒绝），批量端点
  // 不可用时 h5OfflineSync 自动降级为逐条补传。
  useEffect(() => {
    let alive = true;
    const refreshConflicts = () =>
      loadSyncConflicts()
        .then((list) => {
          if (alive) setConflicts(list);
        })
        .catch(() => undefined);
    const flush = () => {
      void flushInspectionQueue().then((out) => {
        if (!alive) return;
        setQueuedCount(out.remaining);
        setEncryptionDegraded(isQueueEncryptionDegraded());
        if (out.rejected > 0) {
          // 累加而不是覆盖：这一轮被拒 2 条、下一轮再被拒 1 条，现场要知道一共 3 条。
          setFlushRejected((prev) => prev + out.rejected);
        }
        void refreshConflicts();
      });
    };
    void loadInspectionQueue()
      .then((q) => {
        if (alive) setQueuedCount(q.length);
      })
      .catch(() => undefined);
    void refreshConflicts();
    flush();
    window.addEventListener('online', flush);
    return () => {
      alive = false;
      window.removeEventListener('online', flush);
    };
  }, []);

  // useMemo 只是为了引用稳定：它同时是下面两个 useMemo 的依赖，写成裸表达式会
  // 让那两个 memo 每次渲染都失效（eslint 也会提示）。
  const plans = useMemo(() => tasks?.plans ?? [], [tasks]);
  const runningRuns = useMemo(
    () => (tasks?.runs ?? []).filter((r) => r.state === 'running'),
    [tasks],
  );

  // R1：这个计划今天**已经有**一条在跑的 run。
  //
  // 处置是**把它从「可选计划」里摘掉**，而不是把那一行也改成「继续录入」：
  //   · 摘掉之后"进行中的巡检"是它唯一的入口 —— 两行同名同动作的按钮，现场
  //     点哪个都一样，但会以为自己有两件事要做；
  //   · 更关键的是：留着「开始」就等于留了一条"再建一条 run"的路，而旧那条
  //     只能等 reaper 两小时后推成 aborted 进报表（现场看到的是"跑了两遍"）。
  // 语义上也更准：一份计划在跑，它对「可选计划」这个区块就不再是"可选"。
  const runningByPlan = useMemo(() => {
    const m = new Map<number, H5InspectionRun>();
    for (const r of runningRuns) if (!m.has(r.plan_id)) m.set(r.plan_id, r);
    return m;
  }, [runningRuns]);
  const startablePlans = useMemo(
    () => plans.filter((p) => !runningByPlan.has(p.id)),
    [plans, runningByPlan],
  );

  const locked = useMemo(() => lockedFromRun(run), [run]);
  const items = useMemo<H5CheckItem[]>(() => plan?.check_items ?? [], [plan]);

  /** openPlan 开始（或继续）一份计划：有在跑的 run 就接着它录。 */
  function openPlan(p: H5InspectionPlan, existing?: H5InspectionRun) {
    setPlan(p);
    setRun(existing ?? null);
    setResult(null);
    setError('');
    // R2：`replaceNotice` 是**一次性**说明（"上一批被本次替换"）。它记的是那一次
    // 入队的后果，打开另一份计划之后再说它就是旧话了 —— 之前只 set 不 clear，
    // 补传成功后队列已空，返回列表仍挂着它。
    setReplaceNotice('');
    // 已经有答案的项预填成"别人的结论"，其余留空（**不给默认值**：默认 ok 会
    // 让"没点过"变成"点过 ok"，而那是伪造的巡检记录）。
    const seeded: Record<string, Draft> = {};
    for (const r of existing?.results ?? []) {
      seeded[r.code] = { state: r.state, detail: r.detail ?? '' };
    }
    setDrafts(seeded);
    opIdRef.current = newClientOpId();
    startedAtRef.current = existing?.started_at ?? new Date().toISOString();
    setPhase('fill');
  }

  /** collect 只收集**真的录过**的项：没点过的项不上报（不补假的 skipped）。 */
  function collect(): H5CheckResult[] {
    const out: H5CheckResult[] = [];
    for (const it of items) {
      if (it.type === 'write_verify') continue; // 系统判定，上报也会被忽略
      const d = drafts[it.code];
      if (!d?.state) continue;
      out.push({ code: it.code, state: d.state, detail: d.detail.trim() || undefined });
    }
    return out;
  }

  async function submit() {
    if (!plan) return;
    const results = collect();
    if (results.length === 0) {
      setError(tr('还没有录任何一项。', 'Nothing recorded yet.'));
      return;
    }
    setBusy(true);
    setError('');
    try {
      const out = run
        ? await mergeH5InspectionResults(run.id, { results })
        : await createH5InspectionRun({
          plan_id: plan.id,
          client_op_id: opIdRef.current,
          started_at: startedAtRef.current,
          results,
        }).then((r) => ({
          run_id: r.id,
          state: r.state,
          applied_codes: results.map((x) => x.code),
          skipped_codes: [] as string[],
          finished_at: r.finished_at,
        }));
      setResult(out);
      setPhase('done');
    } catch (err) {
      // 断网（status 0）= 先落本地队列。**只在网络层失败时入队**：4xx/5xx 是
      // 服务端明确拒绝（400 形态错、409 终态/并发），补传同样会被拒，
      // 排进队列只会让"还有几条没交"永远不归零。
      if (err instanceof H5ApiError && err.status === 0) {
        const res = await enqueueInspection({
          client_op_id: opIdRef.current,
          plan_id: plan.id,
          run_id: run?.id,
          started_at: startedAtRef.current,
          results,
        });
        if (res.replaced) {
          // 同一计划上一批"新建"的结果被这一批顶掉了（否则联网后会给同一份计划
          // 建出两条 run）。不说的话，现场以为两批都交上了。
          setReplaceNotice(tr('这个计划上一批还没交的结果已被本次替换（同一份计划只会建一条巡检）',
            'The previous unsent batch for this plan was replaced by this one (one plan creates only one run)'));
        }
        if (res.accepted) {
          setQueuedCount((await loadInspectionQueue()).length);
          setError('');
          setResult({ run_id: run?.id ?? 0, state: 'queued', applied_codes: results.map((x) => x.code), skipped_codes: [] });
          setPhase('done');
          return;
        }
        setError(tr('本机存不下这条待补传记录（可能配额已满），请在有信号的地方重试。',
          'This device cannot store the pending record (storage may be full). Retry where you have signal.'));
        return;
      }
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  // ---- 渲染 ----------------------------------------------------------------

  if (phase === 'loading' && !tasks) {
    return <p className="py-10 text-center text-sm text-zinc-400">{tr('加载中…', 'Loading…')}</p>;
  }

  if (phase === 'fill' && plan) {
    const hasDrafts = Object.keys(drafts).some((code) => drafts[code]?.state);
    return (
      <div className="space-y-4">
        <button type="button" className="-my-3 py-3 text-xs text-zinc-400" onClick={() => { setPhase('pick'); setError(''); }}>
          ← {tr('返回任务列表', 'Back to tasks')}
        </button>

        <div className="space-y-1">
          <h2 className="text-base font-medium">{plan.name}</h2>
          <p className="text-xs text-zinc-400">
            {hasDrafts ? tr('继续录入，已录的项可以改', 'Continue counting; recorded items can be changed') : tr('逐项打勾，没做的选「没做」', 'Tick each item; pick "Not done" for what you skipped')}
          </p>
        </div>

        <ul className="space-y-2">
          {items.map((it) => {
            const mine = drafts[it.code];
            const theirs = locked[it.code];
            const isWV = it.type === 'write_verify';
            return (
              <li key={it.code} className="rounded border border-zinc-800 bg-zinc-900/60 p-3" data-testid={`h5-item-${it.code}`}>
                <div className="flex items-baseline justify-between gap-2">
                  <span className="min-w-0 text-sm text-zinc-100">{it.title || it.code}</span>
                  <span className="shrink-0 text-[11px] text-zinc-500">
                    {it.required ? tr('必填', 'Required') : tr('可选', 'Optional')}
                  </span>
                </div>
                <div className="mt-0.5 font-mono text-[11px] text-zinc-500">{it.code}</div>

                {isWV ? (
                  <p className="mt-2 text-[11px] text-zinc-400">
                    {tr('这项由系统判定，现场不用录。', 'Evaluated by the system — nothing to record here.')}
                  </p>
                ) : theirs ? (
                  // 别人已经有结论：**不给按钮**。给了就是一个"点了也不会生效"的控件，
                  // 而现场会以为自己改掉了别人的记录。
                  <p className="mt-2 rounded border border-zinc-700 bg-zinc-800/40 px-2 py-1.5 text-[11px] text-zinc-300">
                    {tr(`已由他人完成（结论：${(RESULT_LABELS[theirs.state] ?? [theirs.state, theirs.state])[0]}），本项不会被覆盖`,
                      `Already done by someone else (${(RESULT_LABELS[theirs.state] ?? [theirs.state, theirs.state])[1]}); this item will not be overwritten`)}
                    {theirs.detail ? <span className="mt-0.5 block text-zinc-500">{theirs.detail}</span> : null}
                  </p>
                ) : (
                  <div className="mt-2 space-y-2">
                    <div className="grid grid-cols-3 gap-2">
                      {(['ok', 'abnormal', 'skipped'] as const).map((st) => {
                        const active = mine?.state === st;
                        const label = RESULT_LABELS[st];
                        return (
                          <button
                            key={st}
                            type="button"
                            aria-pressed={active}
                            className={
                              active
                                ? 'rounded border border-emerald-500 bg-emerald-500/15 px-2 py-3 text-xs text-emerald-200'
                                : 'rounded border border-zinc-700 px-2 py-3 text-xs text-zinc-300'
                            }
                            onClick={() => setDrafts((prev) => ({ ...prev, [it.code]: { state: st, detail: prev[it.code]?.detail ?? '' } }))}
                          >
                            {tr(label[0], label[1])}
                          </button>
                        );
                      })}
                    </div>
                    <input
                      aria-label={tr(`${it.title || it.code} 备注`, `Note for ${it.title || it.code}`)}
                      className="w-full rounded border border-zinc-700 bg-zinc-900 px-3 py-2 text-sm text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500 focus:outline-none"
                      placeholder={tr('备注（可选）', 'Note (optional)')}
                      maxLength={200}
                      value={mine?.detail ?? ''}
                      onChange={(e) => setDrafts((prev) => ({
                        ...prev,
                        [it.code]: { state: prev[it.code]?.state ?? '', detail: e.target.value },
                      }))}
                    />
                  </div>
                )}
              </li>
            );
          })}
        </ul>

        {error ? <p role="alert" className="text-xs text-red-300">{error}</p> : null}

        <button
          type="button"
          className="w-full rounded bg-emerald-600 px-4 py-3 text-sm font-medium text-white disabled:opacity-40"
          disabled={busy || collect().length === 0}
          onClick={() => void submit()}
        >
          {busy ? tr('提交中…', 'Submitting…') : tr('提交已录的项', 'Submit recorded items')}
        </button>
        <p className="text-center text-[11px] leading-relaxed text-zinc-500">
          {tr('只提交你点过的项；别人已经做完的项不会被覆盖，也不会记成你做的。',
            'Only the items you touched are submitted; items already done by others are not overwritten or credited to you.')}
        </p>
      </div>
    );
  }

  if (phase === 'done') {
    const state = result?.state ?? '';
    const queued = state === 'queued';
    const stillRunning = state === 'running';
    const skipped = result?.skipped_codes ?? [];
    const applied = result?.applied_codes ?? [];
    // 提交之后的"还差几项"：已锁定的 + 本次写进去的，都算覆盖到了。
    const covered: Record<string, unknown> = { ...locked };
    for (const code of applied) covered[code] = true;
    const gap = missingRequired(items, covered);

    return (
      <div className="space-y-4">
        {replaceNotice ? (
          <p className="rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-200" role="status">
            {replaceNotice}
          </p>
        ) : null}
        {queued ? (
          <div className="flex items-start gap-2 rounded border border-amber-500/40 bg-amber-500/10 p-4" role="status">
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-300" aria-hidden />
            <div className="space-y-1">
              <p className="text-sm font-medium text-amber-100">{tr('已离线保存，联网后自动提交', 'Saved offline — it will be sent when you are back online')}</p>
              <p className="text-xs text-amber-200/80">
                {tr(`本机还有 ${queuedCount} 批巡检结果待补传。同一批不会重复提交。`,
                  `${queuedCount} inspection batch(es) waiting on this device. The same batch is never submitted twice.`)}
              </p>
            </div>
          </div>
        ) : stillRunning ? (
          // 中间批：**不许说"已完成"**。这是本页第二重要的文案 —— 说错了现场就收工了，
          // 而这张单还缺必填项，只会被 reaper 两小时后推成 aborted。
          <div className="flex items-start gap-2 rounded border border-sky-500/40 bg-sky-500/10 p-4" role="status">
            <ClipboardList className="mt-0.5 h-4 w-4 shrink-0 text-sky-300" aria-hidden />
            <div className="space-y-1">
              <p className="text-sm font-medium text-sky-100">
                {tr(`已提交 ${applied.length} 项；还差 ${gap.length} 项，可继续补`, `Submitted ${applied.length} item(s); ${gap.length} still missing — you can continue`)}
              </p>
              <p className="text-xs text-sky-200/80">
                {tr('这张单仍在进行中，补齐剩下的必填项才会结束。', 'This run is still in progress; it ends when the remaining required items are in.')}
              </p>
              {gap.length > 0 ? (
                <ul className="mt-1 space-y-0.5 text-[11px] text-sky-200/70">
                  {gap.slice(0, 6).map((it) => (
                    <li key={it.code}>· {it.title || it.code}</li>
                  ))}
                </ul>
              ) : null}
            </div>
          </div>
        ) : (
          <div className="flex items-start gap-2 rounded border border-emerald-500/30 bg-emerald-500/10 p-4">
            <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-300" aria-hidden />
            <div className="space-y-1">
              <p className="text-sm font-medium text-emerald-100">
                {tr(`已提交 ${applied.length} 项`, `Submitted ${applied.length} item(s)`)}
              </p>
              <p className="text-xs text-emerald-200/80">
                {tr(`本次巡检结论：${(RUN_STATE_LABELS[state] ?? [state, state])[0]}`,
                  `Result: ${(RUN_STATE_LABELS[state] ?? [state, state])[1]}`)}
              </p>
            </div>
          </div>
        )}

        {skipped.length > 0 ? (
          // 这一段是「别人做过的，未覆盖」的唯一落点。少了它，H5 会把别人做过的项
          // 当成自己做的划掉 —— 现场漏检，而没有任何人会发现。
          <div className="space-y-1.5 rounded border border-amber-500/40 bg-amber-500/10 p-3" data-testid="h5-skipped-codes">
            <p className="text-xs font-medium text-amber-100">
              {tr(`这 ${skipped.length} 项别人已经做过，未覆盖`, `${skipped.length} item(s) were already done by others and were NOT overwritten`)}
            </p>
            <ul className="space-y-0.5 text-[11px] text-amber-200/80">
              {skipped.map((code) => {
                const it = items.find((x) => x.code === code);
                const prev = locked[code];
                const label = prev ? (RESULT_LABELS[prev.state] ?? [prev.state, prev.state])[0] : '';
                return (
                  <li key={code}>
                    · {it?.title || code}
                    {label ? <span className="text-amber-200/60">（{tr('已有结论', 'already')}：{label}）</span> : null}
                  </li>
                );
              })}
            </ul>
            <p className="text-[11px] text-amber-200/60">
              {tr('这些项记在别人名下，你不需要再处理。', 'They count for whoever did them; you do not need to redo them.')}
            </p>
          </div>
        ) : null}

        <div className="space-y-2">
          {stillRunning ? (
            <button
              type="button"
              className="w-full rounded bg-emerald-600 px-4 py-3 text-sm font-medium text-white"
              onClick={() => {
                if (!plan) return;
                // 重拉任务包再打开 —— 用本地拼出来的 run 会带着"我以为已经写进去了"
                // 的结果，而服务端那批可能被跳过（skipped），两者的差别只有服务端知道。
                setBusy(true);
                fetchH5InspectionTasks()
                  .then((fresh) => {
                    const cached = loadH5Tasks();
                    const merged = mergeTaskBundle(cached ? { tasks: cached.tasks, version: cached.version } : null, fresh);
                    setTasks(merged.tasks);
                    if (merged.replaced) saveH5Tasks(fresh);
                    const again = (merged.tasks.runs ?? []).find((r) => r.id === (result?.run_id ?? 0));
                    if (again) {
                      openPlan(plan, again);
                      return;
                    }
                    setPhase('pick');
                    setError(tr('这张单已经结束，不能再补录了。', 'This run has finished; nothing more to add.'));
                  })
                  .catch(() => setPhase('pick'))
                  .finally(() => setBusy(false));
              }}
            >
              {tr('继续补录', 'Continue')}
            </button>
          ) : null}
          <button
            type="button"
            className="w-full rounded border border-zinc-700 px-4 py-3 text-sm text-zinc-200"
            onClick={() => { setPhase('pick'); setResult(null); setError(''); void load(); }}
          >
            {tr('返回任务列表', 'Back to tasks')}
          </button>
        </div>
      </div>
    );
  }

  // ---- pick ----------------------------------------------------------------

  return (
    <div className="space-y-5">
      <div className="flex items-center justify-between gap-2">
        <h2 className="text-base font-medium">{tr('今日巡检', "Today's inspection")}</h2>
        <button
          type="button"
          aria-label={tr('刷新', 'Refresh')}
          className="inline-flex items-center gap-1 rounded border border-zinc-700 px-2.5 py-1.5 text-[11px] text-zinc-300"
          disabled={busy}
          onClick={() => void load()}
        >
          <RefreshCw className="h-3.5 w-3.5" aria-hidden />
          {tr('刷新', 'Refresh')}
        </button>
      </div>

      {encryptionDegraded ? (
        <p className="rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-200" role="status" data-testid="h5-queue-degraded">
          {tr('当前浏览器不支持本地加密（crypto.subtle 不可用），离线队列将以未加密方式暂存，请升级或减少离线暂存。',
            'This browser does not support local encryption (crypto.subtle unavailable); the offline queue will be stored unencrypted.')}
        </p>
      ) : null}

      {conflicts.length > 0 ? (
        // DT-C2-06：服务端回执 state=conflict（已被他人更新）—— 停止自动重试，
        // 逐条列出原因并由现场点确认移除，而不是只给一个数量。
        <div className="space-y-2 rounded border border-red-500/40 bg-red-500/10 p-3" role="alert" data-testid="h5-sync-conflicts">
          <p className="text-xs font-medium text-red-100">
            {tr(`有 ${conflicts.length} 批巡检结果已被他人更新，请确认`, `${conflicts.length} inspection batch(es) were updated by someone else — please confirm`)}
          </p>
          <ul className="space-y-2">
            {conflicts.map((c) => (
              <li key={c.key} className="space-y-1 rounded border border-red-400/30 bg-zinc-900/40 p-2">
                <p className="font-mono text-[11px] text-red-100">{c.label || c.client_op_id}</p>
                {c.reason ? <p className="break-all text-[11px] text-red-200/80">{c.reason}</p> : null}
                <button
                  type="button"
                  className="rounded border border-red-400/50 px-2 py-1 text-[11px] text-red-100"
                  onClick={() => void confirmConflict(c.key)}
                >
                  {tr('已被他人更新，我已知晓（移除）', 'Acknowledged — remove')}
                </button>
              </li>
            ))}
          </ul>
          <p className="text-[11px] text-red-200/70">
            {tr('这些结果已停止自动重试；确认后可重新发起巡检，或联系调度核对最新状态。', 'These batches are no longer auto-retried. Re-submit after confirming, or check the latest state with the dispatcher.')}
          </p>
        </div>
      ) : null}

      {flushRejected > 0 ? (
        // D2：常驻（不是 toast、也不是一次性）—— 这几批结果**已经不在队列里了**，
        // 现场只有重新发起才能补上，所以这条必须一直看得见。
        <div className="space-y-1 rounded border border-red-500/40 bg-red-500/10 px-3 py-2" role="alert" data-testid="h5-flush-rejected">
          <p className="text-xs font-medium text-red-100">
            {tr(`有 ${flushRejected} 批巡检结果被服务端拒绝（无权限或不再支持），已从本机队列移除`,
              `${flushRejected} batch(es) were rejected by the server and removed from this device queue`)}
          </p>
          <p className="text-[11px] text-red-200/70">
            {tr('这些结果已从本机队列移除，不会自动补传。', 'They were removed from this device queue and will not be retried.')}
          </p>
        </div>
      ) : null}

      {replaceNotice ? (
        <p className="rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-200" role="status">
          {replaceNotice}
        </p>
      ) : null}

      {offlineAge !== null ? (
        <p className="rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-200" role="status">
          {tr(`离线：显示 ${describeAge(offlineAge, tr)}缓存的任务，联网后自动更新`,
            `Offline: showing tasks cached ${describeAge(offlineAge, tr)}; they update when you are back online`)}
        </p>
      ) : null}

      {error ? <p role="alert" className="rounded border border-red-500/30 bg-red-500/10 p-3 text-xs text-red-200">{error}</p> : null}

      {runningRuns.length > 0 ? (
        <section className="space-y-2">
          <h3 className="text-xs text-zinc-400">{tr('进行中的巡检', 'In progress')}</h3>
          <ul className="space-y-2">
            {runningRuns.map((r) => {
              const p = plans.find((x) => x.id === r.plan_id);
              return (
                <li key={r.id}>
                  <button
                    type="button"
                    className="w-full rounded border border-zinc-700 bg-zinc-900/60 px-3 py-3 text-left"
                    onClick={() => p && openPlan(p, r)}
                    disabled={!p}
                  >
                    <div className="flex items-baseline justify-between gap-2">
                      <span className="line-clamp-2 min-w-0 flex-1 text-sm text-zinc-100">{p?.name ?? r.run_code}</span>
                      <span className="shrink-0 text-[11px] text-sky-300">{tr('继续录入', 'Continue')}</span>
                    </div>
                    <div className="mt-0.5 font-mono text-[11px] text-zinc-500">
                      {r.run_code} · {tr(`已有 ${r.results?.length ?? 0} 项结论`, `${r.results?.length ?? 0} item(s) recorded`)}
                    </div>
                  </button>
                </li>
              );
            })}
          </ul>
        </section>
      ) : null}

      <section className="space-y-2">
        <h3 className="text-xs text-zinc-400">{tr('可选计划', 'Plans')}</h3>
        {startablePlans.length === 0 ? (
          // 独立列表的空态用 EmptyStateCard（决策表）。**不放主按钮**：计划由路段
          // 管理员在控制台配，现场技师没有 inspection:plan 的写权限 —— 放一个"新建"
          // 会是一个点了必然 403 的控件。
          <EmptyStateCard
            icon={ClipboardList}
            title={plans.length === 0
              ? tr('没有启用的巡检计划', 'No enabled inspection plan')
              : tr('所有计划都在进行中', 'Every plan is already in progress')}
            hint={plans.length === 0
              ? tr('请联系路段管理员在控制台配置计划。', 'Ask a section administrator to configure one.')
              : tr('到上面「进行中的巡检」里继续录入。', 'Continue from "In progress" above.')}
          />
        ) : (
          <ul className="space-y-2">
            {startablePlans.map((p) => (
              <li key={p.id}>
                <button
                  type="button"
                  className="w-full rounded border border-zinc-700 bg-zinc-900/60 px-3 py-3 text-left"
                  onClick={() => openPlan(p)}
                >
                  <div className="flex items-baseline justify-between gap-2">
                    <span className="line-clamp-2 min-w-0 flex-1 text-sm text-zinc-100">{p.name}</span>
                    <span className="shrink-0 text-[11px] text-emerald-300">{tr('开始', 'Start')}</span>
                  </div>
                  <div className="mt-0.5 text-[11px] text-zinc-500">
                    {p.plan_code} · {tr(`${p.check_items.length} 个检查项`, `${p.check_items.length} check item(s)`)}
                  </div>
                </button>
              </li>
            ))}
          </ul>
        )}
      </section>

      {queuedCount > 0 ? (
        <p className="text-center text-[11px] text-amber-300" role="status">
          {tr(`本机还有 ${queuedCount} 批巡检结果待补传`, `${queuedCount} inspection batch(es) waiting to be sent`)}
        </p>
      ) : null}

      <Link to="/mechops/h5" className="-my-3 block w-full py-3 text-center text-xs text-zinc-500">
        {tr('返回入口', 'Back')}
      </Link>
    </div>
  );
}
