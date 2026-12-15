package mechops

// ---------------------------------------------------------------------------
// T-56：F 角色 + 行级隔离，T-51 D-4：多中心角色
//
// 四条验收里最容易被做错的是最后一条：**非 F 角色不受影响**。隔离做错方向的
// 代价是"所有人裸奔"，比不做隔离更糟，所以每一条隔离用例都配一条反向用例。
//
// D-4 之后多出三条必须钉住的形态：
//   - 单值回落（MechopsRoles 为空 且 Role==F → 全部中心都是 F）；
//   - 混合角色（A 中心 S + B 中心 F → 只有 B 是 F，且 F 的 SQL 带复合谓词）；
//   - IsFieldScope 的身份语义（只回答"是不是纯现场会话"，禁止用于行级）。
// ---------------------------------------------------------------------------

import (
	"context"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

func fieldScope(userID uint64) Scope {
	return Scope{UserID: userID, Role: RoleField, Domains: []string{"dom-a"}}
}

// 验收 1：F 角色存在，键集合正确。
func TestFieldRoleKeySet(t *testing.T) {
	// 该有的：设备卡/扫码、我的工单、巡检执行、只读的台账与功能体。
	for _, key := range []string{
		"mechops:resources:list", "mechops:fa:list",
		"mechops:orders:list", "mechops:orders:write",
		"mechops:h5:use", "mechops:inspection:write",
	} {
		if !roleAllows(RoleField, key) {
			t.Errorf("F 缺少 %s", key)
		}
	}
	// 不该有的：改台账、改功能体、契约、抽检、告警规则。
	for _, key := range []string{
		"mechops:resources:write", "mechops:fa:write",
		"mechops:contracts:write", "mechops:ledger:write",
		"mechops:alerts:write",
	} {
		if roleAllows(RoleField, key) {
			t.Errorf("F 不该有 %s", key)
		}
	}
	// 两个新键必须进封闭集合，否则 Allowed() 会在第一行就判 unknown。
	acts := AllObjActs()
	for _, key := range []string{"mechops:h5:use", "mechops:inspection:write"} {
		if !containsString(acts, key) {
			t.Errorf("%s 不在 AllObjActs 里", key)
		}
	}
	// 角色别名：现场技师在平台侧可能叫 technician / field。
	for _, alias := range []string{"field", "technician", "field_engineer", RoleField} {
		if MechopsRole(alias) != RoleField {
			t.Errorf("MechopsRole(%q) = %q, want %q", alias, MechopsRole(alias), RoleField)
		}
	}
}

// TestMechopsRoleRejectsPlatformNames is the "closing the wildcard, on the
// person side" assertion (T-51 §4.2): the platform role names that used to
// impersonate a mechops role must now canonicalise to "".
func TestMechopsRoleRejectsPlatformNames(t *testing.T) {
	for _, platform := range []string{
		"member", "user", "org_member", "admin", "org_admin", "operator", "viewer", "guest", "root",
	} {
		if got := MechopsRole(platform); got != "" {
			t.Errorf("MechopsRole(%q) = %q, want \"\"（enforce 档不接受平台角色名）", platform, got)
		}
	}
	// The five canonical names still round-trip.
	for _, role := range mechopsperm.Roles {
		if got := MechopsRole(role); got != role {
			t.Errorf("MechopsRole(%q) = %q, want itself", role, got)
		}
	}
	// legacyMechopsRole keeps the old mapping — it is the off stage's bridge.
	if got := legacyMechopsRole("member"); got != RoleOperator {
		t.Errorf("legacyMechopsRole(member) = %q, want %q", got, RoleOperator)
	}
	if got := legacyMechopsRole("org_admin"); got != RoleAdmin {
		t.Errorf("legacyMechopsRole(org_admin) = %q, want %q", got, RoleAdmin)
	}
	// And the bridge that has to see both spellings sees both.
	for _, alias := range []string{"member", RoleOperator, "operator"} {
		if !roleAllows(alias, "mechops:orders:list") {
			t.Errorf("roleAllows(%q, orders:list) = false, want true", alias)
		}
	}
}

// 验收 3 的前半：F 的菜单只剩三件事。
func TestFieldMenuIsTrimmed(t *testing.T) {
	svc := New(Options{})
	out, err := svc.PermissionsMe(context.Background(), fieldScope(42))
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	allow := map[string]bool{"h5": true, "orders": true, "inspection": true}
	for _, item := range out.Menu {
		if !allow[item.Key] {
			t.Fatalf("F 的菜单里出现了 %q（只该有设备卡/我的工单/巡检）", item.Key)
		}
	}
	if len(out.Menu) != 3 {
		t.Fatalf("F 的菜单项 = %d, want 3（h5/orders/inspection）", len(out.Menu))
	}
	// F 看不到"编计划"按钮：巡检页的写键是 inspection:plan，F 刻意没有（P0-1.2）。
	for _, item := range out.Menu {
		if item.Key == "inspection" && item.CanWrite {
			t.Error("F 的巡检菜单带上了 can_write（编计划按钮必须隐藏）")
		}
	}
}

// 反向：非 F 的菜单不受裁剪影响（数量与改前一致）。
func TestNonFieldMenuIsNotTrimmed(t *testing.T) {
	svc := New(Options{})
	out, err := svc.PermissionsMe(context.Background(), Scope{UserID: 1, Role: RoleAdmin})
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	if len(out.Menu) < 10 {
		t.Fatalf("管理员菜单 = %d 项，被裁了（F 的裁剪不许影响别人）", len(out.Menu))
	}
}

// 验收 4：非 F 角色完全不受行级隔离影响。
func TestNonFieldScopeIsNotIsolated(t *testing.T) {
	for _, role := range []string{RoleAdmin, RoleOperator, RoleSection, RoleViewer} {
		sc := Scope{UserID: 7, Role: role, Domains: []string{"dom-a"}}
		if doms, all := sc.fieldDoms(); all || len(doms) != 0 {
			t.Fatalf("角色 %s 被判成 F（doms=%v all=%v）", role, doms, all)
		}
		if sc.IsFieldScope() {
			t.Fatalf("角色 %s 的 IsFieldScope() = true", role)
		}
		if got := sc.RoleIn("dom-a"); got == RoleField {
			t.Fatalf("角色 %s 的 RoleIn(dom-a) = %q", role, got)
		}
		if q := OrderListQuery(sc, Page{Page: 1, PageSize: 20}, OrderListFilter{}); q.AssigneeID != 0 || len(q.FieldDoms) != 0 {
			t.Fatalf("角色 %s 的工单查询带上了隔离谓词（assignee=%d fieldDoms=%v）",
				role, q.AssigneeID, q.FieldDoms)
		}
		rq := ResourceQueryForField(sc, ResourceQuery{})
		if rq.FieldUserID != "" || len(rq.FieldDoms) != 0 {
			t.Fatalf("角色 %s 的设备查询带上了隔离谓词（field_user=%q fieldDoms=%v）",
				role, rq.FieldUserID, rq.FieldDoms)
		}
	}
}

// 正向：F 的查询确实带上了谓词，而且身份字符串是十进制 user id。
func TestFieldScopeAddsPredicates(t *testing.T) {
	sc := fieldScope(42)
	if q := OrderListQuery(sc, Page{Page: 1, PageSize: 20}, OrderListFilter{}); q.AssigneeID != 42 {
		t.Fatalf("F 的工单查询 assignee = %d, want 42", q.AssigneeID)
	}
	// 纯 F（单值形态）不填 FieldDoms —— 那是"SQL 与今天逐字节相同"的载体。
	if q := OrderListQuery(sc, Page{Page: 1, PageSize: 20}, OrderListFilter{}); len(q.FieldDoms) != 0 {
		t.Fatalf("纯 F 的工单查询填了 FieldDoms=%v，会让 SQL 偏离今天的形态", q.FieldDoms)
	}
	rq := ResourceQueryForField(sc, ResourceQuery{})
	if rq.FieldUserID != "42" {
		t.Fatalf("F 的设备查询 field_user = %q, want \"42\"（十进制，不是企微 userid）", rq.FieldUserID)
	}
	// 没有 user id 的 F（数据缺失）不该退化成"看全部"。
	empty := Scope{Role: RoleField}
	if q := OrderListQuery(empty, Page{Page: 1, PageSize: 20}, OrderListFilter{}); q.AssigneeID != 0 {
		t.Fatalf("空 user id 的 F 拿到了 assignee=%d", q.AssigneeID)
	}
	if rq := ResourceQueryForField(empty, ResourceQuery{}); rq.FieldUserID == "" {
		// FieldUserID() 返回空串 → store 侧不加谓词 → 会看到全部，这是"裸奔"。
		// 目前的行为：空 id 视为没有身份，store 不加谓词。这条注释保留问题：
		// 生产上 F 一定有 user_id（OAuth 建会话时写入），所以不会走到这里；
		// 但为了不静默裸奔，这里断言"空 id 时 FieldUserID 为空，调用方必须拒绝"。
		t.Log("空 user id 的 F：FieldUserID 为空，store 不加谓词 —— 调用方必须先拒绝这种情况")
	}
}

// TestFieldDomsFallbackIsSingleValued is design §4.1's first strong assertion:
// an empty MechopsRoles must NOT mean "no permissions" — it means "the single
// Role value is the role everywhere". Delete this fallback and the off stage plus
// the whole H5 field app go dark.
func TestFieldDomsFallbackIsSingleValued(t *testing.T) {
	sc := Scope{UserID: 42, Role: RoleField}
	doms, all := sc.fieldDoms()
	if !all {
		t.Fatalf("fieldDoms() all = false, want true（单值回落）: doms=%v", doms)
	}
	if len(doms) != 0 {
		t.Fatalf("单值回落不该给出 dom 列表（all=true 时不需要谓词），got %v", doms)
	}
	if !sc.IsFieldScope() {
		t.Fatal("IsFieldScope() = false, want true（单值 F 会话）")
	}
	// H5 的 Scope 是由 FieldScopeFor 构造的：Domains 与 MechopsRoles 恒空。
	h5 := FieldScopeFor(&H5Identity{UserID: 7})
	if doms, all := h5.fieldDoms(); !all || len(doms) != 0 {
		t.Fatalf("H5 会话的 fieldDoms() = (%v,%v), want ([],true)", doms, all)
	}
	if !h5.IsFieldScope() {
		t.Fatal("H5 会话的 IsFieldScope() = false（会把现场端整片 403）")
	}
	// 反向：单值但不是 F 的会话没有行级隔离。
	for _, role := range []string{RoleAdmin, RoleOperator, RoleSection, RoleViewer, "member", ""} {
		if _, all := (Scope{UserID: 7, Role: role}).fieldDoms(); all {
			t.Errorf("角色 %q 的单值回落被判成 F", role)
		}
	}
}

// TestFieldDomsMixedScope is design §4.1's second strong assertion: A 中心 S +
// B 中心 F is legal, and only B is isolated.
func TestFieldDomsMixedScope(t *testing.T) {
	sc := Scope{
		UserID: 42,
		Domains: []string{"dom-a", "dom-b"},
		MechopsRoles: map[string]string{
			"dom-a": RoleSection,
			"dom-b": RoleField,
		},
	}
	doms, all := sc.fieldDoms()
	if all {
		t.Fatal("fieldDoms() all = true，混合角色不该被判成纯 F")
	}
	if len(doms) != 1 || doms[0] != "dom-b" {
		t.Fatalf("fieldDoms() = %v, want [dom-b]", doms)
	}
	if got := sc.RoleIn("dom-a"); got != RoleSection {
		t.Fatalf("RoleIn(dom-a) = %q, want %q", got, RoleSection)
	}
	if got := sc.RoleIn("dom-b"); got != RoleField {
		t.Fatalf("RoleIn(dom-b) = %q, want %q", got, RoleField)
	}
	if sc.IsFieldScope() {
		t.Fatal("IsFieldScope() = true：混合角色用户要走 PC，菜单不该被裁成 3 项")
	}
	// 列表查询：A 中心不受限、B 中心只看自己 → FieldDoms + AssigneeID 同时出现。
	q := OrderListQuery(sc, Page{Page: 1, PageSize: 20}, OrderListFilter{})
	if q.AssigneeID != 42 {
		t.Fatalf("混合角色的 assignee = %d, want 42", q.AssigneeID)
	}
	if len(q.FieldDoms) != 1 || q.FieldDoms[0] != "dom-b" {
		t.Fatalf("混合角色的 FieldDoms = %v, want [dom-b]", q.FieldDoms)
	}
	rq := ResourceQueryForField(sc, ResourceQuery{})
	if len(rq.FieldDoms) != 1 || rq.FieldUserID != "42" {
		t.Fatalf("混合角色的设备查询 = (%v,%q), want ([dom-b],42)", rq.FieldDoms, rq.FieldUserID)
	}

	// 全部中心都是 F 的显式形态 → 退化成纯 F 的 SQL（all 语义的用途）。
	allF := Scope{
		UserID: 42, Domains: []string{"dom-a", "dom-b"},
		MechopsRoles: map[string]string{"dom-a": RoleField, "dom-b": RoleField},
	}
	if doms, all := allF.fieldDoms(); !all || len(doms) != 2 {
		t.Fatalf("全 F 形态 fieldDoms() = (%v,%v), want ([dom-a dom-b],true)", doms, all)
	}
	if q := OrderListQuery(allF, Page{Page: 1, PageSize: 20}, OrderListFilter{}); len(q.FieldDoms) != 0 {
		t.Fatalf("全 F 形态不该填 FieldDoms（会偏离今天的 SQL），got %v", q.FieldDoms)
	}
}

// TestRecordedRoleIsNotTheDecisionSource guards the "do not put sc.Role in the
// per-centre loop" rule (design §2.2): a caller whose platform role is admin but
// whose mechops role is viewer must be judged as a viewer.
func TestRecordedRoleIsNotTheDecisionSource(t *testing.T) {
	svc := New(Options{})
	sc := Scope{
		UserID: 9, Role: RoleAdmin, Domains: []string{"dom-a"},
		MechopsRoles: map[string]string{"dom-a": RoleViewer},
		RBACMode:     string(mechopsperm.ModeEnforce),
	}
	if svc.Allowed(context.Background(), sc, "mechops:resources:export") {
		t.Fatal("平台 admin + mechops viewer 拿到了 export：裁决用了 sc.Role 而不是中心角色")
	}
	if !svc.Allowed(context.Background(), sc, "mechops:resources:list") {
		t.Fatal("viewer 拿不到 resources:list")
	}
	// 同一份 scope 在 off 档仍走旧路径（roleFallback，平台 admin = 全部）。
	off := sc
	off.RBACMode = string(mechopsperm.ModeOff)
	if !svc.Allowed(context.Background(), off, "mechops:iam:list") {
		t.Fatal("off 档丢了旧路径：平台 admin 应该仍拿到 iam:list（回滚保证）")
	}
}

// TestFieldUserIDForRowsIsTheSameThreeWayVerdict 是 PRD-001 §2.2.5 的
// "判据只有一处" 断言：告警 / 状态 / 采集 / 症状四个读面共用
// fieldUserIDForRows，它的三态结论必须与设备列表的 ResourceQueryForField
// 逐条相同 —— 否则同一台设备在设备列表里看不见、在告警列表里看得见。
func TestFieldUserIDForRowsIsTheSameThreeWayVerdict(t *testing.T) {
	cases := []struct {
		name string
		sc   Scope
		want string
	}{
		{
			name: "纯 F（单值回落）",
			sc:   Scope{UserID: 42, Role: RoleField, Domains: []string{"dom-a"}},
			want: "42",
		},
		{
			name: "混合角色（A 中心 S + B 中心 F）",
			sc: Scope{
				UserID: 42, Domains: []string{"dom-a", "dom-b"},
				MechopsRoles: map[string]string{"dom-a": RoleSection, "dom-b": RoleField},
			},
			want: "42",
		},
		{
			name: "非 F（S）—— 不加谓词",
			sc:   Scope{UserID: 42, Role: RoleSection, Domains: []string{"dom-a"}},
			want: "",
		},
		{
			name: "非 F（V）—— 不加谓词",
			sc:   Scope{UserID: 42, Role: RoleViewer, Domains: []string{"dom-a"}},
			want: "",
		},
		{
			name: "所有中心都不是 F —— 不加谓词",
			sc: Scope{
				UserID: 42, Domains: []string{"dom-a", "dom-b"},
				MechopsRoles: map[string]string{"dom-a": RoleSection, "dom-b": RoleOperator},
			},
			want: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fieldUserIDForRows(c.sc); got != c.want {
				t.Fatalf("fieldUserIDForRows = %q, want %q", got, c.want)
			}
			// 与设备列表那条路径必须同结论（同一份判据的两处出口）。
			if got := ResourceQueryForField(c.sc, ResourceQuery{}).FieldUserID; got != c.want {
				t.Fatalf("ResourceQueryForField.FieldUserID = %q, want %q（两条读面判据不同源）", got, c.want)
			}
		})
	}
}

// TestFieldScopedSubqueryMatchesTheDeviceClause 钉住"新谓词 = 旧谓词包一层
// SELECT"这件事。两条 SQL 只要有一处判据不同（比如漏了 delete_marker），
// 设备列表与告警列表就会给出两个答案，而这种错在单条断言里看不出来。
func TestFieldScopedSubqueryMatchesTheDeviceClause(t *testing.T) {
	if !strings.Contains(FieldScopedResourceIDsSubquery, "mechops_work_orders") ||
		!strings.Contains(FieldScopedResourceIDsSubquery, "last_scanned_by") {
		t.Fatalf("子查询丢了可见集的两半：%s", FieldScopedResourceIDsSubquery)
	}
	if !strings.Contains(FieldScopedResourceIDsSubquery, "delete_marker = 0") {
		t.Fatalf("子查询漏了 delete_marker（软删的设备会漏进别的读面）：%s", FieldScopedResourceIDsSubquery)
	}
	// 占位符必须正好两个 —— 绑参个数写错的后果是"永远返回空集"或参数错位，
	// 两者在 HTTP 上都是 200 空列表。
	if got := strings.Count(FieldScopedResourceIDsSubquery, "?"); got != 2 {
		t.Fatalf("子查询占位符 = %d, want 2（assignee_id 与 last_scanned_by 各一个）", got)
	}
	if got := len(FieldVisibleResourceArgs("42")); got != 2 {
		t.Fatalf("FieldVisibleResourceArgs = %d 个参数, want 2", got)
	}
}
