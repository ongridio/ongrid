import { useCallback, useEffect, useState } from 'react';
import { Play, RefreshCw, Trash2 } from 'lucide-react';
import { Button, Card, PageHeader, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  collectHealth, deleteProfile, dispatchCollect, listAdapters, listProfiles, listTargets, testTarget,
  type CollectHealth, type CollectProfile, type CollectTarget,
} from '@/api/mechops';
import { MeTable, InTableEmpty, PageEmpty, StaleBanner, blockState, formatTime } from './_shared';

// Collect — 采集配置：模板 / 目标 / 健康 / Adapter 注册表。
// 单 Edge 目标上限 250、并发 20 的背压在这里可见（健康页 collect_lag_seconds）。
export default function MeChopsCollect() {
  const { tr } = useI18n();
  const [profiles, setProfiles] = useState<CollectProfile[]>([]);
  const [targets, setTargets] = useState<CollectTarget[]>([]);
  const [health, setHealth] = useState<CollectHealth[]>([]);
  const [adapters, setAdapters] = useState<{ key: string; protocols: string[] }[]>([]);
  const [edgeFilter, setEdgeFilter] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [loading, setLoading] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const edgeId = edgeFilter ? Number(edgeFilter) : undefined;
      const [p, t, h, a] = await Promise.all([
        listProfiles({ page: 1, page_size: 50 }),
        listTargets({ page: 1, page_size: 50, edge_id: edgeId }),
        collectHealth(edgeId),
        listAdapters(),
      ]);
      setProfiles(p.items ?? []);
      setTargets(t.items ?? []);
      setHealth(h.items ?? []);
      setAdapters(a.items ?? []);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [edgeFilter]);

  useEffect(() => { void load(); }, [load]);

  async function dispatch(edgeId: number) {
    setBusy(true);
    try {
      await dispatchCollect(edgeId);
      await load();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  // 四个列表共用一次并行拉取：失败时四块一起空，因此错误卡按页级处理；
  // 目标列表另有 Edge 筛选，筛到 0 条是 no-result 而非 empty。
  const pageState = blockState({
    error,
    rowCount: profiles.length + targets.length + health.length + adapters.length,
    loading,
    hasFilters: edgeFilter !== '',
  });

  return (
    <div className="flex flex-col">
      <PageHeader
        title={tr('采集配置', 'Collection configuration')}
        subtitle={tr('模板 → 目标 → 代际下发；短周期模板强制 timeout ≤ 3s 且 retry ≤ 1', 'Profile → target → generation dispatch; short cycles force timeout ≤ 3s and retry ≤ 1')}
        actions={<Button variant="ghost" onClick={() => void load()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>}
        extra={
          <Select
            value={edgeFilter}
            onValueChange={setEdgeFilter}
            options={[
              { value: '', label: tr('全部 Edge', 'All edges') },
              { value: '1', label: 'Edge #1' },
              { value: '2', label: 'Edge #2' },
            ]}
            className="w-40"
            aria-label={tr('Edge 筛选', 'Edge filter')}
          />
        }
      />

      <div className="space-y-5 px-6 py-4">
        {pageState === 'ready' && error ? <StaleBanner error={error} /> : null}
        {pageState === 'error' || pageState === 'forbidden' ? (
          <PageEmpty
            reason={pageState}
            action={<Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>}
          />
        ) : pageState === 'loading' ? null : (
        <>
        <section>
          <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('采集模板', 'Profiles')}</h2>
          <MeTable head={[tr('模板', 'Profile'), tr('类型', 'Type'), tr('协议', 'Protocol'), tr('周期', 'Interval'), tr('超时', 'Timeout'), tr('重试', 'Retry'), tr('操作', 'Actions')]}>
            {profiles.length === 0 ? (
              <InTableEmpty
                title={tr('暂无采集模板', 'No profiles')}
                hint={tr('迁移会播种 9 类默认模板', 'Migration seeds one default per type')}
              />
            ) : profiles.map((p) => (
              <tr key={p.id} className="border-b border-zinc-800/40 last:border-0">
                <td className="px-3 py-2"><div className="text-zinc-200">{p.name}</div><div className="font-mono text-[11px] text-zinc-500">{p.profile_code}</div></td>
                <td className="px-3 py-2 text-zinc-300">{p.resource_type}</td>
                <td className="px-3 py-2 text-zinc-300">{p.protocol}</td>
                <td className="px-3 py-2 tabular-nums text-zinc-300">{p.interval_seconds}s</td>
                <td className="px-3 py-2 tabular-nums text-zinc-300">{p.timeout_ms}ms</td>
                <td className="px-3 py-2 tabular-nums text-zinc-300">{p.retry_max}</td>
                <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                  <Button size="sm" variant="ghost" onClick={async () => {
                    if (!window.confirm(tr('确认删除该模板？', 'Delete this profile?'))) return;
                    try { await deleteProfile(p.id); await load(); } catch (err) { setError(err); }
                  }}><Trash2 size={13} /></Button>
                </td>
              </tr>
            ))}
          </MeTable>
        </section>

        <section>
          <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('采集目标', 'Targets')}</h2>
          <MeTable head={[tr('目标', 'Target'), tr('资源', 'Resource'), tr('Edge', 'Edge'), tr('端点', 'Endpoint'), tr('状态', 'State'), tr('代际', 'Generation'), tr('最近采集', 'Last collect'), tr('操作', 'Actions')]}>
            {targets.length === 0 ? (
              <InTableEmpty
                reason={edgeFilter !== '' ? 'no-result' : 'empty'}
                title={tr('暂无采集目标', 'No targets')}
                hint={edgeFilter !== ''
                  ? tr('切换或清除 Edge 筛选项后重试', 'Change or clear the edge filter and retry')
                  : tr('在资产台账绑定模板与 Edge 后生成', 'Bind a profile and an edge in the asset ledger')}
              />
            ) : targets.map((t) => (
              <tr key={t.id} className="border-b border-zinc-800/40 last:border-0">
                <td className="px-3 py-2 font-mono text-[11px] text-zinc-300">{t.target_key}</td>
                <td className="px-3 py-2 text-zinc-300">{t.resource_id ?? '—'}</td>
                <td className="px-3 py-2 text-zinc-300">{t.edge_id}</td>
                <td className="px-3 py-2 text-zinc-400">{t.endpoint || '—'}</td>
                <td className="px-3 py-2 text-zinc-300">{t.state}</td>
                <td className="px-3 py-2 tabular-nums text-zinc-400">{t.generation}</td>
                <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(t.last_collect_at)}</td>
                <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                  <div className="flex gap-1">
                    <Button size="sm" variant="ghost" onClick={async () => {
                      try {
                        const r = await testTarget(t.id);
                        setError(r.reachable ? '' : (r.error || tr('不可达', 'Unreachable')));
                        if (r.reachable) window.alert(tr(`可达，${r.latency_ms}ms`, `Reachable in ${r.latency_ms}ms`));
                      } catch (err) { setError(err); }
                    }}><Play size={13} /></Button>
                    <Button size="sm" variant="ghost" disabled={busy} onClick={() => void dispatch(t.edge_id)}>
                      {tr('下发', 'Dispatch')}
                    </Button>
                  </div>
                </td>
              </tr>
            ))}
          </MeTable>
        </section>

        <div className="grid gap-4 lg:grid-cols-2">
          <Card className="p-4">
            <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('采集健康', 'Collection health')}</h2>
            <ul className="space-y-1 text-xs text-zinc-400">
              {health.length === 0 && <li>{tr('暂无目标', 'No targets')}</li>}
              {health.map((h) => (
                <li key={h.target_id} className="flex items-center justify-between gap-2">
                  <span className="truncate font-mono text-[11px] text-zinc-300">{h.target_key}</span>
                  <span className={h.collect_lag_seconds > 60 ? 'text-amber-300' : 'text-zinc-500'}>
                    {h.state} · lag {h.collect_lag_seconds}s
                  </span>
                </li>
              ))}
            </ul>
            <p className="mt-2 text-[11px] text-zinc-600">{tr('顺延 ≥2 个采集周期会生成 P3 采集健康告警。', 'A lag ≥ 2 intervals raises a P3 collection-health alert.')}</p>
          </Card>

          <Card className="p-4">
            <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('协议适配器注册表', 'Adapter registry')}</h2>
            <ul className="space-y-1 text-xs text-zinc-400">
              {adapters.map((a) => (
                <li key={a.key} className="flex items-center justify-between gap-2">
                  <span className="font-mono text-[11px] text-zinc-300">{a.key}</span>
                  <span className="text-zinc-500">{a.protocols.join(', ')}</span>
                </li>
              ))}
            </ul>
            <p className="mt-2 text-[11px] text-zinc-600">{tr('新增协议 = 新增 Adapter 实现 + 注册表一行，不改 Manager。', 'A new protocol = one adapter + one registry line; the manager stays untouched.')}</p>
          </Card>
        </div>
        </>
        )}
      </div>
    </div>
  );
}
