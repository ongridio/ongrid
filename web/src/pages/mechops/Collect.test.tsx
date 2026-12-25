import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import MeChopsCollect from './Collect';

// 采集配置页新增了两个入口：模板 CRUD 与目标创建。这里覆盖「目标创建」这条
// 主链路（模板 + 资产 + Edge → POST /collect/targets），断言渲染出的表单
// 文案、可选项与提交报文，不用 className。

const PROFILES_URL = '/api/v1/mechops/collect/profiles';
const TARGETS_URL = '/api/v1/mechops/collect/targets';
const HEALTH_URL = '/api/v1/mechops/collect/health';
const ADAPTERS_URL = '/api/v1/mechops/collect/adapters';
const TYPES_URL = '/api/v1/mechops/resource-types';
const RESOURCES_URL = '/api/v1/mechops/resources';
const EDGES_URL = '/api/v1/edges';

const profile = {
  id: 7,
  profile_code: 'camera_60s',
  name: '摄像机 60 秒',
  resource_type: 'camera',
  adapter_key: 'onvif',
  protocol: 'onvif',
  interval_seconds: 60,
  timeout_ms: 3000,
  retry_max: 1,
  spec_json: '{}',
  enabled: true,
  version: 1,
};

const resource = {
  id: 42,
  resource_code: 'CAM-K12-01',
  name: 'K12 入口摄像机',
  resource_type: 'camera',
  subtype: '',
  site_id: 2,
  site_code: 'G3-K12',
  section_code: 'G3',
  dom: 'dom:G3',
  status: 'unknown',
  reachability: 'unknown',
  health: 'unknown',
  availability: 'unknown',
  ip: '10.0.0.9',
  protocol: 'onvif',
  vendor: '',
  model: '',
  serial_no: '',
  owner_team: '',
  stake_number: '',
  props_json: '{}',
  enabled: true,
  created_at: '2026-12-06T09:00:00Z',
  updated_at: '2026-12-06T09:00:00Z',
};

/** baseHandlers wires every list the page loads on mount. */
function baseHandlers(overrides: { targets?: unknown[] } = {}) {
  return [
    http.get(PROFILES_URL, () => HttpResponse.json({ items: [profile], total: 1 })),
    http.get(TARGETS_URL, () => HttpResponse.json({ items: overrides.targets ?? [], total: 0 })),
    http.get(HEALTH_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(ADAPTERS_URL, () => HttpResponse.json({ items: [{ key: 'onvif', protocols: ['onvif'] }], total: 1 })),
    http.get(TYPES_URL, () => HttpResponse.json({
      items: [{
        id: 1, name: 'camera', display_name_zh: '摄像机', display_name_en: 'Camera',
        category: 'field_device', icon_key: 'camera', status_source: 'edge_sample',
        spec_schema_json: '{}', subtype_defs_json: '[]', builtin: true, enabled: true, sort_order: 1,
      }],
      total: 1,
    })),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: [resource], total: 1 })),
    http.get(EDGES_URL, () => HttpResponse.json({
      items: [{ id: 3, name: 'K12 收费站 Edge', status: 'online', roles: ['server'], access_key_id: 'k3', last_seen_at: null }],
      total: 1,
    })),
  ];
}

describe('mechops collection target creation', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('creates a target from profile + asset + edge and posts the trio', async () => {
    let posted: Record<string, unknown> | null = null;
    server.use(
      ...baseHandlers(),
      http.post(TARGETS_URL, async ({ request }) => {
        posted = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json({ id: 91, ...posted, state: 'stopped', generation: 1, enabled: true });
      }),
    );

    const user = userEvent.setup();
    render(<MeChopsCollect />);

    expect(await screen.findByText('摄像机 60 秒')).toBeInTheDocument();
    await act(async () => { await user.click(screen.getByRole('button', { name: '新建目标' })); });

    expect(await screen.findByText('新建采集目标')).toBeInTheDocument();
    // 三个必填控件都带可访问名称（Label → 控件的 aria-label 布局）。
    expect(screen.getByRole('combobox', { name: '采集模板' })).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: '资产' })).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Edge' })).toBeInTheDocument();
    // Edge 选项来自平台设备注册表，而不是自造的 mechops 端点。
    expect(screen.getByText('Edge 列表取自平台设备注册表。')).toBeInTheDocument();

    await act(async () => { await user.click(screen.getByRole('combobox', { name: '采集模板' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: '摄像机 60 秒 (camera)' })); });

    // 资产候选按模板类型过滤，一旦选中即把手填端点默认填成资产 IP。
    await act(async () => { await user.click(screen.getByRole('combobox', { name: '资产' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: 'CAM-K12-01 K12 入口摄像机 · G3-K12' })); });

    await act(async () => { await user.click(screen.getByRole('combobox', { name: 'Edge' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: 'K12 收费站 Edge (#3)' })); });

    await act(async () => { await user.click(screen.getByRole('button', { name: '保存' })); });

    await waitFor(() => expect(posted).not.toBeNull());
    expect(posted).toMatchObject({ profile_id: 7, resource_id: 42, edge_id: 3, endpoint: '10.0.0.9' });
    expect(await screen.findByText('采集目标已创建，等待代际下发')).toBeInTheDocument();
  });

  it('invalid argument: the server sentence replaces the retry advice', async () => {
    // 四个列表并行拉取，任一个 400 invalid_argument 就整页拒绝：服务端说明了
    // 原因，重试没有意义，所以卡片换原文、不给重试按钮。
    const refusal = 'invalid argument: protocol "onvif" is not allowed for type "tunnel_device"';
    server.use(
      http.get(PROFILES_URL, () => HttpResponse.json(
        { error: refusal, code: 'mechops.invalid_argument' }, { status: 400 },
      )),
      http.get(TARGETS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(HEALTH_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(ADAPTERS_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(RESOURCES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(EDGES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );

    render(<MeChopsCollect />);

    expect(await screen.findByText(refusal)).toBeInTheDocument();
    expect(screen.getByText('请求被拒绝')).toBeInTheDocument();
    expect(screen.queryByText(/请稍后重试/)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
    expect(screen.queryByText('加载失败')).not.toBeInTheDocument();
  });

  it('reports a 409 duplicate binding as a readable sentence', async () => {
    server.use(
      ...baseHandlers(),
      http.post(TARGETS_URL, () => HttpResponse.json(
        { error: 'resource 42 is already bound to profile 7', code: 'mechops.conflict' },
        { status: 409 },
      )),
    );

    const user = userEvent.setup();
    render(<MeChopsCollect />);

    await screen.findByText('摄像机 60 秒');
    await act(async () => { await user.click(screen.getByRole('button', { name: '新建目标' })); });

    await act(async () => { await user.click(screen.getByRole('combobox', { name: '采集模板' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: '摄像机 60 秒 (camera)' })); });
    await act(async () => { await user.click(screen.getByRole('combobox', { name: '资产' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: 'CAM-K12-01 K12 入口摄像机 · G3-K12' })); });
    await act(async () => { await user.click(screen.getByRole('combobox', { name: 'Edge' })); });
    await act(async () => { await user.click(await screen.findByRole('option', { name: 'K12 收费站 Edge (#3)' })); });

    await act(async () => { await user.click(screen.getByRole('button', { name: '保存' })); });

    expect(await screen.findByText('该资产在该 Edge 上已有采集目标，请勿重复绑定')).toBeInTheDocument();
    // 冲突不能把整页打成失败态。
    expect(screen.queryByText('加载失败')).not.toBeInTheDocument();
  });
});
