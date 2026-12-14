// 现场报修的离线队列 —— T-27。
//
// 现场的现实：隧道里、桥下、机房里没有信号，而故障就在那一刻被发现。让
// 人在设备旁边等信号，等于放弃这次报修。所以提交流程必须是「先落本地，
// 再尽力发出去」。
//
// 四条边界，都是踩过坑才会写的：
//
//  1. **24 小时硬过期**。一周前的"栏杆机坏了"和现在无关；补传一条过期的
//     报修只会让调度白跑一趟。
//  2. **上限 200 条**。localStorage 的配额是共享的，队列涨到几千条会把
//     别的东西（比如设备卡缓存）挤掉。超限丢**最旧**的，并告诉调用方丢了
//     几条——静默丢弃是最坏的选择。
//  3. **按 client_op_id 去重**。补传可能因为"发出去了但响应没回来"而重放，
//     后端靠这个键幂等；队列自己也不能存两条一样的。
//  4. **写失败不算错**。隐私模式/配额满会让 setItem 抛异常，调用方据此降级
//     成"没有离线能力"，而不是让整个报修页崩掉。

export type QueuedReport = {
  /** 幂等键：后端 orders.client_op_id，重复提交只建一张单。 */
  client_op_id: string;
  resource_code: string;
  fault_type: string;
  description: string;
  queued_at: number;
};

const STORAGE_KEY = 'ongrid.h5.reportQueue';

export const REPORT_TTL_MS = 24 * 60 * 60 * 1000;
export const REPORT_QUEUE_MAX = 200;
/** 一轮补传最多发多少条：断网攒了 200 条时，一次性打出去会把现场那点带宽占满。 */
export const FLUSH_BATCH = 20;

function safeRead(): QueuedReport[] {
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    return parsed.filter(
      (x): x is QueuedReport =>
        Boolean(x) && typeof x.client_op_id === 'string' && typeof x.resource_code === 'string',
    );
  } catch {
    return [];
  }
}

function safeWrite(items: QueuedReport[]): boolean {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(items));
    return true;
  } catch {
    return false;
  }
}

/** loadQueue 读取未过期的队列（顺带把过期的清掉）。 */
export function loadQueue(now: number = Date.now()): QueuedReport[] {
  const all = safeRead();
  const alive = all.filter((x) => now - x.queued_at < REPORT_TTL_MS);
  if (alive.length !== all.length) safeWrite(alive);
  return alive;
}

/**
 * enqueueReport 入队一条报修。
 *
 * 返回 dropped 表示因为超限被挤掉的条数：调用方要把这个数说出来，
 * 现场才知道"有一张单没存上"。
 */
export function enqueueReport(
  item: Omit<QueuedReport, 'queued_at'> & { queued_at?: number },
  now: number = Date.now(),
): { accepted: boolean; dropped: number } {
  const current = loadQueue(now).filter((x) => x.client_op_id !== item.client_op_id);
  const entry: QueuedReport = {
    client_op_id: item.client_op_id,
    resource_code: item.resource_code,
    fault_type: item.fault_type,
    description: item.description,
    queued_at: item.queued_at ?? now,
  };
  current.push(entry);
  let dropped = 0;
  while (current.length > REPORT_QUEUE_MAX) {
    current.shift();
    dropped += 1;
  }
  const accepted = safeWrite(current);
  return { accepted, dropped: accepted ? dropped : 0 };
}

/** removeReport 在补传成功后移除一条。 */
export function removeReport(clientOpId: string): void {
  const next = safeRead().filter((x) => x.client_op_id !== clientOpId);
  safeWrite(next);
}

/**
 * flushReports 按批补传。
 *
 * 两个停止条件：
 *   - 遇到**可重试**错误（网络层、5xx）立刻停：后面的条目大概率同样发不出去，
 *     继续打只会把队列耗在超时上。
 *   - 遇到**确定性拒绝**（400/403/404 等）移除该条并继续：这条永远发不出去，
 *     留在队列里会阻塞后面所有条目。
 */
export async function flushReports(
  send: (item: QueuedReport) => Promise<void>,
  isPermanent: (err: unknown) => boolean,
  now: number = Date.now(),
): Promise<{ sent: number; rejected: number; failed: boolean; remaining: number }> {
  const pending = loadQueue(now);
  let sent = 0;
  let rejected = 0;
  let failed = false;
  const batch = pending.slice(0, FLUSH_BATCH);
  for (const item of batch) {
    try {
      await send(item);
      removeReport(item.client_op_id);
      sent += 1;
    } catch (err) {
      if (isPermanent(err)) {
        removeReport(item.client_op_id);
        rejected += 1;
        continue;
      }
      failed = true;
      break;
    }
  }
  return { sent, rejected, failed, remaining: loadQueue(now).length };
}

/** newClientOpId 生成幂等键。优先用 randomUUID，老 WebView 退回时间戳+随机数。 */
export function newClientOpId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `op-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

// ---------------------------------------------------------------------------
// 巡检结果的离线队列 —— T-39
//
// **为什么不把 QueuedReport 改成联合类型**：那份类型服务 T-27 的报修，T-27 的
// 用例直接按它的字段造夹具。改成联合类型会同时污染 T-27 的测试与报修的读取
// 路径，而两条队列之间没有任何共享语义（一条是建工单，一条是交检查结论）。
// 做法：**新增一个类型 + 同一个 storage 策略下的第二个 key**，复用那六条边界
// （24h 过期 / 200 上限 / client_op_id 去重 / 写失败不算错 / safeRead / safeWrite），
// 两条队列各自 flush、互不阻塞 —— `flushReports` 保持"只发报修"不变。
//
// 为什么巡检可以离线、领件不可以：巡检结果是一份**观察**，晚一点送到只是延迟，
// 而领件扣的是库存 —— 离线扣等于本地扣、服务端不知道、别人还能把同一件领走。
// ---------------------------------------------------------------------------

export type QueuedInspection = {
  /** 幂等键：建 run 时用它，补传重放不会变成第二条 run。 */
  client_op_id: string;
  plan_id: number;
  /**
   * run_id 非空 = 合并进一条**已经在跑**的 run（在线时开过、断网后补交）；
   * 为空 = 这条计划还没有 run，补传时先 POST /runs 一次交完。
   */
  run_id?: number;
  started_at: string;
  /** 现场录的那几项（只含真的录过的，不补假的 skipped）。 */
  results: { code: string; state: string; detail?: string }[];
  queued_at: number;
};

const INSPECTION_KEY = 'ongrid.h5.inspectionQueue';

export const INSPECTION_TTL_MS = 24 * 60 * 60 * 1000;
export const INSPECTION_QUEUE_MAX = 200;

function safeReadInspections(): QueuedInspection[] {
  try {
    const raw = localStorage.getItem(INSPECTION_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    return parsed.filter(
      (x): x is QueuedInspection =>
        Boolean(x) && typeof x.client_op_id === 'string' && typeof x.plan_id === 'number',
    );
  } catch {
    return [];
  }
}

function safeWriteInspections(items: QueuedInspection[]): boolean {
  try {
    localStorage.setItem(INSPECTION_KEY, JSON.stringify(items));
    return true;
  } catch {
    return false;
  }
}

/** loadInspectionQueue 读取未过期的巡检队列（顺带清掉过期的）。 */
export function loadInspectionQueue(now: number = Date.now()): QueuedInspection[] {
  const all = safeReadInspections();
  const alive = all.filter((x) => now - x.queued_at < INSPECTION_TTL_MS);
  if (alive.length !== all.length) safeWriteInspections(alive);
  return alive;
}

/**
 * enqueueInspection 入队一批检查结果。
 *
 * 两条去重规则，缺一条都会在现场留下互相矛盾的数据：
 *
 *  1. **同一个 `client_op_id` 覆盖**：现场"点提交 → 断网 → 改了再提交"时，
 *     最后那一版才是他要交的东西。
 *  2. **同一个计划只留一条"新建"批**（D3）：`run_id` 为空表示这批要新建一条
 *     run。断网期间提交两次（回列表再点"开始"）会拿到两个新的 `client_op_id`，
 *     联网后各自 POST 一次 → **同一份计划出现两条 run**，报表里就是"巡了两遍"。
 *     所以入队时把同计划、同为空 run_id 的旧条目替换掉，并用 `replaced` 告诉
 *     调用方"你上一批没交的已经被这一批顶掉了"（不说的话，现场以为两批都交上了）。
 */
export type EnqueueInspectionResult = { accepted: boolean; dropped: number; replaced: boolean };
export function enqueueInspection(
  item: Omit<QueuedInspection, 'queued_at'> & { queued_at?: number },
  now: number = Date.now(),
): EnqueueInspectionResult {
  const alive = loadInspectionQueue(now);
  // replacedPlan 只数"同计划的新建批被这一条顶掉"，不含"同一条 op 的覆盖"——
  // 后者是重试，前者才是"你有两批，只剩一批"。
  let replacedPlan = false;
  const current = alive.filter((x) => {
    if (x.client_op_id === item.client_op_id) return false;
    // 只合并"都是新建"的那种；已经有 run_id 的批是往既有单上补，不能互相覆盖。
    if (!item.run_id && !x.run_id && x.plan_id === item.plan_id) {
      replacedPlan = true;
      return false;
    }
    return true;
  });
  current.push({ ...item, queued_at: item.queued_at ?? now });
  let dropped = 0;
  while (current.length > INSPECTION_QUEUE_MAX) {
    current.shift();
    dropped += 1;
  }
  const accepted = safeWriteInspections(current);
  return { accepted, dropped: accepted ? dropped : 0, replaced: accepted ? replacedPlan : false };
}

export function removeInspection(clientOpId: string): void {
  safeWriteInspections(safeReadInspections().filter((x) => x.client_op_id !== clientOpId));
}

/**
 * flushInspections 按批补传巡检结果。
 *
 * 与 `flushReports` 同一套停止条件：可重试错误（网络 / 5xx）立刻停，确定性拒绝
 * （400/403/404）移除该条并继续 —— 留在队列里只会阻塞后面所有条目。
 */
export async function flushInspections(
  send: (item: QueuedInspection) => Promise<void>,
  isPermanent: (err: unknown) => boolean,
  now: number = Date.now(),
): Promise<{ sent: number; rejected: number; failed: boolean; remaining: number }> {
  const pending = loadInspectionQueue(now);
  let sent = 0;
  let rejected = 0;
  let failed = false;
  for (const item of pending.slice(0, FLUSH_BATCH)) {
    try {
      await send(item);
      removeInspection(item.client_op_id);
      sent += 1;
    } catch (err) {
      if (isPermanent(err)) {
        removeInspection(item.client_op_id);
        rejected += 1;
        continue;
      }
      failed = true;
      break;
    }
  }
  return { sent, rejected, failed, remaining: loadInspectionQueue(now).length };
}
