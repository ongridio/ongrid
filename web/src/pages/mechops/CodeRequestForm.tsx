import { useEffect, useMemo, useState } from 'react';
import { Button, Input, Label, Select, Textarea } from '@/components/ui';
import { Modal } from '@/components/Modal';
import { useI18n } from '@/i18n/locale';
import { useMechopsPermissions } from '@/store/mechopsPermissions';
import {
  CODE_DICT_TYPE_LABELS, MAX_REQUEST_QTY, SYSTEM_CODES, SYSTEM_CODE_LABELS,
  createCodeRequest, listSites, parseDictEntries, updateCodeRequest,
  type CodeDictVersion, type CodeRequestPayload, type CodeRequestView, type Site,
} from '@/api/mechops';
import { errorText } from './_shared';
import { codeRequestErrorText } from './codeRequestText';

// ---------------------------------------------------------------------------
// CodeRequestForm — 新建 / 编辑申请单（FR-109）
//
// 三个下拉的数据来源必须分清（混了就会出现"选了一个提交时被 400 拒绝的码"）：
//
//	系统码      闭集 XT1~XT5 / XT9（后端 ValidSystemCode）
//	设备名称码  `GET /code-dict/versions?dict_type=equ_name` 的版本条目 ∪ 内置基线
//	安装位置码  同上（dict_type=equ_position）
//
// 名称码与名称**联动**：换码时把名称一起换掉（审批人第一眼看的是名称，两者对不上
// 会让人以为选错了），但名称仍可手动微调（现场叫法常与字典不同）。
//
// 所属中心（dom）—— O-10 的修复点：表单原来**从不传 dom**，而后端建单要求
// dom 可派生（resolveCodeRequestDom）。验收 S 的平台组织被授权两个中心、
// mechops 角色只在一个中心上，浏览器建单必 400。所以表单自己带上 dom：
//
//	恰好 1 个可选中心  不显示选择器，自动带上（S 不必再手填，也不需要懂 dom）
//	多于 1 个          显示必填 Select，未选时本地拦下（不替人选第一个）
//	0 个 / 权限未加载   不显示也不带 —— 后端唯一角色中心派生兜底
//	编辑               保留原单的 dom（中心是建单时定的事实，不随编辑改）
//
// 可选中心的来源有两条，优先级不能反（r46 在 47 上实测出来的第二条）：
//
//	① `/permissions/me` 的 roles（权威）/ doms（可见中心）—— S 走这条；
//	② 两者都为空时回落到站点接口的 `dom` 列 —— **A 超管的真实形态**：
//	   `/permissions/me` 回 `doms:null, roles:{}`（`iamDomainAdapter.Domains()`
//	   是 bootstrap 桩），一个中心都问不出来，于是页面既不渲染选择器也不带
//	   dom，保存必被后端 400（超管没有"唯一角色中心"可派生）。而 admin 能读到
//	   全量站点，站点自带 `dom` —— 用**数据里真实存在的中心**当候选，既不猜
//	   也不新增接口，A 就能自建申请了。
//	仅当 ① 为空且是新建模式才发这个请求（S 的 roles 有值 → 不发，不变慢）。
//	② 拿到的是一整页（200 条）时不把"只看到 1 个中心"当作唯一中心 —— 站点还
//	   可能有下一页，据此自动带入等于替人选中心（见 centresMayBeIncomplete）。
// ---------------------------------------------------------------------------

/** SITE_PAGE_LIMIT 是回落路径一次取的站点条数（与后端 Page.Normalize 的 200 上限一致）。 */
const SITE_PAGE_LIMIT = 200;

/**
 * centreOptionsOf 摊出"本次建单可以落在哪些中心"。
 *
 * 两个来源的优先级是刻意的：`roles` 是**权威**（非空即代表"我在这些中心有
 * mechops 角色"），`doms` 只是平台组织/中心的可见范围 —— 超管（A）没有
 * mechops 角色，`/permissions/me` 的 `doms` 就是全部中心，此时必须让他选。
 * 用 `doms` 作首选会把"我有两个中心的组织关系、但只在其中一个中心有角色"的 S
 * 也变成多选，反而把 O-10 从"必 400"改成"多一步手选"。
 */
export function centreOptionsOf(view: {
  roles?: Record<string, string>;
  doms?: string[] | null;
} | null): string[] {
  if (!view) return [];
  const roleCentres = Object.keys(view.roles ?? {}).filter((d) => d.trim() !== '');
  const source = roleCentres.length > 0 ? roleCentres : (view.doms ?? []);
  return normalizeCentres(source);
}

/**
 * centreOptionsOfSites 从站点列表的 `dom` 列摊出可选中心（超管回落路径）。
 *
 * 只认**已经在数据里的**中心：站点属于哪个中心是既成事实，拿它当候选不会
 * 造出一个库里根本没有的 dom（那会建出一张对谁都不可见的单子）。
 */
export function centreOptionsOfSites(sites: Pick<Site, 'dom'>[]): string[] {
  return normalizeCentres(sites.map((s) => s.dom ?? ''));
}

/** normalizeCentres 去空、去重、排序（候选中心的唯一形状）。 */
function normalizeCentres(raw: string[]): string[] {
  return Array.from(new Set(raw.map((d) => d.trim()).filter((d) => d !== '')))
    .sort((a, b) => a.localeCompare(b));
}

/** dictOptions 把版本里的条目摊成下拉选项（同码去重，保留先出现的名称）。 */
export function dictOptions(versions: CodeDictVersion[], dictType: string): { value: string; label: string }[] {
  const seen = new Map<string, string>();
  for (const v of versions) {
    if (v.dict_type !== dictType) continue;
    for (const e of parseDictEntries(v.added_codes_json)) {
      if (!seen.has(e.code)) seen.set(e.code, e.name);
    }
  }
  return Array.from(seen.entries()).map(([code, name]) => ({ value: code, label: `${code} · ${name}` }));
}

/** dictNameOf 取某字典码的名称（找不到返回空串）。 */
export function dictNameOf(versions: CodeDictVersion[], dictType: string, code: string): string {
  for (const v of versions) {
    if (v.dict_type !== dictType) continue;
    for (const e of parseDictEntries(v.added_codes_json)) {
      if (e.code === code) return e.name;
    }
  }
  return '';
}

export function CodeRequestForm({
  mode, request, versions, onClose, onSaved,
}: {
  mode: 'create' | 'edit';
  request?: CodeRequestView | null;
  versions: CodeDictVersion[];
  onClose(): void;
  onSaved(view: CodeRequestView): void;
}) {
  const { tr } = useI18n();
  const { view: permsView } = useMechopsPermissions();
  const equOptions = useMemo(() => dictOptions(versions, 'equ_name'), [versions]);
  const positionOptions = useMemo(() => dictOptions(versions, 'equ_position'), [versions]);
  const permCentres = useMemo(() => centreOptionsOf(permsView), [permsView]);

  const [systemCode, setSystemCode] = useState(request?.system_code ?? SYSTEM_CODES[0]);
  const [equCode, setEquCode] = useState(request?.equ_code ?? equOptions[0]?.value ?? '');
  const [equName, setEquName] = useState(request?.equ_name ?? '');
  const [posCode, setPosCode] = useState(request?.equ_position_code ?? positionOptions[0]?.value ?? '');
  const [qty, setQty] = useState(String(request?.qty ?? 1));
  const [purpose, setPurpose] = useState(request?.purpose ?? '');
  const [pickedDom, setPickedDom] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  // 站点推导出来的中心（只在权限面一个中心都问不出来时才去取，见文件头）。
  const [siteCentres, setSiteCentres] = useState<string[]>([]);
  // 站点是否只取到"一整页"（= 可能还有下一页 → 候选中心不全）。
  const [sitePageFull, setSitePageFull] = useState(false);

  const permHasCentres = permCentres.length > 0;

  // 回落路径：`/permissions/me` 给不出任何中心（超管的 doms:null / roles:{}），
  // 就从站点接口的 dom 列取候选。只在**新建**且权限面为空时发，S 的 roles
  // 有值 → 一个请求都不多发；失败/为空就保持"不带 dom、交给后端"的现状，
  // 不阻塞表单（表单打开期间站点接口挂掉不该让人连单都建不了）。
  useEffect(() => {
    if (mode !== 'create' || permHasCentres) return;
    let alive = true;
    listSites({ page: 1, page_size: SITE_PAGE_LIMIT })
      .then((res) => {
        if (!alive) return;
        const items = res?.items ?? [];
        setSiteCentres(centreOptionsOfSites(items));
        // 拿到正满一页 = 站点可能还没取全：此时"只有一个中心"是**样本结论**而
        // 不是事实，不能据此替人认定中心（见 centresMayBeIncomplete）。
        setSitePageFull(items.length >= SITE_PAGE_LIMIT);
      })
      .catch(() => {
        if (!alive) return;
        setSiteCentres([]);
        setSitePageFull(false);
      });
    return () => { alive = false; };
  }, [mode, permHasCentres]);

  const centreOptions = permHasCentres ? permCentres : siteCentres;
  // 候选可能不全（站点满页）时，即使只看到 1 个中心也不当作"唯一中心"：
  // 否则站点跨中心、而第一页 200 条恰好同属一个中心时，A 会在没有选择器的
  // 情况下被静默落进那个中心 —— 正是 resolveWriteDom 那条"不猜一个最近的"
  // 要避免的后果。宁可让他在只有一个选项的下拉里显式点一下。
  const centresMayBeIncomplete = !permHasCentres && sitePageFull;

  // 编辑：中心在建单那一刻就定了（PATCH 也不接受改 dom），原样保留。
  const centreLocked = mode === 'edit' && Boolean(request?.dom);
  const singleCentreFixed = centreOptions.length === 1 && !centresMayBeIncomplete;
  const needsCentrePick = !centreLocked && (centreOptions.length > 1 || (centreOptions.length === 1 && centresMayBeIncomplete));
  const fixedCentre = centreLocked
    ? (request?.dom ?? '')
    : (singleCentreFixed ? centreOptions[0] : '');
  // 落库用的 dom：锁定 → 原值；单中心 → 自动带入；多中心（或候选可能不全）
  // → 用户选的；一个都没有 → 空串（不放进 payload，交给后端按角色中心派生）。
  const dom = needsCentrePick ? pickedDom : fixedCentre;

  function onEquChange(next: string) {
    setEquCode(next);
    const hit = dictNameOf(versions, 'equ_name', next);
    if (hit) setEquName(hit);
  }

  async function save() {
    const n = Number(qty);
    if (!Number.isFinite(n) || n < 1 || n > MAX_REQUEST_QTY) {
      setError(tr(`申请数量需在 1~${MAX_REQUEST_QTY} 之间`, `Quantity must be 1–${MAX_REQUEST_QTY}`));
      return;
    }
    // 多中心必须显式选：静默替他挑第一个 = 单子落到别的中心的读面上。
    if (needsCentrePick && pickedDom === '') {
      setError(tr('请选择所属中心', 'Pick the owning centre'));
      return;
    }
    setBusy(true);
    setError('');
    const payload: CodeRequestPayload = {
      ...(dom ? { dom } : {}),
      system_code: systemCode, equ_code: equCode, equ_name: equName.trim(),
      equ_position_code: posCode, qty: n, purpose: purpose.trim(),
    };
    try {
      const saved = mode === 'edit' && request
        ? await updateCodeRequest(request.id, payload)
        : await createCodeRequest(payload);
      onSaved(saved);
    } catch (err) {
      setError(codeRequestErrorText(err, tr) || errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Modal
      open
      onClose={onClose}
      size="lg"
      title={mode === 'edit'
        ? tr(`编辑编码申请 ${request?.request_no ?? ''}`, `Edit code request ${request?.request_no ?? ''}`)
        : tr('新建编码申请', 'New code request')}
      footer={(
        <>
          <Button variant="ghost" onClick={onClose}>{tr('取消', 'Cancel')}</Button>
          <Button type="button" disabled={busy} onClick={() => void save()} data-testid="code-request-submit">
            {busy ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
          </Button>
        </>
      )}
    >
      <div className="space-y-3" data-testid="code-request-drawer">
        <p className="text-[11px] text-zinc-500">
          {tr(
            '省标主码规则：{system}-{equ}-{position}-{seq4}。提交后按申请数量生成待赋码草稿，审批通过时正式赋码。',
            'Province code rule: {system}-{equ}-{position}-{seq4}. Submitting creates draft assets; the codes are assigned on approval.',
          )}
        </p>
        {needsCentrePick ? (
          <div data-testid="code-request-field-dom">
            <Label htmlFor="cr-dom">{tr('所属中心', 'Owning centre')}</Label>
            <Select
              id="cr-dom"
              className="mt-1 w-full"
              value={pickedDom}
              onValueChange={setPickedDom}
              options={[
                { value: '', label: tr('请选择所属中心', 'Pick the owning centre') },
                ...centreOptions.map((centre) => ({ value: centre, label: centre })),
              ]}
              aria-label={tr('所属中心', 'Owning centre')}
            />
          </div>
        ) : fixedCentre !== '' ? (
          <p className="text-[11px] text-zinc-500" data-testid="code-request-field-dom-fixed">
            {centreLocked
              ? tr(`所属中心：${fixedCentre}（建单时确定，不可更改）`, `Owning centre: ${fixedCentre} (fixed when the request was created)`)
              : tr(`所属中心：${fixedCentre}（由你的中心归属自动带入）`, `Owning centre: ${fixedCentre} (taken from your centre)`)}
          </p>
        ) : null}
        <div data-testid="code-request-field-system">
          <Label htmlFor="cr-system">{tr('系统码', 'System code')}</Label>
          <Select
            id="cr-system"
            className="mt-1 w-full"
            value={systemCode}
            onValueChange={setSystemCode}
            options={SYSTEM_CODES.map((c) => {
              const pair = SYSTEM_CODE_LABELS[c] ?? [c, c];
              return { value: c, label: `${c} · ${tr(pair[0], pair[1])}` };
            })}
            aria-label={tr('系统码', 'System code')}
          />
        </div>
        <div data-testid="code-request-field-equ">
          <Label htmlFor="cr-equ">{tr('设备名称码（字典 equ_name）', 'Equipment name code (dict equ_name)')}</Label>
          <Select
            id="cr-equ"
            className="mt-1 w-full"
            value={equCode}
            onValueChange={onEquChange}
            options={equOptions.length > 0
              ? equOptions
              : [{ value: equCode, label: equCode || tr('字典为空，请先维护字典版本', 'Dictionary is empty — add a version first') }]}
            aria-label={tr('设备名称码', 'Equipment name code')}
          />
        </div>
        <div>
          <Label htmlFor="cr-name">{tr('设备名称（随名称码联动，可微调）', 'Equipment name (follows the code, editable)')}</Label>
          <Input
            id="cr-name"
            className="mt-1"
            value={equName}
            onChange={(e) => setEquName(e.target.value)}
            data-testid="code-request-field-name"
          />
        </div>
        <div data-testid="code-request-field-position">
          <Label htmlFor="cr-position">{tr('安装位置码（字典 equ_position）', 'Installation position code (dict equ_position)')}</Label>
          <Select
            id="cr-position"
            className="mt-1 w-full"
            value={posCode}
            onValueChange={setPosCode}
            options={positionOptions.length > 0
              ? positionOptions
              : [{ value: posCode, label: posCode || tr('字典为空，请先维护字典版本', 'Dictionary is empty — add a version first') }]}
            aria-label={tr('安装位置码', 'Installation position code')}
          />
        </div>
        <div>
          <Label htmlFor="cr-qty">{tr(`申请数量（1~${MAX_REQUEST_QTY}）`, `Quantity (1–${MAX_REQUEST_QTY})`)}</Label>
          <Input
            id="cr-qty"
            className="mt-1"
            type="number"
            min={1}
            max={MAX_REQUEST_QTY}
            value={qty}
            onChange={(e) => setQty(e.target.value)}
            data-testid="code-request-field-qty"
          />
        </div>
        <div>
          <Label htmlFor="cr-purpose">{tr('用途说明', 'Purpose')}</Label>
          <Textarea
            id="cr-purpose"
            className="mt-1"
            rows={2}
            value={purpose}
            onChange={(e) => setPurpose(e.target.value)}
            placeholder={tr('例如：蜀山隧道通风区段扩容', 'e.g. extra jet fans for the Shushan tunnel')}
            data-testid="code-request-field-purpose"
          />
        </div>
        <p className="text-[11px] text-zinc-600">
          {tr(`共 ${CODE_DICT_TYPE_LABELS.equ_name[0]} / ${CODE_DICT_TYPE_LABELS.equ_position[0]} 两类字典；新增条目请到「编码字典」区维护。`,
            'Two dictionaries feed this form: equipment names and installation positions; add entries in the dictionary section.')}
        </p>
        {error ? <p role="alert" className="text-xs text-red-300">{error}</p> : null}
      </div>
    </Modal>
  );
}
