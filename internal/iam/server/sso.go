package server

import (
	"errors"
	"mime"
	"net/http"
	"regexp"
	"strconv"

	"github.com/ongridio/ongrid/internal/iam/biz/sso"
	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

type providerSummary struct {
	ID       uint64 `json:"id"`
	Name     string `json:"name"`
	Linked   bool   `json:"linked,omitempty"`
	Required bool   `json:"required,omitempty"`
}

func ssoError(w http.ResponseWriter, err error) {
	status, code := ssoFailure(err)
	writeJSON(w, status, map[string]string{"code": code})
}

func ssoFailure(err error) (int, string) {
	status, code := errs.HTTPStatus(err), "sso_error"
	switch {
	case errors.Is(err, sso.ErrMissingOrg):
		status, code = http.StatusBadRequest, "missing_organization"
	case errors.Is(err, sso.ErrPolicy):
		status, code = http.StatusBadRequest, "invalid_policy"
	case errors.Is(err, sso.ErrRegistration):
		status, code = http.StatusForbidden, "registration_denied"
	case errors.Is(err, sso.ErrExchange):
		status, code = http.StatusBadRequest, "exchange_failed"
	case errors.Is(err, sso.ErrUserInfo):
		status, code = http.StatusBadGateway, "userinfo_failed"
	case errors.Is(err, sso.ErrProvider):
		status, code = http.StatusBadGateway, "provider_unavailable"
	case errors.Is(err, sso.ErrProviderEnabled):
		code = "provider_enabled"
	case errors.Is(err, sso.ErrProviderLinked):
		code = "provider_linked"
	case errors.Is(err, errs.ErrConflict):
		code = "conflict"
	case errors.Is(err, errs.ErrForbidden):
		code = "not_allowed"
	case errors.Is(err, errs.ErrUnauthorized):
		status, code = http.StatusBadRequest, "invalid_login"
	case errors.Is(err, errs.ErrInvalid):
		code = "invalid_config"
	case errors.Is(err, errs.ErrNotWiredYet):
		code = "missing_key"
	case errors.Is(err, errs.ErrTooManyAttempts):
		code = "too_many_attempts"
	}
	// Never forward token endpoint, SQL or discovery errors to browsers.
	return status, code
}

func ssoInput(w http.ResponseWriter, r *http.Request, dst any) bool {
	w.Header().Set("Cache-Control", "no-store")
	typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	if typ != "application/json" || decode(r, dst) != nil {
		ssoError(w, errs.ErrInvalid)
		return false
	}
	return true
}

func (h *Handler) ssoAdmin(w http.ResponseWriter, r *http.Request) uint64 {
	w.Header().Set("Cache-Control", "no-store")
	if !requireAdmin(w, r) {
		return 0
	}
	t, _ := tenantctx.From(r.Context())
	account, err := h.svc.GetByID(r.Context(), t.UserID)
	if err != nil || account.Status != model.StatusActive || account.Role != model.RoleAdmin {
		ssoError(w, errs.ErrForbidden)
		return 0
	}
	return account.ID
}

// GET/PUT /v1/iam/sso/providers/{id}/members[/{user_id}]. Only active
// administrators may require a particular already-bound identity.
func (h *Handler) ssoMembers(w http.ResponseWriter, r *http.Request) {
	if h.ssoAdmin(w, r) == 0 {
		return
	}
	id, err := parseID(r)
	if err != nil || id == 0 {
		ssoError(w, errs.ErrInvalid)
		return
	}
	if r.Method == http.MethodGet {
		rows, err := h.svc.SSO().Members(r.Context(), id)
		if err != nil {
			ssoError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": rows, "total": len(rows)})
		return
	}
	uid, err := parseUserParam(r)
	if err != nil || uid == 0 {
		ssoError(w, errs.ErrInvalid)
		return
	}
	var in struct {
		Required *bool `json:"required"`
	}
	if !ssoInput(w, r, &in) {
		return
	}
	if in.Required == nil {
		ssoError(w, errs.ErrInvalid)
		return
	}
	if err := h.svc.SSO().SetRequired(r.Context(), id, uid, *in.Required); err != nil {
		ssoError(w, err)
		return
	}
	auditctx.SetAuditEvent(r, auditctx.Event{Action: auditctx.ActionUserUpdate, ResourceType: auditctx.ResourceUser, ResourceID: strconv.FormatUint(uid, 10), Payload: map[string]any{"provider_id": id, "oidc_required": *in.Required}, Status: auditctx.StatusSuccess})
	w.WriteHeader(http.StatusNoContent)
}

// POST /v1/iam/sso/providers/{id}/test works on disabled connections too.
func (h *Handler) testSSO(w http.ResponseWriter, r *http.Request) {
	adminID := h.ssoAdmin(w, r)
	if adminID == 0 || !ssoInput(w, r, &struct{}{}) {
		return
	}
	id, err := parseID(r)
	if err != nil || id == 0 {
		ssoError(w, errs.ErrInvalid)
		return
	}
	t, _ := tenantctx.From(r.Context())
	h.beginSSO(w, r, id, sso.Flow{UserID: adminID, SessionID: t.SessionID, Test: true})
}

// POST /v1/iam/sso/test/complete returns masked diagnostics only.
func (h *Handler) completeTestSSO(w http.ResponseWriter, r *http.Request) {
	adminID := h.ssoAdmin(w, r)
	if adminID == 0 {
		return
	}
	t, _ := tenantctx.From(r.Context())
	h.finishSSO(w, r, sso.Flow{UserID: adminID, SessionID: t.SessionID, Test: true})
}

func (h *Handler) manageSSO(w http.ResponseWriter, r *http.Request) {
	if h.ssoAdmin(w, r) == 0 {
		return
	}
	if r.Method == http.MethodGet {
		items, err := h.svc.SSO().Providers(r.Context(), false)
		if err != nil {
			ssoError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	var in struct {
		model.SSOProvider
		Secret string `json:"client_secret"`
	}
	if !ssoInput(w, r, &in) {
		return
	}
	if !in.AutoRegister {
		in.OrgID = 0
	}
	if err := h.svc.SSO().Save(r.Context(), &in.SSOProvider, in.Secret); err != nil {
		ssoError(w, err)
		return
	}
	auditctx.SetAuditEvent(r, auditctx.Event{Action: auditctx.ActionSettingUpdate, ResourceType: auditctx.ResourceSetting, ResourceID: "sso/" + strconv.FormatUint(in.ID, 10), Status: auditctx.StatusSuccess})
	writeJSON(w, http.StatusOK, in.SSOProvider)
}

// DELETE /v1/iam/sso/providers/{id}. Active admins supply the version
// they confirmed. Returns 204 on deletion or 409 if the provider is in use or changed.
func (h *Handler) deleteSSOProvider(w http.ResponseWriter, r *http.Request) {
	if h.ssoAdmin(w, r) == 0 {
		return
	}
	id, err := parseID(r)
	if err != nil {
		ssoError(w, err)
		return
	}
	var in struct {
		Version uint64 `json:"version"`
	}
	if !ssoInput(w, r, &in) {
		return
	}
	if err := h.svc.SSO().DeleteProvider(r.Context(), id, in.Version); err != nil {
		ssoError(w, err)
		return
	}
	auditctx.SetAuditEvent(r, auditctx.Event{
		Action: auditctx.ActionSettingDelete, ResourceType: auditctx.ResourceSetting,
		ResourceID: "sso/" + strconv.FormatUint(id, 10), Status: auditctx.StatusSuccess,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) publicSSO(w http.ResponseWriter, r *http.Request) {
	h.providerOptions(w, r, 0)
}

func (h *Handler) identities(w http.ResponseWriter, r *http.Request) {
	t, ok := tenantctx.From(r.Context())
	if !ok || t.UserID == 0 {
		writeErr(w, errs.ErrUnauthorized)
		return
	}
	h.providerOptions(w, r, t.UserID)
}

func (h *Handler) providerOptions(w http.ResponseWriter, r *http.Request, userID uint64) {
	w.Header().Set("Cache-Control", "no-store")
	providers, err := h.svc.SSO().Providers(r.Context(), userID == 0)
	if err != nil {
		ssoError(w, err)
		return
	}
	linked := make(map[uint64]bool)
	var canEdit bool
	var required bool
	if userID != 0 {
		canEdit, err = h.svc.User().HasPassword(r.Context(), userID)
		if err != nil {
			ssoError(w, err)
			return
		}
		bindings, err := h.svc.SSO().Bindings(r.Context(), userID)
		if err != nil {
			ssoError(w, err)
			return
		}
		for _, binding := range bindings {
			linked[binding.ProviderID] = binding.Required
			required = required || binding.Required
		}
	}
	items := make([]providerSummary, 0, len(providers))
	for _, p := range providers {
		only, bound := linked[p.ID]
		if p.Enabled || bound {
			items = append(items, providerSummary{ID: p.ID, Name: p.Name, Linked: bound, Required: only})
		}
	}
	out := map[string]any{"items": items}
	if userID != 0 {
		out["can_edit"] = canEdit && !required
		out["required"] = required
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) changeIdentity(w http.ResponseWriter, r *http.Request) {
	t, ok := tenantctx.From(r.Context())
	if !ok || t.UserID == 0 {
		writeErr(w, errs.ErrUnauthorized)
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if !ssoInput(w, r, &in) {
		return
	}
	id, err := parseID(r)
	if err != nil || id == 0 {
		ssoError(w, errs.ErrInvalid)
		return
	}
	ip, key := clientIP(r), "link/"+strconv.FormatUint(t.UserID, 10)
	if err := h.throttle.check(ip, key); err != nil {
		ssoError(w, err)
		return
	}
	if err := h.svc.User().CheckPassword(r.Context(), t.UserID, in.Password); err != nil {
		h.throttle.recordFailure(ip, key)
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "invalid_password"})
		return
	}
	h.throttle.recordSuccess(key)
	allowed, err := h.svc.SSO().PasswordAllowed(r.Context(), t.UserID)
	if err != nil {
		ssoError(w, err)
		return
	}
	if !allowed {
		ssoError(w, errs.ErrForbidden)
		return
	}
	if r.Method == http.MethodDelete {
		if err := h.svc.SSO().Unlink(r.Context(), t.UserID, id); err != nil {
			ssoError(w, err)
			return
		}
		identityEvent(r, t.UserID, "unlink")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.beginSSO(w, r, id, sso.Flow{UserID: t.UserID, SessionID: t.SessionID})
}

func identityEvent(r *http.Request, uid uint64, action string) {
	auditctx.SetAuditEvent(r, auditctx.Event{Action: auditctx.ActionUserUpdate, ResourceType: auditctx.ResourceUser, ResourceID: strconv.FormatUint(uid, 10), ResourceName: "sso_" + action, Status: auditctx.StatusSuccess})
}

func (h *Handler) startSSO(w http.ResponseWriter, r *http.Request) {
	if !ssoInput(w, r, &struct{}{}) {
		return
	}
	id, err := parseID(r)
	if err != nil || id == 0 {
		ssoError(w, errs.ErrInvalid)
		return
	}
	h.beginSSO(w, r, id, sso.Flow{})
}

func (h *Handler) beginSSO(w http.ResponseWriter, r *http.Request, id uint64, flow sso.Flow) {
	if !h.ssoStarts.Allow() {
		ssoError(w, errs.ErrTooManyAttempts)
		return
	}
	result, err := h.svc.SSO().Start(r.Context(), id, flow)
	if err != nil {
		if flow.UserID == 0 {
			_, reason := ssoFailure(err)
			loginAudit(r, "oidc", id, "", 0, "", reason)
		}
		ssoError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "og_oidc_" + result.State, Value: result.Verifier, Path: "/api/v1/", HttpOnly: true, Secure: result.Secure, SameSite: http.SameSiteLaxMode, MaxAge: int(sso.LoginTTL.Seconds())})
	writeJSON(w, http.StatusOK, map[string]string{"url": result.URL})
}

var validState = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func (h *Handler) completeIdentity(w http.ResponseWriter, r *http.Request) {
	t, ok := tenantctx.From(r.Context())
	if !ok || t.UserID == 0 {
		writeErr(w, errs.ErrUnauthorized)
		return
	}
	h.finishSSO(w, r, sso.Flow{UserID: t.UserID, SessionID: t.SessionID})
}

func clearSSOCookie(w http.ResponseWriter, r *http.Request, cookie *http.Cookie) {
	http.SetCookie(w, &http.Cookie{Name: cookie.Name, Path: "/api/v1/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil})
}

func (h *Handler) confirmIdentity(w http.ResponseWriter, r *http.Request) {
	t, ok := tenantctx.From(r.Context())
	if !ok || t.UserID == 0 {
		writeErr(w, errs.ErrUnauthorized)
		return
	}
	var in struct {
		State string `json:"state"`
	}
	if !ssoInput(w, r, &in) {
		return
	}
	if !validState.MatchString(in.State) {
		ssoError(w, errs.ErrUnauthorized)
		return
	}
	cookie, err := r.Cookie("og_oidc_" + in.State)
	if err != nil {
		ssoError(w, errs.ErrUnauthorized)
		return
	}
	clearSSOCookie(w, r, cookie)
	flow := sso.Flow{UserID: t.UserID, SessionID: t.SessionID}
	if err := h.svc.SSO().ConfirmLink(r.Context(), in.State, cookie.Value, flow); err != nil {
		ssoError(w, err)
		return
	}
	identityEvent(r, t.UserID, "link")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) completeSSO(w http.ResponseWriter, r *http.Request) {
	h.finishSSO(w, r, sso.Flow{})
}

func (h *Handler) finishSSO(w http.ResponseWriter, r *http.Request, flow sso.Flow) {
	var in struct {
		State  string `json:"state"`
		Code   string `json:"code"`
		Issuer string `json:"iss"`
	}
	if !ssoInput(w, r, &in) {
		return
	}
	if !validState.MatchString(in.State) {
		ssoError(w, errs.ErrUnauthorized)
		return
	}
	cookie, err := r.Cookie("og_oidc_" + in.State)
	if err != nil {
		ssoError(w, errs.ErrUnauthorized)
		return
	}
	result, err := h.svc.SSO().Complete(r.Context(), in.State, cookie.Value, in.Code, in.Issuer, flow)
	if flow.UserID == 0 || flow.Test || err != nil {
		clearSSOCookie(w, r, cookie)
	}
	if err != nil {
		if flow.UserID == 0 {
			_, reason := ssoFailure(err)
			if result == nil {
				result = &sso.Result{}
			}
			loginAudit(r, "oidc", result.ProviderID, result.Provider, 0, "", reason)
		}
		ssoError(w, err)
		return
	}
	if flow.Test {
		writeJSON(w, http.StatusOK, result.Test)
		return
	}
	if flow.UserID != 0 {
		writeJSON(w, http.StatusOK, result)
		return
	}
	pair, email, err := h.svc.User().IssueForSSO(r.Context(), result.UserID, result.BindingID)
	if err != nil {
		_, reason := ssoFailure(err)
		loginAudit(r, "oidc", result.ProviderID, result.Provider, result.UserID, email, reason)
		ssoError(w, err)
		return
	}
	loginAudit(r, "oidc", pair.ProviderID, pair.Provider, pair.UserID, email, "")
	writeJSON(w, http.StatusOK, map[string]any{"access_token": pair.AccessToken, "refresh_token": pair.RefreshToken, "expires_in": pair.ExpiresIn, "role": pair.Role, "email": email})
}
