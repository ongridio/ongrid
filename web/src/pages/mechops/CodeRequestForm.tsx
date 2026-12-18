import { useMemo, useState } from 'react';
import { Button, Input, Label, Select, Textarea } from '@/components/ui';
import { Modal } from '@/components/Modal';
import { useI18n } from '@/i18n/locale';
import {
  CODE_DICT_TYPE_LABELS, MAX_REQUEST_QTY, SYSTEM_CODES, SYSTEM_CODE_LABELS,
  createCodeRequest, parseDictEntries, updateCodeRequest,
  type CodeDictVersion, type CodeRequestPayload, type CodeRequestView,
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
// ---------------------------------------------------------------------------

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
  const equOptions = useMemo(() => dictOptions(versions, 'equ_name'), [versions]);
  const positionOptions = useMemo(() => dictOptions(versions, 'equ_position'), [versions]);

  const [systemCode, setSystemCode] = useState(request?.system_code ?? SYSTEM_CODES[0]);
  const [equCode, setEquCode] = useState(request?.equ_code ?? equOptions[0]?.value ?? '');
  const [equName, setEquName] = useState(request?.equ_name ?? '');
  const [posCode, setPosCode] = useState(request?.equ_position_code ?? positionOptions[0]?.value ?? '');
  const [qty, setQty] = useState(String(request?.qty ?? 1));
  const [purpose, setPurpose] = useState(request?.purpose ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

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
    setBusy(true);
    setError('');
    const payload: CodeRequestPayload = {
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
