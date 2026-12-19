package store

// ---------------------------------------------------------------------------
// QA 独立验证文件（不是工程师写的守卫，命名带 qa 后缀以免与本包任何符号冲突）。
//
// 目的：在**不连 MySQL** 的前提下，用 gorm mysql 方言自己的 DataTypeOf 作为
// 权威判据，回答两个问题：
//
//	① 工程师的 mySQLRejectsLiteralDefault 判别力够不够（会不会漏判 / 误伤）？
//	② 当前 41 张表里，到底有多少列的 MySQL 类型落在 BLOB/TEXT/JSON/GEOMETRY
//	   族里（即"带 default 就会 Error 1101"的列），守卫是不是真的扫到了它们？
//
// 权威来源：gorm.io/driver/mysql@v1.6.0 mysql.go
//   - getSchemaStringType：size>=65536&&<=2^24 → mediumtext；size>2^24 或
//     size<=0 → longtext；其余 varchar(size)；**size==0 且 HasDefaultValue 时
//     方言会自己把 size 兜成 191 → varchar(191)**（所以"没写 type 的 string
//     带 default"在 MySQL 上其实是合法的，不是漏判）。
//   - getSchemaBytesType：size<65536 → varbinary(size)；否则 mediumblob/longblob。
// ---------------------------------------------------------------------------

import (
	"strings"
	"sync"
	"testing"

	"gorm.io/driver/mysql"
	"gorm.io/gorm/schema"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// qaMySQLDialector 拿一个**不连库**的 mysql 方言实例；DataTypeOf 只读 field 与
// dialector 自身的默认值，不碰 ConnPool，因此可以用作纯函数判据。
func qaMySQLDialector() mysql.Dialector {
	prec := 3
	return mysql.Dialector{
		Config: &mysql.Config{
			SkipInitializeWithVersion: true,
			DefaultDatetimePrecision:  &prec,
		},
	}
}

// qaMySQLRejectsLiteralDefault 是"权威版"判据：直接问 mysql 方言这一列会落成
// 什么类型，再看类型族是否属于 MySQL 8.0 拒绝字面量 DEFAULT 的那一族。
//
// ⚠️ 按 MySQL 文档**枚举** BLOB / TEXT 族全部成员（含 tiny|medium|long 前缀
// 的成员）—— 前缀匹配对这类"族名后面还能再挂前后缀"的类型天生是错的：第一版
// 工程师判据就是 `HasPrefix(base,"text")`，于是漏掉 mediumtext / longtext /
// tinytext / longblob（QA 回归 P1，工程师已在 migrate_text_default_test.go 里
// 改成"方言 DataTypeOf + 全枚举"）。本文件保留一份**独立实现的白名单**，作用是
// 与工程师那份互为对照：两份判据同错才可能同时放过。
var qaRejectedTypeNames = map[string]bool{
	"tinytext": true, "text": true, "mediumtext": true, "longtext": true,
	"tinyblob": true, "blob": true, "mediumblob": true, "longblob": true,
	"json":     true,
	"geometry": true, "point": true, "linestring": true, "polygon": true,
	"multipoint": true, "multilinestring": true, "multipolygon": true,
	"geomcollection": true, "geometrycollection": true,
}

func qaMySQLRejectsLiteralDefault(d mysql.Dialector, field *schema.Field) (bool, string) {
	dt := strings.ToLower(d.DataTypeOf(field))
	base := dt
	if i := strings.IndexByte(base, '('); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimSpace(base)
	return qaRejectedTypeNames[base], dt
}

// qaProbeModel 用一组只在本文件里出现的合成字段，探测判据的判别力。
// 每个字段一个独立 struct，避免同名字段被 GORM 合并。
type qaProbeText struct {
	F string `gorm:"column:f;type:text;not null;default:'{}'"`
}
type qaProbeMediumText struct {
	F string `gorm:"column:f;type:mediumtext;not null;default:'{}'"`
}
type qaProbeLongText struct {
	F string `gorm:"column:f;type:longtext;not null;default:'{}'"`
}
type qaProbeTinyText struct {
	F string `gorm:"column:f;type:tinytext;not null;default:''"`
}
type qaProbeBlob struct {
	F []byte `gorm:"column:f;type:blob;not null;default:'x'"`
}
type qaProbeLongBlob struct {
	F []byte `gorm:"column:f;type:longblob;not null;default:'x'"`
}
type qaProbeJSON struct {
	F string `gorm:"column:f;type:json;not null;default:'{}'"`
}
type qaProbeGeometry struct {
	F string `gorm:"column:f;type:geometry;not null"`
}
type qaProbeBytesNoType struct {
	F []byte `gorm:"column:f;not null;default:'x'"`
}
type qaProbeBytesSmallSize struct {
	F []byte `gorm:"column:f;size:32;not null;default:'x'"`
}
type qaProbeVarchar struct {
	F string `gorm:"column:f;size:32;not null;default:''"`
}
type qaProbeStringBigSize struct {
	F string `gorm:"column:f;size:70000;not null;default:'{}'"`
}
type qaProbeStringNoType struct {
	F string `gorm:"column:f;not null;default:'{}'"`
}

// TestQAGuardDiscriminatesTextFamily 记录判据在 13 种形态上的判定，并与 mysql
// 方言的权威结论逐行对照。**只记录不失败**：这是取证报告，红/绿由结论给出。
func TestQAGuardDiscriminatesTextFamily(t *testing.T) {
	t.Parallel()

	d := qaMySQLDialector()
	cache := &sync.Map{}
	namer := schema.NamingStrategy{}

	// wantAuthoritative 是"MySQL 8.0 会不会拒绝这一列的 DEFAULT"的权威答案。
	cases := []struct {
		name              string
		model             any
		wantAuthoritative bool
	}{
		{"type:text + default:'{}'", &qaProbeText{}, true},
		{"type:mediumtext + default:'{}'", &qaProbeMediumText{}, true},
		{"type:longtext + default:'{}'", &qaProbeLongText{}, true},
		{"type:tinytext + default:''", &qaProbeTinyText{}, true},
		{"type:blob + default", &qaProbeBlob{}, true},
		{"type:longblob + default", &qaProbeLongBlob{}, true},
		{"type:json + default:'{}'", &qaProbeJSON{}, true},
		{"type:geometry（无 default）", &qaProbeGeometry{}, true},
		{"[]byte 无 type + default", &qaProbeBytesNoType{}, true},
		{"[]byte size:32（→varbinary）+ default", &qaProbeBytesSmallSize{}, false},
		{"string size:32（→varchar）+ default", &qaProbeVarchar{}, false},
		{"string size:70000（→mediumtext）+ default", &qaProbeStringBigSize{}, true},
		{"string 无 type + default（方言兜成 varchar(191)）", &qaProbeStringNoType{}, false},
	}

	gapCount, falsePositiveCount := 0, 0
	for _, c := range cases {
		s, err := schema.Parse(c.model, cache, namer)
		if err != nil {
			t.Fatalf("schema.Parse(%T): %v", c.model, err)
		}
		f := s.LookUpField("F")
		if f == nil {
			t.Fatalf("%s: 找不到字段 F", c.name)
		}
		guard := mySQLRejectsLiteralDefault(f) // 工程师的判据（现在是方言 DataTypeOf + 全枚举）
		auth, dt := qaMySQLRejectsLiteralDefault(d, f)
		if auth != c.wantAuthoritative {
			t.Errorf("%s: 权威判据给出 %v，测试自己期望 %v（mysql 类型 %s）——本用例的期望写错了",
				c.name, auth, c.wantAuthoritative, dt)
		}
		verdict := "一致"
		switch {
		case auth && !guard:
			verdict = "❌ 漏判（MySQL 会 Error 1101，守卫不拦）"
			gapCount++
		case !auth && guard:
			verdict = "⚠️ 误伤（MySQL 允许 DEFAULT，守卫却拦）"
			falsePositiveCount++
		}
		t.Logf("%-52s mysql类型=%-18s mysql拒绝=%-5v 守卫=%-5v %s",
			c.name, dt, auth, guard, verdict)
	}
	t.Logf("汇总：漏判 %d 例，误伤 %d 例（合计 %d 例探测）", gapCount, falsePositiveCount, len(cases))
}

// TestQAAuthoritativeSweepOverAllModels 用 mysql 方言的类型做一次全量扫描：
// allModels() 里任何一列，只要 MySQL 侧会落成 BLOB/TEXT/JSON/GEOMETRY 族，
// 就不许带 default。它用的是本文件自己的独立白名单（不是调工程师那个判据），
// 所以是"防两份判据同时写错"的第二道闸门。
func TestQAAuthoritativeSweepOverAllModels(t *testing.T) {
	t.Parallel()

	d := qaMySQLDialector()
	cache := &sync.Map{}
	namer := schema.NamingStrategy{}

	models := allModels()
	if len(models) == 0 {
		t.Fatal("allModels() 为空：AutoMigrate 面是空的，本测试没有保护任何东西")
	}

	textLikeCols := 0
	guardCaught, authoritativeCaught := 0, 0
	for _, m := range models {
		s, err := schema.Parse(m, cache, namer)
		if err != nil {
			t.Fatalf("schema.Parse(%T): %v", m, err)
		}
		for _, f := range s.Fields {
			auth, dt := qaMySQLRejectsLiteralDefault(d, f)
			if !auth {
				continue
			}
			textLikeCols++
			if mySQLRejectsLiteralDefault(f) {
				guardCaught++
			}
			if !f.HasDefaultValue {
				continue
			}
			authoritativeCaught++
			t.Errorf("%s.%s（column %s，MySQL 类型 %s）带着 default:%q：MySQL 8.0 会以 Error 1101 拒绝建表",
				s.Name, f.Name, f.DBName, dt, f.DefaultValue)
		}
	}

	t.Logf("allModels()=%d 张模型，扫描到 MySQL 侧属 BLOB/TEXT/JSON/GEOMETRY 族的列 %d 个；"+
		"工程师那条判据（方言 DataTypeOf + 全枚举）也判为族的 %d 个，两份判据不一致的 %d 个（应为 0）；"+
		"本扫描用独立白名单，防的是两份判据同时写错",
		len(models), textLikeCols, guardCaught, textLikeCols-guardCaught)

	if textLikeCols < 20 {
		t.Fatalf("只扫到 %d 个 TEXT 族列：扫描面异常（本库现在实测应有几十个），守卫已失效", textLikeCols)
	}
	if authoritativeCaught != 0 {
		t.Fatalf("有 %d 个 TEXT 族列带 default", authoritativeCaught)
	}
}

// TestQAAllThreeTablesInScanScope 钉住"三张表确实在 allModels() 的扫描面内"。
// 只要有一张被移出 AutoMigrate，工程师那条守卫的覆盖面就是残的，这里立刻红。
func TestQAAllThreeTablesInScanScope(t *testing.T) {
	t.Parallel()

	cache := &sync.Map{}
	namer := schema.NamingStrategy{}

	tables := map[string]bool{}
	for _, m := range allModels() {
		s, err := schema.Parse(m, cache, namer)
		if err != nil {
			t.Fatalf("schema.Parse(%T): %v", m, err)
		}
		tables[s.Table] = true
	}

	// 三张表必须都在，且必须分别是这三个模型（不是同名空壳）。
	for _, want := range []string{"mechops_functional_assets", "mechops_knowledge_entries", "mechops_technicians"} {
		if !tables[want] {
			t.Errorf("allModels() 里没有 %s：守卫扫不到这张表", want)
		}
	}

	// 三列必须都还在，且类型仍是 text、仍是 not null、且没有 default。
	specs := []struct {
		model  any
		column string
	}{
		{&mechops.FunctionalAsset{}, "redundancy_rules_json"},
		{&mechops.KnowledgeEntry{}, "tags_json"},
		{&mechops.Technician{}, "skills_json"},
	}
	for _, sp := range specs {
		s, err := schema.Parse(sp.model, cache, namer)
		if err != nil {
			t.Fatalf("schema.Parse(%T): %v", sp.model, err)
		}
		var f *schema.Field
		for _, cand := range s.Fields {
			if cand.DBName == sp.column {
				f = cand
				break
			}
		}
		if f == nil {
			t.Errorf("%s: 列 %s 不存在", s.Table, sp.column)
			continue
		}
		if f.HasDefaultValue {
			t.Errorf("%s.%s 又带上了 default:%q", s.Table, sp.column, f.DefaultValue)
		}
		if !f.NotNull {
			t.Errorf("%s.%s 不再 not null", s.Table, sp.column)
		}
		if dt := strings.ToLower(string(f.DataType)); dt != "text" {
			t.Errorf("%s.%s 的 type 变成了 %q，want text", s.Table, sp.column, dt)
		}
		t.Logf("%s.%s: type=%s notnull=%v hasDefault=%v", s.Table, sp.column, f.DataType, f.NotNull, f.HasDefaultValue)
	}
}

// TestQAZeroValueRowStillInserts 是"去掉 default 之后没把写入打坏"的行为证据：
// not null + 无默认值的列，只要 GORM 显式写零值就仍然插得进去（去掉 default
// 的真实风险不是 AutoMigrate，而是"某些路径省略这一列 → 1078/NOT NULL 报错"）。
//
// 顺带记录一个**可观测变化**：手工 POST 建 FA（biz.CreateFA 不碰
// RedundancyRulesJSON）时，这一列过去会被 GORM 省略、由 DB 默认值落成 '{}'，
// 现在落成 ”。两者解析等价（ParseFAStateGroups 对 ” 与 '{}' 都返回 nil），
// 但 API 返回的字符串与库里的字节从 "{}" 变成 ""。
func TestQAZeroValueRowStillInserts(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	fa := &mechops.FunctionalAsset{
		FaCode:  "QA-TEXTDEF-0001",
		FaType:  "qa_probe_type",
		Pattern: mechops.FaPatternNode,
	}
	if err := db.Create(fa).Error; err != nil {
		t.Fatalf("零值 FA 插入失败（not null 但无默认值的列没有被显式写值）：%v", err)
	}

	var raw string
	if err := db.Raw(`SELECT redundancy_rules_json FROM mechops_functional_assets WHERE fa_code = ?`,
		fa.FaCode).Scan(&raw).Error; err != nil {
		t.Fatalf("回读 redundancy_rules_json: %v", err)
	}
	if groups := biz.ParseFAStateGroups(raw); len(groups) != 0 {
		t.Fatalf("落库值 %q 解析出 %v，want 空（无组规则）", raw, groups)
	}
	t.Logf("手工建 FA 时 redundancy_rules_json 落库值 = %q（修复前是 DB 默认值 {}），解析侧一致", raw)
}
