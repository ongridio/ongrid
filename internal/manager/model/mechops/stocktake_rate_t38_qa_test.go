package mechops

// ---------------------------------------------------------------------------
// T-38 / FR-505 相符率纯函数的**独立复验**（QA 第二轮）
//
// `StocktakeMatchRate` 是 R-38-8 的唯一实现，它同时被单据详情（store.GetStocktake）
// 与差异台账（store.StocktakeSummary）调用 —— 所以它错了，两个页面会一起错，
// 而"两处一致"的断言仍然全绿。既有用例（TestRateIsReproducible…）验的是
// "同一个数字算两次一样"，没有验"这个数字本身对不对"。
//
// 这里补三件事：分母为 0 的兜底、整数半格不抖动、以及**四舍五入**
// （最后一条当前实现做不到，见 DEFECT-T38-03）。
// ---------------------------------------------------------------------------

import "testing"

// TestStocktakeMatchRateEdges 验纯函数的三条边界（这些当前都是对的）。
//
//	分母 0 / 负 → 0（不返回 NaN：NaN 会一路传染到汇总页）
//	全部无差异 → 100.0
//	全部有差异 → 0.0
//	整数半格（1/8 = 12.5、3/8 = 37.5、5/8 = 62.5）→ 恰好是半格，不能抖成 12.4/12.6
func TestStocktakeMatchRateEdges(t *testing.T) {
	cases := []struct {
		noDiff, submitted int
		want              float64
	}{
		{0, 0, 0},
		{0, -3, 0},
		{5, 5, 100.0},
		{0, 5, 0.0},
		{1, 8, 12.5},
		{3, 8, 37.5},
		{5, 8, 62.5},
		{1, 2, 50.0},
		{1, 1, 100.0},
	}
	for _, c := range cases {
		if got := StocktakeMatchRate(c.noDiff, c.submitted); got != c.want {
			t.Errorf("StocktakeMatchRate(%d, %d) = %v, want %v", c.noDiff, c.submitted, got, c.want)
		}
	}
}

// TestQARateRoundsHalfUp（DEFECT-T38-03）：R-38-8 要求"保留 1 位小数百分比"，
// 而旧实现先做**整数除法**算基点（`noDiff*1000/submitted` 已经截断），再
// `math.Round(float64(bp))/10` —— Round 永远作用在一个整数值上，等于没有。
//
// 当时的后果：凡第三位小数 ≥ 5 的比例都**系统性偏低 0.1 个百分点**
// （2/3=66.6 应为 66.7、1/6=16.6 应为 16.7、3/7=42.8 应为 42.9）。相符率是集团
// 物资看的考核指标，偏差方向还恒定朝下 —— 这是"分母口径"之外第二类会被质询的数字。
//
// 修法：在整数域里 `+ submitted/2`（round-half-up），既四舍五入又不受 binade
// 影响。这条用例与 TestStocktakeMatchRateEdges 一起把"半格不抖"与"该进位"两侧钉住。
func TestQARateRoundsHalfUp(t *testing.T) {
	cases := []struct {
		noDiff, submitted int
		want              float64
	}{
		{2, 3, 66.7}, // 66.666…
		{1, 6, 16.7}, // 16.666…
		{2, 7, 28.6}, // 28.571…
		{3, 7, 42.9}, // 42.857…
	}
	for _, c := range cases {
		if got := StocktakeMatchRate(c.noDiff, c.submitted); got != c.want {
			t.Errorf("StocktakeMatchRate(%d, %d) = %v, want %v（保留 1 位小数百分比）",
				c.noDiff, c.submitted, got, c.want)
		}
	}
}
