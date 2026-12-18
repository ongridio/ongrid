package store

// ---------------------------------------------------------------------------
// T-29 T01 验收：`mechops_work_orders` 的两列判重键（fa_id / fault_family）
//
// 四件事，逐条对应设计 §2.4：
//
//	① fa_id 可空（NotNull = 0）—— NULL 是**一个真实状态**（现场报修 /
//	   台账整改 / 设备不属于任何活跃 FA），不是"忘了填"；
//	② fault_family 非空且默认 ''，且 **size:64** 与 alert_incidents 逐字
//	   一致（SQLite 把 VARCHAR 折成 TEXT，长度只能在 gorm tag 层校）；
//	③ 写一行 FaID=nil 不报错、读回也是 nil（0 当哨兵会与自增 id 混为一谈）；
//	④ `LiveSince` 占位谓词在四种状态上各一条（关单冷却的口径在这里，
//	   biz 的 orderOccupiesDedupeSlot 只是同一口径的 Go 侧镜像）。
//
// 方言说明：SQLite 的 pragma 只能校可空性 / 默认值，列长度必须反射 gorm tag
// —— 与 s0_schema_conformance_test.go 同一做法、同一理由。
// ---------------------------------------------------------------------------

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestOrderFaultScopeColumns 断言两列的 DDL 形状。
func TestOrderFaultScopeColumns(t *testing.T) {
	t.Parallel()
	// newIsolatedDB 而不是 testDB：testDB 是全进程共享的 `file::memory:` 库
	// （migrate_test 用它断言"建表清单"），在这上面写业务行会污染同进程里
	// 其它用例的数据假设。本文件的断言是"列形状 + 谓词行为"，独立库足够。
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	info := tableInfo(t, db, "mechops_work_orders")
	fa, ok := info["fa_id"]
	if !ok {
		t.Fatal("mechops_work_orders 缺 fa_id 列（T-29 判重键的一半）")
	}
	if fa.NotNull != 0 {
		t.Fatal("fa_id 必须可空：NULL 是「无法归属功能体」这个真实状态，不是缺省")
	}

	fam, ok := info["fault_family"]
	if !ok {
		t.Fatal("mechops_work_orders 缺 fault_family 列（T-29 判重键的另一半）")
	}
	if fam.NotNull == 0 {
		t.Fatal("fault_family 必须 NOT NULL：空串表达「未归类」，不允许 NULL 作第五种状态")
	}
	// SQLite 把默认值原样回显成 `""`（含双引号字面量），MySQL 是 `''`；
	// 两种写法都表达"默认空串"，所以只断言"默认值是空串"这件事本身。
	if strings.Trim(fam.Dflt, `"'`) != "" {
		t.Fatalf("fault_family 默认值 = %q, want 空串", fam.Dflt)
	}
}

// TestOrderFaultFamilyTagMatchesAlertColumn 是"32 vs 64"那个坑的回归断言。
//
// 源列 alert_incidents.fault_family 是 size:64；按 32 建列时 MySQL 严格模式
// 会在 INSERT 报 1406、SQLite 静默截断 —— 两种方言两种表现，且**测试全绿**。
// SQLite 把 VARCHAR 折成 TEXT，所以只能在 tag 层钉住。
func TestOrderFaultFamilyTagMatchesAlertColumn(t *testing.T) {
	t.Parallel()
	field, ok := reflect.TypeOf(mechops.WorkOrder{}).FieldByName("FaultFamily")
	if !ok {
		t.Fatal("WorkOrder 缺 FaultFamily 字段")
	}
	tag := field.Tag.Get("gorm")
	if !strings.Contains(tag, "size:64") {
		t.Fatalf("FaultFamily 的 gorm tag = %q, want 含 size:64（与 alert_incidents 逐字一致）", tag)
	}
	if strings.Contains(tag, "size:32") {
		t.Fatalf("FaultFamily 的 gorm tag = %q：32 会在 MySQL 报 1406 / SQLite 静默截断", tag)
	}
	if !strings.Contains(tag, "idx_order_fa,priority:2") {
		t.Fatalf("FaultFamily 的 gorm tag = %q, want 复合索引 idx_order_fa 的第二列", tag)
	}
}

// TestOrderFaIDNullRoundTrip：NULL 能写能读，且读回是 nil（不是 0）。
func TestOrderFaIDNullRoundTrip(t *testing.T) {
	t.Parallel()
	// newIsolatedDB 而不是 testDB：testDB 是全进程共享的 `file::memory:` 库
	// （migrate_test 用它断言"建表清单"），在这上面写业务行会污染同进程里
	// 其它用例的数据假设。本文件的断言是"列形状 + 谓词行为"，独立库足够。
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	// 现场报修形状：没有 incident、没有 fa_id。
	field := &mechops.WorkOrder{
		OrderNo: "MO-NULL-FA", Title: "现场报修", PrimaryResourceID: 3101,
		ResourceIDsJSON: "[3101]", LevelCode: "P3", Status: mechops.OrderPending,
		FaID: nil, FaultFamily: "", ImpactScopeJSON: "{}", AttachmentsJSON: "[]",
		PropsJSON: `{"source":"field_report"}`, ReviewJSON: "{}",
	}
	if err := repo.CreateOrder(ctx, field, &mechops.WorkOrderEvent{EventType: mechops.WOEventCreated}); err != nil {
		t.Fatalf("FaID=nil 的行必须能写：%v", err)
	}
	got, err := repo.GetOrder(ctx, field.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if got.FaID != nil {
		t.Fatalf("fa_id 读回 = %v, want nil（0 当哨兵会与自增 id 混为一谈）", *got.FaID)
	}
	if got.FaultFamily != "" {
		t.Fatalf("fault_family 读回 = %q, want 空串（= 未归类）", got.FaultFamily)
	}

	// 有归属的形状：指针往返。
	faID := uint64(77)
	attributed := &mechops.WorkOrder{
		OrderNo: "MO-FA-77", Title: "告警单", PrimaryResourceID: 3102,
		ResourceIDsJSON: "[3102]", LevelCode: "P2", Status: mechops.OrderPending,
		FaID: &faID, FaultFamily: "unreachable",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: `{"source":"alert"}`, ReviewJSON: "{}",
	}
	if err := repo.CreateOrder(ctx, attributed, &mechops.WorkOrderEvent{EventType: mechops.WOEventCreated}); err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	got, err = repo.GetOrder(ctx, attributed.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if got.FaID == nil || *got.FaID != faID {
		t.Fatalf("fa_id = %v, want %d", got.FaID, faID)
	}
	if got.FaultFamily != "unreachable" {
		t.Fatalf("fault_family = %q, want unreachable", got.FaultFamily)
	}
}

// TestListOrdersLiveSincePredicate 是"哪些单还占着判重位"的 SQL 断言。
//
// 五行覆盖设计 §3.2 的三类（口径 = S-01 / r4 S-02b 收敛后）：
//   - pending 且建于 3 天前 → **仍占位**（OPEN 不看时间：开了三天没关的单若
//     失去占位资格，同一故障就会有两张在途单，MTTR 双计）
//   - resolved 且建于 3 天前 → 仍占位
//   - cancelled → 永不占位（取消的常见原因就是误报本身）
//   - closed 且 closed_at 在 1h 内 → **永不占位**（闭环即让位；S-01 推翻了旧的
//     "自 closed_at 冷却 24h"）
//   - closed 且 closed_at 在 25h 前 → 放行（与上一条同因：占位不看 closed_at）
func TestListOrdersLiveSincePredicate(t *testing.T) {
	t.Parallel()
	// newIsolatedDB 而不是 testDB：testDB 是全进程共享的 `file::memory:` 库
	// （migrate_test 用它断言"建表清单"），在这上面写业务行会污染同进程里
	// 其它用例的数据假设。本文件的断言是"列形状 + 谓词行为"，独立库足够。
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	now := time.Now()
	old := now.Add(-72 * time.Hour)
	faID := uint64(900)
	mk := func(no, status string, closedAt *time.Time) *mechops.WorkOrder {
		o := &mechops.WorkOrder{
			OrderNo: no, Title: no, PrimaryResourceID: 3101, ResourceIDsJSON: "[3101]",
			LevelCode: "P2", Status: status, FaID: &faID, FaultFamily: "unreachable",
			ClosedAt: closedAt, ImpactScopeJSON: "{}", AttachmentsJSON: "[]",
			PropsJSON: "{}", ReviewJSON: "{}",
		}
		if err := db.Create(o).Error; err != nil {
			t.Fatalf("create %s: %v", no, err)
		}
		// created_at 由 gorm 填 now；这里回写成 3 天前，证明"时间不参与 OPEN
		// 单的占位判定"（否则这条用例会靠 created_at 的新旧假绿）。
		if err := db.Model(&mechops.WorkOrder{}).Where("id = ?", o.ID).
			UpdateColumn("created_at", old).Error; err != nil {
			t.Fatalf("backdate %s: %v", no, err)
		}
		return o
	}
	closedRecent := now.Add(-1 * time.Hour)
	closedOld := now.Add(-25 * time.Hour)
	pending := mk("MO-LIVE-PENDING", mechops.OrderPending, nil)
	resolved := mk("MO-LIVE-RESOLVED", mechops.OrderResolved, nil)
	cancelled := mk("MO-LIVE-CANCELLED", mechops.OrderCancelled, nil)
	closedFresh := mk("MO-LIVE-CLOSED-FRESH", mechops.OrderClosed, &closedRecent)
	closedStale := mk("MO-LIVE-CLOSED-STALE", mechops.OrderClosed, &closedOld)

	since := now.Add(-biz.OrderDedupeCooldown)
	rows, _, err := repo.ListOrders(ctx, biz.ListOrdersQuery{
		Page: biz.Page{Page: 1, PageSize: 20},
		FaID: faID, FaultFamily: "unreachable", LiveSince: &since,
	})
	if err != nil {
		t.Fatalf("ListOrders: %v", err)
	}
	seen := map[uint64]bool{}
	for _, r := range rows {
		seen[r.ID] = true
	}
	for _, want := range []*mechops.WorkOrder{pending, resolved} {
		if !seen[want.ID] {
			t.Errorf("%s（%s）应当仍占判重位，却被 LiveSince 过滤掉了", want.OrderNo, want.Status)
		}
	}
	// closedFresh 曾是 want —— S-01（PRD FR-401「24 小时内**未闭环** → 409」）
	// 之后 closed 不论关得多近都不占位，r4 按 S-02b 把它移到 unwanted。
	for _, unwanted := range []*mechops.WorkOrder{cancelled, closedFresh, closedStale} {
		if seen[unwanted.ID] {
			t.Errorf("%s（%s）不该占判重位，却出现在结果里", unwanted.OrderNo, unwanted.Status)
		}
	}

	// 不带 LiveSince 时回到"纯过滤"语义（判重之外的两个调用方：症状转单反查、
	// "这张 FA 有哪些单"），三条被排除的行必须重新出现。
	rows, _, err = repo.ListOrders(ctx, biz.ListOrdersQuery{
		Page: biz.Page{Page: 1, PageSize: 20},
		FaID: faID, FaultFamily: "unreachable",
	})
	if err != nil {
		t.Fatalf("ListOrders: %v", err)
	}
	if len(rows) != 5 {
		t.Fatalf("不带 LiveSince 时返回 %d 行, want 5（LiveSince 是可选谓词，不是默认行为）", len(rows))
	}
}
