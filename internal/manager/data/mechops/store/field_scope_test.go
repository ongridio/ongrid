package store

// ---------------------------------------------------------------------------
// T-56：F 的行级隔离在真实库上的验收（谓词必须下推到 SQL）。
//
// 两条可见性规则：
//   工单：assignee_id = 我
//   设备：我名下工单里的设备 ∪ last_scanned_by = 我
//
// 每条都配一条"不带谓词时能看到全部"的对照 —— 否则"只返回 1 条"可能只是
// 因为库里就 1 条。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func seedOrderFor(t *testing.T, repo *Repo, no string, assignee uint64, resourceID uint64) *mechops.WorkOrder {
	t.Helper()
	o := &mechops.WorkOrder{
		OrderNo: no, Title: no, PrimaryResourceID: resourceID,
		ResourceIDsJSON: "[]", LevelCode: "P3", Status: "pending",
		SectionCode: "SEC-1", SiteCode: "SITE-1", Dom: "dom-a",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}",
	}
	if assignee > 0 {
		id := assignee
		o.AssigneeID = &id
	}
	ev := &mechops.WorkOrderEvent{EventType: "created", ToStatus: "pending"}
	if err := repo.CreateOrder(context.Background(), o, ev); err != nil {
		t.Fatalf("seed order %s: %v", no, err)
	}
	return o
}

// 验收 2：F 只看到自己的单。
//
// T-51 起判据叫 fieldDoms()（"哪些中心是 F"），单中心纯 F 的形态不变 ——
// 本用例守的就是"形态没变"这一半。
func TestFieldScopeSeesOwnOrders(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	mine := seedOrderFor(t, repo, "WO-MINE", 42, 1)
	seedOrderFor(t, repo, "WO-OTHER", 43, 2)
	seedOrderFor(t, repo, "WO-NONE", 0, 3)

	// 对照：不带谓词时三张都在（证明"只看到 1 张"不是库里只有 1 张）。
	all, total, err := repo.ListOrders(ctx, biz.ListOrdersQuery{Page: biz.Page{Page: 1, PageSize: 50}})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if total != 3 || len(all) != 3 {
		t.Fatalf("对照：全部工单 = %d/%d, want 3/3", len(all), total)
	}

	field, total, err := repo.ListOrders(ctx, biz.ListOrdersQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, AssigneeID: 42,
	})
	if err != nil {
		t.Fatalf("list mine: %v", err)
	}
	if total != 1 || len(field) != 1 {
		t.Fatalf("F 看到 %d/%d 张单, want 1/1", len(field), total)
	}
	if field[0].ID != mine.ID {
		t.Fatalf("F 看到的是别人的单：%s", field[0].OrderNo)
	}
}

// 验收 3：F 只看到"工单里的设备 + 自己扫过的设备"。
func TestFieldSeesOnlyWorkOrderAndScannedDevices(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	inOrder := seedResource(t, repo, "CAM-IN-ORDER", "dom-a", mechops.LifecycleInService)
	scanned := seedResource(t, repo, "CAM-SCANNED", "dom-a", mechops.LifecycleInService)
	foreign := seedResource(t, repo, "CAM-FOREIGN", "dom-a", mechops.LifecycleInService)

	seedOrderFor(t, repo, "WO-1", 42, inOrder.ID)
	// 我扫过它：写侧用的是 FieldUserID(sc) 的十进制字符串（T-25 的写路径）。
	scanUser := biz.FieldUserID(biz.Scope{UserID: 42, Role: biz.RoleField})
	if err := db.Exec(`UPDATE mechops_resources SET last_scanned_by = ? WHERE id = ?`, scanUser, scanned.ID).Error; err != nil {
		t.Fatalf("mark scanned: %v", err)
	}

	// 对照：不带谓词三台都在。
	_, total, err := repo.ListResources(ctx, biz.ResourceQuery{Page: biz.Page{Page: 1, PageSize: 50}})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if total != 3 {
		t.Fatalf("对照：全部设备 = %d, want 3", total)
	}

	got, total, err := repo.ListResources(ctx, biz.ResourceQueryForField(
		biz.Scope{UserID: 42, Role: biz.RoleField}, biz.ResourceQuery{Page: biz.Page{Page: 1, PageSize: 50}},
	))
	if err != nil {
		t.Fatalf("list field: %v", err)
	}
	if total != 2 || len(got) != 2 {
		t.Fatalf("F 看到 %d/%d 台设备, want 2/2（工单里 1 + 扫过 1）", len(got), total)
	}
	byCode := map[string]bool{}
	for _, r := range got {
		byCode[r.ResourceCode] = true
	}
	if !byCode["CAM-IN-ORDER"] || !byCode["CAM-SCANNED"] {
		t.Fatalf("F 的设备集合不对：%v（want 工单里 + 扫过的）", byCode)
	}
	if byCode["CAM-FOREIGN"] {
		t.Fatal("F 看到了与自己无关的设备")
	}
	_ = foreign

	// 别人的扫描记录不该让 F 看到那台设备。
	otherUser := biz.FieldUserID(biz.Scope{UserID: 43, Role: biz.RoleField})
	if err := db.Exec(`UPDATE mechops_resources SET last_scanned_by = ? WHERE id = ?`, otherUser, foreign.ID).Error; err != nil {
		t.Fatalf("mark other scanned: %v", err)
	}
	got, _, err = repo.ListResources(ctx, biz.ResourceQueryForField(
		biz.Scope{UserID: 43, Role: biz.RoleField}, biz.ResourceQuery{Page: biz.Page{Page: 1, PageSize: 50}},
	))
	if err != nil {
		t.Fatalf("list other field: %v", err)
	}
	if len(got) != 1 || got[0].ResourceCode != "CAM-FOREIGN" {
		t.Fatalf("F(43) 看到 %d 台设备，want 只有自己扫过的那台", len(got))
	}
}

// 验收 4 的存储侧对照：非 F 角色（不带谓词）看到的还是全部。
func TestNonFieldSeesEverything(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	seedOrderFor(t, repo, "WO-A", 42, 1)
	seedOrderFor(t, repo, "WO-B", 43, 2)

	// operator 的查询：AssigneeID 恒为 0 → 无谓词 → 两张都看得到。
	q := biz.OrderListQuery(biz.Scope{UserID: 42, Role: biz.RoleOperator, Domains: []string{"dom-a"}},
		biz.Page{Page: 1, PageSize: 50}, biz.OrderListFilter{})
	rows, total, err := repo.ListOrders(ctx, q)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("operator 只看到 %d/%d 张单, want 2/2（非 F 不受隔离影响）", len(rows), total)
	}
}
