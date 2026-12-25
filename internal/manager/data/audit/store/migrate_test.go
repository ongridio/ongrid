package store

// ---------------------------------------------------------------------------
// T51-12：audit_logs 两列（center / deny_code）的存储侧验收
//
// 三条断言，各守一个失败方式：
//
//	① AutoMigrate 真的把两列建出来了 —— 建不出来时 Emit 会把整行写失败
//	   （GORM 的 Create 带未映射字段不会报错，但列不存在会），而失败只进 slog，
//	   于是"越界留痕"静默消失。
//	② 两列 NOT NULL DEFAULT '' —— 滚动发布时老行的这一列必须是空串而不是 NULL：
//	   NULL 会让 `center = ?` 的过滤跳过老行，P2-1 的报表就少了发布前的全部数据。
//	③ 两个过滤参数真的下推了 SQL —— 加了列不加筛选，等于数据存进去没人能问它
//	   问题（设计 §4.4 的原话）。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	model "github.com/ongridio/ongrid/internal/manager/model/audit"
)

var auditDBCounter atomic.Int64

func newAuditDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("%s_%d", strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()), auditDBCounter.Add(1))
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", name)),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// auditColumn 是 PRAGMA table_info(audit_logs) 的一行。
type auditColumn struct {
	Name       string `gorm:"column:name"`
	NotNull    int     `gorm:"column:notnull"`
	DefaultVal *string `gorm:"column:dflt_value"`
	Type       string  `gorm:"column:type"`
}

func auditColumns(t *testing.T, db *gorm.DB) map[string]auditColumn {
	t.Helper()
	var rows []auditColumn
	if err := db.Raw("PRAGMA table_info(audit_logs)").Scan(&rows).Error; err != nil {
		t.Fatalf("pragma: %v", err)
	}
	out := make(map[string]auditColumn, len(rows))
	for _, r := range rows {
		out[r.Name] = r
	}
	return out
}

func TestMigrateCreatesCenterAndDenyCode(t *testing.T) {
	db := newAuditDB(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cols := auditColumns(t, db)
	for _, name := range []string{"center", "deny_code"} {
		col, ok := cols[name]
		if !ok {
			t.Fatalf("audit_logs 没有 %q 列（越界留痕会静默写不进去）", name)
		}
		if col.NotNull != 1 {
			t.Errorf("%q 不是 NOT NULL：空判断会因为 NULL 而失效", name)
		}
		// SQLite 把 DEFAULT '' 报成字面量 "''"；有的方言报成空串。
		// 判定标准是"有默认值且默认值是空串"——NULL 默认值（nil）不合格。
		if col.DefaultVal == nil {
			t.Errorf("%q 没有 DEFAULT：滚动发布时老行的这一列会是 NULL，", name)
			continue
		}
		// 不同方言把 DEFAULT '' 报成 `''`（MySQL）、`""`（SQLite）或空串。
		if got := *col.DefaultVal; got != "''" && got != `""` && got != "" {
			t.Errorf("%q 的默认值 = %q，want 空串（滚动发布时老行必须是空串而不是 NULL）", name, got)
		}
	}
	// 两列都必须有索引：P2-1 的报表是按中心/按原因码分组的。
	var idx []struct {
		Name string `gorm:"column:name"`
	}
	if err := db.Raw("PRAGMA index_list(audit_logs)").Scan(&idx).Error; err != nil {
		t.Fatalf("pragma index_list: %v", err)
	}
	names := make([]string, 0, len(idx))
	for _, i := range idx {
		names = append(names, i.Name)
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"idx_audit_center", "idx_audit_deny"} {
		if !strings.Contains(joined, want) {
			t.Errorf("缺少索引 %q（现有：%s）", want, joined)
		}
	}
}

func TestListFiltersOnCenterAndDenyCode(t *testing.T) {
	db := newAuditDB(t)
	if err := Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	rows := []*model.Log{
		{Action: "mechops:orders:list", Status: model.StatusDenied, Center: "dom:1", DenyCode: "out_of_assignee"},
		{Action: "mechops:orders:list", Status: model.StatusDenied, Center: "dom:9", DenyCode: "out_of_center"},
		{Action: "mechops:resources:write", Status: model.StatusDenied, Center: "", DenyCode: "no_key"},
		{Action: "mechops:order_create", Status: model.StatusSuccess, Center: "", DenyCode: ""},
	}
	for i, row := range rows {
		row.OccurredAt = time.Now().UTC().Add(time.Duration(i) * time.Second)
		if err := repo.Insert(ctx, row); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	byCenter, total, err := repo.List(ctx, ListFilters{Center: "dom:9"})
	if err != nil {
		t.Fatalf("list by center: %v", err)
	}
	if total != 1 || len(byCenter) != 1 || byCenter[0].DenyCode != "out_of_center" {
		t.Fatalf("按中心过滤 = %d 行（total=%d），want 恰好 1 行 out_of_center", len(byCenter), total)
	}
	byCode, total, err := repo.List(ctx, ListFilters{DenyCode: "out_of_assignee"})
	if err != nil {
		t.Fatalf("list by deny_code: %v", err)
	}
	if total != 1 || len(byCode) != 1 || byCode[0].Center != "dom:1" {
		t.Fatalf("按原因码过滤 = %d 行（total=%d），want 恰好 1 行 dom:1", len(byCode), total)
	}
	// 零值 = 不过滤：这一条守"其余 BC 的审计行集合与改动前相同"。
	all, total, err := repo.List(ctx, ListFilters{})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if total != int64(len(rows)) || len(all) != len(rows) {
		t.Fatalf("不过滤时 = %d 行（total=%d），want %d", len(all), total, len(rows))
	}
}
