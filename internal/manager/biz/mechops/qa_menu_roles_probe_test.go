package mechops

// ---------------------------------------------------------------------------
// QA 独立验证（严过关）：机电运维菜单与 PRD-001 附录 C 对齐
//
// 这一组不复制 permissions_menu_test.go 的常量，而是**另抄一份附录 C 的清单**
// 当输入 —— 抄第二遍是刻意的摩擦：实现改错时，两份独立清单才会打架。
//
//	① TestQAMenuIsAppendixCExactly：全体菜单 == 附录 C 的 14 页 + h5（顺序逐条）。
//	② TestQAMenuNoOutlawedModule：附录 C 之外的 7 个模块一条菜单都不许有。
//	③ TestQAMenuFieldRoleStillThreeItems：F（现场技师）仍只看到 h5 / orders /
//	   inspection 三件事 —— 这是既有裁定，对齐不许把它冲掉。
//	④ TestQAMenuRoleVisibilitySnapshot：记录五个角色各自可见的路径，供人工核对。
// ---------------------------------------------------------------------------

import (
	"context"
	"sort"
	"testing"
)

// qaAppendixCPaths 是 PRD-001 附录 C 的 14 个页面路由，按附录编号排序。
var qaAppendixCPaths = []string{
	"/mechops/overview",
	"/mechops/screen",
	"/mechops/resources",
	"/mechops/functional-assets",
	"/mechops/sites",
	"/mechops/collect",
	"/mechops/alerts",
	"/mechops/orders",
	"/mechops/inspection",
	"/mechops/spare",
	"/mechops/knowledge",
	"/mechops/performance",
	"/mechops/reports",
	"/mechops/settings",
}

// qaOutlawedPaths 是附录 C 之外、本轮被删掉页面与入口的 7 个模块。
var qaOutlawedPaths = []string{
	"/mechops/types",
	"/mechops/contracts",
	"/mechops/rules",
	"/mechops/diagnosis",
	"/mechops/ledger-checks",
	"/mechops/audit",
	"/mechops/views",
}

func TestQAMenuIsAppendixCExactly(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}

	if len(view.Menu) != len(qaAppendixCPaths)+1 {
		t.Fatalf("菜单 = %d 条，want %d（附录 C 的 14 页 + h5）",
			len(view.Menu), len(qaAppendixCPaths)+1)
	}
	for i, want := range qaAppendixCPaths {
		if view.Menu[i].Path != want {
			t.Errorf("菜单第 %d 条 = %q，want %q", i+1, view.Menu[i].Path, want)
		}
	}
	if got := view.Menu[len(qaAppendixCPaths)].Path; got != "/mechops/h5" {
		t.Errorf("菜单第 15 条 = %q，want /mechops/h5", got)
	}
}

func TestQAMenuNoOutlawedModule(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	for _, bad := range qaOutlawedPaths {
		for _, item := range view.Menu {
			if item.Path == bad {
				t.Errorf("菜单里还有超纲的 %q（key=%s）：页面已删，这是死入口", bad, item.Key)
			}
		}
	}
}

func TestQAMenuFieldRoleStillThreeItems(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), Scope{UserID: 1, Role: RoleField})
	if err != nil {
		t.Fatalf("PermissionsMe(F): %v", err)
	}
	var visible []string
	for _, item := range view.Menu {
		if item.CanRead {
			visible = append(visible, item.Path)
		}
	}
	sort.Strings(visible)
	want := []string{"/mechops/h5", "/mechops/inspection", "/mechops/orders"}
	if len(visible) != len(want) {
		t.Fatalf("F 可见菜单 = %v，want %v", visible, want)
	}
	for i := range want {
		if visible[i] != want[i] {
			t.Fatalf("F 可见菜单 = %v，want %v", visible, want)
		}
	}
}

// TestQAMenuRoleVisibilitySnapshot 只记录五个角色各自可见的条数与路径，
// 便于人工核对「菜单收敛没有连带改变某个角色的可见面」。
func TestQAMenuRoleVisibilitySnapshot(t *testing.T) {
	svc := New(Options{})
	roles := []string{RoleAdmin, RoleOperator, RoleSection, RoleViewer, RoleField}
	for _, role := range roles {
		view, err := svc.PermissionsMe(context.Background(), Scope{UserID: 1, Role: role})
		if err != nil {
			t.Fatalf("PermissionsMe(%s): %v", role, err)
		}
		var visible []string
		for _, item := range view.Menu {
			if item.CanRead {
				visible = append(visible, item.Path)
			}
		}
		sort.Strings(visible)
		t.Logf("%s: %d 条可见 %v", role, len(visible), visible)
	}
}
