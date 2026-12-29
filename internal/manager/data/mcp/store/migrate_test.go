package store

import (
	"os"
	"testing"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	model "github.com/ongridio/ongrid/internal/manager/model/mcp"
)

func TestMySQLInvocationGrantsUpgrade(t *testing.T) {
	dsn := os.Getenv("ONGRID_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set ONGRID_TEST_MYSQL_DSN to verify MySQL upgrades")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid test DSN")
	}
	cfg.DBName, cfg.ParseTime = "", true
	open := func() *gorm.DB {
		db, err := gorm.Open(mysql.Open(cfg.FormatDSN()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		require.NoError(t, err)
		conn, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.Close()) })
		return db
	}
	admin := open()
	cfg.DBName = "ongrid_mcp_test_" + uuid.NewString()
	require.NoError(t, admin.Exec("CREATE DATABASE `"+cfg.DBName+"` CHARACTER SET utf8mb4").Error)
	t.Cleanup(func() { require.NoError(t, admin.Exec("DROP DATABASE `"+cfg.DBName+"`").Error) })
	db := open()
	ctx := t.Context()
	// Simulate the previous registration shape with a populated table.
	require.NoError(t, db.AutoMigrate(&model.Server{}))
	require.NoError(t, db.Migrator().DropColumn(&model.Server{}, "AccessMode"))
	require.NoError(t, db.Exec("INSERT INTO mcp_servers (name,enabled) VALUES (?,?)", "existing", true).Error)
	require.NoError(t, Migrate(db))
	repo := NewRepo(db)
	server, err := repo.GetByName(ctx, "existing")
	require.NoError(t, err)
	require.Equal(t, model.AccessAll, server.AccessMode)
	server.AccessMode = model.AccessSelected
	server.AllowedUserIDs = []uint64{1, 2}
	require.NoError(t, repo.Update(ctx, server.ID, server))
	require.NoError(t, Migrate(db))
	// Force a composite-key violation after the edit and grant removal.
	server.Trusted = true
	server.AllowedUserIDs = []uint64{3, 3}
	require.Error(t, repo.Update(ctx, server.ID, server))
	persisted, err := repo.Get(ctx, server.ID)
	require.NoError(t, err)
	require.False(t, persisted.Trusted)
	require.Equal(t, model.AccessSelected, persisted.AccessMode)
	require.Equal(t, []uint64{1, 2}, persisted.AllowedUserIDs)
	visible, err := repo.ListAccess(ctx, 2)
	require.NoError(t, err)
	require.Len(t, visible, 1)
	require.Equal(t, []uint64{2}, visible[0].AllowedUserIDs)
}
