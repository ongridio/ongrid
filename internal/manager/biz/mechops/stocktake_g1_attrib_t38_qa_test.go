package mechops

// ---------------------------------------------------------------------------
// T-38 终验（用例层）：G-1 的**契约半**与 ISSUE-T38-04 的盘盈行归因
//
// G-1 的两半要分开证明，因为它们在不同的层：
//
//	契约半（本文件）  `IssueParts` 传给门禁的**中心清单**是不是"本次领用涉及
//	                  的、去重后的、剔除空串的"那一份。传错了，store 侧的
//	                  IN 过滤再正确也没有意义。
//	判据半（store）   `HasOpenStocktake` 拿到这份清单后怎么判 —— 见
//	                  store/stocktake_g1g2g3_t38_qa_test.go。
//
// 盘盈行归因（ISSUE-T38-04）的四种情形也在这里：它是 biz 的规则，store 不重复判
// （`CreateItemWrite` 的注释明确写了"规则只有一处实现才不会两边打架"）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// G-1 契约半：门禁收到的中心清单
// ---------------------------------------------------------------------------

// TestQAGateReceivesDedupedSections 验门禁的**入参**：三门明细行（两行同中心、
// 一行无中心）→ 门禁只能收到 `["S01"]`。
//
// 三个陷阱各对应一条断言：
//
//	不去重 → ["S01","S01"]（IN 照样对，但会让人以为作用域更大）
//	不剔空串 → ["S01",""]，而 `IN ('')` 会命中**所有跨中心盘点单**
//	          （它们的 section_code 也是空串），把无关的领用一起封掉
//	按库位收窄 → 漏掉 `part_ids=[某件]` 这种不指定库位、覆盖全库的单
func TestQAGateReceivesDedupedSections(t *testing.T) {
	h := newStockHarness(t)
	// 1 = 集团库（无中心），2 = S01 中心库，3 = S01 站级柜。
	h.stock.addLevel(7, 3, 5)
	h.stock.addLevel(7, 2, 5)
	h.stock.addLevel(7, 1, 5)

	if _, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{
			{SparePartID: 7, LocationID: 3, Qty: 1}, // S01
			{SparePartID: 7, LocationID: 2, Qty: 1}, // S01（重复）
			{SparePartID: 7, LocationID: 1, Qty: 1}, // 无中心
		},
	}); err != nil {
		t.Fatalf("领用: %v", err)
	}
	got := h.stock.gateSections
	if len(got) != 1 || got[0] != "S01" {
		t.Fatalf("门禁收到的中心清单 = %v, want [S01]"+
			"（去重 + 剔除空串；`IN ('')` 会命中所有跨中心盘点单，把无关领用一起封掉）", got)
	}

	// 全部明细行都落在"没有中心"的库位上 → 门禁收到**空清单**，退化只看
	// scope_all（G-1 ③ 的用例层那一半）。这里绝不能出现 `""` 这一项：
	// `IN ('')` 会命中所有 section_code 为空的**跨中心**盘点单。
	h2 := newStockHarness(t)
	h2.stock.addLevel(7, 1, 5) // 集团库，无中心
	if _, err := h2.svc.IssueParts(context.Background(), spareTestScope, h2.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 1, Qty: 1}},
	}); err != nil {
		t.Fatalf("从无中心库位领用: %v", err)
	}
	if got := h2.stock.gateSections; len(got) != 0 {
		t.Fatalf("无中心库位的领用，门禁收到的清单 = %v, want 空"+
			"（出现 \"\" 就会命中所有跨中心盘点单，把无关领用封掉）", got)
	}
}

// TestQAGateSeesSectionsEvenWhenItBlocks 验"被门禁拦下时也把清单传对了"。
//
// 看起来是同一件事，但它是**唯一**能证明"门禁在真实领用路径上被调用过"的地方：
// 命中之后领用不再落库（issueCalls 不增），所以如果这里 gateSections 是空的，
// 说明门禁可能压根没被问到、或者被问到时拿的是空清单（→ 只会按 scope_all 判）。
func TestQAGateSeesSectionsEvenWhenItBlocks(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	h.stock.openStocktake = &OpenStocktakeRef{ID: 9, TakeCode: "ST-QA-9"}

	_, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	})
	if !errors.Is(err, ErrStocktakeInProgress) {
		t.Fatalf("有进行中的盘点时领用 → %v, want ErrStocktakeInProgress", err)
	}
	if calls := h.stock.gateSections; len(calls) != 1 || calls[0] != "S01" {
		t.Fatalf("被拦下时门禁收到的中心清单 = %v, want [S01]", calls)
	}
	if h.stock.issueCalls != 0 {
		t.Fatalf("被门禁拦下仍调用了存储层 %d 次", h.stock.issueCalls)
	}
}

// TestQAGateSkipsWhenStockPortAbsent 验 `dep.SpareStock == nil` 时门禁不 panic。
//
// 端口未装配时领用本来就做不了（`requireSpareStock` 会先报 not-wired），但门禁
// 排在它之后 —— 少一层 nil 判断就会在"新切片独自上线"的部署里变成 500。
func TestQAGateSkipsWhenStockPortAbsent(t *testing.T) {
	h := newStockHarness(t)
	h.svc.dep.SpareStock = nil
	if err := h.svc.checkNoOpenStocktake(context.Background(), []string{"S01"}); err != nil {
		t.Fatalf("库存端口未装配时门禁应静默跳过（领用自有 not-wired 兜底），got %v", err)
	}
}

// ---------------------------------------------------------------------------
// ISSUE-T38-04：盘盈行的归因
// ---------------------------------------------------------------------------

// stocktakeItemFake 给 stocktakeFake 补上 CreateItem（原始 fake 没实现它，
// 因为 T-38 首轮没有盘盈行的用例）。其余方法全部委派。
type stocktakeItemFake struct {
	*stocktakeFake
	creates  int
	lastItem *CreateItemWrite
}

func (f *stocktakeItemFake) CreateItem(_ context.Context, w CreateItemWrite) (*StocktakeDetail, error) {
	f.creates++
	f.lastItem = &w
	return &StocktakeDetail{StocktakeRow: StocktakeRow{ID: w.StocktakeID}}, nil
}

// newAttributionHarness 装一个"能建盘盈行"的 harness。
func newAttributionHarness(t *testing.T) (*stocktakeHarness, *stocktakeItemFake) {
	t.Helper()
	h := newStocktakeHarness(t)
	fake := &stocktakeItemFake{stocktakeFake: h.stock}
	h.svc.dep.Stocktakes = fake
	return h, fake
}

// surplusInput 造一份盘盈行入参（默认无归因）。
func surplusInput() *CreateStocktakeItemInput {
	return &CreateStocktakeItemInput{PartID: 7, LocationID: 3, ActualQty: 3}
}

// TestQASurplusLineAttribution 是 ISSUE-T38-04 的四情形 + 两条边界：
//
//	① note 与 reason 都没有        → 400，且**零落库**
//	② 只有 note（基线盘点那条路）  → 过，reason 留空
//	③ 双向类原因（legacy_mismatch）→ 过，reason 落库
//	④ 只允许盘亏的原因（lost）      → 400 专属哨兵（方向不符），零落库
//	⑤ 空串 reason 等同于没填        → 400（前端清空下拉框最容易发出 ""）
//	⑥ 不在闭集的原因                → 400
//
// ① 与 ② 一起证明"至少一个"这条规则既不松（凭空加量不许无归因）也不紧
// （基线盘点的正确答法是**一句 note**，逼他 6 选 1 就是训练他瞎选）。
// ④ 证明"不强制 6 类原因"没有变成"原因不校验方向"。
func TestQASurplusLineAttribution(t *testing.T) {
	ctx := context.Background()

	// ① 都没有：400 且零落库。
	h, fake := newAttributionHarness(t)
	_, err := h.svc.CreateStocktakeItem(ctx, spareTestScope, 1, surplusInput())
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("盘盈行无归因 → %v, want ErrInvalid（400）", err)
	}
	if fake.creates != 0 {
		t.Fatalf("被拒的盘盈行仍落库 %d 次（凭空加量不能留一条没有解释的记录）", fake.creates)
	}

	// ② 只有 note：过（基线盘点用这条）。
	h2, fake2 := newAttributionHarness(t)
	in := surplusInput()
	in.Note = "系统上线基线（2026-07-01）"
	if _, err := h2.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in); err != nil {
		t.Fatalf("只填 note 的盘盈行 → %v, want ok（基线盘点必须走得通）", err)
	}
	if fake2.lastItem == nil || fake2.lastItem.Note != in.Note || fake2.lastItem.DiffReason != "" {
		t.Fatalf("落库的盘盈行 = %+v, want note 原样 / reason 空", fake2.lastItem)
	}

	// ③ 双向类原因：过，且 reason 落库（小写归一）。
	h3, fake3 := newAttributionHarness(t)
	in3 := surplusInput()
	reason := "LEGACY_MISMATCH"
	in3.DiffReason = &reason
	if _, err := h3.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in3); err != nil {
		t.Fatalf("盘盈 + legacy_mismatch → %v, want ok（双向原因允许盘盈）", err)
	}
	if fake3.lastItem == nil || fake3.lastItem.DiffReason != mechops.DiffReasonLegacyMismatch {
		t.Fatalf("落库的 reason = %+v, want %q（应小写归一）",
			fake3.lastItem, mechops.DiffReasonLegacyMismatch)
	}

	// ④ 只允许盘亏的原因：400 专属哨兵 + details.allowed 只含允许盘盈的原因。
	h4, fake4 := newAttributionHarness(t)
	in4 := surplusInput()
	lost := mechops.DiffReasonLost
	in4.DiffReason = &lost
	_, err = h4.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in4)
	if !errors.Is(err, ErrStocktakeReasonDirection) {
		t.Fatalf("盘盈 + lost → %v, want ErrStocktakeReasonDirection（给多出来的东西编了「丢了」的解释）", err)
	}
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err 必须也 Is(errs.ErrInvalid)（400 兜底），got %v", err)
	}
	detail, ok := err.(interface{ ErrorDetail() any })
	if !ok {
		t.Fatalf("方向错误必须带 details，got %T", err)
	}
	m, _ := detail.ErrorDetail().(map[string]any)
	allowed, _ := m["allowed"].([]string)
	if len(allowed) == 0 {
		t.Fatalf("details.allowed 为空：%+v", m)
	}
	for _, r := range allowed {
		if !mechops.DiffReasonAllowsDirection(r, mechops.DiffDirectionSurplus) {
			t.Fatalf("details.allowed 里出现了不允许盘盈的 %q：%v", r, allowed)
		}
	}
	// 允许盘盈的三类必须都在（漏一个就是在提示里藏了一个合法选项）。
	for _, want := range []string{
		mechops.DiffReasonLoggedNotShipped, mechops.DiffReasonWrongLocation,
		mechops.DiffReasonLegacyMismatch,
	} {
		found := false
		for _, r := range allowed {
			if r == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("details.allowed = %v 缺 %q", allowed, want)
		}
	}
	if fake4.creates != 0 {
		t.Fatalf("方向不符的盘盈行仍落库 %d 次", fake4.creates)
	}

	// ⑤ 空串 reason 等同于没填。
	h5, fake5 := newAttributionHarness(t)
	in5 := surplusInput()
	empty := "   "
	in5.DiffReason = &empty
	if _, err := h5.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in5); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("空串 reason + 无 note → %v, want ErrInvalid（前端清空下拉框最容易发 \"\"）", err)
	}
	if fake5.creates != 0 {
		t.Fatalf("空串 reason 被当成已填，落库 %d 次", fake5.creates)
	}

	// ⑥ 不在闭集的原因。
	h6, fake6 := newAttributionHarness(t)
	in6 := surplusInput()
	bogus := "theft"
	in6.DiffReason = &bogus
	if _, err := h6.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in6); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("不在闭集的原因 → %v, want ErrInvalid", err)
	}
	if fake6.creates != 0 {
		t.Fatalf("非法原因的盘盈行落库 %d 次", fake6.creates)
	}
}
