import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { selectOption } from '@/test/select-option';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsFaDetail from './FaDetail';

// 功能体详情（FR-104 / T-10 的 ①②③④）。
//
// 断言只落在「不这么写就会错账」的地方：
//
//   1. D-04 的互斥必须在 UI 上**提前**挡住，而且提示要说人话：
//      已有子功能体 → 加设备入口禁用 + 说明「已由 N 个子功能体组成」；
//      已有设备成员 → 建子功能体入口禁用 + 说明「已挂 N 台设备」；
//      都不是节点   → 建子功能体入口禁用 + 说明「只有节点型可以有下级」。
//      （后端也会拒，但等到 400 才知道，运营会以为是系统故障。）
//   2. 现场确认的前置条件要在按钮上体现：min_required 大于组成件时确认按钮
//      必须禁用并说明原因，而不是点下去吃 400。
//   3. 确认之后整页只读：不是「按钮变灰但输入还能改」，是没有保存入口。
//   4. 冗余成员必须带冗余组，缺组时不发请求（后端必 400，发了只会让人重填）。
//   5. 模式改动被后端拒绝时，显示后端原文。
//
// 这些断言都能失败：把任一 guard 去掉，对应用例立刻红。

const FA_URL = '/api/v1/mechops/fa';
const TPL_URL = '/api/v1/mechops/fa/templates';
const RESOURCES_URL = '/api/v1/mechops/resources';
const SITES_URL = '/api/v1/mechops/sites';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';

type Row = Record<string, unknown>;

const tpl = (over: Row = {}): Row => ({
  code: 'tunnel_lighting_section',
  ord: 7,
  name_zh: '隧道照明段',
  name_en: 'Tunnel lighting section',
  fa_type: 'tunnel_lighting_section',
  pattern: 'segment',
  fa_level: 2,
  member_policy: 'resource',
  min_required: 2,
  redundancy_mode: 'none',
  criticality_weight: 4,
  kpi: ['可用率'],
  min_rule: '≥2/3 灯具回路',
  members: [],
  member_slots: 0,
  required_slots: 0,
  device_composable: true,
  ...over,
});

const faDetail = (over: Row = {}): Row => ({
  id: 12,
  fa_code: 'FA-TUNNEL-01',
  fa_type: 'tunnel',
  template_code: '',
  fa_level: 1,
  pattern: 'node',
  parent_fa_id: null,
  site_id: 1,
  site_code: 'SITE-T1',
  section_code: 'SEC-1',
  dom: 'dom-a',
  criticality_weight: 5,
  redundancy_mode: 'none',
  min_required: 1,
  state: 'unknown',
  state_reason: '',
  state_mode_override: '',
  confirmed_at: null,
  enabled: true,
  created_at: '2026-12-01T08:00:00Z',
  updated_at: '2026-12-02T09:30:00Z',
  members: [],
  ...over,
});

const memberRow = (over: Row = {}): Row => ({
  id: 1,
  fa_id: 12,
  resource_id: 101,
  member_role: 'required',
  redundancy_group: '',
  weight: 1,
  created_at: '2026-12-02T09:00:00Z',
  ...over,
});

const childRow = (over: Row = {}): Row => ({
  ...faDetail({
    id: 21, fa_code: 'FA-TUNNEL-LIGHT-S1', pattern: 'segment', fa_level: 2, parent_fa_id: 12,
  }),
  ...over,
});

const permissionPayload = (objs: string[]) => ({
  doms: ['dom-a'],
  objs,
  menu: [{ key: 'fa', path: '/mechops/functional-assets', obj_act: 'mechops:fa:list', can_read: true, can_write: true }],
});

async function click(el: HTMLElement) {
  await act(async () => {
    await userEvent.setup().click(el);
  });
}

/** renderDetail mounts the page at /mechops/functional-assets/12. */
async function renderDetail() {
  await act(async () => {
    render(
      <MemoryRouter initialEntries={['/mechops/functional-assets/12']}>
        <Routes>
          <Route path="/mechops/functional-assets/:id" element={<MeChopsFaDetail />} />
          <Route path="/mechops/functional-assets" element={<div>FA-LIST-PAGE</div>} />
        </Routes>
      </MemoryRouter>,
    );
  });
  // 首屏 5 个请求（详情 / 子功能体 / 设备 / 站点 / 模板目录）都在微任务里回来。
  await act(async () => {
    await new Promise((resolve) => { setTimeout(resolve, 0); });
  });
  await act(async () => {
    await new Promise((resolve) => { setTimeout(resolve, 0); });
  });
}

describe('mechops functional asset detail', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
    server.use(
      // 模板目录必须注册在 /fa/:id 之前：:id 会吃掉 "templates" 这一段。
      http.get(TPL_URL, () => HttpResponse.json({ items: [tpl()], total: 1 })),
      http.get(FA_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(RESOURCES_URL, () => HttpResponse.json({
        items: [{
          id: 101,
          resource_code: 'CAM-001',
          name: '车道摄像机 1',
          resource_type: 'camera',
          subtype: 'anpr',
          site_id: 1,
          site_code: 'SITE-T1',
          enabled: true,
        }],
        total: 1,
      })),
      http.get(SITES_URL, () => HttpResponse.json({
        items: [{
          id: 1, site_code: 'SITE-T1', name_zh: '青山隧道', name_en: 'Qingshan tunnel',
          site_type: 'tunnel', section_code: 'SEC-1', stake_number: '', dom: 'dom-a', enabled: true,
        }],
        total: 1,
      })),
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionPayload(['mechops:fa:list', 'mechops:fa:write']))),
    );
  });

  it('节点已由子功能体组成：加设备入口禁用，并说明原因（不抛错误码）', async () => {
    server.use(
      http.get(`${FA_URL}/:id`, () => HttpResponse.json(faDetail())),
      http.get(FA_URL, () => HttpResponse.json({ items: [childRow()], total: 1 })),
    );

    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    expect(screen.getByRole('combobox', { name: '台账设备' })).toBeDisabled();
    expect(screen.getByText(/已经由 1 个子功能体组成，不能再直接挂设备/)).toBeInTheDocument();
    // 反方向仍然可用：这个节点是「子功能体组成」的方向，只是它已有子件
    expect(screen.getByRole('button', { name: /建子功能体/ })).toBeEnabled();
    // 提示是给人看的，不能把 mechops.* 错误码甩出来
    expect(screen.queryByText(/mechops\./)).not.toBeInTheDocument();
  });

  it('节点已挂设备成员：建子功能体入口禁用，并说明先移除设备', async () => {
    server.use(
      http.get(`${FA_URL}/:id`, () => HttpResponse.json(faDetail({
        members: [memberRow(), memberRow({ id: 2, resource_id: 102 })],
      }))),
    );

    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    expect(screen.getByRole('button', { name: /建子功能体/ })).toBeDisabled();
    expect(screen.getByText(/已经挂了 2 台设备，不能再拆成子功能体/)).toBeInTheDocument();
    // 加设备的方向保持可用 —— 否则这个节点两条路都走不通
    expect(screen.getByRole('combobox', { name: '台账设备' })).toBeEnabled();
    expect(screen.queryByText(/mechops\./)).not.toBeInTheDocument();
  });

  it('非节点型：建子功能体入口禁用，并说明只有节点可以有下级', async () => {
    server.use(
      http.get(`${FA_URL}/:id`, () => HttpResponse.json(faDetail({
        pattern: 'segment', fa_type: 'tunnel_lighting_section', template_code: 'tunnel_lighting_section',
      }))),
    );

    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    expect(screen.getByRole('button', { name: /建子功能体/ })).toBeDisabled();
    expect(screen.getByText(/只有节点型功能体可以有下级/)).toBeInTheDocument();
    // 区段型该走设备这一条路
    expect(screen.getByRole('combobox', { name: '台账设备' })).toBeEnabled();
  });

  it('min_required 大于组成件：确认按钮禁用并说明会永远判故障', async () => {
    server.use(
      http.get(`${FA_URL}/:id`, () => HttpResponse.json(faDetail({
        min_required: 3,
        members: [memberRow()],
      }))),
    );

    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    const confirmButton = screen.getByRole('button', { name: '现场确认' });
    expect(confirmButton).toBeDisabled();
    expect(screen.getByText(/最少可用数是 3，但组成件只有 1 个/)).toBeInTheDocument();
    // 系统不能替人做决定：没有「强制确认」这种后门
    expect(screen.queryByRole('button', { name: /强制/ })).not.toBeInTheDocument();
  });

  it('满足条件时确认成功，之后整页只读且写明变更会记录', async () => {
    let confirmed = false;
    let confirmCalls = 0;
    server.use(
      http.get(`${FA_URL}/:id`, () => HttpResponse.json(faDetail({
        min_required: 1,
        members: [memberRow()],
        confirmed_at: confirmed ? '2026-12-03T10:00:00Z' : null,
      }))),
      http.post(`${FA_URL}/:id/confirm`, () => {
        confirmCalls += 1;
        confirmed = true;
        return HttpResponse.json(faDetail({ confirmed_at: '2026-12-03T10:00:00Z' }));
      }),
    );

    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    await click(screen.getByRole('button', { name: '现场确认' }));
    await waitFor(() => expect(confirmCalls).toBe(1));

    // 确认后：没有保存入口，参数输入全部禁用
    await waitFor(() => expect(screen.queryByRole('button', { name: '保存基本信息' })).not.toBeInTheDocument());
    expect(screen.getByLabelText('类型（fa_type）')).toBeDisabled();
    expect(screen.getByText('已现场确认，只读')).toBeInTheDocument();
    expect(screen.getByText(/记入资产变更流水（FR-105）/)).toBeInTheDocument();
  });

  it('冗余成员缺冗余组：不发请求，先要求补组', async () => {
    let posted: Row | null = null;
    server.use(
      http.get(`${FA_URL}/:id`, () => HttpResponse.json(faDetail())),
      http.post(`${FA_URL}/:id/members`, async ({ request }) => {
        posted = await request.json() as Row;
        return HttpResponse.json(memberRow());
      }),
    );

    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    await selectOption(await screen.findByRole('combobox', { name: '台账设备' }), 'CAM-001 车道摄像机 1');
    await selectOption(screen.getByRole('combobox', { name: '角色' }), '冗余（需分组）');
    await click(screen.getByRole('button', { name: '加入' }));

    // 一个请求都不发：后端对 redundant 缺组必 400，发了只会让人重填一遍
    expect(posted).toBeNull();
    expect(screen.getByText(/冗余成员必须填冗余组/)).toBeInTheDocument();

    // 补上冗余组之后再提交，请求体必须带上它
    await act(async () => {
      await userEvent.setup().type(screen.getByLabelText('冗余组'), 'rsu-a');
    });
    await click(screen.getByRole('button', { name: '加入' }));
    await waitFor(() => expect(posted).not.toBeNull());
    expect(posted).toMatchObject({ resource_id: 101, member_role: 'redundant', redundancy_group: 'rsu-a' });
  });

  it('模式改成不兼容时显示后端原文，且不假装保存成功', async () => {
    const refusal = 'invalid: mechops.invalid_argument: functional asset FA-TUNNEL-01 is composed of 2 child '
      + 'functional asset(s) and cannot be turned into a channel; only a node may hold child functional assets';
    let patched: Row | null = null;
    server.use(
      http.get(`${FA_URL}/:id`, () => HttpResponse.json(faDetail())),
      http.patch(`${FA_URL}/:id`, async ({ request }) => {
        patched = await request.json() as Row;
        return HttpResponse.json(
          { error: refusal, code: 'mechops.invalid_argument' },
          { status: 400 },
        );
      }),
    );

    await renderDetail();
    await screen.findByText('FA-TUNNEL-01');

    await click(screen.getByRole('button', { name: /通道型/ }));
    await click(screen.getByRole('button', { name: '保存基本信息' }));

    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('cannot be turned into a channel');
    expect(patched).toMatchObject({ pattern: 'channel' });
    // 没有成功提示：失败不能同时给出「已保存」
    expect(screen.queryByText('基本信息已保存。')).not.toBeInTheDocument();
  });
});
