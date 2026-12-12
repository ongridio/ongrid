package mechops

import "net/http"

// screenFAs  GET /views/screen/fas?section_code=&site_code=
//
// T-22 的 FA 层：一座隧道/收费站下有哪些功能体、各自什么状态、成员是谁。
// 与 /views/screen（站点级、15s 轮询）分开：FA 状态由推导循环驱动，分钟级，
// 没必要跟着站点轮询一起刷。
func (h *Handler) screenFAs(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	out, err := h.svc.Domain().ScreenFAs(r.Context(), sc, q.Get("section_code"), q.Get("site_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
