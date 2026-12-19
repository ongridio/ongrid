package mechops

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// setOf turns an id slice into a set.
func setOf(ids []uint64) map[uint64]bool {
	out := make(map[uint64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func mapsEqual(a, b map[uint64]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// idsOf extracts the sampled resource ids in draw order.
func idsOf(rows []pickedRow) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.candidate.ResourceID)
	}
	return out
}

// TestSamplingIsReproducibleForTheSameSeed is FR-107's "同 random_seed 复现同一批".
//
// The input is deliberately shuffled between the two calls: reproducibility has
// to come from the seeded RNG, not from the database's row order. A sampler that
// forgot to sort before shuffling passes the first call and fails this one.
func TestSamplingIsReproducibleForTheSameSeed(t *testing.T) {
	candidates := make([]SamplingCandidate, 0, 60)
	for i := 0; i < 30; i++ {
		candidates = append(candidates, SamplingCandidate{
			ResourceID: uint64(i + 1), ResourceType: "camera", SectionCode: "SEC-1", Dom: "dom-a",
		})
	}
	for i := 0; i < 30; i++ {
		candidates = append(candidates, SamplingCandidate{
			ResourceID: uint64(100 + i), ResourceType: "lane_device", SectionCode: "SEC-2", Dom: "dom-a",
		})
	}
	const seed = 20260401
	first := idsOf(sampleStratified(candidates, seed))

	shuffled := make([]SamplingCandidate, len(candidates))
	copy(shuffled, candidates)
	sort.Slice(shuffled, func(i, j int) bool { return shuffled[i].ResourceID > shuffled[j].ResourceID })
	second := idsOf(sampleStratified(shuffled, seed))

	if len(first) != len(second) {
		t.Fatalf("same seed produced %d vs %d rows", len(first), len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("same seed produced different samples at %d: %d vs %d", i, first[i], second[i])
		}
	}
	// A different seed must select a different SET. This needs a stratum larger
	// than the 30-row cap, otherwise the sampler takes everything and the two
	// draws are equal by construction (30 of 40 leaves C(40,30) ≈ 8e8 subsets).
	pool := make([]SamplingCandidate, 0, 40)
	for i := 0; i < 40; i++ {
		pool = append(pool, SamplingCandidate{
			ResourceID: uint64(500 + i), ResourceType: "camera", SectionCode: "SEC-9",
		})
	}
	setA := setOf(idsOf(sampleStratified(pool, 1)))
	setB := setOf(idsOf(sampleStratified(pool, 2)))
	if len(setA) != 30 || len(setB) != 30 {
		t.Fatalf("40-row stratum sampled %d/%d, want the 30 cap", len(setA), len(setB))
	}
	if mapsEqual(setA, setB) {
		t.Fatal("two different seeds produced an identical 30-of-40 sample; the seed is not reaching the RNG")
	}
}

// TestSamplingCapsThirtyPerStratumAndThreeHundredOverall pins both numbers from
// FR-107 (每层 30 条、单次 ≤300), which a "sample everything" implementation
// would silently violate.
func TestSamplingCapsThirtyPerStratumAndThreeHundredOverall(t *testing.T) {
	// One stratum with 35 assets → 30.
	big := make([]SamplingCandidate, 0, 35)
	for i := 0; i < 35; i++ {
		big = append(big, SamplingCandidate{
			ResourceID: uint64(i + 1), ResourceType: "camera", SectionCode: "SEC-1",
		})
	}
	if got := len(sampleStratified(big, 7)); got != 30 {
		t.Fatalf("one stratum of 35 sampled %d rows, want 30", got)
	}
	// 12 strata × 30 = 360 → capped at 300.
	wide := make([]SamplingCandidate, 0, 360)
	id := uint64(0)
	for s := 0; s < 12; s++ {
		for i := 0; i < 30; i++ {
			id++
			wide = append(wide, SamplingCandidate{
				ResourceID: id, ResourceType: "camera",
				SectionCode: "SEC-" + itoa10(s),
			})
		}
	}
	if got := len(sampleStratified(wide, 7)); got != 300 {
		t.Fatalf("12 strata sampled %d rows, want the 300 cap", got)
	}
}

// TestCreateLedgerCheckDrawsStratifiedItems verifies the use case end to end:
// the check is a draft, one item per picked asset, and the stratum map records
// the (type × section) buckets.
func TestCreateLedgerCheckDrawsStratifiedItems(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		h.addCandidate("dom-a", "camera", "SEC-1")
	}
	h.addCandidate("dom-a", "lane_device", "SEC-1")

	out, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q1", RandomSeed: 99, CheckCode: "LC-TEST",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if out.Check.State != mechops.LedgerCheckDraft {
		t.Fatalf("state = %q, want draft", out.Check.State)
	}
	if len(out.Items) != 4 {
		t.Fatalf("items = %d, want 4", len(out.Items))
	}
	if out.Check.StratumJSON == "" || out.Check.RandomSeed != 99 {
		t.Fatalf("check = %+v, want seed 99 and a stratum map", out.Check)
	}
	// Unique resource per item — no double sampling.
	seen := map[uint64]bool{}
	for _, it := range out.Items {
		if seen[it.ResourceID] {
			t.Fatalf("resource %d sampled twice", it.ResourceID)
		}
		seen[it.ResourceID] = true
		if it.Stratum != "camera|SEC-1" && it.Stratum != "lane_device|SEC-1" {
			t.Fatalf("unexpected stratum %q", it.Stratum)
		}
	}
}

// TestLedgerAccuracyExcludesPending is FR-107's "未判定不入分母".
func TestLedgerAccuracyExcludesPending(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		h.addCandidate("dom-a", "camera", "SEC-1")
	}
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q1", RandomSeed: 5, CheckCode: "LC-ACC",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	judge := func(idx int, result, errorType string) {
		t.Helper()
		if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[idx].ID,
			&UpdateLedgerItemInput{Result: result, ErrorType: errorType}); err != nil {
			t.Fatalf("judge item %d: %v", idx, err)
		}
	}
	judge(0, mechops.LedgerItemCorrect, "")
	judge(1, mechops.LedgerItemCorrect, "")
	judge(2, mechops.LedgerItemWrong, mechops.LedgerErrorFieldWrong)
	// item 3 stays pending

	after, err := h.svc.GetLedgerCheck(ctx, superScope(), detail.Check.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.Accuracy.Correct != 2 || after.Accuracy.Wrong != 1 || after.Accuracy.Pending != 1 {
		t.Fatalf("accuracy = %+v, want correct=2 wrong=1 pending=1", after.Accuracy)
	}
	if after.Accuracy.Decided != 3 {
		t.Fatalf("decided = %d, want 3 (pending must stay out of the denominator)", after.Accuracy.Decided)
	}
	if after.Accuracy.Accuracy != 66.67 {
		t.Fatalf("accuracy = %v, want 66.67", after.Accuracy.Accuracy)
	}
}

// TestLedgerWrongRequiresErrorType keeps the 6-class taxonomy mandatory: without
// it the remediation orders cannot be aggregated later.
func TestLedgerWrongRequiresErrorType(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		RandomSeed: 11, CheckCode: "LC-ERR",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[0].ID,
		&UpdateLedgerItemInput{Result: mechops.LedgerItemWrong}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for a wrong item without error_type", err)
	}
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[0].ID,
		&UpdateLedgerItemInput{Result: mechops.LedgerItemWrong, ErrorType: "typo"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument for an unknown error_type", err)
	}
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[0].ID,
		&UpdateLedgerItemInput{Result: mechops.LedgerItemCorrect, ErrorType: mechops.LedgerErrorExtra}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument when a correct item carries an error_type", err)
	}
}

// TestLedgerSubmitLocksTheCheck is FR-107's "提交后不可改（409）".
func TestLedgerSubmitLocksTheCheck(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")
	h.addCandidate("dom-a", "camera", "SEC-1")
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		RandomSeed: 13, CheckCode: "LC-LOCK",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[0].ID,
		&UpdateLedgerItemInput{Result: mechops.LedgerItemCorrect}); err != nil {
		t.Fatalf("judge: %v", err)
	}
	submitted, err := h.svc.SubmitLedgerCheck(ctx, superScope(), detail.Check.ID)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if submitted.Check.State != mechops.LedgerCheckSubmitted || submitted.Check.SubmittedAt == nil {
		t.Fatalf("check after submit = %+v", submitted.Check)
	}
	// Accuracy is stored at submit: 1 correct of 1 decided = 100%.
	if submitted.Check.Accuracy == nil || *submitted.Check.Accuracy != 100 {
		t.Fatalf("stored accuracy = %v, want 100", submitted.Check.Accuracy)
	}
	// Judging after submit is refused, and the second submit is a 409.
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[1].ID,
		&UpdateLedgerItemInput{Result: mechops.LedgerItemWrong, ErrorType: mechops.LedgerErrorMissing}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("update after submit err = %v, want conflict", err)
	}
	if _, err := h.svc.SubmitLedgerCheck(ctx, superScope(), detail.Check.ID); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("second submit err = %v, want conflict", err)
	}
}

// TestLedgerSubmitBlockedByOpenRemediationOrder is FR-107's "存在未关闭整改单
// 时不得提交". The remediation order is opened through the use case (T-08), and
// the block lifts as soon as the order reaches a closed state.
func TestLedgerSubmitBlockedByOpenRemediationOrder(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		RandomSeed: 17, CheckCode: "LC-REMEDY",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	item, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[0].ID,
		&UpdateLedgerItemInput{
			Result: mechops.LedgerItemWrong, ErrorType: mechops.LedgerErrorLocationWrong,
			CreateOrder: true, RemediationTitle: "桩号错误，需现场核对",
		})
	if err != nil {
		t.Fatalf("judge + open order: %v", err)
	}
	if item.OrderID == nil {
		t.Fatal("no remediation order id was attached to the item")
	}
	order, err := h.orders.GetOrder(ctx, *item.OrderID)
	if err != nil {
		t.Fatalf("load order: %v", err)
	}
	if order.Status != mechops.OrderPending || order.PrimaryResourceID != item.ResourceID {
		t.Fatalf("order = %+v, want a pending order on the sampled resource", order)
	}
	if order.IncidentID != nil {
		t.Fatal("a ledger remediation order must not pretend to come from an incident")
	}

	_, err = h.svc.SubmitLedgerCheck(ctx, superScope(), detail.Check.ID)
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("submit with an open remediation order: err = %v, want conflict", err)
	}

	// Close the order → the block lifts.
	order.Status = mechops.OrderClosed
	submitted, err := h.svc.SubmitLedgerCheck(ctx, superScope(), detail.Check.ID)
	if err != nil {
		t.Fatalf("submit after closing the order: %v", err)
	}
	if submitted.Check.State != mechops.LedgerCheckSubmitted {
		t.Fatalf("state = %q, want submitted", submitted.Check.State)
	}
}

// TestLedgerRemediationOrderRequiresWrongItem guards the ordering: an order may
// only be opened for an item judged wrong.
func TestLedgerRemediationOrderRequiresWrongItem(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		RandomSeed: 19, CheckCode: "LC-ORDER-GUARD",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := h.svc.UpdateLedgerItem(ctx, superScope(), detail.Check.ID, detail.Items[0].ID,
		&UpdateLedgerItemInput{Result: mechops.LedgerItemCorrect, CreateOrder: true}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument when opening an order for a correct item", err)
	}
	if len(h.orders.orders) != 0 {
		t.Fatalf("orders = %d, want 0 (nothing must be created on a refused call)", len(h.orders.orders))
	}
}

// TestLedgerCheckReadIsDomainScoped covers the fail-closed read guard: a section
// operator whose domains hold none of the sampled assets gets 403, not a partial
// view of another centre's accuracy.
func TestLedgerCheckReadIsDomainScoped(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		RandomSeed: 23, CheckCode: "LC-SCOPE",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Same section, different domain.
	foreign := Scope{UserID: 9, UserName: "sec-b", Role: RoleSection, Domains: []string{"dom-b"}}
	if _, err := h.svc.GetLedgerCheck(ctx, foreign, detail.Check.ID); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("cross-domain read err = %v, want forbidden", err)
	}
	// The owning section still reads it.
	owner := Scope{UserID: 10, UserName: "sec-a", Role: RoleSection, Domains: []string{"dom-a"}}
	if _, err := h.svc.GetLedgerCheck(ctx, owner, detail.Check.ID); err != nil {
		t.Fatalf("owning section read: %v", err)
	}
}
