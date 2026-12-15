package mechops

// ---------------------------------------------------------------------------
// T51-08：矩阵与门禁的对测（第二半）
//
// 本文件的每一条断言都在守**一个具体的失效方式**，不是"再跑一遍单元测试"：
//
//	A. IsFieldScope() 恰好 6 处，且每一处都点名到函数 —— 守"有人把它当成
//	   行级判据塞进一个新地方"。这条比"数量对得上"强：多出来的那处如果落在
//	   OrderListQuery 之类的行级函数里，数量可能仍然对（有人删了一处换了一处），
//	   但函数名对不上。
//	B. 欠账键永不进菜单 —— 守"死入口"（P0 的真实危害不是 objs 里多个键，
//	   而是侧栏多一个点进去 403 的入口）。
//	C. 菜单里每一条 obj_act 都能被某个路由守卫接受 —— 守"入口可见但页面打不开"。
//	   这条需要路由表注入，落在 server 包的 routes_t51_gate_test.go。
// ---------------------------------------------------------------------------

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// isFieldScopeSites 是 R-12 ③ 点名表在代码里的唯一形态：**函数级**白名单。
//
// 为什么按 "文件:函数" 而不是行号：行号每次重构都会漂，漂完之后门禁只剩
// "6 == 6"，那种断言能被"删一处、加一处"蒙过去。函数名不会。设计 v1.2 的
// 点名表按「文件 + 分类」比对（行号只做导航），这一份是它的**严格细化**：
// 六处、同一分类，粒度到函数，于是"同一个文件里删一处、加一处"也拦得住。
var isFieldScopeSites = map[string]int{
	// A 类：身份守卫（"这个会话必须是现场身份"）—— 5 处
	"h5_uc.go:BindH5Device":             1, // A:h5
	"report_uc.go:ReportFaultFromField": 1, // A:report
	"report_uc.go:PreviewFieldReport":   1, // A:report
	"permissions_uc.go:PermissionsMe":   1, // A:menu
	// PRD-001 §2.4.2 的 `GET /h5/me`：`field_scope` 这一位问的正是"这个会话是
	// 不是现场会话"（身份语义），所以它登记在 A 类而不是行级判据。
	// ⚠️ 它**不是权限判据**：前端只拿它决定"写按钮是否可能出现"（§2.4.2 原话），
	// 真正的写面判据仍是键（orders:write / inspection:write）。用 IsFieldScope 当
	// 行级或键级判据是这条登记唯一可能被写歪的方向。
	"h5_uc.go:H5Me": 1, // A:h5-me
	// B 类：双守卫的"纯 F 一半"—— 2 处（另一半点名表在 §4.7.1 #9/#10）
	"spare_stock_uc.go:checkIssueActor": 1, // B:issue-dual
	"technician_uc.go:CreateTechnician": 1, // B:tech-create-dual
}

// isFieldScopeKinds 与上表**同键**，把分类写成数据。
//
// 为什么另开一张表而不是塞进结构体：两张表要能被"键集合相等"断言对上，于是
// 任何一处"删了又加"都必须两张都改 —— 一次改动要过两道手，比过一道难蒙。
var isFieldScopeKinds = map[string]string{
	"h5_uc.go:BindH5Device":             "A:h5",
	"report_uc.go:ReportFaultFromField": "A:report",
	"report_uc.go:PreviewFieldReport":   "A:report",
	"permissions_uc.go:PermissionsMe":   "A:menu",
	"h5_uc.go:H5Me":                     "A:h5-me",
	"spare_stock_uc.go:checkIssueActor": "B:issue-dual",
	"technician_uc.go:CreateTechnician": "B:tech-create-dual",
}

// TestIsFieldScopeClassificationTableIsConsistent 保证上面两张表说的是同一件事，
// 并钉住 R-12 ③ 的形状：4 处 A 类 + 2 处 B 类。
func TestIsFieldScopeClassificationTableIsConsistent(t *testing.T) {
	if len(isFieldScopeSites) != len(isFieldScopeKinds) {
		t.Fatalf("两张点名表行数不一致：sites=%d kinds=%d", len(isFieldScopeSites), len(isFieldScopeKinds))
	}
	kinds := map[string]int{}
	total := 0
	for site, kind := range isFieldScopeKinds {
		if _, ok := isFieldScopeSites[site]; !ok {
			t.Errorf("分类表里的 %s 不在位置表里", site)
		}
		kinds[kind]++
	}
	for _, n := range isFieldScopeSites {
		total += n
	}
	for site := range isFieldScopeSites {
		if _, ok := isFieldScopeKinds[site]; !ok {
			t.Errorf("位置表里的 %s 没有分类（R-12 ③ 要求 4 处 A 类 + 2 处 B 类）", site)
		}
	}
	// PRD-001 §2.4.2 加了第 7 处（h5_uc.go:H5Me，A:h5-me）：`GET /h5/me` 要回答
	// "这个会话是不是现场会话"。两处数字同时改，形状仍是「5 处 A 类 + 2 处 B 类」。
	if total != 7 {
		t.Fatalf("点名表共 %d 处，want 7", total)
	}
	if kinds["A:h5"]+kinds["A:report"]+kinds["A:menu"]+kinds["A:h5-me"] != 5 ||
		kinds["B:issue-dual"]+kinds["B:tech-create-dual"] != 2 {
		t.Fatalf("分类形状 = %v，want 5 处 A 类 + 2 处 B 类", kinds)
	}
}

// TestIsFieldScopeHasExactlySixProductionSites 是 R-12 ③ 的门禁。
//
// 它同时守两件事：
//
//	① 数量 == 6（不是 >=4、也不是 >=6）；
//	② 位置逐一点名 —— 新增一处必须在 isFieldScopeSites 里登记，而登记这个动作
//	   本身就是一次"这真的是身份守卫吗"的复核。
func TestIsFieldScopeHasExactlySixProductionSites(t *testing.T) {
	got := scanIsFieldScopeSites(t)

	for site, want := range isFieldScopeSites {
		if got[site] != want {
			t.Errorf("IsFieldScope() 在 %s 里出现 %d 次，want %d", site, got[site], want)
		}
	}
	for site, n := range got {
		if _, ok := isFieldScopeSites[site]; !ok {
			t.Errorf("IsFieldScope() 出现在未登记的位置 %s（%d 次）："+
				"行级判据请用 fieldDoms()/RoleIn(dom)，"+
				"确实属于身份守卫就先把它登记进 isFieldScopeSites 并复核分类", site, n)
		}
	}
	total := 0
	for _, n := range got {
		total += n
	}
	// 独立于 map 的第二个数字断言：即使有人把白名单整体改小，这一条仍会说
	// "生产代码里就是 6 处"。两个数字都必须对，改代码改不出绿。
	if total != 7 {
		t.Fatalf("生产代码里 IsFieldScope() 共 %d 处，want 恰好 7 处", total)
	}
}

// scanIsFieldScopeSites returns "file.go:EnclosingFunc" → call count for every
// `X.IsFieldScope()` in the package's NON-test sources.
//
// 只用 go/ast 数"调用表达式"，不 grep 字符串：注释里出现 IsFieldScope（本包有
// 十几处）不该算，而 `s.IsFieldScope()` 这种写法必须算进来。
func scanIsFieldScopeSites(t *testing.T) map[string]int {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package: %v", err)
	}
	got := map[string]int{}
	for _, pkg := range pkgs {
		for filename, file := range pkg.Files {
			base := filepath.Base(filename)
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel == nil || sel.Sel.Name != "IsFieldScope" {
						return true
					}
					got[base+":"+fn.Name.Name]++
					return true
				})
			}
		}
	}
	return got
}

// TestRowLevelHelpersAreTheOnlyLineOfDefence 钉住另一条方向：行级守卫必须调
// fieldDoms()/RoleIn(dom)/fieldRestricted()，而不是 IsFieldScope()。
//
// 判据是"行级函数体里出现过 RoleIn 或 fieldDoms/fieldRestricted"，逐个点名。
// 这三条函数是 T51-09/10/11 的全部判据，写错了不会有编译错误，只会静默放行。
func TestRowLevelHelpersAreTheOnlyLineOfDefence(t *testing.T) {
	cases := []struct {
		site    string
		mustUse []string
	}{
		{"rowlevel.go:requireOrderAccess", []string{"RoleIn"}},
		{"rowlevel.go:requireInspectionRunAccess", []string{"fieldRestricted"}},
		{"rowlevel.go:requireResourceVisible", []string{"RoleIn"}},
	}
	for _, c := range cases {
		body := readSiteBody(t, c.site)
		for _, want := range c.mustUse {
			if !strings.Contains(body, want) {
				t.Errorf("%s 没有用 %s：行级判据只能来自 fieldDoms()/RoleIn()，"+
					"换成别的（尤其 IsFieldScope）会让多中心角色的半边能力被砍掉",
					c.site, want)
			}
		}
		if strings.Contains(body, "IsFieldScope") {
			t.Errorf("%s 里出现了 IsFieldScope：它是身份判据，禁止用于行级", c.site)
		}
	}
}

// readSiteBody returns the source text of one top-level func (file:FuncName).
func readSiteBody(t *testing.T, site string) string {
	t.Helper()
	parts := strings.SplitN(site, ":", 2)
	if len(parts) != 2 {
		t.Fatalf("bad site %q", site)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, parts[0], nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", parts[0], err)
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil || fn.Name.Name != parts[1] {
			continue
		}
		start := fset.Position(fn.Pos()).Offset
		end := fset.Position(fn.End()).Offset
		src, err := os.ReadFile(parts[0])
		if err != nil {
			t.Fatalf("read %s: %v", parts[0], err)
		}
		return string(src[start:end])
	}
	t.Fatalf("%s 里找不到函数 %s", parts[0], parts[1])
	return ""
}

// TestPendingEndpointsNeverReachMenu 是 §3.3.1 ②：守"死入口"。
//
// 超管拿到的是**全部 44 键**，所以这条断言等价于"没有任何菜单项挂在欠账键上"。
// 它比 PRD 的"无端点键 ≤ 1"更贴近真实危害：objs 里多一个没人用的键是无害的，
// 侧栏多一个点进去 403 的入口不是。
func TestPendingEndpointsNeverReachMenu(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	if len(view.Menu) == 0 {
		t.Fatal("菜单是空的：这条断言会空转")
	}
	for _, item := range view.Menu {
		if owner, ok := mechopsperm.PendingEndpoints[item.ObjAct]; ok {
			t.Errorf("菜单项 %q 挂在无端点键 %q 上（欠账方 %s）", item.Key, item.ObjAct, owner)
		}
	}
}

// TestMenuObjActsOpenTheirOwnReadRoute 是"入口可见 == 页面打得开"的 biz 侧一半：
// 每个菜单项的 obj_act 必须在闭集里、且必须是读类键、且必须**真的被某个路由
// 守卫使用**（router 侧的那一半在 server 包的 TestRouteKeysCoverEveryMenuObjAct）。
//
// 为什么必须两条一起存在：只查闭集查不出"键对但没人挂"，只查路由查不出
// "挂的是写键"。
func TestMenuObjActsOpenTheirOwnReadRoute(t *testing.T) {
	svc := New(Options{})
	view, err := svc.PermissionsMe(context.Background(), superScope())
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	for _, item := range view.Menu {
		if !mechopsperm.Has(item.ObjAct) {
			t.Errorf("菜单 %q 的 obj_act %q 不在 45 键闭集里", item.Key, item.ObjAct)
		}
		// T-52：登记在 menuWriteKeyAsReadKey 里的页面跳过读类分桶（settings 域
		// 没有读键，GET /settings 自己就挂 settings:write）。例外必须具名 + 有理由。
		if reason, ok := menuWriteKeyAsReadKey[item.Key]; ok {
			if reason == "" {
				t.Errorf("菜单 %q 登记在 menuWriteKeyAsReadKey 里但没写理由", item.Key)
			}
			continue
		}
		if actFor(item.ObjAct) != "read" {
			t.Errorf("菜单 %q 的 obj_act %q 不是读类键", item.Key, item.ObjAct)
		}
		// 欠账键已经在上一条被拦住了；这里再挡一次"菜单指向一个没人挂的键"。
		if _, pending := mechopsperm.PendingEndpoints[item.ObjAct]; pending {
			t.Errorf("菜单 %q 指向欠账键 %q", item.Key, item.ObjAct)
		}
	}
}
