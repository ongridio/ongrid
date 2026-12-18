package mechops

// ---------------------------------------------------------------------------
// r3 / O-14 的**独立**验收（QA）：超管的 `permissions/me.doms` 不再恒为 null
//
// 47 上的症状：平台超管 `GET /permissions/me` 的 `doms` 是 `null`、
// `GET /permissions/domains` 是 `{"items":[]}`。链路断在 adapter 的
// `Domains()` 曾经是 `return nil, nil` 的桩（adapter 那半边在
// cmd/ongrid/bootstrap_mechops_domains_test.go，只能在 47 上跑），于是
// `PermissionsMe` 永远落到 `doms = sc.Domains`（超管的 Domains 恒空）。
//
// 本文件按 docs/15 §1.4 的四条独立钉住**用例层的消费行为**，用自己的替身
// （不复用工程师的 fakePermIAM / o14FakeIAM）：调用计数与错误注入是本组用例
// 的断言载体，共享替身会让"谁在这个用例里加了字段"变成下一次冲突的来源。
//
//	① 超管 + IAM 返回 N 个中心 → doms 就是它们（同一顺序），objs 仍满键
//	② 超管 + IAM 报错         → 降级到 sc.Domains（不 500、不空 objs）
//	③ 超管 + IAM 返回空       → 同上（空不能覆盖掉 sc.Domains）
//	④ 非超管                  → IAM.Domains() **一次都不被调**（计数）
//
// 外加一条：`Service.Domains()`（= GET /permissions/domains）读的是同一个来源，
// 所以它必须与 ① 给出同一集合 —— 两个端点不该有第二个数据源。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// qaR3FakeIAM 是 IAMDomainPort 的最小替身：可注入的 doms / error / per-centre
// roles，外加一个 Domains() 调用计数（"不该被调"的载体）。
type qaR3FakeIAM struct {
	doms         []string
	err          error
	roles        map[string]string
	domainsCalls int
}

func (f *qaR3FakeIAM) DomainsOf(context.Context, uint64) ([]string, error) { return nil, nil }

func (f *qaR3FakeIAM) Allow(context.Context, uint64, string, string, string) (bool, error) {
	return false, nil
}

func (f *qaR3FakeIAM) Domains() ([]string, error) {
	f.domainsCalls++
	if f.err != nil {
		return nil, f.err
	}
	return f.doms, nil
}

func (f *qaR3FakeIAM) MechopsRolesOf(_ context.Context, _ uint64) (map[string]string, error) {
	out := make(map[string]string, len(f.roles))
	for dom, role := range f.roles {
		out[dom] = role
	}
	return out, nil
}

func (f *qaR3FakeIAM) MechopsGrantsOf(_ context.Context, role string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, k := range mechopsperm.KeysOf(role) {
		out[k] = struct{}{}
	}
	return out, nil
}

// qaR3Superuser 是超管的形状（AllDomains() 为真：IsSuperuser）。
// Domains 显式留空 + Role 给 platform admin —— 与 47 上平台管理员的 Scope 一致。
func qaR3Superuser() Scope {
	return Scope{UserID: 910001, UserName: "QA 超管", Role: "admin", IsSuperuser: true}
}

// TestQAR3O14SuperuserDomsComeFromIAM（①）：doms == IAM 的返回值，objs 仍满键。
func TestQAR3O14SuperuserDomsComeFromIAM(t *testing.T) {
	iam := &qaR3FakeIAM{doms: []string{"dom:11", "dom:2", "dom:7"}}
	svc := New(Options{IAM: iam})
	sc := qaR3Superuser()

	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	// 用例层原样透传 adapter 给的顺序（数值序是 adapter 的责任，在 47 上由
	// bootstrap_mechops_domains_test.go 钉）。
	if len(view.Doms) != len(iam.doms) {
		t.Fatalf("doms = %v, want %v（O-14 的根治点：超管的 doms 不能是 null/空）", view.Doms, iam.doms)
	}
	for i, want := range iam.doms {
		if view.Doms[i] != want {
			t.Errorf("doms[%d] = %q, want %q", i, view.Doms[i], want)
		}
	}
	// dom 树回来不该影响 objs：超管仍是 45 键满键（KeyCount 是冻结值）。
	if len(view.Objs) != mechopsperm.KeyCount {
		t.Errorf("超管 objs = %d 条, want %d", len(view.Objs), mechopsperm.KeyCount)
	}
	if iam.domainsCalls != 1 {
		t.Errorf("Domains() 被调 %d 次, want 1", iam.domainsCalls)
	}
	// 超管没有按中心角色信息 → objs_by_dom 缺席（前端退回并集）。
	if view.ObjsByDom != nil {
		t.Errorf("超管 objs_by_dom = %v, want nil（roles 为空 → omitempty）", view.ObjsByDom)
	}
}

// TestQAR3O14SuperuserFallsBackOnIAMError（②）：IAM 报错 → 降级用 sc.Domains。
func TestQAR3O14SuperuserFallsBackOnIAMError(t *testing.T) {
	iam := &qaR3FakeIAM{err: errors.New("iam: orgs table unavailable")}
	svc := New(Options{IAM: iam})
	// 把 sc.Domains 给一个**非空**的值：否则"退回 sc.Domains"与"dom 为空"
	// 观感相同，这条断言就成了空转。
	sc := qaR3Superuser()
	sc.Domains = []string{"dom:fallback-1", "dom:fallback-2"}

	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v（IAM 抖动不该变成 500）", err)
	}
	if len(view.Doms) != len(sc.Domains) {
		t.Fatalf("doms = %v, want 退回 sc.Domains (%v)", view.Doms, sc.Domains)
	}
	for i, want := range sc.Domains {
		if view.Doms[i] != want {
			t.Errorf("doms[%d] = %q, want %q", i, view.Doms[i], want)
		}
	}
	// 降级的是 dom 树，不是权限本身：objs 仍是满键（否则一次 IAM 抖动会把
	// 超管的整页按钮都藏掉）。
	if len(view.Objs) != mechopsperm.KeyCount {
		t.Errorf("降级后 objs = %d 条, want %d", len(view.Objs), mechopsperm.KeyCount)
	}
	if iam.domainsCalls != 1 {
		t.Errorf("Domains() 被调 %d 次, want 1（出错也不该重试成一次风暴）", iam.domainsCalls)
	}
}

// TestQAR3O14EmptyIAMDomainsDoesNotClobberScope（③）：空切片不能覆盖 sc.Domains。
func TestQAR3O14EmptyIAMDomainsDoesNotClobberScope(t *testing.T) {
	iam := &qaR3FakeIAM{doms: nil}
	svc := New(Options{IAM: iam})
	sc := qaR3Superuser()
	sc.Domains = []string{"dom:keep-me"}

	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.Doms) != 1 || view.Doms[0] != "dom:keep-me" {
		t.Fatalf("doms = %v, want [dom:keep-me]（空不能覆盖掉 sc.Domains）", view.Doms)
	}
	if len(view.Objs) != mechopsperm.KeyCount {
		t.Errorf("objs = %d 条, want %d", len(view.Objs), mechopsperm.KeyCount)
	}
}

// TestQAR3O14NonSuperuserNeverCallsIAMDomains（④）：非超管一次都不该被调。
//
// 这是"别为了修 O-14 给所有人加一次组织表查询"的护栏：S/V/F/D 的 doms 来自
// casbin 的 g 行（DomainsOf），与组织表无关。
func TestQAR3O14NonSuperuserNeverCallsIAMDomains(t *testing.T) {
	iam := &qaR3FakeIAM{doms: []string{"dom:11", "dom:2"}}
	svc := New(Options{IAM: iam})

	scopes := map[string]Scope{
		"S（有角色中心）": {
			UserID: 910002, UserName: "验收 S", Role: "member",
			Domains:      []string{"dom:11", "dom:2"},
			MechopsRoles: map[string]string{"dom:2": RoleSection},
		},
		"V（只读）": {
			UserID: 910003, UserName: "只读", Role: "member",
			Domains:      []string{"dom:2"},
			MechopsRoles: map[string]string{"dom:2": RoleViewer},
		},
		"无 Domains 且非 platform admin": {UserID: 910004, UserName: "空中心", Role: "member"},
	}
	for name, sc := range scopes {
		t.Run(name, func(t *testing.T) {
			before := iam.domainsCalls
			view, err := svc.PermissionsMe(context.Background(), sc)
			if err != nil {
				t.Fatalf("PermissionsMe: %v", err)
			}
			if got := iam.domainsCalls - before; got != 0 {
				t.Fatalf("非超管触发了 %d 次 IAM.Domains()，want 0（S/V 的 dom 来自 DomainsOf）", got)
			}
			if want := sc.Domains; len(view.Doms) != len(want) {
				t.Fatalf("doms = %v, want %v（原样来自 Scope）", view.Doms, want)
			}
		})
	}
}

// TestQAR3O14DomainsEndpointSharesTheSameSource：GET /permissions/domains 与
// /permissions/me 的 doms 必须是同一集合（同一个数据源），且出错要上抛
// （那个端点的调用方是手动触发的，报错比"空列表"诚实）。
func TestQAR3O14DomainsEndpointSharesTheSameSource(t *testing.T) {
	ctx := context.Background()
	iam := &qaR3FakeIAM{doms: []string{"dom:2", "dom:7", "dom:11"}}
	svc := New(Options{IAM: iam})
	sc := qaR3Superuser()

	doms, err := svc.Domains(ctx, sc)
	if err != nil {
		t.Fatalf("Service.Domains: %v", err)
	}
	view, err := svc.PermissionsMe(ctx, sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(doms) != len(view.Doms) {
		t.Fatalf("两个端点的 dom 数不同：Domains=%v, me.doms=%v", doms, view.Doms)
	}
	for i := range doms {
		if doms[i] != view.Doms[i] {
			t.Errorf("dom[%d] 不同：Domains=%q, me.doms=%q", i, doms[i], view.Doms[i])
		}
	}

	// 出错时 Domains() 上抛（不吞），而 PermissionsMe 降级 —— 两条路的契约不同。
	boom := errors.New("iam: orgs table unavailable")
	broken := New(Options{IAM: &qaR3FakeIAM{err: boom}})
	if _, err := broken.Domains(ctx, sc); !errors.Is(err, boom) {
		t.Errorf("Service.Domains err = %v, want 原样透传 %v", err, boom)
	}
	if _, err := broken.PermissionsMe(ctx, sc); err != nil {
		t.Errorf("PermissionsMe err = %v, want nil（降级，不 500）", err)
	}
}

// TestQAR3O14NoIAMPortStillAnswers：IAM 端口未装配时（s.dep.IAM == nil）不该 panic，
// doms 退回 sc.Domains、objs 仍满键 —— 与改动前逐字节一致。
func TestQAR3O14NoIAMPortStillAnswers(t *testing.T) {
	svc := New(Options{})
	sc := qaR3Superuser()
	sc.Domains = []string{"dom:solo"}
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	if len(view.Doms) != 1 || view.Doms[0] != "dom:solo" {
		t.Errorf("doms = %v, want [dom:solo]", view.Doms)
	}
	if len(view.Objs) != mechopsperm.KeyCount {
		t.Errorf("objs = %d 条, want %d", len(view.Objs), mechopsperm.KeyCount)
	}
}
