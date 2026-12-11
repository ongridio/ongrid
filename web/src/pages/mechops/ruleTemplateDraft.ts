// ruleTemplateDraft.ts — the editable shape of one alert rule template plus
// every client-side check the editor runs before it lets the operator submit.
//
// Why a separate module: the checks below are a *mirror* of the manager's own
// validators, and a mirror that lives inside a React component cannot be unit
// tested without rendering. Nothing here imports React, so the tests can call
// `validateDraft` directly and the page keeps only presentation.
//
// The front end never pretends to be authoritative: every rule here is a
// pre-flight that saves a round trip, and the manager still rejects bad input
// with 400 mechops.invalid_argument. Where the two disagree the manager wins,
// so the checks are deliberately written to be *no stricter* than the server
// except in one place (any `{{…}}` outside the two legal matchers), which is
// noted at `exprPlaceholderIssue`.
import type { RuleTemplate } from '@/api/mechops';

/**
 * DraftField is every template column the editor lets an operator type into.
 *
 * Not in here, on purpose:
 *   - `id` / `generated_rule_id` are server-assigned identity, shown read-only.
 *   - `mapped_severity` is *derived* from `level_code` by the manager
 *     (alert_uc.go SaveRuleTemplate / UpdateRuleTemplate both call
 *     mechops.SeverityForLevel and ignore whatever the client sent), so the
 *     editor renders the derived value instead of offering a picker that
 *     could disagree with the compiled rule.
 *
 * `template_code` and `resource_type` are in the draft (the create form needs
 * them) but are not in PATCHABLE_FIELDS: they are the rule's identity.
 */
export type DraftField =
  | 'template_code'
  | 'name_zh'
  | 'name_en'
  | 'resource_type'
  | 'level_code'
  | 'metric_name'
  | 'expr_template'
  | 'condition_json'
  | 'eval_window_seconds'
  | 'for_duration_seconds'
  | 'debounce_seconds'
  | 'join_mode'
  | 'suppress_key'
  | 'scope_type'
  | 'notify_channel_ids_json'
  | 'annotations_json'
  | 'runbook_ref'
  | 'default_actions_json';

/** RuleTemplateDraft holds every editable field as a string (numbers included). */
export type RuleTemplateDraft = Record<DraftField, string> & { enabled: boolean };

/** EditorMode distinguishes the create form from the edit form. */
export type EditorMode = 'create' | 'update';

/**
 * FROZEN_FIELDS are the six columns that are stored on the template but change
 * nothing about how a rule is evaluated. They are part of a frozen contract
 * (SRS acceptance #19 / HLD 5.1.10.1): the evaluator never reads alert_rules,
 * it re-reads the template every tick and uses only `compiled.Expr`, so editing
 * these would look like it took effect when it cannot.
 *
 * The editor therefore renders them read-only in BOTH modes and never sends
 * them: no value the operator could type would reach a running rule, and
 * "disabled on screen but present in the request" would be its own lie. On
 * create the manager's own defaults apply (join_mode=all, scope_type=global,
 * condition_json={}, default_actions_json=[], eval_window=0, and suppress_key is
 * generated as "<resource_type>:<template_code>" — see alert_uc.go line ~51 and
 * the read-only preview shown next to that field).
 *
 * `for_duration_seconds` is deliberately NOT here: it is the one window with
 * real business meaning and a plausible future, so the editor keeps it editable
 * (allowing an early value) while flagging it as not-yet-effective.
 */
export const FROZEN_FIELDS: readonly DraftField[] = [
  'condition_json',
  'eval_window_seconds',
  'join_mode',
  'suppress_key',
  'scope_type',
  'default_actions_json',
];

const FROZEN = new Set<DraftField>(FROZEN_FIELDS);

/** isFrozen reports whether a column is metadata that never affects evaluation. */
export function isFrozen(field: DraftField): boolean {
  return FROZEN.has(field);
}

/**
 * PATCHABLE_FIELDS is the set of columns PATCH persists.
 *
 * Read off biz/mechops/alert_uc.go RuleTemplatePatch + UpdateRuleTemplate:
 * every column the editor lets an operator edit is writable except the two that
 * form the rule's identity, and data/mechops/store/alert.go UpdateRuleTemplate's
 * Select list is kept in step with this set.
 *
 * The FROZEN_FIELDS are excluded on purpose: the form shows them read-only, so
 * sending them on PATCH would persist a value the operator cannot change and
 * that never reaches a compiled rule anyway.
 */
export const PATCHABLE_FIELDS: readonly DraftField[] = [
  'name_zh',
  'name_en',
  'level_code',
  'metric_name',
  'expr_template',
  'for_duration_seconds',
  'debounce_seconds',
  'notify_channel_ids_json',
  'annotations_json',
  'runbook_ref',
];

const PATCHABLE = new Set<DraftField>(PATCHABLE_FIELDS);

/** isPatchable reports whether PATCH persists this field on an existing template. */
export function isPatchable(field: DraftField): boolean {
  return PATCHABLE.has(field);
}

/** emptyDraft seeds the create form; the defaults mirror SaveRuleTemplate. */
export function emptyDraft(): RuleTemplateDraft {
  return {
    template_code: '',
    name_zh: '',
    name_en: '',
    resource_type: '',
    level_code: 'P3',
    metric_name: '',
    expr_template: '',
    condition_json: '{}',
    eval_window_seconds: '0',
    for_duration_seconds: '0',
    debounce_seconds: '0',
    join_mode: 'all',
    suppress_key: '',
    scope_type: 'global',
    notify_channel_ids_json: '[]',
    annotations_json: '{}',
    runbook_ref: '',
    default_actions_json: '[]',
    enabled: true,
  };
}

/** numToInput renders a numeric column as an input value (0 -> "0"). */
function numToInput(value: number | undefined | null): string {
  return value === undefined || value === null ? '0' : String(value);
}

/** draftFromTemplate fills the editor with a stored template. */
export function draftFromTemplate(t: RuleTemplate): RuleTemplateDraft {
  return {
    template_code: t.template_code ?? '',
    name_zh: t.name_zh ?? '',
    name_en: t.name_en ?? '',
    resource_type: t.resource_type ?? '',
    level_code: t.level_code || 'P3',
    metric_name: t.metric_name ?? '',
    expr_template: t.expr_template ?? '',
    condition_json: t.condition_json || '{}',
    eval_window_seconds: numToInput(t.eval_window_seconds),
    for_duration_seconds: numToInput(t.for_duration_seconds),
    debounce_seconds: numToInput(t.debounce_seconds),
    join_mode: t.join_mode || 'all',
    suppress_key: t.suppress_key ?? '',
    scope_type: t.scope_type || 'global',
    notify_channel_ids_json: t.notify_channel_ids_json || '[]',
    annotations_json: t.annotations_json || '{}',
    runbook_ref: t.runbook_ref ?? '',
    default_actions_json: t.default_actions_json || '[]',
    enabled: t.enabled,
  };
}

/** DraftIssue is a validation failure for one field, mapped to copy by the form. */
export type DraftIssue =
  | 'template-code-required'
  | 'template-code-charset'
  | 'level-code-required'
  | 'expr-required'
  | 'expr-placeholder'
  | 'expr-unbalanced'
  | 'json-syntax'
  | 'json-array'
  | 'json-object'
  | 'json-number-array'
  | 'window-number'
  | 'window-range';

/** DraftIssues maps a field to its first failure. */
export type DraftIssues = Partial<Record<DraftField, DraftIssue>>;

/** templateCodePattern mirrors biz/mechops/rule_compile.go templateCodePattern. */
export const TEMPLATE_CODE_PATTERN = /^[a-z0-9_]+$/;

/**
 * LEGAL_PLACEHOLDER mirrors placeholderPattern in rule_compile.go: the only two
 * shapes NormalizeExpr accepts, double quotes and `=~` included.
 */
const LEGAL_PLACEHOLDER = /(?:site_code|section_code)=~"\{\{(?:site_code|section_code)\}\}/g;

/** ANY_PLACEHOLDER finds a `{{…}}` token of any shape. */
const ANY_PLACEHOLDER = /\{\{[^}]*\}\}/;

/** LOOSE_BRACE finds a half-written token such as `{{site_code}` or `site_code}}`. */
const LOOSE_BRACE = /\{\{|\}\}/;

/** PLACEHOLDER_SNIPPETS are the two insertable fragments offered by the editor. */
export const PLACEHOLDER_SNIPPETS: readonly { key: string; zh: string; en: string; text: string }[] = [
  { key: 'site_code', zh: '插入路段占位符', en: 'Insert site placeholder', text: 'site_code=~"{{site_code}}"' },
  { key: 'section_code', zh: '插入管辖段占位符', en: 'Insert section placeholder', text: 'section_code=~"{{section_code}}"' },
];

/**
 * exprPlaceholderIssue reproduces NormalizeExpr's placeholder check.
 *
 * NormalizeExpr strips every legal matcher, then rejects the remainder if it
 * still matches `\{\{[a-zA-Z0-9_]+\}\}`. The client copy differs in one way: it
 * flags *any* surviving `{{…}}` (not only the `[a-zA-Z0-9_]` alphabet) plus a
 * dangling `{{`/`}}`. That is strictly broader, so a `{{foo bar}}` that the
 * server happens to accept is caught here — reporting an expression that is
 * not valid PromQL is the more useful outcome, and the server remains the
 * authority for anything the client lets through.
 */
export function exprPlaceholderIssue(raw: string): DraftIssue | null {
  if (raw.trim() === '') return 'expr-required';
  const stripped = raw.replace(LEGAL_PLACEHOLDER, '');
  if (ANY_PLACEHOLDER.test(stripped)) return 'expr-placeholder';
  if (LOOSE_BRACE.test(stripped)) return 'expr-unbalanced';
  return null;
}

/**
 * windowIssue enforces validateTemplateWindows: 0 (or blank, meaning 0) or an
 * integer inside 60..86400. A value of 30 is rejected by the server with
 * `eval_window_seconds must be 0 or within 60..86400`; catching it here keeps
 * the operator from losing a filled-in form to that round trip.
 */
export function windowIssue(raw: string): DraftIssue | null {
  const trimmed = raw.trim();
  if (trimmed === '') return null;
  if (!/^\d+$/.test(trimmed)) return 'window-number';
  const value = Number(trimmed);
  if (value === 0) return null;
  if (value < 60 || value > 86400) return 'window-range';
  return null;
}

/** JsonShape is the structural expectation of one JSON column. */
export type JsonShape = 'any' | 'array' | 'object' | 'number-array';

/** JSON_SHAPES records which columns are read back as what. */
export const JSON_SHAPES: Partial<Record<DraftField, JsonShape>> = {
  condition_json: 'object',
  notify_channel_ids_json: 'number-array',
  annotations_json: 'object',
  default_actions_json: 'array',
};

/**
 * jsonIssue validates one JSON column.
 *
 * An empty value is accepted everywhere: the manager substitutes `{}` / `[]`
 * for blank columns in SaveRuleTemplate, so blank is a legal "not set" rather
 * than a syntax error. Everything else has to parse, and array/object columns
 * additionally have to decode to the shape their consumer expects — the alert
 * engine unmarshals notify_channel_ids_json into a numeric slice, so an object
 * there would compile and then fail at delivery time.
 */
export function jsonIssue(raw: string, shape: JsonShape): DraftIssue | null {
  const trimmed = raw.trim();
  if (trimmed === '') return null;
  let decoded: unknown;
  try {
    decoded = JSON.parse(trimmed);
  } catch {
    return 'json-syntax';
  }
  if (shape === 'any') return null;
  if (shape === 'object') {
    if (decoded === null || typeof decoded !== 'object' || Array.isArray(decoded)) return 'json-object';
    return null;
  }
  if (!Array.isArray(decoded)) return 'json-array';
  if (shape === 'number-array') {
    const notNumbers = (decoded as unknown[]).some((v) => typeof v !== 'number' || !Number.isFinite(v));
    if (notNumbers) return 'json-number-array';
  }
  return null;
}

/**
 * validateDraft collects every blocking failure of one draft.
 *
 * An empty map means the form may be submitted (or previewed). `template_code`
 * and `level_code` are checked on create only — both are immutable afterwards,
 * and re-validating a stored value the operator cannot change would only
 * disable the save button for a legacy row.
 */
export function validateDraft(draft: RuleTemplateDraft, mode: EditorMode): DraftIssues {
  const issues: DraftIssues = {};

  if (mode === 'create') {
    if (draft.template_code.trim() === '') {
      issues.template_code = 'template-code-required';
    } else if (!TEMPLATE_CODE_PATTERN.test(draft.template_code.trim())) {
      issues.template_code = 'template-code-charset';
    }
  }

  if (draft.level_code.trim() === '') issues.level_code = 'level-code-required';

  const exprIssue = exprPlaceholderIssue(draft.expr_template);
  // A blank expression is reported as expr-required; only the placeholder
  // shapes need the inline treatment, so a required-field miss is promoted to
  // the same key (PageEmpty-style banner copy differs by code).
  if (exprIssue) issues.expr_template = exprIssue;

  // Only fields the operator can actually fix are validated. A FROZEN_FIELD is
  // read-only and shown straight from the stored row, so flagging it here could
  // only disable the save button for a value there is no input to correct.
  for (const field of ['eval_window_seconds', 'for_duration_seconds', 'debounce_seconds'] as const) {
    if (isFrozen(field)) continue;
    const issue = windowIssue(draft[field]);
    if (issue) issues[field] = issue;
  }

  for (const [field, shape] of Object.entries(JSON_SHAPES) as [DraftField, JsonShape][]) {
    if (isFrozen(field)) continue;
    const issue = jsonIssue(draft[field], shape);
    if (issue) issues[field] = issue;
  }

  return issues;
}

/** issueCount counts the blocking failures of a validated draft. */
export function issueCount(issues: DraftIssues): number {
  return Object.keys(issues).length;
}

/** secondsFromInput converts a window input to the number the API expects. */
export function secondsFromInput(raw: string): number {
  const trimmed = raw.trim();
  if (trimmed === '') return 0;
  const value = Number(trimmed);
  return Number.isFinite(value) ? value : 0;
}

/**
 * optionalText keeps an untouched optional text field out of a CREATE body, so
 * the manager's own defaults apply. On UPDATE an empty value is meaningful (it
 * clears the column), so update bodies pass empty strings through.
 */
function optionalText(raw: string, mode: EditorMode): string | undefined {
  if (mode === 'update') return raw.trim();
  const trimmed = raw.trim();
  return trimmed === '' ? undefined : trimmed;
}

/**
 * bodyFromDraft converts the draft into the request body.
 *
 * Both modes send a field the operator can see, because the manager's patch
 * DTO is pointer-based: a key that is present is a value to write (including
 * "" and 0), a key that is absent is "leave the stored value alone". That is
 * what lets the editor clear a runbook reference and turn an eval window back
 * to 0 — the two things the old value-typed body could not express.
 *
 * `template_code` and `resource_type` are dropped on update: they are the rule's
 * identity (template_code becomes alert_rules.rule_key) and the manager ignores
 * them regardless.
 *
 * The FROZEN_FIELDS are dropped in BOTH modes. The editor shows them read-only,
 * so there is no edit to persist; on create the manager's defaults apply, and on
 * update the stored metadata is left untouched rather than echoed back.
 *
 * `enabled` is sent on update and omitted on create: SaveRuleTemplate pins
 * `in.Enabled = true` ("bool zero value == omitted; create enables"), so a
 * create body carrying false would be discarded, while an update that omitted
 * it could never turn a running template off.
 */
export function bodyFromDraft(
  draft: RuleTemplateDraft,
  mode: EditorMode,
): Partial<RuleTemplate> {
  const body: Partial<RuleTemplate> = {};
  const honour = (field: DraftField): boolean => !isFrozen(field) && (mode === 'create' || isPatchable(field));

  if (honour('template_code')) {
    const code = draft.template_code.trim();
    if (code !== '') body.template_code = code;
  }
  if (honour('name_zh')) {
    const value = optionalText(draft.name_zh, mode);
    if (value !== undefined) body.name_zh = value;
  }
  if (honour('name_en')) {
    const value = optionalText(draft.name_en, mode);
    if (value !== undefined) body.name_en = value;
  }
  if (honour('resource_type')) {
    const value = optionalText(draft.resource_type, mode);
    if (value !== undefined) body.resource_type = value;
  }
  if (honour('level_code')) {
    const value = optionalText(draft.level_code, mode);
    if (value !== undefined) body.level_code = value;
  }
  if (honour('metric_name')) {
    const value = optionalText(draft.metric_name, mode);
    if (value !== undefined) body.metric_name = value;
  }
  if (honour('expr_template')) {
    const value = optionalText(draft.expr_template, mode);
    if (value !== undefined) body.expr_template = value;
  }
  // condition_json / eval_window_seconds / join_mode / suppress_key /
  // scope_type / default_actions_json are FROZEN_FIELDS: read-only on screen and
  // never sent, so there is deliberately no branch for them here.
  if (honour('for_duration_seconds')) {
    body.for_duration_seconds = secondsFromInput(draft.for_duration_seconds);
  }
  if (honour('debounce_seconds')) {
    body.debounce_seconds = secondsFromInput(draft.debounce_seconds);
  }
  if (honour('notify_channel_ids_json')) {
    const value = optionalText(draft.notify_channel_ids_json, mode);
    if (value !== undefined) body.notify_channel_ids_json = value;
  }
  if (honour('annotations_json')) {
    const value = optionalText(draft.annotations_json, mode);
    if (value !== undefined) body.annotations_json = value;
  }
  if (honour('runbook_ref')) {
    const value = optionalText(draft.runbook_ref, mode);
    if (value !== undefined) body.runbook_ref = value;
  }

  if (mode === 'update') body.enabled = draft.enabled;
  return body;
}

/**
 * previewBodyFromDraft builds the merge body for the preview endpoint.
 *
 * The merge list is exactly what handler_alert_order.go previewRuleTemplate
 * copies onto the stored template — expr_template, level_code, the windows,
 * notify_channel_ids_json and annotations_json. Anything else in the body would
 * be decoded and ignored, so the request stays limited to those columns.
 *
 * `eval_window_seconds` is not among them: it is a FROZEN_FIELD shown read-only
 * from the stored row, so the preview handler would keep the stored value
 * anyway. Only the editable for / debounce windows are forwarded.
 */
export function previewBodyFromDraft(draft: RuleTemplateDraft): Partial<RuleTemplate> {
  const body: Partial<RuleTemplate> = {};
  const expr = draft.expr_template.trim();
  if (expr !== '') body.expr_template = expr;
  if (draft.level_code.trim() !== '') body.level_code = draft.level_code.trim();
  body.for_duration_seconds = secondsFromInput(draft.for_duration_seconds);
  body.debounce_seconds = secondsFromInput(draft.debounce_seconds);
  const notify = draft.notify_channel_ids_json.trim();
  if (notify !== '') body.notify_channel_ids_json = notify;
  const annotations = draft.annotations_json.trim();
  if (annotations !== '') body.annotations_json = annotations;
  return body;
}
