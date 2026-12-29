import { ApiError, request } from './client';
import { tr } from '@/i18n/locale';
import { loginDestination, safeLoginReturn } from '@/lib/loginReturn';
import type { Session } from '@/store/auth';

export type Identity = { id: number; name: string; linked?: boolean; required?: boolean };
export type OIDCPolicy = {
  session_hours: number;
  allowed_domains: string[];
  allow_all_domains: boolean;
  allow_unverified_email: boolean;
  email_claim: string;
  verified_claim: string;
  name_claim: string;
  groups_claim: string;
  extra_scopes: string[];
  userinfo: boolean;
  group_mappings: { group: string; org_id: number }[];
  require_group: boolean;
};
export type OIDCMember = { user_id: number; email: string; required: boolean; admin: boolean };
export type TestReport = {
  provider: string;
  identity: string;
  verified: boolean;
  has_name: boolean;
  from_userinfo: boolean;
  group_count: number;
  org_ids: number[];
  registration: 'disabled' | 'missing_email' | 'unverified' | 'domain_denied' | 'group_denied' | 'missing_organization' | 'eligible';
};
export type Provider = {
  id: number;
  version: number;
  name: string;
  issuer: string;
  client_id: string;
  redirect_url: string;
  enabled: boolean;
  auto_register: boolean;
  org_id: number;
  policy: OIDCPolicy | null;
};

export const loginOptions = () =>
  request<{ items: Identity[] }>('GET', '/auth/sso/providers', undefined, { noAuth: true });
export const listProviders = () => request<{ items: Provider[] }>('GET', '/iam/sso/providers');
export const saveProvider = (provider: Provider, secret: string) =>
  request<Provider>('POST', '/iam/sso/providers', { ...provider, client_secret: secret });
export const deleteProvider = (id: number, version: number) =>
  request<void>('DELETE', '/iam/sso/providers/' + id, { version });
export const identities = () =>
  request<{ items: Identity[]; can_edit: boolean; required: boolean }>('GET', '/me/identities');
export const listMembers = (id: number) =>
  request<{ items: OIDCMember[] }>('GET', '/iam/sso/providers/' + id + '/members');
export const requireOIDC = (id: number, userId: number, required: boolean) =>
  request<void>('PUT', '/iam/sso/providers/' + id + '/members/' + userId, { required });
export const unlink = (id: number, password: string) =>
  request<void>('DELETE', '/me/identities/' + id, { password });

const pendingKey = 'ongrid.oidc.pending';
export type PendingLink = { provider: string; identity: string; state: string };
export const confirmLink = (state: string) =>
  request<void>('POST', '/me/identities/confirm', { state });

export async function startSSO(id: number, from: unknown, password?: string) {
  const link = password !== undefined;
  const path = (link ? '/me/identities/' : '/auth/sso/') + id + '/start';
  const { url } = await request<{ url: string }>('POST', path, link ? { password } : {}, { noAuth: !link });
  redirect(url, { link, from: safeLoginReturn(from) });
}

export async function testProvider(id: number) {
  const { url } = await request<{ url: string }>('POST', '/iam/sso/providers/' + id + '/test', {});
  redirect(url, { test: true });
}

function redirect(url: string, flow: { test: true } | { link: boolean; from: string }) {
  const params = new URL(url).searchParams;
  if (params.get('redirect_uri') !== window.location.origin + '/login/oidc') {
    throw new ApiError('Unexpected redirect URI', 400, 'wrong_origin');
  }
  const state = params.get('state');
  if (!state) throw new Error('Missing OIDC state');
  sessionStorage.setItem(pendingKey, JSON.stringify({ state, ...flow }));
  window.location.assign(url);
}

// Keep only the return path and flow metadata in session storage. The PKCE
// verifier stays in an HttpOnly cookie and the code is exchanged once.
export async function finishSSO(query: URLSearchParams) {
  const flow = JSON.parse(sessionStorage.getItem(pendingKey) ?? 'null');
  const state = query.get('state');
  if (!state || state !== flow?.state || ['code', 'state', 'iss'].some(key => query.getAll(key).length > 1)) {
    throw new ApiError('Invalid state', 400, 'invalid_login');
  }
  sessionStorage.removeItem(pendingKey);
  const code = query.get('code');
  const body = { code, state, iss: query.get('iss') ?? undefined };
  if (flow.test) {
    if (!code || query.has('error')) return { testError: ssoMessage(new ApiError('Cancelled', 400, 'cancelled')) };
    try {
      return { report: await request<TestReport>('POST', '/iam/sso/test/complete', body) };
    } catch (err) { return { testError: ssoMessage(err, true) }; }
  }
  if (!code || query.has('error')) throw new ApiError('Cancelled', 400, 'cancelled');
  if (flow.link) {
    const preview = await request<Omit<PendingLink, 'state'>>('POST', '/me/identities/complete', body);
    return { link: { ...preview, state } };
  }
  const session = await request<Session>('POST', '/auth/sso/complete', body, { noAuth: true });
  return { link: null, to: loginDestination(flow.from, session.role), session };
}

export function ssoMessage(err: unknown, admin = false) {
  switch (err instanceof ApiError && err.code) {
    case 'missing_organization': return tr('目标组织已删除，请检查默认组织和用户组映射。', 'A target organization was removed. Check the default organization and group mappings.');
    case 'wrong_origin': return tr('当前站点与回调地址不一致，请从配置的站点登录。', 'Open the site configured as the redirect URI to sign in.');
    case 'invalid_policy': return tr('请检查允许的域名、属性名称、授权范围和组织映射。', 'Check the allowed domains, claims, scopes and organization mappings.');
    case 'registration_denied': return tr('邮箱域名或用户组不在自动注册范围内，请联系管理员。', 'Your domain or group is outside the registration policy. Contact an administrator.');
    case 'exchange_failed': return tr('授权码交换失败，请检查 Client ID、密钥和回调地址。', 'Code exchange failed. Check the client ID, secret and redirect URI.');
    case 'userinfo_failed': return tr('无法验证 UserInfo 返回的身份，请检查授权范围和主体标识。', 'UserInfo verification failed. Check scopes and the subject identifier.');
    case 'conflict':
      return admin
        ? tr('配置已更新或名称重复，请刷新后重试。', 'The configuration changed or the name is taken. Refresh and retry.')
        : tr('账号已存在或身份已绑定。请用原账号登录，在头像菜单的“登录方式”中查看绑定。', 'Account or identity already in use. Sign in with your original account and check Sign-in methods in your profile menu.');
    case 'invalid_password': return tr('当前密码不正确。', 'Incorrect password.');
    case 'provider_unavailable': return tr('无法连接身份提供商，请检查签发方地址及服务状态。', 'Cannot reach the provider. Check the issuer URL and service status.');
    case 'invalid_config': return tr('请检查组织、客户端信息和地址。正式环境需要 HTTPS。', 'Check organization, client details and URLs. HTTPS is required outside localhost.');
    case 'missing_key': return tr('请先为服务配置加密密钥。', 'Configure a server encryption key first.');
    case 'too_many_attempts': return tr('尝试次数过多，请稍后重试。', 'Too many attempts. Please try again later.');
    case 'cancelled': return tr('身份提供商未完成授权。', 'Authorization was not completed.');
    case 'invalid_login': return tr('授权已失效，请重新发起登录。', 'Authorization expired. Please start again.');
    case 'not_allowed': return tr('此账号暂时无法登录。请确认账号已启用，首次注册时请检查邮箱是否符合此入口的要求。', 'Sign-in is unavailable. Check account access and the provider’s email requirements for new accounts.');
    default: return tr('操作失败，请稍后重试或联系管理员。', 'Please try again later or contact an administrator.');
  }
}
