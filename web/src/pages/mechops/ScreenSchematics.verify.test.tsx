import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { FaDetailPanel } from './ScreenSchematics';
import { listSymptoms } from '@/api/mechops';
import type { ScreenFA, SymptomListItem } from '@/api/mechops';

// T-23 独立验证（QA 自建）：FaDetailPanel 里「该功能体的症状」区块的三条硬行为。
//
// 与既有 ScreenSchematics.test.tsx 互补：那份用 msw 走真实 fetch；这份把
// listSymptoms 换成受控 mock，好处是能**精确数调用次数**并安全地用 fake timer
// 推进 30s（msw 依赖真实 socket/timer，和 fake timer 混用会挂）。
//
// 钉的三条：
//  ① 懒加载只发一次：面板挂载 1 次；推进 30s + 用"新 fa 对象（同 id）"重渲染后
//     仍是 1 次。（大屏每 30s 用新 payload 重渲染，详情面板不该跟着轮询重拉。）
//  ② 403 不给重试按钮（重试永远会再失败）。
//  ③ 非 403 失败（500 / 网络错误）**给**重试按钮，且重试真的再发一次请求。

vi.mock('@/api/mechops', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/mechops')>();
  // 只替换 listSymptoms；faultFamilyLabel 等保持真实实现。
  return { ...actual, listSymptoms: vi.fn() };
});

const mockListSymptoms = vi.mocked(listSymptoms);

function fa(over: Partial<ScreenFA> = {}): ScreenFA {
  return {
    id: 1, fa_code: 'FA-1', fa_type: 'tunnel_lighting_segment',
    name_zh: '隧道照明段', name_en: 'Tunnel lighting',
    pattern: 'segment', fa_level: 2, site_id: 1, site_code: 'TUN-1',
    section_code: 'SEC-1', state: 'normal', criticality_weight: 3,
    stake_number: 'K12+300',
    members: [],
    ...over,
  };
}

function symptom(over: Partial<SymptomListItem> = {}): SymptomListItem {
  return {
    id: 9001,
    fa_id: 42,
    fault_family: 'unreachable',
    level: 'P1',
    title: '功能体症状 · unreachable',
    status: 'open',
    first_fired_at: '2026-12-12T08:00:00+08:00',
    last_fired_at: new Date(Date.now() - 3 * 60_000).toISOString(),
    event_count: 1,
    evidence_count: 3,
    resolved_at: null,
    ...over,
  };
}

function renderPanel(faOver: Partial<ScreenFA> = {}) {
  return render(
    <MemoryRouter>
      <FaDetailPanel fa={fa(faOver)} onClose={vi.fn()} />
    </MemoryRouter>,
  );
}

describe('T-23 symptom drill-down (independent)', () => {
  beforeEach(() => {
    mockListSymptoms.mockReset();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('lazy-loads once and does NOT refetch after a 30s tick + new-object rerender', async () => {
    mockListSymptoms.mockResolvedValue({ items: [symptom()], total: 1 });

    const { rerender } = renderPanel({ id: 42 });
    // 挂载即发一次（懒加载跟随面板）。
    expect(await screen.findByText('失联')).toBeInTheDocument();
    expect(mockListSymptoms).toHaveBeenCalledTimes(1);
    // 请求带 fa_id=42 与 page_size=20。
    // 上一行已断言调用次数为 1，这里的取参安全；断言非空是为了过 tsc 的 noUncheckedIndexedAccess。
    const arg = mockListSymptoms.mock.calls[0]![0]!;
    expect(arg.fa_id).toBe(42);
    expect(arg.page_size).toBe(20);

    // 模拟大屏 30s 轮询：推进 30s（组件内没有定时器，故仅推进时间），
    // 然后用**新的 fa 对象**（同 id）重渲染 —— 这正是轮询那一刻的形状。
    vi.useFakeTimers();
    act(() => {
      vi.advanceTimersByTime(30_000);
    });
    rerender(
      <MemoryRouter>
        <FaDetailPanel fa={fa({ id: 42, state: 'down' })} onClose={vi.fn()} />
      </MemoryRouter>,
    );
    await act(async () => {});

    // 依赖 fa.id 而非 fa 对象：30s 后不重拉，仍只 1 次。
    expect(mockListSymptoms).toHaveBeenCalledTimes(1);
    expect(screen.getByText('失联')).toBeInTheDocument();
  });

  it('on 403 shows the permission copy and offers NO retry button', async () => {
    mockListSymptoms.mockRejectedValue({ status: 403, code: 'mechops.forbidden' });

    renderPanel();
    expect(await screen.findByText('没有查看症状的权限')).toBeInTheDocument();
    // 403 ≠ 加载失败；也不给一个永远会再失败的重试按钮。
    expect(screen.queryByText('症状加载失败')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '重试' })).not.toBeInTheDocument();
  });

  it('on 500 shows a retry button, and retrying really re-sends the request', async () => {
    mockListSymptoms.mockRejectedValueOnce({ status: 500 });

    renderPanel();
    expect(await screen.findByText('症状加载失败')).toBeInTheDocument();
    const retry = screen.getByRole('button', { name: '重试' });
    expect(retry).toBeInTheDocument();
    expect(mockListSymptoms).toHaveBeenCalledTimes(1);

    // 重试：换上成功响应，点一下应再发一次并渲染出行。
    mockListSymptoms.mockResolvedValueOnce({ items: [symptom({ evidence_count: 6 })], total: 1 });
    await userEvent.click(retry);
    expect(await screen.findByText(/收敛 6 条/)).toBeInTheDocument();
    expect(mockListSymptoms).toHaveBeenCalledTimes(2);
    expect(screen.queryByText('症状加载失败')).not.toBeInTheDocument();
  });

  it('on a network error (non-403) still offers the retry button', async () => {
    mockListSymptoms.mockRejectedValue(new Error('network down'));

    renderPanel();
    expect(await screen.findByText('症状加载失败')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument();
    expect(screen.queryByText('没有查看症状的权限')).not.toBeInTheDocument();
  });
});
