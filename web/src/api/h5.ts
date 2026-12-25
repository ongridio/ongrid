// 现场端（H5）API 客户端 —— T-24。
//
// 为什么不复用 src/api/client.ts 的 request()：
//
//   1. request() 会往每个请求挂 `Authorization: Bearer <localStorage token>`。
//      H5 的身份是 HttpOnly cookie（见 biz/mechops/h5_uc.go:117），现场端压根
//      没有 localStorage token —— 挂一个 undefined 或空串只会让服务端更难分流。
//   2. request() 在 401 时会去 refresh、失败即 logout。H5 没有 refresh token，
//      这条路必然走到 logout，等于"cookie 过期"被渲染成"账号被踢"。
//   3. credentials 必须显式为 'same-origin'：cookie 是鉴权凭据本身，不能靠
//      fetch 的默认值（将来谁把 BASE 改成跨域绝对地址，默认值就静默不带 cookie）。
//
// 因此这里的封装刻意**小而笨**：一次 fetch、解析、抛 H5ApiError，不重试不刷新。

const BASE = '/api/v1';

/**
 * H5 终端标识请求头（DT-C-07 终端绑定）。
 *
 * 每个浏览器安装实例生成一次并持久化在本地；登录时服务端把它写进会话 token
 * 的 device_id claim，后续每个 H5 请求由 auth 中间件核对同一个请求头 ——
 * 换一台终端重放 cookie 会被 403 h5_device_mismatch 拒绝。
 */
export const H5_DEVICE_HEADER = 'X-H5-Device-Id';
const DEVICE_ID_KEY = 'ongrid.h5.deviceId';

/** getH5DeviceId 读取或生成当前安装实例的终端标识（UUID）。 */
export function getH5DeviceId(): string {
  try {
    const saved = localStorage.getItem(DEVICE_ID_KEY);
    if (saved) return saved;
    const fresh =
      typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
        ? crypto.randomUUID()
        : `h5dev-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
    localStorage.setItem(DEVICE_ID_KEY, fresh);
    return fresh;
  } catch {
    // 隐私模式/配额满：退化为进程内随机值（本次会话仍可绑定，刷新后重新绑定）。
    return 'h5dev-session';
  }
}

export class H5ApiError extends Error {
  status: number;
  code?: string;
  /**
   * payload 是**完整的错误体**（`{error, code, details?}`）。
   *
   * 加它的唯一理由：领件的 409 短缺要逐行渲染「要几个 / 剩几个 / 差几个」，
   * 而那些数字只在 `details.lines` 里，不在 error 文本里。把 details 拍平成
   * 一句话再让前端去 parse，是"服务端已经结构化好了、前端又拆回去"的双重工作。
   */
  payload?: unknown;
  constructor(message: string, status: number, code?: string, payload?: unknown) {
    super(message);
    this.name = 'H5ApiError';
    this.status = status;
    this.code = code;
    this.payload = payload;
  }
}

async function h5Fetch<T>(method: 'GET' | 'POST', path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {
    Accept: 'application/json',
    [H5_DEVICE_HEADER]: getH5DeviceId(),
  };
  if (body !== undefined) headers['Content-Type'] = 'application/json';

  let res: Response;
  try {
    res = await fetch(`${BASE}${path}`, {
      method,
      headers,
      credentials: 'same-origin',
      body: body === undefined ? undefined : JSON.stringify(body),
    });
  } catch (err) {
    // status 0 = 网络层失败（断网、DNS、代理）。与 HTTP 错误分开，页面要能说
    // "连不上" 而不是 "无权限"。
    throw new H5ApiError((err as Error).message || 'network error', 0);
  }

  const ct = res.headers.get('content-type') ?? '';
  let parsed: unknown = null;
  if (ct.includes('application/json')) {
    try {
      parsed = await res.json();
    } catch {
      parsed = null;
    }
  }
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    let code: string | undefined;
    if (parsed && typeof parsed === 'object') {
      const obj = parsed as Record<string, unknown>;
      if (typeof obj.error === 'string') msg = obj.error;
      if (typeof obj.code === 'string') code = obj.code;
    }
    throw new H5ApiError(msg, res.status, code, parsed);
  }
  return parsed as T;
}

export type H5Session = {
  user_name: string;
  worker_no: string;
  expires_in: number;
};

/** POST /h5/session —— 用企微 OAuth code 换身份，服务端种 HttpOnly cookie。 */
export function exchangeH5Session(code: string): Promise<H5Session> {
  return h5Fetch<H5Session>('POST', '/mechops/h5/session', { code: code.trim() });
}

/**
 * H5MeTodos 是"我有几件事要办"（§2.4.2）。
 *
 * ⚠️ 三个字段都可能是 **null**（服务端给 `*int`）：`null` 是"不知道"（那个数据源
 * 没装配或查询失败），`0` 是"没有"。前端只能把 null 当"这一项不参与合计"，
 * 把它当 0 或者当"出错"都是错的 —— `/h5/me` 是 H5 的第一跳，它挂了整端都打不开，
 * 所以服务端宁可给 null 也不让响应 501。
 */
export type H5MeTodos = {
  open_orders: number | null;
  runnable_plans: number | null;
  running_runs: number | null;
};

/**
 * H5Me is the body of GET /h5/me（身份 + 能力 + 待办）。
 *
 * 为什么 H5 要自带一份 permissions：PC 的 `/permissions/me` 只认 Authorization
 * header，而 H5 的凭据是 HttpOnly cookie —— 现场端没有第二份来源来回答"这个按钮
 * 该不该出现"。`can` 只是 permissions 的便利视图，判据永远是服务端的 403。
 */
export type H5Me = {
  user_id: number;
  user_name: string;
  worker_no: string;
  role: string;
  roles: Record<string, string>;
  /** 现场身份（F）。不是权限判据，只是"写按钮会不会出现"的降级提示。 */
  field_scope: boolean;
  permissions: string[];
  can: { report: boolean; fill_result: boolean; inspect: boolean; issue_parts: boolean };
  todos: H5MeTodos;
};

/** GET /h5/me —— 身份端点（空键，与 POST /h5/session 同形）。 */
export function fetchH5Me(): Promise<H5Me> {
  return h5Fetch<H5Me>('GET', '/mechops/h5/me');
}

/**
 * H5OrderResultInput 是 POST /h5/orders/{id}/result 的请求体（§2.4.3）。
 *
 * `to_status` 白名单**只有** `processing` 与 `resolved`（缺省 resolved）：H5 不是
 * 通用流转入口，关单门禁与取消是 PC 的责任面。`resolution` 在 resolved 时必填 ——
 * 它同时就是关单第一道门禁的"处置措施"。
 *
 * ⚠️ `assigned → resolved` 在既有合法边表（orderTransitions）里没有这条边，会拿到
 * 409 mechops.conflict。前端的契约是：先发 `to_status=processing`（接单），再发
 * `resolved` —— 不要为此新增边。
 */
export type H5OrderResultInput = {
  to_status?: 'processing' | 'resolved';
  resolution?: string;
  note?: string;
  client_op_id?: string;
};

/** 响应形状 = transitionOrder 的形状 + `replayed`（client_op_id 命中幂等锚）。 */
export type H5OrderResultResponse = {
  order: H5OrderRow & { level_code?: string; resolution?: string };
  events: { id?: number; event_type?: string; note?: string }[];
  replayed: boolean;
};

/** POST /h5/orders/{id}/result —— 现场填处置结果（不改状态机，复用既有合法边）。 */
export function submitH5OrderResult(
  orderId: number,
  body: H5OrderResultInput,
): Promise<H5OrderResultResponse> {
  return h5Fetch<H5OrderResultResponse>('POST', `/mechops/h5/orders/${orderId}/result`, body);
}

/**
 * H5SyncState 是逐条回执的状态闭集（§2.4.5）。它是**响应字段**，不是 HTTP 码：
 * 整批恒 200，单条失败绝不让整批失败。
 */
export const H5_SYNC_STATES = [
  'created', 'replayed', 'merged', 'skipped', 'conflict', 'forbidden', 'unsupported', 'failed',
] as const;
export type H5SyncState = (typeof H5_SYNC_STATES)[number];

/** 一条离线补传项（report / inspection_run / order_result）。 */
export type H5SyncItem = {
  /** report | inspection_run | order_result | 其它（逐条回执 unsupported） */
  kind: string;
  client_op_id: string;
  queued_at?: string;
  resource_code?: string;
  fault_type?: string;
  description?: string;
  photos?: H5ReportPhoto[];
  plan_id?: number;
  run_id?: number;
  started_at?: string;
  results?: H5CheckResult[];
};

/** 一条逐条回执。`state` 决定这次补传的结果，`code`/`reason` 只在失败时有意义。 */
export type H5SyncReceipt = {
  client_op_id: string;
  kind: string;
  state: H5SyncState | string;
  order_id?: number;
  order_no?: string;
  run_id?: number;
  applied?: string[];
  skipped?: string[];
  code?: string;
  reason?: string;
};

export type H5SyncResponse = {
  results: H5SyncReceipt[];
  synced: number;
  duplicated: number;
  failed: number;
};

/**
 * POST /h5/sync —— 离线批量补传（§2.4.5）。
 *
 * 硬约束：一次最多 200 条（超过 → 400，分片由客户端做），空批量 → 400；
 * 响应恒 200 + 逐条回执。**不支持领件**（扣减是库存变动，离线扣 = 本地扣）。
 * 路由级挂 h5:use，逐条再按 kind 校验 orders:write / inspection:write ——
 * 所以「整批 200 但每条 forbidden」是合法结果，不是错误。
 */
export function syncH5Queue(items: H5SyncItem[]): Promise<H5SyncResponse> {
  return h5Fetch<H5SyncResponse>('POST', '/mechops/h5/sync', { items });
}

export type H5DeviceFA = {
  id: number;
  fa_code: string;
  fa_type: string;
  template_code?: string;
  state: string;
  criticality_weight: number;
  dom?: string;
  section_code?: string;
  site_code?: string;
};

export type H5DeviceOrderBrief = {
  id: number;
  order_no: string;
  title: string;
  status: string;
  level_code?: string;
  fault_started_at?: string;
  created_at?: string;
};

export type H5DeviceKnowledgeBrief = {
  entry_code: string;
  title: string;
  fault_code?: string;
  resource_type?: string;
  version?: number;
};

/** 设备卡字段（后端返回 model/mechops.Resource 的 JSON 视图 + 四段扩展）。 */
export type H5Device = {
  id: number;
  resource_code: string;
  name: string;
  resource_type: string;
  subtype: string;
  site_code: string;
  section_code: string;
  stake_number: string;
  status: string;
  reachability: string;
  health: string;
  lifecycle_state: string;
  vendor: string;
  model: string;
  serial_no: string;
  ip: string;
  owner_team: string;
  last_seen_at?: string;
  last_scanned_at?: string;
  /** 所属功能体（无归属时服务端给 null）。 */
  fa?: H5DeviceFA | null;
  /** 最近 3 张相关工单摘要。 */
  recent_orders?: H5DeviceOrderBrief[];
  /** 相关已发布知识条目（无命中为空数组）。 */
  knowledge?: H5DeviceKnowledgeBrief[];
  /** 根据设备状态/在途单给出的下一步建议。 */
  next_actions?: string[];
};

/**
 * GET /h5/devices/{code} —— 设备卡。
 *
 * 失败语义（见 biz/mechops/h5_uc.go:BindH5Device）：
 *   - 409 + error 文本含 `device_unbound`：台账没有这台设备，或不在我的可见范围。
 *     **两种情况同一个码**，区别只在文案后缀里 —— 页面统一引导"找调度确认"。
 *   - 401：cookie 不存在/过期，回企微重进。
 *   - 502：企微侧不可用（只在登录链路出现）。
 */
export function fetchH5Device(code: string): Promise<H5Device> {
  return h5Fetch<H5Device>('GET', `/mechops/h5/devices/${encodeURIComponent(code)}`);
}

/** 现场报修的故障现象集合，与后端 biz.FieldFaultTypes 一一对应。 */
export const H5_FAULT_TYPES = [
  { key: 'rsu_link', zh: 'RSU / 门架通信', en: 'RSU / gantry link' },
  { key: 'lane_device', zh: '车道设备', en: 'Lane device' },
  { key: 'power', zh: '供电', en: 'Power' },
  { key: 'network', zh: '网络传输', en: 'Network' },
  { key: 'camera', zh: '视频 / 摄像机', en: 'Video / camera' },
  { key: 'vms', zh: '情报板', en: 'VMS' },
  { key: 'other', zh: '其他', en: 'Other' },
] as const;

export type H5FaultType = (typeof H5_FAULT_TYPES)[number]['key'];

export type H5OrderBrief = {
  id: number;
  order_no: string;
  title: string;
  status: string;
  created_at: string;
};

export type H5ReportPreview = {
  resource_code: string;
  device_name: string;
  /** 同组设备最近 24h 内仍未关闭的工单（T-26）。 */
  existing_orders: H5OrderBrief[];
};

/** FR-802 现场拍照：浏览器侧压缩后的图片 data URL + 拍摄时刻。 */
export type H5ReportPhoto = {
  data_url: string;
  captured_at?: string;
};

export type H5ReportInput = {
  resource_code: string;
  fault_type: H5FaultType;
  description: string;
  /** 可选照片（最多 3 张，image/jpeg|png|webp data URL；FR-802 一键报修）。 */
  photos?: H5ReportPhoto[];
  /**
   * client_op_id 是幂等键（T-27）：断网时这条报修先落在本地队列，联网补传
   * 时用同一个键重放。后端按它去重，重放不会变成第二张单。
   */
  client_op_id?: string;
  /**
   * client_reported_at 是「现场什么时候发现这个故障」（FR-804「补传按原时间戳」）。
   *
   * 只用于**离线补传**：传队列里那一条的入队时间（RFC3339）。在线首提不传 ——
   * 服务端此刻收到的就是现场此刻报的，多传一个客户端时钟只会引入时钟偏差风险。
   *
   * 后端三条边界（biz/mechops/report_uc.go 写死，别指望放宽）：
   *   · 必须落在 [now-7d, now+60s]；越界或缺失 → 退回 now（与不传时同行为）；
   *   · **不改 created_at**（它是审计与 24h 判重的时间锚）；
   *   · 只有 `fault_started_at` 用它 —— 那是 MTTR / `downtime_minutes` 的分子起点。
   *     所以「按原时间戳」的真正含义是：**补传不该把 MTTR 算成从联网那一刻起**。
   */
  client_reported_at?: string;
  /**
   * r44 / P2-11（A7）：409 `mechops.order_duplicate` 的出口。
   *
   * 流程：提交 → 命中「同设备 + 同来源类型」已有在途单 → 409 的
   * `details.existing_orders` 摆出来 → 现场勾选"确认是新故障" → 本字段带 true
   * 重提。理由 ≥4 个字（服务端校验），并进 created 事件 payload（留痕）。
   */
  force?: boolean;
  dedupe_bypass_reason?: string;
};

export type H5ReportResult = {
  order: H5OrderBrief & { level_code: string; primary_resource_id: number };
  existing_orders: H5OrderBrief[];
};

/**
 * 报修页第一屏的预检。
 *
 * 单独一次请求而不是塞进设备卡：设备卡允许离线缓存 7 天，而"有没有在途单"
 * 必须是最新的 —— 缓存里带着一条已经关掉的单，现场会以为有人还在处理。
 */
export function previewH5Report(code: string): Promise<H5ReportPreview> {
  return h5Fetch<H5ReportPreview>('GET', `/mechops/h5/reports/preview?resource_code=${encodeURIComponent(code)}`);
}

/** POST /h5/reports —— 建现场报修工单（201）。 */
export function submitH5Report(input: H5ReportInput): Promise<H5ReportResult> {
  return h5Fetch<H5ReportResult>('POST', '/mechops/h5/reports', input);
}

/**
 * device_unbound 判定。
 *
 * 不按 code 判（是 `mechops.conflict`，工单冲突也用这个码），只看 error 文本里
 * 的哨兵词 —— 这是后端刻意保留的稳定串。
 */
export function isDeviceUnbound(err: unknown): boolean {
  return err instanceof H5ApiError && err.status === 409 && /device_unbound/.test(err.message);
}

// ---------------------------------------------------------------------------
// T-39：H5 巡检与领件（6 条端点，全部 cookie 鉴权、与 PC 同键同用例）
//
// ⚠️ 三条「缺省不是 null」的坑（照抄设计 §16.2 / §16.3 的裁定）：
//
//  1. `finished_at` 在**分批中间批不出现**（后端 omitempty）——
//     判断一次巡检是否结束只能看 `state`，**不能**看 finished_at 有没有值。
//  2. `plans_version` 在没有启用计划时**字段不出现**；而且它是**全部计划**
//     （含停用、含软删）的 max(updated_at)，**不等于** max(plans[].updated_at)。
//     所以前端**不要自己算**，直接比对服务端给的这个值。
//  3. `applied_codes` / `skipped_codes` / `runs[].results` / `runs[].degraded`
//     恒为 `[]`（后端每个响应都初始化了），可以放心 `.forEach` / `.length`。
// ---------------------------------------------------------------------------

/** 单项结论的闭集（与 model/mechops/inspection.go 一致）。 */
export const H5_RESULT_STATES = ['ok', 'abnormal', 'skipped', 'dry_run', 'failed'] as const;
export type H5ResultState = (typeof H5_RESULT_STATES)[number];

/** run 状态的闭集：只有 running 是非终态。 */
export const H5_RUN_STATES = ['running', 'completed', 'abnormal', 'failed', 'aborted'] as const;
export type H5RunState = (typeof H5_RUN_STATES)[number];

export type H5CheckItem = {
  code: string;
  title?: string;
  /** metric / photo / manual / write_verify */
  type: string;
  expect?: string;
  required: boolean;
};

export type H5CheckResult = {
  code: string;
  state: H5ResultState | string;
  /**
   * detail 是**给人看的说明**，也是 H5 的「备注」落点。
   *
   * 后端 CheckResult 没有独立的 note 字段（只有 detail / attachment_ref），
   * 所以现场写的备注必须放进 detail —— 塞一个 `note` 会被 Go 的反序列化
   * 静默丢掉（未知字段不报错），而报告里就再也看不到那句话。
   */
  detail?: string;
  unknown_item?: boolean;
};

export type H5InspectionPlan = {
  id: number;
  plan_code: string;
  name: string;
  cron_spec: string;
  check_items: H5CheckItem[];
  enabled: boolean;
  section_code?: string;
  runnable?: boolean;
  reason?: string;
  updated_at: string;
};

export type H5InspectionRun = {
  id: number;
  run_code: string;
  plan_id: number;
  plan_code?: string;
  /** scheduler / manual / h5_offline */
  source: string;
  state: H5RunState | string;
  dry_run: boolean;
  started_at: string;
  /** 分批中间批**没有这个字段**（见文件头的坑 1） */
  finished_at?: string;
  results: H5CheckResult[];
  degraded?: string[];
  abort_reason?: string;
};

/** GET /h5/inspection/tasks —— 离线缓存的唯一数据源（一次往返给计划 + 在跑的 run）。 */
export type H5InspectionTasks = {
  plans: H5InspectionPlan[];
  /** 全部计划（含停用/软删）的 max(updated_at)；没有计划时字段不出现 */
  plans_version?: string;
  runs: H5InspectionRun[];
  generated_at: string;
};

export type H5MergeResult = {
  run_id: number;
  state: H5RunState | string;
  applied_codes: string[];
  skipped_codes: string[];
  finished_at?: string;
};

export function fetchH5InspectionTasks(): Promise<H5InspectionTasks> {
  return h5Fetch<H5InspectionTasks>('GET', '/mechops/h5/inspection/tasks');
}

/**
 * POST /h5/inspection/runs —— 现场自主执行，一次提交整条 run。
 *
 * `source` 由**服务端**强制成 `h5_offline`（handler 改写，客户端传什么都不算），
 * 所以这里不传 —— 传了只会让人以为它能被选择。
 */
export function createH5InspectionRun(input: {
  plan_id: number;
  client_op_id?: string;
  started_at?: string;
  results?: H5CheckResult[];
}): Promise<H5InspectionRun> {
  return h5Fetch<H5InspectionRun>('POST', '/mechops/h5/inspection/runs', input);
}

/**
 * POST /h5/inspection/runs/{id}/results —— 合并进一条**进行中**的 run。
 *
 * 这是「巡检项已被他人完成则跳过不覆盖」的唯一落点。响应里的 `skipped_codes`
 * **必须**逐条告诉现场：少了它，技师会把别人做过的项当成自己做的划掉。
 */
export function mergeH5InspectionResults(
  runId: number,
  input: { results: H5CheckResult[]; finished_at?: string },
): Promise<H5MergeResult> {
  return h5Fetch<H5MergeResult>('POST', `/mechops/h5/inspection/runs/${runId}/results`, input);
}

/** 现场端能看到的工单（F 的行级过滤在服务端）。 */
export type H5OrderRow = {
  id: number;
  order_no: string;
  title: string;
  /** pending/assigned/processing/escalated/resolved/closed/cancelled */
  status: string;
  /** 领件时库位必须与它同中心（T-37 的 stock_cross_section） */
  section_code: string;
  dom: string;
  level_code?: string;
  created_at: string;
};

export function fetchH5Orders(params: { status?: string; page?: number; page_size?: number } = {}) {
  const q = new URLSearchParams();
  if (params.status) q.set('status', params.status);
  if (params.page) q.set('page', String(params.page));
  if (params.page_size) q.set('page_size', String(params.page_size));
  const qs = q.toString();
  return h5Fetch<{ items: H5OrderRow[]; total: number }>('GET', `/mechops/h5/orders${qs ? `?${qs}` : ''}`);
}

/** 一条领件行（与 PC 的 IssueLineInput 同形）。 */
export type H5IssueLine = { part_id: number; location_id: number; qty: number; note?: string };

/**
 * POST /h5/orders/{id}/part-issues —— 领件（与 PC **同一条用例**）。
 *
 * **不做离线**（设计 §16.3 的硬边界）：扣减是库存变动，离线扣 = 本地扣、服务端
 * 不知道、别人还能把同一件领走；而 409 的短缺明细必须在现场看到才有意义。
 */
export function issueH5Parts(orderId: number, input: { items: H5IssueLine[]; note?: string }) {
  return h5Fetch<{ lines: unknown[] }>('POST', `/mechops/h5/orders/${orderId}/part-issues`, input);
}

/** 领件页的水位（**不缓存**：缓存余量会让现场白跑一趟）。 */
export type H5StockLevel = {
  id: number;
  part_id: number;
  part_code: string;
  part_name: string;
  unit: string;
  part_enabled: boolean;
  discontinued: boolean;
  part_deleted: boolean;
  location_id: number;
  location_code: string;
  section_code: string;
  qty: number;
  min_qty: number;
  max_qty: number;
  kanban_state: string;
};

export function fetchH5StockLevels(params: { location_id?: number; section_code?: string } = {}) {
  const q = new URLSearchParams();
  if (params.location_id) q.set('location_id', String(params.location_id));
  if (params.section_code) q.set('section_code', params.section_code);
  const qs = q.toString();
  return h5Fetch<{ items: H5StockLevel[]; total: number }>('GET', `/mechops/h5/stock-levels${qs ? `?${qs}` : ''}`);
}

/** 短缺 409 的一行（details.lines[]）。 */
export type H5ShortageLine = {
  line_no: number;
  spare_part_id: number;
  part_code: string;
  location_id: number;
  location_code: string;
  requested: number;
  available: number;
  shortage: number;
};

/** 从错误体里取 details（没有就 undefined）。 */
export function h5ErrorDetails(err: unknown): Record<string, unknown> | undefined {
  const payload = (err as { payload?: unknown } | null | undefined)?.payload;
  if (!payload || typeof payload !== 'object') return undefined;
  const details = (payload as { details?: unknown }).details;
  return details && typeof details === 'object' ? (details as Record<string, unknown>) : undefined;
}

/** 短缺行（不是短缺错误就返回空数组）。 */
export function h5ShortageLines(err: unknown): H5ShortageLine[] {
  const lines = h5ErrorDetails(err)?.lines;
  return Array.isArray(lines) ? (lines as H5ShortageLine[]) : [];
}

/**
 * POST /h5/security-events —— 疑似截屏/切后台/复制拦截等前端事件上报
 * （DT-C-07 截屏可追溯，best-effort：路由未挂载/失败时调用方忽略即可）。
 */
export function reportH5SecurityEvent(
  event: string,
  detail = '',
): Promise<{ ok: boolean; event: string; device_id: string }> {
  return h5Fetch<{ ok: boolean; event: string; device_id: string }>('POST', '/mechops/h5/security-events', {
    event,
    detail,
    device_id: getH5DeviceId(),
    at: new Date().toISOString(),
  });
}
