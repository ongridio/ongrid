package mechops

// 相符率纯函数的实现侧用例（R-38-8）。
//
// 与 stocktake_rate_t38_qa_test.go 的关系：那份是 QA 的**独立复验**（其中
// DEFECT-T38-03 那一条用 Skipf 挂着，修好后由 QA 删 Skip 行）。这里是我这边的
// 实现验收 —— 修完必须**自己**证明它真的四舍五入，而不是等别人来告诉我。
// 两份都留：QA 那份验"数字对不对"，这份锁住"什么时候会退回去"。
//
// 覆盖三类会退化的地方：
//
//	① 半格（12.5 / 37.5 / 62.5）—— float 路径在这个位置会抖；
//	② 第三位小数 ≥ 5（2/3、1/6、3/7）—— 整数除法先截断会让它系统性偏低 0.1pp；
//	③ 第三位小数 < 5（1/7、5/6）—— 反向确认不是"一律进一位"。

import "testing"

// TestStocktakeMatchRateRoundsHalfUp 是 DEFECT-T38-03 的修复验收。
func TestStocktakeMatchRateRoundsHalfUp(t *testing.T) {
	cases := []struct {
		name      string
		noDiff    int
		submitted int
		want      float64
	}{
		{"空单（分母 0）", 0, 0, 0},
		{"负分母（兜底，不返回 NaN）", 0, -3, 0},
		{"全相符", 5, 5, 100.0},
		{"全不符", 0, 5, 0.0},
		// ① 半格：必须恰好落在 .5，不能变成 12.4 / 12.6
		{"1/8 半格", 1, 8, 12.5},
		{"3/8 半格", 3, 8, 37.5},
		{"5/8 半格", 5, 8, 62.5},
		{"1/2 半格", 1, 2, 50.0},
		// ② 第三位 ≥ 5：截断实现会给出 66.6 / 16.6 / 28.5 / 42.8
		{"2/3 应进位", 2, 3, 66.7},
		{"1/6 应进位", 1, 6, 16.7},
		{"2/7 应进位", 2, 7, 28.6},
		{"3/7 应进位", 3, 7, 42.9},
		{"5/6 应进位", 5, 6, 83.3},
		// ③ 第三位 < 5：不能一律进一位
		{"1/7 应舍", 1, 7, 14.3},
		{"1/3 应舍", 1, 3, 33.3},
		{"2/6 应舍", 2, 6, 33.3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := StocktakeMatchRate(c.noDiff, c.submitted); got != c.want {
				t.Fatalf("StocktakeMatchRate(%d, %d) = %v, want %v", c.noDiff, c.submitted, got, c.want)
			}
		})
	}
}

// TestStocktakeMatchRateIsReproducible 是 R-38-8 的"同一数字算两次一样"。
//
// 纯函数当然是确定性的 —— 这条防的不是随机，而是**日后有人把它改成
// float 运算**：`noDiff/submitted*100` 这类写法在某些 (n, s) 上会出现
// "两次调用不同结果"（编译期常量折叠 vs 运行时计算），而相符率是集团看的
// 考核指标，两个页面显示不同数字是这类指标最难解释的故障。
func TestStocktakeMatchRateIsReproducible(t *testing.T) {
	for n := 0; n <= 40; n++ {
		// noDiff ≤ submitted 是**业务不变量**（无差异行是提交行的子集）；
		// 超出它的输入没有意义（会算出 >100%），这里不假装支持。
		for s := n; s <= 40; s++ {
			if s == 0 {
				continue
			}
			first := StocktakeMatchRate(n, s)
			for i := 0; i < 3; i++ {
				if again := StocktakeMatchRate(n, s); again != first {
					t.Fatalf("StocktakeMatchRate(%d, %d) 两次调用不同：%v vs %v", n, s, first, again)
				}
			}
			// 结果必须落在 [0, 100] 且是 0.1 的整数倍（"保留 1 位小数"）。
			if first < 0 || first > 100 {
				t.Fatalf("StocktakeMatchRate(%d, %d) = %v，超出 [0,100]", n, s, first)
			}
			if scaled := first * 10; scaled != float64(int64(scaled)) {
				t.Fatalf("StocktakeMatchRate(%d, %d) = %v，小数位超过 1 位", n, s, first)
			}
		}
	}
}
