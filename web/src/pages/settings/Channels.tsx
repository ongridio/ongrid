import { useAssistantPage } from '@/lib/assistantPage';
import { IMBindings } from './IMBindings';
import { Input, Label } from '@/components/ui';
import { Hint } from '@/components/ui/Tooltip';
import { Checkbox } from '@/components/ui/Checkbox';
import { Select } from '@/components/ui/Select';
// Channels — two-way IM bot admin. CRUD for Larksuite / DingTalk /
// Telegram / Slack bot registrations. Each item drives one long-connection
// (stream mode) or one webhook endpoint that the platform calls. Configured
// bots are grouped by provider; the create / edit form is a Modal. Note: this page was previously called
// "IMApps"/"Bots"; the URL+labels were unified to "Channels" to match
// the two-way semantic and pair with Settings → Notifications (one-way
// alert delivery).

import { useCallback, useEffect, useMemo, useState } from 'react';
import { Plus, Loader2, Pencil, Trash2, Eye, EyeOff, MessagesSquare } from 'lucide-react';
import { ApiError } from '@/api/client';
import {
  createIMApp,
  deleteIMApp,
  listIMApps,
  revealIMAppSecret,
  testIMApp,
  updateIMApp,
  type IMApp,
  type IMAppPayload,
  type IMAppTestResult,
  type IMMode,
  type IMProvider,
  type IMStreamHealth,
} from '@/api/imbridge';
import { SettingsProviderPicker } from '@/components/SettingsProviderPicker';
import { Button, Card, Chip } from '@/components/ui';
import { Modal } from '@/components/Modal';
import { CommunicationProviderIcon } from '@/components/icons/Provider';
import { useI18n } from '@/i18n/locale';

const PROVIDER_META: Record<IMProvider, { labelZh: string; labelEn: string; hintZh: string; hintEn: string }> = {
  feishu: {
    labelZh: '飞书',
    labelEn: 'Larksuite',
    hintZh: '飞书开放平台应用。建议走 stream 模式（长连接）— manager 主动 dial 出去，无需公网回调。',
    hintEn: 'Larksuite Open Platform app. Stream mode is the default — manager dials out, no public webhook URL required.',
  },
  dingtalk: {
    labelZh: '钉钉',
    labelEn: 'DingTalk',
    hintZh: '钉钉企业内部应用，支持 stream 长连接。',
    hintEn: 'DingTalk enterprise app with stream connection support.',
  },
  wecom: {
    labelZh: '企业微信',
    labelEn: 'WeCom',
    hintZh: '在企业微信「智能机器人」中选择 API 模式创建，使用长连接。复制 Bot ID 和 Secret，每个机器人只连接一个 Manager。',
    hintEn: 'Create an intelligent bot in WeCom using API mode and a long connection. Copy the Bot ID and Secret. Connect each bot to one Manager only.',
  },
  telegram: {
    labelZh: 'Telegram',
    labelEn: 'Telegram',
    hintZh: 'Telegram bot：app_id 填 bot 用户名，app_secret 填 BotFather 的 token。仅 stream 模式（getUpdates 长轮询，出站走代理）。⚠ bot 公开可搜，必须填 allow_from 白名单，否则任何人都能直接和 agent 对话。',
    hintEn: 'Telegram bot: app_id = bot username, app_secret = the BotFather token. Stream-only (getUpdates long-poll, outbound via proxy). ⚠ the bot is publicly searchable — allow_from is REQUIRED, otherwise anyone could talk to the agent.',
  },
  slack: {
    labelZh: 'Slack',
    labelEn: 'Slack',
    hintZh: 'Slack 应用（Socket Mode）：app_id 填 workspace team_id（如 T0123ABC）；需要两个 token — app_token (xapp-) 用于 WebSocket，bot_token (xoxb-) 用于 chat.postMessage。仅 stream 模式（出站 WebSocket，无需公网入口）。⚠ workspace 成员默认都能 @bot 对话，必须填 allow_from 白名单（Slack user id，如 UABC123）。',
    hintEn: 'Slack app (Socket Mode): app_id = the workspace team_id (e.g. T0123ABC); needs TWO tokens — app_token (xapp-) for the WebSocket and bot_token (xoxb-) for chat.postMessage. Stream-only (outbound WebSocket, no public ingress). ⚠ every workspace member can talk to the bot by default — allow_from (Slack user ids like UABC123) is REQUIRED.',
  },
};

const IM_PROVIDERS: IMProvider[] = ['feishu', 'dingtalk', 'wecom', 'telegram', 'slack'];

type IMEditorState =
  | { mode: 'create'; provider: IMProvider }
  | { mode: 'edit'; app: IMApp };

export default function SettingsChannels() {
  const { tr } = useI18n();
  const [items, setItems] = useState<IMApp[]>([]);
  const [loading, setLoading] = useState(true);
  const [err, setErr] = useState<string | null>(null);
  const [editor, setEditor] = useState<IMEditorState | null>(null);
  const [deleting, setDeleting] = useState<IMApp | null>(null);
  const [testingID, setTestingID] = useState<number | null>(null);
  const [testResult, setTestResult] = useState<{ id: number; result: IMAppTestResult } | null>(null);

  const fetchAll = useCallback(async (silent = false) => {
    if (!silent) setLoading(true);
    try {
      const r = await listIMApps();
      setItems(r.items ?? []);
      setErr(null);
    } catch (e) {
      setErr(e instanceof ApiError ? e.message : (e as Error).message);
    } finally {
      if (!silent) setLoading(false);
    }
  }, []);

  useEffect(() => {
    void fetchAll();
  }, [fetchAll]);

  const watchWeCom = items.some(app => app.provider === 'wecom' && app.enabled);
  useEffect(() => {
    if (!watchWeCom || editor || deleting) return;
    const timer = window.setInterval(() => {
      if (!document.hidden) void fetchAll(true);
    }, 15000);
    return () => window.clearInterval(timer);
  }, [watchWeCom, editor, deleting, fetchAll]);

  const onSaved = async () => {
    setTestResult(null);
    setEditor(null);
    await fetchAll(true);
  };

  const grouped = useMemo(() => {
    const groups = new Map<IMProvider, IMApp[]>();
    for (const app of items) {
      const apps = groups.get(app.provider) ?? [];
      apps.push(app);
      groups.set(app.provider, apps);
    }
    return groups;
  }, [items]);

  const configuredProviders = IM_PROVIDERS.filter((provider) => grouped.has(provider));

  const handleTest = useCallback(async (app: IMApp) => {
    setTestingID(app.id);
    setTestResult(null);
    try {
      setTestResult({ id: app.id, result: await testIMApp(app.id) });
    } catch (e) {
      const message = e instanceof ApiError ? e.message : (e as Error).message;
      setTestResult({ id: app.id, result: { accepted: false, message, latency_ms: 0 } });
    } finally {
      setTestingID(null);
    }
  }, []);

  useAssistantPage('IM 渠道', 'IM channels', {
    configured_count: items.length,
    providers: configuredProviders.join(", "),
    loading,
  });

  return (
    <>
      <div className="space-y-4">
        <IMBindings apps={items} />
        <div className="rounded-lg border border-zinc-800/60 bg-zinc-900/30 px-4 py-3 text-[12px] text-zinc-400">
          <div className="mb-1 flex items-center gap-2 text-zinc-200">
            <MessagesSquare size={14} className="text-zinc-400" />
            <span className="font-medium">{tr('IM — 双向聊天', 'Channels — two-way chat')}</span>
          </div>
          {tr(
            '配置飞书 / 钉钉 / 企业微信 / Telegram / Slack 机器人，群里 @bot 或私聊就能开多轮会话。推荐 ',
            'Configure Larksuite / DingTalk / WeCom / Telegram / Slack bots so users can @bot in a group (or DM) and get multi-turn conversations. ',
          )}
          <b>{tr('stream 模式', 'Stream mode')}</b>
          {tr(
            '：manager 主动拨长连接出去，无需公网回调 URL。改完保存后 ~30 秒内 supervisor 自动重连。',
            ' is recommended — manager dials out via long connection, no public webhook URL required. Supervisor auto-reconnects within ~30 s of saving.',
          )}
        </div>

        {err && (
          <div className="rounded-lg border border-red-500/40 bg-red-500/5 px-3 py-2 text-xs text-red-300">
            {err}
          </div>
        )}

        {loading ? (
          <Card className="p-5">
            <div className="flex h-32 items-center justify-center text-sm text-zinc-500">
              <Loader2 size={14} className="mr-2 animate-spin" /> {tr('加载中…', 'Loading…')}
            </div>
          </Card>
        ) : (
          <>
            <SettingsProviderPicker
              testId="im-provider-picker"
              label={tr('添加 IM 平台', 'Add IM platform')}
              summary={tr(`${IM_PROVIDERS.length} 种可选`, `${IM_PROVIDERS.length} available`)}
              options={IM_PROVIDERS.map((provider) => {
                const meta = PROVIDER_META[provider];
                const count = grouped.get(provider)?.length ?? 0;
                return {
                  id: provider,
                  icon: <CommunicationProviderIcon provider={provider} size={18} />,
                  label: tr(meta.labelZh, meta.labelEn),
                  description: tr(meta.hintZh, meta.hintEn),
                  meta: count > 0 ? tr(`已配置 ${count} 个`, `${count} configured`) : tr('未配置', 'Not configured'),
                };
              })}
              onSelect={(provider) => setEditor({ mode: 'create', provider })}
            />
            {configuredProviders.map((provider) => (
              <IMProviderCard
                key={provider}
                provider={provider}
                apps={grouped.get(provider) ?? []}
                testingID={testingID}
                testResult={testResult}
                onAdd={() => setEditor({ mode: 'create', provider })}
                onTest={handleTest}
                onEdit={(app) => setEditor({ mode: 'edit', app })}
                onDelete={setDeleting}
              />
            ))}
          </>
        )}
      </div>

      {editor && (
        <IMAppEditor
          target={editor.mode === 'edit' ? editor.app : null}
          provider={editor.mode === 'edit' ? editor.app.provider : editor.provider}
          onClose={() => setEditor(null)}
          onSaved={onSaved}
        />
      )}
      {deleting && (
        <DeleteConfirm
          target={deleting}
          onClose={() => setDeleting(null)}
          onDeleted={async () => {
            setDeleting(null);
            await fetchAll(true);
          }}
        />
      )}
    </>
  );
}

// StreamStateBadge shows what the manager's stream supervisor last observed for
// this app's long connection. "running" is the expected state, so it stays a
// quiet dot; only a client that keeps failing earns colour. An app the
// supervisor has not observed yet renders nothing — claiming "stopped" there
// would raise a false alarm on every manager restart.
function StreamStateBadge({ health }: { health?: IMStreamHealth }) {
  const { tr } = useI18n();
  if (!health) return null;

  switch (health.state) {
    case 'running':
      return (
        <span className="inline-flex items-center gap-1.5 text-[11px] text-zinc-500">
          <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
          {tr('运行中', 'Running')}
        </span>
      );
    case 'retrying': {
      const reason = health.last_error || tr('正在重连', 'Reconnecting');
      // Hint renders its trigger *as* the child, so the child must forward a
      // ref: Chip is a plain function component, hence the span wrapper.
      return (
        <Hint content={reason}>
          <span className="inline-flex">
            <Chip tone="warning">{tr('重连中', 'Retrying')}</Chip>
          </span>
        </Hint>
      );
    }
    default:
      return <Chip tone="default">{tr('已停止', 'Stopped')}</Chip>;
  }
}

function IMProviderCard({
  provider,
  apps,
  testingID,
  testResult,
  onAdd,
  onTest,
  onEdit,
  onDelete,
}: {
  provider: IMProvider;
  apps: IMApp[];
  testingID: number | null;
  testResult: { id: number; result: IMAppTestResult } | null;
  onAdd(): void;
  onTest(app: IMApp): void;
  onEdit(app: IMApp): void;
  onDelete(app: IMApp): void;
}) {
  const { tr } = useI18n();
  const meta = PROVIDER_META[provider];

  return (
    <Card className="p-5" data-testid={`im-provider-${provider}`}>
      <div className="mb-3 flex items-center gap-2">
        <CommunicationProviderIcon provider={provider} size={14} />
        <h2 className="text-sm font-medium text-zinc-100">{tr(meta.labelZh, meta.labelEn)}</h2>
        <Chip>{tr(`${apps.length} 个`, `${apps.length} configured`)}</Chip>
      </div>
      <p className="mb-4 text-[11px] text-zinc-500">{tr(meta.hintZh, meta.hintEn)}</p>

      <ul className="divide-y divide-zinc-800/60 overflow-hidden rounded-lg border border-zinc-800 bg-zinc-950/40">
        {apps.map((app) => (
          <li key={app.id} className={`px-4 py-2.5 ${app.enabled ? '' : 'opacity-60'}`}>
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="min-w-0 flex-1">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-sm font-medium text-zinc-100">{app.name}</span>
                  <Chip tone={app.enabled ? 'success' : 'default'}>
                    {app.enabled ? tr('已启用', 'Enabled') : tr('已停用', 'Disabled')}
                  </Chip>
                  <Chip tone={app.mode === 'stream' ? 'info' : 'warning'}>{app.mode}</Chip>
                  <StreamStateBadge health={app.stream} />
                  {!app.has_secret && <Chip tone="warning">{tr('缺凭证', 'No secret')}</Chip>}
                </div>
                <div className="mt-1 truncate font-mono text-[11px] text-zinc-500">{app.app_id}</div>
                {testResult?.id === app.id && (
                  <div className={`mt-1.5 text-[11px] ${testResult.result.accepted ? 'text-emerald-400' : 'text-red-300'}`}>
                    {testResult.result.accepted
                      ? app.provider === 'wecom'
                        ? tr(`连接正常 · ${testResult.result.latency_ms} ms`, `Connected · ${testResult.result.latency_ms} ms`)
                        : tr(`凭证有效 · ${testResult.result.latency_ms} ms`, `Credentials valid · ${testResult.result.latency_ms} ms`)
                      : tr(`测试失败：${testResult.result.message ?? '未知错误'}`, `Test failed: ${testResult.result.message ?? 'unknown error'}`)}
                  </div>
                )}
              </div>
              <div className="flex shrink-0 items-center gap-1.5">
                <Button onClick={() => onTest(app)} disabled={testingID === app.id || !app.has_secret} variant="ghost">
                  {testingID === app.id ? tr('测试中…', 'Testing…') : tr('测试', 'Test')}
                </Button>
                <Button onClick={() => onEdit(app)} variant="ghost">
                  <Pencil size={11} /> {tr('编辑', 'Edit')}
                </Button>
                <Hint content={tr('删除', 'Delete')}><Button
                  onClick={() => onDelete(app)}
                  variant="dangerGhost"
                  className="px-2"
                  aria-label={tr('删除', 'Delete')}

                >
                  <Trash2 size={12} />
                </Button></Hint>
              </div>
            </div>
          </li>
        ))}
      </ul>

      <div className="mt-4">
        <Button onClick={onAdd} variant="ghost">
          <Plus size={14} />
          {tr(`再添加一个${meta.labelZh}机器人`, `Add another ${meta.labelEn} bot`)}
        </Button>
      </div>
    </Card>
  );
}

function splitIDs(raw: string) {
  return [...new Set(raw.split(/[,，;；\s]+/).filter(Boolean))];
}

function IMAppEditor({
  target,
  provider,
  onClose,
  onSaved,
}: {
  target: IMApp | null;
  provider: IMProvider;
  onClose: () => void;
  onSaved: () => void;
}) {
  const { tr } = useI18n();
  const isCreate = target === null;

  const [mode, setMode] = useState<IMMode>(target?.mode ?? 'stream');
  const [name, setName] = useState(target?.name ?? '');
  const [appID, setAppID] = useState(target?.app_id ?? '');
  const [appSecret, setAppSecret] = useState('');
 const [approvalTemplate, setApprovalTemplate] = useState(target?.approval_template_id ?? '');
  // Slack needs two tokens (app_token = xapp-…, bot_token = xoxb-…); the
  // backend stores them together as JSON in the single app_secret column.
  // Kept as separate UI state so the operator pastes each into its own
  // labeled box and we serialize on submit / parse on reveal.
  const [slackAppToken, setSlackAppToken] = useState('');
  const [slackBotToken, setSlackBotToken] = useState('');
  const [verifyToken, setVerifyToken] = useState(target?.verify_token ?? '');
  const [encryptKey, setEncryptKey] = useState(target?.encrypt_key ?? '');
  const wecom = provider === 'wecom';
  const entries = target?.allow_from?.split(',') ?? [];
  const [allowFrom, setAllowFrom] = useState(wecom
    ? entries.filter(id => !id.startsWith('chat:')).join(', ') : target?.allow_from ?? '');
  const [groups, setGroups] = useState(() => entries.filter(id => id.startsWith('chat:')).map(id => id.slice(5)).join(', '));
  const [defaultLocale, setDefaultLocale] = useState<'' | 'en' | 'zh'>(target?.default_locale ?? '');
  const [enabled, setEnabled] = useState(target?.enabled ?? true);
  const [revealedSecret, setRevealedSecret] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const reveal = async () => {
    if (!target) return;
    try {
      const r = await revealIMAppSecret(target.id);
      setRevealedSecret(r.app_secret);
      setAppSecret(r.app_secret);
      // Slack: try to split the revealed JSON back into the two fields.
      // Tolerate a malformed payload (legacy / hand-edited row) — fall
      // back to the raw value in app_secret + leave the split fields
      // empty so the operator can re-enter.
      if (provider === 'slack') {
        try {
          const parsed = JSON.parse(r.app_secret) as { app_token?: string; bot_token?: string };
          setSlackAppToken(parsed.app_token ?? '');
          setSlackBotToken(parsed.bot_token ?? '');
        } catch {
          setSlackAppToken('');
          setSlackBotToken('');
        }
      }
    } catch (e) {
      setErr(e instanceof ApiError ? e.message : (e as Error).message);
    }
  };

  // serializeSecret builds the wire-side app_secret per provider. Slack
  // JSON-encodes its two-token pair; everyone else round-trips the single
  // pasted value. On edit, returning undefined means "keep current".
  const serializeSecret = (): string | undefined => {
    if (provider === 'slack') {
      const app = slackAppToken.trim();
      const bot = slackBotToken.trim();
      if (!app && !bot) return undefined;
      return JSON.stringify({ app_token: app, bot_token: bot });
    }
    return appSecret.trim() || undefined;
  };

  const save = async () => {
    setErr(null);
    setBusy(true);
    try {
      let wecomAllow = '';
      if (wecom) {
        const members = splitIDs(allowFrom);
        const chats = splitIDs(groups);
        if (!name.trim() || !appID.trim() || (isCreate && !appSecret.trim())) {
          throw new Error(tr('请填写名称、Bot ID 和 Secret。', 'Enter a name, Bot ID and Secret.'));
        }
        if ([...members, ...chats].some(id => /[:*]/.test(id) || id.length > 128)) {
          throw new Error(tr('请填写原始 ID，不含前缀或通配符。', 'Enter IDs without prefixes or wildcards.'));
        }
        wecomAllow = [...members, ...chats.map(id => 'chat:' + id)].join(',');
      }
      const payload: IMAppPayload = {
 approval_template_id: approvalTemplate.trim(),
        provider,
        mode,
        name: name.trim(),
        app_id: appID.trim(),
        // On edit, empty = keep current. On create, required.
        app_secret: serializeSecret(),
        verify_token: verifyToken.trim() || undefined,
        encrypt_key: encryptKey.trim() || undefined,
        allow_from: wecom ? wecomAllow : provider === 'telegram' || provider === 'slack' ? allowFrom.trim() || undefined : undefined,
        default_locale: defaultLocale || undefined,
        enabled,
      };
      if (isCreate) {
        await createIMApp(payload);
      } else if (target) {
        await updateIMApp(target.id, payload);
      }
      onSaved();
    } catch (e) {
      setErr(e instanceof ApiError ? e.message : (e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  const meta = PROVIDER_META[provider];

  return (
    <Modal
      open
      onClose={onClose}
      size="lg"
      title={isCreate ? tr(`新建${meta.labelZh}机器人`, `New ${meta.labelEn} bot`) : tr(`编辑 — ${target!.name}`, `Edit — ${target!.name}`)}
      footer={
        <>
          <Button variant="outline" size="sm"
            type="button"
            onClick={onClose}
            className="px-3 py-1.5"
          >
            {tr('取消', 'Cancel')}
          </Button>
          <Button variant="primary" size="sm"
            type="button"
            onClick={save}
            disabled={busy}
            className="px-3 py-1.5 font-medium text-accent-fg"
          >
            {busy ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
          </Button>
        </>
      }
    >
      <div className="space-y-4 text-sm">
 {provider === 'dingtalk' && <Field label={tr('审批卡片模板 ID', 'Approval card template ID')} hint={tr('可选。使用 Ongrid 审批变量和按钮回传契约配置模板；留空时使用 Web 审批链接。', 'Optional. Configure the template with Ongrid approval variables and callbacks; leave empty for Web approval links.')}><Input value={approvalTemplate} onChange={e => setApprovalTemplate(e.target.value)} maxLength={128} /></Field>}

        {err && (
          <div className="rounded-md border border-red-500/40 bg-red-500/10 px-3 py-2 text-xs text-red-300">{err}</div>
        )}

        <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
          <Field label={tr('平台', 'Provider')}>
            <div className="flex min-h-8 items-center gap-2 rounded-md border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-200">
              <CommunicationProviderIcon provider={provider} size={14} />
              <span>{tr(meta.labelZh, meta.labelEn)}</span>
            </div>
          </Field>
          <Field label={tr('模式', 'Mode')} hint={mode === 'stream'
            ? tr('manager 主动 dial 长连接，无需公网回调。推荐。', 'Manager dials out via long connection — recommended.')
            : tr('平台 webhook 推到我们这边，需要公网回调 URL + encrypt_key。', 'Platform pushes webhooks to our public URL — needs encrypt_key.')}>
            <Select label={tr('模式', 'Mode')}
              value={mode}
              onValueChange={(selectedValue) => setMode(selectedValue as IMMode)}
              className="w-full"
            >
              <option value="stream">{tr('stream（推荐）', 'stream (recommended)')}</option>
              {!wecom && provider !== 'telegram' && provider !== 'slack' && <option value="webhook">webhook</option>}
            </Select>
          </Field>
        </div>

        <p className="rounded-md border border-zinc-800/60 bg-zinc-950/40 px-3 py-2 text-[11px] text-zinc-500">
          {tr(meta.hintZh, meta.hintEn)}
        </p>

        <Field label={tr('名称（仅展示）', 'Name (display only)')}>
          <Input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={tr('如：运维群机器人', 'e.g. Ops Channel Bot')}
            className="w-full"
          />
        </Field>

        <Field label={wecom ? 'Bot ID' : 'app_id'} hint={wecom ? undefined : tr('飞书 app_id (cli_xxx) / 钉钉 AppKey / Telegram bot 用户名 / Slack workspace team_id (T…)', 'Larksuite app_id (cli_xxx) / DingTalk AppKey / Telegram bot username / Slack workspace team_id (T…)')}>
          <Input
            value={appID}
            onChange={(e) => setAppID(e.target.value)}
            placeholder={wecom ? 'Bot ID' : 'cli_a1b2c3d4e5f6'}
            disabled={wecom && !isCreate}
            aria-label={wecom ? 'Bot ID' : 'app_id'}
            className="w-full font-mono"
          />
        </Field>

        {provider === 'slack' ? (
          <>
            <Field
              label="app_token"
              hint={tr(
                'Slack App-Level Token（xapp-…）— 用于建立 Socket Mode WebSocket。Slack admin → Your app → Basic Information → App-Level Tokens 创建。',
                'Slack app-level token (xapp-…) — used to open the Socket Mode WebSocket. Create at Your app → Basic Information → App-Level Tokens.',
              )}
            >
              <Input
                type={revealedSecret ? 'text' : 'password'}
                value={slackAppToken}
                onChange={(e) => setSlackAppToken(e.target.value)}
                placeholder={isCreate ? 'xapp-1-…' : tr('留空保留现值', 'Leave blank to keep current')}
                className="w-full font-mono"
              />
            </Field>
            <Field
              label="bot_token"
              hint={tr(
                'Slack Bot User OAuth Token（xoxb-…）— 用于 chat.postMessage 发消息。Slack admin → Your app → OAuth & Permissions。',
                'Slack bot user OAuth token (xoxb-…) — used for chat.postMessage. Find at Your app → OAuth & Permissions.',
              )}
            >
              <div className="flex items-center gap-2">
                <Input
                  type={revealedSecret ? 'text' : 'password'}
                  value={slackBotToken}
                  onChange={(e) => setSlackBotToken(e.target.value)}
                  placeholder={isCreate ? 'xoxb-…' : tr('留空保留现值', 'Leave blank to keep current')}
                  className="flex-1 font-mono"
                />
                {!isCreate && (
                  <Hint content={revealedSecret ? tr('清空', 'Clear') : tr('查看', 'Reveal')}><Button variant="outline" size="sm"
                    type="button"
                    onClick={revealedSecret
                      ? () => { setRevealedSecret(null); setSlackAppToken(''); setSlackBotToken(''); }
                      : reveal}
                    className="px-2 py-1.5"

                  >
                    {revealedSecret ? <EyeOff size={12} /> : <Eye size={12} />}
                  </Button></Hint>
                )}
              </div>
            </Field>
          </>
        ) : (
          <Field label={wecom ? 'Secret' : 'app_secret'} hint={wecom
            ? tr('加密保存，不能回显。编辑时留空可保留原值。', 'Encrypted and write-only. Leave blank when editing to keep the current secret.')
            : isCreate
            ? tr('从平台开放后台拷贝（Telegram 填 BotFather 的 token）', 'Copy from the platform admin (Telegram: the BotFather token)')
            : tr('留空 = 保留现值；填了 = 覆盖', 'Empty = keep existing; filled = overwrite')}>
            <div className="flex items-center gap-2">
              <Input
                type={revealedSecret ? 'text' : 'password'}
                aria-label={wecom ? 'Secret' : 'app_secret'}
                autoComplete="new-password"
                value={appSecret}
                onChange={(e) => setAppSecret(e.target.value)}
                placeholder={isCreate ? tr('必填', 'Required') : tr('留空保留现值', 'Leave blank to keep current')}
                className="flex-1 font-mono"
              />
              {!isCreate && !wecom && (
                <Hint content={revealedSecret ? tr('清空', 'Clear') : tr('查看', 'Reveal')}><Button variant="outline" size="sm"
                  type="button"
                  onClick={revealedSecret ? () => { setRevealedSecret(null); setAppSecret(''); } : reveal}
                  className="px-2 py-1.5"

                >
                  {revealedSecret ? <EyeOff size={12} /> : <Eye size={12} />}
                </Button></Hint>
              )}
            </div>
          </Field>
        )}

        {wecom && (
          <>
            <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
              <Field label={tr('成员白名单', 'Allowed members')} hint={tr('私聊发送 /whoami 获取 User ID。', 'Send /whoami in a direct message for your User ID.')}>
                <Input value={allowFrom} onChange={e => setAllowFrom(e.target.value)} aria-label={tr('成员白名单', 'Allowed members')} placeholder="User ID, User ID" />
              </Field>
              <Field label={tr('群聊白名单', 'Allowed groups')} hint={tr('在群里 @机器人 发送 /whoami 获取 Chat ID。', 'Mention the bot with /whoami for the group Chat ID.')}>
                <Input value={groups} onChange={e => setGroups(e.target.value)} aria-label={tr('群聊白名单', 'Allowed groups')} placeholder="Chat ID, Chat ID" />
              </Field>
            </div>
            <p className="text-xs leading-relaxed text-text-muted">
              {tr('多个 ID 用逗号分隔。可先留空保存，此时只能查询 ID。仅白名单成员能对话，群聊还需授权该群，回复对全群可见。',
                'Separate IDs with commas. Save empty lists to allow ID lookup only. Only listed members can chat. Groups must also be listed and replies are visible to everyone in the group.')}
            </p>
          </>
        )}

        {(provider === 'telegram' || provider === 'slack') && (
          <Field
            label={tr('allow_from（发送者白名单）', 'allow_from (sender allowlist)')}
            hint={provider === 'telegram'
              ? tr(
                  '必填。逗号分隔的 Telegram 数字 user id，只有名单内的人能和 bot 对话，其他人一律静默忽略。给自己发消息给 @userinfobot 可查到自己的 id。',
                  'Required. Comma-separated numeric Telegram user IDs — only these may talk to the bot; everyone else is silently ignored. DM @userinfobot to find your own id.',
                )
              : tr(
                  '必填。逗号分隔的 Slack user id（U… 开头，profile 页 URL 里能看到）。仅名单内成员能 @bot 或私聊触发 agent，其他人一律静默忽略，避免 workspace 成员误触。',
                  'Required. Comma-separated Slack user IDs (start with U…, visible in the profile URL). Only allowlisted members may talk to the bot; everyone else is silently ignored so a wide-open workspace can\'t accidentally trigger the agent.',
                )
            }
          >
            <Input
              value={allowFrom}
              onChange={(e) => setAllowFrom(e.target.value)}
              placeholder={provider === 'telegram' ? '123456789, 987654321' : 'U0ABCD1234, U0EFGH5678'}
              className="w-full font-mono"
            />
          </Field>
        )}

        <Field
          label={tr('回复语言', 'Reply language')}
          hint={tr(
            'IM 中 agent 回复的语言。"自动" 让模型镜像用户输入；选 中文 / English 会在每条消息后追加语言指令,覆盖 persona 默认语言。',
            'Language the agent replies in. "Auto" lets the model mirror the user; choosing 中文 / English appends a directive to every incoming message, overriding the persona\'s default.',
          )}
        >
          <Select label={tr('回复语言', 'Reply language')}
            value={defaultLocale}
            onValueChange={(selectedValue) => setDefaultLocale(selectedValue as '' | 'en' | 'zh')}
            className="w-full"
          >
            <option value="">{tr('自动（跟随用户）', 'Auto (mirror user)')}</option>
            <option value="zh">{tr('中文', '中文')}</option>
            <option value="en">{tr('English', 'English')}</option>
          </Select>
        </Field>

        {mode === 'webhook' && provider === 'feishu' && (
          <div className="grid grid-cols-2 gap-3">
            <Field label="verify_token" hint={tr('飞书事件订阅 verification token（可选）', 'Larksuite event subscription verification token (optional)')}>
              <Input
                value={verifyToken}
                onChange={(e) => setVerifyToken(e.target.value)}
                className="w-full font-mono"
              />
            </Field>
            <Field label="encrypt_key" hint={tr('webhook 模式必填；事件加密 key', 'Required in webhook mode — event encryption key')}>
              <Input
                value={encryptKey}
                onChange={(e) => setEncryptKey(e.target.value)}
                className="w-full font-mono"
              />
            </Field>
          </div>
        )}

        <Label className="inline-flex items-center gap-2 text-xs text-zinc-300">
          <Checkbox

            checked={enabled}
            onCheckedChange={(checkedValue) => setEnabled(checkedValue)}
            className="h-3.5 w-3.5"
          />
          {tr('启用此 IM', 'Enable this channel')}
        </Label>

        {mode === 'webhook' && (
          <div className="rounded-md border border-amber-500/30 bg-amber-500/5 px-3 py-2 text-[11px] text-amber-300">
            {tr(
              '⚠ Webhook 模式需要在平台开放后台填回调 URL：',
              '⚠ Webhook mode requires registering the callback URL in the platform admin:',
            )}
            <code className="ml-1 rounded bg-zinc-900 px-1 py-0.5 font-mono text-amber-200">
              https://&lt;your-host&gt;/api/v1/im/{provider}/events
            </code>
          </div>
        )}
      </div>
    </Modal>
  );
}

function Field({ label, hint, children }: { label: React.ReactNode; hint?: React.ReactNode; children: React.ReactNode }) {
  return (
    <Label className="block">
      <span className="mb-1 block text-xs text-zinc-400">{label}</span>
      {children}
      {hint && <span className="mt-1 block text-[10px] text-zinc-500">{hint}</span>}
    </Label>
  );
}

function DeleteConfirm({
  target,
  onClose,
  onDeleted,
}: {
  target: IMApp;
  onClose: () => void;
  onDeleted: () => void;
}) {
  const { tr } = useI18n();
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const submit = async () => {
    setErr(null);
    setBusy(true);
    try {
      await deleteIMApp(target.id);
      onDeleted();
    } catch (e) {
      setErr(e instanceof ApiError ? e.message : (e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      onClose={onClose}
      size="sm"
      title={tr(`删除 ${target.name}`, `Delete ${target.name}`)}
      footer={
        <>
          <Button variant="outline" size="sm"
            type="button"
            onClick={onClose}
            className="px-3 py-1.5"
          >
            {tr('取消', 'Cancel')}
          </Button>
          <Button variant="danger" size="sm"
            type="button"
            onClick={submit}
            disabled={busy}
            className="px-3 py-1.5 font-medium"
          >
            {busy ? tr('删除中…', 'Deleting…') : tr('删除', 'Delete')}
          </Button>
        </>
      }
    >
      <div className="space-y-2 text-xs text-zinc-300">
        {err && <div className="rounded-md border border-red-500/40 bg-red-500/10 px-3 py-2 text-red-300">{err}</div>}
        <p>{tr('删除后，关联的群 / DM 会话将不再可达。已有的 ongrid chat session 不会清除，仅断开映射。', 'After deletion, associated chats / DMs become unreachable. Existing ongrid chat sessions are kept, just unlinked.')}</p>
        <p className="text-zinc-500">app_id: <code className="font-mono">{target.app_id}</code></p>
      </div>
    </Modal>
  );
}
