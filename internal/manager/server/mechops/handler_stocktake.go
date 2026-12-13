package mechops

// ---------------------------------------------------------------------------
// T-38 / FR-505 盘点与账面变动 409 的 12 个 handler
//
//	GET    /v1/mechops/stocktakes                              mechops:resources:list
//	GET    /v1/mechops/stocktakes/preview                      mechops:resources:list
//	POST   /v1/mechops/stocktakes                              mechops:stock:write
//	GET    /v1/mechops/stocktakes/summary                      mechops:resources:list
//	GET    /v1/mechops/stocktakes/{id}                         mechops:resources:list
//	DELETE /v1/mechops/stocktakes/{id}                         mechops:stock:write
//	GET    /v1/mechops/stocktakes/{id}/items                   mechops:resources:list
//	PATCH  /v1/mechops/stocktakes/{id}/items                   mechops:stock:write
//	POST   /v1/mechops/stocktakes/{id}/items                   mechops:stock:write
//	POST   /v1/mechops/stocktakes/{id}/items/{itemId}/exclude   mechops:stock:write
//	POST   /v1/mechops/stocktakes/{id}/submit                  mechops:stock:write
//	POST   /v1/mechops/stocktakes/{id}/reopen                  mechops:stock:write
//
// 三条路由层的规矩：
//
//  ① **静态段必须先注册**：`/stocktakes/preview` 与 `/stocktakes/summary` 都是
//     2 段静态路径，必须排在 `/stocktakes/{id}` 之前，否则 `{id}` 会把
//     "preview" 当成一个 id 吃掉（与 `/orders/cost-summary` 同一规矩）。
//  ② 读用 `resources:list`、写用 `stock:write`（与前两个切片同一对键）。
//  ③ 每个写端点留一条审计。**提交那条尤其重要**：它是唯一改库存的盘点动作，
//     而且 payload 要同时带 `created_by` 与 `submitted_by`（R-38-10 要求
//     "提交人 ≠ 建单人时两者都要留痕"）。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// listStocktakes  GET /v1/mechops/stocktakes?section_code=&state=&from=&to=&page=
//
// 每项带 `counted_count / unentered_count / excluded_count`（列表页要显示
// "还有 12 行没盘"，而这三个数是现算的子查询，不是缓存列）。
func (h *Handler) listStocktakes(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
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
	items, total, err := h.svc.Domain().ListStocktakes(r.Context(), sc, biz.StocktakeQueryInput{
		Page:        svc.Page(q.Get("page"), q.Get("page_size")),
		SectionCode: q.Get("section_code"),
		State:       q.Get("state"),
		From:        from,
		To:          to,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// previewStocktake  GET /v1/mechops/stocktakes/preview?location_ids=1,2&part_ids=7&all=false
//
// 响应 `{estimated_rows,requires_double_confirm,all_confirm_threshold,scope_all}`。
// **先给行数再建单**（设计 R-6）：500 个柜的全库盘点会生成数万行，误点一次能让
// 库卡住半天。
func (h *Handler) previewStocktake(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	in, err := parseStocktakeScope(q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().PreviewStocktake(r.Context(), sc, in, q.Get("section_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// parseStocktakeScope 解析 `location_ids=1,2&part_ids=7&all=true`。
//
// 用逗号分隔而不是重复参数（`?location_ids=1&location_ids=2`）：前者是
// `/orders?status=` 一类查询在既有前端里的既有写法，且更容易在日志里读。
func parseStocktakeScope(q map[string][]string) (biz.StocktakeScopeInput, error) {
	var in biz.StocktakeScopeInput
	get := func(key string) string {
		if v, ok := q[key]; ok && len(v) > 0 {
			return v[0]
		}
		return ""
	}
	locationIDs, err := parseIDList(get("location_ids"))
	if err != nil {
		return in, fmt.Errorf("%w: location_ids 必须是逗号分隔的整数列表（当前 %q）", errs.ErrInvalid, get("location_ids"))
	}
	partIDs, err := parseIDList(get("part_ids"))
	if err != nil {
		return in, fmt.Errorf("%w: part_ids 必须是逗号分隔的整数列表（当前 %q）", errs.ErrInvalid, get("part_ids"))
	}
	in.LocationIDs = locationIDs
	in.PartIDs = partIDs
	in.All = get("all") == "true" || get("all") == "1"
	return in, nil
}

// parseIDList 把 "1,2,3" 解析成 []uint64（空串 → nil）。
func parseIDList(raw string) ([]uint64, error) {
	if raw == "" {
		return nil, nil
	}
	parts := make([]uint64, 0, 8)
	for _, tok := range splitComma(raw) {
		if tok == "" {
			continue
		}
		v, err := strconv.ParseUint(tok, 10, 64)
		if err != nil {
			return nil, err
		}
		parts = append(parts, v)
	}
	return parts, nil
}

// splitComma 切逗号并去掉空白（每段都 TrimSpace：URL 里常带空格）。
func splitComma(raw string) []string {
	out := make([]string, 0, 8)
	cur := make([]rune, 0, len(raw))
	flush := func() {
		out = append(out, string(cur))
		cur = cur[:0]
	}
	for _, r := range raw {
		if r == ',' {
			flush()
			continue
		}
		if r == ' ' || r == '\t' {
			continue
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

// createStocktake  POST /v1/mechops/stocktakes
//
// 请求 `{"scope":{"location_ids":[1],"part_ids":[],"all":false},"section_code":"S01",
// "confirm_all":false}` → 201 单据（含 `line_count`）。
//
// 400：范围全空 / 范围内 0 行 / 全库超阈值但未 confirm_all。
func (h *Handler) createStocktake(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.CreateStocktakeInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateStocktake(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStocktakeCreate, idString(out.ID), out.TakeCode,
		map[string]any{
			"verb": "create", "line_count": out.LineCount,
			"scope_all": out.ScopeAll, "section_code": out.SectionCode,
			"created_by": out.CreatedBy,
		})
	writeJSON(w, http.StatusCreated, out)
}

// getStocktake  GET /v1/mechops/stocktakes/{id}
//
// 详情带 `rate`（相符率，1 位小数）与 `rate_denominator_note`（分母口径的
// 页面写死文案 —— 这个数字是考核指标，口径必须跟数据一起返回）。
func (h *Handler) getStocktake(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().GetStocktake(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// deleteStocktake  DELETE /v1/mechops/stocktakes/{id}
//
// 409 的动作②（放弃本单）。只能删 draft：已提交不可删（R-38-10），
// 已被重开单取代的也不可删（它是那一版账面的证据）。
func (h *Handler) deleteStocktake(w http.ResponseWriter, r *http.Request) {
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
	if err := h.svc.Domain().DeleteStocktake(r.Context(), sc, id); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStocktakeCreate, idString(id), "",
		map[string]any{"verb": "abandon"})
	writeOK(w)
}

// listStocktakeItems  GET /v1/mechops/stocktakes/{id}/items?state=&page=&page_size=
//
// 每行带 `book_qty` / `actual_qty`（null = 没盘）/ `state`（三值）/ `diff_qty` /
// `direction`，以及备件与库位的**fail-closed** 三态（`part_enabled` /
// `part_discontinued` / `part_deleted`）。
func (h *Handler) listStocktakeItems(w http.ResponseWriter, r *http.Request) {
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
	items, total, err := h.svc.Domain().ListStocktakeItems(r.Context(), sc, id,
		q.Get("state"), svc.Page(q.Get("page"), q.Get("page_size")))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// patchStocktakeItems  PATCH /v1/mechops/stocktakes/{id}/items
//
// 请求 `{"items":[{"item_id":11,"actual_qty":3,"diff_reason":"issue_unlogged","note":""}]}`
// → 200 单据详情（含刷新后的统计与相符率）。
//
// 这是**草稿保存**，库存变动 0 条（R-38-7）。400 的三种：实盘为负 / 有差异未填
// 原因（`mechops.stocktake_reason_required`）/ 原因与方向不符
// （`mechops.stocktake_reason_direction` + details `{reason,allowed,actual}`）。
// 409：单据已提交或被重开单取代。
func (h *Handler) patchStocktakeItems(w http.ResponseWriter, r *http.Request) {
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
	var in biz.PatchStocktakeItemsInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().PatchStocktakeItems(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStocktakeCreate, idString(id), out.TakeCode,
		map[string]any{
			"verb": "patch", "patch_count": len(in.Items),
			"counted_count": out.CountedCount, "unentered_count": out.UnenteredCount,
		})
	writeJSON(w, http.StatusOK, out)
}

// createStocktakeItem  POST /v1/mechops/stocktakes/{id}/items
//
// 盘盈行（R-38-3）：`{part_id,location_id,actual_qty,note}`，`book_qty` 取当下
// 真实账面（通常 0）。这是历史账实不符与"退料无门"的**唯一纠正入口**。
// 409：该 (件, 库位) 在本单里已有一行（同一处只能盘一次）。
func (h *Handler) createStocktakeItem(w http.ResponseWriter, r *http.Request) {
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
	var in biz.CreateStocktakeItemInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateStocktakeItem(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 归因随审计一起留痕（ISSUE-T38-04）：盘盈行凭空给账面加量，事后追这一行
	// "凭什么加"的唯一入口就是这里。note 与 diff_reason 至少要有一个非空
	// （biz 已拦），两个都记下来才看得出用户当时是"写了一句"还是"选了一类"。
	//
	// diff_reason 保留 null 与 "" 的区别：nil → 审计里是 null（没传这个字段），
	// 传了空串 → ""。两者业务等价，但审计存的是**原始形状** —— 把它摊平之后，
	// 将来"原因改成必填"时历史数据里就再也分不出"当时允许为空"与"当时漏填"。
	var reason any
	if in.DiffReason != nil {
		reason = strings.TrimSpace(strings.ToLower(*in.DiffReason))
	}
	auditSuccess(r, auditmodel.ActionMechopsStocktakeCreate, idString(id), out.TakeCode,
		map[string]any{
			"verb": "surplus", "part_id": in.PartID, "location_id": in.LocationID,
			"actual_qty": in.ActualQty, "line_count": out.LineCount,
			"diff_reason": reason, "note": strings.TrimSpace(in.Note),
		})
	writeJSON(w, http.StatusCreated, out)
}

// excludeStocktakeItem  POST /v1/mechops/stocktakes/{id}/items/{itemId}/exclude
//
// 标记"未盘并排除"（R-38-4）：它不计入相符率分母，也不改库存。
// 这是 400 unentered 的唯一出口 —— 没有它，用户只能把没盘的行填 0 蒙过去。
func (h *Handler) excludeStocktakeItem(w http.ResponseWriter, r *http.Request) {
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
	itemID, err := pathID(r, "itemId")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ExcludeStocktakeItem(r.Context(), sc, id, itemID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStocktakeCreate, idString(id), out.TakeCode,
		map[string]any{
			"verb": "exclude", "item_id": itemID,
			"excluded_count": out.ExcludedCount, "unentered_count": out.UnenteredCount,
		})
	writeJSON(w, http.StatusOK, out)
}

// submitStocktake  POST /v1/mechops/stocktakes/{id}/submit
//
// **唯一会改库存的盘点端点**（R-38-7）。三条拒绝语义：
//
//	400 mechops.stocktake_unentered     还有未盘行（details 带行数与清单）
//	409 mechops.stocktake_book_changed  账面已变动（整单拒绝 + reopen/abandon）
//	409 mechops.conflict                已提交 / 被取代 / 并发提交
//
// 成功时审计 payload 同时带 `created_by` 与 `submitted_by`（R-38-10）。
func (h *Handler) submitStocktake(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().SubmitStocktake(r.Context(), sc, id)
	if err != nil {
		// 失败也要留痕（审计在事务外）：409 的 details 只活在响应里，而
		// "这张单在什么时候提交失败过、为什么"正是事后复盘的第一问。
		h.auditStocktakeFailure(r, id, err)
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStocktakeSubmit, idString(id), out.TakeCode,
		map[string]any{
			"verb": "submit", "line_count": out.LineCount,
			"counted_count": out.CountedCount, "excluded_count": out.ExcludedCount,
			"diff_lines": out.DiffLines, "rate": out.Rate,
			"created_by": out.CreatedBy, "submitted_by": out.SubmittedBy,
		})
	writeJSON(w, http.StatusOK, out)
}

// auditStocktakeFailure 记一条"盘点提交失败"。
//
// 动作用 create 那一族而不是 submit：这次提交**没有成功**，把它记成 submit
// 会让"这个月提交了几张单"的筛选多出失败的那些。
func (h *Handler) auditStocktakeFailure(r *http.Request, id uint64, err error) {
	auditFailure(r, auditmodel.ActionMechopsStocktakeCreate, idString(id), err,
		map[string]any{"verb": "submit", "ok": false})
}

// reopenStocktake  POST /v1/mechops/stocktakes/{id}/reopen
//
// 409 的动作①：按当前账面重开一张新单并**保留已录实盘数**（R-38-6）。
// 原单标记 superseded_by、不变更库存。
func (h *Handler) reopenStocktake(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().ReopenStocktake(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStocktakeCreate, idString(out.ID), out.TakeCode,
		map[string]any{
			"verb": "reopen", "source_stocktake_id": id,
			"line_count": out.LineCount, "counted_count": out.CountedCount,
		})
	// 201：这确实是一次**创建**（新单）。用 200 会让前端以为还是原来那张单。
	writeJSON(w, http.StatusCreated, out)
}

// stocktakeSummary  GET /v1/mechops/stocktakes/summary?section_code=&from=&to=&reason=
//
// 差异台账（R-38-9）：每张已提交单一行，带盘盈/盘亏行数与**同源**的相符率
// （与详情页同一个纯函数，永远不会是两个算法）。
func (h *Handler) stocktakeSummary(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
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
	rows, err := h.svc.Domain().StocktakeSummary(r.Context(), sc, biz.StocktakeSummaryInput{
		SectionCode: q.Get("section_code"), Reason: q.Get("reason"), From: from, To: to,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, rows, int64(len(rows)))
}
