import { useMemo, useState } from 'react';
import { Plus } from 'lucide-react';
import { Button, Card, EmptyState, Input, Label, Select } from '@/components/ui';
import { Modal } from '@/components/Modal';
import { useI18n } from '@/i18n/locale';
import {
  CODE_DICT_TYPE_LABELS, CODE_DICT_TYPE_ORDER, addCodeDictVersion, parseDictEntries,
  type CodeDictType, type CodeDictVersion,
} from '@/api/mechops';
import { errorText, formatTime } from './_shared';
import { codeRequestErrorText } from './codeRequestText';

// ---------------------------------------------------------------------------
// CodeDictPanel — 编码字典版本（FR-109 R-109-6）
//
// 字典是**追加式版本**：没有"编辑条目"，只有"新增一版"。原因写在验收原文里
// ——「字典变更走版本，未生效版本不可用」，而"改掉一个字"的含义是"以前批过的
// 码现在不合法了"。所以这里只做两件事：看版本表、加一版。
//
// 乐观锁（expected_version）传的是**当前最新版本**：两个 A 同时加版本时，
// 后到的那个会拿到 409 mechops.code_dict_version_conflict —— 那一句要翻成
// "请刷新后重试"，而不是把 mechops.conflict 的原文甩给用户。
// ---------------------------------------------------------------------------

export function CodeDictPanel({
  versions, canApprove, onChanged,
}: {
  versions: CodeDictVersion[];
  canApprove: boolean;
  onChanged(): void;
}) {
  const { tr } = useI18n();
  const [adding, setAdding] = useState(false);

  const rows = useMemo(
    () => versions.slice().sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at)),
    [versions],
  );

  return (
    <Card className="p-4">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <h2 className="text-sm font-medium text-zinc-200">{tr('编码字典版本', 'Code dictionary versions')}</h2>
          <p className="mt-0.5 text-[11px] text-zinc-500">
            {tr('新增条目生成新版本后才可用于提交；未生效版本里的码提交时会被拒绝。停用条目同样走新版本，且不可撤销。',
              'A code becomes usable only after a version is appended; codes in future versions are refused on submit. Deprecation also appends a version and cannot be undone.')}
          </p>
        </div>
        <Button
          variant="ghost"
          disabled={!canApprove}
          onClick={() => setAdding(true)}
          data-testid="code-dict-add"
          title={canApprove
            ? tr('新增或停用字典条目并生成新版本', 'Add or deprecate an entry as a new version')
            : tr('仅平台管理员（A）可维护字典（mechops:types:write）', 'Only the admin (mechops:types:write) may maintain dictionaries')}
        >
          <Plus size={14} className="mr-1" />{tr('新增 / 停用条目', 'Add / deprecate entry')}
        </Button>
      </div>

      <div className="max-w-full min-w-0 overflow-x-auto" data-testid="code-dict-version-table">
        {rows.length === 0 ? (
          <EmptyState
            title={tr('暂无字典版本', 'No dictionary version yet')}
            hint={tr('新增条目会生成 v1 基线版本；空库启动时后端已内置设备名称码与位置码基线。',
              'Adding an entry creates v1; a fresh database is seeded with the built-in name and position dictionaries.')}
          />
        ) : (
          <table className="w-full min-w-[640px] border-collapse text-sm">
            <thead>
              <tr className="border-b border-zinc-800/60 text-left text-xs text-zinc-500">
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('版本', 'Version')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('字典类型', 'Dictionary')}</th>
                <th className="px-3 py-2 font-medium">{tr('新增条目', 'Entries')}</th>
                <th className="px-3 py-2 font-medium">{tr('停用条目', 'Deprecated')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('生效时间', 'Effective')}</th>
                <th className="whitespace-nowrap px-3 py-2 font-medium">{tr('维护人', 'Owner')}</th>
                <th className="px-3 py-2 font-medium">{tr('备注', 'Remark')}</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((v) => {
                const pair = CODE_DICT_TYPE_LABELS[v.dict_type] ?? [v.dict_type, v.dict_type];
                const entries = parseDictEntries(v.added_codes_json);
                // 停用列：旧行的 deprecated_codes_json 是 null（加列之前写进去的行）
                // → parseDictEntries 回空数组 → 显示 '—'，不崩。
                const deprecated = parseDictEntries(v.deprecated_codes_json);
                return (
                  <tr key={v.id} className="border-b border-zinc-800/60 last:border-0">
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{v.version}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-300">{tr(pair[0], pair[1])}</td>
                    <td className="px-3 py-2 text-xs text-zinc-400">
                      <span className="block max-w-[320px] break-words">
                        {entries.length > 0 ? entries.map((e) => `${e.code} ${e.name}`).join('、') : '—'}
                      </span>
                    </td>
                    <td className="px-3 py-2 text-xs text-amber-300/80" data-testid="code-dict-deprecated-cell">
                      <span className="block max-w-[320px] break-words">
                        {deprecated.length > 0 ? deprecated.map((e) => `${e.code} ${e.name}`).join('、') : '—'}
                      </span>
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(v.effective_at)}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-400">{v.owner || '—'}</td>
                    <td className="px-3 py-2 text-xs text-zinc-500">
                      <span className="block max-w-[220px] break-words">{v.remark || '—'}</span>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>

      {!canApprove ? (
        <p className="mt-2 text-[11px] text-zinc-600">
          {tr('当前账号不可维护字典（需要 mechops:types:write，仅 A 持有）。',
            'This account cannot maintain dictionaries (mechops:types:write is held by the admin only).')}
        </p>
      ) : null}

      {adding ? (
        <DictAddModal
          versions={versions}
          onClose={() => setAdding(false)}
          onSaved={() => { setAdding(false); onChanged(); }}
        />
      ) : null}
    </Card>
  );
}

function DictAddModal({
  versions, onClose, onSaved,
}: {
  versions: CodeDictVersion[];
  onClose(): void;
  onSaved(): void;
}) {
  const { tr } = useI18n();
  const [dictType, setDictType] = useState<CodeDictType>('equ_name');
  // mode：新增一版 or 停用一版（docs/22 §4.6：一次一条，与"一次加一条"同粒度）。
  // 停用是**不可逆**的（没有"重新启用"的版本），所以按钮文案与提示要写死这件事。
  const [mode, setMode] = useState<'add' | 'deprecate'>('add');
  const [code, setCode] = useState('');
  const [name, setName] = useState('');
  const [remark, setRemark] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  // 当前最新版本 = 该类型里 created_at 最大的一版（版本号单调递增，后端也按
  // id desc 取）；没有版本时 latest 为空 → 不传 expected_version（新类型从 v1 起）。
  const latest = useMemo(() => {
    const list = versions.filter((v) => v.dict_type === dictType);
    if (list.length === 0) return '';
    return list.reduce((best, v) => (Date.parse(v.created_at) >= Date.parse(best.created_at) ? v : best), list[0]).version;
  }, [versions, dictType]);

  const nextVersion = useMemo(() => {
    if (!latest) return 'v1';
    const n = Number(String(latest).replace(/^v/i, ''));
    return Number.isFinite(n) ? `v${n + 1}` : 'v1';
  }, [latest]);

  const deprecating = mode === 'deprecate';

  async function save() {
    // 停用档只要求 code：name 留空时后端从字典里取"停用当时的名称"（这一类码必须
    // 已存在，所以名字一定查得到）。
    if (code.trim() === '' || (!deprecating && name.trim() === '')) {
      setError(deprecating
        ? tr('要停用的条目编码必填', 'The code to deprecate is required')
        : tr('条目编码与名称都必填', 'Both code and name are required'));
      return;
    }
    setBusy(true);
    setError('');
    try {
      await addCodeDictVersion(deprecating
        ? {
          dict_type: dictType,
          added_codes: [],
          deprecated_codes: [{ code: code.trim(), name: name.trim() }],
          remark: remark.trim(),
          expected_version: latest || undefined,
        }
        : {
          dict_type: dictType,
          added_codes: [{ code: code.trim(), name: name.trim() }],
          remark: remark.trim(),
          expected_version: latest || undefined,
        });
      onSaved();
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
      size="md"
      title={deprecating
        ? tr('停用字典条目（生成新版本，不可撤销）', 'Deprecate dictionary entry (new version, irreversible)')
        : tr('新增字典条目（生成新版本）', 'Add dictionary entry (new version)')}
      footer={(
        <>
          <Button variant="ghost" onClick={onClose}>{tr('取消', 'Cancel')}</Button>
          <Button type="button" disabled={busy} onClick={() => void save()} data-testid="code-dict-add-submit">
            {busy
              ? tr('保存中…', 'Saving…')
              : deprecating
                ? tr('停用并生成新版本', 'Deprecate as a new version')
                : tr('保存并生成新版本', 'Save as a new version')}
          </Button>
        </>
      )}
    >
      <div className="space-y-3">
        <div data-testid="code-dict-deprecate-mode">
          <Label htmlFor="dict-mode">{tr('操作', 'Action')}</Label>
          <Select
            id="dict-mode"
            className="mt-1 w-full"
            value={mode}
            onValueChange={(v) => setMode(v === 'deprecate' ? 'deprecate' : 'add')}
            options={[
              { value: 'add', label: tr('新增条目', 'Add entry') },
              { value: 'deprecate', label: tr('停用条目（不可撤销）', 'Deprecate entry (irreversible)') },
            ]}
            aria-label={tr('操作', 'Action')}
          />
        </div>
        <div data-testid="code-dict-add-type">
          <Label htmlFor="dict-type">{tr('字典类型', 'Dictionary')}</Label>
          <Select
            id="dict-type"
            className="mt-1 w-full"
            value={dictType}
            onValueChange={(v) => setDictType(v as CodeDictType)}
            options={CODE_DICT_TYPE_ORDER.map((t) => {
              const pair = CODE_DICT_TYPE_LABELS[t];
              return { value: t, label: tr(pair[0], pair[1]) };
            })}
            aria-label={tr('字典类型', 'Dictionary')}
          />
        </div>
        <div>
          <Label htmlFor="dict-code">{tr('条目编码（如 SB900 / ST-900）', 'Entry code (e.g. SB900 / ST-900)')}</Label>
          <Input
            id="dict-code"
            className="mt-1 font-mono"
            value={code}
            onChange={(e) => setCode(e.target.value)}
            data-testid={deprecating ? 'code-dict-deprecate-code' : 'code-dict-add-code'}
          />
        </div>
        <div>
          <Label htmlFor="dict-name">
            {deprecating
              ? tr('条目名称（留空则取字典里的当前名称）', 'Entry name (blank = take the current name from the dictionary)')
              : tr('条目名称', 'Entry name')}
          </Label>
          <Input
            id="dict-name"
            className="mt-1"
            value={name}
            onChange={(e) => setName(e.target.value)}
            data-testid={deprecating ? 'code-dict-deprecate-name' : 'code-dict-add-name'}
          />
        </div>
        <div>
          <Label htmlFor="dict-remark">{tr('变更说明（写入审计）', 'Change note (audited)')}</Label>
          <Input
            id="dict-remark"
            className="mt-1"
            value={remark}
            onChange={(e) => setRemark(e.target.value)}
            data-testid="code-dict-add-remark"
          />
        </div>
        <p className="text-[11px] text-zinc-500">
          {tr(`将生成版本 ${nextVersion}（当前最新：${latest || '无'}）；并发变更会返回版本冲突，请刷新后重试。`,
            `This creates ${nextVersion} (latest: ${latest || 'none'}); a concurrent change returns a version conflict — refresh and retry.`)}
        </p>
        {deprecating ? (
          <p className="text-[11px] text-amber-300/80" data-testid="code-dict-deprecate-warning">
            {tr('停用之后：申请单不能再选它、台账也不能再把它写进编码字段；停用不可撤销（没有"重新启用"）。',
              'Once deprecated: new requests cannot pick it and the ledger refuses to write it; deprecation cannot be undone (no re-activation).')}
          </p>
        ) : null}
        {error ? <p role="alert" className="text-xs text-red-300">{error}</p> : null}
      </div>
    </Modal>
  );
}
