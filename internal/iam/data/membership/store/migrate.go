// Package store is the GORM-backed data layer for org memberships.
package store

import (
	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/iam/model"
)

// Migrate brings the org_memberships schema up to date.
//
// The CHECK-constraint upgrade runs first: it must inspect the constraint the
// table was born with, because AutoMigrate neither diffs nor rewrites CHECK
// constraints. On a fresh database it is a no-op that leaves table creation to
// AutoMigrate, which then uses the model's current tag.
func Migrate(db *gorm.DB) error {
	if err := upgradeRoleCheckConstraint(db); err != nil {
		return err
	}
	return db.AutoMigrate(&model.OrgMembership{})
}
