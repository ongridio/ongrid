package mechops

// ---------------------------------------------------------------------------
// T-37 独立复验补测（QA 第二轮）：R-37-4 的两条前置校验 + R-37-2 的车载链条
//
// 补的是"验收原文点名、但既有用例没覆盖"的三条：
//
//	① 工单已取消 → 409（R-37-4 原文；既有用例只验了跨中心与越权）
//	② 领用人与工单不同中心 → 403（R-37-4；本项目用 dom 表达"中心"，
//	   与 T-55 的 requireDomain 同一口径）
//	③ 车载 ← **所属**中心库（R-37-2；既有用例只验了站级柜）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestIssueRejectsCancelledOrder：已取消的工单不能再领件（R-37-4 → 409）。
//
// 为什么这条重要：领用真的扣库存了。挂到一张永远不会被结算的单上，库存少了、
// 成本却没有归属 —— 事后只能靠流水逐条找回来。
func TestIssueRejectsCancelledOrder(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	h.order.Status = mechops.OrderCancelled

	_, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	})
	if !isErrConflicts(err) {
		t.Fatalf("已取消的工单领件 → %v, want ErrConflict（409）", err)
	}
	if h.stock.issueCalls != 0 {
		t.Fatalf("被拒绝的请求不该调存储层，got %d 次", h.stock.issueCalls)
	}
	if got := h.stock.level(7, 3).Qty; got != 5 {
		t.Fatalf("qty = %d, want 5（拒绝必须发生在扣减之前）", got)
	}
}

// TestIssueRejectsActorFromAnotherDom：领用人与工单不在同一个中心 → 403
// （R-37-4 原文"领用人与工单不同中心 → 403"）。
//
// 本项目用 `dom` 表达"中心"（与 T-55 的 requireDomain 同一口径）：403 而不是
// 409 —— 他能领件（有 orders:write），缺的是"这张单是不是他能动的"。
func TestIssueRejectsActorFromAnotherDom(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	// 非超管、只带 dom:2 的身份。
	otherSection := Scope{UserID: 42, UserName: "keeper@example.test", Role: "mechops_section",
		Domains: []string{"dom:2"}}

	_, err := h.svc.IssueParts(context.Background(), otherSection, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("跨中心领件 → %v, want ErrForbidden（403）", err)
	}
	if h.stock.issueCalls != 0 {
		t.Fatalf("被拒绝的请求不该调存储层，got %d 次", h.stock.issueCalls)
	}
	// 反向证据：同一张单、同一个库位，换成同中心的身份就能领 —— 说明上面的
	// 403 是 dom 判出来的，不是别的校验顺手挡住的。
	sameSection := Scope{UserID: 42, UserName: "keeper@example.test", Role: "mechops_section",
		Domains: []string{"dom:1"}}
	if _, err := h.svc.IssueParts(context.Background(), sameSection, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	}); err != nil {
		t.Fatalf("同中心身份领件 → %v, want ok", err)
	}
}

// TestScanEmptyVehicleUsesOwnSectionCenter：车载空箱扫码的补货来源是
// **本中心**的中心库（R-37-2："车载 ← 所属中心库"）。
//
// 与站级柜的区别：车载跟着人跑，很容易出现"车停在 A 中心、账挂在 B 中心"，
// 所以这里的 section 传递必须是 loc.SectionCode，而不是调用方身份里的东西。
func TestScanEmptyVehicleUsesOwnSectionCenter(t *testing.T) {
	h := newStockHarness(t)
	// S02 的中心库也建出来：否则"取到 S01"可能只是因为世界上只有一个中心库。
	h.stock.locs[7] = &mechops.StockLocation{
		ID: 7, LocationCode: "LOC-S02-C", LocationType: mechops.LocationTypeCenter,
		SectionCode: "S02", Enabled: true,
	}
	h.stock.locs[6] = &mechops.StockLocation{
		ID: 6, LocationCode: "LOC-S01-VAN", LocationType: mechops.LocationTypeVehicle,
		SectionCode: "S01", Enabled: true,
	}
	level := h.stock.addLevel(7, 6, 0)
	level.MaxQty = 3

	out, err := h.svc.ScanEmpty(context.Background(), spareTestScope, level.ID)
	if err != nil {
		t.Fatalf("车载扫码: %v", err)
	}
	if out.FromLocationID != 2 || out.FromLocationCode != "LOC-S01-C" {
		t.Fatalf("车载补货来源 = %d/%s, want S01 中心库 2/LOC-S01-C（R-37-2「车载 ← 所属中心库」）",
			out.FromLocationID, out.FromLocationCode)
	}
	if out.RequestedQty != 3 {
		t.Fatalf("需求量 = %d, want 3（扫码时冻结 max_qty）", out.RequestedQty)
	}
}

// TestStockLevelLowFlagFollowsMinQty：R-37-3 的"低于下限显示黄色告警"由
// LevelRow.ComputeLow 派生。三条边界一起钉住：
//
//	qty < min 且 min > 0   → Low = true（真低于下限）
//	qty < min 但 min = 0   → Low = false（"没设下限"不是"下限是 0"）
//	qty ≥ min              → Low = false
//
// 中间那条是这条规则唯一的坑：漏掉 `min_qty > 0` 会让每个没配水位的库位
// 都进告警，指标立刻失去意义。
func TestStockLevelLowFlagFollowsMinQty(t *testing.T) {
	h := newStockHarness(t)
	below := h.stock.addLevel(7, 3, 1)
	below.MinQty = 2
	noMin := h.stock.addLevel(7, 2, 0) // min_qty 缺省 0 = 没设下限
	noMin.MinQty = 0
	ok := h.stock.addLevel(7, 1, 5)
	ok.MinQty = 2

	rows, total, err := h.svc.ListStockLevels(context.Background(), spareTestScope,
		StockLevelFilter{Page: Page{Page: 1, PageSize: 20}, PartID: 7})
	if err != nil {
		t.Fatalf("list levels: %v", err)
	}
	if int(total) != len(rows) || len(rows) != 3 {
		t.Fatalf("水位 = total %d / %d 行, want 3", total, len(rows))
	}
	want := map[uint64]bool{below.ID: true, noMin.ID: false, ok.ID: false}
	for _, row := range rows {
		if row.Low != want[row.ID] {
			t.Fatalf("水位 #%d（qty=%d, min=%d）Low = %v, want %v",
				row.ID, row.Qty, row.MinQty, row.Low, want[row.ID])
		}
	}
}

// TestScanEmptyDiscontinuedMessageStatesRealQty：停产件扫码被拒时，文案里的
// 数量必须是**这个库位真实的余量**（`level.Qty`），不是写死的 0。
//
// 早期实现写死 `0`，于是无论柜里还有多少都提示"在库的 0 个仍可被领用" ——
// 一个给现场看的错数字，比不给数字更糟（他会据此判断"这件彻底没了"）。
// 这条用例把文案钉住，防止改回硬编码。
func TestScanEmptyDiscontinuedMessageStatesRealQty(t *testing.T) {
	h := newStockHarness(t)
	level := h.stock.addLevel(7, 3, 3)
	now := time.Now()
	h.parts.parts[7].DiscontinuedAt = &now

	_, err := h.svc.ScanEmpty(context.Background(), spareTestScope, level.ID)
	if !isErrInvalid(err) || !errors.Is(err, ErrReplenishDirection) {
		t.Fatalf("停产件扫码 → %v, want ErrReplenishDirection（400）", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "还有 3 个") {
		t.Fatalf("文案没有给出真实余量（3）：%s", msg)
	}
	if strings.Contains(msg, "还有 0 个") {
		t.Fatalf("余量被写死成 0 了：%s", msg)
	}
	if !strings.Contains(msg, "替代件") {
		t.Fatalf("文案缺下一步（改用替代件）：%s", msg)
	}
}

// TestReplaceBackRejectsAnotherDom：D-6 —— `replace-back` 是关单门禁的**唯一
// 出口**，不能"任何持 orders:write 的人都能点"。跨 dom → 403（与领用同一层
// requireDomain），同 dom 放行，不存在的流水 → 404 而不是静默成功。
//
// 为什么这条重要：它抹掉的是"实物还欠着"这条事实，而门禁读的正是它。跨中心
// 替别人销账，事后只能靠审计里一行 action 去追。
func TestReplaceBackRejectsAnotherDom(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(9, 3, 5)
	ctx := context.Background()
	// 夹具走**真实形状**：应急替代（登记的边 7→9）+ 预计换回日期。
	// 不用"普通领用顺手塞一个日期"造数据：那种形状现在应当被拒（非替代行不该
	// 有换回日期，否则就是一条无人能解释的欠账），拿它当夹具等于把缺陷当常态。
	h.parts.substitutes = append(h.parts.substitutes, &mechops.SpareSubstitute{
		ID: 11, PartID: 7, AltPartID: 9,
		Compatibility: mechops.CompatibilityEmergency, Remark: "抢修临时顶",
	})
	due := time.Now().AddDate(0, 0, 3)
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{
			SparePartID: 9, LocationID: 3, Qty: 1,
			SubstituteForPartID: 7, ReplaceBackDueAt: &due,
		}},
	}); err != nil {
		t.Fatalf("issue: %v", err)
	}
	mvID := h.stock.moves[0].ID

	other := Scope{UserID: 99, UserName: "keeper@example.test", Role: "mechops_section",
		Domains: []string{"dom:2"}}
	if _, err := h.svc.MarkReplacedBack(ctx, other, mvID, nil); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("跨中心登记换回 → %v, want ErrForbidden（403）", err)
	}
	if h.stock.moves[0].ReplacedBackAt != nil {
		t.Fatal("被拒绝的登记仍然写入了 replaced_back_at（门禁被绕过了）")
	}

	// 不存在的流水 → 404（不能静默成功，否则前端会以为登记上了）。
	if _, err := h.svc.MarkReplacedBack(ctx, spareTestScope, 999999, nil); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("不存在的流水 → %v, want ErrNotFound", err)
	}

	// 同中心 → 放行（反向证据：上面的 403 是 dom 判的，不是别的校验顺手挡住）。
	same := Scope{UserID: 42, UserName: "keeper@example.test", Role: "mechops_section",
		Domains: []string{"dom:1"}}
	if _, err := h.svc.MarkReplacedBack(ctx, same, mvID, nil); err != nil {
		t.Fatalf("同中心登记换回 → %v, want ok", err)
	}
	if h.stock.moves[0].ReplacedBackAt == nil {
		t.Fatal("同中心登记后 replaced_back_at 仍为空")
	}
}

// TestReplaceBackDateOnlySurvivesForEmergency：D-7 的**另一半**（实现者顺带收的
// 同类字段）—— `replace_back_due_at` 只对「仅应急」有意义。
//
// 为什么它比 confirm_adapted 更危险：日期一旦进流水，`HasUnreplacedEmergency`
// 就命中，**这张单在换回之前关不掉**，而用户在门禁里看到的是"应急替代件没
// 换回"—— 那一行根本不是应急件。一条客户端自报、无人能解释的欠账。
//
// 断言落点是 `lastWrite`（真正进到存储层的参数）：只看响应看不出来 —— 响应
// 里没有这个字段，库里的流水才是事实。
func TestReplaceBackDateOnlySurvivesForEmergency(t *testing.T) {
	due := time.Now().AddDate(0, 0, 5)
	cases := []struct {
		name         string
		edge         string
		confirm      bool
		wantDueKept  bool
		wantIssueErr bool
	}{
		{name: "完全兼容：日期必须被清掉", edge: mechops.CompatibilityFull, wantDueKept: false},
		{name: "需改造：日期必须被清掉", edge: mechops.CompatibilityAdapted,
			confirm: true, wantDueKept: false},
		{name: "仅应急：日期必须保留", edge: mechops.CompatibilityEmergency, wantDueKept: true},
		// 脏数据兜底：兼容级别不在闭集里时按「仅应急」处理（多要一个日期无害，
		// 按 full 放行则等于让一条不可信的替代"随便顶"），所以日期要保留；
		// 而 `confirm_adapted` 仍被归一 —— 一个级别都不可信的替代，不该同时
		// 声称"班组长确认过改造"。
		{name: "未知级别：按仅应急处理，日期保留", edge: "halfway", confirm: true, wantDueKept: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newStockHarness(t)
			h.stock.addLevel(9, 3, 5)
			h.parts.substitutes = append(h.parts.substitutes, &mechops.SpareSubstitute{
				ID: 21, PartID: 7, AltPartID: 9, Compatibility: c.edge, Remark: "同名边",
			})
			_, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
				Items: []IssueLineInput{{
					SparePartID: 9, LocationID: 3, Qty: 1,
					SubstituteForPartID: 7, ReplaceBackDueAt: &due, ConfirmAdapted: c.confirm,
				}},
			})
			if c.wantIssueErr {
				if err == nil {
					t.Fatal("want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("issue: %v", err)
			}
			got := h.stock.lastWrite.Lines[0].ReplaceBackDueAt
			// `adapted` 是唯一**该保留** confirm_adapted 的级别（缺了还要 400）；
			// 其余级别（full / emergency / 未知）都必须被归一，否则事件 Note
			// 会声称"经某人确认过改造"，而这一行并没有改造可确认。
			if c.edge != mechops.CompatibilityAdapted && h.stock.lastWrite.Lines[0].ConfirmAdapted {
				t.Fatal("非「需改造」的级别仍然带着 confirm_adapted 进库：事件 Note 会声称有人确认过改造")
			}
			if c.wantDueKept && got == nil {
				t.Fatal("仅应急的换回日期被清掉了：R-36-4 的待换回事实会丢失")
			}
			if !c.wantDueKept && got != nil {
				t.Fatalf("非应急的替代领用带上了换回日期（%v）：这条单会被一条不存在的"+
					"「待换回」锁死到有人误点登记为止", got)
			}
		})
	}
}
