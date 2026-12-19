package store

// ---------------------------------------------------------------------------
// docs/22 §4.1 / §6 的**存储层**验证（真 SQLite）
//
// 这一组测"只有真库能回答"的东西：
//
//	① 加列的形状：`deprecated_codes_json` 是可空 TEXT、**没有 DDL 默认值**
//	   （MySQL 8 的 TEXT 不接受字面量 DEFAULT —— migrate_text_default_test 的闸门），
//	   且**表数仍是 45**（加列不加表，G5 的计数门禁不动）；
//	② 写侧纪律：两个写版本行的 store 路径（ensureCodeDictV1 种子、
//	   EnsureCodeDictEntries CLI 补码）都把停用列写成 `"[]"`，不是 NULL；
//	③ 读侧兼容：旧行（NULL）读出来当空集，`added_codes_json` 一个字节不变；
//	   写过的停用 JSON 能原样读回。
// ---------------------------------------------------------------------------

import (
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// depVersionPtrs 把 codeDictVersionsOf 的值切片转成指针切片（biz 的判定函数
// 收的是 []*mechops.CodeDictVersion，与 ListDictVersions 的返回一致）。
func depVersionPtrs(rows []mechops.CodeDictVersion) []*mechops.CodeDictVersion {
	out := make([]*mechops.CodeDictVersion, 0, len(rows))
	for i := range rows {
		out = append(out, &rows[i])
	}
	return out
}

// TestDeprecatedCodesColumnShape：列的形状（可空 TEXT、无默认值）+ 表数不变。
func TestDeprecatedCodesColumnShape(t *testing.T) {
	t.Parallel()
	db := codeRequestTestDB(t)
	assertColumns(t, db, "mechops_code_dict_versions", []columnSpec{
		{Name: "deprecated_codes_json", NumType: "text"},
	})
	info := tableInfo(t, db, "mechops_code_dict_versions")
	col, ok := info["deprecated_codes_json"]
	if !ok {
		t.Fatal("mechops_code_dict_versions 缺列 deprecated_codes_json（docs/22 §4.1）")
	}
	if col.NotNull != 0 {
		t.Error("deprecated_codes_json 必须**可空**：加列之前写进去的行是 NULL（旧进程不认识这一列）")
	}
	if col.Dflt != "" {
		t.Errorf("deprecated_codes_json 的 DDL 默认值 = %q，必须为空（MySQL 8 的 TEXT 不接受字面量 DEFAULT，会打挂 AutoMigrate）", col.Dflt)
	}
	// 加列不加表：模型数仍是 45（G5 的计数门禁）。
	if n := len(allModels()); n != mechopsTableCount {
		t.Fatalf("allModels() = %d，want %d（加列不动表数）", n, mechopsTableCount)
	}
	if mechopsTableCount != 45 {
		t.Fatalf("mechopsTableCount = %d，want 45（docs/22 §4.1：方案 A 表数不变）", mechopsTableCount)
	}
}

// TestSeedAndExtendWriteEmptyDeprecatedJSON：两个 store 写侧都写 `"[]"` 而不是 NULL。
//
// 为什么较真：NULL 的含义只有一个 —— "这一行是在加列之前写进去的"。新行再写
// NULL 就把那个含义冲掉了，排查时会当成"漏迁移"（docs/22 §4.1 的写侧纪律）。
func TestSeedAndExtendWriteEmptyDeprecatedJSON(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	// ① 启动种子（ensureCodeDictV1）落的两行 v1。
	rows := codeDictVersionsOf(t, r, biz.DictTypeEquName)
	if len(rows) != 1 {
		t.Fatalf("equ_name 版本数 = %d, want 1（v1 基线）", len(rows))
	}
	if rows[0].DeprecatedCodesJSON == nil || *rows[0].DeprecatedCodesJSON != "[]" {
		t.Errorf("equ_name v1 deprecated_codes_json = %v, want \"[]\"（不写 NULL）", rows[0].DeprecatedCodesJSON)
	}
	// ② CLI 补码（EnsureCodeDictEntries）落的新版。
	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName,
		biz.CodeMetaNewEquNameEntries, 7, "ops@example.test", "T-66c 存量补码")
	if err != nil {
		t.Fatalf("EnsureCodeDictEntries: %v", err)
	}
	if !res.Created {
		t.Fatal("Created = false, want true")
	}
	rows = codeDictVersionsOf(t, r, biz.DictTypeEquName)
	if len(rows) != 2 {
		t.Fatalf("equ_name 版本数 = %d, want 2", len(rows))
	}
	v2 := rows[1]
	if v2.DeprecatedCodesJSON == nil || *v2.DeprecatedCodesJSON != "[]" {
		t.Errorf("v2 deprecated_codes_json = %v, want \"[]\"（CLI 补码也只新增）", v2.DeprecatedCodesJSON)
	}
	if n := len(biz.ParseDictEntries(v2.AddedCodesJSON)); n != 11 {
		t.Errorf("v2 added 条目数 = %d, want 11（停用列不影响新增列）", n)
	}
	// 停用列为空 ⇒ 判定与改动前逐条一致（v1 的 8 条基线仍可用）。
	if !biz.DictHasCode(biz.DictTypeEquName, "SB002", depVersionPtrs(rows), time.Now()) {
		t.Error("停用列为空时 SB002 应仍可用（等价于改动前）")
	}
	// 原生 SQL 确认库里真的是字符串 "[]" 而不是 NULL。
	var raw []struct {
		ID  uint64
		Dep *string
	}
	if err := r.ctx(ctx).Raw(
		`SELECT id, deprecated_codes_json AS dep FROM mechops_code_dict_versions WHERE dict_type = ?`,
		biz.DictTypeEquName).Scan(&raw).Error; err != nil {
		t.Fatalf("raw select: %v", err)
	}
	for _, row := range raw {
		if row.Dep == nil {
			t.Errorf("版本行 id=%d 的 deprecated_codes_json 是 NULL（新行不该写 NULL）", row.ID)
			continue
		}
		if *row.Dep != "[]" {
			t.Errorf("版本行 id=%d 的 deprecated_codes_json = %q, want \"[]\"", row.ID, *row.Dep)
		}
	}
}

// TestDeprecatedCodesJSONRoundTrip：写停用 JSON → 读回原样；旧行 NULL → 空集。
func TestDeprecatedCodesJSONRoundTrip(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	now := time.Now()
	// ① 新行：写一条停用（ST-C01 是 equ_position 的基线，先证它本来可用）。
	before, err := r.ListDictVersions(ctx, biz.DictTypeEquPosition)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if !biz.DictHasCode(biz.DictTypeEquPosition, "ST-C01", before, now) {
		t.Fatal("fixture 有误：ST-C01 本来该可用")
	}
	if err := r.CreateDictVersion(ctx, &mechops.CodeDictVersion{
		DictType:            biz.DictTypeEquPosition,
		Version:             biz.NextDictVersion("v1"),
		AddedCodesJSON:      biz.DictEntriesJSON(nil),
		DeprecatedCodesJSON: codeDictEmptyDeprecatedJSON(),
		EffectiveAt:         now,
		OwnerID:             7,
		Owner:               "ops@example.test",
		Remark:              "停用 ST-C01（试水）",
	}); err != nil {
		t.Fatalf("CreateDictVersion: %v", err)
	}
	// 读回：added 仍是 "[]"、停用是 "[]"（这一版没有真停用）。
	rows := codeDictVersionsOf(t, r, biz.DictTypeEquPosition)
	if len(rows) != 2 {
		t.Fatalf("equ_position 版本数 = %d, want 2", len(rows))
	}
	v2 := rows[1]
	if v2.Version != "v2" || v2.AddedCodesJSON != "[]" {
		t.Errorf("v2 = %q added=%q, want v2/\"[]\"", v2.Version, v2.AddedCodesJSON)
	}
	if v2.DeprecatedCodesJSON == nil || *v2.DeprecatedCodesJSON != "[]" {
		t.Errorf("v2 deprecated = %v, want \"[]\"", v2.DeprecatedCodesJSON)
	}

	// ② 再来一版，这次真停用一条（ST-C01）。
	stopJSON := biz.DictEntriesJSON([]biz.DictEntry{{Code: "ST-C01", Name: "合肥中心"}})
	if err := r.CreateDictVersion(ctx, &mechops.CodeDictVersion{
		DictType:            biz.DictTypeEquPosition,
		Version:             biz.NextDictVersion("v2"),
		AddedCodesJSON:      biz.DictEntriesJSON(nil),
		DeprecatedCodesJSON: &stopJSON,
		EffectiveAt:         now,
		OwnerID:             7,
		Owner:               "ops@example.test",
		Remark:              "停用 ST-C01",
	}); err != nil {
		t.Fatalf("CreateDictVersion (deprecate): %v", err)
	}
	rows = codeDictVersionsOf(t, r, biz.DictTypeEquPosition)
	v3 := rows[len(rows)-1]
	got := biz.DictVersionDeprecatedEntries(&v3)
	if len(got) != 1 || got[0].Code != "ST-C01" || got[0].Name != "合肥中心" {
		t.Fatalf("v3 deprecated = %+v, want [ST-C01 合肥中心]", got)
	}
	// 旧版的 added 一个字节没动（版本是追加式）。
	if n := len(biz.ParseDictEntries(rows[0].AddedCodesJSON)); n != 11 {
		t.Errorf("v1 added 条目数 = %d, want 11（旧版本不许被改写）", n)
	}
	// 判定立刻变化：ST-C01 不可用、也不再是候选。
	after, err := r.ListDictVersions(ctx, biz.DictTypeEquPosition)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if biz.DictHasCode(biz.DictTypeEquPosition, "ST-C01", after, now) {
		t.Error("停用落库后 ST-C01 仍可用（D1）")
	}
	if biz.DictHasCode(biz.DictTypeEquPosition, "ST-01", after, now) == false {
		t.Error("没被停用的 ST-01 不该跟着不可用")
	}

	// ③ 旧行兼容：手工把停用列改回 NULL（模拟加列之前写进去的行），读侧当空集。
	if err := r.ctx(ctx).Exec(
		`UPDATE mechops_code_dict_versions SET deprecated_codes_json = NULL WHERE id = ?`,
		v3.ID).Error; err != nil {
		t.Fatalf("null out deprecated column: %v", err)
	}
	legacy, err := r.ListDictVersions(ctx, biz.DictTypeEquPosition)
	if err != nil {
		t.Fatalf("ListDictVersions (legacy row): %v", err)
	}
	var nullRow *mechops.CodeDictVersion
	for _, v := range legacy {
		if v.ID == v3.ID {
			nullRow = v
		}
	}
	if nullRow == nil {
		t.Fatal("读不到刚被置 NULL 的那一行")
	}
	if nullRow.DeprecatedCodesJSON != nil {
		t.Fatalf("deprecated_codes_json 应读回 nil，got %q", *nullRow.DeprecatedCodesJSON)
	}
	if got := biz.DictVersionDeprecatedEntries(nullRow); len(got) != 0 {
		t.Errorf("NULL 停用列 → %+v, want 空集", got)
	}
	if !biz.DictHasCode(biz.DictTypeEquPosition, "ST-C01", legacy, now) {
		t.Error("停用列被置 NULL 后 ST-C01 应回到可用（NULL 等价于空集）")
	}
}
