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
// T-43 之前正是这样漏了 4 条（数据契约 / functional-assets / 台账抽检 / spare），
// 而三种角色看到的是"一个正常的菜单 + 点进去没权限"。这类缺陷在任何单点测试里
// 都不会红 —— 只有"两个集合比一比"才会。
//
// 2026 对齐之后，这条测试还多守一件事：**附录 C 之外的模块不许回到菜单里**
// （它们没有页面，回来就是死入口）。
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
//
// 2026 对齐：清单从 21 条收敛到 **14** 条，严格等于 PRD-001 附录 C 的页面路由
// （overview / screen / resources / functional-assets / sites / collect / alerts /
// orders / inspection / spare / knowledge / performance / reports / settings）。
// 附录 C 之外的 7 个模块（类型与指标 / 数据契约 / 告警规则 / 故障定位 / 台账
// 抽检 / 日志留痕 / 视图模板）的页面、路由、侧栏入口与后端菜单项一起删掉了 ——
// 它们的 REST 端点与权限键仍在，只是不再占导航位置。
var sidebarMechopsPaths = []string{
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

// TestMenuMatchesAppendixCExactly 钉住 PRD-001 附录 C 的 14 个页面。
//
// 上一条（TestMenuCoversEverySidebarEntry）守的是「菜单 == 侧栏」；这一条守的
// 是「菜单 == 附录 C」。两者缺一不可：
//
//	只守"菜单 == 侧栏"，两边一起多出第 15 个页面也不会红；
//	只守"菜单 == 附录 C"，侧栏漏了哪一条也不会红。
//
// 三件事一起断：**条数 15（14 页 + h5）**、**14 页的路径集合与顺序**、
// **附录 C 之外的 7 个模块不再有任何菜单项**。最后一条不是"清理记录"——
// 那 7 个模块的页面已经删了，菜单项若回来就是一条点进去 404 的死入口。
func TestMenuMatchesAppendixCExactly(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}

	// 附录 C 的 14 个页面，按附录编号排序。
	appendixC := []string{
		"/mechops/overview",          // #1 总览
		"/mechops/screen",            // #2 一屏统管
		"/mechops/resources",         // #3 设备台账
		"/mechops/functional-assets", // #4 功能体
		"/mechops/sites",             // #5 点位
		"/mechops/collect",           // #6 采集
		"/mechops/alerts",            // #7 告警与症状
		"/mechops/orders",            // #8 工单
		"/mechops/inspection",        // #9 巡检
		"/mechops/spare",             // #10 备件与库存
		"/mechops/knowledge",         // #11 知识
		"/mechops/performance",       // #12 绩效
		"/mechops/reports",           // #13 报表
		"/mechops/settings",          // #14 设置
	}

	if len(view.Menu) != len(appendixC)+1 {
		t.Fatalf("菜单 = %d 条，want %d（附录 C 的 14 页 + 不在侧栏的 h5）",
			len(view.Menu), len(appendixC)+1)
	}

	// 前 14 条必须逐条等于附录 C 的路径与顺序；第 15 条是 h5。
	got := make([]string, 0, len(view.Menu))
	for _, item := range view.Menu {
		got = append(got, item.Path)
	}
	for i, want := range appendixC {
		if i >= len(got) {
			t.Fatalf("菜单少了第 %d 条 %q", i+1, want)
		}
		if got[i] != want {
			t.Fatalf("菜单第 %d 条 = %q，want %q（顺序必须与附录 C 一致）", i+1, got[i], want)
		}
	}
	if got[len(appendixC)] != "/mechops/h5" {
		t.Fatalf("菜单最后一条 = %q，want /mechops/h5（现场端入口，不占 PC 侧栏）",
			got[len(appendixC)])
	}

	// 附录 C 之外的 7 个模块：页面已删，菜单项也不许在。
	outlawed := []string{
		"/mechops/types",         // 类型与指标
		"/mechops/contracts",     // 数据契约
		"/mechops/rules",         // 告警规则
		"/mechops/diagnosis",     // 故障定位
		"/mechops/ledger-checks", // 台账抽检
		"/mechops/audit",         // 日志留痕
		"/mechops/views",         // 视图模板
	}
	for _, path := range outlawed {
		for _, item := range view.Menu {
			if item.Path == path {
				t.Errorf("菜单里还有附录 C 之外的 %q（%s）：页面已删，这是死入口",
					path, item.Key)
			}
		}
	}
}
