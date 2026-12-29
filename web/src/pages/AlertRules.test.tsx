import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { http, HttpResponse } from 'msw';
import { MemoryRouter } from 'react-router-dom';
import { expect, it, vi } from 'vitest';
import { server } from '@/test/msw-server';
import AlertRulesPage from './AlertRules';

vi.mock('@/store/me', () => ({ usePermissions: () => ({ isAdmin: true }) }));

it('saves a built-in PromQL rule without changing its scope or adding a CPU threshold', async () => {
  localStorage.setItem('ongrid-locale', 'zh-CN');
  const input = {
    rule_key: 'prom_ingest_fail', kind: 'metric_raw', name: 'Prom 写入失败',
    scope_type: 'monitoring_pipeline', join_mode: 'all', severity: 'critical', enabled: true,
    spec: { expr: 'increase(prom_write_total{result="fail"}[5m]) >= 5' },
    labels: { team: 'platform' },
  };
  const rule = { ...input, id: 6, source_type: 'ongrid_builtin' };
  let saved: unknown;
  server.use(
    http.get('/api/v1/alert-rules', () => HttpResponse.json({ items: [rule], total: 1 })),
    http.get('/api/v1/alerts/runtime-info', () => HttpResponse.json({})),
    http.get('/api/v1/notification-channels', () => HttpResponse.json({ items: [], total: 0 })),
    http.put('/api/v1/alert-rules/6', async ({ request }) => {
      saved = await request.json();
      return HttpResponse.json(rule);
    }),
  );

  render(<MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}><AlertRulesPage /></MemoryRouter>);
  fireEvent.click(await screen.findByRole('button', { name: '编辑' }));
  fireEvent.click(screen.getByRole('button', { name: '保存' }));

  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  expect(saved).toMatchObject(input);
  expect(saved).not.toHaveProperty('conditions');
});
