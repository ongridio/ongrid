import { useCallback, useEffect, useMemo, useState } from 'react';
import { Pencil, Play, Plus, RefreshCw, Trash2, X } from 'lucide-react';
import { Link } from 'react-router-dom';
import { Button, Card, Input, Label, PageHeader, Select, Textarea } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { listEdges } from '@/api/edges';
import {
  collectHealth, createProfile, createTarget, deleteProfile, deleteTarget, dispatchCollect,
  listAdapters, listProfiles, listResourceTypes, listResources, listTargets, testTarget,
  updateProfile, ALLOWED_PROTOCOLS, PROTOCOL_LABELS, PROTOCOL_ORDER,
  type CollectHealth, type CollectProfile, type CollectTarget, type MeResource, type ResourceType,
} from '@/api/mechops';
import { MeTable, InTableEmpty, PageEmpty, StaleBanner, blockState, errorText, formatTime, isConflict } from './_shared';

// Collect — 采集：模板 / 目标 / 健康 / Adapter 注册表。
// 单 Edge 目标上限 250、并发 20 的背压在这里可见（健康页 collect_lag_seconds）。
//
// 链路第一环是「模板 + 资产 + Edge → 目标」：没有目标资产就不会被采集。
// 因此本页同时承担模板 CRUD 与目标创建的入口（FR-201 / FR-202）。
// 页面根的类名约束与横向溢出的判定口径见 _shared.tsx「页面根与横向溢出」。

/** ProfileDraft keeps every numeric field as a string so an emptied input is not read as 0. */
type ProfileDraft = {
  profile_code: string;
  name: string;
  resource_type: string;
  protocol: string;
  interval_seconds: string;
  timeout_ms: string;
  retry_max: string;
  spec_json: string;
};

/** TargetDraft mirrors CreateCollectTarget's required trio plus optional endpoint/key. */
type TargetDraft = {
  profile_id: string;
  resource_id: string;
  edge_id: string;
  endpoint: string;
  target_key: string;
};

const emptyProfileDraft = (): ProfileDraft => ({
  profile_code: '',
  name: '',
  resource_type: 'camera',
  protocol: 'onvif',
  interval_seconds: '60',
  timeout_ms: '3000',
  retry_max: '1',
  spec_json: '{}',
});

const emptyTargetDraft = (): TargetDraft => ({
  profile_id: '',
  resource_id: '',
  edge_id: '',
  endpoint: '',
  target_key: '',
});

export default function MeChopsCollect() {
  const { tr } = useI18n();
  const [profiles, setProfiles] = useState<CollectProfile[]>([]);
  const [targets, setTargets] = useState<CollectTarget[]>([]);
  const [health, setHealth] = useState<CollectHealth[]>([]);
  const [adapters, setAdapters] = useState<{ key: string; protocols: string[] }[]>([]);
  const [types, setTypes] = useState<ResourceType[]>([]);
  const [edgeFilter, setEdgeFilter] = useState('');
  const [edges, setEdges] = useState<{ id: number; name: string }[]>([]);
  // edgeSource records where the Edge picker got its options: the platform
  // /edges list, ids observed in existing targets, or nothing (manual input).
  const [edgeSource, setEdgeSource] = useState<'platform' | 'targets' | 'none'>('none');

  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<{ tone: 'ok' | 'warn'; text: string } | null>(null);

  const [profileDraft, setProfileDraft] = useState<ProfileDraft | null>(null);
  const [profileEditId, setProfileEditId] = useState<number | null>(null);
  const [profileError, setProfileError] = useState('');

  const [targetDraft, setTargetDraft] = useState<TargetDraft | null>(null);
  const [targetResources, setTargetResources] = useState<MeResource[]>([]);
  const [targetLoading, setTargetLoading] = useState(false);
  const [targetError, setTargetError] = useState('');
  const [targetSearch, setTargetSearch] = useState('');
  // R-02/U-04: id → asset for the targets table (code + name instead of a bare id).
  const [resourceMap, setResourceMap] = useState<Record<number, MeResource>>({});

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
      const targetRows = t.items ?? [];
      setProfiles(p.items ?? []);
      setTargets(targetRows);
      setHealth(h.items ?? []);
      setAdapters(a.items ?? []);
      setError(null);
      // Edge options: the platform edge list is the real source (mechops
      // edge_id is edges.id). It needs an extra grant, so fall back to the ids
      // already visible on existing targets instead of inventing a mechops
      // endpoint that does not exist.
      try {
        const list = await listEdges();
        setEdges((list.items ?? []).map((e) => ({ id: e.id, name: e.name })));
        setEdgeSource('platform');
      } catch {
        const ids = Array.from(new Set(targetRows.map((row) => row.edge_id))).sort((x, y) => x - y);
        setEdges(ids.map((id) => ({ id, name: `Edge #${id}` })));
        setEdgeSource(ids.length > 0 ? 'targets' : 'none');
      }
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [edgeFilter]);

  useEffect(() => { void load(); }, [load]);

  useEffect(() => {
    void listResourceTypes({ page_size: 50 })
      .then((r) => setTypes(r.items ?? []))
      .catch(() => setTypes([]));
  }, []);

  useEffect(() => {
    void listResources({ page: 1, page_size: 200 })
      .then((res) => {
        const map: Record<number, MeResource> = {};
        for (const r of res.items ?? []) map[r.id] = r;
        setResourceMap(map);
      })
      .catch(() => { /* table falls back to #id */ });
  }, []);

  // 目标创建表单按「模板 → 资产」联动：后端要求 profile.resource_type 与
  // resource.resource_type 一致，所以资产候选只按所选模板的类型拉取。
  const selectedProfile = targetDraft
    ? profiles.find((p) => String(p.id) === targetDraft.profile_id)
    : undefined;

  const targetCandidates = useMemo(() => {
    const q = targetSearch.trim().toLowerCase();
    return targetResources.filter((r) => {
      if (r.lifecycle_state === 'retired') return false;
      if (r.collect_target_id) return false;
      if (!q) return true;
      return [r.resource_code, r.name, r.ip, r.site_code].some((v) => String(v ?? '').toLowerCase().includes(q));
    });
  }, [targetResources, targetSearch]);

  const TARGET_STATE_LABELS: Record<string, [string, string]> = {
    running: ['采集中', 'Running'],
    failed: ['采集失败', 'Failed'],
    stopped: ['已停用', 'Stopped'],
  };
  const targetStateLabel = (state: string) => {
    const pair = TARGET_STATE_LABELS[state] ?? [state, state];
    return tr(pair[0], pair[1]);
  };

  useEffect(() => {
    if (!selectedProfile) {
      setTargetResources([]);
      return;
    }
    let cancelled = false;
    setTargetLoading(true);
    void listResources({ page: 1, page_size: 200, resource_type: selectedProfile.resource_type })
      .then((res) => { if (!cancelled) setTargetResources(res.items ?? []); })
      .catch(() => { if (!cancelled) setTargetResources([]); })
      .finally(() => { if (!cancelled) setTargetLoading(false); });
    return () => { cancelled = true; };
  }, [selectedProfile]);

  async function dispatch(edgeId: number) {
    setBusy(true);
    try {
      await dispatchCollect(edgeId);
      setNotice({ tone: 'ok', text: tr(`已下发 Edge #${edgeId}`, `Dispatched to edge #${edgeId}`) });
      await load();
    } catch (err) {
      setNotice({ tone: 'warn', text: errorText(err) });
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

  const typeOptions = useMemo(
    () => types.map((t) => ({ value: t.name, label: tr(t.display_name_zh, t.display_name_en) })),
    [types, tr],
  );

  const allowedProtocols = profileDraft
    ? (ALLOWED_PROTOCOLS[profileDraft.resource_type] ?? PROTOCOL_ORDER)
    : PROTOCOL_ORDER;
  const protocolOptions = allowedProtocols.map((key) => {
    const pair = PROTOCOL_LABELS[key] ?? [key, key];
    return { value: key, label: tr(pair[0], pair[1]) };
  });

  // 短周期模板硬约束（biz/mechops/collect_uc.go SaveCollectProfile）：
  // interval < 60s 时 timeout_ms ≤ 3000 且 retry_max ≤ 1，否则后端 400。
  const draftInterval = profileDraft ? Number(profileDraft.interval_seconds) || 0 : 0;
  const draftTimeout = profileDraft ? Number(profileDraft.timeout_ms) || 0 : 0;
  const draftRetry = profileDraft ? Number(profileDraft.retry_max) || 0 : 0;
  const shortCycle = draftInterval > 0 && draftInterval < 60;
  const shortCycleViolation = shortCycle && (draftTimeout > 3000 || draftRetry > 1);

  function openCreateProfile() {
    setProfileEditId(null);
    setProfileDraft(emptyProfileDraft());
    setProfileError('');
    setNotice(null);
  }

  function openEditProfile(p: CollectProfile) {
    setProfileEditId(p.id);
    setProfileDraft({
      profile_code: p.profile_code,
      name: p.name,
      resource_type: p.resource_type,
      protocol: p.protocol,
      interval_seconds: String(p.interval_seconds),
      timeout_ms: String(p.timeout_ms),
      retry_max: String(p.retry_max),
      spec_json: p.spec_json || '{}',
    });
    setProfileError('');
    setNotice(null);
  }

  async function submitProfile() {
    if (!profileDraft) return;
    if (!profileDraft.profile_code.trim() || !profileDraft.name.trim()) {
      setProfileError(tr('模板编码与名称为必填项', 'profile_code and name are required'));
      return;
    }
    if (shortCycleViolation) {
      setProfileError(tr(
        '短周期模板要求超时 ≤ 3000ms 且重试 ≤ 1',
        'Short-cycle profiles require timeout ≤ 3000ms and retry ≤ 1',
      ));
      return;
    }
    setBusy(true);
    setProfileError('');
    try {
      const body = {
        profile_code: profileDraft.profile_code.trim(),
        name: profileDraft.name.trim(),
        resource_type: profileDraft.resource_type,
        protocol: profileDraft.protocol,
        adapter_key: profileDraft.protocol,
        interval_seconds: Number(profileDraft.interval_seconds) || 0,
        timeout_ms: Number(profileDraft.timeout_ms) || 0,
        retry_max: Number(profileDraft.retry_max) || 0,
        spec_json: profileDraft.spec_json.trim() || '{}',
      };
      if (profileEditId === null) {
        await createProfile(body);
        setNotice({ tone: 'ok', text: tr('采集模板已创建', 'Profile created') });
      } else {
        // PATCH 只接受 name / interval_seconds / timeout_ms / retry_max /
        // spec_json / credential_ref；profile_code、resource_type、protocol
        // 创建后不可改（collect_uc.go UpdateCollectProfile）。
        await updateProfile(profileEditId, {
          name: body.name,
          interval_seconds: body.interval_seconds,
          timeout_ms: body.timeout_ms,
          retry_max: body.retry_max,
          spec_json: body.spec_json,
        });
        setNotice({ tone: 'ok', text: tr('采集模板已保存', 'Profile saved') });
      }
      setProfileDraft(null);
      setProfileEditId(null);
      await load();
    } catch (err) {
      setProfileError(isConflict(err)
        ? tr('该模板编码已存在，请更换后重试', 'That profile code already exists; pick another one')
        : errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function removeProfile(p: CollectProfile) {
    if (!window.confirm(tr(`确认删除模板「${p.name}」？`, `Delete profile "${p.name}"?`))) return;
    try {
      await deleteProfile(p.id);
      setNotice({ tone: 'ok', text: tr('采集模板已删除', 'Profile deleted') });
      await load();
    } catch (err) {
      setNotice({ tone: 'warn', text: errorText(err) });
    }
  }

  function openCreateTarget() {
    setTargetDraft(emptyTargetDraft());
    setTargetError('');
    setNotice(null);
  }

  async function submitTarget() {
    if (!targetDraft) return;
    if (!targetDraft.profile_id || !targetDraft.resource_id || !targetDraft.edge_id) {
      setTargetError(tr('模板、资产与 Edge 均为必填项', 'profile, asset and edge are all required'));
      return;
    }
    setBusy(true);
    setTargetError('');
    try {
      await createTarget({
        profile_id: Number(targetDraft.profile_id),
        resource_id: Number(targetDraft.resource_id),
        edge_id: Number(targetDraft.edge_id),
        endpoint: targetDraft.endpoint.trim() || undefined,
        target_key: targetDraft.target_key.trim() || undefined,
      });
      setTargetDraft(null);
      setNotice({ tone: 'ok', text: tr('采集目标已创建，等待代际下发', 'Target created; waiting for dispatch') });
      await load();
    } catch (err) {
      // 409 = 该资产已在这个 Edge 上绑过模板（CreateCollectTarget）。
      setTargetError(isConflict(err)
        ? tr('该资产在该 Edge 上已有采集目标，请勿重复绑定', 'That asset is already bound to a profile on this edge')
        : errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function removeTarget(t: CollectTarget) {
    if (!window.confirm(tr(`确认删除目标「${t.target_key}」？`, `Delete target "${t.target_key}"?`))) return;
    try {
      await deleteTarget(t.id);
      setNotice({ tone: 'ok', text: tr('采集目标已删除', 'Target deleted') });
      await load();
    } catch (err) {
      setNotice({ tone: 'warn', text: errorText(err) });
    }
  }

  async function probe(t: CollectTarget) {
    try {
      const r = await testTarget(t.id);
      setNotice(r.reachable
        ? { tone: 'ok', text: tr(`可达，延迟 ${r.latency_ms}ms`, `Reachable in ${r.latency_ms}ms`) }
        : { tone: 'warn', text: r.error || tr('不可达', 'Unreachable') });
    } catch (err) {
      setNotice({ tone: 'warn', text: errorText(err) });
    }
  }

  const edgeOptions = edges.map((e) => ({ value: String(e.id), label: `${e.name} (#${e.id})` }));

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('采集', 'Collection')}
        subtitle={tr('模板 → 目标 → 代际下发；短周期模板强制 timeout ≤ 3s 且 retry ≤ 1', 'Profile → target → generation dispatch; short cycles force timeout ≤ 3s and retry ≤ 1')}
        actions={
          <>
            <Button variant="ghost" onClick={() => void load()}><RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}</Button>
            <Button variant="ghost" onClick={openCreateProfile}><Plus size={14} className="mr-1" />{tr('新建模板', 'New profile')}</Button>
            <Button onClick={openCreateTarget}><Plus size={14} className="mr-1" />{tr('新建目标', 'New target')}</Button>
          </>
        }
        extra={
          <Select
            value={edgeFilter}
            onValueChange={setEdgeFilter}
            options={[
              { value: '', label: tr('全部 Edge', 'All edges') },
              ...edges.map((e) => ({ value: String(e.id), label: `${e.name} (#${e.id})` })),
            ]}
            className="w-40"
            aria-label={tr('Edge 筛选', 'Edge filter')}
          />
        }
      />

      <div className="space-y-5 px-6 py-4">
        {pageState === 'ready' && error ? <StaleBanner error={error} /> : null}
        {notice ? (
          <div
            role="status"
            className={notice.tone === 'ok'
              ? 'rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200'
              : 'rounded border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-200'}
          >
            {notice.text}
          </div>
        ) : null}

        {profileDraft ? (
          <Card className="p-4">
            <div className="mb-3 flex items-center justify-between">
              <h2 className="text-sm font-medium text-zinc-300">
                {profileEditId === null ? tr('新建采集模板', 'New collection profile') : tr('编辑采集模板', 'Edit collection profile')}
              </h2>
              <Button variant="ghost" size="sm" aria-label={tr('取消', 'Cancel')} onClick={() => setProfileDraft(null)}>
                <X size={14} />
              </Button>
            </div>
            <div className="grid gap-3 md:grid-cols-4">
              <div>
                <Label htmlFor="profile-code">{tr('模板编码', 'profile_code')}</Label>
                <Input
                  id="profile-code"
                  className="mt-1"
                  value={profileDraft.profile_code}
                  readOnly={profileEditId !== null}
                  placeholder={tr('例如 camera_60s', 'e.g. camera_60s')}
                  onChange={(e) => setProfileDraft({ ...profileDraft, profile_code: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="profile-name">{tr('名称', 'name')}</Label>
                <Input
                  id="profile-name"
                  className="mt-1"
                  value={profileDraft.name}
                  onChange={(e) => setProfileDraft({ ...profileDraft, name: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="profile-type">{tr('资源类型', 'resource_type')}</Label>
                <Select
                  id="profile-type"
                  className="mt-1 w-full"
                  value={profileDraft.resource_type}
                  disabled={profileEditId !== null}
                  onValueChange={(v) => {
                    const allowed = ALLOWED_PROTOCOLS[v] ?? PROTOCOL_ORDER;
                    const nextProtocol = allowed.includes(profileDraft.protocol) ? profileDraft.protocol : allowed[0];
                    setProfileDraft({ ...profileDraft, resource_type: v, protocol: nextProtocol });
                  }}
                  options={typeOptions}
                  aria-label={tr('资源类型', 'resource_type')}
                />
              </div>
              <div>
                <Label htmlFor="profile-protocol">{tr('协议', 'protocol')}</Label>
                <Select
                  id="profile-protocol"
                  className="mt-1 w-full"
                  value={profileDraft.protocol}
                  disabled={profileEditId !== null}
                  onValueChange={(v) => setProfileDraft({ ...profileDraft, protocol: v })}
                  options={protocolOptions}
                  aria-label={tr('协议', 'protocol')}
                />
              </div>
              <div>
                <Label htmlFor="profile-interval">{tr('采集周期（秒）', 'interval_seconds')}</Label>
                <Input
                  id="profile-interval"
                  type="number"
                  min={1}
                  className="mt-1"
                  value={profileDraft.interval_seconds}
                  onChange={(e) => setProfileDraft({ ...profileDraft, interval_seconds: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="profile-timeout">{tr('超时（毫秒）', 'timeout_ms')}</Label>
                <Input
                  id="profile-timeout"
                  type="number"
                  min={1}
                  className="mt-1"
                  value={profileDraft.timeout_ms}
                  onChange={(e) => setProfileDraft({ ...profileDraft, timeout_ms: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="profile-retry">{tr('重试次数', 'retry_max')}</Label>
                <Input
                  id="profile-retry"
                  type="number"
                  min={0}
                  className="mt-1"
                  value={profileDraft.retry_max}
                  onChange={(e) => setProfileDraft({ ...profileDraft, retry_max: e.target.value })}
                />
              </div>
              <div className="md:col-span-4">
                <Label htmlFor="profile-spec">{tr('采集规格 JSON', 'spec_json')}</Label>
                <Textarea
                  id="profile-spec"
                  className="mt-1"
                  rows={3}
                  value={profileDraft.spec_json}
                  onChange={(e) => setProfileDraft({ ...profileDraft, spec_json: e.target.value })}
                />
              </div>
            </div>
            {shortCycleViolation ? (
              <p className="mt-2 text-xs text-amber-300">
                {tr(
                  '采集周期 < 60 秒时，超时必须 ≤ 3000ms 且重试必须 ≤ 1（后端会拒绝保存）。',
                  'With an interval below 60s the timeout must be ≤ 3000ms and retries ≤ 1 (the manager rejects the save).',
                )}
              </p>
            ) : null}
            {profileEditId !== null ? (
              <p className="mt-2 text-[11px] text-zinc-600">
                {tr(
                  '编辑时模板编码、类型与协议不可修改；重试次数填 0 不会生效（PATCH 忽略 0 值）。',
                  'Code, type and protocol are immutable after creation; retry 0 does not apply on edit (PATCH ignores zero).',
                )}
              </p>
            ) : null}
            {profileError ? <p className="mt-2 text-xs text-red-300">{profileError}</p> : null}
            <div className="mt-3 flex gap-2">
              <Button disabled={busy || shortCycleViolation} onClick={() => void submitProfile()}>{tr('保存', 'Save')}</Button>
              <Button variant="ghost" onClick={() => setProfileDraft(null)}>{tr('取消', 'Cancel')}</Button>
            </div>
          </Card>
        ) : null}

        {targetDraft ? (
          <Card className="p-4">
            <div className="mb-3 flex items-center justify-between">
              <h2 className="text-sm font-medium text-zinc-300">{tr('新建采集目标', 'New collection target')}</h2>
              <Button variant="ghost" size="sm" aria-label={tr('取消', 'Cancel')} onClick={() => setTargetDraft(null)}>
                <X size={14} />
              </Button>
            </div>
            <div className="grid gap-3 md:grid-cols-3">
              <div>
                <Label htmlFor="target-profile">{tr('采集模板', 'profile')}</Label>
                <Select
                  id="target-profile"
                  className="mt-1 w-full"
                  value={targetDraft.profile_id}
                  onValueChange={(v) => { setTargetDraft({ ...targetDraft, profile_id: v, resource_id: '' }); setTargetSearch(''); }}
                  options={profiles.map((p) => ({ value: String(p.id), label: `${p.name} (${p.resource_type})` }))}
                  aria-label={tr('采集模板', 'profile')}
                />
              </div>
              <div>
                <Label htmlFor="target-resource">{tr('资产（可搜索，已排除退役/已绑定）', 'asset (searchable; retired/bound hidden)')}</Label>
                <Input
                  className="mt-1"
                  value={targetSearch}
                  onChange={(e) => setTargetSearch(e.target.value)}
                  placeholder={tr('输入编码 / 名称 / IP / 点位过滤', 'Filter by code, name, IP or site')}
                  aria-label={tr('过滤资产', 'Filter assets')}
                />
                <Select
                  id="target-resource"
                  className="mt-1 w-full"
                  value={targetDraft.resource_id}
                  disabled={!selectedProfile || targetLoading}
                  onValueChange={(v) => {
                    const hit = targetCandidates.find((r) => String(r.id) === v);
                    setTargetDraft({ ...targetDraft, resource_id: v, endpoint: targetDraft.endpoint || (hit?.ip ?? '') });
                  }}
                  options={[
                    { value: '', label: tr(`请选择资产（候选 ${targetCandidates.length} 台）`, `Pick an asset (${targetCandidates.length} candidates)`) },
                    ...targetCandidates.map((r) => ({
                      value: String(r.id),
                      label: `${r.resource_code} ${r.name} · ${r.site_code}`,
                    })),
                  ]}
                  aria-label={tr('资产', 'asset')}
                />
              </div>
              <div>
                <Label htmlFor="target-edge">{tr('Edge', 'edge')}</Label>
                {edgeOptions.length > 0 ? (
                  <Select
                    id="target-edge"
                    className="mt-1 w-full"
                    value={targetDraft.edge_id}
                    onValueChange={(v) => setTargetDraft({ ...targetDraft, edge_id: v })}
                    options={edgeOptions}
                    aria-label={tr('Edge', 'edge')}
                  />
                ) : (
                  <Input
                    id="target-edge"
                    type="number"
                    min={1}
                    className="mt-1"
                    placeholder={tr('请填写 Edge ID', 'Enter the edge id')}
                    value={targetDraft.edge_id}
                    onChange={(e) => setTargetDraft({ ...targetDraft, edge_id: e.target.value })}
                  />
                )}
              </div>
              <div>
                <Label htmlFor="target-endpoint">{tr('采集端点（默认取资产 IP）', 'endpoint (defaults to the asset IP)')}</Label>
                <Input
                  id="target-endpoint"
                  className="mt-1"
                  value={targetDraft.endpoint}
                  onChange={(e) => setTargetDraft({ ...targetDraft, endpoint: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="target-key">{tr('目标键（留空自动生成）', 'target_key (auto when empty)')}</Label>
                <Input
                  id="target-key"
                  className="mt-1"
                  value={targetDraft.target_key}
                  onChange={(e) => setTargetDraft({ ...targetDraft, target_key: e.target.value })}
                />
              </div>
            </div>
            <p className="mt-2 text-[11px] text-zinc-600">
              {edgeSource === 'platform'
                ? tr('Edge 列表取自平台设备注册表。', 'Edge options come from the platform edge registry.')
                : edgeSource === 'targets'
                  ? tr(
                    '未取到平台 Edge 列表，以下 ID 来自已有采集目标；可在「设备」页确认 Edge ID。',
                    'The platform edge list was unavailable; these ids come from existing targets. Confirm them on the Devices page.',
                  )
                  : tr(
                    '无法读取 Edge 列表，请手填 Edge ID（可在「设备」页查看）。',
                    'The edge list is unavailable; enter the edge id manually (visible on the Devices page).',
                  )}
            </p>
            <p className="mt-1 text-[11px] text-zinc-600">
              {tr(
                '同一资产只能绑定一个采集目标；资产类型必须与模板类型一致。',
                'An asset can hold only one collection target; its type must match the profile type.',
              )}
            </p>
            {targetError ? <p className="mt-2 text-xs text-red-300">{targetError}</p> : null}
            <div className="mt-3 flex gap-2">
              <Button disabled={busy} onClick={() => void submitTarget()}>{tr('保存', 'Save')}</Button>
              <Button variant="ghost" onClick={() => setTargetDraft(null)}>{tr('取消', 'Cancel')}</Button>
            </div>
          </Card>
        ) : null}

        {pageState === 'error' || pageState === 'forbidden' ? (
          <PageEmpty
            reason={pageState}
            error={error}
            action={<Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>}
          />
        ) : pageState === 'loading' ? null : (
        <>
        <section>
          <h2 className="mb-2 text-sm font-medium text-zinc-300">{tr('采集模板', 'Profiles')}</h2>
          <MeTable stickyActions head={[tr('模板', 'Profile'), tr('类型', 'Type'), tr('协议', 'Protocol'), tr('周期', 'Interval'), tr('超时', 'Timeout'), tr('重试', 'Retry'), tr('操作', 'Actions')]}>
            {profiles.length === 0 ? (
              <InTableEmpty
                reason="empty"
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
                  <div className="flex gap-1">
                    <Button size="sm" variant="ghost" aria-label={tr('编辑模板', 'Edit profile')} onClick={() => openEditProfile(p)}>
                      <Pencil size={13} />
                    </Button>
                    <Button size="sm" variant="ghost" aria-label={tr('删除模板', 'Delete profile')} onClick={() => void removeProfile(p)}>
                      <Trash2 size={13} />
                    </Button>
                  </div>
                </td>
              </tr>
            ))}
          </MeTable>
        </section>

        <section>
          <h2 className="mb-2 text-sm font-medium text-zinc-300">
            {tr('采集目标', 'Targets')}
            <span className="ml-2 text-[11px] font-normal text-zinc-500">
              {tr(`共 ${targets.length} 个 · 失败 ${targets.filter((t) => t.state === 'failed').length}`,
                `${targets.length} total · ${targets.filter((t) => t.state === 'failed').length} failed`)}
            </span>
          </h2>
          <MeTable stickyActions head={[tr('目标', 'Target'), tr('资源', 'Resource'), tr('Edge', 'Edge'), tr('端点', 'Endpoint'), tr('状态', 'State'), tr('失败原因', 'Failure'), tr('代际', 'Generation'), tr('最近采集', 'Last collect'), tr('操作', 'Actions')]}>
            {targets.length === 0 ? (
              <InTableEmpty
                reason={edgeFilter !== '' ? 'no-result' : 'empty'}
                title={tr('暂无采集目标', 'No targets')}
                hint={edgeFilter !== ''
                  ? tr('切换或清除 Edge 筛选项后重试', 'Change or clear the edge filter and retry')
                  : tr('新建目标：选择模板、资产与 Edge 后生成', 'Create one: pick a profile, an asset and an edge')}
              />
            ) : targets.map((t) => (
              <tr key={t.id} className="border-b border-zinc-800/40 last:border-0">
                <td className="px-3 py-2 font-mono text-[11px] text-zinc-300">{t.target_key}</td>
                <td className="max-w-[220px] px-3 py-2 text-zinc-300">
                  {t.resource_id ? (
                    <Link to={`/mechops/resources?resource=${t.resource_id}`} className="block truncate hover:text-sky-300 hover:underline"
                      title={resourceMap[t.resource_id] ? `${resourceMap[t.resource_id].resource_code} ${resourceMap[t.resource_id].name}` : `#${t.resource_id}`}>
                      {resourceMap[t.resource_id]
                        ? `${resourceMap[t.resource_id].resource_code} · ${resourceMap[t.resource_id].name}`
                        : `#${t.resource_id}`}
                    </Link>
                  ) : '—'}
                </td>
                <td className="px-3 py-2 text-zinc-300">{t.edge_id}</td>
                <td className="px-3 py-2 text-zinc-400">{t.endpoint || '—'}</td>
                <td className="px-3 py-2">
                  <span className={`inline-flex items-center rounded border px-1.5 py-0.5 text-[11px] ${t.state === 'running'
                    ? 'border-emerald-500/40 bg-emerald-500/10 text-emerald-300'
                    : t.state === 'failed'
                      ? 'border-amber-500/40 bg-amber-500/10 text-amber-300'
                      : 'border-zinc-700 text-zinc-400'}`}>
                    {targetStateLabel(t.state)}
                  </span>
                </td>
                <td className="max-w-[200px] px-3 py-2 text-[11px] text-zinc-500">
                  <span className="block truncate" title={t.last_error || t.last_failure_reason || ''}>
                    {(t.last_failure_reason ? `${t.last_failure_reason}` : '') + (t.last_error ? `${t.last_failure_reason ? ' · ' : ''}${t.last_error}` : '') || '—'}
                  </span>
                </td>
                <td className="px-3 py-2 tabular-nums text-zinc-400">{t.generation}</td>
                <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(t.last_collect_at)}</td>
                <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                  <div className="flex gap-1">
                    <Button size="sm" variant="ghost" aria-label={tr('连通性探测', 'Test connectivity')} onClick={() => void probe(t)}>
                      <Play size={13} />
                    </Button>
                    <Button size="sm" variant="ghost" disabled={busy} onClick={() => void dispatch(t.edge_id)}>
                      {tr('下发', 'Dispatch')}
                    </Button>
                    <Button size="sm" variant="ghost" aria-label={tr('删除目标', 'Delete target')} onClick={() => void removeTarget(t)}>
                      <Trash2 size={13} />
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
                    {targetStateLabel(h.state)} · lag {h.collect_lag_seconds}s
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
