import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { selectOption } from '@/test/select-option';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import FaTemplateApply from './FaTemplateApply';

// 模板套用（T-10 的 ③）——「选了一个注定失败的模板」这一格。
//
// 为什么单独一个文件：FunctionalAssets.test.tsx 与 FaDetail.test.tsx 都没碰过
// 模板目录 → 槽位 → instantiate 这条链，而它是本任务的主线（PRD 附录 B 的
// 18 类模板）。
//
// 后端的硬事实（biz/mechops/fa_template_uc.go:135-152 + fa_uc.go:191-197，
// 我用 fake 仓库实跑确认过）：
//   InstantiateFaTemplate 的层级取模板层级，然后走 CreateFA → checkFAParent；
//   没有 parent_fa_id 时要求 fa_level == FaLevelMin(1)，否则
//   `invalid argument: a level-2 functional asset needs a parent`（400）。
// 附录 B 的 18 类模板里有 7 类声明 FaLevel: 2（gantry_group / comm_ring /
// distribution_loop / ups_system / tunnel_lighting_segment /
// tunnel_ventilation_segment / tunnel_fire_zone）。
//
// 所以「没有父节点」时列出二级模板，就是让运营点一个必然 400 的按钮：
// 请求本身没有任何成功的可能，唯一作用是拿一条英文 400 当提示。

const TPL_URL = '/api/v1/mechops/fa/templates';
const INSTANTIATE_URL = `${TPL_URL}/:code/instantiate`;
const RESOURCES_URL = '/api/v1/mechops/resources';

type Row = Record<string, unknown>;

const tpl = (over: Row = {}): Row => ({
  code: 'toll_lane',
  ord: 1,
  name_zh: '收费车道',
  name_en: 'Toll lane',
  fa_type: 'toll_lane',
  pattern: 'channel',
  fa_level: 1,
  member_policy: 'resource',
  min_required: 1,
  redundancy_mode: 'none',
  criticality_weight: 3,
  kpi: ['可用率'],
  min_rule: '≥1',
  members: [
    { label: '车道控制器', resource_type: 'lane_device', subtype: 'lane_controller', role: 'required', qty: 1, weight: 1 },
  ],
  member_slots: 1,
  required_slots: 1,
  device_composable: true,
  ...over,
});

/** L2 template: instantiating it without a parent is a guaranteed 400. */
const l2tpl = (): Row => tpl({
  code: 'tunnel_lighting_segment',
  ord: 11,
  name_zh: '隧道照明段',
  name_en: 'Tunnel lighting segment',
  fa_type: 'tunnel_lighting_segment',
  pattern: 'segment',
  fa_level: 2,
  min_required: 2,
});

/** real backend refusal, copied from InstantiateFaTemplate → CreateFA → checkFAParent. */
const NO_PARENT_REFUSAL =
  'invalid argument: a level-2 functional asset needs a parent';

async function renderApply(props: { parentFaId?: number }) {
  await act(async () => {
    render(
      <FaTemplateApply
        siteId={1}
        siteCode="SITE-T1"
        canWrite
        parentFaId={props.parentFaId}
        onCreated={() => {}}
      />,
    );
  });
  await act(async () => { await new Promise((resolve) => { setTimeout(resolve, 0); }); });
  await act(async () => { await new Promise((resolve) => { setTimeout(resolve, 0); }); });
}

describe('mechops FA template apply', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
    useAuth.setState({ token: 'test-token', refreshToken: null, email: 'op@example.com', role: 'user' });
    server.use(
      http.get(TPL_URL, () => HttpResponse.json({ items: [tpl(), l2tpl()], total: 2 })),
      http.get(RESOURCES_URL, () => HttpResponse.json({ items: [], total: 0 })),
    );
  });

  it('没有父节点时选二级模板：不发注定 400 的请求，而是当场说明要先建父节点', async () => {
    const posts: Row[] = [];
    server.use(
      http.post(INSTANTIATE_URL, async ({ request }) => {
        const body = await request.json() as Row;
        posts.push(body);
        // 真实后端：无 parent_fa_id + 二级模板 → 400（已实跑确认）
        if (!body.parent_fa_id) {
          return HttpResponse.json(
            { error: NO_PARENT_REFUSAL, code: 'mechops.invalid_argument' },
            { status: 400 },
          );
        }
        return HttpResponse.json({ fa: { id: 9, fa_code: 'X' }, members: [], slots: [], missing_required: 0 });
      }),
    );

    await renderApply({});

    await selectOption(await screen.findByRole('combobox', { name: '模板' }), '11. 隧道照明段');
    await act(async () => {
      await userEvent.setup().type(screen.getByLabelText('功能体编码'), 'FA-LIGHT-S1');
    });
    await act(async () => {
      await userEvent.setup().click(screen.getByRole('button', { name: '按模板创建实例' }));
    });

    // ① 一个请求都不该发：这个组合后端必然拒绝，前端已经知道答案
    expect(posts).toHaveLength(0);
    // ② 说明必须是给人看的中文，不是把 400 甩出来
    expect(screen.getByText(/需要先有父节点|只能在父功能体下创建|二级模板/)).toBeInTheDocument();
    expect(screen.queryByText(/needs a parent/)).not.toBeInTheDocument();
  });

  it('有父节点时二级模板可用（不能把正常路径一起拦掉）', async () => {
    let posted: Row | null = null;
    server.use(
      http.post(INSTANTIATE_URL, async ({ request }) => {
        posted = await request.json() as Row;
        return HttpResponse.json({ fa: { id: 9, fa_code: 'FA-LIGHT-S1' }, members: [], slots: [], missing_required: 0 });
      }),
    );

    await renderApply({ parentFaId: 12 });

    await selectOption(await screen.findByRole('combobox', { name: '模板' }), '11. 隧道照明段');
    await act(async () => {
      await userEvent.setup().type(screen.getByLabelText('功能体编码'), 'FA-LIGHT-S1');
    });
    await act(async () => {
      await userEvent.setup().click(screen.getByRole('button', { name: '按模板创建实例' }));
    });

    await waitFor(() => expect(posted).not.toBeNull());
    expect(posted).toMatchObject({ fa_code: 'FA-LIGHT-S1', parent_fa_id: 12, site_id: 1 });
  });
});
