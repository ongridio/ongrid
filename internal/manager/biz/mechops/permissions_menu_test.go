package mechops

// ---------------------------------------------------------------------------
// T-43：菜单与侧栏的集合一致性
//
// 这一条防的**不是**某个具体的越权，而是一类静默失效：
//
//	`menuCanRead` (web/src/store/mechopsPermissions.ts:132) 对"payload 里没提到
//	的路径"是 **fail-open**（返回 true）。它的理由是"新页面先上、后端后认"，
//	代价则是：**后端菜单漏一条 → 那个入口对全部角色都显示，点进去 403**。
//
// T-43 之前正是这样漏了 4 条（contracts / functional-assets / ledger-checks /
// spare），而三种角色看到的是"一个正常的菜单 + 点进去没权限"。这类缺陷在任何
// 单点测试里都不会红 —— 只有"两个集合比一比"才会。
//
// 为什么把侧栏路径**抄成常量**而不是去解析 TSX：Go 测试读不到 SPA 的组件树，
// 而"改侧栏时这条要一起改"本身就是要表达的约束 —— 常量放这里，侧栏加一项忘了
// 补菜单，这条立刻红，而人必须在两个地方各写一次才会绿。这是刻意的摩擦。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
)

// sidebarMechopsPaths 是 SPA 侧栏「机电运维」分组的路径清单，
// 与 web/src/components/Sidebar.tsx 的 mechopsItems 一一对应（顺序也一致）。
//
// **改侧栏就要改这里** —— 这条清单是测试的输入，不是实现的副本。
var sidebarMechopsPaths = []string{
	"/mechops/screen",
	"/mechops/overview",
	"/mechops/sites",
	"/mechops/resources",
	"/mechops/functional-assets",
	"/mechops/types",
	"/mechops/contracts",
	"/mechops/collect",
	"/mechops/alerts",
	"/mechops/rules",
	"/mechops/diagnosis",
	"/mechops/orders",
	"/mechops/inspection",
	"/mechops/spare",
	"/mechops/ledger-checks",
	"/mechops/audit",
	"/mechops/views",
	// T-52：系统设置页（运行开关 / 通知渠道 / 数据保留）。
	"/mechops/settings",
	// T-45：知识库（检索框 + 引用 + 拒答态）。
	"/mechops/knowledge",
	// T-54：绩效评价（五维矩阵 / 锁定 / 导出）与周期报表（排期 / 跑批 / 重发）。
	// 两条都只有 mechops:performance:list（A/S 专属），所以 V/D/F 的侧栏不显示
	// 入口、直连 URL 由 MechopsPageGuard 画整页 403。
	"/mechops/performance",
	"/mechops/reports",
}

// menuPathsWithoutSidebar 是"在后端菜单里、但不在桌面侧栏里"的那几条。
//
// 目前只有 `/mechops/h5`：现场端是全屏页（无 Layout、无侧栏），它的入口在企微
// 里而不是桌面菜单上，但**仍然需要一条菜单项** —— 否则 `menuCanRead` 对它也是
// fail-open，任何角色都会"看得到"一个自己打不开的现场端入口。
//
// 这个例外集合刻意写成显式清单：以后再有"菜单里有、侧栏里没有"的路径，必须
// 在这里登记理由，而不是让断言悄悄放过。
var menuPathsWithoutSidebar = map[string]string{
	"/mechops/h5": "现场端是全屏页，不在桌面侧栏；入口由企微下发",
}

func TestMenuCoversEverySidebarEntry(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	inMenu := make(map[string]MenuItem, len(view.Menu))
	for _, item := range view.Menu {
		if item.Path == "" || item.ObjAct == "" {
			t.Fatalf("菜单项缺 path 或 obj_act：%+v", item)
		}
		if _, dup := inMenu[item.Path]; dup {
			t.Fatalf("菜单里 %q 出现两次", item.Path)
		}
		inMenu[item.Path] = item
	}

	// ① 侧栏里的每一条都必须在后端菜单里。
	//    漏一条 = 那个入口对**所有角色**都显示（fail-open），点进去 403。
	for _, path := range sidebarMechopsPaths {
		if _, ok := inMenu[path]; !ok {
			t.Fatalf("侧栏有 %q 但后端菜单里没有：menuCanRead 对它 fail-open，"+
				"于是所有角色都看见一个打不开的入口", path)
		}
	}

	// ② 后端菜单里的每一条（除登记过的例外）都必须在侧栏里。
	//    多一条 = 一条"谁也用不上"的授权说明，而 /permissions/me 是它的唯一读者。
	inSidebar := make(map[string]bool, len(sidebarMechopsPaths))
	for _, path := range sidebarMechopsPaths {
		inSidebar[path] = true
	}
	for path := range inMenu {
		if inSidebar[path] {
			continue
		}
		if reason, ok := menuPathsWithoutSidebar[path]; ok {
			if reason == "" {
				t.Fatalf("例外 %q 必须写清理由", path)
			}
			continue
		}
		t.Fatalf("后端菜单有 %q 但侧栏里没有（也不在 menuPathsWithoutSidebar 里）", path)
	}
}

// TestMenuItemsNameARealReadKey 钉住"入口可见 == 它的读端点会接受你"。
//
// `can_read` 的诚实性全靠菜单项的 ObjAct 就是该页**读端点**的守卫键：写成写键，
// 会把"能看不能改"的角色整页藏掉；写成一个不存在的键，那个入口对所有角色都不可见
// （can_read 恒 false），比 fail-open 更难发现。
func TestMenuItemsNameARealReadKey(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	for _, item := range view.Menu {
		if !containsString(allObjActs, item.ObjAct) {
			t.Fatalf("%s 的 obj_act %q 不在闭集里：can_read 会恒为 false，"+
				"这个入口对谁都不显示", item.Path, item.ObjAct)
		}
		// T-52：登记过的"只有写键、没有读键"的页面跳过读类分桶检查。
		// 例外的判据不是"我懒得改"，而是 permissions_uc.go 的
		// menuWriteKeyAsReadKey 里逐条写清理由的那张表 —— 与
		// menuPathsWithoutSidebar 同一形状：例外必须具名 + 有理由。
		if reason, ok := menuWriteKeyAsReadKey[item.Key]; ok {
			if reason == "" {
				t.Fatalf("%s 登记在 menuWriteKeyAsReadKey 里但没写理由", item.Path)
			}
			continue
		}
		// 菜单门禁必须是**读**类键。判据不自己发明，直接用 actFor 的分桶 ——
		// 它是"这个 obj:act 在 casbin 里算读还是写"的唯一映射，路由守卫也用它。
		//
		// 不用 `strings.HasSuffix(..., ":list")`：`:use`（h5:use）、`:view`
		// （screen:view）都是读键却不以 :list 结尾。用后缀判断会把现场端入口判红，
		// 而它恰恰是对的（/h5/devices/{code} 的守卫就是 h5:use）。
		if actFor(item.ObjAct) == "write" {
			t.Fatalf("%s 的门禁键 %q 是写类键：用它会让能读不能写的角色整页隐藏",
				item.Path, item.ObjAct)
		}
	}
}
