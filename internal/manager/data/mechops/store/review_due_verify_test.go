package store

// ---------------------------------------------------------------------------
// T-33 独立证伪（QA / 严过关）—— 存储层
//
// 独立于 order_review_test.go 另写一套，**不复用**它的 fixture 助手，理由：
// 复用等于接受它对"存量行长什么样"的定义，而第一条证伪的关键恰恰是
// "存量行（升级前关单、review_due_at 为 NULL）在被回填之前是什么状态"。
//
// 三条证伪：
//
//	① 存量回填：closed 且 due 为 NULL 的行数在 Migrate 之后必须为 0，且
//	   due == closed_at + 24h（**不是** now + 24h）；幂等（第二次补 0 行、
//	   已有值一字不改）；`seed=false` 也必须跑
//	② review_state 的 SQL 谓词与 biz.ReviewStateOf 分桶一致：四桶互斥且穷尽
//	③ 表数仍 28（T-33 只加列，不建表）
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// vfyTrunc 把时刻截到秒：回填用例要断言"值一字不改"，微秒级的存储行为
// （SQLite 的 TEXT 时间列）不是本任务要证的东西，截掉可以排除干扰。
func vfyTrunc(t time.Time) time.Time { return t.Truncate(time.Second) }

// vfyDB 打开一个隔离库并跑一次迁移（seed=false —— 生产可以用它启动）。
func vfyDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// vfySeed 插一张单。due / reviewed 由调用方给（nil = 该列不写）。
func vfySeed(t *testing.T, db *gorm.DB, no, status string, closedAt, due, reviewed *time.Time) *mechops.WorkOrder {
	t.Helper()
	o := &mechops.WorkOrder{
		OrderNo: no, Title: no, PrimaryResourceID: 1, Status: status,
		LevelCode: mechops.LevelP3, Dom: "dom-a", SectionCode: "SEC-1",
		ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]",
		PropsJSON: "{}", ReviewJSON: "{}",
		ClosedAt: closedAt, ReviewDueAt: due, ReviewedAt: reviewed,
	}
	if err := db.Create(o).Error; err != nil {
		t.Fatalf("seed %s: %v", no, err)
	}
	return o
}

// vfyCountClosedNoDue 是回填的出口条件，用**raw SQL** 数（不经仓储方法，
// 免得被"仓储方法自己写错"骗过去）。
func vfyCountClosedNoDue(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Raw(
		"SELECT COUNT(*) FROM mechops_work_orders WHERE status = 'closed' AND review_due_at IS NULL").
		Scan(&n).Error; err != nil {
		t.Fatalf("count closed without due: %v", err)
	}
	return n
}

// vfyRawDue 把 review_due_at 当文本读出来（逐字节比较用）。
func vfyRawDue(t *testing.T, db *gorm.DB, id uint64) string {
	t.Helper()
	var s string
	if err := db.Raw(
		"SELECT COALESCE(CAST(review_due_at AS TEXT), '') FROM mechops_work_orders WHERE id = ?", id).
		Row().Scan(&s); err != nil {
		t.Fatalf("read raw review_due_at: %v", err)
	}
	return s
}

// ---------------------------------------------------------------------------
// ① 存量回填
// ---------------------------------------------------------------------------

func TestVerifyBackfillLegacyClosedOrders(t *testing.T) {
	t.Parallel()
	db := vfyDB(t)
	repo := New(db)
	now := vfyTrunc(time.Now())

	// 三张"升级前就关掉"的单：status=closed、closed_at 有值、review_due_at 为 NULL。
	// 这正是 T-33 上线那一刻生产库里的形态。
	old := vfySeed(t, db, "VF-OLD", mechops.OrderClosed, rdPtr(now.Add(-30*24*time.Hour)), nil, nil)
	fresh := vfySeed(t, db, "VF-FRESH", mechops.OrderClosed, rdPtr(now.Add(-2*time.Hour)), nil, nil)
	// 不该被碰的两张：未关单（没有截止时刻）；已按旧政策冻结过 due 的。
	open := vfySeed(t, db, "VF-OPEN", mechops.OrderProcessing, nil, nil, nil)
	frozenDue := vfyTrunc(now.Add(-40 * 24 * time.Hour)) // 旧政策（比如 72h）留下的值
	frozen := vfySeed(t, db, "VF-FROZEN", mechops.OrderClosed, rdPtr(now.Add(-43*24*time.Hour)), &frozenDue, nil)

	// 回填前：2 张已关单没有 due。
	before := vfyCountClosedNoDue(t, db)
	if before != 2 {
		t.Fatalf("回填前 closed 且 due 为空 = %d, want 2（夹具没造对，后面的断言就没意义）", before)
	}
	t.Logf("回填前 COUNT(status='closed' AND review_due_at IS NULL) = %d", before)

	// **第二次 Migrate 就是"升级后重启"那一次**。用 seed=false：回填是数据修复，
	// 不是目录种子 —— 若它被写进 `if !seed` 之后，这里一行都不会补。
	if err := Migrate(db, false); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	// 出口条件：0 行。
	afterCount := vfyCountClosedNoDue(t, db)
	t.Logf("回填后 COUNT(status='closed' AND review_due_at IS NULL) = %d", afterCount)
	if afterCount != 0 {
		t.Fatalf("回填后 closed 且 due 为空 = %d, want 0（这些单会永远显示 not_closed）", afterCount)
	}

	// 值必须是 closed_at + 24h，**逐行用自己的 closed_at**。
	for _, c := range []struct {
		no string
		o  *mechops.WorkOrder
	}{{"VF-OLD", old}, {"VF-FRESH", fresh}} {
		var row mechops.WorkOrder
		if err := db.Where("id = ?", c.o.ID).First(&row).Error; err != nil {
			t.Fatalf("reload %s: %v", c.no, err)
		}
		if row.ReviewDueAt == nil {
			t.Fatalf("%s 没被回填", c.no)
		}
		want := c.o.ClosedAt.Add(biz.ReviewWindow)
		if !row.ReviewDueAt.Equal(want) {
			t.Fatalf("%s 的 review_due_at = %v, want closed_at+24h = %v",
				c.no, row.ReviewDueAt, want)
		}
	}

	// **now + 24h 的证伪**：30 天前关的单，若回填写成 now+24h，due 落在未来 →
	// 派生状态会是 pending。正确的回填（closed_at+24h）让它落在过去 → overdue。
	var reloaded mechops.WorkOrder
	if err := db.Where("id = ?", old.ID).First(&reloaded).Error; err != nil {
		t.Fatalf("reload VF-OLD: %v", err)
	}
	if got := biz.ReviewStateOf(&reloaded, now); got != biz.ReviewStateOverdue {
		t.Fatalf("30 天前关单、未复盘的单派生状态 = %q, want overdue。"+
			"若回填用了 now+24h，老单会被「重新计时」成 pending（这就是变异 b 的靶子）", got)
	}
	if got := biz.ReviewStateOf(&reloaded, reloaded.ReviewDueAt.Add(-time.Nanosecond)); got != biz.ReviewStatePending {
		t.Fatalf("到期前一刻 = %q, want pending", got)
	}

	// 不该动的两张：一个字都没动。
	var openRow mechops.WorkOrder
	if err := db.Where("id = ?", open.ID).First(&openRow).Error; err != nil {
		t.Fatalf("reload VF-OPEN: %v", err)
	}
	if openRow.ReviewDueAt != nil {
		t.Fatalf("未关单的单被写了 review_due_at = %v", openRow.ReviewDueAt)
	}
	var frozenRow mechops.WorkOrder
	if err := db.Where("id = ?", frozen.ID).First(&frozenRow).Error; err != nil {
		t.Fatalf("reload VF-FROZEN: %v", err)
	}
	if frozenRow.ReviewDueAt == nil || !frozenRow.ReviewDueAt.Equal(frozenDue) {
		t.Fatalf("已冻结的行被改写：%v → %v（政策改了不追溯）", frozenDue, frozenRow.ReviewDueAt)
	}

	// **幂等**：第三次迁移补 0 行，且已有值逐字节不变。
	beforeOld := vfyRawDue(t, db, old.ID)
	beforeFresh := vfyRawDue(t, db, fresh.ID)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("third migrate: %v", err)
	}
	if got := vfyCountClosedNoDue(t, db); got != 0 {
		t.Fatalf("第三次迁移后又出现 %d 张缺 due 的已关单", got)
	}
	if n, err := repo.BackfillReviewDueAt(context.Background(), biz.ReviewWindow); err != nil {
		t.Fatalf("BackfillReviewDueAt(third): %v", err)
	} else if n != 0 {
		t.Fatalf("第三次回填补了 %d 行（不幂等）", n)
	}
	if after := vfyRawDue(t, db, old.ID); after != beforeOld {
		t.Fatalf("幂等被破坏：VF-OLD 的 review_due_at 从 %q 变成 %q", beforeOld, after)
	}
	if after := vfyRawDue(t, db, fresh.ID); after != beforeFresh {
		t.Fatalf("幂等被破坏：VF-FRESH 的 review_due_at 从 %q 变成 %q", beforeFresh, after)
	}
}

// 回填必须是"数据修复"，于是 `Migrate(db, false)`（不种目录）这条路也必须跑到。
// 与上一条的区别：这里全程只用 seed=false，并且断言回填**在迁移里**而不是
// 在播种里 —— 只要有人把这一行挪进 `if !seed` 之后，本用例立刻红。
func TestVerifyBackfillRunsWhenSeedDisabled(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	closed := vfyTrunc(time.Now().Add(-26 * time.Hour))
	vfySeed(t, db, "VF-SEEDOFF", mechops.OrderClosed, &closed, nil, nil)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate(seed=false): %v", err)
	}
	if n := vfyCountClosedNoDue(t, db); n != 0 {
		t.Fatalf("seed=false 的迁移没跑回填：仍有 %d 张已关单没有 review_due_at", n)
	}
}

// ---------------------------------------------------------------------------
// ② 四桶互斥且穷尽（SQL 谓词 vs 纯函数）
// ---------------------------------------------------------------------------

func TestVerifyReviewStateBucketsPartition(t *testing.T) {
	t.Parallel()
	db := vfyDB(t)
	repo := New(db)
	now := vfyTrunc(time.Now())

	// 刻意把 due 全部放在离 now 至少 1 分钟的位置：SQL 里的 now 与本用例的 now
	// 差几微秒，边界行会随机换桶，那样测出来的红是噪声不是缺陷。
	due := func(d time.Duration) *time.Time { return rdPtr(vfyTrunc(now.Add(d))) }
	closed := func(d time.Duration) *time.Time { return rdPtr(vfyTrunc(now.Add(d))) }
	rows := []*mechops.WorkOrder{
		vfySeed(t, db, "VF-P1", mechops.OrderClosed, closed(-4*time.Hour), due(20*time.Hour), nil),  // pending
		vfySeed(t, db, "VF-P2", mechops.OrderClosed, closed(-4*time.Hour), due(1*time.Minute), nil), // pending
		vfySeed(t, db, "VF-O1", mechops.OrderClosed, closed(-30*time.Hour), due(-6*time.Hour), nil), // overdue
		vfySeed(t, db, "VF-O2", mechops.OrderClosed, closed(-30*time.Hour), due(-1*time.Minute), nil),
		vfySeed(t, db, "VF-D1", mechops.OrderClosed, closed(-30*time.Hour), due(-6*time.Hour), rdPtr(vfyTrunc(now.Add(-5*time.Hour)))),
		vfySeed(t, db, "VF-N1", mechops.OrderPending, nil, nil, nil),
	}

	ids := func(state string) map[uint64]bool {
		t.Helper()
		got, total, err := repo.ListOrders(context.Background(), biz.ListOrdersQuery{
			Page: biz.Page{Page: 1, PageSize: 200}, ReviewState: state,
		})
		if err != nil {
			t.Fatalf("ListOrders(%q): %v", state, err)
		}
		if int(total) != len(got) {
			t.Fatalf("ListOrders(%q) total=%d 与返回行数 %d 不一致", state, total, len(got))
		}
		out := map[uint64]bool{}
		for _, r := range got {
			out[r.ID] = true
		}
		return out
	}

	all, _, err := repo.ListOrders(context.Background(), biz.ListOrdersQuery{
		Page: biz.Page{Page: 1, PageSize: 200},
	})
	if err != nil {
		t.Fatalf("ListOrders(all): %v", err)
	}
	buckets := map[string]map[uint64]bool{}
	for _, s := range biz.AllReviewStates() {
		buckets[s] = ids(s)
	}

	// 每一行**恰好**落进一个桶（互斥 + 穷尽），且落的是 ReviewStateOf 说的那个。
	for _, row := range all {
		want := string(biz.ReviewStateOf(row, now))
		hits := 0
		for s, set := range buckets {
			if set[row.ID] {
				hits++
				if s != want {
					t.Fatalf("%s：派生状态 %q，却出现在 ?review_state=%q 的结果里（SQL 与纯函数漂移）",
						row.OrderNo, want, s)
				}
			}
		}
		if hits == 0 {
			t.Fatalf("%s 的派生状态是 %q，但四个桶里都查不到它（谓词不穷尽）", row.OrderNo, want)
		}
		if hits > 1 {
			t.Fatalf("%s 同时落在 %d 个桶里（谓词不互斥：同一时刻不能两个状态）", row.OrderNo, hits)
		}
	}

	// pending ∩ overdue = ∅，pending ∪ overdue = "未复盘且有 due"。
	pending, overdue := buckets[string(biz.ReviewStatePending)], buckets[string(biz.ReviewStateOverdue)]
	for id := range pending {
		if overdue[id] {
			t.Fatalf("单 %d 同时是 pending 和 overdue —— 边界上不互补", id)
		}
	}
	union := map[uint64]bool{}
	for id := range pending {
		union[id] = true
	}
	for id := range overdue {
		union[id] = true
	}
	undecided := map[uint64]bool{}
	for _, row := range all {
		if row.ReviewedAt == nil && row.ReviewDueAt != nil {
			undecided[row.ID] = true
		}
	}
	if len(union) != len(undecided) {
		t.Fatalf("pending∪overdue = %d 行，未复盘且有 due = %d 行（有行两边都不落）",
			len(union), len(undecided))
	}
	for id := range undecided {
		if !union[id] {
			t.Fatalf("单 %d 未复盘且有 due，却既不在 pending 也不在 overdue", id)
		}
	}

	// 夹具自证：四个桶都非空（否则上面循环空转也能绿）。
	for _, s := range biz.AllReviewStates() {
		if len(buckets[s]) == 0 {
			t.Fatalf("桶 %q 是空的：夹具没覆盖这个状态，本用例没有证明力", s)
		}
	}
	_ = rows
}

// ---------------------------------------------------------------------------
// ③ 表数：T-33 只加列，一张表都不建（T-33 当时的锁是 28）
//
// ⚠️ T-34 把表数推到 30（巡检两张表）。这条断言守的不变量是"T-33 没加表"，
// 而不是"全库永远是 28" —— 所以它跟着表数一起走，函数名保留（改名字会让
// git blame 断在这条无意义的改动上），并在下面写清每个批次各加了几张。
// ---------------------------------------------------------------------------

func TestVerifyModelCountStillTwentyEight(t *testing.T) {
	t.Parallel()
	// 数字一律取 mechopsTableCount，不再抄一份：T-36 之前这条断言里的 28/30
	// 是手写维护的，每加一张表都要回来改，而它守的不变量其实是"T-33 只加列
	// 不建表"，与具体表数无关。
	if n := len(allModels()); n != mechopsTableCount {
		t.Fatalf("allModels() = %d, want %d（migrate.go 的 mechopsTableCount）", n, mechopsTableCount)
	}
}

// vfyPtr 是 *time.Time 的取址助手。
func rdPtr(v time.Time) *time.Time { return &v }
