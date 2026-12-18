import { useCallback, useEffect, useMemo, useState } from 'react';
import { Plus, RefreshCw } from 'lucide-react';
import { Button, Chip, EmptyState, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  CODE_REQUEST_STATUS_LABELS, CODE_REQUEST_STATUS_ORDER, CODE_REQUEST_STATUS_TONE, getCodeRequest,
  listCodeDictVersions, listCodeRequests, type CodeDictVersion, type CodeRequestView,
} from '@/api/mechops';
import { useAuth } from '@/store/auth';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import { MeTable, StaleBanner, errorText } from './_shared';
import { CodeRequestDetail } from './CodeRequestDetail';
import { OVERDUE_TEXT } from './codeRequestText';
import { CodeRequestForm } from './CodeRequestForm';
import { CodeDictPanel } from './CodeDictPanel';
import { CodeQueryPanel } from './CodeQueryPanel';

// ---------------------------------------------------------------------------
// CodeRequestPanel — 「编码申请与审批」页签（FR-109 / T-68）
//
// 三段：① 申请单列表 + 详情抽屉 ② 编码字典版本 ③ 编码查询与导出。
// 同一页签里而不是三个菜单：读它们的是同一批人（S 提单、A 批、V 查），而 PRD 的
// 菜单条数不因为 FR-109 增加（22 条不变）。
//
// 权限（方案 A，键面 45 不变）——按钮按 `/permissions/me` 的 objs 裁剪：
//
//	新建 / 提交 / 取消 / 编辑   mechops:resources:write（A/S；D/V 无）
//	通过 / 驳回 / 字典新增      mechops:types:write（仅 A）
//	字典查看                    mechops:types:list
//	导出                        mechops:resources:export（A/D/S；V/F 无）
//
// 列表只在页签激活时挂载（父级用 TabsContent），所以台账页签不会为这张表多发
// 一个请求 —— 既有台账用例的请求数因此一个都没变。
// ---------------------------------------------------------------------------

const PAGE_SIZE = 50;

export function CodeRequestPanel() {
  const { tr } = useI18n();
  const { view: perms } = useMechopsPermissions();
  const email = useAuth((s) => s.email);
  const canWrite = hasObjAct(perms, 'mechops:resources:write');
  const canApprove = hasObjAct(perms, 'mechops:types:write');

  const [status, setStatus] = useState('');
  const [rows, setRows] = useState<CodeRequestView[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>(null);
  const [versions, setVersions] = useState<CodeDictVersion[]>([]);
  const [detail, setDetail] = useState<CodeRequestView | null>(null);
  const [form, setForm] = useState<{ mode: 'create' | 'edit'; request?: CodeRequestView } | null>(null);
  const [notice, setNotice] = useState('');

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listCodeRequests({ status: status || undefined, page: 1, page_size: PAGE_SIZE });
      setRows(res.items ?? []);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [status]);

  const loadVersions = useCallback(async () => {
    try {
      const res = await listCodeDictVersions();
      setVersions(res.items ?? []);
    } catch {
      /* 字典读失败不阻塞申请单列表：表单会退化成"字典为空"的提示 */
      setVersions([]);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);
  useEffect(() => { void loadVersions(); }, [loadVersions]);

  const statusOptions = useMemo(() => [
    { value: '', label: tr('全部状态', 'All states') },
    ...CODE_REQUEST_STATUS_ORDER.map((s) => {
      const pair = CODE_REQUEST_STATUS_LABELS[s];
      return { value: s, label: tr(pair[0], pair[1]) };
    }),
  ], [tr]);

  // 打开详情时再取一次单张：列表响应里不带 pending_drafts（那要对每一行查一次
  // 草稿表 = N+1），而"这张单现在有几条待赋码草稿"正是详情要回答的第一个问题。
  // 先用手上这行把它渲染出来（不等网络），拿到新值再覆盖。
  function openDetail(row: CodeRequestView) {
    setDetail(row);
    setNotice('');
    void getCodeRequest(row.id)
      .then((fresh) => setDetail((cur) => (cur && cur.id === fresh.id ? fresh : cur)))
      .catch(() => { /* 详情读失败：保持列表里的那一份，写操作会自己报到错 */ });
  }

  function onChanged(next: CodeRequestView, message: string) {
    setDetail(next);
    setNotice(message);
    void load();
  }

  const head = [
    tr('申请单号', 'Request no.'),
    tr('申请人', 'Applicant'),
    tr('系统码', 'System'),
    tr('设备名称码', 'Name code'),
    tr('位置码', 'Position'),
    tr('数量', 'Qty'),
    tr('状态', 'Status'),
    tr('审批人', 'Approver'),
    tr('超时', 'Overdue'),
  ];

  return (
    <div className="space-y-3" data-testid="code-request-panel">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="min-w-0 flex-1 basis-full text-[11px] text-zinc-600 sm:basis-auto">
          {tr('事前申请 → 审批 → 赋码；未审批赋码的草稿资源不得进入在役、启用采集或贴标打印。',
            'Request → approve → assign; a draft pending code approval cannot enter service, collect or print a label.')}
        </p>
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Select
            value={status}
            onValueChange={setStatus}
            options={statusOptions}
            className="w-40"
            aria-label={tr('状态', 'Status')}
          />
          <Button variant="ghost" onClick={() => { void load(); void loadVersions(); }}>
            <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
          </Button>
          {canWrite ? (
            <Button onClick={() => setForm({ mode: 'create' })} data-testid="code-request-create">
              <Plus size={14} className="mr-1" />{tr('新建申请', 'New request')}
            </Button>
          ) : null}
        </div>
      </div>

      {error && rows.length > 0 ? <StaleBanner error={error} /> : null}
      {notice ? (
        <div role="status" className="rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
          {notice}
        </div>
      ) : null}

      <div data-testid="code-request-table">
        <MeTable head={head}>
          {rows.map((r) => (
            <tr key={r.id} className="border-b border-zinc-800/60 last:border-0">
              <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">
                <button
                  type="button"
                  onClick={() => openDetail(r)}
                  className="hover:text-sky-300 hover:underline"
                >
                  {r.request_no}
                </button>
              </td>
              <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">{r.applicant || '—'}</td>
              <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{r.system_code}</td>
              <td className="px-3 py-2 text-xs text-zinc-300">
                <span className="block max-w-[180px] truncate" title={`${r.equ_code} ${r.equ_name}`}>
                  {r.equ_code} {r.equ_name}
                </span>
              </td>
              <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-400">{r.equ_position_code}</td>
              <td className="whitespace-nowrap px-3 py-2 text-xs tabular-nums text-zinc-300">{r.qty}</td>
              <td className="whitespace-nowrap px-3 py-2">
                <Chip tone={CODE_REQUEST_STATUS_TONE[r.status] ?? 'default'} dense data-testid="code-request-status">
                  {tr(CODE_REQUEST_STATUS_LABELS[r.status]?.[0] ?? r.status, CODE_REQUEST_STATUS_LABELS[r.status]?.[1] ?? r.status)}
                </Chip>
              </td>
              <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">{r.approver || '—'}</td>
              <td className="whitespace-nowrap px-3 py-2">
                {r.overdue ? (
                  <Chip tone="danger" dense data-testid="code-request-overdue">
                    {tr(OVERDUE_TEXT[0], OVERDUE_TEXT[1])}
                  </Chip>
                ) : (
                  <span className="text-zinc-600">—</span>
                )}
              </td>
            </tr>
          ))}
        </MeTable>
        {rows.length === 0 && !loading ? (
          error ? (
            <EmptyState
              role="alert"
              title={tr('加载申请单失败', 'Failed to load requests')}
              hint={errorText(error)}
              action={<Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>}
            />
          ) : (
            <EmptyState
              title={status ? tr('该状态下没有申请单', 'No request in this state') : tr('暂无编码申请', 'No code request yet')}
              hint={status
                ? tr('切换到全部状态后重试', 'Switch back to all states and retry')
                : tr('新建一张申请单，提交后由管理员审批赋码', 'Create a request; an admin approves and assigns the codes')}
              action={!status && canWrite
                ? <Button onClick={() => setForm({ mode: 'create' })}><Plus size={14} className="mr-1" />{tr('新建申请', 'New request')}</Button>
                : undefined}
            />
          )
        ) : null}
      </div>

      <p className="text-[11px] text-zinc-600">
        {tr('审批时限 2 个自然日为建议稿口径（Q70），旧码反查与标签重打为占位（Q46）。',
          'The 2-day approval window is a draft proposal (Q70); legacy-code fallback and label reprinting are placeholders (Q46).')}
      </p>

      <CodeDictPanel versions={versions} canApprove={canApprove} onChanged={() => void loadVersions()} />
      <CodeQueryPanel />

      {form ? (
        <CodeRequestForm
          mode={form.mode}
          request={form.request}
          versions={versions}
          onClose={() => setForm(null)}
          onSaved={(saved) => {
            setForm(null);
            setDetail(saved);
            setNotice(form.mode === 'edit'
              ? tr(`申请单已更新：${saved.request_no}`, `Updated ${saved.request_no}`)
              : tr(`申请单已创建：${saved.request_no}（草稿）`, `Created ${saved.request_no} (draft)`));
            void load();
          }}
        />
      ) : null}

      {detail ? (
        <CodeRequestDetail
          req={detail}
          canWrite={canWrite}
          canApprove={canApprove}
          isSelfApplicant={Boolean(email) && detail.applicant === email}
          onClose={() => setDetail(null)}
          onEdit={() => { setForm({ mode: 'edit', request: detail }); setDetail(null); }}
          onChanged={onChanged}
        />
      ) : null}
    </div>
  );
}
