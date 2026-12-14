package mechops

// ---------------------------------------------------------------------------
// QA 独立验证 S3-C（T-49 五维绩效 / T-50 周期报表）——纯函数层
//
// 三块：
//
//	① 五维是**五个各自完备的分组口径**：每个维度内部互斥完备（Σ 桶 == 总量）、
//	   五个维度之间总量逐列相等；空值进哨兵桶，绝不让空串成为桶键。
//	② 不变量本身真的会红：「一维漏行」与「一桶的总量被改」两种破法都要被抓到，
//	   且 `onRead` 决定的哨兵必须**互斥**（读路径不能被 errs.ErrConflict 吞成 409）。
//	③ 口径复用：可加列对 OrderAdditive 的贡献必须与 T-30 的 DeriveOrderCost /
//	   DeriveOrderSLA 逐字一致（抄第二份就会漂）；比率 0 分母 → null 不是 0。
// ---------------------------------------------------------------------------

import (
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaS3cAsOf 是本文件的统一口径时刻。
func qaS3cAsOf() time.Time {
	return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
}

// qaS3cRows 是**独立构造**的同期群：
//
//	1 正常单（五列都有值）
//	2 孤儿单（资源侧全空 + 班组空 + 已取消）
//	3 空 dom + 空班组 + 有标注（rework=yes）
//	4 只有供应商没有制造商的单（制造商落 __unknown__，供应商不落）
//
// 这样每一维的桶集合都不一样，但每一维的"Σ 桶"都必须等于 4。
func qaS3cRows() []PerfOrderRow {
	created := time.Date(2026, 11, 5, 1, 0, 0, 0, time.UTC)
	resolved := created.Add(90 * time.Minute)
	return []PerfOrderRow{
		{
			ID: 1, Dom: "dom:G3", AssigneeTeam: "养护一班",
			Status: mechops.OrderResolved, CreatedAt: created, ResolvedAt: &resolved,
			Vendor: "海康", Manufacturer: "海康", MaintenanceVendor: "外委甲",
		},
		{
			ID: 2, Dom: "dom:G9", AssigneeTeam: "",
			Status: mechops.OrderCancelled, CreatedAt: created,
		},
		{
			ID: 3, Dom: "", AssigneeTeam: "",
			Status: mechops.OrderResolved, CreatedAt: created, ResolvedAt: &resolved,
			LabelID: 55, Rework: mechops.ReworkYes,
		},
		{
			ID: 4, Dom: "dom:G3", AssigneeTeam: "养护二班",
			Status: mechops.OrderPending, CreatedAt: created,
			Vendor: "大华",
		},
	}
}

// qaS3cDims 用被测代码自己的两条路径（GroupByDims + buildDims）造出 5 个维度。
func qaS3cDims(rows []PerfOrderRow) []PerfDimension {
	agg := GroupByDims(rows, qaS3cAsOf())
	return buildDims(agg, nil, false)
}

// TestQAS3cFiveDimsArePartitionsOfTheSameCohort
//
// 「五维 = 五个各自完备的分组口径」是这份切片最容易读错的一条：五维不是组织
// 层级的五层（把它们相加会得到 3 倍总量），而是**同一批工单被划了五次**。
// 于是能断言的是两件事，而不是一件：
//
//	(a) 每个维度内部：Σ 桶 == 总量   （互斥且完备）
//	(b) 五个维度之间：总量逐列相等   （划的是同一批工单）
func TestQAS3cFiveDimsArePartitionsOfTheSameCohort(t *testing.T) {
	rows := qaS3cRows()
	dims := qaS3cDims(rows)
	if len(dims) != 5 {
		t.Fatalf("维度数 = %d，want 5", len(dims))
	}

	var ref PerfAdditive
	for i, d := range dims {
		// (a) 分区性
		sum := SumBuckets(d)
		for _, f := range PerfAdditiveFields {
			got, _ := sum.Field(f)
			want, _ := d.Total.Additive.Field(f)
			if got != want {
				t.Fatalf("维度 %q 的 %s：Σ 桶 %d ≠ 该维总量 %d —— 分区性被破坏（漏行/重复计）",
					d.Dim, f, got, want)
			}
		}
		if sum.Received != len(rows) {
			t.Fatalf("维度 %q 的接报合计 = %d，want %d（每张单在每一维恰好落进一个桶）",
				d.Dim, sum.Received, len(rows))
		}
		// 空串绝不允许成为桶键。
		for _, b := range d.Buckets {
			if b.Bucket == "" {
				t.Fatalf("维度 %q 出现空串桶（前端会渲染出一行没有名字的数据）", d.Dim)
			}
			if b.Label == "" {
				t.Fatalf("维度 %q 的桶 %q 没有展示名", d.Dim, b.Bucket)
			}
		}
		// (b) 跨维逐列相等
		if i == 0 {
			ref = sum
			continue
		}
		for _, f := range PerfAdditiveFields {
			got, _ := sum.Field(f)
			want, _ := ref.Field(f)
			if got != want {
				t.Fatalf("维度 %q 的总量 %s = %d，与 %q 的 %d 不等 —— "+
					"五个维度划的是同一批工单，总量必然相同", d.Dim, f, got, dims[0].Dim, want)
			}
		}
	}

	// 三个哨兵桶在这份 fixture 里必须都出现。
	buckets := map[string]map[string]bool{}
	for _, d := range dims {
		m := map[string]bool{}
		for _, b := range d.Buckets {
			m[b.Bucket] = true
		}
		buckets[d.Dim] = m
	}
	for _, c := range []struct{ dim, bucket string }{
		{mechops.PerfDimCenter, mechops.PerfBucketUnassigned},    // 单 3 的 dom 为空
		{mechops.PerfDimTeam, mechops.PerfBucketUnassigned},      // 单 2 / 3 班组为空
		{mechops.PerfDimContractor, mechops.PerfBucketSelf},      // 单 2 / 3 / 4 无外委 = 自有
		{mechops.PerfDimSupplier, mechops.PerfBucketUnknown},     // 单 2 / 3 无供应商
		{mechops.PerfDimManufacturer, mechops.PerfBucketUnknown}, // 单 2 / 3 / 4 无制造商
	} {
		if !buckets[c.dim][c.bucket] {
			t.Fatalf("维度 %q 缺哨兵桶 %q：%v", c.dim, c.bucket, buckets[c.dim])
		}
	}
	// 「自有」与「未登记」不能混：contractor 的空值是责任主体（自有力量），
	// 不是数据缺口；把两者合成一个桶会让"自有干了多少"这条结论消失。
	if buckets[mechops.PerfDimContractor][mechops.PerfBucketUnknown] {
		t.Fatal("contractor 维出现 __unknown__：空值在那里是「自有」不是「未知」")
	}
}

// TestQAS3cInvariantGoesRedOnBothBreakages
//
// 不变量要能抓住**两种**破法，而且抓住之后的状态码语义必须互斥：
//
//	① 一维漏了一个桶（且该维的 total 也跟着变小）→ 跨维不等（(b) 抓住）
//	② 一个桶的总量被改而 total 没跟着改        → 维内不等（(a) 抓住）
//
// 读路径的哨兵 `ErrPerfInvariantOnRead` **不得**匹配 errs.ErrConflict —— 否则
// server 的顺序 switch 会把它吞成 409，500 这条"我们算错了"的信号就丢了。
func TestQAS3cInvariantGoesRedOnBothBreakages(t *testing.T) {
	if _, err := FiveDimCommonTotal(qaS3cDims(qaS3cRows()), true); err != nil {
		t.Fatalf("健康的五维不该报错：%v", err)
	}

	// ① 把 contract 维的一个桶删掉（模拟"某维漏行"），并让它的 total 跟着少。
	leak := qaS3cDims(qaS3cRows())
	for i := range leak {
		if leak[i].Dim != mechops.PerfDimSupplier || len(leak[i].Buckets) < 2 {
			continue
		}
		leak[i].Buckets = leak[i].Buckets[:len(leak[i].Buckets)-1]
		leak[i].Total = PerfTotal{Additive: SumBuckets(leak[i])}
	}
	_, err := FiveDimCommonTotal(leak, false)
	if err == nil {
		t.Fatal("一维漏桶之后不变量仍然通过 —— 跨维相等这条断言是失效的")
	}
	var ie *PerfInvariantError
	if !errors.As(err, &ie) {
		t.Fatalf("err = %T %v，want *PerfInvariantError", err, err)
	}
	if ie.Field != "received" && ie.Field != "cancelled" {
		// 桶被删的那个维度上，任何计数列都应当先撞上；这里只要求它指出了列名。
		if ie.Field == "" {
			t.Fatal("报错没有指出是哪一列对不上（无法定位）")
		}
	}
	if !errors.Is(err, ErrPerfInvariantBroken) || !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("锁定语义（onRead=false）应当命中 ErrPerfInvariantBroken + ErrConflict：%v", err)
	}
	if errors.Is(err, ErrPerfInvariantOnRead) {
		t.Fatal("onRead=false 不该命中读路径哨兵")
	}

	// ② 改一个桶的数值但不动 total（模拟"总量另算了一遍"）。
	drift := qaS3cDims(qaS3cRows())
	drift[0].Buckets[0].Additive.Received++
	_, err = FiveDimCommonTotal(drift, false)
	if err == nil {
		t.Fatal("桶之和 ≠ 该维总量时仍然通过 —— 分区性这条断言是失效的")
	}

	// 读路径语义：只命中读哨兵，**不**命中 ErrConflict（顺序 switch 不能被吞）。
	_, readErr := FiveDimCommonTotal(drift, true)
	if _, err := FiveDimCommonTotal(drift, true); err == nil {
		t.Fatalf("读路径应当报错：%v", readErr)
	}
	if !errors.Is(readErr, ErrPerfInvariantOnRead) {
		t.Fatalf("读路径 err = %v，want 命中 ErrPerfInvariantOnRead", readErr)
	}
	if errors.Is(readErr, errs.ErrConflict) {
		t.Fatal("读路径的不变量破了却匹配 ErrConflict —— mapError 会把它吞成 409 而不是 500")
	}
}

// TestQAS3cRateBpAndDerivedRatesAreNullOnZeroDenominator
//
// 0 分母 → **null**（不是 0、不是 1）。返工/及时率在"没有样本"与"样本全达标"
// 之间必须能分辨，否则新部署的第一天满屏 0% 会被当成"全面失守"。
func TestQAS3cRateBpAndDerivedRatesAreNullOnZeroDenominator(t *testing.T) {
	if got := RateBp(0, 0); got != nil {
		t.Fatalf("RateBp(0,0) = %v，want nil", *got)
	}
	if got := RateBp(5, 0); got != nil {
		t.Fatalf("RateBp(5,0) = %v，want nil", *got)
	}
	if got := RateBp(0, 5); got == nil || *got != 0 {
		t.Fatalf("RateBp(0,5) = %v，want 0（样本在、都不达标）", got)
	}
	if got := RateBp(5, 5); got == nil || *got != 10000 {
		t.Fatalf("RateBp(5,5) = %v，want 10000", got)
	}
	// 整数四舍五入：1/3 → 3333（不是 3333.33，全链路零 float）。
	if got := RateBp(1, 3); got == nil || *got != 3333 {
		t.Fatalf("RateBp(1,3) = %v，want 3333", got)
	}
	if got := RateBp(2, 3); got == nil || *got != 6667 {
		t.Fatalf("RateBp(2,3) = %v，want 6667", got)
	}

	// 全空的可加基数 → 所有比率与平均值都是 nil，没有一个被当成 0。
	m := DeriveMetrics(PerfAdditive{}, false)
	if m.Timeliness.RateBp != nil || m.Repair.RateBp != nil ||
		m.Rework.RateBp != nil || m.Availability.RateBp != nil {
		t.Fatalf("空样本下比率必须是 nil：%+v", m)
	}
	if m.Handle.Minutes != nil {
		t.Fatalf("空样本下平均处置时长必须是 nil：%v", *m.Handle.Minutes)
	}
	if m.Received != 0 {
		t.Fatalf("接报 = %d，want 0", m.Received)
	}

	// 全取消的单：effective = 0 → 修复率 null（不是 0）。
	m2 := DeriveMetrics(PerfAdditive{Received: 3, Cancelled: 3}, false)
	if m2.Repair.Den != 0 || m2.Repair.RateBp != nil {
		t.Fatalf("全取消的修复率应当 0/0 → null：%+v", m2.Repair)
	}
}

// TestQAS3cDeliveryStateFourStates
//
// 投递状态是四态闭集，`skipped`（没配渠道）**不是失败**：把它记成 failed
// 会让"推送失败可重试"去重试一个不可能成功的投递。
func TestQAS3cDeliveryStateFourStates(t *testing.T) {
	cases := []struct {
		name     string
		outcomes []DeliveryOutcome
		want     string
	}{
		{"没配渠道", nil, mechops.DeliveryStateSkipped},
		{"全成功", []DeliveryOutcome{{Status: "sent"}, {Status: "sent"}}, mechops.DeliveryStateSent},
		{"部分成功", []DeliveryOutcome{{Status: "sent"}, {Status: "failed"}}, mechops.DeliveryStatePartial},
		{"全失败", []DeliveryOutcome{{Status: "failed"}, {Status: "failed"}}, mechops.DeliveryStateFailed},
	}
	for _, c := range cases {
		if got := deliveryStateOf(c.outcomes); got != c.want {
			t.Fatalf("%s：deliveryStateOf = %q，want %q", c.name, got, c.want)
		}
	}
	// 四态都在闭集里（哨兵与闭集必须对得上，否则回落会出界）。
	for _, s := range mechops.DeliveryStates() {
		if !mechops.IsDeliveryState(s) {
			t.Fatalf("DeliveryStates() 里的 %q 不在闭集内", s)
		}
	}
	if mechops.IsDeliveryState("bounced") {
		t.Fatal("闭集外的投递状态不该被接受")
	}
}

// TestQAS3cOrderAdditiveReusesT30Derivations
//
// 「复用 DeriveOrderCost，不许另写一遍加法」的机器判据：OrderAdditive 折算出来
// 的成本列必须与 DeriveOrderCost 逐字相等 —— 无论是"四列全已知"还是"缺一列"。
// SLA 的两列同理（met / breached 才进分母，unknown 不进）。
func TestQAS3cOrderAdditiveReusesT30Derivations(t *testing.T) {
	created := time.Date(2026, 11, 5, 1, 0, 0, 0, time.UTC)
	closed := created.Add(120 * time.Minute)
	minutes, rate := 60, int64(6000)
	parts, contractor := int64(500), int64(700)
	dminutes, drate := 10, int64(30)

	complete := &PerfOrderRow{
		Dom: "dom:G3", Status: mechops.OrderClosed, CreatedAt: created, ClosedAt: &closed,
		LaborMinutes: &minutes, LaborRateCent: &rate, PartsCostCent: &parts,
		ContractorCostCent: &contractor, DowntimeMinutes: &dminutes, DowntimeLossRateCent: &drate,
	}
	add := OrderAdditive(complete, qaS3cAsOf())
	cv := DeriveOrderCost(complete.WorkOrder(), false)
	if !cv.CostComplete || cv.CostTotalCent == nil {
		t.Fatalf("fixture 应当是一张成本完整的单：%+v", cv)
	}
	if add.CostCompleteN != 1 || add.CostCompleteCent != *cv.CostTotalCent {
		t.Fatalf("CostComplete = (%d, %d)，DeriveOrderCost 给 (%d, %d) —— 第二份加法已经出现了",
			add.CostCompleteN, add.CostCompleteCent, 1, *cv.CostTotalCent)
	}
	if add.CostClosedN != 1 || add.CostKnownCent != cv.CostKnownCent {
		t.Fatalf("CostClosed / CostKnown = (%d, %d)，DeriveOrderCost 给 (1, %d)",
			add.CostClosedN, add.CostKnownCent, cv.CostKnownCent)
	}
	// 人工 = 60 分钟 × 100 分/分钟 = 6000 分（laborCostCent 的取整与 SQL 一致）。
	if add.CostCompleteCent != 6000+500+700+300 {
		t.Fatalf("成本合计 = %d，want 7500（人工 6000 + 备件 500 + 外委 700 + 停机 300）", add.CostCompleteCent)
	}

	// 缺一列 → 进下界口径（CostClosedN=1）但不进主口径（CostCompleteN=0）。
	incomplete := &PerfOrderRow{
		Dom: "dom:G3", Status: mechops.OrderClosed, CreatedAt: created, ClosedAt: &closed,
		LaborMinutes: &minutes, LaborRateCent: &rate,
	}
	add2 := OrderAdditive(incomplete, qaS3cAsOf())
	cv2 := DeriveOrderCost(incomplete.WorkOrder(), false)
	if cv2.CostComplete {
		t.Fatal("缺三列的 fixture 不该被算成成本完整")
	}
	if add2.CostCompleteN != 0 || add2.CostCompleteCent != 0 {
		t.Fatalf("成本不完整的单不该进主口径：%+v", add2)
	}
	if add2.CostClosedN != 1 || add2.CostKnownCent != cv2.CostKnownCent {
		t.Fatalf("下界口径 = (%d, %d)，want (1, %d)", add2.CostClosedN, add2.CostKnownCent, cv2.CostKnownCent)
	}

	// SLA：met / breached 进分母，unknown（来源不可考）与 running 不进。
	due := created.Add(30 * time.Minute)
	props := `{"fault_started_source":"incident"}`
	resolvedOK := created.Add(10 * time.Minute)
	met := &PerfOrderRow{
		Dom: "dom:G3", Status: mechops.OrderResolved, CreatedAt: created,
		ResolvedAt: &resolvedOK, FaultStartedAt: &created, SLAMinutes: &minutes,
		SLADueAt: &due, PropsJSON: props,
	}
	if a := OrderAdditive(met, qaS3cAsOf()); a.SLAJudgeable != 1 || a.SLAMet != 1 {
		t.Fatalf("按期处置的单应当 met：%+v", a)
	}
	resolvedLate := created.Add(60 * time.Minute)
	breached := &PerfOrderRow{
		Dom: "dom:G3", Status: mechops.OrderResolved, CreatedAt: created,
		ResolvedAt: &resolvedLate, FaultStartedAt: &created, SLAMinutes: &minutes,
		SLADueAt: &due, PropsJSON: props,
	}
	if a := OrderAdditive(breached, qaS3cAsOf()); a.SLAJudgeable != 1 || a.SLAMet != 0 {
		t.Fatalf("超时处置的单应当 breached（进分母不进分子）：%+v", a)
	}
	// 来源不可考 → unknown → 两个口径都不进（把 unknown 当 breached 会误罚）。
	unknown := &PerfOrderRow{
		Dom: "dom:G3", Status: mechops.OrderResolved, CreatedAt: created,
		ResolvedAt: &resolvedOK, FaultStartedAt: &created, SLAMinutes: &minutes,
		SLADueAt: &due, PropsJSON: "{}",
	}
	if a := OrderAdditive(unknown, qaS3cAsOf()); a.SLAJudgeable != 0 || a.SLAMet != 0 {
		t.Fatalf("来源不可考的单不该进及时率分母：%+v", a)
	}

	// 取消单：只进 received / cancelled，一个分母都不许进。
	cancelled := OrderAdditive(&PerfOrderRow{
		Status: mechops.OrderCancelled, CreatedAt: created, ResolvedAt: &resolvedOK,
		LabelID: 9, Rework: mechops.ReworkYes,
	}, qaS3cAsOf())
	if cancelled.Received != 1 || cancelled.Cancelled != 1 {
		t.Fatalf("取消单的 received/cancelled = %d/%d，want 1/1", cancelled.Received, cancelled.Cancelled)
	}
	if cancelled.Resolved != 0 || cancelled.Labeled != 0 || cancelled.ReworkYes != 0 ||
		cancelled.SLAJudgeable != 0 || cancelled.CostClosedN != 0 {
		t.Fatalf("取消单进了某个分母：%+v", cancelled)
	}
}

// TestQAS3cPeriodKeyNormalisesByCalendarCell
//
// 幂等锚点是 `uk_mrrun_period(report_type, period_key, scope_key)`，而 ad_hoc 的
// schedule_id 是 NULL（平台索引不去重 NULL）—— 所以**同一个周期内不同秒**的两
// 次触发必须得到**同一个键**，否则会写出第二行。反过来，跨周期的两次触发必须
// 得到**不同的键**，否则第二个周期会被当成幂等命中而根本不生成。
func TestQAS3cPeriodKeyNormalisesByCalendarCell(t *testing.T) {
	day := func(h, m, s int) time.Time {
		return time.Date(2026, 11, 10, h, m, s, 0, time.UTC)
	}
	// 日报：同一天不同秒 → 同一个键。
	if a, b := mechops.PeriodKeyFor(mechops.ReportTypeDaily, day(0, 0, 1), day(23, 59, 59)),
		mechops.PeriodKeyFor(mechops.ReportTypeDaily, day(0, 0, 59), day(23, 59, 59)); a != b {
		t.Fatalf("同一天的两个时刻得到不同的日报键：%q vs %q", a, b)
	}
	if got := mechops.PeriodKeyFor(mechops.ReportTypeDaily, day(8, 30, 0), day(23, 59, 59)); got != "2026-11-10" {
		t.Fatalf("日报键 = %q，want 2026-11-10", got)
	}
	// 日 → 次日必须不同。
	if mechops.PeriodKeyFor(mechops.ReportTypeDaily, day(23, 59, 59), day(23, 59, 59)) ==
		mechops.PeriodKeyFor(mechops.ReportTypeDaily, day(23, 59, 59).AddDate(0, 0, 1), day(23, 59, 59)) {
		t.Fatal("相邻两天的日报键相同（跨周期不产生新行）")
	}

	// 周报：同一 ISO 周内（周一 00:00:00 与周日 23:59:59）→ 同一个键。
	monday := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC) // 2026-11-09 是周一
	sunday := monday.AddDate(0, 0, 6).Add(23*time.Hour + 59*time.Minute)
	wa := mechops.PeriodKeyFor(mechops.ReportTypeWeekly, monday, monday.AddDate(0, 0, 1))
	wb := mechops.PeriodKeyFor(mechops.ReportTypeWeekly, sunday, sunday.AddDate(0, 0, 1))
	if wa != wb {
		t.Fatalf("同一个 ISO 周的两个时刻得到不同的周报键：%q vs %q", wa, wb)
	}
	if _, w := monday.ISOWeek(); wa != "2026-W"+twoDigits(w) {
		t.Fatalf("周报键 = %q，want 2026-W%02d", wa, w)
	}
	if wc := mechops.PeriodKeyFor(mechops.ReportTypeWeekly, monday.AddDate(0, 0, 7), monday.AddDate(0, 0, 8)); wc == wa {
		t.Fatalf("下一周的周报键与本周相同：%q", wc)
	}

	// 月报：同月不同秒 → 同一个键；次月不同。
	if a, b := mechops.PeriodKeyFor(mechops.ReportTypeMonthly,
		time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)),
		mechops.PeriodKeyFor(mechops.ReportTypeMonthly,
			time.Date(2026, 11, 1, 0, 0, 37, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); a != b {
		t.Fatalf("同月的两个月报键不同：%q vs %q", a, b)
	}
	if got := mechops.PeriodKeyFor(mechops.ReportTypeMonthly,
		time.Date(2026, 11, 15, 3, 4, 5, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); got != "2026-11" {
		t.Fatalf("月报键 = %q，want 2026-11", got)
	}
	if mechops.PeriodKeyFor(mechops.ReportTypeMonthly,
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) == "2026-11" {
		t.Fatal("次月的月报键撞上了本月")
	}

	// ad_hoc：同一窗口里换秒 → 同一个键（这是最容易失效的一条：用 period_start
	// 原样当键就会得到两个毫秒值，唯一索引认不出来）。
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC)
	ka := mechops.PeriodKeyFor(mechops.ReportTypeAdHoc, from, to)
	kb := mechops.PeriodKeyFor(mechops.ReportTypeAdHoc, from.Add(37*time.Second), to.Add(23*time.Second))
	if ka != kb {
		t.Fatalf("同一 ad_hoc 窗口换秒后键变了：%q vs %q —— 唯一索引会认不出来，于是产生第二行", ka, kb)
	}
	if ka != "20261101T0000-20261130T2359" {
		t.Fatalf("ad_hoc 键 = %q，want 20261101T0000-20261130T2359（UTC 压缩窗口）", ka)
	}
	// 换窗口 → 必须不同键（否则第二个窗口被当幂等命中，根本不生成）。
	if kc := mechops.PeriodKeyFor(mechops.ReportTypeAdHoc, from, to.Add(24*time.Hour)); kc == ka {
		t.Fatalf("窗口变了键没变：%q", kc)
	}
	// 未知类型：返回空串（不是某种兜底键 —— 兜底会让所有未知类型撞进同一个格子）。
	if got := mechops.PeriodKeyFor("quarterly", from, to); got != "" {
		t.Fatalf("未知报表类型的键 = %q，want 空串", got)
	}
}

// twoDigits 把 1..53 的周号补成两位。
func twoDigits(n int) string {
	if n < 10 {
		return "0" + string(rune('0'+n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

// TestQAS3cParsePerfPeriodWindows
//
// 绩效周期只有三种入口写法（日 / ISO 周 / 年月），且窗口一律按 **UTC** 取：
// 窗口必须只由字符串决定，不受部署时区影响 —— 否则同一个 period 在两个部署上
// 会写进同一个 period_key 却是两个窗口。
func TestQAS3cParsePerfPeriodWindows(t *testing.T) {
	day, err := ParsePerfPeriod("2026-11-10")
	if err != nil {
		t.Fatalf("日周期：%v", err)
	}
	if day.PeriodKey != "2026-11-10" || !day.From.Equal(time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)) ||
		!day.To.Equal(day.From.AddDate(0, 0, 1)) {
		t.Fatalf("日周期窗口 = %+v", day)
	}

	month, err := ParsePerfPeriod("2026-11")
	if err != nil {
		t.Fatalf("月周期：%v", err)
	}
	if month.PeriodKey != "2026-11" || !month.From.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) ||
		!month.To.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("月周期窗口 = %+v", month)
	}

	week, err := ParsePerfPeriod("2026-W46")
	if err != nil {
		t.Fatalf("周周期：%v", err)
	}
	if week.PeriodKey != "2026-W46" {
		t.Fatalf("周键 = %q", week.PeriodKey)
	}
	// ISO 周：周一 00:00 起 7 天。
	if week.From.Weekday() != time.Monday || week.From.Hour() != 0 {
		t.Fatalf("周窗口起点 = %v（应当是某个周一 00:00）", week.From)
	}
	if !week.To.Equal(week.From.AddDate(0, 0, 7)) {
		t.Fatalf("周窗口长度 = %v，want 7 天", week.To.Sub(week.From))
	}
	if y, w := week.From.ISOWeek(); y != 2026 || w != 46 {
		t.Fatalf("周窗口起点属于 %d-W%d，want 2026-W46", y, w)
	}

	// 不存在的格子必须拒绝，不静默兜底。
	bad := []string{"", "2026", "2026-13", "2026-W00", "2026-W54", "2025-W53", "2026-11-31", "202611"}
	for _, raw := range bad {
		if _, err := ParsePerfPeriod(raw); err == nil {
			t.Fatalf("period=%q 被接受了（必须拒绝，越界的格子会写进一个不存在的 period_key）", raw)
		}
	}
	// 2026 有 53 个 ISO 周（1 月 1 日是周四），W53 合法；用它确认拒绝逻辑不是"一刀切"。
	if _, err := ParsePerfPeriod("2026-W53"); err != nil {
		t.Fatalf("2026-W53 是存在的 ISO 周，被拒了：%v", err)
	}
}

// TestQAS3cSixMetricClosedSet
//
// FR-704 的六指标是**闭集**（PRD 原文那六个，不增不减），顺序也有含义：
// 响应、CSV 列序与报表渲染都按它。多一个指标就多一个要解释的口径。
func TestQAS3cSixMetricClosedSet(t *testing.T) {
	want := []string{
		mechops.PerfMetricReceived, mechops.PerfMetricTimeliness, mechops.PerfMetricRepair,
		mechops.PerfMetricRework, mechops.PerfMetricHandle, mechops.PerfMetricAvailability,
	}
	if len(mechops.PerfMetrics) != 6 {
		t.Fatalf("指标数 = %d，want 6（PRD 原文六指标，不增不减）", len(mechops.PerfMetrics))
	}
	for i, w := range want {
		if mechops.PerfMetrics[i] != w {
			t.Fatalf("第 %d 个指标 = %q，want %q（顺序即 PRD 顺序）", i, mechops.PerfMetrics[i], w)
		}
	}
	// 五维闭集同理：五个，且维度取列表是唯一的定义处。
	if got := len(mechops.PerfDims()); got != 5 {
		t.Fatalf("维度数 = %d，want 5", got)
	}
	cols := mechops.PerfDimColumns()
	if len(cols) != 5 {
		t.Fatalf("PerfDimColumns 有 %d 条，want 5（五维取列写死）", len(cols))
	}
	for i, d := range mechops.PerfDims() {
		if cols[i].Dim != d {
			t.Fatalf("取列表第 %d 条是 %q，与 PerfDims 的 %q 不一致", i, cols[i].Dim, d)
		}
		if cols[i].OrderColumn == "" || cols[i].AvailColumn == "" {
			t.Fatalf("维度 %q 的取列为空：%+v", d, cols[i])
		}
		if cols[i].EmptyBucket == "" || cols[i].EmptyLabel == "" {
			t.Fatalf("维度 %q 没有哨兵桶/展示名：%+v", d, cols[i])
		}
		// 空串哨兵会让"空值桶"与"真实值桶"混在一起。
		if cols[i].EmptyBucket == "" {
			t.Fatalf("维度 %q 的哨兵桶是空串", d)
		}
	}
	if _, ok := mechops.PerfDimColumnOf("region"); ok {
		t.Fatal("闭集外的维度被 PerfDimColumnOf 接受了（拼错的 ?dims= 会变成「给你看全部」）")
	}
}
