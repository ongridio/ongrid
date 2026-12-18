import { useState } from 'react';
import { X } from 'lucide-react';
import { Button, Chip, Dialog, DialogContent, DialogTitle, Label, Textarea } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  CODE_REQUEST_STATUS_TONE, SYSTEM_CODE_LABELS, approveCodeRequest, cancelCodeRequest, rejectCodeRequest,
  submitCodeRequest, type CodeRequestView,
} from '@/api/mechops';
import { errorText, formatTime } from './_shared';
import {
  canApproveNow, canCancelNow, canEditNow, canSubmitNow, codeRequestErrorText, codeRequestStatusText,
} from './codeRequestText';

// ---------------------------------------------------------------------------
// CodeRequestDetail — 一张申请单的详情抽屉（提交 / 取消 / 赋码预览 / 通过 / 驳回）
//
// 写按钮全部收在抽屉里（不在列表行上）：一是避免同一张单在列表与抽屉两处各触发
// 一次（重复提交），二是"赋码"这件事必须看着详情才能决定。按钮按权限与状态裁剪：
//
//	提交 / 修改后重提   canWrite 且 draft|rejected
//	取消                canWrite 且状态机允许（allowed_next 含 cancelled）
//	通过并赋码 / 驳回   types:write（仅 A）且 submitted 且**不是申请人自己**
//
// 四眼在界面层也拦一次（申请人不显示审批按钮）：否则申请人点下去才吃 403，那是
// "能点但不能做"，会让用户以为是系统故障。真正的裁决永远在后端。
// ---------------------------------------------------------------------------

const OVERDUE_TEXT = '待审批超时（建议稿 Q70）';

export function CodeRequestDetail({
  req, canWrite, canApprove, isSelfApplicant, onClose, onEdit, onChanged,
}: {
  req: CodeRequestView;
  canWrite: boolean;
  canApprove: boolean;
  isSelfApplicant: boolean;
  onClose(): void;
  onEdit(): void;
  onChanged(next: CodeRequestView, message: string): void;
}) {
  const { tr } = useI18n();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [rejecting, setRejecting] = useState(false);
  const [reason, setReason] = useState('');

  const editable = canEditNow(req, canWrite);
  const canSend = canSubmitNow(req, canWrite);
  const canCancel = canCancelNow(req, canWrite);
  const canDecide = canApproveNow(req, canApprove, isSelfApplicant ? req.applicant_id : undefined);

  async function run(action: () => Promise<CodeRequestView>, message: string) {
    setBusy(true);
    setError('');
    try {
      onChanged(await action(), message);
    } catch (err) {
      setError(codeRequestErrorText(err, tr) || errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function doReject() {
    if (reason.trim() === '') {
      setError(tr('驳回原因必填：申请人要靠它知道改什么', 'A reject reason is required — it tells the applicant what to fix'));
      return;
    }
    setBusy(true);
    setError('');
    try {
      const next = await rejectCodeRequest(req.id, reason.trim());
      setRejecting(false);
      setReason('');
      onChanged(next, tr(`已驳回：${req.request_no}`, `Rejected ${req.request_no}`));
    } catch (err) {
      setError(codeRequestErrorText(err, tr) || errorText(err));
    } finally {
      setBusy(false);
    }
  }

  const sysPair = SYSTEM_CODE_LABELS[req.system_code] ?? [req.system_code, req.system_code];

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent placement="right" className="!max-w-2xl overflow-y-auto p-4" data-testid="code-request-detail">
        <div className="mb-3 flex items-start justify-between gap-3">
          <div className="min-w-0">
            <DialogTitle className="truncate text-base font-semibold text-zinc-100">
              {tr('编码申请详情', 'Code request')} · {req.request_no}
            </DialogTitle>
            <div className="mt-0.5 text-[11px] text-zinc-500">
              {tr('申请人', 'Applicant')} {req.applicant || '—'} · {req.sys_org || req.dom}
            </div>
          </div>
          <Button variant="ghost" size="sm" aria-label={tr('关闭详情', 'Close details')} onClick={onClose}>
            <X size={14} />
          </Button>
        </div>

        <div className="mb-3 flex flex-wrap items-center gap-2">
          <Chip tone={CODE_REQUEST_STATUS_TONE[req.status] ?? 'default'}>{codeRequestStatusText(req.status, tr)}</Chip>
          {req.overdue ? (
            <Chip tone="danger" data-testid="code-request-overdue-detail">{tr(OVERDUE_TEXT, OVERDUE_TEXT)}</Chip>
          ) : null}
          {req.pending_drafts ? (
            <span className="text-[11px] text-amber-300">
              {tr(`待赋码草稿 ${req.pending_drafts} 条（未审批赋码：不可进入在役 / 不可启用采集 / 不可贴标打印）`,
                `${req.pending_drafts} draft(s) pending code approval — cannot enter service, collect or print`)}
            </span>
          ) : null}
        </div>

        <dl className="mb-3 grid gap-x-4 gap-y-1.5 text-xs sm:grid-cols-2">
          <Row label={tr('申请单号', 'Request no.')} value={req.request_no} mono />
          <Row label={tr('所属中心', 'Centre')} value={req.dom} />
          <Row label={tr('系统码', 'System code')} value={`${req.system_code} · ${tr(sysPair[0], sysPair[1])}`} />
          <Row label={tr('设备名称码 / 名称', 'Name code / name')} value={`${req.equ_code} · ${req.equ_name || '—'}`} />
          <Row label={tr('安装位置码', 'Position code')} value={req.equ_position_code} mono />
          <Row label={tr('申请数量', 'Quantity')} value={String(req.qty)} />
          <Row label={tr('提交时间', 'Submitted')} value={formatTime(req.submitted_at)} />
          <Row label={tr('审批', 'Approval')}
            value={[req.approver || tr('未审批', 'Not decided'), formatTime(req.approved_at)].filter(Boolean).join(' · ')} />
          <Row label={tr('用途说明', 'Purpose')} value={req.purpose || '—'} />
        </dl>

        {req.reject_reason ? (
          <p className="mb-3 rounded border border-red-500/30 bg-red-500/5 px-3 py-2 text-xs text-red-200">
            {tr(`驳回原因：${req.reject_reason}`, `Reject reason: ${req.reject_reason}`)}
          </p>
        ) : null}

        {req.status === 'submitted' ? (
          <div className="mb-3 rounded border border-zinc-800/70 p-3 text-xs" data-testid="code-request-assign-preview">
            <div className="mb-1 font-medium text-zinc-300">{tr('赋码预览', 'Assignment preview')}</div>
            <p className="mb-2 text-[11px] text-zinc-500">
              {tr('前缀由系统码 / 名称码 / 位置码拼出；seq4 在审批那一刻按同前缀既有最大号顺延（4 位零填充），所以最终号以通过后的回执为准。',
                'The prefix comes from the three codes; seq4 continues from the highest existing number for that prefix at approval time, so the receipt after approval is authoritative.')}
            </p>
            <p className="font-mono text-[11px] text-zinc-400">
              {`${req.system_code}-${req.equ_code}-${req.equ_position_code}-####`}
              {req.qty > 1 ? tr(` × ${req.qty}`, ` × ${req.qty}`) : ''}
            </p>
          </div>
        ) : null}

        {req.status === 'approved' && req.assigned_codes.length > 0 ? (
          <div className="mb-3 rounded border border-emerald-500/30 bg-emerald-500/5 p-3 text-xs" data-testid="code-request-result">
            <div className="mb-1 font-medium text-emerald-200">{tr('赋码回执', 'Assignment receipt')}</div>
            <ul className="space-y-0.5">
              {req.assigned_codes.map((code, i) => (
                <li key={code} className="flex flex-wrap items-center gap-2">
                  <span className="font-mono text-zinc-200">{code}</span>
                  <span className="text-[11px] text-zinc-500">
                    {tr(`资源草稿 #${req.assigned_resource_ids?.[i] ?? '—'}`, `draft asset #${req.assigned_resource_ids?.[i] ?? '—'}`)}
                  </span>
                </li>
              ))}
            </ul>
          </div>
        ) : null}

        <div className="flex flex-wrap items-center gap-2">
          {editable ? (
            <Button size="sm" variant="ghost" disabled={busy} onClick={onEdit} data-testid="code-request-update">
              {tr('编辑申请', 'Edit request')}
            </Button>
          ) : null}
          {canSend ? (
            <Button
              size="sm"
              disabled={busy}
              data-testid="code-request-send"
              onClick={() => void run(() => submitCodeRequest(req.id),
                tr(`已提交：${req.request_no}（生成 ${req.qty} 条待赋码草稿）`, `Submitted ${req.request_no} (${req.qty} draft asset(s) created)`))}
            >
              {req.status === 'rejected' ? tr('修改后重提', 'Resubmit') : tr('提交申请', 'Submit')}
            </Button>
          ) : null}
          {canCancel ? (
            <Button
              size="sm"
              variant="ghost"
              disabled={busy}
              data-testid="code-request-cancel"
              onClick={() => void run(() => cancelCodeRequest(req.id),
                tr(`已取消：${req.request_no}`, `Cancelled ${req.request_no}`))}
            >
              {tr('取消申请', 'Cancel request')}
            </Button>
          ) : null}
          {canDecide ? (
            <>
              <Button
                size="sm"
                disabled={busy}
                data-testid="code-request-approve"
                onClick={() => void run(() => approveCodeRequest(req.id),
                  tr(`已通过并赋码：${req.request_no}`, `Approved and assigned: ${req.request_no}`))}
              >
                {tr('通过并赋码', 'Approve and assign')}
              </Button>
              <Button size="sm" variant="ghost" disabled={busy} data-testid="code-request-reject" onClick={() => { setRejecting(true); setError(''); }}>
                {tr('驳回', 'Reject')}
              </Button>
            </>
          ) : null}
          {!canDecide && req.status === 'submitted' && !canApprove ? (
            <span className="text-[11px] text-zinc-500">
              {tr('通过 / 驳回需要平台管理员（A）的配置治理权限（mechops:types:write）',
                'Approving or rejecting needs the admin config key (mechops:types:write)')}
            </span>
          ) : null}
          {!canDecide && req.status === 'submitted' && canApprove && isSelfApplicant ? (
            <span className="text-[11px] text-amber-300">
              {tr('你是申请人，不能审批自己的申请（四眼原则）', 'You are the applicant — four-eyes forbids self-approval')}
            </span>
          ) : null}
        </div>

        {canDecide && rejecting ? (
          <div className="mt-3 rounded border border-zinc-800/70 p-3">
            <Label htmlFor="cr-reject-reason">{tr('驳回原因（必填，写入审计）', 'Reject reason (required, audited)')}</Label>
            <Textarea
              id="cr-reject-reason"
              className="mt-1"
              rows={2}
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              data-testid="code-request-reject-reason"
            />
            <div className="mt-2 flex flex-wrap items-center gap-2">
              <Button size="sm" disabled={busy} onClick={() => void doReject()} data-testid="code-request-reject-submit">
                {tr('确认驳回', 'Confirm reject')}
              </Button>
              <Button size="sm" variant="ghost" disabled={busy} onClick={() => setRejecting(false)}>
                {tr('取消', 'Cancel')}
              </Button>
              <span className="text-[11px] text-zinc-500">
                {tr('驳回后草稿保留为「待赋码」，申请人可修改后重提。', 'Drafts stay pending; the applicant can edit and resubmit.')}
              </span>
            </div>
          </div>
        ) : null}

        {error ? <p role="alert" className="mt-2 text-xs text-red-300">{error}</p> : null}
      </DialogContent>
    </Dialog>
  );
}

function Row({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div className="flex min-w-0 items-baseline gap-2">
      <dt className="shrink-0 text-[11px] text-zinc-500">{label}</dt>
      <dd className={`min-w-0 break-words text-zinc-300 ${mono ? 'font-mono text-[11px]' : ''}`}>{value}</dd>
    </div>
  );
}
