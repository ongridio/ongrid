import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import {
  ArrowDown, ArrowRightLeft, ArrowUp, ArrowUpDown, ChevronDown, ChevronRight, Pencil, Plus,
  RefreshCw, RotateCcw, Settings2, ShieldCheck, Upload, Wrench, X,
} from 'lucide-react';
import {
  Button, Card, Checkbox, Chip, Dialog, DialogContent, DialogTitle, Input, Label, PageHeader,
  PaginationFooter, SearchInput, Select, Tabs, TabsContent, TabsList, TabsTrigger, Textarea,
} from '@/components/ui';
import { Modal } from '@/components/Modal';
import { useSearchParams } from 'react-router-dom';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import {
  exportResourcesCsv, getResource, getResourceLifecycleImpact, getResourceOpsSummary,
  listResources, listResourceTypes,
  createResource, updateResource, importResources, siteTree, manualStatus, setResourceLifecycle,
  ALLOWED_PROTOCOLS, MAX_IMPORT_ROWS, PROTOCOL_LABELS, PROTOCOL_ORDER,
  RESOURCE_TYPE_LABELS, LIFECYCLE_LABELS, LIFECYCLE_ORDER, LIFECYCLE_TRANSITIONS,
  SUBTYPE_LABELS,
  isPendingCodeDraft,
  type LifecycleImpact, type MeResource, type ResourceOpsSummary, type ResourceType, type Site,
} from '@/api/mechops';
import { hasObjAct, MECHOPS_MANUAL_STATUS_OBJ_ACT, useMechopsPermissions } from '@/store/mechopsPermissions';
import {
  LifecycleChip, MeTable, PageEmpty, StaleBanner, StatusChip, blockState, buildTypeLabelMap, errorText,
  formatTime, isConflict, isForbidden, isInvalidArgument,
} from './_shared';
import { ResourceDetailDrawer } from './ResourceDetailDrawer';
import { LedgerQualityDialog } from './LedgerQualityDialog';
import { LedgerCompletenessDialog } from './LedgerCompletenessDialog';
import { BindCollectDialog } from './BindCollectDialog';
import { BatchQrPrintDialog } from './BatchQrPrintDialog';
import { QrPrintBlock } from './QrPrintBlock';
import { CodeRequestPanel } from './CodeRequestPanel';

// 兼容既有引用：Resources.qr.test.tsx 从 './Resources' 引入 QrPrintBlock。
export { QrPrintBlock };

// Resources — 设备台账。列表为 .og-resource-table + sticky 操作列。
//
// 本页承担台账的写入路径：单条新增（POST）、单条修改（PATCH）、批量导入
// （POST /resources/import）、生命周期迁移（PATCH /resources/{id}/lifecycle）。
// 退役不再是 DELETE 软删：六态生命周期的 retired 是终态但行仍留在台账里，
// 「停用并退役」改走生命周期迁移并强制填写原因（FR-102 / D-2）。
//
// 导出走 exportResourcesCsv（fetch 带 Authorization 取 blob）：旧的
// window.location.href 导航不带 bearer、也没有 cookie，真实点击只会得到 401。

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
  install_date: string;
  warranty_until: string;
  maintenance_vendor: string;
  manufacturer: string;
  props_json: string;
  labels_json: string;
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
  install_date: '',
  warranty_until: '',
  maintenance_vendor: '',
  manufacturer: '',
  props_json: '',
  labels_json: '',
});

function dateOnly(v?: string): string {
  return v ? v.slice(0, 10) : '';
}

/**
 * isPastDate answers "这个日期已经过去了吗" for the 质保到期 column（r44 / P2-07）.
 *
 * 只比到"日"：`warranty_until` 在库里是 DATE，但服务端按 RFC3339 序列化
 * （`2025-03-01T00:00:00+08:00`）—— 直接用 `new Date(v) < new Date()` 会把
 * "今天到期"判成已过期（因为那是今天 00:00）。边界日算**未**过期：到期当天还能用。
 */
function isPastDate(v?: string): boolean {
  const day = dateOnly(v);
  if (!day) return false;
  const today = new Date();
  const todayStr = `${today.getFullYear()}-${String(today.getMonth() + 1).padStart(2, '0')}-${String(today.getDate()).padStart(2, '0')}`;
  return day < todayStr;
}

/** toDatePayload turns a yyyy-mm-dd input value into RFC3339 for Go's time.Time. */
function toDatePayload(v: string): string {
  const t = v.trim();
  if (!t) return '';
  return t.length === 10 ? `${t}T00:00:00+08:00` : t;
}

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
    install_date: dateOnly(r.install_date),
    warranty_until: dateOnly(r.warranty_until),
    maintenance_vendor: r.maintenance_vendor ?? '',
    manufacturer: r.manufacturer ?? '',
    props_json: r.props_json ?? '',
    labels_json: r.labels_json && r.labels_json !== '{}' ? r.labels_json : '',
  };
}

/** Fields the edit form may clear explicitly (R-09 clear_fields contract). */
const CLEARABLE_TEXT_FIELDS: { key: keyof Draft; api: string }[] = [
  { key: 'subtype', api: 'subtype' },
  { key: 'ip', api: 'ip' },
  { key: 'protocol', api: 'protocol' },
  { key: 'vendor', api: 'vendor' },
  { key: 'model', api: 'model' },
  { key: 'serial_no', api: 'serial_no' },
  { key: 'owner_team', api: 'owner_team' },
  { key: 'maintenance_vendor', api: 'maintenance_vendor' },
  { key: 'manufacturer', api: 'manufacturer' },
  { key: 'stake_number', api: 'stake_number' },
  { key: 'props_json', api: 'props_json' },
  { key: 'labels_json', api: 'labels_json' },
];
const CLEARABLE_DATE_FIELDS: { key: keyof Draft; api: string; orig: (r: MeResource) => string }[] = [
  { key: 'port', api: 'port', orig: (r) => (r.port === undefined || r.port === null ? '' : String(r.port)) },
  { key: 'install_date', api: 'install_date', orig: (r) => dateOnly(r.install_date) },
  { key: 'warranty_until', api: 'warranty_until', orig: (r) => dateOnly(r.warranty_until) },
];

/** useIsNarrow drives the 390px card view without changing desktop DOM. */
function useIsNarrow(): boolean {
  const [narrow, setNarrow] = useState(false);
  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return;
    const mq = window.matchMedia('(max-width: 767px)');
    const onChange = () => setNarrow(Boolean(mq.matches));
    onChange();
    if (mq.addEventListener) mq.addEventListener('change', onChange);
    else mq.addListener?.(onChange);
    return () => {
      if (mq.removeEventListener) mq.removeEventListener('change', onChange);
      else mq.removeListener?.(onChange);
    };
  }, []);
  return narrow;
}

const MISSING_FIELD_LABELS: Record<string, [string, string]> = {
  serial_no: ['序列号', 'Serial no.'],
  owner_team: ['责任班组', 'Owner team'],
  maintenance_vendor: ['维保厂商', 'Maintenance vendor'],
  manufacturer: ['制造商', 'Manufacturer'],
  install_date: ['安装日期', 'Installed'],
  warranty_until: ['质保到期', 'Warranty until'],
  ip: ['IP', 'IP'],
  protocol: ['协议', 'Protocol'],
  vendor: ['厂商', 'Vendor'],
  model: ['型号', 'Model'],
  stake_number: ['桩号', 'Stake'],
  labels_json: ['标签', 'Labels'],
};

/** FlatSite is one option of the site picker (depth is kept for the label). */
type FlatSite = { id: number; code: string; label: string };

function flattenSites(nodes: Site[], prefix = '', out: FlatSite[] = []): FlatSite[] {
  for (const node of nodes) {
    const label = prefix ? `${prefix} / ${node.name_zh}` : node.name_zh;
    out.push({ id: node.id, code: node.site_code, label: `${label} (${node.site_code})` });
    flattenSites(node.children ?? [], label, out);
  }
  return out;
}

/** siteLabelsByCode maps every site code to its full ancestor path for the drawer. */
function siteLabelsByCode(nodes: Site[], prefix = '', out: Map<string, string> = new Map()): Map<string, string> {
  for (const node of nodes) {
    const label = prefix ? `${prefix} / ${node.name_zh}` : node.name_zh;
    out.set(node.site_code, label);
    siteLabelsByCode(node.children ?? [], label, out);
  }
  return out;
}

// ---------------------------------------------------------------------------
// 隧道筛选与分组（与后端 site_code 子树过滤同一口径）
// ---------------------------------------------------------------------------

type TunnelOption = { code: string; label: string };

const SITE_TYPE_TUNNEL = 'tunnel';

function tunnelIndexBySite(
  nodes: Site[],
  owner: TunnelOption | null = null,
  prefix = '',
  out: Map<string, TunnelOption> = new Map(),
): Map<string, TunnelOption> {
  for (const node of nodes) {
    const path = prefix ? `${prefix} / ${node.name_zh}` : node.name_zh;
    const current: TunnelOption | null = node.site_type === SITE_TYPE_TUNNEL
      ? { code: node.site_code, label: path }
      : owner;
    if (current) out.set(node.site_code, current);
    tunnelIndexBySite(node.children ?? [], current, path, out);
  }
  return out;
}

function parseSubtypeDefs(raw?: string): string[] {
  if (!raw) return [];
  try {
    const decoded: unknown = JSON.parse(raw);
    if (!Array.isArray(decoded)) return [];
    return decoded.filter((v): v is string => typeof v === 'string' && v.trim() !== '');
  } catch {
    return [];
  }
}

// ---------------------------------------------------------------------------
// Import file parsing
//
// 列集合与 GET /resources/export 的表头一致（service.ResourceExportHeader）：
// 一份导出的 CSV 可以直接改完再导回来。site_code 由后端解析为 site_id（不再
// 要求用户手填内部数字 ID），日期列接受 yyyy-mm-dd 并归一为 RFC3339。
// ---------------------------------------------------------------------------

/** IMPORT_COLUMNS is the accepted CSV header set, in export order. */
const IMPORT_COLUMNS = [
  'resource_code', 'name', 'resource_type', 'subtype', 'site_code', 'site_id', 'ip', 'port',
  'protocol', 'vendor', 'model', 'serial_no', 'owner_team', 'stake_number',
  'maintenance_vendor', 'manufacturer', 'install_date', 'warranty_until', 'lifecycle_state',
  'credential_ref', 'props_json', 'labels_json',
] as const;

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

function toNumberOrUndefined(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (trimmed === '') return undefined;
  const n = Number(trimmed);
  return Number.isFinite(n) ? n : undefined;
}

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
      if (key === 'install_date' || key === 'warranty_until') {
        const s = String(value).trim();
        if (s) row[key] = toDatePayload(s);
        continue;
      }
      row[key] = typeof value === 'string' ? value : String(value);
    }
    out.push(row as Partial<MeResource>);
  }
  return out;
}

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
      if (key === 'install_date' || key === 'warranty_until') {
        row[key] = toDatePayload(value);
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

// ---------------------------------------------------------------------------
// 列定义与列设置（D-3：必需列默认可见，其余进详情 / 列设置）
// ---------------------------------------------------------------------------

type ColumnKey = 'code' | 'name' | 'type' | 'status' | 'lifecycle' | 'ip' | 'site' | 'subtype' | 'stake' | 'lastSeen' | 'vendor' | 'warranty';
type SortField = 'resource_code' | 'name' | 'status' | 'last_seen_at';

type ColumnDef = { key: ColumnKey; zh: string; en: string; sortable?: SortField };

const COLUMN_DEFS: ColumnDef[] = [
  { key: 'code', zh: '资产编号', en: 'Code', sortable: 'resource_code' },
  { key: 'name', zh: '名称', en: 'Name', sortable: 'name' },
  { key: 'type', zh: '类型', en: 'Type' },
  { key: 'status', zh: '状态', en: 'Status', sortable: 'status' },
  { key: 'lifecycle', zh: '生命周期', en: 'Lifecycle' },
  { key: 'ip', zh: 'IP', en: 'IP' },
  { key: 'site', zh: '点位', en: 'Site' },
  { key: 'subtype', zh: '子类型', en: 'Subtype' },
  { key: 'stake', zh: '桩号', en: 'Stake' },
  { key: 'lastSeen', zh: '最近采集', en: 'Last seen', sortable: 'last_seen_at' },
  // r44 / P2-07：「设备即监控对象：点位、厂商、质保、采集归属」这句副标题承诺了
  // 厂商与质保，但台账此前无处可看（只能逐台点开抽屉）。两列**默认关**（进列设置），
  // 因为 1440 下的列预算已经排满（R-4：只能是"可选列"，不能是默认列）。
  { key: 'vendor', zh: '厂商', en: 'Vendor' },
  { key: 'warranty', zh: '质保到期', en: 'Warranty until' },
];

// 默认可见：首屏必须能同时看到「是哪台、通不通、处在哪个生命周期、IP 是多少」，
// 且 1440 下不出现横向滚动挤压状态列（r40 的 10 列在 1440 下 1375px > 1158px）。
const DEFAULT_COLUMNS: ColumnKey[] = ['code', 'name', 'type', 'status', 'lifecycle', 'ip', 'site'];
const COLUMN_STORAGE_KEY = 'ongrid-mechops-ledger-columns';

function loadVisibleColumns(): ColumnKey[] {
  try {
    const raw = localStorage.getItem(COLUMN_STORAGE_KEY);
    if (!raw) return DEFAULT_COLUMNS;
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return DEFAULT_COLUMNS;
    const valid = parsed.filter((k): k is ColumnKey => COLUMN_DEFS.some((c) => c.key === k));
    return valid.length > 0 ? valid : DEFAULT_COLUMNS;
  } catch {
    return DEFAULT_COLUMNS;
  }
}

// ---------------------------------------------------------------------------
// 人工置态（PATCH /status/manual）
// ---------------------------------------------------------------------------

const STATUS_MAINTENANCE = 'maintenance';
const STATUS_UNKNOWN = 'unknown';

type Translator = (zh: string, en: string) => string;

function manualStatusErrorText(err: unknown, tr: Translator): string {
  if (isForbidden(err)) {
    return tr(
      '当前账号没有人工置态权限（mechops:status:manual），请联系管理员授予',
      'This account has no manual-status grant (mechops:status:manual); ask an administrator',
    );
  }
  if (isInvalidArgument(err)) {
    return errorText(err);
  }
  if (isConflict(err)) {
    return tr(
      '该资产的状态刚被其他人改写（版本冲突），请刷新后重试',
      'The status was just changed by someone else (version conflict); refresh and retry',
    );
  }
  return errorText(err);
}

/**
 * ManualStatusPanel is the inline form for 标记维护 / 解除维护. It scrolls
 * itself into view on mount: opened from a row near the bottom of the page,
 * an inline panel at the top of the list was previously off-screen.
 */
function ManualStatusPanel({
  row,
  releasing,
  reason,
  setReason,
  error,
  busy,
  onSubmit,
  onCancel,
}: {
  row: MeResource;
  releasing: boolean;
  reason: string;
  setReason: (next: string) => void;
  error: string;
  busy: boolean;
  onSubmit: () => void;
  onCancel: () => void;
}) {
  const { tr } = useI18n();
  const rootRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (typeof rootRef.current?.scrollIntoView === 'function') {
      rootRef.current.scrollIntoView({ block: 'nearest' });
    }
  }, []);
  return (
    <div ref={rootRef}>
      <Card className="p-4">
        <div className="mb-3 flex items-center justify-between">
          <h2 className="text-sm font-medium text-zinc-300">
            {releasing
              ? tr(`解除维护 ${row.resource_code}`, `End maintenance for ${row.resource_code}`)
              : tr(`标记维护 ${row.resource_code}`, `Mark ${row.resource_code} under maintenance`)}
          </h2>
          <Button variant="ghost" size="sm" aria-label={tr('关闭置态面板', 'Close the status panel')} onClick={onCancel}>
            <X size={14} />
          </Button>
        </div>
        <p className="mb-3 max-w-3xl text-[11px] text-zinc-500">
          {releasing
            ? tr(
              '解除后状态先置为「未知」，由采集重新判定：下一轮采集成功转为「在线」（受状态去抖窗口约束，可能先短暂显示「降级」），失败则按连续失败次数转为「降级」或「离线」。',
              'The status becomes 「Unknown」 and collection judges it again: the next successful sample turns it Online (the debounce window may hold it at Degraded briefly); failed rounds move it to Degraded or Offline by consecutive-failure count.',
            )
            : tr(
              '维护中会冻结该资产的状态：采集仍在跑，但不再改写状态、不再产生「采集异常」告警，可用率统计也不把它算进分母。没有自动过期，需要在这里人工「解除维护」才会恢复自动判定。',
              'Maintenance freezes the state: collection keeps running but no longer rewrites it, no collection-degraded alert is raised, and availability excludes it from the denominator. It never expires on its own — end it here to hand judgement back to collection.',
            )}
        </p>
        <Label htmlFor="manual-status-reason">{tr('操作理由（必填）', 'Reason (required)')}</Label>
        <Textarea
          id="manual-status-reason"
          className="mt-1 max-w-3xl"
          rows={2}
          placeholder={tr(
            '例如：K12+300 情报板更换电源模块，预计 2 小时',
            'e.g. replacing the PSU of the K12+300 VMS, about 2 hours',
          )}
          value={reason}
          onChange={(e) => setReason(e.target.value)}
        />
        <p className="mt-1 text-[11px] text-zinc-600">
          {tr(
            '理由会写入该资产的状态历史与审计日志，事后可追溯；后端不接受空理由。',
            'The reason goes into the status history and the audit log; the backend rejects an empty one.',
          )}
        </p>
        {error ? <p className="mt-2 text-xs text-red-300">{error}</p> : null}
        <div className="mt-3 flex gap-2">
          <Button disabled={busy} onClick={onSubmit}>
            {releasing
              ? tr('确认解除维护', 'End maintenance')
              : tr('确认标记维护', 'Mark under maintenance')}
          </Button>
          <Button variant="ghost" onClick={onCancel}>{tr('取消', 'Cancel')}</Button>
        </div>
      </Card>
    </div>
  );
}

// ---------------------------------------------------------------------------
// 生命周期迁移（PATCH /resources/{id}/lifecycle，FR-102）
//
// 只列当前状态允许的下一步（LIFECYCLE_TRANSITIONS 镜像后端迁移表）；退役是
// 不可逆终态，必须填写原因。提交后行仍留在台账里显示「已退役」，不再走
// DELETE 软删（软删会让退役资产从台账消失且没有理由留痕）。
// ---------------------------------------------------------------------------

function LifecyclePanel({
  row,
  onDone,
  onCancel,
}: {
  row: MeResource;
  onDone: (message: string) => void;
  onCancel: () => void;
}) {
  const { tr } = useI18n();
  const current = row.lifecycle_state || 'in_service';
  // FR-109 R-109-4：未审批赋码的草稿资源不得进入在役。
  //
  // 在菜单里就把 in_service 摘掉并写明原因，而不是让人选了再吃 409 ——
  // 后台仍然会拒（409 mechops.code_not_approved），这里是提前说清"为什么"。
  // planning → purchased 仍然给：草稿可以先采购、先装机，只是不能投运。
  const pendingCode = isPendingCodeDraft(row);
  const options = (LIFECYCLE_TRANSITIONS[current] ?? []).filter((next) => !(pendingCode && next === 'in_service'));
  const [next, setNext] = useState(options[0] ?? '');
  const [reason, setReason] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [impact, setImpact] = useState<LifecycleImpact | null>(null);
  const [impactLoading, setImpactLoading] = useState(false);
  const rootRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (typeof rootRef.current?.scrollIntoView === 'function') {
      rootRef.current.scrollIntoView({ block: 'nearest' });
    }
  }, []);

  // R-05: preview what retiring will stop / detach before the operator commits.
  useEffect(() => {
    if (next !== 'retired') {
      setImpact(null);
      return;
    }
    let alive = true;
    setImpactLoading(true);
    getResourceLifecycleImpact(row.id)
      .then((res) => { if (alive) setImpact(res); })
      .catch(() => { if (alive) setImpact(null); })
      .finally(() => { if (alive) setImpactLoading(false); });
    return () => { alive = false; };
  }, [row.id, next]);

  async function submit() {
    if (!next) return;
    if (next === 'retired' && !reason.trim()) {
      setError(tr('退役必须填写原因：没有理由的退役事后无法追溯', 'A reason is required to retire: an unexplained retirement cannot be traced'));
      return;
    }
    setBusy(true);
    setError('');
    try {
      const out = await setResourceLifecycle(row.id, { lifecycle_state: next, reason: reason.trim() });
      const toPair = LIFECYCLE_LABELS[out.to] ?? [out.to, out.to];
      const fromPair = LIFECYCLE_LABELS[out.from] ?? [out.from, out.from];
      const extra: string[] = [];
      if (out.disabled_targets) extra.push(tr(`已停用 ${out.disabled_targets} 个采集目标`, `${out.disabled_targets} collect target(s) stopped`));
      if (out.detached_fas?.length) extra.push(tr(`已移出功能体：${out.detached_fas.join('、')}`, `Detached from FA: ${out.detached_fas.join(', ')}`));
      if (out.warnings?.length) extra.push(out.warnings.join('；'));
      const base = tr(
        `已将 ${row.resource_code} 的生命周期从「${fromPair[0]}」改为「${toPair[0]}」`,
        `Lifecycle of ${row.resource_code} changed from ${fromPair[1]} to ${toPair[1]}`,
      );
      onDone(extra.length > 0 ? `${base}；${extra.join('；')}` : base);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  const currentPair = LIFECYCLE_LABELS[current] ?? [current, current];

  return (
    <div ref={rootRef}>
      <Card className="p-4">
        <div className="mb-3 flex items-center justify-between">
          <h2 className="text-sm font-medium text-zinc-300">
            {tr(`生命周期 · ${row.resource_code}`, `Lifecycle · ${row.resource_code}`)}
          </h2>
          <Button variant="ghost" size="sm" aria-label={tr('关闭生命周期面板', 'Close lifecycle panel')} onClick={onCancel}>
            <X size={14} />
          </Button>
        </div>
        <p className="mb-3 max-w-3xl text-[11px] text-zinc-500">
          {tr(
            '生命周期回答「这台设备处在采购到退役的哪一步」，与运行状态（在线/离线）是两个维度。只允许按状态机向后迁移；退役是终态，退役后资产仍保留在台账中可查，但退出可用率分母。',
            'Lifecycle answers "where is this asset between purchase and retirement" — a different axis from runtime status. Only forward transitions of the state machine are allowed; retired is terminal, the asset stays in the ledger but leaves the availability denominator.',
          )}
        </p>
        <div className="mb-3 flex items-center gap-2 text-xs text-zinc-400">
          <span>{tr('当前生命周期', 'Current lifecycle')}：</span>
          <LifecycleChip state={current} />
          <span className="text-zinc-500">（{tr(currentPair[0], currentPair[1])}）</span>
        </div>
        {pendingCode ? (
          <div className="mb-3 max-w-3xl rounded border border-amber-500/30 bg-amber-500/5 px-3 py-2 text-[11px] text-amber-200">
            {tr('未审批赋码的草稿资源：不得进入在役（in_service）、不可启用采集、不可贴标打印。可以继续采购 / 装机，投运要等编码申请审批通过。',
              'A draft pending code approval cannot enter service, collect or print a label; it can still be purchased and installed.')}
          </div>
        ) : null}
        {options.length === 0 ? (
          <p className="mb-3 text-xs text-zinc-400">
            {tr('该资产已处于退役终态，生命周期不可再迁移。', 'This asset is retired — the terminal state cannot move any further.')}
          </p>
        ) : (
          <>
            <Label htmlFor="lifecycle-next">{tr('目标生命周期', 'Target lifecycle')}</Label>
            <Select
              id="lifecycle-next"
              className="mt-1 w-64"
              value={next}
              onValueChange={setNext}
              options={options.map((key) => {
                const pair = LIFECYCLE_LABELS[key] ?? [key, key];
                return { value: key, label: tr(pair[0], pair[1]) };
              })}
              aria-label={tr('目标生命周期', 'Target lifecycle')}
            />
            <Label htmlFor="lifecycle-reason" className="mt-3 block">
              {tr('变更原因', 'Reason')}{next === 'retired' ? tr('（退役必填）', ' (required to retire)') : tr('（选填）', ' (optional)')}
            </Label>
            <Textarea
              id="lifecycle-reason"
              className="mt-1 max-w-3xl"
              rows={2}
              placeholder={next === 'retired'
                ? tr('例如：已拆除报废，资产编号由新设备替换', 'e.g. removed and scrapped, replaced by a new asset')
                : tr('例如：年度检修窗口 2 小时', 'e.g. 2-hour scheduled maintenance window')}
              value={reason}
              onChange={(e) => setReason(e.target.value)}
            />
            {next === 'retired' ? (
              <div className="mt-3 max-w-3xl rounded border border-amber-500/30 bg-amber-500/5 px-3 py-2 text-[11px] text-amber-200">
                <div className="font-medium">{tr('退役影响预检（R-05）', 'Retire impact preview')}</div>
                {impactLoading ? (
                  <p className="mt-1 text-amber-200/70">{tr('检查关联引用…', 'Checking references…')}</p>
                ) : impact ? (
                  <ul className="mt-1 space-y-0.5">
                    <li>
                      · {tr(
                        `采集目标：${impact.collect_targets.length} 个启用中，将自动停用`,
                        `Collect targets: ${impact.collect_targets.length} enabled, will be stopped`,
                      )}
                    </li>
                    <li>
                      · {tr(`功能体：${impact.fas.length} 个`, `Functional assets: ${impact.fas.length}`)}
                      {impact.fas.length > 0 ? ` — ${impact.fas.map((f) => `${f.fa_code}（${
                        f.will_detach
                          ? tr('将自动移出', 'will detach')
                          : tr(`成员 ${f.member_count}/下限 ${f.min_required}，低于下限，需手工处理`, `members ${f.member_count}/${f.min_required}, below floor`)
                      }）`).join('；')}` : ''}
                    </li>
                    <li>
                      · {tr(
                        `在途工单：${impact.open_orders} 张；未关闭告警：${impact.open_alerts} 条（不阻断退役，但需跟进）`,
                        `Open orders: ${impact.open_orders}; open alerts: ${impact.open_alerts} (not blocking, follow up)`,
                      )}
                    </li>
                  </ul>
                ) : (
                  <p className="mt-1 text-amber-200/70">{tr('影响预检暂不可用（不影响提交）', 'Impact preview unavailable (does not block submit)')}</p>
                )}
              </div>
            ) : null}
            {error ? <p className="mt-2 text-xs text-red-300">{error}</p> : null}
            <div className="mt-3 flex gap-2">
              <Button disabled={busy} onClick={() => void submit()}>
                {busy ? tr('提交中…', 'Submitting…') : tr('确认变更', 'Apply change')}
              </Button>
              <Button variant="ghost" onClick={onCancel}>{tr('取消', 'Cancel')}</Button>
            </div>
          </>
        )}
        {options.length === 0 && error ? <p className="mt-2 text-xs text-red-300">{error}</p> : null}
        {options.length === 0 ? (
          <div className="mt-2">
            <Button variant="ghost" onClick={onCancel}>{tr('关闭', 'Close')}</Button>
          </div>
        ) : null}
      </Card>
    </div>
  );
}

/** ResourceForm renders the **body** of the create/edit form; both modes share
 * the same fields. 外壳（标题 / 滚动区 / footer 按钮）由 `Modal` 提供 —— r44
 * 起它不再是自己那张 Card（见调用点）。 */
type FormFieldErrors = Partial<Record<'resource_code' | 'name' | 'site_id', string>>;

function ResourceForm({
  mode,
  draft,
  setDraft,
  typeOptions,
  subtypeOptions,
  siteOptions,
  error,
  fieldErrors,
}: {
  mode: 'create' | 'edit';
  draft: Draft;
  setDraft: (next: Draft) => void;
  typeOptions: { value: string; label: string }[];
  subtypeOptions: { value: string; label: string }[];
  siteOptions: FlatSite[];
  error: string;
  fieldErrors: FormFieldErrors;
}) {
  const { tr } = useI18n();
  const protocolOptions = (ALLOWED_PROTOCOLS[draft.resource_type] ?? PROTOCOL_ORDER).map((key) => {
    const pair = PROTOCOL_LABELS[key] ?? [key, key];
    return { value: key, label: tr(pair[0], pair[1]) };
  });

  // r44 / UI-01 / UI-02：表单不再自渲染 Card 与标题行（外壳交给 `Modal`：
  // 标题 / 可滚动正文 / 固定 footer 三段式由弹窗保证，19 字段在 1440×900 下
  // 不会把保存按钮顶出首屏）。**字段、id、payload 全部不变** —— draft /
  // bodyFromDraft / clearedFieldsFor 一行未改（R-3 的回归面就靠这一条）。
  return (
    <>
      <div className="grid gap-3 md:grid-cols-4">
        <div>
          <Label htmlFor="res-code">{tr('资产编号', 'resource_code')}<span aria-hidden="true" className="ml-0.5 text-red-400">*</span></Label>
          <Input
            id="res-code"
            className="mt-1"
            required
            aria-required="true"
            aria-invalid={fieldErrors.resource_code ? true : undefined}
            aria-describedby={fieldErrors.resource_code ? 'res-code-err' : undefined}
            value={draft.resource_code}
            readOnly={mode === 'edit'}
            placeholder={tr('业务唯一键，不可重复', 'Unique business key')}
            onChange={(e) => setDraft({ ...draft, resource_code: e.target.value })}
          />
          {fieldErrors.resource_code ? (
            <p id="res-code-err" className="mt-1 text-[11px] text-red-300">{fieldErrors.resource_code}</p>
          ) : null}
        </div>
        <div>
          <Label htmlFor="res-name">{tr('名称', 'name')}<span aria-hidden="true" className="ml-0.5 text-red-400">*</span></Label>
          <Input
            id="res-name"
            className="mt-1"
            required
            aria-required="true"
            aria-invalid={fieldErrors.name ? true : undefined}
            aria-describedby={fieldErrors.name ? 'res-name-err' : undefined}
            value={draft.name}
            onChange={(e) => setDraft({ ...draft, name: e.target.value })}
          />
          {fieldErrors.name ? (
            <p id="res-name-err" className="mt-1 text-[11px] text-red-300">{fieldErrors.name}</p>
          ) : null}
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
              subtype: '',
              protocol: (ALLOWED_PROTOCOLS[v] ?? PROTOCOL_ORDER).includes(draft.protocol) ? draft.protocol : '',
            })}
            options={typeOptions}
            aria-label={tr('类型', 'resource_type')}
          />
        </div>
        <div>
          <Label htmlFor="res-subtype">{tr('子类型', 'subtype')}</Label>
          {subtypeOptions.length > 0 ? (
            <Select
              id="res-subtype"
              className="mt-1 w-full"
              value={draft.subtype}
              onValueChange={(v) => setDraft({ ...draft, subtype: v })}
              options={[{ value: '', label: tr('未指定', 'Not set') }, ...subtypeOptions]}
              aria-label={tr('子类型', 'subtype')}
            />
          ) : (
            <Input
              id="res-subtype"
              className="mt-1"
              value={draft.subtype}
              onChange={(e) => setDraft({ ...draft, subtype: e.target.value })}
            />
          )}
        </div>
        <div>
          <Label htmlFor="res-site">{tr('点位', 'site')}<span aria-hidden="true" className="ml-0.5 text-red-400">*</span></Label>
          {siteOptions.length > 0 ? (
            <Select
              id="res-site"
              className="mt-1 w-full"
              value={draft.site_id}
              required
              aria-invalid={fieldErrors.site_id ? true : undefined}
              aria-describedby={fieldErrors.site_id ? 'res-site-err' : undefined}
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
              required
              aria-required="true"
              aria-invalid={fieldErrors.site_id ? true : undefined}
              aria-describedby={fieldErrors.site_id ? 'res-site-err' : undefined}
              placeholder={tr('请填写点位 ID', 'Enter the site id')}
              value={draft.site_id}
              onChange={(e) => setDraft({ ...draft, site_id: e.target.value })}
            />
          )}
          {fieldErrors.site_id ? (
            <p id="res-site-err" className="mt-1 text-[11px] text-red-300">{fieldErrors.site_id}</p>
          ) : null}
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
        <div>
          <Label htmlFor="res-install">{tr('安装日期', 'install_date')}</Label>
          <Input
            id="res-install"
            type="date"
            className="mt-1"
            value={draft.install_date}
            onChange={(e) => setDraft({ ...draft, install_date: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-warranty">{tr('质保到期', 'warranty_until')}</Label>
          <Input
            id="res-warranty"
            type="date"
            className="mt-1"
            value={draft.warranty_until}
            onChange={(e) => setDraft({ ...draft, warranty_until: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-mvendor">{tr('维保厂商', 'maintenance_vendor')}</Label>
          <Input
            id="res-mvendor"
            className="mt-1"
            value={draft.maintenance_vendor}
            onChange={(e) => setDraft({ ...draft, maintenance_vendor: e.target.value })}
          />
        </div>
        <div>
          <Label htmlFor="res-manufacturer">{tr('制造商', 'manufacturer')}</Label>
          <Input
            id="res-manufacturer"
            className="mt-1"
            value={draft.manufacturer}
            onChange={(e) => setDraft({ ...draft, manufacturer: e.target.value })}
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
        <div className="md:col-span-4">
          <Label htmlFor="res-labels">{tr('标签 JSON（labels_json，可选）', 'Labels JSON (labels_json, optional)')}</Label>
          <Textarea
            id="res-labels"
            className="mt-1"
            rows={2}
            placeholder='{"vendor":"hw"}'
            value={draft.labels_json}
            onChange={(e) => setDraft({ ...draft, labels_json: e.target.value })}
          />
        </div>
      </div>
      {mode === 'edit' ? (
        <p className="mt-2 text-[11px] text-zinc-600">
          {tr(
            '资产编号与类型创建后不可修改；把已填字段清空后保存会显式清空该字段（clear_fields）；未改动的空字段保持原值。',
            'Code and type are immutable after creation; emptying a previously filled field clears it explicitly (clear_fields); untouched empty fields keep their value.',
          )}
        </p>
      ) : (
        <p className="mt-2 text-[11px] text-zinc-600">
          {tr('路段编码与权限域由点位继承，无需填写。', 'Section code and authorization domain are inherited from the site.')}
        </p>
      )}
      {error ? <p className="mt-2 text-xs text-red-300">{error}</p> : null}
    </>
  );
}

// Resources — 设备台账。
export default function MeChopsResources() {
  const { tr } = useI18n();
  const [rows, setRows] = useState<MeResource[]>([]);
  const [total, setTotal] = useState(0);
  const [types, setTypes] = useState<ResourceType[]>([]);
  const [tree, setTree] = useState<Site[]>([]);
  const [page, setPage] = useState(0);
  const [pageSize, setPageSize] = useState(20);
  const [q, setQ] = useState('');
  const [type, setType] = useState('');
  const [status, setStatus] = useState('');
  const [subtype, setSubtype] = useState('');
  const [siteCode, setSiteCode] = useState('');
  const [lifecycle, setLifecycle] = useState('');
  const [sortBy, setSortBy] = useState<'' | SortField>('');
  const [order, setOrder] = useState<'asc' | 'desc'>('asc');
  const [visibleCols, setVisibleCols] = useState<ColumnKey[]>(loadVisibleColumns);
  const [columnDialogOpen, setColumnDialogOpen] = useState(false);
  const [groupBy, setGroupBy] = useState<'none' | 'tunnel'>('none');
  const [collapsedTunnels, setCollapsedTunnels] = useState<Record<string, boolean>>({});
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<{ tone: 'ok' | 'warn'; text: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const [exporting, setExporting] = useState(false);

  const [formMode, setFormMode] = useState<'create' | 'edit' | null>(null);
  const [editId, setEditId] = useState<number | null>(null);
  const [draft, setDraft] = useState<Draft>(emptyDraft());
  const [formError, setFormError] = useState('');
  // r44 / UI-01：三必填字段的**字段级**错误（空提交时三个一起亮，且焦点落到
  // 第一个上）。`formError` 保留（底部一行红字，文案不变）。
  const [fieldErrors, setFieldErrors] = useState<FormFieldErrors>({});
  // 模态框关闭后把焦点还给「新增资产」按钮（UI-02④：键盘用户不该被扔回页首）。
  const newBtnRef = useRef<HTMLButtonElement | null>(null);

  const [importOpen, setImportOpen] = useState(false);
  const [importName, setImportName] = useState('');
  const [importRows, setImportRows] = useState<Partial<MeResource>[]>([]);
  const [importError, setImportError] = useState('');
  const [importReceipt, setImportReceipt] = useState<ImportReceipt | null>(null);

  // 人工置态面板
  const [statusTarget, setStatusTarget] = useState<MeResource | null>(null);
  const [statusReason, setStatusReason] = useState('');
  const [statusError, setStatusError] = useState('');
  const [statusBusy, setStatusBusy] = useState(false);

  // 生命周期面板（FR-102）
  const [lifecycleTarget, setLifecycleTarget] = useState<MeResource | null>(null);

  // 详情抽屉（时间线 / 变更记录 / 资产信息）
  const [detailTarget, setDetailTarget] = useState<MeResource | null>(null);

  // 台账质量抽检（FR-107 内嵌入口）
  const [qualityOpen, setQualityOpen] = useState(false);

  // v1.1 operational filters (R-06)
  const [collectStateFilter, setCollectStateFilter] = useState('');
  const [inFaFilter, setInFaFilter] = useState<'' | 'in' | 'out'>('');
  const [openOrderFilter, setOpenOrderFilter] = useState(false);
  const [openAlertFilter, setOpenAlertFilter] = useState(false);
  const [warrantyExpiredFilter, setWarrantyExpiredFilter] = useState(false);
  const [missingField, setMissingField] = useState('');
  const [completenessOpen, setCompletenessOpen] = useState(false);
  // r44 / P1-02 / D-7：健康条的**一次**聚合（取代此前并发发出的 3 个
  // `page_size=1` 请求 —— 那 3 个请求天然不同时点，r43 上出现过"健康条 24、
  // 直接查 API 是 21"）。`null` = 没取到（端口未装配 / 网络错）→ 整块不渲染，
  // **不显示 0**：一份写着 0 的纳采数字比一个空条更误导。
  const [opsSummary, setOpsSummary] = useState<ResourceOpsSummary | null>(null);
  const [bindTarget, setBindTarget] = useState<MeResource | null>(null);
  const [createdResource, setCreatedResource] = useState<MeResource | null>(null);
  const [editOriginal, setEditOriginal] = useState<MeResource | null>(null);
  // R-10: batch QR print selection mode (off by default so the default table
  // keeps its exact column set / cell indexes).
  // FR-109：页签。默认「设备台账」（既有用例一条断言都没动）。
  const [tab, setTab] = useState<'ledger' | 'code'>('ledger');
  const [batchMode, setBatchMode] = useState(false);
  const [selectedIds, setSelectedIds] = useState<number[]>([]);
  const [batchPrintOpen, setBatchPrintOpen] = useState(false);
  const [searchParams, setSearchParams] = useSearchParams();
  const resourceParam = searchParams.get('resource');
  const narrow = useIsNarrow();

  const { view: mechopsPermissions } = useMechopsPermissions();
  const canSetManualStatus = hasObjAct(mechopsPermissions, MECHOPS_MANUAL_STATUS_OBJ_ACT);
  const canWrite = hasObjAct(mechopsPermissions, 'mechops:resources:write');
  const canExport = hasObjAct(mechopsPermissions, 'mechops:resources:export');
  const canLedgerWrite = hasObjAct(mechopsPermissions, 'mechops:ledger:write');
  const canBindCollect = hasObjAct(mechopsPermissions, 'mechops:collect:write');
  /** 只读视图：权限已加载且没有写键 —— 隐藏写按钮并给出说明。 */
  const readOnly = mechopsPermissions !== null && !canWrite;
  /** 操作列只给真正能做点什么的角色；V 只有 list 键，整列收起。 */
  const showActions = canWrite || canSetManualStatus;

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listResources({
        page: page + 1, page_size: pageSize, q: q.trim() || undefined,
        resource_type: type || undefined, status: status || undefined,
        subtype: subtype || undefined, site_code: siteCode || undefined,
        lifecycle_state: lifecycle || undefined,
        collect_state: collectStateFilter || undefined,
        in_fa: inFaFilter === 'in' ? 1 : inFaFilter === 'out' ? 0 : undefined,
        has_open_order: openOrderFilter ? 1 : undefined,
        has_open_alert: openAlertFilter ? 1 : undefined,
        warranty_expired: warrantyExpiredFilter ? 1 : undefined,
        missing: missingField || undefined,
        sort_by: sortBy || undefined, order: sortBy ? order : undefined,
      });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [page, pageSize, q, type, status, subtype, siteCode, lifecycle, sortBy, order,
    collectStateFilter, inFaFilter, openOrderFilter, openAlertFilter, warrantyExpiredFilter, missingField]);

  // r44 / P1-02：健康条 + 六个 chip 的计数都来自这**一个**请求（同一次快照，
  // 所以四段算式 `采集中 + 采集失败 + 已停用 + 未纳采 + 退役 = 总数` 恒成立）。
  const loadOpsSummary = useCallback(async () => {
    try {
      setOpsSummary(await getResourceOpsSummary());
    } catch {
      /* advisory strip: 端口未装配（501）或瞬时失败 → 不渲染健康条与计数 */
      setOpsSummary(null);
    }
  }, []);

  useEffect(() => { void loadOpsSummary(); }, [loadOpsSummary]);

  // R-03: /mechops/resources?resource=ID opens the detail drawer directly (used
  // by FA members, alerts, orders and the ledger's own drawer cards).
  useEffect(() => {
    if (!resourceParam) return;
    const id = Number(resourceParam);
    if (!Number.isFinite(id) || id <= 0) return;
    let alive = true;
    void getResource(id)
      .then((r) => { if (alive) setDetailTarget(r); })
      .catch(() => { /* invalid or invisible id: leave the list as-is */ });
    return () => { alive = false; };
  }, [resourceParam]);

  function closeDetailDrawer() {
    setDetailTarget(null);
    if (resourceParam) {
      const next = new URLSearchParams(searchParams);
      next.delete('resource');
      setSearchParams(next, { replace: true });
    }
  }

  useEffect(() => {
    void listResourceTypes({ page_size: 50 })
      .then((r) => setTypes(r.items ?? []))
      .catch(() => setTypes([]));
  }, []);

  useEffect(() => {
    // r44 / P2-04：`include_counts=1` —— 点位下拉要显示"这个点位有几台设备"
    // 并把 0 台的选项置灰（否则 105 个点位里绝大多数点进去都是空表）。
    void siteTree(true)
      .then((r) => setTree(r.items ?? []))
      .catch(() => setTree([]));
  }, []);

  useEffect(() => {
    try { localStorage.setItem(COLUMN_STORAGE_KEY, JSON.stringify(visibleCols)); } catch { /* ignore */ }
  }, [visibleCols]);

  const sites = useMemo(() => flattenSites(tree), [tree]);
  const siteLabels = useMemo(() => siteLabelsByCode(tree), [tree]);
  const tunnelOfSite = useMemo(() => tunnelIndexBySite(tree), [tree]);

  useEffect(() => { setPage(0); }, [q, type, status, subtype, siteCode, lifecycle, sortBy, order, pageSize, collectStateFilter, inFaFilter, openOrderFilter, openAlertFilter, warrantyExpiredFilter, missingField]);
  useEffect(() => { void load(); }, [load]);
  // 任何写入面板/抽屉打开时暂停轮询：否则列表刷新会把行状态换掉，或让
  // 抽屉背后的资产在用户还在操作时被轮询覆盖。
  const polling = tab === 'ledger' && formMode === null && !importOpen && statusTarget === null && lifecycleTarget === null && detailTarget === null && !bindTarget && !completenessOpen && !batchPrintOpen;
  usePoll(load, 30000, polling);

  const typeOptions = useMemo(
    () => types.map((t) => ({ value: t.name, label: tr(t.display_name_zh, t.display_name_en) })),
    [types, tr],
  );

  // r44：类型名映射搬到 `_shared.buildTypeLabelMap`（总览页要同名，两页各写一份
  // 必然漂 —— P2-02③）。
  const typeLabels = useMemo(() => buildTypeLabelMap(types), [types]);

  const subtypeKeys = useMemo(() => {
    const picked = types.find((t) => t.name === type);
    return parseSubtypeDefs(picked?.subtype_defs_json);
  }, [types, type]);

  const subtypeOptions = useMemo(
    () => subtypeKeys.map((key) => {
      const pair = SUBTYPE_LABELS[key];
      return { value: key, label: pair ? tr(pair[0], pair[1]) : key };
    }),
    [subtypeKeys, tr],
  );

  // 表单子类型下拉：已缓存 catalog 且该类型声明了 subtype_defs 时给下拉，
  // 否则退化为文本输入（与筛选「先选类型再有子类型」同源）。
  const formSubtypeOptions = useMemo(() => {
    const picked = types.find((t) => t.name === draft.resource_type);
    return parseSubtypeDefs(picked?.subtype_defs_json).map((key) => {
      const pair = SUBTYPE_LABELS[key];
      return { value: key, label: pair ? tr(pair[0], pair[1]) : key };
    });
  }, [types, draft.resource_type, tr]);

  // R-06: site filter covers EVERY site level (section / station / tunnel /
  // lane / cabinet), not just tunnels — 105 of 161 assets hang off cabinet and
  // lane sites that the old "全部隧道" selector could never reach.
  // r44 / P2-04：选项带 `(N)` 计数，0 台的点位置灰。
  //
  // 计数取站点自身的 `resource_count`（`siteTree(true)` 给的资源数，不含子树 —
  // 子树点位的计数在各自的选项上）。**没有计数信息时**（老后端 / 计数缺失）
  // 退化成"文档不变、不置灰"：宁可少提示，不能因为少一个字段就把选项全禁掉。
  const siteCounts = useMemo(() => {
    const m = new Map<string, number>();
    const walk = (nodes: Site[]) => {
      for (const n of nodes) {
        if (typeof n.resource_count === 'number') m.set(n.site_code, n.resource_count);
        if (n.children?.length) walk(n.children);
      }
    };
    walk(tree);
    return m;
  }, [tree]);
  const siteFilterOptions = useMemo(
    () => sites.map((s) => {
      const n = siteCounts.get(s.code);
      return n === undefined
        ? { value: s.code, label: s.label }
        : { value: s.code, label: `${s.label} (${n})`, disabled: n === 0 };
    }),
    [sites, siteCounts],
  );

  function changeType(next: string) {
    setType(next);
    setSubtype('');
  }

  function clearFilters() {
    setQ('');
    setType('');
    setStatus('');
    setSubtype('');
    setSiteCode('');
    setLifecycle('');
    setCollectStateFilter('');
    setInFaFilter('');
    setOpenOrderFilter(false);
    setOpenAlertFilter(false);
    setWarrantyExpiredFilter(false);
    setMissingField('');
  }

  const narrowed = q.trim() !== '' || type !== '' || status !== '' || subtype !== '' || siteCode !== ''
    || lifecycle !== '' || collectStateFilter !== '' || inFaFilter !== '' || openOrderFilter
    || openAlertFilter || warrantyExpiredFilter || missingField !== '';
  const listState = blockState({ error, rowCount: rows.length, loading, hasFilters: narrowed });

  const tunnelGroups = useMemo(() => {
    if (groupBy !== 'tunnel') return [];
    const groups: { key: string; label: string; rows: MeResource[] }[] = [];
    const index = new Map<string, number>();
    for (const row of rows) {
      const owner = tunnelOfSite.get(row.site_code);
      const key = owner?.code ?? '';
      let at = index.get(key);
      if (at === undefined) {
        at = groups.length;
        index.set(key, at);
        groups.push({
          key,
          label: owner?.label ?? tr(`未归属隧道 · ${row.site_code}`, `No tunnel · ${row.site_code}`),
          rows: [],
        });
      }
      groups[at].rows.push(row);
    }
    return groups;
  }, [groupBy, rows, tunnelOfSite, tr]);

  function toggleTunnelGroup(key: string) {
    setCollapsedTunnels((prev) => ({ ...prev, [key]: !prev[key] }));
  }

  function toggleColumn(key: ColumnKey) {
    setVisibleCols((prev) => {
      const has = prev.includes(key);
      const next = has ? prev.filter((k) => k !== key) : [...prev, key];
      // 至少保留一列：全不选会让表格只剩操作列，既无信息也无法恢复上下文。
      return next.length > 0 ? next : prev;
    });
  }

  function toggleSort(field: SortField) {
    if (sortBy === field) {
      setOrder((prev) => (prev === 'asc' ? 'desc' : 'asc'));
    } else {
      setSortBy(field);
      setOrder(field === 'last_seen_at' ? 'desc' : 'asc');
    }
  }

  function openCreate() {
    setFormMode('create');
    setEditId(null);
    setDraft(emptyDraft());
    setFormError('');
    setFieldErrors({});
    setNotice(null);
    setCreatedResource(null);
    setEditOriginal(null);
  }

  function openEdit(row: MeResource) {
    setFormMode('edit');
    setEditId(row.id);
    setDraft(draftFromResource(row));
    setFormError('');
    setFieldErrors({});
    setNotice(null);
    setCreatedResource(null);
    setEditOriginal(row);
  }

  function closeForm() {
    setFormMode(null);
    setEditId(null);
    setFormError('');
    setFieldErrors({});
    // r44 / UI-02④：Esc / 取消 / 保存之后，焦点回到触发它的「新增资产」按钮。
    // requestAnimationFrame 而不是同步 focus：Modal 的 Portal 在本次渲染里还没
    // 卸载，同步 focus 会被随后的 unmount 抢走焦点（表现是"回不去"）。
    requestAnimationFrame(() => newBtnRef.current?.focus());
  }

  /** bodyFromDraft drops empty fields so PATCH never blanks an existing value
   * unless the field is explicitly listed in clear_fields (R-09). */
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
    if (d.install_date.trim()) body.install_date = toDatePayload(d.install_date);
    if (d.warranty_until.trim()) body.warranty_until = toDatePayload(d.warranty_until);
    if (d.maintenance_vendor.trim()) body.maintenance_vendor = d.maintenance_vendor.trim();
    if (d.manufacturer.trim()) body.manufacturer = d.manufacturer.trim();
    if (d.props_json.trim()) body.props_json = d.props_json.trim();
    if (d.labels_json.trim()) body.labels_json = d.labels_json.trim();
    return body;
  }

  /** clearedFieldsFor compares the edit draft with the original row: every
   * previously filled field the operator emptied is sent in clear_fields. */
  function clearedFieldsFor(d: Draft, original: MeResource): string[] {
    const out: string[] = [];
    for (const f of CLEARABLE_TEXT_FIELDS) {
      const before = String((original as Record<string, unknown>)[f.api] ?? '').trim();
      if (before !== '' && d[f.key].trim() === '') out.push(f.api);
    }
    for (const f of CLEARABLE_DATE_FIELDS) {
      if (f.orig(original).trim() !== '' && d[f.key].trim() === '') out.push(f.api);
    }
    return out;
  }

  async function submitForm() {
    // r44 / UI-01：三个必填字段**各自**报错并把焦点送到第一个（DOM 顺序 =
    // 编号 → 名称 → 点位，PRD 认可"三者中第一个"）。空提交后
    // `[aria-invalid=true]` 恰好 3 个、activeElement 是 res-code。
    const errs: FormFieldErrors = {};
    if (!draft.resource_code.trim()) errs.resource_code = tr('必填', 'Required');
    if (!draft.name.trim()) errs.name = tr('必填', 'Required');
    if (!draft.site_id.trim()) errs.site_id = tr('必填', 'Required');
    if (Object.keys(errs).length > 0) {
      setFieldErrors(errs);
      setFormError(tr('资产编号、名称、点位为必填项', 'resource_code, name and site_id are required'));
      const first = (['resource_code', 'name', 'site_id'] as const).find((k) => errs[k]);
      const id = first === 'resource_code' ? 'res-code' : first === 'name' ? 'res-name' : 'res-site';
      requestAnimationFrame(() => document.getElementById(id)?.focus());
      return;
    }
    setFieldErrors({});
    setBusy(true);
    setFormError('');
    try {
      if (formMode === 'edit' && editId !== null) {
        const body = bodyFromDraft(draft);
        const clears = editOriginal ? clearedFieldsFor(draft, editOriginal) : [];
        await updateResource(editId, { ...body, ...(clears.length > 0 ? { clear_fields: clears } : {}) });
        setCreatedResource(null);
        setNotice({ tone: 'ok', text: tr('资产已保存', 'Asset saved') });
      } else {
        const saved = await createResource({
          ...bodyFromDraft(draft),
          resource_code: draft.resource_code.trim(),
          resource_type: draft.resource_type,
        });
        // r44 / UI-05：创建成功后**只留行动条**（它是 role=status 的唯一节点）。
        // 原来这里还写一条"资产已创建"的 notice —— 同一屏上两条"成功"提示，
        // 一条给编号、一条不给，纯噪音。
        setCreatedResource(saved && saved.id ? saved : null);
      }
      // Duplicate-IP advisory (R-09): same IP is legitimate for shared hosts
      // and NATed business apps, so it never blocks — it only surfaces it.
      const ip = draft.ip.trim();
      if (ip) {
        try {
          const dup = await listResources({ page: 1, page_size: 5, q: ip });
          const others = Math.max(0, (dup.total ?? 0) - 1);
          if (others > 0) {
            setNotice({
              tone: 'warn',
              text: tr(
                `已保存；另有 ${others} 台资产使用同一 IP（${ip}），请确认是共享宿主或存在重复录入。`,
                `Saved; ${others} other asset(s) share IP ${ip} — confirm shared host or duplicate entry.`,
              ),
            });
          }
        } catch {
          /* advisory only */
        }
      }
      closeForm();
      await load();
      void loadOpsSummary();
    } catch (err) {
      setFormError(isConflict(err)
        ? tr('该资产编号已存在，或点位与所选资源类型冲突', 'That resource code already exists, or the site conflicts with the type')
        : errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function onExport() {
    setExporting(true);
    setNotice(null);
    try {
      await exportResourcesCsv({
        resource_type: type || undefined,
        subtype: subtype || undefined,
        status: status || undefined,
        lifecycle_state: lifecycle || undefined,
        site_code: siteCode || undefined,
        q: q.trim() || undefined,
        collect_state: collectStateFilter || undefined,
        in_fa: inFaFilter === 'in' ? 1 : inFaFilter === 'out' ? 0 : undefined,
        has_open_order: openOrderFilter ? 1 : undefined,
        has_open_alert: openAlertFilter ? 1 : undefined,
        warranty_expired: warrantyExpiredFilter ? 1 : undefined,
        missing: missingField || undefined,
      });
    } catch (err) {
      setNotice({ tone: 'warn', text: errorText(err) });
    } finally {
      setExporting(false);
    }
  }

  function openStatusPanel(row: MeResource) {
    setStatusTarget(row);
    setStatusReason('');
    setStatusError('');
    setNotice(null);
  }

  function closeStatusPanel() {
    setStatusTarget(null);
    setStatusReason('');
    setStatusError('');
  }

  async function submitManualStatus() {
    const target = statusTarget;
    if (!target) return;
    const reason = statusReason.trim();
    if (!reason) {
      setStatusError(tr(
        '请填写操作理由：没有理由的置态事后无法追溯',
        'A reason is required; a change without one cannot be traced later',
      ));
      return;
    }
    const live = rows.find((r) => r.id === target.id)?.status ?? target.status;
    const releasing = live === STATUS_MAINTENANCE;
    const nextStatus = releasing ? STATUS_UNKNOWN : STATUS_MAINTENANCE;
    setStatusBusy(true);
    setStatusError('');
    try {
      const out = await manualStatus(target.id, nextStatus, reason);
      const applied = out?.status || nextStatus;
      setRows((prev) => prev.map((r) => (r.id === target.id ? { ...r, status: applied } : r)));
      setNotice({
        tone: 'ok',
        text: releasing
          ? tr(
            `已解除 ${target.resource_code} 的维护：状态置为「未知」，下一轮采集重新判定`,
            `Maintenance ended for ${target.resource_code}: set to 「Unknown」 until the next collection round`,
          )
          : tr(
            `已把 ${target.resource_code} 标记为维护中：状态冻结、不再产生采集告警，解除前一直有效`,
            `${target.resource_code} is now under maintenance: the state is frozen and stops raising collection alerts until you end it`,
          ),
      });
      setStatusTarget(null);
      setStatusReason('');
      await load();
    } catch (err) {
      setStatusError(manualStatusErrorText(err, tr));
    } finally {
      setStatusBusy(false);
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

  const importFromCsv = importName.toLowerCase().endsWith('.csv');

  // ---------------- dynamic columns ----------------

  const activeCols = useMemo(() => COLUMN_DEFS.filter((c) => visibleCols.includes(c.key)), [visibleCols]);

  function toggleSelect(id: number) {
    setSelectedIds((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]));
  }

  function exitBatchMode() {
    setBatchMode(false);
    setSelectedIds([]);
    setBatchPrintOpen(false);
  }

  const head: ReactNode[] = [
    ...(batchMode ? [
      <Checkbox
        key="sel-all"
        checked={rows.length > 0 && rows.every((r) => selectedIds.includes(r.id))}
        onCheckedChange={(checked: boolean) => setSelectedIds(checked ? rows.map((r) => r.id) : [])}
        aria-label={tr('全选当前页', 'Select current page')}
      />,
    ] : []),
    ...activeCols.map((col) => {
      if (!col.sortable) return tr(col.zh, col.en);
      const active = sortBy === col.sortable;
      const Icon = !active ? ArrowUpDown : order === 'asc' ? ArrowUp : ArrowDown;
      const field = col.sortable;
      return (
        <button
          key={col.key}
          type="button"
          onClick={() => toggleSort(field)}
          aria-label={tr(`按${col.zh}排序`, `Sort by ${col.en}`)}
          className="inline-flex items-center gap-1 hover:text-zinc-300"
        >
          {tr(col.zh, col.en)}
          <Icon size={12} aria-hidden="true" className={active ? 'text-zinc-300' : 'text-zinc-600'} />
        </button>
      );
    }),
    ...(showActions ? [tr('操作', 'Actions')] : []),
  ];

  const statusTargetLive = statusTarget
    ? (rows.find((r) => r.id === statusTarget.id)?.status ?? statusTarget.status)
    : '';
  const statusTargetReleasing = statusTargetLive === STATUS_MAINTENANCE;

  /** ledgerStatusNode (U-03): split "unknown" into "未纳采" (no collect target)
   * and "采集中断" (bound but no snapshot), so grey no longer hides two very
   * different operational situations. */
  function ledgerStatusNode(r: MeResource): ReactNode {
    // r44 / P2-06 + UI-09：退役设备的状态列显示「—」，不再渲染一个 retired 芯片。
    //
    // 为什么：一台已退役的设备"通不通"没有意义（它可能还通着，只是不该再算），
    // 而 `已退役` 这件事紧邻的「生命周期」列已经在说。两列都写一遍，状态列会被
    // 读成"这台设备当前的状态是退役" —— 那是把生命周期混进了可达性。
    // （hint 保留 `title`，鼠标悬停仍能看到为什么是破折号。）
    if (r.lifecycle_state === 'retired' || r.status === 'retired') {
      return (
        <span className="text-zinc-600" title={tr('已退役（见生命周期列）', 'Retired — see Lifecycle')}>—</span>
      );
    }
    if (r.status === 'unknown') {
      const bound = Boolean(r.collect_target_id || r.collect_state);
      if (!bound) {
        return (
          <span
            className="inline-flex items-center rounded border border-zinc-700 bg-zinc-800/40 px-1.5 py-0.5 text-[11px] text-zinc-400"
            title={tr('未绑定采集目标：没有状态数据', 'No collect target bound: no status data')}
          >
            {tr('未纳采', 'Not bound')}
          </span>
        );
      }
      return (
        <span
          className="inline-flex items-center rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[11px] text-amber-300"
          title={tr('已绑定采集但当前无状态快照', 'Bound to a target, but no status snapshot yet')}
        >
          {tr('采集中断', 'Collect stalled')}
        </span>
      );
    }
    return <StatusChip status={r.status} />;
  }

  /** renderCell draws one cell of the ledger; returns null for unknown keys. */
  function renderCell(r: MeResource, key: ColumnKey): ReactNode {
    switch (key) {
      case 'code':
        return (
          <td key={key} className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">
            <span className="flex items-center gap-1.5">
              <span>{r.resource_code}</span>
              {/* FR-109 R-109-4：未审批赋码的草稿。文案不是"草稿"而是"待审批赋码"：
                  它的 resource_code 还是 PENDING-… 占位码，扫码/打印/投运都做不到，
                  而"草稿"听起来像"随便改改就能用"。 */}
              {isPendingCodeDraft(r) ? (
                <Chip
                  tone="warning"
                  dense
                  data-testid="code-pending-badge"
                  title={tr('未审批赋码的草稿资源：不得进入在役、启用采集或贴标打印',
                    'Draft pending code approval: cannot enter service, collect or print a label')}
                >
                  {tr('待审批赋码', 'Pending code')}
                </Chip>
              ) : null}
            </span>
          </td>
        );
      case 'name':
        return (
          <td key={key} className="max-w-[196px] px-3 py-2 text-zinc-200">
            <button
              type="button"
              onClick={() => setDetailTarget(r)}
              // r44 / UI-03：title 从固定文案改成**设备全名** —— 被截断的那一行
              // 以前悬停也只能看到"打开详情"，等于没有救。
              title={r.name}
              className="block max-w-full truncate text-left hover:text-sky-300 hover:underline"
            >
              {r.name}
            </button>
          </td>
        );
      case 'type': {
        const label = typeLabels.get(r.resource_type) ?? RESOURCE_TYPE_LABELS[r.resource_type] ?? [r.resource_type, r.resource_type];
        const text = tr(label[0], label[1]);
        return (
          <td key={key} className="whitespace-nowrap px-3 py-2 text-zinc-300">
            {/* r44 修复轮二（en-1440 真机复验）：132 → **128**。
                47 上实测 en-US 1440 的 table.scrollWidth=1162、容器 1158，还差 4px
                （zh 已 1158=1158 正常）。这一列是**唯一**被 cap 顶住的列
                （en 实测 164 = 132 cap + 左右 padding 32，1:1 由 cap 决定），所以缩它 4px
                就是 1:1 的收益：表宽 1162 → 1158 == 容器（与今天的 zh 同一种"恰满"，
                而 zh 的恰满是 47 上验过不横滚的）。
                为什么不缩 site（142→138）：实测 site 列只有 153，cap 142 根本没顶到
                （顶到会是 174）—— 缩它不改变宽度，是白改。
                为什么不缩 name/code：R-4 写明 name 是第一识别信息；code 是现场找设备
                的键（换机核对按编号），两者都不该先让位。
                表头 "Type" 只有 ~28px 宽，160 的列宽不会挤压表头换行；数据侧仍是
                `truncate` + `title`（悬停看全名），最长的 "Service Area Device" 多截
                一个字符，但不会让任何一行变得不可读 —— 这是本轮最不伤信息的选择。 */}
            <span className="block max-w-[128px] truncate" title={text}>{text}</span>
          </td>
        );
      }
      case 'status':
        return <td key={key} className="px-3 py-2">{ledgerStatusNode(r)}</td>;
      case 'lifecycle':
        return <td key={key} className="px-3 py-2"><LifecycleChip state={r.lifecycle_state} /></td>;
      case 'ip': {
        const ipText = r.ip?.trim() ? `${r.ip.trim()}${r.port ? `:${r.port}` : ''}` : '';
        return (
          <td key={key} className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">
            {ipText ? <span className="block max-w-[10rem] truncate" title={ipText}>{ipText}</span> : <span className="text-zinc-600">—</span>}
          </td>
        );
      }
      case 'site':
        return (
          <td key={key} className="px-3 py-2 text-zinc-400">
            <span className="block max-w-[142px] truncate" title={r.site_code}>{r.site_code}</span>
          </td>
        );
      case 'subtype': {
        const pair = SUBTYPE_LABELS[r.subtype];
        return (
          <td key={key} className="whitespace-nowrap px-3 py-2 text-zinc-400">
            {r.subtype ? (pair ? tr(pair[0], pair[1]) : r.subtype) : '—'}
          </td>
        );
      }
      case 'stake':
        return <td key={key} className="px-3 py-2 text-zinc-400">{r.stake_number || '—'}</td>;
      case 'lastSeen':
        return <td key={key} className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(r.last_seen_at)}</td>;
      case 'vendor': {
        // r44 / P2-07：厂商是"换机核对 / 责任归属"的第一列（与型号、序列号同组），
        // 截断 + title，与 ip / site 的既有做法一致。
        const vendor = (r.vendor || '').trim();
        return (
          <td key={key} className="px-3 py-2 text-zinc-300">
            {vendor
              ? <span className="block max-w-[120px] truncate" title={vendor}>{vendor}</span>
              : <span className="text-zinc-600">—</span>}
          </td>
        );
      }
      case 'warranty': {
        // r44 / P2-07：过期用琥珀色提示（不是红色：过保不是故障，是"该排采购
        // 计划了"），`title` 说清是"已过保"还是"还有 N 天"。
        const raw = dateOnly(r.warranty_until);
        if (!raw) {
          return <td key={key} className="px-3 py-2"><span className="text-zinc-600">—</span></td>;
        }
        const expired = isPastDate(r.warranty_until);
        return (
          <td key={key} className="whitespace-nowrap px-3 py-2 text-xs">
            <span
              className={expired ? 'text-amber-300' : 'text-zinc-400'}
              title={expired ? tr(`已过保（${raw}）`, `Warranty expired (${raw})`) : tr(`质保至 ${raw}`, `Warranty until ${raw}`)}
            >
              {raw}
            </span>
          </td>
        );
      }
      default:
        return null;
    }
  }

  /** renderResourceRow draws one asset row; grouping needs it for every group. */
  function renderResourceRow(r: MeResource) {
    const inMaintenance = r.status === STATUS_MAINTENANCE;
    return (
      <tr key={r.id} className="border-b border-zinc-800/40 last:border-0">
        {batchMode ? (
          <td className="w-px px-3 py-2">
            <Checkbox
              checked={selectedIds.includes(r.id)}
              onCheckedChange={() => toggleSelect(r.id)}
              aria-label={tr(`选择 ${r.resource_code}`, `Select ${r.resource_code}`)}
            />
          </td>
        ) : null}
        {activeCols.map((col) => renderCell(r, col.key))}
        {showActions ? (
          <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
            <div className="flex gap-1">
              <Button
                variant="ghost"
                size="sm"
                className="px-1.5"
                disabled={!canSetManualStatus || r.lifecycle_state === 'retired'}
                title={r.lifecycle_state === 'retired'
                  ? tr('已退役资产不可置态（生命周期为退役终态）', 'A retired asset cannot be put under maintenance')
                  : (canSetManualStatus
                    ? undefined
                    : tr('当前账号没有 mechops:status:manual 权限', 'This account lacks the mechops:status:manual grant'))}
                aria-label={inMaintenance
                  ? tr(`解除维护 ${r.resource_code}`, `End maintenance for ${r.resource_code}`)
                  : tr(`标记维护 ${r.resource_code}`, `Mark ${r.resource_code} under maintenance`)}
                onClick={() => openStatusPanel(r)}
              >
                {inMaintenance ? <RotateCcw size={13} /> : <Wrench size={13} />}
              </Button>
              {canWrite ? (
                <>
                  <Button
                    variant="ghost"
                    size="sm"
                    className="px-1.5"
                    aria-label={tr(`变更生命周期 ${r.resource_code}`, `Change lifecycle for ${r.resource_code}`)}
                    title={tr('生命周期 / 退役（退役必填原因，资产保留可查）', 'Lifecycle / retire (reason required; the asset stays in the ledger)')}
                    onClick={() => { setLifecycleTarget(r); setNotice(null); }}
                  >
                    <ArrowRightLeft size={13} />
                  </Button>
                  <Button
                    variant="ghost"
                    size="sm"
                    className="px-1.5"
                    aria-label={tr('编辑资产', 'Edit asset')}
                    onClick={() => openEdit(r)}
                  >
                    <Pencil size={13} />
                  </Button>
                </>
              ) : null}
            </div>
          </td>
        ) : null}
      </tr>
    );
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('设备台账', 'Device ledger')}
        subtitle={tr('设备即监控对象：点位、厂商、质保、采集归属', 'Every asset is a monitored object: site, vendor, warranty, edge binding')}
        actions={tab === 'ledger' ? (
          <>
            {canWrite ? (
              <Button variant="ghost" onClick={() => { if (batchMode) exitBatchMode(); else { setBatchMode(true); setSelectedIds([]); } }}>
                {batchMode ? tr('退出批量选择', 'Exit selection') : tr('批量二维码', 'Batch QR')}
              </Button>
            ) : null}
            <Button variant="ghost" onClick={() => setQualityOpen(true)}>
              <ShieldCheck size={14} className="mr-1" />{tr('台账质量', 'Ledger quality')}
            </Button>
            {canExport ? (
              <Button variant="ghost" disabled={exporting} onClick={() => void onExport()}>
                {exporting ? tr('导出中…', 'Exporting…') : tr('导出 CSV', 'Export CSV')}
              </Button>
            ) : null}
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            {canWrite ? (
              <Button variant="ghost" onClick={() => { setImportOpen((v) => !v); setImportReceipt(null); setImportError(''); }}>
                <Upload size={14} className="mr-1" />{tr('批量导入', 'Import')}
              </Button>
            ) : null}
            {canWrite ? (
              // ref：模态框关闭后焦点回到这个按钮（UI-02④）。
              <Button ref={newBtnRef} onClick={openCreate}>
                <Plus size={14} className="mr-1" />{tr('新增资产', 'New asset')}
              </Button>
            ) : null}
          </>
        ) : null}
        extra={tab === 'ledger' ? (
          <div className="flex flex-wrap items-center gap-2">
            {/* r44 / UI-07②：`aria-label` 保留 8 字段全量（读屏要用），可见的
                placeholder 缩到"搜点什么"级别 —— 那条 30 多字的占位把输入框在
                1440 下挤成了一条缝。完整说明在 title 上（SearchInput 已带）。 */}
            <SearchInput
              value={q}
              onChange={setQ}
              label={tr('搜索名称 / 编号 / IP / 序列号 / 型号 / 桩号 / 厂商 / 点位', 'Search name, code, IP, serial, model, stake, vendor or site')}
              placeholder={tr('搜索设备…', 'Search assets…')}
            />
            <Select value={type} onValueChange={changeType} options={[{ value: '', label: tr('全部类型', 'All types') }, ...typeOptions]} className="w-40" aria-label={tr('类型', 'Type')} />
            <Select
              value={subtype}
              onValueChange={setSubtype}
              disabled={!type || subtypeOptions.length === 0}
              options={type
                ? [{ value: '', label: tr('全部子类型', 'All subtypes') }, ...subtypeOptions]
                : [{ value: '', label: tr('请先选择类型', 'Pick a type first') }]}
              className="w-40"
              aria-label={tr('子类型', 'Subtype')}
            />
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
                { value: 'retired', label: tr('已退役', 'Retired') },
              ]}
              className="w-36"
              aria-label={tr('状态', 'Status')}
            />
            <Select
              value={lifecycle}
              onValueChange={setLifecycle}
              options={[
                { value: '', label: tr('全部生命周期', 'All lifecycles') },
                ...LIFECYCLE_ORDER.map((key) => {
                  const pair = LIFECYCLE_LABELS[key] ?? [key, key];
                  return { value: key, label: tr(pair[0], pair[1]) };
                }),
              ]}
              className="w-36"
              aria-label={tr('生命周期', 'Lifecycle')}
            />
            <Select
              value={siteCode}
              onValueChange={setSiteCode}
              disabled={siteFilterOptions.length === 0}
              options={[{ value: '', label: tr('全部点位', 'All sites') }, ...siteFilterOptions]}
              className="w-64"
              aria-label={tr('点位', 'Site')}
            />
            {narrowed && listState === 'ready' ? (
              <Button variant="ghost" size="sm" onClick={clearFilters}>
                <X size={13} className="mr-1" />{tr('清除筛选', 'Clear filters')}
              </Button>
            ) : null}
          </div>
        ) : null}
      />

      {/* FR-109：页头下两枚页签。默认仍是「设备台账」—— 既有列 / 分页 / 行为
          一个字节都不变（面板只在切到第二枚页签时才挂载，所以台账页签不会为
          编码申请多发一个请求）。编码申请的入口放在页签里而不是新菜单：
          菜单条数 22 不因为 FR-109 增加。 */}
      <Tabs value={tab} onValueChange={(v) => setTab(v === 'code' ? 'code' : 'ledger')}>
        <TabsList className="shrink-0 px-6">
          <TabsTrigger value="ledger" data-testid="resource-tab-ledger">
            {tr('设备台账', 'Device ledger')}
          </TabsTrigger>
          <TabsTrigger value="code" data-testid="resource-tab-code">
            {tr('编码申请与审批', 'Code requests')}
          </TabsTrigger>
        </TabsList>
        <TabsContent value="ledger">
      <div className="space-y-3 px-6 py-4">
        {listState === 'ready' && error ? <StaleBanner error={error} /> : null}

        {/* r44 / P1-02 / D-7：健康条四段 + 算式（一次 ops-summary，同一次快照）。
            口径（§2.3）：`采集中 / 采集失败 / 已停用 / 未纳采 / 退役` **默认在役**
            （`collect_*` 与 `未入功能体` 排除 retired），`总数` 与 `退役` 是全量 ——
            所以"未纳采 122（退役 5）"读作"在役未纳采 122，另有 5 台退役"。
            `已纳采 34` 不再是可见的四段之一：它只是"采集中 + 采集失败"的和，
            摆成并列的第五段会让人以为它和另外三段是同级分账（R-1）。 */}
        {opsSummary ? (
          <div
            className="flex flex-wrap items-center gap-x-3 gap-y-1 rounded border border-zinc-800/70 bg-zinc-900/30 px-3 py-2 text-xs"
            title={tr(
              `已纳采 ${opsSummary.collect_bound} = 采集中 + 采集失败\n` +
              `采集中 ${opsSummary.collecting} + 采集失败 ${opsSummary.collect_failed} + ` +
              `已停用 ${opsSummary.collect_stopped} + 未纳采 ${opsSummary.collect_unbound} + ` +
              `退役 ${opsSummary.retired} = ${opsSummary.total}`,
              `Bound ${opsSummary.collect_bound} = collecting + failed\n` +
              `collecting ${opsSummary.collecting} + failed ${opsSummary.collect_failed} + ` +
              `stopped ${opsSummary.collect_stopped} + not bound ${opsSummary.collect_unbound} + ` +
              `retired ${opsSummary.retired} = ${opsSummary.total}`,
            )}
          >
            <span className="text-zinc-500">{tr('纳采健康', 'Collection health')}</span>
            <button type="button" onClick={() => setCollectStateFilter(collectStateFilter === 'running' ? '' : 'running')}
              className={`rounded px-1.5 py-0.5 hover:underline ${collectStateFilter === 'running' ? 'bg-emerald-500/15 text-emerald-200' : 'text-emerald-300'}`}>
              {tr(`采集中 ${opsSummary.collecting}`, `Collecting ${opsSummary.collecting}`)}
            </button>
            <button type="button" onClick={() => setCollectStateFilter(collectStateFilter === 'failed' ? '' : 'failed')}
              className={`rounded px-1.5 py-0.5 hover:underline ${opsSummary.collect_failed > 0 ? 'text-amber-300' : 'text-zinc-400'} ${collectStateFilter === 'failed' ? 'bg-amber-500/15' : ''}`}
              title={tr('采集失败 = 已纳采但最近一轮失败（含超时 / 鉴权失败）', 'Bound, but the last round failed')}>
              {tr(`采集失败 ${opsSummary.collect_failed}`, `Failed ${opsSummary.collect_failed}`)}
            </button>
            {opsSummary.collect_stopped > 0 ? (
              <button type="button" onClick={() => setCollectStateFilter(collectStateFilter === 'stopped' ? '' : 'stopped')}
                className={`rounded px-1.5 py-0.5 hover:underline ${collectStateFilter === 'stopped' ? 'bg-zinc-700/60 text-zinc-100' : 'text-zinc-300'}`}>
                {tr(`已停用 ${opsSummary.collect_stopped}`, `Stopped ${opsSummary.collect_stopped}`)}
              </button>
            ) : null}
            <button type="button" onClick={() => setCollectStateFilter(collectStateFilter === 'unbound' ? '' : 'unbound')}
              className={`rounded px-1.5 py-0.5 hover:underline ${collectStateFilter === 'unbound' ? 'bg-zinc-700/60 text-zinc-100' : 'text-zinc-300'}`}
              title={tr('未纳采默认只数在役设备（退役设备单独计数）', 'Not bound counts in-service assets only; retired are counted separately')}>
              {tr(`未纳采 ${opsSummary.collect_unbound}（退役 ${opsSummary.retired}）`,
                `Not bound ${opsSummary.collect_unbound} (retired ${opsSummary.retired})`)}
            </button>
            {opsSummary.retired_bound > 0 ? (
              <span className="text-zinc-500" title={tr('退役但仍挂着采集目标（数据异常，排查用）', 'Retired but still bound to a target')}>
                {tr(`（已停用退役 ${opsSummary.retired_bound}）`, `(retired but bound ${opsSummary.retired_bound})`)}
              </span>
            ) : null}
            <span className="text-zinc-500" title={tr('台账总台数（含退役）', 'Total assets in the ledger (retired included)')}>
              {tr(`共 ${opsSummary.total} 台`, `${opsSummary.total} total`)}
            </span>
            <span className="ml-auto flex items-center gap-2">
              <Button size="sm" variant="ghost" onClick={() => setCompletenessOpen(true)}>
                {tr('台账完整度', 'Completeness')}
              </Button>
              <Button size="sm" variant="ghost" onClick={() => void loadOpsSummary()}>
                {tr('刷新纳采', 'Refresh')}
              </Button>
            </span>
          </div>
        ) : null}

        {/* R-06: one-click operational filters.
            r44 / P1-02③④ + P2-01：六颗 chip 带计数后缀（与健康条同一个
            ops-summary 快照）；`已过保` 计数为 0 时置灰 + aria-disabled ——
            点了必然空结果，而"点了才知道是空"会被读成查询坏了（P2-01 的原文）：
            0 台过保不是"没有筛选结果"，是"还没人录过质保到期"。 */}
        <div className="flex flex-wrap items-center gap-1.5 text-[11px]">
          {([
            ['unbound', tr('未纳采', 'Not bound'), opsSummary?.collect_unbound,
              collectStateFilter === 'unbound', () => setCollectStateFilter(collectStateFilter === 'unbound' ? '' : 'unbound'), false],
            ['failed', tr('采集失败', 'Collect failed'), opsSummary?.collect_failed,
              collectStateFilter === 'failed', () => setCollectStateFilter(collectStateFilter === 'failed' ? '' : 'failed'), false],
            ['nofa', tr('未入功能体', 'No FA'), opsSummary?.not_in_fa,
              inFaFilter === 'out', () => setInFaFilter(inFaFilter === 'out' ? '' : 'out'), false],
            ['orders', tr('有在途工单', 'Open orders'), opsSummary?.has_open_order,
              openOrderFilter, () => setOpenOrderFilter((v) => !v), false],
            ['alerts', tr('有未关闭告警', 'Open alerts'), opsSummary?.has_open_alert,
              openAlertFilter, () => setOpenAlertFilter((v) => !v), false],
            ['warranty', tr('已过保', 'Warranty expired'), opsSummary?.warranty_expired,
              warrantyExpiredFilter, () => setWarrantyExpiredFilter((v) => !v), false],
          ] as [string, string, number | undefined, boolean, () => void, boolean][]).map(([key, label, count, active, onClick]) => {
            // 计数 0 的 chip：只有「已过保」会走到这里（其余 0 计数仍然可点 ——
            // "0 台未纳采"本身就是要看的结论）；`warranty_expired === 0` 时点它
            // 必然空结果且**无法解释**，所以置灰并在 title 里给出下一步。
            const dead = key === 'warranty' && opsSummary !== null && count === 0;
            const text = count === undefined ? label : `${label} ${count}`;
            return (
              <button
                key={key}
                type="button"
                aria-pressed={active}
                aria-disabled={dead ? 'true' : undefined}
                disabled={dead}
                title={dead
                  ? tr('需先补录质保到期', 'Fill warranty_until first')
                  : undefined}
                onClick={dead ? undefined : onClick}
                className={`rounded-full border px-2 py-0.5 transition-colors ${active
                  ? 'border-sky-500/50 bg-sky-500/15 text-sky-200'
                  : dead
                    ? 'cursor-not-allowed border-zinc-800 text-zinc-600'
                    : 'border-zinc-700/70 text-zinc-400 hover:border-zinc-600 hover:text-zinc-200'}`}
              >
                {text}
              </button>
            );
          })}
          {missingField ? (
            <button
              type="button"
              onClick={() => setMissingField('')}
              className="rounded-full border border-amber-500/50 bg-amber-500/15 px-2 py-0.5 text-amber-200"
            >
              {tr(`缺少：${tr(...(MISSING_FIELD_LABELS[missingField] ?? [missingField, missingField]))} ×`, `Missing: ${MISSING_FIELD_LABELS[missingField]?.[1] ?? missingField} ×`)}
            </button>
          ) : null}
        </div>

        {createdResource ? (
          // r44 / UI-05：行动条是创建成功后**唯一**的 `role=status` 节点（原来
          // 上面还有一条"资产已创建"的 notice，同一屏两条成功提示）。
          <div
            role="status"
            className="flex flex-wrap items-center gap-2 rounded border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200"
          >
            <span>{tr(`已创建 ${createdResource.resource_code}（${createdResource.name}）`, `Created ${createdResource.resource_code} (${createdResource.name})`)}</span>
            <Button size="sm" variant="ghost" onClick={() => { setDetailTarget(createdResource); setCreatedResource(null); }}>
              {tr('查看详情', 'Open details')}
            </Button>
            {canBindCollect && !createdResource.collect_target_id ? (
              <Button size="sm" variant="ghost" onClick={() => setBindTarget(createdResource)}>
                {tr('绑定采集', 'Bind collection')}
              </Button>
            ) : null}
            <Button size="sm" variant="ghost" onClick={() => setCreatedResource(null)}>
              {tr('知道了', 'Dismiss')}
            </Button>
          </div>
        ) : null}

        {readOnly ? (
          <p className="text-[11px] text-zinc-500">
            {tr('只读视图：当前账号没有设备台账写权限（mechops:resources:write），新增、导入、编辑与生命周期操作已隐藏。',
              'Read-only view: this account lacks mechops:resources:write, so create, import, edit and lifecycle actions are hidden.')}
          </p>
        ) : null}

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

        {/* r44 / UI-02：新增/编辑改成 Modal（size=xl → max-w-4xl）。外壳由
            `Modal` 提供三段式（标题 / 可滚动正文 / 固定 footer），所以 19 个
            字段在 1440×900 下不再把「保存」顶出首屏。Esc 会走 onClose → closeForm
            → 焦点回「新增资产」。 */}
        <Modal
          open={formMode !== null}
          onClose={closeForm}
          size="xl"
          title={formMode === 'edit'
            ? tr(`编辑资产 ${draft.resource_code}`, `Edit asset ${draft.resource_code}`)
            : tr('新增资产', 'New asset')}
          footer={(
            <>
              <Button variant="ghost" onClick={closeForm}>{tr('取消', 'Cancel')}</Button>
              <Button disabled={busy} onClick={() => void submitForm()}>{tr('保存', 'Save')}</Button>
            </>
          )}
        >
          {formMode ? (
            <ResourceForm
              mode={formMode}
              draft={draft}
              setDraft={setDraft}
              typeOptions={typeOptions}
              subtypeOptions={formSubtypeOptions}
              siteOptions={sites}
              error={formError}
              fieldErrors={fieldErrors}
            />
          ) : null}
        </Modal>

        {statusTarget ? (
          <ManualStatusPanel
            row={statusTarget}
            releasing={statusTargetReleasing}
            reason={statusReason}
            setReason={setStatusReason}
            error={statusError}
            busy={statusBusy}
            onSubmit={() => void submitManualStatus()}
            onCancel={closeStatusPanel}
          />
        ) : null}

        {lifecycleTarget ? (
          <LifecyclePanel
            row={lifecycleTarget}
            onDone={(message) => {
              setLifecycleTarget(null);
              setNotice({ tone: message.includes('失败') || message.includes('未自动移出') ? 'warn' : 'ok', text: message });
              void load();
              void loadOpsSummary();
            }}
            onCancel={() => setLifecycleTarget(null)}
          />
        ) : null}

        {importOpen && canWrite ? (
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
                  `CSV 表头：${IMPORT_COLUMNS.join(', ')}；JSON 为行数组或 {rows:[...]}；单批上限 ${MAX_IMPORT_ROWS} 行。站点可填 site_code（无需内部 site_id），日期填 yyyy-mm-dd。`,
                  `CSV header: ${IMPORT_COLUMNS.join(', ')}; JSON is a row array or {rows:[...]}; a batch is capped at ${MAX_IMPORT_ROWS} rows. Use site_code (no internal site_id needed) and yyyy-mm-dd dates.`,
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
                    <ul className="space-y-1">
                      {importReceipt.errors.map((e, i) => (
                        <li
                          key={`${e.row}-${i}`}
                          className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5 rounded border border-red-500/20 bg-red-500/5 px-2 py-1"
                        >
                          <span className="tabular-nums text-xs text-zinc-300">
                            {importFromCsv
                              ? tr(`第 ${e.row + 1} 行`, `Row ${e.row + 1}`)
                              : tr(`第 ${e.row} 条`, `Entry ${e.row}`)}
                          </span>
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

        {batchMode ? (
          <div className="flex flex-wrap items-center gap-2 rounded border border-sky-500/30 bg-sky-500/5 px-3 py-2 text-xs text-sky-200">
            <span>{tr(`批量选择：已选 ${selectedIds.length} 台（当前页 ${rows.length} 台）`, `Batch selection: ${selectedIds.length} selected (${rows.length} on this page)`)}</span>
            <Button size="sm" disabled={selectedIds.length === 0} onClick={() => setBatchPrintOpen(true)}>
              {tr('打印二维码', 'Print QR labels')}
            </Button>
            <Button size="sm" variant="ghost" onClick={exitBatchMode}>{tr('退出', 'Exit')}</Button>
          </div>
        ) : null}

        {listState === 'ready' ? (
          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-2">
            <p className="min-w-0 flex-1 text-[11px] text-zinc-600">
              {groupBy === 'tunnel'
                ? tr(
                  `本页按隧道分组：共 ${tunnelGroups.length} 组、本页 ${rows.length} 台；分组与计数只统计当前页，翻页会重新分组。`,
                  `Grouped by tunnel for this page only: ${tunnelGroups.length} groups across the ${rows.length} rows shown; paging re-groups.`,
                )
                : tr('列表受路段域过滤，越权资源不会出现在结果中。', 'Rows are filtered by section domain; cross-section assets never appear.')}
            </p>
            <div className="flex shrink-0 flex-wrap items-center gap-2">
              <span className="text-[11px] text-zinc-500">{tr('分组', 'Group')}</span>
              <Select
                value={groupBy}
                onValueChange={(v) => setGroupBy(v === 'tunnel' ? 'tunnel' : 'none')}
                options={[
                  { value: 'none', label: tr('不分组', 'No grouping') },
                  { value: 'tunnel', label: tr('按隧道', 'By tunnel') },
                ]}
                className="w-32"
                aria-label={tr('分组方式', 'Group by')}
              />
              <span className="text-[11px] text-zinc-500">{tr('每页', 'Rows')}</span>
              <Select
                value={String(pageSize)}
                onValueChange={(v) => setPageSize(Number(v) || 20)}
                options={[{ value: '20', label: '20' }, { value: '50', label: '50' }, { value: '100', label: '100' }]}
                className="w-20"
                aria-label={tr('每页条数', 'Page size')}
              />
              <Button variant="ghost" size="sm" onClick={() => setColumnDialogOpen(true)}>
                <Settings2 size={13} className="mr-1" />{tr('列设置', 'Columns')}
              </Button>
            </div>
          </div>
        ) : null}

        {listState === 'ready' ? (
          narrow ? (
            <div className="space-y-2" data-testid="ledger-cards">
              {rows.map((r) => (
                <div key={r.id} className="rounded border border-zinc-800/80 p-3 text-xs">
                  <div className="flex items-start justify-between gap-2">
                    <button
                      type="button"
                      onClick={() => setDetailTarget(r)}
                      className="min-w-0 truncate text-left text-sm font-medium text-zinc-100 hover:text-sky-300 hover:underline"
                    >
                      {r.name}
                    </button>
                    {ledgerStatusNode(r)}
                  </div>
                  <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[11px] text-zinc-500">
                    <span className="flex items-center gap-1.5">
                      <span>{r.resource_code}</span>
                      {isPendingCodeDraft(r) ? (
                        <Chip tone="warning" dense data-testid="code-pending-badge">
                          {tr('待审批赋码', 'Pending code')}
                        </Chip>
                      ) : null}
                    </span>
                    <span>{r.ip?.trim() ? `${r.ip}${r.port ? `:${r.port}` : ''}` : '—'}</span>
                    <span>{r.site_code}</span>
                  </div>
                  <div className="mt-1.5 flex flex-wrap items-center gap-2">
                    <LifecycleChip state={r.lifecycle_state} />
                    <span className="text-[11px] text-zinc-500">
                      {typeLabels.get(r.resource_type)?.[0] ?? r.resource_type}
                    </span>
                    {batchMode ? (
                      <Checkbox
                        checked={selectedIds.includes(r.id)}
                        onCheckedChange={() => toggleSelect(r.id)}
                        aria-label={tr(`选择 ${r.resource_code}`, `Select ${r.resource_code}`)}
                      />
                    ) : null}
                  </div>
                </div>
              ))}
            </div>
          ) : (
          <MeTable stickyActions head={head}>
            {groupBy === 'tunnel'
              ? tunnelGroups.map((group) => {
                const folded = collapsedTunnels[group.key] === true;
                return (
                  <Fragment key={group.key === '' ? '__no-tunnel__' : group.key}>
                    <tr className="border-b border-zinc-800/60 bg-zinc-900/60">
                      <td colSpan={head.length} className="px-3 py-2">
                        <button
                          type="button"
                          aria-expanded={!folded}
                          aria-label={tr(`折叠或展开 ${group.label}`, `Toggle the ${group.label} group`)}
                          className="flex w-full min-w-0 items-center gap-2 text-left"
                          onClick={() => toggleTunnelGroup(group.key)}
                        >
                          {folded
                            ? <ChevronRight size={14} className="shrink-0 text-zinc-500" />
                            : <ChevronDown size={14} className="shrink-0 text-zinc-500" />}
                          <span className="min-w-0 max-w-[16rem] truncate text-xs font-medium text-zinc-200" title={group.label}>{group.label}</span>
                          <span className="shrink-0 whitespace-nowrap text-[11px] tabular-nums text-zinc-500">
                            {tr(`本页 ${group.rows.length} 台`, `${group.rows.length} on this page`)}
                          </span>
                        </button>
                      </td>
                    </tr>
                    {folded ? null : group.rows.map(renderResourceRow)}
                  </Fragment>
                );
              })
              : rows.map(renderResourceRow)}
          </MeTable>
          )
        ) : listState === 'loading' ? null : (
          <PageEmpty
            reason={listState}
            error={error}
            title={listState === 'empty' ? tr('暂无资产', 'No assets yet') : undefined}
            hint={listState === 'empty'
              ? tr('新增单条资产，或从资产系统批量导入', 'Create one asset or import a batch from the asset system')
              : listState === 'no-result' ? tr('清除筛选条件后重试', 'Clear the filters and retry') : undefined}
            action={listState === 'error' || listState === 'forbidden'
              ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              : listState === 'empty'
                ? (canWrite ? <Button onClick={openCreate}><Plus size={14} className="mr-1" />{tr('新增资产', 'New asset')}</Button> : undefined)
                : listState === 'no-result'
                  ? <Button onClick={clearFilters}>{tr('清除筛选', 'Clear filters')}</Button>
                  : undefined}
          />
        )}

        <PaginationFooter
          page={page}
          pageSize={pageSize}
          shown={rows.length}
          total={total}
          loading={loading}
          className="pr-32"
          onPageChange={setPage}
        />
      </div>
        </TabsContent>
        {/* 编码申请与审批：面板只在切到这枚页签时挂载（TabsContent 未激活不渲染），
            所以台账页签的请求数与既有用例一个都没变。 */}
        <TabsContent value="code">
          <div className="px-6 py-4">
            <CodeRequestPanel />
          </div>
        </TabsContent>
      </Tabs>

      {detailTarget ? (
        <ResourceDetailDrawer
          resource={detailTarget}
          typeLabel={(() => {
            const pair = typeLabels.get(detailTarget.resource_type) ?? RESOURCE_TYPE_LABELS[detailTarget.resource_type];
            return pair ? tr(pair[0], pair[1]) : detailTarget.resource_type;
          })()}
          subtypeLabel={detailTarget.subtype
            ? (SUBTYPE_LABELS[detailTarget.subtype] ? tr(SUBTYPE_LABELS[detailTarget.subtype][0], SUBTYPE_LABELS[detailTarget.subtype][1]) : detailTarget.subtype)
            : ''}
          siteLabel={siteLabels.get(detailTarget.site_code) ?? detailTarget.site_code}
          canWrite={canWrite}
          canBindCollect={canBindCollect}
          onClose={closeDetailDrawer}
          onChanged={() => { void load(); void loadOpsSummary(); }}
        />
      ) : null}

      {qualityOpen ? (
        <LedgerQualityDialog canWrite={canLedgerWrite} onClose={() => setQualityOpen(false)} />
      ) : null}

      {completenessOpen ? (
        <LedgerCompletenessDialog
          onClose={() => setCompletenessOpen(false)}
          onPickMissing={(field) => { setMissingField(field); setPage(0); }}
        />
      ) : null}

      {bindTarget ? (
        <BindCollectDialog
          resource={bindTarget}
          existing={null}
          onClose={() => setBindTarget(null)}
          onBound={(message) => {
            setBindTarget(null);
            setNotice({ tone: 'ok', text: message });
            setCreatedResource(null);
            void load();
            void loadOpsSummary();
          }}
        />
      ) : null}

      {batchPrintOpen ? (
        <BatchQrPrintDialog
          resources={rows.filter((r) => selectedIds.includes(r.id))}
          onClose={() => setBatchPrintOpen(false)}
        />
      ) : null}

      {columnDialogOpen ? (
        <Dialog open onOpenChange={(open) => { if (!open) setColumnDialogOpen(false); }}>
          <DialogContent className="p-5">
            <DialogTitle className="text-sm font-semibold">{tr('列设置', 'Columns')}</DialogTitle>
            <p className="mt-1 text-[11px] text-zinc-500">
              {tr('选择设备台账显示的列；「操作」列按权限自动显示。默认列在 1440 宽度下不需要横向滚动。',
                'Pick the columns shown in the ledger; Actions follows your permissions. Defaults fit 1440 without horizontal scrolling.')}
            </p>
            <div className="mt-3 grid grid-cols-2 gap-2">
              {COLUMN_DEFS.map((col) => (
                <Label key={col.key} className="flex items-center gap-2 text-xs text-zinc-300">
                  <Checkbox
                    checked={visibleCols.includes(col.key)}
                    onCheckedChange={() => toggleColumn(col.key)}
                    aria-label={tr(col.zh, col.en)}
                  />
                  {tr(col.zh, col.en)}
                </Label>
              ))}
            </div>
            <div className="mt-4 flex justify-between">
              <Button variant="ghost" size="sm" onClick={() => setVisibleCols(DEFAULT_COLUMNS)}>
                {tr('恢复默认', 'Reset to default')}
              </Button>
              <Button size="sm" onClick={() => setColumnDialogOpen(false)}>{tr('完成', 'Done')}</Button>
            </div>
          </DialogContent>
        </Dialog>
      ) : null}
    </div>
  );
}
