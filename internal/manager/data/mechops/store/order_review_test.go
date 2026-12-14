package store

// ---------------------------------------------------------------------------
// T-33 / FR-405 存储层验证（真 SQLite）
//
// 五组断言，都只在这一层能证：
//
//	① `TransitionOrder` 之外的唯一写入口：`UpdateOrder` 的白名单含两列，
//	   否则关单写了 review_due_at 也落不了库（Select 白名单漏列是静默失效）
//	② 四种 `review_state` 过滤的 SQL 谓词与 biz.ReviewStateOf **逐行一致**
//	   （列表里没有的单，详情里不能显示成逾期 —— 交叉断言）
//	③ 存量回填：已关单无 due 的行被补上 closed_at + 24h；**幂等**（跑两次结果同）
//	④ 回填的出口条件：`status='closed' AND review_due_at IS NULL` = 0 行
//	⑤ `idx_order_review` 的谓词形状（`reviewed_at IS NULL AND review_due_at < ?`
//	   走索引，不解析 JSON）
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// reviewOrderDB 打开隔离库并迁移（T-33 只加列，表数仍 28）。
func reviewOrderDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// seedOrder 插一张单（只填必填列）。closedAt / due / reviewed 由调用方按需给。
func seedReviewOrder(t *testing.T, db *gorm.DB, no, status string, closedAt, due, reviewed *time.Time) *mechops.WorkOrder {
	t.Helper()
	o := &mechops.WorkOrder{
		OrderNo: no, Title: no, PrimaryResourceID: 1, Status: status,
		LevelCode: mechops.LevelP3, Dom: "dom-a", SectionCode: "SEC-1",
		ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]",
		PropsJSON: "{}", ReviewJSON: "{}",
		ClosedAt: closedAt, ReviewDueAt: due, ReviewedAt: reviewed,
	}
	if err := db.Create(o).Error; err != nil {
		t.Fatalf("seed order %s: %v", no, err)
	}
	return o
}

// ---------------------------------------------------------------------------
// ① UpdateOrder 的白名单含两列
// ---------------------------------------------------------------------------

func TestUpdateOrderWritesReviewColumns(t *testing.T) {
	t.Parallel()
	db := reviewOrderDB(t)
	repo := New(db)
	now := time.Now()
	o := seedReviewOrder(t, db, "MO-R1", mechops.OrderResolved, nil, nil, nil)

	// 模拟 TransitionOrder 的 closed 分支：内存里写两列，交给 UpdateOrder。
	closed := now
	due := now.Add(biz.ReviewWindow)
	o.Status = mechops.OrderClosed
	o.ClosedAt = &closed
	o.ReviewDueAt = &due
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventClosed, FromStatus: mechops.OrderResolved, ToStatus: mechops.OrderClosed,
		PayloadJSON: "{}", Source: "api",
	}
	if err := repo.UpdateOrder(context.Background(), o, ev); err != nil {
		t.Fatalf("UpdateOrder: %v", err)
	}
	var after mechops.WorkOrder
	if err := db.Where("id = ?", o.ID).First(&after).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	// ⚠️ 白名单漏列时这两条会静默变 NULL —— 而 SQL 完全不报错。
	if after.ReviewDueAt == nil {
		t.Fatal("review_due_at 没落库：UpdateOrder 的 Select 白名单漏了这一列")
	}
	if !after.ReviewDueAt.Equal(due) {
		t.Fatalf("review_due_at = %v, want %v", after.ReviewDueAt, due)
	}

	// reviewed_at 同样必须能写（SubmitReview 走的是同一个 UpdateOrder）。
	reviewed := now.Add(time.Hour)
	after.ReviewedAt = &reviewed
	after.ReviewJSON = `{"root_cause_class":"x"}`
	if err := repo.UpdateOrder(context.Background(), &after, &mechops.WorkOrderEvent{
		EventType: mechops.WOEventNote, FromStatus: mechops.OrderClosed, ToStatus: mechops.OrderClosed,
		PayloadJSON: "{}", Source: "api",
	}); err != nil {
		t.Fatalf("UpdateOrder(review): %v", err)
	}
	var again mechops.WorkOrder
	if err := db.Where("id = ?", o.ID).First(&again).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if again.ReviewedAt == nil || !again.ReviewedAt.Equal(reviewed) {
		t.Fatalf("reviewed_at = %v, want %v（白名单漏列）", again.ReviewedAt, reviewed)
	}
}

// ---------------------------------------------------------------------------
// ② 四种 review_state 过滤
// ---------------------------------------------------------------------------

func TestListOrdersReviewStateFilter(t *testing.T) {
	t.Parallel()
	db := reviewOrderDB(t)
	repo := New(db)
	now := time.Now()

	// 未关单（没有 due）。
	pendingOrder := seedReviewOrder(t, db, "MO-N1", mechops.OrderPending, nil, nil, nil)
	// 已关单，due 在未来 → pending。
	futureDue := now.Add(20 * time.Hour)
	duePending := seedReviewOrder(t, db, "MO-C1", mechops.OrderClosed, ptrTimeStore(now.Add(-4*time.Hour)), &futureDue, nil)
	// 已关单，due 已过 → overdue。
	pastDue := now.Add(-6 * time.Hour)
	dueOverdue := seedReviewOrder(t, db, "MO-C2", mechops.OrderClosed, ptrTimeStore(now.Add(-30*time.Hour)), &pastDue, nil)
	// 已复盘（即使 due 已过）→ done。
	reviewedAt := now.Add(-5 * time.Hour)
	dueDone := seedReviewOrder(t, db, "MO-C3", mechops.OrderClosed,
		ptrTimeStore(now.Add(-30*time.Hour)), &pastDue, &reviewedAt)

	list := func(state string) []uint64 {
		t.Helper()
		rows, _, err := repo.ListOrders(context.Background(), biz.ListOrdersQuery{
			Page: biz.Page{Page: 1, PageSize: 50}, ReviewState: state,
		})
		if err != nil {
			t.Fatalf("ListOrders(%s): %v", state, err)
		}
		out := make([]uint64, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}

	cases := []struct {
		state string
		want  []uint64
		why   string
	}{
		{"", []uint64{pendingOrder.ID, duePending.ID, dueOverdue.ID, dueDone.ID}, "不过滤 = 全部"},
		{string(biz.ReviewStateNotClosed), []uint64{pendingOrder.ID}, "没关单"},
		{string(biz.ReviewStatePending), []uint64{duePending.ID}, "已关单未到期"},
		{string(biz.ReviewStateOverdue), []uint64{dueOverdue.ID}, "已关单已过期"},
		{string(biz.ReviewStateDone), []uint64{dueDone.ID}, "已复盘（即使过期）"},
	}
	for _, c := range cases {
		got := list(c.state)
		if len(got) != len(c.want) {
			t.Fatalf("review_state=%q → %v, want %v（%s）", c.state, got, c.want, c.why)
		}
		want := map[uint64]bool{}
		for _, id := range c.want {
			want[id] = true
		}
		for _, id := range got {
			if !want[id] {
				t.Fatalf("review_state=%q → %v, want %v（%s）", c.state, got, c.want, c.why)
			}
		}
	}

	// **交叉断言**：每一行在列表里的归属，必须与 biz.ReviewStateOf 的派生一致。
	// 两处各写一遍状态表时，这一条是唯一能发现漂移的断言。
	all, _, err := repo.ListOrders(context.Background(), biz.ListOrdersQuery{
		Page: biz.Page{Page: 1, PageSize: 50},
	})
	if err != nil {
		t.Fatalf("ListOrders: %v", err)
	}
	for _, row := range all {
		want := string(biz.ReviewStateOf(row, now))
		found := false
		for _, id := range list(want) {
			if id == row.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("单 %s 的派生状态是 %q，但 ?review_state=%q 查不到它 —— "+
				"SQL 谓词与 ReviewStateOf 漂移了", row.OrderNo, want, want)
		}
	}
}

// ---------------------------------------------------------------------------
// ③④ 存量回填
// ---------------------------------------------------------------------------

func TestBackfillReviewDueAtIsIdempotent(t *testing.T) {
	t.Parallel()
	db := reviewOrderDB(t)
	repo := New(db)
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	// 三张"存量"单：已关单但 due 为空（T-33 之前关的单就是这个形态）。
	old1 := seedReviewOrder(t, db, "MO-B1", mechops.OrderClosed, ptrTimeStore(base), nil, nil)
	old2 := seedReviewOrder(t, db, "MO-B2", mechops.OrderClosed, ptrTimeStore(base.Add(time.Hour)), nil, nil)
	// 不该被回填的三种：未关单 / 已复盘但 due 有值 / due 已有值。
	notClosed := seedReviewOrder(t, db, "MO-B3", mechops.OrderProcessing, nil, nil, nil)
	due := base.Add(30 * time.Hour)
	already := seedReviewOrder(t, db, "MO-B4", mechops.OrderClosed, ptrTimeStore(base), &due, nil)

	n, err := repo.BackfillReviewDueAt(context.Background(), biz.ReviewWindow)
	if err != nil {
		t.Fatalf("BackfillReviewDueAt: %v", err)
	}
	if n != 2 {
		t.Fatalf("回填 %d 行, want 2", n)
	}
	// 出口条件：**closed 且 due 为空的行数必须为 0**。
	left, err := repo.CountClosedWithoutReviewDue(context.Background())
	if err != nil {
		t.Fatalf("CountClosedWithoutReviewDue: %v", err)
	}
	if left != 0 {
		t.Fatalf("回填后仍有 %d 张已关单的单没有 review_due_at —— "+
			"它们会永远显示 not_closed（一张关掉的单显示「还没关单」）", left)
	}
	// 值正确：closed_at + 24h。
	var after1 mechops.WorkOrder
	if err := db.Where("id = ?", old1.ID).First(&after1).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after1.ReviewDueAt == nil || !after1.ReviewDueAt.Equal(base.Add(biz.ReviewWindow)) {
		t.Fatalf("MO-B1 的 review_due_at = %v, want %v", after1.ReviewDueAt, base.Add(biz.ReviewWindow))
	}
	var after2 mechops.WorkOrder
	if err := db.Where("id = ?", old2.ID).First(&after2).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after2.ReviewDueAt == nil || !after2.ReviewDueAt.Equal(base.Add(time.Hour).Add(biz.ReviewWindow)) {
		t.Fatalf("MO-B2 的 review_due_at = %v（每行用自己的 closed_at，不是同一批一个值）", after2.ReviewDueAt)
	}
	// 不该动的行一个字都没动。
	var nc mechops.WorkOrder
	if err := db.Where("id = ?", notClosed.ID).First(&nc).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if nc.ReviewDueAt != nil {
		t.Fatal("未关单的单被写了 review_due_at（未关单没有截止时刻）")
	}
	var al mechops.WorkOrder
	if err := db.Where("id = ?", already.ID).First(&al).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if al.ReviewDueAt == nil || !al.ReviewDueAt.Equal(due) {
		t.Fatalf("已有 due 的行被改写了：%v → %v（政策改了不追溯）", due, al.ReviewDueAt)
	}

	// **幂等**：再跑一次补 0 行，且不改变任何已有值。
	again, err := repo.BackfillReviewDueAt(context.Background(), biz.ReviewWindow)
	if err != nil {
		t.Fatalf("第二次 BackfillReviewDueAt: %v", err)
	}
	if again != 0 {
		t.Fatalf("第二次回填了 %d 行（不幂等）", again)
	}
	var after3 mechops.WorkOrder
	if err := db.Where("id = ?", old1.ID).First(&after3).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !after3.ReviewDueAt.Equal(*after1.ReviewDueAt) {
		t.Fatalf("第二次回填改了已有值：%v → %v", after1.ReviewDueAt, after3.ReviewDueAt)
	}
}

// Migrate 必须把回填跑掉（否则部署完仍是一堆 not_closed）。这条从"迁移"这一侧
// 断言同一个出口条件，而不是直接调 repo —— 它证明的是**装配**接上了。
func TestMigrateBackfillsReviewDueAt(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	base := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	seedReviewOrder(t, db, "MO-M1", mechops.OrderClosed, ptrTimeStore(base), nil, nil)
	seedReviewOrder(t, db, "MO-M2", mechops.OrderClosed, ptrTimeStore(base.Add(2*time.Hour)), nil, nil)

	// 第二次 Migrate 就是"升级后重启"的那一次。
	if err := Migrate(db, false); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	left, err := New(db).CountClosedWithoutReviewDue(context.Background())
	if err != nil {
		t.Fatalf("CountClosedWithoutReviewDue: %v", err)
	}
	if left != 0 {
		t.Fatalf("Migrate 之后仍有 %d 张已关单没有 review_due_at：回填没接进迁移", left)
	}
	// 第三次迁移（幂等）：行数不变，不报错。
	if err := Migrate(db, false); err != nil {
		t.Fatalf("third migrate: %v", err)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 索引形状
// ---------------------------------------------------------------------------

// 逾期查询必须能用上 idx_order_review：断言索引存在且是单列 review_due_at，
// 并且这条查询确实返回"应催"的行（谓词本身正确）。
func TestOverdueQueryUsesReviewIndex(t *testing.T) {
	t.Parallel()
	db := reviewOrderDB(t)
	repo := New(db)
	now := time.Now()

	pastDue := now.Add(-time.Hour)
	overdue := seedReviewOrder(t, db, "MO-I1", mechops.OrderClosed, ptrTimeStore(now.Add(-25*time.Hour)), &pastDue, nil)
	futureDue := now.Add(time.Hour)
	notYet := seedReviewOrder(t, db, "MO-I2", mechops.OrderClosed, ptrTimeStore(now.Add(-time.Hour)), &futureDue, nil)
	reviewed := now.Add(-2 * time.Hour)
	done := seedReviewOrder(t, db, "MO-I3", mechops.OrderClosed, ptrTimeStore(now.Add(-30*time.Hour)), &pastDue, &reviewed)
	_ = notYet
	_ = done

	rows, _, err := repo.ListOrders(context.Background(), biz.ListOrdersQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, ReviewState: string(biz.ReviewStateOverdue),
	})
	if err != nil {
		t.Fatalf("ListOrders: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != overdue.ID {
		t.Fatalf("逾期列表 = %d 行, want 只有 MO-I1", len(rows))
	}

	// 直方图式断言：走索引时 sqlite 的 query plan 里会出现 idx_order_review。
	// 不用 EXPLAIN（不同版本输出字段不同），而是断言索引真实存在且列序正确
	// —— 形状错了优化器就是用不上，而 HasIndex 照样 true 的事 T-55 已经踩过。
	cols, unique, table := indexInfo(t, db, "idx_order_review")
	if table != "mechops_work_orders" {
		t.Fatalf("idx_order_review 挂在 %q", table)
	}
	if len(cols) != 1 || cols[0] != "review_due_at" {
		t.Fatalf("idx_order_review 列 = %v, want [review_due_at]（加闭集列会让范围谓词失效）", cols)
	}
	if unique {
		t.Fatalf("idx_order_review 不该是 UNIQUE")
	}
}

// ptrTimeStore 是 *time.Time 的取址助手（隔离库用例里大量需要）。
func ptrTimeStore(v time.Time) *time.Time { return &v }
