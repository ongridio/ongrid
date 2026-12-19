package store

// ---------------------------------------------------------------------------
// 验证什么：T-01 新增的 3 张表（抽查）字段名 / 类型 / 唯一键是否与
// `deliverables/开发任务分解-机电智慧运维-v1.0.md` §4.2 一致，以及 §4.3 给
// `mechops_resources` 加的三列是否真的带上了滚动发布所需的默认值。
//
// 为什么工程师的测试没覆盖：migrate_test.go 只断言「21 张表都在」，
// migrate_indexes_test.go 的 documentedIndexes 里一条新表的索引都没有
// （它只覆盖 HLD 5.1 的 10 条老索引）。所以 uk_dc_model 有没有真的按
// (resource_type, vendor, model, version) 建、fa_members 的唯一键是不是
// (fa_id, resource_id)、ledger_checks.random_seed 是否 NOT NULL —— 全都没有断言，
// 全靠 GORM tag 写对。写错了不会有任何测试变红。
//
// 方言说明：SQLite（glebarez/sqlite）把 VARCHAR(n) 一律折叠成 TEXT，
// 所以「列长度」只能在 GORM tag 层面校验（TestS0ModelGormTagsMatchDocSizes），
// 运行时 DDL 只能校验可空性 / 默认值 / 唯一键列序。
// ---------------------------------------------------------------------------

import (
	"reflect"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

type columnSpec struct {
	Name    string
	NotNull bool
	Default string // 空串 = 不检查
	NumType string // "int" / "decimal" 等；SQLite 会把它们保留下来
}

type columnInfo struct {
	Type    string
	NotNull int64
	Dflt    string
}

func tableInfo(t *testing.T, db *gorm.DB, table string) map[string]columnInfo {
	t.Helper()
	var rows []struct {
		Name    string
		Type    string
		NotNull int64
		Dflt    *string
	}
	if err := db.Raw(`SELECT name, type, [notnull] AS not_null, dflt_value AS dflt
		FROM pragma_table_info(?)`, table).Scan(&rows).Error; err != nil {
		t.Fatalf("pragma_table_info(%s): %v", table, err)
	}
	if len(rows) == 0 {
		t.Fatalf("表 %s 不存在（AutoMigrate 没建出来）", table)
	}
	out := map[string]columnInfo{}
	for _, r := range rows {
		d := ""
		if r.Dflt != nil {
			d = *r.Dflt
		}
		out[r.Name] = columnInfo{Type: strings.ToLower(r.Type), NotNull: r.NotNull, Dflt: d}
	}
	return out
}

func assertColumns(t *testing.T, db *gorm.DB, table string, specs []columnSpec) {
	t.Helper()
	info := tableInfo(t, db, table)
	for _, s := range specs {
		col, ok := info[s.Name]
		if !ok {
			t.Errorf("%s 缺列 %q（§4.2 要求该列）", table, s.Name)
			continue
		}
		if s.NotNull && col.NotNull == 0 {
			t.Errorf("%s.%s 应该 NOT NULL（§4.2）", table, s.Name)
		}
		if s.Default != "" && !strings.Contains(col.Dflt, s.Default) {
			t.Errorf("%s.%s 默认值 = %q, want 含 %q", table, s.Name, col.Dflt, s.Default)
		}
		if s.NumType != "" && !strings.Contains(col.Type, s.NumType) {
			t.Errorf("%s.%s 类型 = %q, want 含 %q", table, s.Name, col.Type, s.NumType)
		}
	}
}

func assertIndex(t *testing.T, db *gorm.DB, table, index string, want []string) {
	t.Helper()
	got, err := indexColumns(db, index)
	if err != nil {
		t.Fatalf("pragma_index_info(%s): %v", index, err)
	}
	if len(got) != len(want) {
		t.Fatalf("%s(%s) 列 = %v, want %v", index, table, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s 列顺序 = %v, want %v", index, got, want)
		}
	}
	owner, err := indexTable(db, index)
	if err != nil {
		t.Fatalf("sqlite_master(%s): %v", index, err)
	}
	if owner != table {
		t.Fatalf("%s 挂在表 %q 上，want %q", index, owner, table)
	}
}

// TestDataContractsSchemaMatchesDoc covers §4.2 `mechops_data_contracts`.
func TestDataContractsSchemaMatchesDoc(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	assertColumns(t, db, "mechops_data_contracts", []columnSpec{
		{Name: "contract_code", NotNull: true},
		{Name: "resource_type", NotNull: true},
		{Name: "vendor", NotNull: true, Default: `""`},
		{Name: "model", NotNull: true, Default: `""`},
		{Name: "protocol", NotNull: true},
		{Name: "point_table_template_json", NotNull: true},
		{Name: "state_mapping_json", NotNull: true},
		{Name: "test_cases_json", NotNull: true},
		{Name: "firmware_range", NotNull: true, Default: `""`},
		{Name: "version", NotNull: true, Default: "1", NumType: "int"},
		{Name: "owner", NotNull: true},
		{Name: "status", NotNull: true, Default: "draft"},
	})
	// §4.2 的唯一键是 uk_dc(type, vendor, model, version, delete_marker)。
	assertIndex(t, db, "mechops_data_contracts", "uk_dc_model",
		[]string{"resource_type", "vendor", "model", "version", "delete_marker"})
	// contract_code 自身唯一（运维可按稳定名寻址一行）。
	assertIndex(t, db, "mechops_data_contracts", "uk_dc_code",
		[]string{"contract_code", "delete_marker"})
}

// TestFaMembersSchemaMatchesDoc covers §4.2 `mechops_fa_members`.
func TestFaMembersSchemaMatchesDoc(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	assertColumns(t, db, "mechops_fa_members", []columnSpec{
		{Name: "fa_id", NotNull: true, NumType: "int"},
		{Name: "resource_id", NotNull: true, NumType: "int"},
		{Name: "member_role", NotNull: true},
		{Name: "redundancy_group", NotNull: true, Default: `""`},
		{Name: "weight", NotNull: true, Default: "1"},
	})
	// §4.2: uk_fa_member(fa_id, resource_id, delete_marker)。
	assertIndex(t, db, "mechops_fa_members", "uk_fa_member",
		[]string{"fa_id", "resource_id", "delete_marker"})

	// 角色枚举是应用层闭集（§4.2 的「约束」列没写成 DB enum）。记录事实：
	// DB 层不挡 required/optional/redundant 之外的值，唯一防线是 biz 层的
	// IsValidFaMemberRole。
	row := map[string]any{
		"fa_id": 1, "resource_id": 1, "member_role": "primary",
		"redundancy_group": "", "weight": 1, "delete_marker": 0,
	}
	if err := db.Table("mechops_fa_members").Create(row).Error; err != nil {
		t.Logf("DB 层拒绝了非法 role：%v", err)
	} else {
		t.Logf("记录：member_role 无 DB 层枚举约束，'primary' 可直接插入 —— 闭集只由 biz 层守。" +
			" 与 §4.2 的写法一致（约束列未要求 CHECK），但任何绕过 biz 的写路径会污染数据")
	}
}

// TestLedgerChecksSchemaMatchesDoc covers §4.2 `mechops_ledger_checks` +
// `mechops_ledger_check_items`.
func TestLedgerChecksSchemaMatchesDoc(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	assertColumns(t, db, "mechops_ledger_checks", []columnSpec{
		{Name: "check_code", NotNull: true},
		{Name: "period", NotNull: true},
		// §4.2 明写 `random_seed BIGINT NOT NULL`（同种子可复现同一批）。
		{Name: "random_seed", NotNull: true, NumType: "int"},
		{Name: "stratum_json", NotNull: true},
		{Name: "state", NotNull: true, Default: "draft"},
		{Name: "accuracy"},
		{Name: "submitted_at"},
		{Name: "created_by", NotNull: true, Default: "0"},
	})
	assertIndex(t, db, "mechops_ledger_checks", "uk_lc_code",
		[]string{"check_code", "delete_marker"})

	assertColumns(t, db, "mechops_ledger_check_items", []columnSpec{
		{Name: "check_id", NotNull: true},
		{Name: "resource_id", NotNull: true},
		{Name: "result", NotNull: true, Default: "pending"},
		{Name: "error_type", NotNull: true, Default: `""`},
		{Name: "note", NotNull: true, Default: `""`},
		{Name: "order_id"},
	})
	// §4.2: uk_lci(check_id, resource_id, delete_marker)。
	assertIndex(t, db, "mechops_ledger_check_items", "uk_lci",
		[]string{"check_id", "resource_id", "delete_marker"})
}

// TestResourcesS0ColumnsCarrySafeDefaults covers §4.3：给已有表加的列必须
// NULL 或带默认值，否则滚动发布期间老进程写入会被新 schema 拒绝。
func TestResourcesS0ColumnsCarrySafeDefaults(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	info := tableInfo(t, db, "mechops_resources")
	for _, name := range []string{"data_contract_id", "lifecycle_state", "manufacturer"} {
		if _, ok := info[name]; !ok {
			t.Fatalf("mechops_resources 缺 §4.3 的新列 %q", name)
		}
	}
	if c := info["data_contract_id"]; c.NotNull != 0 {
		t.Errorf("data_contract_id 应可 NULL（未绑定契约的设备是多数），got NOT NULL")
	}
	if c := info["lifecycle_state"]; !strings.Contains(c.Dflt, "in_service") {
		t.Errorf("lifecycle_state 默认值 = %q, want 'in_service'（旧行读回必须等价于 S0 之前）", c.Dflt)
	}
	if c := info["manufacturer"]; !strings.Contains(c.Dflt, `""`) {
		t.Errorf("manufacturer 默认值 = %q, want ''", c.Dflt)
	}

	// 生命周期过滤依赖 lifecycle_state <> 'retired'。若该列可为 NULL，
	// 一个 NULL 行会被 SQL 三值逻辑排除掉 —— 静默地从可用率里消失。
	if c := info["lifecycle_state"]; c.NotNull == 0 {
		t.Errorf("lifecycle_state 允许 NULL：`col <> 'retired'` 对 NULL 求值为 UNKNOWN，" +
			" 该行会被 Availability 的 WHERE 静默剔除。§4.3 写的是 NOT NULL DEFAULT 'in_service'。")
	}
}

// TestS0ModelGormTagsMatchDocSizes 补上 SQLite 折叠掉的长度声明校验：
// §4.2 给的 VARCHAR(n) 必须出现在 GORM tag 的 size:n 上，否则 MySQL 方言下
// 会落成默认长度，长文本列的唯一索引在 MySQL 上会建不出来。
func TestS0ModelGormTagsMatchDocSizes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model any
		field string
		size  string
	}{
		{mechops.DataContract{}, "ContractCode", "64"},
		{mechops.DataContract{}, "ResourceType", "64"},
		{mechops.DataContract{}, "Vendor", "64"},
		{mechops.DataContract{}, "Model", "64"},
		{mechops.DataContract{}, "Protocol", "32"},
		{mechops.DataContract{}, "FirmwareRange", "128"},
		{mechops.DataContract{}, "Owner", "64"},
		{mechops.DataContract{}, "Status", "16"},
		{mechops.FaMember{}, "MemberRole", "16"},
		{mechops.FaMember{}, "RedundancyGroup", "32"},
		{mechops.LedgerCheck{}, "CheckCode", "64"},
		{mechops.LedgerCheck{}, "Period", "16"},
		{mechops.LedgerCheck{}, "State", "16"},
		{mechops.LedgerCheckItem{}, "Note", "512"},
		{mechops.FunctionalAsset{}, "FaCode", "64"},
		{mechops.FunctionalAsset{}, "Pattern", "16"},
	}
	for _, c := range cases {
		sf, ok := reflect.TypeOf(c.model).FieldByName(c.field)
		if !ok {
			t.Errorf("%T 缺字段 %s", c.model, c.field)
			continue
		}
		tag := sf.Tag.Get("gorm")
		if !strings.Contains(tag, "size:"+c.size) {
			t.Errorf("%T.%s 的 gorm tag = %q, want 含 size:%s（§4.2 的 VARCHAR(%s)）",
				c.model, c.field, tag, c.size, c.size)
		}
	}
}
