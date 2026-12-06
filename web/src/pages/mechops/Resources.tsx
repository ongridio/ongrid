import { useCallback, useEffect, useMemo, useState } from 'react';
import { Pencil, Plus, RefreshCw, Search, Trash2, Upload, X } from 'lucide-react';
import { Button, Card, Input, Label, PageHeader, PaginationFooter, SearchInput, Select, Textarea } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import {
  listResources, listResourceTypes, resourcesExportUrl, deleteResource, createResource,
  updateResource, importResources, siteTree,
  ALLOWED_PROTOCOLS, MAX_IMPORT_ROWS, PROTOCOL_LABELS, PROTOCOL_ORDER,
  RESOURCE_TYPE_LABELS, type MeResource, type ResourceType, type Site,
} from '@/api/mechops';
import { MeTable, PageEmpty, StaleBanner, StatusChip, blockState, errorText, formatTime, isConflict } from './_shared';

// Resources — 资产台账。列表为 .og-resource-table + sticky 操作列。
//
// 本页承担台账的三条写入路径：单条新增（POST）、单条修改（PATCH）、批量
// 导入（POST /resources/import）。导入是一次性搬运 73k 量级资产清单的入口
// （FR-104），所以后端只接受 JSON 行数组 —— 文件在这里解析，不上传 multipart。
// 页面根的类名约束与横向溢出的判定口径见 _shared.tsx「页面根与横向溢出」。

/** Draft keeps every field as a string; numbers are converted once on submit. */
type Draft = {
  resource_code: string;
  name: string;
  resource_type: string;
  subtype: string;
  site_id: string;
  ip: string;
  port: string;
  protocol: string;
  vendor: string;
  model: string;
  serial_no: string;
  owner_team: string;
  stake_number: string;
  props_json: string;
};

const emptyDraft = (): Draft => ({
  resource_code: '',
  name: '',
  resource_type: 'camera',
  subtype: '',
  site_id: '',
  ip: '',
  port: '',
  protocol: '',
  vendor: '',
  model: '',
  serial_no: '',
  owner_team: '',
  stake_number: '',
  props_json: '',
});

function draftFromResource(r: MeResource): Draft {
  return {
    resource_code: r.resource_code,
    name: r.name,
    resource_type: r.resource_type,
    subtype: r.subtype ?? '',
    site_id: r.site_id ? String(r.site_id) : '',
    ip: r.ip ?? '',
    port: r.port === undefined || r.port === null ? '' : String(r.port),
    protocol: r.protocol ?? '',
    vendor: r.vendor ?? '',
    model: r.model ?? '',
    serial_no: r.serial_no ?? '',
    owner_team: r.owner_team ?? '',
    stake_number: r.stake_number ?? '',
    props_json: r.props_json ?? '',
  };
}

/** FlatSite is one option of the site picker (depth is kept for the label). */
type FlatSite = { id: number; label: string };

function flattenSites(nodes: Site[], prefix = '', out: FlatSite[] = []): FlatSite[] {
  for (const node of nodes) {
    const label = prefix ? `${prefix} / ${node.name_zh}` : node.name_zh;
    out.push({ id: node.id, label: `${label} (${node.site_code})` });
    flattenSites(node.children ?? [], label, out);
  }
  return out;
}

// ---------------------------------------------------------------------------
// Import file parsing
//
// The manager endpoint is `POST /resources/import` with {"rows": [...]}
// (server/mechops/handler_resource.go importResources — a JSON body, no
// multipart). Both accepted file shapes are therefore read in the browser:
//   *.json  → an array of row objects, or {"rows": [...]}
//   *.csv   → first line is the header, one row per line
// Column names match the Resource JSON tags so a CSV can be produced straight
// from GET /resources/export or from the asset system's export.
// ---------------------------------------------------------------------------

/** IMPORT_COLUMNS is the accepted CSV header set, in export order. */
const IMPORT_COLUMNS = [
  'resource_code', 'name', 'resource_type', 'subtype', 'site_id', 'ip', 'port',
  'protocol', 'vendor', 'model', 'serial_no', 'owner_team', 'stake_number',
  'maintenance_vendor', 'credential_ref', 'props_json', 'labels_json',
] as const;

/** parseDelimited splits a CSV/TSV body honouring quoted fields and CRLF. */
function parseDelimited(text: string): string[][] {
  const rows: string[][] = [];
  let row: string[] = [];
  let field = '';
  let quoted = false;
  for (let i = 0; i < text.length; i += 1) {
    const ch = text[i];
    if (quoted) {
      if (ch === '"') {
        if (text[i + 1] === '"') { field += '"'; i += 1; } else { quoted = false; }
      } else {
        field += ch;
      }
      continue;
    }
    if (ch === '"') { quoted = true; } else if (ch === ',' || ch === '\t') { row.push(field); field = ''; } else if (ch === '\n') { row.push(field); rows.push(row); row = []; field = ''; } else if (ch !== '\r') { field += ch; }
  }
  if (field !== '' || row.length > 0) { row.push(field); rows.push(row); }
  return rows.filter((cells) => cells.some((cell) => cell.trim() !== ''));
}

/** toNumberOrUndefined keeps an empty cell out of the payload. */
function toNumberOrUndefined(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (trimmed === '') return undefined;
  const n = Number(trimmed);
  return Number.isFinite(n) ? n : undefined;
}

/** rowsFromObjects normalises decoded JSON objects into import rows. */
function rowsFromObjects(input: unknown[]): Partial<MeResource>[] {
  const out: Partial<MeResource>[] = [];
  for (const item of input) {
    if (item === null || typeof item !== 'object') continue;
    const raw = item as Record<string, unknown>;
    const row: Record<string, unknown> = {};
    for (const key of Object.keys(raw)) {
      const value = raw[key];
      if (value === null || value === undefined) continue;
      if (key === 'site_id' || key === 'port' || key === 'edge_id') {
        const n = typeof value === 'number' ? value : Number(String(value).trim());
        if (Number.isFinite(n)) row[key] = n;
        continue;
      }
      row[key] = typeof value === 'string' ? value : String(value);
    }
    out.push(row as Partial<MeResource>);
  }
  return out;
}

/**
 * parseImportText decodes a chosen file into import rows. A malformed file
 * returns an error string instead of throwing, so the panel can keep the raw
 * file name on screen and let the operator pick another file.
 */
function parseImportText(text: string, fileName: string): { rows: Partial<MeResource>[]; error: string } {
  const body = text.replace(/^\uFEFF/, '');
  if (fileName.toLowerCase().endsWith('.json') || body.trim().startsWith('[') || body.trim().startsWith('{')) {
    try {
      const decoded: unknown = JSON.parse(body);
      const list = Array.isArray(decoded)
        ? decoded
        : (decoded as { rows?: unknown }).rows;
      if (!Array.isArray(list)) return { rows: [], error: 'not-an-array' };
      return { rows: rowsFromObjects(list), error: '' };
    } catch {
      return { rows: [], error: 'bad-json' };
    }
  }
  const matrix = parseDelimited(body);
  if (matrix.length < 2) return { rows: [], error: 'empty' };
  const header = matrix[0].map((h) => h.trim().toLowerCase());
  const rows: Partial<MeResource>[] = [];
  for (const cells of matrix.slice(1)) {
    const raw: Record<string, string> = {};
    header.forEach((key, index) => {
      if (!(IMPORT_COLUMNS as readonly string[]).includes(key)) return;
      raw[key] = (cells[index] ?? '').trim();
    });
    if (!raw.resource_code && !raw.name) continue;
    const row: Record<string, unknown> = {};
    for (const [key, value] of Object.entries(raw)) {
      if (value === '') continue;
      if (key === 'site_id' || key === 'port') {
        const n = toNumberOrUndefined(value);
        if (n !== undefined) row[key] = n;
        continue;
      }
      row[key] = value;
    }
    rows.push(row as Partial<MeResource>);
  }
  if (rows.length === 0) return { rows: [], error: 'no-rows' };
  return { rows, error: '' };
}

/** ImportResultView is the per-row receipt rendered after an import. */
type ImportReceipt = { created: number; skipped: number; errors: { row: number; field: string; message: string }[] };

/** ResourceForm renders the create/edit form; both share the same fields. */
function ResourceForm({
  mode,
  draft,
  setDraft,
  typeOptions,
  siteOptions,
  error,
  busy,
  onSubmit,
  onCancel,
}: {
  mode: 'create' | 'edit';
  draft: Draft;
  setDraft: (next: Draft) => void;
  typeOptions: { value: string; label: string }[];
  siteOptions: FlatSite[];
  error: string;
  busy: boolean;
  onSubmit: () => void;
  onCancel: () => void;
}) {
  const { tr } = useI18n();
  const protocolOptions = (ALLOWED_PROTOCOLS[draft.resource_type] ?? PROTOCOL_ORDER).map((key) => {
    const pair = PROTOCOL_LABELS[key] ?? [key, key];
    return { value: key, label: tr(pair[0], pair[1]) };
  });

  return (
    <Card className="p-4">
      <div className="mb-3 flex items-center justify-between">
        <h2 className="text-sm font-medium text-zinc-300">
          {mode === 'create' ? tr('新增资产', 'New asset') : tr(`编辑资产 ${draft.resource_code}`, `Edit asset ${draft.resource_code}`)}
        </h2>
        <Button variant="ghost" size="sm" aria-label={tr('取消', 'Cancel')} onClick={onCancel}>
          <X size={14} />
        </Button>
      </div>
      <div className="grid gap-3 md:grid-cols-4">
        <div>
          <Label htmlFor="res-code">{tr('资产编号', 'resource_code')}</Label>
          <Input
            id="res-code"
            className="mt-1"
            value={draft.resource_code}
            readOnly={mode === 'edit'}
            placeholder={tr('业务唯一键，不可重复', 'Unique business key')}
            onChange={(e) => setDraft({ ...draft, resource_code: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-name">{tr('名称', 'name')}</Label>
          <Input
            id="res-name"
            className="mt-1"
            value={draft.name}
            onChange={(e) => setDraft({ ...draft, name: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-type">{tr('类型', 'resource_type')}</Label>
          <Select
            id="res-type"
            className="mt-1 w-full"
            value={draft.resource_type}
            disabled={mode === 'edit'}
            onValueChange={(v) => setDraft({
              ...draft,
              resource_type: v,
              protocol: (ALLOWED_PROTOCOLS[v] ?? PROTOCOL_ORDER).includes(draft.protocol) ? draft.protocol : '',
            })}
            options={typeOptions}
            aria-label={tr('类型', 'resource_type')}
          />
        </div>
        <div>
          <Label htmlFor="res-subtype">{tr('子类型', 'subtype')}</Label>
          <Input
            id="res-subtype"
            className="mt-1"
            value={draft.subtype}
            onChange={(e) => setDraft({ ...draft, subtype: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-site">{tr('点位', 'site')}</Label>
          {siteOptions.length > 0 ? (
            <Select
              id="res-site"
              className="mt-1 w-full"
              value={draft.site_id}
              onValueChange={(v) => setDraft({ ...draft, site_id: v })}
              options={siteOptions.map((s) => ({ value: String(s.id), label: s.label }))}
              aria-label={tr('点位', 'site')}
            />
          ) : (
            <Input
              id="res-site"
              type="number"
              min={1}
              className="mt-1"
              placeholder={tr('请填写点位 ID', 'Enter the site id')}
              value={draft.site_id}
              onChange={(e) => setDraft({ ...draft, site_id: e.target.value })}
            />
          )}
        </div>
        <div>
          <Label htmlFor="res-ip">{tr('IP', 'ip')}</Label>
          <Input
            id="res-ip"
            className="mt-1"
            value={draft.ip}
            onChange={(e) => setDraft({ ...draft, ip: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-port">{tr('端口', 'port')}</Label>
          <Input
            id="res-port"
            type="number"
            min={1}
            max={65535}
            className="mt-1"
            value={draft.port}
            onChange={(e) => setDraft({ ...draft, port: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-protocol">{tr('协议', 'protocol')}</Label>
          <Select
            id="res-protocol"
            className="mt-1 w-full"
            value={draft.protocol}
            onValueChange={(v) => setDraft({ ...draft, protocol: v })}
            options={[{ value: '', label: tr('未指定', 'Not set') }, ...protocolOptions]}
            aria-label={tr('协议', 'protocol')}
          />
        </div>
        <div>
          <Label htmlFor="res-vendor">{tr('厂商', 'vendor')}</Label>
          <Input
            id="res-vendor"
            className="mt-1"
            value={draft.vendor}
            onChange={(e) => setDraft({ ...draft, vendor: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-model">{tr('型号', 'model')}</Label>
          <Input
            id="res-model"
            className="mt-1"
            value={draft.model}
            onChange={(e) => setDraft({ ...draft, model: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-serial">{tr('序列号', 'serial_no')}</Label>
          <Input
            id="res-serial"
            className="mt-1"
            value={draft.serial_no}
            onChange={(e) => setDraft({ ...draft, serial_no: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-owner">{tr('责任班组', 'owner_team')}</Label>
          <Input
            id="res-owner"
            className="mt-1"
            value={draft.owner_team}
            onChange={(e) => setDraft({ ...draft, owner_team: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-stake">{tr('桩号', 'stake_number')}</Label>
          <Input
            id="res-stake"
            className="mt-1"
            value={draft.stake_number}
            onChange={(e) => setDraft({ ...draft, stake_number: e.target.value })}
          />
        </div>
        <div className="md:col-span-4">
          <Label htmlFor="res-props">{tr('规格 JSON（按类型 Schema 校验）', 'props_json (validated against the type schema)')}</Label>
          <Textarea
            id="res-props"
            className="mt-1"
            rows={3}
            value={draft.props_json}
            onChange={(e) => setDraft({ ...draft, props_json: e.target.value })}
          />
        </div>
      </div>
      {mode === 'edit' ? (
        <p className="mt-2 text-[11px] text-zinc-600">
          {tr(
            '资产编号与类型创建后不可修改；留空的字段不会提交（PATCH 忽略空值）。',
            'Code and type are immutable after creation; empty fields are not sent (PATCH ignores empty values).',
          )}
        </p>
      ) : (
        <p className="mt-2 text-[11px] text-zinc-600">
          {tr('路段编码与权限域由点位继承，无需填写。', 'Section code and authorization domain are inherited from the site.')}
        </p>
      )}
      {error ? <p className="mt-2 text-xs text-red-300">{error}</p> : null}
      <div className="mt-3 flex gap-2">
        <Button disabled={busy} onClick={onSubmit}>{tr('保存', 'Save')}</Button>
        <Button variant="ghost" onClick={onCancel}>{tr('取消', 'Cancel')}</Button>
      </div>
    </Card>
  );
}

// Resources — 资产台账。列表为 .og-resource-table + sticky 操作列。
export default function MeChopsResources() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<MeResource[]>([]);
  const [total, setTotal] = useState(0);
  const [types, setTypes] = useState<ResourceType[]>([]);
  const [sites, setSites] = useState<FlatSite[]>([]);
  const [page, setPage] = useState(0);
  const [pageSize] = useState(20);
  const [q, setQ] = useState('');
  const [type, setType] = useState('');
  const [status, setStatus] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<{ tone: 'ok' | 'warn'; text: string } | null>(null);
  const [busy, setBusy] = useState(false);

  const [formMode, setFormMode] = useState<'create' | 'edit' | null>(null);
  const [editId, setEditId] = useState<number | null>(null);
  const [draft, setDraft] = useState<Draft>(emptyDraft());
  const [formError, setFormError] = useState('');

  const [importOpen, setImportOpen] = useState(false);
  const [importName, setImportName] = useState('');
  const [importRows, setImportRows] = useState<Partial<MeResource>[]>([]);
  const [importError, setImportError] = useState('');
  const [importReceipt, setImportReceipt] = useState<ImportReceipt | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listResources({
        page: page + 1, page_size: pageSize, q: q || undefined,
        resource_type: type || undefined, status: status || undefined,
      });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [page, pageSize, q, type, status]);

  useEffect(() => {
    void listResourceTypes({ page_size: 50 })
      .then((r) => setTypes(r.items ?? []))
      .catch(() => setTypes([]));
  }, []);

  // 点位候选：新建/编辑表单要选点位，而 site_id 是后端必填项。取不到时表单
  // 退化为手填 ID，不让一次失败把整页变成错误态。
  useEffect(() => {
    void siteTree(false)
      .then((r) => setSites(flattenSites(r.items ?? [])))
      .catch(() => setSites([]));
  }, []);

  useEffect(() => { setPage(0); }, [q, type, status]);
  useEffect(() => { void load(); }, [load]);
  const polling = formMode === null && !importOpen;
  usePoll(load, 30000, polling);

  const typeOptions = useMemo(
    () => types.map((t) => ({ value: t.name, label: tr(t.display_name_zh, t.display_name_en) })),
    [types, tr],
  );

  // 三个筛选变量（关键字 / 类型 / 状态）任一非空即视为"已筛选"，空结果按
  // no-result 呈现，而不是谎称台账为空（那样会提示用户去新增资产）。
  const narrowed = q.trim() !== '' || type !== '' || status !== '';
  const listState = blockState({ error, rowCount: rows.length, loading, hasFilters: narrowed });

  function openCreate() {
    setFormMode('create');
    setEditId(null);
    setDraft(emptyDraft());
    setFormError('');
    setNotice(null);
  }

  function openEdit(row: MeResource) {
    setFormMode('edit');
    setEditId(row.id);
    setDraft(draftFromResource(row));
    setFormError('');
    setNotice(null);
  }

  function closeForm() {
    setFormMode(null);
    setEditId(null);
    setFormError('');
  }

  /** bodyFromDraft drops empty fields so PATCH never blanks an existing value. */
  function bodyFromDraft(d: Draft): Partial<MeResource> {
    const body: Partial<MeResource> = {};
    if (d.name.trim()) body.name = d.name.trim();
    if (d.subtype.trim()) body.subtype = d.subtype.trim();
    if (d.site_id.trim()) body.site_id = Number(d.site_id);
    if (d.ip.trim()) body.ip = d.ip.trim();
    if (d.port.trim()) body.port = Number(d.port);
    if (d.protocol.trim()) body.protocol = d.protocol.trim();
    if (d.vendor.trim()) body.vendor = d.vendor.trim();
    if (d.model.trim()) body.model = d.model.trim();
    if (d.serial_no.trim()) body.serial_no = d.serial_no.trim();
    if (d.owner_team.trim()) body.owner_team = d.owner_team.trim();
    if (d.stake_number.trim()) body.stake_number = d.stake_number.trim();
    if (d.props_json.trim()) body.props_json = d.props_json.trim();
    return body;
  }

  async function submitForm() {
    if (!draft.resource_code.trim() || !draft.name.trim() || !draft.site_id.trim()) {
      setFormError(tr('资产编号、名称、点位为必填项', 'resource_code, name and site_id are required'));
      return;
    }
    setBusy(true);
    setFormError('');
    try {
      if (formMode === 'edit' && editId !== null) {
        await updateResource(editId, bodyFromDraft(draft));
        setNotice({ tone: 'ok', text: tr('资产已保存', 'Asset saved') });
      } else {
        await createResource({
          ...bodyFromDraft(draft),
          resource_code: draft.resource_code.trim(),
          resource_type: draft.resource_type,
        });
        setNotice({ tone: 'ok', text: tr('资产已创建', 'Asset created') });
      }
      closeForm();
      await load();
    } catch (err) {
      setFormError(isConflict(err)
        ? tr('该资产编号已存在，或点位与所选资源类型冲突', 'That resource code already exists, or the site conflicts with the type')
        : errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function remove(row: MeResource) {
    if (!window.confirm(tr('确认停用并退役该资产？', 'Retire this asset?'))) return;
    try {
      await deleteResource(row.id);
      setNotice({ tone: 'ok', text: tr('资产已退役', 'Asset retired') });
      await load();
    } catch (err) {
      setNotice({ tone: 'warn', text: errorText(err) });
    }
  }

  async function onPickFile(file: File | undefined) {
    setImportReceipt(null);
    setImportError('');
    setImportRows([]);
    setImportName('');
    if (!file) return;
    setImportName(file.name);
    try {
      const text = await file.text();
      const parsed = parseImportText(text, file.name);
      if (parsed.error) {
        setImportError(parsed.error === 'bad-json'
          ? tr('JSON 解析失败，请检查文件格式', 'JSON could not be parsed; check the file')
          : parsed.error === 'not-an-array'
            ? tr('JSON 需要是行数组，或 {rows: [...]}', 'The JSON must be an array of rows or {"rows": [...]}')
            : tr('文件里没有可导入的数据行', 'The file contains no importable rows'));
        return;
      }
      setImportRows(parsed.rows);
    } catch (err) {
      setImportError(errorText(err));
    }
  }

  async function runImport() {
    if (importRows.length === 0) return;
    if (importRows.length > MAX_IMPORT_ROWS) {
      setImportError(tr(
        `单批上限 ${MAX_IMPORT_ROWS} 行，请拆分文件后重试`,
        `A batch is capped at ${MAX_IMPORT_ROWS} rows; split the file and retry`,
      ));
      return;
    }
    setBusy(true);
    setImportError('');
    try {
      const receipt = await importResources(importRows);
      setImportReceipt(receipt);
      await load();
    } catch (err) {
      setImportError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  /**
   * importFromCsv decides how a failed row is labelled: a CSV owns a header
   * line, so its file line is the data index + 1; a JSON array has no header
   * and keeps the raw index the manager reported.
   */
  const importFromCsv = importName.toLowerCase().endsWith('.csv');

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('资产台账', 'Asset ledger')}
        subtitle={tr('设备即监控对象：点位、厂商、质保、采集归属', 'Every asset is a monitored object: site, vendor, warranty, edge binding')}
        actions={
          <>
            <Button variant="ghost" onClick={() => { window.location.href = resourcesExportUrl({ resource_type: type || undefined }); }}>
              {tr('导出 CSV', 'Export CSV')}
            </Button>
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button variant="ghost" onClick={() => { setImportOpen((v) => !v); setImportReceipt(null); setImportError(''); }}>
              <Upload size={14} className="mr-1" />{tr('批量导入', 'Import')}
            </Button>
            <Button onClick={openCreate}>
              <Plus size={14} className="mr-1" />{tr('新增资产', 'New asset')}
            </Button>
          </>
        }
        extra={
          <div className="flex flex-wrap items-center gap-2">
            <SearchInput value={q} onChange={setQ} label={tr('搜索名称 / 资产编号', 'Search name or code')} />
            <Select value={type} onValueChange={setType} options={[{ value: '', label: tr('全部类型', 'All types') }, ...typeOptions]} className="w-40" aria-label={tr('类型', 'Type')} />
            <Select
              value={status}
              onValueChange={setStatus}
              options={[
                { value: '', label: tr('全部状态', 'All states') },
                { value: 'online', label: tr('在线', 'Online') },
                { value: 'degraded', label: tr('降级', 'Degraded') },
                { value: 'offline', label: tr('离线', 'Offline') },
                { value: 'unknown', label: tr('未知', 'Unknown') },
                { value: 'maintenance', label: tr('维护中', 'Maintenance') },
              ]}
              className="w-36"
              aria-label={tr('状态', 'Status')}
            />
          </div>
        }
      />

      <div className="space-y-3 px-6 py-4">
        {listState === 'ready' && error ? <StaleBanner error={error} /> : null}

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

        {formMode ? (
          <ResourceForm
            mode={formMode}
            draft={draft}
            setDraft={setDraft}
            typeOptions={typeOptions}
            siteOptions={sites}
            error={formError}
            busy={busy}
            onSubmit={() => void submitForm()}
            onCancel={closeForm}
          />
        ) : null}

        {importOpen ? (
          <Card className="p-4">
            <div className="mb-3 flex items-center justify-between">
              <h2 className="text-sm font-medium text-zinc-300">{tr('从资产系统批量导入', 'Import from the asset system')}</h2>
              <Button variant="ghost" size="sm" aria-label={tr('关闭导入面板', 'Close the import panel')} onClick={() => setImportOpen(false)}>
                <X size={14} />
              </Button>
            </div>
            <div className="grid gap-3 md:grid-cols-2">
              <div>
                <Label htmlFor="import-file">{tr('选择 CSV 或 JSON 文件', 'Choose a CSV or JSON file')}</Label>
                <input
                  id="import-file"
                  type="file"
                  accept=".csv,.json,text/csv,application/json"
                  className="og-input mt-1 w-full cursor-pointer py-1.5"
                  onChange={(e) => void onPickFile(e.target.files?.[0])}
                />
              </div>
              <div className="text-[11px] text-zinc-500">
                {tr(
                  `CSV 表头：${IMPORT_COLUMNS.join(', ')}；JSON 为行数组或 {rows:[...]}；单批上限 ${MAX_IMPORT_ROWS} 行。`,
                  `CSV header: ${IMPORT_COLUMNS.join(', ')}; JSON is a row array or {rows:[...]}; a batch is capped at ${MAX_IMPORT_ROWS} rows.`,
                )}
              </div>
            </div>
            {importName ? (
              <p className="mt-2 text-xs text-zinc-400">
                {tr(`已选择 ${importName}，解析出 ${importRows.length} 行`, `Selected ${importName}, parsed ${importRows.length} rows`)}
              </p>
            ) : null}
            {importError ? <p className="mt-2 text-xs text-red-300">{importError}</p> : null}

            {importReceipt ? (
              <div className="mt-3 space-y-2">
                <p className="text-xs text-zinc-300">
                  {tr(
                    `成功 ${importReceipt.created} 行，跳过重复 ${importReceipt.skipped} 行，失败 ${importReceipt.errors.length} 行`,
                    `${importReceipt.created} created, ${importReceipt.skipped} skipped as duplicates, ${importReceipt.errors.length} failed`,
                  )}
                </p>
                {importReceipt.errors.length > 0 ? (
                  <>
                    {/* Stacked rows, not a dense table: a 3-column table gets the
                        shared min-w-[720px] and the reason column then never fits
                        a 390px screen. Wrapping text keeps every message readable
                        at any width. */}
                    <ul className="space-y-1">
                      {importReceipt.errors.map((e, i) => (
                        <li
                          key={`${e.row}-${i}`}
                          className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5 rounded border border-red-500/20 bg-red-500/5 px-2 py-1"
                        >
                          {/* The manager numbers rows inside the submitted array
                              (resource_uc.go ImportResources: Row = i+1). A CSV
                              header owns file line 1, so only for a CSV does the
                              operator's line number sit one further down; a JSON
                              array has no header and keeps the raw index. */}
                          <span className="tabular-nums text-xs text-zinc-300">
                            {importFromCsv
                              ? tr(`第 ${e.row + 1} 行`, `Row ${e.row + 1}`)
                              : tr(`第 ${e.row} 条`, `Entry ${e.row}`)}
                          </span>
                          {/* ImportRowError.Field is a constant "row" today, so
                              rendering it only adds noise next to the line number. */}
                          {e.field && e.field !== 'row' ? (
                            <span className="font-mono text-[11px] text-zinc-500">{e.field}</span>
                          ) : null}
                          <span className="min-w-0 break-words text-xs text-red-300">{e.message}</span>
                        </li>
                      ))}
                    </ul>
                    {importFromCsv ? (
                      <p className="text-[11px] text-zinc-600">
                        {tr(
                          '行号按 CSV 原文件计算：第 1 行是表头，因此失败行的行号 = 数据序号 + 1。',
                          'Row numbers follow the CSV source file: line 1 is the header, so a failed row is its data index + 1.',
                        )}
                      </p>
                    ) : null}
                  </>
                ) : (
                  <p className="text-xs text-emerald-300">{tr('没有失败行。', 'No failed rows.')}</p>
                )}
              </div>
            ) : null}

            <div className="mt-3 flex gap-2">
              <Button disabled={busy || importRows.length === 0 || importRows.length > MAX_IMPORT_ROWS} onClick={() => void runImport()}>
                {tr('开始导入', 'Start import')}
              </Button>
              <Button variant="ghost" onClick={() => { setImportRows([]); setImportName(''); setImportError(''); setImportReceipt(null); }}>
                {tr('清空', 'Clear')}
              </Button>
            </div>
          </Card>
        ) : null}

        {listState === 'ready' ? (
          <MeTable stickyActions head={[
            tr('资产编号', 'Code'), tr('名称', 'Name'), tr('类型', 'Type'), tr('子类型', 'Subtype'),
            tr('点位', 'Site'), tr('桩号', 'Stake'), tr('状态', 'Status'), tr('最近采集', 'Last seen'),
            tr('操作', 'Actions'),
          ]}>
            {rows.map((r) => {
              const label = RESOURCE_TYPE_LABELS[r.resource_type] ?? [r.resource_type, r.resource_type];
              return (
                <tr key={r.id} className="border-b border-zinc-800/40 last:border-0">
                  <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{r.resource_code}</td>
                  <td className="max-w-[220px] truncate px-3 py-2 text-zinc-200" title={r.name}>{r.name}</td>
                  <td className="whitespace-nowrap px-3 py-2 text-zinc-300">{tr(label[0], label[1])}</td>
                  <td className="px-3 py-2 text-zinc-400">{r.subtype || '—'}</td>
                  <td className="px-3 py-2 text-zinc-400">{r.site_code}</td>
                  <td className="px-3 py-2 text-zinc-400">{r.stake_number || '—'}</td>
                  <td className="px-3 py-2"><StatusChip status={r.status} /></td>
                  <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(r.last_seen_at)}</td>
                  <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
                    <div className="flex gap-1">
                      <Button variant="ghost" size="sm" aria-label={tr('编辑资产', 'Edit asset')} onClick={() => openEdit(r)}>
                        <Pencil size={13} />
                      </Button>
                      <Button variant="ghost" size="sm" aria-label={tr('停用并退役', 'Retire')} onClick={() => void remove(r)}>
                        <Trash2 size={13} />
                      </Button>
                    </div>
                  </td>
                </tr>
              );
            })}
          </MeTable>
        ) : listState === 'loading' ? null : (
          <PageEmpty
            reason={listState}
            title={listState === 'empty' ? tr('暂无资产', 'No assets yet') : undefined}
            hint={listState === 'empty'
              ? tr('新增单条资产，或从资产系统批量导入', 'Create one asset or import a batch from the asset system')
              : listState === 'no-result' ? tr('清除筛选条件后重试', 'Clear the filters and retry') : undefined}
            action={listState === 'error' || listState === 'forbidden'
              ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              : listState === 'empty'
                ? <Button onClick={openCreate}><Plus size={14} className="mr-1" />{tr('新增资产', 'New asset')}</Button>
                : undefined}
          />
        )}

        <PaginationFooter
          page={page}
          pageSize={pageSize}
          shown={rows.length}
          total={total}
          loading={loading}
          onPageChange={setPage}
        />
        <div className="flex items-center gap-2 text-[11px] text-zinc-600">
          <Search size={12} />{tr('列表受路段域过滤，越权资源不会出现在结果中。', 'Rows are filtered by section domain; cross-section assets never appear.')}
        </div>
      </div>
    </div>
  );
}
