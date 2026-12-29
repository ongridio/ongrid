import { useEffect, useState, type FormEvent } from 'react';
import { Check, Copy, KeyRound, Plus } from 'lucide-react';
import { useLocation, useNavigate } from 'react-router-dom';
import { ApiError } from '@/api/client';
import { listOrgs, type Org } from '@/api/orgs';
import { deleteProvider, listMembers, listProviders, saveProvider, ssoMessage, testProvider, type OIDCPolicy, type Provider } from '@/api/sso';
import { Modal } from '@/components/Modal';
import { Button, Card, EmptyStateCard, Input, Label, Switch } from '@/components/ui';
import { useDialogs } from '@/components/ui/useDialogs';
import { OIDCMembers, OIDCResult } from './OIDCControls';
import { Claims, Registration } from './OIDCPolicyFields';
import { useI18n } from '@/i18n/locale';
import { useAssistantPage } from '@/lib/assistantPage';

const callbackURL = window.location.origin + '/login/oidc';

function CallbackURL({ url }: { url: string }) {
  const { tr } = useI18n();
  const [copied, setCopied] = useState(false);
  const [failed, setFailed] = useState(false);
  async function copy() {
    try {
      await navigator.clipboard.writeText(url);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch { setFailed(true); }
  }
  return (
    <div className="space-y-1.5">
      <p className="text-xs font-medium text-zinc-300">{tr('回调地址', 'Redirect URI')}</p>
      <div className="flex items-center gap-2 rounded-lg border border-zinc-800 bg-zinc-950/50 px-3 py-1.5">
        <code className="min-w-0 flex-1 select-all break-all text-xs text-zinc-200">{url}</code>
        <Button variant="subtle" size="sm" onClick={copy} className="shrink-0 gap-1.5">
          {copied ? <Check size={13} /> : <Copy size={13} />}
          {copied ? tr('已复制', 'Copied') : tr('复制', 'Copy')}
        </Button>
      </div>
      <p className="text-xs text-zinc-500">{failed ? tr('请选中地址手动复制。', 'Select and copy the URL manually.') : tr('将此地址填入身份提供商的应用配置中。', 'Register this exact URL with your identity provider.')}</p>
    </div>
  );
}

export default function AdminSSO() {
  const { tr } = useI18n();
  const [providers, setProviders] = useState<Provider[]>([]);
  const [orgs, setOrgs] = useState<Org[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [draft, setDraft] = useState<Provider | null>(null);
  const [members, setMembers] = useState<Provider | null>(null);
  const [testing, setTesting] = useState<number | null>(null);
  const [deleting, setDeleting] = useState<number | null>(null);
  const { alertAction, confirmAction, dialog } = useDialogs();
  const [testError, setTestError] = useState('');
  const { state } = useLocation();
  const navigate = useNavigate();

  function clearResult() {
    setTestError('');
    if (state) navigate('/admin/sso', { replace: true, state: null });
  }

  async function test(id: number) {
    clearResult();
    setTesting(id);
    try { await testProvider(id); }
    catch (err) { setTestError(ssoMessage(err, true)); }
    finally { setTesting(null); }
  }
  useAssistantPage('单点登录', 'Single sign-on', { providerCount: providers.length });

  useEffect(() => {
    void Promise.all([listProviders(), listOrgs()]).then(([configs, organizations]) => {
      setProviders(configs.items);
      setOrgs(organizations.items);
    }).catch(err => setError(ssoMessage(err, true))).finally(() => setLoading(false));
  }, []);

  const defaultOrg = orgs.find(o => !o.parent_id)?.id ?? orgs[0]?.id ?? 0;
  function add() {
    setDraft({ id: 0, version: 0, issuer: '', client_id: '', name: '', redirect_url: callbackURL,
      enabled: false, auto_register: true, org_id: defaultOrg, policy: null });
  }
  function saved(provider: Provider) {
    clearResult();
    setProviders(old => [...old.filter(p => p.id !== provider.id), provider].sort((a, b) => a.id - b.id));
    setDraft(null);
  }

  async function remove(p: Provider) {
    if (deleting !== null) return;
    const disableFirst = tr('请先点击“编辑”，停用此入口并保存，再删除。', 'Select Edit, disable this provider and save before deleting it.');
    const unlinkFirst = tr('此入口仍有绑定账号。请在“已绑定账号”中检查登录限制，并请用户在“登录方式”中解除绑定。', 'Review restrictions under Linked accounts, then ask users to unlink this provider under Sign-in methods.');
    if (p.enabled) return alertAction(disableFirst);
    setDeleting(p.id);
    try {
      const members = await listMembers(p.id);
      if (members.items.length > 0) return alertAction(unlinkFirst);
      if (!await confirmAction(tr(
        `确定永久删除身份提供商“${p.name}”及其客户端密钥吗？此操作无法撤销。`,
        `Permanently delete provider “${p.name}” and its client secret? This cannot be undone.`,
      ))) return;
      await deleteProvider(p.id, p.version);
      clearResult();
      setProviders(old => old.filter(item => item.id !== p.id));
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.code === 'provider_enabled') return alertAction(disableFirst);
        if (err.code === 'provider_linked') return alertAction(unlinkFirst);
        if (err.status === 404 || err.code === 'conflict') {
          return alertAction(tr('配置已更改或删除，请刷新页面后重试。', 'This provider changed or was deleted. Refresh the page and try again.'));
        }
      }
      return alertAction(ssoMessage(err, true));
    } finally { setDeleting(null); }
  }

  const addButton = <Button variant="primary" onClick={add} className="gap-1.5">
    <Plus size={15} />{tr('添加身份提供商', 'Add provider')}
  </Button>;
  return (
    <div className="mx-auto max-w-4xl space-y-5 p-4 pb-20 sm:p-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-base font-semibold text-zinc-100">{tr('单点登录', 'Single sign-on')}</h2>
          <p className="mt-1 text-xs leading-5 text-zinc-400">{tr('通过 OpenID Connect 登录 Ongrid。可在启用前测试登录，测试不会创建账号。', 'Use OpenID Connect to sign in. Test before enabling without creating accounts.')}</p>
        </div>
        {providers.length > 0 && addButton}
      </div>
      {error && <p role="alert" className="text-sm text-red-400">{error}</p>}
      <OIDCResult report={state?.report} error={testError || state?.testError} orgs={orgs} close={clearResult} />
      {loading && <p className="text-sm text-zinc-500">{tr('加载中…', 'Loading…')}</p>}
      {!loading && !error && providers.length === 0 && (
        <EmptyStateCard icon={KeyRound} action={addButton} title={tr('尚未添加身份提供商', 'No providers yet')}
          hint={tr('添加并启用后，用户可在登录页选择相应入口。', 'Enabled providers appear on the sign-in page.')} />
      )}
      {providers.map(p => (
        <Card key={p.id} className="space-y-4">
          <div className="flex flex-wrap items-center gap-3">
            <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg bg-zinc-800 text-zinc-300"><KeyRound size={18} /></div>
            <div className="min-w-0 flex-1 basis-44">
              <div className="flex flex-wrap items-center gap-2">
                <h3 className="break-all text-sm font-medium text-zinc-100">{p.name}</h3>
                <span className={p.enabled ? 'text-xs text-emerald-500' : 'text-xs text-zinc-500'}>{p.enabled ? tr('已启用', 'Enabled') : tr('已停用', 'Disabled')}</span>
              </div>
              <p className="mt-1 truncate text-xs text-zinc-400">OIDC · {p.issuer}</p>
            </div>
            <div className="flex flex-wrap gap-2">
              <Button size="sm" variant="outline" disabled={testing !== null || deleting !== null} onClick={() => void test(p.id)}>
                {testing === p.id ? tr('正在连接…', 'Connecting…') : tr('测试登录', 'Test sign-in')}
              </Button>
              <Button size="sm" variant="outline" disabled={deleting === p.id} onClick={() => setMembers(p)}>{tr('已绑定账号', 'Linked accounts')}</Button>
              <div className="flex gap-2">
                <Button size="sm" variant="outline" disabled={deleting === p.id} onClick={() => setDraft(p)}>{tr('编辑', 'Edit')}</Button>
                {/* Keep the trigger focusable while checking links so Cancel can return focus to it. */}
                <Button size="sm" variant="dangerGhost" disabled={testing !== null} aria-disabled={deleting !== null}
                  className="aria-disabled:opacity-50" onClick={() => void remove(p)}>
                  {tr('删除', 'Delete')}
                </Button>
              </div>
            </div>
          </div>
          <div className="flex flex-wrap items-center gap-x-6 gap-y-2 border-t border-zinc-800 pt-3 text-xs text-zinc-400">
            {p.auto_register ? <>
              <span className="break-all">{tr('自动注册', 'Auto-register')} {!p.policy || p.policy.allow_all_domains
                ? <strong className="font-medium text-amber-500">{tr('不限邮箱域名', 'Any email domain')}</strong>
                : <strong className="font-medium text-zinc-200">{p.policy.allowed_domains.join(', ')}</strong>}</span>
              {p.policy?.allow_unverified_email && <strong className="font-medium text-amber-500">{tr('允许未验证的邮箱', 'Unverified emails allowed')}</strong>}
              {!p.policy?.require_group && <span>{tr('默认组织', 'Default organization')} <strong className="break-all font-medium text-zinc-200">{orgs.find(o => o.id === p.org_id)?.name ?? tr('组织已删除，请重新选择', 'Organization removed, select another')}</strong></span>}
              {!!p.policy?.group_mappings?.length && <span>{tr('用户组映射', 'Group mappings')} {p.policy.group_mappings.length}{p.policy.require_group && tr('（必须匹配）', ' (match required)')}</span>}
              <span>{tr('初始角色', 'Initial role')} <strong className="font-medium text-zinc-200">viewer</strong></span>
            </> : tr('仅已绑定的账号可以登录', 'Only linked accounts can sign in')}
            <span>{tr('最长会话', 'Session limit')} {p.policy?.session_hours || 24} h</span>
          </div>
        </Card>
      ))}
      <Card><CallbackURL url={callbackURL} /></Card>
      <p className="text-xs leading-5 text-zinc-400">{tr('已有账号请登录后从头像菜单进入“登录方式”绑定。绑定保留原有角色和组织。', 'Existing users can link an account under Sign-in methods in the profile menu. Roles and memberships stay unchanged.')}</p>
      {draft && <ProviderEditor initial={draft} orgs={orgs} onClose={() => setDraft(null)} onSave={saved} />}
      {members && <OIDCMembers provider={members} close={() => setMembers(null)} />}
      {dialog}
    </div>
  );
}

function ProviderEditor({ initial, orgs, onClose, onSave }: {
  initial: Provider; orgs: Org[]; onClose(): void; onSave(p: Provider): void;
}) {
  const { tr } = useI18n();
  const [p, set] = useState(initial);
  const [policy, setPolicy] = useState<OIDCPolicy>(() => ({
    allow_all_domains: !!initial.id && initial.auto_register, allow_unverified_email: false, require_group: false, userinfo: false,
    email_claim: 'email', verified_claim: 'email_verified', name_claim: 'name', groups_claim: 'groups',
    ...initial.policy, group_mappings: initial.policy?.group_mappings ?? [],
    session_hours: initial.policy?.session_hours || 24,
    allowed_domains: initial.policy?.allowed_domains ?? [], extra_scopes: initial.policy?.extra_scopes ?? [],
  }));
  const update = (patch: Partial<OIDCPolicy>) => setPolicy(prev => ({ ...prev, ...patch }));
  const [secret, setSecret] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const editing = !!p.id;
  const validOrg = orgs.some(o => o.id === p.org_id);

  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    setError('');
    setBusy(true);
    const fields = new FormData(e.currentTarget);
    const values = (field: string) => String(fields.get(field) ?? '').split(/[\s,，]+/).filter(Boolean);
    const allowed_domains = !p.auto_register ? policy.allowed_domains : policy.allow_all_domains ? [] : values('domains');
    try { onSave(await saveProvider({ ...p, policy: { ...policy, allowed_domains, extra_scopes: values('scopes') } }, secret)); }
    catch (err) { setError(ssoMessage(err, true)); }
    finally { setBusy(false); }
  }

  return (
    <Modal open onClose={() => { if (!busy) onClose(); }} size="lg"
      title={editing ? tr('编辑身份提供商', 'Edit provider') : tr('添加身份提供商', 'Add provider')}
      footer={<>
        {error && <p role="alert" className="mr-auto text-xs text-red-400">{error}</p>}
        <Button onClick={onClose} disabled={busy}>{tr('取消', 'Cancel')}</Button>
        <Button variant="primary" type="submit" form="oidc-provider" disabled={busy || (p.enabled && p.auto_register && !validOrg)}>
          {busy ? tr('正在验证…', 'Checking…') : tr('保存', 'Save')}
        </Button>
      </>}>
      <form id="oidc-provider" className="space-y-4" onSubmit={submit}>
        <div className="flex items-center justify-between gap-4">
          <Label htmlFor="oidc-enabled">{tr('在登录页启用此入口', 'Enable this sign-in option')}</Label>
          <Switch id="oidc-enabled" checked={p.enabled} onCheckedChange={enabled => set({ ...p, enabled })} />
        </div>
        {initial.enabled && !p.enabled && <p className="text-xs text-amber-500">{tr('停用后，此入口的会话将全部下线。仅限此入口的账号将无法登录。', 'Disabling ends all sessions from this provider and blocks accounts that require it.')}</p>}
        <div className="space-y-1.5">
          <Label htmlFor="oidc-name">{tr('登录入口名称', 'Provider name')}</Label>
          <Input id="oidc-name" className="w-full" required maxLength={96} value={p.name} placeholder={tr('例如，企业账号', 'e.g. Company account')} onChange={e => set({ ...p, name: e.target.value })} />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="oidc-issuer">{tr('签发方地址 (Issuer)', 'Issuer URL')}</Label>
          <Input id="oidc-issuer" className="w-full" required type="url" disabled={editing} placeholder="https://id.example.com" value={p.issuer} onChange={e => set({ ...p, issuer: e.target.value })} />
        </div>
        <div className="grid gap-3 sm:grid-cols-2">
          <div className="space-y-1.5">
            <Label htmlFor="oidc-client">Client ID</Label>
            <Input id="oidc-client" className="w-full" required disabled={editing} value={p.client_id} onChange={e => set({ ...p, client_id: e.target.value })} />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="oidc-secret">Client Secret</Label>
            <Input id="oidc-secret" className="w-full" type="password" autoComplete="new-password" required={!editing} value={secret}
              placeholder={editing ? tr('留空保留原密钥', 'Leave blank to keep current secret') : ''} onChange={e => setSecret(e.target.value)} />
          </div>
        </div>
        {editing && <p className="text-xs text-zinc-500">{tr('更换签发方或 Client ID 时，请新增提供商并重新绑定。', 'Add a new provider and link again to change issuer or client ID.')}</p>}
        <CallbackURL url={p.redirect_url} />
        <div className="space-y-1.5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <Label htmlFor="oidc-hours">{tr('最长会话时间（小时）', 'Maximum session duration (hours)')}</Label>
            <Input id="oidc-hours" className="w-24" type="number" min={1} max={720} required value={policy.session_hours || ''}
              onChange={e => update({ session_hours: Number(e.target.value) })} />
          </div>
          <p className="text-xs leading-5 text-zinc-400">{tr('1 至 720 小时，对新会话生效。到期后需重新通过身份提供商登录。', '1 to 720 hours for new sessions. Sign in through the provider again when the limit is reached.')}</p>
        </div>
        {p.redirect_url !== callbackURL && <Button variant="outline" size="sm" onClick={() => set({ ...p, redirect_url: callbackURL })}>{tr('改用当前站点地址', 'Use current site URL')}</Button>}
        <div className="space-y-3 border-t border-zinc-800 pt-4">
          <div className="flex items-center justify-between gap-4">
            <Label htmlFor="oidc-register">{tr('首次登录自动注册', 'Auto-register on first sign-in')}</Label>
            <Switch id="oidc-register" checked={p.auto_register} onCheckedChange={auto_register => set({ ...p, auto_register, org_id: p.org_id || orgs.find(o => !o.parent_id)?.id || 0 })} />
          </div>
          {p.auto_register && <Registration policy={policy} update={update} orgs={orgs} orgID={p.org_id} setOrg={org_id => set({ ...p, org_id })} />}
          <p className="text-xs leading-5 text-zinc-400">
            {p.auto_register
              ? tr('新用户的平台和组织初始角色均为 viewer。后续登录不重置角色或组织。', 'New users get viewer on the platform and in each organization. Later sign-ins preserve roles and memberships.')
              : tr('仅允许已绑定的账号登录。', 'Only linked accounts can sign in.')}
          </p>
        </div>
        <Claims policy={policy} update={update} />
      </form>
    </Modal>
  );
}
