package store

// ---------------------------------------------------------------------------
// ISSUE-03：/availability 的 granularity 分桶
//
// 修之前，granularity 参数被静默忽略 —— 三天数据返回一个点，前端按点画曲线
// 是一条直线，而且没有任何报错。这组用例钉住四件事：
//
//	1. day 的桶 key 就是日历日（TestAvailabilityBucketsByDay 在 s0_ 里）；
//	2. week 的桶 key 是该周**周一**（跨周不串）；
//	3. month 的桶 key 是 YYYY-MM；
//	4. 空桶**不伪造** —— 没样本的那天不出现，而不是补一个 0%。
//
// 第 4 条是刻意的：补 0% 会被读成"那一整天全挂了"，而真相是"没采到数"。
// 把"不知道"画成"最坏"，是可用率报表里代价最高的一个谎。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedResInSection 与 seedResource 的唯一区别是 section 可指定（分组维度要用）。
func seedResInSection(t *testing.T, repo *Repo, code, section string) *mechops.Resource {
	t.Helper()
	r := &mechops.Resource{
		ResourceCode: code, Name: code, ResourceType: "camera",
		SiteID: 1, SiteCode: "SITE-1", SectionCode: section, Dom: "dom-a",
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
		LifecycleState: mechops.LifecycleInService,
	}
	if err := repo.CreateResource(context.Background(), r); err != nil {
		t.Fatalf("seed resource %s: %v", code, err)
	}
	return r
}

func bucketsOf(points []mechops.AvailabilityPoint) []string {
	out := make([]string, 0, len(points))
	for _, p := range points {
		out = append(out, p.Bucket)
	}
	return out
}

// 2026-12-01 是周二，所以 12-02 属于 11-30（周一）那一周，12-09 属于 12-07 那一周。
func TestAvailabilityBucketByWeek(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResInSection(t, repo, "CAM-W1", "SEC-1")

	from := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	to := from.Add(14 * 24 * time.Hour)
	appendHistory(t, repo, res.ID, mechops.StatusOnline, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	appendHistory(t, repo, res.ID, mechops.StatusOnline, time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))

	points, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, Granularity: "week", GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	want := []string{"2026-11-30", "2026-12-07"}
	got := bucketsOf(points)
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("buckets = %v, want %v（week 桶取该周周一）", got, want)
	}
}

func TestAvailabilityBucketByMonth(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResInSection(t, repo, "CAM-M1", "SEC-1")

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	appendHistory(t, repo, res.ID, mechops.StatusOnline, time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC))
	appendHistory(t, repo, res.ID, mechops.StatusOffline, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))

	points, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, Granularity: "month", GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	got := bucketsOf(points)
	want := []string{"2026-11", "2026-12"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("buckets = %v, want %v", got, want)
	}
	if points[1].AvailabilityPct != 0 {
		t.Fatalf("12 月可用率 = %.2f, want 0（只有一条 offline 样本）", points[1].AvailabilityPct)
	}
}

// 空桶不伪造：12-01 与 12-03 有样本，12-02 没有 → 只出两行。
//
// 这条同时说明前端为什么必须按 bucket 字段对齐 x 轴，而不是按数组下标 ——
// 数组里没有"第 2 天"这个位置。
func TestAvailabilityDoesNotFabricateEmptyBuckets(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResInSection(t, repo, "CAM-GAP", "SEC-1")

	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(72 * time.Hour)
	appendHistory(t, repo, res.ID, mechops.StatusOnline, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	appendHistory(t, repo, res.ID, mechops.StatusOffline, time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))

	points, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, Granularity: "day", GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	got := bucketsOf(points)
	want := []string{"2026-12-01", "2026-12-03"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("buckets = %v, want %v（12-02 没有样本，不许补 0%%）", got, want)
	}
}

// 分桶后，同一分组的各桶合起来必须等于整窗 —— 用「每天 up:down 比例相同」
// 的构造，让加权平均退化成同一个数，从而直接比较。
//
// 若分桶 SQL 写错（比如漏了某个条件），最典型的症状是样本被漏掉：某个桶少一行、
// 或者总数对不上，此时桶内 pct 会不一样。
func TestAvailabilityBucketsAgreeWithWholeWindow(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResInSection(t, repo, "CAM-AGREE", "SEC-1")

	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(72 * time.Hour)
	// 每天 18 条 online + 6 条 offline = 75%，三天都一样。
	for d := 0; d < 3; d++ {
		day := from.Add(time.Duration(d) * 24 * time.Hour)
		for i := 0; i < 18; i++ {
			appendHistory(t, repo, res.ID, mechops.StatusOnline, day.Add(time.Duration(i)*time.Minute))
		}
		for i := 0; i < 6; i++ {
			appendHistory(t, repo, res.ID, mechops.StatusOffline, day.Add(time.Duration(60+i)*time.Minute))
		}
	}

	whole, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("whole window: %v", err)
	}
	if len(whole) != 1 || whole[0].AvailabilityPct != 75 {
		t.Fatalf("整窗 = %+v, want 单行 75.00", whole)
	}

	daily, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, Granularity: "day", GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("daily: %v", err)
	}
	if len(daily) != 3 {
		t.Fatalf("daily points = %d, want 3", len(daily))
	}
	for _, p := range daily {
		if p.AvailabilityPct != whole[0].AvailabilityPct {
			t.Fatalf("bucket %s = %.2f, want %.2f（与整窗一致）",
				p.Bucket, p.AvailabilityPct, whole[0].AvailabilityPct)
		}
	}
}

// 分桶与分组是两个正交维度：2 个 section × 2 天 = 4 行，且按 (bucket, key) 排。
func TestAvailabilityBucketAndGroupAreOrthogonal(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	a := seedResInSection(t, repo, "CAM-A", "SEC-A")
	b := seedResInSection(t, repo, "CAM-B", "SEC-B")

	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(48 * time.Hour)
	for _, d := range []time.Time{from, from.Add(24 * time.Hour)} {
		appendHistory(t, repo, a.ID, mechops.StatusOnline, d.Add(time.Hour))
		appendHistory(t, repo, b.ID, mechops.StatusOffline, d.Add(time.Hour))
	}

	points, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, Granularity: "day", GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	if len(points) != 4 {
		t.Fatalf("points = %d, want 4（2 个 section × 2 天）", len(points))
	}
	// 排序：先 bucket 后 key，所以是 12-01/SEA, 12-01/SEC-B, 12-02/SEC-A, 12-02/SEC-B。
	for i, want := range []struct{ bucket, key string }{
		{"2026-12-01", "SEC-A"}, {"2026-12-01", "SEC-B"},
		{"2026-12-02", "SEC-A"}, {"2026-12-02", "SEC-B"},
	} {
		if points[i].Bucket != want.bucket || points[i].Key != want.key {
			t.Fatalf("points[%d] = (%s,%s), want (%s,%s)",
				i, points[i].Bucket, points[i].Key, want.bucket, want.key)
		}
	}
	if points[0].AvailabilityPct != 100 || points[2].AvailabilityPct != 100 {
		t.Fatalf("SEC-A 应恒为 100%%, got %.2f / %.2f", points[0].AvailabilityPct, points[2].AvailabilityPct)
	}
	if points[1].AvailabilityPct != 0 || points[3].AvailabilityPct != 0 {
		t.Fatalf("SEC-B 应恒为 0%%, got %.2f / %.2f", points[1].AvailabilityPct, points[3].AvailabilityPct)
	}
}

// TestAvailabilityPointCarriesDataTrust 是 PRD-001 §2.6.3 的设备层可信度：
// `data_trust_pct = (up+down) / (up+down+unknown) × 100`，用的是**同一段 SQL 已有
// 的三个计数**（零新增查询）。
//
// 两个数必须能被区分开，否则"多算了一个可信度"就没有意义：
//
//	availability_pct = up / (up+down+unknown)          —— 可用**次数**占比
//	data_trust_pct   = (up+down) / (up+down+unknown)   —— 状态**已知**占比
//
// 它们的差就是 down 那一段：同一台设备"掉了但查清了"时，可用率低而可信度高。
// 用例刻意造了 down 样本 —— 只有 online+unknown 的话两个数恒等，这条断言会变成
// 同义反复（第一版就是这么写的，被这条用例自己抓住）。
func TestAvailabilityPointCarriesDataTrust(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	res := seedResInSection(t, repo, "CAM-TRUST", "SEC-T")

	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	// 6 条样本：3 online + 2 offline + 1 unknown。
	//   availability_pct = 3/6 = 50.00
	//   data_trust_pct   = (3+2)/6 = 83.33
	appendHistory(t, repo, res.ID, mechops.StatusOnline, from.Add(1*time.Hour))
	appendHistory(t, repo, res.ID, mechops.StatusOnline, from.Add(2*time.Hour))
	appendHistory(t, repo, res.ID, mechops.StatusOnline, from.Add(3*time.Hour))
	appendHistory(t, repo, res.ID, mechops.StatusOffline, from.Add(4*time.Hour))
	appendHistory(t, repo, res.ID, mechops.StatusOffline, from.Add(5*time.Hour))
	appendHistory(t, repo, res.ID, mechops.StatusUnknown, from.Add(6*time.Hour))

	points, err := repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, Granularity: "day", GroupBy: "section",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("points = %d, want 1", len(points))
	}
	p := points[0]
	if p.DataTrustPct != 83.33 {
		t.Fatalf("data_trust_pct = %v, want 83.33（(3+2)/6）", p.DataTrustPct)
	}
	if p.AvailabilityPct != 50 {
		t.Fatalf("availability_pct = %v, want 50（3/6，既有口径不变）", p.AvailabilityPct)
	}
	if p.DataTrustPct <= p.AvailabilityPct {
		t.Fatalf("可信度 %v 应当高于可用率 %v（down 计入 known）",
			p.DataTrustPct, p.AvailabilityPct)
	}

	// 对照：只有 unknown 样本 ⇒ 可信度 0（不是 null —— 设备层一直用 0 这个约定，
	// 与同响应的 availability_pct 一致）。
	blind := seedResInSection(t, repo, "CAM-BLIND", "SEC-B")
	appendHistory(t, repo, blind.ID, mechops.StatusUnknown, from.Add(7*time.Hour))
	points, err = repo.Availability(context.Background(), biz.AvailabilityQuery{
		From: from, To: to, Granularity: "", GroupBy: "section", SectionCode: "SEC-B",
	})
	if err != nil {
		t.Fatalf("availability: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("points = %d, want 1（无分桶时每个 section 一行）", len(points))
	}
	if points[0].DataTrustPct != 0 || points[0].AvailabilityPct != 0 {
		t.Fatalf("全 unknown 时 = trust %v / avail %v, want 0/0（设备层的缺值约定是 0）",
			points[0].DataTrustPct, points[0].AvailabilityPct)
	}
}
