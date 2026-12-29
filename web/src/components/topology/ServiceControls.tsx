import { useMemo } from 'react';
import type { NodeListResp, ServiceScope, TopologyNode } from '@/api/topology';
import { Button } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { cn } from '@/lib/cn';
import { isReportedService, serviceContext } from './services';

export function ServiceFilter({ scope, onChange, result }: {
  scope: ServiceScope;
  onChange: (value: ServiceScope) => void;
  result?: NodeListResp;
}) {
  const { tr } = useI18n();
  const hidden = result?.hidden_services ?? 0;
  const snapshot = result?.service_snapshot;
  return (
    <>
      <div role="group" aria-label={tr('服务范围', 'Service scope')}
        className="inline-flex max-w-full flex-wrap items-center rounded-lg border border-border bg-card p-0.5">
        {(['recent', 'all'] as const).map(value => (
          <Button key={value} size="sm" variant="plain" aria-pressed={scope === value}
            onClick={() => onChange(value)}
            className={cn('rounded-md px-2 text-xs', scope === value ? 'bg-indigo-500/15 text-indigo-600 dark:text-indigo-300' : 'text-text-muted')}>
            {value === 'recent' ? tr('近 5 分钟活跃', 'Active in last 5 min') : tr('全部服务', 'All services')}
          </Button>
        ))}
      </div>
      {snapshot === 'pending' || snapshot === 'stale' ? (
        <span role="status" className="text-xs text-amber-700 dark:text-amber-300">
          {snapshot === 'pending'
            ? tr('等待首次同步，保留已有服务状态', 'Waiting for first sync. Showing saved service state.')
            : tr('服务同步延迟，显示上次成功同步的结果', 'Service sync delayed. Showing the last successful snapshot.')}
        </span>
      ) : scope === 'recent' && hidden > 0 && (
        <span className="text-xs text-text-muted">{tr(`已隐藏 ${hidden} 个近期无上报的服务`, `${hidden} inactive services hidden`)}</span>
      )}
    </>
  );
}

export function ServiceInfo({ node }: { node: TopologyNode }) {
  const { tr, locale } = useI18n();
  if (!isReportedService(node)) return null;
  const status = node.service_active == null ? tr('待同步', 'Pending')
    : node.service_active ? tr('近期活跃', 'Recently active') : tr('近期无上报', 'Inactive');
  const context = serviceContext(node);
  return (
    <span className="mt-1 block text-[11px] text-text-muted">
      <span className="block truncate" title={context}>{context}</span>
      <span>{status}{node.last_seen_at && (
        <span> · {tr('最近上报', 'Last seen')} {new Date(node.last_seen_at).toLocaleString(locale)}</span>
      )}</span>
    </span>
  );
}

// Keep unconnected nodes reachable without shrinking the graph to fit them.
// Name prefixes are for browsing only. Each item still opens its own node ID.
export function DisconnectedNodes({ nodes, selectedID, onSelect, standalone }: {
  nodes: TopologyNode[];
  selectedID?: number;
  onSelect: (node: TopologyNode) => void;
  standalone: boolean;
}) {
  const { tr } = useI18n();
  const { current, history } = useMemo(() => {
    const current: TopologyNode[] = [];
    const history = new Map<string, TopologyNode[]>();
    for (const node of nodes) {
      if (node.service_active !== false) {
        current.push(node);
        continue;
      }
      const prefix = node.name.match(/^[^./_-]+[./_-]/)?.[0] ?? '';
      if (!history.has(prefix)) history.set(prefix, []);
      history.get(prefix)!.push(node);
    }
    const others: TopologyNode[] = [];
    for (const [key, group] of history) {
      if (!key || group.length < 3) {
        others.push(...group);
        history.delete(key);
      }
    }
    if (others.length) history.set('', others);
    return { current, history };
  }, [nodes]);
  const cards = (items: TopologyNode[]) => (
    <div className="mt-1.5 grid grid-cols-[repeat(auto-fill,minmax(min(100%,12rem),1fr))] gap-1.5">
      {items.map(n => {
        const label = serviceContext(n) || n.type;
        return (
          <button type="button" key={n.id} title={`${n.name} · ${label}`}
            onClick={() => onSelect(n)} aria-pressed={n.id === selectedID}
            className="min-w-0 rounded-md border border-border bg-card px-2.5 py-1.5 text-left hover:border-indigo-400 aria-pressed:border-indigo-500">
            <span className="block truncate text-xs font-medium">{n.name}</span>
            <span className="block truncate text-[11px] text-text-muted">{label}</span>
          </button>
        );
      })}
    </div>
  );
  return (
    <section className={cn('overflow-y-auto border-t border-border px-4 py-3 text-xs max-sm:pb-16', standalone ? 'flex-1' : 'max-h-[34%] shrink-0')}>
      <div className="text-text-muted">{tr(`无连线 · ${nodes.length} 个节点`, `Unconnected · ${nodes.length} nodes`)}</div>
      {current.length > 0 && cards(current)}
      {history.size > 0 && (
        <div className="mt-2">
          <span className="text-text-muted">{tr(`近期无上报 · ${nodes.length - current.length} 个服务`, `Inactive · ${nodes.length - current.length} services`)}</span>
          {[...history].map(([prefix, group]) => (
            <details key={prefix} className="mt-1">
              <summary className="cursor-pointer break-all py-1">{prefix ? prefix + '*' : tr('其他', 'Other')} × {group.length}</summary>
              {cards(group)}
            </details>
          ))}
        </div>
      )}
    </section>
  );
}
