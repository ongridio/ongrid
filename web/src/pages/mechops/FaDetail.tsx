// FaDetail — 功能体详情与建模（FR-104 / T-10 的第二、三、四块）。
//
// 四块内容对应建模的四步，页面上按同一顺序出现：
//   ① 基本信息   模式、层级、站点、最少可用、关键度、冗余模式
//   ② 成员管理   角色三态 + 冗余组；D-04 的互斥在这里落地
//   ③ 模板套用   从模板目录按槽位建一个同级/下级实例（模板是代码资产，不能改写既有实例）
//   ④ 现场确认   确认前置校验 + 确认后只读
//
// D-04 的互斥（后端 fa_uc.go 的 AddFAMember / checkFAParent / recheckPatternChange
// 各挡一次）必须在 UI 上**提前判断并禁用错误入口**，而不是等 400：
//   已有子功能体 → 不能再挂设备；
//   已有设备成员 → 不能再挂子功能体；
//   两者皆空     → 都能选，但选定一类后另一类即锁死（空节点只能选一次方向）。
// 提示文案说人话，不抛错误码 —— 错误码对现场工程师没有意义，说清「现在有什么、
// 先移除什么」才有用。
import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link, useNavigate, useParams } from 'react-router-dom';
import { ArrowLeft, Plus, RefreshCw, Trash2 } from 'lucide-react';
import {
  Button, Card, Input, Label, PageHeader, Select,
} from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  FA_CRITICALITY_MAX, FA_CRITICALITY_MIN, FA_LEVEL_MAX, FA_LEVEL_MIN,
  FA_MEMBER_MAX, FA_MEMBER_MIN, FA_PATTERN_HINTS, FA_PATTERN_LABELS, FA_PATTERN_ORDER,
  FA_REDUNDANCY_LABELS, FA_STATE_LABELS,
  addFAMember, confirmFA, createFA, faAvailability, getFA, listFAs, listFaTemplates, listResources, listSites,
  removeFAMember, updateFA,
  type FaDetail, type FaMember, type FaPattern, type FaSaReport, type FaTemplateView, type FunctionalAsset,
  type MeResource, type Site,
} from '@/api/mechops';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import {
  InTableEmpty, KpiCard, LifecycleChip, MeTable, PageEmpty, StaleBanner, blockState, errorText, formatTime,
} from './_shared';
import { FaTemplateApply } from './FaTemplateApply';

const FA_WRITE = 'mechops:fa:write';

/**
 * SA_WINDOW_DAYS 是可用率/可信度区块的回看窗口（近 30 天）。
 *
 * 不传 from/to 是 400（后端故意不给默认窗口：一个"默认本月"的 SA 接口会在跨月
 * 那天被误读成上个月的报表），所以窗口必须由前端明确算出来。
 */
const SA_WINDOW_DAYS = 30;

/** stateTone mirrors the 5-state FA dictionary (same palette as the list page). */
const stateTone: Record<string, string> = {
  normal: 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300',
  degraded: 'border-amber-500/30 bg-amber-500/10 text-amber-300',
  down: 'border-red-500/30 bg-red-500/10 text-red-300',
  // §3.11 的五态色表：maintenance 灰、unknown 灰 + 虚线（与列表页 / FaStateBadge 同源）。
  maintenance: 'border-zinc-600/50 bg-zinc-700/30 text-zinc-300',
  unknown: 'border-zinc-600/50 border-dashed bg-zinc-700/30 text-zinc-400',
};

/** BasicForm is the editable half of ① 基本信息. */
type BasicForm = {
  pattern: FaPattern;
  fa_type: string;
  template_code: string;
  site_id: number;
  fa_level: number;
  criticality_weight: number;
  redundancy_mode: string;
  min_required: number;
};

function formFrom(fa: FaDetail): BasicForm {
  return {
    pattern: fa.pattern,
    fa_type: fa.fa_type,
    template_code: fa.template_code,
    site_id: fa.site_id,
    fa_level: fa.fa_level,
    criticality_weight: fa.criticality_weight,
    redundancy_mode: fa.redundancy_mode,
    min_required: fa.min_required,
  };
}

/** FaDetailPage — 单个功能体的建模与详情。 */
export default function MeChopsFaDetail() {
  const { tr } = useI18n();
  const navigate = useNavigate();
  const { id = '' } = useParams<{ id: string }>();
  const faID = Number(id) || 0;

  const [detail, setDetail] = useState<FaDetail | null>(null);
  const [children, setChildren] = useState<FunctionalAsset[]>([]);
  const [parent, setParent] = useState<FunctionalAsset | null>(null);
  const [templates, setTemplates] = useState<FaTemplateView[]>([]);
  const [sites, setSites] = useState<Site[]>([]);
  const [resources, setResources] = useState<MeResource[]>([]);

  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>(null);
  const [actionError, setActionError] = useState('');
  const [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false);

  const [form, setForm] = useState<BasicForm | null>(null);
  const [memberDraft, setMemberDraft] = useState<{ resource_id: string; role: string; group: string; weight: number }>({
    resource_id: '', role: 'required', group: '', weight: 1,
  });
  // R-03/U-01: searchable member picker (a cabinet site can hold 57+ assets).
  const [memberSearch, setMemberSearch] = useState('');
  const [childDraft, setChildDraft] = useState<{ template_code: string; fa_code: string }>({
    template_code: '', fa_code: '',
  });
  const [applying, setApplying] = useState(false);

  // FR-105 / §5.4：近 30 天可用率 + 数据可信度 + 影响分钟。与详情是**两条独立
  // 依赖**（一条读 master，一条读状态历史），所以失败只影响本块，不把整页打空。
  const [saReport, setSaReport] = useState<FaSaReport | null>(null);
  const [saError, setSaError] = useState<unknown>(null);
  const [saLoading, setSALoading] = useState(false);

  const { view } = useMechopsPermissions();
  const canWrite = hasObjAct(view, FA_WRITE);

  const load = useCallback(async () => {
    if (!faID) {
      setLoading(false);
      setError(new Error('missing functional asset id'));
      return;
    }
    setLoading(true);
    try {
      const fa = await getFA(faID);
      setDetail(fa);
      setForm(formFrom(fa));
      setError(null);
      // 子功能体列表即 D-04 的「这一节点是否已由子功能体组成」的唯一依据：
      // FADetail 只带成员，不带子节点计数。
      const [kids, res, siteList, tpl] = await Promise.all([
        listFAs({ parent_fa_id: faID, page: 1, page_size: 100 }),
        listResources({ site_code: fa.site_code, page: 1, page_size: 200 }),
        listSites({ page: 1, page_size: 200 }),
        listFaTemplates({ page: 1, page_size: 50 }),
      ]);
      setChildren(kids.items ?? []);
      setResources(res.items ?? []);
      setSites(siteList.items ?? []);
      setTemplates(tpl.items ?? []);
      if (fa.parent_fa_id) {
        try {
          setParent(await getFA(fa.parent_fa_id));
        } catch {
          // 父功能体读不到（被删或跨域）时只是少一个展示项，不影响本页。
          setParent(null);
        }
      } else {
        setParent(null);
      }
    } catch (err) {
      setDetail(null);
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [faID]);

  useEffect(() => { void load(); }, [load]);

  /**
   * loadSA fetches the weighted availability of this FA over the last 30 days.
   *
   * 刻意不在 load() 里：可用率来自状态历史，主数据来自 master，两条链挂了应该
   * 分开表现（主数据读不到才叫"页面坏了"，可用率读不到只是"这块暂时没有数"）。
   */
  const loadSA = useCallback(async () => {
    if (!faID) return;
    setSALoading(true);
    try {
      const to = new Date();
      const from = new Date(to.getTime() - SA_WINDOW_DAYS * 24 * 3600 * 1000);
      const rep = await faAvailability({
        fa_id: faID,
        from: from.toISOString(),
        to: to.toISOString(),
      });
      setSaReport(rep);
      setSaError(null);
    } catch (err) {
      setSaError(err);
    } finally {
      setSALoading(false);
    }
  }, [faID]);

  useEffect(() => { void loadSA(); }, [loadSA]);

  const state = blockState({ error, rowCount: detail ? 1 : 0, loading });

  // 兜底空数组必须记忆化：成员列表是 memberOptions / confirmProblems 的依赖，
  // 每次 render 新建的 [] 会让这两个 useMemo 每帧重算（exhaustive-deps 也会报警）。
  const members = useMemo<FaMember[]>(() => detail?.members ?? [], [detail]);
  const confirmed = Boolean(detail?.confirmed_at);
  const readOnly = confirmed || !canWrite;

  const templateOf = useMemo(
    () => templates.find((t) => t.code === (detail?.template_code ?? '')) ?? null,
    [templates, detail?.template_code],
  );

  /**
   * r44 / P1-03 ②：成员行现在自带 `resource_code` / `resource_name`（后端
   * `FAMemberView`），所以标签优先用它 —— 少一次 `resources` 列表的映射查找，
   * 而且成员设备不在当前页的 resources 里时（列表只拉了 200 条）也**不会**退化成
   * `#13` 这种读不出是哪台的编号。`resources` 兜底保留（老后端没这两个字段）。
   */
  const resourceLabel = useCallback((resourceID: number, member?: { resource_code?: string; resource_name?: string }): string => {
    const fromMember = `${member?.resource_code ?? ''} ${member?.resource_name ?? ''}`.trim();
    if (fromMember) return fromMember;
    const hit = resources.find((r) => r.id === resourceID);
    return hit ? `${hit.resource_code} ${hit.name}`.trim() : `#${resourceID}`;
  }, [resources]);

  // --- ① 基本信息 ---------------------------------------------------------

  const siteOptions = useMemo(
    () => sites.map((s) => ({ value: String(s.id), label: `${s.site_code} ${tr(s.name_zh, s.name_en)}` })),
    [sites, tr],
  );
  const levelOptions = useMemo(
    () => Array.from({ length: FA_LEVEL_MAX - FA_LEVEL_MIN + 1 }, (_, i) => ({
      value: String(FA_LEVEL_MIN + i),
      label: `L${FA_LEVEL_MIN + i}`,
    })),
    [],
  );
  const redundancyOptions = useMemo(
    () => Object.entries(FA_REDUNDANCY_LABELS).map(([value, pair]) => ({ value, label: tr(pair[0], pair[1]) })),
    [tr],
  );
  const roleOptions = useMemo(
    () => [
      { value: 'required', label: tr('必需', 'Required') },
      { value: 'redundant', label: tr('冗余（需分组）', 'Redundant (needs a group)') },
      { value: 'optional', label: tr('可选', 'Optional') },
    ],
    [tr],
  );
  const childTemplateOptions = useMemo(
    () => [
      { value: '', label: tr('请选择模板', 'Choose a template') },
      ...templates.map((t) => ({ value: t.code, label: `${t.ord}. ${tr(t.name_zh, t.name_en)}` })),
    ],
    [templates, tr],
  );

  async function saveBasic() {
    if (!detail || !form) return;
    setActionError('');
    setNotice('');
    if (!detail.parent_fa_id && form.fa_level !== FA_LEVEL_MIN) {
      setActionError(tr(`L${FA_LEVEL_MIN} 以上的功能体必须有父功能体；这条没有父，层级只能是 L${FA_LEVEL_MIN}。`,
        `Assets above L${FA_LEVEL_MIN} need a parent; this one has none, so its level must stay L${FA_LEVEL_MIN}.`));
      return;
    }
    setBusy(true);
    try {
      await updateFA(detail.id, {
        pattern: form.pattern,
        fa_type: form.fa_type,
        template_code: form.template_code,
        site_id: form.site_id,
        fa_level: form.fa_level,
        criticality_weight: form.criticality_weight,
        redundancy_mode: form.redundancy_mode as FunctionalAsset['redundancy_mode'],
        min_required: form.min_required,
      });
      setNotice(tr('基本信息已保存。', 'Basic information saved.'));
      await load();
    } catch (err) {
      // 模式改动会踩到 D-04：后端点名了子功能体数量，原样展示比「保存失败」有用。
      setActionError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  // --- ② 成员管理 ---------------------------------------------------------

  const childCount = children.length;
  const isNode = detail?.pattern === 'node';
  // D-04 双向互斥。
  const deviceBlocked = isNode && childCount > 0;
  const childBlocked = !isNode
    ? true
    : members.length > 0;
  const childLevelFull = (detail?.fa_level ?? FA_LEVEL_MIN) >= FA_LEVEL_MAX;

  const usableMembers = useMemo(() => {
    const taken = new Set(members.map((m) => m.resource_id));
    const q = memberSearch.trim().toLowerCase();
    return resources.filter((r) => {
      if (taken.has(r.id)) return false;
      if (r.lifecycle_state === 'retired') return false;
      if (!q) return true;
      return [r.resource_code, r.name, r.ip, r.site_code].some((v) => String(v ?? '').toLowerCase().includes(q));
    });
  }, [members, resources, memberSearch]);

  const memberOptions = useMemo(() => {
    return [
      { value: '', label: tr('请选择台账设备', 'Choose a ledger device') },
      ...usableMembers.map((r) => ({ value: String(r.id), label: `${r.resource_code} ${r.name}`.trim() })),
    ];
  }, [usableMembers, tr]);

  async function addMember() {
    if (!detail) return;
    setActionError('');
    setNotice('');
    if (memberDraft.role === 'redundant' && !memberDraft.group.trim()) {
      setActionError(tr('冗余成员必须填冗余组（同组内按 N 取 M 计算）。',
        'A redundant member needs a redundancy group; N-of-M is computed inside one group.'));
      return;
    }
    if (!memberDraft.resource_id) {
      setActionError(tr('请先选择要挂的台账设备。', 'Pick a ledger device to bind first.'));
      return;
    }

    setBusy(true);
    try {
      await addFAMember(detail.id, {
        resource_id: Number(memberDraft.resource_id),
        member_role: memberDraft.role as FaMember['member_role'],
        redundancy_group: memberDraft.role === 'redundant' ? memberDraft.group.trim() : '',
        weight: memberDraft.weight || 1,
      });
      setNotice(tr('成员已添加。', 'Member added.'));
      setMemberDraft({ resource_id: '', role: 'required', group: '', weight: 1 });
      await load();
    } catch (err) {
      setActionError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function dropMember(member: FaMember) {
    if (!detail) return;
    setActionError('');
    setNotice('');
    setBusy(true);
    try {
      await removeFAMember(detail.id, member.resource_id);
      setNotice(tr('成员已移除。', 'Member removed.'));
      await load();
    } catch (err) {
      // 409：最后一件 / 会低于 min_required —— 后端说明白了原因，原样展示。
      setActionError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function addChildFA() {
    if (!detail) return;
    setActionError('');
    setNotice('');
    if (!childDraft.fa_code.trim()) {
      setActionError(tr('请填写子功能体编码。', 'Enter the child functional asset code.'));
      return;
    }
    const tpl = templates.find((t) => t.code === childDraft.template_code);
    if (!tpl) {
      setActionError(tr('请选择子功能体的模板。', 'Choose a template for the child functional asset.'));
      return;
    }
    setBusy(true);
    try {
      const created = await createFA({
        fa_code: childDraft.fa_code.trim(),
        fa_type: tpl.fa_type,
        template_code: tpl.code,
        pattern: tpl.pattern,
        site_id: detail.site_id,
        // 层级由父推导：这一条不是选项，是后端 checkFAParent 的硬校验。
        fa_level: detail.fa_level + 1,
        parent_fa_id: detail.id,
        criticality_weight: tpl.criticality_weight,
        redundancy_mode: tpl.redundancy_mode,
        min_required: tpl.min_required,
      });
      setNotice(tr(`子功能体 ${created.fa_code} 已创建（L${created.fa_level}，未现场确认）。去它的详情页挂成员。`,
        `Child functional asset ${created.fa_code} created (L${created.fa_level}, unconfirmed). Bind its members on its own page.`));
      setChildDraft({ template_code: '', fa_code: '' });
      await load();
    } catch (err) {
      setActionError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  // --- ④ 现场确认 ---------------------------------------------------------

  // 组成件：节点型可以是「子功能体」（D-04 保证两者不并存，所以相加不会重复计）。
  const total = isNode ? members.length + childCount : members.length;
  const confirmProblems = useMemo(() => {
    const out: string[] = [];
    if (total < FA_MEMBER_MIN) {
      out.push(isNode
        ? tr('还没有任何组成件：先挂设备成员，或者先建下级的子功能体。',
          'Nothing composes it yet: bind device members, or create child functional assets first.')
        : tr('还没有成员：至少挂 1 台台账设备才能确认。',
          'No members yet: bind at least one ledger device before confirming.'));
    }
    if (detail && detail.min_required > total) {
      out.push(tr(`最少可用数是 ${detail.min_required}，但组成件只有 ${total} 个 —— 这样的功能体会永远判为故障，先补成员或把最少可用数降下来。`,
        `The minimum-available count is ${detail.min_required} but only ${total} component(s) exist — the asset would be permanently down. Add members or lower the minimum.`));
    }
    return out;
  }, [detail, isNode, total, tr]);

  async function confirm() {
    if (!detail) return;
    setActionError('');
    setNotice('');
    setBusy(true);
    try {
      await confirmFA(detail.id);
      setNotice(tr('已现场确认。此后成员与参数只读 —— 调整会走资产变更流水（FR-105），不会静默改写已生效的建模。',
        'Confirmed in the field. Members and parameters are now read-only; changes go through the asset change log (FR-105) instead of silently rewriting a live model.'));
      await load();
    } catch (err) {
      setActionError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  // --- 渲染 ---------------------------------------------------------------

  if (state !== 'ready' && state !== 'loading') {
    return (
      <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
        <PageHeader
          title={tr('功能体详情', 'Functional asset')}
          leading={<Link to="/mechops/functional-assets" className="inline-flex items-center gap-1 hover:underline">
            <ArrowLeft size={12} />{tr('返回功能体列表', 'Back to the list')}
          </Link>}
        />
        <div className="px-6 py-5">
          <PageEmpty
            reason={state}
            error={error}
            action={state === 'error' || state === 'forbidden'
              ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              : undefined}
          />
        </div>
      </div>
    );
  }

  if (!detail || !form) {
    // 首屏加载中：设计语言不允许骨架屏，保持空白即可。
    return <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto" />;
  }

  const statePair = FA_STATE_LABELS[detail.state] ?? [detail.state, detail.state];
  const patternPair = FA_PATTERN_LABELS[detail.pattern] ?? [detail.pattern, detail.pattern];
  const title = templateOf ? tr(templateOf.name_zh, templateOf.name_en) : detail.fa_type;

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        leading={<Link to="/mechops/functional-assets" className="inline-flex items-center gap-1 hover:underline">
          <ArrowLeft size={12} />{tr('返回功能体列表', 'Back to the list')}
        </Link>}
        title={
          <span className="flex flex-wrap items-center gap-2">
            <span className="font-mono text-[13px]">{detail.fa_code}</span>
            <span className="text-zinc-400">{title}</span>
            <span className={`inline-flex items-center rounded border px-1.5 py-0.5 text-[11px] ${stateTone[detail.state] ?? stateTone.unknown}`}>
              {tr(statePair[0], statePair[1])}
            </span>
          </span>
        }
        subtitle={
          // 一段拼出来的副标题：模式 · 层级 · 站点 · 关键度 · 确认状态。每一段各自
          // 走 tr()，不要再套一层 tr() —— 嵌套会先算出语言、再被外层按另一种语言
          // 取一次，中英混排时读起来是夹生的。
          <>
            {tr(patternPair[0], patternPair[1])}
            {` · L${detail.fa_level} · ${detail.site_code || tr('未定站点', 'no site')} · `}
            {tr('关键度', 'criticality')}
            {` ${detail.criticality_weight} · `}
            {detail.confirmed_at ? tr('已现场确认', 'field-confirmed') : tr('未现场确认', 'not confirmed')}
          </>
        }
        actions={
          <Button variant="ghost" onClick={() => void load()}>
            <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
          </Button>
        }
      />

      <div className="space-y-4 px-6 py-5">
        {notice ? (
          <div role="status" className="rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
            {notice}
          </div>
        ) : null}
        {actionError ? (
          <div role="alert" className="rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
            {actionError}
          </div>
        ) : null}

        {/* ① 基本信息 ------------------------------------------------------ */}
        <Card className="space-y-3 p-4">
          <div className="flex items-center justify-between">
            <h2 className="text-sm font-medium text-zinc-300">{tr('① 基本信息', '① Basic information')}</h2>
            {confirmed ? (
              <span className="text-[11px] text-zinc-500">{tr('已现场确认，只读', 'Field-confirmed, read-only')}</span>
            ) : null}
          </div>

          <div className="grid gap-3 md:grid-cols-4">
            <div>
              <Label htmlFor="fd-code">{tr('功能体编码', 'Functional asset code')}</Label>
              <Input id="fd-code" className="mt-1 font-mono text-[11px]" value={detail.fa_code} disabled />
              <div className="mt-1 text-[11px] text-zinc-600">
                {tr('编码是唯一键，创建后不可改', 'The code is the unique key and is immutable')}
              </div>
            </div>
            <div>
              <Label htmlFor="fd-type">{tr('类型（fa_type）', 'Type (fa_type)')}</Label>
              <Input
                id="fd-type"
                className="mt-1 font-mono text-[11px]"
                value={form.fa_type}
                disabled={readOnly}
                onChange={(e) => setForm({ ...form, fa_type: e.target.value })}
              />
            </div>
            <div>
              <Label htmlFor="fd-site">{tr('站点', 'Site')}</Label>
              <Select
                id="fd-site"
                className="mt-1 w-full"
                value={String(form.site_id)}
                disabled={readOnly}
                onValueChange={(v) => setForm({ ...form, site_id: Number(v) || form.site_id })}
                options={siteOptions}
                aria-label={tr('站点', 'Site')}
              />
              <div className="mt-1 text-[11px] text-zinc-600">
                {tr('换站点会同时改路段与管理中心（域）', 'Moving the site also moves the section and domain')}
              </div>
            </div>
            <div>
              <Label htmlFor="fd-level">{tr('层级', 'Level')}</Label>
              <Select
                id="fd-level"
                className="mt-1 w-full"
                value={String(form.fa_level)}
                disabled={readOnly}
                onValueChange={(v) => setForm({ ...form, fa_level: Number(v) || FA_LEVEL_MIN })}
                options={levelOptions}
                aria-label={tr('层级', 'Level')}
              />
              <div className="mt-1 text-[11px] text-zinc-600">
                {parent
                  ? tr(`父功能体 ${parent.fa_code} 在 L${parent.fa_level}，本级只能是 L${Math.min(parent.fa_level + 1, FA_LEVEL_MAX)}`,
                    `Parent ${parent.fa_code} is at L${parent.fa_level}, so this one must be L${Math.min(parent.fa_level + 1, FA_LEVEL_MAX)}`)
                  : tr('顶层功能体是 L1', 'A top-level asset is L1')}
              </div>
            </div>
            <div>
              <Label htmlFor="fd-min">{tr('最少可用数', 'Minimum available')}</Label>
              <Input
                id="fd-min"
                className="mt-1 tabular-nums"
                type="number"
                min={FA_MEMBER_MIN}
                max={FA_MEMBER_MAX}
                value={form.min_required}
                disabled={readOnly}
                onChange={(e) => setForm({ ...form, min_required: Number(e.target.value) || FA_MEMBER_MIN })}
              />
            </div>
            <div>
              <Label htmlFor="fd-criticality">{tr('关键度', 'Criticality')}</Label>
              <Input
                id="fd-criticality"
                className="mt-1 tabular-nums"
                type="number"
                min={FA_CRITICALITY_MIN}
                max={FA_CRITICALITY_MAX}
                value={form.criticality_weight}
                disabled={readOnly}
                onChange={(e) => setForm({ ...form, criticality_weight: Number(e.target.value) || FA_CRITICALITY_MIN })}
              />
            </div>
            <div>
              <Label htmlFor="fd-redundancy">{tr('冗余模式', 'Redundancy')}</Label>
              <Select
                id="fd-redundancy"
                className="mt-1 w-full"
                value={form.redundancy_mode}
                disabled={readOnly}
                onValueChange={(v) => setForm({ ...form, redundancy_mode: v })}
                options={redundancyOptions}
                aria-label={tr('冗余模式', 'Redundancy')}
              />
            </div>
            <div>
              <Label htmlFor="fd-template">{tr('来源模板', 'Source template')}</Label>
              <Input
                id="fd-template"
                className="mt-1 font-mono text-[11px]"
                value={form.template_code || tr('（手工建模）', '(hand-modelled)')}
                disabled
              />
            </div>
          </div>

          <div>
            <Label>{tr('模式（决定状态算法，改动要过 D-04 互斥检查）', 'Mode (decides the state algorithm; changes are checked against D-04)')}</Label>
            <div className="mt-1 grid gap-2 md:grid-cols-2 xl:grid-cols-4">
              {FA_PATTERN_ORDER.map((p) => {
                const pair = FA_PATTERN_LABELS[p];
                const hint = FA_PATTERN_HINTS[p];
                const active = form.pattern === p;
                return (
                  <button
                    key={p}
                    type="button"
                    aria-pressed={active}
                    disabled={readOnly}
                    onClick={() => setForm({ ...form, pattern: p })}
                    className={`rounded border px-3 py-2 text-left text-xs transition disabled:cursor-not-allowed disabled:opacity-60 ${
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
            <div className="mt-1 text-[11px] text-zinc-600">
              {tr('节点型由子功能体组成；其它三种由台账设备组成。已经有成员或子功能体时切到不兼容的模式会被后端拒绝。',
                'A node is composed of child functional assets; the other three are composed of devices. Switching to an incompatible mode while members or children exist is refused.')}
            </div>
          </div>

          {readOnly ? null : (
            <div className="flex flex-wrap gap-2">
              <Button type="button" disabled={busy} onClick={() => void saveBasic()}>
                {busy ? tr('保存中…', 'Saving…') : tr('保存基本信息', 'Save basic information')}
              </Button>
            </div>
          )}
        </Card>

        {/* ①′ 近 30 天可用率与数据可信度（FR-105 / §5.4） ------------------- */}
        <Card className="space-y-3 p-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-sm font-medium text-zinc-300">
              {tr('近 30 天可用率与数据可信度', 'Availability and data trust, last 30 days')}
            </h2>
            <div className="text-[11px] text-zinc-500">
              {saReport
                ? `${formatTime(saReport.window_from)} → ${formatTime(saReport.window_to)}`
                : tr(`窗口：近 ${SA_WINDOW_DAYS} 天`, `Window: last ${SA_WINDOW_DAYS} days`)}
            </div>
          </div>

          {saError ? (
            // 失败只降级本块：主数据与成员管理照常可读。用 role="alert" 因为这块
            // 是用户主动看的报表面，"没有数"与"读失败"必须分得开。
            <div role="alert" className="flex flex-wrap items-center justify-between gap-2 rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
              <span>
                {tr('可用率取数失败：', 'Failed to load availability: ')}
                {errorText(saError)}
              </span>
              <Button size="sm" variant="ghost" onClick={() => void loadSA()}>{tr('重试', 'Retry')}</Button>
            </div>
          ) : saLoading && !saReport ? (
            <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
          ) : !saReport?.items?.length ? (
            <p className="text-[11px] text-zinc-600">
              {tr('该窗口内没有状态历史，算不出可用率（缺数据 ≠ 一直可用）。',
                'No state history in this window, so availability cannot be computed (missing data is not uptime).')}
            </p>
          ) : (
            (() => {
              const item = saReport.items[0];
              // r44 / P2-09②（修复轮 D-2）：建档不到 24h 的功能体，可用率还不具备
              // 意义 —— 渲染「数据积累中」占位，而不是把 0.00% 摆出来（那会被读成
              // "这台设备坏了一整天"）。`accumulating` 缺省/false 时行为不变。
              if (item.accumulating) {
                return (
                  <div
                    data-testid="fa-accumulating"
                    className="rounded border border-sky-500/30 bg-sky-500/10 px-3 py-2 text-xs text-sky-200"
                    title={tr(
                      '该功能体建档不足 24 小时，可用率需要至少一天的状态历史才有意义。',
                      'This asset was created less than 24h ago; availability needs at least a day of state history to mean anything.')}
                  >
                    {tr('数据积累中', 'Accumulating data')}
                    {item.effective_from
                      ? tr(`（自 ${formatTime(item.effective_from)} 起）`, ` (since ${formatTime(item.effective_from)})`)
                      : null}
                  </div>
                );
              }
              const pctText = (v: number | null | undefined): string =>
                (typeof v === 'number' && Number.isFinite(v) ? `${v.toFixed(2)}%` : '—');
              const minText = (v: number | undefined): string =>
                (typeof v === 'number' && Number.isFinite(v) ? `${v.toFixed(2)} min` : '—');
              return (
                <>
                  <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-4">
                    {/* availability_pct 为 null 是「没有可算的时间」，不是 0% ——
                        「—」与「0.00%」在运维眼里是两个完全不同的结论。 */}
                    <KpiCard
                      label={tr('可用率', 'Availability')}
                      value={pctText(item.availability_pct)}
                      hint={item.counted_seconds > 0
                        ? `${tr('应知', 'should know')} ${(item.should_know_seconds / 3600).toFixed(1)} h`
                        : tr('窗口内没有可算的时间', 'Nothing to count in this window')}
                    />
                    <KpiCard
                      label={tr('数据可信度', 'Data trust')}
                      value={pctText(item.data_trust_pct)}
                      hint={tr('已知 ÷ 应知；unknown 只进分母', 'Known ÷ should know; unknown counts only in the denominator')}
                    />
                    <KpiCard
                      label={tr('影响分钟', 'Impact minutes')}
                      value={minText(item.impact_minutes)}
                      hint={tr(`不可用 + 降级 × 0.5（降级 ${minText(item.degraded_minutes)}）`,
                        `Down + degraded × 0.5 (degraded ${minText(item.degraded_minutes)})`)}
                    />
                    <KpiCard
                      label={tr('不可用分钟', 'Down minutes')}
                      value={minText(item.down_minutes)}
                      hint={tr('FR-406 停机损失的取数口径', 'The input for FR-406 downtime loss')}
                    />
                  </div>
                  <p className="text-[11px] text-zinc-600">
                    {tr('检修（maintenance）与已退役（retired）不进分子也不进分母；缺数据只进分母，所以缺数据必然拉低可信度。',
                      'Maintenance and retired are out of both the numerator and the denominator; missing data only counts in the denominator, so missing data always lowers the trust figure.')}
                  </p>
                </>
              );
            })()
          )}
        </Card>

        {/* ② 成员管理 ------------------------------------------------------ */}
        <Card className="space-y-3 p-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-sm font-medium text-zinc-300">{tr('② 成员管理', '② Members')}</h2>
            <div className="text-[11px] text-zinc-400">
              {tr('必需件', 'Required')}
              {' '}
              {members.filter((m) => m.member_role === 'required').length}
              {' / '}
              {tr('总数', 'total')}
              {' '}
              {total}
              {' · '}
              {tr('最少可用', 'min available')}
              {' '}
              {detail.min_required}
              {childCount > 0 ? ` · ${tr('子功能体', 'child FAs')} ${childCount}` : ''}
            </div>
          </div>

          <MeTable head={[
            tr('设备', 'Device'),
            tr('角色', 'Role'),
            tr('冗余组', 'Group'),
            tr('权重', 'Weight'),
            tr('加入时间', 'Added'),
            tr('操作', 'Actions'),
          ]}>
            {members.map((m) => {
              const rolePair = m.member_role === 'required'
                ? ['必需', 'Required']
                : m.member_role === 'redundant'
                  ? ['冗余', 'Redundant']
                  : ['可选', 'Optional'];
              return (
                <tr key={m.id} className="border-b border-zinc-800/40 last:border-0">
                  <td className="px-3 py-2 font-mono text-[11px] text-zinc-300">
                    <Link
                      to={`/mechops/resources?resource=${m.resource_id}`}
                      className="hover:text-sky-300 hover:underline"
                      title={tr('在设备台账中打开', 'Open in the ledger')}
                    >
                      {resourceLabel(m.resource_id, m)}
                    </Link>
                    {/* r44 / P1-03：退役设备还挂在功能体上是**数据异常**（它会让活成员
                        数与 state 由一台已经不存在的设备决定）。在成员行上直接标出来，
                        使用者才知道该把它移出去，而不是去猜"为什么这台不报数"。 */}
                    {m.lifecycle_state === 'retired' ? (
                      <span
                        className="ml-1.5 inline-flex items-center align-middle"
                        title={tr('该设备已退役却仍是本功能体成员（建议移出）', 'This asset is retired but still a member — consider removing it')}
                      >
                        <LifecycleChip state="retired" />
                      </span>
                    ) : null}
                  </td>
                  <td className="whitespace-nowrap px-3 py-2 text-zinc-400">{tr(rolePair[0], rolePair[1])}</td>
                  <td className="whitespace-nowrap px-3 py-2 text-zinc-400">{m.redundancy_group || '—'}</td>
                  <td className="whitespace-nowrap px-3 py-2 tabular-nums text-zinc-400">{m.weight}</td>
                  <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">{formatTime(m.created_at)}</td>
                  <td className="whitespace-nowrap px-3 py-2">
                    <Button
                      size="sm"
                      // r44 / P1-03 ⑥：**退役成员用实心 `danger`**（比 ghost 更明确的
                      // "这一行该清掉了"），在役成员保持 `dangerGhost`（常态操作不该是
                      // 一个红色实心按钮 —— 那会让每一行都在喊"删我"）。
                      // 能否移出仍由后端的 min_required 门禁判定（409）：前端**不**自己
                      // 算 —— 两处算式一旦漂，"能不能移"就会有两个答案。
                      variant={m.lifecycle_state === 'retired' ? 'danger' : 'dangerGhost'}
                      aria-label={tr(`移除成员 ${resourceLabel(m.resource_id, m)}`, `Remove member ${resourceLabel(m.resource_id, m)}`)}
                      title={m.lifecycle_state === 'retired'
                        ? tr('退役设备可安全移出（仍受最少可用数约束）', 'A retired member can be removed safely (still bound by min_required)')
                        : undefined}
                      disabled={readOnly || busy}
                      onClick={() => void dropMember(m)}
                    >
                      <Trash2 size={13} />
                    </Button>
                  </td>
                </tr>
              );
            })}
            {members.length === 0 ? (
              <InTableEmpty
                reason="empty"
                title={tr('还没有设备成员', 'No device member yet')}
                hint={isNode
                  ? tr('节点型功能体通常由子功能体组成；也可以先挂设备，但两类不能同时存在。',
                    'A node is usually composed of child functional assets. Devices may come first, but the two kinds cannot coexist.')
                  : tr('在下方「加设备成员」里选一台台账设备。', 'Pick a ledger device under 「Add a device member」 below.')}
              />
            ) : null}
          </MeTable>

          {/* D-04 的两个入口：各自提前判断，禁用时说明原因。 */}
          <div className="rounded border border-zinc-800/60 bg-zinc-900/30 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-xs font-medium text-zinc-300">{tr('加设备成员', 'Add a device member')}</h3>
              {deviceBlocked ? (
                <span className="text-[11px] text-amber-300">
                  {tr(`这个节点已经由 ${childCount} 个子功能体组成，不能再直接挂设备。要加设备请进入对应的子功能体。`,
                    `This node is already composed of ${childCount} child functional asset(s), so it cannot hold devices. Add devices inside the child assets instead.`)}
                </span>
              ) : null}
            </div>
            {!deviceBlocked ? (
              <div className="mt-2 max-w-sm">
                <Label htmlFor="fd-member-search">{tr('搜索台账设备（编码 / 名称 / IP / 点位）', 'Search ledger devices')}</Label>
                <Input
                  id="fd-member-search"
                  className="mt-1"
                  value={memberSearch}
                  onChange={(e) => setMemberSearch(e.target.value)}
                  placeholder={tr(`可添加 ${usableMembers.length} 台，输入关键字过滤`, `${usableMembers.length} available — type to filter`)}
                />
              </div>
            ) : null}
            <div className="mt-2 grid items-end gap-2 md:grid-cols-[minmax(0,2fr)_minmax(0,1fr)_minmax(0,1fr)_minmax(0,0.7fr)_auto]">
              <div>
                <Label htmlFor="fd-member-res">{tr('台账设备', 'Ledger device')}</Label>
                <Select
                  id="fd-member-res"
                  className="mt-1 w-full"
                  value={memberDraft.resource_id}
                  disabled={readOnly || deviceBlocked || busy}
                  onValueChange={(v) => setMemberDraft({ ...memberDraft, resource_id: v })}
                  options={memberOptions}
                  aria-label={tr('台账设备', 'Ledger device')}
                />
              </div>
              <div>
                <Label htmlFor="fd-member-role">{tr('角色', 'Role')}</Label>
                <Select
                  id="fd-member-role"
                  className="mt-1 w-full"
                  value={memberDraft.role}
                  disabled={readOnly || deviceBlocked || busy}
                  onValueChange={(v) => setMemberDraft({ ...memberDraft, role: v })}
                  options={roleOptions}
                  aria-label={tr('角色', 'Role')}
                />
              </div>
              <div>
                <Label htmlFor="fd-member-group">{tr('冗余组', 'Redundancy group')}</Label>
                <Input
                  id="fd-member-group"
                  className="mt-1"
                  value={memberDraft.group}
                  // 只有冗余角色需要分组：required/optional 带组没有意义，后端会清空。
                  disabled={readOnly || deviceBlocked || busy || memberDraft.role !== 'redundant'}
                  placeholder={memberDraft.role === 'redundant' ? 'rsu-pair-a' : tr('仅冗余成员需要', 'only for redundant')}
                  onChange={(e) => setMemberDraft({ ...memberDraft, group: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="fd-member-weight">{tr('权重', 'Weight')}</Label>
                <Input
                  id="fd-member-weight"
                  className="mt-1 tabular-nums"
                  type="number"
                  min={1}
                  step={0.5}
                  value={memberDraft.weight}
                  disabled={readOnly || deviceBlocked || busy}
                  onChange={(e) => setMemberDraft({ ...memberDraft, weight: Number(e.target.value) || 1 })}
                />
              </div>
              <Button
                type="button"
                disabled={readOnly || deviceBlocked || busy}
                onClick={() => void addMember()}
              >
                <Plus size={14} className="mr-1" />{tr('加入', 'Add')}
              </Button>
            </div>
            <div className="mt-1 text-[11px] text-zinc-600">
              {tr('必需 = 少一件就不算服务；冗余 = 同组内按 N 取 M；可选 = 坏了只降级。单条功能体最多 50 个成员。',
                'Required: one missing and the service is gone. Redundant: N-of-M inside the group. Optional: a failure only degrades. One asset holds at most 50 members.')}
            </div>
          </div>

          <div className="rounded border border-zinc-800/60 bg-zinc-900/30 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-xs font-medium text-zinc-300">{tr('加子功能体', 'Add a child functional asset')}</h3>
              {!isNode ? (
                <span className="text-[11px] text-zinc-500">
                  {tr('只有节点型功能体可以有下级；这一条是通道型/区段型/系统型，所以下级的入口是关的。',
                    'Only a node may hold children. This asset is channel/segment/system, so the entry is closed.')}
                </span>
              ) : members.length > 0 ? (
                <span className="text-[11px] text-amber-300">
                  {tr(`这个节点已经挂了 ${members.length} 台设备，不能再拆成子功能体。要改成子功能体组成，请先移除设备成员。`,
                    `This node already holds ${members.length} device(s) and cannot become composed of child functional assets. Remove the device members first.`)}
                </span>
              ) : childLevelFull ? (
                <span className="text-[11px] text-zinc-500">
                  {tr(`L${FA_LEVEL_MAX} 已是最后一层，不能再挂子功能体。`, `L${FA_LEVEL_MAX} is the deepest level; no children are possible.`)}
                </span>
              ) : (
                <span className="text-[11px] text-zinc-500">
                  {tr(`子功能体的层级由父推导：L${detail.fa_level} → L${detail.fa_level + 1}。`,
                    `The child's level follows the parent: L${detail.fa_level} → L${detail.fa_level + 1}.`)}
                </span>
              )}
            </div>
            <div className="mt-2 grid items-end gap-2 md:grid-cols-[minmax(0,1.4fr)_minmax(0,1.4fr)_auto]">
              <div>
                <Label htmlFor="fd-child-template">{tr('模板', 'Template')}</Label>
                <Select
                  id="fd-child-template"
                  className="mt-1 w-full"
                  value={childDraft.template_code}
                  disabled={readOnly || childBlocked || childLevelFull || busy}
                  onValueChange={(v) => setChildDraft({ ...childDraft, template_code: v })}
                  options={childTemplateOptions}
                  aria-label={tr('子功能体模板', 'Child template')}
                />
              </div>
              <div>
                <Label htmlFor="fd-child-code">{tr('子功能体编码', 'Child code')}</Label>
                <Input
                  id="fd-child-code"
                  className="mt-1 font-mono text-[11px]"
                  value={childDraft.fa_code}
                  disabled={readOnly || childBlocked || childLevelFull || busy}
                  placeholder="FA-TUNNEL-LIGHT-S1"
                  onChange={(e) => setChildDraft({ ...childDraft, fa_code: e.target.value })}
                />
              </div>
              <Button
                type="button"
                disabled={readOnly || childBlocked || childLevelFull || busy}
                onClick={() => void addChildFA()}
              >
                <Plus size={14} className="mr-1" />{tr('建子功能体', 'Create child')}
              </Button>
            </div>

            {children.length > 0 ? (
              <div className="mt-3 space-y-1">
                <div className="text-[11px] text-zinc-500">{tr(`已有 ${children.length} 个子功能体：`, `${children.length} child functional asset(s):`)}</div>
                <div className="flex flex-wrap gap-2">
                  {children.map((c) => (
                    <Link
                      key={c.id}
                      to={`/mechops/functional-assets/${c.id}`}
                      className="rounded border border-zinc-700 bg-zinc-800/40 px-2 py-1 font-mono text-[11px] text-zinc-300 hover:border-zinc-600"
                    >
                      {c.fa_code} · L{c.fa_level}
                    </Link>
                  ))}
                </div>
              </div>
            ) : null}
          </div>
        </Card>

        {/* ③ 模板套用 ------------------------------------------------------ */}
        <div className="space-y-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-sm font-medium text-zinc-300">{tr('③ 按模板再建一个实例', '③ Create another instance from a template')}</h2>
            <Button variant="ghost" size="sm" onClick={() => setApplying((v) => !v)}>
              {applying ? tr('收起', 'Collapse') : tr('展开模板目录', 'Show the catalog')}
            </Button>
          </div>
          <div className="text-[11px] text-zinc-500">
            {tr('模板是受版本管理的代码资产，只能「建实例」，不能改写已存在的实例 —— 所以这里建的是同一站点下的另一个功能体，需要一个新的编码。',
              'Templates are versioned code assets: they create instances, they never rewrite an existing one. What you create here is another functional asset on the same site, with a new code.')}
          </div>
          {applying ? (
            <FaTemplateApply
              siteId={detail.site_id}
              siteCode={detail.site_code}
              defaultTemplateCode={detail.template_code}
              parentFaId={detail.parent_fa_id ?? undefined}
              canWrite={canWrite}
              onCreated={(result) => {
                setNotice(tr(`已按模板创建 ${result.fa.fa_code}（未现场确认）。`,
                  `Created ${result.fa.fa_code} from a template (not confirmed yet).`));
                navigate(`/mechops/functional-assets/${result.fa.id}`);
              }}
            />
          ) : null}
        </div>

        {/* ④ 现场确认 ------------------------------------------------------ */}
        <Card className="space-y-3 p-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-sm font-medium text-zinc-300">{tr('④ 现场确认', '④ Field confirmation')}</h2>
            <span className="text-[11px] text-zinc-400">
              {confirmed
                ? tr(`已确认于 ${formatTime(detail.confirmed_at ?? undefined)}`, `Confirmed at ${formatTime(detail.confirmed_at ?? undefined)}`)
                : tr('未确认：状态恒为未知，不计入可用率', 'Not confirmed: the state stays unknown and it is out of the availability number')}
            </span>
          </div>

          {confirmed ? (
            <div className="rounded border border-zinc-800/60 bg-zinc-900/30 px-3 py-2 text-[11px] text-zinc-400">
              {tr('这一条已生效：成员与参数在页面上只读。之后的任何调整都会记入资产变更流水（FR-105），能追溯到人、时间和原因 —— 不会静默改写正在用的建模。',
                'This asset is live: members and parameters are read-only here. Any later adjustment is recorded in the asset change log (FR-105) with who, when and why — a running model is never silently rewritten.')}
            </div>
          ) : (
            <>
              {confirmProblems.length > 0 ? (
                <ul className="list-disc space-y-0.5 rounded border border-amber-500/30 bg-amber-500/10 px-6 py-2 text-[11px] text-amber-200">
                  {confirmProblems.map((p) => <li key={p}>{p}</li>)}
                </ul>
              ) : (
                <div className="text-[11px] text-zinc-400">
                  {tr(`组成件 ${total} 个，最少可用 ${detail.min_required} 个 —— 满足确认条件。确认后这条功能体才参与状态推导与可用率分母。`,
                    `${total} component(s) against a minimum of ${detail.min_required} — ready to confirm. Only after confirmation does it join state derivation and the availability denominator.`)}
                </div>
              )}
              <div className="flex flex-wrap gap-2">
                <Button
                  type="button"
                  disabled={!canWrite || busy || confirmProblems.length > 0}
                  title={canWrite ? undefined : tr('只读账号不能确认（缺少 mechops:fa:write）',
                    'Read-only accounts cannot confirm (needs mechops:fa:write)')}
                  onClick={() => void confirm()}
                >
                  {tr('现场确认', 'Confirm in the field')}
                </Button>
                <Button type="button" variant="ghost" onClick={() => navigate('/mechops/functional-assets')}>
                  {tr('返回列表', 'Back to the list')}
                </Button>
              </div>
            </>
          )}
          {error ? <StaleBanner error={error} /> : null}
        </Card>
      </div>
    </div>
  );
}
