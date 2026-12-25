import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';

import SettingsLabs from './Labs';
import { server } from '@/test/msw-server';

beforeEach(() => {
  localStorage.setItem('ongrid-locale', 'en-US');
});

describe('SettingsLabs large tool result storage', () => {
  const label = 'Store large tool results';

  it('defaults off and persists an explicit opt-in and opt-out', async () => {
    const saved: unknown[] = [];
    server.use(
      http.get('/api/v1/system-settings', () => HttpResponse.json({ items: [], total: 0 })),
      http.put('/api/v1/system-settings/agent/tool_result_storage_enabled', async ({ request }) => {
        saved.push(await request.json());
        return HttpResponse.json({});
      }),
    );
    render(<MemoryRouter><SettingsLabs /></MemoryRouter>);
    const toggle = await screen.findByRole('switch', { name: label });
    await waitFor(() => expect(toggle).not.toHaveAttribute('aria-disabled', 'true'));
    expect(toggle).not.toBeChecked();
    const user = userEvent.setup();
    await act(async () => { await user.click(toggle); });
    await waitFor(() => expect(saved).toEqual([{ value: 'true', sensitive: false }]));
    await waitFor(() => expect(toggle).not.toHaveAttribute('aria-disabled', 'true'));
    await act(async () => { await user.click(toggle); });
    await waitFor(() => expect(saved).toEqual([{ value: 'true', sensitive: false }, { value: 'false', sensitive: false }]));
  });

  it('loads the saved setting and restores it when saving fails', async () => {
    server.use(
      http.get('/api/v1/system-settings', () => HttpResponse.json({ items: [{ key: 'tool_result_storage_enabled', value: 'true' }], total: 1 })),
      http.put('/api/v1/system-settings/agent/tool_result_storage_enabled', () => HttpResponse.json({ error: 'Storage setting save failed' }, { status: 500 })),
    );
    render(<MemoryRouter><SettingsLabs /></MemoryRouter>);
    const toggle = await screen.findByRole('switch', { name: label });
    await waitFor(() => expect(toggle).toBeChecked());
    await act(async () => { await userEvent.setup().click(toggle); });
    expect(await screen.findByText('Storage setting save failed')).toBeInTheDocument();
    expect(toggle).toBeChecked();
    expect(toggle).not.toHaveAttribute('aria-disabled', 'true');
  });

  it('cannot enable storage when loading settings fails', async () => {
    server.use(http.get('/api/v1/system-settings', () => HttpResponse.json({ error: 'Settings unavailable' }, { status: 500 })));
    render(<MemoryRouter><SettingsLabs /></MemoryRouter>);
    await screen.findByText('Settings unavailable');
    expect(screen.getByRole('switch', { name: label })).toHaveAttribute('aria-disabled', 'true');
  });
});
