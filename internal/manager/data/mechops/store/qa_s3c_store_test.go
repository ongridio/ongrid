package store

// ---------------------------------------------------------------------------
// QA 独立验证 S3-C（T-49 五维绩效 / T-50 周期报表）——存储层
//
// 与工程师的 performance_verify_test.go 分开写，理由是**断言的靶子不同**：
//
//	① 他验"孤儿单还在 cohort 里"；我验"孤儿单 + 软删资源 + 空 dom 三类行
//	   同时在时，五个维度的总量逐列相等、且三个哨兵桶都真的被构造出来" ——
//	   三个哨兵桶（__self__ / __unknown__ / __unassigned__）是"空值不进空串桶"
//	   这条纪律的机器判据，必须能从**同一个 fixture** 里逐个断言到。
//	② 他验"重复插入撞唯一"；我把第二次写入的**值改成不同数**，断言库里仍是
//	   第一次那份 —— 「拒绝」与「覆盖」是两件不同的事，只断言"返回了冲突"
//	   抓不住"先 DELETE 再 INSERT"。
//	③ 「锁定后不可改」我不只验运行时行为，还验**结构性**：PerformanceRepo 的
//	   方法集合里没有任何 Update/Delete/Save（反射枚举），表里没有 delete_marker。
//	   行为会被重构改掉，方法集合不会。
//	④ 幂等锚点：ad_hoc 的 schedule_id 是 NULL（平台唯一索引不去重 NULL），
//	   所以我要证明 uk_mrrun_period 真的在 NULL 上生效 —— 三条同 (type, period,
//	   scope) 而 schedule_id 全为 NULL 的插入，第二、三条必须撞冲突。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaS3cWindow 是本文件统一的绩效窗口（2026-11，半开 [11-01, 12-01)）。
func qaS3cWindow() (from, to time.Time) {
	from = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return from, from.AddDate(0, 1, 0)
}

// qaS3cDimBuckets 把 GroupByDims 的结果按 维度 → 桶 → 接报数 折开。
func qaS3cDimBuckets(rows []biz.PerfAggRow) map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, r := range rows {
		m, ok := out[r.Dim]
		if !ok {
			m = map[string]int{}
			out[r.Dim] = m
		}
		m[r.Bucket] += r.Additive.Received
	}
	return out
}

// TestQAS3cCohortKeepsOrphanAndSoftDeletedRows
//
// 这个 fixture 是**独立构造**出来的，专门用来打破「五个维度总量逐列相等」或
// 「五维之和 = 总量」：
//
//	单 A 正常单（资源三列都有值）
//	单 B 孤儿单：primary_resource_id 指向不存在的资源 id，班组为空
//	单 C 软删资源：资源被 delete_marker=1，且这张单的 dom 为空
//
// 三个 LEFT JOIN 里**任何一个**被写成 INNER，都会让行数变少：
//
//	资源 JOIN 写成 INNER → A 还在、B/C 消失（2 行没了）
//	标注 JOIN 写成 INNER → 这三张单都没有标注行 → **0 行**
//
// 一旦行数变少，`CohortTotal`（不连资源表的另一条 SQL）仍然会返回 3，于是
// A/B 对账当场不等 —— 读路径 500 / 锁路径 409。这条断言就是那个闸门的地基。
func TestQAS3cCohortKeepsOrphanAndSoftDeletedRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from, to := qaS3cWindow()
	asOf := from.Add(10 * 24 * time.Hour)

	// 单 A 挂的正常资源。
	live := perfSeedResource(t, r, &mechops.Resource{
		Dom: "dom:G3", OwnerTeam: "养护一班",
		Vendor: "海康", Manufacturer: "海康", MaintenanceVendor: "外委甲",
	})
	normal := perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: live.ID, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderPending, CreatedAt: from.Add(1 * time.Hour),
	})
	// 单 B 孤儿单：资源 id 不存在（台账被删），班组为空 → __unassigned__。
	orphan := perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: 987654, Dom: "dom:G9", AssigneeTeam: "",
		Status: mechops.OrderPending, CreatedAt: from.Add(2 * time.Hour),
	})
	// 单 C 软删资源 + 空 dom：center 进 __unassigned__，资源三列读不到 → 哨兵桶。
	goneRes := perfSeedResource(t, r, &mechops.Resource{
		Dom: "dom:G8", Vendor: "已删供应商", Manufacturer: "已删制造商",
		MaintenanceVendor: "已删外委",
	})
	if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", goneRes.ID).
		Update("delete_marker", 1).Error; err != nil {
		t.Fatalf("soft delete resource: %v", err)
	}
	gone := perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: goneRes.ID, Dom: "", AssigneeTeam: "",
		Status: mechops.OrderPending, CreatedAt: from.Add(3 * time.Hour),
	})

	q := biz.PerfCohortQuery{From: from, To: to}
	rows, err := r.ListCohortOrders(ctx, q)
	if err != nil {
		t.Fatalf("ListCohortOrders: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("cohort = %d 行，want 3 —— 少的那几行就是被 INNER JOIN / 漏哨兵桶"+
			"吃掉的行（孤儿单 %d、软删资源单 %d）", len(rows), orphan.ID, gone.ID)
	}

	// A/B 对账的地基：B 路径（不连资源表的独立 SQL）数出来的总量必须等于 A 的行数。
	total, err := r.CohortTotal(ctx, q)
	if err != nil {
		t.Fatalf("CohortTotal: %v", err)
	}
	if total.Received != len(rows) {
		t.Fatalf("A 路径 %d 行 ≠ B 路径 received=%d：两条路径已经分叉，"+
			"锁定时会 409、读路径会 500", len(rows), total.Received)
	}

	// 孤儿单与软删资源单的资源侧列必须是空串（LEFT JOIN 未命中）—— 它们就是
	// 「落进哨兵桶」的入口。
	byID := map[uint64]biz.PerfOrderRow{}
	for _, row := range rows {
		byID[row.ID] = row
	}
	if got := byID[orphan.ID]; got.Vendor != "" || got.Manufacturer != "" || got.MaintenanceVendor != "" {
		t.Fatalf("孤儿单的资源侧列应当是空串：%+v", got)
	}
	if got := byID[gone.ID]; got.Vendor != "" || got.Manufacturer != "" || got.MaintenanceVendor != "" {
		t.Fatalf("软删资源不该被连上：%+v", got)
	}
	if got := byID[normal.ID]; got.Vendor != "海康" || got.OwnerTeam != "养护一班" {
		t.Fatalf("正常单的资源列没连上：%+v", got)
	}

	// 五维：每维内部互斥完备（Σ 桶 == 3），五维之间总量相等。
	agg := biz.GroupByDims(rows, asOf)
	buckets := qaS3cDimBuckets(agg)
	for _, dim := range mechops.PerfDims() {
		m, ok := buckets[dim]
		if !ok {
			t.Fatalf("维度 %q 一个桶都没有", dim)
		}
		sum := 0
		for _, n := range m {
			sum += n
		}
		if sum != 3 {
			t.Fatalf("维度 %q 的桶之和 = %d，want 3（%v）—— 分区性被破坏了", dim, sum, m)
		}
		// 空串绝不允许成为桶键（否则前端会出现一个没有名字的行，且会与真实值撞）。
		if _, bad := m[""]; bad {
			t.Fatalf("维度 %q 出现了空串桶：%v", dim, m)
		}
	}

	// 三个哨兵桶必须都真的被构造出来。
	cases := []struct {
		dim, bucket string
	}{
		{mechops.PerfDimCenter, mechops.PerfBucketUnassigned},    // 单 C：dom 为空
		{mechops.PerfDimTeam, mechops.PerfBucketUnassigned},      // 单 B / C：班组为空
		{mechops.PerfDimContractor, mechops.PerfBucketSelf},      // 单 B / C：外委为空 = 自有
		{mechops.PerfDimSupplier, mechops.PerfBucketUnknown},     // 单 B / C：供应商为空
		{mechops.PerfDimManufacturer, mechops.PerfBucketUnknown}, // 单 B / C：制造商为空
	}
	for _, c := range cases {
		if n := buckets[c.dim][c.bucket]; n == 0 {
			t.Fatalf("维度 %q 的哨兵桶 %q 没有被构造出来：%v", c.dim, c.bucket, buckets[c.dim])
		}
	}
	// 哨兵桶的**归属**要精确：__self__ 只该在 contractor 维出现（它是"自有"，
	// 不是"未知"），__unknown__ 只该在 supplier/manufacturer 维。
	if _, bad := buckets[mechops.PerfDimContractor][mechops.PerfBucketUnknown]; bad {
		t.Fatalf("contractor 维出现了 __unknown__：空值在那里是「自有」不是「未知」")
	}
	if _, bad := buckets[mechops.PerfDimCenter][mechops.PerfBucketSelf]; bad {
		t.Fatalf("center 维出现了 __self__：那是 contractor 维的哨兵")
	}
	// 五维总量逐列相等：这里只看 received，但五个维度划的是同一批工单。
	var perDim []string
	for _, dim := range mechops.PerfDims() {
		sum := 0
		for _, n := range buckets[dim] {
			sum += n
		}
		perDim = append(perDim, dim+"="+itoaQA(sum))
	}
	sort.Strings(perDim)
	for _, entry := range perDim {
		if !strings.HasSuffix(entry, "=3") {
			t.Fatalf("五维总量逐列相等不成立：%v", perDim)
		}
	}
}

// itoaQA 是个不引 strconv 的小工具（避免本文件多一个 import）。
func itoaQA(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// TestQAS3cPerformanceRepoHasNoMutationPath 是「锁定后不可改」的**结构性**判据。
//
// 快照表是"考核结论"：没有 UPDATE、没有 DELETE、表里没有 delete_marker。
// 行为测试（重复锁 409）会被将来的重构悄悄改掉，而**端口方法集合**不会 ——
// 少一个 Update 方法，"改快照"这件事就无处安放。
//
// 同一条断言也钉住了另一半的反差：报表跑批表**必须**有 UPDATE 路径
// （pending → ready 是过程），所以「快照无 Update」不是"整个域都没有 Update"。
func TestQAS3cPerformanceRepoHasNoMutationPath(t *testing.T) {
	t.Parallel()
	want := []string{
		"AggregateAvailabilityByDim",
		"CohortTotal",
		"CountDrift",
		"GetSnapshot",
		"GroupClosedOrderCosts",
		"InsertSnapshot",
		"ListCohortOrders",
		"ListLockedPeriods",
	}
	typ := reflect.TypeOf((*biz.PerformanceRepo)(nil)).Elem()
	got := make([]string, 0, typ.NumMethod())
	for i := 0; i < typ.NumMethod(); i++ {
		got = append(got, typ.Method(i).Name)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PerformanceRepo 的方法集合变了：\n got=%v\nwant=%v\n"+
			"（多出 Update/Delete 就等于给「锁定后不可改」开了一条写路径）", got, want)
	}

	// 反过来：跑批表必须有 UPDATE（状态会前进：pending → ready/failed）。
	runTyp := reflect.TypeOf((*biz.ReportRunRepo)(nil)).Elem()
	hasUpdate := false
	for i := 0; i < runTyp.NumMethod(); i++ {
		if runTyp.Method(i).Name == "UpdateReportRun" {
			hasUpdate = true
		}
	}
	if !hasUpdate {
		t.Fatal("ReportRunRepo 缺 UpdateReportRun：跑批的状态无法前进（pending 会永远卡住）")
	}

	// 表结构层面：两张新表都没有 delete_marker（"没有删除动作的表"不设删除标记，
	// 同 migrate.go 对 stock_movements 的既有裁定）。
	r := perfTestRepo(t)
	for _, model := range []any{&mechops.PerformanceSnapshot{}, &mechops.ReportRun{}} {
		if r.db.Migrator().HasColumn(model, "delete_marker") {
			t.Fatalf("%T 出现了 delete_marker —— 等于开了一条删除路径", model)
		}
	}
}

// TestQAS3cSnapshotRejectsOverwriteWithDifferentValues
//
// 「重复锁撞唯一索引」这件事有两种实现：一种是"拒绝"（唯一索引），一种是
// "先 DELETE 再 INSERT 覆盖"。只断言"返回了冲突"抓不住后者 —— 所以这里
// 第二次写入**带不同的数值**，断言库里仍然是第一次那一份。
func TestQAS3cSnapshotRejectsOverwriteWithDifferentValues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from, to := qaS3cWindow()
	now := time.Now().UTC()

	row := func(received int) mechops.PerformanceSnapshot {
		return mechops.PerformanceSnapshot{
			PeriodKey: "2026-11", PeriodFrom: from, PeriodTo: to,
			ScopeKey: "dom:G3", Dim: mechops.PerfDimCenter, Bucket: "dom:G3",
			BucketLabel: "dom:G3", Received: received, SLAJudgeable: received,
			SLAMet: received, LockedAt: now, LockedBy: 7, AsOf: now,
		}
	}
	if err := r.InsertSnapshot(ctx, []mechops.PerformanceSnapshot{row(3)}); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	err := r.InsertSnapshot(ctx, []mechops.PerformanceSnapshot{row(999)})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("重复锁 err = %v，want errs.ErrConflict（唯一索引要一路传到 biz 变 409）", err)
	}

	snap, err := r.GetSnapshot(ctx, "2026-11", "dom:G3")
	if err != nil {
		t.Fatalf("GetSnapshot: %v", err)
	}
	if len(snap) != 1 {
		t.Fatalf("快照行数 = %d，want 1（重复写入不能多出第二份）", len(snap))
	}
	if snap[0].Received != 3 {
		t.Fatalf("快照被覆盖了：received = %d，want 3（第一次锁的那份数）", snap[0].Received)
	}
	// 锁定之后改工单数据，快照必须不动 —— 这是「锁定后不可改」在存储层的直白版。
	if err := r.ctx(ctx).Model(&mechops.WorkOrder{}).
		Where("1 = 1").Update("status", mechops.OrderClosed).Error; err != nil {
		t.Fatalf("touch orders: %v", err)
	}
	again, err := r.GetSnapshot(ctx, "2026-11", "dom:G3")
	if err != nil {
		t.Fatalf("GetSnapshot again: %v", err)
	}
	if len(again) != 1 || again[0].Received != 3 {
		t.Fatalf("写工单之后快照变了：%+v", again)
	}
}

// TestQAS3cReportRunUniqueIsTheOnlyIdempotencyAnchor
//
// 平台 `reports` 的唯一索引是 (schedule_id, period_start, delete_marker)，而
// ad_hoc 的 schedule_id 是 **NULL** —— MySQL 与 SQLite 的唯一索引都允许多个
// NULL。所以「同周期不产生第二行」只能靠 `uk_mrrun_period`。
//
// 这条用例的**全部要点**是：三条 schedule_id 全为 NULL 的同周期插入，第二、
// 第三条必须撞冲突。去掉那个唯一索引（或把 schedule_id 拼进键里）就变红。
func TestQAS3cReportRunUniqueIsTheOnlyIdempotencyAnchor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from, to := qaS3cWindow()
	periodKey := mechops.PeriodKeyFor(mechops.ReportTypeAdHoc, from, to)

	mk := func(scope string) *mechops.ReportRun {
		return &mechops.ReportRun{
			ReportType: mechops.ReportTypeAdHoc,
			PeriodKey:  periodKey,
			PeriodFrom: from, PeriodTo: to,
			ScopeKey: scope,
			// ScheduleID 留在 nil —— 这就是 ad_hoc 的形状。
			Status:    mechops.ReportRunPending,
			CreatedBy: 7,
		}
	}
	first := mk(mechops.PerfScopeAll)
	if err := r.InsertReportRun(ctx, first); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if first.ScheduleID != nil {
		t.Fatal("ad_hoc 的 schedule_id 应当是 NULL")
	}

	// 同 (type, period_key, scope)，schedule_id 仍为 NULL → 必须撞冲突。
	err := r.InsertReportRun(ctx, mk(mechops.PerfScopeAll))
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("同周期第二次插入 err = %v，want errs.ErrConflict"+
			"（ad_hoc 的 schedule_id 是 NULL，平台索引管不住它）", err)
	}

	// 换 scope → 是新的一行（证明键是**三列**，不是"只要 period 相同就撞"）。
	if err := r.InsertReportRun(ctx, mk("dom:G3")); err != nil {
		t.Fatalf("不同 scope 应当能插入：%v", err)
	}
	// 换 report_type → 也是新的一行。
	weekly := mk(mechops.PerfScopeAll)
	weekly.ReportType = mechops.ReportTypeWeekly
	weekly.PeriodKey = mechops.PeriodKeyFor(mechops.ReportTypeWeekly, from, to)
	if err := r.InsertReportRun(ctx, weekly); err != nil {
		t.Fatalf("不同 report_type 应当能插入：%v", err)
	}

	var n int64
	if err := r.db.Model(&mechops.ReportRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 3 {
		t.Fatalf("跑批行 = %d，want 3（ad_hoc/all + ad_hoc/dom:G3 + weekly/all）", n)
	}
	// 撞唯一之后能回读到"那一条是谁" —— 幂等分支靠的就是它。
	existing, err := r.LatestReportRun(ctx, mechops.ReportTypeAdHoc, periodKey, mechops.PerfScopeAll)
	if err != nil {
		t.Fatalf("LatestReportRun: %v", err)
	}
	if existing == nil || existing.ID != first.ID {
		t.Fatalf("回读既有行 = %+v，want id=%d", existing, first.ID)
	}
	// 不存在的组合返回 (nil, nil) —— 不是 not-found 错误（否则幂等分支会变 500）。
	none, err := r.LatestReportRun(ctx, mechops.ReportTypeDaily, "2026-11-01", mechops.PerfScopeAll)
	if err != nil || none != nil {
		t.Fatalf("不存在的组合 = (%+v, %v)，want (nil, nil)", none, err)
	}
}

// TestQAS3cCostGroupsHaveFallbackBuckets
//
// 「Σ 分组 = overall」的前提是三个口径**都有兜底桶**：fa_id 为 NULL 的单、
// dom 为空的单、连不到资源的单，都必须落进一个可见的桶。否则它们的钱在分组表
// 里消失，而 overall 里还在 —— 三张表加起来不等于 overall。
func TestQAS3cCostGroupsHaveFallbackBuckets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from, to := qaS3cWindow()
	closedAt := from.Add(48 * time.Hour)
	fa := uint64(12)

	res := perfSeedResource(t, r, &mechops.Resource{Dom: "dom:G3", Vendor: "海康"})
	// ① 全成本已知 + 有 fa + 有 dom + 有供应商。
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3", FaID: &fa,
		Status: mechops.OrderClosed, CreatedAt: from.Add(1 * time.Hour),
		ClosedAt: &closedAt, LaborMinutes: intPtrQA(60), LaborRateCent: int64PtrQA(6000),
		PartsCostCent: int64PtrQA(500), ContractorCostCent: int64PtrQA(700),
		DowntimeMinutes: intPtrQA(10), DowntimeLossRateCent: int64PtrQA(30),
	})
	// ② 三无：fa 为 nil、dom 为空、资源是孤儿 → 三个口径各落一个兜底桶。
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: 555555, Dom: "", FaID: nil,
		Status: mechops.OrderClosed, CreatedAt: from.Add(2 * time.Hour),
		ClosedAt: &closedAt, LaborMinutes: intPtrQA(30), LaborRateCent: int64PtrQA(6000),
		PartsCostCent: int64PtrQA(100), ContractorCostCent: int64PtrQA(0),
		DowntimeMinutes: intPtrQA(0), DowntimeLossRateCent: int64PtrQA(0),
	})
	// ③ 取消单：永不进任何口径（连分组都不该出现）。
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3", Status: mechops.OrderCancelled,
		CreatedAt: from.Add(3 * time.Hour), ClosedAt: &closedAt,
		LaborMinutes: intPtrQA(60), LaborRateCent: int64PtrQA(6000),
		PartsCostCent: int64PtrQA(999999),
	})

	checks := []struct {
		groupBy string
		wantKey string
	}{
		{biz.CostGroupByFA, "0"},    // fa_id NULL → COALESCE(fa_id,0)
		{biz.CostGroupByDom, ""},    // dom 空
		{biz.CostGroupByVendor, ""}, // 连不到资源 → 空供应商
	}
	domains := []string(nil)
	for _, c := range checks {
		rows, err := r.GroupClosedOrderCosts(ctx, biz.PerfCostQuery{
			From: from, To: to, GroupBy: c.groupBy, Domains: domains,
		})
		if err != nil {
			t.Fatalf("GroupClosedOrderCosts(%s): %v", c.groupBy, err)
		}
		keys := map[string]biz.CostSummaryAggRow{}
		var sumClosed, sumCent int64
		for _, row := range rows {
			keys[row.LevelCode] = row
			sumClosed += int64(row.OrdersClosed)
			sumCent += row.SumKnownCent
		}
		if _, ok := keys[c.wantKey]; !ok {
			t.Fatalf("group_by=%s 缺兜底桶 %q：%v", c.groupBy, c.wantKey, keys)
		}
		// 取消单不进任何桶：只有 2 张关单。
		if sumClosed != 2 {
			t.Fatalf("group_by=%s 的已关单合计 = %d，want 2（取消单永不进成本口径）", c.groupBy, sumClosed)
		}
		_ = sumCent
	}

	// 三个口径的分组加起来必须等于 overall（同一条 WHERE、同一组表达式）。
	aggs, err := r.CostSummary(ctx, biz.CostSummaryQuery{From: from, To: to})
	if err != nil {
		t.Fatalf("CostSummary: %v", err)
	}
	var overallSumKnown, overallClosed int64
	for _, a := range aggs {
		overallSumKnown += a.SumKnownCent
		overallClosed += int64(a.OrdersClosed)
	}
	for _, c := range checks {
		rows, err := r.GroupClosedOrderCosts(ctx, biz.PerfCostQuery{
			From: from, To: to, GroupBy: c.groupBy,
		})
		if err != nil {
			t.Fatalf("GroupClosedOrderCosts(%s): %v", c.groupBy, err)
		}
		var sumKnown int64
		var closed int64
		for _, row := range rows {
			sumKnown += row.SumKnownCent
			closed += int64(row.OrdersClosed)
		}
		if sumKnown != overallSumKnown || closed != overallClosed {
			t.Fatalf("group_by=%s 的分组之和 = (known %d, closed %d)，overall = (%d, %d) —— "+
				"Σ 分组 ≠ overall，说明有兜底桶缺失", c.groupBy, sumKnown, closed, overallSumKnown, overallClosed)
		}
	}
}

// intPtrQA / int64PtrQA 是本文件的指针字面量工具。
func intPtrQA(v int) *int { return &v }

func int64PtrQA(v int64) *int64 { return &v }

// TestQAS3cAvailabilityCubeProjectsTheRightColumnPerDim
//
// 可用率侧是**一条 cube 查询 + Go 侧五次投影**（不是 5 条 GROUP BY）：
//
//	SELECT ... FROM status_history JOIN resources GROUP BY dom, owner_team,
//	       maintenance_vendor, vendor, manufacturer
//
// 一条查询的好处是"五个维度划的是同一批样本"（结构上总量必然相等），但代价是
// **取列靠一张写死的表**（PerfDimColumn.AvailColumn）+ 一个 switch。取错列不会
// 报错、也不会破坏"五维总量相等"—— 它只会把样本悄悄塞进错的桶（落进哨兵桶
// 的样本数变多，且看不出原因）。
//
// 所以这里必须断言**每个维度的桶值就是它该取的那一列**：
//
//	center → dom、team → **owner_team**（不是工单侧的 assignee_team）、
//	contractor → maintenance_vendor、supplier → vendor、manufacturer → manufacturer
func TestQAS3cAvailabilityCubeProjectsTheRightColumnPerDim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from, to := qaS3cWindow()

	res := perfSeedResource(t, r, &mechops.Resource{
		Dom: "dom:G3", OwnerTeam: "设备班A",
		MaintenanceVendor: "外委甲", Vendor: "海康", Manufacturer: "海康精工",
	})
	for i, st := range []string{"online", "offline"} {
		if err := r.ctx(ctx).Create(&mechops.StatusHistory{
			ResourceID: res.ID, ToStatus: st, SampleJSON: "{}",
			ObservedAt: from.Add(time.Duration(i+1) * time.Hour),
		}).Error; err != nil {
			t.Fatalf("seed status history: %v", err)
		}
	}

	rows, err := r.AggregateAvailabilityByDim(ctx, biz.PerfAvailQuery{From: from, To: to})
	if err != nil {
		t.Fatalf("AggregateAvailabilityByDim: %v", err)
	}
	// 五个维度都必须出现（"某维度桶为空"是这里最容易漏的一档：桶为空时如果
	// 直接不产生行，那个维度在响应里就消失了）。
	want := map[string]string{
		mechops.PerfDimCenter:       "dom:G3",
		mechops.PerfDimTeam:         "设备班A", // = owner_team，工单侧才取 assignee_team
		mechops.PerfDimContractor:   "外委甲",
		mechops.PerfDimSupplier:     "海康",
		mechops.PerfDimManufacturer: "海康精工",
	}
	got := map[string]string{}
	for _, row := range rows {
		got[row.Dim] = row.Bucket
		if row.TotalCnt != 2 || row.UpCnt != 1 {
			t.Fatalf("维度 %q 的样本计数 = up %d / total %d，want 1 / 2",
				row.Dim, row.UpCnt, row.TotalCnt)
		}
	}
	if len(rows) != 5 {
		t.Fatalf("可用率出了 %d 行，want 5（五维各一行）：%v", len(rows), got)
	}
	for dim, bucket := range want {
		if got[dim] != bucket {
			t.Fatalf("维度 %q 的桶 = %q，want %q —— 取列写错了（这一条不会报错，"+
				"只会把样本塞进错的桶）", dim, got[dim], bucket)
		}
	}
	// 空值仍然进哨兵桶：owner_team 为空的资源在 team 维落 __unassigned__。
	blank := perfSeedResource(t, r, &mechops.Resource{Dom: ""})
	if err := r.ctx(ctx).Create(&mechops.StatusHistory{
		ResourceID: blank.ID, ToStatus: "online", SampleJSON: "{}",
		ObservedAt: from.Add(3 * time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed status history: %v", err)
	}
	rows2, err := r.AggregateAvailabilityByDim(ctx, biz.PerfAvailQuery{From: from, To: to})
	if err != nil {
		t.Fatalf("AggregateAvailabilityByDim(2): %v", err)
	}
	found := false
	for _, row := range rows2 {
		if row.Dim == mechops.PerfDimCenter && row.Bucket == mechops.PerfBucketUnassigned {
			found = true
			if row.TotalCnt != 1 {
				t.Fatalf("__unassigned__ 桶的样本数 = %d，want 1", row.TotalCnt)
			}
		}
	}
	if !found {
		t.Fatalf("空 dom 的样本没有落进 center 维的哨兵桶：%+v", rows2)
	}
}
