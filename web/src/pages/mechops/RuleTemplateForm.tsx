// RuleTemplateForm — the create/edit surface for one alert rule template.
//
// The manager's RuleTemplate carries 22 columns. Flat-listing them produced a
// wall of inputs where the operator could not tell which two fields decide
// whether the rule ever fires, so the form groups them by what they are for:
//
//   基本信息   identity + type/level/metric
//   表达式     the PromQL template and its two legal placeholders
//   阈值与时窗 condition JSON and the three "0 or 60..86400" windows
//   通知与高级 channels, annotations, join/suppress/scope, enable
//
// Columns that are not editable, all still visible with the reason beside them:
//
//   template_code      immutable — it becomes alert_rules.rule_key
//   resource_type      immutable — it decides metric coverage and scope
//   mapped_severity    derived from level_code by SeverityForLevel
//   the FROZEN_FIELDS  stored but never reach a compiled rule — see below
//
// Read-only handling is driven by two predicates:
//   * `isFrozen`   — always read-only, in create and edit. The evaluator only
//                    uses `compiled.Expr` and re-reads the template every tick,
//                    so these six columns cannot change what fires. Editing them
//                    would be a lie, so they render read-only with a factual
//                    reason and are never sent.
//   * `isPatchable` — read-only only in edit; these two are the rule identity
//                    and the manager ignores them even if a body carries them.
//
// `for_duration_seconds` is the exception among the windows: it stays editable
// (a plausible future) but carries a "not active in this version" badge.
import { useRef, type ReactNode } from 'react';
import { Plus, TriangleAlert, X } from 'lucide-react';
import { Button, Card, Input, Label, Select, Switch, Textarea } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import type { AlertLevel, ResourceType } from '@/api/mechops';
import {
  PLACEHOLDER_SNIPPETS,
  isFrozen,
  isPatchable,
  issueCount,
  type DraftField,
  type DraftIssue,
  type DraftIssues,
  type EditorMode,
  type RuleTemplateDraft,
} from './ruleTemplateDraft';

/** issueCopy renders one validation code as a sentence. */
function issueCopy(issue: DraftIssue, tr: (zh: string, en: string) => string): string {
  switch (issue) {
    case 'template-code-required':
      return tr('模板码为必填项', 'template_code is required');
    case 'template-code-charset':
      return tr('模板码只能包含小写字母、数字和下划线（它会拼进 rule_key）', 'template_code may only contain a-z, 0-9 and _ (it becomes part of rule_key)');
    case 'level-code-required':
      return tr('请选择告警级别', 'Pick an alert level');
    case 'expr-required':
      return tr('表达式为必填项', 'expr_template is required');
    case 'expr-placeholder':
      return tr(
        '占位符只能写成 site_code=~"{{site_code}}" 或 section_code=~"{{section_code}}"',
        'placeholders are only allowed as site_code=~"{{site_code}}" or section_code=~"{{section_code}}"',
      );
    case 'expr-unbalanced':
      return tr('花括号未成对：占位符必须是完整的 {{…}}', 'Unbalanced braces: a placeholder must be a complete {{…}}');
    case 'json-syntax':
      return tr('不是合法的 JSON', 'Not valid JSON');
    case 'json-array':
      return tr('必须是 JSON 数组，例如 ["a","b"]', 'Must be a JSON array, e.g. ["a","b"]');
    case 'json-object':
      return tr('必须是 JSON 对象，例如 {"k":"v"}', 'Must be a JSON object, e.g. {"k":"v"}');
    case 'json-number-array':
      return tr('必须是数字数组，例如 [1,2]', 'Must be an array of numbers, e.g. [1,2]');
    case 'window-number':
      return tr('请填写非负整数秒数', 'Enter a non-negative whole number of seconds');
    case 'window-range':
      return tr('只能是 0（表示不启用）或 60~86400 秒', 'Must be 0 (off) or 60..86400 seconds');
  }
}

/** FieldProps is the wiring every text input in the form shares. */
type FieldProps = {
  field: DraftField;
  draft: RuleTemplateDraft;
  onChange: (next: RuleTemplateDraft) => void;
  issues: DraftIssues;
  disabled: boolean;
};

/** MUTED_BADGE / WARN_BADGE are the two status pills a field label can carry. */
const MUTED_BADGE = 'rounded border border-zinc-700 bg-zinc-800/40 px-1 py-0.5 text-[10px] text-zinc-400';
const WARN_BADGE = 'rounded border border-amber-500/40 bg-amber-500/10 px-1 py-0.5 text-[10px] text-amber-300';

/**
 * LOCKED_CLASS dims a read-only / disabled control. The theme already mutes a
 * [readonly] input's text, but a frozen field has to read as non-editable at a
 * glance, not merely as slightly grey text — so opacity + not-allowed cursor
 * gives it the same disabled affordance as a real disabled control, in both
 * light and dark themes (opacity is theme-agnostic; a fixed zinc fill is not).
 */
const LOCKED_CLASS = ' opacity-60 cursor-not-allowed';

/** lockedClass appends the read-only affordance when a control is locked. */
function lockedClass(base: string, locked: boolean): string {
  return locked ? base + LOCKED_CLASS : base;
}

/**
 * describedByIds mirrors the hint/error ids FieldShell renders, so a control can
 * point its own aria-describedby at the same elements. Keeping the association on
 * the focusable control (not the wrapper) is what lets a screen reader announce
 * both the value and its status for a read-only field.
 */
function describedByIds(id: string, hasHint: boolean, hasError: boolean): string | undefined {
  const ids: string[] = [];
  if (hasHint) ids.push(`${id}-hint`);
  if (hasError) ids.push(`${id}-error`);
  return ids.length > 0 ? ids.join(' ') : undefined;
}

/** FieldShell renders one labelled control with its hint and error line. */
function FieldShell({
  id,
  label,
  hint,
  error,
  readOnly,
  badge,
  badgeTone = 'muted',
  className,
  children,
}: {
  id: string;
  label: string;
  hint?: string;
  error?: string;
  readOnly?: boolean;
  /** badge is an extra status pill beside the label (e.g. "not active yet"). */
  badge?: string;
  badgeTone?: 'muted' | 'warn';
  className?: string;
  children: ReactNode;
}) {
  const { tr } = useI18n();
  const hintId = hint ? `${id}-hint` : undefined;
  const errorId = error ? `${id}-error` : undefined;
  const describedBy = describedByIds(id, Boolean(hint), Boolean(error));
  return (
    <div className={className}>
      <div className="flex flex-wrap items-center gap-2">
        <Label htmlFor={id}>{label}</Label>
        {readOnly ? (
          <span className={MUTED_BADGE}>{tr('只读', 'Read-only')}</span>
        ) : null}
        {badge ? (
          <span className={badgeTone === 'warn' ? WARN_BADGE : MUTED_BADGE}>{badge}</span>
        ) : null}
      </div>
      <div className="mt-1" aria-describedby={describedBy}>
        {children}
      </div>
      {hint ? <p id={hintId} className="mt-1 text-[11px] text-zinc-500">{hint}</p> : null}
      {error ? <p id={errorId} className="mt-1 text-[11px] text-red-300">{error}</p> : null}
    </div>
  );
}

/** TextField is one single-line input bound to a draft key. */
function TextField({
  field, id, label, hint, placeholder, mono, draft, onChange, issues, disabled,
}: FieldProps & { id: string; label: string; hint?: string; placeholder?: string; mono?: boolean }) {
  const { tr } = useI18n();
  const patch = issues[field];
  return (
    <FieldShell
      id={id}
      label={label}
      hint={hint}
      readOnly={disabled}
      error={patch ? issueCopy(patch, tr) : undefined}
    >
      <Input
        id={id}
        className={lockedClass(mono ? 'w-full font-mono' : 'w-full', disabled)}
        value={draft[field]}
        readOnly={disabled}
        placeholder={placeholder}
        aria-invalid={patch ? true : undefined}
        aria-describedby={describedByIds(id, Boolean(hint), Boolean(patch))}
        onChange={(event) => onChange({ ...draft, [field]: event.target.value })}
      />
    </FieldShell>
  );
}

/** JsonField is a JSON textarea with its own validation line. */
function JsonField({
  field, id, label, hint, rows, draft, onChange, issues, disabled,
}: FieldProps & { id: string; label: string; hint?: string; rows: number }) {
  const { tr } = useI18n();
  const patch = issues[field];
  return (
    <FieldShell
      id={id}
      label={label}
      hint={hint}
      readOnly={disabled}
      error={patch ? issueCopy(patch, tr) : undefined}
    >
      <Textarea
        id={id}
        className={lockedClass('w-full font-mono text-[12px]', disabled)}
        rows={rows}
        value={draft[field]}
        readOnly={disabled}
        aria-invalid={patch ? true : undefined}
        aria-describedby={describedByIds(id, Boolean(hint), Boolean(patch))}
        onChange={(event) => onChange({ ...draft, [field]: event.target.value })}
      />
    </FieldShell>
  );
}

/** WindowField is one "0 or 60..86400" seconds input. */
function WindowField({
  field, id, label, hint, badge, badgeTone, draft, onChange, issues, disabled,
}: FieldProps & {
  id: string;
  label: string;
  /** hint overrides the default "0 or 60..86400" wording per field. */
  hint?: string;
  badge?: string;
  badgeTone?: 'muted' | 'warn';
}) {
  const { tr } = useI18n();
  const patch = issues[field];
  const windowHint = hint
    ?? tr('0 表示不启用；否则必须是 60~86400 秒', '0 means off; otherwise 60..86400 seconds');
  return (
    <FieldShell
      id={id}
      label={label}
      hint={windowHint}
      readOnly={disabled}
      badge={badge}
      badgeTone={badgeTone}
      error={patch ? issueCopy(patch, tr) : undefined}
    >
      <Input
        id={id}
        type="number"
        min={0}
        max={86400}
        step={1}
        inputMode="numeric"
        className={lockedClass('w-full', disabled)}
        value={draft[field]}
        readOnly={disabled}
        aria-invalid={patch ? true : undefined}
        aria-describedby={describedByIds(id, Boolean(windowHint), Boolean(patch))}
        onChange={(event) => onChange({ ...draft, [field]: event.target.value })}
      />
    </FieldShell>
  );
}

/** Section groups one fieldset's fields under a tr() title. */
function Section({ title, description, children }: { title: string; description: string; children: ReactNode }) {
  return (
    <Card className="p-4">
      <fieldset className="min-w-0">
        <legend className="mb-1 text-sm font-medium text-zinc-200">{title}</legend>
        <p className="mb-3 text-[11px] text-zinc-500">{description}</p>
        <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3">{children}</div>
      </fieldset>
    </Card>
  );
}

export type RuleTemplateFormProps = {
  mode: EditorMode;
  draft: RuleTemplateDraft;
  setDraft: (next: RuleTemplateDraft) => void;
  issues: DraftIssues;
  resourceTypes: ResourceType[];
  levels: AlertLevel[];
  formError: string;
  busy: boolean;
  /** canPreview is false for an unsaved template: preview needs a stored id. */
  canPreview: boolean;
  previewBlockedReason: string;
  onSubmit: () => void;
  onPreview: () => void;
  onCancel: () => void;
};

/**
 * RuleTemplateForm renders the grouped editor. It owns no state: the page holds
 * the draft so the preview panel and the list live in one place.
 */
export function RuleTemplateForm({
  mode,
  draft,
  setDraft,
  issues,
  resourceTypes,
  levels,
  formError,
  busy,
  canPreview,
  previewBlockedReason,
  onSubmit,
  onPreview,
  onCancel,
}: RuleTemplateFormProps) {
  const { tr } = useI18n();
  const exprRef = useRef<HTMLTextAreaElement | null>(null);
  const blocking = issueCount(issues) > 0;
  const editing = mode === 'update';
  // Frozen metadata is read-only in every mode; identity columns only lock once
  // the row exists.
  const lock = (field: DraftField): boolean => isFrozen(field) || (editing && !isPatchable(field));

  const levelOptions = levels.map((level) => ({
    value: level.level_code,
    label: `${level.level_code} ${tr(level.name_zh, level.name_en)}`,
  }));
  const levelFallback = ['P1', 'P2', 'P3', 'P4'].map((code) => ({ value: code, label: code }));
  const typeOptions = [
    { value: '', label: tr('未指定', 'Not set') },
    ...resourceTypes.map((type) => ({ value: type.name, label: tr(type.display_name_zh, type.display_name_en) })),
  ];
  // mapped_severity is not a form field: the manager derives it from level_code
  // (SeverityForLevel) and ignores anything the client sends. Showing the
  // catalog value keeps the operator informed without offering a wrong picker.
  const derivedSeverity = levels.find((level) => level.level_code === draft.level_code)?.mapped_severity ?? '';

  // suppress_key has no editor: SaveRuleTemplate builds resource_type + ":" +
  // template_code when the column is blank (alert_uc.go). Showing the stored
  // value, or — on create — the exact string the manager will generate, means
  // the read-only field matches what actually lands in the row instead of an
  // empty box that lies about the saved state.
  const generatedSuppressKey = draft.resource_type && draft.template_code
    ? `${draft.resource_type}:${draft.template_code}`
    : '';
  const effectiveSuppressKey = draft.suppress_key.trim() || generatedSuppressKey;

  /**
   * insertSnippet drops one placeholder fragment at the caret (or at the end
   * when the textarea was never focused), then parks the caret after it so a
   * second click appends rather than retyping.
   */
  function insertSnippet(text: string) {
    const el = exprRef.current;
    const current = draft.expr_template;
    if (!el) {
      setDraft({ ...draft, expr_template: current + text });
      return;
    }
    const start = el.selectionStart ?? current.length;
    const end = el.selectionEnd ?? start;
    const next = current.slice(0, start) + text + current.slice(end);
    setDraft({ ...draft, expr_template: next });
    const caret = start + text.length;
    // The textarea is uncontrolled by the caret, so restore it after React has
    // written the new value; rAF runs after the commit.
    if (typeof requestAnimationFrame === 'function') {
      requestAnimationFrame(() => {
        el.focus();
        el.setSelectionRange(caret, caret);
      });
    }
  }

  return (
    <div className="space-y-3">
      <Card className="p-4">
        <div className="flex items-start justify-between gap-2">
          <h2 className="text-sm font-medium text-zinc-300">
            {editing
              ? tr(`编辑规则模板 ${draft.template_code}`, `Edit rule template ${draft.template_code}`)
              : tr('新建规则模板', 'New rule template')}
          </h2>
          <Button variant="ghost" size="sm" aria-label={tr('关闭表单', 'Close the form')} onClick={onCancel}>
            <X size={14} />
          </Button>
        </div>
        <p className="mt-1 text-[11px] text-zinc-500">
          {editing
            ? tr(
              '模板码与资源类型是规则身份（决定 rule_key 与指标归属），创建后不可改；标「只读」的字段只是记录值，改了也不影响运行。保存只写模板；已下发的告警规则不会自动跟着变，需要重新下发。',
              'Template code and resource type are the rule identity (they decide rule_key and which metrics it covers) and cannot change after creation; fields marked Read-only are records only and do not affect the running rule. Saving only writes the template; an already-dispatched alert rule does not follow automatically and needs a fresh dispatch.',
            )
            : tr(
              '模板只是一份编译源：先保存，再用「预览」看编译出的 PromQL，用「下发」写入告警规则。',
              'A template is only a source: save it first, then use Preview to read the compiled PromQL and Dispatch to write the alert rule.',
            )}
        </p>
      </Card>

      <Section
        title={tr('基本信息', 'Identity')}
        description={tr(
          '模板码决定告警规则的 rule_key（mechops_<模板码>），级别决定严重度与优先级。',
          'The template code becomes the rule key (mechops_<code>); the level decides severity and priority.',
        )}
      >
        <TextField
          field="template_code" id="rule-template-code" label={tr('模板码', 'template_code')}
          hint={editing ? tr('创建后不可修改：它已写入告警规则的 rule_key', 'Immutable: it is already part of the alert rule key') : tr('小写字母、数字、下划线，例如 tunnel_fan_fault', 'Lowercase letters, digits and underscores, e.g. tunnel_fan_fault')}
          mono draft={draft} onChange={setDraft} issues={issues} disabled={lock('template_code')}
        />
        <TextField
          field="name_zh" id="rule-template-name-zh" label={tr('中文名称', 'name_zh')}
          draft={draft} onChange={setDraft} issues={issues} disabled={lock('name_zh')}
        />
        <TextField
          field="name_en" id="rule-template-name-en" label={tr('英文名称', 'name_en')}
          draft={draft} onChange={setDraft} issues={issues} disabled={lock('name_en')}
        />
        <FieldShell
          id="rule-template-resource-type"
          label={tr('资源类型', 'resource_type')}
          readOnly={lock('resource_type')}
          hint={tr(
            '规则身份的一部分（决定指标归属与作用域），创建后不可修改；也用于列表筛选',
            'Part of the rule identity (it decides metric coverage and scope) and fixed after creation; also used for list filtering',
          )}
        >
          <Select
            id="rule-template-resource-type"
            className={lockedClass('w-full', lock('resource_type'))}
            value={draft.resource_type}
            disabled={lock('resource_type')}
            onValueChange={(value) => setDraft({ ...draft, resource_type: value })}
            options={typeOptions}
            aria-label={tr('资源类型', 'resource_type')}
          />
        </FieldShell>
        <FieldShell
          id="rule-template-level"
          label={tr('告警级别', 'level_code')}
          hint={tr('P1 致命 … P4 提示；严重度由后端按级别推导', 'P1 critical … P4 info; the back end derives severity from the level')}
          error={issues.level_code ? issueCopy(issues.level_code, tr) : undefined}
        >
          <Select
            id="rule-template-level"
            className="w-full"
            value={draft.level_code}
            onValueChange={(value) => setDraft({ ...draft, level_code: value })}
            options={levelOptions.length > 0 ? levelOptions : levelFallback}
            aria-label={tr('告警级别', 'level_code')}
          />
        </FieldShell>
        <TextField
          field="metric_name" id="rule-template-metric" label={tr('指标名', 'metric_name')}
          hint={tr('表达式里引用的指标，便于检索', 'The metric the expression reads, used for search')}
          mono draft={draft} onChange={setDraft} issues={issues} disabled={lock('metric_name')}
        />
      </Section>

      <Card className="p-4">
        <fieldset className="min-w-0">
          <legend className="mb-1 text-sm font-medium text-zinc-200">{tr('表达式', 'Expression')}</legend>
          <p className="mb-3 text-[11px] text-zinc-500">
            {tr(
              '编译时不做任何改写，只把下面两种占位符替换成 .*，所以预览里看到的就是最终 PromQL。',
              'Compilation rewrites nothing but the two placeholders below, replacing them with .*, so the preview is the final PromQL.',
            )}
          </p>
          <FieldShell
            id="rule-template-expr"
            label={tr('表达式模板', 'expr_template')}
            error={issues.expr_template ? issueCopy(issues.expr_template, tr) : undefined}
          >
            <Textarea
              id="rule-template-expr"
              ref={exprRef}
              className="w-full font-mono text-[12px]"
              rows={5}
              spellCheck={false}
              value={draft.expr_template}
              readOnly={lock('expr_template')}
              aria-invalid={issues.expr_template ? true : undefined}
              placeholder={'node_cpu_seconds_total{site_code=~"{{site_code}}"} > 0.9'}
              onChange={(event) => setDraft({ ...draft, expr_template: event.target.value })}
            />
          </FieldShell>
          <div className="mt-2 rounded border border-zinc-800/60 bg-zinc-900/60 px-3 py-2">
            <p className="text-[11px] text-zinc-400">
              {tr('合法占位符只有两种写法（必须双引号、必须 =~）：', 'Only two placeholder forms are accepted (double quotes, =~ required):')}
            </p>
            <ul className="mt-1 space-y-0.5 font-mono text-[11px] text-zinc-300">
              <li>{'site_code=~"{{site_code}}"'}</li>
              <li>{'section_code=~"{{section_code}}"'}</li>
            </ul>
            <p className="mt-1 text-[11px] text-zinc-500">
              {tr(
                '出现在其他位置（或写成 {{foo}}）一律被后端拒绝，返回 400。',
                'Anywhere else — or written as {{foo}} — the back end refuses the request with 400.',
              )}
            </p>
            <div className="mt-2 flex flex-wrap gap-2">
              {PLACEHOLDER_SNIPPETS.map((snippet) => (
                <Button
                  key={snippet.key}
                  size="sm"
                  variant="ghost"
                  disabled={lock('expr_template')}
                  aria-label={tr(snippet.zh, snippet.en)}
                  onClick={() => insertSnippet(snippet.text)}
                >
                  <Plus size={12} className="mr-1" />
                  <span className="font-mono text-[11px]">{snippet.text}</span>
                </Button>
              ))}
            </div>
          </div>
        </fieldset>
      </Card>

      <Section
        title={tr('阈值与时窗', 'Thresholds and windows')}
        description={tr(
          '条件 JSON 与评测窗口是只读的记录值：评测器只用编译出的表达式，这两个字段再怎么改也不会改变什么会告警。去抖窗口会写进编译结果（notify_window_seconds）。持续时间可录入，但当前版本还没有生效路径。',
          'The condition JSON and eval window are read-only records: the evaluator only uses the compiled expression, so changing either cannot change what fires. The debounce window reaches the compiled rule (notify_window_seconds). The for-duration can be entered, but nothing applies it yet in this version.',
        )}
      >
        <div className="md:col-span-2 xl:col-span-3">
          <JsonField
            field="condition_json" id="rule-template-condition" label={tr('条件 JSON', 'condition_json')}
            hint={tr(
              '仅作文档记录：编译时会被 {"expr": …} 覆盖（共享告警引擎要求该字段携带表达式）',
              'Documentation only: compilation overwrites it with {"expr": …} (the shared alert engine requires that field to carry the expression)',
            )}
            rows={3} draft={draft} onChange={setDraft} issues={issues} disabled={lock('condition_json')}
          />
        </div>
        <WindowField
          field="eval_window_seconds" id="rule-template-eval-window" label={tr('评测窗口（秒）', 'eval_window_seconds')}
          hint={tr(
            '不参与运行：查询窗口请直接写在表达式里（如 rate(x[5m])）',
            'Does not affect evaluation: write the look-back window into the expression itself (e.g. rate(x[5m]))',
          )}
          draft={draft} onChange={setDraft} issues={issues} disabled={lock('eval_window_seconds')}
        />
        <WindowField
          field="for_duration_seconds" id="rule-template-for-duration" label={tr('持续时间（秒）', 'for_duration_seconds')}
          badge={tr('当前版本不生效', 'Not active in this version')}
          badgeTone="warn"
          hint={tr(
            '当前版本不生效，可先录入。需要「持续 N 秒才告警」请写在表达式里，例如 min_over_time((mechops_fan_running == 0)[5m:]) == 1',
            'Not applied in this version; you may record it now. For "sustained for N seconds before firing", write it into the expression, e.g. min_over_time((mechops_fan_running == 0)[5m:]) == 1',
          )}
          draft={draft} onChange={setDraft} issues={issues} disabled={lock('for_duration_seconds')}
        />
        <WindowField
          field="debounce_seconds" id="rule-template-debounce" label={tr('去抖窗口（秒）', 'debounce_seconds')}
          draft={draft} onChange={setDraft} issues={issues} disabled={lock('debounce_seconds')}
        />
      </Section>

      <Section
        title={tr('通知与高级', 'Notification and advanced')}
        description={tr(
          '通知渠道、注解与 Runbook 会随规则一起下发。关联模式、作用域、抑制键与默认动作是只读的记录值，当前都不改变运行结果。',
          'Channels, annotations and the runbook travel with the rule. Join mode, scope, suppress key and default actions are read-only records that do not change the outcome today.',
        )}
      >
        <div className="md:col-span-2 xl:col-span-3">
          <JsonField
            field="notify_channel_ids_json" id="rule-template-channels" label={tr('通知渠道 ID', 'notify_channel_ids_json')}
            hint={tr('数字数组，例如 [1,3]；空数组表示只落库不外发', 'Array of numbers, e.g. [1,3]; an empty array stores without delivering')}
            rows={2} draft={draft} onChange={setDraft} issues={issues} disabled={lock('notify_channel_ids_json')}
          />
        </div>
        <div className="md:col-span-2 xl:col-span-3">
          <JsonField
            field="annotations_json" id="rule-template-annotations" label={tr('注解', 'annotations_json')}
            hint={tr('键值对象，例如 {"runbook_url":"https://…"}', 'Key/value object, e.g. {"runbook_url":"https://…"}')}
            rows={2} draft={draft} onChange={setDraft} issues={issues} disabled={lock('annotations_json')}
          />
        </div>
        <div className="md:col-span-2 xl:col-span-3">
          <JsonField
            field="default_actions_json" id="rule-template-actions" label={tr('默认处置动作', 'default_actions_json')}
            hint={tr(
              '暂未接入：告警触发自动建单尚未接线',
              'Not wired up yet: alert-triggered ticket creation is not connected',
            )}
            rows={2} draft={draft} onChange={setDraft} issues={issues} disabled={lock('default_actions_json')}
          />
        </div>
        <TextField
          field="runbook_ref" id="rule-template-runbook" label={tr('Runbook 引用', 'runbook_ref')}
          hint={tr('会写进编译结果的 runbook_url', 'Becomes runbook_url in the compiled rule')}
          draft={draft} onChange={setDraft} issues={issues} disabled={lock('runbook_ref')}
        />
        <FieldShell
          id="rule-template-join-mode"
          label={tr('关联模式', 'join_mode')}
          readOnly={lock('join_mode')}
          hint={tr(
            '不参与运行：当前每条规则只有一个表达式，没有可拼接的多条件',
            'Does not affect evaluation: each rule has a single expression, so there are no multiple conditions to join',
          )}
        >
          <Select
            id="rule-template-join-mode"
            className={lockedClass('w-full', lock('join_mode'))}
            value={draft.join_mode}
            disabled={lock('join_mode')}
            onValueChange={(value) => setDraft({ ...draft, join_mode: value })}
            options={[
              { value: 'all', label: tr('all（单序列）', 'all (per series)') },
              { value: 'any', label: tr('any（任一命中）', 'any (first match)') },
            ]}
            aria-label={tr('关联模式', 'join_mode')}
          />
        </FieldShell>
        <FieldShell
          id="rule-template-suppress"
          label={tr('抑制键', 'suppress_key')}
          readOnly
          hint={tr(
            '保存时自动生成 resource_type:template_code；不参与运行：告警削峰按去重键分组，本字段尚未参与',
            'Generated on save as resource_type:template_code; does not affect evaluation: alert storm-shaping groups by dedupe key, so this field does not take part',
          )}
        >
          <Input
            id="rule-template-suppress"
            className={lockedClass('w-full font-mono', true)}
            value={effectiveSuppressKey || '—'}
            readOnly
            aria-describedby="rule-template-suppress-hint"
          />
        </FieldShell>
        <FieldShell
          id="rule-template-scope"
          label={tr('作用域', 'scope_type')}
          readOnly={lock('scope_type')}
          hint={tr(
            '不参与运行：生成的告警固定按资源粒度，路段可见性由资源归属决定',
            'Does not affect evaluation: raised alerts are always per-resource, and section visibility follows resource ownership',
          )}
        >
          <Select
            id="rule-template-scope"
            className={lockedClass('w-full', lock('scope_type'))}
            value={draft.scope_type}
            disabled={lock('scope_type')}
            onValueChange={(value) => setDraft({ ...draft, scope_type: value })}
            options={[
              { value: 'global', label: tr('global（全局）', 'global') },
              { value: 'section', label: tr('section（按管辖段）', 'section') },
              { value: 'device', label: tr('device（按设备）', 'device') },
            ]}
            aria-label={tr('作用域', 'scope_type')}
          />
        </FieldShell>
        <FieldShell
          id="rule-template-severity"
          label={tr('严重度（推导）', 'mapped_severity (derived)')}
          readOnly
          hint={tr('由后端按级别推导，不接受前端输入', 'Derived from the level by the back end; the client cannot set it')}
        >
          <Input id="rule-template-severity" className={lockedClass('w-full font-mono', true)} value={derivedSeverity || '—'} readOnly />
        </FieldShell>
        <FieldShell
          id="rule-template-enabled"
          label={tr('启用', 'enabled')}
          hint={editing
            ? tr('启用后后端会在尚未下发时自动下发一次', 'Enabling re-dispatches automatically when nothing was dispatched yet')
            : tr('新建模板保存后默认启用', 'A new template is enabled once saved')}
        >
          <div className="flex h-9 items-center">
            <Switch
              id="rule-template-enabled"
              checked={draft.enabled}
              disabled={mode === 'create'}
              onCheckedChange={(checked) => setDraft({ ...draft, enabled: checked })}
              aria-label={tr('启用', 'enabled')}
            />
          </div>
        </FieldShell>
      </Section>

      {formError ? (
        <div role="alert" className="flex items-start gap-2 rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
          <TriangleAlert size={14} className="mt-0.5 shrink-0" aria-hidden="true" />
          <span className="min-w-0 break-words">{formError}</span>
        </div>
      ) : null}

      <div className="flex flex-wrap items-center gap-2">
        <Button variant="primary" disabled={busy || blocking} onClick={onSubmit}>
          {editing ? tr('保存', 'Save') : tr('创建模板', 'Create template')}
        </Button>
        <Button
          variant="ghost"
          disabled={busy || blocking || !canPreview}
          title={canPreview ? undefined : previewBlockedReason}
          onClick={onPreview}
        >
          {tr('预览编译结果', 'Preview compiled rule')}
        </Button>
        <Button variant="ghost" onClick={onCancel}>{tr('取消', 'Cancel')}</Button>
        {blocking ? (
          <span className="text-[11px] text-amber-300">
            {tr('有字段未通过校验，保存与预览已禁用', 'Some fields failed validation; saving and preview are disabled')}
          </span>
        ) : !canPreview ? (
          <span className="text-[11px] text-zinc-500">{previewBlockedReason}</span>
        ) : null}
      </div>
    </div>
  );
}
