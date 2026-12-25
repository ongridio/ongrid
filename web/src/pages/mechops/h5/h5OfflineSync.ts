// H5 离线队列的批量补传编排（DT-C2-06 / FR-804）。
//
// 服务端 `POST /h5/sync` 一次最多收 200 条、逐条回执、整批恒 200。前端优先走
// 这条批量端点（而不是逐条 POST /h5/reports 与 /h5/inspection/runs），因为：
//
//  1. 批量端点返回的 `results[]` 能明确区分 created / replayed / conflict /
//     forbidden / failed；冲突（例如单已关闭、巡检 run 已终态被他人更新）需要
//     现场人工确认，而不是被当成"又失败了一次"静默重试。
//  2. 断网攒了多条时只有一次 RTT，现场带宽更省。
//
// 保留逐条降级路径：批量端点不可用（404/405/400/501 —— 例如旧服务端或网关
// 拦截）时退回逐条提交，保证功能不因端点缺失而丢数据。网络层错误 / 5xx / 401 /
// 403 不降级：整批保持原样，等下次 online 或重新进入页面再试。

import {
  H5ApiError,
  createH5InspectionRun,
  mergeH5InspectionResults,
  submitH5Report,
  syncH5Queue,
  type H5CheckResult,
  type H5FaultType,
  type H5SyncItem,
  type H5SyncReceipt,
} from '@/api/h5';
import {
  FLUSH_BATCH,
  addSyncConflict,
  flushInspections,
  flushReports,
  loadInspectionQueue,
  loadQueue,
  removeInspection,
  removeReport,
  type QueuedInspection,
  type QueuedReport,
} from '@/lib/offlineQueue';

export type BatchFlushSummary = {
  /** 落库/幂等重放成功的条数（created + replayed + merged + skipped）。 */
  synced: number;
  /** 确定性拒绝（forbidden / unsupported）并已移出队列的条数。 */
  rejected: number;
  /** 冲突并进入人工确认列表的条数。 */
  conflicts: number;
  /** 是否仍有可重试失败（网络/服务端错误），条目保留在队列里。 */
  failed: boolean;
  /** 本轮结束后队列剩余条数。 */
  remaining: number;
  /** 是否因为批量端点不可用而降级为逐条补传。 */
  degraded: boolean;
};

type BatchEntry = {
  key: string;
  clientOpId: string;
  kind: 'report' | 'inspection_run';
  label: string;
  remove: () => Promise<void>;
};

function isoFromMs(ms: number): string | undefined {
  const d = new Date(ms);
  return Number.isFinite(d.getTime()) ? d.toISOString() : undefined;
}

export function reportToSyncItem(item: QueuedReport): H5SyncItem {
  const queued = isoFromMs(item.queued_at);
  return {
    kind: 'report',
    client_op_id: item.client_op_id,
    ...(queued ? { queued_at: queued } : {}),
    resource_code: item.resource_code,
    fault_type: item.fault_type,
    description: item.description,
    ...(item.photos && item.photos.length > 0 ? { photos: item.photos } : {}),
  };
}

export function inspectionToSyncItem(item: QueuedInspection): H5SyncItem {
  const queued = isoFromMs(item.queued_at);
  return {
    kind: 'inspection_run',
    client_op_id: item.client_op_id,
    ...(queued ? { queued_at: queued } : {}),
    plan_id: item.plan_id,
    ...(item.run_id ? { run_id: item.run_id } : {}),
    started_at: item.started_at,
    results: item.results as H5CheckResult[],
  };
}

function receiptKey(kind: string, clientOpId: string): string {
  return `${kind}:${clientOpId}`;
}

/** 批量端点不可用（旧服务端 / 网关拦截）→ 允许逐条降级。 */
function isBatchEndpointUnavailable(err: unknown): boolean {
  if (!(err instanceof H5ApiError)) return false;
  return err.status === 400 || err.status === 404 || err.status === 405 || err.status === 422 || err.status === 501;
}

function isPermanentHttpError(err: unknown): boolean {
  return (
    err instanceof H5ApiError &&
    err.status >= 400 &&
    err.status < 500 &&
    err.status !== 408 &&
    err.status !== 429
  );
}

async function consumeReceipts(
  entries: BatchEntry[],
  receipts: H5SyncReceipt[],
  now: number,
): Promise<{ synced: number; rejected: number; conflicts: number; failed: boolean }> {
  const byKey = new Map<string, H5SyncReceipt>();
  for (const r of receipts) {
    byKey.set(receiptKey(r.kind, r.client_op_id), r);
  }
  let synced = 0;
  let rejected = 0;
  let conflicts = 0;
  let failed = false;
  for (const entry of entries) {
    const receipt =
      byKey.get(entry.key) ??
      receipts.find((r) => r.client_op_id === entry.clientOpId);
    if (!receipt) {
      failed = true;
      continue;
    }
    switch (receipt.state) {
      case 'created':
      case 'replayed':
      case 'merged':
      case 'skipped':
        await entry.remove();
        synced += 1;
        break;
      case 'conflict':
        // 服务端判定"已被他人更新"：移出自动队列，进入人工确认列表。
        await entry.remove();
        await addSyncConflict({
          key: entry.key,
          client_op_id: entry.clientOpId,
          kind: entry.kind,
          label: entry.label,
          code: receipt.code,
          reason: receipt.reason,
          at: now,
        });
        conflicts += 1;
        break;
      case 'forbidden':
      case 'unsupported':
        // 确定性拒绝：留着只会堵住后面所有条目，与逐条降级的既有口径一致。
        await entry.remove();
        rejected += 1;
        break;
      default:
        // failed / 未知状态：保留在队列里等下次重试。
        failed = true;
        break;
    }
  }
  return { synced, rejected, conflicts, failed };
}

// ---------------------------------------------------------------------------
// 报修队列
// ---------------------------------------------------------------------------

function legacyReportSender() {
  return async (item: QueuedReport): Promise<void> => {
    const at = new Date(item.queued_at);
    await submitH5Report({
      resource_code: item.resource_code,
      fault_type: item.fault_type as H5FaultType,
      description: item.description,
      client_op_id: item.client_op_id,
      ...(item.photos && item.photos.length > 0 ? { photos: item.photos } : {}),
      ...(Number.isFinite(at.getTime()) ? { client_reported_at: at.toISOString() } : {}),
    });
  };
}

/** flushReportQueue 优先走 POST /h5/sync（每轮最多 FLUSH_BATCH 条）。 */
export async function flushReportQueue(now: number = Date.now()): Promise<BatchFlushSummary> {
  const pending = await loadQueue(now);
  const batch = pending.slice(0, FLUSH_BATCH);
  if (batch.length === 0) {
    return { synced: 0, rejected: 0, conflicts: 0, failed: false, remaining: 0, degraded: false };
  }
  try {
    const resp = await syncH5Queue(batch.map(reportToSyncItem));
    const entries: BatchEntry[] = batch.map((item) => ({
      key: receiptKey('report', item.client_op_id),
      clientOpId: item.client_op_id,
      kind: 'report',
      label: item.resource_code,
      remove: () => removeReport(item.client_op_id),
    }));
    const out = await consumeReceipts(entries, resp.results ?? [], now);
    return {
      ...out,
      remaining: (await loadQueue(now)).length,
      degraded: false,
    };
  } catch (err) {
    if (!isBatchEndpointUnavailable(err)) {
      return {
        synced: 0,
        rejected: 0,
        conflicts: 0,
        failed: true,
        remaining: (await loadQueue(now)).length,
        degraded: false,
      };
    }
    // 降级：逐条补传（旧路径）。保留原时间戳与幂等键。
    const legacy = await flushReports(legacyReportSender(), isPermanentHttpError, now);
    return {
      synced: legacy.sent,
      rejected: legacy.rejected,
      conflicts: 0,
      failed: legacy.failed,
      remaining: legacy.remaining,
      degraded: true,
    };
  }
}

// ---------------------------------------------------------------------------
// 巡检队列
// ---------------------------------------------------------------------------

function legacyInspectionSender() {
  return async (item: QueuedInspection): Promise<void> => {
    if (item.run_id) {
      await mergeH5InspectionResults(item.run_id, { results: item.results as H5CheckResult[] });
      return;
    }
    await createH5InspectionRun({
      plan_id: item.plan_id,
      client_op_id: item.client_op_id,
      started_at: item.started_at,
      results: item.results as H5CheckResult[],
    });
  };
}

/** flushInspectionQueue 优先走 POST /h5/sync（每轮最多 FLUSH_BATCH 条）。 */
export async function flushInspectionQueue(now: number = Date.now()): Promise<BatchFlushSummary> {
  const pending = await loadInspectionQueue(now);
  const batch = pending.slice(0, FLUSH_BATCH);
  if (batch.length === 0) {
    return { synced: 0, rejected: 0, conflicts: 0, failed: false, remaining: 0, degraded: false };
  }
  try {
    const resp = await syncH5Queue(batch.map(inspectionToSyncItem));
    const entries: BatchEntry[] = batch.map((item) => ({
      key: receiptKey('inspection_run', item.client_op_id),
      clientOpId: item.client_op_id,
      kind: 'inspection_run',
      label: `plan#${item.plan_id}`,
      remove: () => removeInspection(item.client_op_id),
    }));
    const out = await consumeReceipts(entries, resp.results ?? [], now);
    return {
      ...out,
      remaining: (await loadInspectionQueue(now)).length,
      degraded: false,
    };
  } catch (err) {
    if (!isBatchEndpointUnavailable(err)) {
      return {
        synced: 0,
        rejected: 0,
        conflicts: 0,
        failed: true,
        remaining: (await loadInspectionQueue(now)).length,
        degraded: false,
      };
    }
    const legacy = await flushInspections(legacyInspectionSender(), isPermanentHttpError, now);
    return {
      synced: legacy.sent,
      rejected: legacy.rejected,
      conflicts: 0,
      failed: legacy.failed,
      remaining: legacy.remaining,
      degraded: true,
    };
  }
}
