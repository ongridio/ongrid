// Sites — 站点 / 点位管理（路段 → 管理处 → 收费站/隧道/机房 → 桩号/车道/机柜）。
//
// The site tree is the prerequisite of the asset ledger: a Resource row cannot
// exist without a site_id (biz/mechops/resource_uc.go CreateResource), so this
// page is the first entry of the mechops 主流程. Layout follows the two-pane
// console pattern used elsewhere: tree on the left, detail/form on the right.
// 页面根的类名约束与横向溢出的判定口径见 _shared.tsx「页面根与横向溢出」。
import { useCallback, useEffect, useMemo, useState } from 'react';
import { ChevronDown, ChevronRight, Pencil, Plus, RefreshCw, X } from 'lucide-react';
import { Button, Card, Input, Label, PageHeader, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  createSite, deleteSite, siteTree, updateSite,
  SITE_TYPE_LABELS, SITE_TYPE_ORDER, type Site,
} from '@/api/mechops';
import { PageEmpty, StaleBanner, blockState, errorText, isConflict } from './_shared';

/** FlatRow is one rendered tree line; depth drives the indent only. */
type FlatRow = { site: Site; depth: number };

/**
 * Draft keeps every editable field as a string so an emptied number input does
 * not silently become 0. Conversion happens once, in the submit builder.
 */
type Draft = {
  site_code: string;
  name_zh: string;
  name_en: string;
  site_type: string;
  parent_id?: number;
  section_code: string;
  stake_number: string;
  route_seq: string;
  sort_order: string;
};

/** emptyDraft is the "new site" initial state for a given parent. */
function emptyDraft(parent?: Site): Draft {
  return {
    site_code: '',
    name_zh: '',
    name_en: '',
    // 父节点决定默认类型：顶层默认路段，其余默认机房（现场最常见的挂载点）。
    site_type: parent ? 'machine_room' : 'section',
    parent_id: parent?.id,
    section_code: parent?.section_code ?? '',
    stake_number: '',
    route_seq: '',
    sort_order: '',
  };
}

/** draftFromSite seeds the edit form from an existing row. */
function draftFromSite(site: Site): Draft {
  return {
    site_code: site.site_code,
    name_zh: site.name_zh,
    name_en: site.name_en ?? '',
    site_type: site.site_type,
    parent_id: site.parent_id,
    section_code: site.section_code,
    stake_number: site.stake_number ?? '',
    route_seq: site.route_seq === undefined || site.route_seq === null ? '' : String(site.route_seq),
    sort_order: '',
  };
}

/**
 * flatten walks the tree into render lines. A node is expanded unless the user
 * collapsed it (`isOpen` decides), so first paint shows the whole hierarchy —
 * with zero sites the region is empty, and an operator wants to see every level
 * they just seeded rather than open eight carets by hand.
 */
function flatten(nodes: Site[], isOpen: (id: number) => boolean, depth = 0, out: FlatRow[] = []): FlatRow[] {
  for (const node of nodes) {
    out.push({ site: node, depth });
    const children = node.children ?? [];
    if (children.length > 0 && isOpen(node.id)) flatten(children, isOpen, depth + 1, out);
  }
  return out;
}

/** findSite locates one node by id in the loaded tree. */
function findSite(nodes: Site[], id: number): Site | undefined {
  for (const node of nodes) {
    if (node.id === id) return node;
    const hit = findSite(node.children ?? [], id);
    if (hit) return hit;
  }
  return undefined;
}

export default function MeChopsSites() {
  const { tr } = useI18n();

  const [nodes, setNodes] = useState<Site[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const [selectedId, setSelectedId] = useState<number | null>(null);
  const [collapsed, setCollapsed] = useState<Record<number, boolean>>({});
  const [panel, setPanel] = useState<'view' | 'edit' | 'create'>('view');
  const [draft, setDraft] = useState<Draft>(emptyDraft());
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState<string>('');
  // notice carries the readable 409 / success sentence; it is not the fetch
  // error, so it must not push the tree into the failure state.
  const [notice, setNotice] = useState<{ tone: 'ok' | 'warn'; text: string } | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await siteTree(true);
      setNodes(res.items ?? []);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => { void load(); }, [load]);

  const rows = useMemo(
    () => flatten(nodes, (id) => collapsed[id] !== true),
    [nodes, collapsed],
  );

  const treeState = blockState({ error, rowCount: rows.length, loading, hasFilters: false });
  const selected = selectedId === null ? undefined : findSite(nodes, selectedId);

  function typeLabel(siteType: string): string {
    const pair = SITE_TYPE_LABELS[siteType] ?? [siteType, siteType];
    return tr(pair[0], pair[1]);
  }

  function selectSite(id: number) {
    setSelectedId(id);
    setPanel('view');
    setFormError('');
    setNotice(null);
  }

  function startCreate() {
    setDraft(emptyDraft(selected));
    setPanel('create');
    setFormError('');
    setNotice(null);
  }

  function startEdit(site: Site) {
    setDraft(draftFromSite(site));
    setPanel('edit');
    setFormError('');
    setNotice(null);
  }

  async function submitCreate() {
    if (!draft.site_code.trim() || !draft.name_zh.trim()) {
      setFormError(tr('点位编码与中文名称为必填项', 'site_code and name_zh are required'));
      return;
    }
    setSaving(true);
    setFormError('');
    try {
      const body: Partial<Site> = {
        site_code: draft.site_code.trim(),
        name_zh: draft.name_zh.trim(),
        name_en: draft.name_en.trim(),
        site_type: draft.site_type,
        stake_number: draft.stake_number.trim(),
        parent_id: draft.parent_id,
      };
      if (draft.section_code.trim()) body.section_code = draft.section_code.trim();
      if (draft.route_seq.trim() !== '') body.route_seq = Number(draft.route_seq);
      const created = await createSite(body);
      setPanel('view');
      setSelectedId(created.id);
      setNotice({ tone: 'ok', text: tr('点位已创建', 'Site created') });
      await load();
    } catch (err) {
      setFormError(isConflict(err)
        ? tr('该点位编码已存在，请更换后重试', 'That site code already exists; pick another one')
        : errorText(err));
    } finally {
      setSaving(false);
    }
  }

  async function submitEdit() {
    if (selectedId === null) return;
    if (!draft.name_zh.trim()) {
      setFormError(tr('中文名称为必填项', 'name_zh is required'));
      return;
    }
    setSaving(true);
    setFormError('');
    try {
      // PATCH /sites/{id} only accepts these fields: site_code / section_code /
      // dom are derived on create and ignored by the manager (site_uc.go
      // UpdateSite), so they stay read-only here instead of silently not saving.
      const body: Partial<Site> = {
        name_zh: draft.name_zh.trim(),
        site_type: draft.site_type,
        stake_number: draft.stake_number.trim(),
      };
      if (draft.name_en.trim()) body.name_en = draft.name_en.trim();
      if (draft.route_seq.trim() !== '') body.route_seq = Number(draft.route_seq);
      if (draft.sort_order.trim() !== '') body.sort_order = Number(draft.sort_order);
      await updateSite(selectedId, body);
      setPanel('view');
      setNotice({ tone: 'ok', text: tr('点位已保存', 'Site saved') });
      await load();
    } catch (err) {
      setFormError(errorText(err));
    } finally {
      setSaving(false);
    }
  }

  async function removeSite(site: Site) {
    if (!window.confirm(tr('确认删除该点位？', 'Delete this site?'))) return;
    try {
      await deleteSite(site.id);
      if (selectedId === site.id) setSelectedId(null);
      setPanel('view');
      setNotice({ tone: 'ok', text: tr('点位已删除', 'Site deleted') });
      await load();
    } catch (err) {
      // 409 = 还有子点位或资源挂着。这是业务约束，不是接口故障，所以给可读
      // 提示而不是渲染整页错误卡（否则用户会以为系统坏了）。
      setNotice(isConflict(err)
        ? { tone: 'warn', text: tr('该点位下还有子点位或资源，无法删除', 'This site still has child sites or resources and cannot be deleted') }
        : { tone: 'warn', text: errorText(err) });
    }
  }

  const typeOptions = SITE_TYPE_ORDER.map((value) => {
    const pair = SITE_TYPE_LABELS[value];
    return { value, label: tr(pair[0], pair[1]) };
  });

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('站点管理', 'Site management')}
        subtitle={tr(
          '路段 → 管理处 → 收费站/隧道/机房 → 桩号/车道/机柜；站点是资产台账的前置',
          'Section → office → station/tunnel/room → stake/lane/cabinet; sites are the prerequisite of the ledger',
        )}
        actions={
          <>
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button onClick={startCreate}>
              <Plus size={14} className="mr-1" />
              {selected ? tr('新建子点位', 'New child site') : tr('新建点位', 'New site')}
            </Button>
          </>
        }
      />

      <div className="space-y-3 px-6 py-4">
        {treeState === 'ready' && error ? <StaleBanner error={error} /> : null}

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

        {/* 空树必须能新建：首次部署时 sites 表就是 0 行，而新建/编辑表单原本
            只挂在「树就绪」分支的右栏里 —— 点「新建点位」只会把 panel 改成
            create，界面上什么都不发生。空态下只要进入 create/edit 就让位给
            表单；error/forbidden 仍保留错误卡（没有权限时不该给表单）。 */}
        {treeState === 'error' || treeState === 'forbidden' ? (
          <PageEmpty
            reason={treeState}
            // 只影响 400/500 的分流：409 仍走单独的 isConflict 提示（notice），
            // 403 仍走 forbidden 分支，都不经过这里。
            error={error}
            action={<Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>}
          />
        ) : treeState === 'loading' ? null : treeState === 'empty' && panel === 'view' ? (
          <PageEmpty
            reason="empty"
            title={tr('暂无站点', 'No sites yet')}
            hint={tr('先建一个路段，再逐级挂管理处、收费站与机房', 'Create a section first, then hang offices, stations and rooms under it')}
            action={<Button onClick={startCreate}><Plus size={14} className="mr-1" />{tr('新建点位', 'New site')}</Button>}
          />
        ) : (
          <div className="grid gap-4 lg:grid-cols-[300px_minmax(0,1fr)]">
            <Card className="min-w-0 overflow-hidden p-2">
              {rows.length === 0 ? (
                <p className="px-2 py-3 text-[11px] text-zinc-600">
                  {tr('点位树为空，先在右侧填写第一个点位。', 'The tree is empty — create the first site on the right.')}
                </p>
              ) : null}
              <ul role="tree" aria-label={tr('站点树', 'Site tree')} className="space-y-0.5">
                {rows.map(({ site, depth }) => {
                  const children = site.children ?? [];
                  const hasChildren = children.length > 0;
                  const open = collapsed[site.id] !== true;
                  const active = site.id === selectedId;
                  return (
                    <li key={site.id} role="treeitem" aria-selected={active} aria-expanded={hasChildren ? open : undefined}>
                      <div
                        className={`flex items-center gap-1 rounded px-1 py-1 ${active ? 'bg-zinc-800/70' : 'hover:bg-zinc-800/40'}`}
                        style={{ paddingLeft: 4 + depth * 14 }}
                      >
                        {hasChildren ? (
                          <button
                            type="button"
                            className="text-zinc-500 hover:text-zinc-200"
                            aria-label={open ? tr('折叠', 'Collapse') : tr('展开', 'Expand')}
                            onClick={() => setCollapsed((prev) => ({ ...prev, [site.id]: open }))}
                          >
                            {open ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
                          </button>
                        ) : (
                          <span className="w-[14px] shrink-0" aria-hidden="true" />
                        )}
                        <button
                          type="button"
                          className="min-w-0 flex-1 text-left"
                          onClick={() => selectSite(site.id)}
                          title={site.name_zh}
                        >
                          <span className={`block truncate text-sm ${active ? 'text-zinc-100' : 'text-zinc-300'}`}>{site.name_zh}</span>
                          <span className="block truncate text-[11px] text-zinc-500">
                            {typeLabel(site.site_type)} · {site.site_code}
                            {site.resource_count !== undefined ? ` · ${tr('资源', 'assets')} ${site.resource_count}` : ''}
                          </span>
                        </button>
                      </div>
                    </li>
                  );
                })}
              </ul>
            </Card>

            <div className="min-w-0">
              {panel === 'create' ? (
                <Card className="p-4">
                  <div className="mb-3 flex items-center justify-between">
                    <h2 className="text-sm font-medium text-zinc-300">
                      {selected
                        ? tr(`在「${selected.name_zh}」下新建点位`, `New site under ${selected.name_zh}`)
                        : tr('新建顶层点位', 'New top-level site')}
                    </h2>
                    <Button variant="ghost" size="sm" aria-label={tr('取消', 'Cancel')} onClick={() => setPanel('view')}>
                      <X size={14} />
                    </Button>
                  </div>
                  <div className="grid gap-3 md:grid-cols-2">
                    <div>
                      <Label htmlFor="site-code">{tr('点位编码', 'site_code')}</Label>
                      <Input
                        id="site-code"
                        className="mt-1"
                        value={draft.site_code}
                        placeholder={tr('例如 G3-S01', 'e.g. G3-S01')}
                        onChange={(e) => setDraft({ ...draft, site_code: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="site-name-zh">{tr('中文名称', 'name_zh')}</Label>
                      <Input
                        id="site-name-zh"
                        className="mt-1"
                        value={draft.name_zh}
                        placeholder={tr('例如 K12 收费站', 'e.g. K12 toll station')}
                        onChange={(e) => setDraft({ ...draft, name_zh: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="site-name-en">{tr('英文名称', 'name_en')}</Label>
                      <Input
                        id="site-name-en"
                        className="mt-1"
                        value={draft.name_en}
                        onChange={(e) => setDraft({ ...draft, name_en: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="site-type">{tr('点位类型', 'site_type')}</Label>
                      <Select
                        id="site-type"
                        className="mt-1 w-full"
                        value={draft.site_type}
                        onValueChange={(v) => setDraft({ ...draft, site_type: v })}
                        options={typeOptions}
                        aria-label={tr('点位类型', 'site_type')}
                      />
                    </div>
                    <div>
                      <Label htmlFor="site-stake">{tr('桩号', 'stake_number')}</Label>
                      <Input
                        id="site-stake"
                        className="mt-1"
                        value={draft.stake_number}
                        placeholder={tr('例如 K12+300', 'e.g. K12+300')}
                        onChange={(e) => setDraft({ ...draft, stake_number: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="site-route">{tr('线路顺序', 'route_seq')}</Label>
                      <Input
                        id="site-route"
                        type="number"
                        className="mt-1"
                        value={draft.route_seq}
                        onChange={(e) => setDraft({ ...draft, route_seq: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="site-section">{tr('路段编码', 'section_code')}</Label>
                      <Input id="site-section" className="mt-1" value={draft.section_code} readOnly />
                    </div>
                  </div>
                  <p className="mt-2 text-[11px] text-zinc-600">
                    {tr(
                      '路段编码与权限域继承自父点位；顶层路段留空时以点位编码作为路段编码。',
                      'Section code and authorization domain are inherited from the parent; a top-level section falls back to its own code.',
                    )}
                  </p>
                  {formError ? <p className="mt-2 text-xs text-red-300">{formError}</p> : null}
                  <div className="mt-3 flex gap-2">
                    <Button disabled={saving} onClick={() => void submitCreate()}>{tr('保存', 'Save')}</Button>
                    <Button variant="ghost" onClick={() => setPanel('view')}>{tr('取消', 'Cancel')}</Button>
                  </div>
                </Card>
              ) : panel === 'edit' && selected ? (
                <Card className="p-4">
                  <div className="mb-3 flex items-center justify-between">
                    <h2 className="text-sm font-medium text-zinc-300">{tr(`编辑「${selected.name_zh}」`, `Edit ${selected.name_zh}`)}</h2>
                    <Button variant="ghost" size="sm" aria-label={tr('取消', 'Cancel')} onClick={() => setPanel('view')}>
                      <X size={14} />
                    </Button>
                  </div>
                  <div className="grid gap-3 md:grid-cols-2">
                    <div>
                      <Label htmlFor="edit-code">{tr('点位编码（不可修改）', 'site_code (read-only)')}</Label>
                      <Input id="edit-code" className="mt-1" value={draft.site_code} readOnly />
                    </div>
                    <div>
                      <Label htmlFor="edit-name-zh">{tr('中文名称', 'name_zh')}</Label>
                      <Input
                        id="edit-name-zh"
                        className="mt-1"
                        value={draft.name_zh}
                        onChange={(e) => setDraft({ ...draft, name_zh: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="edit-name-en">{tr('英文名称', 'name_en')}</Label>
                      <Input
                        id="edit-name-en"
                        className="mt-1"
                        value={draft.name_en}
                        onChange={(e) => setDraft({ ...draft, name_en: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="edit-type">{tr('点位类型', 'site_type')}</Label>
                      <Select
                        id="edit-type"
                        className="mt-1 w-full"
                        value={draft.site_type}
                        onValueChange={(v) => setDraft({ ...draft, site_type: v })}
                        options={typeOptions}
                        aria-label={tr('点位类型', 'site_type')}
                      />
                    </div>
                    <div>
                      <Label htmlFor="edit-stake">{tr('桩号', 'stake_number')}</Label>
                      <Input
                        id="edit-stake"
                        className="mt-1"
                        value={draft.stake_number}
                        onChange={(e) => setDraft({ ...draft, stake_number: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="edit-route">{tr('线路顺序', 'route_seq')}</Label>
                      <Input
                        id="edit-route"
                        type="number"
                        className="mt-1"
                        value={draft.route_seq}
                        onChange={(e) => setDraft({ ...draft, route_seq: e.target.value })}
                      />
                    </div>
                    <div>
                      <Label htmlFor="edit-sort">{tr('展示排序', 'sort_order')}</Label>
                      <Input
                        id="edit-sort"
                        type="number"
                        className="mt-1"
                        value={draft.sort_order}
                        onChange={(e) => setDraft({ ...draft, sort_order: e.target.value })}
                      />
                    </div>
                  </div>
                  {formError ? <p className="mt-2 text-xs text-red-300">{formError}</p> : null}
                  <div className="mt-3 flex gap-2">
                    <Button disabled={saving} onClick={() => void submitEdit()}>{tr('保存', 'Save')}</Button>
                    <Button variant="ghost" onClick={() => setPanel('view')}>{tr('取消', 'Cancel')}</Button>
                  </div>
                </Card>
              ) : selected ? (
                <Card className="p-4">
                  <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
                    <div className="min-w-0">
                      <h2 className="truncate text-sm font-medium text-zinc-100" title={selected.name_zh}>{selected.name_zh}</h2>
                      <div className="mt-0.5 text-[11px] text-zinc-500">
                        {typeLabel(selected.site_type)} · {selected.site_code}
                      </div>
                    </div>
                    <div className="flex gap-2">
                      <Button variant="ghost" onClick={() => startEdit(selected)}>
                        <Pencil size={13} className="mr-1" />{tr('编辑', 'Edit')}
                      </Button>
                      <Button variant="dangerGhost" onClick={() => void removeSite(selected)}>
                        {tr('删除', 'Delete')}
                      </Button>
                    </div>
                  </div>
                  <dl className="grid gap-3 text-xs md:grid-cols-2">
                    <div>
                      <dt className="text-zinc-500">{tr('点位编码', 'site_code')}</dt>
                      <dd className="mt-0.5 font-mono text-zinc-200">{selected.site_code}</dd>
                    </div>
                    <div>
                      <dt className="text-zinc-500">{tr('路段编码', 'section_code')}</dt>
                      <dd className="mt-0.5 font-mono text-zinc-200">{selected.section_code || '—'}</dd>
                    </div>
                    <div>
                      <dt className="text-zinc-500">{tr('权限域', 'dom')}</dt>
                      <dd className="mt-0.5 font-mono text-zinc-300">{selected.dom || '—'}</dd>
                    </div>
                    <div>
                      <dt className="text-zinc-500">{tr('桩号', 'stake_number')}</dt>
                      <dd className="mt-0.5 text-zinc-200">{selected.stake_number || '—'}</dd>
                    </div>
                    <div>
                      <dt className="text-zinc-500">{tr('线路顺序', 'route_seq')}</dt>
                      <dd className="mt-0.5 tabular-nums text-zinc-200">{selected.route_seq ?? '—'}</dd>
                    </div>
                    <div>
                      <dt className="text-zinc-500">{tr('子树资源数', 'subtree assets')}</dt>
                      <dd className="mt-0.5 tabular-nums text-zinc-200">{selected.resource_count ?? 0}</dd>
                    </div>
                    <div>
                      <dt className="text-zinc-500">{tr('子点位', 'child sites')}</dt>
                      <dd className="mt-0.5 tabular-nums text-zinc-200">{(selected.children ?? []).length}</dd>
                    </div>
                    <div>
                      <dt className="text-zinc-500">{tr('状态', 'state')}</dt>
                      <dd className="mt-0.5 text-zinc-200">
                        {selected.enabled ? tr('启用', 'Enabled') : tr('停用', 'Disabled')}
                      </dd>
                    </div>
                  </dl>
                </Card>
              ) : (
                <PageEmpty
                  reason="empty"
                  title={tr('未选择点位', 'No site selected')}
                  hint={tr('从左侧选择点位查看详情，或新建一个点位', 'Pick a site on the left, or create a new one')}
                />
              )}
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
