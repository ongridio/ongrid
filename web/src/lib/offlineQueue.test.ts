import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  FLUSH_BATCH,
  REPORT_QUEUE_MAX,
  REPORT_TTL_MS,
  addSyncConflict,
  enqueueInspection,
  enqueueReport,
  flushInspections,
  flushReports,
  isQueueEncryptionDegraded,
  loadInspectionQueue,
  loadQueue,
  loadSyncConflicts,
  newClientOpId,
  removeInspection,
  removeReport,
  removeSyncConflict,
} from './offlineQueue';

// T-27 的离线队列。四条边界各一条用例：24h 过期、200 条上限、按幂等键去重、
// 补传遇错时的"停 vs 继续"。这些行为在真机上很难复现（要真的断网、真的攒
// 200 条），只能靠单测钉住。
//
// DT-C2-08：本地加密（AES-GCM + 每安装密钥）+ 旧明文迁移 + 无 crypto.subtle 降级。

function item(id: string, over: Partial<{ code: string; queued_at: number; description: string }> = {}) {
  return {
    client_op_id: id,
    resource_code: over.code ?? 'G3-CAM-0007',
    fault_type: 'camera',
    description: over.description ?? '',
    ...(over.queued_at !== undefined ? { queued_at: over.queued_at } : {}),
  };
}

describe('offlineQueue', () => {
  beforeEach(() => {
    localStorage.clear();
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('keeps what was enqueued', async () => {
    expect((await enqueueReport(item('a'))).accepted).toBe(true);
    const q = await loadQueue();
    expect(q).toHaveLength(1);
    expect(q[0].client_op_id).toBe('a');
  });

  it('drops entries older than 24h', async () => {
    const now = Date.now();
    await enqueueReport(item('old', { queued_at: now - REPORT_TTL_MS - 1000 }), now);
    await enqueueReport(item('fresh', { queued_at: now - 1000 }), now);
    const q = await loadQueue(now);
    expect(q.map((x) => x.client_op_id)).toEqual(['fresh']);
  });

  it('caps the queue at 200 and reports how many were dropped', async () => {
    for (let i = 0; i < REPORT_QUEUE_MAX; i += 1) {
      await enqueueReport(item(`id-${i}`));
    }
    const res = await enqueueReport(item('id-new'));
    expect(res.dropped).toBe(1);
    const q = await loadQueue();
    expect(q).toHaveLength(REPORT_QUEUE_MAX);
    // 丢的是最旧的那条，不是刚入队的这条。
    expect(q[0].client_op_id).toBe('id-1');
    expect(q[q.length - 1].client_op_id).toBe('id-new');
  });

  it('does not duplicate the same idempotency key', async () => {
    await enqueueReport(item('same'));
    await enqueueReport(item('same'));
    expect(await loadQueue()).toHaveLength(1);
  });

  it('removes only the acknowledged entry', async () => {
    await enqueueReport(item('a'));
    await enqueueReport(item('b'));
    await removeReport('a');
    expect((await loadQueue()).map((x) => x.client_op_id)).toEqual(['b']);
  });

  it('reports a rejected (permanent) item and keeps flushing the rest', async () => {
    await enqueueReport(item('bad'));
    await enqueueReport(item('good'));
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
    await enqueueReport(item('a'));
    await enqueueReport(item('b'));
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
    for (let i = 0; i < REPORT_QUEUE_MAX; i += 1) await enqueueReport(item(`id-${i}`));
    const send = vi.fn(async () => undefined);
    const out = await flushReports(send, () => false);
    expect(out.sent).toBe(FLUSH_BATCH);
    expect(out.remaining).toBe(REPORT_QUEUE_MAX - FLUSH_BATCH);
  });

  it('generates distinct idempotency keys', () => {
    const ids = new Set(Array.from({ length: 50 }, () => newClientOpId()));
    expect(ids.size).toBe(50);
  });

  it('survives a broken stored value instead of throwing', async () => {
    localStorage.setItem('ongrid.h5.reportQueue', '{not json');
    expect(await loadQueue()).toEqual([]);
  });

  it('inspection queue also round-trips and removes', async () => {
    await enqueueInspection({
      client_op_id: 'insp-1',
      plan_id: 3,
      started_at: '2026-12-15T00:00:00Z',
      results: [{ code: 'cam_online', state: 'ok' }],
    });
    expect(await loadInspectionQueue()).toHaveLength(1);
    await removeInspection('insp-1');
    expect(await loadInspectionQueue()).toHaveLength(0);
  });

  // --- DT-C2-08 本地加密 ----------------------------------------------------

  it('encrypts the queue at rest with AES-GCM (no plaintext item fields in localStorage)', async () => {
    await enqueueReport(item('cipher-1', { description: '秘密描述-secret-desc' }));
    const raw = localStorage.getItem('ongrid.h5.reportQueue') ?? '';
    expect(raw).not.toContain('secret-desc');
    expect(raw).not.toContain('cipher-1');
    expect(raw).not.toContain('G3-CAM-0007');
    const env = JSON.parse(raw) as { v: number; alg: string; iv: string; ct: string };
    expect(env.v).toBe(1);
    expect(env.alg).toBe('AES-GCM');
    expect(env.iv).toBeTruthy();
    expect(env.ct).toBeTruthy();
    // 能解密读回原文。
    const q = await loadQueue();
    expect(q).toHaveLength(1);
    expect(q[0].client_op_id).toBe('cipher-1');
    expect(q[0].description).toBe('秘密描述-secret-desc');
  });

  it('reads legacy plaintext queue and transparently migrates it to ciphertext', async () => {
    const now = Date.now();
    localStorage.setItem(
      'ongrid.h5.reportQueue',
      JSON.stringify([
        {
          client_op_id: 'legacy-1',
          resource_code: 'G3-CAM-0007',
          fault_type: 'camera',
          description: '旧明文',
          queued_at: now - 1000,
        },
      ]),
    );
    const q = await loadQueue(now);
    expect(q).toHaveLength(1);
    expect(q[0].client_op_id).toBe('legacy-1');
    const raw = localStorage.getItem('ongrid.h5.reportQueue') ?? '';
    expect(raw.trim().startsWith('[')).toBe(false);
    expect(raw).not.toContain('旧明文');
    expect(JSON.parse(raw).alg).toBe('AES-GCM');
    // 迁移后仍能继续读。
    expect((await loadQueue(now))[0].client_op_id).toBe('legacy-1');
  });

  it('returns empty on tampered ciphertext without throwing or overwriting', async () => {
    await enqueueReport(item('tamper-1'));
    const raw = localStorage.getItem('ongrid.h5.reportQueue') ?? '';
    const env = JSON.parse(raw) as { v: number; alg: string; iv: string; ct: string };
    env.ct = `${env.ct.slice(0, -4)}AAAA`;
    const tampered = JSON.stringify(env);
    localStorage.setItem('ongrid.h5.reportQueue', tampered);
    expect(await loadQueue()).toEqual([]);
    // 不覆盖损坏的原密文（避免把可能还能恢复的数据抹掉）。
    expect(localStorage.getItem('ongrid.h5.reportQueue')).toBe(tampered);
  });

  it('clearly degrades and marks the envelope when crypto.subtle is unavailable', async () => {
    const real = globalThis.crypto;
    vi.stubGlobal('crypto', {
      getRandomValues: real.getRandomValues.bind(real),
      randomUUID: real.randomUUID.bind(real),
    });
    const res = await enqueueReport(item('degraded-1', { description: 'no-subtle' }));
    expect(res.accepted).toBe(true);
    const raw = localStorage.getItem('ongrid.h5.reportQueue') ?? '';
    const env = JSON.parse(raw) as { v: number; alg: string; degraded?: boolean; reason?: string };
    expect(env.alg).toBe('none');
    expect(env.degraded).toBe(true);
    expect(env.reason).toMatch(/subtle/i);
    expect(isQueueEncryptionDegraded()).toBe(true);
    // 降级 envelope 仍可读回（功能不丢）。
    const q = await loadQueue();
    expect(q).toHaveLength(1);
    expect(q[0].client_op_id).toBe('degraded-1');
  });

  it('stores and confirms sync conflicts separately (encrypted)', async () => {
    await addSyncConflict({
      key: 'report:op-c1',
      client_op_id: 'op-c1',
      kind: 'report',
      label: 'CAM-1',
      code: 'mechops.conflict',
      reason: 'already updated',
      at: Date.now(),
    });
    const list = await loadSyncConflicts();
    expect(list).toHaveLength(1);
    expect(list[0].client_op_id).toBe('op-c1');
    const raw = localStorage.getItem('ongrid.h5.syncConflicts') ?? '';
    expect(raw).not.toContain('already updated');
    expect(JSON.parse(raw).alg).toBe('AES-GCM');
    await removeSyncConflict('report:op-c1');
    expect(await loadSyncConflicts()).toEqual([]);
  });

  it('flushInspections still keeps its per-item contract', async () => {
    await enqueueInspection({
      client_op_id: 'insp-a',
      plan_id: 1,
      started_at: '2026-12-15T00:00:00Z',
      results: [],
    });
    await enqueueInspection({
      client_op_id: 'insp-b',
      plan_id: 2,
      started_at: '2026-12-15T00:00:00Z',
      results: [],
    });
    const send = vi.fn(async (x: { client_op_id: string }) => {
      if (x.client_op_id === 'insp-a') throw new Error('400');
    });
    const out = await flushInspections(send, () => true);
    expect(out.rejected).toBe(1);
    expect(out.sent).toBe(1);
    expect(out.remaining).toBe(0);
  });
});
