import { StrictMode } from 'react';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { http, HttpResponse } from 'msw';
import { beforeEach, describe, expect, it } from 'vitest';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { finishSSO } from '@/api/sso';
import LoginPage from './Login';
import OIDCCallback from './OIDCCallback';
import AdminSSO from './settings/SSO';
import { LoginSessions } from '@/components/LoginSessions';

const key = 'ongrid.oidc.pending';
const session = { access_token: 'fresh', refresh_token: 'refresh', role: 'viewer', email: 'user@example.test' };

function callback(link: boolean, test = false, from = '/dashboard') {
  window.history.replaceState(null, '', '/login/oidc?code=sample&state=test' + (test ? '&iss=https%3A%2F%2Fid.example' : ''));
  sessionStorage.setItem(key, JSON.stringify({ state: 'test', from, link, test }));
  render(
    <StrictMode>
      <MemoryRouter initialEntries={['/login/oidc']}>
        <Routes>
          <Route path="/login/oidc" element={<OIDCCallback />} />
          <Route path="/" element={<p>Home</p>} />
          <Route path="/settings/health" element={<p>Health</p>} />
          <Route path="/dashboard" element={<p>Dashboard</p>} />
          <Route path="/admin/sso" element={<AdminSSO />} />
          <Route path="/account/identities" element={<p>Identities</p>} />
        </Routes>
      </MemoryRouter>
    </StrictMode>,
  );
}

describe('OIDC sign-in', () => {
  beforeEach(() => {
    localStorage.setItem('ongrid-locale', 'zh-CN');
    sessionStorage.clear();
    useAuth.getState().logout();
  });

  it('shows enabled providers alongside the existing password form', async () => {
    server.use(http.get('/api/v1/auth/sso/providers', () => HttpResponse.json({ items: [{ id: 2, name: 'Team' }] })));
    render(<MemoryRouter><LoginPage /></MemoryRouter>);
    expect(await screen.findByRole('button', { name: '使用 Team 登录' })).toBeInTheDocument();
    expect(screen.getByLabelText('密码')).toBeInTheDocument();
  });

  it('consumes a matching callback once in StrictMode and restores the original page', async () => {
    let calls = 0;
    server.use(http.post('/api/v1/auth/sso/complete', async ({ request }) => {
      ++calls;
      expect(request.headers.get('authorization')).toBeNull();
      expect(await request.json()).toEqual({ state: 'test', code: 'sample' });
      return HttpResponse.json(session);
    }));
    callback(false);
    expect(await screen.findByText('Dashboard')).toBeInTheDocument();
    expect(calls).toBe(1);
    expect(window.location.search).toBe('');
    expect(sessionStorage.getItem(key)).toBeNull();
    expect(useAuth.getState()).toMatchObject({ role: 'viewer', token: 'fresh' });
  });

  it.each([['viewer', 'Home'], ['user', 'Home'], ['admin', 'Health']])(
    'checks the signed-in %s role before returning from OIDC to settings', async (role, page) => {
      server.use(http.post('/api/v1/auth/sso/complete', () => HttpResponse.json({ ...session, role })));
      callback(false, false, '/settings/health');
      expect(await screen.findByText(page)).toBeInTheDocument();
    },
  );

  it('lands on home after password login with a stale admin destination', async () => {
    server.use(
      http.get('/api/v1/auth/sso/providers', () => HttpResponse.json({ items: [] })),
      http.post('/api/v1/auth/login', () => HttpResponse.json(session)),
    );
    render(
      <MemoryRouter initialEntries={[{ pathname: '/login', state: { from: '/admin/sso' } }]}>
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/" element={<p>Home</p>} />
          <Route path="/admin/sso" element={<p>Admin</p>} />
        </Routes>
      </MemoryRouter>,
    );
    fireEvent.change(screen.getByLabelText('邮箱'), { target: { value: session.email } });
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'example-password' } });
    fireEvent.click(screen.getByRole('button', { name: '登录' }));
    expect(await screen.findByText('Home')).toBeInTheDocument();
  });

  it('explains the provider requirement after password verification', async () => {
    server.use(
      http.get('/api/v1/auth/sso/providers', () => HttpResponse.json({ items: [{ id: 2, name: 'Team' }] })),
      http.post('/api/v1/auth/login', () => HttpResponse.json({ code: 'oidc_required' }, { status: 403 })),
    );
    render(<MemoryRouter><LoginPage /></MemoryRouter>);
    fireEvent.change(screen.getByLabelText('邮箱'), { target: { value: session.email } });
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'example-password' } });
    fireEvent.click(screen.getByRole('button', { name: '登录' }));
    expect(await screen.findByText(/此账号仅允许单点登录/)).toBeInTheDocument();
    expect(useAuth.getState().token).toBeFalsy();
  });

  it('rejects a state from a different tab without consuming the pending flow', async () => {
    sessionStorage.setItem(key, JSON.stringify({ state: 'expected' }));
    await expect(finishSSO(new URLSearchParams('state=wrong&code=sample'))).rejects.toMatchObject({ code: 'invalid_login' });
    expect(sessionStorage.getItem(key)).toContain('expected');
  });

  it.each(['state=expected', 'code=again', 'iss=other'])('rejects a duplicate callback parameter %s', async duplicate => {
    sessionStorage.setItem(key, JSON.stringify({ state: 'expected', test: true }));
    await expect(finishSSO(new URLSearchParams('state=expected&code=sample&iss=one&' + duplicate)))
      .rejects.toMatchObject({ code: 'invalid_login' });
    expect(sessionStorage.getItem(key)).toContain('expected');
  });

  it.each([
    ['group_denied', '未匹配到指定用户组'],
    ['missing_organization', '目标组织已删除，无法自动注册。请检查默认组织和用户组映射。'],
  ])('previews %s without switching the admin session or issuing a real login', async (registration, reason) => {
    useAuth.getState().setSession({ ...session, role: 'admin' });
    let tests = 0, logins = 0;
    server.use(
      http.get('/api/v1/iam/sso/providers', () => HttpResponse.json({ items: [] })),
      http.get('/api/v1/orgs', () => HttpResponse.json({ items: [] })),
      http.post('/api/v1/auth/sso/complete', () => { ++logins; return HttpResponse.json(session); }),
      http.post('/api/v1/iam/sso/test/complete', async ({ request }) => {
        ++tests;
        expect(request.headers.get('authorization')).toBe('Bearer fresh');
        expect(await request.json()).toEqual({ state: 'test', code: 'sample', iss: 'https://id.example' });
        return HttpResponse.json({ provider: 'Team', identity: 'u***@example.test', verified: true,
          group_count: 0, org_ids: [], registration });
      }),
    );
    callback(false, true);
    expect(await screen.findByText('Team · 身份验证成功')).toBeInTheDocument();
    expect(screen.getByText(reason)).toBeInTheDocument();
    expect(screen.queryByText(/符合自动注册条件/)).not.toBeInTheDocument();
    expect([tests, logins]).toEqual([1, 0]);
    expect(sessionStorage.getItem(key)).toBeNull();
    expect(useAuth.getState()).toMatchObject({ role: 'admin', token: 'fresh' });
  });

  it('keeps a new connection disabled and submits explicit registration and claim mappings', async () => {
    useAuth.getState().setSession({ ...session, role: 'admin' });
    let sent;
    server.use(
      http.get('/api/v1/iam/sso/providers', () => HttpResponse.json({ items: [] })),
      http.get('/api/v1/orgs', () => HttpResponse.json({ items: [{ id: 2, name: 'Ops' }] })),
      http.post('/api/v1/iam/sso/providers', async ({ request }) => {
        sent = await request.json();
        return HttpResponse.json({ ...sent as object, id: 1, version: 1 });
      }),
    );
    render(<MemoryRouter><AdminSSO /></MemoryRouter>);
    await screen.findByText('尚未添加身份提供商');
    fireEvent.click(screen.getByRole('button', { name: '添加身份提供商' }));
    expect(screen.getByRole('switch', { name: '要求邮箱已验证' })).toBeChecked();
    const fill = (name: string, value: string) => fireEvent.change(screen.getByLabelText(name), { target: { value } });
    fill('登录入口名称', 'Team');
    fill('签发方地址 (Issuer)', 'https://id.example');
    fill('Client ID', 'client');
    fill('Client Secret', 'test-secret');
    fill('最长会话时间（小时）', '8');
    fill('允许的邮箱域名', 'alpha.test， beta.test');
    fireEvent.click(screen.getByRole('button', { name: '添加映射' }));
    fill('用户组 1', 'Ops');
    fireEvent.click(screen.getByRole('switch', { name: '仅允许匹配到用户组的新用户注册' }));
    fireEvent.click(screen.getByText('属性映射与授权范围'));
    fill('用户组', 'teams');
    fill('额外授权范围', 'groups custom');
    fireEvent.click(screen.getByRole('button', { name: '保存' }));
    expect(await screen.findByText('已停用')).toBeInTheDocument();
    expect(sent).toMatchObject({ enabled: false, auto_register: true, org_id: 2, policy: {
      allowed_domains: ['alpha.test', 'beta.test'], allow_all_domains: false, allow_unverified_email: false, require_group: true, session_hours: 8,
      group_mappings: [{ group: 'Ops', org_id: 2 }], groups_claim: 'teams', extra_scopes: ['groups', 'custom'],
    } });
  });

  function renderProvider(enabled: boolean, linked: boolean, status = 204, code = '') {
    useAuth.getState().setSession({ ...session, role: 'admin' });
    const path = '/api/v1/iam/sso/providers';
    const provider = { id: 7, version: 3, name: 'Retired', issuer: 'https://id.example', enabled };
    const requests: unknown[] = [];
    server.use(
      http.get(path, () => HttpResponse.json({ items: [provider] })),
      http.get('/api/v1/orgs', () => HttpResponse.json({ items: [] })),
      http.get(path + '/7/members', () => HttpResponse.json({ items: linked ? [{ user_id: 8 }] : [], total: linked ? 1 : 0 })),
      http.delete(path + '/7', async ({ request }) => {
        requests.push(await request.json());
        return status === 204 ? new HttpResponse(null, { status }) : HttpResponse.json({ code }, { status });
      }),
    );
    render(<MemoryRouter><AdminSSO /></MemoryRouter>);
    return requests;
  }

  it.each([
    [true, false, /停用此入口/],
    [false, true, /解除绑定/],
  ] as const)('blocks deletion when enabled=%s or linked=%s', async (enabled, linked, message) => {
    const requests = renderProvider(enabled, linked);
    fireEvent.click(await screen.findByRole('button', { name: '删除' }));
    expect(await screen.findByText(message)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: '确认' }));
    expect(screen.getByText('Retired')).toBeInTheDocument();
    expect(requests).toHaveLength(0);
  });

  it('deletes only the confirmed provider version and restores the empty state', async () => {
    const requests = renderProvider(false, false);
    let checks = 0;
    server.use(http.get('/api/v1/iam/sso/providers/7/members', () => {
      ++checks;
      return HttpResponse.json({ items: [], total: 0 });
    }));
    const remove = await screen.findByRole('button', { name: '删除' });
    remove.focus();
    fireEvent.click(remove);
    fireEvent.click(remove);
    expect(await screen.findByText(/永久删除.*Retired/)).toBeInTheDocument();
    expect(checks).toBe(1);
    fireEvent.click(screen.getByRole('button', { name: '取消' }));
    await waitFor(() => expect(remove).toHaveAttribute('aria-disabled', 'false'));
    await waitFor(() => expect(remove).toHaveFocus());
    expect(requests).toHaveLength(0);
    fireEvent.click(remove);
    fireEvent.click(await screen.findByRole('button', { name: '确认' }));
    expect(await screen.findByText('尚未添加身份提供商')).toBeInTheDocument();
    expect(requests).toEqual([{ version: 3 }]);
  });

  it.each([
    ['provider_linked', /解除绑定/],
    ['provider_enabled', /停用此入口/],
    ['conflict', /刷新页面/],
  ] as const)('keeps the provider if the server rejects deletion with %s', async (code, message) => {
    const requests = renderProvider(false, false, 409, code);
    fireEvent.click(await screen.findByRole('button', { name: '删除' }));
    fireEvent.click(await screen.findByRole('button', { name: '确认' }));
    expect(await screen.findByText(message)).toBeInTheDocument();
    expect(screen.getByText('Retired')).toBeInTheDocument();
    expect(requests).toHaveLength(1);
  });

  it('keeps verification on for old policies and round-trips an explicit opt-out', async () => {
    useAuth.getState().setSession({ ...session, role: 'admin' });
    const provider = {
      id: 1, version: 1, name: 'Team', issuer: 'https://id.example', client_id: 'client',
      redirect_url: window.location.origin + '/login/oidc', enabled: true, auto_register: true, org_id: 2,
      policy: { allowed_domains: ['example.test'], allow_all_domains: false, verified_claim: 'work_verified' },
    };
    const sent: unknown[] = [];
    server.use(
      http.get('/api/v1/iam/sso/providers', () => HttpResponse.json({ items: [provider] })),
      http.get('/api/v1/orgs', () => HttpResponse.json({ items: [{ id: 2, name: 'Ops' }] })),
      http.post('/api/v1/iam/sso/providers', async ({ request }) => {
        const body = await request.json();
        sent.push(body);
        return HttpResponse.json(body);
      }),
    );
    render(<MemoryRouter><AdminSSO /></MemoryRouter>);
    const edit = () => screen.getByRole('button', { name: '编辑' });
    const toggle = () => screen.getByRole('switch', { name: '要求邮箱已验证' });
    const save = () => fireEvent.click(screen.getByRole('button', { name: '保存' }));
    await screen.findByText('Team');
    fireEvent.click(edit());
    expect(toggle()).toBeChecked();
    fireEvent.click(toggle());
    expect(screen.getByText(/用户无法自行修改/)).toBeInTheDocument();
    save();
    expect(await screen.findByText('允许未验证的邮箱')).toBeInTheDocument();
    expect(sent[0]).toMatchObject({ policy: { allow_unverified_email: true, verified_claim: 'work_verified', allowed_domains: ['example.test'] } });
    fireEvent.click(edit());
    expect(toggle()).not.toBeChecked();
    fireEvent.click(toggle());
    save();
    await screen.findByRole('button', { name: '编辑' });
    expect(sent[1]).toMatchObject({ policy: { allow_unverified_email: false } });
    expect(screen.queryByText('允许未验证的邮箱')).not.toBeInTheDocument();
  });

  it('distinguishes an allowed unverified address from a verified one in the preview', async () => {
    useAuth.getState().setSession({ ...session, role: 'admin' });
    server.use(
      http.get('/api/v1/iam/sso/providers', () => HttpResponse.json({ items: [] })),
      http.get('/api/v1/orgs', () => HttpResponse.json({ items: [{ id: 2, name: 'Ops' }] })),
      http.post('/api/v1/iam/sso/test/complete', () => HttpResponse.json({
        provider: 'Team', identity: '#0123456789', verified: false, group_count: 0, org_ids: [2], registration: 'eligible',
      })),
    );
    callback(false, true);
    expect(await screen.findByText('邮箱未验证（此入口允许）')).toBeInTheDocument();
    expect(screen.getByText(/符合自动注册条件/)).toHaveTextContent('Ops');
  });

  it('only revokes a selected user session after confirmation', async () => {
    useAuth.getState().setSession({ ...session, role: 'admin' });
    let revoked = 0;
    const path = '/api/v1/users/12/sessions';
    server.use(
      http.get(path, () => HttpResponse.json({ items: [{ id: 'example', provider: 'Team',
        current: false, created_at: '2026-11-01T10:00:00Z', expires_at: '2026-11-01T18:00:00Z' }] })),
      http.delete(path + '/example', () => { ++revoked; return new HttpResponse(null, { status: 204 }); }),
    );
    render(<LoginSessions userId={12} email="subject@example.test" onClose={() => {}} />);
    fireEvent.click(await screen.findByRole('button', { name: '强制下线' }));
    fireEvent.click(await screen.findByRole('button', { name: '取消' }));
    expect(revoked).toBe(0);
    fireEvent.click(await screen.findByRole('button', { name: '强制下线' }));
    fireEvent.click(await screen.findByRole('button', { name: '确认' }));
    expect(await screen.findByText('暂无有效会话')).toBeInTheDocument();
    expect(revoked).toBe(1);
    expect(useAuth.getState().token).toBe('fresh');
  });

  it('requires a separate confirmation before linking and preserves the local session', async () => {
    useAuth.getState().setSession({ ...session, role: 'user' });
    let confirmations = 0;
    server.use(
      http.post('/api/v1/me/identities/complete', () => HttpResponse.json({ provider: 'Team', identity: 'u***@example.test' })),
      http.post('/api/v1/me/identities/confirm', async ({ request }) => {
        ++confirmations;
        expect(request.headers.get('authorization')).toBe('Bearer fresh');
        expect(await request.json()).toEqual({ state: 'test' });
        return new HttpResponse(null, { status: 204 });
      }),
    );
    callback(true);
    expect(await screen.findByText('Team · u***@example.test')).toBeInTheDocument();
    expect(confirmations).toBe(0);
    fireEvent.click(screen.getByRole('button', { name: '确认绑定' }));
    expect(await screen.findByText('Identities')).toBeInTheDocument();
    expect(confirmations).toBe(1);
    expect(useAuth.getState().role).toBe('user');
  });
});
