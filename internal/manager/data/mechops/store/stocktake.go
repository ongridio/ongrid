package store

// T-38 / FR-505 盘点与账面变动 409 的存储层（mechops_stocktakes /
// mechops_stocktake_items，第 35、36 张表）。
//
// 五条纪律，写在这里因为它们决定了下面每一行的形状：
//
//  1. **事务只在本文件的四个复合方法里**：CreateStocktakeTx（建单 + 冻结明细）、
//     PatchItems（批量保存，全有或全无）、SubmitStocktakeTx（对账 + 调库存 +
//     置状态）、ReopenStocktakeTx（建新单 + 标记旧单）。biz 只做校验与组装。
//  2. **`book_qty` 冻结、`actual_qty` 可空**：前者是"建单那一刻的账面"（R-38-1），
//     后者 NULL=没盘、0=盘出来是 0（R-38-2）。任何一处把它们揉在一起，
//     都会让差异计算凭空多出/少掉一批行。
//  3. **提交时逐行比对、整单判定**：任一 `book_qty != 当前 qty` 就整单 409，
//     **不逐行接受**（R-38-6）。也不做"能对上的先改、对不上的留着"——那会让
//     一张单里的账面数分属两个时刻，事后没人解释得清。
//  4. **草稿阶段库存变动 0 条**（R-38-7 的可断言项）：PatchItems / CreateItem /
//     SetItemState 里没有一句写 `qty`。改库存只在 SubmitStocktakeTx 里。
//  5. **跨方言**：scope 的 JSON **不在 SQL 里解析**（判断用 scope_all /
//     section_code 两个列），不用 DATE_FORMAT/strftime（时间段比较用列直接比），
//     不用 CAST(... AS DECIMAL)（相符率在 Go 侧算）。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证 *Repo 实现 T-38 的端口。
var _ biz.StocktakeRepo = (*Repo)(nil)

const (
	// stocktakeInsertBatch 是建单时单条 INSERT 的行数上限（设计 R-6）。
	//
	// 与 spareWriteBatch 同量级：SQLite 的绑定变量上限是 32766，按每行 8 列算
	// 2000 行 = 16000 个变量，留足余量；MySQL 侧同样是安全的包大小。**分批
	// 但同一事务**：半张单的账目比慢更糟。
	stocktakeInsertBatch = 2000
	// stocktakePageLimit 是列表/明细的硬上限（分页 Normalize 的上限是 200，
	// 这里再兜一层：全库盘点的明细可能上万行，一次全吐没有意义）。
	stocktakePageLimit = 2000
)

// ---------------------------------------------------------------------------
// 范围解析（预览与建单共用同一个函数）
// ---------------------------------------------------------------------------

// scopeQuery 把 biz 的范围翻译成一条 (件, 库位, qty) 的读语句。
//
// 预览与建单**必须共用它**：预览说 120 行、建单却选了 1200 行，而用户正是靠
// 那个数字决定要不要二次确认（R-6）。两处各写一遍 SQL 是这条闸失效的唯一方式。
func (r *Repo) scopeQuery(ctx context.Context, spec biz.StocktakeScope) *gorm.DB {
	db := r.ctx(ctx).
		Table("mechops_spare_stock_levels AS l").
		Joins("JOIN mechops_spare_parts AS p ON p.id = l.part_id").
		Joins("JOIN mechops_stock_locations AS s ON s.id = l.location_id").
		// 已下线的主数据/库位不进新一轮盘点：盘点的对象是"应该在用的东西"。
		// 注意这**不影响**既有明细行（它们由 stocktake_items 自己带着 book_qty）。
		Where("l.delete_marker = 0 AND p.delete_marker = 0 AND s.delete_marker = 0")
	if !spec.All {
		if len(spec.LocationIDs) > 0 {
			db = db.Where("l.location_id IN ?", spec.LocationIDs)
		}
		if len(spec.PartIDs) > 0 {
			db = db.Where("l.part_id IN ?", spec.PartIDs)
		}
	}
	if spec.SectionCode != "" {
		db = db.Where("s.section_code = ?", spec.SectionCode)
	}
	return db
}

// CountStocktakeRows 数这个范围会生成多少行（R-6 的规模闸）。
func (r *Repo) CountStocktakeRows(ctx context.Context, spec biz.StocktakeScope) (int, error) {
	var n int64
	if err := r.scopeQuery(ctx, spec).Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

// scopeSections 返回这个范围覆盖到的**中心集合**（去重，含空串）。
//
// 为什么建单需要它（G-1）：`section_code` 是盘点单唯一能在 SQL 里被等值过滤的
// 作用域维度，领用门禁正是靠它把"盘点封领用"收窄到同中心。而 `section_code`
// 原来只由调用方可选地传 —— 传空就是空，于是"按库位建的单"（最常见的局部盘点）
// 全部落在「空串」里，门禁的 `section_code IN (...)` 永远匹配不上，
// 那条收窄等于没做。
//
// 派生规则（保守优先）：
//
//	范围只覆盖一个非空中心  → 用它
//	覆盖 0 个或 ≥2 个中心   → 留空串（跨中心 / 未指派），门禁只按 scope_all 判
//
// 为什么"混合时留空"而不是"取出现过的那个中心"：留空是**诚实的**（这张单确实
// 跨了中心），而取一个会把另一部分库位藏在一个不存在的中心下 —— 那部分库位的
// 领用就绕过了门禁，而账面上看不出这张单其实也盘了它们。
func (r *Repo) scopeSections(ctx context.Context, spec biz.StocktakeScope) ([]string, error) {
	codes := make([]string, 0, 4)
	if err := r.scopeQuery(ctx, spec).
		Session(&gorm.Session{}). // 独立语句：不复用别的链式状态
		Distinct("s.section_code").
		Pluck("s.section_code", &codes).Error; err != nil {
		return nil, err
	}
	return codes, nil
}

// scopeRow 是建单时冻结的一行。
type scopeRow struct {
	PartID     uint64 `gorm:"column:part_id"`
	LocationID uint64 `gorm:"column:location_id"`
	Qty        int    `gorm:"column:qty"`
}

// ---------------------------------------------------------------------------
// 建单（R-38-1）
// ---------------------------------------------------------------------------

// CreateStocktakeTx 建单并冻结账面数：一个事务。
//
// 为什么"冻结"必须在事务里：建单与抄账面之间若插进一次领用，冻结下来的就是
// 一个已经被扣过的数，而用户看到的还是创建时刻的页面 —— 那张单从第一天起就
// 对不上。一个事务不解决并发读，但保证"抄下来的这一批是同一时刻的一致快照"。
func (r *Repo) CreateStocktakeTx(ctx context.Context, w biz.CreateStocktakeWrite) (*biz.StocktakeDetail, error) {
	if w.Scope.IsEmpty() {
		return nil, fmt.Errorf("%w: 盘点范围为空（至少要选库位、备件或全库之一）", errs.ErrInvalid)
	}
	now := time.Now()
	var id uint64
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []scopeRow
		if err := r.scopeQuery(ctx, w.Scope).
			Session(&gorm.Session{}). // 独立语句：不复用 Count 的链式状态
			Select("l.part_id AS part_id, l.location_id AS location_id, l.qty AS qty").
			Order("l.id ASC"). // 顺序固定：两次建单的明细顺序可复现
			Scan(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			// 空单没有意义，而"建成功但 0 行"会让人以为已经盘完了。
			return fmt.Errorf("%w: 该范围内没有任何库存行（0 行），无法建单", errs.ErrInvalid)
		}
		section := w.Scope.SectionCode
		if section == "" {
			// 调用方没指定中心：从范围**派生**它（G-1，理由见 scopeSections）。
			codes, err := r.scopeSections(ctx, w.Scope)
			if err != nil {
				return err
			}
			if len(codes) == 1 && codes[0] != "" {
				section = codes[0]
			}
		}
		header := &mechops.Stocktake{
			TakeCode:       w.TakeCode,
			ScopeJSON:      w.ScopeJSON,
			ScopeAll:       w.Scope.All,
			SectionCode:    section,
			State:          mechops.StocktakeStateDraft,
			CreatedBy:      w.CreatedBy,
			LineCount:      len(rows),
			UnenteredCount: len(rows), // 新单全部未录（R-38-2 的起点）
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := tx.Create(header).Error; err != nil {
			return uniqueViolation(err)
		}
		id = header.ID
		for start := 0; start < len(rows); start += stocktakeInsertBatch {
			end := start + stocktakeInsertBatch
			if end > len(rows) {
				end = len(rows)
			}
			batch := make([]*mechops.StocktakeItem, 0, end-start)
			for _, row := range rows[start:end] {
				batch = append(batch, &mechops.StocktakeItem{
					StocktakeID: header.ID,
					PartID:      row.PartID,
					LocationID:  row.LocationID,
					BookQty:     row.Qty, // ← 冻结
					ActualQty:   nil,     // ← 未录（不是 0）
					State:       mechops.StocktakeItemUnentered,
					CreatedAt:   now,
					UpdatedAt:   now,
				})
			}
			if err := tx.Create(batch).Error; err != nil {
				return uniqueViolation(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.GetStocktake(ctx, id)
}

// ---------------------------------------------------------------------------
// 读（列表 / 详情 / 明细）
// ---------------------------------------------------------------------------

// ListStocktakes 是 GET /stocktakes 的分页读。
//
// 排序 created_at DESC + id DESC：盘点列表是"我最近发起的那几张"，而同一秒内
// 建两张单时只有 id 能给出稳定顺序。
func (r *Repo) ListStocktakes(ctx context.Context, q biz.StocktakeQuery) ([]biz.StocktakeRow, int64, error) {
	base := func() *gorm.DB {
		db := r.ctx(ctx).Table("mechops_stocktakes AS t").Where("t.delete_marker = 0")
		if q.SectionCode != "" {
			db = db.Where("t.section_code = ?", q.SectionCode)
		}
		if q.State != "" {
			db = db.Where("t.state = ?", q.State)
		}
		if q.From != nil {
			db = db.Where("t.created_at >= ?", q.From.UTC())
		}
		if q.To != nil {
			db = db.Where("t.created_at < ?", q.To.UTC())
		}
		// T-51 P1-2：盘点单**没有 dom 列**，中心从明细行的库位派生
		// （与 biz.requireStocktakeInCentre 同一个口径，见 dom_scope.go）。
		db = stocktakeInCentre(db, "t.id", q.Doms)
		return db
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	limit := q.Page.PageSize
	if limit <= 0 || limit > stocktakePageLimit {
		limit = stocktakePageLimit
	}
	rows := make([]biz.StocktakeRow, 0, limit)
	if err := base().
		Select(stocktakeRowSelect).
		Order("t.created_at DESC, t.id DESC").
		Limit(limit).Offset(q.Page.Offset()).
		Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// stocktakeRowSelect 是列表与详情共用的投影。
//
// 三个计数由子查询现算，不用缓存列：列表页要显示"还有 12 行没盘"，而缓存列
// 只有在每次改明细时都记得更新才对 —— 一处漏更新，"还有几行没盘"就会说谎，
// 而这条数字直接决定用户敢不敢点提交。
//
// 子查询而不是 GROUP BY JOIN：子查询始终返回一行（SUM 空集为 NULL → COALESCE 0），
// 而 LEFT JOIN + GROUP BY 在"0 行明细"时会把这些单从列表里整条漏掉。
const stocktakeRowSelect = "t.id AS id, t.take_code AS take_code, " +
	"t.section_code AS section_code, t.scope_all AS scope_all, t.state AS state, " +
	"t.line_count AS line_count, t.created_by AS created_by, " +
	"t.submitted_by AS submitted_by, t.submitted_at AS submitted_at, " +
	"t.superseded_by AS superseded_by, t.created_at AS created_at, " +
	"(SELECT COUNT(*) FROM mechops_stocktake_items i WHERE i.stocktake_id = t.id " +
	"AND i.delete_marker = 0 AND i.state = 'counted') AS counted_count, " +
	"(SELECT COUNT(*) FROM mechops_stocktake_items i WHERE i.stocktake_id = t.id " +
	"AND i.delete_marker = 0 AND i.state = 'unentered') AS unentered_count, " +
	"(SELECT COUNT(*) FROM mechops_stocktake_items i WHERE i.stocktake_id = t.id " +
	"AND i.delete_marker = 0 AND i.state = 'excluded') AS excluded_count"

// GetStocktake 读单据详情（含统计与相符率）。
func (r *Repo) GetStocktake(ctx context.Context, id uint64) (*biz.StocktakeDetail, error) {
	if id == 0 {
		return nil, fmt.Errorf("%w: stocktake id is required", errs.ErrInvalid)
	}
	var row biz.StocktakeRow
	if err := r.ctx(ctx).Table("mechops_stocktakes AS t").
		Select(stocktakeRowSelect).
		Where("t.id = ? AND t.delete_marker = 0", id).
		Scan(&row).Error; err != nil {
		return nil, err
	}
	if row.ID == 0 {
		return nil, fmt.Errorf("%w: stocktake", errs.ErrNotFound)
	}
	// 有差异的行数：counted 且 actual != book。与 counted_count 一起构成
	// "相符率"的两个输入，两者都来自**同一张表**的现算，所以两次调用同值。
	var noDiff int64
	if err := r.ctx(ctx).
		Table("mechops_stocktake_items").
		Where("stocktake_id = ? AND delete_marker = 0 AND state = ? AND actual_qty = book_qty",
			id, mechops.StocktakeItemCounted).
		Count(&noDiff).Error; err != nil {
		return nil, err
	}
	detail := &biz.StocktakeDetail{
		StocktakeRow:    row,
		Rate:            mechops.StocktakeMatchRate(int(noDiff), row.CountedCount),
		DenominatorNote: mechops.StocktakeRateDenominatorNote,
		DiffLines:       row.CountedCount - int(noDiff),
	}
	detail.ElapsedSpanSeconds = elapsedSpan(row)
	return detail, nil
}

// elapsedSpan 算"建单到提交的跨度"（R-10 的口径：不是人工工时）。
func elapsedSpan(row biz.StocktakeRow) *int64 {
	if row.SubmittedAt == nil {
		return nil
	}
	secs := int64(row.SubmittedAt.Sub(row.CreatedAt).Seconds())
	return &secs
}

// ListStocktakeItems 是明细列表。
//
// 备件与库位都**不做** delete_marker 过滤（LEFT JOIN + COALESCE），但三个状态
// 标志全部 **fail-closed**：主数据缺失时 `part_enabled=false` /
// `part_deleted=true`。这是 T-36/T-37 踩过两次的坑（`COALESCE(p.enabled,1)`
// 会把已删件报成"在用在启用"），盘点明细尤其不能犯 —— 它携带的是实物账，
// 而"这行到底还能不能用"决定用户敢不敢按实盘数提交。
func (r *Repo) ListStocktakeItems(ctx context.Context, q biz.StocktakeItemQuery) ([]biz.StocktakeItemRow, int64, error) {
	if q.StocktakeID == 0 {
		return nil, 0, fmt.Errorf("%w: stocktake id is required", errs.ErrInvalid)
	}
	base := func() *gorm.DB {
		db := r.ctx(ctx).
			Table("mechops_stocktake_items AS i").
			Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = i.part_id").
			Joins("LEFT JOIN mechops_stock_locations AS s ON s.id = i.location_id").
			Where("i.stocktake_id = ? AND i.delete_marker = 0", q.StocktakeID)
		if q.State != "" {
			db = db.Where("i.state = ?", q.State)
		}
		// T-51 P1-2：明细行经 location_id 派生中心。它同时是
		// biz.requireStocktakeInCentre 的判据来源（PageSize:1 的 total）。
		db = applyDomSubquery(db, "i.location_id", q.Doms)
		return db
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	limit := q.Page.PageSize
	if limit <= 0 || limit > stocktakePageLimit {
		limit = stocktakePageLimit
	}
	type raw struct {
		ID               uint64    `gorm:"column:id"`
		StocktakeID      uint64    `gorm:"column:stocktake_id"`
		PartID           uint64    `gorm:"column:part_id"`
		PartCode         string    `gorm:"column:part_code"`
		PartName         string    `gorm:"column:part_name"`
		Unit             string    `gorm:"column:unit"`
		PartEnabled      bool      `gorm:"column:part_enabled"`
		PartDiscontinued bool      `gorm:"column:part_discontinued"`
		PartDeleted      bool      `gorm:"column:part_deleted"`
		LocationID       uint64    `gorm:"column:location_id"`
		LocationCode     string    `gorm:"column:location_code"`
		LocationEnabled  bool      `gorm:"column:location_enabled"`
		LocationDeleted  bool      `gorm:"column:location_deleted"`
		BookQty          int       `gorm:"column:book_qty"`
		ActualQty        *int      `gorm:"column:actual_qty"`
		State            string    `gorm:"column:state"`
		DiffReason       string    `gorm:"column:diff_reason"`
		Note             string    `gorm:"column:note"`
		UpdatedAt        time.Time `gorm:"column:updated_at"`
	}
	rows := make([]raw, 0, limit)
	if err := base().
		Select("i.id AS id, i.stocktake_id AS stocktake_id, i.part_id AS part_id, " +
			"COALESCE(p.part_code, '') AS part_code, COALESCE(p.name, '') AS part_name, " +
			"COALESCE(p.unit, '') AS unit, COALESCE(p.enabled, 0) AS part_enabled, " +
			"(p.discontinued_at IS NOT NULL) AS part_discontinued, " +
			"(p.id IS NULL OR COALESCE(p.delete_marker, 0) <> 0) AS part_deleted, " +
			"i.location_id AS location_id, COALESCE(s.location_code, '') AS location_code, " +
			"COALESCE(s.enabled, 0) AS location_enabled, " +
			"(s.id IS NULL OR COALESCE(s.delete_marker, 0) <> 0) AS location_deleted, " +
			"i.book_qty AS book_qty, i.actual_qty AS actual_qty, i.state AS state, " +
			"i.diff_reason AS diff_reason, i.note AS note, i.updated_at AS updated_at").
		Order("i.id ASC").
		Limit(limit).Offset(q.Page.Offset()).
		Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]biz.StocktakeItemRow, 0, len(rows))
	for _, it := range rows {
		row := biz.StocktakeItemRow{
			ID: it.ID, StocktakeID: it.StocktakeID,
			PartID: it.PartID, PartCode: it.PartCode, PartName: it.PartName, Unit: it.Unit,
			PartEnabled: it.PartEnabled, PartDiscontinued: it.PartDiscontinued,
			PartDeleted: it.PartDeleted,
			LocationID:  it.LocationID, LocationCode: it.LocationCode,
			LocationEnabled: it.LocationEnabled, LocationDeleted: it.LocationDeleted,
			BookQty: it.BookQty, ActualQty: it.ActualQty, State: it.State,
			DiffReason: it.DiffReason, Note: it.Note, UpdatedAt: it.UpdatedAt,
		}
		if it.ActualQty != nil && it.State == mechops.StocktakeItemCounted {
			diff := *it.ActualQty - it.BookQty
			row.DiffQty = &diff
			row.Direction = mechops.DiffDirectionBetween(it.BookQty, *it.ActualQty)
		}
		out = append(out, row)
	}
	return out, total, nil
}

// ---------------------------------------------------------------------------
// 草稿阶段（R-38-2 / R-38-3 / R-38-4 / R-38-7：库存变动 0 条）
// ---------------------------------------------------------------------------

// PatchItems 批量保存草稿。
//
// 一个事务：要么整批保存、要么一条都不保存。逐条提交的后果是用户在"第 3 行
// 报错"时前两行已经落库，而页面还停在编辑态 —— 他再改再存，前两行会被覆盖成
// 同一个值，没人知道中间发生了什么。
//
// **一句都不碰库存**（R-38-7）：只写 items 的 actual_qty / state / diff_reason /
// note 四列 + 单头的两个缓存列（line_count / unentered_count）。库存要等 submit。
func (r *Repo) PatchItems(ctx context.Context, w biz.PatchItemsWrite) (*biz.StocktakeDetail, error) {
	if w.StocktakeID == 0 {
		return nil, fmt.Errorf("%w: stocktake id is required", errs.ErrInvalid)
	}
	if len(w.Items) == 0 {
		return nil, fmt.Errorf("%w: 没有要保存的行", errs.ErrInvalid)
	}
	now := time.Now()
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := requireEditableStocktake(tx, w.StocktakeID); err != nil {
			return err
		}
		for _, patch := range w.Items {
			if patch.ItemID == 0 {
				return fmt.Errorf("%w: item id is required", errs.ErrInvalid)
			}
			sets := map[string]any{"updated_at": now}
			if patch.ActualQty != nil {
				// 录了数 → counted。**不在这里判差异原因**：原因可以在下一次
				// 保存时才补（用户先录数、再统一填原因），而那时方向已经能算出来。
				sets["actual_qty"] = *patch.ActualQty
				sets["state"] = mechops.StocktakeItemCounted
			}
			// diff_reason 的落值（DEFECT-T38-02）：**合并后无差异时必须清空**。
			//
			// 场景：一行先录 3（账面 5，盘亏 2，原因=领用未登记），用户发现数错
			// 了改成 5。校验层判对了（无差异不许填原因），但"这一行原来那条原因"
			// 没人收回 —— 于是库里留下一行"无差异但带原因"，R-38-9 的按原因过滤
			// 走 `EXISTS(... diff_reason = ?)`，这张 0 条盘亏的单会被算进
			// 「领用未登记」。台账因此说谎，而这是**最容易做的操作**导致的。
			//
			// 为什么用 CASE WHEN 而不是"先读一次再决定写什么"：这段在一个最多
			// 800 行的批量保存里，逐行多一次 SELECT 是 800 次往返；而 CASE WHEN
			// 不是方言函数（跨方言三禁不涉及），两种库写法一致。
			//
			// 为什么放在 store 而不只在 biz：biz 也把 `DiffReason` 显式收成空串
			// （同一判断的更早一处），但 store 才是唯一写路径 —— R-38-5 是**数据
			// 不变量**，不变量必须由写入口保证。两处都写是刻意的重复：biz 那处
			// 让"收回"这件事在用例层可见，store 这处让任何未来的新写路径都绕不过去。
			switch {
			case patch.ActualQty != nil && patch.DiffReason != nil:
				// 本次既改了数又给了原因：有差异用本次的，无差异清空。
				sets["diff_reason"] = gorm.Expr(
					"CASE WHEN ? = book_qty THEN '' ELSE ? END", *patch.ActualQty, *patch.DiffReason)
			case patch.ActualQty != nil:
				// 本次只改了数：有差异**保留**库里已填的原因（"先录数、后补原因"
				// 这条路径不能把用户上一次填的原因抹掉），无差异清空。
				sets["diff_reason"] = gorm.Expr(
					"CASE WHEN ? = book_qty THEN '' ELSE diff_reason END", *patch.ActualQty)
			case patch.DiffReason != nil:
				sets["diff_reason"] = *patch.DiffReason
			}
			if patch.Note != nil {
				sets["note"] = *patch.Note
			}
			res := tx.Model(&mechops.StocktakeItem{}).
				Where("id = ? AND stocktake_id = ? AND delete_marker = 0", patch.ItemID, w.StocktakeID).
				Updates(sets)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				// 0 行有两种可能：行不在本单，或者四列都与库里相同（MySQL
				// 默认只报真正改变的行）。后者不该是 404，回查一次再判。
				var n int64
				if err := tx.Model(&mechops.StocktakeItem{}).
					Where("id = ? AND stocktake_id = ? AND delete_marker = 0", patch.ItemID, w.StocktakeID).
					Count(&n).Error; err != nil {
					return err
				}
				if n == 0 {
					return fmt.Errorf("%w: stocktake item %d", errs.ErrNotFound, patch.ItemID)
				}
			}
		}
		return refreshHeaderCounts(tx, w.StocktakeID, now)
	})
	if err != nil {
		return nil, err
	}
	return r.GetStocktake(ctx, w.StocktakeID)
}

// CreateItem 建一条盘盈行（R-38-3）。
//
// `book_qty` 取**当下真实账面**（通常是 0）且 `actual_qty > 0`：这是"账上没有、
// 实物有"的表达。它是历史账实不符与退料无门的**唯一纠正入口**，删掉它等于把
// 这类差异永久锁死。
//
// 归因（note / diff_reason 至少一个）在 biz 判 —— 见 CreateItemWrite 的注释。
func (r *Repo) CreateItem(ctx context.Context, w biz.CreateItemWrite) (*biz.StocktakeDetail, error) {
	if w.StocktakeID == 0 || w.PartID == 0 || w.LocationID == 0 {
		return nil, fmt.Errorf("%w: stocktake id, part id and location id are required", errs.ErrInvalid)
	}
	if w.ActualQty < 0 {
		return nil, fmt.Errorf("%w: actual_qty 不能为负（当前 %d）", errs.ErrInvalid, w.ActualQty)
	}
	now := time.Now()
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := requireEditableStocktake(tx, w.StocktakeID); err != nil {
			return err
		}
		// 账面数**取当下的真实账面**，而不是硬写 0：如果这个 (件, 库位) 其实
		// 有账面数，它不是盘盈行，是一行常规盘点 —— 让 book_qty=0 会把"账上
		// 有 5 个、盘出 7 个"错写成"盘盈 7 个"。
		cur, err := levelQty(tx, w.PartID, w.LocationID)
		if err != nil {
			return err
		}
		actual := w.ActualQty
		row := &mechops.StocktakeItem{
			StocktakeID: w.StocktakeID,
			PartID:      w.PartID,
			LocationID:  w.LocationID,
			BookQty:     cur,
			ActualQty:   &actual,
			State:       mechops.StocktakeItemCounted,
			DiffReason:  w.DiffReason,
			Note:        w.Note,
			CreatedAt:   now, UpdatedAt: now,
		}
		if err := tx.Create(row).Error; err != nil {
			// uk_take_item：一张单内同一 (件, 库位) 只能一行。撞键说明"同件同柜
			// 盘两次"，而两条行会让同一笔实物被计两次差异。
			if errors.Is(uniqueViolation(err), errs.ErrConflict) {
				return fmt.Errorf("%w: 这个「备件 + 库位」在本单里已经有一行了（同一处只能盘一次）；"+
					"请直接改那一行的实盘数", errs.ErrConflict)
			}
			return err
		}
		return refreshHeaderCounts(tx, w.StocktakeID, now)
	})
	if err != nil {
		return nil, err
	}
	return r.GetStocktake(ctx, w.StocktakeID)
}

// SetItemState 改一行的状态（本切片只用于 excluded）。
func (r *Repo) SetItemState(ctx context.Context, w biz.ItemStateWrite) (*biz.StocktakeDetail, error) {
	if w.StocktakeID == 0 || w.ItemID == 0 {
		return nil, fmt.Errorf("%w: stocktake id and item id are required", errs.ErrInvalid)
	}
	if !mechops.IsValidStocktakeItemState(w.State) {
		return nil, fmt.Errorf("%w: state %q 不在闭集里", errs.ErrInvalid, w.State)
	}
	now := time.Now()
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := requireEditableStocktake(tx, w.StocktakeID); err != nil {
			return err
		}
		sets := map[string]any{"state": w.State, "updated_at": now}
		if w.State == mechops.StocktakeItemExcluded {
			// 排除 = 本单不管这一行。清掉已录的数与原因，避免"排除了但还带着
			// 一个实盘数"这种半状态在报表里被当成差异。
			sets["actual_qty"] = nil
			sets["diff_reason"] = ""
		}
		res := tx.Model(&mechops.StocktakeItem{}).
			Where("id = ? AND stocktake_id = ? AND delete_marker = 0", w.ItemID, w.StocktakeID).
			Updates(sets)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			var n int64
			if err := tx.Model(&mechops.StocktakeItem{}).
				Where("id = ? AND stocktake_id = ? AND delete_marker = 0", w.ItemID, w.StocktakeID).
				Count(&n).Error; err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: stocktake item", errs.ErrNotFound)
			}
		}
		return refreshHeaderCounts(tx, w.StocktakeID, now)
	})
	if err != nil {
		return nil, err
	}
	return r.GetStocktake(ctx, w.StocktakeID)
}

// requireEditableStocktake 断言单据可编辑（草稿且未被重开单取代）。
//
// 三条拒绝理由要分开说，因为它们指向三个不同的下一步：
//
//	不存在            → 404（去列表里找）
//	已提交            → 409（R-38-10：纠错只能再盘一次）
//	已被重开单取代    → 409（它的 book_qty 已过期，改它等于把两个版本的账面
//	                     混在一张单里；去新的那张改）
func requireEditableStocktake(tx *gorm.DB, id uint64) error {
	var row mechops.Stocktake
	if err := tx.Where("id = ? AND delete_marker = 0", id).First(&row).Error; err != nil {
		return notFoundOr(err, "stocktake")
	}
	if row.State == mechops.StocktakeStateSubmitted {
		return fmt.Errorf("%w: 盘点单 %s 已提交，不可再修改（R-38-10：纠错只能再盘一次）",
			errs.ErrConflict, row.TakeCode)
	}
	if row.SupersededBy != nil {
		return fmt.Errorf("%w: 盘点单 %s 已被重开单（#%d）取代，请去那张单上继续录入",
			errs.ErrConflict, row.TakeCode, *row.SupersededBy)
	}
	return nil
}

// refreshHeaderCounts 重算单头上的两个缓存列（line_count / unentered_count）。
//
// 缓存只服务列表页与审计 payload（"本单共 12 行、还有 3 行没盘"）。**提交判定
// 不读它** —— 提交永远现查 items，因为"缓存没更新"绝不能让一张还有未盘行的单
// 提交成功。
//
// 为什么两个一起刷而不是各刷各的（DEFECT-T38-01）：`line_count` 原来只在建单
// 时算一次，之后 `POST /items` 追加盘盈行（R-38-3）不再更新它，于是单据与审计
// 里的"本单共 N 行"永远停在建单那一刻 —— 用户加了一行，行数不变，会以为
// "我加的那行没生效"。两列都是"明细的派生值"，从同一个 COUNT 语句出来才不会
// 各自漂移；分成两个函数是这种漂移最常见的成因（新增一条写路径时只记得调其中一个）。
//
// 一条语句数两件事：`COUNT(*)` + `SUM(CASE WHEN ...)`（CASE WHEN 不是方言函数，
// 跨方言三禁不涉及）。`COALESCE(SUM(...), 0)` 兜住"0 行明细"：SUM 空集为 NULL，
// 直接扫进 int 会在 Scan 阶段报类型错误，而那个错误的表现是"列表页 500"。
func refreshHeaderCounts(tx *gorm.DB, id uint64, now time.Time) error {
	// 别名必须是 line_count 而不是 lines（DT-C-01 / FR-505）：**LINES 是 MySQL 8
	// 的保留字**（`LOAD DATA … LINES TERMINATED BY`），未加反引号的
	// `COUNT(*) AS lines` 直接 1064 语法错。SQLite 没有这个保留字，所以本包的
	// 单测（全走 SQLite）一条都没红 —— 47 上 Patch / CreateItem / Exclude /
	// Reopen 四条写路径（共用这个函数的全部）则全部 500，FR-505 整条不可用。
	// 顺带对齐：单头上那一列本来就叫 line_count，投影与目标列同名，读代码的人
	// 不用再对着两个名字翻译一次。
	var c struct {
		LineCount int `gorm:"column:line_count"`
		Unentered int `gorm:"column:unentered"`
	}
	if err := tx.Model(&mechops.StocktakeItem{}).
		Select("COUNT(*) AS line_count, COALESCE(SUM(CASE WHEN state = ? THEN 1 ELSE 0 END), 0) AS unentered",
			mechops.StocktakeItemUnentered).
		Where("stocktake_id = ? AND delete_marker = 0", id).
		Scan(&c).Error; err != nil {
		return err
	}
	return tx.Model(&mechops.Stocktake{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"line_count":      c.LineCount,
			"unentered_count": c.Unentered,
			"updated_at":      now,
		}).Error
}

// ---------------------------------------------------------------------------
// 提交（R-38-6 / R-38-7）
// ---------------------------------------------------------------------------

// submitItemRow 是提交对账的一次性取数（明细 + 当前账面 + 展示列）。
type submitItemRow struct {
	ID           uint64 `gorm:"column:id"`
	PartID       uint64 `gorm:"column:part_id"`
	LocationID   uint64 `gorm:"column:location_id"`
	BookQty      int    `gorm:"column:book_qty"`
	ActualQty    *int   `gorm:"column:actual_qty"`
	State        string `gorm:"column:state"`
	PartCode     string `gorm:"column:part_code"`
	LocationCode string `gorm:"column:location_code"`
	// LevelID 是水位行的主键（不存在时为 0）。CAS 要按主键定位（G-2）：
	// 用 (part_id, location_id) 当键在 SQLite 上也能定位到唯一一条活行，但
	// 那是"依赖唯一索引不含软删行"的推理；主键是直接成立的，而且更快。
	LevelID    uint64 `gorm:"column:level_id"`
	CurrentQty int    `gorm:"column:current_qty"`
}

// SubmitStocktakeTx 提交：一个事务里对账、调库存、置状态（设计 §5.2）。
//
// 顺序与理由：
//
//	① 逐行取数（明细 LEFT JOIN 当前水位）—— 一次查询，不做 N+1；
//	② 有 unentered → 400（R-38-4）。**先于**账面比对：未盘行是"活没干完"，
//	   账面变动是"你干活的这段时间世界变了"，前者该先说；
//	③ 任一 book_qty != current → **整单** 409（R-38-6），原单一个字段都不改；
//	④ 全部相等 → 逐行调库存 + 写流水 + 同步汇总 + 置 submitted。
func (r *Repo) SubmitStocktakeTx(ctx context.Context, w biz.SubmitStocktakeWrite) (*biz.StocktakeDetail, error) {
	if w.StocktakeID == 0 {
		return nil, fmt.Errorf("%w: stocktake id is required", errs.ErrInvalid)
	}
	now := w.Now
	if now.IsZero() {
		now = time.Now()
	}
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var header mechops.Stocktake
		if err := tx.Where("id = ? AND delete_marker = 0", w.StocktakeID).First(&header).Error; err != nil {
			return notFoundOr(err, "stocktake")
		}
		if header.State == mechops.StocktakeStateSubmitted {
			return fmt.Errorf("%w: 盘点单 %s 已提交过，不可重复提交", errs.ErrConflict, header.TakeCode)
		}
		if header.SupersededBy != nil {
			return fmt.Errorf("%w: 盘点单 %s 已被重开单（#%d）取代，请提交那张单",
				errs.ErrConflict, header.TakeCode, *header.SupersededBy)
		}
		rows, err := loadSubmitItems(tx, w.StocktakeID)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return fmt.Errorf("%w: 盘点单没有任何明细行", errs.ErrInvalid)
		}
		// ② 未盘行：先报"活没干完"。
		unentered := make([]biz.StocktakeUnenteredLine, 0, 4)
		for _, row := range rows {
			if row.State == mechops.StocktakeItemUnentered {
				unentered = append(unentered, biz.StocktakeUnenteredLine{
					ItemID: row.ID, PartCode: row.PartCode, LocationCode: row.LocationCode,
					BookQty: row.BookQty,
				})
			}
		}
		if len(unentered) > 0 {
			return &biz.UnenteredError{StocktakeID: header.ID, TakeCode: header.TakeCode, Lines: unentered}
		}
		// ③ 逐行比对、整单判定（R-38-6）。
		changed := make([]biz.BookChangedLine, 0, 4)
		for _, row := range rows {
			if row.State != mechops.StocktakeItemCounted {
				continue // excluded 不参与（R-38-4）
			}
			if row.BookQty != row.CurrentQty {
				changed = append(changed, biz.BookChangedLine{
					ItemID: row.ID, PartID: row.PartID, PartCode: row.PartCode,
					LocationID: row.LocationID, LocationCode: row.LocationCode,
					BookQty: row.BookQty, CurrentQty: row.CurrentQty,
					Delta: row.CurrentQty - row.BookQty,
				})
			}
		}
		if len(changed) > 0 {
			return &biz.BookChangedError{StocktakeID: header.ID, TakeCode: header.TakeCode, Lines: changed}
		}
		// ④ 调库存。只对**有差异**的 counted 行落账：无差异行写一条 delta=0 的
		// 流水等于给账本灌噪声，而"盘点确认了账面"这件事由单据本身表达。
		partDelta := make(map[uint64]int, len(rows))
		for _, row := range rows {
			if row.State != mechops.StocktakeItemCounted || row.ActualQty == nil {
				continue
			}
			delta := *row.ActualQty - row.BookQty
			if delta == 0 {
				continue
			}
			if err := applyStocktakeLine(tx, header, row, *row.ActualQty, delta, now); err != nil {
				return err
			}
			partDelta[row.PartID] += delta
		}
		// 汇总列同步（逐件累加）。排序只为让同一批数据写同样的语句。
		partIDs := make([]uint64, 0, len(partDelta))
		for id := range partDelta {
			partIDs = append(partIDs, id)
		}
		sort.Slice(partIDs, func(i, j int) bool { return partIDs[i] < partIDs[j] })
		for _, id := range partIDs {
			if err := tx.Model(&mechops.SparePart{}).
				Where("id = ? AND delete_marker = 0", id).
				Updates(map[string]any{
					"stock":      gorm.Expr("stock + ?", partDelta[id]),
					"updated_at": now,
				}).Error; err != nil {
				return err
			}
		}
		// 置 submitted。WHERE 带上 state/superseded 做 CAS：两个提交并发时
		// 只有一个能改到行，另一个拿到 0 行 —— 那是"别人刚刚提交了"，
		// 必须报冲突而不是静默把库存再调一次。
		res := tx.Model(&mechops.Stocktake{}).
			Where("id = ? AND state = ? AND superseded_by IS NULL AND delete_marker = 0",
				header.ID, mechops.StocktakeStateDraft).
			Updates(map[string]any{
				"state":           mechops.StocktakeStateSubmitted,
				"submitted_by":    w.SubmittedBy,
				"submitted_at":    now,
				"unentered_count": 0,
				"updated_at":      now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: 盘点单 %s 刚刚被另一个请求提交（并发提交），请刷新",
				errs.ErrConflict, header.TakeCode)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.GetStocktake(ctx, w.StocktakeID)
}

// loadSubmitItems 一次取回明细 + 当前账面（提交对账的输入）。
//
// LEFT JOIN 水位：**水位行不存在 = 当前账面 0**。这一点很关键 —— 一张冻结时
// 有 3 个、后来水位行被删掉的明细，当前账面就是 0，必须判成"账面已变"（409），
// 而不是当成"没有这一行、跳过"。
func loadSubmitItems(tx *gorm.DB, stocktakeID uint64) ([]submitItemRow, error) {
	rows := make([]submitItemRow, 0, 64)
	if err := tx.Table("mechops_stocktake_items AS i").
		Select("i.id AS id, i.part_id AS part_id, i.location_id AS location_id, "+
			"i.book_qty AS book_qty, i.actual_qty AS actual_qty, i.state AS state, "+
			"COALESCE(p.part_code, '') AS part_code, "+
			"COALESCE(s.location_code, '') AS location_code, "+
			"COALESCE(l.id, 0) AS level_id, COALESCE(l.qty, 0) AS current_qty").
		Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = i.part_id").
		Joins("LEFT JOIN mechops_stock_locations AS s ON s.id = i.location_id").
		Joins("LEFT JOIN mechops_spare_stock_levels AS l ON l.part_id = i.part_id "+
			"AND l.location_id = i.location_id AND l.delete_marker = 0").
		Where("i.stocktake_id = ? AND i.delete_marker = 0", stocktakeID).
		Order("i.id ASC").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// applyStocktakeLine 落一行盘点差异：改水位、写流水。
//
// 与领用的条件扣减不同，这里**没有"够不够"的闸门**：盘点的全部意义就是"把账面
// 改成实盘"，它必须能把 5 改成 2、把 0 改成 7。任何 `WHERE qty >= ?` 之类的
// 乐观闸门都会让"实盘小于账面"这种最常见的情形失败。
//
// 但**必须有一条"账面还是不是它"的闸门**（G-2）：`WHERE id = ? AND qty = ?`
// 里的 qty 是对账时刻（loadSubmitItems）读到的当前值，等价于一次比较并交换。
//
//	WHERE id = ?             按主键定位这一条水位
//	AND qty = row.CurrentQty 乐观锁：值没被人动过才写
//
// 为什么不能像原来那样写 `WHERE part_id=? AND location_id=?` 直接 `SET qty=actual`：
// ③ 的逐行比对发生在**事务开始时的读**上，而"比对通过 → 这一行落账"之间隔着
// 前面若干行的 UPDATE。一张 3000 行的单，第 1 行和第 3000 行的落账时刻相差
// 几十毫秒到几秒；这期间只要有另一笔领用/补货改了同一行，`SET qty=actual` 就会
// 把那次真实变动**静默覆盖**掉 —— 账面上看不出来（流水里只有盘点那条），
// 而实物与账从此不一致，且没有任何人知道。CAS 让这种情况变成一次明确的 409。
//
// 注意 CAS 的 qty 用的是**对账时读到的** CurrentQty，而不是 BookQty：两者在
// ③ 通过时相等，但写 CurrentQty 让这条语句自身就成立（不依赖"③ 一定跑过"这个
// 调用顺序假设 —— 顺序假设是最容易被后来者改坏的东西）。
func applyStocktakeLine(tx *gorm.DB, header mechops.Stocktake, row submitItemRow, actual, delta int, now time.Time) error {
	if row.LevelID != 0 {
		res := tx.Model(&mechops.SpareStockLevel{}).
			Where("id = ? AND qty = ?", row.LevelID, row.CurrentQty).
			Updates(map[string]any{"qty": actual, "updated_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return stocktakeConcurrentBookChange(tx, header, row)
		}
		return writeStocktakeMovement(tx, header, row, actual, delta, now)
	}
	// 水位行不存在（盘盈行在建单时该库位没有账面）：建一行。
	// 这里的"不存在"已经由 ③ 的 book==current 比对保证了 book 也是 0，
	// 所以这不是"凭空造一行有量的水位"。
	level := &mechops.SpareStockLevel{
		PartID: row.PartID, LocationID: row.LocationID, Qty: actual,
		KanbanState: mechops.KanbanStateFull,
		CreatedAt:   now, UpdatedAt: now,
	}
	if err := tx.Create(level).Error; err != nil {
		// 并发下别人刚建了同一 (件, 柜)：退回一次 CAS。
		again := tx.Model(&mechops.SpareStockLevel{}).
			Where("part_id = ? AND location_id = ? AND qty = ?", row.PartID, row.LocationID, row.CurrentQty).
			Updates(map[string]any{"qty": actual, "updated_at": now})
		if again.Error != nil {
			return again.Error
		}
		if again.RowsAffected == 0 {
			return stocktakeConcurrentBookChange(tx, header, row)
		}
	}
	return writeStocktakeMovement(tx, header, row, actual, delta, now)
}

// stocktakeConcurrentBookChange 把"CAS 落空"翻译成**整单** 409（R-38-6 的同一
// 个出口，不是新造一种错误）。
//
// 为什么复用 biz.BookChangedError 而不是另建一个"并发冲突"哨兵：前端对"账面
// 变了"的处置只有两种动作 —— 重开（保留已录实盘数）或放弃。多一个哨兵就多一个
// 前端必须认识、却做不出不同处置的分支；而 `BookChangedError` 正好带着那两个
// 按钮，错误文案也已经在讲"你盘点期间这些库位发生了领用或补货"。
//
// 这里把**真实的当前值**读出来填进 409 body（而不是把对账时的旧值再报一遍）：
// 用户看到的必须是"现在是几"，否则他重开之后还是对不上。
//
// 读回时同样按 `delete_marker = 0` 过滤：水位行被并发软删 → 当前账面就是 0，
// 这与 loadSubmitItems 的 `COALESCE(l.qty, 0)` 同一口径（"行没了 = 账面 0"，
// 不是"没有这一行、跳过"）。
func stocktakeConcurrentBookChange(tx *gorm.DB, header mechops.Stocktake, row submitItemRow) error {
	var cur int
	if err := tx.Model(&mechops.SpareStockLevel{}).
		Where("id = ? AND delete_marker = 0", row.LevelID).
		Pluck("qty", &cur).Error; err != nil {
		return err
	}
	return &biz.BookChangedError{
		StocktakeID: header.ID,
		TakeCode:    header.TakeCode,
		Lines: []biz.BookChangedLine{{
			ItemID: row.ID, PartID: row.PartID, PartCode: row.PartCode,
			LocationID: row.LocationID, LocationCode: row.LocationCode,
			BookQty: row.BookQty, CurrentQty: cur, Delta: cur - row.BookQty,
		}},
	}
}

// writeStocktakeMovement 写一条盘点调整流水（append-only，无 delete_marker）。
func writeStocktakeMovement(tx *gorm.DB, header mechops.Stocktake, row submitItemRow, actual, delta int, now time.Time) error {
	mv := &mechops.StockMovement{
		PartID: row.PartID, LocationID: row.LocationID,
		DeltaQty: delta, QtyAfter: actual,
		MovementType: mechops.MovementTypeStocktakeAdjust,
		SourceType:   mechops.MovementSourceStocktake,
		SourceID:     header.ID, SourceNo: header.TakeCode,
		CreatedAt: now,
	}
	return tx.Create(mv).Error
}

// ---------------------------------------------------------------------------
// 重开（R-38-6 的动作①）
// ---------------------------------------------------------------------------

// ReopenStocktakeTx 按当前账面重开一张新单，**继承原单已录的实盘数**。
//
// 一个事务：建新单 + 冻结当前账面 + 把原单的 actual/reason/note 搬过去 + 标记
// 原单 superseded_by。原单**不会**被删除、也不会改库存 —— 它是"当时那一版"的
// 证据，409 之后用户正是靠它来核对"我录的数还在不在"。
//
// 继承的边界（写清楚，免得后来者以为是漏做）：
//
//	counted    → 继承 actual_qty / diff_reason / note，state=counted
//	excluded   → 继承 excluded（那是人做的决定，重开不该把它翻回来）
//	unentered  → 保持未录（没录过的东西没有可继承的）
//
// 范围**不重新解析**：新单沿用原单的那批 (件, 库位)。事后新出现的库存行不会
// 自动进入这张单 —— 那会让"重开"变成"换一个更大的范围"，而用户点的是"重开"。
func (r *Repo) ReopenStocktakeTx(ctx context.Context, w biz.ReopenStocktakeWrite) (*biz.StocktakeDetail, error) {
	if w.StocktakeID == 0 {
		return nil, fmt.Errorf("%w: stocktake id is required", errs.ErrInvalid)
	}
	now := w.Now
	if now.IsZero() {
		now = time.Now()
	}
	var newID uint64
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var old mechops.Stocktake
		if err := tx.Where("id = ? AND delete_marker = 0", w.StocktakeID).First(&old).Error; err != nil {
			return notFoundOr(err, "stocktake")
		}
		if old.State == mechops.StocktakeStateSubmitted {
			// R-38-10：已提交不可编辑，纠错只能再盘一次 —— 所以"重开"只对
			// 草稿有意义。已提交的单要重来，是新建一张单（新范围/新时刻）。
			return fmt.Errorf("%w: 盘点单 %s 已提交，不能重开（已提交的纠错只能再盘一次）",
				errs.ErrConflict, old.TakeCode)
		}
		if old.SupersededBy != nil {
			return fmt.Errorf("%w: 盘点单 %s 已被重开过（#%d），请去那张单上继续",
				errs.ErrConflict, old.TakeCode, *old.SupersededBy)
		}
		items := make([]mechops.StocktakeItem, 0, old.LineCount)
		if err := tx.Where("stocktake_id = ? AND delete_marker = 0", old.ID).
			Order("id ASC").Find(&items).Error; err != nil {
			return err
		}
		header := &mechops.Stocktake{
			TakeCode: w.TakeCode, ScopeJSON: old.ScopeJSON, ScopeAll: old.ScopeAll,
			SectionCode: old.SectionCode, State: mechops.StocktakeStateDraft,
			CreatedBy: w.CreatedBy, LineCount: len(items),
			CreatedAt: now, UpdatedAt: now,
		}
		if err := tx.Create(header).Error; err != nil {
			return uniqueViolation(err)
		}
		newID = header.ID
		for start := 0; start < len(items); start += stocktakeInsertBatch {
			end := start + stocktakeInsertBatch
			if end > len(items) {
				end = len(items)
			}
			batch := make([]*mechops.StocktakeItem, 0, end-start)
			for _, it := range items[start:end] {
				// 新单的账面 = **此刻**的真实数量（这正是"重开"的意义）。
				cur, err := levelQty(tx, it.PartID, it.LocationID)
				if err != nil {
					return err
				}
				row := &mechops.StocktakeItem{
					StocktakeID: header.ID,
					PartID:      it.PartID,
					LocationID:  it.LocationID,
					BookQty:     cur,
					State:       it.State,
					DiffReason:  it.DiffReason,
					Note:        it.Note,
					CreatedAt:   now, UpdatedAt: now,
				}
				if it.State == mechops.StocktakeItemCounted && it.ActualQty != nil {
					actual := *it.ActualQty
					row.ActualQty = &actual // ← 保留已录实盘数（R-38-6 动作①的全部意义）
				}
				if it.State == mechops.StocktakeItemExcluded {
					row.ActualQty = nil
					row.DiffReason = ""
				}
				batch = append(batch, row)
			}
			if err := tx.Create(batch).Error; err != nil {
				return uniqueViolation(err)
			}
		}
		if err := refreshHeaderCounts(tx, header.ID, now); err != nil {
			return err
		}
		// 原单标记 superseded_by（**不改库存**，也不改它的任何明细）。
		return tx.Model(&mechops.Stocktake{}).
			Where("id = ?", old.ID).
			Updates(map[string]any{"superseded_by": header.ID, "updated_at": now}).Error
	})
	if err != nil {
		return nil, err
	}
	return r.GetStocktake(ctx, newID)
}

// DeleteStocktake 软删一张草稿（409 的动作②）。
//
// 已提交不可删（R-38-10）；已被重开单取代的也不可删（它是那一版账面的证据，
// 删掉之后新单的 superseded_by 就指向一张不存在的单）。
func (r *Repo) DeleteStocktake(ctx context.Context, id uint64) error {
	if id == 0 {
		return fmt.Errorf("%w: stocktake id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).
		Where("id = ? AND state = ? AND superseded_by IS NULL AND delete_marker = 0",
			id, mechops.StocktakeStateDraft).
		Delete(&mechops.Stocktake{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		var row mechops.Stocktake
		if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&row).Error; err != nil {
			return notFoundOr(err, "stocktake")
		}
		switch {
		case row.State == mechops.StocktakeStateSubmitted:
			return fmt.Errorf("%w: 盘点单 %s 已提交，不可删除（R-38-10）", errs.ErrConflict, row.TakeCode)
		case row.SupersededBy != nil:
			return fmt.Errorf("%w: 盘点单 %s 已被重开单（#%d）取代，不可删除（它是那一版账面的证据）",
				errs.ErrConflict, row.TakeCode, *row.SupersededBy)
		}
		return fmt.Errorf("%w: stocktake", errs.ErrConflict)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 台账（R-38-9）与领用门禁（§5.4④）
// ---------------------------------------------------------------------------

// StocktakeSummary 是差异台账：按单据聚合盘盈/盘亏行数与相符率。
//
// 为什么在 SQL 里用 CASE WHEN 而不是把行搬回 Go 聚合：台账要按中心 + 时间段
// 过滤，搬回 Go 意味着先把整段时期的明细全部读回来。`SUM(CASE WHEN ... THEN 1
// ELSE 0 END)` 在 MySQL 与 SQLite 上写法完全一致（它不是方言函数），不违反
// 跨方言三禁中的任何一条。
func (r *Repo) StocktakeSummary(ctx context.Context, q biz.StocktakeSummaryQuery) ([]biz.StocktakeSummaryRow, error) {
	db := r.ctx(ctx).
		Table("mechops_stocktakes AS t").
		Joins("LEFT JOIN mechops_stocktake_items AS i ON i.stocktake_id = t.id AND i.delete_marker = 0").
		Where("t.delete_marker = 0 AND t.state = ?", mechops.StocktakeStateSubmitted)
	if q.SectionCode != "" {
		db = db.Where("t.section_code = ?", q.SectionCode)
	}
	if q.From != nil {
		db = db.Where("t.submitted_at >= ?", q.From.UTC())
	}
	if q.To != nil {
		db = db.Where("t.submitted_at < ?", q.To.UTC())
	}
	if q.Reason != "" {
		// 按原因过滤：只保留包含该原因的**单据**（台账的粒度是单据），
		// 而下面的逐原因计数仍按整单统计 —— 混着筛会让"这张单的盘亏行数"
		// 变成"这张单里该原因的行数"，两者不是一回事。
		db = db.Where(`EXISTS (SELECT 1 FROM mechops_stocktake_items x
			WHERE x.stocktake_id = t.id AND x.delete_marker = 0 AND x.diff_reason = ?)`, q.Reason)
	}
	// T-51 P1-2：差异台账与列表同一口径（同一条派生：明细行的库位 dom）。
	db = stocktakeInCentre(db, "t.id", q.Doms)
	type raw struct {
		StocktakeID    uint64     `gorm:"column:stocktake_id"`
		TakeCode       string     `gorm:"column:take_code"`
		SectionCode    string     `gorm:"column:section_code"`
		SubmittedAt    *time.Time `gorm:"column:submitted_at"`
		CreatedAt      time.Time  `gorm:"column:created_at"`
		CreatedBy      uint64     `gorm:"column:created_by"`
		SubmittedBy    *uint64    `gorm:"column:submitted_by"`
		SubmittedLines int        `gorm:"column:submitted_lines"`
		NoDiffLines    int        `gorm:"column:no_diff_lines"`
		SurplusLines   int        `gorm:"column:surplus_lines"`
		SurplusQty     int        `gorm:"column:surplus_qty"`
		ShortageLines  int        `gorm:"column:shortage_lines"`
		ShortageQty    int        `gorm:"column:shortage_qty"`
	}
	raws := make([]raw, 0, 64)
	if err := db.
		Select("t.id AS stocktake_id, t.take_code AS take_code, t.section_code AS section_code, " +
			"t.submitted_at AS submitted_at, t.created_at AS created_at, " +
			"t.created_by AS created_by, t.submitted_by AS submitted_by, " +
			"SUM(CASE WHEN i.state = 'counted' THEN 1 ELSE 0 END) AS submitted_lines, " +
			"SUM(CASE WHEN i.state = 'counted' AND i.actual_qty = i.book_qty THEN 1 ELSE 0 END) AS no_diff_lines, " +
			"SUM(CASE WHEN i.state = 'counted' AND i.actual_qty > i.book_qty THEN 1 ELSE 0 END) AS surplus_lines, " +
			"SUM(CASE WHEN i.state = 'counted' AND i.actual_qty > i.book_qty " +
			"THEN i.actual_qty - i.book_qty ELSE 0 END) AS surplus_qty, " +
			"SUM(CASE WHEN i.state = 'counted' AND i.actual_qty < i.book_qty THEN 1 ELSE 0 END) AS shortage_lines, " +
			"SUM(CASE WHEN i.state = 'counted' AND i.actual_qty < i.book_qty " +
			"THEN i.book_qty - i.actual_qty ELSE 0 END) AS shortage_qty").
		Group("t.id, t.take_code, t.section_code, t.submitted_at, t.created_at, t.created_by, t.submitted_by").
		Order("t.submitted_at DESC, t.id DESC").
		Scan(&raws).Error; err != nil {
		return nil, err
	}
	out := make([]biz.StocktakeSummaryRow, 0, len(raws))
	for _, it := range raws {
		row := biz.StocktakeSummaryRow{
			StocktakeID: it.StocktakeID, TakeCode: it.TakeCode, SectionCode: it.SectionCode,
			SubmittedAt: it.SubmittedAt, CreatedBy: it.CreatedBy, SubmittedBy: it.SubmittedBy,
			SubmittedLines: it.SubmittedLines, NoDiffLines: it.NoDiffLines,
			SurplusLines: it.SurplusLines, SurplusQty: it.SurplusQty,
			ShortageLines: it.ShortageLines, ShortageQty: it.ShortageQty,
		}
		// 相符率与详情同源（StocktakeMatchRate），保证"详情页的数字与台账的数字"
		// 永远不会是两个算法。
		row.Rate = mechops.StocktakeMatchRate(it.NoDiffLines, it.SubmittedLines)
		if it.SubmittedAt != nil {
			// 跨度 = 提交 − 建单（含分批录入的自然间隔，**不是人工工时**）。
			span := int64(it.SubmittedAt.Sub(it.CreatedAt).Seconds())
			row.ElapsedSpanSeconds = &span
		}
		out = append(out, row)
	}
	return out, nil
}

// HasOpenStocktake 报告"这次领用会不会撞上一张进行中的盘点"（设计 §5.4④，
// G-1 的收窄）。
//
// 判据四件，缺一不可：
//
//	state = 'draft'        已完成的不封（提交之后库存已经对上实盘了）
//	superseded_by IS NULL  被重开单取代的旧单不再封（它已经过期，挡着没意义）
//	delete_marker = 0      作废的不封
//	scope_all = 1 OR section_code IN (?)   ← **G-1 的核心**
//
// # 为什么不是"只看 scope_all=1"
//
// 设计 §5.4④ 的字面是"全库盘点期间禁止领件"，落地时按字面实现成
// `scope_all = 1`。那是对的**一半**：全库盘点把上线后的新领用吸进基线，账从此
// 差一截，所以必须封。但"局部盘点不封领用"这条推论是**错的**，理由有三条：
//
//  1. **局部盘点同样冻结 book_qty**。一张盘 A 柜（3 个库位）的单，如果录入
//     期间有人从 A 柜领走 2 个，提交时 ③ 的逐行比对必然 409 —— 用户白盘一遍，
//     还得重开再盘一遍。门禁的成本是"这几个柜暂时不能领"，收益是"这张单不会
//     注定失败"。
//  2. **有些局部变动连 409 都发现不了**。`excluded` 的行不参与对账（R-38-4），
//     盘盈行的 book_qty 是瞬间的账面（0），它们的库存被领走都不会让提交失败 ——
//     于是盘点结论"这个柜清点过了/这行排除"与实际不符，而**没有任何告警**。
//     静默的错误比一次 409 贵得多。
//  3. **"局部"这个概念本身只在 section_code 上有意义**。设计里的范围是
//     location_ids / part_ids 的任意组合，一个 `part_ids=[某件]` 的单覆盖所有
//     中心的所有库位 —— 它 scope_all=false，但它冻结的账面遍布全库。用
//     section_code 收窄是**能给出保守答案**的最粗粒度：同一中心内可能多封一点
//     （比如那张单只盘了 A 柜、而 B 柜也被封），但绝不会漏封。
//
// 反向的风险是"封得太宽，把人挡住"：跨中心的领用不受影响（只封本中心），
// 而且被封的人有一条明确出路（等提交 / 让库管放弃那张单），错误文案里给了
// 两个动作。所以宁可从宽。
//
// # sectionCodes 为空的两种含义
//
// 调用方传入的是本次领用所有明细行的库位所属中心（去重）。为空只有两种原因：
//
//	① 库位没有 section_code（未指派中心）—— 传 "" 会让 `IN ('')` 命中全部
//	   "跨中心"盘点单（它们的 section_code 也是空串），把无关的领用一起封掉；
//	   所以调用方把空串剔掉，这里退化成只看 scope_all；
//	② 调用方没有库位上下文 —— 同上，只看全库单。
//
// 退化方向是"封得少一点"，所以它必须与"这条门禁是保守估计"这件事一起看：
// 空中心的库位本来就游离在中心账之外，而**全库**盘点仍然会封住它（这是基线
// 切换窗口里唯一真正致命的情形）。
func (r *Repo) HasOpenStocktake(ctx context.Context, sectionCodes []string) (*biz.OpenStocktakeRef, error) {
	q := r.ctx(ctx).
		Table("mechops_stocktakes").
		Select("id AS id, take_code AS take_code, created_at AS created_at").
		Where("state = ? AND superseded_by IS NULL AND delete_marker = 0",
			mechops.StocktakeStateDraft)
	if len(sectionCodes) > 0 {
		q = q.Where("(scope_all = ? OR section_code IN ?)", true, sectionCodes)
	} else {
		q = q.Where("scope_all = ?", true)
	}
	var row biz.OpenStocktakeRef
	if err := q.Order("id DESC").Limit(1).Scan(&row).Error; err != nil {
		return nil, err
	}
	if row.ID == 0 {
		return nil, nil
	}
	return &row, nil
}

// stocktakeInCentre 把"盘点单的中心"谓词加到任意以 `mechops_stocktakes` 为
// 外层的查询上（列表 / 差异台账 / 详情同一条）。
//
// 派生口径（T-51 P1-2，与 biz.requireStocktakeInCentre 逐条相同）：
//
//	一张盘点单属于哪些中心 = 它的明细行所在库位的 dom 集合
//
// 为什么按明细而不是单据上的 section_code：section_code 是路段码，与 dom 之间
// 没有函数依赖（设计 §3.4 的第一行结论）。
//
// 三态（见 dom_scope.go 对"派生一侧"的说明）：
//
//	doms == nil          → EXISTS(明细 ⋈ 库位 WHERE dom <> '')      （超管：不限中心，未归属仍不可见）
//	doms 非 nil 且为空   → 1 = 0（一个中心都没有 → 匹配不到）
//	doms 非 nil 且有元素 → EXISTS(明细 ⋈ 库位 WHERE dom <> '' AND dom IN (...))
func stocktakeInCentre(db *gorm.DB, idColumn string, doms []string) *gorm.DB {
	if doms == nil {
		// 超管：不限中心，但明细落在未归属库位上的单仍然匹配不到（D-6）。
		return db.Where("EXISTS (SELECT 1 FROM mechops_stocktake_items AS ci " +
			"WHERE ci.stocktake_id = " + idColumn + " AND ci.delete_marker = 0 " +
			"AND ci.location_id IN (SELECT id FROM mechops_stock_locations WHERE dom <> ''))")
	}
	if len(doms) == 0 {
		return db.Where("1 = 0")
	}
	return db.Where("EXISTS (SELECT 1 FROM mechops_stocktake_items AS ci "+
		"WHERE ci.stocktake_id = "+idColumn+" AND ci.delete_marker = 0 "+
		"AND ci.location_id IN (SELECT id FROM mechops_stock_locations "+
		"WHERE dom <> '' AND dom IN ?))", doms)
}
