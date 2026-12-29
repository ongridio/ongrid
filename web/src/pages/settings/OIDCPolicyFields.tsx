import { Plus, Trash2 } from 'lucide-react';
import type { Org } from '@/api/orgs';
import type { OIDCPolicy } from '@/api/sso';
import { Button, Input, Label, Select, Switch } from '@/components/ui';
import { useI18n } from '@/i18n/locale';

type Props = {
  policy: OIDCPolicy;
  update(patch: Partial<OIDCPolicy>): void;
};

export function Claims({ policy, update }: Props) {
  const { tr } = useI18n();
  const fields = [
    ['email_claim', tr('邮箱', 'Email'), 'email'],
    ['verified_claim', tr('邮箱验证状态', 'Email verified'), 'email_verified'],
    ['name_claim', tr('姓名', 'Name'), 'name'],
    ['groups_claim', tr('用户组', 'Groups'), 'groups'],
  ] as const;
  return (
    <details className="space-y-3 border-t border-zinc-800 pt-4">
      <summary className="cursor-pointer text-sm font-medium">{tr('属性映射与授权范围', 'Claims and scopes')}</summary>
      <div className="grid gap-3 sm:grid-cols-2">
        {fields.map(([key, label, standard]) => (
          <div key={key} className="space-y-1.5">
            <Label htmlFor={key}>{label}</Label>
            <Input id={key} className="w-full" value={policy[key]} maxLength={256} placeholder={standard} onChange={e => update({ [key]: e.target.value })} />
          </div>
        ))}
      </div>
      <p className="text-xs leading-5 text-zinc-400">{tr('填写顶层属性名，留空使用标准名称。用户组支持字符串或字符串数组。', 'Use top-level claim names. Blank fields use the standard claim. Groups accept a string or a string array.')}</p>
      <div className="space-y-1.5">
        <Label htmlFor="oidc-scopes">{tr('额外授权范围', 'Additional scopes')}</Label>
        <Input id="oidc-scopes" name="scopes" defaultValue={policy.extra_scopes.join(' ')} placeholder="groups" className="w-full" />
        <p className="text-xs text-zinc-400">{tr('默认请求 openid、email、profile。额外范围用空格分隔。', 'Includes openid, email and profile. Separate extra scopes with spaces.')}</p>
      </div>
      <div className="flex items-center justify-between gap-3">
        <Label htmlFor="oidc-userinfo">{tr('从 UserInfo 补充缺失属性', 'Fetch missing claims from UserInfo')}</Label>
        <Switch id="oidc-userinfo" checked={policy.userinfo} onCheckedChange={userinfo => update({ userinfo })} />
      </div>
    </details>
  );
}

export function Registration({ policy, update, orgs, orgID, setOrg }: Props & {
  orgs: Org[]; orgID: number; setOrg(id: number): void;
}) {
  const { tr } = useI18n();
  const rules = policy.group_mappings;
  const options = orgs.map(o => <option key={o.id} value={o.id}>{o.name}</option>);
  function select(id: string, org: number, change: (v: number) => void) {
    const valid = orgs.some(o => o.id === org);
    return (
      <Select id={id} aria-label={tr('选择组织', 'Select an organization')} className="min-w-0 max-w-full flex-1" value={valid ? org : ''} onValueChange={v => change(Number(v))}>
        {!valid && <option value="" disabled>{tr('选择组织', 'Select an organization')}</option>}
        {options}
      </Select>
    );
  }
  function changeRule(index: number, patch: Partial<typeof rules[number]>) {
    update({ group_mappings: rules.map((rule, i) => i === index ? { ...rule, ...patch } : rule) });
  }

  return <>
    <div className="space-y-1.5">
      <div className="flex items-center justify-between gap-4">
        <Label htmlFor="oidc-require-verified">{tr('要求邮箱已验证', 'Require verified email')}</Label>
        <Switch id="oidc-require-verified" aria-describedby="oidc-verification-hint" checked={!policy.allow_unverified_email}
          onCheckedChange={required => update({ allow_unverified_email: !required })} />
      </div>
      <p id="oidc-verification-hint" className={policy.allow_unverified_email ? 'text-xs leading-5 text-amber-500' : 'text-xs leading-5 text-zinc-400'}>
        {policy.allow_unverified_email
          ? tr('仅在身份提供商统一管理邮箱、用户无法自行修改时关闭。仍会检查邮箱格式和域名。', 'Turn this off only if the provider controls email addresses and users cannot change them. Email format and domain rules still apply.')
          : tr('身份提供商须返回布尔值 true 或字符串 "true" 作为邮箱验证状态。', 'The provider must return boolean true or the string "true" for email verification.')}
      </p>
    </div>
    <div className="space-y-1.5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Label htmlFor="oidc-domains">{tr('允许的邮箱域名', 'Allowed email domains')}</Label>
        <div className="flex items-center gap-2">
          <Label htmlFor="oidc-all">{tr('允许所有域名', 'Allow all domains')}</Label>
          <Switch id="oidc-all" checked={policy.allow_all_domains} onCheckedChange={allow_all_domains => update({ allow_all_domains })} />
        </div>
      </div>
      <Input id="oidc-domains" name="domains" className="w-full" required disabled={policy.allow_all_domains}
        defaultValue={policy.allowed_domains.join(', ')} placeholder="example.com, team.example.com" />
      {policy.allow_all_domains
        ? <p className="text-xs text-amber-500">{tr('此入口不限制邮箱域名。请确认身份提供商已限制应用访问范围。', 'Any email domain qualifies. Check who can access this app at the provider.')}</p>
        : <p className="text-xs text-zinc-400">{tr('用逗号分隔，精确匹配。子域名需单独填写。', 'Separate exact domains with commas. Include subdomains separately.')}</p>}
    </div>
    <div className="flex flex-wrap items-center gap-3">
      <Label htmlFor="oidc-org">{tr('默认组织', 'Default organization')}</Label>
      {select('oidc-org', orgID, setOrg)}
    </div>
    <div className="space-y-2">
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium text-zinc-300">{tr('用户组与组织映射', 'Group mappings')}</span>
        <Button variant="subtle" size="sm" className="gap-1" disabled={rules.length >= 64 || !orgID}
          onClick={() => update({ group_mappings: [...rules, { group: '', org_id: orgID }] })}>
          <Plus size={13} />{tr('添加映射', 'Add mapping')}
        </Button>
      </div>
      {rules.map(({ group, org_id }, i) => (
        <div key={i} className="flex items-center gap-2">
          <Input className="min-w-0 flex-1" required maxLength={256} aria-label={tr('用户组', 'Group') + ' ' + (i + 1)} placeholder={tr('用户组名称或 ID', 'Group name or ID')}
            value={group} onChange={e => changeRule(i, { group: e.target.value })} />
          {select('mapping-' + i, org_id, value => changeRule(i, { org_id: value }))}
          <Button size="icon" variant="subtle" aria-label={tr('删除映射', 'Delete mapping') + ' ' + (i + 1)}
            onClick={() => update({ group_mappings: rules.filter((_, j) => j !== i), require_group: rules.length > 1 && policy.require_group })}><Trash2 size={14} /></Button>
        </div>
      ))}
      {!!rules.length && <>
        <div className="flex items-center justify-between gap-2">
          <Label htmlFor="oidc-group">{tr('仅允许匹配到用户组的新用户注册', 'Require a group match to register')}</Label>
          <Switch id="oidc-group" checked={policy.require_group} onCheckedChange={require_group => update({ require_group })} />
        </div>
        <p className="text-xs leading-5 text-zinc-400">{tr('按大小写精确匹配，可加入多个组织。', 'Matches are case-sensitive and may grant multiple memberships.')} {policy.require_group
          ? tr('未匹配时拒绝注册。', 'Unmatched users cannot register.')
          : tr('未匹配时加入默认组织。', 'Unmatched users join the default organization.')}</p>
      </>}
    </div>
  </>;
}
