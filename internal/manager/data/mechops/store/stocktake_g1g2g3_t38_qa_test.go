package store

// ---------------------------------------------------------------------------
// T-38 终验：G-1（领用门禁收窄到本中心）/ G-2（提交对账的 CAS）/ G-3（门禁索引）
//
// 这三条都是**复验 Engineer 的修复**，所以每一条都写"能被旧实现证伪"的形状：
// 断言里必须有至少一项在修复前是假的。G-2 的两向成对（拒绝陈旧值 / 值未变必须
// 落账）就是为此 —— 单看"拒绝"那一向，把 CAS 写成 `WHERE 1=0` 也能绿。
//
// 依赖 stocktake_verify_test.go 的 stocktakeFixture 与 migrate_indexes_test.go 的
// indexColumns/indexTable（同包内复用）。
// ---------------------------------------------------------------------------

import (
	"errors"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedLocation 造一个库位并给它一条水位（同用例内多中心场景用）。
func seedLocation(t *testing.T, f *stocktakeFixture, code, section string, partID uint64, qty int) *mechops.StockLocation {
	t.Helper()
	loc := &mechops.StockLocation{
		LocationCode: code, LocationType: mechops.LocationTypeStation,
		SectionCode: section, Name: code, Enabled: true, Dom: p1TestDom,
	}
	if err := f.db.Create(loc).Error; err != nil {
		t.Fatalf("seed location %s: %v", code, err)
	}
	f.addLevel(t, partID, loc.ID, qty, 0, 50)
	return loc
}

// ---------------------------------------------------------------------------
// G-1：门禁的**存储侧**判据（三种场景 + 跨中心不被误标）
// ---------------------------------------------------------------------------

// TestQAGateSectionScoped 验 G-1 的三条判据，逐条对准一个会漏封/错封的方向：
//
//	① 局部单（范围只覆盖 S01）→ 封 S01 的领用
//	② 同一张单                 → **不**封 S90 的领用（不该拦隔壁中心）
//	③ 库位没有 section_code     → 退化成只看 scope_all（有全库单才封）
//
// 判据的输入是**本次领用涉及的中心集合**（biz 侧去重后传进来）。① 与 ② 用的是
// 同一个单、同一次查询，只有 sectionCodes 不同 —— 这样"封"与"不封"的差别只可能
// 来自 IN 过滤，不可能来自"恰好有张全库单"之类的别的条件。
func TestQAGateSectionScoped(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20) // 柜 在 S01
	s90 := seedLocation(t, f, "LOC-S90-01", "S90", f.part.ID, 4)

	local := f.create(t, f.柜.ID) // 范围只覆盖 S01 的一个柜
	if local.ScopeAll {
		t.Fatal("夹具错误：按库位建的单不该是 scope_all")
	}
	// 派生是收窄成立的前提：不派生的话 section_code 恒为 ""，IN 永远匹配不上。
	if local.SectionCode != "S01" {
		t.Fatalf("局部单派生的 section_code = %q, want S01", local.SectionCode)
	}

	// ① 本中心：封。
	ref, err := f.repo.HasOpenStocktake(f.ctx, []string{"S01"})
	if err != nil {
		t.Fatalf("HasOpenStocktake(S01): %v", err)
	}
	if ref == nil || ref.ID != local.ID {
		t.Fatalf("S01 的领用 = %+v, want 命中 #%d（旧实现只看 scope_all=1，这里是 nil）", ref, local.ID)
	}
	// ② 隔壁中心：不封。与 ① 同一条单、同一次查询，只有入参不同。
	ref, err = f.repo.HasOpenStocktake(f.ctx, []string{"S90"})
	if err != nil {
		t.Fatalf("HasOpenStocktake(S90): %v", err)
	}
	if ref != nil {
		t.Fatalf("S90 的领用 = %+v, want nil（不该拦隔壁中心的日常领件）", ref)
	}
	// 多中心一起问：任一命中即封（一张单能封住多个中心里的某一个）。
	if ref, _ := f.repo.HasOpenStocktake(f.ctx, []string{"S90", "S01"}); ref == nil {
		t.Fatal("同时涉及 S90 与 S01 的领用必须被封（其中 S01 有进行中的盘点）")
	}

	// ③ 没有中心上下文的库位：退化成只看 scope_all。
	if ref, err := f.repo.HasOpenStocktake(f.ctx, nil); err != nil || ref != nil {
		t.Fatalf("无中心上下文且无全库单 = %+v (err=%v), want nil"+
			"（退化方向是「封得少」；空中心库位本来就游离在中心账之外）", ref, err)
	}
	all, err := f.repo.CreateStocktakeTx(f.ctx, biz.CreateStocktakeWrite{
		TakeCode: "ST-QA-ALL", Scope: biz.StocktakeScope{All: true},
		ScopeJSON: `{"location_ids":[],"part_ids":[],"all":true}`, CreatedBy: 42,
	})
	if err != nil {
		t.Fatalf("create all-scope: %v", err)
	}
	// 全库单必须把"无中心"的领用也封住 —— 这是退化之后唯一还剩下的保护，
	// 也是基线切换窗口里唯一真正致命的情形。
	ref, err = f.repo.HasOpenStocktake(f.ctx, nil)
	if err != nil {
		t.Fatalf("HasOpenStocktake(nil): %v", err)
	}
	if ref == nil || ref.ID != all.ID {
		t.Fatalf("全库盘点下无中心上下文 = %+v, want 命中 #%d", ref, all.ID)
	}
	// S90 的领用也被全库单封住（scope_all 与 IN 是 OR，不是 AND）。
	if ref, _ := f.repo.HasOpenStocktake(f.ctx, []string{"S90"}); ref == nil || ref.ID != all.ID {
		t.Fatalf("全库盘点下 S90 = %+v, want 命中 #%d", ref, all.ID)
	}
	_ = s90
}

// TestQAGateSectionDerivationIsHonest 是 lead 点名的那条风险：建单时派生
// `section_code` 会不会把**跨中心**盘点误标成单中心？
//
// 派生规则是"只覆盖一个非空中心 → 用它；0 个或 ≥2 个 → 留空串"。误标（取其中
// 一个中心）的后果很具体：另一部分库位被藏在一个不存在的中心下，那部分库位的
// 领用**绕过门禁**，而账面上看不出这张单其实也盘了它们。所以必须验"留空"。
//
// 同时把"留空"的代价钉下来（G-1b，已知取舍，不是缺陷）：一张跨中心的单
// scope_all=false 且 section_code=” → 门禁匹配不到它 → 它冻结的账面在录入期间
// **不受领用保护**。这是"宁可诚实、不要假装"的取舍，登记在交付说明里。
func TestQAGateSectionDerivationIsHonest(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)                   // S01
	s90 := seedLocation(t, f, "LOC-S90-01", "S90", f.part.ID, 4) // S90
	orphan := seedLocation(t, f, "LOC-NOSEC", "", f.part.ID, 6)  // 未指派中心

	// ① 两个非空中心 → 留空（不误标成 S01 或 S90）。
	cross := f.create(t, f.柜.ID, s90.ID)
	if cross.SectionCode != "" {
		t.Fatalf("跨两个中心建的单 section_code = %q, want 空串（误标成单中心会让另一半库位"+
			"绕过门禁，而账面上看不出来）", cross.SectionCode)
	}
	// 代价（G-1b，已知取舍）：跨中心单不封任何中心。
	if ref, _ := f.repo.HasOpenStocktake(f.ctx, []string{"S01"}); ref != nil {
		t.Fatalf("跨中心单（scope_all=false / section_code 空）不该命中 IN 过滤，got %+v", ref)
	}

	// ② 一个中心 + 一个未指派中心的库位 → 也留空（保守：别假装它是单中心）。
	mixed := f.create(t, f.柜.ID, orphan.ID)
	if mixed.SectionCode != "" {
		t.Fatalf("混合范围（S01 + 未指派中心）section_code = %q, want 空串"+
			"（取 S01 会把那个未指派库位藏起来）", mixed.SectionCode)
	}

	// ③ 只有一个非空中心 → 用它（这是唯一会派生的情形）。
	single := f.create(t, s90.ID)
	if single.SectionCode != "S90" {
		t.Fatalf("只盘 S90 一个柜的单 section_code = %q, want S90", single.SectionCode)
	}

	// ④ 只有一个库位且它没有中心 → 留空，不写成 "" 以外的任何东西。
	orphanOnly := f.create(t, orphan.ID)
	if orphanOnly.SectionCode != "" {
		t.Fatalf("只盘未指派中心库位的单 section_code = %q, want 空串", orphanOnly.SectionCode)
	}

	// ⑤ 调用方显式给了中心 → 派生不参与（`if section == ""` 才派生）。
	//
	// 注意 Scope 的四段是**与**关系：显式中心同时参与行过滤，所以"显式 S07 +
	// S01 的库位"过滤出 0 行 → 400。这比"建单成功但一行都没有"好（那种单会让
	// 用户以为盘完了），但文案说的是「0 行」而不是「你给的中心和库位不一致」，
	// 差一句提示 —— 记在交付说明里，不是缺陷。
	explicit, err := f.repo.CreateStocktakeTx(f.ctx, biz.CreateStocktakeWrite{
		TakeCode:  "ST-QA-EXPLICIT",
		Scope:     biz.StocktakeScope{LocationIDs: []uint64{f.柜.ID}, SectionCode: "S01"},
		ScopeJSON: `{"location_ids":[],"part_ids":[],"all":false}`, CreatedBy: 42,
	})
	if err != nil {
		t.Fatalf("create explicit: %v", err)
	}
	if explicit.SectionCode != "S01" {
		t.Fatalf("显式传中心时 section_code = %q, want S01", explicit.SectionCode)
	}
	// 中心与库位对不上 → 范围过滤出 0 行 → 400（不会建出一张"什么都没盘"的单）。
	if _, err := f.repo.CreateStocktakeTx(f.ctx, biz.CreateStocktakeWrite{
		TakeCode:  "ST-QA-CONTRADICT",
		Scope:     biz.StocktakeScope{LocationIDs: []uint64{f.柜.ID}, SectionCode: "S07"},
		ScopeJSON: `{"location_ids":[],"part_ids":[],"all":false}`, CreatedBy: 42,
	}); err == nil {
		t.Fatal("显式中心与库位不一致时应报错（范围过滤出 0 行），不能建出空单")
	}
}

// ---------------------------------------------------------------------------
// G-2：提交对账的 CAS
// ---------------------------------------------------------------------------

// TestQACASRejectsStaleCurrentQty 是 G-2 的"拒绝"那一向。
//
// 并发窗口在单测里没法稳定复现（SQLite 单写者），所以直接白盒造出窗口内的状态：
// 对账时读到 5，真正落账时库里已经是 3。CAS 的语义就是"观测值变了就别写"，
// 这个输入是对那一时刻的**忠实建模**，不是抄近路。
//
// 断言里第一条（必须返回 *BookChangedError）是修复前为假的那一条：旧实现
// `SET qty = actual` 会直接覆盖成功、返回 nil。
func TestQACASRejectsStaleCurrentQty(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)
	item := f.itemByPart(t, detail.ID, f.part.ID)

	// 窗口内发生的真实变动：有人从柜里领走 2 个。
	if err := f.db.Model(&mechops.SpareStockLevel{}).Where("id = ?", level.ID).
		Update("qty", 3).Error; err != nil {
		t.Fatalf("模拟并发领用: %v", err)
	}

	stale := submitItemRow{
		ID: item.ID, PartID: f.part.ID, LocationID: f.柜.ID, LevelID: level.ID,
		BookQty: 5, CurrentQty: 5, // ← 对账那一刻的值
		PartCode: f.part.PartCode, LocationCode: f.柜.LocationCode,
	}
	header := mechops.Stocktake{ID: detail.ID, TakeCode: detail.TakeCode}
	werr := f.db.Transaction(func(tx *gorm.DB) error {
		return applyStocktakeLine(tx, header, stale, 7, 2, time.Now())
	})
	var changed *biz.BookChangedError
	if !errors.As(werr, &changed) {
		t.Fatalf("陈旧的 current_qty 落账返回 %v, want *BookChangedError"+
			"（旧实现会静默覆盖成 7，这里返回 nil —— 这条就是它失败的断言）", werr)
	}
	// 409 里报的当前值必须是**现在**的值（3），不是对账时的旧值（5）：
	// 用户据此重开，报旧值他会再对不上一次。
	if len(changed.Lines) != 1 || changed.Lines[0].CurrentQty != 3 || changed.Lines[0].BookQty != 5 {
		t.Fatalf("409 清单 = %+v, want 账面 5 / 当前 3", changed.Lines)
	}
	// 水位没有被覆盖（这一条在回滚下也成立，不作为唯一证据）。
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 3 {
		t.Fatalf("水位 qty = %d, want 3", got)
	}
	// 也不许留下流水：这次落账整单没生效。
	if got := f.count(t, "mechops_stock_movements"); got != 0 {
		t.Fatalf("CAS 落空却写了 %d 条流水", got)
	}
}

// TestQACASWritesWhenCurrentQtyMatches 是 G-2 的"落账"那一向，也是上一条的
// **防伪守卫**：把 CAS 写成 `WHERE 1=0` 时上一条照样绿，只有这一条会红。
//
// 两向必须成对存在，否则"CAS 生效"这件事没有任何证据。
func TestQACASWritesWhenCurrentQtyMatches(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)
	item := f.itemByPart(t, detail.ID, f.part.ID)

	fresh := submitItemRow{
		ID: item.ID, PartID: f.part.ID, LocationID: f.柜.ID, LevelID: level.ID,
		BookQty: 5, CurrentQty: 5, // 与库里一致
	}
	header := mechops.Stocktake{ID: detail.ID, TakeCode: detail.TakeCode}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		return applyStocktakeLine(tx, header, fresh, 2, -3, time.Now())
	}); err != nil {
		t.Fatalf("current_qty 未变时 CAS 必须成功，got %v", err)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 2 {
		t.Fatalf("水位 qty = %d, want 2（CAS 命中时必须真的落账）", got)
	}
	var mv mechops.StockMovement
	if err := f.db.Where("part_id = ? AND movement_type = ?", f.part.ID,
		mechops.MovementTypeStocktakeAdjust).First(&mv).Error; err != nil {
		t.Fatalf("CAS 命中时必须写一条盘点流水: %v", err)
	}
	if mv.DeltaQty != -3 || mv.QtyAfter != 2 || mv.SourceNo != detail.TakeCode {
		t.Fatalf("流水 = delta %d / qty_after %d / source %q, want -3 / 2 / %q",
			mv.DeltaQty, mv.QtyAfter, mv.SourceNo, detail.TakeCode)
	}
}

// ---------------------------------------------------------------------------
// G-3：门禁索引必须钉在真实 DDL 上，而且真的被查询计划用上
// ---------------------------------------------------------------------------

// TestQAIndexTakeOpenOnRealDDL 独立读 PRAGMA（不经 documentedIndexes 那份清单），
// 断言 idx_take_open 的**列序**就是 state → scope_all。
//
// 为什么列序不能反：state 是唯一的高选择性等值谓词（draft 的行只有个位数），
// scope_all 是布尔（选择性≈1）。反过来的话索引前缀会退化成"扫全部全库单"。
// 而列序这种东西，模型里的 priority 写反、或有人给某一列补了另一个索引，
// 都不会有任何症状 —— 只有把顺序钉在真实 DDL 上才发现。
func TestQAIndexTakeOpenOnRealDDL(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)

	cols, err := indexColumns(f.db, "idx_take_open")
	if err != nil {
		t.Fatalf("PRAGMA index_info(idx_take_open): %v", err)
	}
	if len(cols) == 0 {
		t.Fatal("idx_take_open 在真实 schema 里不存在（G-3 等于没做）")
	}
	if got := strings.Join(cols, ","); got != "state,scope_all" {
		t.Fatalf("idx_take_open 列序 = %v, want [state scope_all]（反了就是扫全部全库单）", cols)
	}
	table, err := indexTable(f.db, "idx_take_open")
	if err != nil {
		t.Fatalf("indexTable(idx_take_open): %v", err)
	}
	if table != "mechops_stocktakes" {
		t.Fatalf("idx_take_open 挂在 %q, want mechops_stocktakes", table)
	}

	// 更强的证据：门禁那条**真实谓词**的查询计划必须用它，而不是全表扫。
	// 索引存在但用不上，等于只满足了 checklist。
	var plan []struct {
		Detail string `gorm:"column:detail"`
	}
	if err := f.db.Raw(`EXPLAIN QUERY PLAN
		SELECT id FROM mechops_stocktakes
		WHERE state = 'draft' AND superseded_by IS NULL AND delete_marker = 0
		  AND (scope_all = 1 OR section_code IN ('S01'))`).Scan(&plan).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	if len(plan) == 0 {
		t.Fatal("查询计划为空")
	}
	var joined strings.Builder
	for _, p := range plan {
		joined.WriteString(p.Detail + " | ")
	}
	got := joined.String()
	if strings.Contains(got, "SCAN mechops_stocktakes") {
		t.Fatalf("门禁查询仍然全表扫（G-3 没有生效）：%s", got)
	}
	if !strings.Contains(got, "idx_take_open") {
		t.Fatalf("门禁查询的计划里没有 idx_take_open：%s", got)
	}
}
