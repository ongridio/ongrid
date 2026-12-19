package store

// ---------------------------------------------------------------------------
// T-38 / FR-505 存储层验收：冻结账面、未录≠0、盘盈行、整单 409、同事务生效、
// 相符率可复算、台账、已提交不可编辑、重开保留实盘数、领用门禁
//
// 为什么这些必须在真库上验：`book_qty` 的"冻结"只有跨两次写事务才看得出真假
// （读一次永远对）；"整单 409 时原单一个字段都没改"必须比事务前后两张表的行；
// "提交在同一事务里生效"要靠"半途失败则一条流水都不留"才证得出来。
//
// 测试成本：**每个用例只开一次库**（复用 newStockFixture 的建库 + 迁移），
// 同一用例内的多场景靠不同的备件/库位区分。store 包的 -race 已经贴着超时线，
// 所以这里不写"一例一库"的复制粘贴版。
// ---------------------------------------------------------------------------

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// stocktakeFixture 复用 spare_stock_atomic_test.go 的建库装置 + 盘点专用助手。
type stocktakeFixture struct {
	*stockFixture
	seq int
}

func newStocktakeFixture(t *testing.T) *stocktakeFixture {
	t.Helper()
	return &stocktakeFixture{stockFixture: newStockFixture(t)}
}

// create 建一张只含给定库位的盘点单（范围 = 这些库位）。
func (f *stocktakeFixture) create(t *testing.T, locIDs ...uint64) *biz.StocktakeDetail {
	t.Helper()
	f.seq++
	detail, err := f.repo.CreateStocktakeTx(f.ctx, biz.CreateStocktakeWrite{
		TakeCode:  fmt.Sprintf("ST-TEST-%d", f.seq),
		Scope:     biz.StocktakeScope{LocationIDs: locIDs},
		ScopeJSON: fmt.Sprintf(`{"location_ids":%v,"part_ids":[],"all":false}`, locIDs),
		CreatedBy: 42,
	})
	if err != nil {
		t.Fatalf("create stocktake: %v", err)
	}
	return detail
}

// items 取本单全部明细。
func (f *stocktakeFixture) items(t *testing.T, id uint64) []biz.StocktakeItemRow {
	t.Helper()
	rows, _, err := f.repo.ListStocktakeItems(f.ctx, biz.StocktakeItemQuery{
		Page: biz.Page{Page: 1, PageSize: 200}, StocktakeID: id,
	})
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	return rows
}

// itemByPart 按备件找到本单的那一行（一张单内 (件,库位) 唯一）。
func (f *stocktakeFixture) itemByPart(t *testing.T, id, partID uint64) biz.StocktakeItemRow {
	t.Helper()
	for _, row := range f.items(t, id) {
		if row.PartID == partID {
			return row
		}
	}
	t.Fatalf("盘点单 %d 里没有备件 %d 的明细行", id, partID)
	return biz.StocktakeItemRow{}
}

// submit 提交并返回错误（成功时 err == nil）。
func (f *stocktakeFixture) submit(t *testing.T, id uint64) (*biz.StocktakeDetail, error) {
	t.Helper()
	return f.repo.SubmitStocktakeTx(f.ctx, biz.SubmitStocktakeWrite{
		StocktakeID: id, SubmittedBy: 99, Now: time.Now(),
	})
}

// seedPart 造一件备用备件（同一用例内多场景用不同的件区分）。
func (f *stocktakeFixture) seedPart(t *testing.T, code string, qty int, locID uint64) *mechops.SparePart {
	t.Helper()
	part := &mechops.SparePart{PartCode: code, Name: "备件 " + code, Unit: "个", Enabled: true}
	if err := f.db.Create(part).Error; err != nil {
		t.Fatalf("seed part %s: %v", code, err)
	}
	f.addLevel(t, part.ID, locID, qty, 0, 100)
	f.syncStock(t, part.ID)
	return part
}

// ---------------------------------------------------------------------------
// R-38-1：建单冻结账面 / R-38-7：草稿阶段库存 0 变动
// ---------------------------------------------------------------------------

// TestStocktakeFreezesBookQty：建单后再领用 3 个，`book_qty` **不变**（R-38-1）；
// 而领用本身照常生效（说明冻结的是单据里的那一列，不是把库位锁住）。
//
// 这条如果只"读一次比对一次"永远是真的 —— 必须在建单之后**真的去领用**，
// 再看单据里的账面数。这也是"书上的数"与"柜子里的数"第一次分离的地方。
func TestStocktakeFreezesBookQty(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 8, 0, 20)
	f.syncStock(t, f.part.ID)

	detail := f.create(t, f.柜.ID)
	row := f.itemByPart(t, detail.ID, f.part.ID)
	if row.BookQty != 8 {
		t.Fatalf("冻结账面 = %d, want 8", row.BookQty)
	}
	if row.ActualQty != nil || row.State != mechops.StocktakeItemUnentered {
		t.Fatalf("新单的明细必须是「未录」（actual=nil, state=unentered），got %+v", row)
	}

	// 建单之后领走 3 个（走真领用路径：扣库存 + 写流水 + 写事件）。
	if _, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 3},
	)); err != nil {
		t.Fatalf("issue after create: %v", err)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 5 {
		t.Fatalf("领用后库位 qty = %d, want 5", got)
	}
	// 单据里的账面数纹丝不动。
	if again := f.itemByPart(t, detail.ID, f.part.ID); again.BookQty != 8 {
		t.Fatalf("领用后 book_qty = %d, want 8（冻结值，不是缓存）", again.BookQty)
	}

	// R-38-7 的草稿半：录一行数之后，库存仍然没动、流水仍然 0 条（领用那 1 条除外）。
	movesBefore := f.count(t, "mechops_stock_movements")
	actual := 5
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &actual}},
	}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if got := f.count(t, "mechops_stock_movements"); got != movesBefore {
		t.Fatalf("草稿保存写了 %d 条流水（want 0）", got-movesBefore)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 5 {
		t.Fatalf("草稿保存改了库存：qty = %d, want 5", got)
	}
}

// ---------------------------------------------------------------------------
// R-38-2 / R-38-4：未录入 ≠ 盘为 0
// ---------------------------------------------------------------------------

// TestUnenteredIsNotZero：没录的行 `actual_qty` 是 NULL（不是 0），
// 提交被 400 拦下并报出"还剩几行"；录成 0 才是真的 0。
func TestUnenteredIsNotZero(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	other := f.seedPart(t, "SP-0009", 4, f.柜.ID)
	f.addLevel(t, f.part.ID, f.柜.ID, 6, 0, 20)
	f.syncStock(t, f.part.ID)

	detail := f.create(t, f.柜.ID)
	if detail.LineCount != 2 || detail.UnenteredCount != 2 {
		t.Fatalf("新单 line_count=%d unentered=%d, want 2/2", detail.LineCount, detail.UnenteredCount)
	}

	// 只录第一行。
	first := f.itemByPart(t, detail.ID, f.part.ID)
	actual := 0 // ← 盘出来是 0（有效值）
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: first.ID, ActualQty: &actual}},
	}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	after := f.itemByPart(t, detail.ID, f.part.ID)
	if after.ActualQty == nil || *after.ActualQty != 0 || after.State != mechops.StocktakeItemCounted {
		t.Fatalf("录 0 之后 = %+v, want actual=0 且 state=counted（0 是有效实盘数）", after)
	}
	// 没录的那一行仍是 NULL。
	untouched := f.itemByPart(t, detail.ID, other.ID)
	if untouched.ActualQty != nil || untouched.State != mechops.StocktakeItemUnentered {
		t.Fatalf("未录行 = %+v, want actual=nil（不能是 0）", untouched)
	}
	// unentered_count 缓存跟着刷新。
	if got := f.GetStocktake(t, detail.ID).UnenteredCount; got != 1 {
		t.Fatalf("unentered_count = %d, want 1", got)
	}

	// 提交：400，并列出剩余那一行。
	_, err := f.submit(t, detail.ID)
	var unentered *biz.UnenteredError
	if !errors.As(err, &unentered) {
		t.Fatalf("提交有未盘行 → %v, want *UnenteredError", err)
	}
	if !errors.Is(err, biz.ErrStocktakeUnentered) || !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err 必须同时 Is(ErrStocktakeUnentered) 与 Is(ErrInvalid)，got %v", err)
	}
	if len(unentered.Lines) != 1 || unentered.Lines[0].PartCode != other.PartCode {
		t.Fatalf("未盘清单 = %+v, want 只有 %s", unentered.Lines, other.PartCode)
	}
	// 库存一个字节都没动。
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 6 {
		t.Fatalf("提交被拒后 qty = %d, want 6", got)
	}
}

// GetStocktake 取详情（断言用；失败即 Fatal）。
func (f *stocktakeFixture) GetStocktake(t *testing.T, id uint64) *biz.StocktakeDetail {
	t.Helper()
	detail, err := f.repo.GetStocktake(f.ctx, id)
	if err != nil {
		t.Fatalf("get stocktake: %v", err)
	}
	return detail
}

// ---------------------------------------------------------------------------
// R-38-3 / R-38-7：盘盈行 + 提交后同事务生效
// ---------------------------------------------------------------------------

// TestStocktakeAllowsSurplusLine：账面没有的「件 + 库位」可以盘盈（R-38-3），
// 提交后在**同一个事务**里落成一条水位行 + 一条 stocktake_adjust 流水。
//
// 盘盈行是"历史账实不符"与"退料无门"的唯一纠正入口：它的 book_qty 必须是
// **当下的真实账面**（通常是 0），而不是硬写 0 —— 否则"账上有 5 个、盘出 7 个"
// 会被错写成"盘盈 7 个"。
func TestStocktakeAllowsSurplusLine(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 2, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	// 一件账面完全没有的备件（连水位行都没有）。
	surplus := &mechops.SparePart{PartCode: "SP-0500", Name: "退料回来的电源", Unit: "个", Enabled: true}
	if err := f.db.Create(surplus).Error; err != nil {
		t.Fatalf("seed surplus part: %v", err)
	}
	if _, err := f.repo.CreateItem(f.ctx, biz.CreateItemWrite{
		StocktakeID: detail.ID, PartID: surplus.ID, LocationID: f.柜.ID,
		ActualQty: 3, Note: "退料，账上没有",
	}); err != nil {
		t.Fatalf("create surplus item: %v", err)
	}
	row := f.itemByPart(t, detail.ID, surplus.ID)
	if row.BookQty != 0 || row.ActualQty == nil || *row.ActualQty != 3 || row.State != mechops.StocktakeItemCounted {
		t.Fatalf("盘盈行 = %+v, want book=0 / actual=3 / counted", row)
	}
	// 同一 (件, 库位) 只能一行（uk_take_item），重复建 → 409。
	if _, err := f.repo.CreateItem(f.ctx, biz.CreateItemWrite{
		StocktakeID: detail.ID, PartID: surplus.ID, LocationID: f.柜.ID, ActualQty: 5,
	}); !errIsConflict(err) {
		t.Fatalf("同件同柜建两次 → %v, want ErrConflict", err)
	}

	// 把常规行也录了（无差异），然后提交。
	first := f.itemByPart(t, detail.ID, f.part.ID)
	two := 2
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: first.ID, ActualQty: &two}},
	}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	out, err := f.submit(t, detail.ID)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if out.State != mechops.StocktakeStateSubmitted {
		t.Fatalf("提交后 state = %q, want submitted", out.State)
	}
	// 盘盈落成水位行。
	if got := f.level(t, surplus.ID, f.柜.ID).Qty; got != 3 {
		t.Fatalf("盘盈后水位 qty = %d, want 3", got)
	}
	// 一条 stocktake_adjust 流水，delta=+3，qty_after=3，来源可追。
	var mv mechops.StockMovement
	if err := f.db.Where("part_id = ? AND movement_type = ?", surplus.ID, mechops.MovementTypeStocktakeAdjust).
		First(&mv).Error; err != nil {
		t.Fatalf("盘盈没有流水：%v", err)
	}
	if mv.DeltaQty != 3 || mv.QtyAfter != 3 || mv.SourceNo != detail.TakeCode ||
		mv.SourceType != mechops.MovementSourceStocktake {
		t.Fatalf("盘盈流水 = %+v, want delta=3 / qty_after=3 / source=stocktake/%s", mv, detail.TakeCode)
	}
	// 汇总同步（盘盈让该件多出 3 个）。
	var stock int
	_ = f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, surplus.ID).Scan(&stock).Error
	if stock != 3 {
		t.Fatalf("盘盈后汇总 stock = %d, want 3", stock)
	}
	// 无差异行不写流水（写 delta=0 的流水等于给账本灌噪声）。
	var zero int64
	_ = f.db.Model(&mechops.StockMovement{}).
		Where("part_id = ? AND delta_qty = 0", f.part.ID).Count(&zero).Error
	if zero != 0 {
		t.Fatalf("写了 %d 条 delta=0 的流水", zero)
	}
}

// ---------------------------------------------------------------------------
// R-38-6：账面变动 → 整单 409（本切片的核心验收）
// ---------------------------------------------------------------------------

// TestSubmitBookChangedIsWholeOrder409：**逐行比对、整单判定**。
//
// 场景：两张明细行，建单后只有一行被领用（账面变了），另一行没变。
// 断言的是**整单**被拒，而不是"对得上的那行先提交"：
//
//	① 返回 *BookChangedError，且 Is(ErrStocktakeBookChanged) + Is(errs.ErrConflict)
//	② details.lines 只列**变了的那一行**（book/current/delta 三个数字齐全）
//	③ details.actions 含 reopen 与 abandon 两条，路径里带真实单号（R-C-3）
//	④ **原单一个字段都没改**：state 仍是 draft、submitted_at 空、
//	   另一行的已录实盘数还在（用户半天的录入没丢）
//	⑤ 库存与流水 0 变动：整单未生效
func TestSubmitBookChangedIsWholeOrder409(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	other := f.seedPart(t, "SP-0009", 5, f.柜.ID)
	f.addLevel(t, f.part.ID, f.柜.ID, 10, 0, 30)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	// 两行都录了数（都无差异）。
	for _, partID := range []uint64{f.part.ID, other.ID} {
		row := f.itemByPart(t, detail.ID, partID)
		actual := row.BookQty
		if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
			StocktakeID: detail.ID,
			Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &actual}},
		}); err != nil {
			t.Fatalf("patch part %d: %v", partID, err)
		}
	}
	beforeLevel := f.level(t, f.part.ID, f.柜.ID)
	movesBefore := f.count(t, "mechops_stock_movements")

	// 你盘的过程中有人领走了 4 个。
	if _, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 4},
	)); err != nil {
		t.Fatalf("issue: %v", err)
	}
	movesAfterIssue := f.count(t, "mechops_stock_movements")

	_, err := f.submit(t, detail.ID)
	// ① 错误类型与两个哨兵。
	var bookChanged *biz.BookChangedError
	if !errors.As(err, &bookChanged) {
		t.Fatalf("账面已变 → %v, want *BookChangedError", err)
	}
	if !errors.Is(err, biz.ErrStocktakeBookChanged) || !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err 必须同时 Is(ErrStocktakeBookChanged) 与 Is(ErrConflict)，got %v", err)
	}
	// ② 明细只列变了的那一行，三个数字齐全。
	if len(bookChanged.Lines) != 1 {
		t.Fatalf("details.lines = %d 行, want 1（只有被领用的那行变了）", len(bookChanged.Lines))
	}
	line := bookChanged.Lines[0]
	if line.PartID != f.part.ID || line.BookQty != 10 || line.CurrentQty != 6 || line.Delta != -4 {
		t.Fatalf("受影响行 = %+v, want 件 %d / 账面 10 / 当前 6 / 差 -4", line, f.part.ID)
	}
	if line.PartCode == "" || line.LocationCode == "" {
		t.Fatalf("受影响行缺展示列：%+v（用户看不懂 #7 在 #3 上是什么意思）", line)
	}
	// ③ 两个动作都在，且路径指向真实单号。
	detail2, ok := bookChanged.ErrorDetail().(biz.BookChangedDetail)
	if !ok {
		t.Fatalf("ErrorDetail 类型 = %T", bookChanged.ErrorDetail())
	}
	actions := map[string]string{}
	for _, a := range detail2.Actions {
		actions[a.Action] = a.Method + " " + a.Path
	}
	if len(actions) != 2 {
		t.Fatalf("details.actions = %d 条, want 2（reopen / abandon，R-C-3）", len(actions))
	}
	if got := actions["reopen"]; got != fmt.Sprintf("POST /v1/mechops/stocktakes/%d/reopen", detail.ID) {
		t.Fatalf("reopen 动作 = %q", got)
	}
	if got := actions["abandon"]; got != fmt.Sprintf("DELETE /v1/mechops/stocktakes/%d", detail.ID) {
		t.Fatalf("abandon 动作 = %q", got)
	}
	// ④ 原单没有任何改动。
	after := f.GetStocktake(t, detail.ID)
	if after.State != mechops.StocktakeStateDraft || after.SubmittedAt != nil {
		t.Fatalf("被拒之后单据 = state %q / submitted_at %v, want 仍为 draft 且未提交",
			after.State, after.SubmittedAt)
	}
	if after.CountedCount != 2 {
		t.Fatalf("被拒之后已录行数 = %d, want 2（用户录的数不能在 409 里丢掉）", after.CountedCount)
	}
	// ⑤ 库存与流水：只有那次领用的 1 条，没有盘点产生的。
	if got := f.count(t, "mechops_stock_movements"); got != movesAfterIssue {
		t.Fatalf("409 之后流水 = %d 条, want %d（盘点一条都不该写）", got, movesAfterIssue)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != beforeLevel.Qty-4 {
		t.Fatalf("409 之后 qty = %d, want %d（只有领用生效）", got, beforeLevel.Qty-4)
	}
	if movesBefore != 0 {
		t.Fatalf("夹具错误：领用前不该有任何流水，got %d", movesBefore)
	}
}

// ---------------------------------------------------------------------------
// R-38-6 动作①：重开保留已录实盘数
// ---------------------------------------------------------------------------

// TestReopenKeepsCountsAndMarksOld：reopen 之后
//
//	新单的 book_qty = **当前**账面（这正是"重开"的意义）
//	新单保留原单已录的 actual_qty（不保留就退化成"重新盘一次"）
//	原单被标记 superseded_by，且不再挡住领用（它仍是 draft，但已过期）
func TestReopenKeepsCountsAndMarksOld(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 10, 0, 30)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	row := f.itemByPart(t, detail.ID, f.part.ID)
	actual := 7
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &actual}},
	}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	// 账面变了。
	if _, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 3},
	)); err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := f.submit(t, detail.ID); !errors.Is(err, biz.ErrStocktakeBookChanged) {
		t.Fatalf("提交 → %v, want 账面已变", err)
	}

	reopened, err := f.repo.ReopenStocktakeTx(f.ctx, biz.ReopenStocktakeWrite{
		StocktakeID: detail.ID, TakeCode: "ST-REOPEN-1", CreatedBy: 42, Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.ID == detail.ID {
		t.Fatal("重开必须是一张新单")
	}
	newRow := f.itemByPart(t, reopened.ID, f.part.ID)
	if newRow.BookQty != 7 {
		t.Fatalf("新单 book_qty = %d, want 7（= 当前账面）", newRow.BookQty)
	}
	if newRow.ActualQty == nil || *newRow.ActualQty != 7 {
		t.Fatalf("新单 actual_qty = %v, want 7（保留已录实盘数，R-38-6 动作①）", newRow.ActualQty)
	}
	if newRow.State != mechops.StocktakeItemCounted {
		t.Fatalf("新单行状态 = %q, want counted", newRow.State)
	}
	// 原单被标记、且不再可编辑。
	old := f.GetStocktake(t, detail.ID)
	if old.SupersededBy == nil || *old.SupersededBy != reopened.ID {
		t.Fatalf("原单 superseded_by = %v, want %d", old.SupersededBy, reopened.ID)
	}
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &actual}},
	}); !errIsConflict(err) {
		t.Fatalf("改已被取代的旧单 → %v, want ErrConflict", err)
	}
	// 新单此时账面与实盘一致 → 可以直接提交。
	if _, err := f.submit(t, reopened.ID); err != nil {
		t.Fatalf("重开单提交 → %v, want ok", err)
	}
	// 原单已提交的单不能再重开（R-38-10）。
	if _, err := f.repo.ReopenStocktakeTx(f.ctx, biz.ReopenStocktakeWrite{
		StocktakeID: reopened.ID, TakeCode: "ST-REOPEN-2", CreatedBy: 42,
	}); !errIsConflict(err) {
		t.Fatalf("重开已提交的单 → %v, want ErrConflict", err)
	}
}

// ---------------------------------------------------------------------------
// R-38-8 / R-38-4：相符率可复算 + 排除行不进分母
// ---------------------------------------------------------------------------

// TestRateIsReproducibleAndExcludesExcluded：
//
//	三行：一行无差异、一行盘亏（填原因）、一行排除
//	→ 分母 = 2（不含排除行）、相符率 = 1/2 = 50.0
//	→ 同一张单读两次、提交后再读一次，**三次同一个数字**（R-38-8）
func TestRateIsReproducibleAndExcludesExcluded(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	other := f.seedPart(t, "SP-0009", 5, f.柜.ID)
	third := f.seedPart(t, "SP-0010", 9, f.柜.ID)
	f.addLevel(t, f.part.ID, f.柜.ID, 4, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	// 第一行：无差异。
	row := f.itemByPart(t, detail.ID, f.part.ID)
	same := 4
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &same}},
	}); err != nil {
		t.Fatalf("patch no-diff: %v", err)
	}
	// 第二行：盘亏 2，原因 issue_unlogged。
	row2 := f.itemByPart(t, detail.ID, other.ID)
	short := 3
	reason := mechops.DiffReasonIssueUnlogged
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row2.ID, ActualQty: &short, DiffReason: &reason}},
	}); err != nil {
		t.Fatalf("patch shortage: %v", err)
	}
	// 第三行：排除。
	row3 := f.itemByPart(t, detail.ID, third.ID)
	if _, err := f.repo.SetItemState(f.ctx, biz.ItemStateWrite{
		StocktakeID: detail.ID, ItemID: row3.ID, State: mechops.StocktakeItemExcluded,
	}); err != nil {
		t.Fatalf("exclude: %v", err)
	}

	first := f.GetStocktake(t, detail.ID)
	if first.CountedCount != 2 || first.ExcludedCount != 1 || first.UnenteredCount != 0 {
		t.Fatalf("统计 = counted %d / excluded %d / unentered %d, want 2/1/0",
			first.CountedCount, first.ExcludedCount, first.UnenteredCount)
	}
	if first.Rate != 50.0 {
		t.Fatalf("相符率 = %v, want 50.0（1 无差异 / 2 提交行，排除行不进分母）", first.Rate)
	}
	if first.DiffLines != 1 {
		t.Fatalf("有差异行数 = %d, want 1", first.DiffLines)
	}
	if first.DenominatorNote == "" {
		t.Fatal("分母口径文案不能为空（R-38-8 要求页面上写死展示）")
	}
	// 读第二次：同一个数字。
	if second := f.GetStocktake(t, detail.ID); second.Rate != first.Rate {
		t.Fatalf("两次读相符率 = %v vs %v, want 同一数字", first.Rate, second.Rate)
	}
	// 提交之后：仍是同一个数字（不落库，每次现算）。
	submitted, err := f.submit(t, detail.ID)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if submitted.Rate != 50.0 {
		t.Fatalf("提交后相符率 = %v, want 50.0", submitted.Rate)
	}
	// 排除行不改库存：third 仍是 9。
	if got := f.level(t, third.ID, f.柜.ID).Qty; got != 9 {
		t.Fatalf("排除行的库位 qty = %d, want 9（排除 = 本单不管它）", got)
	}
	// 盘亏行提交后把库存改成了实盘数。
	if got := f.level(t, other.ID, f.柜.ID).Qty; got != 3 {
		t.Fatalf("盘亏后 qty = %d, want 3（提交才生效）", got)
	}
}

// ---------------------------------------------------------------------------
// R-38-10：已提交不可编辑 / 提交人双留痕
// ---------------------------------------------------------------------------

// TestSubmittedIsImmutable：提交之后录数、加行、排除、删除、再提交全部 409；
// 且建单人与提交人分开记录（R-38-10）。
func TestSubmittedIsImmutable(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 3, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)
	row := f.itemByPart(t, detail.ID, f.part.ID)
	three := 3
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &three}},
	}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	out, err := f.submit(t, detail.ID)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	// 提交人 ≠ 建单人（建单 42 / 提交 99）。
	if out.CreatedBy != 42 {
		t.Fatalf("created_by = %d, want 42", out.CreatedBy)
	}
	if out.SubmittedBy == nil || *out.SubmittedBy != 99 {
		t.Fatalf("submitted_by = %v, want 99（R-38-10 要求两者都留痕）", out.SubmittedBy)
	}
	if out.SubmittedAt == nil {
		t.Fatal("submitted_at 没写")
	}
	// 五种编辑全部拒绝。
	four := 4
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &four}},
	}); !errIsConflict(err) {
		t.Fatalf("已提交再录数 → %v, want ErrConflict", err)
	}
	if _, err := f.repo.CreateItem(f.ctx, biz.CreateItemWrite{
		StocktakeID: detail.ID, PartID: f.part.ID, LocationID: f.hub.ID, ActualQty: 1,
	}); !errIsConflict(err) {
		t.Fatalf("已提交再加行 → %v, want ErrConflict", err)
	}
	if _, err := f.repo.SetItemState(f.ctx, biz.ItemStateWrite{
		StocktakeID: detail.ID, ItemID: row.ID, State: mechops.StocktakeItemExcluded,
	}); !errIsConflict(err) {
		t.Fatalf("已提交再排除 → %v, want ErrConflict", err)
	}
	if err := f.repo.DeleteStocktake(f.ctx, detail.ID); !errIsConflict(err) {
		t.Fatalf("已提交再删除 → %v, want ErrConflict", err)
	}
	if _, err := f.submit(t, detail.ID); !errIsConflict(err) {
		t.Fatalf("重复提交 → %v, want ErrConflict", err)
	}
}

// ---------------------------------------------------------------------------
// R-38-9：差异台账
// ---------------------------------------------------------------------------

// TestStocktakeSummaryByReason：台账按单据聚合盘盈/盘亏行数，且**相符率与详情
// 同源**（同一个纯函数，两处永远一致）。
func TestStocktakeSummaryByReason(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	other := f.seedPart(t, "SP-0009", 6, f.柜.ID)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)

	// 一行无差异、一行盘亏 2。
	row := f.itemByPart(t, detail.ID, f.part.ID)
	five := 5
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &five}},
	}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	row2 := f.itemByPart(t, detail.ID, other.ID)
	four := 4
	reason := mechops.DiffReasonIssueUnlogged
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row2.ID, ActualQty: &four, DiffReason: &reason}},
	}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	submitted, err := f.submit(t, detail.ID)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	rows, err := f.repo.StocktakeSummary(f.ctx, biz.StocktakeSummaryQuery{})
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("台账 = %d 行, want 1（只统计已提交的单）", len(rows))
	}
	got := rows[0]
	if got.StocktakeID != detail.ID || got.SubmittedLines != 2 ||
		got.NoDiffLines != 1 || got.ShortageLines != 1 || got.ShortageQty != 2 ||
		got.SurplusLines != 0 {
		t.Fatalf("台账行 = %+v, want 2 提交 / 1 无差异 / 1 盘亏 2 个", got)
	}
	if got.Rate != submitted.Rate {
		t.Fatalf("台账相符率 %v ≠ 详情相符率 %v（两处必须是同一个算法）", got.Rate, submitted.Rate)
	}
	if got.ElapsedSpanSeconds == nil {
		t.Fatal("elapsed_span_seconds 没算（R-10：建单到提交的跨度）")
	}
	// 按原因过滤：命中含该原因的单；不存在的良因 → 0 行。
	hit, err := f.repo.StocktakeSummary(f.ctx, biz.StocktakeSummaryQuery{Reason: mechops.DiffReasonIssueUnlogged})
	if err != nil || len(hit) != 1 {
		t.Fatalf("按原因过滤 = %d 行 (err=%v), want 1", len(hit), err)
	}
	miss, err := f.repo.StocktakeSummary(f.ctx, biz.StocktakeSummaryQuery{Reason: mechops.DiffReasonLost})
	if err != nil || len(miss) != 0 {
		t.Fatalf("按不存在的原因过滤 = %d 行 (err=%v), want 0", len(miss), err)
	}
}

// ---------------------------------------------------------------------------
// 领用门禁（T-37 欠账：设计 §5.4④）
// ---------------------------------------------------------------------------

// TestHasOpenStocktakeGate：**全库**盘点期间的领用，以及**同中心**局部盘点
// 期间的领用，都要被挡住（G-1：这是对设计 §5.4④ 的刻意收窄）。
//
// 五种情形逐一验：
//
//	局部 draft + 领用在本中心    → 命中（G-1 新增：局部盘点也冻结账面，
//	                               录入期间领走会让提交必 409；而 excluded /
//	                               盘盈行的变动连 409 都发现不了）
//	局部 draft + 领用在别的中心  → 不命中（不该拦隔壁中心的日常领件）
//	全库 draft + 任意中心        → 命中（任意 sections 都封，含 nil）
//	全库但已被重开单取代         → 不命中（旧单账面已过期，挡着没意义）
//	全库已提交                   → 不命中（盘完了当然可以领）
func TestHasOpenStocktakeGate(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)

	// 局部盘点：只封本中心。
	local := f.create(t, f.柜.ID)
	if local.ScopeAll {
		t.Fatal("夹具错误：按库位建的单不该是 scope_all")
	}
	// 建单时从范围**派生**了中心。这是 G-1 的前提：不派生的话 section_code
	// 恒为空串，门禁的 `section_code IN (...)` 永远匹配不上（局部盘点全部
	// 落在空串里），那条收窄等于没做。
	if local.SectionCode != "S01" {
		t.Fatalf("局部盘点派生的 section_code = %q, want S01（柜在 S01）", local.SectionCode)
	}
	if ref, err := f.repo.HasOpenStocktake(f.ctx, []string{"S01"}); err != nil || ref == nil || ref.ID != local.ID {
		t.Fatalf("同中心局部盘点下 = %+v (err=%v), want #%d（该封本中心领用）", ref, err, local.ID)
	}
	if ref, err := f.repo.HasOpenStocktake(f.ctx, []string{"S02"}); err != nil || ref != nil {
		t.Fatalf("别的中心下 = %+v (err=%v), want nil（不该拦隔壁中心）", ref, err)
	}
	if ref, err := f.repo.HasOpenStocktake(f.ctx, nil); err != nil || ref != nil {
		t.Fatalf("无中心上下文且无全库单时 = %+v (err=%v), want nil", ref, err)
	}

	// 全库盘点：封所有中心。
	all, err := f.repo.CreateStocktakeTx(f.ctx, biz.CreateStocktakeWrite{
		TakeCode: "ST-ALL-1", Scope: biz.StocktakeScope{All: true},
		ScopeJSON: `{"location_ids":[],"part_ids":[],"all":true}`, CreatedBy: 42,
	})
	if err != nil {
		t.Fatalf("create all-scope: %v", err)
	}
	ref, err := f.repo.HasOpenStocktake(f.ctx, []string{"S02"})
	if err != nil {
		t.Fatalf("HasOpenStocktake: %v", err)
	}
	if ref == nil || ref.ID != all.ID || ref.TakeCode != "ST-ALL-1" {
		t.Fatalf("全库盘点下（别的中心）= %+v, want id=%d / code=ST-ALL-1", ref, all.ID)
	}

	// 被重开单取代之后：不再封。
	reopened, err := f.repo.ReopenStocktakeTx(f.ctx, biz.ReopenStocktakeWrite{
		StocktakeID: all.ID, TakeCode: "ST-ALL-2", CreatedBy: 42, Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if ref, _ := f.repo.HasOpenStocktake(f.ctx, []string{"S02"}); ref == nil || ref.ID != reopened.ID {
		t.Fatalf("重开之后 = %+v, want 新单 %d（旧单已过期，不该继续挡）", ref, reopened.ID)
	}

	// 新单提交之后：不封。
	for _, row := range f.items(t, reopened.ID) {
		qty := row.BookQty
		if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
			StocktakeID: reopened.ID,
			Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &qty}},
		}); err != nil {
			t.Fatalf("patch: %v", err)
		}
	}
	if _, err := f.submit(t, reopened.ID); err != nil {
		t.Fatalf("submit all-scope: %v", err)
	}
	if ref, _ := f.repo.HasOpenStocktake(f.ctx, []string{"S02"}); ref != nil {
		t.Fatalf("提交之后仍有 %+v，want nil（盘完了当然可以领）", ref)
	}
	// 那张局部单还在 draft：它仍然封本中心（收窄的作用域），但不封别的中心。
	if ref, _ := f.repo.HasOpenStocktake(f.ctx, []string{"S01"}); ref == nil || ref.ID != local.ID {
		t.Fatalf("局部单仍应封 S01，got %+v", ref)
	}
}

// ---------------------------------------------------------------------------
// 建单的边界
// ---------------------------------------------------------------------------

// TestCreateStocktakeRejectsEmptyScope：范围解析出 0 行 → 400。
//
// 一张空单最糟的后果不是报错，而是"建成功但没行" —— 用户会以为盘完了，
// 而实际上库里一件都没进这张单。
func TestCreateStocktakeRejectsEmptyScope(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	// 一个没有任何水位行的库位。
	empty := &mechops.StockLocation{
		LocationCode: "LOC-EMPTY", LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "空柜", Enabled: true, Dom: p1TestDom,
	}
	if err := f.db.Create(empty).Error; err != nil {
		t.Fatalf("seed empty location: %v", err)
	}
	if _, err := f.repo.CreateStocktakeTx(f.ctx, biz.CreateStocktakeWrite{
		TakeCode: "ST-EMPTY", Scope: biz.StocktakeScope{LocationIDs: []uint64{empty.ID}},
		ScopeJSON: "{}", CreatedBy: 42,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("空范围建单 → %v, want ErrInvalid", err)
	}
	// 范围全空同样 400。
	if _, err := f.repo.CreateStocktakeTx(f.ctx, biz.CreateStocktakeWrite{
		TakeCode: "ST-EMPTY2", Scope: biz.StocktakeScope{}, ScopeJSON: "{}", CreatedBy: 42,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("范围全空 → %v, want ErrInvalid", err)
	}
	// 预览与建单用同一条范围解析：预览数出来的行数必须等于实建的行数。
	n, err := f.repo.CountStocktakeRows(f.ctx, biz.StocktakeScope{LocationIDs: []uint64{f.柜.ID}})
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	f.addLevel(t, f.part.ID, f.柜.ID, 1, 0, 5)
	detail := f.create(t, f.柜.ID)
	if n+1 != detail.LineCount {
		t.Fatalf("预览 %d 行 + 新增 1 行 ≠ 实建 %d 行（两处必须共用同一条范围解析）", n, detail.LineCount)
	}
}

// ---------------------------------------------------------------------------
// 三个已确认缺陷的**修复验收**（我自己这一侧，不依赖 QA 那三条 Skipf）
//
// QA 的复验用例挂在 `t.Skipf` 上（跳过=缺陷已登记），删掉 Skip 行才是验收。
// 但"修完必须有证据"不能等到别人删 Skip —— 这三条是我这边的验收，用的场景与
// QA 那份等价（甚至更细），修好当场变绿，日后谁把它改回去也会当场变红。
// ---------------------------------------------------------------------------

// TestPatchClearsReasonWhenDiffGoesBackToZero 是 DEFECT-T38-02 的修复验收。
//
// 场景就是最常见的那一次操作：先录 3（账面 5 → 盘亏 2，原因=领用未登记），
// 用户发现数错了改成 5（= 账面）。这一行必须回到"无差异、无原因"。
//
// 两层都要验，因为两个后果是分开的：
//
//	明细层   diff_reason 必须为空 —— R-38-5「无差异行不允许填原因」
//	台账层   按该原因过滤不能命中这张 0 条盘亏的单 —— R-38-9 的 EXISTS 过滤
func TestPatchClearsReasonWhenDiffGoesBackToZero(t *testing.T) {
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
	if got := f.itemByPart(t, detail.ID, f.part.ID); got.DiffReason != reason {
		t.Fatalf("第一次录之后 diff_reason = %q, want %q", got.DiffReason, reason)
	}

	// 数错了：改回账面数。这一次**不传** diff_reason（用户的真实操作）。
	five := 5
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &five}},
	}); err != nil {
		t.Fatalf("第二次录（改回账面数）: %v", err)
	}
	after := f.itemByPart(t, detail.ID, f.part.ID)
	if after.ActualQty == nil || *after.ActualQty != 5 || after.BookQty != 5 {
		t.Fatalf("第二次录之后 actual=%v book=%d, want 5/5", after.ActualQty, after.BookQty)
	}
	if after.DiffReason != "" {
		t.Fatalf("无差异行仍带着原因 %q（R-38-5：无差异行不允许填原因；台账会因此虚增一行「领用未登记」）",
			after.DiffReason)
	}
	// 台账层：这张单 0 条盘亏，按「领用未登记」过滤不能命中它。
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

// TestPatchKeepsReasonWhenDiffIsStillThere 是上面那条的**反向**守卫：
// 清空只该发生在"无差异"时。
//
// 没有这条，"在 PatchItems 里直接把 diff_reason 写成空串"也能让上一条变绿 ——
// 而那会把"先录数、后补原因"这条最自然的路径彻底废掉（每次保存都把上一步填的
// 原因抹掉，用户永远保存不完）。
func TestPatchKeepsReasonWhenDiffIsStillThere(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)
	row := f.itemByPart(t, detail.ID, f.part.ID)

	// 第一步：只录数（盘亏 2），不带原因。
	three := 3
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &three}},
	}); err != nil {
		t.Fatalf("录数: %v", err)
	}
	// 第二步：只补原因（实盘数不变）。
	reason := mechops.DiffReasonIssueUnlogged
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, DiffReason: &reason}},
	}); err != nil {
		t.Fatalf("补原因: %v", err)
	}
	if got := f.itemByPart(t, detail.ID, f.part.ID); got.DiffReason != reason {
		t.Fatalf("补原因之后 diff_reason = %q, want %q", got.DiffReason, reason)
	}
	// 第三步：只改 note（原因必须还在）。这一步是 CASE 的 ELSE 分支：
	// "本次只改了数"时保留库里已填的原因。
	four := 4
	note := "现场又数了一遍"
	if _, err := f.repo.PatchItems(f.ctx, biz.PatchItemsWrite{
		StocktakeID: detail.ID,
		Items:       []biz.StocktakeItemPatch{{ItemID: row.ID, ActualQty: &four, Note: &note}},
	}); err != nil {
		t.Fatalf("改数量 + note: %v", err)
	}
	got := f.itemByPart(t, detail.ID, f.part.ID)
	if got.DiffReason != reason {
		t.Fatalf("仍有差异（actual=4 book=5）时 diff_reason = %q, want %q —— 清空只能发生在无差异时",
			got.DiffReason, reason)
	}
	if got.Note != note {
		t.Fatalf("note = %q, want %q", got.Note, note)
	}
}

// TestCreateItemRefreshesLineCount 是 DEFECT-T38-01 的修复验收：追加盘盈行之后，
// 单头的 `line_count` 必须跟着变（它是单据页面与审计 payload 里"本单共 N 行"）。
//
// 为什么它不只是"显示问题"：用户加了一行、行数不变，会以为"我加的那行没生效"，
// 于是再点一次 —— 第二次撞 uk_take_item 报 409，而他完全不知道第一次是成功的。
func TestCreateItemRefreshesLineCount(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 2, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)
	if detail.LineCount != 1 {
		t.Fatalf("建单后 line_count = %d, want 1", detail.LineCount)
	}

	// 账上没有、实物有的一件（book 取当下真实账面 = 0）。
	surplus := f.seedPart(t, "SP-SURPLUS-1", 0, f.hub.ID)
	// seedPart 会建一条 qty=0 的水位，这里要的是"该库位根本没有这一行"，
	// 所以直接软删掉，让 CreateItem 走"水位不存在 → 建一行"的路径。
	if err := f.db.Model(&mechops.SpareStockLevel{}).
		Where("part_id = ? AND location_id = ?", surplus.ID, f.hub.ID).
		Update("delete_marker", 1).Error; err != nil {
		t.Fatalf("软删水位: %v", err)
	}

	out, err := f.repo.CreateItem(f.ctx, biz.CreateItemWrite{
		StocktakeID: detail.ID, PartID: surplus.ID, LocationID: f.hub.ID,
		ActualQty: 3, Note: "系统上线基线 2026-07-01",
	})
	if err != nil {
		t.Fatalf("建盘盈行: %v", err)
	}
	rows, _, err := f.repo.ListStocktakeItems(f.ctx, biz.StocktakeItemQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, StocktakeID: detail.ID,
	})
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if out.LineCount != len(rows) {
		t.Fatalf("line_count = %d，而实际明细 %d 行（追加盘盈行之后没有刷新）", out.LineCount, len(rows))
	}
	// 缓存列也落库了（不是只在返回值里算对）。
	var header mechops.Stocktake
	if err := f.db.Where("id = ?", detail.ID).First(&header).Error; err != nil {
		t.Fatalf("读单头: %v", err)
	}
	if header.LineCount != len(rows) {
		t.Fatalf("库里的 line_count = %d, want %d", header.LineCount, len(rows))
	}
	// 盘盈行的归因落库（ISSUE-T38-04 的另一半：允许用 note 表达）。
	if rows[1].Note == "" {
		t.Fatalf("盘盈行的 note 没落库：%+v", rows[1])
	}
}

// TestApplyStocktakeLineRejectsStaleQty 是 G-2（CAS）的修复验收。
//
// 并发窗口没法在单测里稳定复现，所以这条直接白盒调用 `applyStocktakeLine`，
// 人为造出"对账时读到 5，真正落账时库里已经是 3"这个**窗口内的状态**：
//
//	CurrentQty=5（对账那一刻的值），库里 qty=3（别人刚领走 2 个）
//
// 期望：CAS 落空 → 整单 409（复用 BookChangedError），并且水位**没有被改成 7**。
//
// 这条如果改成原来的 `SET qty = actual`：水位会变成 7，水位与流水之间的矛盾
// 永远不会体现在任何一条断言上 —— 它只体现为"账上少了 4 件，而没人知道"。
func TestApplyStocktakeLineRejectsStaleQty(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)
	row := f.itemByPart(t, detail.ID, f.part.ID)

	// 窗口内的真实状态：别人领走了 2 个。
	if err := f.db.Model(&mechops.SpareStockLevel{}).Where("id = ?", level.ID).
		Update("qty", 3).Error; err != nil {
		t.Fatalf("模拟并发领用: %v", err)
	}

	header := mechops.Stocktake{ID: detail.ID, TakeCode: detail.TakeCode}
	stale := submitItemRow{
		ID: row.ID, PartID: f.part.ID, LocationID: f.柜.ID,
		BookQty: 5, LevelID: level.ID, CurrentQty: 5,
		PartCode: f.part.PartCode, LocationCode: f.柜.LocationCode,
	}
	err := f.db.Transaction(func(tx *gorm.DB) error {
		return applyStocktakeLine(tx, header, stale, 7, 2, time.Now())
	})
	var changed *biz.BookChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("CAS 落空时返回 %v, want *BookChangedError（整单 409）", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err 必须 Is(errs.ErrConflict), got %v", err)
	}
	if len(changed.Lines) != 1 {
		t.Fatalf("409 清单 = %+v, want 1 行", changed.Lines)
	}
	if got := changed.Lines[0]; got.BookQty != 5 || got.CurrentQty != 3 {
		t.Fatalf("409 报的账面 = %d / 当前 = %d, want 5 / 3（必须是**现在**的值，用户重开后才对得上）",
			got.BookQty, got.CurrentQty)
	}
	// 水位没被覆盖成实盘数 7。
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 3 {
		t.Fatalf("水位 qty = %d, want 3（CAS 落空时一个字都不能改）", got)
	}
	// 一条流水都没写（append-only 表里不该留下这次失败的痕迹）。
	if n := f.count(t, "mechops_stock_movements"); n != 0 {
		t.Fatalf("CAS 落空却写了 %d 条流水", n)
	}
}

// TestApplyStocktakeLineWritesWhenQtyMatches：CAS 的另一半 —— 值没变时必须落账。
//
// 没有这条，把 CAS 写成 `WHERE 1=0` 也能让上一条变绿。
func TestApplyStocktakeLineWritesWhenQtyMatches(t *testing.T) {
	t.Parallel()
	f := newStocktakeFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 20)
	f.syncStock(t, f.part.ID)
	detail := f.create(t, f.柜.ID)
	row := f.itemByPart(t, detail.ID, f.part.ID)

	header := mechops.Stocktake{ID: detail.ID, TakeCode: detail.TakeCode}
	fresh := submitItemRow{
		ID: row.ID, PartID: f.part.ID, LocationID: f.柜.ID,
		BookQty: 5, LevelID: level.ID, CurrentQty: 5,
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		return applyStocktakeLine(tx, header, fresh, 2, -3, time.Now())
	}); err != nil {
		t.Fatalf("值未变时 CAS 应成功: %v", err)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 2 {
		t.Fatalf("水位 qty = %d, want 2", got)
	}
	moves := f.count(t, "mechops_stock_movements")
	if moves != 1 {
		t.Fatalf("流水 %d 条, want 1", moves)
	}
}
