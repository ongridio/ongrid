package store

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/ongridio/ongrid/internal/iam/model"
)

// legacyRoleCheck is the constraint an already deployed database carries: it
// was written by the model before mechops_section existed, and AutoMigrate
// never rewrites it.
const legacyRoleCheck = "CHECK (role IN ('org_admin','member','viewer'))"

// legacyMembershipDDL recreates the pre-change table. It is byte-for-byte what
// GORM emitted for the old model tag (column order, quoting and the
// table-level CONSTRAINT clause), so the test exercises the real upgrade path
// rather than a hand-written approximation.
const legacyMembershipDDL = "CREATE TABLE `org_memberships` (" +
	"`id` integer PRIMARY KEY AUTOINCREMENT," +
	"`user_id` integer NOT NULL," +
	"`org_id` integer NOT NULL," +
	"`role` text NOT NULL," +
	"`created_at` datetime," +
	"`updated_at` datetime," +
	"CONSTRAINT `chk_org_memberships_role` " + legacyRoleCheck + ")"

// TestMigrateUpgradesRoleConstraintSQLite is the acceptance test for upgraded
// installations: a table born with the three-value CHECK must accept
// mechops_section after Migrate, without losing rows or the unique index.
func TestMigrateUpgradesRoleConstraintSQLite(t *testing.T) {
	db := openSQLite(t)
	seedLegacyMemberships(t, db)
	verified := countRows(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	assertRoleCheckUpgraded(t, db, "sqlite")

	// (1) rows preserved, in place.
	if got := countRows(t, db); got != verified {
		t.Fatalf("rows after migration = %d, want %d", got, verified)
	}
	var admin model.OrgMembership
	if err := db.Where("user_id = ? AND org_id = ?", 1, 1).First(&admin).Error; err != nil {
		t.Fatalf("reload legacy org_admin row: %v", err)
	}
	if admin.Role != model.MembershipRoleAdmin {
		t.Fatalf("legacy row role = %q, want %q", admin.Role, model.MembershipRoleAdmin)
	}

	// (2) unique index survived (recreateTable drops indexes).
	if !db.Migrator().HasIndex(&model.OrgMembership{}, "idx_user_org") {
		t.Fatal("idx_user_org is missing after the table rebuild")
	}
	dup := model.OrgMembership{UserID: 1, OrgID: 1, Role: model.MembershipRoleViewer}
	if err := db.Create(&dup).Error; err == nil {
		t.Fatal("duplicate (user_id, org_id) accepted: the unique index was not restored")
	}

	// (3) the whole point: the S role now persists.
	if err := db.Create(&model.OrgMembership{
		UserID: 42, OrgID: 7, Role: model.MembershipRoleMechopsSection,
	}).Error; err != nil {
		t.Fatalf("insert mechops_section after migration: %v", err)
	}

	// (4) a violation is still rejected — the constraint was widened, not dropped.
	if err := db.Create(&model.OrgMembership{UserID: 43, OrgID: 7, Role: "garbage"}).Error; err == nil {
		t.Fatal("garbage role accepted after migration: the CHECK constraint was dropped")
	}

	// (5) AUTOINCREMENT continues past the copied ids.
	var last model.OrgMembership
	if err := db.Order("id desc").First(&last).Error; err != nil {
		t.Fatalf("load last row: %v", err)
	}
	if last.ID <= uint64(verified) {
		t.Fatalf("new row id = %d, want > %d (sqlite_sequence lost in the rebuild)", last.ID, verified)
	}
}

// TestMigrateRoleConstraintIsIdempotent runs Migrate twice: the second pass must
// be a no-op (same constraint text, same rows, no error).
func TestMigrateRoleConstraintIsIdempotent(t *testing.T) {
	db := openSQLite(t)
	seedLegacyMemberships(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}
	first, found, err := currentRoleCheck(db, "sqlite")
	if err != nil || !found {
		t.Fatalf("read constraint after first migrate: found=%v err=%v", found, err)
	}
	rowsAfterFirst := countRows(t, db)

	for i := 0; i < 2; i++ {
		if err := Migrate(db); err != nil {
			t.Fatalf("re-run Migrate #%d: %v", i+2, err)
		}
	}
	second, found, err := currentRoleCheck(db, "sqlite")
	if err != nil || !found {
		t.Fatalf("read constraint after re-runs: found=%v err=%v", found, err)
	}
	if second != first {
		t.Fatalf("constraint changed on a no-op run:\n first = %s\nsecond = %s", first, second)
	}
	if got := countRows(t, db); got != rowsAfterFirst {
		t.Fatalf("rows after idempotent runs = %d, want %d", got, rowsAfterFirst)
	}
	if !strings.Contains(strings.ToLower(first.Clause), requiredRoleValue) {
		t.Fatalf("constraint %q does not admit %s", first, requiredRoleValue)
	}
}

// TestMigrateRoleConstraintFreshDatabase covers the fresh-install path: no table
// at all, so the upgrade is skipped and AutoMigrate creates the current schema.
func TestMigrateRoleConstraintFreshDatabase(t *testing.T) {
	db := openSQLite(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate on empty database: %v", err)
	}
	assertRoleCheckUpgraded(t, db, "sqlite")
	if !db.Migrator().HasIndex(&model.OrgMembership{}, "idx_user_org") {
		t.Fatal("idx_user_org missing on a freshly migrated database")
	}
	if err := db.Create(&model.OrgMembership{
		UserID: 7, OrgID: 7, Role: model.MembershipRoleMechopsSection,
	}).Error; err != nil {
		t.Fatalf("insert mechops_section on a fresh database: %v", err)
	}
}

// TestMigrateRoleConstraintRefusesLargeTable pins the safety valve: above
// maxRoleCheckRows the migration must fail loudly with the row count instead of
// rebuilding a huge table (and must leave the old constraint in place).
func TestMigrateRoleConstraintRefusesLargeTable(t *testing.T) {
	db := openSQLite(t)
	seedLegacyMemberships(t, db)
	// Bulk-fill past the cap without a per-row insert loop.
	fill := fmt.Sprintf(`WITH RECURSIVE seq(n) AS (
		SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d)
	INSERT INTO org_memberships (user_id, org_id, role)
	SELECT 1000 + n, 1000, 'member' FROM seq`, maxRoleCheckRows+1)
	if err := db.Exec(fill).Error; err != nil {
		t.Fatalf("bulk fill: %v", err)
	}

	err := Migrate(db)
	if err == nil {
		t.Fatal("Migrate accepted a table above the rebuild cap")
	}
	if !strings.Contains(err.Error(), fmt.Sprint(maxRoleCheckRows)) {
		t.Fatalf("error does not mention the cap: %v", err)
	}
	// Fail-loud must not be fail-destructive: the old constraint is still there.
	check, found, cerr := currentRoleCheck(db, "sqlite")
	if cerr != nil || !found {
		t.Fatalf("read constraint after refusal: found=%v err=%v", found, cerr)
	}
	if strings.Contains(strings.ToLower(check.Clause), requiredRoleValue) {
		t.Fatalf("constraint was upgraded despite the refusal: %s", check)
	}
	if got := countRows(t, db); got < maxRoleCheckRows {
		t.Fatalf("rows after refusal = %d, want >= %d", got, maxRoleCheckRows)
	}
}

// TestMigrateUpgradesRoleConstraintMySQL mirrors the SQLite upgrade against a
// real MySQL server. It skips (never silently passes) when no server is
// configured.
func TestMigrateUpgradesRoleConstraintMySQL(t *testing.T) {
	dsn := os.Getenv("ONGRID_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set ONGRID_TEST_MYSQL_DSN to run the MySQL constraint upgrade test (no MySQL server in this environment)")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("invalid ONGRID_TEST_MYSQL_DSN: %v", err)
	}
	cfg.DBName = ""
	cfg.ParseTime = true
	quiet := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}
	admin, err := gorm.Open(mysql.Open(cfg.FormatDSN()), quiet)
	if err != nil {
		t.Fatalf("connect mysql: %v", err)
	}
	adminSQL, err := admin.DB()
	if err != nil {
		t.Fatalf("mysql handle: %v", err)
	}
	t.Cleanup(func() { _ = adminSQL.Close() })

	cfg.DBName = "ongrid_membership_test_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	if err := admin.Exec("CREATE DATABASE `" + cfg.DBName + "`").Error; err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		if err := admin.Exec("DROP DATABASE `" + cfg.DBName + "`").Error; err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})

	db, err := gorm.Open(mysql.Open(cfg.FormatDSN()), quiet)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("test db handle: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	// Legacy constraint on a MySQL-born table.
	if err := db.AutoMigrate(&model.OrgMembership{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	if err := db.Exec("ALTER TABLE org_memberships DROP CHECK chk_org_memberships_role, " +
		"ADD CONSTRAINT chk_org_memberships_role " + legacyRoleCheck).Error; err != nil {
		t.Skipf("server does not enforce CHECK constraints (needs MySQL >= 8.0.16): %v", err)
	}
	seedLegacyMemberships(t, db)

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	assertRoleCheckUpgraded(t, db, "mysql")
	if got := countRows(t, db); got != countRows(t, db) || got < 2 {
		t.Fatalf("rows after migration = %d, want >= 2", got)
	}
	if err := db.Create(&model.OrgMembership{
		UserID: 42, OrgID: 7, Role: model.MembershipRoleMechopsSection,
	}).Error; err != nil {
		t.Fatalf("insert mechops_section after migration: %v", err)
	}
	if err := db.Create(&model.OrgMembership{UserID: 43, OrgID: 7, Role: "garbage"}).Error; err == nil {
		t.Fatal("garbage role accepted after migration")
	}
	// Idempotent second pass.
	if err := Migrate(db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// openSQLite opens an isolated on-disk SQLite database (shared-cache memory
// databases leak between tests via the connection pool).
func openSQLite(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/iam.db"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite handle: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// seedLegacyMemberships builds the pre-change table and fills it with rows that
// the old constraint accepts.
func seedLegacyMemberships(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec(legacyMembershipDDL).Error; err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if err := db.Exec("CREATE UNIQUE INDEX `idx_user_org` ON `org_memberships`(`user_id`,`org_id`)").Error; err != nil {
		t.Fatalf("create legacy index: %v", err)
	}
	rows := []model.OrgMembership{
		{UserID: 1, OrgID: 1, Role: model.MembershipRoleAdmin},
		{UserID: 2, OrgID: 1, Role: model.MembershipRoleMember},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("seed legacy rows: %v", err)
	}
	// The legacy constraint must really be in force before the migration runs,
	// otherwise the test would pass vacuously.
	if err := db.Create(&model.OrgMembership{UserID: 3, OrgID: 1, Role: requiredRoleValue}).Error; err == nil {
		t.Fatal("legacy table accepted mechops_section before migration: fixture is not reproducing the defect")
	}
}

// assertRoleCheckUpgraded asserts the live constraint admits mechops_section.
func assertRoleCheckUpgraded(t *testing.T, db *gorm.DB, dialect string) {
	t.Helper()
	check, found, err := currentRoleCheck(db, dialect)
	if err != nil {
		t.Fatalf("read role constraint: %v", err)
	}
	if !found {
		t.Fatal("no role CHECK constraint found after migration")
	}
	if !strings.Contains(strings.ToLower(check.Clause), requiredRoleValue) {
		t.Fatalf("constraint %q does not admit %s", check, requiredRoleValue)
	}
}

// countRows is the row count of the table under migration.
func countRows(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Raw("SELECT COUNT(*) FROM `org_memberships`").Scan(&n).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}
