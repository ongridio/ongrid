package fixtures

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	auditstore "github.com/ongridio/ongrid/internal/manager/data/audit/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	devicemodel "github.com/ongridio/ongrid/internal/manager/model/device"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

var sqliteSeq atomic.Uint64

// OpenSQLite is the fast SQLite test channel required by SRS 8.3 (v0.9):
// an in-memory database carrying both the mechops schema (Migrate with
// catalog seeding) and the alert_* tables the domain reads through.
//
// Each call gets its own shared-cache memory database, so parallel tests do
// not see each other's rows. The connection pool is pinned to one connection:
// SQLite's shared-cache mode serialises writers anyway, and a single
// connection removes "database table is locked" flakes under -count=N.
//
// The returned *gorm.DB is closed automatically via tb.Cleanup.
func OpenSQLite(tb testing.TB) *gorm.DB {
	tb.Helper()

	dsn := fmt.Sprintf("file:mechops_fixture_%d?mode=memory&cache=shared", sqliteSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		tb.Fatalf("fixtures: open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		tb.Fatalf("fixtures: sqlite handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetConnMaxLifetime(0)

	// The alert module owns alert_*, not mechops. Mirror that split instead of
	// widening the mechops migrator (same shape as store/alert_test.go).
	if err := alertstore.Migrate(db); err != nil {
		tb.Fatalf("fixtures: alert schema: %v", err)
	}
	// Cross-domain tables the mechops domain reads through ports: the audit
	// trail (S-18 denied rows) and the discovery candidates (FR-104 promote).
	if err := auditstore.Migrate(db); err != nil {
		tb.Fatalf("fixtures: audit schema: %v", err)
	}
	if err := db.AutoMigrate(&devicemodel.NetworkDiscoveryCandidate{}); err != nil {
		tb.Fatalf("fixtures: discovery schema: %v", err)
	}
	if err := mechopsdata.Migrate(db, true); err != nil {
		tb.Fatalf("fixtures: mechops migrate: %v", err)
	}

	tb.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// OpenSQLiteUnseeded is OpenSQLite without catalog seeding (#2 / #1 negative
// paths: "空库启动 → 播种" must be observable).
func OpenSQLiteUnseeded(tb testing.TB) *gorm.DB {
	tb.Helper()

	dsn := fmt.Sprintf("file:mechops_fixture_bare_%d?mode=memory&cache=shared", sqliteSeq.Add(1))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		tb.Fatalf("fixtures: open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		tb.Fatalf("fixtures: sqlite handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetConnMaxLifetime(0)

	if err := alertstore.Migrate(db); err != nil {
		tb.Fatalf("fixtures: alert schema: %v", err)
	}
	if err := auditstore.Migrate(db); err != nil {
		tb.Fatalf("fixtures: audit schema: %v", err)
	}
	if err := db.AutoMigrate(&devicemodel.NetworkDiscoveryCandidate{}); err != nil {
		tb.Fatalf("fixtures: discovery schema: %v", err)
	}
	if err := mechopsdata.Migrate(db, false); err != nil {
		tb.Fatalf("fixtures: mechops migrate (no seed): %v", err)
	}

	tb.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// SeededDB is OpenSQLite + Generate(DefaultOptions) + Load, the one-liner the
// acceptance tests start from.
func SeededDB(tb testing.TB) (*gorm.DB, *Dataset) {
	tb.Helper()
	db := OpenSQLite(tb)
	ds := Generate(DefaultOptions())
	if err := ds.Load(db); err != nil {
		tb.Fatalf("fixtures: load: %v", err)
	}
	return db, ds
}

// SeededDBWith is SeededDB with explicit options.
func SeededDBWith(tb testing.TB, opts Options) (*gorm.DB, *Dataset) {
	tb.Helper()
	db := OpenSQLite(tb)
	ds := Generate(opts)
	if err := ds.Load(db); err != nil {
		tb.Fatalf("fixtures: load: %v", err)
	}
	return db, ds
}

// Load writes the whole dataset. It is one transaction: a half-loaded fixture
// would make a failing assertion ambiguous.
func (d *Dataset) Load(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("fixtures: nil db")
	}
	now := d.Options.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	return db.Transaction(func(tx *gorm.DB) error {
		// The 9 catalog rows. Migrate(true) already inserted them from the
		// production seed tables; the fixture rows are only there for the
		// unseeded case and never overwrite the seeded ones.
		for _, rt := range d.ResourceTypes {
			var existing mechops.ResourceType
			err := tx.Where("name = ? AND delete_marker = 0", rt.Name).First(&existing).Error
			switch {
			case err == nil:
				// seeded already — keep the production row untouched
			case errors.Is(err, gorm.ErrRecordNotFound):
				row := *rt
				if err := tx.Create(&row).Error; err != nil {
					return fmt.Errorf("fixtures: resource type %s: %w", rt.Name, err)
				}
			default:
				return fmt.Errorf("fixtures: resource type %s: %w", rt.Name, err)
			}
		}
		if len(d.Sites) > 0 {
			if err := tx.Create(d.Sites).Error; err != nil {
				return fmt.Errorf("fixtures: sites: %w", err)
			}
		}
		if len(d.Resources) > 0 {
			if err := tx.Create(d.Resources).Error; err != nil {
				return fmt.Errorf("fixtures: resources: %w", err)
			}
		}
		if len(d.CollectProfiles) > 0 {
			if err := tx.Create(d.CollectProfiles).Error; err != nil {
				return fmt.Errorf("fixtures: collect profiles: %w", err)
			}
		}
		if len(d.CollectTargets) > 0 {
			if err := tx.Create(d.CollectTargets).Error; err != nil {
				return fmt.Errorf("fixtures: collect targets: %w", err)
			}
		}
		if len(d.StatusCurrent) > 0 {
			if err := tx.Create(d.StatusCurrent).Error; err != nil {
				return fmt.Errorf("fixtures: status current: %w", err)
			}
		}
		if len(d.StatusHistory) > 0 {
			if err := tx.Create(d.StatusHistory).Error; err != nil {
				return fmt.Errorf("fixtures: status history: %w", err)
			}
		}
		if len(d.StatusSummary) > 0 {
			if err := tx.Create(d.StatusSummary).Error; err != nil {
				return fmt.Errorf("fixtures: status summary: %w", err)
			}
		}
		if err := d.loadIncidents(tx); err != nil {
			return err
		}
		if len(d.WorkOrders) > 0 {
			if err := tx.Create(d.WorkOrders).Error; err != nil {
				return fmt.Errorf("fixtures: work orders: %w", err)
			}
		}
		if len(d.Candidates) > 0 {
			if err := tx.Create(d.Candidates).Error; err != nil {
				return fmt.Errorf("fixtures: discovery candidates: %w", err)
			}
		}
		if len(d.WorkOrderEvents) > 0 {
			if err := tx.Create(d.WorkOrderEvents).Error; err != nil {
				return fmt.Errorf("fixtures: work order events: %w", err)
			}
		}
		return nil
	})
}

// loadIncidents writes alert_incidents + mechops_alert_scope + one firing
// alert_events row per incident.
//
// The projection is written directly, not through repo.UpsertScope: the dom
// mapping is fixture data (#33 显式要求「不由被测接口产生」), and going
// through the domain's own write path would make the expected set depend on
// the code under test.
func (d *Dataset) loadIncidents(tx *gorm.DB) error {
	if len(d.Incidents) == 0 {
		return nil
	}
	incidents := make([]*alertmodel.Incident, 0, len(d.Incidents))
	scopes := make([]*mechops.AlertScope, 0, len(d.Incidents))
	events := make([]*alertmodel.Event, 0, len(d.Incidents))

	for _, inc := range d.Incidents {
		resourceID := inc.PrimaryResourceID()
		labels := fmt.Sprintf(`{"resource_id":"%d","mechops_level":"%s","mechops_priority":"%d"}`,
			resourceID, inc.LevelCode, priorityOf(inc.LevelCode))
		incidents = append(incidents, &alertmodel.Incident{
			ID:              inc.ID,
			Title:           inc.RuleName,
			Scope:           "mechops",
			ScopeType:       "resource",
			Rule:            inc.RuleKey,
			RuleName:        inc.RuleName,
			Severity:        inc.Severity,
			Status:          inc.Status,
			Summary:         inc.RuleName,
			Description:     inc.RuleName,
			DedupeKey:       inc.DedupeKey,
			LabelsJSON:      labels,
			AnnotationsJSON: "{}",
			EventCount:      uint64(inc.EventCount),
			FirstFiredAt:    inc.FiredAt,
			LastFiredAt:     inc.FiredAt,
			SourceType:      "custom",
			CreatedAt:       inc.FiredAt,
			UpdatedAt:       inc.FiredAt,
		})
		first := inc.FiredAt
		scopes = append(scopes, &mechops.AlertScope{
			ID:                inc.ID,
			IncidentID:        inc.ID,
			Dom:               inc.Dom,
			SectionCode:       inc.SectionCode,
			SiteCode:          inc.SiteCode,
			PrimaryResourceID: resourceID,
			ResourceType:      inc.Resource.ResourceType,
			Subtype:           inc.Resource.Subtype,
			LevelCode:         inc.LevelCode,
			Priority:          priorityOf(inc.LevelCode),
			Status:            inc.Status,
			FirstFiredAt:      &first,
		})
		msg := "fixture firing"
		events = append(events, &alertmodel.Event{
			ID: inc.ID, IncidentID: inc.ID, EventType: "firing", StatusAfter: inc.Status,
			Severity: inc.Severity, Title: inc.RuleName, Message: &msg,
			ActorType: "system", SnapshotJSON: "{}", Reason: "fixture",
			OccurredAt: inc.FiredAt,
		})
	}

	if err := tx.Create(incidents).Error; err != nil {
		return fmt.Errorf("fixtures: alert incidents: %w", err)
	}
	if err := tx.Create(scopes).Error; err != nil {
		return fmt.Errorf("fixtures: alert scope: %w", err)
	}
	if err := tx.Create(events).Error; err != nil {
		return fmt.Errorf("fixtures: alert events: %w", err)
	}
	return nil
}

func priorityOf(levelCode string) int {
	for _, l := range Levels {
		if l.Code == levelCode {
			return l.Priority
		}
	}
	return 4
}
