package mechops

// ---------------------------------------------------------------------------
// T-37 / FR-504 路由层验收：权限键、409/400 的 code 与 details、五维回滚的
// 第四维（失败审计）与第五维（用户可见的 409）
//
// 为什么这两维必须在 HTTP 层验：审计由 `auditmw` 在**事务之外**写
// （`auditctx` 槽 + 响应码落 status），store 层看不见它；而"用户看到一条 409
// 且带逐行短缺"是响应体的形状，只有真路由 + 真 middleware 才能证明。
// 库存与流水的"逐字段一致 / 0 条流水 / 0 条事件"三维在
// store/spare_stock_atomic_test.go 里用真库验（server 层按架构约束不能 import
// data 层）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// ---------------------------------------------------------------------------
// fake
// ---------------------------------------------------------------------------

// routeSpareStockRepo 是 SpareStockRepo 的最小内存实现。
//
// 与 biz 侧的 spareStockFake 同形但不是同一份：server 包不能 import biz 的
// test 文件。它只还原**判定语义**（够不够、open 单幂等、失败不改数），
// SQL 与唯一索引由 store 的真库用例盯着。
type routeSpareStockRepo struct {
	biz.SpareStockRepo

	parts  *routeSpareRepo
	orders *routeOrderRepo

	levels []*mechops.SpareStockLevel
	repls  []*mechops.Replenishment
	moves  []*mechops.StockMovement

	issueCalls  int
	createCalls int
	// openStocktake 非 nil = 模拟"有一张进行中的全库盘点"（领用门禁）。
	openStocktake *biz.OpenStocktakeRef
	nextID        uint64
}

func newRouteSpareStockRepo(parts *routeSpareRepo, orders *routeOrderRepo) *routeSpareStockRepo {
	return &routeSpareStockRepo{parts: parts, orders: orders, nextID: 700}
}

func (f *routeSpareStockRepo) addLevel(partID, locationID uint64, qty int) *mechops.SpareStockLevel {
	f.nextID++
	l := &mechops.SpareStockLevel{
		ID: f.nextID, PartID: partID, LocationID: locationID, Qty: qty,
		MaxQty: 10, KanbanState: mechops.KanbanStateFull,
	}
	f.levels = append(f.levels, l)
	return l
}

func (f *routeSpareStockRepo) level(partID, locationID uint64) *mechops.SpareStockLevel {
	for _, l := range f.levels {
		if l.PartID == partID && l.LocationID == locationID {
			return l
		}
	}
	return nil
}

func (f *routeSpareStockRepo) GetLevel(_ context.Context, id uint64) (*mechops.SpareStockLevel, error) {
	for _, l := range f.levels {
		if l.ID == id {
			return l, nil
		}
	}
	return nil, fmt.Errorf("%w: stock level", errs.ErrNotFound)
}

func (f *routeSpareStockRepo) CreateLevel(_ context.Context, l *mechops.SpareStockLevel) error {
	f.createCalls++
	if f.level(l.PartID, l.LocationID) != nil {
		return fmt.Errorf("%w: duplicate stock level", errs.ErrConflict)
	}
	f.nextID++
	l.ID = f.nextID
	f.levels = append(f.levels, l)
	return nil
}

func (f *routeSpareStockRepo) UpdateLevel(_ context.Context, l *mechops.SpareStockLevel) error {
	cur := f.level(l.PartID, l.LocationID)
	if cur == nil {
		return fmt.Errorf("%w: stock level", errs.ErrNotFound)
	}
	cur.MinQty, cur.MaxQty, cur.ReorderPoint, cur.KanbanState =
		l.MinQty, l.MaxQty, l.ReorderPoint, l.KanbanState
	return nil
}

func (f *routeSpareStockRepo) SetKanban(_ context.Context, id uint64, state string) error {
	for _, l := range f.levels {
		if l.ID == id {
			l.KanbanState = state
			return nil
		}
	}
	return fmt.Errorf("%w: stock level", errs.ErrNotFound)
}

func (f *routeSpareStockRepo) ListLevels(_ context.Context, q biz.LevelQuery) ([]biz.LevelRow, int64, error) {
	out := make([]biz.LevelRow, 0, len(f.levels))
	for _, l := range f.levels {
		if q.PartID > 0 && l.PartID != q.PartID {
			continue
		}
		if q.LocationID > 0 && l.LocationID != q.LocationID {
			continue
		}
		row := biz.LevelRow{
			ID: l.ID, PartID: l.PartID, LocationID: l.LocationID,
			Qty: l.Qty, MinQty: l.MinQty, MaxQty: l.MaxQty, KanbanState: l.KanbanState,
		}
		if p := f.parts.parts[l.PartID]; p != nil {
			row.PartCode, row.PartName, row.Unit = p.PartCode, p.Name, p.Unit
			row.PartEnabled, row.Discontinued = p.Enabled, p.DiscontinuedAt != nil
		}
		if loc := f.parts.locations[l.LocationID]; loc != nil {
			row.LocationCode, row.LocationType = loc.LocationCode, loc.LocationType
			row.SectionCode, row.LocationAlive = loc.SectionCode, loc.Enabled
		}
		out = append(out, row)
	}
	return out, int64(len(out)), nil
}

func (f *routeSpareStockRepo) ListLocations(_ context.Context, q biz.LocationQuery) ([]*mechops.StockLocation, int64, error) {
	out := make([]*mechops.StockLocation, 0, len(f.parts.locations))
	for _, l := range f.parts.locations {
		if q.SectionCode != "" && l.SectionCode != q.SectionCode {
			continue
		}
		if q.Type != "" && l.LocationType != q.Type {
			continue
		}
		out = append(out, l)
	}
	return out, int64(len(out)), nil
}

func (f *routeSpareStockRepo) CreateLocation(_ context.Context, l *mechops.StockLocation) error {
	f.createCalls++
	f.nextID++
	l.ID = f.nextID
	f.parts.locations[l.ID] = l
	return nil
}

func (f *routeSpareStockRepo) UpdateLocation(_ context.Context, l *mechops.StockLocation) error {
	if _, ok := f.parts.locations[l.ID]; !ok {
		return fmt.Errorf("%w: stock location", errs.ErrNotFound)
	}
	f.parts.locations[l.ID] = l
	return nil
}

func (f *routeSpareStockRepo) ActiveStationAtSite(_ context.Context, siteID, excludeID uint64) (int, error) {
	n := 0
	for _, l := range f.parts.locations {
		if l.ID == excludeID || l.SiteID == nil || *l.SiteID != siteID {
			continue
		}
		if l.LocationType == mechops.LocationTypeStation && l.Enabled {
			n++
		}
	}
	return n, nil
}

func (f *routeSpareStockRepo) UpstreamLocation(_ context.Context, section, parentType string) (*mechops.StockLocation, error) {
	var best *mechops.StockLocation
	for _, l := range f.parts.locations {
		if l.LocationType != parentType || !l.Enabled {
			continue
		}
		if parentType != mechops.LocationTypeGroup && section != "" && l.SectionCode != section {
			continue
		}
		if best == nil || l.ID < best.ID {
			best = l
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: upstream stock location", errs.ErrNotFound)
	}
	return best, nil
}

func (f *routeSpareStockRepo) LoadIssueContext(_ context.Context, partIDs, locationIDs []uint64) (*biz.IssueContext, error) {
	out := &biz.IssueContext{
		Parts:     make(map[uint64]*mechops.SparePart, len(partIDs)),
		Locations: make(map[uint64]*mechops.StockLocation, len(locationIDs)),
	}
	for _, id := range partIDs {
		if p, ok := f.parts.parts[id]; ok {
			out.Parts[id] = p
		}
	}
	for _, id := range locationIDs {
		if l, ok := f.parts.locations[id]; ok {
			out.Locations[id] = l
		}
	}
	return out, nil
}

func (f *routeSpareStockRepo) IssueParts(_ context.Context, w biz.IssueWrite) (*biz.IssueResult, error) {
	f.issueCalls++
	snapshot := make(map[uint64]int, len(f.levels))
	for _, l := range f.levels {
		snapshot[l.ID] = l.Qty
	}
	moveCount, eventCount := len(f.moves), len(f.orders.events)
	rollback := func() {
		for _, l := range f.levels {
			if q, ok := snapshot[l.ID]; ok {
				l.Qty = q
			}
		}
		f.moves = f.moves[:moveCount]
		f.orders.events = f.orders.events[:eventCount]
	}
	res := &biz.IssueResult{}
	for i, line := range w.Lines {
		level := f.level(line.PartID, line.LocationID)
		available := 0
		if level != nil {
			available = level.Qty
		}
		if available < line.Qty {
			rollback()
			short := make([]biz.ShortageLine, 0, 1)
			for _, rest := range w.Lines[i:] {
				lv := f.level(rest.PartID, rest.LocationID)
				have := 0
				if lv != nil {
					have = lv.Qty
				}
				if have < rest.Qty {
					short = append(short, biz.ShortageLine{
						LineNo: rest.LineNo, SparePartID: rest.PartID, PartCode: rest.PartCode,
						LocationID: rest.LocationID, LocationCode: rest.LocationCode,
						QtyRequested: rest.Qty, QtyAvailable: have, QtyShortage: rest.Qty - have,
					})
				}
			}
			return nil, &biz.ShortageError{Title: "领用失败：库存不足，整单未生效", Lines: short}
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
		f.moves = append(f.moves, mv)
		ev := &mechops.WorkOrderEvent{
			OrderID: w.OrderID, EventType: mechops.WOEventPartIssued,
			FromStatus: w.OrderStatus, ToStatus: w.OrderStatus,
			ActorName: w.ActorName,
			PayloadJSON: fmt.Sprintf(`{"spare_part_id":%d,"qty":%d,"location_id":%d}`,
				line.PartID, line.Qty, line.LocationID),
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
		res.Lines = append(res.Lines, biz.IssueLineResult{
			LineNo: line.LineNo, PartID: line.PartID, LocationID: line.LocationID,
			Qty: line.Qty, QtyAfter: level.Qty, MovementID: mv.ID, EventID: ev.ID,
			ConfirmAdapted: line.ConfirmAdapted,
		})
	}
	return res, nil
}

func (f *routeSpareStockRepo) HasUnreplacedEmergency(_ context.Context, orderID uint64) ([]biz.UnreplacedEmergency, error) {
	out := make([]biz.UnreplacedEmergency, 0, 1)
	for _, m := range f.moves {
		if m.SourceID != orderID || !m.IsUnreplacedEmergency() {
			continue
		}
		out = append(out, biz.UnreplacedEmergency{
			MovementID: m.ID, OrderID: orderID, PartID: m.PartID,
			Qty: -m.DeltaQty, LocationID: m.LocationID, DueAt: *m.ReplaceBackDueAt,
		})
	}
	return out, nil
}

// HasOpenStocktake 报告"有没有进行中的盘点"（领用门禁 §5.4④）。
//
// 收下 sectionCodes 但不用它：本层验的是 HTTP 形状（409 + 错误码 + 两个动作），
// 门禁的**作用域收窄**（G-1）在 store 与 biz 两层各有用例。
func (f *routeSpareStockRepo) HasOpenStocktake(_ context.Context, _ []string) (*biz.OpenStocktakeRef, error) {
	return f.openStocktake, nil
}

// Movement 点查一条流水（D-6：换回登记写之前要读它，才能校验归属）。
func (f *routeSpareStockRepo) Movement(_ context.Context, id uint64) (*biz.MovementRow, error) {
	for _, m := range f.moves {
		if m.ID != id {
			continue
		}
		code := ""
		if p := f.parts.parts[m.PartID]; p != nil {
			code = p.PartCode
		}
		return &biz.MovementRow{
			ID: m.ID, PartID: m.PartID, PartCode: code, LocationID: m.LocationID,
			DeltaQty: m.DeltaQty, QtyAfter: m.QtyAfter, MovementType: m.MovementType,
			SourceType: m.SourceType, SourceID: m.SourceID, SourceNo: m.SourceNo,
			ReplaceBackDueAt: m.ReplaceBackDueAt, ReplacedBackAt: m.ReplacedBackAt,
			CreatedAt: m.CreatedAt,
		}, nil
	}
	return nil, fmt.Errorf("%w: stock movement", errs.ErrNotFound)
}

func (f *routeSpareStockRepo) MarkReplacedBack(_ context.Context, movementID uint64, at time.Time) (*biz.MovementRow, error) {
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
		return &biz.MovementRow{
			ID: m.ID, PartID: m.PartID, DeltaQty: m.DeltaQty,
			// SourceType/SourceID/SourceNo 必须与真实现的 `loadMovement` 投影一致：
			// handler 用它们把 replace-back 的审计锚到**工单 id**（D-6）。
			// fake 不投影这三列的话，那条修正在测试里永远走 fallback 分支，
			// 等于没验。
			SourceType: m.SourceType, SourceID: m.SourceID, SourceNo: m.SourceNo,
			ReplaceBackDueAt: m.ReplaceBackDueAt, ReplacedBackAt: m.ReplacedBackAt,
		}, nil
	}
	return nil, fmt.Errorf("%w: stock movement", errs.ErrNotFound)
}

func (f *routeSpareStockRepo) OpenReplenishment(_ context.Context, w biz.OpenReplenishmentWrite) (*biz.ReplenishmentRow, bool, error) {
	for _, r := range f.repls {
		if r.PartID == w.PartID && r.ToLocationID == w.ToLocationID &&
			r.State == mechops.ReplenishmentStateOpen {
			return f.rowOf(r), true, nil
		}
	}
	openKey := mechops.ReplenishmentOpenKey
	f.nextID++
	r := &mechops.Replenishment{
		ID: f.nextID, ReplCode: w.ReplCode, PartID: w.PartID,
		FromLocationID: w.FromLocationID, ToLocationID: w.ToLocationID,
		RequestedQty: w.RequestedQty, State: mechops.ReplenishmentStateOpen,
		Source: w.Source, OpenKey: &openKey, CreatedBy: w.CreatedBy, CreatedAt: time.Now(),
	}
	f.repls = append(f.repls, r)
	if lv := f.level(w.PartID, w.ToLocationID); lv != nil {
		lv.KanbanState = mechops.KanbanStateEmpty
	}
	return f.rowOf(r), false, nil
}

func (f *routeSpareStockRepo) CreateTransfer(_ context.Context, w biz.TransferWrite) (*biz.ReplenishmentRow, error) {
	from := f.level(w.PartID, w.FromLocationID)
	if from == nil || from.Qty < w.Qty {
		available := 0
		if from != nil {
			available = from.Qty
		}
		return nil, &biz.ShortageError{Title: "调拨失败：来源库位库存不足，整单未生效",
			Lines: []biz.ShortageLine{{SparePartID: w.PartID, LocationID: w.FromLocationID,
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

func (f *routeSpareStockRepo) ReceiveReplenishment(_ context.Context, w biz.ReceiveWrite) (*biz.ReplenishmentRow, error) {
	for _, r := range f.repls {
		if r.ID != w.ReplenishmentID {
			continue
		}
		if r.State != mechops.ReplenishmentStateOpen {
			return nil, fmt.Errorf("%w: 补货单已 %s", biz.ErrReplenishmentClosed, r.State)
		}
		from := f.level(r.PartID, r.FromLocationID)
		if from == nil || from.Qty < w.Qty {
			return nil, &biz.ShortageError{Title: "调拨失败：来源库位库存不足，整单未生效"}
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
			r.OpenKey = nil
			now := time.Now()
			r.FulfilledAt = &now
		}
		return f.rowOf(r), nil
	}
	return nil, fmt.Errorf("%w: replenishment", errs.ErrNotFound)
}

func (f *routeSpareStockRepo) GetReplenishment(_ context.Context, id uint64) (*biz.ReplenishmentRow, error) {
	for _, r := range f.repls {
		if r.ID == id {
			return f.rowOf(r), nil
		}
	}
	return nil, fmt.Errorf("%w: replenishment", errs.ErrNotFound)
}

func (f *routeSpareStockRepo) ListReplenishments(_ context.Context, q biz.ReplenishmentQuery) ([]biz.ReplenishmentRow, int64, error) {
	out := make([]biz.ReplenishmentRow, 0, len(f.repls))
	for _, r := range f.repls {
		if q.State != "" && r.State != q.State {
			continue
		}
		out = append(out, *f.rowOf(r))
	}
	return out, int64(len(out)), nil
}

func (f *routeSpareStockRepo) ListStockMovements(_ context.Context, q biz.MovementQuery) ([]biz.MovementRow, int64, error) {
	out := make([]biz.MovementRow, 0, len(f.moves))
	for _, m := range f.moves {
		if q.Unreplaced != nil && m.IsUnreplacedEmergency() != *q.Unreplaced {
			continue
		}
		if q.SourceNo != "" && m.SourceNo != q.SourceNo {
			continue
		}
		out = append(out, biz.MovementRow{
			ID: m.ID, PartID: m.PartID, LocationID: m.LocationID,
			DeltaQty: m.DeltaQty, QtyAfter: m.QtyAfter, MovementType: m.MovementType,
			SourceType: m.SourceType, SourceID: m.SourceID, SourceNo: m.SourceNo,
			ReplaceBackDueAt: m.ReplaceBackDueAt, ReplacedBackAt: m.ReplacedBackAt,
			CreatedAt: m.CreatedAt,
		})
	}
	return out, int64(len(out)), nil
}

func (f *routeSpareStockRepo) rowOf(r *mechops.Replenishment) *biz.ReplenishmentRow {
	row := &biz.ReplenishmentRow{
		ID: r.ID, ReplCode: r.ReplCode, PartID: r.PartID,
		FromLocationID: r.FromLocationID, ToLocationID: r.ToLocationID,
		RequestedQty: r.RequestedQty, ReceivedQty: r.ReceivedQty,
		State: r.State, Source: r.Source, CreatedAt: r.CreatedAt, FulfilledAt: r.FulfilledAt,
	}
	if p := f.parts.parts[r.PartID]; p != nil {
		row.PartCode, row.PartName, row.Unit = p.PartCode, p.Name, p.Unit
	}
	if l := f.parts.locations[r.FromLocationID]; l != nil {
		row.FromLocationCode = l.LocationCode
	}
	if l := f.parts.locations[r.ToLocationID]; l != nil {
		row.ToLocationCode = l.LocationCode
	}
	return row
}

// ---------------------------------------------------------------------------
// 装置
// ---------------------------------------------------------------------------

// stockServer 是"库存端点"的最小装配（真 chi + 真 auditmw）。
type stockServer struct {
	router chi.Router
	stock  *routeSpareStockRepo
	spares *routeSpareRepo
	orders *routeOrderRepo
	audit  *auditRowRecorder
}

func newStockServer(t *testing.T, role string) *stockServer {
	t.Helper()
	return newStockServerWith(t, role, false)
}

// newStockServerSuper 用**超管**身份装配：领用要过 requireDomain（工单的 dom
// 必须与调用方的 dom 交集非空），而 `svc.New(domain, nil)` 没有 IAM 端口，
// Scope 的 Domains 恒为空 → 非 admin 角色一律 403。超管身份让"业务校验"这条
// 路径可达。
//
// T-51：超管 + F 的组合仍是**单值回落**路径 —— 测试 Scope 没有 MechopsRoles，
// tenant 角色是 mechops_field，于是 fieldDoms() 的 all=true 让
// IsFieldScope() 与 RoleIn(dom) 都判成 F，行级规则照常生效。
// （这也是"AllDomains 为真时忽略 FieldDoms"那条规则的载体：超管不会被
//  `dom IN (field)` 限制住。）
func newStockServerSuper(t *testing.T, role string) *stockServer {
	t.Helper()
	return newStockServerWith(t, role, true)
}

func newStockServerWith(t *testing.T, role string, superuser bool) *stockServer {
	t.Helper()
	orders := newRouteOrderRepo()
	spares := newRouteSpareRepo(orders)
	// 站级柜 + 中心库：补货链条的最小形状（S01 中心 ← S01 站级柜）。
	// T-51 P1-1：库位夹具都带中心归属（dom='' 的未归属行对任何人不可见）。
	spares.locations[2] = &mechops.StockLocation{
		ID: 2, LocationCode: "LOC-S01-C", LocationType: mechops.LocationTypeCenter,
		SectionCode: "S01", Enabled: true, Dom: "dom:1",
	}
	spares.locations[4] = &mechops.StockLocation{
		ID: 4, LocationCode: "LOC-S01-01", LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Enabled: true, Dom: "dom:1",
	}
	stock := newRouteSpareStockRepo(spares, orders)
	// T-55 的 location 3 是"中心库"，但它在 fixture 里没有 Enabled 标记 ——
	// T-37 起停用库位不可领用（R-37-1），所以这里补上。
	spares.locations[3].Enabled = true

	master := &routeStockMasterRepo{spares: spares, stock: stock}
	domain := biz.New(biz.Options{Spares: spares, Orders: orders, SpareStock: stock, SpareMaster: master})
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withStockRole(role, superuser))
	// T-51 P1：库位/计划是中心维度的对象 —— 零中心的调用者新建库位会 400
	// 「dom is required」（派生不出中心）。给夹具一个真中心（单中心 → 请求体
	// 不带 dom 时自动派生）。
	New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}})).Register(router)
	return &stockServer{router: router, stock: stock, spares: spares, orders: orders, audit: recorder}
}

// withStockRole 复刻 auth.Middleware 的身份注入（roleFallback 里的五个角色名）。
func withStockRole(role string, superuser bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "keeper@example.test", Role: role, IsSuperuser: superuser,
			})
			next.ServeHTTP(w, r)
		})
	}
}

func (s *stockServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

func (s *stockServer) post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return s.do(t, http.MethodPost, path, body)
}

// routeStockMasterRepo 只实现库存端点用到的那两件事（点查 + 汇总重算）。
//
// 不直接用 routeSpareMasterRepo：那份 fake 自带一套 parts，与 routeSpareRepo
// 的 parts 是两份数据 —— 本文件的断言（"重算后汇总 = 明细之和"）必须看到
// **同一份**备件，否则它验的是 fake 的自洽性。
type routeStockMasterRepo struct {
	biz.SpareMasterRepo
	spares *routeSpareRepo
	stock  *routeSpareStockRepo
}

func (f *routeStockMasterRepo) GetPart(_ context.Context, id uint64) (*mechops.SparePart, error) {
	if p, ok := f.spares.parts[id]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("%w: spare part", errs.ErrNotFound)
}

// GetSubstituteEdge 让"需改造替代件"这条路径可达（D-2 的审计留痕要用它）。
// 固定返回 (9 → 7, adapted)：领 7 顶 9 时必须带 confirm_adapted。
func (f *routeStockMasterRepo) GetSubstituteEdge(_ context.Context, partID, altPartID uint64) (*mechops.SpareSubstitute, error) {
	if partID == 9 && altPartID == 7 {
		return &mechops.SpareSubstitute{
			ID: 77, PartID: 9, AltPartID: 7,
			Compatibility: mechops.CompatibilityAdapted, Remark: "需加装 12V 转接件",
		}, nil
	}
	return nil, fmt.Errorf("%w: spare substitute", errs.ErrNotFound)
}

func (f *routeStockMasterRepo) GetLocation(_ context.Context, id uint64) (*mechops.StockLocation, error) {
	if l, ok := f.spares.locations[id]; ok {
		return l, nil
	}
	return nil, fmt.Errorf("%w: stock location", errs.ErrNotFound)
}

func (f *routeStockMasterRepo) RecountPartStock(_ context.Context, id uint64) (int, int, error) {
	p, ok := f.spares.parts[id]
	if !ok {
		return 0, 0, fmt.Errorf("%w: spare part", errs.ErrNotFound)
	}
	before := p.Stock
	sum := 0
	for _, l := range f.stock.levels {
		if l.PartID == id {
			sum += l.Qty
		}
	}
	if sum == before {
		return before, before, nil
	}
	p.Stock = sum
	return before, sum, nil
}

// uint64PtrForTest 造一个 uint64 指针（工单的 assignee_id 要它）。
func uint64PtrForTest(v uint64) *uint64 { return &v }

// containsSubstring 是 strings.Contains 的薄包装（断言可读性用）。
func containsSubstring(haystack, needle string) bool { return strings.Contains(haystack, needle) }

// ---------------------------------------------------------------------------
// ④ 五维回滚之四：失败必须留 1 条 failure 审计
// ---------------------------------------------------------------------------

// TestIssueShortageWritesOneFailureAudit 是五维回滚的**第四维**：
// 事务回滚了，但审计**必须留一条 failure**（审计在 auditmw、事务之外）。
//
// 为什么这一维最重要：事后要判断"是填错了数量还是真的缺货"，而 409 的
// details 只活在响应里 —— 没有这条审计，两次失败的领用在日志里毫无痕迹。
func TestIssueShortageWritesOneFailureAudit(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 1)

	rec := s.post(t, "/v1/mechops/orders/1/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":5}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1（失败也必须留痕，且只留一条）", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Action != auditmodel.ActionMechopsPartIssue {
		t.Fatalf("action = %q, want %q", row.Action, auditmodel.ActionMechopsPartIssue)
	}
	if row.Status != auditmodel.StatusFailure {
		t.Fatalf("status = %q, want failure（事务回滚不该带走审计）", row.Status)
	}
	if row.ErrorCode != "mechops.stock_shortage" {
		t.Fatalf("error_code = %q, want mechops.stock_shortage（审计要能按 code 筛）", row.ErrorCode)
	}
	if row.ResourceID != "1" {
		t.Fatalf("resource_id = %q, want 工单 id \"1\"", row.ResourceID)
	}
	// 五维之一：库存没变。
	if got := s.stock.level(7, 3).Qty; got != 1 {
		t.Fatalf("qty = %d, want 1（失败不得改库存）", got)
	}
	if len(s.orders.events) != 0 {
		t.Fatalf("part_issued 事件 = %d 条, want 0", len(s.orders.events))
	}
	if len(s.stock.moves) != 0 {
		t.Fatalf("流水 = %d 条, want 0", len(s.stock.moves))
	}
}

// TestIssueShortageReturns409WithShortageDetails 是五维回滚的**第五维**：
// 用户看到一条 409，带逐行短缺（哪一行、要几个、只剩几个、差几个）与两个
// 可执行动作（R-C-3：只报错不给动作不算通过）。
func TestIssueShortageReturns409WithShortageDetails(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 1)

	rec := s.post(t, "/v1/mechops/orders/1/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":4}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	code, details := decodeErr(t, rec)
	if code != "mechops.stock_shortage" {
		t.Fatalf("code = %q, want mechops.stock_shortage（mapError 分支必须排在 errs.ErrConflict 之前）", code)
	}
	var got struct {
		Lines []struct {
			LineNo       int    `json:"line_no"`
			SparePartID  uint64 `json:"spare_part_id"`
			PartCode     string `json:"part_code"`
			LocationCode string `json:"location_code"`
			Requested    int    `json:"requested"`
			Available    int    `json:"available"`
			Shortage     int    `json:"shortage"`
		} `json:"lines"`
		Actions []struct {
			Action string `json:"action"`
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(details, &got); err != nil {
		t.Fatalf("details 解不出来：%v（details=%s）", err, string(details))
	}
	if len(got.Lines) != 1 {
		t.Fatalf("details.lines = %d 条, want 1", len(got.Lines))
	}
	line := got.Lines[0]
	if line.Requested != 4 || line.Available != 1 || line.Shortage != 3 {
		t.Fatalf("短缺明细 = %+v, want 要 4 / 剩 1 / 差 3", line)
	}
	if line.PartCode != "SP-0007" || line.LocationCode != "LOC-S01-C" {
		t.Fatalf("短缺明细缺展示列：%+v（用户看不懂 #7 在 #3 是什么意思）", line)
	}
	if len(got.Actions) != 2 {
		t.Fatalf("details.actions = %d 条, want 2（改数量 / 去补货）", len(got.Actions))
	}
}

// TestIssueSuccessIsOneEventPerLine：成功路径 —— 每行一条事件，响应同时给
// `events` 与（单行时）旧的 `event`（设计 §8 第 7 条：只增字段）。
func TestIssueSuccessIsOneEventPerLine(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 5)

	rec := s.post(t, "/v1/mechops/orders/1/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":2},{"spare_part_id":7,"location_id":3,"qty":1}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Events []*mechops.WorkOrderEvent `json:"events"`
		Event  *mechops.WorkOrderEvent   `json:"event"`
		Lines  []struct {
			QtyAfter int `json:"qty_after"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Events) != 2 {
		t.Fatalf("events = %d, want 2（每行一条，保住 T-55 的聚合口径）", len(body.Events))
	}
	if body.Event != nil {
		t.Fatal("两行领用时 event 必须缺省（旧字段只在恰好 1 行时给）")
	}
	if len(body.Lines) != 2 || body.Lines[0].QtyAfter != 3 || body.Lines[1].QtyAfter != 2 {
		t.Fatalf("lines = %+v, want qty_after 3 / 2（顺序即请求序）", body.Lines)
	}
	if got := s.stock.level(7, 3).Qty; got != 2 {
		t.Fatalf("qty = %d, want 2", got)
	}
}

// ---------------------------------------------------------------------------
// 权限：写端点要 stock:write，唯一例外是 replace-back
// ---------------------------------------------------------------------------

// TestStockWriteEndpointsRequireStockWrite：O / V / F 拿不到 stock:write，
// 四个写端点都必须 403 且**一次都没碰存储**。
func TestStockWriteEndpointsRequireStockWrite(t *testing.T) {
	for _, role := range []string{"mechops_operator", "mechops_viewer", "mechops_field"} {
		t.Run(role, func(t *testing.T) {
			s := newStockServer(t, role)
			cases := []struct{ method, path, body string }{
				{http.MethodPost, "/v1/mechops/stock-locations",
					`{"location_code":"LOC-X","location_type":"station","name":"x"}`},
				{http.MethodPost, "/v1/mechops/stock-levels", `{"part_id":7,"location_id":3}`},
				{http.MethodPost, "/v1/mechops/replenishments", `{"part_id":7,"to_location_id":3,"qty":1}`},
				{http.MethodPost, "/v1/mechops/stock-levels/1/empty-scans", ``},
			}
			for _, c := range cases {
				rec := s.do(t, c.method, c.path, c.body)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s %s → %d, want 403（body=%s）", c.method, c.path, rec.Code, rec.Body.String())
				}
			}
			if s.stock.createCalls != 0 {
				t.Fatalf("被拒绝的请求仍调用了存储写入 %d 次", s.stock.createCalls)
			}
		})
	}
	// S（中心库管）两个写键都有。
	s := newStockServer(t, "mechops_section")
	rec := s.post(t, "/v1/mechops/stock-locations",
		`{"location_code":"LOC-S01-09","location_type":"station","section_code":"S01","name":"新柜子"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("S 建库位 → %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != auditmodel.ActionMechopsStockLocationWrite {
		t.Fatalf("审计行 = %+v, want 1 条 %s", s.audit.rows, auditmodel.ActionMechopsStockLocationWrite)
	}
}

// TestReplaceBackUsesOrdersWrite：换回登记用 `orders:write`（F 有），
// 而 F **不能**用 stock:write 的端点 —— 这条权限划分是关单门禁不死锁的前提。
func TestReplaceBackUsesOrdersWrite(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 5)
	due := time.Now().AddDate(0, 0, 3)
	if _, err := s.stock.IssueParts(context.Background(), biz.IssueWrite{
		OrderID: 1, OrderNo: "WO-1", OrderStatus: mechops.OrderProcessing,
		Lines: []biz.IssueLine{{
			LineNo: 1, PartID: 7, LocationID: 3, Qty: 1, ReplaceBackDueAt: &due,
		}},
	}); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	mvID := s.stock.moves[0].ID

	rec := s.post(t, fmt.Sprintf("/v1/mechops/stock-movements/%d/replace-back", mvID),
		`{"note":"已换回原型号"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("F 登记换回 → %d, want 200（他有 orders:write，body=%s）", rec.Code, rec.Body.String())
	}
	if s.stock.moves[0].ReplacedBackAt == nil {
		t.Fatal("replaced_back_at 没写上")
	}
	// F 的另一半（"不能碰 stock:write 的端点"）在
	// TestStockWriteEndpointsRequireStockWrite 里验 —— 那里用的是**非超管**
	// 身份，guard 才会真的按 roleFallback 拒绝；本用例为了让领用走过 dom
	// 校验用的是超管身份，超管对 Allowed() 是短路放行的。
}

// ---------------------------------------------------------------------------
// 400 / 409 的 code 与可操作性
// ---------------------------------------------------------------------------

// TestReplenishDirectionIs400WithCode：方向非法 → 400 `mechops.replenish_direction`，
// 且文案要说出"请先调拨到上级/下级库位"（R-37-2 原文）。
func TestReplenishDirectionIs400WithCode(t *testing.T) {
	s := newStockServer(t, "mechops_section")
	// 站级柜 → 中心库（逆向）。
	rec := s.post(t, "/v1/mechops/replenishments",
		`{"part_id":7,"to_location_id":2,"from_location_id":4,"qty":1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	code, _ := decodeErr(t, rec)
	if code != "mechops.replenish_direction" {
		t.Fatalf("code = %q, want mechops.replenish_direction（mapError 分支必须在 errs.ErrInvalid 之前）", code)
	}
	if !containsSubstring(rec.Body.String(), "上级") {
		t.Fatalf("400 文案要给下一步（「请先调拨到上级/下级库位」）：%s", rec.Body.String())
	}
}

// TestScanEmptyIsIdempotentHTTP：扫码两次 → 同一个 id，且第二次 existing=true，
// 库存数字两次都没变（R-37-7）。
func TestScanEmptyIsIdempotentHTTP(t *testing.T) {
	s := newStockServer(t, "mechops_section")
	level := s.stock.addLevel(7, 4, 0)
	level.MaxQty = 5

	first := s.post(t, fmt.Sprintf("/v1/mechops/stock-levels/%d/empty-scans", level.ID), ``)
	if first.Code != http.StatusOK {
		t.Fatalf("first scan → %d, want 200（body=%s）", first.Code, first.Body.String())
	}
	var one struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
		Replen   int    `json:"requested_qty"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &one); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if one.Existing {
		t.Fatal("第一次扫码不该是 existing")
	}
	if one.Replen != 5 {
		t.Fatalf("requested_qty = %d, want 5（扫码时冻结）", one.Replen)
	}
	if one.Message == "" {
		t.Fatal("message 不能为空")
	}

	second := s.post(t, fmt.Sprintf("/v1/mechops/stock-levels/%d/empty-scans", level.ID), ``)
	if second.Code != http.StatusOK {
		t.Fatalf("second scan → %d, want 200（幂等，不是 409）", second.Code)
	}
	var two struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
	}
	_ = json.Unmarshal(second.Body.Bytes(), &two)
	if !two.Existing || two.ID != one.ID {
		t.Fatalf("第二次扫码 = id %d existing=%v, want id %d existing=true", two.ID, two.Existing, one.ID)
	}
	if got := s.stock.level(7, 4).Qty; got != 0 {
		t.Fatalf("扫码不得动库存数字，qty = %d", got)
	}
}

// TestStockLevelPatchRejectsQty：PATCH 带 qty → 400，文案指向三条合法路径
// （领用 / 补货 / 盘点），而不是"字段不存在"。
func TestStockLevelPatchRejectsQty(t *testing.T) {
	s := newStockServer(t, "mechops_section")
	level := s.stock.addLevel(7, 3, 5)
	rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/stock-levels/%d", level.ID), `{"qty":42}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if !containsSubstring(rec.Body.String(), "stocktakes") {
		t.Fatalf("400 文案要指向盘点/补货这两条合法路径：%s", rec.Body.String())
	}
	if got := s.stock.level(7, 3).Qty; got != 5 {
		t.Fatalf("被拒绝的 PATCH 改了 qty：%d", got)
	}
}

// TestRecountAuditsOnlyWhenChanged：重算无变化 → 不记审计（否则每次巡检式
// 重算都把审计刷满）；有变化 → 一条（R-37-11 的"重算前后变化必须留痕"）。
func TestRecountAuditsOnlyWhenChanged(t *testing.T) {
	s := newStockServer(t, "mechops_section")
	s.spares.parts[7].Stock = 0 // 明细之和也是 0（没有任何水位行）→ 无变化
	rec := s.post(t, "/v1/mechops/spare-parts/7/stock-recount", ``)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("无变化时不该记审计，got %+v", s.audit.rows)
	}
	// 再补一条水位 → 明细之和 3 ≠ 缓存 0 → 变化 → 一条审计。
	s.stock.addLevel(7, 3, 3)
	s.spares.parts[7].Stock = 0
	if rec := s.post(t, "/v1/mechops/spare-parts/7/stock-recount", ``); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != auditmodel.ActionMechopsStockRecount {
		t.Fatalf("审计行 = %+v, want 1 条 %s", s.audit.rows, auditmodel.ActionMechopsStockRecount)
	}
}

// TestReplaceBackHasItsOwnAuditAction：换回登记用**独立动作键**
// `mechops_part_replace_back`，`resource_id` 仍是工单 id（与领用同锚点），
// 流水 id 进 payload。
//
// 两个目标不冲突：
//   - 按**工单**查"这张单的备件动作"—— 两条审计同一 resource_id，一次查全；
//   - 按**动作**筛"这个月换回来了几次"—— 领出去与还回来是两个动词，并进
//     `mechops_part_issue` 就只能靠 payload 反推。
func TestReplaceBackHasItsOwnAuditAction(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.stock.addLevel(7, 3, 5)
	due := time.Now().AddDate(0, 0, 3)
	if _, err := s.stock.IssueParts(context.Background(), biz.IssueWrite{
		OrderID: 1, OrderNo: "WO-1", OrderStatus: mechops.OrderProcessing,
		Lines: []biz.IssueLine{{LineNo: 1, PartID: 7, LocationID: 3, Qty: 1, ReplaceBackDueAt: &due}},
	}); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	mvID := s.stock.moves[0].ID
	s.audit.rows = nil // 只看换回这一条

	rec := s.post(t, fmt.Sprintf("/v1/mechops/stock-movements/%d/replace-back", mvID), `{"note":"已换回"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("replace-back → %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Action != auditmodel.ActionMechopsPartReplaceBack {
		t.Fatalf("action = %q, want %q（独立动词：领出去 ≠ 还回来）",
			row.Action, auditmodel.ActionMechopsPartReplaceBack)
	}
	if row.ResourceID != "1" {
		t.Fatalf("resource_id = %q, want 工单 id \"1\"（与领用审计同锚点）", row.ResourceID)
	}
	var payload struct {
		Verb       string `json:"verb"`
		MovementID uint64 `json:"movement_id"`
		SourceNo   string `json:"source_no"`
	}
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		t.Fatalf("payload 解不出来：%v（payload=%s）", err, row.PayloadJSON)
	}
	if payload.MovementID != mvID || payload.Verb != "replace_back" || payload.SourceNo != "WO-1" {
		t.Fatalf("payload = %+v, want movement_id=%d / verb=replace_back / source_no=WO-1",
			payload, mvID)
	}
}

// TestIssueAuditRecordsAdaptedConfirm：D-2 —— `confirm_adapted` 是调用方自报的
// 布尔，如果只拿来放行、不落任何地方，事后就答不出"这次需要改造的替代是谁点
// 的头"，而 PRD R-36-5 的验收原文是「工单内须留改造记录」。
//
// 两处留痕各有一半，本用例盯**审计那一半**（事件 Note 那一半在 store 的
// TestIssueEventNoteRecordsAdaptedConfirm 里）。不新增列：留痕落在既有的
// 审计 payload 与事件 Note 上。
func TestIssueAuditRecordsAdaptedConfirm(t *testing.T) {
	s := newStockServerSuper(t, "mechops_field")
	s.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s.spares.parts[9] = &mechops.SparePart{ID: 9, PartCode: "SP-0009", Name: "通用电源", Unit: "个", Enabled: true}
	s.stock.addLevel(7, 3, 5)

	rec := s.post(t, "/v1/mechops/orders/1/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":1,`+
			`"substitute_for_part_id":9,"confirm_adapted":true,"note":"加装转接件"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1", len(s.audit.rows))
	}
	var payload struct {
		Lines []struct {
			PartID         uint64 `json:"spare_part_id"`
			ConfirmAdapted bool   `json:"confirm_adapted"`
		} `json:"lines"`
	}
	if err := json.Unmarshal([]byte(s.audit.rows[0].PayloadJSON), &payload); err != nil {
		t.Fatalf("payload 解不出来：%v（payload=%s）", err, s.audit.rows[0].PayloadJSON)
	}
	if len(payload.Lines) != 1 {
		t.Fatalf("payload.lines = %d 条, want 1", len(payload.Lines))
	}
	if !payload.Lines[0].ConfirmAdapted {
		t.Fatalf("审计 payload 丢了 confirm_adapted：%s（R-36-5「工单内须留改造记录」）",
			s.audit.rows[0].PayloadJSON)
	}

	// 反向：没确认的普通领用，审计里那一行必须是 false（不是"恒 true"的假留痕）。
	s2 := newStockServerSuper(t, "mechops_field")
	s2.orders.add(&mechops.WorkOrder{
		ID: 1, OrderNo: "WO-1", Status: mechops.OrderProcessing,
		SectionCode: "S01", Dom: "dom:1", AssigneeID: uint64PtrForTest(4242),
	})
	s2.stock.addLevel(7, 3, 5)
	if rec := s2.post(t, "/v1/mechops/orders/1/part-issues",
		`{"items":[{"spare_part_id":7,"location_id":3,"qty":1}]}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var plain struct {
		Lines []struct {
			ConfirmAdapted bool `json:"confirm_adapted"`
		} `json:"lines"`
	}
	_ = json.Unmarshal([]byte(s2.audit.rows[0].PayloadJSON), &plain)
	if len(plain.Lines) != 1 || plain.Lines[0].ConfirmAdapted {
		t.Fatalf("普通领用的 confirm_adapted 不该为 true：%s", s2.audit.rows[0].PayloadJSON)
	}
}
