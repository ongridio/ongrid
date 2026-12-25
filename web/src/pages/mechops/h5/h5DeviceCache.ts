// 设备卡的本地缓存 —— T-25 验收「离线读 7 天缓存」。
//
// 为什么是 localStorage 而不是 Service Worker：现场机房、隧道、桥下经常没有
// 信号，但人只看"这一台设备长什么样、上次什么时候在线"。给一张卡做离线，用
// 一个 40 行的读写函数就够；引入 SW 要处理版本、预缓存清单、激活时机，而它
// 真正划算的场景是"整个应用离线可用"，不是一张卡。
//
// 三条边界：
//
//	1. **7 天硬过期**。过期就是过期，不做"最后一次已知"以外的任何推断 ——
//	   一周前的状态和现在的状态没有关系，显示成有效数据是最坏的误导。
//	2. **只缓存设备卡**，不缓存报修/在途单。那些数据必须最新，缓存它们会让人
//	   以为"没人处理过"，从而重复报修。
//	3. **写失败不算错**。隐私模式 / 配额满都会让 setItem 抛异常；缓存是优化，
//	   不是功能前提，静默降级为"没有离线能力"。

import type { H5Device } from '@/api/h5';

const KEY_PREFIX = 'ongrid.h5.device.';
export const H5_DEVICE_CACHE_TTL_MS = 7 * 24 * 60 * 60 * 1000;

type Envelope = { savedAt: number; device: H5Device };

function keyOf(code: string): string {
  return KEY_PREFIX + code;
}

/** saveH5Device 在每次成功加载设备卡之后调用（覆盖旧快照）。 */
export function saveH5Device(device: H5Device): void {
  if (!device?.resource_code) return;
  try {
    const env: Envelope = { savedAt: Date.now(), device };
    localStorage.setItem(keyOf(device.resource_code), JSON.stringify(env));
  } catch {
    // 配额满 / 隐私模式：缓存是优化，失败就当作没有。
  }
}

/**
 * loadH5Device 读一份未过期的缓存。
 *
 * 返回 ageMs 让调用方能把"这是 3 天前的数据"明确写在界面上 —— 一个不标注
 * 时间的离线卡片，比没有离线能力更危险。
 */
export function loadH5Device(code: string): { device: H5Device; ageMs: number } | null {
  if (!code) return null;
  try {
    const raw = localStorage.getItem(keyOf(code));
    if (!raw) return null;
    const env = JSON.parse(raw) as Envelope;
    if (!env?.device || typeof env.savedAt !== 'number') return null;
    const age = Date.now() - env.savedAt;
    if (age < 0 || age > H5_DEVICE_CACHE_TTL_MS) {
      // 过期就删掉：留着只会在下次读取时反复走一遍同样的判断。
      localStorage.removeItem(keyOf(code));
      return null;
    }
    return { device: env.device, ageMs: age };
  } catch {
    return null;
  }
}

/** clearH5DeviceCache 用于"退出/切换身份"—— 别把上一个人的可见范围留下来。 */
export function clearH5DeviceCache(): void {
  try {
    const stale: string[] = [];
    for (let i = 0; i < localStorage.length; i += 1) {
      const k = localStorage.key(i);
      if (k && k.startsWith(KEY_PREFIX)) stale.push(k);
    }
    for (const k of stale) localStorage.removeItem(k);
  } catch {
    // 同上：清不掉不是错误。
  }
}

/** 把毫秒差写成"3 天前"这种能直接放进句子的形式。 */
export function describeAge(ageMs: number, tr: (zh: string, en: string) => string): string {
  const minutes = Math.floor(ageMs / 60000);
  if (minutes < 60) return tr(`${Math.max(1, minutes)} 分钟前`, `${Math.max(1, minutes)} min ago`);
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return tr(`${hours} 小时前`, `${hours} h ago`);
  return tr(`${Math.floor(hours / 24)} 天前`, `${Math.floor(hours / 24)} d ago`);
}
