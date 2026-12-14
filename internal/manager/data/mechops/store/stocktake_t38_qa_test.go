package store

// ---------------------------------------------------------------------------
// T-38 / FR-505 存储层**独立复验**（QA 第二轮，只补既有用例没覆盖到的行为）
//
// 本文件不重写别人的断言，只对准五个"看起来绿、其实没验"的角落：
//
//	① **"未录入 ≠ 盘为 0"的真正风险在写路径，不在读路径**：一行先录了实盘数
//	   再被"未盘并排除"，若 actual_qty 不被清成 NULL，就会留下"已排除但还带着
//	   一个实盘数"的半状态。既有用例（TestRateIsReproducibleAndExcludesExcluded）
//	   排除的是一行**从未录过数**的明细 —— 那条路径永远不会产生半状态，所以它对
//	   这个缺陷是盲的。
//	② **盘盈行的 book_qty 取"当下真实账面"还是硬写 0**：这不是风格问题 ——
//	   硬写 0 会让"账上有 5、盘出 7"被错记成"盘盈 7"，并且提交时 book(0) 与
//	   current(5) 不等 → 一次**假 409**。既有用例只给"连水位行都没有"的件建过
//	   盘盈行，book 本来就是 0，两种写法都对，区分不出来。
//	③ **R-38-7 的"草稿阶段库存 0 变动"只被验了一半**：既有用例断言了 patch 不动
//	   库存，没有断言"建盘盈行"与"排除"也不动。
//	④ **reopen 的三态继承**：counted 继承实盘数、excluded 保持排除且不带数、
//	   unentered 保持未录。既有用例只验了 counted 那一支。
//	⑤ **水位行在盘点期间被删掉**：当前账面必须按 0 参与比对（判成账面已变），
//	   不能被当成"没有这一行、跳过"。
//
// 依赖 stocktake_verify_test.go 的 stocktakeFixture（同一包内复用）。
// ---------------------------------------------------------------------------

import (
	"errors"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// itemAt 按「备件 + 库位」取本单的那一行（一张单里同一 (件, 库位) 唯一）。
//
// 不用 itemByPart：本文件的场景里同一件会同时出现在两个库位上（盘盈行验的
// 正是"这件在另一个柜里有账、但不在本单范围里"）。
func unitItemAt(t *testing.T, f *stocktakeFixture, takeID, partID, locID uint64) biz.StocktakeItemRow {
	t.Helper()
	for _, row := range f.items(t, takeID) {
		if row.PartID == partID && row.LocationID == locID {
			return row
		}
	}
	t.Fatalf("盘点单 %d 里没有「件 %d + 库位 %d」的明细行", takeID, partID, locID)
	return biz.StocktakeItemRow{}
}

// TestQAExcludeClearsActualAndLeavesNoHalfState 是 R-38-2 / R-38-4 在**写路径**上的
// 那半条：排除必须把 actual_qty 清回 NULL，否则会出现"已排除但仍带实盘数"的半状态。
//
// 三个场景同一个库跑，因为它们指向同一条不变式（三态互斥且完备）的三条边：
//
//	P1  录 2（盘亏，带原因）→ 排除 → 库里必须 actual_qty IS NULL / diff_reason=''
//	P3  录 6（无差异）→ 排除 → 再录 6 → **能回到 counted**（半状态不是单向的）
//	P2  正常录 5（无差异）
//
// 然后提交，断言：分母 = 2（P2/P3，不含被排除的 P1）、相符率 100.0、
// P1 的库位数量一个都没动（排除 = 本单不管它）、整单一条流水都没有。
func TestQAExcludeClearsActualAndLeavesNoHalfState(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	// P2 / P3 是本用例的陪衬行；P1 用 fixture 自带的 part。
	p2 := f.seedPart(t, "SP-QA-02", 5, f.柜.ID)
	p3 := f.seedPart(t, "SP-QA-03", 6, f.柜.ID)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	// ---- P1：先录盘亏 + 原因，再排除。
	p1 := unitItemAt(t, f, detail.ID, f.part.ID, f.柜.ID)
	two := 2
	reason := mechops.DiffReasonIssueUnlogged
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: p1.ID, ActualQty: &two, DiffReason: &reason}},
	}); err != nil {
		t.Fatalf("录 P1: %v", err)
	}
	if _, err := f.repo.SetItemState(f.ctx, biz.ItemStateWrite{
		StocktakeID: detail.ID, ItemID: p1.ID, State: mechops.StocktakeItemExcluded,
	}); err != nil {
		t.Fatalf("排除 P1: %v", err)
	}
	// 直接查库：两列必须同时被清掉（只清 state 会留下"排除了但带着 2 个"）。
	var raw struct {
		ActualQty  *int
		State      string
		DiffReason string
	}
	if err := f.db.Raw(
		`SELECT actual_qty, state, diff_reason FROM mechops_stocktake_items WHERE id = ?`,
		p1.ID).Scan(&raw).Error; err != nil {
		t.Fatalf("读明细行: %v", err)
	}
	if raw.ActualQty != nil {
		t.Fatalf("排除之后 actual_qty = %d，want NULL（半状态：已排除却还带着实盘数，"+
			"会被下游当成一条差异事实）", *raw.ActualQty)
	}
	if raw.State != mechops.StocktakeItemExcluded {
		t.Fatalf("排除之后 state = %q, want excluded", raw.State)
	}
	if raw.DiffReason != "" {
		t.Fatalf("排除之后 diff_reason = %q，want 空（原因只解释差异）", raw.DiffReason)
	}
	// 读投影同样不能是半状态（DiffQty / Direction 只该在有实盘数时出现）。
	if row := unitItemAt(t, f, detail.ID, f.part.ID, f.柜.ID); row.ActualQty != nil ||
		row.DiffQty != nil || row.Direction != "" {
		t.Fatalf("排除行的读投影 = actual %v / diff %v / direction %q，want 三者皆空",
			row.ActualQty, row.DiffQty, row.Direction)
	}

	// ---- P3：录 → 排除 → 再录，必须能回到 counted（半状态可逆）。
	p3row := unitItemAt(t, f, detail.ID, p3.ID, f.柜.ID)
	six := 6
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: p3row.ID, ActualQty: &six}},
	}); err != nil {
		t.Fatalf("录 P3: %v", err)
	}
	if _, err := f.repo.SetItemState(f.ctx, biz.ItemStateWrite{
		StocktakeID: detail.ID, ItemID: p3row.ID, State: mechops.StocktakeItemExcluded,
	}); err != nil {
		t.Fatalf("排除 P3: %v", err)
	}
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: p3row.ID, ActualQty: &six}},
	}); err != nil {
		t.Fatalf("排除后再录 P3: %v", err)
	}
	if row := unitItemAt(t, f, detail.ID, p3.ID, f.柜.ID); row.State != mechops.StocktakeItemCounted ||
		row.ActualQty == nil || *row.ActualQty != 6 {
		t.Fatalf("排除后再录 = %+v, want state=counted / actual=6", row)
	}

	// ---- P2：正常录（无差异）。
	p2row := unitItemAt(t, f, detail.ID, p2.ID, f.柜.ID)
	five := 5
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: p2row.ID, ActualQty: &five}},
	}); err != nil {
		t.Fatalf("录 P2: %v", err)
	}

	// ---- 提交：分母只含 P2/P3。
	out, err := f.submit(t, detail.ID)
	if err != nil {
		t.Fatalf("提交: %v", err)
	}
	if out.CountedCount != 2 || out.ExcludedCount != 1 || out.UnenteredCount != 0 {
		t.Fatalf("提交后统计 = counted %d / excluded %d / unentered %d, want 2/1/0",
			out.CountedCount, out.ExcludedCount, out.UnenteredCount)
	}
	if out.Rate != 100.0 {
		t.Fatalf("相符率 = %v, want 100.0（2 无差异 / 2 提交行）", out.Rate)
	}
	if out.DiffLines != 0 {
		t.Fatalf("有差异行数 = %d, want 0（P1 被排除了，它的 2 不算差异）", out.DiffLines)
	}
	// 排除行不动库存：P1 仍是 5，不是 2。
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 5 {
		t.Fatalf("排除行对应的库位 qty = %d, want 5（排除 = 本单不管它）", got)
	}
	// 三条都是无差异/排除 → 一条流水都不该写。
	if got := f.count(t, "mechops_stock_movements"); got != 0 {
		t.Fatalf("三行全无差异（含一条排除）却写了 %d 条流水", got)
	}
}

// TestQAStocktakeSurplusLineTakesLiveBookQty 验盘盈行的 `book_qty` 口径（R-38-3）。
//
// 设计 §2.2 写的是"盘盈行的 book_qty=0"，实现改成了"取当下真实账面"。这个改动
// **更严格**，而且必须如此，否则：
//
//	① 差异会被放大：账上 5、盘出 7 是"盘盈 2"，硬写 0 就变成"盘盈 7"；
//	② 提交会被**假 409** 拦住：book(0) ≠ current(5) 会被判成"账面已变动"，
//	   而账面根本没动过 —— 用户会看到一个无法理解、也无法消除的冲突。
//
// 本用例把这两点都摆出来：柜上的件**不在本单范围**（只盘中心库），于是它可以
// 被当成"账面没有"来盘盈；但它其实有账（5 个）。硬写 0 的实现在这里会红两次。
func TestQAStocktakeSurplusLineTakesLiveBookQty(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	// 柜：5 个（不在本单范围）；中心库：1 个（在范围内，让建单有行）。
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.addLevel(t, f.part.ID, f.hub.ID, 1, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.hub.ID) // 只盘中心库

	if _, err := f.repo.CreateItem(f.ctx, biz.CreateItemWrite{
		StocktakeID: detail.ID, PartID: f.part.ID, LocationID: f.柜.ID,
		ActualQty: 7, Note: "柜上盘出 7 个，账上只有 5",
	}); err != nil {
		t.Fatalf("建盘盈行: %v", err)
	}
	surplus := unitItemAt(t, f, detail.ID, f.part.ID, f.柜.ID)
	if surplus.BookQty != 5 {
		t.Fatalf("盘盈行的 book_qty = %d, want 5（= 该库位当下的真实账面；"+
			"硬写 0 会把「盘盈 2」错记成「盘盈 7」，并让下面的提交变成假 409）",
			surplus.BookQty)
	}
	if surplus.DiffQty == nil || *surplus.DiffQty != 2 {
		t.Fatalf("盘盈行的 diff_qty = %v, want +2", surplus.DiffQty)
	}
	if surplus.Direction != mechops.DiffDirectionSurplus {
		t.Fatalf("盘盈行方向 = %q, want surplus", surplus.Direction)
	}

	// 把范围内那一行录成无差异，然后提交。
	hub := unitItemAt(t, f, detail.ID, f.part.ID, f.hub.ID)
	one := 1
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: hub.ID, ActualQty: &one}},
	}); err != nil {
		t.Fatalf("录中心库行: %v", err)
	}
	if _, err := f.submit(t, detail.ID); err != nil {
		t.Fatalf("提交: %v（book_qty 若被硬写成 0，这里会是假 409 mechops.stocktake_book_changed）", err)
	}

	// R-38-8 + Q-7：**盘盈行计入相符率分母**。本单 2 个提交行（1 无差异 + 1 盘盈），
	// 于是相符率 = 1/2 = 50.0；把盘盈行排除在分母外会得到 100.0 —— 而"账外货"
	// 正是盘点最该暴露的差异，排除它等于让考核看不见它。
	after := f.GetStocktake(t, detail.ID)
	if after.CountedCount != 2 {
		t.Fatalf("提交行数 = %d, want 2（含盘盈行，Q-7）", after.CountedCount)
	}
	if after.Rate != 50.0 {
		t.Fatalf("相符率 = %v, want 50.0（1 无差异 / 2 提交行，盘盈行进分母）", after.Rate)
	}
	if after.DiffLines != 1 {
		t.Fatalf("有差异行数 = %d, want 1（盘盈行本身就是一条差异事实）", after.DiffLines)
	}

	// 落到库位上的数量 = 实盘数，流水 delta = 实盘 − 真实账面（不是 − 0）。
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 7 {
		t.Fatalf("盘盈后柜上 qty = %d, want 7", got)
	}
	var mv mechops.StockMovement
	if err := f.db.Where("part_id = ? AND location_id = ? AND movement_type = ?",
		f.part.ID, f.柜.ID, mechops.MovementTypeStocktakeAdjust).First(&mv).Error; err != nil {
		t.Fatalf("盘盈行没有写流水: %v", err)
	}
	if mv.DeltaQty != 2 || mv.QtyAfter != 7 {
		t.Fatalf("盘盈流水 = delta %d / qty_after %d, want +2 / 7（delta 是实盘 − 账面）",
			mv.DeltaQty, mv.QtyAfter)
	}
	if mv.SourceNo != detail.TakeCode {
		t.Fatalf("盘盈流水的来源单号 = %q, want %q", mv.SourceNo, detail.TakeCode)
	}
}

// TestQADraftWritesNeverTouchStock 补齐 R-38-7 的另一半：**三个草稿动作**
// （批量录数 / 建盘盈行 / 排除）都必须把库存变动留到提交那一刻。
//
// 既有用例只断言了 PatchItems 不动库存。建盘盈行与排除也各有一次"顺手把数量
// 写进去"的机会（前者最像入库、后者最像零库存处理），而它们一旦写，R-38-7 的
// "提交前库存变动条数 = 0"就在生产上不再成立，且没有任何用例会红。
func TestQADraftWritesNeverTouchStock(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	other := f.seedPart(t, "SP-QA-09", 4, f.柜.ID)
	f.addLevel(t, f.part.ID, f.柜.ID, 6, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	// 一件账面完全没有的备件（盘盈入口）。
	surplus := &mechops.SparePart{PartCode: "SP-QA-10", Name: "退料回来的模块", Unit: "个", Enabled: true}
	if err := f.db.Create(surplus).Error; err != nil {
		t.Fatalf("seed surplus part: %v", err)
	}

	before := map[uint64]int{
		f.part.ID: f.level(t, f.part.ID, f.柜.ID).Qty,
		other.ID:  f.level(t, other.ID, f.柜.ID).Qty,
	}
	movesBefore := f.count(t, "mechops_stock_movements")

	// ① 批量录数（含一条盘亏）。
	row := f.itemByPart(t, detail.ID, f.part.ID)
	three := 3
	reason := mechops.DiffReasonDamaged
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &three, DiffReason: &reason}},
	}); err != nil {
		t.Fatalf("录数: %v", err)
	}
	// ② 建盘盈行。
	if _, err := f.repo.CreateItem(f.ctx, biz.CreateItemWrite{
		StocktakeID: detail.ID, PartID: surplus.ID, LocationID: f.柜.ID, ActualQty: 2,
	}); err != nil {
		t.Fatalf("建盘盈行: %v", err)
	}
	// ③ 排除。
	otherRow := f.itemByPart(t, detail.ID, other.ID)
	if _, err := f.repo.SetItemState(f.ctx, biz.ItemStateWrite{
		StocktakeID: detail.ID, ItemID: otherRow.ID, State: mechops.StocktakeItemExcluded,
	}); err != nil {
		t.Fatalf("排除: %v", err)
	}

	for partID, want := range before {
		if got := f.level(t, partID, f.柜.ID).Qty; got != want {
			t.Fatalf("草稿阶段改了库位库存：件 %d 的 qty = %d, want %d（R-38-7：提交前库存 0 变动）",
				partID, got, want)
		}
	}
	// 盘盈行连水位行都不该被建出来。
	var levels int64
	if err := f.db.Model(&mechops.SpareStockLevel{}).
		Where("part_id = ?", surplus.ID).Count(&levels).Error; err != nil {
		t.Fatalf("count levels: %v", err)
	}
	if levels != 0 {
		t.Fatalf("草稿阶段为盘盈行建了 %d 条水位记录（提交时才该建）", levels)
	}
	if got := f.count(t, "mechops_stock_movements"); got != movesBefore {
		t.Fatalf("草稿阶段写了 %d 条流水（want 0）", got-movesBefore)
	}
}

// TestQAReopenInheritsAllThreeStates 验 R-38-6 动作①的继承边界（设计 §5.2 的
// "reopen 必须保留已录 actual_qty"）。
//
// 只继承 counted 是不够的：重开的产物必须是**新账面上的同一张单**，于是
//
//	counted   → 实盘数 + 原因 + note 全部继承（用户半天录入的价值所在）
//	excluded  → 保持排除、且**不带实盘数**（那是人做的决定，重开不该翻回来）
//	unentered → 保持未录（没录过的东西没有可继承的；伪造一个 0 会凭空造盘亏）
//
// 最后一点最容易被"顺手补 0"：补了之后重开单能一路提交成功，而用户丢了 3 行
// 真实盘点，且没有任何报错。
func TestQAReopenInheritsAllThreeStates(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	excludedPart := f.seedPart(t, "SP-QA-12", 4, f.柜.ID)
	f.addLevel(t, f.part.ID, f.柜.ID, 10, 0, 30)
	f.syncStock(t, f.part.ID)

	// ---------- 甲：counted + excluded 两支（走真实 409 → reopen 路径）----------
	detail := f.create(t, f.柜.ID)

	// counted（盘亏 3，带原因与备注）。
	counted := f.itemByPart(t, detail.ID, f.part.ID)
	seven := 7
	reason := mechops.DiffReasonIssueUnlogged
	note := "夜班取走未登记"
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items: []biz.StocktakeItemPatch{{
			ItemID: counted.ID, ActualQty: &seven, DiffReason: &reason, Note: &note,
		}},
	}); err != nil {
		t.Fatalf("录 counted 行: %v", err)
	}
	// excluded（先录数再排除，顺带验排除清了数）。
	excludedRow := f.itemByPart(t, detail.ID, excludedPart.ID)
	four := 4
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: excludedRow.ID, ActualQty: &four}},
	}); err != nil {
		t.Fatalf("录 excluded 行: %v", err)
	}
	if _, err := f.repo.SetItemState(f.ctx, biz.ItemStateWrite{
		StocktakeID: detail.ID, ItemID: excludedRow.ID, State: mechops.StocktakeItemExcluded,
	}); err != nil {
		t.Fatalf("排除: %v", err)
	}

	// 账面变了（领走 3 个），提交 → 409。
	if _, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 3},
	)); err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := f.submit(t, detail.ID); !errors.Is(err, biz.ErrStocktakeBookChanged) {
		t.Fatalf("提交 → %v, want 账面已变（409）", err)
	}

	reopened, err := f.repo.ReopenStocktakeTx(f.ctx, biz.ReopenStocktakeWrite{
		StocktakeID: detail.ID, TakeCode: "ST-QA-REOPEN", CreatedBy: 42, Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	// counted 支：实盘数、原因、备注、状态全部继承；账面刷成当前值。
	got := f.itemByPart(t, reopened.ID, f.part.ID)
	if got.State != mechops.StocktakeItemCounted {
		t.Fatalf("重开后 counted 行 state = %q, want counted", got.State)
	}
	if got.BookQty != 7 {
		t.Fatalf("重开后 counted 行 book_qty = %d, want 7（= 当前账面）", got.BookQty)
	}
	if got.ActualQty == nil || *got.ActualQty != 7 {
		t.Fatalf("重开后 counted 行 actual_qty = %v, want 7（R-38-6 动作①的全部意义）", got.ActualQty)
	}
	if got.DiffReason != reason || got.Note != note {
		t.Fatalf("重开后 counted 行原因/备注 = %q/%q, want %q/%q（用户填的东西不能丢）",
			got.DiffReason, got.Note, reason, note)
	}

	// excluded 支：保持排除，且**不带实盘数**。
	gotExcluded := f.itemByPart(t, reopened.ID, excludedPart.ID)
	if gotExcluded.State != mechops.StocktakeItemExcluded {
		t.Fatalf("重开后 excluded 行 state = %q, want excluded（人做的决定不该被翻回来）", gotExcluded.State)
	}
	if gotExcluded.ActualQty != nil {
		t.Fatalf("重开后 excluded 行 actual_qty = %v, want NULL", gotExcluded.ActualQty)
	}
	if reopened.CountedCount != 1 || reopened.ExcludedCount != 1 || reopened.UnenteredCount != 0 {
		t.Fatalf("重开单统计 = counted %d / excluded %d / unentered %d, want 1/1/0",
			reopened.CountedCount, reopened.ExcludedCount, reopened.UnenteredCount)
	}
	// 动作①的终点：重开单可以直接提交（账面已刷新、实盘数还在）。
	if _, err := f.submit(t, reopened.ID); err != nil {
		t.Fatalf("重开单提交 → %v, want ok（重开的意义就是让这张单能提交）", err)
	}

	// ---------- 乙：unentered 支（在另一张单上验，否则提交会先被 400 拦住）----------
	柜B := &mechops.StockLocation{
		LocationCode: "LOC-S01-02", LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "S01-02 站级柜", Enabled: true, Dom: p1TestDom,
	}
	if err := f.db.Create(柜B).Error; err != nil {
		t.Fatalf("seed location: %v", err)
	}
	unenteredPart := f.seedPart(t, "SP-QA-13", 9, 柜B.ID)
	second := f.create(t, 柜B.ID)
	if row := f.itemByPart(t, second.ID, unenteredPart.ID); row.State != mechops.StocktakeItemUnentered {
		t.Fatalf("夹具错误：新单的行应为 unentered，got %q", row.State)
	}

	reopened2, err := f.repo.ReopenStocktakeTx(f.ctx, biz.ReopenStocktakeWrite{
		StocktakeID: second.ID, TakeCode: "ST-QA-REOPEN-2", CreatedBy: 42, Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	gotUnentered := f.itemByPart(t, reopened2.ID, unenteredPart.ID)
	if gotUnentered.State != mechops.StocktakeItemUnentered || gotUnentered.ActualQty != nil {
		t.Fatalf("重开后 unentered 行 = state %q / actual %v, want state=unentered / actual=NULL"+
			"（顺手补个 0 会让用户丢了这行真实盘点，却一路提交成功、没有报错）",
			gotUnentered.State, gotUnentered.ActualQty)
	}
	if reopened2.UnenteredCount != 1 {
		t.Fatalf("重开单 unentered_count = %d, want 1（缓存要跟着明细重算）", reopened2.UnenteredCount)
	}
	// 正因为没有被伪造，重开单此时仍不能被提交。
	if _, err := f.submit(t, reopened2.ID); !errors.Is(err, biz.ErrStocktakeUnentered) {
		t.Fatalf("重开单仍有未盘行 → %v, want 未盘 400（伪造 0 的实现这里会提交成功）", err)
	}
}

// TestQABookChangedWhenLevelRowVanished 验一条只在真库上出现的边：
// 建单之后水位行被删掉（主数据整理/软删），当前账面必须按 **0** 参与比对。
//
// 若实现把"水位行不存在"当成"没有这一行、跳过"，那么一条冻结时 3 个、如今账上
// 一个都没有的明细会被静默放过，提交后单据显示"相符"，而账实差 3 个 —— 这正是
// 盘点最该抓的那种差异。
func TestQABookChangedWhenLevelRowVanished(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 3, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	row := f.itemByPart(t, detail.ID, f.part.ID)
	three := 3
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &three}},
	}); err != nil {
		t.Fatalf("录数: %v", err)
	}
	// 水位行被软删（不是本次盘点造成的）。
	if err := f.db.Model(&mechops.SpareStockLevel{}).Where("id = ?", level.ID).
		Update("delete_marker", 1).Error; err != nil {
		t.Fatalf("软删水位行: %v", err)
	}
	f.syncStock(t, f.part.ID)

	_, err := f.submit(t, detail.ID)
	var changed *biz.BookChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("水位行消失后提交 → %v, want *BookChangedError（当前账面按 0 参与比对）", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err 必须 Is(errs.ErrConflict), got %v", err)
	}
	if len(changed.Lines) != 1 || changed.Lines[0].BookQty != 3 || changed.Lines[0].CurrentQty != 0 {
		t.Fatalf("受影响行 = %+v, want 账面 3 / 当前 0", changed.Lines)
	}
	// 整单未生效：原单仍是草稿、水位没有被"补回来"。
	if got := f.GetStocktake(t, detail.ID); got.State != mechops.StocktakeStateDraft {
		t.Fatalf("409 之后单据 state = %q, want draft", got.State)
	}
	var levels int64
	if err := f.db.Model(&mechops.SpareStockLevel{}).
		Where("part_id = ? AND delete_marker = 0", f.part.ID).Count(&levels).Error; err != nil {
		t.Fatalf("count levels: %v", err)
	}
	if levels != 0 {
		t.Fatalf("409 之后凭空建出了 %d 条水位记录（整单该一条都没生效）", levels)
	}
}

// ---------------------------------------------------------------------------
// 两个曾登记缺陷的**回归**用例（DEFECT-T38-01 / DEFECT-T38-02）
//
// 这两条断言的是 PRD 的正确行为，当初实现做不到、用 t.Skip 挂着；工程师修好之后
// 由 QA 终验摘掉 Skipf，**从此就是普通的回归用例**（它们验的是数据不变量，不是
// "曾经有个 bug"）。谁把它们删掉，就是允许"无差异行带原因"与"行数不刷新"回来。
// ---------------------------------------------------------------------------

// TestQANoDiffLineMustNotKeepReason（DEFECT-T38-02）：
// 一行先录"盘亏 3 + 原因 领用未登记"，用户发现数错了改成 5（= 账面），
// **原因必须被收回**，否则这一行成了"无差异但带着原因"。
//
// 违反 R-38-5「无差异行不允许填原因」，并且污染 R-38-9 的差异台账：
// 台账按原因过滤走 `EXISTS(... diff_reason = ?)`，这张 0 条盘亏的单会被算成
// "领用未登记"。
//
// 根因（已修）：biz 的 validateItemDiff 只看**本次入参**判"无差异不许填原因"，
// 判对了；但 store 的 PatchItems 只写 `patch.DiffReason != nil` 的列，于是库里
// 那条旧原因留了下来。修法是 biz 与 store 两处都按"合并后 diff==0 → 原因置空"
// 归一（biz 显式传空串，store 再用 CASE WHEN 兜住任何未来的新写路径）。
func TestQANoDiffLineMustNotKeepReason(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)
	row := f.itemByPart(t, detail.ID, f.part.ID)

	three := 3
	reason := mechops.DiffReasonIssueUnlogged
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &three, DiffReason: &reason}},
	}); err != nil {
		t.Fatalf("第一次录（盘亏 2 + 原因）: %v", err)
	}
	five := 5 // 数错了，其实是 5 = 账面
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &five}},
	}); err != nil {
		t.Fatalf("第二次录（改回账面数）: %v", err)
	}

	after := f.itemByPart(t, detail.ID, f.part.ID)
	if after.DiffReason != "" {
		t.Fatalf("无差异行（actual=%d book=%d）仍带着原因 %q —— R-38-5「无差异行不允许填原因」",
			*after.ActualQty, after.BookQty, after.DiffReason)
	}
	// 下游后果：台账按原因过滤不能命中一张零差异的单。
	if _, err := f.submit(t, detail.ID); err != nil {
		t.Fatalf("提交: %v", err)
	}
	rows, err := f.repo.StocktakeSummary(f.ctx, biz.StocktakeSummaryQuery{
		Reason: mechops.DiffReasonIssueUnlogged,
	})
	if err != nil {
		t.Fatalf("台账: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("差异台账把一张 0 条盘亏的单算进了「领用未登记」（命中 %d 张）", len(rows))
	}
}

// TestQALineCountFollowsNewLines（DEFECT-T38-01）：
// 建单时 `line_count` 落库，之后通过 `POST /items` 追加盘盈行时**必须一起刷新**，
// 否则单据（与审计 payload）里的"本单共 N 行"永远停在建单那一刻的行数。
//
// 影响面只在展示与事后追溯（相符率的分子分母都由 counted_count 现算，没有算错），
// 但它是 PRD §3.3 R-38-3 的可见后果：盘盈行加进去之后，用户看到的行数不变，
// 会以为"我加的那行没生效"。
//
// 根因（已修）：`refreshUnenteredCount` 只刷 unentered_count，现在改成
// `refreshHeaderCounts` 一条语句同时刷两列 —— 两列都是"明细的派生值"，
// 分开刷是漂移最常见的成因。
func TestQALineCountFollowsNewLines(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 2, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	surplus := &mechops.SparePart{PartCode: "SP-QA-20", Name: "盘盈件", Unit: "个", Enabled: true}
	if err := f.db.Create(surplus).Error; err != nil {
		t.Fatalf("seed part: %v", err)
	}
	out, err := f.repo.CreateItem(f.ctx, biz.CreateItemWrite{
		StocktakeID: detail.ID, PartID: surplus.ID, LocationID: f.柜.ID, ActualQty: 3,
		Note: "退料回来的模块", // 盘盈行的归因（ISSUE-T38-04 在 biz 判，这里只让夹具真实）
	})
	if err != nil {
		t.Fatalf("建盘盈行: %v", err)
	}
	rows := f.items(t, detail.ID)
	if out.LineCount != len(rows) {
		t.Fatalf("line_count = %d，而实际明细 %d 行（追加盘盈行之后没有刷新）",
			out.LineCount, len(rows))
	}
}

// ---------------------------------------------------------------------------
// ISSUE-T38-04 的**基线路径**：整批盘盈行只带一句 note，走完全流程
// ---------------------------------------------------------------------------

// TestQABaselineSurplusLinesCarryNoteOnly 验 PRD §4.3 第 3 步那条真实用法：
// 首次基线盘点会一次加几百行盘盈，答案是**同一句 note**「系统上线基线
// （YYYY-MM-DD）」，而不是逐行从 6 类原因里挑一个。
//
// 这条路径必须端到端通：建单 → 加盘盈行（note 有、reason 空）→ 提交 → 落水位 +
// 写流水 + 台账把盘盈计数算对。任何一环把它当成"缺原因"拦下来，基线就做不完。
func TestQABaselineSurplusLinesCarryNoteOnly(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 1, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	// 范围内那一行录成无差异（基线盘点也会把有账的柜一起盘掉）。
	inScope := f.itemByPart(t, detail.ID, f.part.ID)
	one := 1
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: inScope.ID, ActualQty: &one}},
	}); err != nil {
		t.Fatalf("录范围内行: %v", err)
	}

	// 两行"账上没有、实物有"，只带同一句基线 note。
	const baselineNote = "系统上线基线（2026-07-01）"
	parts := []*mechops.SparePart{
		{PartCode: "SP-QA-30", Name: "基线件甲", Unit: "个", Enabled: true},
		{PartCode: "SP-QA-31", Name: "基线件乙", Unit: "个", Enabled: true},
	}
	qtys := []int{3, 2}
	for i, p := range parts {
		if err := f.db.Create(p).Error; err != nil {
			t.Fatalf("seed baseline part: %v", err)
		}
		if _, err := f.repo.CreateItem(f.ctx, biz.CreateItemWrite{
			StocktakeID: detail.ID, PartID: p.ID, LocationID: f.柜.ID,
			ActualQty: qtys[i], Note: baselineNote, // reason 故意留空
		}); err != nil {
			t.Fatalf("建基线盘盈行 %s: %v（基线盘点只带 note，不许被当成缺原因）", p.PartCode, err)
		}
	}

	out, err := f.submit(t, detail.ID)
	if err != nil {
		t.Fatalf("基线单提交: %v", err)
	}
	// 3 个提交行（1 无差异 + 2 盘盈）→ 相符率 1/3 = 33.3。
	if out.CountedCount != 3 || out.Rate != 33.3 {
		t.Fatalf("基线单 = counted %d / rate %v, want 3 / 33.3（盘盈行进分母，Q-7）",
			out.CountedCount, out.Rate)
	}
	// 两行盘盈都真的落成水位与流水，且 note 留住了、reason 仍为空。
	for i, p := range parts {
		if got := f.level(t, p.ID, f.柜.ID).Qty; got != qtys[i] {
			t.Fatalf("%s 基线后 qty = %d, want %d", p.PartCode, got, qtys[i])
		}
		row := f.itemByPart(t, detail.ID, p.ID)
		if row.Note != baselineNote || row.DiffReason != "" {
			t.Fatalf("%s 的明细 = note %q / reason %q, want note=%q / reason 空"+
				"（基线不该被逼着编一个原因）", p.PartCode, row.Note, row.DiffReason, baselineNote)
		}
	}
	// 台账把两行盘盈算进盘盈侧（R-38-9 的"盘盈行数/数量"）。
	rows, err := f.repo.StocktakeSummary(f.ctx, biz.StocktakeSummaryQuery{})
	if err != nil {
		t.Fatalf("台账: %v", err)
	}
	if len(rows) != 1 || rows[0].SurplusLines != 2 || rows[0].SurplusQty != 5 {
		t.Fatalf("台账 = %+v, want 1 张单 / 2 行盘盈 / 5 个", rows)
	}
}
