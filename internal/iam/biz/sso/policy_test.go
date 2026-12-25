package sso

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ongridio/ongrid/internal/iam/model"
)

func TestEmailVerificationClaim(t *testing.T) {
	policy := policyFor(&model.SSOProvider{})
	for _, value := range []any{true, "true"} {
		require.True(t, readProfile(map[string]any{"email_verified": value}, policy).Verified)
	}
	for _, value := range []any{false, "false", nil, 1.0, "1", "yes", "TRUE", " true ", []any{true}, map[string]any{}} {
		require.False(t, readProfile(map[string]any{"email_verified": value}, policy).Verified, "claim: %#v", value)
	}
}

func TestUnverifiedRegistration(t *testing.T) {
	const email = "viewer@example.test"
	for _, tc := range []struct {
		name   string
		policy *model.OIDCPolicy
		email  string
		want   string
	}{
		{"legacy connection", nil, email, "unverified"},
		{"all domains still require verification", &model.OIDCPolicy{AllowAllDomains: true}, email, "unverified"},
		{"missing address", &model.OIDCPolicy{AllowUnverifiedEmail: true, AllowAllDomains: true}, "", "missing_email"},
		{"invalid address", &model.OIDCPolicy{AllowUnverifiedEmail: true, AllowAllDomains: true}, "invalid", "missing_email"},
		{"disallowed domain", &model.OIDCPolicy{AllowUnverifiedEmail: true, AllowedDomains: []string{"example.test"}}, "viewer@sub.example.test", "domain_denied"},
		{"allowed domain", &model.OIDCPolicy{AllowUnverifiedEmail: true, AllowedDomains: []string{"example.test"}}, email, "eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &model.SSOProvider{AutoRegister: true, OrgID: 1, Policy: tc.policy}
			info := readProfile(map[string]any{"email": tc.email}, policyFor(p))
			registration, report := evaluate(p, info, "0123456789abcdef")
			require.Equal(t, tc.want, report.Registration)
			require.False(t, report.Verified)
			require.Equal(t, "#0123456789", report.Identity)
			require.Equal(t, tc.want == "eligible", registration.Account != nil)
		})
	}
}
