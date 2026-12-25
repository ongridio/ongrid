package mechops

// ---------------------------------------------------------------------------
// FR-109 编码申请 / 审批 / 字典版本 / 编码查询的 HTTP 适配（T-65）
//
// 十二条端点，**零新增权限键**（方案 A，键面 45 冻结）：
//
//	GET    /code-requests              resources:list    列申请单（域过滤）
//	POST   /code-requests              resources:write   建草稿
//	GET    /code-requests/{id}         resources:list    详情
//	PATCH  /code-requests/{id}         resources:write   改草稿/被驳回的单
//	POST   /code-requests/{id}/submit  resources:write   提交（建 pending 草稿）
//	POST   /code-requests/{id}/cancel  resources:write   取消（删 pending 草稿）
//	POST   /code-requests/{id}/approve types:write       通过并赋码（仅 A）
//	POST   /code-requests/{id}/reject  types:write       驳回（仅 A）
//	GET    /code-dict/versions         types:list        字典版本
//	POST   /code-dict/versions         types:write       追加字典版本（仅 A）
//	GET    /code-query                 resources:list    编码查询（纯读）
//	GET    /code-query/export          resources:export  导出编码清单（留痕）
//
// 方案 A 的口径见设计 §5.1：审批/驳回/字典写挂 `types:write`，而 roles.go 里
// 只有 A 持它 —— 于是"仅 A"是**键级**成立的，biz 里的复核是第二道。反过来
// 不能把写申请挂 `resources:write` 又期待 D/V 被挡住：它们本来就没有这个键。
//
// 这层只做四件事：解析、调用例、渲染、留痕。判定（含"先角色后状态"与四眼）
// 全在 biz —— 两处都写一份的话，两边迟早给出不同答案。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"strconv"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// codeRequestAuditID 是申请单在 audit_logs.resource_id 里的写法（十进制 id）。
func codeRequestAuditID(id uint64) string { return strconv.FormatUint(id, 10) }

// codeRequestFilterFrom 把 query 参数摊成用例的过滤结构（dom 由用例按 Scope 判）。
func codeRequestFilterFrom(r *http.Request) biz.CodeRequestFilter {
	q := r.URL.Query()
	return biz.CodeRequestFilter{
		Page:    svc.Page(q.Get("page"), q.Get("page_size")),
		Status:  q.Get("status"),
		Dom:     q.Get("dom"),
		Keyword: q.Get("keyword"),
	}
}

// codeQueryInputFrom 是 /code-query 与 /code-query/export 共用的入参解析。
func codeQueryInputFrom(r *http.Request) biz.CodeQueryInput {
	q := r.URL.Query()
	includeLegacy := false
	if flag := svc.Bool(q.Get("include_legacy")); flag != nil {
		includeLegacy = *flag
	}
	return biz.CodeQueryInput{
		Keyword: q.Get("keyword"), Dom: q.Get("dom"), IncludeLegacy: includeLegacy,
	}
}

// listCodeRequests  GET /code-requests
func (h *Handler) listCodeRequests(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	items, total, err := h.svc.Domain().ListCodeRequests(r.Context(), sc, codeRequestFilterFrom(r))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// createCodeRequest  POST /code-requests
func (h *Handler) createCodeRequest(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in biz.CodeRequestInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateCodeRequest(r.Context(), sc, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsCodeRequestCreate, codeRequestAuditID(out.ID), out.RequestNo,
		map[string]any{
			"request_no": out.RequestNo, "system_code": out.SystemCode,
			"equ_code": out.EquCode, "equ_position_code": out.EquPositionCode,
			"qty": out.Qty, "dom": out.Dom,
		})
	writeJSON(w, http.StatusCreated, out)
}

// getCodeRequest  GET /code-requests/{id}
func (h *Handler) getCodeRequest(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetCodeRequest(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// updateCodeRequest  PATCH /code-requests/{id}
func (h *Handler) updateCodeRequest(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.CodeRequestInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateCodeRequest(r.Context(), sc, id, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsCodeRequestUpdate, codeRequestAuditID(out.ID), out.RequestNo,
		map[string]any{
			"op": "update", "request_no": out.RequestNo, "status": out.Status,
			"equ_code": out.EquCode, "equ_position_code": out.EquPositionCode, "qty": out.Qty,
		})
	writeJSON(w, http.StatusOK, out)
}

// submitCodeRequest  POST /code-requests/{id}/submit
func (h *Handler) submitCodeRequest(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().SubmitCodeRequest(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsCodeRequestSubmit, codeRequestAuditID(out.ID), out.RequestNo,
		map[string]any{
			"request_no": out.RequestNo, "status": out.Status,
			"qty": out.Qty, "pending_drafts": out.PendingDrafts,
		})
	writeJSON(w, http.StatusOK, out)
}

// cancelCodeRequest  POST /code-requests/{id}/cancel
func (h *Handler) cancelCodeRequest(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CancelCodeRequest(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsCodeRequestCancel, codeRequestAuditID(out.ID), out.RequestNo,
		map[string]any{"request_no": out.RequestNo, "status": out.Status})
	writeJSON(w, http.StatusOK, out)
}

// approveCodeRequest  POST /code-requests/{id}/approve
//
// 赋码结果的码清单进审计 payload：那一串码就是印在标签上的东西，事后唯一能
// 回答"这台设备的码是谁什么时候批的"的就是这一行（码本身没有独立的表）。
func (h *Handler) approveCodeRequest(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ApproveCodeRequest(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsCodeRequestApprove, codeRequestAuditID(out.ID), out.RequestNo,
		map[string]any{
			"request_no":            out.RequestNo,
			"status":                out.Status,
			"assigned_codes":        out.AssignedCodes,
			"assigned_resource_ids": out.AssignedResourceIDs,
		})
	writeJSON(w, http.StatusOK, out)
}

// rejectCodeRequest  POST /code-requests/{id}/reject
func (h *Handler) rejectCodeRequest(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().RejectCodeRequest(r.Context(), sc, id, in.Reason)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsCodeRequestReject, codeRequestAuditID(out.ID), out.RequestNo,
		map[string]any{"request_no": out.RequestNo, "status": out.Status, "reason": out.RejectReason})
	writeJSON(w, http.StatusOK, out)
}

// listCodeDictVersions  GET /code-dict/versions
func (h *Handler) listCodeDictVersions(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	items, err := h.svc.Domain().ListCodeDictVersions(r.Context(), sc, r.URL.Query().Get("dict_type"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 沿用 {items,total} 信封，但 total 是返回条数：字典版本不分页（一类字典几版，
	// 多的也就十几版），没有第二页可翻。
	writeItems(w, items, int64(len(items)))
}

// addCodeDictVersion  POST /code-dict/versions
func (h *Handler) addCodeDictVersion(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in biz.CodeDictVersionInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().AddCodeDictVersion(r.Context(), sc, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 停用与新增共用同一个 action（docs/22 §4.7 / Q-B：物理上就是追加一版，
	// 不新增常量 → 审计 action 仍 10 个），靠 payload 里的两个计数分辨：
	// `added_count` 与 `deprecated_count`，前者为 0 就是"纯停用的一版"。
	// `deprecated_codes` 只记前 20 条 code（一版最多 200 条，审计 payload 不该
	// 被一份字典清单塞满；全量清单在版本行的 deprecated_codes_json 里）。
	deprecated := biz.DictVersionDeprecatedEntries(out)
	deprecatedCodes := make([]string, 0, len(deprecated))
	for _, e := range deprecated {
		deprecatedCodes = append(deprecatedCodes, e.Code)
	}
	const auditCodeSample = 20
	if len(deprecatedCodes) > auditCodeSample {
		deprecatedCodes = deprecatedCodes[:auditCodeSample]
	}
	auditSuccess(r, auditmodel.ActionMechopsCodeDictAddVersion, out.Version, out.DictType,
		map[string]any{
			"dict_type": out.DictType, "version": out.Version,
			"added_count":      len(biz.ParseDictEntries(out.AddedCodesJSON)),
			"deprecated_count": len(deprecated),
			"deprecated_codes": deprecatedCodes,
			"effective_at":     out.EffectiveAt, "owner": out.Owner,
		})
	writeJSON(w, http.StatusCreated, out)
}

// queryCodes  GET /code-query
func (h *Handler) queryCodes(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	items, err := h.svc.Domain().QueryCodes(r.Context(), sc, codeQueryInputFrom(r))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, int64(len(items)))
}

// exportCodeQuery  GET /code-query/export
//
// 导出的**每一次**调用都留一条 mechops_code_export —— FR-109 的验收原文就是
// 「导出留痕」。payload 带条数与域，因为"导走了多少行、哪个中心的"是这条
// 审计唯一要回答的问题。
func (h *Handler) exportCodeQuery(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	rows, n, err := h.svc.CodeQueryExportCSV(r.Context(), sc, codeQueryInputFrom(r))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="mechops-code-query.csv"`)
	_ = svc.CSV(w, svc.CodeQueryExportHeader, rows)
	auditSuccess(r, auditmodel.ActionMechopsCodeExport, "", q.Get("keyword"), map[string]any{
		"rows": n, "keyword": q.Get("keyword"), "dom": q.Get("dom"),
		"include_legacy": q.Get("include_legacy"),
	})
}
