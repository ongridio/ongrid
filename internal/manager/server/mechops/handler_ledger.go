package mechops

import (
	"net/http"
	"strconv"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// ---------------------------------------------------------------------------
// 台账质量抽检（FR-107 / T-07 + T-08）
//
// GET    /ledger-checks                          抽检单列表
// POST   /ledger-checks                          按 类型×管理中心 分层抽样，生成 draft 单
// GET    /ledger-checks/{id}                     单 + 明细 + 实时准确率
// PATCH  /ledger-checks/{id}/items/{itemId}      逐条判定（可开整改单）
// POST   /ledger-checks/{id}/submit              提交锁定（未关闭整改单 409）
//
// 准确率不落库读取，而是每次由明细重算（list/get/submit 共用同一函数），
// 避免「表里存的数字和明细对不上」这种最难查的账实不符。
// ---------------------------------------------------------------------------

func (h *Handler) listLedgerChecks(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	items, total, err := h.svc.Domain().ListLedgerChecks(r.Context(), sc, p,
		r.URL.Query().Get("period"), r.URL.Query().Get("state"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createLedgerCheck(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	in := &biz.CreateLedgerCheckInput{}
	if r.ContentLength > 0 {
		if err := decode(r, in); err != nil {
			writeErr(w, r, err)
			return
		}
	}
	out, err := h.svc.Domain().CreateLedgerCheck(r.Context(), sc, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsLedgerCheckCreate, out.Check.CheckCode, out.Check.Period,
		map[string]any{
			"period": out.Check.Period, "random_seed": out.Check.RandomSeed,
			"items": len(out.Items), "strata": out.Check.StratumJSON,
		})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) getLedgerCheck(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().GetLedgerCheck(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) updateLedgerItem(w http.ResponseWriter, r *http.Request) {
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
	var in biz.UpdateLedgerItemInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateLedgerItem(r.Context(), sc, id, itemID, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsLedgerCheckItem, strconv.FormatUint(id, 10), "",
		map[string]any{
			"item_id": itemID, "resource_id": out.ResourceID, "result": out.Result,
			"error_type": out.ErrorType, "order_id": out.OrderID,
		})
	writeJSON(w, http.StatusOK, out)
}

// deleteLedgerCheck DELETE /v1/mechops/ledger-checks/{id} — remove a draft
// check and its items (submitted checks are immutable, 409).
func (h *Handler) deleteLedgerCheck(w http.ResponseWriter, r *http.Request) {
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
	check, gerr := h.svc.Domain().GetLedgerCheck(r.Context(), sc, id)
	if err := h.svc.Domain().DeleteLedgerCheck(r.Context(), sc, id); err != nil {
		writeErr(w, r, err)
		return
	}
	code, period := strconv.FormatUint(id, 10), ""
	if gerr == nil && check != nil && check.Check != nil {
		code, period = check.Check.CheckCode, check.Check.Period
	}
	auditSuccess(r, auditmodel.ActionMechopsLedgerCheckDelete, code, period, nil)
	writeOK(w)
}

func (h *Handler) submitLedgerCheck(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().SubmitLedgerCheck(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsLedgerCheckSubmit, out.Check.CheckCode, out.Check.Period,
		map[string]any{
			"accuracy": out.Accuracy.Accuracy, "correct": out.Accuracy.Correct,
			"wrong": out.Accuracy.Wrong, "pending": out.Accuracy.Pending,
		})
	writeJSON(w, http.StatusOK, out)
}
