package webshell

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"

	wsmodel "github.com/ongridio/ongrid/internal/manager/model/webshell"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/secretbox"
)

const MaxPrivateKeyBytes = 32 << 10

// Only safe, fixed messages cross the ticket boundary. Parser errors can
// contain attacker-controlled PEM labels and must never be returned verbatim.
var (
	ErrPrivateKey          = errors.New("invalid or unsupported SSH private key")
	ErrECPrivateKey        = errors.New("cannot read this EC PEM key. Export the ECDSA key in OpenSSH format and try again")
	ErrPassphraseRequired  = errors.New("this SSH private key requires a passphrase")
	ErrPassphraseIncorrect = errors.New("incorrect SSH key passphrase")
	ErrKeyWorkFactor       = errors.New("OpenSSH key exceeds the supported bcrypt work factor")
	ErrKeyStorage          = errors.New("configure ONGRID_SECRET_KEY or a persistent JWT secret to save SSH private keys")
)

// PrivateKey is held only for the ticket and SSH handshake. The original PEM
// and its passphrase are not part of the ticket or the credential record.
type PrivateKey struct {
	raw    crypto.PrivateKey
	signer ssh.Signer
}

func (k *PrivateKey) AuthMethod() ssh.AuthMethod { return ssh.PublicKeys(k.signer) }

func ParsePrivateKey(text, passphrase string) (*PrivateKey, error) {
	if len(text) > MaxPrivateKeyBytes || len(passphrase) > 4096 {
		return nil, ErrPrivateKey
	}
	data := []byte(strings.TrimSpace(text))
	defer clear(data)
	block, rest := pem.Decode(data)
	if block == nil || len(bytes.TrimSpace(rest)) != 0 || !bytes.HasPrefix(data, []byte("-----BEGIN ")) {
		return nil, ErrPrivateKey
	}
	defer clear(block.Bytes)
	raw, err := ssh.ParseRawPrivateKey(data)
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		if passphrase == "" {
			return nil, ErrPassphraseRequired
		}
		if block.Type == "OPENSSH PRIVATE KEY" {
			if err := checkKeyWorkFactor(block.Bytes); err != nil {
				return nil, err
			}
		}
		pass := []byte(passphrase)
		defer clear(pass)
		raw, err = ssh.ParseRawPrivateKeyWithPassphrase(data, pass)
		if errors.Is(err, x509.IncorrectPasswordError) {
			return nil, ErrPassphraseIncorrect
		}
	}
	if err != nil {
		// Some older EC PEM exporters omit the named curve. Leave key
		// interpretation to x509 and suggest a supported encoding.
		if block.Type == "EC PRIVATE KEY" {
			return nil, ErrECPrivateKey
		}
		return nil, ErrPrivateKey
	}
	return newPrivateKey(raw)
}

func newPrivateKey(raw crypto.PrivateKey) (*PrivateKey, error) {
	switch key := raw.(type) {
	case *rsa.PrivateKey:
		if len(key.Primes) != 2 {
			return nil, ErrPrivateKey
		}
	case *ecdsa.PrivateKey, ed25519.PrivateKey, *ed25519.PrivateKey:
	default:
		return nil, ErrPrivateKey
	}
	signer, err := ssh.NewSignerFromKey(raw)
	if err != nil {
		return nil, ErrPrivateKey
	}
	return &PrivateKey{raw: raw, signer: signer}, nil
}

// OpenSSH carries a caller-controlled bcrypt cost in the file. Check the
// envelope before asking x/crypto/ssh to do any passphrase work.
func checkKeyWorkFactor(data []byte) error {
	const magic = "openssh-key-v1\x00"
	var header struct {
		Cipher, KDF, Options string
		Rest                 []byte `ssh:"rest"`
	}
	var opts struct {
		Salt   string
		Rounds uint32
	}
	if !bytes.HasPrefix(data, []byte(magic)) || ssh.Unmarshal(data[len(magic):], &header) != nil ||
		header.KDF != "bcrypt" || ssh.Unmarshal([]byte(header.Options), &opts) != nil {
		return ErrPrivateKey
	}
	if opts.Rounds > 256 {
		return ErrKeyWorkFactor
	}
	return nil
}

// GenerateKeyCredential explicitly provisions an account before its public
// key can be installed on the host. No host files or settings are changed.
func (a *Access) GenerateKeyCredential(ctx context.Context, userID, deviceID uint64, sshUser string, port uint16) (*CredentialView, error) {
	_, raw, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate SSH key: %w", err)
	}
	key, err := newPrivateKey(raw)
	if err != nil {
		return nil, err
	}
	return a.CreateKeyCredential(ctx, userID, deviceID, sshUser, key, port)
}

// CreateKeyCredential seals one normalized key, never the passphrase.
// Imported keys may only be saved after successful SSH authentication.
func (a *Access) CreateKeyCredential(ctx context.Context, userID, deviceID uint64, sshUser string, key *PrivateKey, port uint16) (*CredentialView, error) {
	sshUser = strings.TrimSpace(sshUser)
	if userID == 0 || deviceID == 0 || sshUser == "" || len(sshUser) > 64 || key == nil || port == 0 {
		return nil, fmt.Errorf("%w: invalid SSH credential", errs.ErrInvalid)
	}
	if secretbox.KeyIsWeak() {
		return nil, ErrKeyStorage
	}
	block, err := ssh.MarshalPrivateKey(key.raw, "")
	if err != nil {
		return nil, ErrPrivateKey
	}
	defer clear(block.Bytes)
	normalized := pem.EncodeToMemory(block)
	defer clear(normalized)
	if len(normalized) > MaxPrivateKeyBytes {
		return nil, ErrPrivateKey
	}
	sealed, err := secretbox.Encrypt(string(normalized))
	if err != nil {
		return nil, fmt.Errorf("encrypt SSH private key: %w", err)
	}
	// Existing password rows use the username as their unique label. Give
	// keys a separate, fixed-width label per SSH user and port.
	id := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", port, sshUser)))
	row := &wsmodel.Credential{
		OngridUserID: userID, DeviceID: deviceID, SSHUser: sshUser, SSHPort: port,
		Label: fmt.Sprintf("key:%x", id[:16]), PrivateKeyCiphertext: &sealed,
		PublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key.signer.PublicKey()))),
	}
	if err := a.repo.CreateCredential(ctx, row); err != nil {
		return nil, err
	}
	return credentialView(row), nil
}
