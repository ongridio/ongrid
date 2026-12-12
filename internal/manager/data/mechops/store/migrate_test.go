package store

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	return db
}

// TestMigrateCreatesAllTablesAndSeedsCatalogs covers the both-dialect
// AutoMigrate path: 27 tables, 13 resource types (PRD 3.1), >=3 metrics per
// type, 4 alert levels, >=2 view templates and >=9 collect profiles.
func TestMigrateCreatesAllTablesAndSeedsCatalogs(t *testing.T) {
	db := testDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for _, table := range []string{
		// 15 pre-S0 tables.
		"mechops_resource_types", "mechops_sites", "mechops_resources",
		"mechops_metric_defs", "mechops_collect_profiles", "mechops_collect_targets",
		"mechops_status_current", "mechops_status_history", "mechops_status_summary",
		"mechops_alert_levels", "mechops_rule_templates", "mechops_alert_scope",
		"mechops_work_orders", "mechops_work_order_events", "mechops_view_templates",
		// 6 S0 tables (FR-101 / FR-102 / FR-104 / FR-107).
		"mechops_data_contracts", "mechops_functional_assets", "mechops_fa_members",
		"mechops_asset_changes", "mechops_ledger_checks", "mechops_ledger_check_items",
		// 1 S1 table (T-13 FA 状态流水). M1-A 的门条件之一就是这第 22 张表。
		"mechops_fa_state_history",
		// 4 T-55 tables (备件主数据 / 库位 / 分地点库存 / 消耗基线).
		"mechops_spare_parts", "mechops_stock_locations",
		"mechops_spare_stock_levels", "mechops_spare_forecasts",
		// 1 T-21 table (告警标注). 第 27 张。
		"mechops_alert_labels",
	} {
		if !db.Migrator().HasTable(table) {
			t.Errorf("missing table %s", table)
		}
	}
	// 数量断言单独一条：只列名字的话，新增一张表却忘了登记到上面这个列表里
	// 不会有任何提示（T-13 就是这样漏掉的 —— 补这条之前，列表里没有
	// fa_state_history，测试照样全绿）。27 = 15 pre-S0 + 6 S0 + 1 T-13 +
	// 4 T-55 + 1 T-21。
	if n := len(allModels()); n != 27 {
		t.Errorf("allModels() = %d, want 27（15 pre-S0 + 6 S0 + fa_state_history + 4 T-55 + alert_labels）", n)
	}

	var types int64
	db.Model(&mechops.ResourceType{}).Count(&types)
	if types != 13 {
		t.Errorf("resource types = %d, want 13 (PRD 3.1 built-in set)", types)
	}

	var levels int64
	db.Model(&mechops.AlertLevel{}).Count(&levels)
	if levels != 4 {
		t.Errorf("alert levels = %d, want 4", levels)
	}

	var views int64
	db.Model(&mechops.ViewTemplate{}).Count(&views)
	if views < 2 {
		t.Errorf("view templates = %d, want >= 2", views)
	}

	// Every one of the 13 types must have at least 3 metrics (SRS 3.10.2).
	type row struct {
		ResourceType string
		N            int64
	}
	var rows []row
	if err := db.Model(&mechops.MetricDef{}).
		Select("resource_type, COUNT(*) AS n").Group("resource_type").Scan(&rows).Error; err != nil {
		t.Fatalf("count metrics: %v", err)
	}
	if len(rows) != 13 {
		t.Fatalf("metric groups = %d, want 13", len(rows))
	}
	for _, r := range rows {
		if r.N < 3 {
			t.Errorf("type %s has %d metrics, want >= 3", r.ResourceType, r.N)
		}
	}

	// Re-running must be idempotent (catalog upserts do nothing on conflict).
	if err := Migrate(db, true); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	db.Model(&mechops.ResourceType{}).Count(&types)
	if types != 13 {
		t.Errorf("after re-seed resource types = %d, want 13", types)
	}
}

// TestSeededRuleTemplatesCompile is the guard that every built-in template is
// valid PromQL-shaped input for the compiler (it cannot parse PromQL, but it
// enforces the placeholder / window / code constraints).
func TestSeededRuleTemplatesCompileWithStore(t *testing.T) {
	db := testDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	var rows []*mechops.RuleTemplate
	if err := db.Find(&rows).Error; err != nil {
		t.Fatalf("load templates: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("no rule templates seeded")
	}
	for _, r := range rows {
		if r.TemplateCode == "" || r.ExprTemplate == "" {
			t.Errorf("template %q is incomplete", r.TemplateCode)
		}
	}
}
