// Package store is the GORM-backed data layer for org memberships.
package store

import (
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/ongridio/ongrid/internal/iam/model"
)

// Migrate records the initial schema before creating the membership table.
// A restart between DDL and bootstrap must not lose a pending backfill.
func Migrate(db *gorm.DB) error {
	if err := db.AutoMigrate(&model.MembershipBootstrap{}); err != nil {
		return err
	}
	// HasTable returns false on metadata errors. Abort instead of treating
	// an unreadable database as a new installation.
	tables, err := db.Migrator().GetTables()
	if err != nil {
		return err
	}
	state := model.MembershipBootstrap{
		ID:      1,
		Pending: !slices.Contains(tables, (model.OrgMembership{}).TableName()),
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&state).Error; err != nil {
		return err
	}
	return db.AutoMigrate(&model.OrgMembership{})
}
