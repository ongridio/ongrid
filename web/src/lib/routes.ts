// Static catalog of in-app routes used by the command palette (⌘P).
// Kept out of Sidebar.tsx so non-sidebar callers (palette, future
// onboarding hints, etc.) can import without dragging in the full
// sidebar component graph.
//
// Each entry has:
//   - path:    the route to navigate to on selection
//   - label:   the user-facing Chinese name (matches sidebar wording)
//   - keywords: extra fuzzy-match terms (English / pinyin-ish / synonyms)
//   - group:   coarse grouping for display in the palette
import { tr as trInline } from '@/i18n/locale';

export type AppRouteGroup = '主页' | 'Agent' | '知识库' | '基础设施' | '监控告警' | '机电运维' | '日常' | '设置' | '用户管理';

export type AppRoute = {
  path: string;
  label: string;
  keywords?: string[];
  group: AppRouteGroup;
};

type RouteDef = { path: string; zh: string; en: string; keywords?: string[]; group: AppRouteGroup };

const ROUTE_DEFS: RouteDef[] = [
  { path: '/', zh: '首页', en: 'Home', keywords: ['home', 'shouye'], group: '主页' },
  { path: '/dashboard', zh: '仪表盘', en: 'Dashboard', keywords: ['dashboard', 'overview'], group: '主页' },

  { path: '/agents', zh: '助理', en: 'Assistants', keywords: ['agents', 'assistant', 'bot', 'zhuli'], group: 'Agent' },
  { path: '/skills', zh: '技能', en: 'Skills', keywords: ['skills', 'tools', 'jineng'], group: 'Agent' },

  { path: '/knowledge', zh: '知识库', en: 'Knowledge', keywords: ['knowledge', 'kb', 'docs', 'rag', 'zhishiku', 'upload'], group: '知识库' },
  { path: '/knowledge/repos', zh: '代码仓库', en: 'Code repos', keywords: ['repos', 'git', 'code', 'cangku'], group: '知识库' },

  { path: '/devices', zh: '设备 / 全部', en: 'Devices / All', keywords: ['devices', 'edges', 'shebei'], group: '基础设施' },
  { path: '/devices?roles=server', zh: '设备 / 服务器', en: 'Devices / Servers', keywords: ['server', 'host', 'fuwuqi'], group: '基础设施' },
  { path: '/devices?roles=storage', zh: '设备 / 存储', en: 'Devices / Storage', keywords: ['storage', 'disk', 'cunchu'], group: '基础设施' },
  { path: '/devices?roles=database', zh: '设备 / 数据库', en: 'Devices / Database', keywords: ['database', 'db', 'shujuku'], group: '基础设施' },
  { path: '/devices?roles=network', zh: '设备 / 网络设备', en: 'Devices / Network', keywords: ['network', 'switch', 'router', 'wangluo'], group: '基础设施' },

  { path: '/monitor', zh: '监控', en: 'Monitor', keywords: ['monitor', 'metrics', 'jiankong'], group: '监控告警' },
  { path: '/bigscreen', zh: '监控大屏', en: 'Big screen', keywords: ['bigscreen', 'screen', 'daping', 'wall', '大屏'], group: '监控告警' },
  { path: '/logs', zh: '日志', en: 'Logs', keywords: ['logs', 'rizhi'], group: '监控告警' },
  { path: '/apm', zh: '服务', en: 'Services', keywords: ['apm', 'services', 'performance', '应用性能'], group: '监控告警' },
  { path: '/traces', zh: '链路', en: 'Traces', keywords: ['traces', 'tracing', 'lianlu'], group: '监控告警' },
  { path: '/alerts', zh: '告警', en: 'Alerts', keywords: ['alerts', 'incidents', 'gaojing'], group: '监控告警' },
  { path: '/alerts/rules', zh: '告警规则', en: 'Alert rules', keywords: ['rules', 'guize'], group: '监控告警' },

  // 机电运维（模块代号 mechops）
  { path: '/mechops/overview', zh: '机电运维 / 总览', en: 'MechOps / Overview', keywords: ['mechops', 'jidiao', '机电', 'overview'], group: '机电运维' },
  { path: '/mechops/screen', zh: '机电运维 / 大屏', en: 'MechOps / Screen', keywords: ['mechops', 'screen', 'daping', '大屏'], group: '机电运维' },
  { path: '/mechops/sites', zh: '机电运维 / 站点管理', en: 'MechOps / Sites', keywords: ['mechops', 'sites', 'zhandian', '站点', '点位', '路段'], group: '机电运维' },
  { path: '/mechops/resources', zh: '机电运维 / 资产台账', en: 'MechOps / Assets', keywords: ['mechops', 'assets', 'resources', '台账'], group: '机电运维' },
  { path: '/mechops/types', zh: '机电运维 / 类型与指标', en: 'MechOps / Types', keywords: ['mechops', 'types', 'metrics', '指标'], group: '机电运维' },
  { path: '/mechops/collect', zh: '机电运维 / 采集配置', en: 'MechOps / Collection', keywords: ['mechops', 'collect', 'adapter', '采集'], group: '机电运维' },
  { path: '/mechops/alerts', zh: '机电运维 / 告警中心', en: 'MechOps / Alerts', keywords: ['mechops', 'alerts', '告警'], group: '机电运维' },
  { path: '/mechops/rules', zh: '机电运维 / 告警规则', en: 'MechOps / Alert rules', keywords: ['mechops', 'rules', 'alert', '规则', '模板'], group: '机电运维' },
  { path: '/mechops/diagnosis', zh: '机电运维 / 故障定位', en: 'MechOps / Diagnosis', keywords: ['mechops', 'diagnosis', '定位'], group: '机电运维' },
  { path: '/mechops/orders', zh: '机电运维 / 处置工单', en: 'MechOps / Work orders', keywords: ['mechops', 'orders', '工单'], group: '机电运维' },
  { path: '/mechops/inspection', zh: '机电运维 / 巡检计划', en: 'MechOps / Inspection', keywords: ['mechops', 'inspection', '巡检', '计划'], group: '机电运维' },
  { path: '/mechops/audit', zh: '机电运维 / 日志留痕', en: 'MechOps / Audit', keywords: ['mechops', 'audit', '审计'], group: '机电运维' },
  { path: '/mechops/views', zh: '机电运维 / 视图模板', en: 'MechOps / Views', keywords: ['mechops', 'views', '模板'], group: '机电运维' },

  { path: '/settings/integrations', zh: '设置 / 集成', en: 'Settings / Integrations', keywords: ['settings', 'integrations', 'shezhi'], group: '设置' },
  { path: '/settings/external-ai', zh: '设置 / MCP 访问', en: 'Settings / MCP access', keywords: ['mcp', 'pat', 'token', 'doubao', 'workbuddy'], group: '设置' },
  { path: '/settings/llm', zh: '设置 / LLM', en: 'Settings / LLM', keywords: ['llm', 'model', 'moxing'], group: '设置' },
  { path: '/settings/notifications', zh: '设置 / 通知', en: 'Settings / Notifications', keywords: ['notifications', 'tongzhi', 'communications'], group: '设置' },
  { path: '/settings/channels', zh: '设置 / 渠道', en: 'Settings / Channels', keywords: ['channels', 'qudao', 'bots', 'im'], group: '设置' },
  { path: '/settings/general', zh: '设置 / 全局配置', en: 'Settings / Global', keywords: ['global', 'network discovery', 'wangluofaxian'], group: '设置' },
  { path: '/settings/preferences', zh: '设置 / 偏好', en: 'Settings / Preferences', keywords: ['preferences', 'pianhao'], group: '设置' },

  { path: '/admin/users', zh: '用户管理 / 用户', en: 'Admin / Users', keywords: ['users', 'yonghu', 'admin'], group: '用户管理' },
  { path: '/admin/orgs', zh: '用户管理 / 组织', en: 'Admin / Orgs', keywords: ['orgs', 'org', 'team', 'zuzhi'], group: '用户管理' },
  { path: '/edges/shell-sessions', zh: '设备 / WebSSH 会话', en: 'Devices / WebSSH sessions', keywords: ['webssh', 'shell', 'sessions', 'huihua'], group: '基础设施' },
];

// APP_ROUTES: labels resolved per current locale via trInline (reads
// the current locale from localStorage each call, so a locale swap is
// reflected on next palette open). `keywords` retain pinyin/synonym
// hints so fuzzyMatch still works for users who type Chinese acronyms
// regardless of UI language.
export const APP_ROUTES: AppRoute[] = ROUTE_DEFS.map((r) => Object.defineProperty(
  { path: r.path, keywords: r.keywords, group: r.group, label: '' } as AppRoute,
  'label',
  { get: () => trInline(r.zh, r.en), enumerable: true },
));

// fuzzyMatchScore returns a non-negative score when `query` matches
// `target`, or -1 when it doesn't. Higher = better. The algorithm is
// the standard subsequence match: every char of the (lowercased) query
// must appear in `target` in order; consecutive matches and matches at
// word boundaries score higher.
//
// We deliberately keep this dependency-free — pulling in fuse.js for a
// 25-row palette would be silly.
export function fuzzyMatchScore(query: string, target: string): number {
  if (!query) return 0;
  const q = query.toLowerCase();
  const t = target.toLowerCase();
  let qi = 0;
  let score = 0;
  let prevMatch = -2;
  for (let ti = 0; ti < t.length && qi < q.length; ti++) {
    if (t[ti] === q[qi]) {
      // Consecutive char bonus.
      if (ti === prevMatch + 1) score += 2;
      // Word-boundary bonus.
      else if (ti === 0 || /[\s/_-]/.test(t[ti - 1])) score += 2;
      else score += 1;
      prevMatch = ti;
      qi++;
    }
  }
  if (qi < q.length) return -1;
  // Prefer shorter targets when scores tie.
  return score - t.length * 0.01;
}

// scoreRoute computes the best score across an entry's label, path,
// and keyword list. -1 means no match.
export function scoreRoute(query: string, route: AppRoute): number {
  if (!query) return 0;
  const candidates = [route.label, route.path, ...(route.keywords ?? [])];
  let best = -1;
  for (const c of candidates) {
    const s = fuzzyMatchScore(query, c);
    if (s > best) best = s;
  }
  return best;
}
