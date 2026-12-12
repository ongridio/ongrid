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
	// updates 记下每一次 UpdateOrder（T-21 的"已标注 → 放行且真的关单了"靠它）。
	updates []*mechops.WorkOrder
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

// UpdateOrder 落状态并记一次调用。不实现它的话，任何走通关单路径的用例都会
// 在嵌入的 nil 接口上 panic（而不是得到一条可读的断言失败）。
func (f *fakeOrderRepo) UpdateOrder(_ context.Context, o *mechops.WorkOrder, _ *mechops.WorkOrderEvent) error {
	if _, ok := f.orders[o.ID]; !ok {
		return fmt.Errorf("%w: order", errs.ErrNotFound)
	}
	f.orders[o.ID] = o
	f.updates = append(f.updates, o)
	return nil
}

// ListOrderEvents 返回空事件链：关单后 GetOrder 会读它，不可用之字形同一个
// panic 问题。
func (f *fakeOrderRepo) ListOrderEvents(_ context.Context, _ uint64) ([]*mechops.WorkOrderEvent, error) {
	return []*mechops.WorkOrderEvent{}, nil
}

func (f *fakeOrderRepo) CreateOrder(_ context.Context, o *mechops.WorkOrder, _ *mechops.WorkOrderEvent) error {
	f.nextID++
	o.ID = f.nextID
	f.orders[o.ID] = o
	return nil
}

// ListOrders 按真实谓词过滤（T-26 的「同设备组 24h 在途单」与 T-29 的判重
// 都依赖它）。不做成返回全部：那样"提示既有单""命中判重"的用例会在无关数据
// 上假绿 —— 而这正是 fake 与真实 SQL 之间最容易漂移的地方。
func (f *fakeOrderRepo) ListOrders(_ context.Context, q ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	out := make([]*mechops.WorkOrder, 0, len(f.orders))
	for _, o := range f.orders {
		if len(q.PrimaryResourceIDs) > 0 {
			hit := false
			for _, id := range q.PrimaryResourceIDs {
				if o.PrimaryResourceID == id {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		if q.CreatedAfter != nil && !o.CreatedAt.After(*q.CreatedAfter) {
			continue
		}
		if q.Status != "" && o.Status != q.Status {
			continue
		}
		// T-29 的三个新谓词。缺了它们，判重用例会在"没过滤 = 全部命中"上
		// 得出与生产相反的结论。
		if q.FaID > 0 && (o.FaID == nil || *o.FaID != q.FaID) {
			continue
		}
		if q.FaultFamily != "" && o.FaultFamily != q.FaultFamily {
			continue
		}
		if q.IncidentID > 0 && (o.IncidentID == nil || *o.IncidentID != q.IncidentID) {
			continue
		}
		// LiveSince 的谓词与 store/order.go 逐字对应（status<>cancelled AND
		// (status<>closed OR closed_at>since)）。
		if q.LiveSince != nil {
			if o.Status == mechops.OrderCancelled {
				continue
			}
			if o.Status == mechops.OrderClosed && (o.ClosedAt == nil || !o.ClosedAt.After(*q.LiveSince)) {
				continue
			}
		}
		out = append(out, o)
	}
	// 按 id 升序：断言与接口输出都要可复现（map 迭代无序）。
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID < out[j-1].ID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, int64(len(out)), nil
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
