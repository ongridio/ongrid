import { useAssistantPage } from '@/lib/assistantPage';
import { Label, Input } from '@/components/ui';
import { Switch } from '@/components/ui/Switch';
import { Select } from '@/components/ui/Select';
import { useCallback, useEffect, useState } from 'react';
import { Bot, Clock3, Languages, Loader2, Save, ShieldCheck } from 'lucide-react';
import { listSettings, setSetting } from '@/api/settings';
import { Button, Card } from '@/components/ui';
import { useI18n } from '@/i18n/locale';

// SettingsAgent — admin controls for AI-agent behaviour. It hosts the
// write-action gate and the assistant LLM request timeout. The whole
// /settings area is already admin-only (SettingsLayout gates on isAdmin), so no
// extra role check is needed here.
//
// The toggle is backed by the generic system-settings store at
// agent/write_enabled ("true" | "false"). Unset resolves to DISABLED on the
// server (fail-safe default), so we treat a missing row as OFF.
const CATEGORY = 'agent';
const KEY = 'write_enabled';
const COMMAND_POLICY_APPROVAL_KEY = 'command_policy_approval_enabled';
const LLM_TIMEOUT_KEY = 'llm_timeout_seconds';
const OUTPUT_LOCALE_KEY = 'output_locale';
const RUNTIME_VERSION_KEY = 'runtime_version';
const DEFAULT_LLM_TIMEOUT_SECONDS = 120;
const MIN_LLM_TIMEOUT_SECONDS = 30;
const MAX_LLM_TIMEOUT_SECONDS = 900;

export default function SettingsAgent() {
  const { tr } = useI18n();
  const [writeEnabled, setWriteEnabled] = useState(false);
  const [policyApprovalEnabled, setPolicyApprovalEnabled] = useState(false);
  const [savingPolicyApproval, setSavingPolicyApproval] = useState(false);
  const [llmTimeoutSeconds, setLLMTimeoutSeconds] = useState(String(DEFAULT_LLM_TIMEOUT_SECONDS));
  const [outputLocale, setOutputLocale] = useState<'' | 'zh' | 'en'>('');
  const [runtimeVersion, setRuntimeVersion] = useState('release');
  const [savedRuntimeVersion, setSavedRuntimeVersion] = useState('release');
  const [savingRuntime, setSavingRuntime] = useState(false);
  const [runtimeSaved, setRuntimeSaved] = useState(false);
  const [loadFailed, setLoadFailed] = useState(false);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [savingTimeout, setSavingTimeout] = useState(false);
  const [savingLocale, setSavingLocale] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const load = useCallback(async () => {
    try {
      const res = await listSettings(CATEGORY);
      const row = res.items.find((i) => i.key === KEY);
      const timeoutRow = res.items.find((i) => i.key === LLM_TIMEOUT_KEY);
      const runtimeRow = res.items.find((i) => i.key === RUNTIME_VERSION_KEY);
      setRuntimeVersion(runtimeRow?.value ?? 'release');
      setSavedRuntimeVersion(runtimeRow?.value ?? 'release');
      setLoadFailed(false);
      const localeRow = res.items.find((i) => i.key === OUTPUT_LOCALE_KEY);
      // Missing row → server default is DISABLED (fail-safe).
      setWriteEnabled(row ? row.value === 'true' : false);
      setPolicyApprovalEnabled(res.items.some((i) => i.key === COMMAND_POLICY_APPROVAL_KEY && i.value === 'true'));
      // Missing timeout row → server and UI both use the stable 120s default.
      setLLMTimeoutSeconds(timeoutRow?.value || String(DEFAULT_LLM_TIMEOUT_SECONDS));
      setOutputLocale(localeRow?.value === 'zh' || localeRow?.value === 'en' ? localeRow.value : '');
      setErr(null);
    } catch (e) {
      setLoadFailed(true);
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const onToggle = useCallback(
    async (next: boolean) => {
      setSaving(true);
      setErr(null);
      // Optimistic — revert on failure.
      setWriteEnabled(next);
      try {
        await setSetting(CATEGORY, KEY, next ? 'true' : 'false', false);
      } catch (e) {
        setWriteEnabled(!next);
        setErr(e instanceof Error ? e.message : String(e));
      } finally {
        setSaving(false);
      }
    },
    [],
  );

  const onSaveTimeout = useCallback(async () => {
    const seconds = Number(llmTimeoutSeconds);
    if (!Number.isInteger(seconds) || seconds < MIN_LLM_TIMEOUT_SECONDS || seconds > MAX_LLM_TIMEOUT_SECONDS) {
      setErr(
        tr(
          `超时时间必须是 ${MIN_LLM_TIMEOUT_SECONDS} 到 ${MAX_LLM_TIMEOUT_SECONDS} 的整数秒数。`,
          `Timeout must be a whole number between ${MIN_LLM_TIMEOUT_SECONDS} and ${MAX_LLM_TIMEOUT_SECONDS} seconds.`,
        ),
      );
      return;
    }
    setSavingTimeout(true);
    setErr(null);
    try {
      await setSetting(CATEGORY, LLM_TIMEOUT_KEY, String(seconds), false);
      setLLMTimeoutSeconds(String(seconds));
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingTimeout(false);
    }
  }, [llmTimeoutSeconds, tr]);

  const onTogglePolicyApproval = async (next: boolean) => {
    setSavingPolicyApproval(true);
    setPolicyApprovalEnabled(next);
    setErr(null);
    try {
      await setSetting(CATEGORY, COMMAND_POLICY_APPROVAL_KEY, next ? 'true' : 'false', false);
    } catch (e) {
      setPolicyApprovalEnabled(!next);
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingPolicyApproval(false);
    }
  };

  const onSaveLocale = useCallback(async () => {
    setSavingLocale(true);
    setErr(null);
    try {
      await setSetting(CATEGORY, OUTPUT_LOCALE_KEY, outputLocale, false);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingLocale(false);
    }
  }, [outputLocale]);

  const onSaveRuntime = async () => {
    setSavingRuntime(true);
    setRuntimeSaved(false);
    setErr(null);
    try {
      await setSetting(CATEGORY, RUNTIME_VERSION_KEY, runtimeVersion, false);
      setSavedRuntimeVersion(runtimeVersion);
      setRuntimeSaved(true);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSavingRuntime(false);
    }
  };

  useAssistantPage('Agent 设置', 'Agent settings', {
    runtime: savedRuntimeVersion,
    write_enabled: writeEnabled,
    command_policy_approval_enabled: policyApprovalEnabled,
    loading,
  });

  return (
    <div className="space-y-4">
      {err && <div className="text-xs text-red-400">{err}</div>}
      <Card className="p-5">
        <div className="mb-3 flex items-center gap-2">
          <ShieldCheck size={14} className="text-zinc-400" />
          <h2 className="text-sm font-medium text-zinc-100">{tr('写操作权限', 'Write actions')}</h2>
        </div>
        <p className="mb-3 text-xs leading-relaxed text-zinc-500">
          {tr(
            '控制 AI 助理是否可以执行写入 / 变更 / 执行类动作。出厂默认关闭——助理只能读取与分析，所有写 / 变更 / 执行类工具都不会暴露给模型（即使是提案-确认流程也不可用）。开启后，助理可以通过「提案 — 确认 — 执行」流程发起变更（云端命令、应用配置、安装扩展、托管网页、发送消息、派发子任务等）。',
            'Controls whether the AI assistant may take write / change / execute actions. Disabled by default — the assistant is read-only and every write / mutating / executing tool is hidden from the model (even the propose-confirm ones). When enabled, the assistant can propose changes via the propose → confirm → execute flow (cloud commands, apply config, install extensions, host pages, send messages, dispatch sub-tasks).',
          )}
        </p>
        <p className="mb-4 rounded-md border border-amber-600/40 bg-amber-100 px-3 py-2 text-[11px] leading-relaxed text-amber-800 dark:border-amber-500/30 dark:bg-amber-500/10 dark:text-amber-200/90">
          {tr(
            '⚠️ 开启后，主机命令工具（host_bash）可以发起边端写操作；读命令仍走只读 cmdpolicy，写命令会先弹出内置确认卡，批准后才以高权限在边端执行。仅在你完全信任该环境时开启。',
            '⚠️ When enabled, host_bash may propose write actions on edge hosts; read commands still use the read-only cmdpolicy, while write commands show an inline approval card and only run with elevated privileges after approval. Only enable in environments you fully trust.',
          )}
        </p>

        {loading ? (
          <div className="flex h-10 items-center text-xs text-zinc-500">
            <Loader2 size={13} className="mr-2 animate-spin" /> {tr('加载中…', 'Loading…')}
          </div>
        ) : (
          <div className="flex items-center justify-between gap-4 rounded-lg border border-zinc-800 bg-zinc-950/40 px-4 py-3">
            <div className="flex items-center gap-2.5">
              <Bot size={16} className={writeEnabled ? 'text-emerald-400' : 'text-zinc-500'} />
              <div>
                <div className="text-[13px] font-medium text-zinc-200">
                  {tr('允许 Agent 执行写操作', 'Allow Agent write actions')}
                </div>
                <div className="mt-0.5 text-[11px] text-zinc-500">
                  {writeEnabled
                    ? tr('当前：可执行写动作（经人工确认）', 'Current: write actions enabled (with human approval)')
                    : tr('当前：只读，助理无法执行任何写动作', 'Current: read-only, the assistant cannot take any write action')}
                </div>
              </div>
            </div>
            <Switch checked={writeEnabled} disabled={saving || loadFailed} onCheckedChange={(next) => void onToggle(next)} aria-label={tr('允许 Agent 执行写操作', 'Allow Agent write actions')} />
          </div>
        )}
        <p className="mt-4 text-[11px] leading-relaxed text-zinc-600">
          {tr(
            '提示：改动立即生效，对所有用户的新对话轮次生效，无需重启。已在进行中的工具调用不受影响。',
            'Note: takes effect immediately on the next chat turn for every user, no restart needed. Tool calls already in flight are unaffected.',
          )}
        </p>
      </Card>

      <Card className="p-5">
        <div className="mb-3 flex items-center gap-2">
          <ShieldCheck size={14} className="text-zinc-400" />
          <h2 className="text-sm font-medium text-zinc-100">{tr('受限命令人工确认', 'Approval for restricted commands')}</h2>
        </div>
        <p id="command-policy-approval-description" className="mb-4 text-xs leading-relaxed text-zinc-500">
          {tr(
            '开启后，被 Edge 命令白名单、参数、路径或网络策略拦截的主机命令会转为人工确认卡。批准后，仅对卡片中的命令和目标主机绕过命令策略执行；拒绝或确认过期则不执行。批量操作中已执行的主机不会重复执行。',
            'When enabled, host commands blocked by Edge command, argument, path or network policies request human approval. Approval bypasses command policy only for the exact command and hosts on the card. Rejected or expired requests do not run. Hosts that already ran are not retried.',
          )}
        </p>
        <div className="flex items-center justify-between gap-4 rounded-lg border border-zinc-800 bg-zinc-950/40 px-4 py-3">
          <div className="min-w-0">
            <div className="text-[13px] font-medium text-zinc-200">
              {tr('允许通过人工确认绕过命令策略', 'Allow command policy bypass after approval')}
            </div>
            <div className="mt-0.5 text-[11px] text-zinc-500">
              {tr('默认关闭。需同时开启「允许 Agent 执行写操作」，按 Edge 进程权限执行。', 'Off by default. Also requires “Allow Agent write actions”. Commands run with the Edge process permissions.')}
            </div>
          </div>
          <Switch
            checked={policyApprovalEnabled}
            disabled={loading || loadFailed || savingPolicyApproval}
            onCheckedChange={(next) => void onTogglePolicyApproval(next)}
            aria-label={tr('允许通过人工确认绕过命令策略', 'Allow command policy bypass after approval')}
            aria-describedby="command-policy-approval-description"
          />
        </div>
      </Card>

      <Card className="p-5">
        <div className="mb-3 flex items-center gap-2">
          <Bot size={14} className="text-zinc-400" />
          <h2 className="text-sm font-medium text-zinc-100">{tr('Agent 运行时版本', 'Agent runtime version')}</h2>
        </div>
        <p className="mb-4 text-xs leading-relaxed text-zinc-500">
          {tr('选择所有用户新会话使用的 Agent 运行时。已有会话及其子任务继续使用原来的版本。',
            'Choose the Agent runtime for new conversations for all users. Existing conversations and their workers retain their original runtime.')}
        </p>
        <Label className="mb-1 block text-xs text-zinc-400" htmlFor="agent-runtime-version">
          {tr('运行时版本', 'Runtime version')}
        </Label>
        <Select
          id="agent-runtime-version"
          value={runtimeVersion}
          onValueChange={(value) => { setRuntimeVersion(value); setRuntimeSaved(false); }}
          disabled={loading || loadFailed || savingRuntime}
          className="w-full max-w-sm"
        >
          <option value="release">{tr('跟随 Release 默认（当前 v3）', 'Follow release default (currently v3)')}</option>
          <option value="v3">{tr('v3 · 固定版本', 'v3 · Pinned version')}</option>
          <option value="v2">{tr('v2 · 固定版本', 'v2 · Pinned version')}</option>
          <option value="v1" disabled>{tr('v1 · 不再支持', 'v1 · No longer supported')}</option>
          {!['release', 'v1', 'v2', 'v3'].includes(runtimeVersion) && (
            <option value={runtimeVersion} disabled>{tr('不支持的已保存版本', 'Unsupported saved version')}: {runtimeVersion}</option>
          )}
        </Select>
        <div className="mt-4 flex flex-wrap items-center gap-3">
          <Button variant="primary"
            disabled={loading || loadFailed || savingRuntime || runtimeVersion === savedRuntimeVersion || !['release', 'v3', 'v2'].includes(runtimeVersion)}
            onClick={() => void onSaveRuntime()}>
            <Save size={14} />
            {savingRuntime ? tr('保存中…', 'Saving…') : tr('保存版本', 'Save runtime')}
          </Button>
          <span role="status" className="text-xs text-zinc-500">
            {runtimeSaved ? tr('已保存，对新会话生效', 'Saved. Applies to new conversations.') : tr('无需重启', 'No restart required')}
          </span>
        </div>
        <p className="mt-4 text-[11px] leading-relaxed text-zinc-600">
          {tr('可选择 v3 或切回 v2，新会话生效。v1 不再支持，源码保留归档。跟随 Release 默认会在升级后使用该发行版的默认运行时。',
            'Choose v3 or switch back to v2 for new conversations. v1 is no longer supported; its source remains archived. Following the release default uses the default runtime shipped with each upgrade.')}
        </p>
      </Card>

      <Card className="p-5">
        <div className="mb-3 flex items-center gap-2">
          <Languages size={14} className="text-zinc-400" />
          <h2 className="text-sm font-medium text-zinc-100">{tr('Agent 输出语言', 'Agent output language')}</h2>
        </div>
        <p className="mb-4 text-xs leading-relaxed text-zinc-500">
          {tr(
            '设置无浏览器上下文的 Agent 后台任务输出语言，当前包括自动根因分析。手动重新分析始终跟随当前界面语言，不受此项影响。',
            'Sets the output language for background Agent work without browser context, currently including automatic root-cause analysis. Manual reruns always follow the current UI language and ignore this setting.',
          )}
        </p>
        {loading ? (
          <div className="flex h-10 items-center text-xs text-zinc-500">
            <Loader2 size={13} className="mr-2 animate-spin" /> {tr('加载中…', 'Loading…')}
          </div>
        ) : (
          <>
            <Label className="block max-w-sm" htmlFor="agent-output-locale">
              <span className="mb-1 block text-xs text-zinc-400">
                {tr('输出语言', 'Output language')}
              </span>
              <Select
                id="agent-output-locale"
                value={outputLocale}
                onValueChange={(selectedValue) => setOutputLocale(selectedValue as '' | 'zh' | 'en')}
                className="w-full"
              >
                <option value="">{tr('按任务上下文', 'Use task context')}</option>
                <option value="zh">中文</option>
                <option value="en">English</option>
              </Select>
            </Label>
            <div className="mt-4 flex flex-wrap items-center gap-3">
              <Button variant="primary" disabled={savingLocale} onClick={() => void onSaveLocale()}>
                <Save size={14} />
                {savingLocale ? tr('保存中…', 'Saving…') : tr('保存语言', 'Save language')}
              </Button>
              <span className="text-xs text-zinc-500">
                {tr('保存后对新任务立即生效', 'Applies to new work immediately after saving')}
              </span>
            </div>
          </>
        )}
        <p className="mt-4 text-[11px] leading-relaxed text-zinc-600">
          {tr(
            '未配置时，交互任务跟随用户界面语言，自动任务使用部署默认语言。配置保存后对新任务立即生效。',
            'When unset, interactive work follows the UI language and automatic work uses the deployment default. Saved changes apply to new work immediately.',
          )}
        </p>
      </Card>

      <Card className="p-5">
        <div className="mb-3 flex items-center gap-2">
          <Clock3 size={14} className="text-zinc-400" />
          <h2 className="text-sm font-medium text-zinc-100">{tr('LLM 请求超时', 'LLM request timeout')}</h2>
        </div>
        <p className="mb-4 text-xs leading-relaxed text-zinc-500">
          {tr(
            '默认 120 秒。流式聊天等待首段输出和后续输出的最长空闲时间均使用此值。工作流 LLM 节点使用它作为请求超时，巡检报告使用它作为总生成时限。',
            'Defaults to 120 seconds. Streaming chat uses this idle timeout for the first and subsequent output. Workflow LLM nodes use it as a request timeout and inspection reports as a total generation limit.',
          )}
        </p>
        {loading ? (
          <div className="flex h-10 items-center text-xs text-zinc-500">
            <Loader2 size={13} className="mr-2 animate-spin" /> {tr('加载中…', 'Loading…')}
          </div>
        ) : (
          <>
            <div className="max-w-sm">
              <Label className="mb-1 block text-xs text-zinc-400" htmlFor="agent-llm-timeout-seconds">
                {tr('超时秒数', 'Timeout seconds')}
              </Label>
              <div className="flex items-center gap-2">
                <Input
                  id="agent-llm-timeout-seconds"
                  type="number"
                  min={MIN_LLM_TIMEOUT_SECONDS}
                  max={MAX_LLM_TIMEOUT_SECONDS}
                  step={1}
                  value={llmTimeoutSeconds}
                  onChange={(event) => setLLMTimeoutSeconds(event.target.value)}
                  className="w-full font-mono outline-none transition"
                />
                <span className="shrink-0 text-xs text-zinc-500">{tr('秒', 'seconds')}</span>
              </div>
            </div>
            <div className="mt-4 flex items-center gap-3">
              <Button
                variant="primary"
                disabled={savingTimeout}
                onClick={() => void onSaveTimeout()}
              >
                <Save size={14} />
                {savingTimeout ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
              </Button>
              <span className="text-xs text-zinc-500">
                {tr('保存后仅影响新发起的 LLM 请求', 'Applies to newly started LLM requests after saving')}
              </span>
            </div>
          </>
        )}
        <p className="mt-4 text-[11px] leading-relaxed text-zinc-600">
          {tr(
            `允许范围 ${MIN_LLM_TIMEOUT_SECONDS}–${MAX_LLM_TIMEOUT_SECONDS} 秒；保存后对新任务立即生效。`,
            `Allowed range: ${MIN_LLM_TIMEOUT_SECONDS}–${MAX_LLM_TIMEOUT_SECONDS} seconds; applies to new work immediately after saving.`,
          )}
        </p>
      </Card>
    </div>
  );
}
