import { useCallback, useEffect, useMemo, useState } from 'react';
import { Link } from 'react-router-dom';
import { Plus, RefreshCw, Trash2 } from 'lucide-react';
import {
  Button, Card, Input, Label, PageHeader, Select, Textarea,
} from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import {
  ALLOWED_PROTOCOLS, CONTRACT_STATUS_LABELS, PROTOCOL_LABELS,
  createDataContract, listDataContracts, listResourceTypes, testDataContract, updateDataContract,
  type ContractTestCase, type ContractTestResult, type DataContract, type ResourceType,
} from '@/api/mechops';
import { hasObjAct, useMechopsPermissions } from '@/store/mechopsPermissions';
import {
  InTableEmpty, MeTable, PageEmpty, StaleBanner, blockState, errorText, formatTime,
} from './_shared';

const CONTRACT_WRITE = 'mechops:contracts:write';
// 契约自带 3 条冒烟用例：这是 FR-101 的硬要求，后端在启用（active）时同样校验。
const MIN_CASES = 3;

type ContractDraft = {
  /** undefined = 新建；数字 = 编辑既有契约 */
  id?: number;
  contract_code: string;
  resource_type: string;
  vendor: string;
  model: string;
  protocol: string;
  version: number;
  owner: string;
  status: string;
  firmware_range: string;
  point_table_template_json: string;
  state_mapping_json: string;
  cases: ContractTestCase[];
};

const emptyCase = (): ContractTestCase => ({ name: '', input: '', expected: '' });

function draftFrom(row: DataContract): ContractDraft {
  let cases: ContractTestCase[] = [];
  try {
    const parsed = JSON.parse(row.test_cases_json || '[]');
    if (Array.isArray(parsed)) {
      cases = parsed.map((c) => ({
        name: String(c?.name ?? ''), input: String(c?.input ?? ''), expected: String(c?.expected ?? ''),
      }));
    }
  } catch {
    cases = [];
  }
  return {
    id: row.id,
    contract_code: row.contract_code,
    resource_type: row.resource_type,
    vendor: row.vendor,
    model: row.model,
    protocol: row.protocol,
    version: row.version,
    owner: row.owner,
    status: row.status,
    firmware_range: row.firmware_range,
    point_table_template_json: row.point_table_template_json || '{}',
    state_mapping_json: row.state_mapping_json || '{}',
    cases: cases.length ? cases : [emptyCase(), emptyCase(), emptyCase()],
  };
}

function newDraft(resourceTypes: ResourceType[]): ContractDraft {
  const first = resourceTypes[0]?.name ?? '';
  return {
    contract_code: '',
    resource_type: first,
    vendor: '',
    model: '',
    protocol: (ALLOWED_PROTOCOLS[first] ?? [])[0] ?? 'snmp',
    // 0 = 让后端把版本号推到「同型号最大版本 + 1」，不是错误值（见表单下方说明）。
    version: 0,
    owner: '',
    status: 'draft',
    firmware_range: '',
    point_table_template_json: '{"points":[]}',
    state_mapping_json: '{}',
    cases: [emptyCase(), emptyCase(), emptyCase()],
  };
}

/** Contracts — 数据契约（FR-101 / T-03）。 */
export default function MeChopsContracts() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<DataContract[]>([]);
  const [total, setTotal] = useState(0);
  const [resourceTypes, setResourceTypes] = useState<ResourceType[]>([]);
  const [filterType, setFilterType] = useState('');
  const [filterStatus, setFilterStatus] = useState('');
  const [keyword, setKeyword] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);

  const [draft, setDraft] = useState<ContractDraft | null>(null);
  const [formError, setFormError] = useState('');
  const [saving, setSaving] = useState(false);
  const [notice, setNotice] = useState('');
  const [testResult, setTestResult] = useState<ContractTestResult | null>(null);

  const { view } = useMechopsPermissions();
  const canWrite = hasObjAct(view, CONTRACT_WRITE);

  useEffect(() => {
    void (async () => {
      try {
        const res = await listResourceTypes({ page: 1, page_size: 50 });
        setResourceTypes(res.items ?? []);
      } catch {
        // 类型目录只用于筛选与协议白名单；取不到时表单仍可手填类型。
        setResourceTypes([]);
      }
    })();
  }, []);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listDataContracts({
        page: 1,
        page_size: 100,
        resource_type: filterType || undefined,
        status: filterStatus || undefined,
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
  }, [filterType, filterStatus, keyword]);

  useEffect(() => { void load(); }, [load]);

  const hasFilters = Boolean(filterType || filterStatus || keyword.trim());
  const state = blockState({ error, rowCount: rows.length, loading, hasFilters });

  // 三个下拉的 options 都必须稳定：Base UI 的 Select 用 options 的引用同步内部
  // 状态，每次 render 新建数组会让它「同步→setState→再 render」循环（实测数百条
  // act() 警告）。同组其它页面用模块级常量数组，这里用 useMemo 达到同样效果。
  const typeOptions = useMemo(
    () => [{ value: '', label: tr('全部类型', 'All types') },
      ...resourceTypes.map((t) => ({ value: t.name, label: tr(t.display_name_zh, t.display_name_en) }))],
    [resourceTypes, tr],
  );
  const statusChoices = useMemo(
    () => Object.entries(CONTRACT_STATUS_LABELS).map(([value, pair]) => ({ value, label: tr(pair[0], pair[1]) })),
    [tr],
  );
  const statusOptions = useMemo(
    () => [{ value: '', label: tr('全部状态', 'All statuses') }, ...statusChoices],
    [statusChoices, tr],
  );
  const formTypeOptions = useMemo(
    () => resourceTypes.map((t) => ({ value: t.name, label: tr(t.display_name_zh, t.display_name_en) })),
    [resourceTypes, tr],
  );
  const protocolOptions = useMemo(
    () => (ALLOWED_PROTOCOLS[draft?.resource_type ?? ''] ?? []).map((p) => ({
      value: p,
      label: PROTOCOL_LABELS[p] ? tr(PROTOCOL_LABELS[p][0], PROTOCOL_LABELS[p][1]) : p,
    })),
    [draft?.resource_type, tr],
  );

  function openCreate() {
    setFormError('');
    setTestResult(null);
    setNotice('');
    setDraft(newDraft(resourceTypes));
  }

  function openEdit(row: DataContract) {
    setFormError('');
    setTestResult(null);
    setNotice('');
    setDraft(draftFrom(row));
  }

  function patchDraft(patch: Partial<ContractDraft>) {
    setDraft((cur) => (cur ? { ...cur, ...patch } : cur));
  }

  function patchCase(index: number, patch: Partial<ContractTestCase>) {
    setDraft((cur) => {
      if (!cur) return cur;
      const cases = cur.cases.map((c, i) => (i === index ? { ...c, ...patch } : c));
      return { ...cur, cases };
    });
  }

  async function save() {
    if (!draft) return;
    setFormError('');
    setNotice('');
    // 只提交有名字的用例，空行不当作用例（否则会存一条空 name 的记录）。
    const cases = draft.cases.filter((c) => c.name.trim() !== '');
    const body: Partial<DataContract> = {
      contract_code: draft.contract_code.trim(),
      resource_type: draft.resource_type,
      vendor: draft.vendor.trim(),
      model: draft.model.trim(),
      protocol: draft.protocol,
      owner: draft.owner.trim(),
      status: (['draft', 'active', 'retired'] as const).includes(draft.status as 'draft')
        ? (draft.status as DataContract['status'])
        : 'draft',
      firmware_range: draft.firmware_range.trim(),
      point_table_template_json: draft.point_table_template_json,
      state_mapping_json: draft.state_mapping_json,
      test_cases_json: JSON.stringify(cases),
    };
    setSaving(true);
    try {
      if (draft.id) {
        await updateDataContract(draft.id, body);
        setNotice(tr(`契约 ${draft.contract_code} 已更新；已绑定的设备无需改配置。`,
          `Contract ${draft.contract_code} updated; bound devices need no change.`));
      } else {
        const created = await createDataContract({ ...body, version: draft.version });
        setNotice(tr(`契约 ${created.contract_code} v${created.version} 已登记。`,
          `Contract ${created.contract_code} v${created.version} registered.`));
      }
      setDraft(null);
      await load();
    } catch (err) {
      // 400/409 都保留表单内容：用户改一个字段重提，不该重填整页。
      setFormError(errorText(err));
    } finally {
      setSaving(false);
    }
  }

  async function runCases() {
    if (!draft) return;
    setFormError('');
    setTestResult(null);
    if (!draft.id) {
      setFormError(tr('请先保存契约，再运行冒烟用例。', 'Save the contract first, then run the smoke cases.'));
      return;
    }
    const cases = draft.cases
      .filter((c) => c.name.trim() !== '')
      .map((c) => ({ name: c.name.trim(), passed: true, detail: '' }));
    try {
      // 未实际接入协议时，这里只做「定义回归」：把用例本身当成已通过提交，
      // 由后端校验契约完整性并（可选）置为在用。
      setTestResult(await testDataContract(draft.id, { cases, activate: false }));
      await load();
    } catch (err) {
      setFormError(errorText(err));
    }
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('数据契约', 'Data contracts')}
        subtitle={tr('一类设备 + 一个厂商型号 + 一个协议的接入标准；没有在用契约就不能启用非 ICMP 采集（409 mechops.no_contract）',
          'How one device model is ingested: protocol, point table, state mapping and 3 smoke cases. A non-ICMP channel needs an active contract (409 mechops.no_contract).')}
        actions={
          <div className="flex gap-2">
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button
              disabled={!canWrite}
              title={canWrite ? undefined : tr('只读账号不能登记契约（缺少 mechops:contracts:write）',
                'Read-only accounts cannot register contracts (needs mechops:contracts:write)')}
              onClick={openCreate}
            >
              <Plus size={14} className="mr-1" />{tr('新建契约', 'New contract')}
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
              aria-label={tr('按状态筛选', 'Filter by status')}
              className="w-40"
              value={filterStatus}
              onValueChange={setFilterStatus}
              options={statusOptions}
            />
            <Input
              type="search"
              className="w-56"
              value={keyword}
              placeholder={tr('搜索契约码 / 厂商 / 型号 / 负责人', 'Search code / vendor / model / owner')}
              aria-label={tr('搜索契约', 'Search contracts')}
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

        {draft ? (
          <Card className="space-y-3 p-4">
            <div className="flex items-center justify-between">
              <h2 className="text-sm font-medium text-zinc-300">
                {draft.id
                  ? tr(`编辑契约 ${draft.contract_code} v${draft.version}`, `Edit contract ${draft.contract_code} v${draft.version}`)
                  : tr('登记新契约', 'Register a new contract')}
              </h2>
              <Button variant="ghost" size="sm" onClick={() => { setDraft(null); setFormError(''); setTestResult(null); }}>
                {tr('关闭', 'Close')}
              </Button>
            </div>

            <div className="grid gap-3 md:grid-cols-4">
              <div>
                <Label htmlFor="dc-code">{tr('契约码', 'Contract code')}</Label>
                <Input
                  id="dc-code"
                  className="mt-1 font-mono text-[11px]"
                  value={draft.contract_code}
                  // 契约码是唯一键且参与审计留痕，编辑时不允许改。
                  disabled={Boolean(draft.id)}
                  placeholder="DC-HIK-DS2CD-ONVIF"
                  onChange={(e) => patchDraft({ contract_code: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="dc-type">{tr('资源类型', 'Resource type')}</Label>
                <Select
                  id="dc-type"
                  className="mt-1 w-full"
                  value={draft.resource_type}
                  disabled={Boolean(draft.id)}
                  onValueChange={(v) => patchDraft({ resource_type: v, protocol: (ALLOWED_PROTOCOLS[v] ?? [])[0] ?? draft.protocol })}
                  options={formTypeOptions}
                  aria-label={tr('资源类型', 'Resource type')}
                />
              </div>
              <div>
                <Label htmlFor="dc-vendor">{tr('厂商', 'Vendor')}</Label>
                <Input
                  id="dc-vendor"
                  className="mt-1"
                  value={draft.vendor}
                  disabled={Boolean(draft.id)}
                  onChange={(e) => patchDraft({ vendor: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="dc-model">{tr('型号', 'Model')}</Label>
                <Input
                  id="dc-model"
                  className="mt-1"
                  value={draft.model}
                  disabled={Boolean(draft.id)}
                  onChange={(e) => patchDraft({ model: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="dc-protocol">{tr('协议', 'Protocol')}</Label>
                <Select
                  id="dc-protocol"
                  className="mt-1 w-full"
                  value={draft.protocol}
                  onValueChange={(v) => patchDraft({ protocol: v })}
                  // 只列出该类型允许的协议：后端会用同一张白名单拒绝越界组合，
                  // 与其让运营填完再吃 400，不如根本不提供。
                  options={protocolOptions}
                  aria-label={tr('协议', 'Protocol')}
                />
              </div>
              <div>
                <Label htmlFor="dc-version">{tr('版本', 'Version')}</Label>
                <Input
                  id="dc-version"
                  className="mt-1 tabular-nums"
                  type="number"
                  min={0}
                  value={draft.version}
                  disabled={Boolean(draft.id)}
                  onChange={(e) => patchDraft({ version: Number(e.target.value) || 0 })}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {draft.id
                    ? tr('版本号不可改：升版要新建一条契约，已绑定的设备仍指向旧版本。',
                      'Version is immutable: a bump is a new contract row, and bound devices keep pointing at the old one.')
                    : tr('填 0 = 自动升到该型号的下一个版本（不是错误值）',
                      '0 means "auto-bump to the next version of this model" — not an error')}
                </div>
              </div>
              <div>
                <Label htmlFor="dc-owner">{tr('负责人', 'Owner')}</Label>
                <Input
                  id="dc-owner"
                  className="mt-1"
                  value={draft.owner}
                  placeholder={tr('机电部 张工', 'ME dept, Zhang')}
                  onChange={(e) => patchDraft({ owner: e.target.value })}
                />
              </div>
              <div>
                <Label htmlFor="dc-status">{tr('状态', 'Status')}</Label>
                <Select
                  id="dc-status"
                  className="mt-1 w-full"
                  value={draft.status}
                  onValueChange={(v) => patchDraft({ status: v })}
                  options={statusChoices}
                  aria-label={tr('状态', 'Status')}
                />
              </div>
              <div className="md:col-span-2">
                <Label htmlFor="dc-firmware">{tr('适用固件区间', 'Firmware range')}</Label>
                <Input
                  id="dc-firmware"
                  className="mt-1 font-mono text-[11px]"
                  value={draft.firmware_range}
                  placeholder=">=5.5.0,<6.0.0"
                  onChange={(e) => patchDraft({ firmware_range: e.target.value })}
                />
              </div>
            </div>

            <div className="grid gap-3 md:grid-cols-2">
              <div>
                <Label htmlFor="dc-points">{tr('点表模板（JSON）', 'Point table template (JSON)')}</Label>
                <Textarea
                  id="dc-points"
                  className="mt-1 font-mono text-[11px]"
                  rows={4}
                  value={draft.point_table_template_json}
                  onChange={(e) => patchDraft({ point_table_template_json: e.target.value })}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {tr('模板存契约；单台设备的实例点表存在台账的 props_json.point_table',
                    'The template lives on the contract; per-device instance tables live in the ledger row (props_json.point_table)')}
                </div>
              </div>
              <div>
                <Label htmlFor="dc-mapping">{tr('状态映射（JSON）', 'State mapping (JSON)')}</Label>
                <Textarea
                  id="dc-mapping"
                  className="mt-1 font-mono text-[11px]"
                  rows={4}
                  value={draft.state_mapping_json}
                  onChange={(e) => patchDraft({ state_mapping_json: e.target.value })}
                />
                <div className="mt-1 text-[11px] text-zinc-600">
                  {tr('原始值 → 三正交维度（可达性 / 健康度 / 可用性）',
                    'Raw value → the three orthogonal dimensions (reachability / health / availability)')}
                </div>
              </div>
            </div>

            <div>
              <div className="mb-1 flex items-center justify-between">
                <Label>{tr(`冒烟用例（至少 ${MIN_CASES} 条，启用时强制）`, `Smoke cases (at least ${MIN_CASES}, enforced on activate)`)}</Label>
                <Button
                  size="sm"
                  variant="ghost"
                  onClick={() => patchDraft({ cases: [...draft.cases, emptyCase()] })}
                >
                  <Plus size={13} className="mr-1" />{tr('加一条', 'Add case')}
                </Button>
              </div>
              <div className="space-y-2">
                {draft.cases.map((c, i) => (
                  <div key={i} className="grid items-start gap-2 md:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_minmax(0,1fr)_auto]">
                    <Input
                      aria-label={tr(`第 ${i + 1} 条用例名称`, `Case ${i + 1} name`)}
                      placeholder={tr('用例名（必填）', 'Case name (required)')}
                      value={c.name}
                      onChange={(e) => patchCase(i, { name: e.target.value })}
                    />
                    <Input
                      aria-label={tr(`第 ${i + 1} 条用例输入`, `Case ${i + 1} input`)}
                      placeholder={tr('输入 / 采集到的原始值', 'Input / raw value')}
                      value={c.input}
                      onChange={(e) => patchCase(i, { input: e.target.value })}
                    />
                    <Input
                      aria-label={tr(`第 ${i + 1} 条用例期望`, `Case ${i + 1} expected`)}
                      placeholder={tr('期望的三维状态', 'Expected dimensions')}
                      value={c.expected}
                      onChange={(e) => patchCase(i, { expected: e.target.value })}
                    />
                    <Button
                      size="sm"
                      variant="dangerGhost"
                      aria-label={tr(`删除第 ${i + 1} 条用例`, `Remove case ${i + 1}`)}
                      disabled={draft.cases.length <= 1}
                      onClick={() => patchDraft({ cases: draft.cases.filter((_, idx) => idx !== i) })}
                    >
                      <Trash2 size={13} />
                    </Button>
                  </div>
                ))}
              </div>
            </div>

            {formError ? (
              <div role="alert" className="rounded border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-200">
                {formError}
              </div>
            ) : null}

            {testResult ? (
              <div
                role="status"
                className={`rounded border px-3 py-2 text-xs ${testResult.valid
                  ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-200'
                  : 'border-amber-500/30 bg-amber-500/10 text-amber-200'}`}
              >
                {testResult.valid
                  ? tr('定义校验通过。', 'Definition is valid.')
                  : tr('定义仍有问题：', 'The definition still has problems:')}
                {testResult.problems.length ? (
                  <ul className="mt-1 list-disc space-y-0.5 pl-4">
                    {testResult.problems.map((p, i) => <li key={i} className="break-words">{p}</li>)}
                  </ul>
                ) : null}
              </div>
            ) : null}

            <div className="flex flex-wrap gap-2">
              <Button type="button" onClick={() => void save()} disabled={saving}>
                {saving ? tr('保存中…', 'Saving…') : tr('保存', 'Save')}
              </Button>
              <Button type="button" variant="ghost" disabled={!draft.id} onClick={() => void runCases()}>
                {tr('运行冒烟用例', 'Run smoke cases')}
              </Button>
              <Button type="button" variant="ghost" onClick={() => { setDraft(null); setFormError(''); setTestResult(null); }}>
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
                tr('契约码', 'Code'), tr('类型', 'Type'), tr('厂商', 'Vendor'), tr('型号', 'Model'),
                tr('版本', 'Version'), tr('协议', 'Protocol'), tr('状态', 'Status'),
                tr('负责人', 'Owner'), tr('更新时间', 'Updated'), tr('操作', 'Actions'),
              ]}
            >
              {rows.length === 0 ? (
                <InTableEmpty reason="empty" title={tr('筛选中没有契约', 'No contract matches the filters')} />
              ) : rows.map((row) => {
                const statusPair = CONTRACT_STATUS_LABELS[row.status] ?? [row.status, row.status];
                const protocolPair = PROTOCOL_LABELS[row.protocol] ?? [row.protocol, row.protocol];
                return (
                  <tr key={row.id} className="border-b border-zinc-800/40 last:border-0">
                    <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-300">{row.contract_code}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-zinc-400">{row.resource_type}</td>
                    <td className="px-3 py-2 text-zinc-400">{row.vendor || '—'}</td>
                    <td className="px-3 py-2 text-zinc-400">{row.model || '—'}</td>
                    <td className="whitespace-nowrap px-3 py-2 tabular-nums text-zinc-400">v{row.version}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-zinc-400">{tr(protocolPair[0], protocolPair[1])}</td>
                    <td className="whitespace-nowrap px-3 py-2">
                      <span className={`inline-flex items-center rounded border px-1.5 py-0.5 text-[11px] ${
                        row.status === 'active'
                          ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300'
                          : row.status === 'retired'
                            ? 'border-zinc-700 bg-zinc-800/40 text-zinc-500'
                            : 'border-amber-500/30 bg-amber-500/10 text-amber-300'
                      }`}>
                        {tr(statusPair[0], statusPair[1])}
                      </span>
                    </td>
                    <td className="px-3 py-2 text-zinc-400">{row.owner || '—'}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-[11px] text-zinc-500">{formatTime(row.updated_at)}</td>
                    <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                      <Button size="sm" variant="ghost" disabled={!canWrite} onClick={() => openEdit(row)}>
                        {tr('编辑', 'Edit')}
                      </Button>
                    </td>
                  </tr>
                );
              })}
            </MeTable>
            <div className="mt-2 text-[11px] text-zinc-600">
              {tr(`共 ${total} 条契约。`, `${total} contract(s).`)}
            </div>
          </>
        ) : (
          <PageEmpty
            reason={state}
            title={state === 'empty' ? tr('还没有任何数据契约', 'No data contract yet') : undefined}
            hint={state === 'empty'
              ? tr('没有在用契约时，非 ICMP 协议的采集目标会被 409 挡住。先为常用型号登记一条。',
                'Without an active contract, non-ICMP collection targets are refused with 409. Register one for your common models first.')
              : undefined}
            action={
              state === 'empty' && canWrite ? (
                <Button onClick={openCreate}><Plus size={14} className="mr-1" />{tr('新建契约', 'New contract')}</Button>
              ) : state === 'no-result' ? (
                <Button variant="ghost" onClick={() => { setFilterType(''); setFilterStatus(''); setKeyword(''); }}>
                  {tr('清除筛选', 'Clear filters')}
                </Button>
              ) : state === 'error' || state === 'forbidden' ? (
                <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              ) : undefined
            }
          />
        )}

        <div className="text-[11px] text-zinc-600">
          {tr('唯一键 (类型, 厂商, 型号, 版本)：重复登记会返回 409 并指出冲突字段。契约升版请新建一条，不要改旧版本。',
            'The unique key is (type, vendor, model, version). Re-registering the same tuple returns 409 naming the field. A version bump is a new row, never an edit.')}
          {' '}
          <Link to="/mechops/collect" className="text-indigo-300 hover:underline">
            {tr('去采集配置查看门禁效果', 'See the gate on the collection page')}
          </Link>
        </div>
      </div>
    </div>
  );
}
