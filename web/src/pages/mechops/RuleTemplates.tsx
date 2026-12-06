// RuleTemplates — /mechops/rules, the alert rule template console.
//
// The alert centre (/mechops/alerts) can only act on alerts that already fire.
// Until this page existed there was no surface at all for the rules that
// produce them: everything below `mechops_rule_templates` was reachable only
// through the API. The page therefore owns the whole lifecycle of one template:
//
//   list → create/edit → preview (compile) → dispatch (write alert_rules) → delete
//
// Contract notes that shaped the code (verified against the manager, not
// guessed):
//
//   * GET /rule-templates filters on resource_type and level_code only — there
//     is no `q` and no `enabled` parameter. The keyword and enabled filters are
//     therefore applied in the browser over the fetched page, and the page asks
//     for one large page (PAGE_SIZE) instead of pretending to paginate.
//   * POST /rule-templates/{id}/preview needs a stored id, so an unsaved
//     template cannot be previewed. The form says so instead of inventing a
//     client-side compiler.
//   * DELETE disables the mirror alert_rules row and then soft-deletes the
//     template (alert_uc.go DeleteRuleTemplate), so the confirmation explains
//     that the rule row survives, switched off: it neither disappears nor keeps
//     firing.
import { useCallback, useEffect, useMemo, useState } from 'react';
import { Eye, MoreHorizontal, Pencil, Plus, RefreshCw, Send, Trash2, X } from 'lucide-react';
import { Button, PageHeader, SearchInput, Select } from '@/components/ui';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/DropdownMenu';
import { useDialogs } from '@/components/ui/useDialogs';
import { useI18n } from '@/i18n/locale';
import {
  createRuleTemplate, deleteRuleTemplate, instantiateRuleTemplate, listAlertLevels,
  listResourceTypes, listRuleTemplates, previewRuleTemplate, updateRuleTemplate,
  RESOURCE_TYPE_LABELS,
  type AlertLevel, type CompiledRule, type ResourceType, type RuleTemplate,
} from '@/api/mechops';
import {
  InTableEmpty, LevelChip, MeTable, PageEmpty, StaleBanner, blockState, errorText,
  isConflict, isForbidden, isInvalidArgument,
} from './_shared';
import { RuleTemplateForm } from './RuleTemplateForm';
import { RuleTemplatePreview } from './RuleTemplatePreview';
import {
  bodyFromDraft, draftFromTemplate, emptyDraft, previewBodyFromDraft, validateDraft,
  type EditorMode, type RuleTemplateDraft,
} from './ruleTemplateDraft';

/**
 * PAGE_SIZE is one page, not a page size: the endpoint has no keyword or
 * enabled filter, so client-side filtering only sees what was fetched. 200
 * covers every realistic catalog (the migration seeds a few dozen) and the
 * count line warns when the table is truncated.
 */
const PAGE_SIZE = 200;

/** EnabledFilter is the tri-state of the client-side enabled filter. */
type EnabledFilter = '' | 'on' | 'off';

/** Notice is the outcome banner shown above the table. */
type Notice = { tone: 'ok' | 'warn'; text: string };

/** PreviewState is one preview attempt: the body it used and what came back. */
type PreviewState = {
  id: number;
  body: Partial<RuleTemplate>;
  compiled: CompiledRule | null;
  error: unknown;
};

/** ruleKeyOf renders the deterministic rule key a template code compiles to. */
function ruleKeyOf(templateCode: string): string {
  return `mechops_${templateCode}`;
}

/** actionError explains a mutation failure; a 409 becomes a readable sentence. */
function actionError(err: unknown, tr: (zh: string, en: string) => string): string {
  if (isConflict(err)) {
    return tr('该模板码已存在，或与已下发的规则冲突', 'That template code already exists, or conflicts with a dispatched rule');
  }
  return errorText(err);
}

export default function MeChopsRuleTemplates() {
  const { tr } = useI18n();
  const { confirmAction, dialog } = useDialogs();

  const [rows, setRows] = useState<RuleTemplate[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const [resourceTypes, setResourceTypes] = useState<ResourceType[]>([]);
  const [levels, setLevels] = useState<AlertLevel[]>([]);

  const [type, setType] = useState('');
  const [level, setLevel] = useState('');
  const [keyword, setKeyword] = useState('');
  const [enabledFilter, setEnabledFilter] = useState<EnabledFilter>('');

  const [mode, setMode] = useState<EditorMode | null>(null);
  const [editId, setEditId] = useState<number | null>(null);
  // editDispatched records whether the template being edited already has an
  // alert_rules row. Saving only writes the template, so the operator has to be
  // told that the dispatched rule still runs the previous compile.
  const [editDispatched, setEditDispatched] = useState(false);
  const [draft, setDraft] = useState<RuleTemplateDraft>(emptyDraft());
  const [formError, setFormError] = useState('');
  const [busy, setBusy] = useState(false);

  const [preview, setPreview] = useState<PreviewState | null>(null);

  const [notice, setNotice] = useState<Notice | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const page = await listRuleTemplates({
        page: 1,
        page_size: PAGE_SIZE,
        // The manager reads exactly these two query names
        // (handler_alert_order.go listRuleTemplates); there is no keyword or
        // enabled parameter to send.
        resource_type: type || undefined,
        level_code: level || undefined,
      });
      setRows(page.items ?? []);
      setTotal(page.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [type, level]);

  useEffect(() => { void load(); }, [load]);

  // The two catalogs feed the type and level pickers. A failed fetch degrades to
  // the fixed P1..P4 fallback and a free-text "not set" type instead of taking
  // the page down — the editor must stay usable during a partial outage.
  useEffect(() => {
    void listResourceTypes({ page_size: 50 })
      .then((page) => setResourceTypes(page.items ?? []))
      .catch(() => setResourceTypes([]));
    void listAlertLevels()
      .then((page) => setLevels(page.items ?? []))
      .catch(() => setLevels([]));
  }, []);

  const issues = useMemo(() => (mode ? validateDraft(draft, mode) : {}), [draft, mode]);

  /**
   * visible applies the two filters the API cannot express. Both run over the
   * single fetched page, which is why the count line above the table spells out
   * how many rows were loaded.
   */
  const visible = useMemo(() => {
    const needle = keyword.trim().toLowerCase();
    return rows.filter((row) => {
      if (enabledFilter === 'on' && !row.enabled) return false;
      if (enabledFilter === 'off' && row.enabled) return false;
      if (needle === '') return true;
      return `${row.template_code} ${row.name_zh} ${row.name_en} ${row.metric_name}`
        .toLowerCase()
        .includes(needle);
    });
  }, [rows, keyword, enabledFilter]);

  const narrowed = type !== '' || level !== '' || keyword.trim() !== '' || enabledFilter !== '';
  const listState = blockState({ error, rowCount: visible.length, loading, hasFilters: narrowed });

  const typeOptions = useMemo(() => [
    { value: '', label: tr('全部资源类型', 'All resource types') },
    ...resourceTypes.map((t) => ({ value: t.name, label: tr(t.display_name_zh, t.display_name_en) })),
  ], [resourceTypes, tr]);

  const levelOptions = useMemo(() => [
    { value: '', label: tr('全部级别', 'All levels') },
    ...(levels.length > 0
      ? levels.map((l) => ({ value: l.level_code, label: `${l.level_code} ${tr(l.name_zh, l.name_en)}` }))
      : ['P1', 'P2', 'P3', 'P4'].map((code) => ({ value: code, label: code }))),
  ], [levels, tr]);

  function clearFilters() {
    setType('');
    setLevel('');
    setKeyword('');
    setEnabledFilter('');
  }

  function resetPreview() {
    setPreview(null);
  }

  function openCreate() {
    setMode('create');
    setEditId(null);
    setEditDispatched(false);
    setDraft(emptyDraft());
    setFormError('');
    setNotice(null);
    resetPreview();
  }

  function openEdit(row: RuleTemplate) {
    const dispatched = row.generated_rule_id !== undefined && row.generated_rule_id !== null;
    setMode('update');
    setEditId(row.id);
    setEditDispatched(dispatched);
    setDraft(draftFromTemplate(row));
    setFormError('');
    setNotice(null);
    resetPreview();
  }

  function closeForm() {
    setMode(null);
    setEditId(null);
    setEditDispatched(false);
    setFormError('');
    resetPreview();
  }

  async function submitForm() {
    if (!mode) return;
    setBusy(true);
    setFormError('');
    try {
      const body = bodyFromDraft(draft, mode);
      if (mode === 'update' && editId !== null) {
        await updateRuleTemplate(editId, body);
        // A dispatched template does not push its edits into alert_rules:
        // instantiate is a separate call, and UpdateRuleTemplate only
        // auto-instantiates a template that has never been dispatched. So the
        // save is successful AND the live rule is now stale — say both.
        setNotice(editDispatched
          ? {
            tone: 'warn',
            text: tr(
              `规则已修改，但已下发的告警规则 ${ruleKeyOf(draft.template_code)} 仍在跑旧的编译结果：请重新下发才会生效。`,
              `Rule updated, but the dispatched alert rule ${ruleKeyOf(draft.template_code)} still runs the previous compile — dispatch it again to apply the change.`,
            ),
          }
          : {
            tone: 'ok',
            text: tr('规则模板已保存；该模板尚未下发，可以先预览编译结果再下发。',
              'Template saved. It has never been dispatched, so preview the compiled rule before dispatching it.'),
          });
        await load();
        closeForm();
      } else {
        await createRuleTemplate(body);
        await load();
        closeForm();
        setNotice({
          tone: 'ok',
          text: tr(
            '规则模板已创建并默认启用；在列表行的「更多操作」里可以预览编译结果，也可以下发成告警规则。',
            'Template created and enabled. The row menu can preview the compiled rule and dispatch it.',
          ),
        });
      }
    } catch (err) {
      // 400 and 403 are deterministic: the server already said what is wrong, so
      // quote it instead of a generic "save failed" line.
      setFormError(isInvalidArgument(err) || isForbidden(err) ? errorText(err) : actionError(err, tr));
    } finally {
      setBusy(false);
    }
  }

  /**
   * runPreview compiles one stored template. It needs a persisted id —
   * POST /rule-templates/{id}/preview loads the base row first — which is why an
   * unsaved draft cannot be previewed.
   *
   * The previous success is dropped before the request goes out: keeping a
   * compiled block on screen while a different body is being compiled would
   * show PromQL that no longer matches the form.
   */
  async function runPreview(id: number, body: Partial<RuleTemplate>) {
    setPreview({ id, body, compiled: null, error: null });
    setBusy(true);
    try {
      const compiled = await previewRuleTemplate(id, body);
      setPreview({ id, body, compiled, error: null });
    } catch (err) {
      setPreview({ id, body, compiled: null, error: err });
    } finally {
      setBusy(false);
    }
  }

  async function dispatch(row: RuleTemplate) {
    const approved = await confirmAction(tr(
      `确认下发模板「${row.name_zh || row.template_code}」？\n会在告警规则中创建或更新 ${ruleKeyOf(row.template_code)} 这一条真实规则，本域评测器将按它产生告警。`,
      `Dispatch "${row.name_en || row.template_code}"?\nThis creates or updates the real alert rule ${ruleKeyOf(row.template_code)}; this domain's evaluator will raise alerts from it.`,
    ));
    if (!approved) return;
    setBusy(true);
    try {
      const result = await instantiateRuleTemplate(row.id);
      setNotice({
        tone: 'ok',
        text: result.created
          ? tr(`已下发：新建告警规则 ${result.rule_key}`, `Dispatched: created alert rule ${result.rule_key}`)
          : tr(`已下发：更新既有告警规则 ${result.rule_key}`, `Dispatched: updated the existing alert rule ${result.rule_key}`),
      });
      await load();
    } catch (err) {
      // An illegal expression comes back as 400 with the manager's own sentence;
      // surface it verbatim and offer no retry that cannot succeed.
      setNotice({ tone: 'warn', text: isInvalidArgument(err) ? errorText(err) : actionError(err, tr) });
    } finally {
      setBusy(false);
    }
  }

  /**
   * remove deletes the template. The manager disables the mirror alert_rules row
   * first and then soft-deletes the template, so the confirmation states what
   * actually happens: the rule row stays in the catalog, switched off and no
   * longer evaluated. It is not a cascade, and no enabled rule is orphaned.
   */
  async function remove(row: RuleTemplate) {
    const dispatched = row.generated_rule_id !== undefined && row.generated_rule_id !== null;
    const approved = await confirmAction(dispatched
      ? tr(
        `确认删除模板「${row.name_zh || row.template_code}」？\n该模板已下发过规则：删除会先把 ${ruleKeyOf(row.template_code)} 置为停用（规则行保留在告警规则里，不再参与评测），然后删除模板本身。`,
        `Delete "${row.name_en || row.template_code}"?\nIts rule was already dispatched: deletion first disables ${ruleKeyOf(row.template_code)} (the rule row stays in the catalog, switched off and no longer evaluated) and then removes the template.`,
      )
      : tr(
        `确认删除模板「${row.name_zh || row.template_code}」？\n该模板尚未下发，删除后不会留下任何告警规则。`,
        `Delete "${row.name_en || row.template_code}"?\nIt was never dispatched, so no alert rule is left behind.`,
      ));
    if (!approved) return;
    setBusy(true);
    try {
      await deleteRuleTemplate(row.id);
      setNotice({ tone: 'ok', text: tr('规则模板已删除', 'Rule template deleted') });
      await load();
    } catch (err) {
      setNotice({ tone: 'warn', text: actionError(err, tr) });
    } finally {
      setBusy(false);
    }
  }

  const previewTargetId = mode === 'update' ? editId : null;
  const previewBlockedReason = tr(
    '新建的模板还没有 ID，保存后才能调用编译预览',
    'An unsaved template has no id yet; save it first to compile a preview',
  );

  const head = [
    tr('模板码', 'Code'),
    tr('名称', 'Name'),
    // 「类型」/「Type」 matches the other mechops tables (Resources, Collect,
    // Diagnosis) and Overview's 资源类型/Type pair, so this header is a
    // consistency fix as much as a width one — the column's width is driven by
    // the type name in the cell, not by these four words.
    tr('资源类型', 'Type'),
    tr('级别', 'Level'),
    tr('指标', 'Metric'),
    tr('表达式', 'Expression'),
    tr('启用', 'Enabled'),
    tr('是否已下发', 'Dispatched'),
    tr('操作', 'Actions'),
  ];

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('告警规则', 'Alert rules')}
        subtitle={tr(
          '告警模板是告警的来源：编辑表达式、预览编译结果，再下发成真实规则',
          'Templates are where alerts come from: edit the expression, preview the compiled rule, then dispatch it',
        )}
        actions={
          <>
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button variant="primary" onClick={openCreate}>
              <Plus size={14} className="mr-1" />{tr('新建规则模板', 'New rule template')}
            </Button>
          </>
        }
        extra={
          <div className="flex flex-wrap items-center gap-2">
            <Select
              value={type}
              onValueChange={setType}
              options={typeOptions}
              className="w-48"
              // The editor's own resource_type picker is also called 资源类型;
              // naming the two filters after what they do keeps the accessible
              // names unique instead of leaving two identical comboboxes.
              aria-label={tr('按资源类型筛选', 'Filter by resource type')}
            />
            <Select
              value={level}
              onValueChange={setLevel}
              options={levelOptions}
              className="w-36"
              aria-label={tr('按级别筛选', 'Filter by level')}
            />
            <Select
              value={enabledFilter}
              onValueChange={(value) => setEnabledFilter(value === 'on' || value === 'off' ? value : '')}
              options={[
                { value: '', label: tr('全部启用状态', 'All states') },
                { value: 'on', label: tr('仅启用', 'Enabled only') },
                { value: 'off', label: tr('仅停用', 'Disabled only') },
              ]}
              className="w-36"
              aria-label={tr('启用状态', 'Enabled state')}
            />
            <SearchInput
              value={keyword}
              onChange={setKeyword}
              label={tr('搜索模板码 / 名称 / 指标', 'Search code, name or metric')}
            />
            {narrowed ? (
              <Button variant="ghost" size="sm" onClick={clearFilters}>
                <X size={13} className="mr-1" />{tr('清除筛选', 'Clear filters')}
              </Button>
            ) : null}
          </div>
        }
      />

      <div className="space-y-3 px-6 py-4">
        {listState === 'ready' && error ? <StaleBanner error={error} /> : null}

        {notice ? (
          <div
            role="status"
            className={notice.tone === 'ok'
              ? 'rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200'
              : 'rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200'}
          >
            <span className="break-words">{notice.text}</span>
          </div>
        ) : null}

        {mode ? (
          <RuleTemplateForm
            mode={mode}
            draft={draft}
            setDraft={setDraft}
            issues={issues}
            resourceTypes={resourceTypes}
            levels={levels}
            formError={formError}
            busy={busy}
            canPreview={previewTargetId !== null}
            previewBlockedReason={previewBlockedReason}
            onSubmit={() => void submitForm()}
            onPreview={() => {
              if (previewTargetId !== null) void runPreview(previewTargetId, previewBodyFromDraft(draft));
            }}
            onCancel={closeForm}
          />
        ) : null}

        {preview ? (
          <RuleTemplatePreview
            compiled={preview.compiled}
            error={preview.error}
            busy={busy}
            onRetry={() => void runPreview(preview.id, preview.body)}
            onClose={resetPreview}
          />
        ) : null}

        {listState === 'ready' || (listState === 'no-result' && rows.length > 0) ? (
          <>
            <p className="text-[11px] text-zinc-600">
              {tr(
                `共 ${total} 条模板，本页加载 ${rows.length} 条；关键字与启用状态在已加载的记录内过滤。`,
                `${total} templates; ${rows.length} loaded. The keyword and enabled filters run over the loaded rows.`,
              )}
              {total > rows.length
                ? tr('（超出上限的记录未加载）', ' (Rows past the fetch cap are not loaded)')
                : ''}
            </p>
            <MeTable stickyActions head={head}>
              {visible.length === 0 ? (
                <InTableEmpty
                  reason={narrowed ? 'no-result' : 'empty'}
                  error={error}
                  title={narrowed ? tr('筛选无结果', 'No matches') : undefined}
                  hint={narrowed ? tr('清除筛选条件后重试', 'Clear the filters and retry') : undefined}
                />
              ) : visible.map((row) => {
                const typePair = RESOURCE_TYPE_LABELS[row.resource_type];
                const dispatched = row.generated_rule_id !== undefined && row.generated_rule_id !== null;
                return (
                  <tr key={row.id} className="border-b border-zinc-800/40 last:border-0">
                    {/* Long free text lives in a `block max-w-* truncate` div,
                        not on the <td>: an auto-layout table computes a column's
                        min-content width from the cell content and ignores a
                        max-width on the cell itself, so `td.max-w-[200px]`
                        still let the expression column claim 280px and pushed
                        「是否已下发」 behind the sticky action column at 1280.
                        The truncating div bounds the cell for real. */}
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">
                      <div className="max-w-[116px] truncate 2xl:max-w-[200px]" title={row.template_code}>{row.template_code}</div>
                    </td>
                    <td className="px-3 py-2 text-zinc-200">
                      <div className="max-w-[88px] truncate 2xl:max-w-[260px]" title={row.name_zh || row.template_code}>
                        {row.name_zh || row.template_code}
                      </div>
                      {row.name_en ? (
                        <div className="max-w-[88px] truncate text-[11px] text-zinc-500 2xl:max-w-[260px]" title={row.name_en}>{row.name_en}</div>
                      ) : null}
                    </td>
                    <td className="px-3 py-2 text-zinc-300">
                      {/* The type name is the widest untruncated text column in
                          English ("Tunnel device" vs 隧道机电) and it was what
                          pushed the table past 998px at 1280. Capped like the
                          other free-text columns, whole value on hover. */}
                      <div
                        className="max-w-[96px] truncate 2xl:max-w-[180px]"
                        title={typePair ? tr(typePair[0], typePair[1]) : (row.resource_type || '')}
                      >
                        {typePair ? tr(typePair[0], typePair[1]) : (row.resource_type || '—')}
                      </div>
                    </td>
                    {/* Compact chip: the code plus its colour, full label on hover. */}
                    <td className="whitespace-nowrap px-3 py-2"><LevelChip level={row.level_code} compact /></td>
                    <td className="px-3 py-2 font-mono text-[11px] text-zinc-400">
                      <div className="max-w-[76px] truncate 2xl:max-w-[160px]" title={row.metric_name}>{row.metric_name || '—'}</div>
                    </td>
                    {/* The expression is the one column an operator must be able
                        to read in full, so it truncates with the whole value on
                        hover rather than widening the table. */}
                    <td className="px-3 py-2 font-mono text-[11px] text-zinc-300">
                      <div className="max-w-[112px] truncate 2xl:max-w-[320px]" title={row.expr_template}>{row.expr_template}</div>
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs">
                      <span className={row.enabled ? 'text-emerald-300' : 'text-zinc-500'}>
                        {row.enabled ? tr('已启用', 'Enabled') : tr('已停用', 'Disabled')}
                      </span>
                    </td>
                    <td className="px-3 py-2 text-xs">
                      {dispatched ? (
                        // The rule key is derived (Compile: "mechops_" + code) and
                        // repeats the code column verbatim, so it lives in the
                        // title instead of eating 100px of a 9-column table. The
                        // badge alone answers the question the column asks.
                        <span
                          className="whitespace-nowrap text-emerald-300"
                          title={tr(`已下发为告警规则 ${ruleKeyOf(row.template_code)}`, `Dispatched as alert rule ${ruleKeyOf(row.template_code)}`)}
                        >
                          {tr('已下发', 'Dispatched')}
                        </span>
                      ) : (
                        <span className="whitespace-nowrap text-zinc-500">{tr('未下发', 'Not dispatched')}</span>
                      )}
                    </td>
                    {/* Four inline icon buttons made this column 184px wide, and
                        a 9-column dense table then could not fit the 998px the
                        content area has at 1280: 「启用」 and 「是否已下发」 slid
                        behind the sticky action column. The design language's
                        remedy for exactly this is to fold the buttons into one
                        menu ("按钮过多时收进公共下拉菜单，不扩大操作列挤压信息列"),
                        which drops the column to ~57px and keeps every column
                        visible from 1280 up. */}
                    <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-2 py-2 text-left">
                      <DropdownMenu>
                        <DropdownMenuTrigger
                          render={<Button size="sm" variant="ghost" />}
                          aria-label={tr('更多操作', 'More actions')}
                        >
                          <MoreHorizontal size={14} />
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end" className="w-56">
                          <DropdownMenuItem
                            className="flex w-full items-center gap-2 px-3 py-2 text-left hover:bg-zinc-800"
                            onClick={() => openEdit(row)}
                          >
                            <Pencil size={13} className="shrink-0 text-zinc-400" />
                            <span className="text-xs text-zinc-100">{tr('编辑模板', 'Edit template')}</span>
                          </DropdownMenuItem>
                          <DropdownMenuItem
                            className="flex w-full items-center gap-2 px-3 py-2 text-left hover:bg-zinc-800"
                            disabled={busy}
                            // Empty merge body: compile the row exactly as stored.
                            onClick={() => void runPreview(row.id, {})}
                          >
                            <Eye size={13} className="shrink-0 text-zinc-400" />
                            <span className="text-xs text-zinc-100">{tr('预览编译结果', 'Preview compiled rule')}</span>
                          </DropdownMenuItem>
                          <DropdownMenuItem
                            className="flex w-full items-center gap-2 px-3 py-2 text-left hover:bg-zinc-800"
                            disabled={busy}
                            onClick={() => void dispatch(row)}
                          >
                            <Send size={13} className="shrink-0 text-zinc-400" />
                            <span className="text-xs text-zinc-100">{tr('下发为告警规则', 'Dispatch as alert rule')}</span>
                          </DropdownMenuItem>
                          <DropdownMenuItem
                            className="flex w-full items-center gap-2 px-3 py-2 text-left hover:bg-zinc-800"
                            disabled={busy}
                            onClick={() => void remove(row)}
                          >
                            <Trash2 size={13} className="shrink-0 text-red-400" />
                            <span className="text-xs text-red-300">{tr('删除模板', 'Delete template')}</span>
                          </DropdownMenuItem>
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </td>
                  </tr>
                );
              })}
            </MeTable>
          </>
        ) : listState === 'loading' ? null : (
          <PageEmpty
            // `error` lets the card tell a deterministic 400 (the server already
            // explained; retry is useless) from a transient outage.
            error={error}
            reason={listState}
            title={listState === 'empty' ? tr('暂无规则模板', 'No rule templates yet') : undefined}
            hint={listState === 'empty'
              ? tr('新建一个模板，定义表达式与时窗后即可编译成告警规则', 'Create one: define an expression and its windows, then compile it into an alert rule')
              : listState === 'no-result' ? tr('清除筛选条件后重试', 'Clear the filters and retry') : undefined}
            action={listState === 'error' || listState === 'forbidden'
              ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              : listState === 'empty'
                ? <Button onClick={openCreate}><Plus size={14} className="mr-1" />{tr('新建规则模板', 'New rule template')}</Button>
                : listState === 'no-result'
                  ? <Button onClick={clearFilters}>{tr('清除筛选', 'Clear filters')}</Button>
                  : undefined}
          />
        )}
      </div>

      {dialog}
    </div>
  );
}
