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
// ⚠️ **合并 upstream `db537932` 之后，① 的机制已经不成立**：model.conf 变成
// `r = role, dom, obj, act` + matcher `r.role == p.sub`，请求的第一段不再经 casbin
// 的 g 行解析 user→role；授权路径（authz.go 的 `allowIn`）改成每次从
// `MembershipSource.CurrentGrants` 读库、逐行 `Enforce(row.Role, …)` + 白名单
// `IsValidMembershipRole`。**g 行从此只给旧 Manager 当兼容镜像，永不参与授权** ——
// 所以「回填成更宽的角色行在 off 档照样生效」这句话在新模型下是假的（对安全是好事，
// 但手册措辞需要更新）。本文件按新语义重写 ①，并把它的**正面**断言补到 `allowIn`
// 一层（`TestQAAllowReadsMembershipsNotGroupingRows`）——那才是"为什么现在安全"的
// 直接证据。② 的 p 行仍然在策略表里（矩阵可读），只是 g 行不再放大权限。
//
// 工程师自报的①②如果只是"大概如此"，手册那句话就过度承诺了。这里逐条实测。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	iammodel "github.com/ongridio/ongrid/internal/iam/model"
)

// TestQAGroupingRowsAreInertUnderRoleMatcher 是手册 §5.3 ① 的实测（合并 upstream 后的形态）。
//
// 原用例名是 `TestQAGroupingRowBeatsThePlatformRoleInCasbin` —— 合并之后它断言的
// **正好是反过来的事**（g 行不再 beats 任何东西），名字留着会骗人，故改名。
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
func TestQAGroupingRowsAreInertUnderRoleMatcher(t *testing.T) {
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

// TestQAHistoricalFieldRowIsLiveEvenInCasbin 是手册 §5.3 ② 的实测。
//
// ⚠️ 合并 upstream 后的口径要改：g 行**不再参与授权**（matcher 是 `r.role == p.sub`），
// 所以"残留的 mechops_field g 行不会因为回滚而失效"这句话在新模型下是**无意义**的
// —— g 行本来就不再产生任何权限。仍然成立、也仍然值得测的是**另一半**：
// T-51 新补的 123 条 p 行（含 mechops_field）还在策略表里、矩阵可读（`MechopsGrantsOf`
// 读的就是它们），所以回滚不会把"角色矩阵"这一层抹掉。用例本体查的是 `MechopsGrantsOf`，
// 断言不变。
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

// ---------------------------------------------------------------------------
// 合并 upstream 之后，「回滚例外 ① 为什么不再成立（= 为什么现在安全）」
// 的直接证据在 **allowIn 一层**，而不是 casbin 的 `Enforce` 一层：
//
//	allowIn（authz.go）= CurrentGrants（读库的成员行）
//	                     → IsValidMembershipRole 白名单
//	                     → Enforce(row.Role, orgID, obj, act)
//
// 上面两个用例断言的是最后一步（策略矩阵），**没有**覆盖"g 行不参与授权"这句
// 承诺 —— 因为 `newTestEnforcer` 注入的是 `emptyMemberships{}`（`Allow` 恒 false，
// 拿它断言"放行"会得到恒假的绿）。这里给一个真的会返回成员行的 fake，把两件事
// 双向钉住。
// ---------------------------------------------------------------------------

// qaFakeMemberships 是按 userID 返回成员行的最小 MembershipSource。
type qaFakeMemberships map[uint64][]iammodel.OrgMembership

func (f qaFakeMemberships) CurrentGrants(_ context.Context, userID uint64) ([]iammodel.OrgMembership, error) {
	return f[userID], nil
}

// qaAuthzDSNSeq 让每个用例一个独立内存库（共享缓存内存库的寿命跟着连接走，
// 复用同一个 DSN 会让 -count=N 的第 N 轮看到上一轮留下的 g 行）。
var qaAuthzDSNSeq atomic.Int64

// qaNewAuthzEnforcer 建一个"带成员来源"的 Enforcer（独立内存库，不碰
// newTestEnforcer 的 authz_seed_test DSN）。
func qaNewAuthzEnforcer(t *testing.T, memberships MembershipSource) *Enforcer {
	t.Helper()
	dsn := fmt.Sprintf("file:authz_qa_t51_allow_%d?mode=memory&cache=shared", qaAuthzDSNSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	enf, err := New(db, memberships, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	if err := enf.SeedRolePolicies(context.Background()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return enf
}

// TestQAAllowReadsMembershipsNotGroupingRows 钉住新模型下"谁说了算"：
// **成员行说了算，g 行一句都不算**。
//
// 三条（前两条是主理人裁定的 A/B 场景，第三条是白名单反例）：
//
//	A. 成员行只有 viewer（只读）+ 库里存在一条历史 `g, 42, mechops_section, 7`
//	   → `Allow(...mechops:sites:write...)` 必须 **false**（g 行不再授权）；
//	B. 成员行是 mechops_section、且**一条 g 行都没有** → 同一个 Allow 必须 **true**
//	   （权限来自"读库的角色 + 角色矩阵"，不是来自 g 行）；
//	C. 成员行的 role 不在 `IsValidMembershipRole` 白名单（`mechops_field` / 空串）
//	   → Allow 必须 **false**（白名单被放宽的话，任意字符串都能去 Enforce 撞 p 行）。
func TestQAAllowReadsMembershipsNotGroupingRows(t *testing.T) {
	const user, org = uint64(42), uint64(7)
	ctx := context.Background()
	const obj, act = "mechops:sites:write", "write"

	t.Run("A：历史 g 行不能授权（成员是只读 viewer）", func(t *testing.T) {
		enf := qaNewAuthzEnforcer(t, qaFakeMemberships{
			user: {{UserID: user, OrgID: org, Role: iammodel.MembershipRoleViewer}},
		})
		// 现网残留的那条"比平台角色更宽"的 mechops 角色行（T-51 回滚手册 §5.3 ①）。
		if _, err := enf.e.AddGroupingPolicy(uidStr(user), RoleMechopsSection, oidStr(org)); err != nil {
			t.Fatalf("add stale grouping row: %v", err)
		}
		if got := enf.Allow(ctx, user, org, obj, act); got {
			t.Fatal("只读成员 + 一条 mechops_section g 行 ⇒ Allow 竟然 true —— " +
				"说明授权路径又去读 g 行了（回滚例外 ① 会复活）")
		}
		// 同一条 g 行换成"角色矩阵直判"就是 true（对照：p 行本身是活的）。
		if got, err := enf.e.Enforce(RoleMechopsSection, oidStr(org), obj, act); err != nil {
			t.Fatalf("enforce: %v", err)
		} else if !got {
			t.Fatal("对照不成立：mechops_section 的角色矩阵本身也判 false（p 行没播种？）")
		}
	})

	t.Run("B：成员行够强时放行，且一条 g 行都不需要", func(t *testing.T) {
		enf := qaNewAuthzEnforcer(t, qaFakeMemberships{
			user: {{UserID: user, OrgID: org, Role: iammodel.MembershipRoleMechopsSection}},
		})
		if rows, err := enf.e.GetFilteredGroupingPolicy(0, uidStr(user)); err != nil {
			t.Fatalf("list grouping: %v", err)
		} else if len(rows) != 0 {
			t.Fatalf("夹具前提不成立：本场景不该有任何 g 行，得到 %v", rows)
		}
		if got := enf.Allow(ctx, user, org, obj, act); !got {
			t.Fatal("成员是 mechops_section 但 Allow = false：g 行被拿掉之后授权就断了 —— " +
				"那说明权限来源还被绑在 g 行上（新模型下应来自成员行 + 角色矩阵）")
		}
		// 超管/别的中心不该被这个机制外溢：换一个 org 就没有成员行 → false。
		if got := enf.Allow(ctx, user, org+1, obj, act); got {
			t.Error("别的中心（没有成员行）也放行了：Allow 的 orgID 过滤失效")
		}
		// AllowAnyOrg 走同一条 allowIn，只差 org 维度。
		if got := enf.AllowAnyOrg(ctx, user, obj, act); !got {
			t.Error("AllowAnyOrg = false，want true（同一条 allowIn，只是不限 org）")
		}
	})

	t.Run("C：role 不在白名单 → 不放行（白名单别被放宽）", func(t *testing.T) {
		for _, role := range []string{RoleMechopsField, "mechops_auditor", "", "root"} {
			t.Run("role="+role, func(t *testing.T) {
				enf := qaNewAuthzEnforcer(t, qaFakeMemberships{
					user: {{UserID: user, OrgID: org, Role: role}},
				})
				if got := enf.Allow(ctx, user, org, obj, act); got {
					t.Errorf("成员行 role=%q 竟然放行（IsValidMembershipRole 白名单被放宽了？）", role)
				}
			})
		}
	})
}
