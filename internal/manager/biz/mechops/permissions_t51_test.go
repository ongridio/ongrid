package mechops

// ---------------------------------------------------------------------------
// T-51 T51-06 的验收：矩阵 × 角色全组合、actFor 逐键相等、deny_code 闭集
//
// 这里的断言都**从矩阵驱动**（mechopsperm），不写第二份期望值：一旦有人改矩阵
// 而忘了改裁决路径，红的是这里，而不是等到线上某个人少了一个按钮。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// fakePermIAM 是只实现 T-51 所需两个只读方法的端口替身。
//
// Allow 恒 false：enforce 档下裁决不应该再走它 —— 如果哪天有人把
// IAM.Allow 塞回 AllowedReason，本文件的组合用例会大面积变红。
type fakePermIAM struct {
	roles map[string]string        // centre → role
	allowCalls int                 // 记录 Allow 被调用次数（应为 0）
}

func (f *fakePermIAM) DomainsOf(context.Context, uint64) ([]string, error) {
	out := make([]string, 0, len(f.roles))
	for dom := range f.roles {
		out = append(out, dom)
	}
	return out, nil
}

func (f *fakePermIAM) Allow(context.Context, uint64, string, string, string) (bool, error) {
	f.allowCalls++
	return false, nil
}

func (f *fakePermIAM) Domains() ([]string, error) { return nil, nil }

func (f *fakePermIAM) MechopsRolesOf(context.Context, uint64) (map[string]string, error) {
	out := make(map[string]string, len(f.roles))
	for dom, role := range f.roles {
		out[dom] = role
	}
	return out, nil
}

func (f *fakePermIAM) MechopsGrantsOf(_ context.Context, role string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, key := range mechopsperm.KeysOf(role) {
		out[key] = struct{}{}
	}
	return out, nil
}

// TestActForMatchesMatrix 是"actFor 与矩阵第三次漂移"的疫苗（设计 §零⑤）：
// 每一个键的动作分桶必须与矩阵声明的 act 相等。`:plan` 就落错过一次。
func TestActForMatchesMatrix(t *testing.T) {
	for _, key := range mechopsperm.Keys {
		if got, want := actFor(key), mechopsperm.ActOf(key); got != want {
			t.Errorf("actFor(%q) = %q, matrix says %q", key, got, want)
		}
	}
}

// TestClosedSetIsTheMatrix: AllObjActs 必须就是矩阵，不是第三份定义。
func TestClosedSetIsTheMatrix(t *testing.T) {
	acts := AllObjActs()
	if len(acts) != mechopsperm.KeyCount {
		t.Fatalf("AllObjActs() = %d, want %d", len(acts), mechopsperm.KeyCount)
	}
	seen := map[string]bool{}
	for _, k := range acts {
		seen[k] = true
	}
	for _, k := range mechopsperm.Keys {
		if !seen[k] {
			t.Errorf("矩阵的键 %q 不在 AllObjActs() 里", k)
		}
	}
}

// TestPermissionsMeMatchesMatrixForEveryRole 是 44 × 5 的全组合：每个角色在
// enforce 档下拿到的 objs 必须与矩阵那一列逐键相等（不多不少）。
func TestPermissionsMeMatchesMatrixForEveryRole(t *testing.T) {
	for _, role := range mechopsperm.Roles {
		t.Run(role, func(t *testing.T) {
			iam := &fakePermIAM{roles: map[string]string{"dom:a": role}}
			svc := New(Options{IAM: iam})
			sc := Scope{
				UserID: 42, Domains: []string{"dom:a"},
				MechopsRoles: map[string]string{"dom:a": role},
				RBACMode:     string(mechopsperm.ModeEnforce),
			}
			view, err := svc.PermissionsMe(context.Background(), sc)
			if err != nil {
				t.Fatalf("PermissionsMe: %v", err)
			}
			got := map[string]bool{}
			for _, k := range view.Objs {
				got[k] = true
			}
			want := mechopsperm.KeysOf(role)
			if len(view.Objs) != len(want) {
				t.Fatalf("%s objs = %d, matrix column = %d", role, len(view.Objs), len(want))
			}
			for _, k := range want {
				if !got[k] {
					t.Errorf("%s 少了 %q", role, k)
				}
			}
			for k := range got {
				if !mechopsperm.Has(k) {
					t.Errorf("%s 拿到了闭集外的键 %q", role, k)
				}
			}
			if iam.allowCalls != 0 {
				t.Errorf("enforce 档下调了 IAM.Allow %d 次：裁决不该再问会被通配命中的问题",
					iam.allowCalls)
			}
		})
	}
}

// TestPermissionsMeUnionsCentresForMixedRoles: 混合角色的 objs 是各中心键的并集，
// 并且 roles / role / mixed_roles 三个字段按 §4.5 的分工取值。
func TestPermissionsMeUnionsCentresForMixedRoles(t *testing.T) {
	iam := &fakePermIAM{}
	svc := New(Options{IAM: iam})
	sc := Scope{
		UserID: 42, Domains: []string{"dom:a", "dom:b"},
		MechopsRoles: map[string]string{"dom:a": RoleSection, "dom:b": RoleField},
		RBACMode:     string(mechopsperm.ModeEnforce),
	}
	view, err := svc.PermissionsMe(context.Background(), sc)
	if err != nil {
		t.Fatalf("PermissionsMe: %v", err)
	}
	union := map[string]bool{}
	for _, role := range []string{RoleSection, RoleField} {
		for _, k := range mechopsperm.KeysOf(role) {
			union[k] = true
		}
	}
	if len(view.Objs) != len(union) {
		t.Fatalf("objs = %d, want %d（S ∪ F 的并集）", len(view.Objs), len(union))
	}
	for _, k := range view.Objs {
		if !union[k] {
			t.Fatalf("objs 里出现了并集外的键 %q", k)
		}
	}
	// roles 是权威字段；混合角色的 role 必须是空串（否则前端会拿它判按钮）。
	if view.Roles["dom:a"] != RoleSection || view.Roles["dom:b"] != RoleField {
		t.Fatalf("roles = %v", view.Roles)
	}
	if view.Role != "" {
		t.Fatalf("混合角色的 role = %q, want \"\"（唯一角色时才给值）", view.Role)
	}
	if !view.MixedRoles {
		t.Fatal("mixed_roles = false，want true")
	}
	// 单角色时 role 有值、mixed_roles 为 false —— 90% 的调用方零改动。
	single := sc
	single.MechopsRoles = map[string]string{"dom:a": RoleSection, "dom:b": RoleSection}
	view, err = svc.PermissionsMe(context.Background(), single)
	if err != nil {
		t.Fatalf("PermissionsMe(single): %v", err)
	}
	if view.Role != RoleSection || view.MixedRoles {
		t.Fatalf("单角色：role = %q mixed = %v, want (%q,false)", view.Role, view.MixedRoles, RoleSection)
	}
}

// TestAllowedReasonDenyCodes 覆盖闭集的四个出口（超管不产生拒绝，故只有四个）。
func TestAllowedReasonDenyCodes(t *testing.T) {
	iam := &fakePermIAM{roles: map[string]string{"dom:a": RoleViewer}}
	svc := New(Options{IAM: iam})
	enforce := func(sc Scope) Scope {
		sc.RBACMode = string(mechopsperm.ModeEnforce)
		return sc
	}

	// ① 闭集外：一律 no_key，且不查任何后端。
	iam.allowCalls = 0
	ok, code := svc.AllowedReason(context.Background(), enforce(Scope{UserID: 42}), "mechops:nope:list")
	if ok || code != DenyNoKey {
		t.Fatalf("未知键 = (%v,%q), want (false,no_key)", ok, code)
	}
	if iam.allowCalls != 0 {
		t.Fatal("未知键不该触发任何后端查询")
	}

	// ② 超管短路。
	if ok, code := svc.AllowedReason(context.Background(), enforce(Scope{UserID: 1, IsSuperuser: true}), "mechops:iam:list"); !ok || code != "" {
		t.Fatalf("超管 = (%v,%q), want (true,\"\")", ok, code)
	}

	// ③④ 有角色但矩阵没有这个键 → no_key。
	sc := enforce(Scope{UserID: 42, Domains: []string{"dom:a"}, MechopsRoles: map[string]string{"dom:a": RoleViewer}})
	if ok, code := svc.AllowedReason(context.Background(), sc, "mechops:iam:list"); ok || code != DenyNoKey {
		t.Fatalf("viewer 拿 iam:list = (%v,%q), want (false,no_key)", ok, code)
	}
	if ok, code := svc.AllowedReason(context.Background(), sc, "mechops:resources:list"); !ok || code != "" {
		t.Fatalf("viewer 拿 resources:list = (%v,%q), want (true,\"\")", ok, code)
	}
	// 一个角色都没有 → role_unresolved（不是 no_key：原因不同，运维要能分辨）。
	none := enforce(Scope{UserID: 42, Domains: []string{"dom:a"}})
	if ok, code := svc.AllowedReason(context.Background(), none, "mechops:resources:list"); ok || code != DenyRoleUnresolved {
		t.Fatalf("无角色 = (%v,%q), want (false,role_unresolved)", ok, code)
	}
	// ⚠️ 关键的一条：enforce 档下"没有 mechops g 行"不许退回平台角色。
	// 平台 member 若在这里拿到 operator 列，收口就白做了（member 保住 25 键）。
	// 同理，H5 会话（FieldScopeFor 构造的 Scope 恒无 MechopsRoles）在回填之前
	// 会被整片 403 —— 这是设计 §零⑨ / §十二 12.1 ③ 的已知门禁，不是 bug。
	member := enforce(Scope{UserID: 42, Role: "member", Domains: []string{"dom:a"}})
	if ok, code := svc.AllowedReason(context.Background(), member, "mechops:orders:list"); ok || code != DenyRoleUnresolved {
		t.Fatalf("平台 member（无 mechops 角色）= (%v,%q), want (false,role_unresolved)", ok, code)
	}
	h5 := enforce(FieldScopeFor(&H5Identity{UserID: 7}))
	if ok, code := svc.AllowedReason(context.Background(), h5, "mechops:h5:use"); ok || code != DenyRoleUnresolved {
		t.Fatalf("H5 会话（未回填）= (%v,%q), want (false,role_unresolved)", ok, code)
	}
	// 每个出口的 code 都必须在闭集里，且不得为空。
	for _, c := range []DenyCode{DenyNoKey, DenyOutOfCenter, DenyOutOfAssignee, DenyOutOfScanScope, DenyRoleUnresolved} {
		if !IsDenyCode(string(c)) {
			t.Errorf("%q 不在 deny_code 闭集里", c)
		}
		if string(DenyCodeOrFallback(c)) != string(c) {
			t.Errorf("DenyCodeOrFallback(%q) 改写了闭集内的值", c)
		}
	}
	if DenyCodeOrFallback("") != DenyRoleUnresolved {
		t.Fatal("空 deny_code 必须兜底成 role_unresolved（P0-6.3 不许留空）")
	}
}

// TestShadowModeReturnsLegacyAnswer: shadow 档返回旧路径的答案，只记日志。
func TestShadowModeReturnsLegacyAnswer(t *testing.T) {
	// 旧路径：casbin Allow 说可以（fixture 的 allow 恒 false，这里用 roleFallback）。
	iam := &fakePermIAM{roles: map[string]string{"dom:a": RoleViewer}}
	svc := New(Options{IAM: iam})
	sc := Scope{
		UserID: 42, Role: RoleAdmin, Domains: []string{"dom:a"},
		MechopsRoles: map[string]string{"dom:a": RoleViewer},
		RBACMode:     string(mechopsperm.ModeShadow),
	}
	// 旧路径：IAM.Allow=false → IsSuperuser=false → roleAllows("admin") = 全部 → true。
	// 新路径：viewer 没有 iam:list → false。shadow 必须返回旧答案 true。
	if ok := svc.Allowed(context.Background(), sc, "mechops:iam:list"); !ok {
		t.Fatal("shadow 档没返回旧路径的答案（会把灰度期的行为提前收紧）")
	}
	// enforce 档同一份 scope 必须是 false —— 两组答案确实不同，shadow 才有意义。
	sc.RBACMode = string(mechopsperm.ModeEnforce)
	if ok := svc.Allowed(context.Background(), sc, "mechops:iam:list"); ok {
		t.Fatal("enforce 档放过了 viewer 的 iam:list")
	}
}
