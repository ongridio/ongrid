import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen } from '@testing-library/react';
import { server } from '@/test/msw-server';
import MeChopsTypes from './Types';

// 类型目录页的错误分流：400 invalid_argument 是确定性拒绝，卡片要显示服务端
// 原文并且不给重试按钮；500 才保留「稍后重试」+ 重试。断言落在文案与可点按钮
// 的数量上，不用 className。

const TYPES_URL = '/api/v1/mechops/resource-types';
const METRICS_URL = '/api/v1/mechops/metric-defs';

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
