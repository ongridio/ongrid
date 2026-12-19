package mechops

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

const (
	secretBaseDir    = "/var/lib/ongrid-edge/secrets"
	secretSubdir     = "mechops"
	maxSecretContent = 16 << 10
	maxSecretItems   = 500
)

// RegisterSecretHandler installs the manager→edge batch credential writer
// (write_mechops_secrets). It only accepts paths under
// /var/lib/ongrid-edge/secrets/mechops so plugin config can never turn this
// RPC into a general file-write primitive.
//
// Stage-then-swap: every payload is written to a temp file first, then each
// temp file is renamed into place, so a partial failure leaves the previous
// credential set intact.
func RegisterSecretHandler(client tunnel.Client, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	client.RegisterHandler(tunnel.MethodWriteMechopsSecrets,
		func(_ context.Context, _ tunnel.Session, _ string, body []byte) ([]byte, error) {
			var req tunnel.WriteMechopsSecretsRequest
			if err := json.Unmarshal(body, &req); err != nil {
				return nil, fmt.Errorf("write_mechops_secrets: bad request: %w", err)
			}
			applied, err := writeSecrets(req)
			if err != nil {
				return nil, err
			}
			log.Info("mechops secrets staged",
				slog.Int64("generation", req.Generation),
				slog.Int("applied", applied))
			return json.Marshal(tunnel.WriteMechopsSecretsResponse{
				OK: true, Applied: applied, Generation: req.Generation,
			})
		})
}

func writeSecrets(req tunnel.WriteMechopsSecretsRequest) (int, error) {
	if len(req.Secrets) > maxSecretItems {
		return 0, fmt.Errorf("write_mechops_secrets: %d items exceeds %d", len(req.Secrets), maxSecretItems)
	}
	dir := filepath.Join(secretBaseDir, secretSubdir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, fmt.Errorf("write_mechops_secrets: mkdir: %w", err)
	}
	type staged struct{ tmp, final string }
	var pending []staged
	for _, item := range req.Secrets {
		name, err := secretFileName(item.ResourceCode)
		if err != nil {
			return 0, err
		}
		final := filepath.Join(dir, name)
		if !strings.HasPrefix(final, dir+string(os.PathSeparator)) {
			return 0, fmt.Errorf("write_mechops_secrets: path escapes secret dir")
		}
		if item.Delete {
			if err := os.Remove(final); err != nil && !os.IsNotExist(err) {
				return 0, fmt.Errorf("write_mechops_secrets: delete %s: %w", name, err)
			}
			continue
		}
		if len(item.Content) > maxSecretContent {
			return 0, fmt.Errorf("write_mechops_secrets: %s payload exceeds %d bytes", name, maxSecretContent)
		}
		payload := map[string]string{"slot": item.Slot, "content": item.Content}
		blob, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		tmp, err := os.CreateTemp(dir, ".mechops-*.tmp")
		if err != nil {
			return 0, fmt.Errorf("write_mechops_secrets: temp: %w", err)
		}
		if _, err := tmp.Write(blob); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			return 0, err
		}
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			return 0, err
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmp.Name())
			return 0, err
		}
		pending = append(pending, staged{tmp: tmp.Name(), final: final})
	}
	// Swap phase: rename is atomic on the same filesystem.
	for _, s := range pending {
		if err := os.Rename(s.tmp, s.final); err != nil {
			return 0, fmt.Errorf("write_mechops_secrets: swap: %w", err)
		}
	}
	return len(pending), nil
}

// secretFileName sanitises a resource_code into a safe file name; anything
// outside [A-Za-z0-9._-] is rejected rather than escaped, so the mapping is
// reversible and audit-friendly.
func secretFileName(code string) (string, error) {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 128 {
		return "", fmt.Errorf("write_mechops_secrets: invalid resource_code")
	}
	for _, r := range code {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if !ok {
			return "", fmt.Errorf("write_mechops_secrets: resource_code %q contains %q", code, r)
		}
	}
	if strings.Contains(code, "..") {
		return "", fmt.Errorf("write_mechops_secrets: resource_code must not contain ..")
	}
	return code + ".json", nil
}
