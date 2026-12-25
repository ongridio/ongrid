package sso

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/ongridio/ongrid/internal/iam/biz/user"
	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

var (
	ErrPolicy       = errors.New("invalid OIDC registration policy")
	ErrMissingOrg   = errors.New("OIDC registration organization not found")
	ErrRegistration = errors.New("registration not allowed by connection")
	ErrExchange     = errors.New("OIDC code exchange failed")
	ErrUserInfo     = errors.New("invalid UserInfo response")
	domainPattern   = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	scopePattern    = regexp.MustCompile(`^[a-zA-Z0-9._:/-]{1,128}$`)
)

// Connections created before registration controls used all verified domains.
// Only an explicit opt-in can leave domains unrestricted on a new connection.
func policyFor(p *model.SSOProvider) model.OIDCPolicy {
	var policy model.OIDCPolicy
	if p.Policy != nil {
		policy = *p.Policy
	} else {
		policy.AllowAllDomains = p.AutoRegister
	}
	if policy.EmailClaim == "" {
		policy.EmailClaim = "email"
	}
	if policy.SessionHours == 0 {
		policy.SessionHours = model.DefaultOIDCSessionHours
	}
	if policy.VerifiedClaim == "" {
		policy.VerifiedClaim = "email_verified"
	}
	if policy.NameClaim == "" {
		policy.NameClaim = "name"
	}
	if policy.GroupsClaim == "" {
		policy.GroupsClaim = "groups"
	}
	return policy
}

func normalizePolicy(p *model.SSOProvider) error {
	if p.Policy == nil && p.ID == 0 && p.AutoRegister {
		return ErrPolicy
	}
	policy := policyFor(p)
	if policy.SessionHours < 1 || policy.SessionHours > 720 || len(policy.AllowedDomains) > 64 || len(policy.ExtraScopes) > 12 || len(policy.GroupMappings) > 64 {
		return ErrPolicy
	}
	claims := []string{policy.EmailClaim, policy.VerifiedClaim, policy.NameClaim, policy.GroupsClaim}
	for i, key := range claims {
		if len(key) > 256 || strings.ContainsFunc(key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) || slices.Contains(claims[:i], key) {
			return ErrPolicy
		}
	}
	domains := []string{}
	for _, raw := range policy.AllowedDomains {
		d := strings.ToLower(strings.TrimSpace(raw))
		if len(d) > 253 || !domainPattern.MatchString(d) {
			return ErrPolicy
		}
		if !slices.Contains(domains, d) {
			domains = append(domains, d)
		}
	}
	policy.AllowedDomains = domains
	if p.AutoRegister && ((len(domains) == 0) != policy.AllowAllDomains || (policy.RequireGroup && len(policy.GroupMappings) == 0)) {
		return ErrPolicy
	}
	for i, rule := range policy.GroupMappings {
		rule.Group = strings.TrimSpace(rule.Group)
		if rule.Group == "" || utf8.RuneCountInString(rule.Group) > 256 || strings.ContainsFunc(rule.Group, unicode.IsControl) || rule.OrgID == 0 || slices.Contains(policy.GroupMappings[:i], rule) {
			return ErrPolicy
		}
		policy.GroupMappings[i] = rule
	}
	extra := []string{}
	for _, scope := range policy.ExtraScopes {
		if !scopePattern.MatchString(scope) || scope == "offline_access" {
			return ErrPolicy
		}
		if !slices.Contains([]string{"openid", "email", "profile"}, scope) && !slices.Contains(extra, scope) {
			extra = append(extra, scope)
		}
	}
	policy.ExtraScopes = extra
	p.Policy = &policy
	return nil
}

// configuredOrgIDs includes the default and all distinct mapping targets.
func configuredOrgIDs(p *model.SSOProvider) []uint64 {
	ids := []uint64{p.OrgID}
	for _, mapping := range p.Policy.GroupMappings {
		if !slices.Contains(ids, mapping.OrgID) {
			ids = append(ids, mapping.OrgID)
		}
	}
	return ids
}

type profile struct {
	Email        string
	Verified     bool
	Name         string
	Groups       []string
	FromUserInfo bool
}

// Read exact top-level claim names, including URI-namespaced keys.
func readProfile(claims map[string]any, policy model.OIDCPolicy) profile {
	var out profile
	out.Email, _ = claims[policy.EmailClaim].(string)
	// Some providers serialize boolean claims as strings.
	switch claims[policy.VerifiedClaim] {
	case true, "true":
		out.Verified = true
	}
	out.Name, _ = claims[policy.NameClaim].(string)
	switch raw := claims[policy.GroupsClaim].(type) {
	case []any:
		for _, value := range raw {
			if group, ok := value.(string); ok && group != "" {
				out.Groups = append(out.Groups, group)
			}
		}
	case string:
		if raw != "" {
			out.Groups = []string{raw}
		}
	}
	return out
}

func resolveProfile(ctx context.Context, provider *oidc.Provider, token *oauth2.Token, sub string, claims map[string]any, policy model.OIDCPolicy) (profile, error) {
	out := readProfile(claims, policy)
	_, hasVerified := claims[policy.VerifiedClaim]
	_, hasGroups := claims[policy.GroupsClaim]
	needsVerification := !policy.AllowUnverifiedEmail && !hasVerified
	if !policy.UserInfo || (out.Email != "" && !needsVerification && out.Name != "" && (len(policy.GroupMappings) == 0 || hasGroups)) {
		return out, nil
	}
	info, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
	if err != nil || info.Subject != sub {
		return profile{}, ErrUserInfo
	}
	var fields map[string]any
	if err := info.Claims(&fields); err != nil {
		return profile{}, ErrUserInfo
	}
	other := readProfile(fields, policy)
	// Never borrow verification from a different address, or override an
	// explicit negative verification in the ID token.
	if out.Email == "" {
		out.Email = other.Email
		out.Verified = other.Verified && (!hasVerified || out.Verified)
	} else if !hasVerified && strings.EqualFold(out.Email, other.Email) {
		out.Verified = other.Verified
	}
	if out.Name == "" {
		out.Name = other.Name
	}
	if !hasGroups {
		out.Groups = other.Groups
	}
	out.FromUserInfo = true
	return out, nil
}

type TestReport struct {
	Provider     string   `json:"provider"`
	Identity     string   `json:"identity"`
	Verified     bool     `json:"verified"`
	HasName      bool     `json:"has_name"`
	FromUserInfo bool     `json:"from_userinfo"`
	GroupCount   int      `json:"group_count"`
	OrgIDs       []uint64 `json:"org_ids"`
	Registration string   `json:"registration"`
}

// evaluate is shared by the no-write connection test and actual JIT. These
// rules choose initial memberships only. Existing grants are always local.
func evaluate(p *model.SSOProvider, info profile, subjectKey string) (model.OIDCRegistration, TestReport) {
	report := TestReport{Provider: p.Name, Identity: "#" + subjectKey[:10], Verified: info.Verified, HasName: strings.TrimSpace(info.Name) != "", FromUserInfo: info.FromUserInfo, GroupCount: len(info.Groups), OrgIDs: []uint64{}}
	candidate := user.NewSSOViewer(info.Email, info.Name)
	var domain string
	if candidate != nil {
		local, d, _ := strings.Cut(candidate.Email, "@")
		domain = d
		if info.Verified {
			report.Identity = local[:1] + "***@" + d
		}
	}
	policy := policyFor(p)
	var registration model.OIDCRegistration
	switch {
	case !p.AutoRegister:
		report.Registration = "disabled"
	case candidate == nil:
		report.Registration = "missing_email"
	case !info.Verified && !policy.AllowUnverifiedEmail:
		report.Registration = "unverified"
	case !policy.AllowAllDomains && !slices.Contains(policy.AllowedDomains, domain):
		report.Registration = "domain_denied"
	default:
		for _, rule := range policy.GroupMappings {
			if slices.Contains(info.Groups, rule.Group) && !slices.Contains(report.OrgIDs, rule.OrgID) {
				report.OrgIDs = append(report.OrgIDs, rule.OrgID)
			}
		}
		if len(report.OrgIDs) == 0 {
			if policy.RequireGroup {
				report.Registration = "group_denied"
				return registration, report
			}
			report.OrgIDs = append(report.OrgIDs, p.OrgID)
		}
		report.Registration = "eligible"
		registration = model.OIDCRegistration{Account: candidate, OrgIDs: report.OrgIDs}
	}
	return registration, report
}

func (u *Usecase) Members(ctx context.Context, id uint64) ([]model.OIDCMember, error) {
	return u.repo.Members(ctx, id)
}
func (u *Usecase) SetRequired(ctx context.Context, providerID, userID uint64, required bool) error {
	if userID == 0 || providerID == 0 {
		return errs.ErrInvalid
	}
	return u.repo.SetRequired(ctx, providerID, userID, required)
}
func (u *Usecase) PasswordAllowed(ctx context.Context, uid uint64) (bool, error) {
	err := u.repo.AuthorizeSession(ctx, uid, 0)
	if errors.Is(err, errs.ErrForbidden) {
		return false, nil
	}
	return err == nil, err
}
