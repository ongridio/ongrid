import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { QrPrintBlock } from './Resources';
import { printResourceQr } from '@/api/mechops';
import { printQrWindow } from '@/lib/qrPrint';
import type { MeResource } from '@/api/mechops';

// T-28：二维码内容恒为 resource_code，打印一次留一条审计。
//
// qrcode 在 jsdom 里没有 canvas，必须 mock —— 否则每个用例都挂在 toDataURL。
// 这里刻意不断言 data URL 的形状：真正确认"印出来能不能扫"要在真机和浏览器
// 打印预览里看，测试只钉「谁被调用、传了什么、失败时说什么」。

vi.mock('qrcode', () => ({
  default: { toDataURL: vi.fn(async (text: string) => `data:image/png;base64,FAKE(${text})`) },
}));

vi.mock('@/lib/qrPrint', () => ({
  printQrWindow: vi.fn(() => true),
}));

vi.mock('@/api/mechops', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/api/mechops')>();
  return { ...actual, printResourceQr: vi.fn() };
});

const resource = {
  id: 42,
  resource_code: 'G3-CAM-0007',
  name: '云台山隧道 K12 摄像机',
  resource_type: 'camera',
  site_code: 'TUN-1',
  status: 'online',
} as unknown as MeResource;

describe('QrPrintBlock', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('previews the asset code without hitting the print endpoint', async () => {
    render(<QrPrintBlock resource={resource} />);

    await waitFor(() =>
      expect(screen.getByAltText(/G3-CAM-0007/)).toBeInTheDocument(),
    );
    expect(screen.getByText('G3-CAM-0007')).toBeInTheDocument();
    // 预览不能留痕：打开面板就记一条审计，等于把「看过」当成「打印过」。
    expect(printResourceQr).not.toHaveBeenCalled();
  });

  it('prints the service-confirmed payload and opens the print window', async () => {
    vi.mocked(printResourceQr).mockResolvedValue({
      content: 'G3-CAM-0007', resource_code: 'G3-CAM-0007', resource_id: 42,
    });
    render(<QrPrintBlock resource={resource} />);
    await waitFor(() => expect(screen.getByAltText(/G3-CAM-0007/)).toBeInTheDocument());

    await userEvent.click(screen.getByRole('button', { name: '打印' }));

    await waitFor(() => expect(printResourceQr).toHaveBeenCalledWith(42));
    expect(printQrWindow).toHaveBeenCalledTimes(1);
    const [url, code] = vi.mocked(printQrWindow).mock.calls[0];
    expect(url).toContain('FAKE(G3-CAM-0007)');
    expect(code).toBe('G3-CAM-0007');
    expect(screen.getByText('已发送到打印机')).toBeInTheDocument();
  });

  it('does not claim success when the browser blocks the window', async () => {
    vi.mocked(printResourceQr).mockResolvedValue({
      content: 'G3-CAM-0007', resource_code: 'G3-CAM-0007', resource_id: 42,
    });
    vi.mocked(printQrWindow).mockReturnValue(false);
    render(<QrPrintBlock resource={resource} />);
    await waitFor(() => expect(screen.getByAltText(/G3-CAM-0007/)).toBeInTheDocument());

    await userEvent.click(screen.getByRole('button', { name: '打印' }));

    await waitFor(() => expect(screen.getByText(/浏览器拦截了新窗口/)).toBeInTheDocument());
    expect(screen.queryByText('已发送到打印机')).not.toBeInTheDocument();
  });

  it('surfaces a failed audit instead of printing an unrecorded label', async () => {
    vi.mocked(printResourceQr).mockRejectedValue(new Error('boom'));
    render(<QrPrintBlock resource={resource} />);
    await waitFor(() => expect(screen.getByAltText(/G3-CAM-0007/)).toBeInTheDocument());

    await userEvent.click(screen.getByRole('button', { name: '打印' }));

    await waitFor(() => expect(screen.getByText(/boom/)).toBeInTheDocument());
    // 留痕失败就不许开打印窗口：印出去一张查不到来源的标签，比不印更糟。
    expect(printQrWindow).not.toHaveBeenCalled();
  });
});
