// 现场报修 —— T-26。
//
// 目标是「30 秒报完」：进页面到提交只允许两次交互 —— 选一个故障类型、点提交。
// 描述是可选的（现场戴手套，打字慢），后端也只要求"类型或描述"至少一个。
//
// 第一屏先做预检：同组设备 24h 内已有在途单就顶在最上面。重复报修是现场最
// 常见的浪费 —— 两个人各报一次，调度要花时间合并，而他们本来都在设备旁边。

import { useEffect, useRef, useState } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { AlertTriangle, ArrowLeft, CheckCircle2 } from 'lucide-react';
import {
  H5ApiError,
  H5_FAULT_TYPES,
  isDeviceUnbound,
  previewH5Report,
  submitH5Report,
} from '@/api/h5';
import type { H5FaultType, H5OrderBrief, H5ReportInput } from '@/api/h5';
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
    ...(Number.isFinite(at.getTime()) ? { client_reported_at: at.toISOString() } : {}),
  };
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
  const [faultType, setFaultType] = useState<H5FaultType | ''>('');
  const [description, setDescription] = useState('');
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

  const submit = async () => {
    if (!canSubmit) return;
    setPhase('submitting');
    try {
      const out = await submitH5Report({
        resource_code: code,
        // 只填了描述没选类型时落 other —— 后端也接受，别拦一条真实报修。
        fault_type: (faultType || 'other') as H5FaultType,
        description: description.trim(),
        client_op_id: opIdRef.current,
      });
      setOrderNo(out.order.order_no);
      setExisting(out.existing_orders ?? []);
      setPhase('done');
    } catch (err: unknown) {
      // 网络层失败（status 0）= 现场没信号：先落队列，别让人在隧道里干等。
      if (err instanceof H5ApiError && err.status === 0) {
        const res = await enqueueReport({
          client_op_id: opIdRef.current,
          resource_code: code,
          fault_type: (faultType || 'other') as H5FaultType,
          description: description.trim(),
        });
        if (res.accepted) {
          setPendingCount((await loadQueue()).length);
          setPhase('queued');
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
            {tr(`同组设备 24 小时内已有 ${existing.length} 条在途单`, `${existing.length} open order(s) already exist on this device group in the last 24h`)}
          </div>
          <ul className="space-y-1">
            {existing.map((o) => {
              const st = STATUS_LABELS[o.status] ?? [o.status, o.status];
              return (
                <li key={o.id} className="flex items-baseline justify-between gap-2 text-[11px] text-amber-100/90">
                  <span className="truncate font-mono">{o.order_no}</span>
                  <span className="shrink-0">{tr(st[0], st[1])}</span>
                </li>
              );
            })}
          </ul>
          <p className="text-[11px] leading-relaxed text-amber-200/70">
            {tr('如果是同一件事，可以返回设备卡等调度处理；确实是新故障再提交。',
              'If it is the same issue, wait for the dispatcher; submit only for a new fault.')}
          </p>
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
      </div>

      {message ? <p className="text-xs text-red-300">{message}</p> : null}

      <button
        type="button"
        className="w-full rounded bg-emerald-600 px-4 py-3 text-sm font-medium text-white disabled:opacity-40"
        disabled={!canSubmit || phase === 'submitting'}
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
