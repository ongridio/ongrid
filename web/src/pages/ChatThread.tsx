import { modelSelectionForCatalog } from '@/api/chat';
import { GenerationStatus, useGenerationPhase } from '@/components/GenerationStatus';
import { useAssistantPage } from '@/lib/assistantPage';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useLocation, useParams } from 'react-router-dom';
import { ChatInput, type ModelSelection, type SubmitPayload } from '@/components/ChatInput';
import {
  MessageBubble,
  OperationCard,
  isTerminalOperationState,
  operationFromToolResult,
  type ConfigDraftResult,
  type OperationCardData,
} from '@/components/MessageBubble';
import { AgentBadge } from '@/components/AgentBadge';
import { PageHeader } from '@/components/ui';
import {
  getSessionContext, type ContextUsage,
  getMessages,
  listModels,
  stopSession,
  streamMessage,
  updateSessionModel,
  uploadChatAttachment,
  type ChatMessage,
  type LLMProvider,
  type Mention,
  type ImageAttachment,
} from '@/api/chat';
import { listApprovals, type Approval } from '@/api/approvals';
import { invalidateChatSessions, useChatSessions } from '@/store/chatSessions';
import { usePermissions } from '@/store/me';
import { useI18n } from '@/i18n/locale';
import { buildConfigDraftConfirmMessage, configDraftApplyTool } from '@/lib/configDraftConfirmation';
import {
  getChatTurnController,
  subscribeChatTurns,
  registerChatTurnController,
  unregisterChatTurnController,
} from '@/lib/chatTurnRegistry';

type LocationState = { initialPrompt?: string; initialAttachments?: File[]; initialWebSearchEnabled?: boolean } | null;

export default function ChatThreadPage() {
  const { tr, locale } = useI18n();
  const { isViewer } = usePermissions();
  const { sessionId = '' } = useParams<{ sessionId: string }>();
  const location = useLocation();
  const initialPrompt = (location.state as LocationState)?.initialPrompt;
  const initialAttachments = (location.state as LocationState)?.initialAttachments;

  const sessions = useChatSessions((s) => s.sessions);
  const sessionMeta = sessions.find((s) => String(s.id) === String(sessionId));
  const [meter, setMeter] = useState<{id:string; usage?:ContextUsage}>();
  const sessionTitle = sessionMeta?.title;
  const sessionAgentID = sessionMeta?.agent_id;

  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const [progress, setProgress] = useGenerationPhase();
  const [partial, setPartial] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const scrollerRef = useRef<HTMLDivElement | null>(null);
  const sentInitialRef = useRef(false);
  // abortRef holds the in-flight turn's AbortController so Esc can cancel the
  // stream client-side (instant UI) alongside the server-side stop call.
  const abortRef = useRef<AbortController | null>(null);
  const localStreams = useRef(new WeakSet<AbortController>());
  // React Router reuses this page between /chat/:sessionId routes. Keep the
  // visible session explicit so callbacks from an older stream cannot mutate it.
  const activeSessionRef = useRef(sessionId);
  // stickToBottomRef tracks whether new messages should auto-scroll the
  // viewport down. Default true (fresh thread starts at bottom); flips
  // to false when the user manually scrolls up to read older context,
  // back to true when they scroll back to within 120px of the bottom.
  //
  // Why a ref instead of computing distance inside the auto-scroll
  // effect: when a new message lands, React appends it to the DOM
  // BEFORE the effect runs, so el.scrollHeight has already grown. The
  // post-update distance always reads as large for any reasonably
  // tall new bubble (assistant content, RCA table, etc.) → the
  // distance ≤ 80 guard incorrectly concludes "user scrolled up" and
  // bails. The ref captures the user's intent at scroll time, not at
  // measurement time.
  const stickToBottomRef = useRef(true);

  // Per-session model selection + provider catalog. The catalog is
  // fetched once on mount; the selection persists in component state
  // for the lifetime of the open chat thread (the SPA spec calls this
  // "session-level state"). Empty providers → ChatInput hides the
  // selector entirely.
  const [providers, setProviders] = useState<LLMProvider[]>([]);
  // The backend session is authoritative. Legacy sessions with no persisted
  // route use the live server catalog default.
  const [catalogDefault, setCatalogDefault] = useState<ModelSelection | null>(null);
  // useMemo（依赖是那四个**值**）：对象字面量每次渲染都是新引用，会让下面那个
  // useEffect 每渲染都跑一次 setPendingSessionModel(null)。行为等价：effect 只在
  // "值真的变了"时才做那次重置。
  const persistedSessionProvider = sessionMeta?.provider;
  const persistedSessionModelName = sessionMeta?.model;
  const persistedSessionReasoningEffort = sessionMeta?.reasoning_effort;
  const persistedSessionContextWindow = sessionMeta?.context_window_tokens;
  const persistedSessionModel = useMemo(
    () =>
      persistedSessionProvider && persistedSessionModelName
        ? {
            provider: persistedSessionProvider,
            model: persistedSessionModelName,
            reasoning_effort: persistedSessionReasoningEffort,
            context_window_tokens: persistedSessionContextWindow,
          }
        : null,
    [
      persistedSessionProvider,
      persistedSessionModelName,
      persistedSessionReasoningEffort,
      persistedSessionContextWindow,
    ],
  );
  const [pendingSessionModel, setPendingSessionModel] = useState<ModelSelection | null>(null);
  const selectedModel = modelSelectionForCatalog(pendingSessionModel ?? persistedSessionModel ?? catalogDefault, providers);
  // Web-search toggle is per-thread (not per-message): once a user
  // enables it for a topic, every follow-up turn until they disable it
  // also exposes the skill. Defaults ON because SearXNG (default provider)
  // is zero-key zero-quota inside our compose stack — no cost to expose.
  const initialWebSearchEnabled = (location.state as LocationState)?.initialWebSearchEnabled ?? true;
  const [webSearchEnabled, setWebSearchEnabled] = useState(initialWebSearchEnabled);
  useEffect(() => setWebSearchEnabled(initialWebSearchEnabled), [sessionId, initialWebSearchEnabled]);

  useEffect(() => {
    let cancelled = false;
    listModels()
      .then((cat) => {
        if (cancelled) return;
        setProviders(cat.providers ?? []);
        if (cat.default && cat.default.provider) {
          setCatalogDefault({ ...cat.default, reasoning_effort: cat.default.reasoning_effort || '' });
        }
      })
      .catch(() => {
        if (!cancelled) setProviders([]);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => {
    setPendingSessionModel(null);
    if (!sessionId || sessionMeta?.runtime_version !== 'v3') return;
    const controller = new AbortController();
    getSessionContext(sessionId,controller.signal).then(result => {
      if (!controller.signal.aborted) setMeter(prev => prev?.id === sessionId ? prev : {id:sessionId,usage:result.context_usage});
    }).catch(() => {});
    return () => controller.abort();
  }, [sessionId, sessionMeta?.runtime_version]);

  useEffect(() => {
    if (!pendingSessionModel || !persistedSessionModel) return;
    if (pendingSessionModel.provider === persistedSessionModel.provider && pendingSessionModel.model === persistedSessionModel.model && (pendingSessionModel.reasoning_effort || '') === (persistedSessionModel.reasoning_effort || '') && (pendingSessionModel.context_window_tokens || 0) === (persistedSessionModel.context_window_tokens || 0)) {
      setPendingSessionModel(null);
    }
  }, [pendingSessionModel, persistedSessionModel]);

  async function handleSessionModelChange(selection: ModelSelection) {
    setPendingSessionModel(selection);
    try {
      await updateSessionModel(sessionId, selection.provider, selection.model, selection.reasoning_effort, selection.context_window_tokens);
      invalidateChatSessions();
    } catch (err) {
      setPendingSessionModel(null);
      setError((err as Error).message || tr('保存会话模型失败', 'Failed to save session model'));
    }
  }

  // Initial load + idle refresh.
  // The session is shared with the IM bridge (Feishu / DingTalk), so
  // turns can arrive from a separate user agent while the web page is
  // open. We re-fetch every 5s — but only when the tab is visible and
  // no local SSE stream is in flight, so the poll never clobbers an
  // in-progress reply being streamed into `messages` from `send()`.
  const submittingRef = useRef(false);
  useEffect(() => { submittingRef.current = submitting; }, [submitting]);

  useEffect(() => {
    activeSessionRef.current = sessionId;
    const controller = getChatTurnController(sessionId);
    abortRef.current = controller;
    const sessionSubmitting = controller !== null;
    submittingRef.current = sessionSubmitting;
    setProgress(undefined);
    setPartial('');
    setSubmitting(sessionSubmitting);
    setError(null);
    setMessages([]);
    setLoading(true);
    sentInitialRef.current = false;
    stickToBottomRef.current = true;
  }, [sessionId, setProgress]);

  useEffect(() => {
    if (!sessionId) return;
    let cancelled = false;

    // The poll always replaces the message list wholesale, which means
    // every 5s React sees a brand-new array reference even when the
    // content hasn't changed. That re-triggers the auto-scroll effect
    // below (which yanked users back to the bottom while they were
    // reading — perceived as "scrolling makes content jump / duplicate").
    // Fingerprint the response and skip setMessages when nothing
    // actually changed.
    const fingerprintRef = { current: '' };
    // Other views own their SSE callbacks. Keep polling their messages and pending approvals.
    const ownsStream = () => {
      const controller = getChatTurnController(sessionId);
      return controller !== null && localStreams.current.has(controller);
    };
    let nextRequest = 0;
    let lastApplied = 0;
    const refetch = (initial: boolean) => {
      const request = ++nextRequest;
      if (initial) setLoading(true);
      Promise.all([
        getMessages(sessionId),
        // HLD-021: a turn can be blocked server-side waiting on a human
        // approval. The live approve/reject card is driven by an SSE frame
        // that's gone after a refresh, so reconstruct it from the inbox —
        // any still-pending command approval for THIS session is rendered
        // as a card again so the user can decide. Non-admins 403 here → []
        // (the inbox is admin-gated; the card just won't reappear for them).
        listApprovals('pending').catch(() => ({ items: [] as Approval[] })),
      ])
        .then(([r, ap]) => {
          if (cancelled || request < lastApplied || ownsStream()) return;
          lastApplied = request;
          const items = r.items ?? [];
          const pending = (ap.items ?? []).filter((a) => a.session_id === sessionId);
          const merged = pending.length
            ? [...items, ...pending.map(approvalCardMessage)]
            : items;
          // Cheap content fingerprint — length + last id + last content
          // hash + the pending-approval id set. Avoids JSON.stringify on
          // every poll. False negatives are fine (we re-render unnecessarily
          // once) but a tight fingerprint prevents the steady-state rerender.
          const last = items[items.length - 1];
          const fp = `${items.length}|${last?.id ?? ''}|${last?.content?.length ?? 0}|${pending
            .map((a) => a.id)
            .join(',')}`;
          if (!initial && fp === fingerprintRef.current) return;
          fingerprintRef.current = fp;
          setMessages(merged);
        })
        .catch(() => {
          if (cancelled || request < lastApplied || !initial || ownsStream()) return;
          setMessages([]);
        })
        .finally(() => {
          if (!cancelled && initial) setLoading(false);
        });
    };

    refetch(true);
    const tick = () => {
      if (cancelled) return;
      if (document.visibilityState !== 'visible') return;
      if (ownsStream()) return;
      refetch(false);
    };
    const unsubscribe = subscribeChatTurns(id => {
      if (id !== sessionId) return;
      const controller = getChatTurnController(id);
      abortRef.current = controller;
      submittingRef.current = controller !== null;
      setSubmitting(controller !== null);
      if (!controller) refetch(false);
    });
    const intervalID = window.setInterval(tick, 5000);
    return () => {
      cancelled = true;
      unsubscribe();
      window.clearInterval(intervalID);
    };
  }, [sessionId]);

  // If we got here from Home with an initialPrompt and the session is
  // still empty (Home only creates the session — it doesn't post the
  // first message), drive the agent loop ourselves so the user sees
  // tool cards as they happen.
  useEffect(() => {
    if (loading) return;
    if ((!initialPrompt && !initialAttachments?.length) || !sessionId || sentInitialRef.current) return;
    if (messages.length > 0) {
      // Session already has messages (e.g. user navigated back); skip.
      sentInitialRef.current = true;
      return;
    }
    sentInitialRef.current = true;
    void send(initialPrompt ?? '', [], { attachments: initialAttachments });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loading, initialPrompt, initialAttachments, sessionId, messages.length]);

  // Auto-scroll to bottom — but ONLY if the user hasn't scrolled up.
  // Driven by stickToBottomRef (see its definition above for why we
  // can't measure distance post-update). The onScroll listener wired
  // on the scroller flips the ref when the user takes manual control.
  useEffect(() => {
    const el = scrollerRef.current;
    if (!el) return;
    if (stickToBottomRef.current) {
      el.scrollTop = el.scrollHeight;
    }
  }, [messages, partial]);

  // onScrollerScroll updates stickToBottomRef from the user's actual
  // position. 120px slack tolerates "almost at bottom" without losing
  // sticky mode (user clicking just above the latest message to copy
  // text, transient layout shifts as a tool card lands). useCallback
  // so React doesn't reattach the listener on every render.
  const onScrollerScroll = useCallback(() => {
    const el = scrollerRef.current;
    if (!el) return;
    const distance = el.scrollHeight - el.scrollTop - el.clientHeight;
    stickToBottomRef.current = distance <= 120;
  }, []);

  async function send(
    content: string,
    mentions: Mention[],
    opts: { expectedTool?: string; displayContent?: string; attachments?: File[] } = {},
  ): Promise<boolean> {
    if (!sessionId || getChatTurnController(sessionId) || (!content.trim() && !opts.attachments?.length)) return false;
    const turnSessionID = sessionId;
    setError(null);
    setSubmitting(true);
    const ac = new AbortController();
    abortRef.current = ac;
    localStreams.current.add(ac);
    registerChatTurnController(turnSessionID, ac);

    let uploadedAttachments: ImageAttachment[] = [];
    try {
      uploadedAttachments = await Promise.all((opts.attachments ?? []).map((file) => uploadChatAttachment(turnSessionID, file)));
    } catch (uploadError) {
      setError((uploadError as Error).message || tr('图片上传失败', 'Image upload failed'));
      setSubmitting(false);
      unregisterChatTurnController(turnSessionID, ac);
      abortRef.current = null;
      return false;
    }
    let expectedToolSeen = !opts.expectedTool;
    let expectedToolFailed = false;

    // Optimistic user bubble; tool cards and final assistant bubble are
    // appended as the SSE stream delivers them. Tool-only assistant
    // turns (content === '' && pending_tool_calls > 0) are intentionally
    // skipped so the UI doesn't fill up with N "思考中" placeholders —
    // a single global indicator at the bottom covers in-flight state.
    const tempUserId = `optimistic-user-${Date.now()}`;
    setMessages((prev) => [
      ...prev,
      { id: tempUserId, role: 'user', content: opts.displayContent ?? content, attachments: uploadedAttachments },
    ]);

    try {
      await streamMessage(
        sessionId,
        content,
        {
          onContextUsage: usage => setMeter({id:sessionId, usage}),
          onProgress: (event) => {
            if (activeSessionRef.current !== turnSessionID || ac.signal.aborted) return;
            setProgress(event);
            if (event.text) setPartial(text => text + event.text);
          },
          onAssistant: (e) => {
            if (activeSessionRef.current !== turnSessionID) return;
            setProgress(undefined);
            setPartial('');
            // Tool-only turn (no text, agent is just dispatching tools);
            // suppress the bubble entirely.
            if (!e.content || e.content.length === 0) return;
            // Dedupe by real DB message_id. The backend now (post
            // v0.7.68) threads the persisted chat_messages.id through
            // SSE assistant_end via the PersistenceHandler →
            // SSEHandler relay in callbacks/chain.go. Fallback to
            // iteration-based synthetic key if for some reason
            // message_id is empty (persistence disabled mid-stream).
            const stableID = e.message_id && e.message_id.length > 0
              ? e.message_id
              : `assistant-iter-${e.iteration}`;
            const newMsg: ChatMessage = {
              id: stableID,
              role: 'assistant',
              content: e.content,
              created_at: e.created_at,
              pending: false,
            };
            setMessages((prev) => {
              const idx = prev.findIndex((m) => m.id === stableID);
              if (idx >= 0) {
                const next = prev.slice();
                next[idx] = newMsg;
                return next;
              }
              return [...prev, newMsg];
            });
          },
          onToolStart: (t) => {
            if (activeSessionRef.current !== turnSessionID) return;
            setProgress(undefined);
            const card: ChatMessage = {
              id: toolCardId(t.tool_call_id),
              role: 'tool',
              kind: 'tool_card',
              created_at: t.started_at,
              tool_call: {
                id: t.tool_call_id,
                name: t.name,
                device_id: t.device_id,
                status: 'pending',
                arguments: t.arguments,
                arguments_raw: t.arguments_raw,
              },
            };
            setMessages((prev) => [...prev, card]);
          },
          onToolEnd: (t) => {
            if (activeSessionRef.current !== turnSessionID) return;
            if (opts.expectedTool && t.name === opts.expectedTool) {
              expectedToolSeen = true;
              expectedToolFailed = !!t.error || t.status === 'error' || t.status === 'timeout';
            }
            const targetId = toolCardId(t.tool_call_id);
            setMessages((prev) =>
              prev.map((m) =>
                m.id === targetId
                  ? {
                      ...m,
                      created_at: t.ended_at,
                      tool_call: {
                        id: t.tool_call_id,
                        name: t.name,
                        device_id: t.device_id,
                        status: t.status,
                        duration_ms: t.duration_ms,
                        error: t.error,
                        // Preserve args from tool_start; merge in result.
                        arguments: m.tool_call?.arguments ?? t.arguments,
                        arguments_raw: m.tool_call?.arguments_raw ?? t.arguments_raw,
                        result: t.result,
                        result_raw: t.result_raw,
                      },
                    }
                  : m,
              ),
            );
          },
          onApprovalPending: (a) => {
            if (activeSessionRef.current !== turnSessionID) return;
            // HLD-021: a confirmation-gated tool is blocking on a human
            // decision. Drive
            // the inline approve/reject card from this live frame by stamping
            // a synthetic pending_approval result onto the tool call's
            // existing streaming card (keyed by tool_call_id) — the same blob
            // shape the card detection already understands, so PendingApproval
            // Card renders in place. When the user approves, the blocked tool
            // returns the real output and the subsequent tool_end frame
            // replaces this blob with the actual result.
            const blob = {
              status: 'pending_approval',
              approval_id: a.approval_id,
              kind: a.kind ?? 'cloud_bash',
              tool_name: a.tool_name,
              command: a.command,
              credentials: a.credentials,
            };
            const args = a.command ? { command: a.command } : undefined;
            const toolName = a.tool_name ?? a.kind ?? 'cloud_bash';
            setMessages((prev) => {
              const targetId = a.tool_call_id ? toolCardId(a.tool_call_id) : '';
              const idx = targetId ? prev.findIndex((m) => m.id === targetId) : -1;
              if (idx >= 0) {
                const next = [...prev];
                const m = next[idx];
                next[idx] = {
                  ...m,
                  tool_call: {
                    id: a.tool_call_id,
                    name: m.tool_call?.name ?? toolName,
                    status: 'pending',
                    arguments: m.tool_call?.arguments ?? args,
                    result: blob,
                  },
                };
                return next;
              }
              // Fallback (no tool card to merge into, e.g. legacy kernel with
              // no tool_call_id): append a standalone approval card.
              return [
                ...prev,
                {
                  id: `approval-${a.approval_id}`,
                  role: 'tool',
                  kind: 'tool_card',
                  tool_call: {
                    id: a.tool_call_id,
                    name: toolName,
                    status: 'pending',
                    arguments: args,
                    result: blob,
                  },
                },
              ];
            });
          },
          onDone: () => {
            if (activeSessionRef.current !== turnSessionID) return;
            setProgress(undefined);
            invalidateChatSessions();
          },
          onError: (err) => {
            if (activeSessionRef.current !== turnSessionID) return;
            throw err;
          },
        },
        {
          mentions,
          provider: selectedModel?.provider,
          model: selectedModel?.model,
          reasoning_effort: selectedModel?.reasoning_effort,
          attachmentIds: uploadedAttachments.map((attachment) => attachment.id),
          webSearchEnabled,
          locale,
        },
        ac.signal,
      );
      return expectedToolSeen && !expectedToolFailed;
    } catch (err) {
      // Esc / stop aborts the fetch — that's an intentional stop, not an
      // error. Leave the partial conversation as-is (the server persisted it);
      // the history poll reconciles the final state.
      if (ac.signal.aborted || (err as Error).name === 'AbortError') {
        return false;
      }
      if (activeSessionRef.current !== turnSessionID) return false;
      const msg = (err as Error).message || tr('请求失败', 'Request failed');
      setError(msg);
      setMessages((prev) => [
        ...prev,
        {
          id: `optimistic-error-${Date.now()}`,
          role: 'assistant',
          content: tr('抱歉，处理消息时出错了。', "Sorry, something went wrong handling that message."),
          pending: false,
        },
      ]);
      return false;
    } finally {
      unregisterChatTurnController(turnSessionID, ac);
      if (activeSessionRef.current === turnSessionID) {
        submittingRef.current = false;
        setProgress(undefined);
        setPartial('');
        setSubmitting(false);
      }
      if (abortRef.current === ac) abortRef.current = null;
    }
  }

  // Esc interrupts the in-flight turn. The turn is detached from the request
  // ctx server-side (so a refresh doesn't kill it), so we must explicitly tell
  // the server to stop (stopSession) AND abort the local stream for an instant
  // UI. Only acts while a turn is running; ignored otherwise so Esc keeps its
  // normal behavior (closing menus, blurring inputs).
  useEffect(() => {
    function onKey(e: KeyboardEvent) {
      if (e.defaultPrevented || (e.target instanceof Element && e.target.closest('[data-placement="assistant"]'))) return;
      if (e.key !== 'Escape' || !submittingRef.current || !sessionId) return;
      void stopSession(sessionId).catch(() => {});
      abortRef.current?.abort();
    }
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [sessionId]);

  function confirmConfigDraft(draft: ConfigDraftResult): Promise<boolean> {
    if (submitting) return Promise.resolve(false);
    const applyTool = configDraftApplyTool(draft);
    const content = buildConfigDraftConfirmMessage(draft, tr);
    return send(content, [], {
      expectedTool: applyTool,
      displayContent: tr('确认创建这条告警规则', 'Confirm creating this alert rule'),
    });
  }

  function renderThinkingIndicator() {
    return (
      <div className="flex items-center gap-2 text-[11px] text-text-muted">
        <span className="inline-flex gap-0.5">
          <span className="inline-block h-1 w-1 animate-pulse-dot rounded-full bg-zinc-500" style={{ animationDelay: '0s' }} />
          <span className="inline-block h-1 w-1 animate-pulse-dot rounded-full bg-zinc-500" style={{ animationDelay: '0.2s' }} />
          <span className="inline-block h-1 w-1 animate-pulse-dot rounded-full bg-zinc-500" style={{ animationDelay: '0.4s' }} />
        </span>
        {progress ? <GenerationStatus progress={progress} /> : <span>{tr('正在分析…', 'Analyzing…')}</span>}
        <span className="text-text-muted">·</span>
        <kbd className="rounded border border-border px-1 text-[10px] text-text-muted">Esc</kbd>
        <span className="text-text-muted">{tr('停止', 'stop')}</span>
      </div>
    );
  }

  // toolCardId picks a synthetic message id for a streaming tool card.
  // Backend ids are UUIDs; we prefix the tool_call_id to keep cards
  // distinct from real message rows even when both happen to be UUID.
  function toolCardId(toolCallId: string): string {
    return `tool-card-${toolCallId}`;
  }

  // approvalCardMessage rebuilds a pending tool approval (from the
  // inbox) into the same synthetic tool card the live SSE path renders, so a
  // user who refreshed mid-wait still sees approve/reject. PendingApprovalCard
  // self-reconciles via getApproval, so a since-decided one resolves cleanly.
  function approvalCardMessage(a: Approval): ChatMessage {
    let command = '';
    let toolName = a.kind || 'cloud_bash';
    let credentials: string[] = [];
    try {
      const p = JSON.parse(a.payload) as { command?: string; credentials?: string[]; tool_name?: string; summary?: string };
      command = p.command ?? p.summary ?? '';
      toolName = p.tool_name ?? toolName;
      credentials = Array.isArray(p.credentials) ? p.credentials.filter(Boolean) : [];
    } catch {
      /* payload not JSON — card recovers command via getApproval on mount */
    }
    return {
      id: `approval-${a.id}`,
      role: 'tool',
      kind: 'tool_card',
      tool_call: {
        id: a.id,
        name: toolName,
        status: 'pending',
        arguments: command ? { command } : undefined,
        result: { status: 'pending_approval', approval_id: a.id, kind: a.kind, tool_name: toolName, command, credentials },
      },
    };
  }

  // True while an approval card is on screen awaiting the user's
  // decision (its tool card still carries the synthetic pending_approval
  // blob). Once approved/rejected the blocked tool returns and tool_end
  // replaces the blob, so this flips back to false and the normal thinking
  // indicator resumes for the continuation.
  const awaitingApproval =
    submitting &&
    messages.some(
      (m) =>
        m.kind === 'tool_card' &&
        m.tool_call?.result != null &&
        typeof m.tool_call.result === 'object' &&
        (m.tool_call.result as { status?: string }).status === 'pending_approval',
    );
  const activeOperations = useMemo(() => collectActiveOperations(messages), [messages]);
  const [dismissedOperationIDs, setDismissedOperationIDs] = useState<Set<string>>(() => new Set());
  const visibleActiveOperations = activeOperations.filter((op) => !dismissedOperationIDs.has(operationKey(op)));

  useEffect(() => {
    setDismissedOperationIDs((cur) => {
      if (cur.size === 0) return cur;
      const activeKeys = new Set(activeOperations.map(operationKey));
      let changed = false;
      const next = new Set<string>();
      for (const id of cur) {
        if (activeKeys.has(id)) next.add(id);
        else changed = true;
      }
      return changed ? next : cur;
    });
  }, [activeOperations]);

  const markOperationTerminal = useCallback((id: string) => {
    if (!id) return;
    setDismissedOperationIDs((cur) => {
      if (cur.has(id)) return cur;
      const next = new Set(cur);
      next.add(id);
      return next;
    });
  }, []);

  useAssistantPage('完整会话', 'Conversation', {
    session_id: sessionId,
    agent: sessionAgentID,
    message_count: messages.length,
    generating: submitting,
  });

  return (
    <main className="flex flex-1 flex-col overflow-hidden">
        <PageHeader
          className="px-6 py-3"
          title={
            <span className="flex min-w-0 items-center gap-2 text-sm font-medium text-zinc-100">
              <span className="truncate">{sessionTitle || tr('会话', 'Session')}</span>
              <AgentBadge agentId={sessionAgentID} size="sm" />
              <span className="text-[11px] font-normal text-zinc-600">#{sessionId}</span>
            </span>
          }
        />

        <div ref={scrollerRef} onScroll={onScrollerScroll} className="flex-1 overflow-y-auto">
          <div className="mx-auto flex w-full max-w-3xl flex-col gap-5 px-6 py-8">
            {loading ? (
              <div className="text-center text-sm text-zinc-500">{tr('加载中…', 'Loading…')}</div>
            ) : messages.length === 0 ? (
              <div className="text-center text-sm text-zinc-500">{tr('这是一个新的会话，发条消息试试。', "This is a new session — try sending a message.")}</div>
            ) : (
              messages.map((m) => (
                <MessageBubble
                  key={m.id}
                  message={m}
                  messages={messages}
                  sessionId={sessionId}
                  onConfirmConfigDraft={isViewer ? undefined : confirmConfigDraft}
                  hideActiveOperations
                />
              ))
            )}
            {submitting && partial && <div className="whitespace-pre-wrap break-words text-sm">{partial}</div>}
            {submitting &&
              (awaitingApproval ? (
                // HLD-021: cloud_bash blocks server-side while it waits for the
                // user's approve/reject, so the turn is still "in flight" — but
                // it isn't thinking, it's waiting on the human. Show that
                // instead of a misleading "Analyzing…" spinner next to the card.
                <div className="flex items-center gap-2 text-[11px] text-zinc-600">
                  <span>{tr('等待你确认…', 'Waiting for your confirmation…')}</span>
                </div>
              ) : (
                renderThinkingIndicator()
              ))}
            {error && (
              <div
                role="alert"
                className="self-center rounded-lg border border-red-500/20 bg-red-500/10 px-3 py-2 text-xs text-red-300"
              >
                {error}
              </div>
            )}
            {visibleActiveOperations.length > 0 && (
              <div className="space-y-2 border-t border-zinc-800/40 pt-3">
                <div className="text-[11px] font-medium text-zinc-500">
                  {tr('进行中任务', 'Active tasks')}
                </div>
                {visibleActiveOperations.map((operation) => (
                  <OperationCard
                    key={operationKey(operation)}
                    operation={operation}
                    onTerminal={markOperationTerminal}
                  />
                ))}
              </div>
            )}
          </div>
        </div>

        <div className="bg-zinc-950/80 px-2 py-4 sm:px-6">
          <div className="og-thread-composer mx-auto w-full max-w-3xl space-y-2">
            {isViewer && (
              <div
                role="status"
                className="rounded-md border border-amber-500/40 bg-amber-500/10 px-3 py-1.5 text-[11px] text-amber-200"
              >
                {tr(
                  '只读账号：可以提问，但 AI 只能调只读工具（不会改任何东西）',
                  'Viewer account: you can ask questions, but the AI only runs read-only tools (no side effects).',
                )}
              </div>
            )}
            <ChatInput
              key={sessionId}
              onSubmit={(p: SubmitPayload) => void send(p.text, p.mentions, { attachments: p.attachments })}
              allowAttachments
              disabled={submitting}
              autoFocus
              placeholder={tr('继续聊…  Shift+Enter 换行', 'Continue the conversation… Shift+Enter for newline')}
              providers={providers}
              contextEnabled={sessionMeta?.runtime_version === 'v3'} contextUsage={meter?.id === sessionId ? meter.usage : sessionMeta?.context_usage}
              selectedModel={selectedModel}
              onModelChange={(model) => void handleSessionModelChange(model)}
              webSearchEnabled={webSearchEnabled}
              onWebSearchToggle={setWebSearchEnabled}
            />
          </div>
        </div>
      </main>
  );
}

function collectActiveOperations(messages: ChatMessage[]): OperationCardData[] {
  const byKey = new Map<string, OperationCardData>();
  for (const message of messages) {
    const fromToolContent = message.role === 'tool' && message.content
      ? operationFromToolResult(message.content)
      : null;
    if (fromToolContent && !isTerminalOperationState(fromToolContent.state)) {
      byKey.set(operationKey(fromToolContent), fromToolContent);
    }
    const direct = message.tool_call ? operationFromToolResult(message.tool_call.result ?? message.tool_call.result_raw) : null;
    if (direct && !isTerminalOperationState(direct.state)) byKey.set(operationKey(direct), direct);
    for (const call of message.tool_calls ?? []) {
      const operation = operationFromToolResult(call.result ?? call.result_raw);
      if (operation && !isTerminalOperationState(operation.state)) byKey.set(operationKey(operation), operation);
    }
  }
  return Array.from(byKey.values());
}

function operationKey(operation: OperationCardData): string {
  return operation.id || operation.legacySessionID || `${operation.kind}:${operation.title}`;
}
