import { useEffect, useState } from 'react';
import { CheckCircle2, X } from 'lucide-react';
import type { Org } from '@/api/orgs';
import { listMembers, requireOIDC, ssoMessage, type OIDCMember, type Provider, type TestReport } from '@/api/sso';
import { Modal } from '@/components/Modal';
import { Button, Card, EmptyState, Input, Switch } from '@/components/ui';
import { useDialogs } from '@/components/ui/useDialogs';
import { useI18n } from '@/i18n/locale';

export function OIDCResult({ report, error, orgs, close }: {
  report?: TestReport; error?: string; orgs: Org[]; close(): void;
}) {
  const { tr } = useI18n();
  const reasons = {
    disabled: tr('自动注册已关闭', 'Automatic registration is off'),
    missing_email: tr('未获取到有效邮箱', 'No valid email returned'),
    unverified: tr('邮箱未验证', 'Unverified email'),
    domain_denied: tr('邮箱域名不在允许范围内', 'Email domain is outside the allowed list'),
    group_denied: tr('未匹配到指定用户组', 'No matching group'),
    missing_organization: tr('目标组织已删除，无法自动注册。请检查默认组织和用户组映射。', 'Registration is blocked because a target organization was removed. Check the default organization and group mappings.'),
    eligible: tr('符合自动注册条件', 'Meets the registration policy'),
  };
  if (!report && !error) return null;
  return (
    <Card className="space-y-3 break-words" role="status">
      <div className="flex items-center justify-between gap-2">
        {report ? <h3 className="flex min-w-0 items-center gap-2 text-sm font-medium [overflow-wrap:anywhere]">
          <CheckCircle2 size={16} className="shrink-0 text-emerald-500" />
          {report.provider} · {tr('身份验证成功', 'Authentication succeeded')}
        </h3> : <p className="text-sm text-red-400">{error}</p>}
        <Button size="icon" variant="subtle" aria-label={tr('关闭测试结果', 'Dismiss result')} onClick={close}><X size={15} /></Button>
      </div>
      {report && <>
        <div className="flex flex-wrap gap-x-5 gap-y-2 text-xs text-zinc-400">
          <span className="break-all">{report.identity}</span>
          <span>{report.verified ? tr('邮箱已验证', 'Verified email')
            : report.registration === 'eligible' ? tr('邮箱未验证（此入口允许）', 'Unverified email allowed by this provider')
            : tr('邮箱未验证', 'Unverified email')}</span>
          <span>{report.has_name ? tr('已获取姓名', 'Name available') : tr('未获取姓名', 'Name missing')}</span>
          <span>{tr('用户组', 'Groups')} {report.group_count}</span>
          <span>{report.from_userinfo ? 'ID Token + UserInfo' : 'ID Token'}</span>
        </div>
        <p className="border-t border-zinc-800 pt-3 text-sm [overflow-wrap:anywhere]">
          {reasons[report.registration]}
          {report.registration === 'eligible' && <> · {report.org_ids.map(id => orgs.find(o => o.id === id)?.name ?? '#' + id).join(' / ')} · viewer</>}
        </p>
        <p className="text-xs leading-5 text-zinc-400">{tr('仅预测新用户的初始权限，不检查重名或已有绑定。测试不会创建账号、绑定身份或切换当前用户。', 'Preview for a new account. Duplicates and existing links are not checked. No account was created, linked or switched.')}</p>
      </>}
    </Card>
  );
}

export function OIDCMembers({ provider, close }: { provider: Provider; close(): void }) {
  const { tr } = useI18n();
  const [members, setMembers] = useState<OIDCMember[]>([]);
  const [query, setQuery] = useState('');
  const [busy, setBusy] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const { confirmAction, dialog } = useDialogs();

  useEffect(() => {
    void listMembers(provider.id).then(result => setMembers(result.items ?? []))
      .catch(err => setError(ssoMessage(err, true))).finally(() => setLoading(false));
  }, [provider.id]);

  async function toggle(member: OIDCMember) {
    const required = !member.required;
    const warning = required
      ? tr('此账号将只能从该入口登录，已有的其他登录会话无法续期。确认继续？', 'This account will only be able to sign in here. Other sessions cannot refresh. Continue?')
      : tr('允许此账号使用其他已设置的登录方式？', 'Allow other sign-in methods already configured for this account?');
    if (!await confirmAction(member.email + '\n' + warning)) return;
    setBusy(true);
    setError('');
    try {
      await requireOIDC(provider.id, member.user_id, required);
      setMembers(old => old.map(m => m.user_id === member.user_id ? { ...m, required } : m));
    } catch (err) { setError(ssoMessage(err, true)); }
    finally { setBusy(false); }
  }

  const matches = members.filter(m => m.email.toLowerCase().includes(query.trim().toLowerCase()));
  return <>
    <Modal open onClose={() => { if (!busy) close(); }} title={tr('已绑定账号', 'Linked accounts')}>
      <div className="space-y-3 text-xs text-zinc-400">
        <h3 className="break-all text-sm font-medium text-zinc-200">{provider.name}</h3>
        <p className="leading-5">{tr('开启后，用户只能通过此入口登录。每个账号只能指定一个入口。平台管理员保留密码登录。', 'Require this option as the only way to sign in. Each account can require one provider. Platform admins keep password access.')}</p>
        {!provider.enabled && <p className="text-amber-500">{tr('入口已停用。请解除限制或重新启用入口以恢复登录。', 'This provider is disabled. Remove the requirement or enable the provider to restore access.')}</p>}
        {members.length > 5 && <Input className="w-full" aria-label={tr('搜索邮箱', 'Search email')} placeholder={tr('搜索邮箱', 'Search email')} value={query} onChange={e => setQuery(e.target.value)} />}
        {error && <p role="alert" className="text-red-400">{error}</p>}
        {loading && <p>{tr('加载中…', 'Loading…')}</p>}
        {!loading && !error && !matches.length && <EmptyState className="space-y-2 py-6 text-center"
          title={query ? tr('未找到匹配账号', 'No matches') : tr('暂无绑定账号', 'No accounts linked')}
          action={query ? <Button size="sm" onClick={() => setQuery('')}>{tr('清除筛选', 'Clear filter')}</Button> : undefined}
          hint={query ? undefined : tr('用户可在头像菜单的“登录方式”中绑定。', 'Users can link an account from Sign-in methods in their profile menu.')} />}
        {!!matches.length && <div className="divide-y divide-zinc-800">
          <div className="flex justify-between gap-2 pb-2"><span>{tr('账号', 'Account')}</span><span>{tr('仅限此入口', 'Require this provider')}</span></div>
          {matches.map(m => (
            <div key={m.user_id} className="flex items-center justify-between gap-3 py-3">
              <span className="min-w-0 break-all text-sm text-zinc-200">{m.email} {m.admin && <span className="text-xs text-zinc-400">admin</span>}</span>
              <Switch aria-label={tr('仅限此入口', 'Require this provider') + ' ' + m.email} checked={m.required}
                disabled={busy || (!m.required && (!provider.enabled || m.admin))} onCheckedChange={() => void toggle(m)} />
            </div>
          ))}
        </div>}
      </div>
    </Modal>
    {dialog}
  </>;
}
