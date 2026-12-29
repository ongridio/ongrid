import { useAssistantPage } from '@/lib/assistantPage';
import { Checkbox, Label, Input, Textarea } from '@/components/ui';
import { Hint } from '@/components/ui/Tooltip';
import { Switch } from '@/components/ui/Switch';
import { Select } from '@/components/ui/Select';
import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  AlertTriangle,
  CheckCircle2,
  Loader2,
  Pencil,
  PlugZap,
  Plus,
  RefreshCw,
  Search,
  Server,
  ShieldCheck,
  Trash2,
  XCircle,
} from 'lucide-react';
import { useAuth } from '@/store/auth';
import { ApiError } from '@/api/client';
import {
  createMcpServer,
  deleteMcpServer,
  listMcpServers,
  parseToolsCache,
  testMcpServer,
  updateMcpServer,
  type McpServer,
  type McpServerInput,
  type McpTool,
} from '@/api/mcp';
import { listUsers, type UserListItem } from '@/api/users';
import { listSecrets, type SecretView } from '@/api/secrets';
import { Modal } from '@/components/Modal';
import { Button, Card, Chip, EmptyStateCard, PageHeader } from '@/components/ui';
import { cn } from '@/lib/cn';
import { useI18n } from '@/i18n/locale';

// MCP servers config page (HLD-018 P3). Registers external MCP servers
// whose tools join the Agent / Workflow toolbag. Tool calls require human
// approval by default; a "trusted" server skips the gate (read-only only).
//
// Only admins can manage registrations. Invocation has a separate account policy.
// Style mirrors settings/Marketplace.tsx + settings/Secrets.tsx (Card /
// Button / Chip / EmptyStateCard, zinc palette, tr() for every string).

const inputClass =
  "w-full";

const NONE = '__none__';

function emptyInput(): McpServerInput {
  return {
    name: '',
    transport: 'http',
    endpoint: '',
    credential: '',
    header_template: '',
    trusted: false,
    enabled: true,
    access_mode: 'all',
    allowed_user_ids: [],
  };
}

export default function McpPage() {
  const { tr } = useI18n();
  const role = useAuth((s) => s.role);
  const isAdmin = role === 'admin';

  const [servers, setServers] = useState<McpServer[]>([]);
  const [secrets, setSecrets] = useState<SecretView[]>([]);
  const [loading, setLoading] = useState(true);
  const [err, setErr] = useState<string | null>(null);
  const [search, setSearch] = useState('');
  const shownServers = servers.filter((s) => {
    const q = search.trim().toLowerCase();
    if (!q) return true;
    return s.name.toLowerCase().includes(q) || (s.endpoint ?? '').toLowerCase().includes(q);
  });
  const [toast, setToast] = useState<{ kind: 'ok' | 'err'; text: string } | null>(null);

  // editor modal: null = closed; { id: null } = create; { id } = edit
  const [editing, setEditing] = useState<{ id: number | null; input: McpServerInput } | null>(null);
  const [saving, setSaving] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState<McpServer | null>(null);
  const [testState, setTestState] = useState<Record<number, { loading: boolean; tools?: McpTool[]; error?: string }>>({});

  const refresh = useCallback(async () => {
    setLoading(true);
    setErr(null);
    try {
      const [list, secs] = await Promise.all([listMcpServers(), listSecrets().catch(() => ({ items: [] }))]);
      setServers(list);
      setSecrets(secs.items ?? []);
    } catch (e) {
      setErr(e instanceof ApiError ? e.message : (e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  useEffect(() => {
    if (!toast) return;
    const t = window.setTimeout(() => setToast(null), 5000);
    return () => window.clearTimeout(t);
  }, [toast]);

  const errMsg = (e: unknown) => (e instanceof ApiError ? e.message : (e as Error).message);

  const handleSave = useCallback(async () => {
    if (!editing) return;
    const input = editing.input;
    if (!input.name.trim() || !input.endpoint.trim()) return;
    setSaving(true);
    try {
      if (editing.id == null) {
        await createMcpServer(input);
        setToast({ kind: 'ok', text: tr(`已创建 ${input.name}`, `Created ${input.name}`) });
      } else {
        await updateMcpServer(editing.id, input);
        setToast({ kind: 'ok', text: tr(`已保存 ${input.name}`, `Saved ${input.name}`) });
      }
      setEditing(null);
      await refresh();
    } catch (e) {
      setToast({ kind: 'err', text: errMsg(e) });
    } finally {
      setSaving(false);
    }
  }, [editing, refresh, tr]);

  const handleDelete = useCallback(
    async (s: McpServer) => {
      try {
        await deleteMcpServer(s.id);
        setToast({ kind: 'ok', text: tr(`已删除 ${s.name}`, `Deleted ${s.name}`) });
        await refresh();
      } catch (e) {
        setToast({ kind: 'err', text: errMsg(e) });
      }
    },
    [refresh, tr],
  );

  const handleTest = useCallback(
    async (s: McpServer) => {
      setTestState((cur) => ({ ...cur, [s.id]: { loading: true } }));
      try {
        const tools = await testMcpServer(s.id);
        setTestState((cur) => ({ ...cur, [s.id]: { loading: false, tools } }));
        setToast({
          kind: 'ok',
          text: tr(`${s.name}：拉到 ${tools.length} 个工具`, `${s.name}: fetched ${tools.length} tool(s)`),
        });
        // status / tools_cache changed server-side; pull fresh.
        await refresh();
      } catch (e) {
        const msg = errMsg(e);
        setTestState((cur) => ({ ...cur, [s.id]: { loading: false, error: msg } }));
        setToast({ kind: 'err', text: tr(`${s.name} 连接失败：${msg}`, `${s.name} connection failed: ${msg}`) });
      }
    },
    [refresh, tr],
  );

  useAssistantPage('MCP 服务', 'MCP servers', {
    server_count: servers.length,
    visible_count: shownServers.length,
    sample_server_ids: shownServers.slice(0, 6).map(item => item.id).join(', '),
    loading,
  });

  return (
    <main className="anim-fade flex flex-1 flex-col overflow-hidden">
      <PageHeader
        title={tr('MCP 服务', 'MCP servers')}
        subtitle={
          <>
            {tr(
              '注册外部 MCP server 后，它暴露的工具会进入 Agent / 工作流 工具箱。工具执行默认需要人工确认；标记为 trusted 的服务免审直跑（仅建议给只读服务）。',
              'Registered external MCP servers expose tools into the Agent / Workflow toolbag. Tool execution requires human approval by default; servers marked trusted run without approval (recommended for read-only servers only).',
            )}
            {!isAdmin && (
              <span className="ml-1 text-amber-400">{tr('仅 admin 可增删改。', 'Only admins can add / edit / remove.')}</span>
            )}
          </>
        }
        actions={
          <>
            <Button onClick={() => void refresh()} disabled={loading} variant="ghost">
              {loading ? <Loader2 size={11} className="animate-spin" /> : <RefreshCw size={11} />}
              {tr('刷新', 'Refresh')}
            </Button>
            {isAdmin && (
              <Button onClick={() => setEditing({ id: null, input: emptyInput() })} variant="primary">
                <Plus size={13} />
                {tr('新建', 'New server')}
              </Button>
            )}
          </>
        }
      />
      {servers.length > 0 && (
        <div className="border-b border-zinc-800 px-6 py-3">
          <div className="flex flex-wrap items-center gap-3">
            <Label className="relative block w-64">
              <span className="sr-only">{tr('搜索', 'Search')}</span>
              <Search size={12} className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-zinc-500" />
              <Input
                type="search"
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                placeholder={tr('搜索服务（名称 / 端点）…', 'Search servers (name / endpoint)…')}
                className="w-full pl-8 pr-2"
              />
            </Label>
            <span className="ml-auto text-xs text-zinc-500">
              {tr(`${servers.length} 个 · 匹配 ${shownServers.length}`, `${servers.length} total · ${shownServers.length} matched`)}
            </span>
          </div>
        </div>
      )}

      <div className="flex-1 space-y-4 overflow-auto px-6 py-4">

      {err && (
        <div className="rounded-md border border-red-900/50 bg-red-950/30 px-3 py-2 text-[12px] text-red-400">{err}</div>
      )}

      {loading && servers.length === 0 ? (
        <Card className="flex h-24 items-center justify-center text-sm text-zinc-500">
          <Loader2 size={14} className="mr-2 animate-spin" /> {tr('加载中…', 'Loading…')}
        </Card>
      ) : err && servers.length === 0 ? null : servers.length === 0 ? (
        <EmptyStateCard
            icon={Server}
            title={tr('还没有注册任何 MCP 服务', 'No MCP servers registered yet')}
            action={isAdmin && <Button variant="primary" onClick={() => setEditing({ id: null, input: emptyInput() })}><Plus size={12} />{tr('接入 MCP', 'Connect MCP')}</Button>}
            hint={
              isAdmin
                ? tr('接入外部 MCP 服务，让助理使用更多工具。', 'Connect an external MCP server to give assistants more tools.')
                : tr('请联系 admin 接入 MCP 服务', 'Ask an admin to register an MCP server')
            }
        />
      ) : (
        <div className="space-y-3">
          {shownServers.length === 0 ? (
            <EmptyStateCard icon={Server} title={tr('无匹配的服务', 'No matching servers')} action={<Button onClick={() => setSearch('')}>{tr('清除筛选', 'Clear filters')}</Button>} />
          ) : (
            shownServers.map((s) => (
              <ServerRow
                key={s.id}
                server={s}
                test={testState[s.id]}
                isAdmin={isAdmin}
                onTest={() => void handleTest(s)}
                onEdit={() => setEditing({ id: s.id, input: toInput(s) })}
                onDelete={() => setConfirmDelete(s)}
              />
            ))
          )}
        </div>
      )}

      {editing && (
        <ServerEditor
          id={editing.id}
          input={editing.input}
          secrets={secrets}
          saving={saving}
          onChange={(patch) => setEditing((cur) => (cur ? { ...cur, input: { ...cur.input, ...patch } } : cur))}
          onClose={() => setEditing(null)}
          onSave={() => void handleSave()}
        />
      )}

      <Modal
        open={confirmDelete !== null}
        onClose={() => setConfirmDelete(null)}
        size="sm"
        title={confirmDelete ? tr(`删除 ${confirmDelete.name}?`, `Delete ${confirmDelete.name}?`) : ''}
        footer={
          <>
            <Button onClick={() => setConfirmDelete(null)} variant="ghost">
              {tr('取消', 'Cancel')}
            </Button>
            <Button
              onClick={() => {
                const s = confirmDelete;
                setConfirmDelete(null);
                if (s) void handleDelete(s);
              }}
              variant="danger"
            >
              <Trash2 size={12} />
              {tr('确认删除', 'Delete')}
            </Button>
          </>
        }
      >
        <p className="text-sm text-zinc-300">
          {tr('删除后该服务的工具会从 Agent / Workflow 工具箱移除。', "The server's tools will be removed from the Agent / Workflow toolbag.")}
        </p>
      </Modal>

      {toast && (
        <div
          role="status"
          className={cn(
            'fixed bottom-6 right-6 z-50 max-w-sm rounded-lg px-4 py-2.5 text-sm shadow-2xl ring-1 ring-inset',
            toast.kind === 'ok'
              ? 'bg-emerald-500/15 text-emerald-200 ring-emerald-500/40'
              : 'bg-red-500/15 text-red-200 ring-red-500/40',
          )}
        >
          {toast.text}
        </div>
      )}
      </div>
    </main>
  );
}

function toInput(s: McpServer): McpServerInput {
  return {
    name: s.name,
    transport: s.transport,
    endpoint: s.endpoint,
    credential: s.credential,
    header_template: s.header_template,
    trusted: s.trusted,
    enabled: s.enabled,
    access_mode: s.access_mode,
    allowed_user_ids: s.allowed_user_ids,
  };
}

// ---------- server row --------------------------------------------------------

function ServerRow({
  server,
  test,
  isAdmin,
  onTest,
  onEdit,
  onDelete,
}: {
  server: McpServer;
  test?: { loading: boolean; tools?: McpTool[]; error?: string };
  isAdmin: boolean;
  onTest: () => void;
  onEdit: () => void;
  onDelete: () => void;
}) {
  const { tr } = useI18n();
  const cachedTools = useMemo(() => parseToolsCache(server.tools_cache), [server.tools_cache]);
  const toolCount = (test?.tools ?? cachedTools).length;
  const probedTools = test?.tools;

  return (
    <Card className="p-4">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <Server size={14} className="text-zinc-500" />
            <span className="min-w-0 break-all font-mono text-sm text-zinc-100">{server.name}</span>
            <Chip className="font-mono">{server.transport}</Chip>
            <StatusChip status={server.status} />
            {server.access_mode === 'selected' && (
              <Chip tone="info">{server.allowed_user_ids.length
                ? tr(`限定 ${server.allowed_user_ids.length} 个账号`, server.allowed_user_ids.length === 1 ? '1 allowed account' : `${server.allowed_user_ids.length} allowed accounts`)
                : tr('无人可调用', 'No callers')}</Chip>
            )}
            {server.trusted && (
              <Chip tone="warning">
                <ShieldCheck size={10} />
                {tr('免审', 'trusted')}
              </Chip>
            )}
            {!server.enabled && <Chip tone="default">{tr('已停用', 'disabled')}</Chip>}
            {toolCount > 0 && (
              <Chip tone="info">{tr(`${toolCount} 个工具`, `${toolCount} tool${toolCount === 1 ? '' : 's'}`)}</Chip>
            )}
          </div>
          <div className="mt-2 break-all font-mono text-[11px] text-zinc-500">{server.endpoint || '—'}</div>
        </div>
        <div className="flex shrink-0 flex-wrap items-center gap-1.5">
          <Button onClick={onTest} disabled={test?.loading} variant="ghost">
            {test?.loading ? <Loader2 size={11} className="animate-spin" /> : <PlugZap size={11} />}
            {tr('测试连接', 'Test')}
          </Button>
          <Hint content={isAdmin ? undefined : tr('需要 admin 权限', 'Admin permission required')}><Button onClick={onEdit} disabled={!isAdmin} variant="ghost" >
            <Pencil size={11} />
            {tr('编辑', 'Edit')}
          </Button></Hint>
          <Hint content={isAdmin ? undefined : tr('需要 admin 权限', 'Admin permission required')}><Button onClick={onDelete} disabled={!isAdmin} variant="danger" >
            <Trash2 size={11} />
            {tr('删除', 'Delete')}
          </Button></Hint>
        </div>
      </div>

      {server.status === 'error' && server.last_error && (
        <div className="mt-2 rounded-md border border-red-900/50 bg-red-950/30 px-3 py-2 text-[11px] text-red-400">
          {server.last_error}
        </div>
      )}

      {test?.error && (
        <div className="mt-2 rounded-md border border-red-900/50 bg-red-950/30 px-3 py-2 text-[11px] text-red-400">
          {test.error}
        </div>
      )}

      {probedTools && probedTools.length > 0 && (
        <div className="mt-3 rounded-md border border-zinc-800/80 bg-zinc-950/50 px-3 py-2.5">
          <div className="mb-1.5 text-[11px] uppercase tracking-wide text-zinc-500">
            {tr('拉到的工具', 'Fetched tools')}
          </div>
          <div className="flex flex-wrap gap-1.5">
            {probedTools.map((t) => (
              <Hint key={t.name} content={t.description}><span

                className="rounded bg-zinc-800 px-1.5 py-0.5 font-mono text-[11px] text-zinc-300"

              >
                mcp__{server.name}__{t.name}
              </span></Hint>
            ))}
          </div>
        </div>
      )}
    </Card>
  );
}

function StatusChip({ status }: { status: string }) {
  const { tr } = useI18n();
  if (status === 'ok') {
    return (
      <Chip tone="success">
        <CheckCircle2 size={10} />
        {tr('正常', 'ok')}
      </Chip>
    );
  }
  if (status === 'error') {
    return (
      <Chip tone="danger">
        <XCircle size={10} />
        {tr('异常', 'error')}
      </Chip>
    );
  }
  return <Chip tone="default">{tr('未探测', 'untested')}</Chip>;
}

// ---------- editor modal ------------------------------------------------------

function ServerEditor({
  id,
  input,
  secrets,
  saving,
  onChange,
  onClose,
  onSave,
}: {
  id: number | null;
  input: McpServerInput;
  secrets: SecretView[];
  saving: boolean;
  onChange: (patch: Partial<McpServerInput>) => void;
  onClose: () => void;
  onSave: () => void;
}) {
  const { tr } = useI18n();
  const [accounts, setAccounts] = useState<UserListItem[] | null>(null);
  const [failed, setFailed] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [query, setQuery] = useState('');
  const selected = input.access_mode === 'selected';
  const ids = input.allowed_user_ids;
  useEffect(() => {
    if (!selected) return;
    let active = true;
    setAccounts(null);
    setFailed(false);
    listUsers().then(({ items }) => {
      if (active) setAccounts((items ?? []).filter((account) => account.status === 'active'));
    }).catch(() => {
      if (active) setFailed(true);
    });
    return () => { active = false; };
  }, [selected, attempt]);

  const available = new Set(accounts?.map((account) => account.id));
  const unavailable = accounts ? ids.filter((uid) => !available.has(uid)) : [];
  const filter = query.trim().toLowerCase();
  const matches = accounts?.filter((account) =>
    [account.display_name, account.email, String(account.id)].some((s) => s?.toLowerCase().includes(filter)),
  );
  const canSave = input.name.trim().length > 0 && input.endpoint.trim().length > 0 && !saving &&
    (!selected || (accounts !== null && unavailable.length === 0));

  return (
    <Modal
      open
      onClose={onClose}
      size="lg"
      title={id == null ? tr('新建 MCP 服务', 'New MCP server') : tr(`编辑 ${input.name}`, `Edit ${input.name}`)}
      footer={
        <>
          <Button onClick={onClose} variant="ghost">
            {tr('取消', 'Cancel')}
          </Button>
          <Button onClick={onSave} disabled={!canSave} variant="primary">
            {saving ? <Loader2 size={12} className="animate-spin" /> : <Plus size={12} />}
            {saving ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
          </Button>
        </>
      }
    >
      <div className="space-y-4">
        <Field
          label={tr('名称', 'Name')}
          hint={tr(
            '唯一标识，也是工具前缀：该服务的工具会暴露为 mcp__<name>__*',
            'Unique label, also the tool prefix: this server\'s tools are exposed as mcp__<name>__*',
          )}
        >
          <Input
            type="text"
            value={input.name}
            onChange={(e) => onChange({ name: e.target.value })}
            placeholder="github"
            className={cn(inputClass, "font-mono")}
          />
        </Field>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-[160px_1fr]">
          <Field label={tr('传输方式', 'Transport')} hint={tr('当前仅支持 http', 'Only http supported for now')}>
            <Select label={tr('传输方式', 'Transport')}
              value={input.transport}
              onValueChange={(selectedValue) => onChange({ transport: selectedValue === 'stdio' ? 'stdio' : 'http' })}
              className="w-full"
            >
              <option value="http">http</option>
              <option value="stdio" disabled>
                stdio ({tr('暂不支持', 'not yet')})
              </option>
            </Select>
          </Field>
          <Field label={tr('端点 URL', 'Endpoint URL')} hint={tr('Streamable HTTP MCP 端点', 'Streamable HTTP MCP endpoint')}>
            <Input
              type="text"
              value={input.endpoint}
              onChange={(e) => onChange({ endpoint: e.target.value })}
              placeholder="https://mcp.example.com/sse"
              className={cn(inputClass, "font-mono")}
            />
          </Field>
        </div>

        <Field
          label={tr('凭证', 'Credential')}
          hint={tr('用于填充 header 模板里的 {{字段}}；选「（无）」表示不注入认证', 'Fills the {{field}} placeholders in the header template; pick "(none)" for no auth injection')}
        >
          <Select label={tr('凭证', 'Credential')}
            value={input.credential || NONE}
            onValueChange={(selectedValue) => onChange({ credential: selectedValue === NONE ? '' : selectedValue })}
            className="w-full"
          >
            <option value={NONE}>{tr('（无）', '(none)')}</option>
            {secrets.map((s) => (
              <option key={s.id} value={s.name}>
                {s.name}
              </option>
            ))}
          </Select>
        </Field>

        <Field
          label={tr('Header 模板', 'Header template')}
          hint={tr(
            'JSON map；{{字段}} 会用所选凭证的同名字段填充。',
            'JSON map; {{field}} placeholders are filled from the selected credential\'s fields.',
          )}
        >
          <Textarea
            value={input.header_template}
            onChange={(e) => onChange({ header_template: e.target.value })}
            placeholder={'{"Authorization":"Bearer {{token}}"}'}
            rows={3}
            className={cn(inputClass, "font-mono")}
          />
        </Field>

        <Field label={tr('调用权限', 'Who can call this server')}>
          <Select
            label={tr('调用权限', 'Who can call this server')}
            className="w-full"
            value={input.access_mode}
            onValueChange={(value) => onChange({ access_mode: value === 'selected' ? 'selected' : 'all' })}
          >
            <option value="all">{tr('所有用户', 'All users')}</option>
            <option value="selected">{tr('指定用户', 'Selected users')}</option>
          </Select>
        </Field>
        {selected && (
          <div className="space-y-2">
            <div className="flex items-center justify-between gap-3 text-xs">
              <Label htmlFor="mcp-account-filter">{tr('允许调用的账号', 'Allowed accounts')}</Label>
              <span className="text-text-muted">{tr(`已选 ${ids.length} 个`, `${ids.length} selected`)}</span>
            </div>
            {failed ? (
              <div role="alert" className="flex flex-wrap items-center justify-between gap-2 text-xs text-text">
                {tr('账号加载失败，已保留选择。', 'Could not load accounts. Your selection is preserved.')}
                <Button size="sm" variant="outline" onClick={() => setAttempt((n) => n + 1)}>{tr('重试', 'Retry')}</Button>
              </div>
            ) : !accounts ? (
              <p role="status" className="text-xs text-text-muted">{tr('加载账号中…', 'Loading accounts…')}</p>
            ) : (
              <>
                <Input
                  id="mcp-account-filter"
                  type="search"
                  className="w-full"
                  placeholder={tr('搜索姓名、邮箱或 ID', 'Search by name, email or ID')}
                  value={query}
                  onChange={(e) => setQuery(e.target.value)}
                />
                <div className="max-h-40 overflow-y-auto rounded-md border border-border divide-y divide-border">
                  {matches?.map((account) => (
                    <label key={account.id} className="flex cursor-pointer items-center gap-2 px-3 py-2 text-xs text-text hover:bg-bg">
                      <Checkbox
                        checked={ids.includes(account.id)}
                        aria-label={account.email}
                        onCheckedChange={(checked) => onChange({
                          allowed_user_ids: checked ? [...ids, account.id] : ids.filter((uid) => uid !== account.id),
                        })}
                      />
                      <span className="min-w-0 break-all">
                        {account.display_name && <span className="mr-2">{account.display_name}</span>}
                        <span className="text-text-muted">{account.email}</span>
                      </span>
                    </label>
                  ))}
                  {!matches?.length && (
                    <p className="p-3 text-xs text-text-muted">
                      {filter ? tr('没有匹配的账号', 'No matching accounts') : tr('没有可用账号', 'No active accounts')}
                    </p>
                  )}
                </div>
                {unavailable.length > 0 && (
                  <div role="alert" className="flex flex-wrap items-center gap-2 text-xs">
                    {tr('请移除已停用或不存在的账号', 'Remove disabled or missing accounts')}
                    <Button variant="outline" size="sm" onClick={() => onChange({ allowed_user_ids: ids.filter((uid) => available.has(uid)) })}>
                      {tr('移除', 'Remove')} {unavailable.map((uid) => '#' + uid).join(', ')}
                    </Button>
                  </div>
                )}
              </>
            )}
            <p className="text-xs text-text-muted">
              {ids.length === 0
                ? tr('尚未选择账号。保存后无人可调用此服务。', 'No accounts selected. Saving will block all calls.')
                : tr('仅所选账号可在聊天和工作流中调用，免审服务也受此限制。', 'Only selected accounts can call this server in chat and workflows, including trusted calls.')}
            </p>
          </div>
        )}

        <Toggle
          label={tr('Trusted（免审）', 'Trusted')}
          checked={input.trusted}
          onChange={(v) => onChange({ trusted: v })}
        />
        {input.trusted && (
          <div className="flex items-start gap-2 rounded-md border border-amber-900/50 bg-amber-950/20 px-3 py-2 text-[11px] text-amber-400">
            <AlertTriangle size={13} className="mt-0.5 shrink-0" />
            <span>{tr('免审直跑：仅建议给只读服务，跳过人工确认。', 'Runs without approval. Recommended for read-only servers only.')}</span>
          </div>
        )}

        <Toggle
          label={tr('启用', 'Enabled')}
          checked={input.enabled}
          onChange={(v) => onChange({ enabled: v })}
        />
      </div>
    </Modal>
  );
}

function Field({ label, hint, children }: { label: string; hint?: string; children: React.ReactNode }) {
  return (
    <Label className="block">
      <span className="mb-1 block text-[11px] text-zinc-400">{label}</span>
      {children}
      {hint && <span className="mt-1 block text-[11px] text-zinc-500">{hint}</span>}
    </Label>
  );
}

function Toggle({ label, checked, onChange }: { label: string; checked: boolean; onChange: (v: boolean) => void }) {
  return (
    <Label className="flex w-full items-center justify-between gap-3 rounded-md border border-border px-3 py-2 text-sm text-text"><span>{label}</span><Switch checked={checked} onCheckedChange={onChange} aria-label={label} /></Label>
  );
}
