import type { AssistantPage } from '@/lib/assistantPage';
import { ApiError, request } from './client';
import { getToken } from '@/store/auth';

export type ChatRole = 'user' | 'assistant' | 'tool' | 'system';

export type ImageAttachment = {
  id: string;
  name: string;
  mime_type: string;
  size: number;
  created_at?: string;
};

export type ToolCallSummary = {
  result_id?: string;
  id?: string; // server tool_call_id (UUID); absent on history-replay rows
  name: string;
  device_id?: number;
  status: 'pending' | 'success' | 'error' | 'timeout';
  duration_ms?: number;
  error?: string;
  // Optional payload mirrors what the server emits over SSE. The two
  // *_raw variants are populated when the server couldn't parse the
  // value as JSON.
  arguments?: unknown;
  arguments_raw?: string;
  result?: unknown;
  result_raw?: string;
};

export type ChatMessage = {
  result_id?: string;
  // Server ids are UUIDs (post-2026-05 change); we still accept the
  // optimistic-render synthetic ids that the client mints locally —
  // those are short non-UUID strings ("user-<ts>", "tool-<id>", …).
  id: string;
  role: ChatRole;
  content?: string;
  attachments?: ImageAttachment[];
  tool_call_id?: string;
  tool_name?: string;
  created_at?: string;
  tool_calls?: ToolCallSummary[];
  pending?: boolean;
  // kind === 'tool_card' is a client-side synthetic row produced by the
  // streaming client. It carries a single ToolCallSummary in `tool_call`
  // and is rendered as its own collapsed card instead of being attached
  // to an assistant bubble. Persisted history rows never set `kind`.
  kind?: 'tool_card';
  tool_call?: ToolCallSummary;
};

export type ContextUsage = {
  provider: string; model: string; window: number; input_budget: number; estimated: number;
  known: boolean; output_reserve: number; reported?: number; tools: number; instructions: number; tool_results: number;
  status: 'ready' | 'compacting' | 'compacted' | 'deferred' | 'over_limit'; before?: number; after?: number;
  last_compaction?: { mode: 'summary' | 'excerpt'; saved_at: string; before: number; after: number };
};

export function getSessionContext(id: string, signal?: AbortSignal) {
  return request<Pick<ChatSession, 'context_usage' | 'context_window_tokens' | 'runtime_version'>>(
    'GET', `/chat/sessions/${encodeURIComponent(id)}/context`, undefined, { signal });
}

export type ChatSession = {
  context_usage?: ContextUsage;
  context_window_tokens?: number;
  page_context?: AssistantPage;
  runtime_version?: string;
  apm_source?: { trace_id: string; repo_id: string; source_directory: string; revision: string; commit_sha: string; error?: string };
  id: string;
  user_id: number;
  title: string;
  related_incident_id?: number | null;
  agent_id?: string | null;
  provider?: string | null;
  model?: string | null;
  reasoning_effort?: string;
  created_at?: string;
  updated_at?: string;
  closed_at?: string | null;
};

export type AssistantMessage = {
  id: string;
  content: string;
  created_at: string;
};

export type Usage = {
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
};

export type PostMessageResponse = {
  session_id: string;
  assistant_message: AssistantMessage;
  tool_calls: ToolCallSummary[];
  usage: Usage;
  iterations: number;
};

export function listSessions(params?: { related_incident_id?: number }) {
  const qs = params?.related_incident_id != null
    ? `?related_incident_id=${encodeURIComponent(String(params.related_incident_id))}`
    : '';
  return request<{ items: ChatSession[]; total: number }>('GET', `/chat/sessions${qs}`);
}

// Older UI preferences may still contain the removed off choice.
export function chatReasoningEffort(effort?: string) {
  return effort === 'none' ? '' : effort;
}

export function createSession(input: {
  context_window_tokens?: number;
  page_context?: AssistantPage;
  apm_source?: { trace_id: string; service_name: string; service_namespace: string; environment: string; service_version: string; instance_id: string };
  title: string;
  scope?: string[];
  related_incident_id?: number;
  agent_id?: string;
  provider?: string;
  model?: string;
  reasoning_effort?: string;
}) {
  return request<ChatSession>('POST', '/chat/sessions', { ...input, reasoning_effort: chatReasoningEffort(input.reasoning_effort) });
}

export function renameSession(sessionId: string, title: string) {
  return request<void>(
    'PATCH',
    `/chat/sessions/${encodeURIComponent(sessionId)}`,
    { title },
  );
}

export function updateSessionModel(sessionId: string, provider: string, model: string, reasoning_effort = '', context_window_tokens?: number) {
  return request<void>('PATCH', `/chat/sessions/${encodeURIComponent(sessionId)}`, { provider, model, reasoning_effort: chatReasoningEffort(reasoning_effort), context_window_tokens });
}

// stopSession interrupts the session's in-flight turn server-side (the SPA
// calls this on Esc). Needed because the turn is detached from the request
// ctx (so a refresh doesn't kill it), so closing the stream alone no longer
// cancels it — this is the explicit stop signal.
export function stopSession(sessionId: string | number) {
  return request<{ stopped: boolean }>(
    'POST',
    `/chat/sessions/${encodeURIComponent(String(sessionId))}/stop`,
  );
}

export function getMessages(sessionId: string | number, signal?: AbortSignal) {
  return request<{ items: ChatMessage[]; total: number }>(
    'GET',
    `/chat/sessions/${encodeURIComponent(String(sessionId))}/messages`, undefined, { signal },
  );
}

export async function uploadChatAttachment(sessionId: string | number, file: File): Promise<ImageAttachment> {
  const form = new FormData();
  form.append('file', file);
  const headers: Record<string, string> = {};
  const token = getToken();
  if (token) headers.Authorization = `Bearer ${token}`;
  const response = await fetch(`/api/v1/chat/sessions/${encodeURIComponent(String(sessionId))}/attachments`, {
    method: 'POST',
    headers,
    body: form,
  });
  if (!response.ok) {
    throw new ApiError(await response.text(), response.status);
  }
  return response.json() as Promise<ImageAttachment>;
}

export async function loadChatAttachment(sessionId: string | number, attachmentId: string): Promise<string> {
  const headers: Record<string, string> = {};
  const token = getToken();
  if (token) headers.Authorization = `Bearer ${token}`;
  const response = await fetch(`/api/v1/chat/sessions/${encodeURIComponent(String(sessionId))}/attachments/${encodeURIComponent(attachmentId)}`, { headers });
  if (!response.ok) {
    throw new ApiError(await response.text(), response.status);
  }
  return URL.createObjectURL(await response.blob());
}

// Mention is the structured @-reference produced by the chat input
// popover and round-tripped to the backend so the agent can hydrate
// each into a context bullet (read-only — no tool round-trip).
export type MentionType = 'device' | 'incident' | 'rule' | 'file';

export type Mention = {
  type: MentionType;
  id: string;
  label: string;
};

export type MentionItem = {
  type: MentionType;
  id: string;
  label: string;
  subtitle?: string;
};

export type SendOptions = {
  attachmentIds?: string[];
  mentions?: Mention[];
  provider?: string;
  model?: string;
  reasoning_effort?: string;
  // When true, the agent exposes its manager-scoped `web_search` skill
  // to the LLM for this turn. Default omitted = false; the agent stays
  // on internal data so a chat about CPU usage doesn't gratuitously
  // burn Tavily quota.
  webSearchEnabled?: boolean;
  // UI language ('en-US' | 'zh-CN') so the agent answers in it. The
  // personas are Chinese, so without this English-mode users get Chinese.
  locale?: string;
};

// Match the Manager's maxMessageBodyBytes, including JSON escaping and options.
export const MAX_CHAT_BODY_BYTES = 1024 * 1024;

export function chatMessageBody(content: string, opts: SendOptions) {
  const body: Record<string, unknown> = { content };
  if (opts.provider) body.provider = opts.provider;
  if (opts.model) body.model = opts.model;
  if (opts.reasoning_effort !== undefined) body.reasoning_effort = chatReasoningEffort(opts.reasoning_effort);
  if (opts.mentions && opts.mentions.length > 0) body.mentions = opts.mentions;
  if (opts.webSearchEnabled) body.web_search_enabled = true;
  if (opts.locale) body.locale = opts.locale;
  if (opts.attachmentIds && opts.attachmentIds.length > 0) body.attachment_ids = opts.attachmentIds;
  return body;
}

export function postMessage(sessionId: string | number, content: string, opts: SendOptions = {}) {
  const body = chatMessageBody(content, opts);
  return request<PostMessageResponse>(
    'POST',
    `/chat/sessions/${encodeURIComponent(String(sessionId))}/messages`,
    body,
  );
}

// searchMentions powers the @-popover. The popover debounces calls so
// network volume stays low; the server caps results internally.
export function searchMentions(params: { q: string; type?: MentionType; limit?: number }) {
  const qs = new URLSearchParams();
  if (params.q) qs.set('q', params.q);
  if (params.type) qs.set('type', params.type);
  if (params.limit) qs.set('limit', String(params.limit));
  const suffix = qs.toString() ? `?${qs.toString()}` : '';
  return request<{ items: MentionItem[] }>('GET', `/aiops/mentions/search${suffix}`);
}

export type ReasoningCapability = {
  levels: string[];
  mode: string;
  source: 'provider' | 'builtin' | 'fallback' | 'configuration';
  default_level?: string;
};

export type WindowCapability = { total?: number; input?: number; output?: number; source?: string; auto: number; options?: number[] | null };

export type LLMProvider = {
  context_windows?: Record<string, WindowCapability>;
  reasoning_capabilities?: Record<string, ReasoningCapability>;
  reasoning_efforts?: Record<string, string[]>;
  id: string;
  label: string;
  models: string[];
  model?: string;
  reasoning_effort?: string;
};

export type ModelSelection = { provider: string; model: string; reasoning_effort?: string; context_window_tokens?: number };

export function modelSelectionForCatalog(selection: ModelSelection | null, providers: LLMProvider[]): ModelSelection | null {
  if (!selection) return null;
  const { provider: providerID } = selection;
  const provider = providers.find(item => item.id === providerID);
  if (selection.context_window_tokens && !provider?.context_windows?.[selection.model]?.options?.includes(selection.context_window_tokens)) selection = { ...selection, context_window_tokens: 0 };
  const levels = provider?.reasoning_capabilities?.[selection.model]?.levels ?? provider?.reasoning_efforts?.[selection.model];
  const effort = chatReasoningEffort(selection.reasoning_effort);
  if (effort && levels && !levels.includes(effort)) return { ...selection, reasoning_effort: '' };
  return selection;
}


export type ModelCatalog = {
  runtime_version?: string;
  providers: LLMProvider[];
  default: ModelSelection;
};

export function listModels() {
  return request<ModelCatalog>('GET', '/aiops/models');
}

// deleteSession hard-deletes the session and every message under it.
// The HTTP route is still DELETE /chat/sessions/{id} (kept stable for
// backward compat); the server-side semantic flipped from soft-close to
// hard delete.
export function deleteSession(sessionId: string | number) {
  return request<void>('DELETE', `/chat/sessions/${encodeURIComponent(String(sessionId))}`);
}

// ---------------------------------------------------------------------------
// SSE streaming
// ---------------------------------------------------------------------------

export type AssistantStreamEvent = {
  iteration: number;
  message_id: string;
  content: string;
  created_at: string;
  pending_tool_calls: number;
};

export type ToolStreamEvent = {
  tool_call_id: string;
  name: string;
  device_id?: number;
  status: 'pending' | 'success' | 'error' | 'timeout';
  started_at: string;
  ended_at?: string;
  duration_ms: number;
  error?: string;
  arguments?: unknown;
  arguments_raw?: string;
  result?: unknown;
  result_raw?: string;
};

// ApprovalPendingStreamEvent (HLD-021): a synchronous-blocking tool has
// queued a human-approval proposal and is now blocking on
// the decision. The frontend renders the inline approve/reject card live
// from this frame — the tool no longer returns a pending_approval result
// blob (it blocks, then returns the real command output). tool_call_id ties
// the card to the tool call's existing streaming card so a single card shows.
export type ApprovalPendingStreamEvent = {
  approval_id: string;
  tool_call_id?: string;
  kind?: string;
  tool_name?: string;
  command?: string;
  credentials?: string[];
};

// Only a rejection before runtime dispatch guarantees that resubmission is safe.
export class RejectedChatTurnError extends ApiError {}

export type GenerationProgress = {
  phase: 'reasoning' | 'text' | 'tool';
  tool?: string;
  bytes: number;
  text?: string;
};

export function generationStatus(progress: GenerationProgress, tr: (zh: string, en: string) => string) {
  if (progress.phase === 'text') return tr('正在回复…', 'Writing reply…');
  const size = (progress.bytes / 1024).toFixed(1) + ' KiB';
  if (progress.phase === 'reasoning') return tr(`正在推理 · ${size}`, `Reasoning · ${size}`);
  return progress.tool === 'serve_page'
    ? tr(`正在生成 HTML · ${size}`, `Generating HTML · ${size}`)
    : tr(`正在准备工具调用 · ${size}`, `Preparing tool call · ${size}`);
}

export type StreamCallbacks = {
  onProgress?: (progress: GenerationProgress) => void;
  onContextUsage?: (usage: ContextUsage) => void;
  onAssistant?: (e: AssistantStreamEvent) => void;
  onToolStart?: (e: ToolStreamEvent) => void;
  onToolEnd?: (e: ToolStreamEvent) => void;
  onApprovalPending?: (e: ApprovalPendingStreamEvent) => void;
  onDone?: (reply: PostMessageResponse) => void;
  onError?: (err: Error) => void;
};

// streamMessage opens an SSE connection to the agent loop and dispatches
// events as they arrive. The promise resolves once the server sends a
// `done` frame (or rejects on transport / parse error). Pass an
// AbortSignal to cancel mid-flight; the server will see a closed
// connection and the agent loop's per-tool timeouts will eventually
// release any in-flight tunnel calls.
export async function streamMessage(
  sessionId: string | number,
  content: string,
  cbs: StreamCallbacks,
  opts: SendOptions = {},
  signal?: AbortSignal,
): Promise<void> {
  const url = `/api/v1/chat/sessions/${encodeURIComponent(String(sessionId))}/messages/stream`;
  const headers: Record<string, string> = {
    Accept: 'text/event-stream',
    'Content-Type': 'application/json',
  };
  const token = getToken();
  if (token) headers['Authorization'] = `Bearer ${token}`;

  const res = await fetch(url, {
    method: 'POST',
    headers,
    body: JSON.stringify(chatMessageBody(content, opts)),
    signal,
  });

  if (!res.ok || !res.body) {
    let parsed: unknown = null;
    try {
      parsed = await res.json();
    } catch {
      parsed = null;
    }
    let msg = `HTTP ${res.status}`;
    let code: string | undefined;
    if (parsed && typeof parsed === 'object') {
      const obj = parsed as Record<string, unknown>;
      if (typeof obj.error === 'string') msg = obj.error;
      if (typeof obj.code === 'string') code = obj.code;
    }
    throw new ApiError(msg, res.status, code, parsed);
  }

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buf = '';

  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += decoder.decode(value, { stream: true });

    // SSE frames are separated by a blank line.
    let sep: number;
    while ((sep = buf.indexOf('\n\n')) >= 0) {
      const frame = buf.slice(0, sep);
      buf = buf.slice(sep + 2);
      dispatchFrame(frame, cbs);
    }
  }
  // Flush any residual frame on graceful close.
  if (buf.trim()) dispatchFrame(buf, cbs);
}

function dispatchFrame(raw: string, cbs: StreamCallbacks) {
  let event = 'message';
  const dataLines: string[] = [];
  for (const line of raw.split('\n')) {
    if (!line || line.startsWith(':')) continue;
    if (line.startsWith('event:')) event = line.slice(6).trim();
    else if (line.startsWith('data:')) dataLines.push(line.slice(5).trim());
  }
  if (dataLines.length === 0) return;
  let payload: unknown;
  try {
    payload = JSON.parse(dataLines.join('\n'));
  } catch {
    return;
  }
  switch (event) {
    case 'generation_progress':
      cbs.onProgress?.(payload as GenerationProgress);
      break;
    case 'context_usage':
      cbs.onContextUsage?.(payload as ContextUsage);
      break;
    case 'assistant':
      cbs.onAssistant?.(payload as AssistantStreamEvent);
      break;
    case 'tool_start':
      cbs.onToolStart?.(payload as ToolStreamEvent);
      break;
    case 'tool_end':
      cbs.onToolEnd?.(payload as ToolStreamEvent);
      break;
    case 'approval_pending':
      cbs.onApprovalPending?.(payload as ApprovalPendingStreamEvent);
      break;
    case 'done':
      cbs.onDone?.(payload as PostMessageResponse);
      break;
    case 'error': {
      const obj = payload as { error?: string; code?: string; turn_rejected?: boolean };
      const StreamError = obj.turn_rejected === true ? RejectedChatTurnError : ApiError;
      cbs.onError?.(new StreamError(obj.error || 'stream error', 200, obj.code));
      break;
    }
    default:
      // Unknown frame; ignore.
      break;
  }
}
