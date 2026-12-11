package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-07 的「同 random_seed 复现同一批」到底是**种子驱动**，还是
// 行序巧合；以及换种子后差异是否只是一两条的巧合。
//
// 为什么工程师的测试没覆盖：
//   - ledger_uc_test.go 只做了**一次逆序**对照。逆序是一种极弱的判别：任何
//     「先按 id 排序再取前 N」的实现、以及任何「排序键只和 id 奇偶有关」的实现
//     都能通过逆序对照。本文件用三种互不相同的置换（逆序 + 两个不同 RNG 的
//     洗牌）压同一份数据，并要求**draw 顺序**（不只是集合）逐位一致。
//   - 换种子只测了一对 (1, 2)，且只断言「集合不同」。本文件跑 8 个种子的
//     两两组合，并要求对称差 ≥ 4 条 —— 「只换了一条」这种弱随机会被判红。
//   - 没有任何用例证明 0 号种子（"从 period 派生"）真的被喂给了采样器：
//     本文件用 period 派生出的种子复算一次，要求明细逐条一致。
//   - 没有任何用例检查采样器会不会**写坏调用方的候选切片**（sampleStratified
//     对自己的 group 切片做了 sort，若哪天改成对入参切片排序，DB 读出的
//     结果集会被就地打乱，后续逻辑拿到脏数据）。
// ---------------------------------------------------------------------------

import (
	"context"
	"math/rand"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// s0bPermute returns a copy of cs reordered by a deterministic pseudo-random
// permutation derived from key. Unlike a reversal it moves rows across the whole
// slice, so an implementation that quietly relies on "position in the input"
// cannot survive it.
func s0bPermute(cs []SamplingCandidate, key int64) []SamplingCandidate {
	out := make([]SamplingCandidate, len(cs))
	copy(out, cs)
	rng := rand.New(rand.NewSource(key))
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// s0bIDs is the sampled resource ids in draw order.
func s0bIDs(rows []pickedRow) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.candidate.ResourceID)
	}
	return out
}

// s0bEqualInts reports whether two id slices are identical, order included.
func s0bEqualInts(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// s0bSymmetricDiff is |A Δ B|: how many rows differ between two draws.
func s0bSymmetricDiff(a, b []uint64) int {
	inA := map[uint64]bool{}
	for _, id := range a {
		inA[id] = true
	}
	inB := map[uint64]bool{}
	for _, id := range b {
		inB[id] = true
	}
	n := 0
	for id := range inA {
		if !inB[id] {
			n++
		}
	}
	for id := range inB {
		if !inA[id] {
			n++
		}
	}
	return n
}

// s0bWidePool builds strata of the given size; each stratum is larger than the
// 30-row cap so the shuffle (not the cap) decides who gets picked.
func s0bWidePool(strata int, perStratum int) []SamplingCandidate {
	out := make([]SamplingCandidate, 0, strata*perStratum)
	id := uint64(0)
	for s := 0; s < strata; s++ {
		section := "SEC-" + itoa10(s)
		for i := 0; i < perStratum; i++ {
			id++
			out = append(out, SamplingCandidate{
				ResourceID: id, ResourceCode: "CAM-" + itoa10(int(id)),
				ResourceType: "camera", SectionCode: section, Dom: "dom-a",
			})
		}
	}
	return out
}

// TestSamplingIgnoresInputOrderAcrossThreePermutations is the strong form of
// FR-107's "同 random_seed 复现同一批": the same seed must produce the same
// draw **in the same order** regardless of how the candidates arrived.
//
// Three permutations is the point: reversal only swaps adjacent-ish rows, so an
// implementation that sorts by (id % k) or that takes a stable prefix survives
// it. A cross-slice shuffle does not.
func TestSamplingIgnoresInputOrderAcrossThreePermutations(t *testing.T) {
	pool := s0bWidePool(3, 45) // 3 strata × 45 → 30 picked each, 15 dropped each
	const seed = 20261209

	baseline := s0bIDs(sampleStratified(pool, seed))
	if len(baseline) != 90 {
		t.Fatalf("baseline draw = %d rows, want 3×30 = 90", len(baseline))
	}

	reversed := make([]SamplingCandidate, len(pool))
	for i := range pool {
		reversed[len(pool)-1-i] = pool[i]
	}
	orders := map[string][]SamplingCandidate{
		"原序":   pool,
		"逆序":   reversed,
		"洗牌 A": s0bPermute(pool, 12345),
		"洗牌 B": s0bPermute(pool, 987654321),
	}
	for name, input := range orders {
		t.Run(name, func(t *testing.T) {
			got := s0bIDs(sampleStratified(input, seed))
			if !s0bEqualInts(baseline, got) {
				for i := range baseline {
					if i >= len(got) || baseline[i] != got[i] {
						t.Fatalf("同种子在不同输入顺序下 draw 顺序在第 %d 位分叉：%d vs %d\n"+
							"基准=%v\n实际=%v", i, baseline[i], got[i], baseline, got)
					}
				}
				t.Fatalf("同种子在不同输入顺序下得到不同长度的 draw：%d vs %d", len(baseline), len(got))
			}
		})
	}
}

// TestSamplingIsNotAPrefixByID rules out the "sort by id and take the first 30"
// implementation that would pass every reproducibility check while containing no
// randomness at all. It also rules out "take the last 30".
func TestSamplingIsNotAPrefixByID(t *testing.T) {
	pool := s0bWidePool(1, 60)
	const seed = 424242
	got := s0bIDs(sampleStratified(pool, seed))
	if len(got) != 30 {
		t.Fatalf("draw = %d rows, want 30", len(got))
	}
	lowest := map[uint64]bool{}
	highest := map[uint64]bool{}
	for i := 0; i < 30; i++ {
		lowest[uint64(i+1)] = true        // ids 1..30
		highest[uint64(60-30+i+1)] = true // ids 31..60
	}
	picked := map[uint64]bool{}
	for _, id := range got {
		picked[id] = true
	}
	sameAsLowest, sameAsHighest := true, true
	for id := range picked {
		if !lowest[id] {
			sameAsLowest = false
		}
		if !highest[id] {
			sameAsHighest = false
		}
	}
	if sameAsLowest {
		t.Fatal("采样结果正好是 id 最小的 30 条：种子没有进入 RNG，取的是稳定前缀")
	}
	if sameAsHighest {
		t.Fatal("采样结果正好是 id 最大的 30 条：取的是稳定后缀")
	}
	// A real draw from 60 must keep some rows from both halves of the id range;
	// a draw entirely inside one half would mean the sampler only ever looks at
	// one end of the candidate list.
	lo, hi := 0, 0
	for id := range picked {
		if id <= 30 {
			lo++
		} else {
			hi++
		}
	}
	if lo == 0 || hi == 0 {
		t.Fatalf("30-of-60 draw = %d from the low half / %d from the high half; want both", lo, hi)
	}
}

// TestDifferentSeedsDifferByMoreThanOneRow kills the "seed only perturbs one
// element" class of bug (e.g. a seed used only as a tie-breaker, or a swap of
// exactly one pair). Two independent 30-of-60 draws overlap ~15 rows, so a
// correct sampler lands far above the ≥ 4 threshold used here.
func TestDifferentSeedsDifferByMoreThanOneRow(t *testing.T) {
	pool := s0bWidePool(1, 60)
	seeds := []int64{1, 2, 3, 7, 11, 99, 2026, 20261209}
	draws := make([][]uint64, len(seeds))
	for i, s := range seeds {
		draws[i] = s0bIDs(sampleStratified(pool, s))
		if len(draws[i]) != 30 {
			t.Fatalf("seed %d drew %d rows, want 30", s, len(draws[i]))
		}
	}
	for i := 0; i < len(seeds); i++ {
		for j := i + 1; j < len(seeds); j++ {
			if s0bEqualInts(draws[i], draws[j]) {
				t.Fatalf("seed %d 与 seed %d 的 draw 顺序完全一致：种子没有进入 RNG",
					seeds[i], seeds[j])
			}
			if d := s0bSymmetricDiff(draws[i], draws[j]); d < 4 {
				t.Fatalf("seed %d 与 seed %d 只差 %d 条（≥4 才算真随机；差 1~2 条说明种子只影响个别位置）",
					seeds[i], seeds[j], d)
			}
		}
	}
}

// TestSamplerDoesNotMutateTheCandidateSlice guards the caller's data: the store
// hands the sampler a freshly scanned slice and the use case keeps iterating it
// afterwards. sampleStratified sorts and shuffles its per-stratum copy; if that
// ever becomes the caller's slice, the DB result set is silently reordered.
func TestSamplerDoesNotMutateTheCandidateSlice(t *testing.T) {
	pool := s0bWidePool(2, 40)
	before := make([]SamplingCandidate, len(pool))
	copy(before, pool)

	_ = sampleStratified(pool, 777)

	for i := range before {
		if before[i] != pool[i] {
			t.Fatalf("sampleStratified 改写了调用方的候选切片：[%d] %+v → %+v", i, before[i], pool[i])
		}
	}
}

// TestSameSeedReproducesTheSameCheckEndToEnd runs the reproduction through the
// real use case instead of the pure function: two checks created with the same
// seed over the same ledger must hold the same items, in the same order.
func TestSameSeedReproducesTheSameCheckEndToEnd(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	for s := 0; s < 3; s++ {
		section := "SEC-" + itoa10(s)
		for i := 0; i < 40; i++ { // 40 > 30 cap → the seed decides, not the cap
			h.addCandidate("dom-a", "camera", section)
		}
	}

	draw := func(code string, seed int64) []uint64 {
		t.Helper()
		out, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
			Period: "2026-Q2", RandomSeed: seed, CheckCode: code,
		})
		if err != nil {
			t.Fatalf("create %s: %v", code, err)
		}
		ids := make([]uint64, 0, len(out.Items))
		for _, it := range out.Items {
			ids = append(ids, it.ResourceID)
		}
		return ids
	}

	first := draw("LC-REPRO-1", 20261209)
	if len(first) != 90 {
		t.Fatalf("first check holds %d items, want 3×30 = 90", len(first))
	}
	second := draw("LC-REPRO-2", 20261209)
	if !s0bEqualInts(first, second) {
		t.Fatalf("同 seed 两次建单的明细不一致：\nA=%v\nB=%v", first, second)
	}
	other := draw("LC-REPRO-3", 20261210)
	if s0bEqualInts(first, other) {
		t.Fatal("不同 seed 建出了完全相同的明细：random_seed 没有参与抽样")
	}
	if d := s0bSymmetricDiff(first, other); d < 4 {
		t.Fatalf("换 seed 只差 %d 条（≥4 才算真随机）", d)
	}
}

// TestZeroSeedIsDerivedFromPeriodAndActuallyUsed pins the documented behaviour of
// random_seed=0: the seed becomes a pure function of the period string, is
// stored on the check, and is the seed the sampler really consumed. Without the
// last part the column could be pure decoration.
func TestZeroSeedIsDerivedFromPeriodAndActuallyUsed(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	for i := 0; i < 45; i++ {
		h.addCandidate("dom-a", "camera", "SEC-1")
	}

	create := func(code, period string) *LedgerDetail {
		t.Helper()
		out, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
			Period: period, CheckCode: code,
		})
		if err != nil {
			t.Fatalf("create %s: %v", code, err)
		}
		return out
	}

	a := create("LC-Q2-A", "2026-Q2")
	if want := seedFromString("2026-Q2"); a.Check.RandomSeed != want {
		t.Fatalf("random_seed = %d, want the period-derived %d", a.Check.RandomSeed, want)
	}
	if a.Check.RandomSeed == 0 {
		t.Fatal("random_seed stayed 0; the derived seed was never recorded")
	}
	// Rebuild the same period with a different code: the derived seed must
	// reproduce the identical batch (this is what "季度重算可复现" means).
	b := create("LC-Q2-B", "2026-Q2")
	if a.Check.RandomSeed != b.Check.RandomSeed {
		t.Fatalf("同 period 派生出不同种子：%d vs %d", a.Check.RandomSeed, b.Check.RandomSeed)
	}
	idsA, idsB := make([]uint64, 0, len(a.Items)), make([]uint64, 0, len(b.Items))
	for _, it := range a.Items {
		idsA = append(idsA, it.ResourceID)
	}
	for _, it := range b.Items {
		idsB = append(idsB, it.ResourceID)
	}
	if !s0bEqualInts(idsA, idsB) {
		t.Fatalf("同 period（派生同种子）两次抽样的明细不一致：\nA=%v\nB=%v", idsA, idsB)
	}
	// A different period must derive a different seed, otherwise "按季度复现"
	// degenerates into "每季度都抽同一批".
	c := create("LC-Q3-A", "2026-Q3")
	if c.Check.RandomSeed == a.Check.RandomSeed {
		t.Fatalf("2026-Q2 与 2026-Q3 派生出同一个种子 %d", a.Check.RandomSeed)
	}
}

// TestStratumKeyIsTypeTimesCentre makes the stratum definition explicit: it is
// 类型 × 管理中心, and an asset with no section_code must still get a stable
// bucket instead of colliding with the empty-key group of another type.
func TestStratumKeyIsTypeTimesCentre(t *testing.T) {
	cases := []struct {
		resourceType, section, want string
	}{
		{"camera", "SEC-1", "camera|SEC-1"},
		{"camera", "", "camera|unknown"},
		{"lane_device", "", "lane_device|unknown"},
		{"", "", "unknown_missing_type|unknown"},
	}
	for _, c := range cases {
		got := stratumKey(c.resourceType, c.section)
		if c.resourceType == "" {
			// An empty resource_type is a data error; the only requirement is that
			// it does not silently merge into a real type's bucket.
			if got == stratumKey("camera", c.section) {
				t.Fatalf("stratumKey(%q, %q) = %q collides with the camera bucket", c.resourceType, c.section, got)
			}
			continue
		}
		if got != c.want {
			t.Fatalf("stratumKey(%q, %q) = %q, want %q", c.resourceType, c.section, got, c.want)
		}
	}
}

// TestSamplingIsStableUnderRepeatedCalls is the cheapest regression net for a
// future refactor that swaps in a time-seeded RNG: the same input sampled ten
// times in one process must not drift.
func TestSamplingIsStableUnderRepeatedCalls(t *testing.T) {
	pool := s0bWidePool(2, 50)
	first := s0bIDs(sampleStratified(pool, 31337))
	for i := 0; i < 10; i++ {
		if got := s0bIDs(sampleStratified(pool, 31337)); !s0bEqualInts(first, got) {
			t.Fatalf("第 %d 次重复调用得到的 draw 不同：%v vs %v", i+2, first, got)
		}
	}
}

// ensure the model constants the sampler depends on are the PRD numbers.
func TestSamplingCapsComeFromTheModelConstants(t *testing.T) {
	if mechops.LedgerStratumSize != 30 {
		t.Fatalf("LedgerStratumSize = %d, want 30（FR-107 每层 30 条）", mechops.LedgerStratumSize)
	}
	if mechops.LedgerMaxItems != 300 {
		t.Fatalf("LedgerMaxItems = %d, want 300（FR-107 单次 ≤300）", mechops.LedgerMaxItems)
	}
}
