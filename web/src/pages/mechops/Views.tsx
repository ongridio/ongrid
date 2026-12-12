import { useCallback, useEffect, useState } from 'react';
import { Plus, RefreshCw } from 'lucide-react';
import { Button, Card, PageHeader, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { createView, listViews, updateView, type ViewTemplate } from '@/api/mechops';
import { MeTable, PageEmpty, StaleBanner, blockState } from './_shared';

// Views — 视图模板（EP-4）。面板定义存 panel_defs_json，变更即时生效。
export default function MeChopsViews() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<ViewTemplate[]>([]);
  const [scope, setScope] = useState('screen');
  const [error, setError] = useState<unknown>(null);
  const [creating, setCreating] = useState(false);
  const [loading, setLoading] = useState(true);
  const [draft, setDraft] = useState<Partial<ViewTemplate>>({ scope: 'screen', template_code: '', name_zh: '' });

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listViews({ scope: scope || undefined });
      setRows(res.items ?? []);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [scope]);

  useEffect(() => { void load(); }, [load]);

  // scope 的默认视图是 screen，只有切到别的作用域才算"用户筛选"。
  const narrowed = scope !== 'screen';
  const listState = blockState({ error, rowCount: rows.length, loading, hasFilters: narrowed });

  async function toggle(v: ViewTemplate) {
    try {
      await updateView(v.id, { name_zh: v.name_zh, enabled: !v.enabled, layout_json: v.layout_json, panel_defs_json: v.panel_defs_json });
      await load();
    } catch (err) {
      setError(err);
    }
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('视图模板', 'View templates')}
        subtitle={tr('大屏分区、列表列与面板类型由模板驱动，改完即生效', 'Screen sections, table columns and panel types are template-driven and apply instantly')}
        actions={
          <>
            <Button variant="ghost" onClick={() => void load()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>
            <Button onClick={() => setCreating(true)}><Plus size={14} className="mr-1" />{tr('新建模板', 'New template')}</Button>
          </>
        }
        extra={
          <Select value={scope} onValueChange={setScope}
            options={[
              { value: 'screen', label: tr('大屏 screen', 'screen') },
              { value: 'overview', label: tr('总览 overview', 'overview') },
              { value: 'detail', label: tr('详情 detail', 'detail') },
              { value: 'diagnosis', label: tr('定位 diagnosis', 'diagnosis') },
            ]}
            className="w-40" aria-label={tr('作用域', 'Scope')} />
        }
      />
      <div className="space-y-3 px-6 py-4">
        {listState === 'ready' && error ? <StaleBanner error={error} /> : null}
        {creating && (
          <Card className="space-y-2 p-4">
            <div className="grid gap-2 md:grid-cols-3">
              <input placeholder="template_code" className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                value={draft.template_code ?? ''} onChange={(e) => setDraft({ ...draft, template_code: e.target.value })} />
              <input placeholder={tr('中文名', 'name_zh')} className="rounded border border-zinc-700 bg-zinc-900 px-2 py-1.5 text-sm text-zinc-100"
                value={draft.name_zh ?? ''} onChange={(e) => setDraft({ ...draft, name_zh: e.target.value })} />
              <Select value={draft.scope ?? 'screen'} onValueChange={(v) => setDraft({ ...draft, scope: v })}
                options={[{ value: 'screen', label: 'screen' }, { value: 'overview', label: 'overview' }, { value: 'detail', label: 'detail' }, { value: 'diagnosis', label: 'diagnosis' }]}
                className="w-full" aria-label={tr('作用域', 'Scope')} />
            </div>
            <div className="flex gap-2">
              <Button onClick={async () => {
                try { await createView(draft); setCreating(false); setDraft({ scope: 'screen' }); await load(); }
                catch (err) { setError(err); }
              }}>{tr('创建', 'Create')}</Button>
              <Button variant="ghost" onClick={() => setCreating(false)}>{tr('取消', 'Cancel')}</Button>
            </div>
          </Card>
        )}
        {listState === 'ready' ? (
          <MeTable head={[tr('模板', 'Template'), tr('作用域', 'Scope'), tr('资源类型', 'Resource type'), tr('刷新周期', 'Refresh'), tr('版本', 'Version'), tr('启用', 'Enabled')]}>
            {rows.map((v) => (
              <tr key={v.id} className="border-b border-zinc-800/40 last:border-0">
                <td className="px-3 py-2"><div className="text-zinc-200">{v.name_zh}</div><div className="font-mono text-[11px] text-zinc-500">{v.template_code}</div></td>
                <td className="px-3 py-2 text-zinc-300">{v.scope}</td>
                <td className="px-3 py-2 text-zinc-400">{v.resource_type || '—'}</td>
                <td className="px-3 py-2 tabular-nums text-zinc-300">{v.refresh_interval_seconds}s</td>
                <td className="px-3 py-2 tabular-nums text-zinc-400">{v.version}</td>
                <td className="px-3 py-2">
                  <Button size="sm" variant={v.enabled ? 'ghost' : 'primary'} onClick={() => void toggle(v)}>
                    {v.enabled ? tr('停用', 'Disable') : tr('启用', 'Enable')}
                  </Button>
                </td>
              </tr>
            ))}
          </MeTable>
        ) : listState === 'loading' ? null : (
          <PageEmpty
            reason={listState}
            error={error}
            title={listState === 'no-result' || listState === 'empty' ? tr('该作用域暂无模板', 'No templates in this scope') : undefined}
            hint={listState === 'no-result'
              ? tr('切换作用域后重试', 'Switch the scope and retry')
              : listState === 'empty' ? tr('新建模板后大屏会立即使用它', 'A new template is picked up immediately') : undefined}
            action={listState === 'error' || listState === 'forbidden'
              ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              : undefined}
          />
        )}
      </div>
    </div>
  );
}
