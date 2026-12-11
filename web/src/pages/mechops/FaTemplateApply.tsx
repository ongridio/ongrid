// FaTemplateApply — 「按模板建模」这一块（FR-104 / PRD 附录 B / T-10）。
//
// 列表页的建模向导第三块和详情页的「套用模板再建一个」共用这个组件：模板目录
// 只有一份（18 行行业务语义都在后端 fa_template.go），把它抄成两页必然会漂。
//
// 三条必须在这里守住的规则：
//
// 1. **槽位顺序**。后端 InstantiateFaTemplate 把 resource_ids[i] 绑到展开后的
//    第 i 个槽位（先必需件、后可选件，Qty 已展开）。因此允许「填前 N 个、后面
//    留空」，但不允许跳过中间某个槽位 —— 跳过会让后面的设备顶到前面的槽位上，
//    而且后端不会报错（它只看数量）。这里在提交前检查「已填槽位是前缀」。
//
// 2. **device_composable = false 不得带设备**。隧道是 child_fa 策略，后端对
//    `len(ResourceIDs) > 0` 直接 400。所以整块槽位选择器都不给出来，只写清
//    blocked_reason，并提示去详情页挂子功能体。
//
// 3. **槽位类型过滤照抄后端**。checkTemplateSlot 的口径是「类型必须一致；
//    子类型只在两侧都非空时才比」（T-06 F-4 的宽松口径，代价写在
//    fa_template_uc.go 的注释里）。选择器按同一口径过滤，运营就不会选到必然
//    被 400 的设备；真正的校验仍在后端。
import { useEffect, useMemo, useState } from 'react';
import { Button, Card, Input, Label, Select } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  FA_LEVEL_MIN, SUBTYPE_LABELS, resourceTypeLabelPair,
  instantiateFaTemplate, listFaTemplates, listResources,
  type FaTemplateView, type InstantiateFaResult, type MeResource, type Site,
} from '@/api/mechops';
import { errorText } from './_shared';

/** One expanded slot: Qty is already flattened, so slot i holds one device. */
type Slot = {
  label: string;
  resource_type: string;
  subtype: string;
  role: string;
  /** 同一个模板行展开出的第几台（双 RSU → 1/2、2/2）。 */
  nth: number;
  of: number;
};

/**
 * ROLE_SHORT is the chip-sized wording of the 3-role set. The full sentence
 * («必需（少一件就不算服务）») lives in FA_MEMBER_ROLE_LABELS and is what the
 * member block shows; a slot row has no room for it.
 */
const ROLE_SHORT: Record<string, [string, string]> = {
  required: ['必需', 'Required'],
  optional: ['可选', 'Optional'],
  redundant: ['冗余', 'Redundant'],
};

function expandSlots(tpl: FaTemplateView | undefined): Slot[] {
  if (!tpl) return [];
  const out: Slot[] = [];
  for (const m of tpl.members ?? []) {
    const qty = m.qty > 0 ? m.qty : 1;
    for (let i = 0; i < qty; i += 1) {
      out.push({
        label: m.label,
        resource_type: m.resource_type,
        subtype: m.subtype,
        role: m.role,
        nth: i + 1,
        of: qty,
      });
    }
  }
  return out;
}

type Props = {
  /** 实例挂到的站点。0 = 由本组件内的站点下拉选择（列表页的建模入口）。 */
  siteId?: number;
  siteCode?: string;
  /** 站点下拉的来源，仅在 siteId 为 0 时使用。 */
  sites?: Site[];
  defaultTemplateCode?: string;
  parentFaId?: number;
  canWrite: boolean;
  onCreated(result: InstantiateFaResult): void;
};

/** NO_OPTIONS is the fallback list for a slot index out of range (never expected). */
const NO_OPTIONS: { value: string; label: string }[] = [];

/** FaTemplateApply renders the template catalog and its slot pickers. */
export function FaTemplateApply({
  siteId = 0, siteCode = '', sites = [], defaultTemplateCode = '', parentFaId, canWrite, onCreated,
}: Props) {
  const { tr } = useI18n();
  const [templates, setTemplates] = useState<FaTemplateView[]>([]);
  const [templateCode, setTemplateCode] = useState(defaultTemplateCode);
  const [faCode, setFaCode] = useState('');
  const [pickedSite, setPickedSite] = useState(siteId ? String(siteId) : '');
  const [resources, setResources] = useState<MeResource[]>([]);
  const [picks, setPicks] = useState<string[]>([]);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    void (async () => {
      try {
        const res = await listFaTemplates({ page: 1, page_size: 50 });
        setTemplates(res.items ?? []);
      } catch (err) {
        // 模板目录读不到时整块不可用：没有目录就没有槽位可填。
        setError(errorText(err));
      }
    })();
  }, []);

  const effectiveSiteId = siteId || Number(pickedSite) || 0;
  const effectiveSiteCode = siteId
    ? siteCode
    : (sites.find((s) => s.id === effectiveSiteId)?.site_code ?? '');

  // 设备候选按站点取一次：AddFAMember 要求设备与功能体同域（同一个 dom），
  // 跨域设备后端会 400，所以选择器不给出来。
  useEffect(() => {
    if (!effectiveSiteCode) {
      setResources([]);
      return;
    }
    void (async () => {
      try {
        const res = await listResources({ site_code: effectiveSiteCode, page: 1, page_size: 200 });
        setResources(res.items ?? []);
      } catch {
        // 设备候选取不到时只是选不了设备；模板本身仍可实例化成空壳。
        setResources([]);
      }
    })();
  }, [effectiveSiteCode]);

  const template = useMemo(
    () => templates.find((t) => t.code === templateCode),
    [templates, templateCode],
  );
  const slots = useMemo(() => expandSlots(template), [template]);

  // 换模板就清空已选设备：不同模板的槽位意义不同，留着旧选择会绑错设备。
  useEffect(() => {
    setPicks(slots.map(() => ''));
  }, [slots]);

  const templateOptions = useMemo(
    () => [
      { value: '', label: tr('请选择模板', 'Choose a template') },
      ...templates.map((t) => ({
        value: t.code,
        label: `${t.ord}. ${tr(t.name_zh, t.name_en)}`,
      })),
    ],
    [templates, tr],
  );
  const siteOptions = useMemo(
    () => (siteId ? [] : [
      { value: '', label: tr('请选择站点', 'Choose a site') },
      ...sites.map((s) => ({ value: String(s.id), label: `${s.site_code} ${tr(s.name_zh, s.name_en)}` })),
    ]),
    [siteId, sites, tr],
  );

  // 类型名走 resourceTypeLabelPair：9 类原表 + T-02 新增 4 类，槽位不能显示机器码。
  const typeLabel = (type: string) => {
    const pair = resourceTypeLabelPair(type);
    return tr(pair[0], pair[1]);
  };
  const subtypeLabel = (type: string, subtype: string) => {
    if (!subtype) return tr('任意子类型', 'any subtype');
    const pair = SUBTYPE_LABELS[subtype];
    return pair ? tr(pair[0], pair[1]) : `${type}/${subtype}`;
  };

  /**
   * slotOptionMap filters the site's devices down to what each slot can accept.
   * 与 checkTemplateSlot 同口径：类型必须一致；子类型只在两侧都非空时才比。
   *
   * 预先按槽位序号算好并记忆化：Base UI 的 Select 用 options 的引用同步内部
   * 状态，在 render 里逐槽位 filter 出新数组会让它反复 setState（同组其它页面
   * 都踩过，实测数百条 act 警告）。
   */
  const slotOptionMap = useMemo(() => slots.map((slot) => {
    const usable = resources.filter((r) => r.resource_type === slot.resource_type
      && (slot.subtype === '' || r.subtype === '' || r.subtype === slot.subtype));
    return [
      { value: '', label: tr('暂不绑定', 'Leave unbound') },
      ...usable.map((r) => ({ value: String(r.id), label: `${r.resource_code} ${r.name}`.trim() })),
    ];
  }), [slots, resources, tr]);

  /** pickError reports the "no gaps" rule before it becomes a silent misfill. */
  const pickError = useMemo(() => {
    let seenEmpty = false;
    for (let i = 0; i < picks.length; i += 1) {
      const filled = picks[i] !== '' && picks[i] !== undefined;
      if (!filled) {
        seenEmpty = true;
      } else if (seenEmpty) {
        return tr(
          `槽位必须按顺序填：第 ${i} 个槽位还空着，第 ${i + 1} 个却选了设备。清空后面这一个，或者先把前面补齐。`,
          `Slots fill in order: slot ${i} is empty while slot ${i + 1} has a device. Clear the later one, or fill the earlier ones first.`,
        );
      }
    }
    return '';
  }, [picks, tr]);

  const duplicated = useMemo(() => {
    const seen = new Set<string>();
    for (const p of picks) {
      if (!p) continue;
      if (seen.has(p)) return true;
      seen.add(p);
    }
    return false;
  }, [picks]);

  const bindable = Boolean(template?.device_composable);

  // ---------------------------------------------------------------------
  // 二级模板必须有父节点（P2）
  //
  // PRD 附录 B 的 18 类里 11 类是 FaLevel:1、7 类是 FaLevel:2
  // （gantry_group / comm_ring / distribution_loop / ups_system /
  // tunnel_lighting_segment / tunnel_ventilation_segment / tunnel_fire_zone）。
  //
  // 后端的层级链是固定的：InstantiateFaTemplate 在**没有** parent_fa_id 时
  // 直接把 level 取成模板的 FaLevel（fa_template_uc.go:135），再走 CreateFA →
  // checkFAParent（fa_uc.go:191-197），后者对无父的实例要求
  // `fa_level == FaLevelMin(1)`，否则返回
  // `invalid argument: a level-2 functional asset needs a parent`（400）。
  //
  // 所以「没有父级上下文 + 选中二级模板」是一组**后端必然拒绝**的参数：把按钮
  // 留着能点，唯一结果是运营看到一条英文 400，并以为系统坏了。这里提前挡住，
  // 并说清「去哪儿建」。
  //
  // 注意方向：只在**没有**父级时挡。有父级（详情页③ 传 parent_fa_id，或列表页
  // 的实例本身有父）时二级模板是正常路径，不得误拦 —— 那时后端会把 level 推导
  // 成 parent.fa_level + 1（fa_template_uc.go:141），一级模板也会跟着下移。
  // ---------------------------------------------------------------------
  const hasParentContext = Boolean(parentFaId);
  const templateNeedsParent = (template?.fa_level ?? FA_LEVEL_MIN) > FA_LEVEL_MIN;
  const parentBlocked = templateNeedsParent && !hasParentContext;

  async function submit() {
    setError('');
    setNotice('');
    if (!template) {
      setError(tr('请先选择模板。', 'Choose a template first.'));
      return;
    }
    if (!faCode.trim()) {
      setError(tr('请填写功能体编码。', 'Enter a functional asset code.'));
      return;
    }
    if (!effectiveSiteId) {
      setError(tr('请选择站点。', 'Choose a site.'));
      return;
    }
    // parentBlocked 时按钮是禁用的，这里不再重复判断：同一条原因只出现在
    // 模板信息卡里那一个块，避免同一句话在页面上出现两次。
    if (bindable && pickError) {
      setError(pickError);
      return;
    }
    if (bindable && duplicated) {
      setError(tr('同一台设备不能出现在两个槽位里。', 'The same device cannot fill two slots.'));
      return;
    }
    // 只送「连续已填」的前缀：后端按位置绑定（resource_ids[i] → 第 i 个槽位），
    // 中间的空槽会让后面的设备整体前移、绑到别人的槽位上，而且后端不会报错。
    const denseIds: number[] = [];
    if (bindable) {
      for (const p of picks) {
        if (p === '') break;
        denseIds.push(Number(p));
      }
    }
    setBusy(true);
    try {
      const result = await instantiateFaTemplate(template.code, {
        fa_code: faCode.trim(),
        site_id: effectiveSiteId,
        parent_fa_id: parentFaId || undefined,
        resource_ids: denseIds,
      });
      const missing = result.missing_required;
      setNotice(tr(
        `已按模板「${template.name_zh}」创建 ${result.fa.fa_code}：绑定 ${result.members.length} 台设备`
          + `${missing > 0 ? `，还差 ${missing} 个必需槽位` : ''}。实例尚未现场确认，状态仍为未知。`,
        `Created ${result.fa.fa_code} from "${template.name_en}": ${result.members.length} device(s) bound`
          + `${missing > 0 ? `, ${missing} required slot(s) still empty` : ''}. The instance is not field-confirmed yet, so its state stays unknown.`,
      ));
      setFaCode('');
      setPicks(slots.map(() => ''));
      onCreated(result);
    } catch (err) {
      // 后端在部分绑定失败时会带「fa xxx created, N member(s) bound before slot ...」，
      // 原样展示，运营才知道实例已经建出来了、绑定到哪一步断的。
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Card className="space-y-3 p-4">
      <div>
        <h2 className="text-sm font-medium text-zinc-300">{tr('按模板建模（PRD 附录 B 的 18 类）', 'Model from a template (the 18 classes of PRD appendix B)')}</h2>
        <p className="mt-1 text-[11px] text-zinc-500">
          {tr('模板只声明「这类功能体需要哪些类型的设备、各自什么角色、最少要几个」，不含具体设备。实例建出来后仍未确认，状态未知。',
            'A template only says which device kinds this class of functional asset needs, in which role, and how few may be available. It never names a device. The instance is unconfirmed with an unknown state.')}
        </p>
      </div>

      <div className="grid gap-3 md:grid-cols-3">
        {siteId ? null : (
          <div>
            <Label htmlFor="fa-apply-site">{tr('站点', 'Site')}</Label>
            <Select
              id="fa-apply-site"
              className="mt-1 w-full"
              value={pickedSite}
              onValueChange={setPickedSite}
              options={siteOptions}
              aria-label={tr('站点', 'Site')}
            />
          </div>
        )}
        <div>
          <Label htmlFor="fa-apply-template">{tr('模板', 'Template')}</Label>
          <Select
            id="fa-apply-template"
            className="mt-1 w-full"
            value={templateCode}
            onValueChange={setTemplateCode}
            options={templateOptions}
            aria-label={tr('模板', 'Template')}
          />
        </div>
        <div>
          <Label htmlFor="fa-apply-code">{tr('功能体编码', 'Functional asset code')}</Label>
          <Input
            id="fa-apply-code"
            className="mt-1 font-mono text-[11px]"
            value={faCode}
            placeholder="FA-TUNNEL-LIGHT-01"
            onChange={(e) => setFaCode(e.target.value)}
          />
        </div>
      </div>

      {template ? (
        <div className="rounded border border-zinc-800/60 bg-zinc-900/30 p-3">
          <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-[11px] text-zinc-400">
            <span>{tr('最小可用规则：', 'Minimum-available rule: ')}<span className="text-zinc-200">{template.min_rule}</span></span>
            <span>{tr('换算成台数：', 'As a device count: ')}{template.min_required}</span>
            <span>{tr('槽位：', 'Slots: ')}{template.member_slots}{tr('（必需 ', ' (required ')}{template.required_slots}{tr('）', ')')}</span>
            {template.kpi?.length ? (
              <span>{tr('核心 KPI：', 'Core KPI: ')}{template.kpi.join('、')}</span>
            ) : null}
          </div>
          {template.member_policy === 'child_fa' ? (
            <div className="mt-2 text-[11px] text-amber-300">
              {tr('这类功能体由子功能体组成：', 'This class is composed of child functional assets: ')}
              {(template.child_fa_types ?? []).join('、')}
            </div>
          ) : null}
          {!bindable && template.blocked_reason ? (
            <div role="status" className="mt-2 rounded border border-amber-500/30 bg-amber-500/10 px-2 py-1.5 text-[11px] text-amber-200">
              {template.blocked_reason}
              {' '}
              {tr('可以先实例化成空壳，再到详情页挂子功能体。',
                'You can still create the shell now and attach child functional assets on the detail page.')}
            </div>
          ) : null}
          {/* 二级模板在没有父级上下文时：说明必须先有父节点，并给出两条可行路径。 */}
          {parentBlocked ? (
            <div role="status" className="mt-2 rounded border border-amber-500/30 bg-amber-500/10 px-2 py-1.5 text-[11px] text-amber-200">
              {tr('这一条是二级模板，需要先有父节点：请到父节点详情页用「建子功能体」套用，或者改选一个一级模板。',
                'This is a level-2 template and requires a parent functional asset: apply it as a child on the parent’s page, or choose a level-1 template instead.')}
            </div>
          ) : null}
        </div>
      ) : null}

      {template && bindable && !parentBlocked ? (
        <div className="space-y-2">
          {slots.map((slot, i) => (
            <div key={`${slot.label}-${slot.nth}`} className="grid items-end gap-2 md:grid-cols-[minmax(0,1.2fr)_minmax(0,1fr)_minmax(0,1.6fr)]">
              <div className="text-[11px] text-zinc-400">
                <div className="text-zinc-200">
                  {slot.nth > 1 || slot.of > 1 ? `${slot.label} ${slot.nth}/${slot.of}` : slot.label}
                </div>
                <div className="text-zinc-500">
                  {typeLabel(slot.resource_type)}
                  {' / '}
                  {subtypeLabel(slot.resource_type, slot.subtype)}
                </div>
              </div>
              <div className="text-[11px]">
                <span className="text-zinc-500">{tr('角色：', 'Role: ')}</span>
                <span className="text-zinc-300">
                  {ROLE_SHORT[slot.role] ? tr(ROLE_SHORT[slot.role][0], ROLE_SHORT[slot.role][1]) : slot.role}
                </span>
              </div>
              <Select
                className="w-full"
                value={picks[i] ?? ''}
                onValueChange={(v) => setPicks((prev) => {
                  const next = [...prev];
                  next[i] = v;
                  return next;
                })}
                options={slotOptionMap[i] ?? NO_OPTIONS}
                aria-label={tr(`第 ${i + 1} 个槽位（${slot.label}）的设备`, `Device for slot ${i + 1} (${slot.label})`)}
              />
            </div>
          ))}
          <div className="text-[11px] text-zinc-600">
            {tr('槽位按模板顺序绑定：可以只填前面几个必需件，后面的留到「成员管理」里补；但中间不能跳过。',
              'Slots bind in template order: fill the leading required ones and leave the rest to the member block — but do not skip a slot in the middle.')}
          </div>
          {pickError ? <div role="alert" className="text-[11px] text-amber-300">{pickError}</div> : null}
          {duplicated ? (
            <div role="alert" className="text-[11px] text-amber-300">
              {tr('同一台设备不能出现在两个槽位里。', 'The same device cannot fill two slots.')}
            </div>
          ) : null}
        </div>
      ) : null}

      {error ? (
        <div role="alert" className="rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
          {error}
        </div>
      ) : null}
      {notice ? (
        <div role="status" className="rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
          {notice}
        </div>
      ) : null}

      <div className="flex flex-wrap gap-2">
        <Button
          type="button"
          disabled={!canWrite || busy || !template || Boolean(pickError) || duplicated || parentBlocked}
          title={!canWrite
            ? tr('只读账号不能建模（缺少 mechops:fa:write）',
              'Read-only accounts cannot model (needs mechops:fa:write)')
            : parentBlocked
              ? tr('二级模板需要先有父节点', 'A level-2 template requires a parent functional asset')
              : undefined}
          onClick={() => void submit()}
        >
          {busy ? tr('创建中…', 'Creating…') : tr('按模板创建实例', 'Create from template')}
        </Button>
      </div>
    </Card>
  );
}

export default FaTemplateApply;
