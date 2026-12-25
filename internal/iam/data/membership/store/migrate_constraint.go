package store

import (
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/iam/model"
)

// The org_memberships.role CHECK constraint is the second of the two gates that
// must admit `mechops_section` before a section administrator (S 路段管理员,
// HLD 11.2.1) can be granted; model.IsValidMembershipRole is the first.
//
// The `check:` tag on model.OrgMembership only takes effect when the table is
// CREATEd. GORM's AutoMigrate does not diff CHECK constraints, so a deployed
// database keeps the three-value constraint forever
// (role IN ('org_admin','member','viewer')) and every INSERT of
// mechops_section fails with "CHECK constraint failed" — the role would be
// silently unusable on any upgraded installation. This file is the idempotent
// upgrade path for those databases; it is the same class of fix as
// data/device/store.refreshDeviceRolesConstraint.
//
// Contract (AGENTS.md: migrations must be idempotent, compatible with old data
// and explicit about rollback limits):
//   - Idempotent: the live constraint text is read from the catalog first; if
//     it already admits mechops_section — or the table/constraint does not
//     exist yet — this is a no-op.
//   - Old-data compatible: the rebuild copies every column by name and the
//     surrounding transaction also re-runs AutoMigrate, so rows and indexes
//     (idx_user_org) survive.
//   - Rollback limit: the rebuild is refused above maxRoleCheckRows rows and
//     the boot fails with the row count instead of locking a large table; an
//     operator then runs the DDL by hand.
const (
	// membershipTable is the table owned by this package.
	membershipTable = "org_memberships"
	// roleCheckName is the constraint name GORM derives from the `check:` tag on
	// model.OrgMembership.Role (ConstraintName = "chk_" + table + "_" + field).
	roleCheckName = "chk_org_memberships_role"
	// roleCheckValues is the accepted role list of the current model.
	roleCheckValues = "'org_admin','member','viewer','mechops_section'"
	// requiredRoleValue is the value this migration exists for.
	requiredRoleValue = "mechops_section"
	// maxRoleCheckRows caps the table rebuild. Past this size the rebuild holds
	// the write lock far too long for an interactive boot.
	maxRoleCheckRows = 100000
)

// sqliteRoleCheckPattern reads the CHECK body we own out of a live CREATE TABLE
// statement. It is used for inspection and logging only — the DDL surgery is
// delegated to the GORM migrator, so no rewriting depends on this regex.
var sqliteRoleCheckPattern = regexp.MustCompile(`(?is)CHECK\s*\(\s*` + "`?" + `role` + "`?" + `\s+IN\s*\([^)]*\)\s*\)`)

// sqliteConstraintNamePattern reads the `CONSTRAINT <name>` clause that precedes
// the CHECK body in a GORM-generated DDL.
var sqliteConstraintNamePattern = regexp.MustCompile("(?is)CONSTRAINT\\s+`?([A-Za-z0-9_]+)`?\\s*" + sqliteRoleCheckPattern.String())

// roleCheck is the live role CHECK constraint of org_memberships.
type roleCheck struct {
	// Name is the constraint name as the catalog spells it.
	Name string
	// Clause is the constraint body, e.g. CHECK (role IN ('org_admin',...)).
	Clause string
}

// String renders the constraint for logs and errors.
func (r roleCheck) String() string { return r.Name + " " + r.Clause }

// upgradeRoleCheckConstraint widens org_memberships.role's CHECK constraint to
// admit mechops_section. Safe to call on every boot.
func upgradeRoleCheckConstraint(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("iam membership migrate: nil db")
	}
	// Fresh database: AutoMigrate creates the table from the model tag, i.e.
	// already with the current constraint. Nothing to upgrade.
	if !db.Migrator().HasTable(membershipTable) {
		return nil
	}
	dialect := strings.ToLower(db.Dialector.Name())
	if dialect != "sqlite" && dialect != "mysql" {
		return fmt.Errorf("iam membership migrate: cannot verify the %s.role CHECK constraint on dialect %q; migrate manually to role IN (%s)",
			membershipTable, db.Dialector.Name(), roleCheckValues)
	}

	oldCheck, found, err := currentRoleCheck(db, dialect)
	if err != nil {
		return err
	}
	if !found {
		// No CHECK on the column means nothing can reject mechops_section, so
		// there is nothing to widen (e.g. MySQL < 8.0.16 parses and drops CHECK).
		slog.Default().Warn("iam: no role CHECK constraint found, nothing to upgrade",
			slog.String("comp", "iam.membership"),
			slog.String("dialect", dialect),
			slog.String("table", membershipTable))
		return nil
	}
	if strings.Contains(strings.ToLower(oldCheck.Clause), requiredRoleValue) {
		return nil // already upgraded
	}

	rows, err := countTableRows(db, membershipTable)
	if err != nil {
		return err
	}
	if rows > maxRoleCheckRows {
		return fmt.Errorf("iam membership migrate: refusing to rebuild %s (%d rows > %d); run the DDL manually so role IN (%s) is accepted",
			membershipTable, rows, maxRoleCheckRows, roleCheckValues)
	}

	if err := applyRoleCheck(db, dialect); err != nil {
		return err
	}
	logRoleCheckUpgrade(dialect, oldCheck.String(), newRoleCheck().String(), rows)
	return nil
}

// newRoleCheck is the constraint the model asks for.
func newRoleCheck() roleCheck {
	return roleCheck{Name: roleCheckName, Clause: "CHECK (role IN (" + roleCheckValues + "))"}
}

// applyRoleCheck performs the DDL surgery for one dialect.
func applyRoleCheck(db *gorm.DB, dialect string) error {
	var err error
	if dialect == "mysql" {
		err = applyRoleCheckMySQL(db)
	} else {
		err = applyRoleCheckSQLite(db)
	}
	if err != nil {
		return fmt.Errorf("iam membership migrate: widen %s.role CHECK constraint: %w", membershipTable, err)
	}
	return nil
}

// applyRoleCheckSQLite rebuilds the table, because SQLite has no
// ALTER TABLE ... DROP/ADD CONSTRAINT.
//
// Strategy: GORM's sqlite migrator performs the rebuild for us —
// DropConstraint/CreateConstraint both run driver.recreateTable, which emits
// CREATE <table>__temp → INSERT..SELECT (columns by name) → DROP → RENAME.
// Two rebuilds (drop, then add) are acceptable because the whole pair runs in
// one transaction: SQLite rolls back DDL inside a transaction (measured against
// the pure-Go glebarez/sqlite driver used here — a failed CREATE/DROP inside a
// transaction leaves no trace in sqlite_master), so a failure anywhere leaves
// the original table and its constraint untouched.
//
// Index side effect: recreateTable does not carry indexes over, so AutoMigrate
// runs inside the same transaction to recreate idx_user_org. Without it the
// uniqueness of (user_id, org_id) would be lost until the next boot.
//
// Foreign keys: no table references org_memberships (the model declares no FK
// tags), so the DROP step needs no PRAGMA foreign_keys=OFF. If a dependant ever
// appears, the rebuild fails loudly inside the transaction instead of silently
// orphaning rows — which is the behaviour we want from a boot-time migration.
func applyRoleCheckSQLite(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Migrator().DropConstraint(&model.OrgMembership{}, roleCheckName); err != nil {
			return fmt.Errorf("drop constraint: %w", err)
		}
		if err := tx.Migrator().CreateConstraint(&model.OrgMembership{}, roleCheckName); err != nil {
			return fmt.Errorf("create constraint: %w", err)
		}
		if err := tx.AutoMigrate(&model.OrgMembership{}); err != nil {
			return fmt.Errorf("restore indexes: %w", err)
		}
		return nil
	})
}

// applyRoleCheckMySQL rewrites the constraint metadata in place.
//
// MySQL DDL is not transactional (it auto-commits), so DROP and ADD are emitted
// as ONE ALTER TABLE statement: on 8.0.16+ atomic DDL that leaves no window
// where `role` is unconstrained, and a failure keeps the old constraint.
// `DROP CHECK` is 8.0.16+ syntax, so a syntax error falls back to the older
// `DROP CONSTRAINT` spelling.
func applyRoleCheckMySQL(db *gorm.DB) error {
	live, found, err := currentRoleCheck(db, "mysql")
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	addClause := fmt.Sprintf("ADD CONSTRAINT `%s` CHECK (`role` IN (%s))", roleCheckName, roleCheckValues)
	var lastErr error
	for _, dropClause := range []string{
		fmt.Sprintf("DROP CHECK `%s`", live.Name),
		fmt.Sprintf("DROP CONSTRAINT `%s`", live.Name),
	} {
		stmt := fmt.Sprintf("ALTER TABLE `%s` %s, %s", membershipTable, dropClause, addClause)
		if err := db.Exec(stmt).Error; err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	return fmt.Errorf("ALTER TABLE failed (last attempt: %w); apply it manually to allow role IN (%s)", lastErr, roleCheckValues)
}

// currentRoleCheck returns the live CHECK constraint of org_memberships.role and
// whether such a constraint exists at all.
func currentRoleCheck(db *gorm.DB, dialect string) (roleCheck, bool, error) {
	if dialect == "mysql" {
		type checkRow struct {
			ConstraintName string
			CheckClause    string
		}
		var rows []checkRow
		// CHECK_CONSTRAINTS has no TABLE_NAME column, hence the join, and it
		// does not exist before MySQL 8.0.16 (where CHECK is parsed and ignored,
		// so there is nothing to enforce and nothing to widen).
		err := db.Raw(`SELECT tc.CONSTRAINT_NAME AS constraint_name, cc.CHECK_CLAUSE AS check_clause
			FROM information_schema.TABLE_CONSTRAINTS tc
			JOIN information_schema.CHECK_CONSTRAINTS cc
			  ON cc.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA
			 AND cc.CONSTRAINT_NAME = tc.CONSTRAINT_NAME
			WHERE tc.CONSTRAINT_SCHEMA = DATABASE()
			  AND tc.TABLE_NAME = ?
			  AND tc.CONSTRAINT_TYPE = 'CHECK'`, membershipTable).Scan(&rows).Error
		if err != nil {
			// Pre-8.0.16 / variant server: no metadata to read, no enforcement.
			slog.Default().Warn("iam: CHECK constraint metadata unavailable",
				slog.String("comp", "iam.membership"), slog.String("table", membershipTable),
				slog.Any("err", err))
			return roleCheck{}, false, nil
		}
		for _, r := range rows {
			if r.ConstraintName == roleCheckName {
				return roleCheck{Name: r.ConstraintName, Clause: strings.TrimSpace(r.CheckClause)}, true, nil
			}
		}
		if len(rows) == 0 {
			return roleCheck{}, false, nil
		}
		// The CHECK exists under another name; keep that name so the ALTER can
		// drop it and re-add under the canonical one.
		first := rows[0]
		return roleCheck{Name: first.ConstraintName, Clause: strings.TrimSpace(first.CheckClause)}, true, nil
	}

	var ddl string
	if err := db.Raw(`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'table' AND name = ?`, membershipTable).
		Scan(&ddl).Error; err != nil {
		return roleCheck{}, false, fmt.Errorf("iam membership migrate: read DDL of %s: %w", membershipTable, err)
	}
	if strings.TrimSpace(ddl) == "" {
		return roleCheck{}, false, nil
	}
	clause := sqliteRoleCheckPattern.FindString(ddl)
	if clause == "" {
		return roleCheck{}, false, nil
	}
	name := roleCheckName
	if m := sqliteConstraintNamePattern.FindStringSubmatch(ddl); len(m) == 2 {
		name = m[1]
	}
	return roleCheck{Name: name, Clause: clause}, true, nil
}

// countTableRows returns the row count of table (the rebuild safety valve).
func countTableRows(db *gorm.DB, table string) (int64, error) {
	var n int64
	if err := db.Raw("SELECT COUNT(*) FROM `" + table + "`").Scan(&n).Error; err != nil {
		return 0, fmt.Errorf("iam membership migrate: count %s: %w", table, err)
	}
	return n, nil
}

// logRoleCheckUpgrade records one completed upgrade.
func logRoleCheckUpgrade(dialect, oldCheck, newCheck string, rows int64) {
	slog.Default().Info("iam: org_memberships role CHECK constraint upgraded",
		slog.String("comp", "iam.membership"),
		slog.String("dialect", dialect),
		slog.String("table", membershipTable),
		slog.String("constraint", roleCheckName),
		slog.String("old_check", oldCheck),
		slog.String("new_check", newCheck),
		slog.Int64("rows", rows))
}
