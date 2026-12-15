import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen } from '@testing-library/react';
import { FaStateBadge, FaStateLegend, faTone } from './FaStateBadge';

// FaStateBadge 是五态功能体状态的唯一真源（normal / degraded / down /
// maintenance / unknown）。这里锁三件事：
//
//  1. **颜色**：maintenance 是灰（蓝色会被读成"在线"），unknown 是灰 + 虚线边框
//     （"缺数据"与"检修中"都是灰，只有虚线能把它们分开）—— 说明书 §3.11。
//  2. **三重表达**：颜色 + 图标 + 文字。图标 aria-hidden，可访问名仍然是文字。
//  3. **图例**：unknown 的样块是虚线小方框（示意图里的节点仍是实心点 —— SVG
//     虚线圆点在小尺寸下读不出来，所以图例是唯一能分开两者的地方）。

describe('mechops FaStateBadge five states', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('paints the five states with the §3.11 palette', () => {
    expect(faTone('normal').text).toContain('emerald');
    expect(faTone('degraded').text).toContain('amber');
    expect(faTone('down').text).toContain('red');
    // maintenance 曾经是 sky（蓝）—— 那会被读成"在线"。
    expect(faTone('maintenance').text).toContain('zinc');
    expect(faTone('maintenance').dot).toContain('zinc');
    expect(faTone('maintenance').border).not.toContain('sky');
    // unknown 的边框必须带虚线，否则它与 maintenance 只剩"两种灰"。
    expect(faTone('unknown').border).toContain('zinc');
    expect(faTone('unknown').border).toContain('border-dashed');
  });

  it('falls back to unknown for an unrecognised state instead of painting it healthy', () => {
    expect(faTone('totally_unknown_state')).toEqual(faTone('unknown'));
  });

  it('renders an aria-hidden icon and keeps the label as the accessible name', () => {
    const { container } = render(<FaStateBadge state="maintenance" />);
    const root = container.firstElementChild as HTMLElement;
    expect(root.querySelector('svg[aria-hidden="true"]')).not.toBeNull();
    // 文字仍是可访问名（图标没有文本节点）。可见标签 + sr-only 各一份。
    expect(screen.getAllByText('检修').length).toBeGreaterThanOrEqual(1);
  });

  it('draws the badge frame with the unknown border as a dashed one', () => {
    const { container: unknownBox } = render(<FaStateBadge state="unknown" />);
    const unknownFrame = unknownBox.querySelector('span > span') as HTMLElement;
    expect(unknownFrame.className).toContain('border-dashed');

    const { container: maintenanceBox } = render(<FaStateBadge state="maintenance" />);
    const maintenanceFrame = maintenanceBox.querySelector('span > span') as HTMLElement;
    expect(maintenanceFrame.className).not.toContain('border-dashed');
  });

  it('keeps the sr-only label when showLabel is off (icons are not names)', () => {
    render(<FaStateBadge state="down" showLabel={false} />);
    expect(screen.getByText('不可用')).toBeInTheDocument();
  });

  it('gives the legend a dashed swatch only for unknown', () => {
    const { container } = render(<FaStateLegend />);
    const items = Array.from(container.querySelectorAll(':scope > div > span'));
    expect(items).toHaveLength(5);
    const dashed = items.filter((el) => el.querySelector('.border-dashed'));
    expect(dashed).toHaveLength(1);
    expect(dashed[0].textContent).toContain('未知');
  });
});
