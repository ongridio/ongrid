import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { HostedPageViewer } from './HostedPageViewer';

async function loadReport() {
  render(<HostedPageViewer title="report" html="<p>Ready</p>" />);
  const frame = screen.getByTitle('report') as HTMLIFrameElement;
  const button = screen.getByRole('button', { name: /PDF/ });
  expect(button).toBeDisabled();
  // JSDOM creates an about:blank document but does not parse iframe.srcdoc.
  const doc = frame.contentDocument!;
  Object.defineProperty(doc, 'URL', { value: 'about:srcdoc' });
  doc.body.innerHTML = `
    <button onclick="window.print(); return false"><svg></svg></button>
    <button>打印 / 导出 PDF</button>
    <input type="button" value="Print">
    <button id="legacy" onclick="printReport()">🖨️ 打印 / 导出 PDF</button>
    <button id="icon">🖨️ 打印 / 导出 PDF</button>
    <a href="/real-file.pdf" download>Export PDF</a>
    <button>Export CSV</button>`;
  const print = vi.spyOn(frame.contentWindow!, 'print').mockImplementation(() => {});
  await waitFor(() => expect(button).toBeEnabled());
  return { doc, button, print };
}

describe('HostedPageViewer', () => {
  it('only handles print controls and leaves actual downloads alone', async () => {
    const { doc, button, print } = await loadReport();
    fireEvent.click(button);
    fireEvent.click(doc.querySelector('svg')!);
    fireEvent.click(doc.querySelector('button:nth-child(2)')!);
    fireEvent.click(doc.querySelector('input')!);
    fireEvent.click(doc.getElementById('legacy')!);
    fireEvent.click(doc.getElementById('icon')!);
    expect(print).toHaveBeenCalledTimes(6);
    expect(doc.querySelector('a')).not.toHaveAttribute('data-ongrid-print');
    fireEvent.click(doc.querySelector('button:last-child')!);
    expect(print).toHaveBeenCalledTimes(6);
  });

  it('shows a failed print and lets the user retry', async () => {
    const { button, print } = await loadReport();
    print.mockImplementationOnce(() => { throw new Error('unavailable'); });
    fireEvent.click(button);
    expect(screen.getByRole('alert')).toBeVisible();
    fireEvent.click(button);
    expect(screen.queryByRole('alert')).toBeNull();
    expect(print).toHaveBeenCalledTimes(2);
  });
});
