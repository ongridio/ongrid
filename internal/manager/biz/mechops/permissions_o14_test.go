package mechops

// ---------------------------------------------------------------------------
// O-14：`PermissionsMe` 必须真的**消费** IAM 的 `Domains()`，而不是把它当桩
//
// 47 上的症状：超管 `GET /permissions/me` 的 `doms` 是 `null`、`/permissions/domains`
// 是 `{"items":[]}`。根因是 adapter 的 `Domains()` 曾经是 `return nil, nil`，
// 于是 `PermissionsMe` 落到 `doms = sc.Domains`（超管的 Domains 恒为空）。
//
// 本文件钉的是**用例层的四条行为**（adapter 那半边在
// cmd/ongrid/bootstrap_mechops_domains_test.go 里，只能在 47 上跑）：
//
//	① 超管 + IAM 返回 3 个中心  → doms 就是它们，且 objs 仍是 45 条满键
//	② 超管 + IAM 返回 error     → doms 退回 sc.Domains（降级不 500、不空 objs）
//	③ 超管 + IAM 返回空切片     → 同上（空不能覆盖掉 sc.Domains）
//	④ 非超管（AllDomains()==false）→ Domains() **一次都不被调**
//
// 自带替身（不复用 fakePermIAM）：这里的计数器与错误注入是断言的载体，
// 借别人的替身会让"谁在这个用例里加了字段"变成下一次冲突的来源。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// o14FakeIAM 是 IAMDomainPort 的最小替身：一个可注入的 doms 列表 + 一个调用计数。
type o14FakeIAM struct {
	doms  []string
	err   error
	roles map[string]string
	// domainsCalls 是 Domains() 被调用的次数（断言"不该被调"的载体）。
	domainsCalls int
}

func (f *o14FakeIAM) DomainsOf(context.Context, uint64) ([]string, error) { return nil, nil }

func (f *o14FakeIAM) Allow(context.Context, uint64, string, string, string) (bool, error) {
	// 超管的 objs 由 IsSuperuser 短路给出，不该走 Allow。
	return false, nil
}

func (f *o14FakeIAM) Domains() ([]string, error) {
	f.domainsCalls++
	if f.err != nil {
		return nil, f.err
	}
	return f.doms, nil
}

func (f *o14FakeIAM) MechopsRolesOf(context.Context, uint64) (map[string]string, error) {
	out := make(map[string]string, len(f.roles))
	for dom, role := range f.roles {
		out[dom] = role
	}
	return out, nil
}

func (f *o14FakeIAM) MechopsGrantsOf(_ context.Context, role string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, k := range mechopsperm.KeysOf(role) {
		out[k] = struct{}{}
	}
	return out, nil
}

// o14SuperuserScope 是超管的形状：AllDomains() 为真（IsSuperuser），Domains 为空。
func o14SuperuserScope() Scope {
	return Scope{UserID: 1, UserName: "平台管理员", Role: RoleAdmin, IsSuperuser: true}
}

// TestPermissionsMeSuperuserUsesIAMDomains（O-14 ①）：IAM 有 3 个中心 → doms 就是它们。
func TestPermissionsMeSuperuserUsesIAMDomains(t *testing.T) {
	iam := &o14FakeIAM{doms: []string{"dom:1", "dom:2", "dom:3"}}
	svc := New(Options{IAM: iam})
	view, err := svc.PermissionsMe(context.Background(), o14SuperuserScope())
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.Doms) != 3 {
		t.Fatalf("doms = %v, want 3 个中心（O-14 的根治点：超管的 doms 不能是 null）", view.Doms)
	}
	for i, want := range []string{"dom:1", "dom:2", "dom:3"} {
		if view.Doms[i] != want {
			t.Errorf("doms[%d] = %q, want %q（顺序由 adapter 决定，用例层原样透传）", i, view.Doms[i], want)
		}
	}
	// 超管仍是满键：dom 树回来不该影响 objs。
	if len(view.Objs) != mechopsperm.KeyCount {
		t.Errorf("超管 objs = %d 条, want %d", len(view.Objs), mechopsperm.KeyCount)
	}
	if iam.domainsCalls != 1 {
		t.Errorf("Domains() 被调 %d 次, want 1", iam.domainsCalls)
	}
	// 超管没有按中心角色信息 → objs_by_dom 不该出现（前端退回并集）。
	if view.ObjsByDom != nil {
		t.Errorf("超管的 objs_by_dom 应为 nil（roles 为空），got %v", view.ObjsByDom)
	}
}

// TestPermissionsMeSuperuserFallsBackOnIAMError（O-14 ②）：IAM 报错 → 退回 sc.Domains。
//
// 降级行为与改动前一致（不 500、不空 objs、doms 用 scope 的），只是多了一行
// warn 日志（日志不进断言 —— 断言日志文案会把一次文案润色变成一次红）。
func TestPermissionsMeSuperuserFallsBackOnIAMError(t *testing.T) {
	iam := &o14FakeIAM{err: errors.New("iam: orgs table is gone")}
	svc := New(Options{IAM: iam})
	sc := o14SuperuserScope()
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v（IAM 抖动不该变成 500）", err)
	}
	if len(view.Doms) != len(sc.Domains) {
		t.Errorf("doms = %v, want 退回 sc.Domains (%v)", view.Doms, sc.Domains)
	}
	if len(view.Objs) != mechopsperm.KeyCount {
		t.Errorf("超管 objs = %d 条, want %d（降级不该把权限也一起降掉）", len(view.Objs), mechopsperm.KeyCount)
	}
	if iam.domainsCalls != 1 {
		t.Errorf("Domains() 被调 %d 次, want 1", iam.domainsCalls)
	}
}

// TestPermissionsMeSuperuserFallsBackOnEmptyDomains（O-14 ③）：空表不覆盖 sc.Domains。
func TestPermissionsMeSuperuserFallsBackOnEmptyDomains(t *testing.T) {
	iam := &o14FakeIAM{doms: []string{}}
	svc := New(Options{IAM: iam})
	sc := Scope{UserID: 1, Role: RoleAdmin, IsSuperuser: true, Domains: []string{"dom:7"}}
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.Doms) != 1 || view.Doms[0] != "dom:7" {
		t.Errorf("doms = %v, want [dom:7]（空切片不能把 sc.Domains 覆盖成空）", view.Doms)
	}
	if len(view.Objs) != mechopsperm.KeyCount {
		t.Errorf("超管 objs = %d 条, want %d", len(view.Objs), mechopsperm.KeyCount)
	}
}

// TestPermissionsMeNonSuperuserNeverAsksIAMDomains（O-14 ④）：非超管不走 Domains()。
//
// 非超管的 doms 来自 casbin g 行（`DomainsOf`），`Domains()` 是"全部组织"的读面
// —— 让 S/V/F 也走它，等于把"全部中心的 dom 树"当成"你能看到的中心"。
func TestPermissionsMeNonSuperuserNeverAsksIAMDomains(t *testing.T) {
	iam := &o14FakeIAM{
		doms:  []string{"dom:1", "dom:2", "dom:3"},
		roles: map[string]string{"dom:2": RoleSection},
	}
	svc := New(Options{IAM: iam})
	sc := Scope{
		UserID: 42, Role: "member", Domains: []string{"dom:2"},
		MechopsRoles: map[string]string{"dom:2": RoleSection},
		RBACMode:     string(mechopsperm.ModeEnforce),
	}
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if iam.domainsCalls != 0 {
		t.Fatalf("非超管调了 %d 次 IAM.Domains()（必须 0 次：那是「全部组织」的读面）",
			iam.domainsCalls)
	}
	if len(view.Doms) != 1 || view.Doms[0] != "dom:2" {
		t.Errorf("doms = %v, want [dom:2]（非超管就是自己的 Domains）", view.Doms)
	}
}
