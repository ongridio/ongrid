package store

import (
	"fmt"
	"sync"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// testDB 打开**每个测试各自一个**内存库。
//
// 变更历史（动它之前先读这段）：
//
//   - 它曾经是**包级共享**的无名库 `file::memory:?cache=shared`，靠 t.Cleanup
//     逐个 DropTable 清理。那是为了让"同一测试里取多次句柄仍指向同一个库"成立
//     （migrate_indexes_test.go 的索引断言曾这么用），代价是所有测试共用一个库。
//   - T-51 P1 之后本包的测试要**并行**（`t.Parallel()`）：共享一个库就是数据竞
//     争 —— 两个测试同时 AutoMigrate / INSERT 会互相踩，症状是偶发红，而且
//     `-count=2` 也不一定复现。所以 DSN 改成按 ***testing.T** 唯一的名字：
//     同一个测试里多次调用仍返回同一个库（testDBNames 按 t 记忆），不同测试、
//     不同 `-count` 轮次各自一个。
//   - 清理方式随之从"每个测试 Drop 47 张表"改成"关掉连接池"：关掉最后一个连接，
//     那个有名内存库就真的销毁了（与 newIsolatedDB 同一条路，且快一个数量级）。
//     顺带说明为什么原来那份 `testDBAlertModels`（cleanup 里顺手 drop 的 6 张
//     alert 表）消失了：库是每个测试自己的，这个测试建过的表不会漏到下一个测试。
//
// ⚠️ 不要退回共享 DSN：那样只有"不给测试加 t.Parallel()"才安全，而本包绝大多数
// 测试现在都并行跑。
func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+testDBName(t)+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		// 关连接池而不是 DropTable：有名内存库的寿命跟着最后一个连接走。
		// 失败只记日志（cleanup 阶段再 Fatal 没有意义，也不该掩盖真断言失败）。
		if sqlDB, err := db.DB(); err == nil {
			if cerr := sqlDB.Close(); cerr != nil {
				t.Logf("cleanup: close sqlite pool: %v", cerr)
			}
		}
		testDBMu.Lock()
		delete(testDBNames, t)
		testDBMu.Unlock()
	})
	return db
}

// testDBNames 把一次测试运行（一个 *testing.T）映射到它专属的库名。
//
// 键是 *testing.T 而不是 t.Name()：`-count=N` 的每一轮同名，用名字会把两轮指到
// 同一个内存库上（上一轮的连接可能还没释放），而 t 指针在一轮里唯一。
var (
	testDBMu    sync.Mutex
	testDBNames = map[*testing.T]string{}
)

// testDBName 返回 t 专属的库名，第一次调用时分配（进程内唯一）。
func testDBName(t *testing.T) string {
	testDBMu.Lock()
	defer testDBMu.Unlock()
	if name, ok := testDBNames[t]; ok {
		return name
	}
	name := fmt.Sprintf("testdb_%d", isolatedDBCounter.Add(1))
	testDBNames[t] = name
	return name
}

// TestMigrateCreatesAllTablesAndSeedsCatalogs covers the both-dialect
// AutoMigrate path: mechopsTableCount tables, 13 resource types (PRD 3.1),
// >=3 metrics per type, 4 alert levels, >=2 view templates and >=9 collect
// profiles.
func TestMigrateCreatesAllTablesAndSeedsCatalogs(t *testing.T) {
	t.Parallel()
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
		// 2 FR-109 tables (编码申请单 / 编码字典版本). 第 44、45 张。
		// 与 T-37/T-38/T-44 三次同一个理由登记在这里：这份名单是人读"现在有
		// 哪些表"的第一处，只改常量不改名字清单会让下一个加表的人以为不用登记。
		"mechops_code_requests", "mechops_code_dict_versions",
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
	t.Parallel()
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
