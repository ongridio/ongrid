package mechops

// ---------------------------------------------------------------------------
// T-51 / D-4：同一人在不同中心有不同角色（A 中心 S + B 中心 F）
//
// 这两条是 D-4 里**唯一需要新增逻辑而不只是换判据**的两处（设计 §4.7.1
// #9 / #10），所以每条都按"同一份 scope，两个中心，一个过一个是 403"来断言：
// 只测"混合角色被拦"会漏掉"混合角色被误拦"，而后者是多角色最常见的误伤方向。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// mixedScope 是"张工"：A 中心路段管理员（S）+ B 中心现场技师（F）。
func mixedScope(userID uint64) Scope {
	return Scope{
		UserID:   userID,
		UserName: "张工",
		Domains:  []string{"dom-a", "dom-b"},
		MechopsRoles: map[string]string{
			"dom-a": RoleSection,
			"dom-b": RoleField,
		},
	}
}

// TestCheckIssueActorMixedRole 是 §4.7.1 #9 的验收：他在 B 中心的单上领件 403，
// 在 A 中心的单上（哪怕是别人的单）可以领 —— 因为他在 A 中心是管理员。
func TestCheckIssueActorMixedRole(t *testing.T) {
	sc := mixedScope(7001)
	other := uint64(9999)
	mine := sc.UserID

	cases := []struct {
		name  string
		order *mechops.WorkOrder
		want  bool // true = 允许
	}{
		{
			name:  "A 中心别人的单：他是 A 的管理员，允许",
			order: &mechops.WorkOrder{Dom: "dom-a", AssigneeID: &other},
			want:  true,
		},
		{
			name:  "B 中心别人的单：他在 B 是 F，403",
			order: &mechops.WorkOrder{Dom: "dom-b", AssigneeID: &other},
			want:  false,
		},
		{
			name:  "B 中心自己的单：F 可以领自己的",
			order: &mechops.WorkOrder{Dom: "dom-b", AssigneeID: &mine},
			want:  true,
		},
		{
			name:  "B 中心无人认领的单：F 也不行（与纯 F 同口径）",
			order: &mechops.WorkOrder{Dom: "dom-b"},
			want:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkIssueActor(sc, tc.order)
			if tc.want && err != nil {
				t.Fatalf("err = %v, want nil（不该误拦）", err)
			}
			if !tc.want {
				if err == nil {
					t.Fatal("err = nil, want 403（B 中心的越界领件必须拦住）")
				}
				if !errsIsForbidden(err) {
					t.Fatalf("err = %v, want errs.ErrForbidden", err)
				}
			}
		})
	}

	// 纯 F 会话（单值回落）的既有行为一个字都不变：全拦。
	pure := Scope{UserID: 7001, Role: RoleField}
	if err := checkIssueActor(pure, &mechops.WorkOrder{Dom: "dom-a", AssigneeID: &other}); err == nil {
		t.Fatal("纯 F 会话没拦住他人的单（既有行为被改坏了）")
	}
	// order == nil 的早退也保持不变（既有调用方依赖它）。
	if err := checkIssueActor(sc, nil); err != nil {
		t.Fatalf("order == nil 时 err = %v, want nil", err)
	}
}

// TestCreateTechnicianMixedRole 是 §4.7.1 #10 的验收：他为 A 中心的站点建档 200，
// 为 B 中心 403。顺序也有断言：纯 F 会话仍然先拿到 403（错误码优先级不变）。
func TestCreateTechnicianMixedRole(t *testing.T) {
	h := newTechnicianHarness(t)
	ctx := context.Background()

	// A 中心（site 30 → dom-a）：他是 S，可以建档。
	in := createInput(2001)
	in.HomeSiteID = 30
	if _, err := h.svc.CreateTechnician(ctx, mixedScope(7001), in); err != nil {
		t.Fatalf("A 中心建档 err = %v, want nil（他是 A 的 S）", err)
	}

	// B 中心（site 90 → dom-b）：他在那里是 F，403。
	in = createInput(2002)
	in.HomeSiteID = 90
	_, err := h.svc.CreateTechnician(ctx, mixedScope(7001), in)
	if err == nil {
		t.Fatal("B 中心建档被允许了：F 中心的写面守卫失效")
	}
	if !errsIsForbidden(err) {
		t.Fatalf("err = %v, want errs.ErrForbidden", err)
	}

	// 纯 F 会话仍然在最前面就 403：**错误码优先级不变**（不是先被 user_id /
	// home_site 校验拒成 400）。
	pure := Scope{UserID: 7001, Role: RoleField, Domains: []string{"dom-a"}}
	bad := createInput(0) // user_id 缺失 + 纯 F：必须仍是 403 而不是 400
	bad.HomeSiteID = 30
	if _, err := h.svc.CreateTechnician(ctx, pure, bad); !errsIsForbidden(err) {
		t.Fatalf("纯 F 的错误码 = %v, want 403（早期守卫必须在参数校验之前）", err)
	}
}

// TestAssignOrderMixedRole 覆盖 §4.7.1 #1：派单的自领约束按**工单所在中心**判。
// A 中心是 S 的人可以给别人派 A 中心的单；B 中心是 F 的人只能派给自己。
func TestAssignOrderMixedRole(t *testing.T) {
	h := newDispatchHarness(t)
	ctx := context.Background()
	sc := mixedScope(7001)
	sc.Domains = []string{"dom-a", "dom-b"}
	// 自领要求调用方自己也有档案（派单先解析目标技术员，再解析驻地站点），
	// 所以给"张工"补一条：驻地 TUN-A（site 30 → dom-a / SEC-1）。
	h.techs.add(&mechops.Technician{
		UserID: sc.UserID, Name: "张工", TeamCode: "TUN-A-9", HomeSiteID: 30,
		SkillsJSON: `{"resource_types":["camera"],"fault_families":["unreachable"]}`,
		OnDuty:     true,
	})

	// A 中心（order 1 在 dom-a）派给李强：允许（他是 A 的 S）。
	if _, err := h.svc.AssignOrder(ctx, sc, h.order.ID, techLi, ""); err != nil {
		t.Fatalf("A 中心代派 err = %v, want nil（他在 A 是 S）", err)
	}

	// 同一份 scope 造一张 B 中心的单，派给别人：403（他在 B 是 F）。
	bOrder := &mechops.WorkOrder{
		ID: 2, OrderNo: "MO-2", Title: "B 中心摄像机离线", LevelCode: mechops.LevelP2,
		Status: mechops.OrderPending, PrimaryResourceID: h.order.PrimaryResourceID,
		SectionCode: "SEC-1", SiteCode: "TUN-A", Dom: "dom-b",
		ReviewJSON: "{}", ResourceIDsJSON: "[]", ImpactScopeJSON: "{}",
		AttachmentsJSON: "[]", PropsJSON: "{}",
	}
	h.orders.orders[bOrder.ID] = bOrder
	_, err := h.svc.AssignOrder(ctx, sc, bOrder.ID, techLi, "")
	if err == nil {
		t.Fatal("B 中心代派被允许了：F 中心的自领约束失效")
	}
	if !errsIsForbidden(err) {
		t.Fatalf("err = %v, want errs.ErrForbidden", err)
	}
	// B 中心派给自己：**角色守卫放行**（自领是允许的）。
	//
	// 这里不断言 err == nil：他的驻地站点在 A 中心，派单的跨中心校验会以
	// dispatch_cross_section 拒掉（与角色无关的数据一致性检查）。要证明的是
	// 角色守卫没有误拦 —— 那才是本用例的对象。
	if _, err := h.svc.AssignOrder(ctx, sc, bOrder.ID, sc.UserID, ""); errsIsForbidden(err) {
		t.Fatalf("B 中心自领被 403 拦了：角色守卫把自领也拦住了（err=%v）", err)
	}
}

// errsIsForbidden 判断一个错误是否 403。两条生产路径都实现 errs 哨兵语义
// （fmtForbidden() 与 fmt.Errorf("%w: mechops.forbidden", errs.ErrForbidden)），
// 所以 errors.Is 就够。
func errsIsForbidden(err error) bool {
	return err != nil && errors.Is(err, errs.ErrForbidden)
}
