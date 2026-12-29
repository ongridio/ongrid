import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, expect, it } from 'vitest';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import McpPage from './Mcp';

const url = '/api/v1/mcp/servers';
const record = { ID: 9, Name: 'inventory', Endpoint: 'https://inventory.invalid', Enabled: true, Trusted: true };
const accounts = [{ id: 2, email: 'alice@example.test', display_name: 'Alice', status: 'active' },
  { id: 3, email: 'bob@example.test', display_name: 'Bob', status: 'active' },
  { id: 4, email: 'disabled@example.test', status: 'disabled' }];
let saved: unknown;

beforeEach(() => {
  saved = undefined;
  localStorage.setItem('ongrid-locale', 'zh-CN');
  useAuth.setState({ role: 'admin' });
  server.use(
    http.get(url, () => HttpResponse.json({ items: [record] })),
    http.get('/api/v1/secrets', () => HttpResponse.json({ items: [] })),
    http.get('/api/v1/users', () => HttpResponse.json({ items: accounts })),
    http.put(url + '/9', async ({ request }) => {
      saved = await request.json();
      return HttpResponse.json({ ok: true });
    }),
  );
});

async function edit() {
  const user = userEvent.setup();
  render(<MemoryRouter><McpPage /></MemoryRouter>);
  await user.click(await screen.findByRole('button', { name: '编辑' }));
  const dialog = within(await screen.findByRole('dialog'));
  return { user, dialog };
}

it('keeps legacy servers open until an admin selects accounts and preserves checks across searches', async () => {
  const { user, dialog } = await edit();
  await user.click(dialog.getByRole('combobox', { name: '调用权限' }));
  await user.click(await screen.findByRole('option', { name: '指定用户' }));
  await user.click(await dialog.findByRole('checkbox', { name: accounts[0].email }));
  const search = dialog.getByRole('searchbox', { name: '允许调用的账号' });
  expect(dialog.queryByText(accounts[2].email)).not.toBeInTheDocument();
  await user.type(search, 'Bob');
  expect(dialog.queryByText(accounts[0].email)).not.toBeInTheDocument();
  await user.click(dialog.getByRole('checkbox', { name: accounts[1].email }));
  await user.click(dialog.getByRole('button', { name: '保存' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  await screen.findByRole('button', { name: '编辑' });
  await waitFor(() => expect(saved).toMatchObject({ access_mode: 'selected', allowed_user_ids: [2, 3], trusted: true }));
});

it('preserves saved selections after a directory error and supports revoking the final grant', async () => {
  server.use(
    http.get(url, () => HttpResponse.json({ items: [{ ...record, AccessMode: 'selected', AllowedUserIDs: [3] }] })),
    http.get('/api/v1/users', () => HttpResponse.json({ error: 'offline' }, { status: 500 }), { once: true }),
  );
  const { user, dialog } = await edit();
  const retry = await dialog.findByRole('button', { name: '重试' });
  const save = dialog.getByRole('button', { name: '保存' });
  expect(save).toBeDisabled();
  await user.click(retry);
  const checked = await dialog.findByRole('checkbox', { name: accounts[1].email });
  expect(checked).toBeChecked();
  await user.click(checked);
  expect(dialog.getByText(/保存后无人可调用/)).toBeInTheDocument();
  await user.click(save);
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  await screen.findByRole('button', { name: '编辑' });
  await waitFor(() => expect(saved).toMatchObject({ access_mode: 'selected', allowed_user_ids: [] }));
});
