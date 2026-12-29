import { expect, test } from '@playwright/test';

test.use({ storageState: { cookies: [], origins: [] } });

for (const width of [390, 768, 1280, 1920]) {
  test(`older WebSSH recording is reachable and seekable at ${width}px`, async ({ page }) => {
    const locale = width === 390 || width === 1920 ? 'zh-CN' : 'en-US';
    await page.setViewportSize({ width, height: 850 });
    await page.addInitScript(locale => {
      localStorage.setItem('ongrid-locale', locale);
      localStorage.setItem('ongrid-theme-preference', locale === 'zh-CN' ? 'light' : 'dark');
      localStorage.setItem('ongrid.auth', JSON.stringify({
        state: { token: 'test', role: 'admin', email: 'example@example.com' }, version: 0,
      }));
    }, locale);
    const person = { id: 7, role: 'admin', email: 'example@example.com', display_name: 'Long name '.repeat(10) };
    const session = {
      ongrid_user_id: 7, device_id: 42, ssh_user: 'tester', is_active: false, terminated_by: 'ssh_exit',
      started_at: '2026-01-01T01:00:00Z', ended_at: '2026-01-01T01:01:00Z', exit_code: 0,
    };
    let damaged = true;
    await page.route('**/api/v1/**', async route => {
      const { pathname, searchParams } = new URL(route.request().url());
      switch (pathname) {
        case '/api/v1/me': return route.fulfill({ json: person });
        case '/api/v1/users': return route.fulfill({ json: { items: [person] } });
        case '/api/v1/edges': return route.fulfill({ json: { items: [{ device_id: 42, name: 'node-'.repeat(25) }] } });
        case '/api/v1/webshell/sessions':
          return route.fulfill({ json: searchParams.get('before') === 'latest'
            ? { items: [{ ...session, id: 'older', recording_available: true, command_audit: 'bash' }] }
            : { items: [{ ...session, id: 'latest' }], next_before: 'latest', command_audit_enabled: true } });
        case '/api/v1/webshell/commands/search': {
          const { session_id, query } = route.request().postDataJSON();
          const items = ['pwd', 'systemctl status demo'].filter(text => text.includes(query)).map((command, id) => ({
            id, session_id: 'older', occurred_at: session.started_at, command, occurrences: command === 'pwd' ? 1000 : 1,
            ssh_user: session.ssh_user, ongrid_user_id: 7, device_id: 42,
          }));
          return route.fulfill({ json: { items: session_id && session_id !== 'older' ? [] : items } });
        }
        case '/api/v1/webshell/sessions/older/recording':
          if (damaged) {
            damaged = false;
            return route.fulfill({ status: 422, body: 'recording damaged or incomplete' });
          }
          return route.fulfill({
            contentType: 'application/x-asciicast',
            body: '{"version":2,"width":90,"height":24}\n[0,"o","start"]\n[3,"r","105x55"]\n[30,"m","ongrid:skip:10240:1500"]\n[60,"o","\\u001b[55;1H完成"]\n',
          });
        default: return route.fulfill({ json: { items: [], total: 0 } });
      }
    });
    await page.goto('/edges/shell-sessions');
    const table = page.getByRole('table');
    const replay = table.getByRole('button', { name: /^(回放|Replay)$/ });
    const more = page.getByRole('button', { name: /加载更早会话|Load earlier sessions/ });
    await expect(more).toBeVisible();
    await expect(replay).toHaveCount(0);
    await more.click();
    await expect(more).toHaveCount(0);
    await expect(table.locator('tbody tr')).toHaveCount(2);
    await expect(replay).toBeInViewport({ ratio: 1 });
    const offsets = await table.evaluate(table => {
      const scroller = table.parentElement!;
      const button = table.querySelector('button')!;
      const start = button.getBoundingClientRect().left;
      scroller.scrollLeft = scroller.scrollWidth;
      return [Math.abs(button.getBoundingClientRect().left - start), document.documentElement.scrollWidth - innerWidth];
    });
    // Table layout uses fractional CSS pixels while scrollLeft rounds to a device pixel.
    expect(offsets[0]).toBeLessThan(1);
    expect(offsets[1]).toBe(0);
    await expect(replay).toBeInViewport({ ratio: 1 });
    const dialog = page.getByRole('dialog');
    await table.getByRole('button', { name: /^(命令|Commands)$/ }).click();
    await expect(dialog.locator('code')).toHaveCount(2);
    await expect(dialog.getByText(/共 1000 次|1000 occurrences/)).toBeVisible();
    await dialog.getByRole('searchbox').fill('systemctl');
    await dialog.getByRole('searchbox').press('Enter');
    await expect(dialog.locator('code')).toHaveCount(1);
    await expect(dialog.locator('code')).toHaveText('systemctl status demo');
    expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBe(0);
    await page.keyboard.press('Escape');
    await expect(dialog).toHaveCount(0);
    await replay.click();
    await expect(dialog.getByRole('alert')).toContainText(/录像文件损坏或不完整|recording is damaged or incomplete/);
    await expect(dialog.getByRole('slider')).toHaveCount(0);
    await expect(dialog.getByRole('button', { name: /下载|Download/ })).toHaveCount(0);
    await dialog.getByRole('button', { name: /重试|Retry/ }).click();
    await dialog.getByRole('button', { name: /暂停|Pause/ }).click();
    await dialog.getByRole('slider').press('End');
    await expect(dialog.locator('.xterm-rows')).toContainText('完成');
    await expect(dialog.locator('.xterm-rows')).toContainText('10 KiB');
    await expect(dialog.locator('.xterm-rows > div').filter({ hasText: '完成' })).toBeInViewport();
    await dialog.getByRole('slider').press('Home');
    await expect(dialog.locator('.xterm-rows')).not.toContainText('完成');
    await expect(dialog.locator('.xterm-rows')).toContainText('start');
    await expect(dialog.locator('.xterm-rows > div').filter({ hasText: 'start' })).toBeInViewport();
    expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBe(0);
  });
}
