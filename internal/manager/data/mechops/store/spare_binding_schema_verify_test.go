package store

// ---------------------------------------------------------------------------
// T-36 / FR-503 存储层验证：两张关系表落地、唯一键语义、有向不自动双向、
// 主数据编码在软删后可重建
//
// 与 spare_schema_verify_test.go 分工：
//
//	那个文件验 T-55 的四张表（列可空性 / 预测列恒 NULL / uk_ssl 列序）；
//	本文件验 T-36 的两张关系表（表数 32 / 两个唯一键的**语义** / enabled 列的
//	默认值坑）。
//
// 刻意不读 documentedIndexes 那份手写清单：本文件从 PRAGMA 与**真实插入行为**
// 两侧取证据 —— 唯一键的列序对了但 delete_marker 落错位置时，"软删后能否重建"
// 这一条会红，而只读索引名的那类断言不会。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestVerifySpareRelationTablesRegistered 是 T-36 的**登记**门禁：
// allModels() 恰好 mechopsTableCount 项，且两张新表都在里面、TableName 钉死。
//
// 表数的双向集合比对由既有的 TestVerifyTableCountMatchesModels
// （symptom_schema_verify_test.go）与 TestVerifyAllModelsMatchesRealSchema
// （spare_schema_verify_test.go）承担 —— 那两个已经改成引用 mechopsTableCount。
// 本用例补的是它们没有的那一半："这两张表在清单里，而且表名没被改过"。
// 只见总数的话，"加了两张表、删了两个别的"照样绿。
func TestVerifySpareRelationTablesRegistered(t *testing.T) {
	t.Parallel()
	if n := len(allModels()); n != mechopsTableCount {
		t.Fatalf("allModels() = %d 项, want %d（migrate.go 的 mechopsTableCount）", n, mechopsTableCount)
	}
	declared := make([]string, 0, len(allModels()))
	for _, m := range allModels() {
		namer, ok := m.(tableNamer)
		if !ok {
			t.Fatalf("allModels() 里的 %T 没有 TableName()", m)
		}
		declared = append(declared, namer.TableName())
	}
	for _, want := range []string{"mechops_spare_fault_bindings", "mechops_spare_substitutes"} {
		found := false
		for _, got := range declared {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("allModels() 里缺少 T-36 的表 %s（当前清单：%v）", want, declared)
		}
	}
	// 表名钉死：改名会让 AutoMigrate 悄悄建出第二张表，而旧表从此没人写。
	for model, want := range map[any]string{
		&mechops.SpareFaultBinding{}: "mechops_spare_fault_bindings",
		&mechops.SpareSubstitute{}:   "mechops_spare_substitutes",
	} {
		if got := model.(tableNamer).TableName(); got != want {
			t.Errorf("%T.TableName() = %q, want %q", model, got, want)
		}
	}
}

// TestVerifySpareRelationIndexColumnOrder 读 PRAGMA 断言两条唯一索引的列序
// （含 delete_marker 收尾）与两条普通索引的列序。
//
// 4 条而不是 2 条：migrate_indexes_test.go 断言的是 documentedIndexes 那份
// 清单（"设计写了什么"），本用例从模型定义反读（"代码里到底建了什么"）。
// 两边都红才算真的错；只红一边说明清单与实现里有一个漏改了。
func TestVerifySpareRelationIndexColumnOrder(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, tc := range []struct {
		index   string
		table   string
		columns []string
		unique  bool
	}{
		{
			index: "uk_spare_binding", table: "mechops_spare_fault_bindings",
			columns: []string{"spare_part_id", "resource_type", "subtype", "fault_code", "delete_marker"},
			unique:  true,
		},
		{
			index: "idx_fb_lookup", table: "mechops_spare_fault_bindings",
			columns: []string{"resource_type", "subtype", "fault_code"},
		},
		{
			index: "uk_spare_sub", table: "mechops_spare_substitutes",
			columns: []string{"part_id", "alt_part_id", "delete_marker"},
			unique:  true,
		},
		{
			index: "idx_sub_alt", table: "mechops_spare_substitutes",
			columns: []string{"alt_part_id"},
		},
	} {
		t.Run(tc.index, func(t *testing.T) {
			cols, unique, table := indexInfo(t, db, tc.index)
			if table != tc.table {
				t.Errorf("%s 挂在 %q, want %q", tc.index, table, tc.table)
			}
			if unique != tc.unique {
				t.Errorf("%s unique = %v, want %v", tc.index, unique, tc.unique)
			}
			if len(cols) != len(tc.columns) {
				t.Fatalf("%s 列 = %v（%d 列）, want %v（%d 列）", tc.index, cols, len(cols), tc.columns, len(tc.columns))
			}
			for i := range tc.columns {
				if cols[i] != tc.columns[i] {
					t.Fatalf("%s 第 %d 列 = %q, want %q（完整列序 %v）", tc.index, i, cols[i], tc.columns[i], cols)
				}
			}
		})
	}
}

// TestBindingUniqueQuad 覆盖 R-36-2 的"四元组重复 → 409"与"软删后可重建"。
//
// 两个方向都要证：
//
//	① 同四元组第二次插入 → errs.ErrConflict（不是静默成功、也不是 500）；
//	② 软删之后同四元组能**重建** —— 这条才是 delete_marker 落在唯一索引末列
//	   的探针：漏掉它，撤销过的绑定永久建不回来，而错误只会说"重复"。
//
// 顺带证"一个故障码可绑多个备件"（R-36-2 原文）：不同 spare_part_id 不冲突。
func TestBindingUniqueQuad(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo := f.repo
	ctx := context.Background()
	first := &mechops.SpareFaultBinding{
		SparePartID: f.part.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 1,
	}
	if err := repo.CreateBinding(ctx, first); err != nil {
		t.Fatalf("first binding: %v", err)
	}
	dup := &mechops.SpareFaultBinding{
		SparePartID: f.part.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 3,
	}
	if err := repo.CreateBinding(ctx, dup); !errIsConflict(err) {
		t.Fatalf("重复四元组必须回 ErrConflict，got %v", err)
	}

	// 一个故障码可绑多个备件：换一件备件就不冲突。
	other := &mechops.SparePart{PartCode: "SP-0008", Name: "摄像机电源（备用型号）", Unit: "个", Enabled: true}
	if err := repo.CreatePart(ctx, other); err != nil {
		t.Fatalf("seed second part: %v", err)
	}
	if err := repo.CreateBinding(ctx, &mechops.SpareFaultBinding{
		SparePartID: other.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 2,
	}); err != nil {
		t.Fatalf("同一故障码绑第二件备件必须成功（R-36-2），got %v", err)
	}

	// 软删后同四元组可重建。
	if err := repo.DeleteBinding(ctx, f.part.ID, first.ID); err != nil {
		t.Fatalf("delete binding: %v", err)
	}
	again := &mechops.SpareFaultBinding{
		SparePartID: f.part.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 1,
	}
	if err := repo.CreateBinding(ctx, again); err != nil {
		t.Fatalf("软删后同四元组必须能重建（uk_spare_binding 末列是 delete_marker），got %v", err)
	}

	// 归属校验：用别的备件 id 删不到这一条（回 404 而不是静默成功）。
	if err := repo.DeleteBinding(ctx, other.ID, again.ID); !errIsNotFound(err) {
		t.Fatalf("binding 不属于该备件时必须 ErrNotFound，got %v", err)
	}
}

// TestSubstituteIsDirected 覆盖 R-36-3 的"有向、不自动双向"。
//
// 这是本切片最容易被"顺手优化"掉的一条：登记 A→B 之后补一条 B→A 看起来是
// 帮用户省事，实际会把一条"只能应急用"的关系变成双向可用 —— 而兼容性往往
// 不对称（大功率电源能顶小功率，反过来会烧坏设备）。
func TestSubstituteIsDirected(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo := f.repo
	ctx := context.Background()
	alt := &mechops.SparePart{PartCode: "SP-0009", Name: "通用摄像机电源", Unit: "个", Enabled: true}
	if err := repo.CreatePart(ctx, alt); err != nil {
		t.Fatalf("seed alt part: %v", err)
	}
	if err := repo.CreateSubstitute(ctx, &mechops.SpareSubstitute{
		PartID: f.part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityEmergency, Remark: "仅临时顶用",
	}); err != nil {
		t.Fatalf("create substitute: %v", err)
	}

	out, err := repo.ListSubstitutes(ctx, f.part.ID, directionOutForTest)
	if err != nil {
		t.Fatalf("list out: %v", err)
	}
	if len(out) != 1 || out[0].AltPartID != alt.ID {
		t.Fatalf("A 的出向关系 = %+v, want 1 条指向 B", out)
	}
	// 反向必须查不到：B→A 不存在。
	reverse, err := repo.ListSubstitutes(ctx, alt.ID, directionOutForTest)
	if err != nil {
		t.Fatalf("list reverse: %v", err)
	}
	if len(reverse) != 0 {
		t.Fatalf("登记 A→B 不该产生 B→A（R-36-3），got %+v", reverse)
	}
	// 但从"谁能顶 B"的方向能看到这条边（idx_sub_alt 的用途）。
	inbound, err := repo.ListSubstitutes(ctx, alt.ID, directionInForTest)
	if err != nil {
		t.Fatalf("list in: %v", err)
	}
	if len(inbound) != 1 || inbound[0].PartID != f.part.ID {
		t.Fatalf("B 的入向关系 = %+v, want 1 条来自 A", inbound)
	}

	// 同向重复 → 409（不静默覆盖）。
	if err := repo.CreateSubstitute(ctx, &mechops.SpareSubstitute{
		PartID: f.part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityFull, Remark: "覆盖成完全兼容",
	}); !errIsConflict(err) {
		t.Fatalf("同向重复必须 ErrConflict（不静默覆盖），got %v", err)
	}
}

// TestSparePartCodeReusableAfterSoftDelete 覆盖 R-36-1 的"编码曾被软删 → 允许
// 重建"，并顺带证明 CreatePart 真的把 enabled=false 写进了库。
//
// 为什么要读库里的列而不是看结构体：GORM 在 SQLite 上用 RETURNING 回读带
// 默认值的列，Create 之后结构体里的 Enabled 可能已经被改写成 true —— 那条
// 路径正是 write_guards.go 记录的历史缺陷（"停用"被静默写成"启用"）。
func TestSparePartCodeReusableAfterSoftDelete(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo := f.repo
	ctx := context.Background()

	// 停用一件备件：库里必须是 false（DDL 默认 true 的坑）。
	if err := repo.CreatePart(ctx, &mechops.SparePart{
		PartCode: "SP-0011", Name: "隧道射流风机皮带", Unit: "条", Enabled: false,
	}); err != nil {
		t.Fatalf("create disabled part: %v", err)
	}
	var enabled int
	if err := f.db.Raw(`SELECT enabled FROM mechops_spare_parts WHERE part_code = ?`, "SP-0011").
		Scan(&enabled).Error; err != nil {
		t.Fatalf("read enabled: %v", err)
	}
	if enabled != 0 {
		t.Fatalf("enabled 落库 = %d, want 0（CreatePart 必须走 createHonoringEnabled，"+
			"否则 GORM 省略 bool 零值、DDL 的 DEFAULT 1 把「停用」写成「启用」）", enabled)
	}

	// 软删这件备件，然后用同一编码重建。
	part, err := repo.GetPartByCode(ctx, "SP-0011")
	if err != nil {
		t.Fatalf("get by code: %v", err)
	}
	if err := f.db.Delete(&mechops.SparePart{}, part.ID).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	// 软删之后 GetPartByCode 必须 NotFound（否则 biz 会拼出一条"被已删除的件
	// 占用"的 409，而 R-36-1 明确允许重建）。
	if _, err := repo.GetPartByCode(ctx, "SP-0011"); !errIsNotFound(err) {
		t.Fatalf("软删后 GetPartByCode 必须 ErrNotFound，got %v", err)
	}
	if err := repo.CreatePart(ctx, &mechops.SparePart{
		PartCode: "SP-0011", Name: "隧道射流风机皮带（重录）", Unit: "条", Enabled: true,
	}); err != nil {
		t.Fatalf("软删后同编码必须能重建（uk_part_code 末列是 delete_marker），got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 小助手：测试内的哨兵判定与方向常量
// ---------------------------------------------------------------------------

// directionOutForTest / directionInForTest 是 biz.DirectionOut/In 的字面量副本。
// store 包的测试可以 import biz（测试文件被 arch-lint 排除在分层检查外），
// 但这两个值本身就是 URL 参数，写死字面量反而能在"有人改了常量值"时一起报错。
const (
	directionOutForTest = "out"
	directionInForTest  = "in"
)

// errIsConflict / errIsNotFound 是 errors.Is 的一行包装（本文件用了十几次，
// 每一处都要写 `err != nil &&` 会把断言的重点淹掉）。
func errIsConflict(err error) bool { return errors.Is(err, errs.ErrConflict) }
func errIsNotFound(err error) bool { return errors.Is(err, errs.ErrNotFound) }

// ---------------------------------------------------------------------------
// SQL 形状：本切片的每个查询都必须真的打到真实列上
// ---------------------------------------------------------------------------

// TestSpareMasterQueriesAgainstRealSchema 是真库上的端到端验证。
//
// 为什么必须有这一条：biz 层的用例全部用 fake，fake 只证明"biz 怎么调用"，
// **证明不了那条 SQL 能跑**。本切片有 9 个手写 SELECT（两个 LEFT JOIN 的读
// 投影、两个 GROUP BY 的汇总、一个 payload 反查），任何一个把别名写错、
// 把 join 条件写反，都会在 fake 全绿的情况下于生产返回空列表 —— 而空列表
// 长得像"还没录数据"。
func TestSpareMasterQueriesAgainstRealSchema(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo := f.repo
	ctx := f.ctx

	// 第二件备件 + 第二张工单：用来区分"这件"与"别的那件"。
	alt := &mechops.SparePart{PartCode: "SP-0008", Name: "备用电源", Unit: "个", Enabled: true}
	if err := repo.CreatePart(ctx, alt); err != nil {
		t.Fatalf("seed alt part: %v", err)
	}
	closed := &mechops.WorkOrder{
		OrderNo: "WO-CLOSED", Title: "已关单", PrimaryResourceID: 1,
		LevelCode: "P3", Status: mechops.OrderClosed, SectionCode: "S01", Dom: "dom:1",
	}
	if err := f.db.Create(closed).Error; err != nil {
		t.Fatalf("seed closed order: %v", err)
	}

	// 库存：两个库位各一行，其中一个低于下限。
	loc2 := &mechops.StockLocation{
		LocationCode: "LOC-S01-S1", LocationType: mechops.LocationTypeStation,
		SectionCode: "S01", Name: "S01 站级柜", Enabled: true, Dom: p1TestDom,
	}
	if err := f.db.Create(loc2).Error; err != nil {
		t.Fatalf("seed second location: %v", err)
	}
	for _, row := range []*mechops.SpareStockLevel{
		{PartID: f.part.ID, LocationID: f.loc.ID, Qty: 10, MinQty: 5, KanbanState: mechops.KanbanStateFull},
		{PartID: f.part.ID, LocationID: loc2.ID, Qty: 1, MinQty: 2, KanbanState: mechops.KanbanStateHalf},
		{PartID: alt.ID, LocationID: f.loc.ID, Qty: 4, MinQty: 0, KanbanState: mechops.KanbanStateFull},
	} {
		if err := f.db.Create(row).Error; err != nil {
			t.Fatalf("seed stock level: %v", err)
		}
	}

	// ---- StockTotal / LowStockLocations ----
	stock, err := repo.StockTotal(ctx, []uint64{f.part.ID, alt.ID})
	if err != nil {
		t.Fatalf("StockTotal: %v", err)
	}
	if stock[f.part.ID] != 11 || stock[alt.ID] != 4 {
		t.Fatalf("StockTotal = %v, want 主件 11 / 备用 4", stock)
	}
	low, err := repo.LowStockLocations(ctx, []uint64{f.part.ID, alt.ID})
	if err != nil {
		t.Fatalf("LowStockLocations: %v", err)
	}
	// 主件有一个库位 qty=1 < min=2 → 计 1；备用的 min=0 不算低（"没设下限"）。
	if low[f.part.ID] != 1 || low[alt.ID] != 0 {
		t.Fatalf("LowStockLocations = %v, want 主件 1 / 备用 0（min_qty=0 不算低）", low)
	}
	// 空入参不能变成 `IN ()` 语法错。
	if _, err := repo.StockTotal(ctx, nil); err != nil {
		t.Fatalf("空 partIDs 必须返回空 map 而不是语法错：%v", err)
	}

	// ---- 汇总重算：把缓存列写成错的，再按明细校正 ----
	if err := f.db.Model(&mechops.SparePart{}).Where("id = ?", f.part.ID).
		UpdateColumn("stock", 99).Error; err != nil {
		t.Fatalf("corrupt stock: %v", err)
	}
	before, after, err := repo.RecountPartStock(ctx, f.part.ID)
	if err != nil {
		t.Fatalf("RecountPartStock: %v", err)
	}
	if before != 99 || after != 11 {
		t.Fatalf("RecountPartStock = (%d, %d), want (99, 11)", before, after)
	}
	var cached int
	if err := f.db.Raw(`SELECT stock FROM mechops_spare_parts WHERE id = ?`, f.part.ID).Scan(&cached).Error; err != nil {
		t.Fatalf("read stock: %v", err)
	}
	if cached != 11 {
		t.Fatalf("重算后库里的 stock = %d, want 11", cached)
	}

	// ---- 绑定：读投影必须带出备件的展示列与状态 ----
	if err := repo.CreateBinding(ctx, &mechops.SpareFaultBinding{
		SparePartID: f.part.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 2, Note: "含支架",
	}); err != nil {
		t.Fatalf("CreateBinding: %v", err)
	}
	rows, err := repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", Subtype: "dome", FaultCode: "camera_offline",
	})
	if err != nil {
		t.Fatalf("ListBindingsByFault: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("ListBindingsByFault = %d 行, want 1", len(rows))
	}
	row := rows[0]
	if row.PartCode != f.part.PartCode || row.PartName != f.part.Name || row.Unit != f.part.Unit {
		t.Fatalf("绑定投影缺备件展示列：%+v", row)
	}
	if !row.PartEnabled || row.PartDiscontinued {
		t.Fatalf("绑定投影的状态位错了：enabled=%v discontinued=%v", row.PartEnabled, row.PartDiscontinued)
	}
	if row.QtyPerRepair != 2 || row.Note != "含支架" {
		t.Fatalf("绑定投影丢了用量/备注：%+v", row)
	}
	// subtype 的语义（DT-C-05 改了它，2026-xx 验收回归）：**空串 = 不过滤**。
	//
	// 这里原来断言"查 \"\" 不该命中 \"dome\"（窄匹配）"—— 那条窄语义要求调用方
	// 总是带 subtype，而工单详情的设备子类型是可缺省的。缺省回空集的后果在 47
	// 上被现场读成"这台设备没有可换件"（同一份数据带 subtype=dome 有 1 条）。
	// 新语义：省略 subtype 返回该 (resource_type, fault_code) 下的全部绑定。
	generic, err := repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", FaultCode: "camera_offline",
	})
	if err != nil {
		t.Fatalf("ListBindingsByFault(generic): %v", err)
	}
	if len(generic) != 1 {
		t.Fatalf("subtype 省略 = 不过滤，应当命中 subtype=dome 的那条，got %d 行", len(generic))
	}
	if generic[0].ID != row.ID || generic[0].Subtype != "dome" {
		t.Fatalf("省略 subtype 命中的行不对：%+v（期望 id=%d subtype=dome）", generic[0], row.ID)
	}
	// 另一个故障码不能被捎带进来（不过滤的是 subtype，不是 fault_code）。
	other, err := repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", FaultCode: "camera_tamper",
	})
	if err != nil {
		t.Fatalf("ListBindingsByFault(other fault): %v", err)
	}
	if len(other) != 0 {
		t.Fatalf("fault_code 仍然必须精确匹配，got %d 行", len(other))
	}
	all, err := repo.ListBindings(ctx, f.part.ID)
	if err != nil {
		t.Fatalf("ListBindings: %v", err)
	}
	if len(all) != 1 || all[0].ID != row.ID {
		t.Fatalf("ListBindings = %+v, want 1 行", all)
	}

	// ---- 替代关系：out / in 两个方向各走一条索引 ----
	if err := repo.CreateSubstitute(ctx, &mechops.SpareSubstitute{
		PartID: f.part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityAdapted, Remark: "需加装转接件",
	}); err != nil {
		t.Fatalf("CreateSubstitute: %v", err)
	}
	out, err := repo.ListSubstitutes(ctx, f.part.ID, biz.DirectionOut)
	if err != nil {
		t.Fatalf("ListSubstitutes(out): %v", err)
	}
	if len(out) != 1 || out[0].AltPartID != alt.ID {
		t.Fatalf("out = %+v, want 一条指向备用件", out)
	}
	if out[0].AltPartCode != alt.PartCode || !out[0].AltEnabled || out[0].AltDiscontinued {
		t.Fatalf("替代投影缺替代件的展示列/状态：%+v", out[0])
	}
	in, err := repo.ListSubstitutes(ctx, alt.ID, biz.DirectionIn)
	if err != nil {
		t.Fatalf("ListSubstitutes(in): %v", err)
	}
	if len(in) != 1 || in[0].PartID != f.part.ID {
		t.Fatalf("in = %+v, want 一条来自主件", in)
	}
	// 反方向没有登记 → out 查备用件必须是空。
	if rev, err := repo.ListSubstitutes(ctx, alt.ID, biz.DirectionOut); err != nil || len(rev) != 0 {
		t.Fatalf("反方向的 out = %+v err=%v, want 空（有向不自动双向）", rev, err)
	}

	// ---- PartQtyAt：只算给定库位 ----
	qty, err := repo.PartQtyAt(ctx, f.loc.ID, []uint64{f.part.ID, alt.ID})
	if err != nil {
		t.Fatalf("PartQtyAt: %v", err)
	}
	if qty[f.part.ID] != 10 || qty[alt.ID] != 4 {
		t.Fatalf("PartQtyAt(中心库) = %v, want 主件 10 / 备用 4（不是跨库位合计 11）", qty)
	}

	// ---- 停产影响面：只数**未完成**工单，且按工单去重 ----
	for _, ev := range []struct {
		orderID uint64
		payload string
	}{
		{f.order.ID, `{"spare_part_id":` + uintToStr(f.part.ID) + `,"qty":1}`},
		{f.order.ID, `{"spare_part_id":` + uintToStr(f.part.ID) + `,"qty":2}`}, // 同一张单领两次
		{closed.ID, `{"spare_part_id":` + uintToStr(f.part.ID) + `,"qty":1}`},  // 已关单，不算
		{f.order.ID, `{"spare_part_id":` + uintToStr(alt.ID) + `,"qty":1}`},    // 别的件，不算
	} {
		ev := &mechops.WorkOrderEvent{
			OrderID: ev.orderID, EventType: mechops.WOEventPartIssued,
			FromStatus: mechops.OrderProcessing, ToStatus: mechops.OrderProcessing,
			Source: mechops.EventSourceAPI, PayloadJSON: ev.payload,
		}
		if err := f.db.Create(ev).Error; err != nil {
			t.Fatalf("seed part_issued event: %v", err)
		}
	}
	refs, truncated, err := repo.OpenOrderRefs(ctx, f.part.ID, 100)
	if err != nil {
		t.Fatalf("OpenOrderRefs: %v", err)
	}
	if refs != 1 || truncated {
		t.Fatalf("OpenOrderRefs = (%d, %v), want (1, false)：同一张在途单领两次仍算 1 张，已关单不算", refs, truncated)
	}
	if _, trunc, err := repo.OpenOrderRefs(ctx, f.part.ID, 1); err != nil || !trunc {
		t.Fatalf("扫满上限时 truncated 必须为 true（got %v err=%v）", trunc, err)
	}

	// ---- 停产：幂等，不改日期 ----
	at := time.Now()
	changed, err := repo.DiscontinuePart(ctx, f.part.ID, at)
	if err != nil || !changed {
		t.Fatalf("DiscontinuePart = (%v, %v), want (true, nil)", changed, err)
	}
	changed, err = repo.DiscontinuePart(ctx, f.part.ID, at.Add(time.Hour))
	if err != nil || changed {
		t.Fatalf("重复停产必须幂等 (false, nil)，got (%v, %v)", changed, err)
	}
	part, err := repo.GetPart(ctx, f.part.ID)
	if err != nil {
		t.Fatalf("GetPart: %v", err)
	}
	// 比 Unix 秒而不是 Equal：SQLite 的 DATETIME 只保留到毫秒，纳秒必然丢。
	if part.DiscontinuedAt == nil || part.DiscontinuedAt.Unix() != at.Unix() {
		t.Fatalf("停产日期被改写了：%v（want %v）", part.DiscontinuedAt, at)
	}

	// ---- ListParts 的三种过滤 ----
	page, total, err := repo.ListParts(ctx, biz.SparePartQuery{Page: biz.Page{Page: 1, PageSize: 20}, Q: "SP-000"})
	if err != nil {
		t.Fatalf("ListParts: %v", err)
	}
	if total != 2 || len(page) != 2 {
		t.Fatalf("ListParts(q=SP-000) = %d/%d, want 2/2", len(page), total)
	}
	live := false
	if _, total, err = repo.ListParts(ctx, biz.SparePartQuery{Page: biz.Page{Page: 1, PageSize: 20}, Discontinued: &live}); err != nil {
		t.Fatalf("ListParts(discontinued=false): %v", err)
	}
	if total != 1 {
		t.Fatalf("discontinued=false 命中 %d, want 1（只有备用件还没停产）", total)
	}
	enabled := true
	if _, total, err = repo.ListParts(ctx, biz.SparePartQuery{Page: biz.Page{Page: 1, PageSize: 20}, Enabled: &enabled}); err != nil {
		t.Fatalf("ListParts(enabled=true): %v", err)
	}
	if total != 2 {
		t.Fatalf("enabled=true 命中 %d, want 2", total)
	}
}

// uintToStr 让上面的 payload 拼接不必 import strconv（本文件只此一处用）。
func uintToStr(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// TestListBindingsSoftDeleteIsInvisible 是"撤销绑定/替代后读路径不再返回"的
// 最小证据：软删过的行如果还出现在读投影里，替代推荐会推荐一条已撤销的关系。
func TestListBindingsSoftDeleteIsInvisible(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo := f.repo
	ctx := f.ctx
	alt := &mechops.SparePart{PartCode: "SP-0008", Name: "备用电源", Unit: "个", Enabled: true}
	if err := repo.CreatePart(ctx, alt); err != nil {
		t.Fatalf("seed alt: %v", err)
	}
	binding := &mechops.SpareFaultBinding{
		SparePartID: f.part.ID, ResourceType: "camera", FaultCode: "camera_offline", QtyPerRepair: 1,
	}
	if err := repo.CreateBinding(ctx, binding); err != nil {
		t.Fatalf("CreateBinding: %v", err)
	}
	sub := &mechops.SpareSubstitute{
		PartID: f.part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityFull, Remark: "可直接装",
	}
	if err := repo.CreateSubstitute(ctx, sub); err != nil {
		t.Fatalf("CreateSubstitute: %v", err)
	}
	if err := repo.DeleteBinding(ctx, f.part.ID, binding.ID); err != nil {
		t.Fatalf("DeleteBinding: %v", err)
	}
	if err := repo.DeleteSubstitute(ctx, f.part.ID, sub.ID); err != nil {
		t.Fatalf("DeleteSubstitute: %v", err)
	}
	if rows, err := repo.ListBindings(ctx, f.part.ID); err != nil || len(rows) != 0 {
		t.Fatalf("软删后绑定列表 = %d 行 err=%v, want 0", len(rows), err)
	}
	if rows, err := repo.ListSubstitutes(ctx, f.part.ID, biz.DirectionOut); err != nil || len(rows) != 0 {
		t.Fatalf("软删后替代列表 = %d 行 err=%v, want 0", len(rows), err)
	}
	// 软删过的行不该挡住"重新登记同一条"（uk 末列是 delete_marker）。
	if err := repo.CreateBinding(ctx, &mechops.SpareFaultBinding{
		SparePartID: f.part.ID, ResourceType: "camera", FaultCode: "camera_offline", QtyPerRepair: 2,
	}); err != nil {
		t.Fatalf("软删后同四元组必须能重建：%v", err)
	}
}

// TestProjectionExposesSoftDeletedFlag 覆盖 QA 验证发现的缺口在**存储层**的落点：
// 读投影必须把"主数据已软删"取出来，否则一件已删的备件在投影里长得和"完全
// 在用"一模一样（enabled 照样是 1、discontinued_at 照样是 NULL）。
//
// 为什么只能在真库证：这个标志是一条 SQL 表达式
// （`p.id IS NULL OR COALESCE(p.delete_marker,0) <> 0`），fake 里没有 SQL。
func TestProjectionExposesSoftDeletedFlag(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo, ctx := f.repo, f.ctx
	alt := &mechops.SparePart{PartCode: "SP-0008", Name: "备用电源", Unit: "个", Enabled: true}
	if err := repo.CreatePart(ctx, alt); err != nil {
		t.Fatalf("seed alt: %v", err)
	}
	if err := repo.CreateBinding(ctx, &mechops.SpareFaultBinding{
		SparePartID: f.part.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 2,
	}); err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	if err := repo.CreateSubstitute(ctx, &mechops.SpareSubstitute{
		PartID: f.part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityFull, Remark: "可直接装",
	}); err != nil {
		t.Fatalf("seed substitute: %v", err)
	}

	// 软删之前：三个状态位都是"在用"。
	rows, err := repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", Subtype: "dome", FaultCode: "camera_offline",
	})
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListBindingsByFault = %d 行 err=%v, want 1", len(rows), err)
	}
	if rows[0].PartDeleted {
		t.Fatal("没软删时 part_deleted 必须为 false")
	}

	// 软删主数据之后：part_deleted 必须翻成 true（其余两列不变 —— 这正是
	// "已删"与"在用"在旧投影里分不开的原因）。
	if err := f.db.Delete(&mechops.SparePart{}, f.part.ID).Error; err != nil {
		t.Fatalf("soft delete part: %v", err)
	}
	rows, err = repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", Subtype: "dome", FaultCode: "camera_offline",
	})
	if err != nil || len(rows) != 1 {
		t.Fatalf("store 不做过滤（过滤在 biz），ListBindingsByFault = %d 行 err=%v", len(rows), err)
	}
	if !rows[0].PartDeleted {
		t.Fatalf("软删后 part_deleted 必须为 true：%+v", rows[0])
	}
	if !rows[0].PartEnabled || rows[0].PartDiscontinued {
		t.Fatalf("软删后另两列不该变（enabled=%v discontinued=%v）—— 这正是必须单独取 part_deleted 的理由",
			rows[0].PartEnabled, rows[0].PartDiscontinued)
	}

	// 替代投影同理（这里是 alt 端）。
	subs, err := repo.ListSubstitutes(ctx, f.part.ID, biz.DirectionOut)
	if err != nil || len(subs) != 1 {
		t.Fatalf("ListSubstitutes = %d 行 err=%v", len(subs), err)
	}
	if subs[0].AltDeleted {
		t.Fatal("没软删替代件时 alt_deleted 必须为 false")
	}
	if err := f.db.Delete(&mechops.SparePart{}, alt.ID).Error; err != nil {
		t.Fatalf("soft delete alt: %v", err)
	}
	subs, err = repo.ListSubstitutes(ctx, f.part.ID, biz.DirectionOut)
	if err != nil || len(subs) != 1 {
		t.Fatalf("ListSubstitutes = %d 行 err=%v", len(subs), err)
	}
	if !subs[0].AltDeleted {
		t.Fatalf("软删替代件后 alt_deleted 必须为 true：%+v", subs[0])
	}
	// 而且维护视图仍能列出这个已软删备件的关系（孤儿关系要能清理）。
	if rows, err := repo.ListBindings(ctx, f.part.ID); err != nil || len(rows) != 1 {
		t.Fatalf("ListBindings(已软删主数据) = %d 行 err=%v, want 1", len(rows), err)
	}
}
