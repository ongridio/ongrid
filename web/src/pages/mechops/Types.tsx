import { useCallback, useEffect, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { Button, Card, PageHeader } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  listMetricDefs, listResourceTypes, updateResourceType,
  type MetricDef, type ResourceType,
} from '@/api/mechops';
import { MeTable, InTableEmpty, PageEmpty, StaleBanner, blockState } from './_shared';

// Types — 类型目录与指标字典（EP-1 载体）。内置类型只能停用，不能删除。
export default function MeChopsTypes() {
  const { tr } = useI18n();
  const [types, setTypes] = useState<ResourceType[]>([]);
  const [metrics, setMetrics] = useState<MetricDef[]>([]);
  const [active, setActive] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);

  const loadTypes = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listResourceTypes({ page: 1, page_size: 50 });
      setTypes(res.items ?? []);
      if (!active && res.items?.length) setActive(res.items[0].name);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [active]);

  const loadMetrics = useCallback(async () => {
    if (!active) return;
    try {
      const res = await listMetricDefs({ resource_type: active, page: 1, page_size: 100 });
      setMetrics(res.items ?? []);
    } catch (err) {
      setError(err);
    }
  }, [active]);

  useEffect(() => { void loadTypes(); }, [loadTypes]);
  useEffect(() => { void loadMetrics(); }, [loadMetrics]);

  async function toggle(t: ResourceType) {
    try {
      await updateResourceType(t.name, { enabled: !t.enabled });
      await loadTypes();
    } catch (err) {
      setError(err);
    }
  }

  const current = types.find((t) => t.name === active);
  // 目录区没有筛选条件，只有 empty / forbidden / error / loading 四态。
  const catalogState = blockState({ error, rowCount: types.length, loading });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('类型与指标字典', 'Types & metric dictionary')}
        subtitle={tr('新增一类设备只改目录数据，不改 Go 代码（EP-1）', 'Adding a device class edits catalog data only — zero Go changes (EP-1)')}
        actions={<Button variant="ghost" onClick={() => void loadTypes()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>}
      />
      <div className="grid gap-4 px-6 py-5 lg:grid-cols-[320px_minmax(0,1fr)]">
        <div className="min-w-0">
          {catalogState === 'ready' && error ? <div className="mb-2"><StaleBanner error={error} /></div> : null}
          {catalogState === 'ready' ? (
            <Card className="divide-y divide-zinc-800/60 p-0">
              {types.map((t) => (
                <button
                  key={t.name}
                  type="button"
                  onClick={() => setActive(t.name)}
                  className={`flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-sm ${active === t.name ? 'bg-zinc-800/50 text-zinc-100' : 'text-zinc-300 hover:bg-zinc-800/30'}`}
                >
                  <span className="truncate">{tr(t.display_name_zh, t.display_name_en)}</span>
                  <span className="shrink-0 font-mono text-[11px] text-zinc-500">{t.name}</span>
                </button>
              ))}
            </Card>
          ) : catalogState === 'loading' ? null : (
            <PageEmpty
              reason={catalogState}
              error={error}
              title={catalogState === 'empty' ? tr('目录为空', 'Catalog is empty') : undefined}
              hint={catalogState === 'empty' ? tr('启动迁移会播种 9 类内置资源类型', 'Migration seeds the 9 built-in types') : undefined}
              action={catalogState === 'error' || catalogState === 'forbidden'
                ? <Button onClick={() => void loadTypes()}>{tr('重试', 'Retry')}</Button>
                : undefined}
            />
          )}
        </div>

        <div className="min-w-0 space-y-4">
          {current && (
            <Card className="p-4">
              <div className="grid gap-3 text-xs text-zinc-400 md:grid-cols-3">
                <div><div className="text-zinc-500">{tr('分类', 'Category')}</div><div className="mt-0.5 text-zinc-200">{current.category}</div></div>
                <div><div className="text-zinc-500">{tr('状态来源', 'Status source')}</div><div className="mt-0.5 text-zinc-200">{current.status_source}</div></div>
                <div>
                  <div className="text-zinc-500">{tr('启用', 'Enabled')}</div>
                  <Button size="sm" variant={current.enabled ? 'ghost' : 'primary'} className="mt-0.5" onClick={() => void toggle(current)}>
                    {current.enabled ? tr('停用', 'Disable') : tr('启用', 'Enable')}
                  </Button>
                </div>
              </div>
              <div className="mt-3 text-xs text-zinc-500">{tr('子类型', 'Subtypes')}</div>
              <div className="mt-1 font-mono text-[11px] text-zinc-300 break-all">{current.subtype_defs_json || '[]'}</div>
              <div className="mt-3 text-xs text-zinc-500">{tr('规格 Schema', 'Spec schema')}</div>
              <pre className="mt-1 max-h-40 overflow-auto rounded bg-zinc-950/60 p-2 text-[11px] text-zinc-400">{current.spec_schema_json || '{}'}</pre>
            </Card>
          )}

          <div>
            <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('指标字典', 'Metric dictionary')}</h2>
            <MeTable head={[tr('指标全名', 'Metric'), tr('采集字段', 'Source field'), tr('类型', 'Type'), tr('单位', 'Unit'), tr('方向', 'Direction'), tr('启用', 'Enabled')]}>
              {metrics.length === 0 ? (
                <InTableEmpty
                  reason={catalogState === 'error' || catalogState === 'forbidden' ? catalogState : 'empty'}
                  error={error}
                  title={catalogState === 'error' || catalogState === 'forbidden' ? undefined : tr('该类型暂无指标', 'No metrics for this type')}
                />
              ) : metrics.map((m) => (
                <tr key={m.id} className="border-b border-zinc-800/40 last:border-0">
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-300">{m.metric_name}</td>
                  <td className="px-3 py-2 text-zinc-400">{m.source_field}</td>
                  <td className="px-3 py-2 text-zinc-400">{m.value_type}</td>
                  <td className="px-3 py-2 text-zinc-400">{m.unit || '—'}</td>
                  <td className="px-3 py-2 text-zinc-400">{m.direction}</td>
                  <td className="px-3 py-2 text-zinc-400">{m.enabled ? '✓' : '—'}</td>
                </tr>
              ))}
            </MeTable>
          </div>
          <div className="text-[11px] text-zinc-600">
            {tr('指标名恒为 mechops_<type>_<metric>；PromQL 与断言一律使用全名。', 'Metric names are always mechops_<type>_<metric>; PromQL and assertions use the full name.')}
          </div>
        </div>
      </div>
    </div>
  );
}
