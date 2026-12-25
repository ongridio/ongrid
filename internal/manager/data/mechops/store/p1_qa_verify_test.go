package store

// ---------------------------------------------------------------------------
// T-51 P1 独立验证（QA）—— 真 SQLite 上的中心维度
//
// 这份文件与工程师的 p1_centre_scope_test.go **不共享任何夹具**：自己的库
// （newIsolatedDB 每次调用一个新库）、自己的中心码（`dom:qa-*`）、自己的数据。
// 目的只有一个：把验收在**真 SQL** 上重判一遍，而不是复述对方的断言。
//
//	① `dom=''` 的未归属行对**任何人**不可见（含超管）
//	② 跨中心读 = 空集（total=0 / rows=0）
//	③ 派生维度（水位/流水/补货/盘点/差异台账/报表/备件主数据/巡检 run）
//	   真的跟着锚点走，而不是"随手加了个 WHERE"蒙对的
// ---------------------------------------------------------------------------

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

const (
	qaDomA = "dom:qa-a"
	qaDomB = "dom:qa-b"
	qaDomC = "dom:qa-c" // 一个数据都没有的中心：跨中心读数就是"空集"那条验收
)

// 三个 Scope：只授 A 的 S / 只授 C 的 S（跨中心）/ 非超管但零中心。
func qaScopeA() biz.Scope {
	return biz.Scope{UserID: 7001, Role: biz.RoleSection, Domains: []string{qaDomA}}
}

func qaScopeC() biz.Scope {
	return biz.Scope{UserID: 7002, Role: biz.RoleSection, Domains: []string{qaDomC}}
}

func qaSuper() biz.Scope { return biz.Scope{UserID: 1, IsSuperuser: true} }

func qaZeroScope() biz.Scope { return biz.Scope{UserID: 7003, Role: biz.RoleViewer} }

// qaCentreFixture 是"两个有数据的中心 + 一个没有数据的中心 + 一堆未归属行"。
type qaCentreFixture struct {
	db   *gorm.DB
	repo *Repo
	ctx  context.Context

	locA, locB, locNone   uint64
	partA, partB, partC   uint64
	planA, planB, planNil uint64
	takeA, takeB          uint64
	resA, resC            uint64
}

func qaSeed(t *testing.T) *qaCentreFixture {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	f := &qaCentreFixture{db: db, repo: New(db), ctx: context.Background()}

	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("seed %s: %v", what, err)
		}
	}

	mkLoc := func(code, section, dom string) uint64 {
		l := &mechops.StockLocation{
			LocationCode: code, LocationType: mechops.LocationTypeCenter,
			SectionCode: section, Name: code, Enabled: true, Dom: dom,
		}
		must("location "+code, db.Create(l).Error)
		return l.ID
	}
	// 路段码 SEC-QA-A 只被 A 中心的库位映射到（报表的派生中心靠它）。
	f.locA = mkLoc("QA-LOC-A", "SEC-QA-A", qaDomA)
	f.locB = mkLoc("QA-LOC-B", "SEC-QA-B", qaDomB)
	f.locNone = mkLoc("QA-LOC-NONE", "SEC-QA-N", "")

	mkPart := func(code string) uint64 {
		p := &mechops.SparePart{PartCode: code, Name: code, Unit: "个", Enabled: true}
		must("part "+code, db.Create(p).Error)
		return p.ID
	}
	f.partA = mkPart("QA-SP-A")
	f.partB = mkPart("QA-SP-B")
	f.partC = mkPart("QA-SP-C") // 一个水位都没有

	mkLevel := func(partID, locID uint64, qty int) {
		l := &mechops.SpareStockLevel{
			PartID: partID, LocationID: locID, Qty: qty,
			KanbanState: mechops.KanbanStateFull,
		}
		must("level", db.Create(l).Error)
	}
	mkLevel(f.partA, f.locA, 4)
	mkLevel(f.partB, f.locB, 6)
	mkLevel(f.partC, f.locNone, 2) // 只落在未归属库位上

	mkMove := func(partID, locID uint64) {
		m := &mechops.StockMovement{
			PartID: partID, LocationID: locID, DeltaQty: 1, QtyAfter: 1,
			MovementType: mechops.MovementTypeReplenishIn,
			SourceType:   mechops.MovementSourceReplenishment,
		}
		must("movement", db.Create(m).Error)
	}
	mkMove(f.partA, f.locA)
	mkMove(f.partB, f.locB)
	mkMove(f.partC, f.locNone)

	// 补货单：去向库位决定中心（来源库位是全域的集团库，不参与判定）。
	mkRepl := func(code string, partID, from, to uint64) {
		ok := mechops.ReplenishmentOpenKey
		r := &mechops.Replenishment{
			ReplCode: code, PartID: partID, FromLocationID: from, ToLocationID: to,
			RequestedQty: 3, State: mechops.ReplenishmentStateOpen,
			Source: mechops.ReplenishmentSourceManual, OpenKey: &ok,
		}
		must("replenishment "+code, db.Create(r).Error)
	}
	mkRepl("QA-RP-A", f.partA, f.locNone, f.locA) // 从集团库发到 A
	mkRepl("QA-RP-B", f.partB, f.locNone, f.locB) // 从集团库发到 B

	// 盘点单：中心从**明细行的库位**派生。
	mkTake := func(code string, locID, partID uint64) uint64 {
		tk := &mechops.Stocktake{
			TakeCode: code, ScopeJSON: `{"all":false}`, SectionCode: "SEC-QA-A",
			State: mechops.StocktakeStateDraft,
		}
		must("stocktake "+code, db.Create(tk).Error)
		it := &mechops.StocktakeItem{
			StocktakeID: tk.ID, PartID: partID, LocationID: locID,
			BookQty: 1, State: mechops.StocktakeItemUnentered,
		}
		must("stocktake item", db.Create(it).Error)
		return tk.ID
	}
	f.takeA = mkTake("QA-ST-A", f.locA, f.partA)
	f.takeB = mkTake("QA-ST-B", f.locB, f.partB)

	// 消耗报表事实行：只有 (备件, 路段, 月份)，中心靠库位表映射路段。
	mkForecast := func(partID uint64, section string) {
		fc := &mechops.SpareForecast{
			SparePartID: partID, SectionCode: section, PeriodMonth: "2026-11",
			ActualQty: 3, Method: mechops.ForecastMethodNone,
		}
		must("forecast", db.Create(fc).Error)
	}
	mkForecast(f.partA, "SEC-QA-A")
	mkForecast(f.partB, "SEC-QA-B")

	// 巡检计划 + run：run 没有 dom 列，经 plan_id 继承。
	mkPlan := func(code, dom string) uint64 {
		p := &mechops.InspectionPlan{
			PlanCode: code, Name: code, CronSpec: "0 9 * * *",
			ScopeJSON: `{"section_code":"SEC-QA-A"}`, CheckItemsJSON: `[]`,
			Enabled: true, Dom: dom,
		}
		must("plan "+code, db.Create(p).Error)
		run := &mechops.InspectionRun{
			RunCode: "QA-IR-" + code, PlanID: p.ID,
			Source: mechops.InspectionSourceManual, State: mechops.InspectionCompleted,
			DryRun: true, StartedAt: time.Now(), ResultsJSON: "[]", ReportMd: "# r",
		}
		must("run "+code, db.Create(run).Error)
		return p.ID
	}
	f.planA = mkPlan("QA-PL-A", qaDomA)
	f.planB = mkPlan("QA-PL-B", qaDomB)
	f.planNil = mkPlan("QA-PL-NONE", "")

	// 设备：一台在 C 中心（被现场用户 42 扫过），一台在 A 中心（没被扫过）。
	mkRes := func(code, dom, scannedBy string) uint64 {
		r := &mechops.Resource{
			ResourceCode: code, Name: code, ResourceType: "camera",
			SiteCode: "SITE-QA", SectionCode: "SEC-QA-A", Dom: dom,
			LastScannedBy: scannedBy,
		}
		must("resource "+code, db.Create(r).Error)
		return r.ID
	}
	f.resC = mkRes("QA-RES-C", qaDomC, "42")
	f.resA = mkRes("QA-RES-A", qaDomA, "99")

	return f
}

// ① dom='' 的未归属行对**任何人**不可见 —— 含超管（D-6）。
func TestQAP1UnassignedLocationInvisibleEvenToSuperuser(t *testing.T) {
	t.Parallel()
	f := qaSeed(t)

	for _, tc := range []struct {
		name string
		sc   biz.Scope
		want int64
	}{
		{"super", qaSuper(), 2},      // A + B
		{"section A", qaScopeA(), 1}, // 只有 A
		{"zero centre", qaZeroScope(), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := biz.StockLocationQueryFor(tc.sc, biz.StockLocationFilter{Page: qaPage()})
			locs, total, err := f.repo.ListLocations(f.ctx, q)
			if err != nil {
				t.Fatalf("ListLocations: %v", err)
			}
			if total != tc.want || int64(len(locs)) != tc.want {
				t.Fatalf("total=%d len=%d, want %d（LOC-NONE 的 dom='' 不该被任何人看见）",
					total, len(locs), tc.want)
			}
			for _, l := range locs {
				if l.Dom == "" {
					t.Fatalf("未归属库位 %s 漏出来了（sc=%s）", l.LocationCode, tc.name)
				}
			}
		})
	}
}

// ①-b 计划侧同一条口径：`dom=''` 的计划与它的 run 对超管也不可见。
func TestQAP1UnassignedPlanAndItsRunInvisibleEvenToSuperuser(t *testing.T) {
	t.Parallel()
	f := qaSeed(t)

	plans, err := f.repo.ListPlans(f.ctx, biz.InspectionPlanQueryFor(qaSuper(), biz.InspectionPlanFilter{}))
	if err != nil {
		t.Fatalf("ListPlans: %v", err)
	}
	if len(plans) != 2 {
		t.Fatalf("超管计划数 = %d, want 2（QA-PL-NONE 的 dom='' 不可见）", len(plans))
	}
	for _, p := range plans {
		if p.Dom == "" {
			t.Fatalf("未归属计划 %s 漏给了超管", p.PlanCode)
		}
	}

	runs, total, err := f.repo.ListRuns(f.ctx, biz.InspectionRunQueryFor(qaSuper(), biz.InspectionRunFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if total != 2 || len(runs) != 2 {
		t.Fatalf("超管 run 数 = %d（total=%d）, want 2（未归属计划的 run 经 plan_id 派生也是未归属）",
			len(runs), total)
	}
	for _, r := range runs {
		if r.PlanID == f.planNil {
			t.Fatalf("未归属计划 %d 的 run 漏给了超管", f.planNil)
		}
	}
}

// ② 跨中心读 = 空集（八条读面逐条，含派生的五条）。
func TestQAP1CrossCentreReadsAreEmptyAcrossEverySpareSurface(t *testing.T) {
	t.Parallel()
	f := qaSeed(t)

	sc := qaScopeC()
	checks := []struct {
		name string
		run  func() (int64, int64, error)
	}{
		{"locations", func() (int64, int64, error) {
			rows, total, err := f.repo.ListLocations(f.ctx, biz.StockLocationQueryFor(sc, biz.StockLocationFilter{Page: qaPage()}))
			return int64(len(rows)), total, err
		}},
		{"levels", func() (int64, int64, error) {
			rows, total, err := f.repo.ListLevels(f.ctx, biz.StockLevelQueryFor(sc, biz.StockLevelFilter{Page: qaPage()}))
			return int64(len(rows)), total, err
		}},
		{"movements", func() (int64, int64, error) {
			rows, total, err := f.repo.ListStockMovements(f.ctx, biz.MovementQueryFor(sc, biz.MovementFilter{Page: qaPage()}))
			return int64(len(rows)), total, err
		}},
		{"replenishments", func() (int64, int64, error) {
			rows, total, err := f.repo.ListReplenishments(f.ctx, biz.ReplenishmentQueryFor(sc, biz.ReplenishmentFilter{Page: qaPage()}))
			return int64(len(rows)), total, err
		}},
		{"stocktakes", func() (int64, int64, error) {
			rows, total, err := f.repo.ListStocktakes(f.ctx, biz.StocktakeQueryFor(sc, biz.StocktakeFilter{Page: qaPage()}))
			return int64(len(rows)), total, err
		}},
		{"stocktake items", func() (int64, int64, error) {
			rows, total, err := f.repo.ListStocktakeItems(f.ctx, biz.StocktakeItemQuery{
				Page: qaPage(), StocktakeID: f.takeA, Doms: qaDoms(sc),
			})
			return int64(len(rows)), total, err
		}},
		{"spare parts", func() (int64, int64, error) {
			rows, total, err := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(sc, biz.SparePartFilter{Page: qaPage()}))
			return int64(len(rows)), total, err
		}},
		{"forecast report", func() (int64, int64, error) {
			rows, total, err := f.repo.ListForecasts(f.ctx, biz.ForecastQuery{Doms: qaDoms(sc)})
			return int64(len(rows)), total, err
		}},
		{"inspection plans", func() (int64, int64, error) {
			rows, err := f.repo.ListPlans(f.ctx, biz.InspectionPlanQueryFor(sc, biz.InspectionPlanFilter{}))
			return int64(len(rows)), int64(len(rows)), err
		}},
		{"inspection runs", func() (int64, int64, error) {
			rows, total, err := f.repo.ListRuns(f.ctx, biz.InspectionRunQueryFor(sc, biz.InspectionRunFilter{Page: qaPage()}))
			return int64(len(rows)), total, err
		}},
	}
	for _, c := range checks {
		got, total, err := c.run()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != 0 || total != 0 {
			t.Fatalf("%s 跨中心返回 len=%d total=%d, want 空集", c.name, got, total)
		}
	}

	// 差异台账是同一批盘点单的另一种投影：也不能漏。
	sum, err := f.repo.StocktakeSummary(f.ctx, biz.StocktakeSummaryQueryFor(sc, biz.StocktakeSummaryFilter{}))
	if err != nil {
		t.Fatalf("StocktakeSummary: %v", err)
	}
	if len(sum) != 0 {
		t.Fatalf("差异台账跨中心返回 %d 行, want 0", len(sum))
	}
}

// qaDoms 把 Scope 换算成 dom 下推值（与 biz.domPushdown 同一条规则，但这里
// 自己抄一遍，避免"用例借用了被测函数"）。
// qaPage 是这组读调用统一用的分页参数。
//
// 必须显式给：store 的列表实现按 (page-1)*size / size 做 OFFSET+LIMIT，零值
// Page 会返回 0 行（total 仍然是对的）—— 只断言 total 就会漏掉这一类。
func qaPage() biz.Page { return biz.Page{Page: 1, PageSize: 50} }

func qaDoms(sc biz.Scope) []string {
	if sc.IsSuperuser || (len(sc.Domains) == 0 && sc.Role == "admin") {
		return nil
	}
	out := []string{}
	for _, d := range sc.Domains {
		if d != "" {
			out = append(out, d)
		}
	}
	return out
}

// ③ 只授 A 的 S 只见 A —— 逐条确认"少看到一个"不是因为全空（否则空集那条
// 验收会被"整条路径都没数据"蒙过去）。
func TestQAP1SectionASeesOnlyCentreA(t *testing.T) {
	t.Parallel()
	f := qaSeed(t)
	sc := qaScopeA()

	locs, _, err := f.repo.ListLocations(f.ctx, biz.StockLocationQueryFor(sc, biz.StockLocationFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("locations: %v", err)
	}
	if len(locs) != 1 || locs[0].LocationCode != "QA-LOC-A" {
		t.Fatalf("A 中心库位 = %v, want 只有 QA-LOC-A", qaLocCodes(locs))
	}

	levels, total, err := f.repo.ListLevels(f.ctx, biz.StockLevelQueryFor(sc, biz.StockLevelFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("levels: %v", err)
	}
	if total != 1 || len(levels) != 1 {
		t.Fatalf("A 中心水位 = %d（total=%d）, want 1", len(levels), total)
	}

	moves, total, err := f.repo.ListStockMovements(f.ctx, biz.MovementQueryFor(sc, biz.MovementFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("movements: %v", err)
	}
	if total != 1 || len(moves) != 1 {
		t.Fatalf("A 中心流水 = %d（total=%d）, want 1", len(moves), total)
	}

	repl, total, err := f.repo.ListReplenishments(f.ctx, biz.ReplenishmentQueryFor(sc, biz.ReplenishmentFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("replenishments: %v", err)
	}
	if total != 1 || len(repl) != 1 || repl[0].ReplCode != "QA-RP-A" {
		t.Fatalf("A 中心补货单 = %d 条（total=%d）, want 只有 QA-RP-A", len(repl), total)
	}

	takes, total, err := f.repo.ListStocktakes(f.ctx, biz.StocktakeQueryFor(sc, biz.StocktakeFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("stocktakes: %v", err)
	}
	if total != 1 || len(takes) != 1 || takes[0].TakeCode != "QA-ST-A" {
		t.Fatalf("A 中心盘点单 = %d 条（total=%d）, want 只有 QA-ST-A", len(takes), total)
	}

	parts, total, err := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(sc, biz.SparePartFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("spare parts: %v", err)
	}
	if total != 1 || len(parts) != 1 || parts[0].PartCode != "QA-SP-A" {
		t.Fatalf("A 中心备件目录 = %d 条（total=%d）, want 只有 QA-SP-A", len(parts), total)
	}

	rows, _, err := f.repo.ListForecasts(f.ctx, biz.ForecastQuery{Doms: qaDoms(sc)})
	if err != nil {
		t.Fatalf("forecasts: %v", err)
	}
	if len(rows) != 1 || rows[0].SectionCode != "SEC-QA-A" {
		t.Fatalf("A 中心报表 = %d 行, want 只有 SEC-QA-A", len(rows))
	}

	plans, err := f.repo.ListPlans(f.ctx, biz.InspectionPlanQueryFor(sc, biz.InspectionPlanFilter{}))
	if err != nil {
		t.Fatalf("plans: %v", err)
	}
	if len(plans) != 1 || plans[0].PlanCode != "QA-PL-A" {
		t.Fatalf("A 中心计划 = %d 条, want 只有 QA-PL-A", len(plans))
	}

	runs, total, err := f.repo.ListRuns(f.ctx, biz.InspectionRunQueryFor(sc, biz.InspectionRunFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	if total != 1 || len(runs) != 1 || runs[0].PlanID != f.planA {
		t.Fatalf("A 中心 run = %d 条（total=%d）, want 只有 QA-PL-A 的那条", len(runs), total)
	}
}

func qaLocCodes(locs []*mechops.StockLocation) []string {
	out := make([]string, 0, len(locs))
	for _, l := range locs {
		out = append(out, l.LocationCode+"("+l.Dom+")")
	}
	return out
}

// ③-b 备件主数据的派生口径：没有水位的备件对受限调用者不可见、对超管可见。
// （两种口径各判一次，否则"派生谓词写成了恒真/恒假"分辨不出来。）
func TestQAP1UnstockedSparePartIsSuperuserOnly(t *testing.T) {
	t.Parallel()
	f := qaSeed(t)

	super, total, err := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(qaSuper(), biz.SparePartFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("super parts: %v", err)
	}
	if total != 3 {
		t.Fatalf("超管备件目录 = %d 条, want 3（含一件水位都没有的 QA-SP-C）", total)
	}
	_ = super

	// SP-C 只有一个落在**未归属库位**上的水位 → 对受限调用者同样不可见。
	for _, sc := range []biz.Scope{qaScopeA(), qaScopeC()} {
		parts, _, err := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(sc, biz.SparePartFilter{Page: qaPage()}))
		if err != nil {
			t.Fatalf("parts: %v", err)
		}
		for _, p := range parts {
			if p.PartCode == "QA-SP-C" {
				t.Fatalf("未归属库位上的水位把 QA-SP-C 漏给了受限调用者 %v", sc.Domains)
			}
		}
	}
}

// ④ 巡检 run 经 plan_id 继承中心：计划被软删后 run 仍是已发生的事实，历史不该消失。
func TestQAP1RunInheritsPlanCentreAfterPlanSoftDelete(t *testing.T) {
	t.Parallel()
	f := qaSeed(t)

	if err := f.db.Where("id = ?", f.planA).Delete(&mechops.InspectionPlan{}).Error; err != nil {
		t.Fatalf("soft delete plan: %v", err)
	}

	runs, total, err := f.repo.ListRuns(f.ctx, biz.InspectionRunQueryFor(qaScopeA(), biz.InspectionRunFilter{Page: qaPage()}))
	if err != nil {
		t.Fatalf("runs after delete: %v", err)
	}
	if total != 1 || len(runs) != 1 {
		t.Fatalf("计划软删后 A 中心 run 数 = %d（total=%d）, want 1（run 是既已发生的事实）", len(runs), total)
	}

	// 但 B 中心的调用者仍然看不到它（继承的中心没有变成"不限"）。
	if _, totalB, err := f.repo.ListRuns(f.ctx, biz.InspectionRunQueryFor(qaScopeC(), biz.InspectionRunFilter{Page: qaPage()})); err != nil {
		t.Fatalf("runs C: %v", err)
	} else if totalB != 0 {
		t.Fatalf("计划软删后 C 中心看到了 %d 条 run, want 0", totalB)
	}
}

// ⑤ FieldVisibleResourceID 的三态：nil=不限中心 / 空切片=匹配不到 / 非空=只判这些中心。
func TestQAP1FieldVisibleResourceIDDomsTristate(t *testing.T) {
	t.Parallel()
	f := qaSeed(t)

	// resC 在 dom:qa-c，且 last_scanned_by = 42（"我在别的中心扫过它"）。
	cases := []struct {
		name string
		doms []string
		want bool
	}{
		{"nil（超管 / 不限中心）", nil, true},
		{"本中心", []string{qaDomC}, true},
		{"别的中心", []string{qaDomA}, false},
		{"空切片（无中心）", []string{}, false},
		{"多中心里含本中心", []string{qaDomA, qaDomC}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.repo.FieldVisibleResourceID(f.ctx, f.resC, "42", tc.doms)
			if err != nil {
				t.Fatalf("FieldVisibleResourceID: %v", err)
			}
			if got != tc.want {
				t.Fatalf("visible = %v, want %v（doms=%v）", got, tc.want, tc.doms)
			}
		})
	}

	// 反面：没扫过、也不是我名下工单的设备，任何 doms 都不可见。
	if got, err := f.repo.FieldVisibleResourceID(f.ctx, f.resA, "42", nil); err != nil {
		t.Fatalf("unscanned: %v", err)
	} else if got {
		t.Fatal("我没扫过的设备在 doms=nil 时也不可见")
	}
}

// ⑥ 两列的 gorm 契约：size 64 / not null / default '' / 索引名。
//
// 直接读 struct tag 而不是读 DDL：SQLite 会把 VARCHAR(64) 归一成 text，从
// ColumnTypes 反推不出 size —— 而"滚动发布的旧进程会省略这一列"恰恰依赖
// default ''，那一条只在 tag（MySQL 侧的建表来源）里写着。
func TestQAP1CentreColumnsDeclareRollingUpgradeShape(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		typ   reflect.Type
		field string
		want  []string
	}{
		{reflect.TypeOf(mechops.StockLocation{}), "Dom", []string{"column:dom", "size:64", "not null", "default:''", "index:idx_sl_dom"}},
		{reflect.TypeOf(mechops.InspectionPlan{}), "Dom", []string{"column:dom", "size:64", "not null", "default:''", "index:idx_insp_plan_dom"}},
	} {
		f, ok := tc.typ.FieldByName(tc.field)
		if !ok {
			t.Fatalf("%s 缺少 %s 字段（P1 的两条中心列必须存在）", tc.typ.Name(), tc.field)
		}
		tag := f.Tag.Get("gorm")
		for _, want := range tc.want {
			if !strings.Contains(tag, want) {
				t.Fatalf("%s.%s 的 gorm tag = %q，缺 %q", tc.typ.Name(), tc.field, tag, want)
			}
		}
	}
}

// ⑦ 表数门禁未被这次改动动过：加列不加表。
func TestQAP1TableCountStillFortyOne(t *testing.T) {
	t.Parallel()
	if mechopsTableCount != 45 {
		t.Fatalf("mechopsTableCount = %d, want 45（… FR-703 月度关账第 42、FR-905 归档第 43、FR-109 第 44/45）", mechopsTableCount)
	}
	if got := TableCount(); got != 45 {
		t.Fatalf("TableCount() = %d, want 45", got)
	}
	if got := len(allModels()); got != mechopsTableCount {
		t.Fatalf("len(allModels()) = %d, mechopsTableCount = %d", got, mechopsTableCount)
	}
}
