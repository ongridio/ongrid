// r44 / P2-02 —— 总览页标题按类型数动态、类型名与台账同源（T06）。
//
// 设计 §7.4 的一条断言：10 行时标题为「10 类资源健康」；`lane_device` 显示中文
// 并与台账页同名。
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen } from '@testing-library/react';
import { server } from '@/test/msw-server';
import MeChopsOverview from './Overview';

const BASE = '/api/v1/mechops';

function byType(n: number) {
  const names = ['camera', 'network_device', 'lane_device'];
  return Array.from({ length: n }, (_, i) => ({
    resource_type: names[i] ?? `type_${i}`,
    total: 10, online: 9, degraded: 1, offline: 0, unknown: 0,
  }));
}

function handlers(count: number, types: unknown[] = []) {
  return [
    http.get(`${BASE}/status/overview`, () => HttpResponse.json({
      kpi: { total: 12, online: 10, degraded: 1, offline: 1, availability_pct: 91.7 },
      by_type: byType(count), by_status: [], computed_at: '2026-12-07T09:00:00Z',
    })),
    http.get(`${BASE}/alerts`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${BASE}/orders`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${BASE}/availability`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${BASE}/sites`, () => HttpResponse.json({ items: [], total: 0 })),
    http.get(`${BASE}/resource-types`, () => HttpResponse.json({ items: types, total: types.length })),
  ];
}

beforeEach(() => {
  localStorage.clear();
  localStorage.setItem('ongrid-locale', 'zh-CN');
});

describe('r44 overview asset-class heading', () => {
  it('counts the classes actually returned instead of hardcoding 9', async () => {
    server.use(...handlers(10));
    render(<MeChopsOverview />);

    // ① 标题跟着数据走：10 行 → 「10 类资源健康」。
    expect(await screen.findByRole('heading', { name: '10 类资源健康' })).toBeInTheDocument();
    // 副标题里也不再写死"九类"。
    expect(screen.queryByText(/九类/)).toBeNull();
  });

  it('does not claim "0 类" when the summary has not produced any rows yet', async () => {
    server.use(...handlers(0));
    render(<MeChopsOverview />);

    // 修复轮 D-6：0 行时标题退回不带数字的写法（"0 类资源健康"会被读成
    // "平台上没有任何资源"，而真相是状态工人还没跑完第一轮）。
    expect(await screen.findByRole('heading', { name: '资源健康' })).toBeInTheDocument();
    expect(screen.queryByText(/0 类资源健康/)).toBeNull();
  });

  it('names lane_device in Chinese and follows the asset-type catalog like the ledger does', async () => {
    server.use(...handlers(3, [
      // 目录里给 camera 一个自定义名 —— 总览必须与台账**同名**（同一份映射）。
      { id: 1, name: 'camera', display_name_zh: '摄像机（目录名）', display_name_en: 'Camera (catalog)', category: 'device', enabled: true },
    ]));
    render(<MeChopsOverview />);

    expect(await screen.findByRole('heading', { name: '3 类资源健康' })).toBeInTheDocument();
    // ② T-02 新增的四类不再显示成机器码（靠 resourceTypeLabelPair 兜底）。
    expect(screen.getByText('车道设备')).toBeInTheDocument();
    expect(screen.queryByText('lane_device')).toBeNull();
    // 目录名优先（与台账页同一个 buildTypeLabelMap）。
    expect(screen.getByText('摄像机（目录名）')).toBeInTheDocument();
  });
});
