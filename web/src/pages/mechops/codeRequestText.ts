import { CODE_REQUEST_ERROR_TEXT, type CodeRequestView, type CodeRequestStatus } from '@/api/mechops';

// ---------------------------------------------------------------------------
// FR-109 的文案映射（一处定义，页面与详情抽屉共用）
//
// 为什么按 `code` 而不按文案：后端的错误体是 {code,message,data}，message 是
// 给日志看的英文状态描述；前端按 code 给中文/英文句子，既有 i18n 也不会被后端
// 文案改一个字就错位。未收录的 code 返回空串 → 调用方回落 errorText(err)。
// ---------------------------------------------------------------------------

export type Translator = (zh: string, en: string) => string;

/**
 * OVERDUE_TEXT 是「待审批超时」徽标的唯一一份文案（列表与详情共用）。
 *
 * 为什么收在这里：两处各写一份 tr(zh, en) 时，一处写成 tr(zh, zh) 也不会报错
 * —— 英文界面下徽标就永远显示中文（QA Round 1 的 D-1 就是这么来的）。
 * 口径是**建议稿 Q70**，所以文案里带着徽标字样，不写死成硬断言。
 */
export const OVERDUE_TEXT: [string, string] = ['待审批超时（建议稿 Q70）', 'Approval overdue (draft Q70)'];

type ErrLike = { code?: string; message?: string; status?: number } | null | undefined;

/** codeRequestErrorText 把后端业务码翻成句子（未收录的码返回空串）。 */
export function codeRequestErrorText(err: unknown, tr: Translator): string {
  const e = err as ErrLike;
  const code = e?.code ?? '';
  const pair = CODE_REQUEST_ERROR_TEXT[code];
  if (!pair) return '';
  return tr(pair[0], pair[1]);
}

/** codeRequestStatusText 是申请单状态的中英文名。 */
export function codeRequestStatusText(status: CodeRequestStatus | string, tr: Translator): string {
  const map: Record<string, [string, string]> = {
    draft: ['草稿', 'Draft'],
    submitted: ['待审批', 'Submitted'],
    approved: ['已通过（已赋码）', 'Approved'],
    rejected: ['已驳回', 'Rejected'],
    cancelled: ['已取消', 'Cancelled'],
  };
  const pair = map[status] ?? [status, status];
  return tr(pair[0], pair[1]);
}

/**
 * canApproveNow 判断当前是否该显示「通过并赋码 / 驳回」。
 *
 * 三个条件都看：权限（types:write 只有 A 持）、状态（submitted）、四眼（不能
 * 是申请人自己）。四眼看这一条是为了**在按钮点下去之前**就把话说清楚：让申请人
 * 点了再吃 403 是"能点但不能做"，那是界面在骗人。
 */
export function canApproveNow(req: CodeRequestView | null, canApprove: boolean, applicantId?: number): boolean {
  if (!req || !canApprove) return false;
  if (req.status !== 'submitted') return false;
  if (applicantId !== undefined && req.applicant_id === applicantId) return false;
  return true;
}

/** canSubmitNow 判断「提交 / 修改后重提」按钮是否该出现（draft / rejected）。 */
export function canSubmitNow(req: CodeRequestView | null, canWrite: boolean): boolean {
  if (!req || !canWrite) return false;
  return req.status === 'draft' || req.status === 'rejected';
}

/** canEditNow 判断「编辑申请」是否可用（只有 draft / rejected 可改）。 */
export function canEditNow(req: CodeRequestView | null, canWrite: boolean): boolean {
  return canSubmitNow(req, canWrite);
}

/** canCancelNow 判断「取消申请」是否可用（终态不可取消）。 */
export function canCancelNow(req: CodeRequestView | null, canWrite: boolean): boolean {
  if (!req || !canWrite) return false;
  return (req.allowed_next ?? []).includes('cancelled');
}
