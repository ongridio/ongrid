package mechops

// ---------------------------------------------------------------------------
// QA-2：`objs_by_dom` —— `objs` 并集之外，再给一份**按中心**的键集合
//
// 症状（47 实测）：在 A 中心是 S、在 B 中心是 V 的账号打开 B 中心的资源详情时，
// "审计"按钮亮着（并集里有 S 的键）→ 点下去 403。`objs_by_dom` 就是那个按钮
// 该问的答案：按**对象自己的中心**求值。
//
// 五条断言（docs/15 §3.4）：
//
//	① roles={A:S, B:V} → A 有 resources:write、B 没有；两中心并集 == objs
//	② roles={A:V} 单角色 → 字段仍填充（len(roles)>0），且 objs_by_dom[A] == objs
//	③ roles 为空（超管）→ 字段为 nil（JSON 里不出现）
//	④ 键序稳定（sortedMechopsDoms）
//	⑤ 每个键都在 mechopsperm.Keys 闭集内
//
// 替身复用 o14FakeIAM（permissions_o14_test.go）：它按 mechopsperm 矩阵回
// MechopsGrantsOf，正好是 enforce 档下真实 adapter 的形状。
// ---------------------------------------------------------------------------

import (
	"context"
	"reflect"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// qa2AllKeys 是"这个角色持有哪些键"的期望值，直接从矩阵取（不写第二份）。
func qa2KeysOf(role string) []string {
	out := append([]string{}, mechopsperm.KeysOf(role)...)
	return out
}

func qa2Has(list []string, key string) bool {
	for _, k := range list {
		if k == key {
			return true
		}
	}
	return false
}

// TestObjsByDomSplitsMixedRoles（QA-2 ①⑤）：混角色账号按中心给出不同的键集合。
func TestObjsByDomSplitsMixedRoles(t *testing.T) {
	iam := &o14FakeIAM{roles: map[string]string{"dom:A": RoleSection, "dom:B": RoleViewer}}
	svc := New(Options{IAM: iam})
	sc := Scope{
		UserID: 42, Role: "member", Domains: []string{"dom:A", "dom:B"},
		MechopsRoles: map[string]string{"dom:A": RoleSection, "dom:B": RoleViewer},
		RBACMode:     string(mechopsperm.ModeEnforce),
	}
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.ObjsByDom) != 2 {
		t.Fatalf("objs_by_dom 有 %d 个中心, want 2", len(view.ObjsByDom))
	}
	a, b := view.ObjsByDom["dom:A"], view.ObjsByDom["dom:B"]
	if !qa2Has(a, "mechops:resources:write") {
		t.Errorf("dom:A（S）的键集里没有 resources:write：%v", a)
	}
	if qa2Has(b, "mechops:resources:write") {
		t.Errorf("dom:B（V）不该有 resources:write —— 这正是 QA-2 要拦的那颗按钮：%v", b)
	}
	if len(a) != len(qa2KeysOf(RoleSection)) {
		t.Errorf("dom:A 键数 = %d, want S 的 %d", len(a), len(qa2KeysOf(RoleSection)))
	}
	if len(b) != len(qa2KeysOf(RoleViewer)) {
		t.Errorf("dom:B 键数 = %d, want V 的 %d", len(b), len(qa2KeysOf(RoleViewer)))
	}
	// 并集仍等于 objs（objs 的口径一字未改，前端老调用点不受影响）。
	union := map[string]bool{}
	for _, list := range view.ObjsByDom {
		for _, k := range list {
			union[k] = true
		}
	}
	if len(union) != len(view.Objs) {
		t.Fatalf("两个中心的并集 = %d 键, objs = %d 键（必须一致）", len(union), len(view.Objs))
	}
	for _, k := range view.Objs {
		if !union[k] {
			t.Errorf("objs 里有 %q，但两个中心的并集里没有", k)
		}
	}
	// ⑤ 闭集：每个键都必须是 mechopsperm.Keys 里的。
	for dom, list := range view.ObjsByDom {
		for _, k := range list {
			if !mechopsperm.Has(k) {
				t.Errorf("objs_by_dom[%s] 里有闭集外的键 %q", dom, k)
			}
		}
	}
}

// TestObjsByDomSingleRoleStillFilled（QA-2 ②）：单角色也填（len(roles)>0）。
func TestObjsByDomSingleRoleStillFilled(t *testing.T) {
	iam := &o14FakeIAM{roles: map[string]string{"dom:A": RoleViewer}}
	svc := New(Options{IAM: iam})
	sc := Scope{
		UserID: 43, Role: "member", Domains: []string{"dom:A"},
		MechopsRoles: map[string]string{"dom:A": RoleViewer},
		RBACMode:     string(mechopsperm.ModeEnforce),
	}
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.ObjsByDom) != 1 {
		t.Fatalf("objs_by_dom = %v, want 只有 dom:A（单角色也填）", view.ObjsByDom)
	}
	if !reflect.DeepEqual(view.ObjsByDom["dom:A"], view.Objs) {
		t.Errorf("单角色下 objs_by_dom[A] 必须与 objs 逐项相等：\n byDom=%v\n objs=%v",
			view.ObjsByDom["dom:A"], view.Objs)
	}
}

// TestObjsByDomAbsentForSuperuser（QA-2 ③）：roles 空 → 字段为 nil（不出现）。
//
// 超管 / 单值回退（off 档老 scope）/ 没有角色的人都没有"按中心不同"的答案，
// 字段缺席就是最诚实的表达：前端 `hasObjActForDom` 会退回并集。
func TestObjsByDomAbsentForSuperuser(t *testing.T) {
	iam := &o14FakeIAM{}
	svc := New(Options{IAM: iam})
	view, err := svc.PermissionsMe(context.Background(), o14SuperuserScope())
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if view.ObjsByDom != nil {
		t.Errorf("超管的 objs_by_dom = %v, want nil（omitempty 后 JSON 里不出现）", view.ObjsByDom)
	}
	// 单值回退（off 档老 scope：没有 MechopsRoles）同样不填。
	legacy := Scope{UserID: 44, Role: RoleSection, Domains: []string{"dom:A"},
		RBACMode: string(mechopsperm.ModeOff)}
	view2, err := svc.PermissionsMe(context.Background(), legacy)
	if err != nil {
		t.Fatalf("PermissionsMe(off): %v", err)
	}
	if view2.ObjsByDom != nil {
		t.Errorf("单值回退的 objs_by_dom = %v, want nil", view2.ObjsByDom)
	}
}

// TestObjsByDomKeyOrderIsStable（QA-2 ④）：键序稳定（同输入两次一致）。
func TestObjsByDomKeyOrderIsStable(t *testing.T) {
	iam := &o14FakeIAM{roles: map[string]string{
		"dom:B": RoleSection, "dom:A": RoleSection, "dom:C": RoleViewer,
	}}
	svc := New(Options{IAM: iam})
	sc := Scope{
		UserID: 45, Role: "member", Domains: []string{"dom:A", "dom:B", "dom:C"},
		MechopsRoles: map[string]string{"dom:B": RoleSection, "dom:A": RoleSection, "dom:C": RoleViewer},
		RBACMode:     string(mechopsperm.ModeEnforce),
	}
	first, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	for i := 0; i < 5; i++ {
		again, err := svc.PermissionsMe(context.Background(), sc)
		if err != nil {
			t.Fatalf("PermissionsMe: %v", err)
		}
		if !reflect.DeepEqual(again.ObjsByDom, first.ObjsByDom) {
			t.Fatalf("第 %d 次调用 objs_by_dom 的键序/内容变了：\n first=%v\n again=%v",
				i+1, first.ObjsByDom, again.ObjsByDom)
		}
	}
	// 每个中心的键列表顺序也必须一致（按 allObjActs 的闭集顺序，不是 map 序）。
	for dom, list := range first.ObjsByDom {
		if len(list) == 0 {
			continue
		}
		for i := 1; i < len(list); i++ {
			if qa2IndexOf(list[i-1]) >= qa2IndexOf(list[i]) {
				t.Errorf("objs_by_dom[%s] 的键序不是闭集序：%v", dom, list)
				break
			}
		}
	}
}

// qa2IndexOf 是键在闭集里的位置（找不到返回 -1）。
func qa2IndexOf(key string) int {
	for i, k := range mechopsperm.Keys {
		if k == key {
			return i
		}
	}
	return -1
}
