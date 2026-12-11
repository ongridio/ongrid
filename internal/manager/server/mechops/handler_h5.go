package mechops

// ---------------------------------------------------------------------------
// 现场端（H5）端点（T-24）
//
//	POST /h5/session         {code}  → 换身份、种 HttpOnly cookie
//	GET  /h5/devices/{code}         → 设备卡（不在台账/不在可见范围 → 403 device_unbound）
//
// 登录端点本身不要求 bearer（它用 OAuth code 换身份），数据端点走同一条
// 鉴权链，只是 H5 路由组额外允许从 cookie 取 token（见 cmd/ongrid/http.go）。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

func (h *Handler) h5Session(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateH5Session(r.Context(), strings.TrimSpace(in.Code))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// HttpOnly + Secure + SameSite=Lax：token 不进 JS 可达的地方。
	// Secure 在本地 http 调试时会让浏览器丢弃这个 cookie —— 这是刻意的，
	// 生产（企微内嵌浏览器）一定是 https。
	http.SetCookie(w, &http.Cookie{
		Name:     biz.H5SessionCookieName,
		Value:    out.Token,
		Path:     "/",
		MaxAge:   biz.H5SessionTTL,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"user_name":  out.Identity.UserName,
		"worker_no":  biz.FieldUserLabel(out.Identity),
		"expires_in": biz.H5SessionTTL,
	})
}

func (h *Handler) h5Device(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	res, err := h.svc.Domain().BindH5Device(r.Context(), sc, chi.URLParam(r, "code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
