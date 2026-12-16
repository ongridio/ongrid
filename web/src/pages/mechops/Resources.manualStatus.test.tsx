import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { clearMechopsPermissions } from '@/store/mechopsPermissions';
import MeChopsResources from './Resources';

// 资产台账的人工置态（PATCH /status/manual，权限 mechops:status:manual）。
//
// 断言落在三件运维真正在乎的事情上：按钮给的是「标记」还是「解除」、请求体里
// status 到底是 maintenance 还是 unknown、失败时用户看到的是不是能行动的话。

const TYPES_URL = '/api/v1/mechops/resource-types';
const TREE_URL = '/api/v1/mechops/sites/tree';
const RESOURCES_URL = '/api/v1/mechops/resources';
const PERMISSIONS_URL = '/api/v1/mechops/permissions/me';
const MANUAL_STATUS_URL = '/api/v1/mechops/status/manual';

type Row = {
  id: number; resource_code: string; name: string; resource_type: string; subtype: string;
  site_id: number; site_code: string; section_code: string; dom: string;
  status: string; last_seen_at: string | null; enabled: boolean;
};

function row(id: number, code: string, name: string, status: string): Row {
  return {
    id, resource_code: code, name, resource_type: 'tunnel_device', subtype: 'ventilation',
    site_id: 2, site_code: 'G3-YTS', section_code: 'G3', dom: 'dom:G3',
    status, last_seen_at: null, enabled: true,
  };
}

/** permissionsPayload grants every read key plus mechops:status:manual. */
function permissionsPayload(canManual: boolean) {
  return {
    doms: ['dom:G3'],
    objs: [
      'mechops:resources:list', 'mechops:resources:write',
      ...(canManual ? ['mechops:status:manual'] : []),
    ],
    menu: [
      { key: 'resources', path: '/mechops/resources', obj_act: 'mechops:resources:list', can_read: true, can_write: true },
    ],
  };
}

/**
 * wiring mounts the three read endpoints plus /permissions/me. `rows` is
 * mutable so a successful PATCH can be reflected by the next list fetch, the
 * way the real manager persists it.
 */
function wiring(rows: Row[], opts: { onStatus?: () => Response } = {}) {
  const patches: unknown[] = [];
  server.use(
    http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
    http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionsPayload(true))),
    http.get(RESOURCES_URL, () => HttpResponse.json({ items: rows, total: rows.length })),
    http.patch(MANUAL_STATUS_URL, async ({ request }) => {
      const body = (await request.json()) as { resource_id: number; status: string; reason: string };
      patches.push(body);
      if (opts.onStatus) return opts.onStatus();
      const target = rows.find((r) => r.id === body.resource_id);
      if (target) target.status = body.status;
      return HttpResponse.json({
        resource_id: body.resource_id, status: body.status, reason_code: 'manual',
        reason_detail: body.reason, source: 'manual', observed_at: '', last_change_at: '',
        consecutive_failures: 0, generation: 1,
      });
    }),
  );
  return patches;
}

/** rowOf locates one asset row by its resource code. */
function rowOf(code: string): HTMLElement {
  const tr = screen.getByText(code).closest('tr');
  if (!tr) throw new Error(`no row for ${code}`);
  return tr as HTMLElement;
}

async function renderPage() {
  await act(async () => { render(<MemoryRouter><MeChopsResources /></MemoryRouter>); });
}

describe('mechops manual status from the asset ledger', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    clearMechopsPermissions();
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
  });

  it('在线行给「标记维护」，维护中的行给「解除维护」', async () => {
    wiring([row(1, 'TD-G3-001', '射流风机 1#', 'online'), row(2, 'TD-G3-002', '射流风机 2#', 'maintenance')]);

    await renderPage();

    expect(await screen.findByRole('button', { name: '标记维护 TD-G3-001' })).toBeEnabled();
    expect(screen.getByRole('button', { name: '解除维护 TD-G3-002' })).toBeEnabled();
  });

  it('标记维护提交 resource_id / status / reason，状态列立刻变维护中', async () => {
    const rows = [row(1, 'TD-G3-001', '射流风机 1#', 'online')];
    const patches = wiring(rows);

    await renderPage();

    await act(async () => {
      await userEvent.click(await screen.findByRole('button', { name: '标记维护 TD-G3-001' }));
    });
    // 面板必须如实说明「不会自动过期」，否则运维会以为它自己会恢复。
    expect(screen.getByText(/没有自动过期/)).toBeInTheDocument();

    await act(async () => {
      await userEvent.type(
        screen.getByRole('textbox', { name: '操作理由（必填）' }),
        'K12+300 更换电源模块',
      );
    });
    await act(async () => {
      await userEvent.click(screen.getByRole('button', { name: '确认标记维护' }));
    });

    await waitFor(() => expect(patches).toHaveLength(1));
    expect(patches[0]).toEqual({
      resource_id: 1, status: 'maintenance', reason: 'K12+300 更换电源模块',
    });
    // 成功提示 + 状态列都反映新状态（行内断言，不受其它行干扰）。
    expect(await screen.findByText(/已把 TD-G3-001 标记为维护中/)).toBeInTheDocument();
    await waitFor(() => expect(within(rowOf('TD-G3-001')).getByText('维护中')).toBeInTheDocument());
    // 面板收起来了，按钮语义也跟着变成「解除维护」。
    expect(screen.queryByRole('button', { name: '确认标记维护' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '解除维护 TD-G3-001' })).toBeInTheDocument();
  });

  it('解除维护传 unknown，把判定交还采集而不是谎报在线', async () => {
    const rows = [row(2, 'TD-G3-002', '射流风机 2#', 'maintenance')];
    const patches = wiring(rows);

    await renderPage();

    await act(async () => {
      await userEvent.click(await screen.findByRole('button', { name: '解除维护 TD-G3-002' }));
    });
    // 解除后的语义必须说清楚：先未知、由采集重判，不是立刻在线。
    expect(screen.getByText(/状态先置为「未知」/)).toBeInTheDocument();
    await act(async () => {
      await userEvent.type(screen.getByRole('textbox', { name: '操作理由（必填）' }), '电源模块已换好');
    });
    await act(async () => {
      await userEvent.click(screen.getByRole('button', { name: '确认解除维护' }));
    });

    await waitFor(() => expect(patches).toHaveLength(1));
    expect(patches[0]).toEqual({ resource_id: 2, status: 'unknown', reason: '电源模块已换好' });
    // 'online' 是本测试的核心反面：若实现改成置回 online，这里会失败。
    expect(patches[0]).not.toMatchObject({ status: 'online' });
  });

  it('理由为空时在前端拦住，不发请求', async () => {
    const patches = wiring([row(1, 'TD-G3-001', '射流风机 1#', 'online')]);

    await renderPage();

    await act(async () => {
      await userEvent.click(await screen.findByRole('button', { name: '标记维护 TD-G3-001' }));
    });
    await act(async () => {
      await userEvent.click(screen.getByRole('button', { name: '确认标记维护' }));
    });

    expect(await screen.findByText(/请填写操作理由/)).toBeInTheDocument();
    expect(patches).toHaveLength(0);
  });

  it('403 时说明缺哪个权限，并保留已填的理由', async () => {
    wiring([row(1, 'TD-G3-001', '射流风机 1#', 'online')], {
      onStatus: () => HttpResponse.json({ error: 'forbidden', code: 'mechops.forbidden' }, { status: 403 }),
    });

    await renderPage();

    await act(async () => {
      await userEvent.click(await screen.findByRole('button', { name: '标记维护 TD-G3-001' }));
    });
    await act(async () => {
      await userEvent.type(screen.getByRole('textbox', { name: '操作理由（必填）' }), '更换电源模块');
    });
    await act(async () => {
      await userEvent.click(screen.getByRole('button', { name: '确认标记维护' }));
    });

    expect(await screen.findByText(/没有人工置态权限（mechops:status:manual）/)).toBeInTheDocument();
    // 失败不能清空输入：用户改权限后还要能直接重提。
    expect(screen.getByRole('textbox', { name: '操作理由（必填）' })).toHaveValue('更换电源模块');
  });

  it('400 显示服务端原话而不是通用文案', async () => {
    const refusal = 'invalid argument: reason is required';
    wiring([row(1, 'TD-G3-001', '射流风机 1#', 'online')], {
      onStatus: () => HttpResponse.json({ error: refusal, code: 'mechops.invalid_argument' }, { status: 400 }),
    });

    await renderPage();

    await act(async () => {
      await userEvent.click(await screen.findByRole('button', { name: '标记维护 TD-G3-001' }));
    });
    await act(async () => {
      await userEvent.type(screen.getByRole('textbox', { name: '操作理由（必填）' }), 'x');
    });
    await act(async () => {
      await userEvent.click(screen.getByRole('button', { name: '确认标记维护' }));
    });

    expect(await screen.findByText(refusal)).toBeInTheDocument();
  });

  it('没有 mechops:status:manual 时按钮禁用并说明原因', async () => {
    server.use(
      http.get(TYPES_URL, () => HttpResponse.json({ items: [], total: 0 })),
      http.get(TREE_URL, () => HttpResponse.json({ items: [] })),
      http.get(RESOURCES_URL, () => HttpResponse.json({
        items: [row(1, 'TD-G3-001', '射流风机 1#', 'online')], total: 1,
      })),
      http.get(PERMISSIONS_URL, () => HttpResponse.json(permissionsPayload(false))),
    );

    await renderPage();

    const button = await screen.findByRole('button', { name: '标记维护 TD-G3-001' });
    await waitFor(() => expect(button).toBeDisabled());
    expect(button).toHaveAttribute('title', '当前账号没有 mechops:status:manual 权限');
  });
});
