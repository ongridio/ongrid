import { useCallback, useEffect, useState } from 'react';
import { Download, RefreshCw } from 'lucide-react';
import { Button, PageHeader, PaginationFooter } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { auditExportUrl, listAudit, type AuditRow } from '@/api/mechops';
import { MeTable, PageEmpty, StaleBanner, blockState, formatTime } from './_shared';

// Audit — 日志留痕。审计由本域只读查询经 ResourceID 回查 dom，既有 audit
// 模块不改动；导出列固定含 dom。
export default function MeChopsAudit() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<AuditRow[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listAudit({ page: page + 1, page_size: 20 });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [page]);

  useEffect(() => { void load(); }, [load]);

  // 审计页没有筛选条件，因此 empty 与 no-result 不会同时出现（no-result 仅
  // 在将来加了筛选时才会出现）。
  const listState = blockState({ error, rowCount: rows.length, loading });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('日志留痕', 'Audit trail')}
        subtitle={tr('台账变更、状态迁移与人工操作共用一条可追溯链', 'Ledger changes, state transitions and manual actions share one traceable chain')}
        actions={
          <>
            <Button variant="ghost" onClick={() => { window.location.href = auditExportUrl({}); }}>
              <Download size={14} className="mr-1" />{tr('导出 CSV', 'Export CSV')}
            </Button>
            <Button variant="ghost" onClick={() => void load()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>
          </>
        }
      />
      <div className="space-y-3 px-6 py-4">
        {listState === 'ready' && error ? <StaleBanner error={error} /> : null}
        {listState === 'ready' ? (
          <MeTable head={[tr('时间', 'Time'), tr('操作人', 'Actor'), tr('动作', 'Action'), tr('资源', 'Resource'), tr('结果', 'Result'), tr('域', 'Dom')]}>
            {rows.map((r) => (
              <tr key={r.id} className="border-b border-zinc-800/40 last:border-0">
                <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">{formatTime(r.occurred_at)}</td>
                <td className="px-3 py-2 text-zinc-300">{r.user_email || '—'}</td>
                <td className="px-3 py-2 font-mono text-[11px] text-zinc-300">{r.action}</td>
                <td className="px-3 py-2 text-xs text-zinc-400">{r.resource_type}/{r.resource_id}</td>
                <td className="px-3 py-2 text-xs">
                  <span className={r.status === 'denied' ? 'text-red-300' : r.status === 'failure' ? 'text-amber-300' : 'text-emerald-300'}>{r.status}</span>
                </td>
                <td className="px-3 py-2 font-mono text-[11px] text-zinc-500">{r.dom}</td>
              </tr>
            ))}
          </MeTable>
        ) : listState === 'loading' ? null : (
          <PageEmpty
            reason={listState}
            error={error}
            title={listState === 'empty' ? tr('暂无审计记录', 'No audit rows') : undefined}
            hint={listState === 'empty' ? tr('台账、告警与工单的变更会写入 audit_logs', 'Ledger, alert and order changes land in audit_logs') : undefined}
            action={listState === 'error' || listState === 'forbidden'
              ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              : undefined}
          />
        )}
        <PaginationFooter page={page} pageSize={20} shown={rows.length} total={total} loading={loading} onPageChange={setPage} />
        <p className="text-[11px] text-zinc-600">
          {tr('越权访问（403 mechops.forbidden）无条件写入一条 denied 审计。', 'Every 403 mechops.forbidden writes exactly one denied audit row.')}
        </p>
      </div>
    </div>
  );
}
