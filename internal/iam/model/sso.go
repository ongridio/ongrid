package model

import "time"

// OIDCPolicy is stored with the connection and versioned together with it.
// Nil means the connection predates registration controls.
type OIDCPolicy struct {
	SessionHours    int                `json:"session_hours"`
	AllowedDomains  []string           `json:"allowed_domains"`
	AllowAllDomains bool               `json:"allow_all_domains"`
	EmailClaim      string             `json:"email_claim"`
	VerifiedClaim   string             `json:"verified_claim"`
	NameClaim       string             `json:"name_claim"`
	GroupsClaim     string             `json:"groups_claim"`
	ExtraScopes     []string           `json:"extra_scopes"`
	UserInfo        bool               `json:"userinfo"`
	GroupMappings   []OIDCGroupMapping `json:"group_mappings"`
	RequireGroup    bool               `json:"require_group"`
	// Opt in per provider so existing policies still require verification.
	AllowUnverifiedEmail bool `json:"allow_unverified_email"`
}

type OIDCGroupMapping struct {
	Group string `json:"group"`
	OrgID uint64 `json:"org_id"`
}

// SSOProvider pins the issuer and client ID for the lifetime of a connection.
type SSOProvider struct {
	ID           uint64      `gorm:"primaryKey" json:"id"`
	Name         string      `gorm:"size:96;not null;uniqueIndex" json:"name"`
	Issuer       string      `gorm:"size:1024;not null" json:"issuer"`
	ClientID     string      `gorm:"size:512;not null" json:"client_id"`
	ClientSecret string      `gorm:"type:text;not null" json:"-"`
	RedirectURL  string      `gorm:"size:1024;not null" json:"redirect_url"`
	Enabled      bool        `gorm:"not null" json:"enabled"`
	AutoRegister bool        `gorm:"not null" json:"auto_register"`
	OrgID        uint64      `gorm:"not null" json:"org_id"`
	Policy       *OIDCPolicy `gorm:"type:text;serializer:json" json:"policy"`
	Version      uint64      `gorm:"not null" json:"version"`
	UpdatedAt    time.Time   `json:"-"`
}

func (SSOProvider) TableName() string { return "iam_sso_providers" }

// SubjectKey hashes the case-sensitive OIDC subject independently of DB collation.
type ExternalIdentity struct {
	ID         uint64 `gorm:"primaryKey"`
	ProviderID uint64 `gorm:"not null;uniqueIndex:uidx_sso_subject;uniqueIndex:uidx_sso_owner"`
	SubjectKey string `gorm:"size:64;not null;uniqueIndex:uidx_sso_subject"`
	UserID     uint64 `gorm:"not null;uniqueIndex:uidx_sso_owner;index"`
	Required   bool   `gorm:"not null;default:false"`
	CreatedAt  time.Time
}

func (ExternalIdentity) TableName() string { return "iam_external_identities" }

type OIDCMember struct {
	UserID   uint64 `json:"user_id"`
	Email    string `json:"email"`
	Required bool   `json:"required"`
	Admin    bool   `json:"admin"`
}

type OIDCRegistration struct {
	Account *User
	OrgIDs  []uint64
}

type OIDCResolution struct {
	UserID    uint64
	BindingID uint64
	Created   bool
}

// SSOTransaction is consumed before exchanging the authorization code. The
// PKCE verifier itself lives only in the initiating browser's HttpOnly cookie.
type SSOTransaction struct {
	StateHash       string `gorm:"size:64;primaryKey"`
	VerifierHash    string `gorm:"size:64;not null"`
	Nonce           string `gorm:"size:64;not null"`
	ProviderID      uint64 `gorm:"not null"`
	ProviderVersion uint64 `gorm:"not null"`
	LinkUserID      uint64 `gorm:"not null"`
	// Set only on a short-lived, pending link confirmation.
	SubjectKey string    `gorm:"size:64"`
	ExpiresAt  time.Time `gorm:"not null;index"`
}

func (SSOTransaction) TableName() string { return "iam_sso_transactions" }
