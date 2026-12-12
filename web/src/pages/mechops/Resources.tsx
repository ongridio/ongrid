import { Fragment, useCallback, useEffect, useMemo, useState } from 'react';
import { ChevronDown, ChevronRight, Pencil, Plus, Radar, RefreshCw, RotateCcw, Trash2, Upload, Wrench, X } from 'lucide-react';
import { Button, Card, Input, Label, PageHeader, PaginationFooter, SearchInput, Select, Textarea } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import { usePoll } from '@/lib/usePoll';
import {
  listResources, listResourceTypes, resourcesExportUrl, deleteResource, createResource,
  updateResource, importResources, siteTree, manualStatus, auditByResource, listMetricDefs, queryMetrics,
  listCandidates, promoteCandidate, printResourceQr,
  ALLOWED_PROTOCOLS, MAX_IMPORT_ROWS, PROTOCOL_LABELS, PROTOCOL_ORDER,
  RESOURCE_TYPE_LABELS, STATUS_LABELS, SUBTYPE_LABELS,
  type DiscoveryCandidate, type MetricDef, type ResourceTimeline, type MeResource, type ResourceType, type Site,
} from '@/api/mechops';
import { Sparkline } from '@/components/Sparkline';
import QRCode from 'qrcode';
import { printQrWindow } from '@/lib/qrPrint';
import { hasObjAct, MECHOPS_MANUAL_STATUS_OBJ_ACT, useMechopsPermissions } from '@/store/mechopsPermissions';
import {
  MeTable, PageEmpty, StaleBanner, StatusChip, blockState, errorText, formatTime,
  isConflict, isForbidden, isInvalidArgument,
} from './_shared';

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
// 隧道筛选与分组
//
// 后端 GET /resources 的 site_code 过滤是「该点位及其整棵子树」：
// biz/resource_uc.go 的 expandSiteSubtree 把 code 解析成「站点 + 全部后代」
// 的 id 集合，DAO 再按 `site_id IN (...)` 查，所以按隧道能筛出挂在隧道下面
// 桩号 / 车道 / 机柜上的设备。据此：
//   1. 下拉仍然只列 site_type='tunnel' 的节点 —— 这不是后端限制，而是让选项
//      语义单一：这个下拉回答的是「哪条隧道」，不是通用点位选择器。
//   2. 分组按「资产的 site_code 往上找到的第一个隧道祖先」归并，与筛选口径
//      一致：子树里的每一行都落回它所属的那条隧道。
// ---------------------------------------------------------------------------

/** TunnelOption is one choice of the tunnel filter. */
type TunnelOption = { code: string; label: string };

/** SITE_TYPE_TUNNEL mirrors mechops.SiteTypeTunnel on the backend. */
const SITE_TYPE_TUNNEL = 'tunnel';

/**
 * collectTunnels flattens the site tree into tunnel options, keeping the full
 * ancestor path in the label — two tunnels called 「云台山隧道」 on different
 * expressways are otherwise indistinguishable in a dropdown.
 */
function collectTunnels(nodes: Site[], prefix = '', out: TunnelOption[] = []): TunnelOption[] {
  for (const node of nodes) {
    const label = prefix ? `${prefix} / ${node.name_zh}` : node.name_zh;
    if (node.site_type === SITE_TYPE_TUNNEL) out.push({ code: node.site_code, label });
    collectTunnels(node.children ?? [], label, out);
  }
  return out;
}

/**
 * tunnelIndexBySite maps every site_code in the tree to the nearest tunnel
 * ancestor (or the node itself when it is a tunnel), labelled with the full
 * ancestor path — the same label the tunnel filter shows, so a group header and
 * its filter option read identically. A site that sits outside any tunnel is
 * absent from the map, so callers can fall back instead of inventing a group.
 */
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

/**
 * parseSubtypeDefs decodes `resource_type.subtype_defs_json` (a plain JSON
 * string array in the seed catalog) into the option list of the subtype
 * picker. A malformed column degrades to "no subtypes" instead of throwing:
 * one bad catalog row must not take the whole ledger page down.
 */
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

// ---------------------------------------------------------------------------
// 人工置态（PATCH /status/manual，权限 mechops:status:manual）
//
// 后端 ManualStatus（biz/mechops/status_uc.go）的真实语义，UI 必须如实反映：
//   1. 它接受**任意**合法状态（online/degraded/offline/unknown/maintenance/
//      retired），不是只收 maintenance —— 「人工校正」和「维护窗口」共用
//      这一个端点。
//   2. reason 必填，空字符串直接 400（invalid("reason is required")）。
//   3. 置为 maintenance 之后**不会被采集覆盖**：ApplySample / ApplyFailure
//      在 prev.Status==maintenance 时直接 return，EvaluateState 也把
//      maintenance 当作优先于采样的状态。采集目标照跑，但状态冻结、不再产生
//      「采集异常」告警（syncDegradedAlert 走不到），可用率分母也排除它
//      （AvailabilityRate）。**没有自动过期**：必须人工解除。
//   4. 解除维护传 'unknown'（而不是 'online'）：unknown 交还给采集重新判定，
//      下一轮成功 → online、失败 → 按连续失败次数 degraded/offline。
//      直接传 online 会在设备其实还坏着的时候谎报在线。
// ---------------------------------------------------------------------------

/** STATUS_MAINTENANCE mirrors mechops.StatusMaintenance. */
const STATUS_MAINTENANCE = 'maintenance';
/** STATUS_UNKNOWN mirrors mechops.StatusUnknown — the release target. */
const STATUS_UNKNOWN = 'unknown';

/** Translator signature: same shape as useI18n().tr. */
type Translator = (zh: string, en: string) => string;

/**
 * manualStatusErrorText classifies a failed 置态 the way the rest of the module
 * does: a 403 is a missing grant, a 400 is a deterministic refusal and keeps the
 * server's own sentence, a 409 means the snapshot moved under us.
 */
function manualStatusErrorText(err: unknown, tr: Translator): string {
  if (isForbidden(err)) {
    return tr(
      '当前账号没有人工置态权限（mechops:status:manual），请联系管理员授予',
      'This account has no manual-status grant (mechops:status:manual); ask an administrator',
    );
  }
  if (isInvalidArgument(err)) {
    // 400 是确定性拒绝：原样给服务端那句话，不包装成「请稍后重试」。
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
 * ManualStatusPanel is the inline form for 标记维护 / 解除维护. It follows the
 * same card-in-page shape as ResourceForm and the import panel, so the ledger
 * keeps one interaction language instead of opening a second modal style.
 */
/**
 * DiscoveryCandidatesPanel is FR-104's 人工确认 step: the network scan writes
 * candidates, an operator decides which ones become ledger rows. Promotion is
 * the only write here and it is deliberately explicit - every promoted asset
 * needs a unique code, a display name, a type and a site, and the backend
 * refuses a duplicate code rather than overwriting the existing ledger row.
 */
function DiscoveryCandidatesPanel({
  candidates,
  loading,
  error,
  target,
  draft,
  setDraft,
  promoteError,
  busy,
  types,
  siteOptions,
  onPromote,
  onSubmit,
  onCancelPromote,
  onReload,
  onClose,
}: {
  candidates: DiscoveryCandidate[];
  loading: boolean;
  error: unknown;
  target: DiscoveryCandidate | null;
  draft: { resource_code: string; name: string; resource_type: string; site_id: string };
  setDraft: (next: { resource_code: string; name: string; resource_type: string; site_id: string }) => void;
  promoteError: string;
  busy: boolean;
  types: ResourceType[];
  siteOptions: FlatSite[];
  onPromote: (c: DiscoveryCandidate) => void;
  onSubmit: () => void;
  onCancelPromote: () => void;
  onReload: () => void;
  onClose: () => void;
}) {
  const { tr } = useI18n();
  return (
    <Card className="p-4">
      <div className="mb-3 flex items-center justify-between">
        <div>
          <h2 className="text-sm font-medium text-zinc-300">{tr('发现候选', 'Discovered candidates')}</h2>
          <p className="mt-0.5 text-[11px] text-zinc-500">
            {tr('扫描到的设备不会自动入库；确认填写资产编号与点位后才进入台账。',
              'Scanned devices are never auto-imported; confirm a code and a site to add one.')}
          </p>
        </div>
        <div className="flex gap-2">
          <Button size="sm" variant="ghost" onClick={onReload}>{tr('刷新', 'Refresh')}</Button>
          <Button variant="ghost" size="sm" aria-label={tr('关闭候选面板', 'Close the candidate panel')} onClick={onClose}>
            <X size={14} />
          </Button>
        </div>
      </div>

      {loading ? (
        <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
      ) : error ? (
        <p className="text-[11px] text-red-300">{errorText(error)}</p>
      ) : candidates.length === 0 ? (
        <p className="text-[11px] text-zinc-600">
          {tr('没有待确认的候选。设备被发现后会出现在这里。', 'No pending candidate. Discovered devices show up here.')}
        </p>
      ) : (
        <MeTable head={[tr('IP', 'IP'), tr('MAC', 'MAC'), tr('置信度', 'Confidence'), tr('最近发现', 'Last seen'), '']}>
          {candidates.map((c) => (
            <tr key={c.id} className="border-b border-zinc-800/40 last:border-0">
              <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-300">{c.ip_address}</td>
              <td className="whitespace-nowrap px-3 py-2 font-mono text-[11px] text-zinc-500">{c.mac || '—'}</td>
              <td className="px-3 py-2 tabular-nums text-zinc-400">{Math.round((c.confidence ?? 0) * 100)}%</td>
              <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(c.last_seen_at)}</td>
              <td className="px-3 py-2 text-left">
                <Button size="sm" variant="ghost" onClick={() => onPromote(c)}>
                  {tr('提升为资产', 'Promote')}
                </Button>
              </td>
            </tr>
          ))}
        </MeTable>
      )}

      {target ? (
        <div className="mt-3 rounded border border-zinc-800/60 p-3">
          <div className="mb-2 text-xs text-zinc-400">
            {tr(`提升 ${target.ip_address}（MAC ${target.mac || '—'}）`, `Promote ${target.ip_address} (MAC ${target.mac || '—'})`)}
          </div>
          <div className="grid gap-3 md:grid-cols-4">
            <div>
              <Label htmlFor="promote-code">{tr('资产编号', 'resource_code')}</Label>
              <Input id="promote-code" className="mt-1" value={draft.resource_code}
                onChange={(e) => setDraft({ ...draft, resource_code: e.target.value })} />
            </div>
            <div>
              <Label htmlFor="promote-name">{tr('名称', 'name')}</Label>
              <Input id="promote-name" className="mt-1" value={draft.name}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })} />
            </div>
            <div>
              <Label htmlFor="promote-type">{tr('资源类型', 'resource_type')}</Label>
              <Select id="promote-type" className="mt-1 w-full" value={draft.resource_type}
                onValueChange={(v) => setDraft({ ...draft, resource_type: v })}
                aria-label={tr('资源类型', 'resource_type')}
                options={types.map((t) => ({
                  value: t.name,
                  label: tr(t.display_name_zh, t.display_name_en || t.name),
                }))} />
            </div>
            <div>
              <Label htmlFor="promote-site">{tr('点位', 'site')}</Label>
              <Select id="promote-site" className="mt-1 w-full" value={draft.site_id}
                onValueChange={(v) => setDraft({ ...draft, site_id: v })}
                aria-label={tr('点位', 'site')}
                options={siteOptions.map((s) => ({ value: String(s.id), label: s.label }))} />
            </div>
          </div>
          {promoteError ? <p className="mt-2 text-[11px] text-red-300">{promoteError}</p> : null}
          <div className="mt-2 flex gap-2">
            <Button size="sm" disabled={busy} onClick={onSubmit}>{tr('确认提升', 'Promote')}</Button>
            <Button size="sm" variant="ghost" onClick={onCancelPromote}>{tr('取消', 'Cancel')}</Button>
          </div>
        </div>
      ) : null}
    </Card>
  );
}

/**
 * ResourceTimelinePanel is FR-303's 资源时间线: current status, the metric
 * trend of one dictionary metric over the last six hours, and a merged
 * newest-first list of status transitions and audit rows.
 *
 * The two halves fail independently. A dead metric backend leaves the timeline
 * readable (and says so); a dead audit query leaves the trend intact. Rendering
 * an empty list for either would read as "nothing ever happened to this asset",
 * which is the one thing an operator must never be told wrongly.
 */
function ResourceTimelinePanel({
  target,
  timeline,
  loading,
  error,
  metrics,
  metricName,
  setMetricName,
  trend,
  trendError,
  onClose,
}: {
  target: MeResource;
  timeline: ResourceTimeline | null;
  loading: boolean;
  error: unknown;
  metrics: MetricDef[];
  metricName: string;
  setMetricName: (next: string) => void;
  trend: number[];
  trendError: string;
  onClose: () => void;
}) {
  const { tr } = useI18n();
  const [showQr, setShowQr] = useState(false);
  const items = useMemo(() => mergeTimeline(timeline, tr), [timeline, tr]);

  return (
    <Card className="p-4">
      <div className="mb-3 flex items-start justify-between gap-3">
        <div className="min-w-0">
          <h2 className="truncate text-sm font-medium text-zinc-200">
            {tr('资源时间线', 'Asset timeline')} · {target.name}
          </h2>
          <div className="mt-0.5 font-mono text-[11px] text-zinc-500">
            {target.resource_code} · {target.site_code || '—'}
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-1">
          <Button variant="ghost" size="sm" onClick={() => setShowQr((v) => !v)}>
            {tr('二维码', 'QR code')}
          </Button>
          <Button variant="ghost" size="sm" aria-label={tr('关闭时间线', 'Close the timeline')} onClick={onClose}>
            <X size={14} />
          </Button>
        </div>
      </div>

      <div className="grid gap-4 md:grid-cols-[minmax(0,1fr)_240px]">
        <div className="min-w-0">
          <div className="mb-1 text-xs text-zinc-500">{tr('最近 6 小时趋势', 'Trend, last 6 hours')}</div>
          {metrics.length === 0 ? (
            <p className="text-[11px] text-zinc-600">
              {tr('该类型尚未登记指标，趋势不可用（先到「类型与指标字典」补指标）。',
                'No metric is registered for this type yet — add one under Types & metric dictionary.')}
            </p>
          ) : (
            <div className="flex flex-wrap items-center gap-3">
              <Select
                value={metricName}
                onValueChange={setMetricName}
                className="w-56"
                aria-label={tr('趋势指标', 'Trend metric')}
                options={metrics.map((m) => ({ value: m.metric_name, label: m.metric_name }))}
              />
              {trendError ? (
                <span className="text-[11px] text-amber-300">
                  {tr(`趋势取数失败：${trendError}`, `Trend query failed: ${trendError}`)}
                </span>
              ) : trend.length < 2 ? (
                <span className="text-[11px] text-zinc-600">
                  {tr('该窗口内样本不足，画不出曲线', 'Not enough samples in this window to draw a line')}
                </span>
              ) : (
                <Sparkline data={trend} width={180} height={36} ariaLabel={tr('指标趋势', 'Metric trend')} />
              )}
              <span className="text-[11px] text-zinc-600">
                {tr(`样本 ${trend.length} 点`, `${trend.length} points`)}
              </span>
            </div>
          )}

          <div className="mb-1 mt-4 text-xs text-zinc-500">{tr('状态与变更', 'Status and changes')}</div>
          {loading ? (
            <p className="text-[11px] text-zinc-600">{tr('加载中…', 'Loading…')}</p>
          ) : error ? (
            <p className="text-[11px] text-red-300">{errorText(error)}</p>
          ) : items.length === 0 ? (
            <p className="text-[11px] text-zinc-600">
              {tr('该资源还没有状态变迁或台账变更记录。', 'No status transition or ledger change recorded for this asset yet.')}
            </p>
          ) : (
            <ul className="max-h-64 space-y-1 overflow-auto text-[11px]">
              {items.map((it) => (
                <li key={it.key} className="flex gap-2 text-zinc-400">
                  <span className="w-28 shrink-0 text-zinc-500">{formatTime(it.at)}</span>
                  <span className={`w-16 shrink-0 ${it.kind === 'status' ? 'text-sky-300' : 'text-zinc-300'}`}>
                    {it.kind === 'status' ? tr('状态', 'Status') : tr('变更', 'Change')}
                  </span>
                  <span className="min-w-0 flex-1 break-words">
                    <span className="text-zinc-300">{it.title}</span>
                    {it.detail ? <span className="text-zinc-500"> · {it.detail}</span> : null}
                  </span>
                </li>
              ))}
            </ul>
          )}
        </div>

        <div className="min-w-0 text-[11px] text-zinc-500">
          <div className="text-xs text-zinc-500">{tr('当前状态', 'Current status')}</div>
          <div className="mt-1"><StatusChip status={target.status} /></div>
          <div className="mt-3 space-y-1">
            <div>{tr('可达性', 'Reachability')}：{target.reachability || '—'}</div>
            <div>{tr('健康', 'Health')}：{target.health || '—'}</div>
            <div>{tr('可用率', 'Availability')}：{target.availability || '—'}</div>
            <div>{tr('最近采集', 'Last seen')}：{formatTime(target.last_seen_at)}</div>
          </div>
        </div>
      </div>

      {showQr ? <QrPrintBlock resource={target} /> : null}
    </Card>
  );
}

/**
 * QrPrintBlock 是 T-28 的二维码打印块。
 *
 * 预览用列表行里已有的 resource_code（不调接口，预览不该留痕）；点打印才
 * 调 POST /resources/{id}/qrcode-print：那一次调用既取回服务端认可的码值，
 * 也记下一条审计。先留痕再开窗口，顺序不能反——窗口被拦截时至少要能说清
 * "这次没打成"，而不是记了一条从未发生的打印。
 */
export function QrPrintBlock({ resource }: { resource: MeResource }) {
  const { tr } = useI18n();
  const [preview, setPreview] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [printed, setPrinted] = useState(false);

  useEffect(() => {
    let alive = true;
    void QRCode.toDataURL(resource.resource_code, { margin: 1, width: 240, errorCorrectionLevel: 'M' })
      .then((url) => { if (alive) { setPreview(url); setError(''); } })
      .catch(() => { if (alive) setError(tr('二维码生成失败', 'Failed to render the QR code')); });
    return () => { alive = false; };
  }, [resource.resource_code, tr]);

  async function onPrint() {
    setBusy(true);
    setError('');
    try {
      const res = await printResourceQr(resource.id);
      const url = await QRCode.toDataURL(res.content, { margin: 1, width: 480, errorCorrectionLevel: 'M' });
      if (!printQrWindow(url, res.resource_code || res.content, resource.name)) {
        setError(tr('浏览器拦截了新窗口，请允许弹窗后重试。',
          'The browser blocked the print window — allow pop-ups for this site and retry.'));
        return;
      }
      setPrinted(true);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="mt-4 rounded border border-zinc-800/70 p-3">
      <div className="grid gap-4 sm:grid-cols-[160px_minmax(0,1fr)]">
        <div className="flex flex-col items-center gap-1">
          {preview ? (
            <img src={preview} alt={tr(`设备 ${resource.resource_code} 的二维码`, `QR code for ${resource.resource_code}`)}
              className="h-36 w-36 rounded bg-white p-1" />
          ) : (
            <div className="h-36 w-36 rounded border border-dashed border-zinc-700" />
          )}
          <div className="font-mono text-[11px] text-zinc-400">{resource.resource_code}</div>
        </div>
        <div className="min-w-0 text-[11px] text-zinc-500">
          <div className="text-xs text-zinc-400">{tr('二维码标签', 'QR label')}</div>
          <p className="mt-1">
            {tr('内容恒为资产编号，不随站点或名称改变；现场用企微扫码即可打开设备卡。',
              'The payload is always the asset code — it does not follow the site or name; scanning it in WeCom opens the device card.')}
          </p>
          <p className="mt-1">{tr('每次打印记一条审计（谁、何时、哪台设备）。',
            'Every print writes one audit event: who, when, which asset.')}</p>
          <div className="mt-2 flex items-center gap-2">
            <Button size="sm" disabled={busy} onClick={() => void onPrint()}>
              {busy ? tr('生成中…', 'Preparing…') : tr('打印', 'Print')}
            </Button>
            {printed ? <span className="text-emerald-300">{tr('已发送到打印机', 'Sent to the printer')}</span> : null}
          </div>
          {error ? <p className="mt-1 text-red-300">{error}</p> : null}
        </div>
      </div>
    </div>
  );
}

/** TimelineItem is one merged row; kind drives the label and colour. */
type TimelineItem = { key: string; at: string; kind: 'status' | 'audit'; title: string; detail: string };

/** statusPair resolves a status code to its [zh, en] label pair. */
function statusPair(code: string): [string, string] {
  return STATUS_LABELS[code] ?? [code, code];
}

/** mergeTimeline interleaves audit rows and status transitions, newest first. */
function mergeTimeline(timeline: ResourceTimeline | null, tr: Translator): TimelineItem[] {
  if (!timeline) return [];
  const out: TimelineItem[] = [];
  for (const h of timeline.status_history ?? []) {
    const from = h.from_status ? tr(...statusPair(h.from_status)) : '—';
    const to = tr(...statusPair(h.to_status));
    out.push({
      key: `s-${h.id}`, at: h.observed_at, kind: 'status',
      title: `${from} → ${to}`,
      detail: [h.reason_code, h.source].filter(Boolean).join(' · '),
    });
  }
  for (const a of timeline.audit ?? []) {
    out.push({
      key: `a-${a.id}`, at: a.occurred_at, kind: 'audit',
      title: a.action,
      detail: [a.status, a.user_email].filter(Boolean).join(' · '),
    });
  }
  out.sort((x, y) => Date.parse(y.at) - Date.parse(x.at));
  return out.slice(0, 40);
}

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
  return (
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
      {/* 语义说明是这一段的核心：标了维护既不会永久生效（要人工解除），解除后
          也不是立刻变在线。说反了会误导值班判断。 */}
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
  );
}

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
  /** Raw site tree — one fetch feeds the form picker, the tunnel filter and the grouping. */
  const [tree, setTree] = useState<Site[]>([]);
  const [page, setPage] = useState(0);
  const [pageSize] = useState(20);
  const [q, setQ] = useState('');
  const [type, setType] = useState('');
  const [status, setStatus] = useState('');
  const [subtype, setSubtype] = useState('');
  const [siteCode, setSiteCode] = useState('');
  /** groupBy only affects rendering of the current page, never the request. */
  const [groupBy, setGroupBy] = useState<'none' | 'tunnel'>('none');
  /** collapsedTunnels holds the group keys the operator folded away. */
  const [collapsedTunnels, setCollapsedTunnels] = useState<Record<string, boolean>>({});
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

  // 人工置态：面板针对一行，reason 与错误都留在面板里（失败时输入不丢）。
  const [statusTarget, setStatusTarget] = useState<MeResource | null>(null);
  const [statusReason, setStatusReason] = useState('');
  const [statusError, setStatusError] = useState('');
  const [statusBusy, setStatusBusy] = useState(false);

  // FR-303 资源时间线：状态变迁 + 台账变更 + 指标趋势。面板由资源名打开，
  // 不占操作列宽度（那一列 1280 下已经被量到 121px，再加一个图标会挤掉点位）。
  const [timelineTarget, setTimelineTarget] = useState<MeResource | null>(null);
  const [timeline, setTimeline] = useState<ResourceTimeline | null>(null);
  const [timelineError, setTimelineError] = useState<unknown>(null);
  const [timelineLoading, setTimelineLoading] = useState(false);
  const [metrics, setMetrics] = useState<MetricDef[]>([]);
  const [metricName, setMetricName] = useState('');
  const [trend, setTrend] = useState<number[]>([]);
  const [trendError, setTrendError] = useState('');

  // FR-104 发现候选：SNMP/LLDP 扫到的设备先落到候选表，人工确认后才进台账。
  // 提升是写路径，所以表单里 code/name/type/site 四项都必须明确填写。
  const [candidateOpen, setCandidateOpen] = useState(false);
  const [candidates, setCandidates] = useState<DiscoveryCandidate[]>([]);
  const [candidateError, setCandidateError] = useState<unknown>(null);
  const [candidateLoading, setCandidateLoading] = useState(false);
  const [promoteTarget, setPromoteTarget] = useState<DiscoveryCandidate | null>(null);
  const [promoteDraft, setPromoteDraft] = useState({ resource_code: '', name: '', resource_type: '', site_id: '' });
  const [promoteError, setPromoteError] = useState('');

  // 权限：/permissions/me 的 objs 里有没有 mechops:status:manual。视图还没
  // 取到或取失败时 hasObjAct 返回 true（fail-open）——「禁用」解释不了原因，
  // 而后端的 403 会明确说清；真正的拦截永远在服务端。
  const { view: mechopsPermissions } = useMechopsPermissions();
  const canSetManualStatus = hasObjAct(mechopsPermissions, MECHOPS_MANUAL_STATUS_OBJ_ACT);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await listResources({
        // q is trimmed here, in the export URL and in `narrowed` below: an
        // untrimmed value made the list return 0 rows for " 风机" while the
        // export returned matches, and the empty state then claimed
        // 「筛选无结果」 for a filter the export silently applied.
        page: page + 1, page_size: pageSize, q: q.trim() || undefined,
        resource_type: type || undefined, status: status || undefined,
        // The manager reads exactly `subtype` / `site_code` off the query
        // string (server/mechops/handler_resource.go listResources), so the
        // snake_case names here are the endpoint's contract, not a convention.
        subtype: subtype || undefined, site_code: siteCode || undefined,
      });
      setRows(res.items ?? []);
      setTotal(res.total ?? 0);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  }, [page, pageSize, q, type, status, subtype, siteCode]);

  useEffect(() => {
    void listResourceTypes({ page_size: 50 })
      .then((r) => setTypes(r.items ?? []))
      .catch(() => setTypes([]));
  }, []);

  // 点位候选：新建/编辑表单要选点位，而 site_id 是后端必填项。取不到时表单
  // 退化为手填 ID，不让一次失败把整页变成错误态。同一份树同时供隧道筛选与
  // 分组使用 —— 三者共用一次 HTTP 请求，不为了多一个下拉再打一遍。
  useEffect(() => {
    void siteTree(false)
      .then((r) => setTree(r.items ?? []))
      .catch(() => setTree([]));
  }, []);

  const sites = useMemo(() => flattenSites(tree), [tree]);
  const tunnelOptions = useMemo(() => collectTunnels(tree), [tree]);
  const tunnelOfSite = useMemo(() => tunnelIndexBySite(tree), [tree]);

  useEffect(() => { setPage(0); }, [q, type, status, subtype, siteCode]);
  useEffect(() => { void load(); }, [load]);
  // 置态面板打开时暂停轮询：否则轮询把行状态换掉，面板会中途从「标记维护」
  // 跳到「解除维护」，用户看到的按钮语义和他点开时不是同一件事。
  const polling = formMode === null && !importOpen && statusTarget === null;
  usePoll(load, 30000, polling);

  const typeOptions = useMemo(
    () => types.map((t) => ({ value: t.name, label: tr(t.display_name_zh, t.display_name_en) })),
    [types, tr],
  );

  // 子类型清单联动所选资源类型：catalog 里每个类型自带 subtype_defs_json，
  // 取回来只换显示名，选项集合本身以后端 catalog 为准。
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

  const tunnelFilterOptions = useMemo(
    () => tunnelOptions.map((t) => ({ value: t.code, label: `${t.label} (${t.code})` })),
    [tunnelOptions],
  );

  /**
   * changeType resets the subtype with the type. Keeping a stale `ventilation`
   * while the type flips to `network_device` would query a pair the catalog
   * never declared and silently return 0 rows.
   */
  function changeType(next: string) {
    setType(next);
    setSubtype('');
  }

  /** clearFilters resets all five filters the way the empty state promises. */
  function clearFilters() {
    setQ('');
    setType('');
    setStatus('');
    setSubtype('');
    setSiteCode('');
  }

  // 五个筛选变量（关键字 / 类型 / 状态 / 子类型 / 隧道）任一非空即视为"已
  // 筛选"，空结果按 no-result 呈现，而不是谎称台账为空（那样会提示用户去
  // 新增资产）。
  const narrowed = q.trim() !== '' || type !== '' || status !== '' || subtype !== '' || siteCode !== '';
  const listState = blockState({ error, rowCount: rows.length, loading, hasFilters: narrowed });

  // 分组只对**当前页**生效：后端分页、前端拿不到全量，所以说「本页按隧道
  // 分组」。组的顺序按组内第一台设备的出现顺序，不重排后端给的顺序。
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

  /** openStatusPanel targets one row for 标记维护 / 解除维护. */
  function openStatusPanel(row: MeResource) {
    setStatusTarget(row);
    setStatusReason('');
    setStatusError('');
    setNotice(null);
  }

  /**
   * openTimeline loads the merged audit + status history of one asset (FR-303).
   * The metric list comes from the type's dictionary: the trend can only plot a
   * metric the catalog knows, and an empty dictionary is a normal state on a
   * fresh type, not an error.
   */
  async function openTimeline(row: MeResource) {
    setTimelineTarget(row);
    setTimeline(null);
    setTimelineError(null);
    setTimelineLoading(true);
    setMetrics([]);
    setMetricName('');
    setTrend([]);
    setTrendError('');
    setNotice(null);
    try {
      const [tl, defs] = await Promise.all([
        auditByResource(row.id),
        listMetricDefs({ resource_type: row.resource_type, page: 1, page_size: 100 })
          .catch(() => null),
      ]);
      setTimeline(tl);
      const list = defs?.items ?? [];
      setMetrics(list);
      if (list.length > 0) setMetricName(list[0].metric_name);
    } catch (err) {
      setTimelineError(err);
    } finally {
      setTimelineLoading(false);
    }
  }

  /**
   * openCandidates loads the pending discovery candidates (FR-104). The panel is
   * a read-mostly view: promotion is the only write and it goes through the
   * promote endpoint, which refuses a candidate that was already promoted.
   */
  async function openCandidates() {
    setCandidateOpen(true);
    setPromoteTarget(null);
    setPromoteError('');
    setCandidateError(null);
    setCandidateLoading(true);
    try {
      const res = await listCandidates({ page: 1, page_size: 20, status: 'pending' });
      setCandidates(res.items ?? []);
    } catch (err) {
      setCandidateError(err);
    } finally {
      setCandidateLoading(false);
    }
  }

  /** openPromote seeds the promote form from the candidate's observed address. */
  function openPromote(c: DiscoveryCandidate) {
    setPromoteTarget(c);
    setPromoteError('');
    setPromoteDraft({
      // 候选只给了 IP/MAC，资产编号必须唯一且可读：用 IP 末段拼一个默认值，
      // 运维可以改；名称默认用 IP，避免一屏「未命名设备」。
      resource_code: `AUTO-${c.ip_address.replace(/\./g, '-')}`,
      name: c.ip_address,
      resource_type: types[0]?.name ?? '',
      site_id: '',
    });
  }

  async function submitPromote() {
    if (!promoteTarget) return;
    const d = promoteDraft;
    if (!d.resource_code.trim() || !d.name.trim() || !d.resource_type || !d.site_id.trim()) {
      setPromoteError(tr('资产编号、名称、类型、点位为必填项', 'resource_code, name, type and site_id are required'));
      return;
    }
    setBusy(true);
    setPromoteError('');
    try {
      await promoteCandidate(promoteTarget.id, {
        resource_code: d.resource_code.trim(),
        name: d.name.trim(),
        resource_type: d.resource_type,
        site_id: Number(d.site_id),
        ip: promoteTarget.ip_address,
      });
      setNotice({ tone: 'ok', text: tr(`候选 ${promoteTarget.ip_address} 已提升为资产`, `Candidate ${promoteTarget.ip_address} promoted to the ledger`) });
      setPromoteTarget(null);
      await openCandidates();
      await load();
    } catch (err) {
      setPromoteError(isConflict(err)
        ? tr('该候选已被提升，或资产编号已存在', 'The candidate is already promoted, or the resource code exists')
        : errorText(err));
    } finally {
      setBusy(false);
    }
  }

  // 趋势：选定指标后取最近 6 小时、60s 步长。失败只影响趋势区，时间线照常
  // 可读 —— 指标后端（Prometheus）和台账/审计库是两条独立依赖。
  useEffect(() => {
    if (!timelineTarget || !metricName) return;
    let alive = true;
    const to = new Date();
    const from = new Date(to.getTime() - 6 * 3600 * 1000);
    queryMetrics({
      resource_id: timelineTarget.id, metric_name: metricName,
      from: from.toISOString(), to: to.toISOString(), step: 60,
    })
      .then((res) => {
        if (!alive) return;
        const values = res.series?.[0]?.values ?? [];
        setTrend(values.map((v) => v.Value));
        setTrendError('');
      })
      .catch((err) => { if (alive) setTrendError(errorText(err)); });
    return () => { alive = false; };
  }, [timelineTarget, metricName]);

  function closeStatusPanel() {
    setStatusTarget(null);
    setStatusReason('');
    setStatusError('');
  }

  /**
   * submitManualStatus sends the one field the backend actually branches on.
   *
   * The next state is derived from the row as it is *now* (polling is paused
   * while the panel is open, but a manual refresh could still land): a row in
   * maintenance releases to `unknown`, everything else is marked maintenance.
   */
  async function submitManualStatus() {
    const target = statusTarget;
    if (!target) return;
    const reason = statusReason.trim();
    if (!reason) {
      // 后端 reason 为空直接 400；在这里先拦一下，不为了多一次网络往返把
      // 用户刚输入的内容丢掉。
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
      // 状态列立刻反映服务端返回的状态，不等下一轮轮询；随后 load() 拉全量
      // 真值（reachability / health / last_seen 也会一起更新）。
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

  /**
   * importFromCsv decides how a failed row is labelled: a CSV owns a header
   * line, so its file line is the data index + 1; a JSON array has no header
   * and keeps the raw index the manager reported.
   */
  const importFromCsv = importName.toLowerCase().endsWith('.csv');

  const resourceHead = [
    tr('资产编号', 'Code'), tr('名称', 'Name'), tr('类型', 'Type'), tr('子类型', 'Subtype'),
    tr('点位', 'Site'), tr('桩号', 'Stake'), tr('状态', 'Status'), tr('最近采集', 'Last seen'),
    tr('操作', 'Actions'),
  ];

  // 置态面板锁定的行可能已被刷新改过状态，按钮/标题语义按「现在」判断。
  const statusTargetLive = statusTarget
    ? (rows.find((r) => r.id === statusTarget.id)?.status ?? statusTarget.status)
    : '';
  const statusTargetReleasing = statusTargetLive === STATUS_MAINTENANCE;

  /** renderResourceRow draws one asset row; grouping needs it for every group. */
  function renderResourceRow(r: MeResource) {
    const label = RESOURCE_TYPE_LABELS[r.resource_type] ?? [r.resource_type, r.resource_type];
    // 子类型显示成中文名；catalog 里新加的未登记子类型退回原始 key，不吞掉。
    const subtypePair = SUBTYPE_LABELS[r.subtype];
    const inMaintenance = r.status === STATUS_MAINTENANCE;
    return (
      <tr key={r.id} className="border-b border-zinc-800/40 last:border-0">
        <td className="whitespace-nowrap px-3 py-2 font-mono text-xs text-zinc-300">{r.resource_code}</td>
        <td className="max-w-[220px] px-3 py-2 text-zinc-200">
          {/* 资源名就是「打开详情」的入口：操作列已经量到 121px，再加一个
              图标按钮会在 1280 下把点位列挤成两行。 */}
          <button
            type="button"
            onClick={() => void openTimeline(r)}
            title={tr('查看状态时间线与指标趋势', 'Open the status timeline and metric trend')}
            className="block max-w-full truncate text-left hover:text-sky-300 hover:underline"
          >
            {r.name}
          </button>
        </td>
        <td className="whitespace-nowrap px-3 py-2 text-zinc-300">{tr(label[0], label[1])}</td>
        <td className="whitespace-nowrap px-3 py-2 text-zinc-400">
          {r.subtype ? (subtypePair ? tr(subtypePair[0], subtypePair[1]) : r.subtype) : '—'}
        </td>
        <td className="px-3 py-2 text-zinc-400">{r.site_code}</td>
        <td className="px-3 py-2 text-zinc-400">{r.stake_number || '—'}</td>
        <td className="px-3 py-2"><StatusChip status={r.status} /></td>
        <td className="whitespace-nowrap px-3 py-2 text-xs text-zinc-500">{formatTime(r.last_seen_at)}</td>
        <td className="sticky right-0 w-px whitespace-nowrap bg-zinc-950 px-3 py-2 text-left">
          {/* 三个图标按钮比原来多一个，px-1.5 是量出来的：默认 px-2.5 时操作
              列占 145px，1280 视口下浏览器从「点位」列拿走 22px，G3-YTS 被折
              成「G3- / YTS」两行（行高 61→73）；收到 px-1.5 后操作列 121px、
              点位列回到 84px 单行、表格仍然 boxOverflow=0。27×28px 的点击区域
              仍高于 24×24 的下限。 */}
          <div className="flex gap-1">
            {/* 人工置态：维护中的行给「解除维护」，其余给「标记维护」。标签带
                资产编号，否则一屏二十行会有二十个同名按钮，读屏和测试都无从
                区分是哪台设备。 */}
            <Button
              variant="ghost"
              size="sm"
              className="px-1.5"
              disabled={!canSetManualStatus}
              title={canSetManualStatus
                ? undefined
                : tr('当前账号没有 mechops:status:manual 权限', 'This account lacks the mechops:status:manual grant')}
              aria-label={inMaintenance
                ? tr(`解除维护 ${r.resource_code}`, `End maintenance for ${r.resource_code}`)
                : tr(`标记维护 ${r.resource_code}`, `Mark ${r.resource_code} under maintenance`)}
              onClick={() => openStatusPanel(r)}
            >
              {inMaintenance ? <RotateCcw size={13} /> : <Wrench size={13} />}
            </Button>
            <Button variant="ghost" size="sm" className="px-1.5" aria-label={tr('编辑资产', 'Edit asset')} onClick={() => openEdit(r)}>
              <Pencil size={13} />
            </Button>
            <Button variant="ghost" size="sm" className="px-1.5" aria-label={tr('停用并退役', 'Retire')} onClick={() => void remove(r)}>
              <Trash2 size={13} />
            </Button>
          </div>
        </td>
      </tr>
    );
  }

  return (
    <div className="flex min-h-0 w-full min-w-0 flex-col overflow-y-auto">
      <PageHeader
        title={tr('资产台账', 'Asset ledger')}
        subtitle={tr('设备即监控对象：点位、厂商、质保、采集归属', 'Every asset is a monitored object: site, vendor, warranty, edge binding')}
        actions={
          <>
            <Button variant="ghost" onClick={() => {
              window.location.href = resourcesExportUrl({
                resource_type: type || undefined,
                subtype: subtype || undefined,
                status: status || undefined,
                site_code: siteCode || undefined,
                q: q.trim() || undefined,
              });
            }}>
              {tr('导出 CSV', 'Export CSV')}
            </Button>
            <Button variant="ghost" onClick={() => void load()}>
              <RefreshCw size={14} className="mr-1" />{tr('刷新', 'Refresh')}
            </Button>
            <Button variant="ghost" onClick={() => { setImportOpen((v) => !v); setImportReceipt(null); setImportError(''); }}>
              <Upload size={14} className="mr-1" />{tr('批量导入', 'Import')}
            </Button>
            <Button variant="ghost" onClick={() => void openCandidates()}>
              <Radar size={14} className="mr-1" />{tr('发现候选', 'Discovered')}
            </Button>
            <Button onClick={openCreate}>
              <Plus size={14} className="mr-1" />{tr('新增资产', 'New asset')}
            </Button>
          </>
        }
        extra={
          <div className="flex flex-wrap items-center gap-2">
            <SearchInput value={q} onChange={setQ} label={tr('搜索名称 / 资产编号', 'Search name or code')} />
            <Select value={type} onValueChange={changeType} options={[{ value: '', label: tr('全部类型', 'All types') }, ...typeOptions]} className="w-40" aria-label={tr('类型', 'Type')} />
            {/* 子类型选项跟着类型走：没有选类型时禁用，避免出现一张所有类型
                子类型混在一起的下拉（后端也不接受跨类型的子类型过滤）。 */}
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
              ]}
              className="w-36"
              aria-label={tr('状态', 'Status')}
            />
            {/* 隧道选项带层级路径：不同路段上的同名隧道靠前缀区分。 */}
            <Select
              value={siteCode}
              onValueChange={setSiteCode}
              disabled={tunnelFilterOptions.length === 0}
              options={[{ value: '', label: tr('全部隧道', 'All tunnels') }, ...tunnelFilterOptions]}
              className="w-56"
              aria-label={tr('隧道', 'Tunnel')}
            />
            {/* 只在真的有结果时提供快捷清除；筛到 0 条时由空态卡片接手，
                同屏不出现两个同名的「清除筛选」。 */}
            {narrowed && listState === 'ready' ? (
              <Button variant="ghost" size="sm" onClick={clearFilters}>
                <X size={13} className="mr-1" />{tr('清除筛选', 'Clear filters')}
              </Button>
            ) : null}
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

        {/* 发现候选（FR-104）：SNMP/LLDP 扫到的设备先确认，再进台账。 */}
        {candidateOpen ? (
          <DiscoveryCandidatesPanel
            candidates={candidates}
            loading={candidateLoading}
            error={candidateError}
            target={promoteTarget}
            draft={promoteDraft}
            setDraft={setPromoteDraft}
            promoteError={promoteError}
            busy={busy}
            types={types}
            siteOptions={sites}
            onPromote={openPromote}
            onSubmit={() => void submitPromote()}
            onCancelPromote={() => { setPromoteTarget(null); setPromoteError(''); }}
            onReload={() => void openCandidates()}
            onClose={() => { setCandidateOpen(false); setPromoteTarget(null); }}
          />
        ) : null}

        {/* 资源时间线（FR-303）：状态变迁 + 台账变更 + 指标趋势。 */}
        {timelineTarget ? (
          <ResourceTimelinePanel
            target={timelineTarget}
            timeline={timeline}
            loading={timelineLoading}
            error={timelineError}
            metrics={metrics}
            metricName={metricName}
            setMetricName={setMetricName}
            trend={trend}
            trendError={trendError}
            onClose={() => { setTimelineTarget(null); setTimeline(null); setTimelineError(null); }}
          />
        ) : null}

        {/* 人工置态面板：与新增/编辑、导入面板同一位置、同一卡片形态。 */}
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

        {/* 分组只重排**当前页**：后端分页，前端手上没有全量，所以每种分组
            样式都在同一行里写明「本页」，避免被当成全量已分组。 */}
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
            <div className="flex shrink-0 items-center gap-2">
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
            </div>
          </div>
        ) : null}

        {listState === 'ready' ? (
          <MeTable stickyActions head={resourceHead}>
            {groupBy === 'tunnel'
              ? tunnelGroups.map((group) => {
                const folded = collapsedTunnels[group.key] === true;
                return (
                  <Fragment key={group.key === '' ? '__no-tunnel__' : group.key}>
                    <tr className="border-b border-zinc-800/60 bg-zinc-900/60">
                      <td colSpan={resourceHead.length} className="px-3 py-2">
                        {/* 名字和台数都靠左挤在一起：表格 min-w-[720px]，把台数
                            推到行尾会让 390/1280 下都要横向滚动才看得到，
                            分组标题就只剩半个信息。 */}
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
        ) : listState === 'loading' ? null : (
          <PageEmpty
            reason={listState}
            // 让卡片能区分「确定性拒绝」（400，服务端已说明原因，重试无用）与
            // 「暂时失败」；拒绝时卡片自己换成服务端原文并去掉重试按钮。
            error={error}
            title={listState === 'empty' ? tr('暂无资产', 'No assets yet') : undefined}
            hint={listState === 'empty'
              ? tr('新增单条资产，或从资产系统批量导入', 'Create one asset or import a batch from the asset system')
              : listState === 'no-result' ? tr('清除筛选条件后重试', 'Clear the filters and retry') : undefined}
            action={listState === 'error' || listState === 'forbidden'
              ? <Button onClick={() => void load()}>{tr('重试', 'Retry')}</Button>
              : listState === 'empty'
                ? <Button onClick={openCreate}><Plus size={14} className="mr-1" />{tr('新增资产', 'New asset')}</Button>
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
          onPageChange={setPage}
        />
      </div>
    </div>
  );
}
