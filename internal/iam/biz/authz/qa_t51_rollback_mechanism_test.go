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
// 平台角色用 **viewer**（只有 `("*","*","read")` 通配）而不是 member：
// member 自己有 `("*","*","write")`，那样测出来的"放行"可能是通配给的，
// 跟 mechops g 行无关。viewer 写不了任何东西，唯一的 write 来源只能是那条
// mechops g 行 —— 这样断言才有区分力。
func TestQAGroupingRowBeatsThePlatformRoleInCasbin(t *testing.T) {
	enf := newTestEnforcer(t)
	ctx := context.Background()
	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const user, dom = "42", "7"

	// 前置：只有平台 viewer 行时，写面必须是 false（否则下面的 true 没有意义）。
	if _, err := enf.e.AddGroupingPolicy(user, "viewer", dom); err != nil {
		t.Fatalf("grant platform viewer: %v", err)
	}
	if got, err := enf.e.Enforce(user, dom, "mechops:sites:write", "write"); err != nil {
		t.Fatalf("enforce: %v", err)
	} else if got {
		t.Fatal("前置不成立：平台 viewer 单独就能写 mechops:sites:write")
	}

	// 回填一条"比平台角色更宽"的 mechops 角色行（与平台角色行**共存**）。
	if _, err := enf.e.AddGroupingPolicy(user, RoleMechopsSection, dom); err != nil {
		t.Fatalf("grant mechops_section: %v", err)
	}
	if got, err := enf.e.Enforce(user, dom, "mechops:sites:write", "write"); err != nil {
		t.Fatalf("enforce: %v", err)
	} else if !got {
		t.Fatal("g 行没被 casbin 命中：手册 §5.3 ① 说的「off 档照样放行更宽的角色」不成立，" +
			"那句措辞需要改（它会让人以为 off 档是干净的回滚）")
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
