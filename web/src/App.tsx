import { AgentSidePanel } from '@/components/AgentSidePanel';
import { AssistantRoute } from '@/lib/assistantPage';
import { Suspense, lazy, type ReactNode } from 'react';
import { Navigate, Route, Routes, useLocation, useParams } from 'react-router-dom';
import { tr } from '@/i18n/locale';
import { loginDestination } from '@/lib/loginReturn';
import { Layout } from '@/components/Layout';
import { ChatLayout } from '@/components/ChatLayout';
import { useAuth } from '@/store/auth';
// T51-14：机电运维 PC 页的整页 403 空态。这里是**静态**导入而不是 lazy：
// 它只是路由树上的一层判断（一次 menu.find），lazy 会多开一个 Suspense 边界，
// 而每条 mechops 路由都要经过它 —— 省下的几百字节不值得让每条路由多一次挂起。
import { MechopsPageGuard } from '@/pages/mechops/PageGuard';

// Logging out replaces the authenticated layout synchronously. Both entry
// pages must render without waiting for that layout's Suspense boundary.
import LoginPage from '@/pages/Login';
import OIDCCallback from '@/pages/OIDCCallback';

const SignInMethods = lazy(() => import('@/pages/SignInMethods'));
const AdminSSO = lazy(() => import('@/pages/settings/SSO'));
const HomePage = lazy(() => import('@/pages/Home'));
const ChatThreadPage = lazy(() => import('@/pages/ChatThread'));
const EdgesPage = lazy(() => import('@/pages/Edges'));
const EdgeDetailPage = lazy(() => import('@/pages/EdgeDetail'));
const DeviceShellPage = lazy(() => import('@/pages/DeviceShell'));
const DashboardPage = lazy(() => import('@/pages/Dashboard'));
const BigScreenPage = lazy(() => import('@/pages/BigScreen'));
const MonitorPage = lazy(() => import('@/pages/Monitor'));
const LogsPage = lazy(() => import('@/pages/Logs'));
const ApmCapturePage = lazy(() => import('@/pages/ApmCapture'));
const ApmPage = lazy(() => import('@/pages/Apm'));
const TracesPage = lazy(() => import('@/pages/Traces'));
const AgentObservabilityPage = lazy(() => import('@/pages/AgentObservability'));
const KubernetesClusterDetailPage = lazy(() =>
  import('@/pages/Kubernetes').then((m) => ({ default: m.KubernetesClusterDetailPage })),
);
const AlertsPage = lazy(() => import('@/pages/Alerts'));
const AlertRulesPage = lazy(() => import('@/pages/AlertRules'));
const IncidentDetailPage = lazy(() => import('@/pages/IncidentDetail'));
const ReportDetailPage = lazy(() => import('@/pages/ReportDetail'));
const TasksPage = lazy(() => import('@/pages/Tasks'));
const DailyToolsPage = lazy(() => import('@/pages/DailyTools'));
const PacketArtifactDetailPage = lazy(() => import('@/pages/PacketArtifactDetail'));
const PacketCaptureSessionDetailPage = lazy(() => import('@/pages/PacketCaptureSessionDetail'));
const PagesPage = lazy(() => import('@/pages/Pages'));
const PageViewPage = lazy(() => import('@/pages/PageView'));
const SkillsPage = lazy(() => import('@/pages/Skills'));
const ApprovalsPage = lazy(() => import('@/pages/Approvals'));
const ApprovalDetailPage = lazy(() => import('@/pages/ApprovalDetail'));
const SkillRunPage = lazy(() => import('@/pages/SkillRun'));
const AgentsPage = lazy(() => import('@/pages/Agents'));
const McpPage = lazy(() => import('@/pages/Mcp'));
const FlowsPage = lazy(() => import('@/pages/Flows'));
const FlowEditorPage = lazy(() => import('@/pages/FlowEditor'));
const KnowledgePage = lazy(() => import('@/pages/Knowledge'));
const KnowledgeReposPage = lazy(() => import('@/pages/KnowledgeRepos'));
const TopologyPage = lazy(() => import('@/pages/Topology'));
// 机电运维（模块代号 mechops）— 附录 C 的 14 个页面 + 功能体详情，大屏脱离 Layout 全屏。
// 路由与侧栏严格对齐 PRD-001 附录 C（14 条）；附录 C 之外的模块（类型与指标 /
// 数据契约 / 告警规则 / 故障定位 / 台账抽检 / 日志留痕 / 视图模板）没有页面与
// 入口 —— 它们的 REST 端点仍在，但不在 PC 导航里。
const MeChOpsScreenPage = lazy(() => import('@/pages/mechops/Screen'));
const MeChOpsOverviewPage = lazy(() => import('@/pages/mechops/Overview'));
const MeChOpsSitesPage = lazy(() => import('@/pages/mechops/Sites'));
const MeChOpsResourcesPage = lazy(() => import('@/pages/mechops/Resources'));
const MeChOpsCollectPage = lazy(() => import('@/pages/mechops/Collect'));
const MeChOpsAlertsPage = lazy(() => import('@/pages/mechops/Alerts'));
const MeChOpsOrdersPage = lazy(() => import('@/pages/mechops/Orders'));
const MeChOpsInspectionPage = lazy(() => import('@/pages/mechops/Inspection'));
const MeChOpsSparePage = lazy(() => import('@/pages/mechops/Spare'));
const MeChOpsFunctionalAssetsPage = lazy(() => import('@/pages/mechops/FunctionalAssets'));
const MeChOpsFaDetailPage = lazy(() => import('@/pages/mechops/FaDetail'));
// 现场端（H5）— T-24。全屏、无 Layout、无 RequireAuth：凭据是 HttpOnly cookie。
// 现场端（H5，T-24）按页面分别懒加载：App 这一层直接给出扁平路由，
// 不再在 MeChOpsH5Page 里再套一层 <Routes> —— 后代 <Routes> 的绝对路径
// 在 /mechops/h5 基址下匹配不到，浏览器里会整页空白（单测直接挂 H5Gate
// 所以测不出来）。H5Gate 作为布局路由负责换 cookie 并渲染 Outlet。
const MeChOpsH5Gate = lazy(() => import('@/pages/mechops/h5/H5Gate'));
const MeChOpsH5Entry = lazy(() => import('@/pages/mechops/h5/H5Entry'));
const MeChOpsH5DeviceCard = lazy(() => import('@/pages/mechops/h5/H5DeviceCard'));
const MeChOpsH5Report = lazy(() => import('@/pages/mechops/h5/H5Report'));
const MeChOpsH5Inspection = lazy(() => import('@/pages/mechops/h5/H5Inspection'));
const MeChOpsH5Spare = lazy(() => import('@/pages/mechops/h5/H5Spare'));
const MeChOpsH5SpareList = lazy(() =>
  import('@/pages/mechops/h5/H5Spare').then((m) => ({ default: m.H5SpareOrderList })),
);
// T-52：设置（功能开关 / 通知渠道 / 数据保留）。只有 mechops_admin 有入口 —
// 它的读端点自己就挂 mechops:settings:write（settings 域没有读键）。
const MeChOpsSettingsPage = lazy(() => import('@/pages/mechops/Settings'));
const MeChOpsKnowledgePage = lazy(() => import('@/pages/mechops/Knowledge'));
// T-54：知识的完整页（检索 + 条目 CRUD + 审核发布 + 候选队列）替换了 T-45 的
// 最小检索页；引用 URL 仍是 /mechops/knowledge?code=KB-...#anchor。
// 绩效五维与报表同样只有 mechops:performance:list（A/S 专属）—— V/D/F 会
// 走 MechopsPageGuard 的整页 403 空态，这是 PRD P0-3.1/3.2 的界面落点。
const MeChOpsPerformancePage = lazy(() => import('@/pages/mechops/Performance'));
const MeChOpsReportsPage = lazy(() => import('@/pages/mechops/Reports'));
const ClustersPage = lazy(() => import('@/pages/Clusters'));
const ClusterDetailPage = lazy(() =>
  import('@/pages/Clusters').then((m) => ({ default: m.ClusterDetailPage })),
);
const SettingsLayout = lazy(() => import('@/pages/SettingsLayout'));
const SettingsLLM = lazy(() => import('@/pages/settings/LLM'));
// Notifications = one-way alert delivery channels (Slack/Telegram/Larksuite
// /DingTalk/WeCom/Webhook); Channels = two-way IM bots (Slack/Telegram/
// Larksuite/DingTalk). The pages are deliberately paired: sender / receiver
// halves of the same comms surface, kept on adjacent /settings/* paths so
// admin nav stays predictable.
const SettingsNotifications = lazy(() => import('@/pages/settings/Notifications'));
const SettingsChannels = lazy(() => import('@/pages/settings/Channels'));
const SettingsIntegrations = lazy(() => import('@/pages/settings/Integrations'));
const SettingsGeneral = lazy(() => import('@/pages/settings/General'));
const SettingsPreferences = lazy(() => import('@/pages/settings/Preferences'));
const SettingsLabs = lazy(() => import('@/pages/settings/Labs'));
const SettingsAgent = lazy(() => import('@/pages/settings/Agent'));
const SettingsAbout = lazy(() => import('@/pages/settings/About'));
const SettingsExternalAI = lazy(() => import('@/pages/settings/ExternalAI'));
const SettingsSecrets = lazy(() => import('@/pages/settings/Secrets'));
const SettingsHealth = lazy(() => import('@/pages/settings/Health'));
const SettingsUpgrade = lazy(() => import('@/pages/settings/Upgrade'));
// Admin section (top-level "管理" tab) — platform governance pages.
// Lifted out of /settings so adding RBAC editor / audit log doesn't
// keep cluttering the settings rail. /settings now answers "how the
// platform behaves"; /admin answers "who uses it + what did they do".
const AdminLayout = lazy(() => import('@/pages/AdminLayout'));
const AdminUsers = lazy(() => import('@/pages/settings/Users'));
const AdminOrgs = lazy(() => import('@/pages/settings/Orgs'));
const AdminAuditLog = lazy(() => import('@/pages/settings/AuditLog'));
const AdminWebshell = lazy(() => import('@/pages/settings/Webshell'));

function RequireAuth({ children }: { children: ReactNode }) {
  const token = useAuth((s) => s.token);
  const location = useLocation();
  if (!token) {
    return <Navigate to="/login" replace state={{ from: location.pathname + location.search + location.hash }} />;
  }
  return <AssistantRoute.Provider value={location.key}>{children}<AgentSidePanel /></AssistantRoute.Provider>;
}

/**
 * FullScreenLoading 是 Layout 之外的整屏路由（/mechops/screen 与 /mechops/h5）
 * 在懒加载期间的兜底。
 *
 * 为什么必须有：这些路由的 page 组件是 lazy()，而它们**不在** Layout 里，也就
 * 拿不到 Layout.tsx 那层 `<Suspense>`。客户端跳转（侧栏点「一屏统管」、H5 里
 * 点 <Link>）会让路由组件挂起，没有边界时 React 抛 #426 并卸载整棵树 —— 表现
 * 就是"URL 变了但整页白屏，刷新一下又好了"（B5-D1/D2）。
 *
 * 样式刻意用 zinc-950 铺满整屏：这一层没有 Layout 的侧栏，任何留白都会闪出
 * body 底色。
 */
function FullScreenLoading() {
  return (
    <div
      role="status"
      data-testid="fullscreen-loading"
      className="flex min-h-screen items-center justify-center bg-zinc-950 text-sm text-zinc-500"
    >
      {tr('加载中…', 'Loading…')}
    </div>
  );
}

function PublicOnly({ children }: { children: ReactNode }) {
  const token = useAuth((s) => s.token);
  const role = useAuth((s) => s.role);
  const location = useLocation();
  if (token) return <Navigate to={loginDestination(location.state?.from, role)} replace />;
  return <>{children}</>;
}

/**
 * FaRedirectWithId 把 /mechops/fa/:id 转到 /mechops/functional-assets/:id。
 *
 * 为什么需要一个小软组件：`<Navigate to=".../:id">` **不会插值**，字面量的
 * `:id` 会被当成路径段发出去（页面就 404 到列表了）。只有 useParams 才知道
 * 真正的 id。
 */
export function FaRedirectWithId() {
  const { id } = useParams<{ id: string }>();
  return <Navigate to={`/mechops/functional-assets/${encodeURIComponent(id ?? '')}`} replace />;
}

/**
 * FaListRedirect 把旧的 `/mechops/fa` 转到功能体页面，**保留查询串**。
 *
 * 本来这里是一行 `<Navigate to="/mechops/functional-assets" replace />`，而
 * `<Navigate>` 只认 pathname —— `?id=9` 会被整段丢掉：旧书签、旧文档、以及
 * 大屏功能体抽屉里的旧链接点进来只会落到列表页，那个功能体根本没打开
 * （B5-D4）。带 id 就走详情路由，其余查询串（?code= / ?tab= 之类）原样带过去。
 */
export function FaListRedirect() {
  const location = useLocation();
  const params = new URLSearchParams(location.search);
  const id = params.get('id');
  params.delete('id');
  const rest = params.toString();
  const base = id
    ? `/mechops/functional-assets/${encodeURIComponent(id)}`
    : '/mechops/functional-assets';
  return <Navigate to={`${base}${rest ? `?${rest}` : ''}`} replace />;
}

/**
 * MECHOPS_FA_REDIRECTS 是附录 C #4 的两条旧路径重定向（`/mechops/fa` 是功能体
 * 页面上线前的写法，旧书签与旧文档里还有）。
 *
 * 导出成数据而不是把两条 `<Route>` 内联进 JSX：FaRedirect.test.tsx 用**同一份
 * 定义**复刻路由，改错目标地址测试立刻红 —— 测试里再手抄一遍路径就测不出来了。
 *
 * 两条都放在 MechopsPageGuard 组内：守卫按精确路径匹配 menu[]，重定向路由不在
 * menu 里 → fail-open 放行，跳过去后由目标路由自己再判一次（PageGuard 口径 ②）。
 */
export const MECHOPS_FA_REDIRECTS: { path: string; element: ReactNode }[] = [
  { path: '/mechops/fa', element: <FaListRedirect /> },
  { path: '/mechops/fa/:id', element: <FaRedirectWithId /> },
];

export default function App() {
  const location = useLocation();
  return (
    <Routes>
      <Route path="/login/oidc" element={<OIDCCallback />} />
      <Route
        path="/login"
        element={
          <PublicOnly>
            <LoginPage />
          </PublicOnly>
        }
      />
      {/* 机电运维一屏统管（附录 C #2）：全屏、无 Layout（与 /bigscreen 同级）。
          B5-D2：这条路由在 Layout 之外，拿不到 Layout.tsx 的 Suspense；页面组件是
          lazy()，从侧栏客户端跳转过来会挂起 → React #426 白屏。所以自带边界。 */}
      <Route
        path="/mechops/screen"
        element={
          <RequireAuth>
            <Suspense fallback={<FullScreenLoading />}>
              <MeChOpsScreenPage />
            </Suspense>
          </RequireAuth>
        }
      />
      {/* 现场端（H5，T-24）：全屏、无 Layout、**无 RequireAuth**。
          身份来自企微 OAuth 换来的 HttpOnly cookie，SPA 的 localStorage 里没有
          token —— 套 RequireAuth 会直接把它踢到 /login，现场就是打不开。
          两条路由写在一起是因为 /mechops/h5 不带尾斜杠时不会命中 /* 。
          外面这层 Suspense 同 B5-D2：H5Gate 自己也是 lazy()；H5 内部的孙路由由
          H5Gate 内部的 Suspense 兜住（见 H5Gate.tsx）。 */}
      <Route
        path="/mechops/h5"
        element={
          <Suspense fallback={<FullScreenLoading />}>
            <MeChOpsH5Gate />
          </Suspense>
        }
      >
        <Route index element={<MeChOpsH5Entry />} />
        <Route path="devices/:code" element={<MeChOpsH5DeviceCard />} />
        <Route path="devices/:code/report" element={<MeChOpsH5Report />} />
        <Route path="inspection" element={<MeChOpsH5Inspection />} />
        <Route path="spare" element={<MeChOpsH5SpareList />} />
        <Route path="spare/:orderId" element={<MeChOpsH5Spare />} />
      </Route>
      <Route path="/mechops/h5/*" element={<Navigate to="/mechops/h5" replace />} />
      <Route
        element={
          <RequireAuth>
            <Layout />
          </RequireAuth>
        }
      >
        <Route element={<ChatLayout />}>
          <Route path="/" element={<HomePage key={location.key} />} />
          <Route path="/chat/:sessionId" element={<ChatThreadPage />} />
        </Route>
        <Route path="/dashboard" element={<DashboardPage />} />
        <Route path="/bigscreen" element={<BigScreenPage />} />
        <Route path="/account/identities" element={<SignInMethods />} />
        {/* /edges is the legacy route, kept as an alias to /devices for
            backward-compatible bookmarks; the canonical name post-split
            is /devices. */}
        <Route path="/edges" element={<Navigate to="/devices" replace />} />
        <Route path="/edges/:edgeId" element={<EdgeDetailPage />} />
        <Route path="/devices" element={<EdgesPage />} />
        <Route path="/devices/:edgeId" element={<EdgeDetailPage />} />
        {/* WebSSH: deviceId is the Prom-label device_id, not the edge.id.
            See DeviceShell.tsx for the rationale. */}
        <Route path="/devices/:deviceId/shell" element={<DeviceShellPage />} />
        <Route path="/monitor" element={<MonitorPage />} />
        <Route path="/logs" element={<LogsPage />} />
        <Route path="/apm" element={<ApmPage />} />
        <Route path="/apm/capture/:kind/:id" element={<ApmCapturePage />} />
        <Route path="/apm/service" element={<ApmPage />} />
        <Route path="/traces" element={<TracesPage />} />
        <Route path="/agent-observability" element={<AgentObservabilityPage />} />
        <Route path="/traces/:traceId" element={<TracesPage />} />
        <Route path="/kubernetes" element={<Navigate to="/clusters" replace />} />
        <Route path="/kubernetes/:clusterId" element={<KubernetesClusterDetailPage />} />
        <Route path="/alerts" element={<AlertsPage />} />
        <Route path="/alerts/rules" element={<AlertRulesPage />} />
        <Route path="/alerts/incidents/:id" element={<IncidentDetailPage />} />
        {/* 报告 folded into 产物's 报告 tab; schedules became 任务. Old links redirect. */}
        <Route path="/reports" element={<Navigate to="/pages?tab=reports" replace />} />
        <Route path="/reports/schedules" element={<Navigate to="/tasks" replace />} />
        <Route path="/reports/:id" element={<ReportDetailPage key={location.pathname} />} />
        <Route path="/tasks" element={<TasksPage />} />
        <Route path="/tasks/:id" element={<TasksPage />} />
        <Route path="/tools" element={<DailyToolsPage />} />
        <Route path="/packet-captures" element={<Navigate to="/pages?tab=packets" replace />} />
        <Route path="/artifacts/packets/:artifactID" element={<PacketArtifactDetailPage />} />
        <Route path="/artifacts/packet-sessions/:sessionID" element={<PacketCaptureSessionDetailPage />} />
        <Route path="/pages" element={<PagesPage />} />
        <Route path="/pages/:id" element={<PagesPage />} />
        <Route path="/skills" element={<SkillsPage />} />
        <Route path="/approvals" element={<ApprovalsPage />} />
        <Route path="/approvals/:id" element={<ApprovalDetailPage key={location.pathname} />} />
        <Route path="/skills/:key" element={<SkillRunPage />} />
        <Route path="/agents" element={<AgentsPage />} />
        <Route path="/mcp" element={<McpPage />} />
        <Route path="/workflows" element={<FlowsPage />} />
        <Route path="/workflows/:id" element={<FlowEditorPage />} />
        <Route path="/knowledge" element={<KnowledgePage />} />
        <Route path="/knowledge/repos" element={<KnowledgeReposPage />} />
        <Route path="/clusters" element={<ClustersPage />} />
        <Route path="/clusters/:clusterId" element={<ClusterDetailPage />} />
        <Route path="/topology" element={<TopologyPage />} />
        <Route path="/mechops" element={<Navigate to="/mechops/overview" replace />} />
        {/* T51-14：机电运维 PC 页统一挂一层整页 403 守卫（pathless layout route）。
            判据是 /permissions/me 的 menu[].can_read —— 与侧栏、与后端路由守卫同一条
            判定链，所以「入口可见 == 页面打得开」在直连 URL 时也成立。
            不含：/mechops/screen（全屏、独立路由）、/mechops/h5（现场端，cookie 鉴权）。 */}
        <Route element={<MechopsPageGuard />}>
          <Route path="/mechops/overview" element={<MeChOpsOverviewPage />} />
          <Route path="/mechops/resources" element={<MeChOpsResourcesPage />} />
          <Route path="/mechops/sites" element={<MeChOpsSitesPage />} />
          <Route path="/mechops/collect" element={<MeChOpsCollectPage />} />
          <Route path="/mechops/alerts" element={<MeChOpsAlertsPage />} />
          <Route path="/mechops/orders" element={<MeChOpsOrdersPage />} />
          {/* 巡检紧挨工单：工单是"坏了之后"，巡检是"没坏之前"。 */}
          <Route path="/mechops/inspection" element={<MeChOpsInspectionPage />} />
          {/* 备件与库存紧挨巡检：巡检与工单都在消耗备件，这一页是「消耗的是什么、
             还剩多少」的落点。库存只能通过三条路径变（领用/补货/盘点），
             所以三个 Tab 就是这三条路径的入口。 */}
          <Route path="/mechops/spare" element={<MeChOpsSparePage />} />
          {/* 功能体：列表 → 详情（四个建模步骤都在详情页）。
              详情页不在 menu[] 里，守卫按精确路径匹配会放行它 —— 父列表页
              已经判过一次（见 PageGuard 的口径 ②）。 */}
          <Route path="/mechops/functional-assets" element={<MeChOpsFunctionalAssetsPage />} />
          <Route path="/mechops/functional-assets/:id" element={<MeChOpsFaDetailPage />} />
          {/* 附录 C #4：`/mechops/fa` 与 `/mechops/fa/:id` 是旧路径，重定向到
              功能体。定义在 MECHOPS_FA_REDIRECTS 里（测试共用同一份）。 */}
          {MECHOPS_FA_REDIRECTS.map((r) => (
            <Route key={r.path} path={r.path} element={r.element} />
          ))}
          {/* T-52：设置。它**在** menu[] 里（key=settings），所以整页守卫对
              非 admin 会画 403 空态，而不是"页面正常 + 一堆红报错"。 */}
          <Route path="/mechops/settings" element={<MeChOpsSettingsPage />} />
          {/* T-45：知识（检索 + 引用 + 拒答态），T-54 已整体替换为完整页。
              引用 URL 是 /mechops/knowledge?code=KB-...#anchor，所以这条路由
              同时承担"详情"—— 没有它，点引用只会跳到空页面，而 FR-602 的
              验收原文就是"引用可点击"。 */}
          <Route path="/mechops/knowledge" element={<MeChOpsKnowledgePage />} />
          {/* T-54：绩效五维（FR-704）与报表（FR-705）。两条都在 menu[] 里
              （key=performance / reports），所以 V 直连 URL 会被整页守卫画成
              403 空态，而不是"页面正常渲染 + 十三条红报错"（PRD P0-3.1/3.2）。 */}
          <Route path="/mechops/performance" element={<MeChOpsPerformancePage />} />
          <Route path="/mechops/reports" element={<MeChOpsReportsPage />} />
        </Route>
        {/* Old per-entity routes — folded into /topology with a type
            chip. Redirect (without query string) so bookmarks open the
            unified page; the operator picks the type chip themselves. */}
        <Route path="/services" element={<Navigate to="/topology" replace />} />
        <Route path="/apps" element={<Navigate to="/topology" replace />} />
        <Route path="/racks" element={<Navigate to="/topology" replace />} />
        {/* WebSSH 会话审计住在设备侧 — 不在 /admin（管理）里，因为
            它和具体设备紧耦合。AdminLayout 不再列这个 tab。 */}
        <Route path="/edges/shell-sessions" element={<AdminWebshell />} />
        <Route path="/admin/webshell" element={<Navigate to="/edges/shell-sessions" replace />} />
        <Route path="/webshell/sessions" element={<Navigate to="/edges/shell-sessions" replace />} />
        <Route path="/settings/webshell" element={<Navigate to="/edges/shell-sessions" replace />} />
        <Route path="/settings/users" element={<Navigate to="/admin/users" replace />} />
        <Route path="/settings/orgs" element={<Navigate to="/admin/orgs" replace />} />
        {/* 2026-05-30 naming sweep: the alert-delivery page is now
            "Notifications" (one-way), the IM-bot page is now "Channels"
            (two-way). URL ↔ label is uniform across nav + page title.
            Old paths (/communications, /bots, /communication) redirect
            here so any bookmark or deep-link survives. */}
        <Route path="/settings/communication" element={<Navigate to="/settings/notifications" replace />} />
        <Route path="/settings/communications" element={<Navigate to="/settings/notifications" replace />} />
        <Route path="/settings/bots" element={<Navigate to="/settings/channels" replace />} />
        <Route path="/settings/im-apps" element={<Navigate to="/settings/channels" replace />} />
        <Route path="/settings/advanced" element={<Navigate to="/settings/integrations" replace />} />
        <Route path="/settings/monitor" element={<Navigate to="/settings/integrations" replace />} />
        <Route path="/settings" element={<SettingsLayout />}>
          <Route index element={<Navigate to="health" replace />} />
          <Route path="llm" element={<SettingsLLM />} />
          <Route path="secrets" element={<SettingsSecrets />} />
<Route path="external-ai" element={<SettingsExternalAI />} />
          <Route path="notifications" element={<SettingsNotifications />} />
          <Route path="channels" element={<SettingsChannels />} />
          <Route path="integrations" element={<SettingsIntegrations />} />
          <Route path="general" element={<SettingsGeneral />} />
          <Route path="health" element={<SettingsHealth />} />
          <Route path="upgrade" element={<SettingsUpgrade />} />
          {/* /settings/marketplace retired (2026-05-19). Install surface
              is currently hidden from visible nav (no AIOps skill
              ecosystem yet); reachable via /skills?tab=install URL only.
              Redirect kept for any operator-bookmarked old URL. */}
          <Route path="marketplace" element={<Navigate to="/skills?tab=install" replace />} />
          <Route path="agent" element={<SettingsAgent />} />
          <Route path="labs" element={<SettingsLabs />} />
          <Route path="preferences" element={<SettingsPreferences />} />
          <Route path="about" element={<SettingsAbout />} />
        </Route>
        <Route path="/admin" element={<AdminLayout />}>
          <Route index element={<Navigate to="users" replace />} />
          <Route path="users" element={<AdminUsers />} />
          <Route path="orgs" element={<AdminOrgs />} />
          <Route path="sso" element={<AdminSSO />} />
          <Route path="audit" element={<AdminAuditLog />} />
        </Route>
        {/* Audit log lives under the Admin (Users & Orgs) section — it's
            platform governance ("who did what"), grouped with users/orgs,
            not in the always-visible sidebar footer. Old /audit links
            redirect so bookmarks keep working. */}
        <Route path="/audit" element={<Navigate to="/admin/audit" replace />} />
      </Route>
      {/* Full-screen artifact viewer — opened in a NEW TAB from 产物's 打开 button.
          Authed (token in localStorage, shared across tabs) but deliberately
          OUTSIDE the Layout group so the hosted page fills the whole tab with no
          sidebar/chrome. Clean URL (/pages/<id>/view) instead of a blob: URL. */}
      <Route
        path="/pages/:id/view"
        element={
          <RequireAuth>
            <PageViewPage />
          </RequireAuth>
        }
      />
      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  );
}
