import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { FaDetailPanel, parseStake, ScreenFASection } from './ScreenSchematics';
import type { ScreenFA, ScreenFAPayload } from '@/api/mechops';

// T-22 的三类示意与 T-23 的下钻。断言一律落在渲染出来的文字与可访问名称上，
// 不用 className —— 大屏的视觉一致性由真实浏览器截图验收，测试只钉行为。

function fa(over: Partial<ScreenFA>): ScreenFA {
  return {
    id: 1, fa_code: 'FA-1', fa_type: 'tunnel_lighting_segment',
    name_zh: '隧道照明段', name_en: 'Tunnel lighting',
    pattern: 'segment', fa_level: 2, site_id: 1, site_code: 'TUN-1',
    section_code: 'SEC-1', state: 'normal', criticality_weight: 3,
    stake_number: 'K12+300',
    members: [{
      resource_id: 10, resource_code: 'L-1', name: '照明回路 1',
      resource_type: 'tunnel_device', role: 'required', status: 'online',
      stake_number: 'K12+300',
    }],
    ...over,
  };
}

function payloadOf(items: ScreenFA[], sites: ScreenFAPayload['sites'] = []): ScreenFAPayload {
  return { items, sites, total: items.length, returned: items.length, computed_at: '2026-12-12T02:00:00Z' };
}

function renderSection(payload: ScreenFAPayload | null | undefined, onSelect = vi.fn()) {
  render(
    <MemoryRouter>
      <ScreenFASection payload={payload} onSelect={onSelect} />
    </MemoryRouter>,
  );
  return onSelect;
}

describe('parseStake', () => {
  it('reads K-notation into metres', () => {
    expect(parseStake('K12+300')).toBe(12300);
    expect(parseStake('K0+050')).toBe(50);
    expect(parseStake('  K7+045 ')).toBe(7045);
  });

  it('returns null instead of inventing a position', () => {
    expect(parseStake('')).toBeNull();
    expect(parseStake(undefined)).toBeNull();
    expect(parseStake('隧道出口')).toBeNull();
    // 缺“+”的写法不猜：猜错就是几百米的定位误差。
    expect(parseStake('K12300')).toBeNull();
  });
});

describe('ScreenFASection', () => {
  it('renders a tunnel profile for tunnel sites', () => {
    renderSection(
      payloadOf(
        [fa({ id: 1, name_zh: '隧道照明段', stake_number: 'K12+300' }), fa({ id: 2, fa_code: 'FA-2', name_zh: '隧道通风区段', stake_number: 'K12+900' })],
        [{ site_id: 1, site_code: 'TUN-1', name_zh: '云台山隧道', name_en: 'Yuntai', site_type: 'tunnel', section_code: 'SEC-1' }],
      ),
    );
    expect(screen.getByText('云台山隧道')).toBeInTheDocument();
    expect(screen.getByText(/隧道纵断面/)).toBeInTheDocument();
    // 纵断面是 SVG：用可访问名称定位，不依赖具体坐标。
    expect(screen.getByRole('img', { name: /TUN-1 隧道纵断面/ })).toBeInTheDocument();
  });

  it('renders a lane strip when every FA in the site is channel-patterned', () => {
    renderSection(payloadOf([
      fa({ id: 1, fa_type: 'toll_lane', name_zh: '入口 01 车道', pattern: 'channel', site_code: 'TOLL-1' }),
      fa({ id: 2, fa_code: 'FA-2', fa_type: 'toll_lane', name_zh: '出口 02 车道', pattern: 'channel', site_code: 'TOLL-1' }),
    ]));
    expect(screen.getByText(/车道示意/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /入口 01 车道/ })).toBeInTheDocument();
  });

  it('falls back to the station grid for everything else', () => {
    renderSection(payloadOf([fa({ name_zh: '变电所', fa_type: 'substation', site_code: 'STA-1' })]));
    expect(screen.getByText(/站区示意/)).toBeInTheDocument();
  });

  it('shows the "去建模" entry when there is no FA at all', () => {
    renderSection(payloadOf([]));
    expect(screen.getByText('还没有功能体')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /去建模/ })).toHaveAttribute('href', '/mechops/fa');
  });

  it('distinguishes loading from a failed request', () => {
    renderSection(undefined);
    expect(screen.getByText(/正在加载功能体示意/)).toBeInTheDocument();
  });

  it('says the FA layer failed without pretending it is still loading', () => {
    renderSection(null);
    expect(screen.getByText(/功能体示意加载失败/)).toBeInTheDocument();
    expect(screen.queryByText(/正在加载功能体示意/)).not.toBeInTheDocument();
  });

  it('reports the selected FA on click', async () => {
    const onSelect = renderSection(payloadOf([fa({ name_zh: '变电所', fa_type: 'substation' })]));
    await userEvent.click(screen.getByRole('button', { name: /变电所/ }));
    expect(onSelect).toHaveBeenCalledTimes(1);
    expect((onSelect.mock.calls[0][0] as ScreenFA).fa_code).toBe('FA-1');
  });

  it('warns when stakes are unparseable instead of pretending the layout is to scale', () => {
    // 必须给 tunnel 类型的站点，否则会走站区网格，测不到纵断面的降级提示。
    renderSection(
      payloadOf(
        [fa({ stake_number: '' }), fa({ id: 2, fa_code: 'FA-2', stake_number: '' })],
        [{ site_id: 1, site_code: 'TUN-1', name_zh: '云台山隧道', name_en: 'Yuntai', site_type: 'tunnel', section_code: 'SEC-1' }],
      ),
    );
    expect(screen.getByText(/没有可用桩号/)).toBeInTheDocument();
    expect(screen.getByText(/不代表里程位置/)).toBeInTheDocument();
  });
});

describe('FaDetailPanel', () => {
  it('lists members with role, stake and state, and links to the FA page', () => {
    render(
      <MemoryRouter>
        <FaDetailPanel fa={fa({ state: 'degraded', state_reason: '必需成员离线 1/2' })} onClose={vi.fn()} />
      </MemoryRouter>,
    );
    expect(screen.getByRole('dialog', { name: '功能体详情' })).toBeInTheDocument();
    expect(screen.getByText('必需成员离线 1/2')).toBeInTheDocument();
    expect(screen.getByText('照明回路 1')).toBeInTheDocument();
    expect(screen.getByText('必需 · K12+300')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /功能体建模/ })).toHaveAttribute('href', '/mechops/fa?id=1');
  });

  it('shows an explicit empty state when the FA has no member', () => {
    render(
      <MemoryRouter>
        <FaDetailPanel fa={fa({ members: [] })} onClose={vi.fn()} />
      </MemoryRouter>,
    );
    expect(screen.getByText('该功能体还没有成员设备。')).toBeInTheDocument();
  });

  it('closes on the X button', async () => {
    const onClose = vi.fn();
    render(
      <MemoryRouter>
        <FaDetailPanel fa={fa({})} onClose={onClose} />
      </MemoryRouter>,
    );
    await userEvent.click(screen.getByRole('button', { name: '关闭' }));
    expect(onClose).toHaveBeenCalled();
  });
});
