package mechops

import (
	"context"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// TestH5FieldSessionScopeIsPureField：H5 令牌（role=mechops_field）即使账号在
// 多个中心有可见性、只在其中一个中心任 F，也必须被认成纯现场会话。
//
// 回归的是 2026-12-15 浏览器复测发现的 403：Scope() 解析了 MechopsRoles 后
// IsFieldScope()=false → 设备卡走非 F 分支（绕过 F 行级隔离）/ 报修预检 403。
func TestH5FieldSessionScopeIsPureField(t *testing.T) {
	iam := &qaScopeIAM{
		domains: []string{"dom:2", "dom:3"},
		roles:   map[string]string{"dom:2": biz.RoleField, "dom:3": "mechops_viewer"},
	}
	svc := New(nil, iam)
	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{
		UserID: 6, Email: "field@example.test", Role: biz.RoleField,
	})
	sc, err := svc.Scope(ctx)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	if !sc.IsFieldScope() {
		t.Fatalf("IsFieldScope()=false, want true（H5 现场会话；Domains=%v roles=%v）", sc.Domains, sc.MechopsRoles)
	}
	if len(sc.Domains) != 2 {
		t.Fatalf("Domains=%v, want 两个可见中心（h5ScanAuthorized 依赖它做本中心范围判断）", sc.Domains)
	}
	// MechopsRoles 必须保留：enforce 档的键级守卫只认这张表（清空会让所有带键
	// 的 H5 路由 403 DenyRoleUnresolved）。
	if sc.MechopsRoles["dom:2"] != biz.RoleField {
		t.Fatalf("MechopsRoles=%v, want dom:2=mechops_field", sc.MechopsRoles)
	}
	// 键级矩阵：F 仍持有 mechops:h5:use（MechopsRoles 保留后守卫按 dom:2=F 放行）。
	found := false
	for _, k := range mechopsperm.KeysOf(biz.RoleField) {
		if k == "mechops:h5:use" {
			found = true
		}
	}
	if !found {
		t.Fatal("F 的键集合缺少 mechops:h5:use")
	}
	if got := sc.RoleIn("dom:2"); got != biz.RoleField {
		t.Fatalf("RoleIn(dom:2)=%q, want %q", got, biz.RoleField)
	}
}
