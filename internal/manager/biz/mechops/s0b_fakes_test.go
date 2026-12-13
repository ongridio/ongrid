package mechops

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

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
	// events 是 T-30 追加出来的事件（成本留痕 / 超时升级）。ListOrderEvents
	// 返回它，于是"详情里的 cost.blockers 会不会因为一条 part_issued 而变"
	// 这类断言不需要真库。
	events []*mechops.WorkOrderEvent
	// costWrites 记下每一次 UpdateOrderCost 的入参（"快照只冻结一次"靠它断言：
	// 第二次补录时快照字段必须是 nil，也就是**没有重新读 settings**）。
	costWrites []OrderCostWrite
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
//
// 事件也一并追加（T-30）：超时升级的断言是"只写了一条 escalated 事件"，
// 替身吞掉事件会让幂等性看起来永远成立。
func (f *fakeOrderRepo) UpdateOrder(_ context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	if _, ok := f.orders[o.ID]; !ok {
		return fmt.Errorf("%w: order", errs.ErrNotFound)
	}
	f.orders[o.ID] = o
	f.updates = append(f.updates, o)
	if ev != nil {
		f.events = append(f.events, ev)
	}
	return nil
}

// ListOrderEvents 返回本替身累积的事件链（T-30 之前它恒为空：没有用例追加过）。
func (f *fakeOrderRepo) ListOrderEvents(_ context.Context, _ uint64) ([]*mechops.WorkOrderEvent, error) {
	if f.events == nil {
		return []*mechops.WorkOrderEvent{}, nil
	}
	out := make([]*mechops.WorkOrderEvent, len(f.events))
	copy(out, f.events)
	return out, nil
}

// addEvent 预置一条事件（测试用：模拟 T-55 的 part_issued 已存在）。
func (f *fakeOrderRepo) addEvent(ev *mechops.WorkOrderEvent) {
	f.events = append(f.events, ev)
}

// UpdateOrderCost 复刻 store 的语义，**包括 COALESCE 快照**。
//
// 复刻而不是留空：快照 write-once 是 T-30 最核心的语义（"改费率后老单不变"），
// 替身若用"直接覆盖"实现，那条断言会在假绿上通过。真实 SQL 由
// store/order_cost_test.go 单独验证，两层各测自己那一半。
func (f *fakeOrderRepo) UpdateOrderCost(_ context.Context, w OrderCostWrite, ev *mechops.WorkOrderEvent) error {
	o, ok := f.orders[w.OrderID]
	if !ok {
		return fmt.Errorf("%w: order", errs.ErrNotFound)
	}
	f.costWrites = append(f.costWrites, w)
	if w.LaborMinutes != nil {
		o.LaborMinutes = w.LaborMinutes
	}
	if w.PartsCostCent != nil {
		o.PartsCostCent = w.PartsCostCent
	}
	if w.ContractorCostCent != nil {
		o.ContractorCostCent = w.ContractorCostCent
	}
	// COALESCE(col, ?)：只在行上为 NULL 时写入。
	if w.LaborRateCent != nil && o.LaborRateCent == nil {
		o.LaborRateCent = w.LaborRateCent
	}
	if w.DowntimeLossRateCent != nil && o.DowntimeLossRateCent == nil {
		o.DowntimeLossRateCent = w.DowntimeLossRateCent
	}
	if ev != nil {
		f.events = append(f.events, ev)
	}
	return nil
}

// ListOrdersForSLAScan 复刻 store 的三道闸（顺序无关，结果必须一致）。
func (f *fakeOrderRepo) ListOrdersForSLAScan(_ context.Context, now time.Time, limit int) ([]*SLAHistoryRow, error) {
	out := make([]*SLAHistoryRow, 0, len(f.orders))
	for _, o := range f.orders {
		if o.SLAEscalatedAt != nil {
			continue
		}
		if !containsString(orderSLAInFlightStatuses, o.Status) {
			continue
		}
		if o.SLADueAt == nil || !o.SLADueAt.Before(now) {
			continue
		}
		out = append(out, &SLAHistoryRow{
			ID: o.ID, LevelCode: o.LevelCode, Status: o.Status,
			SLAMinutes: o.SLAMinutes, SLADueAt: o.SLADueAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].SLADueAt.Equal(*out[j].SLADueAt) {
			return out[i].SLADueAt.Before(*out[j].SLADueAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// CostSummary 复刻 store 的分组聚合（窗口按 closed_at、cancelled 不进分母）。
//
// 用 DeriveOrderCost 逐单算，而不是再写一遍乘法：替身与生产实现共用同一个
// 派生函数，就不会出现"报表的算式"和"详情的算式"两套。
func (f *fakeOrderRepo) CostSummary(_ context.Context, q CostSummaryQuery) ([]CostSummaryAggRow, error) {
	byLevel := make(map[string]*CostSummaryAggRow, 4)
	for _, o := range f.orders {
		if o.Status == mechops.OrderCancelled {
			continue
		}
		if o.ClosedAt == nil || o.ClosedAt.Before(q.From) || !o.ClosedAt.Before(q.To) {
			continue
		}
		if len(q.Domains) > 0 && !containsString(q.Domains, o.Dom) {
			continue
		}
		row, ok := byLevel[o.LevelCode]
		if !ok {
			row = &CostSummaryAggRow{LevelCode: o.LevelCode}
			byLevel[o.LevelCode] = row
		}
		view := DeriveOrderCost(o, false)
		row.OrdersTotal++
		if o.Status == mechops.OrderClosed {
			row.OrdersClosed++
		}
		if view.CostComplete {
			row.OrdersCostComplete++
			row.SumCompleteCent += *view.CostTotalCent
		} else {
			row.OrdersCostPending++
		}
		if view.RateMissing {
			row.OrdersRateMissing++
		}
		row.SumKnownCent += view.CostKnownCent
		if view.LaborCostCent != nil {
			row.LaborCent += *view.LaborCostCent
		}
		if view.PartsCostCent != nil {
			row.PartsCent += *view.PartsCostCent
		}
		if view.ContractorCostCent != nil {
			row.ContractorCent += *view.ContractorCostCent
		}
		if view.DowntimeLossCent != nil {
			row.DowntimeCent += *view.DowntimeLossCent
		}
	}
	keys := make([]string, 0, len(byLevel))
	for k := range byLevel {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]CostSummaryAggRow, 0, len(keys))
	for _, k := range keys {
		out = append(out, *byLevel[k])
	}
	return out, nil
}

func (f *fakeOrderRepo) CreateOrder(_ context.Context, o *mechops.WorkOrder, _ *mechops.WorkOrderEvent) error {
	f.nextID++
	o.ID = f.nextID
	f.orders[o.ID] = o
	return nil
}

// GetOrderByInspectionRun 必须实现（T-35）：转单的幂等是"先查来源巡检"，
// 嵌入的 nil 接口会让第二次转单直接 panic，而不是得到"返回既有单"这条断言。
//
// 这里**按字段扫一遍**而不是维护一张额外索引：fake 的数据量是个位数，
// 多一张 map 就多一处可能与 orders 不同步的地方。
func (f *fakeOrderRepo) GetOrderByInspectionRun(_ context.Context, runID uint64) (*mechops.WorkOrder, error) {
	for _, o := range f.orders {
		if o.InspectionRunID != nil && *o.InspectionRunID == runID {
			return o, nil
		}
	}
	return nil, fmt.Errorf("%w: order", errs.ErrNotFound)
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
