package store

import "gorm.io/gorm"

// ---------------------------------------------------------------------------
// T-51 P1：两条中心维度（`mechops_stock_locations.dom` / `mechops_inspection_plans.dom`）
// 的下推口径，全包**只此一处**。
//
// 两条函数，对应两类表 —— 分开的理由是 D-6 只对"自带 dom 列的行"成立：
//
//	applyDomColumn   自带 dom 列的（库位 / 计划）
//	applyDomSubquery 经由关联列派生中心的（水位 / 流水 / 补货 / 盘点单 / 明细）
//
// 各自的语义：
//
//	自带列（applyDomColumn）
//	  doms == nil            → `dom <> ''`            （超管：不限中心，但**未归属仍不可见**，D-6）
//	  doms 非 nil 且为空切片  → `1 = 0`                （一个中心都没有 → 匹配不到）
//	  doms 非 nil 且有元素    → `dom <> '' AND dom IN (...)`
//
//	派生（applyDomSubquery）
//	  doms == nil            → `idColumn IN (SELECT id FROM ... WHERE dom <> '')`（超管：不限中心，但未归属仍不可见）
//	  doms 非 nil 且为空切片  → `1 = 0`
//	  doms 非 nil 且有元素    → `idColumn IN (SELECT id FROM ... WHERE dom <> '' AND dom IN (...))`
//
// 派生一侧**同样**按 `dom <> ''` 裁，包含超管：那些行的中心虽然是派生出来的，
// 但锚点（库位 / 计划）自己带 dom 列 —— 锚点未归属，派生出来的行就也是未归属。
// D-6 说的是"未归属的行对任何人不可见"，只对自带列的表生效会造出下面这种
// 自相矛盾："超管在库位列表里看不到 LOC-NONE，却能在水位/流水/盘点里看到它的行"。
//
// 唯一的例外是**备件主数据**（ListParts）：它是全局目录，没有任何中心锚点，
// 所以超管不受派生限制（见 spare_master.go 的说明）。
//
// 为什么把这一句抽成函数而不是摊在 7 个查询里：`dom <> ''` 是一个"漏一处就
// 少一处"的必写项，而漏掉它的症状（看得见未归属行）与"忘记过滤"长得一模一样。
// ---------------------------------------------------------------------------
func applyDomColumn(db *gorm.DB, column string, doms []string) *gorm.DB {
	if doms == nil {
		return db.Where(column + " <> ''")
	}
	if len(doms) == 0 {
		return db.Where("1 = 0")
	}
	return db.Where(column+" <> '' AND "+column+" IN ?", doms)
}

// applyDomSubquery 是"经由关联列派生中心"的表用的版本。
//
// idColumn 是外层表里指向 `mechops_stock_locations.id` 的列名（如
// `l.location_id`）；subquery 的内层形状固定为
// `SELECT id FROM mechops_stock_locations WHERE dom <> '' [AND dom IN ?]`。
func applyDomSubquery(db *gorm.DB, idColumn string, doms []string) *gorm.DB {
	if doms == nil {
		// 超管：不限中心，但**未归属（dom=''）的锚点仍然匹配不到**（D-6）。
		return db.Where(idColumn + " IN (SELECT id FROM mechops_stock_locations WHERE dom <> '')")
	}
	if len(doms) == 0 {
		return db.Where("1 = 0")
	}
	return db.Where(idColumn+" IN (SELECT id FROM mechops_stock_locations WHERE dom <> '' AND dom IN ?)", doms)
}
