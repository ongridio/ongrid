import { useCallback, useEffect, useMemo, useState } from 'react';
import ReactMarkdown from 'react-markdown';
import { ClipboardList, Plus, RefreshCw } from 'lucide-react';
import { Button, Card, Chip, Input, Label, PageHeader, Select, Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  createInspectionPlan,
  createOrderFromInspectionRun,
  inspectionRunReport,
  listInspectionPlans,
  listInspectionRuns,
  updateInspectionPlan,
  type InspectionCheckItem,
  type InspectionPlan,
  type InspectionReport,
  type InspectionRun,
} from '@/api/mechops';
import { hasObjAct, menuCanWrite, useMechopsPermissions } from '@/store/mechopsPermissions';
import { MeTable, PageEmpty, StaleBanner, blockState, formatTime, isConflict, isInvalidArgument, errorText } from './_shared';

// ---------------------------------------------------------------------------
// T-41：巡检页（计划 / 执行 / 报告三视图）
//
// 三个视图各回答一个问题，且**不互相代替**：
//   计划  —— 配好了会不会跑？`runnable=false` 的计划必须一眼看出来，且必须
//            显示服务端给的 reason 原文（T-41 契约：不得统一成一个"配置异常"，
//            也不得因为 enabled=false 就把整行弱化到看不见 reason）。一个因
//            时钟回拨而永不触发的计划，如果界面上和"这周还没到点"长得一样，
//            那就等于不存在。
//   执行  —— 跑过几次、成没成、耗时多少。
//   报告  —— 正文。列表接口刻意不返回 report_md（一页 20 条会变成几 MB），
//            所以这里必须单独拉一次。
// ---------------------------------------------------------------------------

/** planReasonLabel turns the server's closed reason set into operator copy. */
const planReasonLabel: Record<string, [string, string]> = {
  invalid_cron: ['cron 永不触发或非法', 'Cron never fires or is invalid'],
  bad_scope: ['范围无法解析（scope_json 坏了）', 'Scope unreadable (bad scope_json)'],
  bad_check_items: ['检查项无法解析（check_items_json 坏了）', 'Check items unreadable'],
  last_scheduled_at_in_future: [
    '调度基线落在未来，不会触发（时钟回拨或手改库）',
    'Schedule baseline is in the future (clock rollback or a manual edit)',
  ],
};

// run state 的闭集是 5 值（model/mechops/inspection.go）：running 是唯一非终态，
// completed / abnormal / failed / aborted 都是终态。这里**不能**写成
// passed/failed 两态 —— abnormal 是"巡检做成了，而且发现了问题"，与"这次没做完"
// 是相反的两件事，混成一个会让巡检失败率变成"设备坏得多不多"。
const runStateLabel: Record<string, [string, string]> = {
  running: ['进行中', 'Running'],
  completed: ['已完成', 'Completed'],
  abnormal: ['发现异常', 'Abnormal'],
  failed: ['执行失败', 'Failed'],
  aborted: ['已中止', 'Aborted'],
};

const runStateTone: Record<string, 'success' | 'danger' | 'warning' | 'info' | 'default'> = {
  running: 'info',
  completed: 'success',
  // abnormal 用 warning 而不是 danger：它是巡检的正常产出，不是巡检自己出错。
  abnormal: 'warning',
  failed: 'danger',
  aborted: 'default',
};

// 单项结论 5 值。dry_run 是"演练会说将要做什么"，failed 是"这一项没做成"。
const checkResultLabel: Record<string, [string, string]> = {
  ok: ['正常', 'OK'],
  abnormal: ['异常', 'Abnormal'],
  skipped: ['跳过', 'Skipped'],
  dry_run: ['演练', 'Dry run'],
  failed: ['执行失败', 'Failed'],
};

const checkTypes: { value: string; label: [string, string] }[] = [
  { value: 'metric', label: ['指标', 'Metric'] },
  { value: 'visual', label: ['目视', 'Visual'] },
  { value: 'script', label: ['脚本', 'Script'] },
];

const blankItem: InspectionCheckItem = { code: '', title: '', type: 'metric', required: true };

/** scopeSummary renders the selectors that define a plan's device set. */
function scopeSummary(p: InspectionPlan): string {
  const s = p.scope ?? {};
  const parts: string[] = [];
  if (s.section_code) parts.push(s.section_code);
  if (s.resource_types?.length) parts.push(s.resource_types.join('/'));
  if (s.site_ids?.length) parts.push(`${s.site_ids.length} site`);
  if (s.resource_ids?.length) parts.push(`${s.resource_ids.length} asset`);
  if (s.fa_ids?.length) parts.push(`${s.fa_ids.length} FA`);
  return parts.length ? parts.join(' · ') : '—';
}

export default function MeChOpsInspection() {
  const { tr } = useI18n();
  const perm = useMechopsPermissions();
  // 两个写面在 T51-07 拆成两个键，页面上也必须跟着拆开判：
  //
  //   编计划 / 启停   → `mechops:inspection:plan`（A/S 持有；**F 刻意没有**）
  //   执行 / 补传     → `mechops:inspection:write`（S/F 持有）
  //
  // 为什么必须拆（T51-14）：拆键之前两者共用 `inspection:write`，而 F 有它 ——
  // 于是现场技师在 PC 上能看到「新建计划」「停用」。后端 T51-07 已把两条建/改
  // 路由的守卫换成 `inspection:plan`，前端若继续按 write 显示按钮，就是"按钮
  // 在那儿、点了必然 403"（T-43 花整个任务消灭的那类漂移）。
  //
  // 「编计划」用**后端下发的 can_write**（menuCanWrite）而不是前端自己写键名：
  // 巡检页的写键是 `inspection:plan` 而不是"读键把 :list 换成 :write"，这条
  // 例外只登记在后端 `menuWriteKey` 一处（设计 R-7）。前端再拼一遍就多出第二份
  // "键 → 页面"映射 —— T-43 之前 /permissions/me 与路由守卫漂移的同一个成因。
  const canPlan = menuCanWrite(perm.view, '/mechops/inspection');
  // 本页没有"建一条执行"的按钮：执行记录由调度器生成，或由现场端 H5 补传。
  // 这个键在这里只决定空态文案说不说"你这个账号可以补传"，不控制任何写按钮。
  // 执行没有对应的菜单行，所以这一条只能直接问键本身。
  const canExecute = hasObjAct(perm.view, 'mechops:inspection:write');
  // 转单建的是**工单**，所以按 orders:write 判（与服务端路由守卫一致）。
  const canWriteOrder = hasObjAct(perm.view, 'mechops:orders:write');

  const [tab, setTab] = useState('plans');
  const [plans, setPlans] = useState<InspectionPlan[]>([]);
  const [plansLoading, setPlansLoading] = useState(true);
  const [plansError, setPlansError] = useState<unknown>(null);

  const [runs, setRuns] = useState<InspectionRun[]>([]);
  const [runsLoading, setRunsLoading] = useState(false);
  const [runsError, setRunsError] = useState<unknown>(null);
  const [runPlan, setRunPlan] = useState('');
  const [runState, setRunState] = useState('');

  const [picked, setPicked] = useState<InspectionRun | null>(null);
  const [report, setReport] = useState<InspectionReport | null>(null);
  const [reportLoading, setReportLoading] = useState(false);
  const [reportError, setReportError] = useState<unknown>(null);

  const [creating, setCreating] = useState(false);
  const [busy, setBusy] = useState(false);
  const [formError, setFormError] = useState<unknown>(null);
  const [draft, setDraft] = useState({
    plan_code: '',
    name: '',
    cron_spec: '0 9 * * *',
    section_code: '',
    write_verify_enabled: false,
    items: [{ ...blankItem }] as InspectionCheckItem[],
  });

  const loadPlans = useCallback(async () => {
    setPlansLoading(true);
    try {
      const res = await listInspectionPlans();
      setPlans(res.items ?? []);
      setPlansError(null);
    } catch (err) {
      setPlansError(err);
    } finally {
      setPlansLoading(false);
    }
  }, []);

  const loadRuns = useCallback(async () => {
    setRunsLoading(true);
    try {
      const res = await listInspectionRuns({
        plan_id: runPlan || undefined,
        state: runState || undefined,
        page: 1,
        page_size: 50,
      });
      setRuns(res.items ?? []);
      setRunsError(null);
    } catch (err) {
      setRunsError(err);
    } finally {
      setRunsLoading(false);
    }
  }, [runPlan, runState]);

  useEffect(() => { void loadPlans(); }, [loadPlans]);
  useEffect(() => { void loadRuns(); }, [loadRuns]);

  // 正文单独拉：列表里没有 report_md，点开哪一条就为哪一条发一次请求。
  useEffect(() => {
    if (!picked) return;
    let cancelled = false;
    setReportLoading(true);
    setReport(null);
    setReportError(null);
    inspectionRunReport(picked.id)
      .then((r) => { if (!cancelled) setReport(r); })
      .catch((err) => { if (!cancelled) setReportError(err); })
      .finally(() => { if (!cancelled) setReportLoading(false); });
    return () => { cancelled = true; };
  }, [picked]);

  async function togglePlan(p: InspectionPlan) {
    setBusy(true);
    try {
      await updateInspectionPlan(p.id, { enabled: !p.enabled });
      await loadPlans();
    } catch (err) {
      setPlansError(err);
    } finally {
      setBusy(false);
    }
  }

  async function submitPlan() {
    const items = draft.items.filter((it) => it.code.trim() !== '');
    if (!draft.plan_code.trim() || !draft.cron_spec.trim() || !draft.section_code.trim() || items.length === 0) {
      setFormError(new Error(tr('计划号、cron、路段与至少一个检查项都不能为空', 'Plan code, cron, section and at least one check item are required')));
      return;
    }
    setBusy(true);
    setFormError(null);
    try {
      await createInspectionPlan({
        plan_code: draft.plan_code.trim(),
        name: draft.name.trim() || draft.plan_code.trim(),
        cron_spec: draft.cron_spec.trim(),
        // 只带 section_code：空选择器会被服务端 400（empty_scope），所以这里
        // 不塞一个"看起来无害"的空对象。
        scope: { section_code: draft.section_code.trim() },
        check_items: items.map((it) => ({
          code: it.code.trim(),
          title: it.title?.trim() ?? '',
          type: it.type,
          required: it.required,
        })),
        enabled: true,
        write_verify_enabled: draft.write_verify_enabled,
      });
      setCreating(false);
      setDraft({ plan_code: '', name: '', cron_spec: '0 9 * * *', section_code: '', write_verify_enabled: false, items: [{ ...blankItem }] });
      await loadPlans();
      setTab('plans');
    } catch (err) {
      setFormError(err);
    } finally {
      setBusy(false);
    }
  }

  const planOptions = useMemo(
    () => [{ value: '', label: tr('全部计划', 'All plans') }, ...plans.map((p) => ({ value: String(p.id), label: `${p.plan_code} · ${p.name}` }))],
    [plans, tr],
  );

  const planState = blockState({ error: plansError, rowCount: plans.length, loading: plansLoading });
  const runState2 = blockState({ error: runsError, rowCount: runs.length, loading: runsLoading, hasFilters: runPlan !== '' || runState !== '' });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('巡检计划', 'Inspection')}
        subtitle={tr('cron 计划按范围生成执行记录，正文在报告里单独读取', 'Cron plans produce runs; the report body is fetched on demand')}
        actions={
          <>
            <Button variant="ghost" onClick={() => { void loadPlans(); void loadRuns(); }}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            {canPlan && (
              <Button onClick={() => { setCreating(true); setTab('plans'); }}>
                <Plus size={14} className="mr-1" />{tr('新建计划', 'New plan')}
              </Button>
            )}
          </>
        }
      />

      <div className="px-6 py-4">
        <Tabs value={tab} onValueChange={(v) => setTab(String(v))}>
          <TabsList className="mb-4">
            <TabsTrigger value="plans">
              <ClipboardList size={14} />
              {tr('计划', 'Plans')}
            </TabsTrigger>
            <TabsTrigger value="runs">
              {tr('执行', 'Runs')}
            </TabsTrigger>
            <TabsTrigger value="report">
              {tr('报告', 'Report')}
            </TabsTrigger>
          </TabsList>

          <TabsContent value="plans" className="space-y-3">
            {creating && canPlan && (
              <Card className="space-y-3 p-4">
                <div className="grid gap-3 md:grid-cols-4">
                  <div>
                    <Label htmlFor="ip-code">{tr('计划号', 'Plan code')}</Label>
                    <Input id="ip-code" value={draft.plan_code} onChange={(e) => setDraft({ ...draft, plan_code: e.target.value })} />
                  </div>
                  <div>
                    <Label htmlFor="ip-name">{tr('名称', 'Name')}</Label>
                    <Input id="ip-name" value={draft.name} onChange={(e) => setDraft({ ...draft, name: e.target.value })} />
                  </div>
                  <div>
                    <Label htmlFor="ip-cron">{tr('cron（分 时 日 月 周）', 'Cron (min hour dom mon dow)')}</Label>
                    <Input id="ip-cron" value={draft.cron_spec} onChange={(e) => setDraft({ ...draft, cron_spec: e.target.value })} />
                  </div>
                  <div>
                    <Label htmlFor="ip-section">{tr('路段（范围）', 'Section (scope)')}</Label>
                    <Input id="ip-section" value={draft.section_code} onChange={(e) => setDraft({ ...draft, section_code: e.target.value })} />
                  </div>
                </div>

                <div>
                  <div className="mb-1 text-xs text-zinc-500">{tr('检查项', 'Check items')}</div>
                  <div className="space-y-2">
                    {draft.items.map((it, i) => (
                      <div key={i} className="grid items-end gap-2 md:grid-cols-[160px_1fr_140px_110px_auto]">
                        <div>
                          <Label htmlFor={`ip-item-code-${i}`}>{tr('编码', 'Code')}</Label>
                          <Input id={`ip-item-code-${i}`} value={it.code}
                            onChange={(e) => setDraft({ ...draft, items: draft.items.map((x, j) => (j === i ? { ...x, code: e.target.value } : x)) })} />
                        </div>
                        <div>
                          <Label htmlFor={`ip-item-title-${i}`}>{tr('标题', 'Title')}</Label>
                          <Input id={`ip-item-title-${i}`} value={it.title ?? ''}
                            onChange={(e) => setDraft({ ...draft, items: draft.items.map((x, j) => (j === i ? { ...x, title: e.target.value } : x)) })} />
                        </div>
                        <div>
                          <Label htmlFor={`ip-item-type-${i}`}>{tr('类型', 'Type')}</Label>
                          <Select label={tr('类型', 'Type')} value={String(it.type)}
                            onValueChange={(v) => setDraft({ ...draft, items: draft.items.map((x, j) => (j === i ? { ...x, type: v } : x)) })}
                            options={checkTypes.map((t) => ({ value: t.value, label: tr(...t.label) }))} />
                        </div>
                        <div>
                          <Label htmlFor={`ip-item-req-${i}`}>{tr('必备', 'Required')}</Label>
                          <Select label={tr('必备', 'Required')} value={it.required ? '1' : '0'}
                            onValueChange={(v) => setDraft({ ...draft, items: draft.items.map((x, j) => (j === i ? { ...x, required: v === '1' } : x)) })}
                            options={[{ value: '1', label: tr('是', 'Yes') }, { value: '0', label: tr('否', 'No') }]} />
                        </div>
                        <Button size="sm" variant="subtle"
                          onClick={() => setDraft({ ...draft, items: draft.items.length > 1 ? draft.items.filter((_, j) => j !== i) : [{ ...blankItem }] })}>
                          {tr('删除', 'Remove')}
                        </Button>
                      </div>
                    ))}
                  </div>
                  <div className="mt-2 flex items-center gap-2">
                    <Button size="sm" variant="ghost" onClick={() => setDraft({ ...draft, items: [...draft.items, { ...blankItem }] })}>
                      {tr('添加检查项', 'Add item')}
                    </Button>
                    <Select label={tr('写入校验', 'Write verify')} value={draft.write_verify_enabled ? '1' : '0'}
                      onValueChange={(v) => setDraft({ ...draft, write_verify_enabled: v === '1' })}
                      options={[
                        { value: '0', label: tr('只读校验（默认）', 'Read-only (default)') },
                        { value: '1', label: tr('允许下发写操作', 'Allow write actions') },
                      ]} />
                  </div>
                </div>

                <div className="flex items-center gap-2">
                  <Button disabled={busy} onClick={() => void submitPlan()}>{busy ? tr('提交中…', 'Submitting…') : tr('创建', 'Create')}</Button>
                  <Button variant="ghost" onClick={() => { setCreating(false); setFormError(null); }}>{tr('取消', 'Cancel')}</Button>
                  {formError != null && (
                    <span role="alert" className="text-[11px] text-red-300">
                      {isConflict(formError)
                        ? tr('计划号已存在', 'That plan code already exists')
                        : isInvalidArgument(formError) ? errorText(formError) : errorText(formError)}
                    </span>
                  )}
                </div>
              </Card>
            )}

            {planState === 'ready' && plansError ? <StaleBanner error={plansError} /> : null}
            {planState === 'ready' ? (
              <MeTable
                head={[
                  tr('计划号', 'Plan'),
                  tr('名称', 'Name'),
                  tr('cron', 'Cron'),
                  tr('范围', 'Scope'),
                  tr('启用', 'Enabled'),
                  tr('可运行', 'Runnable'),
                  tr('下次触发', 'Next fire'),
                  tr('操作', 'Actions'),
                ]}
                stickyActions
              >
                {plans.map((p) => (
                  <tr key={p.id} className="border-b border-zinc-800/40 last:border-0">
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{p.plan_code}</td>
                    <td className="max-w-[200px] truncate px-3 py-2 text-zinc-200">{p.name}</td>
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-400">{p.cron_spec}</td>
                    <td className="max-w-[180px] truncate px-3 py-2 text-[11px] text-zinc-400" title={scopeSummary(p)}>{scopeSummary(p)}</td>
                    <td className="px-3 py-2">
                      <Chip dense tone={p.enabled ? 'success' : 'default'}>{p.enabled ? tr('启用', 'On') : tr('停用', 'Off')}</Chip>
                    </td>
                    <td className="px-3 py-2">
                      {/* reason 必须原样出现在这里（T-41 契约）。它不得被
                          enabled=false 的弱化吃掉：停用与"配好了但永不触发"是
                          两件事，后者即使启用了也不会跑。 */}
                      {p.runnable ? (
                        <span className="text-[11px] text-emerald-400">{tr('会触发', 'Will fire')}</span>
                      ) : (
                        <span className="flex flex-col gap-0.5">
                          <Chip dense tone="danger">{tr('不会触发', 'Will not fire')}</Chip>
                          <span className="text-[11px] text-red-300">
                            {tr(...(planReasonLabel[p.reason ?? ''] ?? [p.reason ?? '未知原因', p.reason ?? 'Unknown reason']))}
                          </span>
                          <span className="font-mono text-[10px] text-zinc-500">{p.reason}</span>
                        </span>
                      )}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">{formatTime(p.next_fire_at)}</td>
                    <td className="whitespace-nowrap px-3 py-2 sticky right-0">
                      {canPlan ? (
                        <Button size="sm" variant="subtle" disabled={busy} onClick={() => void togglePlan(p)}>
                          {p.enabled ? tr('停用', 'Disable') : tr('启用', 'Enable')}
                        </Button>
                      ) : (
                        <span className="text-[11px] text-zinc-600">{tr('只读', 'Read-only')}</span>
                      )}
                    </td>
                  </tr>
                ))}
              </MeTable>
            ) : planState === 'loading' ? null : (
              <PageEmpty
                reason={planState}
                error={plansError}
                title={planState === 'empty' ? tr('还没有巡检计划', 'No inspection plans yet') : undefined}
                hint={planState === 'empty'
                  ? tr('建一份 cron 计划，调度器会按范围生成执行记录', 'Create a cron plan and the scheduler produces runs for its scope')
                  : undefined}
                action={planState === 'empty' && canPlan
                  ? <Button onClick={() => setCreating(true)}>{tr('新建计划', 'New plan')}</Button>
                  : planState === 'error' || planState === 'forbidden'
                    ? <Button onClick={() => void loadPlans()}>{tr('重试', 'Retry')}</Button>
                    : undefined}
              />
            )}
          </TabsContent>

          <TabsContent value="runs" className="space-y-3">
            <div className="flex flex-wrap items-center gap-2">
              <Select label={tr('计划', 'Plan')} value={runPlan} onValueChange={setRunPlan} options={planOptions} className="w-56" />
              <Select label={tr('状态', 'State')} value={runState} onValueChange={setRunState} className="w-40"
                options={[
                  { value: '', label: tr('全部状态', 'All states') },
                  { value: 'running', label: tr('进行中', 'Running') },
                  { value: 'passed', label: tr('通过', 'Passed') },
                  { value: 'failed', label: tr('有异常', 'Failed') },
                  { value: 'aborted', label: tr('中止', 'Aborted') },
                ]} />
            </div>

            {runState2 === 'ready' && runsError ? <StaleBanner error={runsError} /> : null}
            {runState2 === 'ready' ? (
              <MeTable
                head={[
                  tr('执行号', 'Run'),
                  tr('计划', 'Plan'),
                  tr('状态', 'State'),
                  tr('来源', 'Source'),
                  tr('结果', 'Results'),
                  tr('开始', 'Started'),
                  tr('耗时', 'Duration'),
                  tr('操作', 'Actions'),
                ]}
                stickyActions
              >
                {runs.map((r) => {
                  const bad = (r.results ?? []).filter((x) => x.state === 'abnormal').length;
                  return (
                    <tr key={r.id} className="border-b border-zinc-800/40 last:border-0 hover:bg-zinc-800/30">
                      <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{r.run_code}</td>
                      <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-400">{r.plan_code || `#${r.plan_id}`}</td>
                      <td className="px-3 py-2">
                        <Chip dense tone={runStateTone[r.state] ?? 'default'}>
                          {tr(...(runStateLabel[r.state] ?? [r.state, r.state]))}
                        </Chip>
                        {r.dry_run && <span className="ml-1 text-[10px] text-zinc-500">{tr('只读', 'dry-run')}</span>}
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-400">{r.source}</td>
                      <td className="whitespace-nowrap px-3 py-2 text-[11px]">
                        <span className={bad > 0 ? 'text-red-300' : 'text-zinc-400'}>
                          {tr(`异常 ${bad} / 共 ${(r.results ?? []).length}`, `${bad} abnormal of ${(r.results ?? []).length}`)}
                        </span>
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">{formatTime(r.started_at)}</td>
                      <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">
                        {r.duration_seconds != null ? `${r.duration_seconds}s` : '—'}
                      </td>
                      <td className="whitespace-nowrap px-3 py-2 sticky right-0">
                        <Button size="sm" variant="subtle" onClick={() => { setPicked(r); setTab('report'); }}>
                          {tr('看报告', 'View report')}
                        </Button>
                      </td>
                    </tr>
                  );
                })}
              </MeTable>
            ) : runState2 === 'loading' ? null : (
              <PageEmpty
                reason={runState2}
                error={runsError}
                title={runState2 === 'empty' ? tr('还没有执行记录', 'No runs yet') : undefined}
                hint={runState2 === 'empty'
                  // 空态文案按**执行键**分叉：没有 inspection:write 的账号看到
                  // "去现场端补传"只会白跑一趟 —— 补传接口同样要他手里的键。
                  ? (canExecute
                    ? tr('计划到点后由调度器生成；也可在 H5 现场端补传',
                      'The scheduler creates runs when a plan is due; the field H5 can also submit them')
                    : tr('计划到点后由调度器生成。当前账号没有「执行」权限（inspection:write），需要手工补录时请找有权限的同事或走现场端。',
                      'The scheduler creates runs when a plan is due. Your account has no execution grant (inspection:write); ask a permitted colleague or use the field app to submit one.'))
                  : runState2 === 'no-result' ? tr('清除筛选条件后重试', 'Clear the filters and retry') : undefined}
                action={runState2 === 'no-result'
                  ? <Button onClick={() => { setRunPlan(''); setRunState(''); }}>{tr('清除筛选', 'Clear filters')}</Button>
                  : runState2 === 'error' || runState2 === 'forbidden'
                    ? <Button onClick={() => void loadRuns()}>{tr('重试', 'Retry')}</Button>
                    : undefined}
              />
            )}
          </TabsContent>

          <TabsContent value="report" className="space-y-3">
            {!picked ? (
              <PageEmpty
                reason="empty"
                title={tr('还没有选择执行记录', 'No run selected')}
                hint={tr('到「执行」里点一条记录的「看报告」', 'Pick a run under Runs and choose View report')}
                action={<Button onClick={() => setTab('runs')}>{tr('去执行列表', 'Go to runs')}</Button>}
              />
            ) : (
              <Card className="space-y-3 p-4">
                <div className="flex flex-wrap items-center gap-2 text-xs text-zinc-400">
                  <span className="font-mono text-zinc-200">{picked.run_code}</span>
                  <span>{picked.plan_code || `#${picked.plan_id}`}</span>
                  <Chip dense tone={runStateTone[picked.state] ?? 'default'}>
                    {tr(...(runStateLabel[picked.state] ?? [picked.state, picked.state]))}
                  </Chip>
                  <span className="text-zinc-500">{formatTime(picked.started_at)}</span>
                </div>

                <FailedItems results={picked.results ?? []} />
                <TransferPanel run={picked} canWrite={canWriteOrder} />

                {reportLoading ? (
                  <div className="text-xs text-zinc-500">{tr('正在读取正文…', 'Loading the report…')}</div>
                ) : reportError != null ? (
                  <div role="alert" className="space-y-1">
                    <div className="text-xs text-red-300">{tr('正文读取失败', 'Failed to load the report')}</div>
                    <Button size="sm" variant="ghost" onClick={() => setPicked({ ...picked })}>{tr('重试', 'Retry')}</Button>
                  </div>
                ) : report ? (
                  <div className="og-report-markdown text-xs text-zinc-300">
                    <ReactMarkdown>{report.report_md || tr('（本次执行没有正文）', '(this run has no report body)')}</ReactMarkdown>
                  </div>
                ) : null}
              </Card>
            )}
          </TabsContent>
        </Tabs>
      </div>
    </div>
  );
}

/**
 * FailedItems lists the checks that came back abnormal.
 *
 * 这里刻意**没有**"一键转单"按钮：转单要带 `inspection_run_id` 才追得回来源，
 * 而那个端点（T-35）本期后端还没落地。塞一个调 POST /orders 的按钮能把单建出来，
 * 但单子上没有任何指向这次巡检的痕迹 —— 那是"看起来完成了、实际断了溯源"，
 * 比没有按钮更糟。
 */
function FailedItems({ results }: { results: InspectionRun['results'] }) {
  const { tr } = useI18n();
  const bad = (results ?? []).filter((r) => r.state === 'abnormal');
  if (bad.length === 0) return null;
  return (
    <div className="rounded border border-red-500/30 bg-red-500/10 px-2 py-1.5">
      <div className="mb-1 text-[11px] text-red-200">{tr(`失败项 ${bad.length} 个`, `${bad.length} failed item(s)`)}</div>
      <ul className="space-y-0.5 text-[11px] text-zinc-300">
        {bad.map((r) => (
          <li key={r.code} className="flex gap-2">
            <span className="w-28 shrink-0 font-mono text-zinc-400">{r.code}</span>
            <span className="w-16 shrink-0">{tr(...(checkResultLabel[r.state] ?? [r.state, r.state]))}</span>
            <span className="min-w-0 break-words">{r.detail || tr('无说明', 'No detail')}</span>
          </li>
        ))}
      </ul>
      <div className="mt-1 text-[10px] text-zinc-500">
        {tr('转单需要指定故障设备（工单的 dom / 路段由设备推导），在下方选择',
          'Transfer needs the faulty device: the order dom and section come from it')}
      </div>
    </div>
  );
}

/**
 * TransferPanel turns the run's abnormal items into a work order (T-35).
 *
 * 两个必须解释清楚的约束，都直接来自服务端：
 *   - **必须给设备**。巡检项说的是"查什么"，不是"查了谁"；工单的 dom / 路段
 *     由设备推导，没有设备建不出合法的单。
 *   - **一次巡检最多一张单**。重复点击返回既有单（replayed=true），所以这里
 *     不把"已存在"做成错误，而是直说"这张单已经建过了"。
 */
function TransferPanel({ run, canWrite }: { run: InspectionRun; canWrite: boolean }) {
  const { tr } = useI18n();
  const [resourceID, setResourceID] = useState('');
  const [level, setLevel] = useState('P3');
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const [done, setDone] = useState<{ order_no: string; replayed: boolean } | null>(null);

  const abnormal = (run.results ?? []).filter((r) => r.state === 'abnormal');
  if (abnormal.length === 0) return null;

  async function submit() {
    const id = Number(resourceID);
    if (!Number.isFinite(id) || id <= 0) {
      setErr(new Error(tr('请填写故障设备的资产 ID', 'Enter the faulty asset id')));
      return;
    }
    setBusy(true);
    setErr(null);
    try {
      const res = await createOrderFromInspectionRun(run.id, {
        resource_id: id,
        level_code: level,
        check_codes: abnormal.map((r) => r.code),
      });
      setDone({ order_no: res.order.order_no, replayed: res.replayed });
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  }

  if (!canWrite) {
    return (
      <div className="text-[11px] text-zinc-500">
        {tr('当前账号没有建单权限（需要 mechops:orders:write），可把失败项转给有权限的同事',
          'No permission to create work orders (mechops:orders:write is required)')}
      </div>
    );
  }

  if (done) {
    return (
      <div className="rounded border border-emerald-500/30 bg-emerald-500/10 px-2 py-1.5 text-[11px] text-emerald-200">
        {done.replayed
          ? tr(`这次巡检已经有工单了：${done.order_no}（未重复建单）`, `This run already has ${done.order_no}; nothing was created twice`)
          : tr(`已转单：${done.order_no}`, `Work order created: ${done.order_no}`)}
      </div>
    );
  }

  return (
    <div className="space-y-2 rounded border border-zinc-800/60 bg-zinc-900/40 px-2 py-2">
      <div className="text-[11px] text-zinc-400">
        {tr(`把 ${abnormal.length} 个异常项转成一张工单`, `Transfer ${abnormal.length} abnormal item(s) into one work order`)}
      </div>
      <div className="flex flex-wrap items-end gap-2">
        <div className="w-40">
          <Label htmlFor="transfer-resource">{tr('故障设备 ID', 'Faulty asset id')}</Label>
          <Input id="transfer-resource" type="number" min={1} value={resourceID}
            onChange={(e) => setResourceID(e.target.value)} />
        </div>
        <Select label={tr('级别', 'Priority')} value={level} onValueChange={setLevel} className="w-28"
          options={[
            { value: 'P1', label: 'P1' }, { value: 'P2', label: 'P2' },
            { value: 'P3', label: 'P3' }, { value: 'P4', label: 'P4' },
          ]} />
        <Button size="sm" disabled={busy} onClick={() => void submit()}>
          {busy ? tr('提交中…', 'Submitting…') : tr('转单', 'Create work order')}
        </Button>
      </div>
      {err != null && (
        <div role="alert" className="text-[11px] text-red-300">
          {isConflict(err)
            ? tr('这次巡检没有可转的异常项（或还有一张在途单）', 'Nothing to transfer, or the run still has an open order')
            : isInvalidArgument(err) ? errorText(err) : errorText(err)}
        </div>
      )}
    </div>
  );
}
