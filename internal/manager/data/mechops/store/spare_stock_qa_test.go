package store

// ---------------------------------------------------------------------------
// T-37 独立复验补测（QA 第二轮，2026-12-13）
//
// 这份文件只补**既有用例断言不到、但验收原文要求**的四处，不改生产代码：
//
//	① 短缺明细必须点到**真正扣不动的那一行**（同件同柜重复出现时，
//	   "把本事务已扣的加回去"会让那一行从明细里消失 → 409 的 details 为空）；
//	② `work_order_event_id` 的回填要**逐条对得上自己那条事件**，不是"非空计数
//	   为 2"——原来的断言藏在一条混装用例里，重构时最容易被顺手删掉；
//	③ `open_key` 的释放要覆盖**一次到货即达标**（不走部分入库）与**超量到货**；
//	④ R-37-2 的"车载 ← 所属中心库"是**同中心**约束，既有用例只验了站级柜。
//
// 另有两条补强：调拨的 from==to 防御、R-37-9 的 drift 可观测性（重算的诊断半）。
// ---------------------------------------------------------------------------

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaBool 造一个 bool 指针（MovementQuery.Unreplaced 是 *bool：缺省与 false 不同）。
func qaBool(v bool) *bool { return &v }

// ---------------------------------------------------------------------------
// ① R-37-5：短缺明细必须点到真正失败的那一行
// ---------------------------------------------------------------------------

// TestIssueShortageNamesTheFailingLineWhenAPartRepeats 是一条**验收级**用例：
// 同一次领用里，同一个「备件 + 库位」出现两次（各有各的备注/替代原因，业务上
// 完全可能），两行合计超过库存，但**每一行单看都不超**。
//
// 期望（PRD R-37-5 原文"哪一行、要几个、只剩几个、差几个"）：
//
//	第 2 行要 5 个、扣完第 1 行只剩 3 个、差 2 个
//
// 现在的实现会把本事务已经扣掉的加回去（available = 3 + 2 = 5），于是
// `available >= requested` 成立 → 这一行被当成"本身够、缺的是别的行"跳过，
// 最终 ShortageError.Lines 为空：409 里既没有行号也没有两个可行动作（R-C-3）。
//
// 所以本用例是**缺陷的可执行复现**（红），不是回归保护。
func TestIssueShortageNamesTheFailingLineWhenAPartRepeats(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 10)
	f.syncStock(t, f.part.ID)

	_, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 2},
		biz.IssueLine{LineNo: 2, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 5},
	))
	var shortage *biz.ShortageError
	if !errors.As(err, &shortage) {
		t.Fatalf("err = %v, want *biz.ShortageError（5 个里领 7 个必须整单失败）", err)
	}
	if len(shortage.Lines) != 1 {
		t.Fatalf("短缺明细 = %d 行, want 1：第 2 行是这次失败的**唯一**原因，"+
			"明细为空等于告诉用户「库存不足」却不说是哪一行（PRD R-37-5）", len(shortage.Lines))
	}
	line := shortage.Lines[0]
	if line.LineNo != 2 {
		t.Fatalf("短缺明细指向第 %d 行, want 第 2 行", line.LineNo)
	}
	if line.QtyRequested != 5 || line.QtyAvailable != 3 || line.QtyShortage != 2 {
		t.Fatalf("第 2 行明细 = 要 %d / 剩 %d / 差 %d, want 要 5 / 剩 3 / 差 2"+
			"（剩 3 才是他当时能领到的数；把已扣的 2 个加回去得到 5 会让「差」变成 0）",
			line.QtyRequested, line.QtyAvailable, line.QtyShortage)
	}
	detail, ok := shortage.ErrorDetail().(biz.ShortageDetail)
	if !ok {
		t.Fatalf("ErrorDetail 类型 = %T", shortage.ErrorDetail())
	}
	if len(detail.Actions) != 2 {
		t.Fatalf("details.actions = %d 条, want 2（改数量 / 去补货，R-C-3）", len(detail.Actions))
	}

	// 整单未生效：库存与流水都没有被这 7 个的尝试改动过。
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 5 {
		t.Fatalf("qty = %d, want 5（失败后与提交前一致）", got)
	}
	if got := f.count(t, "mechops_stock_movements"); got != 0 {
		t.Fatalf("流水 = %d 条, want 0", got)
	}
}

// ---------------------------------------------------------------------------
// ② R-37-6 / Q-9：每条流水必须回填**自己那一条**事件
// ---------------------------------------------------------------------------

// TestIssueLinksEachMovementToItsOwnEvent 把"回填 work_order_event_id"这条
// 断言从混装用例里独立出来，并加严到"对得上自己那条事件"：
//
//	movement_i.work_order_event_id == event_i.id
//	event_i.payload = {spare_part_id, qty, location_id} 与本行一致
//	两张表都没有孤儿行（movements 无 NULL 回填、events 无未挂流水的 part_issued）
//
// 为什么值得一条独立用例：漏回填**不报错**，症状是工单详情把"已扣减"标成
// "库存启用前未扣减"（Q-9 唯一的判据就是这一列）。这种"静默降级"必须有
// 一条有名字的用例盯着，而不是藏在"零差额"那条大用例的尾部。
func TestIssueLinksEachMovementToItsOwnEvent(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 9, 0, 10)
	other := &mechops.SparePart{PartCode: "SP-0009", Name: "通用电源", Unit: "个", Enabled: true}
	if err := f.db.Create(other).Error; err != nil {
		t.Fatalf("seed other part: %v", err)
	}
	f.addLevel(t, other.ID, f.柜.ID, 4, 0, 10)
	f.syncStock(t, f.part.ID)
	f.syncStock(t, other.ID)

	res, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 2},
		biz.IssueLine{LineNo: 2, PartID: other.ID, PartCode: other.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 3},
	))
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	// 流水按 id 升序即请求序。
	rows, total, err := f.repo.ListStockMovements(f.ctx, biz.MovementQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, SourceNo: f.order.OrderNo,
	})
	if err != nil {
		t.Fatalf("list movements: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("流水 = %d 条, want 2（每行一条）", total)
	}
	if len(res.Events) != 2 {
		t.Fatalf("事件 = %d 条, want 2", len(res.Events))
	}
	for i, mv := range rows {
		if mv.WorkOrderEventID == nil {
			t.Fatalf("第 %d 条流水的 work_order_event_id 是 NULL：工单详情会把这次领用"+
				"标成「库存启用前未扣减」（Q-9）", i+1)
		}
		// 逐条对：第 i 条流水挂的必须是第 i 条事件，且 payload 与本行一致。
		var ev mechops.WorkOrderEvent
		if err := f.db.Where("id = ?", *mv.WorkOrderEventID).First(&ev).Error; err != nil {
			t.Fatalf("第 %d 条流水指向的事件读不出来：%v", i+1, err)
		}
		if ev.EventType != mechops.WOEventPartIssued {
			t.Fatalf("第 %d 条流水挂的事件类型 = %q, want part_issued", i+1, ev.EventType)
		}
		if ev.OrderID != f.order.ID {
			t.Fatalf("第 %d 条流水挂的事件属于工单 %d, want %d", i+1, ev.OrderID, f.order.ID)
		}
		if want := fmt.Sprintf(`{"spare_part_id":%d,"qty":%d,"location_id":%d}`,
			mv.PartID, -mv.DeltaQty, mv.LocationID); ev.PayloadJSON != want {
			t.Fatalf("第 %d 条流水挂的事件 payload = %s, want %s（挂错了行）",
				i+1, ev.PayloadJSON, want)
		}
	}
	// 没有孤儿：movements 全带回填，events 全被一条流水引用。
	var orphanMoves, orphanEvents int
	_ = f.db.Raw(`SELECT COUNT(*) FROM mechops_stock_movements
		WHERE movement_type = 'issue' AND work_order_event_id IS NULL`).Scan(&orphanMoves).Error
	_ = f.db.Raw(`SELECT COUNT(*) FROM mechops_work_order_events e
		WHERE e.event_type = 'part_issued'
		  AND NOT EXISTS (SELECT 1 FROM mechops_stock_movements m WHERE m.work_order_event_id = e.id)`).
		Scan(&orphanEvents).Error
	if orphanMoves != 0 || orphanEvents != 0 {
		t.Fatalf("孤儿行：未回填的流水 %d 条 / 未被引用的 part_issued 事件 %d 条", orphanMoves, orphanEvents)
	}
}

// ---------------------------------------------------------------------------
// ③ R-37-8 / 设计 R-9：open_key 的两条关闭路径
// ---------------------------------------------------------------------------

// TestOneShotReceiptReleasesOpenKey：**一次到货就达标**（不走部分入库）与
// **超量到货**都必须把 open_key 置 NULL，否则该库位永久不能再扫码建单，
// 而症状只是"扫码没反应"（设计 §9 R-9）。
//
// 既有用例 TestReceivePartialThenFulfilledAndReopens 走的是"先 3 后 1"，
// 两条关闭分支共用同一段代码，但"共用"是会变的 —— 这条把另一条入口也钉住。
func TestOneShotReceiptReleasesOpenKey(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	level := f.addLevel(t, f.part.ID, f.柜.ID, 0, 0, 4)
	f.addLevel(t, f.part.ID, f.hub.ID, 30, 0, 50)
	f.syncStock(t, f.part.ID)

	open := func(code string) *biz.ReplenishmentRow {
		t.Helper()
		row, _, err := f.repo.OpenReplenishment(f.ctx, biz.OpenReplenishmentWrite{
			ReplCode: code, PartID: f.part.ID, ToLocationID: f.柜.ID,
			FromLocationID: f.hub.ID, RequestedQty: 4, LevelID: level.ID,
			Source: mechops.ReplenishmentSourceKanbanScan,
		})
		if err != nil {
			t.Fatalf("open %s: %v", code, err)
		}
		return row
	}
	openKeyOf := func(id uint64) *string {
		t.Helper()
		var key *string
		if err := f.db.Raw(`SELECT open_key FROM mechops_replenishments WHERE id = ?`, id).
			Scan(&key).Error; err != nil {
			t.Fatalf("read open_key: %v", err)
		}
		return key
	}

	// 一：一次到货 4/4 → 直接 fulfilled。
	first := open("RP-1")
	if row, err := f.repo.ReceiveReplenishment(f.ctx, biz.ReceiveWrite{
		ReplenishmentID: first.ID, Qty: 4,
	}); err != nil {
		t.Fatalf("receipt 4: %v", err)
	} else if row.State != mechops.ReplenishmentStateFulfilled {
		t.Fatalf("一次到货 4/4 后 state = %q, want fulfilled", row.State)
	}
	if key := openKeyOf(first.ID); key != nil {
		t.Fatalf("一次到货达标后 open_key = %q, want NULL（不置 NULL 该库位永久不能再建单）", *key)
	}
	if _, existing, err := f.repo.OpenReplenishment(f.ctx, biz.OpenReplenishmentWrite{
		ReplCode: "RP-2", PartID: f.part.ID, ToLocationID: f.柜.ID,
		FromLocationID: f.hub.ID, RequestedQty: 4, LevelID: level.ID,
		Source: mechops.ReplenishmentSourceKanbanScan,
	}); err != nil || existing {
		t.Fatalf("关闭后重新扫码：err=%v existing=%v, want 新建一条", err, existing)
	}

	// 二：超量到货（要 4 到 6）→ 也是 fulfilled，open_key 也要 NULL。
	second := open("RP-3")
	row, err := f.repo.ReceiveReplenishment(f.ctx, biz.ReceiveWrite{
		ReplenishmentID: second.ID, Qty: 6,
	})
	if err != nil {
		t.Fatalf("receipt 6: %v", err)
	}
	if row.State != mechops.ReplenishmentStateFulfilled {
		t.Fatalf("超量到货后 state = %q, want fulfilled", row.State)
	}
	if row.Progress() != "6/4" {
		t.Fatalf("progress = %q, want 6/4（照实显示超收，不改分母）", row.Progress())
	}
	if key := openKeyOf(second.ID); key != nil {
		t.Fatalf("超量到货后 open_key = %q, want NULL", *key)
	}
}

// ---------------------------------------------------------------------------
// ④ R-37-2：车载 ← **所属**中心库
// ---------------------------------------------------------------------------

// TestVehicleUpstreamIsCenterOfItsOwnSection：车载的上级是**本中心**的中心库，
// 不是"随便哪个中心库"。既有用例只覆盖了站级柜，而车载是四类库里唯一
// "跟着人跑、但补给仍归本中心"的一类。
func TestVehicleUpstreamIsCenterOfItsOwnSection(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	second := &mechops.StockLocation{
		LocationCode: "LOC-S02-C", LocationType: mechops.LocationTypeCenter,
		SectionCode: "S02", Name: "S02 中心库", Enabled: true, Dom: p1TestDom,
	}
	if err := f.db.Create(second).Error; err != nil {
		t.Fatalf("seed S02 hub: %v", err)
	}
	van := &mechops.StockLocation{
		LocationCode: "LOC-S01-VAN", LocationType: mechops.LocationTypeVehicle,
		SectionCode: "S01", Name: "S01 工程车", Enabled: true, Dom: p1TestDom,
	}
	if err := f.db.Create(van).Error; err != nil {
		t.Fatalf("seed vehicle: %v", err)
	}

	up, err := f.repo.UpstreamLocation(f.ctx, van.SectionCode, mechops.LocationTypeCenter)
	if err != nil {
		t.Fatalf("车载的上级: %v", err)
	}
	if up.ID != f.hub.ID {
		t.Fatalf("S01 车载的上级 = %s（中心 %q）, want S01 中心库 %s",
			up.LocationCode, up.SectionCode, f.hub.LocationCode)
	}
	// 反向证据：S02 的上级确实是另一台，说明上面那条不是因为"只有一个候选"而绿。
	if up2, err := f.repo.UpstreamLocation(f.ctx, "S02", mechops.LocationTypeCenter); err != nil {
		t.Fatalf("S02 的上级: %v", err)
	} else if up2.ID != second.ID {
		t.Fatalf("S02 的上级 = %s, want %s", up2.LocationCode, second.LocationCode)
	}
}

// ---------------------------------------------------------------------------
// 补强：调拨的 from == to 防御；R-37-9 的 drift 可观测性
// ---------------------------------------------------------------------------

// TestTransferRejectsIdenticalLocations：来源与去向相同 → 400，且一条流水都
// 不写（两条方向相反、数量相同的流水会让"这个月发了多少"翻倍）。
func TestTransferRejectsIdenticalLocations(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 5, 0, 10)
	if _, err := f.repo.CreateTransfer(f.ctx, biz.TransferWrite{
		ReplCode: "TR-1", PartID: f.part.ID,
		FromLocationID: f.柜.ID, ToLocationID: f.柜.ID, Qty: 1,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("from == to → %v, want ErrInvalid", err)
	}
	if got := f.count(t, "mechops_stock_movements"); got != 0 {
		t.Fatalf("流水 = %d 条, want 0", got)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 5 {
		t.Fatalf("qty = %d, want 5", got)
	}
}

// TestStockMismatchReportsPreexistingDrift：汇总列在领用前就已经漂了（模拟
// 存量对账的中间态）时，成功响应里的 stock_mismatch 必须**如实报出差额**，
// 而不是被事务里的重算悄悄抹平。
//
// 这是 R-37-9 的诊断半：差额为 0 是"没漂"的证明，差额非 0 是"该去重算"的
// 信号。两者都要求这个数字在同一个快照里算出来（并发下才不会把"账漂了"
// 与"别人刚好也在领"混成一个数）。
func TestStockMismatchReportsPreexistingDrift(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 6, 0, 10)
	f.syncStock(t, f.part.ID)
	// 人为把汇总列改到 10（漂 +4），模拟"明细改了、缓存没跟上"。
	if err := f.db.Model(&mechops.SparePart{}).Where("id = ?", f.part.ID).
		Update("stock", 10).Error; err != nil {
		t.Fatalf("inject drift: %v", err)
	}

	res, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 2},
	))
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if got := res.StockMismatch[f.part.ID]; got != 4 {
		t.Fatalf("stock_mismatch = %d, want 4（既有差额必须留在那里等重算；"+
			"报 0 等于把账漂了这件事藏起来）", got)
	}
	var stock int
	_ = f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, f.part.ID).Scan(&stock).Error
	if stock != 8 {
		t.Fatalf("汇总 stock = %d, want 8（10 - 2：领用只动领走的数量，不替漂移做平账）", stock)
	}
	if got := f.level(t, f.part.ID, f.柜.ID).Qty; got != 4 {
		t.Fatalf("库位 qty = %d, want 4", got)
	}
}

// TestUnreplacedFilterSelectsOnlyEmergencyIssues：`?unreplaced=true` 是
// R-36-4「待换回待办」的唯一查询入口，它必须只命中"登记了预计换回日期且
// 尚未换回"的**领用**流水；`unreplaced=false` 是它的补集（换成 0 条或 2 条
// 都说明布尔被当成了"忽略"）。
func TestUnreplacedFilterSelectsOnlyEmergencyIssues(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 10, 0, 20)
	f.syncStock(t, f.part.ID)

	// 普通领用 1 个。
	if _, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 1},
	)); err != nil {
		t.Fatalf("plain issue: %v", err)
	}
	// 应急替代领用 2 个（带换回日期）。
	due := f.order.CreatedAt.AddDate(0, 0, 7)
	if _, err := f.repo.IssueParts(f.ctx, f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 2,
			SubstituteForPartID: 999, ReplaceBackDueAt: &due},
	)); err != nil {
		t.Fatalf("emergency issue: %v", err)
	}

	todo, total, err := f.repo.ListStockMovements(f.ctx, biz.MovementQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Unreplaced: qaBool(true),
	})
	if err != nil {
		t.Fatalf("list unreplaced: %v", err)
	}
	if total != 1 || len(todo) != 1 {
		t.Fatalf("待换回 = %d 条, want 1（只有带换回日期的那条）", total)
	}
	if todo[0].ReplaceBackDueAt == nil || todo[0].DeltaQty != -2 {
		t.Fatalf("待换回行 = %+v, want 数量 2 且带预计换回日期", todo[0])
	}

	rest, total, err := f.repo.ListStockMovements(f.ctx, biz.MovementQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Unreplaced: qaBool(false),
	})
	if err != nil {
		t.Fatalf("list complement: %v", err)
	}
	if total != 1 || len(rest) != 1 || rest[0].DeltaQty != -1 {
		t.Fatalf("补集 = %d 条（%+v）, want 恰好那条普通领用", total, rest)
	}

	// 换回之后：待换回清零，补集变成 2 条。
	lines, err := f.repo.HasUnreplacedEmergency(f.ctx, f.order.ID)
	if err != nil || len(lines) != 1 {
		t.Fatalf("HasUnreplacedEmergency = %d 条 (err=%v), want 1", len(lines), err)
	}
	if _, err := f.repo.MarkReplacedBack(f.ctx, lines[0].MovementID, lines[0].DueAt); err != nil {
		t.Fatalf("mark replaced back: %v", err)
	}
	if _, total, _ := f.repo.ListStockMovements(f.ctx, biz.MovementQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Unreplaced: qaBool(true),
	}); total != 0 {
		t.Fatalf("换回后待换回 = %d 条, want 0", total)
	}
	if _, total, _ := f.repo.ListStockMovements(f.ctx, biz.MovementQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Unreplaced: qaBool(false),
	}); total != 2 {
		t.Fatalf("换回后补集 = %d 条, want 2", total)
	}
}

// TestBelowMinFilterAgreesWithLowFlag：`?below_min=` 的 SQL 谓词与
// `LevelRow.ComputeLow` 是**同一规则的两份实现**（一份在 SQL、一份在 Go），
// 两边必须给同一个答案 —— 否则「列表筛出来的行」与「行上的黄标」会互相打脸。
//
// 三行覆盖三条边界：
//
//	A: qty 1 / min 2  → 低于下限（true 侧）
//	B: qty 0 / min 0  → 没设下限，**不是**低于下限（这条 SQL 里漏写就是事故）
//	C: qty 5 / min 2  → 正常
//
// 附带验 R-37-3 的红标数据半：停产件的水位照常列出，但带 discontinued=true。
func TestBelowMinFilterAgreesWithLowFlag(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	a := f.addLevel(t, f.part.ID, f.柜.ID, 1, 2, 10)
	b := f.addLevel(t, f.part.ID, f.hub.ID, 0, 0, 10)
	c := f.addLevel(t, f.part.ID, f.group.ID, 5, 2, 10)
	now := time.Now()
	if err := f.db.Model(&mechops.SparePart{}).Where("id = ?", f.part.ID).
		Update("discontinued_at", now).Error; err != nil {
		t.Fatalf("mark discontinued: %v", err)
	}

	page := biz.Page{Page: 1, PageSize: 20}
	low, total, err := f.repo.ListLevels(f.ctx, biz.LevelQuery{
		Page: page, BelowMin: qaBool(true),
	})
	if err != nil {
		t.Fatalf("list below_min: %v", err)
	}
	if total != 1 || len(low) != 1 || low[0].ID != a.ID {
		t.Fatalf("below_min=true → %d 条 %+v, want 只有水位 #%d（min=0 的那行不算）",
			total, low, a.ID)
	}
	if !low[0].ComputeLow() {
		t.Fatal("SQL 筛出了它，ComputeLow 却说不是：两份实现已经不一致")
	}

	rest, total, err := f.repo.ListLevels(f.ctx, biz.LevelQuery{
		Page: page, BelowMin: qaBool(false),
	})
	if err != nil {
		t.Fatalf("list complement: %v", err)
	}
	got := map[uint64]bool{}
	for _, row := range rest {
		got[row.ID] = true
	}
	if total != 2 || !got[b.ID] || !got[c.ID] {
		t.Fatalf("below_min=false → %d 条 %+v, want 水位 #%d 与 #%d", total, got, b.ID, c.ID)
	}

	// 红标的数据半：停产件仍出现在明细里（数量是真实存在的账），并带标记。
	all, _, err := f.repo.ListLevels(f.ctx, biz.LevelQuery{Page: page})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("水位 = %d 行, want 3（停产不该让明细消失）", len(all))
	}
	for _, row := range all {
		if !row.Discontinued {
			t.Fatalf("水位 #%d 的 discontinued = false，停产件的红标会丢", row.ID)
		}
	}
}

// TestLocationCodeIsUnique：库位编码唯一（R-37-1 原文"重复 → 409"），且软删
// 之后**能重建**（uk_sl_code 末列是 delete_marker）。
//
// 后半条不是凑数：编码是扫码与领用的业务键。若唯一索引只含 location_code，
// 一个建错的库位被停用/删掉之后就永远占着那个编码，现场只能改用 "LOC-01-1"
// 这种"看着像同一个"的编码，而历史单据再也对不上。
func TestLocationCodeIsUnique(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	dup := &mechops.StockLocation{
		LocationCode: f.柜.LocationCode, LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "同名柜子", Enabled: true, Dom: p1TestDom,
	}
	if err := f.repo.CreateLocation(f.ctx, dup); !errIsConflict(err) {
		t.Fatalf("重复编码建库位 → %v, want ErrConflict（uk_sl_code）", err)
	}

	if err := f.db.Delete(&mechops.StockLocation{}, f.柜.ID).Error; err != nil {
		t.Fatalf("soft delete location: %v", err)
	}
	again := &mechops.StockLocation{
		LocationCode: f.柜.LocationCode, LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "重开的同名柜子", Enabled: true, Dom: p1TestDom,
	}
	if err := f.repo.CreateLocation(f.ctx, again); err != nil {
		t.Fatalf("软删后同编码重建必须成立（uk_sl_code 末列是 delete_marker），got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 第二轮复验：修复后新增/变更的行为（D-2 改造记录 / D-5 软删投影）
// ---------------------------------------------------------------------------

// TestAdaptedConfirmIsRecordedInEventNote：R-36-5「工单内须留改造记录」的落点
// 是**事件 Note**（不新增列）。这条钉住三件事：
//
//	① 确认过的行，事件 Note 里必须出现「需改造」替代件经 <谁> 确认；
//	② 没确认的行**不能**出现这句话（否则整条时间线都在声称改造过）；
//	③ 响应逐行回显 confirm_adapted，审计与前端才能指出"哪一行需要改造"。
func TestAdaptedConfirmIsRecordedInEventNote(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 9, 0, 10)
	other := &mechops.SparePart{PartCode: "SP-0009", Name: "通用电源", Unit: "个", Enabled: true}
	if err := f.db.Create(other).Error; err != nil {
		t.Fatalf("seed other part: %v", err)
	}
	f.addLevel(t, other.ID, f.柜.ID, 5, 0, 10)
	f.syncStock(t, f.part.ID)
	f.syncStock(t, other.ID)

	w := f.issueWrite(
		biz.IssueLine{LineNo: 1, PartID: f.part.ID, PartCode: f.part.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 1,
			SubstituteForPartID: 999, ConfirmAdapted: true, Note: "原型号无货，加装转接件"},
		biz.IssueLine{LineNo: 2, PartID: other.ID, PartCode: other.PartCode,
			LocationID: f.柜.ID, LocationCode: f.柜.LocationCode, Qty: 2},
	)
	w.Note = "换整套电源"
	res, err := f.repo.IssueParts(f.ctx, w)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if !res.Lines[0].ConfirmAdapted || res.Lines[1].ConfirmAdapted {
		t.Fatalf("响应回显 = %v/%v, want true/false（只回显确认过的那一行）",
			res.Lines[0].ConfirmAdapted, res.Lines[1].ConfirmAdapted)
	}
	confirmed, plain := res.Events[0], res.Events[1]
	for _, want := range []string{"换整套电源", "原型号无货", "「需改造」替代件经 张三 确认"} {
		if !strings.Contains(confirmed.Note, want) {
			t.Fatalf("确认行的事件 Note 缺 %q：%s", want, confirmed.Note)
		}
	}
	if strings.Contains(plain.Note, "需改造") {
		t.Fatalf("未确认的普通行也被写上了改造记录：%q", plain.Note)
	}
	if plain.Note != "换整套电源" {
		t.Fatalf("普通行 Note = %q, want 只带整单备注", plain.Note)
	}
}

// TestSoftDeletedPartLevelIsFlaggedNotHidden：D-5 —— 备件主数据被删（软删或
// 物理删）时，水位行**照常返回**（它携带的是真实实物账），但必须能被标成
// 「这件备件已经没有了」，而不是被 COALESCE 兜成"启用在用"。
func TestSoftDeletedPartLevelIsFlaggedNotHidden(t *testing.T) {
	t.Parallel()
	f := newStockFixture(t)
	f.addLevel(t, f.part.ID, f.柜.ID, 2, 0, 10)

	if err := f.db.Delete(&mechops.SparePart{}, f.part.ID).Error; err != nil {
		t.Fatalf("soft delete part: %v", err)
	}
	rows, total, err := f.repo.ListLevels(f.ctx, biz.LevelQuery{Page: biz.Page{Page: 1, PageSize: 20}})
	if err != nil {
		t.Fatalf("list levels: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("水位 = %d 条, want 1（实物账不能因为主数据删了而消失）", total)
	}
	row := rows[0]
	if !row.PartDeleted {
		t.Fatal("part_deleted = false：软删的备件被投影成「还在」，与 406fdccd 的 fail-closed 口径相反")
	}
	// PartEnabled 是**主数据列的原值**，与 PartDeleted 是两个独立事实
	//（端口注释里的三态：停产 / 停用 / 删除）。软删的行还在，enabled 照实读，
	// 由前端把"已删除"画在上面 —— 这里**不**要求它变 false，否则就变成
	// "用 liveness 改写一个业务字段的自述"。真正必须 fail-closed 的是下面
	// 物理删（p.id IS NULL）那一半。
	if row.Qty != 2 {
		t.Fatalf("qty = %d, want 2", row.Qty)
	}

	// 物理删（历史数据/运维手删）：LEFT JOIN 不上，同样必须 fail-closed。
	if err := f.db.Unscoped().Delete(&mechops.SparePart{}, f.part.ID).Error; err != nil {
		t.Fatalf("hard delete part: %v", err)
	}
	rows, _, err = f.repo.ListLevels(f.ctx, biz.LevelQuery{Page: biz.Page{Page: 1, PageSize: 20}})
	if err != nil {
		t.Fatalf("list after hard delete: %v", err)
	}
	if len(rows) != 1 || !rows[0].PartDeleted || rows[0].PartEnabled {
		t.Fatalf("物理删后投影 = %+v, want 仍返回且 part_deleted=true / part_enabled=false", rows)
	}
}
