import { describe, expect, it } from 'vitest';
import type { PermissionView } from '@/api/mechops';
import { hasObjAct, hasObjActForDom } from './mechopsPermissions';

// ---------------------------------------------------------------------------
// QA-2：hasObjActForDom —— 按中心的键集合（4 例，docs/15 §3.4）
//
// 为什么要有这个函数：`objs` 是**按中心取并集**。在 A 中心是 S、在 B 中心是 V
// 的账号，并集里有 `audit:list`（来自 A）—— 于是打开 B 中心的资源详情时"审计"
// 按钮亮着、点下去 403。按钮判的是"这一台设备"，它属于哪个中心就该按哪个中心求值。
// ---------------------------------------------------------------------------

const AUDIT = 'mechops:audit:list';
const WRITE = 'mechops:resources:write';

/** view 造一个最小 PermissionView（只填这几个用例要看的那几个字段）。 */
function view(over: Partial<PermissionView> = {}): PermissionView {
  return {
    doms: ['dom:A', 'dom:B'],
    objs: [AUDIT, WRITE],
    menu: [],
    ...over,
  };
}

describe('hasObjActForDom (QA-2)', () => {
  it('answers true when the view is null (fail-open, same as hasObjAct)', () => {
    // 加载中 / 权限接口失败：与 hasObjAct 同一条 fail-open 口径 —— 真正的拦截
    // 在服务端，把按钮锁死会让操作者用不了他其实有的能力。
    expect(hasObjActForDom(null, 'dom:A', AUDIT)).toBe(true);
    expect(hasObjActForDom(null, undefined, AUDIT)).toBe(true);
    expect(hasObjAct(null, AUDIT)).toBe(true);
  });

  it('falls back to the union when the field is absent (old backend / superuser)', () => {
    // 老后端（r48）不回 objs_by_dom / 超管（roles 为空）→ 字段缺席。
    // 两者都必须与 hasObjAct 逐字节等价，否则一次升级会让按钮凭空消失。
    const legacy = view();
    expect(hasObjActForDom(legacy, 'dom:A', AUDIT)).toBe(hasObjAct(legacy, AUDIT));
    expect(hasObjActForDom(legacy, 'dom:A', AUDIT)).toBe(true);
    // 并集里没有的键，回退后也必须是 false。
    expect(hasObjActForDom(legacy, 'dom:A', 'mechops:settings:write')).toBe(
      hasObjAct(legacy, 'mechops:settings:write'),
    );
    expect(hasObjActForDom(legacy, 'dom:A', 'mechops:settings:write')).toBe(false);
  });

  it('falls back to the union when the centre is not in the map (or dom is empty)', () => {
    // 混角色账号，objs_by_dom 只列了它有角色的两个中心。
    const mixed = view({
      roles: { 'dom:A': 'mechops_section', 'dom:B': 'mechops_viewer' },
      mixed_roles: true,
      objs_by_dom: { 'dom:A': [AUDIT, WRITE], 'dom:B': [WRITE] },
    });
    // 该中心不在 map 里（例如一个没有角色、但组织上属于它的中心）→ 退回并集。
    expect(hasObjActForDom(mixed, 'dom:C', AUDIT)).toBe(hasObjAct(mixed, AUDIT));
    // dom 为空串（拿不到中心时不该把按钮判死）→ 退回并集。
    expect(hasObjActForDom(mixed, '', AUDIT)).toBe(true);
    expect(hasObjActForDom(mixed, undefined, AUDIT)).toBe(true);
  });

  it('uses only the per-centre list when the centre is present', () => {
    const mixed = view({
      roles: { 'dom:A': 'mechops_section', 'dom:B': 'mechops_viewer' },
      mixed_roles: true,
      // 并集里有 audit:list，但 dom:B（V）没有 —— 这正是 QA-2 要拦的那颗按钮。
      objs: [AUDIT, WRITE],
      objs_by_dom: { 'dom:A': [AUDIT, WRITE], 'dom:B': [WRITE] },
    });
    expect(hasObjActForDom(mixed, 'dom:A', AUDIT)).toBe(true);
    expect(hasObjActForDom(mixed, 'dom:B', AUDIT)).toBe(false);
    // 同一个键在 A 有、在 B 没有：并集（hasObjAct）给的是 true，按中心给的是 false。
    expect(hasObjAct(mixed, AUDIT)).toBe(true);
    // 两个中心都有的键照常为 true。
    expect(hasObjActForDom(mixed, 'dom:B', WRITE)).toBe(true);
    // map 里存在但键不在该中心的列表里 → false（不是退回并集）。
    const narrow = view({ objs_by_dom: { 'dom:A': [] } });
    expect(hasObjActForDom(narrow, 'dom:A', AUDIT)).toBe(false);
  });
});
