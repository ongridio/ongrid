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
  const [edges, setEdges] = useState<{ id: number; name: string }[]>([]);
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
        const list = await listEdges();
        const rows = (list.items ?? []).map((e) => ({ id: e.id, name: e.name }));
        setEdges(rows);
        if (rows.length > 0) setEdgeId(String(rows[0].id));
        setEdgeManual(rows.length === 0);
      } catch {
        // Fall back to edge ids already visible on other collect targets.
        const t = await listTargets({ page: 1, page_size: 200 });
        const ids = Array.from(new Set((t.items ?? []).map((x) => x.edge_id))).sort((a, b) => a - b);
        setEdges(ids.map((id) => ({ id, name: `Edge #${id}` })));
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
  const profileOptions = useMemo(
    () => profiles.map((p) => ({ value: String(p.id), label: `${p.name} (${p.protocol}, ${p.interval_seconds}s)` })),
    [profiles],
  );

  async function submit() {
    if (!profileId || !edgeId) {
      setError(tr('请选择采集模板与 Edge', 'Pick a profile and an edge'));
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
                        options={edges.map((e) => ({ value: String(e.id), label: `${e.name} (#${e.id})` }))}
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
                {error ? <p role="alert" className="text-xs text-red-300">{error}</p> : null}
                <div className="flex justify-end gap-2">
                  <Button variant="ghost" onClick={onClose}>{tr('取消', 'Cancel')}</Button>
                  <Button disabled={busy || loading || profiles.length === 0 || !edgeId} onClick={() => void submit()}>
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
