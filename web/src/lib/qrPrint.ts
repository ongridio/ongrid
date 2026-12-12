/**
 * printQrWindow 在一个独立窗口里只放二维码和资产编号，然后调浏览器打印。
 *
 * 为什么不用「当前页 + @media print 隐藏其它区域」：资源页的表格、筛选、
 * 侧栏都在滚动容器里，隐藏规则稍有遗漏就会把半张表格印上去；而标签纸只有
 * 40×30mm，印歪一次就得重贴。开一个新窗口，里面只有该印的东西。
 *
 * 返回 false 表示弹窗被拦截 —— 调用方要提示用户，不能静默当作打印成功。
 */
export function printQrWindow(dataUrl: string, code: string, name: string): boolean {
  const w = window.open('', '_blank', 'width=520,height=700');
  if (!w) return false;
  const esc = (s: string) =>
    s.replace(/[<>&"]/g, (c) => ({ '<': '&lt;', '>': '&gt;', '&': '&amp;', '"': '&quot;' })[c] ?? c);
  const html = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">
<title>${esc(code)}</title>
<style>
  @page { margin: 10mm; }
  body { margin: 0; font-family: ui-sans-serif, system-ui, -apple-system, "Segoe UI", sans-serif;
         display: flex; flex-direction: column; align-items: center; justify-content: center;
         min-height: 100vh; gap: 10px; }
  img { width: 260px; height: 260px; image-rendering: pixelated; }
  .code { font: 600 18px ui-monospace, SFMono-Regular, Menlo, monospace; letter-spacing: .04em; }
  .name { font-size: 13px; color: #333; text-align: center; max-width: 300px; }
  .hint { font-size: 10px; color: #888; }
</style></head><body>
<img src="${dataUrl}" alt="${esc(code)}">
<div class="code">${esc(code)}</div>
<div class="name">${esc(name)}</div>
<div class="hint">机电智慧运维 · 扫码查看设备</div>
<script>window.addEventListener('load', function () { window.print(); });</script>
</body></html>`;
  w.document.open();
  w.document.write(html);
  w.document.close();
  return true;
}
