import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import MeChopsTypes from './Types';

// 类型目录页的错误分流：400 invalid_argument 是确定性拒绝，卡片要显示服务端
// 原文并且不给重试按钮；500 才保留「稍后重试」+ 重试。断言落在文案与可点按钮
// 的数量上，不用 className。

const TYPES_URL = '/api/v1/mechops/resource-types';
const METRICS_URL = '/api/v1/mechops/metric-defs';
const RULES_URL = '/api/v1/mechops/rule-templates';
const VIEWS_URL = '/api/v1/mechops/views/templates';
const PROFILES_URL = '/api/v1/mechops/collect/profiles';
const RESOURCES_URL = '/api/v1/mechops/resources';

const resourceType = {
  id: 7,
  name: 'tunnel_device',
  display_name_zh: '隧道机电',
  display_name_en: 'Tunnel Device',
  category: 'field_device',
  icon_key: 'tunnel',
  status_source: 'edge_sample',
  spec_schema_json: '{}',
  subtype_defs_json: '["ventilation","fire"]',
  builtin: true,
  enabled: true,
  sort_order: 70,
};

describe('mechops type catalog error rendering', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    // EP-1 coverage panel reads five list endpoints on类型切换；每个用例都要有
    // handler，否则 MSW onUnhandledRequest:'error' 会刷错误。
    server.use(
      http.get(RULES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(VIEWS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(PROFILES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(RESOURCES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );
  });

  it('invalid argument: shows the server sentence and offers no retry', async () => {
    const refusal = 'invalid argument: category "field_devices" is not a known category';
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json(
        { error: refusal, code: 'mechops.invalid_argument' }, { status: 400 },
      )),
      http.get(METRICS_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChopsTypes />);

    // 目录卡与指标表两处空态都按拒绝口径渲染，所以原文可能出现两处。
    const rendered = await screen.findAllByText(refusal);
    expect(rendered.length).toBeGreaterThan(0);
    expect(screen.getAllByText('请求被拒绝').length).toBeGreaterThan(0);
    expect(screen.queryByText(/请稍后重试/)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    expect(screen.queryByText('目录为空')).not.toBeInTheDocument();
  });

  it('internal error: keeps the retry affordance', async () => {
    server.use(
      http.get(TYPES_URL, () => new HttpResponse('boom', { status: 500 })),
      http.get(METRICS_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChopsTypes />);

    // 目录卡与指标表两个区域都进入失败态，所以「加载失败」可能出现两处；
    // 重试按钮只属于页级卡片（表格内空态本来就没有 action）。
    expect((await screen.findAllByText('加载失败')).length).toBeGreaterThan(0);
    expect(screen.getAllByText(/接口调用失败，请稍后重试/).length).toBeGreaterThan(0);
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument();
    expect(screen.queryByText('请求被拒绝')).not.toBeInTheDocument();
  });

  it('renders the catalog and its subtypes when the request succeeds', async () => {
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json({ items: [resourceType], total: 1 })),
      http.get(METRICS_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChopsTypes />);

    expect(await screen.findByText('隧道机电')).toBeInTheDocument();
    expect(screen.queryByText('请求被拒绝')).not.toBeInTheDocument();
    expect(screen.queryByText('加载失败')).not.toBeInTheDocument();
  });
});

// FR-101 的「管理员新增类型」与 FR-302 的「按类型定义测点」在后端早已可用
// （POST /resource-types、POST /metric-defs），缺的是页面入口与 EP-1 缺口提示。
describe('mechops type catalog write flows', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json({ items: [resourceType], total: 1 })),
      http.get(METRICS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(RULES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(VIEWS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(PROFILES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(RESOURCES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );
  });

  it('names the missing EP-1 companions instead of claiming the type is ready', async () => {
    render(<MeChopsTypes />);

    expect(await screen.findByText(/EP-1 配套对象/)).toBeInTheDocument();
    // 四类配套对象都是 0 → 必须出现「仍未配置」的提示，不能只画一排 0。
    expect(screen.getByText(/还有配套对象未配置/)).toBeInTheDocument();
  });

  it('registers a new type and keeps the operator on the new type', async () => {
    let posted: Record<string, unknown> | null = null;
    server.use(http.post(TYPES_URL, async ({ request }) => {
      posted = (await request.json()) as Record<string, unknown>;
      return HttpResponse.json({ id: 99, name: String(posted.name), enabled: true, builtin: false });
    }));

    const user = userEvent.setup();
    render(<MeChopsTypes />);
    expect(await screen.findByText('隧道机电')).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByRole('button', { name: '新增类型' })); });
    await act(async () => { await user.type(screen.getByLabelText('类型键（name）'), 'toll_robot'); });
    await act(async () => { await user.type(screen.getByLabelText('中文名'), '收费机器人'); });
    await act(async () => { await user.click(screen.getByRole('button', { name: '登记' })); });

    await waitFor(() => expect(posted).not.toBeNull());
    expect(posted!.name).toBe('toll_robot');
    expect(posted!.display_name_zh).toBe('收费机器人');
    expect(posted!.category).toBe('field_device');
    expect(posted!.status_source).toBe('edge_sample');
    // 表单不再发送 enabled：Create 一律置 true（D-8）。
    expect(posted!.enabled).toBeUndefined();
    expect(await screen.findByRole('status')).toHaveTextContent(/toll_robot 已登记/);
  });

  it('composes the metric full name from the type key and the source field', async () => {
    let posted: Record<string, unknown> | null = null;
    server.use(http.post(METRICS_URL, async ({ request }) => {
      posted = (await request.json()) as Record<string, unknown>;
      return HttpResponse.json({ id: 5, ...posted });
    }));

    const user = userEvent.setup();
    render(<MeChopsTypes />);
    expect(await screen.findByText('隧道机电')).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByRole('button', { name: '新增指标' })); });
    await act(async () => { await user.type(screen.getByLabelText('采集字段'), 'cpu_usage_pct'); });
    await act(async () => { await user.type(screen.getByLabelText('单位'), '%'); });
    await act(async () => { await user.click(screen.getByRole('button', { name: '登记指标' })); });

    await waitFor(() => expect(posted).not.toBeNull());
    expect(posted!.resource_type).toBe('tunnel_device');
    // 全名由界面拼装：mechops_<type>_<metric>，operator 不必手打前缀。
    expect(posted!.metric_name).toBe('mechops_tunnel_device_cpu_usage_pct');
    expect(posted!.source_field).toBe('cpu_usage_pct');
    expect(posted!.unit).toBe('%');
  });

  it('surfaces a rejected registration verbatim and keeps the draft open', async () => {
    const refusal = 'invalid argument: name must match [a-z0-9_]+';
    server.use(http.post(TYPES_URL, () => HttpResponse.json(
      { error: refusal, code: 'mechops.invalid_argument' }, { status: 400 },
    )));

    const user = userEvent.setup();
    render(<MeChopsTypes />);
    expect(await screen.findByText('隧道机电')).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByRole('button', { name: '新增类型' })); });
    await act(async () => { await user.type(screen.getByLabelText('类型键（name）'), 'Toll-Robot'); });
    await act(async () => { await user.type(screen.getByLabelText('中文名'), '收费机器人'); });
    await act(async () => { await user.click(screen.getByRole('button', { name: '登记' })); });

    // 失败保留输入（draft 不清空），原文直接给出，不吞成通用错误。
    expect(await screen.findByRole('alert')).toHaveTextContent(refusal);
    expect((screen.getByLabelText('类型键（name）') as HTMLInputElement).value).toBe('Toll-Robot');
  });
});
