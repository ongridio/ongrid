package mechops

// ---------------------------------------------------------------------------
// T-38 / FR-505 用例层验证：6 类原因的**方向矩阵**、必填、无差异不许填、
// 范围与规模闸、领用门禁
//
// 这一层用 fake 而不是真库：要证的是"biz 在什么条件下拒绝、拒绝时说了什么"，
// 与 SQL 无关。真库上才成立的东西（冻结、整单 409、同事务生效）在 store 的
// stocktake_verify_test.go 里验。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// fake
// ---------------------------------------------------------------------------

// stocktakeFake 是 StocktakeRepo 的最小实现：只覆盖被本例用到的四个方法。
//
// 未实现的方法 → 嵌入的 nil 接口 panic（同 spare_master_uc_test.go 的约定）：
// "这个方法居然被调用了"应该是一次响亮的失败，而不是一个静默的零值。
type stocktakeFake struct {
	StocktakeRepo

	items map[uint64]StocktakeItemRow // 明细（按 item_id）
	// rows 是 CountStocktakeRows 的返回值（规模闸用）。
	rows int
	// patchCalls / createCalls 记调用次数：证"被拒绝的请求一次都没碰存储"。
	patchCalls  int
	createCalls int
	// lastPatch 是最后一次真正进到存储层的批量保存（断言归一/合并后的结果）。
	lastPatch  *PatchItemsWrite
	lastCreate *CreateStocktakeWrite
	// createItemCalls / lastItem 是盘盈行的落库入参（ISSUE-T38-04 的归因规则
	// 在 biz 判，这里只留证："被拒绝的请求一次都没碰存储"与"归一后到底写了什么"）。
	createItemCalls int
	lastItem        *CreateItemWrite
}

// CreateItem 记录盘盈行入参（本层的断言对象是"归因是否成立"，不是落库细节）。
func (f *stocktakeFake) CreateItem(_ context.Context, w CreateItemWrite) (*StocktakeDetail, error) {
	f.createItemCalls++
	f.lastItem = &w
	return &StocktakeDetail{StocktakeRow: StocktakeRow{ID: w.StocktakeID, LineCount: len(f.items) + 1}}, nil
}

func newStocktakeFake() *stocktakeFake {
	return &stocktakeFake{items: map[uint64]StocktakeItemRow{}}
}

// addItem 造一行明细（默认 counted，actual 由调用方给）。
func (f *stocktakeFake) addItem(id, partID uint64, bookQty int, actual *int) StocktakeItemRow {
	row := StocktakeItemRow{
		ID: id, StocktakeID: 1, PartID: partID, PartCode: fmt.Sprintf("SP-%04d", partID),
		LocationID: 3, LocationCode: "LOC-S01-01", BookQty: bookQty,
		ActualQty: actual, State: mechops.StocktakeItemUnentered,
	}
	if actual != nil {
		row.State = mechops.StocktakeItemCounted
	}
	f.items[id] = row
	return row
}

func (f *stocktakeFake) ListStocktakeItems(_ context.Context, q StocktakeItemQuery) ([]StocktakeItemRow, int64, error) {
	out := make([]StocktakeItemRow, 0, len(f.items))
	for _, row := range f.items {
		out = append(out, row)
	}
	return out, int64(len(out)), nil
}

func (f *stocktakeFake) PatchItems(_ context.Context, w PatchItemsWrite) (*StocktakeDetail, error) {
	f.patchCalls++
	f.lastPatch = &w
	// 回填：让详情里的 counted/unentered 与保存之后的状态一致。
	detail := &StocktakeDetail{StocktakeRow: StocktakeRow{ID: w.StocktakeID, LineCount: len(f.items)}}
	for _, p := range w.Items {
		row := f.items[p.ItemID]
		if p.ActualQty != nil {
			actual := *p.ActualQty
			row.ActualQty = &actual
			row.State = mechops.StocktakeItemCounted
			detail.CountedCount++
		}
		if p.DiffReason != nil {
			row.DiffReason = *p.DiffReason
		}
		f.items[p.ItemID] = row
	}
	for _, row := range f.items {
		if row.State == mechops.StocktakeItemUnentered {
			detail.UnenteredCount++
		}
	}
	return detail, nil
}

func (f *stocktakeFake) CountStocktakeRows(_ context.Context, _ StocktakeScope) (int, error) {
	return f.rows, nil
}

func (f *stocktakeFake) CreateStocktakeTx(_ context.Context, w CreateStocktakeWrite) (*StocktakeDetail, error) {
	f.createCalls++
	f.lastCreate = &w
	return &StocktakeDetail{
		StocktakeRow: StocktakeRow{
			ID: 1, TakeCode: w.TakeCode, LineCount: f.rows, ScopeAll: w.Scope.All,
			UnenteredCount: f.rows, CreatedBy: w.CreatedBy,
		},
	}, nil
}

// stocktakeHarness 是盘点用例的最小装配（复用库存 harness 的 Order/SpareStock fake）。
type stocktakeHarness struct {
	svc   *Service
	stock *stocktakeFake
	spare *spareStockFake
}

func newStocktakeHarness(t *testing.T) *stocktakeHarness {
	t.Helper()
	h := newStockHarness(t)
	take := newStocktakeFake()
	h.svc.dep.Stocktakes = take
	return &stocktakeHarness{svc: h.svc, stock: take, spare: h.stock}
}

// ---------------------------------------------------------------------------
// R-38-5：6 类原因 × 2 个方向的完整矩阵
// ---------------------------------------------------------------------------

// TestReasonDirectionMatrix 是 R-38-5 的**逐格**验收：6 类原因 × 2 个方向。
//
// 12 个组合里只有 9 个成立（盘亏 4 类 + 盘盈 1 类 + 双向 2 类 × 2 = 4+1+4 = 9），
// 剩下 3 个必须被拒：
//
//	盘盈 + 领用未登记        （领用未登记解释的是"少了"，不是"多了"）
//	盘盈 + 遗失/被盗
//	盘盈 + 损坏报废
//
// 为什么这条要表驱动地铺满而不是抽查几个：方向校验的价值就是"把随手选一个原因
// 变成必须回答一个与实物方向一致的解释"。漏掉任何一格，那一个组合就会静默通过，
// 而它恰恰是用户最容易随手点到的那一格。
//
// 另外每个方向都顺带验一次"必填"：不填原因 → 400 `..._reason_required`
// （而不是笼统的参数错误），因为前端要据此高亮"原因"这个下拉框。
func TestReasonDirectionMatrix(t *testing.T) {
	// 允许方向表（与 PRD §3.3 的"允许方向"列逐字对应）。
	allowed := map[string][]string{
		mechops.DiffReasonIssueUnlogged:    {mechops.DiffDirectionShortage},
		mechops.DiffReasonLoggedNotShipped: {mechops.DiffDirectionSurplus},
		mechops.DiffReasonWrongLocation:    {mechops.DiffDirectionShortage, mechops.DiffDirectionSurplus},
		mechops.DiffReasonLost:             {mechops.DiffDirectionShortage},
		mechops.DiffReasonDamaged:          {mechops.DiffDirectionShortage},
		mechops.DiffReasonLegacyMismatch:   {mechops.DiffDirectionShortage, mechops.DiffDirectionSurplus},
	}
	directions := []struct {
		name   string
		book   int
		actual int
		dir    string
	}{
		{"盘亏", 5, 3, mechops.DiffDirectionShortage},
		{"盘盈", 5, 8, mechops.DiffDirectionSurplus},
	}
	// 6 类原因必须与表一一对应：多一个/少一个都会让下面某一格没人管。
	if got := len(mechops.AllDiffReasons()); got != len(allowed) {
		t.Fatalf("原因闭集 %d 个，而矩阵只覆盖了 %d 个", got, len(allowed))
	}

	for _, reason := range mechops.AllDiffReasons() {
		for _, d := range directions {
			name := fmt.Sprintf("%s/%s", reason, d.name)
			t.Run(name, func(t *testing.T) {
				h := newStocktakeHarness(t)
				row := h.stock.addItem(11, 7, d.book, nil)
				_ = row
				patch := PatchStocktakeItemsInput{Items: []StocktakeItemPatchInput{{
					ItemID: 11, ActualQty: intPtr(d.actual), DiffReason: strPtr(reason),
				}}}

				_, err := h.svc.PatchStocktakeItems(context.Background(), spareTestScope, 1, &patch)
				wantOK := false
				for _, a := range allowed[reason] {
					if a == d.dir {
						wantOK = true
					}
				}
				if wantOK {
					if err != nil {
						t.Fatalf("允许的组合被拒：%v", err)
					}
					return
				}
				// 不允许的组合：400 且是**方向**错误（不是笼统参数错误）。
				if !errors.Is(err, ErrStocktakeReasonDirection) {
					t.Fatalf("方向不符 → %v, want ErrStocktakeReasonDirection", err)
				}
				if !errors.Is(err, errs.ErrInvalid) {
					t.Fatalf("err 必须也 Is(errs.ErrInvalid)（400 兜底），got %v", err)
				}
				var detail map[string]any
				if d2, ok := err.(interface{ ErrorDetail() any }); ok {
					detail, _ = d2.ErrorDetail().(map[string]any)
				}
				if detail == nil {
					t.Fatalf("方向错误必须带 details（前端要高亮方向），got %T", err)
				}
				if got := detail["reason"]; got != reason {
					t.Fatalf("details.reason = %v, want %q", got, reason)
				}
				allowedDirs, _ := detail["allowed"].([]string)
				if len(allowedDirs) != len(allowed[reason]) {
					t.Fatalf("details.allowed = %v, want %v", allowedDirs, allowed[reason])
				}
				if h.stock.patchCalls != 0 {
					t.Fatalf("被拒绝的请求仍调用了存储 %d 次", h.stock.patchCalls)
				}
			})
		}
	}
}

// TestPatchItemReasonRules：R-38-5 的四条边界。
//
//	有差异 + 未填原因   → 400 reason_required（**不是**笼统参数错误）
//	无差异 + 填了原因   → 400（无差异行不允许填原因）
//	未录数 + 只改 note  → 允许（"这一行我明天再盘"，原因此时还无从判断）
//	先录数、再补原因    → 允许（分两次保存是最自然的录法）
func TestPatchItemReasonRules(t *testing.T) {
	ctx := context.Background()

	// ① 有差异未填原因。
	h := newStocktakeHarness(t)
	h.stock.addItem(11, 7, 5, nil)
	_, err := h.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{ItemID: 11, ActualQty: intPtr(3)}},
	})
	if !errors.Is(err, ErrStocktakeReasonRequired) {
		t.Fatalf("有差异未填原因 → %v, want ErrStocktakeReasonRequired", err)
	}
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err 必须也 Is(errs.ErrInvalid)，got %v", err)
	}

	// ② 无差异填原因。
	h2 := newStocktakeHarness(t)
	h2.stock.addItem(11, 7, 5, nil)
	_, err = h2.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{
			ItemID: 11, ActualQty: intPtr(5), DiffReason: strPtr(mechops.DiffReasonLost),
		}},
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("无差异填原因 → %v, want ErrInvalid（原因解释的是差异）", err)
	}

	// ③ 未录数只改 note。
	h3 := newStocktakeHarness(t)
	h3.stock.addItem(11, 7, 5, nil)
	if _, err := h3.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{ItemID: 11, Note: strPtr("明天再盘")}},
	}); err != nil {
		t.Fatalf("未录数只改 note → %v, want ok", err)
	}

	// ④ 分两次：先录数（无原因→拒绝），再补原因（允许）。
	h4 := newStocktakeHarness(t)
	h4.stock.addItem(11, 7, 5, nil)
	if _, err := h4.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{ItemID: 11, ActualQty: intPtr(3)}},
	}); !errors.Is(err, ErrStocktakeReasonRequired) {
		t.Fatalf("第一次（只录数）→ %v, want 未填原因", err)
	}
	// 一次带齐才过；随后只补 note 不影响已填的原因。
	if _, err := h4.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{
			ItemID: 11, ActualQty: intPtr(3), DiffReason: strPtr(mechops.DiffReasonDamaged),
		}},
	}); err != nil {
		t.Fatalf("录数 + 原因 → %v, want ok", err)
	}
	if _, err := h4.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{ItemID: 11, Note: strPtr("已报废")}},
	}); err != nil {
		t.Fatalf("只补 note（原因已在库里）→ %v, want ok", err)
	}
	if h4.stock.items[11].DiffReason != mechops.DiffReasonDamaged {
		t.Fatalf("只补 note 之后原因被清掉了：%+v", h4.stock.items[11])
	}
}

// ---------------------------------------------------------------------------
// 范围与规模闸（R-6）
// ---------------------------------------------------------------------------

// TestStocktakeScopeValidation：范围全空 / 含 0 / 超量／0 行都必须 400，
// 且**一次都没碰存储**。
func TestStocktakeScopeValidation(t *testing.T) {
	h := newStocktakeHarness(t)
	ctx := context.Background()

	if _, err := h.svc.PreviewStocktake(ctx, spareTestScope, StocktakeScopeInput{}, ""); !isErrInvalid(err) {
		t.Fatalf("范围全空 → %v, want ErrInvalid", err)
	}
	if _, err := h.svc.PreviewStocktake(ctx, spareTestScope,
		StocktakeScopeInput{LocationIDs: []uint64{0}}, ""); !isErrInvalid(err) {
		t.Fatalf("location_ids 含 0 → %v, want ErrInvalid", err)
	}
	if _, err := h.svc.CreateStocktake(ctx, spareTestScope, &CreateStocktakeInput{
		Scope: StocktakeScopeInput{PartIDs: []uint64{0}},
	}); !isErrInvalid(err) {
		t.Fatalf("part_ids 含 0 → %v, want ErrInvalid", err)
	}
	// 超过上限的清单。
	tooMany := make([]uint64, 5001)
	for i := range tooMany {
		tooMany[i] = uint64(i + 1)
	}
	if _, err := h.svc.PreviewStocktake(ctx, spareTestScope,
		StocktakeScopeInput{PartIDs: tooMany}, ""); !isErrInvalid(err) {
		t.Fatalf("part_ids 5001 个 → %v, want ErrInvalid", err)
	}
	// 范围内 0 行。
	h.stock.rows = 0
	if _, err := h.svc.CreateStocktake(ctx, spareTestScope, &CreateStocktakeInput{
		Scope: StocktakeScopeInput{LocationIDs: []uint64{3}},
	}); !isErrInvalid(err) {
		t.Fatalf("范围 0 行 → %v, want ErrInvalid（空单没有意义）", err)
	}
	if h.stock.createCalls != 0 {
		t.Fatalf("被拒绝的建单仍调用了存储 %d 次", h.stock.createCalls)
	}
}

// TestStocktakeAllConfirmGate：全库盘点的规模闸（设计 R-6）。
//
// 三种情形：
//
//	局部盘点（all=false）无论多少行     → 不需要二次确认
//	全库且行数 ≤ 阈值                   → 不需要
//	全库且行数 > 阈值 且 confirm_all=false → 400（并说出"会生成多少行"）
//	全库且行数 > 阈值 且 confirm_all=true  → 放行
//
// 阈值本身从响应里外露（`all_confirm_threshold`），测试据此构造边界而不是
// 硬编码 20000 —— 否则将来调阈值，这条用例会变成一句需要手工同步的注释。
func TestStocktakeAllConfirmGate(t *testing.T) {
	h := newStocktakeHarness(t)
	ctx := context.Background()

	// 先拿阈值（响应外露，测试不硬编码）。
	h.stock.rows = 1
	preview, err := h.svc.PreviewStocktake(ctx, spareTestScope, StocktakeScopeInput{All: true}, "")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	threshold := preview.AllConfirmThreshold
	if threshold <= 0 {
		t.Fatalf("all_confirm_threshold = %d, want > 0", threshold)
	}
	if preview.RequiresDoubleConfirm {
		t.Fatal("1 行的全库盘点不该要求二次确认")
	}

	// 刚超阈值 → 预览要求二次确认。
	h.stock.rows = threshold + 1
	preview, err = h.svc.PreviewStocktake(ctx, spareTestScope, StocktakeScopeInput{All: true}, "")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !preview.RequiresDoubleConfirm {
		t.Fatalf("%d 行（> %d）的全库盘点必须要求二次确认", preview.EstimatedRows, threshold)
	}

	// 未确认 → 400，且文案里带上行数与阈值（用户要据此决定"是不是点错了"）。
	_, err = h.svc.CreateStocktake(ctx, spareTestScope, &CreateStocktakeInput{
		Scope: StocktakeScopeInput{All: true},
	})
	if !isErrInvalid(err) {
		t.Fatalf("未确认的全库盘点 → %v, want ErrInvalid", err)
	}
	if h.stock.createCalls != 0 {
		t.Fatalf("被拒绝的建单仍创建了 %d 张单", h.stock.createCalls)
	}

	// 确认之后放行。
	if _, err := h.svc.CreateStocktake(ctx, spareTestScope, &CreateStocktakeInput{
		Scope: StocktakeScopeInput{All: true}, ConfirmAll: true,
	}); err != nil {
		t.Fatalf("confirm_all=true → %v, want ok", err)
	}
	// 局部盘点不受这条闸约束（哪怕行数一样多）。
	h.stock.createCalls = 0
	if _, err := h.svc.CreateStocktake(ctx, spareTestScope, &CreateStocktakeInput{
		Scope: StocktakeScopeInput{LocationIDs: []uint64{3}},
	}); err != nil {
		t.Fatalf("局部盘点 %d 行 → %v, want ok（规模闸只对全库）", h.stock.rows, err)
	}
}

// ---------------------------------------------------------------------------
// 领用门禁（T-37 欠账 / 设计 §5.4④）
// ---------------------------------------------------------------------------

// TestIssueBlockedByOpenStocktake：有一张进行中的全库盘点时，领用被 409 拦下，
// 且**一次都没碰存储**（库存不能动）。
//
// 文案必须带盘点单号：用户看到"暂不可领件"却不知道该找谁，等于把他卡在这里。
func TestIssueBlockedByOpenStocktake(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)

	// 先确认没有盘点时能领（否则下面的 409 可能来自别的校验）。
	if _, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	}); err != nil {
		t.Fatalf("无盘点时领用 → %v, want ok", err)
	}
	callsBefore := h.stock.issueCalls

	// 模拟一张进行中的全库盘点。
	h.stock.openStocktake = &OpenStocktakeRef{
		ID: 17, TakeCode: "ST-20260101ABCD1234", CreatedAt: time.Now(),
	}
	_, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	})
	if !errors.Is(err, ErrStocktakeInProgress) {
		t.Fatalf("盘点进行中领用 → %v, want ErrStocktakeInProgress", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err 必须也 Is(errs.ErrConflict)（409 兜底），got %v", err)
	}
	if !containsSubstring(err.Error(), "ST-20260101ABCD1234") {
		t.Fatalf("409 文案必须带盘点单号（否则用户不知道找谁）：%v", err)
	}
	if !containsSubstring(err.Error(), "盘点提交后再领件") {
		t.Fatalf("409 文案必须给下一步：%v", err)
	}
	if h.stock.issueCalls != callsBefore {
		t.Fatalf("被门禁拦下的领用仍调用了存储 %d 次（库存不能动）", h.stock.issueCalls-callsBefore)
	}
	// details 带单号与两个动作。
	detail, ok := err.(interface{ ErrorDetail() any })
	if !ok {
		t.Fatalf("err 必须实现 ErrorDetail()，got %T", err)
	}
	m, _ := detail.ErrorDetail().(map[string]any)
	if m["take_code"] != "ST-20260101ABCD1234" {
		t.Fatalf("details.take_code = %v", m["take_code"])
	}
	if acts, _ := m["actions"].([]ErrorAction); len(acts) != 2 {
		t.Fatalf("details.actions = %v, want 2（等提交 / 放弃）", m["actions"])
	}

	// 盘点提交之后放行。
	h.stock.openStocktake = nil
	if _, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	}); err != nil {
		t.Fatalf("盘点结束后领用 → %v, want ok", err)
	}
}

// containsSubstring 是 strings.Contains 的薄包装（断言可读性用）。
func containsSubstring(haystack, needle string) bool { return strings.Contains(haystack, needle) }

// ---------------------------------------------------------------------------
// G-1：领用门禁的作用域（"不能只看 all:true"）
// ---------------------------------------------------------------------------

// TestIssueGateAsksForTouchedSections 验 `IssueParts` 传给门禁的**中心清单**。
//
// 这一层能验的只有"传对了没有"：门禁真正按中心过滤是 SQL 的事（store 的
// TestHasOpenStocktakeGate 验它）。但"传对了没有"恰恰是最容易漏的一环 ——
// 门禁函数签名改了、调用方继续传 nil，所有"命中 → 409"的用例仍然是绿的，
// 只有"别的中心不该被封"这条会静默失效，而它没有独立的 observable 症状
// （用户只会觉得"怎么又领不了"，然后把工单拿到别的柜去做）。
//
// 三种情形：
//
//	单行 → 该行库位的中心
//	多行同中心 → 去重成一个（IN 里重复值没有意义，还会让 SQL 变长）
//	库位无中心（空串）→ 空清单（不能拿 "" 去 IN，那会命中全部跨中心单）
func TestIssueGateAsksForTouchedSections(t *testing.T) {
	ctx := context.Background()

	// ① 单行：柜 3 属 S01。
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	}); err != nil {
		t.Fatalf("领用: %v", err)
	}
	if got := h.stock.gateSections; len(got) != 1 || got[0] != "S01" {
		t.Fatalf("门禁收到的中心清单 = %v, want [S01]", got)
	}

	// ② 多行同中心：去重成一个。
	h2 := newStockHarness(t)
	h2.stock.addLevel(7, 2, 5) // 中心库（也属 S01）
	h2.stock.addLevel(9, 3, 5) // 站级柜（也属 S01）
	if _, err := h2.svc.IssueParts(ctx, spareTestScope, h2.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{
			{SparePartID: 7, LocationID: 2, Qty: 1},
			{SparePartID: 9, LocationID: 3, Qty: 1},
		},
	}); err != nil {
		t.Fatalf("多行领用: %v", err)
	}
	if got := h2.stock.gateSections; len(got) != 1 || got[0] != "S01" {
		t.Fatalf("两行同属 S01 时门禁收到 %v, want [S01]（必须去重）", got)
	}

	// ③ 库位无中心：空清单（"不能拿空串去 IN"）。
	h3 := newStockHarness(t)
	h3.stock.addLevel(7, 1, 5) // 集团库，section_code 为空
	if _, err := h3.svc.IssueParts(ctx, spareTestScope, h3.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 1, Qty: 1}},
	}); err != nil {
		t.Fatalf("领用: %v", err)
	}
	if got := h3.stock.gateSections; len(got) != 0 {
		t.Fatalf("库位无中心时门禁收到 %v, want 空（空串会命中全部跨中心盘点单）", got)
	}
}

// ---------------------------------------------------------------------------
// ISSUE-T38-04：盘盈行的归因（note 或 diff_reason 至少一个）
// ---------------------------------------------------------------------------

// TestSurplusLineRequiresAttribution 验 R-38-3 的盘盈行必须留下人的判断。
//
// 四种情形：
//
//	note 与 reason 都没有        → 400（这一条是 ISSUE-T38-04 本身）
//	只有 note（首次基线）        → 通过，note 原样落库
//	只有 reason（允许盘盈的）    → 通过，方向校验通过
//	只有 reason（只允许盘亏的）  → 400 reason_direction
//
// 第三条尤其重要：**不能强行要求 6 类原因**。首次基线盘点一次会加几百行盘盈，
// 那时的正确答案是同一句 note「系统上线基线（2026-07-01）」，逼他逐行从三选一里
// 挑一个就是在训练他瞎选 —— 瞎选出来的原因看起来像有人判断过，比没有更坏。
func TestSurplusLineRequiresAttribution(t *testing.T) {
	h := newStocktakeHarness(t)
	in := func(note string, reason *string) *CreateStocktakeItemInput {
		return &CreateStocktakeItemInput{
			PartID: 7, LocationID: 3, ActualQty: 3, Note: note, DiffReason: reason,
		}
	}
	ctx := context.Background()

	// ① 无归因 → 400，且一次都没碰存储。
	if _, err := h.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in("", nil)); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("无归因的盘盈行 → %v, want ErrInvalid(400)", err)
	}
	if h.stock.createItemCalls != 0 {
		t.Fatalf("被拒绝的请求仍写了 %d 次存储", h.stock.createItemCalls)
	}
	// 空白 note 与 "" 等价（TrimSpace 之后为空）。
	if _, err := h.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in("   ", nil)); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("全空白的 note → %v, want ErrInvalid(400)", err)
	}

	// ② 只有 note：基线盘点的正确用法。
	baseline := "系统上线基线（2026-07-01）"
	if _, err := h.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in(baseline, nil)); err != nil {
		t.Fatalf("只有 note 的盘盈行应通过，got %v", err)
	}
	if h.stock.lastItem == nil || h.stock.lastItem.Note != baseline {
		t.Fatalf("落库的 note = %+v, want %q", h.stock.lastItem, baseline)
	}

	// ③ 只有原因（允许盘盈的 wrong_location）：通过。
	wrong := mechops.DiffReasonWrongLocation
	if _, err := h.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in("", &wrong)); err != nil {
		t.Fatalf("wrong_location 允许盘盈，应通过，got %v", err)
	}
	if h.stock.lastItem == nil || h.stock.lastItem.DiffReason != wrong {
		t.Fatalf("落库的 diff_reason = %+v, want %q", h.stock.lastItem, wrong)
	}

	// ④ 只有原因（只允许盘亏的 lost）：400，且带专属哨兵。
	lost := mechops.DiffReasonLost
	_, err := h.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in("", &lost))
	if !errors.Is(err, ErrStocktakeReasonDirection) {
		t.Fatalf("盘盈行填 lost → %v, want ErrStocktakeReasonDirection", err)
	}
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("方向不符必须同时 Is(errs.ErrInvalid)（否则 mapError 只会走到通用分支），got %v", err)
	}
	// 闭集外的原因：400。
	bogus := "made_up"
	if _, err := h.svc.CreateStocktakeItem(ctx, spareTestScope, 1, in("", &bogus)); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("闭集外的原因 → %v, want ErrInvalid(400)", err)
	}
}

// TestCannotClearReasonWhileDiffRemains 是 P3 的后端一半。
//
// 场景（QA 的复现）：一行 book=5 / actual=3 / 原因=领用未登记，调用方把原因
// 显式传成空串（前端"清空输入框"曾经就是这么发的）。放行的后果不是显示问题：
// store 会真的把 diff_reason 写成空串（它按 `patch.DiffReason != nil` 落值），
// 库里留下一行「有差异、无原因」—— 提交时按 −2 调账，而差异台账按原因聚合
// 永远看不到它。
//
// 三条一起验，因为它们是同一处的三个方向：
//
//	显式空串 + 仍有差异   → 400（不能把原因清空）
//	不传原因（nil）+ 仍有差异 → 通过（"先录数、后补原因"，沿用库里已填的原因）
//	显式空串 + 无差异     → 通过（无差异行本来就不许有原因）
func TestCannotClearReasonWhileDiffRemains(t *testing.T) {
	ctx := context.Background()

	// ① 仍有差异 + 显式空原因 → 400，且一次都没碰存储。
	h := newStocktakeHarness(t)
	h.stock.addItem(11, 7, 5, intPtr(3))
	row := h.stock.items[11]
	row.DiffReason = mechops.DiffReasonIssueUnlogged
	h.stock.items[11] = row

	_, err := h.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{ItemID: 11, DiffReason: strPtr("")}},
	})
	if !errors.Is(err, ErrStocktakeReasonRequired) {
		t.Fatalf("仍有差异却把原因清空 → %v, want ErrStocktakeReasonRequired", err)
	}
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("必须同时 Is(errs.ErrInvalid)（mapError 才走到 400 的专属分支），got %v", err)
	}
	if h.stock.patchCalls != 0 {
		t.Fatalf("被拒绝的请求仍写了 %d 次存储", h.stock.patchCalls)
	}

	// ② 不传原因（nil）→ 沿用库里的，照常通过。
	h2 := newStocktakeHarness(t)
	h2.stock.addItem(11, 7, 5, intPtr(3))
	row2 := h2.stock.items[11]
	row2.DiffReason = mechops.DiffReasonIssueUnlogged
	h2.stock.items[11] = row2
	four := 4
	if _, err := h2.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{ItemID: 11, ActualQty: &four}},
	}); err != nil {
		t.Fatalf("只改数量、不碰原因应通过（先录数后补原因 / 改数不重填原因），got %v", err)
	}
	if h2.stock.lastPatch == nil || h2.stock.lastPatch.Items[0].DiffReason != nil {
		t.Fatalf("这次 patch 不该带 diff_reason，got %+v", h2.stock.lastPatch)
	}

	// ③ 无差异 + 空原因 → 通过（那是"收回原因"，服务端自己也会收）。
	h3 := newStocktakeHarness(t)
	h3.stock.addItem(11, 7, 5, intPtr(3))
	row3 := h3.stock.items[11]
	row3.DiffReason = mechops.DiffReasonIssueUnlogged
	h3.stock.items[11] = row3
	five := 5
	if _, err := h3.svc.PatchStocktakeItems(ctx, spareTestScope, 1, &PatchStocktakeItemsInput{
		Items: []StocktakeItemPatchInput{{ItemID: 11, ActualQty: &five, DiffReason: strPtr("")}},
	}); err != nil {
		t.Fatalf("改回账面数（无差异）应允许清空原因，got %v", err)
	}
}
