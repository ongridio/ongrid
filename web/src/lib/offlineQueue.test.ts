import { beforeEach, describe, expect, it, vi } from 'vitest';
import {
  FLUSH_BATCH,
  REPORT_QUEUE_MAX,
  REPORT_TTL_MS,
  enqueueReport,
  flushReports,
  loadQueue,
  newClientOpId,
  removeReport,
} from './offlineQueue';

// T-27 的离线队列。四条边界各一条用例：24h 过期、200 条上限、按幂等键去重、
// 补传遇错时的"停 vs 继续"。这些行为在真机上很难复现（要真的断网、真的攒
// 200 条），只能靠单测钉住。

function item(id: string, over: Partial<{ code: string; queued_at: number }> = {}) {
  return {
    client_op_id: id,
    resource_code: over.code ?? 'G3-CAM-0007',
    fault_type: 'camera',
    description: '',
    ...(over.queued_at !== undefined ? { queued_at: over.queued_at } : {}),
  };
}

describe('offlineQueue', () => {
  beforeEach(() => {
    localStorage.clear();
  });

  it('keeps what was enqueued', () => {
    expect(enqueueReport(item('a')).accepted).toBe(true);
    const q = loadQueue();
    expect(q).toHaveLength(1);
    expect(q[0].client_op_id).toBe('a');
  });

  it('drops entries older than 24h', () => {
    const now = Date.now();
    enqueueReport(item('old', { queued_at: now - REPORT_TTL_MS - 1000 }), now);
    enqueueReport(item('fresh', { queued_at: now - 1000 }), now);
    const q = loadQueue(now);
    expect(q.map((x) => x.client_op_id)).toEqual(['fresh']);
  });

  it('caps the queue at 200 and reports how many were dropped', () => {
    for (let i = 0; i < REPORT_QUEUE_MAX; i += 1) {
      enqueueReport(item(`id-${i}`));
    }
    const res = enqueueReport(item('id-new'));
    expect(res.dropped).toBe(1);
    const q = loadQueue();
    expect(q).toHaveLength(REPORT_QUEUE_MAX);
    // 丢的是最旧的那条，不是刚入队的这条。
    expect(q[0].client_op_id).toBe('id-1');
    expect(q[q.length - 1].client_op_id).toBe('id-new');
  });

  it('does not duplicate the same idempotency key', () => {
    enqueueReport(item('same'));
    enqueueReport(item('same'));
    expect(loadQueue()).toHaveLength(1);
  });

  it('removes only the acknowledged entry', () => {
    enqueueReport(item('a'));
    enqueueReport(item('b'));
    removeReport('a');
    expect(loadQueue().map((x) => x.client_op_id)).toEqual(['b']);
  });

  it('reports a rejected (permanent) item and keeps flushing the rest', async () => {
    enqueueReport(item('bad'));
    enqueueReport(item('good'));
    const send = vi.fn(async (x: { client_op_id: string }) => {
      if (x.client_op_id === 'bad') throw new Error('400 invalid');
      return undefined;
    });

    const out = await flushReports(send, () => true);
    expect(out.rejected).toBe(1);
    expect(out.sent).toBe(1);
    expect(out.failed).toBe(false);
    expect(out.remaining).toBe(0);
  });

  it('stops at the first retryable failure and keeps the rest queued', async () => {
    enqueueReport(item('a'));
    enqueueReport(item('b'));
    const send = vi.fn(async () => {
      throw new Error('network down');
    });

    const out = await flushReports(send, () => false);
    expect(out.failed).toBe(true);
    expect(out.sent).toBe(0);
    // 一条都没丢：断网时队列必须原样保留，等下次 online 再试。
    expect(out.remaining).toBe(2);
    expect(send).toHaveBeenCalledTimes(1);
  });

  it('sends at most one batch per flush', async () => {
    for (let i = 0; i < REPORT_QUEUE_MAX; i += 1) enqueueReport(item(`id-${i}`));
    const send = vi.fn(async () => undefined);
    const out = await flushReports(send, () => false);
    expect(out.sent).toBe(FLUSH_BATCH);
    expect(out.remaining).toBe(REPORT_QUEUE_MAX - FLUSH_BATCH);
  });

  it('generates distinct idempotency keys', () => {
    const ids = new Set(Array.from({ length: 50 }, () => newClientOpId()));
    expect(ids.size).toBe(50);
  });

  it('survives a broken stored value instead of throwing', () => {
    localStorage.setItem('ongrid.h5.reportQueue', '{not json');
    expect(loadQueue()).toEqual([]);
  });
});
