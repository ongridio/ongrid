package mechops

// ---------------------------------------------------------------------------
// T-36 / FR-503 备件主数据、故障绑定与替代的 14 个 handler
//
//	GET    /v1/mechops/spare-parts                             mechops:resources:list
//	POST   /v1/mechops/spare-parts                             mechops:stock:write
//	GET    /v1/mechops/spare-parts/{id}                        mechops:resources:list
//	PATCH  /v1/mechops/spare-parts/{id}                        mechops:stock:write
//	POST   /v1/mechops/spare-parts/{id}/discontinue            mechops:stock:write
//	GET    /v1/mechops/spare-parts/{id}/bindings               mechops:resources:list
//	POST   /v1/mechops/spare-parts/{id}/bindings               mechops:stock:write
//	DELETE /v1/mechops/spare-parts/{id}/bindings/{bid}         mechops:stock:write
//	GET    /v1/mechops/fault-bindings                          mechops:resources:list
//	GET    /v1/mechops/spare-parts/{id}/substitutes            mechops:resources:list
//	POST   /v1/mechops/spare-parts/{id}/substitutes            mechops:stock:write
//	PATCH  /v1/mechops/spare-parts/{id}/substitutes/{sid}      mechops:stock:write
//	DELETE /v1/mechops/spare-parts/{id}/substitutes/{sid}      mechops:stock:write
//	GET    /v1/mechops/spare-parts/{id}/alternatives           mechops:resources:list
//
// 为什么单独一个文件而不并进 handler_spare.go：那个文件是 T-55 的**取数**
// 两个端点（报表 + 仅登记领用），与主数据维护没有共享逻辑。混在一起会让
// "T-55 的读路径一行不改"这条约束在文件层面也看不出来。
//
// 三条路由层的规矩（每条都有对应的 400/404 用例）：
//
//  ① 全部写成 `{id}`/`{bid}` **两段以上**的路径，与同级的前缀段
//     （`/stock-locations`、`/replenishments` 等）互不吃掉（chi 按整段字面匹配）。
//     唯一需要留意的是 `/fault-bindings`：它是**顶层段**而不是
//     `/spare-parts/fault-bindings`，因为工单详情手里只有故障码、没有备件 id。
//     （原文此处拿 `/spare-forecasts` 当"另一个前缀段"的旁证 —— 那个端点已按
//     PRD-001 §2.3.3 下线，注释改为指向仍存在的同级段。）
//  ② 读用 `resources:list`（A/O/S/V/F 五角色都有），写用新键
//     `mechops:stock:write`（A/S，见 permissions_uc.go 的说明）。
//  ③ 每个写端点都留一条审计：这些动作改的是"现场拿什么件"的依据，事后要能
//     回答"这条用量是谁改的"。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"net/http"
	"strconv"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// listSpareParts  GET /v1/mechops/spare-parts?q=&discontinued=&enabled=&page=&page_size=
//
// 响应 {items,total}。每项带 `stock`（实时 SUM）、`stock_cached`（列值）、
// `stock_mismatch`（差）、`low_stock_locations`（低于下限的库位数）。
//
// 三个库存数字同屏给出是有意的：汇总漂移是"明细与汇总两套事实"这件事的观测点，
// 而只给一个数时没人能判断它是不是最新。
func (h *Handler) listSpareParts(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListSpareParts(r.Context(), sc, biz.SparePartFilter{
		Page:         svc.Page(q.Get("page"), q.Get("page_size")),
		Q:            q.Get("q"),
		Discontinued: svc.Bool(q.Get("discontinued")),
		Enabled:      svc.Bool(q.Get("enabled")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// getSparePart  GET /v1/mechops/spare-parts/{id}
func (h *Handler) getSparePart(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().GetSparePart(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// createSparePart  POST /v1/mechops/spare-parts
//
// 请求：`{"part_code":"SP-0007","name":"摄像机电源","unit":"个",
// "vendor":"海康","model":"DS-2FA1202","enabled":true}`
//
// 201 而不是 200：这是新建。**编码重复 → 409 `mechops.part_code_conflict`**，
// details 里带占用者的名称与状态（R-36-1 原文"不能只说重复"）以及两个可执行
// 动作。编码曾被软删时同编码可以重建（唯一索引末列是 delete_marker）。
func (h *Handler) createSparePart(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.SparePartInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateSparePart(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSparePartCreate,
		strconv.FormatUint(out.ID, 10), out.PartCode,
		map[string]any{
			"part_code": out.PartCode, "name": out.Name, "unit": out.Unit,
			"vendor": out.Vendor, "model": out.Model, "enabled": out.Enabled,
		})
	writeJSON(w, http.StatusCreated, out)
}

// updateSparePart  PATCH /v1/mechops/spare-parts/{id}
//
// 白名单 `part_code / name / unit / vendor / model / enabled`（指针语义：缺键 =
// 不动）。两条显式 400 而不是静默忽略：
//
//	stock            汇总列只读（R-37-9），只能按明细重算
//	discontinued_at  停产要先看影响面（R-36-6），走 /discontinue
//
// 两个都出现时**都要报错**，因为静默忽略会让调用方以为自己改成功了 —— 而那
// 两个字段恰恰是"不能靠 PATCH 改"的那两个。
func (h *Handler) updateSparePart(w http.ResponseWriter, r *http.Request) {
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
	var patch biz.SparePartPatch
	if err := decode(r, &patch); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateSparePart(r.Context(), sc, id, patch)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSparePartUpdate,
		strconv.FormatUint(id, 10), out.PartCode,
		map[string]any{
			"changed": sparePatchKeys(patch), "part_code": out.PartCode,
			"enabled": out.Enabled, "discontinued": out.Discontinued,
		})
	writeJSON(w, http.StatusOK, out)
}

// sparePatchKeys 列出本次实际带上的键（顺序固定，便于比对审计行）。
func sparePatchKeys(p biz.SparePartPatch) []string {
	keys := make([]string, 0, 6)
	if p.PartCode != nil {
		keys = append(keys, "part_code")
	}
	if p.Name != nil {
		keys = append(keys, "name")
	}
	if p.Unit != nil {
		keys = append(keys, "unit")
	}
	if p.Vendor != nil {
		keys = append(keys, "vendor")
	}
	if p.Model != nil {
		keys = append(keys, "model")
	}
	if p.Enabled != nil {
		keys = append(keys, "enabled")
	}
	return keys
}

// discontinueSparePart  POST /v1/mechops/spare-parts/{id}/discontinue
//
// 请求 `{"confirm":false,"due_note":"厂家停产"}`：
//
//	confirm=false（缺省）→ **只算影响面不写**，返回 applied=false + 一条
//	                      confirm 动作（R-36-6 的预览）
//	confirm=true         → 写 discontinued_at，返回 applied=true
//	已停产               → 200 幂等（already_discontinued=true，日期不变）
//
// `due_note` 只进审计 payload（表里没有 note 列，设计只允许加 enabled），
// 响应里的 `note_field="audit"` 就是这句说明 —— 不让人以为它被丢掉了。
func (h *Handler) discontinueSparePart(w http.ResponseWriter, r *http.Request) {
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
	var in biz.DiscontinueInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().DiscontinueSparePart(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 预览（applied=false）不记审计：它没有改变任何状态，而审计日志是"谁改了什么"
	// 的台账 —— 把每次预览都记进去会让真正的停产动作淹没在噪声里。
	//
	// 动作用 `mechops_spare_part_update` 而不是新开一个 `..._discontinue`：
	// 本仓审计动作的既定约定是"动词 + 资源，子品类进 payload"（见 auditctx/
	// event.go 顶部关于 enable/disable 折叠成 update 的裁定）。停产就是
	// 「discontinued_at 这一列被置上了」，payload 里的 `discontinued: true`
	// 已经把它说清楚，动作下拉框不必多一个只能选一次的项。
	if out.Applied {
		auditSuccess(r, auditmodel.ActionMechopsSparePartUpdate,
			strconv.FormatUint(id, 10), out.PartCode,
			map[string]any{
				"discontinued": true, "part_code": out.PartCode, "stock_total": out.StockTotal,
				"bindings": out.Bindings, "open_orders": out.OpenOrders,
				"open_orders_truncated": out.OpenOrdersTruncated,
				"due_note":              in.DueNote,
			})
	}
	writeJSON(w, http.StatusOK, out)
}

// listSpareBindings  GET /v1/mechops/spare-parts/{id}/bindings
func (h *Handler) listSpareBindings(w http.ResponseWriter, r *http.Request) {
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
	items, err := h.svc.Domain().ListBindings(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, int64(len(items)))
}

// createSpareBinding  POST /v1/mechops/spare-parts/{id}/bindings
//
// 请求：`{"resource_type":"camera","subtype":"dome","fault_code":"camera_offline",
// "qty_per_repair":1,"note":"含支架"}`
//
// 400 的四种（文案都指明是哪一处目录）：用量 ≤0 或 >999 / 类型不在
// mechops_resource_types / 子类型不在该类型的 subtype_defs_json / 故障码不在
// 规则模板 code 里。409：同一四元组已登记。
func (h *Handler) createSpareBinding(w http.ResponseWriter, r *http.Request) {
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
	var in biz.BindingInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateFaultBinding(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSpareRelation,
		strconv.FormatUint(out.ID, 10), out.FaultCode,
		map[string]any{
			"kind": "fault_binding", "verb": "create", "spare_part_id": id,
			"resource_type": out.ResourceType, "subtype": out.Subtype,
			"fault_code": out.FaultCode, "qty_per_repair": out.QtyPerRepair,
		})
	writeJSON(w, http.StatusCreated, out)
}

// deleteSpareBinding  DELETE /v1/mechops/spare-parts/{id}/bindings/{bid}
//
// 归属校验在存储层的一条 UPDATE 里（WHERE 带 spare_part_id）：binding 不属于
// 这个备件时回 404，与"binding 不存在"同一个码 —— 对调用方来说它们是同一件事
// （这条路径下没有可删的东西）。
func (h *Handler) deleteSpareBinding(w http.ResponseWriter, r *http.Request) {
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
	bindingID, err := pathID(r, "bid")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().DeleteFaultBinding(r.Context(), sc, id, bindingID); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSpareRelation,
		strconv.FormatUint(bindingID, 10), "",
		map[string]any{"kind": "fault_binding", "verb": "delete", "spare_part_id": id})
	writeOK(w)
}

// listFaultBindings  GET /v1/mechops/fault-bindings?resource_type=&subtype=&fault_code=
//
// 工单详情的推荐清单：`resource_type` 与 `fault_code` 必填（缺参 → 400）。
// 每行带 `qty_per_repair`，前端据此预填数量（R-36-2 原文"用量按绑定值预填，
// 用户可改"）。**停用/停产的备件不在这里出现**（R-36-1）。
func (h *Handler) listFaultBindings(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	items, err := h.svc.Domain().ListBindingsByFault(r.Context(), sc, biz.FaultQuery{
		ResourceType: q.Get("resource_type"),
		Subtype:      q.Get("subtype"),
		FaultCode:    q.Get("fault_code"),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, int64(len(items)))
}

// listSpareSubstitutes  GET /v1/mechops/spare-parts/{id}/substitutes?direction=
//
// direction 缺省 out（"这件备件能由谁顶"）；in 是维护视角（"这件备件能顶哪些
// 件"，走 idx_sub_alt）。闭集外取值 → 400：拼错的 "incoming" 若被当成 out，
// 答案正好是反的，而两边的行看起来都"对"。
func (h *Handler) listSpareSubstitutes(w http.ResponseWriter, r *http.Request) {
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
	items, err := h.svc.Domain().ListSubstitutes(r.Context(), sc, id, r.URL.Query().Get("direction"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, int64(len(items)))
}

// createSpareSubstitute  POST /v1/mechops/spare-parts/{id}/substitutes
//
// 请求：`{"alt_part_id":9,"compatibility":"adapted","remark":"需加装 12V 转接件"}`
//
// **有向**：登记 A→B 不会产生 B→A（R-36-3）。400：自替代 / 备注为空 / 级别
// 越界 / 替代件不存在。409：同向重复（不静默覆盖，改走 PATCH）。
func (h *Handler) createSpareSubstitute(w http.ResponseWriter, r *http.Request) {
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
	var in biz.SubstituteInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateSubstitute(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSpareRelation,
		strconv.FormatUint(out.ID, 10), "",
		map[string]any{
			"kind": "substitute", "verb": "create", "part_id": out.PartID,
			"alt_part_id": out.AltPartID, "compatibility": out.Compatibility,
		})
	writeJSON(w, http.StatusCreated, out)
}

// updateSpareSubstitute  PATCH /v1/mechops/spare-parts/{id}/substitutes/{sid}
//
// 只能改 `compatibility` / `remark`。带 `part_id` / `alt_part_id` → 400：
// 改方向等于换一条记录（历史上"谁因为什么登记了这条替代"会被跟着改写）。
func (h *Handler) updateSpareSubstitute(w http.ResponseWriter, r *http.Request) {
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
	subID, err := pathID(r, "sid")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var patch biz.SubstitutePatch
	if err := decode(r, &patch); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateSubstitute(r.Context(), sc, id, subID, patch)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSpareRelation,
		strconv.FormatUint(subID, 10), "",
		map[string]any{
			"kind": "substitute", "verb": "update", "part_id": id,
			"alt_part_id": out.AltPartID, "compatibility": out.Compatibility,
		})
	writeJSON(w, http.StatusOK, out)
}

// deleteSpareSubstitute  DELETE /v1/mechops/spare-parts/{id}/substitutes/{sid}
func (h *Handler) deleteSpareSubstitute(w http.ResponseWriter, r *http.Request) {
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
	subID, err := pathID(r, "sid")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().DeleteSubstitute(r.Context(), sc, id, subID); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSpareRelation,
		strconv.FormatUint(subID, 10), "",
		map[string]any{"kind": "substitute", "verb": "delete", "part_id": id})
	writeOK(w)
}

// spareAlternatives  GET /v1/mechops/spare-parts/{id}/alternatives?location_id=&qty=
//
// 响应 `{part_id,part_code,location_id,need_qty,qty_at_location,sufficient,
// groups:{full[],adapted[],emergency[]},message,notes}`。
//
// 两条必须成立的行为（R-36-5）：
//
//	目标件在该库位够 → `sufficient=true` + 三个分组为空数组（不推荐替代）
//	没有替代         → 三个分组**都是空数组** + `message:"无可用替代…"`
//
// `message` 永远非空：空白会让前端把"确实没方案"渲染成"还没加载完"。
func (h *Handler) spareAlternatives(w http.ResponseWriter, r *http.Request) {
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
	q := r.URL.Query()
	locationID, err := svc.UintPtr(q.Get("location_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var locID uint64
	if locationID != nil {
		locID = *locationID
	}
	var needQty int
	if raw := q.Get("qty"); raw != "" {
		needQty, err = strconv.Atoi(raw)
		if err != nil {
			writeErr(w, r, fmt.Errorf("%w: qty 必须是整数（当前 %q）", errs.ErrInvalid, raw))
			return
		}
	}
	out, err := h.svc.Domain().ListAlternatives(r.Context(), sc, id, locID, needQty)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
