package mechops

// ---------------------------------------------------------------------------
// T-55 / T-03 验收：月度聚合、报表与登记领用
//
// fake 的形状刻意贴近真实 store 的**契约**而不是它的实现：
//   - UpsertForecasts 只覆盖 actual_qty / samples_months / computed_at
//     （复刻 DoUpdates 白名单，否则"重跑抹掉预测值"这类错误在 biz 侧测不出来）
//   - ListPartIssuedEvents 走 from <= created_at < to 的半开区间
//   - 事件可以来自 OrderRepo.AppendOrderEvent（把"登记 → 聚合 → 报表"整链串起来）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// fakes
// ---------------------------------------------------------------------------

type spareOrderFake struct {
	OrderRepo
	orders map[uint64]*mechops.WorkOrder
	events []*mechops.WorkOrderEvent
}

func newSpareOrderFake() *spareOrderFake {
	return &spareOrderFake{orders: map[uint64]*mechops.WorkOrder{}}
}

func (f *spareOrderFake) add(o *mechops.WorkOrder) *mechops.WorkOrder {
	f.orders[o.ID] = o
	return o
}

func (f *spareOrderFake) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
}

// AppendOrderEvent 复刻 store 的写入侧：created_at 由写入进程填（不传则由
// GORM 的 autoCreateTime 填），事件原样追加，不改工单行。
func (f *spareOrderFake) AppendOrderEvent(_ context.Context, ev *mechops.WorkOrderEvent) error {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now()
	}
	f.events = append(f.events, ev)
	return nil
}

type spareRepoFake struct {
	SpareRepo
	parts     map[uint64]*mechops.SparePart
	locations map[uint64]*mechops.StockLocation
	// events 是直接预置的领用事件；orders 非 nil 时还会投影 OrderRepo 里
	// 真的通过 RecordPartIssue 写进去的事件（见 partIssueEvents）。
	events    []PartIssueEvent
	forecasts []*mechops.SpareForecast
	orders    *spareOrderFake
}

func newSpareRepoFake() *spareRepoFake {
	return &spareRepoFake{
		parts:     map[uint64]*mechops.SparePart{},
		locations: map[uint64]*mechops.StockLocation{},
	}
}

func (f *spareRepoFake) GetPart(_ context.Context, id uint64) (*mechops.SparePart, error) {
	if p, ok := f.parts[id]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("%w: spare part", errs.ErrNotFound)
}

func (f *spareRepoFake) GetLocation(_ context.Context, id uint64) (*mechops.StockLocation, error) {
	if l, ok := f.locations[id]; ok {
		return l, nil
	}
	return nil, fmt.Errorf("%w: stock location", errs.ErrNotFound)
}

// partIssueEvents merges the preset events with the ones written through
// RecordPartIssue. Ids are stable so the cursor paging assertions are
// reproducible.
func (f *spareRepoFake) partIssueEvents() []PartIssueEvent {
	out := make([]PartIssueEvent, 0, len(f.events)+len(f.orders.eventsOrNil()))
	out = append(out, f.events...)
	if f.orders != nil {
		for i, ev := range f.orders.events {
			if ev.EventType != mechops.WOEventPartIssued {
				continue
			}
			section := ""
			if o, ok := f.orders.orders[ev.OrderID]; ok {
				section = o.SectionCode
			}
			out = append(out, PartIssueEvent{
				EventID: uint64(10000 + i), OrderID: ev.OrderID, SectionCode: section,
				PayloadJSON: ev.PayloadJSON, CreatedAt: ev.CreatedAt,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EventID < out[j].EventID })
	return out
}

func (f *spareOrderFake) eventsOrNil() []*mechops.WorkOrderEvent {
	if f == nil {
		return nil
	}
	return f.events
}

func (f *spareRepoFake) ListPartIssuedEvents(_ context.Context, from, to time.Time, afterID uint64, limit int) ([]PartIssueEvent, error) {
	all := f.partIssueEvents()
	out := make([]PartIssueEvent, 0, limit)
	for _, ev := range all {
		if ev.EventID <= afterID {
			continue
		}
		// 半开区间 [from, to)：右边界的事件属于下一个月。
		if ev.CreatedAt.Before(from) || !ev.CreatedAt.Before(to) {
			continue
		}
		out = append(out, ev)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *spareRepoFake) ForecastHistory(_ context.Context, partIDs []uint64, windowStart string) (ForecastHistoryMap, error) {
	out := ForecastHistoryMap{}
	wanted := map[uint64]struct{}{}
	for _, id := range partIDs {
		wanted[id] = struct{}{}
	}
	for _, row := range f.forecasts {
		if row.PeriodMonth < windowStart {
			continue
		}
		if _, ok := wanted[row.SparePartID]; !ok {
			continue
		}
		key := ForecastKey{SparePartID: row.SparePartID, SectionCode: row.SectionCode}
		months := out[key]
		if months == nil {
			months = map[string]int{}
			out[key] = months
		}
		months[row.PeriodMonth] = int(row.SamplesMonths)
	}
	return out, nil
}

// UpsertForecasts 复刻 store 的冲突语义：命中同键时只覆盖
// actual_qty / samples_months / computed_at，**不碰** forecast_qty / method /
// confidence。这样"重跑抹掉预测值"的回归在 biz 侧也会被抓到。
func (f *spareRepoFake) UpsertForecasts(_ context.Context, rows []*mechops.SpareForecast) error {
	for _, row := range rows {
		var hit *mechops.SpareForecast
		for _, cur := range f.forecasts {
			if cur.SparePartID == row.SparePartID && cur.SectionCode == row.SectionCode &&
				cur.PeriodMonth == row.PeriodMonth {
				hit = cur
				break
			}
		}
		if hit == nil {
			f.forecasts = append(f.forecasts, row)
			continue
		}
		hit.ActualQty = row.ActualQty
		hit.SamplesMonths = row.SamplesMonths
		hit.ComputedAt = row.ComputedAt
	}
	return nil
}

func (f *spareRepoFake) ListForecasts(_ context.Context, q ForecastQuery) ([]SpareForecastRow, int64, error) {
	rows := make([]SpareForecastRow, 0, len(f.forecasts))
	for _, fc := range f.forecasts {
		if q.SectionCode != "" && fc.SectionCode != q.SectionCode {
			continue
		}
		if q.PartID > 0 && fc.SparePartID != q.PartID {
			continue
		}
		if q.FromPeriod != "" && fc.PeriodMonth < q.FromPeriod {
			continue
		}
		if q.ToPeriod != "" && fc.PeriodMonth > q.ToPeriod {
			continue
		}
		part := f.parts[fc.SparePartID]
		row := SpareForecastRow{
			SparePartID: fc.SparePartID, SectionCode: fc.SectionCode, PeriodMonth: fc.PeriodMonth,
			ActualQty: fc.ActualQty, ForecastQty: fc.ForecastQty, Method: fc.Method,
			Confidence: fc.Confidence, SamplesMonths: fc.SamplesMonths, ComputedAt: fc.ComputedAt,
		}
		if part != nil {
			row.PartCode, row.PartName, row.Unit = part.PartCode, part.Name, part.Unit
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].PeriodMonth != rows[j].PeriodMonth {
			return rows[i].PeriodMonth > rows[j].PeriodMonth
		}
		if rows[i].SparePartID != rows[j].SparePartID {
			return rows[i].SparePartID < rows[j].SparePartID
		}
		return rows[i].SectionCode < rows[j].SectionCode
	})
	total := int64(len(rows))
	if q.Limit > 0 && len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	return rows, total, nil
}

func (f *spareRepoFake) CountForecastMonths(_ context.Context, sectionCode string) (int, error) {
	months := map[string]struct{}{}
	for _, fc := range f.forecasts {
		if sectionCode != "" && fc.SectionCode != sectionCode {
			continue
		}
		months[fc.PeriodMonth] = struct{}{}
	}
	return len(months), nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

type spareHarness struct {
	svc    *Service
	spares *spareRepoFake
	orders *spareOrderFake
	// stock 是 T-37 的库存端口（T-55 的 RecordPartIssue 现在走它扣减）。
	stock *spareStockFake
}

func newSpareHarness(t *testing.T) *spareHarness {
	t.Helper()
	spares := newSpareRepoFake()
	orders := newSpareOrderFake()
	spares.orders = orders
	// T-37 起 RecordPartIssue 是 IssueParts 的薄包装（扣库存 + 写事件一个事务），
	// 所以这个 T-55 的装置也必须装库存端口 —— 少装一个端口的后果不是"用例变红"，
	// 而是"领用不扣库存"这个缺陷会以 501 的形式被当成装配问题。
	stock := newSpareStockFake(spares.parts, spares.locations, orders)
	svc := New(Options{
		Spares:     spares,
		Orders:     orders,
		SpareStock: stock,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return &spareHarness{svc: svc, spares: spares, orders: orders, stock: stock}
}

func (h *spareHarness) addPart(id uint64, code, name, unit string) {
	h.spares.parts[id] = &mechops.SparePart{ID: id, PartCode: code, Name: name, Unit: unit}
}

func (h *spareHarness) addOrder(id uint64, status, section, dom string) *mechops.WorkOrder {
	return h.orders.add(&mechops.WorkOrder{
		ID: id, OrderNo: fmt.Sprintf("WO-%d", id), Title: "t", Status: status,
		SectionCode: section, Dom: dom,
	})
}

// addEvent presets one part_issued event with an explicit section.
func (h *spareHarness) addEvent(id uint64, section string, payload string, at time.Time) {
	h.spares.events = append(h.spares.events, PartIssueEvent{
		EventID: id, OrderID: 1, SectionCode: section, PayloadJSON: payload, CreatedAt: at.UTC(),
	})
}

func (h *spareHarness) forecast(partID uint64, section, month string) *mechops.SpareForecast {
	for _, fc := range h.spares.forecasts {
		if fc.SparePartID == partID && fc.SectionCode == section && fc.PeriodMonth == month {
			return fc
		}
	}
	return nil
}

func novWindow() (time.Time, time.Time) {
	return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
}

var spareTestScope = Scope{UserID: 42, UserName: "tech@example.test", IsSuperuser: true}

// ---------------------------------------------------------------------------
// 月度聚合
// ---------------------------------------------------------------------------

// TestComputeMonthlyConsumptionSumsPerPartAndSection 是验收 ①：
// 同一 (备件, 中心) 的多条领用相加；不同中心、未归属中心各自成行。
func TestComputeMonthlyConsumptionSumsPerPartAndSection(t *testing.T) {
	h := newSpareHarness(t)
	h.addPart(7, "SP-0007", "摄像机电源", "个")
	h.addPart(9, "SP-0009", "光模块", "个")
	from, _ := novWindow()
	h.addEvent(1, "S01", `{"spare_part_id":7,"qty":2}`, from.Add(time.Hour))
	h.addEvent(2, "S01", `{"spare_part_id":7,"qty":3}`, from.Add(2*time.Hour))
	h.addEvent(3, "S02", `{"spare_part_id":7,"qty":1}`, from.Add(3*time.Hour))
	h.addEvent(4, "", `{"spare_part_id":9,"qty":4,"location_id":3}`, from.Add(4*time.Hour))

	res, err := h.svc.ComputeMonthlyConsumption(context.Background(), "2026-11")
	if err != nil {
		t.Fatalf("compute: %v", err)
	}
	if res.PeriodMonth != "2026-11" {
		t.Fatalf("period = %q, want 2026-11", res.PeriodMonth)
	}
	if res.EventsScanned != 4 || res.EventsSkipped != 0 {
		t.Fatalf("scanned/skipped = %d/%d, want 4/0", res.EventsScanned, res.EventsSkipped)
	}
	if res.Keys != 3 || res.RowsUpserted != 3 {
		t.Fatalf("keys/rows = %d/%d, want 3/3", res.Keys, res.RowsUpserted)
	}

	for _, tc := range []struct {
		partID  uint64
		section string
		want    int
	}{
		{7, "S01", 5},
		{7, "S02", 1},
		{9, "", 4}, // 工单没有中心 → 空串事实行，不是"全域"派生行
	} {
		fc := h.forecast(tc.partID, tc.section, "2026-11")
		if fc == nil {
			t.Fatalf("缺少行 (part=%d section=%q)", tc.partID, tc.section)
		}
		if fc.ActualQty != tc.want {
			t.Fatalf("actual_qty (part=%d section=%q) = %d, want %d", tc.partID, tc.section, fc.ActualQty, tc.want)
		}
		// 本期不产生预测值。
		if fc.ForecastQty != nil || fc.Confidence != nil {
			t.Fatalf("本期预测列必须为 null：%+v", fc)
		}
		if fc.Method != mechops.ForecastMethodNone {
			t.Fatalf("method = %q, want none", fc.Method)
		}
		if fc.SamplesMonths != 1 {
			t.Fatalf("samples_months = %d, want 1（窗口内第一次有数）", fc.SamplesMonths)
		}
		if fc.ComputedAt.Location() != time.UTC {
			t.Fatalf("computed_at 必须是 UTC：%v", fc.ComputedAt)
		}
	}
}

// TestComputeMonthlyConsumptionExcludesRightBoundary 是验收 ②：
// 落在 [from, to) 右边界（= 次月 1 日 00:00Z）的领用属于下一个月。
func TestComputeMonthlyConsumptionExcludesRightBoundary(t *testing.T) {
	h := newSpareHarness(t)
	from, to := novWindow()
	h.addEvent(1, "S01", `{"spare_part_id":7,"qty":2}`, from)
	h.addEvent(2, "S01", `{"spare_part_id":7,"qty":9}`, to)

	res, err := h.svc.ComputeMonthlyConsumption(context.Background(), "2026-11")
	if err != nil {
		t.Fatalf("compute: %v", err)
	}
	if res.EventsScanned != 1 {
		t.Fatalf("scanned = %d, want 1（右边界必须排除）", res.EventsScanned)
	}
	fc := h.forecast(7, "S01", "2026-11")
	if fc == nil || fc.ActualQty != 2 {
		t.Fatalf("actual_qty = %+v, want 2", fc)
	}
}

// TestComputeMonthlyConsumptionSkipsBadPayload 是验收 ③：
// 坏 payload / qty<=0 只跳过并计数，不中断整月。
func TestComputeMonthlyConsumptionSkipsBadPayload(t *testing.T) {
	h := newSpareHarness(t)
	from, _ := novWindow()
	h.addEvent(1, "S01", `not-json`, from.Add(time.Hour))
	h.addEvent(2, "S01", `{"spare_part_id":7,"qty":0}`, from.Add(2*time.Hour))
	h.addEvent(3, "S01", `{"qty":5}`, from.Add(3*time.Hour))
	h.addEvent(4, "S01", `{"spare_part_id":7,"qty":6}`, from.Add(4*time.Hour))

	res, err := h.svc.ComputeMonthlyConsumption(context.Background(), "2026-11")
	if err != nil {
		t.Fatalf("一条脏 payload 不该中断整月：%v", err)
	}
	if res.EventsSkipped != 3 {
		t.Fatalf("skipped = %d, want 3", res.EventsSkipped)
	}
	fc := h.forecast(7, "S01", "2026-11")
	if fc == nil || fc.ActualQty != 6 {
		t.Fatalf("正常事件必须仍然计入：%+v", fc)
	}
}

// TestComputeMonthlyConsumptionIsIdempotent 是验收 ④：
// 同一 period 跑两次，samples_months 不变（读-改-写不能自增）。
func TestComputeMonthlyConsumptionIsIdempotent(t *testing.T) {
	h := newSpareHarness(t)
	from, _ := novWindow()
	h.addEvent(1, "S01", `{"spare_part_id":7,"qty":2}`, from.Add(time.Hour))

	for i := 0; i < 3; i++ {
		if _, err := h.svc.ComputeMonthlyConsumption(context.Background(), "2026-11"); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	if n := len(h.spares.forecasts); n != 1 {
		t.Fatalf("行数 = %d, want 1（同键重跑不新增行）", n)
	}
	if got := h.forecast(7, "S01", "2026-11").SamplesMonths; got != 1 {
		t.Fatalf("samples_months = %d, want 1（重跑不得累加）", got)
	}
}

// TestComputeMonthlyConsumptionCapsSamplesAt12 是验收 ⑤：
// 连续 13 个月都跑一遍，samples_months 封顶 12。
func TestComputeMonthlyConsumptionCapsSamplesAt12(t *testing.T) {
	h := newSpareHarness(t)
	ctx := context.Background()
	start := time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 13; i++ {
		at := start.AddDate(0, i, 0)
		month := at.Format("2006-01")
		h.addEvent(uint64(100+i), "S01", `{"spare_part_id":7,"qty":1}`, at.Add(time.Hour))
		if _, err := h.svc.ComputeMonthlyConsumption(ctx, month); err != nil {
			t.Fatalf("compute %s: %v", month, err)
		}
		got := h.forecast(7, "S01", month).SamplesMonths
		want := uint8(i + 1)
		if want > ForecastMonthWindow {
			want = ForecastMonthWindow
		}
		if got != want {
			t.Fatalf("%s samples_months = %d, want %d", month, got, want)
		}
	}
	// 第 13 个月必须已经封顶，且表里保留 13 行（窗口只影响 samples_months，
	// 不删历史行 —— 二期回填需要完整序列）。
	if got := h.forecast(7, "S01", start.AddDate(0, 12, 0).Format("2006-01")); got == nil || got.SamplesMonths != 12 {
		t.Fatalf("第 13 个月应封顶 12：%+v", got)
	}
	if n := len(h.spares.forecasts); n != 13 {
		t.Fatalf("行数 = %d, want 13", n)
	}
}

// TestComputeMonthlyConsumptionDefaultsToPreviousUTCMonth：空串 = 上一个 UTC
// 自然月（worker 的常规调用形态）。
func TestComputeMonthlyConsumptionDefaultsToPreviousUTCMonth(t *testing.T) {
	h := newSpareHarness(t)
	now := time.Now().UTC()
	lastMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	h.addEvent(1, "S01", `{"spare_part_id":7,"qty":4}`, lastMonth.Add(6*time.Hour))

	res, err := h.svc.ComputeMonthlyConsumption(context.Background(), "")
	if err != nil {
		t.Fatalf("compute: %v", err)
	}
	want := lastMonth.Format("2006-01")
	if res.PeriodMonth != want {
		t.Fatalf("period = %q, want %q", res.PeriodMonth, want)
	}
	if fc := h.forecast(7, "S01", want); fc == nil || fc.ActualQty != 4 {
		t.Fatalf("上月领用没汇总进来：%+v", fc)
	}
}

// ---------------------------------------------------------------------------
// 报表
// ---------------------------------------------------------------------------

// TestSpareConsumptionReportOnEmptyTable 是验收 ⑥（也是 T-04 的验收 ①）：
// 表空 → state=accumulating、months_accumulated=0、无错误、rows 是空数组。
func TestSpareConsumptionReportOnEmptyTable(t *testing.T) {
	h := newSpareHarness(t)
	report, err := h.svc.SpareConsumptionReport(context.Background(), spareTestScope, SpareConsumptionQuery{})
	if err != nil {
		t.Fatalf("空表不该报错：%v", err)
	}
	if report.Rows == nil {
		t.Fatal("rows 必须是空数组而不是 null（前端表格直接渲染它）")
	}
	if len(report.Rows) != 0 {
		t.Fatalf("rows = %d, want 0", len(report.Rows))
	}
	if report.Accumulation.State != AccumulationStateAccumulating {
		t.Fatalf("state = %q, want accumulating", report.Accumulation.State)
	}
	if report.Accumulation.MonthsAccumulated != 0 {
		t.Fatalf("months_accumulated = %d, want 0", report.Accumulation.MonthsAccumulated)
	}
	if report.Accumulation.MonthsRequired != ForecastMonthWindow {
		t.Fatalf("months_required = %d, want %d", report.Accumulation.MonthsRequired, ForecastMonthWindow)
	}
	if report.Accumulation.LatestPeriod != "" {
		t.Fatalf("latest_period = %q, want 空串", report.Accumulation.LatestPeriod)
	}
	if report.Totals != (ConsumptionTotals{}) {
		t.Fatalf("totals = %+v, want 全 0", report.Totals)
	}
	if report.Truncated {
		t.Fatal("空表不该 truncated")
	}
	if len(report.Notes) == 0 {
		t.Fatal("notes 必须声明口径（口径声明是验收的一部分）")
	}
}

// TestSpareConsumptionReportTotalsAndReady：12 个月后 state=ready，
// 全域合计 = 各事实行之和（表内没有派生全域行，所以不会重复计数）。
func TestSpareConsumptionReportTotalsAndReady(t *testing.T) {
	h := newSpareHarness(t)
	h.addPart(7, "SP-0007", "摄像机电源", "个")
	ctx := context.Background()
	start := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < ForecastMonthWindow; i++ {
		at := start.AddDate(0, i, 0)
		month := at.Format("2006-01")
		h.addEvent(uint64(200+i), "S01", `{"spare_part_id":7,"qty":2}`, at.Add(time.Hour))
		h.addEvent(uint64(300+i), "S02", `{"spare_part_id":7,"qty":1}`, at.Add(2*time.Hour))
		if _, err := h.svc.ComputeMonthlyConsumption(ctx, month); err != nil {
			t.Fatalf("compute %s: %v", month, err)
		}
	}

	report, err := h.svc.SpareConsumptionReport(ctx, spareTestScope, SpareConsumptionQuery{})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if report.Accumulation.State != AccumulationStateReady {
		t.Fatalf("state = %q, want ready", report.Accumulation.State)
	}
	if report.Accumulation.MonthsAccumulated != ForecastMonthWindow {
		t.Fatalf("months_accumulated = %d, want %d", report.Accumulation.MonthsAccumulated, ForecastMonthWindow)
	}
	wantLatest := start.AddDate(0, ForecastMonthWindow-1, 0).Format("2006-01")
	if report.Accumulation.LatestPeriod != wantLatest {
		t.Fatalf("latest_period = %q, want %q", report.Accumulation.LatestPeriod, wantLatest)
	}
	if want := ForecastMonthWindow * 3; report.Totals.ActualQty != want {
		t.Fatalf("totals.actual_qty = %d, want %d（2+1 每月 × 12）", report.Totals.ActualQty, want)
	}
	if report.Totals.Parts != 1 || report.Totals.Sections != 2 {
		t.Fatalf("totals = %+v, want parts=1 sections=2", report.Totals)
	}
	if len(report.Rows) != ForecastMonthWindow*2 {
		t.Fatalf("rows = %d, want %d", len(report.Rows), ForecastMonthWindow*2)
	}

	// 按中心过滤：只剩那个中心的行。
	only, err := h.svc.SpareConsumptionReport(ctx, spareTestScope, SpareConsumptionQuery{SectionCode: "S02"})
	if err != nil {
		t.Fatalf("report S02: %v", err)
	}
	if only.Totals.Sections != 1 || only.Totals.ActualQty != ForecastMonthWindow {
		t.Fatalf("S02 报表 = %+v, want sections=1 actual=%d", only.Totals, ForecastMonthWindow)
	}
}

// TestSpareConsumptionReportRejectsBadPeriod：期间格式错误是 400 而不是空报表。
func TestSpareConsumptionReportRejectsBadPeriod(t *testing.T) {
	h := newSpareHarness(t)
	for _, q := range []SpareConsumptionQuery{
		{FromPeriod: "2026-13"},
		{ToPeriod: "202611"},
		{FromPeriod: "2026-12", ToPeriod: "2026-01"},
	} {
		if _, err := h.svc.SpareConsumptionReport(context.Background(), spareTestScope, q); !isErrInvalid(err) {
			t.Fatalf("query %+v → %v, want ErrInvalid", q, err)
		}
	}
}

// ---------------------------------------------------------------------------
// 登记领用
// ---------------------------------------------------------------------------

// TestRecordPartIssueWritesEventPickedUpByAggregation：验收 ③的整链证据
// （登记 → 聚合 → 报表），同一 fake 串起来。
func TestRecordPartIssueWritesEventPickedUpByAggregation(t *testing.T) {
	h := newSpareHarness(t)
	h.addPart(7, "SP-0007", "摄像机电源", "个")
	h.spares.locations[3] = &mechops.StockLocation{ID: 3, LocationCode: "LOC-1", SectionCode: "S01", Enabled: true}
	// T-37 起领用是真扣库存（R-37-5）：先给这个库位放 5 个，否则本条会以
	// "库存不足 409"失败 —— 而那正是"扣减生效了"的反向证据。
	h.stock.addLevel(7, 3, 5)
	order := h.addOrder(1, mechops.OrderProcessing, "S01", "dom:1")

	ctx := context.Background()
	locID := uint64(3)
	ev, err := h.svc.RecordPartIssue(ctx, spareTestScope, order.ID, &RecordPartIssueInput{
		SparePartID: 7, Qty: 2, LocationID: &locID, Note: "现场更换",
	})
	if err != nil {
		t.Fatalf("record part issue: %v", err)
	}
	if ev.EventType != mechops.WOEventPartIssued {
		t.Fatalf("event_type = %q, want %q", ev.EventType, mechops.WOEventPartIssued)
	}
	if ev.FromStatus != order.Status || ev.ToStatus != order.Status {
		t.Fatalf("领用不是状态流转：%q→%q", ev.FromStatus, ev.ToStatus)
	}
	if !mechops.IsValidWOEventType(ev.EventType) {
		t.Fatal("part_issued 必须属于工单事件闭集")
	}
	if ev.ActorID == nil || *ev.ActorID != spareTestScope.UserID {
		t.Fatalf("actor_id = %v, want %d", ev.ActorID, spareTestScope.UserID)
	}

	period := time.Now().UTC().Format("2006-01")
	if _, err := h.svc.ComputeMonthlyConsumption(ctx, period); err != nil {
		t.Fatalf("compute: %v", err)
	}
	fc := h.forecast(7, "S01", period)
	if fc == nil || fc.ActualQty != 2 {
		t.Fatalf("登记的事件没被聚合扫到：%+v", fc)
	}
}

// TestRecordPartIssueRejectsCancelledOrder 是验收 ⑦。
func TestRecordPartIssueRejectsCancelledOrder(t *testing.T) {
	h := newSpareHarness(t)
	h.addPart(7, "SP-0007", "摄像机电源", "个")
	order := h.addOrder(1, mechops.OrderCancelled, "S01", "dom:1")

	_, err := h.svc.RecordPartIssue(context.Background(), spareTestScope, order.ID,
		&RecordPartIssueInput{SparePartID: 7, Qty: 1})
	if !isErrConflicts(err) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if len(h.orders.events) != 0 {
		t.Fatalf("被拒绝的请求不该写事件，got %d", len(h.orders.events))
	}
}

// TestRecordPartIssueValidation：四种入参错误必须各自落对 sentinel，
// 否则 HTTP 层会全部变成 500。
func TestRecordPartIssueValidation(t *testing.T) {
	h := newSpareHarness(t)
	h.addPart(7, "SP-0007", "摄像机电源", "个")
	order := h.addOrder(1, mechops.OrderProcessing, "S01", "dom:1")
	ctx := context.Background()

	if _, err := h.svc.RecordPartIssue(ctx, spareTestScope, order.ID, &RecordPartIssueInput{SparePartID: 7, Qty: 0}); !isErrInvalid(err) {
		t.Fatalf("qty=0 → %v, want ErrInvalid", err)
	}
	if _, err := h.svc.RecordPartIssue(ctx, spareTestScope, order.ID, &RecordPartIssueInput{Qty: 1}); !isErrInvalid(err) {
		t.Fatalf("缺 spare_part_id → %v, want ErrInvalid", err)
	}
	if _, err := h.svc.RecordPartIssue(ctx, spareTestScope, order.ID, &RecordPartIssueInput{SparePartID: 999, Qty: 1}); !isNotFound(err) {
		t.Fatalf("备件不存在 → %v, want ErrNotFound", err)
	}
	locID := uint64(404)
	if _, err := h.svc.RecordPartIssue(ctx, spareTestScope, order.ID,
		&RecordPartIssueInput{SparePartID: 7, Qty: 1, LocationID: &locID}); !isErrInvalid(err) {
		t.Fatalf("库位不存在 → %v, want ErrInvalid（库位是入参不是资源路径）", err)
	}
	if _, err := h.svc.RecordPartIssue(ctx, spareTestScope, 999, &RecordPartIssueInput{SparePartID: 7, Qty: 1}); !isNotFound(err) {
		t.Fatalf("工单不存在 → %v, want ErrNotFound", err)
	}
}

// TestSpareUseCasesReportNotWiredWhenPortMissing：端口没接上必须是 not-wired
// （501），不能静默返回空报表 —— 那会让装配缺陷看起来像"没人领用过备件"。
func TestSpareUseCasesReportNotWiredWhenPortMissing(t *testing.T) {
	svc := New(Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx := context.Background()
	if _, err := svc.SpareConsumptionReport(ctx, spareTestScope, SpareConsumptionQuery{}); !isNotWired(err) {
		t.Fatalf("report → %v, want ErrNotWiredYet", err)
	}
	if _, err := svc.ComputeMonthlyConsumption(ctx, ""); !isNotWired(err) {
		t.Fatalf("compute → %v, want ErrNotWiredYet", err)
	}
	if _, err := svc.RecordPartIssue(ctx, spareTestScope, 1, &RecordPartIssueInput{SparePartID: 1, Qty: 1}); !isNotWired(err) {
		t.Fatalf("record → %v, want ErrNotWiredYet", err)
	}
	if err := svc.RunSpareForecastLoop(ctx); !isNotWired(err) {
		t.Fatalf("worker → %v, want ErrNotWiredYet（不挂空转循环）", err)
	}
}

// TestWOEventClosedSetHasElevenEntries：事件闭集 10 → 11，
// 且没有把既有 10 项挤掉（挤掉会让历史事件的校验全部失败）。
func TestWOEventClosedSetHasElevenEntries(t *testing.T) {
	valid := []string{
		mechops.WOEventCreated, mechops.WOEventAssigned, mechops.WOEventAcknowledged,
		mechops.WOEventEscalated, mechops.WOEventNote, mechops.WOEventAction,
		mechops.WOEventResolved, mechops.WOEventClosed, mechops.WOEventReopened,
		mechops.WOEventCancelled, mechops.WOEventPartIssued,
	}
	if len(valid) != 11 {
		t.Fatalf("闭集长度 = %d, want 11", len(valid))
	}
	for _, v := range valid {
		if !mechops.IsValidWOEventType(v) {
			t.Fatalf("%q 必须在工单事件闭集里", v)
		}
	}
	for _, v := range []string{"", "part_issue", "PART_ISSUED", "consumed"} {
		if mechops.IsValidWOEventType(v) {
			t.Fatalf("%q 不该被认成工单事件（闭集被放宽了）", v)
		}
	}
}

// ---------------------------------------------------------------------------
// err helpers（只在本文件用，避免与其它测试文件的 helper 重名）
// ---------------------------------------------------------------------------

func isErrInvalid(err error) bool { return errors.Is(err, errs.ErrInvalid) }

func isErrConflicts(err error) bool { return errors.Is(err, errs.ErrConflict) }

func isNotFound(err error) bool { return errors.Is(err, errs.ErrNotFound) }

func isNotWired(err error) bool { return errors.Is(err, errs.ErrNotWiredYet) }
