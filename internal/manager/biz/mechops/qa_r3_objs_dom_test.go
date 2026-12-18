package mechops

// ---------------------------------------------------------------------------
// r3 / QA-2 的**独立**验收（QA）：`permissions/me.objs_by_dom` 按中心的键集合
//
// 47 实测症状：在 A 中心是 S、在 B 中心是 V 的账号打开 B 中心的资源详情时，
// 「审计」按钮亮着 —— 因为 `objs` 是**按中心取并集**（S 的键被算进来了），
// 点下去 403。`objs_by_dom` 就是那颗按钮该问的答案。
//
// 本文件用**自己的**替身（qaR3FakeIAM，见 qa_r3_o14_test.go）与自己的中心码
// （dom:qa-r3-*），不复用工程师的 o14FakeIAM / permissions_objs_dom_test.go 夹具。
//
// 五组断言（docs/15 §3.4）：
//
//	① 混角色 {Q1:S, Q2:V} → Q1 有 resources:write、Q2 **没有**；
//	  两中心并集 == objs（集合相等，不是"长度相等"）
//	② 单角色 {Q1:V}       → 字段仍填（len(roles) > 0），且 == objs
//	③ 超管 / roles 为空   → 字段 nil（omitempty，前端退回并集）
//	④ 键序稳定（键集合与每个中心内的键序都不是 map 序）
//	⑤ 每个键都在 mechopsperm.Keys 闭集内（45 键，方案 A 没加键）
// ---------------------------------------------------------------------------

import (
	"context"
	"sort"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

const (
	qaR3ObjsDomQ1 = "dom:qa-r3-q1"
	qaR3ObjsDomQ2 = "dom:qa-r3-q2"
	qaR3ObjsDomQ3 = "dom:qa-r3-q3"
)

// qaR3ObjsScope 造一个"有按中心角色信息"的 scope（enforce 档，MechopsRoles 权威）。
func qaR3ObjsScope(userID uint64, roles map[string]string) Scope {
	doms := make([]string, 0, len(roles))
	for dom := range roles {
		doms = append(doms, dom)
	}
	sort.Strings(doms)
	return Scope{
		UserID: userID, UserName: "QA r3 混角色", Role: "member",
		Domains: doms, MechopsRoles: roles,
		RBACMode: string(mechopsperm.ModeEnforce),
	}
}

func qaR3Contains(list []string, key string) bool {
	for _, k := range list {
		if k == key {
			return true
		}
	}
	return false
}

// qaR3KeyIndex 是键在冻结闭集里的位置（找不到 -1）。
func qaR3KeyIndex(key string) int {
	for i, k := range mechopsperm.Keys {
		if k == key {
			return i
		}
	}
	return -1
}

// TestQAR3ObjsByDomSplitsMixedRoles（①⑤）。
func TestQAR3ObjsByDomSplitsMixedRoles(t *testing.T) {
	iam := &qaR3FakeIAM{roles: map[string]string{qaR3ObjsDomQ1: RoleSection, qaR3ObjsDomQ2: RoleViewer}}
	svc := New(Options{IAM: iam})
	sc := qaR3ObjsScope(930001, map[string]string{
		qaR3ObjsDomQ1: RoleSection, qaR3ObjsDomQ2: RoleViewer,
	})

	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.ObjsByDom) != 2 {
		t.Fatalf("objs_by_dom 有 %d 个中心, want 2（%v）", len(view.ObjsByDom), view.ObjsByDom)
	}
	q1, q2 := view.ObjsByDom[qaR3ObjsDomQ1], view.ObjsByDom[qaR3ObjsDomQ2]
	if !qaR3Contains(q1, "mechops:resources:write") {
		t.Errorf("Q1（S）的键集里没有 mechops:resources:write：%v", q1)
	}
	if qaR3Contains(q2, "mechops:resources:write") {
		t.Errorf("Q2（V）不该有 mechops:resources:write —— 这就是 QA-2 要拦的那颗按钮：%v", q2)
	}
	// 并集必须**集合相等**地等于 objs：objs 的口径（按中心并集）一字未改，
	// 老调用点（页面级按钮）的观感才不会变。
	union := map[string]struct{}{}
	for _, list := range view.ObjsByDom {
		for _, k := range list {
			union[k] = struct{}{}
		}
	}
	if len(union) != len(view.Objs) {
		t.Errorf("各中心并集 = %d 键, objs = %d 键（必须一致）", len(union), len(view.Objs))
	}
	for _, k := range view.Objs {
		if _, ok := union[k]; !ok {
			t.Errorf("objs 里有 %q，但各中心的并集里没有", k)
		}
	}
	for k := range union {
		if !qaR3Contains(view.Objs, k) {
			t.Errorf("各中心并集里有 %q，但 objs 里没有", k)
		}
	}
	// ⑤ 闭集：每个键都在 mechopsperm.Keys 里（方案 A 冻结 45 键，不加键）。
	for dom, list := range view.ObjsByDom {
		for _, k := range list {
			if qaR3KeyIndex(k) < 0 {
				t.Errorf("objs_by_dom[%s] 里有闭集外的键 %q", dom, k)
			}
		}
	}
	// 键数应与角色矩阵一致（不手写数字：直接问矩阵）。
	if want := len(mechopsperm.KeysOf(RoleSection)); len(q1) != want {
		t.Errorf("Q1（S）键数 = %d, want %d", len(q1), want)
	}
	if want := len(mechopsperm.KeysOf(RoleViewer)); len(q2) != want {
		t.Errorf("Q2（V）键数 = %d, want %d", len(q2), want)
	}
}

// TestQAR3ObjsByDomSingleRoleStillFilled（②）。
func TestQAR3ObjsByDomSingleRoleStillFilled(t *testing.T) {
	iam := &qaR3FakeIAM{roles: map[string]string{qaR3ObjsDomQ1: RoleViewer}}
	svc := New(Options{IAM: iam})
	sc := qaR3ObjsScope(930002, map[string]string{qaR3ObjsDomQ1: RoleViewer})

	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.ObjsByDom) != 1 {
		t.Fatalf("objs_by_dom = %v, want 只有 Q1（单角色也填：判据是 len(roles) > 0）", view.ObjsByDom)
	}
	got := view.ObjsByDom[qaR3ObjsDomQ1]
	if len(got) != len(view.Objs) {
		t.Fatalf("单角色下 objs_by_dom[Q1] = %d 键, objs = %d 键（必须相等）", len(got), len(view.Objs))
	}
	for _, k := range view.Objs {
		if !qaR3Contains(got, k) {
			t.Errorf("objs 里有 %q，objs_by_dom[Q1] 里没有：%v", k, got)
		}
	}
}

// TestQAR3ObjsByDomAbsentWhenNoPerCentreRoles（③）：没有按中心角色信息 → 字段缺席。
func TestQAR3ObjsByDomAbsentWhenNoPerCentreRoles(t *testing.T) {
	iam := &qaR3FakeIAM{}
	svc := New(Options{IAM: iam})

	cases := map[string]Scope{
		"超管（roles 空）": {UserID: 930003, UserName: "QA 超管", Role: "admin", IsSuperuser: true},
		"单值回退（off 档老 scope，没有 MechopsRoles）": {
			UserID: 930004, Role: RoleSection, Domains: []string{qaR3ObjsDomQ1},
			RBACMode: string(mechopsperm.ModeOff),
		},
		// 脏数据：角色表里只有空串 → permissionRoles 的 `role == ""` 过滤掉它 → roles 空。
		"MechopsRoles 里只有空串角色": {
			UserID: 930005, Role: "member", Domains: []string{qaR3ObjsDomQ1},
			MechopsRoles: map[string]string{qaR3ObjsDomQ1: ""},
			RBACMode:     string(mechopsperm.ModeEnforce),
		},
	}
	for name, sc := range cases {
		t.Run(name, func(t *testing.T) {
			view, err := svc.PermissionsMe(context.Background(), sc)
			if err != nil {
				t.Fatalf("PermissionsMe: %v", err)
			}
			if view.ObjsByDom != nil {
				t.Errorf("objs_by_dom = %v, want nil（omitempty → JSON 里不出现，前端退回并集）", view.ObjsByDom)
			}
			if len(view.Roles) != 0 {
				t.Errorf("roles = %v, want 空（objs_by_dom 的判据就是它）", view.Roles)
			}
		})
	}
}

// TestQAR3ObjsByDomWhitespaceRoleIsAnEntryNotAFallback：**记录观察到的口径**（不是缺陷，
// 方向是 fail-closed）。
//
// permissionRoles 的过滤条件是 `role == ""`（精确空串），而 singleRoleCentre
// 用的是 trimSpaceASCII。于是"MechopsRoles 里挂了一个纯空白的角色"这种脏数据：
//   - 建单派生视作「无角色」（400，不替它挑中心）；
//   - permissionRoles 视作「有角色」→ roles / objs_by_dom 都有一个键。
//
// 结果是 objs_by_dom[该中心] = []（空键集）：前端那颗按钮**不出现**（fail-closed，
// 与后端 Allowed 对空角色的答案一致），而不是退回并集。这条把现状钉住，避免
// "哪天顺手改成退回并集"悄悄把失败方向从 fail-closed 翻成 fail-open。
func TestQAR3ObjsByDomWhitespaceRoleIsAnEntryNotAFallback(t *testing.T) {
	iam := &qaR3FakeIAM{roles: map[string]string{qaR3ObjsDomQ1: "  "}}
	svc := New(Options{IAM: iam})
	sc := Scope{
		UserID: 930008, UserName: "QA 脏数据", Role: "member",
		Domains:      []string{qaR3ObjsDomQ1},
		MechopsRoles: map[string]string{qaR3ObjsDomQ1: "  "},
		RBACMode:     string(mechopsperm.ModeEnforce),
	}
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	list, ok := view.ObjsByDom[qaR3ObjsDomQ1]
	if !ok {
		t.Fatalf("objs_by_dom 没有该中心：%v（permissionRoles 只过滤精确空串）", view.ObjsByDom)
	}
	if len(list) != 0 {
		t.Errorf("空白角色拿到了 %d 个键：%v（空角色不该拿到任何键）", len(list), list)
	}
}

// TestQAR3ObjsByDomOrderAndKeysAreStable（④）：键集合与每个中心内的键序都稳定。
func TestQAR3ObjsByDomOrderAndKeysAreStable(t *testing.T) {
	roles := map[string]string{
		qaR3ObjsDomQ3: RoleViewer, qaR3ObjsDomQ1: RoleSection, qaR3ObjsDomQ2: RoleAdmin,
	}
	iam := &qaR3FakeIAM{roles: roles}
	svc := New(Options{IAM: iam})
	sc := qaR3ObjsScope(930006, roles)

	first, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	for i := 0; i < 5; i++ {
		again, err := svc.PermissionsMe(context.Background(), sc)
		if err != nil {
			t.Fatalf("PermissionsMe: %v", err)
		}
		if len(again.ObjsByDom) != len(first.ObjsByDom) {
			t.Fatalf("第 %d 次调用中心数变了：%d → %d", i+1, len(first.ObjsByDom), len(again.ObjsByDom))
		}
		for dom, list := range first.ObjsByDom {
			got, ok := again.ObjsByDom[dom]
			if !ok {
				t.Fatalf("第 %d 次调用少了中心 %s", i+1, dom)
			}
			if len(got) != len(list) {
				t.Fatalf("第 %d 次调用 objs_by_dom[%s] 键数变了：%d → %d", i+1, dom, len(list), len(got))
			}
			for j := range list {
				if got[j] != list[j] {
					t.Fatalf("第 %d 次调用 objs_by_dom[%s][%d] = %q, want %q（键序必须稳定）",
						i+1, dom, j, got[j], list[j])
				}
			}
		}
	}
	// 每个中心内的键序 = 冻结闭集里的顺序（不是 map 序），这样前端 diff 才有意义。
	for dom, list := range first.ObjsByDom {
		for i := 1; i < len(list); i++ {
			if qaR3KeyIndex(list[i-1]) >= qaR3KeyIndex(list[i]) {
				t.Errorf("objs_by_dom[%s] 的键序不是闭集序：%v", dom, list)
				break
			}
		}
	}
}

// TestQAR3ObjsByDomUnmappedCentreFallsBackToUnion：混角色账号传一个"不在 roles 里
// 的中心"时，后端**不填**这个键（前端 hasObjActForDom 会退回并集）。
//
// 这一条是前后端契约的接缝：后端不替前端编一个"这个中心什么都没有"的答案 ——
// 那会让一个"没有角色但组织上属于它"的中心的按钮凭空消失。
func TestQAR3ObjsByDomUnmappedCentreFallsBackToUnion(t *testing.T) {
	iam := &qaR3FakeIAM{roles: map[string]string{qaR3ObjsDomQ1: RoleSection}}
	svc := New(Options{IAM: iam})
	sc := Scope{
		UserID: 930007, UserName: "QA 混角色", Role: "member",
		// 组织上千 Q1 与 Q3，但 mechops 角色只在 Q1。
		Domains:      []string{qaR3ObjsDomQ1, qaR3ObjsDomQ3},
		MechopsRoles: map[string]string{qaR3ObjsDomQ1: RoleSection},
		RBACMode:     string(mechopsperm.ModeEnforce),
	}
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if _, ok := view.ObjsByDom[qaR3ObjsDomQ3]; ok {
		t.Errorf("objs_by_dom 不该有 Q3（它没有 mechops 角色）：%v", view.ObjsByDom)
	}
	if _, ok := view.ObjsByDom[qaR3ObjsDomQ1]; !ok {
		t.Errorf("objs_by_dom 缺 Q1：%v", view.ObjsByDom)
	}
	// doms 仍是 Domains（组织视角），与 objs_by_dom 的键集合不同源 —— 这正是
	// "退回并集"那条兜底存在的理由。
	if len(view.Doms) != 2 {
		t.Errorf("doms = %v, want 2 个（组织归属，不是角色）", view.Doms)
	}
}
