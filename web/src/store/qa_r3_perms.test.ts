import { describe, expect, it } from 'vitest';
import type { PermissionView } from '@/api/mechops';
import { hasObjAct, hasObjActForDom } from './mechopsPermissions';

// ---------------------------------------------------------------------------
// r3 / QA-2 的**独立**验收（QA）：hasObjActForDom 的四条口径
//
// 为什么要有这个函数（47 实测）：`objs` 是**按中心取并集**。在 Q1 是 S、在 Q2
// 是 V 的账号，并集里有 `mechops:audit:list`（来自 Q1）—— 于是打开 Q2 的资源
// 详情时「审计」区亮着，点下去 403（O-11 的红色 forbidden 换个地方复现）。
//
// 本文件用**自己的**中心码（dom:qa-r3-1/2/3）与自己的 view 工厂，不复用工程师
// `mechopsPermissions.test.ts` 的夹具。
//
// 四条口径（与后端 PermissionView.objs_by_dom 一一对应）：
//
//	① view == null（加载中 / 权限接口失败）→ true（fail-open，与 hasObjAct 同口径）
//	② 字段缺席（老后端 r48 / 超管 / 单值回退）→ 与 hasObjAct 逐项等价
//	③ dom 不在 map 里 / dom 是空串或 undefined → 退回并集
//	④ 命中 → **只看该中心的列表**（哪怕它与并集不一致）
// ---------------------------------------------------------------------------

const AUDIT = 'mechops:audit:list';
const RES_WRITE = 'mechops:resources:write';
const RES_LIST = 'mechops:resources:list';

const Q1 = 'dom:qa-r3-1'; // S：并集里的 audit:list 来自这里
const Q2 = 'dom:qa-r3-2'; // V：没有 audit:list
const Q3 = 'dom:qa-r3-3'; // 组织上属于、但没有 mechops 角色（不在 roles/objs_by_dom 里）

/** qaView 造一个最小 PermissionView（只填用例要看的字段）。 */
function qaView(over: Partial<PermissionView> = {}): PermissionView {
  return {
    doms: [Q1, Q2, Q3],
    objs: [AUDIT, RES_WRITE, RES_LIST],
    menu: [],
    ...over,
  };
}

/** qaMixedView 是混角色账号的形状：并集有 audit:list，只有 Q1 的按中心列表有。 */
function qaMixedView(): PermissionView {
  return qaView({
    roles: { [Q1]: 'mechops_section', [Q2]: 'mechops_viewer' },
    mixed_roles: true,
    objs_by_dom: {
      [Q1]: [AUDIT, RES_WRITE, RES_LIST],
      [Q2]: [RES_LIST],
    },
  });
}

describe('hasObjActForDom (r3 QA 独立验收)', () => {
  it('① answers true when the view is null (fail-open, same as hasObjAct)', () => {
    expect(hasObjActForDom(null, Q1, AUDIT)).toBe(true);
    expect(hasObjActForDom(null, Q2, AUDIT)).toBe(true);
    expect(hasObjActForDom(null, Q3, AUDIT)).toBe(true);
    expect(hasObjActForDom(null, '', AUDIT)).toBe(true);
    expect(hasObjActForDom(null, undefined, AUDIT)).toBe(true);
    // 同一口径：hasObjAct 也是 true（不能只有一边 fail-open）。
    expect(hasObjAct(null, AUDIT)).toBe(true);
  });

  it('② falls back to the union when objs_by_dom is absent (r48 backend / superuser)', () => {
    const legacy = qaView(); // 没有 objs_by_dom：老后端 / 超管 / 单值回退
    for (const dom of [Q1, Q2, Q3, '', undefined]) {
      expect(hasObjActForDom(legacy, dom, AUDIT)).toBe(hasObjAct(legacy, AUDIT));
      expect(hasObjActForDom(legacy, dom, RES_WRITE)).toBe(hasObjAct(legacy, RES_WRITE));
      // 并集里没有的键，回退后也必须是 false（不能凭空出现按钮）。
      expect(hasObjActForDom(legacy, dom, 'mechops:settings:write')).toBe(
        hasObjAct(legacy, 'mechops:settings:write'),
      );
      expect(hasObjActForDom(legacy, dom, 'mechops:settings:write')).toBe(false);
    }
  });

  it('③ falls back to the union when the centre is not in the map', () => {
    const mixed = qaMixedView();
    // Q3 没有 mechops 角色 → 后端不会回它的键 → 前端退回并集。
    expect(hasObjActForDom(mixed, Q3, AUDIT)).toBe(hasObjAct(mixed, AUDIT));
    expect(hasObjActForDom(mixed, Q3, AUDIT)).toBe(true);
    // 并集里没有的键仍然是 false。
    expect(hasObjActForDom(mixed, Q3, 'mechops:types:write')).toBe(false);
  });

  it('③ falls back to the union when dom is empty or undefined', () => {
    const mixed = qaMixedView();
    expect(hasObjActForDom(mixed, '', AUDIT)).toBe(hasObjAct(mixed, AUDIT));
    expect(hasObjActForDom(mixed, undefined, AUDIT)).toBe(hasObjAct(mixed, AUDIT));
    expect(hasObjActForDom(mixed, '', AUDIT)).toBe(true);
  });

  it('④ uses only the per-centre list when the centre is present', () => {
    const mixed = qaMixedView();
    // Q1（S）有 → true；Q2（V）没有 → false，虽然并集里有。
    expect(hasObjActForDom(mixed, Q1, AUDIT)).toBe(true);
    expect(hasObjActForDom(mixed, Q2, AUDIT)).toBe(false);
    expect(hasObjActForDom(mixed, Q2, RES_LIST)).toBe(true);
    // 同一份 view、同一个键，两个中心给出相反的答案 —— 这就是"按中心"的全部意义。
    expect(hasObjActForDom(mixed, Q1, AUDIT)).not.toBe(hasObjActForDom(mixed, Q2, AUDIT));
    // hasObjAct（并集）一字未改：它仍答 true，页面级按钮不受影响。
    expect(hasObjAct(mixed, AUDIT)).toBe(true);
  });

  it('④ the per-centre list wins even when it disagrees with the union', () => {
    // 构造一份"按中心列表比并集更宽"的 view（后端将来可能加键的前瞻情形）：
    // 命中时**只看该中心**，不与并集做 OR，否则"按中心"就形同虚设。
    const wider = qaView({
      objs: [RES_LIST],
      objs_by_dom: { [Q1]: [RES_LIST, 'mechops:audit:list'] },
    });
    expect(hasObjActForDom(wider, Q1, AUDIT)).toBe(true);
    expect(hasObjAct(wider, AUDIT)).toBe(false);
  });

  it('④ an empty per-centre list means "nothing here", not "fall back"', () => {
    // 后端对"该中心有角色但一个键都没有"回的是 []（空数组，是 falsy 判断的陷阱：
    // [] 在 JS 里是 truthy）→ 必须答 false（fail-closed），不能退回并集。
    const empty = qaView({
      objs: [AUDIT, RES_LIST],
      objs_by_dom: { [Q1]: [] },
    });
    expect(hasObjActForDom(empty, Q1, AUDIT)).toBe(false);
    expect(hasObjActForDom(empty, Q1, RES_LIST)).toBe(false);
    // 同一份 view 下别的中心不在 map 里 → 仍是退回并集（两条规则互不干扰）。
    expect(hasObjActForDom(empty, Q2, AUDIT)).toBe(true);
  });
});
