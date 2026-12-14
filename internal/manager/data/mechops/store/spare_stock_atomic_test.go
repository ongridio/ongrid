package store

// ---------------------------------------------------------------------------
// T-37 / FR-504 存储层验收：领用扣减的**五维回滚**、逐行事件与汇总零差、
// 扫码幂等、补货出入同事务、open_key 释放、流水可追来源、待换回生命周期
//
// 为什么这些必须在真库上验：biz 的 fake 造不出唯一索引、造不出
// `UPDATE ... WHERE qty >= ?` 的 RowsAffected 语义、也造不出事务回滚后
// updated_at 逐字段不变。而 R-37-5 的验收原文就是"库存与提交前**逐字段**
// 一致"—— 少验一列，就可能漏掉"扣了又加回来"这种抖动。
//
// 五维里**第四维（失败审计）不在这里**：审计由 auditmw 在事务之外写，
// 存储层看不见它。它由 server/mechops 的
// TestIssueShortageWritesOneFailureAudit 断言（同一条验收的两半）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// stockFixture 是"一个集团库 + 一个中心库 + 一个站级柜 + 一件备件 + 一张在途单"。
type stockFixture struct {
	db    *gorm.DB
	repo  *Repo
	ctx   context.Context
	part  *mechops.SparePart
	group *mechops.StockLocation
	hub   *mechops.StockLocation
	柜     *mechops.StockLocation
	order *mechops.WorkOrder
}

func newStockFixture(t *testing.T) *stockFixture {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	f := &stockFixture{db: db, repo: New(db), ctx: context.Background()}
	f.part = &mechops.SparePart{PartCode: "SP-0007", Name: "摄像机电源", Unit: "个", Enabled: true}
	if err := db.Create(f.part).Error; err != nil {
		t.Fatalf("seed part: %v", err)
	}
	f.group = &mechops.StockLocation{
		LocationCode: "LOC-GRP", LocationType: mechops.LocationTypeGroup,
		Name: "集团库", Enabled: true, Dom: p1TestDom,
	}
	f.hub = &mechops.StockLocation{
		LocationCode: "LOC-S01-C", LocationType: mechops.LocationTypeCenter,
		SectionCode: "S01", Name: "S01 中心库", Enabled: true, Dom: p1TestDom,
	}
	f.柜 = &mechops.StockLocation{
		LocationCode: "LOC-S01-01", LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "S01-01 站级柜", Enabled: true, Dom: p1TestDom,
	}
	for _, l := range []*mechops.StockLocation{f.group, f.hub, f.柜} {
		if err := db.Create(l).Error; err != nil {
			t.Fatalf("seed location %s: %v", l.LocationCode, err)
		}
	}
	f.order = &mechops.WorkOrder{
		OrderNo: "WO-1", Title: "摄像机不亮", PrimaryResourceID: 1,
		LevelCode: "P3", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1",
	}
	if err := db.Create(f.order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}
	return f
}

// addLevel 预置一条水位（qty 是当前数量，min/max 给出水位区间）。
func (f *stockFixture) addLevel(t *testing.T, partID, locationID uint64, qty, minQty, maxQty int) *mechops.SpareStockLevel {
	t.Helper()
	level := &mechops.SpareStockLevel{
		PartID: partID, LocationID: locationID, Qty: qty,
		MinQty: minQty, MaxQty: maxQty, KanbanState: mechops.KanbanStateFull,
	}
	if err := f.db.Create(level).Error; err != nil {
		t.Fatalf("seed level: %v", err)
	}
	return level
}

// syncStock 把 spare_parts.stock 对平到明细之和（模拟"账没漂"的起点）。
func (f *stockFixture) syncStock(t *testing.T, partID uint64) {
	t.Helper()
	var total int
	if err := f.db.Raw(
		`SELECT COALESCE(SUM(qty), 0) FROM mechops_spare_stock_levels WHERE part_id = ? AND delete_marker = 0`,
		partID).Scan(&total).Error; err != nil {
		t.Fatalf("sum levels: %v", err)
	}
	if err := f.db.Model(&mechops.SparePart{}).Where("id = ?", partID).
		Update("stock", total).Error; err != nil {
		t.Fatalf("sync stock: %v", err)
	}
}

func (f *stockFixture) level(t *testing.T, partID, locationID uint64) mechops.SpareStockLevel {
	t.Helper()
	var out mechops.SpareStockLevel
	if err := f.db.Where("part_id = ? AND location_id = ? AND delete_marker = 0", partID, locationID).
		First(&out).Error; err != nil {
		t.Fatalf("load level: %v", err)
	}
	return out
}

func (f *stockFixture) count(t *testing.T, table string) int {
	t.Helper()
	var n int64
	if err := f.db.Table(table).Count(&n).Error; err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return int(n)
}

// issueWrite 造一份单行领用参数。
func (f *stockFixture) issueWrite(lines ...biz.IssueLine) biz.IssueWrite {
	return biz.IssueWrite{
		OrderID: f.order.ID, OrderNo: f.order.OrderNo, OrderStatus: f.order.Status,
		ActorID: 42, ActorName: "张三", Lines: lines,
	}
}

// ---------------------------------------------------------------------------
// R-37-5：五维回滚
// ---------------------------------------------------------------------------

// TestIssueShortageRollsBackAllFiveDimensions 是本切片的**核心验收**。
//
// 一次两行领用，第二行不足 → 整单不生效。逐维断言：
//
//	① 库存：两个库位的**每一个字段**都与提交前一致（含 qty / min / max /
//	   kanban_state / updated_at）—— 不是"扣了又加回来"，而是根本没动过；
//	② 流水：mechops_stock_movements 0 条（第一行写进去的那条也被回滚）；
//	③ 工单事件：part_issued 0 条（否则 T-55 的月度消耗会把失败单算进去）；
//	④ 审计：**不在这里**（见文件头）—— 由 server 的
//	   TestIssueShortageWritesOneFailureAudit 断言"恰好 1 条 failure"；
//	⑤ 用户可见：返回 *ShortageError，Is(ErrStockShortage) 与 Is(ErrConflict)
//	   同时成立（409 + 专属 code），details 给出"哪一行、要几个、只剩几个、差几个"。
func TestIssueShortageRollsBackAllFiveDimensions(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 1, 10)
	other := &mechops.SparePart{PartCode: "SP-0009", Name: "通用电源", Unit: "个", Enabled: true}
	if err := f.db.Create(other).Error; err != nil {
		t.Fatalf("seed other part: %v", err)
	}
	f.addLevel(t, other.ID, f.柜.ID, 1, 0, 5)
	f.syncStock(t, f.part.ID)
	f.syncStock(t, other.ID)

	// 提交前逐字段快照。
	beforeFirst := f.level(t, f.part.ID, f.柜.ID)
	beforeSecond := f.level(t, other.ID, f.柜.ID)
	beforeEvents := f.count(t, "mechops_work_order_events")
	beforeMoves := f.count(t, "mechops_stock_movements")
	beforeStock1 := f.part.Stock
	var stock1AfterSeed, stock2AfterSeed int
	_ = f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, f.part.ID).Scan(&stock1AfterSeed).Error
	_ = f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, other.ID).Scan(&stock2AfterSeed).Error
	beforeStock1, beforeStock2 := stock1AfterSeed, stock2AfterSeed

	_, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 2},
		biz.IssueLine{LineNo: 2, PartID: other.ID, PartCode: other.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 3},
	))

	// ⑤ 用户可见：一个 409 + 逐行短缺。
	if err == nil {
		t.Fatal("库存不足必须失败，got nil")
	}
	var shortage *biz.ShortageError
	if !errors.As(err, &shortage) {
		t.Fatalf("err = %T (%v), want *biz.ShortageError", err, err)
	}
	if !errors.Is(err, biz.ErrStockShortage) {
		t.Fatalf("err 必须 Is(ErrStockShortage)，got %v（mapError 靠它给专属 code）", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err 必须 Is(errs.ErrConflict)，got %v（漏了这条会变成 500）", err)
	}
	if len(shortage.Lines) != 1 {
		t.Fatalf("短缺明细 = %d 行, want 1（第一行够，不该被列进来）", len(shortage.Lines))
	}
	line := shortage.Lines[0]
	if line.LineNo != 2 || line.QtyRequested != 3 || line.QtyAvailable != 1 || line.QtyShortage != 2 {
		t.Fatalf("短缺明细 = %+v, want 第 2 行 / 要 3 / 剩 1 / 差 2", line)
	}
	if line.PartCode != other.PartCode || line.LocationCode != f.柜.LocationCode {
		t.Fatalf("短缺明细缺展示列：%+v（用户看不懂 #9 在 #3 上是什么意思）", line)
	}
	detail, ok := shortage.ErrorDetail().(biz.ShortageDetail)
	if !ok || len(detail.Actions) != 2 {
		t.Fatalf("details = %+v, want 两个可执行动作（R-C-3）", detail)
	}

	// ① 库存：逐字段一致。
	afterFirst := f.level(t, f.part.ID, f.柜.ID)
	afterSecond := f.level(t, other.ID, f.柜.ID)
	assertLevelUnchanged(t, "第一行(已扣后回滚)", beforeFirst, afterFirst)
	assertLevelUnchanged(t, "第二行(不足)", beforeSecond, afterSecond)

	// ① 的另一半：汇总列也不能动。
	var stock1, stock2 int
	_ = f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, f.part.ID).Scan(&stock1).Error
	_ = f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, other.ID).Scan(&stock2).Error
	if stock1 != beforeStock1 || stock2 != beforeStock2 {
		t.Fatalf("汇总列被改动：%d/%d, want %d/%d", stock1, stock2, beforeStock1, beforeStock2)
	}

	// ② 流水 0 条。
	if got := f.count(t, "mechops_stock_movements"); got != beforeMoves {
		t.Fatalf("流水 = %d 条, want %d（失败不写流水）", got, beforeMoves)
	}

	// ③ part_issued 事件 0 条。
	if got := f.count(t, "mechops_work_order_events"); got != beforeEvents {
		t.Fatalf("工单事件 = %d 条, want %d（T-55 的月度聚合不能被失败单污染）", got, beforeEvents)
	}

	// ④ 见文件头：由 server 的 TestIssueShortageWritesOneFailureAudit 断言。
}

// assertLevelUnchanged 逐字段比对两条水位行（含 updated_at）。
//
// updated_at 也要比：如果有人用"扣了再加回来"的方式实现回滚，qty 会相等而
// updated_at 会变 —— 那一列正是"这行被改过"的痕迹，而 R-37-5 要求的是
// "与提交前逐字段一致"（不是"数字碰巧相等"）。
func assertLevelUnchanged(t *testing.T, what string, before, after mechops.SpareStockLevel) {
	t.Helper()
	if before.ID != after.ID || before.PartID != after.PartID || before.LocationID != after.LocationID {
		t.Fatalf("%s: 水位行身份变了 %+v → %+v", what, before, after)
	}
	if before.Qty != after.Qty {
		t.Fatalf("%s: qty = %d, want %d", what, after.Qty, before.Qty)
	}
	if before.MinQty != after.MinQty || before.MaxQty != after.MaxQty ||
		before.ReorderPoint != after.ReorderPoint {
		t.Fatalf("%s: 水位区间变了 %+v → %+v", what, before, after)
	}
	if before.KanbanState != after.KanbanState {
		t.Fatalf("%s: kanban_state = %q, want %q", what, after.KanbanState, before.KanbanState)
	}
	if !before.UpdatedAt.Equal(after.UpdatedAt) {
		t.Fatalf("%s: updated_at = %v, want %v（被改过就说明是「扣了再加回来」，不是回滚）",
			what, after.UpdatedAt, before.UpdatedAt)
	}
}

// TestIssueShortageReportsEveryShortLine：一次领用里有多行都不足时，**所有**
// 不足的行都要出现在 details 里（用户不该改一行提交一次看下一行）。
//
// 注意：判定仍然由第一条扣不动的行做出（禁止"先 SELECT 再判断"），后几行只是
// 在失败之后补一次只读扫描 —— 读到的是"本事务开始前"的数量。
func TestIssueShortageReportsEveryShortLine(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 1, 0, 10)
	other := &mechops.SparePart{PartCode: "SP-0009", Name: "通用电源", Unit: "个", Enabled: true}
	if err := f.db.Create(other).Error; err != nil {
		t.Fatalf("seed other part: %v", err)
	}
	f.addLevel(t, other.ID, f.柜.ID, 0, 0, 5)

	_, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 4},
		biz.IssueLine{LineNo: 2, PartID: other.ID, PartCode: other.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 2},
	))
	var shortage *biz.ShortageError
	if !errors.As(err, &shortage) {
		t.Fatalf("err = %v, want ShortageError", err)
	}
	if len(shortage.Lines) != 2 {
		t.Fatalf("短缺明细 = %d 行, want 2（两行都不足，都要报）", len(shortage.Lines))
	}
	// "还剩几个"是**此刻该库位还剩多少**（本次请求里前面扣成功的行已经扣掉）。
	// 本用例两行的「件 + 柜」各不相同，所以此刻 == 提交前；第一行要 4 个、
	// 还剩 1 个（不是 -3 —— 负数说明把"扣完再算"当成了可用量）。
	//
	// ⚠️ 同一「件 + 柜」在一次请求里出现两行的情况见 QA 的
	// TestIssueShortageNamesTheFailingLineWhenAPartRepeats：那条用例盯的是
	// "判定自己的那行不能被自己的判定条件吞掉"。
	if shortage.Lines[0].QtyAvailable != 1 || shortage.Lines[0].QtyShortage != 3 {
		t.Fatalf("第一行明细 = %+v, want 剩 1 / 差 3（不是「扣完再算」的 -3）", shortage.Lines[0])
	}
	if shortage.Lines[1].QtyAvailable != 0 || shortage.Lines[1].QtyShortage != 2 {
		t.Fatalf("第二行明细 = %+v, want 剩 0 / 差 2", shortage.Lines[1])
	}
}

// ---------------------------------------------------------------------------
// R-37-6：成功路径
// ---------------------------------------------------------------------------

// TestIssueWritesOneEventPerLineAndZeroStockMismatch：两行领用 →
// 两条事件 + 两条流水（流水回填了 event_id）+ 汇总与明细差额为 0。
func TestIssueWritesOneEventPerLineAndZeroStockMismatch(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 6, 1, 10)
	f.syncStock(t, f.part.ID)

	res, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 2},
		biz.IssueLine{LineNo: 2, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 1},
	))
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if len(res.Events) != 2 || len(res.Lines) != 2 {
		t.Fatalf("events=%d lines=%d, want 2/2", len(res.Events), len(res.Lines))
	}
	// qty_after 按请求序累计：6-2=4、4-1=3。
	if res.Lines[0].QtyAfter != 4 || res.Lines[1].QtyAfter != 3 {
		t.Fatalf("qty_after = %d/%d, want 4/3", res.Lines[0].QtyAfter, res.Lines[1].QtyAfter)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 3 {
		t.Fatalf("库位 qty = %d, want 3", got)
	}
	// 汇总列同步：6-3=3。
	var stock int
	_ = f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, f.part.ID).Scan(&stock).Error
	if stock != 3 {
		t.Fatalf("汇总 stock = %d, want 3（R-37-6 要求同步）", stock)
	}
	// R-37-6 的可断言项：差额为 0。
	if got, ok := res.StockMismatch[f.part.ID]; !ok || got != 0 {
		t.Fatalf("stock_mismatch = %d (present=%v), want 0", got, ok)
	}
	// 每条事件都带 payload 形状（T-55 在解析它）。
	for i, ev := range res.Events {
		want := fmt.Sprintf(`{"spare_part_id":%d,"qty":%d,"location_id":%d}`,
			f.part.ID, []int{2, 1}[i], f.柜.ID)
		if ev.PayloadJSON != want {
			t.Fatalf("第 %d 条 payload = %s, want %s", i+1, ev.PayloadJSON, want)
		}
	}
	// Q-9：每条流水都回填了 work_order_event_id（"这条领用扣过库存没有"的点查依据）。
	var linked int
	if err := f.db.Raw(
		`SELECT COUNT(*) FROM mechops_stock_movements WHERE work_order_event_id IS NOT NULL`,
	).Scan(&linked).Error; err != nil {
		t.Fatalf("count linked: %v", err)
	}
	if linked != 2 {
		t.Fatalf("回填了事件 id 的流水 = %d 条, want 2", linked)
	}
	// 流水带来源单号（R-37-10：追得到工单号）。
	var sourceNo string
	if err := f.db.Raw(
		`SELECT source_no FROM mechops_stock_movements ORDER BY id LIMIT 1`).Scan(&sourceNo).Error; err != nil {
		t.Fatalf("read source_no: %v", err)
	}
	if sourceNo != f.order.OrderNo {
		t.Fatalf("source_no = %q, want %q", sourceNo, f.order.OrderNo)
	}
}

// TestMovementTableIsAppendOnly：movements 没有 delete_marker / deleted_at
// （append-only 是项目铁律里"唯一索引收尾 delete_marker"的唯一例外，
// 两件事一起成立才例外：没有唯一索引、也没有删除动作）。
func TestMovementTableIsAppendOnly(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	cols := map[string]bool{}
	rows, err := f.db.Raw(`SELECT name FROM pragma_table_info('mechops_stock_movements')`).Rows()
	if err != nil {
		t.Fatalf("pragma: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		cols[name] = true
	}
	for _, banned := range []string{"delete_marker", "deleted_at", "updated_at"} {
		if cols[banned] {
			t.Fatalf("mechops_stock_movements 不该有 %s 列：流水是「发生过的事」，不给删也不给改", banned)
		}
	}
	// replenishments 相反：它是当前状态，可以被作废。
	var n int
	if err := f.db.Raw(
		`SELECT COUNT(*) FROM pragma_table_info('mechops_replenishments') WHERE name = 'delete_marker'`,
	).Scan(&n).Error; err != nil {
		t.Fatalf("pragma replenishments: %v", err)
	}
	if n != 1 {
		t.Fatal("mechops_replenishments 必须有 delete_marker（补货单可作废，唯一键要收尾它）")
	}
}

// ---------------------------------------------------------------------------
// R-37-7：扫码空箱
// ---------------------------------------------------------------------------

// TestScanEmptyIsIdempotentAndDoesNotTouchQty：同件同柜只一条未完成需求；
// 库存数字与流水都是 0 变动（R-37-7 原文"不动任何库存数字"）。
func TestScanEmptyIsIdempotentAndDoesNotTouchQty(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 0, 1, 8)
	f.syncStock(t, f.part.ID)
	before := f.level(t, f.part.ID, f.柜.ID)

	w := biz.OpenReplenishmentWrite{
		ReplCode: "RP-1", PartID: f.part.ID, PartCode: f.part.PartCode,
		ToLocationID: f.柜.ID, FromLocationID: f.hub.ID, RequestedQty: 8,
		LevelID: level.ID, Source: mechops.ReplenishmentSourceKanbanScan,
		CreatedBy: 42, ActorName: "张三",
	}
	first, existing, err := f.repo.OpenReplenishment(f.ctx, w)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if existing {
		t.Fatal("第一次扫码不该是 existing")
	}
	if first.State != mechops.ReplenishmentStateOpen || first.RequestedQty != 8 {
		t.Fatalf("补货单 = %+v, want open / 8", first)
	}
	if first.ToLocationCode != f.柜.LocationCode || first.FromLocationCode != f.hub.LocationCode {
		t.Fatalf("来去向 = %s ← %s, want %s ← %s",
			first.ToLocationCode, first.FromLocationCode, f.柜.LocationCode, f.hub.LocationCode)
	}
	if got := f.level(t, f.part.ID, f.柜.ID); got.Qty != before.Qty {
		t.Fatalf("扫码动了库存数字：qty = %d, want %d", got.Qty, before.Qty)
	}
	if got := f.level(t, f.part.ID, f.柜.ID); got.KanbanState != mechops.KanbanStateEmpty {
		t.Fatalf("看板 = %q, want empty", got.KanbanState)
	}
	if got := f.count(t, "mechops_stock_movements"); got != 0 {
		t.Fatalf("扫码不该写流水，got %d", got)
	}

	// 第二次扫码（换一个单号）→ 返回既有那一条，不新建。
	w.ReplCode = "RP-2"
	second, existing, err := f.repo.OpenReplenishment(f.ctx, w)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if !existing || second.ID != first.ID {
		t.Fatalf("第二次扫码 = id %d existing=%v, want id %d existing=true（R-37-7 幂等）",
			second.ID, existing, first.ID)
	}
	var n int
	_ = f.db.Raw(`SELECT COUNT(*) FROM mechops_replenishments`).Scan(&n).Error
	if n != 1 {
		t.Fatalf("补货单 = %d 条, want 1（幂等，不产生第二条）", n)
	}
}

// ---------------------------------------------------------------------------
// R-37-8：补货入库 / open_key 释放
// ---------------------------------------------------------------------------

// TestReceivePartialThenFulfilledAndReopens：部分入库保留需求并显示"已到 N/M"；
// 达到需求量自动关闭；关闭时 **open_key 置 NULL**，于是该库位能重新扫码建单。
//
// 这是设计 R-9 点名的坑：漏写那一处 NULL，唯一索引里旧的 "open" 还在，
// 该库位**永久**不能再建补货单，而症状只是"扫码没反应"。
func TestReceivePartialThenFulfilledAndReopens(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 0, 1, 4)
	f.addLevel(t, f.part.ID, f.hub.ID, 20, 0, 50)
	f.syncStock(t, f.part.ID)

	created, _, err := f.repo.OpenReplenishment(f.ctx, biz.OpenReplenishmentWrite{
		ReplCode: "RP-1", PartID: f.part.ID, PartCode: f.part.PartCode,
		ToLocationID: f.柜.ID, FromLocationID: f.hub.ID, RequestedQty: 4,
		LevelID: level.ID, Source: mechops.ReplenishmentSourceKanbanScan,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	partial, err := f.repo.ReceiveReplenishment(f.ctx, biz.ReceiveWrite{
		ReplenishmentID: created.ID, Qty: 3, ActorName: "张三",
	})
	if err != nil {
		t.Fatalf("receipt 3: %v", err)
	}
	if partial.State != mechops.ReplenishmentStateOpen {
		t.Fatalf("部分入库后 state = %q, want open", partial.State)
	}
	if partial.Progress() != "3/4" {
		t.Fatalf("progress = %q, want 3/4", partial.Progress())
	}
	// 出入两侧都动了，各一条流水，source_no 是补货单号。
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 3 {
		t.Fatalf("街级柜 qty = %d, want 3", got)
	}
	if got := f.level(t, f.part.ID, f.hub.ID).Qty; got != 17 {
		t.Fatalf("中心库 qty = %d, want 17", got)
	}
	if got := f.count(t, "mechops_stock_movements"); got != 2 {
		t.Fatalf("流水 = %d 条, want 2（出库侧 + 入库侧）", got)
	}

	final, err := f.repo.ReceiveReplenishment(f.ctx, biz.ReceiveWrite{
		ReplenishmentID: created.ID, Qty: 1, ActorName: "张三",
	})
	if err != nil {
		t.Fatalf("receipt 1: %v", err)
	}
	if final.State != mechops.ReplenishmentStateFulfilled {
		t.Fatalf("state = %q, want fulfilled", final.State)
	}
	if final.FulfilledAt == nil {
		t.Fatal("fulfilled_at 没写上")
	}
	var openKey *string
	if err := f.db.Raw(`SELECT open_key FROM mechops_replenishments WHERE id = ?`, created.ID).
		Scan(&openKey).Error; err != nil {
		t.Fatalf("read open_key: %v", err)
	}
	if openKey != nil {
		t.Fatalf("open_key = %q, want NULL（漏写 NULL 会让该库位永久不能再建补货单）", *openKey)
	}

	// 该库位能重新扫码建单（open_key 释放的端到端证据）。
	again, existing, err := f.repo.OpenReplenishment(f.ctx, biz.OpenReplenishmentWrite{
		ReplCode: "RP-2", PartID: f.part.ID, PartCode: f.part.PartCode,
		ToLocationID: f.柜.ID, FromLocationID: f.hub.ID, RequestedQty: 4,
		LevelID: level.ID, Source: mechops.ReplenishmentSourceKanbanScan,
	})
	if err != nil {
		t.Fatalf("reopen after fulfilled: %v", err)
	}
	if existing || again.ID == created.ID {
		t.Fatalf("关闭后应能建新单，got existing=%v id=%d", existing, again.ID)
	}
}

// TestReceiveRejectsClosedReplenishment：已关闭的单再到货 → ErrReplenishmentClosed。
func TestReceiveRejectsClosedReplenishment(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 0, 1, 1)
	f.addLevel(t, f.part.ID, f.hub.ID, 5, 0, 50)
	created, _, err := f.repo.OpenReplenishment(f.ctx, biz.OpenReplenishmentWrite{
		ReplCode: "RP-1", PartID: f.part.ID, ToLocationID: f.柜.ID,
		FromLocationID: f.hub.ID, RequestedQty: 1, LevelID: level.ID,
		Source: mechops.ReplenishmentSourceKanbanScan,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.repo.ReceiveReplenishment(f.ctx, biz.ReceiveWrite{
		ReplenishmentID: created.ID, Qty: 1,
	}); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	_, err = f.repo.ReceiveReplenishment(f.ctx, biz.ReceiveWrite{ReplenishmentID: created.ID, Qty: 1})
	if !errors.Is(err, biz.ErrReplenishmentClosed) {
		t.Fatalf("关闭后再到货 → %v, want ErrReplenishmentClosed", err)
	}
}

// TestTransferMovesStockAndKeepsNetZero：一次调拨 = 两条流水 + 汇总列不变。
func TestTransferMovesStockAndKeepsNetZero(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.hub.ID, 10, 0, 50)
	f.addLevel(t, f.part.ID, f.柜.ID, 0, 1, 10)
	f.syncStock(t, f.part.ID)

	row, err := f.repo.CreateTransfer(f.ctx, biz.TransferWrite{
		ReplCode: "TR-1", PartID: f.part.ID, PartCode: f.part.PartCode,
		FromLocationID: f.hub.ID, FromCode: f.hub.LocationCode,
		ToLocationID: f.柜.ID, ToCode: f.柜.LocationCode,
		Qty: 4, CreatedBy: 42, ActorName: "张三",
	})
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if row.State != mechops.ReplenishmentStateFulfilled || row.ReceivedQty != 4 {
		t.Fatalf("调拨单 = %+v, want fulfilled / 已到 4", row)
	}
	if got := f.level(t, f.part.ID, f.hub.ID).Qty; got != 6 {
		t.Fatalf("来源 qty = %d, want 6", got)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 4 {
		t.Fatalf("去向 qty = %d, want 4", got)
	}
	var stock int
	_ = f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, f.part.ID).Scan(&stock).Error
	if stock != 10 {
		t.Fatalf("汇总 stock = %d, want 10（搬运不改总量）", stock)
	}
	// 出库 -4 / 入库 +4。
	var out, in int
	_ = f.db.Raw(`SELECT COUNT(*) FROM mechops_stock_movements WHERE movement_type = ?`,
		mechops.MovementTypeReplenishOut).Scan(&out).Error
	_ = f.db.Raw(`SELECT COUNT(*) FROM mechops_stock_movements WHERE movement_type = ?`,
		mechops.MovementTypeReplenishIn).Scan(&in).Error
	if out != 1 || in != 1 {
		t.Fatalf("流水出/入 = %d/%d, want 1/1", out, in)
	}
}

// TestCreateTransferShortageRollsBack：来源不足 → 整单失败，连补货单都不该留下。
func TestCreateTransferShortageRollsBack(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.hub.ID, 1, 0, 50)
	f.addLevel(t, f.part.ID, f.柜.ID, 0, 1, 10)

	_, err := f.repo.CreateTransfer(f.ctx, biz.TransferWrite{
		ReplCode: "TR-1", PartID: f.part.ID,
		FromLocationID: f.hub.ID, ToLocationID: f.柜.ID, Qty: 5,
	})
	var shortage *biz.ShortageError
	if !errors.As(err, &shortage) {
		t.Fatalf("err = %v, want ShortageError", err)
	}
	if got := f.count(t, "mechops_replenishments"); got != 0 {
		t.Fatalf("失败后留下了 %d 条补货单（先建单再搬货，靠事务回滚）", got)
	}
	if got := f.count(t, "mechops_stock_movements"); got != 0 {
		t.Fatalf("失败后留下了 %d 条流水", got)
	}
	if got := f.level(t, f.part.ID, f.hub.ID).Qty; got != 1 {
		t.Fatalf("来源 qty = %d, want 1", got)
	}
}

// ---------------------------------------------------------------------------
// R-37-10 / R-36-4：流水查询与待换回
// ---------------------------------------------------------------------------

// TestStockMovementsFilteredBySourceNo：流水可按来源单号过滤（R-37-10）。
func TestStockMovementsFilteredBySourceNo(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 10, 0, 20)
	f.syncStock(t, f.part.ID)
	if _, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, LocationID: f.柜.ID, Qty: 2},
	)); err != nil {
		t.Fatalf("issue: %v", err)
	}
	rows, total, err := f.repo.ListStockMovements(f.ctx, biz.MovementQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, SourceNo: f.order.OrderNo,
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("按来源单号查到 %d 条, want 1", total)
	}
	if rows[0].MovementType != mechops.MovementTypeIssue || rows[0].DeltaQty != -2 {
		t.Fatalf("流水 = %+v, want issue / -2", rows[0])
	}
	if rows[0].QtyAfter != 8 {
		t.Fatalf("qty_after = %d, want 8", rows[0].QtyAfter)
	}
	if rows[0].PartCode != f.part.PartCode || rows[0].LocationCode != f.柜.LocationCode {
		t.Fatalf("展示列缺失：%+v", rows[0])
	}
	// 按不存在的单号 → 0 条（不是全表）。
	if _, total, _ := f.repo.ListStockMovements(f.ctx, biz.MovementQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, SourceNo: "NO-SUCH",
	}); total != 0 {
		t.Fatalf("不存在的单号查出 %d 条", total)
	}
}

// TestUnreplacedEmergencyLifecycle：应急替代领用 → 待换回清单里出现 →
// 登记换回 → 清单清空。它是 R-36-4 关单门禁的数据侧。
func TestUnreplacedEmergencyLifecycle(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 10)
	f.syncStock(t, f.part.ID)
	due := time.Now().AddDate(0, 0, 7)
	if _, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, LocationID: f.柜.ID, Qty: 2,
			SubstituteForPartID: 999, ReplaceBackDueAt: &due},
	)); err != nil {
		t.Fatalf("issue: %v", err)
	}

	lines, err := f.repo.HasUnreplacedEmergency(f.ctx, f.order.ID)
	if err != nil {
		t.Fatalf("has unreplaced: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("待换回 = %d 条, want 1", len(lines))
	}
	if lines[0].Qty != 2 || lines[0].PartCode != f.part.PartCode {
		t.Fatalf("待换回明细 = %+v, want 2 个 SP-0007", lines[0])
	}
	if lines[0].Overdue {
		t.Fatalf("7 天后的日期不该是逾期：%+v", lines[0])
	}
	// 别的工单不该看到这条。
	if other, _ := f.repo.HasUnreplacedEmergency(f.ctx, f.order.ID+1); len(other) != 0 {
		t.Fatalf("别的工单看到了 %d 条待换回", len(other))
	}

	if _, err := f.repo.MarkReplacedBack(f.ctx, lines[0].MovementID, time.Now()); err != nil {
		t.Fatalf("mark replaced back: %v", err)
	}
	if again, _ := f.repo.HasUnreplacedEmergency(f.ctx, f.order.ID); len(again) != 0 {
		t.Fatalf("换回之后仍有 %d 条待换回", len(again))
	}
	// 幂等：再点一次不报错，日期不被改写。
	first, err := f.repo.MarkReplacedBack(f.ctx, lines[0].MovementID, time.Now())
	if err != nil {
		t.Fatalf("重复登记换回必须幂等，got %v", err)
	}
	if first.ReplacedBackAt == nil {
		t.Fatal("replaced_back_at 读回来是 nil")
	}
	// 不是应急替代领用的流水 → 400（不是"静默成功"）。
	plain := &mechops.StockMovement{
		PartID: f.part.ID, LocationID: f.柜.ID, DeltaQty: -1, QtyAfter: 0,
		MovementType: mechops.MovementTypeIssue,
		SourceType:   mechops.MovementSourceWorkOrder, SourceID: f.order.ID,
	}
	if err := f.db.Create(plain).Error; err != nil {
		t.Fatalf("seed plain movement: %v", err)
	}
	if _, err := f.repo.MarkReplacedBack(f.ctx, plain.ID, time.Now()); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("普通领用登记换回 → %v, want ErrInvalid", err)
	}
}

// ---------------------------------------------------------------------------
// R-37-3 / R-37-1：水位的唯一性与库位的点位冲突（真库上的约束）
// ---------------------------------------------------------------------------

// TestLevelUniquePerPartLocation：(part, location) 只能有一条水位；软删之后
// **能重建**（uk_ssl 末列是 delete_marker 的理由）。
func TestLevelUniquePerPartLocation(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	first := f.addLevel(t, f.part.ID, f.柜.ID, 1, 0, 5)
	if err := f.repo.CreateLevel(f.ctx, &mechops.SpareStockLevel{
		PartID: f.part.ID, LocationID: f.柜.ID, Qty: 2,
	}); !errIsConflict(err) {
		t.Fatalf("重复建水位 → %v, want ErrConflict（uk_ssl）", err)
	}
	if err := f.repo.SetKanban(f.ctx, first.ID, mechops.KanbanStateHalf); err != nil {
		t.Fatalf("set kanban: %v", err)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).KanbanState; got != mechops.KanbanStateHalf {
		t.Fatalf("kanban = %q, want half", got)
	}
	// 软删之后同键必须能重建。
	if err := f.db.Delete(&mechops.SpareStockLevel{}, first.ID).Error; err != nil {
		t.Fatalf("soft delete level: %v", err)
	}
	if err := f.repo.CreateLevel(f.ctx, &mechops.SpareStockLevel{
		PartID: f.part.ID, LocationID: f.柜.ID, Qty: 3,
	}); err != nil {
		t.Fatalf("软删后同键重建必须成立（uk_ssl 末列是 delete_marker），got %v", err)
	}
}

// TestUpstreamLocationFollowsHierarchy：上级库位按 R-37-2 的层级推导。
func TestUpstreamLocationFollowsHierarchy(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	up, err := f.repo.UpstreamLocation(f.ctx, "S01", mechops.LocationTypeCenter)
	if err != nil {
		t.Fatalf("station 的上级: %v", err)
	}
	if up.ID != f.hub.ID {
		t.Fatalf("站级柜的上级 = %s, want 中心库 %s", up.LocationCode, f.hub.LocationCode)
	}
	up, err = f.repo.UpstreamLocation(f.ctx, "S01", mechops.LocationTypeGroup)
	if err != nil {
		t.Fatalf("center 的上级: %v", err)
	}
	if up.ID != f.group.ID {
		t.Fatalf("中心库的上级 = %s, want 集团库 %s", up.LocationCode, f.group.LocationCode)
	}
	// 集团库没有上级。
	if _, err := f.repo.UpstreamLocation(f.ctx, "", ""); !errIsNotFound(err) {
		t.Fatalf("集团库的上级 → %v, want ErrNotFound", err)
	}
	// 没有对应上级时也是 ErrNotFound（由 biz 翻成 400 + "请先建好上级库位"）。
	if _, err := f.repo.UpstreamLocation(f.ctx, "S99", mechops.LocationTypeCenter); !errIsNotFound(err) {
		t.Fatalf("空中心的上级 → %v, want ErrNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// D-3 口径：补货**建议**排除停用/停产件，历史单据照常可见
// ---------------------------------------------------------------------------

// TestOpenReplenishmentsExcludeRetiredParts：D-3 的两半必须在**同一条 SQL** 上
// 分别成立 —— 「只看 open」时排除 `enabled=false` 与 `discontinued_at IS NOT NULL`；
// 不带 state 时照常返回（历史补货记录不能被藏起来）。
//
// 为什么这条只有真库能验：过滤条件里同时有 LEFT JOIN 的 COALESCE 与 NULL 判断，
// fake 写一遍等于把 SQL 抄进测试，抄错了也绿。
func TestOpenReplenishmentsExcludeRetiredParts(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.hub.ID, 20, 0, 50)
	f.addLevel(t, f.part.ID, f.柜.ID, 0, 1, 5)
	retired := &mechops.SparePart{PartCode: "SP-0011", Name: "停产电源", Unit: "个", Enabled: true}
	if err := f.db.Create(retired).Error; err != nil {
		t.Fatalf("seed retired part: %v", err)
	}
	f.addLevel(t, retired.ID, f.柜.ID, 0, 1, 5)

	// 两条 open 需求：一件正常、一件停产。
	for i, partID := range []uint64{f.part.ID, retired.ID} {
		if _, _, err := f.repo.OpenReplenishment(f.ctx, biz.OpenReplenishmentWrite{
			ReplCode: fmt.Sprintf("RP-%d", i+1), PartID: partID,
			ToLocationID: f.柜.ID, FromLocationID: f.hub.ID, RequestedQty: 5,
			Source: mechops.ReplenishmentSourceKanbanScan,
		}); err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
	}
	// 一件停用（enabled=false）、一件停产（discontinued_at 非空）。
	if err := f.db.Model(&mechops.SparePart{}).Where("id = ?", f.part.ID).
		Update("enabled", false).Error; err != nil {
		t.Fatalf("disable part: %v", err)
	}
	now := time.Now()
	if err := f.db.Model(&mechops.SparePart{}).Where("id = ?", retired.ID).
		Update("discontinued_at", now).Error; err != nil {
		t.Fatalf("discontinue part: %v", err)
	}

	suggestions, total, err := f.repo.ListReplenishments(f.ctx, biz.ReplenishmentQuery{
		Page:  biz.Page{Page: 1, PageSize: 20},
		State: mechops.ReplenishmentStateOpen, ExcludeRetiredParts: true,
	})
	if err != nil {
		t.Fatalf("list suggestions: %v", err)
	}
	if total != 0 || len(suggestions) != 0 {
		t.Fatalf("补货建议 = %d 条, want 0（停用与停产件都不该出现在「该补什么」里）", total)
	}

	// 历史（不带 state）照常可见 —— 那两条需求仍然是真实发生过的履约事实。
	history, total, err := f.repo.ListReplenishments(f.ctx, biz.ReplenishmentQuery{
		Page: biz.Page{Page: 1, PageSize: 20},
	})
	if err != nil {
		t.Fatalf("list history: %v", err)
	}
	if total != 2 || len(history) != 2 {
		t.Fatalf("历史补货单 = %d 条, want 2（停用/停产不该让历史消失）", total)
	}
}

// ---------------------------------------------------------------------------
// D-2：改造确认的留痕（R-36-5"工单内须留改造记录"）
// ---------------------------------------------------------------------------

// TestIssueEventNoteRecordsAdaptedConfirm：`confirm_adapted` 是调用方自报的
// 布尔，写路径**不能把它丢掉** —— 否则"这次需要改造的替代是谁点的头"在流水、
// 事件、审计三处都查不到，而 PRD 的验收原文是"工单内须留改造记录"。
//
// 落点是事件 Note（不新增列）：事件链是"这次维修发生了什么"的唯一时间线。
// payload 一个字节都不动 —— 它是 T-55 聚合器的对外契约。
func TestIssueEventNoteRecordsAdaptedConfirm(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 10)
	f.syncStock(t, f.part.ID)

	due := time.Now().AddDate(0, 0, 7)
	_, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, LocationID: f.柜.ID, Qty: 1,
			SubstituteForPartID: 999, ConfirmAdapted: true, Note: "加装转接件"},
		biz.IssueLine{LineNo: 2, PartID: f.part.ID, LocationID: f.柜.ID, Qty: 1,
			SubstituteForPartID: 999, ReplaceBackDueAt: &due},
	))
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	events, _, err := f.repo.ListStockMovements(f.ctx, biz.MovementQuery{
		Page: biz.Page{Page: 1, PageSize: 10}, SourceNo: f.order.OrderNo,
	})
	if err != nil || len(events) != 2 {
		t.Fatalf("流水 = %d 条 (err=%v), want 2", len(events), err)
	}
	var confirmed, plain mechops.WorkOrderEvent
	for _, mv := range events {
		var ev mechops.WorkOrderEvent
		if err := f.db.Where("id = ?", *mv.WorkOrderEventID).First(&ev).Error; err != nil {
			t.Fatalf("read event: %v", err)
		}
		// 用 payload 里的数量区分两行（第 1 行是确认过的那条）。
		if mv.QtyAfter == 4 {
			confirmed = ev
		} else {
			plain = ev
		}
	}
	if !strings.Contains(confirmed.Note, "需改造") || !strings.Contains(confirmed.Note, "确认") {
		t.Fatalf("确认过的那一行事件 Note = %q, want 含「需改造」+「确认」"+
			"（R-36-5「工单内须留改造记录」）", confirmed.Note)
	}
	if !strings.Contains(confirmed.Note, "张三") {
		t.Fatalf("事件 Note = %q, want 含确认人姓名（谁点的头要能追）", confirmed.Note)
	}
	if !strings.Contains(confirmed.Note, "加装转接件") {
		t.Fatalf("事件 Note = %q, want 保留行备注（两件事都要在）", confirmed.Note)
	}
	if strings.Contains(plain.Note, "确认") {
		t.Fatalf("没确认的那一行不该出现「确认」：%q（写错行比不写更糟）", plain.Note)
	}
	// payload 形状不变：加了字段就会让 T-55 的聚合器炸或静默漏算。
	if strings.Contains(confirmed.PayloadJSON, "confirm") {
		t.Fatalf("payload 被加了字段：%s（它是 T-55 的对外契约）", confirmed.PayloadJSON)
	}
}

// ---------------------------------------------------------------------------
// D-5：水位投影 fail-closed（主数据被物理删除时不许兜成"启用"）
// ---------------------------------------------------------------------------

// TestLevelProjectionFailsClosedWhenPartIsGone：主数据被**物理**删除后，
// LEFT JOIN 不上、所有列都是 NULL —— 此时 `COALESCE(p.enabled, 1)` 会把一件
// 不存在的备件投影成"启用在用"（406fdccd 把绑定/替代投影改成 fail-closed，
// 这里是同一模式的残留）。
//
// 水位行本身**仍然返回**：它携带的数量是真实存在的实物账，藏起来只会造出
// 无法解释的账实差异。三个标志分开说三件事：删除 / 停用 / 停产。
func TestLevelProjectionFailsClosedWhenPartIsGone(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 3, 0, 10)

	// 物理删除（不是软删）：软删时 LEFT JOIN 仍能 join 上，走的是 part_deleted=true。
	if err := f.db.Exec(`DELETE FROM mechops_spare_parts WHERE id = ?`, f.part.ID).Error; err != nil {
		t.Fatalf("hard delete part: %v", err)
	}

	rows, total, err := f.repo.ListLevels(f.ctx, biz.LevelQuery{
		Page: biz.Page{Page: 1, PageSize: 10}, PartID: f.part.ID,
	})
	if err != nil {
		t.Fatalf("list levels: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("水位 = %d 行, want 1（数量是真实账，不能因为主数据没了就消失）", total)
	}
	row := rows[0]
	if row.ID != level.ID {
		t.Fatalf("水位 id = %d, want %d", row.ID, level.ID)
	}
	if row.PartEnabled {
		t.Fatal("主数据已被删除却投影成 part_enabled=true（fail-open）")
	}
	if !row.PartDeleted {
		t.Fatal("part_deleted = false：前端没法区分「备件还在、只是停用」与「备件已经没了」")
	}
	if row.Qty != 3 {
		t.Fatalf("qty = %d, want 3（数量必须照实给）", row.Qty)
	}

	// 软删是另一条：能 join 上，但 delete_marker 非 0 也要判死。
	if err := f.db.Model(&mechops.SparePart{}).Where("id = ?", f.part.ID).
		Update("delete_marker", time.Now().UnixMilli()).Error; err != nil {
		t.Fatalf("soft delete marker: %v", err)
	}
	soft, _, err := f.repo.ListLevels(f.ctx, biz.LevelQuery{
		Page: biz.Page{Page: 1, PageSize: 10}, PartID: f.part.ID,
	})
	if err != nil || len(soft) != 1 {
		t.Fatalf("软删后水位 = %d 行 (err=%v)", len(soft), err)
	}
	if !soft[0].PartDeleted {
		t.Fatal("软删的备件 part_deleted = false（delete_marker 没被算进去）")
	}
}
