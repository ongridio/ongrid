package mechops

// ---------------------------------------------------------------------------
// T-37 / FR-504 两级库存、看板、补货与流水的 14 个 handler
//
//	GET    /v1/mechops/stock-locations                      mechops:resources:list
//	POST   /v1/mechops/stock-locations                      mechops:stock:write
//	PATCH  /v1/mechops/stock-locations/{id}                 mechops:stock:write
//	GET    /v1/mechops/stock-levels                         mechops:resources:list
//	POST   /v1/mechops/stock-levels                         mechops:stock:write
//	PATCH  /v1/mechops/stock-levels/{id}                    mechops:stock:write
//	POST   /v1/mechops/stock-levels/{id}/empty-scans        mechops:stock:write
//	GET    /v1/mechops/replenishments                       mechops:resources:list
//	POST   /v1/mechops/replenishments                       mechops:stock:write
//	GET    /v1/mechops/replenishments/{id}                  mechops:resources:list
//	POST   /v1/mechops/replenishments/{id}/receipts         mechops:stock:write
//	GET    /v1/mechops/stock-movements                      mechops:resources:list
//	POST   /v1/mechops/stock-movements/{id}/replace-back    mechops:orders:write
//	POST   /v1/mechops/spare-parts/{id}/stock-recount       mechops:stock:write
//
// 三条路由层的规矩：
//
//  ① 读用 `resources:list`（A/O/S/V/F 五角色都有）、写用 `mechops:stock:write`
//     （A/S）。**唯一例外是 replace-back**：写它的人是现场把件换回去的那个技师，
//     他有 orders:write、刻意没有 stock:write —— 用 stock:write 会让"换回来了
//     但标记不了"，于是这张单永远关不掉（门禁的死锁）。
//  ② 所有 `{id}` 都在第二段之后，`/stock-levels` 与 `/stock-locations` 是两个
//     不同前缀段，chi 按整段字面匹配，不存在被通配段吃掉的问题。
//  ③ 每个写端点都留一条审计：库存是实物账，"谁动了柜子"必须答得出来（R-C-2）。
//     扫码空箱也记（动作 stock_level_write，kind=empty_scan）：它不动数量，
//     但它是"什么时候发现缺货"的唯一记录。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"strconv"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// ---------------------------------------------------------------------------
// 库位（R-37-1）
// ---------------------------------------------------------------------------

// listStockLocations  GET /v1/mechops/stock-locations?section_code=&type=&enabled=
//
// 响应 `{items,total}`，每项带 `parent_location_id`（由层级推导，不落库）。
// type 越界 → 400：拼错的 "stations" 若被当成"不过滤"，用户会以为那个中心
// 一个柜子都没有。
func (h *Handler) listStockLocations(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListStockLocations(r.Context(), sc, biz.StockLocationFilter{
		Page:        svc.Page(q.Get("page"), q.Get("page_size")),
		SectionCode: q.Get("section_code"),
		Type:        q.Get("type"),
		Enabled:     svc.Bool(q.Get("enabled")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// createStockLocation  POST /v1/mechops/stock-locations
//
// 请求 `{"location_code":"LOC-S01-C","location_type":"center","section_code":"S01",
// "name":"S01 中心库","site_id":null,"enabled":true}`
//
// 201；编码重复 → 409（带"去改既有那一个"的动作）；类型越界 → 400；
// 同点位已有在用的站级柜 → 409 `mechops.location_site_conflict`（R-37-1）。
func (h *Handler) createStockLocation(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.LocationInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateStockLocation(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStockLocationWrite, idString(out.ID), out.LocationCode,
		map[string]any{
			"verb": "create", "location_type": out.LocationType,
			"section_code": out.SectionCode, "enabled": out.Enabled,
		})
	writeJSON(w, http.StatusCreated, out)
}

// updateStockLocation  PATCH /v1/mechops/stock-locations/{id}
//
// 白名单 `location_code / location_type / section_code / name / site_id / enabled`。
// 停用库位（enabled=false）之后不可新领用（400），历史记录照常显示（R-37-1）。
func (h *Handler) updateStockLocation(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var patch biz.LocationPatch
	if err := decode(r, &patch); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateStockLocation(r.Context(), sc, id, patch)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStockLocationWrite, idString(id), out.LocationCode,
		map[string]any{
			"verb": "update", "location_type": out.LocationType,
			"section_code": out.SectionCode, "enabled": out.Enabled,
		})
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// 分地点水位（R-37-3）
// ---------------------------------------------------------------------------

// listStockLevels  GET /v1/mechops/stock-levels?part_id=&location_id=&section_code=&below_min=
//
// 每项带 `qty/min/max/kanban_state/low/discontinued`。`low` 与 `discontinued`
// 是**派生值**（前者由 min>0 && qty<min 算出，后者来自 discontinued_at），
// 不落库：同一个数字存两处必然有一天不一致，而不一致时没人知道该信哪个。
func (h *Handler) listStockLevels(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	partID, err := svc.UintPtr(q.Get("part_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	locationID, err := svc.UintPtr(q.Get("location_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var pid, lid uint64
	if partID != nil {
		pid = *partID
	}
	if locationID != nil {
		lid = *locationID
	}
	items, total, err := h.svc.Domain().ListStockLevels(r.Context(), sc, biz.StockLevelFilter{
		Page:        svc.Page(q.Get("page"), q.Get("page_size")),
		PartID:      pid,
		LocationID:  lid,
		SectionCode: q.Get("section_code"),
		BelowMin:    svc.Bool(q.Get("below_min")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// createStockLevel  POST /v1/mechops/stock-levels
//
// 请求 `{"part_id":7,"location_id":3,"min_qty":2,"max_qty":10,"kanban_state":"full"}`
//
// 400：`min<0` / `min>max` / kanban 越界 / 备件或库位不存在。409：(件, 库位)
// 已有水位（uk_ssl 兜底，带"去改那一条"的动作）。
func (h *Handler) createStockLevel(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.LevelInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpsertStockLevel(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStockLevelWrite, idString(out.ID), out.PartCode,
		map[string]any{
			"verb": "create", "part_id": out.PartID, "location_id": out.LocationID,
			"min_qty": out.MinQty, "max_qty": out.MaxQty, "kanban_state": out.KanbanState,
		})
	writeJSON(w, http.StatusCreated, out)
}

// updateStockLevel  PATCH /v1/mechops/stock-levels/{id}
//
// 白名单 `min_qty / max_qty / reorder_point / kanban_state`。
// **`qty` 出现 → 400**（R-37-9：任何接口都不能直接写数量），文案指向三条
// 合法路径（领用 / 补货 / 盘点）。
func (h *Handler) updateStockLevel(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var patch biz.LevelPatch
	if err := decode(r, &patch); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateStockLevel(r.Context(), sc, id, patch)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStockLevelWrite, idString(id), out.PartCode,
		map[string]any{
			"verb": "update", "part_id": out.PartID, "location_id": out.LocationID,
			"min_qty": out.MinQty, "max_qty": out.MaxQty, "kanban_state": out.KanbanState,
		})
	writeJSON(w, http.StatusOK, out)
}

// scanEmptyLevel  POST /v1/mechops/stock-levels/{id}/empty-scans
//
// 扫码空箱（R-37-7）：**200 + 补货单**，不动任何库存数字。
//
//	首次扫码 → 201？不，统一 200：响应里的 `existing` 才是"新建了 / 命中了
//	既有"的判据。用 201 区分会让"重复扫码"变成一次 200，而前端要按两个
//	分支渲染 —— 幂等接口的两种结果用同一个状态码 + 一个布尔位更不容易写错。
func (h *Handler) scanEmptyLevel(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ScanEmpty(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStockLevelWrite, idString(id), out.ReplCode,
		map[string]any{
			"verb": "empty_scan", "replenishment_id": out.ID, "existing": out.Existing,
			"part_id": out.PartID, "to_location_id": out.ToLocationID,
			"from_location_id": out.FromLocationID, "requested_qty": out.RequestedQty,
		})
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// 补货（R-37-7 / R-37-8）
// ---------------------------------------------------------------------------

// listReplenishments  GET /v1/mechops/replenishments?state=&part_id=&to_location_id=
//
// `state=open` 就是**补货建议列表**：它会排除停用/停产的件（D-3 口径），
// 而不带 state 的历史查询照常返回它们 —— 已有的补货记录仍然是真实的履约事实。
// 每项带 `requested_qty / received_qty` 与派生字段 `progress`（"已到 N/M"）。
func (h *Handler) listReplenishments(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	partID, err := svc.UintPtr(q.Get("part_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	toID, err := svc.UintPtr(q.Get("to_location_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var pid, lid uint64
	if partID != nil {
		pid = *partID
	}
	if toID != nil {
		lid = *toID
	}
	items, total, err := h.svc.Domain().ListReplenishments(r.Context(), sc, biz.ReplenishmentFilter{
		Page:         svc.Page(q.Get("page"), q.Get("page_size")),
		State:        q.Get("state"),
		PartID:       pid,
		ToLocationID: lid,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// getReplenishment  GET /v1/mechops/replenishments/{id}
func (h *Handler) getReplenishment(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetReplenishment(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// createReplenishment  POST /v1/mechops/replenishments
//
// 人工调拨/入库登记（R-37-8）：`{part_id,to_location_id,qty,from_location_id?,note?}`。
// 一次成交（state=fulfilled），出库侧扣减与入库侧增加在同一事务里，任一侧不足
// 整单失败（409 `mechops.stock_shortage` + 短缺明细）。
//
// 400 `mechops.replenish_direction`：方向非法（跨级 / 逆向 / 去向是集团库）。
// 409 `mechops.stock_cross_section`：跨中心横向调拨（Q-3）。
func (h *Handler) createReplenishment(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.TransferInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateReplenishment(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStockReplenish, idString(out.ID), out.ReplCode,
		map[string]any{
			"verb": "transfer", "part_id": out.PartID,
			"from_location_id": out.FromLocationID, "to_location_id": out.ToLocationID,
			"requested_qty": out.RequestedQty, "received_qty": out.ReceivedQty,
			"state": out.State,
		})
	writeJSON(w, http.StatusCreated, out)
}

// receiveReplenishment  POST /v1/mechops/replenishments/{id}/receipts
//
// 到货登记：`{qty,note?}`。部分入库 → 需求保留 + `progress` 显示"已到 N/M"；
// 达到需求量 → 同事务置 fulfilled + open_key=NULL + fulfilled_at（R-37-8）。
// 已关闭的单 → 409 `mechops.replenishment_closed`。
func (h *Handler) receiveReplenishment(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.ReceiveInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ReceiveReplenishment(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStockReplenish, idString(id), out.ReplCode,
		map[string]any{
			"verb": "receipt", "part_id": out.PartID, "qty": in.Qty,
			"requested_qty": out.RequestedQty, "received_qty": out.ReceivedQty,
			"state": out.State,
		})
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// 流水与待换回（R-37-10 / R-36-4）
// ---------------------------------------------------------------------------

// listStockMovements  GET /v1/mechops/stock-movements?part_id=&location_id=&movement_type=&source_no=&unreplaced=&from=&to=
//
// 每条带 `source_no`（工单号 / 补货单号 / 盘点单号）与 `unreplaced`
// （派生：due 非空且 replaced_back_at 为空）。`unreplaced=true` 就是 R-36-4
// 的"待换回清单"。
func (h *Handler) listStockMovements(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	partID, err := svc.UintPtr(q.Get("part_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	locationID, err := svc.UintPtr(q.Get("location_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	from, err := svc.Time(q.Get("from"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	to, err := svc.Time(q.Get("to"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var pid, lid uint64
	if partID != nil {
		pid = *partID
	}
	if locationID != nil {
		lid = *locationID
	}
	items, total, err := h.svc.Domain().ListStockMovements(r.Context(), sc, biz.MovementFilter{
		Page:         svc.Page(q.Get("page"), q.Get("page_size")),
		PartID:       pid,
		LocationID:   lid,
		MovementType: q.Get("movement_type"),
		SourceNo:     q.Get("source_no"),
		Unreplaced:   svc.Bool(q.Get("unreplaced")),
		From:         from,
		To:           to,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// markReplacedBack  POST /v1/mechops/stock-movements/{id}/replace-back
//
// 请求 `{"replaced_back_at":"2026-01-05T10:00:00Z","note":"已换回原型号"}`。
//
// 这是 R-36-4 那条关单门禁的**唯一出口**。设计没列这条路由，但"未换回不允许
// 关单"这条 P0 规则如果没有写入口，就是把工单永久锁死 —— 比不做门禁更糟。
//
// 权限 `orders:write`（不是 stock:write）：换回件的人是现场技师，他有
// orders:write、刻意没有 stock:write。
// 幂等：已换回再调一次 → 200 + 现状（不报 409）。
func (h *Handler) markReplacedBack(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.ReplacementInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().MarkReplacedBack(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 动作用**独立键** `mechops_part_replace_back`：领出去与还回来是两个动词，
	// 塞进 `mechops_part_issue` 会让"这张单领了几次、换回了几次"只能靠 payload
	// 反推（auditctx 顶部"动词+资源"的约定正好支持新动词）。
	//
	// `resource_id` 仍用**工单 id**（与领用审计同一命名空间），流水 id 进
	// payload：两个目标不冲突 —— 按工单查"这张单的备件动作"一次查全（两条审计
	// 同锚点），按动作查"换回了几次"也成立。非工单来源的流水（理论上不会有
	// 换回）退回流水 id，不让 resource_id 变成空串。
	resourceID := idString(out.SourceID)
	if out.SourceType != mechops.MovementSourceWorkOrder || out.SourceID == 0 {
		resourceID = idString(id)
	}
	auditSuccess(r, auditmodel.ActionMechopsPartReplaceBack, resourceID, out.PartCode,
		map[string]any{
			"verb": "replace_back", "movement_id": id, "part_id": out.PartID,
			"source_no":           out.SourceNo,
			"replace_back_due_at": formatTimePtr(out.ReplaceBackDueAt),
			"replaced_back_at":    formatTimePtr(out.ReplacedBackAt),
			"note":                in.Note,
		})
	writeJSON(w, http.StatusOK, out)
}

// recountPartStock  POST /v1/mechops/spare-parts/{id}/stock-recount
//
// 按明细重算汇总（R-37-11）：返回 `{before,after,changed}`。变化时留一条审计
// （这是"汇总数为什么变了"的唯一答案）；无变化 → changed=false 且**不记审计**
// （否则每次巡检式重算都把审计刷满）。
func (h *Handler) recountPartStock(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().RecountSparePartStock(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if out.Changed {
		auditSuccess(r, auditmodel.ActionMechopsStockRecount, idString(id), "",
			map[string]any{"part_id": id, "before": out.Before, "after": out.After})
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// idString 把 id 渲染成审计列的字符串形式（与既有 handler 的写法一致）。
func idString(id uint64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

// formatTimePtr 把可空时间渲染成审计 payload 里的字符串（nil → ""）。
func formatTimePtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}
