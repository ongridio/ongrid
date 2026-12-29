package webshell

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestParsePrivateKey(t *testing.T) {
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []any{ed, ec, rsaKey} {
		b, err := ssh.MarshalPrivateKey(key, "")
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(key)
		if err != nil {
			t.Fatal(err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range []*pem.Block{b, {Type: "PRIVATE KEY", Bytes: pkcs8}} {
			got, err := ParsePrivateKey(strings.TrimSpace(string(pem.EncodeToMemory(block))), "")
			if err != nil || ssh.FingerprintSHA256(got.signer.PublicKey()) != ssh.FingerprintSHA256(signer.PublicKey()) {
				t.Fatalf("parse %T (%s): %v", key, block.Type, err)
			}
		}
	}
	der, err := x509.MarshalECPrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePrivateKey(string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})), ""); err != nil {
		t.Fatalf("valid EC PEM: %v", err)
	}
	b, err := ssh.MarshalPrivateKeyWithPassphrase(ed, "", []byte(" passphrase "))
	if err != nil {
		t.Fatal(err)
	}
	encrypted := string(pem.EncodeToMemory(b))
	for _, tc := range []struct {
		data, pass string
		want       error
	}{
		{encrypted, " passphrase ", nil},
		{encrypted, "passphrase", ErrPassphraseIncorrect},
		{encrypted, "", ErrPassphraseRequired},
		{encrypted + encrypted, "", ErrPrivateKey},
		{"ssh-ed25519 invalid", "", ErrPrivateKey},
		{strings.Repeat(" ", MaxPrivateKeyBytes) + encrypted, "", ErrPrivateKey},
	} {
		if _, err := ParsePrivateKey(tc.data, tc.pass); !errors.Is(err, tc.want) {
			t.Fatalf("got %v, want %v", err, tc.want)
		}
	}
	opts := ssh.Marshal(struct {
		Salt   string
		Rounds uint32
	}{"salt", 257})
	header := ssh.Marshal(struct {
		Cipher, KDF string
		Options     []byte
	}{"aes256-ctr", "bcrypt", opts})
	if err := checkKeyWorkFactor(append([]byte("openssh-key-v1\x00"), header...)); err != ErrKeyWorkFactor {
		t.Fatalf("work factor: %v", err)
	}
}
