import { beforeEach, describe, expect, it } from 'vitest';
import { http, HttpResponse } from 'msw';
import { server } from '@/test/msw-server';
import { useAuth } from '@/store/auth';
import { request } from './client';

const session = { access_token: 'old', refresh_token: 'first', email: 'person@example.test', role: 'viewer' };
const failed = () => HttpResponse.json({ code: 'expired' }, { status: 401 });

describe('interactive session refresh', () => {
  beforeEach(() => {
    useAuth.getState().setSession(session);
    server.use(http.get('/api/v1/fixture', ({ request }) =>
      request.headers.get('authorization') === 'Bearer new' ? HttpResponse.json({ ok: true }) : failed()));
  });

  it('shares a single refresh across requests and retains the rotated credential', async () => {
    let count = 0;
    const key = useAuth.getState().loginKey;
    server.use(http.post('/api/v1/auth/refresh', async ({ request }) => {
      count++;
      expect(await request.json()).toEqual({ refresh_token: 'first' });
      return HttpResponse.json({ access_token: 'new', refresh_token: 'second' });
    }));
    const results = await Promise.all([request('GET', '/fixture'), request('GET', '/fixture')]);
    expect(results).toEqual([{ ok: true }, { ok: true }]);
    expect(count).toBe(1);
    expect(useAuth.getState()).toMatchObject({ token: 'new', refreshToken: 'second', loginKey: key });
  });

  it('never restores a session when logout wins a race with refresh', async () => {
    server.use(http.post('/api/v1/auth/refresh', () => {
      useAuth.getState().logout();
      return HttpResponse.json({ access_token: 'new', refresh_token: 'second' });
    }));
    await expect(request('GET', '/fixture')).rejects.toMatchObject({ status: 401 });
    expect(useAuth.getState().token).toBeNull();
  });

  it('does not retry requests under a different account', async () => {
    server.use(http.post('/api/v1/auth/refresh', () => {
      useAuth.getState().setSession({ ...session, access_token: 'other', email: 'other@example.test' });
      return failed();
    }));
    await expect(request('GET', '/fixture')).rejects.toMatchObject({ status: 401 });
    expect(useAuth.getState().token).toBe('other');
  });

  it('ends a revoked login but keeps credentials on transient server failures', async () => {
    server.use(http.post('/api/v1/auth/refresh', () => new HttpResponse(null, { status: 503 })));
    await expect(request('GET', '/fixture')).rejects.toMatchObject({ status: 503 });
    expect(useAuth.getState().token).toBe('old');
    server.use(http.post('/api/v1/auth/refresh', failed));
    await expect(request('GET', '/fixture')).rejects.toMatchObject({ status: 401 });
    expect(useAuth.getState().token).toBeNull();
  });
});
