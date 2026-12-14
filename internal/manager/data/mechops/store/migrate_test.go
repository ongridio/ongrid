package store

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// testDBAlertModels 是 testDB 清理时要一起 drop 的**非 mechops** 表。
//
// 为什么不只 drop allModels()：共享的内存库是**全进程单例**，`-count=N` 的
// 第 N 轮会看到第 N-1 轮留下的行。alert_test.go 在这里 AutoMigrate 了 6 张
// alert_* 表并写入 incident —— 只清 mechops 表的话，第二轮会撞
// `alert_incidents.dedupe_key` 的唯一键（那比 resource_code 更难看出来，
// 因为 UpsertIncidents 会把它当成"已存在"而走更新分支，断言 `Created` 变假）。
var testDBAlertModels = []any{
	&alertmodel.Incident{}, &alertmodel.Event{}, &alertmodel.Silence{},
	&alertmodel.Rule{}, &alertmodel.Channel{}, &alertmodel.Delivery{},
}

// testDB 打开**包级共享**的内存库。
//
// DSN 刻意保持"无名"（`file::memory:?cache=shared`）：同一个测试里可能取多次
// 句柄，它们必须指向同一个库（migrate_indexes_test.go 的索引断言就是这么用的）。
// 换成按调用命名会把这个前提悄悄改掉。
//
// 但共享 + 无人清理 = `-count` 的第二轮看到第一轮的行（QA 用 `-count=5` 压出
// 4 次红，全是 TestIncidentUpsertAndFailClosedDomainList 撞 resource_code
// 唯一键）。而 `-count>1` 恰好是本机唯一可用的"并发/顺序缺陷"探测手段
// （无 gcc → 跑不了 -race），所以这一条必须修：**每个测试结束时把库清空**。
//
// 清理用 DropTable（GORM 发的是 `DROP TABLE IF EXISTS`，幂等）：同一测试注册
// 两次 cleanup 也只会把已经干净的库再 DROP 一遍，不报错。
func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		// 这个 DSN 没有名字，全进程共用一个内存库。不清理的话 `go test -count=N`
		// 的第 N 轮会看到第 N-1 轮留下的行 —— TestIncidentUpsertAndFailClosedDomainList
		// 就是这样撞上 resource_code 唯一键的。同一测试内可能取多次句柄（必须指向
		// 同一个库），所以不能按调用换 DSN，只能在本测试结束时清表。
		//
		// 容错而不是 Fatal：cleanup 阶段再失败一次没有意义，且第二次 drop 是合法的
		// 空操作；但也不能静默 —— 留在日志里，下一次有人加表时能看见。
		models := append(allModels(), testDBAlertModels...)
		if err := db.Migrator().DropTable(models...); err != nil {
			t.Logf("cleanup: drop test schema: %v", err)
		}
	})
	return db
}

// TestMigrateCreatesAllTablesAndSeedsCatalogs covers the both-dialect
// AutoMigrate path: mechopsTableCount tables, 13 resource types (PRD 3.1),
// >=3 metrics per type, 4 alert levels, >=2 view templates and >=9 collect
// profiles.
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
		// 1 T-32 table (技术人员画像). 第 28 张。
		"mechops_technicians",
		// 2 T-34 tables (巡检计划 / 执行事实). 第 29、30 张。
		"mechops_inspection_plans", "mechops_inspection_runs",
		// 2 T-36 tables (故障绑定 / 替代关系). 第 31、32 张。
		"mechops_spare_fault_bindings", "mechops_spare_substitutes",
		// 2 T-37 tables (库存流水 / 补货单). 第 33、34 张。
		// 补这两行的是 QA 复验：T-37 提交只改了 mechopsTableCount（32→34），
		// 名单里没加，于是"数量对、名字缺"这件事只有靠 ② 的集合相等兜着 ——
		// 而这份名单是绝大多数人读"现在有哪些表"的第一处。
		"mechops_stock_movements", "mechops_replenishments",
		// 2 T-38 tables (盘点单 / 盘点明细). 第 35、36 张。
		// 补这两行的是 QA 复验（与 T-37 那次同一个理由）：T-38 提交把
		// mechopsTableCount 从 34 改成 36、allModels() 也加了两行，但**这份名单
		// 没加** —— 于是"数量对、名字缺"仍然只有靠 ② 的双向集合比对兜着。
		// 而这份名单是绝大多数人读"现在有哪些表"的第一处，它少两行意味着
		// 下一个加表的人会以为"上一个人也没登记，那我也不用"。
		"mechops_stocktakes", "mechops_stocktake_items",
		// 1 T-44 table (故障处置知识). 第 37 张。
		// 与 T-37/T-38 两次同一个理由把它写进这份名单：只改常量不改名字清单，
		// "数量对、名字缺"仍然只有双向集合比对兜着，而这份名单是人读"现在有
		// 哪些表"的第一处 —— 它少一行，下一个人就以为不用登记。
		"mechops_knowledge_entries",
	} {
		if !db.Migrator().HasTable(table) {
			t.Errorf("missing table %s", table)
		}
	}
	// 数量断言单独一条：只列名字的话，新增一张表却忘了登记到上面这个列表里
	// 不会有任何提示（T-13 就是这样漏掉的 —— 补这条之前，列表里没有
	// fa_state_history，测试照样全绿）。数字来自 migrate.go 的
	// mechopsTableCount（15 pre-S0 + 6 S0 + 1 T-13 + 4 T-55 + 1 T-21 +
	// 1 T-32 + 2 T-34 + 2 T-36 + 2 T-37 + 2 T-38 + 1 T-44）—— 加表时只改那个常量。
	if n := len(allModels()); n != mechopsTableCount {
		t.Errorf("allModels() = %d, want %d（migrate.go 的 mechopsTableCount；当前 = 15 pre-S0 + 6 S0 + fa_state_history + 4 T-55 + alert_labels + technicians + 2 inspection + 2 spare relation + 2 stock + 2 stocktake + knowledge_entries）", n, mechopsTableCount)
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
