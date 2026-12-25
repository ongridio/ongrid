// mechops API client — 高速公路机电运维统一监控 (模块代号 mechops).
// All calls go through request<T> so the bearer token, Accept-Language and
// 401-refresh behaviour stay identical to the rest of the SPA.
import { request } from './client';
import { downloadFile } from '@/lib/download';

export type Page<T> = { items: T[]; total: number };

export type ResourceType = {
  id: number;
  name: string;
  display_name_zh: string;
  display_name_en: string;
  category: 'it_infra' | 'field_device' | 'facility';
  icon_key: string;
  status_source: string;
  spec_schema_json: string;
  subtype_defs_json: string;
  builtin: boolean;
  enabled: boolean;
  sort_order: number;
};

export type MetricDef = {
  id: number;
  resource_type: string;
  metric_name: string;
  source_field: string;
  value_type: string;
  unit: string;
  direction: string;
  enabled: boolean;
};

export type Site = {
  id: number;
  site_code: string;
  name_zh: string;
  name_en: string;
  site_type: string;
  parent_id?: number;
  section_code: string;
  stake_number: string;
  dom: string;
  route_seq?: number;
  enabled: boolean;
  // sort_order / layout_x / layout_y exist on the model (resource.go Site);
  // only sort_order is editable through PATCH /sites/{id}.
  sort_order?: number;
  resource_count?: number;
  children?: Site[];
};

export type MeResource = {
  id: number;
  resource_code: string;
  name: string;
  resource_type: string;
  subtype: string;
  site_id: number;
  site_code: string;
  section_code: string;
  dom: string;
  edge_id?: number;
  collect_target_id?: number;
  status: string;
  reachability: string;
  health: string;
  availability: string;
  last_seen_at?: string;
  ip: string;
  port?: number;
  protocol: string;
  vendor: string;
  model: string;
  serial_no: string;
  owner_team: string;
  stake_number: string;
  maintenance_vendor?: string;
  manufacturer?: string;
  install_date?: string;
  warranty_until?: string;
  labels_json?: string;
  // v1.1 read-model: collect binding state on the ledger row (empty = unbound).
  collect_state?: string;
  collect_failure_reason?: string;
  collect_last_at?: string;
  last_scanned_at?: string;
  last_scanned_by?: string;
  lifecycle_state?: string;
  props_json: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
  status_detail?: StatusCurrent;
  // ---- FR-108 省标元数据（全部可选：老后端不返回时页面按「—」显示）----
  //
  // 主码 `resource_code` 是省标拼接码 `{system}-{equ}-{position}-{seq4}`；
  // `legacy_code` 是换码前的原平台编码（过渡期双码查询用，扫码命中它时后端会
  // 回 `legacy_matched`）。`std_status` 是**派生只读**（1 正常 / 2 故障 / 3 报废），
  // 库里没有这一列，所以它不会出现在任何写请求里。
  legacy_code?: string;
  equip_name_code?: string;
  equip_position_code?: string;
  equip_position?: string;
  longitude?: number;
  latitude?: number;
  std_status?: string;
  /** code_state: approved（缺省，已赋码）/ pending（待审批赋码的草稿）。 */
  code_state?: string;
  code_request_id?: number;
  /** 扫码按旧码命中时为 true（GET /scan/{code} 的双码查询标记）。 */
  legacy_matched?: boolean;
};

/** isPendingCodeDraft 判断一条资源是不是「未审批赋码的草稿」（R-109-4）。 */
export function isPendingCodeDraft(r: Pick<MeResource, 'code_state'> | null | undefined): boolean {
  if (!r) return false;
  return (r.code_state ?? 'approved') === 'pending';
}

// ---------------------------------------------------------------------------
// FR-102 生命周期与变更事件
//
// 六态与迁移表镜像 model/mechops/resource.go：前端只用它决定「面板里给哪些
// 下一步可选项」，真正的裁决（非法迁移 409、退役无理由 400）永远在后端。
// ---------------------------------------------------------------------------
export const LIFECYCLE_LABELS: Record<string, [string, string]> = {
  planning: ['规划中', 'Planning'],
  purchased: ['已采购', 'Purchased'],
  installed: ['已安装', 'Installed'],
  in_service: ['在役', 'In service'],
  maintenance: ['检修中', 'Maintenance'],
  retired: ['已退役', 'Retired'],
};

export const LIFECYCLE_ORDER = ['planning', 'purchased', 'installed', 'in_service', 'maintenance', 'retired'] as const;

export const LIFECYCLE_TRANSITIONS: Record<string, string[]> = {
  planning: ['purchased', 'retired'],
  purchased: ['installed', 'retired'],
  installed: ['in_service', 'retired'],
  in_service: ['maintenance', 'retired'],
  maintenance: ['in_service', 'retired'],
  retired: [],
};

export type ResourceLifecycleResult = {
  resource: MeResource;
  from: string;
  to: string;
  detached_fas?: string[];
  warnings?: string[];
  disabled_targets?: number;
};

export const setResourceLifecycle = (id: number, body: { lifecycle_state: string; reason: string }) =>
  request<ResourceLifecycleResult>('PATCH', `${base}/resources/${id}/lifecycle`, body);

export type AssetChangeType = 'replace' | 'migrate' | 'upgrade' | 'reconfig' | 'retire';

export const CHANGE_TYPE_LABELS: Record<string, [string, string]> = {
  replace: ['换机', 'Replace'],
  migrate: ['迁移', 'Migrate'],
  upgrade: ['升级', 'Upgrade'],
  reconfig: ['改配置', 'Reconfigure'],
  retire: ['退役', 'Retire'],
};

export const VERIFY_STATE_LABELS: Record<string, [string, string]> = {
  pending: ['验证中', 'Pending'],
  passed: ['验证通过', 'Passed'],
  failed: ['验证未通过', 'Failed'],
};

export type AssetChange = {
  id: number;
  change_code: string;
  change_type: AssetChangeType;
  old_resource_id?: number;
  new_resource_id?: number;
  reason: string;
  downtime_minutes?: number;
  verification_state: 'pending' | 'passed' | 'failed';
  verification_json?: string;
  occurred_at: string;
  created_by?: number;
  created_at?: string;
};

export type AssetChangeInput = {
  change_type: AssetChangeType;
  new_resource_id?: number;
  reason?: string;
  downtime_minutes?: number;
};

export const listResourceChanges = (id: number, p: Record<string, string | number | undefined> = {}) =>
  request<Page<AssetChange>>('GET', `${base}/resources/${id}/changes${qs(p)}`);
export const createResourceChange = (id: number, body: AssetChangeInput) =>
  request<AssetChange>('POST', `${base}/resources/${id}/changes`, body);

export type StatusCurrent = {
  resource_id: number;
  status: string;
  reachability: string;
  health: string;
  availability: string;
  reason_code: string;
  reason_detail: string;
  source: string;
  observed_at: string;
  last_change_at: string;
  consecutive_failures: number;
  generation: number;
};

export type CollectProfile = {
  id: number;
  profile_code: string;
  name: string;
  resource_type: string;
  adapter_key: string;
  protocol: string;
  interval_seconds: number;
  timeout_ms: number;
  retry_max: number;
  spec_json: string;
  enabled: boolean;
  version: number;
};

export type CollectTarget = {
  id: number;
  profile_id: number;
  resource_id?: number;
  edge_id: number;
  target_key: string;
  endpoint: string;
  state: string;
  enabled: boolean;
  generation: number;
  last_collect_at?: string;
  last_error: string;
  last_failure_reason?: string;
};

export type CollectHealth = {
  target_id: number;
  target_key: string;
  edge_id: number;
  state: string;
  last_error: string;
  last_collect_at?: string;
  collect_lag_seconds: number;
};

export type AlertLevel = {
  level_code: 'P1' | 'P2' | 'P3' | 'P4';
  name_zh: string;
  name_en: string;
  mapped_severity: string;
  priority: number;
  color_token: string;
  default_sla_minutes: number;
  // 目录行带渠道与升级策略（FR-401）：{"after_minutes":30,"to_level":"P1"}，
  // 空对象表示该级别不自动升级。
  notify_channels_json: string;
  escalation_policy_json: string;
  enabled: boolean;
};

// RuleTemplate mirrors model/mechops/alert.go:RuleTemplate field for field.
// The @/api type used to carry only the subset the alert console read, which
// left the rule-template editor unable to round-trip condition_json,
// join_mode, suppress_key, scope_type, notify_channel_ids_json,
// default_actions_json and runbook_ref — the seven fields that decide how the
// compiled rule notifies and de-duplicates.
export type RuleTemplate = {
  id: number;
  template_code: string;
  name_zh: string;
  name_en: string;
  resource_type: string;
  level_code: string;
  metric_name: string;
  expr_template: string;
  condition_json: string;
  eval_window_seconds: number;
  for_duration_seconds: number;
  debounce_seconds: number;
  join_mode: string;
  suppress_key: string;
  mapped_severity: string;
  notify_channel_ids_json: string;
  annotations_json: string;
  runbook_ref: string;
  default_actions_json: string;
  scope_type: string;
  /** Set by POST /rule-templates/{id}/instantiate; nil means "never dispatched". */
  generated_rule_id?: number | null;
  enabled: boolean;
  version: number;
};

export type CompiledRule = {
  rule_key: string;
  kind: string;
  name: string;
  source_type: string;
  join_mode: string;
  expr: string;
  conditions_json: unknown;
  severity: string;
  labels_json: unknown;
  annotations_json: unknown;
  notify_channel_ids_json: string;
  notify_window_seconds: number;
  notify_min_fires: number;
  scope_type: string;
  enabled: boolean;
  runbook_url: string;
};

export type Incident = {
  id: number;
  title: string;
  rule: string;
  rule_name: string;
  severity: string;
  status: string;
  summary: string;
  dedupe_key: string;
  labels_json: string;
  event_count: number;
  first_fired_at: string;
  last_fired_at: string;
  acknowledged_at?: string;
  resolved_at?: string;
  silenced_until?: string;
};

export type AlertEvent = {
  id: number;
  incident_id: number;
  event_type: string;
  status_after: string;
  severity: string;
  title: string;
  message: string;
  actor_type: string;
  occurred_at: string;
};

export type WorkOrder = {
  id: number;
  order_no: string;
  title: string;
  primary_resource_id: number;
  resource_ids_json: string;
  incident_id?: number;
  /** Set when the order came from a failed inspection item (T-35). Unique per run. */
  inspection_run_id?: number;
  level_code: string;
  status: string;
  assignee_id?: number;
  assignee_team: string;
  section_code: string;
  site_code: string;
  fault_started_at?: string;
  acknowledged_at?: string;
  resolved_at?: string;
  closed_at?: string;
  root_cause: string;
  resolution: string;
  review_json: string;
  created_at: string;
  /**
   * r44 / P2-11：建单 409 `mechops.order_duplicate` 的出口。
   *
   * 这两个键**只出现在请求体**里（服务端读 `orderCreateBody.Force` /
   * `DedupeBypassReason`），不会出现在响应里 —— 放在这里是因为 `createOrder`
   * 的入参类型就是 `Partial<WorkOrder>`，加可选键是零改动的透传。
   * 理由必须 ≥4 个字，否则 400（"必须真的写点什么"）。
   */
  force?: boolean;
  dedupe_bypass_reason?: string;
};

export type WorkOrderEvent = {
  id: number;
  order_id: number;
  event_type: string;
  from_status: string;
  to_status: string;
  actor_name: string;
  source: string;
  note: string;
  created_at: string;
};

export type AuditRow = {
  id: number;
  occurred_at: string;
  user_email: string;
  action: string;
  resource_type: string;
  resource_id: string;
  status: string;
  dom: string;
  trace: string;
};

export type ViewTemplate = {
  id: number;
  template_code: string;
  name_zh: string;
  name_en: string;
  scope: string;
  resource_type: string;
  layout_json: string;
  panel_defs_json: string;
  filter_schema_json: string;
  refresh_interval_seconds: number;
  icon_key: string;
  enabled: boolean;
  version: number;
};

export type Overview = {
  kpi: Record<string, number>;
  by_type: { resource_type: string; total: number; online: number; degraded: number; offline: number; unknown: number; retired?: number }[];
  by_status: { status: string; count: number }[];
  computed_at: string;
};

export type ScreenSite = {
  site_id: number;
  site_code: string;
  name_zh: string;
  name_en: string;
  site_type: string;
  section_code: string;
  route_seq?: number;
  layout_x?: number;
  layout_y?: number;
  total: number;
  online: number;
  degraded: number;
  offline: number;
  unknown: number;
  maintenance: number;
  status: string;
};

export type ScreenPayload = {
  kpi: Record<string, number>;
  segments: Overview['by_type'];
  alerts: Incident[];
  orders: WorkOrder[];
  // 路网态势示意（FR-802）：后端按 section + route_seq 排好序，前端不再重排。
  topology: ScreenSite[];
  topology_total: number;
  computed_at: string;
  degraded: boolean;
};

// ---------------------------------------------------------------------------
// T-22 一屏统管的 FA 层（/views/screen/fas）
// ---------------------------------------------------------------------------

export type ScreenFAMember = {
  resource_id: number;
  resource_code: string;
  name: string;
  resource_type: string;
  role: string;
  redundancy_group?: string;
  status: string;
  stake_number?: string;
};

export type ScreenFA = {
  id: number;
  fa_code: string;
  fa_type: string;
  name_zh: string;
  name_en: string;
  pattern: string;
  fa_level: number;
  site_id: number;
  site_code: string;
  section_code: string;
  state: string;
  state_reason?: string;
  criticality_weight: number;
  stake_number?: string;
  members: ScreenFAMember[];
};

export type ScreenFASite = {
  site_id: number;
  site_code: string;
  name_zh: string;
  name_en: string;
  site_type: string;
  section_code: string;
};

export type ScreenFAPayload = {
  items: ScreenFA[];
  sites: ScreenFASite[];
  total: number;
  returned: number;
  notes?: string[];
  computed_at: string;
};

export type PermissionView = {
  doms: string[];
  /**
   * objs 是**按中心取并集**的键集合（44 键之内），**不是授权凭据**。
   *
   * 在 A 中心是 S、在 B 中心是 F 的人，objs 里同时有 S 与 F 的键 —— 这**不等于**
   * "他能在任一中心做任何一件事"：每个请求仍然按它自己那个对象的中心裁决。
   * 前端拿它只能回答"这个按钮该不该出现在这一页"，最终裁决永远在服务端的 403。
   * （设计 §4.5 强注；把它当授权凭据会在下一次多中心改造时变成越权。）
   */
  objs: string[];
  menu: { key: string; path: string; obj_act: string; can_read: boolean; can_write: boolean }[];
  /**
   * 便捷主角色：所有中心的角色唯一时给该值；混合角色时是空串。
   *
   * ⚠️ 不要用它判按钮 —— 混合角色时它是 ""，会让所有按钮消失。判按钮用 objs
   * （hasObjAct）；要显示"我是什么角色"用 roles（权威）。
   */
  role?: string;
  /** 权威：中心 → 角色的映射（混合角色时每个中心各一条）。 */
  roles?: Record<string, string>;
  /** = 不同角色的种类 > 1。为真时前端应显示「多中心」样式，而不是死盯 role。 */
  mixed_roles?: boolean;
  /**
   * 按中心的键集合（QA-2）：centre → 该中心上被允许的 obj:act。
   *
   * 语义与 `objs` 同源：**仍然是「这个按钮该不该出现」，不是授权凭据** —— 最终
   * 裁决永远在服务端。区别只在于求值范围：`objs` 是各中心的**并集**，这里是
   * **单个中心**。判"某台设备的按钮"时用对象自己的 `dom` 问它（`hasObjActForDom`）。
   *
   * 三种情况字段不出现（`omitempty`）：超管（roles 为空）、单值回退（off 档老
   * scope）、老后端（r48 不认识这个字段）。此时 `hasObjActForDom` 自动退回并集，
   * 观感与今天逐字节一致。
   */
  objs_by_dom?: Record<string, string[]>;
};

const base = '/mechops';

function qs(params: Record<string, string | number | undefined | null>): string {
  const sp = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== null && v !== '') sp.set(k, String(v));
  }
  const s = sp.toString();
  return s ? `?${s}` : '';
}

// --- catalog & ledger ---
export const listResourceTypes = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<ResourceType>>('GET', `${base}/resource-types${qs(p)}`);
export const createResourceType = (body: Partial<ResourceType>) =>
  request<ResourceType>('POST', `${base}/resource-types`, body);
export const updateResourceType = (name: string, body: Partial<ResourceType>) =>
  request<ResourceType>('PATCH', `${base}/resource-types/${name}`, body);
export const validateResourceType = (type_name: string, sample: string) =>
  request<{ valid: boolean; errors: string[] }>('POST', `${base}/resource-types/validate`, { type_name, sample });

export const listMetricDefs = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<MetricDef>>('GET', `${base}/metric-defs${qs(p)}`);
export const createMetricDef = (body: Partial<MetricDef>) =>
  request<MetricDef>('POST', `${base}/metric-defs`, body);

// EP-1 companion counts for one resource type (HLD 8.3 「缺口提示」). Composed
// from the five list endpoints the API already exposes — the 78-endpoint set is
// frozen, so this adds no route. `page_size: 1` because only `total` is used.
export type TypeCoverage = {
  metric_defs: number;
  rule_templates: number;
  view_templates: number;
  collect_profiles: number;
  resources: number;
};

export async function listResourceTypeCoverage(resourceType: string): Promise<TypeCoverage> {
  const [metrics, rules, views, profiles, resources] = await Promise.all([
    listMetricDefs({ resource_type: resourceType, page: 1, page_size: 1 }),
    listRuleTemplates({ resource_type: resourceType, page: 1, page_size: 1 }),
    listViews({ resource_type: resourceType, page: 1, page_size: 1 }),
    listProfiles({ resource_type: resourceType, page: 1, page_size: 1 }),
    listResources({ resource_type: resourceType, page: 1, page_size: 1 }),
  ]);
  return {
    metric_defs: metrics.total,
    rule_templates: rules.total,
    view_templates: views.total,
    collect_profiles: profiles.total,
    resources: resources.total,
  };
}

export const listSites = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<Site>>('GET', `${base}/sites${qs(p)}`);
export const siteTree = (includeCounts = true) =>
  request<{ items: Site[] }>('GET', `${base}/sites/tree${qs({ include_counts: includeCounts ? 1 : 0 })}`);
export const createSite = (body: Partial<Site>) => request<Site>('POST', `${base}/sites`, body);
export const updateSite = (id: number, body: Partial<Site>) => request<Site>('PATCH', `${base}/sites/${id}`, body);
export const deleteSite = (id: number) => request<{ ok: boolean }>('DELETE', `${base}/sites/${id}`);

export const listResources = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<MeResource>>('GET', `${base}/resources${qs(p)}`);
export const getResource = (id: number) => request<MeResource>('GET', `${base}/resources/${id}`);

// T-28 二维码：打印一次记一条审计。content 由服务端返回，前端不用自己拼
// resource_code —— 编号规则变了，两边各拼一次就会印出一批扫不开的标签。
export const printResourceQr = (id: number) =>
  request<{ content: string; resource_code: string; resource_id: number }>(
    'POST', `${base}/resources/${id}/qrcode-print`);

// 扫码入口：内容恒为 resource_code，未命中 404。
export const scanResource = (code: string) =>
  request<MeResource>('GET', `${base}/scan/${encodeURIComponent(code)}`);
export const createResource = (body: Partial<MeResource>) => request<MeResource>('POST', `${base}/resources`, body);
export const updateResource = (id: number, body: Partial<MeResource> & { clear_fields?: string[] }) =>
  request<MeResource>('PATCH', `${base}/resources/${id}`, body);
export const deleteResource = (id: number) => request<{ ok: boolean }>('DELETE', `${base}/resources/${id}`);

// v1.1: 360° drawer context (FA / open alerts / in-flight orders / collect).
export type ResourceCollectInfo = {
  target_id: number;
  edge_id: number;
  profile_id?: number;
  state: string;
  enabled: boolean;
  endpoint?: string;
  last_collect_at?: string;
  last_error?: string;
  failure_reason?: string;
};
export type ResourceContextFA = {
  id: number;
  fa_code: string;
  fa_type: string;
  state: string;
  member_role?: string;
  redundancy_group?: string;
  weight?: number;
};
export type ResourceContextAlert = {
  id: number;
  title: string;
  level_code: string;
  severity: string;
  status: string;
  last_fired_at: string;
};
export type ResourceContextOrder = {
  id: number;
  order_no: string;
  title: string;
  status: string;
  level_code: string;
  created_at: string;
};
export type ResourceContext = {
  resource: MeResource;
  fa: ResourceContextFA[];
  open_alerts: number;
  alerts: ResourceContextAlert[];
  open_orders: number;
  orders: ResourceContextOrder[];
  collect?: ResourceCollectInfo;
};
export const getResourceContext = (id: number) =>
  request<ResourceContext>('GET', `${base}/resources/${id}/context`);

export type LifecycleFAImpact = {
  id: number;
  fa_code: string;
  state: string;
  member_count: number;
  min_required: number;
  will_detach: boolean;
};
export type LifecycleTargetImpact = {
  id: number;
  target_key: string;
  edge_id: number;
  state: string;
  enabled: boolean;
};
export type LifecycleImpact = {
  fas: LifecycleFAImpact[];
  collect_targets: LifecycleTargetImpact[];
  open_orders: number;
  open_alerts: number;
};
export const getResourceLifecycleImpact = (id: number) =>
  request<LifecycleImpact>('GET', `${base}/resources/${id}/lifecycle-impact`);

export type ResourceCompletenessField = {
  field: string;
  missing: number;
  total: number;
  pct: number;
};
export type ResourceCompleteness = {
  total: number;
  fields: ResourceCompletenessField[];
};
export const getResourceCompleteness = () =>
  request<ResourceCompleteness>('GET', `${base}/resources/completeness`);

/**
 * ResourceOpsSummary is GET /resources/ops-summary（r44 / P1-02 / D-7）——
 * 台账健康条的**一次**聚合，取代此前并发发出的 3 个 `page_size=1` 请求
 * （那 3 个请求天然不同时点，r43 上出现过"健康条 24、直接查 API 是 21"）。
 *
 * 12 个数字出自同一次快照，两条恒等式恒成立（后端 store 层单测钉住）：
 *   collecting + collect_failed + collect_stopped + collect_unbound + retired == total
 *   collect_bound == collecting + collect_failed + collect_stopped
 *
 * 口径（r44 §2.3）：`collect_*` 四个计数与 `not_in_fa` **默认在役**（排除
 * retired）；`total` 与 `retired` 是全量（含退役）。所以"未纳采 122（退役 5）"
 * 读作"在役未纳采 122，另有 5 台退役"。
 */
export type ResourceOpsSummary = {
  total: number;
  retired: number;
  /** 退役但仍挂着采集目标（当前数据应为 0；非 0 时前端要多渲染一段）。 */
  retired_bound: number;
  collecting: number;
  collect_failed: number;
  collect_stopped: number;
  /** 已纳采 = collecting + collect_failed + collect_stopped（派生值，只作说明）。 */
  collect_bound: number;
  collect_unbound: number;
  not_in_fa: number;
  has_open_order: number;
  has_open_alert: number;
  warranty_expired: number;
};

export const getResourceOpsSummary = () =>
  request<ResourceOpsSummary>('GET', `${base}/resources/ops-summary`);
export const importResources = (rows: Partial<MeResource>[]) =>
  request<{ created: number; skipped: number; errors: { row: number; field: string; message: string }[] }>(
    'POST', `${base}/resources/import`, { rows });
export const resourcesExportUrl = (p: Record<string, string | number | undefined> = {}) =>
  `/api/v1${base}/resources/export${qs(p)}`;
/**
 * exportResourcesCsv downloads the filtered ledger with the same bearer token
 * as every other API call. The old `window.location.href = resourcesExportUrl()`
 * path navigated to the API without an Authorization header and landed on 401.
 */
export const exportResourcesCsv = (p: Record<string, string | number | undefined> = {}) =>
  downloadFile(`${base}/resources/export${qs(p)}`, 'mechops-resources.csv');
// 「发现候选转台账」（扫描候选清单 + 提升为资产）已随 PRD-001 代码对齐整条下线：
// 说明书全文没有 discovery 概念，FR-102 只写"变更后自动验证可达性/点表 diff/冒烟"。
// 平台域的设备发现候选仍在 web/src/api/devices.ts 里，那是设备域的能力，与本页无关。
// （注释刻意不写端点字面量：验收那几条 grep 必须为 0，留一条路径在注释里会把
//  门禁读成"没删干净"。）

// --- collection ---
export const listProfiles = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<CollectProfile>>('GET', `${base}/collect/profiles${qs(p)}`);
export const createProfile = (body: Partial<CollectProfile>) =>
  request<CollectProfile>('POST', `${base}/collect/profiles`, body);
export const updateProfile = (id: number, body: Partial<CollectProfile>) =>
  request<CollectProfile>('PATCH', `${base}/collect/profiles/${id}`, body);
export const deleteProfile = (id: number) => request<{ ok: boolean }>('DELETE', `${base}/collect/profiles/${id}`);
export const listTargets = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<CollectTarget>>('GET', `${base}/collect/targets${qs(p)}`);
export const createTarget = (body: Partial<CollectTarget>) =>
  request<CollectTarget>('POST', `${base}/collect/targets`, body);
export const deleteTarget = (id: number) => request<{ ok: boolean }>('DELETE', `${base}/collect/targets/${id}`);
export const testTarget = (id: number) =>
  request<{ reachable: boolean; latency_ms: number; error?: string }>('POST', `${base}/collect/targets/${id}/test`);
export const dispatchCollect = (edge_id: number, generation = 0) =>
  request<{ dispatched: number; generation: number }>('POST', `${base}/collect/dispatch`, { edge_id, generation });
export const listAdapters = () =>
  request<Page<{ key: string; protocols: string[] }>>('GET', `${base}/collect/adapters`);
export const collectHealth = (edge_id?: number) =>
  request<Page<CollectHealth>>('GET', `${base}/collect/health${qs({ edge_id })}`);

// --- status ---
export const listStatusCurrent = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<StatusCurrent>>('GET', `${base}/status/current${qs(p)}`);
export const getStatusCurrent = (resourceId: number) =>
  request<StatusCurrent>('GET', `${base}/status/current/${resourceId}`);
export const listStatusHistory = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<{ id: number; resource_id: number; from_status: string; to_status: string; reason_code: string; source: string; observed_at: string }>>(
    'GET', `${base}/status/history${qs(p)}`);
export const queryMetrics = (p: { resource_id: number; metric_name: string; from?: string; to?: string; step?: number }) =>
  request<{ series: { labels: Record<string, string>; values: { Ts: string; Value: number }[] }[] }>(
    'GET', `${base}/status/metrics${qs(p)}`);
export const statusOverview = (section_code?: string) =>
  request<Overview>('GET', `${base}/status/overview${qs({ section_code })}`);
// AvailabilityPoint is one row of GET /availability: a day/week/month bucket per
// the requested group_by (section / type / vendor). maintenance, unknown and
// retired are excluded from the denominator, so availability_pct is not simply
// online/total. MTBF/MTTR are hours/minutes; ack_p95 is the acknowledgement P95.
export type AvailabilityPoint = {
  /**
   * bucket 是时间桶标识（day/week → `YYYY-MM-DD`，week 取该周周一；month →
   * `YYYY-MM`）。ISSUE-03 之前后端忽略 granularity，这个字段不存在，同一 key
   * 只有一行；现在同一 key 会按桶出现多行 —— 用 key 单独做列表 key 会重复，
   * 必须拼上 bucket。
   */
  bucket?: string;
  key: string;
  availability_pct: number;
  /**
   * data_trust_pct 是同一桶内「已知状态时长 ÷ 应知时长 × 100」（2 位小数）。
   *
   * 与本响应既有的 availability_pct 同约定：分母为 0 → 0（不是 null）。它回答的是
   * "这个可用率算得有多实"—— unknown 只进分母，所以缺数据必然拉低可信度。
   */
  data_trust_pct: number;
  mtbf_hours: number;
  mttr_minutes: number;
  ack_p95_seconds: number;
};

export const availability = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<AvailabilityPoint>>('GET', `${base}/availability${qs(p)}`);
export const availabilityExportUrl = (p: Record<string, string | number | undefined> = {}) =>
  `/api/v1${base}/availability/export${qs(p)}`;
export const exportAvailabilityCsv = (p: Record<string, string | number | undefined> = {}) =>
  downloadFile(`${base}/availability/export${qs(p)}`, 'mechops-availability.csv');
export const manualStatus = (resource_id: number, status: string, reason: string) =>
  request<StatusCurrent>('PATCH', `${base}/status/manual`, { resource_id, status, reason });

// --- alerts ---
export const listAlertLevels = () => request<Page<AlertLevel>>('GET', `${base}/alert-levels`);
export const listRuleTemplates = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<RuleTemplate>>('GET', `${base}/rule-templates${qs(p)}`);
export const createRuleTemplate = (body: Partial<RuleTemplate>) =>
  request<RuleTemplate>('POST', `${base}/rule-templates`, body);
export const updateRuleTemplate = (id: number, body: Partial<RuleTemplate>) =>
  request<RuleTemplate>('PATCH', `${base}/rule-templates/${id}`, body);
export const deleteRuleTemplate = (id: number) => request<{ ok: boolean }>('DELETE', `${base}/rule-templates/${id}`);
export const previewRuleTemplate = (id: number, body: Partial<RuleTemplate>) =>
  request<CompiledRule>('POST', `${base}/rule-templates/${id}/preview`, body);
export const instantiateRuleTemplate = (id: number) =>
  request<{ rule_id: number; rule_key: string; created: boolean; compiled: CompiledRule }>(
    'POST', `${base}/rule-templates/${id}/instantiate`);

export const listAlerts = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<Incident>>('GET', `${base}/alerts${qs(p)}`);
export const getAlert = (id: number) =>
  request<{ incident: Incident; resource?: MeResource; events: AlertEvent[]; orders: WorkOrder[] }>(
    'GET', `${base}/alerts/${id}`);
export const ackAlert = (id: number, note = '') => request<Incident>('POST', `${base}/alerts/${id}/ack`, { note });
export const silenceAlert = (id: number, until: string, reason: string) =>
  request<{ id: number; ends_at: string }>('POST', `${base}/alerts/${id}/silence`, { until, reason });
export const escalateAlert = (id: number, level_code: string, reason: string) =>
  request<Incident>('POST', `${base}/alerts/${id}/escalate`, { level_code, reason });
export const resolveAlert = (id: number, reason: string) =>
  request<Incident>('POST', `${base}/alerts/${id}/resolve`, { reason });
export const listAlertEvents = (incident_id: number, p: Record<string, string | number | undefined> = {}) =>
  request<Page<AlertEvent>>('GET', `${base}/alert-events${qs({ incident_id, ...p })}`);
export const listDeliveries = (incident_id: number, p: Record<string, string | number | undefined> = {}) =>
  request<Page<{ id: number; channel_id: number; status: string; attempt_count: number; error_message: string; created_at: string }>>(
    'GET', `${base}/notifications/deliveries${qs({ incident_id, ...p })}`);

// --- diagnosis & orders ---
export const diagnosisTopology = (resource_id: number, depth?: number) =>
  request<{ nodes: { node_id: number; node_type: string; name: string; resource_id: number; distance: number }[]; edges: { source: string; target: string; kind: string }[] }>(
    'GET', `${base}/diagnosis/topology${qs({ resource_id, depth })}`);
export const diagnosisImpact = (p: { section_code?: string; stake_number?: string; resource_id?: number }) =>
  request<{ affected_resources: MeResource[]; affected_sites: string[]; summary: Record<string, number> }>(
    'GET', `${base}/diagnosis/impact${qs(p)}`);
export const investigation = (incidentId: number) =>
  request<{ code_findings: Record<string, unknown>[]; root_cause_hypothesis: string; field_evidence: string[]; status: string }>(
    'GET', `${base}/diagnosis/investigation/${incidentId}`);

// --- FR-402 / FR-604 根因 Top-N（GET /diagnosis/root-causes） ---

/**
 * RootCauseCandidate is one row of the ranked list (biz/mechops.RootCauseCandidate).
 *
 * 两套刻度不可混用：`raw_score` 是原始因子分（可 > 100），`contribution` 是在
 * `score` 里占的份数（Σ contribution == score）。`distance` 为 -1 表示该设备不在
 * 本次拓扑集合里（知识候选指向的域外设备），0 表示"就是锚点自己"。
 */
export type RootCauseCandidate = {
  rank: number;
  resource_id: number;
  resource_code: string;
  resource_name: string;
  resource_type: string;
  distance: number;
  axis: string;
  fault_code: string;
  fault_family: string;
  title: string;
  /** 出处等级（闭集：knowledge / active_incident / fault_history /
   *  topology_neighbour / template / family / incident_only）。 */
  basis: string;
  factors: { id: string; value: number }[];
  evidence: Record<string, unknown>[];
  raw_score: number;
  contribution: number;
};

/**
 * RootCauseView is the body of GET /diagnosis/root-causes.
 *
 * `max_score` 是刻度上限（后端预算表按 retrieval_mode 给分），**不许写死 100** ——
 * 候选条必须拿它做分母，否则低档位的诊断会被画成满格。
 */
export type RootCauseView = {
  incident_id: number;
  anchor_resource_id: number;
  /** 匹配轴（闭集）：fault_code（设备告警锚点）/ fault_family（症状锚点）。 */
  axis: string;
  fault_code: string;
  fault_family: string;
  /** 检索模式（闭集，见 ROOT_CAUSE_MODES）：knowledge / matched_topology /
   *  matched_local / topology_only / template_only / family_only / unclassified。 */
  retrieval_mode: string;
  score: number;
  max_score: number;
  candidates_total: number;
  scoring_version: string;
  generated_at: string;
  /** 这条诊断为什么弱（闭集，见 ROOT_CAUSE_DEGRADED_*）。score < max_score 时必非空。 */
  degraded: string[];
  candidates: RootCauseCandidate[];
};

/**
 * ROOT_CAUSE_MODES 是 retrieval_mode 的 7 值闭集，与 biz/mechops/root_cause.go 的
 * ModeXxx 一一对应（后端一旦新增取值，这里要同步）。
 *
 * 只有 `knowledge` 是语义检索（知识库命中）；其余 6 个都是"证据强度递减"的回退档，
 * 界面必须标注，否则运维会把"只有模板兜底"读成"知识库给出的根因"。
 */
export const ROOT_CAUSE_MODES = [
  'knowledge',
  'matched_topology',
  'matched_local',
  'topology_only',
  'template_only',
  'family_only',
  'unclassified',
] as const;

/** ROOT_CAUSE_SEMANTIC_MODES 是"不算回退"的检索模式。 */
export const ROOT_CAUSE_SEMANTIC_MODES: readonly string[] = ['knowledge'];

/** ROOT_CAUSE_AXIS_FAULT_CODE 是匹配轴 `fault_code`（root_cause.go AxisFaultCode）。 */
export const ROOT_CAUSE_AXIS_FAULT_CODE = 'fault_code';

/**
 * ROOT_CAUSE_DEGRADED_TOPOLOGY 是"拓扑不可用"的 degraded 标记
 * （root_cause.go DegradedTopology = "topology_unavailable"）。
 * 前端按常量值匹配，不硬编码新串 —— 名字进响应体就是契约。
 */
export const ROOT_CAUSE_DEGRADED_TOPOLOGY = 'topology_unavailable';

/**
 * rootCauses 取一条告警的根因 Top-N（默认 5）。权限键 mechops:diagnosis:list，
 * 五角色全持 —— V 也能看根因。
 */
export const rootCauses = (incidentId: number, limit = 5) =>
  request<RootCauseView>('GET', `${base}/diagnosis/root-causes?incident_id=${incidentId}&limit=${limit}`);

// --- T-30 成本与 SLA（工单详情的 cost / sla / review 三段） ---

/**
 * CostView is the `cost` section of GET /orders/{id} (and the whole body of
 * GET /orders/{id}/cost -- the two are field-identical by construction).
 *
 * `cost_known_cent` and `cost_total_cent` are deliberately different numbers:
 * the first is "the money we know about" (always computable, may be 0), the
 * second is "the total once all four columns are known" (null while any column
 * is missing). Rendering 0 where the server sent null turns "not costed yet"
 * into "this repair was free".
 */
export type CostView = {
  labor_minutes: number | null;
  labor_rate_cent: number | null;
  labor_cost_cent: number | null;
  parts_cost_cent: number | null;
  contractor_cost_cent: number | null;
  downtime_minutes: number | null;
  downtime_loss_rate_cent: number | null;
  downtime_loss_cent: number | null;
  cost_known_cent: number;
  cost_total_cent: number | null;
  cost_complete: boolean;
  rate_missing: boolean;
  /** Closed set: labor_minutes_missing / labor_rate_missing / parts_cost_missing /
   *  parts_cost_pending / contractor_cost_missing / downtime_minutes_missing /
   *  downtime_rate_missing. Always present (may be []). */
  blockers: string[];
};

export type SLAState = 'met' | 'breached' | 'running' | 'unknown';

/** SLAView is the `sla` section of GET /orders/{id}; every value is derived. */
export type SLAView = {
  state: SLAState;
  unknown_reason?: string;
  sla_minutes: number | null;
  sla_due_at: string | null;
  elapsed_minutes: number | null;
  remaining_minutes: number | null;
  escalated: boolean;
  sla_escalated_at: string | null;
  /** True when the human `review_json.sla_met` disagrees with the derived state. */
  disagreement: boolean;
};

export type ReviewView = {
  state: 'not_closed' | 'pending' | 'overdue' | 'done' | string;
  timing?: string;
  due_at: string | null;
  reviewed_at: string | null;
  late_minutes: number;
  incomplete: boolean;
  review: Record<string, unknown>;
};

export type OrderDetail = {
  order: WorkOrder;
  events: WorkOrderEvent[];
  cost?: CostView;
  sla?: SLAView;
  review?: ReviewView;
};

export type CostSummaryRow = {
  scope: string;
  orders_total: number;
  orders_closed: number;
  orders_cost_complete: number;
  orders_cost_pending: number;
  avg_cost_cent: number | null;
  avg_cost_lower_bound_cent: number | null;
  labor_cost_cent: number;
  parts_cost_cent: number;
  contractor_cost_cent: number;
  downtime_loss_cent: number;
};

export type CostSummary = {
  from: string;
  to: string;
  rate_configured: boolean;
  orders_rate_missing: number;
  overall: CostSummaryRow;
  by_level: CostSummaryRow[];
};

export const listOrders = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<WorkOrder>>('GET', `${base}/orders${qs(p)}`);
export const createOrder = (body: Partial<WorkOrder>) => request<WorkOrder>('POST', `${base}/orders`, body);
export const getOrder = (id: number) => request<OrderDetail>('GET', `${base}/orders/${id}`);
export const transitionOrder = (id: number, to_status: string, note = '') =>
  request<{ order: WorkOrder; events: WorkOrderEvent[] }>('POST', `${base}/orders/${id}/events`, { to_status, note });
export const reviewOrder = (id: number, body: Record<string, unknown>) =>
  request<{ ok: boolean; review_json: string }>('POST', `${base}/orders/${id}/review`, body);
// 工单「处置动作」端点是 FR-404 的二期能力，已随 PRD-001 代码对齐下线（键
// mechops:orders:action 保留在 45 键闭集内，记账为欠账）。注释不写端点字面量，
// 免得验收那几条 grep 把它算成没删干净。

/**
 * updateOrderCost PATCHes the three input columns. **Missing keys are left
 * untouched**, which is why every field is optional here: sending
 * `{labor_minutes: 0}` records "no labour was spent", while omitting it keeps
 * the previous value. `null` is not accepted by the server (it reads as
 * "missing"), so the panel never sends it.
 */
export const updateOrderCost = (
  id: number,
  body: { labor_minutes?: number; parts_cost_cent?: number; contractor_cost_cent?: number },
) => request<CostView>('PATCH', `${base}/orders/${id}/cost`, body);
export const getOrderCost = (id: number) => request<CostView>('GET', `${base}/orders/${id}/cost`);
export const orderCostSummary = (p: Record<string, string | number | undefined> = {}) =>
  request<CostSummary>('GET', `${base}/orders/cost-summary${qs(p)}`);
export const recordPartIssue = (
  id: number,
  body: { spare_part_id: number; qty: number; location_id?: number; note?: string },
) => request<{ event: WorkOrderEvent }>('POST', `${base}/orders/${id}/part-issues`, body);

// --- T-34 / FR-501 巡检计划与执行 ---

export type InspectionScope = {
  section_code?: string;
  resource_ids?: number[];
  resource_types?: string[];
  site_ids?: number[];
  fa_ids?: number[];
};

export type CheckItemType = 'metric' | 'visual' | 'script';

export type InspectionCheckItem = {
  code: string;
  title?: string;
  /** Closed set: metric / visual / script. */
  type: CheckItemType | string;
  target?: { resource_type?: string; metric_name?: string };
  expect?: string;
  required: boolean;
};

export type InspectionCheckResult = {
  code: string;
  /** Closed set: ok / abnormal / skipped / unknown. */
  state: string;
  detail?: string;
  attachment_ref?: string;
  unknown_item?: boolean;
};

export type InspectionPlan = {
  id: number;
  plan_code: string;
  name: string;
  cron_spec: string;
  scope: InspectionScope;
  check_items: InspectionCheckItem[];
  enabled: boolean;
  write_verify_enabled: boolean;
  last_scheduled_at?: string;
  next_fire_at?: string;
  /** False means the plan is configured but will never fire -- `reason` says why. */
  runnable: boolean;
  /** invalid_cron / bad_scope / bad_check_items / last_scheduled_at_in_future. */
  reason?: string;
  section_code?: string;
  created_by: number;
  created_at: string;
  updated_at: string;
};

export type InspectionRun = {
  id: number;
  run_code: string;
  plan_id: number;
  plan_code?: string;
  executor_id?: number;
  source: string;
  /** Closed set: running / passed / failed / aborted. */
  state: string;
  state_reason?: string;
  dry_run: boolean;
  client_op_id?: string;
  started_at: string;
  finished_at?: string;
  duration_seconds?: number;
  results: InspectionCheckResult[];
  degraded?: string[];
  abort_reason: string;
};

/** The list endpoint deliberately omits report_md; only this shape carries it. */
export type InspectionReport = {
  id: number;
  run_code: string;
  plan_id: number;
  state: string;
  report_md: string;
};

export const listInspectionPlans = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<InspectionPlan>>('GET', `${base}/inspection/plans${qs(p)}`);
export const createInspectionPlan = (body: {
  plan_code: string;
  name: string;
  cron_spec: string;
  scope: InspectionScope;
  check_items: InspectionCheckItem[];
  enabled?: boolean;
  write_verify_enabled?: boolean;
}) => request<InspectionPlan>('POST', `${base}/inspection/plans`, body);
export const updateInspectionPlan = (
  id: number,
  body: Partial<Pick<InspectionPlan, 'name' | 'cron_spec' | 'scope' | 'check_items' | 'enabled' | 'write_verify_enabled'>>,
) => request<InspectionPlan>('PATCH', `${base}/inspection/plans/${id}`, body);
export const listInspectionRuns = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<InspectionRun>>('GET', `${base}/inspection/runs${qs(p)}`);
export const submitInspectionRun = (body: {
  plan_id: number;
  source: string;
  dry_run?: boolean;
  client_op_id?: string;
  started_at?: string;
  finished_at?: string;
  results: InspectionCheckResult[];
}) => request<InspectionRun>('POST', `${base}/inspection/runs`, body);
export const inspectionRunReport = (id: number) =>
  request<InspectionReport>('GET', `${base}/inspection/runs/${id}/report`);

/**
 * createOrderFromInspectionRun transfers a run's failed items into a work order
 * (T-35). `resource_id` is required: the order's dom/section come from a device,
 * and an inspection item only says what to check.
 *
 * Repeating the request is not an error -- the server returns the existing order
 * with `replayed=true`, because a run produces at most one order (unique index on
 * `orders.inspection_run_id`).
 */
export const createOrderFromInspectionRun = (
  id: number,
  body: { resource_id: number; level_code?: string; title?: string; note?: string; check_codes?: string[] },
) => request<{ order: WorkOrder; replayed: boolean }>('POST', `${base}/inspection/runs/${id}/orders`, body);

// --- audit & permissions ---
export const listAudit = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<AuditRow>>('GET', `${base}/audit${qs(p)}`);
export const auditExportUrl = (p: Record<string, string | number | undefined> = {}) =>
  `/api/v1${base}/audit/export${qs(p)}`;
// ResourceTimeline is GET /audit/resource/{id}: the ledger's audit rows and the
// status transitions merged for one asset (FR-303 / FR-603). The server returns
// both arrays; ordering is the caller's job.
export type StatusHistoryRow = {
  id: number;
  resource_id: number;
  from_status: string;
  to_status: string;
  reachability: string;
  health: string;
  availability: string;
  reason_code: string;
  source: string;
  observed_at: string;
};

export type ResourceTimeline = {
  resource: MeResource;
  audit: AuditRow[];
  status_history: StatusHistoryRow[];
};

export const auditByResource = (resourceId: number, from?: string, to?: string) =>
  request<ResourceTimeline>('GET', `${base}/audit/resource/${resourceId}${qs({ from, to })}`);
export const permissionsMe = () => request<PermissionView>('GET', `${base}/permissions/me`);
export const permissionsDomains = () => request<{ items: string[]; total: number }>('GET', `${base}/permissions/domains`);
export const permissionsCheck = (dom: string, obj: string, act: string, resource_id?: number) =>
  request<{ allowed: boolean; reason: string }>('POST', `${base}/permissions/check`, { dom, obj, act, resource_id });

// --- views & extension points ---
export const listViews = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<ViewTemplate>>('GET', `${base}/views/templates${qs(p)}`);
export const createView = (body: Partial<ViewTemplate>) => request<ViewTemplate>('POST', `${base}/views/templates`, body);
export const updateView = (id: number, body: Partial<ViewTemplate>) =>
  request<ViewTemplate>('PATCH', `${base}/views/templates/${id}`, body);
export const screenPayload = (section_code?: string) =>
  request<ScreenPayload>('GET', `${base}/views/screen${qs({ section_code })}`);
export const screenFaPayload = (p: { section_code?: string; site_code?: string } = {}) =>
  request<ScreenFAPayload>('GET', `${base}/views/screen/fas${qs(p)}`);
export const viewsOverview = (section_code?: string) =>
  request<{ kpi: Record<string, number>; by_type: Overview['by_type']; alerts: Incident[] }>(
    'GET', `${base}/views/overview${qs({ section_code })}`);
export const listPanels = (scope?: string) =>
  request<Page<Record<string, unknown>>>('GET', `${base}/views/panels${qs({ scope })}`);
export const extensionPoints = () =>
  request<Page<{ key: string; name: string; description: string }>>('GET', `${base}/extension-points`);
// 扩展点的「可用技能清单」已随 FR-606 二期对外入口下线一并删除（PRD-001 代码对齐
// §2.3.3）。extensionPoints 本身仍在（FR-906 的扩展点注册表是活的），所以只有这一
// 支被删 —— 不要把两件事一起删掉。注释同样不写端点字面量（验收 grep 要为 0）。

export const STATUS_LABELS: Record<string, [string, string]> = {
  online: ['在线', 'Online'],
  degraded: ['降级', 'Degraded'],
  offline: ['离线', 'Offline'],
  unknown: ['未知', 'Unknown'],
  maintenance: ['维护中', 'Maintenance'],
  retired: ['已退役', 'Retired'],
};

export const LEVEL_LABELS: Record<string, [string, string]> = {
  P1: ['P1 致命', 'P1 Critical'],
  P2: ['P2 严重', 'P2 Major'],
  P3: ['P3 一般', 'P3 Minor'],
  P4: ['P4 提示', 'P4 Info'],
};

export const ORDER_STATUS_LABELS: Record<string, [string, string]> = {
  pending: ['待派单', 'Pending'],
  assigned: ['已指派', 'Assigned'],
  processing: ['处置中', 'Processing'],
  resolved: ['已解决', 'Resolved'],
  closed: ['已关闭', 'Closed'],
  cancelled: ['已取消', 'Cancelled'],
  escalated: ['已升级', 'Escalated'],
};

// SITE_TYPE_LABELS mirrors the closed site_type enum in
// internal/manager/model/mechops/enums.go (IsValidSiteType). The order is the
// tree order the page renders in the type picker.
export const SITE_TYPE_LABELS: Record<string, [string, string]> = {
  section: ['路段', 'Section'],
  management_office: ['管理处', 'Management office'],
  toll_station: ['收费站', 'Toll station'],
  tunnel: ['隧道', 'Tunnel'],
  machine_room: ['机房', 'Machine room'],
  stake: ['桩号', 'Stake'],
  lane: ['车道', 'Lane'],
  cabinet: ['机柜', 'Cabinet'],
};

export const SITE_TYPE_ORDER: string[] = [
  'section', 'management_office', 'toll_station', 'tunnel',
  'machine_room', 'stake', 'lane', 'cabinet',
];

// PROTOCOL_LABELS covers the frozen 8-protocol set (SRS FR-203 / HLD 4.3).
export const PROTOCOL_LABELS: Record<string, [string, string]> = {
  snmp: ['SNMP', 'SNMP'],
  icmp: ['ICMP 探测', 'ICMP probe'],
  http_probe: ['HTTP 探测', 'HTTP probe'],
  onvif: ['ONVIF', 'ONVIF'],
  gb28181: ['GB/T 28181', 'GB/T 28181'],
  modbus_tcp: ['Modbus TCP', 'Modbus TCP'],
  serial_drycontact: ['串口干接点', 'Serial dry contact'],
  agent_prom: ['Agent / Prometheus', 'Agent / Prometheus'],
};

export const PROTOCOL_ORDER: string[] = [
  'snmp', 'icmp', 'http_probe', 'onvif', 'gb28181', 'modbus_tcp', 'serial_drycontact', 'agent_prom',
];

// ALLOWED_PROTOCOLS mirrors allowedProtocolsByType in
// internal/manager/model/mechops/enums.go (SRS 3.10.1 / S-16). The manager is
// still the authority — this copy only keeps the picker from offering a pair
// the backend will reject with 400. Keep both tables in step.
export const ALLOWED_PROTOCOLS: Record<string, string[]> = {
  server: ['agent_prom', 'icmp', 'snmp'],
  database: ['agent_prom', 'icmp'],
  middleware: ['http_probe', 'agent_prom', 'icmp'],
  business_app: ['http_probe', 'agent_prom'],
  camera: ['onvif', 'gb28181', 'icmp'],
  vms: ['modbus_tcp', 'icmp'],
  tunnel_device: ['modbus_tcp', 'serial_drycontact', 'snmp'],
  network_device: ['snmp', 'icmp'],
  datacenter_env: ['modbus_tcp', 'snmp', 'serial_drycontact'],
  // T-02 added these four to the backend allow-list; the SPA mirror was behind,
  // which left the contract form with an empty protocol picker for them.
  lane_device: ['modbus_tcp', 'snmp', 'icmp'],
  gantry_device: ['snmp', 'http_probe', 'icmp'],
  power_device: ['modbus_tcp', 'snmp', 'serial_drycontact'],
  service_area_device: ['snmp', 'http_probe', 'icmp'],
};

// maxImportRows mirrors maxImportRows in biz/mechops/resource_uc.go (FR-104).
export const MAX_IMPORT_ROWS = 1000;

export const RESOURCE_TYPE_LABELS: Record<string, [string, string]> = {
  server: ['服务器', 'Server'],
  database: ['数据库', 'Database'],
  middleware: ['中间件', 'Middleware'],
  business_app: ['业务系统', 'Business App'],
  camera: ['摄像机', 'Camera'],
  vms: ['情报板', 'VMS'],
  tunnel_device: ['隧道机电', 'Tunnel Device'],
  network_device: ['网络设备', 'Network Device'],
  datacenter_env: ['机房动环', 'Data Center'],
};

/**
 * MECHOPS_NEW_TYPE_LABELS 是 T-02 新增的 4 类（seed_catalog.go 的 seedTypes
 * 第 10~13 行）。功能体模板的槽位会写这四类的名字，缺映射时槽位会显示成
 * 「lane_device」这种机器码。
 *
 * 为什么**不**并进 RESOURCE_TYPE_LABELS：那张表被告警中心的「资源类型」筛选
 * 整表铺成下拉选项（Alerts.tsx），条数会从 10 涨到 14，把共享 Select 推过
 * `options.length > 10` 的阈值、切成 Combobox 路径 —— 那是在改别的页面的交互，
 * 已有验收用例（Alerts「sends resource_type and section_code…」）随之变红。
 * 并入的正解是让 Combobox 路径可被测试驱动，那是共享组件的事，不是 T-10 的
 * 范围；在那之前，需要念出这四类的页面各自取这里。
 */
export const MECHOPS_NEW_TYPE_LABELS: Record<string, [string, string]> = {
  lane_device: ['车道设备', 'Lane Device'],
  gantry_device: ['门架设备', 'Gantry Device'],
  power_device: ['供配电设备', 'Power Device'],
  service_area_device: ['服务区设备', 'Service Area Device'],
};

/**
 * resourceTypeLabel resolves a type key to its tr() pair, covering both the
 * 9-class original table and the 4 classes added by T-02.
 */
export function resourceTypeLabelPair(type: string): [string, string] {
  return RESOURCE_TYPE_LABELS[type] ?? MECHOPS_NEW_TYPE_LABELS[type] ?? [type, type];
}

// SUBTYPE_LABELS is the display name of every subtype key declared in the
// seeded resource-type catalog (internal/manager/data/mechops/store/
// seed_catalog.go, seedTypes[].subtypes). The catalog itself only carries the
// machine key, so a picker that prints the key raw would show "co_vi" and
// "lane_indicator" to an operator. The catalog stays the authority for which
// keys exist — this table only renames the ones we know, and callers fall back
// to the raw key for a subtype added later.
export const SUBTYPE_LABELS: Record<string, [string, string]> = {
  // server
  physical: ['物理机', 'Physical'],
  virtual: ['虚拟机', 'Virtual'],
  industrial_pc: ['工控机', 'Industrial PC'],
  // database
  mysql: ['MySQL', 'MySQL'],
  postgresql: ['PostgreSQL', 'PostgreSQL'],
  redis: ['Redis', 'Redis'],
  mongodb: ['MongoDB', 'MongoDB'],
  domestic: ['国产数据库', 'Domestic'],
  // middleware
  message_queue: ['消息队列', 'Message queue'],
  web_server: ['Web 服务器', 'Web server'],
  cache: ['缓存', 'Cache'],
  api_gateway: ['API 网关', 'API gateway'],
  // business_app
  wmbrain: ['智慧大脑', 'WM Brain'],
  wmhuhang: ['沪杭系统', 'WM Huhang'],
  smart_tunnel: ['智慧隧道', 'Smart tunnel'],
  wmrescue: ['救援系统', 'WM Rescue'],
  wmejia: ['E 家系统', 'WM Ejia'],
  toll_system: ['收费系统', 'Toll system'],
  // camera
  bullet: ['枪机', 'Bullet'],
  dome: ['球机', 'Dome'],
  anpr: ['车牌识别', 'ANPR'],
  event_detect: ['事件检测', 'Event detection'],
  // vms
  gantry_vms: ['门架情报板', 'Gantry VMS'],
  lane_indicator: ['车道指示器', 'Lane indicator'],
  speed_limit: ['限速标志', 'Speed limit sign'],
  toll_display: ['收费显示', 'Toll display'],
  // tunnel_device
  ventilation: ['通风', 'Ventilation'],
  lighting: ['照明', 'Lighting'],
  fire: ['消防', 'Fire'],
  plc: ['PLC', 'PLC'],
  co_vi: ['CO/VI 检测', 'CO/VI detection'],
  emergency_phone: ['紧急电话', 'Emergency phone'],
  // network_device
  switch: ['交换机', 'Switch'],
  router: ['路由器', 'Router'],
  optical_transceiver: ['光模块', 'Optical transceiver'],
  firewall: ['防火墙', 'Firewall'],
  industrial_ring: ['工业环网', 'Industrial ring'],
  // datacenter_env
  temperature_humidity: ['温湿度', 'Temperature/humidity'],
  ups: ['UPS', 'UPS'],
  precision_ac: ['精密空调', 'Precision AC'],
  access_control: ['门禁', 'Access control'],
  water_leak: ['漏水检测', 'Water leak'],
  smoke: ['烟感', 'Smoke'],
  power_distribution: ['配电', 'Power distribution'],
  // T-02 新增 4 类的子类型（seed_catalog.go）。功能体模板的槽位按「类型/子类型」
  // 声明所需设备（fa_template.go），所以要能把 lane_controller 这类键念成人话。
  lane_controller: ['车道控制器', 'Lane controller'],
  etc_antenna: ['ETC 天线', 'ETC antenna'],
  barrier_gate: ['栏杆机', 'Barrier gate'],
  loop_detector: ['线圈检测器', 'Loop detector'],
  lane_camera: ['车道摄像机', 'Lane camera'],
  weigh_in_motion: ['动态称重', 'Weigh in motion'],
  rsu: ['RSU', 'RSU'],
  gantry_camera: ['门架摄像机', 'Gantry camera'],
  gantry_controller: ['门架控制器', 'Gantry controller'],
  weight_sensor: ['称重传感器', 'Weight sensor'],
  toll_antenna: ['收费天线', 'Toll antenna'],
  transformer: ['变压器', 'Transformer'],
  distribution_panel: ['配电柜', 'Distribution panel'],
  generator: ['发电机', 'Generator'],
  eps: ['EPS 应急电源', 'EPS'],
  lightning_protection: ['防雷器', 'Lightning protection'],
  charging_pile: ['充电桩', 'Charging pile'],
  info_kiosk: ['信息查询终端', 'Info kiosk'],
  parking_guidance: ['停车诱导', 'Parking guidance'],
  sewage_treatment: ['污水处理', 'Sewage treatment'],
  area_lighting: ['区域照明', 'Area lighting'],
};

// ---------------------------------------------------------------------------
// 数据契约（FR-101 / T-03）
//
// 契约把「一类设备 + 一个厂商型号 + 一个协议」的接入方式固定下来：点表模板、
// 状态映射、3 条冒烟用例、owner、版本、适用固件。唯一键是
// (resource_type, vendor, model, version)，重复时后端返回 409
// mechops.contract_conflict，contract_code 重复也是同一个码。
// ---------------------------------------------------------------------------
export type ContractTestCase = { name: string; input: string; expected: string };

export type DataContract = {
  id: number;
  contract_code: string;
  resource_type: string;
  vendor: string;
  model: string;
  protocol: string;
  point_table_template_json: string;
  state_mapping_json: string;
  test_cases_json: string;
  firmware_range: string;
  version: number;
  owner: string;
  status: 'draft' | 'active' | 'retired';
  created_at?: string;
  updated_at?: string;
};

export type ContractTestResult = {
  valid: boolean;
  problems: string[];
  cases: { name: string; passed: boolean; detail?: string }[];
  activated: boolean;
  contract?: DataContract;
};

/** CONTRACT_STATUS_LABELS mirrors the backend's 3-state contract lifecycle. */
export const CONTRACT_STATUS_LABELS: Record<string, [string, string]> = {
  draft: ['草稿', 'Draft'],
  active: ['在用', 'Active'],
  retired: ['停用', 'Retired'],
};

export const listDataContracts = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<DataContract>>('GET', `${base}/data-contracts${qs(p)}`);
export const getDataContract = (id: number) => request<DataContract>('GET', `${base}/data-contracts/${id}`);
export const createDataContract = (body: Partial<DataContract>) =>
  request<DataContract>('POST', `${base}/data-contracts`, body);
export const updateDataContract = (id: number, body: Partial<DataContract>) =>
  request<DataContract>('PATCH', `${base}/data-contracts/${id}`, body);
export const testDataContract = (id: number, body: { cases: { name: string; passed: boolean; detail?: string }[]; activate?: boolean }) =>
  request<ContractTestResult>('POST', `${base}/data-contracts/${id}/test`, body);

// ---------------------------------------------------------------------------
// 台账质量抽检（FR-107 / T-07 + T-08）
//
// 抽样键是「类型 × 管理中心」，每层 30 条、单次 ≤300，同 random_seed 复现同一批；
// 准确率 = 正确 ÷ 已判定（未判定不进分母）。提交后整单只读；存在未关闭整改单时
// 提交返回 409。
// ---------------------------------------------------------------------------
export type LedgerCheckItemResult = 'pending' | 'correct' | 'wrong';

export type LedgerCheckItem = {
  id: number;
  check_id: number;
  resource_id: number;
  resource_code?: string;
  resource_name?: string;
  site_code?: string;
  stratum: string;
  result: LedgerCheckItemResult;
  error_type: string;
  note: string;
  order_id?: number;
};

export type LedgerAccuracy = {
  correct: number;
  wrong: number;
  pending: number;
  decided: number;
  accuracy: number;
  accuracy_set: boolean;
};

/**
 * LedgerCheckStats 是抽检列表项里的判定率汇总（r44 / P1-05 / A10），与
 * `LedgerAccuracy` 同层展开后是 `correct/wrong/pending/decided/accuracy/
 * accuracy_set` 六个键，再加三个。
 *
 * `judged_rate` 是 0~1 的小数（判定率 = decided / total）；低于
 * `LEDGER_PROVISIONAL_JUDGED_RATE` 时 `provisional` 为真 —— 那意味着准确率只是
 * "已判定那一部分"的结果，前端要挂「暂定」徽标并给出覆盖率。
 */
export type LedgerCheckStats = LedgerAccuracy & {
  total: number;
  judged_rate: number;
  provisional: boolean;
};

/** 判定率低于它 → 准确率只能算暂定（后端 LedgerProvisionalJudgedRate）。 */
export const LEDGER_PROVISIONAL_JUDGED_RATE = 0.8;

export type LedgerCheck = {
  id: number;
  check_code: string;
  period: string;
  random_seed: number;
  state: 'draft' | 'submitted';
  accuracy?: number;
  submitted_at?: string;
  created_by?: number;
  created_at?: string;
  /** r44：列表项带同层 `stats`（现算值）；旧后端没有这个键时要能回落旧渲染。 */
  stats?: LedgerCheckStats;
};

export type LedgerCheckDetail = {
  check: LedgerCheck;
  items: LedgerCheckItem[];
  accuracy: LedgerAccuracy;
};

/** LEDGER_ERROR_LABELS is the closed 6-class error taxonomy of FR-107. */
export const LEDGER_ERROR_LABELS: Record<string, [string, string]> = {
  missing: ['台账缺失（现场有、账上没有）', 'Missing from ledger'],
  extra: ['台账多余（账上有、现场没有）', 'Not present in the field'],
  field_wrong: ['字段错误（IP/序列号/型号）', 'Wrong field value'],
  location_wrong: ['位置错误（点位/桩号/车道）', 'Wrong location'],
  type_wrong: ['类型错误（类型/子类型归错）', 'Wrong type'],
  retired_present: ['退役未销账（已拆仍在役）', 'Retired but still listed'],
};

export const listLedgerChecks = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<LedgerCheck>>('GET', `${base}/ledger-checks${qs(p)}`);
export const createLedgerCheck = (body: { period?: string; random_seed?: number; check_code?: string }) =>
  request<LedgerCheckDetail>('POST', `${base}/ledger-checks`, body);
export const getLedgerCheck = (id: number) =>
  request<LedgerCheckDetail>('GET', `${base}/ledger-checks/${id}`);
export const updateLedgerItem = (checkId: number, itemId: number, body: {
  result?: LedgerCheckItemResult;
  error_type?: string;
  note?: string;
  order_id?: number;
  create_order?: boolean;
  remediation_title?: string;
}) => request<LedgerCheckItem>('PATCH', `${base}/ledger-checks/${checkId}/items/${itemId}`, body);
export const submitLedgerCheck = (id: number) =>
  request<LedgerCheckDetail>('POST', `${base}/ledger-checks/${id}/submit`);
export const deleteLedgerCheck = (id: number) =>
  request<{ ok: boolean }>('DELETE', `${base}/ledger-checks/${id}`);

// ---------------------------------------------------------------------------
// 功能体（FR-104 / T-05 + T-06）
//
// 功能体是「资源之上的聚合视图」，不是第 14 类资源：一条车道、一座隧道由若干
// 台账设备按角色组合而成，状态由成员推导，功能体自己没有采集通道也没有协议。
//
// 建模的四条硬规则（biz/mechops/fa_uc.go 的实现口径，前端只负责别让运营撞墙）：
//   1. 先定模式（4 种）再定成员 —— 模式决定状态算法，成员只填角色/权重；
//   2. 成员角色三态 required / redundant / optional，redundant 必须带冗余组；
//   3. 节点型的组成互斥（D-04）：同一节点不得既挂子功能体又挂设备；
//   4. 模板不等于实例 —— 实例必须现场确认（confirmed_at）才进入状态推导。
//
// 边界值来自 model/mechops/functional_asset.go：层级 1~3、成员 1~50、
// min_required 1~50、关键度 1~5。前端镜像这几个数只为把输入框的上下界与
// 后端的 400 对齐，真正的权威仍是后端。
// ---------------------------------------------------------------------------

/** FaPattern is the closed 4-mode set (先定模式，再定成员). */
export type FaPattern = 'channel' | 'segment' | 'node' | 'system';

/** FaState is the closed 5-state dictionary of a functional asset. */
export type FaState = 'normal' | 'degraded' | 'down' | 'maintenance' | 'unknown';

/** FaMemberRole is the closed 3-role set. */
export type FaMemberRole = 'required' | 'optional' | 'redundant';

/** FaRedundancyMode is the FA-level redundancy declaration. */
export type FaRedundancyMode = 'none' | 'n_of_m' | 'group';

export const FA_LEVEL_MIN = 1;
export const FA_LEVEL_MAX = 3;
export const FA_MEMBER_MIN = 1;
export const FA_MEMBER_MAX = 50;
export const FA_CRITICALITY_MIN = 1;
export const FA_CRITICALITY_MAX = 5;

/** FunctionalAsset mirrors model/mechops/functional_asset.go:FunctionalAsset. */
export type FunctionalAsset = {
  id: number;
  fa_code: string;
  fa_type: string;
  template_code: string;
  fa_level: number;
  pattern: FaPattern;
  parent_fa_id?: number | null;
  site_id: number;
  site_code: string;
  section_code: string;
  dom: string;
  criticality_weight: number;
  redundancy_mode: FaRedundancyMode;
  min_required: number;
  state: FaState;
  state_reason: string;
  state_mode_override: string;
  confirmed_at?: string | null;
  enabled: boolean;
  computed_at?: string | null;
  created_at: string;
  updated_at: string;
};

/** FaMember mirrors model/mechops/functional_asset.go:FaMember. */
export type FaMember = {
  id: number;
  fa_id: number;
  resource_id: number;
  member_role: FaMemberRole;
  redundancy_group: string;
  weight: number;
  created_at?: string;
  updated_at?: string;
  /**
   * r44 / P1-03（A4/A5）：GET /fa/{id} 与 GET /fa/{id}/members 现在带上设备的
   * 台账事实，省掉前端每台设备一次 `GET /resources/{id}`。
   *
   * `lifecycle_state` 为 `'retired'` = 这台设备已退役却还是功能体成员（该被
   * `POST /fa/members/purge-retired` 修掉的那类行）；取不到设备时是空串 ——
   * 前端在空串时**不渲染**芯片（不是当成在役）。
   */
  lifecycle_state?: string;
  resource_code?: string;
  resource_name?: string;
};

/** FaDetail is GET /fa/{id}: the asset plus its member rows (biz.FADetail). */
export type FaDetail = FunctionalAsset & { members: FaMember[] };

/** FaTemplateMember is one slot of PRD 附录 B — never carries a resource id. */
export type FaTemplateMember = {
  label: string;
  resource_type: string;
  subtype: string;
  role: FaMemberRole;
  redundancy_group?: string;
  qty: number;
  weight: number;
};

/**
 * FaTemplate is one row of PRD 附录 B, served read-only (the catalog is a code
 * asset under version control, not a table — model/mechops/fa_template.go).
 * `min_rule` is the 最小可用 column verbatim, so the resolved integer in
 * `min_required` can always be traced back to the PRD wording.
 */
export type FaTemplate = {
  code: string;
  ord: number;
  name_zh: string;
  name_en: string;
  fa_type: string;
  pattern: FaPattern;
  fa_level: number;
  member_policy: 'resource' | 'child_fa';
  min_required: number;
  redundancy_mode: FaRedundancyMode;
  criticality_weight: number;
  kpi: string[];
  min_rule: string;
  members: FaTemplateMember[];
  child_fa_types?: string[];
};

/**
 * FaTemplateView is one catalog row plus the two facts the modeling wizard
 * needs: how many device slots it expects, and whether this build can bind
 * ledger devices to it at all (biz.FaTemplateView).
 */
export type FaTemplateView = FaTemplate & {
  member_slots: number;
  required_slots: number;
  device_composable: boolean;
  blocked_reason?: string;
};

/** FaTemplateSlot is one expected slot of an instantiated template. */
export type FaTemplateSlot = {
  label: string;
  resource_type: string;
  subtype: string;
  role: FaMemberRole;
  qty: number;
  bound_resource_ids?: number[];
};

/** InstantiateFaResult is the response of POST /fa/templates/{code}/instantiate. */
export type InstantiateFaResult = {
  fa: FunctionalAsset;
  members: FaMember[];
  slots: FaTemplateSlot[];
  missing_required: number;
  child_fa_types?: string[];
};

/** FA_PATTERN_LABELS mirrors the 4 modeling modes. */
export const FA_PATTERN_LABELS: Record<string, [string, string]> = {
  channel: ['通道型', 'Channel'],
  segment: ['区段型', 'Segment'],
  node: ['节点型', 'Node'],
  system: ['系统型', 'System'],
};

/** FA_PATTERN_ORDER is the picker order (建模向导第 1 步). */
export const FA_PATTERN_ORDER: FaPattern[] = ['channel', 'segment', 'node', 'system'];

/**
 * FA_PATTERN_HINTS is the one-sentence explanation the mode picker shows.
 * "先定模式，再定成员" only works if the operator can tell the four apart at
 * the moment of choosing — the words 通道/区段/节点/系统 alone do not say
 * which one a tunnel lighting section is.
 */
export const FA_PATTERN_HINTS: Record<string, [string, string]> = {
  channel: [
    '一条通道或车道：成员串行可用才算正常，坏一台就断链',
    'One lane or channel: members are serial, one broken link takes the whole path down',
  ],
  segment: [
    '一段区段（隧道照明段、通风段）：成员并联，按最少可用数判定',
    'One section such as a lighting or ventilation run: members are parallel, judged by the minimum-available count',
  ],
  node: [
    '层级节点（隧道 → 照明段/通风段）：由子功能体组成，不直接挂设备',
    'A hierarchy node (tunnel → lighting/ventilation sections): composed of child functional assets, not of devices',
  ],
  system: [
    '一组对等服务（双 RSU、双中心服务器）：主备或 N 取 M',
    'A set of peer services (dual RSU, dual core servers): active/standby or N-of-M',
  ],
};

/** FA_STATE_LABELS mirrors the 5-state FA dictionary. */
export const FA_STATE_LABELS: Record<string, [string, string]> = {
  normal: ['正常', 'Normal'],
  degraded: ['降级', 'Degraded'],
  down: ['故障', 'Down'],
  maintenance: ['维护中', 'Maintenance'],
  unknown: ['未知', 'Unknown'],
};

/** FA_MEMBER_ROLE_LABELS mirrors the 3-role set, with the rule each one means. */
export const FA_MEMBER_ROLE_LABELS: Record<string, [string, string]> = {
  required: ['必需（少一件就不算服务）', 'Required (service needs every one)'],
  optional: ['可选（坏了只降级）', 'Optional (failure only degrades)'],
  redundant: ['冗余（按组算 N 取 M）', 'Redundant (N-of-M within a group)'],
};

/** FA_REDUNDANCY_LABELS mirrors the 3 redundancy modes. */
export const FA_REDUNDANCY_LABELS: Record<string, [string, string]> = {
  none: ['无冗余', 'No redundancy'],
  n_of_m: ['N 取 M', 'N of M'],
  group: ['分组冗余', 'Grouped redundancy'],
};

// ---------------------------------------------------------------------------
// T-23 下钻：功能体 → 它聚合出的症状（GET /symptoms）
// ---------------------------------------------------------------------------

/**
 * FAULT_FAMILY_LABELS mirrors the 6-value closed set in
 * internal/manager/biz/mechops/fault_family.go (a backend test asserts the
 * closure, so adding a family there without adding it here turns the row into
 * its raw code rather than lying about it — see faultFamilyLabel below).
 *
 * 为什么标签在前端而不是让后端带 name_zh：
 *   - 这张表要**中英两套**文案，而 tr() 的入参是 [中文, English] 一对。后端
 *     只能给中文（它没有 locale 概念），带 name_zh 等于把双语工作量挪回前端
 *     再写一遍英文表 —— 两边各维护一半，反而更容易漂。
 *   - 域内所有封闭集合都在这里维护（FA_STATE_LABELS / LEVEL_LABELS /
 *     RESOURCE_TYPE_LABELS / ORDER_STATUS_LABELS），下钻不该是唯一的例外。
 */
export const FAULT_FAMILY_LABELS: Record<string, [string, string]> = {
  unreachable: ['失联', 'Unreachable'],
  service_down: ['服务不可用', 'Service down'],
  performance: ['性能劣化', 'Performance'],
  alarm_input: ['报警输入', 'Alarm input'],
  collect_health: ['采集异常', 'Collection health'],
  other: ['其他故障', 'Other'],
};

/**
 * faultFamilyLabel never invents a family: an unknown code is shown verbatim so
 * a backend that grows a value first degrades to "shows the raw code" instead
 * of "shows nothing". The empty string should not occur on a symptom (the
 * aggregator refuses to group unclassified rows), so it is mapped to the same
 * copy as `other` purely as a display safety net.
 */
export function faultFamilyLabel(family: string): [string, string] {
  const hit = FAULT_FAMILY_LABELS[family];
  if (hit) return hit;
  if (!family) return FAULT_FAMILY_LABELS.other;
  return [family, family];
}

/**
 * SymptomListItem is one symptom row aggregated from several evidences.
 *
 * `evidence_count` is the number worth reading in a drill-down: "1 symptom ←
 * 6 alarms". `level` is already resolved server-side (projection → labels →
 * P3), so the UI never derives it again.
 */
export type SymptomListItem = {
  id: number;
  fa_id: number;
  fault_family: string;
  level: string;
  title: string;
  status: string;
  first_fired_at: string;
  last_fired_at: string;
  event_count: number;
  evidence_count: number;
  resolved_at: string | null;
};

/**
 * listSymptoms reads the symptoms of one functional asset.
 *
 * fa_id 是可选的（不传就是"可见域内的全部症状"），但它是大屏下钻的唯一入口。
 * status 是两态投影：不传按 open（未恢复，含 ack/silenced）。
 */
export const listSymptoms = (p: { fa_id?: number; site_code?: string; status?: string; page?: number; page_size?: number } = {}) =>
  request<Page<SymptomListItem>>('GET', `${base}/symptoms${qs(p)}`);

export const listFAs = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<FunctionalAsset>>('GET', `${base}/fa${qs(p)}`);
export const getFA = (id: number) => request<FaDetail>('GET', `${base}/fa/${id}`);
export const createFA = (body: Partial<FunctionalAsset>) =>
  request<FunctionalAsset>('POST', `${base}/fa`, body);
export const updateFA = (id: number, body: Partial<FunctionalAsset>) =>
  request<FunctionalAsset>('PATCH', `${base}/fa/${id}`, body);
export const deleteFA = (id: number) => request<{ ok: boolean }>('DELETE', `${base}/fa/${id}`);
export const listFAMembers = (id: number) =>
  request<Page<FaMember>>('GET', `${base}/fa/${id}/members`);
export const addFAMember = (id: number, body: Partial<FaMember>) =>
  request<FaMember>('POST', `${base}/fa/${id}/members`, body);
export const removeFAMember = (id: number, resourceId: number) =>
  request<{ ok: boolean }>('DELETE', `${base}/fa/${id}/members/${resourceId}`);
export const confirmFA = (id: number) => request<FunctionalAsset>('POST', `${base}/fa/${id}/confirm`);

// --- FR-105 / §5.4 功能体加权可用率（GET /fa/availability） ---

/**
 * FAAvailability is one functional asset's weighted availability over a window
 * (biz/mechops.FAAvailability, 时间轴重放算出，不是当前状态快照)。
 *
 * 三个数字必须一起看，缺一个就会被读成假精确：
 *   availability_pct  可用率（maintenance / retired **分母分子都不进**）
 *   data_trust_pct    数据可信度 = 已知 ÷ 应知（unknown 只进分母）—— "算法只算清
 *                     了六成时间"这件事在可用率上看不出来
 *   impact_minutes    等效不可用分钟 = down 秒 + degraded 秒 × 0.5
 * `availability_pct` / `data_trust_pct` 在「没有可算的时间」时是 **null** 而不是 0：
 * 没时间可算与可信度 0% 是两件事。
 */
export type FAAvailability = {
  fa_id: number;
  fa_code: string;
  fa_type: string;
  site_code: string;
  section_code: string;
  window_from: string;
  window_to: string;
  /**
   * r44 / P2-09（A9）：真正参与计算的起点 = max(window_from, fa.created_at)。
   * `window_from` 仍是"用户要的窗口"（月报/大屏都在读它），**没改语义** ——
   * 两个字段并排，差值自己解释"为什么这台只算了 1 天"。
   */
  effective_from?: string;
  /** 有效窗口不足 24h（新装设备）→ 前端渲染「数据积累中」而不是 0% 坏设备。 */
  accumulating?: boolean;
  /** 分母（应知秒）= 已知 + unknown；maintenance 与 retired 不进。 */
  counted_seconds: number;
  available_seconds: number;
  availability_pct: number | null;
  state_seconds: Record<string, number>;
  /** 0~100，2 位小数；counted_seconds == 0 → null。 */
  data_trust_pct: number | null;
  /** 等效不可用分钟（FR-406 的"停机损失"直接取它）。 */
  impact_minutes: number;
  down_minutes: number;
  degraded_minutes: number;
  /** should_know_seconds 是 data_trust_pct 的分母，供手工复算。 */
  should_know_seconds: number;
};

/**
 * FaSaReport is the batch result of GET /fa/availability. 顶层的可信度与影响分钟
 * 是**按时长加权**汇总（不是各条 pct 的算术平均），与单条口径同源。
 */
export type FaSaReport = {
  window_from: string;
  window_to: string;
  items: FAAvailability[];
  data_trust_pct: number | null;
  should_know_seconds: number;
  impact_minutes: number;
  total: number;
  /** truncated: 超过 limit 还有 FA 没算进来（不静默截断）。 */
  truncated: boolean;
};

/**
 * faAvailability reads the weighted availability of one FA (fa_id) or of every FA
 * in a section/site (batch).
 *
 * `from` / `to` 必填（RFC3339 或 unix 秒，窗口上限 366 天）：一个"默认本月"的
 * SA 接口会在跨月那天被误读成上个月的报表。
 */
export const faAvailability = (p: {
  fa_id?: number;
  from: string;
  to: string;
  section_code?: string;
  site_code?: string;
  limit?: number;
}) => request<FaSaReport>('GET', `${base}/fa/availability${qs(p)}`);

/**
 * FaRetiredPurgeResult is POST /fa/members/purge-retired（r44 / P1-03 / A6）——
 * 一次性把"已退役却仍是活成员"的设备移出功能体。
 *
 * 运维动作用（dry-run 先核对再 apply），台账/FA 页面不放按钮。`reason` 必填
 * （写生产数据必须留"为什么"），`dry_run` 缺省 false。
 */
export type FaRetiredPurgeCandidate = {
  fa_id: number;
  fa_code: string;
  resource_id: number;
  resource_code: string;
  resource_name: string;
  lifecycle_state: string;
  member_count: number;
  min_required: number;
  will_detach: boolean;
  state_before: string;
  state_reason_before: string;
  state_after: string;
  state_reason_after: string;
};

export type FaRetiredPurgeResult = {
  dry_run: boolean;
  scanned: number;
  detached: number;
  skipped: number;
  candidates: FaRetiredPurgeCandidate[];
  warnings: string[];
};

export const purgeRetiredFAMembers = (body: { dry_run?: boolean; reason: string }) =>
  request<FaRetiredPurgeResult>('POST', `${base}/fa/members/purge-retired`, body);

export const listFaTemplates = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<FaTemplateView>>('GET', `${base}/fa/templates${qs(p)}`);
export const getFaTemplate = (code: string) =>
  request<FaTemplate>('GET', `${base}/fa/templates/${code}`);
/** instantiateFaTemplate creates a NEW (unconfirmed) functional asset from a template. */
export const instantiateFaTemplate = (code: string, body: {
  fa_code: string;
  site_id: number;
  parent_fa_id?: number;
  criticality_weight?: number;
  resource_ids?: number[];
}) => request<InstantiateFaResult>('POST', `${base}/fa/templates/${code}/instantiate`, body);


// ---------------------------------------------------------------------------
// T-36 / T-37 / T-38 备件线：主数据、两级库存、补货与流水、盘点
//
// 三种「不是同义词」的状态标志贯穿这一整段，前端必须分开画：
//   enabled=false        停用：不再是有效主数据（**仍可领用**，库存是真的）
//   discontinued_at ≠ null 停产：不再采购（**仍可领用**，只是不再进货）
//   part_deleted=true    主数据已被软删/物理删除（行还在，因为库存是真的）
// 把三者合成一个「不可用」会造出「实物在柜子里、系统说这件件不存在」。
// ---------------------------------------------------------------------------

/** SparePartView 是 `/spare-parts` 的可读形态（三个库存数字同屏给出）。 */
export type SparePartView = {
  id: number;
  part_code: string;
  name: string;
  vendor: string;
  model: string;
  unit: string;
  enabled: boolean;
  discontinued: boolean;
  discontinued_at?: string;
  /** 实时合计（事实源） */
  stock: number;
  /** 主数据列上的缓存值 */
  stock_cached: number;
  /** 两者之差：非 0 = 账已漂，该按明细重算 */
  stock_mismatch: number;
  low_stock_locations: number;
  created_at: string;
  updated_at: string;
};

export type DiscontinueImpact = {
  part_id: number;
  part_code: string;
  name: string;
  stock_total: number;
  bindings: number;
  open_orders: number;
  open_orders_truncated: boolean;
  applied: boolean;
  already_discontinued: boolean;
  discontinued_at?: string;
  message: string;
  note_field?: string;
  actions?: ErrAction[];
};

/** ErrAction 是 400/409 里「下一步能做什么」的一条（后端统一形状）。 */
export type ErrAction = { action: string; label: string; method: string; path: string };

export type BindingRow = {
  id: number;
  spare_part_id: number;
  part_code: string;
  part_name: string;
  unit: string;
  part_enabled: boolean;
  part_discontinued: boolean;
  part_deleted: boolean;
  resource_type: string;
  subtype: string;
  fault_code: string;
  qty_per_repair: number;
  note: string;
  created_by: number;
  created_at: string;
};

export type SubstituteRow = {
  id: number;
  part_id: number;
  alt_part_id: number;
  alt_part_code: string;
  alt_part_name: string;
  alt_part_unit: string;
  alt_enabled: boolean;
  alt_discontinued: boolean;
  alt_deleted: boolean;
  /** full / adapted / emergency */
  compatibility: string;
  remark: string;
  created_by: number;
  created_at: string;
};

export const listSpareParts = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<SparePartView>>('GET', `${base}/spare-parts${qs(p)}`);
export const getSparePart = (id: number) => request<SparePartView>('GET', `${base}/spare-parts/${id}`);
export const createSparePart = (body: {
  part_code: string;
  name: string;
  unit: string;
  vendor?: string;
  model?: string;
  enabled?: boolean;
}) => request<SparePartView>('POST', `${base}/spare-parts`, body);
/** updateSparePart PATCHes only the keys present (缺键 = 不动)。 */
export const updateSparePart = (id: number, body: {
  part_code?: string;
  name?: string;
  unit?: string;
  vendor?: string;
  model?: string;
  enabled?: boolean;
}) => request<SparePartView>('PATCH', `${base}/spare-parts/${id}`, body);
/** discontinueSparePart：confirm=false 只算影响面（R-36-6 的预览）。 */
export const discontinueSparePart = (id: number, body: { confirm: boolean; due_note?: string }) =>
  request<DiscontinueImpact>('POST', `${base}/spare-parts/${id}/discontinue`, body);
export const listSpareBindings = (id: number) =>
  request<Page<BindingRow>>('GET', `${base}/spare-parts/${id}/bindings`);
export const listSpareSubstitutes = (id: number) =>
  request<Page<SubstituteRow>>('GET', `${base}/spare-parts/${id}/substitutes`);

/** StockLocationRow 是库位（`parent_location_id` 由层级推导，不落库）。 */
export type StockLocationRow = {
  id: number;
  location_code: string;
  /** group / center / station / vehicle */
  location_type: string;
  section_code: string;
  name: string;
  site_id?: number;
  enabled: boolean;
  parent_location_id: number;
  created_at: string;
  updated_at: string;
};

export const listStockLocations = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<StockLocationRow>>('GET', `${base}/stock-locations${qs(p)}`);
export const createStockLocation = (body: {
  location_code: string;
  location_type: string;
  section_code: string;
  name?: string;
  site_id?: number;
  enabled?: boolean;
}) => request<StockLocationRow>('POST', `${base}/stock-locations`, body);
export const updateStockLocation = (id: number, body: {
  location_code?: string;
  location_type?: string;
  section_code?: string;
  name?: string;
  site_id?: number;
  enabled?: boolean;
}) => request<StockLocationRow>('PATCH', `${base}/stock-locations/${id}`, body);

/** StockLevelRow 是「备件 × 库位」的一条水位（`low` 是服务端派生值）。 */
export type StockLevelRow = {
  id: number;
  part_id: number;
  part_code: string;
  part_name: string;
  unit: string;
  part_enabled: boolean;
  discontinued: boolean;
  /** 主数据已被软删（fail-closed：缺主数据时它一定是 true） */
  part_deleted: boolean;
  location_id: number;
  location_code: string;
  location_type: string;
  section_code: string;
  /** 库位是否仍启用（投影字段名是 location_enabled，不是 location_alive） */
  location_enabled: boolean;
  qty: number;
  min_qty: number;
  max_qty: number;
  reorder_point: number;
  /** full / low / empty */
  kanban_state: string;
  low: boolean;
  updated_at: string;
};

export const listStockLevels = (p: Record<string, string | number | boolean | undefined> = {}) =>
  request<Page<StockLevelRow>>('GET', `${base}/stock-levels${qs(p as Record<string, string | number | undefined>)}`);
export const createStockLevel = (body: {
  part_id: number;
  location_id: number;
  min_qty: number;
  max_qty: number;
  reorder_point?: number;
  kanban_state?: string;
}) => request<StockLevelRow>('POST', `${base}/stock-levels`, body);
/**
 * updateStockLevel PATCHes 下限/上限/看板态。
 *
 * **故意没有 qty**：数量只有三条路径能变（领用 / 补货 / 盘点），一条 PATCH
 * 顺手改数量等于绕过它们的流水与审计 —— 服务端也会对 `qty` 直接 400。
 */
export const updateStockLevel = (id: number, body: {
  min_qty?: number;
  max_qty?: number;
  reorder_point?: number;
  kanban_state?: string;
}) => request<StockLevelRow>('PATCH', `${base}/stock-levels/${id}`, body);

/** ReplenishmentRow 是补货单（state=open 即「补货建议」）。 */
export type ReplenishmentRow = {
  id: number;
  repl_code: string;
  part_id: number;
  part_code: string;
  part_name: string;
  unit: string;
  part_discontinued: boolean;
  from_location_id: number;
  from_location_code: string;
  to_location_id: number;
  to_location_code: string;
  requested_qty: number;
  received_qty: number;
  /** open / fulfilled / cancelled */
  state: string;
  /** kanban_scan / manual */
  source: string;
  note: string;
  created_by: number;
  created_at: string;
  fulfilled_at?: string;
};

/** ScanEmptyResult 是空箱扫码的结果：`existing=true` = 命中既有需求（幂等）。 */
export type ScanEmptyResult = ReplenishmentRow & { existing: boolean; message: string };

export const listReplenishments = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<ReplenishmentRow>>('GET', `${base}/replenishments${qs(p)}`);
export const getReplenishment = (id: number) => request<ReplenishmentRow>('GET', `${base}/replenishments/${id}`);
/** scanEmptyLevel 是扫码空箱（幂等）：200 + 补货单，不动任何库存数字。 */
export const scanEmptyLevel = (levelId: number) =>
  request<ScanEmptyResult>('POST', `${base}/stock-levels/${levelId}/empty-scans`);
/** createReplenishment 是人工调拨/入库登记（一次成交，双向同事务）。 */
export const createReplenishment = (body: {
  part_id: number;
  to_location_id: number;
  from_location_id?: number;
  qty: number;
  note?: string;
}) => request<ReplenishmentRow>('POST', `${base}/replenishments`, body);
export const receiveReplenishment = (id: number, body: { qty: number; note?: string }) =>
  request<ReplenishmentRow>('POST', `${base}/replenishments/${id}/receipts`, body);

/** StockMovementRow 是一条库存流水（append-only）。 */
export type StockMovementRow = {
  id: number;
  part_id: number;
  part_code: string;
  part_name: string;
  location_id: number;
  location_code: string;
  delta_qty: number;
  qty_after: number;
  /** issue / replenish_in / replenish_out / stocktake_adjust */
  movement_type: string;
  /** work_order / replenishment / stocktake */
  source_type: string;
  source_id: number;
  source_no: string;
  work_order_event_id?: number;
  substitute_for_part_id?: number;
  replace_back_due_at?: string;
  replaced_back_at?: string;
  actor_id?: number;
  actor_name: string;
  created_at: string;
};

export const listStockMovements = (p: Record<string, string | number | boolean | undefined> = {}) =>
  request<Page<StockMovementRow>>('GET', `${base}/stock-movements${qs(p as Record<string, string | number | undefined>)}`);
export const replaceBackMovement = (id: number, body: { replaced_back_at?: string; note?: string } = {}) =>
  request<StockMovementRow>('POST', `${base}/stock-movements/${id}/replace-back`, body);

// --- T-38 盘点 ---

/** 差异原因的 6 类闭集（PRD §3.3；方向由数字算，不由用户填）。 */
export type DiffReasonCode =
  | 'issue_unlogged'
  | 'logged_not_shipped'
  | 'wrong_location'
  | 'lost'
  | 'damaged'
  | 'legacy_mismatch';

export type StocktakeRow = {
  id: number;
  take_code: string;
  section_code: string;
  scope_all: boolean;
  /** draft / submitted */
  state: string;
  line_count: number;
  counted_count: number;
  unentered_count: number;
  excluded_count: number;
  created_by: number;
  submitted_by?: number;
  submitted_at?: string;
  /** 非空 = 已被某张重开单取代（旧单的账面已过期，不该再挡领用） */
  superseded_by?: number;
  elapsed_span_seconds?: number;
  created_at: string;
};

/** StocktakeDetail 在单头上加了相符率（分母口径随响应返回，页面照抄）。 */
export type StocktakeDetail = StocktakeRow & {
  rate: number;
  rate_denominator_note: string;
  diff_lines: number;
};

export type StocktakeItemRow = {
  id: number;
  stocktake_id: number;
  part_id: number;
  part_code: string;
  part_name: string;
  unit: string;
  part_enabled: boolean;
  part_discontinued: boolean;
  part_deleted: boolean;
  location_id: number;
  location_code: string;
  location_enabled: boolean;
  location_deleted: boolean;
  book_qty: number;
  /** null = 没盘（**不是 0**：0 是「盘出来是 0」） */
  actual_qty: number | null;
  /** unentered / counted / excluded */
  state: string;
  diff_reason: string;
  note: string;
  diff_qty: number | null;
  /** shortage / surplus / '' */
  direction: string;
  updated_at: string;
};

export type StocktakePreview = {
  estimated_rows: number;
  requires_double_confirm: boolean;
  all_confirm_threshold: number;
  scope_all: boolean;
};

export type StocktakeSummaryRow = {
  stocktake_id: number;
  take_code: string;
  section_code: string;
  submitted_at?: string;
  created_by: number;
  submitted_by?: number;
  submitted_lines: number;
  no_diff_lines: number;
  surplus_lines: number;
  surplus_qty: number;
  shortage_lines: number;
  shortage_qty: number;
  rate: number;
  elapsed_span_seconds?: number;
};

export const listStocktakes = (p: Record<string, string | number | undefined> = {}) =>
  request<Page<StocktakeRow>>('GET', `${base}/stocktakes${qs(p)}`);
/**
 * previewStocktake 先回答「这个范围会生成多少行」。
 *
 * 逗号分隔的 id 列表是服务端的既定写法（`location_ids=1,2&part_ids=7`），
 * 不能用重复参数。
 */
export const previewStocktake = (p: {
  location_ids?: string;
  part_ids?: string;
  all?: boolean;
  section_code?: string;
}) => request<StocktakePreview>('GET', `${base}/stocktakes/preview${qs({
  location_ids: p.location_ids,
  part_ids: p.part_ids,
  all: p.all === undefined ? undefined : String(p.all),
  section_code: p.section_code,
})}`);
export const stocktakeSummary = (p: Record<string, string | undefined> = {}) =>
  request<Page<StocktakeSummaryRow>>('GET', `${base}/stocktakes/summary${qs(p)}`);
export const createStocktake = (body: {
  scope: { location_ids?: number[]; part_ids?: number[]; all?: boolean };
  section_code?: string;
  confirm_all?: boolean;
}) => request<StocktakeDetail>('POST', `${base}/stocktakes`, body);
export const getStocktake = (id: number) => request<StocktakeDetail>('GET', `${base}/stocktakes/${id}`);
// ⚠️ 这里**故意不提供** deleteStocktake / reopenStocktake（P12）。
//
// 它们是 409 `mechops.stocktake_book_changed` 的两个出口，而那两个出口的
// method + path 由服务端在 `details.actions` 里给全（含已展开的真实单号）。
// 客户端再造一份"自己拼 /stocktakes/${id}/reopen"的入口，就多了一处"哪个 id"
// 的判断；它一旦与响应里的单号不一致（重开之后旧单被取代、用户点了另一张单），
// 就会打到一张不相干的单上。要执行这两个动作，走页面里的 runServerAction。
export const listStocktakeItems = (id: number, p: Record<string, string | number | undefined> = {}) =>
  request<Page<StocktakeItemRow>>('GET', `${base}/stocktakes/${id}/items${qs(p)}`);
export type StocktakeItemPatch = {
  item_id: number;
  actual_qty?: number;
  diff_reason?: string;
  note?: string;
};
export const patchStocktakeItems = (id: number, items: StocktakeItemPatch[]) =>
  request<StocktakeDetail>('PATCH', `${base}/stocktakes/${id}/items`, { items });
export const createStocktakeItem = (id: number, body: {
  part_id: number;
  location_id: number;
  actual_qty: number;
  diff_reason?: string;
  note?: string;
}) => request<StocktakeDetail>('POST', `${base}/stocktakes/${id}/items`, body);
export const excludeStocktakeItem = (id: number, itemId: number) =>
  request<StocktakeDetail>('POST', `${base}/stocktakes/${id}/items/${itemId}/exclude`);
/** submitStocktake 是唯一会改库存的盘点端点（409 = 账面已变，整单拒绝）。 */
export const submitStocktake = (id: number) =>
  request<StocktakeDetail>('POST', `${base}/stocktakes/${id}/submit`);

// ---------------------------------------------------------------------------
// T-52 / T-53：系统设置（运行开关 + 数据保留）与通知可达性
// ---------------------------------------------------------------------------

/**
 * OpsSettingItem 是一项运行开关的**当前生效值**与来源。
 *
 * `source` 是这一页最有用的字段：db = 有人在库里配了；default = 没配（按默认值
 * 跑）；stale = 上一轮读库失败、沿用旧快照；invalid = 库里存了个非法值、退回默认。
 * 没有它，"我改的值没生效"与"我从来没保存过"在界面上长得一模一样。
 */
export type OpsSettingItem = {
  key: string;
  kind: 'bool' | 'severity' | 'days';
  value: string;
  default: string;
  source: 'db' | 'default' | 'stale' | 'invalid' | string;
  min?: number;
  max?: number;
  unit?: string;
};

export type NotifyChannelRow = {
  id: number;
  name: string;
  channel_type: string;
  enabled: boolean;
  match_severity_min: string;
};

export type OpsSettingsView = {
  category: string;
  items: OpsSettingItem[];
  /** 热更新的最大延迟（秒）。页面上写死 30 会与实现漂移，所以读后端这个数。 */
  refresh_within_seconds: number;
  degraded: boolean;
  /** false = 后端没接配置库，所有值都是代码默认值。 */
  wired: boolean;
  notify: {
    channels_wired: boolean;
    channels: NotifyChannelRow[];
    enabled: boolean;
    min_severity: string;
  };
};

export type OpsSettingsPatch = {
  notifications_enabled?: boolean;
  notify_min_severity?: string;
  retention_status_history_days?: number;
  retention_fa_state_history_days?: number;
  retention_alert_labels_days?: number;
};

export type TestNotificationResult = {
  sent: number;
  failed: number;
  inhibited: boolean;
  inhibit_reason?: string;
  channels: NotifyChannelRow[];
  sent_at: string;
  /** 总开关的现状：关着的时候测试消息照样能发（那正是它的用处）。 */
  notifications_enabled: boolean;
};

export type RetentionTableStatus = {
  table: string;
  retention_days: number;
  enabled: boolean;
  /** false = 该表的清理端口没装配（≠ "没有过期数据"）。 */
  wired: boolean;
  overdue: number;
  /** false = 没测过。**绝不能当成 0**：验收口径是"数出来 0"。 */
  overdue_known: boolean;
  last_pruned: number;
  last_run_at?: string;
};

export type RetentionStatus = {
  tables: RetentionTableStatus[];
  batch_ceiling: number;
  pace_millis: number;
  degraded: boolean;
  sweep_at?: string;
  policy_source?: string;
};

export const getOpsSettings = () => request<OpsSettingsView>('GET', `${base}/settings`);
export const updateOpsSettings = (patch: OpsSettingsPatch) =>
  request<OpsSettingsView>('PATCH', `${base}/settings`, patch);
export const testNotification = (body: {
  channel_ids?: number[];
  severity?: string;
  subject?: string;
  body?: string;
} = {}) => request<TestNotificationResult>('POST', `${base}/notifications/test`, body);
export const getRetentionStatus = () => request<RetentionStatus>('GET', `${base}/retention/status`);

// ---------------------------------------------------------------------------
// T-45 知识检索（FR-601/602）
//
// 三件与响应结构绑定的事，改之前先读后端设计 §6.1：
//
//   · `retrieval_mode` 是**二值闭集** vector|keyword，**没有 hybrid**（口径
//     没定稿就不预埋）。前端必须在答案上方显示角标，否则用户不知道自己在看
//     关键词结果。
//   · `degraded` 四值 + 空串："没配密钥"与"向量库挂了"是两个不同的运维动作，
//     文案必须分开。
//   · 拒答是 **200**，`answer` 为 null。用 4xx 会让"没有匹配的知识"被渲染成
//     报错，而验收要的正是"没有证据时明确说不知道"。
// ---------------------------------------------------------------------------

export type KnowledgeRetrievalMode = 'vector' | 'keyword';

export type KnowledgeDegraded =
  | ''
  | 'embedder_unconfigured'
  | 'qdrant_unavailable'
  | 'index_lagging'
  | 'index_stale';

export type KnowledgeSection = {
  entry_code: string;
  anchor: 'symptom' | 'cause' | 'actions' | 'conditions';
  heading: string;
  text: string;
};

export type KnowledgeCitation = {
  entry_code: string;
  title: string;
  version: number;
  anchor: string;
  heading: string;
  snippet: string;
  url: string;
  /** true = 相关度不足，仅供参考（below_threshold 的拒答仍给线索）。 */
  weak: boolean;
};

export type KnowledgeSearchResult = {
  retrieval_mode: KnowledgeRetrievalMode;
  degraded: KnowledgeDegraded;
  /** 阈值回显：口径变化对用户/评测可见。 */
  min_score: number;
  refusal: { refused: boolean; reason: '' | 'no_evidence' | 'below_threshold'; message: string };
  answer: { mode: 'extractive'; sections: KnowledgeSection[] } | null;
  citations: KnowledgeCitation[];
  took_ms: number;
  total: number;
};

export const searchKnowledge = (params: {
  q: string;
  fault_code?: string;
  resource_type?: string;
  limit?: number;
}) => {
  const qs = new URLSearchParams();
  qs.set('q', params.q);
  if (params.fault_code) qs.set('fault_code', params.fault_code);
  if (params.resource_type) qs.set('resource_type', params.resource_type);
  if (params.limit) qs.set('limit', String(params.limit));
  return request<KnowledgeSearchResult>('GET', `${base}/knowledge/search?${qs.toString()}`);
};

/**
 * incKnowledgeHit 在用户点开引用时调用（`POST .../hits`）。
 *
 * 它用 `knowledge:list` 权限（"我读了这条"，任何能读的人都能触发），并且是
 * 唯一**写库但不记审计**的知识端点 —— 一分钟几十次的操作写进审计只会灌满表。
 * 失败静默：点开引用这个动作本身不该因为统计失败而报错。
 */
export const incKnowledgeHit = (entryCode: string) =>
  request<{ hit_count: number }>(
    'POST',
    `${base}/knowledge/entries/${encodeURIComponent(entryCode)}/hits`,
    {},
  ).catch(() => ({ hit_count: 0 }));

export type KnowledgeEntryView = {
  entry_code: string;
  title: string;
  fault_code: string;
  fault_family: string;
  resource_type: string;
  symptom: string;
  cause: string;
  actions: string[];
  conditions: string[];
  tags: string[];
  status: 'draft' | 'published' | 'archived';
  version: number;
  self_reviewed: boolean;
  /** 投稿人。与审核人（reviewed_by）相同 ⇒ 这次发布是自审（裁决 R-2）。 */
  created_by: number;
  created_by_name: string;
  reviewed_by?: number | null;
  reviewed_by_name: string;
  reviewed_at: string | null;
  published_at: string | null;
  archived_at?: string | null;
  archive_reason: string;
  /** 非空 = 这条知识来自某张工单的复盘候选（一单一知识，索引级不变量）。 */
  source_order_id?: number | null;
  hit_count: number;
  adopt_count: number;
  created_at: string;
  updated_at: string;
  /** 四个固定锚点（顺序即正文展示顺序），详情页按它渲染分段标题。 */
  anchors: string[];
  index: { state: 'pending' | 'indexed' | 'failed'; attempts: number; error: string; indexed_at: string | null };
  /**
   * 只在**正文变更导致退回 draft** 时为 true。这不是错误，是状态迁移 —— 响应
   * 必须说清楚，否则前端会把"保存成功但状态变了"渲染成失败。
   */
  requires_review?: boolean;
  review_reset?: boolean;
};

/**
 * getKnowledgeEntry 只在**点开引用**时调用（引用 URL 带 ?code=）。
 *
 * 它是 T-45 最小页的第二半：没有它，"引用可点击"就只能跳到同一个页面的同一
 * 个空状态 —— 点了等于没点，而验收原文是"引用可点击"。
 */
export const getKnowledgeEntry = (entryCode: string) =>
  request<KnowledgeEntryView>('GET', `${base}/knowledge/entries/${encodeURIComponent(entryCode)}`);

// ---------------------------------------------------------------------------
// T-54：知识条目 CRUD / 审核发布 / 候选队列（FR-601）与绩效、周期报表（FR-704/705）
//
// 这一段的形状全部按 `internal/manager/server/mechops/routes.go` 与
// `handler_knowledge.go` / `handler_performance.go` 逐个核对过，四条与语义绑定的
// 细节写在各自类型旁边（退回 draft 不是失败、驳回不写库、自审要留痕、ad_hoc 的
// type 只接受 ad_hoc）。前端不在这里做任何授权判断 —— 按钮显不显示由
// `menuCanWrite` 决定，真正的裁决永远在服务端的 403。
// ---------------------------------------------------------------------------

/** KnowledgeEntryPatch 是 PATCH /knowledge/entries/{code} 的请求体（全可选）。 */
export type KnowledgeEntryPatch = {
  title?: string;
  symptom?: string;
  cause?: string;
  actions?: string[];
  conditions?: string[];
  tags?: string[];
  fault_code?: string;
  resource_type?: string;
  fault_family?: string;
};

/** KnowledgeEntryInput 是 POST /knowledge/entries 的请求体。 */
export type KnowledgeEntryInput = {
  title: string;
  symptom?: string;
  cause?: string;
  actions?: string[];
  conditions?: string[];
  tags?: string[];
  fault_code?: string;
  resource_type?: string;
  /** 非空 = 这条知识来自某张工单的复盘候选（带 candidate_index 会比对 title 防串行）。 */
  source?: { order_id: number; candidate_index?: number };
  /** 非空 = 建完**同一个事务**里直接发布（只接受 approve）。 */
  review?: { decision: 'approve' | 'reject'; note: string };
};

export type KnowledgeQuery = {
  status?: string;
  fault_code?: string;
  resource_type?: string;
  q?: string;
  /** 'true' / 'false' —— 传布尔会被 qs() 跳过，所以这里是字符串三值。 */
  self_reviewed?: string;
  page?: number;
  page_size?: number;
};

export const listKnowledgeEntries = (p: KnowledgeQuery = {}) =>
  request<Page<KnowledgeEntryView>>('GET', `${base}/knowledge/entries${qs(p)}`);

export const createKnowledgeEntry = (body: KnowledgeEntryInput) =>
  request<KnowledgeEntryView>('POST', `${base}/knowledge/entries`, body);

export const updateKnowledgeEntry = (entryCode: string, body: KnowledgeEntryPatch) =>
  request<KnowledgeEntryView>(
    'PATCH',
    `${base}/knowledge/entries/${encodeURIComponent(entryCode)}`,
    body,
  );

export const deleteKnowledgeEntry = (entryCode: string) =>
  request<{ ok: boolean }>('DELETE', `${base}/knowledge/entries/${encodeURIComponent(entryCode)}`);

/**
 * publishKnowledgeEntry 是审核动作。
 *
 * `decision=approve` 发布（version+1）；`decision=reject` **不写库**，只落审计
 * （响应的 status 仍是 draft）。自审（created_by == 审核人）时 approve 的 note
 * 必填 ≥5 字（裁决 R-2）—— 前端拿不到调用者 id，所以对两种 decision 都要求
 * ≥5 字：那比后端更严格，永远不会让一次本该成功的审核被 400 打回。
 */
export const publishKnowledgeEntry = (
  entryCode: string,
  body: { decision: 'approve' | 'reject'; note: string },
) =>
  request<KnowledgeEntryView>(
    'POST',
    `${base}/knowledge/entries/${encodeURIComponent(entryCode)}/publish`,
    body,
  );

export const archiveKnowledgeEntry = (entryCode: string, reason: string) =>
  request<KnowledgeEntryView>(
    'POST',
    `${base}/knowledge/entries/${encodeURIComponent(entryCode)}/archive`,
    { reason },
  );

/** restoreKnowledgeEntry 恢复到 draft（绝不直接回 published，否则审核可被绕过）。 */
export const restoreKnowledgeEntry = (entryCode: string) =>
  request<KnowledgeEntryView>('POST', `${base}/knowledge/entries/${encodeURIComponent(entryCode)}/restore`, {});

/** reindexKnowledgeEntry 是"我马上要重试索引"的逃生门（next_index_at = NULL）。 */
export const reindexKnowledgeEntry = (entryCode: string) =>
  request<KnowledgeEntryView>('POST', `${base}/knowledge/entries/${encodeURIComponent(entryCode)}/reindex`, {});

/**
 * KnowledgeCandidateGroup 是审核队列的一组候选（一张已复盘工单的 review_json）。
 *
 * ⚠️ 这两个类型在 Go 侧**没有 json tag**（`ports.go` 的 CandidateGroup /
 * CandidateItem），所以线上的字段名是 PascalCase（`OrderID` / `Candidates`）。
 * `listKnowledgeCandidates` 因此做一次键名归一 —— 后端哪天补上 snake_case tag，
 * 这一页不该静默变成一张全空的队列。
 */
export type KnowledgeCandidateItem = {
  index: number;
  title: string;
  body: string;
  tags: string[];
  submitted_by: number;
  submitted_at: string;
};

export type KnowledgeCandidateGroup = {
  order_id: number;
  order_no: string;
  order_title: string;
  reviewed_at: string | null;
  candidates: KnowledgeCandidateItem[];
  /** 非空 = 这张单已经产出过知识（uk_kb_source 命中），采纳按钮应禁用。 */
  promoted_entry_code: string;
  promoted_entry_title: string;
  /** 为什么这一行暂时不能采纳（空串 = 可以）。 */
  blocked_reason: string;
};

/**
 * ⚠️ 两个拼写都要吃下（PascalCase **和** snake_case）。
 *
 * Go 侧 `CandidateGroup` / `CandidateItem`（`biz/mechops/ports.go:3345/3366`）
 * 今天**没有 json tag**，线上字段名是 `OrderID` / `Candidates` 这一套。但"没有 tag"
 * 是一个会被顺手补上的细节：只要有人在那边加上 `json:"order_id"`，只读 PascalCase
 * 的 normalizer 就会把每个字段读成 undefined —— 队列变成 N 组
 * `{order_id: 0, candidates: []}` 的空组，页面看着"正常"而工作单号全空。
 * 那正是这一层存在的理由（静默的类型漂移），所以这里两种写法都接受。
 */
type RawCandidateGroup = Partial<{
  OrderID: number;
  OrderNo: string;
  OrderTitle: string;
  ReviewedAt: string | null;
  Candidates: RawCandidateItem[];
  PromotedEntryCode: string;
  PromotedEntryTitle: string;
  BlockedReason: string;
  order_id: number;
  order_no: string;
  order_title: string;
  reviewed_at: string | null;
  candidates: RawCandidateItem[];
  promoted_entry_code: string;
  promoted_entry_title: string;
  blocked_reason: string;
}>;

type RawCandidateItem = Partial<{
  Index: number;
  Title: string;
  Body: string;
  Tags: string[];
  SubmittedBy: number;
  SubmittedAt: string;
  index: number;
  title: string;
  body: string;
  tags: string[];
  submitted_by: number;
  submitted_at: string;
}>;

function normalizeCandidateGroup(raw: RawCandidateGroup): KnowledgeCandidateGroup {
  return {
    order_id: Number(raw.OrderID ?? raw.order_id ?? 0),
    order_no: raw.OrderNo ?? raw.order_no ?? '',
    order_title: raw.OrderTitle ?? raw.order_title ?? '',
    reviewed_at: raw.ReviewedAt ?? raw.reviewed_at ?? null,
    candidates: (raw.Candidates ?? raw.candidates ?? []).map((c) => ({
      index: Number(c.Index ?? c.index ?? 0),
      title: c.Title ?? c.title ?? '',
      body: c.Body ?? c.body ?? '',
      tags: c.Tags ?? c.tags ?? [],
      submitted_by: Number(c.SubmittedBy ?? c.submitted_by ?? 0),
      submitted_at: c.SubmittedAt ?? c.submitted_at ?? '',
    })),
    promoted_entry_code: raw.PromotedEntryCode ?? raw.promoted_entry_code ?? '',
    promoted_entry_title: raw.PromotedEntryTitle ?? raw.promoted_entry_title ?? '',
    blocked_reason: raw.BlockedReason ?? raw.blocked_reason ?? '',
  };
}

export async function listKnowledgeCandidates(
  p: { dom?: string; since?: string; limit?: number } = {},
): Promise<Page<KnowledgeCandidateGroup>> {
  const page = await request<Page<RawCandidateGroup>>('GET', `${base}/knowledge/candidates${qs(p)}`);
  return { items: (page.items ?? []).map(normalizeCandidateGroup), total: page.total ?? 0 };
}

// --- 绩效五维（FR-704） -----------------------------------------------------

/** PerfRate 是分子 / 分母 / 万分比三件套（rate_bp 在 0 分母时是 null，不是 0）。 */
export type PerfRate = { num: number; den: number; rate_bp: number | null };
export type PerfHandle = { num: number; den: number; minutes: number | null };
export type PerfAvail = { num: number; den: number; rate_bp: number | null; clipped: boolean };

/** PerfMetrics 是六指标的响应形状（FR-704 原文那六个）。 */
export type PerfMetrics = {
  received: number;
  timeliness: PerfRate;
  repair: PerfRate;
  rework: PerfRate;
  handle: PerfHandle;
  availability: PerfAvail;
};

/** PerfAdditive 是 14 个可加基数 —— 「五维之和 = 总量」只在这个结构上成立。 */
export type PerfAdditive = {
  received: number;
  cancelled: number;
  resolved: number;
  sla_judgeable: number;
  sla_met: number;
  labeled: number;
  rework_yes: number;
  repair_minutes_sum: number;
  avail_up_cnt: number;
  avail_total_cnt: number;
  cost_complete_n: number;
  cost_complete_cent: number;
  cost_closed_n: number;
  cost_known_cent: number;
};

export type PerfBucket = {
  bucket: string;
  label: string;
  additive: PerfAdditive;
  metrics: PerfMetrics;
};

export type PerfTotal = { additive: PerfAdditive; metrics: PerfMetrics };

export type PerfDimension = {
  dim: string;
  label: string;
  buckets: PerfBucket[];
  total: PerfTotal;
};

/**
 * PerfDrift 是"锁后窗口内又被改动的工单"。
 *
 * `since` 为 null = 还没锁（没有口径时刻可对），此时 orders = 0。stale 为 true 表示
 * 锁后补录落到了已锁窗口的单 —— D-2 的裁决是「单算下一期，但必须看得见」，
 * 这一页就是它"被看见"的地方。
 */
export type PerfDrift = { since: string | null; orders: number; stale: boolean };

export type PerformanceView = {
  period_key: string;
  period_from: string;
  period_to: string;
  scope_key: string;
  /** snapshot（已锁 → 读快照）或 live（未锁 → 实时聚合）。 */
  source: 'live' | 'snapshot';
  locked: boolean;
  locked_at: string | null;
  locked_by: number | null;
  as_of: string;
  cohort: { received: number; cancelled: number; effective: number };
  metrics: PerfMetrics;
  dimensions: PerfDimension[];
  labeled_ratio: PerfRate;
  drift: PerfDrift;
  availability_clipped: boolean;
};

export type PerfLockRow = {
  period_key: string;
  period_from: string;
  period_to: string;
  scope_key: string;
  locked_at: string | null;
  locked_by: number;
  as_of: string | null;
  buckets: number;
};

export type LockResult = {
  period_key: string;
  scope_key: string;
  locked: boolean;
  locked_at: string;
  locked_by: number;
  as_of: string;
  buckets: number;
};

export type PerformanceQuery = {
  /** 日历格子：2026-11（月）/ 2026-W46（周）/ 2026-11-10（日）。空 = 缺省周期。 */
  period?: string;
  /** all（缺省）或 dom:G3。 */
  scope?: string;
  /** 逗号分隔，空 = 五维全给。 */
  dims?: string;
  page?: number;
  page_size?: number;
};

export const getPerformance = (p: PerformanceQuery = {}) =>
  request<PerformanceView>('GET', `${base}/performance${qs(p)}`);

export const listPerformanceLocks = (p: { page?: number; page_size?: number } = {}) =>
  request<Page<PerfLockRow>>('GET', `${base}/performance/locks${qs(p)}`);

/**
 * lockPerformance 冻结一个周期的快照。
 *
 * 锁 = 快照冻结（不是"一个布尔值"）：「锁定后不可改」只有在"读过的那份数被存下来
 * 了"时才成立。重复锁 → 409（带既有锁信息）。
 */
export const lockPerformance = (body: { period: string; scope?: string; note?: string }) =>
  request<LockResult>('POST', `${base}/performance/locks`, body);

/**
 * performanceExportUrl 是 CSV 导出地址（FR-704「导出留痕」）。
 *
 * 未锁也允许导出（那是最容易被当成"正式结论"带走的一份数，最该留痕），文件名
 * 会带 `-live` 后缀 —— 所以导出的文件本身就能看出它是实时数还是快照数。
 */
export const performanceExportUrl = (p: PerformanceQuery = {}) =>
  `/api/v1${base}/performance/export${qs({ period: p.period, scope: p.scope, dims: p.dims })}`;
export const exportPerformanceCsv = (p: PerformanceQuery = {}) =>
  downloadFile(
    `${base}/performance/export${qs({ period: p.period, scope: p.scope, dims: p.dims })}`,
    'mechops-performance.csv',
  );

// --- 周期报表（FR-705） -----------------------------------------------------

/** 四类报表名。ad_hoc 只出现在跑批上 —— 它不是排期（没有 cron、没有"下一次"）。 */
export type ReportType = 'daily' | 'weekly' | 'monthly' | 'ad_hoc';

export type ReportSchedule = {
  id: number;
  name: string;
  kind: ReportType;
  cron_spec: string;
  timezone: string;
  scope_key: string;
  channel_ids: number[];
  enabled: boolean;
  next_fire_at: string | null;
  last_fire_at: string | null;
  last_report_id: string;
  created_by: number;
  created_at: string;
};

/** delivery_state 是四态闭集：skipped（排期没配渠道，不是失败）/ sent / partial / failed。 */
export type ReportDeliveryState = 'skipped' | 'sent' | 'partial' | 'failed' | '';

export type ReportRun = {
  id: number;
  report_type: ReportType;
  period_key: string;
  period_from: string;
  period_to: string;
  scope_key: string;
  schedule_id?: number;
  report_id: string;
  /** pending / generating / ready / failed。 */
  status: string;
  error_msg: string;
  delivery_state: ReportDeliveryState;
  delivery_json: string;
  /** 手动重发次数，上限 3（第 4 次会被 409 挡掉）。 */
  redeliver_count: number;
  generated_at?: string | null;
  perf_locked: boolean;
  avail_clipped: boolean;
  created_by: number;
  created_at: string;
  /** existing=true 承诺"什么都没发生"（同一窗口已经跑过）。 */
  existing?: boolean;
  /** retried=true = failed 之后的重跑（仍写在同一行上）。 */
  retried?: boolean;
};

export type RedeliverResult = {
  run_id: number;
  attempt: number;
  delivery_state: ReportDeliveryState;
  delivery_json: string;
  outcomes: { channel_id: number; channel_type?: string; status: string; sent_at: string; error?: string }[];
};

export const listReportSchedules = () =>
  request<Page<ReportSchedule>>('GET', `${base}/reports/schedules`);

export const createReportSchedule = (body: {
  kind: Exclude<ReportType, 'ad_hoc'>;
  name?: string;
  cron_spec?: string;
  timezone?: string;
  scope?: string;
  channel_ids?: number[];
}) => request<ReportSchedule>('POST', `${base}/reports/schedules`, body);

/**
 * updateReportSchedule 只发改动过的字段。
 *
 * 空 PATCH 会被后端 400 拒绝（"我点了保存但什么都没变"是最常见的客户端 bug），
 * 所以调用方必须先攒出 diff —— 全量发送既改不到别的字段，也会把"只想停用"误
 * 写成"顺手清了时区"。
 */
export const updateReportSchedule = (
  id: number,
  body: { enabled?: boolean; channel_ids?: number[]; timezone?: string; name?: string },
) => request<ReportSchedule>('PATCH', `${base}/reports/schedules/${id}`, body);

/** runReportScheduleNow 立刻跑"当期"（窗口由平台的 PeriodFor 算，不接受 from/to）。 */
export const runReportScheduleNow = (id: number) =>
  request<ReportRun>('POST', `${base}/reports/schedules/${id}/run-now`, {});

/**
 * triggerReportRun 是 ad_hoc 触发。
 *
 * 返回 200 而不是 201：幂等接口的两种结果（新建 / 命中既有）用同一个状态码加一个
 * `existing` 布尔位 —— 同窗口第二次触发**一次都不调生成**，`reports` 表不会多出
 * 第二行。type 只接受 'ad_hoc'（其它周期请用排期的 run-now）。
 */
export const triggerReportRun = (body: { type?: 'ad_hoc'; from: string; to: string; scope?: string }) =>
  request<ReportRun>('POST', `${base}/reports/runs`, body);

export const listReportRuns = (p: { type?: string; period?: string; status?: string; page?: number; page_size?: number } = {}) =>
  request<Page<ReportRun>>('GET', `${base}/reports/runs${qs(p)}`);

export const getReportRun = (id: number) => request<ReportRun>('GET', `${base}/reports/runs/${id}`);

/**
 * redeliverReportRun 重发（手动、上限 3 次）。
 *
 * **不重新生成内容**：重发 ≠ 重算。快照语义下重算会改数，而这条 run 已经是"发出去
 * 过"的事实。ad_hoc 跑批没有排期也就没有渠道 → 400 mechops.report_no_channels。
 */
export const redeliverReportRun = (id: number) =>
  request<RedeliverResult>('POST', `${base}/reports/runs/${id}/redeliver`, {});

/** REPORT_TYPE_LABELS 是四类报表的中英文名（与后端 reportKindLabel 同口径）。 */
export const REPORT_TYPE_LABELS: Record<string, [string, string]> = {
  daily: ['日报', 'Daily'],
  weekly: ['周报', 'Weekly'],
  monthly: ['月报', 'Monthly'],
  ad_hoc: ['专项', 'Ad hoc'],
};

/** REPORT_STATUS_LABELS 是跑批状态的中英文名。 */
export const REPORT_STATUS_LABELS: Record<string, [string, string]> = {
  pending: ['待生成', 'Pending'],
  generating: ['生成中', 'Generating'],
  ready: ['已生成', 'Ready'],
  failed: ['失败', 'Failed'],
};

/** REPORT_DELIVERY_LABELS 是投递四态的中英文名（skipped 不是失败）。 */
export const REPORT_DELIVERY_LABELS: Record<string, [string, string]> = {
  '': ['未投递', 'Not delivered'],
  skipped: ['未配置渠道', 'No channels'],
  sent: ['已送达', 'Delivered'],
  partial: ['部分送达', 'Partly delivered'],
  failed: ['投递失败', 'Delivery failed'],
};

// ---------------------------------------------------------------------------
// FR-108 / FR-109 省标编码与编码申请审批（T-67）
//
// 类型逐字对齐后端的 JSON tag（model/mechops/code_request.go 与
// biz/mechops/code_request_uc.go 的 CodeRequestView）：字段名一个字母都不能猜，
// 猜错的表现是"响应解析出来了但某个字段永远是 undefined"，而那种错误不会抛。
//
// 错误码（9 个）用 CODE_REQUEST_ERROR_TEXT 映射成可读句子 —— 后端把
// `code` 放进错误体（errorBody.code），前端按 code 分支、不按文案匹配。
// ---------------------------------------------------------------------------

/** CodeRequestStatus 是申请单的五态闭集（approved / cancelled 是终态）。 */
export type CodeRequestStatus = 'draft' | 'submitted' | 'approved' | 'rejected' | 'cancelled';

/** CodeDictType 是字典类型的五值闭集（与后端 biz.AllDictTypes 一致）。 */
export type CodeDictType = 'equ_name' | 'equ_position' | 'component' | 'attribute' | 'core_param';

export const CODE_REQUEST_STATUS_LABELS: Record<CodeRequestStatus, [string, string]> = {
  draft: ['草稿', 'Draft'],
  submitted: ['待审批', 'Submitted'],
  approved: ['已通过（已赋码）', 'Approved'],
  rejected: ['已驳回', 'Rejected'],
  cancelled: ['已取消', 'Cancelled'],
};

export const CODE_REQUEST_STATUS_ORDER: CodeRequestStatus[] = [
  'draft', 'submitted', 'approved', 'rejected', 'cancelled',
];

/** SYSTEM_CODES 是系统码闭集（XT1~XT5 业务系统 + XT9 其他）。 */
export const SYSTEM_CODES = ['XT1', 'XT2', 'XT3', 'XT4', 'XT5', 'XT9'] as const;

export const SYSTEM_CODE_LABELS: Record<string, [string, string]> = {
  XT1: ['监控', 'Surveillance'],
  XT2: ['收费', 'Tolling'],
  XT3: ['通信', 'Communication'],
  XT4: ['供配电', 'Power'],
  XT5: ['隧道机电', 'Tunnel M&E'],
  XT9: ['其他', 'Other'],
};

export const CODE_DICT_TYPE_LABELS: Record<CodeDictType, [string, string]> = {
  equ_name: ['设备名称码', 'Equipment name code'],
  equ_position: ['安装位置码', 'Installation position code'],
  component: ['部件码', 'Component code'],
  attribute: ['属性码', 'Attribute code'],
  core_param: ['核心参数码', 'Core parameter code'],
};

export const CODE_DICT_TYPE_ORDER: CodeDictType[] = [
  'equ_name', 'equ_position', 'component', 'attribute', 'core_param',
];

/** MAX_REQUEST_QTY 是单张申请单的数量上限（契约）。 */
export const MAX_REQUEST_QTY = 50;

/** PENDING_CODE_PREFIX 是待赋码占位主码前缀（绝不匹配省标主码正则）。 */
export const PENDING_CODE_PREFIX = 'PENDING-';

/**
 * PROVINCE_CODE_PATTERN 是省标主码格式 `{system}-{equ}-{position}-{seq4}`。
 *
 * 镜像后端 biz.ProvinceCodePattern（位置段是字母数字短段，允许单个连字符）：
 * 后端是唯一裁决处，这里只用于「格式校验」这一行提示文字。
 */
export const PROVINCE_CODE_PATTERN = /^(?:XT[1-5]|XT9)-SB\d{3}-[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*-\d{4}$/;

/** validateProvinceCode 判断字符串是否符合省标主码格式。 */
export function validateProvinceCode(code: string | null | undefined): boolean {
  const v = (code ?? '').trim();
  return v !== '' && PROVINCE_CODE_PATTERN.test(v);
}

/** STD_STATUS_LABELS 是派生只读的省标状态（后端 DeriveStdStatus：1/2/3）。 */
export const STD_STATUS_LABELS: Record<string, [string, string]> = {
  '1': ['正常', 'Normal'],
  '2': ['故障', 'Fault'],
  '3': ['报废', 'Retired'],
};

/** CODE_STATE_LABELS 是资源赋码状态（pending = 待审批赋码的草稿）。 */
export const CODE_STATE_LABELS: Record<string, [string, string]> = {
  approved: ['已赋码', 'Code approved'],
  pending: ['待审批赋码', 'Pending code approval'],
};

/** CODE_REQUEST_ERROR_TEXT 把 9 个业务错误码翻成可执行的中英文句子。 */
export const CODE_REQUEST_ERROR_TEXT: Record<string, [string, string]> = {
  'mechops.code_self_approval': ['申请人不能审批自己的申请（四眼原则）', 'You cannot approve your own request (four-eyes rule)'],
  'mechops.code_approve_forbidden': ['只有运维管理员（A）能审批、驳回或维护字典', 'Only the operations admin (A) may approve, reject or maintain dictionaries'],
  'mechops.code_dom_forbidden': ['只能操作本中心的申请单', 'You can only act on requests of your own centre'],
  'mechops.code_export_forbidden': ['当前账号没有导出编码清单的权限（mechops:resources:export）', 'This account lacks mechops:resources:export for exporting code lists'],
  'mechops.code_request_state_invalid': ['申请单当前状态不允许这个操作，请刷新后重试', 'The request is not in a state that allows this action — refresh and retry'],
  'mechops.code_dict_missing': ['所选编码不在可用字典中，请改选或先维护字典版本', 'A code is not in the active dictionary — pick another or add a dictionary version first'],
  'mechops.code_dict_duplicate': ['该条目码已存在（含历史与未生效版本）', 'That dictionary code already exists (history and future versions included)'],
  'mechops.code_dict_version_conflict': ['字典版本已被他人更新，请刷新后重试', 'Someone else updated the dictionary first — refresh and retry'],
  'mechops.code_not_approved': ['未审批赋码的草稿资源：不得进入在役、启用采集或贴标打印', 'A draft asset pending code approval cannot enter service, collect, or print a label'],
};

/** CODE_REQUEST_STATUS_TONE 是状态徽标的色调（Chip tone）。 */
export const CODE_REQUEST_STATUS_TONE: Record<CodeRequestStatus, 'default' | 'warning' | 'success' | 'danger' | 'info'> = {
  draft: 'default',
  submitted: 'warning',
  approved: 'success',
  rejected: 'danger',
  cancelled: 'info',
};

/** CodeDictEntry 是一个字典条目（added_codes_json 的元素形状）。 */
export type CodeDictEntry = { code: string; name: string };

/** CodeRequest 是 mechops_code_requests 的一行（后端 model 的 JSON 形状）。 */
export type CodeRequest = {
  id: number;
  request_no: string;
  applicant_id: number;
  applicant: string;
  sys_org: string;
  dom: string;
  system_code: string;
  equ_code: string;
  equ_name: string;
  equ_position_code: string;
  qty: number;
  purpose: string;
  status: CodeRequestStatus;
  approver_id?: number;
  approver: string;
  submitted_at?: string;
  approved_at?: string;
  reject_reason: string;
  assigned_codes_json: string;
  assigned_resource_ids_json: string;
  created_at: string;
  updated_at: string;
};

/**
 * CodeRequestView 是列表 / 详情 / 状态迁移端点的统一响应。
 *
 * 四个派生字段（overdue / assigned_codes / pending_drafts / allowed_next）都在
 * 后端算好：前端不再自带一份状态机与超时阈值副本 —— 那份副本一定会漂开。
 */
export type CodeRequestView = CodeRequest & {
  overdue: boolean;
  assigned_codes: string[];
  assigned_resource_ids?: number[];
  pending_drafts?: number;
  allowed_next: string[];
};

/** CodeDictVersion 是一个字典版本（追加式，版本号同类型内递增）。 */
export type CodeDictVersion = {
  id: number;
  dict_type: CodeDictType;
  version: string;
  added_codes_json: string;
  /**
   * deprecated_codes_json 是本版**停用**的条目（docs/22 §4.1，形状同 added_codes_json）。
   *
   * 后端列为可空：加列之前写进去的旧行是 `null`（不是 `[]`）→ 前端一律走
   * `parseDictEntries`（`null`/`undefined` → 空数组），不要直接 JSON.parse。
   * 停用**不可逆**（没有重新启用的版本），且只对**已生效**版本生效（F1/F2）。
   */
  deprecated_codes_json?: string | null;
  effective_at: string;
  owner_id: number;
  owner: string;
  remark: string;
  change_request_id?: number;
  created_at: string;
  updated_at: string;
};

/** CodeQueryRow 是编码查询/导出的一行（未命中时 exists=false 的单行）。 */
export type CodeQueryRow = {
  code: string;
  format_ok: boolean;
  exists: boolean;
  legacy_matched: boolean;
  resource_id?: number;
  name: string;
  type_code: string;
  dom: string;
  lifecycle_state: string;
  code_state: string;
  site_name: string;
  std_status: string;
  legacy_code?: string;
};

/** CodeRequestPayload 是新建 / 修改申请单的请求体（空字段 = 不改）。 */
export type CodeRequestPayload = {
  dom?: string;
  sys_org?: string;
  system_code?: string;
  equ_code?: string;
  equ_name?: string;
  equ_position_code?: string;
  qty?: number;
  purpose?: string;
};

/**
 * CodeDictVersionPayload 是新增字典版本的请求体。
 *
 * `added_codes` 与 `deprecated_codes` **至少给一个**（docs/22 §4.4 ②′）：只停用
 * 一版时可以给 `added_codes: []` + `deprecated_codes: [...]`；两者都空 → 400。
 */
export type CodeDictVersionPayload = {
  dict_type: CodeDictType;
  added_codes?: CodeDictEntry[];
  deprecated_codes?: CodeDictEntry[];
  effective_at?: string;
  remark?: string;
  expected_version?: string;
};

/** parseDictEntries 解 added_codes_json（脏值 → 空数组，不抛）。 */
export function parseDictEntries(raw: string | undefined | null): CodeDictEntry[] {
  if (!raw) return [];
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    return parsed.filter((e): e is CodeDictEntry => Boolean(e) && typeof (e as CodeDictEntry).code === 'string');
  } catch {
    return [];
  }
}

export const listCodeRequests = (p: {
  status?: string; dom?: string; keyword?: string; page?: number; page_size?: number;
} = {}) => request<Page<CodeRequestView>>('GET', `${base}/code-requests${qs(p)}`);

export const createCodeRequest = (body: CodeRequestPayload) =>
  request<CodeRequestView>('POST', `${base}/code-requests`, body);

export const getCodeRequest = (id: number) => request<CodeRequestView>('GET', `${base}/code-requests/${id}`);

export const updateCodeRequest = (id: number, body: CodeRequestPayload) =>
  request<CodeRequestView>('PATCH', `${base}/code-requests/${id}`, body);

export const submitCodeRequest = (id: number) =>
  request<CodeRequestView>('POST', `${base}/code-requests/${id}/submit`, {});

export const cancelCodeRequest = (id: number) =>
  request<CodeRequestView>('POST', `${base}/code-requests/${id}/cancel`, {});

export const approveCodeRequest = (id: number) =>
  request<CodeRequestView>('POST', `${base}/code-requests/${id}/approve`, {});

export const rejectCodeRequest = (id: number, reason: string) =>
  request<CodeRequestView>('POST', `${base}/code-requests/${id}/reject`, { reason });

export const listCodeDictVersions = (dict_type?: string) =>
  request<Page<CodeDictVersion>>('GET', `${base}/code-dict/versions${qs({ dict_type })}`);

export const addCodeDictVersion = (body: CodeDictVersionPayload) =>
  request<CodeDictVersion>('POST', `${base}/code-dict/versions`, body);

export const queryCodes = (p: { keyword?: string; dom?: string; include_legacy?: number } = {}) =>
  request<Page<CodeQueryRow>>('GET', `${base}/code-query${qs(p)}`);

/**
 * exportCodeQueryCsv 下载编码查询 CSV。
 *
 * 与 exportResourcesCsv 同一手法（fetch 带 Authorization 取 blob）：老的
 * `window.location.href` 导航不带 bearer，真实点击只会得到 401。
 */
export const exportCodeQueryCsv = (p: { keyword?: string; dom?: string; include_legacy?: number } = {}) =>
  downloadFile(`${base}/code-query/export${qs(p)}`, 'mechops-code-query.csv');
