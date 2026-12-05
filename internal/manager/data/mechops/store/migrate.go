// Package store implements the biz/mechops consumer interfaces on GORM and
// owns the mechops_* schema (AutoMigrate + idempotent catalog seeding).
package store

import (
	"fmt"
	"log/slog"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// allModels is the single list auto-migrated at startup (no standalone SQL
// migration files, per AGENTS.md).
func allModels() []any {
	return []any{
		&mechops.ResourceType{},
		&mechops.Site{},
		&mechops.Resource{},
		&mechops.MetricDef{},
		&mechops.CollectProfile{},
		&mechops.CollectTarget{},
		&mechops.StatusCurrent{},
		&mechops.StatusHistory{},
		&mechops.StatusSummary{},
		&mechops.AlertLevel{},
		&mechops.RuleTemplate{},
		&mechops.AlertScope{},
		&mechops.WorkOrder{},
		&mechops.WorkOrderEvent{},
		&mechops.ViewTemplate{},
	}
}

// Migrate creates / patches the 15 mechops_ tables and (when seed is true)
// upserts the built-in catalogs. It never touches existing ongrid tables.
func Migrate(db *gorm.DB, seed bool) error {
	if db == nil {
		return fmt.Errorf("mechops store: nil db")
	}
	if err := db.AutoMigrate(allModels()...); err != nil {
		return fmt.Errorf("mechops automigrate: %w", err)
	}
	if !seed {
		return nil
	}
	if err := seedResourceTypes(db); err != nil {
		return err
	}
	if err := seedMetricDefs(db); err != nil {
		return err
	}
	if err := seedAlertLevels(db); err != nil {
		return err
	}
	if err := seedRuleTemplates(db); err != nil {
		return err
	}
	if err := seedViewTemplates(db); err != nil {
		return err
	}
	return seedCollectProfiles(db)
}

// MigrateFromConfig adapts Migrate to dbx.RunMigrations' signature.
func MigrateFromConfig(seed bool, log *slog.Logger) func(*gorm.DB) error {
	return func(db *gorm.DB) error {
		if err := Migrate(db, seed); err != nil {
			if log != nil {
				log.Error("mechops migrate failed", slog.Any("err", err))
			}
			return err
		}
		if log != nil {
			log.Info("mechops migrate done", slog.Bool("seed", seed))
		}
		return nil
	}
}

// upsertCatalog performs an idempotent upsert that does NOT overwrite
// operator edits: existing rows keep their mutable columns, only rows absent
// by their business key are inserted.
//
// delete_marker is appended to every conflict target because 5.0 requires the
// business unique index to end with it; SQLite validates the ON CONFLICT
// target against a real unique index and rejects a partial column list.
func upsertCatalog(db *gorm.DB, value any, keys []clause.Column) error {
	target := make([]clause.Column, 0, len(keys)+1)
	target = append(target, keys...)
	target = append(target, clause.Column{Name: "delete_marker"})
	return db.Clauses(clause.OnConflict{
		Columns:   target,
		DoNothing: true,
	}).Create(value).Error
}
