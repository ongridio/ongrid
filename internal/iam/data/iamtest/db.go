// Package iamtest provides isolated databases for IAM integration tests.
package iamtest

import (
	"crypto/rand"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/pkg/config"
	"github.com/ongridio/ongrid/internal/pkg/dbx"
)

// Open uses the production pool settings and registers cleanup with the test.
func Open(t testing.TB, dialect string) *gorm.DB {
	t.Helper()
	db, err := dbx.Open(testDBConfig(t, dialect), nil)
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	return db
}

// Always create a fresh database. Never use or drop the database in the DSN.
func testDBConfig(t testing.TB, dialect string) config.DBConfig {
	t.Helper()
	if dialect == "sqlite" {
		return config.DBConfig{Dialect: "sqlite", Path: filepath.Join(t.TempDir(), "iam.db")}
	}
	if dialect != "mysql" {
		t.Fatalf("unsupported IAM test dialect %q", dialect)
	}
	dsn := os.Getenv("ONGRID_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set ONGRID_TEST_MYSQL_DSN to run MySQL IAM tests")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid ONGRID_TEST_MYSQL_DSN")
	}
	cfg.DBName, cfg.ParseTime = "", true
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	cfg.DBName = "ongrid_iam_test_" + rand.Text()
	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+cfg.DBName+" CHARACTER SET utf8mb4")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP DATABASE " + cfg.DBName)
		require.NoError(t, err)
	})
	return config.DBConfig{Dialect: "mysql", DSN: cfg.FormatDSN()}
}
