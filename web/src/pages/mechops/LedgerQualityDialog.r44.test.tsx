// r44 / P1-05（A10）—— 抽检列表的判定率 + 「暂定」徽标（T06）。
//
// 设计 §7.4 的一条断言：行内出现「判定率 2/111（1.8%）」与「暂定」徽标；
// `provisional=false` 的行没有「暂定」。
//
// 为什么这条要单独立一个用例：2/111 判成 50% 与 111/111 判成 50% 是两个完全
// 不同的事实 —— 只看准确率会把前者当结论（P1-05 报的就是这个）。
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import { server } from '@/test/msw-server';
import { LedgerQualityDialog } from './LedgerQualityDialog';

const CHECKS_URL = '/api/v1/mechops/ledger-checks';

const check = (id: number, code: string, stats?: Record<string, unknown>) => ({
  id, check_code: code, period: '2026-12', random_seed: 7, state: 'draft',
  created_at: '2026-12-16T10:00:00+08:00',
  ...(stats ? { stats } : {}),
});

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
});

describe('r44 ledger check list stats', () => {
  it('shows the judged rate and the provisional badge only where it applies', async () => {
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({
        items: [
          // 2/111 判定 → 判定率 1.8% → 暂定。
          check(12, 'LC-1216', {
            correct: 1, wrong: 1, pending: 109, decided: 2, accuracy: 50, accuracy_set: true,
            total: 111, judged_rate: 0.018, provisional: true,
          }),
          // 全判完（判定率 1.0）→ 不打暂定。
          check(13, 'LC-1217', {
            correct: 96, wrong: 4, pending: 0, decided: 100, accuracy: 96, accuracy_set: true,
            total: 100, judged_rate: 1, provisional: false,
          }),
        ],
        total: 2,
      })),
    );

    render(<LedgerQualityDialog canWrite={false} onClose={() => {}} />);

    // ① 判定率（PRD 的原话："判定率 2/111（1.8%）"）。
    expect(await screen.findByText('判定率 2/111（1.8%）')).toBeInTheDocument();
    // ② 暂定徽标只挂在 2/111 那一行上。
    const provisionalBadges = screen.getAllByText('暂定');
    expect(provisionalBadges).toHaveLength(1);

    const items = screen.getAllByRole('listitem');
    const pendingRow = items.find((li) => li.textContent?.includes('LC-1216'))!;
    const decidedRow = items.find((li) => li.textContent?.includes('LC-1217'))!;
    expect(pendingRow.textContent).toContain('暂定');
    expect(decidedRow.textContent).not.toContain('暂定');
    expect(decidedRow.textContent).toContain('判定率 100/100（100.0%）');

    // ③ `stats` 缺失（老后端）时回落旧的准确率渲染，不炸。
    server.use(
      http.get(CHECKS_URL, () => HttpResponse.json({
        items: [{ ...check(14, 'LC-OLD'), accuracy: 88.5 }],
        total: 1,
      })),
    );
    await waitFor(() => expect(screen.queryByText('LC-OLD')).toBeNull());
  });
});
