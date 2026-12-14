package mechops

// ---------------------------------------------------------------------------
// T-51 独立验证（QA）：D-4 的"两个方向"在**读面**上是否都成立
//
// multicentre_role_test.go 已经钉住了三处（领件 / 建档 / 派单）。这里补的是它
// 没覆盖的两类：
//
//	工单详情（requireOrderAccess）—— 只验"B 中心被拦"是不够的，
//	  最常见的误伤方向是"A 中心的管理员也被拦"；
//	列表谓词（OrderListQuery / ResourceQueryForField）—— 混合角色必须生成
//	  复合谓词，而不是"整会话当成 F"（那会把 A 中心的单也收窄）。
// ---------------------------------------------------------------------------

import (
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestQAOrderAccessMixedRoleBothDirections 分别验"该过的过"与"该拦的拦"。
func TestQAOrderAccessMixedRoleBothDirections(t *testing.T) {
	sc := mixedScope(7001) // A 中心 S + B 中心 F
	other := uint64(9999)
	mine := sc.UserID

	cases := []struct {
		name  string
		order *mechops.WorkOrder
		want  string // "" = 放行；否则期望的 deny_code
	}{
		{"A 中心别人的单 → 我是 A 的 S，放行", &mechops.WorkOrder{ID: 1, Dom: "dom-a", AssigneeID: &other}, ""},
		{"B 中心别人的单 → 我是 B 的 F，403", &mechops.WorkOrder{ID: 2, Dom: "dom-b", AssigneeID: &other}, string(DenyOutOfAssignee)},
		{"B 中心我自己的单 → 放行", &mechops.WorkOrder{ID: 3, Dom: "dom-b", AssigneeID: &mine}, ""},
		{"B 中心未派单 → 放行（未派单不是别人的单，T-54 已知残留）", &mechops.WorkOrder{ID: 4, Dom: "dom-b"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := requireOrderAccess(sc, c.order, ActionOrderDetailRead)
			if c.want == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil —— 混合角色被误拦（比漏拦更常见）", err)
				}
				return
			}
			if err == nil {
				t.Fatal("err = nil, want 403")
			}
			var deny *DenyError
			if !asDeny(err, &deny) {
				t.Fatalf("err = %T(%v), want *DenyError", err, err)
			}
			if string(deny.Code) != c.want {
				t.Fatalf("deny_code = %q, want %q", deny.Code, c.want)
			}
			if deny.TargetType != TargetWorkOrder || deny.TargetID != "2" {
				t.Fatalf("target = %s/%s, want work_order/2", deny.TargetType, deny.TargetID)
			}
		})
	}
}

// TestQAOrderListQueryMixedRoleKeepsTheOtherCentreOpen 是"列表两个方向"。
//
// 期望形状（设计 §4.7.2）：非 F 中心走 dom 谓词、F 中心额外叠 assignee 谓词，
// 所以 FieldDoms 必须**恰好等于**"我是 F 的那些中心"，且 AssigneeID 只由
// F 那一半驱动。写成"整会话 AssigneeID=me"会让他在 A 中心只看得到自己的单
// —— 那是把 S 那一半能力砍掉。
func TestQAOrderListQueryMixedRoleKeepsTheOtherCentreOpen(t *testing.T) {
	sc := mixedScope(7001)
	q := OrderListQuery(sc, Page{}, OrderListFilter{})

	if len(q.Domains) != 2 {
		t.Fatalf("Domains = %v, want 两个中心都在（可见面不该被裁）", q.Domains)
	}
	if len(q.FieldDoms) != 1 || q.FieldDoms[0] != "dom-b" {
		t.Fatalf("FieldDoms = %v, want [dom-b]（只有 F 的那个中心参与行级收窄）", q.FieldDoms)
	}
	if q.AssigneeID != sc.UserID {
		t.Fatalf("AssigneeID = %d, want %d", q.AssigneeID, sc.UserID)
	}

	// 纯 F（单值回落）的形状必须与改动前逐字节一致：只给 AssigneeID，不给 FieldDoms。
	pure := Scope{UserID: 7001, Role: RoleField}
	pq := OrderListQuery(pure, Page{}, OrderListFilter{})
	if pq.AssigneeID != 7001 || len(pq.FieldDoms) != 0 {
		t.Fatalf("纯 F 查询 = AssigneeID %d / FieldDoms %v，want 7001 / 空", pq.AssigneeID, pq.FieldDoms)
	}

	// 非 F：一个谓词都不加。
	section := Scope{UserID: 7001, Domains: []string{"dom-a"}, MechopsRoles: map[string]string{"dom-a": RoleSection}}
	sq := OrderListQuery(section, Page{}, OrderListFilter{})
	if sq.AssigneeID != 0 || len(sq.FieldDoms) != 0 {
		t.Fatalf("S 的查询被加了行级谓词：AssigneeID=%d FieldDoms=%v", sq.AssigneeID, sq.FieldDoms)
	}
}

// TestQAResourceQueryMixedRole 是设备列表的同一条口径。
func TestQAResourceQueryMixedRole(t *testing.T) {
	sc := mixedScope(7001)
	q := ResourceQueryForField(sc, ResourceQuery{Domains: []string{"dom-a", "dom-b"}})
	if len(q.FieldDoms) != 1 || q.FieldDoms[0] != "dom-b" {
		t.Fatalf("FieldDoms = %v, want [dom-b]", q.FieldDoms)
	}
	if q.FieldUserID != "7001" {
		t.Fatalf("FieldUserID = %q, want 7001", q.FieldUserID)
	}

	// 超管 + 混合角色：FieldDoms 必须被忽略（否则超管被自己的 F 中心限制住）。
	super := mixedScope(7001)
	super.IsSuperuser = true
	sq := ResourceQueryForField(super, ResourceQuery{})
	if len(sq.FieldDoms) != 0 {
		t.Fatalf("超管的 FieldDoms = %v, want 空（AllDomains 时行级只看 FieldUserID）", sq.FieldDoms)
	}
}

// TestQAMixedRoleIsNotAFieldSession：混合角色走 PC，菜单不该被裁成 3 项。
func TestQAMixedRoleIsNotAFieldSession(t *testing.T) {
	if got := mixedScope(7001).IsFieldScope(); got {
		t.Fatal("混合角色被判成了纯现场会话：菜单会被裁成 3 项，A 中心的 PC 能力整片消失")
	}
	if !mixedScope(7001).fieldRestricted() {
		t.Fatal("混合角色 fieldRestricted() = false：巡检 run 那类没有中心列的资源会失去行级守卫")
	}
}

// asDeny 是 errors.As 的薄包装，避免本文件为了一个断言引入 errors 的别名冲突。
func asDeny(err error, target **DenyError) bool {
	for err != nil {
		if d, ok := err.(*DenyError); ok {
			*target = d
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// TestQAInspectionRunGates 覆盖巡检 run 的两条写面（合并 / 报告）。
//
// run 与计划都**没有中心列**（P1 才补 dom），所以判据是 fieldRestricted()：
// 只要调用者在**任一**中心是 F，就只认自己执行的 run。取宽会让 B 中心的 F
// 合并 A 中心任何人跑的巡检 —— 而合并直接改结论。
func TestQAInspectionRunGates(t *testing.T) {
	sc := mixedScope(7001) // A 中心 S + B 中心 F
	other := uint64(9999)
	mine := sc.UserID

	cases := []struct {
		name string
		run  *mechops.InspectionRun
		want bool // true = 放行
	}{
		{"别人执行的 run → 403", &mechops.InspectionRun{ID: 11, ExecutorID: &other}, false},
		{"我自己执行的 run → 放行", &mechops.InspectionRun{ID: 12, ExecutorID: &mine}, true},
		{"无人认领的 run（调度开的一轮）→ 放行", &mechops.InspectionRun{ID: 13}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, err := range []error{
				requireInspectionRunAccess(sc, c.run, ActionInspectionRunMerge),
				requireInspectionRunAccess(sc, c.run, ActionInspectionRunReport),
			} {
				if c.want && err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if !c.want {
					if err == nil {
						t.Fatal("err = nil, want 403")
					}
					if !errors.Is(err, errs.ErrForbidden) {
						t.Fatalf("err = %v, want errs.ErrForbidden", err)
					}
				}
			}
		})
	}

	// 非 F 会话（纯 S）：判据完全不生效（反向断言：别把隔离做宽）。
	section := Scope{UserID: 7001, Domains: []string{"dom-a"},
		MechopsRoles: map[string]string{"dom-a": RoleSection}}
	if err := requireInspectionRunAccess(section, &mechops.InspectionRun{ID: 14, ExecutorID: &other}, ActionInspectionRunMerge); err != nil {
		t.Fatalf("S 碰别人执行的 run err = %v, want nil（S 的既有行为不许变）", err)
	}
	// 纯 F（单值回落，off 档 / H5 会话的形态）必须拦。
	pure := Scope{UserID: 7001, Role: RoleField}
	if err := requireInspectionRunAccess(pure, &mechops.InspectionRun{ID: 15, ExecutorID: &other}, ActionInspectionRunMerge); err == nil {
		t.Fatal("纯 F 会话没拦住别人执行的 run")
	}
}
