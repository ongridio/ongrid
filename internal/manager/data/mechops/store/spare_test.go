package store

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// T-55 / T-02 验收：备件四表的存储层
//
// 每一条都对应一个"不报错但数据会错"的形状：
//   - upsert 不是幂等 → 同一 (备件,中心,月) 出现多行，报表被重复计数
//   - DoUpdates 带上预测列 → 二期回填的预测值被月度重跑抹回 NULL
//   - 索引漏 delete_marker → 软删后同键再也建不起来
//   - 游标分页漏行/重行 → 月末几笔领用静默消失
//   - 空表报错 → "数据积累中"变成 500
// ---------------------------------------------------------------------------

func spareIntPtr(v int) *int { return &v }

// spareFixture 建库、迁移，并放入一个备件 + 一个库位 + 一张工单。
type spareFixture struct {
	db     *gorm.DB
	repo   *Repo
	ctx    context.Context
	part   *mechops.SparePart
	order  *mechops.WorkOrder
	loc    *mechops.StockLocation
	nextEv uint64
}

func newSpareFixture(t *testing.T) *spareFixture {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	f := &spareFixture{db: db, repo: New(db), ctx: context.Background()}
	f.part = &mechops.SparePart{PartCode: "SP-0007", Name: "摄像机电源", Unit: "个"}
	if err := db.Create(f.part).Error; err != nil {
		t.Fatalf("seed part: %v", err)
	}
	f.loc = &mechops.StockLocation{
		LocationCode: "LOC-S01-C", LocationType: mechops.LocationTypeCenter,
		SectionCode: "S01", Name: "S01 中心库", Enabled: true, Dom: p1TestDom,
	}
	if err := db.Create(f.loc).Error; err != nil {
		t.Fatalf("seed location: %v", err)
	}
	f.order = &mechops.WorkOrder{
		OrderNo: "WO-1", Title: "摄像机不亮", PrimaryResourceID: 1,
		LevelCode: "P3", Status: mechops.OrderProcessing, SectionCode: "S01", Dom: "dom:1",
	}
	if err := db.Create(f.order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}
	return f
}

// addEvent appends one part_issued event at a given instant.
func (f *spareFixture) addEvent(t *testing.T, orderID uint64, payload string, at time.Time) uint64 {
	t.Helper()
	f.nextEv++
	ev := &mechops.WorkOrderEvent{
		ID: f.nextEv, OrderID: orderID, EventType: mechops.WOEventPartIssued,
		FromStatus: mechops.OrderProcessing, ToStatus: mechops.OrderProcessing,
		Source: mechops.EventSourceAPI, PayloadJSON: payload, CreatedAt: at.UTC(),
	}
	if err := f.db.Create(ev).Error; err != nil {
		t.Fatalf("seed event: %v", err)
	}
	return ev.ID
}

func forecastRow(partID uint64, section, month string, qty int) *mechops.SpareForecast {
	return &mechops.SpareForecast{
		SparePartID: partID, SectionCode: section, PeriodMonth: month,
		ActualQty: qty, Method: mechops.ForecastMethodNone,
		SamplesMonths: 1, ComputedAt: time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC),
	}
}

// TestUpsertForecastsIsIdempotentPerBusinessKey：同键写两次 → 一行，
// actual_qty 取第二次的值（重跑覆盖，不是相加）。
func TestUpsertForecastsIsIdempotentPerBusinessKey(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	row := forecastRow(f.part.ID, "S01", "2026-11", 3)
	if err := f.repo.UpsertForecasts(f.ctx, []*mechops.SpareForecast{row}); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	second := forecastRow(f.part.ID, "S01", "2026-11", 8)
	second.SamplesMonths = 2
	if err := f.repo.UpsertForecasts(f.ctx, []*mechops.SpareForecast{second}); err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	var rows []*mechops.SpareForecast
	if err := f.db.Where("spare_part_id = ? AND delete_marker = 0", f.part.ID).Find(&rows).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1（同键 upsert 不该新增行）", len(rows))
	}
	if rows[0].ActualQty != 8 {
		t.Fatalf("actual_qty = %d, want 8（重跑取最后一次汇总）", rows[0].ActualQty)
	}
	if rows[0].SamplesMonths != 2 {
		t.Fatalf("samples_months = %d, want 2", rows[0].SamplesMonths)
	}
}

// TestUpsertForecastsKeepsPredictionColumns 是 DoUpdates 白名单的守卫。
//
// 预置一条已经带上预测值的行（模拟二期 FR-606 回填之后的状态），再用
// "本期形状"（forecast_qty/method/confidence 全空）重跑一次聚合：
// 预测列必须原样保留。若有人把 forecast_qty 加进 AssignmentColumns，
// 这条会红 —— 而且生产上表现为"预测一直算不出来"，极难定位。
func TestUpsertForecastsKeepsPredictionColumns(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	seeded := forecastRow(f.part.ID, "S01", "2026-11", 3)
	seeded.ForecastQty = spareIntPtr(9)
	seeded.Method = "ma3"
	seeded.Confidence = nil
	if err := f.db.Create(seeded).Error; err != nil {
		t.Fatalf("seed prediction row: %v", err)
	}

	rerun := forecastRow(f.part.ID, "S01", "2026-11", 5)
	rerun.ForecastQty = nil
	rerun.Method = mechops.ForecastMethodNone
	if err := f.repo.UpsertForecasts(f.ctx, []*mechops.SpareForecast{rerun}); err != nil {
		t.Fatalf("rerun upsert: %v", err)
	}

	var got mechops.SpareForecast
	if err := f.db.Where("spare_part_id = ? AND section_code = ? AND period_month = ?",
		f.part.ID, "S01", "2026-11").First(&got).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got.ActualQty != 5 {
		t.Fatalf("actual_qty = %d, want 5（本期该写的列必须更新）", got.ActualQty)
	}
	if got.ForecastQty == nil || *got.ForecastQty != 9 {
		t.Fatalf("forecast_qty = %v, want 9（DoUpdates 不得覆盖预测列）", got.ForecastQty)
	}
	if got.Method != "ma3" {
		t.Fatalf("method = %q, want ma3（DoUpdates 不得覆盖 method）", got.Method)
	}
}

// TestUpsertForecastsAllowsRebuildAfterSoftDelete 是 uk_forecast 四列的证据：
// 软删一行后，同一 (备件, 中心, 月) 必须能重新插入。
func TestUpsertForecastsAllowsRebuildAfterSoftDelete(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	if err := f.repo.UpsertForecasts(f.ctx, []*mechops.SpareForecast{forecastRow(f.part.ID, "S01", "2026-11", 3)}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := f.db.Where("spare_part_id = ? AND section_code = ? AND period_month = ?",
		f.part.ID, "S01", "2026-11").Delete(&mechops.SpareForecast{}).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	if err := f.repo.UpsertForecasts(f.ctx, []*mechops.SpareForecast{forecastRow(f.part.ID, "S01", "2026-11", 4)}); err != nil {
		t.Fatalf("rebuild after soft delete: %v", err)
	}

	var n int64
	if err := f.db.Model(&mechops.SpareForecast{}).
		Where("spare_part_id = ? AND period_month = ? AND delete_marker = 0", f.part.ID, "2026-11").
		Count(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("活行 = %d, want 1", n)
	}
}

// TestForecastHistoryOnlyReturnsRollingWindow：只回窗口内的月份，
// 更早的行既不贡献 samples_months 也不该被读出来。
func TestForecastHistoryOnlyReturnsRollingWindow(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	for _, month := range []string{"2025-11", "2025-12", "2026-01", "2026-02"} {
		if err := f.repo.UpsertForecasts(f.ctx, []*mechops.SpareForecast{forecastRow(f.part.ID, "S01", month, 1)}); err != nil {
			t.Fatalf("seed %s: %v", month, err)
		}
	}

	got, err := f.repo.ForecastHistory(f.ctx, []uint64{f.part.ID}, "2025-12")
	if err != nil {
		t.Fatalf("forecast history: %v", err)
	}
	months := got[biz.ForecastKey{SparePartID: f.part.ID, SectionCode: "S01"}]
	if len(months) != 3 {
		t.Fatalf("窗口内月份 = %d (%v), want 3（2025-12 及以后）", len(months), months)
	}
	if _, ok := months["2025-11"]; ok {
		t.Fatalf("窗口外的 2025-11 不该返回：%v", months)
	}

	// 没有行的备件也要得到空结果，而不是报错。
	empty, err := f.repo.ForecastHistory(f.ctx, []uint64{999}, "2025-12")
	if err != nil {
		t.Fatalf("forecast history (unknown part): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("未知备件应得空 map，got %v", empty)
	}
}

// TestListPartIssuedEventsPaginatesWithoutGaps 是游标分页的证据：
// 5 条事件按 limit=2 翻三页，id 不重不漏；右边界（=to）不计入；
// 工单被软删后它的事件仍然返回（领用是已发生的事实）。
func TestListPartIssuedEventsPaginatesWithoutGaps(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	want := []uint64{
		f.addEvent(t, f.order.ID, `{"spare_part_id":7,"qty":2}`, from.Add(1*time.Hour)),
		f.addEvent(t, f.order.ID, `{"spare_part_id":7,"qty":1}`, from.Add(9*time.Hour)),
		f.addEvent(t, f.order.ID, `{"spare_part_id":7,"qty":3}`, from.Add(20*24*time.Hour)),
		f.addEvent(t, f.order.ID, `{"spare_part_id":7,"qty":4}`, to.Add(-time.Second)),
		f.addEvent(t, f.order.ID, `{"spare_part_id":7,"qty":5}`, to.Add(-time.Millisecond)),
	}
	// 右边界的事件必须被排除（半开区间）。
	f.addEvent(t, f.order.ID, `{"spare_part_id":7,"qty":99}`, to)
	// 窗口外（上月）的事件也必须被排除。
	f.addEvent(t, f.order.ID, `{"spare_part_id":7,"qty":98}`, from.Add(-time.Second))

	// 工单事后被软删：事件仍必须可读，且中心码仍来自那张单。
	if err := f.db.Delete(&mechops.WorkOrder{}, f.order.ID).Error; err != nil {
		t.Fatalf("soft delete order: %v", err)
	}

	var gotIDs []uint64
	var afterID uint64
	for {
		page, err := f.repo.ListPartIssuedEvents(f.ctx, from, to, afterID, 2)
		if err != nil {
			t.Fatalf("list page: %v", err)
		}
		if len(page) == 0 {
			break
		}
		for _, ev := range page {
			gotIDs = append(gotIDs, ev.EventID)
			afterID = ev.EventID
			if ev.SectionCode != "S01" {
				t.Fatalf("section_code = %q, want S01（应来自工单）", ev.SectionCode)
			}
			if ev.OrderID != f.order.ID {
				t.Fatalf("order_id = %d, want %d", ev.OrderID, f.order.ID)
			}
		}
		if len(page) < 2 {
			break
		}
	}
	if len(gotIDs) != len(want) {
		t.Fatalf("事件数 = %d (%v), want %d", len(gotIDs), gotIDs, len(want))
	}
	for i, id := range want {
		if gotIDs[i] != id {
			t.Fatalf("第 %d 条 = %d, want %d（顺序必须是 id ASC）", i, gotIDs[i], id)
		}
	}
}

// TestCountForecastMonthsOnEmptyTableIsZeroNotError 是验收项「表空不报错」。
func TestCountForecastMonthsOnEmptyTableIsZeroNotError(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	n, err := f.repo.CountForecastMonths(f.ctx, "")
	if err != nil {
		t.Fatalf("empty table must not error, got %v", err)
	}
	if n != 0 {
		t.Fatalf("count = %d, want 0", n)
	}

	// 同一个月两个中心 → 仍然只算 1 个月。
	for _, section := range []string{"S01", "S02"} {
		if err := f.repo.UpsertForecasts(f.ctx, []*mechops.SpareForecast{forecastRow(f.mustPartID(t), section, "2026-11", 1)}); err != nil {
			t.Fatalf("seed %s: %v", section, err)
		}
	}
	if n, err = f.repo.CountForecastMonths(f.ctx, ""); err != nil || n != 1 {
		t.Fatalf("count = %d (err %v), want 1（COUNT DISTINCT period_month）", n, err)
	}
	if n, err = f.repo.CountForecastMonths(f.ctx, "S02"); err != nil || n != 1 {
		t.Fatalf("count(S02) = %d (err %v), want 1", n, err)
	}
	if n, err = f.repo.CountForecastMonths(f.ctx, "S99"); err != nil || n != 0 {
		t.Fatalf("count(S99) = %d (err %v), want 0", n, err)
	}
}

// mustPartID returns the fixture part id (guards against a half-built fixture).
func (f *spareFixture) mustPartID(t *testing.T) uint64 {
	t.Helper()
	if f.part == nil || f.part.ID == 0 {
		t.Fatalf("fixture part missing")
	}
	return f.part.ID
}

// TestListForecastsJoinsPartMasterAndTruncates：报表行带出备件展示列，
// total 是过滤后的命中数（用于 truncated），排序按 period DESC。
func TestListForecastsJoinsPartMasterAndTruncates(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	for _, month := range []string{"2026-10", "2026-11"} {
		if err := f.repo.UpsertForecasts(f.ctx, []*mechops.SpareForecast{forecastRow(f.part.ID, "S01", month, 2)}); err != nil {
			t.Fatalf("seed %s: %v", month, err)
		}
	}
	rows, total, err := f.repo.ListForecasts(f.ctx, biz.ForecastQuery{Limit: 1})
	if err != nil {
		t.Fatalf("list forecasts: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2（命中数，不是返回行数）", total)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1（Limit=1）", len(rows))
	}
	if rows[0].PeriodMonth != "2026-11" {
		t.Fatalf("首行 period = %q, want 2026-11（period DESC）", rows[0].PeriodMonth)
	}
	if rows[0].PartCode != "SP-0007" || rows[0].PartName != "摄像机电源" || rows[0].Unit != "个" {
		t.Fatalf("备件主数据没 JOIN 上：%+v", rows[0])
	}
	if rows[0].Method != mechops.ForecastMethodNone {
		t.Fatalf("method = %q, want none", rows[0].Method)
	}
	if rows[0].ForecastQty != nil || rows[0].Confidence != nil {
		t.Fatalf("本期预测列必须为 null：%+v", rows[0])
	}

	// 期间过滤：from=2026-11 只回 11 月。
	rows, total, err = f.repo.ListForecasts(f.ctx, biz.ForecastQuery{FromPeriod: "2026-11"})
	if err != nil {
		t.Fatalf("list with period filter: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].PeriodMonth != "2026-11" {
		t.Fatalf("期间过滤失效：total=%d rows=%+v", total, rows)
	}
}

// TestSpareTablesCarryTheirSingleColumnIndexes：三张表的单列索引不进
// documentedIndexes（那份清单只列复合索引），但它们同样会被漏掉，而漏掉
// 的表现是"报表变慢"而不是报错。这里点名把 T-55 声明的单列索引钉住。
func TestSpareTablesCarryTheirSingleColumnIndexes(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	for _, tc := range []struct {
		model any
		name  string
	}{
		{&mechops.SparePart{}, "uk_part_code"},
		{&mechops.SparePart{}, "idx_part_discontinued"},
		{&mechops.StockLocation{}, "uk_sl_code"},
		{&mechops.SpareStockLevel{}, "uk_ssl"},
		{&mechops.SpareForecast{}, "uk_forecast"},
		// 二期回填与人工排查用的单列索引；本期的 ForecastHistory 范围扫也用它。
		{&mechops.SpareForecast{}, "idx_fc_period"},
		{&mechops.SpareForecast{}, "idx_fc_computed"},
	} {
		if !f.db.Migrator().HasIndex(tc.model, tc.name) {
			t.Errorf("缺少索引 %s", tc.name)
		}
	}
}
