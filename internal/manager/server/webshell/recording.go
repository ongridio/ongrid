package webshell

import (
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

func (h *Handler) SetRecordings(store biz.Recordings) { h.recordings = store }

// The session list is global. An org-level shell grant alone must not confer
// access to another user's terminal output.
func canReplay(t tenantctx.Tenant) bool {
	return t.UserID != 0 && t.Role != "viewer" && (t.IsSuperuser || t.Role == "admin")
}

// GET /v1/webshell/sessions/{id}/recording returns an asciicast v2 stream for
// system administrators. Never expose storage paths in the list or errors.
func (h *Handler) replay(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	actor, ok := tenantctx.From(r.Context())
	if !ok {
		writeErr(w, errs.ErrUnauthorized)
		return
	}
	if !canReplay(actor) {
		writeErr(w, errs.ErrForbidden)
		return
	}
	id := chi.URLParam(r, "id")
	u, err := uuid.Parse(id)
	if err != nil || u.String() != id || h.recordings == nil {
		writeErr(w, errs.ErrNotFound)
		return
	}
	auditctx.SetAuditEvent(r, auditctx.Event{Action: auditctx.ActionWebshellReplay, ResourceType: "webshell_session", ResourceID: id})
	f, err := h.recordings.Open(r.Context(), id)
	if errors.Is(err, errs.ErrNotFound) {
		writeErr(w, errs.ErrNotFound)
		return
	}
	if errors.Is(err, biz.ErrCorruptRecording) {
		h.log.Warn("webshell: corrupt recording", "session_id", id, "err", err)
		http.Error(w, "recording damaged or incomplete", http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		h.log.Error("webshell: open recording", "session_id", id, "err", err)
		http.Error(w, "recording unavailable", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/x-asciicast; charset=utf-8")
	if _, err := io.Copy(w, f); err != nil {
		h.log.Warn("webshell: stream recording", "session_id", id, "err", err)
	}
}
