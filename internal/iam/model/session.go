package model

import "time"

const DefaultOIDCSessionHours = 24

// LoginSession stores one interactive login. The refresh token itself and
// provider tokens are never stored. Revocation deletes the row permanently.
type LoginSession struct {
	ID            string     `gorm:"size:32;primaryKey" json:"id"`
	UserID        uint64     `gorm:"not null;index" json:"-"`
	BindingID     uint64     `gorm:"not null;index" json:"-"`
	ProviderID    uint64     `gorm:"not null;index" json:"provider_id,omitempty"`
	Provider      string     `gorm:"size:96" json:"provider,omitempty"`
	RefreshDigest string     `gorm:"size:64;not null" json:"-"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     time.Time  `gorm:"not null;index" json:"expires_at"`
	LimitAt       *time.Time `json:"-"`
	Current       bool       `gorm:"-" json:"current"`
}

func (LoginSession) TableName() string { return "iam_login_sessions" }
