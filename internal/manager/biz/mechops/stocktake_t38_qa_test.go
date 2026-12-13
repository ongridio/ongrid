package mechops

// ---------------------------------------------------------------------------
// T-38 / FR-505 用例层**独立复验**（QA 第二轮）
//
// 只补既有用例没覆盖到的两个角落：
//
//	① "盘点进行中不可领件"这条门禁的**失败方向**：`HasOpenStocktake` 查询失败时
//	   必须上抛（领用被拒），不能吞成"没有在盘"。吞掉的后果是门禁在 DB 抖动时
//	   静默失效，而那恰好是最不该发生失效的时刻（基线切换窗口）。
//	   既有用例（TestIssueBlockedByOpenStocktake）只验了"命中 → 409"，
//	   fake 的 HasOpenStocktake 永远返回 nil error，这条路径一次都没走。
//	② 盘点端口未装配（`dep.Stocktakes == nil`）时，12 个盘点用例都必须报
//	   not-wired 而不是 panic 在一个 nil 接口上 —— 这是"新切片独立上线"的最低
//	   要求（T-36/T-37 同款约定）。
//
// 依赖 spare_stock_uc_test.go 的 newStockHarness 与 stocktake_uc_test.go 的
// newStocktakeHarness（同包内复用）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// failingOpenStocktakeRepo 把 HasOpenStocktake 变成一次查询失败，其余方法
// 全部委派给真实的 fake（只有门禁这一条走失败路径）。
type failingOpenStocktakeRepo struct {
	*spareStockFake
	err error
}

func (f *failingOpenStocktakeRepo) HasOpenStocktake(_ context.Context, _ []string) (*OpenStocktakeRef, error) {
	return nil, f.err
}

// TestQAIssueFailsClosedWhenOpenStocktakeLookupFails 验 R-38-7 与设计 §5.4④ 的
// **失败方向**：门禁查不出来时，领用必须被拒（fail-closed），且错误里能看出
// "是这次检查失败了"，而不是伪装成"盘点进行中"或"一切正常"。
//
// 三种错误方向只有一种是对的：
//
//	当成"没有在盘"（吞错）→ 基线窗口里继续领件，那个中心的账永远差一截，
//	                        而且事后无法分辨哪些领用发生在基线前后（最坏）
//	伪装成 409 盘点进行中   → 用户被告知"等盘点提交"，可根本没有盘点在跑，
//	                        他只能一直等（次坏）
//	上抛 + 领用不生效       → 正确：能改的是系统状态，用户重试即可
func TestQAIssueFailsClosedWhenOpenStocktakeLookupFails(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	// 门禁挂在一个会失败的查询上。
	h.svc.dep.SpareStock = &failingOpenStocktakeRepo{
		spareStockFake: h.stock, err: errors.New("db: connection reset"),
	}

	_, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	})
	if err == nil {
		t.Fatal("门禁查询失败时领用却成功了（库存会被扣、基线照样被污染）")
	}
	if errors.Is(err, ErrStocktakeInProgress) {
		t.Fatalf("把一次查询失败伪装成「盘点进行中」：%v（用户会一直等一张不存在的单）", err)
	}
	if !strings.Contains(err.Error(), "check open stocktake") {
		t.Fatalf("错误文案必须指明是这次检查失败，got %v", err)
	}
	// 被拒绝的请求一次都没碰存储层（库存不能动）。
	if h.stock.issueCalls != 0 {
		t.Fatalf("门禁失败后仍调用了存储层 %d 次", h.stock.issueCalls)
	}
}

// TestQAStocktakeUseCasesAreNotWired 验 `dep.Stocktakes == nil` 时的降级行为：
// 12 个盘点用例统一报 not-wired（映射成 501），不许 panic。
//
// 为什么这条重要：三个切片是**独立上线**的。若盘点端口没装而某个 handler 直接
// 解引用 nil，故障形态会从"这个功能还没上线（501）"变成"整个进程 500"。
func TestQAStocktakeUseCasesAreNotWired(t *testing.T) {
	h := newStockHarness(t) // Stocktakes 未装配
	ctx := context.Background()
	if h.svc.dep.Stocktakes != nil {
		t.Fatal("夹具错误：本用例要求 Stocktakes 未装配")
	}

	calls := map[string]error{
		"PreviewStocktake": func() error {
			_, err := h.svc.PreviewStocktake(ctx, spareTestScope,
				StocktakeScopeInput{LocationIDs: []uint64{3}}, "")
			return err
		}(),
		"CreateStocktake": func() error {
			_, err := h.svc.CreateStocktake(ctx, spareTestScope, &CreateStocktakeInput{
				Scope: StocktakeScopeInput{LocationIDs: []uint64{3}},
			})
			return err
		}(),
		"ListStocktakes": func() error {
			_, _, err := h.svc.ListStocktakes(ctx, spareTestScope, StocktakeQueryInput{})
			return err
		}(),
		"GetStocktake": func() error {
			_, err := h.svc.GetStocktake(ctx, spareTestScope, 1)
			return err
		}(),
		"ListStocktakeItems": func() error {
			_, _, err := h.svc.ListStocktakeItems(ctx, spareTestScope, 1, "", Page{Page: 1, PageSize: 20})
			return err
		}(),
		"PatchStocktakeItems": func() error {
			_, err := h.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
				Items: []StocktakeItemPatchInput{{ItemID: 1}},
			})
			return err
		}(),
		"CreateStocktakeItem": func() error {
			_, err := h.svc.CreateStocktakeItem(ctx, spareTestScope, 1, &CreateStocktakeItemInput{
				PartID: 7, LocationID: 3, ActualQty: 1,
			})
			return err
		}(),
		"ExcludeStocktakeItem": func() error {
			_, err := h.svc.ExcludeStocktakeItem(ctx, spareTestScope, 1, 11)
			return err
		}(),
		"SubmitStocktake": func() error {
			_, err := h.svc.SubmitStocktake(ctx, spareTestScope, 1)
			return err
		}(),
		"ReopenStocktake": func() error {
			_, err := h.svc.ReopenStocktake(ctx, spareTestScope, 1)
			return err
		}(),
		"DeleteStocktake": func() error {
			return h.svc.DeleteStocktake(ctx, spareTestScope, 1)
		}(),
		"StocktakeSummary": func() error {
			_, err := h.svc.StocktakeSummary(ctx, spareTestScope, StocktakeSummaryInput{})
			return err
		}(),
	}
	for name, err := range calls {
		if !errors.Is(err, errs.ErrNotWiredYet) {
			t.Errorf("%s 在盘点端口未装配时应报 ErrNotWiredYet（501），got %v", name, err)
		}
	}
}
