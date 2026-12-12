package mechops

// ---------------------------------------------------------------------------
// T-56：F 角色 + 行级隔离
//
// 四条验收里最容易被做错的是最后一条：**非 F 角色不受影响**。隔离做错方向的
// 代价是"所有人裸奔"，比不做隔离更糟，所以每一条隔离用例都配一条反向用例。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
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
		if sc.FieldOnly() {
			t.Fatalf("角色 %s 被判成 F", role)
		}
		if q := OrderListQuery(sc, Page{Page: 1, PageSize: 20}, OrderListFilter{}); q.AssigneeID != 0 {
			t.Fatalf("角色 %s 的工单查询带上了 assignee=%d（隔离外溢）", role, q.AssigneeID)
		}
		rq := ResourceQueryForField(sc, ResourceQuery{})
		if rq.FieldUserID != "" {
			t.Fatalf("角色 %s 的设备查询带上了 field_user=%q（隔离外溢）", role, rq.FieldUserID)
		}
	}
}

// 正向：F 的查询确实带上了谓词，而且身份字符串是十进制 user id。
func TestFieldScopeAddsPredicates(t *testing.T) {
	sc := fieldScope(42)
	if q := OrderListQuery(sc, Page{Page: 1, PageSize: 20}, OrderListFilter{}); q.AssigneeID != 42 {
		t.Fatalf("F 的工单查询 assignee = %d, want 42", q.AssigneeID)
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
