import { AgentSidePanel } from '@/components/AgentSidePanel';
import { AssistantRoute } from '@/lib/assistantPage';
import { lazy, type ReactNode } from 'react';
import { Navigate, Route, Routes, useLocation } from 'react-router-dom';
import { loginDestination } from '@/lib/loginReturn';
import { Layout } from '@/components/Layout';
import { ChatLayout } from '@/components/ChatLayout';
import { useAuth } from '@/store/auth';
import { cmdbRoutes } from '@/cmdb';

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

function PublicOnly({ children }: { children: ReactNode }) {
  const token = useAuth((s) => s.token);
  const role = useAuth((s) => s.role);
  const location = useLocation();
  if (token) return <Navigate to={loginDestination(location.state?.from, role)} replace />;
  return <>{children}</>;
}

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
        {/* CMDB mounts from its own module: `cmdbRoutes` carries the paths, the
            pages and their suspense boundary, so this table never grows a line
            per CMDB page. See web/src/cmdb/routes.tsx. */}
        {cmdbRoutes.map((route) => (
          <Route key={route.path} path={route.path} element={route.element} />
        ))}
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
