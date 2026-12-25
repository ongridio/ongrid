import { useEffect, useState, type FormEvent } from 'react';
import { KeyRound } from 'lucide-react';
import { identities, startSSO, unlink, ssoMessage, type Identity } from '@/api/sso';
import { Modal } from '@/components/Modal';
import { LoginSessions } from '@/components/LoginSessions';
import { Button, Card, Input, Label, PageHeader } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { useAuth } from '@/store/auth';
import { useMe } from '@/store/me';

export default function SignInMethods() {
  const { tr } = useI18n();
  const email = useAuth(s => s.email);
  const role = useAuth(s => s.role);
  const { me } = useMe();
  const [options, setOptions] = useState<Awaited<ReturnType<typeof identities>>>();
  const [selected, setSelected] = useState<Identity | null>(null);
  const [password, setPassword] = useState('');
  const [sessions, setSessions] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  useEffect(() => {
    void identities().then(setOptions).catch(err => setError(ssoMessage(err)));
    const reset = () => { setPassword(''); setBusy(false); setSelected(null); };
    window.addEventListener('pageshow', reset);
    return () => window.removeEventListener('pageshow', reset);
  }, []);

  function close() {
    setError('');
    setPassword('');
    setSelected(null);
  }

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (!selected) return;
    setBusy(true);
    setError('');
    try {
      if (selected.linked) {
        await unlink(selected.id, password);
        setOptions(await identities());
        close();
      } else {
        await startSSO(selected.id, '/account/identities', password);
      }
    } catch (err) { setError(ssoMessage(err)); }
    finally { setPassword(''); setBusy(false); }
  }

  return (
    <main className="flex min-w-0 flex-1 flex-col overflow-y-auto">
      <PageHeader title={tr('登录方式', 'Sign-in methods')} subtitle={tr('个人账号', 'My account')} />
      <div className="mx-auto w-full max-w-2xl space-y-5 p-4 sm:p-6">
        <Card className="space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="break-all text-sm font-medium">{email}</h2>
            <span className="text-xs text-zinc-400">{tr('平台角色', 'Platform role')} · {me?.role ?? role}</span>
          </div>
          {me?.memberships?.map(m => <p key={m.org_id} className="break-all text-xs text-zinc-400">{m.org_name} · {m.role}</p>)}
          <Button variant="outline" size="sm" onClick={() => setSessions(true)}>{tr('登录会话', 'Sign-in sessions')}</Button>
        </Card>
        {sessions && <LoginSessions email={email ?? ''} onClose={() => setSessions(false)} />}
        <h2 className="text-sm font-medium">{tr('单点登录', 'Single sign-on')}</h2>
        {error && !selected && <p role="alert" className="text-sm text-red-400">{error}</p>}
        {!options && !error && <p className="text-sm text-zinc-400">{tr('加载中…', 'Loading…')}</p>}
        {options && <Card className="divide-y divide-zinc-800 py-1">
          {options.items.length === 0 && <p className="py-4 text-sm text-zinc-400">{tr('暂时没有可用的身份提供商。', 'No providers available.')}</p>}
          {options.items.map(item => (
            <div key={item.id} className="flex items-center gap-3 py-4">
              <KeyRound size={17} className="shrink-0 text-zinc-400" />
              <div className="min-w-0 flex-1">
                <p className="break-all text-sm font-medium">{item.name}</p>
                <p className="mt-1 text-xs text-zinc-400">{item.required ? tr('仅限此入口登录', 'Required for sign-in') : item.linked ? tr('已绑定', 'Linked') : tr('未绑定', 'Not linked')}</p>
              </div>
              {options.can_edit && <Button variant={item.linked ? 'outline' : 'primary'} size="sm"
                onClick={() => setSelected(item)}>{item.linked ? tr('解除绑定', 'Unlink') : tr('绑定', 'Link')}</Button>}
            </div>
          ))}
        </Card>}
        {!!options?.items.length && <p className="text-xs leading-5 text-zinc-400">{options.required
          ? tr('管理员已要求通过指定的单点登录入口访问。如需更改，请联系管理员。', 'An administrator requires a specific sign-in provider. Contact them to change it.')
          : options.can_edit
          ? tr('绑定和解绑需要验证当前密码。此操作不会更改角色或组织。', 'Confirm your password to link or unlink. Roles and memberships stay unchanged.')
          : tr('此账号尚未设置本地密码。如需更改登录方式，请联系管理员。', 'This account has no local password. Contact an administrator to change sign-in methods.')}</p>}
      </div>
      {selected && <Modal open onClose={() => { if (!busy) close(); }}
        title={(selected.linked ? tr('解除绑定', 'Unlink') : tr('绑定', 'Link')) + ' · ' + selected.name}
        footer={<>
          <Button disabled={busy} onClick={close}>{tr('取消', 'Cancel')}</Button>
          <Button form="confirm-link" variant={selected.linked ? 'danger' : 'primary'} type="submit" disabled={busy || !password}>
            {selected.linked ? tr('解除绑定', 'Unlink') : tr('前往授权', 'Continue')}
          </Button>
        </>}>
        <form id="confirm-link" onSubmit={submit} className="space-y-3">
          <Label htmlFor="link-password">{tr('当前 Ongrid 密码', 'Current Ongrid password')}</Label>
          <Input className="w-full" id="link-password" required type="password" autoComplete="current-password"
            value={password} onChange={e => setPassword(e.target.value)} />
          {error && <p role="alert" className="text-sm text-red-400">{error}</p>}
        </form>
      </Modal>}
    </main>
  );
}
