import { describe, expect, it } from 'vitest';
import type { RuleTemplate } from '@/api/mechops';
import {
  FROZEN_FIELDS, PATCHABLE_FIELDS, bodyFromDraft, draftFromTemplate, emptyDraft,
  exprPlaceholderIssue, isFrozen, isPatchable, jsonIssue, previewBodyFromDraft,
  validateDraft, windowIssue,
} from './ruleTemplateDraft';

/** The six columns that are stored but never reach a compiled rule. */
const FROZEN_KEYS = [
  'condition_json',
  'eval_window_seconds',
  'join_mode',
  'suppress_key',
  'scope_type',
  'default_actions_json',
] as const;

// 这些断言直接锁住后端的编译与 PATCH 契约，和界面无关：
//   * biz/mechops/rule_compile.go NormalizeExpr —— 两种占位符
//   * biz/mechops/rule_compile.go validateTemplateWindows —— 0 或 60..86400
//   * biz/mechops/alert_uc.go UpdateRuleTemplate —— 哪些列真的会被 PATCH 写入
// 界面测试证明运维看到什么，这里证明发出去的请求体是什么。

const STORED: RuleTemplate = {
  id: 3,
  template_code: 'tunnel_fan_fault',
  name_zh: '射流风机故障',
  name_en: 'Jet fan fault',
  resource_type: 'tunnel_device',
  level_code: 'P2',
  metric_name: 'fan_running',
  expr_template: 'fan_running{site_code=~"{{site_code}}"} == 0',
  condition_json: '{"for":"5m"}',
  eval_window_seconds: 300,
  for_duration_seconds: 120,
  debounce_seconds: 60,
  join_mode: 'all',
  suppress_key: 'tunnel_device:tunnel_fan_fault',
  mapped_severity: 'warning',
  notify_channel_ids_json: '[1]',
  annotations_json: '{}',
  runbook_ref: 'docs/runbook/fan.md',
  default_actions_json: '[]',
  scope_type: 'global',
  generated_rule_id: 91,
  enabled: true,
  version: 2,
};

describe('frozen vs patchable fields', () => {
  it('freezes exactly the six metadata columns, keeping for_duration patchable', () => {
    expect([...FROZEN_FIELDS].sort()).toEqual([...FROZEN_KEYS].sort());
    // for_duration_seconds 是七个里唯一有业务价值、未来可能实现的窗口，保留可编辑。
    expect(isFrozen('for_duration_seconds')).toBe(false);
    expect(isPatchable('for_duration_seconds')).toBe(true);
  });

  it('never lists a frozen field as patchable', () => {
    for (const key of FROZEN_KEYS) {
      expect(isFrozen(key)).toBe(true);
      expect(isPatchable(key)).toBe(false);
      expect(PATCHABLE_FIELDS).not.toContain(key);
    }
  });
});

describe('exprPlaceholderIssue', () => {
  it('accepts both legal matcher forms', () => {
    expect(exprPlaceholderIssue('fan_running{site_code=~"{{site_code}}"} == 0')).toBeNull();
    expect(exprPlaceholderIssue('up{section_code=~"{{section_code}}"} == 0')).toBeNull();
  });

  it('accepts an expression with no placeholder at all', () => {
    expect(exprPlaceholderIssue('node_load1 > 8')).toBeNull();
  });

  it('rejects a placeholder outside the matcher position', () => {
    // NormalizeExpr 先剥掉合法 matcher，再对剩余部分做
    // \{\{[a-zA-Z0-9_]+\}\} 检查；{{foo}} 落在 label 值里就会被拒。
    expect(exprPlaceholderIssue('rate(fan_running{{foo}}[5m]) > 0')).toBe('expr-placeholder');
    expect(exprPlaceholderIssue('{{site_code}}')).toBe('expr-placeholder');
  });

  it('rejects a matcher written without =~ or without double quotes', () => {
    // 后端正则要求 `=~"…"` 三个字符全在，少一个就落到「任意位置的占位符」分支。
    expect(exprPlaceholderIssue('up{site_code="{{site_code}}"} == 0')).toBe('expr-placeholder');
    expect(exprPlaceholderIssue("up{site_code=~'{{site_code}}'} == 0")).toBe('expr-placeholder');
    expect(exprPlaceholderIssue('up{site_code=~"{{section_code}}"} == 0')).toBeNull();
  });

  it('reports an unterminated token as unbalanced rather than a stray placeholder', () => {
    expect(exprPlaceholderIssue('up{site_code=~"{{site_code}"} == 0')).toBe('expr-unbalanced');
  });

  it('requires a non-blank expression', () => {
    expect(exprPlaceholderIssue('   ')).toBe('expr-required');
  });
});

describe('windowIssue', () => {
  it('accepts 0, blank, and both ends of 60..86400', () => {
    expect(windowIssue('')).toBeNull();
    expect(windowIssue('0')).toBeNull();
    expect(windowIssue('60')).toBeNull();
    expect(windowIssue('86400')).toBeNull();
  });

  it('rejects 30 — the boundary validateTemplateWindows refuses', () => {
    expect(windowIssue('30')).toBe('window-range');
    expect(windowIssue('59')).toBe('window-range');
    expect(windowIssue('86401')).toBe('window-range');
  });

  it('rejects non-integers and negatives', () => {
    expect(windowIssue('1.5')).toBe('window-number');
    expect(windowIssue('-60')).toBe('window-number');
    expect(windowIssue('5m')).toBe('window-number');
  });
});

describe('jsonIssue', () => {
  it('treats a blank column as "not set" — SaveRuleTemplate substitutes {} / []', () => {
    expect(jsonIssue('', 'object')).toBeNull();
    expect(jsonIssue('  ', 'number-array')).toBeNull();
  });

  it('rejects unparseable JSON before it can come back as a 400', () => {
    expect(jsonIssue('{a:1}', 'object')).toBe('json-syntax');
    expect(jsonIssue('{"a":1', 'object')).toBe('json-syntax');
  });

  it('enforces the shape each column is read back as', () => {
    expect(jsonIssue('[]', 'object')).toBe('json-object');
    expect(jsonIssue('{}', 'array')).toBe('json-array');
    expect(jsonIssue('[1,2]', 'number-array')).toBeNull();
    // 通知渠道最终被解析成数字切片，字符串元素在投递时才会炸。
    expect(jsonIssue('["1"]', 'number-array')).toBe('json-number-array');
  });
});

describe('validateDraft', () => {
  it('accepts a complete create draft', () => {
    const draft = {
      ...emptyDraft(),
      template_code: 'tunnel_fan_fault',
      expr_template: 'fan_running{site_code=~"{{site_code}}"} == 0',
    };
    expect(validateDraft(draft, 'create')).toEqual({});
  });

  it('rejects a template code outside [a-z0-9_]+ because it becomes part of rule_key', () => {
    const draft = {
      ...emptyDraft(),
      template_code: 'Tunnel-Fan',
      expr_template: 'fan_running{site_code=~"{{site_code}}"} == 0',
    };
    expect(validateDraft(draft, 'create').template_code).toBe('template-code-charset');
  });

  it('does not re-validate the immutable template code on an existing row', () => {
    // 编辑态下模板码只读；对一个历史遗留的、已不合规的值再报错只会让保存键永远灰着。
    const draft = { ...draftFromTemplate(STORED), template_code: 'Legacy Code' };
    expect(validateDraft(draft, 'update').template_code).toBeUndefined();
  });

  it('reports every failing editable field at once', () => {
    const draft = {
      ...emptyDraft(),
      template_code: '',
      expr_template: 'fan_running{{oops}}',
      // for_duration 仍可编辑且仍按 0 或 60..86400 校验（eval_window 已只读、不再校验）。
      for_duration_seconds: '30',
      notify_channel_ids_json: '{"a":1}',
    };
    const issues = validateDraft(draft, 'create');
    expect(issues.template_code).toBe('template-code-required');
    expect(issues.expr_template).toBe('expr-placeholder');
    expect(issues.for_duration_seconds).toBe('window-range');
    expect(issues.notify_channel_ids_json).toBe('json-array');
  });

  it('never validates a frozen field, so a legacy stored value cannot block save', () => {
    // 只读字段直接回显库里的值：即便历史数据不合规（例如 condition_json 是数组、
    // eval_window 是 30），也没有输入框能改它，报错只会把保存键永久按死。
    const draft = {
      ...draftFromTemplate(STORED),
      condition_json: '[]',
      eval_window_seconds: '30',
      default_actions_json: '{}',
    };
    expect(validateDraft(draft, 'update')).toEqual({});
  });
});

describe('bodyFromDraft', () => {
  it('sends the editable template on create and omits every frozen field', () => {
    const body = bodyFromDraft(draftFromTemplate(STORED), 'create');
    expect(body.template_code).toBe('tunnel_fan_fault');
    expect(body.resource_type).toBe('tunnel_device');
    // for_duration 是可编辑的，新建时照常发送（让提前录入的值落库）。
    expect(body.for_duration_seconds).toBe(120);
    expect(body.debounce_seconds).toBe(60);
    // 六个冻结字段一个都不发，交给 SaveRuleTemplate 的默认值。
    for (const frozen of FROZEN_KEYS) {
      expect(frozen in body).toBe(false);
    }
    // SaveRuleTemplate pins enabled=true ("bool zero value == omitted; create
    // enables"), so sending it could only mislead a reader of the request log.
    expect('enabled' in body).toBe(false);
  });

  it('sends every editable column on update, dropping identity and frozen fields', () => {
    const body = bodyFromDraft(draftFromTemplate(STORED), 'update');
    expect(body.name_zh).toBe('射流风机故障');
    expect(body.name_en).toBe('Jet fan fault');
    expect(body.level_code).toBe('P2');
    expect(body.metric_name).toBe('fan_running');
    expect(body.expr_template).toBe(STORED.expr_template);
    expect(body.for_duration_seconds).toBe(120);
    expect(body.debounce_seconds).toBe(60);
    expect(body.notify_channel_ids_json).toBe('[1]');
    expect(body.annotations_json).toBe('{}');
    expect(body.runbook_ref).toBe('docs/runbook/fan.md');
    expect(body.enabled).toBe(true);

    // 只读字段不出现在请求里：界面上改不了，请求里带着就是另一种不一致。
    for (const frozen of FROZEN_KEYS) {
      expect(frozen in body).toBe(false);
    }
    // 规则身份：template_code 变成 alert_rules.rule_key，resource_type 决定
    // 指标归属；后端即使收到也会忽略，前端干脆不发。
    for (const dropped of ['template_code', 'resource_type', 'mapped_severity'] as const) {
      expect(dropped in body).toBe(false);
    }
  });

  it('carries an explicit zero for_duration so the operator can turn it off', () => {
    // 0 是合法配置（validateTemplateWindows：0 或 60..86400），且 for_duration 仍
    // 可编辑，所以它必须出现在请求体里；省略就等于「改不回 0」。
    const body = bodyFromDraft({ ...draftFromTemplate(STORED), for_duration_seconds: '0' }, 'update');
    expect(body.for_duration_seconds).toBe(0);
    expect('for_duration_seconds' in body).toBe(true);
  });

  it('carries an explicit empty string so a column can be cleared', () => {
    const cleared = bodyFromDraft({
      ...draftFromTemplate(STORED),
      runbook_ref: '   ',
      annotations_json: '',
    }, 'update');
    expect(cleared.runbook_ref).toBe('');
    expect(cleared.annotations_json).toBe('');
    expect('runbook_ref' in cleared).toBe(true);
  });

  it('omits blank optional text on create so the back-end defaults apply', () => {
    const body = bodyFromDraft({ ...draftFromTemplate(STORED), runbook_ref: '   ' }, 'create');
    expect('runbook_ref' in body).toBe(false);
  });

  it('always carries enabled on update so a running template can be turned off', () => {
    // 后端用指针区分「没传」与「传了 false」；发 true 也不能被省略，否则
    // 一个本来停用的模板永远开不起来。
    const off = bodyFromDraft({ ...draftFromTemplate(STORED), enabled: false }, 'update');
    expect(off.enabled).toBe(false);
  });

});

describe('previewBodyFromDraft', () => {
  it('only carries the columns previewRuleTemplate merges, skipping the frozen eval window', () => {
    const body = previewBodyFromDraft(draftFromTemplate(STORED));
    // eval_window_seconds 是只读冻结字段，预览处理器本就保留库里那行，不必覆盖。
    expect(Object.keys(body).sort()).toEqual([
      'annotations_json',
      'debounce_seconds',
      'expr_template',
      'for_duration_seconds',
      'level_code',
      'notify_channel_ids_json',
    ]);
    expect(body.expr_template).toBe(STORED.expr_template);
  });
});
