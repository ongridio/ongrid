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

export class H5ApiError extends Error {
  status: number;
  code?: string;
  constructor(message: string, status: number, code?: string) {
    super(message);
    this.name = 'H5ApiError';
    this.status = status;
    this.code = code;
  }
}

async function h5Fetch<T>(method: 'GET' | 'POST', path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' };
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
    throw new H5ApiError(msg, res.status, code);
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

/** 设备卡字段（后端返回 model/mechops.Resource 的 JSON 视图，这里只取 H5 要用的）。 */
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

export type H5ReportInput = {
  resource_code: string;
  fault_type: H5FaultType;
  description: string;
  /**
   * client_op_id 是幂等键（T-27）：断网时这条报修先落在本地队列，联网补传
   * 时用同一个键重放。后端按它去重，重放不会变成第二张单。
   */
  client_op_id?: string;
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
