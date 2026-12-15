package mechops

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// screenFAs  GET /views/screen/fas?section_code=&site_code=&level=&state=
//
// T-22 的 FA 层：一座隧道/收费站下有哪些功能体、各自什么状态、成员是谁。
// 与 /views/screen（站点级、15s 轮询）分开：FA 状态由推导循环驱动，分钟级，
// 没必要跟着站点轮询一起刷。
//
// D-10: level / state are validated — an invalid value is 400
// mechops.invalid_argument instead of being silently ignored.
func (h *Handler) screenFAs(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	level := 0
	if raw := q.Get("level"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < mechops.FaLevelMin || v > mechops.FaLevelMax {
			writeErr(w, r, errors.Join(errs.ErrInvalid,
				fmt.Errorf("level must be an integer within %d..%d", mechops.FaLevelMin, mechops.FaLevelMax)))
			return
		}
		level = v
	}
	state := q.Get("state")
	if state != "" && !mechops.IsValidFaState(state) {
		writeErr(w, r, errors.Join(errs.ErrInvalid,
			fmt.Errorf("state must be one of %v", mechops.AllFaStates())))
		return
	}
	out, err := h.svc.Domain().ScreenFAsWithQuery(r.Context(), sc, biz.ScreenFAQuery{
		SectionCode: q.Get("section_code"),
		SiteCode:    q.Get("site_code"),
		Level:       level,
		State:       state,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
