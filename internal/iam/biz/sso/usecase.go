// Package sso verifies OpenID Connect identities before resolving a local account.
package sso

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/secretbox"
	"golang.org/x/oauth2"
)

const LoginTTL = 5 * time.Minute

var ErrProvider = errors.New("identity provider unavailable")
var ErrProviderEnabled = fmt.Errorf("%w: provider is enabled", errs.ErrConflict)
var ErrProviderLinked = fmt.Errorf("%w: provider has linked accounts", errs.ErrConflict)

type Repo interface {
	Sessions(context.Context, uint64) ([]model.LoginSession, error)
	Revoke(context.Context, uint64, string) error
	Providers(context.Context, bool) ([]model.SSOProvider, error)
	Provider(context.Context, uint64) (*model.SSOProvider, error)
	Save(context.Context, *model.SSOProvider) error
	DeleteProvider(ctx context.Context, id, version uint64) error
	RegistrationOrgsExist(context.Context, []uint64) (bool, error)
	Start(context.Context, *model.SSOTransaction) error
	Consume(context.Context, string, string, uint64) (*model.SSOTransaction, error)
	// For sign-in, nil registration only resolves existing identities.
	Resolve(context.Context, *model.SSOTransaction, string, *model.OIDCRegistration) (model.OIDCResolution, error)
	AuthorizeSession(context.Context, uint64, uint64) error
	Members(context.Context, uint64) ([]model.OIDCMember, error)
	SetRequired(context.Context, uint64, uint64, bool) error
	Bindings(context.Context, uint64) ([]model.ExternalIdentity, error)
	Unlink(context.Context, uint64, uint64) error
}

type Memberships interface {
	SyncMembership(context.Context, uint64, uint64, string) error
}

type Usecase struct {
	repo        Repo
	memberships Memberships
	client      *http.Client
}

func New(repo Repo, memberships Memberships) *Usecase {
	return &Usecase{repo: repo, memberships: memberships, client: &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (u *Usecase) Providers(ctx context.Context, enabledOnly bool) ([]model.SSOProvider, error) {
	return u.repo.Providers(ctx, enabledOnly)
}

func (u *Usecase) DeleteProvider(ctx context.Context, id, version uint64) error {
	if id == 0 || version == 0 {
		return errs.ErrInvalid
	}
	return u.repo.DeleteProvider(ctx, id, version)
}

func (u *Usecase) Sessions(ctx context.Context, userID uint64) ([]model.LoginSession, error) {
	return u.repo.Sessions(ctx, userID)
}

func (u *Usecase) Revoke(ctx context.Context, userID uint64, id string) error {
	return u.repo.Revoke(ctx, userID, id)
}

func (u *Usecase) Bindings(ctx context.Context, userID uint64) ([]model.ExternalIdentity, error) {
	return u.repo.Bindings(ctx, userID)
}

func (u *Usecase) Unlink(ctx context.Context, userID, providerID uint64) error {
	return u.repo.Unlink(ctx, userID, providerID)
}

func safeEndpoint(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return false
	}
	host := parsed.Hostname()
	return parsed.Scheme == "https" || (parsed.Scheme == "http" && (host == "127.0.0.1" || host == "localhost" || host == "::1"))
}

func (u *Usecase) Save(ctx context.Context, p *model.SSOProvider, secret string) error {
	p.Name = strings.TrimSpace(p.Name)
	p.Issuer = strings.TrimSpace(p.Issuer)
	p.ClientID = strings.TrimSpace(p.ClientID)
	if p.Name == "" || utf8.RuneCountInString(p.Name) > 96 || len(p.Issuer) > 1024 || len(p.RedirectURL) > 1024 ||
		p.ClientID == "" || len(p.ClientID) > 512 || len(secret) > 4096 || !safeEndpoint(p.Issuer) || strings.Contains(p.Issuer, "?") ||
		!safeEndpoint(p.RedirectURL) || p.AutoRegister && p.OrgID == 0 {
		return errs.ErrInvalid
	}
	redirect, err := url.Parse(p.RedirectURL)
	if err != nil || redirect.EscapedPath() != "/login/oidc" || redirect.RawQuery != "" || redirect.ForceQuery {
		return errs.ErrInvalid
	}
	if p.ID != 0 {
		current, err := u.repo.Provider(ctx, p.ID)
		if err != nil {
			return err
		}
		if current.Issuer != p.Issuer || current.ClientID != p.ClientID || current.Version != p.Version {
			return errs.ErrConflict
		}
		p.ClientSecret = current.ClientSecret
		if p.Policy == nil {
			p.Policy = current.Policy
			if p.Policy == nil && p.AutoRegister && !current.AutoRegister {
				return ErrPolicy
			}
		}
	}
	if err := normalizePolicy(p); err != nil {
		return err
	}
	if secret != "" {
		if secretbox.KeyIsWeak() {
			return errs.ErrNotWiredYet
		}
		p.ClientSecret, err = secretbox.Encrypt(secret)
		if err != nil {
			return err
		}
	}
	if p.ClientSecret == "" {
		return errs.ErrInvalid
	}
	if p.Enabled {
		// Validate the effective policy, including mappings inherited on update.
		if p.AutoRegister {
			ok, err := u.repo.RegistrationOrgsExist(ctx, configuredOrgIDs(p))
			if err != nil {
				return err
			}
			if !ok {
				return ErrMissingOrg
			}
		}
		if _, err := u.discover(ctx, p); err != nil {
			return err
		}
	}
	return u.repo.Save(ctx, p)
}

func (u *Usecase) discover(ctx context.Context, p *model.SSOProvider) (*oidc.Provider, error) {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, u.client), p.Issuer)
	if err != nil {
		return nil, ErrProvider
	}
	var metadata struct {
		Keys string `json:"jwks_uri"`
	}
	endpoint := provider.Endpoint()
	if provider.Claims(&metadata) != nil {
		return nil, ErrProvider
	}
	endpoints := []string{metadata.Keys, endpoint.AuthURL, endpoint.TokenURL}
	if policyFor(p).UserInfo {
		endpoints = append(endpoints, provider.UserInfoEndpoint())
	}
	for _, raw := range endpoints {
		if !safeEndpoint(raw) || (strings.HasPrefix(strings.ToLower(p.Issuer), "https://") && !strings.HasPrefix(strings.ToLower(raw), "https://")) {
			return nil, ErrProvider
		}
	}
	return provider, nil
}

func oauthConfig(p *model.SSOProvider, provider *oidc.Provider) oauth2.Config {
	scopes := append([]string{oidc.ScopeOpenID, "profile", "email"}, policyFor(p).ExtraScopes...)
	return oauth2.Config{ClientID: p.ClientID, RedirectURL: p.RedirectURL, Endpoint: provider.Endpoint(), Scopes: scopes}
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

type StartResult struct {
	URL      string
	State    string
	Verifier string
	Secure   bool
}

type Flow struct {
	UserID    uint64 // zero for public sign-in, current user for linking and testing
	SessionID string
	Test      bool
}

func (f Flow) valid() bool {
	if f.UserID == 0 {
		return !f.Test && f.SessionID == ""
	}
	return f.SessionID != ""
}

// A refresh keeps the session ID. A new login, even as the same user, cannot
// resume a pending test or link after sign-out or session revocation.
func (f Flow) stateHash(state string) string {
	if f.UserID == 0 {
		return digest(state)
	}
	if f.Test {
		return digest("test:" + f.SessionID + ":" + state)
	}
	return digest("link:" + f.SessionID + ":" + state)
}

func (u *Usecase) Start(ctx context.Context, id uint64, flow Flow) (*StartResult, error) {
	p, err := u.repo.Provider(ctx, id)
	if err != nil {
		return nil, err
	}
	if (!p.Enabled && !flow.Test) || !flow.valid() {
		return nil, errs.ErrForbidden
	}
	provider, err := u.discover(ctx, p)
	if err != nil {
		return nil, err
	}
	state, verifier, nonce := oauth2.GenerateVerifier(), oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	tx := &model.SSOTransaction{StateHash: flow.stateHash(state), VerifierHash: digest(verifier), Nonce: nonce,
		ProviderID: id, ProviderVersion: p.Version, LinkUserID: flow.UserID, ExpiresAt: time.Now().Add(LoginTTL)}
	if err := u.repo.Start(ctx, tx); err != nil {
		return nil, err
	}
	config := oauthConfig(p, provider)
	redirect := config.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
	return &StartResult{URL: redirect, State: state, Verifier: verifier, Secure: strings.HasPrefix(strings.ToLower(p.RedirectURL), "https://")}, nil
}

type Result struct {
	ProviderID uint64      `json:"-"`
	UserID     uint64      `json:"-"`
	BindingID  uint64      `json:"-"`
	Test       *TestReport `json:"-"`
	Provider   string      `json:"provider"`
	Identity   string      `json:"identity"`
}

// Complete binds the callback to both the originating browser and purpose.
// Only the local account determines privileges, including for returning users.
func (u *Usecase) Complete(ctx context.Context, state, verifier, code, issuer string, flow Flow) (result *Result, failure error) {
	if state == "" || verifier == "" || code == "" || !flow.valid() {
		return nil, errs.ErrUnauthorized
	}
	tx, err := u.repo.Consume(ctx, flow.stateHash(state), digest(verifier), flow.UserID)
	if err != nil {
		return nil, err
	}
	p, err := u.repo.Provider(ctx, tx.ProviderID)
	if err != nil {
		return nil, err
	}
	// On failure retain only trusted connection metadata for audit.
	defer func() {
		if failure != nil {
			result = &Result{ProviderID: p.ID, Provider: p.Name}
		}
	}()
	if (!p.Enabled && !flow.Test) || (flow.Test && flow.UserID == 0) || tx.ProviderVersion != p.Version {
		return nil, errs.ErrForbidden
	}
	provider, err := u.discover(ctx, p)
	if err != nil {
		return nil, err
	}
	config := oauthConfig(p, provider)
	var metadata struct {
		RequiresIssuer bool `json:"authorization_response_iss_parameter_supported"`
	}
	if provider.Claims(&metadata) != nil || ((metadata.RequiresIssuer || issuer != "") && issuer != p.Issuer) {
		return nil, errs.ErrUnauthorized
	}
	config.ClientSecret, err = secretbox.Decrypt(p.ClientSecret)
	if err != nil {
		return nil, ErrProvider
	}
	ctx = oidc.ClientContext(ctx, u.client)
	token, err := config.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		if flow.Test {
			return nil, ErrExchange
		}
		return nil, errs.ErrUnauthorized
	}
	raw, _ := token.Extra("id_token").(string)
	idToken, err := provider.VerifierContext(ctx, &oidc.Config{ClientID: p.ClientID}).Verify(ctx, raw)
	if err != nil || idToken.Issuer != p.Issuer || idToken.Subject == "" || idToken.Nonce != tx.Nonce ||
		idToken.IssuedAt.IsZero() || idToken.IssuedAt.After(time.Now().Add(time.Minute)) {
		return nil, errs.ErrUnauthorized
	}
	var fields map[string]any
	if idToken.Claims(&fields) != nil {
		return nil, errs.ErrUnauthorized
	}
	azp, present := fields["azp"]
	if (len(idToken.Audience) > 1 || present) && azp != p.ClientID {
		return nil, errs.ErrUnauthorized
	}
	if idToken.AccessTokenHash != "" && idToken.VerifyAccessToken(token.AccessToken) != nil {
		return nil, errs.ErrUnauthorized
	}
	subjectKey := digest(idToken.Subject)
	policy := policyFor(p)
	if flow.UserID == 0 && policy.UserInfo {
		// Only new accounts need registration claims. Finish the lookup before
		// any UserInfo I/O, then recheck the provider and binding on creation.
		existing, err := u.repo.Resolve(ctx, tx, subjectKey, nil)
		if err == nil {
			return loginResult(p, existing), nil
		}
		if !errors.Is(err, errs.ErrNotFound) {
			return nil, err
		}
	}
	info, err := resolveProfile(ctx, provider, token, idToken.Subject, fields, policy)
	if err != nil {
		return nil, err
	}
	registration, report := evaluate(p, info, subjectKey)
	if flow.Test {
		if report.Registration == "eligible" {
			ok, err := u.repo.RegistrationOrgsExist(ctx, registration.OrgIDs)
			if err != nil {
				return nil, err
			}
			if !ok {
				report.Registration = "missing_organization"
				report.OrgIDs = []uint64{}
			}
		}
		return &Result{Test: &report}, nil
	}
	if flow.UserID != 0 {
		// Keep the verified subject server-side. The original authorization
		// cannot be replayed as a confirmation or exchanged for a session.
		tx.StateHash, tx.SubjectKey, tx.Nonce = flow.stateHash("confirm:"+state), subjectKey, ""
		if expiry := time.Now().Add(90 * time.Second); expiry.Before(tx.ExpiresAt) {
			tx.ExpiresAt = expiry
		}
		if err := u.repo.Start(ctx, tx); err != nil {
			return nil, err
		}
		return &Result{Provider: p.Name, Identity: report.Identity}, nil
	}
	resolved, err := u.repo.Resolve(ctx, tx, subjectKey, &registration)
	if err != nil {
		if errors.Is(err, errs.ErrForbidden) && (report.Registration == "domain_denied" || report.Registration == "group_denied") {
			return nil, ErrRegistration
		}
		return nil, err
	}
	if resolved.Created {
		for _, orgID := range registration.OrgIDs {
			if err := u.memberships.SyncMembership(ctx, resolved.UserID, orgID, model.MembershipRoleViewer); err != nil {
				return nil, err
			}
		}
	}
	return loginResult(p, resolved), nil
}

func loginResult(p *model.SSOProvider, resolved model.OIDCResolution) *Result {
	return &Result{UserID: resolved.UserID, BindingID: resolved.BindingID, ProviderID: p.ID, Provider: p.Name}
}

func (u *Usecase) ConfirmLink(ctx context.Context, state, verifier string, flow Flow) error {
	if !flow.valid() || flow.UserID == 0 || flow.Test {
		return errs.ErrForbidden
	}
	tx, err := u.repo.Consume(ctx, flow.stateHash("confirm:"+state), digest(verifier), flow.UserID)
	if err != nil {
		return err
	}
	if tx.SubjectKey == "" {
		return errs.ErrUnauthorized
	}
	_, err = u.repo.Resolve(ctx, tx, tx.SubjectKey, nil)
	return err
}
