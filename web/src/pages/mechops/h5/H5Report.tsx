// 现场报修 —— T-26。
//
// 目标是「30 秒报完」：进页面到提交只允许两次交互 —— 选一个故障类型、点提交。
// 描述是可选的（现场戴手套，打字慢），后端也只要求"类型或描述"至少一个。
//
// 第一屏先做预检：同组设备 24h 内已有在途单就顶在最上面。重复报修是现场最
// 常见的浪费 —— 两个人各报一次，调度要花时间合并，而他们本来都在设备旁边。

import { useEffect, useRef, useState } from 'react';
import type { ChangeEvent } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { AlertTriangle, ArrowLeft, Camera, CheckCircle2, Mic, X } from 'lucide-react';
import {
  H5ApiError,
  H5_FAULT_TYPES,
  isDeviceUnbound,
  previewH5Report,
  submitH5Report,
} from '@/api/h5';
import type { H5FaultType, H5OrderBrief, H5ReportInput, H5ReportPhoto } from '@/api/h5';
import { tr } from '@/i18n/locale';
import {
  enqueueReport,
  isQueueEncryptionDegraded,
  loadQueue,
  loadSyncConflicts,
  newClientOpId,
  removeSyncConflict,
} from '@/lib/offlineQueue';
import type { QueuedReport, SyncConflict } from '@/lib/offlineQueue';
import { flushReportQueue } from './h5OfflineSync';
import { orderDuplicateDetail } from '../_shared';

/**
 * offlineReportPayload 把队列里的一条离线报修变成 POST /h5/reports 的请求体。
 *
 * 与在线首提唯一的差别：带上 `client_reported_at`（= 入队时刻，FR-804「补传按原
 * 时间戳」）。不带它，一张 6 小时前在隧道里报的单会被记成"刚报的"，而
 * fault_started_at 是 MTTR / downtime_minutes 的分子起点 —— MTTR 会被系统性低估。
 *
 * `queued_at` 缺失或损坏（早期队列、手改过的 localStorage）时**整个字段不传**：
 * 服务端退回 now（与不传时同一行为），而 `new Date(undefined).toISOString()` 会抛
 * RangeError —— 那个异常会被 flushReports 判成"不可重试"，整条队列就此卡死。
 */
export function offlineReportPayload(item: QueuedReport): H5ReportInput {
  const at = new Date(item.queued_at);
  return {
    resource_code: item.resource_code,
    fault_type: item.fault_type as H5FaultType,
    description: item.description,
    client_op_id: item.client_op_id,
    ...(item.photos && item.photos.length > 0 ? { photos: item.photos } : {}),
    ...(Number.isFinite(at.getTime()) ? { client_reported_at: at.toISOString() } : {}),
  };
}

/** FR-802 一键报修照片：最多 3 张，单张 data URL 上限与服务端一致。 */
export const MAX_REPORT_PHOTOS = 3;
const MAX_PHOTO_DATA_URL = 1_500_000;

/**
 * compressImageToDataURL 把现场拍的原始大图（手机常见 3–8MB）压到长边 ≤1280px 的
 * JPEG data URL，保证离线队列（localStorage+AES-GCM）和服务端 attachments_json
 * 都放得下。压缩失败时退回原图 data URL，由大小上限兜底。
 */
export async function compressImageToDataURL(file: File, maxEdge = 1280, quality = 0.72): Promise<string> {
  const raw = await new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result || ''));
    reader.onerror = () => reject(new Error('photo read failed'));
    reader.readAsDataURL(file);
  });
  if (typeof document === 'undefined') return raw;
  try {
    const img = await new Promise<HTMLImageElement>((resolve, reject) => {
      const el = new Image();
      el.onload = () => resolve(el);
      el.onerror = () => reject(new Error('photo decode failed'));
      el.src = raw;
    });
    const w0 = img.width || 1;
    const h0 = img.height || 1;
    const scale = Math.min(1, maxEdge / Math.max(w0, h0));
    const w = Math.max(1, Math.round(w0 * scale));
    const h = Math.max(1, Math.round(h0 * scale));
    const canvas = document.createElement('canvas');
    canvas.width = w;
    canvas.height = h;
    const ctx = canvas.getContext('2d');
    if (!ctx) return raw;
    ctx.drawImage(img, 0, 0, w, h);
    return canvas.toDataURL('image/jpeg', quality);
  } catch {
    return raw;
  }
}

/** Web Speech API 的最小类型（TS DOM lib 未内置 webkitSpeechRecognition）。 */
type SpeechRecognitionLike = {
  lang: string;
  interimResults: boolean;
  maxAlternatives: number;
  onresult: ((ev: { results?: ArrayLike<ArrayLike<{ transcript?: string }>> }) => void) | null;
  onerror: (() => void) | null;
  onend: (() => void) | null;
  start: () => void;
  stop: () => void;
};
function getSpeechRecognition(): (new () => SpeechRecognitionLike) | null {
  if (typeof window === 'undefined') return null;
  const w = window as unknown as {
    SpeechRecognition?: new () => SpeechRecognitionLike;
    webkitSpeechRecognition?: new () => SpeechRecognitionLike;
  };
  return w.SpeechRecognition ?? w.webkitSpeechRecognition ?? null;
}

type Phase = 'loading' | 'form' | 'submitting' | 'done' | 'queued' | 'error';

const STATUS_LABELS: Record<string, [string, string]> = {
  pending: ['待派', 'Pending'],
  assigned: ['已派', 'Assigned'],
  processing: ['处理中', 'Processing'],
  escalated: ['已升级', 'Escalated'],
  resolved: ['已修复', 'Resolved'],
  closed: ['已关闭', 'Closed'],
  cancelled: ['已取消', 'Cancelled'],
};

export default function H5Report() {
  const { code = '' } = useParams();
  const navigate = useNavigate();
  const [phase, setPhase] = useState<Phase>('loading');
  const [deviceName, setDeviceName] = useState('');
  const [existing, setExisting] = useState<H5OrderBrief[]>([]);
  // r44 / W-6：H5 只摆**最新 5 条** + 总数（现场在手机上看，29 条会盖住整个表单）。
  // `existingTotal` 是"一共多少张"——预览给的是数组长度，409 的 details 给的是
  // `related_count`（可能大于我们拿到的 10 条）。
  const [existingTotal, setExistingTotal] = useState(0);
  // R-07: when this device group already has open orders, the technician must
  // explicitly confirm this is a new fault before a second order can be filed.
  const [confirmedNew, setConfirmedNew] = useState(false);
  const [faultType, setFaultType] = useState<H5FaultType | ''>('');
  const [description, setDescription] = useState('');
  const [photos, setPhotos] = useState<H5ReportPhoto[]>([]);
  const [photoBusy, setPhotoBusy] = useState(false);
  const [listening, setListening] = useState(false);
  const fileRef = useRef<HTMLInputElement | null>(null);
  const recRef = useRef<SpeechRecognitionLike | null>(null);
  const speechCtor = getSpeechRecognition();
  const [orderNo, setOrderNo] = useState('');
  const [message, setMessage] = useState('');
  // 同一张报修的重试必须复用同一个幂等键：换一个键重试，后端就会当成
  // 第二张单。
  const opIdRef = useRef<string>(newClientOpId());
  const [pendingCount, setPendingCount] = useState(0);
  const [flushRejected, setFlushRejected] = useState(0);
  const [conflicts, setConflicts] = useState<SyncConflict[]>([]);
  const [encryptionDegraded, setEncryptionDegraded] = useState(false);

  // 补传：进页面先试一次，之后每次恢复联网再试。失败不弹错——现场看的是
  // "还有几条在队列里"，不是错误码。
  // DT-C2-06：优先走 /h5/sync 批量端点（results[] 能区分冲突/拒绝），批量
  // 端点不可用时 h5OfflineSync 内部自动降级为逐条补传（保留原时间戳与幂等键）。
  useEffect(() => {
    let alive = true;
    const refreshConflicts = () =>
      loadSyncConflicts()
        .then((list) => {
          if (alive) setConflicts(list);
        })
        .catch(() => undefined);
    const flush = () => {
      void flushReportQueue().then((out) => {
        if (!alive) return;
        setPendingCount(out.remaining);
        setEncryptionDegraded(isQueueEncryptionDegraded());
        if (out.rejected > 0) setFlushRejected((prev) => prev + out.rejected);
        void refreshConflicts();
      });
    };
    void loadQueue()
      .then((q) => {
        if (alive) setPendingCount(q.length);
      })
      .catch(() => undefined);
    void refreshConflicts();
    flush();
    window.addEventListener('online', flush);
    return () => {
      alive = false;
      window.removeEventListener('online', flush);
    };
  }, []);

  const confirmConflict = async (key: string) => {
    await removeSyncConflict(key);
    setConflicts(await loadSyncConflicts());
  };

  useEffect(() => {
    let alive = true;
    previewH5Report(code)
      .then((p) => {
        if (!alive) return;
        setDeviceName(p.device_name);
        setExisting(p.existing_orders ?? []);
        setExistingTotal((p.existing_orders ?? []).length);
        setConfirmedNew(false);
        setPhase('form');
      })
      .catch((err: unknown) => {
        if (!alive) return;
        setPhase('error');
        if (isDeviceUnbound(err)) {
          setMessage(tr('这台设备不在你的范围内，请联系调度确认归属。', 'This device is outside your scope. Ask the dispatcher to confirm ownership.'));
        } else if (err instanceof H5ApiError && err.status === 401) {
          setMessage(tr('登录已过期，请在企业微信中重新打开本页。', 'Session expired. Reopen this page inside WeCom.'));
        } else {
          setMessage(err instanceof Error ? err.message : String(err));
        }
      });
    return () => {
      alive = false;
    };
  }, [code]);

  const canSubmit = faultType !== '' || description.trim() !== '';

  // FR-802 拍照：选图/拍照后压缩为 data URL（≤3 张），随报修（在线）或离线队列
  // （密文）一并提交；补传时经 /h5/sync 进入工单 attachments_json。
  const onPickPhotos = async (e: ChangeEvent<HTMLInputElement>) => {
    const picked = Array.from(e.target.files ?? []).slice(0, Math.max(0, MAX_REPORT_PHOTOS - photos.length));
    e.target.value = '';
    if (picked.length === 0) return;
    setPhotoBusy(true);
    try {
      const added: H5ReportPhoto[] = [];
      for (const file of picked) {
        if (!file.type.startsWith('image/')) continue;
        try {
          const dataUrl = await compressImageToDataURL(file);
          if (dataUrl.length > MAX_PHOTO_DATA_URL) {
            setMessage(tr('照片过大，请重拍或换一张', 'Photo is too large, retake or choose another'));
            continue;
          }
          added.push({ data_url: dataUrl, captured_at: new Date().toISOString() });
        } catch {
          setMessage(tr('照片读取失败，请重试', 'Could not read the photo, please retry'));
        }
      }
      if (added.length > 0) setPhotos((prev) => [...prev, ...added].slice(0, MAX_REPORT_PHOTOS));
    } finally {
      setPhotoBusy(false);
    }
  };

  // FR-802 语音转文字（可选补充）：优先用浏览器 Web Speech API（企微/Chrome 支持时），
  // 识别结果追加到补充说明（仍受 200 字上限约束）；不支持的环境给明确提示，不藏入口。
  const toggleVoice = () => {
    if (!speechCtor) return;
    if (listening) {
      recRef.current?.stop();
      return;
    }
    try {
      const rec = new speechCtor();
      rec.lang = 'zh-CN';
      rec.interimResults = false;
      rec.maxAlternatives = 1;
      rec.onresult = (ev) => {
        const list = ev.results;
        let text = '';
        if (list) {
          for (let i = 0; i < list.length; i += 1) {
            const alt = list[i]?.[0];
            if (alt?.transcript) text += alt.transcript;
          }
        }
        text = text.trim();
        if (text) setDescription((prev) => `${prev}${prev ? ' ' : ''}${text}`.slice(0, 200));
      };
      rec.onerror = () => setListening(false);
      rec.onend = () => {
        setListening(false);
        recRef.current = null;
      };
      recRef.current = rec;
      setListening(true);
      rec.start();
    } catch {
      setListening(false);
    }
  };

  const submit = async () => {
    if (!canSubmit) return;
    if (existing.length > 0 && !confirmedNew) {
      setMessage(tr('该设备已有在途工单：请先核对上方工单，确认是新故障后勾选确认再提交。',
        'Open orders already exist on this device: review them above and tick the confirmation box if this really is a new fault.'));
      return;
    }
    setMessage('');
    setPhase('submitting');
    try {
      const out = await submitH5Report({
        resource_code: code,
        // 只填了描述没选类型时落 other —— 后端也接受，别拦一条真实报修。
        fault_type: (faultType || 'other') as H5FaultType,
        description: description.trim(),
        client_op_id: opIdRef.current,
        ...(photos.length > 0 ? { photos } : {}),
        // r44 / P2-11：只有"现场勾了确认是新故障"才带 force（+ 理由）。
        // 理由进 created 事件 payload，半年后有人问"为什么这台有两张在途单"。
        ...(confirmedNew
          ? { force: true, dedupe_bypass_reason: '现场已核实在途单，确认为新故障' }
          : {}),
      });
      setOrderNo(out.order.order_no);
      setExisting(out.existing_orders ?? []);
      setExistingTotal((out.existing_orders ?? []).length);
      setPhase('done');
    } catch (err: unknown) {
      // 网络层失败（status 0）= 现场没信号：先落队列，别让人在隧道里干等。
      if (err instanceof H5ApiError && err.status === 0) {
        const res = await enqueueReport({
          client_op_id: opIdRef.current,
          resource_code: code,
          fault_type: (faultType || 'other') as H5FaultType,
          description: description.trim(),
          ...(photos.length > 0 ? { photos } : {}),
        });
        if (res.accepted) {
          setPendingCount((await loadQueue()).length);
          setPhase('queued');
          return;
        }
      }
      // r44 / P2-11 ③：命中「同设备同来源类型在途单」→ 把 details 里的在途单
      // 摆到表单上方（复用既有的 h5-existing-orders 区块），回到表单让现场核对后
      // 勾选确认再提。**不是**一行红字了事：现场看不到"是哪张单在途"就只能放弃。
      if (err instanceof H5ApiError && err.status === 409 && err.code === 'mechops.order_duplicate') {
        const detail = orderDuplicateDetail(err);
        if (detail) {
          setExisting(detail.existing_orders ?? []);
          setExistingTotal(detail.related_count ?? (detail.existing_orders ?? []).length);
          setConfirmedNew(false);
          setPhase('form');
          setMessage(tr('该设备已有同类型在途工单：请核对上方在途单，确认是新故障后勾选确认再提交。',
            'An open order of the same type already exists: review it above, then confirm if this really is a new fault.'));
          return;
        }
      }
      setPhase('form');
      setMessage(err instanceof Error ? err.message : String(err));
    }
  };

  if (phase === 'loading') {
    return <p className="py-10 text-center text-sm text-zinc-400">{tr('加载中…', 'Loading…')}</p>;
  }

  if (phase === 'error') {
    return (
      <div className="space-y-3">
        <Link to={`/mechops/h5/devices/${encodeURIComponent(code)}`} className="inline-flex items-center gap-1 text-xs text-zinc-400">
          <ArrowLeft className="h-3.5 w-3.5" aria-hidden />
          {tr('返回设备卡', 'Back to device')}
        </Link>
        <p className="rounded border border-red-500/30 bg-red-500/10 p-4 text-sm text-red-200" role="alert">
          {message}
        </p>
      </div>
    );
  }

  if (phase === 'queued') {
    return (
      <div className="space-y-4">
        <div className="flex items-start gap-2 rounded border border-amber-500/40 bg-amber-500/10 p-4" role="status">
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-300" aria-hidden />
          <div className="space-y-1">
            <p className="text-sm font-medium text-amber-100">{tr('已离线保存，联网后自动提交', 'Saved offline — it will be sent when you are back online')}</p>
            <p className="text-xs text-amber-200/80">
              {tr(`本机还有 ${pendingCount} 条待补传。不要重复提交，同一张单不会建两次。`,
                `${pendingCount} report(s) waiting on this device. Do not resubmit — the same report never creates two orders.`)}
            </p>
          </div>
        </div>
        <Link
          to={`/mechops/h5/devices/${encodeURIComponent(code)}`}
          className="block w-full rounded border border-zinc-700 px-4 py-3 text-center text-sm text-zinc-200"
        >
          {tr('返回设备卡', 'Back to device')}
        </Link>
      </div>
    );
  }

  if (phase === 'done') {
    return (
      <div className="space-y-4">
        <div className="flex items-start gap-2 rounded border border-emerald-500/30 bg-emerald-500/10 p-4">
          <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-300" aria-hidden />
          <div className="space-y-1">
            <p className="text-sm font-medium text-emerald-100">{tr('报修已提交', 'Report submitted')}</p>
            <p className="font-mono text-xs text-emerald-200/80" data-testid="h5-report-order-no">{orderNo}</p>
          </div>
        </div>
        <Link
          to={`/mechops/h5/devices/${encodeURIComponent(code)}`}
          className="block w-full rounded border border-zinc-700 px-4 py-3 text-center text-sm text-zinc-200"
        >
          {tr('返回设备卡', 'Back to device')}
        </Link>
      </div>
    );
  }

  return (
    <div className="space-y-5">
      <Link to={`/mechops/h5/devices/${encodeURIComponent(code)}`} className="inline-flex items-center gap-1 text-xs text-zinc-400">
        <ArrowLeft className="h-3.5 w-3.5" aria-hidden />
        {tr('返回设备卡', 'Back to device')}
      </Link>

      {encryptionDegraded ? (
        <p className="rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-200" role="status" data-testid="h5-queue-degraded">
          {tr('当前浏览器不支持本地加密（crypto.subtle 不可用），离线队列将以未加密方式暂存，请升级或减少离线暂存。',
            'This browser does not support local encryption (crypto.subtle unavailable); the offline queue will be stored unencrypted.')}
        </p>
      ) : null}

      {conflicts.length > 0 ? (
        <div className="space-y-2 rounded border border-red-500/40 bg-red-500/10 p-3" role="alert" data-testid="h5-sync-conflicts">
          <p className="text-xs font-medium text-red-100">
            {tr(`有 ${conflicts.length} 条离线补传已被他人更新，请确认`, `${conflicts.length} offline item(s) were updated by someone else — please confirm`)}
          </p>
          <ul className="space-y-2">
            {conflicts.map((c) => (
              <li key={c.key} className="space-y-1 rounded border border-red-400/30 bg-zinc-900/40 p-2">
                <p className="font-mono text-[11px] text-red-100">
                  {c.kind === 'report' ? tr('报修', 'Report') : tr('巡检', 'Inspection')} · {c.label || c.client_op_id}
                </p>
                {c.reason ? <p className="break-all text-[11px] text-red-200/80">{c.reason}</p> : null}
                <button
                  type="button"
                  className="rounded border border-red-400/50 px-2 py-1 text-[11px] text-red-100"
                  onClick={() => void confirmConflict(c.key)}
                >
                  {tr('已被他人更新，我已知晓（移除）', 'Acknowledged — remove')}
                </button>
              </li>
            ))}
          </ul>
          <p className="text-[11px] text-red-200/70">
            {tr('这些条目已停止自动重试；确认后可重新发起，或联系调度核对最新状态。', 'These items are no longer auto-retried. Re-submit after confirming, or check the latest state with the dispatcher.')}
          </p>
        </div>
      ) : null}

      {flushRejected > 0 ? (
        <div className="space-y-1 rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2" role="status" data-testid="h5-report-rejected">
          <p className="text-xs text-amber-100">
            {tr(`有 ${flushRejected} 条离线报修被服务端拒绝（无权限或格式不再支持），已从本机队列移除`, `${flushRejected} queued report(s) were rejected by the server and removed from this device`)}
          </p>
        </div>
      ) : null}

      <div className="space-y-1">
        <h2 className="text-base font-medium">{tr('报修', 'Report a fault')}</h2>
        {deviceName ? <p className="text-xs text-zinc-400">{deviceName}</p> : null}
      </div>

      {existing.length > 0 ? (
        <div className="space-y-2 rounded border border-amber-500/40 bg-amber-500/10 p-3" data-testid="h5-existing-orders">
          <div className="flex items-center gap-1.5 text-xs font-medium text-amber-200">
            <AlertTriangle className="h-3.5 w-3.5" aria-hidden />
            {/* r44 / W-6：文案用**总数**（`related_count` 可能大于我们拿到的条数），
                列表只摆最新 5 条 —— 手机上 29 条会把整个表单挤到屏幕外。 */}
            {tr(`同组设备已有 ${existingTotal || existing.length} 条在途单`, `${existingTotal || existing.length} open order(s) already exist on this device group`)}
          </div>
          <ul className="space-y-1">
            {existing.slice(0, 5).map((o) => {
              const st = STATUS_LABELS[o.status] ?? [o.status, o.status];
              return (
                <li key={o.id} className="flex items-baseline justify-between gap-2 text-[11px] text-amber-100/90">
                  <span className="truncate font-mono">{o.order_no}</span>
                  <span className="shrink-0">{tr(st[0], st[1])}</span>
                </li>
              );
            })}
          </ul>
          {existing.length > 5 ? (
            <p className="text-[11px] text-amber-200/70">
              {tr(`另有 ${(existingTotal || existing.length) - 5} 条未列出（共 ${existingTotal || existing.length} 条）`,
                `+${(existingTotal || existing.length) - 5} more not listed (${existingTotal || existing.length} in total)`)}
            </p>
          ) : null}
          <p className="text-[11px] leading-relaxed text-amber-200/70">
            {tr('如果是同一件事，可以返回设备卡等调度处理；确实是新故障再提交。',
              'If it is the same issue, wait for the dispatcher; submit only for a new fault.')}
          </p>
          <label className="flex items-start gap-2 rounded border border-amber-500/30 bg-amber-500/5 p-2 text-[11px] text-amber-100">
            <input
              type="checkbox"
              className="mt-0.5"
              checked={confirmedNew}
              onChange={(e) => setConfirmedNew(e.target.checked)}
              aria-label={tr('确认是新故障，仍要单独新建工单', 'Confirm this is a new fault and create a separate order')}
            />
            {tr('已核对以上在途单，确认这是新故障，仍要单独新建工单',
              'I checked the open orders and confirm this is a new fault that needs a separate order')}
          </label>
        </div>
      ) : null}

      <div className="space-y-2">
        <p className="text-xs text-zinc-400">{tr('故障现象', 'What is wrong')}</p>
        <div className="grid grid-cols-2 gap-2">
          {H5_FAULT_TYPES.map((f) => {
            const active = faultType === f.key;
            return (
              <button
                key={f.key}
                type="button"
                aria-pressed={active}
                className={
                  active
                    ? 'rounded border border-emerald-500 bg-emerald-500/15 px-3 py-2.5 text-xs text-emerald-200'
                    : 'rounded border border-zinc-700 px-3 py-2.5 text-xs text-zinc-300'
                }
                onClick={() => setFaultType(f.key)}
              >
                {tr(f.zh, f.en)}
              </button>
            );
          })}
        </div>
      </div>

      <div className="space-y-2">
        <p className="text-xs text-zinc-400">{tr('补充说明（可选）', 'Details (optional)')}</p>
        <textarea
          aria-label={tr('补充说明', 'Details')}
          className="h-20 w-full resize-none rounded border border-zinc-700 bg-zinc-900 px-3 py-2 text-sm text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500 focus:outline-none"
          placeholder={tr('例如：画面全黑，重启无效', 'e.g. screen is black, restart did not help')}
          maxLength={200}
          value={description}
          onChange={(e) => setDescription(e.target.value)}
        />
        {speechCtor ? (
          <button
            type="button"
            onClick={toggleVoice}
            aria-label={tr('语音转文字', 'Voice to text')}
            aria-pressed={listening}
            data-testid="h5-voice-btn"
            className={
              listening
                ? 'inline-flex items-center gap-1 rounded border border-red-500 px-3 py-1.5 text-[11px] text-red-200'
                : 'inline-flex items-center gap-1 rounded border border-zinc-700 px-3 py-1.5 text-[11px] text-zinc-300'
            }
          >
            <Mic className="h-3 w-3" aria-hidden />
            {listening ? tr('正在听…（点击结束）', 'Listening… (tap to stop)') : tr('语音转文字（可选）', 'Voice to text (optional)')}
          </button>
        ) : (
          <p className="text-[11px] text-zinc-500">
            {tr('当前浏览器不支持语音转文字，可手工填写补充说明。', 'Voice input is not supported in this browser; type the details instead.')}
          </p>
        )}
      </div>

      <div className="space-y-2">
        <p className="text-xs text-zinc-400">{tr('现场照片（可选，最多 3 张）', 'Photos (optional, up to 3)')}</p>
        <input
          ref={fileRef}
          type="file"
          accept="image/*"
          capture="environment"
          multiple
          className="hidden"
          data-testid="h5-photo-input"
          onChange={(e) => void onPickPhotos(e)}
        />
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => fileRef.current?.click()}
            disabled={photoBusy || photos.length >= MAX_REPORT_PHOTOS}
            data-testid="h5-photo-btn"
            className="inline-flex items-center gap-1 rounded border border-zinc-700 px-3 py-2 text-xs text-zinc-200 disabled:opacity-40"
          >
            <Camera className="h-3.5 w-3.5" aria-hidden />
            {photoBusy ? tr('处理中…', 'Processing…') : tr('拍照 / 选图', 'Take / choose photo')}
          </button>
          {photos.map((p, idx) => (
            <span key={`${idx}-${p.captured_at ?? ''}`} className="relative inline-block">
              <img
                src={p.data_url}
                alt={tr(`现场照片 ${idx + 1}`, `Photo ${idx + 1}`)}
                className="h-16 w-16 rounded border border-zinc-700 object-cover"
              />
              <button
                type="button"
                aria-label={tr('移除照片', 'Remove photo')}
                onClick={() => setPhotos((prev) => prev.filter((_, i) => i !== idx))}
                className="absolute -right-1.5 -top-1.5 rounded-full border border-zinc-600 bg-zinc-900 p-0.5 text-zinc-300"
              >
                <X className="h-3 w-3" aria-hidden />
              </button>
            </span>
          ))}
        </div>
      </div>

      {message ? <p className="text-xs text-red-300">{message}</p> : null}

      <button
        type="button"
        className="w-full rounded bg-emerald-600 px-4 py-3 text-sm font-medium text-white disabled:opacity-40"
        disabled={!canSubmit || phase === 'submitting' || (existing.length > 0 && !confirmedNew)}
        onClick={() => void submit()}
      >
        {phase === 'submitting' ? tr('提交中…', 'Submitting…') : tr('提交报修', 'Submit')}
      </button>

      <button
        type="button"
        className="w-full text-center text-xs text-zinc-500"
        onClick={() => navigate(`/mechops/h5/devices/${encodeURIComponent(code)}`)}
      >
        {tr('取消', 'Cancel')}
      </button>
    </div>
  );
}
