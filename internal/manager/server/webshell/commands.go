package webshell

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	biz "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

func (h *Handler) SetCommands(s biz.CommandStore) { h.commands = s }

// Keep sensitive search terms out of URLs, proxy logs and audit payloads.
func (h *Handler) searchCommands(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	actor, ok := tenantctx.From(r.Context())
	if !ok {
		writeErr(w, errs.ErrUnauthorized)
		return
	}
	if !canReplay(actor) {
		writeErr(w, errs.ErrForbidden)
		return
	}
	if h.commands == nil {
		writeErr(w, errs.ErrNotFound)
		return
	}
	var in struct {
		Session string `json:"session_id"`
		Query   string `json:"query"`
		Before  uint64 `json:"before"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || utf8.RuneCountInString(in.Query) > 256 {
		writeErr(w, errs.ErrInvalid)
		return
	}
	if in.Session != "" {
		id, err := uuid.Parse(in.Session)
		if err != nil || id.String() != in.Session {
			writeErr(w, errs.ErrInvalid)
			return
		}
	}
	auditctx.SetAuditEvent(r, auditctx.Event{Action: auditctx.ActionWebshellCommands, ResourceType: "webshell_session", ResourceID: in.Session})
	res, err := h.commands.Search(r.Context(), in.Session, strings.TrimSpace(in.Query), in.Before)
	if err != nil {
		h.log.Error("webshell: search commands failed", "session_id", in.Session)
		http.Error(w, "command audit unavailable", 500)
		return
	}
	writeJSON(w, 200, res)
}
