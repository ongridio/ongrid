package store

// ---------------------------------------------------------------------------
// QA 独立验证（T-55 / T-01）：四表落地、30 表断言、索引列序、DDL 可空性
//
// 这个文件刻意**不复用** migrate_test.go 的断言，而是从另一侧取证据：
//
//	① 表数量不靠注释、也不靠手写清单，而是把 allModels() 的 TableName()
//	   与 SQLite 里真实存在的 mechops_* 表做**双向集合比对** —— 少一张、
//	   多一张、表建了却没登记进 allModels()，都会红；
//	② 索引列序读 PRAGMA index_info + index_list（含 unique 位），
//	   不读 documentedIndexes 那份手写清单（否则"清单和实现一起错"看不出来）；
//	③ 预测列的可空性读 PRAGMA table_info —— forecast_qty / confidence 必须
//	   允许 NULL（本期恒 NULL），method 必须 NOT NULL DEFAULT 'none'。
// ---------------------------------------------------------------------------

import (
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// tableNamer is what allModels() entries satisfy; deriving the expected table
// set from it means the assertion cannot drift from the implementation.
type tableNamer interface{ TableName() string }

// TestVerifyAllModelsMatchesRealSchema ①：allModels() 有 mechopsTableCount 项，
// 且它声明的表集合与 SQLite 里真实建出来的 mechops_* 表集合**完全相等**。
//
// 为什么不能只断言长度：那样"加了两张表、忘了删清单里的两个旧名字"照样绿。
// 集合比对是这条断言唯一能自证的形式；数字本身来自 migrate.go 的常量
// （T-36 之前它被抄在 11 处断言里，每加一张表都要改 11 遍）。
func TestVerifyAllModelsMatchesRealSchema(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	models := allModels()
	if n := len(models); n != mechopsTableCount {
		t.Fatalf("allModels() = %d 项, want %d（migrate.go 的 mechopsTableCount）", n, mechopsTableCount)
	}

	// ①a 清单里必须有四张 T-55 的表（按类型，不是按字符串）。
	wantTypes := map[string]bool{
		"mechops_spare_parts":        false,
		"mechops_stock_locations":    false,
		"mechops_spare_stock_levels": false,
		"mechops_spare_forecasts":    false,
	}
	declared := make([]string, 0, len(models))
	for _, m := range models {
		namer, ok := m.(tableNamer)
		if !ok {
			t.Fatalf("allModels() 里的 %T 没有 TableName()", m)
		}
		name := namer.TableName()
		declared = append(declared, name)
		if _, ok := wantTypes[name]; ok {
			wantTypes[name] = true
		}
	}
	for name, seen := range wantTypes {
		if !seen {
			t.Errorf("allModels() 里缺少 T-55 的表 %s", name)
		}
	}

	// ①b 与真实 schema 做双向集合比对。
	real := realMechopsTables(t, db)
	realSet := map[string]struct{}{}
	for _, n := range real {
		realSet[n] = struct{}{}
	}
	if len(real) != mechopsTableCount {
		t.Errorf("SQLite 实际 mechops_* 表 = %d 张, want %d（%v）", len(real), mechopsTableCount, real)
	}
	for _, n := range real {
		if _, ok := declaredSetOf(declared)[n]; !ok {
			t.Errorf("表 %s 建出来了但没登记进 allModels()", n)
		}
	}
	for _, n := range declared {
		if _, ok := realSet[n]; !ok {
			t.Errorf("allModels() 声明了 %s 但 schema 里没有这张表", n)
		}
	}

	// ①c 四张新表的 TableName() 必须钉死（改名会让 AutoMigrate 悄悄建第二张表）。
	for model, want := range map[any]string{
		&mechops.SparePart{}:       "mechops_spare_parts",
		&mechops.StockLocation{}:   "mechops_stock_locations",
		&mechops.SpareStockLevel{}: "mechops_spare_stock_levels",
		&mechops.SpareForecast{}:   "mechops_spare_forecasts",
	} {
		if got := model.(tableNamer).TableName(); got != want {
			t.Errorf("%T.TableName() = %q, want %q", model, got, want)
		}
	}
}

// declaredSetOf turns the declared table names into a set for membership tests.
func declaredSetOf(names []string) map[string]struct{} {
	out := make(map[string]struct{}, len(names))
	for _, n := range names {
		out[n] = struct{}{}
	}
	return out
}

// realMechopsTables lists the mechops_* tables SQLite actually has.
func realMechopsTables(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var names []string
	if err := db.Raw(
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'mechops\_%' ESCAPE '\' ORDER BY name`,
	).Scan(&names).Error; err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if names == nil {
		t.Fatalf("没有任何 mechops_* 表：Migrate 没建表")
	}
	return names
}

// TestVerifyMigrateTwiceIsIdempotent ②：Migrate(db,true) 连跑两次，表数与索引数
// 都不变（AutoMigrate 不得在第二次多建/重建任何东西）。
func TestVerifyMigrateTwiceIsIdempotent(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	tables1 := realMechopsTables(t, db)
	indexes1 := realMechopsIndexes(t, db)

	if err := Migrate(db, true); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	tables2 := realMechopsTables(t, db)
	indexes2 := realMechopsIndexes(t, db)

	if len(tables1) != len(tables2) {
		t.Fatalf("表数 %d → %d（第二次 migrate 不该增删表）", len(tables1), len(tables2))
	}
	if len(indexes1) != len(indexes2) {
		t.Fatalf("索引数 %d → %d（第二次 migrate 不该多建索引）", len(indexes1), len(indexes2))
	}
	for i := range tables1 {
		if tables1[i] != tables2[i] {
			t.Fatalf("表名在第 %d 项分叉：%q vs %q", i, tables1[i], tables2[i])
		}
	}
}

func realMechopsIndexes(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var names []string
	if err := db.Raw(
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name NOT LIKE 'sqlite_%' ORDER BY name`,
	).Scan(&names).Error; err != nil {
		t.Fatalf("list indexes: %v", err)
	}
	return names
}

// indexInfo reads (column order, unique flag) of one index straight from SQLite.
func indexInfo(t *testing.T, db *gorm.DB, index string) (cols []string, unique bool, table string) {
	t.Helper()
	var rows []struct {
		Seqno int
		Name  string
	}
	if err := db.Raw(`SELECT seqno, name FROM pragma_index_info(?) ORDER BY seqno`, index).
		Scan(&rows).Error; err != nil {
		t.Fatalf("pragma_index_info(%s): %v", index, err)
	}
	for _, r := range rows {
		cols = append(cols, r.Name)
	}
	// pragma_index_list 的参数是**表名**（不是索引名），所以先读表名再查。
	var meta []struct {
		Name     string
		IsUnique int `gorm:"column:is_unique"`
	}
	if err := db.Raw(`SELECT tbl_name FROM sqlite_master WHERE type = 'index' AND name = ?`, index).
		Scan(&table).Error; err != nil {
		t.Fatalf("lookup index %s: %v", index, err)
	}
	if err := db.Raw(`SELECT name, "unique" AS is_unique FROM pragma_index_list(?)`, table).
		Scan(&meta).Error; err != nil {
		t.Fatalf("pragma_index_list(%s): %v", table, err)
	}
	for _, m := range meta {
		if m.Name == index {
			unique = m.IsUnique == 1
		}
	}
	return cols, unique, table
}

// TestVerifyUKForecastColumnOrder ③：uk_forecast 必须是 4 列且顺序为
// (spare_part_id, section_code, period_month, delete_marker)，并且真的 UNIQUE。
//
// 这条是"漏写 priority:4"的唯一探针：漏了之后索引名还在（退化成 4 份单列
// 索引），HasIndex 照样 true，只有列序/唯一性读回来才看得见。
func TestVerifyUKForecastColumnOrder(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cols, unique, table := indexInfo(t, db, "uk_forecast")
	want := []string{"spare_part_id", "section_code", "period_month", "delete_marker"}
	if table != "mechops_spare_forecasts" {
		t.Errorf("uk_forecast 挂在 %q, want mechops_spare_forecasts", table)
	}
	if len(cols) != len(want) {
		t.Fatalf("uk_forecast 列 = %v（%d 列）, want %v（4 列）—— 少列说明 priority 漏写，索引退化成单列", cols, len(cols), want)
	}
	for i := range want {
		if cols[i] != want[i] {
			t.Fatalf("uk_forecast 第 %d 列 = %q, want %q（完整列序 %v）", i, cols[i], want[i], cols)
		}
	}
	if !unique {
		t.Fatalf("uk_forecast 不是 UNIQUE 索引 —— upsert 的冲突目标会失效")
	}
}

// TestVerifyUKSSLIncludesDeleteMarker ④：uk_ssl 必须含 delete_marker（三列）。
// 缺它 → "软删一条库存行后，同 (part, location) 再也建不起来"。
func TestVerifyUKSSLIncludesDeleteMarker(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cols, unique, table := indexInfo(t, db, "uk_ssl")
	want := []string{"part_id", "location_id", "delete_marker"}
	if table != "mechops_spare_stock_levels" {
		t.Errorf("uk_ssl 挂在 %q, want mechops_spare_stock_levels", table)
	}
	if len(cols) != len(want) {
		t.Fatalf("uk_ssl 列 = %v, want %v（§4.2 原文漏了 delete_marker，必须补齐）", cols, want)
	}
	for i := range want {
		if cols[i] != want[i] {
			t.Fatalf("uk_ssl 第 %d 列 = %q, want %q（完整列序 %v）", i, cols[i], want[i], cols)
		}
	}
	if !unique {
		t.Fatalf("uk_ssl 不是 UNIQUE 索引")
	}

	// 实证：软删一行后同键能重建（列序对了才会成立）。
	f := newSpareFixture(t)
	level := &mechops.SpareStockLevel{PartID: f.part.ID, LocationID: f.loc.ID, Qty: 5,
		KanbanState: mechops.KanbanStateFull}
	if err := f.db.Create(level).Error; err != nil {
		t.Fatalf("seed stock level: %v", err)
	}
	if err := f.db.Delete(&mechops.SpareStockLevel{}, level.ID).Error; err != nil {
		t.Fatalf("soft delete level: %v", err)
	}
	again := &mechops.SpareStockLevel{PartID: f.part.ID, LocationID: f.loc.ID, Qty: 1,
		KanbanState: mechops.KanbanStateFull}
	if err := f.db.Create(again).Error; err != nil {
		t.Fatalf("软删后同一 (part, location) 必须能重建，got %v", err)
	}
}

// TestVerifyForecastColumnNullability ⑤：本期预测列必须可空，
// method 必须 NOT NULL DEFAULT 'none'。用 table_info 读，不读 struct tag
// （tag 与 DDL 不一致时，正是"注释对、实现错"的典型）。
func TestVerifyForecastColumnNullability(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	type col struct {
		Cid       int
		Name      string
		Type      string
		NotNull   int     `gorm:"column:not_null"`
		DfltValue *string `gorm:"column:dflt_value"`
		Pk        int
	}
	var cols []col
	if err := db.Raw(`SELECT cid, name, type, "notnull" AS not_null, dflt_value AS dflt_value, pk FROM pragma_table_info('mechops_spare_forecasts')`).
		Scan(&cols).Error; err != nil {
		t.Fatalf("pragma_table_info: %v", err)
	}
	byName := map[string]col{}
	for _, c := range cols {
		byName[c.Name] = c
	}
	for _, name := range []string{
		"spare_part_id", "section_code", "period_month", "actual_qty",
		"forecast_qty", "method", "confidence", "samples_months",
		"computed_at", "created_at", "updated_at", "deleted_at", "delete_marker",
	} {
		if _, ok := byName[name]; !ok {
			t.Errorf("mechops_spare_forecasts 缺列 %s", name)
		}
	}
	for _, name := range []string{"forecast_qty", "confidence", "deleted_at"} {
		c, ok := byName[name]
		if !ok {
			continue
		}
		if c.NotNull != 0 {
			t.Errorf("%s 必须允许 NULL（本期恒 NULL），notnull = %d", name, c.NotNull)
		}
	}
	if c, ok := byName["method"]; ok {
		if c.NotNull != 1 {
			t.Errorf("method 必须 NOT NULL，notnull = %d", c.NotNull)
		}
		// SQLite 把默认值原样回显（可能带引号），剥掉引号比较。
		got := "<nil>"
		if c.DfltValue != nil {
			got = strings.Trim(*c.DfltValue, "'\"")
		}
		if got != mechops.ForecastMethodNone {
			t.Errorf("method 默认值 = %q, want %q", got, mechops.ForecastMethodNone)
		}
	}
	if c, ok := byName["actual_qty"]; ok && c.NotNull != 1 {
		t.Errorf("actual_qty 必须 NOT NULL，notnull = %d", c.NotNull)
	}

	// 插入"本期形状"的行：预测列全 NULL 必须成功（可空性不是纸面要求）。
	var n int64
	if err := db.Raw(`INSERT INTO mechops_spare_forecasts
		(spare_part_id, section_code, period_month, actual_qty, forecast_qty, method, confidence,
		 samples_months, computed_at, created_at, updated_at, delete_marker)
		VALUES (7, 'S01', '2026-11', 3, NULL, 'none', NULL, 1, '2026-12-01 00:10:00', '2026-12-01 00:10:00', '2026-12-01 00:10:00', 0)`).
		Scan(&n).Error; err != nil {
		t.Fatalf("插入恒 NULL 预测列必须成功：%v", err)
	}
}
