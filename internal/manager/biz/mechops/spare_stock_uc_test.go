package mechops

// ---------------------------------------------------------------------------
// T-37 / FR-504 用例层验证：领用的六条前置校验、替代件的两条业务后果、
// 扫码幂等与 D-3 口径、补货方向与跨中心、水位三段校验、未换回门禁
//
// 这一层用 fake 而不是真库：要证的是"biz 在什么条件下拒绝、拒绝时说了什么、
// 各条校验的**顺序**对不对"。真库上才成立的东西（唯一索引、事务回滚、
// DDL 默认值）在 store 的 spare_stock_atomic_test.go 里验。
//
// 本文件里还提供 spareStockFake —— T-55 的 spare_uc_test.go 也要用它（同一
// 包），因为 RecordPartIssue 从 T-37 起就是 IssueParts 的薄包装。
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

// spareStockFake 是 SpareStockRepo 的内存实现。
//
// 它只还原**判定语义**（够不够、怎么回滚、open 单幂等），不还原 SQL。刻意
// 保留的两处真实行为：
//
//   - 领用失败时**整单不生效**（快照回滚）：fake 不模拟回滚的话，"整单失败"
//     这条验收在 biz 层就变成了"biz 说失败了"而库里的数字已经变了；
//   - open 单的唯一性（同件同柜最多一条），因为扫码幂等靠它。
type spareStockFake struct {
	SpareStockRepo // 未实现的方法 → nil panic（见 spare_master_uc_test.go 的说明）

	parts map[uint64]*mechops.SparePart
	locs  map[uint64]*mechops.StockLocation
	// orders 是事件真正的落点：IssueParts 写的事件必须能被 T-55 的月度聚合
	// 扫到（spareRepoFake.partIssueEvents 会投影它），所以这里直接写进 orders fake。
	orders *spareOrderFake

	levels []*mechops.SpareStockLevel
	repls  []*mechops.Replenishment
	moves  []*mechops.StockMovement
	subs   map[string]*mechops.SpareSubstitute // "partID:altID" → 关系

	// 调用计数：用来证"被拒绝的请求一次都没碰存储"。
	createCalls int
	// openStocktake 非 nil = 模拟"有一张进行中的盘点"（领用门禁）。
	openStocktake *OpenStocktakeRef
	// gateSections 记录门禁被问到时收到的中心清单（G-1 收窄的证据）。
	//
	// 为什么不只用返回值的差别来验：门禁返回 nil 时，"传了空清单"与
	// "传了正确的中心清单"在响应上完全一样 —— 只有记下入参才能证伪
	// "IssueParts 根本没把 section_code 传下去"。
	gateSections []string
	// lastWrite 是最后一次真正进到存储层的 IssueWrite。
	//
	// 为什么 fake 要留它：有些约束（"普通行不许带改造确认"）只体现在**归一后**
	// 的写入参数上 —— 响应与错误都看不出区别，只有"落库时那一行到底是什么"
	// 能证伪（QA 的 D-7）。
	lastWrite  IssueWrite
	issueCalls int
	nextID     uint64
}

func newSpareStockFake(parts map[uint64]*mechops.SparePart, locs map[uint64]*mechops.StockLocation, orders *spareOrderFake) *spareStockFake {
	return &spareStockFake{
		parts: parts, locs: locs, orders: orders,
		subs:   map[string]*mechops.SpareSubstitute{},
		nextID: 500,
	}
}

func edgeKey(partID, altID uint64) string { return fmt.Sprintf("%d:%d", partID, altID) }

// addLevel 预置一条水位（默认 full、min=0、max=10）。
func (f *spareStockFake) addLevel(partID, locationID uint64, qty int) *mechops.SpareStockLevel {
	f.nextID++
	level := &mechops.SpareStockLevel{
		ID: f.nextID, PartID: partID, LocationID: locationID, Qty: qty,
		MaxQty: 10, KanbanState: mechops.KanbanStateFull,
	}
	f.levels = append(f.levels, level)
	return level
}

func (f *spareStockFake) level(partID, locationID uint64) *mechops.SpareStockLevel {
	for _, l := range f.levels {
		if l.PartID == partID && l.LocationID == locationID {
			return l
		}
	}
	return nil
}

func (f *spareStockFake) GetLevel(_ context.Context, id uint64) (*mechops.SpareStockLevel, error) {
	for _, l := range f.levels {
		if l.ID == id {
			return l, nil
		}
	}
	return nil, notFound("stock level")
}

func (f *spareStockFake) CreateLevel(_ context.Context, l *mechops.SpareStockLevel) error {
	f.createCalls++
	if f.level(l.PartID, l.LocationID) != nil {
		return conflict("duplicate stock level")
	}
	f.nextID++
	l.ID = f.nextID
	f.levels = append(f.levels, l)
	return nil
}

func (f *spareStockFake) UpdateLevel(_ context.Context, l *mechops.SpareStockLevel) error {
	cur := f.level(l.PartID, l.LocationID)
	if cur == nil {
		return notFound("stock level")
	}
	cur.MinQty, cur.MaxQty, cur.ReorderPoint, cur.KanbanState = l.MinQty, l.MaxQty, l.ReorderPoint, l.KanbanState
	return nil
}

func (f *spareStockFake) SetKanban(_ context.Context, id uint64, state string) error {
	for _, l := range f.levels {
		if l.ID == id {
			l.KanbanState = state
			return nil
		}
	}
	return notFound("stock level")
}

func (f *spareStockFake) ListLevels(_ context.Context, q LevelQuery) ([]LevelRow, int64, error) {
	out := make([]LevelRow, 0, len(f.levels))
	for _, l := range f.levels {
		if q.PartID > 0 && l.PartID != q.PartID {
			continue
		}
		if q.LocationID > 0 && l.LocationID != q.LocationID {
			continue
		}
		// T-51 P1-2 的中心维度（替身按同一语义实现，否则 biz 的
		// 「跨中心备件详情 403」在 fake 上是假绿）：
		//   q.Doms == nil → 不限中心，但 dom='' 的未归属库位仍然匹配不到（D-6）
		//   q.Doms 非 nil → 只匹配这些中心（空切片 = 匹配不到）
		{
			dom := ""
			if loc := f.locs[l.LocationID]; loc != nil {
				dom = loc.Dom
			}
			if dom == "" {
				continue
			}
			if q.Doms != nil {
				hit := false
				for _, d := range q.Doms {
					if d == dom {
						hit = true
						break
					}
				}
				if !hit {
					continue
				}
			}
		}
		part := f.parts[l.PartID]
		loc := f.locs[l.LocationID]
		row := LevelRow{
			ID: l.ID, PartID: l.PartID, LocationID: l.LocationID,
			Qty: l.Qty, MinQty: l.MinQty, MaxQty: l.MaxQty,
			KanbanState: l.KanbanState,
		}
		if part != nil {
			row.PartCode, row.PartName, row.Unit = part.PartCode, part.Name, part.Unit
			row.PartEnabled, row.Discontinued = part.Enabled, part.DiscontinuedAt != nil
		}
		if loc != nil {
			row.LocationCode, row.LocationType = loc.LocationCode, loc.LocationType
			row.SectionCode, row.LocationAlive = loc.SectionCode, loc.Enabled
		}
		out = append(out, row)
	}
	return out, int64(len(out)), nil
}

func (f *spareStockFake) ListLocations(_ context.Context, q LocationQuery) ([]*mechops.StockLocation, int64, error) {
	out := make([]*mechops.StockLocation, 0, len(f.locs))
	for _, l := range f.locs {
		if q.SectionCode != "" && l.SectionCode != q.SectionCode {
			continue
		}
		if q.Type != "" && l.LocationType != q.Type {
			continue
		}
		if q.Enabled != nil && l.Enabled != *q.Enabled {
			continue
		}
		out = append(out, l)
	}
	return out, int64(len(out)), nil
}

func (f *spareStockFake) CreateLocation(_ context.Context, l *mechops.StockLocation) error {
	f.createCalls++
	f.nextID++
	l.ID = f.nextID
	f.locs[l.ID] = l
	return nil
}

func (f *spareStockFake) UpdateLocation(_ context.Context, l *mechops.StockLocation) error {
	if _, ok := f.locs[l.ID]; !ok {
		return notFound("stock location")
	}
	f.locs[l.ID] = l
	return nil
}

func (f *spareStockFake) ActiveStationAtSite(_ context.Context, siteID, excludeID uint64) (int, error) {
	n := 0
	for _, l := range f.locs {
		if l.ID == excludeID || l.SiteID == nil || *l.SiteID != siteID {
			continue
		}
		if l.LocationType == mechops.LocationTypeStation && l.Enabled {
			n++
		}
	}
	return n, nil
}

func (f *spareStockFake) UpstreamLocation(_ context.Context, sectionCode, parentType string) (*mechops.StockLocation, error) {
	var best *mechops.StockLocation
	for _, l := range f.locs {
		if l.LocationType != parentType || !l.Enabled {
			continue
		}
		if parentType != mechops.LocationTypeGroup && sectionCode != "" && l.SectionCode != sectionCode {
			continue
		}
		if best == nil || l.ID < best.ID {
			best = l
		}
	}
	if best == nil {
		return nil, notFound("upstream stock location")
	}
	return best, nil
}

func (f *spareStockFake) LoadIssueContext(_ context.Context, partIDs, locationIDs []uint64) (*IssueContext, error) {
	out := &IssueContext{
		Parts:     make(map[uint64]*mechops.SparePart, len(partIDs)),
		Locations: make(map[uint64]*mechops.StockLocation, len(locationIDs)),
	}
	for _, id := range partIDs {
		if p, ok := f.parts[id]; ok {
			out.Parts[id] = p
		}
	}
	for _, id := range locationIDs {
		if l, ok := f.locs[id]; ok {
			out.Locations[id] = l
		}
	}
	return out, nil
}

// IssueParts 复刻存储层的判定：逐行条件扣减，任一不足整单不生效。
func (f *spareStockFake) IssueParts(_ context.Context, w IssueWrite) (*IssueResult, error) {
	f.issueCalls++
	f.lastWrite = w
	// 快照：失败时整单不生效（真实实现靠事务回滚，这里连事件与流水一起回滚 ——
	// 只回滚数量的话，"失败不写事件"这条验收在 biz 层就验不出来）。
	snapshot := make(map[uint64]int, len(f.levels))
	for _, l := range f.levels {
		snapshot[l.ID] = l.Qty
	}
	moveCount, eventCount := len(f.moves), len(f.orders.events)
	restore := func() {
		for _, l := range f.levels {
			if q, ok := snapshot[l.ID]; ok {
				l.Qty = q
			}
		}
		f.moves = f.moves[:moveCount]
		f.orders.events = f.orders.events[:eventCount]
	}
	res := &IssueResult{}
	for i, line := range w.Lines {
		level := f.level(line.PartID, line.LocationID)
		available := 0
		if level != nil {
			available = level.Qty
		}
		if available < line.Qty {
			restore()
			lines := make([]ShortageLine, 0, 2)
			for _, rest := range w.Lines[i:] {
				lv := f.level(rest.PartID, rest.LocationID)
				have := 0
				if lv != nil {
					have = lv.Qty
				}
				if have < rest.Qty {
					lines = append(lines, ShortageLine{
						LineNo: rest.LineNo, SparePartID: rest.PartID, PartCode: rest.PartCode,
						LocationID: rest.LocationID, LocationCode: rest.LocationCode,
						QtyRequested: rest.Qty, QtyAvailable: have, QtyShortage: rest.Qty - have,
					})
				}
			}
			return nil, &ShortageError{Title: "领用失败：库存不足，整单未生效", Lines: lines}
		}
		level.Qty -= line.Qty
		f.nextID++
		mv := &mechops.StockMovement{
			ID: f.nextID, PartID: line.PartID, LocationID: line.LocationID,
			DeltaQty: -line.Qty, QtyAfter: level.Qty,
			MovementType: mechops.MovementTypeIssue,
			SourceType:   mechops.MovementSourceWorkOrder, SourceID: w.OrderID, SourceNo: w.OrderNo,
			ReplaceBackDueAt: line.ReplaceBackDueAt, ActorName: w.ActorName, CreatedAt: time.Now(),
		}
		if line.SubstituteForPartID != 0 {
			sub := line.SubstituteForPartID
			mv.SubstituteForPartID = &sub
		}
		f.moves = append(f.moves, mv)
		ev := &mechops.WorkOrderEvent{
			OrderID: w.OrderID, EventType: mechops.WOEventPartIssued,
			FromStatus: w.OrderStatus, ToStatus: w.OrderStatus,
			ActorName: w.ActorName, PayloadJSON: fakeIssuePayload(line.PartID, line.Qty, line.LocationID),
		}
		if w.ActorID != 0 {
			actor := w.ActorID
			ev.ActorID = &actor
		}
		if err := f.orders.AppendOrderEvent(context.Background(), ev); err != nil {
			return nil, err
		}
		mv.WorkOrderEventID = &ev.ID
		res.Events = append(res.Events, ev)
		res.Lines = append(res.Lines, IssueLineResult{
			LineNo: line.LineNo, PartID: line.PartID, LocationID: line.LocationID,
			Qty: line.Qty, QtyAfter: level.Qty, MovementID: mv.ID, EventID: ev.ID,
			ConfirmAdapted: line.ConfirmAdapted,
		})
	}
	return res, nil
}

func (f *spareStockFake) HasUnreplacedEmergency(_ context.Context, orderID uint64) ([]UnreplacedEmergency, error) {
	out := make([]UnreplacedEmergency, 0, 2)
	for _, m := range f.moves {
		if m.SourceID != orderID || !m.IsUnreplacedEmergency() {
			continue
		}
		part := f.parts[m.PartID]
		code := ""
		if part != nil {
			code = part.PartCode
		}
		out = append(out, UnreplacedEmergency{
			MovementID: m.ID, OrderID: orderID, PartID: m.PartID, PartCode: code,
			Qty: -m.DeltaQty, LocationID: m.LocationID, DueAt: *m.ReplaceBackDueAt,
			Overdue: m.ReplaceBackDueAt.Before(time.Now()),
		})
	}
	return out, nil
}

// HasOpenStocktake 报告"有没有进行中的盘点"（领用门禁 §5.4④）。
//
// 默认 nil（没有）。测试要验门禁时给 openStocktake 赋值即可；gateSections
// 记下调用方传来的中心清单（G-1）。
func (f *spareStockFake) HasOpenStocktake(_ context.Context, sectionCodes []string) (*OpenStocktakeRef, error) {
	f.gateSections = append([]string(nil), sectionCodes...)
	return f.openStocktake, nil
}

// Movement 点查一条流水（D-6：换回登记写之前要读它，才能校验归属）。
func (f *spareStockFake) Movement(_ context.Context, id uint64) (*MovementRow, error) {
	for _, m := range f.moves {
		if m.ID != id {
			continue
		}
		part := f.parts[m.PartID]
		code := ""
		if part != nil {
			code = part.PartCode
		}
		return &MovementRow{
			ID: m.ID, PartID: m.PartID, PartCode: code, LocationID: m.LocationID,
			DeltaQty: m.DeltaQty, QtyAfter: m.QtyAfter, MovementType: m.MovementType,
			SourceType: m.SourceType, SourceID: m.SourceID, SourceNo: m.SourceNo,
			ReplaceBackDueAt: m.ReplaceBackDueAt, ReplacedBackAt: m.ReplacedBackAt,
			CreatedAt: m.CreatedAt,
		}, nil
	}
	return nil, notFound("stock movement")
}

func (f *spareStockFake) MarkReplacedBack(_ context.Context, movementID uint64, at time.Time) (*MovementRow, error) {
	for _, m := range f.moves {
		if m.ID != movementID {
			continue
		}
		if m.ReplaceBackDueAt == nil {
			return nil, fmt.Errorf("%w: 不是应急替代领用", errs.ErrInvalid)
		}
		if m.ReplacedBackAt == nil {
			when := at
			m.ReplacedBackAt = &when
		}
		return &MovementRow{
			ID: m.ID, PartID: m.PartID, DeltaQty: m.DeltaQty,
			ReplaceBackDueAt: m.ReplaceBackDueAt, ReplacedBackAt: m.ReplacedBackAt,
		}, nil
	}
	return nil, notFound("stock movement")
}

func (f *spareStockFake) GetSubstituteEdgeForTest(partID, altID uint64, sub *mechops.SpareSubstitute) {
	f.subs[edgeKey(partID, altID)] = sub
}

func (f *spareStockFake) OpenReplenishment(_ context.Context, w OpenReplenishmentWrite) (*ReplenishmentRow, bool, error) {
	for _, r := range f.repls {
		if r.PartID == w.PartID && r.ToLocationID == w.ToLocationID &&
			r.State == mechops.ReplenishmentStateOpen {
			if lv := f.level(w.PartID, w.ToLocationID); lv != nil {
				lv.KanbanState = mechops.KanbanStateEmpty
			}
			return f.rowOf(r), true, nil
		}
	}
	openKey := mechops.ReplenishmentOpenKey
	f.nextID++
	r := &mechops.Replenishment{
		ID: f.nextID, ReplCode: w.ReplCode, PartID: w.PartID,
		FromLocationID: w.FromLocationID, ToLocationID: w.ToLocationID,
		RequestedQty: w.RequestedQty, State: mechops.ReplenishmentStateOpen,
		Source: w.Source, OpenKey: &openKey, Note: w.Note, CreatedBy: w.CreatedBy,
		CreatedAt: time.Now(),
	}
	f.repls = append(f.repls, r)
	if lv := f.level(w.PartID, w.ToLocationID); lv != nil {
		lv.KanbanState = mechops.KanbanStateEmpty
	}
	return f.rowOf(r), false, nil
}

func (f *spareStockFake) CreateTransfer(_ context.Context, w TransferWrite) (*ReplenishmentRow, error) {
	from := f.level(w.PartID, w.FromLocationID)
	if from == nil || from.Qty < w.Qty {
		available := 0
		if from != nil {
			available = from.Qty
		}
		return nil, &ShortageError{Title: "调拨失败：来源库位库存不足，整单未生效",
			Lines: []ShortageLine{{SparePartID: w.PartID, LocationID: w.FromLocationID,
				QtyRequested: w.Qty, QtyAvailable: available, QtyShortage: w.Qty - available}}}
	}
	from.Qty -= w.Qty
	to := f.level(w.PartID, w.ToLocationID)
	if to == nil {
		to = f.addLevel(w.PartID, w.ToLocationID, 0)
	}
	to.Qty += w.Qty
	f.nextID++
	r := &mechops.Replenishment{
		ID: f.nextID, ReplCode: w.ReplCode, PartID: w.PartID,
		FromLocationID: w.FromLocationID, ToLocationID: w.ToLocationID,
		RequestedQty: w.Qty, ReceivedQty: w.Qty,
		State: mechops.ReplenishmentStateFulfilled, Source: mechops.ReplenishmentSourceManual,
		CreatedAt: time.Now(),
	}
	f.repls = append(f.repls, r)
	return f.rowOf(r), nil
}

func (f *spareStockFake) ReceiveReplenishment(_ context.Context, w ReceiveWrite) (*ReplenishmentRow, error) {
	for _, r := range f.repls {
		if r.ID != w.ReplenishmentID {
			continue
		}
		if r.State != mechops.ReplenishmentStateOpen {
			return nil, fmt.Errorf("%w: 补货单 %s 已 %s", ErrReplenishmentClosed, r.ReplCode, r.State)
		}
		from := f.level(r.PartID, r.FromLocationID)
		if from == nil || from.Qty < w.Qty {
			return nil, &ShortageError{Title: "调拨失败：来源库位库存不足，整单未生效"}
		}
		from.Qty -= w.Qty
		to := f.level(r.PartID, r.ToLocationID)
		if to == nil {
			to = f.addLevel(r.PartID, r.ToLocationID, 0)
		}
		to.Qty += w.Qty
		r.ReceivedQty += w.Qty
		if r.ReceivedQty >= r.RequestedQty {
			r.State = mechops.ReplenishmentStateFulfilled
			// open_key 置 nil 是"该库位还能再建补货单"的唯一条件。
			r.OpenKey = nil
			now := time.Now()
			r.FulfilledAt = &now
		}
		return f.rowOf(r), nil
	}
	return nil, notFound("replenishment")
}

func (f *spareStockFake) GetReplenishment(_ context.Context, id uint64) (*ReplenishmentRow, error) {
	for _, r := range f.repls {
		if r.ID == id {
			return f.rowOf(r), nil
		}
	}
	return nil, notFound("replenishment")
}

func (f *spareStockFake) ListReplenishments(_ context.Context, q ReplenishmentQuery) ([]ReplenishmentRow, int64, error) {
	out := make([]ReplenishmentRow, 0, len(f.repls))
	for _, r := range f.repls {
		if q.State != "" && r.State != q.State {
			continue
		}
		if q.ExcludeRetiredParts {
			if part := f.parts[r.PartID]; part != nil && (!part.Enabled || part.DiscontinuedAt != nil) {
				continue
			}
		}
		out = append(out, *f.rowOf(r))
	}
	return out, int64(len(out)), nil
}

func (f *spareStockFake) ListStockMovements(_ context.Context, q MovementQuery) ([]MovementRow, int64, error) {
	out := make([]MovementRow, 0, len(f.moves))
	for _, m := range f.moves {
		if q.Unreplaced != nil && m.IsUnreplacedEmergency() != *q.Unreplaced {
			continue
		}
		if q.SourceNo != "" && m.SourceNo != q.SourceNo {
			continue
		}
		out = append(out, MovementRow{
			ID: m.ID, PartID: m.PartID, LocationID: m.LocationID,
			DeltaQty: m.DeltaQty, QtyAfter: m.QtyAfter, MovementType: m.MovementType,
			SourceType: m.SourceType, SourceID: m.SourceID, SourceNo: m.SourceNo,
			ReplaceBackDueAt: m.ReplaceBackDueAt, ReplacedBackAt: m.ReplacedBackAt,
			CreatedAt: m.CreatedAt,
		})
	}
	return out, int64(len(out)), nil
}

// rowOf 把一条补货单渲染成读投影（补上两个库位的编码与备件展示列）。
func (f *spareStockFake) rowOf(r *mechops.Replenishment) *ReplenishmentRow {
	row := &ReplenishmentRow{
		ID: r.ID, ReplCode: r.ReplCode, PartID: r.PartID,
		FromLocationID: r.FromLocationID, ToLocationID: r.ToLocationID,
		RequestedQty: r.RequestedQty, ReceivedQty: r.ReceivedQty,
		State: r.State, Source: r.Source, Note: r.Note, CreatedBy: r.CreatedBy,
		CreatedAt: r.CreatedAt, FulfilledAt: r.FulfilledAt,
	}
	if p := f.parts[r.PartID]; p != nil {
		row.PartCode, row.PartName, row.Unit = p.PartCode, p.Name, p.Unit
	}
	if l := f.locs[r.FromLocationID]; l != nil {
		row.FromLocationCode = l.LocationCode
	}
	if l := f.locs[r.ToLocationID]; l != nil {
		row.ToLocationCode = l.LocationCode
	}
	return row
}

// ---------------------------------------------------------------------------
// 测试装置
// ---------------------------------------------------------------------------

// stockHarness 是"库存用例"的最小装配。
type stockHarness struct {
	svc   *Service
	stock *spareStockFake
	parts *spareMasterFake
	order *mechops.WorkOrder
}

// newStockHarness 造一个"一个中心库 + 一个站级柜 + 一件备件 + 一张在途工单"的场景。
//
// 站点结构按 R-37-2 的真实链条：group(1) ← center(2) ← station(3)。
// 这样扫码/调拨的"上级"推导才是真的走了一遍，而不是被 fake 直接喂答案。
func newStockHarness(t *testing.T) *stockHarness {
	t.Helper()
	parts := newSpareMasterFake()
	parts.parts[7] = &mechops.SparePart{
		ID: 7, PartCode: "SP-0007", Name: "摄像机电源", Unit: "个", Enabled: true,
	}
	parts.parts[9] = &mechops.SparePart{
		ID: 9, PartCode: "SP-0009", Name: "通用电源（替代）", Unit: "个", Enabled: true,
	}
	// T-51 P1-1：库位夹具都带中心归属（`dom=''` 的未归属行对任何人不可见，
	// 水位也会跟着查不出来 —— 见 dom_scope.go）。断言一条没动。
	locs := map[uint64]*mechops.StockLocation{
		1: {ID: 1, LocationCode: "LOC-GRP", LocationType: mechops.LocationTypeGroup, Enabled: true, Dom: "dom:1"},
		2: {ID: 2, LocationCode: "LOC-S01-C", LocationType: mechops.LocationTypeCenter, SectionCode: "S01", Enabled: true, Dom: "dom:1"},
		3: {ID: 3, LocationCode: "LOC-S01-01", LocationType: mechops.LocationTypeStation, SectionCode: "S01", Enabled: true, Dom: "dom:1"},
	}
	// 共用同一个 map：扫码/调拨的"上级库位"推导与 exists 判定都走
	// SpareMaster.GetLocation，两张表分开会让测试里新加的库位只在一侧可见。
	parts.locs = locs
	orders := newSpareOrderFake()
	order := orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Title: "摄像机不亮", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1",
	})
	stock := newSpareStockFake(parts.parts, locs, orders)
	svc := New(Options{SpareMaster: parts, SpareStock: stock, Orders: orders})
	return &stockHarness{svc: svc, stock: stock, parts: parts, order: order}
}

// ---------------------------------------------------------------------------
// R-37-4 / R-37-6：领用的前置校验与逐行事件
// ---------------------------------------------------------------------------

// TestIssuePartsWritesOneEventPerLine：多行领用 = **每行一条 part_issued 事件**
// （R-37-6），payload 形状不变（T-55 的月度聚合靠它）。
//
// 为什么这条必须是"每行一条"而不是"一条带数组"：T-55 的聚合器按事件累加
// actual_qty，一条带数组的事件会让它只算到第一行的数量，而且不报错。
func TestIssuePartsWritesOneEventPerLine(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	h.stock.addLevel(9, 3, 5)

	res, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{
			{SparePartID: 7, LocationID: 3, Qty: 2},
			{SparePartID: 9, LocationID: 3, Qty: 1},
		},
	})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if len(res.Events) != 2 || len(res.Lines) != 2 {
		t.Fatalf("events=%d lines=%d, want 2/2（每行一条事件）", len(res.Events), len(res.Lines))
	}
	for i, ev := range res.Events {
		if ev.EventType != mechops.WOEventPartIssued {
			t.Fatalf("第 %d 条事件类型 = %q, want part_issued", i+1, ev.EventType)
		}
		// payload 必须仍是 {spare_part_id, qty, location_id} 三件套。
		wantPart := []uint64{7, 9}[i]
		wantPayload := fakeIssuePayload(wantPart, []int{2, 1}[i], 3)
		if ev.PayloadJSON != wantPayload {
			t.Fatalf("第 %d 条 payload = %s, want %s", i+1, ev.PayloadJSON, wantPayload)
		}
	}
	if h.stock.level(7, 3).Qty != 3 || h.stock.level(9, 3).Qty != 4 {
		t.Fatalf("扣减后 qty = %d/%d, want 3/4", h.stock.level(7, 3).Qty, h.stock.level(9, 3).Qty)
	}
	// 旧字段 `event` 只在恰好 1 行时给；两行时必须是 nil（不然旧客户端会
	// 以为只有一行、且是随便哪一行）。
	if res.Event != nil {
		t.Fatalf("两行领用时 event 必须为 nil，got %+v", res.Event)
	}
}

// TestIssuePartsShortageIsWholeOrder：任一行不足 → 整单失败，且**不改任何数量**。
//
// 这是 biz 层对 R-37-5 的断言；真库上的四维（movements / 事件 / 库存 / 审计）
// 见 store 的 TestIssueShortageRollsBackAllFiveDimensions。
func TestIssuePartsShortageIsWholeOrder(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	h.stock.addLevel(9, 3, 1)

	_, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{
			{SparePartID: 7, LocationID: 3, Qty: 2},
			{SparePartID: 9, LocationID: 3, Qty: 3}, // 只有 1 个
		},
	})
	if !isErrConflicts(err) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if !errorsIsStockShortage(err) {
		t.Fatalf("err = %v, want ErrStockShortage（前端要靠它弹逐行短缺表）", err)
	}
	if h.stock.level(7, 3).Qty != 5 || h.stock.level(9, 3).Qty != 1 {
		t.Fatalf("整单失败后数量 = %d/%d, want 5/1（第一行也不许生效）",
			h.stock.level(7, 3).Qty, h.stock.level(9, 3).Qty)
	}
	if len(h.stock.orders.events) != 0 {
		t.Fatalf("失败不该写 part_issued 事件，got %d", len(h.stock.orders.events))
	}
	if len(h.stock.moves) != 0 {
		t.Fatalf("失败不该写流水，got %d", len(h.stock.moves))
	}
	// details 必须带"要几个 / 只剩几个 / 差几个"三个数字。
	shortage, ok := err.(*ShortageError)
	if !ok {
		t.Fatalf("err 类型 = %T, want *ShortageError", err)
	}
	if len(shortage.Lines) != 1 || shortage.Lines[0].QtyShortage != 2 ||
		shortage.Lines[0].QtyAvailable != 1 || shortage.Lines[0].QtyRequested != 3 {
		t.Fatalf("短缺明细 = %+v, want 要 3 / 剩 1 / 差 2", shortage.Lines)
	}
	if shortage.Lines[0].PartCode != "SP-0009" || shortage.Lines[0].LocationCode != "LOC-S01-01" {
		t.Fatalf("短缺明细缺展示列：%+v", shortage.Lines[0])
	}
}

// TestIssueRejectsDisabledLocation：停用库位不可新领用（R-37-1 → 400），
// 但**备件**的 enabled / discontinued **不影响**领用（D-3 的裁定）。
func TestIssueRejectsDisabledLocation(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	h.stock.locs[3].Enabled = false
	if _, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	}); !isErrInvalid(err) {
		t.Fatalf("停用库位 → %v, want ErrInvalid（R-37-1）", err)
	}
	if h.stock.issueCalls != 0 {
		t.Fatalf("被拒绝的请求不该调存储层，got %d 次", h.stock.issueCalls)
	}

	// 反过来：备件停用 / 停产**仍然可以领**（R-36-1 的验收原文）。
	h.stock.locs[3].Enabled = true
	h.parts.parts[7].Enabled = false
	now := time.Now()
	h.parts.parts[7].DiscontinuedAt = &now
	if _, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	}); err != nil {
		t.Fatalf("停用/停产的备件必须仍可被领用（消耗存量），got %v", err)
	}
}

// TestIssueRejectsCrossSection：库位与工单不在同一中心 → 409（Q-3 / 设计 §零⑤）。
//
// 为什么不是 403：调用方明明有 orders:write，403 会让他去求权限，而真正该改的
// 是请求本身（换成自己中心的库位）。
func TestIssueRejectsCrossSection(t *testing.T) {
	h := newStockHarness(t)
	h.stock.locs[4] = &mechops.StockLocation{
		ID: 4, LocationCode: "LOC-S02-01", LocationType: mechops.LocationTypeStation,
		SectionCode: "S02", Enabled: true,
	}
	h.stock.addLevel(7, 4, 5)
	_, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 4, Qty: 1}},
	})
	if !isErrConflicts(err) {
		t.Fatalf("跨中心 → %v, want ErrConflict（409）", err)
	}
	if !errors.Is(err, ErrStockCrossSection) {
		t.Fatalf("err = %v, want ErrStockCrossSection", err)
	}
}

// TestIssueInputShapeRejected：两套字段同时出现 / 超过 20 行 / qty<=0 都是 400，
// 且**一次都没碰存储**（否则会出现"报了 400 但库存少了"）。
func TestIssueInputShapeRejected(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 50)
	ctx := context.Background()

	cases := map[string]*IssuePartsInput{
		"两套字段同时出现": {
			Items:       []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
			SparePartID: 7, Qty: 1,
		},
		"空列表":     {Items: []IssueLineInput{}},
		"qty 为 0": {Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 0}}},
		"缺库位":     {Items: []IssueLineInput{{SparePartID: 7, LocationID: 0, Qty: 1}}},
		"超过 20 行": func() *IssuePartsInput {
			lines := make([]IssueLineInput, issueLineMax+1)
			for i := range lines {
				lines[i] = IssueLineInput{SparePartID: 7, LocationID: 3, Qty: 1}
			}
			return &IssuePartsInput{Items: lines}
		}(),
	}
	for name, in := range cases {
		if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, in); !isErrInvalid(err) {
			t.Fatalf("%s → %v, want ErrInvalid", name, err)
		}
	}
	if h.stock.issueCalls != 0 {
		t.Fatalf("被拒绝的请求不该调存储层，got %d 次", h.stock.issueCalls)
	}
}

// ---------------------------------------------------------------------------
// R-36-4 / R-36-5：替代件的两条业务后果
// ---------------------------------------------------------------------------

// TestIssueEmergencySubstituteRequiresReplaceBackDate：级别「仅应急」的替代件
// 被实际领用时必须带预计换回日期，缺 → 400 `mechops.replace_back_required`。
//
// 带了之后：领用成功，并产生一条"待换回"事实（movements.replace_back_due_at）。
func TestIssueEmergencySubstituteRequiresReplaceBackDate(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(9, 3, 5)
	h.parts.substitutes = append(h.parts.substitutes, &mechops.SpareSubstitute{
		ID: 1, PartID: 7, AltPartID: 9,
		Compatibility: mechops.CompatibilityEmergency, Remark: "临时顶用",
	})
	ctx := context.Background()

	_, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 9, LocationID: 3, Qty: 1, SubstituteForPartID: 7}},
	})
	if !isErrInvalid(err) {
		t.Fatalf("缺换回日期 → %v, want ErrInvalid", err)
	}
	if !errors.Is(err, ErrReplaceBackRequired) {
		t.Fatalf("err = %v, want ErrReplaceBackRequired", err)
	}

	due := time.Now().AddDate(0, 0, 7)
	res, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{
			SparePartID: 9, LocationID: 3, Qty: 1, SubstituteForPartID: 7,
			ReplaceBackDueAt: &due,
		}},
	})
	if err != nil {
		t.Fatalf("带换回日期 → %v, want ok", err)
	}
	if len(res.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(res.Events))
	}
	// 待换回事实必须落到流水上（关单门禁读的就是它）。
	if len(h.stock.moves) != 1 || h.stock.moves[0].ReplaceBackDueAt == nil {
		t.Fatalf("没有产生「待换回」事实：%+v", h.stock.moves)
	}
	if h.stock.moves[0].SubstituteForPartID == nil || *h.stock.moves[0].SubstituteForPartID != 7 {
		t.Fatalf("流水没记住「它顶替的是谁」：%+v", h.stock.moves[0])
	}
}

// TestIssueAdaptedSubstituteRequiresConfirm：「需改造」的替代件必须显式带
// 班组长确认（`confirm_adapted=true`），缺 → 400。
func TestIssueAdaptedSubstituteRequiresConfirm(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(9, 3, 5)
	h.parts.substitutes = append(h.parts.substitutes, &mechops.SpareSubstitute{
		ID: 2, PartID: 7, AltPartID: 9,
		Compatibility: mechops.CompatibilityAdapted, Remark: "需加装 12V 转接件",
	})
	ctx := context.Background()

	_, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 9, LocationID: 3, Qty: 1, SubstituteForPartID: 7}},
	})
	if !errors.Is(err, ErrAdaptedConfirmRequired) {
		t.Fatalf("缺确认 → %v, want ErrAdaptedConfirmRequired", err)
	}
	// 确认标记带上就放行，且**不需要**换回日期（那是仅应急的要求）。
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{
			SparePartID: 9, LocationID: 3, Qty: 1, SubstituteForPartID: 7, ConfirmAdapted: true,
		}},
	}); err != nil {
		t.Fatalf("带确认 → %v, want ok", err)
	}
}

// TestIssueRejectsUnregisteredSubstitute：没有登记过的替代关系 → 400。
//
// 不允许"自称替代"：替代关系的全部价值是"谁批准过它可以顶"。
func TestIssueRejectsUnregisteredSubstitute(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(9, 3, 5)
	_, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 9, LocationID: 3, Qty: 1, SubstituteForPartID: 7}},
	})
	if !isErrInvalid(err) {
		t.Fatalf("未登记的替代 → %v, want ErrInvalid", err)
	}
}

// ---------------------------------------------------------------------------
// R-36-4：未换回不允许关单（第四道门禁）
// ---------------------------------------------------------------------------

// TestEmergencyReplaceBackGate：有待换回 → 关单被拦（409 + 逐条事实）；
// 登记换回之后放行。它是 R-36-4 与 R-36-5 的落地证据。
func TestEmergencyReplaceBackGate(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(9, 3, 5)
	h.parts.substitutes = append(h.parts.substitutes, &mechops.SpareSubstitute{
		ID: 3, PartID: 7, AltPartID: 9,
		Compatibility: mechops.CompatibilityEmergency, Remark: "抢修临时顶",
	})
	ctx := context.Background()
	due := time.Now().AddDate(0, 0, 3)
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{
			SparePartID: 9, LocationID: 3, Qty: 2, SubstituteForPartID: 7,
			ReplaceBackDueAt: &due,
		}},
	}); err != nil {
		t.Fatalf("issue: %v", err)
	}

	err := h.svc.checkEmergencyReplaceBack(ctx, h.order)
	if !isErrConflicts(err) {
		t.Fatalf("有待换回时关单 → %v, want ErrConflict", err)
	}
	if !errors.Is(err, ErrEmergencyUnreplaced) {
		t.Fatalf("err = %v, want ErrEmergencyUnreplaced（mapError 靠它给专属 code）", err)
	}
	var detail EmergencyUnreplacedDetail
	gate, ok := err.(*EmergencyUnreplacedError)
	if !ok {
		t.Fatalf("err 类型 = %T", err)
	}
	detail, _ = gate.ErrorDetail().(EmergencyUnreplacedDetail)
	if len(detail.Lines) != 1 || detail.Lines[0].Qty != 2 {
		t.Fatalf("details.lines = %+v, want 1 条且数量为 2", detail.Lines)
	}
	if len(detail.Actions) != 1 || detail.Actions[0].Method != "POST" {
		t.Fatalf("details.actions = %+v, want 一条 POST 换回入口（R-C-3）", detail.Actions)
	}

	// 登记换回 → 门禁放行。
	if _, err := h.svc.MarkReplacedBack(ctx, spareTestScope, h.stock.moves[0].ID, nil); err != nil {
		t.Fatalf("mark replaced back: %v", err)
	}
	if err := h.svc.checkEmergencyReplaceBack(ctx, h.order); err != nil {
		t.Fatalf("换回之后关单应该放行，got %v", err)
	}
	// 幂等：再点一次还是 200（现场手抖不该弹错误）。
	if _, err := h.svc.MarkReplacedBack(ctx, spareTestScope, h.stock.moves[0].ID, nil); err != nil {
		t.Fatalf("重复登记换回必须幂等，got %v", err)
	}
}

// ---------------------------------------------------------------------------
// R-37-7：扫码空箱
// ---------------------------------------------------------------------------

// TestScanEmptyIsIdempotent：第二次扫码返回**既有那一条**（幂等），不产生第二条。
func TestScanEmptyIsIdempotent(t *testing.T) {
	h := newStockHarness(t)
	level := h.stock.addLevel(7, 3, 0)
	level.MaxQty = 6
	ctx := context.Background()

	first, err := h.svc.ScanEmpty(ctx, spareTestScope, level.ID)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if first.Existing {
		t.Fatal("第一次扫码不该是 existing")
	}
	if first.RequestedQty != 6 {
		t.Fatalf("需求量 = %d, want 6（扫码时冻结 max_qty）", first.RequestedQty)
	}
	if first.FromLocationID != 2 || first.FromLocationCode != "LOC-S01-C" {
		t.Fatalf("上级库位 = %d/%s, want 2/LOC-S01-C（站级柜 ← 本中心库）",
			first.FromLocationID, first.FromLocationCode)
	}
	if h.stock.level(7, 3).KanbanState != mechops.KanbanStateEmpty {
		t.Fatalf("看板 = %q, want empty", h.stock.level(7, 3).KanbanState)
	}
	if h.stock.level(7, 3).Qty != 0 {
		t.Fatalf("扫码不得动库存数字，qty = %d", h.stock.level(7, 3).Qty)
	}

	second, err := h.svc.ScanEmpty(ctx, spareTestScope, level.ID)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if !second.Existing || second.ID != first.ID {
		t.Fatalf("第二次扫码必须返回既有单（id=%d），got id=%d existing=%v", first.ID, second.ID, second.Existing)
	}
	if len(h.stock.repls) != 1 {
		t.Fatalf("补货单数 = %d, want 1（幂等，不产生第二条）", len(h.stock.repls))
	}
	if second.Message == "" {
		t.Fatal("message 不能为空（前端要直接显示它）")
	}
}

// TestScanEmptyRejectsRetiredParts：D-3 的口径 —— 停用 / 停产的件**不进补货建议**
// （它们的语义是"不再是有效主数据 / 不再采购"），但**仍可被领用**。
func TestScanEmptyRejectsRetiredParts(t *testing.T) {
	h := newStockHarness(t)
	level := h.stock.addLevel(7, 3, 0)
	ctx := context.Background()

	h.parts.parts[7].Enabled = false
	if _, err := h.svc.ScanEmpty(ctx, spareTestScope, level.ID); !isErrInvalid(err) {
		t.Fatalf("停用件扫码 → %v, want ErrInvalid", err)
	}
	h.parts.parts[7].Enabled = true
	now := time.Now()
	h.parts.parts[7].DiscontinuedAt = &now
	if _, err := h.svc.ScanEmpty(ctx, spareTestScope, level.ID); !isErrInvalid(err) {
		t.Fatalf("停产件扫码 → %v, want ErrInvalid", err)
	}
	if len(h.stock.repls) != 0 {
		t.Fatalf("不该建出补货单，got %d 条", len(h.stock.repls))
	}
}

// TestScanEmptyRejectsGroupLocation：集团库没有上级 → 400（"只能采购入库"）。
func TestScanEmptyRejectsGroupLocation(t *testing.T) {
	h := newStockHarness(t)
	level := h.stock.addLevel(7, 1, 0)
	_, err := h.svc.ScanEmpty(context.Background(), spareTestScope, level.ID)
	if !errors.Is(err, ErrReplenishDirection) {
		t.Fatalf("集团库扫码 → %v, want ErrReplenishDirection", err)
	}
}

// ---------------------------------------------------------------------------
// R-37-2 / R-37-8：补货方向与到货
// ---------------------------------------------------------------------------

// TestTransferDirectionRejected：逆向 / 跨级的调拨 → 400（不是 403）。
func TestTransferDirectionRejected(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 1, 40)
	h.stock.addLevel(7, 3, 1)
	ctx := context.Background()

	// 站级柜 → 中心库（逆向）：来源是 station，去向是 center，center 的上级
	// 只能是 group，所以 station 不合法。
	_, err := h.svc.CreateReplenishment(ctx, spareTestScope, &TransferInput{
		PartID: 7, ToLocationID: 2, FromLocationID: 3, Qty: 1,
	})
	if !errors.Is(err, ErrReplenishDirection) {
		t.Fatalf("逆向调拨 → %v, want ErrReplenishDirection", err)
	}
	// 集团库 → 站级柜（跨级）：站级柜的上级只能是中心库。
	_, err = h.svc.CreateReplenishment(ctx, spareTestScope, &TransferInput{
		PartID: 7, ToLocationID: 3, FromLocationID: 1, Qty: 1,
	})
	if !errors.Is(err, ErrReplenishDirection) {
		t.Fatalf("跨级调拨 → %v, want ErrReplenishDirection", err)
	}
	// 去向是集团库（没有上级）：400。
	_, err = h.svc.CreateReplenishment(ctx, spareTestScope, &TransferInput{
		PartID: 7, ToLocationID: 1, Qty: 1,
	})
	if !errors.Is(err, ErrReplenishDirection) {
		t.Fatalf("去向集团库 → %v, want ErrReplenishDirection", err)
	}
	if len(h.stock.repls) != 0 {
		t.Fatalf("被拒绝的请求不该建单，got %d", len(h.stock.repls))
	}
}

// TestTransferCrossSectionIs409：跨中心横向调拨 → 409（Q-3）。
func TestTransferCrossSectionIs409(t *testing.T) {
	h := newStockHarness(t)
	h.stock.locs[5] = &mechops.StockLocation{
		ID: 5, LocationCode: "LOC-S02-C", LocationType: mechops.LocationTypeCenter,
		SectionCode: "S02", Enabled: true,
	}
	h.stock.addLevel(7, 5, 10)
	_, err := h.svc.CreateReplenishment(context.Background(), spareTestScope, &TransferInput{
		PartID: 7, ToLocationID: 3, FromLocationID: 5, Qty: 1,
	})
	if !errors.Is(err, ErrStockCrossSection) {
		t.Fatalf("跨中心调拨 → %v, want ErrStockCrossSection（409）", err)
	}
}

// TestReceivePartialThenFulfilled：部分入库保留需求并显示"已到 N/M"，
// 达到需求量自动关闭（R-37-8）。
func TestReceivePartialThenFulfilled(t *testing.T) {
	h := newStockHarness(t)
	level := h.stock.addLevel(7, 3, 0)
	level.MaxQty = 4
	h.stock.addLevel(7, 2, 20) // 中心库有货
	ctx := context.Background()

	created, err := h.svc.ScanEmpty(ctx, spareTestScope, level.ID)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	partial, err := h.svc.ReceiveReplenishment(ctx, spareTestScope, created.ID, &ReceiveInput{Qty: 3})
	if err != nil {
		t.Fatalf("receipt 3: %v", err)
	}
	if partial.State != mechops.ReplenishmentStateOpen {
		t.Fatalf("部分入库后 state = %q, want open", partial.State)
	}
	if partial.Progress() != "3/4" {
		t.Fatalf("progress = %q, want 3/4（R-37-8 的「已到 N/M」）", partial.Progress())
	}
	if h.stock.level(7, 3).Qty != 3 {
		t.Fatalf("到货后站级柜 qty = %d, want 3", h.stock.level(7, 3).Qty)
	}

	final, err := h.svc.ReceiveReplenishment(ctx, spareTestScope, created.ID, &ReceiveInput{Qty: 1})
	if err != nil {
		t.Fatalf("receipt 1: %v", err)
	}
	if final.State != mechops.ReplenishmentStateFulfilled {
		t.Fatalf("达到需求量后 state = %q, want fulfilled", final.State)
	}
	for _, r := range h.stock.repls {
		if r.ID == created.ID && r.OpenKey != nil {
			t.Fatal("关闭时必须把 open_key 置 NULL（漏写会让该库位永久不能再建补货单）")
		}
	}
	// 关闭之后还能再扫码建新单 —— open_key 释放的端到端证据。
	if again, err := h.svc.ScanEmpty(ctx, spareTestScope, level.ID); err != nil || again.Existing {
		t.Fatalf("关闭后重新扫码应该建新单，got existing=%v err=%v", again != nil && again.Existing, err)
	}
}

// TestReceiveRejectsClosedReplenishment：已关闭的单再登记到货 → 409。
func TestReceiveRejectsClosedReplenishment(t *testing.T) {
	h := newStockHarness(t)
	level := h.stock.addLevel(7, 3, 0)
	level.MaxQty = 1
	h.stock.addLevel(7, 2, 5)
	ctx := context.Background()
	created, err := h.svc.ScanEmpty(ctx, spareTestScope, level.ID)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if _, err := h.svc.ReceiveReplenishment(ctx, spareTestScope, created.ID, &ReceiveInput{Qty: 1}); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	if _, err := h.svc.ReceiveReplenishment(ctx, spareTestScope, created.ID, &ReceiveInput{Qty: 1}); !errors.Is(err, ErrReplenishmentClosed) {
		t.Fatalf("关闭后再到货 → %v, want ErrReplenishmentClosed", err)
	}
}

// ---------------------------------------------------------------------------
// R-37-3：水位三段校验
// ---------------------------------------------------------------------------

// TestStockLevelBounds：`0 ≤ 下限 ≤ 上限`，违反 → 400；qty 不可 PATCH（R-37-9）。
func TestStockLevelBounds(t *testing.T) {
	h := newStockHarness(t)
	ctx := context.Background()
	for _, in := range []*LevelInput{
		{PartID: 7, LocationID: 3, MinQty: -1, MaxQty: 5},
		{PartID: 7, LocationID: 3, MinQty: 6, MaxQty: 5},
		{PartID: 999, LocationID: 3},
		{PartID: 7, LocationID: 999},
		{PartID: 7, LocationID: 3, KanbanState: "quarter"},
	} {
		if _, err := h.svc.UpsertStockLevel(ctx, spareTestScope, in); !isErrInvalid(err) {
			t.Fatalf("%+v → %v, want ErrInvalid", in, err)
		}
	}
	if h.stock.createCalls != 0 {
		t.Fatalf("被拒绝的请求不该建水位，got %d", h.stock.createCalls)
	}

	level, err := h.svc.UpsertStockLevel(ctx, spareTestScope, &LevelInput{
		PartID: 7, LocationID: 3, MinQty: 2, MaxQty: 10,
	})
	if err != nil {
		t.Fatalf("合法水位 → %v", err)
	}
	if level.KanbanState != mechops.KanbanStateFull {
		t.Fatalf("缺省看板 = %q, want full", level.KanbanState)
	}
	// 重复建 → 409（uk_ssl 语义）。
	if _, err := h.svc.UpsertStockLevel(ctx, spareTestScope, &LevelInput{
		PartID: 7, LocationID: 3, MinQty: 1, MaxQty: 2,
	}); !isErrConflicts(err) {
		t.Fatalf("重复建水位 → %v, want ErrConflict", err)
	}
	// PATCH qty → 400，文案指向三条合法路径。
	qty := 42
	if _, err := h.svc.UpdateStockLevel(ctx, spareTestScope, level.ID, LevelPatch{Qty: &qty}); !isErrInvalid(err) {
		t.Fatalf("PATCH qty → %v, want ErrInvalid（R-37-9）", err)
	}
}

// TestLocationSiteConflict：同一点位只能有一个在用的站级柜（R-37-1 → 409）。
func TestLocationSiteConflict(t *testing.T) {
	h := newStockHarness(t)
	siteID := uint64(88)
	ctx := context.Background()
	if _, err := h.svc.CreateStockLocation(ctx, spareTestScope, &LocationInput{
		LocationCode: "LOC-S01-02", LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "第二个柜子", SiteID: &siteID, Dom: "dom-a",
	}); err != nil {
		t.Fatalf("第一个点位柜 → %v", err)
	}
	_, err := h.svc.CreateStockLocation(ctx, spareTestScope, &LocationInput{
		LocationCode: "LOC-S01-03", LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "同点位的第二个柜子", SiteID: &siteID, Dom: "dom-a",
	})
	if !errors.Is(err, ErrLocationSiteConflict) {
		t.Fatalf("同点位第二个在用站级柜 → %v, want ErrLocationSiteConflict", err)
	}
	// 停用的柜子不占位（否则"先停用旧的再建新的"这条唯一换柜路径会被挡住）。
	var created *mechops.StockLocation
	for _, l := range h.stock.locs {
		if l.LocationCode == "LOC-S01-02" {
			created = l
		}
	}
	if created == nil {
		t.Fatal("上一步建出来的库位没找到")
	}
	disabled := false
	if _, err := h.svc.UpdateStockLocation(ctx, spareTestScope, created.ID, LocationPatch{Enabled: &disabled}); err != nil {
		t.Fatalf("停用旧柜 → %v", err)
	}
	// 旧柜停用后，同一个点位可以建新柜（换柜的唯一可行路径）。
	if _, err := h.svc.CreateStockLocation(ctx, spareTestScope, &LocationInput{
		LocationCode: "LOC-S01-03", LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "换柜后的站级柜", SiteID: &siteID, Dom: "dom-a",
	}); err != nil {
		t.Fatalf("旧柜停用后应允许建新柜，got %v", err)
	}
}

// fakeIssuePayload 复刻存储层拼 payload 的**形状**（`{spare_part_id, qty,
// location_id}`，T-55 的聚合器在解析它）。刻意用 fmt 手写而不是 json.Marshal：
// 字段顺序也要一致，否则"payload 形状不变"这条断言会被字段重排骗过去。
func fakeIssuePayload(partID uint64, qty int, locationID uint64) string {
	if locationID == 0 {
		return fmt.Sprintf(`{"spare_part_id":%d,"qty":%d}`, partID, qty)
	}
	return fmt.Sprintf(`{"spare_part_id":%d,"qty":%d,"location_id":%d}`, partID, qty, locationID)
}

// errorsIsStockShortage 是 errors.Is(err, ErrStockShortage) 的薄包装（本文件
// 多处要用，写全每次都是三行）。
func errorsIsStockShortage(err error) bool { return errors.Is(err, ErrStockShortage) }

// GetSubstituteEdge 让 spareMasterFake 支持按边的两端点查。
//
// 定义在本文件而不是 spare_master_uc_test.go：那个文件属于 T-36 的验收，
// 补一个只被 T-37 用到的方法会让"T-36 的测试一行没改"这件事看不出真假。
func (f *spareMasterFake) GetSubstituteEdge(_ context.Context, partID, altPartID uint64) (*mechops.SpareSubstitute, error) {
	for _, s := range f.substitutes {
		if s.PartID == partID && s.AltPartID == altPartID {
			return s, nil
		}
	}
	return nil, notFound("spare substitute")
}

// ---------------------------------------------------------------------------
// F 的行级隔离（设计 §零⑥ 补的缺口）
// ---------------------------------------------------------------------------

// TestIssueRejectsWrongOwner：现场技师（F）只能在自己的工单上领件。
//
// 既有实现只做 requireDomain，于是 F 能在别人的工单上领件 —— 领用直接扣库存，
// 而"谁拿走了件"是要追责的。这里补一条 403（不是 409）：他有 orders:write，
// 缺的是"这张单是不是他的"。
func TestIssueRejectsWrongOwner(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	field := Scope{UserID: 777, UserName: "other@example.test", Role: RoleField, IsSuperuser: true}

	_, err := h.svc.IssueParts(context.Background(), field, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("F 在别人的单上领件 → %v, want ErrForbidden", err)
	}

	// 派给自己之后（assignee_id = 我）就能领。
	mine := uint64(777)
	h.order.AssigneeID = &mine
	if _, err := h.svc.IssueParts(context.Background(), field, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	}); err != nil {
		t.Fatalf("自己的单领件应该放行，got %v", err)
	}

	// 非 F 角色不受这条限制（调度/库管在谁的單上领件都可以）。
	h.order.AssigneeID = nil
	if _, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1}},
	}); err != nil {
		t.Fatalf("非 F 角色领件 → %v, want ok", err)
	}
}

// TestLocationTypeClosedSet：库位类型是四值闭集（R-37-1），越界 → 400，
// 且**一次都没碰存储**。
func TestLocationTypeClosedSet(t *testing.T) {
	h := newStockHarness(t)
	ctx := context.Background()
	for _, typ := range []string{"", "warehouse", "STATION-1"} {
		if _, err := h.svc.CreateStockLocation(ctx, spareTestScope, &LocationInput{
			LocationCode: "LOC-X", LocationType: typ, Name: "x",
		}); !isErrInvalid(err) {
			t.Fatalf("type=%q → %v, want ErrInvalid", typ, err)
		}
	}
	if h.stock.createCalls != 0 {
		t.Fatalf("被拒绝的请求仍调用了存储写入 %d 次", h.stock.createCalls)
	}
	// 四类都在闭集里（大写的输入归一成小写后放行）。
	for _, typ := range mechops.AllLocationTypes() {
		if _, err := h.svc.CreateStockLocation(ctx, spareTestScope, &LocationInput{
			LocationCode: "LOC-" + typ, LocationType: strings.ToUpper(typ),
			SectionCode: "S01", Name: "库位 " + typ, Dom: "dom-a",
		}); err != nil {
			t.Fatalf("type=%q 应该合法，got %v", typ, err)
		}
	}
}

// ---------------------------------------------------------------------------
// D-6：换回登记的归属校验（它是关单门禁的唯一出口，不能谁都能点）
// ---------------------------------------------------------------------------

// TestReplacedBackRejectsForeignDomain：跨中心的调用者不能给别人的工单登记换回。
//
// 不校验的后果很直接：任何持 `orders:write` 的人都能把别人中心一张单的"欠账"
// 抹掉，而 R-36-4 的关单门禁读的正是这一列。
func TestReplacedBackRejectsForeignDomain(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	// 领 7 顶 9：这条边是 (9 → 7)，级别「仅应急」（于是它带换回日期、进门禁）。
	h.parts.substitutes = append(h.parts.substitutes, &mechops.SpareSubstitute{
		ID: 4, PartID: 9, AltPartID: 7,
		Compatibility: mechops.CompatibilityEmergency, Remark: "抢修临时顶",
	})
	due := time.Now().AddDate(0, 0, 3)
	if _, err := h.svc.IssueParts(context.Background(), spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{
			SparePartID: 7, LocationID: 3, Qty: 1, SubstituteForPartID: 9, ReplaceBackDueAt: &due,
		}},
	}); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	mvID := h.stock.moves[0].ID

	// 工单属 dom:1，调用者只有 dom:2 → 403。
	foreign := Scope{UserID: 555, UserName: "other@example.test", Domains: []string{"dom:2"}}
	if _, err := h.svc.MarkReplacedBack(context.Background(), foreign, mvID, nil); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("跨中心登记换回 → %v, want ErrForbidden", err)
	}
	if h.stock.moves[0].ReplacedBackAt != nil {
		t.Fatal("被拒绝的请求仍写上了 replaced_back_at（校验必须在写之前）")
	}

	// 同中心的调用者放行。
	same := Scope{UserID: 556, UserName: "peer@example.test", Domains: []string{"dom:1"}}
	if _, err := h.svc.MarkReplacedBack(context.Background(), same, mvID, nil); err != nil {
		t.Fatalf("同中心登记换回 → %v, want ok", err)
	}

	// 不存在的流水 → 404（不是 500，也不是静默成功）。
	if _, err := h.svc.MarkReplacedBack(context.Background(), same, 999999, nil); !isNotFound(err) {
		t.Fatalf("不存在的流水 → %v, want ErrNotFound", err)
	}
}

// TestShortageDetailAlwaysCarriesActions：明细为空时 409 也必须给两个可执行动作
// （R-C-3「只报错不给动作不算通过」）。QA 的 D-1 正是"lines 与 actions 同时为空"
// 那个死路形状 —— 动作与明细解耦之后，最坏情况也还有下一步。
func TestShortageDetailAlwaysCarriesActions(t *testing.T) {
	for _, e := range []*ShortageError{
		{},
		{Title: "领用失败", Lines: []ShortageLine{}},
		{Title: "领用失败", Lines: []ShortageLine{{LineNo: 1, QtyRequested: 5, QtyAvailable: 3, QtyShortage: 2}}},
	} {
		detail, ok := e.ErrorDetail().(ShortageDetail)
		if !ok {
			t.Fatalf("ErrorDetail 类型 = %T", e.ErrorDetail())
		}
		if len(detail.Actions) != 2 {
			t.Fatalf("details.actions = %d 条, want 2（明细为空时更要给下一步）", len(detail.Actions))
		}
	}
}

// TestReplacedBackFailsClosedWhenOrderIsGone：流水指向的工单不存在 → **404**，
// 不是"查不到归属就放行"（D-6 的口径：这是门禁，不是可选的展示辅助）。
//
// fail-open 的后果很难发现：脏数据上这条校验静默失效，而调用方看到的仍是一次
// 200 —— 于是"任何持 orders:write 的人都能替别人销账"这个洞只在脏数据上敞开，
// 恰恰是最不容易被复现的那一种。
func TestReplacedBackFailsClosedWhenOrderIsGone(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	due := time.Now().AddDate(0, 0, 3)
	// 一条挂在**不存在**的工单（999）上的待换回流水。
	h.stock.moves = append(h.stock.moves, &mechops.StockMovement{
		ID: 4242, PartID: 7, LocationID: 3, DeltaQty: -1, QtyAfter: 4,
		MovementType: mechops.MovementTypeIssue,
		SourceType:   mechops.MovementSourceWorkOrder, SourceID: 999, SourceNo: "WO-999",
		ReplaceBackDueAt: &due,
	})
	if _, err := h.svc.MarkReplacedBack(context.Background(), spareTestScope, 4242, nil); !isNotFound(err) {
		t.Fatalf("工单不存在 → %v, want ErrNotFound（fail-closed，不许放行）", err)
	}
	if h.stock.moves[0].ReplacedBackAt != nil {
		t.Fatal("被拒绝的登记仍写上了 replaced_back_at")
	}
}

// ---------------------------------------------------------------------------
// D-7：`confirm_adapted` 不许在非「需改造」的行上留下假改造记录
// ---------------------------------------------------------------------------

// TestConfirmAdaptedRequiresAdaptedSubstitute：`confirm_adapted` 是"这次改造由
// 班组长点头了"的**声明**。它同时进事件 Note 与审计 payload（两处都是合规记录），
// 所以只能在"确实有一条「需改造」的替代关系"时被接受。
//
// 三类输入，两种处置：
//
//	普通领用（无替代件）带它      → 400（分类错误：没有可确认的对象）
//	完全兼容的替代件带它          → 接受，但**归一成 false**（级别不需要确认，
//	                                表单原样回传不该被打回）
//	「需改造」的替代件带它        → 接受并保留（这是唯一有意义的场景）
//
// 断言的落点是 `lastWrite`（真正进到存储层的参数）：只看响应/错误看不出来 ——
// 假的改造记录是"写下去"才成立的。
func TestConfirmAdaptedRequiresAdaptedSubstitute(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	h.stock.addLevel(9, 3, 5)
	ctx := context.Background()

	// ① 普通领用带 confirm_adapted → 400，且一次都没碰存储。
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1, ConfirmAdapted: true}},
	}); !isErrInvalid(err) {
		t.Fatalf("普通行带 confirm_adapted → %v, want ErrInvalid（会写下不成立的改造记录）", err)
	}
	if h.stock.issueCalls != 0 {
		t.Fatalf("被拒绝的请求仍调用了存储层 %d 次", h.stock.issueCalls)
	}

	// ② 完全兼容的替代件带 confirm_adapted → 接受，但落到存储层时必须是 false。
	h.parts.substitutes = append(h.parts.substitutes, &mechops.SpareSubstitute{
		ID: 9, PartID: 7, AltPartID: 9,
		Compatibility: mechops.CompatibilityFull, Remark: "同型号，可直接换",
	})
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{
			SparePartID: 9, LocationID: 3, Qty: 1,
			SubstituteForPartID: 7, ConfirmAdapted: true,
		}},
	}); err != nil {
		t.Fatalf("完全兼容的替代 → %v, want ok（表单回传不该被打回）", err)
	}
	if got := h.stock.lastWrite.Lines[0].ConfirmAdapted; got {
		t.Fatal("完全兼容的行被当成「需改造」确认了：事件 Note 与审计会各写下一句假话")
	}

	// ③ 「需改造」的替代件带它 → 保留（唯一有意义的场景，不能被上面的归一误伤）。
	//
	// 把同一条边 (7→9) 改成 adapted：`GetSubstituteEdge` 按边点查，两条同边记录
	// 只会命中第一条，所以这里**替换**而不是追加 —— 追加会让上面那条 full 继续
	// 生效，于是本段测的还是 ② 的分支（一个自己咬自己的测试）。
	h.parts.substitutes[0] = &mechops.SpareSubstitute{
		ID: 10, PartID: 7, AltPartID: 9,
		Compatibility: mechops.CompatibilityAdapted, Remark: "需加装 12V 转接件",
	}
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{
			SparePartID: 9, LocationID: 3, Qty: 1,
			SubstituteForPartID: 7, ConfirmAdapted: true,
		}},
	}); err != nil {
		t.Fatalf("「需改造」的替代 → %v, want ok", err)
	}
	if !h.stock.lastWrite.Lines[0].ConfirmAdapted {
		t.Fatal("「需改造」的确认被归一掉了：R-36-5 的改造记录会丢")
	}
}

// TestReplaceBackDateRequiresEmergencySubstitute：`replace_back_due_at` 只在
// 「仅应急」的替代件上有意义 —— 它是"这个件将来要换回原型号"的声明，会直接
// 点亮关单门禁（`HasUnreplacedEmergency`）。
//
// 与 `confirm_adapted` 同一界线：**分类错误 → 400**（非替代行带日期），
// **级别不匹配 → 归一**（完全兼容/需改造带日期清 nil，见
// TestConfirmAdaptedRequiresAdaptedSubstitute 与 QA 的
// TestReplaceBackDateOnlySurvivesForEmergency）。
//
// 为什么这一类必须挡住：一条普通领用带日期之后，流水就有了"待换回"事实，
// 工单永远关不掉，而门禁文案指着一行根本不是应急件的领用说"没换回" ——
// 现场既不知道该换回什么，也找不到出口。
func TestReplaceBackDateRequiresEmergencySubstitute(t *testing.T) {
	h := newStockHarness(t)
	h.stock.addLevel(7, 3, 5)
	h.stock.addLevel(9, 3, 5)
	ctx := context.Background()
	due := time.Now().AddDate(0, 0, 7)

	// ① 普通行（无 substitute_for_part_id）带日期 → 400，且一次都没碰存储。
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{SparePartID: 7, LocationID: 3, Qty: 1, ReplaceBackDueAt: &due}},
	}); !isErrInvalid(err) {
		t.Fatalf("普通行带 replace_back_due_at → %v, want ErrInvalid（会点亮关单门禁）", err)
	}
	if h.stock.issueCalls != 0 {
		t.Fatalf("被拒绝的请求仍调用了存储层 %d 次", h.stock.issueCalls)
	}

	// ② 反向：真「仅应急」替代 + 日期 → 200，且日期必须活着落到存储层
	// （守卫不能把 R-36-4 的事实一起误伤）。
	h.parts.substitutes = append(h.parts.substitutes, &mechops.SpareSubstitute{
		ID: 11, PartID: 7, AltPartID: 9,
		Compatibility: mechops.CompatibilityEmergency, Remark: "抢修临时顶",
	})
	if _, err := h.svc.IssueParts(ctx, spareTestScope, h.order.ID, &IssuePartsInput{
		Items: []IssueLineInput{{
			SparePartID: 9, LocationID: 3, Qty: 1,
			SubstituteForPartID: 7, ReplaceBackDueAt: &due,
		}},
	}); err != nil {
		t.Fatalf("「仅应急」替代带日期 → %v, want ok", err)
	}
	if h.stock.lastWrite.Lines[0].ReplaceBackDueAt == nil {
		t.Fatal("「仅应急」的换回日期被守卫误伤成 nil：R-36-4 的待换回事实会丢，关单门禁再也不拦")
	}
}
