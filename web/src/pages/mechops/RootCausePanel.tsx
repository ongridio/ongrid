// RootCausePanel — 症状详情的「根因 Top-5 + 贡献值 + 回退标注」（FR-402 / FR-604 /
// §3.10 P3）。
//
// 三件必须做到的事（缺一条这块就不能上线）：
//
//  1. **回退必须标注**：后端 `retrieval_mode` 是 7 值闭集，只有 `knowledge` 是
//     语义检索（知识库命中）；其余六档（拓扑/模板/族/自证）都是证据强度递减的
//     回退。不标注，运维会把「只有模板兜底」读成「知识库给出的根因」——那是最
//     贵的一种误读。
//  2. **失败必须独立**：这一块读的是诊断面（root-causes），事件链读的是告警面。
//     根因 500 只能让这一块变成一行重试，**不能**把事件链与投递记录带崩。
//  3. **两个刻度不许混**：`score` 是总分（后端按 retrieval_mode 给预算），
//     `max_score` 是刻度上限，`contribution` 是每条在 score 里占的份数
//     （Σ contribution == score）。所以贡献值条的分母是 `max_score`，不是 100。
//
// 403 走 _shared 的 forbidden 口径（不另写文案），与页面内其它数据块同一个答案。
import { useCallback, useEffect, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { Button } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  ROOT_CAUSE_AXIS_FAULT_CODE,
  ROOT_CAUSE_DEGRADED_TOPOLOGY,
  ROOT_CAUSE_SEMANTIC_MODES,
  rootCauses,
  type RootCauseCandidate,
  type RootCauseView,
} from '@/api/mechops';
import { InCardEmpty, errorText, isForbidden } from './_shared';

/** clamp01 keeps a bad ratio from drawing a bar outside its track. */
function clamp01(v: number): number {
  if (!Number.isFinite(v) || v <= 0) return 0;
  return v > 1 ? 1 : v;
}

export function RootCausePanel({ incidentId }: { incidentId: number }) {
  const { tr } = useI18n();
  const [view, setView] = useState<RootCauseView | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);

  // 只依赖 incidentId：Alerts 每 15s 轮询一次列表，把这块挂进轮询会让"根因"变成
  // 一个每分钟重算四次的东西，而它其实是"生成时刻"的快照（generated_at）。
  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await rootCauses(incidentId, 5);
      setView(res);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [incidentId]);

  useEffect(() => { void load(); }, [load]);

  if (error && isForbidden(error)) {
    return (
      <div className="border-t border-zinc-800/60 pt-3">
        <div className="mb-1 text-xs text-zinc-500">{tr('根因 Top-5', 'Top-5 root causes')}</div>
        <InCardEmpty reason="forbidden" error={error} />
      </div>
    );
  }

  if (error) {
    return (
      <div className="border-t border-zinc-800/60 pt-3">
        <div className="mb-1 text-xs text-zinc-500">{tr('根因 Top-5', 'Top-5 root causes')}</div>
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-2 rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200"
        >
          <span className="min-w-0 break-words">
            {tr('根因取数失败：', 'Failed to load root causes: ')}
            {errorText(error)}
          </span>
          <Button size="sm" variant="ghost" onClick={() => void load()}>
            {tr('重试', 'Retry')}
          </Button>
        </div>
      </div>
    );
  }

  if (loading && !view) {
    return (
      <div className="border-t border-zinc-800/60 pt-3">
        <div className="mb-1 text-xs text-zinc-500">{tr('根因 Top-5', 'Top-5 root causes')}</div>
        <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
      </div>
    );
  }

  if (!view) return null;

  const candidates: RootCauseCandidate[] = view.candidates ?? [];
  const sum = candidates.reduce((acc, c) => acc + (c.contribution ?? 0), 0);
  const maxScore = view.max_score > 0 ? view.max_score : 1;
  const fallback = !ROOT_CAUSE_SEMANTIC_MODES.includes(view.retrieval_mode);
  const axisFallback = view.axis === ROOT_CAUSE_AXIS_FAULT_CODE;
  const topologyMissing = (view.degraded ?? []).includes(ROOT_CAUSE_DEGRADED_TOPOLOGY);
  const degraded = view.degraded ?? [];

  return (
    <div className="space-y-2 border-t border-zinc-800/60 pt-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="text-xs text-zinc-500">{tr('根因 Top-5', 'Top-5 root causes')}</div>
        {/* Σ contribution 与 score 的对照是**后端不变量的自检**：两个数不相等
            说明这份响应被截断或被改过，界面上必须看得见，而不是照画。 */}
        <div className="text-[11px] text-zinc-500">
          {tr(
            `贡献值合计 ${sum}/${view.score}`,
            `Total contribution ${sum}/${view.score}`,
          )}
        </div>
      </div>

      {(fallback || axisFallback) ? (
        <div className="flex flex-wrap items-center gap-1.5">
          {fallback ? (
            <span className="rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[11px] text-amber-300">
              {tr(`回退：${view.retrieval_mode}`, `Fallback: ${view.retrieval_mode}`)}
            </span>
          ) : null}
          {axisFallback ? (
            <span className="rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[11px] text-amber-300">
              {tr('fault_code 回退', 'fault_code fallback')}
            </span>
          ) : null}
        </div>
      ) : null}

      {topologyMissing ? (
        <p className="text-[11px] text-zinc-500">
          {tr('未建拓扑：候选仅基于故障码与历史', 'Topology not built: candidates from fault code and history only')}
        </p>
      ) : null}

      {candidates.length === 0 ? (
        <p className="text-[11px] text-zinc-600">{tr('无根因候选', 'No root cause candidate')}</p>
      ) : (
        <ol className="space-y-2">
          {candidates.map((c) => {
            const width = clamp01(c.contribution / maxScore) * 100;
            return (
              <li key={`${c.rank}-${c.resource_id}`} className="space-y-1">
                <div className="flex items-baseline gap-2 text-xs">
                  <span className="w-6 shrink-0 tabular-nums text-zinc-500">#{c.rank}</span>
                  <span className="min-w-0 flex-1 truncate text-zinc-200" title={c.title}>{c.title}</span>
                  <span className="shrink-0 font-mono text-[11px] text-zinc-500">{c.resource_code}</span>
                </div>
                <div className="flex items-center gap-2 pl-8">
                  <span className="h-1.5 min-w-16 flex-1 overflow-hidden rounded bg-zinc-800" aria-hidden>
                    <span className="block h-1.5 rounded bg-zinc-400" style={{ width: `${width}%` }} />
                  </span>
                  <span className="shrink-0 tabular-nums text-[11px] text-zinc-400">
                    {tr(`贡献 ${c.contribution}/${maxScore}`, `Contribution ${c.contribution}/${maxScore}`)}
                  </span>
                  {/* basis 是出处等级（knowledge / active_incident / fault_history /
                      topology_neighbour / template / family / incident_only）。
                      照原码显示：它是一个契约取值，翻译成中文会让"到底是哪个出处"
                      在日志对账时对不上。 */}
                  <span className="shrink-0 rounded border border-zinc-700 bg-zinc-800/40 px-1.5 py-0.5 font-mono text-[10px] text-zinc-400">
                    {c.basis}
                  </span>
                </div>
              </li>
            );
          })}
        </ol>
      )}

      {degraded.length > 0 ? (
        <p className="text-[11px] text-zinc-500">
          {tr(`降级原因：${degraded.join('、')}`, `Degraded because: ${degraded.join(', ')}`)}
        </p>
      ) : null}

      <div className="flex items-center justify-between gap-2 text-[11px] text-zinc-600">
        <span className="truncate" title={view.generated_at}>
          {view.scoring_version ? tr(`评分版本 ${view.scoring_version}`, `Scoring ${view.scoring_version}`) : null}
        </span>
        <Button size="sm" variant="ghost" onClick={() => void load()} aria-label={tr('刷新根因', 'Refresh root causes')}>
          <RefreshCw size={12} />
        </Button>
      </div>
    </div>
  );
}

export default RootCausePanel;
