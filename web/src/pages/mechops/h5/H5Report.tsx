// 现场报修 —— T-26。
//
// 目标是「30 秒报完」：进页面到提交只允许两次交互 —— 选一个故障类型、点提交。
// 描述是可选的（现场戴手套，打字慢），后端也只要求"类型或描述"至少一个。
//
// 第一屏先做预检：同组设备 24h 内已有在途单就顶在最上面。重复报修是现场最
// 常见的浪费 —— 两个人各报一次，调度要花时间合并，而他们本来都在设备旁边。

import { useEffect, useState } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { AlertTriangle, ArrowLeft, CheckCircle2 } from 'lucide-react';
import {
  H5ApiError,
  H5_FAULT_TYPES,
  isDeviceUnbound,
  previewH5Report,
  submitH5Report,
} from '@/api/h5';
import type { H5FaultType, H5OrderBrief } from '@/api/h5';
import { tr } from '@/i18n/locale';

type Phase = 'loading' | 'form' | 'submitting' | 'done' | 'error';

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
      });
      setOrderNo(out.order.order_no);
      setExisting(out.existing_orders ?? []);
      setPhase('done');
    } catch (err: unknown) {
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
