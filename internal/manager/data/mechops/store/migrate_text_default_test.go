package store

// ---------------------------------------------------------------------------
// 防回归守卫：TEXT / BLOB / JSON 列**不许带 GORM `default:` 标签**。
//
// 为什么需要这个文件：SQLite 允许 `CREATE TABLE t (c TEXT NOT NULL DEFAULT '{}')`，
// 而 MySQL 8.0 不允许字面量默认值（`Error 1101 (42000): BLOB, TEXT, GEOMETRY or
// JSON column ... can't have a default value`，只有 8.0.13+ 的 `DEFAULT (expr)`
// 表达式形式可以）。GORM 把 `default:'{}'` 直出成 `DEFAULT '{}'`，所以
// **SQLite 测试全绿、生产 MySQL 8.0 启动即崩**：
//
//	{"level":"ERROR","msg":"mechops migrate failed",
//	 "err":"mechops automigrate: Error 1101 (42000): BLOB, TEXT, GEOMETRY or JSON
//	        column 'redundancy_rules_json' can't have a default value"}
//
// 现场是 mechops-20261215-r15 首次在真库上跑 AutoMigrate 就崩循环（已回滚 r14）。
// 那三列（mechops_functional_assets.redundancy_rules_json /
// mechops_knowledge_entries.tags_json / mechops_technicians.skills_json）已改成
// "只有 not null、默认值由 Go 侧写入口给"。本文件就是那一次的闸门：
//
//	① TestNoLiteralDefaultOnTextLikeColumns —— 读 GORM schema（**不连库**），
//	   用 gorm mysql 方言的 DataTypeOf 问出"这一列在 MySQL 上是什么类型"，
//	   再按类型名全枚举判定族属；遍历 allModels() 的每个字段，凡属
//	   TEXT/BLOB/JSON/GEOMETRY 族的列一律不许 HasDefaultValue。
//	   判据的判别力由 TestGuardDiscriminatesTextFamilyByMySQLType 单独钉住；
//	② TestTextJSONColumnsCarryNoDDLDefault —— 从 SQLite 建表后的
//	   `pragma_table_info` 上确认三列的 DDL 里**真的没有** dflt_value、且
//	   notnull=1、且类型仍是 TEXT（没被"改 varchar 绕过"）。
//
// 两层都要：①在标签层拦（改回 `default:'{}'` 立刻红），②在 DDL 层留证据。
// ---------------------------------------------------------------------------

import (
	"strings"
	"sync"
	"testing"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// mySQLGuardDialector 是一个**不连库**的 mysql 方言实例。
//
// 只用它做一件事：问 `DataTypeOf(field)`「这一列在 MySQL 上会落成什么类型」。
// 该方法是纯函数（只读 field 与 dialector 自身默认值，不碰 ConnPool），所以可以
// 在没有 MySQL 的编译机上当作权威判据 —— 也不用把方言的 size→类型规则在这里
// 抄第二遍（抄一遍就是第二份会漂移的真相）。
//
// DefaultDatetimePrecision 必须给：getSchemaTimeType 在 Precision==0 且没写
// precision 标签时会解引用它（本守卫会对**所有**字段调 DataTypeOf，模型里有
// time.Time 列，不给就 nil panic）。SkipInitializeWithVersion 让它不去连库问版本。
func mySQLGuardDialector() mysql.Dialector {
	prec := 3
	return mysql.Dialector{Config: &mysql.Config{
		SkipInitializeWithVersion: true,
		DefaultDatetimePrecision:  &prec,
	}}
}

// mysqlNoLiteralDefaultTypes 是 MySQL 8.0 拒绝字面量 DEFAULT 的类型**全枚举**
// （BLOB / TEXT / JSON / GEOMETRY 三族 + 空间类型族的全部成员）。
//
// ⚠️ 这里**必须枚举、不许写前缀匹配**（比如 `HasPrefix(base,"text")`）——这个
// 判据的第一版就是前缀式，于是漏掉了 tinytext / mediumtext / longtext /
// tinyblob / mediumblob / longblob 这六个带 `tiny|medium|long` 前缀的同族成员
// （QA 回归用 mysql 方言实测指出，P1）。前缀匹配对"族名后面还能再加前后缀"的
// 类型族天生是错的：`mediumtext` 既不以 `text` 开头，也不该靠特判补。
//
// 不进这张表的（MySQL 允许它们带 DEFAULT，命中即误伤）：
//
//	varchar / char / varbinary / binary / enum / set / 所有数值与时间类型
//
// 特别地 `[]byte size:32` → varbinary(32) → 允许 DEFAULT（第一版按
// schema.Bytes 一刀切判 true，是误伤，已修）。
var mysqlNoLiteralDefaultTypes = map[string]bool{
	// TEXT 族
	"tinytext": true, "text": true, "mediumtext": true, "longtext": true,
	// BLOB 族
	"tinyblob": true, "blob": true, "mediumblob": true, "longblob": true,
	// JSON
	"json": true,
	// GEOMETRY 族（Error 1101 的报错文案是 "BLOB, TEXT, GEOMETRY or JSON"）
	"geometry": true, "point": true, "linestring": true, "polygon": true,
	"multipoint": true, "multilinestring": true, "multipolygon": true,
	"geomcollection": true, "geometrycollection": true,
}

// mysqlRejectsLiteralDefaultType 判断一个 MySQL 列类型名是否属于"不接受字面量
// DEFAULT"的族。入参是 `DataTypeOf` 的输出（可能带长度/精度，如 `text`、
// `mediumtext`、`varbinary(32)`、`longtext AUTO_INCREMENT`）。
func mysqlRejectsLiteralDefaultType(mysqlType string) bool {
	base := strings.ToLower(strings.TrimSpace(mysqlType))
	if i := strings.IndexByte(base, '('); i >= 0 {
		base = strings.TrimSpace(base[:i])
	}
	// AUTO_INCREMENT 后缀（getSchemaCustomType 会拼）与族名无关。
	if i := strings.Index(base, " "); i >= 0 {
		base = base[:i]
	}
	return mysqlNoLiteralDefaultTypes[base]
}

// mySQLRejectsLiteralDefault 判断一个 GORM 字段在 MySQL 侧会不会落成
// "不接受字面量 DEFAULT"的列类型（TEXT / BLOB / JSON / GEOMETRY 族）。
//
// 判据链：**gorm mysql 方言的 DataTypeOf**（权威）→ 类型名全枚举比表。
// 所以下面这些形态都能被正确判出来（含第一版漏判/误伤的全部用例）：
//
//	type:text|tinytext|mediumtext|longtext      → true
//	type:blob|tinyblob|mediumblob|longblob      → true
//	type:json|geometry|point|...                → true
//	[]byte 无 type（→ longblob）                → true
//	string size:70000（→ mediumtext）           → true
//	[]byte size:32（→ varbinary(32)）           → false  ← 第一版误伤，已修
//	string size:32（→ varchar(32)）              → false
//	string 无 type + default（方言兜成 varchar(191)）→ false
//
// 注：这里**不自己按 size 推算类型**（第一版干过，就是漏判的根）。方言已经写了
// 这套规则（driver/mysql@v1.6.0 getSchemaStringType / getSchemaBytesType），
// 包括"没写 type 且带 default 时把 size 兜成 191（varchar）"这种微妙处。
func mySQLRejectsLiteralDefault(field *schema.Field) bool {
	return mysqlRejectsLiteralDefaultType(mySQLGuardDialector().DataTypeOf(field))
}

// TestNoLiteralDefaultOnTextLikeColumns 是这次生产事故的闸门。
//
// 谁再给 TEXT/JSON/BLOB 列写 default 标签（'{}' / '[]' / 空串 三种形态），
// 这里就红 —— 而且是在编译机上就红，不用等 47 的 MySQL 8.0 去打回来。
func TestNoLiteralDefaultOnTextLikeColumns(t *testing.T) {
	t.Parallel()

	cache := &sync.Map{}
	namer := schema.NamingStrategy{}
	dialector := mySQLGuardDialector()
	checked := 0

	for _, model := range allModels() {
		s, err := schema.Parse(model, cache, namer)
		if err != nil {
			// schema 解析失败本身就是缺陷（GORM AutoMigrate 会以同样方式挂）。
			t.Fatalf("schema.Parse(%T): %v", model, err)
		}
		for _, field := range s.Fields {
			if !mySQLRejectsLiteralDefault(field) {
				continue
			}
			checked++
			if !field.HasDefaultValue {
				continue
			}
			// 两种形态都要拦，且坏法相同（都直出 `DEFAULT '…'` → MySQL 8.0
			// Error 1101）：非空字面量（'{}' / '[]'）与空串 default:''。
			// 空串这一支实测过：GORM 的 schema 解析把 `default:''` 归一成
			// DefaultValueInterface = ""（非 nil 接口），FullDataTypeOf 因此仍
			// 输出 `DEFAULT ''`（见知识库侧 `skills_json` 的旧标签）。
			kind := "字面量"
			if field.DefaultValue == "" {
				kind = "空串字面量"
			}
			// 报错里给方言判出来的 MySQL 类型（而不是 Go 侧 DataType）：
			// `size:70000` 这种没写 type 的列，DataType 只是 "string"，看不出
			// 它其实会落成 mediumtext —— 报错要直接指向真库上的列类型。
			t.Errorf("%s.%s（column %s，MySQL 类型 %s）带着 %s 的 default:%q：\n"+
				"    MySQL 8.0 的 TEXT/BLOB/JSON 列不接受默认值（Error 1101），"+
				"AutoMigrate 会在真库上失败；\n"+
				"    默认值请由 Go 侧写入口给（如 SnapshotRedundancyRules / "+
				"MarshalStringList / MarshalTechnicianSkills），解析侧要容忍空串。\n"+
				"    参考同库的 actions_json / conditions_json（type:text;not null，无 default）。",
				s.Name, field.Name, field.DBName, dialector.DataTypeOf(field), kind, field.DefaultValue)
		}
	}

	// 护栏自检：检查面必须是空集的反面 —— 如果扫描本身失效（allModels 变空、
	// 判据写反），这个测试会"永远绿"，那比没有它更糟。
	if checked == 0 {
		t.Fatal("扫描到的 TEXT/BLOB/JSON 列数为 0：判据 mySQLRejectsLiteralDefault 或 allModels() 失效，本测试没有在保护任何东西")
	}
}

// textJSONColumnInfo 是 pragma_table_info 的一行（只要本测试关心的三列）。
type textJSONColumnInfo struct {
	Name      string
	Type      string
	NotNull   int     `gorm:"column:not_null"`
	DfltValue *string `gorm:"column:dflt_value"`
}

// textJSONColumnSpec 钉住"必须仍然可空性=NOT NULL、类型=TEXT、且 DDL 里没有默认值"的三列。
//
// 为什么要钉类型：把 TEXT 改成 VARCHAR(255) 也能让 AutoMigrate 过，但那是
// 另一个破坏（JSON 负载会被截断 / 行宽被吃掉），不是这次事故的修法。
type textJSONColumnSpec struct {
	Table  string
	Column string
}

// TestTextJSONColumnsCarryNoDDLDefault 在真建出来的 schema 上确认三列的 DDL
// 形态：notnull=1（not null 保留）、dflt_value IS NULL（无 DEFAULT）、type=TEXT
// （没被改成 varchar 绕过）。
func TestTextJSONColumnsCarryNoDDLDefault(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	specs := []textJSONColumnSpec{
		{"mechops_functional_assets", "redundancy_rules_json"},
		{"mechops_knowledge_entries", "tags_json"},
		{"mechops_technicians", "skills_json"},
	}
	for _, spec := range specs {
		t.Run(spec.Table+"."+spec.Column, func(t *testing.T) {
			cols := textJSONColumns(t, db, spec.Table)
			got, ok := cols[spec.Column]
			if !ok {
				t.Fatalf("%s 上没有 %s 列（当前列：%v）", spec.Table, spec.Column, cols)
			}
			if got.DfltValue != nil {
				t.Errorf("%s.%s 的 DDL 里出现了 dflt_value = %q：\n"+
					"    MySQL 8.0 的 TEXT 列不接受字面量 DEFAULT（Error 1101），"+
					"这个默认值只会在 SQLite 上看起来正常", spec.Table, spec.Column, *got.DfltValue)
			}
			if got.NotNull != 1 {
				t.Errorf("%s.%s 变成了可空列（notnull=%d）：not null 是这次修复的边界，去掉 default 不等于放宽可空性",
					spec.Table, spec.Column, got.NotNull)
			}
			if !strings.EqualFold(got.Type, "TEXT") {
				t.Errorf("%s.%s 的列类型是 %q，want TEXT：把 TEXT 改成 VARCHAR 能让 AutoMigrate 过，但会截断 JSON 负载，不是这个 bug 的修法",
					spec.Table, spec.Column, got.Type)
			}
		})
	}
}

// textJSONColumns 读一张表的 pragma_table_info。
func textJSONColumns(t *testing.T, db *gorm.DB, table string) map[string]textJSONColumnInfo {
	t.Helper()
	var rows []textJSONColumnInfo
	if err := db.Raw(`SELECT name, type, "notnull" AS not_null, dflt_value AS dflt_value
	                    FROM pragma_table_info(?)`, table).Scan(&rows).Error; err != nil {
		t.Fatalf("pragma_table_info(%s): %v", table, err)
	}
	out := make(map[string]textJSONColumnInfo, len(rows))
	for _, r := range rows {
		out[r.Name] = r
	}
	if len(out) == 0 {
		t.Fatalf("pragma_table_info(%s) 返回 0 行：表没有建出来", table)
	}
	return out
}

// 注：三张表都在 allModels() 的 AutoMigrate 面内 —— 若哪天被移出，
// TestNoLiteralDefaultOnTextLikeColumns 的扫描面会缩、第二个测试会在
// pragma_table_info 上报"表没有建出来"，两处都会指向真实原因。

// ---------------------------------------------------------------------------
// 判据本身的判别力（QA 回归 P1 的闸门）
//
// 第一版判据用 `HasPrefix(base, "text")` 这类前缀匹配，于是 `mediumtext` /
// `longtext` / `tinytext` / `longblob` 全部**漏判**（它们不以 `text` / `blob`
// 开头），`[]byte size:32`（→ varbinary(32)）**误伤**。上面已改成"方言
// DataTypeOf + 类型名全枚举"。
//
// 下面用合成字段把 13 种形态的判定钉死。**必须有断言**（不是只打日志）：判据
// 一旦退回前缀式，这里立刻红，不用等 QA 再来一趟。
// 注意合成字段只存在于本文件的 probe struct 里，不进 allModels()，不影响别处扫描。
// ---------------------------------------------------------------------------

// guardProbes 是判据判别力的探针模型（一个字段一个 struct，避免同名合并）。
type (
	guardProbeText struct {
		F string `gorm:"column:f;type:text;not null;default:'{}'"`
	}
	guardProbeTinyText struct {
		F string `gorm:"column:f;type:tinytext;not null;default:''"`
	}
	guardProbeMediumText struct {
		F string `gorm:"column:f;type:mediumtext;not null;default:'{}'"`
	}
	guardProbeLongText struct {
		F string `gorm:"column:f;type:longtext;not null;default:'{}'"`
	}
	guardProbeBlob struct {
		F []byte `gorm:"column:f;type:blob;not null;default:'x'"`
	}
	guardProbeTinyBlob struct {
		F []byte `gorm:"column:f;type:tinyblob;not null;default:'x'"`
	}
	guardProbeMediumBlob struct {
		F []byte `gorm:"column:f;type:mediumblob;not null;default:'x'"`
	}
	guardProbeLongBlob struct {
		F []byte `gorm:"column:f;type:longblob;not null;default:'x'"`
	}
	guardProbeJSON struct {
		F string `gorm:"column:f;type:json;not null;default:'{}'"`
	}
	guardProbeGeometry struct {
		F string `gorm:"column:f;type:geometry;not null"`
	}
	guardProbeBytesNoType struct {
		F []byte `gorm:"column:f;not null;default:'x'"`
	}
	guardProbeBytesSmall struct {
		F []byte `gorm:"column:f;size:32;not null;default:'x'"`
	}
	guardProbeVarchar struct {
		F string `gorm:"column:f;size:32;not null;default:''"`
	}
	guardProbeStringBigSize struct {
		F string `gorm:"column:f;size:70000;not null;default:'{}'"`
	}
	guardProbeStringNoType struct {
		F string `gorm:"column:f;not null;default:'{}'"`
	}
)

// TestGuardDiscriminatesTextFamilyByMySQLType 钉住判据的判别力（不漏判、不误伤）。
func TestGuardDiscriminatesTextFamilyByMySQLType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		// model 是一个只有 F 字段的探针 struct。
		model any
		// wantRejected 是"MySQL 8.0 会不会以 Error 1101 拒绝这一列的 DEFAULT"。
		wantRejected bool
		// wantMySQLType 顺便钉住方言给出的类型名（判据的输入，防止判据在错误
		// 的输入上"碰巧对"）。
		wantMySQLType string
	}{
		{"type:text", &guardProbeText{}, true, "text"},
		{"type:tinytext", &guardProbeTinyText{}, true, "tinytext"},
		{"type:mediumtext", &guardProbeMediumText{}, true, "mediumtext"},
		{"type:longtext", &guardProbeLongText{}, true, "longtext"},
		{"type:blob", &guardProbeBlob{}, true, "blob"},
		{"type:tinyblob", &guardProbeTinyBlob{}, true, "tinyblob"},
		{"type:mediumblob", &guardProbeMediumBlob{}, true, "mediumblob"},
		{"type:longblob", &guardProbeLongBlob{}, true, "longblob"},
		{"type:json", &guardProbeJSON{}, true, "json"},
		{"type:geometry", &guardProbeGeometry{}, true, "geometry"},
		{"[]byte 无 type（方言 → longblob）", &guardProbeBytesNoType{}, true, "longblob"},
		{"string size:70000（方言 → mediumtext）", &guardProbeStringBigSize{}, true, "mediumtext"},
		// 以下三条 MySQL 允许 DEFAULT，判据不许误伤。
		{"[]byte size:32（方言 → varbinary）", &guardProbeBytesSmall{}, false, "varbinary(32)"},
		{"string size:32（方言 → varchar）", &guardProbeVarchar{}, false, "varchar(32)"},
		{"string 无 type + default（方言兜成 varchar(191)）", &guardProbeStringNoType{}, false, "varchar(191)"},
	}

	d := mySQLGuardDialector()
	cache := &sync.Map{}
	namer := schema.NamingStrategy{}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := schema.Parse(c.model, cache, namer)
			if err != nil {
				t.Fatalf("schema.Parse(%T): %v", c.model, err)
			}
			f := s.LookUpField("F")
			if f == nil {
				t.Fatalf("探针模型里没有字段 F")
			}
			mysqlType := strings.ToLower(d.DataTypeOf(f))
			if !strings.EqualFold(mysqlType, c.wantMySQLType) {
				t.Fatalf("mysql 方言给出类型 %q，want %q（判据的输入变了，本用例的前提要重看）",
					mysqlType, c.wantMySQLType)
			}
			if got := mySQLRejectsLiteralDefault(f); got != c.wantRejected {
				if c.wantRejected {
					t.Fatalf("漏判：%s 在 MySQL 上是 %s，带 default:%q 会被 8.0 以 Error 1101 拒绝，判据却返回 false",
						c.name, mysqlType, f.DefaultValue)
				}
				t.Fatalf("误伤：%s 在 MySQL 上是 %s，允许字面量 DEFAULT，判据却返回 true", c.name, mysqlType)
			}
		})
	}
}
