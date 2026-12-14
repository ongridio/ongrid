package spareverify

// ---------------------------------------------------------------------------
// QA 独立验证（T-55）：真实 SQLite → 真实 store.Repo → 真实 biz.Service → 真实 chi 路由
//
// 工程自带的 T-55 测试在 store 层用真库、在 biz 层用 fake、在 server 层又用另一
// 份 fake。于是三条最危险的缝从来没被同时穿过：
//
//	① biz 的"读-改-写" samples_months 与 store 的 upsert 白名单之间；
//	② payload 解析失败与 EventsSkipped 之间（SQL 侧的 created_at 过滤决定扫到几条）；
//	③ 「表空 → 200」这条验收要成立，前提是 store 的 COUNT 在真库上空表返回 0 而不是报错。
//
// 这个文件把三层串起来跑，一条断言对应一个"不报错但数字会错"的形状。
// 不 mock 任何存储层。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	store "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	server "github.com/ongridio/ongrid/internal/manager/server/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// ---------------------------------------------------------------------------
// stack：一次性把真库、真仓储、真用例、真路由装起来
// ---------------------------------------------------------------------------

type stack struct {
	t      *testing.T
	db     *gorm.DB
	repo   *store.Repo
	domain *biz.Service
	router chi.Router

	partA  uint64 // SP-0007
	partB  uint64 // SP-0009
	orderS uint64 // section_code = S01
	orderT uint64 // section_code = S02
	orderN uint64 // section_code = ""（无法归属中心）
	locID  uint64
}

func newStack(t *testing.T) *stack {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", name)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := store.Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := store.New(db)
	domain := biz.New(biz.Options{
		Spares: repo,
		Orders: repo, // 同一个真仓储：AppendOrderEvent / GetOrder 都走真 SQL
		// SpareStock 是 RecordPartIssue 的必填端口（T-37 起领用要扣库存/写流水）。
		// 漏装时 requireSpareStock 返回 501 mechops.spare_stock_not_wired，
		// 而本用例要验证的正是「真扣减 → 真事件 → 真聚合」这条链。
		SpareStock: repo, // *store.Repo 已实现 SpareStockRepo（包内有编译期断言）
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	h := server.New(svc.New(domain, nil))

	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(tenantctx.With(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "qa@example.test", Role: "admin", IsSuperuser: true,
			})))
		})
	})
	h.Register(router)

	s := &stack{t: t, db: db, repo: repo, domain: domain, router: router}

	s.partA = s.seedPart("SP-0007", "摄像机电源", "个")
	s.partB = s.seedPart("SP-0009", "光模块", "个")
	loc := &mechops.StockLocation{
		LocationCode: "LOC-S01-C", LocationType: mechops.LocationTypeCenter,
		SectionCode: "S01", Name: "S01 中心库", Enabled: true,
		// T-51 P1-1：库位夹具带中心归属（`dom=''` = 未归属 = 对任何人不可见）。
		Dom: "dom:1",
	}
	if err := db.Create(loc).Error; err != nil {
		t.Fatalf("seed location: %v", err)
	}
	s.locID = loc.ID
	// 库位上有货，RecordPartIssue 才扣得动（T-37 起领用必须真扣库存；
	// 水位为 0 时 store 返回 mechops.stock_shortage，而不是写一条假事件）。
	lvl := &mechops.SpareStockLevel{
		PartID: s.partA, LocationID: loc.ID, Qty: 10, MinQty: 0, MaxQty: 100,
		KanbanState: mechops.KanbanStateFull,
	}
	if err := db.Create(lvl).Error; err != nil {
		t.Fatalf("seed stock level: %v", err)
	}
	s.orderS = s.seedOrder("WO-S01", "S01")
	s.orderT = s.seedOrder("WO-S02", "S02")
	s.orderN = s.seedOrder("WO-NONE", "")
	return s
}

func (s *stack) seedPart(code, name, unit string) uint64 {
	s.t.Helper()
	p := &mechops.SparePart{PartCode: code, Name: name, Unit: unit}
	if err := s.db.Create(p).Error; err != nil {
		s.t.Fatalf("seed part %s: %v", code, err)
	}
	return p.ID
}

func (s *stack) seedOrder(no, section string) uint64 {
	s.t.Helper()
	o := &mechops.WorkOrder{
		OrderNo: no, Title: "t", PrimaryResourceID: 1, LevelCode: "P3",
		Status: mechops.OrderProcessing, SectionCode: section, Dom: "dom:1",
	}
	if err := s.db.Create(o).Error; err != nil {
		s.t.Fatalf("seed order %s: %v", no, err)
	}
	return o.ID
}

// issue 直接落一条 part_issued 事件（显式 created_at，用来控制月界）。
// 走的是真表真 SQL，与 RecordPartIssue 写出来的行同形。
func (s *stack) issue(orderID, partID uint64, qty int, payload string, at time.Time) {
	s.t.Helper()
	if payload == "" {
		payload = fmt.Sprintf(`{"spare_part_id":%d,"qty":%d}`, partID, qty)
	}
	ev := &mechops.WorkOrderEvent{
		OrderID: orderID, EventType: mechops.WOEventPartIssued,
		FromStatus: mechops.OrderProcessing, ToStatus: mechops.OrderProcessing,
		Source: mechops.EventSourceAPI, PayloadJSON: payload, CreatedAt: at.UTC(),
	}
	if err := s.db.Create(ev).Error; err != nil {
		s.t.Fatalf("seed part_issued event: %v", err)
	}
}

func (s *stack) compute(period string) biz.ConsumptionComputeResult {
	s.t.Helper()
	res, err := s.domain.ComputeMonthlyConsumption(context.Background(), period)
	if err != nil {
		s.t.Fatalf("compute %q: %v", period, err)
	}
	return res
}

func (s *stack) report() *biz.SpareConsumptionReport {
	s.t.Helper()
	r, err := s.domain.SpareConsumptionReport(context.Background(), biz.Scope{IsSuperuser: true}, biz.SpareConsumptionQuery{})
	if err != nil {
		s.t.Fatalf("report: %v", err)
	}
	return r
}

// forecastRow reads one fact row straight out of the table (not through the
// repo projection), so a store-layer projection bug cannot hide it.
func (s *stack) forecastRow(partID uint64, section, month string) *mechops.SpareForecast {
	s.t.Helper()
	var rows []*mechops.SpareForecast
	if err := s.db.Where(
		"spare_part_id = ? AND section_code = ? AND period_month = ? AND delete_marker = 0",
		partID, section, month,
	).Find(&rows).Error; err != nil {
		s.t.Fatalf("read forecast row: %v", err)
	}
	if len(rows) == 0 {
		return nil
	}
	if len(rows) > 1 {
		s.t.Fatalf("同键出现 %d 行（唯一索引失效）：part=%d section=%q month=%s",
			len(rows), partID, section, month)
	}
	return rows[0]
}

func (s *stack) forecastCount() int64 {
	s.t.Helper()
	var n int64
	if err := s.db.Model(&mechops.SpareForecast{}).Where("delete_marker = 0").Count(&n).Error; err != nil {
		s.t.Fatalf("count forecasts: %v", err)
	}
	return n
}

func month(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }

// ---------------------------------------------------------------------------
// 验收 ①：按 (备件, 中心, 月) 汇总 actual_qty
// ---------------------------------------------------------------------------

func TestVerifyAggregationSumsPerPartSectionMonth(t *testing.T) {
	s := newStack(t)
	nov := month(2026, 11)

	// 同一 (A, S01) 三条 → 相加。
	s.issue(s.orderS, s.partA, 2, "", nov.Add(time.Hour))
	s.issue(s.orderS, s.partA, 3, "", nov.Add(2*time.Hour))
	s.issue(s.orderS, s.partA, 4, "", nov.Add(3*time.Hour))
	// 同一备件另一个中心 → 必须单独成行，不能并进 S01。
	s.issue(s.orderT, s.partA, 7, "", nov.Add(4*time.Hour))
	// 工单没有中心 → 空串事实行（不是"全域"派生行）。
	s.issue(s.orderN, s.partB, 5, "", nov.Add(5*time.Hour))
	// 下个月的一条：不能漏进 11 月，也不能被 11 月的重跑抹掉。
	dec := month(2026, 12)
	s.issue(s.orderS, s.partA, 100, "", dec.Add(time.Hour))

	res := s.compute("2026-11")
	if res.EventsScanned != 5 || res.EventsSkipped != 0 {
		t.Fatalf("scanned/skipped = %d/%d, want 5/0（12 月那条不该进 11 月窗口）", res.EventsScanned, res.EventsSkipped)
	}
	if res.Keys != 3 || res.RowsUpserted != 3 {
		t.Fatalf("keys/rows = %d/%d, want 3/3", res.Keys, res.RowsUpserted)
	}
	for _, tc := range []struct {
		part    uint64
		section string
		want    int
		why     string
	}{
		{s.partA, "S01", 9, "同一 (备件,中心) 三条必须相加 2+3+4"},
		{s.partA, "S02", 7, "不同 section_code 必须分开成行，不能合并进 S01"},
		{s.partB, "", 5, "工单没有中心 → 空串事实行"},
	} {
		row := s.forecastRow(tc.part, tc.section, "2026-11")
		if row == nil {
			t.Fatalf("缺少行 (part=%d section=%q)：%s", tc.part, tc.section, tc.why)
		}
		if row.ActualQty != tc.want {
			t.Fatalf("actual_qty (part=%d section=%q) = %d, want %d —— %s",
				tc.part, tc.section, row.ActualQty, tc.want, tc.why)
		}
	}
	// 11 月汇总不能把 12 月的事件算进来。
	if got := s.forecastRow(s.partA, "S01", "2026-11").ActualQty; got == 109 {
		t.Fatalf("11 月的 actual_qty 把 12 月的事件也算进来了：%d", got)
	}
	// 跨月：12 月单独一行。
	s.compute("2026-12")
	if got := s.forecastRow(s.partA, "S01", "2026-12"); got == nil || got.ActualQty != 100 {
		t.Fatalf("12 月行 = %+v, want actual_qty=100", got)
	}
	if got := s.forecastRow(s.partA, "S01", "2026-11"); got == nil || got.ActualQty != 9 {
		t.Fatalf("12 月聚合把 11 月的行改掉了：%+v", got)
	}
}

// ---------------------------------------------------------------------------
// 验收 ②：半开区间 [from, to)
// ---------------------------------------------------------------------------

func TestVerifyMonthWindowIsHalfOpen(t *testing.T) {
	s := newStack(t)
	from := month(2026, 11)
	to := month(2026, 12)

	s.issue(s.orderS, s.partA, 1, "", from)                        // 左边界：计入
	s.issue(s.orderS, s.partA, 2, "", from.Add(time.Nanosecond))   // 刚过左边界：计入
	s.issue(s.orderS, s.partA, 4, "", to.Add(-time.Millisecond))   // 右边界前一毫秒：计入
	s.issue(s.orderS, s.partA, 99, "", to)                         // 右边界本身：不计入
	s.issue(s.orderS, s.partA, 88, "", from.Add(-time.Nanosecond)) // 上月最后一纳秒：不计入

	res := s.compute("2026-11")
	if res.EventsScanned != 3 {
		t.Fatalf("scanned = %d, want 3（只有 from <= t < to 的事件进窗口）", res.EventsScanned)
	}
	row := s.forecastRow(s.partA, "S01", "2026-11")
	if row == nil || row.ActualQty != 7 {
		t.Fatalf("actual_qty = %+v, want 7（1+2+4，右边界 99 与上月 88 都必须排除）", row)
	}
	// 右边界那条必须落到 12 月，否则它是被静默丢弃了。
	if res2 := s.compute("2026-12"); res2.EventsScanned != 1 {
		t.Fatalf("12 月 scanned = %d, want 1（to 边界的事件属于下一个月，不该丢）", res2.EventsScanned)
	}
}

// ---------------------------------------------------------------------------
// 验收 ③：同一 period 跑两次结果一致
// ---------------------------------------------------------------------------

func TestVerifyRerunIsIdempotentAndSurvivesOrderSoftDelete(t *testing.T) {
	s := newStack(t)
	nov := month(2026, 11)
	s.issue(s.orderS, s.partA, 2, "", nov.Add(time.Hour))
	s.issue(s.orderT, s.partA, 3, "", nov.Add(2*time.Hour))

	first := s.compute("2026-11")
	rowFirst := *s.forecastRow(s.partA, "S01", "2026-11")

	second := s.compute("2026-11")
	rowSecond := *s.forecastRow(s.partA, "S01", "2026-11")

	if first.EventsScanned != second.EventsScanned || first.RowsUpserted != second.RowsUpserted {
		t.Fatalf("两次运行的可观测结果不同：%+v vs %+v", first, second)
	}
	if n := s.forecastCount(); n != 2 {
		t.Fatalf("行数 = %d, want 2（同键重跑不新增行）", n)
	}
	if rowFirst.ActualQty != rowSecond.ActualQty {
		t.Fatalf("actual_qty 在两次运行之间变了：%d → %d", rowFirst.ActualQty, rowSecond.ActualQty)
	}
	if rowFirst.SamplesMonths != rowSecond.SamplesMonths {
		t.Fatalf("samples_months 被重跑累加了：%d → %d（读-改-写必须幂等）",
			rowFirst.SamplesMonths, rowSecond.SamplesMonths)
	}
	if rowSecond.SamplesMonths != 1 {
		t.Fatalf("samples_months = %d, want 1", rowSecond.SamplesMonths)
	}

	// 工单事后被软删：已发生的领用数字不得在下次重跑时变小。
	if err := s.db.Where("id = ?", s.orderS).Delete(&mechops.WorkOrder{}).Error; err != nil {
		t.Fatalf("soft delete order: %v", err)
	}
	s.compute("2026-11")
	rowAfter := s.forecastRow(s.partA, "S01", "2026-11")
	if rowAfter == nil || rowAfter.ActualQty != rowSecond.ActualQty {
		t.Fatalf("工单软删后数字变了：%+v（领用是已发生的事实，报表不该来回跳）", rowAfter)
	}
	if rowAfter.SamplesMonths != rowSecond.SamplesMonths {
		t.Fatalf("工单软删后 samples_months 变了：%d → %d",
			rowSecond.SamplesMonths, rowAfter.SamplesMonths)
	}
}

// ---------------------------------------------------------------------------
// 边界 A：samples_months 封顶 12
// ---------------------------------------------------------------------------

func TestVerifySamplesMonthsCapsAt12(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	_ = ctx
	start := month(2025, 11)

	for i := 0; i < 13; i++ {
		at := start.AddDate(0, i, 0)
		period := at.Format("2006-01")
		s.issue(s.orderS, s.partA, 1, "", at.Add(time.Hour))
		s.compute(period)

		row := s.forecastRow(s.partA, "S01", period)
		if row == nil {
			t.Fatalf("%s 没有生成行", period)
		}
		want := i + 1
		if want > biz.ForecastMonthWindow {
			want = biz.ForecastMonthWindow
		}
		if int(row.SamplesMonths) != want {
			t.Fatalf("%s（第 %d 个月）samples_months = %d, want %d", period, i+1, row.SamplesMonths, want)
		}
		if row.SamplesMonths > biz.ForecastMonthWindow {
			t.Fatalf("samples_months 涨到 %d，超过封顶 %d", row.SamplesMonths, biz.ForecastMonthWindow)
		}
	}
	// 封顶只影响 samples_months，不删历史行（二期回填要完整序列）。
	if n := s.forecastCount(); n != 13 {
		t.Fatalf("行数 = %d, want 13（滚动窗口不删历史事实行）", n)
	}
	last := s.forecastRow(s.partA, "S01", start.AddDate(0, 12, 0).Format("2006-01"))
	if last == nil || int(last.SamplesMonths) != biz.ForecastMonthWindow {
		t.Fatalf("第 13 个月 = %+v, want samples_months=12", last)
	}
}

// ---------------------------------------------------------------------------
// 边界 B：坏 payload 不中断整月
// ---------------------------------------------------------------------------

func TestVerifyBadPayloadIsSkippedWithoutAbortingMonth(t *testing.T) {
	s := newStack(t)
	nov := month(2026, 11)

	s.issue(s.orderS, s.partA, 0, `{"spare_part_id":`, nov.Add(time.Hour))             // 截断的 JSON
	s.issue(s.orderS, s.partA, 0, `{"spare_part_id":0,"qty":5}`, nov.Add(2*time.Hour)) // 缺备件
	s.issue(s.orderS, s.partA, 0, `{"spare_part_id":7,"qty":0}`, nov.Add(3*time.Hour)) // qty=0
	s.issue(s.orderS, s.partA, 0, `null`, nov.Add(4*time.Hour))                        // 字面 null
	s.issue(s.orderS, s.partA, 6, "", nov.Add(5*time.Hour))                            // 正常
	s.issue(s.orderT, s.partB, 4, "", nov.Add(6*time.Hour))                            // 正常（另一个中心的另一备件）

	res := s.compute("2026-11")
	if res.EventsScanned != 6 {
		t.Fatalf("scanned = %d, want 6（坏 payload 也要算进扫描数，否则「丢事件」看不出）", res.EventsScanned)
	}
	if res.EventsSkipped != 4 {
		t.Fatalf("skipped = %d, want 4", res.EventsSkipped)
	}
	if res.RowsUpserted != 2 {
		t.Fatalf("rows = %d, want 2（坏 payload 不能吃掉同月其它事件）", res.RowsUpserted)
	}
	if row := s.forecastRow(s.partA, "S01", "2026-11"); row == nil || row.ActualQty != 6 {
		t.Fatalf("正常事件必须仍然汇总：%+v", row)
	}
	if row := s.forecastRow(s.partB, "S02", "2026-11"); row == nil || row.ActualQty != 4 {
		t.Fatalf("同月另一个 key 的汇总被打断了：%+v", row)
	}
}

// ---------------------------------------------------------------------------
// 验收 ④：不产生预测值；且重跑不得覆盖预置的预测值
// ---------------------------------------------------------------------------

func TestVerifyNoPredictionValuesAreProduced(t *testing.T) {
	s := newStack(t)
	s.issue(s.orderS, s.partA, 3, "", month(2026, 11).Add(time.Hour))
	s.compute("2026-11")

	row := s.forecastRow(s.partA, "S01", "2026-11")
	if row == nil {
		t.Fatal("没有生成行")
	}
	if row.ForecastQty != nil {
		t.Fatalf("forecast_qty = %v, want NULL（FR-606 属二期）", *row.ForecastQty)
	}
	if row.Confidence != nil {
		t.Fatalf("confidence = %v, want NULL", *row.Confidence)
	}
	if row.Method != mechops.ForecastMethodNone {
		t.Fatalf("method = %q, want %q", row.Method, mechops.ForecastMethodNone)
	}
}

// TestVerifyRerunPreservesPredictedValues 是 DoUpdates 白名单的变异靶子。
//
// 预置一条"二期已回填"的行（forecast_qty=9 / method=ma3 / confidence=0.85），
// 再用本期的形状重跑同一个月的聚合：actual_qty 必须更新，三列预测值必须原样
// 保留。若有人把 forecast_qty（或 method/confidence）加进 AssignmentColumns，
// 这里会红 —— 生产上的表现是"预测永远算不出来"，而不是报错。
func TestVerifyRerunPreservesPredictedValues(t *testing.T) {
	s := newStack(t)
	nov := month(2026, 11)
	s.issue(s.orderS, s.partA, 3, "", nov.Add(time.Hour))
	s.compute("2026-11")

	// 模拟二期回填（直接写表，绕过本期代码路径）。
	if err := s.db.Exec(`UPDATE mechops_spare_forecasts
		SET forecast_qty = 9, confidence = 0.85, method = 'ma3'
		WHERE spare_part_id = ? AND section_code = 'S01' AND period_month = '2026-11'`,
		s.partA).Error; err != nil {
		t.Fatalf("seed prediction: %v", err)
	}

	// 第二次跑：本月多一条领用 → actual_qty 应变大。
	s.issue(s.orderS, s.partA, 4, "", nov.Add(2*time.Hour))
	s.compute("2026-11")

	row := s.forecastRow(s.partA, "S01", "2026-11")
	if row == nil {
		t.Fatal("重跑后行消失了")
	}
	if row.ActualQty != 7 {
		t.Fatalf("actual_qty = %d, want 7（本期该写的列必须更新）", row.ActualQty)
	}
	if row.ForecastQty == nil {
		t.Fatal("forecast_qty 被重跑抹回 NULL —— DoUpdates 白名单误含 forecast_qty")
	}
	if *row.ForecastQty != 9 {
		t.Fatalf("forecast_qty = %d, want 9", *row.ForecastQty)
	}
	if row.Method != "ma3" {
		t.Fatalf("method = %q, want ma3（重跑不得把二期回填的算法标记抹成 none）", row.Method)
	}
	if row.Confidence == nil || *row.Confidence != 0.85 {
		t.Fatalf("confidence = %v, want 0.85", row.Confidence)
	}
}

// ---------------------------------------------------------------------------
// 验收 ③（HTTP）：空表 200 + accumulating + 第 1/12 月
// ---------------------------------------------------------------------------

func TestVerifyEmptyTableReportIsHTTP200WithFirstMonth(t *testing.T) {
	s := newStack(t)

	// biz 层：空表不报错，状态是 accumulating，N = 1。
	report := s.report()
	if report.Rows == nil || len(report.Rows) != 0 {
		t.Fatalf("rows = %v, want []（空数组，不是 null、不是 nil）", report.Rows)
	}
	if report.Accumulation.State != biz.AccumulationStateAccumulating {
		t.Fatalf("state = %q, want accumulating", report.Accumulation.State)
	}
	if report.Accumulation.MonthsAccumulated != 0 {
		t.Fatalf("months_accumulated = %d, want 0", report.Accumulation.MonthsAccumulated)
	}
	if report.Accumulation.MonthsRequired != 12 {
		t.Fatalf("months_required = %d, want 12", report.Accumulation.MonthsRequired)
	}
	if n := uiMonth(report.Accumulation); n != 1 {
		t.Fatalf("UI 的「第 N/12 月」算出来是 %d, want 1", n)
	}
	if report.Totals.ActualQty != 0 || report.Totals.Parts != 0 || report.Totals.Sections != 0 {
		t.Fatalf("totals = %+v, want 全 0", report.Totals)
	}

	// HTTP 层：真路由 + 真 store 上的空表必须是 200。
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/mechops/spare-forecasts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /spare-forecasts 空表 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Accumulation biz.Accumulation       `json:"accumulation"`
		Rows         []biz.SpareForecastRow `json:"rows"`
		Totals       biz.ConsumptionTotals  `json:"totals"`
		Truncated    bool                   `json:"truncated"`
		Notes        []string               `json:"notes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if body.Rows == nil || len(body.Rows) != 0 {
		t.Fatalf("rows = %s, want []（不是 null，也不是 404/500）", rec.Body.String())
	}
	if body.Accumulation.State != biz.AccumulationStateAccumulating || body.Accumulation.MonthsAccumulated != 0 {
		t.Fatalf("accumulation = %+v, want accumulating/0", body.Accumulation)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	for _, banned := range []string{"items", "total"} {
		if _, ok := raw[banned]; ok {
			t.Fatalf("报表响应里出现了 %q（该用 accumulation/rows/totals）", banned)
		}
	}
	if _, ok := raw["rows"]; !ok {
		t.Fatalf("响应缺 rows 字段：%s", rec.Body.String())
	}
}

// uiMonth is the N of the UI's 「第 N/12 月」: N = min(months+1, 12).
func uiMonth(a biz.Accumulation) int {
	n := a.MonthsAccumulated + 1
	if n > a.MonthsRequired {
		n = a.MonthsRequired
	}
	return n
}

// ---------------------------------------------------------------------------
// 写入路径整链：RecordPartIssue → 真事件表 → 月度聚合 → 报表 → HTTP
// ---------------------------------------------------------------------------

func TestVerifyRecordPartIssueChainsIntoReport(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()

	locID := s.locID
	ev, err := s.domain.RecordPartIssue(ctx, biz.Scope{
		UserID: 4242, UserName: "qa@example.test", IsSuperuser: true,
	}, s.orderS, &biz.RecordPartIssueInput{
		SparePartID: s.partA, Qty: 2, LocationID: &locID, Note: "现场更换",
	})
	if err != nil {
		t.Fatalf("record part issue: %v", err)
	}
	if ev.EventType != mechops.WOEventPartIssued {
		t.Fatalf("event_type = %q, want %q", ev.EventType, mechops.WOEventPartIssued)
	}

	// 事件必须真的落进了表（不是只在内存里）。
	var stored int64
	if err := s.db.Model(&mechops.WorkOrderEvent{}).
		Where("event_type = ? AND order_id = ?", mechops.WOEventPartIssued, s.orderS).
		Count(&stored).Error; err != nil {
		t.Fatalf("count events: %v", err)
	}
	if stored != 1 {
		t.Fatalf("part_issued 事件行 = %d, want 1", stored)
	}

	// created_at 由写入侧填 → 落在当前月；用当前月跑聚合。
	period := time.Now().UTC().Format("2006-01")
	res := s.compute(period)
	if res.RowsUpserted != 1 {
		t.Fatalf("rows = %d, want 1（登记的事件必须被聚合扫到）", res.RowsUpserted)
	}
	row := s.forecastRow(s.partA, "S01", period)
	if row == nil || row.ActualQty != 2 {
		t.Fatalf("汇总行 = %+v, want actual_qty=2 section=S01", row)
	}

	// 报表（经 HTTP）带出备件展示列与合计。
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/v1/mechops/spare-forecasts?section_code=S01", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Accumulation biz.Accumulation       `json:"accumulation"`
		Rows         []biz.SpareForecastRow `json:"rows"`
		Totals       biz.ConsumptionTotals  `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Rows) != 1 {
		t.Fatalf("rows = %d, want 1（body=%s）", len(body.Rows), rec.Body.String())
	}
	if body.Rows[0].ActualQty != 2 || body.Rows[0].SectionCode != "S01" {
		t.Fatalf("报表行 = %+v, want actual_qty=2 section=S01", body.Rows[0])
	}
	if body.Rows[0].PartCode != "SP-0007" || body.Rows[0].PartName != "摄像机电源" {
		t.Fatalf("备件展示列没 JOIN 上：%+v", body.Rows[0])
	}
	if body.Rows[0].ForecastQty != nil || body.Rows[0].Confidence != nil {
		t.Fatalf("报表带出了预测值：%+v", body.Rows[0])
	}
	if body.Totals.ActualQty != 2 || body.Totals.Parts != 1 || body.Totals.Sections != 1 {
		t.Fatalf("totals = %+v, want actual=2 parts=1 sections=1", body.Totals)
	}
	if body.Accumulation.MonthsAccumulated != 1 {
		t.Fatalf("months_accumulated = %d, want 1", body.Accumulation.MonthsAccumulated)
	}
	if n := uiMonth(body.Accumulation); n != 2 {
		t.Fatalf("有 1 个月数据时 UI 应显示第 2/12 月，算出来是 %d", n)
	}
}

// ---------------------------------------------------------------------------
// 边角：LEFT JOIN 落空、游标翻页
// ---------------------------------------------------------------------------

// TestVerifyEventWithMissingOrderLandsInUnattributedRow：事件指向一张不存在的
// 工单（历史脏数据 / 工单被硬删）时，LEFT JOIN 会给出 NULL。
//
// 这条不是假想：扫描 NULL 到 string 会让整个月的聚合直接报错，而
// COALESCE 把"无法归属中心"表达成空串是唯一正确的形状（不是丢掉这笔领用，
// 也不是编一个中心码）。
func TestVerifyEventWithMissingOrderLandsInUnattributedRow(t *testing.T) {
	s := newStack(t)
	nov := month(2026, 11)
	s.issue(999999, s.partA, 5, "", nov.Add(time.Hour)) // 工单行不存在
	s.issue(s.orderS, s.partA, 1, "", nov.Add(2*time.Hour))

	res := s.compute("2026-11")
	if res.EventsScanned != 2 {
		t.Fatalf("scanned = %d, want 2（LEFT JOIN 落空不该让聚合报错或丢事件）", res.EventsScanned)
	}
	row := s.forecastRow(s.partA, "", "2026-11")
	if row == nil || row.ActualQty != 5 {
		t.Fatalf("空串中心行 = %+v, want actual_qty=5", row)
	}
	if got := s.forecastRow(s.partA, "S01", "2026-11"); got == nil || got.ActualQty != 1 {
		t.Fatalf("同月正常行被脏事件带坏：%+v", got)
	}
}

// TestVerifyCursorPagingCrossesPageBoundary：一次 > partIssuePageSize(500) 条时，
// 游标翻页必须无重无漏。漏一页 = 那个月的领用静默变小，且报表上看不出来。
func TestVerifyCursorPagingCrossesPageBoundary(t *testing.T) {
	s := newStack(t)
	nov := month(2026, 11)

	const n = 1203 // 500 + 500 + 203
	batch := make([]*mechops.WorkOrderEvent, 0, n)
	for i := 0; i < n; i++ {
		batch = append(batch, &mechops.WorkOrderEvent{
			OrderID: s.orderS, EventType: mechops.WOEventPartIssued,
			FromStatus: mechops.OrderProcessing, ToStatus: mechops.OrderProcessing,
			Source:      mechops.EventSourceAPI,
			PayloadJSON: `{"spare_part_id":` + fmt.Sprint(s.partA) + `,"qty":1}`,
			CreatedAt:   nov.Add(time.Duration(i) * time.Second),
		})
	}
	if err := s.db.CreateInBatches(batch, 200).Error; err != nil {
		t.Fatalf("seed %d events: %v", n, err)
	}

	res := s.compute("2026-11")
	if res.EventsScanned != n {
		t.Fatalf("scanned = %d, want %d（游标翻页漏页或多读）", res.EventsScanned, n)
	}
	row := s.forecastRow(s.partA, "S01", "2026-11")
	if row == nil || row.ActualQty != n {
		t.Fatalf("actual_qty = %+v, want %d", row, n)
	}
}

// TestVerifyBulkUpsertCrossesBatchAndChunkBoundaries：501 个不同的备件在同一个月
// 都有领用 —— 同时压到两条分块边界（partIDs IN (...) 的 500 分块、upsert 的
// 500 行批）。分块写错的表现是最后几个备件静默丢失，而不是报错。
func TestVerifyBulkUpsertCrossesBatchAndChunkBoundaries(t *testing.T) {
	s := newStack(t)
	nov := month(2026, 11)

	const extra = 501
	parts := make([]*mechops.SparePart, 0, extra)
	for i := 0; i < extra; i++ {
		parts = append(parts, &mechops.SparePart{
			PartCode: fmt.Sprintf("SP-BULK-%04d", i), Name: "批量件", Unit: "个",
		})
	}
	if err := s.db.CreateInBatches(parts, 200).Error; err != nil {
		t.Fatalf("seed parts: %v", err)
	}
	events := make([]*mechops.WorkOrderEvent, 0, extra)
	for i, p := range parts {
		events = append(events, &mechops.WorkOrderEvent{
			OrderID: s.orderS, EventType: mechops.WOEventPartIssued,
			FromStatus: mechops.OrderProcessing, ToStatus: mechops.OrderProcessing,
			Source:      mechops.EventSourceAPI,
			PayloadJSON: fmt.Sprintf(`{"spare_part_id":%d,"qty":1}`, p.ID),
			CreatedAt:   nov.Add(time.Duration(i) * time.Second),
		})
	}
	if err := s.db.CreateInBatches(events, 200).Error; err != nil {
		t.Fatalf("seed events: %v", err)
	}

	res := s.compute("2026-11")
	if res.EventsScanned != extra {
		t.Fatalf("scanned = %d, want %d", res.EventsScanned, extra)
	}
	if res.Keys != extra || res.RowsUpserted != extra {
		t.Fatalf("keys/rows = %d/%d, want %d/%d（分块写错会静默丢最后一批）",
			res.Keys, res.RowsUpserted, extra, extra)
	}
	var n int64
	if err := s.db.Model(&mechops.SpareForecast{}).
		Where("delete_marker = 0 AND section_code = 'S01'").Count(&n).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != extra {
		t.Fatalf("表里实际行数 = %d, want %d", n, extra)
	}
	// 抽查最后一块里的最后一条：分块只写第一批的典型症状就是它不见了。
	last := parts[len(parts)-1]
	if row := s.forecastRow(last.ID, "S01", "2026-11"); row == nil || row.ActualQty != 1 {
		t.Fatalf("批尾备件 %s 的行丢了：%+v", last.PartCode, row)
	}
}
