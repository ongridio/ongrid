import { useCallback, useEffect, useMemo, useState } from 'react';
import { X } from 'lucide-react';
import { Button, Dialog, DialogContent, DialogTitle, Input, Label, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { listEdges } from '@/api/edges';
import {
  createTarget, listProfiles, listTargets,
  type CollectProfile, type MeResource, type ResourceCollectInfo,
} from '@/api/mechops';
import { errorText } from './_shared';

// ---------------------------------------------------------------------------
// BindCollectDialog — R-02: bind a ledger asset to a collect target without
// leaving the ledger. Reuses the same endpoints the Collect page uses.
//
// A non-ICMP binding needs an active data contract on the manager side; the
// backend refuses it with a 400. We surface that hint next to the error instead
// of pre-checking, because the contract lives in another module's page.
// ---------------------------------------------------------------------------

const STATE_LABELS: Record<string, [string, string]> = {
  running: ['运行中', 'Running'],
  failed: ['失败', 'Failed'],
  stopped: ['已停用', 'Stopped'],
};

/**
 * BindEdge 是"可绑定到哪台 Edge"的候选（r44 / P1-01）。
 *
 * `targetCount` 是这台 Edge 上已有的采集目标数 —— 默认值就靠它选：**承载最多
 * 采集目标的那台在线 Edge**。为什么不是 id 最小/名字最前：47 上的实情是采集目标
 * 集中在 #22，#1..#21 是空壳；按 id 排序会把新绑定的设备挂到一台没有 profile 的
 * 空边上，提交成功但永远采不到数（"绑了却不通"）。
 */
type BindEdge = { id: number; name: string; status: string; targetCount: number };

/** pickDefaultEdge 选出默认 Edge：在线优先 → 目标数最多 → id 最小（确定性）。 */
export function pickDefaultEdge(edges: BindEdge[]): BindEdge | null {
  const online = edges.filter((e) => e.status === 'online');
  const pool = online.length > 0 ? online : edges;
  if (pool.length === 0) return null;
  return [...pool].sort((a, b) => {
    if (a.targetCount !== b.targetCount) return b.targetCount - a.targetCount;
    return a.id - b.id;
  })[0];
}

export function BindCollectDialog({
  resource,
  existing,
  onClose,
  onBound,
}: {
  resource: MeResource;
  existing?: ResourceCollectInfo | null;
  onClose: () => void;
  onBound: (message: string) => void;
}) {
  const { tr } = useI18n();
  const [profiles, setProfiles] = useState<CollectProfile[]>([]);
  const [edges, setEdges] = useState<BindEdge[]>([]);
  const [profileId, setProfileId] = useState('');
  const [edgeId, setEdgeId] = useState('');
  const [endpoint, setEndpoint] = useState(resource.ip || '');
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [edgeManual, setEdgeManual] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    setError('');
    try {
      const p = await listProfiles({ resource_type: resource.resource_type, page: 1, page_size: 200 });
      const usable = (p.items ?? []).filter((x) => x.enabled);
      setProfiles(usable);
      if (usable.length > 0) setProfileId(String(usable[0].id));
      try {
        // r44 / P1-01：Edge 列表与采集目标**一起**取 —— 默认值要按"这台 Edge 上
        // 已经有多少个采集目标"选，分两次 await 会让默认值在第二份数据到达前
        // 就定下来（那正是"默认值总选中 #1"的成因）。
        const [list, t] = await Promise.all([
          listEdges(),
          listTargets({ page: 1, page_size: 200 }),
        ]);
        const counts = new Map<number, number>();
        for (const target of t.items ?? []) {
          counts.set(target.edge_id, (counts.get(target.edge_id) ?? 0) + 1);
        }
        const rows: BindEdge[] = (list.items ?? []).map((e) => ({
          id: e.id, name: e.name, status: e.status, targetCount: counts.get(e.id) ?? 0,
        }));
        setEdges(rows);
        const pick = pickDefaultEdge(rows);
        if (pick) setEdgeId(String(pick.id));
        setEdgeManual(rows.length === 0);
      } catch {
        // Fall back to edge ids already visible on other collect targets.
        const t = await listTargets({ page: 1, page_size: 200 });
        const ids = Array.from(new Set((t.items ?? []).map((x) => x.edge_id))).sort((a, b) => a - b);
        // 兜底路径没有 Edge 列表 → 在线状态**不可知**（`unknown`），于是"离线禁提交"
        // 这条不会误伤（不猜"它离线了"）。
        setEdges(ids.map((id) => ({ id, name: `Edge #${id}`, status: 'unknown', targetCount: 0 })));
        if (ids.length > 0) setEdgeId(String(ids[0]));
        setEdgeManual(ids.length === 0);
      }
    } catch (err) {
      setError(errorText(err));
    } finally {
      setLoading(false);
    }
  }, [resource.resource_type]);

  useEffect(() => { void load(); }, [load]);

  const bound = existing && existing.target_id ? existing : null;

  // r44 / P1-01③：选中的 Edge 离线 → 禁提交 + 说清楚。
  //
  // `unknown`（兜底路径拿不到 Edge 列表 / 心跳还没上报）**不算离线**：把"不知道"
  // 判成"不能绑"会让兜底路径整条死掉（和 manual 分支一样按"在线不可知"处理）。
  const selectedEdge = edges.find((e) => String(e.id) === edgeId);
  const edgeOffline = selectedEdge?.status === 'offline';
  const hasOnlineEdge = edges.some((e) => e.status === 'online');
  const noOnlineEdge = !edgeManual && edges.length > 0 && !hasOnlineEdge;
  function edgeStatusLabel(status: string, t: typeof tr): string {
    if (status === 'online') return t('在线', 'online');
    if (status === 'offline') return t('离线', 'offline');
    return t('状态未知', 'unknown');
  }
  const profileOptions = useMemo(
    () => profiles.map((p) => ({ value: String(p.id), label: `${p.name} (${p.protocol}, ${p.interval_seconds}s)` })),
    [profiles],
  );

  async function submit() {
    if (!profileId || !edgeId) {
      setError(tr('请选择采集模板与 Edge', 'Pick a profile and an edge'));
      return;
    }
    if (edges.find((e) => String(e.id) === edgeId)?.status === 'offline') {
      // 按钮已 disabled，但回车/程序化提交仍会走到这里 —— 门禁要在用例层也成立。
      setError(tr('该 Edge 离线，无法下发采集', 'That edge is offline; the target cannot be dispatched'));
      return;
    }
    setBusy(true);
    setError('');
    try {
      await createTarget({
        profile_id: Number(profileId),
        resource_id: resource.id,
        edge_id: Number(edgeId),
        endpoint: endpoint.trim() || undefined,
      });
      onBound(tr(
        `已为 ${resource.resource_code} 创建采集目标，等待代际下发。`,
        `Collect target created for ${resource.resource_code}; awaiting dispatch.`,
      ));
    } catch (err) {
      const raw = errorText(err);
      const needsContract = /contract|契约/i.test(raw);
      setError(needsContract
        ? tr(
          `绑定失败：${raw}。该协议需要先在数据契约中为「类型 + 厂商 + 型号」建立 active 契约。`,
          `Bind failed: ${raw}. A non-ICMP protocol needs an active data contract for this type/vendor/model first.`,
        )
        : raw);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="p-5">
        <div className="mb-3 flex items-start justify-between gap-3">
          <div className="min-w-0">
            <DialogTitle className="text-sm font-semibold text-zinc-100">{tr('绑定采集', 'Bind collection')}</DialogTitle>
            <p className="mt-0.5 font-mono text-[11px] text-zinc-500">{resource.resource_code} · {resource.name}</p>
          </div>
          <Button variant="ghost" size="sm" aria-label={tr('关闭绑定采集', 'Close bind dialog')} onClick={onClose}>
            <X size={14} />
          </Button>
        </div>

        {bound ? (
          <div className="space-y-2 text-xs text-zinc-300">
            <p>
              {tr(
                `该资产已绑定采集目标 #${bound.target_id}（Edge #${bound.edge_id}，状态：${tr(...(STATE_LABELS[bound.state] ?? [bound.state, bound.state]))}）。同一资产只能绑定一个采集目标；如需更换请在「采集」页先删除原目标。`,
                `This asset is already bound to target #${bound.target_id} (Edge #${bound.edge_id}, ${tr(...(STATE_LABELS[bound.state] ?? [bound.state, bound.state]))}). One asset can hold one target; delete the old target on the Collection page first.`,
              )}
            </p>
            {bound.failure_reason || bound.last_error ? (
              <p className="text-[11px] text-amber-300">
                {tr('最近失败原因：', 'Last failure: ')}{bound.failure_reason || ''} {bound.last_error || ''}
              </p>
            ) : null}
            <div className="flex justify-end">
              <Button variant="ghost" onClick={onClose}>{tr('关闭', 'Close')}</Button>
            </div>
          </div>
        ) : (
          <>
            <p className="mb-3 text-[11px] text-zinc-500">
              {tr(
                '绑定后由 Edge 按模板周期采集；非 ICMP 协议需要该「类型 + 厂商 + 型号」已有 active 数据契约。',
                'The edge starts polling on the profile interval; non-ICMP protocols require an active data contract for this type/vendor/model.',
              )}
            </p>
            {loading ? (
              <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
            ) : (
              <div className="space-y-3">
                {profiles.length === 0 ? (
                  <p className="rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200">
                    {tr(
                      `没有适用于类型「${resource.resource_type}」的启用采集模板，请先到「采集」页新建模板。`,
                      `No enabled collection profile matches type "${resource.resource_type}"; create one on the Collection page first.`,
                    )}
                  </p>
                ) : null}
                <div>
                  <Label htmlFor="bind-profile">{tr('采集模板', 'Profile')}</Label>
                  <Select
                    id="bind-profile"
                    className="mt-1 w-full"
                    value={profileId}
                    onValueChange={setProfileId}
                    options={profileOptions}
                    disabled={profiles.length === 0}
                    aria-label={tr('采集模板', 'Profile')}
                  />
                </div>
                <div className="grid gap-3 sm:grid-cols-2">
                  <div>
                    <Label htmlFor="bind-edge">{tr('Edge', 'Edge')}</Label>
                    {edgeManual ? (
                      <Input
                        id="bind-edge"
                        className="mt-1"
                        type="number"
                        min={1}
                        value={edgeId}
                        onChange={(e) => setEdgeId(e.target.value)}
                        placeholder={tr('填写 Edge ID', 'Enter edge id')}
                      />
                    ) : (
                      <Select
                        id="bind-edge"
                        className="mt-1 w-full"
                        value={edgeId}
                        onValueChange={setEdgeId}
                        // r44 / P1-01②：选项要能看出**它在线吗**（离线 Edge 下发不了
                        // 采集，绑上去等于白绑）。`icon` 是那个小圆点；`searchable`
                        // 让人在 60 台 Edge 里按名字/编号搜。
                        searchable
                        options={edges.map((e) => ({
                          value: String(e.id),
                          label: `${e.name} (#${e.id})${e.status === 'online' ? '' : tr(` · ${edgeStatusLabel(e.status, tr)}`, ` · ${edgeStatusLabel(e.status, tr)}`)}`,
                          icon: (
                            <span
                              aria-hidden="true"
                              className={`mr-1 inline-block h-1.5 w-1.5 shrink-0 rounded-full ${
                                e.status === 'online' ? 'bg-emerald-400' : e.status === 'offline' ? 'bg-red-400' : 'bg-zinc-500'
                              }`}
                            />
                          ),
                        }))}
                        aria-label={tr('Edge', 'Edge')}
                      />
                    )}
                  </div>
                  <div>
                    <Label htmlFor="bind-endpoint">{tr('端点（可选）', 'Endpoint (optional)')}</Label>
                    <Input
                      id="bind-endpoint"
                      className="mt-1"
                      value={endpoint}
                      onChange={(e) => setEndpoint(e.target.value)}
                      placeholder={resource.ip || '10.0.0.1:80'}
                    />
                  </div>
                </div>
                {edgeOffline ? (
                  <p className="rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200">
                    {tr('该 Edge 离线，无法下发采集。请换一台在线 Edge，或等它恢复心跳后再绑定。',
                      'That edge is offline, so the target cannot be dispatched. Pick an online edge or wait for its heartbeat.')}
                  </p>
                ) : null}
                {noOnlineEdge ? (
                  <p className="rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200">
                    {tr('暂无在线 Edge：当前没有一台 Edge 在线，绑上去也不会被采集。请先确认 Edge 心跳。',
                      'No edge is online: binding now would never be collected. Check the edge heartbeats first.')}
                  </p>
                ) : null}
                {error ? <p role="alert" className="text-xs text-red-300">{error}</p> : null}
                <div className="flex justify-end gap-2">
                  <Button variant="ghost" onClick={onClose}>{tr('取消', 'Cancel')}</Button>
                  <Button disabled={busy || loading || profiles.length === 0 || !edgeId || edgeOffline} onClick={() => void submit()}>
                    {busy ? tr('绑定中…', 'Binding…') : tr('绑定采集', 'Bind')}
                  </Button>
                </div>
              </div>
            )}
            {!loading && error && profiles.length === 0 ? <p role="alert" className="mt-2 text-xs text-red-300">{error}</p> : null}
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}
