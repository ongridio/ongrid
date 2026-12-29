// Run in a fresh Playwright page against a local web dev server, with no live API.
// await checkTopologyLayout(page, 'http://127.0.0.1:5173');
export async function checkTopologyLayout(page, baseURL) {
  const service = (id, name) => ({
    id, type: 'service', name, service_active: true,
    props: { source: 'apm', service_name: name, service_namespace: 'store-'.repeat(20), environment: 'prod' },
  });
  const nodes = [
    service(1, 'checkout-'.repeat(20)), service(2, 'worker'), service(3, 'unbound'),
    { id: 4, type: 'device', name: 'host-'.repeat(32) },
    { id: 5, type: 'cluster', name: 'cluster' },
  ];
  const links = [
    ...[1, 2].map(id => ({ id, src_id: id, dst_id: 4, type: 'deployed_on', props: { source: 'apm' } })),
    { id: 3, src_id: 4, dst_id: 5, type: 'member_of' },
  ];
  await page.route('**/api/v1/**', route => {
    const path = new URL(route.request().url()).pathname;
    const items = path.endsWith('/nodes') ? nodes : path.endsWith('/relations') ? links : [];
    return route.fulfill({ json: { items, total: items.length, service_snapshot: 'current', hidden_services: 80 } });
  });
  await page.addInitScript(() => {
    localStorage.setItem('ongrid.auth', JSON.stringify({
      state: { token: 'test', email: 'admin@example.test', role: 'admin' }, version: 0,
    }));
  });
  await page.goto(new URL('/topology', baseURL).href);
  const results = [];
  for (const width of [390, 768, 1280, 1920]) {
    await page.setViewportSize({ width, height: 900 });
    for (const locale of ['zh-CN', 'en-US']) {
      for (const theme of ['light', 'dark']) {
        await page.evaluate(({ locale, theme }) => {
          localStorage.setItem('ongrid-locale', locale);
          localStorage.setItem('ongrid-theme-preference', theme);
        }, { locale, theme });
        await page.reload();
        await page.getByRole('button', { name: locale === 'zh-CN' ? '近 5 分钟活跃' : 'Active in last 5 min' }).waitFor();
        await page.locator('html.' + theme + ' .react-flow__node').first().waitFor();
        const group = page.locator('.react-flow__node button[aria-expanded]');
        if (await group.getAttribute('aria-expanded') === 'false') await group.click();
        await page.getByRole('button', { name: 'worker', exact: true }).waitFor();
        await page.waitForTimeout(350);
        const ok = await page.evaluate(async () => {
          const main = document.querySelector('main');
          const graph = main.querySelector('.react-flow');
          const bounds = graph.getBoundingClientRect();
          const cards = Array.from(graph.querySelectorAll('.react-flow__node'), n => n.getBoundingClientRect());
          const edges = [...graph.querySelectorAll('.react-flow__edge')];
          await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
          return document.documentElement.scrollWidth <= innerWidth + 1 && main.scrollWidth <= main.clientWidth + 1 &&
            cards.length === 3 && cards.every(card => card.width > 0 && card.left >= bounds.left - 1 &&
              card.right <= bounds.right + 1 && card.top >= bounds.top - 1 && card.bottom <= bounds.bottom + 1) &&
            edges.length === 2 && edges.every(edge => edge.isConnected);
        });
        if (!ok) throw new Error('Overflow or unstable graph at ' + [width, locale, theme].join(' / '));
        results.push([width, locale, theme]);
      }
    }
  }
  return results.length;
}
