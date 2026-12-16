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

/**
 * printQrSheet prints several asset labels on one sheet (R-10 batch QR).
 * Same isolated-window approach as printQrWindow; labels flow in a 3-column
 * grid so an A4 page holds ~12 40×30mm stickers without extra layout math.
 */
export function printQrSheet(items: { dataUrl: string; code: string; name: string }[]): boolean {
  const w = window.open('', '_blank', 'width=820,height=1000');
  if (!w) return false;
  const esc = (s: string) =>
    s.replace(/[<>&"]/g, (c) => ({ '<': '&lt;', '>': '&gt;', '&': '&amp;', '"': '&quot;' })[c] ?? c);
  const cards = items.map((it) => `<div class="label">
  <img src="${it.dataUrl}" alt="${esc(it.code)}">
  <div class="code">${esc(it.code)}</div>
  <div class="name">${esc(it.name)}</div>
</div>`).join('');
  const html = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">
<title>资产标签 · ${items.length} 张</title>
<style>
  @page { margin: 8mm; }
  body { margin: 0; font-family: ui-sans-serif, system-ui, -apple-system, "Segoe UI", sans-serif; }
  .sheet { display: flex; flex-wrap: wrap; gap: 8px; padding: 8px; }
  .label { width: 186px; box-sizing: border-box; border: 1px dashed #bbb; border-radius: 4px;
           padding: 8px; display: flex; flex-direction: column; align-items: center; gap: 4px;
           break-inside: avoid; }
  img { width: 112px; height: 112px; image-rendering: pixelated; }
  .code { font: 600 12px ui-monospace, SFMono-Regular, Menlo, monospace; letter-spacing: .03em; }
  .name { font-size: 10px; color: #333; text-align: center; max-width: 166px;
          overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
</style></head><body>
<div class="sheet">${cards}</div>
<script>window.addEventListener('load', function () { window.print(); });</script>
</body></html>`;
  w.document.open();
  w.document.write(html);
  w.document.close();
  return true;
}
