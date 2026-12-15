import { expect, test } from '@playwright/test';

test.use({ storageState: { cookies: [], origins: [] } });

for (const width of [390, 768, 1280, 1920]) {
  for (const locale of ['zh-CN', 'en-US']) {
    test(`OIDC role feedback stays clear of the assistant at ${width}px in ${locale}`, async ({ page }) => {
      const zh = locale === 'zh-CN';
      const me = { id: 1, email: 'admin@example.test', role: 'admin', status: 'active', memberships: [] };
      const account = {
        id: 2, display_name: 'DirectoryUser'.repeat(8), email: 'long-name-'.repeat(6) + '@example.test',
        phone: '', role: 'viewer', status: 'active',
      };
      await page.setViewportSize({ width, height: 844 });
      await page.addInitScript(({ locale, me }) => {
        localStorage.setItem('ongrid-locale', locale);
        localStorage.setItem('ongrid-theme-preference', locale === 'zh-CN' ? 'light' : 'dark');
        localStorage.setItem('ongrid.auth', JSON.stringify({
          state: { token: 'e2e-token', loginKey: 'e2e', email: me.email, role: me.role }, version: 0,
        }));
      }, { locale, me });
      await page.route('**/api/v1/**', async route => {
        const path = new URL(route.request().url()).pathname;
        if (path === '/api/v1/users/2/role') {
          await route.fulfill({ status: 409, json: { code: 'admin_password_required' } });
          return;
        }
        const items = path === '/api/v1/users' ? [account] : [];
        await route.fulfill({ json: path === '/api/v1/me' ? me : { items, total: items.length } });
      });
      await page.goto('/admin/users');
      const row = page.getByRole('row').filter({ hasText: account.email });
      await expect(row).toBeVisible();
      const layout = await row.evaluate(element => {
        const tr = element as HTMLTableRowElement;
        const scroller = tr.closest('table')!.parentElement!;
        const bounds = scroller.getBoundingClientRect();
        const first = tr.cells[0].getBoundingClientRect();
        scroller.scrollLeft = scroller.scrollWidth;
        const last = tr.lastElementChild!.getBoundingClientRect();
        return {
          fits: document.documentElement.scrollWidth <= window.innerWidth && [...tr.cells].every(cell => cell.scrollWidth <= cell.clientWidth + 1),
          firstVisible: first.left >= bounds.left - 1 && first.right <= bounds.right + 1,
          actionsVisible: last.left >= bounds.left - 1 && last.right <= bounds.right + 1,
        };
      });
      expect(layout).toEqual({ fits: true, firstVisible: true, actionsVisible: true });
      await row.getByRole('button', { name: zh ? '更多操作' : 'More actions' }).click();
      await page.getByRole('menuitem', { name: zh ? '设为 admin' : 'Set role: admin' }).click();
      const notice = page.getByRole('status').filter({ hasText: zh ? '本地密码' : 'local password' });
      await expect(notice).toBeInViewport({ ratio: 1 });
      await expect(row).toContainText('viewer');
      const launcher = page.getByRole('button', { name: zh ? 'AI 助理' : 'AI assistant', exact: true });
      const [message, button] = await Promise.all([notice.boundingBox(), launcher.boundingBox()]);
      expect(message!.y + message!.height).toBeLessThan(button!.y);
    });
  }
}
