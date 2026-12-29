import { useEffect, useState } from 'react';
import { KeyRound, LockKeyhole } from 'lucide-react';
import { request } from '@/api/client';
import { useI18n } from '@/i18n/locale';
import { useAuth } from '@/store/auth';
import { Modal } from './Modal';
import { Button, EmptyState } from './ui';
import { useDialogs } from './ui/useDialogs';

type Session = {
  id: string;
  provider?: string;
  created_at: string;
  expires_at: string;
  current: boolean;
};

// Without a user ID only the current user's sessions are addressable.
export function LoginSessions({ userId, email, onClose }: { userId?: number; email: string; onClose(): void }) {
  const { tr, locale } = useI18n();
  const { confirmAction, dialog } = useDialogs();
  const [rows, setRows] = useState<Session[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const path = userId ? '/users/' + userId + '/sessions' : '/me/sessions';

  useEffect(() => {
    let cancelled = false;
    void request<{ items: Session[] }>('GET', path)
      .then(data => { if (!cancelled) setRows(data.items); })
      .catch(() => { if (!cancelled) setError(tr('读取登录会话失败，请重试。', 'Could not load sessions. Please retry.')); })
      .finally(() => { if (!cancelled) setLoading(false); });
    return () => { cancelled = true; };
  }, [path, tr]);

  async function revoke(row?: Session) {
    if (busy || (!row && !userId)) return;
    const message = row?.current ? tr('确认退出当前登录？', 'Sign out of this session?')
      : row ? tr('确认让该会话下线？下次访问需要重新登录。', 'End this session? The user will need to sign in again.')
      : tr('确认让该账号的所有会话下线？所有设备都需要重新登录。', 'End all sessions for this account? All devices will need to sign in again.');
    if (!await confirmAction(email + '\n' + message)) return;
    setBusy(true);
    setError('');
    try {
      await request<void>('DELETE', row ? path + '/' + row.id : path);
      if (row ? row.current : rows.some(r => r.current)) {
        useAuth.getState().logout();
        return;
      }
      setRows(old => row ? old.filter(item => item.id !== row.id) : []);
    } catch {
      setError(tr('下线失败，请重新打开会话列表确认状态。', 'Could not end the session. Reopen the list to check its status.'));
    } finally { setBusy(false); }
  }

  const date = (value: string) => new Date(value).toLocaleString(locale, { dateStyle: 'short', timeStyle: 'medium' });
  return <>
    <Modal open title={tr('登录会话', 'Sign-in sessions')} size="lg" onClose={() => { if (!busy) onClose(); }}
      footer={<>
        {userId && rows.length > 0 && <Button variant="dangerGhost" disabled={busy} onClick={() => void revoke()}>{tr('全部下线', 'End all sessions')}</Button>}
        <Button onClick={onClose} disabled={busy}>{tr('关闭', 'Close')}</Button>
      </>}>
      <div className="space-y-3">
        <p className="break-all text-sm font-medium text-zinc-200">{email}</p>
        <p className="text-xs leading-5 text-zinc-400">{tr('下线后，该会话不能再访问平台或续期。身份提供商的登录状态不受影响。', 'Ending a session blocks further requests and renewals. The identity provider stays signed in.')}</p>
        {loading && <p className="text-xs text-zinc-400">{tr('加载中…', 'Loading…')}</p>}
        {error && <p role="alert" className="text-sm text-red-400">{error}</p>}
        {!loading && !error && !rows.length && <EmptyState title={tr('暂无有效会话', 'No active sessions')} className="py-8 text-center" />}
        {rows.map(row => (
          <div key={row.id} className="flex flex-wrap items-center justify-between gap-3 border-t border-zinc-800 pt-3">
            <div className="min-w-0 flex-1 basis-56 space-y-1.5">
              <div className="flex flex-wrap items-center gap-2 text-sm">
                {row.provider ? <KeyRound size={15} /> : <LockKeyhole size={15} />}
                <span className="break-all">{row.provider ? 'OIDC · ' + row.provider : tr('邮箱密码', 'Email and password')}</span>
                {row.current && <span className="text-xs text-emerald-500">{tr('当前会话', 'This session')}</span>}
              </div>
              <p className="text-xs text-zinc-400">{tr('登录时间', 'Signed in')} · {date(row.created_at)}</p>
              <p className="text-xs text-zinc-400">{tr('到期时间', 'Expires')} · {date(row.expires_at)}</p>
            </div>
            <Button size="sm" variant="outline" disabled={busy} onClick={() => void revoke(row)}>
              {row.current ? tr('退出登录', 'Sign out') : tr('强制下线', 'End session')}
            </Button>
          </div>
        ))}
      </div>
    </Modal>
    {dialog}
  </>;
}
