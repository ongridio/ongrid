import { PrivateKeyInput, PublicKeyPanel } from './WebSSHKeyFields';
import { useAssistantPage } from '@/lib/assistantPage';
import { Label, Radio, Input } from '@/components/ui';
import { useDialogs } from '@/components/ui/useDialogs';
import { Hint } from '@/components/ui/Tooltip';
import { Checkbox } from '@/components/ui/Checkbox';
// DeviceShell — full-page WebSSH terminal.
//
// Flow:
//   1. Page mounts → fetch device metadata (hostname for the modal title)
//      and pop the Connect modal with any server-side saved accounts.
//   2. User submits the modal → open WS, send first `open` frame with
//      cols/rows from the freshly-fitted xterm.
//   3. Manager replies with `ready` (SSH up) → terminal becomes interactive.
//      Binary frames are stdout; binary user input is wrapped to stdin.
//   4. `auth_error` / WS close → write a banner and allow reconnect;
//      top-level SSH `exit` → leave the terminal page.
//
// Security:
//   - Manual secrets live only in component state and the ticket request.
//   - Saved credentials are encrypted server-side and never returned to the UI.
//   - onbeforeunload sends a polite `{type:"close"}` so the manager can
//     finalize the audit row without waiting for TCP timeout.

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useNavigate, useParams } from 'react-router-dom';
import {
  ChevronLeft,
  Maximize,
  Minimize,
  KeyRound,
  Plus,
  Power,
  RotateCw,
  Shield,
  ShieldCheck,
  Terminal as TerminalIcon,
  Trash2,
  UserRound,
} from 'lucide-react';
import { Modal } from '@/components/Modal';
import { Button } from '@/components/ui/Button';
import { XTerminal, type XTerminalApi } from '@/components/XTerminal';
import { getEdge, listEdges, type Edge } from '@/api/edges';
import {
  createShellTicket,
  deleteShellCredential,
  generateShellCredential,
  listShellCredentials,
  openShellSocket,
  resetShellKnownHost,
  sendControl,
  type ShellCredential,
  type ShellControlFrameIn,
} from '@/api/webshell';
import { usePermissions } from '@/store/me';
import { useI18n } from '@/i18n/locale';
import { Card, EmptyState, PageHeader } from '@/components/ui';

type ConnectInputs = {
  user: string;
  password: string;
  privateKey?: string;
  passphrase?: string;
  port: number;
  credentialId?: number;
  saveCredential?: boolean;
};

function clearSecrets(inputs: ConnectInputs) {
  inputs.password = '';
  inputs.privateKey = undefined;
  inputs.passphrase = undefined;
}

function loginError(error: { code?: string; message: string }, tr: ReturnType<typeof useI18n>['tr']) {
  switch (error.code) {
    case 'invalid_ec_pem': return tr('无法读取此 EC PEM 私钥。请在本机将 ECDSA 私钥导出为 OpenSSH 格式后重试。', 'Cannot read this EC PEM key. Export the ECDSA private key in OpenSSH format locally and try again.');
    case 'invalid_private_key': return tr('私钥格式无效，请使用 OpenSSH 或 PEM 私钥。', 'Provide a valid OpenSSH or PEM private key.');
    case 'passphrase_required': return tr('此私钥已加密，请输入私钥口令。', 'Enter the passphrase for this encrypted private key.');
    case 'incorrect_passphrase': return tr('私钥口令错误，请重试。', 'Incorrect private key passphrase. Try again.');
    case 'key_busy': return tr('Manager 正在处理其他私钥，请稍后重试。', 'Manager is busy processing keys. Try again shortly.');
    case 'key_work_factor': return tr('此私钥的 bcrypt 轮数超过 256，暂不支持。', 'This key exceeds the limit of 256 bcrypt rounds.');
    case 'private_key_rejected': return tr('服务器拒绝了该用户名或私钥，请核对目标账户的公钥。', 'The server rejected the username or key. Check the authorized public key.');
    case 'credential_exists': return tr('此账户已有保存的凭据，请先检查已保存账户。', 'This login already exists. Check your saved accounts.');
    case 'key_storage_unavailable': return tr('请先为 Manager 配置 ONGRID_SECRET_KEY 或持久化的 JWT 密钥。', 'Configure ONGRID_SECRET_KEY or a persistent JWT secret on Manager first.');
    case 'save_failed': return tr('无法保存 SSH 账户。', 'Could not save the SSH account.');
    default: return error.message;
  }
}

type KeyRetry = Pick<ConnectInputs, 'user' | 'port'>;

type ConnState =
  | { kind: 'idle' }
  | { kind: 'connecting' }
  | { kind: 'open'; recording?: boolean; commandAudit?: boolean }
  | { kind: 'closed'; reason?: string };

// ANSI red wrapper for inline error messages. xterm renders the escape
// sequence so we don't need a separate DOM element for status lines.
function ansiRed(s: string): string {
  return `\x1b[31m${s}\x1b[0m`;
}

function ansiDim(s: string): string {
  return `\x1b[2m${s}\x1b[0m`;
}

export default function DeviceShellPage() {
  const { tr } = useI18n();
  const { canMutate } = usePermissions();
  useAssistantPage('设备终端', 'Device terminal', canMutate ? undefined : { access: 'read_only' });
  // viewer is read-only. Short-circuit before any WS setup
  // happens — backend rejects too (skill execute / shell open both
  // require non-viewer), but stopping at the page boundary keeps the
  // user from staring at a half-loaded terminal that 403s on connect.
  if (!canMutate) {
    return (
      <main className="anim-fade flex flex-1 flex-col overflow-hidden p-6">
        <PageHeader title={tr('终端', 'Terminal')} subtitle={tr('WebSSH — admin / user only', 'WebSSH — admin / user only')} />
        <Card className="p-6">
          <EmptyState
            icon={Shield}
            title={tr('只读账号不能进入终端', 'Viewer accounts cannot open the terminal')}
            hint={tr('WebSSH 会让你直接登录设备 root shell，只有 admin / user 能打开。', 'WebSSH gives root shell access. Only admin and user roles can open it.')}
          />
        </Card>
      </main>
    );
  }

  return <DeviceShell />;
}

export function DeviceShell() {
  const { confirmAction, dialog } = useDialogs();
  const { tr } = useI18n();
  const { deviceId = '' } = useParams<{ deviceId: string }>();
  const navigate = useNavigate();

  const [edge, setEdge] = useState<Edge | null>(null);
  const [edgeError, setEdgeError] = useState<string | null>(null);
  const [modalOpen, setModalOpen] = useState(true);
  const [retryKey, setRetryKey] = useState<KeyRetry>();
  const [conn, setConn] = useState<ConnState>({ kind: 'idle' });
  const [connectionError, setConnectionError] = useState<string | null>(null);
  const [fullscreen, setFullscreen] = useState(false);
  const [layoutError, setLayoutError] = useState<string | null>(null);
  const workspaceRef = useRef<HTMLElement | null>(null);

  useEffect(() => {
    const syncFullscreen = () => setFullscreen(document.fullscreenElement === workspaceRef.current);
    document.addEventListener('fullscreenchange', syncFullscreen);
    return () => document.removeEventListener('fullscreenchange', syncFullscreen);
  }, []);

  const toggleFullscreen = async () => {
    setLayoutError(null);
    try {
      if (document.fullscreenElement === workspaceRef.current) await document.exitFullscreen();
      else await workspaceRef.current?.requestFullscreen();
    } catch {
      setLayoutError(tr('无法切换全屏，请重试', 'Unable to toggle fullscreen. Please retry.'));
    }
  };

  // Connection dialogs use a body portal, so leave native fullscreen first.
  useEffect(() => {
    if (modalOpen && document.fullscreenElement === workspaceRef.current) {
      void document.exitFullscreen().catch(() => {
        setLayoutError(tr('请先退出全屏再连接', 'Exit fullscreen before connecting.'));
      });
    }
  }, [modalOpen, tr]);

  // The terminal API + ws live on refs — they're side-effectful and
  // outliving any single render is the whole point of this page.
  const termRef = useRef<XTerminalApi | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const attemptRef = useRef(0);
  const shellReadyRef = useRef(false);
  // Latest cols/rows reported by xterm. We need them when sending the
  // first `open` frame (called from a callback that doesn't have direct
  // access to the terminal's geometry).
  const sizeRef = useRef<{ cols: number; rows: number }>({ cols: 80, rows: 24 });
  // Track whether we sent the close frame — onbeforeunload + manual close
  // should never double-fire.
  const closedSentRef = useRef(false);
  const openConnectionRef = useRef<(inputs: ConnectInputs, acceptHostKey?: string) => Promise<void>>(async () => {});

  // Fetch device metadata for the title. The route param is the device_id
  // (Prom label). Manager does not yet expose GET /devices/{id}, so we
  // resolve the hostname by listing edges and matching device_id — matches
  // what Edges.tsx already does in-memory.
  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        // Cheap path: try direct lookup, fall back to list scan. The
        // manager's /edges/{id} expects an edge id, not a device id, so
        // we go straight to list. Limit=1000 mirrors the backend handler.
        const r = await listEdges();
        if (cancelled) return;
        const target = (r.items ?? []).find(
          (e) => String(e.device_id ?? '') === String(deviceId),
        );
        if (target) {
          // Refresh with full detail (host_info has more fields).
          try {
            const detail = await getEdge(target.id);
            if (!cancelled) setEdge(detail);
          } catch {
            if (!cancelled) setEdge(target);
          }
        } else {
          setEdgeError(tr('未找到该设备或设备未上线', 'Device not found or offline'));
        }
      } catch (err) {
        if (!cancelled) setEdgeError((err as Error).message || tr('加载设备信息失败', 'Failed to load device info'));
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [deviceId, tr]);

  const tabTitle = useMemo(() => {
    if (!edge) return `Shell · ${deviceId}`;
    return `Shell · ${edge.name || deviceId}`;
  }, [edge, deviceId]);
  useEffect(() => {
    const prev = document.title;
    document.title = tabTitle;
    return () => {
      document.title = prev;
    };
  }, [tabTitle]);

  const writeBanner = useCallback((line: string) => {
    const t = termRef.current;
    if (!t) return;
    t.write(`\r\n${line}\r\n`);
  }, []);

  // sendCloseOnce guards against the WS-close + beforeunload double path.
  const sendCloseOnce = useCallback(() => {
    const ws = wsRef.current;
    if (!ws) return;
    if (closedSentRef.current) return;
    closedSentRef.current = true;
    try {
      sendControl(ws, { type: 'close' });
    } catch {
      /* WS may already be closing */
    }
  }, []);

  // Tear down the socket. Caller decides whether to also dispose the
  // terminal — usually we keep it so the user can read final output.
  const teardown = useCallback(() => {
    attemptRef.current++;
    shellReadyRef.current = false;
    sendCloseOnce();
    const ws = wsRef.current;
    wsRef.current = null;
    if (ws && ws.readyState <= WebSocket.OPEN) {
      try {
        ws.close(1000, 'client');
      } catch {
        /* noop */
      }
    }
  }, [sendCloseOnce]);

  const closeTerminalPage = useCallback(() => {
    teardown();
    window.close();
    if (!window.closed) navigate('/devices', { replace: true });
  }, [navigate, teardown]);

  // beforeunload: best-effort polite close. We can't await the close
  // frame; gorilla writes it on the next read tick.
  useEffect(() => {
    const onUnload = () => {
      sendCloseOnce();
      const ws = wsRef.current;
      if (ws && ws.readyState === WebSocket.OPEN) {
        try {
          ws.close(1000, 'unload');
        } catch {
          /* noop */
        }
      }
    };
    window.addEventListener('beforeunload', onUnload);
    return () => {
      window.removeEventListener('beforeunload', onUnload);
      // Invalidate pending tickets and host confirmations on navigation.
      teardown();
    };
  }, [deviceId, sendCloseOnce, teardown]);

  // openConnection: wire WS handshake to the open frame. Called from the
  // modal Connect button.
  const openConnection = useCallback(
    async (inputs: ConnectInputs, acceptHostKey = '') => {
      // Tear down any previous socket (e.g. user hit "重连").
      teardown();
      const attempt = attemptRef.current;
      closedSentRef.current = false;

      setConn({ kind: 'connecting' });
      setConnectionError(null);

      let ticket: string;
      try {
        const issued = await createShellTicket(deviceId, inputs.credentialId
          ? { credential_id: inputs.credentialId, accept_host_key: acceptHostKey || undefined }
          : {
            ssh_user: inputs.user,
            ...(inputs.privateKey
              ? { ssh_private_key: inputs.privateKey, ssh_passphrase: inputs.passphrase || undefined }
              : { ssh_pass: inputs.password }),
            ssh_port: inputs.port,
            save_credential: inputs.saveCredential,
            accept_host_key: acceptHostKey || undefined,
          });
        ticket = issued.ticket;
      } catch (err) {
        clearSecrets(inputs);
        if (attempt !== attemptRef.current) return;
        const message = loginError(err as Error, tr) || tr('创建终端连接失败', 'Failed to create terminal connection');
        writeBanner(ansiRed(message));
        setConnectionError(message);
        setConn({ kind: 'closed', reason: 'ticket' });
        setModalOpen(true);
        return;
      }

      if (attempt !== attemptRef.current) {
        clearSecrets(inputs);
        return;
      }
      const ws = openShellSocket(deviceId, ticket);
      wsRef.current = ws;
      const encoder = new TextEncoder();

      ws.onopen = () => {
        if (wsRef.current !== ws) return;
        termRef.current?.fit();
        const { cols, rows } = sizeRef.current;
        sendControl(ws, {
          type: 'open',
          cols,
          rows,
          term: 'xterm-256color',
        });
      };

      ws.onmessage = async (ev) => {
        if (wsRef.current !== ws) return;
        // Binary == stdout/stderr. xterm handles it directly.
        if (ev.data instanceof ArrayBuffer) {
          termRef.current?.write(new Uint8Array(ev.data));
          return;
        }
        if (typeof ev.data !== 'string') return;
        let frame: ShellControlFrameIn | null = null;
        try {
          frame = JSON.parse(ev.data) as ShellControlFrameIn;
        } catch {
          return;
        }
        if (!frame || typeof frame.type !== 'string') return;
        switch (frame.type) {
          case 'ready': {
            clearSecrets(inputs);
            setRetryKey(undefined);
            shellReadyRef.current = true;
            termRef.current?.fit();
            setConn({ kind: 'open', recording: frame.recording });
            writeBanner(ansiDim(tr(`-- SSH 已连接 (${inputs.user}@${edge?.name ?? deviceId}) --`, `-- SSH connected (${inputs.user}@${edge?.name ?? deviceId}) --`)));
            break;
          }
          case 'command_audit':
            setConn(current => current.kind === 'open' ? { ...current, commandAudit: frame.enabled } : current);
            break;
          case 'credential_save_error':
            writeBanner(ansiRed(tr(
              `SSH 已连接，但保存账户失败：${loginError(frame, tr)}`,
              `SSH connected, but saving the account failed: ${loginError(frame, tr)}`,
            )));
            break;
          case 'auth_error': {
            clearSecrets(inputs);
            const message = tr(
              `SSH 认证失败：${loginError(frame, tr) || '用户名或密码错误'}`,
              `SSH auth failed: ${loginError(frame, tr) || 'invalid username or password'}`,
            );
            writeBanner(ansiRed(message));
            setConnectionError(message);
            setConn({ kind: 'closed', reason: 'auth' });
            // Re-open the modal so the user can retry without leaving.
            setModalOpen(true);
            break;
          }
          case 'host_key_unknown': {
            // The socket may close while the asynchronous dialog is open.
            const retryInputs = { ...inputs };
            clearSecrets(inputs);
            const trusted = await confirmAction(tr(
              `首次连接此 SSH 服务。确认信任主机指纹？\n${frame.fingerprint}`,
              `First connection to this SSH service. Trust this host key?\n${frame.fingerprint}`,
            ));
            if (attempt !== attemptRef.current) {
              clearSecrets(retryInputs);
              break;
            }
            if (trusted) {
              teardown();
              void openConnectionRef.current(retryInputs, frame.fingerprint);
            } else {
              clearSecrets(retryInputs);
              setConnectionError(tr('未信任 SSH 主机指纹，连接已取消', 'SSH host key was not trusted; connection cancelled'));
              setConn({ kind: 'closed', reason: 'host-key' });
              setModalOpen(true);
            }
            break;
          }
          case 'host_key_changed': {
            clearSecrets(inputs);
            const message = tr(
              `SSH 主机指纹已变化，已阻止连接。原指纹：${frame.expected}，当前：${frame.fingerprint}`,
              `SSH host key changed; connection blocked. Expected: ${frame.expected}, actual: ${frame.fingerprint}`,
            );
            writeBanner(ansiRed(message));
            setConnectionError(message);
            setConn({ kind: 'closed', reason: 'host-key' });
            setModalOpen(true);
            break;
          }
          case 'exit':
            clearSecrets(inputs);
            closeTerminalPage();
            break;
        }
      };

      ws.onerror = () => {
        if (wsRef.current !== ws) return;
        const message = tr('WebSocket 连接错误', 'WebSocket connection error');
        writeBanner(ansiRed(message));
        setConnectionError(message);
      };

      ws.onclose = (ev) => {
        clearSecrets(inputs);
        if (wsRef.current !== ws) return;
        const tunnelDropped = shellReadyRef.current && ev.code === 1011;
        shellReadyRef.current = false;
        if (!closedSentRef.current && (ev.code === 1006 || tunnelDropped)) {
          const message = tr('连接异常断开', 'Connection dropped unexpectedly');
          writeBanner(ansiRed(message));
          setConnectionError(message);
          setModalOpen(true);
        } else if (ev.code !== 1000 && ev.code !== 1005) {
          writeBanner(
            ansiDim(tr(
              `-- 连接关闭 (code=${ev.code}${ev.reason ? `, ${ev.reason}` : ''}) --`,
              `-- Connection closed (code=${ev.code}${ev.reason ? `, ${ev.reason}` : ''}) --`,
            )),
          );
        }
        setConn((s) => (s.kind === 'closed' ? s : { kind: 'closed' }));
        wsRef.current = null;
      };

      // Wire xterm.onData to ws.send via the upper-scope ref. Set up here
      // so each new socket gets a fresh closure with its own encoder.
      pumpRef.current = (data: string) => {
        if (ws.readyState !== WebSocket.OPEN) return;
        ws.send(encoder.encode(data));
      };
    },
    [closeTerminalPage, confirmAction, deviceId, edge, teardown, tr, writeBanner],
  );
  openConnectionRef.current = openConnection;

  // Wire xterm onData → ws via a ref-based pump so we don't have to
  // re-mount the terminal when the socket changes (reconnect).
  const pumpRef = useRef<(data: string) => void>(() => {});

  const onTermData = useCallback((data: string) => {
    pumpRef.current(data);
  }, []);

  const onTermResize = useCallback((cols: number, rows: number) => {
    sizeRef.current = { cols, rows };
    const ws = wsRef.current;
    if (shellReadyRef.current && ws && ws.readyState === WebSocket.OPEN) {
      sendControl(ws, { type: 'resize', cols, rows });
    }
  }, []);

  const attachTerm = useCallback((api: XTerminalApi) => {
    termRef.current = api;
  }, []);

  // Closing the form unmounts its local credential fields.
  const handleConnect = useCallback(
    (inputs: ConnectInputs) => {
      setRetryKey(inputs.privateKey ? { user: inputs.user, port: inputs.port } : undefined);
      setModalOpen(false);
      void openConnection(inputs);
    },
    [openConnection],
  );

  const handleReconnect = useCallback(() => {
    teardown();
    setConn({ kind: 'idle' });
    setConnectionError(null);
    setRetryKey(undefined);
    setModalOpen(true);
  }, [teardown]);

  const statusLabel = useMemo(() => {
    switch (conn.kind) {
      case 'idle':
        return tr('未连接', 'Disconnected');
      case 'connecting':
        return tr('连接中…', 'Connecting…');
      case 'open':
        return tr('已连接', 'Connected');
      case 'closed':
        return tr('已断开', 'Closed');
    }
  }, [conn, tr]);

  const hostname =
    extractHostname(edge?.host_info) || edge?.name || deviceId || tr('设备', 'device');

  useAssistantPage('设备终端', 'Device terminal', {
    device_id: deviceId,
    connection: conn.kind,
  });

  return (
    <>{dialog}<main ref={workspaceRef} className="flex min-h-0 min-w-0 flex-1 flex-col gap-4 overflow-hidden bg-bg p-3 sm:p-6">
      <header className="flex shrink-0 flex-wrap items-center justify-between gap-3">
        <div className="flex min-w-0 max-w-full items-center gap-2 text-xs text-zinc-300">
          <TerminalIcon size={14} className="text-zinc-500" />
          <span className="truncate font-medium text-zinc-100">{hostname}</span>
          <span className="text-zinc-600">·</span>
          <span
            className={
              conn.kind === 'open'
                ? 'text-emerald-400'
                : conn.kind === 'connecting'
                  ? 'text-amber-300'
                  : 'text-zinc-500'
            }
          >
            {statusLabel}
          </span>
          {conn.kind === 'open' && (conn.recording || conn.commandAudit) && (
            <span className="inline-flex max-w-full flex-wrap items-center gap-x-1 text-text-muted">
              <span className="size-1.5 rounded-full bg-rose-500" aria-hidden="true" />
              {conn.recording && <span>{tr('已开启输出录制', 'Output recording enabled')}</span>}
              {conn.recording && conn.commandAudit && <span aria-hidden="true">·</span>}
              {conn.commandAudit && <span>{tr('已启用命令审计', 'Command audit enabled')}</span>}
            </span>
          )}
          {edgeError && (
            <span className="ml-2 text-red-400">· {edgeError}</span>
          )}
        </div>
        <div className="flex items-center gap-1.5">
          <Button
            variant="ghost"
            onClick={handleReconnect}
            aria-label={tr('重新连接', 'Reconnect')}
          >
            <RotateCw size={12} />
            {tr('重连', 'Reconnect')}
          </Button>
          <Button
            variant="ghost"
            disabled={!fullscreen && conn.kind !== 'open'}
            onClick={() => void toggleFullscreen()}
            aria-label={fullscreen ? tr('退出全屏', 'Exit fullscreen') : tr('全屏', 'Fullscreen')}
          >
            {fullscreen ? <Minimize size={14} /> : <Maximize size={14} />}
            {fullscreen ? tr('退出全屏', 'Exit fullscreen') : tr('全屏', 'Fullscreen')}
          </Button>
          <Button
            variant="ghost"
            onClick={closeTerminalPage}
            aria-label={tr('关闭终端', 'Close terminal')}
          >
            <Power size={12} />
            {tr('关闭', 'Close')}
          </Button>
        </div>
      </header>

      {layoutError && <p role="alert" className="shrink-0 text-xs text-red-500">{layoutError}</p>}
      <div className="min-h-0 min-w-0 flex-1 overflow-hidden rounded-lg border border-border bg-zinc-950 px-3.5 py-3">
        <XTerminal
          onData={onTermData}
          onResize={onTermResize}
          attachRef={attachTerm}
        />
      </div>

      <ConnectModal
        open={modalOpen}
        retryKey={retryKey}
        deviceId={deviceId}
        title={tr(`连接到 ${hostname}`, `Connect to ${hostname}`)}
        connectionError={connectionError}
        onCancel={() => {
          // If we never connected, leave the page; otherwise just hide
          // the modal (terminal is still useful for reading prior output).
          if (conn.kind === 'idle' || conn.kind === 'closed') {
            navigate('/devices');
          } else {
            setModalOpen(false);
          }
        }}
        onSubmit={handleConnect}
      />
    </main></>
  );
}

type ConnectProps = {
  open: boolean;
  retryKey?: KeyRetry;
  deviceId: string;
  title: string;
  connectionError?: string | null;
  onSubmit(inputs: ConnectInputs): void;
  onCancel(): void;
};

type LoginMethod = 'password' | 'generate' | 'import';

// Drop all form state (including file reads) on close or device change.
export function ConnectModal(props: ConnectProps) {
  return props.open ? <ConnectForm key={props.deviceId} {...props} /> : null;
}

function ConnectForm({ deviceId, title, connectionError, onSubmit, onCancel, retryKey }: ConnectProps) {
  const { confirmAction, dialog } = useDialogs();
  const { tr } = useI18n();
  const [user, setUser] = useState(retryKey?.user ?? 'root');
  const [password, setPassword] = useState('');
  const [method, setMethod] = useState<LoginMethod>(retryKey ? 'import' : 'password');
  const [privateKey, setPrivateKey] = useState('');
  const [passphrase, setPassphrase] = useState('');
  const [port, setPort] = useState(String(retryKey?.port ?? 22));
  const [err, setErr] = useState<string | null>(connectionError ?? null);
  const [credentials, setCredentials] = useState<ShellCredential[]>([]);
  const [selected, setSelected] = useState<string | null>(null);
  const [saveCredential, setSaveCredential] = useState(false);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let cancelled = false;
    void listShellCredentials(deviceId)
      .then((result) => {
        if (cancelled) return;
        const items = result.items ?? [];
        setCredentials(items);
        setSelected(items[0] && !(retryKey && connectionError) ? String(items[0].id) : 'new');
      })
      .catch((cause) => {
        if (cancelled) return;
        setCredentials([]);
        setSelected('new');
        setErr((cause as Error).message);
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [deviceId, retryKey, connectionError]);

  const generating = selected === 'new' && method === 'generate';
  const account = credentials.find((item) => String(item.id) === selected);
  const changeMethod = (next: LoginMethod) => {
    setMethod(next);
    setPassword('');
    setPrivateKey('');
    setPassphrase('');
    setSaveCredential(false);
    setErr(null);
  };

  const submit = async () => {
    if (busy || loading || !selected) return;
    if (selected !== 'new') {
      if (!account) {
        setErr(tr('保存的凭据不存在，请刷新后重试', 'Saved credential no longer exists; refresh and retry'));
        return;
      }
      onSubmit({ user: account.ssh_user, password: '', port: account.ssh_port, credentialId: account.id });
      return;
    }
    const u = user.trim();
    if (!u) {
      setErr(tr('请输入 OS 用户名', 'Please enter the OS username'));
      return;
    }
    if (method === 'password' && !password) {
      setErr(tr('请输入密码', 'Please enter the password'));
      return;
    }
    if (method === 'import' && !privateKey) {
      setErr(tr('请选择文件或粘贴 SSH 私钥。', 'Choose a file or paste an SSH private key.'));
      return;
    }
    const p = Number(port || '22');
    if (!Number.isFinite(p) || p < 1 || p > 65535) {
      setErr(tr('端口必须在 1-65535 之间', 'Port must be between 1 and 65535'));
      return;
    }
    if (generating) {
      setBusy(true);
      setErr(null);
      try {
        const created = await generateShellCredential(deviceId, u, p);
        setCredentials([created, ...credentials]);
        setSelected(String(created.id));
      } catch (cause) {
        setErr(loginError(cause as Error, tr));
      } finally {
        setBusy(false);
      }
      return;
    }
    onSubmit({
      user: u, password, port: p, saveCredential,
      ...(method === 'import' ? { privateKey, passphrase } : {}),
    });
  };

  const removeCredential = async (credential: ShellCredential) => {
    const target = `${credential.ssh_user} · ${credential.ssh_port}`;
    const message = credential.auth_type === 'private_key'
      ? tr(`删除 ${target} 的私钥？请另行从目标机移除对应公钥。`, `Delete the private key for ${target}? Remove the matching public key from the host separately.`)
      : tr(`删除密码账户“${target}”？`, `Delete password account “${target}”?`);
    if (!(await confirmAction(message))) return;
    setBusy(true);
    try {
      await deleteShellCredential(deviceId, credential.id);
      const next = credentials.filter((item) => item.id !== credential.id);
      setCredentials(next);
      setSelected(next[0] ? String(next[0].id) : 'new');
    } catch (cause) {
      setErr((cause as Error).message);
    } finally {
      setBusy(false);
    }
  };

  const resetKnownHost = async (sshPort: number) => {
    if (!(await confirmAction(tr(`重置端口 ${sshPort} 的主机指纹信任？`, `Reset trusted host key for port ${sshPort}?`)))) return;
    setBusy(true);
    try {
      await resetShellKnownHost(deviceId, sshPort);
    } catch (cause) {
      setErr((cause as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <>{dialog}<Modal
      open
      onClose={onCancel}
      title={title}
      size="md"
      footer={
        <>
          <Button variant="ghost" onClick={onCancel}>
            {tr('取消', 'Cancel')}
          </Button>
          <Button variant="primary" onClick={() => void submit()} disabled={busy || loading || !selected}>
            {busy ? tr('处理中…', 'Working…') : generating ? tr('生成并保存密钥', 'Generate and save key') : tr('连接', 'Connect')}
          </Button>
        </>
      }
    >
      <div className="space-y-3">
        {loading && (
          <div className="py-8 text-center text-xs text-zinc-500">
            {tr('正在加载已保存账户…', 'Loading saved accounts…')}
          </div>
        )}

        {!loading && selected !== 'new' && (
          <>
            <div className="flex items-center gap-2 text-[11px] font-medium text-zinc-500">
              <KeyRound size={13} />
              {tr('已保存账户', 'Saved accounts')}
            </div>
            <div role="radiogroup" aria-label={tr('已保存账户', 'Saved accounts')} className="space-y-2">
              {credentials.map((credential) => {
                const checked = selected === String(credential.id);
                return (
                  <div
                    key={credential.id}
                    className={`flex items-center rounded-lg border transition-colors ${checked ? 'border-indigo-500/50 bg-indigo-500/10' : 'border-zinc-800 bg-zinc-950 hover:border-zinc-700'}`}
                  >
                    <Label className="flex min-w-0 flex-1 cursor-pointer items-center gap-3 px-3 py-2.5">
                      <Radio
                        name="webssh-account"
                        value={credential.id}
                        checked={checked}
                        onChange={() => setSelected(String(credential.id))}
                        className="h-3.5 w-3.5"
                      />
                      <UserRound size={16} className="shrink-0 text-zinc-500" />
                      <span className="min-w-0 flex-1">
                        <span className="flex items-center gap-2 text-xs font-medium text-zinc-100">
                          <span className="truncate">{credential.ssh_user}</span>
                          <span className="shrink-0 text-[11px] text-zinc-400">
                            {credential.auth_type === 'private_key' ? tr('私钥', 'Private key') : tr('密码', 'Password')}
                          </span>
                        </span>
                        <span className="mt-0.5 block text-[11px] text-zinc-500">127.0.0.1 · {tr('端口', 'Port')} {credential.ssh_port}</span>
                      </span>
                    </Label>
                    <div className="flex items-center gap-0.5 pr-2">
                      <Hint content={tr('重置主机信任', 'Reset host trust')}><Button variant="subtle" size="sm"
                        type="button"
                        onClick={() => void resetKnownHost(credential.ssh_port)}
                        disabled={busy}
                        aria-label={tr(`重置 ${credential.ssh_user} 的主机信任`, `Reset host trust for ${credential.ssh_user}`)}

                        className="p-1.5"
                      >
                        <ShieldCheck size={14} />
                      </Button></Hint>
                      <Hint content={tr('删除账户', 'Delete account')}><Button variant="plain" size="sm"
                        type="button"
                        onClick={() => void removeCredential(credential)}
                        disabled={busy}
                        aria-label={tr(`删除 ${credential.ssh_user}`, `Delete ${credential.ssh_user}`)}

                        className="p-1.5 text-zinc-500 hover:bg-red-500/10 hover:text-red-400"
                      >
                        <Trash2 size={14} />
                      </Button></Hint>
                    </div>
                  </div>
                );
              })}
            </div>
            {account?.public_key && (
              <PublicKeyPanel key={account.id} publicKey={account.public_key} user={account.ssh_user} />
            )}
            <Button variant="outline" size="sm"
              type="button"
              disabled={busy}
              onClick={() => {
                setSelected('new');
                setUser('root');
                setPort('22');
                changeMethod('password');
              }}
              className="flex w-full items-center justify-center gap-1.5 px-3 py-2.5 font-medium transition-colors"
            >
              <Plus size={14} />
              {tr('新增账户', 'Add account')}
            </Button>
          </>
        )}

        {!loading && selected === 'new' && (
          <>
            {credentials.length > 0 && (
              <Button variant="subtle" size="sm"
                type="button"
                disabled={busy}
                onClick={() => {
                  setSelected(String(credentials[0].id));
                  changeMethod('password');
                }}
                className="flex items-center gap-1"
              >
                <ChevronLeft size={13} />
                {tr('返回已保存账户', 'Back to saved accounts')}
              </Button>
            )}
            <div className="flex items-center gap-2 text-[11px] font-medium text-zinc-500">
              <Plus size={13} />
              {tr('新增账户', 'Add account')}
            </div>
            <div className="grid grid-cols-[minmax(0,1fr)_96px] gap-3">
              <div>
                <Label htmlFor="webssh-user" className="mb-1 block text-[11px] text-zinc-500">
                  {tr('OS 用户', 'OS user')}
                </Label>
                <Input
                  id="webssh-user"
                  disabled={busy}
                  maxLength={64}
                  autoFocus
                  autoComplete="off"
                  value={user}
                  onChange={(e) => setUser(e.target.value)}
                  className="w-full"
                />
              </div>
              <div>
                <Label htmlFor="webssh-port" className="mb-1 block text-[11px] text-zinc-500">
                  {tr('SSH 端口', 'SSH port')}
                </Label>
                <Input
                  id="webssh-port"
                  disabled={busy}
                  inputMode="numeric"
                  value={port}
                  onChange={(e) => setPort(e.target.value.replace(/[^0-9]/g, ''))}
                  placeholder="22"
                  className="w-full"
                />
              </div>
            </div>
            <div role="radiogroup" aria-label={tr('登录方式', 'Login method')} className="flex flex-wrap items-center gap-x-4 gap-y-2">
              {([
                ['password', tr('密码登录', 'Password')],
                ['generate', tr('生成密钥', 'Generate key')],
                ['import', tr('导入私钥', 'Import key')],
              ] as const).map(([value, label]) => (
                <Label key={value} className="flex cursor-pointer items-center gap-1.5 text-xs text-zinc-300">
                  <Radio name="webssh-method" value={value} checked={method === value} disabled={busy} onChange={() => changeMethod(value)} />
                  {label}
                </Label>
              ))}
            </div>
            {generating ? (
              <p className="text-xs leading-5 text-zinc-400">
                {tr('Manager 将为此设备账户生成专用 Ed25519 密钥，加密保存私钥。请将生成的公钥添加到目标机后再连接。',
                  'Manager will generate a dedicated Ed25519 key for this account and store the private key encrypted. Add the public key to the host before connecting.')}
              </p>
            ) : (
              <>
                {method === 'import' && (
                  <PrivateKeyInput onChange={(value) => { setPrivateKey(value); setPassphrase(''); }} onError={setErr} />
                )}
                <div>
                  <Label htmlFor="webssh-pass" className="mb-1 block text-xs text-zinc-400">
                    {method === 'password' ? tr('密码', 'Password') : tr('私钥口令（可选）', 'Passphrase (optional)')}
                  </Label>
                  <Input
                    key={method}
                    id="webssh-pass"
                    type="password"
                    autoComplete={method === 'password' ? 'current-password' : 'off'}
                    value={method === 'password' ? password : passphrase}
                    onChange={(e) => method === 'password' ? setPassword(e.target.value) : setPassphrase(e.target.value)}
                    className="w-full"
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') void submit();
                    }}
                  />
                </div>
                <Label className="flex cursor-pointer items-center gap-2 text-xs text-zinc-300">
                  <Checkbox
                    checked={saveCredential}
                    onCheckedChange={setSaveCredential}
                    className="h-3.5 w-3.5 shrink-0"
                  />
                  {method === 'password' ? tr('保存此账户，下次可直接登录', 'Save this account for one-click login next time')
                    : tr('登录成功后加密保存已解锁的私钥，不保存口令', 'Encrypt and save the unlocked key after login. Discard the passphrase.')}
                </Label>
              </>
            )}
            <p className="text-[11px] leading-4 text-zinc-600">
              {tr('连接目标固定为设备本机 127.0.0.1，可使用任意有效 SSH 端口。', 'Connections target device loopback 127.0.0.1 and may use any valid SSH port.')}
            </p>
          </>
        )}
        {err && (
          <div
            role="alert"
            className="rounded-lg border border-red-500/20 bg-red-500/10 px-3 py-2 text-xs text-red-300"
          >
            {err}
          </div>
        )}
        {!loading && selected !== 'new' && (
          <p className="text-[11px] leading-4 text-zinc-600">
            {tr('Manager 加密保存密码和私钥，仅供你的 Ongrid 账号连接当前设备。', 'Manager encrypts saved passwords and private keys. Only your Ongrid account can use them on this device.')}
          </p>
        )}
      </div>
    </Modal></>
  );
}

// extractHostname is a slimmed-down copy of the helper in Edges.tsx; we
// duplicate rather than refactor because the field shape isn't fixed
// across edge versions and inlining keeps the dependency graph simple.
function extractHostname(hostInfo: Edge['host_info']): string | null {
  if (!hostInfo) return null;
  const obj =
    typeof hostInfo === 'string' ? safeParse(hostInfo) : hostInfo;
  if (!obj || typeof obj !== 'object') return null;
  const candidates = [
    (obj as Record<string, unknown>).hostname,
    (obj as Record<string, unknown>).hostName,
    (obj as Record<string, unknown>).nodename,
    (obj as Record<string, unknown>).host,
  ];
  for (const c of candidates) {
    if (typeof c === 'string' && c.trim()) {
      const v = c.trim();
      return v.includes(':') ? v.split(':')[0] || v : v;
    }
  }
  return null;
}

function safeParse(s: string): Record<string, unknown> | null {
  try {
    const v = JSON.parse(s) as unknown;
    return v && typeof v === 'object' ? (v as Record<string, unknown>) : null;
  } catch {
    return null;
  }
}
