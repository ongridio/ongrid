// 设备卡 —— T-24 的落点（T-25 会在此扩成"最近告警 + 采集状态 + 报修入口"）。
//
// 数据只有一处来源：GET /h5/devices/{code}（后端 BindH5Device）。它已经做完
// 台账存在性与 F 可见范围两道校验，所以前端**不做二次权限判断** —— 在客户端
// 再判一遍只会制造"两边不一致时信谁"的问题。

import { useEffect, useState } from 'react';
import type { ReactNode } from 'react';
import { Link, useParams } from 'react-router-dom';
import { ArrowLeft, RefreshCw, WifiOff } from 'lucide-react';
import { H5ApiError, fetchH5Device, isDeviceUnbound } from '@/api/h5';
import type { H5Device } from '@/api/h5';
import { resourceTypeLabelPair } from '@/api/mechops';
import { tr } from '@/i18n/locale';
import { StatusChip } from '../_shared';
import { describeAge, loadH5Device, saveH5Device } from './h5DeviceCache';

// 后端 6 态（model/mechops/resource.go 的 Lifecycle*）。H5 只念给人听，不做派生。
const LIFECYCLE_LABELS: Record<string, [string, string]> = {
  planning: ['规划中', 'Planning'],
  purchased: ['已采购', 'Purchased'],
  installed: ['已安装', 'Installed'],
  in_service: ['在役', 'In service'],
  maintenance: ['检修中', 'Maintenance'],
  retired: ['已退役', 'Retired'],
};

function Field({ label, value }: { label: string; value?: string | null }) {
  if (!value) return null;
  return (
    <div className="flex items-baseline justify-between gap-4 border-b border-zinc-800 py-2.5 last:border-b-0">
      <span className="shrink-0 text-xs text-zinc-500">{label}</span>
      <span className="text-right text-sm text-zinc-200">{value}</span>
    </div>
  );
}

function fmtTime(iso?: string): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

const ORDER_STATUS_LABELS: Record<string, [string, string]> = {
  pending: ['待派', 'Pending'],
  assigned: ['已派', 'Assigned'],
  processing: ['处理中', 'Processing'],
  escalated: ['已升级', 'Escalated'],
  resolved: ['已修复', 'Resolved'],
  closed: ['已关闭', 'Closed'],
  cancelled: ['已取消', 'Cancelled'],
};

/** Section 是设备卡扩展区块的统一壳（标题 + 内容，保持原有深色卡片样式）。 */
function Section({ title, testId, children }: { title: string; testId: string; children: ReactNode }) {
  return (
    <section className="space-y-2 rounded border border-zinc-800 bg-zinc-900/40 p-3" data-testid={testId}>
      <h3 className="text-xs font-medium text-zinc-400">{title}</h3>
      {children}
    </section>
  );
}

type Load =
  | { kind: 'loading' }
  // offlineAgeMs 有值 = 这张卡来自本地缓存，界面必须标注数据有多旧。
  | { kind: 'ready'; device: H5Device; offlineAgeMs?: number }
  | { kind: 'error'; title: string; detail: string; reloadable: boolean };

export default function H5DeviceCard() {
  const { code = '' } = useParams();
  const [state, setState] = useState<Load>({ kind: 'loading' });
  const [nonce, setNonce] = useState(0);

  useEffect(() => {
    let alive = true;
    setState({ kind: 'loading' });
    fetchH5Device(code)
      .then((device) => {
        if (!alive) return;
        // 成功一次就存一份快照 —— 现场走进隧道断网前，这张卡大概率刚打开过。
        saveH5Device(device);
        setState({ kind: 'ready', device });
      })
      .catch((err: unknown) => {
        if (!alive) return;
        if (isDeviceUnbound(err)) {
          // 两种原因同一个码（台账没有 / 不在我的范围）。现场只需做一件事：
          // 找调度确认。区别留在 detail 里给运维看。
          setState({
            kind: 'error',
            title: tr('无法打开这台设备', 'This device cannot be opened'),
            detail: tr(
              '它不在台账里，或者不在你名下的工单与扫描记录中。请联系调度确认归属。',
              'It is not in the ledger, or it is not among your work orders or scans. Ask the dispatcher to confirm ownership.',
            ),
            reloadable: false,
          });
          return;
        }
        if (err instanceof H5ApiError && err.status === 401) {
          setState({
            kind: 'error',
            title: tr('登录已过期', 'Session expired'),
            detail: tr('请在企业微信中重新打开本页。', 'Reopen this page inside WeCom.'),
            reloadable: false,
          });
          return;
        }
        if (err instanceof H5ApiError && err.status === 0) {
          // 网络不通时先看有没有 7 天内的缓存（T-25 验收）。
          // 只在这个分支回落：403/401 说明服务端明确答复了，拿缓存顶上等于
          // 用旧数据绕过一次拒绝 —— 那不是离线能力，是越权。
          const cached = loadH5Device(code);
          if (cached) {
            setState({ kind: 'ready', device: cached.device, offlineAgeMs: cached.ageMs });
            return;
          }
          setState({
            kind: 'error',
            title: tr('连不上服务器', 'Cannot reach the server'),
            detail: tr('请检查网络后重试。', 'Check your network and retry.'),
            reloadable: true,
          });
          return;
        }
        setState({
          kind: 'error',
          title: tr('加载失败', 'Failed to load'),
          detail: err instanceof Error ? err.message : String(err),
          reloadable: true,
        });
      });
    return () => {
      alive = false;
    };
  }, [code, nonce]);

  const typePair = state.kind === 'ready' ? resourceTypeLabelPair(state.device.resource_type) : null;

  return (
    <div className="space-y-4">
      <Link to="/mechops/h5" className="inline-flex items-center gap-1 text-xs text-zinc-400">
        <ArrowLeft className="h-3.5 w-3.5" aria-hidden />
        {tr('返回', 'Back')}
      </Link>

      {state.kind === 'loading' ? <p className="py-8 text-center text-sm text-zinc-400">{tr('加载中…', 'Loading…')}</p> : null}

      {state.kind === 'error' ? (
        <div className="space-y-3 rounded border border-red-500/30 bg-red-500/10 p-4">
          <p className="text-sm font-medium text-red-200">{state.title}</p>
          <p className="text-xs leading-relaxed text-red-200/80">{state.detail}</p>
          {state.reloadable ? (
            <button
              type="button"
              className="inline-flex items-center gap-1.5 rounded border border-red-400/40 px-3 py-1.5 text-xs text-red-100"
              onClick={() => setNonce((n) => n + 1)}
            >
              <RefreshCw className="h-3.5 w-3.5" aria-hidden />
              {tr('重试', 'Retry')}
            </button>
          ) : null}
        </div>
      ) : null}

      {state.kind === 'ready' ? (
        <>
          {state.offlineAgeMs !== undefined ? (
            <div
              className="flex items-start gap-2 rounded border border-amber-500/40 bg-amber-500/10 p-2.5 text-[11px] leading-relaxed text-amber-200"
              data-testid="h5-offline-banner"
            >
              <WifiOff className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden />
              <span>
                {tr(
                  `离线数据 · ${describeAge(state.offlineAgeMs, tr)}缓存，恢复网络后刷新可获取最新状态。`,
                  `Offline · cached ${describeAge(state.offlineAgeMs, tr)}. Refresh once you are back online.`
                )}
              </span>
            </div>
          ) : null}
          <div className="space-y-1.5">
            <div className="flex items-start justify-between gap-3">
              <h2 className="text-lg font-medium leading-snug text-zinc-50">{state.device.name}</h2>
              <StatusChip status={state.device.status} />
            </div>
            <p className="font-mono text-xs text-zinc-400" data-testid="h5-device-code">
              {state.device.resource_code}
            </p>
          </div>

          <section className="rounded border border-zinc-800 bg-zinc-900/40 px-3">
            <Field label={tr('设备类型', 'Type')} value={typePair ? tr(typePair[0], typePair[1]) : state.device.resource_type} />
            <Field label={tr('所属路段', 'Section')} value={state.device.section_code} />
            <Field label={tr('桩号', 'Stake')} value={state.device.stake_number} />
            <Field label={tr('站点', 'Site')} value={state.device.site_code} />
            <Field label={tr('厂商 / 型号', 'Vendor / Model')} value={[state.device.vendor, state.device.model].filter(Boolean).join(' · ')} />
            <Field label={tr('序列号', 'Serial')} value={state.device.serial_no} />
            <Field label={tr('IP', 'IP')} value={state.device.ip} />
            <Field label={tr('管理班组', 'Owner team')} value={state.device.owner_team} />
            <Field
              label={tr('生命周期', 'Lifecycle')}
              value={(LIFECYCLE_LABELS[state.device.lifecycle_state] ?? [state.device.lifecycle_state, state.device.lifecycle_state])[0]}
            />
            <Field label={tr('最近在线', 'Last seen')} value={fmtTime(state.device.last_seen_at)} />
            <Field label={tr('最近扫码', 'Last scanned')} value={fmtTime(state.device.last_scanned_at)} />
          </section>

          {/* DT-C2-07 / FR-801：所属 FA / 下一步建议 / 最近 3 单 / 知识。
              空态必须明确写出来（不能留白让现场以为没加载完）。 */}
          <Section title={tr('所属功能体（FA）', 'Functional asset (FA)')} testId="h5-device-fa">
            {state.device.fa ? (
              <div className="space-y-1">
                <p className="font-mono text-sm text-zinc-100">{state.device.fa.fa_code}</p>
                <p className="text-xs text-zinc-400">
                  {[state.device.fa.fa_type, state.device.fa.state].filter(Boolean).join(' · ')}
                </p>
                {state.device.fa.section_code ? (
                  <p className="text-[11px] text-zinc-500">
                    {tr('路段', 'Section')}: {state.device.fa.section_code}
                  </p>
                ) : null}
              </div>
            ) : (
              <p className="text-xs text-zinc-500">{tr('未归属任何功能体', 'Not part of a functional asset')}</p>
            )}
          </Section>

          <Section title={tr('下一步建议', 'Next steps')} testId="h5-device-next-actions">
            {(state.device.next_actions ?? []).length > 0 ? (
              <ul className="space-y-1 text-xs leading-relaxed text-zinc-200">
                {(state.device.next_actions ?? []).map((a, i) => (
                  <li key={i}>· {a}</li>
                ))}
              </ul>
            ) : (
              <p className="text-xs text-zinc-500">{tr('暂无建议，按常规流程处置。', 'No specific advice; follow the standard procedure.')}</p>
            )}
          </Section>

          <Section title={tr('最近 3 单', 'Recent orders')} testId="h5-device-orders">
            {(state.device.recent_orders ?? []).length > 0 ? (
              <ul className="space-y-2">
                {(state.device.recent_orders ?? []).slice(0, 3).map((o) => {
                  const st = ORDER_STATUS_LABELS[o.status] ?? [o.status, o.status];
                  return (
                    <li key={o.id} className="space-y-0.5 border-b border-zinc-800 pb-2 last:border-b-0 last:pb-0">
                      <div className="flex items-baseline justify-between gap-2">
                        <span className="truncate font-mono text-xs text-zinc-200">{o.order_no}</span>
                        <span className="shrink-0 text-[11px] text-zinc-400">{tr(st[0], st[1])}</span>
                      </div>
                      <p className="truncate text-xs text-zinc-300">{o.title}</p>
                      {o.created_at ? <p className="text-[11px] text-zinc-500">{fmtTime(o.created_at)}</p> : null}
                    </li>
                  );
                })}
              </ul>
            ) : (
              <p className="text-xs text-zinc-500">{tr('暂无相关工单', 'No related orders')}</p>
            )}
          </Section>

          <Section title={tr('相关知识', 'Related knowledge')} testId="h5-device-knowledge">
            {(state.device.knowledge ?? []).length > 0 ? (
              <ul className="space-y-1.5">
                {(state.device.knowledge ?? []).map((k) => (
                  <li key={k.entry_code} className="space-y-0.5">
                    <p className="text-xs text-zinc-200">{k.title}</p>
                    <p className="font-mono text-[11px] text-zinc-500">
                      {k.entry_code}
                      {k.fault_code ? ` · ${k.fault_code}` : ''}
                    </p>
                  </li>
                ))}
              </ul>
            ) : (
              <p className="text-xs text-zinc-500">{tr('暂无相关知识条目', 'No related knowledge entries')}</p>
            )}
          </Section>

          {/* 报修入口（T-26）。离线时不放行：报修是一次写操作，缓存得了卡片
              缓存不了"提交"，给一个点了必然失败的按钮比不给更糟。 */}
          {state.offlineAgeMs === undefined ? (
            <Link
              to={`/mechops/h5/devices/${encodeURIComponent(state.device.resource_code)}/report`}
              className="block w-full rounded bg-emerald-600 px-4 py-3 text-center text-sm font-medium text-white"
            >
              {tr('报修', 'Report a fault')}
            </Link>
          ) : (
            <button
              type="button"
              disabled
              className="w-full rounded border border-zinc-700 px-4 py-3 text-sm text-zinc-500"
              title={tr('离线状态无法提交报修', 'Cannot report while offline')}
            >
              {tr('离线中，无法报修', 'Offline — reporting unavailable')}
            </button>
          )}
        </>
      ) : null}
    </div>
  );
}
