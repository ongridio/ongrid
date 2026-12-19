package auditctx

// ---------------------------------------------------------------------------
// r4 / T-66c 的审计 action 边界验收（QA，`596bd6df`）
//
// 两件事（docs/17 §E / docs/18 §5）：
//
//	① 新增的 `mechops_code_meta_backfill` 常量存在、取值正确；
//	② 它与**既有** action **不重复** —— 审计 action 是筛选维度（时间线 / 导出 /
//	   判缺陷都按它过滤），两个常量撞成一个字符串会让 `action=...` 查出来的行
//	   一半是另一件事；而复用 `mechops_code_reassign` 的代价是永久的口径污染。
//
// 唯一性用源码级枚举（go/parser 读本包 event.go）而不是手写一张"我以为是全部"
// 的清单：手写清单会在下一个加常量的人那里静默过期，而解析源码不会。
// ---------------------------------------------------------------------------

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// qaR4ActionConsts 解析 event.go，返回「常量名 → 字符串值」（只收 Action* 前缀）。
func qaR4ActionConsts(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "event.go", nil, 0)
	if err != nil {
		t.Fatalf("parse event.go: %v", err)
	}
	out := map[string]string{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Action") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				v, uerr := strconv.Unquote(lit.Value)
				if uerr != nil {
					t.Fatalf("unquote %s: %v", name.Name, uerr)
				}
				out[name.Name] = v
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("没解析出任何 Action 常量（event.go 的结构变了？）")
	}
	return out
}

// TestQAR4AuditActionMechopsCodeMetaBackfillExistsAndUnique ① + ②。
func TestQAR4AuditActionMechopsCodeMetaBackfillExistsAndUnique(t *testing.T) {
	// ① 常量存在且取值就是设计里的那个字符串。
	if ActionMechopsCodeMetaBackfill != "mechops_code_meta_backfill" {
		t.Errorf("ActionMechopsCodeMetaBackfill = %q, want %q",
			ActionMechopsCodeMetaBackfill, "mechops_code_meta_backfill")
	}
	// 不能与"重赋主码"混名（T-66b 是换 resource_code，T-66c 是补两列登记信息）。
	if ActionMechopsCodeMetaBackfill == ActionMechopsCodeReassign {
		t.Error("ActionMechopsCodeMetaBackfill 与 ActionMechopsCodeReassign 成了同一个字符串")
	}

	// ② 全量枚举：字符串值必须两两不同。
	byValue := map[string][]string{}
	for name, val := range qaR4ActionConsts(t) {
		byValue[val] = append(byValue[val], name)
	}
	dups := make([]string, 0)
	for val, names := range byValue {
		if len(names) > 1 {
			sort.Strings(names)
			dups = append(dups, val+" ← "+strings.Join(names, ", "))
		}
	}
	sort.Strings(dups)
	for _, d := range dups {
		t.Errorf("审计 action 字符串重复：%s（按 action 过滤会把两件事混在一起）", d)
	}
}

// TestQAR4AuditActionCodeDomainCount 编码域 action 10 条（r4 唯一有意的计数变化）。
//
// 口径：`ActionMechopsCodeRequest*`（建/改/提交/取消/批/驳）+ `ActionMechopsCodeDictAddVersion`
// + `ActionMechopsCodeExport` + `ActionMechopsCodeReassign` + `ActionMechopsCodeMetaBackfill`。
func TestQAR4AuditActionCodeDomainCount(t *testing.T) {
	all := qaR4ActionConsts(t)
	prefixes := []string{
		"ActionMechopsCodeRequest", "ActionMechopsCodeDict",
		"ActionMechopsCodeExport", "ActionMechopsCodeReassign", "ActionMechopsCodeMeta",
	}
	got := make([]string, 0, 10)
	for name := range all {
		for _, p := range prefixes {
			if strings.HasPrefix(name, p) {
				got = append(got, name)
				break
			}
		}
	}
	sort.Strings(got)
	if len(got) != 10 {
		t.Errorf("编码域 mechops action = %d 条, want 10（r4 把 9 变 10）\n清单：%v", len(got), got)
	}
	// 新常量必须在这 10 条里，且是唯一的 r4 增量（reassign 还在、没被改名）。
	has := func(name string) bool {
		for _, g := range got {
			if g == name {
				return true
			}
		}
		return false
	}
	for _, need := range []string{
		"ActionMechopsCodeMetaBackfill", "ActionMechopsCodeReassign",
		"ActionMechopsCodeDictAddVersion", "ActionMechopsCodeRequestSubmit",
	} {
		if !has(need) {
			t.Errorf("编码域 action 缺 %s（清单：%v）", need, got)
		}
	}
}
