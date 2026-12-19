package store

// T-36 / FR-503 备件主数据、故障绑定与替代的读写侧
// （mechops_spare_parts 的写入面 + mechops_spare_fault_bindings /
// mechops_spare_substitutes 两张关系表，第 31、32 张）。
//
// 四条纪律，写在这里因为它们决定了下面每一行的形状：
//
//  1. **事务只在本文件的两个复合方法里**（DiscontinuePart 不需要，RecountPartStock
//     需要）。biz 只做校验与组装，它不 import gorm，也看不见 Transaction。
//  2. **`enabled` 的写路径必须走 createHonoringEnabled**（write_guards.go:35）：
//     GORM 会把 bool 零值从 INSERT 列里省略，DDL 的 DEFAULT true 于是把"停用"
//     静默写成"启用"。Update 路径用 map 语义（`Updates(map[string]any{...})`），
//     那条路不会省略零值，所以它没有这个坑 —— 两条路的差别不是风格。
//  3. **唯一键冲突一律走 uniqueViolation**（→ errs.ErrConflict）。调用方据此
//     回查既有行拼 409 的 details，所以这里不能把冲突吞成 500。
//  4. **归属校验与删除/更新合成一条语句**（WHERE 带 spare_part_id）：分两步
//     "先查归属再删"多一个 TOCTOU 窗口，而且"不属于该备件"的 404 会变成
//     "先 403 后 404"两种错误，前端没法统一处理。
//
// 跨方言：本文件没有任何方言函数（无 JSON_EXTRACT、无 DATE_FORMAT、无
// CAST(... AS DECIMAL)）。payload_json 的解析一律搬回 Go 侧（见 OpenOrderRefs）。

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证 *Repo 实现 T-36 的端口（bootstrap 把同一个 *Repo 交给所有消费方；
// 少一个方法只会在打二进制时才暴露，而没有 cgo 的机器根本打不出 manager）。
var _ biz.SpareMasterRepo = (*Repo)(nil)

const (
	// spareImpactEventScan 是停产影响面扫描 part_issued 事件的条数上限。
	//
	// 2000 与 spareForecastReportLimit 同量级：影响面回答的是"大概有多少张在途
	// 单"，不是一张精确的对外账单。扫满即 truncated=true —— **绝不能静默截断**，
	// 否则"被 3 张在途单引用"与"至少 2000 条事件里数到 3 张"是两句不同的话。
	spareImpactEventScan = 2000
	// sparePartIDChunk 是 `part_id IN (...)` 的分块大小（沿用 spareIDChunk 的
	// 口径，但独立命名：两个文件的批次上限将来可能不同，共用一个常量会让
	// 改一处影响另一处而不自知）。
	sparePartIDChunk = 500
)

// ---------------------------------------------------------------------------
// 主数据
// ---------------------------------------------------------------------------

// CreatePart 插入备件主数据，并**真的**把 enabled=false 落库。
//
// 为什么不用 CreatePart 里那句 `r.ctx(ctx).Create(p)`：见文件头的第 2 条。
// createHonoringEnabled 已经把"补写 false"和"冲突 → 409"两件事都做了。
//
// 第三个细节：GORM 在 SQLite 上用 RETURNING 回读带默认值的列，Create 之后
// p.Enabled 可能已经被改写成 true。调用方会拿这个结构体去渲染 201 响应和写
// 审计，所以出参必须回写成调用方要的那个值 —— 否则库里是 0、API 说 1。
func (r *Repo) CreatePart(ctx context.Context, p *mechops.SparePart) error {
	if p == nil {
		return fmt.Errorf("%w: nil spare part", errs.ErrInvalid)
	}
	enabled := p.Enabled
	if err := r.createHonoringEnabled(ctx, p, enabled); err != nil {
		return err
	}
	p.Enabled = enabled
	return nil
}

// UpdatePart 改备件主数据的白名单列。
//
// 白名单**不含 stock**：汇总列是缓存不是事实（PRD 铁律 1），它只能由
// RecountPartStock 按明细重算。把它放进白名单会让"手工把汇总改成 42"变成一条
// 合法路径，而 R-37-9 的验收原文就是"任何接口都不能直接写汇总库存"。
//
// 也不含 discontinued_at：停产有自己的端点（R-36-6 要求先给影响面再写）。
// 一条 PATCH 顺手改掉它，等于绕过了"确认后才生效"这道门。
func (r *Repo) UpdatePart(ctx context.Context, p *mechops.SparePart) error {
	if p == nil || p.ID == 0 {
		return fmt.Errorf("%w: spare part id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.SparePart{}).
		Where("id = ? AND delete_marker = 0", p.ID).
		Updates(map[string]any{
			"part_code":  p.PartCode,
			"name":       p.Name,
			"vendor":     p.Vendor,
			"model":      p.Model,
			"unit":       p.Unit,
			"enabled":    p.Enabled,
			"updated_at": time.Now(),
		})
	if res.Error != nil {
		return uniqueViolation(res.Error)
	}
	if res.RowsAffected == 0 {
		// 0 行有两种可能：行不存在，或者每一列都与库里相同（MySQL 的
		// CLIENT_FOUND_ROWS 关闭时，UPDATE 无变化也返回 0）。后者不该是 404，
		// 所以这里回查一次行是否存在再决定。
		var n int64
		if err := r.ctx(ctx).Model(&mechops.SparePart{}).
			Where("id = ? AND delete_marker = 0", p.ID).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: spare part", errs.ErrNotFound)
		}
	}
	return nil
}

// GetPartByCode 按业务键取**活行**（未软删）。
//
// 不过滤 delete_marker 会让它返回一条已软删的行，于是 biz 的 409 文案会写出
// "被「某件」占用" —— 而 R-36-1 明确允许同编码在软删之后重建。两条路只有一条
// 能在软删后走通，所以这里只看活行。
func (r *Repo) GetPartByCode(ctx context.Context, code string) (*mechops.SparePart, error) {
	var out mechops.SparePart
	if err := r.ctx(ctx).Where("part_code = ? AND delete_marker = 0", code).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "spare part")
	}
	return &out, nil
}

// ListParts 是 GET /spare-parts 的分页读。
//
// 排序 id ASC：分页游标与列表顺序必须是同一个东西，否则"第 2 页"会在两次
// 刷新之间漏行/重行（同 symptom_list 的教训）。q 的两个 LIKE 都是参数化的。
func (r *Repo) ListParts(ctx context.Context, q biz.SparePartQuery) ([]*mechops.SparePart, int64, error) {
	base := func() *gorm.DB {
		db := r.ctx(ctx).Model(&mechops.SparePart{}).Where("delete_marker = 0")
		if keyword := q.Q; keyword != "" {
			like := "%" + keyword + "%"
			db = db.Where("(part_code LIKE ? OR name LIKE ?)", like, like)
		}
		if q.Discontinued != nil {
			if *q.Discontinued {
				db = db.Where("discontinued_at IS NOT NULL")
			} else {
				db = db.Where("discontinued_at IS NULL")
			}
		}
		if q.Enabled != nil {
			db = db.Where("enabled = ?", *q.Enabled)
		}
		// T-51 P1-2：备件主数据**没有 dom 列**（它是全局目录），所以中心维度
		// 是**派生**的，派生关系取自 schema 里唯一真实存在的那条边：
		//
		//	备件 ——(mechops_spare_stock_levels.part_id)——> 水位行
		//	      ——(mechops_spare_stock_levels.location_id)——> 库位.dom
		//
		// 即"这件备件在我授权的某个中心里有货"。口径与 biz 的
		// requireSparePartInCentre（详情）**逐条相同**，两处必须一起改。
		//
		// 两种形态（见 dom_scope.go 对"派生一侧"的说明）：
		//   q.Doms == nil   → 超管：不加谓词（P1 之前的行为，零回归面）
		//   q.Doms 非 nil   → 只返回"在这个中心集合里有水位行"的备件
		//
		// 代价写清：**没有任何水位的备件对受限调用者不可见**（它在库位表里映射
		// 不到任何中心）。这是 fail-closed 的那个方向。
		if q.Doms != nil {
			if len(q.Doms) == 0 {
				db = db.Where("1 = 0")
			} else {
				db = db.Where("id IN (SELECT l.part_id FROM mechops_spare_stock_levels AS l "+
					"WHERE l.delete_marker = 0 AND l.location_id IN "+
					"(SELECT id FROM mechops_stock_locations WHERE dom <> '' AND dom IN ?))", q.Doms)
			}
		}
		return db
	}
	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	out := make([]*mechops.SparePart, 0, q.Page.PageSize)
	if err := base().Order("id asc").Limit(q.Page.PageSize).Offset(q.Page.Offset()).
		Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// DiscontinuePart 写 discontinued_at，返回"本次是否真的写了"。
//
// WHERE 里带 `discontinued_at IS NULL`：停产是**幂等**的（R-36-1 的"已停产 →
// 200"）。不判这一步的话，重复调用会把日期不断改成今天，于是"这个件是哪天
// 停产的"这个审计问题永远答不对。
func (r *Repo) DiscontinuePart(ctx context.Context, id uint64, at time.Time) (bool, error) {
	if id == 0 {
		return false, fmt.Errorf("%w: spare part id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.SparePart{}).
		Where("id = ? AND delete_marker = 0 AND discontinued_at IS NULL", id).
		Updates(map[string]any{"discontinued_at": at, "updated_at": time.Now()})
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return true, nil
	}
	// 没写成功：要么行不存在（404），要么已经停产（幂等 200，由调用方判定）。
	var n int64
	if err := r.ctx(ctx).Model(&mechops.SparePart{}).
		Where("id = ? AND delete_marker = 0", id).Count(&n).Error; err != nil {
		return false, err
	}
	if n == 0 {
		return false, fmt.Errorf("%w: spare part", errs.ErrNotFound)
	}
	return false, nil
}

// StockTotal 返回每个备件的实时库存合计。
//
// 空入参直接返回空 map：`IN ()` 在两种方言里都是语法错（SQLite 报错、
// MySQL 报 1064），而调用方在"列表页 0 行"时一定会传空切片。
func (r *Repo) StockTotal(ctx context.Context, partIDs []uint64) (map[uint64]int, error) {
	out := make(map[uint64]int, len(partIDs))
	if len(partIDs) == 0 {
		return out, nil
	}
	type row struct {
		PartID uint64 `gorm:"column:part_id"`
		Total  int    `gorm:"column:total"`
	}
	for start := 0; start < len(partIDs); start += sparePartIDChunk {
		end := start + sparePartIDChunk
		if end > len(partIDs) {
			end = len(partIDs)
		}
		var rows []row
		if err := r.ctx(ctx).
			Table("mechops_spare_stock_levels").
			Select("part_id AS part_id, COALESCE(SUM(qty), 0) AS total").
			Where("delete_marker = 0").
			Where("part_id IN ?", partIDs[start:end]).
			Group("part_id").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, rr := range rows {
			out[rr.PartID] = rr.Total
		}
	}
	return out, nil
}

// LowStockLocations 数低于下限的库位数（min_qty > 0 且 qty < min_qty）。
//
// 不用 `qty < min_qty` 一条谓词：min_qty=0 表示"这个库位没设下限"，不是
// "下限是 0 所以永远不低"。不排除它的话，每个没配水位的库位都会进
// low_stock_locations，于是这个数字在页面上一律等于"库位数"，没人会再看它。
func (r *Repo) LowStockLocations(ctx context.Context, partIDs []uint64) (map[uint64]int, error) {
	out := make(map[uint64]int, len(partIDs))
	if len(partIDs) == 0 {
		return out, nil
	}
	type row struct {
		PartID uint64 `gorm:"column:part_id"`
		N      int    `gorm:"column:n"`
	}
	for start := 0; start < len(partIDs); start += sparePartIDChunk {
		end := start + sparePartIDChunk
		if end > len(partIDs) {
			end = len(partIDs)
		}
		var rows []row
		if err := r.ctx(ctx).
			Table("mechops_spare_stock_levels").
			Select("part_id AS part_id, COUNT(*) AS n").
			Where("delete_marker = 0").
			Where("min_qty > 0 AND qty < min_qty").
			Where("part_id IN ?", partIDs[start:end]).
			Group("part_id").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, rr := range rows {
			out[rr.PartID] = rr.N
		}
	}
	return out, nil
}

// CountBindings 数一件备件绑了多少个故障（停产影响面）。
func (r *Repo) CountBindings(ctx context.Context, partID uint64) (int, error) {
	var n int64
	if err := r.ctx(ctx).Model(&mechops.SpareFaultBinding{}).
		Where("spare_part_id = ? AND delete_marker = 0", partID).Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

// OpenOrderRefs 数"被多少未完成工单引用过"，第二返回值 = 是否被截断。
//
// 为什么必须回 Go 侧解析 payload：备件的 id 在 payload_json 里，而
// JSON_EXTRACT（MySQL）/ json_extract（SQLite）跨方言不通 —— 在 SQL 里解析
// 等于选择一种方言（store/spare.go:22 的既有铁律）。这里只把
// (order_id, payload_json) 两列搬回来，条数有上界（spareImpactEventScan）。
//
// 为什么先按 order_id 去重再数：一张单可能领了这件备件两次，"被多少张工单
// 引用"问的是单数，不是领用次数 —— 数错的那个数字会让运维以为要处理 5 张单，
// 实际只有 1 张。
func (r *Repo) OpenOrderRefs(ctx context.Context, partID uint64, limit int) (int, bool, error) {
	if limit <= 0 {
		limit = spareImpactEventScan
	}
	type row struct {
		OrderID     uint64 `gorm:"column:order_id"`
		PayloadJSON string `gorm:"column:payload_json"`
	}
	var rows []row
	if err := r.ctx(ctx).
		Table("mechops_work_order_events AS e").
		Select("e.order_id AS order_id, e.payload_json AS payload_json").
		// INNER JOIN：没有工单行的事件无法回答"这张单还没完成"。
		Joins("JOIN mechops_work_orders AS o ON o.id = e.order_id").
		Where("e.event_type = ?", mechops.WOEventPartIssued).
		// 未完成 = 既没关单也没取消。两列都要写出来而不是 NOT IN (...)：状态
		// 闭集一旦加值（比如将来加 'waiting_parts'），NOT IN 白名单里少一个
		// 就会把它算成"已完成"，而这里只是在数影响面。
		Where("o.status NOT IN (?, ?)", mechops.OrderClosed, mechops.OrderCancelled).
		Where("o.delete_marker = 0").
		Order("e.id DESC").
		Limit(limit).
		Scan(&rows).Error; err != nil {
		return 0, false, err
	}
	seen := make(map[uint64]struct{}, len(rows))
	for _, rr := range rows {
		var payload struct {
			SparePartID uint64 `json:"spare_part_id"`
		}
		if err := json.Unmarshal([]byte(rr.PayloadJSON), &payload); err != nil {
			// 坏 payload 跳过：一条脏事件不该让"停产影响面"整个 500，否则
			// 运维连预览都点不开，而他要做的正是把这件备件下线。
			continue
		}
		if payload.SparePartID == partID {
			seen[rr.OrderID] = struct{}{}
		}
	}
	return len(seen), len(rows) >= limit, nil
}

// RecountPartStock 按明细重算汇总列，返回 (before, after)。
//
// 一个事务：读汇总 → 算明细 → 写汇总。三条语句分开跑时，中间插进来的领用
// 会让"重算"把刚扣掉的量加回去（账面凭空多出几个件，而且不报错）。
//
// 变化才写：`after == before` 时不留 UPDATE，也就不会刷新 updated_at ——
// 否则每次巡检式重算都会把所有备件的 updated_at 推到今天，"这行多久没动过"
// 这个运维信号就废了。
func (r *Repo) RecountPartStock(ctx context.Context, id uint64) (int, int, error) {
	if id == 0 {
		return 0, 0, fmt.Errorf("%w: spare part id is required", errs.ErrInvalid)
	}
	var before, after int
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var part mechops.SparePart
		if err := tx.Where("id = ? AND delete_marker = 0", id).First(&part).Error; err != nil {
			return notFoundOr(err, "spare part")
		}
		before = part.Stock
		var sum struct {
			Total int `gorm:"column:total"`
		}
		if err := tx.Table("mechops_spare_stock_levels").
			Select("COALESCE(SUM(qty), 0) AS total").
			Where("part_id = ? AND delete_marker = 0", id).
			Scan(&sum).Error; err != nil {
			return err
		}
		after = sum.Total
		if after == before {
			return nil
		}
		return tx.Model(&mechops.SparePart{}).
			Where("id = ? AND delete_marker = 0", id).
			Updates(map[string]any{"stock": after, "updated_at": time.Now()}).Error
	})
	if err != nil {
		return 0, 0, err
	}
	return before, after, nil
}

// ---------------------------------------------------------------------------
// 故障绑定
// ---------------------------------------------------------------------------

// CreateBinding 插入一条故障绑定。
//
// 撞 uk_spare_binding（四元组 + delete_marker）→ errs.ErrConflict，由 biz 拼
// 一句能照做的 409（"已登记过用量 N，请改那一条"）。**不 upsert**：静默覆盖
// 会让"上次是谁改的用量"无从追查，而用量直接决定现场拿几个件。
func (r *Repo) CreateBinding(ctx context.Context, b *mechops.SpareFaultBinding) error {
	if b == nil {
		return fmt.Errorf("%w: nil fault binding", errs.ErrInvalid)
	}
	if b.QtyPerRepair <= 0 {
		// 校验在 biz，这里是最后一道：默认 default:1 的列在没有校验时会把 0
		// 写成 1，"零用量"于是变成"一个"，而调用方以为存的是 0。
		return fmt.Errorf("%w: qty_per_repair must be greater than 0", errs.ErrInvalid)
	}
	if err := r.ctx(ctx).Create(b).Error; err != nil {
		return uniqueViolation(err)
	}
	return nil
}

// DeleteBinding 软删一条绑定（WHERE 带 spare_part_id）。
//
// 软删而不是硬删：谁在什么时候登记过这条用量，事后要能回答（现场按错误的
// 用量领了件，追溯的第一步就是看这条绑定还在不在、有没有被改过）。
func (r *Repo) DeleteBinding(ctx context.Context, partID, bindingID uint64) error {
	if partID == 0 || bindingID == 0 {
		return fmt.Errorf("%w: part id and binding id are required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Where("id = ? AND spare_part_id = ? AND delete_marker = 0", bindingID, partID).
		Delete(&mechops.SpareFaultBinding{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: fault binding", errs.ErrNotFound)
	}
	return nil
}

// bindingSelect 是两条绑定查询共用的投影（JOIN 备件主数据取展示列与状态）。
//
// 备件主数据**不做 delete_marker 过滤**：软删的备件若还留着绑定，读出来的是
// "一条指向已下线备件的绑定"，让维护的人看得见、删得掉；过滤掉它只会留下一条
// 谁都看不见的孤儿行。
//
// 代价是必须**额外取一个 part_deleted**（QA 验证发现的缺口）：软删的行照样
// join 得上、enabled 照样是 1，于是"已软删"与"完全在用"在投影里长得一模一样，
// 推荐侧就会推一件按 id 指认会 404 的备件。`p.id IS NULL` 也算 deleted ——
// 主数据被物理删除时同样"不可再被引用"，而那种行 join 不上、所有列都是 NULL。
const bindingSelect = "b.id AS id, b.spare_part_id AS spare_part_id, " +
	"COALESCE(p.part_code, '') AS part_code, COALESCE(p.name, '') AS part_name, " +
	"COALESCE(p.unit, '') AS unit, COALESCE(p.enabled, 1) AS part_enabled, " +
	"(p.discontinued_at IS NOT NULL) AS part_discontinued, " +
	"(p.id IS NULL OR COALESCE(p.delete_marker, 0) <> 0) AS part_deleted, " +
	"b.resource_type AS resource_type, b.subtype AS subtype, b.fault_code AS fault_code, " +
	"b.qty_per_repair AS qty_per_repair, b.note AS note, b.created_by AS created_by, " +
	"b.created_at AS created_at"

// ListBindings 返回一件备件的全部绑定（GET /spare-parts/{id}/bindings）。
//
// 排序 (resource_type, subtype, fault_code) 而不是 id：这一屏是用来核对"这件
// 备件被绑到了哪些故障上"的，按故障码分组比按登记时间更好读；而 id 顺序在
// 两次修复之间并不稳定。
func (r *Repo) ListBindings(ctx context.Context, partID uint64) ([]biz.BindingRow, error) {
	out := make([]biz.BindingRow, 0, 8)
	if partID == 0 {
		return out, nil
	}
	if err := r.ctx(ctx).
		Table("mechops_spare_fault_bindings AS b").
		Select(bindingSelect).
		Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = b.spare_part_id").
		Where("b.delete_marker = 0 AND b.spare_part_id = ?", partID).
		Order("b.resource_type ASC, b.subtype ASC, b.fault_code ASC, b.id ASC").
		Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ListBindingsByFault 是工单详情的反查（走 idx_fb_lookup）。
//
// Subtype 为空 = **不过滤**（DT-C-05）：接口文档（handler_spare_master.go 的
// listFaultBindings）与 400 文案都只说 resource_type 与 fault_code 必填，运维
// 也只会照着"要么填、要么不填"来用。原来把 subtype 写成等值谓词，于是调用方
// 省略 subtype 时恒空 —— 47 实测 camera + camera_offline 不带 subtype 是 0 条、
// 带上 subtype=dome 是 1 条，现场读到的结论是"这台设备没有可换件"。
//
// 取舍（写在这里，因为它曾经是一个刻意的选择）：老注释说"空串 = 只匹配通用
// 绑定"，理由是"宽匹配会把只有球机才用的件推荐给枪机工单"。但那要求调用方
// **总是**带 subtype，而工单详情的设备子类型是可缺省的 —— 缺省时给空集是最
// 坏的一种"我不知道"：它看起来像"查过了，没有"。宽匹配的回答里每一行都带着
// 自己的 subtype（bindingSelect 投影了 b.subtype），前端要收窄自己筛即可。
func (r *Repo) ListBindingsByFault(ctx context.Context, q biz.FaultQuery) ([]biz.BindingRow, error) {
	out := make([]biz.BindingRow, 0, 8)
	db := r.ctx(ctx).
		Table("mechops_spare_fault_bindings AS b").
		Select(bindingSelect).
		Joins("LEFT JOIN mechops_spare_parts AS p ON p.id = b.spare_part_id").
		Where("b.delete_marker = 0").
		Where("b.resource_type = ? AND b.fault_code = ?", q.ResourceType, q.FaultCode)
	if q.Subtype != "" {
		db = db.Where("b.subtype = ?", q.Subtype)
	}
	if err := db.Order("b.qty_per_repair ASC, b.id ASC").Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 替代关系
// ---------------------------------------------------------------------------

// CreateSubstitute 插入一条**有向**替代关系。
//
// 实现刻意只插一行：不补反向关系、不对已有反向关系做任何推断（R-36-3）。
// 想写"两头都能顶"的人必须登记两条 —— 每条各写各的备注与兼容级别。
func (r *Repo) CreateSubstitute(ctx context.Context, s *mechops.SpareSubstitute) error {
	if s == nil {
		return fmt.Errorf("%w: nil substitute", errs.ErrInvalid)
	}
	if err := r.ctx(ctx).Create(s).Error; err != nil {
		return uniqueViolation(err)
	}
	return nil
}

// GetSubstitute 点查一条替代关系（带 part_id 归属）。
func (r *Repo) GetSubstitute(ctx context.Context, partID, subID uint64) (*mechops.SpareSubstitute, error) {
	var out mechops.SpareSubstitute
	if err := r.ctx(ctx).
		Where("id = ? AND part_id = ? AND delete_marker = 0", subID, partID).
		First(&out).Error; err != nil {
		return nil, notFoundOr(err, "spare substitute")
	}
	return &out, nil
}

// GetSubstituteEdge 按边的两端点查"partID 缺件时能不能用 altPartID 顶"。
//
// 领用路径专用（T-37）：请求里只有"本该用的件"与"实际拿走的件"两个 id，
// 没有替代关系自己的 id，所以只能按 (part_id, alt_part_id) 点查 —— 这正是
// uk_spare_sub 的前两列。软删的关系查不到：撤销过的替代不该还能按替代件领用。
func (r *Repo) GetSubstituteEdge(ctx context.Context, partID, altPartID uint64) (*mechops.SpareSubstitute, error) {
	var out mechops.SpareSubstitute
	if err := r.ctx(ctx).
		Where("part_id = ? AND alt_part_id = ? AND delete_marker = 0", partID, altPartID).
		First(&out).Error; err != nil {
		return nil, notFoundOr(err, "spare substitute")
	}
	return &out, nil
}

// UpdateSubstitute 只改 compatibility / remark。
//
// 方向（part_id / alt_part_id）**不在白名单**：改方向等于换了一条记录，
// 而历史（谁在什么时候登记了这条替代、当时的理由）会跟着被改写。
func (r *Repo) UpdateSubstitute(ctx context.Context, s *mechops.SpareSubstitute) error {
	if s == nil || s.ID == 0 {
		return fmt.Errorf("%w: substitute id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.SpareSubstitute{}).
		Where("id = ? AND part_id = ? AND delete_marker = 0", s.ID, s.PartID).
		Updates(map[string]any{
			"compatibility": s.Compatibility,
			"remark":        s.Remark,
			"updated_at":    time.Now(),
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		// 同 UpdatePart：0 行也可能是"值没变"，回查一次再判 404。
		var n int64
		if err := r.ctx(ctx).Model(&mechops.SpareSubstitute{}).
			Where("id = ? AND part_id = ? AND delete_marker = 0", s.ID, s.PartID).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: spare substitute", errs.ErrNotFound)
		}
	}
	return nil
}

// DeleteSubstitute 软删一条替代关系（带 part_id 归属校验）。
func (r *Repo) DeleteSubstitute(ctx context.Context, partID, subID uint64) error {
	if partID == 0 || subID == 0 {
		return fmt.Errorf("%w: part id and substitute id are required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Where("id = ? AND part_id = ? AND delete_marker = 0", subID, partID).
		Delete(&mechops.SpareSubstitute{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: spare substitute", errs.ErrNotFound)
	}
	return nil
}

// substituteSelect 是替代关系的读投影（JOIN 备件主数据取替代件的展示列）。
//
// alt_deleted 与 bindingSelect 的 part_deleted 同一理由：主数据不做 delete_marker
// 过滤（维护视图要看见孤儿关系），所以"已软删"必须单独取出来，否则替代推荐会
// 推一个按 id 已经无法指认的备件。`a.id IS NULL` 同样算 deleted。
const substituteSelect = "s.id AS id, s.part_id AS part_id, s.alt_part_id AS alt_part_id, " +
	"COALESCE(a.part_code, '') AS alt_part_code, COALESCE(a.name, '') AS alt_part_name, " +
	"COALESCE(a.unit, '') AS alt_part_unit, COALESCE(a.enabled, 1) AS alt_enabled, " +
	"(a.discontinued_at IS NOT NULL) AS alt_discontinued, " +
	"(a.id IS NULL OR COALESCE(a.delete_marker, 0) <> 0) AS alt_deleted, " +
	"s.compatibility AS compatibility, s.remark AS remark, " +
	"s.created_by AS created_by, s.created_at AS created_at"

// ListSubstitutes 按方向取关系。
//
//	out → `part_id = ?`（这件备件能由谁顶，走 uk_spare_sub 首列）
//	in  → `alt_part_id = ?`（这件备件能顶哪些件，走 idx_sub_alt）
//
// 两条都必须带 delete_marker = 0：软删过的关系不该出现在推荐里（推荐是按
// QtyAtLocation 来挑的，一条已撤销的关系会推荐一个"其实不让换"的件）。
func (r *Repo) ListSubstitutes(ctx context.Context, partID uint64, direction string) ([]biz.SubstituteRow, error) {
	out := make([]biz.SubstituteRow, 0, 8)
	if partID == 0 {
		return out, nil
	}
	db := r.ctx(ctx).
		Table("mechops_spare_substitutes AS s").
		Select(substituteSelect).
		Joins("LEFT JOIN mechops_spare_parts AS a ON a.id = s.alt_part_id").
		Where("s.delete_marker = 0")
	if direction == biz.DirectionIn {
		db = db.Where("s.alt_part_id = ?", partID)
	} else {
		db = db.Where("s.part_id = ?", partID)
	}
	if err := db.Order("s.id ASC").Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// PartQtyAt 返回一批备件在某个库位的数量（缺键 = 0）。
func (r *Repo) PartQtyAt(ctx context.Context, locationID uint64, partIDs []uint64) (map[uint64]int, error) {
	out := make(map[uint64]int, len(partIDs))
	if locationID == 0 || len(partIDs) == 0 {
		return out, nil
	}
	type row struct {
		PartID uint64 `gorm:"column:part_id"`
		Qty    int    `gorm:"column:qty"`
	}
	for start := 0; start < len(partIDs); start += sparePartIDChunk {
		end := start + sparePartIDChunk
		if end > len(partIDs) {
			end = len(partIDs)
		}
		var rows []row
		if err := r.ctx(ctx).
			Table("mechops_spare_stock_levels").
			Select("part_id AS part_id, qty AS qty").
			Where("delete_marker = 0 AND location_id = ?", locationID).
			Where("part_id IN ?", partIDs[start:end]).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, rr := range rows {
			out[rr.PartID] = rr.Qty
		}
	}
	return out, nil
}
