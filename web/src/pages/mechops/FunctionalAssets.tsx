// FunctionalAssets — 功能体列表（FR-104 / T-10 第一块）。
//
// 列表要说清三件事，否则运营没法在这个页面上判断「哪一条还没交付」：
//   1. 状态（5 态）与是否已现场确认是两件事 —— 未确认的实例状态恒为 unknown，
//      这一列必须能区分「还没确认」和「已确认但当前未知」；
//   2. 模式（4 种）决定状态算法，同一批设备通道型和区段型算出来的结论不同；
//   3. 最少可用（min_required）是该实例自己的下限，不是全局常量。
//
// 两条口径来自后端，前端只做展示：
//   - 列表接口 GET /fa 只回 functional_assets 行，**不带宽成员数**（成员在
//     GET /fa/{id} 里）。给 50 行各发一次成员请求就是 51 个请求，因此列里放的是
//     min_required，成员数在详情页看。
//   - 名称不是表字段：functional_assets 没有 name 列（21 表口径已冻结），所以
//     「名称」由模板目录（fa_template.go 的 name_zh/name_en）按 fa_type 反查，
//     查不到时退回机器码本身，不编造。
import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { Layers3, Plus, RefreshCw, Trash2 } from 'lucide-react';
import {
  Button, Card, Input, Label, PageHeader, Select,
} from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  FA_CRITICALITY_MAX, FA_CRITICALITY_MIN, FA_LEVEL_MAX, FA_LEVEL_MIN,
  FA_MEMBER_MAX, FA_MEMBER_MIN, FA_PATTERN_HINTS, FA_PATTERN_LABELS, FA_PATTERN_ORDER,
  FA_REDUNDANCY_LABELS, FA_STATE_LABELS,
  createFA, deleteFA, listFAs, listFaTemplates, listSites,
  type FaPattern, type FaTemplateView, type FunctionalAsset, type Site,
} from '@/api/mechops';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import {
  InTableEmpty, MeTable, PageEmpty, StaleBanner, blockState, errorText, formatTime,
} from './_shared';
import { FaTemplateApply } from './FaTemplateApply';

const FA_WRITE = 'mechops:fa:write';

/** stateTone is the semantic colour of the 5-state FA dictionary. */
const stateTone: Record<string, string> = {
  normal: 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300',
  degraded: 'border-amber-500/30 bg-amber-500/10 text-amber-300',
  down: 'border-red-500/30 bg-red-500/10 text-red-300',
  // §3.11：maintenance 是灰（蓝色会被读成"在线"），unknown 是灰 + 虚线边框
  // （"缺数据"与"在检修"必须可分）。与 FaStateBadge / Screen 的落点保持一致 ——
  // 同一个状态在列表页与徽标上是两种颜色，运维会以为它们不是同一件事。
  maintenance: 'border-zinc-600/50 bg-zinc-700/30 text-zinc-300',
  unknown: 'border-zinc-600/50 border-dashed bg-zinc-700/30 text-zinc-400',
};

type FaDraft = {
  fa_code: string;
  fa_type: string;
  template_code: string;
  pattern: FaPattern;
  site_id: number;
  fa_level: number;
  criticality_weight: number;
  redundancy_mode: string;
  min_required: number;
};

const NEW_DRAFT: FaDraft = {
  fa_code: '',
  fa_type: '',
  template_code: '',
  pattern: 'segment',
  site_id: 0,
  fa_level: FA_LEVEL_MIN,
  criticality_weight: 3,
  redundancy_mode: 'none',
  min_required: 1,
};

/** FunctionalAssets — 功能体列表与建模入口（FR-104）。 */
export default function MeChopsFunctionalAssets() {
  const { tr } = useI18n();
  const navigate = useNavigate();

  const [rows, setRows] = useState<FunctionalAsset[]>([]);
  const [total, setTotal] = useState(0);
  const [templates, setTemplates] = useState<FaTemplateView[]>([]);
  const [sites, setSites] = useState<Site[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);

  const [filterType, setFilterType] = useState('');
  const [filterPattern, setFilterPattern] = useState('');
  const [filterState, setFilterState] = useState('');
  const [filterSite, setFilterSite] = useState('');
  const [keyword, setKeyword] = useState('');

  const [draft, setDraft] = useState<FaDraft | null>(null);
  const [templating, setTemplating] = useState(false);
  const [formError, setFormError] = useState('');
  const [notice, setNotice] = useState('');
  const [saving, setSaving] = useState(false);

  const { view } = useMechopsPermissions();
  const canWrite = hasObjAct(view, FA_WRITE);

  useEffect(() => {
    void (async () => {
      try {
        const [tpl, st] = await Promise.all([
          listFaTemplates({ page: 1, page_size: 50 }),
          listSites({ page: 1, page_size: 200 }),
        ]);
        setTemplates(tpl.items ?? []);
        setSites(st.items ?? []);
      } catch {
        // 模板目录只用于「名称」与筛选选项，站点只用于筛选与建模表单；
        // 取不到时列表本身仍可用（名称退回机器码）。
        setTemplates([]);
        setSites([]);
      }
    })();
  }, []);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listFAs({
        page: 1,
        page_size: 100,
        fa_type: filterType || undefined,
        pattern: filterPattern || undefined,
        state: filterState || undefined,
        site_code: filterSite || undefined,
        keyword: keyword.trim() || undefined,
      });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [filterType, filterPattern, filterState, filterSite, keyword]);

  useEffect(() => { void load(); }, [load]);

  const hasFilters = Boolean(filterType || filterPattern || filterState || filterSite || keyword.trim());
  const state = blockState({ error, rowCount: rows.length, loading, hasFilters });

  // Base UI 的 Select 用 options 的引用同步内部状态，每次 render 新建数组会让它
  // 「同步 → setState → 再 render」循环（实测数百条 act 警告）。同组其它页面用
  // 模块级常量或 useMemo，这里用 useMemo。
  const typeOptions = useMemo(
    () => [
      { value: '', label: tr('全部类型', 'All types') },
      ...templates.map((t) => ({ value: t.fa_type, label: tr(t.name_zh, t.name_en) })),
    ],
    [templates, tr],
  );
  const patternOptions = useMemo(
    () => [
      { value: '', label: tr('全部模式', 'All modes') },
      ...FA_PATTERN_ORDER.map((p) => ({
        value: p,
        label: FA_PATTERN_LABELS[p] ? tr(FA_PATTERN_LABELS[p][0], FA_PATTERN_LABELS[p][1]) : p,
      })),
    ],
    [tr],
  );
  const stateOptions = useMemo(
    () => [
      { value: '', label: tr('全部状态', 'All states') },
      ...Object.entries(FA_STATE_LABELS).map(([value, pair]) => ({ value, label: tr(pair[0], pair[1]) })),
    ],
    [tr],
  );
  const siteOptions = useMemo(
    () => [
      { value: '', label: tr('全部站点', 'All sites') },
      ...sites.map((s) => ({ value: s.site_code, label: `${s.site_code} ${tr(s.name_zh, s.name_en)}` })),
    ],
    [sites, tr],
  );
  const formSiteOptions = useMemo(
    () => sites.map((s) => ({ value: String(s.id), label: `${s.site_code} ${tr(s.name_zh, s.name_en)}` })),
    [sites, tr],
  );
  const draftTemplateOptions = useMemo(
    () => [
      { value: '', label: tr('不用模板，手工填', 'No template, fill by hand') },
      ...templates
        .filter((t) => t.pattern === (draft?.pattern ?? 'segment'))
        .map((t) => ({ value: t.code, label: `${t.ord}. ${tr(t.name_zh, t.name_en)}` })),
    ],
    [draft?.pattern, templates, tr],
  );
  const redundancyOptions = useMemo(
    () => Object.entries(FA_REDUNDANCY_LABELS).map(([value, pair]) => ({ value, label: tr(pair[0], pair[1]) })),
    [tr],
  );

  /** nameOf resolves the display name of a functional asset from the template catalog. */
  const nameOf = useCallback((row: FunctionalAsset): string => {
    const tpl = templates.find((t) => t.code === row.template_code)
      ?? templates.find((t) => t.fa_type === row.fa_type);
    return tpl ? tr(tpl.name_zh, tpl.name_en) : row.fa_type;
  }, [templates, tr]);

  function openCreate() {
    setTemplating(false);
    setFormError('');
    setNotice('');
    setDraft({ ...NEW_DRAFT, site_id: sites[0]?.id ?? 0 });
  }

  function openTemplate() {
    setDraft(null);
    setFormError('');
    setNotice('');
    setTemplating((v) => !v);
  }

  function patchDraft(patch: Partial<FaDraft>) {
    setDraft((cur) => (cur ? { ...cur, ...patch } : cur));
  }

  async function save() {
    if (!draft) return;
    setFormError('');
    setNotice('');
    if (!draft.fa_code.trim()) {
      setFormError(tr('功能体编码必填。', 'The functional asset code is required.'));
      return;
    }
    if (!draft.site_id) {
      setFormError(tr('请选择站点：功能体的路段与管理中心由站点推导。',
        'Choose a site: the section and domain are derived from it.'));
      return;
    }
    const tpl = templates.find((t) => t.code === draft.template_code);
    if (!(tpl?.fa_type ?? draft.fa_type).trim()) {
      setFormError(tr('类型必填：选一个模板，或者手工填写 fa_type。',
        'A type is required: pick a template, or fill fa_type by hand.'));
      return;
    }
    setSaving(true);
    try {
      const created = await createFA({
        fa_code: draft.fa_code.trim(),
        fa_type: (tpl?.fa_type ?? draft.fa_type).trim(),
        template_code: tpl?.code ?? '',
        pattern: draft.pattern,
        site_id: draft.site_id,
        fa_level: draft.fa_level,
        criticality_weight: draft.criticality_weight,
        redundancy_mode: draft.redundancy_mode as FunctionalAsset['redundancy_mode'],
        min_required: draft.min_required,
      });
      setDraft(null);
      setNotice(tr(`功能体 ${created.fa_code} 已建模，尚未现场确认（状态未知）。`,
        `Functional asset ${created.fa_code} modelled; it is not field-confirmed yet, so its state is unknown.`));
      // 建模不等于完事：下一步是挂成员，直接把运营送到详情页。
      navigate(`/mechops/functional-assets/${created.id}`);
    } catch (err) {
      setFormError(errorText(err));
    } finally {
      setSaving(false);
    }
  }

  async function remove(row: FunctionalAsset) {
    if (!window.confirm(tr(`确认删除功能体 ${row.fa_code}？成员关系会一并删除，设备台账不受影响。`,
      `Delete functional asset ${row.fa_code}? Its member links go too; the ledger rows are untouched.`))) return;
    setError(null);
    try {
      await deleteFA(row.id);
      setNotice(tr(`功能体 ${row.fa_code} 已删除。`, `Functional asset ${row.fa_code} deleted.`));
      await load();
    } catch (err) {
      // 409：仍有子功能体 —— 后端文案点名了数量，原样展示。
      setError(err);
    }
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('功能体建模', 'Functional assets')}
        subtitle={tr('功能体是台账设备之上的聚合视图：先定模式（通道/区段/节点/系统），再挂成员与角色，最后现场确认。隧道这类节点由子功能体组成，不直接挂设备。',
          'A functional asset is an aggregate over ledger devices: pick a mode, bind members and roles, then confirm in the field. Node-type assets such as a tunnel are composed of child functional assets, not of devices.')}
        actions={
          // flex-wrap 是必需的：三个按钮在 390 视口 + 英文文案下实测 451px，
          // 不换行就把页面推出 141px 横向滚动（实测 sw 474 / cw 334）。
          <div className="flex flex-wrap justify-end gap-2">
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button variant="ghost" disabled={!canWrite} onClick={openTemplate}>
              <Layers3 size={14} className="mr-1" />{tr('用模板建模', 'Model from template')}
            </Button>
            <Button
              disabled={!canWrite}
              title={canWrite ? undefined : tr('只读账号不能建模（缺少 mechops:fa:write）',
                'Read-only accounts cannot model (needs mechops:fa:write)')}
              onClick={openCreate}
            >
              <Plus size={14} className="mr-1" />{tr('新建功能体', 'New functional asset')}
            </Button>
          </div>
        }
        extra={
          <div className="flex flex-wrap items-center gap-2">
            <Select
              aria-label={tr('按类型筛选', 'Filter by type')}
              className="w-52"
              value={filterType}
              onValueChange={setFilterType}
              options={typeOptions}
            />
            <Select
              aria-label={tr('按模式筛选', 'Filter by mode')}
              className="w-36"
              value={filterPattern}
              onValueChange={setFilterPattern}
              options={patternOptions}
            />
            <Select
              aria-label={tr('按状态筛选', 'Filter by state')}
              className="w-36"
              value={filterState}
              onValueChange={setFilterState}
              options={stateOptions}
            />
            <Select
              aria-label={tr('按站点筛选', 'Filter by site')}
              className="w-56"
              value={filterSite}
              onValueChange={setFilterSite}
              options={siteOptions}
            />
            <Input
              type="search"
              className="w-56"
              value={keyword}
              placeholder={tr('搜索编码 / 类型', 'Search code / type')}
              aria-label={tr('搜索功能体', 'Search functional assets')}
              onChange={(e) => setKeyword(e.target.value)}
            />
          </div>
        }
      />

      <div className="space-y-4 px-6 py-5">
        {notice ? (
          <div role="status" className="rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
            {notice}
          </div>
        ) : null}

        {templating ? (
          <FaTemplateApply
            sites={sites}
            canWrite={canWrite}
            onCreated={(result) => {
              setNotice(tr(`已按模板创建 ${result.fa.fa_code}（未现场确认）。`,
                `Created ${result.fa.fa_code} from a template (not field-confirmed).`));
              void load();
              navigate(`/mechops/functional-assets/${result.fa.id}`);
            }}
          />
        ) : null}

        {draft ? (
          <Card className="space-y-3 p-4">
            <div className="flex items-center justify-between">
              <h2 className="text-sm font-medium text-zinc-300">{tr('新建功能体', 'New functional asset')}</h2>
              <Button variant="ghost" size="sm" onClick={() => { setDraft(null); setFormError(''); }}>
                {tr('关闭', 'Close')}
              </Button>
            </div>

            <div>
              <Label>{tr('建模模式（先定模式，模式决定状态算法）', 'Mode (decides the state algorithm)')}</Label>
              <div className="mt-1 grid gap-2 md:grid-cols-2 xl:grid-cols-4">
                {FA_PATTERN_ORDER.map((p) => {
                  const pair = FA_PATTERN_LABELS[p];
                  const hint = FA_PATTERN_HINTS[p];
                  const active = draft.pattern === p;
                  return (
                    <button
                      key={p}
                      type="button"
                      aria-pressed={active}
                      onClick={() => patchDraft({ pattern: p, template_code: '', fa_level: p === 'node' ? 1 : draft.fa_level })}
                      className={`rounded border px-3 py-2 text-left text-xs transition ${
                        active
                          ? 'border-indigo-500/60 bg-indigo-500/10 text-indigo-200'
                          : 'border-zinc-800 bg-zinc-900/40 text-zinc-400 hover:border-zinc-700'
                      }`}
                    >
                      <div className="font-medium">{tr(pair[0], pair[1])}</div>
                      <div className="mt-0.5 text-[11px] leading-snug text-zinc-500">{tr(hint[0], hint[1])}</div>
                    </button>
                  );
                })}
              </div>
            </div>

            <div className="grid gap-3 md:grid-cols-4">
              <div>
                <Label htmlFor="fa-code">{tr('功能体编码', 'Functional asset code')}</Label>
                <Input
                  id="fa-code"
                  className="mt-1 font-mono text-[11px]"
                  value={draft.fa_code}
                  placeholder="FA-TUNNEL-LIGHT-01"
                  onChange={(e) => patchDraft({ fa_code: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="fa-template">{tr('模板', 'Template')}</Label>
                <Select
                  id="fa-template"
                  className="mt-1 w-full"
                  value={draft.template_code}
                  onValueChange={(v) => {
                    const tpl = templates.find((t) => t.code === v);
                    patchDraft({
                      template_code: v,
                      fa_type: tpl?.fa_type ?? draft.fa_type,
                      // 模板给的是「这一类」的默认值：min_required 与冗余模式可以照抄，
                      // 运营仍可改（本实例可以有更严的下限）。
                      min_required: tpl ? tpl.min_required : draft.min_required,
                      redundancy_mode: tpl ? tpl.redundancy_mode : draft.redundancy_mode,
                      criticality_weight: tpl ? tpl.criticality_weight : draft.criticality_weight,
                    });
                  }}
                  options={draftTemplateOptions}
                  aria-label={tr('模板', 'Template')}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {tr('模板只填默认值，不绑定设备', 'A template only prefills defaults; it binds no device')}
                </div>
              </div>
              <div>
                <Label htmlFor="fa-type">{tr('类型（fa_type）', 'Type (fa_type)')}</Label>
                <Input
                  id="fa-type"
                  className="mt-1 font-mono text-[11px]"
                  value={draft.fa_type}
                  placeholder="tunnel_lighting"
                  onChange={(e) => patchDraft({ fa_type: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="fa-site">{tr('站点', 'Site')}</Label>
                <Select
                  id="fa-site"
                  className="mt-1 w-full"
                  value={String(draft.site_id || '')}
                  onValueChange={(v) => patchDraft({ site_id: Number(v) || 0 })}
                  options={formSiteOptions}
                  aria-label={tr('站点', 'Site')}
                />
              </div>
              <div>
                <Label htmlFor="fa-level">{tr('层级', 'Level')}</Label>
                <Select
                  id="fa-level"
                  className="mt-1 w-full"
                  value={String(draft.fa_level)}
                  onValueChange={(v) => patchDraft({ fa_level: Number(v) || FA_LEVEL_MIN })}
                  options={Array.from({ length: FA_LEVEL_MAX - FA_LEVEL_MIN + 1 }, (_, i) => ({
                    value: String(FA_LEVEL_MIN + i),
                    label: `L${FA_LEVEL_MIN + i}`,
                  }))}
                  aria-label={tr('层级', 'Level')}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {tr(`L${FA_LEVEL_MIN}~L${FA_LEVEL_MAX}；有父功能体时层级必须是父层级 + 1`,
                    `L${FA_LEVEL_MIN}–L${FA_LEVEL_MAX}; with a parent it must be parent level + 1`)}
                </div>
              </div>
              <div>
                <Label htmlFor="fa-min">{tr('最少可用数', 'Minimum available')}</Label>
                <Input
                  id="fa-min"
                  className="mt-1 tabular-nums"
                  type="number"
                  min={FA_MEMBER_MIN}
                  max={FA_MEMBER_MAX}
                  value={draft.min_required}
                  onChange={(e) => patchDraft({ min_required: Number(e.target.value) || FA_MEMBER_MIN })}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {tr(`${FA_MEMBER_MIN}~${FA_MEMBER_MAX}：少于此数即判故障或降级`,
                    `${FA_MEMBER_MIN}–${FA_MEMBER_MAX}: below this the asset is degraded or down`)}
                </div>
              </div>
              <div>
                <Label htmlFor="fa-criticality">{tr('关键度', 'Criticality')}</Label>
                <Input
                  id="fa-criticality"
                  className="mt-1 tabular-nums"
                  type="number"
                  min={FA_CRITICALITY_MIN}
                  max={FA_CRITICALITY_MAX}
                  value={draft.criticality_weight}
                  onChange={(e) => patchDraft({ criticality_weight: Number(e.target.value) || FA_CRITICALITY_MIN })}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {tr(`${FA_CRITICALITY_MIN}~${FA_CRITICALITY_MAX}，参与 SA 权重`,
                    `${FA_CRITICALITY_MIN}–${FA_CRITICALITY_MAX}, used by the SA weight`)}
                </div>
              </div>
              <div>
                <Label htmlFor="fa-redundancy">{tr('冗余模式', 'Redundancy')}</Label>
                <Select
                  id="fa-redundancy"
                  className="mt-1 w-full"
                  value={draft.redundancy_mode}
                  onValueChange={(v) => patchDraft({ redundancy_mode: v })}
                  options={redundancyOptions}
                  aria-label={tr('冗余模式', 'Redundancy')}
                />
              </div>
            </div>

            {formError ? (
              <div role="alert" className="rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
                {formError}
              </div>
            ) : null}

            <div className="flex flex-wrap gap-2">
              <Button type="button" onClick={() => void save()} disabled={saving}>
                {saving ? tr('保存中…', 'Saving…') : tr('建模并去挂成员', 'Create and bind members')}
              </Button>
              <Button type="button" variant="ghost" onClick={() => { setDraft(null); setFormError(''); }}>
                {tr('取消', 'Cancel')}
              </Button>
            </div>
          </Card>
        ) : null}

        {state === 'loading' ? null : state === 'ready' || rows.length > 0 ? (
          <>
            {error ? <div className="mb-2"><StaleBanner error={error} /></div> : null}
            <MeTable
              stickyActions
              head={[
                tr('编码', 'Code'),
                tr('名称', 'Name'),
                tr('类型', 'Type'),
                tr('层级', 'Level'),
                tr('站点', 'Site'),
                tr('模式', 'Mode'),
                tr('状态', 'State'),
                tr('关键度', 'Criticality'),
                // 列表接口不返回成员数，这里放的是该实例自己的下限；成员数在详情页。
                <span title={tr('该实例的最小可用数；成员明细在详情页', 'This instance’s minimum-available count; member details live on the detail page')}>
                  {tr('最少可用', 'Min avail.')}
                </span>,
                tr('更新时间', 'Updated'),
                tr('操作', 'Actions'),
              ]}
            >
              {rows.map((row) => {
                const pair = FA_STATE_LABELS[row.state] ?? [row.state, row.state];
                const patternPair = FA_PATTERN_LABELS[row.pattern] ?? [row.pattern, row.pattern];
                return (
                  <tr key={row.id} className="border-b border-zinc-800/40 last:border-0">
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px]">
                      <Link to={`/mechops/functional-assets/${row.id}`} className="text-indigo-300 hover:underline">
                        {row.fa_code}
                      </Link>
                    </td>
                    <td className="px-3 py-2 text-zinc-300">{nameOf(row)}</td>
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">{row.fa_type}</td>
                    <td className="whitespace-nowrap px-3 py-2 tabular-nums text-zinc-400">L{row.fa_level}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-zinc-400">{row.site_code || '—'}</td>
                    <td className="whitespace-nowrap px-3 py-2">
                      <span className="inline-flex items-center whitespace-nowrap rounded border border-zinc-700 bg-zinc-800/40 px-1.5 py-0.5 text-[11px] text-zinc-300">
                        {tr(patternPair[0], patternPair[1])}
                      </span>
                    </td>
                    <td className="whitespace-nowrap px-3 py-2">
                      <span className={`inline-flex items-center whitespace-nowrap rounded border px-1.5 py-0.5 text-[11px] ${stateTone[row.state] ?? stateTone.unknown}`}>
                        {tr(pair[0], pair[1])}
                      </span>
                      {!row.confirmed_at ? (
                        <span className="ms-1 text-[11px] text-zinc-600">{tr('未确认', 'Unconfirmed')}</span>
                      ) : null}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 tabular-nums text-zinc-400">{row.criticality_weight}</td>
                    <td className="whitespace-nowrap px-3 py-2 tabular-nums text-zinc-400">{row.min_required}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">{formatTime(row.updated_at)}</td>
                    <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                      <div className="flex gap-1">
                        <Button size="sm" variant="ghost" onClick={() => navigate(`/mechops/functional-assets/${row.id}`)}>
                          {tr('建模', 'Model')}
                        </Button>
                        <Button
                          size="sm"
                          variant="dangerGhost"
                          aria-label={tr(`删除 ${row.fa_code}`, `Delete ${row.fa_code}`)}
                          disabled={!canWrite}
                          onClick={() => void remove(row)}
                        >
                          <Trash2 size={13} />
                        </Button>
                      </div>
                    </td>
                  </tr>
                );
              })}
              {rows.length === 0 ? (
                <InTableEmpty reason="empty" title={tr('筛选中没有功能体', 'No functional asset matches the filters')} />
              ) : null}
            </MeTable>
            <div className="mt-2 text-[11px] text-zinc-600">
              {tr(`共 ${total} 个功能体。`, `${total} functional asset(s).`)}
            </div>
          </>
        ) : (
          <PageEmpty
            reason={state}
            error={error}
            title={state === 'empty' ? tr('还没有任何功能体', 'No functional asset yet') : undefined}
            hint={state === 'empty'
              ? tr('功能体把一台台设备组成「一条车道」「一座隧道」这样的服务。先选模式建模，再用模板或手工挂成员。',
                'A functional asset turns individual devices into a service such as a lane or a tunnel. Pick a mode, then bind members by hand or from a template.')
              : undefined}
            action={
              state === 'empty' && canWrite ? (
                <Button onClick={openCreate}><Plus size={14} className="mr-1" />{tr('去建模', 'Start modelling')}</Button>
              ) : state === 'no-result' ? (
                <Button
                  variant="ghost"
                  onClick={() => {
                    setFilterType(''); setFilterPattern(''); setFilterState(''); setFilterSite(''); setKeyword('');
                  }}
                >
                  {tr('清除筛选', 'Clear filters')}
                </Button>
              ) : state === 'error' || state === 'forbidden' ? (
                <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              ) : undefined
            }
          />
        )}

        <div className="text-[11px] text-zinc-600">
          {tr('建模尚未完成：功能体要挂上成员并「现场确认」之后才参与状态推导与可用率分母。',
            'Modelling is not finished yet: a functional asset only joins state derivation and the availability denominator after its members are bound and it is confirmed in the field.')}
          {' '}
          <Link to="/mechops/resources" className="text-indigo-300 hover:underline">
            {tr('去资产台账查看可挂设备', 'See bindable devices in the ledger')}
          </Link>
        </div>
      </div>
    </div>
  );
}
