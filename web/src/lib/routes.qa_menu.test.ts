/**
 * QA 独立验证（严过关）：命令面板（⌘P）的机电运维段 == PRD-001 附录 C 的 14 页。
 *
 * 背景：`web/src/lib/routes.ts` 在本轮对齐里被改了 14 条（含新增的
 * `/mechops/fa`），但仓库里**没有任何测试读它** —— CommandPalette.tsx 是它唯一
 * 的消费者，而 CommandPalette 也没有测试。也就是说：删错一条、留一条超纲的、
 * 顺序排错，CI 全是绿的。本文件补上这个缺口（登记为 P2 并自己补断言）。
 */
import { beforeEach, describe, expect, it } from 'vitest';

import { APP_ROUTES } from './routes';

const APPENDIX_C_PATHS = [
  '/mechops/overview',
  '/mechops/screen',
  '/mechops/resources',
  '/mechops/fa',
  '/mechops/sites',
  '/mechops/collect',
  '/mechops/alerts',
  '/mechops/orders',
  '/mechops/inspection',
  '/mechops/spare',
  '/mechops/knowledge',
  '/mechops/performance',
  '/mechops/reports',
  '/mechops/settings',
];

const APPENDIX_C_LABELS = [
  '总览', '一屏统管', '设备台账', '功能体', '点位', '采集', '告警与症状',
  '工单', '巡检', '备件与库存', '知识', '绩效', '报表', '设置',
];

const OUTLAWED_PATHS = [
  '/mechops/types',
  '/mechops/contracts',
  '/mechops/rules',
  '/mechops/diagnosis',
  '/mechops/ledger-checks',
  '/mechops/audit',
  '/mechops/views',
];

function mechopsRoutes() {
  return APP_ROUTES.filter((r) => r.group === '机电运维');
}

describe('命令面板 routes.ts 的机电运维段', () => {
  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('ongrid-locale', 'zh-CN');
  });

  it('恰好 14 条，路径与顺序等于附录 C', () => {
    expect(mechopsRoutes().map((r) => r.path)).toEqual(APPENDIX_C_PATHS);
  });

  it('中文名逐条等于附录 C（前缀固定为「机电运维 / 」）', () => {
    expect(mechopsRoutes().map((r) => r.label)).toEqual(APPENDIX_C_LABELS.map((n) => `机电运维 / ${n}`));
  });

  it('7 个超纲模块不在命令面板里', () => {
    const paths = mechopsRoutes().map((r) => r.path);
    for (const bad of OUTLAWED_PATHS) {
      expect(paths).not.toContain(bad);
    }
    expect(APP_ROUTES.filter((r) => OUTLAWED_PATHS.includes(r.path))).toHaveLength(0);
  });
});
