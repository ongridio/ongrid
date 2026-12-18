import { expect, test, type Page, type Route } from '@playwright/test';

test.use({ storageState: { cookies: [], origins: [] } });

const artifact = {
  id: '1234567890abcdef12345678',
  title: '工作流巡检报告',
  source: 'workflow',
  created_at: '2026-12-16T00:00:00Z',
};
// Chromium records a link annotation for each printed row. Check them all
// so extra blank pages cannot pass as a complete report.
const rows = Array.from({ length: 100 }, (_, i) => `CHECK-ROW-${i + 1}`);
const html = `<!doctype html><html lang="zh"><head><title>巡检报告</title>
<style>body{font:16px/2 sans-serif;margin:24px}p{margin:0}</style></head>
<body><h1>巡检报告</h1>
<button onclick="window.print()"><span>打印导出</span></button>
<button onclick="printReport()">🖨️ 打印 / 导出 PDF</button>
<button onclick="document.body.id='executed'">Other action</button>
<script>document.body.id='executed'; function printReport() { window.print() }</script>
<div class="rows">
${rows.map(row => `<p><a href="https://example.invalid/${row}">${row}</a></p>`).join('')}
</div></body></html>`;

function serveReport(route: Route, body: string) {
  return route.fulfill({ contentType: 'text/html; charset=utf-8', body,
    headers: { 'Content-Security-Policy': 'sandbox allow-popups allow-downloads' } });
}

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    if (window.top !== window) return;
    localStorage.setItem('ongrid-locale', 'zh-CN');
    localStorage.setItem('ongrid.auth', JSON.stringify({
      state: { token: 'fixture', role: 'viewer', email: 'test@example.invalid' }, version: 0,
    }));
  });
  await page.route('https://fonts.googleapis.com/**', route => route.fulfill({ body: '', contentType: 'text/css' }));
  await page.route(url => url.pathname.startsWith('/api/'), async route => {
    const path = new URL(route.request().url()).pathname;
    if (path === `/api/pages/${artifact.id}`) {
      return serveReport(route, html);
    }
    const items = path === '/api/v1/pages' ? [artifact] : [];
    return route.fulfill({ json: path === '/api/v1/me' ? { id: 1, role: 'viewer' } : { items, total: items.length } });
  });
});

async function openReport(page: Page, preview: boolean) {
  await page.goto(`/pages/${artifact.id}${preview ? '' : '/view'}`, { waitUntil: 'domcontentloaded' });
  const viewer = preview ? page.getByRole('dialog') : page.locator('body');
  const frame = viewer.locator('iframe');
  await expect(frame.contentFrame().getByText('CHECK-ROW-100')).toBeAttached();
  return { viewer, frame, report: frame.contentFrame() };
}

for (const preview of [false, true]) {
  test.describe(preview ? 'artifact preview' : 'full artifact viewer', () => {
    // Chromium keeps its print dialog open. Exercise each entry in a fresh page.
    for (const entry of ['legacy control', 'wrapped handler', 'viewer toolbar', 'print shortcut']) {
      test(`prints from the ${entry} with scripts disabled`, async ({ page }) => {
        const { viewer, frame, report } = await openReport(page, preview);
        await expect(frame).toHaveAttribute('sandbox', /allow-modals/);
        await expect(frame).not.toHaveAttribute('sandbox', /allow-scripts/);
        await report.getByText('Other action').click();
        await expect(report.locator('body')).not.toHaveAttribute('id', 'executed');

        // Observe the native event without replacing window.print.
        await frame.evaluate((el: HTMLIFrameElement) => {
          el.contentDocument?.defaultView?.addEventListener('beforeprint', () => {
            el.dataset.printed = 'true';
          });
        });
        const toolbar = viewer.getByRole('button', { name: '打印 / 导出 PDF' });
        if (entry === 'legacy control') await report.getByText('打印导出').click();
        if (entry === 'wrapped handler') await report.getByText('🖨️ 打印 / 导出 PDF').click();
        if (entry === 'viewer toolbar') await toolbar.click();
        if (entry === 'print shortcut') {
          if (preview) await toolbar.focus();
          await page.keyboard.press(preview ? 'Meta+p' : 'Control+p');
        }
        await expect(frame).toHaveAttribute('data-printed', 'true', { timeout: 2000 });
      });
    }

    for (const [scenario, css] of [
      ['default layout', ''],
      ['expanded scroll area', '.rows{max-height:350px;overflow:auto}@media print{.rows{max-height:none;overflow:visible}}'],
      ['larger print line height', '@media print{p{line-height:48px}}'],
      ['table rows', 'table{border-collapse:collapse}td{padding:4px}'],
    ]) {
      test(`browser menu prints all rows with ${scenario} and restores the viewer`, async ({ page }, testInfo) => {
        const body = scenario === 'table rows'
          ? html.replace('<div class="rows">', '<table class="rows"><tbody>').replace('</div>', '</tbody></table>')
            .replaceAll('<p>', '<tr><td>').replaceAll('</p>', '</td></tr>')
          : html;
        await page.route(`**/api/pages/${artifact.id}`, r => serveReport(r, body.replace('</style>', css + '</style>')));
        const { frame, report } = await openReport(page, preview);
        const initial = await frame.boundingBox();
        const first = report.getByText('CHECK-ROW-1', { exact: true });
        const rowHeight = await first.evaluate(el => el.parentElement!.offsetHeight);
        const scrollBox = report.locator('.rows');
        const boxHeight = await scrollBox.evaluate(el => el.clientHeight);
        await report.getByText('CHECK-ROW-100').scrollIntoViewIfNeeded();
        const pdf = await page.pdf({ format: 'A4', path: testInfo.outputPath('report.pdf') });
        expect(pdf.toString('latin1').match(/\/Type\s*\/Page\b/g)?.length ?? 0).toBeGreaterThan(2);
        const annotations = pdf.toString('latin1').match(/CHECK-ROW-\d+/g);
        expect(annotations).toEqual(rows);
        await expect.poll(async () => (await frame.boundingBox())?.height).toBe(initial?.height);
        expect(await first.evaluate(el => el.parentElement!.offsetHeight)).toBe(rowHeight);
        expect(await scrollBox.evaluate(el => el.clientHeight)).toBe(boxHeight);
      });
    }

    test('can print while an image is pending', async ({ page }) => {
      let release!: () => void;
      const pending = new Promise<void>(resolve => { release = resolve; });
      await page.route('**/slow.png', async route => {
        await pending;
        await route.fulfill({ status: 404 });
      });
      await page.route(`**/api/pages/${artifact.id}`, r => serveReport(r, html.replace('</body>', '<img src="/slow.png"></body>')));
      try {
        const { viewer, frame, report } = await openReport(page, preview);
        const toolbar = viewer.getByRole('button', { name: '打印 / 导出 PDF' });
        await expect(toolbar).toBeEnabled({ timeout: 2000 });
        await expect(viewer.getByRole('status')).toContainText('加载');
        await frame.evaluate((el: HTMLIFrameElement) => {
          el.contentWindow!.addEventListener('beforeprint', () => { el.dataset.printed = 'true'; });
        });
        if (preview) await toolbar.click();
        else await report.getByText('打印导出').click();
        await expect(frame).toHaveAttribute('data-printed', 'true', { timeout: 2000 });
        expect(await report.locator('img').evaluate((img: HTMLImageElement) => img.complete)).toBe(false);
        release();
        await expect(viewer.getByRole('status')).toHaveCount(0);
      } finally {
        release();
      }
    });
  });
}

test('dark mode keeps white print margins and restores the screen theme', async ({ page }) => {
  await page.emulateMedia({ colorScheme: 'dark' });
  await openReport(page, true);
  const root = page.locator('html');
  await expect(root).toHaveCSS('color-scheme', 'dark');
  await page.emulateMedia({ media: 'print' });
  await expect(root).toHaveCSS('color-scheme', 'light', { timeout: 1500 });
  await page.emulateMedia({ media: 'screen' });
  await expect(root).toHaveCSS('color-scheme', 'dark');
});

test('preview actions fit narrow and wide windows', async ({ page }) => {
  const { viewer } = await openReport(page, true);
  for (const width of [390, 768, 1280, 1920]) {
    await page.setViewportSize({ width, height: 844 });
    const print = viewer.getByRole('button', { name: '打印 / 导出 PDF' });
    const share = viewer.getByRole('button', { name: '生成分享链接' });
    await expect(print).toBeInViewport({ ratio: 1 });
    await expect(share).toBeInViewport({ ratio: 1 });
    expect((await print.boundingBox())?.y).toBe((await share.boundingBox())?.y);
    expect(await viewer.evaluate(el => el.scrollWidth - el.clientWidth)).toBe(0);
  }
});

test('closing the preview restores the normal command palette shortcut', async ({ page }) => {
  const { viewer } = await openReport(page, true);
  await viewer.getByRole('button', { name: '关闭' }).click();
  await expect(viewer).toBeHidden();
  await page.keyboard.press('Control+p');
  await expect(page.getByRole('dialog', { name: '命令面板' })).toBeVisible();
});
