package mechops

import (
	"context"
	"fmt"
	"sort"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// S0b test doubles: ledger + orders.
//
// Same convention as s0_fakes_test.go — each fake embeds the consumer interface
// it replaces, so only the methods a test actually drives are implemented.
// ---------------------------------------------------------------------------

type fakeLedgerRepo struct {
	LedgerRepo
	candidates []SamplingCandidate
	checks     map[uint64]*mechops.LedgerCheck
	items      map[uint64][]*mechops.LedgerCheckItem
	// resourceDom maps resource id → dom so the domain guard can be exercised.
	resourceDom map[uint64]string
	nextCheck   uint64
	nextItem    uint64
	// submitted counts SubmitCheck calls so a test can assert the lock was
	// attempted exactly once.
	submitted int
}

func newFakeLedgerRepo() *fakeLedgerRepo {
	return &fakeLedgerRepo{
		checks:      map[uint64]*mechops.LedgerCheck{},
		items:       map[uint64][]*mechops.LedgerCheckItem{},
		resourceDom: map[uint64]string{},
	}
}

func (f *fakeLedgerRepo) SamplingCandidates(_ context.Context, domains []string) ([]SamplingCandidate, error) {
	out := make([]SamplingCandidate, 0, len(f.candidates))
	for _, c := range f.candidates {
		if len(domains) == 0 {
			out = append(out, c)
			continue
		}
		for _, d := range domains {
			if c.Dom == d {
				out = append(out, c)
				break
			}
		}
	}
	return out, nil
}

func (f *fakeLedgerRepo) CreateCheck(_ context.Context, c *mechops.LedgerCheck, items []*mechops.LedgerCheckItem) error {
	f.nextCheck++
	c.ID = f.nextCheck
	stored := *c
	f.checks[c.ID] = &stored
	for _, it := range items {
		f.nextItem++
		it.ID = f.nextItem
		it.CheckID = c.ID
		f.items[c.ID] = append(f.items[c.ID], it)
	}
	return nil
}

func (f *fakeLedgerRepo) GetCheck(_ context.Context, id uint64) (*mechops.LedgerCheck, error) {
	if c, ok := f.checks[id]; ok {
		// Hand out a copy: the use case mutates the object it loaded (state,
		// submitted_at, accuracy) before calling SubmitCheck, and a shared
		// pointer would make the fake's own lock predicate self-satisfy.
		dup := *c
		return &dup, nil
	}
	return nil, fmt.Errorf("%w: ledger check", errs.ErrNotFound)
}

func (f *fakeLedgerRepo) GetCheckByCode(_ context.Context, code string) (*mechops.LedgerCheck, error) {
	for _, c := range f.checks {
		if c.CheckCode == code {
			dup := *c
			return &dup, nil
		}
	}
	return nil, fmt.Errorf("%w: ledger check", errs.ErrNotFound)
}

func (f *fakeLedgerRepo) ListChecks(_ context.Context, _ Page, period, state string, _ []string) ([]*mechops.LedgerCheck, int64, error) {
	out := []*mechops.LedgerCheck{}
	for _, c := range f.checks {
		if period != "" && c.Period != period {
			continue
		}
		if state != "" && c.State != state {
			continue
		}
		dup := *c
		out = append(out, &dup)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, int64(len(out)), nil
}

func (f *fakeLedgerRepo) ListItems(_ context.Context, checkID uint64) ([]*mechops.LedgerCheckItem, error) {
	return f.items[checkID], nil
}

func (f *fakeLedgerRepo) GetItem(_ context.Context, checkID, itemID uint64) (*mechops.LedgerCheckItem, error) {
	for _, it := range f.items[checkID] {
		if it.ID == itemID {
			return it, nil
		}
	}
	return nil, fmt.Errorf("%w: ledger item", errs.ErrNotFound)
}

func (f *fakeLedgerRepo) UpdateItem(_ context.Context, item *mechops.LedgerCheckItem) error {
	for _, it := range f.items[item.CheckID] {
		if it.ID == item.ID {
			*it = *item
			return nil
		}
	}
	return fmt.Errorf("%w: ledger item", errs.ErrNotFound)
}

func (f *fakeLedgerRepo) SubmitCheck(_ context.Context, c *mechops.LedgerCheck) error {
	f.submitted++
	stored, ok := f.checks[c.ID]
	if !ok {
		return fmt.Errorf("%w: ledger check", errs.ErrNotFound)
	}
	if stored.State != mechops.LedgerCheckDraft {
		return fmt.Errorf("%w: ledger check %d is already submitted", errs.ErrConflict, c.ID)
	}
	stored.State = c.State
	stored.Accuracy = c.Accuracy
	stored.SubmittedAt = c.SubmittedAt
	return nil
}

func (f *fakeLedgerRepo) CountItemsByResult(_ context.Context, checkID uint64) (map[string]int64, error) {
	out := map[string]int64{}
	for _, it := range f.items[checkID] {
		out[it.Result]++
	}
	return out, nil
}

func (f *fakeLedgerRepo) CountItemsInDomains(_ context.Context, checkID uint64, domains []string) (int64, error) {
	var n int64
	for _, it := range f.items[checkID] {
		res, ok := f.resourceDom[it.ResourceID]
		if !ok {
			continue
		}
		if len(domains) == 0 {
			n++
			continue
		}
		for _, d := range domains {
			if res == d {
				n++
				break
			}
		}
	}
	return n, nil
}

type fakeOrderRepo struct {
	OrderRepo
	orders map[uint64]*mechops.WorkOrder
	nextID uint64
}

func newFakeOrderRepo() *fakeOrderRepo {
	return &fakeOrderRepo{orders: map[uint64]*mechops.WorkOrder{}}
}

func (f *fakeOrderRepo) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("%w: order", errs.ErrNotFound)
}

func (f *fakeOrderRepo) CreateOrder(_ context.Context, o *mechops.WorkOrder, _ *mechops.WorkOrderEvent) error {
	f.nextID++
	o.ID = f.nextID
	f.orders[o.ID] = o
	return nil
}

// ledgerService builds a Service with the ledger + order collaborators wired.
type ledgerService struct {
	svc       *Service
	ledger    *fakeLedgerRepo
	orders    *fakeOrderRepo
	resources *fakeResourceRepo
}

func newLedgerService(t *testing.T) *ledgerService {
	t.Helper()
	base := newS0Service(t)
	ledger := newFakeLedgerRepo()
	orders := newFakeOrderRepo()
	base.svc.dep.Ledger = ledger
	base.svc.dep.Orders = orders
	return &ledgerService{svc: base.svc, ledger: ledger, orders: orders, resources: base.resources}
}

// addCandidate registers one sampling candidate backed by a real fake resource
// so domain checks in the use case can resolve it.
func (h *ledgerService) addCandidate(dom, resourceType, section string) SamplingCandidate {
	res := h.resources.add(&mechops.Resource{
		ResourceCode: fmt.Sprintf("%s-%s-%03d", resourceType, section, len(h.ledger.candidates)+1),
		Name:         resourceType, ResourceType: resourceType,
		SiteID: 1, SectionCode: section, Dom: dom,
	}, mechops.LifecycleInService)
	c := SamplingCandidate{
		ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceType: resourceType,
		SectionCode: section, Dom: dom,
	}
	h.ledger.candidates = append(h.ledger.candidates, c)
	h.ledger.resourceDom[res.ID] = dom
	return c
}
