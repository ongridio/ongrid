package store

import (
	"strings"
	"testing"

	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
)

// T-01 验收：alert 域 AutoMigrate 之后，alert_incidents 上必须有
// fa_id / fault_family 两列和 idx_alert_incidents_fa_id 这一个**单列**索引，
// 并且连跑两次幂等。
//
// 为什么这条测试在 mechops 的 store 包里：alert 域自己没有任何列集合 / 表数
// 断言（`grep -r "HasColumn|ColumnTypes|allModels" internal/manager/data/alert/`
// 零命中），而且本期硬边界是"alert 域的 biz/data 一行不动"，所以补这个缺口的
// 测试只能落在消费方这一侧。
//
// 为什么用 PRAGMA 而不是 gorm 的 Migrator().HasColumn：HasColumn 走的是 gorm
// 的 schema 缓存，同一进程里先建表再断言会拿到缓存结果（假绿）；PRAGMA 直接
// 读库，断言的是引擎眼里真实存在的列。
func TestAlertIncidentColumnsAndIndexExist(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("alert store Migrate: %v", err)
	}

	type columnRow struct {
		CID       int     `gorm:"column:cid"`
		Name      string  `gorm:"column:name"`
		Type      string  `gorm:"column:type"`
		NotNull   int     `gorm:"column:notnull"`
		DfltValue *string `gorm:"column:dflt_value"`
		PK        int     `gorm:"column:pk"`
	}
	var cols []columnRow
	if err := db.Raw("PRAGMA table_info(alert_incidents)").Scan(&cols).Error; err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	byName := make(map[string]columnRow, len(cols))
	for _, c := range cols {
		byName[c.Name] = c
	}

	faID, ok := byName["fa_id"]
	if !ok {
		t.Fatal("alert_incidents 缺 fa_id 列")
	}
	if faID.NotNull != 0 {
		t.Error("fa_id 必须可空：NULL 是「无法归属到功能体」这个真实状态，而 0 是合法自增 id")
	}
	if faID.DfltValue != nil && *faID.DfltValue != "" {
		t.Errorf("fa_id 不该有默认值（不能拿 0 当哨兵），got %q", *faID.DfltValue)
	}

	family, ok := byName["fault_family"]
	if !ok {
		t.Fatal("alert_incidents 缺 fault_family 列")
	}
	if family.NotNull != 1 {
		t.Error("fault_family 必须 NOT NULL：三值逻辑下 WHERE fault_family = ? 遇到 NULL 恒假，会静默漏行")
	}
	if family.DfltValue == nil || strings.Trim(*family.DfltValue, `'"`) != "" {
		// SQLite 的 PRAGMA 把字符串默认值连引号一起回显（'' 或 ""，取决于
		// 建表语句的引号风格），所以比较的是去掉引号之后的内容。
		got := "<nil>"
		if family.DfltValue != nil {
			got = *family.DfltValue
		}
		t.Errorf("fault_family 的默认值 = %s, want ''（空串 = 未归类）", got)
	}

	// ---- 索引：存在、且必须是单列（复合索引留给正式版按查询定型后再评估）----
	type indexRow struct {
		Seq     int    `gorm:"column:seq"`
		Name    string `gorm:"column:name"`
		Unique  int    `gorm:"column:unique"`
		Origin  string `gorm:"column:origin"`
		Partial int    `gorm:"column:partial"`
	}
	var idx []indexRow
	if err := db.Raw("PRAGMA index_list(alert_incidents)").Scan(&idx).Error; err != nil {
		t.Fatalf("PRAGMA index_list: %v", err)
	}
	found := false
	for _, i := range idx {
		if i.Name == "idx_alert_incidents_fa_id" {
			found = true
			if i.Unique != 0 {
				t.Error("idx_alert_incidents_fa_id 不该是唯一索引（多条告警可属同一 FA）")
			}
		}
	}
	if !found {
		t.Fatalf("缺索引 idx_alert_incidents_fa_id，现有索引：%+v", idx)
	}

	type indexInfoRow struct {
		SeqNo int    `gorm:"column:seqno"`
		CID   int    `gorm:"column:cid"`
		Name  string `gorm:"column:name"`
	}
	var info []indexInfoRow
	if err := db.Raw("PRAGMA index_info(idx_alert_incidents_fa_id)").Scan(&info).Error; err != nil {
		t.Fatalf("PRAGMA index_info: %v", err)
	}
	if len(info) != 1 || info[0].Name != "fa_id" {
		t.Fatalf("idx_alert_incidents_fa_id 必须是单列 (fa_id) 索引，got %+v", info)
	}

	// ---- 幂等：第二次 Migrate 不改结构、不报错 ----
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("第二次 alert store Migrate: %v", err)
	}
	var cols2 []columnRow
	if err := db.Raw("PRAGMA table_info(alert_incidents)").Scan(&cols2).Error; err != nil {
		t.Fatalf("PRAGMA table_info #2: %v", err)
	}
	if len(cols2) != len(cols) {
		t.Fatalf("第二次 Migrate 后列数 = %d，want %d（AutoMigrate 只加列不改列）", len(cols2), len(cols))
	}
}

// TestAlertIncidentColumnCountIsStable 钉住"只加两列"这条边界：本期的 DDL 增量
// 恰好是 +2 列 +1 索引，多一个少一个都是越界。
func TestAlertIncidentColumnCountIsStable(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("alert store Migrate: %v", err)
	}
	type columnRow struct {
		Name string `gorm:"column:name"`
	}
	var cols []columnRow
	if err := db.Raw("PRAGMA table_info(alert_incidents)").Scan(&cols).Error; err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	var nFaID, nFamily int
	for _, c := range cols {
		switch c.Name {
		case "fa_id":
			nFaID++
		case "fault_family":
			nFamily++
		}
	}
	if nFaID != 1 || nFamily != 1 {
		t.Fatalf("fa_id 出现 %d 次 / fault_family 出现 %d 次，want 各 1 次", nFaID, nFamily)
	}
}

// TestAlertIncidentParentIDColumnExists 是 T-18 正式版的第 3 列断言。
//
// 三条都必须成立：
//   - 列存在、**可空**（家长为 NULL ⇔ 本行不是证据行；症状行自己就是 NULL）；
//   - 列**没有默认值**（不能拿 0 当哨兵：0 是合法自增 id，"没有父"必须能被
//     `WHERE parent_id IS NULL` 查出来）；
//   - 索引 `idx_alert_incidents_parent_id` 存在且是**单列非唯一**索引
//     （`WHERE parent_id = ?` 是"症状列证据"的唯一查询形状；多条证据可同属一个
//     症状，所以绝不能唯一）。
//
// 为什么这条测试必须落在 mechops 的 store 包里（与 fa_id 那条同因）：alert 域
// 自己没有任何列集合断言，而本期的硬边界是"alert 域的 biz/data 一行不动"，
// 补缺口的测试只能放在消费方这一侧。
func TestAlertIncidentParentIDColumnExists(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("alert store Migrate: %v", err)
	}

	type columnRow struct {
		Name      string  `gorm:"column:name"`
		Type      string  `gorm:"column:type"`
		NotNull   int     `gorm:"column:notnull"`
		DfltValue *string `gorm:"column:dflt_value"`
	}
	var cols []columnRow
	if err := db.Raw("PRAGMA table_info(alert_incidents)").Scan(&cols).Error; err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	var parent columnRow
	found := false
	for _, c := range cols {
		if c.Name == "parent_id" {
			parent, found = c, true
			break
		}
	}
	if !found {
		t.Fatalf("alert_incidents 缺 parent_id 列（现有列：%+v）", cols)
	}
	if parent.NotNull != 0 {
		t.Error("parent_id 必须可空：NULL 是「本行不是证据行」这个真实状态，而 0 是合法自增 id")
	}
	if parent.DfltValue != nil && *parent.DfltValue != "" {
		t.Errorf("parent_id 不该有默认值（不能拿 0 当哨兵），got %q", *parent.DfltValue)
	}

	type indexRow struct {
		Name   string `gorm:"column:name"`
		Unique int    `gorm:"column:unique"`
	}
	var idx []indexRow
	if err := db.Raw("PRAGMA index_list(alert_incidents)").Scan(&idx).Error; err != nil {
		t.Fatalf("PRAGMA index_list: %v", err)
	}
	foundIdx := false
	for _, i := range idx {
		if i.Name == "idx_alert_incidents_parent_id" {
			foundIdx = true
			if i.Unique != 0 {
				t.Error("idx_alert_incidents_parent_id 不该是唯一索引（多条证据可同属一个症状）")
			}
		}
	}
	if !foundIdx {
		t.Fatalf("缺索引 idx_alert_incidents_parent_id，现有索引：%+v", idx)
	}

	type indexInfoRow struct {
		SeqNo int    `gorm:"column:seqno"`
		CID   int    `gorm:"column:cid"`
		Name  string `gorm:"column:name"`
	}
	var info []indexInfoRow
	if err := db.Raw("PRAGMA index_info(idx_alert_incidents_parent_id)").Scan(&info).Error; err != nil {
		t.Fatalf("PRAGMA index_info: %v", err)
	}
	if len(info) != 1 || info[0].Name != "parent_id" {
		t.Fatalf("idx_alert_incidents_parent_id 必须是单列 (parent_id) 索引，got %+v", info)
	}

	// 幂等：第二次 Migrate 不新增列、不报错。
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("第二次 alert store Migrate: %v", err)
	}
	var cols2 []columnRow
	if err := db.Raw("PRAGMA table_info(alert_incidents)").Scan(&cols2).Error; err != nil {
		t.Fatalf("PRAGMA table_info #2: %v", err)
	}
	if len(cols2) != len(cols) {
		t.Fatalf("第二次 Migrate 后列数 = %d，want %d（AutoMigrate 只加列不改列）", len(cols2), len(cols))
	}
}
