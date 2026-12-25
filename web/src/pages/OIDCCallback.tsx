import { useEffect, useRef, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { Loader2 } from 'lucide-react';
import { confirmLink, finishSSO, ssoMessage, type PendingLink } from '@/api/sso';
import { Button, Card } from '@/components/ui';
import { useAuth } from '@/store/auth';
import { useI18n } from '@/i18n/locale';

export default function OIDCCallback() {
  const started = useRef(false);
  const navigate = useNavigate();
  const { tr } = useI18n();
  const [error, setError] = useState('');
  const [pending, setPending] = useState<PendingLink | null>(null);
  const [busy, setBusy] = useState(false);
  const email = useAuth(s => s.email);
  const signedIn = useAuth(s => !!s.token);

  useEffect(() => {
    if (started.current) return;
    started.current = true;
    const query = new URLSearchParams(window.location.search);
    window.history.replaceState(window.history.state, '', window.location.pathname);
    void finishSSO(query).then(result => {
      if ('report' in result || 'testError' in result) {
        navigate('/admin/sso', { replace: true, state: result });
        return;
      }
      if (result.link) {
        setPending(result.link);
        return;
      }
      useAuth.getState().setSession(result.session);
      navigate(result.to, { replace: true });
    }).catch(err => setError(ssoMessage(err)));
  }, [navigate]);

  async function confirm() {
    if (!pending) return;
    setBusy(true);
    try {
      await confirmLink(pending.state);
      navigate('/account/identities', { replace: true });
    } catch (err) {
      setError(ssoMessage(err));
      setPending(null);
    } finally { setBusy(false); }
  }

  if (pending) return (
    <main className="grid min-h-screen place-items-center bg-zinc-950 p-6">
      <Card className="w-full max-w-sm space-y-4 break-all p-6">
        <h1 className="text-base font-semibold">{tr('确认绑定登录方式', 'Confirm account link')}</h1>
        <p className="text-sm text-zinc-300">{pending.provider} · {pending.identity}</p>
        <p className="text-sm text-zinc-400">{tr('绑定后，此身份可登录以下 Ongrid 账号。', 'This identity will be able to sign in to the following Ongrid account.')}</p>
        <p className="text-sm font-medium">{email}</p>
        <div className="flex justify-end gap-2">
          <Button disabled={busy} onClick={() => navigate('/account/identities', { replace: true })}>{tr('取消', 'Cancel')}</Button>
          <Button disabled={busy} variant="primary" onClick={confirm}>{tr('确认绑定', 'Confirm link')}</Button>
        </div>
      </Card>
    </main>
  );

  return (
    <main className="grid min-h-screen place-items-center bg-zinc-950 p-6">
      <div className="max-w-sm space-y-4 text-center text-sm text-zinc-300">
        {error ? <>
          <p role="alert">{error}</p>
          <Link className="inline-block text-accent" replace to={signedIn ? '/account/identities' : '/login'}>
            {signedIn ? tr('返回登录方式', 'Back to sign-in methods') : tr('返回登录', 'Back to sign in')}
          </Link>
        </> : <p className="flex items-center gap-2"><Loader2 className="animate-spin" size={16} />{tr('正在验证身份…', 'Verifying identity…')}</p>}
      </div>
    </main>
  );
}
