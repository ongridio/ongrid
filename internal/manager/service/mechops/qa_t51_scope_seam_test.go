package mechops

// ---------------------------------------------------------------------------
// T-51 独立验证（QA）：service.Scope() 与 IAMDomainPort 的接缝
//
// 为什么单独开一个文件：现有全部 T-51 用例都绕开了这条接缝的**一半**——
//
//   - biz 层的用例（permissions_t51_test.go / multicentre_role_test.go /
//     field_scope_test.go）**手工构造** biz.Scope，MechopsRoles 的键直接写成
//     "dom:a"；
//   - HTTP 路由层的用例（routes_t51_forbidden_test.go 等）的 IAM 替身
//     MechopsRolesOf 恒返回**空** map，于是 Scope 走"单值回落"，MechopsRoles
//     这段赋值根本没被执行过；
//   - tests/mechops/fixtures 定义了 MechopsRolesByUser 字段，但**没有任何用例
//     给它赋过值**（全仓 grep 只有定义与注释）。
//
// 于是"port 返回什么拼写 → Scope 的 map 键是什么拼写 → fieldDoms/RoleIn 能否
// 命中"这条链上没有任何断言。本文件就补这一条，用的拼写以 ports.go:2576-2579
// 的端口契约为准（"Keys are centre ids in the 'dom:<orgID>' form the Scope
// uses"），也就是生产适配器 cmd/ongrid/bootstrap_mechops.go:341-354 的实现。
// ---------------------------------------------------------------------------

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// qaScopeIAM 是 IAMDomainPort 的替身，**遵守端口契约**：
// MechopsRolesOf 的键是 "dom:<orgID>"，与 DomainsOf 的返回值同一套拼写。
type qaScopeIAM struct {
	domains []string
	roles   map[string]string
}

func (f *qaScopeIAM) DomainsOf(context.Context, uint64) ([]string, error) {
	return append([]string(nil), f.domains...), nil
}

// Allow 恒 false：enforce 档下裁决不该走它（走了也拿不到 true，所以它不能
// 掩盖任何"漏判"）。
func (f *qaScopeIAM) Allow(context.Context, uint64, string, string, string) (bool, error) {
	return false, nil
}

func (f *qaScopeIAM) Domains() ([]string, error) { return nil, nil }

func (f *qaScopeIAM) MechopsRolesOf(context.Context, uint64) (map[string]string, error) {
	out := make(map[string]string, len(f.roles))
	for dom, role := range f.roles {
		out[dom] = role
	}
	return out, nil
}

func (f *qaScopeIAM) MechopsGrantsOf(_ context.Context, role string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, k := range mechopsperm.KeysOf(role) {
		out[k] = struct{}{}
	}
	return out, nil
}

func qaScopeKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestQAScopeKeepsTheCentreKeySpelling 是本轮最重要的一条断言。
//
// 它断言的不是"能取到角色"，而是**键的拼写**：Scope.MechopsRoles 的键必须与
// Scope.Domains 的元素逐字节相同。三个下游判据全靠这个前提：
//
//	fieldDoms()  —— 用 Domains 做过交集（键拼错 → 一个中心都不是 F → 行级隔离静默失效）
//	RoleIn(dom)  —— 用对象所在 dom 直接查 map（键拼错 → 恒返回 "" → 写面守卫形同虚设）
//	IsFieldScope() —— 走 fieldDoms() 的 all 判定（键拼错 → 现场会话被判成非现场）
func TestQAScopeKeepsTheCentreKeySpelling(t *testing.T) {
	iam := &qaScopeIAM{
		domains: []string{"dom:7"},
		roles:   map[string]string{"dom:7": biz.RoleField},
	}
	svc := New(nil, iam)
	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{
		UserID: 42, Email: "f@example.test", Role: "member",
	})

	sc, err := svc.Scope(ctx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	if !reflect.DeepEqual(sc.Domains, []string{"dom:7"}) {
		t.Fatalf("Domains = %v, want [dom:7]", sc.Domains)
	}
	if got := qaScopeKeys(sc.MechopsRoles); !reflect.DeepEqual(got, []string{"dom:7"}) {
		t.Fatalf("MechopsRoles 的键 = %v, want [dom:7]（必须与 Domains 同一拼写；"+
			"端口契约见 ports.go:2576-2579）", got)
	}
	if got := sc.RoleIn("dom:7"); got != biz.RoleField {
		t.Fatalf("RoleIn(dom:7) = %q, want %q —— 空串意味着这张单所在中心"+
			"「我没有角色」，于是派单/成本/领件的写面守卫全部放行", got, biz.RoleField)
	}
	if !sc.IsFieldScope() {
		t.Fatal("IsFieldScope() = false，want true —— 一个在唯一可见中心都是 F 的会话" +
			"必须是现场会话（否则 H5 的身份守卫会 403，菜单也不会被裁成 3 项）")
	}
}

// TestQAScopeRowLevelConsequence 把上面那条拼写断言的**后果**也说清楚：
// 同一个 Scope 交给行级判据时，工单列表必须下推 assignee 谓词。
//
// 单看 KeyIn 更容易被"反正有单值回落兜着"骗过去；这条用 OrderListQuery 的
// 输出形状断言"F 的列表真的被收窄了"。
func TestQAScopeRowLevelConsequence(t *testing.T) {
	iam := &qaScopeIAM{
		domains: []string{"dom:7"},
		roles:   map[string]string{"dom:7": biz.RoleField},
	}
	svc := New(nil, iam)
	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{
		UserID: 42, Email: "f@example.test",
	})
	sc, err := svc.Scope(ctx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	q := biz.OrderListQuery(sc, biz.Page{}, biz.OrderListFilter{})
	if q.AssigneeID != 42 {
		t.Fatalf("OrderListQuery.AssigneeID = %d, want 42 —— 没有这条谓词，"+
			"F 在列表里能看到本中心**所有人**的工单（P0-4.1 的列表一半）", q.AssigneeID)
	}
}

// TestQAScopeViewerIsNotField 是反方向的对照：同一个构造器，角色为 V 时必须
// 不产生任何行级收窄（否则就是把只读用户当成现场技师，属于"隔离做错方向"）。
func TestQAScopeViewerIsNotField(t *testing.T) {
	iam := &qaScopeIAM{
		domains: []string{"dom:7"},
		roles:   map[string]string{"dom:7": biz.RoleViewer},
	}
	svc := New(nil, iam)
	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{UserID: 43})
	sc, err := svc.Scope(ctx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	if sc.IsFieldScope() {
		t.Fatal("V 被判成了现场会话")
	}
	q := biz.OrderListQuery(sc, biz.Page{}, biz.OrderListFilter{})
	if q.AssigneeID != 0 || len(q.FieldDoms) != 0 {
		t.Fatalf("V 的工单查询被加了行级谓词：AssigneeID=%d FieldDoms=%v", q.AssigneeID, q.FieldDoms)
	}
}

// TestQAScopeAcceptsBareCentreId 是 Round-2 补的一条：修法必须是**幂等归一化**，
// 不是"简单去掉前缀"。
//
// 两种拼写都真实存在：端口契约（ports.go:2576-2579）与生产适配器给的是
// "dom:<orgID>"，而进程内手工构造的调用方（fixtures / 未来的后台任务）自然
// 按裸 centre id 写。任何"只认一种"的修法都会在另一种上重新断掉；而
// "无条件加前缀"就是 Round-1 report 里那个 dom:dom:7 的原始形态。
func TestQAScopeAcceptsBareCentreId(t *testing.T) {
	iam := &qaScopeIAM{
		domains: []string{"dom:7"},
		roles:   map[string]string{"7": biz.RoleField}, // 裸 id，无前缀
	}
	svc := New(nil, iam)
	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{UserID: 42})
	sc, err := svc.Scope(ctx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	if got := qaScopeKeys(sc.MechopsRoles); !reflect.DeepEqual(got, []string{"dom:7"}) {
		t.Fatalf("裸 id 归一化后 = %v, want [dom:7]（恰好一个前缀，不是零个也不是两个）", got)
	}
	if got := sc.RoleIn("dom:7"); got != biz.RoleField {
		t.Fatalf("RoleIn(dom:7) = %q, want %q", got, biz.RoleField)
	}
	if !sc.IsFieldScope() {
		t.Fatal("裸 id 拼写下 IsFieldScope() = false：行级隔离又会静默失效")
	}
}

// TestQAScopeNeverProducesADoublePrefix 把"两种合法输入都不许产出 dom:dom:"钉死。
//
// 这条比前两条更便宜也更要紧：它不关心实现怎么做，只关心那个具体的坏形状不会
// 再出现。Round-1 的 bug 就是它。
func TestQAScopeNeverProducesADoublePrefix(t *testing.T) {
	for _, spelling := range []string{"7", "dom:7"} {
		iam := &qaScopeIAM{
			domains: []string{"dom:7"},
			roles:   map[string]string{spelling: biz.RoleSection},
		}
		svc := New(nil, iam)
		ctx := tenantctx.With(context.Background(), tenantctx.Tenant{UserID: 44})
		sc, err := svc.Scope(ctx)
		if err != nil {
			t.Fatalf("Scope(%q): %v", spelling, err)
		}
		for key := range sc.MechopsRoles {
			if strings.HasPrefix(key, "dom:dom:") {
				t.Fatalf("输入拼写 %q 产出了双前缀键 %q —— 这正是 Round-1 的 bug", spelling, key)
			}
		}
		if len(sc.MechopsRoles) != 1 {
			t.Fatalf("输入拼写 %q 产出 %d 条角色，want 1", spelling, len(sc.MechopsRoles))
		}
	}
}
