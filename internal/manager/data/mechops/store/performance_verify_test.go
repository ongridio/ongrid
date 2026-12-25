package store

// ---------------------------------------------------------------------------
// T-49 存储层验证（FR-704）
//
// biz 层测的是"五维之和 = 总量"的数学（纯函数、不连库）。这一层测的是**只有
// SQL 能做到的那部分**：
//
//	① 表 38 真的建出来了、唯一索引四列顺序正确、**没有 delete_marker**
//	② **孤儿单**（`primary_resource_id` 指向不存在的资源）仍然出现在 cohort 里
//	   —— 这是"两个 JOIN 都必须 LEFT"的判据。架构师点名它比"五维之和 = 总量"
//	   更有用：INNER JOIN 会让那张单从**所有桶**里消失，于是不变量静默不成立
//	   （五维还是互相相等，只是都少了一张单）。
//	③ B 路径（独立 SQL）的数与 A 路径的取数逐项相等（它就是那条对账的参照）
//	④ 可用率的分组计数与 `Availability` **同一口径**（共用 availBaseWhere）
//	⑤ 快照的唯一索引就是幂等锚点（第二次插入撞 ErrConflict，不是覆盖）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// perfSeedSeq 是本文件的唯一序号源。
//
// **不用 time.Now().UnixNano()**：Windows 上时钟粒度约 15ms，同一毫秒内连种
// 五张单会得到同一个基数，撞 uk_order_no（实测过）。
var perfSeedSeq atomic.Uint64

// perfTestRepo 建一个隔离的内存库 + Migrate + Repo。
func perfTestRepo(t *testing.T) *Repo {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return New(db)
}

// perfSeedResource 插一条资源（只填这条用例在读的列）。
func perfSeedResource(t *testing.T, r *Repo, res *mechops.Resource) *mechops.Resource {
	t.Helper()
	if res.ResourceCode == "" {
		res.ResourceCode = fmt.Sprintf("RES-%d", perfSeedSeq.Add(1))
	}
	if res.Name == "" {
		res.Name = "测试设备"
	}
	if res.ResourceType == "" {
		res.ResourceType = "camera"
	}
	if res.SectionCode == "" {
		res.SectionCode = "S1"
	}
	if res.SiteCode == "" {
		res.SiteCode = "SITE-1"
	}
	if res.LabelsJSON == "" {
		res.LabelsJSON = "[]"
	}
	if res.PropsJSON == "" {
		res.PropsJSON = "{}"
	}
	if err := r.ctx(context.Background()).Create(res).Error; err != nil {
		t.Fatalf("seed resource: %v", err)
	}
	return res
}

// perfSeedOrder 插一张工单（不走 CreateOrder：这条用例不需要事件链，而
// props_json 是 SLA 判定的输入，必须能直接摆值）。
func perfSeedOrder(t *testing.T, r *Repo, o *mechops.WorkOrder) *mechops.WorkOrder {
	t.Helper()
	if o.OrderNo == "" {
		o.OrderNo = fmt.Sprintf("MO-%d", perfSeedSeq.Add(1))
	}
	if o.Title == "" {
		o.Title = "测试工单"
	}
	if o.LevelCode == "" {
		o.LevelCode = mechops.LevelP3
	}
	if o.Status == "" {
		o.Status = mechops.OrderPending
	}
	if o.PropsJSON == "" {
		o.PropsJSON = "{}"
	}
	if o.ResourceIDsJSON == "" {
		o.ResourceIDsJSON = "[]"
	}
	if o.ImpactScopeJSON == "" {
		o.ImpactScopeJSON = "{}"
	}
	if o.AttachmentsJSON == "" {
		o.AttachmentsJSON = "[]"
	}
	if o.ReviewJSON == "" {
		o.ReviewJSON = "{}"
	}
	if err := r.ctx(context.Background()).Create(o).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}
	return o
}

// ---------------------------------------------------------------------------
// ① 表 38 的登记与唯一索引
// ---------------------------------------------------------------------------

// TestPerformanceSnapshotTableRegistered 是"表 38 真的存在、且它是不可变的"。
//
// 三个断言各自防一件事：
//
//	表数 41          —— 加了表没改 mechopsTableCount（下一张表会红在别处）
//	唯一索引四列     —— 列的**顺序**决定幂等锚点是不是它（乱序则另一组
//	                    (period,scope,dim,bucket) 组合会被当成不同行）
//	没有 delete_marker —— 「锁定后不可改」的兑现方式；加一列就等于开了一条删除路径
func TestPerformanceSnapshotTableRegistered(t *testing.T) {
	t.Parallel()
	r := perfTestRepo(t)
	db := r.db

	if n := len(allModels()); n != mechopsTableCount {
		t.Fatalf("allModels() = %d，want %d", n, mechopsTableCount)
	}
	if mechopsTableCount != 45 {
		t.Fatalf("mechopsTableCount = %d，want 45（T-49 第 38、T-50 第 39、T-46 第 40/41、FR-703 第 42、FR-905 第 43、FR-109 第 44/45）", mechopsTableCount)
	}
	if got := (mechops.PerformanceSnapshot{}).TableName(); got != "mechops_performance_snapshots" {
		t.Fatalf("TableName() = %q：改名会让 AutoMigrate 悄悄建出第二张表", got)
	}
	if !db.Migrator().HasTable("mechops_performance_snapshots") {
		t.Fatal("迁移后没有 mechops_performance_snapshots 表")
	}
	// 没有 delete_marker：快照是"考核结论"，删它等于抹掉历史结论。
	if db.Migrator().HasColumn(&mechops.PerformanceSnapshot{}, "delete_marker") {
		t.Fatal("快照表出现了 delete_marker：那等于给「锁定后不可改」开了一条删除路径")
	}
	cols, err := db.Migrator().GetIndexes(&mechops.PerformanceSnapshot{})
	if err != nil {
		t.Fatalf("indexes: %v", err)
	}
	found := false
	for _, idx := range cols {
		if idx.Name() != "uk_perf_snapshot" {
			continue
		}
		found = true
		got := idx.Columns()
		want := []string{"period_key", "scope_key", "dim", "bucket"}
		if len(got) != len(want) {
			t.Fatalf("uk_perf_snapshot 列数 = %d (%v)，want %d", len(got), got, len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("uk_perf_snapshot 第 %d 列 = %q，want %q（列序就是幂等锚点的定义）", i, got[i], want[i])
			}
		}
	}
	if !found {
		t.Fatal("缺 uk_perf_snapshot：重复锁就没有锚点了（会写成两套快照）")
	}
}

// TestReportRunTableRegistered 是表 39 的同一条登记门禁。
func TestReportRunTableRegistered(t *testing.T) {
	t.Parallel()
	r := perfTestRepo(t)
	db := r.db
	if got := (mechops.ReportRun{}).TableName(); got != "mechops_report_runs" {
		t.Fatalf("TableName() = %q", got)
	}
	if db.Migrator().HasColumn(&mechops.ReportRun{}, "delete_marker") {
		t.Fatal("跑批表出现了 delete_marker：跑批行不提供删除（出口是手动重发）")
	}
	found := false
	for _, idx := range mustIndexes(t, db, &mechops.ReportRun{}) {
		if idx.Name() != "uk_mrrun_period" {
			continue
		}
		found = true
		got := idx.Columns()
		want := []string{"report_type", "period_key", "scope_key"}
		if len(got) != len(want) {
			t.Fatalf("uk_mrrun_period 列数 = %d (%v)", len(got), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("uk_mrrun_period 第 %d 列 = %q，want %q", i, got[i], want[i])
			}
		}
	}
	if !found {
		t.Fatal("缺 uk_mrrun_period：ad_hoc 的「同周期不产生第二行」就没有载体了")
	}
}

// mustIndexes 取一张表的索引（Migrator 的接口在两种方言上一致）。
func mustIndexes(t *testing.T, db *gorm.DB, model any) []interface {
	Name() string
	Columns() []string
} {
	t.Helper()
	raw, err := db.Migrator().GetIndexes(model)
	if err != nil {
		t.Fatalf("indexes: %v", err)
	}
	out := make([]interface {
		Name() string
		Columns() []string
	}, 0, len(raw))
	for _, i := range raw {
		out = append(out, i)
	}
	return out
}

// ---------------------------------------------------------------------------
// ② 孤儿单：LEFT JOIN 的判据
// ---------------------------------------------------------------------------

// TestCohortKeepsOrphanOrder 是"两个 JOIN 都必须 LEFT"的机器判据。
//
// fixture 里有一条**孤儿单**：`primary_resource_id` 指向不存在的资源（台账删除）。
//
//	LEFT JOIN → 它仍在 cohort 里（供应商/制造商/外委三维落哨兵桶）
//	INNER JOIN → 它从**所有桶**里消失，五维还是互相相等，只是都少了一张单
//
// 所以这条断言不能只验"五维之和 = 总量"（那会假绿），它必须验**这张单还在**。
func TestCohortKeepsOrphanOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)

	res := perfSeedResource(t, r, &mechops.Resource{
		Dom: "dom:G3", OwnerTeam: "养护一班", Vendor: "海康", Manufacturer: "海康",
		MaintenanceVendor: "外委甲",
	})
	live := perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3", AssigneeTeam: "养护一班",
		CreatedAt: from.Add(24 * time.Hour),
	})
	// 孤儿单：指向一个不存在的资源 id（台账被删）。
	orphan := perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: 999999, Dom: "dom:G3", AssigneeTeam: "养护一班",
		CreatedAt: from.Add(48 * time.Hour),
	})
	// 软删的资源：`r.delete_marker = 0` 让它读不到 → 同样进哨兵桶。
	gone := perfSeedResource(t, r, &mechops.Resource{Dom: "dom:G3", Vendor: "已删供应商"})
	if err := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ?", gone.ID).
		Update("delete_marker", 1).Error; err != nil {
		t.Fatalf("soft delete resource: %v", err)
	}
	third := perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: gone.ID, Dom: "dom:G3", AssigneeTeam: "养护一班",
		CreatedAt: from.Add(72 * time.Hour),
	})

	rows, err := r.ListCohortOrders(ctx, biz.PerfCohortQuery{From: from, To: to})
	if err != nil {
		t.Fatalf("ListCohortOrders: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("cohort = %d 行，want 3（孤儿单必须仍在：INNER JOIN 会让它从所有桶里消失）", len(rows))
	}
	seen := map[uint64]biz.PerfOrderRow{}
	for _, row := range rows {
		seen[row.ID] = row
	}
	for _, id := range []uint64{live.ID, orphan.ID, third.ID} {
		if _, ok := seen[id]; !ok {
			t.Fatalf("工单 %d 不在 cohort 里", id)
		}
	}
	// 孤儿单的三个资源侧列必须是空串 —— 于是 biz 的 BucketKey 会把它们送进
	// `__self__` / `__unknown__` 哨兵桶（而不是丢行）。
	o := seen[orphan.ID]
	if o.Vendor != "" || o.Manufacturer != "" || o.MaintenanceVendor != "" {
		t.Fatalf("孤儿单的资源侧列应当是空串（LEFT JOIN 未命中），得到 vendor=%q manufacturer=%q mv=%q",
			o.Vendor, o.Manufacturer, o.MaintenanceVendor)
	}
	// 软删资源的那张单同理。
	g := seen[third.ID]
	if g.Vendor != "" {
		t.Fatalf("软删资源不应被连上，得到 vendor=%q", g.Vendor)
	}
	// 正常单必须连上（否则"全都连不上"也会通过上面两条断言）。
	l := seen[live.ID]
	if l.Vendor != "海康" || l.RDom != "dom:G3" {
		t.Fatalf("正常单的资源列没连上：vendor=%q r_dom=%q", l.Vendor, l.RDom)
	}
	if l.MaintenanceVendor != "外委甲" || l.OwnerTeam != "养护一班" {
		t.Fatalf("外委/班组列没连上：%q / %q", l.MaintenanceVendor, l.OwnerTeam)
	}
}

// ---------------------------------------------------------------------------
// ③ A/B 两条路径的数必须相等
// ---------------------------------------------------------------------------

// TestCohortTotalMatchesRows 是锁定时那条对账的 SQL 侧。
//
// A 路径 = `ListCohortOrders` 拿回来的行在 Go 里数；B 路径 = `CohortTotal` 的
// 独立 SQL（不连资源表）。两者算法不同，相等才有信息量。
func TestCohortTotalMatchesRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)

	res := perfSeedResource(t, r, &mechops.Resource{Dom: "dom:G3", Vendor: "海康"})
	resolved := from.Add(50 * time.Hour)
	closed := from.Add(60 * time.Hour)
	incidentA := uint64(9001)
	incidentB := uint64(9002)

	// ① 只有交期（无标注）
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3", Status: mechops.OrderResolved,
		IncidentID: &incidentA, CreatedAt: from.Add(10 * time.Hour), ResolvedAt: &resolved,
	})
	// ② 已关单 + 标注 rework=yes
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3", Status: mechops.OrderClosed,
		IncidentID: &incidentB, CreatedAt: from.Add(11 * time.Hour),
		ResolvedAt: &resolved, ClosedAt: &closed,
	})
	// ③ 取消单（进 received 与 cancelled，不进任何分母）
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3", Status: mechops.OrderCancelled,
		CreatedAt: from.Add(12 * time.Hour), ResolvedAt: &resolved,
	})
	// ④ 窗口外的单（不该被数到）
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3", Status: mechops.OrderPending,
		CreatedAt: to.Add(1 * time.Hour),
	})
	if err := r.ctx(ctx).Create(&mechops.AlertLabel{
		IncidentID: incidentB, IsTrue: mechops.IsTrueTrue,
		RootCauseConfirmed: mechops.RootCauseConfirmed, Rework: mechops.ReworkYes,
		LabeledBy: 7, LabeledAt: from.Add(70 * time.Hour),
	}).Error; err != nil {
		t.Fatalf("seed label: %v", err)
	}

	q := biz.PerfCohortQuery{From: from, To: to}
	total, err := r.CohortTotal(ctx, q)
	if err != nil {
		t.Fatalf("CohortTotal: %v", err)
	}
	rows, err := r.ListCohortOrders(ctx, q)
	if err != nil {
		t.Fatalf("ListCohortOrders: %v", err)
	}

	// A 路径：在 Go 里按同一套谓词数一遍。
	var aReceived, aCancelled, aResolved, aLabeled, aRework int
	for i := range rows {
		row := &rows[i]
		aReceived++
		if row.Status == mechops.OrderCancelled {
			aCancelled++
			continue
		}
		if row.ResolvedAt != nil {
			aResolved++
		}
		if row.LabelID != 0 {
			aLabeled++
			if row.Rework == mechops.ReworkYes {
				aRework++
			}
		}
	}
	if aReceived != total.Received || aReceived != 3 {
		t.Fatalf("received: A=%d B=%d want 3（窗口外那张单不该被数到）", aReceived, total.Received)
	}
	if aCancelled != total.Cancelled || aCancelled != 1 {
		t.Fatalf("cancelled: A=%d B=%d want 1", aCancelled, total.Cancelled)
	}
	if aResolved != total.Resolved || aResolved != 2 {
		t.Fatalf("resolved: A=%d B=%d want 2（取消单的 resolved_at 不进分母）", aResolved, total.Resolved)
	}
	if aLabeled != total.Labeled || aLabeled != 1 {
		t.Fatalf("labeled: A=%d B=%d want 1", aLabeled, total.Labeled)
	}
	if aRework != total.ReworkYes || aRework != 1 {
		t.Fatalf("rework_yes: A=%d B=%d want 1", aRework, total.ReworkYes)
	}
}

// ---------------------------------------------------------------------------
// ④ 可用率：分组计数与 Availability 同一口径
// ---------------------------------------------------------------------------

// TestAvailabilityByDimMatchesAvailability 证明 availBaseWhere 是**同一份谓词**。
//
// 两条路径算出来的必须是同一个比率：`Availability` 给 pct（round2），
// `AggregateAvailabilityByDim` 给 up/total 两个整数。若哪天有人只改了其中一处
// 的 WHERE，这条立刻红 —— 而不是等到"看板 99%、绩效 97%"被人发现。
func TestAvailabilityByDimMatchesAvailability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)

	res := perfSeedResource(t, r, &mechops.Resource{
		Dom: "dom:G3", OwnerTeam: "养护一班", Vendor: "海康", Manufacturer: "海康",
		MaintenanceVendor: "外委甲",
	})
	// 两张被剔除的：退役资源 + 检修状态样本。它们都不进分母。
	retired := perfSeedResource(t, r, &mechops.Resource{
		Dom: "dom:G3", Vendor: "海康", LifecycleState: "retired",
	})

	samples := []struct {
		res  uint64
		to   string
		when time.Time
	}{
		{res.ID, "online", from.Add(1 * time.Hour)},
		{res.ID, "degraded", from.Add(2 * time.Hour)},
		{res.ID, "offline", from.Add(3 * time.Hour)},
		{res.ID, "unknown", from.Add(4 * time.Hour)},
		{res.ID, "maintenance", from.Add(5 * time.Hour)}, // 检修状态：剔除
		{retired.ID, "online", from.Add(6 * time.Hour)},  // 退役资源：剔除
	}
	for _, s := range samples {
		if err := r.ctx(ctx).Create(&mechops.StatusHistory{
			ResourceID: s.res, ToStatus: s.to, SampleJSON: "{}", ObservedAt: s.when,
		}).Error; err != nil {
			t.Fatalf("seed status history: %v", err)
		}
	}

	points, err := r.Availability(ctx, biz.AvailabilityQuery{
		Domains: []string{"dom:G3"}, From: from, To: to, GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("Availability: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("Availability 返回 %d 个点，want 1（同一 section 聚合）", len(points))
	}

	rows, err := r.AggregateAvailabilityByDim(ctx, biz.PerfAvailQuery{
		From: from, To: to, Domains: []string{"dom:G3"},
	})
	if err != nil {
		t.Fatalf("AggregateAvailabilityByDim: %v", err)
	}
	// 五维都必须有同样的 up/total（同一批样本的五个投影）。
	var up, total int64
	seenDims := map[string]bool{}
	for _, row := range rows {
		seenDims[row.Dim] = true
		if row.Dim == mechops.PerfDimCenter {
			up += row.UpCnt
			total += row.TotalCnt
		}
	}
	if len(seenDims) != 5 {
		t.Fatalf("可用率只出了 %d 个维度：%v", len(seenDims), seenDims)
	}
	// up = online + degraded = 2；total = online + degraded + offline + unknown = 4。
	if up != 2 || total != 4 {
		t.Fatalf("可用率样本 up=%d total=%d，want 2/4（退役资源与检修样本必须被剔除）", up, total)
	}
	// 与 Availability 的 pct 对齐（口径同源 ⇒ 同一个比率）。
	wantPct := round2(2.0 / 4.0 * 100)
	if got := points[0].AvailabilityPct; got != wantPct {
		t.Fatalf("Availability pct = %v，分组计数推出的 = %v —— 两条路径的分母谓词已经漂了", got, wantPct)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 快照写入：唯一索引就是幂等锚点
// ---------------------------------------------------------------------------

// TestInsertSnapshotUniqueConflict 验"重复锁撞唯一索引"而不是"覆盖"。
//
// 这是「锁后不可改」的机制本身：第二次写入必须失败（→ 409），而**不是**把第一
// 次的行更新掉。端口上也没有 Update 方法 —— 两道保证一起成立。
func TestInsertSnapshotUniqueConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	now := time.Now().UTC()

	row := func(bucket string) mechops.PerformanceSnapshot {
		return mechops.PerformanceSnapshot{
			PeriodKey: "2026-11", PeriodFrom: from, PeriodTo: from.AddDate(0, 1, 0),
			ScopeKey: "dom:G3", Dim: mechops.PerfDimCenter, Bucket: bucket,
			BucketLabel: bucket, Received: 1, LockedAt: now, LockedBy: 7, AsOf: now,
		}
	}
	if err := r.InsertSnapshot(ctx, []mechops.PerformanceSnapshot{row("dom:G3")}); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	err := r.InsertSnapshot(ctx, []mechops.PerformanceSnapshot{row("dom:G3")})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("duplicate insert err = %v，want errs.ErrConflict（唯一索引是幂等锚点）", err)
	}
	// 第一次写入的行必须**原封不动**（Received 还是 1）。
	snap, err := r.GetSnapshot(ctx, "2026-11", "dom:G3")
	if err != nil {
		t.Fatalf("GetSnapshot: %v", err)
	}
	if len(snap) != 1 || snap[0].Received != 1 {
		t.Fatalf("快照被改写了：%+v", snap)
	}
	// 未锁的 (period, scope) 返回 0 行 —— 那是"未锁"，不是错误。
	empty, err := r.GetSnapshot(ctx, "2026-12", "dom:G3")
	if err != nil {
		t.Fatalf("GetSnapshot empty: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("未锁的周期返回了 %d 行", len(empty))
	}
}

// TestListLockedPeriods 验分页与"一个锁一行"（桶数 = 该锁的行数）。
func TestListLockedPeriods(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	now := time.Now().UTC()

	var rows []mechops.PerformanceSnapshot
	for _, period := range []struct {
		key  string
		from time.Time
	}{{"2026-10", from}, {"2026-11", from.AddDate(0, 1, 0)}} {
		for _, bucket := range []string{"dom:G3", "dom:G4"} {
			for _, dim := range []string{mechops.PerfDimCenter, mechops.PerfDimTeam} {
				rows = append(rows, mechops.PerformanceSnapshot{
					PeriodKey: period.key, PeriodFrom: period.from, PeriodTo: period.from.AddDate(0, 1, 0),
					ScopeKey: bucket, Dim: dim, Bucket: bucket, BucketLabel: bucket,
					Received: 1, LockedAt: now, LockedBy: 7, AsOf: now,
				})
			}
		}
	}
	if err := r.InsertSnapshot(ctx, rows); err != nil {
		t.Fatalf("InsertSnapshot: %v", err)
	}

	got, total, err := r.ListLockedPeriods(ctx, nil, biz.Page{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListLockedPeriods: %v", err)
	}
	if total != 4 {
		t.Fatalf("total = %d，want 4（2 个周期 × 2 个范围，一个锁一行）", total)
	}
	if len(got) != 4 {
		t.Fatalf("items = %d，want 4", len(got))
	}
	for _, row := range got {
		if row.Buckets != 2 {
			t.Fatalf("锁 %s/%s 的桶数 = %d，want 2（2 个维度各 1 个桶）",
				row.PeriodKey, row.ScopeKey, row.Buckets)
		}
		if row.LockedAt == nil || row.AsOf == nil {
			t.Fatalf("锁信息缺失：%+v", row)
		}
	}
	// 范围过滤：只看 dom:G3。
	scoped, total, err := r.ListLockedPeriods(ctx, []string{"dom:G3"}, biz.Page{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListLockedPeriods scoped: %v", err)
	}
	if total != 2 || len(scoped) != 2 {
		t.Fatalf("dom:G3 的锁 = %d (total %d)，want 2", len(scoped), total)
	}
	// 分页：每页 1 条。
	page2, total, err := r.ListLockedPeriods(ctx, nil, biz.Page{Page: 2, PageSize: 1})
	if err != nil {
		t.Fatalf("ListLockedPeriods page2: %v", err)
	}
	if total != 4 || len(page2) != 1 {
		t.Fatalf("分页 = %d 条 (total %d)，want 1 / 4", len(page2), total)
	}
	// fail-closed：非 nil 的空切片 = 什么都看不见。
	if got, total, err := r.ListLockedPeriods(ctx, []string{}, biz.Page{Page: 1, PageSize: 20}); err != nil || len(got) != 0 || total != 0 {
		t.Fatalf("空范围切片应当 fail-closed：got=%d total=%d err=%v", len(got), total, err)
	}
}

// TestCountDrift 验"锁后补录的工单会被数出来"（D-2 的可见性）。
func TestCountDrift(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := perfTestRepo(t)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	asOf := from.Add(10 * 24 * time.Hour)

	res := perfSeedResource(t, r, &mechops.Resource{Dom: "dom:G3"})
	// 早于口径时刻改动的单（不算 drift）。
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3",
		CreatedAt: from.Add(1 * time.Hour), UpdatedAt: asOf.Add(-1 * time.Hour),
	})
	// 口径时刻之后被改动的单（算 drift）—— 锁后补录就是这个形状。
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3",
		CreatedAt: from.Add(2 * time.Hour), UpdatedAt: asOf.Add(1 * time.Hour),
	})
	// 窗口外的单（不算）。
	perfSeedOrder(t, r, &mechops.WorkOrder{
		PrimaryResourceID: res.ID, Dom: "dom:G3",
		CreatedAt: to.Add(1 * time.Hour), UpdatedAt: asOf.Add(2 * time.Hour),
	})

	n, err := r.CountDrift(ctx, biz.PerfDriftQuery{From: from, To: to, AsOf: asOf})
	if err != nil {
		t.Fatalf("CountDrift: %v", err)
	}
	if n != 1 {
		t.Fatalf("drift = %d，want 1（只有窗口内、且在口径时刻之后被改动的那一张）", n)
	}
}
