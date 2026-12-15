package mechops

import (
	"context"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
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
	if len(sc.MechopsRoles) != 0 {
		t.Fatalf("MechopsRoles=%v, want 空（H5 会话不解析 per-中心角色）", sc.MechopsRoles)
	}
	if got := sc.RoleIn("dom:2"); got != biz.RoleField {
		t.Fatalf("RoleIn(dom:2)=%q, want %q", got, biz.RoleField)
	}
}
