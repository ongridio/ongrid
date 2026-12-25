package store

// ---------------------------------------------------------------------------
// T-51 P1 的中心维度（备件线 / 巡检线）—— **真库**上的读过滤
//
// 为什么这些断言必须在 store 层：中心谓词是 SQL（`dom <> '' AND dom IN (?)`、
// 经 location_id / plan_id 派生的子查询）。biz 层的替身不实现过滤，在那边断言
// "跨中心是空集"永远是假绿。
//
// 五组断言，一组一条验收：
//
//	① `dom=''` 的未归属行对**任何人**不可见（含超管，D-6）
//	② 跨中心 → 200 空集（total=0），六条备件读路径逐条覆盖
//	③ 备件主数据的派生口径：它在我的中心里有水位行才可见
//	④ 盘点单/明细按"明细行所在库位的 dom"派生
//	⑤ 巡检计划/run 按 dom（run 经 plan_id 继承）
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// p1TestDom 是既有 store 用例的库位夹具用的中心（T-51 P1 起库位必有中心归属，
// `dom=''` 的未归属行对任何人不可见 —— D-6）。夹具只补这一个字段，断言不动。
const p1TestDom = "dom-a"

// p1ScopeA 是"只授 A 中心"的 S；p1Super 是超管。
func p1ScopeA() biz.Scope {
	return biz.Scope{UserID: 7, Role: biz.RoleSection, Domains: []string{"dom-a"}}
}

func p1Super() biz.Scope { return biz.Scope{UserID: 1, IsSuperuser: true} }

// p1Fixture 一次性把两个中心的数据铺进去（A / B / 未归属）。
type p1Fixture struct {
	repo *Repo
	ctx  context.Context

	locA, locB, locNone uint64
	partA, partB, partC uint64
	planA, planB, planN uint64
	model               *mechops.SparePart
}

func seedP1Fixture(t *testing.T) *p1Fixture {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	f := &p1Fixture{repo: repo, ctx: ctx}

	mkLoc := func(code, section, dom string) uint64 {
		l := &mechops.StockLocation{
			LocationCode: code, LocationType: mechops.LocationTypeCenter,
			SectionCode: section, Name: code, Enabled: true, Dom: dom,
		}
		if err := db.Create(l).Error; err != nil {
			t.Fatalf("seed location %s: %v", code, err)
		}
		return l.ID
	}
	// 路段码跟着中心走（路段 → 中心 的映射来源就是库位表，报表的派生中心
	// 口径靠它）：SEC-1 只属于 A 中心，SEC-2 只属于 B 中心。
	f.locA = mkLoc("LOC-A", "SEC-1", "dom-a")
	f.locB = mkLoc("LOC-B", "SEC-2", "dom-b")
	// 未归属库位（dom=''）：D-6 说它对**任何人**不可见（含超管）。
	locNone := &mechops.StockLocation{
		LocationCode: "LOC-NONE", LocationType: mechops.LocationTypeCenter,
		SectionCode: "SEC-9", Name: "LOC-NONE", Enabled: true, Dom: "",
	}
	if err := db.Create(locNone).Error; err != nil {
		t.Fatalf("seed unassigned location: %v", err)
	}
	f.locNone = locNone.ID

	mkPart := func(code string) uint64 {
		p := &mechops.SparePart{PartCode: code, Name: code, Unit: "个", Enabled: true}
		if err := db.Create(p).Error; err != nil {
			t.Fatalf("seed part %s: %v", code, err)
		}
		return p.ID
	}
	f.partA = mkPart("SP-A")
	f.partB = mkPart("SP-B")
	f.partC = mkPart("SP-C") // 一个水位都没有

	mkLevel := func(partID, locID uint64, qty int) {
		l := &mechops.SpareStockLevel{
			PartID: partID, LocationID: locID, Qty: qty, KanbanState: mechops.KanbanStateFull,
		}
		if err := db.Create(l).Error; err != nil {
			t.Fatalf("seed level: %v", err)
		}
	}
	// SP-A 只在 A 中心有货，SP-B 只在 B 中心有货，SP-C 没有货（派生口径下
	// 对受限调用者不可见）。
	mkLevel(f.partA, f.locA, 4)
	mkLevel(f.partB, f.locB, 6)
	mkLevel(f.partC, f.locNone, 2) // 只落在未归属库位上

	mkMove := func(partID, locID uint64) {
		m := &mechops.StockMovement{
			PartID: partID, LocationID: locID, DeltaQty: 1, QtyAfter: 1,
			MovementType: mechops.MovementTypeReplenishIn, SourceType: mechops.MovementSourceReplenishment,
		}
		if err := db.Create(m).Error; err != nil {
			t.Fatalf("seed movement: %v", err)
		}
	}
	mkMove(f.partA, f.locA)
	mkMove(f.partB, f.locB)
	mkMove(f.partC, f.locNone)

	openKey := mechops.ReplenishmentOpenKey
	mkRepl := func(code string, partID, from, to uint64) {
		ok := openKey
		r := &mechops.Replenishment{
			ReplCode: code, PartID: partID, FromLocationID: from, ToLocationID: to,
			RequestedQty: 3, State: mechops.ReplenishmentStateOpen,
			Source: mechops.ReplenishmentSourceManual, OpenKey: &ok,
		}
		if err := db.Create(r).Error; err != nil {
			t.Fatalf("seed replenishment %s: %v", code, err)
		}
	}
	mkRepl("RP-A", f.partA, f.locA, f.locA)
	mkRepl("RP-B", f.partB, f.locB, f.locB)

	mkTake := func(code string, locID uint64, partID uint64) {
		tk := &mechops.Stocktake{
			TakeCode: code, ScopeJSON: `{"all":false}`, SectionCode: "SEC-1",
			State: mechops.StocktakeStateDraft,
		}
		if err := db.Create(tk).Error; err != nil {
			t.Fatalf("seed stocktake %s: %v", code, err)
		}
		it := &mechops.StocktakeItem{
			StocktakeID: tk.ID, PartID: partID, LocationID: locID,
			BookQty: 1, State: mechops.StocktakeItemUnentered,
		}
		if err := db.Create(it).Error; err != nil {
			t.Fatalf("seed stocktake item: %v", err)
		}
	}
	mkTake("ST-A", f.locA, f.partA)
	mkTake("ST-B", f.locB, f.partB)

	mkForecast := func(partID uint64, section string) {
		fc := &mechops.SpareForecast{
			SparePartID: partID, SectionCode: section, PeriodMonth: "2026-11",
			ActualQty: 3, Method: mechops.ForecastMethodNone,
		}
		if err := db.Create(fc).Error; err != nil {
			t.Fatalf("seed forecast: %v", err)
		}
	}
	// 路段码 SEC-A / SEC-B 各自只被一个中心的库位映射到（库位表是映射来源）。
	mkForecast(f.partA, "SEC-1")
	mkForecast(f.partB, "SEC-2")

	mkPlan := func(code, dom string) uint64 {
		p := &mechops.InspectionPlan{
			PlanCode: code, Name: code, CronSpec: "0 9 * * *",
			ScopeJSON: `{"section_code":"SEC-1"}`, CheckItemsJSON: `[]`,
			Enabled: true, Dom: dom,
		}
		if err := db.Create(p).Error; err != nil {
			t.Fatalf("seed plan %s: %v", code, err)
		}
		run := &mechops.InspectionRun{
			RunCode: "IR-" + code, PlanID: p.ID, Source: mechops.InspectionSourceManual,
			State: mechops.InspectionCompleted, DryRun: true, StartedAt: time.Now(),
			ResultsJSON: "[]", ReportMd: "# report",
		}
		if err := db.Create(run).Error; err != nil {
			t.Fatalf("seed run %s: %v", code, err)
		}
		return p.ID
	}
	f.planA = mkPlan("PL-A", "dom-a")
	f.planB = mkPlan("PL-B", "dom-b")
	f.planN = mkPlan("PL-NONE", "")
	return f
}

// ① 未归属（dom=''）对任何人不可见 —— 含超管。
func TestP1UnassignedLocationInvisibleToEveryone(t *testing.T) {
	t.Parallel()
	f := seedP1Fixture(t)
	for _, tc := range []struct {
		name string
		sc   biz.Scope
	}{
		{"超管", p1Super()},
		{"A 中心 S", p1ScopeA()},
		{"零中心非超管", biz.Scope{UserID: 9, Role: biz.RoleViewer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, total, err := f.repo.ListLocations(f.ctx, biz.StockLocationQueryFor(tc.sc, biz.StockLocationFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
			if err != nil {
				t.Fatalf("ListLocations: %v", err)
			}
			for _, l := range rows {
				if l.ID == f.locNone {
					t.Fatalf("dom='' 的未归属库位出现在 %s 的列表里（D-6：对任何人不可见）", tc.name)
				}
				if l.Dom == "" {
					t.Fatalf("列表里出现了 dom='' 的行（%s）", l.LocationCode)
				}
			}
			if tc.sc.AllDomains() || len(tc.sc.Domains) == 1 {
				if total < 1 {
					t.Fatalf("%s 一条库位都看不到（total=%d）：过滤过狠，本用例的断言会空转", tc.name, total)
				}
			} else if total != 0 {
				t.Fatalf("零中心调用者看到 %d 条库位, want 0（fail-closed）", total)
			}
		})
	}
}

// ② 跨中心 → 200 空集：六条备件读路径逐条覆盖。
func TestP1SpareReadsAreCentreScoped(t *testing.T) {
	t.Parallel()
	f := seedP1Fixture(t)
	// 该调用者（viewer 角色、只授 dom-b）应当只看到 B 中心的数据。
	scB := biz.Scope{UserID: 8, Role: biz.RoleViewer, Domains: []string{"dom-b"}}
	// 该调用者只有 dom-c：一个只存在于授权集里、没有任何数据的中心。
	scC := biz.Scope{UserID: 9, Role: biz.RoleViewer, Domains: []string{"dom-c"}}

	check := func(t *testing.T, name string, got []string, total int64, want []string, wantTotal int64) {
		t.Helper()
		if total != wantTotal {
			t.Fatalf("%s total = %d, want %d（got=%v）", name, total, wantTotal, got)
		}
		if len(got) != len(want) {
			t.Fatalf("%s 行数 = %d, want %d（got=%v）", name, len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s = %v, want %v", name, got, want)
			}
		}
	}

	t.Run("库位", func(t *testing.T) {
		rows, total, err := f.repo.ListLocations(f.ctx, biz.StockLocationQueryFor(scB, biz.StockLocationFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
		if err != nil {
			t.Fatal(err)
		}
		codes := []string{}
		for _, r := range rows {
			codes = append(codes, r.LocationCode)
		}
		check(t, "ListLocations", codes, total, []string{"LOC-B"}, 1)

		rows, total, err = f.repo.ListLocations(f.ctx, biz.StockLocationQueryFor(scC, biz.StockLocationFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
		if err != nil {
			t.Fatal(err)
		}
		if total != 0 || len(rows) != 0 {
			t.Fatalf("跨中心库位列表 total=%d rows=%d, want 200 空集（total=0）", total, len(rows))
		}
	})

	t.Run("库存水位", func(t *testing.T) {
		rows, total, err := f.repo.ListLevels(f.ctx, biz.StockLevelQueryFor(scB, biz.StockLevelFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
		if err != nil {
			t.Fatal(err)
		}
		if total != 1 || len(rows) != 1 || rows[0].LocationID != f.locB {
			t.Fatalf("B 中心水位 = %d 行（total=%d）, want 只有 LOC-B 那一行", len(rows), total)
		}
	})

	t.Run("流水", func(t *testing.T) {
		rows, total, err := f.repo.ListStockMovements(f.ctx, biz.MovementQueryFor(scB, biz.MovementFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
		if err != nil {
			t.Fatal(err)
		}
		if total != 1 || len(rows) != 1 || rows[0].LocationID != f.locB {
			t.Fatalf("B 中心流水 = %d 行（total=%d）, want 只有 LOC-B 那一条", len(rows), total)
		}
	})

	t.Run("补货", func(t *testing.T) {
		rows, total, err := f.repo.ListReplenishments(f.ctx, biz.ReplenishmentQueryFor(scB, biz.ReplenishmentFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
		if err != nil {
			t.Fatal(err)
		}
		if total != 1 || len(rows) != 1 || rows[0].ReplCode != "RP-B" {
			t.Fatalf("B 中心补货 = %d 行（total=%d）, want 只有 RP-B", len(rows), total)
		}
	})

	t.Run("盘点", func(t *testing.T) {
		rows, total, err := f.repo.ListStocktakes(f.ctx, biz.StocktakeQueryFor(scB, biz.StocktakeFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
		if err != nil {
			t.Fatal(err)
		}
		if total != 1 || len(rows) != 1 || rows[0].TakeCode != "ST-B" {
			t.Fatalf("B 中心盘点单 = %d 行（total=%d）, want 只有 ST-B", len(rows), total)
		}
	})

	t.Run("备件主数据", func(t *testing.T) {
		rows, total, err := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(scB, biz.SparePartFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
		if err != nil {
			t.Fatal(err)
		}
		// 只有 SP-B 在 B 中心有水位行。SP-C 只在未归属库位上有货 → 谁都不给。
		if total != 1 || len(rows) != 1 || rows[0].ID != f.partB {
			t.Fatalf("B 中心备件目录 = %d 行（%v）, want 只有 SP-B", total, rows)
		}
	})

	t.Run("消耗报表", func(t *testing.T) {
		rows, total, err := f.repo.ListForecasts(f.ctx, biz.ForecastQuery{
			Doms: []string{"dom-b"}, Limit: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		// 库位表里 SEC-1 只挂在 A 中心的库位上，SEC-2 只挂在 B 中心。
		if total != 1 || len(rows) != 1 || rows[0].SectionCode != "SEC-2" {
			t.Fatalf("B 中心报表 = %d 行（total=%d；%v）, want 只有 SEC-2", len(rows), total, rows)
		}
	})
}

// ③ 备件主数据的派生口径：没有水位的件对受限调用者不可见，对超管仍可见。
func TestP1SparePartsUnstockedVisibleToSuperuserOnly(t *testing.T) {
	t.Parallel()
	f := seedP1Fixture(t)
	super, superTotal, err := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(p1Super(), biz.SparePartFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uint64]bool{}
	for _, p := range super {
		seen[p.ID] = true
	}
	if superTotal != 3 || !seen[f.partA] || !seen[f.partB] || !seen[f.partC] {
		t.Fatalf("超管备件目录 = %d 行（%v），want 三件全见（主数据是全局目录，超管不受派生中心限制）",
			superTotal, seen)
	}

	// A 中心的 S：只看得到 SP-A（唯一在 A 中心有水位行的件）。
	rows, total, err := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(p1ScopeA(), biz.SparePartFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(rows) != 1 || rows[0].ID != f.partA {
		t.Fatalf("A 中心备件目录 = %d 行, want 只有 SP-A（SP-C 只在未归属库位上有货）", total)
	}

	// 零中心的非超管：空集（fail-closed，不能因为 Doms 为空就退化成"不过滤"）。
	_, zeroTotal, err := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(
		biz.Scope{UserID: 3, Role: biz.RoleViewer}, biz.SparePartFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
	if err != nil {
		t.Fatal(err)
	}
	if zeroTotal != 0 {
		t.Fatalf("零中心调用者看到 %d 件备件, want 0", zeroTotal)
	}
}

// ④ 盘点单的中心按"明细行所在库位的 dom"派生：未归属库位上的单谁都不给。
func TestP1StocktakeCentreIsDerivedFromItsItems(t *testing.T) {
	t.Parallel()
	f := seedP1Fixture(t)

	rows, total, err := f.repo.ListStocktakes(f.ctx, biz.StocktakeQueryFor(p1ScopeA(), biz.StocktakeFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(rows) != 1 || rows[0].TakeCode != "ST-A" {
		t.Fatalf("A 中心盘点单 = %d 行（total=%d）, want 只有 ST-A", len(rows), total)
	}
}

// ⑤ 巡检计划 / run 的中心：run 经 plan_id 继承，未归属计划谁都不给。
func TestP1InspectionPlansAndRunsAreCentreScoped(t *testing.T) {
	t.Parallel()
	f := seedP1Fixture(t)

	plans, err := f.repo.ListPlans(f.ctx, biz.InspectionPlanQueryFor(p1ScopeA(), biz.InspectionPlanFilter{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || plans[0].ID != f.planA {
		t.Fatalf("A 中心计划列表 = %d 份, want 只有 PL-A（未归属的 PL-NONE 谁都不给）", len(plans))
	}

	runs, total, err := f.repo.ListRuns(f.ctx, biz.InspectionRunQueryFor(p1ScopeA(),
		biz.InspectionRunFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(runs) != 1 || runs[0].PlanID != f.planA {
		t.Fatalf("A 中心 run 列表 = %d 条（total=%d）, want 只有 PL-A 的那一条", len(runs), total)
	}

	// 超管：看得到有中心的全部（A + B），但**看不到未归属的 PL-NONE**（D-6）。
	all, err := f.repo.ListPlans(f.ctx, biz.InspectionPlanQueryFor(p1Super(), biz.InspectionPlanFilter{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("超管计划列表 = %d 份, want 2（PL-A + PL-B；PL-NONE 的 dom='' 对超管也不可见）", len(all))
	}
	for _, p := range all {
		if p.ID == f.planN {
			t.Fatal("超管看到了 dom='' 的未归属计划（D-6：对任何人不可见，含超管）")
		}
	}
	superRuns, superTotal, err := f.repo.ListRuns(f.ctx, biz.InspectionRunQueryFor(p1Super(),
		biz.InspectionRunFilter{Page: biz.Page{Page: 1, PageSize: 50}}))
	if err != nil {
		t.Fatal(err)
	}
	if superTotal != 2 || len(superRuns) != 2 {
		t.Fatalf("超管 run 列表 = %d 条（total=%d）, want 2（未归属计划的 run 同样不可见）", len(superRuns), superTotal)
	}
}

// ⑥ 零中心的非超管：所有 P1 读路径都匹配不到（fail-closed），不能退化成"不过滤"。
func TestP1ZeroCentreCallerSeesNothing(t *testing.T) {
	t.Parallel()
	f := seedP1Fixture(t)
	zero := biz.Scope{UserID: 5, Role: biz.RoleViewer}

	if _, total, _ := f.repo.ListLocations(f.ctx, biz.StockLocationQueryFor(zero, biz.StockLocationFilter{Page: biz.Page{Page: 1, PageSize: 50}})); total != 0 {
		t.Fatalf("零中心库位列表 total = %d, want 0", total)
	}
	if _, total, _ := f.repo.ListLevels(f.ctx, biz.StockLevelQueryFor(zero, biz.StockLevelFilter{Page: biz.Page{Page: 1, PageSize: 50}})); total != 0 {
		t.Fatalf("零中心水位 total = %d, want 0", total)
	}
	if _, total, _ := f.repo.ListStockMovements(f.ctx, biz.MovementQueryFor(zero, biz.MovementFilter{Page: biz.Page{Page: 1, PageSize: 50}})); total != 0 {
		t.Fatalf("零中心流水 total = %d, want 0", total)
	}
	if _, total, _ := f.repo.ListReplenishments(f.ctx, biz.ReplenishmentQueryFor(zero, biz.ReplenishmentFilter{Page: biz.Page{Page: 1, PageSize: 50}})); total != 0 {
		t.Fatalf("零中心补货 total = %d, want 0", total)
	}
	if _, total, _ := f.repo.ListStocktakes(f.ctx, biz.StocktakeQueryFor(zero, biz.StocktakeFilter{Page: biz.Page{Page: 1, PageSize: 50}})); total != 0 {
		t.Fatalf("零中心盘点 total = %d, want 0", total)
	}
	if _, total, _ := f.repo.ListParts(f.ctx, biz.SparePartQueryFor(zero, biz.SparePartFilter{Page: biz.Page{Page: 1, PageSize: 50}})); total != 0 {
		t.Fatalf("零中心备件 total = %d, want 0", total)
	}
	plans, _ := f.repo.ListPlans(f.ctx, biz.InspectionPlanQueryFor(zero, biz.InspectionPlanFilter{}))
	if len(plans) != 0 {
		t.Fatalf("零中心计划 = %d 份, want 0", len(plans))
	}
	if _, total, _ := f.repo.ListRuns(f.ctx, biz.InspectionRunQueryFor(zero,
		biz.InspectionRunFilter{Page: biz.Page{Page: 1, PageSize: 20}})); total != 0 {
		t.Fatalf("零中心 run = %d 条, want 0", total)
	}
	if rows, total, _ := f.repo.ListForecasts(f.ctx, biz.ForecastQuery{Doms: []string{}, Limit: 10}); total != 0 || len(rows) != 0 {
		t.Fatalf("零中心报表 = %d 行, want 0", total)
	}
}
