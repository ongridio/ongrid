import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { server } from '@/test/msw-server';
import type { CostView, OrderDetail, SLAView, WorkOrder } from '@/api/mechops';
import { CostPanel, formatCents } from './CostPanel';

// T-40：成本与 SLA 面板。覆盖四件事，每件都能独立坏：
//   1. 四列分开显示（合成一个数就回答不了"钱花在哪"）；
//   2. null 渲染成「—」而不是 ¥0.00（把"还没记"显示成"没花钱"是这页最坏的错）；
//   3. 待补录的 blocker 要说人话（费率未配置 ≠ 金额未填）；
//   4. 只提交操作员真正填过的列（PATCH 的"缺键=不动"是服务端契约）。

const COST_URL = '/api/v1/mechops/orders/7/cost';

const order = {
  id: 7,
  order_no: 'WO-20261213-0001',
  title: 'K12 入口摄像机离线',
  level_code: 'P2',
  status: 'closed',
  section_code: 'G3',
  review_json: '{}',
  created_at: '2026-12-13T01:00:00Z',
} as unknown as WorkOrder;

const costIncomplete: CostView = {
  labor_minutes: 90,
  labor_rate_cent: 5000,
  labor_cost_cent: 7500,
  parts_cost_cent: null,
  contractor_cost_cent: 0,
  downtime_minutes: 40,
  downtime_loss_rate_cent: null,
  downtime_loss_cent: null,
  cost_known_cent: 7500,
  cost_total_cent: null,
  cost_complete: false,
  rate_missing: true,
  blockers: ['parts_cost_missing', 'downtime_rate_missing'],
};

const slaBreached: SLAView = {
  state: 'breached',
  sla_minutes: 120,
  sla_due_at: '2026-12-13T03:00:00Z',
  elapsed_minutes: 185,
  remaining_minutes: -65,
  escalated: true,
  sla_escalated_at: '2026-12-13T03:05:00Z',
  disagreement: false,
};

function detail(over: Partial<OrderDetail> = {}): OrderDetail {
  return { order, events: [], cost: costIncomplete, sla: slaBreached, ...over };
}

beforeEach(() => server.resetHandlers());

describe('formatCents', () => {
  it('null 是「—」而不是 ¥0.00', () => {
    expect(formatCents(null)).toBe('—');
    expect(formatCents(undefined)).toBe('—');
    expect(formatCents(0)).toBe('¥0.00');
  });
});

describe('CostPanel', () => {
  it('四列分开显示，未知的列不冒充 0', () => {
    render(<CostPanel detail={detail()} events={[]} canWrite={false} onSaved={() => {}} />);

    expect(screen.getByText('人工')).toBeInTheDocument();
    expect(screen.getByText('备件')).toBeInTheDocument();
    expect(screen.getByText('外委')).toBeInTheDocument();
    expect(screen.getByText('停机损失')).toBeInTheDocument();

    // 人工 = 90 分钟 × ¥50.00 = ¥75.00；备件与停机损失为 null → 破折号。
    expect(screen.getByText('¥75.00')).toBeInTheDocument();
    expect(screen.getAllByText('—').length).toBeGreaterThanOrEqual(2);
    // 外委是**显式 0**（服务端记了"确实没花"），不是 null —— 它必须显示 ¥0.00。
    // 这一条和上面那条合起来才是完整的契约：null 与 0 在界面上不能长一样。
    expect(screen.getAllByText('¥0.00')).toHaveLength(1);
  });

  it('待补录把 blocker 说成人话', () => {
    render(<CostPanel detail={detail()} events={[]} canWrite={false} onSaved={() => {}} />);
    const banner = screen.getByText(/成本待补录/);
    expect(banner).toHaveTextContent('备件金额未填');
    expect(banner).toHaveTextContent('停机损失费率未配置');
  });

  it('超时工单标红并给出已用时长', () => {
    render(<CostPanel detail={detail()} events={[]} canWrite={false} onSaved={() => {}} />);
    expect(screen.getByText('已超时')).toBeInTheDocument();
    expect(screen.getByText(/已超时（已用 185 分钟）/)).toBeInTheDocument();
    expect(screen.getByText('已升级')).toBeInTheDocument();
  });

  it('SLA 无法判定时说明原因，而不是留空', () => {
    render(
      <CostPanel
        detail={detail({ sla: { ...slaBreached, state: 'unknown', unknown_reason: 'source_missing', remaining_minutes: null, elapsed_minutes: null } })}
        events={[]}
        canWrite={false}
        onSaved={() => {}}
      />,
    );
    expect(screen.getByText('无法判定')).toBeInTheDocument();
    expect(screen.getByText(/故障起点不可考/)).toBeInTheDocument();
  });

  it('只提交填过的列，空输入框不算"金额为 0"', async () => {
    const user = userEvent.setup();
    let body: Record<string, unknown> | null = null;
    server.use(
      http.patch(COST_URL, async ({ request }) => {
        body = (await request.json()) as Record<string, unknown>;
        return HttpResponse.json(costIncomplete);
      }),
    );

    let saved = 0;
    render(<CostPanel detail={detail()} events={[]} canWrite onSaved={() => { saved += 1; }} />);

    await user.type(screen.getByLabelText('工时（分钟）'), '45');
    await user.type(screen.getByLabelText('外委（元）'), '12.34');
    await user.click(screen.getByRole('button', { name: '保存成本' }));

    await waitFor(() => expect(body).not.toBeNull());
    expect(body).toEqual({ labor_minutes: 45, contractor_cost_cent: 1234 });
    expect(body).not.toHaveProperty('parts_cost_cent');
    await waitFor(() => expect(saved).toBe(1));
  });

  it('一个成本列都没填时不发请求', async () => {
    const user = userEvent.setup();
    let called = 0;
    server.use(
      http.patch(COST_URL, () => {
        called += 1;
        return HttpResponse.json(costIncomplete);
      }),
    );
    render(<CostPanel detail={detail()} events={[]} canWrite onSaved={() => {}} />);
    await user.click(screen.getByRole('button', { name: '保存成本' }));
    await new Promise((r) => setTimeout(r, 30));
    expect(called).toBe(0);
  });

  it('409 费率未配置时说清去哪儿补，而不是"保存失败"', async () => {
    const user = userEvent.setup();
    server.use(
      http.patch(COST_URL, () =>
        HttpResponse.json({ code: 'mechops.cost_rate_missing', message: 'rate missing' }, { status: 409 }),
      ),
    );
    render(<CostPanel detail={detail()} events={[]} canWrite onSaved={() => {}} />);
    await user.type(screen.getByLabelText('工时（分钟）'), '30');
    await user.click(screen.getByRole('button', { name: '保存成本' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('费率未配置');
  });

  it('领件记录从事件链里筛出来', () => {
    render(
      <CostPanel
        detail={detail()}
        events={[
          { id: 1, order_id: 7, event_type: 'note', from_status: '', to_status: '', actor_name: '', source: '', note: '普通备注', created_at: '2026-12-13T02:00:00Z' },
          { id: 2, order_id: 7, event_type: 'part_issued', from_status: '', to_status: '', actor_name: '', source: '', note: '领用 2 个光模块', created_at: '2026-12-13T02:10:00Z' },
        ]}
        canWrite={false}
        onSaved={() => {}}
      />,
    );
    const block = screen.getByText('领件记录').parentElement as HTMLElement;
    expect(within(block).getByText('领用 2 个光模块')).toBeInTheDocument();
    expect(within(block).queryByText('普通备注')).not.toBeInTheDocument();
  });
});
