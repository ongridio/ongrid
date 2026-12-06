import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import MeChopsRuleTemplates from './RuleTemplates';

// 告警规则模板页。断言全部落在渲染出的文案与真实请求体/参数上，不用 className：
// 类名换主题就失效，也证明不了运维看到什么、后端收到什么。
//
// 后端契约以
//   internal/manager/server/mechops/handler_alert_order.go（list/create/update/
//   preview/instantiate/delete）
//   internal/manager/biz/mechops/rule_compile.go（NormalizeExpr / Compile /
//   validateTemplateWindows）
// 为准，条目标题里写明覆盖哪一条。

const TEMPLATES_URL = '/api/v1/mechops/rule-templates';
const TYPES_URL = '/api/v1/mechops/resource-types';
const LEVELS_URL = '/api/v1/mechops/alert-levels';

const TEMPLATE_DISPATCHED = {
  id: 3,
  template_code: 'tunnel_fan_fault',
  name_zh: '射流风机故障',
  name_en: 'Jet fan fault',
  resource_type: 'tunnel_device',
  level_code: 'P2',
  metric_name: 'fan_running',
  expr_template: 'fan_running{site_code=~"{{site_code}}"} == 0',
  condition_json: '{}',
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

const TEMPLATE_DRAFTED = {
  ...TEMPLATE_DISPATCHED,
  id: 4,
  template_code: 'camera_offline',
  name_zh: '摄像机离线',
  name_en: 'Camera offline',
  metric_name: 'up',
  expr_template: 'up{section_code=~"{{section_code}}"} == 0',
  generated_rule_id: null,
  enabled: false,
  version: 1,
};

const TYPES = [
  {
    id: 7, name: 'tunnel_device', display_name_zh: '隧道机电', display_name_en: 'Tunnel Device',
    category: 'field_device', icon_key: 'tunnel', status_source: 'edge_sample', spec_schema_json: '{}',
    subtype_defs_json: '[]', builtin: true, enabled: true, sort_order: 70,
  },
];

const LEVELS = [
  { level_code: 'P1', name_zh: '致命', name_en: 'Critical', mapped_severity: 'critical', priority: 1, color_token: 'red', default_sla_minutes: 15, enabled: true },
  { level_code: 'P2', name_zh: '严重', name_en: 'Major', mapped_severity: 'warning', priority: 2, color_token: 'amber', default_sla_minutes: 30, enabled: true },
  { level_code: 'P3', name_zh: '一般', name_en: 'Minor', mapped_severity: 'info', priority: 3, color_token: 'sky', default_sla_minutes: 120, enabled: true },
  { level_code: 'P4', name_zh: '提示', name_en: 'Info', mapped_severity: 'info', priority: 4, color_token: 'emerald', default_sla_minutes: 480, enabled: true },
];

/** catalogHandlers wires the two read-only catalogs the page loads on mount. */
function catalogHandlers() {
  return [
    http.get(TYPES_URL, () => HttpResponse.json({ items: TYPES, total: TYPES.length })),
    http.get(LEVELS_URL, () => HttpResponse.json({ items: LEVELS, total: LEVELS.length })),
  ];
}

/**
 * renderPage mounts the page and lets the mount-time fetches settle inside act,
 * so the "not wrapped in act(...)" noise does not bury real warnings.
 */
async function renderPage() {
  await act(async () => { render(<MeChopsRuleTemplates />); });
}

/**
 * previewPanel scopes an assertion to the compiled-rule card: rule_key and the
 * expression both also appear in the table (the table shows the compiled
 * rule_key for a dispatched row), so an unscoped getByText finds two nodes.
 */
function previewPanel(): HTMLElement {
  const heading = screen.getByRole('heading', { name: '编译预览' });
  const panel = heading.closest('section');
  if (!panel) throw new Error('the compiled-rule card is not on screen');
  return panel as HTMLElement;
}

/**
 * openCreateFromHeader clicks the page-header create button. In the empty state
 * the card offers the same action (design language: 页头已有入口不意味着卡片内
 * 省略入口), so the name legitimately matches two buttons.
 */
async function openCreateFromHeader(user: ReturnType<typeof userEvent.setup>) {
  const [headerButton] = screen.getAllByRole('button', { name: '新建规则模板' });
  await act(async () => { await user.click(headerButton); });
}

/**
 * openRowMenu opens the per-row 「更多操作」 menu. The four row actions live in
 * one menu because four inline icon buttons widened the action column to 184px
 * and pushed 「启用」/「是否已下发」 out of view at 1280 — the real control is
 * clicked here, never a hidden input.
 */
async function openRowMenu(user: ReturnType<typeof userEvent.setup>) {
  await act(async () => {
    await user.click(screen.getByRole('button', { name: '更多操作' }));
  });
  await screen.findByRole('menu');
}

/** invalidArgument is the manager's 400 envelope. */
function invalidArgument(message: string) {
  return HttpResponse.json(
    { error: message, code: 'mechops.invalid_argument' },
    { status: 400 },
  );
}

describe('mechops rule template list', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('renders the dispatched and not-dispatched states from generated_rule_id', async () => {
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({
        items: [TEMPLATE_DISPATCHED, TEMPLATE_DRAFTED],
        total: 2,
      })),
    );

    await renderPage();

    // 模板码、名称、表达式都要在列表里，且表达式是模板原文（未编译）。
    expect(await screen.findByText('tunnel_fan_fault')).toBeInTheDocument();
    expect(screen.getByText('射流风机故障')).toBeInTheDocument();
    expect(screen.getByText('fan_running{site_code=~"{{site_code}}"} == 0')).toBeInTheDocument();

    // generated_rule_id 有值 → 已下发。编译出的 rule_key（Compile:
    // "mechops_" + template_code）在悬停说明里，不占列宽。
    expect(screen.getByText('已下发')).toBeInTheDocument();
    expect(screen.getByTitle('已下发为告警规则 mechops_tunnel_fan_fault')).toBeInTheDocument();

    // generated_rule_id 为 null → 未下发，且不能凭空给出一个 rule_key。
    expect(screen.getByText('未下发')).toBeInTheDocument();
    expect(screen.queryByTitle('已下发为告警规则 mechops_camera_offline')).not.toBeInTheDocument();

    // 启用状态按后端字段渲染，不按 generated_rule_id 推断。
    expect(screen.getByText('已启用')).toBeInTheDocument();
    expect(screen.getByText('已停用')).toBeInTheDocument();

    // 九列在 1280 下要放下，级别列因此只渲染级别码（颜色 + 码），完整名称在
    // title 里；断言这一点，免得有人换成完整 label 又把英文表头挤出容器。
    // 两个夹具模板都是 P2，所以两行各一个紧凑 chip。
    expect(screen.getAllByTitle('P2 严重')).toHaveLength(2);
    expect(screen.queryByText('P2 严重')).not.toBeInTheDocument();
  });

  it('sends resource_type and level_code to the list endpoint and no unsupported filter', async () => {
    const calls: URLSearchParams[] = [];
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, ({ request }) => {
        calls.push(new URL(request.url).searchParams);
        return HttpResponse.json({ items: [TEMPLATE_DISPATCHED], total: 1 });
      }),
    );

    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('tunnel_fan_fault')).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByRole('combobox', { name: '按级别筛选' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: 'P2 严重' })); });

    await waitFor(() => expect(calls.length).toBeGreaterThan(1));
    expect(calls.at(-1)?.get('level_code')).toBe('P2');
    // GET /rule-templates 只认 page / page_size / resource_type / level_code；
    // 多发的参数会被忽略，断言「没发」比断言「发了」更能锁住契约。
    expect(calls.at(-1)?.get('q')).toBeNull();
    expect(calls.at(-1)?.get('enabled')).toBeNull();
  });
});

describe('mechops rule template expression validation', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  /**
   * 覆盖 NormalizeExpr 的占位符约束：只有
   * site_code=~"{{site_code}}" / section_code=~"{{section_code}}" 合法，
   * 其他位置的 {{…}} 一律 400。前端提前拦，保存与预览都禁用。
   */
  it('flags a stray placeholder inline and disables save and preview', async () => {
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );

    const user = userEvent.setup();
    await renderPage();

    await waitFor(() => expect(screen.getAllByRole('button', { name: '新建规则模板' }).length).toBeGreaterThan(0));
    await openCreateFromHeader(user);

    const create = await screen.findByRole('button', { name: '创建模板' });
    expect(create).toBeDisabled();

    await act(async () => {
      await user.type(screen.getByLabelText('模板码'), 'tunnel_fan_fault');
    });
    const expr = screen.getByLabelText('表达式模板');
    await act(async () => {
      await user.click(expr);
      // 占位符出现在 label 值位置（不是 matcher），后端会 400。
      await user.paste('rate(fan_running{{foo}}[5m]) > 0');
    });

    expect(await screen.findByText(
      '占位符只能写成 site_code=~"{{site_code}}" 或 section_code=~"{{section_code}}"',
    )).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '创建模板' })).toBeDisabled();
    expect(screen.getByRole('button', { name: '预览编译结果' })).toBeDisabled();

    // 改成合法形态后放行，且不再有行内提示。
    await act(async () => {
      await user.clear(expr);
      await user.click(expr);
      await user.paste('fan_running{site_code=~"{{site_code}}"} == 0');
    });
    await waitFor(() => expect(screen.queryByText(
      '占位符只能写成 site_code=~"{{site_code}}" 或 section_code=~"{{section_code}}"',
    )).not.toBeInTheDocument());
    expect(screen.getByRole('button', { name: '创建模板' })).toBeEnabled();
  });

  /**
   * 覆盖 validateTemplateWindows：0 或 60..86400。评测窗口现在是只读冻结字段
   * （不参与运行），能编辑且同样受此约束的是「持续时间」。30 秒是非法区间，必须
   * 在前端拦下，否则会白丢一次 round trip 和整个表单。
   */
  it('keeps the eval window read-only and rejects a 30-second for-duration', async () => {
    const posts: unknown[] = [];
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(TEMPLATES_URL, async ({ request }) => {
        posts.push(await request.json());
        return HttpResponse.json(TEMPLATE_DRAFTED);
      }),
    );

    const user = userEvent.setup();
    await renderPage();
    await waitFor(() => expect(screen.getAllByRole('button', { name: '新建规则模板' }).length).toBeGreaterThan(0));
    await openCreateFromHeader(user);

    await act(async () => {
      await user.type(screen.getByLabelText('模板码'), 'tunnel_fan_fault');
      await user.click(screen.getByLabelText('表达式模板'));
      await user.paste('fan_running{site_code=~"{{site_code}}"} == 0');
    });

    // 评测窗口只读：值可见但不可输入。
    const evalWindow = screen.getByLabelText('评测窗口（秒）');
    expect(evalWindow).toHaveAttribute('readonly');

    const duration = screen.getByLabelText('持续时间（秒）');
    expect(duration).toBeEnabled();
    await act(async () => {
      await user.clear(duration);
      await user.type(duration, '30');
    });

    expect(await screen.findByText('只能是 0（表示不启用）或 60~86400 秒')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '创建模板' })).toBeDisabled();
    expect(posts).toHaveLength(0);

    // 60 是闭区间下界，必须放行。
    await act(async () => {
      await user.clear(duration);
      await user.type(duration, '60');
    });
    await waitFor(() => expect(screen.getByRole('button', { name: '创建模板' })).toBeEnabled());
  });
});

describe('mechops rule template create', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  /**
   * 新建只发可编辑的列。六个冻结字段（condition_json / eval_window_seconds /
   * join_mode / scope_type / suppress_key / default_actions_json）不发，交给
   * SaveRuleTemplate 的默认值。enabled 不发 —— SaveRuleTemplate 把它钉成 true。
   * 持续时间仍可编辑，故照常出现在新建体里。
   */
  it('posts the editable columns on create and omits every frozen field', async () => {
    let posted: Record<string, unknown> | null = null;
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.post(TEMPLATES_URL, async ({ request }) => {
        posted = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json(TEMPLATE_DRAFTED);
      }),
    );

    const user = userEvent.setup();
    await renderPage();
    await waitFor(() => expect(screen.getAllByRole('button', { name: '新建规则模板' }).length).toBeGreaterThan(0));
    await openCreateFromHeader(user);

    // 冻结字段在新建表单里也是禁用态，值可见但不可编辑。
    expect(screen.getByLabelText('条件 JSON')).toHaveAttribute('readonly');
    expect(screen.getByLabelText('评测窗口（秒）')).toHaveAttribute('readonly');
    expect(screen.getByLabelText('抑制键')).toHaveAttribute('readonly');
    expect(screen.getByLabelText('默认处置动作')).toHaveAttribute('readonly');
    // join_mode / scope_type 是 Select：只读即禁用。
    expect(screen.getByRole('combobox', { name: '关联模式' })).toBeDisabled();
    expect(screen.getByRole('combobox', { name: '作用域' })).toBeDisabled();
    // 可编辑的窗口仍在。
    expect(screen.getByLabelText('持续时间（秒）')).toBeEnabled();
    expect(screen.getByLabelText('去抖窗口（秒）')).toBeEnabled();

    await act(async () => {
      await user.type(screen.getByLabelText('模板码'), 'tunnel_fan_fault');
      await user.type(screen.getByLabelText('中文名称'), '射流风机故障');
      await user.click(screen.getByLabelText('表达式模板'));
      await user.paste('fan_running{site_code=~"{{site_code}}"} == 0');
    });
    await act(async () => {
      await user.click(screen.getByRole('combobox', { name: '资源类型' }));
    });
    await act(async () => {
      await user.click(await screen.findByRole('option', { name: '隧道机电' }));
    });

    // suppress_key 是只读派生值：新建时显示的就是后端将落库的 <type>:<code>，
    // 而不是一个与真实保存结果不一致的空框。
    expect(screen.getByLabelText('抑制键')).toHaveValue('tunnel_device:tunnel_fan_fault');

    const submit = screen.getByRole('button', { name: '创建模板' });
    expect(submit).toBeEnabled();
    await act(async () => { await user.click(submit); });

    await waitFor(() => expect(posted).not.toBeNull());
    expect(posted).toMatchObject({
      template_code: 'tunnel_fan_fault',
      name_zh: '射流风机故障',
      resource_type: 'tunnel_device',
      level_code: 'P3',
      expr_template: 'fan_running{site_code=~"{{site_code}}"} == 0',
      for_duration_seconds: 0,
      debounce_seconds: 0,
      notify_channel_ids_json: '[]',
      annotations_json: '{}',
    });
    const sent = (posted ?? {}) as Record<string, unknown>;
    for (const frozen of [
      'condition_json',
      'eval_window_seconds',
      'join_mode',
      'scope_type',
      'suppress_key',
      'default_actions_json',
    ]) {
      expect(Object.keys(sent)).not.toContain(frozen);
    }
    expect(Object.keys(sent)).not.toContain('enabled');
    expect(await screen.findByText(/规则模板已创建并默认启用/)).toBeInTheDocument();
  });
});

describe('mechops rule template preview', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  /**
   * 预览成功时展示编译后的 PromQL。Compile 把占位符替换成 .*，所以断言的是
   * 替换后的文本，而不是模板原文 —— 这正是运维要看的东西。
   */
  it('shows the compiled PromQL returned by the preview endpoint', async () => {
    const compiled = {
      rule_key: 'mechops_tunnel_fan_fault',
      kind: 'metric_raw',
      name: '射流风机故障',
      source_type: 'custom',
      join_mode: 'all',
      expr: 'fan_running{site_code=~".*"} == 0',
      conditions_json: { expr: 'fan_running{site_code=~".*"} == 0' },
      severity: 'warning',
      labels_json: { mechops_priority: 'P2', mechops_template: 'tunnel_fan_fault', mechops_level: 'P2' },
      annotations_json: {},
      notify_channel_ids_json: '[1]',
      notify_window_seconds: 60,
      notify_min_fires: 1,
      scope_type: 'global',
      enabled: false,
      runbook_url: 'docs/runbook/fan.md',
    };
    let previewBody: unknown = null;
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [TEMPLATE_DISPATCHED], total: 1 })),
      http.post(`${TEMPLATES_URL}/3/preview`, async ({ request }) => {
        previewBody = await request.json();
        return HttpResponse.json(compiled);
      }),
    );

    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('tunnel_fan_fault')).toBeInTheDocument();

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '预览编译结果' }));
    });

    expect(await screen.findByText('fan_running{site_code=~".*"} == 0')).toBeInTheDocument();
    const panel = previewPanel();
    expect(within(panel).getByText('mechops_tunnel_fan_fault')).toBeInTheDocument();
    expect(within(panel).getByText('warning')).toBeInTheDocument();
    expect(within(panel).getByText('射流风机故障')).toBeInTheDocument();
    // 表内预览用的是空覆盖体：编译库里那一行，不掺草稿。
    expect(previewBody).toEqual({});
  });

  /**
   * 编译失败必须是「展示后端原文 + 不给重试按钮」。isInvalidArgument 为真时
   * PageEmpty / 预览面板都会去掉重试，因为同样的编译重试一次也是同样的 400。
   */
  it('shows the server sentence verbatim and offers no retry on a 400 preview', async () => {
    const message = 'placeholders are only allowed as site_code=~"{{site_code}}" or section_code=~"{{section_code}}"';
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [TEMPLATE_DISPATCHED], total: 1 })),
      http.post(`${TEMPLATES_URL}/3/preview`, () => invalidArgument(message)),
    );

    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('tunnel_fan_fault')).toBeInTheDocument();

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '预览编译结果' }));
    });

    expect(await screen.findByText('编译被拒绝')).toBeInTheDocument();
    expect(screen.getByText(message)).toBeInTheDocument();
    // 确定性拒绝不提供重试；页面上的「刷新」是列表级动作，不属于编译器重试。
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
  });
});

describe('mechops rule template update', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  /**
   * 六个冻结字段在编辑态是只读的，且 PATCH 请求体里一个都不带 ——
   * 「界面上不能改、请求里却带着」本身就是另一种不一致。同时验证只读说明文案
   * 可见，以及唯一可编辑的窗口 for_duration 仍会随请求发出。
   */
  it('renders the frozen columns read-only, never patches them, but still patches for_duration', async () => {
    let patched: Record<string, unknown> | null = null;
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [TEMPLATE_DISPATCHED], total: 1 })),
      http.patch(`${TEMPLATES_URL}/3`, async ({ request }) => {
        patched = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json(TEMPLATE_DISPATCHED);
      }),
    );

    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('tunnel_fan_fault')).toBeInTheDocument();

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '编辑模板' }));
    });

    // 身份列仍然只读。
    expect(await screen.findByLabelText('模板码')).toHaveAttribute('readonly');

    // 六个冻结字段：值可见但不可编辑。
    expect(screen.getByLabelText('条件 JSON')).toHaveAttribute('readonly');
    expect(screen.getByLabelText('评测窗口（秒）')).toHaveAttribute('readonly');
    expect(screen.getByLabelText('抑制键')).toHaveAttribute('readonly');
    expect(screen.getByLabelText('默认处置动作')).toHaveAttribute('readonly');
    expect(screen.getByRole('combobox', { name: '关联模式' })).toBeDisabled();
    expect(screen.getByRole('combobox', { name: '作用域' })).toBeDisabled();

    // 只读说明文案可见（断言关键短语，不用 className）。
    expect(screen.getByText(/仅作文档记录：编译时会被/)).toBeInTheDocument();
    expect(screen.getByText(/不参与运行：查询窗口请直接写在表达式里/)).toBeInTheDocument();
    expect(screen.getByText(/不参与运行：当前每条规则只有一个表达式/)).toBeInTheDocument();
    expect(screen.getByText(/不参与运行：生成的告警固定按资源粒度/)).toBeInTheDocument();
    expect(screen.getByText(/告警削峰按去重键分组/)).toBeInTheDocument();
    expect(screen.getByText(/告警触发自动建单尚未接线/)).toBeInTheDocument();

    // for_duration 可编辑，带「当前版本不生效」徽章与替代写法说明。
    expect(screen.getByText('当前版本不生效')).toBeInTheDocument();
    expect(screen.getByText(/min_over_time\(\(mechops_fan_running == 0\)\[5m:\]\) == 1/)).toBeInTheDocument();
    const duration = screen.getByLabelText('持续时间（秒）');
    expect(duration).toBeEnabled();
    await act(async () => {
      await user.clear(duration);
      await user.type(duration, '600');
    });

    await act(async () => {
      await user.click(screen.getByRole('button', { name: '保存' }));
    });

    await waitFor(() => expect(patched).not.toBeNull());
    expect(patched).toMatchObject({
      for_duration_seconds: 600,
      debounce_seconds: 60,
    });
    const sent = (patched ?? {}) as Record<string, unknown>;
    for (const frozen of [
      'condition_json',
      'eval_window_seconds',
      'join_mode',
      'scope_type',
      'suppress_key',
      'default_actions_json',
    ]) {
      expect(Object.keys(sent)).not.toContain(frozen);
    }
    expect(Object.keys(sent)).not.toContain('template_code');
    expect(Object.keys(sent)).not.toContain('resource_type');
  });

  /**
   * 保存只写模板。已下发的模板改完若不重新下发，alert_rules 里跑的还是旧编译
   * 结果，所以保存成功必须同时说清「需要重新下发」，不能只报一个 绿色的
   * 「已保存」。
   */
  it('warns that a dispatched rule needs re-dispatching after a save', async () => {
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [TEMPLATE_DISPATCHED], total: 1 })),
      http.patch(`${TEMPLATES_URL}/3`, () => HttpResponse.json(TEMPLATE_DISPATCHED)),
    );

    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('tunnel_fan_fault')).toBeInTheDocument();

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '编辑模板' }));
    });
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '保存' }));
    });

    expect(await screen.findByText(/仍在跑旧的编译结果：请重新下发才会生效/)).toBeInTheDocument();
    expect(screen.getByText(/mechops_tunnel_fan_fault/)).toBeInTheDocument();
  });

  /**
   * 未下发的模板保存后不该出现「重新下发」的告警——那是假消息。
   */
  it('does not claim a stale rule when the template was never dispatched', async () => {
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [TEMPLATE_DRAFTED], total: 1 })),
      http.patch(`${TEMPLATES_URL}/4`, () => HttpResponse.json(TEMPLATE_DRAFTED)),
    );

    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('camera_offline')).toBeInTheDocument();

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '编辑模板' }));
    });
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '保存' }));
    });

    expect(await screen.findByText(/该模板尚未下发，可以先预览编译结果再下发/)).toBeInTheDocument();
    expect(screen.queryByText(/仍在跑旧的编译结果/)).not.toBeInTheDocument();
  });
});

describe('mechops rule template delete', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  /**
   * DeleteRuleTemplate 先停用镜像规则再软删模板，所以确认框必须说清「规则行
   * 保留但停用」，而不是让运维以为连规则一起没了，也不是「什么都没发生」。
   */
  it('explains that a dispatched rule is disabled but kept before deleting', async () => {
    let deleted = 0;
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [TEMPLATE_DISPATCHED], total: 1 })),
      http.delete(`${TEMPLATES_URL}/3`, () => {
        deleted += 1;
        return HttpResponse.json({ ok: true });
      }),
    );

    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('已下发')).toBeInTheDocument();

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '删除模板' }));
    });

    expect(await screen.findByText(/删除会先把 mechops_tunnel_fan_fault 置为停用/)).toBeInTheDocument();
    expect(screen.getByText(/规则行保留在告警规则里，不再参与评测/)).toBeInTheDocument();

    // 取消不能执行动作。
    await act(async () => {
      await user.click(screen.getByRole('button', { name: '取消' }));
    });
    expect(deleted).toBe(0);

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '删除模板' }));
    });
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '确认' }));
    });

    await waitFor(() => expect(deleted).toBe(1));
    expect(await screen.findByText('规则模板已删除')).toBeInTheDocument();
  });
});

describe('mechops rule template dispatch', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  /**
   * 下发要二次确认（会写真实告警规则），成功后展示 rule_key 与「新建 / 更新」，
   * 并刷新列表让「是否已下发」翻面。
   */
  it('confirms, reports created vs updated, and refreshes the dispatched column', async () => {
    let listCalls = 0;
    let dispatched = false;
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => {
        listCalls += 1;
        const row = dispatched ? { ...TEMPLATE_DRAFTED, generated_rule_id: 92 } : TEMPLATE_DRAFTED;
        return HttpResponse.json({ items: [row], total: 1 });
      }),
      http.post(`${TEMPLATES_URL}/4/instantiate`, () => {
        dispatched = true;
        return HttpResponse.json({
          rule_id: 92,
          rule_key: 'mechops_camera_offline',
          created: true,
          compiled: null,
        });
      }),
    );

    const user = userEvent.setup();
    await renderPage();

    expect(await screen.findByText('未下发')).toBeInTheDocument();
    const before = listCalls;

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '下发为告警规则' }));
    });

    // 二次确认说明会写一条真实规则。
    expect(await screen.findByText(/会在告警规则中创建或更新 mechops_camera_offline 这一条真实规则/)).toBeInTheDocument();
    await act(async () => {
      await user.click(screen.getByRole('button', { name: '确认' }));
    });

    expect(await screen.findByText('已下发：新建告警规则 mechops_camera_offline')).toBeInTheDocument();
    await waitFor(() => expect(screen.getByText('已下发')).toBeInTheDocument());
    expect(screen.queryByText('未下发')).not.toBeInTheDocument();
    expect(listCalls).toBeGreaterThan(before);
  });

  it('shows the server sentence verbatim and offers no retry on a 400 dispatch', async () => {
    const message = 'eval_window_seconds must be 0 or within 60..86400';
    server.use(
      ...catalogHandlers(),
      http.get(TEMPLATES_URL, () => HttpResponse.json({ items: [TEMPLATE_DRAFTED], total: 1 })),
      http.post(`${TEMPLATES_URL}/4/instantiate`, () => invalidArgument(message)),
    );

    const user = userEvent.setup();
    await renderPage();
    expect(await screen.findByText('未下发')).toBeInTheDocument();

    await openRowMenu(user);
    await act(async () => {
      await user.click(screen.getByRole('menuitem', { name: '下发为告警规则' }));
    });
    await act(async () => {
      await user.click(await screen.findByRole('button', { name: '确认' }));
    });

    expect(await screen.findByText(message)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    // 失败后仍未下发，不能用「成功」文案糊过去。
    expect(screen.getByText('未下发')).toBeInTheDocument();
  });
});
