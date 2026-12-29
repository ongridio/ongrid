// Package auth signs and verifies JWTs and exposes an HTTP middleware that
// writes tenantctx.Tenant onto the request context.
//
// The signer verifies signed claims. The injected session validator checks
// revocation separately, without importing IAM into this package.
package auth

import (
	"context"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Claims is the JWT payload used by ongrid. It embeds RegisteredClaims so
// standard fields (exp, iat, sub, ...) are signed too.
//
// IsSuperuser is the system-administrator flag (independent of Role and
// org memberships). When true, the manager's authz middleware short-
// circuits casbin entirely. Old tokens without this field decode with
// IsSuperuser=false; they keep working through the legacy Role=="admin"
// fallback in the middleware.
type Claims struct {
	Use           string `json:"token_use"`
	SessionID     string `json:"sid,omitempty"`
	UserID        uint64 `json:"user_id"`
	Email         string `json:"email,omitempty"`
	Role          string `json:"role"`
	IsSuperuser   bool   `json:"is_superuser,omitempty"`
	OIDCBindingID uint64 `json:"oidc_binding_id,omitempty"`
	jwt.RegisteredClaims
}

// Signer issues and verifies ongrid JWTs.
type Signer struct {
	sessions   SessionValidator
	secret     []byte
	accessTTL  time.Duration
	refreshTTL time.Duration
}

type SessionValidator interface {
	CheckSession(ctx context.Context, id string, userID uint64) error
}

// SetSessionValidator is called once at bootstrap, before serving requests.
func (s *Signer) SetSessionValidator(v SessionValidator) { s.sessions = v }

// NewSigner builds a Signer. secret must be non-empty at runtime; MVP allows
// a dev default from config for local use.
func NewSigner(secret string, accessTTL, refreshTTL time.Duration) *Signer {
	return &Signer{
		secret:     []byte(secret),
		accessTTL:  accessTTL,
		refreshTTL: refreshTTL,
	}
}

// AccessTTL exposes the configured access-token lifetime so service handlers
// can report expires_in to clients without guessing.
func (s *Signer) AccessTTL() time.Duration { return s.accessTTL }

// RefreshTTL exposes the configured refresh-token lifetime.
func (s *Signer) RefreshTTL() time.Duration { return s.refreshTTL }

// SignAccess respects the shorter of the access TTL and the session deadline.
func (s *Signer) SignAccess(c Claims) (string, error) {
	return s.sign(c, s.accessTTL, "access")
}

// SignRefresh issues a long-lived refresh token.
func (s *Signer) SignRefresh(c Claims) (string, error) {
	return s.sign(c, s.refreshTTL, "refresh")
}

// SignWithTTL issues a token with a caller-supplied ttl. This is used for
// short-lived internal tickets such as authenticated reverse-proxy hops.
func (s *Signer) SignWithTTL(c Claims, ttl time.Duration) (string, error) {
	return s.sign(c, ttl, "ticket")
}

func (s *Signer) sign(c Claims, ttl time.Duration, use string) (string, error) {
	now := time.Now()
	c.Use = use
	c.RegisteredClaims.IssuedAt = jwt.NewNumericDate(now)
	if c.ExpiresAt == nil || c.ExpiresAt.Time.After(now.Add(ttl)) {
		c.ExpiresAt = jwt.NewNumericDate(now.Add(ttl))
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, c)
	return tok.SignedString(s.secret)
}

func (s *Signer) VerifyAccess(ctx context.Context, token string) (*Claims, error) {
	return s.verifySession(ctx, token, "access")
}

func (s *Signer) VerifyTicket(ctx context.Context, token string) (*Claims, error) {
	return s.verifySession(ctx, token, "ticket")
}

func (s *Signer) verifySession(ctx context.Context, token, use string) (*Claims, error) {
	c, err := s.verify(token, use)
	if err != nil {
		return nil, err
	}
	if s.sessions != nil {
		if c.SessionID == "" {
			return nil, errors.New("missing session")
		}
		if err := s.sessions.CheckSession(ctx, c.SessionID, c.UserID); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Refresh consumption is checked atomically by the store during rotation.
func (s *Signer) VerifyRefresh(token string) (*Claims, error) {
	c, err := s.verify(token, "refresh")
	if err != nil || c.SessionID == "" || c.ID == "" {
		return nil, errors.New("invalid refresh token")
	}
	return c, nil
}

func (s *Signer) verify(token, use string) (*Claims, error) {
	var c Claims
	t, err := jwt.ParseWithClaims(token, &c, func(t *jwt.Token) (any, error) {
		return s.secret, nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil {
		return nil, err
	}
	if !t.Valid || c.Use != use || c.UserID == 0 {
		return nil, errors.New("invalid token")
	}
	return &c, nil
}
