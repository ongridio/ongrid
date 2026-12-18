import { Label } from '@/components/ui';
import { Hint } from '@/components/ui/Tooltip';
import { DropdownMenu, DropdownMenuTrigger, DropdownMenuContent, DropdownMenuItem } from '@/components/ui/DropdownMenu';
import { Popover, PopoverTrigger, PopoverContent } from '@/components/ui/Popover';
import { Checkbox } from '@/components/ui/Checkbox';
import { useEffect, useState } from 'react';
import { NavLink, Link, useLocation, useNavigate } from 'react-router-dom';
import {
  Bell,
  Search,
  PanelLeftClose,
  PanelLeftOpen,
  Home,
  HardDrive,
  LayoutDashboard,
  AppWindow,
  Bot,
  LogOut,
  KeyRound,
  Settings,
  UsersRound,
  ChartLine,
  Boxes,
  FileText,
  CalendarClock,
  Waypoints,
  Route,
  MapPin,
  Siren,
  Wrench,
  Hammer,
  BookOpen,
  GitBranch,
  ChevronRight,
  Share2,
  Plug,
  Layers3,
  Network,
  PinOff,
  Settings2,
  ClipboardCheck,
  Component,
  Warehouse,
  Gauge,
  FileBarChart,
} from 'lucide-react';
import { Avatar } from './Avatar';
import { OngridLogo } from './OngridLogo';
import { SessionRevealRegion } from './SessionRevealRegion';
import { Button } from './ui';
import { useI18n } from '@/i18n/locale';
import { useThemeMode } from '@/store/mode';
import { Sun, Moon, Monitor, Languages, Presentation } from 'lucide-react';
import { cn } from '@/lib/cn';
import type { IconType } from '@/lib/icon';
import { useAuth } from '@/store/auth';
import { useUi } from '@/store/ui';
import { useIncidentBadge } from '@/store/incidentBadge';
import { useMe, usePermissions } from '@/store/me';
import { menuCanRead, useMechopsPermissions } from '@/store/mechopsPermissions';
import { listSettings } from '@/api/settings';
import { request } from '@/api/client';

type SidebarSectionItem = {
  key: string;
  to: string;
  icon: IconType;
  iconSize?: number;
  label: string;
  exact?: boolean;
  exactQuery?: boolean;
  badge?: number;
};

export function Sidebar() {
  const { sidebarCollapsed, toggleSidebar } = useUi();
  const setPaletteOpen = useUi((s) => s.setPaletteOpen);
  const { email, role, logout } = useAuth();
  const { tr, toggleLocale, locale } = useI18n();
  // Prefer display_name when present — Bootstrap 时设的"admin"或后续
  // /v1/users/{id} 改的，比 email 在 sidebar / user menu 里更友好。
  const { me } = useMe();
  const { isAdmin } = usePermissions();
  // /permissions/me 是后端算好的「谁能读哪个机电运维页面」。取一次并缓存
  // 在 store 里（Sidebar 与设备台账共用一次请求）；请求还没回来或失败时
  // 一律 fail-open —— 见 store/mechopsPermissions.ts 里 fail-open 的口径。
  const { view: mechopsView } = useMechopsPermissions();
  const displayName = (me?.display_name?.trim() || email) ?? tr('Ongrid 用户', 'Ongrid user');
  const navigate = useNavigate();
  const location = useLocation();
  const [narrow, setNarrow] = useState(() => window.matchMedia?.('(max-width: 767px)').matches ?? false);
  const [mobileExpanded, setMobileExpanded] = useState(false);
  useEffect(() => {
    const media = window.matchMedia?.('(max-width: 767px)');
    if (!media) return;
    const update = () => { setNarrow(media.matches); setMobileExpanded(false); };
    media.addEventListener('change', update);
    return () => media.removeEventListener('change', update);
  }, []);
  useEffect(() => { setMobileExpanded(false); }, [location.pathname]);
  const toggleNavigation = () => narrow ? setMobileExpanded(value => !value) : toggleSidebar();

  // Unack'd incident count drives the red pill on 告警 items + a dot on
  // the collapsed icon-rail. Polled by useIncidentBadge in Layout.
  const incidentOpen = useIncidentBadge((s) => s.openCount);
	const [upgradeHiddenResources, setUpgradeHiddenResources] = useState<string[]>([]);
	useEffect(() => {
		if (localStorage.getItem('sidebar.infrastructure.upgrade.v0_10')) return;
		void listSettings('ui')
			.then((out) => {
				const row = out.items.find((item) => item.key === 'infrastructure_menu_upgrade_v0_10');
				if (!row) return;
				try { const parsed = JSON.parse(row.value) as { hidden?: string[] }; setUpgradeHiddenResources(parsed.hidden ?? []); } catch { /* ignore malformed upgrade seed */ }
			})
			.catch(() => {
				// This upgrade seed is optional. Keep the default navigation when it is unavailable.
			});
	}, []);
  // Version + upgrade check moved to Settings → About / Upgrade (the brand mark
  // stays clean), so the sidebar no longer fetches version here.

  const [userMenuOpen, setUserMenuOpen] = useState(false);

  const handleLogout = async () => {
    setUserMenuOpen(false);
    const session = useAuth.getState().loginKey;
    try {
      await request('POST', '/auth/logout', {}, { signal: AbortSignal.timeout(5000) });
    } catch {
      // Local sign-out must still work offline.
    }
    if (useAuth.getState().loginKey !== session) return;
    logout();
    navigate('/login');
  };

  const { preference: themePref, resolved: themeMode, cycle: cycleTheme } = useThemeMode();
  const themeLabel =
    themePref === 'system'
      ? tr('跟随系统', 'System')
      : themePref === 'dark'
        ? tr('深色', 'Dark')
        : tr('浅色', 'Light');
  const ThemeIcon =
    themePref === 'system' ? Monitor : themeMode === 'dark' ? Moon : Sun;

  const renderUserMenuPanel = (variant: 'expanded' | 'collapsed') => (
    <DropdownMenuContent side={variant === 'expanded' ? 'bottom' : 'right'} className="w-56">
      <div className="px-3 py-2">
        <div className="truncate text-[13px] font-semibold text-zinc-100">
          {displayName}
        </div>
        {/* Show login email as secondary line when display_name is set
            (otherwise it'd duplicate the row above). */}
        {me?.display_name && email && (
          <div className="mt-0.5 truncate text-[11px] text-zinc-500">{email}</div>
        )}
        <div className="mt-0.5 text-[11px] text-zinc-500">
          {role || 'user'}
        </div>
      </div>
      <div className="my-1 h-px bg-zinc-800" />
      <DropdownMenuItem
        onClick={() => { setUserMenuOpen(false); navigate('/account/identities'); }}
        className="flex w-full items-center gap-2 rounded-md px-3 py-1.5 text-[13px] text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
      >
        <KeyRound size={14} />
        <span>{tr('登录方式', 'Sign-in methods')}</span>
      </DropdownMenuItem>
      {/* Language toggle — zh-CN ↔ en-US. tr() updates everywhere
          immediately because components subscribe via useI18n(). */}
      <DropdownMenuItem



        onClick={toggleLocale}
        className="flex w-full items-center justify-between gap-2 rounded-md px-3 py-1.5 text-[13px] text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
      >
        <span className="flex items-center gap-2">
          <Languages size={14} />
          <span>{tr('语言', 'Language')}</span>
        </span>
        <span className="text-[11px] text-zinc-500">
          {locale === 'zh-CN' ? '中 / EN' : 'EN / 中'}
        </span>
      </DropdownMenuItem>
      {/* Theme — cycle through system / light / dark */}
      <DropdownMenuItem


        onClick={cycleTheme}
        className="flex w-full items-center justify-between gap-2 rounded-md px-3 py-1.5 text-[13px] text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
      >
        <span className="flex items-center gap-2">
          <ThemeIcon size={14} />
          <span>{tr('主题', 'Theme')}</span>
        </span>
        <span className="text-[11px] text-zinc-500">{themeLabel}</span>
      </DropdownMenuItem>
      <div className="my-1 h-px bg-zinc-800" />
      <DropdownMenuItem


        onClick={handleLogout}
        className="flex w-full items-center gap-2 rounded-md px-3 py-1.5 text-[13px] text-zinc-300 hover:bg-zinc-800 hover:text-red-400"
      >
        <LogOut size={14} />
        <span>{tr('退出登录', 'Log out')}</span>
      </DropdownMenuItem>
    </DropdownMenuContent>
  );

  if (narrow ? !mobileExpanded : sidebarCollapsed) {
    return (
      <aside className="flex h-full min-h-0 w-14 shrink-0 flex-col items-center gap-2 overflow-hidden border-r border-zinc-800/60 bg-zinc-900 py-3">
        <SessionRevealRegion>
        {/* Brand mark + expand toggle: logo doubles as the expand
            affordance — saves a row in the narrow column. */}
        <Hint content={tr('Ongrid · 点击展开', 'Ongrid · click to expand')}><Button variant="subtle" size="sm"
          type="button"
          onClick={toggleNavigation}
          aria-label={tr('展开侧边栏', 'Expand sidebar')}

          className="p-1"
        >
          <OngridLogo size={34} />
        </Button></Hint>
        </SessionRevealRegion>
        <Button variant="subtle" size="sm"
          type="button"
          onClick={toggleNavigation}
          aria-label={tr('展开侧边栏', 'Expand sidebar')}
          className="p-2"
        >
          <PanelLeftOpen size={16} />
        </Button>
        <Link
          to="/"
          aria-label={tr('首页', 'Home')}
          className="rounded-lg p-2 text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
        >
          <Home size={16} />
        </Link>
        <Link
          to="/dashboard"
          aria-label={tr('仪表盘', 'Dashboard')}
          className="rounded-lg p-2 text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
        >
          <LayoutDashboard size={16} />
        </Link>
        <Link
          to="/monitor"
          aria-label={tr('监控', 'Monitor')}
          className="rounded-lg p-2 text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
        >
          <ChartLine size={16} />
        </Link>
        <Hint content={incidentOpen > 0 ? tr(`${incidentOpen} 个未确认告警`, `${incidentOpen} open alert(s)`) : tr('告警', 'Alerts')}><Link
          to="/alerts"
          aria-label={incidentOpen > 0 ? tr(`告警（${incidentOpen} 未确认）`, `Alerts (${incidentOpen} open)`) : tr('告警', 'Alerts')}

          className="relative rounded-lg p-2 text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
        >
          <Siren size={16} />
          {incidentOpen > 0 && (
            <span
              className="absolute right-1 top-1 inline-flex h-2 w-2 rounded-full bg-red-500 ring-2 ring-zinc-950"
              aria-hidden
            />
          )}
        </Link></Hint>
        <Link
          to="/devices"
          aria-label={tr('设备', 'Devices')}
          className="rounded-lg p-2 text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
        >
          <HardDrive size={16} />
        </Link>
        <Link
          to="/clusters"
          aria-label={tr('集群', 'Clusters')}
          className="rounded-lg p-2 text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
        >
          <Layers3 size={16} />
        </Link>
        <Link
          to="/skills"
          aria-label={tr('技能', 'Skills')}
          className="rounded-lg p-2 text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
        >
          <Wrench size={16} />
        </Link>
        <div className="mt-auto flex flex-col items-center gap-2">
          {isAdmin && (
            <Link
              to="/settings/health"
              aria-label={tr('设置', 'Settings')}
              className="rounded-lg p-2 text-zinc-300 hover:bg-zinc-800 hover:text-zinc-100"
            >
              <Settings size={16} />
            </Link>
          )}
          <DropdownMenu open={userMenuOpen} onOpenChange={setUserMenuOpen}>
            <DropdownMenuTrigger aria-label={tr('用户菜单', 'User menu')}
              aria-haspopup="menu"
              aria-expanded={userMenuOpen}
              className="rounded-full ring-1 ring-transparent transition hover:ring-zinc-700 focus:outline-none focus:ring-zinc-600"
            >
              <Avatar email={email} size={28} />
            </DropdownMenuTrigger>
            {renderUserMenuPanel('collapsed')}
          </DropdownMenu>
        </div>
      </aside>
    );
  }

  // 机电运维的入口按 /permissions/me 的 menu[].can_read 过滤：只显示可读项；
  // 一项都读不了时连分组标题一起隐藏。这一层只是入口过滤 —— 后端每个端点
  // 都有自己的 mechops:*:* 守卫，藏起来是为了不让用户点了必然 403。
  //
  // 条目**严格等于 PRD-001 附录 C 的 14 个页面**（顺序、名称、路由一一对齐）：
  //   1 总览 / 2 一屏统管 / 3 设备台账 / 4 功能体 / 5 点位 / 6 采集 /
  //   7 告警与症状 / 8 工单 / 9 巡检 / 10 备件与库存 / 11 知识 / 12 绩效 /
  //   13 报表 / 14 设置。
  // 附录 C 之外的模块（类型与指标 / 数据契约 / 告警规则 / 故障定位 / 台账抽检 /
  // 日志留痕 / 视图模板）**不再有页面与入口** —— 它们的 REST 端点仍在，但不占
  // 侧栏位置。加条目前先问一句：附录 C 里有它吗？
  const mechopsItems: SidebarSectionItem[] = [
    // #1 总览 — 入口键 mechops:status:list（页面读 /status/overview）。
    { key: 'mechops-overview', to: '/mechops/overview', icon: LayoutDashboard, label: tr('总览', 'Overview') },
    // #2 一屏统管 — 全屏页（/mechops/screen 独立路由），门禁 mechops:screen:view。
    { key: 'mechops-screen', to: '/mechops/screen', icon: Presentation, label: tr('一屏统管', 'One-screen') },
    // #3 设备台账 — 一台台设备；#4 功能体是「这些设备组成了什么服务」。
    { key: 'mechops-resources', to: '/mechops/resources', icon: HardDrive, label: tr('设备台账', 'Device ledger') },
    { key: 'mechops-functional-assets', to: '/mechops/functional-assets', icon: Component, label: tr('功能体', 'Functional assets') },
    // #5 点位 — 设备台账的挂载点（点位 → 设备）。
    { key: 'mechops-sites', to: '/mechops/sites', icon: MapPin, label: tr('点位', 'Sites') },
    // #6 采集 — 模板 → 目标 → 代际下发。
    { key: 'mechops-collect', to: '/mechops/collect', icon: Waypoints, label: tr('采集', 'Collection') },
    // #7 告警与症状 — 一页承载告警处置与症状（根因 Top-N 在页内）。
    { key: 'mechops-alerts', to: '/mechops/alerts', icon: Siren, label: tr('告警与症状', 'Alerts & symptoms') },
    // #8 工单 — 「坏了之后」；#9 巡检是「没坏之前」。菜单可读性由
    // mechops:inspection:list 决定（该页的读取端点用的就是它），建计划的按钮
    // 另由 **mechops:inspection:plan** 控制（T51-07 拆键；F 只有执行用的
    // inspection:write，没有 plan）—— 入口可见与能写是两件事。
    { key: 'mechops-orders', to: '/mechops/orders', icon: Hammer, label: tr('工单', 'Work orders') },
    { key: 'mechops-inspection', to: '/mechops/inspection', icon: ClipboardCheck, label: tr('巡检', 'Inspection') },
    // #10 备件与库存 — 巡检/工单在消耗备件，这一页回答「消耗的是什么、还剩多少」。
    // 入口可见由 **mechops:spare:list** 决定（T51-07 把 18 条备件读路由从借用的
    // resources:list 换成这个自有键），写动作另由 stock:write 控制。
    { key: 'mechops-spare', to: '/mechops/spare', icon: Warehouse, label: tr('备件与库存', 'Spare & inventory') },
    // #11 知识 — 入口由 **mechops:knowledge:list** 决定（五角色全给），所以
    // D/S/V 直接可见；A 额外看得到写按钮（页内按 knowledge:write 隐藏）。
    // F 虽然也持该键，但被侧栏白名单裁掉（现场端在手机上，"F 只留三件事"是
    // 既有裁定），他仍能直连这个 URL。
    { key: 'mechops-knowledge', to: '/mechops/knowledge', icon: BookOpen, label: tr('知识', 'Knowledge') },
    // #12 绩效 与 #13 报表 — 两条入口的可见性都由 **mechops:performance:list**
    // 决定 —— 与 13 条绩效/报表路由的守卫同键（键面冻结 45，没有
    // performance:write；这个键事实上是 A/S 专属，D/V/F 都没有）。所以「入口
    // 可见 == 页面打得开」在两条上都成立，而 V 看不到入口、直连 URL 也会被
    // 整页守卫判成 403（PRD P0-3.1/3.2：V 不能看绩效）。
    { key: 'mechops-performance', to: '/mechops/performance', icon: Gauge, label: tr('绩效', 'Performance') },
    { key: 'mechops-reports', to: '/mechops/reports', icon: FileBarChart, label: tr('报表', 'Reports') },
    // #14 设置（功能开关 / 通知渠道 / 数据保留）。
    //
    // 入口可见由 **mechops:settings:write** 决定 —— settings 域没有读键（T-51
    // 把键面冻结在 45），这一页的读端点本身也挂在这个键上，所以"入口可见 ==
    // 页面打得开"仍然成立。只有 mechops_admin 持有它，因此这一项对 D/S/V/F
    // 恒不可见（menuCanRead → can_read=false）。
    { key: 'mechops-settings', to: '/mechops/settings', icon: Settings2, label: tr('设置', 'Settings') },
  ].filter((item) => menuCanRead(mechopsView, item.to));

  return (
    <aside className="flex h-full min-h-0 w-[232px] shrink-0 flex-col overflow-hidden border-r border-zinc-800/60 bg-zinc-900">
      {/* Brand row — keeps the product identity visible while the user
          row below still owns the avatar + menu. Clicking the wordmark
          goes home. */}
      <SessionRevealRegion className="flex items-center gap-1.5 border-b border-zinc-800/60 px-3 py-3">
        <Link
          to="/"
          aria-label={tr('Ongrid 首页', 'Ongrid home')}
          className="flex min-w-0 items-center gap-1.5 rounded-lg px-1 py-1 -ml-1 hover:bg-zinc-800/40"
        >
          <OngridLogo size={32} className="-mr-0.5 shrink-0" />
          <span className="text-[16px] font-semibold tracking-tight text-zinc-100">Ongrid</span>
          {/* Version moved to Settings → About (the brand mark stays clean). */}
        </Link>
        {/* Version + upgrade CTA moved to Settings → About / Upgrade — the brand
            mark stays clean. */}
      </SessionRevealRegion>

      {/* user / collapse / bell */}
      <DropdownMenu open={userMenuOpen} onOpenChange={setUserMenuOpen}>
      <div className="relative flex items-center gap-2 px-3 py-3">
        <DropdownMenuTrigger aria-label={tr('用户菜单', 'User menu')}
          aria-haspopup="menu"
          aria-expanded={userMenuOpen}
          className="flex min-w-0 flex-1 items-center gap-2 rounded-lg p-1 text-left transition hover:bg-zinc-800/60 focus:outline-none focus:ring-1 focus:ring-zinc-700"
        >
          <Avatar email={email} size={28} />
          <div className="min-w-0 flex-1">
            <div className="truncate text-[13px] font-medium text-zinc-100">
              {displayName}
            </div>
            <div className="truncate text-[11px] text-zinc-500">{tr('AIOps 工作台', 'AIOps Workbench')}</div>
          </div>
        </DropdownMenuTrigger>
        <Button variant="subtle" size="sm"
          type="button"
          onClick={toggleNavigation}
          aria-label={tr('折叠侧边栏', 'Collapse sidebar')}
          className="p-1.5"
        >
          <PanelLeftClose size={15} />
        </Button>
        <Button variant="subtle" size="sm"
          type="button"
          aria-label={tr('通知', 'Notifications')}
          className="p-1.5"
        >
          <Bell size={15} />
        </Button>
        {renderUserMenuPanel('expanded')}
      </div>
      </DropdownMenu>

      {/* search — opens the command palette (⌘P). The visual is still
          a search-input lookalike so users get the affordance, but the
          actual UI lives in CommandPalette so we don't have to ship
          two search code paths. */}
      <div className="px-3 pb-2">
        <button
          type="button"
          onClick={() => setPaletteOpen(true)}
          aria-label={tr('打开命令面板', 'Open command palette')}
          className="flex w-full items-center gap-2 rounded-md border border-zinc-800/60 bg-zinc-950/40 px-2.5 py-1.5 text-left text-[12px] text-zinc-500 hover:border-zinc-700 hover:bg-zinc-900 hover:text-zinc-300"
        >
          <Search size={13} className="text-zinc-500" />
          <span className="flex-1 truncate">{tr('搜索路由 / 会话', 'Search routes / sessions')}</span>
          <kbd className="rounded bg-zinc-800 px-1 py-0.5 text-[10px] text-zinc-500">⌘P</kbd>
        </button>
      </div>

      <nav className="flex-1 overflow-y-auto px-2 pb-3">
        {/* L1 顶级入口 — 不缩进，直接可点 */}
        <div className="mt-1 space-y-0.5">
          <SidebarNavItem to="/bigscreen" icon={Presentation} label={tr('监控大屏', 'Big screen')} level={1} />
          <SidebarNavItem to="/" icon={Home} label={tr('首页', 'Home')} exact level={1} />
          <SidebarNavItem to="/dashboard" icon={LayoutDashboard} label={tr('仪表盘', 'Dashboard')} level={1} />
        </div>

        {/* 机电运维 / 高速公路机电统一监控（mechops）— 业务模块一级入口，
            与 Agent / 知识库等并列；大屏走 /mechops/screen 独立全屏路由。
            入口已按调用者的菜单可见性过滤（mechopsItems 上方），一项都读不
            到就整组不渲染，连标题也不留。 */}
        {mechopsItems.length > 0 ? (
          <CollapsibleSection
            storageKey="mechops"
            title={tr('机电运维', 'MechOps')}
            defaultOpen
            items={mechopsItems}
          />
        ) : null}

        {/* AIOps 是主舞台 — Agent (运行) 与 知识库 / 代码仓库 (素材) 顶级并列，
            观测数据放在下方做数据源。 */}
        <CollapsibleSection
          storageKey="agent"
          title="Agent"
          defaultOpen
          initialHiddenKeys={upgradeHiddenResources}
          items={[
            { key: 'assistants', to: '/agents', icon: Bot, label: tr('助理', 'Assistants') },
            { key: 'workflows', to: '/workflows', icon: Route, label: tr('工作流', 'Workflows') },
            { key: 'skills', to: '/skills', icon: Wrench, label: tr('技能', 'Skills') },
            { key: 'mcp', to: '/mcp', icon: Plug, label: 'MCP' },
          ]}
        />

        <CollapsibleSection
          storageKey="knowledge"
          title={tr('知识库', 'Knowledge')}
          defaultOpen
          items={[
            { key: 'knowledge', to: '/knowledge', icon: BookOpen, label: tr('知识库', 'Knowledge') },
            { key: 'repos', to: '/knowledge/repos', icon: GitBranch, label: tr('代码仓库', 'Repos') },
          ]}
        />

        <CollapsibleSection
          storageKey="resources"
          title={tr('基础设施', 'Infrastructure')}
          defaultOpen
          items={[
            { key: 'devices', to: '/devices', icon: HardDrive, label: tr('设备', 'Devices'), exactQuery: true },
            { key: 'clusters', to: '/clusters', icon: Layers3, label: tr('集群', 'Clusters') },
            { key: 'network-devices', to: '/devices?roles=network', icon: Network, label: tr('网络设备', 'Network devices') },
            { key: 'topology', to: '/topology', icon: Share2, label: tr('拓扑', 'Topology') },
          ]}
        />

        <CollapsibleSection
          storageKey="observability"
          title={tr('监控告警', 'Observability')}
          defaultOpen={false}
          items={[
            { key: 'monitor', to: '/monitor', icon: ChartLine, label: tr('监控', 'Monitor') },
            { key: 'apm', to: '/apm', icon: Boxes, label: tr('服务', 'Services') },
            { key: 'logs', to: '/logs', icon: FileText, label: tr('日志', 'Logs') },
            { key: 'traces', to: '/traces', icon: Waypoints, label: tr('链路', 'Traces') },
            { key: 'alerts', to: '/alerts', icon: Siren, label: tr('告警', 'Alerts'), badge: incidentOpen },
          ]}
        />

        <CollapsibleSection
          storageKey="operations"
          title={tr('日常', 'Daily')}
          defaultOpen={false}
          items={[
            { key: 'tasks', to: '/tasks', icon: CalendarClock, label: tr('任务', 'Tasks') },
            { key: 'tools', to: '/tools', icon: Hammer, label: tr('工具', 'Tools') },
            { key: 'artifacts', to: '/pages', icon: AppWindow, label: tr('产物', 'Artifacts') },
          ]}
        />

      </nav>

      {/* admin / settings entries 仅 admin 可见。user / viewer
          看不到这两个入口，避免误点之后再被 EmptyState 兜底 — 直接在
          导航层隔离更干净。后端兜底依然在（requireAdmin），UI 这层只
          是把入口藏起来。 */}
      {isAdmin && (
        <div className="mb-4 border-t border-zinc-800/60 p-2">
          <SidebarNavItem to="/admin/users" icon={UsersRound} label={tr('用户管理', 'Users & Orgs')} level={2} />
          <SidebarNavItem to="/settings/health" icon={Settings} label={tr('设置', 'Settings')} level={2} />
        </div>
      )}

    </aside>
  );
}

// CollapsibleSection renders a section header that toggles its items. State
// persists in localStorage so each operator can keep the sidebar arranged
// around the areas they use most.
//
// Why we have this: ongrid is AIOps-first. The agent + context + chat
// flows are the primary surface; observability + device management are
// data sources for the agent. Keeping them collapsed by default puts
// visual weight where the product's value is.
function CollapsibleSection({
  storageKey,
  title,
  defaultOpen = false,
  items,
	initialHiddenKeys = [],
}: {
  storageKey: string;
  title: string;
  defaultOpen?: boolean;
  items: SidebarSectionItem[];
	initialHiddenKeys?: string[];
}) {
  const { tr } = useI18n();
  const location = useLocation();
  const [manageOpen, setManageOpen] = useState(false);
  const [open, setOpen] = useState(() => {
    try {
      const raw = localStorage.getItem(`sidebar.section.${storageKey}`);
      if (raw === 'open') return true;
      if (raw === 'closed') return false;
    } catch {
      /* localStorage unavailable — fall through to default */
    }
    return defaultOpen;
  });
  const [hiddenKeys, setHiddenKeys] = useState<string[]>(() => {
    try {
      const raw = localStorage.getItem(`sidebar.section.${storageKey}.hidden`);
      const parsed: unknown = raw ? JSON.parse(raw) : initialHiddenKeys;
      return Array.isArray(parsed)
        ? parsed.filter((value): value is string => typeof value === 'string')
        : initialHiddenKeys;
    } catch {
      return initialHiddenKeys;
    }
  });
  const hasActiveItem = items.some((item) => {
    if (item.exact) return location.pathname === item.to;
    const [path] = item.to.split('?');
    return location.pathname === path || location.pathname.startsWith(`${path}/`);
  });
	useEffect(() => {
		const marker = `sidebar.${storageKey}.upgrade.v0_10`;
		if (storageKey !== 'resources' || initialHiddenKeys.length === 0 || localStorage.getItem(marker)) return;
		try {
			if (localStorage.getItem(`sidebar.section.${storageKey}.hidden`)) return;
			localStorage.setItem(`sidebar.section.${storageKey}.hidden`, JSON.stringify(initialHiddenKeys));
			localStorage.setItem(marker, '1');
			localStorage.setItem('sidebar.infrastructure.upgrade.v0_10', '1');
			setHiddenKeys(initialHiddenKeys);
		} catch { /* localStorage unavailable */ }
	}, [initialHiddenKeys, storageKey]);
  useEffect(() => {
    if (storageKey !== 'operations') return;
    const marker = 'sidebar.operations.upgrade.tools.v1';
    try {
      if (localStorage.getItem(marker)) return;
      localStorage.setItem(marker, '1');
      setHiddenKeys((current) => {
        const next = current.filter((key) => key !== 'tools');
        localStorage.setItem(`sidebar.section.${storageKey}.hidden`, JSON.stringify(next));
        return next;
      });
    } catch {
      setHiddenKeys((current) => current.filter((key) => key !== 'tools'));
    }
  }, [storageKey]);
  useEffect(() => {
    if (hasActiveItem) setOpen(true);
  }, [hasActiveItem]);

  const toggle = () => {
    setOpen((prev) => {
      const next = !prev;
      try {
        localStorage.setItem(`sidebar.section.${storageKey}`, next ? 'open' : 'closed');
      } catch {
        /* ignore */
      }
      return next;
    });
  };
  const setItemVisible = (key: string, visible: boolean) => {
    setHiddenKeys((current) => {
      const next = visible
        ? current.filter((itemKey) => itemKey !== key)
        : current.includes(key)
          ? current
          : [...current, key];
      try {
        localStorage.setItem(`sidebar.section.${storageKey}.hidden`, JSON.stringify(next));
      } catch {
        /* localStorage unavailable */
      }
      return next;
    });
  };
  const visibleItems = items.filter((item) => !hiddenKeys.includes(item.key));

  return (
    <div>
      <div
        className="group/section relative mt-5 flex items-center px-2 pb-1.5"
      >
        <button
          type="button"
          onClick={toggle}
          aria-expanded={open}
          className="min-w-0 flex-1 text-left text-[13px] font-semibold text-zinc-300 transition-colors hover:text-zinc-100"
        >
          {title}
        </button>
        <div className="pointer-events-none flex items-center gap-0.5 opacity-0 transition-opacity group-hover/section:pointer-events-auto group-hover/section:opacity-100 group-focus-within/section:pointer-events-auto group-focus-within/section:opacity-100">
          <Popover open={manageOpen} onOpenChange={setManageOpen}>
          <Hint content={tr('管理菜单', 'Manage menu')}><PopoverTrigger
            type="button"
            aria-label={tr(`管理${title}菜单`, `Manage ${title} menu`)}
            aria-expanded={manageOpen}

            className={cn(
              'rounded p-1 text-zinc-600 hover:bg-zinc-800 hover:text-zinc-300',
              hiddenKeys.length > 0 && 'text-zinc-400',
            )}
          >
            <Settings2 size={12} />
          </PopoverTrigger></Hint>
            <PopoverContent side="right" className="w-52" aria-label={tr(`${title}菜单项`, `${title} menu items`)}>
                <div className="px-2 py-1 text-[11px] font-medium text-zinc-500">
                  {tr('显示的菜单', 'Visible items')}
                </div>
                {items.map((item) => (
                  <Label
                    key={item.key}
                    className="flex cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-[12px] text-zinc-300 hover:bg-zinc-800"
                  >
                    <Checkbox

                      checked={!hiddenKeys.includes(item.key)}
                      onCheckedChange={(checkedValue) => setItemVisible(item.key, checkedValue)}
                      className="h-3.5 w-3.5"
                    />
                    <item.icon size={13} className="shrink-0 text-zinc-500" />
                    <span className="truncate">{item.label}</span>
                  </Label>
                ))}            </PopoverContent>
          </Popover>
          <Hint content={open ? tr('折叠', 'Collapse') : tr('展开', 'Expand')}><Button variant="subtle" size="sm"
            type="button"
            onClick={toggle}
            aria-label={open ? tr(`折叠${title}`, `Collapse ${title}`) : tr(`展开${title}`, `Expand ${title}`)}

            className="p-1"
          >
            <ChevronRight
              size={11}
              className={cn('transition-transform duration-150', open && 'rotate-90')}
            />
          </Button></Hint>
        </div>


      </div>
      {open ? (
        <div className="space-y-0.5">
          {visibleItems.map((item) => (
            <div key={item.key} className="group/item relative">
              <SidebarNavItem
                to={item.to}
                icon={item.icon}
                iconSize={item.iconSize}
                label={item.label}
                exact={item.exact}
                exactQuery={item.exactQuery}
                badge={item.badge}
                reserveTrailingAction
              />
              <Hint content={tr('从侧栏取消固定', 'Unpin from sidebar')}><Button variant="subtle" size="sm"
                type="button"
                // r44 / UI-08：这颗按钮只在 hover / focus-within 时可见（`opacity-0`）。
                // 没有 `tabIndex={-1}` 的话，键盘用户每按一次 Tab 就会在一条导航项上
                // 停两次 —— 第二次停在一个"看不见的按钮"上，读屏还会念"取消固定"。
                // 它仍然可以从 hover 后的鼠标、以及屏幕外的程序化点击到达，所以
                // 移除的只是**Tab 序列里的那一次空停**（它的能力在别处有等价入口：
                // 侧栏设置面板里可以重新固定/取消）。
                tabIndex={-1}
                onClick={() => setItemVisible(item.key, false)}
                aria-label={tr(`从侧栏取消固定${item.label}`, `Unpin ${item.label} from sidebar`)}

                className="pointer-events-none absolute right-1 top-1/2 -translate-y-1/2 p-1 opacity-0 transition-opacity group-hover/item:pointer-events-auto group-hover/item:opacity-100 group-focus-within/item:pointer-events-auto group-focus-within/item:opacity-100"
              >
                <PinOff size={12} />
              </Button></Hint>
            </div>
          ))}
        </div>
      ) : null}
    </div>
  );
}

function SidebarNavItem({
  to,
  icon: Icon,
  iconSize = 14,
  label,
  exact,
  exactQuery,
  disabled,
  muted,
  level,
  badge,
  reserveTrailingAction,
}: {
  to?: string;
  icon: IconType;
  iconSize?: number;
  label: string;
  exact?: boolean;
  exactQuery?: boolean;
  disabled?: boolean;
  muted?: boolean;
  // level 1 = 一级（首页 / 仪表盘）不缩进；默认 2 = 二级，缩 ml-2 比之前 ml-3 更紧凑。
  level?: 1 | 2;
  // badge: optional unread count rendered as a red pill on the right.
  // Hidden when 0 or undefined; capped to "99+" so widths stay sane.
  badge?: number;
  reserveTrailingAction?: boolean;
}) {
  const { tr } = useI18n();
  const indentCls = level === 1 ? '' : 'ml-2';
  const baseCls = cn(
    indentCls,
    'flex items-center gap-2 rounded-md px-2 py-1.5 text-[13px] transition-colors',
    reserveTrailingAction && 'pr-8',
  );
  const location = useLocation();
  if (disabled || !to) {
    return (
      <div
        aria-disabled
        className={cn(
          baseCls,
          'cursor-not-allowed opacity-50',
          muted ? 'text-zinc-300' : 'text-zinc-500'
        )}
      >
        <Icon size={iconSize} className="shrink-0 text-zinc-500" />
        <span>{label}</span>
      </div>
    );
  }

  // We need pathname AND query-string to participate in active detection when
  // a sidebar item explicitly includes a query. Plain pathname items remain
  // active across page-local filters like /devices?roles=server.
  const [targetPath, targetQuery] = to.split('?');
  const hasQuery = Boolean(targetQuery);
  const targetParams = hasQuery ? new URLSearchParams(targetQuery) : null;
  let isActive: boolean;
  if (location.pathname !== targetPath) {
    isActive = false;
  } else if (hasQuery) {
    const currentParams = new URLSearchParams(location.search);
    // Every query key in `to` must match the current URL. Extra query keys on
    // the current page are ignored so a filtered tab can still highlight.
    isActive = paramsEqualOnDefinedKeys(targetParams!, currentParams);
  } else if (exactQuery) {
    isActive = location.search === '';
  } else if (exact) {
    isActive = location.pathname === targetPath;
  } else {
    isActive = true;
  }

  return (
    <NavLink
      to={to}
      end={exact}
      className={cn(
        baseCls,
        'text-zinc-300 hover:bg-zinc-800/60 hover:text-zinc-100',
        isActive && 'bg-zinc-800 text-zinc-100'
      )}
    >
      <Icon size={iconSize} className="shrink-0 text-zinc-400" />
      <span className="flex-1 truncate">{label}</span>
      {badge != null && badge > 0 && (
        <span
          className="ml-auto inline-flex min-w-[18px] items-center justify-center rounded-full bg-red-500/90 px-1.5 text-[10px] font-medium text-white"
          aria-label={tr(`${badge} 未确认`, `${badge} open`)}
        >
          {badge > 99 ? '99+' : badge}
        </span>
      )}
    </NavLink>
  );
}

// paramsEqualOnDefinedKeys reports whether every key in `target` has the
// same value in `current`. Extra keys on `current` are ignored. Used to
// decide whether a sidebar item with `?tab=reports` should highlight against
// a URL like `/pages?tab=reports&status=open`.
function paramsEqualOnDefinedKeys(target: URLSearchParams, current: URLSearchParams) {
  for (const [k, v] of target.entries()) {
    if (current.get(k) !== v) return false;
  }
  return true;
}
