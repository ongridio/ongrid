package mechops

// ---------------------------------------------------------------------------
// T-54 独立验证（QA）：绩效与报表那两条是**具名的**那两条
//
// 2026 按 PRD-001 附录 C 对齐后菜单是 15 条（14 个页面 + h5），本用例守的
// 那两条（/mechops/performance、/mechops/reports）仍在，位次在附录 C 的 12 / 13。
//
// 为什么另开一条：qa_s3d_diag_independent_test.go 里的
// TestQAS3DMenuUnchangedAndNoNewEntries 只钉「15 条」+「不出现 AI 评测/异常检测」。
// 那两条断言对下面这个改法是瞎的：
//
//	把 /mechops/performance 那条删掉、再随便加一条别的（比如把 settings 复制
//	一份换个 path）—— 仍然是 15 条，也仍然没有 ai:eval/anomaly。
//
// 所以这里钉的是「绩效与报表两条各自在，而且它们是 A/S 专属读键」：
//
//	① 15 条（PRD-001 附录 C 的 14 个页面 + 不在侧栏的 h5），且两条路径各自只有
//	   一条（重复登记会让 CanRead 取到第一条的答案）；
//	② 两条的 obj_act 都是 mechops:performance:list（**读**端点那条键）；
//	③ 两条的 can_write 必须是 false —— 键面冻结在 45、没有 performance:write，
//	   所以 permissions_uc 的推导式算出来的是一个不存在的键。
//	   这条同时**钉住绩效页不能靠 menuCanWrite 门按钮**这个判断：
//	   can_write 恒 false，页面若照它判，管理员的"锁定该周期"按钮会消失。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
)

func TestQAT54MenuGrewByExactlyThePerformanceAndReportsPages(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.Menu) != 15 {
		t.Fatalf("菜单 = %d 条，want 15（PRD-001 附录 C 的 14 个页面 + 不在侧栏的 h5）", len(view.Menu))
	}

	want := map[string]string{
		"/mechops/performance": "mechops:performance:list",
		"/mechops/reports":     "mechops:performance:list",
	}
	seen := map[string]int{}
	for _, item := range view.Menu {
		seen[item.Path]++
		objAct, isNew := want[item.Path]
		if !isNew {
			continue
		}
		if item.ObjAct != objAct {
			t.Errorf("%s 的 obj_act = %q，want %q（入口可见必须等于读端点会接受你）",
				item.Path, item.ObjAct, objAct)
		}
		// 超管持有闭集里所有键 → can_read 必须为 true；为 false 就说明
		// obj_act 指向了一个没人挂的键。
		if !item.CanRead {
			t.Errorf("%s 对超管 can_read = false：obj_act %q 没有任何角色持有", item.Path, item.ObjAct)
		}
		// can_write 恒 false 是**现状的形状**，不是缺陷：菜单项的写键由
		// "obj_act 去掉 :list + :write" 推导，而 mechops:performance:write
		// 不在 45 键闭集里（TestGateNumbers 会守住键面）。
		// 这个 false 正是「绩效/报表页不能用 menuCanWrite 门按钮」的原因。
		if item.CanWrite {
			t.Errorf("%s 的 can_write 竟然为 true —— 说明闭集里长出了 %q，"+
				"而键面冻结在 45", item.Path, "mechops:performance:write")
		}
	}
	for path := range want {
		if seen[path] != 1 {
			t.Errorf("菜单里 %q 出现 %d 次，want 恰好 1 次", path, seen[path])
		}
	}
}

// TestQAT54PerformanceKeyIsAdminAndSectionOnly 钉住 PRD P0-3.1/3.2 的键侧事实：
// 绩效/报表的读键只有 A 与 S 持有，D / V / F 一个都没有。
//
// 键面（45 键）与角色归属都在 internal/pkg/mechopsperm，那里有自己的用例；
// 这一条的价值是把"V 看不见绩效"落在**这一页的门禁键**上：如果哪天
// performance:list 被下沉给 V，本用例会红 —— 而前端的整页 403 用例不会
// （它喂的是自己编的 permissions payload，永远不会知道后端把键给了谁）。
func TestQAT54PerformanceKeyIsAdminAndSectionOnly(t *testing.T) {
	svc := New(Options{})
	for _, role := range []string{RoleAdmin, RoleOperator, RoleSection, RoleViewer, RoleField} {
		view, err := svc.PermissionsMe(context.Background(), Scope{
			UserID: 9, Role: role, Domains: []string{"dom:G3"},
		})
		if err != nil {
			t.Fatalf("PermissionsMe(%s): %v", role, err)
		}
		hasKey := false
		for _, objs := range view.Objs {
			if objs == "mechops:performance:list" {
				hasKey = true
			}
		}
		wantKey := role == RoleAdmin || role == RoleSection
		if hasKey != wantKey {
			t.Errorf("角色 %s：持有 mechops:performance:list = %v，want %v", role, hasKey, wantKey)
		}
		// 菜单项跟着走：持键的人看得见入口，不持键的人连入口都没有。
		for _, item := range view.Menu {
			if item.Path != "/mechops/performance" && item.Path != "/mechops/reports" {
				continue
			}
			if item.CanRead != wantKey {
				t.Errorf("角色 %s：%s 的 can_read = %v，want %v", role, item.Path, item.CanRead, wantKey)
			}
		}
	}
}
