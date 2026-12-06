import { describe, expect, it } from 'vitest';
import type { RuleTemplate } from '@/api/mechops';
import {
  bodyFromDraft, draftFromTemplate, emptyDraft, exprPlaceholderIssue, jsonIssue,
  previewBodyFromDraft, validateDraft, windowIssue,
} from './ruleTemplateDraft';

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

  it('reports every failing field at once', () => {
    const draft = {
      ...emptyDraft(),
      template_code: '',
      expr_template: 'fan_running{{oops}}',
      eval_window_seconds: '30',
      notify_channel_ids_json: '{"a":1}',
    };
    const issues = validateDraft(draft, 'create');
    expect(issues.template_code).toBe('template-code-required');
    expect(issues.expr_template).toBe('expr-placeholder');
    expect(issues.eval_window_seconds).toBe('window-range');
    expect(issues.notify_channel_ids_json).toBe('json-array');
  });
});

describe('bodyFromDraft', () => {
  it('sends the whole template on create', () => {
    const body = bodyFromDraft(draftFromTemplate(STORED), 'create');
    expect(body.template_code).toBe('tunnel_fan_fault');
    expect(body.resource_type).toBe('tunnel_device');
    expect(body.condition_json).toBe('{"for":"5m"}');
    expect(body.eval_window_seconds).toBe(300);
    expect(body.join_mode).toBe('all');
    expect(body.scope_type).toBe('global');
    expect(body.default_actions_json).toBe('[]');
    // SaveRuleTemplate pins enabled=true ("bool zero value == omitted; create
    // enables"), so sending it could only mislead a reader of the request log.
    expect('enabled' in body).toBe(false);
  });

  it('drops every column PATCH silently ignores', () => {
    const body = bodyFromDraft(draftFromTemplate(STORED), 'update');
    // UpdateRuleTemplate copies exactly these onto the stored row.
    expect(body.name_zh).toBe('射流风机故障');
    expect(body.name_en).toBe('Jet fan fault');
    expect(body.level_code).toBe('P2');
    expect(body.metric_name).toBe('fan_running');
    expect(body.expr_template).toBe(STORED.expr_template);
    expect(body.debounce_seconds).toBe(60);
    expect(body.notify_channel_ids_json).toBe('[1]');
    expect(body.annotations_json).toBe('{}');
    expect(body.runbook_ref).toBe('docs/runbook/fan.md');
    expect(body.enabled).toBe(true);

    for (const dropped of [
      'template_code', 'resource_type', 'condition_json', 'eval_window_seconds',
      'for_duration_seconds', 'join_mode', 'suppress_key', 'scope_type',
      'default_actions_json', 'mapped_severity',
    ] as const) {
      expect(dropped in body).toBe(false);
    }
  });

  it('always carries enabled on update so a running template can be turned off', () => {
    // 后端用 `patch.Enabled != cur.Enabled` 判断是否翻转；省略就等于永远关不掉。
    const off = bodyFromDraft({ ...draftFromTemplate(STORED), enabled: false }, 'update');
    expect(off.enabled).toBe(false);
  });

  it('omits blank optional text so PATCH leaves the stored value alone', () => {
    const body = bodyFromDraft({ ...draftFromTemplate(STORED), runbook_ref: '   ' }, 'update');
    expect('runbook_ref' in body).toBe(false);
  });
});

describe('previewBodyFromDraft', () => {
  it('only carries the columns previewRuleTemplate merges', () => {
    const body = previewBodyFromDraft(draftFromTemplate(STORED));
    expect(Object.keys(body).sort()).toEqual([
      'annotations_json',
      'debounce_seconds',
      'eval_window_seconds',
      'expr_template',
      'for_duration_seconds',
      'level_code',
      'notify_channel_ids_json',
    ]);
    expect(body.expr_template).toBe(STORED.expr_template);
  });
});
