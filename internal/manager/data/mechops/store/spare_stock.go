package store

// T-37 / FR-504 两级库存、看板与领用的写入侧（mechops_stock_movements /
// mechops_replenishments，第 33、34 张表）+ 库位/水位/补货/流水的读写面。
//
// 六条纪律，写在这里因为它们决定了下面每一行的形状：
//
//  1. **事务只在本文件的三个复合方法里**：IssueParts（领用）、OpenReplenishment
//     （扫码建单 + 置空看板）、CreateTransfer / ReceiveReplenishment（出入同
//     事务）。biz 不 import gorm、也看不见 Transaction。
//  2. **扣减用条件 UPDATE，禁止"先 SELECT 再判断"**：
//     `SET qty = qty - ? WHERE qty >= ?` + `RowsAffected == 0` 立即失败。
//     先查后改在两个实例并发时有窗口，而 R-37-5 明确要求"并发下被他人先扣掉
//     → 同 409，不允许自动部分扣减"。
//  3. **任一失败即返回错误，让 GORM 回滚整单**：不是"扣了再加回来" ——
//     回补会在 updated_at / 流水 id 上留下痕迹，而 PRD 的回滚目标是"与提交前
//     逐字段一致"。
//  4. **流水 append-only**：没有 delete_marker、没有 UPDATE（除了回填
//     work_order_event_id 那一列 —— 它是同一笔事实的第二个键，不是内容变更）。
//  5. **open_key 在关闭时必须写 NULL**：目前只有 `fulfilled` 一条关闭路径
//     （`ReceiveReplenishment` 的达标分支与 `CreateTransfer` 的"建单即完成"），
//     漏写那一处，该库位就**永久**不能再建补货单（唯一索引里那条旧的 "open"
//     还在），而症状是"扫码没反应"，没人会想到是唯一索引。
//     `cancelled` 是闭集里预留的取值、**本期没有作废入口** —— 将来加作废端点时
//     必须同样置 NULL；这条注释原本写成"两处"（把它当成了已实现），会误导后来者
//     以为已经有第二条关闭路径。
//  6. **跨方言**：不用 JSON 函数、不用 DATE_FORMAT/strftime、不用
//     CAST(... AS DECIMAL)。所有派生值（low / unreplaced / progress）都在 Go 侧算。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证 *Repo 实现 T-37 的端口。
var _ biz.SpareStockRepo = (*Repo)(nil)

const (
	// stockLevelScanLimit 是水位列表的硬上限（分页 Normalize 的上限是 200，
	// 这里再兜一层：库位 × 备件的组合会快速变大，一次全表搬进内存没有意义）。
	stockLevelScanLimit = 2000
	// stockMovementScanLimit 是流水列表的硬上限（R-37-10 的查询即使不传
	// page_size 也不该把五年的流水一次吐出来）。
	stockMovementScanLimit = 2000
	// stockReplenishmentLimit 同上。
	stockReplenishmentLimit = 2000
)

// ---------------------------------------------------------------------------
// 库位（R-37-1）
// ---------------------------------------------------------------------------

// CreateLocation 插入一个库位。
//
// enabled 走 createHonoringEnabled：GORM 会把 bool 零值从 INSERT 列表里省略，
// 于是 DDL 的 DEFAULT true 把"建一个停用的库位"静默写成"启用的"
// （write_guards.go 的既有坑，T-36 在备件主数据上踩过同一个）。
func (r *Repo) CreateLocation(ctx context.Context, l *mechops.StockLocation) error {
	if l == nil {
		return fmt.Errorf("%w: nil stock location", errs.ErrInvalid)
	}
	enabled := l.Enabled
	if err := r.createHonoringEnabled(ctx, l, enabled); err != nil {
		return err
	}
	// Create 会用 RETURNING 回读带默认值的列，l.Enabled 可能已被改写成 true。
	// 调用方拿这个结构体渲染 201 与写审计，所以出参必须回写成调用方要的值。
	l.Enabled = enabled
	return nil
}

// UpdateLocation 改库位的白名单列。
//
// 白名单不含任何库存数字（库位表里也没有）：数量只存在于分地点明细，
// 库位行改不了它 —— 这是"分地点明细是唯一库存事实源"的结构性保证。
//
// site_id 用指针写进 map：nil 落成 NULL，这正是"解除点位绑定"的表达。
func (r *Repo) UpdateLocation(ctx context.Context, l *mechops.StockLocation) error {
	if l == nil || l.ID == 0 {
		return fmt.Errorf("%w: stock location id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.StockLocation{}).
		Where("id = ? AND delete_marker = 0", l.ID).
		Updates(map[string]any{
			"location_code": l.LocationCode,
			"location_type": l.LocationType,
			"section_code":  l.SectionCode,
			"name":          l.Name,
			"site_id":       l.SiteID,
			"enabled":       l.Enabled,
			"updated_at":    time.Now(),
		})
	if res.Error != nil {
		return uniqueViolation(res.Error)
	}
	if res.RowsAffected == 0 {
		// 0 行也可能是"每一列都与库里相同"（MySQL 默认只报真正改变的行），
		// 所以回查一次再判 404（同 spare_master.go 的 UpdatePart）。
		var n int64
		if err := r.ctx(ctx).Model(&mechops.StockLocation{}).
			Where("id = ? AND delete_marker = 0", l.ID).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: stock location", errs.ErrNotFound)
		}
	}
	return nil
}

// ListLocations 是 GET /stock-locations 的分页读。
//
// 排序 (section_code, location_type, location_code)：库位树按中心分组、
// 组内按层级（集团库 → 中心库 → 站级柜 → 车载）再按编码，正好是页面要的
// 阅读顺序；`location_type` 是字符串，字母序与业务层级序恰好一致
// （center < group < station < vehicle 并不是层级序，所以排序键里**不用**它，
// 由前端按 AllLocationTypes() 的顺序渲染分组，服务端只保证稳定顺序）。
func (r *Repo) ListLocations(ctx context.Context, q biz.LocationQuery) ([]*mechops.StockLocation, int64, error) {
	base := func() *gorm.DB {
		db := r.ctx(ctx).Model(&mechops.StockLocation{}).Where("delete_marker = 0")
		if q.SectionCode != "" {
			db = db.Where("section_code = ?", q.SectionCode)
		}
		if q.Type != "" {
			db = db.Where("location_type = ?", q.Type)
		}
		if q.Enabled != nil {
			db = db.Where("enabled = ?", *q.Enabled)
		}
		// T-51 P1-1/P1-2：中心维度直接落在库位自己的 dom 列上。`dom=''` 的
		// 未归属行对**任何人**不可见（含超管，D-6）—— 见 dom_scope.go。
		db = applyDomColumn(db, "dom", q.Doms)
		return db
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	out := make([]*mechops.StockLocation, 0, q.Page.PageSize)
	if err := base().
		Order("section_code ASC, id ASC").
		Limit(q.Page.PageSize).Offset(q.Page.Offset()).
		Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ActiveStationAtSite 数同一点位上还有几个在用的站级柜（excludeID 排除自己）。
//
// 为什么只有 biz 校验、没有唯一索引：site_id 上没有唯一索引，而给既有表加
// 唯一索引在滚动发布下有失败风险（存量可能已经重复）。并发窗口的后果是
// "两个柜子都显示绑在同一个点位"这一层歧义，不是错账 —— 登记为设计 R-3。
func (r *Repo) ActiveStationAtSite(ctx context.Context, siteID, excludeID uint64) (int, error) {
	if siteID == 0 {
		return 0, nil
	}
	var n int64
	q := r.ctx(ctx).Model(&mechops.StockLocation{}).
		Where("delete_marker = 0 AND enabled = ? AND location_type = ? AND site_id = ?",
			true, mechops.LocationTypeStation, siteID)
	if excludeID != 0 {
		q = q.Where("id <> ?", excludeID)
	}
	if err := q.Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

// UpstreamLocation 按 R-37-2 的边表取一个上级库位：
//
//	station / vehicle → center（同中心）
//	center            → group（集团库是全域的，不受 section 约束）
//	group             → 没有上级 → errs.ErrNotFound
//
// 多个候选按 id ASC 取第一个。为什么"取第一个"可以接受：本期部署里每个中心
// 只有一个中心库、集团只有一个集团库；真出现多个时响应里的 from_location_id
// 把它显性化了，用户看得见"货从哪来"，而按 id 取第一个保证两次请求给出同一个
// 答案（不按随机/按名字，那会让同一张单的上级在两次刷新之间跳动）。
func (r *Repo) UpstreamLocation(ctx context.Context, sectionCode, parentType string) (*mechops.StockLocation, error) {
	if parentType == "" {
		// 集团库没有上级：补货到顶了，这不是缺陷。
		return nil, fmt.Errorf("%w: no upstream location type", errs.ErrNotFound)
	}
	db := r.ctx(ctx).Model(&mechops.StockLocation{}).
		Where("delete_marker = 0 AND enabled = ? AND location_type = ?", true, parentType)
	if parentType != mechops.LocationTypeGroup && sectionCode != "" {
		db = db.Where("section_code = ?", sectionCode)
	}
	var out mechops.StockLocation
	if err := db.Order("id ASC").First(&out).Error; err != nil {
		return nil, notFoundOr(err, "upstream stock location")
	}
	return &out, nil
}

// ---------------------------------------------------------------------------
// 分地点水位（R-37-3）
// ---------------------------------------------------------------------------

// CreateLevel 建一条分地点水位。
//
// (part_id, location_id) 唯一由 uk_ssl 兜底（末列 delete_marker）→ 409。
// 不用"先查再建"：并发下两个请求会同时通过检查，而错误信息会说"已存在"，
// 前端却拿不到是哪一条。
func (r *Repo) CreateLevel(ctx context.Context, l *mechops.SpareStockLevel) error {
	if l == nil {
		return fmt.Errorf("%w: nil stock level", errs.ErrInvalid)
	}
	if err := r.ctx(ctx).Create(l).Error; err != nil {
		return uniqueViolation(err)
	}
	return nil
}

// UpdateLevel 只改 min_qty / max_qty / reorder_point / kanban_state。
//
// **不改 qty**：数量只有三条路径能变（领用扣减 / 补货出入 / 盘点提交），
// 一条 PATCH 顺手改数量等于绕过全部三条路径的审计与流水。
func (r *Repo) UpdateLevel(ctx context.Context, l *mechops.SpareStockLevel) error {
	if l == nil || l.ID == 0 {
		return fmt.Errorf("%w: stock level id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.SpareStockLevel{}).
		Where("id = ? AND delete_marker = 0", l.ID).
		Updates(map[string]any{
			"min_qty":       l.MinQty,
			"max_qty":       l.MaxQty,
			"reorder_point": l.ReorderPoint,
			"kanban_state":  l.KanbanState,
			"updated_at":    time.Now(),
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		var n int64
		if err := r.ctx(ctx).Model(&mechops.SpareStockLevel{}).
			Where("id = ? AND delete_marker = 0", l.ID).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: stock level", errs.ErrNotFound)
		}
	}
	return nil
}

// GetLevel 点查一条水位。
func (r *Repo) GetLevel(ctx context.Context, id uint64) (*mechops.SpareStockLevel, error) {
	var out mechops.SpareStockLevel
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "stock level")
	}
	return &out, nil
}

// SetKanban 只改看板三态。
//
// 单独一个方法而不是复用 UpdateLevel：扫码空箱要"只把看板置 empty、绝不动
// min/max"，而复用 UpdateLevel 意味着调用方必须先读出行再整行写回 —— 那次
// 读-改-写会把并发的水位修改覆盖掉（而这就是"我刚设的上限怎么没了"）。
func (r *Repo) SetKanban(ctx context.Context, id uint64, state string) error {
	res := r.ctx(ctx).Model(&mechops.SpareStockLevel{}).
		Where("id = ? AND delete_marker = 0", id).
		Updates(map[string]any{"kanban_state": state, "updated_at": time.Now()})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		var n int64
		if err := r.ctx(ctx).Model(&mechops.SpareStockLevel{}).
			Where("id = ? AND delete_marker = 0", id).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: stock level", errs.ErrNotFound)
		}
	}
	return nil
}

// levelRow 是水位的读投影扫描目标（Low 在 Go 侧派生，见 biz.LevelRow.Low）。
type levelRow struct {
	ID            uint64    `gorm:"column:id"`
	PartID        uint64    `gorm:"column:part_id"`
	PartCode      string    `gorm:"column:part_code"`
	PartName      string    `gorm:"column:part_name"`
	Unit          string    `gorm:"column:unit"`
	PartEnabled   bool      `gorm:"column:part_enabled"`
	Discontinued  bool      `gorm:"column:part_discontinued"`
	PartDeleted   bool      `gorm:"column:part_deleted"`
	LocationID    uint64    `gorm:"column:location_id"`
	LocationCode  string    `gorm:"column:location_code"`
	LocationType  string    `gorm:"column:location_type"`
	SectionCode   string    `gorm:"column:section_code"`
	LocationAlive bool      `gorm:"column:location_enabled"`
	Qty           int       `gorm:"column:qty"`
	MinQty        int       `gorm:"column:min_qty"`
	MaxQty        int       `gorm:"column:max_qty"`
	ReorderPoint  int       `gorm:"column:reorder_point"`
	KanbanState   string    `gorm:"column:kanban_state"`
	UpdatedAt     time.Time `gorm:"column:updated_at"`
}

// ListLevels 是 GET /stock-levels 的分页读（分地点明细 = 唯一库存事实源）。
//
// 备件主数据与库位都**不做** delete_marker 过滤（LEFT JOIN + COALESCE）：
// 一条水位行即使对应的备件/库位已下线，它携带的**数量**仍然是真实存在的实物
// 账 —— 把它从列表里藏起来会让"库里还有 5 个，系统说没有这一行"变成不可解释
// 的账实差异。已下线这一事实由 part_enabled / discontinued / location_enabled
// 三个标志如实带出去（前端画灰/红标签）。
func (r *Repo) ListLevels(ctx context.Context, q biz.LevelQuery) ([]biz.LevelRow, int64, error) {
	base := func() *gorm.DB {
		db := r.ctx(ctx).
			Table("mechops_spare_stock_levels AS l").
			Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = l.part_id").
			Joins("LEFT JOIN mechops_stock_locations AS s ON s.id = l.location_id").
			Where("l.delete_marker = 0")
		if q.PartID > 0 {
			db = db.Where("l.part_id = ?", q.PartID)
		}
		if q.LocationID > 0 {
			db = db.Where("l.location_id = ?", q.LocationID)
		}
		if q.SectionCode != "" {
			db = db.Where("s.section_code = ?", q.SectionCode)
		}
		if q.BelowMin != nil {
			// min_qty = 0 表示"没设下限"，不是"下限是 0 所以永远不低"。
			if *q.BelowMin {
				db = db.Where("l.min_qty > 0 AND l.qty < l.min_qty")
			} else {
				db = db.Where("(l.min_qty <= 0 OR l.qty >= l.min_qty)")
			}
		}
		// T-51 P1-2：水位行经 location_id 派生中心（见 dom_scope.go）。
		db = applyDomSubquery(db, "l.location_id", q.Doms)
		return db
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	limit := q.Page.PageSize
	if limit <= 0 || limit > stockLevelScanLimit {
		limit = stockLevelScanLimit
	}
	rows := make([]levelRow, 0, limit)
	if err := base().
		Select("l.id AS id, l.part_id AS part_id, COALESCE(p.part_code, '') AS part_code, " +
			"COALESCE(p.name, '') AS part_name, COALESCE(p.unit, '') AS unit, " +
			// enabled / discontinued / deleted 三个标志都 **fail-closed**
			// （COALESCE 到 0 / 由 p.id IS NULL 判死）：主数据被物理删除时，
			// LEFT JOIN 不上、所有列都是 NULL，而"NULL 兜底成 1"等于把一件不存在
			// 的备件投影成"启用在用" —— 与 406fdccd 把绑定/替代投影改成
			// fail-closed 是同一条口径（D-5）。水位行本身**仍然返回**：它携带的
			// 数量是真实存在的实物账，藏起来只会造出不可解释的账实差异。
			"COALESCE(p.enabled, 0) AS part_enabled, " +
			"(p.discontinued_at IS NOT NULL) AS part_discontinued, " +
			"(p.id IS NULL OR COALESCE(p.delete_marker, 0) <> 0) AS part_deleted, " +
			"l.location_id AS location_id, COALESCE(s.location_code, '') AS location_code, " +
			"COALESCE(s.location_type, '') AS location_type, " +
			"COALESCE(s.section_code, '') AS section_code, " +
			"COALESCE(s.enabled, 1) AS location_enabled, " +
			"l.qty AS qty, l.min_qty AS min_qty, l.max_qty AS max_qty, " +
			"l.reorder_point AS reorder_point, l.kanban_state AS kanban_state, " +
			"l.updated_at AS updated_at").
		Order("l.id ASC").
		Limit(limit).Offset(q.Page.Offset()).
		Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]biz.LevelRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, biz.LevelRow{
			ID: row.ID, PartID: row.PartID, PartCode: row.PartCode,
			PartName: row.PartName, Unit: row.Unit,
			PartEnabled: row.PartEnabled, Discontinued: row.Discontinued,
			PartDeleted: row.PartDeleted,
			LocationID:  row.LocationID, LocationCode: row.LocationCode,
			LocationType: row.LocationType, SectionCode: row.SectionCode,
			LocationAlive: row.LocationAlive,
			Qty:           row.Qty, MinQty: row.MinQty, MaxQty: row.MaxQty,
			ReorderPoint: row.ReorderPoint, KanbanState: row.KanbanState,
			UpdatedAt: row.UpdatedAt,
		})
	}
	return out, total, nil
}

// ---------------------------------------------------------------------------
// 领用（R-37-4 / R-37-5 / R-37-6）
// ---------------------------------------------------------------------------

// LoadIssueContext 一次取回一批备件与库位。
//
// 不按行点查：≤20 行 × 2 次往返是 40 次 RTT，而领用的验收是"3 秒内知道扣成功
// 了没有"。空入参直接返回空 map（`IN ()` 在两种方言里都是语法错）。
func (r *Repo) LoadIssueContext(ctx context.Context, partIDs, locationIDs []uint64) (*biz.IssueContext, error) {
	out := &biz.IssueContext{
		Parts:     make(map[uint64]*mechops.SparePart, len(partIDs)),
		Locations: make(map[uint64]*mechops.StockLocation, len(locationIDs)),
	}
	if len(partIDs) > 0 {
		parts := make([]*mechops.SparePart, 0, len(partIDs))
		if err := r.ctx(ctx).Where("delete_marker = 0 AND id IN ?", partIDs).Find(&parts).Error; err != nil {
			return nil, err
		}
		for _, p := range parts {
			out.Parts[p.ID] = p
		}
	}
	if len(locationIDs) > 0 {
		locs := make([]*mechops.StockLocation, 0, len(locationIDs))
		if err := r.ctx(ctx).Where("delete_marker = 0 AND id IN ?", locationIDs).Find(&locs).Error; err != nil {
			return nil, err
		}
		for _, l := range locs {
			out.Locations[l.ID] = l
		}
	}
	return out, nil
}

// levelQty 读某件在某库位当前的数量（缺行 = 0，不是错误）。
//
// 缺行 = 该库位从来没有进过这件货，数量就是 0 —— 把它当 404 会让"这个柜子
// 没配这件备件"变成一次服务端错误，而它其实是一条正常的业务答复。
func levelQty(db *gorm.DB, partID, locationID uint64) (int, error) {
	var row struct {
		Qty int `gorm:"column:qty"`
	}
	err := db.Table("mechops_spare_stock_levels").
		Select("qty AS qty").
		Where("part_id = ? AND location_id = ? AND delete_marker = 0", partID, locationID).
		Scan(&row).Error
	if err != nil {
		return 0, err
	}
	return row.Qty, nil
}

// IssueParts 是领用扣减的**唯一事务复合方法**（设计 §5.1 的五维回滚）。
//
// 一个事务里按请求序逐行做五件事：
//
//	① 条件扣减（`qty >= ?` 作闸门，RowsAffected==0 立即失败）
//	② 写 stock_movements（delta 为负，qty_after 是扣后的真实值）
//	③ 写 work_order_events（part_issued，payload 形状**不变**）
//	④ 回填 movements.work_order_event_id（Q-9「未扣减」标注的承重点）
//	⑤ 同步 spare_parts.stock（逐件累加，**不加闸门**，理由见下）
//
// 为什么 ⑤ 不加 `WHERE stock >= ?`：明细是唯一事实源（PRD 铁律 1）。给汇总列
// 加第二个闸门会让"明细够但汇总漂移"变成一个新失败点，而 R-37-5 规定失败
// 原因只有一个（某库位不够）。差额由 R-37-11 重算 + stock_mismatch 观测。
//
// 为什么失败时要把**后面几行也一起报出来**：判定已经由条件 UPDATE 做出了
// （整单必失败），此时再把剩余行逐条读一遍当前数量是纯读操作，不与"禁止先
// SELECT 再判断"冲突 —— 它只是让用户一次看到所有缺口，而不是改一行提交一次
// 看下一行。读到的值是本事务开始时的数量（把本事务已扣的加回去），所以
// "还剩几个"是提交前那一刻的真值。
func (r *Repo) IssueParts(ctx context.Context, w biz.IssueWrite) (*biz.IssueResult, error) {
	if len(w.Lines) == 0 {
		return nil, fmt.Errorf("%w: at least one issue line is required", errs.ErrInvalid)
	}
	now := time.Now()
	out := &biz.IssueResult{
		Events: make([]*mechops.WorkOrderEvent, 0, len(w.Lines)),
		Lines:  make([]biz.IssueLineResult, 0, len(w.Lines)),
	}
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		// 事务内的累积状态必须每轮重置：GORM 的 Transaction 在重试/重入时
		// 会再次执行这个闭包，残留的 events 会让响应里出现两倍的条目。
		out.Events = out.Events[:0]
		out.Lines = out.Lines[:0]
		partDelta := make(map[uint64]int, len(w.Lines))

		for idx, line := range w.Lines {
			upd := tx.Model(&mechops.SpareStockLevel{}).
				Where("part_id = ? AND location_id = ? AND delete_marker = 0 AND qty >= ?",
					line.PartID, line.LocationID, line.Qty).
				Updates(map[string]any{
					"qty":        gorm.Expr("qty - ?", line.Qty),
					"updated_at": now,
				})
			if upd.Error != nil {
				return upd.Error
			}
			if upd.RowsAffected == 0 {
				return r.shortageOn(tx, w.Lines, idx)
			}
			qtyAfter, err := levelQty(tx, line.PartID, line.LocationID)
			if err != nil {
				return err
			}
			mv := &mechops.StockMovement{
				PartID: line.PartID, LocationID: line.LocationID,
				DeltaQty: -line.Qty, QtyAfter: qtyAfter,
				MovementType: mechops.MovementTypeIssue,
				SourceType:   mechops.MovementSourceWorkOrder,
				SourceID:     w.OrderID, SourceNo: w.OrderNo,
				ReplaceBackDueAt: line.ReplaceBackDueAt,
				ActorName:        w.ActorName,
				CreatedAt:        now,
			}
			if line.SubstituteForPartID != 0 {
				sub := line.SubstituteForPartID
				mv.SubstituteForPartID = &sub
			}
			if w.ActorID != 0 {
				actor := w.ActorID
				mv.ActorID = &actor
			}
			if err := tx.Create(mv).Error; err != nil {
				return err
			}
			// payload 形状**一个字节都不改**：{spare_part_id, qty, location_id}。
			// T-55 的月度聚合在解析它，多行领用靠"每行一条事件"保住口径，
			// 而不是靠往 payload 里塞数组。
			payload := issueEventPayload(line.PartID, line.Qty, line.LocationID)
			ev := &mechops.WorkOrderEvent{
				OrderID:     w.OrderID,
				EventType:   mechops.WOEventPartIssued,
				FromStatus:  w.OrderStatus,
				ToStatus:    w.OrderStatus, // 领用不是状态流转
				ActorName:   w.ActorName,
				Source:      mechops.EventSourceAPI,
				PayloadJSON: payload,
				Note:        issueEventNote(w.Note, line.Note, line.ConfirmAdapted, w.ActorName),
				CreatedAt:   now,
			}
			if w.ActorID != 0 {
				actor := w.ActorID
				ev.ActorID = &actor
			}
			if err := tx.Create(ev).Error; err != nil {
				return err
			}
			// Q-9：把事件 id 钉在流水行上。这一步是 UPDATE 而不是再插一行 ——
			// 流水行必须在事件之前存在（它要带上 qty_after），而"同一笔事实的
			// 两个键"不该各占一行。
			if err := tx.Model(&mechops.StockMovement{}).
				Where("id = ?", mv.ID).
				Update("work_order_event_id", ev.ID).Error; err != nil {
				return err
			}
			out.Events = append(out.Events, ev)
			out.Lines = append(out.Lines, biz.IssueLineResult{
				LineNo: line.LineNo, PartID: line.PartID, LocationID: line.LocationID,
				Qty: line.Qty, QtyAfter: qtyAfter, MovementID: mv.ID, EventID: ev.ID,
				// 回显"这一行的改造替代是经确认的"（R-36-5 的留痕要求）：
				// 审计与响应都要能答"这次领用里哪一行需要改造、有没有人点头"。
				ConfirmAdapted: line.ConfirmAdapted,
			})
			partDelta[line.PartID] += line.Qty
		}

		// 汇总列逐件递减。排序只为让同一批数据在两次运行里写同样的语句
		// （排查时 SQL 日志可以直接 diff）。
		partIDs := make([]uint64, 0, len(partDelta))
		for id := range partDelta {
			partIDs = append(partIDs, id)
		}
		sort.Slice(partIDs, func(i, j int) bool { return partIDs[i] < partIDs[j] })
		for _, id := range partIDs {
			if err := tx.Model(&mechops.SparePart{}).
				Where("id = ? AND delete_marker = 0", id).
				Updates(map[string]any{
					"stock":      gorm.Expr("stock - ?", partDelta[id]),
					"updated_at": now,
				}).Error; err != nil {
				return err
			}
		}
		// R-37-6 的"差额为 0"在同一事务里算：此刻 stock 刚被减、明细也是刚减完的
		// 同一份快照。放到事务外回查会让"账真的漂了"与"刚好赶上别人领用"
		// 变成同一个数字。
		mismatch := make(map[uint64]int, len(partIDs))
		for _, id := range partIDs {
			var row struct {
				Stock int `gorm:"column:stock"`
				Total int `gorm:"column:total"`
			}
			if err := tx.Table("mechops_spare_parts AS p").
				Select("p.stock AS stock, (SELECT COALESCE(SUM(l.qty), 0) FROM mechops_spare_stock_levels AS l "+
					"WHERE l.part_id = p.id AND l.delete_marker = 0) AS total").
				Where("p.id = ?", id).
				Scan(&row).Error; err != nil {
				return err
			}
			mismatch[id] = row.Stock - row.Total
		}
		out.StockMismatch = mismatch
		return nil
	})
	if err != nil {
		// 失败时清空成功行：调用方拿到的结果必须表达"整单没生效"，
		// 而不是"前两行成功了"（R-37-5 不允许出现"部分成功"这种状态）。
		out.Events = out.Events[:0]
		out.Lines = out.Lines[:0]
		return nil, err
	}
	return out, nil
}

// shortageOn 在"第 idx 行扣不动"时拼出整单的短缺明细。
//
// **`QtyAvailable` 的唯一定义：此刻该库位还剩多少**（本次请求里排在前面、
// 已经扣成功的行已经扣掉了）。这正是设计 §5.1 的 `SELECT qty → 填 details`。
//
// ⚠️ 这里**不能**把"本事务已扣的量加回去"（把 available 变成"提交前的真值"）：
// 判定行自己也在这段循环里，加回之后它的 available 会被抬到 `>= line.Qty`，
// 于是那条**真正扣不动的行**被自己的判定条件跳过 —— 409 的 details 变成空数组，
// 用户既看不到是哪一行、也看不到差几个（R-37-5 的验收原文要求的正是这三个数）。
// 同一「件 + 柜」在一次请求里出现两行时会 100% 复现（QA 的 D-1）。
//
// 不特殊处理 `i == idx` 也不需要：条件 UPDATE 的 `qty >= ?` 匹配 0 行，等价于
// `cur < line.Qty`，所以判定行**在数值上必然**落进下面的 append 分支。让它靠
// 数值而不是靠一个 `if i == idx` 的分支成立 —— 少一个分支就少一处能写反的地方。
//
// 后面几行（`i > idx`）沿用同一口径：此刻够的行不列进明细（列出来会让用户以为
// 它也要改），不够的如实列出。整个 payload 只有一个单位，前端可以直接念
// 「要 N 个、只剩 M 个」。
func (r *Repo) shortageOn(tx *gorm.DB, lines []biz.IssueLine, idx int) error {
	out := &biz.ShortageError{Title: "领用失败：库存不足，整单未生效"}
	for i := idx; i < len(lines); i++ {
		line := lines[i]
		available, err := levelQty(tx, line.PartID, line.LocationID)
		if err != nil {
			return err
		}
		if available >= line.Qty {
			continue
		}
		out.Lines = append(out.Lines, biz.ShortageLine{
			LineNo: line.LineNo, SparePartID: line.PartID, PartCode: line.PartCode,
			LocationID: line.LocationID, LocationCode: line.LocationCode,
			QtyRequested: line.Qty, QtyAvailable: available,
			QtyShortage: line.Qty - available,
		})
	}
	return out
}

// issueEventPayload 拼 part_issued 的 payload（形状固定，见 model 的说明）。
func issueEventPayload(partID uint64, qty int, locationID uint64) string {
	if locationID == 0 {
		return fmt.Sprintf(`{"spare_part_id":%d,"qty":%d}`, partID, qty)
	}
	return fmt.Sprintf(`{"spare_part_id":%d,"qty":%d,"location_id":%d}`, partID, qty, locationID)
}

// issueEventNote 合并"整单备注"与"本行备注"。
//
// 两处都保留：整单备注解释"为什么这次领用"（换整套电源），行备注解释"这一行
// 为什么是替代件"（原型号无货）。丢任何一处，事后都要靠猜。
func issueEventNote(orderNote, lineNote string, confirmAdapted bool, actorName string) string {
	orderNote = strings.TrimSpace(orderNote)
	lineNote = strings.TrimSpace(lineNote)
	var merged string
	switch {
	case orderNote == "" && lineNote == "":
		merged = ""
	case orderNote == "":
		merged = lineNote
	case lineNote == "":
		merged = orderNote
	case orderNote == lineNote:
		merged = orderNote
	default:
		merged = orderNote + " / " + lineNote
	}
	if !confirmAdapted {
		return merged
	}
	// 「需改造」替代件的确认（R-36-5「工单内须留改造记录」）落在事件 Note 上，
	// 不新增列：事件链本来就是"这次维修发生了什么"的唯一时间线，而"谁在什么
	// 时候点了头"正是这条时间线上的一件事。落一列 `confirmed_by` 会造出第二份
	// 事实，两份迟早在某次改签里对不上。
	//
	// 为什么不进 payload：payload 的形状是**对外契约**（T-55 的聚合器在解析
	// `{spare_part_id, qty, location_id}`），往里加字段会让下游要么忽略、要么
	// 在下次解析时炸。Note 是自由文本，正是"这件事的补充说明"该待的地方。
	who := strings.TrimSpace(actorName)
	if who == "" {
		// 宁可少一个人名，也不要丢"确认过"这个事实。
		who = "当班负责人"
	}
	suffix := "（「需改造」替代件经 " + who + " 确认）"
	if merged == "" {
		return suffix
	}
	return merged + " " + suffix
}

// ---------------------------------------------------------------------------
// 补货（R-37-7 / R-37-8）
// ---------------------------------------------------------------------------

// OpenReplenishment 是扫码空箱：已有未完成需求时返回既有那一条（幂等），
// 否则建一条并把看板置 empty。
//
// 三段逻辑的顺序与理由：
//
//	① 先回查 open 单 —— 常见路径（重复扫码）因此只有一次查询；
//	② 再插新单，`uk_repl_open` 兜并发：两个扫码同时进来只有一条能落库，
//	   落库失败的那个**回查既有行**并返回它（用户看到的是同一张单，不是 409）；
//	③ 最后置 kanban_state = empty。它在新单建成之后写：反过来的话，插入失败时
//	   看板已经被改成空，而没有任何补货单去接。
func (r *Repo) OpenReplenishment(ctx context.Context, w biz.OpenReplenishmentWrite) (*biz.ReplenishmentRow, bool, error) {
	if w.PartID == 0 || w.ToLocationID == 0 || w.FromLocationID == 0 {
		return nil, false, fmt.Errorf("%w: part and both locations are required", errs.ErrInvalid)
	}
	now := time.Now()
	var out *biz.ReplenishmentRow
	var existing bool
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		cur, err := findOpenReplenishment(tx, w.PartID, w.ToLocationID)
		if err != nil {
			return err
		}
		if cur != nil {
			existing = true
			if err := setKanbanState(tx, w.LevelID, mechops.KanbanStateEmpty, now); err != nil {
				return err
			}
			out, err = r.loadReplenishment(tx, cur.ID)
			return err
		}
		openKey := mechops.ReplenishmentOpenKey
		row := &mechops.Replenishment{
			ReplCode:       w.ReplCode,
			PartID:         w.PartID,
			FromLocationID: w.FromLocationID,
			ToLocationID:   w.ToLocationID,
			RequestedQty:   w.RequestedQty,
			State:          mechops.ReplenishmentStateOpen,
			Source:         w.Source,
			OpenKey:        &openKey,
			Note:           w.Note,
			CreatedBy:      w.CreatedBy,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := tx.Create(row).Error; err != nil {
			// 并发：另一个请求刚刚建了同一 (件, 柜) 的 open 单。回查并返回它 ——
			// 这是 R-37-7 的幂等语义（"重复扫码返回既有需求"），不是 409。
			if again, ferr := findOpenReplenishment(tx, w.PartID, w.ToLocationID); ferr == nil && again != nil {
				existing = true
				out, err = r.loadReplenishment(tx, again.ID)
				return err
			}
			return uniqueViolation(err)
		}
		if err := setKanbanState(tx, w.LevelID, mechops.KanbanStateEmpty, now); err != nil {
			return err
		}
		out, err = r.loadReplenishment(tx, row.ID)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return out, existing, nil
}

// findOpenReplenishment 找同件同柜的未完成需求（没有返回 nil）。
func findOpenReplenishment(tx *gorm.DB, partID, toLocationID uint64) (*mechops.Replenishment, error) {
	var out mechops.Replenishment
	err := tx.Where("part_id = ? AND to_location_id = ? AND state = ? AND delete_marker = 0",
		partID, toLocationID, mechops.ReplenishmentStateOpen).First(&out).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

// setKanbanState 只在 levelID 非零时写看板（扫码路径一定有，人工调拨没有）。
func setKanbanState(tx *gorm.DB, levelID uint64, state string, now time.Time) error {
	if levelID == 0 {
		return nil
	}
	return tx.Model(&mechops.SpareStockLevel{}).
		Where("id = ? AND delete_marker = 0", levelID).
		Updates(map[string]any{"kanban_state": state, "updated_at": now}).Error
}

// CreateTransfer 是人工调拨/入库登记：一次成交（state=fulfilled），出去与进来
// 在同一个事务里。
//
// 顺序：**先建单、再搬货**。反过来的话，搬完货插入补货单失败会留下两笔找不到
// 来源单据的流水（而流水是 append-only，删不掉）。
//
// 为什么不动 spare_parts.stock：这是一次搬运，同一个备件的总量不变。
// "净额为 0 就不写"比"先减后加"更省一条语句，也不会在汇总列上留下抖动痕迹。
func (r *Repo) CreateTransfer(ctx context.Context, w biz.TransferWrite) (*biz.ReplenishmentRow, error) {
	if w.PartID == 0 || w.FromLocationID == 0 || w.ToLocationID == 0 {
		return nil, fmt.Errorf("%w: part and both locations are required", errs.ErrInvalid)
	}
	if w.Qty <= 0 {
		return nil, fmt.Errorf("%w: qty must be greater than 0", errs.ErrInvalid)
	}
	if w.FromLocationID == w.ToLocationID {
		return nil, fmt.Errorf("%w: 来源库位与去向库位不能相同（数量不会变化，只会产生两条无意义的流水）", errs.ErrInvalid)
	}
	now := time.Now()
	var out *biz.ReplenishmentRow
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		row := &mechops.Replenishment{
			ReplCode:       w.ReplCode,
			PartID:         w.PartID,
			FromLocationID: w.FromLocationID,
			ToLocationID:   w.ToLocationID,
			RequestedQty:   w.Qty,
			ReceivedQty:    w.Qty,
			State:          mechops.ReplenishmentStateFulfilled,
			Source:         mechops.ReplenishmentSourceManual,
			// 一次成交 = 建单即完成，所以 open_key **从不置 "open"**（保持 NULL）。
			OpenKey:     nil,
			Note:        w.Note,
			CreatedBy:   w.CreatedBy,
			FulfilledAt: &now,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := tx.Create(row).Error; err != nil {
			return uniqueViolation(err)
		}
		if err := moveStock(tx, moveArgs{
			PartID: w.PartID, FromID: w.FromLocationID, ToID: w.ToLocationID, Qty: w.Qty,
			SourceType: mechops.MovementSourceReplenishment,
			SourceID:   row.ID, SourceNo: row.ReplCode,
			ActorName: w.ActorName, Now: now,
		}); err != nil {
			return err
		}
		var err error
		out, err = r.loadReplenishment(tx, row.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReceiveReplenishment 登记一次到货。
//
// 并发安全靠**条件 UPDATE（CAS）**而不是 SELECT ... FOR UPDATE：
// SQLite 不支持 FOR UPDATE（直接语法错），而 GORM 的 clause.Locking 会把它
// 原样发出去。`WHERE state='open' AND received_qty = <读到的值>` 给出同样的
// 效果：两个请求同时到货时只有一个能改到行，另一个拿到 0 行 → 409 让它重试。
func (r *Repo) ReceiveReplenishment(ctx context.Context, w biz.ReceiveWrite) (*biz.ReplenishmentRow, error) {
	if w.ReplenishmentID == 0 {
		return nil, fmt.Errorf("%w: replenishment id is required", errs.ErrInvalid)
	}
	if w.Qty <= 0 {
		return nil, fmt.Errorf("%w: qty must be greater than 0", errs.ErrInvalid)
	}
	now := time.Now()
	var out *biz.ReplenishmentRow
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var cur mechops.Replenishment
		if err := tx.Where("id = ? AND delete_marker = 0", w.ReplenishmentID).First(&cur).Error; err != nil {
			return notFoundOr(err, "replenishment")
		}
		if cur.State != mechops.ReplenishmentStateOpen {
			return fmt.Errorf("%w: 补货单 %s 已 %s（只有 open 的单能登记到货）；请先扫码新建一条需求，或改用人工调拨登记",
				biz.ErrReplenishmentClosed, cur.ReplCode, cur.State)
		}
		received := cur.ReceivedQty + w.Qty
		sets := map[string]any{
			"received_qty": received,
			"updated_at":   now,
		}
		if received >= cur.RequestedQty {
			// ⚠️ open_key 必须同时置 NULL：漏写这一处的后果是该 (件, 柜)
			// **永久**不能再建补货单（唯一索引里旧的 "open" 还在），而症状
			// 是"扫码没反应"。
			sets["state"] = mechops.ReplenishmentStateFulfilled
			sets["open_key"] = nil
			sets["fulfilled_at"] = now
		}
		res := tx.Model(&mechops.Replenishment{}).
			Where("id = ? AND state = ? AND received_qty = ? AND delete_marker = 0",
				cur.ID, mechops.ReplenishmentStateOpen, cur.ReceivedQty).
			Updates(sets)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: 补货单 %s 刚刚被另一个请求改动（并发到货），请刷新后重试",
				errs.ErrConflict, cur.ReplCode)
		}
		if err := moveStock(tx, moveArgs{
			PartID: cur.PartID, FromID: cur.FromLocationID, ToID: cur.ToLocationID, Qty: w.Qty,
			SourceType: mechops.MovementSourceReplenishment,
			SourceID:   cur.ID, SourceNo: cur.ReplCode,
			ActorName: w.ActorName, Now: now,
		}); err != nil {
			return err
		}
		var err error
		out, err = r.loadReplenishment(tx, cur.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// moveArgs 是 moveStock 的入参（一次搬运的两条流水 + 两侧数量）。
type moveArgs struct {
	PartID     uint64
	FromID     uint64
	ToID       uint64
	Qty        int
	SourceType string
	SourceID   uint64
	SourceNo   string
	ActorName  string
	Now        time.Time
}

// moveStock 在事务内完成一次搬运：出库侧条件扣减、入库侧增加、两条流水。
//
// 入库侧的"存在则加、不存在则建"用 UPDATE→0 行再 INSERT 实现（不用 upsert）：
// 两种方言的 upsert 语法不同（MySQL 的 ON DUPLICATE KEY / SQLite 的
// ON CONFLICT），而这里是"数量加一"这种读-改-写在两个分支里天然不同形。
// INSERT 撞 uk_ssl 说明并发下别人刚建了同一行 → 重试一次 UPDATE 即可。
func moveStock(tx *gorm.DB, a moveArgs) error {
	dec := tx.Model(&mechops.SpareStockLevel{}).
		Where("part_id = ? AND location_id = ? AND delete_marker = 0 AND qty >= ?", a.PartID, a.FromID, a.Qty).
		Updates(map[string]any{"qty": gorm.Expr("qty - ?", a.Qty), "updated_at": a.Now})
	if dec.Error != nil {
		return dec.Error
	}
	if dec.RowsAffected == 0 {
		available, err := levelQty(tx, a.PartID, a.FromID)
		if err != nil {
			return err
		}
		return &biz.ShortageError{
			Title: "调拨失败：来源库位库存不足，整单未生效",
			Lines: []biz.ShortageLine{{
				SparePartID: a.PartID, LocationID: a.FromID,
				QtyRequested: a.Qty, QtyAvailable: available,
				QtyShortage: a.Qty - available,
			}},
		}
	}
	fromAfter, err := levelQty(tx, a.PartID, a.FromID)
	if err != nil {
		return err
	}
	inc := tx.Model(&mechops.SpareStockLevel{}).
		Where("part_id = ? AND location_id = ? AND delete_marker = 0", a.PartID, a.ToID).
		Updates(map[string]any{"qty": gorm.Expr("qty + ?", a.Qty), "updated_at": a.Now})
	if inc.Error != nil {
		return inc.Error
	}
	if inc.RowsAffected == 0 {
		row := &mechops.SpareStockLevel{
			PartID: a.PartID, LocationID: a.ToID, Qty: a.Qty,
			// 新建的水位行按 DDL 默认 full：三态是**人报**的状态，库位从没配过
			// 水位时不该替他猜"半箱"（猜错会让看板在第一次盘点前一直显示黄）。
			KanbanState: mechops.KanbanStateFull,
			CreatedAt:   a.Now, UpdatedAt: a.Now,
		}
		if err := tx.Create(row).Error; err != nil {
			// 并发建行：另一位刚插了同一 (件, 柜)，重试一次加法。
			again := tx.Model(&mechops.SpareStockLevel{}).
				Where("part_id = ? AND location_id = ? AND delete_marker = 0", a.PartID, a.ToID).
				Updates(map[string]any{"qty": gorm.Expr("qty + ?", a.Qty), "updated_at": a.Now})
			if again.Error != nil || again.RowsAffected == 0 {
				return uniqueViolation(err)
			}
		}
	}
	toAfter, err := levelQty(tx, a.PartID, a.ToID)
	if err != nil {
		return err
	}
	out := &mechops.StockMovement{
		PartID: a.PartID, LocationID: a.FromID,
		DeltaQty: -a.Qty, QtyAfter: fromAfter,
		MovementType: mechops.MovementTypeReplenishOut,
		SourceType:   a.SourceType, SourceID: a.SourceID, SourceNo: a.SourceNo,
		ActorName: a.ActorName, CreatedAt: a.Now,
	}
	in := &mechops.StockMovement{
		PartID: a.PartID, LocationID: a.ToID,
		DeltaQty: a.Qty, QtyAfter: toAfter,
		MovementType: mechops.MovementTypeReplenishIn,
		SourceType:   a.SourceType, SourceID: a.SourceID, SourceNo: a.SourceNo,
		ActorName: a.ActorName, CreatedAt: a.Now,
	}
	if err := tx.Create(out).Error; err != nil {
		return err
	}
	return tx.Create(in).Error
}

// GetReplenishment 点查一条补货单。
func (r *Repo) GetReplenishment(ctx context.Context, id uint64) (*biz.ReplenishmentRow, error) {
	return r.loadReplenishment(r.ctx(ctx), id)
}

// loadReplenishment 读一条补货单的展示投影（三个展示列来自 JOIN）。
func (r *Repo) loadReplenishment(db *gorm.DB, id uint64) (*biz.ReplenishmentRow, error) {
	rows, _, err := r.scanReplenishments(db, biz.ReplenishmentQuery{Page: biz.Page{Page: 1, PageSize: 1}}, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: replenishment", errs.ErrNotFound)
	}
	return &rows[0], nil
}

// ListReplenishments 是 GET /replenishments 的分页读。
//
// ExcludeRetiredParts 由 biz 在"只看 open"时置位（D-3）：补货**建议**里不能
// 出现停用 / 停产的件 —— 那两类的语义正是"不再是有效主数据 / 不再采购"，
// 让它们出现在"该补什么"里等于让运维去补一件不再用的东西。反过来，**历史
// 单据必须照常可见**（停用/停产仍可领用存量，历史补货当然也要能查），所以
// 它不是无条件过滤。
func (r *Repo) ListReplenishments(ctx context.Context, q biz.ReplenishmentQuery) ([]biz.ReplenishmentRow, int64, error) {
	rows, total, err := r.scanReplenishments(r.ctx(ctx), q, 0)
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// scanReplenishments 是列表与点查共用的投影（id > 0 时只看那一条）。
func (r *Repo) scanReplenishments(db *gorm.DB, q biz.ReplenishmentQuery, id uint64) ([]biz.ReplenishmentRow, int64, error) {
	base := func() *gorm.DB {
		d := db.Table("mechops_replenishments AS r").
			Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = r.part_id").
			Joins("LEFT JOIN mechops_stock_locations AS f ON f.id = r.from_location_id").
			Joins("LEFT JOIN mechops_stock_locations AS t ON t.id = r.to_location_id").
			Where("r.delete_marker = 0")
		if id > 0 {
			d = d.Where("r.id = ?", id)
		}
		if q.State != "" {
			d = d.Where("r.state = ?", q.State)
		}
		if q.PartID > 0 {
			d = d.Where("r.part_id = ?", q.PartID)
		}
		if q.ToLocationID > 0 {
			d = d.Where("r.to_location_id = ?", q.ToLocationID)
		}
		if q.ExcludeRetiredParts {
			// COALESCE：LEFT JOIN 不上（主数据被物理删除）时按"停用"处理 ——
			// 指向一件查不到的备件的补货建议同样不该出现在待办里。
			d = d.Where("COALESCE(p.enabled, 0) = ? AND p.discontinued_at IS NULL", true)
		}
		// T-51 P1-2：中心从**去向库位**派生（补货单属于"货要去那个柜子"的
		// 中心；来源可能是全域的集团库）。
		//
		// 列表与点查共用这一个函数，所以这里同时是 GET /replenishments 的
		// 列表过滤与 biz.GetReplenishment 的派生口径 —— 两处不会分叉。
		d = applyDomSubquery(d, "r.to_location_id", q.Doms)
		return d
	}
	var total int64
	if id == 0 {
		if err := base().Count(&total).Error; err != nil {
			return nil, 0, err
		}
	}
	limit := q.Page.PageSize
	if limit <= 0 || limit > stockReplenishmentLimit {
		limit = stockReplenishmentLimit
	}
	type row struct {
		ID               uint64     `gorm:"column:id"`
		ReplCode         string     `gorm:"column:repl_code"`
		PartID           uint64     `gorm:"column:part_id"`
		PartCode         string     `gorm:"column:part_code"`
		PartName         string     `gorm:"column:part_name"`
		Unit             string     `gorm:"column:unit"`
		PartDiscontinued bool       `gorm:"column:part_discontinued"`
		FromLocationID   uint64     `gorm:"column:from_location_id"`
		FromLocationCode string     `gorm:"column:from_location_code"`
		ToLocationID     uint64     `gorm:"column:to_location_id"`
		ToLocationCode   string     `gorm:"column:to_location_code"`
		RequestedQty     int        `gorm:"column:requested_qty"`
		ReceivedQty      int        `gorm:"column:received_qty"`
		State            string     `gorm:"column:state"`
		Source           string     `gorm:"column:source"`
		Note             string     `gorm:"column:note"`
		CreatedBy        uint64     `gorm:"column:created_by"`
		CreatedAt        time.Time  `gorm:"column:created_at"`
		FulfilledAt      *time.Time `gorm:"column:fulfilled_at"`
	}
	raw := make([]row, 0, limit)
	if err := base().
		Select("r.id AS id, r.repl_code AS repl_code, r.part_id AS part_id, " +
			"COALESCE(p.part_code, '') AS part_code, COALESCE(p.name, '') AS part_name, " +
			"COALESCE(p.unit, '') AS unit, (p.discontinued_at IS NOT NULL) AS part_discontinued, " +
			"r.from_location_id AS from_location_id, COALESCE(f.location_code, '') AS from_location_code, " +
			"r.to_location_id AS to_location_id, COALESCE(t.location_code, '') AS to_location_code, " +
			"r.requested_qty AS requested_qty, r.received_qty AS received_qty, " +
			"r.state AS state, r.source AS source, r.note AS note, r.created_by AS created_by, " +
			"r.created_at AS created_at, r.fulfilled_at AS fulfilled_at").
		Order("r.id DESC").
		Limit(limit).Offset(q.Page.Offset()).
		Scan(&raw).Error; err != nil {
		return nil, 0, err
	}
	out := make([]biz.ReplenishmentRow, 0, len(raw))
	for _, it := range raw {
		out = append(out, biz.ReplenishmentRow{
			ID: it.ID, ReplCode: it.ReplCode,
			PartID: it.PartID, PartCode: it.PartCode, PartName: it.PartName, Unit: it.Unit,
			PartDiscontinued: it.PartDiscontinued,
			FromLocationID:   it.FromLocationID, FromLocationCode: it.FromLocationCode,
			ToLocationID: it.ToLocationID, ToLocationCode: it.ToLocationCode,
			RequestedQty: it.RequestedQty, ReceivedQty: it.ReceivedQty,
			State: it.State, Source: it.Source, Note: it.Note,
			CreatedBy: it.CreatedBy, CreatedAt: it.CreatedAt, FulfilledAt: it.FulfilledAt,
		})
	}
	return out, total, nil
}

// ---------------------------------------------------------------------------
// 流水与待换回（R-37-10 / R-36-4）
// ---------------------------------------------------------------------------

// ListStockMovements 是 GET /stock-movements 的分页读。
//
// 三个过滤维度对应 R-37-10 的验收原文（备件 + 库位 + 时间段 + 变动类型），
// 外加 source_no（追来源单据：工单号 / 补货单号 / 盘点单号）与 unreplaced
// （待换回清单）。**不过滤任何软删**：流水只有 append，没有软删可言；备件/库位
// 下线了，那条流水仍然是真实发生的事，展示列取不到就留空串。
func (r *Repo) ListStockMovements(ctx context.Context, q biz.MovementQuery) ([]biz.MovementRow, int64, error) {
	base := func() *gorm.DB {
		db := r.ctx(ctx).
			Table("mechops_stock_movements AS m").
			Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = m.part_id").
			Joins("LEFT JOIN mechops_stock_locations AS s ON s.id = m.location_id")
		if q.PartID > 0 {
			db = db.Where("m.part_id = ?", q.PartID)
		}
		if q.LocationID > 0 {
			db = db.Where("m.location_id = ?", q.LocationID)
		}
		if q.MovementType != "" {
			db = db.Where("m.movement_type = ?", q.MovementType)
		}
		if q.SourceNo != "" {
			db = db.Where("m.source_no = ?", q.SourceNo)
		}
		if q.From != nil {
			db = db.Where("m.created_at >= ?", q.From.UTC())
		}
		if q.To != nil {
			// 半开区间 [from, to)：月末那一毫秒没有明确归属（同 monthWindow）。
			db = db.Where("m.created_at < ?", q.To.UTC())
		}
		if q.Unreplaced != nil {
			if *q.Unreplaced {
				db = db.Where("m.replace_back_due_at IS NOT NULL AND m.replaced_back_at IS NULL")
			} else {
				db = db.Where("(m.replace_back_due_at IS NULL OR m.replaced_back_at IS NOT NULL)")
			}
		}
		// T-51 P1-2：流水经 m.location_id 派生中心（流水是 append-only 的事实行，
		// 它自己的列里没有、也不该有 dom —— 库位搬中心时历史流水跟着搬才是对的）。
		db = applyDomSubquery(db, "m.location_id", q.Doms)
		return db
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	limit := q.Page.PageSize
	if limit <= 0 || limit > stockMovementScanLimit {
		limit = stockMovementScanLimit
	}
	rows := make([]biz.MovementRow, 0, limit)
	if err := base().
		Select("m.id AS id, m.part_id AS part_id, COALESCE(p.part_code, '') AS part_code, " +
			"COALESCE(p.name, '') AS part_name, m.location_id AS location_id, " +
			"COALESCE(s.location_code, '') AS location_code, " +
			"m.delta_qty AS delta_qty, m.qty_after AS qty_after, " +
			"m.movement_type AS movement_type, m.source_type AS source_type, " +
			"m.source_id AS source_id, m.source_no AS source_no, " +
			"m.work_order_event_id AS work_order_event_id, " +
			"m.substitute_for_part_id AS substitute_for_part_id, " +
			"m.replace_back_due_at AS replace_back_due_at, " +
			"m.replaced_back_at AS replaced_back_at, " +
			"m.actor_id AS actor_id, m.actor_name AS actor_name, m.created_at AS created_at").
		Order("m.id DESC").
		Limit(limit).Offset(q.Page.Offset()).
		Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// HasUnreplacedEmergency 取这张工单上"领了应急替代件但还没换回"的流水。
//
// 三个谓词缺一不可：
//
//	source_type=work_order + source_id=?  这张单的
//	movement_type=issue                   领用（不是调拨）
//	due_at 非空 + replaced_back_at 为空    还没换回
//
// 空切片 = 可以关单。**不返回 error 表示"没有"**：查不了（DB 故障）必须上抛，
// 否则一次 DB 抖动会让所有工单都能带着欠账关掉（同 labelMissing 的口径）。
func (r *Repo) HasUnreplacedEmergency(ctx context.Context, orderID uint64) ([]biz.UnreplacedEmergency, error) {
	out := make([]biz.UnreplacedEmergency, 0, 2)
	if orderID == 0 {
		return out, nil
	}
	type row struct {
		MovementID uint64    `gorm:"column:movement_id"`
		PartID     uint64    `gorm:"column:part_id"`
		PartCode   string    `gorm:"column:part_code"`
		PartName   string    `gorm:"column:part_name"`
		Qty        int       `gorm:"column:qty"`
		LocationID uint64    `gorm:"column:location_id"`
		DueAt      time.Time `gorm:"column:due_at"`
	}
	var rows []row
	if err := r.ctx(ctx).
		Table("mechops_stock_movements AS m").
		Select("m.id AS movement_id, m.part_id AS part_id, "+
			"COALESCE(p.part_code, '') AS part_code, COALESCE(p.name, '') AS part_name, "+
			"-m.delta_qty AS qty, m.location_id AS location_id, "+
			"m.replace_back_due_at AS due_at").
		Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = m.part_id").
		Where("m.source_type = ? AND m.source_id = ? AND m.movement_type = ?",
			mechops.MovementSourceWorkOrder, orderID, mechops.MovementTypeIssue).
		Where("m.replace_back_due_at IS NOT NULL AND m.replaced_back_at IS NULL").
		Order("m.id ASC").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	now := time.Now()
	for _, it := range rows {
		out = append(out, biz.UnreplacedEmergency{
			MovementID: it.MovementID, OrderID: orderID,
			PartID: it.PartID, PartCode: it.PartCode, PartName: it.PartName,
			Qty: it.Qty, LocationID: it.LocationID, DueAt: it.DueAt,
			Overdue: it.DueAt.Before(now),
		})
	}
	return out, nil
}

// MarkReplacedBack 写 replaced_back_at（"我已经把它换回原型号了"）。
//
// 幂等语义：已经换回过的再点一次返回 200 + 现状，**不报 409**。
// 理由：这是现场干完活回来点的一个勾，重复点击（手抖、网络重试、两个人一起
// 点）不该变成一个错误弹窗 —— 用户会以为没写上，然后再点第三次。
func (r *Repo) MarkReplacedBack(ctx context.Context, movementID uint64, at time.Time) (*biz.MovementRow, error) {
	if movementID == 0 {
		return nil, fmt.Errorf("%w: movement id is required", errs.ErrInvalid)
	}
	var mv mechops.StockMovement
	if err := r.ctx(ctx).Where("id = ?", movementID).First(&mv).Error; err != nil {
		return nil, notFoundOr(err, "stock movement")
	}
	if mv.ReplaceBackDueAt == nil {
		return nil, fmt.Errorf("%w: 流水 #%d 不是「仅应急」替代领用（没有登记预计换回日期），无需换回登记",
			errs.ErrInvalid, movementID)
	}
	if mv.ReplacedBackAt == nil {
		when := at
		if when.IsZero() {
			when = time.Now()
		}
		res := r.ctx(ctx).Model(&mechops.StockMovement{}).
			Where("id = ? AND replaced_back_at IS NULL", movementID).
			Update("replaced_back_at", when)
		if res.Error != nil {
			return nil, res.Error
		}
	}
	// 用统一的投影回读这一行（列表接口带备件/库位展示列，前端渲染用的是它）。
	return r.loadMovement(ctx, movementID)
}

// Movement 点查一条流水（D-6：换回登记写之前要先知道它属于哪张工单）。
func (r *Repo) Movement(ctx context.Context, id uint64) (*biz.MovementRow, error) {
	if id == 0 {
		return nil, fmt.Errorf("%w: stock movement id is required", errs.ErrInvalid)
	}
	return r.loadMovement(ctx, id)
}

// loadMovement 读一条流水的展示投影。
func (r *Repo) loadMovement(ctx context.Context, id uint64) (*biz.MovementRow, error) {
	var out biz.MovementRow
	if err := r.ctx(ctx).
		Table("mechops_stock_movements AS m").
		Select("m.id AS id, m.part_id AS part_id, COALESCE(p.part_code, '') AS part_code, "+
			"COALESCE(p.name, '') AS part_name, m.location_id AS location_id, "+
			"COALESCE(s.location_code, '') AS location_code, "+
			"m.delta_qty AS delta_qty, m.qty_after AS qty_after, "+
			"m.movement_type AS movement_type, m.source_type AS source_type, "+
			"m.source_id AS source_id, m.source_no AS source_no, "+
			"m.work_order_event_id AS work_order_event_id, "+
			"m.substitute_for_part_id AS substitute_for_part_id, "+
			"m.replace_back_due_at AS replace_back_due_at, "+
			"m.replaced_back_at AS replaced_back_at, "+
			"m.actor_id AS actor_id, m.actor_name AS actor_name, m.created_at AS created_at").
		Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = m.part_id").
		Joins("LEFT JOIN mechops_stock_locations AS s ON s.id = m.location_id").
		Where("m.id = ?", id).
		Scan(&out).Error; err != nil {
		return nil, err
	}
	if out.ID == 0 {
		return nil, fmt.Errorf("%w: stock movement", errs.ErrNotFound)
	}
	return &out, nil
}
