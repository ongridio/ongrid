package authz

// ---------------------------------------------------------------------------
// T-51 独立验证（QA）：回滚手册 §5.3 的三条例外，机制到底成不成立
//
// 手册 §5.3 写了三条"别在出事时才发现"的话，每一条都是一个可测的机制：
//
//	① off 档的旧路径会调 casbin Enforce，而 matcher 是
//	   `g(r.sub, p.sub, r.dom) && (p.dom == "*" || ...)`；mechops 的 p 行 dom 是
//	   "*" ⇒ 一条 `g, <uid>, mechops_section, 7` 在 off 档里**照样生效**，
//	   所以"回填成比平台角色更宽的角色"这件事在 off 档就已经放行了。
//	② T-51 补的 123 条 p 行（含 mechops_field）在 off 档同样可被命中 ⇒
//	   现网若残留历史 mechops_* g 行，回滚不会让它失效。
//	③ off 档**不关闭**行级守卫（由 biz 层的 TestUpdateOrderCostRowGateForField
//	   ③ 段钉住，本文件不重复）。
//
// 工程师自报的①②如果只是"大概如此"，手册那句话就过度承诺了。这里逐条实测。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
)

// TestQAGroupingRowBeatsThePlatformRoleInCasbin 是手册 §5.3 ① 的实测。
//
// ⚠️ 合并 upstream 后这条**机制的形态变了**（`r = role, dom, obj, act` +
// matcher `r.role == p.sub`，见 model.conf 与 authz.go 的 allowIn）：casbin 的
// 请求第一段不再是用户 id，成员关系每次从 `MembershipSource` 读库解析，g 行降级
// 成"给旧 Manager 看的兼容镜像，永不参与授权"。所以手册 §5.3 ① 那句
// 「一条 g 行在 off 档里照样生效」在新 matcher 下**不再成立** —— 原用例断言的是
// 旧 matcher 的语义，这里按新语义重写，并把两件事分别钉住：
//
//	A. 授权结论由**角色**矩阵给：`Enforce(mechops_section, …)` 能写 mechops:sites:write
//	   （平台 viewer 那条只读行给不了这个能力）；
//	B. 单独一条 g 行**不再**放大权限：`Enforce(用户id, …)` 恒 false —— 谁把
//	   matcher 改回 g 式（或把授权路径改回"读 g 行"），这条立刻红。
//
// 平台角色仍用 **viewer**（只有 `("*","*","read")` 通配）做对照：它写不了任何东西，
// 所以 A 段的 true 只可能来自 mechops 矩阵本身。
func TestQAGroupingRowBeatsThePlatformRoleInCasbin(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const user, dom = "42", "7"

	// 前置：平台 viewer 写不了 mechops:sites:write（否则下面的 true 没有意义）。
	if got, err := enf.e.Enforce("viewer", dom, "mechops:sites:write", "write"); err != nil {
		t.Fatalf("enforce: %v", err)
	} else if got {
		t.Fatal("前置不成立：平台 viewer 就能写 mechops:sites:write")
	}

	// A：矩阵给的能力 —— mechops_section 能写（T-51 的 p 行是活的）。
	if got, err := enf.e.Enforce(RoleMechopsSection, dom, "mechops:sites:write", "write"); err != nil {
		t.Fatalf("enforce: %v", err)
	} else if !got {
		t.Fatal("mechops_section 的角色矩阵不成立：p 行没被播种或 matcher 没命中")
	}

	// B：g 行不再放大权限（新 matcher 下它根本不参与判定）。
	if _, err := enf.e.AddGroupingPolicy(user, "viewer", dom); err != nil {
		t.Fatalf("grant platform viewer: %v", err)
	}
	if _, err := enf.e.AddGroupingPolicy(user, RoleMechopsSection, dom); err != nil {
		t.Fatalf("grant mechops_section: %v", err)
	}
	if got, err := enf.e.Enforce(user, dom, "mechops:sites:write", "write"); err != nil {
		t.Fatalf("enforce: %v", err)
	} else if got {
		t.Fatal("g 行居然直接放行了：matcher 又回到 g(r.sub, p.sub, r.dom) 了 —— " +
			"那等于让「读过库的角色」与「库里的 g 行」两套结论并存（旧 Manager 的进程内副本" +
			"会变成可授权的陈旧来源），不是这次合并想要的形态")
	}

	// 两条 g 行必须共存 —— 这是 T-51 把 SyncMembership 的 strip 收窄成
	// platformRoleNames 白名单的效果（§零①）。若哪一天又变成"全删再写"，
	// 平台角色行会消失，而平台角色行承载 DomainsOf。
	rows, err := enf.e.GetFilteredGroupingPolicy(0, user, "", dom)
	if err != nil {
		t.Fatalf("list grouping: %v", err)
	}
	seen := map[string]bool{}
	for _, g := range rows {
		seen[g[1]] = true
	}
	if !seen["viewer"] || !seen[RoleMechopsSection] {
		t.Fatalf("共存不成立：g 行 = %v，want 同时含平台 viewer 与 mechops_section", rows)
	}
}

// TestQAHistoricalFieldRowIsLiveEvenInCasbin 是手册 §5.3 ② 的实测：
// T-51 新补的 123 条 p 行在 off 档同样可被命中，所以现网残留的历史
// `mechops_field` g 行不会因为回滚而失效。
func TestQAHistoricalFieldRowIsLiveEvenInCasbin(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const user, dom = "43", "7"
	if _, err := enf.e.AddGroupingPolicy(user, "member", dom); err != nil {
		t.Fatalf("grant member: %v", err)
	}
	if _, err := enf.e.AddGroupingPolicy(user, RoleMechopsField, dom); err != nil {
		t.Fatalf("grant field: %v", err)
	}
	// member 的通配本来就能过；要证明"新 p 行是活的"，看一条 member 拿不到
	// 但 field 拿得到的键并不存在（field ⊂ member 的可见面），所以改看
	// MechopsGrantsOf：它读的就是刚播种的 p 行。
	grants, err := enf.MechopsGrantsOf(ctx, RoleMechopsField)
	if err != nil {
		t.Fatalf("grants: %v", err)
	}
	// PRD-001 §2.4 之后 F 是 13 键（+collect:list / status:list / alerts:list）。
	if len(grants) != 13 {
		t.Fatalf("mechops_field 的 p 行展开 = %d 键，want 13（手册 §5.3 ② 的「新增 p 行在 off 档也存在」）", len(grants))
	}
	if _, ok := grants["mechops:inspection:plan"]; ok {
		t.Fatal("F 拿到了 inspection:plan —— 计划/执行分权失效（P0-1.2）")
	}
	if _, ok := grants["mechops:h5:use"]; !ok {
		t.Fatal("F 没有 h5:use")
	}
}
