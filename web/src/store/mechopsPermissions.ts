// mechopsPermissions.ts — session-scoped cache + hook for
// GET /v1/mechops/permissions/me.
//
// 为什么需要这一层：后端一直在 /permissions/me 里算好「谁能读哪个菜单页」
// （can_read 由 casbin + 角色桥接的统一求值结果得出），但 SPA 从未调用它，
// 于是机电运维的 12 个入口对任何登录用户都显示，点进去才被后端 403 打回。
// 这里把它取一次并缓存：
//   - 单飞：同时挂载的多个组件（Sidebar + 设备台账）只发一次请求；
//   - 会话级缓存：token 变化/登出时清空，与 store/me.ts 同一口径，
//     不给下一个登录的用户留下上一个人的权限；
//   - 失败不抛出：只记录 error，由调用方 fail-open（见 menuCanRead）。
//
// fail-open 的口径（故意如此）：菜单只是入口，真正的拦截在服务端 ——
// 每个端点都有自己的 mechops:*:* 守卫，点进去最多得到 403。反过来
// fail-closed 会让权限接口抖一下所有人都看不见整个模块，损失更大。
import { useCallback, useEffect } from 'react';
import { create } from 'zustand';
import { permissionsMe, type PermissionView } from '@/api/mechops';
import { useAuth } from '@/store/auth';

type MechopsPermissionStore = {
  view: PermissionView | null;
  loading: boolean;
  error: unknown;
  inflight: Promise<PermissionView | null> | null;
  setView(view: PermissionView): void;
  clear(): void;
  setLoading(loading: boolean): void;
  setError(error: unknown): void;
  setInflight(p: Promise<PermissionView | null> | null): void;
};

const useStore = create<MechopsPermissionStore>((set) => ({
  view: null,
  loading: false,
  error: null,
  inflight: null,
  setView: (view) => set({ view, error: null }),
  clear: () => set({ view: null, error: null, inflight: null, loading: false }),
  setLoading: (loading) => set({ loading }),
  setError: (error) => set({ error }),
  setInflight: (inflight) => set({ inflight }),
}));

/**
 * loadMechopsPermissions fetches /permissions/me once per session.
 *
 * Single-flight: a second caller while a request is in flight joins the same
 * promise instead of sending another one. `force` refreshes the cached view
 * (used after a role change).
 */
export async function loadMechopsPermissions(force = false): Promise<PermissionView | null> {
  const st = useStore.getState();
  if (!force && st.view) return st.view;
  if (st.inflight) return st.inflight;

  useStore.getState().setLoading(true);
  useStore.getState().setError(null);
  const p: Promise<PermissionView | null> = permissionsMe()
    .then((view) => {
      useStore.getState().setView(view);
      return view;
    })
    .catch((err: unknown) => {
      // The caller decides what a failure means (the menu shows everything);
      // storing it keeps the reason available for a debugging tooltip.
      useStore.getState().setError(err);
      return null;
    })
    .finally(() => {
      useStore.getState().setLoading(false);
      useStore.getState().setInflight(null);
    });

  useStore.getState().setInflight(p);
  return p;
}

/** clearMechopsPermissions drops the cached view (logout / token change). */
export function clearMechopsPermissions(): void {
  useStore.getState().clear();
}

/**
 * useMechopsPermissions subscribes to the cached view and loads it on mount.
 *
 * Every component that needs the same answer (the sidebar, the ledger row
 * actions) calls this; the store guarantees one HTTP request.
 */
export function useMechopsPermissions(): {
  view: PermissionView | null;
  loading: boolean;
  error: unknown;
  reload: () => Promise<PermissionView | null>;
} {
  const view = useStore((s) => s.view);
  const loading = useStore((s) => s.loading);
  const error = useStore((s) => s.error);
  const token = useAuth((s) => s.token);

  useEffect(() => {
    if (!token) {
      // No session: drop whatever the previous user left behind and do not
      // touch the network (the sidebar must not 401 on the login screen).
      if (view !== null || error !== null) clearMechopsPermissions();
      return;
    }
    if (view || loading) return;
    // A failed read is NOT retried by this effect: error is part of the deps,
    // so retrying here would loop forever on a 500. Reloading is an explicit
    // action (reload()), and the menu stays fail-open until then.
    if (error) return;
    void loadMechopsPermissions(false);
  }, [token, view, loading, error]);

  const reload = useCallback(async () => loadMechopsPermissions(true), []);

  return { view, loading, error, reload };
}

/**
 * menuCanRead reports whether the caller may see one sidebar entry.
 *
 * `path` is the sidebar's route (`/mechops/resources`); the payload keys the
 * menu by that same path. Two deliberate fail-open cases:
 *   - view === null (still loading, or the request failed) → true, per the
 *     module-level note;
 *   - a path the payload does not mention at all → true. A page added to the
 *     sidebar before the backend learns about it must not vanish silently;
 *     its route guard still refuses the request.
 */
export function menuCanRead(view: PermissionView | null, path: string): boolean {
  if (!view) return true;
  const entry = (view.menu ?? []).find((item) => item.path === path);
  if (!entry) return true;
  return entry.can_read === true;
}

/**
 * hasObjAct answers "does the caller hold this obj:act?" off the payload's
 * pre-evaluated `objs` list — the same list the backend derived can_read from,
 * so the UI and the route guard cannot disagree.
 *
 * ⚠️ `objs` 是按中心取并集的结果，**不是授权凭据**（设计 §4.5 强注）。
 * 它只用来决定"这个按钮要不要出现在这一页"；真正的裁决永远在服务端 ——
 * 按钮在、接口 403 是完全正常的组合（例如按钮取自 A 中心的键，而对象在 B 中心）。
 * 任何人想把 `hasObjAct(...)` 的结果当作"他一定能做这件事"来用，都是在制造越权。
 *
 * A null view (loading / failed) answers true: gating a write action on a
 * flaky permission read would lock operators out of a control they can
 * actually use, and the server's 403 is a better refusal than a disabled
 * button that explains nothing.
 */
export function hasObjAct(view: PermissionView | null, objAct: string): boolean {
  if (!view) return true;
  return (view.objs ?? []).includes(objAct);
}

/**
 * hasObjActForDom answers the same question as `hasObjAct`, but **for one
 * centre** — the centre of the object the button acts on (QA-2).
 *
 * 为什么需要它：`objs` 是**按中心取并集**。在 A 中心是 S、在 B 中心是 V 的
 * 账号，并集里有 `audit:list`（来自 A）—— 于是打开 B 中心的资源详情时按钮
 * 亮着，点下去 403。按钮的判定对象是"这一台设备"，它属于哪个中心，就该按哪个
 * 中心求值。
 *
 * 三条口径（与后端 `PermissionView.ObjsByDom` 一一对应）：
 *   - `view == null`（加载中 / 权限接口失败）→ **true**：fail-open，与
 *     `hasObjAct` 同一条口径（真正的拦截在服务端）；
 *   - `view.objs_by_dom?.[dom]` 存在 → **只看它**（这一行就是答案）；
 *   - 否则（字段缺失 = 老后端 / 超管 / 单值回退；或该中心不在 map 里；或
 *     `dom` 是空串）→ 退回 `hasObjAct(view, objAct)` 的并集。
 *
 * `hasObjAct` 本体一字未改：其它调用点（页面级写按钮、还没选中具体资源的面板）
 * 判的是"这个人整体上能不能写"，那本来就是这个并集的意思。
 */
export function hasObjActForDom(
  view: PermissionView | null,
  dom: string | undefined,
  objAct: string,
): boolean {
  if (!view) return true;
  const byDom = view.objs_by_dom;
  if (dom && byDom) {
    const list = byDom[dom];
    if (list) return list.includes(objAct);
  }
  return hasObjAct(view, objAct);
}

/**
 * menuCanWrite reports whether the caller may perform the **write** action of
 * one menu page, using the backend's own answer (`menu[].can_write`).
 *
 * 为什么不让前端自己拼：写键不总是"读键把 :list 换成 :write"——巡检页的写是
 * `inspection:plan`（编计划），备件页的写是 `stock:write`，两条都是后端
 * `menuWriteKey` 的显式映射（设计 R-7）。前端再拼一遍，就会出现两份"键 → 页面"
 * 的映射，而这正是 T-43 之前 /permissions/me 与路由守卫漂移的同一个成因。
 *
 * Fail-open 与 menuCanRead 同一条口径：null view（加载中/失败）与 payload 里
 * 没有的路径都答 true（真正的拦截在服务端）。
 */
export function menuCanWrite(view: PermissionView | null, path: string): boolean {
  if (!view) return true;
  const entry = (view.menu ?? []).find((item) => item.path === path);
  if (!entry) return true;
  return entry.can_write === true;
}

/**
 * mechopsRolesOf returns the authoritative centre → role map.
 *
 * 只读包装：`roles` 可能缺席（off 档 / 老后端只给单值 `role`），缺席时返回空表
 * 而不是抛错 —— 调用方应回落到 `role`（`mechopsPrimaryRole`）。
 */
export function mechopsRolesOf(view: PermissionView | null): Record<string, string> {
  return view?.roles ?? {};
}

/** mechopsPrimaryRole returns the convenience single role ("" when mixed). */
export function mechopsPrimaryRole(view: PermissionView | null): string {
  return view?.role ?? '';
}

/** mechopsHasMixedRoles reports whether more than one distinct role is held. */
export function mechopsHasMixedRoles(view: PermissionView | null): boolean {
  return view?.mixed_roles === true;
}

/**
 * mechopsRoleSummary is the one-line "what am I" string for the 403 state.
 *
 * 设计 §4.5 把 role/roles/mixed_roles 的**唯一前端消费点**定在 403 空态：被拒的
 * 人第一件事就是问"那我是什么角色"。所以这里按权威字段拼，混合角色时逐中心列出
 * （`role` 在混合时是空串，单独用它会把答案变成"你没有角色"这种谎话）。
 *
 * 纯函数、不做 i18n（返回的是角色名与中心名，都是服务端标识符）；文案由调用方
 * 用 tr() 包在外面。
 */
export function mechopsRoleSummary(view: PermissionView | null): string {
  const roles = mechopsRolesOf(view);
  const entries = Object.entries(roles).sort(([a], [b]) => a.localeCompare(b));
  if (entries.length > 0) {
    const joined = entries.map(([dom, role]) => `${dom} → ${role}`).join(' · ');
    const mixed = mechopsHasMixedRoles(view) || new Set(entries.map(([, r]) => r)).size > 1;
    return mixed ? `mixed: ${joined}` : joined;
  }
  const primary = mechopsPrimaryRole(view);
  return primary;
}

/** mechopsManualStatusObjAct is the obj:act guarding PATCH /status/manual. */
export const MECHOPS_MANUAL_STATUS_OBJ_ACT = 'mechops:status:manual';
