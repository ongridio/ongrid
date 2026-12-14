package mechops

// ---------------------------------------------------------------------------
// 行级越界守卫（T51-09 / T51-10 / T51-11）
//
// 三层分工，别混：
//
//	键级（能否做这类事）   → routes.go 的 guard，走 AllowedReason
//	中心级（这个对象在不属于我的中心）→ requireDomain（已有 100+ 调用点）
//	行级（这个对象是不是我的）→ 本文件
//
// 三条不许破的口径：
//
//  1. **403，不是 404、也不是 200 空列表**。PRD P0-4 的原话就是这个：把越界
//     说成"不存在"会让现场以为设备被删了，说成"空列表"会让调度以为没人干活。
//     宁可让用户看到 403 去问调度，也不能让统计口径变成假的。
//  2. **判据只有一个来源**：RoleIn(dom)（这个对象所在中心我是什么角色）或
//     fieldRestricted()（对象没有中心列时的既有缺口）。本文件不许再引入第三
//     个标志位，也不许直接读 sc.Role。
//  3. **非 F 的路径零变化**：RoleIn(dom) 不是 field 时立刻 return nil，一个
//     SQL 都不多发、一个字节的响应都不改。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// requireOrderAccess is THE row-level gate for work orders (T51-09).
//
// 「这张单是不是我的」按**这张单所在中心**我的角色判定：
//
//	不是 F              → 放行（S/O/V/A 的行为一个字不变）
//	未派单（assignee 空） → 放行 —— **未派单不是"别人的单"**
//	是 F 且我是负责人     → 放行
//	是 F 且派给了别人     → 403 out_of_assignee
//
// 为什么必须按 RoleIn(o.Dom) 而不是 IsFieldScope()：混合角色（A 中心 S +
// B 中心 F）的人在 A 中心要能打开 A 中心的单 —— 用 IsFieldScope() 会把那一半
// 能力一起砍掉（设计 §4.7.1 #1 的同一个理由）。
//
// ⚠️ **assignee 为空时放行，这是有意的，不是漏判**。理由三条：
//
//  1. deny_code 叫 `out_of_assignee`——"越界"的定义是"派给了别人"。一张
//     pending 单还不属于任何人，把它算成"他人的单"是在改名而不是加约束。
//  2. T-32 的既成契约：F **可以自领**（`POST /orders/{id}/assign` 给自己，
//     `dispatch_uc.go` 的 `RoleIn(o.Dom)` 那条守卫就是为此写的）。派单面板要
//     先能读候选，才谈得上自领 —— 在候选读面上判 403 会把自领这条路堵死，
//     而它没有任何替代路径（F 没有 orders:action）。
//  3. 没有枚举面：F 的列表（`OrderListQuery`）下推 `assignee_id = me`，
//     待派单根本不出现在他的列表里。所以"能打开未派单的任意 id"要求他已经
//     知道那个 id —— 这不是一条可枚举的越权路径，而是一条**自领前必须先看得见**
//     的功能路径。
//
// 残留（已登记，不在 T51-09 里收口）：F 用猜到的 id 能打开同中心的未派单单详情。
// 要堵它得给"未派单详情"单开一条只返回派单所需字段的读面（像 candidates 那样），
// 那是 T-54 的活。
func requireOrderAccess(sc Scope, o *mechops.WorkOrder, business string) error {
	if o == nil {
		return nil
	}
	if sc.RoleIn(o.Dom) != RoleField {
		return nil
	}
	if o.AssigneeID == nil {
		return nil
	}
	if sc.UserID != 0 && *o.AssigneeID == sc.UserID {
		return nil
	}
	return newDeny(DenyOutOfAssignee, business, o.Dom, TargetWorkOrder, uitoa(o.ID))
}

// requireInspectionRunAccess is the row-level gate for inspection runs (T51-11).
//
// 巡检 run 与计划都**没有中心列**（`mechops_inspection_runs` 只有 executor_id，
// 计划把路段藏在 scope_json 里），所以这里判不出"这个 run 属于哪个中心" ——
// 这是既有的列缺口，P1（T51-P1-3）才补 dom 列。
//
// 判不出中心时的正确做法是**取严而不是取宽**：只要调用者在**任何一个**中心
// 是 F，就只允许他碰自己执行的那条 run。取宽的后果是"B 中心的 F 能合并
// A 中心任何人跑的巡检"，而合并会直接改结论（谁能把 abnormal 改成 ok，谁就能
// 把巡检报表做平）。
//
// ⚠️ **executor_id = NULL 是"没人认领"，不是"别人的"**。这一条不能想当然：
//
//	scheduler 每拍建的 run 是**没有执行者**的（RunInspectionLoop 不填
//	executor_id），而现场端的正常流程恰恰是"调度开一轮 → 技师到场逐项补录"。
//	把 NULL 也判成越界会让 H5 巡检整条链立刻全 403（routes_h5_field_test.go 的
//	seedRunningRun 建的就是这种 run）。
//
// 所以判据是「**显式**归属他人」：ExecutorID 非 nil 且 != 我 → 403。
// 一旦有人通过 POST /inspection/runs 或 H5 的建 run 认领（两者都写
// executor_id = 调用者），这条 run 就只归他。
func requireInspectionRunAccess(sc Scope, run *mechops.InspectionRun, business string) error {
	if run == nil {
		return nil
	}
	if !sc.fieldRestricted() {
		return nil
	}
	if run.ExecutorID == nil {
		return nil // 未认领：调度开的一轮，谁到场谁补录
	}
	if sc.UserID != 0 && *run.ExecutorID == sc.UserID {
		return nil
	}
	return newDeny(DenyOutOfAssignee, business, "", TargetInspectionRun, uitoa(run.ID))
}

// requireResourceVisible is the row-level gate for a single device (T51-10).
//
// 可见范围与列表**同一个谓词**（我名下工单的设备 ∪ 我扫过的设备），只是换成
// 单行判定（store.FieldVisibleResourceID 用 FieldVisibleResourceIDsClause 做
// SELECT 1）。为什么必须下推到 SQL 而不能"先读出来再比"：
//
//   - 读出来再比要读 last_scanned_by 与工单表两处，两处之间别人可以改；
//   - 单行判定的结果与列表里"这台设备出现过"逐条一致 —— 这是"列表看得到、
//     详情 403"这类矛盾的唯一防线。
//
// 为什么 IsFieldScope 在这里不够：混合角色的人在 F 中心要受这条约束、在 S 中心
// 不受。RoleIn(res.Dom) 才是逐中心的答案。
func (s *Service) requireResourceVisible(
	ctx context.Context, sc Scope, res *mechops.Resource, business string,
) error {
	if res == nil {
		return nil
	}
	// T-51 P1-4 ②：**中心级优先于行级**，且这一句是唯一兜底。
	//
	// 顺序不能反（设计 §十 16 的通用规则：先"这个对象是不是你的"，再"这个动作
	// 合不合规"）：out_of_center 更特异、更可统计。反过来写的后果是一台**别的
	// 中心**的设备在 F 眼里落成 out_of_scan_scope —— 而那是"他在自己中心越界
	// 扫了别人的设备"的意思，处置完全不同。
	//
	// 为什么放在这里而不是只靠调用点：调用点（resource_uc / status_uc /
	// asset_change_uc / permissions_uc）今天都先调了 requireDomain，但这条
	// 判据若只存在于调用点，下一条新读面忘了写就是一条"列表看不到、详情能打开"
	// 的越权（A 中心 S + B 中心 F 的人在 C 中心扫过的设备）。所以这里重复一次，
	// 位置在 `RoleIn(res.Dom) != RoleField` 的早退**之前** —— 早退那条正是
	// "我在这个中心不是 F，所以不判"的捷径，跨中心的设备恰好会从那里溜走。
	// ⚠️ `res.Dom == ""` 这一条**只对非超管**生效（QA 的 F-1，2026-12-14 修）。
	//
	// 为什么：超管的列表 `ListResources(ResourceQuery{})` 根本不下推 dom 谓词
	// （AllDomains → 无 dom 条件），所以一条 `dom=''` 的资源**在列表里是可见的**。
	// 若详情对超管判 403，就正好造出 rowlevel.go 自己开头说要避免的那个矛盾：
	// "列表看得到、详情 403"。P1 之前超管能打开它。
	//
	// 为什么 D-6（"dom='' 对任何人不可见，含超管"）不延伸到这一列：
	// `mechops_resources.dom` 是 NOT NULL 无默认值的**既有列**（建表就有，不存在
	// "灰度期老行全是空串"那种形态），不是 P1 新加的两张表（库位 / 巡检计划）。
	// D-6 约束的是 P1 的 dom 列 —— 那两处的严格判定在 `requireCentreVisible` /
	// `applyDomColumn`，**没有动**。
	//
	// 受限调用者这一侧不变：`domAllowed(sc, "")` 对非超管恒 false（Domains 里
	// 永远不会有空串，见 domPushdown），所以跨中心与未归属仍然是 out_of_center。
	if !domAllowed(sc, res.Dom) || (res.Dom == "" && !sc.AllDomains()) {
		return newDeny(DenyOutOfCenter, business, res.Dom, TargetResource, uitoa(res.ID))
	}
	if sc.RoleIn(res.Dom) != RoleField {
		return nil
	}
	userID := FieldUserID(sc)
	if userID == "" {
		// 没有用户 id 就没有身份可判 —— 取严（拒绝）。
		return newDeny(DenyOutOfScanScope, business, res.Dom, TargetResource, uitoa(res.ID))
	}
	repo, ok := s.dep.Resources.(FieldVisibilityRepo)
	if !ok || repo == nil {
		// 端口没实现单行判定 = 装配缺陷。**不能**因此放行（那会让隔离静默失效），
		// 也不能报 500（现场看到的会是"平台坏了"）—— 报 not_wired 让装配缺陷
		// 在联调期就暴露，而不是上线后变成一条越权。
		return fmt.Errorf("%w: mechops.field_visibility_not_wired", errs.ErrNotWiredYet)
	}
	// T-51 P1-4 ①：单行判定也把授权中心集合下推（doms 为 nil = 超管，不限）。
	// 这一句防的是"F 在非授权中心扫过的设备"：`last_scanned_by` 是跨中心的，
	// 只靠"我扫过"这一条就能打开 C 中心的设备卡 —— 列表被 dom 谓词挡住了，
	// 单行没有的话就是"列表看不到、详情能打开"。
	visible, err := repo.FieldVisibleResourceID(ctx, res.ID, userID, domPushdown(sc))
	if err != nil {
		return err
	}
	if visible {
		return nil
	}
	return newDeny(DenyOutOfScanScope, business, res.Dom, TargetResource, uitoa(res.ID))
}
