import type { ReactNode } from 'react';
import { Outlet, useInRouterContext, useLocation, useNavigate } from 'react-router-dom';
import { ShieldAlert } from 'lucide-react';
import { Button } from '@/components/ui';
import { useI18n } from '@/i18n/locale';
import type { PermissionView } from '@/api/mechops';
import { useMechopsPermissions, mechopsRoleSummary } from '@/store/mechopsPermissions';

// ---------------------------------------------------------------------------
// T51-14：机电运维 PC 页的**整页** 403 空态
//
// 这一层存在的原因是 S2 交付说明里登记的缺口 #3：菜单裁剪只挡入口，不挡 URL。
// 在那之前，F（或任何角色不足的账号）直连 `/mechops/spare` 会看到：
//
//   页面骨架渲染成功（标题、Tab、筛选器全在）
//   + 六条接口各自 403，变成六条红色报错条
//
// 那不是一个"没有权限"的界面，那是一个**看起来坏了**的界面：用户看到页面结构
// 加一堆报错，会以为平台出故障，而不是"这个账号没有这个权限"。PRD P0-4 的口径
// 同样适用于页面级 —— 无权限就说无权限，不要退化成"没有数据"或"加载失败"。
//
// 三条口径：
//
//  1. **判据只有一个来源**：`/permissions/me` 的 `menu[].can_read`（后端用
//     `Allowed()` 逐个 44 键求值算出来的，与路由守卫同一条判定链）。这里不另建
//     一张"路径 → 键"的映射表 —— 那正是 T-43 消灭掉的漂移源。
//  2. **只按精确路径匹配**。`menu[]` 的 path 就是侧栏的路径；详情页
//     （`/mechops/functional-assets/{id}`）不在菜单里，于是 fail-open —— 它的
//     父列表页已经判过一次，子页面再拿列表的键拦一次会把"能看列表、不能看详情"
//     这种自相矛盾做实。
//  3. **加载中不画骨架**（设计语言禁止占位形状）：视图还没到就先渲染空白，
//     否则会先闪一页内容再被 403 顶掉。请求失败则 fail-open（与 `menuCanRead`
//     同一条理由：权限接口抖一下不该让整个模块消失）。//
// ⚠️ `objs` 不是授权凭据（设计 §4.5 强注）。它是"按中心取并集"，只用来决定
// 按钮显不显示；真正的裁决永远在服务端的 403。本文件的判断也只影响"要不要画
// 这一页"，不构成任何安全边界 —— 它拦不住任何直接调用 API 的请求。
// ---------------------------------------------------------------------------

/** mechopsHomePath 是「返回机电运维」的落点：第一个可读的菜单页，否则首页。 */
export function mechopsHomePath(view: PermissionView | null, exclude?: string): string {
  const items = view?.menu ?? [];
  const first = items.find((item) => item.can_read === true && item.path !== exclude);
  return first?.path ?? '/';
}

/**
 * PageForbidden renders the whole-page refusal: one card, one sentence, one way
 * back. It is deliberately not a banner — a banner leaves the page body looking
 * functional, which is the exact confusion this state exists to remove.
 *
 * 也供页面内部复用（备件页在没有 `spare:list` 时直接画它，而不是发六条必然
 * 403 的请求再画六条报错条）。
 */
export function PageForbidden({
  view,
  path,
  objAct,
}: {
  view: PermissionView | null;
  /** the route that was refused; excluded from the "go back" target */
  path: string;
  /** the obj:act the server would have checked, shown verbatim for support */
  objAct?: string;
}) {
  const { tr } = useI18n();
  const home = mechopsHomePath(view, path);
  const roleSummary = mechopsRoleSummary(view);
  return (
    <div className="flex min-h-0 w-full min-w-0 flex-1 items-center justify-center overflow-y-auto px-6 py-10">
      <div
        role="alert"
        className="w-full max-w-xl space-y-3 rounded-lg border border-zinc-800/60 bg-zinc-900/40 p-6 text-center"
      >
        <ShieldAlert size={28} className="mx-auto text-amber-400" aria-hidden />
        <div className="text-sm text-zinc-200">{tr('没有这个页面的访问权限', 'You do not have access to this page')}</div>
        {/*
          这句必须把「无权限」与「无数据」分开说。两者在界面上的区别只有一个：
          前者是因为"你这个人没有授权"，换个人就能看见；后者是系统里真的没有
          记录，换谁看都是空的。运维在电话里问「是没数据还是我没权限」时，
          这句话就是答案。
        */}
        <div className="text-xs leading-relaxed text-zinc-500">
          {tr(
            '这是权限问题，不是没有数据：当前账号在该中心没有这个页面的读权限（403），换一个有权限的账号就能看到数据。请让管理员在「用户 × 中心」上给你授予对应角色。',
            'This is a permission problem, not missing data: your account has no read grant for this page in that centre (403), so a permitted account would see the data. Ask an administrator to grant you the matching role for that centre.',
          )}
        </div>
        {objAct ? (
          <div className="font-mono text-[11px] text-zinc-600">
            {tr('所需权限', 'Required permission')}: {objAct}
          </div>
        ) : null}
        {/*
          「我的角色」是 role/roles/mixed_roles 三个新字段的**唯一前端消费点**
          （设计 §4.5）。被拒的人第一个问题一定是"那我算什么角色" —— 混合角色
          （A 中心 S + B 中心 F）时逐中心列出，因为此时 `role` 是空串，单用它
          会答成"你没有角色"，那是假话。
        */}
        <div className="text-[11px] text-zinc-500">
          {tr('你的角色', 'Your role')}:{' '}
          {roleSummary ? (
            <span className="font-mono text-zinc-400">{roleSummary}</span>
          ) : (
            <span className="text-zinc-600">
              {tr('没有任何中心的机电运维角色', 'No MechOps role in any centre')}
            </span>
          )}
        </div>
        <div className="flex items-center justify-center gap-2 pt-1">
          <BackLink to={home}>
            {home === '/' ? tr('返回首页', 'Back to home') : tr('返回机电运维', 'Back to MechOps')}
          </BackLink>
          {home !== '/' ? (
            <BackLink to="/" variant="ghost">
              {tr('回到首页', 'Home')}
            </BackLink>
          ) : null}
        </div>
      </div>
    </div>
  );
}

/**
 * BackLink is the 返回入口 of the refusal card.
 *
 * Why the two branches: `useNavigate()` throws outside a `<Router>`（"useNavigate()
 * may be used only in the context of a <Router> component"），而这个组件除了在
 * 应用的路由树里，还会被**页面级**复用（备件页没有 `spare:list` 时直接画它），
 * 页面级单测里没有 Router。带上 Router 才用客户端跳转，否则退化成普通链接 ——
 * 两条路都能真的回到一个能打开的页面，这比"渲染成功但按钮点了报错"重要得多。
 */
function BackLink({ to, variant, children }: { to: string; variant?: 'ghost'; children: ReactNode }) {
  const inRouter = useInRouterContext();
  if (!inRouter) {
    return (
      <a href={to} data-slot="button" data-variant={variant ?? 'primary'} className="og-button">
        {children}
      </a>
    );
  }
  return <RouterBackLink to={to} variant={variant}>{children}</RouterBackLink>;
}

function RouterBackLink({ to, variant, children }: { to: string; variant?: 'ghost'; children: ReactNode }) {
  const navigate = useNavigate();
  return (
    <Button variant={variant} onClick={() => navigate(to)}>
      {children}
    </Button>
  );
}

/**
 * MechopsPageGuard wraps every MechOps PC route (App.tsx) and answers one
 * question before the page mounts: may this caller read this URL at all?
 *
 * It renders `<Outlet/>`, so it is used as a pathless layout route:
 *
 *   <Route element={<MechopsPageGuard/>}>
 *     <Route path="/mechops/orders" element={<Orders/>}/>
 *     ...
 *   </Route>
 */
export function MechopsPageGuard() {
  const location = useLocation();
  const perm = useMechopsPermissions();

  // 视图还没到：**什么都不画**（设计语言禁止占位骨架），而不是先把页面渲染出来
  // 再被 403 顶掉 —— 那会闪一帧"看起来正常"的页面，比空白更容易误导。
  // 只有"确实读失败了"才 fail-open 放行（与 menuCanRead 同一条理由：权限接口
  // 抖一下不该让整个模块消失，服务端的 403 仍是最后一道）。
  if (!perm.view) return perm.error ? <Outlet /> : null;

  // 精确匹配：`/mechops/functional-assets/42` 不命中 `/mechops/functional-assets`。
  const entry = (perm.view.menu ?? []).find((item) => item.path === location.pathname);

  // 没有对应菜单项（详情页 / 后端还没收录的新页）→ 放行，见口径 ②。
  if (!entry) return <Outlet />;
  if (entry.can_read === true) return <Outlet />;
  return <PageForbidden view={perm.view} path={location.pathname} objAct={entry.obj_act} />;
}
