package mechops

// T-31 P3 复验（QA / 严过关）：**80 档下的贡献值分配**。
//
// P3 把一批现场从 100 档降到 80 档（matched_local）。预算变了，但
// `Σ contributions == score` 这条验收硬约束与预算无关 —— 它必须**仍然**成立。
// 本文件不抄 allocateContributions 的实现，而是照设计 §4.3 的整数最大余数法
// **独立再写一遍**，逐格比对，然后手算几个预算 80 的算例（商/余数写在注释里，
// 便于人工复核，不引设计文档的结果表）。
//
// 覆盖：
//
//	① n=3 / 预算 80：独立重算逐格一致 + Σ == 80 + 每行 >= 1
//	② n=8 / 预算 80：同上（视图层被 Top-5 截断，只有算法层能测到 8）
//	③ 边界：raw 全零 / 全等 / 含负值（防御）在 80 档下同样成立

import (
	"sort"
	"testing"
)

// qa2Allocate 是设计 §4.3 的**第二次独立实现**（不是复制被测代码）。
//
// 与上一轮验证（root_cause_verify_test.go 的 oracleAllocate）刻意写得不同：
// 这里把"保底 1"单独放在 base 里、只让 weight 参与比例，任一处理解偏差都会与
// 实现分叉。
func qa2Allocate(raws []int, budget int) []int {
	n := len(raws)
	if n == 0 {
		panic("qa2: no candidates")
	}
	if budget < n {
		panic("qa2: budget cannot cover n")
	}
	base := make([]int, n)
	weight := make([]int, n)
	sum := 0
	for i, raw := range raws {
		base[i] = 1
		if raw > 0 {
			weight[i] = raw
		}
		sum += weight[i]
	}
	if sum == 0 {
		// 没有证据（自证候选 / 全是兜底行）：等分，且不与 0 相除。
		for i := range weight {
			weight[i] = 1
		}
		sum = n
	}
	spare := budget - n
	quot := make([]int, n)
	rem := make([]int, n)
	used := 0
	for i := range weight {
		quot[i] = weight[i] * spare / sum
		rem[i] = weight[i] * spare % sum
		used += quot[i]
	}
	// 零头按 (余数降序, 权重降序, 下标升序) 分给前 k 名。
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		x, y := idx[a], idx[b]
		if rem[x] != rem[y] {
			return rem[x] > rem[y]
		}
		if weight[x] != weight[y] {
			return weight[x] > weight[y]
		}
		return x < y
	})
	for k := 0; k < spare-used; k++ {
		quot[idx[k]]++
	}
	out := make([]int, n)
	for i := range out {
		out[i] = base[i] + quot[i]
	}
	return out
}

// TestQA2AllocateAtBudget80 是 P3 的直接后果：预算从 100 掉到 80，
// `Σ contributions == 80` 必须由算法自身保证，而不是靠"预算恰好是 100"蒙对
// （100 档全绿完全可能只是因为分工公式在 100 上凑巧走通）。
func TestQA2AllocateAtBudget80(t *testing.T) {
	cases := []struct {
		name   string
		raws   []int
		budget int
		want   []int
		calc   string
	}{
		{
			// 80 档 + 3 条候选（症状证据设备的典型规模）。
			name: "n=3/预算80", raws: []int{48, 30, 12}, budget: 80,
			// spare = 80-3 = 77，sum = 90
			//   q = 77*48/90=41(r6), 77*30/90=25(r60), 77*12/90=10(r24) → Σq=76
			//   deficit 1 → 余数最大是 B(60) → B+1
			//   out = 42, 27, 11 → Σ = 80
			want: []int{42, 27, 11},
			calc: "spare=77,sum=90,q=41/25/10,deficit=1→B",
		},
		{
			// 80 档 + 8 条候选（视图层会截到 5，所以只有算法层能到这里）。
			name: "n=8/预算80", raws: []int{48, 30, 24, 18, 12, 6, 6, 0}, budget: 80,
			// spare = 72，sum = 144 → q = raw*72/144 = raw/2（整除，余数全 0）
			//   q = 24,15,12,9,6,3,3,0 → Σq=72，deficit 0
			//   out = 25,16,13,10,7,4,4,1 → Σ = 80
			want: []int{25, 16, 13, 10, 7, 4, 4, 1},
			calc: "spare=72,sum=144,q=raw/2,deficit=0",
		},
		{
			// 全等 raw：零头按"下标小者优先"（= 排好序的候选顺序）。
			name: "n=5/全等/预算80", raws: []int{20, 20, 20, 20, 20}, budget: 80,
			// spare = 75，sum = 100 → q = 75*20/100 = 15 各一条 → Σq=75，deficit 0
			//   out = 16 × 5 → Σ = 80
			want: []int{16, 16, 16, 16, 16},
			calc: "spare=75,sum=100,q=15*5,deficit=0",
		},
		{
			// raw 全零（自证候选 / 全是兜底行）：等分。
			name: "n=4/全零/预算80", raws: []int{0, 0, 0, 0}, budget: 80,
			// 权重全 1 → sum=4，spare=76 → q=19 各一条 → out = 20 × 4
			want: []int{20, 20, 20, 20},
			calc: "spare=76,sum=4,q=19*4,deficit=0",
		},
		{
			// 负因子防御：负值按 0 处理，不许把别人抬上去。
			name: "含负数/预算80", raws: []int{-5, 10, 10}, budget: 80,
			// 权重 0,10,10 → sum=20，spare=77
			//   q = 0, 38(r10), 38(r10) → Σq=76，deficit 1
			//   余数平手 → 权重平手 → 下标 1 先 → out = 1, 40, 39 → Σ = 80
			want: []int{1, 40, 39},
			calc: "spare=77,sum=20,q=0/38/38,deficit=1→idx1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := allocateContributions(append([]int{}, tc.raws...), tc.budget)
			oracle := qa2Allocate(append([]int{}, tc.raws...), tc.budget)

			if len(got) != len(tc.raws) {
				t.Fatalf("长度 = %d, want %d", len(got), len(tc.raws))
			}
			sum := 0
			for i := range got {
				if got[i] < 1 {
					t.Fatalf("第 %d 条 contribution = %d, want >= 1（保底被去掉）", i, got[i])
				}
				if got[i] != oracle[i] {
					t.Fatalf("第 %d 条 = %d, 独立重算 = %d（raws=%v budget=%d got=%v oracle=%v）",
						i, got[i], oracle[i], tc.raws, tc.budget, got, oracle)
				}
				if got[i] != tc.want[i] {
					t.Fatalf("第 %d 条 = %d, 手算 = %d（%s；raws=%v budget=%d got=%v）",
						i, got[i], tc.want[i], tc.calc, tc.raws, tc.budget, got)
				}
				sum += got[i]
			}
			if sum != tc.budget {
				t.Fatalf("Σ = %d != budget %d（这一档的 score 是 80，和必须等于它）", sum, tc.budget)
			}
		})
	}
}

// TestQA2Budget80IsTheMatchedLocalTier 钉住"80 档就是 matched_local"这件事，
// 免得将来有人调表把 matched_local 挪到 100 而测试仍然全绿。
func TestQA2Budget80IsTheMatchedLocalTier(t *testing.T) {
	if got := RootCauseBudgetOf(ModeMatchedLocal); got != 80 {
		t.Fatalf("matched_local 预算 = %d, want 80（P3 的复验基线就是这个值）", got)
	}
	if got := RootCauseBudgetOf(ModeMatchedTopology); got != 100 {
		t.Fatalf("matched_topology 预算 = %d, want 100", got)
	}
}
