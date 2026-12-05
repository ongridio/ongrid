import { useCallback, useEffect, useMemo, useState } from 'react';
import { Plus, RefreshCw, Search, Trash2 } from 'lucide-react';
import { Button, PageHeader, PaginationFooter, SearchInput, Select, Card } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import {
  listResources, listResourceTypes, resourcesExportUrl, deleteResource, createResource,
  RESOURCE_TYPE_LABELS, type MeResource, type ResourceType,
} from '@/api/mechops';
import { MeTable, PageEmpty, StaleBanner, StatusChip, blockState, formatTime } from './_shared';

// Resources — 资产台账。列表为 .og-resource-table + sticky 操作列。
export default function MeChopsResources() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<MeResource[]>([]);
  const [total, setTotal] = useState(0);
  const [types, setTypes] = useState<ResourceType[]>([]);
  const [page, setPage] = useState(0);
  const [pageSize] = useState(20);
  const [q, setQ] = useState('');
  const [type, setType] = useState('');
  const [status, setStatus] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [creating, setCreating] = useState(false);
  const [draft, setDraft] = useState<Partial<MeResource>>({ resource_type: 'camera', ip: '' });

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listResources({
        page: page + 1, page_size: pageSize, q: q || undefined,
        resource_type: type || undefined, status: status || undefined,
      });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [page, pageSize, q, type, status]);

  useEffect(() => { void listResourceTypes({ page_size: 50 }).then((r) => setTypes(r.items ?? [])).catch(() => setTypes([])); }, []);
  useEffect(() => { setPage(0); }, [q, type, status]);
  useEffect(() => { void load(); }, [load]);
  usePoll(load, 30000, !creating);

  const typeOptions = useMemo(
    () => types.map((t) => ({ value: t.name, label: tr(t.display_name_zh, t.display_name_en) })),
    [types, tr],
  );

  // 三个筛选变量（关键字 / 类型 / 状态）任一非空即视为"已筛选"，空结果按
  // no-result 呈现，而不是谎称台账为空（那样会提示用户去新增资产）。
  const narrowed = q.trim() !== '' || type !== '' || status !== '';
  const listState = blockState({ error, rowCount: rows.length, loading, hasFilters: narrowed });

  async function submit() {
    if (!draft.resource_code || !draft.name || !draft.site_id) {
      setError(tr('资产编号、名称、点位为必填项', 'resource_code, name and site_id are required'));
      return;
    }
    try {
      await createResource(draft);
      setCreating(false);
      setDraft({ resource_type: 'camera', ip: '' });
      await load();
    } catch (err) {
      setError(err);
    }
  }

  return (
    <div className="flex flex-col">
      <PageHeader
        title={tr('资产台账', 'Asset ledger')}
        subtitle={tr('设备即监控对象：点位、厂商、质保、采集归属', 'Every asset is a monitored object: site, vendor, warranty, edge binding')}
        actions={
          <>
            <Button variant="ghost" onClick={() => { window.location.href = resourcesExportUrl({ resource_type: type || undefined }); }}>
              {tr('导出 CSV', 'Export CSV')}
            </Button>
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button onClick={() => setCreating(true)}>
              <Plus size={14} className="mr-1" />{tr('新增资产', 'New asset')}
            </Button>
          </>
        }
        extra={
          <div className="flex flex-wrap items-center gap-2">
            <SearchInput value={q} onChange={setQ} label={tr('搜索名称 / 资产编号', 'Search name or code')} />
            <Select value={type} onValueChange={setType} options={[{ value: '', label: tr('全部类型', 'All types') }, ...typeOptions]} className="w-40" aria-label={tr('类型', 'Type')} />
            <Select
              value={status}
              onValueChange={setStatus}
              options={[
                { value: '', label: tr('全部状态', 'All states') },
                { value: 'online', label: tr('在线', 'Online') },
                { value: 'degraded', label: tr('降级', 'Degraded') },
                { value: 'offline', label: tr('离线', 'Offline') },
                { value: 'unknown', label: tr('未知', 'Unknown') },
                { value: 'maintenance', label: tr('维护中', 'Maintenance') },
              ]}
              className="w-36"
              aria-label={tr('状态', 'Status')}
            />
          </div>
        }
      />

      <div className="space-y-3 px-6 py-4">
        {listState === 'ready' && error ? <StaleBanner error={error} /> : null}

        {creating && (
          <Card className="p-4">
            <div className="grid gap-3 md:grid-cols-4">
              <label className="text-xs text-zinc-400">
                {tr('资产编号', 'resource_code')}
                <input className="mt-1 w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                  value={draft.resource_code ?? ''} onChange={(e) => setDraft({ ...draft, resource_code: e.target.value })} />
              </label>
              <label className="text-xs text-zinc-400">
                {tr('名称', 'name')}
                <input className="mt-1 w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                  value={draft.name ?? ''} onChange={(e) => setDraft({ ...draft, name: e.target.value })} />
              </label>
              <label className="text-xs text-zinc-400">
                {tr('类型', 'type')}
                <Select value={draft.resource_type ?? ''} onValueChange={(v) => setDraft({ ...draft, resource_type: v })}
                  options={typeOptions} className="mt-1 w-full" aria-label={tr('类型', 'Type')} />
              </label>
              <label className="text-xs text-zinc-400">
                {tr('点位 ID', 'site_id')}
                <input type="number" className="mt-1 w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                  value={draft.site_id ?? ''} onChange={(e) => setDraft({ ...draft, site_id: Number(e.target.value) })} />
              </label>
              <label className="text-xs text-zinc-400">
                {tr('IP', 'IP')}
                <input className="mt-1 w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                  value={draft.ip ?? ''} onChange={(e) => setDraft({ ...draft, ip: e.target.value })} />
              </label>
              <label className="text-xs text-zinc-400">
                {tr('子类型', 'subtype')}
                <input className="mt-1 w-full rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                  value={draft.subtype ?? ''} onChange={(e) => setDraft({ ...draft, subtype: e.target.value })} />
              </label>
            </div>
            <div className="mt-3 flex gap-2">
              <Button onClick={() => void submit()}>{tr('保存', 'Save')}</Button>
              <Button variant="ghost" onClick={() => setCreating(false)}>{tr('取消', 'Cancel')}</Button>
            </div>
          </Card>
        )}

        {listState === 'ready' ? (
          <MeTable head={[
            tr('资产编号', 'Code'), tr('名称', 'Name'), tr('类型', 'Type'), tr('子类型', 'Subtype'),
            tr('点位', 'Site'), tr('桩号', 'Stake'), tr('状态', 'Status'), tr('最近采集', 'Last seen'),
            tr('操作', 'Actions'),
          ]}>
            {rows.map((r) => {
              const label = RESOURCE_TYPE_LABELS[r.resource_type] ?? [r.resource_type, r.resource_type];
              return (
                <tr key={r.id} className="border-b border-zinc-800/40 last:border-0">
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{r.resource_code}</td>
                  <td className="max-w-[220px] truncate px-3 py-2 text-zinc-200" title={r.name}>{r.name}</td>
                  <td className="whitespace-nowrap px-3 py-2 text-zinc-300">{tr(label[0], label[1])}</td>
                  <td className="px-3 py-2 text-zinc-400">{r.subtype || '—'}</td>
                  <td className="px-3 py-2 text-zinc-400">{r.site_code}</td>
                  <td className="px-3 py-2 text-zinc-400">{r.stake_number || '—'}</td>
                  <td className="px-3 py-2"><StatusChip status={r.status} /></td>
                  <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(r.last_seen_at)}</td>
                  <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                    <Button variant="ghost" size="sm" onClick={async () => {
                      if (!window.confirm(tr('确认停用并退役该资产？', 'Retire this asset?'))) return;
                      try { await deleteResource(r.id); await load(); } catch (err) { setError(err); }
                    }}>
                      <Trash2 size={13} />
                    </Button>
                  </td>
                </tr>
              );
            })}
          </MeTable>
        ) : listState === 'loading' ? null : (
          <PageEmpty
            reason={listState}
            title={listState === 'empty' ? tr('暂无资产', 'No assets yet') : undefined}
            hint={listState === 'empty'
              ? tr('新增单条资产，或从资产系统批量导入', 'Create one asset or import a batch from the asset system')
              : listState === 'no-result' ? tr('清除筛选条件后重试', 'Clear the filters and retry') : undefined}
            action={listState === 'error' || listState === 'forbidden'
              ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              : listState === 'empty'
                ? <Button onClick={() => setCreating(true)}><Plus size={14} className="mr-1" />{tr('新增资产', 'New asset')}</Button>
                : undefined}
          />
        )}

        <PaginationFooter
          page={page}
          pageSize={pageSize}
          shown={rows.length}
          total={total}
          loading={loading}
          onPageChange={setPage}
        />
        <div className="flex items-center gap-2 text-[11px] text-zinc-600">
          <Search size={12} />{tr('列表受路段域过滤，越权资源不会出现在结果中。', 'Rows are filtered by section domain; cross-section assets never appear.')}
        </div>
      </div>
    </div>
  );
}
