package mechops

import (
	"fmt"
	"net/http"

	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
)

// alertQualityBoard  GET /alerts/quality-board?from=&to=&dim=rule|section|type
//
// FR-304 的周度红黑榜。红榜是超预算条目（48 小时内整改），黑榜是预算内且
// 样本足够的最安静者。默认维度是规则——PRD 说"红牌规则 48 小时内整改"，
// 规则维度是主视图，路段与类型是切片。
func (h *Handler) alertQualityBoard(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	from, to, err := parseWindow(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	board, err := h.svc.Domain().QualityBoard(r.Context(), sc, from, to, r.URL.Query().Get("dim"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, board)
}

// exportAlertQualityBoard  GET /alerts/quality-board/export?...
func (h *Handler) exportAlertQualityBoard(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	from, to, err := parseWindow(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	board, err := h.svc.Domain().QualityBoard(r.Context(), sc, from, to, r.URL.Query().Get("dim"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	data, filename, err := board.CSV()
	if err != nil {
		writeErr(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	_, _ = w.Write(data)
	auditSuccess(r, auditmodel.ActionMechopsAlertExport, "", "", map[string]any{
		"dim": board.Dimension, "red": len(board.Red), "black": len(board.Black),
	})
}
