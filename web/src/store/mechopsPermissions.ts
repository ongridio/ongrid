// mechopsPermissions.ts — session-scoped cache + hook for
// GET /v1/mechops/permissions/me.
//
// 为什么需要这一层：后端一直在 /permissions/me 里算好「谁能读哪个菜单页」
// （can_read 由 casbin + 角色桥接的统一求值结果得出），但 SPA 从未调用它，
// 于是机电运维的 12 个入口对任何登录用户都显示，点进去才被后端 403 打回。
// 这里把它取一次并缓存：
//   - 单飞：同时挂载的多个组件（Sidebar + 资产台账）只发一次请求；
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
 * A null view (loading / failed) answers true: gating a write action on a
 * flaky permission read would lock operators out of a control they can
 * actually use, and the server's 403 is a better refusal than a disabled
 * button that explains nothing.
 */
export function hasObjAct(view: PermissionView | null, objAct: string): boolean {
  if (!view) return true;
  return (view.objs ?? []).includes(objAct);
}

/** mechopsManualStatusObjAct is the obj:act guarding PATCH /status/manual. */
export const MECHOPS_MANUAL_STATUS_OBJ_ACT = 'mechops:status:manual';
