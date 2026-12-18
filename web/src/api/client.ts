import { getRefreshToken, getToken, useAuth } from '@/store/auth';
import { getLocale } from '@/i18n/locale';

export class ApiError extends Error {
  status: number;
  code?: string;
  payload?: unknown;
  constructor(message: string, status: number, code?: string, payload?: unknown) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.payload = payload;
  }
}

type RequestOpts = {
  signal?: AbortSignal;
  headers?: Record<string, string>;
  noAuth?: boolean;
  _retryingAfterRefresh?: boolean;
};

const BASE = '/api/v1';
let refreshInFlight: { key: string | null; work: Promise<string | null> } | null = null;

function filenameFromDisposition(disposition: string | null): string | null {
  if (!disposition) return null;
  // RFC 5987 first (filename*=UTF-8''...), then the plain filename="..." form.
  const star = /filename\*\s*=\s*(?:UTF-8|utf-8)''([^;]+)/.exec(disposition);
  if (star) {
    try { return decodeURIComponent(star[1].trim().replace(/^"|"$/g, '')); } catch { /* fall through */ }
  }
  const plain = /filename\s*=\s*("([^"]*)"|[^;]+)/.exec(disposition);
  if (!plain) return null;
  return (plain[2] ?? plain[1]).trim();
}

export type DownloadedFile = { blob: Blob; filename: string };

/**
 * download fetches one authenticated file endpoint and returns its blob.
 *
 * CSV exports used to be triggered with `window.location.href = "/api/v1/..."`,
 * which is a fresh navigation: it carries no `Authorization` header (tokens
 * live in localStorage, there is no auth cookie), so every export button
 * landed on a 401 text page instead of downloading. Fetching with the same
 * bearer token as request() — and refreshing once on 401 — keeps the download
 * inside the authenticated session. The caller turns the blob into a save via
 * saveBlob() (see lib/download.ts).
 */
export async function download(path: string, fallbackName: string, opts: RequestOpts = {}): Promise<DownloadedFile> {
  const buildHeaders = (token: string | null): Record<string, string> => {
    const headers: Record<string, string> = {
      Accept: 'text/csv, application/octet-stream, application/json',
      'Accept-Language': getLocale(),
      ...(opts.headers ?? {}),
    };
    if (token) headers['Authorization'] = `Bearer ${token}`;
    return headers;
  };
  const url = path.startsWith('http') ? path : `${BASE}${path.startsWith('/') ? path : `/${path}`}`;
  // 与 request() 同一口径：token 与 loginKey 成对取值（refreshAccessToken 要这两个
  // 参数 —— 刷新是老 `loginKey` 时代的"单次使用"凭据，key 对不上就不能拿别人
  // 轮换出来的新 token 继续用）。
  const { token, loginKey } = useAuth.getState();

  let res: Response;
  try {
    res = await fetch(url, { method: 'GET', headers: buildHeaders(token), signal: opts.signal });
  } catch (err) {
    if ((err as Error).name === 'AbortError') throw err;
    throw new ApiError((err as Error).message || 'Network error', 0);
  }
  if (res.status === 401 && !opts.noAuth) {
    const nextToken = await refreshAccessToken(loginKey, token);
    // 只有"还是同一个登录会话"才重试：期间被登出/换账号重试会把旧下载带回新会话。
    if (nextToken && loginKey === useAuth.getState().loginKey) {
      res = await fetch(url, { method: 'GET', headers: buildHeaders(nextToken), signal: opts.signal });
    }
  }
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    let code: string | undefined;
    const ct = res.headers.get('content-type') ?? '';
    if (ct.includes('application/json')) {
      const parsed = await res.json().catch(() => null) as Record<string, unknown> | null;
      if (parsed && typeof parsed.error === 'string') msg = parsed.error;
      else if (parsed && typeof parsed.message === 'string') msg = parsed.message;
      if (parsed && typeof parsed.code === 'string') code = parsed.code;
    } else {
      const text = (await res.text().catch(() => '')).trim();
      if (text) msg = `HTTP ${res.status}: ${text.length > 200 ? text.slice(0, 200) + '…' : text}`;
    }
    throw new ApiError(msg, res.status, code);
  }
  const filename = filenameFromDisposition(res.headers.get('content-disposition')) || fallbackName;
  return { blob: await res.blob(), filename };
}

export async function request<T = unknown>(
  method: 'GET' | 'POST' | 'PUT' | 'DELETE' | 'PATCH',
  path: string,
  body?: unknown,
  opts: RequestOpts = {}
): Promise<T> {
  const headers: Record<string, string> = {
    Accept: 'application/json',
    // Tell the backend which language the operator's UI is in. Used by
    // any LLM-driven endpoint (RCA worker, summarizers, future chat
    // helpers) so the generated text matches the SPA. Convention:
    // feedback_ai_output_locale — AI output language follows UI locale.
    'Accept-Language': getLocale(),
    ...(opts.headers ?? {}),
  };

  const { token, loginKey } = useAuth.getState();
  if (!opts.noAuth && token) headers['Authorization'] = `Bearer ${token}`;

  let payload: BodyInit | undefined;
  if (body !== undefined && body !== null) {
    if (body instanceof FormData) {
      // Let the browser set multipart/form-data + boundary; don't JSON it.
      payload = body;
    } else {
      headers['Content-Type'] = 'application/json';
      payload = JSON.stringify(body);
    }
  }

  const url = path.startsWith('http') ? path : `${BASE}${path.startsWith('/') ? path : `/${path}`}`;

  let res: Response;
  try {
    res = await fetch(url, { method, headers, body: payload, signal: opts.signal });
  } catch (err) {
    if ((err as Error).name === 'AbortError') throw err;
    throw new ApiError((err as Error).message || 'Network error', 0);
  }

  const ct = res.headers.get('content-type') ?? '';
  let parsed: unknown = null;
  if (ct.includes('application/json')) {
    try {
      parsed = await res.json();
    } catch {
      parsed = null;
    }
  } else {
    const text = await res.text();
    parsed = text ? text : null;
  }

  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    let code: string | undefined;
    if (parsed && typeof parsed === 'object') {
      const obj = parsed as Record<string, unknown>;
      if (typeof obj.error === 'string') msg = obj.error;
      else if (typeof obj.message === 'string') msg = obj.message;
      if (typeof obj.code === 'string') code = obj.code;
    } else if (typeof parsed === 'string' && parsed.trim()) {
      // Plain-text body (e.g. handlers calling http.Error). Surface a
      // trimmed slice so the UI can show actionable detail like
      // "llm: context deadline exceeded" instead of a bare "HTTP 502".
      const text = parsed.trim();
      msg = `HTTP ${res.status}: ${text.length > 200 ? text.slice(0, 200) + '…' : text}`;
    }
    if (res.status === 401 && !opts.noAuth && !opts._retryingAfterRefresh && loginKey === useAuth.getState().loginKey) {
      const nextToken = await refreshAccessToken(loginKey, token);
      if (nextToken && loginKey === useAuth.getState().loginKey) {
        return request<T>(method, path, body, { ...opts, _retryingAfterRefresh: true });
      }
      // Only force-logout when refresh itself failed — that's the
      // authoritative "session expired" signal. A retry that still
      // 401s (with a fresh token) is some other server-side issue
      // (one buggy route, casbin policy mismatch, missing membership)
      // and should surface the error rather than booting the user.
      if (!nextToken && loginKey === useAuth.getState().loginKey && token === getToken()) {
        useAuth.getState().logout();
      }
    }
    throw new ApiError(msg, res.status, code, parsed);
  }

  return parsed as T;
}

async function refreshAccessToken(key: string | null, failed: string | null): Promise<string | null> {
  if (refreshInFlight?.key === key) return refreshInFlight.work;
  const renew = async () => {
    // The previous tab may already have rotated this single-use credential.
    await useAuth.persist.rehydrate();
    if (key !== useAuth.getState().loginKey) return null;
    if (failed !== getToken()) return getToken();
    const refreshToken = getRefreshToken();
    if (!refreshToken) return null;

    const res = await fetch(`${BASE}/auth/refresh`, {
      method: 'POST',
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/json',
      },
      body: JSON.stringify({ refresh_token: refreshToken }),
      signal: AbortSignal.timeout(12000),
    });

    if (res.status === 401 || res.status === 403) {
      await useAuth.persist.rehydrate();
      return key === useAuth.getState().loginKey && refreshToken !== getRefreshToken() ? getToken() : null;
    }
    if (!res.ok) throw new ApiError('Session refresh unavailable', res.status);

    const parsed = (await res.json()) as {
      access_token?: string;
      refresh_token?: string;
      role?: string;
    } | null;

    if (!parsed?.access_token) {
      return null;
    }

    const current = useAuth.getState();
    if (key !== current.loginKey || refreshToken !== current.refreshToken) return null;
    current.setSession({
      access_token: parsed.access_token,
      refresh_token: parsed.refresh_token ?? refreshToken,
      role: parsed.role ?? current.role ?? 'user',
      email: current.email ?? '',
    }, true);
    return parsed.access_token;
  };
  const work = navigator.locks ? Promise.resolve(navigator.locks.request('ongrid.auth.refresh', renew)) : renew();
  refreshInFlight = { key, work };
  try { return await work; }
  finally { if (refreshInFlight?.work === work) refreshInFlight = null; }
}
