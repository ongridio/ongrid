package server

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/ongridio/ongrid/internal/iam/biz/user"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

var sessionIDPattern = regexp.MustCompile("^[0-9a-f]{32}$")

// Self routes never accept a user ID from the request. Only current admins
// can inspect or revoke sessions belonging to others.
func (h *Handler) sessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	t, ok := tenantctx.From(r.Context())
	if !ok || t.UserID == 0 || t.SessionID == "" {
		writeErr(w, errs.ErrUnauthorized)
		return
	}
	uid := t.UserID
	if chi.URLParam(r, "id") != "" {
		if h.ssoAdmin(w, r) == 0 {
			return
		}
		var err error
		uid, err = parseID(r)
		if err != nil || uid == 0 {
			writeErr(w, errs.ErrInvalid)
			return
		}
	}
	if r.Method == http.MethodGet {
		rows, err := h.svc.SSO().Sessions(r.Context(), uid)
		if err != nil {
			writeErr(w, err)
			return
		}
		for i := range rows {
			rows[i].Current = rows[i].ID == t.SessionID
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": rows})
		return
	}
	id := chi.URLParam(r, "session_id")
	if r.Method == http.MethodPost {
		id = t.SessionID
	}
	if id != "" && !sessionIDPattern.MatchString(id) {
		writeErr(w, errs.ErrInvalid)
		return
	}
	if err := h.svc.SSO().Revoke(r.Context(), uid, id); err != nil {
		writeErr(w, err)
		return
	}
	action := auditctx.ActionSessionRevoke
	if id == t.SessionID {
		action = auditctx.ActionAuthLogout
	}
	auditctx.SetAuditEvent(r, auditctx.Event{Action: action, ResourceType: auditctx.ResourceUser, ResourceID: strconv.FormatUint(uid, 10), Payload: map[string]bool{"all": id == ""}, Status: auditctx.StatusSuccess})
	w.WriteHeader(http.StatusNoContent)
}

func loginAudit(r *http.Request, method string, providerID uint64, provider string, uid uint64, email string, reason string) {
	event := auditctx.Event{ResourceType: auditctx.ResourceAuth, ResourceName: method, UserEmail: email, Action: auditctx.ActionAuthLogin, Status: auditctx.StatusSuccess}
	if uid != 0 {
		event.UserID = &uid
		event.ResourceID = strconv.FormatUint(uid, 10)
	}
	if reason != "" {
		event.Action = auditctx.ActionAuthLoginFailed
		event.Status = auditctx.StatusFailure
		event.ErrorCode = reason
		event.ErrorMessage = reason
	}
	if providerID != 0 {
		event.ResourceName = provider
	}
	event.Payload = map[string]any{"method": method, "provider_id": providerID, "provider": provider}
	auditctx.SetAuditEvent(r, event)
}

func passwordFailure(err error) string {
	switch {
	case errors.Is(err, user.ErrOIDCRequired):
		return "oidc_required"
	case errors.Is(err, errs.ErrTooManyAttempts):
		return "rate_limited"
	case errors.Is(err, errs.ErrUnauthorized), errors.Is(err, errs.ErrInvalid):
		return "invalid_credentials"
	default:
		return "login_failed"
	}
}
