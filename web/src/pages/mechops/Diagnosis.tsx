import { useCallback, useEffect, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { Button, Card, PageHeader, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  diagnosisImpact, diagnosisTopology, investigation, listAlerts, listResources,
  type Incident, type MeResource,
} from '@/api/mechops';
import { InTableEmpty, LevelChip, MeTable, PageEmpty, StaleBanner, StatusChip, blockState } from './_shared';

// Diagnosis — 故障定位：台账 + 拓扑 + 影响面 + AI 初始诊断（三键）。
export default function MeChopsDiagnosis() {
  const { tr } = useI18n();
  const [resources, setResources] = useState<MeResource[]>([]);
  const [alerts, setAlerts] = useState<Incident[]>([]);
  const [resourceID, setResourceID] = useState('');
  const [incidentID, setIncidentID] = useState('');
  const [affected, setAffected] = useState<MeResource[]>([]);
  const [sites, setSites] = useState<string[]>([]);
  const [summary, setSummary] = useState<Record<string, number>>({});
  const [topo, setTopo] = useState<{ nodes: { node_id: number; name: string; node_type: string; distance: number }[]; edges: { source: string; target: string }[] }>({ nodes: [], edges: [] });
  const [inv, setInv] = useState<{ code_findings: Record<string, unknown>[]; root_cause_hypothesis: string; field_evidence: string[]; status: string } | null>(null);
  const [error, setError] = useState('');

  useEffect(() => {
    void listResources({ page: 1, page_size: 100 }).then((r) => setResources(r.items ?? [])).catch(() => setResources([]));
    void listAlerts({ page: 1, page_size: 50, status: 'open' }).then((r) => setAlerts(r.items ?? [])).catch(() => setAlerts([]));
  }, []);

  const run = useCallback(async () => {
    setError('');
    try {
      if (resourceID) {
        const id = Number(resourceID);
        const [impact, topology] = await Promise.all([
          diagnosisImpact({ resource_id: id }),
          diagnosisTopology(id, 6),
        ]);
        setAffected(impact.affected_resources ?? []);
        setSites(impact.affected_sites ?? []);
        setSummary(impact.summary ?? {});
        setTopo({
          nodes: (topology.nodes ?? []).map((n) => ({ node_id: n.node_id, name: n.name, node_type: n.node_type, distance: n.distance })),
          edges: (topology.edges ?? []).map((e) => ({ source: e.source, target: e.target })),
        });
      }
      if (incidentID) {
        setInv(await investigation(Number(incidentID)));
      }
    } catch (err) {
      setError((err as Error).message);
    }
  }, [resourceID, incidentID]);

  // 本页是选择驱动的：三个区块的「空」是「尚未选择」，不是数据为空（HLD 8.5
  // 已注明）。只有 error / forbidden 才整块替换内容区，其余状态照常渲染选择占位。
  const hasResult = topo.nodes.length > 0 || affected.length > 0 || inv !== null;
  const pageState = blockState({ error, rowCount: hasResult ? 1 : 0 });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('故障定位', 'Diagnosis')}
        subtitle={tr('区分「代码发现 / 根因推测 / 现场证据」，影响面按路段与桩号聚合', 'Separates code findings, hypotheses and field evidence; impact is grouped by section and stake')}
        actions={<Button variant="ghost" onClick={() => void run()}><RefreshCw size={14} className="mr-1" />{tr('开始定位', 'Run')}</Button>}
        extra={
          <div className="flex flex-wrap gap-2">
            <Select
              value={resourceID}
              onValueChange={setResourceID}
              options={[{ value: '', label: tr('选择资源', 'Pick a resource') },
                ...resources.map((r) => ({ value: String(r.id), label: `${r.resource_code} · ${r.name}` }))]}
              className="w-72" searchable aria-label={tr('资源', 'Resource')} />
            <Select
              value={incidentID}
              onValueChange={setIncidentID}
              options={[{ value: '', label: tr('选择告警', 'Pick an alert') },
                ...alerts.map((a) => ({ value: String(a.id), label: `#${a.id} ${a.title}` }))]}
              className="w-72" searchable aria-label={tr('告警', 'Alert')} />
          </div>
        }
      />

      <div className="space-y-4 px-6 py-4">
        {pageState === 'ready' && error ? <StaleBanner error={error} /> : null}
        {pageState === 'error' || pageState === 'forbidden' ? (
          <PageEmpty
            reason={pageState}
            error={error}
            action={<Button onClick={() => void run()}>{tr('重试', 'Retry')}</Button>}
          />
        ) : (
        <>
        <div className="grid gap-4 lg:grid-cols-3">
          <Card className="p-4 lg:col-span-2">
            <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('拓扑与传播路径', 'Topology & propagation')}</h2>
            {topo.nodes.length === 0 ? (
              <p className="text-xs text-zinc-500">{tr('选择资源后展示其拓扑邻居', 'Pick a resource to render its neighbours')}</p>
            ) : (
              <>
                <div className="flex flex-wrap gap-2 text-xs">
                  {topo.nodes.map((n) => (
                    <span key={`${n.node_id}-${n.distance}`} className="rounded border border-zinc-700 bg-zinc-800/40 px-2 py-1 text-zinc-300">
                      {n.name || `#${n.node_id}`}
                      <span className="ml-1 text-zinc-500">{n.node_type} · d{n.distance}</span>
                    </span>
                  ))}
                </div>
                <p className="mt-2 text-[11px] text-zinc-600">
                  {tr('仅 Propagates=true 的边参与影响面，深度上限 6，visited 集合断环。',
                    'Only Propagates=true edges count; depth ≤ 6 with a visited set to break cycles.')}
                </p>
              </>
            )}
          </Card>

          <Card className="p-4">
            <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('影响面', 'Impact surface')}</h2>
            <div className="text-xs text-zinc-400">
              <div>{tr('受影响资源', 'Affected resources')}：{affected.length}</div>
              <div>{tr('受影响点位', 'Affected sites')}：{sites.length}</div>
              <div className="mt-1 space-y-0.5">
                {Object.entries(summary).map(([k, v]) => (<div key={k} className="flex justify-between"><span>{k}</span><span>{v}</span></div>))}
              </div>
            </div>
          </Card>
        </div>

        <section>
          <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('受影响资源清单', 'Affected resources')}</h2>
          <MeTable head={[tr('资产编号', 'Code'), tr('名称', 'Name'), tr('类型', 'Type'), tr('状态', 'Status'), tr('桩号', 'Stake')]}>
            {affected.length === 0 ? (
              <InTableEmpty title={tr('尚未计算影响面', 'Impact not computed yet')} hint={tr('选择资源后点击「开始定位」', 'Pick a resource and run the diagnosis')} />
            ) : affected.map((r) => (
              <tr key={r.id} className="border-b border-zinc-800/40 last:border-0">
                <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{r.resource_code}</td>
                <td className="px-3 py-2 text-zinc-200">{r.name}</td>
                <td className="px-3 py-2 text-zinc-400">{r.resource_type}</td>
                <td className="px-3 py-2"><StatusChip status={r.status} /></td>
                <td className="px-3 py-2 text-zinc-400">{r.stake_number || '—'}</td>
              </tr>
            ))}
          </MeTable>
        </section>

        <section>
          <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('根因结论（三键）', 'Investigation (three keys)')}</h2>
          {!inv ? (
            <PageEmpty title={tr('尚未选择告警', 'No alert selected')} hint={tr('AI 初始诊断结论在此展示；不可用时三键仍存在但为空', 'Shown here when available; the three keys exist even when empty')} />
          ) : (
            <div className="grid gap-3 md:grid-cols-3">
              <Card className="p-3">
                <div className="mb-1 flex items-center justify-between text-xs text-zinc-500">
                  <span>{tr('代码发现', 'code_findings')}</span>
                  <LevelChip level={inv.status === 'ok' ? 'P4' : 'P3'} />
                </div>
                <pre className="max-h-40 overflow-auto text-[11px] text-zinc-400">{JSON.stringify(inv.code_findings, null, 2)}</pre>
              </Card>
              <Card className="p-3">
                <div className="mb-1 text-xs text-zinc-500">{tr('根因推测', 'root_cause_hypothesis')}</div>
                <div className="text-xs text-zinc-300">{inv.root_cause_hypothesis || '—'}</div>
              </Card>
              <Card className="p-3">
                <div className="mb-1 text-xs text-zinc-500">{tr('现场证据', 'field_evidence')}</div>
                <ul className="max-h-40 space-y-1 overflow-auto text-[11px] text-zinc-400">
                  {inv.field_evidence.length === 0 && <li className="text-zinc-600">—</li>}
                  {inv.field_evidence.map((e, i) => <li key={i}>{e}</li>)}
                </ul>
              </Card>
            </div>
          )}
        </section>
        </>
        )}
      </div>
    </div>
  );
}
