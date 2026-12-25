package mechops

// ---------------------------------------------------------------------------
// T-49 绩效的纯函数与锁定语义（FR-704）
//
// 这个文件**不连数据库**：`GroupByDims` / `RateBp` / `BucketKey` /
// `FiveDimCommonTotal` 都是纯函数，所以验收里最硬的那条不变量（「五个维度的
// 总量逐列相等」）可以在这里用构造出来的边界数据直接断言 —— 孤儿单、取消单、
// 缺失标注、空值桶、漏行。
//
// 锁定的那两条（双路径对账不等 → 拒绝锁定；重复锁 → 409）用一个内存端口替身
// 验：它们要的是"业务规则"，不是 SQL。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// ① 整数万分比与整数平均：0 分母 → nil（不是 0）
// ---------------------------------------------------------------------------

func TestRateBpRoundsAndNil(t *testing.T) {
	if RateBp(98, 110) == nil {
		t.Fatal("98/110 不该是 nil")
	}
	if got := *RateBp(98, 110); got != 8909 {
		t.Fatalf("RateBp(98,110) = %d，want 8909（(98*10000+55)/110）", got)
	}
	if got := *RateBp(117, 117); got != 10000 {
		t.Fatalf("RateBp(117,117) = %d，want 10000", got)
	}
	// 0 分母一律 nil —— 0 会被读成"0%"，而真相是"没有样本"。
	for _, den := range []int64{0, -1, -100} {
		if v := RateBp(5, den); v != nil {
			t.Fatalf("RateBp(5,%d) = %d，want nil（分母为 0 或负 → 没有样本）", den, *v)
		}
	}
	// 四舍五入的边界：1/2 = 0.5% = 50bp；1/3 = 33.33bp → 33。
	if got := *RateBp(1, 2); got != 5000 {
		t.Fatalf("RateBp(1,2) = %d，want 5000", got)
	}
	if got := *RateBp(1, 3); got != 3333 {
		t.Fatalf("RateBp(1,3) = %d，want 3333", got)
	}
	// 半点向上（den/2 的整数除法把 0.5 补上）：1/20000*10000 = 0.5 → 1。
	if got := *RateBp(1, 20000); got != 1 {
		t.Fatalf("RateBp(1,20000) = %d，want 1（半点向上）", got)
	}
	if v := avgInt(10, 0); v != nil {
		t.Fatalf("avgInt(10,0) = %d，want nil", *v)
	}
	if got := *avgInt(5400, 117); got != 46 {
		t.Fatalf("avgInt(5400,117) = %d，want 46（整数除法向下取整）", got)
	}
}

// ---------------------------------------------------------------------------
// ② 桶键：空串绝不成桶
// ---------------------------------------------------------------------------

func TestBucketKeyNeverEmpty(t *testing.T) {
	cases := []struct {
		raw, sentinel, want string
	}{
		{"", mechops.PerfBucketUnassigned, mechops.PerfBucketUnassigned},
		{"   ", mechops.PerfBucketSelf, mechops.PerfBucketSelf},
		{"dom:G3", mechops.PerfBucketUnassigned, "dom:G3"},
		{"  养护一班 ", mechops.PerfBucketUnassigned, "养护一班"},
		// 不归一大小写：G3 与 g3 是两行台账，合成一个桶是替运维猜。
		{"g3", mechops.PerfBucketUnassigned, "g3"},
	}
	for _, c := range cases {
		if got := BucketKey(c.raw, c.sentinel); got != c.want {
			t.Fatalf("BucketKey(%q,%q) = %q，want %q", c.raw, c.sentinel, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ 五维分组：每个维度都是一套划分（互斥完备）
// ---------------------------------------------------------------------------

// perfFixture 造一份"能踩到所有边界"的 cohort：
//
//	① 正常单（有资源、有标注、已处置、SLA 达成）
//	② **孤儿单**（资源侧的三个列全空 → 外委落 __self__、供应商/制造商落 __unknown__）
//	③ 取消单（进 received/cancelled，不进任何分母）
//	④ 在途单（SLA running → 不进及时率分母）
//	⑤ 已关单但无标注（返修率分母比总量小）
func perfFixture(asOf time.Time) []PerfOrderRow {
	created := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	resolved := created.Add(90 * time.Minute)
	closed := created.Add(120 * time.Minute)
	due := created.Add(60 * time.Minute)
	// ① 的时限更宽（120 分钟）：它要在 resolved(90m) 之后 → 达成；
	// ②⑤ 的时限是 60 分钟 → 已超时。这样及时率的分母 3、分子 1 才都有意义。
	dueLater := created.Add(120 * time.Minute)
	slaMinutes := 60

	faultProps := `{"fault_started_source":"incident"}`

	return []PerfOrderRow{
		{ // ① 正常单
			ID: 1, OrderNo: "MO-1", Dom: "dom:G3", AssigneeTeam: "养护一班",
			Status: mechops.OrderResolved, CreatedAt: created, ResolvedAt: &resolved,
			FaultStartedAt: &created, PropsJSON: faultProps,
			SLAMinutes: &slaMinutes, SLADueAt: &dueLater,
			Vendor: "海康", Manufacturer: "海康", MaintenanceVendor: "外委甲",
			OwnerTeam: "养护一班", RDom: "dom:G3",
			Rework: mechops.ReworkYes, LabelID: 11,
		},
		{ // ② 孤儿单：资源侧全空（LEFT JOIN 未命中）
			ID: 2, OrderNo: "MO-2", Dom: "dom:G3", AssigneeTeam: "养护一班",
			Status: mechops.OrderResolved, CreatedAt: created.Add(time.Hour),
			ResolvedAt: &resolved, FaultStartedAt: &created,
			PropsJSON: faultProps, SLAMinutes: &slaMinutes, SLADueAt: &due,
		},
		{ // ③ 取消单
			ID: 3, OrderNo: "MO-3", Dom: "dom:G3", AssigneeTeam: "养护一班",
			Status: mechops.OrderCancelled, CreatedAt: created.Add(2 * time.Hour),
			ResolvedAt: &resolved, PropsJSON: "{}",
		},
		{ // ④ 在途单（SLA running）
			ID: 4, OrderNo: "MO-4", Dom: "dom:G4", AssigneeTeam: "养护二班",
			Status: mechops.OrderProcessing, CreatedAt: created.Add(3 * time.Hour),
			FaultStartedAt: &created, PropsJSON: faultProps,
			SLAMinutes: &slaMinutes, SLADueAt: &due, // 未来 due（asOf 在窗口内）
			Vendor: "大华", Manufacturer: "大华", MaintenanceVendor: "", OwnerTeam: "养护二班",
			RDom: "dom:G4", LabelID: 0,
		},
		{ // ⑤ 已关单、无标注、且 SLA 超时（resolvedAt 晚于 due）
			ID: 5, OrderNo: "MO-5", Dom: "", AssigneeTeam: "",
			Status: mechops.OrderClosed, CreatedAt: created.Add(4 * time.Hour),
			ResolvedAt: &resolved, ClosedAt: &closed, FaultStartedAt: &created,
			PropsJSON: faultProps, SLAMinutes: &slaMinutes, SLADueAt: &due,
			Vendor: "", Manufacturer: "", MaintenanceVendor: "外委乙", OwnerTeam: "",
			RDom: "", LabelID: 0,
		},
	}
}

func perfFixtureAsOf() time.Time {
	// asOf 早于 SLADueAt 的一个时刻（让在途单落 running 而不是 breached）。
	return time.Date(2026, 11, 5, 0, 30, 0, 0, time.UTC)
}

// TestFiveDimTotalsAreIdentical 是**验收原文那条不变量**的纯函数版本。
//
// 断言三件事：
//
//	① 每个维度内部：Σ 桶 == 该维 total（恒等式）
//	② 五个维度的 total **逐列相等**（这是真正会被实现错的那条）
//	③ 总量就是五个桶的和 —— 不存在另一份"总量"可与它不一致
func TestFiveDimTotalsAreIdentical(t *testing.T) {
	asOf := perfFixtureAsOf()
	rows := perfFixture(asOf)
	agg := GroupByDims(rows, asOf)

	dims := perfDimsFromAgg(agg, nil)
	if len(dims) != 5 {
		t.Fatalf("维度数 = %d，want 5", len(dims))
	}
	for _, d := range dims {
		sum := SumBuckets(d)
		for _, f := range PerfAdditiveFields {
			got, _ := sum.Field(f)
			want, _ := d.Total.Additive.Field(f)
			if got != want {
				t.Fatalf("%s 的 %s：Σ 桶 %d ≠ total %d", d.Dim, f, got, want)
			}
		}
	}
	common, err := FiveDimCommonTotal(dims, false)
	if err != nil {
		t.Fatalf("五个维度的总量必须逐列相等：%v", err)
	}
	// 5 张单（含 1 张取消）。
	if common.Received != 5 {
		t.Fatalf("received = %d，want 5", common.Received)
	}
	if common.Cancelled != 1 {
		t.Fatalf("cancelled = %d，want 1", common.Cancelled)
	}
	// resolved：①②⑤ 三张（取消单的 resolved_at 不进分母）。
	if common.Resolved != 3 {
		t.Fatalf("resolved = %d，want 3（取消单的 resolved_at 必须被剔除）", common.Resolved)
	}
	// 及时率：① met、⑤ breached → judgeable=2、met=1；②的 due 也在过去但
	// resolvedAt(created+90m) 晚于 due(created+60m) → breached。④ running 不进分母。
	if common.SLAJudgeable != 3 || common.SLAMet != 1 {
		t.Fatalf("sla: judgeable=%d met=%d，want 3/1", common.SLAJudgeable, common.SLAMet)
	}
	// 标注：只有 ① 有标注行；④ 与 ⑤ 没有 → labeled=1、rework_yes=1。
	if common.Labeled != 1 || common.ReworkYes != 1 {
		t.Fatalf("labeled=%d rework_yes=%d，want 1/1", common.Labeled, common.ReworkYes)
	}
	// 处置分钟（resolved − created，整数分钟截断）：① 90 分钟、② 30 分钟、
	// ⑤ 的 created 晚于 resolved（时钟倒挂）→ 归零而不是负。合计 120。
	if common.RepairMinutesSum != 120 {
		t.Fatalf("repair_minutes_sum = %d，want 120（①90 + ②30 + ⑤0）", common.RepairMinutesSum)
	}
}

// TestOrphanOrderLandsInSentinelBuckets 是**孤儿单**那条判据的分组侧。
//
// 孤儿单（资源侧三列全空）必须在三个维度里落进哨兵桶，**而不是消失**：
//
//	contractor → __self__（自有：空值在这一维的语义是"自有力量在修"）
//	supplier   → __unknown__
//	manufacturer → __unknown__
//
// 如果哪天有人把 LEFT JOIN 写成 INNER，行会在 SQL 层就没了 —— 那时五维仍然
// 互相相等（都少一张单），这条断言是唯一能发现它的地方（store 侧
// TestCohortKeepsOrphanOrder 验的是 SQL 那一半）。
func TestOrphanOrderLandsInSentinelBuckets(t *testing.T) {
	asOf := perfFixtureAsOf()
	agg := GroupByDims(perfFixture(asOf), asOf)
	dims := perfDimsFromAgg(agg, nil)

	want := map[string]struct{ bucket, label string }{
		mechops.PerfDimContractor:   {mechops.PerfBucketSelf, mechops.PerfLabelSelf},
		mechops.PerfDimSupplier:     {mechops.PerfBucketUnknown, mechops.PerfLabelUnknownSupplier},
		mechops.PerfDimManufacturer: {mechops.PerfBucketUnknown, mechops.PerfLabelUnknownManufacturer},
		mechops.PerfDimCenter:       {mechops.PerfBucketUnassigned, mechops.PerfLabelUnassignedCenter},
		mechops.PerfDimTeam:         {mechops.PerfBucketUnassigned, mechops.PerfLabelUnassignedTeam},
	}
	for _, d := range dims {
		spec, ok := want[d.Dim]
		if !ok {
			t.Fatalf("出现了未知维度 %q", d.Dim)
		}
		found := false
		for _, b := range d.Buckets {
			if b.Bucket != spec.bucket {
				continue
			}
			found = true
			if b.Label != spec.label {
				t.Fatalf("%s 的哨兵桶 label = %q，want %q", d.Dim, b.Label, spec.label)
			}
			if b.Additive.Received == 0 {
				t.Fatalf("%s 的哨兵桶 %q 是空的：孤儿单/空值没有落进去", d.Dim, spec.bucket)
			}
		}
		if !found {
			t.Fatalf("%s 维度缺哨兵桶 %q", d.Dim, spec.bucket)
		}
	}
	// 空串绝不能成为桶键。
	for _, d := range dims {
		for _, b := range d.Buckets {
			if b.Bucket == "" {
				t.Fatalf("%s 维度出现了空桶键", d.Dim)
			}
		}
	}
}

// TestFiveDimCommonTotalCatchesRowLoss 证明那条护栏**真的会红**。
//
// 不验"红得对"的护栏等于没有护栏：把一维的一个桶悄悄去掉（等价于漏行），
// 必须得到 PerfInvariantError，而且报错要能指出是哪一维的哪一列。
func TestFiveDimCommonTotalCatchesRowLoss(t *testing.T) {
	asOf := perfFixtureAsOf()
	agg := GroupByDims(perfFixture(asOf), asOf)
	dims := perfDimsFromAgg(agg, nil)

	// 把 team 维的第一个桶删掉 —— 等价于"这一维漏了行"。
	for i := range dims {
		if dims[i].Dim != mechops.PerfDimTeam {
			continue
		}
		if len(dims[i].Buckets) == 0 {
			t.Fatal("team 维没有桶，用例前提不成立")
		}
		dims[i].Buckets = dims[i].Buckets[1:]
	}
	_, err := FiveDimCommonTotal(dims, false)
	if err == nil {
		t.Fatal("漏了一行却不报错 —— 护栏失效")
	}
	var inv *PerfInvariantError
	if !errors.As(err, &inv) {
		t.Fatalf("err = %v，want *PerfInvariantError", err)
	}
	// 锁定时是 409（ErrPerfInvariantBroken + ErrConflict），读时是 500。
	if !errors.Is(err, ErrPerfInvariantBroken) || !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("锁定语义下必须同时命中 ErrPerfInvariantBroken 与 errs.ErrConflict：%v", err)
	}
	if inv.Field == "" || inv.Dim == "" {
		t.Fatalf("报错必须指得出 dim/field：%+v", inv)
	}
	if inv.ErrorDetail() == nil {
		t.Fatal("409 details 不能为空（要带 dim/field/sum_of_buckets/total）")
	}
	// 读路径同一个不变量 → 500 语义（不匹配 ErrConflict）。
	_, readErr := FiveDimCommonTotal(dims, true)
	if !errors.Is(readErr, ErrPerfInvariantOnRead) {
		t.Fatalf("读路径应命中 ErrPerfInvariantOnRead：%v", readErr)
	}
	if errors.Is(readErr, errs.ErrConflict) {
		t.Fatal("读路径的不变量错误不该命中 errs.ErrConflict（那会被 mapError 吞成 409）")
	}
}

// ---------------------------------------------------------------------------
// ④ period 解析
// ---------------------------------------------------------------------------

func TestParsePerfPeriod(t *testing.T) {
	cases := []struct {
		in   string
		key  string
		from string
		to   string
	}{
		{"2026-11", "2026-11", "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z"},
		{"2026-11-10", "2026-11-10", "2026-11-10T00:00:00Z", "2026-11-11T00:00:00Z"},
		// 2026-11-09 是周一 → W46 从它开始。
		{"2026-W46", "2026-W46", "2026-11-09T00:00:00Z", "2026-11-16T00:00:00Z"},
	}
	for _, c := range cases {
		win, err := ParsePerfPeriod(c.in)
		if err != nil {
			t.Fatalf("ParsePerfPeriod(%q): %v", c.in, err)
		}
		if win.PeriodKey != c.key {
			t.Fatalf("%q → period_key %q，want %q", c.in, win.PeriodKey, c.key)
		}
		if got := win.From.UTC().Format(time.RFC3339); got != c.from {
			t.Fatalf("%q → from %s，want %s", c.in, got, c.from)
		}
		if got := win.To.UTC().Format(time.RFC3339); got != c.to {
			t.Fatalf("%q → to %s，want %s", c.in, got, c.to)
		}
	}
	for _, bad := range []string{"", "2026", "2026-13", "2026-W99", "2026-w46x", "last-month", "2026/11"} {
		if _, err := ParsePerfPeriod(bad); err == nil {
			t.Fatalf("ParsePerfPeriod(%q) 应当报错（拼错的 period 不能静默变成某个窗口）", bad)
		}
	}
	// 2026 有 53 个 ISO 周（1 月 1 日是周四）→ W53 合法；2025 只有 52 周 → W53 必须被拒
	// （回验那一步的作用：算出来的那周若不真的是 (年, 周)，就是输入不存在的格子）。
	if _, err := ParsePerfPeriod("2026-W53"); err != nil {
		t.Fatalf("2026 有 53 个 ISO 周，2026-W53 应当合法：%v", err)
	}
	if _, err := ParsePerfPeriod("2025-W53"); err == nil {
		t.Fatal("2025 只有 52 个 ISO 周，2025-W53 应当被拒")
	}
}

// ---------------------------------------------------------------------------
// ⑤ 六指标派生：0 分母 → null
// ---------------------------------------------------------------------------

func TestDeriveMetricsZeroDenIsNull(t *testing.T) {
	// 空窗口：一个单都没有 → 所有比率与平均值都是 null（不是 0）。
	m := DeriveMetrics(PerfAdditive{}, false)
	if m.Received != 0 {
		t.Fatalf("received = %d", m.Received)
	}
	if m.Timeliness.RateBp != nil || m.Repair.RateBp != nil || m.Rework.RateBp != nil {
		t.Fatal("空窗口的比率必须是 null（0 会被读成 0%）")
	}
	if m.Handle.Minutes != nil {
		t.Fatal("空窗口的平均处置时长必须是 null")
	}
	if m.Availability.RateBp != nil {
		t.Fatal("空窗口的可用率必须是 null")
	}
	// 取消单全部剔出分母：received=3、cancelled=3 → effective=0 → 修复率 null。
	m2 := DeriveMetrics(PerfAdditive{Received: 3, Cancelled: 3, Resolved: 0}, false)
	if m2.Repair.Den != 0 || m2.Repair.RateBp != nil {
		t.Fatalf("有效单为 0 时修复率必须是 null：den=%d bp=%v", m2.Repair.Den, m2.Repair.RateBp)
	}
	// 正常一组：比率由 num/den 现算，任何人可复算。
	m3 := DeriveMetrics(PerfAdditive{
		Received: 120, Cancelled: 3, Resolved: 117, SLAJudgeable: 110, SLAMet: 98,
		Labeled: 98, ReworkYes: 4, RepairMinutesSum: 5400,
		AvailUpCnt: 86300, AvailTotalCnt: 86400,
	}, true)
	if m3.Repair.Den != 117 {
		t.Fatalf("修复率分母 = %d，want 117（received − cancelled）", m3.Repair.Den)
	}
	if got := *m3.Timeliness.RateBp; got != 8909 {
		t.Fatalf("及时率 = %d，want 8909", got)
	}
	if got := *m3.Rework.RateBp; got != 408 {
		t.Fatalf("返修率 = %d，want 408", got)
	}
	if got := *m3.Handle.Minutes; got != 46 {
		t.Fatalf("平均处置时长 = %d，want 46", got)
	}
	if got := *m3.Availability.RateBp; got != 9988 {
		t.Fatalf("可用率 = %d，want 9988", got)
	}
	if !m3.Availability.Clipped {
		t.Fatal("clipped 必须透传到可用率段")
	}
}

// ---------------------------------------------------------------------------
// ⑥ 锁定的语义（内存端口替身）
// ---------------------------------------------------------------------------

// perfFakeRepo 是 PerformanceRepo 的内存替身。
//
// 只实现本文件用到的语义：快照存取按唯一键去重、Insert 撞键 → ErrConflict
// （唯一索引是幂等锚点这件事在替身上也必须成立，否则"重复锁撞 409"就测不出来）。
type perfFakeRepo struct {
	rows    []PerfOrderRow
	total   PerfCohortTotal
	avail   []PerfAvailRow
	snap    map[string][]mechops.PerformanceSnapshot
	drift   int64
	inserts int
	// totalOverride 用于让 B 路径与 A 路径故意不等（验"拒绝锁定"）。
	totalOverride *PerfCohortTotal
}

func newPerfFakeRepo(rows []PerfOrderRow) *perfFakeRepo {
	var total PerfCohortTotal
	for i := range rows {
		row := &rows[i]
		total.Received++
		if row.Status == mechops.OrderCancelled {
			total.Cancelled++
			continue
		}
		if row.ResolvedAt != nil {
			total.Resolved++
		}
		if row.LabelID != 0 {
			total.Labeled++
			if row.Rework == mechops.ReworkYes {
				total.ReworkYes++
			}
		}
	}
	return &perfFakeRepo{rows: rows, total: total, snap: map[string][]mechops.PerformanceSnapshot{}}
}

func (f *perfFakeRepo) ListCohortOrders(context.Context, PerfCohortQuery) ([]PerfOrderRow, error) {
	return f.rows, nil
}

func (f *perfFakeRepo) CohortTotal(context.Context, PerfCohortQuery) (PerfCohortTotal, error) {
	if f.totalOverride != nil {
		return *f.totalOverride, nil
	}
	return f.total, nil
}

func (f *perfFakeRepo) AggregateAvailabilityByDim(context.Context, PerfAvailQuery) ([]PerfAvailRow, error) {
	return f.avail, nil
}

func (f *perfFakeRepo) InsertSnapshot(_ context.Context, rows []mechops.PerformanceSnapshot) error {
	key := ""
	if len(rows) > 0 {
		key = rows[0].PeriodKey + "|" + rows[0].ScopeKey
	}
	if _, ok := f.snap[key]; ok {
		return errors.Join(errs.ErrConflict, errors.New("uk_perf_snapshot"))
	}
	f.snap[key] = rows
	f.inserts++
	return nil
}

func (f *perfFakeRepo) GetSnapshot(_ context.Context, periodKey, scopeKey string) ([]mechops.PerformanceSnapshot, error) {
	return f.snap[periodKey+"|"+scopeKey], nil
}

func (f *perfFakeRepo) ListLockedPeriods(context.Context, []string, Page) ([]PerfLockRow, int64, error) {
	return nil, 0, nil
}

func (f *perfFakeRepo) CountDrift(context.Context, PerfDriftQuery) (int64, error) {
	return f.drift, nil
}

func (f *perfFakeRepo) GroupClosedOrderCosts(context.Context, PerfCostQuery) ([]CostSummaryAggRow, error) {
	return nil, nil
}

// perfQuietLogger 让本例的日志只留 Error（降级 Warn 会淹掉断言失败）。
func perfQuietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// perfServiceWith 造一个只装了绩效端口的 Service。
func perfServiceWith(repo PerformanceRepo) *Service {
	return New(Options{Performance: repo, Log: perfQuietLogger()})
}

// TestLockPerformanceFreezesSnapshot 验"锁 = 快照冻结"。
func TestLockPerformanceFreezesSnapshot(t *testing.T) {
	repo := newPerfFakeRepo(perfFixture(perfFixtureAsOf()))
	svc := perfServiceWith(repo)
	sc := Scope{UserID: 7, UserName: "张段长", IsSuperuser: true}

	res, err := svc.LockPerformance(context.Background(), sc, LockPerformanceInput{
		Period: "2026-11", Scope: mechops.PerfScopeAll,
	})
	if err != nil {
		t.Fatalf("LockPerformance: %v", err)
	}
	if !res.Locked || res.Buckets == 0 {
		t.Fatalf("锁定结果不对：%+v", res)
	}
	if res.LockedBy != 7 {
		t.Fatalf("locked_by = %d，want 7", res.LockedBy)
	}
	// 同一次锁写下的所有行必须带同一个 locked_at / as_of（同一事务写入）。
	rows := repo.snap["2026-11|all"]
	if len(rows) != res.Buckets {
		t.Fatalf("写入 %d 行，响应说 %d 行", len(rows), res.Buckets)
	}
	for _, r := range rows {
		if !r.LockedAt.Equal(res.LockedAt) || !r.AsOf.Equal(res.AsOf) {
			t.Fatalf("快照行的锁信息不一致：%+v vs %+v", r.LockedAt, res.LockedAt)
		}
		if r.PeriodKey != "2026-11" || r.ScopeKey != "all" {
			t.Fatalf("快照行的键不对：%s / %s", r.PeriodKey, r.ScopeKey)
		}
	}

	// ② 重复锁 → 409（靠唯一索引，不靠先查后写：这里第二次插入撞键）。
	_, err = svc.LockPerformance(context.Background(), sc, LockPerformanceInput{
		Period: "2026-11", Scope: mechops.PerfScopeAll,
	})
	if !errors.Is(err, ErrPeriodLocked) {
		t.Fatalf("重复锁 err = %v，want ErrPeriodLocked", err)
	}
	var locked *PeriodLockedError
	if !errors.As(err, &locked) {
		t.Fatalf("err 类型 = %T，want *PeriodLockedError", err)
	}
	// 409 必须带既有锁信息（只说"重复"用户没有下一步动作）。
	detail, ok := locked.ErrorDetail().(map[string]any)
	if !ok {
		t.Fatalf("details 类型不对：%T", locked.ErrorDetail())
	}
	for _, k := range []string{"locked_at", "locked_by", "as_of"} {
		if _, has := detail[k]; !has {
			t.Fatalf("409 details 缺 %q：%v", k, detail)
		}
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatal("ErrPeriodLocked 必须同时命中 errs.ErrConflict（mapError 的兜底语义）")
	}

	// ③ 已锁 → 读快照（source=snapshot，且 locked=true）。
	svc2 := perfServiceWith(repo)
	asm, err := svc2.AssemblePerformance(context.Background(), AssembleQuery{
		Window: PeriodWindow{PeriodKey: "2026-11", From: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			To: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		ScopeKey: mechops.PerfScopeAll,
	})
	if err != nil {
		t.Fatalf("AssemblePerformance（已锁）: %v", err)
	}
	if asm.Source != PerfSourceSnapshot || !asm.Locked {
		t.Fatalf("已锁时必须读快照：source=%q locked=%v", asm.Source, asm.Locked)
	}
	if asm.Total.Received != 5 {
		t.Fatalf("快照的 received = %d，want 5", asm.Total.Received)
	}
	// 快照读出后五个维度仍然逐列相等（读路径也验不变量）。
	if _, err := FiveDimCommonTotal(asm.Dims, true); err != nil {
		t.Fatalf("快照读出的五维不变量不成立：%v", err)
	}
}

// TestLockRefusesWhenTwoPathsDisagree 是「拒绝锁定」那条门。
//
// B 路径（另一条 SQL）说 6 张单、A 路径（Go 分组）说 5 张 —— 说明有行被漏掉。
// 这一刻**必须拒绝锁定**（409），而不是把一份对不上的数冻进快照。
func TestLockRefusesWhenTwoPathsDisagree(t *testing.T) {
	repo := newPerfFakeRepo(perfFixture(perfFixtureAsOf()))
	bad := repo.total
	bad.Received++ // 让 B 路径多一张单
	repo.totalOverride = &bad

	svc := perfServiceWith(repo)
	_, err := svc.LockPerformance(context.Background(), Scope{UserID: 7, IsSuperuser: true},
		LockPerformanceInput{Period: "2026-11", Scope: mechops.PerfScopeAll})
	if err == nil {
		t.Fatal("两条路径对不上却锁定成功了 —— 「之和 = 总量」就成了一句话而不是一道门")
	}
	var inv *PerfInvariantError
	if !errors.As(err, &inv) {
		t.Fatalf("err = %v，want *PerfInvariantError", err)
	}
	if repo.inserts != 0 {
		t.Fatalf("对账失败却写入了 %d 次快照", repo.inserts)
	}
	// 锁定时是 409，不是 500。
	if errors.Is(err, ErrPerfInvariantOnRead) {
		t.Fatal("锁定路径不该给读路径的哨兵（那会被 mapError 判成 500）")
	}
	if !errors.Is(err, ErrPerfInvariantBroken) {
		t.Fatalf("err 必须命中 ErrPerfInvariantBroken：%v", err)
	}
}

// TestLockRefusesEmptyWindow 验"空窗口不能锁"（0 行 = 「已锁」没有载体）。
func TestLockRefusesEmptyWindow(t *testing.T) {
	repo := newPerfFakeRepo(nil)
	svc := perfServiceWith(repo)
	_, err := svc.LockPerformance(context.Background(), Scope{UserID: 7, IsSuperuser: true},
		LockPerformanceInput{Period: "2026-11", Scope: mechops.PerfScopeAll})
	if !errors.Is(err, ErrNothingToLock) {
		t.Fatalf("err = %v，want ErrNothingToLock", err)
	}
	if repo.inserts != 0 {
		t.Fatal("空窗口不该写入任何快照行")
	}
}

// TestPerfScopeRequiresAllDomains 验"all 只有全域视野能看"。
func TestPerfScopeRequiresAllDomains(t *testing.T) {
	scoped := Scope{UserID: 9, Domains: []string{"dom:G3"}}
	if _, _, err := perfScope(scoped, mechops.PerfScopeAll); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("非全域视野看 all 应当 403：%v", err)
	}
	key, doms, err := perfScope(scoped, "dom:G3")
	if err != nil || key != "dom:G3" || len(doms) != 1 {
		t.Fatalf("自己的中心应当放行：%q %v %v", key, doms, err)
	}
	if _, _, err := perfScope(scoped, "dom:G4"); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("跨中心应当 403：%v", err)
	}
	if _, _, err := perfScope(scoped, "G3"); err == nil {
		t.Fatal("scope 写成裸中心必须 400（不能静默当 all）")
	}
	// 超管看 all 放行。
	if key, doms, err := perfScope(Scope{IsSuperuser: true}, ""); err != nil || key != "all" || doms != nil {
		t.Fatalf("超管缺省 all：%q %v %v", key, doms, err)
	}
}

// ---------------------------------------------------------------------------
// 辅助：把 GroupByDims 的产物搭成响应里的维度
// ---------------------------------------------------------------------------

// perfDimsFromAgg 是 buildDims 的测试侧薄封装（便于单独验分组结果）。
func perfDimsFromAgg(agg []PerfAggRow, avail []PerfAvailRow) []PerfDimension {
	return buildDims(agg, avail, false)
}

// ---------------------------------------------------------------------------
// ⑦ 快照缺维：真护栏（不是一句注释）
// ---------------------------------------------------------------------------

// TestSnapshotMissingDimIsAnError 把"五维齐备"从注释变成断言。
//
// 背景（QA 独立复验）：`dimsFromSnapshot` 原来只写了一句注释，声称"缺那一维会被
// FiveDimCommonTotal 判红"。**那是错的** —— FiveDimCommonTotal 只遍历**已提供
// 的**维度，快照少写一维它根本看不见（它会把 4 个维度互相比一遍，一样就通过）。
//
// 这条路径不可达（锁是单事务写全五维、每维至少一个桶），但"不可达"不该由注释
// 承担。现在缺一维 → 读路径不变量错 → 500 `mechops.performance_invariant_broken`。
func TestSnapshotMissingDimIsAnError(t *testing.T) {
	repo := newPerfFakeRepo(nil)
	// 手工造一份"缺 team 维"的快照（其余四维各一个桶，数都一样 —— 正是旧注释
	// 声称会被抓住、实际上不会的那种形状）。
	ts := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	var snap []mechops.PerformanceSnapshot
	for _, dim := range []string{
		mechops.PerfDimCenter, mechops.PerfDimContractor,
		mechops.PerfDimSupplier, mechops.PerfDimManufacturer,
	} {
		snap = append(snap, mechops.PerformanceSnapshot{
			PeriodKey: "2026-11", ScopeKey: mechops.PerfScopeAll,
			Dim: dim, Bucket: "dom:G3", BucketLabel: "dom:G3",
			Received: 3, LockedAt: ts, LockedBy: 7, AsOf: ts,
		})
	}
	repo.snap["2026-11|"+mechops.PerfScopeAll] = snap

	svc := perfServiceWith(repo)
	_, err := svc.AssemblePerformance(context.Background(), AssembleQuery{
		Window: PeriodWindow{
			PeriodKey: "2026-11",
			From:      time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			To:        time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
		ScopeKey: mechops.PerfScopeAll,
	})
	if err == nil {
		t.Fatal("快照缺了一维读出来却没报错 —— 护栏又退化成了注释")
	}
	var inv *PerfInvariantError
	if !errors.As(err, &inv) {
		t.Fatalf("err = %v，want *PerfInvariantError", err)
	}
	if inv.Dim != mechops.PerfDimTeam {
		t.Fatalf("报错要指出缺的是哪一维：dim = %q，want team", inv.Dim)
	}
	if inv.Field != invFieldDimMissing {
		t.Fatalf("field = %q，want %q（details 要能看出是「缺维」而不是「数对不上」）",
			inv.Field, invFieldDimMissing)
	}
	// 读路径语义 → 500（不能被 errs.ErrConflict 吞成 409）。
	if !errors.Is(err, ErrPerfInvariantOnRead) || errors.Is(err, errs.ErrConflict) {
		t.Fatalf("缺维是读路径不变量错：应当命中 ErrPerfInvariantOnRead 且不得命中 ErrConflict：%v", err)
	}
	if inv.ErrorDetail() == nil {
		t.Fatal("details 不能为空")
	}
}

// TestSnapshotUnknownDimIsAnError 验"多出未知维"（快照来自不认识的版本）同样报错，
// 而不是静默丢掉那一维（丢掉等于把别的东西塞进五维里还当成正常）。
func TestSnapshotUnknownDimIsAnError(t *testing.T) {
	repo := newPerfFakeRepo(nil)
	ts := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	var snap []mechops.PerformanceSnapshot
	for _, dim := range mechops.PerfDims() {
		snap = append(snap, mechops.PerformanceSnapshot{
			PeriodKey: "2026-11", ScopeKey: mechops.PerfScopeAll,
			Dim: dim, Bucket: "dom:G3", BucketLabel: "dom:G3",
			Received: 2, LockedAt: ts, LockedBy: 7, AsOf: ts,
		})
	}
	snap = append(snap, mechops.PerformanceSnapshot{
		PeriodKey: "2026-11", ScopeKey: mechops.PerfScopeAll,
		Dim: "region", Bucket: "north", BucketLabel: "north",
		Received: 2, LockedAt: ts, LockedBy: 7, AsOf: ts,
	})
	repo.snap["2026-11|"+mechops.PerfScopeAll] = snap

	svc := perfServiceWith(repo)
	_, err := svc.AssemblePerformance(context.Background(), AssembleQuery{
		Window: PeriodWindow{
			PeriodKey: "2026-11",
			From:      time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			To:        time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
		ScopeKey: mechops.PerfScopeAll,
	})
	var inv *PerfInvariantError
	if !errors.As(err, &inv) {
		t.Fatalf("err = %v，want *PerfInvariantError", err)
	}
	if inv.Field != invFieldDimUnknown || inv.Dim != "region" {
		t.Fatalf("dim/field = %q/%q，want region/%q", inv.Dim, inv.Field, invFieldDimUnknown)
	}
}
