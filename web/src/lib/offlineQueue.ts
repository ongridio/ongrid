// 现场报修与巡检结果的离线队列 —— T-27 / T-39。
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
//
// 本地加密（DT-C2-08 / FR-804「本地加密」）：
//
//   · localStorage 里不再出现明文 JSON 数组，而是 `{v:1, alg:"AES-GCM", iv, ct}`；
//   · 密钥是每安装实例一份随机 256-bit AES-GCM key：优先以**不可导出**
//     CryptoKey 存在同源 IndexedDB（脚本读不到原始字节）；浏览器无
//     IndexedDB 时退回同源 localStorage 的单独 key `ongrid.h5.queueKey`
//     （只能防"顺手翻 localStorage"的明文暴露，不能防同源脚本 —— 安全边界
//     见交付说明的遗留项）；
//   · 旧版本写入的明文数组仍可读取，并在下一次读取时**透明迁移**成密文；
//   · 浏览器不支持 `crypto.subtle` 时明确降级：写入 `{v:1, alg:"none",
//     degraded:true, reason}` 并在首次降级时 `console.warn`，页面可读
//     `isQueueEncryptionDegraded()` 标注提示。不伪装成已加密。
//
// 因为 Web Crypto 是异步 API，本模块的读写函数全部是 async（调用点已同步改造）。

export type QueuedReport = {
  /** 幂等键：后端 orders.client_op_id，重复提交只建一张单。 */
  client_op_id: string;
  resource_code: string;
  fault_type: string;
  description: string;
  /** FR-802 现场照片（AES-GCM 密文队列内；补传时随 /h5/sync 上传）。 */
  photos?: { data_url: string; captured_at?: string }[];
  queued_at: number;
};

const STORAGE_KEY = 'ongrid.h5.reportQueue';

export const REPORT_TTL_MS = 24 * 60 * 60 * 1000;
export const REPORT_QUEUE_MAX = 200;
/** 一轮补传最多发多少条：断网攒了 200 条时，一次性打出去会把现场那点带宽占满。 */
export const FLUSH_BATCH = 20;

// ---------------------------------------------------------------------------
// 加密存储层（AES-GCM + 每安装密钥）
// ---------------------------------------------------------------------------

const KEY_STORAGE = 'ongrid.h5.queueKey';
const KEY_DB_NAME = 'ongrid-h5-queue';
const KEY_DB_STORE = 'keys';
const KEY_DB_ID = 'aes-gcm-256';
const IV_BYTES = 12;

type EncryptedEnvelope = { v: 1; alg: 'AES-GCM'; iv: string; ct: string };
type DegradedEnvelope = { v: 1; alg: 'none'; degraded: true; reason: string; ct: string };

let cachedKey: CryptoKey | null | undefined;
let encryptionDegraded = false;
let degradedWarned = false;

function subtleCrypto(): SubtleCrypto | null {
  try {
    return typeof globalThis !== 'undefined' && globalThis.crypto?.subtle ? globalThis.crypto.subtle : null;
  } catch {
    return null;
  }
}

function randomBytes(n: number): Uint8Array {
  const out = new Uint8Array(n);
  if (typeof globalThis !== 'undefined' && globalThis.crypto?.getRandomValues) {
    globalThis.crypto.getRandomValues(out);
  } else {
    for (let i = 0; i < n; i += 1) out[i] = Math.floor(Math.random() * 256);
  }
  return out;
}

function bytesToB64(bytes: Uint8Array): string {
  let bin = '';
  for (let i = 0; i < bytes.length; i += 1) bin += String.fromCharCode(bytes[i]);
  return btoa(bin);
}

function b64ToBytes(b64: string): Uint8Array {
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) out[i] = bin.charCodeAt(i);
  return out;
}

function encodeText(text: string): Uint8Array {
  return new TextEncoder().encode(text);
}

function decodeText(bytes: Uint8Array): string {
  return new TextDecoder().decode(bytes);
}

/** 取出独立的 ArrayBuffer 交给 Web Crypto（避免 SharedArrayBuffer 的类型歧义）。 */
function toArrayBuffer(bytes: Uint8Array): ArrayBuffer {
  const copy = new Uint8Array(bytes.byteLength);
  copy.set(bytes);
  return copy.buffer;
}

function markDegraded(reason: string): void {
  encryptionDegraded = true;
  if (!degradedWarned) {
    degradedWarned = true;
    console.warn(`[offlineQueue] 本地加密降级（${reason}）：离线队列将以未加密 envelope 存储，请升级浏览器/WebView。`);
  }
}

function idbOpen(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    if (typeof indexedDB === 'undefined' || !indexedDB) {
      reject(new Error('indexedDB unavailable'));
      return;
    }
    let req: IDBOpenDBRequest;
    try {
      req = indexedDB.open(KEY_DB_NAME, 1);
    } catch (err) {
      reject(err);
      return;
    }
    req.onupgradeneeded = () => {
      const db = req.result;
      if (!db.objectStoreNames.contains(KEY_DB_STORE)) db.createObjectStore(KEY_DB_STORE);
    };
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error ?? new Error('indexedDB open failed'));
    req.onblocked = () => reject(new Error('indexedDB blocked'));
  });
}

async function idbGetKey(): Promise<CryptoKey | null> {
  const db = await idbOpen();
  try {
    return await new Promise<CryptoKey | null>((resolve, reject) => {
      const tx = db.transaction(KEY_DB_STORE, 'readonly');
      const req = tx.objectStore(KEY_DB_STORE).get(KEY_DB_ID);
      req.onsuccess = () => resolve((req.result as CryptoKey | undefined) ?? null);
      req.onerror = () => reject(req.error ?? new Error('indexedDB get failed'));
    });
  } finally {
    db.close();
  }
}

async function idbPutKey(key: CryptoKey): Promise<void> {
  const db = await idbOpen();
  try {
    await new Promise<void>((resolve, reject) => {
      const tx = db.transaction(KEY_DB_STORE, 'readwrite');
      tx.objectStore(KEY_DB_STORE).put(key, KEY_DB_ID);
      tx.oncomplete = () => resolve();
      tx.onerror = () => reject(tx.error ?? new Error('indexedDB put failed'));
      tx.onabort = () => reject(tx.error ?? new Error('indexedDB put aborted'));
    });
  } finally {
    db.close();
  }
}

function readFallbackKeyRaw(): string | null {
  try {
    return localStorage.getItem(KEY_STORAGE);
  } catch {
    return null;
  }
}

function writeFallbackKeyRaw(b64: string): void {
  try {
    localStorage.setItem(KEY_STORAGE, b64);
  } catch {
    // 配额满/隐私模式：密钥写不进去时本次加密仅保存在内存里，刷新后旧密文不可解；
    // 调用方仍能拿到"写成功"的密文，但下次读取会返回空队列而不是崩溃。
  }
}

async function importRawKey(b64: string): Promise<CryptoKey | null> {
  const subtle = subtleCrypto();
  if (!subtle) return null;
  try {
    const raw = b64ToBytes(b64);
    if (raw.length !== 32) return null;
    return await subtle.importKey('raw', toArrayBuffer(raw), { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
  } catch {
    return null;
  }
}

async function generateKey(): Promise<CryptoKey | null> {
  const subtle = subtleCrypto();
  if (!subtle) return null;
  const raw = randomBytes(32);
  try {
    return await subtle.importKey('raw', toArrayBuffer(raw), { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
  } catch {
    return null;
  }
}

/**
 * getStoredKey 只读已存在的密钥（解密路径）。
 * 绝不能在这里生成新 key：旧密文配新 key 只会解密失败并被误判成"队列为空"。
 */
async function getStoredKey(): Promise<CryptoKey | null> {
  if (cachedKey !== undefined) return cachedKey;
  if (!subtleCrypto()) return null;
  let key: CryptoKey | null = null;
  try {
    key = await idbGetKey();
  } catch {
    key = null;
  }
  if (!key) {
    const fallback = readFallbackKeyRaw();
    if (fallback) key = await importRawKey(fallback);
  }
  cachedKey = key;
  return key;
}

// fallback 路径需要能持久化的 raw key：重写一份可导出 key（仅在无 IDB 时使用）。
async function createFallbackKey(): Promise<CryptoKey | null> {
  const subtle = subtleCrypto();
  if (!subtle) return null;
  const raw = randomBytes(32);
  writeFallbackKeyRaw(bytesToB64(raw));
  try {
    return await subtle.importKey('raw', toArrayBuffer(raw), { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
  } catch {
    return null;
  }
}

async function resolveWriteKey(): Promise<CryptoKey | null> {
  if (cachedKey) return cachedKey;
  if (!subtleCrypto()) return null;
  try {
    const existingIdb = await idbGetKey();
    if (existingIdb) {
      cachedKey = existingIdb;
      return existingIdb;
    }
  } catch {
    // 无 IndexedDB → 走 fallback
    const raw = readFallbackKeyRaw();
    if (raw) {
      const k = await importRawKey(raw);
      if (k) {
        cachedKey = k;
        return k;
      }
    }
    const k = await createFallbackKey();
    if (k) cachedKey = k;
    return k;
  }
  // IDB 可用但还没有 key：生成并写入 IDB（不可导出 CryptoKey）。
  try {
    const raw = randomBytes(32);
    const subtle = subtleCrypto();
    if (!subtle) return null;
    const key = await subtle.importKey('raw', toArrayBuffer(raw), { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
    await idbPutKey(key);
    cachedKey = key;
    return key;
  } catch {
    const k = await createFallbackKey();
    if (k) cachedKey = k;
    return k;
  }
}

/** 当前运行时的本地加密状态：'aes-gcm' 正常 / 'degraded' 明确降级 / 'unknown' 尚未读写。 */
export function getOfflineQueueEncryptionStatus(): 'aes-gcm' | 'degraded' | 'unknown' {
  if (encryptionDegraded) return 'degraded';
  if (typeof cachedKey !== 'undefined' && cachedKey !== undefined) return 'aes-gcm';
  return 'unknown';
}

/** 浏览器是否已明确降级为不加密 envelope（页面据此显示提示）。 */
export function isQueueEncryptionDegraded(): boolean {
  return encryptionDegraded;
}

function decodeEnvelopeJson(ct: string): unknown[] {
  try {
    const parsed = JSON.parse(decodeText(b64ToBytes(ct)));
    return Array.isArray(parsed) ? parsed : [];
  } catch {
    return [];
  }
}

type StoredRead = { items: unknown[]; needsRewrite: boolean };

async function readStored(key: string): Promise<StoredRead> {
  let raw: string | null = null;
  try {
    raw = localStorage.getItem(key);
  } catch {
    return { items: [], needsRewrite: false };
  }
  if (!raw) return { items: [], needsRewrite: false };
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return { items: [], needsRewrite: false };
  }
  // 旧版明文数组：可读，且调用方会重写为密文（兼容迁移）。
  if (Array.isArray(parsed)) return { items: parsed, needsRewrite: true };
  if (!parsed || typeof parsed !== 'object') return { items: [], needsRewrite: false };
  const env = parsed as { v?: unknown; alg?: unknown; iv?: unknown; ct?: unknown; reason?: unknown };
  if (env.v !== 1 || typeof env.ct !== 'string') return { items: [], needsRewrite: false };
  if (env.alg === 'none') {
    markDegraded(typeof env.reason === 'string' && env.reason ? env.reason : 'crypto.subtle unavailable');
    return { items: decodeEnvelopeJson(env.ct), needsRewrite: false };
  }
  if (env.alg !== 'AES-GCM' || typeof env.iv !== 'string') return { items: [], needsRewrite: false };
  const subtle = subtleCrypto();
  if (!subtle) {
    markDegraded('crypto.subtle unavailable');
    // 无法解密：保留原密文不覆盖（避免把旧数据抹掉），本次返回空队列。
    return { items: [], needsRewrite: false };
  }
  try {
    const key = await getStoredKey();
    if (!key) return { items: [], needsRewrite: false };
    const plain = await subtle.decrypt(
      { name: 'AES-GCM', iv: toArrayBuffer(b64ToBytes(String(env.iv))) },
      key,
      toArrayBuffer(b64ToBytes(String(env.ct))),
    );
    const decoded = JSON.parse(decodeText(new Uint8Array(plain)));
    return { items: Array.isArray(decoded) ? decoded : [], needsRewrite: false };
  } catch {
    // 密文损坏 / 密钥丢失：不抛错、不覆盖原值，返回空队列（同"坏 JSON"旧行为）。
    return { items: [], needsRewrite: false };
  }
}

async function writeStored(key: string, items: unknown[]): Promise<boolean> {
  const json = JSON.stringify(items);
  const subtle = subtleCrypto();
  if (subtle) {
    try {
      const cryptoKey = await resolveWriteKey();
      if (cryptoKey) {
        const iv = randomBytes(IV_BYTES);
        const cipher = await subtle.encrypt({ name: 'AES-GCM', iv: toArrayBuffer(iv) }, cryptoKey, toArrayBuffer(encodeText(json)));
        const env: EncryptedEnvelope = {
          v: 1,
          alg: 'AES-GCM',
          iv: bytesToB64(iv),
          ct: bytesToB64(new Uint8Array(cipher)),
        };
        localStorage.setItem(key, JSON.stringify(env));
        encryptionDegraded = false;
        return true;
      }
    } catch {
      // 落到下面的显式降级分支
    }
  }
  try {
    markDegraded('crypto.subtle unavailable');
    const env: DegradedEnvelope = {
      v: 1,
      alg: 'none',
      degraded: true,
      reason: subtle ? 'encryption failed' : 'crypto.subtle unavailable',
      ct: bytesToB64(encodeText(json)),
    };
    localStorage.setItem(key, JSON.stringify(env));
    return true;
  } catch {
    return false;
  }
}

// 同一 storage key 的读-改-写串行化：两个 async enqueue 并发时后写的不能覆盖先写的。
const locks = new Map<string, Promise<unknown>>();
function withLock<T>(key: string, fn: () => Promise<T>): Promise<T> {
  const prev = locks.get(key) ?? Promise.resolve();
  const next = prev.catch(() => undefined).then(fn);
  locks.set(
    key,
    next.catch(() => undefined),
  );
  return next;
}

function writeRawLocked(key: string, items: unknown[]): Promise<boolean> {
  return withLock(key, () => writeStored(key, items));
}

// ---------------------------------------------------------------------------
// 报修队列
// ---------------------------------------------------------------------------

function normalizeReports(raw: unknown[]): QueuedReport[] {
  return raw.filter(
    (x): x is QueuedReport =>
      Boolean(x) &&
      typeof (x as QueuedReport).client_op_id === 'string' &&
      typeof (x as QueuedReport).resource_code === 'string',
  );
}

async function readReportQueue(now: number): Promise<QueuedReport[]> {
  return withLock(STORAGE_KEY, async () => {
    const { items, needsRewrite } = await readStored(STORAGE_KEY);
    const all = normalizeReports(items);
    const alive = all.filter((x) => now - x.queued_at < REPORT_TTL_MS);
    if (needsRewrite || alive.length !== items.length) {
      await writeStored(STORAGE_KEY, alive);
    }
    return alive;
  });
}

/** loadQueue 读取未过期的队列（顺带把过期的清掉；旧明文会迁移成密文）。 */
export function loadQueue(now: number = Date.now()): Promise<QueuedReport[]> {
  return readReportQueue(now);
}

/**
 * enqueueReport 入队一条报修。
 *
 * 返回 dropped 表示因为超限被挤掉的条数：调用方要把这个数说出来，
 * 现场才知道"有一张单没存上"。
 */
export async function enqueueReport(
  item: Omit<QueuedReport, 'queued_at'> & { queued_at?: number },
  now: number = Date.now(),
): Promise<{ accepted: boolean; dropped: number }> {
  return withLock(STORAGE_KEY, async () => {
    const { items } = await readStored(STORAGE_KEY);
    const alive = normalizeReports(items).filter(
      (x) => now - x.queued_at < REPORT_TTL_MS && x.client_op_id !== item.client_op_id,
    );
    const entry: QueuedReport = {
      client_op_id: item.client_op_id,
      resource_code: item.resource_code,
      fault_type: item.fault_type,
      description: item.description,
      ...(item.photos && item.photos.length > 0 ? { photos: item.photos } : {}),
      queued_at: item.queued_at ?? now,
    };
    alive.push(entry);
    let dropped = 0;
    while (alive.length > REPORT_QUEUE_MAX) {
      alive.shift();
      dropped += 1;
    }
    const accepted = await writeStored(STORAGE_KEY, alive);
    return { accepted, dropped: accepted ? dropped : 0 };
  });
}

/** removeReport 在补传成功后移除一条。 */
export async function removeReport(clientOpId: string): Promise<void> {
  await withLock(STORAGE_KEY, async () => {
    const { items } = await readStored(STORAGE_KEY);
    await writeStored(
      STORAGE_KEY,
      normalizeReports(items).filter((x) => x.client_op_id !== clientOpId),
    );
  });
}

/**
 * flushReports 按批补传（逐条降级路径）。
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
  const pending = await loadQueue(now);
  let sent = 0;
  let rejected = 0;
  let failed = false;
  const batch = pending.slice(0, FLUSH_BATCH);
  for (const item of batch) {
    try {
      await send(item);
      await removeReport(item.client_op_id);
      sent += 1;
    } catch (err) {
      if (isPermanent(err)) {
        await removeReport(item.client_op_id);
        rejected += 1;
        continue;
      }
      failed = true;
      break;
    }
  }
  return { sent, rejected, failed, remaining: (await loadQueue(now)).length };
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

function normalizeInspections(raw: unknown[]): QueuedInspection[] {
  return raw.filter(
    (x): x is QueuedInspection =>
      Boolean(x) &&
      typeof (x as QueuedInspection).client_op_id === 'string' &&
      typeof (x as QueuedInspection).plan_id === 'number',
  );
}

async function readInspectionQueue(now: number): Promise<QueuedInspection[]> {
  return withLock(INSPECTION_KEY, async () => {
    const { items, needsRewrite } = await readStored(INSPECTION_KEY);
    const all = normalizeInspections(items);
    const alive = all.filter((x) => now - x.queued_at < INSPECTION_TTL_MS);
    if (needsRewrite || alive.length !== items.length) {
      await writeStored(INSPECTION_KEY, alive);
    }
    return alive;
  });
}

/** loadInspectionQueue 读取未过期的巡检队列（顺带清掉过期的）。 */
export function loadInspectionQueue(now: number = Date.now()): Promise<QueuedInspection[]> {
  return readInspectionQueue(now);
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
export async function enqueueInspection(
  item: Omit<QueuedInspection, 'queued_at'> & { queued_at?: number },
  now: number = Date.now(),
): Promise<EnqueueInspectionResult> {
  return withLock(INSPECTION_KEY, async () => {
    const { items } = await readStored(INSPECTION_KEY);
    const alive = normalizeInspections(items).filter((x) => now - x.queued_at < INSPECTION_TTL_MS);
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
    const accepted = await writeStored(INSPECTION_KEY, current);
    return { accepted, dropped: accepted ? dropped : 0, replaced: accepted ? replacedPlan : false };
  });
}

export async function removeInspection(clientOpId: string): Promise<void> {
  await withLock(INSPECTION_KEY, async () => {
    const { items } = await readStored(INSPECTION_KEY);
    await writeStored(
      INSPECTION_KEY,
      normalizeInspections(items).filter((x) => x.client_op_id !== clientOpId),
    );
  });
}

/**
 * flushInspections 按批补传巡检结果（逐条降级路径）。
 *
 * 与 `flushReports` 同一套停止条件：可重试错误（网络 / 5xx）立刻停，确定性拒绝
 * （400/403/404）移除该条并继续 —— 留在队列里只会阻塞后面所有条目。
 */
export async function flushInspections(
  send: (item: QueuedInspection) => Promise<void>,
  isPermanent: (err: unknown) => boolean,
  now: number = Date.now(),
): Promise<{ sent: number; rejected: number; failed: boolean; remaining: number }> {
  const pending = await loadInspectionQueue(now);
  let sent = 0;
  let rejected = 0;
  let failed = false;
  for (const item of pending.slice(0, FLUSH_BATCH)) {
    try {
      await send(item);
      await removeInspection(item.client_op_id);
      sent += 1;
    } catch (err) {
      if (isPermanent(err)) {
        await removeInspection(item.client_op_id);
        rejected += 1;
        continue;
      }
      failed = true;
      break;
    }
  }
  return { sent, rejected, failed, remaining: (await loadInspectionQueue(now)).length };
}

// ---------------------------------------------------------------------------
// 补传冲突（DT-C2-06 / FR-804「冲突提示人工确认」）
//
// 服务端 `/h5/sync` 对单条返回 `state:"conflict"`（例如工单已关闭/巡检 run 已
// 终态被他人更新）。这类条目既不自动重试（永远是冲突）也不静默丢弃：从自动
// 队列移出、放进独立的冲突列表，页面展示「已被他人更新，请确认」并由现场
// 逐条点确认移除。与队列同样加密存储（复用同一套 envelope/密钥）。
// ---------------------------------------------------------------------------

export type SyncConflict = {
  /** `${kind}:${client_op_id}` */
  key: string;
  client_op_id: string;
  kind: string;
  label?: string;
  code?: string;
  reason?: string;
  at: number;
};

const CONFLICT_KEY = 'ongrid.h5.syncConflicts';

function normalizeConflicts(raw: unknown[]): SyncConflict[] {
  return raw.filter(
    (x): x is SyncConflict =>
      Boolean(x) &&
      typeof (x as SyncConflict).key === 'string' &&
      typeof (x as SyncConflict).client_op_id === 'string',
  );
}

export function loadSyncConflicts(): Promise<SyncConflict[]> {
  return withLock(CONFLICT_KEY, async () => {
    const { items, needsRewrite } = await readStored(CONFLICT_KEY);
    const list = normalizeConflicts(items);
    if (needsRewrite) await writeStored(CONFLICT_KEY, list);
    return list;
  });
}

export async function addSyncConflict(entry: SyncConflict): Promise<void> {
  await withLock(CONFLICT_KEY, async () => {
    const { items } = await readStored(CONFLICT_KEY);
    const next = normalizeConflicts(items).filter((x) => x.key !== entry.key);
    next.push(entry);
    while (next.length > REPORT_QUEUE_MAX) next.shift();
    await writeStored(CONFLICT_KEY, next);
  });
}

export async function removeSyncConflict(key: string): Promise<void> {
  await withLock(CONFLICT_KEY, async () => {
    const { items } = await readStored(CONFLICT_KEY);
    await writeStored(
      CONFLICT_KEY,
      normalizeConflicts(items).filter((x) => x.key !== key),
    );
  });
}

export async function clearSyncConflicts(): Promise<void> {
  await writeRawLocked(CONFLICT_KEY, []);
}
