// 现场端巡检任务包的本地缓存 —— T-39。
//
// 与 `h5DeviceCache.ts` 同一套口径（localStorage + 7 天硬过期 + 写失败不算错），
// 但缓存的是**一整包**任务：计划（含检查项）与今日在跑的 run。理由见设计 §16.3：
// 隧道里没有信号，而巡检必须在设备旁边一次做完；分两个端点拿数据的话，断网前
// 那次刷新可能只成功一半（拿到计划、没拿到 run），现场就会为一次已经在进行的
// 巡检重复建一条新 run。
//
// 三条边界：
//
//  1. **7 天硬过期**（与设备卡同 TTL）。过期就删，不做"最后一次已知"以外的
//     推断 —— 一周前的检查项与现在的计划没有关系。
//  2. **版本号只比对、不计算**。`plans_version` 是服务端在**全部计划**（含停用、
//     含软删）上取的 max(updated_at)，**不等于** `max(plans[].updated_at)`
//     （下发的是启用子集）。前端自己算一遍的后果是：把最新的那份计划停用后，
//     本地算出来的版本号不变 → 不重拉 → 现场继续按一张已停用的计划执行。
//  3. **变更是集合级的**：版本变了整批替换，不做逐计划 diff（计划是十级，
//     diff 的代码量与出错面都不划算；而且半份新半份旧比全旧更危险）。
//
// 计划被**软删**时版本号未必变（软删不一定推 updated_at），那条只能靠"下发集合
// 变短"发现；而发现之后**不能立刻删本地副本**（队列里还有该计划的待提交结果时
// 要保留到队列清空）。这条规则属于队列，不属于缓存 —— 见 H5Inspection 的注释。

import type { H5InspectionTasks } from '@/api/h5';

const KEY = 'ongrid.h5.inspectionTasks';
export const H5_TASKS_CACHE_TTL_MS = 7 * 24 * 60 * 60 * 1000;

type Envelope = {
  savedAt: number;
  /** 保存时服务端给的 plans_version（可能缺失 —— 没有任何计划时后端不带这个字段）。 */
  version?: string;
  tasks: H5InspectionTasks;
};

/** saveH5Tasks 在每次成功拉取任务包之后调用（覆盖旧快照）。 */
export function saveH5Tasks(tasks: H5InspectionTasks): void {
  if (!tasks || !Array.isArray(tasks.plans)) return;
  try {
    const env: Envelope = { savedAt: Date.now(), version: tasks.plans_version, tasks };
    localStorage.setItem(KEY, JSON.stringify(env));
  } catch {
    // 配额满 / 隐私模式：缓存是优化，失败就当作没有离线能力。
  }
}

/** loadH5Tasks 读一份未过期的缓存。返回 ageMs 让界面能写清"这是什么时候的"。 */
export function loadH5Tasks(): { tasks: H5InspectionTasks; ageMs: number; version?: string } | null {
  try {
    const raw = localStorage.getItem(KEY);
    if (!raw) return null;
    const env = JSON.parse(raw) as Envelope;
    if (!env?.tasks || typeof env.savedAt !== 'number') return null;
    const age = Date.now() - env.savedAt;
    if (age < 0 || age > H5_TASKS_CACHE_TTL_MS) {
      localStorage.removeItem(KEY);
      return null;
    }
    return { tasks: env.tasks, ageMs: age, version: env.version };
  } catch {
    return null;
  }
}

/** clearH5TasksCache 用于"退出/切换身份"。 */
export function clearH5TasksCache(): void {
  try {
    localStorage.removeItem(KEY);
  } catch {
    // 同上：清不掉不是错误。
  }
}

/**
 * mergeTaskBundle 决定"这一次的响应要不要整批替换本地计划"。
 *
 * 规则只有一条：**版本号相同 → 计划列表不动，只换 runs**。
 *   - 版本号相同意味着服务端的计划集合自上次保存以来没变，本地那份是等价的；
 *     换掉它没有任何收益，反而会让正在录入的人看到列表"跳"一下。
 *   - 版本号不同（含"本地有版本、服务端没有"= 计划被删空了）→ 整批替换。
 *
 * `replaced` 是给测试与调试看的：界面上没有它，但"有没有重拉"这件事只有它能证明。
 */
export function mergeTaskBundle(
  cached: { tasks: H5InspectionTasks; version?: string } | null,
  fresh: H5InspectionTasks,
): { tasks: H5InspectionTasks; replaced: boolean } {
  if (!cached) return { tasks: fresh, replaced: true };
  if (cached.version !== fresh.plans_version) return { tasks: fresh, replaced: true };
  // 版本一致：计划沿用本地那份，runs 一律用新响应（它们没有版本号，且必须最新）。
  return {
    tasks: { ...fresh, plans: cached.tasks.plans, plans_version: fresh.plans_version },
    replaced: false,
  };
}
