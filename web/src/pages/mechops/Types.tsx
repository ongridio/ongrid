import { useCallback, useEffect, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { Button, Card, Input, Label, PageHeader, Select, Textarea } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  createMetricDef, createResourceType, listMetricDefs, listResourceTypeCoverage,
  listResourceTypes, updateResourceType,
  type MetricDef, type ResourceType, type TypeCoverage,
} from '@/api/mechops';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import { MeTable, InTableEmpty, PageEmpty, StaleBanner, blockState } from './_shared';

const TYPE_WRITE = 'mechops:types:write';

const categoryOptions = [
  { value: 'it_infra', label: 'IT 基础设施 / IT infra' },
  { value: 'field_device', label: '外场设备 / Field device' },
  { value: 'facility', label: '设施 / Facility' },
];

const statusSourceOptions = [
  { value: 'edge_sample', label: 'edge_sample' },
  { value: 'snmp', label: 'snmp' },
  { value: 'http_probe', label: 'http_probe' },
  { value: 'manual', label: 'manual' },
  { value: 'derived', label: 'derived' },
];

const valueTypeOptions = [
  { value: 'gauge', label: 'gauge' },
  { value: 'counter', label: 'counter' },
];

const directionOptions = [
  { value: 'higher_better', label: 'higher_better' },
  { value: 'lower_better', label: 'lower_better' },
  { value: 'neutral', label: 'neutral' },
];

type TypeDraft = {
  name: string; display_name_zh: string; display_name_en: string;
  category: string; status_source: string;
  spec_schema_json: string; subtype_defs_json: string;
};

type MetricDraft = { source_field: string; unit: string; value_type: string; direction: string };

const emptyTypeDraft: TypeDraft = {
  name: '', display_name_zh: '', display_name_en: '',
  category: 'field_device', status_source: 'edge_sample',
  spec_schema_json: '{"type":"object","properties":{}}', subtype_defs_json: '[]',
};

const emptyMetricDraft: MetricDraft = { source_field: '', unit: '', value_type: 'gauge', direction: 'higher_better' };

// Types — 类型目录与指标字典（EP-1 载体）。
// 内置类型只能停用，不能删除：本域不提供 DELETE /resource-types（SRS 8.1 #2
// 的 405 口径），所以这里也只有「新增 / 停用 / 补指标」三类写操作。
export default function MeChopsTypes() {
  const { tr } = useI18n();
  const [types, setTypes] = useState<ResourceType[]>([]);
  const [metrics, setMetrics] = useState<MetricDef[]>([]);
  const [active, setActive] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);

  const [typeDraft, setTypeDraft] = useState<TypeDraft | null>(null);
  const [metricDraft, setMetricDraft] = useState<MetricDraft | null>(null);
  const [formError, setFormError] = useState('');
  const [notice, setNotice] = useState('');
  const [coverage, setCoverage] = useState<TypeCoverage | null>(null);

  const { view } = useMechopsPermissions();
  const canWrite = hasObjAct(view, TYPE_WRITE);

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

  // EP-1 缺口提示（HLD 8.3）：一次类型登记要同时配好指标 / 规则模板 /
  // 视图模板 / 采集模板，缺哪一项都在这里点名。
  const loadCoverage = useCallback(async () => {
    if (!active) { setCoverage(null); return; }
    try {
      setCoverage(await listResourceTypeCoverage(active));
    } catch {
      setCoverage(null); // coverage is advisory; never blocks the page
    }
  }, [active]);

  useEffect(() => { void loadTypes(); }, [loadTypes]);
  useEffect(() => { void loadMetrics(); }, [loadMetrics]);
  useEffect(() => { void loadCoverage(); }, [loadCoverage]);

  async function toggle(t: ResourceType) {
    try {
      await updateResourceType(t.name, { enabled: !t.enabled });
      await loadTypes();
    } catch (err) {
      setError(err);
    }
  }

  async function submitType() {
    if (!typeDraft) return;
    setFormError('');
    try {
      const created = await createResourceType({
        name: typeDraft.name.trim(),
        display_name_zh: typeDraft.display_name_zh.trim(),
        display_name_en: typeDraft.display_name_en.trim() || typeDraft.display_name_zh.trim(),
        category: typeDraft.category as ResourceType['category'],
        status_source: typeDraft.status_source,
        spec_schema_json: typeDraft.spec_schema_json,
        subtype_defs_json: typeDraft.subtype_defs_json,
      });
      setTypeDraft(null);
      setNotice(tr(`类型 ${created.name} 已登记；请继续补齐指标、规则模板、视图模板与采集模板。`,
        `Type ${created.name} registered. Next: metrics, rule templates, view templates and collect profiles.`));
      setActive(created.name);
      await loadTypes();
    } catch (err) {
      setFormError(err instanceof Error ? err.message : String(err));
    }
  }

  async function submitMetric() {
    if (!metricDraft || !active) return;
    setFormError('');
    const code = metricDraft.source_field.trim();
    try {
      await createMetricDef({
        resource_type: active,
        // 指标全名由界面拼好，避免 operator 手打前缀打错后被后端拒绝。
        metric_name: `mechops_${active}_${code}`,
        source_field: code,
        unit: metricDraft.unit.trim(),
        value_type: metricDraft.value_type,
        direction: metricDraft.direction,
      });
      setMetricDraft(null);
      setNotice(tr(`指标 mechops_${active}_${code} 已登记。`, `Metric mechops_${active}_${code} registered.`));
      await loadMetrics();
      await loadCoverage();
    } catch (err) {
      setFormError(err instanceof Error ? err.message : String(err));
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
        actions={
          <div className="flex gap-2">
            <Button variant="ghost" onClick={() => void loadTypes()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>
            <Button
              disabled={!canWrite}
              title={canWrite ? undefined : tr('只读账号不能登记类型（缺少 mechops:types:write）', 'Read-only accounts cannot register types (needs mechops:types:write)')}
              onClick={() => { setFormError(''); setMetricDraft(null); setTypeDraft({ ...emptyTypeDraft }); }}
            >{tr('新增类型', 'New type')}</Button>
          </div>
        }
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
                  onClick={() => { setActive(t.name); setNotice(''); setFormError(''); }}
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
          {notice ? (
            <div role="status" className="rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">{notice}</div>
          ) : null}

          {typeDraft ? (
            <Card className="space-y-3 p-4">
              <h2 className="text-sm font-medium text-zinc-300">{tr('登记新类型', 'Register a new type')}</h2>
              <div className="grid gap-3 md:grid-cols-4">
                <div>
                  <Label htmlFor="type-name">{tr('类型键（name）', 'Type key (name)')}</Label>
                  <Input id="type-name" className="mt-1" value={typeDraft.name}
                    placeholder="toll_robot"
                    onChange={(e) => setTypeDraft({ ...typeDraft, name: e.target.value })} />
                </div>
                <div>
                  <Label htmlFor="type-zh">{tr('中文名', 'Chinese name')}</Label>
                  <Input id="type-zh" className="mt-1" value={typeDraft.display_name_zh}
                    onChange={(e) => setTypeDraft({ ...typeDraft, display_name_zh: e.target.value })} />
                </div>
                <div>
                  <Label htmlFor="type-en">{tr('英文名', 'English name')}</Label>
                  <Input id="type-en" className="mt-1" value={typeDraft.display_name_en}
                    onChange={(e) => setTypeDraft({ ...typeDraft, display_name_en: e.target.value })} />
                </div>
                <div>
                  <Label htmlFor="type-category">{tr('分类', 'Category')}</Label>
                  <Select id="type-category" className="mt-1 w-full" value={typeDraft.category}
                    onValueChange={(v) => setTypeDraft({ ...typeDraft, category: v })}
                    options={categoryOptions} aria-label={tr('分类', 'Category')} />
                </div>
                <div>
                  <Label htmlFor="type-source">{tr('状态来源', 'Status source')}</Label>
                  <Select id="type-source" className="mt-1 w-full" value={typeDraft.status_source}
                    onValueChange={(v) => setTypeDraft({ ...typeDraft, status_source: v })}
                    options={statusSourceOptions} aria-label={tr('状态来源', 'Status source')} />
                </div>
                <div className="md:col-span-2">
                  <Label htmlFor="type-subtypes">{tr('子类型（JSON 数组）', 'Subtypes (JSON array)')}</Label>
                  <Input id="type-subtypes" className="mt-1 font-mono text-[11px]" value={typeDraft.subtype_defs_json}
                    onChange={(e) => setTypeDraft({ ...typeDraft, subtype_defs_json: e.target.value })} />
                </div>
                <div>
                  <Label htmlFor="type-spec">{tr('规格 Schema（JSON）', 'Spec schema (JSON)')}</Label>
                  <Textarea id="type-spec" className="mt-1 font-mono text-[11px]" rows={3} value={typeDraft.spec_schema_json}
                    onChange={(e) => setTypeDraft({ ...typeDraft, spec_schema_json: e.target.value })} />
                </div>
              </div>
              {formError ? <div role="alert" className="text-xs text-red-300">{formError}</div> : null}
              <div className="flex gap-2">
                <Button onClick={() => void submitType()}>{tr('登记', 'Register')}</Button>
                <Button variant="ghost" onClick={() => { setTypeDraft(null); setFormError(''); }}>{tr('取消', 'Cancel')}</Button>
              </div>
            </Card>
          ) : null}

          {current && (
            <Card className="p-4">
              <div className="grid gap-3 text-xs text-zinc-400 md:grid-cols-4">
                <div><div className="text-zinc-500">{tr('分类', 'Category')}</div><div className="mt-0.5 text-zinc-200">{current.category}</div></div>
                <div><div className="text-zinc-500">{tr('状态来源', 'Status source')}</div><div className="mt-0.5 text-zinc-200">{current.status_source}</div></div>
                <div><div className="text-zinc-500">{tr('内置', 'Built-in')}</div><div className="mt-0.5 text-zinc-200">{current.builtin ? tr('是（只能停用）', 'Yes (disable only)') : tr('否', 'No')}</div></div>
                <div>
                  <div className="text-zinc-500">{tr('启用', 'Enabled')}</div>
                  <Button size="sm" variant={current.enabled ? 'ghost' : 'primary'} className="mt-0.5"
                    disabled={!canWrite}
                    title={canWrite ? undefined : tr('只读账号不能停用类型（缺少 mechops:types:write）', 'Read-only accounts cannot disable types')}
                    onClick={() => void toggle(current)}>
                    {current.enabled ? tr('停用', 'Disable') : tr('启用', 'Enable')}
                  </Button>
                </div>
              </div>
              {coverage ? (
                <div className="mt-3 rounded border border-zinc-800/60 px-3 py-2 text-[11px] text-zinc-400">
                  <span className="text-zinc-500">{tr('EP-1 配套对象：', 'EP-1 companions: ')}</span>
                  <span className={coverage.metric_defs > 0 ? 'text-zinc-300' : 'text-amber-300'}>{tr('指标', 'metrics')} {coverage.metric_defs}</span>
                  <span className="mx-1">·</span>
                  <span className={coverage.rule_templates > 0 ? 'text-zinc-300' : 'text-amber-300'}>{tr('规则模板', 'rules')} {coverage.rule_templates}</span>
                  <span className="mx-1">·</span>
                  <span className={coverage.view_templates > 0 ? 'text-zinc-300' : 'text-amber-300'}>{tr('视图模板', 'views')} {coverage.view_templates}</span>
                  <span className="mx-1">·</span>
                  <span className={coverage.collect_profiles > 0 ? 'text-zinc-300' : 'text-amber-300'}>{tr('采集模板', 'profiles')} {coverage.collect_profiles}</span>
                  <span className="mx-1">·</span>
                  <span className="text-zinc-300">{tr('台账资源', 'resources')} {coverage.resources}</span>
                  {coverage.metric_defs + coverage.rule_templates + coverage.view_templates + coverage.collect_profiles < 4 ? (
                    <div className="mt-1 text-amber-300">
                      {tr('还有配套对象未配置：新类型此刻能建台账，但采集/告警/视图不会自动生效。',
                        'Some companions are still missing: the type can hold ledger rows, but collection/alerts/views will not work yet.')}
                    </div>
                  ) : null}
                </div>
              ) : null}
              <div className="mt-3 text-xs text-zinc-500">{tr('子类型', 'Subtypes')}</div>
              <div className="mt-1 font-mono text-[11px] text-zinc-300 break-all">{current.subtype_defs_json || '[]'}</div>
              <div className="mt-3 text-xs text-zinc-500">{tr('规格 Schema', 'Spec schema')}</div>
              <pre className="mt-1 max-h-40 overflow-auto rounded bg-zinc-950/60 p-2 text-[11px] text-zinc-400">{current.spec_schema_json || '{}'}</pre>
            </Card>
          )}

          <div>
            <div className="mb-2 flex items-center justify-between">
              <h2 className="text-sm font-medium text-zinc-300">{tr('指标字典', 'Metric dictionary')}</h2>
              <Button size="sm" disabled={!canWrite || !current}
                title={canWrite ? undefined : tr('只读账号不能新增指标（缺少 mechops:types:write）', 'Read-only accounts cannot add metrics')}
                onClick={() => { setFormError(''); setTypeDraft(null); setMetricDraft({ ...emptyMetricDraft }); }}
              >{tr('新增指标', 'New metric')}</Button>
            </div>

            {metricDraft && current ? (
              <Card className="mb-2 space-y-3 p-4">
                <div className="grid gap-3 md:grid-cols-4">
                  <div>
                    <Label htmlFor="metric-field">{tr('采集字段', 'Source field')}</Label>
                    <Input id="metric-field" className="mt-1 font-mono text-[11px]" value={metricDraft.source_field}
                      placeholder="cpu_usage_pct"
                      onChange={(e) => setMetricDraft({ ...metricDraft, source_field: e.target.value })} />
                    <div className="mt-1 text-[11px] text-zinc-600">
                      {tr('全名自动拼为 ', 'Full name: ')}<code>mechops_{current.name}_{metricDraft.source_field || '<metric>'}</code>
                    </div>
                  </div>
                  <div>
                    <Label htmlFor="metric-unit">{tr('单位', 'Unit')}</Label>
                    <Input id="metric-unit" className="mt-1" value={metricDraft.unit}
                      onChange={(e) => setMetricDraft({ ...metricDraft, unit: e.target.value })} />
                  </div>
                  <div>
                    <Label htmlFor="metric-type">{tr('值类型', 'Value type')}</Label>
                    <Select id="metric-type" className="mt-1 w-full" value={metricDraft.value_type}
                      onValueChange={(v) => setMetricDraft({ ...metricDraft, value_type: v })}
                      options={valueTypeOptions} aria-label={tr('值类型', 'Value type')} />
                  </div>
                  <div>
                    <Label htmlFor="metric-direction">{tr('方向', 'Direction')}</Label>
                    <Select id="metric-direction" className="mt-1 w-full" value={metricDraft.direction}
                      onValueChange={(v) => setMetricDraft({ ...metricDraft, direction: v })}
                      options={directionOptions} aria-label={tr('方向', 'Direction')} />
                  </div>
                </div>
                {formError ? <div role="alert" className="text-xs text-red-300">{formError}</div> : null}
                <div className="flex gap-2">
                  <Button onClick={() => void submitMetric()}>{tr('登记指标', 'Register metric')}</Button>
                  <Button variant="ghost" onClick={() => { setMetricDraft(null); setFormError(''); }}>{tr('取消', 'Cancel')}</Button>
                </div>
              </Card>
            ) : null}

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
