package store

// ---------------------------------------------------------------------------
// QA 独立验证（T-21 / T-01）：mechops_alert_labels 落地与表数断言
//
// 这个文件刻意**不复用** migrate_test.go 的手写清单，而是从另一侧取证据：
//
//	① 表数量：allModels() == mechopsTableCount（**常量，不写字面量**：
//	   T-36 之前这个数字被抄在 15 处，每加一张表都要改 15 遍，而漏改的那一处
//	   会在下一次加表时给出与当次改动无关的红），且与 SQLite 里真实存在的
//	   mechops_* 表做**双向集合比对** —— 少一张、多一张、建了却没登记都会红；
//	② 列与可空性读 PRAGMA table_info：三列答案是 NOT NULL（+ 长度上限由 biz
//	   的闭集校验兜住，SQLite 把 VARCHAR(16) 折成 TEXT，DDL 层断言不了长度）；
//	③ uk_al_incident 必须是**单列 UNIQUE**，挂在这张表上：它是"一 incident
//	   一条"与幂等 upsert 的唯一硬约束；
//	④ idx_al_time 必须存在（T-53 的 1 年保留期清理直接消费它，缺了就是
//	   全表扫 + 锁等待）；
//	⑤ 没有 delete_marker 列 —— 标注是事实而不是实体，允许软删等于给门禁
//	   留一条"标注→关单→删标注"的旁路；
//	⑥ Migrate(true) 连跑两次，schema 一字不差。
// ---------------------------------------------------------------------------

import (
	"sort"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// labelColumnInfo 是 pragma_table_info 的一行。
type labelColumnInfo struct {
	Cid       int
	Name      string
	Type      string
	NotNull   int     `gorm:"column:not_null"`
	DfltValue *string `gorm:"column:dflt_value"`
	Pk        int
}

func labelColumns(t *testing.T, db *gorm.DB, table string) map[string]labelColumnInfo {
	t.Helper()
	var cols []labelColumnInfo
	if err := db.Raw(`SELECT cid, name, type, "notnull" AS not_null,
	                         dflt_value AS dflt_value, pk
	                    FROM pragma_table_info(?)`, table).Scan(&cols).Error; err != nil {
		t.Fatalf("pragma_table_info(%s): %v", table, err)
	}
	out := make(map[string]labelColumnInfo, len(cols))
	for _, c := range cols {
		out[c.Name] = c
	}
	return out
}

// TestAlertLabelTableIsRegisteredAndBuilt 覆盖 ①②：表数双向比对
// （mechopsTableCount 张）。
func TestAlertLabelTableIsRegisteredAndBuilt(t *testing.T) {
	t.Parallel()
	// ① 模型列表里必须有它，且总数是 mechopsTableCount（它是第 27 张）。
	declared := make([]string, 0, len(allModels()))
	for _, m := range allModels() {
		namer, ok := m.(tableNamer)
		if !ok {
			t.Fatalf("allModels() 里的 %T 没有 TableName()", m)
		}
		declared = append(declared, namer.TableName())
	}
	if len(declared) != mechopsTableCount {
		t.Fatalf("allModels() = %d 项, want %d（见 migrate.go 的 mechopsTableCount；本表是第 27 张 mechops_alert_labels）", len(declared), mechopsTableCount)
	}
	found := false
	for _, n := range declared {
		if n == "mechops_alert_labels" {
			found = true
		}
	}
	if !found {
		t.Fatalf("allModels() 里没有 mechops_alert_labels（当前清单：%v）", declared)
	}

	// ② 真实 schema 必须是 mechopsTableCount 张，且集合与模型列表完全相等。
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	real := realMechopsTables(t, db)
	if len(real) != mechopsTableCount {
		t.Fatalf("SQLite 实际 mechops_* 表 = %d 张, want %d（%v）", len(real), mechopsTableCount, real)
	}
	declaredSet := declaredSetOf(declared)
	realSet := map[string]struct{}{}
	for _, n := range real {
		realSet[n] = struct{}{}
		if _, ok := declaredSet[n]; !ok {
			t.Errorf("表 %s 建出来了但没登记进 allModels()", n)
		}
	}
	for _, n := range declared {
		if _, ok := realSet[n]; !ok {
			t.Errorf("allModels() 声明了 %s 但 schema 里没有这张表", n)
		}
	}
}

// TestAlertLabelSchemaShape 覆盖 ②③④⑤：列、可空性、唯一键、时间索引、无软删。
func TestAlertLabelSchemaShape(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cols := labelColumns(t, db, "mechops_alert_labels")

	// ②a 列集合（顺序即 DDL 顺序，但不逐字比 —— 只要求全在）。
	wantCols := []string{
		"id", "incident_id", "is_true", "root_cause_confirmed", "rework",
		"note", "labeled_by", "labeled_at", "created_at", "updated_at",
	}
	for _, name := range wantCols {
		if _, ok := cols[name]; !ok {
			t.Errorf("mechops_alert_labels 缺列 %s（实际列：%v）", name, sortedKeysOf(cols))
		}
	}

	// ②b 三列答案 + incident_id / labeled_by / labeled_at 必须 NOT NULL。
	//    空串之所以能被挡住，是因为 biz 层的闭集校验；DDL 这一层只保证"不会
	//    整列缺失"。两层的分工写在这里，免得后来者以为 SQLite 会替我们校验。
	for _, name := range []string{
		"incident_id", "is_true", "root_cause_confirmed", "rework",
		"labeled_by", "labeled_at",
	} {
		c, ok := cols[name]
		if !ok {
			continue
		}
		if c.NotNull != 1 {
			t.Errorf("%s 必须 NOT NULL，notnull = %d（三态靠枚举而不是 NULL 表达）", name, c.NotNull)
		}
	}

	// ②c note 必须 NOT NULL DEFAULT ''（读写两侧都不该出现 NULL 备注）。
	if c, ok := cols["note"]; ok {
		if c.NotNull != 1 {
			t.Errorf("note 必须 NOT NULL，notnull = %d", c.NotNull)
		}
		got := "<nil>"
		if c.DfltValue != nil {
			got = strings.Trim(*c.DfltValue, "'\"")
		}
		if got != "" {
			t.Errorf("note 默认值 = %q, want 空串", got)
		}
	}

	// ⑤ 没有 delete_marker / deleted_at：标注不可删。
	for _, banned := range []string{"delete_marker", "deleted_at"} {
		if _, ok := cols[banned]; ok {
			t.Errorf("mechops_alert_labels 不该有 %s：标注没有删除接口，软删会给门禁留旁路", banned)
		}
	}

	// ③ uk_al_incident 必须是单列 UNIQUE，挂在 incident_id 上。
	ukCols, unique, ukTable := indexInfo(t, db, "uk_al_incident")
	if ukTable != "mechops_alert_labels" {
		t.Fatalf("uk_al_incident 挂在 %q, want mechops_alert_labels", ukTable)
	}
	if len(ukCols) != 1 || ukCols[0] != "incident_id" {
		t.Fatalf("uk_al_incident 列 = %v, want [incident_id]（多列会让幂等 upsert 的冲突目标失效）", ukCols)
	}
	if !unique {
		t.Fatal("uk_al_incident 不是 UNIQUE：一条 incident 可以有多条标注")
	}

	// ④ idx_al_time 存在且就是 labeled_at（T-53 的清理走它）。
	timeCols, timeUnique, timeTable := indexInfo(t, db, "idx_al_time")
	if timeTable != "mechops_alert_labels" {
		t.Fatalf("idx_al_time 挂在 %q, want mechops_alert_labels", timeTable)
	}
	if len(timeCols) != 1 || timeCols[0] != "labeled_at" {
		t.Fatalf("idx_al_time 列 = %v, want [labeled_at]", timeCols)
	}
	if timeUnique {
		t.Fatalf("idx_al_time 不该是 UNIQUE（多条标注可以同一秒写入）")
	}

	// ③ 的实证：同一 incident 插两次必须被唯一键拒绝（插入第二行而不是覆盖 ——
	// 覆盖是 upsert 的职责，DDL 只负责"不允许两行"）。
	if err := db.Exec(`INSERT INTO mechops_alert_labels
		(incident_id, is_true, root_cause_confirmed, rework, note, labeled_by, labeled_at,
		 created_at, updated_at)
		VALUES (9001, 'true', 'confirmed', 'no', '', 7, '2026-12-12 09:00:00',
		        '2026-12-12 09:00:00', '2026-12-12 09:00:00')`).Error; err != nil {
		t.Fatalf("插入首条标注失败：%v", err)
	}
	if err := db.Exec(`INSERT INTO mechops_alert_labels
		(incident_id, is_true, root_cause_confirmed, rework, note, labeled_by, labeled_at,
		 created_at, updated_at)
		VALUES (9001, 'false', 'unknown', 'yes', '', 7, '2026-12-12 09:01:00',
		        '2026-12-12 09:01:00', '2026-12-12 09:01:00')`).Error; err == nil {
		t.Fatal("同一 incident 的第二行被接受了：uk_al_incident 没生效")
	}
}

// TestAlertLabelMigrateTwiceIsIdempotent 覆盖 ⑥。
func TestAlertLabelMigrateTwiceIsIdempotent(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	first := labelSchemaDump(t, db)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	second := labelSchemaDump(t, db)
	if first != second {
		t.Fatalf("第二次 Migrate 改了 mechops_alert_labels 的 schema：\n--- before ---\n%s\n--- after ---\n%s",
			first, second)
	}
}

// labelSchemaDump renders the table's DDL + its indexes so two migrate runs can
// be compared byte-for-byte.
//
// 只拍这一张表（不是全部 mechops_*）：那 26 张在 T-21 之前就不是逐字幂等的
// （symptom_schema_verify_test.go 的注释已登记），把它们一起断言会得到一个与
// 本任务无关的红灯。
func labelSchemaDump(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var rows []verifyTableName
	if err := db.Raw(`SELECT type, name, COALESCE(sql, '') AS sql FROM sqlite_master
	                   WHERE type IN ('table', 'index')
	                     AND (name = 'mechops_alert_labels'
	                          OR tbl_name = 'mechops_alert_labels')
	                   ORDER BY type, name`).Scan(&rows).Error; err != nil {
		t.Fatalf("read sqlite_master: %v", err)
	}
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(r.Type + "|" + r.Name + "|" + r.SQL + "\n")
	}
	return b.String()
}

func sortedKeysOf(m map[string]labelColumnInfo) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestAlertLabelModelIsInAllModels 是"模型真的被 AutoMigrate 拿到"的最小探针：
// allModels() 里漏掉一个条目时，上面那些 schema 断言会以"表不存在"的形式红，
// 但错误信息指向的是 migrate 而不是清单。这条把定位缩短一格。
func TestAlertLabelModelIsInAllModels(t *testing.T) {
	t.Parallel()
	for _, m := range allModels() {
		if _, ok := m.(*mechops.AlertLabel); ok {
			return
		}
	}
	t.Fatal("allModels() 里没有 *mechops.AlertLabel：Migrate 不会建 mechops_alert_labels")
}
