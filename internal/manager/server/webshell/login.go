package webshell

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"golang.org/x/crypto/ssh"

	bizwebshell "github.com/ongridio/ongrid/internal/manager/biz/webshell"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

type loginInput struct {
	CredentialID   uint64  `json:"credential_id"`
	SSHUser        string  `json:"ssh_user"`
	SSHPass        *string `json:"ssh_pass"`
	SSHPrivateKey  *string `json:"ssh_private_key"`
	SSHPassphrase  *string `json:"ssh_passphrase"`
	SSHPort        uint16  `json:"ssh_port"`
	SaveCredential bool    `json:"save_credential"`
	AcceptHostKey  string  `json:"accept_host_key"`
}

// Each ticket carries exactly one method. A saved account fixes the method,
// user and port. Only a host fingerprint can accompany a credential ID.
func (h *Handler) resolveLogin(ctx context.Context, userID, deviceID uint64, in loginInput) (shellTicket, error) {
	t := shellTicket{UserID: userID, DeviceID: deviceID, SSHUser: strings.TrimSpace(in.SSHUser),
		Port: in.SSHPort, SaveCredential: in.SaveCredential, AcceptedHostKey: in.AcceptHostKey}
	invalid := fmt.Errorf("%w: invalid SSH login", errs.ErrInvalid)
	if len(in.AcceptHostKey) > 128 {
		return shellTicket{}, invalid
	}
	if in.CredentialID != 0 {
		if in.SSHUser != "" || in.SSHPass != nil || in.SSHPrivateKey != nil || in.SSHPassphrase != nil || in.SSHPort != 0 || in.SaveCredential {
			return shellTicket{}, fmt.Errorf("%w: credential_id cannot be combined with manual login fields", errs.ErrInvalid)
		}
		saved, err := h.access.ResolveCredential(ctx, in.CredentialID, userID, deviceID)
		if err != nil {
			return shellTicket{}, err
		}
		t.CredentialID, t.SSHUser, t.Port = &saved.ID, saved.SSHUser, saved.SSHPort
		t.Password, t.PrivateKey = saved.Password, saved.PrivateKey
	} else if in.SSHPrivateKey != nil {
		if in.SSHPass != nil || t.SSHUser == "" || len(t.SSHUser) > 64 {
			return shellTicket{}, invalid
		}
		var passphrase string
		if in.SSHPassphrase != nil {
			passphrase = *in.SSHPassphrase
		}
		// Bound CPU-intensive passphrase work across all authenticated callers.
		select {
		case h.keyParses <- struct{}{}:
			defer func() { <-h.keyParses }()
		default:
			return shellTicket{}, fmt.Errorf("%w: SSH key processing busy, retry later", errs.ErrTooManyAttempts)
		}
		key, err := bizwebshell.ParsePrivateKey(*in.SSHPrivateKey, passphrase)
		if err != nil {
			return shellTicket{}, err
		}
		t.PrivateKey = key
	} else if in.SSHPass != nil && in.SSHPassphrase == nil {
		t.Password = *in.SSHPass
	} else {
		return shellTicket{}, invalid
	}
	if t.Port == 0 {
		t.Port = 22
	}
	if t.SSHUser == "" || len(t.SSHUser) > 64 || len(t.Password) > 4096 || (t.PrivateKey == nil && t.Password == "") {
		return shellTicket{}, invalid
	}
	return t, nil
}

func writeLoginError(w http.ResponseWriter, err error) {
	var code string
	switch {
	case errors.Is(err, errs.ErrTooManyAttempts):
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error(), "code": "key_busy"})
		return
	case errors.Is(err, bizwebshell.ErrECPrivateKey):
		code = "invalid_ec_pem"
	case errors.Is(err, bizwebshell.ErrPrivateKey):
		code = "invalid_private_key"
	case errors.Is(err, bizwebshell.ErrPassphraseRequired):
		code = "passphrase_required"
	case errors.Is(err, bizwebshell.ErrPassphraseIncorrect):
		code = "incorrect_passphrase"
	case errors.Is(err, bizwebshell.ErrKeyWorkFactor):
		code = "key_work_factor"
	default:
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "code": code})
}

func (t *shellTicket) authMethod() ssh.AuthMethod {
	if t.PrivateKey != nil {
		return t.PrivateKey.AuthMethod()
	}
	return ssh.Password(t.Password)
}

func (t *shellTicket) clearSecrets() {
	t.Password, t.PrivateKey = "", nil
}

func saveError(err error) (string, string) {
	switch {
	case errors.Is(err, bizwebshell.ErrKeyStorage):
		return "key_storage_unavailable", bizwebshell.ErrKeyStorage.Error()
	case errors.Is(err, errs.ErrConflict):
		return "credential_exists", "A saved account already exists for this login."
	default:
		return "save_failed", "Could not save the SSH account."
	}
}

func (h *Handler) saveLogin(ctx context.Context, ticket *shellTicket) error {
	if ticket.PrivateKey != nil {
		_, err := h.access.CreateKeyCredential(ctx, ticket.UserID, ticket.DeviceID, ticket.SSHUser, ticket.PrivateKey, ticket.Port)
		return err
	}
	_, err := h.access.CreateCredential(ctx, ticket.UserID, ticket.DeviceID, ticket.SSHUser, ticket.Password, ticket.Port)
	return err
}
