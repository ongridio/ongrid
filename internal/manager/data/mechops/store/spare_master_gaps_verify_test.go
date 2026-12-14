package store

// ---------------------------------------------------------------------------
// QA 独立验证补充（T-36 备件主线复核）：五个"只测了一半"的缺口
//
// 本文件只补既有用例没有覆盖到的行为，不重写别人的断言。每条都对准一个
// **真实库上才会暴露**的事实 —— biz 层的 fake 无法伪造唯一索引、DDL 默认值
// 与"软删后重建"这三类东西：
//
//	① 替代关系软删后**重建同一条有向边**（uk_spare_sub 末列 delete_marker）。
//	   既有用例只对绑定做了这一条（TestBindingUniqueQuad /
//	   TestListBindingsSoftDeleteIsInvisible），替代侧只验了"软删后读不到"，
//	   没有验"能重新登记" —— 而后者才是 delete_marker 落末列的理由。
//	② UpdatePart 改 part_code 撞在用行 → ErrConflict（R-36-1 的"编码重复 409"
//	   在**编辑**路径上的那一半；设计 §3.1 UpdateSparePart 明确写了"同 409"）。
//	   既有 409 用例只覆盖 CreateSparePart。
//	③ UpdatePart 把 enabled 写成 false 必须真的落库（设计 §8.4 的第二个坑：
//	   结构体式 Updates 会省略 bool 零值，走 map 才安全）。
//	④ mechops_spare_parts.enabled 的 DDL 形状（NOT NULL DEFAULT true）与
//	   "省略该列的 INSERT 落成启用"—— 滚动发布期间旧进程就是这么写的。
//	⑤ 停用 / 停产之后备件**仍然读得到、库存仍然在**：这是 R-36-1「停用/停产
//	   仍可被领用」在 T-36 侧唯一能验证的前置条件（真正的扣减在 T-37）。
//
// 另外给表数门禁补一条**不依赖 mechopsTableCount 常量**的三方比对：
// allModels() ↔ SQLite 真实表集合。这样即使有人把常量与某条断言一起改掉，
// 这一条仍然会红。
// ---------------------------------------------------------------------------

import (
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestVerifySubstituteRecreateAfterSoftDelete 覆盖 R-36-3 与 uk_spare_sub 的
// 末列语义：撤销一条替代关系之后，同一条**有向边**必须能重新登记。
//
// 为什么必须验"重建"而不只是"读不到"：唯一索引里已删的那一行仍然在，
// delete_marker 不落末列时，重新登记会以 409 的形式失败，而错误信息只会说
// "重复"—— 于是"撤销错了想改回来"这条业务永久走不通，且没人能从报错里看出
// 原因。
func TestVerifySubstituteRecreateAfterSoftDelete(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo, ctx := f.repo, f.ctx
	alt := &mechops.SparePart{PartCode: "SP-0100", Name: "通用摄像机电源", Unit: "个", Enabled: true}
	if err := repo.CreatePart(ctx, alt); err != nil {
		t.Fatalf("seed alt part: %v", err)
	}

	first := &mechops.SpareSubstitute{
		PartID: f.part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityEmergency, Remark: "临时顶用",
	}
	if err := repo.CreateSubstitute(ctx, first); err != nil {
		t.Fatalf("create substitute: %v", err)
	}
	// 同向重复仍然必须是 409（撤销之前，边还在）。
	if err := repo.CreateSubstitute(ctx, &mechops.SpareSubstitute{
		PartID: f.part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityFull, Remark: "覆盖",
	}); !errIsConflict(err) {
		t.Fatalf("同向重复必须 ErrConflict，got %v", err)
	}

	if err := repo.DeleteSubstitute(ctx, f.part.ID, first.ID); err != nil {
		t.Fatalf("delete substitute: %v", err)
	}
	// 撤销之后读路径必须干净（推荐不能推荐一条已撤销的关系）。
	if rows, err := repo.ListSubstitutes(ctx, f.part.ID, directionOutForTest); err != nil || len(rows) != 0 {
		t.Fatalf("软删后出向列表 = %d 行 err=%v, want 0", len(rows), err)
	}

	// 同一条边重新登记 —— delete_marker 落末列才成立。
	again := &mechops.SpareSubstitute{
		PartID: f.part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityFull, Remark: "加装转接件后完全兼容",
	}
	if err := repo.CreateSubstitute(ctx, again); err != nil {
		t.Fatalf("软删后同向替代必须能重建（uk_spare_sub 末列是 delete_marker），got %v", err)
	}
	if again.ID == 0 || again.ID == first.ID {
		t.Fatalf("重建必须是一条新行（id=%d，被撤销的那条是 %d）", again.ID, first.ID)
	}

	rows, err := repo.ListSubstitutes(ctx, f.part.ID, directionOutForTest)
	if err != nil {
		t.Fatalf("list out: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != again.ID || rows[0].Compatibility != mechops.CompatibilityFull {
		t.Fatalf("重建后出向列表 = %+v, want 只有新登记的那一条（full）", rows)
	}
	// 反向仍然是独立的：A→B 被撤销又重建，不影响 B→A 的存在与否。
	if rev, err := repo.ListSubstitutes(ctx, alt.ID, directionOutForTest); err != nil || len(rev) != 0 {
		t.Fatalf("B 的出向关系 = %+v err=%v, want 空（有向，不自动双向）", rev, err)
	}

	// 撤销是软删：被撤的那一行还留着（"谁因为什么登记过"要能追），只是不可见。
	var physical int64
	if err := f.db.Raw(
		`SELECT COUNT(*) FROM mechops_spare_substitutes WHERE part_id = ? AND alt_part_id = ?`,
		f.part.ID, alt.ID,
	).Scan(&physical).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if physical != 2 {
		t.Fatalf("库里同向边的行数 = %d, want 2（撤销是软删，不是物理删除）", physical)
	}
}

// TestVerifyUpdatePartCodeConflict 覆盖 R-36-1 在**编辑**路径上的"编码重复 →
// 409"：设计 §3.1 的 UpdateSparePart 写明"改 part_code 撞在用行 → 同 409"。
//
// 既有用例只覆盖新建路径（CreateSparePart），而编辑路径恰恰是"改错了想改回去"
// 时最常撞的那一条。冲突必须由 uk_part_code 兜住并映射成 ErrConflict（而不是
// 500 mechops.internal）。
func TestVerifyUpdatePartCodeConflict(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t) // 已有 SP-0007
	repo, ctx := f.repo, f.ctx
	other := &mechops.SparePart{PartCode: "SP-0101", Name: "备用电源", Unit: "个", Enabled: true}
	if err := repo.CreatePart(ctx, other); err != nil {
		t.Fatalf("seed other part: %v", err)
	}

	taken := func() *mechops.SparePart {
		return &mechops.SparePart{
			ID: other.ID, PartCode: f.part.PartCode, Name: other.Name,
			Unit: other.Unit, Enabled: other.Enabled,
		}
	}
	if err := repo.UpdatePart(ctx, taken()); !errIsConflict(err) {
		t.Fatalf("改编码撞在用行必须 ErrConflict（uk_part_code），got %v", err)
	}
	// 冲突之后库里不能留下半改状态：编码仍是自己的那个。
	got, err := repo.GetPart(ctx, other.ID)
	if err != nil {
		t.Fatalf("GetPart: %v", err)
	}
	if got.PartCode != "SP-0101" {
		t.Fatalf("冲突的 UPDATE 改动了编码：%q, want SP-0101", got.PartCode)
	}

	// 改成**自己原来的编码**不是冲突（否则"只改名字"的 PATCH 会误报 409）。
	if err := repo.UpdatePart(ctx, &mechops.SparePart{
		ID: other.ID, PartCode: other.PartCode, Name: "备用电源（改名）",
		Unit: other.Unit, Enabled: other.Enabled,
	}); err != nil {
		t.Fatalf("同编码改名不该冲突，got %v", err)
	}
}

// TestVerifyUpdatePartEnabledFalsePersists 覆盖设计 §8.4 的第二个坑：
//
//	Create 走 createHonoringEnabled（已有用例）；
//	Update **必须走 map 语义**，否则 GORM 的 ConvertToAssignments 会省略 bool
//	零值，"停用"静默变成"没改"。
//
// 这条只能读库里的列来证：结构体上的 Enabled 在两种实现下都可能是 false。
func TestVerifyUpdatePartEnabledFalsePersists(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo, ctx := f.repo, f.ctx

	if err := repo.UpdatePart(ctx, &mechops.SparePart{
		ID: f.part.ID, PartCode: f.part.PartCode, Name: f.part.Name,
		Unit: f.part.Unit, Enabled: false,
	}); err != nil {
		t.Fatalf("UpdatePart(enabled=false): %v", err)
	}

	var enabled int
	if err := f.db.Raw(`SELECT enabled FROM mechops_spare_parts WHERE id = ?`, f.part.ID).
		Scan(&enabled).Error; err != nil {
		t.Fatalf("read enabled: %v", err)
	}
	if enabled != 0 {
		t.Fatalf("enabled 落库 = %d, want 0（Update 必须走 map 语义；结构体式 Updates "+
			"会省略 bool 零值，让「停用」静默变成「没改」）", enabled)
	}

	// 停用不是软删：行必须还读得到（T-37 的领用要用它取名称与单位）。
	got, err := repo.GetPart(ctx, f.part.ID)
	if err != nil {
		t.Fatalf("停用的备件必须仍然读得到（软删才 404），got %v", err)
	}
	if got.Enabled {
		t.Fatalf("GetPart 回读的 enabled = true，库与读路径不一致")
	}
}

// TestVerifySparePartsEnabledColumnDDL 覆盖设计 §2.3 对 enabled 列的要求：
// `not null default true`。这条是为了**滚动发布**：旧进程不认识这一列，INSERT
// 时省略它 → 必须落成"启用"，否则升级窗口里新建的备件会全部变成停用。
func TestVerifySparePartsEnabledColumnDDL(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	type col struct {
		Name      string  `gorm:"column:name"`
		Type      string  `gorm:"column:type"`
		NotNull   int     `gorm:"column:not_null"`
		DfltValue *string `gorm:"column:dflt_value"`
	}
	var cols []col
	if err := db.Raw(
		`SELECT name, type, "notnull" AS not_null, dflt_value AS dflt_value FROM pragma_table_info('mechops_spare_parts')`,
	).Scan(&cols).Error; err != nil {
		t.Fatalf("pragma_table_info: %v", err)
	}
	var found *col
	for i := range cols {
		if cols[i].Name == "enabled" {
			found = &cols[i]
		}
	}
	if found == nil {
		var names []string
		for _, c := range cols {
			names = append(names, c.Name)
		}
		t.Fatalf("mechops_spare_parts 缺 enabled 列（现有列：%v）", names)
	}
	if found.NotNull != 1 {
		t.Errorf("enabled 必须 NOT NULL（notnull = %d）：可空会让「没这一列的老行」与「停用」无法区分", found.NotNull)
	}
	dflt := ""
	if found.DfltValue != nil {
		dflt = strings.Trim(*found.DfltValue, "'\"")
	}
	switch dflt {
	case "true", "1", "TRUE":
		// ok
	default:
		t.Errorf("enabled 的 DDL 默认值 = %q, want true：旧进程 INSERT 时省略该列，"+
			"默认值决定了它在升级窗口里是启用还是停用", dflt)
	}

	// 实证：**省略 enabled 列**的 INSERT（= 旧进程的写法）必须落成启用。
	if err := db.Exec(
		`INSERT INTO mechops_spare_parts (part_code, name, unit, stock, delete_marker) VALUES (?, ?, ?, 0, 0)`,
		"SP-OLD-PROC", "旧进程建的件", "个",
	).Error; err != nil {
		t.Fatalf("模拟旧进程 INSERT（不带 enabled）：%v", err)
	}
	var enabled int
	if err := db.Raw(`SELECT enabled FROM mechops_spare_parts WHERE part_code = ?`, "SP-OLD-PROC").
		Scan(&enabled).Error; err != nil {
		t.Fatalf("read enabled: %v", err)
	}
	if enabled != 1 {
		t.Fatalf("省略 enabled 的 INSERT 落库为 %d, want 1（默认值必须让旧进程写出的行是启用的）", enabled)
	}
}

// TestVerifyRetiredPartsRemainReadable 覆盖 R-36-1 的后半条在 T-36 侧能验证的
// **全部**内容：「停用/停产的备件仍可被领用（消耗现有库存），但不再出现在补货
// 建议与故障推荐里」。
//
// 本切片只能验前半条的前置条件 —— 备件读得到、库存明细还在、绑定还在：
//
//	停用（enabled=false）   不再是有效主数据 → 不进推荐，但行必须可读
//	停产（discontinued_at） 不再采购         → 不进推荐，但行必须可读
//	软删（delete_marker）   才 404（对照组）
//
// **"仍可被领用"本身依赖 T-37**：扣减发生在 store.IssueParts 的
// `UPDATE ... SET qty = qty - ? WHERE qty >= ?`，而它的七条前置校验（设计
// §3.2）只查 location.enabled，**不查 part.enabled / discontinued_at**。所以
// T-37 落地时这里必须保持读得到，否则"停用件仍可领用"会以 404 的形式失效。
func TestVerifyRetiredPartsRemainReadable(t *testing.T) {
	t.Parallel()
	f := newSpareFixture(t)
	repo, ctx := f.repo, f.ctx
	if err := f.db.Create(&mechops.SpareStockLevel{
		PartID: f.part.ID, LocationID: f.loc.ID, Qty: 5, KanbanState: mechops.KanbanStateHalf,
	}).Error; err != nil {
		t.Fatalf("seed stock level: %v", err)
	}
	if err := repo.CreateBinding(ctx, &mechops.SpareFaultBinding{
		SparePartID: f.part.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 2,
	}); err != nil {
		t.Fatalf("seed binding: %v", err)
	}

	// 停用
	if err := repo.UpdatePart(ctx, &mechops.SparePart{
		ID: f.part.ID, PartCode: f.part.PartCode, Name: f.part.Name,
		Unit: f.part.Unit, Enabled: false,
	}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	// 停产
	if _, err := repo.DiscontinuePart(ctx, f.part.ID, time.Now()); err != nil {
		t.Fatalf("discontinue: %v", err)
	}

	// ① 主数据仍然读得到（软删才 404）。
	part, err := repo.GetPart(ctx, f.part.ID)
	if err != nil {
		t.Fatalf("停用 + 停产的备件必须仍然读得到，got %v", err)
	}
	if part.Enabled || part.DiscontinuedAt == nil {
		t.Fatalf("状态读回不对：enabled=%v discontinued_at=%v", part.Enabled, part.DiscontinuedAt)
	}
	// ② 库位明细还在（领用要靠它扣减），且数量就是它。
	qty, err := repo.PartQtyAt(ctx, f.loc.ID, []uint64{f.part.ID})
	if err != nil {
		t.Fatalf("PartQtyAt: %v", err)
	}
	if qty[f.part.ID] != 5 {
		t.Fatalf("停用/停产后该库位的数量 = %d, want 5（库存不能被状态位清掉）", qty[f.part.ID])
	}
	// ③ 维护页仍列得出它的绑定（要能清理一条指向停用件的绑定）。
	if rows, err := repo.ListBindings(ctx, f.part.ID); err != nil || len(rows) != 1 {
		t.Fatalf("ListBindings = %d 行 err=%v, want 1", len(rows), err)
	}
	// ④ 推荐投影里两个状态位必须为真 —— biz 层的过滤全靠它们（R-36-1「不进
	//    故障推荐」在 store 侧的落点）。
	rows, err := repo.ListBindingsByFault(ctx, biz.FaultQuery{
		ResourceType: "camera", Subtype: "dome", FaultCode: "camera_offline",
	})
	if err != nil {
		t.Fatalf("ListBindingsByFault: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("ListBindingsByFault = %d 行, want 1（store 不做过滤，过滤在 biz）", len(rows))
	}
	if rows[0].PartEnabled || !rows[0].PartDiscontinued {
		t.Fatalf("推荐投影的状态位 = enabled:%v discontinued:%v, want false/true",
			rows[0].PartEnabled, rows[0].PartDiscontinued)
	}

	// 对照组：软删之后才是 404（三种"不能用"必须能区分）。
	if err := f.db.Delete(&mechops.SparePart{}, f.part.ID).Error; err != nil {
		t.Fatalf("soft delete part: %v", err)
	}
	if _, err := repo.GetPart(ctx, f.part.ID); !errIsNotFound(err) {
		t.Fatalf("软删后的备件必须 ErrNotFound（与停用/停产区分），got %v", err)
	}
}

// TestVerifyTableCountThreeWayConsistent 是表数门禁的**第三条腿**：
// allModels() 声明的表集合 ↔ SQLite 里真实的 mechops_* 表集合，这一半
// **不引用 mechopsTableCount**。
//
// 为什么需要它：既有两条断言都是"某一侧 == 常量"。若有人加表时把
// allModels() 与常量一起改了、却漏改了别的什么，两侧仍然相等；而真正的语义
// 门禁是"模型清单与真实 schema 一一对应"。这里把那一半独立出来，顺便断言
// 常量没有与清单脱钩（T-36 之前常量被抄在 11 处，脱钩过一次）。
func TestVerifyTableCountThreeWayConsistent(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	declared := make([]string, 0, len(allModels()))
	declaredSet := map[string]struct{}{}
	for _, m := range allModels() {
		namer, ok := m.(tableNamer)
		if !ok {
			t.Fatalf("allModels() 里的 %T 没有 TableName()", m)
		}
		name := namer.TableName()
		if _, dup := declaredSet[name]; dup {
			t.Fatalf("allModels() 里 %s 出现了两次（AutoMigrate 会对同一张表跑两遍）", name)
		}
		declared = append(declared, name)
		declaredSet[name] = struct{}{}
	}
	real := realMechopsTables(t, db)
	realSet := map[string]struct{}{}
	for _, n := range real {
		realSet[n] = struct{}{}
	}

	// ① 两侧集合必须一一对应（不看常量）。
	for _, n := range real {
		if _, ok := declaredSet[n]; !ok {
			t.Errorf("表 %s 建出来了但没登记进 allModels()", n)
		}
	}
	for _, n := range declared {
		if _, ok := realSet[n]; !ok {
			t.Errorf("allModels() 声明了 %s 但 schema 里没有这张表", n)
		}
	}
	// ② 三方数量一致：清单 / 真实 schema / 常量。
	if len(declared) != len(real) {
		t.Fatalf("allModels() = %d 张，SQLite 实际 = %d 张：清单与 schema 已经分叉", len(declared), len(real))
	}
	if len(declared) != mechopsTableCount {
		t.Fatalf("allModels() = %d 张，mechopsTableCount = %d：常量与清单脱钩（加表时漏改常量）",
			len(declared), mechopsTableCount)
	}
	if len(real) != mechopsTableCount {
		t.Fatalf("SQLite 实际 = %d 张，mechopsTableCount = %d", len(real), mechopsTableCount)
	}
	// ③ T-36 的两张表必须在清单与 schema 两侧同时存在（只有总数对是不够的：
	//    加两张、删两张照样总数不变）。
	for _, want := range []string{
		"mechops_spare_fault_bindings",
		"mechops_spare_substitutes",
		"mechops_spare_parts",
		"mechops_stock_locations",
		"mechops_spare_stock_levels",
		"mechops_spare_forecasts",
	} {
		if _, ok := declaredSet[want]; !ok {
			t.Errorf("allModels() 缺 %s", want)
		}
		if _, ok := realSet[want]; !ok {
			t.Errorf("SQLite 里缺 %s", want)
		}
	}
}
