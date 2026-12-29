package store

import (
	"os"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	biz "github.com/ongridio/ongrid/internal/manager/biz/topology"
	model "github.com/ongridio/ongrid/internal/manager/model/topology"
)

func TestServiceActivityMySQL(t *testing.T) {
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
	cfg.DBName = "ongrid_topology_test_" + uuid.NewString()
	require.NoError(t, admin.Exec("CREATE DATABASE `"+cfg.DBName+"` CHARACTER SET utf8mb4").Error)
	t.Cleanup(func() { require.NoError(t, admin.Exec("DROP DATABASE `"+cfg.DBName+"`").Error) })
	db := open()
	// Upgrade an existing node without replacing its identity or properties.
	require.NoError(t, db.AutoMigrate(&model.Node{}))
	for _, field := range []string{"ServiceActive", "LastSeenAt"} {
		require.NoError(t, db.Migrator().DropColumn(&model.Node{}, field))
	}
	require.NoError(t, db.Exec("INSERT INTO nodes (type,name,props_jsonb) VALUES ('service','manual','{}')").Error)
	require.NoError(t, Migrate(db))
	require.NoError(t, Migrate(db))
	testActivityBatches(t, db)
	node, err := NewNodeRepo(db).Get(t.Context(), 1)
	require.NoError(t, err)
	require.Nil(t, node.ServiceActive)
	require.Nil(t, node.LastSeenAt)
}

func TestServiceActivitySQLite(t *testing.T) {
	testActivityBatches(t, newTestDB(t))
}

func testActivityBatches(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := t.Context()
	repo := NewNodeRepo(db)
	stamp := time.Date(2026, 6, 1, 1, 2, 3, 456000000, time.UTC)
	rows := make([]model.Node, 403)
	for i := range rows {
		rows[i] = model.Node{Type: "service", Name: "worker", PropsJSON: `{"source":"apm"}`, UpdatedAt: stamp}
	}
	require.NoError(t, db.CreateInBatches(rows, 80).Error)
	seen := make(map[uint64]time.Time)
	var inactive []uint64
	for i, node := range rows {
		seen[node.ID] = stamp.Add(time.Duration(i+1) * time.Millisecond)
		if i%2 == 0 {
			inactive = append(inactive, node.ID)
		}
	}
	require.NoError(t, repo.SetServiceActivity(ctx, seen, nil))
	require.NoError(t, repo.SetServiceActivity(ctx, nil, inactive))
	filter := biz.NodeListFilter{Q: "worker"}
	all, err := repo.List(ctx, filter)
	require.NoError(t, err)
	require.Len(t, all, len(rows))
	for _, node := range all {
		require.True(t, node.UpdatedAt.Equal(stamp))
		require.NotNil(t, node.LastSeenAt)
		require.True(t, node.LastSeenAt.Equal(seen[node.ID]), "id %d: %v vs %v", node.ID, node.LastSeenAt, seen[node.ID])
	}
	filter.RecentServices = true
	total, err := repo.Count(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, int64(len(rows)-len(inactive)), total)
}
